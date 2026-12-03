package translate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Failover translates with DeepSeek and lets Gemini stand in, line by line and
// while DeepSeek is down. One Failover is shared by every room (one DeepSeek
// account, one state). Rules (mirroring the STT recognizer chain):
//
//   - Each line: DeepSeek first. If that call fails, or its reply is rejected by
//     checkResult (still Japanese, romaji, commentary), the same line is
//     translated by Gemini — a line is never dropped because DeepSeek failed.
//   - Leaving DeepSeek: FailAfter failed calls in a row (default 3), or at once
//     on 401/403 (key refused) and 402 (balance used up). While switched every
//     line goes straight to Gemini (no DeepSeek timeout in front of it).
//   - Coming back: the next line after ProbeEvery (60 s) is a probe — it goes to
//     DeepSeek first and, if that works, DeepSeek is primary again. A failed
//     probe doubles the wait (≤ MaxProbeEvery, 10 min); so does failing again
//     within 5 min of coming back (no flapping). No balance / key refused: probe
//     every BalanceProbeEvery (10 min), and first ask the free balance endpoint
//     (BalanceOK): no billed call while it says is_available=false, except a
//     real probe once an hour anyway and whenever the balance check itself fails.
//
// A rejected reply is not an outage (the API works; the line just needs Gemini).
type Failover struct {
	Primary *DeepSeekTranslator
	Backup  Translator // Gemini chain; nil = none (a failed line then fails)

	FailAfter         int           // default 3
	ProbeEvery        time.Duration // default 60 s
	MaxProbeEvery     time.Duration // default 10 min
	BalanceProbeEvery time.Duration // default 10 min
	// BalanceOK asks the free balance endpoint (nil = always probe for real).
	BalanceOK func(ctx context.Context) (bool, error)
	Now       func() time.Time // tests

	servedPrimary atomic.Int64 // lines translated by DeepSeek
	servedBackup  atomic.Int64 // lines translated by the backup

	mu          sync.Mutex
	onBackup    bool
	fails       int // DeepSeek failures in a row
	lastErr     error
	reason      string
	since       time.Time // when we switched to the backup
	nextProbe   time.Time
	probing     bool
	interval    time.Duration // current probe interval (doubles on failed probes)
	fatal       bool          // left because of 401/402/403
	noBalance   bool
	lastReal    time.Time // last billed probe while fatal
	recoveredAt time.Time
}

const (
	reflapWindow    = 5 * time.Minute
	realProbeMaxGap = time.Hour
	balanceTimeout  = 3 * time.Second
)

func (f *Failover) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

func (f *Failover) failAfter() int {
	if f.FailAfter <= 0 {
		return 3
	}
	return f.FailAfter
}

func (f *Failover) probeEvery() time.Duration {
	if f.ProbeEvery <= 0 {
		return time.Minute
	}
	return f.ProbeEvery
}

func (f *Failover) maxProbeEvery() time.Duration {
	if f.MaxProbeEvery <= 0 {
		return 10 * time.Minute
	}
	return f.MaxProbeEvery
}

func (f *Failover) balanceProbeEvery() time.Duration {
	if f.BalanceProbeEvery <= 0 {
		return 10 * time.Minute
	}
	return f.BalanceProbeEvery
}

// OnBackup reports whether Gemini is currently standing in for DeepSeek.
func (f *Failover) OnBackup() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.onBackup
}

// Translate translates one line (see the type comment for the rules).
func (f *Failover) Translate(ctx context.Context, text, sourceLang, targetLang string) (string, error) {
	if strings.TrimSpace(text) == "" {
		return "", nil
	}
	use, probe := f.usePrimary(ctx)
	var (
		keep     string // a rejected-but-usable DeepSeek reply, if Gemini fails too
		haveKeep bool
		dsErr    error
	)
	if use {
		res, err := f.Primary.Translate(ctx, text, sourceLang, targetLang)
		switch {
		case err != nil && ctx.Err() != nil:
			// Caller cancelled (stream ended) — not DeepSeek's fault.
			f.release(probe)
			return "", ctx.Err()
		case err != nil:
			dsErr = err
			f.failed(err, probe)
		default:
			res = strings.TrimSpace(res)
			f.succeeded(probe)
			rej := checkResult(text, res, sourceLang, targetLang)
			if rej == nil {
				res = singleLine(res)
				f.servedPrimary.Add(1)
				slog.Debug("translated", "from", text, "to", res, "target", targetLang, "model", f.Primary.ModelName())
				return res, nil
			}
			slog.Warn("translation rejected, trying next model", "reason", rej.reason,
				"model", f.Primary.ModelName(), "source", text, "result", truncForLog(res))
			if rej.keep {
				keep, haveKeep = singleLine(res), true
			}
			dsErr = fmt.Errorf("%s: unusable output (%s)", f.Primary.ModelName(), rej.reason)
		}
	}
	if f.Backup == nil {
		if haveKeep {
			f.servedPrimary.Add(1)
			return keep, nil
		}
		if dsErr == nil {
			dsErr = errors.New("deepseek is switched off and there is no backup")
		}
		return "", dsErr
	}
	res, err := f.Backup.Translate(ctx, text, sourceLang, targetLang)
	if err != nil {
		if haveKeep {
			f.servedPrimary.Add(1)
			return keep, nil
		}
		if dsErr != nil {
			return "", errors.Join(dsErr, err)
		}
		return "", err
	}
	f.servedBackup.Add(1)
	return res, nil
}

