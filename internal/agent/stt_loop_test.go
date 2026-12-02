package agent

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/christian-lee/livesub/internal/config"
	"github.com/christian-lee/livesub/internal/stt"
	"github.com/gorilla/websocket"
)

// fakeGoogle fails with err() while it returns non-nil; otherwise it emits one
// final "google" and ends like a 305 s rotation.
type fakeGoogle struct{ err func() error }

func (g *fakeGoogle) SetLockThreshold(int) {}
func (g *fakeGoogle) Close() error         { return nil }
func (g *fakeGoogle) Stream(ctx context.Context, audio io.Reader, results chan<- stt.StreamResult) error {
	if err := g.err(); err != nil {
		return err
	}
	buf := make([]byte, 3200)
	for range 5 {
		if _, err := audio.Read(buf); err != nil {
			return nil
		}
	}
	results <- stt.StreamResult{Text: "google", IsFinal: true, Language: "ja-jp"}
	return errors.New("rpc error: code = OutOfRange desc = Exceeded maximum allowed stream duration of 305 seconds.")
}

// fakeAppleServer counts sessions and emits a final "apple" every 5 audio chunks.
func fakeAppleServer(t *testing.T, sessions *atomic.Int32) *httptest.Server {
	up := websocket.Upgrader{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		sessions.Add(1)
		_ = c.WriteJSON(map[string]any{"type": "ready", "engine": "fake"})
		n := 0
		for {
			mt, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			if mt == websocket.TextMessage && strings.Contains(string(data), `"end"`) {
				_ = c.WriteJSON(map[string]any{"type": "done", "reason": "end"})
				return
			}
			if n++; n%5 == 0 {
				_ = c.WriteJSON(map[string]any{"type": "final", "text": "apple"})
			}
		}
	}))
}

type silence struct{}

func (silence) Read(p []byte) (int, error) {
	time.Sleep(5 * time.Millisecond)
	n := min(len(p), 3200)
	clear(p[:n])
	return n, nil
}

func testAgent(appleURL string, googleErr func() error, probeErr func() error) *Agent {
	a := &Agent{streamer: config.StreamerConfig{Name: "t", SourceLang: "ja-JP"}}
	a.newPrimary = func(context.Context) (primaryRecognizer, error) { return &fakeGoogle{err: googleErr}, nil }
	a.probePrimary = func(context.Context) error { return probeErr() }
	a.minBackoff = 10 * time.Millisecond
	a.backup = &stt.AppleSTT{URL: appleURL, Secret: "s", Language: "ja-JP", Segment: 300 * time.Millisecond, DialTimeout: time.Second}
	a.failover = stt.NewFailover(stt.FailoverPolicy{FailMin: time.Millisecond, ProbeInterval: 50 * time.Millisecond, BackupCooldown: 300 * time.Millisecond})
	return a
}

// sequence records final texts, collapsing repeats: "google apple google".
type sequence struct {
	mu  sync.Mutex
	seq []string
}

func (s *sequence) add(t string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.seq) == 0 || s.seq[len(s.seq)-1] != t {
		s.seq = append(s.seq, t)
	}
}
func (s *sequence) String() string { s.mu.Lock(); defer s.mu.Unlock(); return strings.Join(s.seq, " ") }

func run(t *testing.T, a *Agent, until func(string) bool) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ch := make(chan stt.StreamResult, 100)
	done := make(chan struct{})
	go func() { defer close(done); a.runSTT(ctx, silence{}, ch) }()
	var s sequence
	for {
		select {
		case r := <-ch:
			if r.IsFinal {
				s.add(r.Text)
				if until(s.String()) {
					cancel()
					<-done
					return s.String()
				}
			}
		case <-ctx.Done():
			<-done
			t.Fatalf("timed out; finals so far: %q", s.String())
		}
	}
}

func TestFailoverToBackupAndBack(t *testing.T) {
	var sessions atomic.Int32
	srv := fakeAppleServer(t, &sessions)
	defer srv.Close()
	var down atomic.Bool
	unavailable := errors.New("rpc error: code = Unavailable desc = connection refused")
	googleErr := func() error {
		if down.Load() {
			return unavailable
		}
		return nil
	}
	a := testAgent("ws"+strings.TrimPrefix(srv.URL, "http"), googleErr, googleErr)
	got := run(t, a, func(s string) bool {
		if s == "google" {
			down.Store(true) // outage starts after Google worked once
		}
		if strings.HasSuffix(s, "google apple") {
			go func() { time.Sleep(200 * time.Millisecond); down.Store(false) }() // ... and ends
		}
		return strings.HasSuffix(s, "google apple google")
	})
	if got != "google apple google" {
		t.Fatalf("finals = %q", got)
	}
}

