package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/christian-lee/livesub/internal/stt"
)

// sttTier is one recognizer of the preference chain. The chain is the primary
// (stt.provider, or the room's stt_provider) and, behind a DeepSeek primary, Google
// (a.secondary). The Apple backup sits below the last tier.
type sttTier struct {
	name      string // "deepseek" | "google"
	newClient func(ctx context.Context) (primaryRecognizer, error)
	probe     func(ctx context.Context) error
	// balanceOK, if set, is asked first while the tier is down for lack of
	// balance (free): the real probe is only made once it says yes.
	balanceOK func(ctx context.Context) (bool, error)
	// failover is the tier's switch state; nil = nothing below it, just retry.
	failover *stt.Failover
}

// stopGrace bounds how long a stream that was asked to end (a better recognizer
// is back) may take to flush its last results (shortened in tests).
var stopGrace = 10 * time.Second

// tiers builds this pipeline's chain from the Agent's configuration.
func (a *Agent) tiers() []*sttTier {
	if a.secondary != nil && a.failover == nil {
		// DeepSeek → Google needs a switch state even without the Apple backup.
		a.failover = stt.NewFailover(a.failoverPolicy)
	}
	top := &sttTier{name: a.primaryName(), newClient: a.newPrimary, probe: a.probePrimary,
		balanceOK: a.balanceOK, failover: a.failover}
	if a.secondary == nil {
		return []*sttTier{top}
	}
	if a.secondary.failover == nil {
		// Always: without the Apple backup it just counts failures (no
		// switching), so a Google that cannot start backs off and retries
		// instead of ending the pipeline.
		a.secondary.failover = stt.NewFailover(a.failoverPolicy)
	}
	return []*sttTier{top, a.secondary}
}

// runSTT feeds audio to the recognizers until audio EOF or ctx is done.
//
// The preferred recognizer runs as long as it works (reconnecting on Google's
// ~305 s rotation, language-lock rebuilds and errors, with backoff). A run of
// failures — FailThreshold in a row, or failing for FailWindow — or an outright
// refusal (DeepSeek: key refused, no balance) moves the audio to the next one:
// DeepSeek → Google (if configured) → the Apple backup. A prober checks the
// recognizer that was left in the background; once it is back the current
// stream is ended gracefully and the better recognizer resumes. If the Apple
// backup fails too, the loop goes back to retrying the tier above it, exactly
// as without a backup, and leaves the backup alone for BackupCooldown.
func (a *Agent) runSTT(ctx context.Context, audio io.Reader, resultsCh chan<- stt.StreamResult) {
	// Single reader of the audio; every stream gets its own view (see audioPump).
	pump := newAudioPump(ctx, audio)
	tiers := a.tiers()
	a.precheck(ctx, tiers)
	a.runTiers(ctx, pump, resultsCh, tiers, nil)
}

