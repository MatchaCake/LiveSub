// Package streamurl asks Bilibili for a live room's stream URL, trying several
// requests in order before giving up, and says in plain words why it failed.
//
// Until 2026-12-04 LiveSub made exactly one request — the legacy
// room/v1/Room/playUrl, anonymous, FLV only (bilibili_stream_lib.GetStreamURL).
// On 2026-12-04 20:04–22:33 that request answered 19001012 「调用bvc-play-url-one出错」
// 303 times in a row for a room that was live, and the whole stream had no
// subtitles. The chain here is (each step only when the previous one failed):
//
//  1. legacy playUrl, anonymous           (what always worked; unchanged URL)
//  2. getRoomPlayInfo v2, anonymous       (what the web player uses: FLV/HLS-TS/HLS-fMP4 × AVC/HEVC)
//  3. getRoomPlayInfo v2 + legacy playUrl with a bot account's cookie
//     (only when 1–2 did not say "offline", "rate limited" or "network down";
//     at most two accounts; the cookie goes in the request header only)
//
// Every failed step is kept in Error.Attempts (step, API code, message — never a
// cookie), so one log line shows what was tried.
package streamurl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// Same UA / Referer as bilibili_stream_lib (and its ffmpeg capture).
	DefaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"
	DefaultReferer   = "https://live.bilibili.com/"
	DefaultBase      = "https://api.live.bilibili.com"

	// CodeNoPlayURL is what the legacy playUrl answers when Bilibili's video
	// cloud has no playable stream for the room: always for an offline /
	// rotating room, and for the whole 2026-12-04 20:04 stream of room 21396545.
	CodeNoPlayURL = 19001012

	maxCookieAccounts = 2
	requestTimeout    = 8 * time.Second
)

// Kind classifies why no URL was found.
type Kind int

const (
	KindOther       Kind = iota
	KindNetwork          // could not reach the API / HTTP 5xx
	KindRateLimited      // -352 / -412 / -509 / HTTP 412, 429: Bilibili refused our requests
	KindNoPlayURL        // the room is live but no play URL is given (19001012 / playurl_info null)
	KindRestricted       // locked / password / hidden room: nobody we have can watch it
	KindOffline          // Bilibili says the room is not live (monitor lag / just ended)
)

func (k Kind) String() string {
	switch k {
	case KindNetwork:
		return "network"
	case KindRateLimited:
		return "rate_limited"
	case KindNoPlayURL:
		return "no_play_url"
	case KindRestricted:
		return "restricted"
	case KindOffline:
		return "offline"
	}
	return "other"
}

// Cookie is a logged-in account usable for the request. SESSDATA is sent in
// the Cookie header only; it never appears in errors or logs.
type Cookie struct {
	Account  string
	SESSDATA string
}

// Attempt is one failed request.
type Attempt struct {
	Step string // "v1 anon", "v2 anon", "v2 account=<name>", …
	Kind Kind
	Code int    // Bilibili API code (0 when the failure is not an API code)
	Msg  string // API message or short error; never contains a cookie
}

func (a Attempt) String() string {
	if a.Code != 0 {
		return fmt.Sprintf("%s: %d %s", a.Step, a.Code, a.Msg)
	}
	return fmt.Sprintf("%s: %s", a.Step, a.Msg)
}

// Error is returned when every step failed.
type Error struct {
	Kind     Kind
	Code     int // the most telling API code (e.g. 19001012), 0 if none
	Attempts []Attempt
	// UsedCookie: an account's cookie was tried too.
	UsedCookie bool
}

func (e *Error) Error() string {
	parts := make([]string, len(e.Attempts))
	for i, a := range e.Attempts {
		parts[i] = a.String()
	}
	return fmt.Sprintf("get stream url: %s (tried %s)", e.Kind, strings.Join(parts, "; "))
}

