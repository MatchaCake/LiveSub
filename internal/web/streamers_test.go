package web

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/christian-lee/livesub/internal/bot"
	"github.com/christian-lee/livesub/internal/config"
	"github.com/gorilla/websocket"
)

// The panel's streamer form does not know stt_provider / translation_provider
// (config.yaml-only settings): saving the form must not wipe it. Sending it explicitly still works.
func TestEditStreamerKeepsConfigOnlyFields(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	cfg := &config.Config{Streamers: []config.StreamerConfig{{Name: "sing", RoomID: 1, SourceLang: "ja-JP", AltLangs: []string{"zh"}, STTProvider: "google", TranslationProvider: "gemini"}}}
	s := &Server{pool: bot.NewPool(), cfg: cfg, cfgPath: cfgPath, streamers: map[string]*streamerRuntime{},
		wsConns: map[*websocket.Conn]map[int64]bool{}, wsBroadch: make(chan struct{}, 1)}
	post := func(body string) {
		t.Helper()
		w := httptest.NewRecorder()
		s.handleAdminStreamers(w, httptest.NewRequest(http.MethodPost, "/api/admin/streamers", strings.NewReader(body)))
		if w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}
	}
	// What the panel sends.
	post(`{"name":"sing","room_id":1,"source_lang":"ja-JP","outputs":[],"command_uids":[]}`)
	if got := s.cfg.Streamers[0].STTProvider; got != "google" {
		t.Fatalf("after a panel edit stt_provider = %q", got)
	}
	if got := s.cfg.Streamers[0].TranslationProvider; got != "gemini" {
		t.Fatalf("after a panel edit translation_provider = %q", got)
	}
	if got := s.cfg.Streamers[0].AltLangs; len(got) != 1 || got[0] != "zh" {
		t.Fatalf("after a panel edit alt_langs = %v", got)
	}
	saved, err := config.Load(cfgPath)
	if err != nil || saved.Streamers[0].STTProvider != "google" || saved.Streamers[0].TranslationProvider != "gemini" {
		t.Fatalf("saved config lost it: %v", err)
	}
	post(`{"name":"sing","room_id":1,"source_lang":"ja-JP","stt_provider":"","translation_provider":""}`)
	if got := s.cfg.Streamers[0].STTProvider; got != "" {
		t.Fatalf("explicit clear ignored: %q", got)
	}
	if got := s.cfg.Streamers[0].TranslationProvider; got != "" {
		t.Fatalf("explicit clear of translation_provider ignored: %q", got)
	}
}
