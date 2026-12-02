package stt

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// DeepSeekSTT recognizes speech with DeepSeek's speech-to-text tool API
// (POST https://api.deepseek.com/v1/tools/asr, https://api-docs.deepseek.com/guides/asr).
//
// That API is not streaming: one request carries a whole file (16-bit PCM WAV,
// ≤ 120 s, ≤ 8 MiB) and returns the complete transcript, with no interim
// results and no timestamps; the language is detected from the audio. So the
// live audio is cut into utterances by a Segmenter and each one is uploaded
// on its own. A subtitle line therefore appears once the speaker pauses
// (QuietFor) plus the request time — or after MaxLen of non-stop speech.
//
// Bounded by design, so a slow or dead API can never freeze the pipeline:
//   - each request has a Timeout and at most MaxRetries retries (429/5xx/
//     network errors only), each retry only while the segment is still fresh;
//   - at most MaxInflight requests run at once; if segments pile up beyond
//     MaxQueue (API slower than real time) the oldest waiting one is dropped;
//   - FailAfter segments failing in a row (1 if none has succeeded yet in this
//     stream, as for a Google stream that cannot open), or an auth/balance error
//     (401/402/403), end the stream with an error: the agent counts it as a primary failure and
//     the existing failover policy moves to the backup recognizer;
//   - results are emitted in audio order.
//
// The API key is only ever sent in the Authorization header; errors carry the
// HTTP status and DeepSeek's short message, never the key or audio.
type DeepSeekSTT struct {
	URL      string // default DeepSeekASRURL
	APIKey   string
	Language string // the streamer's source language, reported on results (lowercased)
	Client   *http.Client

	Timeout     time.Duration // per request (default 10 s)
	MaxRetries  int           // per segment, for retryable errors (default 1; <0 = none)
	MaxInflight int           // concurrent requests (default 2)
	MaxQueue    int           // segments waiting for a request slot before the oldest is dropped (default 3)
	FailAfter   int           // consecutive failed segments that end the stream (default 3)
	IdleFlush   time.Duration // no audio for this long (paused) sends what is buffered (default 1.5 s)

	Seg Segmenter // segmentation parameters (zero value = defaults)
}

// DeepSeekASRURL is the official endpoint.
const DeepSeekASRURL = "https://api.deepseek.com/v1/tools/asr"

var (
	// ErrDeepSeekAuth: the API refused the key or the account (401/402/403).
	// Retrying will not help until someone fixes the key or tops up the balance.
	ErrDeepSeekAuth = errors.New("stt: DeepSeek refused the API key or account")
	// ErrDeepSeekNoBalance (with ErrDeepSeekAuth): HTTP 402, the account's
	// balance is used up.
	ErrDeepSeekNoBalance = errors.New("stt: DeepSeek balance is used up")
	// ErrDeepSeekFailing: FailAfter segments in a row could not be recognized.
	ErrDeepSeekFailing = errors.New("stt: DeepSeek ASR failing")
)

// deepSeekError is one failed request.
type deepSeekError struct {
	Status  int    // HTTP status; 0 = transport error / timeout
	Msg     string // short, from DeepSeek's error body or the transport
	Timeout bool   // no answer within Timeout
}

func (e *deepSeekError) Error() string {
	if e.Status == 0 {
		return "deepseek asr: " + e.Msg
	}
	return fmt.Sprintf("deepseek asr: HTTP %d: %s", e.Status, e.Msg)
}

// retryable: busy / transient. A timeout is not retried: the segment has
// already waited Timeout and a retry would only push later subtitles back.
func (e *deepSeekError) retryable() bool {
	if e.Timeout {
		return false
	}
	return e.Status == 0 || e.Status == http.StatusTooManyRequests || e.Status == http.StatusRequestTimeout || e.Status >= 500
}

func (e *deepSeekError) fatal() bool {
	return e.Status == http.StatusUnauthorized || e.Status == http.StatusPaymentRequired || e.Status == http.StatusForbidden
}

func (d *DeepSeekSTT) url() string {
	if d.URL == "" {
		return DeepSeekASRURL
	}
	return d.URL
}

func (d *DeepSeekSTT) client() *http.Client {
	if d.Client != nil {
		return d.Client
	}
	return http.DefaultClient
}

func (d *DeepSeekSTT) timeout() time.Duration {
	if d.Timeout <= 0 {
		return 10 * time.Second
	}
	return d.Timeout
}

