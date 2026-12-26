package webui

import (
	"context"
	"crypto/md5"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"AstrumYouye/internal/config"
	chatctx "AstrumYouye/internal/context"
	"AstrumYouye/internal/llm"
	"AstrumYouye/internal/logger"
	"AstrumYouye/internal/maid"
	"AstrumYouye/internal/media"
	"AstrumYouye/internal/memory"
	"AstrumYouye/internal/pipeline"
	"AstrumYouye/internal/prompts"
	"gopkg.in/yaml.v3"
)

//go:embed static/index.html
var staticFS embed.FS

// SandboxRequest 用于控制台内置对话沙盒，直接测试幽夜真实回复与上下文。
type SandboxRequest struct {
	ChatID   string `json:"chat_id"`
	Mode     string `json:"mode"`
	Speaker  string `json:"speaker"`
	Message  string `json:"message"`
	Text     string `json:"text"`
	IsMaster bool   `json:"is_master"`
	IceBreak bool   `json:"ice_break"`
}

type SandboxResponse struct {
	Reply        string  `json:"reply"`
	Model        string  `json:"model"`
	Profile      string  `json:"profile"`
	TTFTSeconds  float64 `json:"ttft_seconds"`
	TotalSeconds float64 `json:"total_seconds"`
	PromptTokens int     `json:"prompt_tokens"`
	CachedTokens int     `json:"cached_tokens"`
	CacheHitPct  float64 `json:"cache_hit_pct"`
	SnapshotID   string  `json:"snapshot_id"`
}

type Deps struct {
	Config            *config.Config
	ConfigPath        string
	ConfigDir         string
	ProjectRoot       string
	HistoryFile       string
	LLMClient         *llm.Client
	Decision          *pipeline.DecisionEngine
	Maid              *maid.HarnessClient
	Memory            *memory.Store
	Prompts           *prompts.Manager
	Logger            *logger.Manager
	Logs              *LogBroadcaster
	Snapshots         *SnapshotStore
	ListenAddr        string
	IsNapCatConnected func() bool
	ListLiveChats     func() map[string][]chatctx.HistoryEntry
	ClearLiveChat     func(chatID string)
	RunSandbox        func(ctx context.Context, req SandboxRequest) (SandboxResponse, error)
	OnBlacklistReload  func()
	OnPromptsReload    func()
	OnConfigReload     func() (config.ReloadReport, error)
	OnRestart          func()
	QZoneStatus        func() map[string]any
	TriggerJargonInfer func(ctx context.Context) (int, error)
	GetGroupMembers    func(ctx context.Context, groupID int64, forceRefresh bool) ([]memory.GroupMemberSeed, error)
	TestGroup          int64
	NoNapCat          bool
}

type Server struct {
	deps          Deps
	auth          *AuthManager
	stickerVision *media.VisionFallbackAnalyzer
	startedAt     time.Time
	mux           *http.ServeMux
	configDirty   atomic.Bool
	audioMu       sync.Mutex
	audioFrames   []map[string]any
}

var themePresets = []map[string]any{
	{"id": "dark-gold", "name": "暗金", "bg": "#131210", "card": "#1c1916", "gold": "#e8b569", "amber": "#f0a868", "text": "#f7f5f3", "bg_image": "", "bg_blur": 0, "bg_dim": 0},
	{"id": "midnight", "name": "午夜蓝", "bg": "#0d1117", "card": "#161b22", "gold": "#58a6ff", "amber": "#79c0ff", "text": "#e6edf3", "bg_image": "", "bg_blur": 0, "bg_dim": 0},
	{"id": "forest", "name": "墨绿", "bg": "#0f1410", "card": "#182119", "gold": "#7bc9a0", "amber": "#a3e0b8", "text": "#eaf5ee", "bg_image": "", "bg_blur": 0, "bg_dim": 0},
	{"id": "sakura", "name": "樱粉", "bg": "#1a1215", "card": "#251a1f", "gold": "#ff9ec4", "amber": "#ffb8d4", "text": "#fdf2f6", "bg_image": "", "bg_blur": 0, "bg_dim": 0},
	{"id": "void", "name": "纯黑", "bg": "#000000", "card": "#0d0d0d", "gold": "#d4d4d4", "amber": "#e8e8e8", "text": "#fafafa", "bg_image": "", "bg_blur": 0, "bg_dim": 0},
}

var baseStickerEmotions = []string{"撒娇", "吐槽", "无语", "生气", "开心", "委屈", "调情", "震惊", "摸鱼", "高冷", "抽象", "群内梗", "中性"}

func NewServer(deps Deps) *Server {
	if deps.Logs == nil {
		deps.Logs = NewLogBroadcaster(800)
	}
	if deps.Snapshots == nil {
		deps.Snapshots = NewSnapshotStore(60)
	}
	var stickerVision *media.VisionFallbackAnalyzer
	if deps.Config != nil {
		stickerVision = media.NewVisionFallbackAnalyzer(deps.Config)
	}
	s := &Server{
		deps:          deps,
		auth:          NewAuthManager(deps.ConfigDir),
		stickerVision: stickerVision,
		startedAt:     time.Now(),
		mux:           http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

func (s *Server) Handler() http.Handler { return s.mux }

func (s *Server) Serve(ctx context.Context, addr string) error {
	s.deps.ListenAddr = addr
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	displayAddr := addr
	if strings.HasPrefix(displayAddr, ":") {
		displayAddr = "0.0.0.0" + displayAddr
	}
	log.Printf("[WebUI] %s 管理台已启动: http://%s/ （账号密码见 configs/webui.json）", s.deps.Config.GetRobotName(), displayAddr)
	srv := &http.Server{
		Handler:           s.mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
	err = srv.Serve(ln)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("/", s.handleIndex)
	s.mux.HandleFunc("/manifest.webmanifest", s.handleManifest)
	s.mux.HandleFunc("/icon.svg", s.handleIconSVG)
	s.mux.HandleFunc("/api/health", s.handleHealth)
	s.mux.HandleFunc("/api/login", s.handleLogin)
	s.mux.HandleFunc("/api/logout", s.handleLogout)
	s.mux.HandleFunc("/api/session", s.handleSession)

	s.mux.HandleFunc("/api/overview", s.requireAuth(s.handleOverview))
	s.mux.HandleFunc("/api/status", s.requireAuth(s.handleStatus))
	s.mux.HandleFunc("/api/latest", s.requireAuth(s.handleLatestSnapshot))
	s.mux.HandleFunc("/api/model/switch", s.requireAuth(s.handleModelSwitch))
	s.mux.HandleFunc("/api/snapshots", s.requireAuth(s.handleSnapshots))
	s.mux.HandleFunc("/api/snapshots/", s.requireAuth(s.handleSnapshotDetail))
	s.mux.HandleFunc("/api/logs", s.requireAuth(s.handleLogs))
	s.mux.HandleFunc("/api/logs/stream", s.requireAuth(s.handleLogsStream))
	s.mux.HandleFunc("/api/chats", s.requireAuth(s.handleChats))
	s.mux.HandleFunc("/api/chats/", s.requireAuth(s.handleChatDetail))
	s.mux.HandleFunc("/api/sandbox/send", s.requireAuth(s.handleSandboxSend))
	s.mux.HandleFunc("/api/sandbox/chat", s.requireAuth(s.handleSandboxSend))
	s.mux.HandleFunc("/api/maid/tasks", s.requireAuth(s.handleMaidTasks))
	s.mux.HandleFunc("/api/maid/delegate", s.requireAuth(s.handleMaidDelegate))
	s.mux.HandleFunc("/api/maid/cancel", s.requireAuth(s.handleMaidCancel))
	s.mux.HandleFunc("/api/maid/resume", s.requireAuth(s.handleMaidResume))
	s.mux.HandleFunc("/api/maid/detail", s.requireAuth(s.handleMaidDetail))
	s.mux.HandleFunc("/api/diaries", s.requireAuth(s.handleDiaries))
	s.mux.HandleFunc("/api/profiles", s.requireAuth(s.handleProfiles))
	s.mux.HandleFunc("/api/profiles/persona_upload", s.requireAuth(s.handlePersonaUpload))
	s.mux.HandleFunc("/api/profiles/group_members", s.requireAuth(s.handleProfileGroupMembers))
	s.mux.HandleFunc("/api/stickers", s.requireAuth(s.handleStickers))
	s.mux.HandleFunc("/api/stickers/emotions", s.requireAuth(s.handleStickerEmotions))
	s.mux.HandleFunc("/api/stickers/update", s.requireAuth(s.handleStickerUpdate))
	s.mux.HandleFunc("/api/stickers/delete", s.requireAuth(s.handleStickerDelete))
	s.mux.HandleFunc("/api/stickers/upload", s.requireAuth(s.handleStickerUpload))
	s.mux.HandleFunc("/api/jargon", s.requireAuth(s.handleJargon))
	s.mux.HandleFunc("/api/blacklist", s.requireAuth(s.handleBlacklist))
	s.mux.HandleFunc("/api/prompts", s.requireAuth(s.handlePrompts))
	s.mux.HandleFunc("/api/media", s.requireAuth(s.handleMedia))
	s.mux.HandleFunc("/api/config", s.requireAuth(s.handleConfig))
	s.mux.HandleFunc("/api/config/raw", s.requireAuth(s.handleConfigRaw))
	s.mux.HandleFunc("/api/config/schema", s.requireAuth(s.handleConfigSchema))
	s.mux.HandleFunc("/api/config/structured", s.requireAuth(s.handleConfigStructured))
	s.mux.HandleFunc("/api/qzone/settings", s.requireAuth(s.handleQZoneSettings))
	s.mux.HandleFunc("/api/theme", s.handleTheme)
	s.mux.HandleFunc("/api/account", s.requireAuth(s.handleAccount))
	s.mux.HandleFunc("/api/account/password", s.requireAuth(s.handleChangePassword))
	s.mux.HandleFunc("/api/system/restart", s.requireAuth(s.handleRestart))
	s.mux.HandleFunc("/api/audio", s.requireAuth(s.handleAudio))
	s.mux.HandleFunc("/api/audio/ingest", s.requireAuth(s.handleAudioIngest))
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.auth.IsAuthenticated(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func readJSONBody(r *http.Request, dst any) error {
	defer r.Body.Close()
	data, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	return json.Unmarshal(data, dst)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/index.html" {
		http.NotFound(w, r)
		return
	}
	raw, err := staticFS.ReadFile("static/index.html")
	if err != nil {
		http.Error(w, "embedded index missing", http.StatusInternalServerError)
		return
	}
	brand := html.EscapeString(strings.TrimSpace(s.deps.Config.GetRobotName()))
	if brand == "" {
		brand = "幽夜"
	}
	rendered := strings.ReplaceAll(string(raw), "%BRAND%", brand)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = io.WriteString(w, rendered)
}

func (s *Server) handleManifest(w http.ResponseWriter, _ *http.Request) {
	brand := strings.TrimSpace(s.deps.Config.GetRobotName())
	if brand == "" {
		brand = "幽夜"
	}
	w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"name":             brand + " · 控制台",
		"short_name":       brand,
		"description":      "AstrumYouye 轻量级多模态 QQ 伴侣引擎管理台",
		"start_url":        "/",
		"display":          "standalone",
		"background_color": "#131210",
		"theme_color":      "#131210",
		"icons": []map[string]any{
			{
				"src":     "/icon.svg",
				"sizes":   "any",
				"type":    "image/svg+xml",
				"purpose": "any maskable",
			},
		},
	})
}

func (s *Server) handleIconSVG(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = io.WriteString(w, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128"><defs><linearGradient id="g" x1="0" y1="0" x2="1" y2="1"><stop offset="0%" stop-color="#2a1d2e"/><stop offset="100%" stop-color="#131210"/></linearGradient><linearGradient id="m" x1="0" y1="0" x2="1" y2="1"><stop offset="0%" stop-color="#f6c77a"/><stop offset="100%" stop-color="#e07aa8"/></linearGradient></defs><rect width="128" height="128" rx="28" fill="url(#g)"/><path d="M77 28a36 36 0 1 0 23 64 30 30 0 1 1-23-64z" fill="url(#m)"/><circle cx="88" cy="40" r="4" fill="#f6c77a"/><circle cx="98" cy="54" r="2.5" fill="#ff9ec4"/></svg>`)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"engine":   "AstrumYouye",
		"bot_name": s.deps.Config.GetRobotName(),
		"uptime":   int64(time.Since(s.startedAt).Seconds()),
	})
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	authed := s.auth.IsAuthenticated(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"authed":        authed,
		"authenticated": authed,
		"bot_name":      s.deps.Config.GetRobotName(),
		"engine":        "AstrumYouye",
		"theme":         s.auth.Theme(),
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json"})
		return
	}
	token, errMsg, status := s.auth.Login(r, req.Username, req.Password)
	if status != http.StatusOK {
		writeJSON(w, status, map[string]any{"ok": false, "error": errMsg})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   s.auth.SessionTTLSeconds(),
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "bot_name": s.deps.Config.GetRobotName()})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.auth.Logout(r)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }
func round2(v float64) float64 { return math.Round(v*100) / 100 }

