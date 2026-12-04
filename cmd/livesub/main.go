package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	dm "github.com/MatchaCake/bilibili_dm_lib"
	stream "github.com/MatchaCake/bilibili_stream_lib"
	"github.com/christian-lee/livesub/internal/agent"
	"github.com/christian-lee/livesub/internal/auth"
	"github.com/christian-lee/livesub/internal/bot"
	"github.com/christian-lee/livesub/internal/command"
	"github.com/christian-lee/livesub/internal/config"
	"github.com/christian-lee/livesub/internal/controller"
	"github.com/christian-lee/livesub/internal/health"
	"github.com/christian-lee/livesub/internal/streamurl"
	"github.com/christian-lee/livesub/internal/transcript"
	"github.com/christian-lee/livesub/internal/translate"
	"github.com/christian-lee/livesub/internal/web"
)

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})))

	if len(os.Args) < 2 {
		fmt.Println("Usage:")
		fmt.Println("  livesub run [config]     Start monitoring & translating")
		fmt.Println("  livesub translate-test <config> <room name> <text>   Translate one line the way that room would (billed; no Bilibili)")
		fmt.Println("  livesub stream-test [--skip-legacy] [--seconds N] <room_id>   Get the stream URL and read N s of audio (no STT, no danmaku)")
		os.Exit(1)
	}

	switch os.Args[1] {
	case "run":
		cfgPath := "config.yaml"
		if len(os.Args) > 2 {
			cfgPath = os.Args[2]
		}
		if err := run(cfgPath); err != nil {
			if errors.Is(err, context.Canceled) {
				// Graceful shutdown (SIGTERM) — not a failure; exit 0 so
				// systemd doesn't record every stop as 'Failed'.
				return
			}
			slog.Error("run failed", "err", err)
			os.Exit(1)
		}
	case "translate-test":
		if len(os.Args) < 5 {
			fmt.Fprintln(os.Stderr, "usage: livesub translate-test <config> <room name> <text>")
			os.Exit(2)
		}
		if err := translateTest(os.Args[2], os.Args[3], strings.Join(os.Args[4:], " ")); err != nil {
			fmt.Fprintln(os.Stderr, "translate-test:", err)
			os.Exit(1)
		}
	case "stream-test":
		if err := streamTest(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "stream-test:", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n", os.Args[1])
		os.Exit(1)
	}
}

// activeStream tracks a running streamer pipeline.
type activeStream struct {
	cancel context.CancelFunc
	ctrl   *controller.Controller
	name   string
}

