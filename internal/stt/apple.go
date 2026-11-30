package stt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// AppleSTT streams audio to the livesub-apple-stt service (tools/apple-stt-server):
// Apple's on-device SpeechAnalyzer on the Mac mini, reached over the LAN by WebSocket.
// It is the backup recognizer; Google stays primary (see Failover).
//
// Differences from Google that callers should know:
//   - one language only (no alternative-language detection), so no language lock;
//   - no confidence (always 0; LiveSub does not use confidence anyway);
//   - a stream is ended by us after Segment (default 5 min) so a stopped Google
//     probe can take over at a clean boundary, and by the server after 60 s with
//     no audio (paused outputs). Both return ErrBackupRotation.
type AppleSTT struct {
	URL      string // ws://192.168.1.211:8790/v1/stream
	Secret   string
	Language string // primary language, e.g. "ja-JP"
	Engine   string // "transcriber" (default) or "dictation"
	Fast     bool   // frequent finalization: short segments (required for live subtitles)
	Segment  time.Duration

	// DialTimeout bounds connect + WebSocket handshake + the server's "ready".
	DialTimeout time.Duration
	// stop, when closed, ends the current stream gracefully (finals flushed).
	stop <-chan struct{}
}

var (
	// ErrBackupRotation: the backup stream ended normally (segment length reached,
	// server idle timeout). Reconnect; not a failure.
	ErrBackupRotation = errors.New("stt: backup stream rotated")
	// ErrBackupStopped: the stream was ended through SetStop (Google recovered).
	ErrBackupStopped = errors.New("stt: backup stream stopped")
)

// doneTimeout bounds the wait for "done" after we sent "end".
var doneTimeout = 15 * time.Second

// SetStop arms a channel that ends the next Stream gracefully when closed.
func (a *AppleSTT) SetStop(ch <-chan struct{}) { a.stop = ch }

// appleMsg is a server → client message.
type appleMsg struct {
	Type    string  `json:"type"`
	Text    string  `json:"text"`
	Start   float64 `json:"start"`
	End     float64 `json:"end"`
	Engine  string  `json:"engine"`
	Code    string  `json:"code"`
	Message string  `json:"message"`
	Reason  string  `json:"reason"`
}