// Reason is one line for people (panel, alert, WARN log).
func (e *Error) Reason() string {
	switch e.Kind {
	case KindOffline:
		return "B站说这个房间现在没在直播（可能刚下播或刚开播还没就绪）"
	case KindRestricted:
		return "这场直播有观看限制（加锁/加密/隐藏），我们的账号看不了，取不到音频"
	case KindNoPlayURL:
		who := "匿名请求拿不到"
		if e.UsedCookie {
			who = "匿名和机器人账号都拿不到"
		}
		code := ""
		if e.Code != 0 {
			code = fmt.Sprintf("（错误码 %d）", e.Code)
		}
		return fmt.Sprintf("B站不给这场直播的播放地址%s，%s；房间显示在播，但取不到音频", code, who)
	case KindRateLimited:
		return fmt.Sprintf("B站拒绝了我们取播放地址的请求（风控，错误码 %d），稍后会再试", e.Code)
	case KindNetwork:
		return "连不上B站的播放地址接口（网络或B站服务出错），稍后会再试"
	}
	return "取播放地址失败（原因不明，见日志）"
}

// Result is a found URL.
type Result struct {
	URL      string
	Step     string    // which step found it
	Format   string    // "flv", "ts", "fmp4"
	Codec    string    // "avc", "hevc", …
	Attempts []Attempt // the steps that failed before it
}

// Resolver finds stream URLs. The zero value is not usable; use New.
type Resolver struct {
	Base      string
	HTTP      *http.Client
	UserAgent string
	Referer   string
	// SkipLegacy starts at step 2 (stream-test --skip-legacy: exercise the
	// fallback on a room the legacy request still serves).
	SkipLegacy bool
}

func New() *Resolver {
	return &Resolver{Base: DefaultBase, HTTP: &http.Client{Timeout: requestTimeout},
		UserAgent: DefaultUserAgent, Referer: DefaultReferer}
}

// Resolve tries the chain for roomID. cookies may be nil (anonymous only).
func (r *Resolver) Resolve(ctx context.Context, roomID int64, cookies []Cookie) (*Result, error) {
	var tried []Attempt

	// 1. legacy, anonymous — the request that worked for two years.
	if r.SkipLegacy {
		// step 2 directly
	} else if u, a := r.legacy(ctx, roomID, ""); a == nil {
		return &Result{URL: u, Step: "v1 anon", Format: "flv", Codec: "avc"}, nil
	} else {
		a.Step = "v1 anon"
		tried = append(tried, *a)
		if a.Kind == KindRateLimited || ctx.Err() != nil {
			return nil, finish(tried, false)
		}
	}

	// 2. v2, anonymous.
	if res, a := r.v2(ctx, roomID, ""); a == nil {
		res.Step, res.Attempts = "v2 anon", tried
		return res, nil
	} else {
		a.Step = "v2 anon"
		tried = append(tried, *a)
		switch a.Kind {
		case KindOffline, KindRateLimited, KindNetwork:
			return nil, finish(tried, false)
		}
		if ctx.Err() != nil {
			return nil, finish(tried, false)
		}
	}

	// 3. with a logged-in account (login-only / fan-only streams).
	used := false
	n := 0
	for _, c := range cookies {
		if c.SESSDATA == "" {
			continue
		}
		if n == maxCookieAccounts {
			break
		}
		n++
		used = true
		step := "v2 account=" + c.Account
		res, a := r.v2(ctx, roomID, c.SESSDATA)
		if a == nil {
			res.Step, res.Attempts = step, tried
			return res, nil
		}
		a.Step = step
		tried = append(tried, *a)
		if a.Kind == KindRateLimited || a.Kind == KindOffline || ctx.Err() != nil {
			break
		}
		step = "v1 account=" + c.Account
		u, a := r.legacy(ctx, roomID, c.SESSDATA)
		if a == nil {
			return &Result{URL: u, Step: step, Format: "flv", Codec: "avc", Attempts: tried}, nil
		}
		a.Step = step
		tried = append(tried, *a)
		if a.Kind == KindRateLimited || ctx.Err() != nil {
			break
		}
	}
	return nil, finish(tried, used)
}

