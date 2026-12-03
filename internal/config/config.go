package config

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Streamers   []StreamerConfig  `yaml:"streamers" json:"streamers"`
	STT         STTConfig         `yaml:"stt" json:"stt"`
	Translation TranslationConfig `yaml:"translation" json:"translation"`
	Bots        []BotConfig       `yaml:"bots" json:"bots"`
	Web         WebConfig         `yaml:"web" json:"web"`
}

type StreamerConfig struct {
	Name        string         `yaml:"name" json:"name"`
	RoomID      int64          `yaml:"room_id" json:"room_id"`
	SourceLang  string         `yaml:"source_lang" json:"source_lang"`
	AltLangs    []string       `yaml:"alt_langs" json:"alt_langs"`
	Outputs     []OutputConfig `yaml:"outputs" json:"outputs"`
	CommandUIDs []int64        `yaml:"command_uids" json:"command_uids"` // UIDs allowed to send commands via danmaku
	// STTProvider pins this room's primary recognizer ("google" | "deepseek");
	// empty = the global stt.provider. E.g. a room that sings a lot: google.
	// Read when the room goes live.
	STTProvider string `yaml:"stt_provider,omitempty" json:"stt_provider,omitempty"`
	// TranslationProvider pins this room's translator ("gemini" | "deepseek");
	// empty = the global translation.provider. Read for every line.
	TranslationProvider string `yaml:"translation_provider,omitempty" json:"translation_provider,omitempty"`
}

// TranslatorFor is the room's translator: its translation_provider, else the
// global one.
func (s StreamerConfig) TranslatorFor(global TranslationConfig) string {
	if p := strings.ToLower(strings.TrimSpace(s.TranslationProvider)); p != "" {
		return p
	}
	return global.PrimaryProvider()
}

// PrimaryProvider is the room's primary recognizer: its stt_provider, else the
// global one.
func (s StreamerConfig) PrimaryProvider(global STTConfig) string {
	if p := strings.ToLower(strings.TrimSpace(s.STTProvider)); p != "" {
		return p
	}
	return global.PrimaryProvider()
}

type STTConfig struct {
	// Provider is the primary recognizer: "google" (default) or "deepseek".
	// Read when a pipeline starts. Google's credentials stay configured either
	// way, so switching back is a one-line change.
	Provider    string `yaml:"provider" json:"provider"`
	Credentials string `yaml:"credentials" json:"credentials"`
	// DeepSeek configures provider "deepseek" (DeepSeek ASR, not streaming;
	// see internal/stt/deepseek.go).
	DeepSeek STTDeepSeekConfig `yaml:"deepseek,omitempty" json:"-"`
	// FillerFilter drops DeepSeek lines that are only fillers / laughter
	// (「哈哈」「啊」「えー」「うん」…) before translation. On unless enabled: false.
	FillerFilter FillerFilterConfig `yaml:"filler_filter,omitempty" json:"-"`
	// Fallback is the backup recognizer used while Google is unavailable
	// (internal/stt Failover). Off unless fallback.enabled is true. Read when a
	// pipeline starts, like alt_langs: hot reload does not reach a running stream.
	Fallback STTFallbackConfig `yaml:"fallback,omitempty" json:"-"`
}

// STTFallbackConfig configures the backup speech recognizer. Only provider
// "apple" exists: the livesub-apple-stt service on the Mac mini
// (tools/apple-stt-server).
type STTFallbackConfig struct {
	Enabled    bool   `yaml:"enabled,omitempty"`
	Provider   string `yaml:"provider,omitempty"`    // "apple"
	URL        string `yaml:"url,omitempty"`         // ws://192.168.1.211:8790/v1/stream
	Secret     string `yaml:"secret,omitempty"`      // shared secret (or secret_file)
	SecretFile string `yaml:"secret_file,omitempty"` // relative to the config file
	Engine     string `yaml:"engine,omitempty"`      // "transcriber" (default) | "dictation"
	// SlowFinals turns off fast/frequent finalization (only for testing: the
	// dictation engine then holds a final for a minute or more).
	SlowFinals bool `yaml:"slow_finals,omitempty"`

	FailThreshold     int `yaml:"fail_threshold,omitempty"`      // consecutive Google failures (default 3) ...
	FailMinSec        int `yaml:"fail_min_sec,omitempty"`        // ... lasting at least this long (default 20)
	FailWindowSec     int `yaml:"fail_window_sec,omitempty"`     // or failing this long (default 60)
	ProbeIntervalSec  int `yaml:"probe_interval_sec,omitempty"`  // probe Google while on backup (default 60)
	RecoverAfter      int `yaml:"recover_after,omitempty"`       // good probes to switch back (default 2)
	BackupCooldownSec int `yaml:"backup_cooldown_sec,omitempty"` // after backup failure (default 120)
	SegmentSec        int `yaml:"segment_sec,omitempty"`         // backup stream length (default 300)
}

