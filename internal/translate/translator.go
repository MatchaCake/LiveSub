package translate

import "context"

// Translator turns one subtitle line into the target language. Implemented by
// *GeminiTranslator (model chain), *DeepSeekTranslator (one model, no
// fallback of its own) and *Failover (DeepSeek primary, Gemini standing in).
type Translator interface {
	Translate(ctx context.Context, text, sourceLang, targetLang string) (string, error)
}

var (
	_ Translator = (*GeminiTranslator)(nil)
	_ Translator = (*DeepSeekTranslator)(nil)
	_ Translator = (*Failover)(nil)
)