// finish picks the overall kind: "offline" or "restricted" from any step wins
// (Bilibili told us about the room itself); otherwise the last step that failed
// for a known reason (a later step knows more: 19001012 then -352 = we are
// being refused, not "no URL").
func finish(tried []Attempt, usedCookie bool) *Error {
	e := &Error{Kind: KindOther, Attempts: tried, UsedCookie: usedCookie}
	for _, k := range []Kind{KindOffline, KindRestricted} {
		for _, a := range tried {
			if a.Kind == k && e.Kind == KindOther {
				e.Kind = k
			}
		}
	}
	if e.Kind == KindOther {
		for i := len(tried) - 1; i >= 0; i-- {
			if tried[i].Kind != KindOther {
				e.Kind = tried[i].Kind
				break
			}
		}
	}
	// The code shown to people: 19001012 for "no URL", else the last one of that kind.
	for i := len(tried) - 1; i >= 0; i-- {
		a := tried[i]
		if a.Kind != e.Kind || a.Code == 0 {
			continue
		}
		if e.Code == 0 || a.Code == CodeNoPlayURL {
			e.Code = a.Code
		}
	}
	if e.Kind == KindOther {
		for i := len(tried) - 1; i >= 0 && e.Code == 0; i-- {
			e.Code = tried[i].Code
		}
	}
	return e
}

type envelope struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

// get performs one GET; a non-nil Attempt is a failure (Step filled by caller).
func (r *Resolver) get(ctx context.Context, rawURL, sessdata string) (*envelope, *Attempt) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, &Attempt{Kind: KindOther, Msg: "bad request"}
	}
	req.Header.Set("User-Agent", r.UserAgent)
	req.Header.Set("Referer", r.Referer)
	req.Header.Set("Origin", strings.TrimSuffix(r.Referer, "/"))
	if sessdata != "" {
		req.Header.Set("Cookie", "SESSDATA="+sessdata)
	}
	resp, err := r.HTTP.Do(req)
	if err != nil {
		// net/http errors quote the URL (no cookie in it); keep only the cause.
		msg := "request failed"
		var ue *url.Error
		if errors.As(err, &ue) {
			msg = ue.Err.Error()
		}
		if ctx.Err() != nil {
			msg = "timeout or cancelled"
		}
		return nil, &Attempt{Kind: KindNetwork, Msg: msg}
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusPreconditionFailed || resp.StatusCode == http.StatusTooManyRequests:
		return nil, &Attempt{Kind: KindRateLimited, Code: -resp.StatusCode, Msg: "HTTP " + strconv.Itoa(resp.StatusCode)}
	case resp.StatusCode >= 500:
		return nil, &Attempt{Kind: KindNetwork, Msg: "HTTP " + strconv.Itoa(resp.StatusCode)}
	case resp.StatusCode != http.StatusOK:
		return nil, &Attempt{Kind: KindOther, Msg: "HTTP " + strconv.Itoa(resp.StatusCode)}
	}
	var env envelope
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&env); err != nil {
		return nil, &Attempt{Kind: KindOther, Msg: "bad JSON"}
	}
	if env.Code != 0 {
		return nil, &Attempt{Kind: classifyCode(env.Code), Code: env.Code, Msg: env.Message}
	}
	return &env, nil
}

func classifyCode(code int) Kind {
	switch code {
	case CodeNoPlayURL:
		return KindNoPlayURL
	case -352, -412, -509, -799:
		return KindRateLimited
	case -500, -503:
		return KindNetwork
	}
	return KindOther
}