func (s *Server) handleOverview(w http.ResponseWriter, _ *http.Request) {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	heapMB := round1(float64(mem.Alloc) / (1024 * 1024))
	heapInuseMB := round1(float64(mem.HeapInuse) / (1024 * 1024))
	sysMB := round1(float64(mem.Sys) / (1024 * 1024))

	primary, backup := s.deps.Config.PrimaryAndBackupRoutes()
	activeRoute := primary
	degraded := false
	if s.deps.LLMClient != nil {
		activeRoute = s.deps.LLMClient.ActiveRoute()
		degraded = activeRoute.Profile == "backup" && s.deps.Config.ActiveProfile() != "backup"
	} else if s.deps.Config.ActiveProfile() == "backup" {
		activeRoute = backup
	}

	napcatOnline := false
	if s.deps.IsNapCatConnected != nil {
		napcatOnline = s.deps.IsNapCatConnected()
	}

	var moods []pipeline.GroupMoodSnapshot
	if s.deps.Decision != nil {
		moods = s.deps.Decision.Snapshot()
		sort.Slice(moods, func(i, j int) bool { return moods[i].ChatID < moods[j].ChatID })
	}

	maidTasks, maidQueued, maidRunning, maidDone := 0, 0, 0, 0
	if s.deps.Maid != nil {
		for _, t := range s.deps.Maid.ListStatus(50) {
			maidTasks++
			switch strings.ToLower(strings.TrimSpace(t.Status)) {
			case "排队中", "pending", "queued":
				maidQueued++
			case "进行中", "running":
				maidRunning++
			default:
				maidDone++
			}
		}
	}

	var memStats memory.Stats
	embedName := "zh-ngram-hybrid"
	embedLoaded := false
	if s.deps.Memory != nil {
		memStats = s.deps.Memory.Stats()
		if emb := s.deps.Memory.Embedder(); emb != nil {
			embedName = emb.Name()
			embedLoaded = emb.Loaded()
		}
	}

	// 会话与今日消息统计
	liveChats, legacyChats := s.loadAllChats()
	mergedChats := map[string][]chatctx.HistoryEntry{}
	for k, v := range legacyChats {
		mergedChats[k] = v
	}
	for k, v := range liveChats {
		mergedChats[k] = v
	}
	todayPrefix := time.Now().Format("2006年01月02日")
	totalMsgs, todayMsgs := 0, 0
	for _, list := range mergedChats {
		totalMsgs += len(list)
		for _, m := range list {
			if strings.HasPrefix(m.Time, todayPrefix) {
				todayMsgs++
			}
		}
	}

	// 黑名单与提示词覆盖计数
	blCount := len(config.LoadUserBlacklist(s.deps.ConfigDir))
	ovCount := len(s.loadPromptOverrides())

	snapSummary := s.deps.Snapshots.Summary()
	uptime := int64(time.Since(s.startedAt).Seconds())
	logSizeMB := 0.0
	if s.deps.Logger != nil {
		logSizeMB = s.deps.Logger.LogFileSizeMB()
	}

	health := map[string]any{
		"ready":         true,
		"napcat_online": napcatOnline,
		"pid":           os.Getpid(),
		"uptime":        uptime,
		"maid_queued":   maidQueued,
		"maid_running":  maidRunning,
		"dry_run":       s.deps.NoNapCat,
		"test_group":    s.deps.TestGroup,
		"embed_model":   embedName,
		"embed_loaded":  embedLoaded,
		"engine":        "AstrumYouye",
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"robot_name":         s.deps.Config.GetRobotName(),
		"bot_name":           s.deps.Config.GetRobotName(),
		"master_name":        s.deps.Config.GetMasterName(),
		"engine":             "AstrumYouye",
		"generated_at":       time.Now().Format("2006-01-02 15:04:05"),
		"health":             health,
		"memory_mb":          heapMB,
		"py_version":         runtime.Version(),
		"go_version":         runtime.Version(),
		"snapshots":          snapSummary.TotalRequests,
		"diaries":            memStats.Diaries,
		"stickers":           memStats.Stickers,
		"user_profiles":      memStats.Profiles,
		"qzone":              s.qzonePayload(),
		"upcoming_birthdays": 0,
		"chats":              len(mergedChats),
		"messages":           totalMsgs,
		"today_messages":     todayMsgs,
		"log_file":           "logs/yuki.log",
		"log_size_mb":        logSizeMB,
		"active_model":       activeRoute.Model,
		"model_profile":      activeRoute.Profile,
		"model_degraded":     degraded,
		"blacklist_count":    blCount,
		"prompt_overrides":   ovCount,
		// Go 专属 4 张性能卡 + 群精力表
		"go_memory": map[string]any{
			"heap_alloc_mb": heapMB,
			"heap_inuse_mb": heapInuseMB,
			"sys_mb":        sysMB,
			"goroutines":    runtime.NumGoroutine(),
		},
		"kv_cache": map[string]any{
			"avg_hit_pct":  snapSummary.AvgCacheHitPct,
			"last_hit_pct": snapSummary.LastCacheHit,
			"samples":      snapSummary.TotalRequests,
		},
		"ttft": map[string]any{
			"avg_sec":    snapSummary.AvgTTFTSeconds,
			"last_sec":   snapSummary.LastTTFT,
			"last_model": snapSummary.LastModel,
		},
		"maid": map[string]any{
			"total":   maidTasks,
			"queued":  maidQueued,
			"running": maidRunning,
			"done":    maidDone,
		},
		"groups_mood": moods,
		// 兼容旧测试字段
		"metrics": snapSummary,
		"moods":   moods,
		"models": map[string]any{
			"active_profile": s.deps.Config.ActiveProfile(),
			"primary":        primary.Model,
			"backup":         backup.Model,
		},
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	list := s.deps.Snapshots.List(1)
	latestID := ""
	if len(list) > 0 {
		latestID = list[0].ID
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"snapshot_count":     s.deps.Snapshots.Summary().TotalRequests,
		"latest_snapshot_id": latestID,
	})
}

func snapshotToPythonSummary(sp ContextSnapshot) map[string]any {
	return map[string]any{
		"snapshot_id":           sp.ID,
		"id":                    sp.ID,
		"chat_id":               sp.ChatID,
		"mode":                  sp.Mode,
		"created_at":            sp.Timestamp,
		"updated_at":            sp.Timestamp,
		"stage":                 "finalize_conversation",
		"combined_text_preview": sp.ReplyPreview,
		"message_count":         sp.MessageCount,
		"should_reply":          true,
		"built_message_count":   sp.MessageCount,
		"estimated_tokens":      sp.PromptTokens,
		"latency_total":         sp.TotalSeconds,
		"errors":                []string{},
		"model":                 sp.Model,
		"cache_hit_pct":         sp.CacheHitPct,
	}
}

func snapshotToPythonDetail(sp ContextSnapshot) map[string]any {
	built := make([]map[string]any, 0, len(sp.Messages))
	byRole := map[string]int{}
	sections := make([]map[string]any, 0, len(sp.Messages))
	totalChars := 0
	totalEst := 0
	for i, m := range sp.Messages {
		built = append(built, map[string]any{"role": m.Role, "content": m.Content})
		totalChars += m.Chars
		est := m.Chars
		if est < 1 && m.Content != "" {
			est = 1
		}
		totalEst += est
		byRole[m.Role] += est
		prev := strings.ReplaceAll(m.Content, "\n", " ")
		if r := []rune(prev); len(r) > 60 {
			prev = string(r[:60])
		}
		sections = append(sections, map[string]any{
			"index":   i,
			"role":    m.Role,
			"chars":   m.Chars,
			"tokens":  est,
			"preview": prev,
		})
	}
	if sp.PromptTokens > 0 {
		totalEst = sp.PromptTokens
	}
	return map[string]any{
		"ok":                  true,
		"snapshot_id":         sp.ID,
		"id":                  sp.ID,
		"chat_id":             sp.ChatID,
		"mode":                sp.Mode,
		"source":              sp.Source,
		"model":               sp.Model,
		"created_at":          sp.Timestamp,
		"updated_at":          sp.Timestamp,
		"stage":               "finalize_conversation",
		"combined_text":       sp.ReplyPreview,
		"reply":               sp.ReplyFull,
		"message_count":       sp.MessageCount,
		"should_reply":        true,
		"built_messages":      built,
		"errors":              []string{},
		"latency":             map[string]any{"total": sp.TotalSeconds, "ttft": sp.TTFTSeconds},
		"token_estimate": map[string]any{
			"total_chars":      totalChars,
			"estimated_tokens": totalEst,
			"by_role":          byRole,
			"sections":         sections,
			"cached_tokens":    sp.CachedTokens,
			"cache_hit_pct":    sp.CacheHitPct,
		},
		"snapshot": sp,
	}
}

