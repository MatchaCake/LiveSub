package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/christian-lee/livesub/internal/bot"
	"github.com/christian-lee/livesub/internal/config"
	"github.com/christian-lee/livesub/internal/health"
)

func healthServer(t *testing.T) (*Server, *health.Tracker, *time.Time) {
	cfg := &config.Config{Streamers: []config.StreamerConfig{
		{Name: "向日葵", RoomID: 22959964}, {Name: "团长", RoomID: 21396545},
	}}
	s := &Server{pool: bot.NewPool(), cfg: cfg, streamers: map[string]*streamerRuntime{}, wsBroadch: make(chan struct{}, 1)}
	now := time.Date(2026, 12, 4, 20, 4, 9, 0, time.Local)
	tr := health.New()
	tr.SetClock(func() time.Time { return now })
	s.SetHealth(tr)
	return s, tr, &now
}

func getHealthz(s *Server, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "/healthz", nil)
	req.RemoteAddr = "172.17.0.1:40000" // the docker bridge gateway: every LAN request looks like this
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	s.handleHealthz(w, req)
	return w
}

func TestHealthzReportsStuckRoom(t *testing.T) {
	s, tr, now := healthServer(t)
	w := getHealthz(s, nil)
	var resp HealthzResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &resp) != nil || !resp.OK || len(resp.Rooms) != 2 ||
		resp.Rooms[1].State != health.StateOffline || resp.StuckAfter != 180 {
		t.Fatalf("idle: %d %s", w.Code, w.Body)
	}

	tr.Live(21396545, "团长")
	tr.Failed(21396545, "no_play_url", 19001012, "B站不给这场直播的播放地址", time.Minute)
	*now = now.Add(3 * time.Minute)
	w = getHealthz(s, nil)
	resp = HealthzResponse{}
	if w.Code != 503 || json.Unmarshal(w.Body.Bytes(), &resp) != nil || resp.OK {
		t.Fatalf("stuck: %d %s", w.Code, w.Body)
	}
	r := resp.Rooms[1]
	if !r.Live || !r.Stuck || r.Code != 19001012 || r.Reason == "" || r.Name != "团长" || r.DownSec != 180 {
		t.Errorf("room = %+v", r)
	}

	// The panel shows the same thing on the streamer card while it is live.
	s.SetLive("团长", true)
	states := s.streamerStates(nil)
	if states[1].Pipeline == nil || states[1].Pipeline.Reason == "" || states[0].Pipeline != nil {
		t.Errorf("panel = %+v / %+v", states[0].Pipeline, states[1].Pipeline)
	}
	tr.Running(21396545)
	if states := s.streamerStates(nil); states[1].Pipeline != nil {
		t.Errorf("running room still flagged: %+v", states[1].Pipeline)
	}
}

// The panel is also published through Cloudflare: /healthz is not.
func TestHealthzLANOnly(t *testing.T) {
	s, _, _ := healthServer(t)
	for _, h := range []string{"X-Forwarded-For", "Cf-Connecting-Ip", "X-Real-Ip", "Forwarded", "Cf-Ray", "Cdn-Loop"} {
		if w := getHealthz(s, map[string]string{h: "203.0.113.9"}); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d", h, w.Code)
		}
	}
	req := httptest.NewRequest("GET", "/healthz", nil)
	req.RemoteAddr = "203.0.113.9:5555"
	w := httptest.NewRecorder()
	s.handleHealthz(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("public address: %d", w.Code)
	}
}
