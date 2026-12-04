package web

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	qrcode "github.com/skip2/go-qrcode"

	"github.com/christian-lee/livesub/internal/auth"
	"github.com/christian-lee/livesub/internal/bot"
	"github.com/christian-lee/livesub/internal/config"
	"github.com/christian-lee/livesub/internal/controller"
	"github.com/christian-lee/livesub/internal/health"
	"github.com/christian-lee/livesub/internal/transcript"
)

// StreamerState tracks per-streamer state for the web UI.
type StreamerState struct {
	RoomID  int64                    `json:"room_id"`
	Name    string                   `json:"name"`
	Live    bool                     `json:"live"`
	Outputs []controller.OutputState `json:"outputs"`
	// Pipeline: set while a live room has no running audio pipeline (why, since when).
	Pipeline *health.Room `json:"pipeline,omitempty"`
}

// StatusResponse is the /api/status response.
type StatusResponse struct {
	Streamers []StreamerState `json:"streamers"`
	BotNames  []string        `json:"bot_names"`
}

// streamerRuntime tracks runtime state for a single streamer.
type streamerRuntime struct {
	live   bool
	ctrl   *controller.Controller
	paused map[string]bool // output name → paused (persists across streams)
}

type controllerSync struct {
	ctrl    *controller.Controller
	outputs []config.OutputConfig
	paused  map[string]bool
}

// Server serves the control panel with SQLite-based authentication
type Server struct {
	pool             *bot.Pool
	port             int
	store            *auth.Store
	cfg              *config.Config
	cfgPath          string
	sessions         sync.Map // token → *auth.Session
	onAccountChange  func()
	onStreamerChange func()
	cookieRefresh    func(ctx context.Context, id int64, force bool) (*auth.RefreshResult, error)
	transcriptDir    string

	mu        sync.RWMutex
	streamers map[string]*streamerRuntime // streamer name → runtime state
	health    *health.Tracker             // pipeline health per room (nil = none)

	// WebSocket clients for live status push
	wsMu      sync.Mutex
	// wsConns maps each connection to its room filter: nil = admin (sees all),
	// otherwise only streamers whose room is in the set are pushed.
	wsConns   map[*websocket.Conn]map[int64]bool
	wsBroadch chan struct{} // coalesce rapid broadcasts

	loginMu    sync.Mutex
	loginFails map[string]*loginFailState // client IP → failure state
}

func NewServer(pool *bot.Pool, port int, store *auth.Store, transcriptDir string, cfg *config.Config, cfgPath string) *Server {
	s := &Server{
		pool:          pool,
		port:          port,
		store:         store,
		cfg:           cfg,
		cfgPath:       cfgPath,
		transcriptDir: transcriptDir,
		streamers:     make(map[string]*streamerRuntime),
		wsConns:       make(map[*websocket.Conn]map[int64]bool),
		wsBroadch:     make(chan struct{}, 1),
		loginFails:    make(map[string]*loginFailState),
	}
	// Load persisted sessions
	s.store.CleanExpiredSessions()
	if saved, err := s.store.LoadSessions(); err == nil {
		for token, sess := range saved {
			s.sessions.Store(token, sess)
		}
		if len(saved) > 0 {
			slog.Info("restored sessions", "count", len(saved))
		}
	}
	s.syncRuntimesLocked(cfg)
	return s
}

// SetCookieRefresher wires the "立即刷新" admin action to the cookie refresher
// (the same path the periodic health check uses, so they share its per-account lock).
func (s *Server) SetCookieRefresher(fn func(ctx context.Context, id int64, force bool) (*auth.RefreshResult, error)) {
	s.cookieRefresh = fn
}

// OnAccountChange registers a callback when bilibili accounts change.
func (s *Server) OnAccountChange(fn func()) {
	s.onAccountChange = fn
}

// UpdateConfig replaces the server's config pointer (called on hot reload).
func (s *Server) UpdateConfig(cfg *config.Config) {
	s.mu.Lock()
	s.cfg = cfg
	syncs := s.syncRuntimesLocked(cfg)
	s.mu.Unlock()

	applyControllerSyncs(syncs)
	s.BroadcastStatus()
}

// OnStreamerChange registers a callback when streamer config changes.
func (s *Server) OnStreamerChange(fn func()) {
	s.onStreamerChange = fn
}

// SetController sets the active controller for a streamer.
func (s *Server) SetController(streamerName string, ctrl *controller.Controller) {
	s.mu.Lock()
	rt := s.getOrCreateRuntime(streamerName)
	rt.ctrl = ctrl
	if ctrl != nil {
		for name, paused := range rt.paused {
			ctrl.SetPaused(name, paused)
		}
	}
	s.mu.Unlock()
	s.BroadcastStatus()
}

// SetLive updates live status for a streamer.
// When going live, auto_start outputs are unpaused for the new session.
func (s *Server) SetLive(streamerName string, live bool) {
	s.mu.Lock()
	rt := s.getOrCreateRuntime(streamerName)
	rt.live = live

	if live {
		// Reset pause state for auto_start outputs (new stream session)
		for _, sc := range s.cfg.Streamers {
			if sc.Name == streamerName {
				for _, o := range sc.Outputs {
					if o.AutoStart {
						rt.paused[o.Name] = false
						if rt.ctrl != nil {
							rt.ctrl.SetPaused(o.Name, false)
						}
					}
				}
				break
			}
		}
	}
	s.mu.Unlock()
	s.BroadcastStatus()
}

// allAccountNames merges pool bot names with DB account names (deduped).
func (s *Server) allAccountNames() []string {
	names := s.pool.Names()
	dbAccounts, err := s.store.ListBiliAccountSummaries()
	if err != nil {
		return names
	}
	seen := make(map[string]bool, len(names))
	for _, n := range names {
		seen[n] = true
	}
	for _, a := range dbAccounts {
		if !seen[a.Name] {
			names = append(names, a.Name)
		}
	}
	return names
}

// findOutput returns a pointer to the named output config. Caller must hold s.mu.
func (s *Server) findOutput(streamerName, outputName string) *config.OutputConfig {
	for i := range s.cfg.Streamers {
		if s.cfg.Streamers[i].Name == streamerName {
			for j := range s.cfg.Streamers[i].Outputs {
				if s.cfg.Streamers[i].Outputs[j].Name == outputName {
					return &s.cfg.Streamers[i].Outputs[j]
				}
			}
		}
	}
	return nil
}