func (s *Server) handleSnapshots(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if q := r.URL.Query().Get("limit"); q != "" {
		if n, err := strconv.Atoi(q); err == nil && n > 0 {
			limit = n
		}
	}
	chatFilter := strings.TrimSpace(r.URL.Query().Get("chat_id"))
	raw := s.deps.Snapshots.List(limit)
	out := make([]map[string]any, 0, len(raw))
	for _, sp := range raw {
		if chatFilter != "" && sp.ChatID != chatFilter {
			continue
		}
		out = append(out, snapshotToPythonSummary(sp))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleLatestSnapshot(w http.ResponseWriter, r *http.Request) {
	chatFilter := strings.TrimSpace(r.URL.Query().Get("chat_id"))
	for _, sp := range s.deps.Snapshots.List(60) {
		if chatFilter == "" || sp.ChatID == chatFilter {
			if full, ok := s.deps.Snapshots.Get(sp.ID); ok {
				writeJSON(w, http.StatusOK, snapshotToPythonDetail(full))
				return
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) handleSnapshotDetail(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/snapshots/")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "missing id"})
		return
	}
	snap, ok := s.deps.Snapshots.Get(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "snapshot_not_found"})
		return
	}
	writeJSON(w, http.StatusOK, snapshotToPythonDetail(snap))
}

func (s *Server) handleModelSwitch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	var req struct {
		ChatID  string `json:"chat_id"`
		Profile string `json:"profile"`
		Target  string `json:"target"`
	}
	_ = readJSONBody(r, &req)
	choice := strings.TrimSpace(req.Target)
	if choice == "" {
		choice = strings.TrimSpace(req.Profile)
	}
	chatID := strings.TrimSpace(req.ChatID)
	if chatID != "" {
		next := choice
		if next == "" || next == "toggle" {
			cur, _ := s.deps.Config.PrimaryAndBackupRoutesForChat(chatID)
			if cur.Profile == "backup" {
				next = "main"
			} else {
				next = "backup"
			}
		}
		if err := s.deps.Config.SetChatProfile(chatID, next); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if s.deps.LLMClient != nil {
			s.deps.LLMClient.ResetCircuitBreaker()
		}
		active, _ := s.deps.Config.PrimaryAndBackupRoutesForChat(chatID)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":             true,
			"chat_id":        chatID,
			"profile":        active.Profile,
			"chat_override":  s.deps.Config.ChatProfile(chatID),
			"active_model":   active.Model,
			"model":          active.Model,
			"capabilities":   active.Capabilities,
			"chat_overrides": s.deps.Config.ListChatProfiles(),
		})
		return
	}

	next := choice
	if next == "" || next == "toggle" {
		if s.deps.Config.ActiveProfile() == "backup" {
			next = "main"
		} else {
			next = "backup"
		}
	}
	s.deps.Config.SetActiveProfile(next)
	if s.deps.LLMClient != nil {
		s.deps.LLMClient.ResetCircuitBreaker()
	}
	active, _ := s.deps.Config.PrimaryAndBackupRoutes()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"profile":        s.deps.Config.ActiveProfile(),
		"active_model":   active.Model,
		"model":          active.Model,
		"capabilities":   active.Capabilities,
		"chat_overrides": s.deps.Config.ListChatProfiles(),
	})
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	lines := 300
	if q := r.URL.Query().Get("lines"); q != "" {
		if n, err := strconv.Atoi(q); err == nil && n > 0 {
			lines = n
		}
	} else if q := r.URL.Query().Get("limit"); q != "" {
		if n, err := strconv.Atoi(q); err == nil && n > 0 {
			lines = n
		}
	}
	level := strings.TrimSpace(r.URL.Query().Get("level"))
	kw := strings.TrimSpace(r.URL.Query().Get("q"))

	if s.deps.Logger != nil {
		out, scanned, rel := s.deps.Logger.ReadTail(lines, level, kw)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":            true,
			"lines":         out,
			"total_scanned": scanned,
			"file":          rel,
		})
		return
	}

	// 兜底：无文件 Logger（如单测）时走内存缓冲
	recent := s.deps.Logs.Recent(lines)
	out := make([]string, 0, len(recent))
	lvlUp := strings.ToUpper(level)
	kwLow := strings.ToLower(kw)
	for _, it := range recent {
		row := RedactSecrets(it.Time + " | " + it.Level + " | " + it.Line)
		if lvlUp != "" && !strings.Contains(strings.ToUpper(row), lvlUp) {
			continue
		}
		if kwLow != "" && !strings.Contains(strings.ToLower(row), kwLow) {
			continue
		}
		out = append(out, row)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"lines":         out,
		"total_scanned": len(recent),
		"file":          "logs/yuki.log",
	})
}

func (s *Server) handleLogsStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "streaming unsupported"})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, unsub := s.deps.Logs.Subscribe()
	defer unsub()

	for _, entry := range s.deps.Logs.Recent(60) {
		b, _ := json.Marshal(entry)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
	}
	flusher.Flush()

	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case entry := <-ch:
			b, _ := json.Marshal(entry)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			flusher.Flush()
		case <-keepalive.C:
			_, _ = fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

func (s *Server) loadAllChats() (live map[string][]chatctx.HistoryEntry, legacy map[string][]chatctx.HistoryEntry) {
	live = map[string][]chatctx.HistoryEntry{}
	if s.deps.ListLiveChats != nil {
		live = s.deps.ListLiveChats()
	}
	legacy = map[string][]chatctx.HistoryEntry{}
	if s.deps.HistoryFile != "" {
		if raw, err := os.ReadFile(s.deps.HistoryFile); err == nil {
			_ = json.Unmarshal(raw, &legacy)
		}
	}
	return live, legacy
}

func (s *Server) handleChats(w http.ResponseWriter, _ *http.Request) {
	live, legacy := s.loadAllChats()
	merged := map[string][]chatctx.HistoryEntry{}
	for k, v := range legacy {
		merged[k] = v
	}
	for k, v := range live {
		merged[k] = v
	}
	out := make([]map[string]any, 0, len(merged))
	for id, entries := range merged {
		lastTime := ""
		preview := ""
		for i := len(entries) - 1; i >= 0; i-- {
			if entries[i].Role == "user" {
				preview = entries[i].Content
				if r := []rune(preview); len(r) > 120 {
					preview = string(r[:120])
				}
				lastTime = entries[i].Time
				break
			}
		}
		if lastTime == "" && len(entries) > 0 {
			lastTime = entries[len(entries)-1].Time
		}
		out = append(out, map[string]any{
			"chat_id":   id,
			"count":     len(entries),
			"last_time": lastTime,
			"preview":   preview,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return fmt.Sprint(out[i]["last_time"]) > fmt.Sprint(out[j]["last_time"])
	})
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleChatDetail(w http.ResponseWriter, r *http.Request) {
	chatID, _ := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/api/chats/"))
	if chatID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "missing chat_id"})
		return
	}
	if r.Method == http.MethodDelete {
		if s.deps.ClearLiveChat != nil {
			s.deps.ClearLiveChat(chatID)
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	limit := 100
	if q := r.URL.Query().Get("limit"); q != "" {
		if n, err := strconv.Atoi(q); err == nil && n > 0 {
			limit = n
		}
	}
	includeSys := r.URL.Query().Get("system") == "1" || r.URL.Query().Get("system") == "true"
	live, legacy := s.loadAllChats()
	entries, ok := live[chatID]
	if !ok {
		entries = legacy[chatID]
	}
	out := make([]map[string]any, 0, len(entries))
	for _, m := range entries {
		if !includeSys && m.Role == "system" {
			continue
		}
		out = append(out, map[string]any{"role": m.Role, "content": m.Content, "time": m.Time})
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "chat_id": chatID, "messages": out})
}

func (s *Server) handleSandboxSend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	if s.deps.RunSandbox == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "sandbox not configured"})
		return
	}
	var req SandboxRequest
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json"})
		return
	}
	if strings.TrimSpace(req.Message) == "" && strings.TrimSpace(req.Text) != "" {
		req.Message = req.Text
	}
	if !strings.HasPrefix(strings.TrimSpace(req.ChatID), "webui_sandbox") {
		req.ChatID = "webui_sandbox"
	}
	if strings.TrimSpace(req.Mode) == "" {
		req.Mode = "master_private"
	}
	if strings.TrimSpace(req.Speaker) == "" {
		req.Speaker = s.deps.Config.GetMasterName()
	}
	if !req.IceBreak && strings.TrimSpace(req.Message) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "消息不能为空"})
		return
	}
	resp, err := s.deps.RunSandbox(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"reply":         resp.Reply,
		"model":         resp.Model,
		"ttft_sec":      resp.TTFTSeconds,
		"total_sec":     resp.TotalSeconds,
		"cache_hit_pct": resp.CacheHitPct,
		"result":        resp,
	})
}

func (s *Server) handleMaidTasks(w http.ResponseWriter, r *http.Request) {
	limit := 20
	if q := r.URL.Query().Get("limit"); q != "" {
		if n, err := strconv.Atoi(q); err == nil && n > 0 {
			limit = n
		}
	}
	var tasks []maid.TaskStatusSummary
	if s.deps.Maid != nil {
		tasks = s.deps.Maid.ListStatus(limit)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tasks": tasks})
}

func (s *Server) handleMaidDelegate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	if s.deps.Maid == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "maid harness unavailable"})
		return
	}
	if s.deps.NoNapCat {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "纯沙盒模式（--no-napcat）下禁止向宿主 tasks/dsh 派发真实小女仆任务"})
		return
	}
	var req struct {
		ChatID string `json:"chat_id"`
		Mode   string `json:"mode"`
		Goal   string `json:"goal"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json"})
		return
	}
	if strings.TrimSpace(req.Goal) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "任务目标不能为空"})
		return
	}
	if s.deps.TestGroup > 0 {
		req.ChatID = strconv.FormatInt(s.deps.TestGroup, 10)
		req.Mode = "group"
	} else {
		if req.ChatID == "" {
			req.ChatID = strconv.FormatInt(s.deps.Config.GetMasterQQ(), 10)
		}
		if req.Mode == "" {
			req.Mode = "master_private"
		}
	}
	id, dup, err := s.deps.Maid.Delegate(req.ChatID, req.Mode, req.Goal)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "task_id": id, "duplicate": dup})
}

func (s *Server) handleMaidCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	if s.deps.Maid == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "maid harness unavailable"})
		return
	}
	if s.deps.NoNapCat {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "纯沙盒模式下禁止操作真实宿主小女仆进程"})
		return
	}
	var req struct {
		TaskID string `json:"task_id"`
	}
	_ = readJSONBody(r, &req)
	canceled, err := s.deps.Maid.Cancel(req.TaskID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "canceled": canceled})
}

func (s *Server) handleMaidResume(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	if s.deps.Maid == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "maid harness unavailable"})
		return
	}
	if s.deps.NoNapCat {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "纯沙盒模式下禁止向宿主派发真实小女仆任务"})
		return
	}
	var req struct {
		TaskID string `json:"task_id"`
		Goal   string `json:"goal"`
		ChatID string `json:"chat_id"`
		Mode   string `json:"mode"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json"})
		return
	}
	newID, sid, err := s.deps.Maid.Resume(req.TaskID, req.ChatID, req.Mode, req.Goal)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "task_id": newID, "session_id": sid})
}

func (s *Server) handleMaidDetail(w http.ResponseWriter, r *http.Request) {
	if s.deps.Maid == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "maid harness unavailable"})
		return
	}
	tid := strings.TrimSpace(r.URL.Query().Get("task_id"))
	detail, err := s.deps.Maid.ReadTaskDetail(tid)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "task": detail})
}

func (s *Server) handleDiaries(w http.ResponseWriter, r *http.Request) {
	if s.deps.Memory == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "total": 0, "count": 0, "offset": 0, "items": []any{}})
		return
	}
	if r.Method == http.MethodPost {
		var req struct {
			Scope   string `json:"scope"`
			Content string `json:"content"`
		}
		if err := readJSONBody(r, &req); err != nil || strings.TrimSpace(req.Content) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "日记内容不能为空"})
			return
		}
		if req.Scope == "" {
			req.Scope = "shared"
		}
		if err := s.deps.Memory.UpsertDiary(memory.DiaryRecord{
			Scope: req.Scope, Content: strings.TrimSpace(req.Content), SummaryTime: time.Now().Format("2006-01-02 15:04"),
		}); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	scope := strings.TrimSpace(r.URL.Query().Get("scope"))
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	limit := 100
	if ls := r.URL.Query().Get("limit"); ls != "" {
		if n, err := strconv.Atoi(ls); err == nil && n > 0 && n <= 300 {
			limit = n
		}
	}
	offset := 0
	if osStr := r.URL.Query().Get("offset"); osStr != "" {
		if n, err := strconv.Atoi(osStr); err == nil && n >= 0 {
			offset = n
		}
	}
	rows, err := s.deps.Memory.ListDiaries(scope, q, limit+offset)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if offset < len(rows) {
		rows = rows[offset:]
	} else {
		rows = nil
	}
	if len(rows) > limit {
		rows = rows[:limit]
	}
	items := make([]map[string]any, 0, len(rows))
	for _, d := range rows {
		chatID := d.Scope
		if strings.HasPrefix(chatID, "group:") {
			chatID = strings.TrimPrefix(chatID, "group:")
		} else if strings.HasPrefix(chatID, "private:") {
			chatID = strings.TrimPrefix(chatID, "private:")
		}
		items = append(items, map[string]any{
			"id":        d.ID,
			"text":      d.Content,
			"content":   d.Content,
			"time":      d.SummaryTime,
			"timestamp": d.CreatedAt,
			"scope":     d.Scope,
			"chat_id":   chatID,
			"status":    "active",
			"type":      "diary",
		})
	}
	total := s.deps.Memory.Stats().Diaries
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "total": total, "count": len(items), "offset": offset, "items": items})
}

