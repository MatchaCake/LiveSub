package stt

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testKey = "sk-test-0123456789"

// fakeASR is a stand-in for POST /v1/tools/asr. It validates the request like
// the real API (Bearer key, multipart "file", 16-bit PCM WAV) and answers
// "<n>ms" with the audio length, unless behave overrides the response.
type fakeASR struct {
	t        *testing.T
	requests atomic.Int32
	// behave may write a response itself and return true. n is the 1-based request number.
	behave func(w http.ResponseWriter, n int, ms int) bool
}

func (f *fakeASR) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := int(f.requests.Add(1))
	if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+testKey {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"Authentication Fails","type":"authentication_error"}}`)
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	wav, _ := io.ReadAll(file)
	if len(wav) < 44 || string(wav[:4]) != "RIFF" || string(wav[8:12]) != "WAVE" ||
		binary.LittleEndian.Uint16(wav[20:]) != 1 || binary.LittleEndian.Uint16(wav[22:]) != 1 ||
		binary.LittleEndian.Uint32(wav[24:]) != 16000 || binary.LittleEndian.Uint16(wav[34:]) != 16 ||
		int(binary.LittleEndian.Uint32(wav[40:])) != len(wav)-44 {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"bad wav"}}`)
		return
	}
	ms := (len(wav) - 44) * 1000 / bytesPerSec
	if f.behave != nil && f.behave(w, n, ms) {
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"request_id": fmt.Sprint(n), "text": fmt.Sprintf("%dms", ms/100*100), "duration_ms": ms})
}

func newFake(t *testing.T, behave func(w http.ResponseWriter, n int, ms int) bool) (*fakeASR, *DeepSeekSTT, func()) {
	f := &fakeASR{t: t, behave: behave}
	srv := httptest.NewServer(f)
	d := &DeepSeekSTT{URL: srv.URL + "/v1/tools/asr", APIKey: testKey, Language: "ja-JP", Timeout: 2 * time.Second}
	return f, d, srv.Close
}

// bursts: n bursts of speech of the given lengths, each followed by 1 s of silence.
func bursts(lengths ...time.Duration) []byte {
	var parts [][]byte
	for _, l := range lengths {
		parts = append(parts, pcmTone(l, 0.3), pcmTone(sec, 0))
	}
	return mix(parts...)
}

func dsCollect(t *testing.T, d *DeepSeekSTT, audio io.Reader, limit time.Duration) ([]StreamResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	ch := make(chan StreamResult, 100)
	errc := make(chan error, 1)
	go func() { errc <- d.Stream(ctx, audio, ch); close(ch) }()
	var out []StreamResult
	for r := range ch {
		out = append(out, r)
	}
	err := <-errc
	if ctx.Err() != nil {
		t.Fatalf("Stream did not return within %s (err %v)", limit, err)
	}
	return out, err
}

func texts(rs []StreamResult) string {
	var s []string
	for _, r := range rs {
		s = append(s, r.Text)
	}
	return strings.Join(s, " ")
}

