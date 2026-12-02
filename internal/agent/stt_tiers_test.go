package agent

import (
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/christian-lee/livesub/internal/config"
	"github.com/christian-lee/livesub/internal/stt"
)

// tierAgent: DeepSeek primary at dsURL, Google secondary (fake), Apple backup
// at appleURL ("" = none). Short policy intervals.
func tierAgent(dsURL, appleURL string, googleErr, googleProbe func() error) *Agent {
	a := &Agent{streamer: config.StreamerConfig{Name: "t", SourceLang: "ja-JP"}, minBackoff: 10 * time.Millisecond}
	a.UseDeepSeek(config.STTDeepSeekConfig{URL: dsURL, TimeoutSec: 1}, "k")
	a.failoverPolicy = stt.FailoverPolicy{FailMin: time.Millisecond, ProbeInterval: 50 * time.Millisecond,
		BackupCooldown: 300 * time.Millisecond, BalanceProbeInterval: 150 * time.Millisecond}
	if appleURL != "" {
		a.backup = &stt.AppleSTT{URL: appleURL, Secret: "s", Language: "ja-JP", Segment: 300 * time.Millisecond, DialTimeout: time.Second}
		a.failover = stt.NewFailover(a.failoverPolicy)
	}
	a.secondary = &sttTier{
		name:      "google",
		newClient: func(context.Context) (primaryRecognizer, error) { return &fakeGoogle{err: googleErr}, nil },
		probe:     func(context.Context) error { return googleProbe() },
	}
	return a
}

func noErr() error { return nil }

func wsURL(httpURL string) string { return "ws" + strings.TrimPrefix(httpURL, "http") }

// No balance (402) mid-stream: the very first refusal moves to Google at once (no failure
// run to wait for); while the balance is empty only the free balance check is
// made — no billed probe, no stream of 402s; after the top-up DeepSeek is back
// on the first good probe.
func TestDeepSeekNoBalanceGoesToGoogleThenBack(t *testing.T) {
	var noBalance atomic.Bool
	noBalance.Store(true)
	var asrCalls, balanceCalls atomic.Int32
	ds := fakeDeepSeek(func(w http.ResponseWriter) bool {
		asrCalls.Add(1)
		if noBalance.Load() {
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = io.WriteString(w, `{"error":{"message":"Insufficient Balance"}}`)
			return true
		}
		return false
	})
	defer ds.Close()
	a := tierAgent(ds.URL, "", noErr, noErr)
	// The precheck at stream start still sees money (the balance runs out
	// while the stream is running); later checks tell the truth.
	a.balanceOK = func(context.Context) (bool, error) {
		return balanceCalls.Add(1) == 1 || !noBalance.Load(), nil
	}

	start := time.Now()
	var firstGoogle time.Duration
	var asrWhileDown int32
	got := runAudio(t, a, newSpeechLoop(), func(s string) bool {
		if s == "google" && firstGoogle == 0 {
			firstGoogle = time.Since(start)
			go func() {
				time.Sleep(600 * time.Millisecond) // ≥ 3 balance checks while empty
				asrWhileDown = asrCalls.Load()
				noBalance.Store(false)
			}()
		}
		return strings.HasSuffix(s, "google deepseek")
	})
	if got != "google deepseek" {
		t.Fatalf("finals = %q", got)
	}
	// The first segment needs ~1 s of audio plus the pause; the switch itself
	// must not add a failure run (FailMin, backoff) on top.
	if firstGoogle > 3*time.Second {
		t.Fatalf("first Google final after %s: the 402 did not switch at once", firstGoogle)
	}
	if asrWhileDown != 1 {
		t.Fatalf("ASR calls while out of balance = %d, want 1 (the refused segment only)", asrWhileDown)
	}
	if n := balanceCalls.Load(); n < 3 {
		t.Fatalf("balance checks = %d, want ≥ 3 (precheck + probes)", n)
	}
	if a.failover.Down() != stt.DownNone {
		t.Fatalf("still marked down: %q", a.failover.Down())
	}
}

