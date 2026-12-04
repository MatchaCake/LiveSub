package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	neturl "net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/christian-lee/livesub/internal/config"
	"github.com/christian-lee/livesub/internal/controller"
	"github.com/christian-lee/livesub/internal/health"
	"github.com/christian-lee/livesub/internal/streamurl"
	"github.com/christian-lee/livesub/internal/stt"
	"github.com/christian-lee/livesub/internal/translate"
	"google.golang.org/api/option"
)

// Agent captures audio from a stream, runs STT, and fans out
// translations to the Controller.
type Agent struct {
	streamer   config.StreamerConfig
	translator translate.Translator
	ctrl       *controller.Controller

	// Backup speech recognizer (nil = Google only, the default).
	backup   *stt.AppleSTT
	failover *stt.Failover
	// primary names the primary recognizer for logs: "google" (default) or "deepseek".
	primary string
	// probePrimary checks the primary while on the backup (stt.ProbeGoogle /
	// stt.ProbeDeepSeek); replaced in tests.
	probePrimary func(ctx context.Context) error
	// newPrimary builds the primary recognizer; replaced in tests.
	newPrimary func(ctx context.Context) (primaryRecognizer, error)
	// minBackoff is the first STT reconnect backoff (0 = 1s); shortened in tests.
	minBackoff time.Duration
	// healthyRun: a stream that ran this long was healthy (0 = 1 min); shortened in tests.
	healthyRun time.Duration

	// secondary is Google behind a DeepSeek primary (nil = none): DeepSeek down
	// → Google; Google down too → the Apple backup. See runSTT.
	secondary *sttTier
	// failoverPolicy is the switch policy for every tier (from stt.fallback).
	failoverPolicy stt.FailoverPolicy
	// balanceOK checks the DeepSeek balance (free) before a probe while the
	// primary is down for lack of balance; nil = probe directly.
	balanceOK func(ctx context.Context) (bool, error)
	// active is the recognizer of the current stream (for logs).
	active atomic.Value
	// lastSwitch is the last route logged by logSwitch ("deepseek>google").
	lastSwitch atomic.Value
	// fillers drops filler-only DeepSeek lines before translation (nil = off).
	fillers *controller.FillerFilter

	// Pipeline start (start.go): stream-URL accounts, health reporting, and
	// test hooks for the URL lookup, the capture and the retry pacing.
	cookies      func() []streamurl.Cookie
	health       *health.Tracker
	resolveURL   func(ctx context.Context) (*streamurl.Result, error)
	capture      func(ctx context.Context, url string) (io.ReadCloser, error)
	urlBackoff   []time.Duration
	runningAfter time.Duration
	stallAfter   time.Duration
}

// primaryRecognizer is the part of *stt.GoogleSTT / *stt.DeepSeekSTT the pipeline uses.
type primaryRecognizer interface {
	Stream(ctx context.Context, audio io.Reader, results chan<- stt.StreamResult) error
	SetLockThreshold(n int)
	Close() error
}

// New creates a new Agent for a specific streamer.
func New(streamer config.StreamerConfig, translator translate.Translator, ctrl *controller.Controller) *Agent {
	a := &Agent{
		streamer:   streamer,
		translator: translator,
		ctrl:       ctrl,
	}
	a.SetGoogleOptions(nil)
	return a
}

// SetGoogleOptions sets extra Google client options for every stream and probe
// built after the call (sttbench drill: an unreachable endpoint simulates an
// outage). opts is called each time; nil means none.
func (a *Agent) SetGoogleOptions(opts func() []option.ClientOption) {
	if opts == nil {
		opts = func() []option.ClientOption { return nil }
	}
	sc := a.streamer
	a.primary = "google"
	a.newPrimary = func(ctx context.Context) (primaryRecognizer, error) {
		return stt.NewGoogleSTT(ctx, sc.SourceLang, sc.AltLangs, opts()...)
	}
	a.probePrimary = func(ctx context.Context) error {
		return stt.ProbeGoogle(ctx, sc.SourceLang, sc.AltLangs, 15*time.Second, opts()...)
	}
}

