// sttbench compares speech recognizers on recorded audio and rehearses STT failover.
// It never touches Bilibili: no stream capture, no danmaku.
//
//	sttbench bench -pcm a.pcm [-providers google,apple,deepseek] [-max-seg 15] [-lang ja-JP] [-alt zh] \
//	        -apple-url ws://192.168.1.211:8790/v1/stream -secret-file s.txt [-engine dictation] \
//	        [-config configs/config.yaml -translate zh-CN] > out.jsonl
//	    Streams a 16 kHz mono s16le file to each provider at real-time pace, concurrently,
//	    and prints one JSON line per result (arrive = seconds since start, end = audio time).
//	    deepseek reads its key from $DEEPSEEK_API_KEY and is billed per segment sent.
//
//	sttbench segments -pcm a.pcm [-max-seg 15]
//	    Offline: how the DeepSeek segmenter cuts the file (no API calls).
//
//	sttbench drill -pcm a.pcm -minutes 6 -break 150 -apple-url … -secret-file … [-config …]
//	    Runs the real pipeline STT loop (agent.RunSTT) on the file, looped at real-time pace,
//	    with Google pointed at a refused endpoint for the first -break seconds: it must move
//	    to the backup, and come back once Google answers again. Logs go to stderr.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/christian-lee/livesub/internal/agent"
	"github.com/christian-lee/livesub/internal/config"
	"github.com/christian-lee/livesub/internal/stt"
	"github.com/christian-lee/livesub/internal/translate"
	"google.golang.org/api/option"
)

// dsMaxSeg is the DeepSeek segment cap (-max-seg).
var dsMaxSeg time.Duration

// dsKey is the DeepSeek key from -deepseek-key-file ("" = $DEEPSEEK_API_KEY).
var dsKey string

// pacedReader serves data at 32000 bytes/s from t0, optionally looping, until limit.
type pacedReader struct {
	data  []byte
	off   int
	sent  int
	limit int // total bytes to serve; 0 = len(data)
	t0    time.Time
	loop  bool
}

func (r *pacedReader) Read(p []byte) (int, error) {
	limit := r.limit
	if limit == 0 {
		limit = len(r.data)
	}
	if r.sent >= limit {
		return 0, io.EOF
	}
	if r.off >= len(r.data) {
		if !r.loop {
			return 0, io.EOF
		}
		r.off = 0
	}
	n := min(len(p), 3200, len(r.data)-r.off, limit-r.sent)
	due := r.t0.Add(time.Duration(float64(r.sent+n) / 32000 * float64(time.Second)))
	if d := time.Until(due); d > 0 {
		time.Sleep(d)
	}
	copy(p, r.data[r.off:r.off+n])
	r.off += n
	r.sent += n
	return n, nil
}