// The backup is down too (Mac mini off): the pipeline keeps retrying Google and
// recovers by itself as soon as Google is back.
func TestBackupUnreachableKeepsRetryingGoogle(t *testing.T) {
	var calls atomic.Int32
	googleErr := func() error {
		if calls.Add(1) <= 8 {
			return errors.New("rpc error: code = Unavailable desc = connection refused")
		}
		return nil
	}
	a := testAgent("ws://127.0.0.1:1/v1/stream", googleErr, googleErr)
	got := run(t, a, func(s string) bool { return s == "google" })
	if got != "google" {
		t.Fatalf("finals = %q", got)
	}
	if calls.Load() < 9 {
		t.Fatalf("Google retried only %d times", calls.Load())
	}
}

// With every output paused no audio is sent and Google times the stream out:
// that is not an outage and must never move the pipeline to the backup.
func TestAudioTimeoutDoesNotFailOver(t *testing.T) {
	var sessions atomic.Int32
	srv := fakeAppleServer(t, &sessions)
	defer srv.Close()
	var calls atomic.Int32
	googleErr := func() error {
		if calls.Add(1) <= 6 {
			return errors.New("rpc error: code = OutOfRange desc = Audio Timeout Error: Long duration elapsed without audio.")
		}
		return nil
	}
	a := testAgent("ws"+strings.TrimPrefix(srv.URL, "http"), googleErr, googleErr)
	a.minBackoff = time.Millisecond
	run(t, a, func(s string) bool { return s == "google" })
	if n := sessions.Load(); n != 0 {
		t.Fatalf("backup used %d times for audio timeouts", n)
	}
}

// No backup configured: unchanged behaviour (Google only, failures retried).
func TestNoBackupConfigured(t *testing.T) {
	var calls atomic.Int32
	a := &Agent{streamer: config.StreamerConfig{Name: "t", SourceLang: "ja-JP"}, minBackoff: time.Millisecond}
	a.newPrimary = func(context.Context) (primaryRecognizer, error) {
		return &fakeGoogle{err: func() error {
			if calls.Add(1) <= 5 {
				return errors.New("rpc error: code = Unavailable")
			}
			return nil
		}}, nil
	}
	if got := run(t, a, func(s string) bool { return s == "google" }); got != "google" {
		t.Fatalf("finals = %q", got)
	}
	if a.WithFallback(config.STTFallbackConfig{Enabled: false, URL: "ws://x", Secret: "s"}, "s").backup != nil {
		t.Fatal("disabled fallback must not configure a backup")
	}
	if a.WithFallback(config.STTFallbackConfig{Enabled: true, URL: "ws://x"}, "").backup != nil {
		t.Fatal("fallback without a secret must not configure a backup")
	}
}

// A stream's reader that outlived its stream (blocked while paused) must never
// take audio meant for the next stream.
func TestAudioPumpStaleViewTakesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pr, pw := io.Pipe()
	p := newAudioPump(ctx, pr)

	stale := p.reader()
	staleGot := make(chan int, 1)
	go func() { // blocked in Read like a feeder goroutine during a pause
		n, _ := stale.Read(make([]byte, 3200))
		staleGot <- n
	}()
	time.Sleep(20 * time.Millisecond)
	stale.close() // its stream ended

	live := p.reader()
	go func() { _, _ = pw.Write([]byte("abcd")) }()
	buf := make([]byte, 3200)
	n, err := live.Read(buf)
	if err != nil || string(buf[:n]) != "abcd" {
		t.Fatalf("live view got %q, %v", buf[:n], err)
	}
	if n := <-staleGot; n != 0 {
		t.Fatalf("stale view took %d bytes", n)
	}
	pw.Close()
	if _, err := live.Read(buf); err != io.EOF {
		t.Fatalf("after audio EOF: %v", err)
	}
}

// speechLoop serves 1 s of tone + 0.7 s of silence, repeated, at ~20× real time:
// something the DeepSeek segmenter cuts into one segment per burst.
type speechLoop struct {
	pcm []byte
	off int
}

func newSpeechLoop() *speechLoop {
	n := 16000
	b := make([]byte, 2*(n+n*7/10))
	for i := range n {
		v := int16(0.3 * 32767 * math.Sin(2*math.Pi*300*float64(i)/16000))
		binary.LittleEndian.PutUint16(b[2*i:], uint16(v))
	}
	return &speechLoop{pcm: b}
}

func (s *speechLoop) Read(p []byte) (int, error) {
	time.Sleep(5 * time.Millisecond)
	n := min(len(p), 3200, len(s.pcm)-s.off)
	copy(p, s.pcm[s.off:s.off+n])
	s.off = (s.off + n) % len(s.pcm)
	return n, nil
}

// fakeDeepSeek answers "deepseek" for every segment, or fail(w) while it returns true.
func fakeDeepSeek(fail func(w http.ResponseWriter) bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, _, err := r.FormFile("file"); err != nil || r.Header.Get("Authorization") != "Bearer k" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if fail(w) {
			return
		}
		_, _ = io.WriteString(w, `{"request_id":"1","text":"deepseek","duration_ms":1000}`)
	}))
}

