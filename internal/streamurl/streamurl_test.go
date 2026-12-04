package streamurl

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const secret = "SECRET-SESSDATA-123"

// fakeAPI serves /room/v1/Room/playUrl and /xlive/web-room/v2/index/getRoomPlayInfo.
// v1 / v2 / v1c / v2c are the bodies for anonymous / cookie requests.
type fakeAPI struct {
	mu                 sync.Mutex
	v1, v2, v1c, v2c   string
	v1Status, v2Status int
	calls              []string // "v1", "v2", "v1+cookie=<acct sessdata>", …
}

func (f *fakeAPI) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ck := r.Header.Get("Cookie")
	name, body, status := "", "", 0
	switch r.URL.Path {
	case "/room/v1/Room/playUrl":
		name, body, status = "v1", f.v1, f.v1Status
		if ck != "" && f.v1c != "" {
			body = f.v1c
		}
		if r.URL.Query().Get("cid") == "" {
			http.Error(w, "no cid", 400)
			return
		}
	case "/xlive/web-room/v2/index/getRoomPlayInfo":
		name, body, status = "v2", f.v2, f.v2Status
		if ck != "" && f.v2c != "" {
			body = f.v2c
		}
		q := r.URL.Query()
		if q.Get("protocol") != "0,1" || q.Get("format") != "0,1,2" || q.Get("codec") != "0,1" {
			http.Error(w, "bad params", 400)
			return
		}
	default:
		http.NotFound(w, r)
		return
	}
	if ck != "" {
		name += "+" + ck
	}
	f.calls = append(f.calls, name)
	if status != 0 {
		w.WriteHeader(status)
	}
	fmt.Fprint(w, body)
}

func newResolver(t *testing.T, f *fakeAPI) *Resolver {
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(srv.Close)
	r := New()
	r.Base = srv.URL
	return r
}

const (
	v1OK       = `{"code":0,"message":"0","data":{"durl":[{"url":"https://cdn.example/live_x.flv?sign=1"}]}}`
	v1NoURL    = `{"code":19001012,"message":"调用bvc-play-url-one出错","data":{"current_quality":0,"accept_quality":null,"current_qn":0}}`
	v1RiskCtrl = `{"code":-352,"message":"-352","data":null}`
)

type codec struct{ fmt, codec, host string }

// v2Body builds a getRoomPlayInfo answer; nil streams = playurl_info null.
func v2Body(live int, streams []codec, extra map[string]any) string {
	d := map[string]any{"room_id": 1, "live_status": live, "is_locked": false, "encrypted": false,
		"pwd_verified": true, "all_special_types": []int{50}}
	for k, v := range extra {
		d[k] = v
	}
	if streams == nil {
		d["playurl_info"] = nil
	} else {
		byProto := map[string][]map[string]any{}
		for _, c := range streams {
			proto := "http_hls"
			if c.fmt == "flv" {
				proto = "http_stream"
			}
			host := c.host
			if host == "" {
				host = "https://cdn.example"
			}
			byProto[proto] = append(byProto[proto], map[string]any{"format_name": c.fmt, "codec": []any{map[string]any{
				"codec_name": c.codec, "current_qn": 250, "base_url": "/live/" + c.fmt + "_" + c.codec + "/index",
				"url_info": []any{map[string]any{"host": host, "extra": "?sign=2"}, map[string]any{"host": "https://good.example", "extra": "?sign=3"}},
			}}})
		}
		var st []any
		for p, fs := range byProto {
			st = append(st, map[string]any{"protocol_name": p, "format": fs})
		}
		d["playurl_info"] = map[string]any{"playurl": map[string]any{"stream": st}}
	}
	b, _ := json.Marshal(map[string]any{"code": 0, "message": "OK", "data": d})
	return string(b)
}

