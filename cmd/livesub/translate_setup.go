package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/christian-lee/livesub/internal/config"
	"github.com/christian-lee/livesub/internal/stt"
	"github.com/christian-lee/livesub/internal/translate"
)

// translators holds every translator a room can be given. Gemini is always
// there (primary, or the stand-in behind DeepSeek); DeepSeek is built at
// startup whether or not it is selected, so translation.provider (and a room's
// translation_provider) can be switched in config.yaml without a restart.
type translators struct {
	gemini   *translate.GeminiTranslator
	deepseek *translate.DeepSeekTranslator
	failover *translate.Failover // DeepSeek → Gemini, shared by every room
	cfg      func() *config.Config
}

func newTranslators(gemini *translate.GeminiTranslator, cfg func() *config.Config) *translators {
	c := cfg()
	dc := c.Translation.DeepSeek
	ds := translate.NewDeepSeekTranslator("")
	ds.URL, ds.Model = dc.URL, dc.Model
	ds.Timeout = time.Duration(dc.TimeoutSec) * time.Second
	if key, err := c.STT.DeepSeek.ResolveKey(); err == nil {
		ds.SetAPIKey(key)
	}
	t := &translators{gemini: gemini, deepseek: ds, cfg: cfg}
	t.failover = &translate.Failover{
		Primary:           ds,
		Backup:            gemini,
		FailAfter:         dc.FailAfter,
		ProbeEvery:        time.Duration(dc.ProbeSec) * time.Second,
		BalanceProbeEvery: time.Duration(dc.BalanceProbeSec) * time.Second,
		BalanceOK:         t.balanceOK,
	}
	return t
}

// balanceOK asks DeepSeek's free balance endpoint (same key and URL as the
// speech recognizer's balance check).
func (t *translators) balanceOK(ctx context.Context) (bool, error) {
	sc := t.cfg().STT.DeepSeek
	key, err := sc.ResolveKey()
	if err != nil {
		return false, err
	}
	b, err := stt.GetDeepSeekBalance(ctx, nil, sc.BalanceURL, key)
	if err != nil {
		return false, err
	}
	return b.Available, nil
}

// forRoom returns the translator for a room going live. A room set to
// deepseek whose key cannot be read is translated by Gemini (ERROR logged):
// a broken DeepSeek setup must not cost the stream its subtitles.
func (t *translators) forRoom(sc config.StreamerConfig) translate.Translator {
	c := t.cfg()
	switch p := sc.TranslatorFor(c.Translation); p {
	case "gemini":
		if sc.TranslationProvider != "" {
			slog.Info("translate provider pinned for this room", "name", sc.Name, "provider", p)
		}
		return t.gemini
	case "deepseek":
		key, err := c.STT.DeepSeek.ResolveKey()
		if err != nil {
			slog.Error("translation provider is deepseek but its API key is unavailable; using Gemini", "name", sc.Name, "err", err)
			return t.gemini
		}
		t.deepseek.SetAPIKey(key)
		slog.Info("translate provider configured", "name", sc.Name, "provider", "deepseek",
			"model", t.deepseek.ModelName(), "backup", "gemini", "backup_models", t.gemini.Models(),
			"on_backup_now", t.failover.OnBackup())
		return t.failover
	default:
		slog.Error("unknown translation provider; using Gemini", "name", sc.Name, "provider", p)
		return t.gemini
	}
}

// logTranslateSetup logs, once at startup, which translator rooms will get.
func logTranslateSetup(c *config.Config, t *translators) {
	p := c.Translation.PrimaryProvider()
	attrs := []any{"provider", p}
	switch p {
	case "deepseek":
		if _, err := c.STT.DeepSeek.ResolveKey(); err != nil {
			attrs = append(attrs, "effective", "gemini", "key", "unavailable", "err", err)
		} else {
			attrs = append(attrs, "effective", "deepseek", "model", t.deepseek.ModelName(), "key", "ok",
				"backup", "gemini", "backup_models", t.gemini.Models())
		}
	default:
		attrs = append(attrs, "models", t.gemini.Models())
	}
	for _, s := range c.Streamers {
		if s.TranslationProvider != "" {
			attrs = append(attrs, "room_"+s.Name, s.TranslatorFor(c.Translation))
		}
	}
	slog.Info("translate setup", attrs...)
}

// translateTest translates one line exactly as a room going live would (same
// config, same provider choice, same DeepSeek → Gemini failover), for checking
// a deployment without a live room. Calls the real APIs (one line: < ¥0.001).
func translateTest(cfgPath, room, text string) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	sc := cfg.FindStreamer(room)
	if sc == nil {
		return fmt.Errorf("no streamer named %q in the config", room)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	gemini, err := translate.NewGeminiTranslator(ctx, cfg.Translation.APIKey, cfg.Translation.Model, cfg.Translation.FallbackModels)
	if err != nil {
		return err
	}
	trs := newTranslators(gemini, func() *config.Config { return cfg })
	logTranslateSetup(cfg, trs)
	tr := trs.forRoom(*sc)
	seen := map[string]bool{}
	for _, o := range sc.Outputs {
		if o.TargetLang == "" || seen[o.TargetLang] {
			continue
		}
		seen[o.TargetLang] = true
		start := time.Now()
		out, err := tr.Translate(ctx, text, sc.SourceLang, o.TargetLang)
		took := time.Since(start).Round(time.Millisecond)
		provider := "gemini"
		if _, ok := tr.(*translate.Failover); ok {
			provider = "deepseek (gemini behind)"
			if trs.failover.OnBackup() {
				provider = "deepseek → switched to gemini"
			}
		}
		if err != nil {
			fmt.Printf("%s → %s via %s: ERROR after %s: %v\n", sc.SourceLang, o.TargetLang, provider, took, err)
			continue
		}
		fmt.Printf("%s → %s via %s in %s: %s\n", sc.SourceLang, o.TargetLang, provider, took, out)
	}
	return nil
}