func TestDeepSeekNormalInOrder(t *testing.T) {
	// The first request is the slowest: results must still come out in audio order.
	f, d, stop := newFake(t, func(w http.ResponseWriter, n, ms int) bool {
		time.Sleep(time.Duration(300/n) * time.Millisecond)
		return false
	})
	defer stop()
	d.MaxInflight = 3
	rs, err := dsCollect(t, d, bytes.NewReader(bursts(sec, 2*sec, 3*sec)), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// Each segment = burst + 500 ms pause, plus 300 ms pre-roll after the first.
	if got := texts(rs); got != "1500ms 2800ms 3800ms" {
		t.Fatalf("results %q", got)
	}
	for _, r := range rs {
		if !r.IsFinal || r.Language != "ja-jp" || r.End == 0 || r.Provider != "deepseek" {
			t.Fatalf("bad result %+v", r)
		}
	}
	if f.requests.Load() != 3 {
		t.Fatalf("%d requests", f.requests.Load())
	}
}

func TestDeepSeekRateLimitedThenOK(t *testing.T) {
	f, d, stop := newFake(t, func(w http.ResponseWriter, n, ms int) bool {
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"too many requests in progress"}}`)
			return true
		}
		return false
	})
	defer stop()
	rs, err := dsCollect(t, d, bytes.NewReader(bursts(sec)), 10*time.Second)
	if err != nil || texts(rs) != "1500ms" || f.requests.Load() != 2 {
		t.Fatalf("results %q err %v requests %d", texts(rs), err, f.requests.Load())
	}
}

// 402 (no balance) / 401: no retries, the stream ends at once with ErrDeepSeekAuth,
// and the key never appears in the error.
func TestDeepSeekNoBalanceEndsStream(t *testing.T) {
	f, d, stop := newFake(t, func(w http.ResponseWriter, n, ms int) bool {
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = io.WriteString(w, `{"error":{"message":"Insufficient Balance","type":"insufficient_balance_error"}}`)
		return true
	})
	defer stop()
	_, err := dsCollect(t, d, bytes.NewReader(bursts(sec, sec, sec, sec)), 10*time.Second)
	if !errors.Is(err, ErrDeepSeekAuth) || !errors.Is(err, ErrDeepSeekNoBalance) || !IsNoBalance(err) || !strings.Contains(err.Error(), "Insufficient Balance") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), testKey) {
		t.Fatal("key leaked into the error")
	}
	if n := f.requests.Load(); n > 2 { // ≤ MaxInflight already in flight, no retries
		t.Fatalf("%d requests after a 402", n)
	}
	d.APIKey = "wrong"
	if _, err := dsCollect(t, d, bytes.NewReader(bursts(sec)), 10*time.Second); !errors.Is(err, ErrDeepSeekAuth) || IsNoBalance(err) || strings.Contains(err.Error(), "wrong") {
		t.Fatalf("401: %v", err)
	}
}

// API too slow: requests time out (no retry for timeouts), the stream ends with
// ErrDeepSeekFailing quickly instead of hanging — the agent then counts a failure.
func TestDeepSeekSlowAPIEndsStreamBounded(t *testing.T) {
	block := make(chan struct{})
	f, d, stop := newFake(t, func(w http.ResponseWriter, n, ms int) bool {
		<-block
		return false
	})
	defer stop()
	defer close(block)
	d.Timeout = 300 * time.Millisecond
	t0 := time.Now()
	_, err := dsCollect(t, d, bytes.NewReader(bursts(sec, sec, sec)), 10*time.Second)
	if !errors.Is(err, ErrDeepSeekFailing) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v", err)
	}
	if el := time.Since(t0); el > 3*time.Second {
		t.Fatalf("took %s", el)
	}
	if n := f.requests.Load(); n > 3 {
		t.Fatalf("%d requests: timeouts must not be retried", n)
	}
}

// After working, the API breaks (500): retried once each, FailAfter failed
// segments in a row end the stream; what was recognized before is kept.
func TestDeepSeekBreaksAfterWorking(t *testing.T) {
	f, d, stop := newFake(t, func(w http.ResponseWriter, n, ms int) bool {
		if n == 1 {
			return false
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	})
	defer stop()
	d.MaxInflight = 1
	rs, err := dsCollect(t, d, bytes.NewReader(bursts(sec, sec, sec, sec, sec)), 20*time.Second)
	if !errors.Is(err, ErrDeepSeekFailing) || texts(rs) != "1500ms" {
		t.Fatalf("results %q err %v", texts(rs), err)
	}
	if n := f.requests.Load(); n != 1+3*2 {
		t.Fatalf("%d requests, want 7 (1 ok + 3 segments × 2 attempts)", n)
	}
}

// The connection is cut in the middle of the response: retried, then fine.
func TestDeepSeekConnectionCutRetried(t *testing.T) {
	f, d, stop := newFake(t, func(w http.ResponseWriter, n, ms int) bool {
		if n == 1 {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"text":"`)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
			return true
		}
		return false
	})
	defer stop()
	rs, err := dsCollect(t, d, bytes.NewReader(bursts(sec)), 10*time.Second)
	if err != nil || texts(rs) != "1500ms" || f.requests.Load() != 2 {
		t.Fatalf("results %q err %v requests %d", texts(rs), err, f.requests.Load())
	}
}