func (s *Server) getOrCreateRuntime(name string) *streamerRuntime {
	rt, ok := s.streamers[name]
	if !ok {
		rt = &streamerRuntime{paused: make(map[string]bool)}
		s.streamers[name] = rt
	}
	return rt
}

func (s *Server) syncRuntimesLocked(cfg *config.Config) []controllerSync {
	next := make(map[string]*streamerRuntime, len(cfg.Streamers))
	syncs := make([]controllerSync, 0, len(cfg.Streamers))

	for _, sc := range cfg.Streamers {
		rt, ok := s.streamers[sc.Name]
		if !ok {
			rt = &streamerRuntime{}
		}
		rt.paused = syncPausedOutputs(rt.paused, sc.Outputs)
		next[sc.Name] = rt

		if rt.ctrl != nil {
			syncs = append(syncs, controllerSync{
				ctrl:    rt.ctrl,
				outputs: copyOutputs(sc.Outputs),
				paused:  copyPaused(rt.paused),
			})
		}
	}

	s.streamers = next
	return syncs
}

func syncPausedOutputs(existing map[string]bool, outputs []config.OutputConfig) map[string]bool {
	paused := make(map[string]bool, len(outputs))
	for _, o := range outputs {
		if existing != nil {
			if v, ok := existing[o.Name]; ok {
				paused[o.Name] = v
				continue
			}
		}
		paused[o.Name] = !o.AutoStart
	}
	return paused
}

func copyOutputs(outputs []config.OutputConfig) []config.OutputConfig {
	return append([]config.OutputConfig(nil), outputs...)
}

func copyPaused(paused map[string]bool) map[string]bool {
	out := make(map[string]bool, len(paused))
	for name, state := range paused {
		out[name] = state
	}
	return out
}

func applyControllerSyncs(syncs []controllerSync) {
	for _, sync := range syncs {
		sync.ctrl.SyncOutputs(sync.outputs)
		for name, paused := range sync.paused {
			sync.ctrl.SetPaused(name, paused)
		}
	}
}

func (s *Server) Start() {
	go s.runWSBroadcast()
	mux := http.NewServeMux()

	// Public
	mux.HandleFunc("/healthz", s.handleHealthz) // LAN only, no login (health.go)
	mux.HandleFunc("/login", s.handleLoginPage)
	mux.HandleFunc("/api/login", s.handleLogin)
	mux.HandleFunc("/api/logout", postOnly(s.handleLogout))

	// Authenticated
	mux.HandleFunc("/", s.requireAuth(s.handleIndex))
	mux.HandleFunc("/api/status", s.requireAuth(s.handleStatus))
	mux.HandleFunc("/ws/status", s.requireAuth(s.handleWS))
	// State-changing endpoints are POST-only: SameSite=Lax cookies ARE sent on
	// top-level GET navigation, so GET here would be CSRF-able (any web page
	// could pause translation / skip messages via a link).
	mux.HandleFunc("/api/toggle", s.requireAuth(postOnly(s.handleToggle)))
	mux.HandleFunc("/api/toggle-seq", s.requireAuth(postOnly(s.handleToggleSeq)))
	mux.HandleFunc("/api/toggle-autostart", s.requireAuth(postOnly(s.handleToggleAutoStart)))
	mux.HandleFunc("/api/skip", s.requireAuth(postOnly(s.handleSkip)))
	mux.HandleFunc("/api/me", s.requireAuth(s.handleMe))
	mux.HandleFunc("/api/transcripts", s.requireAuth(s.handleTranscripts))
	mux.HandleFunc("/api/transcripts/download", s.requireAuth(s.handleTranscriptDownload))
	mux.HandleFunc("/api/my/streamer-outputs", s.requireAuth(s.handleMyStreamerOutputs))
	mux.HandleFunc("/api/my/accounts", s.requireAuth(s.handleMyAccounts))
	// /settings removed — merged into /admin

	// Admin only
	mux.HandleFunc("/admin", s.requireAdmin(s.handleAdminPage))
	mux.HandleFunc("/api/admin/users", s.requireAdmin(s.handleAdminUsers))
	mux.HandleFunc("/api/admin/user", s.requireAdmin(s.handleAdminUser))
	mux.HandleFunc("/api/admin/all-accounts", s.requireAdmin(s.handleAdminAllAccounts))
	mux.HandleFunc("/api/admin/audit", s.requireAdmin(s.handleAdminAudit))
	mux.HandleFunc("/api/admin/bili-accounts", s.requireAdmin(s.handleBiliAccounts))
	mux.HandleFunc("/api/admin/bili-account", s.requireAdmin(s.handleBiliAccount))
	mux.HandleFunc("/api/admin/bili-account/refresh", s.requireAdmin(postOnly(s.handleBiliAccountRefresh)))
	mux.HandleFunc("/api/admin/bili-qr/generate", s.requireAdmin(s.handleBiliQRGenerate))
	mux.HandleFunc("/api/admin/bili-qr/image", s.requireAdmin(s.handleBiliQRImage))
	mux.HandleFunc("/api/admin/bili-qr/poll", s.requireAdmin(s.handleBiliQRPoll))
	mux.HandleFunc("/api/admin/streamers", s.requireAdmin(s.handleAdminStreamers))
	mux.HandleFunc("/api/admin/streamer-outputs", s.requireAdmin(s.handleAdminStreamerOutputs))

	addr := fmt.Sprintf(":%d", s.port)
	slog.Info("web control panel started", "addr", addr)
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if err := srv.ListenAndServe(); err != nil {
			slog.Error("web server error", "err", err)
		}
	}()

	// Periodic session cleanup: expired tokens otherwise accumulate in memory
	// and in the DB for the lifetime of a months-long process.
	go func() {
		for range time.Tick(1 * time.Hour) {
			s.store.CleanExpiredSessions()
			now := time.Now()
			s.sessions.Range(func(k, v any) bool {
				if sess, ok := v.(*auth.Session); ok && now.After(sess.Expiry) {
					s.sessions.Delete(k)
				}
				return true
			})
		}
	}()
}

// postOnly rejects non-POST requests (CSRF hardening for state-changing GETs).
func postOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		next(w, r)
	}
}