// precheck asks the free balance endpoint before the first DeepSeek stream of a
// pipeline. Without it an empty balance (or a refused key) is only noticed when
// the first segment comes back refused — and that segment, up to max_segment_sec
// of speech, is lost. A failed or slow check changes nothing.
func (a *Agent) precheck(ctx context.Context, tiers []*sttTier) {
	t := tiers[0]
	if t.balanceOK == nil || t.failover == nil || (len(tiers) < 2 && a.backup == nil) || t.failover.Down() != stt.DownNone {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// Only an explicit "not available" counts; an error (network, proxy,
	// 401 on the balance path) leaves it to the first real request.
	if ok, err := t.balanceOK(cctx); err != nil || ok {
		return
	}
	t.failover.MarkDown(stt.DownBalance)
	slog.Warn("STT precheck: DeepSeek balance used up, starting on the next recognizer", "name", a.streamer.Name)
}

// runTiers runs tiers[0] (falling to tiers[1:] / the backup while it is down)
// until audio EOF or ctx end (eof=true), or until stop is closed (eof=false;
// the running stream is ended gracefully first). A nil stop never closes.
func (a *Agent) runTiers(ctx context.Context, pump *audioPump, resultsCh chan<- stt.StreamResult, tiers []*sttTier, stop <-chan struct{}) (eof bool) {
	sc := a.streamer
	t, lower := tiers[0], tiers[1:]
	f := t.failover
	canSwitch := f != nil && (len(lower) > 0 || a.backup != nil)
	var client primaryRecognizer
	defer func() {
		if client != nil {
			client.Close()
		}
	}()
	minBackoff := a.minBackoff
	if minBackoff <= 0 {
		minBackoff = time.Second
	}
	sttBackoff := minBackoff
	const maxSTTBackoff = 30 * time.Second
	// Paces the language-lock watchdog over this tier's streams.
	var lockGuard stt.LockGuard
	var lastErr error

	stopped := func() bool {
		select {
		case <-stop:
			return true
		default:
			return false
		}
	}
	// wait sleeps the backoff; false when ctx ended or stop closed.
	wait := func() bool {
		select {
		case <-time.After(sttBackoff):
		case <-ctx.Done():
			return false
		case <-stop:
			return false
		}
		sttBackoff = min(sttBackoff*2, maxSTTBackoff)
		return true
	}
	healthy := func() {
		if f != nil {
			f.GoogleHealthy()
		}
	}
	failures := func() int {
		if f == nil {
			return 0
		}
		return f.Failures()
	}

	for {
		if ctx.Err() != nil {
			return true
		}
		if stopped() {
			return false
		}
		if canSwitch && f.ShouldUseBackup() {
			if client != nil {
				client.Close()
				client = nil
			}
			var eof bool
			if len(lower) > 0 {
				eof = a.runLower(ctx, pump, resultsCh, t, lower, stop, lastErr)
			} else {
				eof = a.runBackup(ctx, pump, resultsCh, t, stop, lastErr)
			}
			if eof || ctx.Err() != nil {
				return true
			}
			if stopped() {
				return false
			}
			sttBackoff = minBackoff
			continue
		}

		if client == nil {
			c, err := t.newClient(ctx)
			if err != nil {
				if f == nil {
					slog.Error("STT reconnect failed", "name", sc.Name, "recognizer", t.name, "err", err)
					return true
				}
				f.GoogleFailed()
				lastErr = err
				slog.Warn("STT client create failed", "name", sc.Name, "recognizer", t.name, "err", err,
					"consecutive_failures", f.Failures(), "backoff", sttBackoff)
				if !(canSwitch && f.ShouldUseBackup()) && !wait() {
					return ctx.Err() != nil
				}
				continue
			}
			client = c
		}

		streamStart := time.Now()
		client.SetLockThreshold(lockGuard.Threshold())
		a.setActive(t.name)
		err, byStop := streamOnce(ctx, func(ctx context.Context, audio io.Reader) error {
			return client.Stream(ctx, audio, resultsCh)
		}, pump, stop)
		if ctx.Err() != nil {
			return true
		}
		ranLong := time.Since(streamStart) > a.healthyAfter()
		if byStop {
			// A better recognizer is back; this stream was ended on purpose.
			if ranLong {
				healthy()
			}
			return false
		}
		lockGuard.Observe(err)

		if err == nil {
			// Stream returned nil = audio reader EOF → ffmpeg died.
			// Signal caller to restart the whole pipeline. The failover state
			// outlives the pipeline: a stream that worked for a while must
			// clear old failures here, or two transient errors hours apart
			// would switch to the backup (DeepSeek streams never rotate, so
			// the rotation reset below never happens for them).
			if ranLong {
				healthy()
			}
			slog.Warn("STT stream returned nil (audio EOF), ending pipeline", "name", sc.Name, "recognizer", t.name)
			return true
		}

		// A stream that ran for a while was healthy — don't punish the next
		// reconnect for long-past failures.
		if ranLong {
			sttBackoff = minBackoff
		}

		switch {
		case isSTTRotation(err):
			// Google STT enforces a ~305s max stream duration; hitting it is
			// normal operation, not a failure. Reconnect immediately so
			// subtitles don't go dark during the wait.
			slog.Info("STT stream rotated (max duration), reconnecting immediately", "name", sc.Name)
			healthy()
		case errors.Is(err, stt.ErrLanguageLock):
			// Google decided this stream was in an alternative language and
			// it was producing only empty results: a new stream re-detects
			// the language on fresh audio. No backoff sleep — LockGuard asks
			// for more evidence each time and gives up after a few in a row.
			slog.Warn("STT stream was language-locked, reconnecting immediately", "name", sc.Name,
				"after", time.Since(streamStart).Round(time.Second), "consecutive", lockGuard.Streak())
			healthy()
		default:
			// Real STT error — back off before reconnecting.
			lastErr = err
			if f != nil {
				if ranLong {
					f.GoogleHealthy() // it worked until now: start a new run
				}
				if a.paused() || isAudioTimeout(err) {
					// No audio was sent (all outputs paused): not the recognizer's fault.
				} else {
					f.GoogleFailed()
					// Refusals that retrying cannot fix switch at once.
					switch {
					case errors.Is(err, stt.ErrDeepSeekNoBalance):
						f.MarkDown(stt.DownBalance)
					case errors.Is(err, stt.ErrDeepSeekAuth):
						f.MarkDown(stt.DownAuth)
					}
				}
			}
			slog.Warn("STT stream ended, reconnecting...", "name", sc.Name, "recognizer", t.name, "err", err,
				"backoff", sttBackoff, "consecutive_failures", failures())
			if !(canSwitch && f.ShouldUseBackup()) {
				if !wait() {
					return ctx.Err() != nil
				}
			}
		}
		// Every stream gets a fresh client (as before the backup existed).
		if err := client.Close(); err != nil {
			slog.Warn("close old STT client", "err", err)
		}
		client = nil
	}
}

// streamOnce runs one recognizer stream on a fresh view of the audio. When stop
// closes, the view is closed — the recognizer sees the end of its audio and
// flushes its last results — and if it has not returned after stopGrace its
// context is cancelled. byStop reports whether stop ended it.
func streamOnce(ctx context.Context, stream func(context.Context, io.Reader) error, pump *audioPump, stop <-chan struct{}) (err error, byStop bool) {
	view := pump.reader()
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	var stoppedFlag atomic.Bool
	if stop != nil {
		go func() {
			select {
			case <-stop:
				stoppedFlag.Store(true)
				view.close()
				t := time.NewTimer(stopGrace)
				defer t.Stop()
				select {
				case <-t.C:
					cancel()
				case <-done:
				}
			case <-done:
			}
		}()
	}
	err = stream(sctx, view)
	close(done)
	view.close()
	return err, stoppedFlag.Load()
}

// runLower runs the tiers below upper while upper is down, probing upper in
// the background. Returns true on audio EOF / shutdown, false when upper is
// back (or stop closed).
func (a *Agent) runLower(ctx context.Context, pump *audioPump, resultsCh chan<- stt.StreamResult, upper *sttTier, lower []*sttTier, stop <-chan struct{}, why error) (eof bool) {
	f := upper.failover
	if f.EnterBackup() && lower[0].failover != nil {
		// A new outage of upper: give the tier below a clean start. Its
		// failures from an earlier episode (still on Apple when upper came
		// back) must not send this one straight past it.
		lower[0].failover.Reset()
	}
	a.logSwitch(upper.name, lower[0].name, downReason(f, why), why)

	pctx, stopProbe := context.WithCancel(ctx)
	defer stopProbe()
	recovered := make(chan struct{})
	go a.probeLoop(pctx, upper, recovered)

	started := time.Now()
	eof = a.runTiers(ctx, pump, resultsCh, lower, anyClosed(pctx, stop, recovered))
	if eof || ctx.Err() != nil {
		return true
	}
	if isClosed(recovered) {
		a.logSwitch(a.activeName(), upper.name, upper.name+" recovered", nil,
			"after", time.Since(started).Round(time.Second))
	}
	return false
}

// runBackup runs Apple backup streams while upper is down, until upper has
// recovered or stop closed (false), the backup failed (false; the caller
// retries upper), or audio EOF / shutdown (true).
func (a *Agent) runBackup(ctx context.Context, pump *audioPump, resultsCh chan<- stt.StreamResult, upper *sttTier, stop <-chan struct{}, why error) (eof bool) {
	sc := a.streamer
	f := upper.failover
	f.EnterBackup()
	a.logSwitch(upper.name, "apple", downReason(f, why), why)

	pctx, stopProbe := context.WithCancel(ctx)
	defer stopProbe()
	recovered := make(chan struct{})
	go a.probeLoop(pctx, upper, recovered)
	end := anyClosed(pctx, stop, recovered)
	a.backup.SetStop(end)

	started := time.Now()
	back := func() bool {
		if isClosed(recovered) {
			a.logSwitch("apple", upper.name, upper.name+" recovered", nil,
				"after", time.Since(started).Round(time.Second))
		}
		return false
	}
	for {
		a.setActive("apple")
		view := pump.reader()
		err := a.backup.Stream(ctx, view, resultsCh)
		view.close()
		if ctx.Err() != nil {
			return true
		}
		if err == nil {
			slog.Warn("backup STT stream returned nil (audio EOF), ending pipeline", "name", sc.Name)
			return true
		}
		switch {
		case errors.Is(err, stt.ErrBackupStopped):
			return back()
		case errors.Is(err, stt.ErrBackupRotation):
			if isClosed(end) {
				return back()
			}
			slog.Info("backup STT stream rotated, reconnecting", "name", sc.Name)
		default:
			f.BackupFailed()
			slog.Error("backup STT failed, going back to retrying the recognizer above it", "name", sc.Name,
				"recognizer", upper.name, "err", err, "retry_backup_after", f.Policy().BackupCooldown,
				"on_backup", time.Since(started).Round(time.Second))
			a.logSwitch("apple", upper.name, "apple backup failed (retrying "+upper.name+")", err)
			return false
		}
	}
}

// probeLoop checks t every ProbeInterval (BalanceProbeInterval while it has no
// balance) and closes recovered once its failover policy considers it back.
func (a *Agent) probeLoop(ctx context.Context, t *sttTier, recovered chan struct{}) {
	f := t.failover
	skipped := 0
	for {
		timer := time.NewTimer(f.NextProbeIn())
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		var err error
		if f.Down() == stt.DownBalance && t.balanceOK != nil && skipped < balanceSkipMax {
			// Free check first: no point in a real request while the
			// balance API says it is still empty. If the check itself
			// fails, or once an hour anyway, the real probe decides (a 402
			// is not billed) — a broken balance API must not keep us off
			// DeepSeek for good.
			if ok, berr := t.balanceOK(ctx); berr == nil && !ok {
				err = errors.New("balance still used up")
				skipped++
			}
		}
		if err == nil {
			skipped = 0
			err = t.probe(ctx)
			if stt.IsNoBalance(err) {
				f.MarkDown(stt.DownBalance) // probe rarely from now on
			}
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			slog.Info("STT probe failed, staying on the lower recognizer", "name", a.streamer.Name, "recognizer", t.name,
				"err", err, "next_probe", f.ProbeInterval())
		} else {
			slog.Info("STT probe ok", "name", a.streamer.Name, "recognizer", t.name)
		}
		if f.ProbeResult(err == nil) {
			close(recovered)
			return
		}
	}
}

// balanceSkipMax: while out of balance, at most this many probes in a row are
// answered by the free balance check alone (6 × 10 min: a real probe hourly).
const balanceSkipMax = 5

// logSwitch is THE line to grep for: which recognizer subtitles come from now
// and why. After a pipeline restart the same route is taken again without a
// real change: that is logged at Info, not as another switch.
func (a *Agent) logSwitch(from, to, reason string, lastErr error, extra ...any) {
	attrs := []any{"name", a.streamer.Name, "from", from, "to", to, "reason", reason}
	if lastErr != nil {
		attrs = append(attrs, "last_err", lastErr)
	}
	route := from + ">" + to
	if prev, _ := a.lastSwitch.Swap(route).(string); prev == route {
		slog.Info("STT still on the lower recognizer (pipeline restarted)", append(attrs, extra...)...)
		return
	}
	slog.Warn("STT switched recognizer", append(attrs, extra...)...)
}

// downReason says in words why f's recognizer is being left.
func downReason(f *stt.Failover, why error) string {
	switch f.Down() {
	case stt.DownBalance:
		if stt.IsNoBalance(why) {
			return "no balance (HTTP 402)"
		}
		return "no balance (balance API: not available)"
	case stt.DownAuth:
		return "API key refused"
	}
	return fmt.Sprintf("%d failures in a row", f.Failures())
}

// anyClosed returns a channel closed as soon as a or b is closed (nil never
// closes); its goroutine ends with ctx.
func anyClosed(ctx context.Context, a, b <-chan struct{}) <-chan struct{} {
	out := make(chan struct{})
	go func() {
		select {
		case <-a:
		case <-b:
		case <-ctx.Done():
			return
		}
		close(out)
	}()
	return out
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (a *Agent) setActive(name string) { a.active.Store(name) }

// activeName is the recognizer the current (or last) stream ran on.
func (a *Agent) activeName() string {
	if v, ok := a.active.Load().(string); ok {
		return v
	}
	return a.primaryName()
}

// healthyAfter: a stream that ran this long worked; its end does not continue
// an earlier failure run (default 1 min, shortened in tests).
func (a *Agent) healthyAfter() time.Duration {
	if a.healthyRun > 0 {
		return a.healthyRun
	}
	return time.Minute
}

func (a *Agent) paused() bool { return a.ctrl != nil && a.ctrl.IsAllPaused() }

// isAudioTimeout: Google ends a stream that got no audio for ~10 s. With every
// output paused the pipeline sends none, so this is not an outage.
func isAudioTimeout(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Audio Timeout")
}