func formatScopeLabel(sc string) string {
	if strings.HasPrefix(sc, "group:") {
		return "群 " + strings.TrimPrefix(sc, "group:")
	}
	if strings.HasPrefix(sc, "private:") {
		return "私聊 " + strings.TrimPrefix(sc, "private:")
	}
	if sc == "" || sc == "global" {
		return "全局"
	}
	return sc
}

var profileCategories = []map[string]string{
	{"key": "preferences", "label": "喜好"},
	{"key": "dislikes", "label": "讨厌"},
	{"key": "habits", "label": "习惯"},
	{"key": "traits", "label": "性格特点"},
	{"key": "facts", "label": "经历与事实"},
	{"key": "notes", "label": "其他备注"},
}

func (s *Server) handleProfiles(w http.ResponseWriter, r *http.Request) {
	if s.deps.Memory == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "profiles": []any{}, "total": 0, "filtered_total": 0, "scopes": []any{}, "upcoming_birthdays": []any{}, "categories": profileCategories})
		return
	}
	if r.Method == http.MethodPost {
		var req map[string]any
		if err := readJSONBody(r, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json"})
			return
		}
		action := strings.ToLower(strings.TrimSpace(fmt.Sprint(req["action"])))
		if action == "" || action == "<nil>" {
			action = "upsert"
		}
		switch action {
		case "delete", "remove":
			sc := strings.TrimSpace(fmt.Sprint(req["scope"]))
			uid := strings.TrimSpace(fmt.Sprint(req["user_id"]))
			if uid == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "缺少 user_id"})
				return
			}
			_ = s.deps.Memory.DeleteProfile(sc, uid)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已删除档案"})
		case "persona_delete":
			sc := strings.TrimSpace(fmt.Sprint(req["scope"]))
			uid := strings.TrimSpace(fmt.Sprint(req["user_id"]))
			imgID := strings.TrimSpace(fmt.Sprint(req["image_id"]))
			if uid == "" || uid == "<nil>" || imgID == "" || imgID == "<nil>" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "缺少 user_id 或 image_id"})
				return
			}
			removedRel, err := s.deps.Memory.DeletePersonaImage(sc, uid, imgID)
			if err != nil {
				writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			if removedRel != "" && strings.HasPrefix(normalizeMediaRelPath(removedRel), "data/user_personas/") {
				_ = os.Remove(filepath.Join(s.deps.ProjectRoot, filepath.FromSlash(normalizeMediaRelPath(removedRel))))
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已删除人设参考图"})
		case "upsert", "save", "add":
			sc := strings.TrimSpace(fmt.Sprint(req["scope"]))
			uid := strings.TrimSpace(fmt.Sprint(req["user_id"]))
			origScope := strings.TrimSpace(fmt.Sprint(req["orig_scope"]))
			origUID := strings.TrimSpace(fmt.Sprint(req["orig_user_id"]))
			if origScope == "<nil>" {
				origScope = ""
			}
			if origUID == "<nil>" {
				origUID = ""
			}
			if uid == "" || uid == "<nil>" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "user_id 不能为空"})
				return
			}
			if sc == "" || sc == "<nil>" {
				sc = "global"
			}
			if origScope == "" {
				origScope = sc
			}
			if origUID == "" {
				origUID = uid
			}
			p := memory.UserProfile{
				UserID:      uid,
				Scope:       sc,
				PrimaryName: strings.TrimSpace(fmt.Sprint(req["primary_name"])),
				Aliases:     toStringSlice(req["aliases"]),
				Birthday:    strings.TrimSpace(fmt.Sprint(req["birthday"])),
				Preferences: toStringSlice(req["preferences"]),
				Dislikes:    toStringSlice(req["dislikes"]),
				Habits:      toStringSlice(req["habits"]),
				Traits:      toStringSlice(req["traits"]),
				Facts:       toStringSlice(req["facts"]),
				Notes:       toStringSlice(req["notes"]),
				LastSeen:    time.Now().Format("2006-01-02 15:04"),
			}
			if p.PrimaryName == "<nil>" {
				p.PrimaryName = ""
			}
			if p.Birthday == "<nil>" {
				p.Birthday = ""
			}
			saved, merged, err := s.deps.Memory.MergeOrMigrateProfile(origScope, origUID, sc, uid, &p)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			msg := "档案已保存"
			if origUID != uid || origScope != sc {
				if merged {
					msg = fmt.Sprintf("已将原档案迁移并无损合并至 QQ %s（保留原有记录与人设图）", uid)
				} else {
					msg = fmt.Sprintf("已将 QQ 号更新为 %s 并迁移原档案", uid)
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg, "profile": saved, "merged": merged})
		case "bind_qq":
			sc := strings.TrimSpace(fmt.Sprint(req["scope"]))
			srcUID := strings.TrimSpace(fmt.Sprint(req["user_id"]))
			targetQQ := strings.TrimSpace(fmt.Sprint(req["target_qq"]))
			if srcUID == "" || srcUID == "<nil>" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "缺少原档案标识 user_id"})
				return
			}
			if !memory.IsNumericQQ(targetQQ) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请输入有效的纯数字 QQ 号（至少 5 位数字）"})
				return
			}
			if sc == "" || sc == "<nil>" {
				sc = "global"
			}
			saved, merged, err := s.deps.Memory.MergeOrMigrateProfile(sc, srcUID, sc, targetQQ, nil)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			msg := fmt.Sprintf("已绑定到真实 QQ %s", targetQQ)
			if merged {
				msg = fmt.Sprintf("已无损合并到已有 QQ %s 档案（保留全部记录与人设图）", targetQQ)
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg, "profile": saved, "merged": merged})
		case "sync_group_members":
			if s.deps.GetGroupMembers == nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "当前未接入 OneBot 群成员接口（可能处于离线/无 NapCat 模式）"})
				return
			}
			sc := strings.TrimSpace(fmt.Sprint(req["scope"]))
			if sc == "<nil>" {
				sc = ""
			}
			createMissing := true
			if rawCM, hasCM := req["create_missing"]; hasCM {
				if b, ok := rawCM.(bool); ok {
					createMissing = b
				} else {
					sVal := strings.ToLower(strings.TrimSpace(fmt.Sprint(rawCM)))
					if sVal == "false" || sVal == "0" || sVal == "no" {
						createMissing = false
					}
				}
			}
			targetGroups := s.resolveSyncGroupIDs(sc)
			if len(targetGroups) == 0 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "未找到可同步的群号（请先选择一个群作用域，或在配置中启用目标群）"})
				return
			}
			var results []memory.SyncGroupMembersResult
			var failed []string
			totalMembers, totalMatched, totalUpdated, totalCreated := 0, 0, 0, 0
			for _, gid := range targetGroups {
				gCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
				members, err := s.deps.GetGroupMembers(gCtx, gid, true)
				cancel()
				if err != nil {
					failed = append(failed, fmt.Sprintf("群 %d: %v", gid, err))
					continue
				}
				sr, err := s.deps.Memory.SyncGroupMembersToProfiles(strconv.FormatInt(gid, 10), members, createMissing)
				if err != nil {
					failed = append(failed, fmt.Sprintf("群 %d: %v", gid, err))
					continue
				}
				results = append(results, sr)
				totalMembers += sr.TotalMembers
				totalMatched += sr.MatchedCount
				totalUpdated += sr.UpdatedCount
				totalCreated += sr.CreatedCount
			}
			if len(results) == 0 && len(failed) > 0 {
				writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "同步群成员失败：" + strings.Join(failed, "；")})
				return
			}
			msg := fmt.Sprintf("已同步 %d 个群（共 %d 名成员）：自动绑定/合并未绑QQ档案 %d 条，更新群昵称 %d 条，新建 QQ 档案 %d 条",
				len(results), totalMembers, totalMatched, totalUpdated, totalCreated)
			if len(failed) > 0 {
				msg += fmt.Sprintf("（另有 %d 个群拉取失败）", len(failed))
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":            true,
				"message":       msg,
				"results":       results,
				"failed":        failed,
				"total_members": totalMembers,
				"matched_count": totalMatched,
				"updated_count": totalUpdated,
				"created_count": totalCreated,
			})
		case "cleanup":
			sc := strings.TrimSpace(fmt.Sprint(req["scope"]))
			if sc == "<nil>" {
				sc = ""
			}
			mergedCnt, err := s.deps.Memory.CleanupDuplicateProfiles(sc)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			msg := fmt.Sprintf("整理完成：自动合并了 %d 条重复/未绑QQ档案", mergedCnt)
			if mergedCnt == 0 {
				msg = "整理完成：没有发现可自动合并的重复档案（若仍有待绑QQ，可点击「同步群成员 QQ」自动匹配）"
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg, "merged": mergedCnt})
		default:
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "操作已完成"})
		}
		return
	}

	scopeQ := strings.TrimSpace(r.URL.Query().Get("scope"))
	kw := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	all, err := s.deps.Memory.ListProfiles("", 500)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	scopeCounts := map[string]int{}
	for _, p := range all {
		if p.Scope != "" {
			scopeCounts[p.Scope]++
		}
	}
	scopes := make([]map[string]any, 0, len(scopeCounts))
	for sc, cnt := range scopeCounts {
		scopes = append(scopes, map[string]any{"scope": sc, "label": formatScopeLabel(sc), "count": cnt})
	}
	sort.Slice(scopes, func(i, j int) bool { return fmt.Sprint(scopes[i]["scope"]) < fmt.Sprint(scopes[j]["scope"]) })

	filtered := make([]map[string]any, 0, len(all))
	for _, p := range all {
		if scopeQ != "" && p.Scope != scopeQ {
			continue
		}
		if kw != "" {
			hay := strings.ToLower(p.UserID + " " + p.PrimaryName + " " + strings.Join(p.Aliases, " ") + " " +
				strings.Join(p.Preferences, " ") + " " + strings.Join(p.Traits, " ") + " " + strings.Join(p.Facts, " ") + " " + strings.Join(p.Notes, " "))
			if !strings.Contains(hay, kw) {
				continue
			}
		}
		detailCount := len(p.Preferences) + len(p.Dislikes) + len(p.Habits) + len(p.Traits) + len(p.Facts) + len(p.Notes)
		if p.Birthday != "" {
			detailCount++
		}
		personaViews := make([]map[string]any, 0, len(p.PersonaImages))
		for _, pi := range p.PersonaImages {
			rel := normalizeMediaRelPath(pi.Path)
			imgURL := ""
			if rel != "" {
				imgURL = "/api/media?path=" + url.QueryEscape(rel)
			}
			personaViews = append(personaViews, map[string]any{
				"id":        pi.ID,
				"path":      rel,
				"note":      pi.Note,
				"added_at":  pi.AddedAt,
				"image_url": imgURL,
			})
		}
		filtered = append(filtered, map[string]any{
			"profile_key":       p.ProfileKey,
			"user_id":           p.UserID,
			"scope":             p.Scope,
			"scope_label":       formatScopeLabel(p.Scope),
			"primary_name":      p.PrimaryName,
			"aliases":           nonNilSlice(p.Aliases),
			"birthday":          p.Birthday,
			"birthday_note":     "",
			"preferences":       nonNilSlice(p.Preferences),
			"dislikes":          nonNilSlice(p.Dislikes),
			"habits":            nonNilSlice(p.Habits),
			"traits":            nonNilSlice(p.Traits),
			"facts":             nonNilSlice(p.Facts),
			"notes":             nonNilSlice(p.Notes),
			"persona_images":    personaViews,
			"persona_count":     len(personaViews),
			"detail_count":      detailCount,
			"interaction_count": p.InteractionCount,
			"last_seen":         p.LastSeen,
			"pending_qq":        !memory.IsNumericQQ(p.UserID),
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"profiles":           filtered,
		"items":              all,
		"total":              len(all),
		"filtered_total":     len(filtered),
		"scopes":             scopes,
		"upcoming_birthdays": []any{},
		"categories":         profileCategories,
		"config": map[string]any{
			"enabled":                 true,
			"auto_extract":            true,
			"cross_group":             true,
			"max_profiles":            5,
			"max_items_per_user":      10,
			"birthday_lookahead_days": 3,
		},
	})
}