func (s *Server) generateToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("crypto/rand: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func (s *Server) getSession(r *http.Request) *auth.Session {
	cookie, err := r.Cookie("livesub_token")
	if err != nil {
		return nil
	}
	val, ok := s.sessions.Load(cookie.Value)
	if !ok {
		return nil
	}
	sess := val.(*auth.Session)
	if time.Now().After(sess.Expiry) {
		s.sessions.Delete(cookie.Value)
		s.store.DeleteSession(cookie.Value)
		return nil
	}
	return sess
}

func (s *Server) getUser(r *http.Request) *auth.User {
	sess := s.getSession(r)
	if sess == nil {
		return nil
	}
	u, _ := s.store.GetUser(sess.UserID)
	return u
}

func (s *Server) streamerRoomID(streamerName string) (int64, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, sc := range s.cfg.Streamers {
		if sc.Name == streamerName {
			return sc.RoomID, true
		}
	}
	return 0, false
}

func (s *Server) canAccessStreamer(u *auth.User, streamerName string) bool {
	if u == nil {
		return false
	}
	if u.IsAdmin {
		return true
	}

	roomID, ok := s.streamerRoomID(streamerName)
	if !ok {
		return false
	}

	rooms, err := s.store.GetUserRooms(u.ID)
	if err != nil {
		return false
	}
	for _, rid := range rooms {
		if rid == roomID {
			return true
		}
	}
	return false
}

func (s *Server) requireStreamerAccess(w http.ResponseWriter, r *http.Request, streamerName string) *auth.User {
	u := s.getUser(r)
	if u == nil {
		http.Error(w, `{"error":"unauthorized"}`, 401)
		return nil
	}
	if !s.canAccessStreamer(u, streamerName) {
		http.Error(w, `{"error":"forbidden"}`, 403)
		return nil
	}
	return u
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.getSession(r) == nil {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				http.Error(w, `{"error":"unauthorized"}`, 401)
				return
			}
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		next(w, r)
	}
}

func (s *Server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u := s.getUser(r)
		if u == nil {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		if !u.IsAdmin {
			http.Error(w, `{"error":"forbidden"}`, 403)
			return
		}
		next(w, r)
	}
}

// --- Auth handlers ---

// loginFailState tracks failed logins per client IP for lockout.
type loginFailState struct {
	count int
	until time.Time
}

const (
	loginMaxFails = 5
	loginLockout  = 15 * time.Minute
)

// clientIP returns the direct peer address. X-Forwarded-For is deliberately
// ignored — the server listens without a reverse proxy, so that header is
// attacker-controlled and would let anyone spoof audit-log IPs / evade lockout.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *Server) loginLocked(ip string) bool {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	st, ok := s.loginFails[ip]
	if !ok {
		return false
	}
	if st.count >= loginMaxFails && time.Now().Before(st.until) {
		return true
	}
	if time.Now().After(st.until) && st.count >= loginMaxFails {
		delete(s.loginFails, ip) // lockout expired
	}
	return false
}

func (s *Server) recordLoginResult(ip string, ok bool) {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	if ok {
		delete(s.loginFails, ip)
		return
	}
	st := s.loginFails[ip]
	if st == nil {
		st = &loginFailState{}
		s.loginFails[ip] = st
	}
	st.count++
	if st.count >= loginMaxFails {
		st.until = time.Now().Add(loginLockout)
	}
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "method not allowed", 405)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, `{"error":"bad request"}`, 400)
		return
	}
	username := r.FormValue("username")
	password := r.FormValue("password")

	ip := clientIP(r)
	if s.loginLocked(ip) {
		jsonError(w, "尝试次数过多，请 15 分钟后再试", 429)
		return
	}

	u, err := s.store.Authenticate(username, password)
	if err != nil || u == nil {
		s.recordLoginResult(ip, false)
		jsonError(w, "用户名或密码错误", 401)
		return
	}
	s.recordLoginResult(ip, true)

	token, err := s.generateToken()
	if err != nil {
		http.Error(w, `{"error":"internal error"}`, 500)
		slog.Error("generate session token", "err", err)
		return
	}
	expiry := time.Now().Add(7 * 24 * time.Hour)
	s.sessions.Store(token, &auth.Session{UserID: u.ID, Expiry: expiry})
	if err := s.store.SaveSession(token, u.ID, expiry); err != nil {
		slog.Error("persist session failed (session lost on restart)", "err", err)
	}

	http.SetCookie(w, &http.Cookie{
		Name:     "livesub_token",
		Value:    token,
		Path:     "/",
		MaxAge:   604800, // 7 days
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})

	s.store.Log(u.ID, u.Username, "登录", "", ip)
	slog.Info("user logged in", "username", username, "admin", u.IsAdmin, "ip", r.RemoteAddr)
	jsonOK(w, map[string]any{"ok": true, "is_admin": u.IsAdmin})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie("livesub_token")
	if err == nil {
		s.sessions.Delete(cookie.Value)
		s.store.DeleteSession(cookie.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: "livesub_token", Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/login", http.StatusFound)
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	u := s.getUser(r)
	if u == nil {
		http.Error(w, `{"error":"unauthorized"}`, 401)
		return
	}
	jsonOK(w, u)
}

// streamerStates builds the current state for all streamers, optionally filtering by room.
// Caller must hold s.mu.RLock.
func (s *Server) streamerStates(filterRooms map[int64]bool) []StreamerState {
	var states []StreamerState
	for _, sc := range s.cfg.Streamers {
		if filterRooms != nil && !filterRooms[sc.RoomID] {
			continue
		}
		state := StreamerState{RoomID: sc.RoomID, Name: sc.Name}
		rt := s.streamers[sc.Name]
		if rt != nil {
			state.Live = rt.live
			if rt.live {
				state.Pipeline = s.pipelineView(sc.RoomID)
			}
			if rt.ctrl != nil {
				state.Outputs = rt.ctrl.OutputStates()
			}
		}
		if state.Outputs == nil {
			state.Outputs = make([]controller.OutputState, len(sc.Outputs))
			for i, o := range sc.Outputs {
				paused := false
				if rt != nil {
					paused = rt.paused[o.Name]
				}
				// Same account health the live controller reports, so a dead
				// output is visible before the stream starts, not after.
				usable, dead := controller.AccountHealth(s.pool, o.AccountPool())
				state.Outputs[i] = controller.OutputState{
					Name:       o.Name,
					Platform:   o.Platform,
					TargetLang: o.TargetLang,
					BotName:    o.Account,
					BotNames:   o.AccountPool(),
					Paused:     paused,
					ShowSeq:    o.ShowSeq,
					AutoStart:  o.AutoStart,
					UsableBots: usable,
					DeadBots:   dead,
					NoAccounts: len(usable) == 0,
				}
			}
		}
		states = append(states, state)
	}
	if states == nil {
		states = []StreamerState{}
	}
	return states
}

// --- Status handler (multi-streamer) ---

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	u := s.getUser(r)
	if u == nil {
		http.Error(w, `{"error":"unauthorized"}`, 401)
		return
	}

	// Get user's assigned rooms for filtering
	var userRooms map[int64]bool
	if !u.IsAdmin {
		rooms, _ := s.store.GetUserRooms(u.ID)
		userRooms = make(map[int64]bool, len(rooms))
		for _, rid := range rooms {
			userRooms[rid] = true
		}
	}

	s.mu.RLock()
	streamers := s.streamerStates(userRooms)
	s.mu.RUnlock()

	jsonOK(w, StatusResponse{
		Streamers: streamers,
		BotNames:  s.pool.Names(),
	})
}