func orDefault(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

// SetLockThreshold is a no-op: DeepSeek detects the language per request, so a
// stream cannot lock onto a wrong language.
func (d *DeepSeekSTT) SetLockThreshold(int) {}

// Close releases idle connections.
func (d *DeepSeekSTT) Close() error {
	d.client().CloseIdleConnections()
	return nil
}

// wavFile wraps 16 kHz s16le mono PCM in a WAV header.
func wavFile(pcm []byte) []byte {
	var b bytes.Buffer
	b.Grow(44 + len(pcm))
	w := func(v any) { _ = binary.Write(&b, binary.LittleEndian, v) }
	b.WriteString("RIFF")
	w(uint32(36 + len(pcm)))
	b.WriteString("WAVEfmt ")
	w(uint32(16))
	w(uint16(1)) // PCM
	w(uint16(1)) // mono
	w(uint32(segRate))
	w(uint32(bytesPerSec))
	w(uint16(2))  // block align
	w(uint16(16)) // bits
	b.WriteString("data")
	w(uint32(len(pcm)))
	b.Write(pcm)
	return b.Bytes()
}

// recognize uploads one segment (one attempt).
func (d *DeepSeekSTT) recognize(ctx context.Context, pcm []byte) (string, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "audio.wav")
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(wavFile(pcm)); err != nil {
		return "", err
	}
	if err := mw.Close(); err != nil {
		return "", err
	}
	rctx, cancel := context.WithTimeout(ctx, d.timeout())
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, d.url(), &body)
	if err != nil {
		return "", &deepSeekError{Msg: "bad request URL"}
	}
	req.Header.Set("Authorization", "Bearer "+d.APIKey)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := d.client().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if rctx.Err() != nil {
			return "", &deepSeekError{Msg: fmt.Sprintf("timed out after %s", d.timeout()), Timeout: true}
		}
		msg := "request failed"
		if ue := (*url.Error)(nil); errors.As(err, &ue) {
			msg = "request failed: " + ue.Err.Error() // without the URL wrapper
		}
		return "", &deepSeekError{Msg: msg}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", &deepSeekError{Msg: "response cut off", Timeout: rctx.Err() != nil}
	}
	if resp.StatusCode != http.StatusOK {
		return "", &deepSeekError{Status: resp.StatusCode, Msg: errorMessage(raw)}
	}
	var out struct {
		Text       *string `json:"text"`
		DurationMs int64   `json:"duration_ms"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Text == nil {
		return "", &deepSeekError{Status: resp.StatusCode, Msg: "unexpected response body"}
	}
	return strings.TrimSpace(*out.Text), nil
}

// errorMessage extracts DeepSeek's error message ({"error":{"message":…}}), short.
func errorMessage(raw []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	msg := ""
	if json.Unmarshal(raw, &e) == nil {
		msg = e.Error.Message
		if msg == "" {
			msg = e.Error.Type
		}
	}
	if msg == "" {
		msg = strings.TrimSpace(string(raw))
	}
	if r := []rune(msg); len(r) > 160 {
		msg = string(r[:160]) + "…"
	}
	return msg
}

// recognizeWithRetry tries a segment up to 1+MaxRetries times. A retry is only
// made for retryable errors and while the segment is younger than 2×Timeout
// (a subtitle that late is useless and would delay the ones after it).
func (d *DeepSeekSTT) recognizeWithRetry(ctx context.Context, seg Segment, born time.Time) (string, error) {
	retries := d.MaxRetries
	if retries == 0 {
		retries = 1
	}
	backoff := 500 * time.Millisecond
	for attempt := 0; ; attempt++ {
		text, err := d.recognize(ctx, seg.PCM)
		if err == nil || ctx.Err() != nil {
			return text, err
		}
		var de *deepSeekError
		if !errors.As(err, &de) || !de.retryable() || attempt >= retries || time.Since(born)+backoff > 2*d.timeout() {
			return "", err
		}
		slog.Debug("DeepSeek ASR retry", "err", err, "attempt", attempt+1)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return "", ctx.Err()
		}
		backoff *= 2
	}
}

type dsJob struct {
	seq  int
	seg  Segment
	born time.Time
}

type dsDone struct {
	seq  int
	seg  Segment
	text string
	err  error
}

// Stream reads 16 kHz s16le mono audio until EOF, ctx end or failure, and sends
// one final result per recognized segment. Returns nil on audio EOF (after the
// last segments are recognized), ErrDeepSeekAuth / ErrDeepSeekFailing (wrapped)
// when the API is unusable.
func (d *DeepSeekSTT) Stream(ctx context.Context, audio io.Reader, results chan<- StreamResult) error {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	inflight := max(orDefault(d.MaxInflight, 2), 1)
	maxQueue := orDefault(d.MaxQueue, 3)
	failAfter := orDefault(d.FailAfter, 3)
	idle := d.IdleFlush
	if idle <= 0 {
		idle = 1500 * time.Millisecond
	}
	lang := strings.ToLower(d.Language)
	seg := d.Seg // per-stream state

	// Reader goroutine: the only reader of audio for this stream.
	type chunk struct {
		b   []byte
		err error
	}
	chunks := make(chan chunk, 4)
	go func() {
		for {
			buf := make([]byte, 3200)
			n, err := audio.Read(buf)
			var c chunk
			if n > 0 {
				c.b = buf[:n]
			}
			c.err = err
			select {
			case chunks <- c:
			case <-sctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	jobs := make(chan dsJob)
	done := make(chan dsDone, inflight)
	var wg sync.WaitGroup
	for range inflight {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				var j dsJob
				select {
				case j = <-jobs:
				case <-sctx.Done():
					return
				}
				text, err := d.recognizeWithRetry(sctx, j.seg, j.born)
				select {
				case done <- dsDone{seq: j.seq, seg: j.seg, text: text, err: err}:
				case <-sctx.Done():
					return
				}
			}
		}()
	}
	defer func() {
		cancel()
		wg.Wait()
	}()

	var (
		queue     []dsJob
		nextSeq   int
		emitSeq   int // next seq to emit
		finished  = map[int]dsDone{}
		running   int
		failures  int
		anyOK     bool // a segment was recognized in this stream
		lastErr   error
		audioDone bool
		dropped   int
	)
	idleTimer := time.NewTimer(idle)
	defer idleTimer.Stop()

	enqueue := func(s Segment) {
		queue = append(queue, dsJob{seq: nextSeq, seg: s, born: time.Now()})
		nextSeq++
		if len(queue) > maxQueue {
			// API slower than real time: drop the oldest waiting segment rather
			// than let every later subtitle fall further behind.
			old := queue[0]
			queue = queue[1:]
			finished[old.seq] = dsDone{seq: old.seq, seg: old.seg, err: errDropped}
			dropped++
			slog.Warn("DeepSeek ASR too slow, dropped a segment", "segment_sec", (old.seg.End - old.seg.Start).Seconds(),
				"dropped_total", dropped, "inflight", running)
		}
	}

	for {
		// Emit in order.
		for {
			r, ok := finished[emitSeq]
			if !ok {
				break
			}
			delete(finished, emitSeq)
			emitSeq++
			switch {
			case r.err == nil:
				failures, anyOK = 0, true
				if r.text != "" {
					select {
					case results <- StreamResult{Text: r.text, IsFinal: true, Language: lang, End: r.seg.End, Provider: "deepseek"}:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
			case errors.Is(r.err, errDropped):
				// not the API's fault in itself; a dead API shows up as failures
			default:
				var de *deepSeekError
				if errors.As(r.err, &de) && de.fatal() {
					if de.Status == http.StatusPaymentRequired {
						return fmt.Errorf("%w: %w: %v", ErrDeepSeekAuth, ErrDeepSeekNoBalance, r.err)
					}
					return fmt.Errorf("%w: %v", ErrDeepSeekAuth, r.err)
				}
				failures++
				lastErr = r.err
				slog.Warn("DeepSeek ASR segment failed", "err", r.err, "consecutive", failures,
					"segment_sec", (r.seg.End - r.seg.Start).Seconds())
				if failures >= failAfter || !anyOK {
					return fmt.Errorf("%w: %d segments in a row, last: %v", ErrDeepSeekFailing, failures, lastErr)
				}
			}
		}
		if audioDone && running == 0 && len(queue) == 0 && emitSeq == nextSeq {
			return nil
		}
		// Hand queued segments to free workers.
		var jobsCh chan dsJob
		var head dsJob
		if len(queue) > 0 && running < inflight {
			jobsCh, head = jobs, queue[0]
		}
		var chunksCh <-chan chunk
		if !audioDone {
			chunksCh = chunks
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case jobsCh <- head:
			queue = queue[1:]
			running++
		case r := <-done:
			running--
			if r.err != nil && ctx.Err() != nil {
				return ctx.Err()
			}
			finished[r.seq] = r
		case c := <-chunksCh:
			if len(c.b) > 0 {
				for _, s := range seg.Push(c.b) {
					enqueue(s)
				}
				if !idleTimer.Stop() {
					select {
					case <-idleTimer.C:
					default:
					}
				}
				idleTimer.Reset(idle)
			}
			if c.err != nil {
				audioDone = true
				// Any read error is the end of the audio, as for Google and
				// Apple: Stream returns nil and the pipeline restarts. (When
				// ffmpeg exits its pipe can report "file already closed"
				// instead of io.EOF; returning that as an error would count
				// as a recognizer failure and retry forever on dead audio.)
				if c.err != io.EOF {
					slog.Error("audio read error", "err", c.err)
				}
				if s, ok := seg.Flush(); ok {
					enqueue(s)
				}
			}
		case <-idleTimer.C:
			// No audio (all outputs paused, or a stalled feed): don't hold the
			// last sentence back until audio resumes.
			if s, ok := seg.Flush(); ok {
				enqueue(s)
			}
			idleTimer.Reset(idle)
		}
	}
}

var errDropped = errors.New("dropped: recognizer behind real time")

// ProbeDeepSeek checks that the ASR API accepts the key and answers, with one
// second of silence (billed as 1 s of audio).
func ProbeDeepSeek(ctx context.Context, d *DeepSeekSTT) error {
	_, err := d.recognize(ctx, make([]byte, bytesPerSec))
	return err
}

// IsNoBalance reports whether err is DeepSeek's "Insufficient Balance" (HTTP
// 402), from a stream (ErrDeepSeekNoBalance) or a single request (a probe).
func IsNoBalance(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrDeepSeekNoBalance) {
		return true
	}
	var de *deepSeekError
	return errors.As(err, &de) && de.Status == http.StatusPaymentRequired
}

// IsAuthRefused reports whether err is DeepSeek refusing the key (HTTP 401/403).
func IsAuthRefused(err error) bool {
	var de *deepSeekError
	return errors.As(err, &de) && (de.Status == http.StatusUnauthorized || de.Status == http.StatusForbidden)
}

// DeepSeekBalanceURL is the official balance endpoint (free, not billed).
const DeepSeekBalanceURL = "https://api.deepseek.com/user/balance"

// DeepSeekBalance is the account balance as reported by GET /user/balance.
type DeepSeekBalance struct {
	Available bool               // is_available: the account can make API calls
	Total     map[string]float64 // total_balance per currency ("CNY", "USD")
}

// GetDeepSeekBalance queries the account balance (free). balanceURL "" = official.
func GetDeepSeekBalance(ctx context.Context, client *http.Client, balanceURL, key string) (DeepSeekBalance, error) {
	if balanceURL == "" {
		balanceURL = DeepSeekBalanceURL
	}
	if client == nil {
		client = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, balanceURL, nil)
	if err != nil {
		return DeepSeekBalance{}, &deepSeekError{Msg: "bad balance URL"}
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return DeepSeekBalance{}, ctx.Err()
		}
		msg := "balance request failed"
		if ue := (*url.Error)(nil); errors.As(err, &ue) {
			msg += ": " + ue.Err.Error()
		}
		return DeepSeekBalance{}, &deepSeekError{Msg: msg}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return DeepSeekBalance{}, &deepSeekError{Status: resp.StatusCode, Msg: errorMessage(raw)}
	}
	var out struct {
		IsAvailable  bool `json:"is_available"`
		BalanceInfos []struct {
			Currency     string `json:"currency"`
			TotalBalance string `json:"total_balance"`
		} `json:"balance_infos"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return DeepSeekBalance{}, &deepSeekError{Status: resp.StatusCode, Msg: "unexpected balance body"}
	}
	b := DeepSeekBalance{Available: out.IsAvailable, Total: map[string]float64{}}
	for _, bi := range out.BalanceInfos {
		var v float64
		if _, err := fmt.Sscan(bi.TotalBalance, &v); err == nil {
			b.Total[strings.ToUpper(bi.Currency)] = v
		}
	}
	return b, nil
}
