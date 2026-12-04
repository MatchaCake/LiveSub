package health

import (
	"testing"
	"time"
)

func TestStuckAfterThreeMinutesLiveWithoutAudio(t *testing.T) {
	now := time.Date(2026, 12, 4, 20, 4, 9, 0, time.Local)
	tr := New()
	tr.SetClock(func() time.Time { return now })
	changes := 0
	tr.OnChange(func() { changes++ })

	tr.Live(21396545, "团长")
	if r, _ := tr.Get(21396545); !r.Live || r.State != StateStarting || r.Stuck {
		t.Fatalf("just live: %+v", r)
	}
	tr.Failed(21396545, "no_play_url", 19001012, "B站不给…", 10*time.Second)
	now = now.Add(2*time.Minute + 59*time.Second)
	tr.Failed(21396545, "no_play_url", 19001012, "B站不给…", time.Minute)
	r, _ := tr.Get(21396545)
	if r.Stuck || r.State != StateFailing || r.Failures != 2 || r.Code != 19001012 || r.DownSec != 179 {
		t.Fatalf("2:59: %+v", r)
	}
	now = now.Add(time.Second)
	if r, _ := tr.Get(21396545); !r.Stuck {
		t.Fatalf("3:00 not stuck: %+v", r)
	}
	if snap := tr.Snapshot(); len(snap) != 1 || !snap[0].Stuck || snap[0].Name != "团长" {
		t.Fatalf("snapshot: %+v", snap)
	}

	// Audio flows → running, clock and reason cleared.
	tr.Running(21396545)
	r, _ = tr.Get(21396545)
	if r.Stuck || r.State != StateRunning || !r.DownSince.IsZero() || r.Reason != "" || r.Failures != 0 {
		t.Fatalf("running: %+v", r)
	}
	// The pipeline ends (CDN hiccup): a new down clock from now.
	now = now.Add(time.Hour)
	tr.Down(21396545)
	now = now.Add(2 * time.Minute)
	if r, _ := tr.Get(21396545); r.Stuck || r.DownSec != 120 || r.State != StateStarting {
		t.Fatalf("down 2 min: %+v", r)
	}
	now = now.Add(time.Minute)
	if r, _ := tr.Get(21396545); !r.Stuck {
		t.Fatalf("down 3 min: %+v", r)
	}
	// Offline: never stuck; late failures of the old pipeline are ignored.
	tr.Offline(21396545)
	tr.Failed(21396545, "capture", 0, "x", time.Second)
	tr.Running(21396545)
	if r, _ := tr.Get(21396545); r.Live || r.Stuck || r.State != StateOffline || r.Failures != 0 {
		t.Fatalf("offline: %+v", r)
	}
	if changes != 8 { // every call, ignored ones included
		t.Errorf("change callbacks = %d", changes)
	}
}

func TestNilTrackerIsHarmless(t *testing.T) {
	var tr *Tracker
	tr.Live(1, "x")
	tr.Failed(1, "k", 0, "r", time.Second)
	tr.Running(1)
	tr.Down(1)
	tr.Offline(1)
	if _, ok := tr.Get(1); ok || tr.Snapshot() != nil {
		t.Fatal("nil tracker returned state")
	}
}