// DeepSeek failing (503) → Google; Google failing too → Apple; Google back →
// Google; DeepSeek back → DeepSeek. Subtitles keep flowing at every step.
func TestThreeTierChain(t *testing.T) {
	var sessions atomic.Int32
	apple := fakeAppleServer(t, &sessions)
	defer apple.Close()
	var dsDown, gDown atomic.Bool
	ds := fakeDeepSeek(func(w http.ResponseWriter) bool {
		if dsDown.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	})
	defer ds.Close()
	unavailable := errors.New("rpc error: code = Unavailable desc = connection refused")
	gErr := func() error {
		if gDown.Load() {
			return unavailable
		}
		return nil
	}
	a := tierAgent(ds.URL, wsURL(apple.URL), gErr, gErr)
	got := runAudio(t, a, newSpeechLoop(), func(s string) bool {
		switch s {
		case "deepseek":
			dsDown.Store(true)
		case "deepseek google":
			gDown.Store(true)
		case "deepseek google apple":
			gDown.Store(false)
		case "deepseek google apple google":
			dsDown.Store(false)
		}
		return s == "deepseek google apple google deepseek"
	})
	if got != "deepseek google apple google deepseek" {
		t.Fatalf("finals = %q", got)
	}
}

// DeepSeek comes back while both Google and Apple frames are running: the
// Apple stream is stopped and DeepSeek resumes directly.
func TestDeepSeekRecoversWhileOnApple(t *testing.T) {
	var sessions atomic.Int32
	apple := fakeAppleServer(t, &sessions)
	defer apple.Close()
	var dsDown atomic.Bool
	ds := fakeDeepSeek(func(w http.ResponseWriter) bool {
		if dsDown.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	})
	defer ds.Close()
	gDown := func() error { return errors.New("rpc error: code = Unavailable desc = no route") }
	a := tierAgent(ds.URL, wsURL(apple.URL), gDown, gDown)
	got := runAudio(t, a, newSpeechLoop(), func(s string) bool {
		if s == "deepseek" {
			dsDown.Store(true)
		}
		if s == "deepseek apple" {
			dsDown.Store(false)
		}
		return s == "deepseek apple deepseek"
	})
	if got != "deepseek apple deepseek" {
		t.Fatalf("finals = %q", got)
	}
}

// tailGoogle emits "google" after a few chunks and keeps reading; at the end of
// its audio it emits "google-tail" (the sentence in progress) and returns nil.
// With hang set it ignores the end of the audio and waits for its context.
type tailGoogle struct{ hang bool }

func (g *tailGoogle) SetLockThreshold(int) {}
func (g *tailGoogle) Close() error         { return nil }
func (g *tailGoogle) Stream(ctx context.Context, audio io.Reader, results chan<- stt.StreamResult) error {
	buf := make([]byte, 3200)
	for n := 0; ; n++ {
		if _, err := audio.Read(buf); err != nil {
			if g.hang {
				<-ctx.Done()
				return ctx.Err()
			}
			results <- stt.StreamResult{Text: "google-tail", IsFinal: true}
			return nil
		}
		if n == 5 {
			results <- stt.StreamResult{Text: "google", IsFinal: true}
		}
	}
}

// Switching back from Google ends its stream gracefully: what Google was still
// holding comes out before DeepSeek takes over (no lost line). A Google stream
// that does not end by itself is cut after stopGrace — never stuck.
func TestSwitchBackFlushesOrBoundsGoogleStream(t *testing.T) {
	old := stopGrace
	stopGrace = 300 * time.Millisecond
	defer func() { stopGrace = old }()
	for _, hang := range []bool{false, true} {
		var dsDown atomic.Bool
		ds := fakeDeepSeek(func(w http.ResponseWriter) bool {
			if dsDown.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return true
			}
			return false
		})
		a := tierAgent(ds.URL, "", noErr, noErr)
		a.secondary.newClient = func(context.Context) (primaryRecognizer, error) { return &tailGoogle{hang: hang}, nil }
		want := "deepseek google google-tail deepseek"
		if hang {
			want = "deepseek google deepseek"
		}
		got := runAudio(t, a, newSpeechLoop(), func(s string) bool {
			if s == "deepseek" {
				dsDown.Store(true)
			}
			if s == "deepseek google" {
				dsDown.Store(false)
			}
			return strings.HasSuffix(s, "google deepseek") || strings.HasSuffix(s, "tail deepseek")
		})
		ds.Close()
		if got != want {
			t.Fatalf("hang=%v: finals = %q, want %q", hang, got, want)
		}
	}
}

