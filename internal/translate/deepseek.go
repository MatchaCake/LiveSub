package translate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

// DeepSeek chat completions (OpenAI format), https://api-docs.deepseek.com/api/create-chat-completion.
const (
	DeepSeekChatURL = "https://api.deepseek.com/chat/completions"
	// DeepSeekModel is DeepSeek-V4.1-Flash. Its thinking mode is ON by default:
	// every request sends thinking.type=disabled (a subtitle line needs ~0.5 s,
	// not a reasoning pass).
	DeepSeekModel = "deepseek-flash"

	defaultDeepSeekTimeout = 4 * time.Second
)

// DeepSeekTranslator translates one line with one DeepSeek call. It has no
// fallback of its own: wrap it in a Failover with Gemini behind it.
//
// The instructions go in a system message and the line in the user message.
// Appending the line to the instructions in one user turn (as for Gemini) made
// DeepSeek answer a short English line like "Never." with "The source text for
// translation is missing…" (2026-12-03 comparison: 1 of 177 lines); split, it
// translates it.
type DeepSeekTranslator struct {
	URL     string        // "" = DeepSeekChatURL
	Model   string        // "" = DeepSeekModel
	Timeout time.Duration // per call; 0 = 4 s (measured p95 0.8 s, max 1.3 s)
	Client  *http.Client  // nil = http.DefaultClient

	key atomic.Value // string; set with SetAPIKey, never logged
}

// NewDeepSeekTranslator returns a translator using key (may be "" and set later).
func NewDeepSeekTranslator(key string) *DeepSeekTranslator {
	d := &DeepSeekTranslator{}
	d.SetAPIKey(key)
	return d
}

// SetAPIKey replaces the API key (re-read when a room goes live, like the ASR key).
func (d *DeepSeekTranslator) SetAPIKey(key string) { d.key.Store(strings.TrimSpace(key)) }

func (d *DeepSeekTranslator) apiKey() string {
	k, _ := d.key.Load().(string)
	return k
}

// ModelName is the model sent to DeepSeek.
func (d *DeepSeekTranslator) ModelName() string {
	if d.Model == "" {
		return DeepSeekModel
	}
	return d.Model
}

func (d *DeepSeekTranslator) url() string {
	if d.URL == "" {
		return DeepSeekChatURL
	}
	return d.URL
}

func (d *DeepSeekTranslator) timeout() time.Duration {
	if d.Timeout <= 0 {
		return defaultDeepSeekTimeout
	}
	return d.Timeout
}

func (d *DeepSeekTranslator) client() *http.Client {
	if d.Client != nil {
		return d.Client
	}
	return http.DefaultClient
}

// DeepSeekError is one failed translation call. It never contains the key.
type DeepSeekError struct {
	Status  int    // HTTP status; 0 = transport error, timeout or unusable body
	Msg     string // short: DeepSeek's error message or what went wrong
	Timeout bool
}

func (e *DeepSeekError) Error() string {
	if e.Status == 0 {
		return "deepseek translate: " + e.Msg
	}
	return fmt.Sprintf("deepseek translate: HTTP %d: %s", e.Status, e.Msg)
}

// Fatal: the key or the account was refused (401 / 403) or the balance is used
// up (402). Retrying does not help until someone acts.
func (e *DeepSeekError) Fatal() bool {
	return e.Status == http.StatusUnauthorized || e.Status == http.StatusPaymentRequired || e.Status == http.StatusForbidden
}

// NoBalance: HTTP 402 Insufficient Balance.
func (e *DeepSeekError) NoBalance() bool { return e.Status == http.StatusPaymentRequired }

// ErrDeepSeekEmpty: the call succeeded but carried no translation.
var ErrDeepSeekEmpty = errors.New("deepseek translate: empty output")

type dsMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type dsRequest struct {
	Model     string      `json:"model"`
	Messages  []dsMessage `json:"messages"`
	Thinking  dsThinking  `json:"thinking"`
	Stream    bool        `json:"stream"`
	MaxTokens int         `json:"max_tokens"`
}

type dsThinking struct {
	Type string `json:"type"`
}

