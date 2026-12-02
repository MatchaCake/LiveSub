package controller

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/christian-lee/livesub/internal/config"
)

// Filler filter (2026-12-02). DeepSeek ASR, unlike Google, writes laughs and
// exclamations out as text and — because it is fed one short utterance at a
// time — often returns them as a line of their own: 「哈哈哈」「啊」「えー」
// 「うん」. Each such line used to cost a translation call and a danmaku.
//
// The rule is deliberately narrow: a line is dropped only when ALL of it is
// filler, after removing punctuation, spaces and long-vowel marks:
//
//   - a built-in or configured filler word, or several of them (「うんうん」
//     「啊哈哈」「えっと」「嗯嗯」「哎呀」);
//   - laughter: は/へ/ふ/ひ/ほ repeated, optionally after one vowel
//     (「あはは」「えへへ」「うふふ」), 哈/呵/嘿/嘻 repeated, "haha";
//   - a filler kana alone or repeated 3+ times (「あ」「あああ」), twice only
//     for お ふ へ ひ は ほ わ (「おお」; 「ええ」「ああ」 are "yes", 「んん」 "no");
//     う / ら / w 3+ times (groans, la-la singing, ｗｗｗ). Only these: a
//     repeated kanji or other kana is usually a word said twice (何何？ 誰誰
//     对对对 好好好 ママママ のーのー ララ) and is kept.
//
// Single-kana fillers (あ え お ん …) only count alone or repeated: combined
// they spell real words (あお 青, えん 円, あほ). Not filler, by design: はい,
// ううん (no), いや, よいしょ, あの, まあ, ほら, そう, ok, 好, 不行, 谢谢 — any
// line with one such word in it is kept whole.
//
// Only DeepSeek results go through it: Google does not render laughs as text
// and had no such filter; the Apple backup keeps its behaviour too.

// FillerFilter decides whether an STT line is nothing but fillers.
type FillerFilter struct {
	words   map[string]bool // freely combinable filler words (normalized)
	singles map[rune]bool   // single kana fillers: alone or repeated only
	keep    map[string]bool // normalized lines that are never filler
}

// Built-in lists. LiveSub's rooms are all ja-JP, but DeepSeek detects the
// language per segment and writes Chinese when the streamer (or a clip) speaks
// it, so Chinese fillers are listed too; English for the odd "oh"/"uh".
var (
	fillerSinglesJA = []rune{'あ', 'え', 'お', 'ん', 'わ', 'へ', 'ほ', 'ふ', 'は', 'ひ'}
	fillerWordsJA   = []string{
		"うん", "えと", "ええと", "えっと", "あのう", // うーん → うん, えーっと → えと
		"へえ", "はあ", "ふう", "わあ", "おや", "あら",
		"うふふ", "えへへ", "あはは", "いひひ", "むふふ", "にひひ",
	}
	// 哈 呵 嘿 嘻 only as laughs (doubled, or repeated alone): 嘻哈 is hip-hop.
	fillerWordsZH = []string{
		"啊", "嗯", "呃", "额", "哦", "噢", "喔", "唔", "哇", "呀", "诶", "欸", "哎", "唉",
		"哼", "啦", "哎呀", "哎哟", "嗯哼", "哈哈", "呵呵", "嘿嘿", "嘻嘻",
	}
	fillerWordsEN = []string{"ah", "ahh", "oh", "ohh", "uh", "uhh", "um", "umm", "hm", "hmm", "hmmm", "mm", "mmm",
		"eh", "ha", "heh", "hehe", "huh"}
)

// NewFillerFilter builds the filter from config; nil when it is disabled.
func NewFillerFilter(c config.FillerFilterConfig) *FillerFilter {
	if !c.On() {
		return nil
	}
	f := &FillerFilter{words: map[string]bool{}, singles: map[rune]bool{}, keep: map[string]bool{}}
	for _, r := range fillerSinglesJA {
		f.singles[r] = true
	}
	for _, list := range [][]string{fillerWordsJA, fillerWordsZH, fillerWordsEN, c.Extra} {
		for _, w := range list {
			if n := normalizeFiller(w); n != "" {
				f.words[n] = true
			}
		}
	}
	for _, w := range c.Keep {
		n := normalizeFiller(w)
		if n == "" {
			continue
		}
		f.keep[n] = true
		delete(f.words, n)
		if r := []rune(n); len(r) == 1 {
			delete(f.singles, r[0])
		}
	}
	return f
}

