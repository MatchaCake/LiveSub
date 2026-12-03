package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/christian-lee/livesub/internal/config"
)

type fakeGemini struct{ calls atomic.Int32 }

func (g *fakeGemini) Translate(_ context.Context, text, _, _ string) (string, error) {
	g.calls.Add(1)
	return "G:" + text, nil
}
func (g *fakeGemini) Models() []string { return []string{"gemini-test"} }

// fakeDeepSeek accepts only the key in *want.
func fakeDeepSeek(t *testing.T, want *atomic.Value, calls *atomic.Int32) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+want.Load().(string) {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":{"message":"Authentication Fails, Your api key: ****abcd is invalid"}}`)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{
			{"message": map[string]any{"content": "D:译文"}, "finish_reason": "stop"}}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func setup(t *testing.T, provider, roomProvider string) (*translators, *fakeGemini, *atomic.Pointer[config.Config], string, *atomic.Int32, *atomic.Value) {
	t.Helper()
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "deepseek-api-key")
	os.WriteFile(keyFile, []byte("sk-one\n"), 0o600)
	var want atomic.Value
	want.Store("sk-one")
	var calls atomic.Int32
	srv := fakeDeepSeek(t, &want, &calls)
	c := &config.Config{
		STT:         config.STTConfig{DeepSeek: config.STTDeepSeekConfig{APIKeyFile: keyFile}},
		Translation: config.TranslationConfig{Provider: provider, DeepSeek: config.TranslationDeepSeekConfig{URL: srv.URL}},
		Streamers:   []config.StreamerConfig{{Name: "团长", TranslationProvider: roomProvider}},
	}
	var cur atomic.Pointer[config.Config]
	cur.Store(c)
	g := &fakeGemini{}
	trs := newTranslators(g, cur.Load)
	return trs, g, &cur, keyFile, &calls, &want
}

func line(t *testing.T, tr interface {
	Translate(context.Context, string, string, string) (string, error)
}) string {
	t.Helper()
	out, err := tr.Translate(context.Background(), "少し。", "ja-JP", "zh-CN")
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRoomProviderSelection(t *testing.T) {
	for _, c := range []struct{ global, room, want string }{
		{"", "", "G:少し。"},                 // old configs: Gemini, exactly as before
		{"gemini", "", "G:少し。"},
		{"deepseek", "", "D:译文"},
		{"deepseek", "gemini", "G:少し。"}, // room pinned
		{"gemini", "DeepSeek", "D:译文"},
		{"bogus", "", "G:少し。"},
	} {
		trs, _, _, _, _, _ := setup(t, c.global, c.room)
		sc := trs.cfg().Streamers[0]
		if got := line(t, trs.forRoom(sc)); got != c.want {
			t.Errorf("global=%q room=%q: got %q want %q", c.global, c.room, got, c.want)
		}
	}
}

// Switching back in config.yaml reaches a room that is already live.
func TestProviderChangeReachesRunningRoom(t *testing.T) {
	trs, g, cur, _, calls, _ := setup(t, "deepseek", "")
	tr := trs.forRoom(trs.cfg().Streamers[0])
	if line(t, tr) != "D:译文" {
		t.Fatal("should start on deepseek")
	}
	next := *cur.Load()
	next.Translation.Provider = "gemini"
	cur.Store(&next) // what a hot reload does
	n := calls.Load()
	if got := line(t, tr); got != "G:少し。" || calls.Load() != n || g.calls.Load() != 1 {
		t.Fatalf("after switching back: %q (deepseek calls +%d)", got, calls.Load()-n)
	}
}

func TestMissingKeyUsesGemini(t *testing.T) {
	trs, _, _, keyFile, calls, _ := setup(t, "deepseek", "")
	os.Remove(keyFile)
	if got := line(t, trs.forRoom(trs.cfg().Streamers[0])); got != "G:少し。" || calls.Load() != 0 {
		t.Fatalf("got %q, deepseek calls %d", got, calls.Load())
	}
}

// Key refused → Gemini at once; a new key in the file is picked up and probed
// without waiting the 10-minute no-balance/refused interval.
func TestKeyReplacedIsProbedAtOnce(t *testing.T) {
	trs, _, _, keyFile, _, want := setup(t, "deepseek", "")
	tr := trs.forRoom(trs.cfg().Streamers[0])
	want.Store("sk-two") // the account now only accepts a new key
	if got := line(t, tr); got != "G:少し。" || !trs.failover.OnBackup() {
		t.Fatalf("401 must switch to gemini: %q", got)
	}
	os.WriteFile(keyFile, []byte("sk-two\n"), 0o600)
	trs.keyMu.Lock()
	trs.keyChecked = time.Time{} // skip the 30 s re-read pause
	trs.keyMu.Unlock()
	if got := line(t, tr); got != "D:译文" || trs.failover.OnBackup() {
		t.Fatalf("new key should be probed at once: %q onBackup %v", got, trs.failover.OnBackup())
	}
}

func TestDeepSeekErrorHidesMaskedKey(t *testing.T) {
	trs, _, _, _, _, want := setup(t, "deepseek", "")
	want.Store("sk-other")
	_, err := trs.deepseek.Translate(context.Background(), "少し。", "ja-JP", "zh-CN")
	if err == nil || strings.Contains(err.Error(), "abcd") || strings.Contains(err.Error(), "sk-one") {
		t.Fatalf("error must not quote the key: %v", err)
	}
}
