package stt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	speech "cloud.google.com/go/speech/apiv1"
	speechpb "cloud.google.com/go/speech/apiv1/speechpb"
	"google.golang.org/api/option"
)

// FailoverPolicy decides when a pipeline leaves Google for the backup
// recognizer and when it comes back. It is deliberately conservative: Google
// is the primary and better recognizer, so a single failed reconnect (or a few
// spread over hours) never switches; only a run of consecutive failures or a
// Google outage that has lasted a while does.
type FailoverPolicy struct {
	FailThreshold  int           // consecutive failed Google streams that switch to the backup (default 3) ...
	FailMin        time.Duration // ... once the failures have lasted this long (default 20s: a burst of fast errors is not an outage)
	FailWindow     time.Duration // or Google failing continuously for this long, with ≥2 failures (default 60s)
	ProbeInterval  time.Duration // while on the backup, probe Google this often (default 60s)
	RecoverAfter   int           // consecutive good probes that switch back to Google (default 2)
	BackupCooldown time.Duration // after the backup failed, do not try it again for this long (default 2m)
	// BalanceProbeInterval: while the primary is down for lack of balance
	// (DeepSeek HTTP 402), probe it this rarely instead (default 10m): the
	// balance only comes back when someone tops up.
	BalanceProbeInterval time.Duration
}

func (p FailoverPolicy) withDefaults() FailoverPolicy {
	if p.FailThreshold <= 0 {
		p.FailThreshold = 3
	}
	if p.FailMin <= 0 {
		p.FailMin = 20 * time.Second
	}
	if p.FailWindow <= 0 {
		p.FailWindow = 60 * time.Second
	}
	if p.ProbeInterval <= 0 {
		p.ProbeInterval = 60 * time.Second
	}
	if p.RecoverAfter <= 0 {
		p.RecoverAfter = 2
	}
	if p.BackupCooldown <= 0 {
		p.BackupCooldown = 2 * time.Minute
	}
	if p.BalanceProbeInterval <= 0 {
		p.BalanceProbeInterval = 10 * time.Minute
	}
	return p
}

// Failover is the per-streamer switch state. Safe for concurrent use (the
// prober runs in its own goroutine).
type Failover struct {
	mu           sync.Mutex
	p            FailoverPolicy
	now          func() time.Time
	failures     int       // consecutive Google failures
	failingSince time.Time // first failure of the current run
	backupDown   time.Time // backup unusable until then
	goodProbes   int
	// down is set by MarkDown: the recognizer refused us outright (bad key,
	// no balance) — switch at once instead of after a run of failures.
	down DownReason
	// lastProbe: when the current down period was entered or last probed.
	// Survives pipeline restarts (the Failover lives on the Agent), so a
	// restart does not push the next probe back by a whole interval.
	lastProbe time.Time
	// recoveredAt / flaps: a recognizer that fails again soon after coming
	// back is probed less often (interval doubled per flap, up to 10 min).
	recoveredAt time.Time
	flaps       int
}

// flapWindow: failing again within this long after a recovery is a flap.
const flapWindow = 5 * time.Minute

// DownReason says why a recognizer was marked down by MarkDown.
type DownReason string

const (
	DownNone    DownReason = ""
	DownAuth    DownReason = "auth"    // key refused (401/403)
	DownBalance DownReason = "balance" // no balance left (402)
)

func NewFailover(p FailoverPolicy) *Failover {
	return &Failover{p: p.withDefaults(), now: time.Now}
}

// Policy returns the effective policy (defaults applied).
func (f *Failover) Policy() FailoverPolicy { return f.p }

// GoogleFailed records a Google stream that failed (error other than the normal
// 305 s rotation / language-lock rebuild, and not while paused).
func (f *Failover) GoogleFailed() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failures == 0 {
		f.failingSince = f.now()
	}
	f.failures++
}

// GoogleHealthy records a Google stream that worked.
func (f *Failover) GoogleHealthy() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failures = 0
	f.failingSince = time.Time{}
	f.down = DownNone
	f.lastProbe = time.Time{}
}

// Reset forgets a stale failure run (before a tier is tried again from the
// start; e.g. Google left on the backup when DeepSeek came back hours ago).
func (f *Failover) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failures = 0
	f.failingSince = time.Time{}
	f.down = DownNone
	f.lastProbe = time.Time{}
	f.goodProbes = 0
}

// MarkDown records a refusal that retrying cannot fix (bad key, no balance):
// ShouldUseBackup turns true at once (unless the backup is cooling down), and
// stays so until a probe succeeds or a stream works again.
func (f *Failover) MarkDown(r DownReason) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = r
	if f.failures == 0 {
		f.failingSince = f.now()
		f.failures = 1
	}
}