// Many switches leave no goroutines behind (probers, stop watchers, merged
// stop channels, DeepSeek workers).
func TestTierSwitchingLeaksNoGoroutines(t *testing.T) {
	var sessions atomic.Int32
	apple := fakeAppleServer(t, &sessions)
	defer apple.Close()
	var dsDown, gDown atomic.Bool
	ds := fakeDeepSeek(func(w http.ResponseWriter) bool {
		if dsDown.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	})
	defer ds.Close()
	gErr := func() error {
		if gDown.Load() {
			return errors.New("rpc error: code = Unavailable desc = x")
		}
		return nil
	}
	settle := func() int {
		deepSeekHTTP.CloseIdleConnections()
		time.Sleep(100 * time.Millisecond)
		return runtime.NumGoroutine()
	}
	base := settle()
	for range 2 {
		dsDown.Store(false)
		gDown.Store(false)
		a := tierAgent(ds.URL, wsURL(apple.URL), gErr, gErr)
		runAudio(t, a, newSpeechLoop(), func(s string) bool {
			switch s {
			case "deepseek":
				dsDown.Store(true)
			case "deepseek google":
				gDown.Store(true)
			case "deepseek google apple":
				dsDown.Store(false)
			}
			return s == "deepseek google apple deepseek"
		})
	}
	deadline := time.Now().Add(3 * time.Second)
	n := settle()
	for n > base+2 && time.Now().Before(deadline) {
		n = settle()
	}
	if n > base+2 {
		buf := make([]byte, 1<<20)
		t.Fatalf("goroutines: %d before, %d after\n%s", base, n, buf[:runtime.Stack(buf, true)])
	}
}

// With Google as the primary nothing changes: WithGoogleSecondary is a no-op.
func TestGooglePrimaryHasNoSecondary(t *testing.T) {
	a := New(config.StreamerConfig{Name: "t", SourceLang: "ja-JP"}, nil, nil)
	a.WithGoogleSecondary(nil)
	if a.secondary != nil {
		t.Fatal("secondary set behind a Google primary")
	}
	if n := len(a.tiers()); n != 1 {
		t.Fatalf("tiers = %d", n)
	}
	a.UseDeepSeek(config.STTDeepSeekConfig{}, "k").WithGoogleSecondary(nil)
	if ts := a.tiers(); len(ts) != 2 || ts[0].name != "deepseek" || ts[1].name != "google" {
		t.Fatalf("tiers = %v", ts)
	}
}

// An empty balance known at stream start (free balance check) switches before
// any audio is spent on DeepSeek: no ASR request at all, no segment lost.
func TestPrecheckEmptyBalanceStartsOnGoogle(t *testing.T) {
	var asrCalls atomic.Int32
	ds := fakeDeepSeek(func(w http.ResponseWriter) bool { asrCalls.Add(1); return false })
	defer ds.Close()
	a := tierAgent(ds.URL, "", noErr, noErr)
	a.failoverPolicy.BalanceProbeInterval = time.Hour
	a.balanceOK = func(context.Context) (bool, error) { return false, nil }
	if got := runAudio(t, a, newSpeechLoop(), func(s string) bool { return s == "google" }); got != "google" {
		t.Fatalf("finals = %q", got)
	}
	if n := asrCalls.Load(); n != 0 {
		t.Fatalf("%d ASR requests with an empty balance", n)
	}
	// A failing balance check changes nothing: DeepSeek is used.
	b := tierAgent(ds.URL, "", noErr, noErr)
	b.balanceOK = func(context.Context) (bool, error) { return false, errors.New("timeout") }
	if got := runAudio(t, b, newSpeechLoop(), func(s string) bool { return s == "deepseek" }); got != "deepseek" {
		t.Fatalf("finals = %q", got)
	}
}