// maxTokens bounds the reply: a subtitle is never much longer than its source
// (the commentary check rejects > 3×source+20 runes anyway), and a model that
// starts deliberating should be cut off early rather than bill 8K tokens.
func maxTokens(text string) int {
	n := 2*len([]rune(text)) + 64
	if n > 1024 {
		n = 1024
	}
	return n
}

// Translate translates text. The output is the raw model reply with any
// <think>…</think> block removed; quality checks are the caller's (Failover).
func (d *DeepSeekTranslator) Translate(ctx context.Context, text, sourceLang, targetLang string) (string, error) {
	if strings.TrimSpace(text) == "" {
		return "", nil
	}
	body, err := json.Marshal(dsRequest{
		Model: d.ModelName(),
		Messages: []dsMessage{
			{Role: "system", Content: instructions(sourceLang, targetLang)},
			{Role: "user", Content: text},
		},
		Thinking:  dsThinking{Type: "disabled"},
		MaxTokens: maxTokens(text),
	})
	if err != nil {
		return "", err
	}
	rctx, cancel := context.WithTimeout(ctx, d.timeout())
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, d.url(), bytes.NewReader(body))
	if err != nil {
		return "", &DeepSeekError{Msg: "bad request URL"}
	}
	req.Header.Set("Authorization", "Bearer "+d.apiKey())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := d.client().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if rctx.Err() != nil {
			return "", &DeepSeekError{Msg: fmt.Sprintf("timed out after %s", d.timeout()), Timeout: true}
		}
		msg := "request failed"
		if ue := (*url.Error)(nil); errors.As(err, &ue) {
			msg = "request failed: " + ue.Err.Error() // without the URL wrapper
		}
		return "", &DeepSeekError{Msg: msg}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if rctx.Err() != nil {
			return "", &DeepSeekError{Msg: fmt.Sprintf("timed out after %s", d.timeout()), Timeout: true}
		}
		return "", &DeepSeekError{Msg: "response cut off"}
	}
	if resp.StatusCode != http.StatusOK {
		return "", &DeepSeekError{Status: resp.StatusCode, Msg: errorMessage(raw)}
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Choices) == 0 {
		return "", &DeepSeekError{Msg: "unexpected response body"}
	}
	c := out.Choices[0]
	switch c.FinishReason {
	case "stop", "":
	case "length":
		// Hit max_tokens: the model was explaining, not translating.
		return "", &DeepSeekError{Msg: "output cut off at max_tokens (model commentary?)"}
	default:
		// content_filter, insufficient_system_resource, aborted …: whatever
		// came back is partial — never send half a subtitle.
		return "", &DeepSeekError{Msg: "incomplete output (finish_reason " + c.FinishReason + ")"}
	}
	res := stripThinking(c.Message.Content)
	if res == "" {
		return "", ErrDeepSeekEmpty
	}
	return res, nil
}

// thinkBlock is reasoning a model may write into the content despite
// thinking=disabled (some DeepSeek builds did). reasoning_content, where real
// thinking goes, is never read.
var thinkBlock = regexp.MustCompile(`(?s)<think>.*?</think>`)

// stripThinking removes <think>…</think> blocks. An unclosed <think> means the
// reply is all reasoning: nothing usable.
func stripThinking(s string) string {
	s = thinkBlock.ReplaceAllString(s, "")
	if i := strings.Index(s, "<think>"); i >= 0 {
		s = s[:i]
	}
	s = strings.ReplaceAll(s, "</think>", "")
	return strings.TrimSpace(s)
}

// errorMessage extracts DeepSeek's error message ({"error":{"message":…}}), short.
func errorMessage(raw []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	msg := ""
	if json.Unmarshal(raw, &e) == nil {
		msg = e.Error.Message
		if msg == "" {
			msg = e.Error.Type
		}
	}
	if msg == "" {
		msg = strings.TrimSpace(string(raw))
	}
	msg = keyHint.ReplaceAllString(msg, "[key]")
	if r := []rune(msg); len(r) > 160 {
		msg = string(r[:160]) + "…"
	}
	return msg
}

// keyHint: DeepSeek's 401 text quotes the key, masked ("Your api key: ****abcd is
// invalid"); even a masked tail stays out of the logs.
var keyHint = regexp.MustCompile(`sk-[A-Za-z0-9*_-]+|\*{2,}[A-Za-z0-9_-]*`)