// UseDeepSeek makes DeepSeek ASR the primary recognizer (stt.provider:
// deepseek) instead of Google. key is the resolved API key. The backup and the
// failover policy are unchanged: DeepSeek failures count exactly like Google's.
func (a *Agent) UseDeepSeek(dc config.STTDeepSeekConfig, key string) *Agent {
	sec := func(n int) time.Duration { return time.Duration(n) * time.Second }
	sc := a.streamer
	mk := func() *stt.DeepSeekSTT {
		return &stt.DeepSeekSTT{
			URL:         dc.URL,
			APIKey:      key,
			Language:    sc.SourceLang,
			Client:      deepSeekHTTP,
			Timeout:     sec(dc.TimeoutSec),
			MaxInflight: dc.MaxInflight,
			FailAfter:   dc.FailAfter,
			Seg: stt.Segmenter{
				MaxLen:   sec(dc.MaxSegmentSec),
				QuietFor: time.Duration(dc.PauseMs) * time.Millisecond,
			},
		}
	}
	a.primary = "deepseek"
	a.newPrimary = func(context.Context) (primaryRecognizer, error) { return mk(), nil }
	a.probePrimary = func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		return stt.ProbeDeepSeek(ctx, mk())
	}
	a.failoverPolicy.BalanceProbeInterval = sec(dc.BalanceProbeSec)
	balanceURL := dc.BalanceURL
	if balanceURL == "" && dc.URL != "" {
		// A custom ASR endpoint (proxy, test server): ask the same host.
		if u, err := neturl.Parse(dc.URL); err == nil {
			// Keep a proxy's path prefix: https://proxy/deepseek/v1/tools/asr
			// → https://proxy/deepseek/user/balance.
			u.Path = strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), "/v1/tools/asr") + "/user/balance"
			u.RawQuery = ""
			balanceURL = u.String()
		}
	}
	a.balanceOK = func(ctx context.Context) (bool, error) {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		b, err := stt.GetDeepSeekBalance(ctx, deepSeekHTTP, balanceURL, key)
		return b.Available, err
	}
	url := dc.URL
	if url == "" {
		url = stt.DeepSeekASRURL
	}
	slog.Info("STT primary configured", "name", sc.Name, "provider", "deepseek", "url", url,
		"max_segment_sec", dc.MaxSegmentSec, "lang", sc.SourceLang)
	return a
}

// WithGoogleSecondary puts Google behind a DeepSeek primary: while DeepSeek is
// down (no balance, key refused, failing) subtitles come from Google, and only
// if Google is down too from the Apple backup. No-op unless the primary is
// DeepSeek. opts are extra Google client options (nil = none).
func (a *Agent) WithGoogleSecondary(opts func() []option.ClientOption) *Agent {
	if a.primaryName() != "deepseek" {
		return a
	}
	if opts == nil {
		opts = func() []option.ClientOption { return nil }
	}
	sc := a.streamer
	a.secondary = &sttTier{
		name: "google",
		newClient: func(ctx context.Context) (primaryRecognizer, error) {
			return stt.NewGoogleSTT(ctx, sc.SourceLang, sc.AltLangs, opts()...)
		},
		probe: func(ctx context.Context) error {
			return stt.ProbeGoogle(ctx, sc.SourceLang, sc.AltLangs, 15*time.Second, opts()...)
		},
	}
	slog.Info("STT secondary configured", "name", sc.Name, "provider", "google", "behind", "deepseek")
	return a
}

// WithFillerFilter drops DeepSeek lines that are nothing but fillers / laughter
// (nil or a disabled filter = off).
func (a *Agent) WithFillerFilter(f *controller.FillerFilter) *Agent {
	a.fillers = f
	return a
}

// deepSeekHTTP is shared by all DeepSeek streams (connection reuse). Per-request
// deadlines come from DeepSeekSTT.Timeout.
var deepSeekHTTP = &http.Client{Transport: &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	MaxIdleConnsPerHost:   8,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   10 * time.Second,
	ResponseHeaderTimeout: 60 * time.Second,
	ForceAttemptHTTP2:     true,
}}

func (a *Agent) primaryName() string {
	if a.primary == "" {
		return "google"
	}
	return a.primary
}

// RunSTT runs only the speech-recognition loop of the pipeline on audio until
// audio EOF or ctx is done (sttbench drill). Results go to results.
func (a *Agent) RunSTT(ctx context.Context, audio io.Reader, results chan<- stt.StreamResult) {
	a.runSTT(ctx, audio, results)
}