type event struct {
	Provider   string  `json:"provider"`
	Final      bool    `json:"final"`
	Text       string  `json:"text"`
	Arrive     float64 `json:"arrive"`
	End        float64 `json:"end"`
	Translated string  `json:"translated,omitempty"`
	TransErr   string  `json:"trans_err,omitempty"`
	Err        string  `json:"err,omitempty"`
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: sttbench bench|drill [flags]")
		os.Exit(2)
	}
	mode := os.Args[1]
	fs := flag.NewFlagSet(mode, flag.ExitOnError)
	pcm := fs.String("pcm", "", "16 kHz mono s16le audio")
	lang := fs.String("lang", "ja-JP", "primary language")
	alt := fs.String("alt", "", "comma-separated alternative languages (Google)")
	providers := fs.String("providers", "google,apple", "bench: providers to run")
	appleURL := fs.String("apple-url", "ws://192.168.1.211:8790/v1/stream", "Apple STT service")
	secretFile := fs.String("secret-file", "", "file holding the Apple STT shared secret")
	engine := fs.String("engine", "transcriber", "Apple engine: transcriber|dictation")
	slow := fs.Bool("slow-finals", false, "Apple: disable frequent finalization")
	cfgPath := fs.String("config", "", "livesub config (Google credentials, translation key)")
	transTo := fs.String("translate", "", "bench: translate finals to this language (needs -config)")
	minutes := fs.Float64("minutes", 6, "drill: audio length (file is looped)")
	breakSec := fs.Float64("break", 150, "drill: Google is unreachable for the first N seconds")
	probe := fs.Int("probe", 20, "drill: probe interval seconds")
	segment := fs.Int("segment", 60, "drill: backup segment seconds")
	maxSeg := fs.Float64("max-seg", 15, "segments/deepseek: longest segment, seconds")
	dsKeyFile := fs.String("deepseek-key-file", "", "bench: file holding the DeepSeek API key (default $DEEPSEEK_API_KEY)")
	_ = fs.Parse(os.Args[2:])

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))

	var cfg *config.Config
	if *cfgPath != "" {
		c, err := config.Load(*cfgPath) // also sets GOOGLE_APPLICATION_CREDENTIALS
		if err != nil {
			fatal("load config: %v", err)
		}
		cfg = c
	}
	data, err := os.ReadFile(*pcm)
	if err != nil {
		fatal("read pcm: %v", err)
	}
	secret := ""
	if *secretFile != "" {
		b, err := os.ReadFile(*secretFile)
		if err != nil {
			fatal("read secret: %v", err)
		}
		secret = strings.TrimSpace(string(b))
	}
	var altLangs []string
	if *alt != "" {
		altLangs = strings.Split(*alt, ",")
	}
	ctx := context.Background()

	dsMaxSeg = time.Duration(*maxSeg * float64(time.Second))
	if *dsKeyFile != "" {
		k, err := (config.STTDeepSeekConfig{APIKeyFile: *dsKeyFile}).ResolveKey()
		if err != nil {
			fatal("%v", err)
		}
		dsKey = k
	}
	switch mode {
	case "segments":
		segments(data, *maxSeg)
		return
	case "bench":
		bench(ctx, data, *lang, altLangs, strings.Split(*providers, ","), &stt.AppleSTT{
			URL: *appleURL, Secret: secret, Language: *lang, Engine: *engine, Fast: !*slow, Segment: time.Hour,
		}, cfg, *transTo)
	case "drill":
		drill(ctx, data, *lang, altLangs, config.STTFallbackConfig{
			Enabled: true, Provider: "apple", URL: *appleURL, Secret: secret, Engine: *engine, SlowFinals: *slow,
			ProbeIntervalSec: *probe, SegmentSec: *segment,
		}, *minutes, *breakSec)
	default:
		fatal("unknown mode %q", mode)
	}
}

func fatal(f string, a ...any) {
	fmt.Fprintf(os.Stderr, "sttbench: "+f+"\n", a...)
	os.Exit(1)
}