func run(cfgPath string) error {
	hotCfg, err := config.NewHotConfig(cfgPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	cfg := hotCfg.Get()
	logSTTSetup(cfg.STT, cfg.Streamers)

	if len(cfg.Streamers) == 0 {
		return fmt.Errorf("no streamers configured")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Graceful shutdown
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		slog.Info("shutting down...")
		cancel()
	}()

	// Init Gemini translator
	translator, err := translate.NewGeminiTranslator(ctx, cfg.Translation.APIKey, cfg.Translation.Model, cfg.Translation.FallbackModels)
	if err != nil {
		return fmt.Errorf("init translator: %w", err)
	}
	trs := newTranslators(translator, hotCfg.Get)
	logTranslateSetup(cfg, trs)
	// Init bot pool from config
	pool := bot.NewPool()
	for _, bc := range cfg.Bots {
		b := bot.NewBilibiliBot(bc.Name, 0, bc.SESSDATA, bc.BiliJCT, bc.UID, bc.DanmakuMax)
		pool.Add(b)
	}

	// Init SQLite auth store
	dbPath := filepath.Join(filepath.Dir(cfgPath), "users.db")
	authStore, err := auth.NewStore(dbPath)
	if err != nil {
		return fmt.Errorf("init auth store: %w", err)
	}
	defer authStore.Close()

	// Ensure admin from config
	if cfg.Web.Auth.Username != "" && cfg.Web.Auth.Password != "" {
		if err := authStore.EnsureAdmin(cfg.Web.Auth.Username, cfg.Web.Auth.Password); err != nil {
			slog.Error("ensure admin failed", "err", err)
		}
	}

	// Dedup guard for login-expired marking: -101 fires on every send attempt
	// (hundreds per stream), but one mark per account per expiry is enough.
	// A successful QR re-scan (valid=1 in DB) clears the mark via syncDBBots.
	var expiredMu sync.Mutex
	expiredMarked := make(map[string]bool)

	// Sync DB accounts to bot pool
	syncDBBots := func() {
		dbAccounts, err := authStore.ListBiliAccounts()
		if err != nil {
			slog.Error("load bili accounts from DB", "err", err)
			return
		}
		for _, a := range dbAccounts {
			if a.Valid {
				expiredMu.Lock()
				delete(expiredMarked, a.Name)
				expiredMu.Unlock()
			}
			if !a.Valid {
				// Disable any live bot for this account: leaving it in the pool
				// keeps sending with a revoked cookie until the next restart.
				if existing := pool.Get(a.Name); existing != nil {
					if bb, ok := existing.(*bot.BilibiliBot); ok {
						bb.UpdateCredentials("", "", 0, 0)
						slog.Info("disabled invalid bot account", "name", a.Name)
					}
				}
				continue
			}
			existing := pool.Get(a.Name)
			if existing != nil {
				if bb, ok := existing.(*bot.BilibiliBot); ok {
					bb.UpdateCredentials(a.SESSDATA, a.BiliJCT, a.UID, a.DanmakuMax)
				}
			} else {
				b := bot.NewBilibiliBot(a.Name, 0, a.SESSDATA, a.BiliJCT, a.UID, a.DanmakuMax)
				pool.Add(b)
			}
		}
		slog.Info("synced DB accounts to bot pool", "total_bots", len(pool.Names()))
	}
	syncDBBots()

	// markLoginExpired flags a dead cookie in the DB (panel shows 已失效) and
	// disables the live bot via syncDBBots. Idempotent per expiry.
	markLoginExpired := func(name string) {
		expiredMu.Lock()
		if expiredMarked[name] {
			expiredMu.Unlock()
			return
		}
		expiredMarked[name] = true
		expiredMu.Unlock()
		// A -101 can be stale: a send that started with the pre-refresh cookie
		// may fail just after confirm/refresh invalidated it. Only mark the
		// account if the cookie currently stored is dead too.
		if accs, err := authStore.ListBiliAccounts(); err == nil {
			for _, a := range accs {
				if a.Name == name && a.Valid {
					if alive, err := auth.CheckSessdataAlive(a.SESSDATA); err == nil && alive {
						slog.Warn("stale -101 ignored: stored cookie is still logged in (likely just refreshed)", "name", name)
						expiredMu.Lock()
						delete(expiredMarked, name)
						expiredMu.Unlock()
						syncDBBots()
						return
					}
				}
			}
		}
		slog.Error("bili account login expired — marked invalid, re-scan QR in admin panel", "name", name)
		if err := authStore.SetBiliAccountValid(name, false); err != nil {
			slog.Error("mark bili account invalid", "name", name, "err", err)
			return
		}
		syncDBBots()
	}

	// Cookie auto-refresh (official web flow, see internal/auth/refresh.go).
	// After the new cookie is verified and stored, OnPersisted hot-swaps it
	// into the bot pool and restarts any danmaku listener that authenticated
	// with this account — before the old cookie is invalidated.
	var restartCmdHandlersFor func(account string) // assigned once command handlers exist
	refresher := auth.NewRefresher(authStore, nil, nil)
	refresher.OnPersisted = func(acc *auth.BiliAccount) {
		syncDBBots()
		if restartCmdHandlersFor != nil {
			restartCmdHandlersFor(acc.Name)
		}
	}
	// refreshAccount is shared by the health check and the admin "立即刷新"
	// button; the refresher serializes them per account.
	refreshAccount := func(rctx context.Context, id int64, force bool) (*auth.RefreshResult, error) {
		name := fmt.Sprintf("ID=%d", id)
		if a, err := authStore.GetBiliAccount(id); err == nil {
			name = a.Name
		}
		res, err := refresher.Refresh(rctx, id, force)
		var rerr *auth.RefreshError
		switch {
		case err == nil && res.Status == auth.RefreshDone:
			slog.Info("bili cookie refreshed", "name", name, "mid", res.MID, "forced", force)
			if res.ConfirmErr != nil {
				slog.Warn("bili cookie refresh: confirm failed (new cookie is live)", "name", name, "step", res.ConfirmErr.Step, "detail", res.ConfirmErr.Detail)
			}
		case err == nil:
			slog.Debug("bili cookie refresh not needed", "name", name)
		case errors.As(err, &rerr) && rerr.LoginInvalid():
			slog.Error("bili cookie refresh: login invalid — re-scan QR in admin panel", "name", name, "detail", rerr.Detail)
			markLoginExpired(name)
		case errors.As(err, &rerr):
			slog.Error("bili cookie refresh FAILED — "+rerr.Human(), "name", name, "step", rerr.Step, "detail", rerr.Detail)
		default:
			slog.Error("bili cookie refresh failed", "name", name, "err", err)
		}
		return res, err
	}

	// Periodic cookie health check: the 2026-08 outage went unnoticed for
	// weeks because nothing ever re-verified stored cookies. Check at startup
	// and every 6h; only an explicit isLogin=false marks an account invalid —
	// network errors are skipped so a flaky connection can't disable bots.
	// A live cookie is then run through the refresh check, which refreshes it
	// only when Bilibili's cookie/info says so.
	checkCookieHealth := func() {
		accounts, err := authStore.ListBiliAccounts()
		if err != nil {
			slog.Error("cookie health check: list accounts", "err", err)
			return
		}
		for _, a := range accounts {
			if !a.Valid {
				continue
			}
			alive, err := auth.CheckSessdataAlive(a.SESSDATA)
			if err != nil {
				slog.Warn("cookie health check skipped (network)", "name", a.Name, "err", err)
				continue
			}
			if !alive {
				_ = authStore.SetBiliRefreshStatus(a.ID, auth.RefreshLoginInvalid, "登录已失效，请在管理面板重新扫码登录该账号",
					time.Now().Format("2006-01-02 15:04:05"))
				markLoginExpired(a.Name)
				continue
			}
			rctx, rcancel := context.WithTimeout(ctx, 90*time.Second)
			refreshAccount(rctx, a.ID, false)
			rcancel()
		}
	}

	// Transcript logger setup
	transcriptDir := filepath.Join(filepath.Dir(cfgPath), "transcripts")

	// Web port
	webPort := cfg.Web.Port
	if webPort == 0 {
		webPort = 8899
	}

	// Active streams map: room_id → activeStream
	var mu sync.Mutex
	active := make(map[int64]*activeStream)
	var streamWg sync.WaitGroup // tracks stream pipeline goroutines for graceful shutdown

	// Web server
	webServer := web.NewServer(pool, webPort, authStore, transcriptDir, cfg, cfgPath)
	// Per-room pipeline health: panel hint + LAN /healthz (Mac alert job).
	pipeHealth := health.New()
	webServer.SetHealth(pipeHealth)

	// Register callbacks
	webServer.OnAccountChange(syncDBBots)
	webServer.SetCookieRefresher(refreshAccount)

	// Danmaku command handlers for streamers with command_uids.
	// Guarded by mu (mutated on hot reload as streamers are added/removed).
	type cmdEntry struct {
		handler *command.Handler
		cancel  context.CancelFunc
		account string // bot whose cookie the danmaku listener authenticated with
	}
	cmdHandlers := make(map[int64]*cmdEntry) // roomID → handler + its cancel

	// getCmdHandler safely fetches a handler for the monitor goroutine.
	getCmdHandler := func(roomID int64) *command.Handler {
		mu.Lock()
		defer mu.Unlock()
		if e, ok := cmdHandlers[roomID]; ok {
			return e.handler
		}
		return nil
	}

	// startCmdHandler creates and starts a danmaku command handler for sc.
	// Caller must hold mu. No-op if one already exists for the room.
	startCmdHandler := func(sc config.StreamerConfig) {
		if len(sc.CommandUIDs) == 0 || sc.RoomID == 0 {
			return
		}
		if _, exists := cmdHandlers[sc.RoomID]; exists {
			return
		}
		// Use 佯攻菲娜 for danmaku listening; fall back to any available bot
		var dmClient *dm.Client
		var account string
		if bb, ok := pool.Get("佯攻菲娜").(*bot.BilibiliBot); ok && bb.Available() {
			dmClient = dm.NewClient(dm.WithCookie(bb.SESSDATA(), bb.BiliJCT()), dm.WithRoomID(sc.RoomID))
			account = bb.Name()
		} else {
			for _, b := range pool.All() {
				if bb, ok := b.(*bot.BilibiliBot); ok && bb.Available() {
					dmClient = dm.NewClient(dm.WithCookie(bb.SESSDATA(), bb.BiliJCT()), dm.WithRoomID(sc.RoomID))
					account = bb.Name()
					break
				}
			}
		}
		if dmClient == nil {
			slog.Warn("no bot available for command handler", "room", sc.RoomID)
			return
		}
		hctx, hcancel := context.WithCancel(ctx)
		h := command.New(sc.RoomID, sc.CommandUIDs, dmClient, command.WithPool(pool))
		// Reconnect an already-live streamer's controller to the new handler.
		if as, ok := active[sc.RoomID]; ok && as.ctrl != nil {
			h.SetController(as.ctrl)
		}
		cmdHandlers[sc.RoomID] = &cmdEntry{handler: h, cancel: hcancel, account: account}
		go func(roomID int64, client *dm.Client, handler *command.Handler) {
			go handler.Run(hctx)
			if err := client.Start(hctx); err != nil && hctx.Err() == nil {
				slog.Error("command dm client failed", "room", roomID, "err", err)
			}
		}(sc.RoomID, dmClient, h)
		slog.Info("command handler started", "room", sc.RoomID, "uids", len(sc.CommandUIDs))
	}

	// stopCmdHandler tears down the handler for a room. Caller must hold mu.
	stopCmdHandler := func(roomID int64) {
		if e, ok := cmdHandlers[roomID]; ok {
			e.cancel()
			delete(cmdHandlers, roomID)
			slog.Info("command handler stopped", "room", roomID)
		}
	}

	mu.Lock()
	for _, sc := range cfg.Streamers {
		startCmdHandler(sc)
	}
	mu.Unlock()

	// The danmaku websocket captures its cookie at connect time (and reuses it
	// on reconnect), so a refreshed account's listeners are restarted.
	restartCmdHandlersFor = func(account string) {
		mu.Lock()
		defer mu.Unlock()
		cur := hotCfg.Get()
		for rid, e := range cmdHandlers {
			if e.account != account {
				continue
			}
			sc := cur.FindStreamerByRoom(rid)
			stopCmdHandler(rid)
			if sc != nil {
				startCmdHandler(*sc)
			}
			slog.Info("command handler restarted with refreshed cookie", "room", rid, "account", account)
		}
	}

	go func() {
		checkCookieHealth()
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				checkCookieHealth()
			}
		}
	}()

	// Monitor live status for all streamers (created early for hot reload access)
	mon := stream.NewMonitor(stream.WithMonitorInterval(30 * time.Second))

	// Hot reload
	hotCfg.OnReload(func(newCfg *config.Config) {
		if newCfg.Web.Auth.Username != "" && newCfg.Web.Auth.Password != "" {
			if err := authStore.EnsureAdmin(newCfg.Web.Auth.Username, newCfg.Web.Auth.Password); err != nil {
				slog.Error("ensure admin on reload", "err", err)
			}
		}
		syncDBBots()
		// Update server config pointer
		webServer.UpdateConfig(newCfg)

		// Stop pipelines for streamers removed by a direct file edit —
		// mirrors OnStreamerChange (web UI path); without this the removed
		// streamer keeps translating until the process exits.
		newRoomSet := make(map[int64]bool)
		for _, rid := range newCfg.RoomIDs() {
			newRoomSet[rid] = true
		}
		mu.Lock()
		for rid, as := range active {
			if !newRoomSet[rid] {
				slog.Info("stopping streamer removed from config", "room", rid, "name", as.name)
				as.cancel()
				delete(active, rid)
			}
		}
		// Reconcile command handlers with the new config: start newly-eligible
		// streamers, stop removed ones, refresh whitelists on the rest.
		desired := make(map[int64]config.StreamerConfig)
		for _, sc := range newCfg.Streamers {
			if len(sc.CommandUIDs) > 0 && sc.RoomID != 0 {
				desired[sc.RoomID] = sc
			}
		}
		for rid := range cmdHandlers {
			if _, ok := desired[rid]; !ok {
				stopCmdHandler(rid)
			}
		}
		for rid, sc := range desired {
			if e, ok := cmdHandlers[rid]; ok {
				e.handler.UpdateUIDs(sc.CommandUIDs)
			} else {
				startCmdHandler(sc)
			}
		}
		mu.Unlock()

		// Add new rooms to monitor
		for _, rid := range newCfg.RoomIDs() {
			mon.AddRoom(rid)
		}
		slog.Info("hot reload: server config + monitor rooms + command handlers updated")
	})
	hotCfg.Watch()

	roomIDs := cfg.RoomIDs()
	monEvents, err := mon.Watch(ctx, roomIDs)
	if err != nil {
		return fmt.Errorf("start monitor: %w", err)
	}

	// Register streamer change callback — resync monitor rooms
	webServer.OnStreamerChange(func() {
		newCfg := hotCfg.Get()
		mu.Lock()

		// Find rooms that were removed
		newRoomSet := make(map[int64]bool)
		for _, rid := range newCfg.RoomIDs() {
			newRoomSet[rid] = true
		}
		for rid, as := range active {
			if !newRoomSet[rid] {
				slog.Info("stopping removed streamer", "room", rid, "name", as.name)
				as.cancel()
				delete(active, rid)
			}
		}

		// Reconcile command handlers (same as the file-reload path).
		desired := make(map[int64]config.StreamerConfig)
		for _, sc := range newCfg.Streamers {
			if len(sc.CommandUIDs) > 0 && sc.RoomID != 0 {
				desired[sc.RoomID] = sc
			}
		}
		for rid := range cmdHandlers {
			if _, ok := desired[rid]; !ok {
				stopCmdHandler(rid)
			}
		}
		for rid, sc := range desired {
			if e, ok := cmdHandlers[rid]; ok {
				e.handler.UpdateUIDs(sc.CommandUIDs)
			} else {
				startCmdHandler(sc)
			}
		}

		mu.Unlock()

		// Sync monitor rooms
		for _, s := range newCfg.Streamers {
			if s.RoomID != 0 {
				mon.AddRoom(s.RoomID)
			}
		}
	})

	webServer.Start()

	// Process monitor events for all streamers
	go func() {
		for ev := range monEvents {
			mu.Lock()
			currentCfg := hotCfg.Get()
			sc := currentCfg.FindStreamerByRoom(ev.RoomID)
			if sc == nil {
				// Streamer removed from config (file edit / web UI) while its
				// pipeline is running: still honor offline events, otherwise the
				// pipeline becomes an unstoppable orphan.
				if as, ok := active[ev.RoomID]; ok && !ev.Live {
					slog.Info("room removed from config went offline, stopping orphan", "name", as.name, "room", ev.RoomID)
					as.cancel()
					delete(active, ev.RoomID)
				}
				mu.Unlock()
				slog.Warn("monitor event for unknown room", "room", ev.RoomID)
				continue
			}

			streamerName := sc.Name
			webServer.SetLive(streamerName, ev.Live)

			if ev.Live {
				if active[ev.RoomID] != nil {
					mu.Unlock()
					continue
				}
				pipeHealth.Live(ev.RoomID, sc.Name)

				slog.Info("room went live, starting pipeline",
					"name", sc.Name,
					"room", ev.RoomID,
					"title", ev.Title,
				)

				streamCtx, streamCancel := context.WithCancel(ctx)
				streamerCfg := *sc // copy
				active[ev.RoomID] = &activeStream{
					cancel: streamCancel,
					name:   sc.Name,
				}
				mu.Unlock()

				streamWg.Add(1)
				go func(sc config.StreamerConfig) {
					defer streamWg.Done()
					// Create transcript logger for this session
					tlog, err := transcript.NewLogger(transcriptDir, sc.RoomID, sc.Name)
					if err != nil {
						slog.Warn("transcript logger failed, continuing without", "err", err)
					} else {
						defer tlog.Close()
						slog.Info("transcript logging", "path", tlog.Path())
					}

					// Create controller for this streamer
					ctrl := controller.New(pool, sc.Outputs, tlog, sc.RoomID)
					webServer.SetController(sc.Name, ctrl) // sync pause state BEFORE start
					ctrl.OnChange(func() { webServer.BroadcastStatus() })
					ctrl.OnLoginExpired(markLoginExpired)
					ctrl.Start(streamCtx)

					mu.Lock()
					if as, ok := active[sc.RoomID]; ok {
						as.ctrl = ctrl
					}
					mu.Unlock()

					// Link command handler to this controller
					if ch := getCmdHandler(sc.RoomID); ch != nil {
						ch.SetController(ctrl)
					}

					// Create and run agent
					a := agent.New(sc, trs.forRoom(sc), ctrl)
					a.WithHealth(pipeHealth).WithStreamCookies(streamCookies(pool, sc))
					stc := hotCfg.Get().STT
					switch p := sc.PrimaryProvider(stc); p {
					case "google":
						if sc.STTProvider != "" {
							slog.Info("STT provider pinned for this room", "name", sc.Name, "provider", p)
						}
					case "deepseek":
						// A broken DeepSeek setup must not cost the stream its
						// subtitles: say so loudly and stay on Google.
						if key, err := stc.DeepSeek.ResolveKey(); err != nil {
							slog.Error("stt.provider is deepseek but its API key is unavailable; using Google", "name", sc.Name, "err", err)
						} else {
							a.UseDeepSeek(stc.DeepSeek, key)
							// DeepSeek down (no balance, key refused, failing) →
							// Google first, the Apple backup only if Google is down too.
							if ok, why := googleUsable(stc); ok && stc.DeepSeek.UseGoogleFallback() {
								a.WithGoogleSecondary(nil)
							} else if !ok {
								slog.Warn("STT: Google cannot stand in for DeepSeek, DeepSeek failures go straight to the backup",
									"name", sc.Name, "why", why)
							}
							a.WithFillerFilter(controller.NewFillerFilter(stc.FillerFilter))
						}
					default:
						slog.Error("unknown stt.provider; using Google", "name", sc.Name, "provider", sc.PrimaryProvider(stc))
					}
					if fb := hotCfg.Get().STT.Fallback; fb.Active() {
						if secret, err := fb.ResolveSecret(); err != nil {
							slog.Error("STT backup disabled: cannot read its secret", "name", sc.Name, "err", err)
						} else {
							a.WithFallback(fb, secret)
						}
					} else if fb.Enabled {
						slog.Error("STT backup enabled but incomplete (needs provider apple, url, secret or secret_file); running Google only", "name", sc.Name)
					}
					if err := a.Run(streamCtx); err != nil {
						slog.Error("stream ended", "name", sc.Name, "err", err)
					}

					ctrl.Stop()
					streamCancel()

					// Only tear down shared state if it still belongs to THIS
					// pipeline. On off→on flapping, a newer pipeline may already
					// own active[room]/the web+command controllers; clobbering them
					// would leak the new pipeline (unstoppable) and double-send.
					mu.Lock()
					if as, ok := active[sc.RoomID]; ok && as.ctrl == ctrl {
						delete(active, sc.RoomID)
						mu.Unlock()
						webServer.SetController(sc.Name, nil)
						if ch := getCmdHandler(sc.RoomID); ch != nil {
							ch.SetController(nil)
						}
					} else {
						mu.Unlock()
					}
				}(streamerCfg)
			} else {
				pipeHealth.Offline(ev.RoomID)
				if as, ok := active[ev.RoomID]; ok {
					slog.Info("room went offline, stopping", "name", as.name, "room", ev.RoomID)
					as.cancel()
					delete(active, ev.RoomID)
				}
				mu.Unlock()
			}
		}
	}()

	webURL := fmt.Sprintf("http://localhost:%d", webPort)
	streamerNames := make([]string, len(cfg.Streamers))
	for i, s := range cfg.Streamers {
		streamerNames[i] = s.Name
	}
	slog.Info("livesub started",
		"streamers", streamerNames,
		"rooms", roomIDs,
		"bots", len(pool.Names()),
		"web", webURL,
	)

	openBrowser(webURL)

	<-ctx.Done()

	// Graceful drain: give pipelines a bounded window to finish their teardown
	// (controller flush, transcript Close). Exiting immediately loses the tail
	// of every transcript on each restart/deploy.
	drained := make(chan struct{})
	go func() {
		streamWg.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(10 * time.Second):
		slog.Warn("shutdown drain timed out, exiting anyway")
	}
	return ctx.Err()
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}

