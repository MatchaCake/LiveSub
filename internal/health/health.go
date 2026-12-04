// Package health keeps, per room, whether the audio pipeline of a live room is
// actually running, and since when it is not. The web server shows it on the
// panel (/api/status) and exposes it to the LAN on /healthz, where the Mac mini
// job livesub-pipeline-watch.py turns "live for 3 minutes without audio" into
// one Telegram alert (and one when it recovers).
package health

import (
	"sort"
	"sync"
	"time"
)

// DefaultStuckAfter: a live room whose pipeline has not been running for this
// long is "stuck" (alert-worthy). One stream-URL retry cycle is ≤ 5 min; this
// is about the 4th attempt.
const DefaultStuckAfter = 3 * time.Minute

// Pipeline states.
const (
	StateOffline  = "offline"  // room not live
	StateStarting = "starting" // live, pipeline being (re)started, no failure yet
	StateRunning  = "running"  // audio has been flowing for a while
	StateFailing  = "failing"  // live, last attempt failed, retrying
)

// Room is one room's view (also the JSON of /healthz and /api/status).
type Room struct {
	Name      string    `json:"name"`
	RoomID    int64     `json:"room_id"`
	Live      bool      `json:"live"`
	LiveSince time.Time `json:"live_since,omitzero"`
	State     string    `json:"state"`
	// DownSince: since when a live room has had no running pipeline (zero when running/offline).
	DownSince time.Time `json:"down_since,omitzero"`
	DownSec   int       `json:"down_sec"`
	// Stuck: live and down for at least the stuck threshold — alert.
	Stuck      bool      `json:"stuck"`
	ReasonKind string    `json:"reason_kind,omitempty"` // e.g. no_play_url, restricted, capture
	Code       int       `json:"code,omitempty"`        // Bilibili API code if any
	Reason     string    `json:"reason,omitempty"`      // one line for people
	Failures   int       `json:"failures,omitempty"`    // failed attempts since down
	LastTry    time.Time `json:"last_try,omitzero"`
	NextTry    time.Time `json:"next_try,omitzero"`
	RunningAt  time.Time `json:"running_since,omitzero"`
}

// Tracker is safe for concurrent use. A nil *Tracker ignores every call.
type Tracker struct {
	mu         sync.Mutex
	rooms      map[int64]*Room
	now        func() time.Time
	onChange   func()
	StuckAfter time.Duration
}

// OnChange registers fn, called (outside the lock) after every state change —
// the web server pushes the panel status with it.
func (t *Tracker) OnChange(fn func()) {
	t.mu.Lock()
	t.onChange = fn
	t.mu.Unlock()
}

// update runs fn under the lock, then the change callback.
func (t *Tracker) update(fn func()) {
	t.mu.Lock()
	fn()
	cb := t.onChange
	t.mu.Unlock()
	if cb != nil {
		cb()
	}
}

func New() *Tracker {
	return &Tracker{rooms: map[int64]*Room{}, now: time.Now, StuckAfter: DefaultStuckAfter}
}

// SetClock is for tests.
func (t *Tracker) SetClock(now func() time.Time) { t.now = now }

func (t *Tracker) room(id int64, name string) *Room {
	r := t.rooms[id]
	if r == nil {
		r = &Room{RoomID: id, State: StateOffline}
		t.rooms[id] = r
	}
	if name != "" {
		r.Name = name
	}
	return r
}

// Live: the room went live (a new stream session). Resets everything.
func (t *Tracker) Live(id int64, name string) {
	if t == nil {
		return
	}
	t.update(func() {
		now := t.now()
		r := t.room(id, name)
		*r = Room{Name: r.Name, RoomID: id, Live: true, LiveSince: now, State: StateStarting, DownSince: now}
	})
}

// Offline: the room went offline.
func (t *Tracker) Offline(id int64) {
	if t == nil {
		return
	}
	t.update(func() {
		r := t.room(id, "")
		*r = Room{Name: r.Name, RoomID: id, State: StateOffline}
	})
}

// Running: audio has been flowing (the pipeline is healthy).
func (t *Tracker) Running(id int64) {
	if t == nil {
		return
	}
	t.update(func() {
		r := t.room(id, "")
		if !r.Live {
			return
		}
		now := t.now()
		r.State, r.RunningAt = StateRunning, now
		r.DownSince, r.Failures, r.ReasonKind, r.Code, r.Reason, r.NextTry = time.Time{}, 0, "", 0, "", time.Time{}
	})
}

// Down: the running pipeline ended (it will be restarted). Starts the down
// clock if it is not already running; keeps an earlier failure reason.
func (t *Tracker) Down(id int64) {
	if t == nil {
		return
	}
	t.update(func() {
		r := t.room(id, "")
		if !r.Live {
			return
		}
		if r.DownSince.IsZero() {
			r.DownSince = t.now()
		}
		if r.State == StateRunning {
			r.State = StateStarting
		}
	})
}

// Failed: one attempt to start the pipeline failed.
func (t *Tracker) Failed(id int64, kind string, code int, reason string, retryIn time.Duration) {
	if t == nil {
		return
	}
	t.update(func() {
		r := t.room(id, "")
		if !r.Live {
			return
		}
		now := t.now()
		if r.DownSince.IsZero() {
			r.DownSince = now
		}
		r.State = StateFailing
		r.ReasonKind, r.Code, r.Reason = kind, code, reason
		r.Failures++
		r.LastTry = now
		r.NextTry = time.Time{}
		if retryIn > 0 {
			r.NextTry = now.Add(retryIn)
		}
	})
}

// Get returns one room's view.
func (t *Tracker) Get(id int64) (Room, bool) {
	if t == nil {
		return Room{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.rooms[id]
	if !ok {
		return Room{}, false
	}
	return t.view(r), true
}

// Snapshot returns every room, ordered by room id.
func (t *Tracker) Snapshot() []Room {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]Room, 0, len(t.rooms))
	for _, r := range t.rooms {
		out = append(out, t.view(r))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RoomID < out[j].RoomID })
	return out
}

func (t *Tracker) view(r *Room) Room {
	v := *r
	if v.Live && !v.DownSince.IsZero() {
		d := t.now().Sub(v.DownSince)
		v.DownSec = int(d / time.Second)
		v.Stuck = d >= t.StuckAfter
	}
	return v
}