func (s *Server) resolveSyncGroupIDs(scope string) []int64 {
	scope = strings.TrimSpace(scope)
	seen := map[int64]bool{}
	var out []int64
	addID := func(id int64) {
		if id > 0 && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	if strings.HasPrefix(scope, "group:") {
		if gid, err := strconv.ParseInt(strings.TrimPrefix(scope, "group:"), 10, 64); err == nil {
			addID(gid)
		}
		return out
	}
	if gid, err := strconv.ParseInt(scope, 10, 64); err == nil && gid > 0 {
		addID(gid)
		return out
	}
	if s.deps.Config != nil {
		for _, g := range s.deps.Config.GetTargetConfig().Groups {
			addID(g)
		}
	}
	if s.deps.Memory != nil {
		if all, err := s.deps.Memory.ListProfiles("", 1000); err == nil {
			for _, p := range all {
				if strings.HasPrefix(p.Scope, "group:") {
					if gid, err := strconv.ParseInt(strings.TrimPrefix(p.Scope, "group:"), 10, 64); err == nil {
						addID(gid)
					}
				}
			}
		}
	}
	return out
}

func (s *Server) handleProfileGroupMembers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	if s.deps.GetGroupMembers == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "当前未接入 OneBot 群成员接口（可能处于离线模式）"})
		return
	}
	rawScope := strings.TrimSpace(r.URL.Query().Get("scope"))
	rawGroup := strings.TrimSpace(r.URL.Query().Get("group_id"))
	if rawGroup == "" && strings.HasPrefix(rawScope, "group:") {
		rawGroup = strings.TrimPrefix(rawScope, "group:")
	}
	gid, err := strconv.ParseInt(rawGroup, 10, 64)
	if err != nil || gid <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请提供有效的群作用域（group:群号）"})
		return
	}
	refresh := r.URL.Query().Get("refresh") == "1" || strings.EqualFold(r.URL.Query().Get("refresh"), "true")
	gCtx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	members, err := s.deps.GetGroupMembers(gCtx, gid, refresh)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "拉取群成员失败：" + err.Error()})
		return
	}
	views := make([]map[string]any, 0, len(members))
	for _, m := range members {
		views = append(views, map[string]any{
			"user_id":      m.UserID,
			"nickname":     m.Nickname,
			"card":         m.Card,
			"display_name": m.DisplayName(),
			"role":         m.Role,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"scope":    fmt.Sprintf("group:%d", gid),
		"group_id": strconv.FormatInt(gid, 10),
		"total":    len(views),
		"members":  views,
	})
}

func (s *Server) handlePersonaUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	if err := r.ParseMultipartForm(12 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "multipart 解析失败"})
		return
	}
	file, header, err := r.FormFile("files")
	if err != nil {
		file, header, err = r.FormFile("file")
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "缺少图片文件"})
		return
	}
	defer file.Close()
	scope := strings.TrimSpace(r.FormValue("scope"))
	uid := strings.TrimSpace(r.FormValue("user_id"))
	primaryName := strings.TrimSpace(r.FormValue("primary_name"))
	note := strings.TrimSpace(r.FormValue("note"))
	if uid == "" {
		uid = "unknown"
	}
	ext := strings.ToLower(filepath.Ext(header.Filename))
	if ext == "" {
		ext = ".png"
	}
	data, err := io.ReadAll(io.LimitReader(file, 10<<20))
	if err != nil || len(data) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "读取图片失败"})
		return
	}
	safeUID := strings.NewReplacer(":", "_", "/", "_", "\\", "_", " ", "_").Replace(uid)
	relPath := filepath.ToSlash(filepath.Join("data", "user_personas", fmt.Sprintf("%s_%d%s", safeUID, time.Now().UnixNano(), ext)))
	absPath := filepath.Join(s.deps.ProjectRoot, filepath.FromSlash(relPath))
	_ = os.MkdirAll(filepath.Dir(absPath), 0o755)
	if err := os.WriteFile(absPath, data, 0o644); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	var updatedProf any
	if s.deps.Memory != nil && uid != "unknown" {
		if prof, pErr := s.deps.Memory.AddPersonaImage(scope, uid, primaryName, memory.PersonaImage{
			ID:      fmt.Sprintf("pi_%d", time.Now().UnixNano()),
			Path:    relPath,
			Note:    note,
			AddedAt: time.Now().Format("2006-01-02 15:04"),
		}); pErr == nil && prof != nil {
			updatedProf = map[string]any{
				"profile_key":  prof.ProfileKey,
				"scope":        prof.Scope,
				"user_id":      prof.UserID,
				"primary_name": prof.PrimaryName,
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"path":      relPath,
		"image_url": "/api/media?path=" + url.QueryEscape(relPath),
		"profile":   updatedProf,
		"message":   "人设参考图已上传并入库",
	})
}

func (s *Server) loadStickerEmotions() (base, custom, all []string) {
	base = append([]string(nil), baseStickerEmotions...)
	emoPath := filepath.Join(s.deps.ProjectRoot, "data", "sticker_emotions.json")
	if raw, err := os.ReadFile(emoPath); err == nil {
		var parsed struct {
			Custom []string `json:"custom"`
		}
		if json.Unmarshal(raw, &parsed) == nil {
			for _, e := range parsed.Custom {
				if t := strings.TrimSpace(e); t != "" {
					custom = append(custom, t)
				}
			}
		}
	}
	seen := map[string]bool{}
	for _, e := range append(append([]string(nil), base...), custom...) {
		if !seen[e] {
			seen[e] = true
			all = append(all, e)
		}
	}
	return base, nonNilSlice(custom), all
}

func normalizeMediaRelPath(raw string) string {
	norm := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	for _, anchor := range []string{"data/", "output/", "assets/"} {
		if idx := strings.Index(norm, anchor); idx >= 0 {
			return norm[idx:]
		}
	}
	return strings.TrimPrefix(norm, "./")
}

func (s *Server) stickerToPythonItem(st memory.StickerRecord) map[string]any {
	rel := normalizeMediaRelPath(st.Path)
	imgURL := ""
	exists := false
	if rel != "" {
		imgURL = "/api/media?path=" + url.QueryEscape(rel)
		if s.deps.ProjectRoot != "" {
			if _, err := os.Stat(filepath.Join(s.deps.ProjectRoot, filepath.FromSlash(rel))); err == nil {
				exists = true
			}
		}
	}
	return map[string]any{
		"id":              st.ID,
		"emotion":         st.Emotion,
		"description":     st.Description,
		"tags":            nonNilSlice(st.Tags),
		"usage_scenarios": nonNilSlice(st.Scenarios),
		"image_url":       imgURL,
		"path":            rel,
		"exists":          exists,
		"heat":            st.Heat,
		"use_count":       int(st.Heat),
		"last_used":       "",
	}
}

func (s *Server) handleStickers(w http.ResponseWriter, r *http.Request) {
	_, _, allEmos := s.loadStickerEmotions()
	if s.deps.Memory == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "total": 0, "count": 0, "items": []any{}, "emotions": allEmos})
		return
	}
	emo := strings.TrimSpace(r.URL.Query().Get("emotion"))
	rows, err := s.deps.Memory.ListStickers(emo, 2000)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	items := make([]map[string]any, 0, len(rows))
	for _, st := range rows {
		items = append(items, s.stickerToPythonItem(st))
	}
	total := s.deps.Memory.Stats().Stickers
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "total": total, "count": len(items), "items": items, "emotions": allEmos,
	})
}

func (s *Server) handleStickerEmotions(w http.ResponseWriter, r *http.Request) {
	base, custom, all := s.loadStickerEmotions()
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "base": base, "custom": custom, "all": all})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	var req struct {
		Action string `json:"action"`
		Name   string `json:"name"`
	}
	if err := readJSONBody(r, &req); err != nil || strings.TrimSpace(req.Name) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "情绪名称不能为空"})
		return
	}
	name := strings.TrimSpace(req.Name)
	nextCustom := make([]string, 0, len(custom)+1)
	if strings.ToLower(req.Action) == "remove" || strings.ToLower(req.Action) == "delete" {
		for _, c := range custom {
			if c != name {
				nextCustom = append(nextCustom, c)
			}
		}
	} else {
		nextCustom = append(nextCustom, custom...)
		found := false
		for _, e := range all {
			if e == name {
				found = true
				break
			}
		}
		if !found {
			nextCustom = append(nextCustom, name)
		}
	}
	emoPath := filepath.Join(s.deps.ProjectRoot, "data", "sticker_emotions.json")
	if err := atomicWriteJSON(emoPath, map[string]any{"custom": nextCustom}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if s.deps.OnPromptsReload != nil {
		s.deps.OnPromptsReload()
	}
	base, custom, all = s.loadStickerEmotions()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "base": base, "custom": custom, "all": all, "message": "情绪列表已更新"})
}

func (s *Server) handleStickerUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || s.deps.Memory == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "bad request"})
		return
	}
	var req struct {
		ID             string   `json:"id"`
		Emotion        string   `json:"emotion"`
		Description    string   `json:"description"`
		Tags           []string `json:"tags"`
		UsageScenarios []string `json:"usage_scenarios"`
	}
	if err := readJSONBody(r, &req); err != nil || req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid payload"})
		return
	}
	if err := s.deps.Memory.UpdateStickerMeta(req.ID, req.Emotion, req.Description, req.Tags, req.UsageScenarios, true); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "标签已更新"})
}

func (s *Server) handleStickerDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || s.deps.Memory == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "bad request"})
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := readJSONBody(r, &req); err != nil || req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "missing id"})
		return
	}
	if err := s.deps.Memory.DeleteSticker(req.ID); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已删除表情包"})
}

func (s *Server) handleStickerUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || s.deps.Memory == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "bad request"})
		return
	}
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "解析上传表单失败"})
		return
	}
	var fileHeaders []*multipart.FileHeader
	if r.MultipartForm != nil {
		fileHeaders = append(fileHeaders, r.MultipartForm.File["files"]...)
		if len(fileHeaders) == 0 {
			fileHeaders = append(fileHeaders, r.MultipartForm.File["file"]...)
		}
	}
	if len(fileHeaders) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "没有收到文件（表单字段名 files）"})
		return
	}
	const maxUploadFiles = 10
	if len(fileHeaders) > maxUploadFiles {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": fmt.Sprintf("一次最多上传 %d 张", maxUploadFiles)})
		return
	}

	manualEmo := strings.TrimSpace(r.FormValue("emotion"))
	manualDesc := strings.TrimSpace(r.FormValue("description"))
	_, _, allEmos := s.loadStickerEmotions()

	results := make([]map[string]any, 0, len(fileHeaders))
	okCount := 0
	for _, hdr := range fileHeaders {
		res := s.processUploadedSticker(r.Context(), hdr, manualEmo, manualDesc, allEmos)
		if ok, _ := res["ok"].(bool); ok {
			okCount++
		}
		results = append(results, res)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       okCount == len(results) && okCount > 0,
		"ok_count": okCount,
		"total":    len(results),
		"results":  results,
	})
}