// WithFallback enables the backup recognizer described by fb (no-op unless
// fb.Active()). secret is the resolved shared secret.
func (a *Agent) WithFallback(fb config.STTFallbackConfig, secret string) *Agent {
	if !fb.Active() || secret == "" {
		return a
	}
	sec := func(n int) time.Duration { return time.Duration(n) * time.Second }
	a.backup = &stt.AppleSTT{
		URL:      fb.URL,
		Secret:   secret,
		Language: a.streamer.SourceLang,
		Engine:   fb.Engine,
		Fast:     !fb.SlowFinals,
		Segment:  sec(fb.SegmentSec),
	}
	a.failoverPolicy = stt.FailoverPolicy{
		FailThreshold:        fb.FailThreshold,
		FailMin:              sec(fb.FailMinSec),
		FailWindow:           sec(fb.FailWindowSec),
		ProbeInterval:        sec(fb.ProbeIntervalSec),
		RecoverAfter:         fb.RecoverAfter,
		BackupCooldown:       sec(fb.BackupCooldownSec),
		BalanceProbeInterval: a.failoverPolicy.BalanceProbeInterval, // set by UseDeepSeek
	}
	a.failover = stt.NewFailover(a.failoverPolicy)
	slog.Info("STT backup configured", "name", a.streamer.Name, "provider", "apple", "url", fb.URL,
		"engine", fb.Engine, "lang", a.streamer.SourceLang)
	return a
}