func (s *Server) handleToggle(w http.ResponseWriter, r *http.Request) {
	streamerName := r.URL.Query().Get("streamer")
	outputName := r.URL.Query().Get("output")
	if streamerName == "" || outputName == "" {
		http.Error(w, `{"error":"streamer and output name required"}`, 400)
		return
	}
	u := s.requireStreamerAccess(w, r, streamerName)
	if u == nil {
		return
	}

	s.mu.Lock()
	rt := s.getOrCreateRuntime(streamerName)
	rt.paused[outputName] = !rt.paused[outputName]
	paused := rt.paused[outputName]
	ctrl := rt.ctrl
	s.mu.Unlock()

	if ctrl != nil {
		ctrl.SetPaused(outputName, paused)
	}
	if paused {
		s.audit(r, "暂停翻译", fmt.Sprintf("%s / %s", streamerName, outputName))
	} else {
		s.audit(r, "恢复翻译", fmt.Sprintf("%s / %s", streamerName, outputName))
	}
	s.BroadcastStatus()
	slog.Info("output toggled", "streamer", streamerName, "output", outputName, "paused", paused, "user", u.Username)
	jsonOK(w, map[string]any{"streamer": streamerName, "output": outputName, "paused": paused})
}

func (s *Server) handleToggleSeq(w http.ResponseWriter, r *http.Request) {
	s.toggleOutputBool(w, r, "show_seq",
		func(o *config.OutputConfig) *bool { return &o.ShowSeq },
		func(ctrl *controller.Controller, name string, val bool) { ctrl.SetShowSeq(name, val) },
	)
}

func (s *Server) handleToggleAutoStart(w http.ResponseWriter, r *http.Request) {
	s.toggleOutputBool(w, r, "auto_start",
		func(o *config.OutputConfig) *bool { return &o.AutoStart },
		func(ctrl *controller.Controller, name string, val bool) { ctrl.SetAutoStart(name, val) },
	)
}

// toggleOutputBool is a generic toggle for a bool field on an output config.
func (s *Server) toggleOutputBool(w http.ResponseWriter, r *http.Request, fieldName string,
	getField func(*config.OutputConfig) *bool,
	syncCtrl func(*controller.Controller, string, bool),
) {
	streamerName := r.URL.Query().Get("streamer")
	outputName := r.URL.Query().Get("output")
	if streamerName == "" || outputName == "" {
		http.Error(w, `{"error":"streamer and output name required"}`, 400)
		return
	}
	if s.requireStreamerAccess(w, r, streamerName) == nil {
		return
	}

	s.mu.Lock()
	o := s.findOutput(streamerName, outputName)
	if o == nil {
		s.mu.Unlock()
		http.Error(w, `{"error":"not found"}`, 404)
		return
	}
	field := getField(o)
	*field = !*field
	newVal := *field
	// Snapshot ctrl under the lock — rt.ctrl is written by SetController (with
	// lock held), reading it after Unlock is a data race.
	var ctrl *controller.Controller
	if rt := s.streamers[streamerName]; rt != nil {
		ctrl = rt.ctrl
	}
	if err := config.Save(s.cfgPath, s.cfg); err != nil {
		s.mu.Unlock()
		http.Error(w, `{"error":"save failed"}`, 500)
		return
	}
	s.mu.Unlock()

	if ctrl != nil {
		syncCtrl(ctrl, outputName, newVal)
	}
	s.BroadcastStatus()
	jsonOK(w, map[string]any{"ok": true, fieldName: newVal})
}

var wsUpgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	// Resolve the room filter BEFORE upgrading, mirroring /api/status: without
	// it the broadcast path pushes every streamer's subtitles to every user.
	u := s.getUser(r)
	if u == nil {
		http.Error(w, `{"error":"unauthorized"}`, 401)
		return
	}
	var userRooms map[int64]bool
	if !u.IsAdmin {
		rooms, _ := s.store.GetUserRooms(u.ID)
		userRooms = make(map[int64]bool, len(rooms))
		for _, rid := range rooms {
			userRooms[rid] = true
		}
	}

	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.Warn("ws upgrade failed", "err", err)
		return
	}
	s.wsMu.Lock()
	s.wsConns[conn] = userRooms
	s.wsMu.Unlock()

	// Keep connection alive, remove on close
	defer func() {
		s.wsMu.Lock()
		delete(s.wsConns, conn)
		s.wsMu.Unlock()
		conn.Close()
	}()

	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			break
		}
	}
}

// BroadcastStatus signals that status should be pushed to WS clients.
// Non-blocking; rapid calls are coalesced.
func (s *Server) BroadcastStatus() {
	select {
	case s.wsBroadch <- struct{}{}:
	default: // already pending
	}
}

// runWSBroadcast is the single goroutine that writes to all WS connections.
func (s *Server) runWSBroadcast() {
	for range s.wsBroadch {
		s.doBroadcast()
	}
}

