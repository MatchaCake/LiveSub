package controller

import (
	"testing"

	"github.com/christian-lee/livesub/internal/config"
)

func TestFillerFilter(t *testing.T) {
	f := NewFillerFilter(config.FillerFilterConfig{})
	drop := []string{
		"哈哈", "哈哈哈哈哈。", "啊", "啊？", "啊啊啊", "嗯", "嗯嗯。", "呃……", "哦哦", "哎呀", "嘿嘿", "呵呵",
		"え", "え？", "えー", "えーっと", "ええと…", "あ", "あー", "あっ", "あああ", "あああああ", "お", "おお！", "おー",
		"ｗｗｗ", "ＷＷＷ", "ﾊﾊﾊ", "ｱﾊﾊ", "哈哈哈哈哈哈哈哈哈哈哈哈哈哈哈哈哈哈哈哈", "啊啊啊啊啊啊啊啊啊啊啊啊啊啊啊啊啊啊啊", "あははははははははははははははははは", "uhh", "hehe", "huh？", "嘻嘻", "啊哈哈",
		"うん", "うんうん", "うーん", "ん", "ん？", "んー", "んんん", "へえ", "へー", "はぁ", "ふう",
		"あはは", "アハハ", "えへへ", "うふふ", "ふふ", "ふふふ", "はは", "ははは", "はっはっは", "わはは", "ハハハハ",
		"ららら", "ラララ", "ううう", "Www", "啦啦啦", "うん、うん。", "Oh", "uh", "Hmm...", "haha", "ha ha",
	}
	keep := []string{
		// short lines with content
		"はい", "はい。", "ううん", "いや", "いいえ", "よいしょ", "あの", "まあ", "ほら", "そう", "そうそう", "ok", "OK",
		"好", "好的", "不行", "谢谢", "是", "对", "可愛い", "ナイス", "嘘", "何", "あれ", "なるほど", "やばい",
		// real words spelled with filler kana
		"あお", "えん", "あほ", "おえ", "はい、うん", "うん、はい", "えっ、マジ？", "え、何？", "ああ、そうか", "啊，好的",
		"哈哈，太好了", "ペラペラ", "wow", "yes", "no", "123", "ああいう", "えへん",
		// words said twice or more
		"对对对", "好好好", "ええ", "ええ。", "ああ", "んーん", "ララ", "嘻哈", "ＯＫ", "何 何？何？", "誰。誰、誰？", "草草草", "ママ ママ！", "パパ", "のーのーのー", "ねねね", "ここ", "はい、はい",
		// nothing to judge (JunkSource handles these)
		"", "。", "……",
	}
	for _, s := range drop {
		if !f.Filler(s) {
			t.Errorf("not dropped: %q", s)
		}
	}
	for _, s := range keep {
		if f.Filler(s) {
			t.Errorf("dropped: %q", s)
		}
	}
}

func TestFillerFilterConfig(t *testing.T) {
	off := false
	if NewFillerFilter(config.FillerFilterConfig{Enabled: &off}) != nil {
		t.Fatal("disabled filter not nil")
	}
	var nilFilter *FillerFilter
	if nilFilter.Filler("哈哈") {
		t.Fatal("nil filter dropped a line")
	}
	f := NewFillerFilter(config.FillerFilterConfig{Extra: []string{"よいしょ"}, Keep: []string{"うん", "え"}})
	for s, want := range map[string]bool{"よいしょ": true, "よいしょよいしょ": true, "うん": false, "え": false, "えー": false, "啊": true} {
		if got := f.Filler(s); got != want {
			t.Errorf("Filler(%q) = %v, want %v", s, got, want)
		}
	}
}
