package agent

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/christian-lee/livesub/internal/config"
	"github.com/christian-lee/livesub/internal/health"
	"github.com/christian-lee/livesub/internal/streamurl"
)

func noURL() *streamurl.Error {
	return &streamurl.Error{Kind: streamurl.KindNoPlayURL, Code: streamurl.CodeNoPlayURL,
		Attempts: []streamurl.Attempt{{Step: "v1 anon", Kind: streamurl.KindNoPlayURL, Code: streamurl.CodeNoPlayURL}}}
}

// 30 s × 303 attempts on 2026-12-04; now 10 s, 30 s, 1, 2, 4, 5, 5, … min.
func TestURLBackoffSequenceAndNews(t *testing.T) {
	u := &urlRetry{}
	now := time.Now()
	var waits []time.Duration
	var news []bool
	for i := 0; i < 8; i++ {
		e := noURL()
		if i == 6 {
			e = &streamurl.Error{Kind: streamurl.KindRateLimited, Code: -352}
		}
		w, n := u.failed(e, now)
		waits, news = append(waits, w), append(news, n)
	}
	want := []time.Duration{10 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute,
		4 * time.Minute, 5 * time.Minute, 5 * time.Minute, 5 * time.Minute}
	for i := range want {
		if waits[i] != want[i] {
			t.Errorf("wait %d = %v, want %v", i, waits[i], want[i])
		}
	}
	// WARN for the first failure and for each change of reason; INFO otherwise.
	wantNews := []bool{true, false, false, false, false, false, true, true}
	for i := range wantNews {
		if news[i] != wantNews[i] {
			t.Errorf("news %d = %v, want %v", i, news[i], wantNews[i])
		}
	}
	// 2.5 hours of a stream with no URL: ~35 attempts instead of 303.
	u.reset()
	var total time.Duration
	n := 0
	for total < 150*time.Minute {
		w, _ := u.failed(noURL(), now)
		total += w
		n++
	}
	if n > 40 {
		t.Errorf("%d attempts in 2.5 h", n)
	}
	if u.backoff != nil || u.fails != n {
		t.Errorf("reset lost state: %+v", u)
	}
}

// A room live without a stream URL: Run retries on the backoff, reports
// "failing" with the reason, never starts a capture, stops with ctx.
func TestRunReportsURLFailuresAndBacksOff(t *testing.T) {
	tr := health.New()
	tr.Live(7, "团长")
	a := New(config.StreamerConfig{Name: "团长", RoomID: 7}, nil, nil)
	a.WithHealth(tr)
	a.urlBackoff = []time.Duration{20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond}
	var mu sync.Mutex
	var at []time.Time
	ctx, cancel := context.WithCancel(context.Background())
	a.resolveURL = func(context.Context) (*streamurl.Result, error) {
		mu.Lock()
		defer mu.Unlock()
		at = append(at, time.Now())
		if len(at) == 4 {
			cancel()
		}
		return nil, noURL()
	}
	a.capture = func(context.Context, string) (io.ReadCloser, error) {
		t.Error("capture started without a URL")
		return nil, io.EOF
	}
	if err := a.Run(ctx); err != context.Canceled {
		t.Fatalf("Run = %v", err)
	}
	if len(at) != 4 {
		t.Fatalf("attempts = %d", len(at))
	}
	for i, want := range []time.Duration{20, 40, 80} {
		if gap := at[i+1].Sub(at[i]); gap < want*time.Millisecond {
			t.Errorf("gap %d = %v, want ≥ %vms", i, gap, want)
		}
	}
	r, _ := tr.Get(7)
	if r.State != health.StateFailing || r.Failures != 3 || r.Code != streamurl.CodeNoPlayURL ||
		r.ReasonKind != "no_play_url" || !strings.Contains(r.Reason, "19001012") {
		t.Errorf("health = %+v", r)
	}
}

// Audio flowing for runningAfter marks the room running; a capture that
// delivers nothing does not.
func TestWatchRunning(t *testing.T) {
	for _, bytes := range []int{0, 3200} {
		tr := health.New()
		tr.Live(9, "x")
		a := New(config.StreamerConfig{Name: "x", RoomID: 9}, nil, nil)
		a.WithHealth(tr)
		a.runningAfter = 30 * time.Millisecond
		cr := &countingReader{ReadCloser: io.NopCloser(strings.NewReader(strings.Repeat("\x00", bytes)))}
		stop, healthy := a.watchRunning(context.Background(), cr)
		io.Copy(io.Discard, cr)
		time.Sleep(80 * time.Millisecond)
		stop()
		stop() // idempotent
		r, _ := tr.Get(9)
		if got := healthy.Load(); got != (bytes > 0) || (r.State == health.StateRunning) != (bytes > 0) {
			t.Errorf("bytes=%d: healthy=%v state=%s", bytes, got, r.State)
		}
	}
	// Stopped before the timer (pipeline ended in 3 s): never running.
	tr := health.New()
	tr.Live(9, "x")
	a := New(config.StreamerConfig{Name: "x", RoomID: 9}, nil, nil)
	a.WithHealth(tr)
	a.runningAfter = 50 * time.Millisecond
	cr := &countingReader{ReadCloser: io.NopCloser(strings.NewReader("abc"))}
	io.Copy(io.Discard, cr)
	stop, healthy := a.watchRunning(context.Background(), cr)
	stop()
	time.Sleep(80 * time.Millisecond)
	if r, _ := tr.Get(9); healthy.Load() || r.State == health.StateRunning {
		t.Errorf("stopped early but running: %+v", r)
	}
}

// Running, then the CDN stops sending while ffmpeg stays alive: reported as
// stalled (failing, so the 3-minute alert can fire), and running again when
// audio comes back.
func TestWatchRunningStall(t *testing.T) {
	tr := health.New()
	tr.Live(9, "x")
	a := New(config.StreamerConfig{Name: "x", RoomID: 9}, nil, nil)
	a.WithHealth(tr)
	a.runningAfter = 20 * time.Millisecond
	a.stallAfter = 150 * time.Millisecond
	pr, pw := io.Pipe()
	cr := &countingReader{ReadCloser: pr}
	go io.Copy(io.Discard, cr)
	stop, healthy := a.watchRunning(context.Background(), cr)
	defer stop()
	defer pw.Close()
	pw.Write(make([]byte, 320))
	waitState := func(want string) health.Room {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if r, _ := tr.Get(9); r.State == want {
				return r
			}
			time.Sleep(5 * time.Millisecond)
		}
		r, _ := tr.Get(9)
		t.Fatalf("state = %s, want %s (%+v)", r.State, want, r)
		return r
	}
	waitState(health.StateRunning)
	r := waitState(health.StateFailing) // nothing written for 150 ms
	if r.ReasonKind != "stalled" || r.DownSince.IsZero() || !r.NextTry.IsZero() || !healthy.Load() {
		t.Errorf("stalled: %+v", r)
	}
	pw.Write(make([]byte, 320))
	waitState(health.StateRunning)
}
