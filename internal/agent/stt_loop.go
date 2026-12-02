package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/christian-lee/livesub/internal/stt"
)

// runSTT feeds audio to the primary recognizer (Google, or DeepSeek with
// stt.provider: deepseek; "Google" below means whichever is primary), reconnecting on its ~305 s rotation, language-lock
// rebuilds and errors (with backoff), until audio EOF or ctx is done.
//
// With a backup configured (WithFallback) a run of Google failures — FailThreshold
// in a row, or failing for FailWindow — moves the audio to the backup recognizer
// while a prober checks Google in the background; RecoverAfter good probes bring it
// back. If the backup fails too, the loop goes back to retrying Google exactly as
// without a backup and leaves the backup alone for BackupCooldown.
func (a *Agent) runSTT(ctx context.Context, audio io.Reader, resultsCh chan<- stt.StreamResult) {
	sc := a.streamer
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
	// Paces the language-lock watchdog over this pipeline's streams.
	var lockGuard stt.LockGuard
	// Single reader of the audio; every stream gets its own view (see audioPump).
	pump := newAudioPump(ctx, audio)

	wait := func() bool {
		select {
		case <-time.After(sttBackoff):
		case <-ctx.Done():
			return false
		}
		sttBackoff = min(sttBackoff*2, maxSTTBackoff)
		return true
	}

	for {
		if ctx.Err() != nil {
			return
		}
		if a.failover != nil && a.failover.ShouldUseBackup() {
			if client != nil {
				client.Close()
				client = nil
			}
			if eof := a.runBackup(ctx, pump, resultsCh); eof || ctx.Err() != nil {
				return
			}
			sttBackoff = minBackoff
			continue
		}

		if client == nil {
			c, err := a.newPrimary(ctx)
			if err != nil {
				if a.failover == nil {
					slog.Error("STT reconnect failed", "err", err)
					return
				}
				a.failover.GoogleFailed()
				slog.Warn("STT client create failed", "name", sc.Name, "err", err,
					"consecutive_failures", a.failover.Failures(), "backoff", sttBackoff)
				if !a.failover.ShouldUseBackup() && !wait() {
					return
				}
				continue
			}
			client = c
		}

		streamStart := time.Now()
		client.SetLockThreshold(lockGuard.Threshold())
		view := pump.reader()
		err := client.Stream(ctx, view, resultsCh)
		view.close()
		if ctx.Err() != nil {
			return
		}
		lockGuard.Observe(err)

		if err == nil {
			// Stream returned nil = audio reader EOF → ffmpeg died.
			// Signal caller to restart the whole pipeline. The failover state
			// outlives the pipeline: a stream that worked for a while must
			// clear old failures here, or two transient errors hours apart
			// would switch to the backup (DeepSeek streams never rotate, so
			// the rotation reset below never happens for them).
			if time.Since(streamStart) > a.healthyAfter() {
				a.googleHealthy()
			}
			slog.Warn("STT stream returned nil (audio EOF), ending pipeline", "name", sc.Name)
			return
		}

		// A stream that ran for a while was healthy — don't punish the next
		// reconnect for long-past failures.
		ranLong := time.Since(streamStart) > a.healthyAfter()
		if ranLong {
			sttBackoff = minBackoff
		}

		switch {
		case isSTTRotation(err):
			// Google STT enforces a ~305s max stream duration; hitting it is
			// normal operation, not a failure. Reconnect immediately so
			// subtitles don't go dark during the wait.
			slog.Info("STT stream rotated (max duration), reconnecting immediately", "name", sc.Name)
			a.googleHealthy()
		case errors.Is(err, stt.ErrLanguageLock):
			// Google decided this stream was in an alternative language and
			// it was producing only empty results: a new stream re-detects
			// the language on fresh audio. No backoff sleep — LockGuard asks
			// for more evidence each time and gives up after a few in a row.
			slog.Warn("STT stream was language-locked, reconnecting immediately", "name", sc.Name,
				"after", time.Since(streamStart).Round(time.Second), "consecutive", lockGuard.Streak())
			a.googleHealthy()
		default:
			// Real STT error — back off before reconnecting.
			if a.failover != nil {
				if ranLong {
					a.failover.GoogleHealthy() // it worked until now: start a new run
				}
				if a.paused() || isAudioTimeout(err) {
					// No audio was sent (all outputs paused): not Google's fault.
				} else {
					a.failover.GoogleFailed()
				}
			}
			slog.Warn("STT stream ended, reconnecting...", "name", sc.Name, "err", err, "backoff", sttBackoff,
				"consecutive_failures", a.failures())
			if a.failover == nil || !a.failover.ShouldUseBackup() {
				if !wait() {
					return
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

// runBackup runs backup streams until Google has recovered (false), the backup
// failed (false; the caller retries Google), or audio EOF / shutdown (true).
func (a *Agent) runBackup(ctx context.Context, pump *audioPump, resultsCh chan<- stt.StreamResult) (eof bool) {
	sc := a.streamer
	f := a.failover
	f.EnterBackup()
	slog.Warn("primary STT unavailable, switching to backup recognizer", "name", sc.Name, "primary", a.primaryName(), "provider", "apple",
		"consecutive_failures", f.Failures())

	pctx, stopProbe := context.WithCancel(ctx)
	defer stopProbe()
	recovered := make(chan struct{})
	go a.probeLoop(pctx, recovered)
	a.backup.SetStop(recovered)

	started := time.Now()
	for {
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
			slog.Warn("primary STT recovered, switching back from backup recognizer", "name", sc.Name, "primary", a.primaryName(),
				"on_backup", time.Since(started).Round(time.Second))
			return false
		case errors.Is(err, stt.ErrBackupRotation):
			select {
			case <-recovered:
				slog.Warn("primary STT recovered, switching back from backup recognizer", "name", sc.Name, "primary", a.primaryName(),
					"on_backup", time.Since(started).Round(time.Second))
				return false
			default:
			}
			slog.Info("backup STT stream rotated, reconnecting", "name", sc.Name)
		default:
			f.BackupFailed()
			slog.Error("backup STT failed, going back to retrying the primary", "name", sc.Name, "primary", a.primaryName(), "err", err,
				"retry_backup_after", f.Policy().BackupCooldown, "on_backup", time.Since(started).Round(time.Second))
			return false
		}
	}
}

// probeLoop checks Google every ProbeInterval and closes recovered once the
// failover policy considers it back.
func (a *Agent) probeLoop(ctx context.Context, recovered chan struct{}) {
	t := time.NewTicker(a.failover.Policy().ProbeInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		err := a.probePrimary(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			slog.Info("primary STT probe failed, staying on backup", "name", a.streamer.Name, "primary", a.primaryName(), "err", err)
		} else {
			slog.Info("primary STT probe ok", "name", a.streamer.Name, "primary", a.primaryName())
		}
		if a.failover.ProbeResult(err == nil) {
			close(recovered)
			return
		}
	}
}

// healthyAfter: a stream that ran this long worked; its end does not continue
// an earlier failure run (default 1 min, shortened in tests).
func (a *Agent) healthyAfter() time.Duration {
	if a.healthyRun > 0 {
		return a.healthyRun
	}
	return time.Minute
}

func (a *Agent) googleHealthy() {
	if a.failover != nil {
		a.failover.GoogleHealthy()
	}
}

func (a *Agent) failures() int {
	if a.failover == nil {
		return 0
	}
	return a.failover.Failures()
}

func (a *Agent) paused() bool { return a.ctrl != nil && a.ctrl.IsAllPaused() }

// isAudioTimeout: Google ends a stream that got no audio for ~10 s. With every
// output paused the pipeline sends none, so this is not an outage.
func isAudioTimeout(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Audio Timeout")
}
