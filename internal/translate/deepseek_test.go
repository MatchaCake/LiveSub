package translate

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testKey = "sk-test-SECRET-0123456789"

// fakeDS is a fake DeepSeek chat-completions server. handle decides the reply
// per request; every request body is recorded.
type fakeDS struct {
	srv    *httptest.Server
	calls  atomic.Int32
	mu     sync.Mutex
	bodies []map[string]any
	handle func(w http.ResponseWriter, body map[string]any)
}

func newFakeDS(t *testing.T) *fakeDS {
	t.Helper()
	f := &fakeDS{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+testKey {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":{"message":"Authentication Fails"}}`)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.bodies = append(f.bodies, body)
		h := f.handle
		f.mu.Unlock()
		if h == nil {
			reply(w, "差一点。", "stop")
			return
		}
		h(w, body)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeDS) set(h func(w http.ResponseWriter, body map[string]any)) {
	f.mu.Lock()
	f.handle = h
	f.mu.Unlock()
}

func (f *fakeDS) translator() *DeepSeekTranslator {
	d := NewDeepSeekTranslator(testKey)
	d.URL = f.srv.URL
	d.Timeout = 300 * time.Millisecond
	return d
}

func reply(w http.ResponseWriter, content, finish string) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": content}, "finish_reason": finish}},
	})
}

func status(code int, msg string) func(http.ResponseWriter, map[string]any) {
	return func(w http.ResponseWriter, _ map[string]any) {
		w.WriteHeader(code)
		io.WriteString(w, `{"error":{"message":"`+msg+`"}}`)
	}
}

func TestDeepSeekRequestShape(t *testing.T) {
	f := newFakeDS(t)
	got, err := f.translator().Translate(context.Background(), "少し。", "ja-JP", "zh-CN")
	if err != nil || got != "差一点。" {
		t.Fatalf("got %q, %v", got, err)
	}
	b := f.bodies[0]
	if b["model"] != "deepseek-flash" || b["stream"] != false {
		t.Fatalf("model/stream: %v", b)
	}
	if th, _ := b["thinking"].(map[string]any); th["type"] != "disabled" {
		t.Fatalf("thinking must be disabled (DeepSeek's default is on): %v", b["thinking"])
	}
	if mt, _ := b["max_tokens"].(float64); mt <= 0 || mt > 1024 {
		t.Fatalf("max_tokens = %v", b["max_tokens"])
	}
	msgs, _ := b["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("want system + user, got %v", msgs)
	}
	sys := msgs[0].(map[string]any)
	usr := msgs[1].(map[string]any)
	if sys["role"] != "system" || !strings.Contains(sys["content"].(string), "NEVER romanize") ||
		!strings.Contains(sys["content"].(string), "ja-JP text to zh-CN") {
		t.Fatalf("system message = %v", sys)
	}
	if usr["role"] != "user" || usr["content"] != "少し。" {
		t.Fatalf("user message must be the line alone: %v", usr)
	}
}

func TestDeepSeekErrors(t *testing.T) {
	cases := []struct {
		name      string
		h         func(http.ResponseWriter, map[string]any)
		status    int
		timeout   bool
		fatal     bool
		noBalance bool
		empty     bool
	}{
		{name: "server error", h: status(500, "Internal error"), status: 500},
		{name: "rate limited", h: status(429, "Rate Limit Reached"), status: 429},
		{name: "no balance", h: status(402, "Insufficient Balance"), status: 402, fatal: true, noBalance: true},
		{name: "key refused", h: status(401, "Authentication Fails"), status: 401, fatal: true},
		{name: "slow", h: func(w http.ResponseWriter, _ map[string]any) { time.Sleep(time.Second); reply(w, "迟了", "stop") }, timeout: true},
		{name: "empty output", h: func(w http.ResponseWriter, _ map[string]any) { reply(w, "  \n", "stop") }, empty: true},
		{name: "only thinking", h: func(w http.ResponseWriter, _ map[string]any) {
			reply(w, "<think>The user wants a translation of", "stop")
		}, empty: true},
		{name: "cut off", h: func(w http.ResponseWriter, _ map[string]any) { reply(w, "Depending on context…", "length") }},
		{name: "garbage body", h: func(w http.ResponseWriter, _ map[string]any) { io.WriteString(w, "<html>") }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeDS(t)
			f.set(c.h)
			_, err := f.translator().Translate(context.Background(), "少し。", "ja-JP", "zh-CN")
			if err == nil {
				t.Fatal("want an error")
			}
			if strings.Contains(err.Error(), testKey) || strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("error leaks the key: %v", err)
			}
			if c.empty {
				if !errors.Is(err, ErrDeepSeekEmpty) {
					t.Fatalf("want ErrDeepSeekEmpty, got %v", err)
				}
				return
			}
			var de *DeepSeekError
			if !errors.As(err, &de) {
				t.Fatalf("want *DeepSeekError, got %T %v", err, err)
			}
			if de.Status != c.status || de.Timeout != c.timeout || de.Fatal() != c.fatal || de.NoBalance() != c.noBalance {
				t.Fatalf("got %+v fatal=%v", de, de.Fatal())
			}
		})
	}
}

func TestDeepSeekStripsThinking(t *testing.T) {
	f := newFakeDS(t)
	f.set(func(w http.ResponseWriter, _ map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		// reasoning_content (real thinking) is never read; a <think> block in the
		// content is removed.
		io.WriteString(w, `{"choices":[{"message":{"content":"<think>少し = a little\n</think>\n差一点。","reasoning_content":"lots of reasoning"},"finish_reason":"stop"}]}`)
	})
	got, err := f.translator().Translate(context.Background(), "少し。", "ja-JP", "zh-CN")
	if err != nil || got != "差一点。" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestDeepSeekCallerCancelIsNotAnAPIError(t *testing.T) {
	f := newFakeDS(t)
	f.set(func(w http.ResponseWriter, _ map[string]any) { time.Sleep(200 * time.Millisecond); reply(w, "x", "stop") })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := f.translator().Translate(ctx, "少し。", "ja-JP", "zh-CN")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want the caller's ctx error, got %v", err)
	}
}

func TestStripThinking(t *testing.T) {
	for in, want := range map[string]string{
		"差一点。":                           "差一点。",
		"<think>x</think>差一点。":            "差一点。",
		"<think>a</think><think>b</think>好": "好",
		"<think>unfinished":               "",
		"好</think>":                       "好",
	} {
		if got := stripThinking(in); got != want {
			t.Errorf("stripThinking(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDeepSeekPartialOutputIsAFailure(t *testing.T) {
	for _, fr := range []string{"content_filter", "insufficient_system_resource", "aborted"} {
		f := newFakeDS(t)
		f.set(func(w http.ResponseWriter, _ map[string]any) { reply(w, "半句", fr) })
		if _, err := f.translator().Translate(context.Background(), "少し。", "ja-JP", "zh-CN"); err == nil {
			t.Errorf("finish_reason %s: half a subtitle accepted", fr)
		}
	}
}