func (s *Server) processUploadedSticker(ctx context.Context, hdr *multipart.FileHeader, manualEmo, manualDesc string, allEmos []string) map[string]any {
	const maxStickerBytes = 10 << 20
	fail := func(msg string) map[string]any {
		return map[string]any{"ok": false, "filename": hdr.Filename, "error": msg}
	}

	f, err := hdr.Open()
	if err != nil {
		return fail("打开上传文件失败：" + err.Error())
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxStickerBytes+1))
	if err != nil {
		return fail("读取图片失败：" + err.Error())
	}
	if len(data) == 0 {
		return fail("空文件")
	}
	if len(data) > maxStickerBytes {
		return fail("图片超过 10MB")
	}

	ext, mimeType, ok := media.DetectStickerImageFormat(data, hdr.Filename)
	if !ok {
		return fail("仅支持 png/jpg/gif/webp 图片")
	}

	sum := md5.Sum(data)
	md5Hex := hex.EncodeToString(sum[:])
	relPath := filepath.ToSlash(filepath.Join("data", "stickers", md5Hex+ext))
	absPath := filepath.Join(s.deps.ProjectRoot, filepath.FromSlash(relPath))

	if existing, _ := s.deps.Memory.FindStickerByPath(relPath); existing != nil {
		if _, statErr := os.Stat(absPath); statErr == nil {
			return map[string]any{
				"ok":           true,
				"filename":     hdr.Filename,
				"id":           existing.ID,
				"path":         relPath,
				"deduplicated": true,
				"item":         s.stickerToPythonItem(*existing),
			}
		}
	}

	emo := manualEmo
	desc := manualDesc
	var tags, scenarios []string
	if desc == "" {
		if s.stickerVision == nil {
			return fail("未初始化视觉打标服务")
		}
		vCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		analysis, aErr := s.stickerVision.AnalyzeStickerMeta(vCtx, data, mimeType, allEmos)
		cancel()
		if aErr != nil {
			return fail("视觉打标失败：" + aErr.Error())
		}
		if emo == "" {
			emo = analysis.Emotion
		}
		desc = analysis.Description
		tags = analysis.Tags
		scenarios = analysis.UsageScenarios
	}
	if emo == "" {
		emo = "中性"
	}

	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		return fail("创建表情包目录失败：" + err.Error())
	}
	if err := os.WriteFile(absPath, data, 0o644); err != nil {
		return fail("保存图片失败：" + err.Error())
	}

	st := memory.StickerRecord{
		ID:          "stk_" + md5Hex[:16],
		Path:        relPath,
		Emotion:     emo,
		Description: desc,
		Tags:        tags,
		Scenarios:   scenarios,
		Source:      "webui_upload",
	}
	if err := s.deps.Memory.UpsertSticker(st); err != nil {
		return fail("写入图库失败：" + err.Error())
	}
	log.Printf("[WebUI] 已上传表情包 %s (%s) → %s | %s", hdr.Filename, st.ID, st.Emotion, st.Description)
	return map[string]any{
		"ok":       true,
		"filename": hdr.Filename,
		"id":       st.ID,
		"path":     relPath,
		"item":     s.stickerToPythonItem(st),
	}
}

func (s *Server) handleJargon(w http.ResponseWriter, r *http.Request) {
	if s.deps.Memory == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "chat_ids": []string{}, "jargons": []any{}, "items": []any{}})
		return
	}
	if r.Method == http.MethodPost {
		var req struct {
			Action   string  `json:"action"`
			ID       int64   `json:"id"`
			ChatID   string  `json:"chat_id"`
			Content  string  `json:"content"`
			Meaning  *string `json:"meaning"`
			Enabled  *bool   `json:"enabled"`
			Locked   *bool   `json:"locked"`
			IsJargon *bool   `json:"is_jargon"`
			Status   *string `json:"status"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid payload"})
			return
		}
		switch strings.ToLower(strings.TrimSpace(req.Action)) {
		case "jargon_delete", "delete":
			if err := s.deps.Memory.DeleteJargon(req.ID); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": true, "message": "黑话已删除"})
		case "jargon_upsert":
			meaningVal := ""
			if req.Meaning != nil {
				meaningVal = strings.TrimSpace(*req.Meaning)
			}
			if strings.TrimSpace(req.ChatID) == "" || strings.TrimSpace(req.Content) == "" || meaningVal == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "群号、词条与释义均不能为空"})
				return
			}
			t := true
			en := true
			if req.Enabled != nil {
				en = *req.Enabled
			}
			lk := true
			if req.Locked != nil {
				lk = *req.Locked
			}
			rec := memory.JargonRecord{
				ChatID:   strings.TrimSpace(req.ChatID),
				Content:  strings.TrimSpace(req.Content),
				Meaning:  meaningVal,
				Count:    1,
				IsJargon: &t,
				Enabled:  en,
				Locked:   lk,
			}
			if err := s.deps.Memory.UpsertJargon(rec); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已保存黑话「" + rec.Content + "」"})
		case "jargon_recheck":
			firstTh := 4
			if s.deps.Config != nil {
				if th := s.deps.Config.GetJargonConfig().InferThresholds; len(th) > 0 && th[0] > 0 {
					firstTh = th[0]
				}
			}
			if err := s.deps.Memory.ResetJargonForRecheck(req.ID, firstTh); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			if s.deps.TriggerJargonInfer != nil {
				n, err := s.deps.TriggerJargonInfer(r.Context())
				if err != nil {
					writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已重置为待推断，立刻推断遇到小状况：" + err.Error()})
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{"ok": true, "updated": n, "message": fmt.Sprintf("重新推断完成（共处理 %d 条）", n)})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已重置为待推断，后台将自动重新推断"})
		case "jargon_infer_now":
			if s.deps.TriggerJargonInfer == nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "黑话推断器未就绪"})
				return
			}
			n, err := s.deps.TriggerJargonInfer(r.Context())
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "推断失败：" + err.Error()})
				return
			}
			if n == 0 {
				writeJSON(w, http.StatusOK, map[string]any{"ok": true, "updated": 0, "message": "当前没有达到首阈值的「积累中」待推断词条（普通词可点单条「重新推断」）"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "updated": n, "message": fmt.Sprintf("已立刻完成 %d 条达标词条的推断", n)})
		default:
			stVal := req.Status
			if stVal == nil && req.IsJargon != nil {
				s2 := "not_jargon"
				if *req.IsJargon {
					s2 = "jargon"
				}
				stVal = &s2
			}
			if err := s.deps.Memory.PatchJargon(req.ID, req.Meaning, req.Enabled, req.Locked, stVal); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "黑话已更新"})
		}
		return
	}

	chatID := strings.TrimSpace(r.URL.Query().Get("chat_id"))
	statusQ := strings.TrimSpace(r.URL.Query().Get("status"))
	kw := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	rows, err := s.deps.Memory.ListJargon(chatID, 250)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	chatSet := map[string]bool{}
	for _, g := range s.deps.Config.GetTargetConfig().Groups {
		chatSet[strconv.FormatInt(g, 10)] = true
	}
	jargons := make([]map[string]any, 0, len(rows))
	for _, j := range rows {
		if j.ChatID != "" {
			chatSet[j.ChatID] = true
		}
		rowStatus := "pending"
		if j.IsJargon != nil {
			if *j.IsJargon {
				rowStatus = "jargon"
			} else {
				rowStatus = "not_jargon"
			}
		}
		if statusQ == "jargon" && rowStatus != "jargon" {
			continue
		}
		if statusQ == "not_jargon" && rowStatus != "not_jargon" {
			continue
		}
		if statusQ == "pending" && rowStatus != "pending" {
			continue
		}
		if statusQ == "disabled" && j.Enabled {
			continue
		}
		if kw != "" && !strings.Contains(strings.ToLower(j.Content+" "+j.Meaning), kw) {
			continue
		}
		jargons = append(jargons, map[string]any{
			"id":          j.ID,
			"chat_id":     j.ChatID,
			"content":     j.Content,
			"meaning":     j.Meaning,
			"raw_content": j.Content,
			"count":       j.Count,
			"status":      rowStatus,
			"is_jargon":   j.IsJargon,
			"is_complete": j.Meaning != "",
			"enabled":     j.Enabled,
			"locked":      j.Locked,
		})
	}
	chatIDs := make([]string, 0, len(chatSet))
	for cid := range chatSet {
		chatIDs = append(chatIDs, cid)
	}
	sort.Strings(chatIDs)
	jCfg := s.deps.Config.GetJargonConfig()
	thresholds := jCfg.InferThresholds
	if len(thresholds) == 0 {
		thresholds = []int{4, 8, 25, 100}
	}
	maxPT := jCfg.MaxPerTurn
	if maxPT <= 0 {
		maxPT = 3
	}
	cdSec := jCfg.CooldownSeconds
	if cdSec <= 0 {
		cdSec = 600
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"chat_ids": chatIDs,
		"jargons":  jargons,
		"items":    rows,
		"config": map[string]any{
			"enabled":          jCfg.Enabled,
			"max_per_turn":     maxPT,
			"cooldown_seconds": cdSec,
			"infer_thresholds": thresholds,
		},
	})
}

func (s *Server) loadBlacklistMap() map[string]map[string]any {
	blPath := filepath.Join(s.deps.ConfigDir, "user_blacklist.json")
	users := map[string]map[string]any{}
	if raw, err := os.ReadFile(blPath); err == nil {
		var doc struct {
			Users map[string]map[string]any `json:"users"`
		}
		if json.Unmarshal(raw, &doc) == nil && doc.Users != nil {
			users = doc.Users
		}
	}
	return users
}

func (s *Server) blacklistSummaryPayload(users map[string]map[string]any) map[string]any {
	list := make([]map[string]any, 0, len(users))
	keywords := []string{}
	for qq, ent := range users {
		cp := map[string]any{}
		for k, v := range ent {
			cp[k] = v
		}
		if _, ok := cp["qq"]; !ok {
			cp["qq"] = qq
		}
		list = append(list, cp)
		keywords = append(keywords, qq)
		for _, n := range toStringSlice(ent["names"]) {
			keywords = append(keywords, n)
		}
	}
	sort.Slice(list, func(i, j int) bool {
		return fmt.Sprint(list[i]["added_at"]) > fmt.Sprint(list[j]["added_at"])
	})
	return map[string]any{
		"ok":       true,
		"count":    len(list),
		"users":    list,
		"keywords": keywords,
		"path":     filepath.Join(s.deps.ConfigDir, "user_blacklist.json"),
	}
}

func (s *Server) handleBlacklist(w http.ResponseWriter, r *http.Request) {
	blPath := filepath.Join(s.deps.ConfigDir, "user_blacklist.json")
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, s.blacklistSummaryPayload(s.loadBlacklistMap()))
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	var req struct {
		Action string `json:"action"`
		QQ     string `json:"qq"`
		Name   string `json:"name"`
		Names  any    `json:"names"`
		Reason string `json:"reason"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json"})
		return
	}
	users := s.loadBlacklistMap()
	action := strings.ToLower(strings.TrimSpace(req.Action))
	if action == "" {
		action = "add"
	}
	switch action {
	case "refresh":
		res := s.blacklistSummaryPayload(users)
		res["message"] = "黑名单昵称已是最新"
		writeJSON(w, http.StatusOK, res)
		return
	case "purge":
		qq := strings.TrimSpace(req.QQ)
		ent, ok := users[qq]
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "该 QQ 不在黑名单里，先拉黑再清理"})
			return
		}
		kws := append([]string{qq}, toStringSlice(ent["names"])...)
		var deleted int64
		if s.deps.Memory != nil {
			deleted, _ = s.deps.Memory.DeleteDiariesMatching(kws)
			_ = s.deps.Memory.DeleteProfile("", qq)
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": deleted, "message": fmt.Sprintf("已清理 %d 条相关日记与档案", deleted)})
		return
	case "remove":
		qq := strings.TrimSpace(req.QQ)
		delete(users, qq)
		if err := atomicWriteJSON(blPath, map[string]any{"users": users}); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if s.deps.OnBlacklistReload != nil {
			s.deps.OnBlacklistReload()
		}
		res := s.blacklistSummaryPayload(users)
		res["message"] = "已解除拉黑 " + qq
		writeJSON(w, http.StatusOK, res)
		return
	default:
		qq := strings.TrimSpace(req.QQ)
		if _, err := strconv.ParseInt(qq, 10, 64); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请输入合法的 QQ 号"})
			return
		}
		names := toStringSlice(req.Names)
		if strings.TrimSpace(req.Name) != "" {
			names = append(names, strings.TrimSpace(req.Name))
		}
		nowStr := time.Now().Format("2006-01-02T15:04:05")
		users[qq] = map[string]any{
			"qq": qq, "names": nonNilSlice(names), "reason": strings.TrimSpace(req.Reason),
			"added_at": nowStr, "added_by": "webui", "updated_at": nowStr,
		}
		if err := atomicWriteJSON(blPath, map[string]any{"users": users}); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if s.deps.OnBlacklistReload != nil {
			s.deps.OnBlacklistReload()
		}
		res := s.blacklistSummaryPayload(users)
		res["message"] = "已拉黑 " + qq
		writeJSON(w, http.StatusOK, res)
	}
}