// Run starts the Agent pipeline: stream capture → STT → translate → controller.
// Blocks until ctx is cancelled or the stream ends.
// Automatically restarts ffmpeg + STT if the audio stream dies.
//
// Two kinds of restart: no stream URL (Bilibili gives none for this stream —
// paced by DefaultURLBackoff up to 5 min, logged once per reason, see
// start.go) and everything else (ffmpeg / CDN / STT — 1 s doubling to 30 s).
func (a *Agent) Run(ctx context.Context) error {
	sc := a.streamer
	backoff := time.Second
	const maxBackoff = 30 * time.Second
	retry := &urlRetry{backoff: a.urlBackoff}

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		pipelineStart := time.Now()
		ran, err := a.runPipeline(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}

		var uerr *streamurl.Error
		if errors.As(err, &uerr) {
			now := time.Now()
			wait, news := retry.failed(uerr, now)
			a.logURLFailure(retry, uerr, wait, news, now)
			a.health.Failed(sc.RoomID, uerr.Kind.String(), uerr.Code, uerr.Reason(), wait)
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}
		if retry.fails > 0 {
			slog.Warn("got stream URL again", "name", sc.Name, "after_failures", retry.fails,
				"down_for", time.Since(retry.since).Round(time.Second))
			retry.reset()
		}

		// A pipeline that ran for a while was healthy — restart quickly instead
		// of inheriting backoff escalated by long-past failures.
		if time.Since(pipelineStart) > time.Minute {
			backoff = time.Second
		}

		if err != nil {
			slog.Warn("pipeline ended, restarting...", "name", sc.Name, "err", err, "backoff", backoff)
		} else {
			slog.Warn("pipeline ended normally (stream EOF?), restarting...", "name", sc.Name, "backoff", backoff)
		}
		if ran {
			a.health.Down(sc.RoomID)
		} else {
			why := "拿到了播放地址，但读不到音频（ffmpeg 读流失败或几秒就断）"
			if err != nil && !strings.Contains(err.Error(), "ffmpeg") {
				why = "拿到了播放地址，但字幕管线没跑起来：" + shortErr(err)
			}
			a.health.Failed(sc.RoomID, "capture", 0, why, backoff)
		}

		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return ctx.Err()
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func shortErr(err error) string {
	s := err.Error()
	if r := []rune(s); len(r) > 120 {
		s = string(r[:120]) + "…"
	}
	return s
}

// runPipeline runs one cycle of: get stream URL → ffmpeg capture → STT → translate.
// Returns when the audio stream ends (ffmpeg dies) or ctx is cancelled; ran
// reports whether audio flowed long enough to count as running.
func (a *Agent) runPipeline(ctx context.Context) (ran bool, err error) {
	sc := a.streamer

	// 1. Get live stream URL (legacy → v2 → with an account; see streamurl)
	res, err := a.resolve(ctx)
	if err != nil {
		return false, err
	}
	if len(res.Attempts) > 0 {
		tried := make([]string, len(res.Attempts))
		for i, t := range res.Attempts {
			tried[i] = t.String()
		}
		slog.Info("got stream URL", "name", sc.Name, "room", sc.RoomID, "via", res.Step,
			"format", res.Format, "codec", res.Codec, "failed_first", strings.Join(tried, "; "))
	} else {
		slog.Info("got stream URL", "name", sc.Name, "room", sc.RoomID, "via", res.Step, "format", res.Format)
	}

	// 2. Audio capture via ffmpeg
	rawAudio, err := a.captureAudio(ctx, res.URL)
	if err != nil {
		return false, err
	}
	counted := &countingReader{ReadCloser: rawAudio}
	audioReader := io.ReadCloser(counted)
	defer audioReader.Close()
	stopWatch, healthy := a.watchRunning(ctx, counted)
	defer func() { stopWatch(); ran = healthy.Load() }()

	// 3. STT: the goroutine below owns the recognizer clients (see runSTT).

	// Pipeline: STT → Translate fan-out → Controller
	pauseReader := &pausableReader{inner: audioReader, isPaused: func() bool {
		return a.ctrl.IsAllPaused()
	}}

	resultsCh := make(chan stt.StreamResult, 50)

	// STT goroutine: Google with reconnects (and the backup recognizer when
	// Google is down, if configured). Closes resultsCh when audio hits EOF —
	// the caller then restarts the whole pipeline.
	go func() {
		defer close(resultsCh)
		a.runSTT(ctx, pauseReader, resultsCh)
	}()

	// Dispatch STT results to translation pool
	workerCount := len(sc.Outputs) * 3
	if workerCount < 3 {
		workerCount = 3
	}
	sem := make(chan struct{}, workerCount)
	slog.Info("translation pool", "streamer", sc.Name, "outputs", len(sc.Outputs), "workers", workerCount)

	seq := 0
	var translateWg sync.WaitGroup
	for result := range resultsCh {
		if !result.IsFinal {
			continue
		}

		slog.Info("STT final", "name", sc.Name,
			"conf", result.Confidence, "text", result.Text, "lang", result.Language)

		if a.ctrl.IsAllPaused() {
			continue
		}

		// Drop non-speech before spending a translation call on it (STT
		// placeholders, punctuation, lone particles). Done before taking a seq
		// so outputs don't wait on a gap.
		text, reason, junk := controller.JunkSource(result.Text)
		if junk {
			slog.Info("skipping junk STT", "name", sc.Name, "reason", reason, "text", result.Text)
			continue
		}
		// DeepSeek writes laughs / exclamations out as lines of their own
		// (哈哈, 啊, えー, うん): not worth a translation or a danmaku.
		if result.Provider == "deepseek" && a.fillers.Filler(text) {
			slog.Info("skipping junk STT", "name", sc.Name, "reason", "filler only", "text", result.Text)
			continue
		}

		currentSeq := seq
		seq++

		sem <- struct{}{} // acquire worker slot
		translateWg.Add(1)
		go func(s int, text, lang string) {
			defer func() { <-sem }() // release worker slot
			defer translateWg.Done()
			controller.TranslateAndSubmit(ctx, a.ctrl, a.translator, s, text, lang, sc.Outputs)
		}(currentSeq, text, result.Language)
	}

	translateWg.Wait()
	return healthy.Load(), nil
}

// pausableReader wraps an audio reader and discards audio when paused.
type pausableReader struct {
	inner    io.ReadCloser
	isPaused func() bool
	drain    [3200]byte // pre-allocated buffer for draining audio while paused (100ms of 16kHz 16-bit mono)
}

func (r *pausableReader) Read(p []byte) (int, error) {
	for r.isPaused() {
		if _, err := r.inner.Read(r.drain[:]); err != nil {
			return 0, err
		}
		time.Sleep(50 * time.Millisecond)
	}
	return r.inner.Read(p)
}

func (r *pausableReader) Close() error {
	return r.inner.Close()
}

// isSTTRotation reports whether err is Google STT's normal max-stream-duration
// cutoff (OutOfRange, ~305s), which requires a reconnect but is not a failure.
func isSTTRotation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Exceeded maximum allowed stream duration")
}