// STTDeepSeekConfig configures DeepSeek speech-to-text as the primary
// recognizer. The API key is never inline: it comes from api_key_file (root
// 0600, relative to the config file) or, if that is unset, the
// DEEPSEEK_API_KEY environment variable.
type STTDeepSeekConfig struct {
	APIKeyFile    string `yaml:"api_key_file,omitempty"`
	URL           string `yaml:"url,omitempty"`             // default https://api.deepseek.com/v1/tools/asr
	MaxSegmentSec int    `yaml:"max_segment_sec,omitempty"` // longest uploaded segment (default 15, API max 120)
	PauseMs       int    `yaml:"pause_ms,omitempty"`        // pause that ends a segment (default 500)
	TimeoutSec    int    `yaml:"timeout_sec,omitempty"`     // per request (default 10)
	MaxInflight   int    `yaml:"max_inflight,omitempty"`    // concurrent requests per stream (default 2)
	FailAfter     int    `yaml:"fail_after,omitempty"`      // failed segments in a row that end a stream (default 3)
	// GoogleFallback: while DeepSeek is down, use Google (if its credentials are
	// configured) before the Apple backup. Default true; false = straight to Apple.
	GoogleFallback  *bool  `yaml:"google_fallback,omitempty"`
	BalanceProbeSec int    `yaml:"balance_probe_sec,omitempty"` // while out of balance, check this rarely (default 600)
	BalanceURL      string `yaml:"balance_url,omitempty"`       // default https://api.deepseek.com/user/balance
}

// UseGoogleFallback reports whether Google should stand in for DeepSeek.
func (d STTDeepSeekConfig) UseGoogleFallback() bool {
	return d.GoogleFallback == nil || *d.GoogleFallback
}

// FillerFilterConfig tunes the filler filter (internal/controller/filler.go).
type FillerFilterConfig struct {
	Enabled *bool    `yaml:"enabled,omitempty"` // default true
	Extra   []string `yaml:"extra,omitempty"`   // more filler words (whole line made only of these is dropped)
	Keep    []string `yaml:"keep,omitempty"`    // built-in words that should NOT count as filler
}

// On reports whether the filter is enabled (default true).
func (f FillerFilterConfig) On() bool { return f.Enabled == nil || *f.Enabled }

// ResolveKey returns the DeepSeek API key (api_key_file, else $DEEPSEEK_API_KEY).
func (d STTDeepSeekConfig) ResolveKey() (string, error) {
	if d.APIKeyFile != "" {
		b, err := os.ReadFile(d.APIKeyFile)
		if err != nil {
			return "", fmt.Errorf("stt.deepseek: read api_key_file: %w", err)
		}
		k := strings.TrimSpace(string(b))
		if k == "" {
			return "", fmt.Errorf("stt.deepseek: api_key_file is empty")
		}
		return k, nil
	}
	if k := strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY")); k != "" {
		return k, nil
	}
	return "", fmt.Errorf("stt.deepseek: no api_key_file and DEEPSEEK_API_KEY is not set")
}

// PrimaryProvider is the normalized stt.provider ("google" when empty).
func (c STTConfig) PrimaryProvider() string {
	p := strings.ToLower(strings.TrimSpace(c.Provider))
	if p == "" {
		return "google"
	}
	return p
}

// Active reports whether a usable fallback is configured.
func (f STTFallbackConfig) Active() bool {
	return f.Enabled && (f.Provider == "" || f.Provider == "apple") && f.URL != "" && (f.Secret != "" || f.SecretFile != "")
}

// ResolveSecret returns the shared secret (inline secret, else secret_file).
func (f STTFallbackConfig) ResolveSecret() (string, error) {
	if f.Secret != "" {
		return f.Secret, nil
	}
	if f.SecretFile == "" {
		return "", fmt.Errorf("stt.fallback: no secret or secret_file")
	}
	b, err := os.ReadFile(f.SecretFile)
	if err != nil {
		return "", fmt.Errorf("stt.fallback: read secret_file: %w", err)
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", fmt.Errorf("stt.fallback: secret_file is empty")
	}
	return s, nil
}