// API slower than real time (here: audio arrives at once): the queue is bounded,
// the oldest waiting segments are dropped, the newest still come out, in order.
func TestDeepSeekBacklogDropsOldest(t *testing.T) {
	var mu sync.Mutex
	f, d, stop := newFake(t, func(w http.ResponseWriter, n, ms int) bool {
		mu.Lock() // one at a time, 150 ms each
		defer mu.Unlock()
		time.Sleep(150 * time.Millisecond)
		return false
	})
	defer stop()
	d.MaxInflight, d.MaxQueue = 1, 1
	var lens []time.Duration
	for i := 1; i <= 8; i++ {
		lens = append(lens, time.Duration(i)*sec)
	}
	rs, err := dsCollect(t, d, bytes.NewReader(bursts(lens...)), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) >= 8 || len(rs) < 2 || int(f.requests.Load()) != len(rs) {
		t.Fatalf("got %d results from %d requests: %q", len(rs), f.requests.Load(), texts(rs))
	}
	if !strings.HasSuffix(texts(rs), "8800ms") {
		t.Fatalf("newest segment missing: %q", texts(rs))
	}
	for i := 1; i < len(rs); i++ {
		if rs[i].End <= rs[i-1].End {
			t.Fatalf("out of order: %q", texts(rs))
		}
	}
}

// Audio stops without EOF (all outputs paused): the buffered sentence is sent
// after IdleFlush instead of waiting for audio to resume.
func TestDeepSeekIdleFlush(t *testing.T) {
	_, d, stop := newFake(t, nil)
	defer stop()
	d.IdleFlush = 200 * time.Millisecond
	pr, pw := io.Pipe()
	defer pw.Close()
	go func() { _, _ = pw.Write(pcmTone(2*sec, 0.3)) }() // speech, then nothing
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan StreamResult, 10)
	errc := make(chan error, 1)
	go func() { errc <- d.Stream(ctx, pr, ch) }()
	select {
	case r := <-ch:
		if r.Text != "2000ms" {
			t.Fatalf("got %q", r.Text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no result while audio is stalled")
	}
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Stream ignored cancellation")
	}
}

func TestProbeDeepSeek(t *testing.T) {
	f, d, stop := newFake(t, nil)
	defer stop()
	if err := ProbeDeepSeek(context.Background(), d); err != nil || f.requests.Load() != 1 {
		t.Fatalf("probe: %v (%d requests)", err, f.requests.Load())
	}
	d.APIKey = "bad"
	if err := ProbeDeepSeek(context.Background(), d); err == nil {
		t.Fatal("probe with a bad key succeeded")
	}
	d.URL = "http://127.0.0.1:1/v1/tools/asr"
	if err := ProbeDeepSeek(context.Background(), d); err == nil || strings.Contains(err.Error(), "bad") {
		t.Fatalf("unreachable: %v", err)
	}
}

// ffmpeg's pipe can end with "file already closed" instead of io.EOF: that is the
// end of the audio (nil, pipeline restarts), not a recognizer failure.
func TestDeepSeekAudioReadErrorIsEndOfAudio(t *testing.T) {
	_, d, stop := newFake(t, nil)
	defer stop()
	r := io.MultiReader(bytes.NewReader(bursts(sec)), errReader{errors.New("read |0: file already closed")})
	rs, err := dsCollect(t, d, r, 10*time.Second)
	if err != nil || texts(rs) != "1500ms" {
		t.Fatalf("results %q err %v", texts(rs), err)
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }
