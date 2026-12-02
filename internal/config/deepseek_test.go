package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeepSeekProviderConfig(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(filepath.Join(dir, "deepseek-api-key"), []byte(" sk-abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	yaml := "streamers:\n  - name: a\n    room_id: 1\nstt:\n  provider: DeepSeek\n  credentials: google-credentials.json\n  deepseek:\n    api_key_file: deepseek-api-key\n    max_segment_sec: 12\n"
	if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.STT.PrimaryProvider() != "deepseek" || c.STT.DeepSeek.MaxSegmentSec != 12 ||
		c.STT.DeepSeek.APIKeyFile != filepath.Join(dir, "deepseek-api-key") {
		t.Fatalf("not loaded: %+v", c.STT)
	}
	if k, err := c.STT.DeepSeek.ResolveKey(); err != nil || k != "sk-abc" {
		t.Fatalf("key %q %v", k, err)
	}
	// Google settings are kept: switching back is `provider: google`.
	if !strings.HasSuffix(c.STT.Credentials, "google-credentials.json") {
		t.Fatalf("google credentials lost: %q", c.STT.Credentials)
	}
	// The panel saves the whole config: the block survives, the key is not in it.
	if err := Save(p, c); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if strings.Contains(string(b), "sk-abc") || !strings.Contains(string(b), "api_key_file") {
		t.Fatalf("saved config:\n%s", b)
	}
	if c2, _ := Load(p); c2.STT.DeepSeek != c.STT.DeepSeek {
		t.Fatalf("deepseek block changed by Save")
	}

	// Env fallback, and errors that never echo a key.
	t.Setenv("DEEPSEEK_API_KEY", "sk-env")
	if k, err := (STTDeepSeekConfig{}).ResolveKey(); err != nil || k != "sk-env" {
		t.Fatalf("env key %q %v", k, err)
	}
	t.Setenv("DEEPSEEK_API_KEY", "")
	if _, err := (STTDeepSeekConfig{}).ResolveKey(); err == nil {
		t.Fatal("no key: want error")
	}
	if _, err := (STTDeepSeekConfig{APIKeyFile: filepath.Join(dir, "missing")}).ResolveKey(); err == nil {
		t.Fatal("missing file: want error")
	}
	if (STTConfig{}).PrimaryProvider() != "google" {
		t.Fatal("default provider must be google")
	}
}