type TranslationConfig struct {
	// Provider is the primary translator: "gemini" (default) or "deepseek"
	// (DeepSeek-V4.1-Flash; Gemini below stands in when it fails). Read for
	// every line: switching back is this one line, no restart, live rooms too.
	Provider string `yaml:"provider" json:"provider"`
	// APIKey / Model / FallbackModels configure Gemini (primary, or the
	// stand-in behind DeepSeek).
	APIKey string `yaml:"api_key" json:"api_key"`
	Model  string `yaml:"model" json:"model"`
	// FallbackModels are tried in order when the primary model fails
	// (error, timeout, rate limit, model unavailable).
	FallbackModels []string `yaml:"fallback_models,omitempty" json:"fallback_models,omitempty"`
	// DeepSeek tunes provider "deepseek". Its API key is the speech
	// recognizer's (stt.deepseek.api_key_file / $DEEPSEEK_API_KEY): one key,
	// one source.
	DeepSeek TranslationDeepSeekConfig `yaml:"deepseek,omitempty" json:"-"`
}

// PrimaryProvider is the normalized translation.provider ("gemini" when empty).
func (t TranslationConfig) PrimaryProvider() string {
	p := strings.ToLower(strings.TrimSpace(t.Provider))
	if p == "" {
		return "gemini"
	}
	return p
}

// TranslationDeepSeekConfig tunes DeepSeek translation. Zero values = defaults.
// Read at startup (a change needs a restart; provider itself does not).
type TranslationDeepSeekConfig struct {
	Model           string `yaml:"model,omitempty"`             // default deepseek-flash (DeepSeek-V4.1-Flash)
	URL             string `yaml:"url,omitempty"`               // default https://api.deepseek.com/chat/completions
	TimeoutSec      int    `yaml:"timeout_sec,omitempty"`       // per call (default 4); then Gemini takes the line
	FailAfter       int    `yaml:"fail_after,omitempty"`        // failed calls in a row before switching to Gemini (default 3)
	ProbeSec        int    `yaml:"probe_sec,omitempty"`         // first retry of DeepSeek after a switch (default 60, doubles to 600)
	BalanceProbeSec int    `yaml:"balance_probe_sec,omitempty"` // while out of balance / key refused (default 600)
}

type OutputConfig struct {
	Name       string   `yaml:"name" json:"name"`
	Platform   string   `yaml:"platform" json:"platform"`
	TargetLang string   `yaml:"target_lang" json:"target_lang"`
	Account    string   `yaml:"account" json:"account"`   // single account (backward compat)
	Accounts   []string `yaml:"accounts" json:"accounts"` // account pool for round-robin
	RoomID     int64    `yaml:"room_id" json:"room_id"`
	Prefix     string   `yaml:"prefix" json:"prefix"`
	Suffix     string   `yaml:"suffix" json:"suffix"`
	ShowSeq    bool     `yaml:"show_seq" json:"show_seq"`
	AutoStart  bool     `yaml:"auto_start" json:"auto_start"`
}

// AccountPool returns the effective list of accounts for this output.
// If Accounts is set, use it; otherwise fall back to single Account.
func (o *OutputConfig) AccountPool() []string {
	if len(o.Accounts) > 0 {
		return o.Accounts
	}
	if o.Account != "" {
		return []string{o.Account}
	}
	return nil
}

type BotConfig struct {
	Name       string `yaml:"name" json:"name"`
	Platform   string `yaml:"platform" json:"platform"`
	SESSDATA   string `yaml:"sessdata" json:"sessdata"`
	BiliJCT    string `yaml:"bili_jct" json:"bili_jct"`
	UID        int64  `yaml:"uid" json:"uid"`
	DanmakuMax int    `yaml:"danmaku_max" json:"danmaku_max"`
}

type WebConfig struct {
	Port int        `yaml:"port" json:"port"`
	Auth AuthConfig `yaml:"auth" json:"auth"`
}

