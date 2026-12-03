package config

import (
	"os"
	"testing"
)

func TestTranslationProviderPerRoomAndSave(t *testing.T) {
	p := t.TempDir() + "/config.yaml"
	if err := os.WriteFile(p, []byte(`
translation:
    provider: DeepSeek
    model: gemini-3.8-flash
    deepseek:
        timeout_sec: 3
        fail_after: 5
streamers:
    - name: sing
      room_id: 1
      translation_provider: Gemini
    - name: talk
      room_id: 2
`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Streamers[0].TranslatorFor(c.Translation); got != "gemini" {
		t.Fatalf("pinned room = %q", got)
	}
	if got := c.Streamers[1].TranslatorFor(c.Translation); got != "deepseek" {
		t.Fatalf("unpinned room = %q", got)
	}
	if c.Translation.DeepSeek.TimeoutSec != 3 || c.Translation.DeepSeek.FailAfter != 5 {
		t.Fatalf("deepseek = %+v", c.Translation.DeepSeek)
	}
	// The panel saves the whole config: nothing may be lost.
	if err := Save(p, c); err != nil {
		t.Fatal(err)
	}
	c2, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c2.Translation.PrimaryProvider() != "deepseek" || c2.Translation.DeepSeek.FailAfter != 5 ||
		c2.Streamers[0].TranslationProvider != "Gemini" {
		t.Fatalf("after save: %+v / %+v", c2.Translation, c2.Streamers[0])
	}
	// Empty provider = gemini (what every config had before 2026-12-03).
	var d TranslationConfig
	if d.PrimaryProvider() != "gemini" {
		t.Fatal("default provider must be gemini")
	}
}
