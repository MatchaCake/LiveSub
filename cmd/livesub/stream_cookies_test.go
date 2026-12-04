package main

import (
	"testing"

	"github.com/christian-lee/livesub/internal/bot"
	"github.com/christian-lee/livesub/internal/config"
)

// The stream-URL lookup may use the room's own output accounts: config order,
// each once, logged-out (blanked) and unknown accounts skipped.
func TestStreamCookies(t *testing.T) {
	pool := bot.NewPool()
	pool.Add(bot.NewBilibiliBot("菲娜", 0, "sd-fina", "jct", 1, 20))
	pool.Add(bot.NewBilibiliBot("nyu", 0, "sd-nyu", "jct", 2, 20))
	pool.Add(bot.NewBilibiliBot("赤井", 0, "", "", 0, 20)) // expired: blanked
	sc := config.StreamerConfig{Outputs: []config.OutputConfig{
		{Name: "jp", Account: "菲娜", Accounts: []string{"菲娜"}},
		{Name: "jp2", Accounts: []string{"赤井", "nyu", "missing", "菲娜"}},
	}}
	got := streamCookies(pool, sc)()
	if len(got) != 2 || got[0].Account != "菲娜" || got[0].SESSDATA != "sd-fina" || got[1].Account != "nyu" {
		t.Fatalf("cookies = %+v", got)
	}
}