func bench(ctx context.Context, data []byte, lang string, alt []string, providers []string, apple *stt.AppleSTT, cfg *config.Config, transTo string) {
	t0 := time.Now().Add(time.Second)
	var mu sync.Mutex
	var events []event
	var wg sync.WaitGroup
	for _, p := range providers {
		p := strings.TrimSpace(p)
		wg.Add(1)
		go func() {
			defer wg.Done()
			ch := make(chan stt.StreamResult, 100)
			done := make(chan error, 1)
			r := &pacedReader{data: data, t0: t0}
			go func() {
				defer close(ch)
				switch p {
				case "google":
					g, err := stt.NewGoogleSTT(ctx, lang, alt)
					if err != nil {
						done <- err
						return
					}
					defer g.Close()
					done <- g.Stream(ctx, r, ch)
				case "apple":
					time.Sleep(time.Until(t0)) // dial at t0 like Google, then pace from there
					r.t0 = time.Now()
					done <- apple.Stream(ctx, r, ch)
				case "deepseek":
					// Key from $DEEPSEEK_API_KEY only. Billed: every segment sent, rounded up to 1 s.
					key := dsKey
					if key == "" {
						key = os.Getenv("DEEPSEEK_API_KEY")
					}
					if key == "" {
						done <- fmt.Errorf("deepseek: no -deepseek-key-file and DEEPSEEK_API_KEY is not set")
						return
					}
					ds := &stt.DeepSeekSTT{APIKey: key, Language: lang, Seg: stt.Segmenter{MaxLen: dsMaxSeg}}
					time.Sleep(time.Until(t0))
					r.t0 = time.Now()
					done <- ds.Stream(ctx, r, ch)
				default:
					done <- fmt.Errorf("unknown provider %q", p)
				}
			}()
			for res := range ch {
				mu.Lock()
				events = append(events, event{Provider: p, Final: res.IsFinal, Text: res.Text,
					Arrive: time.Since(r.t0).Seconds(), End: res.End.Seconds()})
				mu.Unlock()
			}
			if err := <-done; err != nil {
				mu.Lock()
				events = append(events, event{Provider: p, Err: err.Error(), Arrive: time.Since(r.t0).Seconds()})
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if transTo != "" && cfg != nil {
		tr, err := translate.NewGeminiTranslator(ctx, cfg.Translation.APIKey, cfg.Translation.Model, cfg.Translation.FallbackModels)
		if err != nil {
			fatal("translator: %v", err)
		}
		sem := make(chan struct{}, 4)
		var twg sync.WaitGroup
		for i := range events {
			if !events[i].Final || strings.TrimSpace(events[i].Text) == "" {
				continue
			}
			twg.Add(1)
			sem <- struct{}{}
			go func(e *event) {
				defer twg.Done()
				defer func() { <-sem }()
				out, err := tr.Translate(ctx, e.Text, strings.ToLower(lang), transTo)
				if err != nil {
					e.TransErr = err.Error()
				}
				e.Translated = out
			}(&events[i])
		}
		twg.Wait()
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	for _, e := range events {
		_ = enc.Encode(e)
	}
}

func drill(ctx context.Context, data []byte, lang string, alt []string, fb config.STTFallbackConfig, minutes, breakSec float64) {
	start := time.Now()
	breakUntil := start.Add(time.Duration(breakSec * float64(time.Second)))
	a := agent.New(config.StreamerConfig{Name: "drill", SourceLang: lang, AltLangs: alt}, nil, nil).
		WithFallback(fb, fb.Secret)
	a.SetGoogleOptions(func() []option.ClientOption {
		if time.Now().Before(breakUntil) {
			// Refused at once: a hard Google outage as seen from the pipeline.
			return []option.ClientOption{option.WithEndpoint("127.0.0.1:9")}
		}
		return nil
	})
	slog.Info("drill start", "google_broken_for", time.Duration(breakSec*float64(time.Second)), "minutes", minutes)
	r := &pacedReader{data: data, t0: start, loop: true, limit: int(minutes * 60 * 32000)}
	ch := make(chan stt.StreamResult, 100)
	go func() {
		defer close(ch)
		a.RunSTT(ctx, r, ch)
	}()
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	for res := range ch {
		if res.IsFinal {
			_ = enc.Encode(event{Final: true, Text: res.Text, Arrive: time.Since(start).Seconds()})
		}
	}
	slog.Info("drill end", "elapsed", time.Since(start).Round(time.Second))
}

// segments prints how stt.Segmenter would cut the file for a whole-file recognizer
// (DeepSeek), offline: one JSON line per segment, then a summary on stderr.
func segments(data []byte, maxSeg float64) {
	sg := &stt.Segmenter{MaxLen: time.Duration(maxSeg * float64(time.Second))}
	enc := json.NewEncoder(os.Stdout)
	var segs []stt.Segment
	for off := 0; off < len(data); off += 3200 {
		segs = append(segs, sg.Push(data[off:min(off+3200, len(data))])...)
	}
	if s, ok := sg.Flush(); ok {
		segs = append(segs, s)
	}
	var kept time.Duration
	for _, s := range segs {
		kept += s.End - s.Start
		_ = enc.Encode(map[string]any{"start": s.Start.Seconds(), "end": s.End.Seconds(), "len": (s.End - s.Start).Seconds(), "reason": s.Reason})
	}
	total := time.Duration(len(data)) * time.Second / 32000
	fmt.Fprintf(os.Stderr, "segments=%d audio=%s sent=%s (%.0f%%)\n", len(segs), total.Round(time.Second), kept.Round(time.Second), 100*kept.Seconds()/total.Seconds())
}