func (s *Server) loadPromptOverrides() map[string]string {
	pPath := filepath.Join(s.deps.ConfigDir, "prompt_overrides.json")
	ov := map[string]string{}
	if raw, err := os.ReadFile(pPath); err == nil {
		_ = json.Unmarshal(raw, &ov)
	}
	return ov
}

var promptSegmentMeta = []struct {
	Key   string
	Label string
	Desc  string
}{
	{"base", "基础设定", "所有模式共用：身份、性格、认人规则、事实纪律。改这里影响全部场景。"},
	{"yuki_group", "群聊人格", "QQ 群聊时的完整提示词（含基础设定）。"},
	{"yuki_private", "私聊人格", "和普通用户私聊时的完整提示词。"},
	{"yuki_master_private", "主人私聊", "主人单独找你时的完整提示词。"},
	{"ice_break", "主动破冰", "长时间没人说话时主动开口的规则。"},
	{"summary", "日记总结", "写日记/总结时用的提示词。"},
}

func (s *Server) defaultPromptText(key string) string {
	if s.deps.Prompts != nil {
		if t := s.deps.Prompts.DefaultText(key); t != "" {
			return t
		}
	}
	pm := prompts.NewManager(s.deps.Config, s.deps.ConfigDir, "")
	return pm.DefaultText(key)
}

func (s *Server) handlePrompts(w http.ResponseWriter, r *http.Request) {
	pPath := filepath.Join(s.deps.ConfigDir, "prompt_overrides.json")
	if r.Method == http.MethodGet {
		ov := s.loadPromptOverrides()
		segs := make([]map[string]any, 0, len(promptSegmentMeta))
		for _, m := range promptSegmentMeta {
			def := s.defaultPromptText(m.Key)
			cur := ov[m.Key]
			if strings.TrimSpace(cur) == "" {
				cur = def
			}
			segs = append(segs, map[string]any{
				"key":            m.Key,
				"label":          m.Label,
				"desc":           m.Desc,
				"overridden":     strings.TrimSpace(ov[m.Key]) != "",
				"text":           cur,
				"default":        def,
				"default_length": len([]rune(def)),
				"current_length": len([]rune(cur)),
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "segments": segs, "overrides": ov})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	var req struct {
		Action string `json:"action"`
		Key    string `json:"key"`
		Text   string `json:"text"`
		Value  string `json:"value"`
	}
	if err := readJSONBody(r, &req); err != nil || strings.TrimSpace(req.Key) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid payload"})
		return
	}
	text := req.Text
	if text == "" && req.Value != "" {
		text = req.Value
	}
	ov := s.loadPromptOverrides()
	defText := s.defaultPromptText(req.Key)
	if strings.ToLower(req.Action) == "reset" || strings.TrimSpace(text) == "" || strings.TrimSpace(text) == strings.TrimSpace(defText) {
		delete(ov, req.Key)
	} else {
		ov[req.Key] = text
	}
	if err := atomicWriteJSON(pPath, ov); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if s.deps.OnPromptsReload != nil {
		s.deps.OnPromptsReload()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"overridden": strings.TrimSpace(ov[req.Key]) != "",
		"synced":     true,
		"overrides":  ov,
	})
}

var allowedMediaRoots = []string{
	"data/stickers",
	"data/sticker_packs",
	"data/user_personas",
	"assets",
	"output",
}

func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request) {
	rawPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if rawPath == "" || s.deps.ProjectRoot == "" {
		http.NotFound(w, r)
		return
	}
	norm := normalizeMediaRelPath(rawPath)
	allowed := false
	for _, root := range allowedMediaRoots {
		if strings.HasPrefix(norm, root+"/") {
			allowed = true
			break
		}
	}
	if !allowed {
		http.Error(w, "forbidden path", http.StatusForbidden)
		return
	}
	absRoot, err := filepath.Abs(s.deps.ProjectRoot)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	full := filepath.Clean(filepath.Join(absRoot, filepath.FromSlash(norm)))
	if !strings.HasPrefix(full, absRoot+string(filepath.Separator)) {
		http.Error(w, "path traversal blocked", http.StatusForbidden)
		return
	}
	ext := strings.ToLower(filepath.Ext(full))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		http.ServeFile(w, r, full)
	default:
		http.Error(w, "unsupported media type", http.StatusForbidden)
	}
}

func (s *Server) handleConfig(w http.ResponseWriter, _ *http.Request) {
	raw, err := os.ReadFile(s.deps.ConfigPath)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	var parsed map[string]any
	_ = yaml.Unmarshal(raw, &parsed)
	masked := maskAny(parsed, "")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"source": "configs/config.yaml",
		"config": masked,
	})
}