func (s *Server) doBroadcast() {
	s.wsMu.Lock()
	conns := make(map[*websocket.Conn]map[int64]bool, len(s.wsConns))
	for c, rooms := range s.wsConns {
		conns[c] = rooms
	}
	s.wsMu.Unlock()

	if len(conns) == 0 {
		return
	}

	botNames := s.pool.Names()
	// Marshal one payload per distinct filter (admin nil filter is shared).
	var adminData []byte
	for c, rooms := range conns {
		var data []byte
		if rooms == nil {
			if adminData == nil {
				s.mu.RLock()
				streamers := s.streamerStates(nil)
				s.mu.RUnlock()
				adminData, _ = json.Marshal(StatusResponse{Streamers: streamers, BotNames: botNames})
			}
			data = adminData
		} else {
			s.mu.RLock()
			streamers := s.streamerStates(rooms)
			s.mu.RUnlock()
			data, _ = json.Marshal(StatusResponse{Streamers: streamers, BotNames: botNames})
		}
		// Bound the write: without a deadline, a single stalled client (full TCP
		// buffer, half-open connection) blocks this sole broadcast goroutine
		// forever and freezes all WS pushes.
		_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if err := c.WriteMessage(websocket.TextMessage, data); err != nil {
			s.wsMu.Lock()
			delete(s.wsConns, c)
			s.wsMu.Unlock()
			c.Close()
		}
	}
}

func (s *Server) handleSkip(w http.ResponseWriter, r *http.Request) {
	streamerName := r.URL.Query().Get("streamer")
	msgIDStr := r.URL.Query().Get("id")
	if streamerName == "" {
		http.Error(w, `{"error":"streamer required"}`, 400)
		return
	}
	if s.requireStreamerAccess(w, r, streamerName) == nil {
		return
	}
	msgID, err := strconv.ParseInt(msgIDStr, 10, 64)
	if err != nil {
		http.Error(w, `{"error":"invalid id"}`, 400)
		return
	}

	s.mu.RLock()
	rt, ok := s.streamers[streamerName]
	var ctrl *controller.Controller
	if ok {
		ctrl = rt.ctrl
	}
	s.mu.RUnlock()

	if ctrl != nil {
		ctrl.SkipPending(msgID)
	}

	s.BroadcastStatus()
	jsonOK(w, map[string]any{"ok": true, "skipped": msgID})
}

// --- Admin handlers ---

func (s *Server) handleAdminUsers(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		users, err := s.store.ListUserDetails()
		if err != nil {
			jsonError(w, err.Error(), 500)
			return
		}
		if users == nil {
			users = []auth.UserDetail{}
		}
		jsonOK(w, users)

	case "POST":
		var req struct {
			Username string   `json:"username"`
			Password string   `json:"password"`
			IsAdmin  bool     `json:"is_admin"`
			Rooms    []int64  `json:"rooms"`
			Accounts []string `json:"accounts"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid json"}`, 400)
			return
		}
		if req.Username == "" || req.Password == "" {
			http.Error(w, `{"error":"username and password required"}`, 400)
			return
		}
		u, err := s.store.CreateUser(req.Username, req.Password, req.IsAdmin)
		if err != nil {
			jsonError(w, err.Error(), 400)
			return
		}
		if req.Rooms != nil {
			if err := s.store.SetUserRooms(u.ID, req.Rooms); err != nil {
				slog.Error("set user rooms", "user", u.ID, "err", err)
			}
		}
		if req.Accounts != nil {
			if err := s.store.SetUserAccounts(u.ID, req.Accounts); err != nil {
				slog.Error("set user accounts", "user", u.ID, "err", err)
			}
		}
		detail, _ := s.store.GetUserDetail(u.ID)
		s.audit(r, "创建用户", req.Username)
		slog.Info("user created", "username", req.Username, "admin", req.IsAdmin)
		jsonOK(w, detail)

	default:
		http.Error(w, "method not allowed", 405)
	}
}

func (s *Server) handleAdminUser(w http.ResponseWriter, r *http.Request) {
	idStr := r.URL.Query().Get("id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, `{"error":"invalid id"}`, 400)
		return
	}

	switch r.Method {
	case "PUT":
		var req struct {
			Password *string   `json:"password"`
			Rooms    *[]int64  `json:"rooms"`
			Accounts *[]string `json:"accounts"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid json"}`, 400)
			return
		}
		if req.Password != nil && *req.Password != "" {
			if err := s.store.UpdatePassword(id, *req.Password); err != nil {
				slog.Error("update password", "user", id, "err", err)
			}
		}
		if req.Rooms != nil {
			if err := s.store.SetUserRooms(id, *req.Rooms); err != nil {
				slog.Error("set user rooms", "user", id, "err", err)
			}
		}
		if req.Accounts != nil {
			if err := s.store.SetUserAccounts(id, *req.Accounts); err != nil {
				slog.Error("set user accounts", "user", id, "err", err)
			}
		}
		detail, err := s.store.GetUserDetail(id)
		if err != nil || detail == nil {
			jsonError(w, "user not found", 404)
			return
		}
		s.audit(r, "编辑用户", fmt.Sprintf("ID=%d %s", id, detail.Username))
		jsonOK(w, detail)

	case "DELETE":
		if err := s.store.DeleteUser(id); err != nil {
			jsonError(w, err.Error(), 500)
			return
		}
		s.audit(r, "删除用户", fmt.Sprintf("ID=%d", id))
		slog.Info("user deleted", "id", id)
		jsonOK(w, map[string]string{"ok": "true"})

	default:
		http.Error(w, "method not allowed", 405)
	}
}

func (s *Server) handleAdminAllAccounts(w http.ResponseWriter, r *http.Request) {
	jsonOK(w, s.allAccountNames())
}

// --- Transcripts ---

func (s *Server) handleTranscripts(w http.ResponseWriter, r *http.Request) {
	u := s.getUser(r)
	if u == nil {
		http.Error(w, `{"error":"unauthorized"}`, 401)
		return
	}

	files, err := transcript.ListFiles(s.transcriptDir)
	if err != nil {
		// Surface the failure — an empty list here silently masks disk/permission
		// problems as "no transcripts".
		slog.Error("list transcripts", "err", err)
		jsonError(w, "failed to list transcripts", 500)
		return
	}
	if files == nil {
		files = []transcript.FileInfo{}
	}

	// Non-admin: filter to assigned rooms only
	if !u.IsAdmin {
		rooms, _ := s.store.GetUserRooms(u.ID)
		roomSet := make(map[string]bool, len(rooms))
		for _, rid := range rooms {
			roomSet[fmt.Sprintf("%d_", rid)] = true
		}
		var filtered []transcript.FileInfo
		for _, f := range files {
			for prefix := range roomSet {
				if len(f.Name) > len(prefix) && f.Name[:len(prefix)] == prefix {
					filtered = append(filtered, f)
					break
				}
			}
		}
		files = filtered
		if files == nil {
			files = []transcript.FileInfo{}
		}
	}

	jsonOK(w, files)
}