// Served returns how many lines DeepSeek and the backup have translated.
func (f *Failover) Served() (primary, backup int64) {
	return f.servedPrimary.Load(), f.servedBackup.Load()
}

// KeyChanged: a new API key was installed. If DeepSeek was left because the key
// was refused or the balance ran out, the next line probes at once instead of
// waiting up to 10 minutes.
func (f *Failover) KeyChanged() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.onBackup && f.fatal {
		f.nextProbe = time.Time{}
		f.lastReal = time.Time{} // probe for real: the balance check says nothing about a new key
	}
}

// usePrimary decides whether this line goes to DeepSeek; probe = it is the
// line that tests whether DeepSeek is back.
func (f *Failover) usePrimary(ctx context.Context) (use, probe bool) {
	f.mu.Lock()
	if !f.onBackup {
		f.mu.Unlock()
		return true, false
	}
	now := f.now()
	if f.probing || now.Before(f.nextProbe) {
		f.mu.Unlock()
		return false, false
	}
	f.probing = true
	checkBalance := f.fatal && f.BalanceOK != nil && now.Sub(f.lastReal) < realProbeMaxGap
	f.mu.Unlock()

	if checkBalance {
		bctx, cancel := context.WithTimeout(ctx, balanceTimeout)
		ok, err := f.BalanceOK(bctx)
		cancel()
		if err == nil && !ok {
			f.mu.Lock()
			f.probing = false
			f.nextProbe = f.now().Add(f.balanceProbeEvery())
			next := f.balanceProbeEvery()
			f.mu.Unlock()
			slog.Info("translate probe: staying on gemini", "provider", "deepseek",
				"err", "balance still used up", "next_probe", next)
			return false, false
		}
		// Balance available, or the balance check itself failed: a broken
		// balance API must not keep DeepSeek off for good — probe for real.
	}
	f.mu.Lock()
	if f.fatal {
		f.lastReal = f.now()
	}
	f.mu.Unlock()
	return true, true
}

// release gives up a probe slot without a verdict (caller cancelled).
func (f *Failover) release(probe bool) {
	if !probe {
		return
	}
	f.mu.Lock()
	f.probing = false
	f.mu.Unlock()
}

func (f *Failover) succeeded(probe bool) {
	f.mu.Lock()
	f.fails = 0
	if !f.onBackup {
		f.mu.Unlock()
		return
	}
	if !probe {
		// A line that started before the switch finished fine: no verdict.
		f.mu.Unlock()
		return
	}
	now := f.now()
	after := now.Sub(f.since).Round(time.Second)
	f.onBackup, f.probing, f.fatal, f.noBalance = false, false, false, false
	f.recoveredAt = now
	f.mu.Unlock()
	slog.Warn("translate switched provider", "from", "gemini", "to", "deepseek",
		"reason", "deepseek recovered", "after", after)
}

func (f *Failover) failed(err error, probe bool) {
	var de *DeepSeekError
	isFatal := errors.As(err, &de) && de.Fatal()
	noBal := isFatal && de.NoBalance()

	f.mu.Lock()
	now := f.now()
	f.lastErr = err
	if f.onBackup {
		if !probe {
			f.mu.Unlock()
			return
		}
		f.probing = false
		f.fatal, f.noBalance = isFatal, noBal
		var next time.Duration
		if isFatal {
			next = f.balanceProbeEvery()
		} else {
			f.interval = min(2*f.interval, f.maxProbeEvery())
			next = f.interval
		}
		f.nextProbe = now.Add(next)
		f.mu.Unlock()
		slog.Info("translate probe: staying on gemini", "provider", "deepseek", "err", err, "next_probe", next)
		return
	}
	f.fails++
	if !isFatal && f.fails < f.failAfter() {
		n := f.fails
		f.mu.Unlock()
		slog.Warn("translate: deepseek failed, this line goes to gemini", "err", err,
			"failures", fmt.Sprintf("%d/%d", n, f.failAfter()))
		return
	}
	// Switch to Gemini.
	reason := fmt.Sprintf("%d failures in a row", f.fails)
	switch {
	case noBal:
		reason = "no balance (HTTP 402)"
	case isFatal:
		reason = fmt.Sprintf("key refused (HTTP %d)", de.Status)
	}
	f.onBackup, f.fatal, f.noBalance = true, isFatal, noBal
	f.reason, f.since, f.fails = reason, now, 0
	switch {
	case isFatal:
		f.interval = f.probeEvery()
		f.nextProbe = now.Add(f.balanceProbeEvery())
		f.lastReal = now
	case !f.recoveredAt.IsZero() && now.Sub(f.recoveredAt) < reflapWindow:
		f.interval = min(2*max(f.interval, f.probeEvery()), f.maxProbeEvery())
		f.nextProbe = now.Add(f.interval)
	default:
		f.interval = f.probeEvery()
		f.nextProbe = now.Add(f.interval)
	}
	next := f.nextProbe.Sub(now)
	f.mu.Unlock()
	slog.Warn("translate switched provider", "from", "deepseek", "to", "gemini",
		"reason", reason, "last_err", err, "next_probe", next)
}
