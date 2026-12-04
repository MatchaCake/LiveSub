package web

import (
	"encoding/json"
	"net"
	"net/http"
	"time"

	"github.com/christian-lee/livesub/internal/health"
)

// SetHealth wires the per-room pipeline health (panel hint, /healthz).
func (s *Server) SetHealth(t *health.Tracker) {
	s.mu.Lock()
	s.health = t
	s.mu.Unlock()
	if t != nil {
		t.OnChange(s.BroadcastStatus)
	}
}

// pipelineView is the panel's per-streamer pipeline state; nil when nothing to
// say (room offline, or live and running).
// Caller holds s.mu (read).
func (s *Server) pipelineView(roomID int64) *health.Room {
	if s.health == nil {
		return nil
	}
	r, ok := s.health.Get(roomID)
	if !ok || !r.Live || r.State == health.StateRunning {
		return nil
	}
	return &r
}

// HealthzResponse is GET /healthz: every configured room's pipeline state.
// Read by ~/worker-runs/bin/jobs/livesub-pipeline-watch.py on the Mac mini.
type HealthzResponse struct {
	OK         bool          `json:"ok"` // false when any live room is stuck
	Time       time.Time     `json:"time"`
	StuckAfter int           `json:"stuck_after_sec"`
	Rooms      []health.Room `json:"rooms"`
}

// handleHealthz serves the room states to the LAN only: no login, but no
// request that came through a proxy (the panel is also published through one)
// and no non-private client address. Holds nothing secret (room names and
// live states are public on Bilibili). 200 when fine, 503 when a room is stuck.
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if !directLANRequest(r) {
		http.NotFound(w, r)
		return
	}
	s.mu.RLock()
	t := s.health
	resp := HealthzResponse{OK: true, Time: time.Now(), Rooms: []health.Room{}}
	if t != nil {
		resp.StuckAfter = int(t.StuckAfter / time.Second)
	}
	for _, sc := range s.cfg.Streamers {
		room := health.Room{Name: sc.Name, RoomID: sc.RoomID, State: health.StateOffline}
		if v, ok := t.Get(sc.RoomID); ok {
			room = v
			room.Name = sc.Name
		}
		if room.Stuck {
			resp.OK = false
		}
		resp.Rooms = append(resp.Rooms, room)
	}
	s.mu.RUnlock()

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if !resp.OK {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func directLANRequest(r *http.Request) bool {
	for _, h := range []string{"X-Forwarded-For", "X-Real-Ip", "Cf-Connecting-Ip", "Forwarded", "True-Client-Ip",
		"Cf-Ray", "Cdn-Loop", "Cf-Visitor", "X-Forwarded-Proto", "X-Forwarded-Host"} {
		if r.Header.Get(h) != "" {
			return false
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate())
}