type AuthConfig struct {
	Username string `yaml:"username" json:"username"`
	Password string `yaml:"password" json:"password"`
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}

	cfg := &Config{
		STT: STTConfig{
			Provider: "google",
		},
		Translation: TranslationConfig{
			Provider: "gemini",
			Model:    "gemini-3.8-flash",
		},
		Web: WebConfig{
			Port: 8899,
		},
	}

	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	// Auto-migrate old single-streamer format
	if len(cfg.Streamers) == 0 {
		migrated := migrateOldFormat(data)
		if migrated != nil {
			cfg.Streamers = []StreamerConfig{*migrated}
			slog.Info("migrated old config format to multi-streamer", "streamer", migrated.Name)
			// Save in new format
			if err := Save(path, cfg); err != nil {
				slog.Warn("failed to save migrated config", "err", err)
			}
		}
	}

	// Resolve credentials path relative to config file directory
	if cfg.STT.Credentials != "" && !filepath.IsAbs(cfg.STT.Credentials) {
		configDir := filepath.Dir(path)
		cfg.STT.Credentials = filepath.Join(configDir, cfg.STT.Credentials)
	}

	if f := cfg.STT.DeepSeek.APIKeyFile; f != "" && !filepath.IsAbs(f) {
		cfg.STT.DeepSeek.APIKeyFile = filepath.Join(filepath.Dir(path), f)
	}
	if f := cfg.STT.Fallback.SecretFile; f != "" && !filepath.IsAbs(f) {
		cfg.STT.Fallback.SecretFile = filepath.Join(filepath.Dir(path), f)
	}

	// Set GOOGLE_APPLICATION_CREDENTIALS if not already set
	if cfg.STT.Credentials != "" && os.Getenv("GOOGLE_APPLICATION_CREDENTIALS") == "" {
		os.Setenv("GOOGLE_APPLICATION_CREDENTIALS", cfg.STT.Credentials)
	}

	// Defaults for streamers and their outputs
	for i := range cfg.Streamers {
		s := &cfg.Streamers[i]
		if s.SourceLang == "" {
			s.SourceLang = "ja-JP"
		}
		if s.AltLangs == nil {
			s.AltLangs = []string{"en-US"}
		}
		for j := range s.Outputs {
			if s.Outputs[j].Platform == "" {
				s.Outputs[j].Platform = "bilibili"
			}
		}
	}

	// Default bot settings
	for i := range cfg.Bots {
		if cfg.Bots[i].Platform == "" {
			cfg.Bots[i].Platform = "bilibili"
		}
		if cfg.Bots[i].DanmakuMax <= 0 {
			cfg.Bots[i].DanmakuMax = 20
		}
	}

	return cfg, nil
}

// migrateOldFormat attempts to parse the old single-streamer config format
// (with top-level "streamer" and "outputs" keys) and convert it.
func migrateOldFormat(data []byte) *StreamerConfig {
	var old struct {
		Streamer struct {
			Name       string   `yaml:"name"`
			RoomID     int64    `yaml:"room_id"`
			SourceLang string   `yaml:"source_lang"`
			AltLangs   []string `yaml:"alt_langs"`
		} `yaml:"streamer"`
		Outputs []OutputConfig `yaml:"outputs"`
	}
	if err := yaml.Unmarshal(data, &old); err != nil {
		return nil
	}
	if old.Streamer.RoomID == 0 {
		return nil
	}
	return &StreamerConfig{
		Name:       old.Streamer.Name,
		RoomID:     old.Streamer.RoomID,
		SourceLang: old.Streamer.SourceLang,
		AltLangs:   old.Streamer.AltLangs,
		Outputs:    old.Outputs,
	}
}

// Save writes the config back to the given path atomically (temp file + rename)
// so a crash mid-write can't truncate the live config, and a concurrent watcher
// can't read a half-written file. Mode 0600 — the file holds plaintext SESSDATA,
// bili_jct, API keys and the web password.
func Save(path string, cfg *Config) error {
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return fmt.Errorf("chmod temp config: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp config: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename config: %w", err)
	}
	return nil
}

// RoomIDs returns all streamer room IDs.
func (c *Config) RoomIDs() []int64 {
	ids := make([]int64, 0, len(c.Streamers))
	for _, s := range c.Streamers {
		if s.RoomID != 0 {
			ids = append(ids, s.RoomID)
		}
	}
	return ids
}

// FindStreamer returns the streamer config for the given name.
func (c *Config) FindStreamer(name string) *StreamerConfig {
	for i := range c.Streamers {
		if c.Streamers[i].Name == name {
			return &c.Streamers[i]
		}
	}
	return nil
}

// FindStreamerByRoom returns the streamer config for the given room ID.
func (c *Config) FindStreamerByRoom(roomID int64) *StreamerConfig {
	for i := range c.Streamers {
		if c.Streamers[i].RoomID == roomID {
			return &c.Streamers[i]
		}
	}
	return nil
}
