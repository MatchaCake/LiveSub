package stt

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// fakeApple is a minimal livesub-apple-stt: it checks the secret, says ready,
// emits one interim + one final per audio chunk, and answers "end" with done.
func fakeApple(t *testing.T, secret string, onAudio func(c *websocket.Conn, n int)) *httptest.Server {
	t.Helper()
	up := websocket.Upgrader{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+secret {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("lang") == "" {
			http.Error(w, "no lang", http.StatusBadRequest)
			return
		}
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.WriteJSON(map[string]any{"type": "ready", "engine": "dictation/ja-JP+fast"})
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
			if mt == websocket.BinaryMessage {
				n++
				onAudio(c, n)
			}
		}
	}))
}

func wsURL(s *httptest.Server) string { return "ws" + strings.TrimPrefix(s.URL, "http") + "/v1/stream" }

func collect(ch chan StreamResult) []StreamResult {
	var out []StreamResult
	for {
		select {
		case r := <-ch:
			out = append(out, r)
		default:
			return out
		}
	}
}

func TestAppleStreamAudioEOF(t *testing.T) {
	srv := fakeApple(t, "s3cret", func(c *websocket.Conn, n int) {
		_ = c.WriteJSON(map[string]any{"type": "interim", "text": "こんに", "start": 0.0, "end": 0.5})
		_ = c.WriteJSON(map[string]any{"type": "final", "text": "こんにちは。", "start": 0.0, "end": 1.2})
	})
	defer srv.Close()
	a := &AppleSTT{URL: wsURL(srv), Secret: "s3cret", Language: "ja-JP", Fast: true}
	ch := make(chan StreamResult, 20)
	err := a.Stream(context.Background(), bytes.NewReader(make([]byte, 3200)), ch)
	if err != nil {
		t.Fatalf("audio EOF should return nil, got %v", err)
	}
	got := collect(ch)
	if len(got) != 2 || got[0].IsFinal || !got[1].IsFinal || got[1].Text != "こんにちは。" || got[1].Language != "ja-jp" {
		t.Fatalf("unexpected results: %+v", got)
	}
	if got[1].End != 1200*time.Millisecond {
		t.Fatalf("End = %v, want 1.2s", got[1].End)
	}
}

func TestAppleBadSecret(t *testing.T) {
	srv := fakeApple(t, "right", func(*websocket.Conn, int) {})
	defer srv.Close()
	a := &AppleSTT{URL: wsURL(srv), Secret: "wrong", Language: "ja-JP"}
	err := a.Stream(context.Background(), bytes.NewReader(nil), make(chan StreamResult, 1))
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("want HTTP 401 error, got %v", err)
	}
}

func TestAppleUnreachable(t *testing.T) {
	a := &AppleSTT{URL: "ws://127.0.0.1:1/v1/stream", Secret: "x", Language: "ja-JP", DialTimeout: time.Second}
	start := time.Now()
	err := a.Stream(context.Background(), bytes.NewReader(nil), make(chan StreamResult, 1))
	if err == nil {
		t.Fatal("want dial error")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("dial failure took %v", time.Since(start))
	}
}

// Server dies mid-utterance: the interim hypothesis is kept as a final (same
// rule as Google's stream cut) and a real error is returned.
func TestAppleCutKeepsInterim(t *testing.T) {
	srv := fakeApple(t, "s", func(c *websocket.Conn, n int) {
		if n == 1 {
			_ = c.WriteJSON(map[string]any{"type": "interim", "text": "途中の文"})
			c.Close()
		}
	})
	defer srv.Close()
	a := &AppleSTT{URL: wsURL(srv), Secret: "s", Language: "ja-JP"}
	ch := make(chan StreamResult, 20)
	err := a.Stream(context.Background(), &slowReader{}, ch)
	if err == nil || errors.Is(err, ErrBackupRotation) {
		t.Fatalf("want a failure, got %v", err)
	}
	got := collect(ch)
	if len(got) < 2 || !got[len(got)-1].IsFinal || got[len(got)-1].Text != "途中の文" {
		t.Fatalf("interim not kept: %+v", got)
	}
}

func TestAppleStopAndSegment(t *testing.T) {
	srv := fakeApple(t, "s", func(*websocket.Conn, int) {})
	defer srv.Close()

	stop := make(chan struct{})
	a := &AppleSTT{URL: wsURL(srv), Secret: "s", Language: "ja-JP", Segment: time.Hour}
	a.SetStop(stop)
	time.AfterFunc(200*time.Millisecond, func() { close(stop) })
	if err := a.Stream(context.Background(), &slowReader{}, make(chan StreamResult, 10)); !errors.Is(err, ErrBackupStopped) {
		t.Fatalf("stop: got %v", err)
	}

	b := &AppleSTT{URL: wsURL(srv), Secret: "s", Language: "ja-JP", Segment: 200 * time.Millisecond}
	if err := b.Stream(context.Background(), &slowReader{}, make(chan StreamResult, 10)); !errors.Is(err, ErrBackupRotation) {
		t.Fatalf("segment: got %v", err)
	}
}

func TestAppleServerError(t *testing.T) {
	srv := fakeApple(t, "s", func(c *websocket.Conn, n int) {
		_ = c.WriteJSON(map[string]any{"type": "error", "code": "internal", "message": "boom"})
	})
	defer srv.Close()
	a := &AppleSTT{URL: wsURL(srv), Secret: "s", Language: "ja-JP"}
	err := a.Stream(context.Background(), &slowReader{}, make(chan StreamResult, 10))
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("want server error, got %v", err)
	}
}

// slowReader yields 100 ms of silence every 20 ms, forever.
type slowReader struct{}

func (slowReader) Read(p []byte) (int, error) {
	time.Sleep(20 * time.Millisecond)
	n := min(len(p), 3200)
	clear(p[:n])
	return n, nil
}

var _ io.Reader = slowReader{}