func (a *AppleSTT) streamURL() (string, error) {
	u, err := url.Parse(a.URL)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("lang", a.Language)
	engine := a.Engine
	if engine == "" {
		engine = "transcriber"
	}
	q.Set("engine", engine)
	if a.Fast {
		q.Set("fast", "1")
	} else {
		q.Set("fast", "0")
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// Stream sends PCM s16le 16 kHz mono from audioReader and forwards results.
// Returns nil on audio EOF (same contract as GoogleSTT.Stream), ErrBackupRotation /
// ErrBackupStopped on a normal end, any other error on failure.
func (a *AppleSTT) Stream(ctx context.Context, audioReader io.Reader, results chan<- StreamResult) error {
	dialTimeout := a.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = 5 * time.Second
	}
	segment := a.Segment
	if segment <= 0 {
		segment = 5 * time.Minute
	}
	target, err := a.streamURL()
	if err != nil {
		return fmt.Errorf("apple stt url: %w", err)
	}
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+a.Secret)
	d := websocket.Dialer{HandshakeTimeout: dialTimeout}
	dctx, dcancel := context.WithTimeout(ctx, dialTimeout)
	conn, resp, err := d.DialContext(dctx, target, hdr)
	dcancel()
	if err != nil {
		if resp != nil {
			return fmt.Errorf("apple stt dial: HTTP %d: %w", resp.StatusCode, err)
		}
		return fmt.Errorf("apple stt dial: %w", err)
	}
	defer conn.Close()

	lang := strings.ToLower(a.Language)
	stop := a.stop // the sender goroutine may outlive this call: never read the field from it

	// Wait for "ready" (model loaded) before sending audio.
	_ = conn.SetReadDeadline(time.Now().Add(dialTimeout + 10*time.Second))
	var m appleMsg
	if err := conn.ReadJSON(&m); err != nil {
		return fmt.Errorf("apple stt ready: %w", err)
	}
	if m.Type == "error" {
		return fmt.Errorf("apple stt: %s: %s", m.Code, m.Message)
	}
	if m.Type != "ready" {
		return fmt.Errorf("apple stt: unexpected first message %q", m.Type)
	}
	slog.Info("Apple STT stream ready", "engine", m.Engine)

	// Liveness: the server answers pings; no pong for 20 s = Mac gone.
	const pongWait = 20 * time.Second
	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error { return conn.SetReadDeadline(time.Now().Add(pongWait)) })

	var wmu sync.Mutex
	write := func(mt int, b []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return conn.WriteMessage(mt, b)
	}

	// Sender: audio until EOF / segment end / stop / ctx, then {"type":"end"}.
	type sendEnd struct {
		why error // nil = audio EOF
		err error // write failure
	}
	sendDone := make(chan sendEnd, 1)
	sctx, scancel := context.WithCancel(ctx)
	defer scancel()
	go func() {
		deadline := time.Now().Add(segment)
		buf := make([]byte, 3200)
		finish := func(why error) {
			err := write(websocket.TextMessage, []byte(`{"type":"end"}`))
			// The server answers "end" with its last finals and "done" within a
			// second or two; a server that keeps answering pings but never says
			// done must not hold the pipeline (e.g. keep it off a recovered Google).
			time.AfterFunc(doneTimeout, func() { conn.Close() })
			sendDone <- sendEnd{why: why, err: err}
		}
		for {
			select {
			case <-sctx.Done():
				sendDone <- sendEnd{why: sctx.Err()}
				return
			case <-stop:
				finish(ErrBackupStopped)
				return
			default:
			}
			if time.Now().After(deadline) {
				finish(ErrBackupRotation)
				return
			}
			n, rerr := audioReader.Read(buf)
			if n > 0 {
				if err := write(websocket.BinaryMessage, buf[:n]); err != nil {
					sendDone <- sendEnd{why: sctx.Err(), err: err}
					return
				}
			}
			if rerr != nil {
				if rerr != io.EOF {
					slog.Error("audio read error", "err", rerr)
				}
				finish(nil)
				return
			}
		}
	}()
	// Shutdown: unblock ReadJSON at once instead of waiting for the pong deadline.
	go func() {
		<-sctx.Done()
		if ctx.Err() != nil {
			conn.Close()
		}
	}()
	// Pinger.
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-sctx.Done():
				return
			case <-t.C:
				wmu.Lock()
				_ = conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second))
				wmu.Unlock()
			}
		}
	}()

	var interim StreamResult
	cut := func(err error) error {
		// Same rule as Google: keep the utterance in progress when the stream is cut.
		if ctx.Err() == nil && strings.TrimSpace(interim.Text) != "" {
			interim.IsFinal = true
			slog.Info("Apple STT stream cut mid-utterance, keeping interim text", "text", interim.Text)
			results <- interim
		}
		return err
	}
	var ended *sendEnd
	for {
		var m appleMsg
		if err := conn.ReadJSON(&m); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if ended == nil {
				select {
				case e := <-sendDone:
					ended = &e
				default:
				}
			}
			if ended != nil && ended.err == nil {
				// We had already ended the stream (segment / stop) and the
				// server never said done: still a normal end, not a failure.
				return cut(ended.why)
			}
			return cut(fmt.Errorf("apple stt recv: %w", err))
		}
		switch m.Type {
		case "interim":
			interim = StreamResult{Text: m.Text, Language: lang, End: secs(m.End)}
			results <- interim
		case "final":
			interim = StreamResult{}
			slog.Info("STT final", "provider", "apple", "text", m.Text, "lang", lang)
			results <- StreamResult{Text: m.Text, IsFinal: true, Language: lang, End: secs(m.End)}
		case "error":
			return cut(fmt.Errorf("apple stt: %s: %s", m.Code, m.Message))
		case "done":
			if ended == nil {
				select {
				case e := <-sendDone:
					ended = &e
				case <-time.After(time.Second):
				}
			}
			if ended == nil || m.Reason == "idle" || m.Reason == "max_duration" {
				return ErrBackupRotation
			}
			if ended.err != nil && ended.why == nil {
				return fmt.Errorf("apple stt send: %w", ended.err)
			}
			return ended.why // nil (audio EOF), ErrBackupRotation or ErrBackupStopped
		}
		if ended == nil {
			select {
			case e := <-sendDone:
				ended = &e
				if e.err != nil {
					return cut(fmt.Errorf("apple stt send: %w", e.err))
				}
			default:
			}
		}
	}
}

func secs(f float64) time.Duration {
	if f <= 0 {
		return 0
	}
	return time.Duration(f * float64(time.Second))
}

// Close is a no-op (one connection per Stream); it satisfies Recognizer.
func (a *AppleSTT) Close() error { return nil }