func (s *Server) handleTranscriptDownload(w http.ResponseWriter, r *http.Request) {
	u := s.getUser(r)
	if u == nil {
		http.Error(w, "unauthorized", 401)
		return
	}

	filename := r.URL.Query().Get("file")
	if filename == "" || filepath.Base(filename) != filename ||
		filename == "." || filename == ".." { // filepath.Base("..") == ".." passes the first check
		http.Error(w, "invalid filename", 400)
		return
	}

	// Non-admin: check room access
	if !u.IsAdmin {
		rooms, _ := s.store.GetUserRooms(u.ID)
		allowed := false
		for _, rid := range rooms {
			prefix := fmt.Sprintf("%d_", rid)
			if len(filename) > len(prefix) && filename[:len(prefix)] == prefix {
				allowed = true
				break
			}
		}
		if !allowed {
			http.Error(w, "forbidden", 403)
			return
		}
	}

	path := filepath.Join(s.transcriptDir, filename)
	if _, err := os.Stat(path); os.IsNotExist(err) {
		http.Error(w, "not found", 404)
		return
	}

	s.audit(r, "下载字幕", filename)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	http.ServeFile(w, r, path)
}

// --- Bilibili Account Management ---

func (s *Server) handleBiliAccounts(w http.ResponseWriter, r *http.Request) {
	accounts, err := s.store.ListBiliAccountSummaries()
	if err != nil {
		jsonError(w, err.Error(), 500)
		return
	}
	if accounts == nil {
		accounts = []auth.BiliAccountSummary{}
	}
	jsonOK(w, accounts)
}

func (s *Server) handleBiliAccount(w http.ResponseWriter, r *http.Request) {
	idStr := r.URL.Query().Get("id")
	id, _ := strconv.ParseInt(idStr, 10, 64)

	switch r.Method {
	case "PUT":
		var req struct {
			DanmakuMax *int `json:"danmaku_max"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid json"}`, 400)
			return
		}
		if req.DanmakuMax != nil {
			if err := s.store.UpdateBiliAccountDanmakuMax(id, *req.DanmakuMax); err != nil {
				slog.Error("update danmaku max", "id", id, "err", err)
			}
		}
		s.notifyAccountChange()
		jsonOK(w, map[string]string{"ok": "true"})

	case "DELETE":
		if err := s.store.DeleteBiliAccount(id); err != nil {
			slog.Error("delete bili account", "id", id, "err", err)
		}
		s.audit(r, "删除B站账号", fmt.Sprintf("ID=%d", id))
		s.notifyAccountChange()
		jsonOK(w, map[string]string{"ok": "true"})

	default:
		http.Error(w, "method not allowed", 405)
	}
}

// handleBiliAccountRefresh runs the official cookie refresh for one account.
// force=1 refreshes even when Bilibili does not ask for it yet.
func (s *Server) handleBiliAccountRefresh(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	if err != nil || id <= 0 {
		jsonError(w, "invalid id", 400)
		return
	}
	if s.cookieRefresh == nil {
		jsonError(w, "cookie refresh not available", 503)
		return
	}
	force := r.URL.Query().Get("force") == "1"
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	res, err := s.cookieRefresh(ctx, id, force)
	if err != nil {
		msg := err.Error()
		var rerr *auth.RefreshError
		if errors.As(err, &rerr) {
			msg = rerr.Human()
		}
		s.audit(r, "刷新B站Cookie失败", fmt.Sprintf("ID=%d %s", id, msg))
		jsonOK(w, map[string]any{"status": "failed", "error": msg})
		return
	}
	s.audit(r, "刷新B站Cookie", fmt.Sprintf("ID=%d %s", id, res.Status))
	out := map[string]any{"status": res.Status}
	if res.ConfirmErr != nil {
		out["warning"] = res.ConfirmErr.Human()
	}
	jsonOK(w, out)
}

func (s *Server) handleBiliQRGenerate(w http.ResponseWriter, r *http.Request) {
	qr, err := auth.GenerateQRCode()
	if err != nil {
		jsonError(w, err.Error(), 500)
		return
	}
	jsonOK(w, qr)
}