// logSTTSetup says at startup which recognizers new streams will use, so a deploy
// can be checked without waiting for a room to go live. (Each stream reads the
// then-current config again when it starts.) Never logs the key itself.
func logSTTSetup(c config.STTConfig, streamers []config.StreamerConfig) {
	primary := c.PrimaryProvider()
	attrs := []any{"primary", primary, "backup_enabled", c.Fallback.Active()}
	var chain []string
	if primary == "deepseek" {
		if _, err := c.DeepSeek.ResolveKey(); err != nil {
			slog.Error("STT setup: deepseek API key unavailable, streams will use Google", "err", err)
			attrs = append(attrs, "effective", "google")
		} else {
			attrs = append(attrs, "effective", "deepseek", "key", "ok", "filler_filter", c.FillerFilter.On())
			chain = append(chain, "deepseek")
			switch ok, why := googleUsable(c); {
			case !ok:
				attrs = append(attrs, "google_secondary", false, "google_secondary_why", why)
			case !c.DeepSeek.UseGoogleFallback():
				attrs = append(attrs, "google_secondary", false, "google_secondary_why", "google_fallback: false")
			default:
				attrs = append(attrs, "google_secondary", true)
				chain = append(chain, "google")
			}
		}
	}
	if len(chain) == 0 {
		chain = append(chain, "google")
	}
	if c.Fallback.Active() {
		chain = append(chain, "apple")
	}
	attrs = append(attrs, "chain", strings.Join(chain, " > "))
	for _, s := range streamers {
		if s.STTProvider != "" {
			attrs = append(attrs, "room_"+s.Name, s.PrimaryProvider(c))
		}
	}
	slog.Info("STT setup", attrs...)
}