func runAudio(t *testing.T, a *Agent, audio io.Reader, until func(string) bool) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ch := make(chan stt.StreamResult, 100)
	done := make(chan struct{})
	go func() { defer close(done); a.runSTT(ctx, audio, ch) }()
	var s sequence
	for {
		select {
		case r := <-ch:
			if r.IsFinal {
				s.add(r.Text)
				if until(s.String()) {
					cancel()
					<-done
					return s.String()
				}
			}
		case <-ctx.Done():
			<-done
			t.Fatalf("timed out; finals so far: %q", s.String())
		}
	}
}

// DeepSeek primary goes down (503): after the usual failure run the pipeline moves
// to the Apple backup, probes DeepSeek, and comes back once it answers again.
func TestDeepSeekPrimaryFailoverToBackupAndBack(t *testing.T) {
	var sessions atomic.Int32
	apple := fakeAppleServer(t, &sessions)
	defer apple.Close()
	var down atomic.Bool
	ds := fakeDeepSeek(func(w http.ResponseWriter) bool {
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	})
	defer ds.Close()
	a := testAgent("ws"+strings.TrimPrefix(apple.URL, "http"), nil, nil)
	a.UseDeepSeek(config.STTDeepSeekConfig{URL: ds.URL, TimeoutSec: 1}, "k")
	if a.primaryName() != "deepseek" {
		t.Fatal("primary not deepseek")
	}
	got := runAudio(t, a, newSpeechLoop(), func(s string) bool {
		if s == "deepseek" {
			down.Store(true)
		}
		if strings.HasSuffix(s, "deepseek apple") {
			go func() { time.Sleep(200 * time.Millisecond); down.Store(false) }()
		}
		return strings.HasSuffix(s, "deepseek apple deepseek")
	})
	if got != "deepseek apple deepseek" {
		t.Fatalf("finals = %q", got)
	}
}

// Balance used up (402): every DeepSeek stream ends at its first segment, which
// is a failure like any other: the backup takes over, nothing hangs.
func TestDeepSeekNoBalanceFailsOver(t *testing.T) {
	var sessions atomic.Int32
	apple := fakeAppleServer(t, &sessions)
	defer apple.Close()
	ds := fakeDeepSeek(func(w http.ResponseWriter) bool {
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = io.WriteString(w, `{"error":{"message":"Insufficient Balance"}}`)
		return true
	})
	defer ds.Close()
	a := testAgent("ws"+strings.TrimPrefix(apple.URL, "http"), nil, nil)
	a.UseDeepSeek(config.STTDeepSeekConfig{URL: ds.URL, TimeoutSec: 1}, "k")
	if got := runAudio(t, a, newSpeechLoop(), func(s string) bool { return s == "apple" }); got != "apple" {
		t.Fatalf("finals = %q", got)
	}
}

// DeepSeek unreachable and no backup: the loop keeps retrying with backoff and
// recovers on its own (never stuck, never exits).
func TestDeepSeekUnreachableNoBackupRecovers(t *testing.T) {
	var fails atomic.Int32
	ds := fakeDeepSeek(func(w http.ResponseWriter) bool {
		if fails.Add(1) <= 6 {
			if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
				c.Close() // connection dropped
			}
			return true
		}
		return false
	})
	defer ds.Close()
	a := &Agent{streamer: config.StreamerConfig{Name: "t", SourceLang: "ja-JP"}, minBackoff: time.Millisecond}
	a.UseDeepSeek(config.STTDeepSeekConfig{URL: ds.URL, TimeoutSec: 1}, "k")
	if got := runAudio(t, a, newSpeechLoop(), func(s string) bool { return s == "deepseek" }); got != "deepseek" {
		t.Fatalf("finals = %q", got)
	}
}

// A healthy primary stream that ends at audio EOF (pipeline restart) clears the
// failure run: old failures must not combine with a new one hours later.
func TestHealthyStreamEndingAtEOFClearsFailures(t *testing.T) {
	a := &Agent{streamer: config.StreamerConfig{Name: "t", SourceLang: "ja-JP"}, minBackoff: time.Millisecond, healthyRun: 50 * time.Millisecond}
	a.failover = stt.NewFailover(stt.FailoverPolicy{})
	a.failover.GoogleFailed() // an old transient failure
	a.newPrimary = func(context.Context) (primaryRecognizer, error) { return &eofAfter{d: 100 * time.Millisecond}, nil }
	a.runSTT(context.Background(), silence{}, make(chan stt.StreamResult, 1))
	if n := a.failover.Failures(); n != 0 {
		t.Fatalf("failures = %d after a healthy stream", n)
	}
}

// eofAfter runs for d, then ends like audio EOF (nil).
type eofAfter struct{ d time.Duration }

func (e *eofAfter) SetLockThreshold(int) {}
func (e *eofAfter) Close() error         { return nil }
func (e *eofAfter) Stream(ctx context.Context, _ io.Reader, _ chan<- stt.StreamResult) error {
	time.Sleep(e.d)
	return nil
}