// handleBiliQRImage renders a QR code PNG locally. Previously the frontend sent
// the Bilibili login URL (containing qrcode_key) to api.qrserver.com — handing a
// third party everything needed to poll the login and obtain SESSDATA.
func (s *Server) handleBiliQRImage(w http.ResponseWriter, r *http.Request) {
	data := r.URL.Query().Get("data")
	if data == "" || len(data) > 1024 {
		http.Error(w, `{"error":"invalid data"}`, 400)
		return
	}
	png, err := qrcode.Encode(data, qrcode.Medium, 200)
	if err != nil {
		jsonError(w, "qr encode failed", 500)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(png)
}

func (s *Server) handleBiliQRPoll(w http.ResponseWriter, r *http.Request) {
	qrcodeKey := r.URL.Query().Get("key")
	if qrcodeKey == "" {
		http.Error(w, `{"error":"missing key"}`, 400)
		return
	}

	result, err := auth.PollQRCode(qrcodeKey)
	if err != nil {
		jsonError(w, err.Error(), 500)
		return
	}

	if result.Status == "confirmed" {
		name := fmt.Sprintf("UID_%d", result.UID)
		if uname, err := auth.GetBiliUserInfo(result.SESSDATA); err == nil {
			name = uname
		}

		acc, err := s.store.SaveBiliAccount(name, result.SESSDATA, result.BiliJCT, result.RefreshToken, result.UID, 20, "")
		if err != nil {
			jsonOK(w, map[string]string{"status": "error", "error": err.Error()})
			return
		}

		s.audit(r, "添加B站账号", fmt.Sprintf("%s (UID: %d)", name, result.UID))
		s.notifyAccountChange()

		jsonOK(w, map[string]any{
			"status": "confirmed",
			"name":   name,
			"uid":    result.UID,
			"id":     acc.ID,
		})
		return
	}

	jsonOK(w, map[string]string{"status": result.Status})
}

func (s *Server) notifyAccountChange() {
	if s.onAccountChange != nil {
		s.onAccountChange()
	}
	// Output cards carry account health (无可用账号 / N 个账号失效): refresh
	// them as soon as an account is scanned, deleted or refreshed.
	s.BroadcastStatus()
}

// --- Admin Streamer Management ---

// handleAdminStreamers handles GET (list), POST (add/update), DELETE (remove) streamers.
func (s *Server) handleAdminStreamers(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		s.mu.RLock()
		streamers := append([]config.StreamerConfig(nil), s.cfg.Streamers...)
		s.mu.RUnlock()
		jsonOK(w, streamers)

	case "POST":
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, `{"error":"invalid json"}`, 400)
			return
		}
		var req config.StreamerConfig
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, `{"error":"invalid json"}`, 400)
			return
		}
		// The panel's form does not know stt_provider, translation_provider or
		// alt_langs (set in config.yaml): an edit that does not mention them
		// keeps the room's current values (it used to wipe alt_langs on every edit).
		var keys map[string]json.RawMessage
		_ = json.Unmarshal(body, &keys)
		_, sentProvider := keys["stt_provider"]
		_, sentTranslator := keys["translation_provider"]
		_, sentAltLangs := keys["alt_langs"]
		if req.Name == "" || req.RoomID == 0 {
			http.Error(w, `{"error":"name and room_id required"}`, 400)
			return
		}
		if req.SourceLang == "" {
			req.SourceLang = "ja-JP"
		}
		if req.Outputs == nil {
			req.Outputs = []config.OutputConfig{}
		}

		s.mu.Lock()
		// Update existing or add new
		found := false
		for i, sc := range s.cfg.Streamers {
			if sc.Name == req.Name {
				if !sentProvider {
					req.STTProvider = sc.STTProvider
				}
				if !sentTranslator {
					req.TranslationProvider = sc.TranslationProvider
				}
				if !sentAltLangs {
					req.AltLangs = sc.AltLangs
				}
				s.cfg.Streamers[i] = req
				found = true
				break
			}
		}
		if !found {
			s.cfg.Streamers = append(s.cfg.Streamers, req)
		}
		if err := config.Save(s.cfgPath, s.cfg); err != nil {
			s.mu.Unlock()
			http.Error(w, `{"error":"save failed"}`, 500)
			return
		}
		syncs := s.syncRuntimesLocked(s.cfg)
		s.mu.Unlock()

		applyControllerSyncs(syncs)
		s.BroadcastStatus()
		action := "add_streamer"
		if found {
			action = "update_streamer"
		}
		s.audit(r, action, fmt.Sprintf("name=%s room=%d", req.Name, req.RoomID))
		if s.onStreamerChange != nil {
			go s.onStreamerChange()
		}
		jsonOK(w, map[string]any{"ok": true})

	case "DELETE":
		name := r.URL.Query().Get("name")
		if name == "" {
			http.Error(w, `{"error":"name required"}`, 400)
			return
		}
		newStreamers := make([]config.StreamerConfig, 0)
		s.mu.Lock()
		for _, sc := range s.cfg.Streamers {
			if sc.Name != name {
				newStreamers = append(newStreamers, sc)
			}
		}
		s.cfg.Streamers = newStreamers
		if err := config.Save(s.cfgPath, s.cfg); err != nil {
			s.mu.Unlock()
			http.Error(w, `{"error":"save failed"}`, 500)
			return
		}
		s.syncRuntimesLocked(s.cfg)
		s.mu.Unlock()
		s.BroadcastStatus()
		s.audit(r, "delete_streamer", name)
		if s.onStreamerChange != nil {
			go s.onStreamerChange()
		}
		jsonOK(w, map[string]any{"ok": true})

	default:
		http.Error(w, `{"error":"method not allowed"}`, 405)
	}
}

// handleAdminStreamerOutputs manages outputs for a specific streamer.
func (s *Server) handleAdminStreamerOutputs(w http.ResponseWriter, r *http.Request) {
	streamerName := r.URL.Query().Get("streamer")
	if streamerName == "" {
		http.Error(w, `{"error":"streamer name required"}`, 400)
		return
	}

	switch r.Method {
	case "GET":
		s.mu.RLock()
		sc := s.cfg.FindStreamer(streamerName)
		if sc == nil {
			s.mu.RUnlock()
			http.Error(w, `{"error":"streamer not found"}`, 404)
			return
		}
		outputs := copyOutputs(sc.Outputs)
		s.mu.RUnlock()
		jsonOK(w, outputs)

	case "POST", "PUT":
		var req config.OutputConfig
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid json"}`, 400)
			return
		}
		if req.Name == "" {
			http.Error(w, `{"error":"name required"}`, 400)
			return
		}
		if req.Platform == "" {
			req.Platform = "bilibili"
		}
		s.mu.Lock()
		sc := s.cfg.FindStreamer(streamerName)
		if sc == nil {
			s.mu.Unlock()
			http.Error(w, `{"error":"streamer not found"}`, 404)
			return
		}
		found := false
		for i, o := range sc.Outputs {
			if o.Name == req.Name {
				sc.Outputs[i] = req
				found = true
				break
			}
		}
		if !found {
			sc.Outputs = append(sc.Outputs, req)
		}
		if err := config.Save(s.cfgPath, s.cfg); err != nil {
			s.mu.Unlock()
			http.Error(w, `{"error":"save failed"}`, 500)
			return
		}
		syncs := s.syncRuntimesLocked(s.cfg)
		s.mu.Unlock()

		applyControllerSyncs(syncs)
		s.BroadcastStatus()
		action := "add_output"
		if found {
			action = "update_output"
		}
		s.audit(r, action, fmt.Sprintf("%s / %s lang=%s", streamerName, req.Name, req.TargetLang))
		jsonOK(w, map[string]any{"ok": true})

	case "DELETE":
		outputName := r.URL.Query().Get("name")
		if outputName == "" {
			http.Error(w, `{"error":"output name required"}`, 400)
			return
		}
		s.mu.Lock()
		sc := s.cfg.FindStreamer(streamerName)
		if sc == nil {
			s.mu.Unlock()
			http.Error(w, `{"error":"streamer not found"}`, 404)
			return
		}
		newOutputs := make([]config.OutputConfig, 0)
		for _, o := range sc.Outputs {
			if o.Name != outputName {
				newOutputs = append(newOutputs, o)
			}
		}
		sc.Outputs = newOutputs
		if err := config.Save(s.cfgPath, s.cfg); err != nil {
			s.mu.Unlock()
			http.Error(w, `{"error":"save failed"}`, 500)
			return
		}
		syncs := s.syncRuntimesLocked(s.cfg)
		s.mu.Unlock()

		applyControllerSyncs(syncs)
		s.BroadcastStatus()
		s.audit(r, "delete_output", fmt.Sprintf("%s / %s", streamerName, outputName))
		jsonOK(w, map[string]any{"ok": true})

	default:
		http.Error(w, `{"error":"method not allowed"}`, 405)
	}
}