// Down reports the MarkDown reason (DownNone if none).
func (f *Failover) Down() DownReason {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.down
}

// ProbeInterval is the time between probes: BalanceProbeInterval while down
// for lack of balance, else ProbeInterval doubled per recent flap (≤ 10 min).
func (f *Failover) ProbeInterval() time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.intervalLocked()
}

func (f *Failover) intervalLocked() time.Duration {
	if f.down == DownBalance {
		return f.p.BalanceProbeInterval
	}
	d := f.p.ProbeInterval
	for i := 0; i < f.flaps && d < 10*time.Minute; i++ {
		d *= 2
	}
	return min(d, max(10*time.Minute, f.p.ProbeInterval))
}

// NextProbeIn is how long until the next probe is due (0 = now), counted from
// the last probe or the start of the down period — not from a pipeline restart.
func (f *Failover) NextProbeIn() time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lastProbe.IsZero() {
		return f.intervalLocked()
	}
	return max(0, f.intervalLocked()-f.now().Sub(f.lastProbe))
}

// Failures reports the current run of consecutive Google failures.
func (f *Failover) Failures() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failures
}

// ShouldUseBackup reports whether the next stream should go to the backup.
func (f *Failover) ShouldUseBackup() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failures == 0 || f.now().Before(f.backupDown) {
		return false
	}
	if f.down != DownNone {
		return true
	}
	failing := f.now().Sub(f.failingSince)
	if f.failures >= f.p.FailThreshold && failing >= f.p.FailMin {
		return true
	}
	return f.failures >= 2 && failing >= f.p.FailWindow
}

// EnterBackup starts (or, after a pipeline restart, continues) a down period.
// It reports whether this is a new period (false = continued: the caller
// should not announce the switch again).
func (f *Failover) EnterBackup() (fresh bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.lastProbe.IsZero() {
		return false
	}
	f.goodProbes = 0
	f.lastProbe = f.now()
	if !f.recoveredAt.IsZero() && f.now().Sub(f.recoveredAt) < flapWindow {
		f.flaps++
	} else {
		f.flaps = 0
	}
	return true
}

// BackupFailed records that the backup itself could not be used: the pipeline
// goes back to retrying Google and leaves the backup alone for BackupCooldown.
func (f *Failover) BackupFailed() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.backupDown = f.now().Add(f.p.BackupCooldown)
}

// ProbeResult records a Google probe and reports whether Google is considered
// recovered (RecoverAfter good probes in a row; one is enough after a balance
// refusal, whose probe already checked the balance first). A recovery also
// clears the failure run, so the next Google failure starts counting from zero.
func (f *Failover) ProbeResult(ok bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastProbe = f.now()
	if !ok {
		f.goodProbes = 0
		return false
	}
	f.goodProbes++
	need := f.p.RecoverAfter
	if f.down == DownBalance {
		need = 1
	}
	if f.goodProbes >= need {
		f.failures = 0
		f.failingSince = time.Time{}
		f.down = DownNone
		f.goodProbes = 0
		f.lastProbe = time.Time{}
		f.recoveredAt = f.now()
		return true
	}
	return false
}

// ProbeGoogle checks that Google streaming recognition works end to end without
// touching the live audio: it opens a stream with the pipeline's config, sends
// half a second of silence, closes the send side and expects a clean EOF.
func ProbeGoogle(ctx context.Context, language string, altLangs []string, timeout time.Duration, opts ...option.ClientOption) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client, err := speech.NewClient(ctx, opts...)
	if err != nil {
		return fmt.Errorf("probe: create client: %w", err)
	}
	defer client.Close()
	stream, err := client.StreamingRecognize(ctx)
	if err != nil {
		return fmt.Errorf("probe: start: %w", err)
	}
	if err := stream.Send(&speechpb.StreamingRecognizeRequest{
		StreamingRequest: &speechpb.StreamingRecognizeRequest_StreamingConfig{
			StreamingConfig: &speechpb.StreamingRecognitionConfig{
				Config: &speechpb.RecognitionConfig{
					Encoding:                 speechpb.RecognitionConfig_LINEAR16,
					SampleRateHertz:          16000,
					LanguageCode:             language,
					AlternativeLanguageCodes: altLangs,
				},
			},
		},
	}); err != nil {
		return fmt.Errorf("probe: send config: %w", err)
	}
	if err := stream.Send(&speechpb.StreamingRecognizeRequest{
		StreamingRequest: &speechpb.StreamingRecognizeRequest_AudioContent{AudioContent: make([]byte, 16000)},
	}); err != nil {
		return fmt.Errorf("probe: send audio: %w", err)
	}
	if err := stream.CloseSend(); err != nil {
		return fmt.Errorf("probe: close send: %w", err)
	}
	for {
		_, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("probe: recv: %w", err)
		}
	}
}