// googleUsable reports whether Google STT can be used: its credentials file is
// configured (stt.credentials or $GOOGLE_APPLICATION_CREDENTIALS) and readable.
func googleUsable(c config.STTConfig) (bool, string) {
	path := os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")
	if path == "" {
		path = c.Credentials
	}
	if path == "" {
		return false, "no Google credentials configured"
	}
	f, err := os.Open(path)
	if err != nil {
		return false, "Google credentials unreadable: " + err.Error()
	}
	f.Close()
	return true, ""
}

// streamCookies returns the logged-in accounts of sc's outputs (in config
// order, usable ones only) for the stream-URL lookup's last step. Read on every
// lookup, so a refreshed or expired cookie is picked up; the cookie is only put
// in the request header (never logged).
func streamCookies(pool *bot.Pool, sc config.StreamerConfig) func() []streamurl.Cookie {
	return func() []streamurl.Cookie {
		var out []streamurl.Cookie
		seen := map[string]bool{}
		for _, o := range sc.Outputs {
			for _, name := range o.AccountPool() {
				if seen[name] {
					continue
				}
				seen[name] = true
				bb, ok := pool.Get(name).(*bot.BilibiliBot)
				if !ok || bb == nil || !bb.Available() {
					continue
				}
				if sd := bb.SESSDATA(); sd != "" {
					out = append(out, streamurl.Cookie{Account: name, SESSDATA: sd})
				}
			}
		}
		return out
	}
}
