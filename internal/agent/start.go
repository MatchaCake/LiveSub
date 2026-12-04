package agent

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"time"

	stream "github.com/MatchaCake/bilibili_stream_lib"
	"github.com/christian-lee/livesub/internal/health"
	"github.com/christian-lee/livesub/internal/streamurl"
)

// Starting a room's pipeline: stream URL (with fallbacks), retry pacing, and
// reporting whether audio is flowing (panel + /healthz → Mac alert job).

// DefaultURLBackoff is the wait after the 1st, 2nd, … consecutive failure to
// get a stream URL; the last value repeats. The first retry is quick (a stream
// that has just started may not be playable yet), then it backs off to 5 min:
// a 2.5-hour stream Bilibili never gives a URL for costs ~35 attempts instead
// of 303.
var DefaultURLBackoff = []time.Duration{10 * time.Second, 30 * time.Second, time.Minute,
	2 * time.Minute, 4 * time.Minute, 5 * time.Minute}

// defaultRunningAfter: audio flowing this long = the pipeline is running.
const defaultRunningAfter = 20 * time.Second

// WithStreamCookies gives the stream-URL lookup the logged-in accounts it may
// use when the anonymous requests fail (the room's own output accounts).
// fn is called on every lookup, so refreshed / expired cookies are picked up.
func (a *Agent) WithStreamCookies(fn func() []streamurl.Cookie) *Agent {
	a.cookies = fn
	return a
}

// WithHealth reports the pipeline state of this room to t.
func (a *Agent) WithHealth(t *health.Tracker) *Agent {
	a.health = t
	return a
}

func (a *Agent) resolve(ctx context.Context) (*streamurl.Result, error) {
	if a.resolveURL != nil {
		return a.resolveURL(ctx)
	}
	var cookies []streamurl.Cookie
	if a.cookies != nil {
		cookies = a.cookies()
	}
	return streamurl.New().Resolve(ctx, a.streamer.RoomID, cookies)
}

func (a *Agent) captureAudio(ctx context.Context, url string) (io.ReadCloser, error) {
	if a.capture != nil {
		return a.capture(ctx, url)
	}
	return stream.CaptureAudio(ctx, url, nil)
}

// urlRetry paces and logs consecutive stream-URL failures of one room.
type urlRetry struct {
	backoff []time.Duration
	fails   int
	since   time.Time // first failure of the current run
	lastKey string    // kind/code of the last failure (a change is logged at WARN)
	stuck   bool      // the "no audio for N minutes" ERROR was logged
}

// failed records one failure and returns the wait before the next attempt and
// whether this failure is news (first one, or a different reason).
func (u *urlRetry) failed(e *streamurl.Error, now time.Time) (wait time.Duration, news bool) {
	key := e.Kind.String() + "/" + itoa(e.Code)
	if u.fails == 0 {
		u.since = now
	}
	news = u.fails == 0 || key != u.lastKey
	u.lastKey = key
	b := u.backoff
	if len(b) == 0 {
		b = DefaultURLBackoff
	}
	wait = b[min(u.fails, len(b)-1)]
	u.fails++
	return wait, news
}

func (u *urlRetry) reset() { *u = urlRetry{backoff: u.backoff} }

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// logURLFailure logs one failed stream-URL lookup: WARN when it is news, INFO
// for the same reason again, ERROR once when the room has been live without
// audio past the stuck threshold.
func (a *Agent) logURLFailure(u *urlRetry, e *streamurl.Error, wait time.Duration, news bool, now time.Time) {
	name := a.streamer.Name
	down := now.Sub(u.since).Round(time.Second)
	if news {
		slog.Warn("cannot get stream URL", "name", name, "reason", e.Reason(), "kind", e.Kind.String(),
			"code", e.Code, "tried", e.Error(), "failures", u.fails, "retry_in", wait)
	} else {
		slog.Info("still cannot get stream URL", "name", name, "kind", e.Kind.String(), "code", e.Code,
			"failures", u.fails, "down_for", down, "retry_in", wait)
	}
	stuckAfter := health.DefaultStuckAfter
	if a.health != nil {
		stuckAfter = a.health.StuckAfter
	}
	if !u.stuck && now.Sub(u.since) >= stuckAfter {
		u.stuck = true
		slog.Error("room is live but its audio cannot be fetched", "name", name, "room", a.streamer.RoomID,
			"reason", e.Reason(), "down_for", down, "failures", u.fails)
	}
}

// countingReader counts the audio bytes read and when the last ones came.
type countingReader struct {
	io.ReadCloser
	n    atomic.Int64
	last atomic.Int64 // UnixNano of the last non-empty read
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	if n > 0 {
		c.n.Add(int64(n))
		c.last.Store(time.Now().UnixNano())
	}
	return n, err
}

// defaultStallAfter: a running pipeline with no audio for this long is
// reported down (ffmpeg alive but the CDN stopped sending): the panel and the
// alert see it although the pipeline has not ended.
const defaultStallAfter = 60 * time.Second

// watchRunning reports the pipeline's audio to the health tracker, checking
// every second: running once audio has flowed and the pipeline is
// runningAfter old; down (with a reason) while no audio came for stallAfter;
// running again when it comes back. Returns a stop func; healthy reports
// whether it was ever running.
func (a *Agent) watchRunning(ctx context.Context, cr *countingReader) (stop func(), healthy *atomic.Bool) {
	healthy = &atomic.Bool{}
	after := a.runningAfter
	if after <= 0 {
		after = defaultRunningAfter
	}
	stall := a.stallAfter
	if stall <= 0 {
		stall = defaultStallAfter
	}
	tick := min(time.Second, after/2)
	start := time.Now()
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(tick)
		defer t.Stop()
		running, stalled := false, false
		for {
			select {
			case <-t.C:
			case <-done:
				return
			case <-ctx.Done():
				return
			}
			now := time.Now()
			if cr.n.Load() == 0 || now.Sub(start) < after {
				continue
			}
			quiet := now.Sub(time.Unix(0, cr.last.Load()))
			switch {
			case quiet >= stall && !stalled && running:
				stalled = true
				a.health.Down(a.streamer.RoomID)
				a.health.Failed(a.streamer.RoomID, "stalled", 0,
					"直播音频卡住了（ffmpeg 还在，但已经 "+itoa(int(quiet/time.Second))+" 秒没有数据）", 0)
				slog.Warn("audio stalled", "name", a.streamer.Name, "quiet", quiet.Round(time.Second))
			case quiet < stall && (!running || stalled):
				if stalled {
					slog.Info("audio flowing again", "name", a.streamer.Name)
				}
				running, stalled = true, false
				healthy.Store(true)
				a.health.Running(a.streamer.RoomID)
			}
		}
	}()
	var once atomic.Bool
	return func() {
		if once.CompareAndSwap(false, true) {
			close(done)
		}
	}, healthy
}
