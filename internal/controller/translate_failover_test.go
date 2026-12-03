package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/christian-lee/livesub/internal/bot"
	"github.com/christian-lee/livesub/internal/config"
	"github.com/christian-lee/livesub/internal/translate"
)

type geminiStub struct{ calls atomic.Int32 }

func (g *geminiStub) Translate(_ context.Context, text, _, _ string) (string, error) {
	g.calls.Add(1)
	return "【G】" + text, nil
}

// End to end through TranslateAndSubmit (what the agent calls per STT line):
// DeepSeek answering, DeepSeek down (each line still reaches the controller,
// via Gemini), DeepSeek slow.
func TestTranslateAndSubmitDeepSeekWithGeminiBehind(t *testing.T) {
	var mode atomic.Int32 // 0 ok, 1 HTTP 503, 2 slow
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		switch mode.Load() {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"error":{"message":"Server overloaded"}}`)
			return
		case 2:
			time.Sleep(500 * time.Millisecond)
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{
			{"message": map[string]any{"content": "差一点。"}, "finish_reason": "stop"}}})
	}))
	defer srv.Close()
	ds := translate.NewDeepSeekTranslator("sk-test")
	ds.URL, ds.Timeout = srv.URL, 100*time.Millisecond
	g := &geminiStub{}
	f := &translate.Failover{Primary: ds, Backup: g}

	outputs := []config.OutputConfig{{Name: "jp", TargetLang: "zh-CN"}}
	c := New(bot.NewPool(), outputs, nil, 1)
	submit := func(seq int, text string) Translation {
		t.Helper()
		TranslateAndSubmit(context.Background(), c, f, seq, text, "ja-jp", outputs)
		select {
		case tr := <-c.ch:
			return tr
		case <-time.After(5 * time.Second):
			t.Fatal("nothing submitted")
		}
		return Translation{}
	}
	if got := submit(0, "少し。").Texts["zh-CN"]; got != "差一点。" {
		t.Fatalf("deepseek line: %q", got)
	}
	mode.Store(1)
	for i := 1; i <= 4; i++ {
		tr := submit(i, "あ、待って。")
		if tr.Seq != i || tr.Texts["zh-CN"] != "【G】あ、待って。" {
			t.Fatalf("line %d while DeepSeek is down: %+v", i, tr)
		}
	}
	if !f.OnBackup() {
		t.Fatal("should have switched to gemini")
	}
	// A fresh (not switched) translator and a DeepSeek that is too slow: the
	// line waits one DeepSeek timeout, then Gemini translates it.
	mode.Store(2)
	f = &translate.Failover{Primary: ds, Backup: g}
	start := time.Now()
	if got := submit(5, "遅い。").Texts["zh-CN"]; got != "【G】遅い。" {
		t.Fatalf("slow deepseek line: %q", got)
	}
	if took := time.Since(start); took < 100*time.Millisecond || took > 2*time.Second {
		t.Fatalf("slow line took %s (want ≈ one 100ms DeepSeek timeout)", took)
	}
}
