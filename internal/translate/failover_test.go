package translate

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeBackup stands in for the Gemini chain.
type fakeBackup struct {
	calls atomic.Int32
	err   error
}

func (b *fakeBackup) Translate(_ context.Context, text, _, _ string) (string, error) {
	b.calls.Add(1)
	if b.err != nil {
		return "", b.err
	}
	return "gemini:" + text, nil
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newFailover(t *testing.T) (*Failover, *fakeDS, *fakeBackup, *clock) {
	t.Helper()
	ds := newFakeDS(t)
	b := &fakeBackup{}
	c := &clock{t: time.Date(2026, 12, 3, 21, 0, 0, 0, time.UTC)}
	f := &Failover{Primary: ds.translator(), Backup: b, Now: c.now}
	return f, ds, b, c
}

func tr(t *testing.T, f *Failover, text string) string {
	t.Helper()
	got, err := f.Translate(context.Background(), text, "ja-JP", "zh-CN")
	if err != nil {
		t.Fatalf("Translate(%q): %v", text, err)
	}
	return got
}

func TestFailoverNormalUsesDeepSeekOnly(t *testing.T) {
	f, ds, b, _ := newFailover(t)
	for i := 0; i < 5; i++ {
		if got := tr(t, f, "少し。"); got != "差一点。" {
			t.Fatalf("got %q", got)
		}
	}
	if ds.calls.Load() != 5 || b.calls.Load() != 0 || f.OnBackup() {
		t.Fatalf("deepseek %d gemini %d onBackup %v", ds.calls.Load(), b.calls.Load(), f.OnBackup())
	}
}

func TestFailoverEveryFailedLineGoesToGemini(t *testing.T) {
	f, ds, b, _ := newFailover(t)
	ds.set(status(500, "Internal error"))
	if got := tr(t, f, "一"); got != "gemini:一" {
		t.Fatalf("failed line not translated by gemini: %q", got)
	}
	if f.OnBackup() {
		t.Fatal("one failure must not switch")
	}
	// DeepSeek works again: the failure run resets.
	ds.set(nil)
	if got := tr(t, f, "二"); got != "差一点。" {
		t.Fatalf("got %q", got)
	}
	ds.set(status(500, "Internal error"))
	tr(t, f, "三")
	tr(t, f, "四")
	if f.OnBackup() {
		t.Fatal("2 failures after a success must not switch (fail_after 3)")
	}
	if b.calls.Load() != 3 {
		t.Fatalf("gemini calls %d", b.calls.Load())
	}
}

func TestFailoverSlowSwitchesAndComesBack(t *testing.T) {
	f, ds, b, c := newFailover(t)
	ds.set(func(w http.ResponseWriter, _ map[string]any) { time.Sleep(time.Second); reply(w, "迟了", "stop") })
	for i := 0; i < 3; i++ {
		if got := tr(t, f, fmt.Sprint(i)); got != fmt.Sprintf("gemini:%d", i) {
			t.Fatalf("line %d: %q", i, got)
		}
	}
	if !f.OnBackup() {
		t.Fatal("3 timeouts in a row must switch to gemini")
	}
	// While switched: straight to Gemini, DeepSeek not even asked.
	before := ds.calls.Load()
	start := time.Now()
	tr(t, f, "x")
	if ds.calls.Load() != before {
		t.Fatal("deepseek called while switched and before the probe time")
	}
	if time.Since(start) > 200*time.Millisecond {
		t.Fatal("a switched line must not wait for DeepSeek")
	}
	// Probe due, DeepSeek still slow: stays, next probe in 2 min (doubled).
	c.add(61 * time.Second)
	if got := tr(t, f, "p1"); got != "gemini:p1" || !f.OnBackup() {
		t.Fatalf("failed probe: %q onBackup %v", got, f.OnBackup())
	}
	c.add(61 * time.Second)
	n := ds.calls.Load()
	tr(t, f, "y")
	if ds.calls.Load() != n {
		t.Fatal("probe interval should have doubled to 2 min")
	}
	// DeepSeek recovers: the next probe switches back.
	ds.set(nil)
	c.add(60 * time.Second)
	if got := tr(t, f, "p2"); got != "差一点。" || f.OnBackup() {
		t.Fatalf("recovery probe: %q onBackup %v", got, f.OnBackup())
	}
	if got := tr(t, f, "z"); got != "差一点。" {
		t.Fatalf("after recovery: %q", got)
	}
	_ = b
}

func TestFailoverRateLimitedSwitches(t *testing.T) {
	f, ds, _, _ := newFailover(t)
	ds.set(status(429, "Rate Limit Reached"))
	for i := 0; i < 3; i++ {
		tr(t, f, "a")
	}
	if !f.OnBackup() {
		t.Fatal("429 ×3 must switch")
	}
}

func TestFailoverEmptyAndThinkingOutput(t *testing.T) {
	f, ds, b, _ := newFailover(t)
	ds.set(func(w http.ResponseWriter, _ map[string]any) { reply(w, "", "stop") })
	if got := tr(t, f, "空"); got != "gemini:空" {
		t.Fatalf("empty output: %q", got)
	}
	ds.set(func(w http.ResponseWriter, _ map[string]any) { reply(w, "<think>hmm, the user", "stop") })
	if got := tr(t, f, "考"); got != "gemini:考" {
		t.Fatalf("thinking-only output: %q", got)
	}
	ds.set(func(w http.ResponseWriter, _ map[string]any) { reply(w, "<think>ok</think>思考后的译文", "stop") })
	if got := tr(t, f, "考"); got != "思考后的译文" {
		t.Fatalf("thinking stripped: %q", got)
	}
	if b.calls.Load() != 2 {
		t.Fatalf("gemini calls %d", b.calls.Load())
	}
}

func TestFailoverNoBalanceSwitchesAtOnceAndChecksBalanceFirst(t *testing.T) {
	f, ds, b, c := newFailover(t)
	var balanceCalls atomic.Int32
	var avail atomic.Bool
	var balanceBroken atomic.Bool
	f.BalanceOK = func(context.Context) (bool, error) {
		balanceCalls.Add(1)
		if balanceBroken.Load() {
			return false, errors.New("balance API down")
		}
		return avail.Load(), nil
	}
	ds.set(status(402, "Insufficient Balance"))
	if got := tr(t, f, "一"); got != "gemini:一" || !f.OnBackup() {
		t.Fatalf("402 must switch at once: %q onBackup %v", got, f.OnBackup())
	}
	// 60 s is the normal probe; with no balance it is 10 min.
	c.add(2 * time.Minute)
	n := ds.calls.Load()
	tr(t, f, "二")
	if ds.calls.Load() != n || balanceCalls.Load() != 0 {
		t.Fatal("no-balance probe must wait 10 min")
	}
	// 10 min: balance endpoint says still empty → no billed call.
	c.add(9 * time.Minute)
	tr(t, f, "三")
	if balanceCalls.Load() != 1 || ds.calls.Load() != n {
		t.Fatalf("balance %d deepseek %d (want balance check only)", balanceCalls.Load(), ds.calls.Load()-n)
	}
	// Balance check broken → a real probe (a broken balance API must not keep DeepSeek off).
	balanceBroken.Store(true)
	c.add(11 * time.Minute)
	tr(t, f, "四")
	if ds.calls.Load() != n+1 || !f.OnBackup() {
		t.Fatalf("want one real probe (still 402): deepseek +%d", ds.calls.Load()-n)
	}
	// Topped up: balance says available → real probe → back on DeepSeek.
	balanceBroken.Store(false)
	avail.Store(true)
	ds.set(nil)
	c.add(11 * time.Minute)
	if got := tr(t, f, "五"); got != "差一点。" || f.OnBackup() {
		t.Fatalf("after top-up: %q onBackup %v", got, f.OnBackup())
	}
	_ = b
}

func TestFailoverNoBalanceRealProbeAtLeastHourly(t *testing.T) {
	f, ds, _, c := newFailover(t)
	f.BalanceOK = func(context.Context) (bool, error) { return false, nil } // stuck saying "empty"
	ds.set(status(402, "Insufficient Balance"))
	tr(t, f, "一")
	n := ds.calls.Load()
	for i := 0; i < 5; i++ { // 5 × 11 min = 55 min: balance checks only
		c.add(11 * time.Minute)
		tr(t, f, "x")
	}
	if ds.calls.Load() != n {
		t.Fatal("billed probe before an hour")
	}
	c.add(11 * time.Minute)
	ds.set(nil)
	if got := tr(t, f, "y"); got != "差一点。" {
		t.Fatalf("hourly real probe should have found DeepSeek working: %q", got)
	}
}

func TestFailoverKeyRefusedSwitchesAtOnce(t *testing.T) {
	f, ds, _, _ := newFailover(t)
	f.Primary.SetAPIKey("sk-wrong")
	tr(t, f, "一")
	if !f.OnBackup() {
		t.Fatal("401 must switch at once")
	}
	_ = ds
}

func TestFailoverRejectedReplyGoesToGeminiWithoutCountingAsFailure(t *testing.T) {
	f, ds, b, _ := newFailover(t)
	ds.set(func(w http.ResponseWriter, _ map[string]any) {
		reply(w, "The source text for translation is missing—only the instructions were provided. Please send the Japanese text you'd like translated.", "stop")
	})
	for i := 0; i < 5; i++ {
		if got := tr(t, f, "Never."); got != "gemini:Never." {
			t.Fatalf("commentary must go to gemini: %q", got)
		}
	}
	if f.OnBackup() {
		t.Fatal("rejected replies are not an outage")
	}
	// Romaji with Gemini failing too: DeepSeek's reply is kept (a subtitle in
	// the wrong script beats a dropped line); commentary is never kept.
	ds.set(func(w http.ResponseWriter, _ map[string]any) { reply(w, "是Tadashikaru先生的嘛。", "stop") })
	b.err = errors.New("gemini down")
	if got := tr(t, f, "タダシカルさんのさ。"); got != "是Tadashikaru先生的嘛。" {
		t.Fatalf("want the kept DeepSeek reply, got %q", got)
	}
	ds.set(func(w http.ResponseWriter, _ map[string]any) {
		reply(w, "The source text for translation is missing—only the instructions were provided. Please send it.", "stop")
	})
	if _, err := f.Translate(context.Background(), "Never.", "ja-JP", "zh-CN"); err == nil {
		t.Fatal("commentary must never be sent, even when gemini is down")
	}
}

func TestFailoverBothDownReturnsError(t *testing.T) {
	f, ds, b, _ := newFailover(t)
	ds.set(status(500, "Internal error"))
	b.err = errors.New("Error 504, DEADLINE_EXCEEDED")
	_, err := f.Translate(context.Background(), "一", "ja-JP", "zh-CN")
	if err == nil {
		t.Fatal("want an error")
	}
}

func TestFailoverCallerCancelIsNotAFailure(t *testing.T) {
	f, ds, b, _ := newFailover(t)
	ds.set(func(w http.ResponseWriter, _ map[string]any) { time.Sleep(200 * time.Millisecond); reply(w, "x", "stop") })
	for i := 0; i < 4; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		_, err := f.Translate(ctx, "一", "ja-JP", "zh-CN")
		cancel()
		if err == nil {
			t.Fatal("want ctx error")
		}
	}
	if f.OnBackup() || b.calls.Load() != 0 {
		t.Fatalf("stream shutdown counted as outage: onBackup %v gemini %d", f.OnBackup(), b.calls.Load())
	}
}