// legacy: GET /room/v1/Room/playUrl (exactly the request bilibili_stream_lib made).
func (r *Resolver) legacy(ctx context.Context, roomID int64, sessdata string) (string, *Attempt) {
	env, a := r.get(ctx, fmt.Sprintf("%s/room/v1/Room/playUrl?cid=%d&quality=4&platform=web", r.Base, roomID), sessdata)
	if a != nil {
		return "", a
	}
	var data struct {
		Durl []struct {
			URL string `json:"url"`
		} `json:"durl"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil {
		return "", &Attempt{Kind: KindOther, Msg: "bad playUrl data"}
	}
	for _, d := range data.Durl {
		if d.URL != "" {
			return d.URL, nil
		}
	}
	return "", &Attempt{Kind: KindNoPlayURL, Msg: "no durl"}
}

type v2Data struct {
	LiveStatus  int   `json:"live_status"`
	IsLocked    bool  `json:"is_locked"`
	IsHidden    bool  `json:"is_hidden"`
	Encrypted   bool  `json:"encrypted"`
	PwdVerified bool  `json:"pwd_verified"`
	SpecialType []int `json:"all_special_types"`
	PlayurlInfo *struct {
		Playurl *struct {
			Stream []struct {
				ProtocolName string `json:"protocol_name"`
				Format       []struct {
					FormatName string `json:"format_name"`
					Codec      []struct {
						CodecName string `json:"codec_name"`
						CurrentQn int    `json:"current_qn"`
						BaseURL   string `json:"base_url"`
						URLInfo   []struct {
							Host  string `json:"host"`
							Extra string `json:"extra"`
						} `json:"url_info"`
					} `json:"codec"`
				} `json:"format"`
			} `json:"stream"`
		} `json:"playurl"`
	} `json:"playurl_info"`
}

// v2: GET /xlive/web-room/v2/index/getRoomPlayInfo with every protocol, format
// and codec the web player asks for; picks the stream ffmpeg reads best.
func (r *Resolver) v2(ctx context.Context, roomID int64, sessdata string) (*Result, *Attempt) {
	u := fmt.Sprintf("%s/xlive/web-room/v2/index/getRoomPlayInfo?room_id=%d&protocol=0,1&format=0,1,2&codec=0,1&qn=0&platform=web&ptype=8&dolby=5&panorama=1", r.Base, roomID)
	env, a := r.get(ctx, u, sessdata)
	if a != nil {
		return nil, a
	}
	var d v2Data
	if err := json.Unmarshal(env.Data, &d); err != nil {
		return nil, &Attempt{Kind: KindOther, Msg: "bad getRoomPlayInfo data"}
	}
	return pickV2(&d)
}

func pickV2(d *v2Data) (*Result, *Attempt) {
	switch {
	case d.LiveStatus != 1:
		return nil, &Attempt{Kind: KindOffline, Msg: fmt.Sprintf("live_status=%d", d.LiveStatus)}
	case d.IsLocked:
		return nil, &Attempt{Kind: KindRestricted, Msg: "room locked"}
	case d.Encrypted && !d.PwdVerified:
		return nil, &Attempt{Kind: KindRestricted, Msg: "password room"}
	}
	if d.PlayurlInfo == nil || d.PlayurlInfo.Playurl == nil {
		msg := "live but playurl_info is null"
		if d.IsHidden {
			return nil, &Attempt{Kind: KindRestricted, Msg: msg + " (room hidden)"}
		}
		if len(d.SpecialType) > 0 {
			msg += fmt.Sprintf(" (all_special_types=%v)", d.SpecialType)
		}
		return nil, &Attempt{Kind: KindNoPlayURL, Msg: msg}
	}
	type cand struct {
		rank          int
		url, fmt, cdc string
	}
	var cs []cand
	for _, s := range d.PlayurlInfo.Playurl.Stream {
		for _, f := range s.Format {
			for _, c := range f.Codec {
				var host, extra string
				for i, ui := range c.URLInfo {
					// Prefer a regular CDN host over the P2P-ish "mcdn" ones.
					if i == 0 || (strings.Contains(host, ".mcdn.") && !strings.Contains(ui.Host, ".mcdn.")) {
						host, extra = ui.Host, ui.Extra
					}
				}
				if host == "" || c.BaseURL == "" {
					continue
				}
				cs = append(cs, cand{rank: rankOf(f.FormatName, c.CodecName), url: host + c.BaseURL + extra, fmt: f.FormatName, cdc: c.CodecName})
			}
		}
	}
	if len(cs) == 0 {
		return nil, &Attempt{Kind: KindNoPlayURL, Msg: "live but no stream in playurl_info"}
	}
	sort.SliceStable(cs, func(i, j int) bool { return cs[i].rank < cs[j].rank })
	return &Result{URL: cs[0].url, Format: cs[0].fmt, Codec: cs[0].cdc}, nil
}

// rankOf: FLV first (what the capture has always read), then HLS-TS, then
// HLS-fMP4; AVC before HEVC before anything else. Audio is AAC in all of them.
func rankOf(format, codec string) int {
	f, c := 3, 2
	switch format {
	case "flv":
		f = 0
	case "ts":
		f = 1
	case "fmp4":
		f = 2
	}
	switch codec {
	case "avc":
		c = 0
	case "hevc":
		c = 1
	}
	return c*10 + f
}