func (s *Server) handleConfigRaw(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var req struct {
			Content string `json:"content"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json"})
			return
		}
		mergedContent, err := restoreRedactedYAMLFields(s.deps.ConfigPath, req.Content)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "YAML 语法错误: " + err.Error()})
			return
		}
		bak, err := saveConfigYAMLWithBackup(s.deps.ProjectRoot, s.deps.ConfigPath, mergedContent)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		var parsedRaw map[string]any
		if yaml.Unmarshal([]byte(mergedContent), &parsedRaw) == nil && parsedRaw != nil {
			s.syncLiveQZoneFromMap(parsedRaw)
			s.syncLiveSearchFromMap(parsedRaw)
			s.syncLiveCompanionFromMap(parsedRaw)
		}
		if s.deps.OnConfigReload != nil {
			rep, rerr := s.deps.OnConfigReload()
			if rerr != nil {
				s.configDirty.Store(true)
				log.Printf("[WebUI] 配置已保存（备份 backups/%s），但热重载失败: %v", bak, rerr)
				writeJSON(w, http.StatusOK, map[string]any{"ok": true, "needs_restart": true, "message": "已保存（备份 backups/" + bak + "），但热重载失败：" + rerr.Error() + "，请重启生效"})
				return
			}
			s.configDirty.Store(rep.NeedsRestart)
			if rep.NeedsRestart {
				reasonText := strings.Join(rep.RestartReasons, "、")
				log.Printf("[WebUI] 配置已保存并热重载（备份 backups/%s），仍需重启项: %s", bak, reasonText)
				writeJSON(w, http.StatusOK, map[string]any{
					"ok":              true,
					"needs_restart":   true,
					"restart_reasons": rep.RestartReasons,
					"message":         "已保存并热生效（仅 " + reasonText + " 需重启后生效；备份 backups/" + bak + "）",
				})
				return
			}
			log.Printf("[WebUI] 配置已保存并全部热生效（备份 backups/%s，无需重启）", bak)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "needs_restart": false, "message": "已保存并立即热生效，无需重启（备份 backups/" + bak + "）"})
			return
		}
		s.configDirty.Store(true)
		log.Printf("[WebUI] 配置已保存（备份 backups/%s），重启后生效", bak)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已保存，重启后生效（备份 backups/" + bak + "）"})
		return
	}
	raw, err := os.ReadFile(s.deps.ConfigPath)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	redacted := RedactYAML(string(raw))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"source":  "configs/config.yaml",
		"content": redacted,
		"yaml":    redacted,
		"dirty":   s.configDirty.Load(),
	})
}

func (s *Server) handleConfigSchema(w http.ResponseWriter, _ *http.Request) {
	raw, err := os.ReadFile(s.deps.ConfigPath)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	var parsed map[string]any
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	sections := buildConfigSections()
	values := map[string]any{}
	for _, sec := range sections {
		for _, f := range sec.Fields {
			values[f.Path] = getNestedMap(parsed, f.Path, f.Default)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"source":   "configs/config.yaml",
		"dirty":    s.configDirty.Load(),
		"sections": sections,
		"values":   values,
	})
}

func (s *Server) handleConfigStructured(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	var req struct {
		Values map[string]any `json:"values"`
	}
	if err := readJSONBody(r, &req); err != nil || len(req.Values) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "缺少有效 values 对象"})
		return
	}
	raw, err := os.ReadFile(s.deps.ConfigPath)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	var merged map[string]any
	if err := yaml.Unmarshal(raw, &merged); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	fieldMap := map[string]ConfigFieldSchema{}
	for _, sec := range buildConfigSections() {
		for _, f := range sec.Fields {
			fieldMap[f.Path] = f
		}
	}
	for p, rv := range req.Values {
		f, ok := fieldMap[p]
		if !ok {
			continue
		}
		coerced, err := coerceSchemaValue(f, rv)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		setNestedMap(merged, p, coerced)
	}
	outBytes, err := yaml.Marshal(merged)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	bak, err := saveConfigYAMLWithBackup(s.deps.ProjectRoot, s.deps.ConfigPath, string(outBytes))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	// 优先执行全量热重载（95% 配置无需重启立即生效）
	s.syncLiveQZoneFromMap(merged)
	s.syncLiveSearchFromMap(merged)
	s.syncLiveCompanionFromMap(merged)
	if s.deps.OnConfigReload != nil {
		rep, rerr := s.deps.OnConfigReload()
		if rerr != nil {
			s.configDirty.Store(true)
			log.Printf("[WebUI] 结构化配置已保存（备份 backups/%s），但热重载失败: %v", bak, rerr)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "needs_restart": true, "message": "已保存（备份 backups/" + bak + "），但热重载失败：" + rerr.Error() + "，请重启生效"})
			return
		}
		s.configDirty.Store(rep.NeedsRestart)
		if rep.NeedsRestart {
			reasonText := strings.Join(rep.RestartReasons, "、")
			log.Printf("[WebUI] 结构化配置已保存并热重载（备份 backups/%s），仍需重启项: %s", bak, reasonText)
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":              true,
				"needs_restart":   true,
				"restart_reasons": rep.RestartReasons,
				"message":         "已保存并热生效（仅 " + reasonText + " 需重启后生效；备份 backups/" + bak + "）",
			})
			return
		}
		log.Printf("[WebUI] 结构化配置已保存并全部热生效（备份 backups/%s，无需重启）", bak)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "needs_restart": false, "message": "已保存并立即热生效，无需重启（备份 backups/" + bak + "）"})
		return
	}
	s.configDirty.Store(true)
	log.Printf("[WebUI] 结构化配置已保存（备份 backups/%s），部分项已热生效", bak)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已保存（空间自主、搜索平台与主动陪伴开关已立即生效，其余项重启后生效；备份 backups/" + bak + "）"})
}

func (s *Server) qzonePayload() map[string]any {
	if s.deps.QZoneStatus != nil {
		if snap := s.deps.QZoneStatus(); snap != nil {
			return snap
		}
	}
	return map[string]any{
		"config":            s.deps.Config.GetQZoneConfig(),
		"posts_today":       0,
		"last_poll_at":      "",
		"last_post_at":      "",
		"next_post_check_at": "",
		"recent_self_posts": []string{},
	}
}

func (s *Server) syncLiveQZoneFromMap(merged map[string]any) {
	if s.deps.Config == nil {
		return
	}
	cur := s.deps.Config.GetQZoneConfig()
	if qm, ok := merged["qzone_monitor"].(map[string]any); ok {
		if v, ok := qm["enabled"].(bool); ok {
			cur.Enabled = v
		}
		if v, ok := qm["auto_publish_mood"].(bool); ok {
			cur.AutoPublishMood = v
		}
		if v, ok := qm["auto_browse_feeds"].(bool); ok {
			cur.AutoBrowseFeeds = v
		}
		if v, ok := qm["auto_like_friends"].(bool); ok {
			cur.AutoLikeFriends = v
		}
		if v, ok := qm["auto_comment_friends"].(bool); ok {
			cur.AutoCommentFriends = v
		}
		if v, ok := qm["auto_reply_comments"].(bool); ok {
			cur.AutoReplyComments = v
		}
		if v, ok := asInt(qm["max_daily_posts"]); ok {
			cur.MaxDailyPosts = v
		}
		if v, ok := asInt(qm["min_post_interval_hours"]); ok {
			cur.MinPostIntervalHrs = v
		}
		if v, ok := asInt(qm["poll_interval"]); ok {
			cur.PollInterval = v
		}
		s.deps.Config.SetQZoneConfig(cur)
	}
}

func (s *Server) syncLiveSearchFromMap(merged map[string]any) {
	if s.deps.Config == nil {
		return
	}
	cur := s.deps.Config.GetSearchConfig()
	if sm, ok := merged["search"].(map[string]any); ok {
		if v, ok := sm["provider"].(string); ok {
			cur.Provider = v
		}
		if v, ok := sm["amap_api_key"].(string); ok {
			cur.AmapAPIKey = strings.TrimSpace(v)
		}
		if v, ok := sm["tavily_api_key"].(string); ok {
			cur.TavilyAPIKey = strings.TrimSpace(v)
		}
		if v, ok := sm["deepseek_api_key"].(string); ok {
			cur.DeepSeekAPIKey = strings.TrimSpace(v)
		}
		if v, ok := sm["gemini_base_url"].(string); ok {
			cur.GeminiBaseURL = strings.TrimSpace(v)
		}
		if v, ok := sm["gemini_api_key"].(string); ok {
			cur.GeminiAPIKey = strings.TrimSpace(v)
		}
		if v, ok := sm["gemini_model"].(string); ok {
			cur.GeminiModel = strings.TrimSpace(v)
		}
		s.deps.Config.SetSearchConfig(cur)
	}
}

func (s *Server) syncLiveCompanionFromMap(merged map[string]any) {
	if s.deps.Config == nil {
		return
	}
	cm, ok := merged["companion"].(map[string]any)
	if !ok {
		return
	}
	cur := s.deps.Config.GetCompanionConfig()
	if v, ok := cm["master_care_enabled"].(bool); ok {
		cur.MasterCareEnabled = v
	}
	if v, ok := cm["birthday_care_enabled"].(bool); ok {
		cur.BirthdayCareEnabled = v
	}
	if v, ok := cm["daily_life_state_enabled"].(bool); ok {
		cur.DailyLifeStateEnabled = v
	}
	if v, ok := asInt(cm["late_night_start_hour"]); ok && v >= 0 && v <= 23 {
		cur.LateNightStartHour = v
	}
	if v, ok := asInt(cm["late_night_end_hour"]); ok && v >= 0 && v <= 23 {
		cur.LateNightEndHour = v
	}
	if v, ok := asInt(cm["max_daily_master_care"]); ok && v >= 0 && v <= 10 {
		cur.MaxDailyMasterCare = v
	}
	if v, ok := asInt(cm["care_cooldown_hours"]); ok && v >= 1 && v <= 24 {
		cur.CareCooldownHours = v
	}
	s.deps.Config.SetCompanionConfig(cur)
}

func asInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	default:
		return 0, false
	}
}

func (s *Server) handleQZoneSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		res := s.qzonePayload()
		res["ok"] = true
		writeJSON(w, http.StatusOK, res)
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	var req struct {
		Enabled            *bool `json:"enabled"`
		AutoPublishMood    *bool `json:"auto_publish_mood"`
		AutoBrowseFeeds    *bool `json:"auto_browse_feeds"`
		AutoLikeFriends    *bool `json:"auto_like_friends"`
		AutoCommentFriends *bool `json:"auto_comment_friends"`
		AutoReplyComments  *bool `json:"auto_reply_comments"`
		MaxDailyPosts      *int  `json:"max_daily_posts"`
		MinPostIntervalHrs *int  `json:"min_post_interval_hours"`
		PollInterval       *int  `json:"poll_interval"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json"})
		return
	}
	cur := s.deps.Config.GetQZoneConfig()
	if req.Enabled != nil {
		cur.Enabled = *req.Enabled
	}
	if req.AutoPublishMood != nil {
		cur.AutoPublishMood = *req.AutoPublishMood
	}
	if req.AutoBrowseFeeds != nil {
		cur.AutoBrowseFeeds = *req.AutoBrowseFeeds
	}
	if req.AutoLikeFriends != nil {
		cur.AutoLikeFriends = *req.AutoLikeFriends
	}
	if req.AutoCommentFriends != nil {
		cur.AutoCommentFriends = *req.AutoCommentFriends
	}
	if req.AutoReplyComments != nil {
		cur.AutoReplyComments = *req.AutoReplyComments
	}
	if req.MaxDailyPosts != nil {
		cur.MaxDailyPosts = *req.MaxDailyPosts
	}
	if req.MinPostIntervalHrs != nil {
		cur.MinPostIntervalHrs = *req.MinPostIntervalHrs
	}
	if req.PollInterval != nil {
		cur.PollInterval = *req.PollInterval
	}
	s.deps.Config.SetQZoneConfig(cur)
	live := s.deps.Config.GetQZoneConfig()

	// 持久化写回 configs/config.yaml，确保重启后保持最新开关状态
	if s.deps.ConfigPath != "" {
		raw, err := os.ReadFile(s.deps.ConfigPath)
		if err != nil {
			log.Printf("[WebUI] 读取配置持久化 QQ 空间开关失败: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "读取配置文件失败: " + err.Error()})
			return
		}
		var merged map[string]any
		if uErr := yaml.Unmarshal(raw, &merged); uErr != nil || merged == nil {
			log.Printf("[WebUI] 解析配置持久化 QQ 空间开关失败: %v", uErr)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "解析配置文件失败"})
			return
		}
		setNestedMap(merged, "qzone_monitor.enabled", live.Enabled)
		setNestedMap(merged, "qzone_monitor.poll_interval", live.PollInterval)
		setNestedMap(merged, "qzone_monitor.auto_publish_mood", live.AutoPublishMood)
		setNestedMap(merged, "qzone_monitor.auto_browse_feeds", live.AutoBrowseFeeds)
		setNestedMap(merged, "qzone_monitor.auto_reply_comments", live.AutoReplyComments)
		setNestedMap(merged, "qzone_monitor.auto_like_friends", live.AutoLikeFriends)
		setNestedMap(merged, "qzone_monitor.auto_comment_friends", live.AutoCommentFriends)
		setNestedMap(merged, "qzone_monitor.max_daily_posts", live.MaxDailyPosts)
		setNestedMap(merged, "qzone_monitor.min_post_interval_hours", live.MinPostIntervalHrs)
		outBytes, merr := yaml.Marshal(merged)
		if merr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": merr.Error()})
			return
		}
		if _, wErr := saveConfigYAMLWithBackup(s.deps.ProjectRoot, s.deps.ConfigPath, string(outBytes)); wErr != nil {
			log.Printf("[WebUI] 写入配置持久化 QQ 空间开关失败: %v", wErr)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "保存配置失败: " + wErr.Error()})
			return
		}
	}
	log.Printf("[WebUI] QQ 空间自主开关已热更新: enabled=%v publish=%v browse=%v like=%v comment=%v reply=%v",
		live.Enabled, live.AutoPublishMood, live.AutoBrowseFeeds, live.AutoLikeFriends, live.AutoCommentFriends, live.AutoReplyComments)
	res := s.qzonePayload()
	res["ok"] = true
	res["message"] = "QQ 空间自主开关已立即生效并保存"
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleTheme(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"theme":   s.auth.Theme(),
			"presets": themePresets,
		})
		return
	}
	if !s.auth.IsAuthenticated(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "read body failed"})
		return
	}
	var wrapped struct {
		Theme *ThemeConfig `json:"theme"`
	}
	var t ThemeConfig
	if json.Unmarshal(raw, &wrapped) == nil && wrapped.Theme != nil {
		t = *wrapped.Theme
	} else if err := json.Unmarshal(raw, &t); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json"})
		return
	}
	if err := s.auth.SaveTheme(t); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "theme": s.auth.Theme(), "presets": themePresets})
}

func (s *Server) handleAccount(w http.ResponseWriter, _ *http.Request) {
	info := s.auth.AccountInfo()
	bind := "0.0.0.0"
	port := 8778
	if s.deps.ListenAddr != "" {
		if h, p, err := net.SplitHostPort(s.deps.ListenAddr); err == nil {
			if h != "" {
				bind = h
			}
			if pn, err := strconv.Atoi(p); err == nil {
				port = pn
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"username":         info["username"],
		"sessions":         info["sessions"],
		"session_ttl":      info["session_ttl"],
		"min_password_len": info["min_password_len"],
		"bind":             bind,
		"port":             port,
		"config_path":      "configs/webui.json",
		"account":          info,
	})
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	var req struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json"})
		return
	}
	ok, msg := s.auth.ChangePassword(req.OldPassword, req.NewPassword)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": msg})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg})
}

func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	if s.deps.OnRestart == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "当前启动方式不支持自动重启，请在终端执行 ./start.sh"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "正在原地重启 AstrumYouye…"})
	go func() {
		time.Sleep(350 * time.Millisecond)
		s.deps.OnRestart()
	}()
}

func (s *Server) handleAudio(w http.ResponseWriter, _ *http.Request) {
	s.audioMu.Lock()
	cp := append([]map[string]any(nil), s.audioFrames...)
	s.audioMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "frames": cp, "live": len(cp) > 0})
}

func (s *Server) handleAudioIngest(w http.ResponseWriter, r *http.Request) {
	var frame map[string]any
	_ = readJSONBody(r, &frame)
	if len(frame) > 0 {
		s.audioMu.Lock()
		if len(s.audioFrames) >= 60 {
			s.audioFrames = s.audioFrames[1:]
		}
		s.audioFrames = append(s.audioFrames, frame)
		s.audioMu.Unlock()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func nonNilSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func toStringSlice(v any) []string {
	switch tv := v.(type) {
	case nil:
		return []string{}
	case string:
		raw := strings.ReplaceAll(tv, "，", ",")
		parts := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' })
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if s := strings.TrimSpace(p); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(tv))
		for _, it := range tv {
			if s := strings.TrimSpace(fmt.Sprint(it)); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return tv
	default:
		return []string{}
	}
}