// Review #1: the balance API failing (network, proxy 404, format change) must
// not keep DeepSeek off for good — the real probe decides then.
func TestBalanceAPIErrorsDoNotBlockRecovery(t *testing.T) {
	var noBalance atomic.Bool
	noBalance.Store(true)
	ds := fakeDeepSeek(func(w http.ResponseWriter) bool {
		if noBalance.Load() {
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = io.WriteString(w, `{"error":{"message":"Insufficient Balance"}}`)
			return true
		}
		return false
	})
	defer ds.Close()
	a := tierAgent(ds.URL, "", noErr, noErr)
	a.balanceOK = func(context.Context) (bool, error) { return false, errors.New("HTTP 404") }
	got := runAudio(t, a, newSpeechLoop(), func(s string) bool {
		if s == "google" {
			noBalance.Store(false) // topped up; the balance API is still broken
		}
		return s == "google deepseek"
	})
	if got != "google deepseek" {
		t.Fatalf("finals = %q", got)
	}
}

// Review #2: Google's failures from an earlier episode (it was still on Apple
// when DeepSeek came back) must not send the next DeepSeek outage past Google.
func TestNextOutageTriesGoogleAgain(t *testing.T) {
	var sessions atomic.Int32
	apple := fakeAppleServer(t, &sessions)
	defer apple.Close()
	var dsDown, gDown atomic.Bool
	ds := fakeDeepSeek(func(w http.ResponseWriter) bool {
		if dsDown.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	})
	defer ds.Close()
	gErr := func() error {
		if gDown.Load() {
			return errors.New("rpc error: code = Unavailable desc = x")
		}
		return nil
	}
	a := tierAgent(ds.URL, wsURL(apple.URL), gErr, gErr)
	got := runAudio(t, a, newSpeechLoop(), func(s string) bool {
		switch s {
		case "deepseek":
			dsDown.Store(true)
		case "deepseek google":
			gDown.Store(true)
		case "deepseek google apple":
			dsDown.Store(false) // DeepSeek back while Google is still down
		case "deepseek google apple deepseek":
			gDown.Store(false) // Google fine again, nobody probes it any more
			dsDown.Store(true) // next DeepSeek outage
		}
		return strings.HasPrefix(s, "deepseek google apple deepseek ") && len(s) > len("deepseek google apple deepseek ")
	})
	if got != "deepseek google apple deepseek google" {
		t.Fatalf("finals = %q (the second outage must go to Google first)", got)
	}
}

// Review #3: without the Apple backup, a Google that cannot even start (bad
// credentials) must back off and retry — not end the pipeline over and over.
func TestGoogleCannotStartNoBackupKeepsRetrying(t *testing.T) {
	var dsDown atomic.Bool
	ds := fakeDeepSeek(func(w http.ResponseWriter) bool {
		if dsDown.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	})
	defer ds.Close()
	a := tierAgent(ds.URL, "", noErr, noErr)
	var creates atomic.Int32
	a.secondary.newClient = func(context.Context) (primaryRecognizer, error) {
		creates.Add(1)
		return nil, errors.New("credentials: invalid_grant")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ch := make(chan stt.StreamResult, 100)
	done := make(chan struct{})
	go func() { defer close(done); a.runSTT(ctx, newSpeechLoop(), ch) }()
	var s sequence
	for s.String() != "deepseek google-down deepseek" {
		select {
		case r := <-ch:
			s.add(r.Text)
			if s.String() == "deepseek" {
				dsDown.Store(true)
				go func() {
					for creates.Load() < 3 {
						time.Sleep(10 * time.Millisecond)
					}
					s.add("google-down")
					dsDown.Store(false)
				}()
			}
		case <-done:
			t.Fatalf("runSTT returned (pipeline would restart); finals %q", s.String())
		case <-ctx.Done():
			t.Fatalf("timed out; finals %q", s.String())
		}
	}
	cancel()
	<-done
}
