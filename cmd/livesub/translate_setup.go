package main

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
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
	gemini   geminiChain
	deepseek *translate.DeepSeekTranslator
	failover *translate.Failover // DeepSeek → Gemini, shared by every room
	cfg      func() *config.Config

	keyMu        sync.Mutex
	key          string // installed on deepseek (never logged)
	keyOK        bool
	keyChecked   time.Time
	keyErrLogged bool
	logged       map[string]bool
}

// geminiChain is *translate.GeminiTranslator (an interface for tests).
type geminiChain interface {
	translate.Translator
	Models() []string
}

func newTranslators(gemini geminiChain, cfg func() *config.Config) *translators {
	c := cfg()
	dc := c.Translation.DeepSeek
	ds := translate.NewDeepSeekTranslator("")
	ds.URL, ds.Model = dc.URL, dc.Model
	ds.Timeout = time.Duration(dc.TimeoutSec) * time.Second
	t := &translators{gemini: gemini, deepseek: ds, cfg: cfg, logged: map[string]bool{}}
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

// forRoom returns the translator for a room going live. The provider is read
// again for every line (translation.provider / the room's translation_provider
// in the hot-reloaded config), so switching back to Gemini in config.yaml takes
// effect on running streams too, within a line. A room set to deepseek whose
// key cannot be read is translated by Gemini (ERROR logged): a broken DeepSeek
// setup must not cost the stream its subtitles.
func (t *translators) forRoom(sc config.StreamerConfig) translate.Translator {
	r := &roomTranslator{t: t, room: sc}
	p := r.provider()
	if p == "gemini" && sc.TranslationProvider != "" {
		slog.Info("translate provider pinned for this room", "name", sc.Name, "provider", p)
	}
	r.last = p
	if p == "deepseek" {
		slog.Info("translate provider configured", "name", sc.Name, "provider", "deepseek",
			"model", t.deepseek.ModelName(), "backup", "gemini", "backup_models", t.gemini.Models(),
			"on_backup_now", t.failover.OnBackup())
	}
	return r
}

// roomTranslator picks Gemini or DeepSeek→Gemini for each line of one room.
type roomTranslator struct {
	t    *translators
	room config.StreamerConfig // as it went live (used if the room is later removed from the config)
	mu   sync.Mutex
	last string // provider of the previous line, for the change log
}

// provider resolves the room's provider now; "deepseek" only with a readable key
// (installed on the DeepSeek client when it changes).
func (r *roomTranslator) provider() string {
	c := r.t.cfg()
	sc := r.room
	if cur := c.FindStreamer(r.room.Name); cur != nil {
		sc = *cur
	}
	switch p := sc.TranslatorFor(c.Translation); p {
	case "gemini":
		return "gemini"
	case "deepseek":
		if !r.t.ensureKey(c, sc.Name) {
			return "gemini"
		}
		return "deepseek"
	default:
		r.t.once("unknown:"+sc.Name+":"+p, func() {
			slog.Error("unknown translation provider; using Gemini", "name", sc.Name, "provider", p)
		})
		return "gemini"
	}
}

func (r *roomTranslator) Translate(ctx context.Context, text, sourceLang, targetLang string) (string, error) {
	p := r.provider()
	r.mu.Lock()
	changed, from := p != r.last, r.last
	r.last = p
	r.mu.Unlock()
	if changed {
		slog.Warn("translate provider changed for a running room (config)", "name", r.room.Name, "from", from, "to", p)
	}
	if p == "deepseek" {
		return r.t.failover.Translate(ctx, text, sourceLang, targetLang)
	}
	return r.t.gemini.Translate(ctx, text, sourceLang, targetLang)
}

// ensureKey makes sure the DeepSeek client has the current key: the key file is
// re-read at most every 30 s (so a replaced key is picked up without a restart).
// A new key lets a failover that left DeepSeek over a refused key / no balance
// probe at once.
func (t *translators) ensureKey(c *config.Config, room string) bool {
	t.keyMu.Lock()
	defer t.keyMu.Unlock()
	if time.Since(t.keyChecked) < 30*time.Second {
		return t.keyOK
	}
	t.keyChecked = time.Now()
	key, err := c.STT.DeepSeek.ResolveKey()
	if err != nil {
		if t.keyOK || !t.keyErrLogged {
			slog.Error("translation provider is deepseek but its API key is unavailable; using Gemini", "name", room, "err", err)
			t.keyErrLogged = true
		}
		t.keyOK = false
		return false
	}
	t.keyErrLogged = false
	if key != t.key {
		first := t.key == ""
		t.key = key
		t.deepseek.SetAPIKey(key)
		if !first {
			slog.Info("translate: DeepSeek API key changed, using the new one")
			t.failover.KeyChanged()
		}
	}
	t.keyOK = true
	return true
}

func (t *translators) once(k string, f func()) {
	t.keyMu.Lock()
	seen := t.logged[k]
	t.logged[k] = true
	t.keyMu.Unlock()
	if !seen {
		f()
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
		p0, b0 := trs.failover.Served()
		out, err := tr.Translate(ctx, text, sc.SourceLang, o.TargetLang)
		took := time.Since(start).Round(time.Millisecond)
		p1, b1 := trs.failover.Served()
		via := "gemini (provider gemini)"
		switch {
		case p1 > p0:
			via = "deepseek"
		case b1 > b0:
			via = "gemini standing in for deepseek (see the WARN above)"
		}
		if err != nil {
			fmt.Printf("%s → %s: ERROR after %s: %v\n", sc.SourceLang, o.TargetLang, took, err)
			continue
		}
		fmt.Printf("%s → %s via %s in %s: %s\n", sc.SourceLang, o.TargetLang, via, took, out)
	}
	return nil
}