// normalizeFiller lowercases, folds katakana to hiragana and small kana to
// full size, and drops punctuation, symbols, spaces, long-vowel marks and the
// small っ (so 「アハハ」「えーっと…」「ん～」 become あはは / えと / ん).
func normalizeFiller(s string) string {
	var b strings.Builder
	// NFKC first: full-width ｗ/ＯＫ and half-width ﾊﾊﾊ become w/ok/ハハハ.
	for _, r := range strings.ToLower(norm.NFKC.String(s)) {
		switch {
		case unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r):
			continue
		case r == 'ー' || r == 'ｰ' || r == '〜' || r == '～' || r == '~' || r == 'っ' || r == 'ッ':
			continue
		case r >= 'ァ' && r <= 'ヶ':
			r -= 'ァ' - 'ぁ'
		}
		switch r { // small kana → full size
		case 'ぁ', 'ぃ', 'ぅ', 'ぇ', 'ぉ', 'ゃ', 'ゅ', 'ょ', 'ゎ':
			r++
		}
		b.WriteRune(r)
	}
	return b.String()
}

// repeatable: runes that are filler when repeated 3+ times (not alone).
var repeatable = map[rune]bool{'う': true, 'ら': true, 'w': true}

// twice: filler kana that are filler doubled too (おお, ふふ); え/あ/ん are not
// (ええ, ああ = "yes"; んん = "no").
var twice = map[rune]bool{'お': true, 'ふ': true, 'へ': true, 'ひ': true, 'は': true, 'ほ': true, 'わ': true}

// zhLaugh: Chinese laugh characters, filler alone or repeated (哈, 哈哈哈…).
var zhLaugh = map[rune]bool{'哈': true, '呵': true, '嘿': true, '嘻': true}

// maxFillerRunes: longer lines are never treated as filler by word matching
// (a repeated filler character or a laugh is, at any length).
const maxFillerRunes = 16

// Filler reports whether text is nothing but fillers / laughter.
func (f *FillerFilter) Filler(text string) bool {
	if f == nil {
		return false
	}
	n := normalizeFiller(text)
	r := []rune(n)
	if len(r) == 0 || f.keep[n] {
		return false
	}
	// One character, alone or repeated (any length): see the rules above.
	if same(r) {
		c := r[0]
		switch {
		case f.singles[c] && (len(r) != 2 || twice[c]):
			return true
		case repeatable[c] && len(r) >= 3:
			return true
		case zhLaugh[c] && !f.keep[string(c)]:
			return true
		case f.words[string(c)]: // 啊啊啊…, 嗯嗯 — a one-character filler word repeated
			return true
		}
	}
	if laughter(r) {
		return true
	}
	if len(r) > maxFillerRunes {
		return false
	}
	return f.words[n] || f.splits(r)
}

// same: every rune equal.
func same(r []rune) bool {
	for _, c := range r[1:] {
		if c != r[0] {
			return false
		}
	}
	return true
}

// laughter: optional vowel/ん + a laugh syllable repeated (あはは, えへへ,
// うふふ, はは, ふふふ, わはは); for Chinese 哈哈 is covered by repetition.
func laughter(r []rune) bool {
	if len(r) >= 3 && strings.ContainsRune("あいうえおわんにむ", r[0]) {
		r = r[1:]
	}
	return len(r) >= 2 && same(r) && strings.ContainsRune("はへふひほ", r[0])
}

// splits reports whether r is a concatenation of 2+ filler words (DP over
// prefixes). Single-kana fillers do not take part.
func (f *FillerFilter) splits(r []rune) bool {
	ok := make([]bool, len(r)+1)
	ok[0] = true
	for i := 1; i <= len(r); i++ {
		for j := max(0, i-6); j < i && !ok[i]; j++ {
			ok[i] = ok[j] && f.words[string(r[j:i])]
		}
	}
	return ok[len(r)]
}
