package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFallbackLoadSaveAndSecret(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(filepath.Join(dir, "apple-stt-secret"), []byte("  s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	yaml := "streamers:\n  - name: a\n    room_id: 1\n    source_lang: ja-JP\nstt:\n  provider: google\n  fallback:\n    enabled: true\n    provider: apple\n    url: ws://192.168.1.211:8790/v1/stream\n    secret_file: apple-stt-secret\n    fail_threshold: 4\n"
	if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	fb := c.STT.Fallback
	if !fb.Active() || fb.FailThreshold != 4 || fb.SecretFile != filepath.Join(dir, "apple-stt-secret") {
		t.Fatalf("fallback not loaded: %+v", fb)
	}
	if s, err := fb.ResolveSecret(); err != nil || s != "s3cret" {
		t.Fatalf("secret = %q, %v", s, err)
	}
	// The web panel saves the whole config: the fallback block must survive.
	if err := Save(p, c); err != nil {
		t.Fatal(err)
	}
	c2, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c2.STT.Fallback != fb {
		t.Fatalf("fallback changed by Save: %+v vs %+v", c2.STT.Fallback, fb)
	}
	// Absent block = off, and nothing is written for it.
	c2.STT.Fallback = STTFallbackConfig{}
	if err := Save(p, c2); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if c3, _ := Load(p); c3.STT.Fallback.Active() || containsStr(string(b), "fallback") {
		t.Fatalf("empty fallback should be omitted:\n%s", b)
	}
	if (STTFallbackConfig{Enabled: true, URL: "ws://x"}).Active() {
		t.Fatal("no secret: not active")
	}
}

func containsStr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