func TestFailoverRefailSoonAfterRecoveryDoublesInterval(t *testing.T) {
	f, ds, _, c := newFailover(t)
	fail := status(500, "Internal error")
	ds.set(fail)
	for i := 0; i < 3; i++ {
		tr(t, f, "a")
	}
	c.add(61 * time.Second)
	ds.set(nil)
	tr(t, f, "probe") // recovers
	if f.OnBackup() {
		t.Fatal("should have recovered")
	}
	ds.set(fail)
	c.add(30 * time.Second)
	for i := 0; i < 3; i++ {
		tr(t, f, "b")
	}
	if !f.OnBackup() {
		t.Fatal("should have switched again")
	}
	ds.set(nil)
	c.add(61 * time.Second)
	n := ds.calls.Load()
	tr(t, f, "c")
	if ds.calls.Load() != n {
		t.Fatal("re-failing within 5 min of recovery must double the probe interval")
	}
	c.add(60 * time.Second)
	tr(t, f, "d")
	if f.OnBackup() {
		t.Fatal("probe after 2 min should recover")
	}
}

// Many rooms / workers share one Failover: one probe at a time, no races.
func TestFailoverConcurrent(t *testing.T) {
	f, ds, _, c := newFailover(t)
	ds.set(status(500, "Internal error"))
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := f.Translate(context.Background(), fmt.Sprint(i), "ja-JP", "zh-CN"); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if !f.OnBackup() {
		t.Fatal("should be switched")
	}
	ds.set(func(w http.ResponseWriter, _ map[string]any) { time.Sleep(100 * time.Millisecond); reply(w, "好", "stop") })
	c.add(61 * time.Second)
	n := ds.calls.Load()
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := f.Translate(context.Background(), "x", "ja-JP", "zh-CN"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := ds.calls.Load() - n; got != 1 {
		t.Fatalf("want exactly one probe call, got %d", got)
	}
	if f.OnBackup() {
		t.Fatal("probe succeeded; should be back on deepseek")
	}
}