// handleMyAccounts returns accounts available to the current user.
// Admin gets all accounts; regular users get their assigned ones.
func (s *Server) handleMyAccounts(w http.ResponseWriter, r *http.Request) {
	u := s.getUser(r)
	if u == nil {
		http.Error(w, `{"error":"unauthorized"}`, 401)
		return
	}

	if u.IsAdmin {
		jsonOK(w, s.allAccountNames())
		return
	}

	accts, _ := s.store.GetUserAccounts(u.ID)
	if accts == nil {
		accts = []string{}
	}
	jsonOK(w, accts)
}

// handleMyStreamerOutputs lets authenticated users manage outputs for their assigned rooms.
// Admins can access all rooms.
func (s *Server) handleMyStreamerOutputs(w http.ResponseWriter, r *http.Request) {
	u := s.getUser(r)
	if u == nil {
		http.Error(w, `{"error":"unauthorized"}`, 401)
		return
	}

	streamerName := r.URL.Query().Get("streamer")
	if streamerName == "" {
		http.Error(w, `{"error":"streamer name required"}`, 400)
		return
	}
	if !s.canAccessStreamer(u, streamerName) {
		http.Error(w, `{"error":"forbidden"}`, 403)
		return
	}

	// Filter available accounts for non-admin
	var allowedAccounts map[string]bool
	if !u.IsAdmin {
		accts, _ := s.store.GetUserAccounts(u.ID)
		allowedAccounts = make(map[string]bool)
		for _, a := range accts {
			allowedAccounts[a] = true
		}
	}

	switch r.Method {
	case "GET":
		s.mu.RLock()
		sc := s.cfg.FindStreamer(streamerName)
		if sc == nil {
			s.mu.RUnlock()
			http.Error(w, `{"error":"streamer not found"}`, 404)
			return
		}
		outputs := copyOutputs(sc.Outputs)
		s.mu.RUnlock()
		jsonOK(w, outputs)

	case "POST", "PUT":
		var req config.OutputConfig
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid json"}`, 400)
			return
		}
		if req.Name == "" {
			http.Error(w, `{"error":"name required"}`, 400)
			return
		}
		if req.Platform == "" {
			req.Platform = "bilibili"
		}
		// Non-admin can only use their assigned accounts. Check BOTH the single
		// Account field AND the Accounts pool (AccountPool() uses the pool),
		// otherwise a raw API call with {"accounts":[...]} bypasses the check.
		if allowedAccounts != nil {
			if req.Account != "" && !allowedAccounts[req.Account] {
				http.Error(w, `{"error":"account not assigned to you"}`, 403)
				return
			}
			for _, a := range req.Accounts {
				if a != "" && !allowedAccounts[a] {
					http.Error(w, `{"error":"account not assigned to you"}`, 403)
					return
				}
			}
		}
		s.mu.Lock()
		sc := s.cfg.FindStreamer(streamerName)
		if sc == nil {
			s.mu.Unlock()
			http.Error(w, `{"error":"streamer not found"}`, 404)
			return
		}
		found := false
		for i, o := range sc.Outputs {
			if o.Name == req.Name {
				sc.Outputs[i] = req
				found = true
				break
			}
		}
		if !found {
			sc.Outputs = append(sc.Outputs, req)
		}
		if err := config.Save(s.cfgPath, s.cfg); err != nil {
			s.mu.Unlock()
			http.Error(w, `{"error":"save failed"}`, 500)
			return
		}
		syncs := s.syncRuntimesLocked(s.cfg)
		s.mu.Unlock()

		applyControllerSyncs(syncs)
		s.BroadcastStatus()
		action := "add_output"
		if found {
			action = "update_output"
		}
		s.audit(r, action, fmt.Sprintf("%s / %s lang=%s", streamerName, req.Name, req.TargetLang))
		jsonOK(w, map[string]any{"ok": true})

	case "DELETE":
		outputName := r.URL.Query().Get("name")
		if outputName == "" {
			http.Error(w, `{"error":"output name required"}`, 400)
			return
		}
		s.mu.Lock()
		sc := s.cfg.FindStreamer(streamerName)
		if sc == nil {
			s.mu.Unlock()
			http.Error(w, `{"error":"streamer not found"}`, 404)
			return
		}
		newOutputs := make([]config.OutputConfig, 0)
		for _, o := range sc.Outputs {
			if o.Name != outputName {
				newOutputs = append(newOutputs, o)
			}
		}
		sc.Outputs = newOutputs
		if err := config.Save(s.cfgPath, s.cfg); err != nil {
			s.mu.Unlock()
			http.Error(w, `{"error":"save failed"}`, 500)
			return
		}
		syncs := s.syncRuntimesLocked(s.cfg)
		s.mu.Unlock()

		applyControllerSyncs(syncs)
		s.BroadcastStatus()
		s.audit(r, "delete_output", fmt.Sprintf("%s / %s", streamerName, outputName))
		jsonOK(w, map[string]any{"ok": true})

	default:
		http.Error(w, `{"error":"method not allowed"}`, 405)
	}
}

// --- Audit ---

func (s *Server) handleAdminAudit(w http.ResponseWriter, r *http.Request) {
	limitStr := r.URL.Query().Get("limit")
	limit := 200
	if n, err := strconv.Atoi(limitStr); err == nil && n > 0 {
		limit = n
	}
	entries, err := s.store.GetAuditLog(limit)
	if err != nil {
		jsonError(w, err.Error(), 500)
		return
	}
	if entries == nil {
		entries = []auth.AuditEntry{}
	}
	jsonOK(w, entries)
}

func (s *Server) audit(r *http.Request, action, detail string) {
	u := s.getUser(r)
	if u == nil {
		return
	}
	s.store.Log(u.ID, u.Username, action, detail, clientIP(r))
}

// --- Pages ---

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if s.getSession(r) != nil {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, loginHTML)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, indexHTML)
}

func (s *Server) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, adminHTML)
}

// jsonOK writes a 200 JSON response.
func jsonOK(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// jsonError writes a JSON error response with proper escaping.
func jsonError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