func TestLegacyFirstAndOnlyWhenItWorks(t *testing.T) {
	f := &fakeAPI{v1: v1OK}
	res, err := newResolver(t, f).Resolve(context.Background(), 1, []Cookie{{"a", secret}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Step != "v1 anon" || res.URL != "https://cdn.example/live_x.flv?sign=1" || len(res.Attempts) != 0 {
		t.Errorf("res = %+v", res)
	}
	if strings.Join(f.calls, ",") != "v1" {
		t.Errorf("calls = %v (want only the legacy request)", f.calls)
	}
}

// 2026-12-04: the stream had only HLS-fMP4; the legacy request answered
// 19001012 for 2.5 hours. v2 anonymous gives the fMP4 stream.
func TestFMP4OnlyStreamFallsBackToV2(t *testing.T) {
	f := &fakeAPI{v1: v1NoURL, v2: v2Body(1, []codec{{"fmp4", "hevc", ""}, {"fmp4", "avc", ""}, {"fmp4", "av1", ""}}, nil)}
	res, err := newResolver(t, f).Resolve(context.Background(), 1, []Cookie{{"a", secret}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Step != "v2 anon" || res.Format != "fmp4" || res.Codec != "avc" {
		t.Errorf("res = %+v", res)
	}
	if res.URL != "https://cdn.example/live/fmp4_avc/index?sign=2" {
		t.Errorf("url = %s", res.URL)
	}
	if len(res.Attempts) != 1 || res.Attempts[0].Code != CodeNoPlayURL || res.Attempts[0].Step != "v1 anon" {
		t.Errorf("attempts = %+v", res.Attempts)
	}
	if strings.Join(f.calls, ",") != "v1,v2" {
		t.Errorf("calls = %v (no cookie needed)", f.calls)
	}
}

func TestV2Preference(t *testing.T) {
	cases := []struct {
		streams []codec
		want    string
	}{
		{[]codec{{"fmp4", "avc", ""}, {"ts", "avc", ""}, {"flv", "avc", ""}, {"flv", "hevc", ""}}, "flv/avc"},
		{[]codec{{"fmp4", "avc", ""}, {"ts", "avc", ""}, {"flv", "hevc", ""}}, "ts/avc"},
		{[]codec{{"flv", "hevc", ""}, {"fmp4", "avc", ""}}, "fmp4/avc"},
		{[]codec{{"ts", "hevc", ""}, {"flv", "hevc", ""}}, "flv/hevc"},
		{[]codec{{"fmp4", "av1", ""}}, "fmp4/av1"},
	}
	for _, c := range cases {
		res, a := pickV2(mustV2(t, v2Body(1, c.streams, nil)))
		if a != nil {
			t.Fatalf("%v: %v", c.streams, a)
		}
		if got := res.Format + "/" + res.Codec; got != c.want {
			t.Errorf("%v: got %s want %s", c.streams, got, c.want)
		}
	}
	// A P2P-ish mcdn host is skipped for a regular CDN one of the same stream.
	res, _ := pickV2(mustV2(t, v2Body(1, []codec{{"flv", "avc", "https://xy1x2x3xy.mcdn.bilivideo.cn:4483"}}, nil)))
	if !strings.HasPrefix(res.URL, "https://good.example/") {
		t.Errorf("mcdn not skipped: %s", res.URL)
	}
}

func mustV2(t *testing.T, body string) *v2Data {
	t.Helper()
	var env struct {
		Data v2Data `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatal(err)
	}
	return &env.Data
}

// Live but nothing for anonymous users: the room's bot accounts are tried
// (at most two, empty cookies skipped), and only there is a cookie sent.
func TestCookieStepWhenAnonymousGetsNothing(t *testing.T) {
	f := &fakeAPI{v1: v1NoURL, v2: v2Body(1, nil, nil), v2c: v2Body(1, []codec{{"ts", "avc", ""}}, nil)}
	res, err := newResolver(t, f).Resolve(context.Background(), 1,
		[]Cookie{{"dead", ""}, {"菲娜", secret}, {"b", "other"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Step != "v2 account=菲娜" || res.Format != "ts" {
		t.Errorf("res = %+v", res)
	}
	if got := strings.Join(f.calls, ","); got != "v1,v2,v2+SESSDATA="+secret {
		t.Errorf("calls = %v", got)
	}
}

func TestEverythingFailsNoPlayURL(t *testing.T) {
	f := &fakeAPI{v1: v1NoURL, v2: v2Body(1, nil, nil)}
	_, err := newResolver(t, f).Resolve(context.Background(), 1, []Cookie{{"a", secret}, {"b", secret + "b"}, {"c", "ccc"}})
	var e *Error
	if !errorsAs(err, &e) {
		t.Fatalf("err = %v", err)
	}
	if e.Kind != KindNoPlayURL || e.Code != CodeNoPlayURL || !e.UsedCookie {
		t.Errorf("e = %+v", e)
	}
	// anon v1+v2, then v2+v1 for each of the first two accounts — not the third.
	if len(f.calls) != 6 {
		t.Errorf("calls = %v", f.calls)
	}
	for _, s := range []string{e.Error(), e.Reason()} {
		if strings.Contains(s, secret) || strings.Contains(s, "SESSDATA") {
			t.Errorf("cookie leaked: %s", s)
		}
	}
	if !strings.Contains(e.Reason(), "19001012") || !strings.Contains(e.Reason(), "机器人账号") {
		t.Errorf("reason = %s", e.Reason())
	}
	if !strings.Contains(e.Error(), "v1 anon: 19001012") || !strings.Contains(e.Error(), "v2 account=b") {
		t.Errorf("error = %s", e.Error())
	}
}

func TestOfflineStopsBeforeCookies(t *testing.T) {
	f := &fakeAPI{v1: v1NoURL, v2: v2Body(2, nil, nil)}
	_, err := newResolver(t, f).Resolve(context.Background(), 1, []Cookie{{"a", secret}})
	var e *Error
	if !errorsAs(err, &e) || e.Kind != KindOffline {
		t.Fatalf("err = %v", err)
	}
	if len(f.calls) != 2 {
		t.Errorf("calls = %v", f.calls)
	}
}

func TestRateLimitStopsAtOnce(t *testing.T) {
	f := &fakeAPI{v1: v1RiskCtrl}
	_, err := newResolver(t, f).Resolve(context.Background(), 1, []Cookie{{"a", secret}})
	var e *Error
	if !errorsAs(err, &e) || e.Kind != KindRateLimited || e.Code != -352 {
		t.Fatalf("err = %v", err)
	}
	if len(f.calls) != 1 {
		t.Errorf("calls = %v", f.calls)
	}
	f2 := &fakeAPI{v1: v1NoURL, v2Status: 412, v2: "{}"}
	_, err = newResolver(t, f2).Resolve(context.Background(), 1, []Cookie{{"a", secret}})
	if !errorsAs(err, &e) || e.Kind != KindRateLimited {
		t.Fatalf("412: err = %v", err)
	}
	if len(f2.calls) != 2 {
		t.Errorf("412: calls = %v", f2.calls)
	}
}

func TestRestrictedRooms(t *testing.T) {
	for _, extra := range []map[string]any{
		{"is_locked": true},
		{"encrypted": true, "pwd_verified": false},
		{"is_hidden": true},
	} {
		f := &fakeAPI{v1: v1NoURL, v2: v2Body(1, nil, extra)}
		_, err := newResolver(t, f).Resolve(context.Background(), 1, []Cookie{{"a", secret}})
		var e *Error
		if !errorsAs(err, &e) || e.Kind != KindRestricted {
			t.Fatalf("%v: err = %v", extra, err)
		}
		if !strings.Contains(e.Reason(), "观看限制") {
			t.Errorf("reason = %s", e.Reason())
		}
	}
}

func TestNetworkErrorNoCookies(t *testing.T) {
	f := &fakeAPI{v1Status: 502, v1: "bad gateway", v2Status: 503, v2: "x"}
	_, err := newResolver(t, f).Resolve(context.Background(), 1, []Cookie{{"a", secret}})
	var e *Error
	if !errorsAs(err, &e) || e.Kind != KindNetwork {
		t.Fatalf("err = %v", err)
	}
	if len(f.calls) != 2 {
		t.Errorf("calls = %v", f.calls)
	}
	// Unreachable host: a network error, and the URL is not in the message.
	r := New()
	r.Base = "http://127.0.0.1:1"
	_, err = r.Resolve(context.Background(), 1, nil)
	if !errorsAs(err, &e) || e.Kind != KindNetwork || strings.Contains(e.Error(), "127.0.0.1:1/room") {
		t.Fatalf("unreachable: %v", err)
	}
}

func errorsAs(err error, e **Error) bool {
	x, ok := err.(*Error)
	if ok {
		*e = x
	}
	return ok
}

func TestOverallKind(t *testing.T) {
	cases := []struct {
		tried []Attempt
		kind  Kind
		code  int
	}{
		{[]Attempt{{Kind: KindNetwork}, {Kind: KindNoPlayURL, Msg: "live but playurl_info is null"}}, KindNoPlayURL, 0},
		{[]Attempt{{Kind: KindNoPlayURL, Code: CodeNoPlayURL}, {Kind: KindNoPlayURL}, {Kind: KindOther, Code: -101}}, KindNoPlayURL, CodeNoPlayURL},
		{[]Attempt{{Kind: KindNoPlayURL, Code: CodeNoPlayURL}, {Kind: KindRateLimited, Code: -412}}, KindRateLimited, -412},
		{[]Attempt{{Kind: KindNoPlayURL, Code: CodeNoPlayURL}, {Kind: KindRestricted}, {Kind: KindNoPlayURL}}, KindRestricted, 0},
		{[]Attempt{{Kind: KindNoPlayURL, Code: CodeNoPlayURL}, {Kind: KindOffline}}, KindOffline, 0},
		{[]Attempt{{Kind: KindOther, Code: -400}}, KindOther, -400},
	}
	for i, c := range cases {
		e := finish(c.tried, false)
		if e.Kind != c.kind || e.Code != c.code {
			t.Errorf("case %d: got %s/%d want %s/%d", i, e.Kind, e.Code, c.kind, c.code)
		}
	}
}
