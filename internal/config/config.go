package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// ModelCapabilities 描述某条模型线路的原生多模态与工具能力。
// 能力位彼此独立：例如 Gemini 为全模态全 true；DeepSeek 为 NativeVision=true、音视频 false；
// 纯文本模型三者皆 false，按需自动降级到二次解析流水线。
type ModelCapabilities struct {
	NativeVision  bool `yaml:"native_vision"`
	NativeAudio   bool `yaml:"native_audio"`
	NativeVideo   bool `yaml:"native_video"`
	SupportsTools bool `yaml:"supports_tools"`
}

// ModelRoute 表示一条可直接发起请求的模型线路（主线路 A / 备用线路 B）。
type ModelRoute struct {
	Profile         string
	BaseURL         string
	APIKey          string
	Model           string
	Thinking        bool
	ReasoningEffort string
	MaxTokens       int
	Capabilities    ModelCapabilities
}

type APIConfig struct {
	LLMBaseURL         string `yaml:"llm_base_url"`
	BackupBaseURL      string `yaml:"backup_base_url"`
	ImageProcessURL    string `yaml:"image_process_url"`
	LLMAPIKey          string `yaml:"llm_api_key"`
	BackupAPIKey       string `yaml:"backup_api_key"`
	ImageProcessAPIKey string `yaml:"image_process_api_key"`
	ImageGenURL        string `yaml:"image_gen_url"`
	ImageGenAPIKey     string `yaml:"image_gen_api_key"`
}

type ModelConfig struct {
	LLM                      string `yaml:"llm"`
	Backup                   string `yaml:"backup"`
	Vision                   string `yaml:"vision"`
	LLMNativeVisionEnabled   bool   `yaml:"llm_native_vision_enabled"`
	BackupNativeVisionEnabled bool  `yaml:"backup_native_vision_enabled"`
	LLMNativeMediaEnabled    bool   `yaml:"llm_native_media_enabled"`
	BackupNativeMediaEnabled bool   `yaml:"backup_native_media_enabled"`
	NativeMediaMaxMB         int    `yaml:"native_media_max_mb"`
	NativeVisionMaxImages    int    `yaml:"native_vision_max_images"`
	NativeVisionHistoryTurns int    `yaml:"native_vision_history_turns"`
	NativeVisionMaxSize      int    `yaml:"native_vision_max_size"`
	NativeVisionQuality      int    `yaml:"native_vision_quality"`
	ImageGen                 string `yaml:"image_gen"`
	DisableThinking          bool   `yaml:"disable_thinking"`
	LLMMaxRetries            int    `yaml:"llm_max_retries"`
	DiaryMaxTokens           int    `yaml:"diary_max_tokens"`
	MainChatThinking         bool   `yaml:"main_chat_thinking"`
	ReasoningEffort          string `yaml:"reasoning_effort"`
	MainChatMaxTokens        int    `yaml:"main_chat_max_tokens"`
}

type ConnectionConfig struct {
	NapCatWSURL   string `yaml:"napcat_ws_url"`
	NapCatWSToken string `yaml:"napcat_ws_token"`
	MaxRetries    int    `yaml:"max_retries"`
	QQ            int64  `yaml:"qq"`
}

type GroupMembers struct {
	Bots  []string `yaml:"bots"`
	Users []string `yaml:"users"`
}

type TargetConfig struct {
	QQ                  int64                   `yaml:"qq"`
	Groups              []int64                 `yaml:"groups"`
	Whitelist           []int64                 `yaml:"whitelist"`
	BotQQs              []int64                 `yaml:"bot_qqs"`
	CommonActiveMembers []string                `yaml:"common_active_members"`
	GroupMembers        map[string]GroupMembers `yaml:"group_members"`
}

type DiaryConfig struct {
	IdleSeconds int  `yaml:"idle_seconds"`
	MinTurns    int  `yaml:"min_turns"`
	MaxLength   int  `yaml:"max_length"`
	SharedScope bool `yaml:"shared_scope"`
}

type SearchConfig struct {
	Provider       string `yaml:"provider"` // "tavily"（默认） | "google" | "google_only" | "deepseek" | "tavily_only" | "deepseek_only"
	AmapAPIKey     string `yaml:"amap_api_key"`
	TavilyAPIKey   string `yaml:"tavily_api_key"`
	DeepSeekAPIKey string `yaml:"deepseek_api_key"`
	GeminiBaseURL  string `yaml:"gemini_base_url"` // 可选，留空自动复用 api.backup_base_url / api.llm_base_url
	GeminiAPIKey   string `yaml:"gemini_api_key"`  // 可选，留空自动复用 api.backup_api_key / api.llm_api_key
	GeminiModel    string `yaml:"gemini_model"`    // 可选，默认 gemini-3.8-flash
}

// NormalizeSearchProvider 规范化联网搜索平台选项，空值或未知值默认使用 Tavily 优先。
func NormalizeSearchProvider(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "google", "google_first", "gemini", "gemini_search":
		return "google"
	case "google_only", "only_google", "gemini_only":
		return "google_only"
	case "deepseek", "deepseek_first":
		return "deepseek"
	case "tavily_only", "only_tavily":
		return "tavily_only"
	case "deepseek_only", "only_deepseek":
		return "deepseek_only"
	case "tavily", "tavily_first", "":
		return "tavily"
	default:
		return "tavily"
	}
}

type DailyJobsConfig struct {
	SignEnabled    bool    `yaml:"sign_enabled"`
	SignTime       string  `yaml:"sign_time"`
	SignGroups     []int64 `yaml:"sign_groups"`
	LikeEnabled    bool    `yaml:"like_enabled"`
	LikeTime       string  `yaml:"like_time"`
	LikesPerUser   int     `yaml:"likes_per_user"`
	BlacklistUsers []int64 `yaml:"blacklist_users"`
}

type RAGConfig struct {
	Enabled          bool `yaml:"enabled"`
	RetrievalTopK    int  `yaml:"retrieval_top_k"`
	KeepLastDialogue int  `yaml:"keep_last_dialogue"`
}

type ReplyStyleConfig struct {
	EchoEnabled      bool    `yaml:"echo_enabled"`
	EchoMinHumans    int     `yaml:"echo_min_humans"`
	EchoWindowSec    int     `yaml:"echo_window_seconds"`
	EchoGroupCD      int     `yaml:"echo_group_cooldown"`
	EchoPhraseCD     int     `yaml:"echo_phrase_cooldown"`
	EchoProb         float64 `yaml:"echo_probability"`
	MultiBubble      bool    `yaml:"multi_bubble_enabled"`
	MaxTextBubbles   int     `yaml:"max_text_bubbles"`
	MultiBubbleMemes int     `yaml:"multi_bubble_max_memes"`
}

type EnergyConfig struct {
	Initial        float64 `yaml:"initial"`
	Max            float64 `yaml:"max"`
	RecoveryPerMin float64 `yaml:"recovery_per_min"`
	CostPerReply   float64 `yaml:"cost_per_reply"`
	MinActive      float64 `yaml:"min_active"`
}

type AttentionConfig struct {
	Sensitivity   float64  `yaml:"sensitivity"`
	DecayLevel    float64  `yaml:"decay_level"`
	SigmoidCentre float64  `yaml:"sigmoid_centre"`
	SigmoidAlpha  float64  `yaml:"sigmoid_alpha"`
	Keywords      []string `yaml:"keywords"`
}

type RequestTimeoutConfig struct {
	Total    float64 `yaml:"total"`
	Connect  float64 `yaml:"connect"`
	SockRead float64 `yaml:"sock_read"`
}

type TimingConfig struct {
	DebounceTime              float64              `yaml:"debounce_time"`
	ForceReplyDebounceSeconds float64              `yaml:"force_reply_debounce_seconds"`
	ToolCallDelaySeconds      float64              `yaml:"tool_call_delay_seconds"`
	ToolCallMaxRounds         int                  `yaml:"tool_call_max_rounds"`
	SentenceSplitEnabled      bool                 `yaml:"sentence_split_enabled"`
	SentenceSplitMinLength    int                  `yaml:"sentence_split_min_length"`
	BubbleDelayBase           float64              `yaml:"bubble_delay_base"`
	BubbleDelayPerChar        float64              `yaml:"bubble_delay_per_char"`
	BubbleDelayMax            float64              `yaml:"bubble_delay_max"`
	RequestTimeout            RequestTimeoutConfig `yaml:"request_timeout"`
}

type PathsConfig struct {
	VectorDB       string `yaml:"vector_db"`
	EmbedModel     string `yaml:"embed_model"`
	HistoryFile    string `yaml:"history_file"`
	LogFile        string `yaml:"log_file"`
	CacheDir       string `yaml:"cache_dir"`
	CacheFile      string `yaml:"cache_file"`
	NCMCookieFile  string `yaml:"ncm_cookie_file"`
	NCMDownloadDir string `yaml:"ncm_download_dir"`
	KGCookieFile   string `yaml:"kg_cookie_file"`
	KGDownloadDir  string `yaml:"kg_download_dir"`
}

type GitHubMonitorConfig struct {
	Enabled      bool     `yaml:"enabled"`
	GitHubToken  string   `yaml:"github_token"`
	PollInterval int      `yaml:"poll_interval"`
	Repos        []string `yaml:"repos"`
}

type QZoneMonitorConfig struct {
	Enabled            bool `yaml:"enabled" json:"enabled"`
	PollInterval       int  `yaml:"poll_interval" json:"poll_interval"`
	AutoPublishMood    bool `yaml:"auto_publish_mood" json:"auto_publish_mood"`
	AutoBrowseFeeds    bool `yaml:"auto_browse_feeds" json:"auto_browse_feeds"`
	AutoReplyComments  bool `yaml:"auto_reply_comments" json:"auto_reply_comments"`
	AutoLikeFriends    bool `yaml:"auto_like_friends" json:"auto_like_friends"`
	AutoCommentFriends bool `yaml:"auto_comment_friends" json:"auto_comment_friends"`
	MaxDailyPosts      int  `yaml:"max_daily_posts" json:"max_daily_posts"`
	MinPostIntervalHrs int  `yaml:"min_post_interval_hours" json:"min_post_interval_hours"`
}

type JargonConfig struct {
	Enabled         bool  `yaml:"enabled"`
	MaxPerTurn      int   `yaml:"max_per_turn"`
	CooldownSeconds int   `yaml:"cooldown_seconds"`
	AutoMine        bool  `yaml:"auto_mine"`
	MineMinMessages int   `yaml:"mine_min_messages"`
	MineCooldownHrs int   `yaml:"mine_cooldown_hours"`
	MineMaxPerRun   int   `yaml:"mine_max_per_run"`
	InferThresholds []int `yaml:"infer_thresholds"`
}

type DailyPosterConfig struct {
	Enabled     bool    `yaml:"enabled"`
	Time        string  `yaml:"time"`
	Groups      []int64 `yaml:"groups"`
	MinMessages int     `yaml:"min_messages"`
	Theme       string  `yaml:"theme"`
}

// CompanionConfig 控制幽夜主动陪伴与活人感生活系统（均支持 WebUI 热开关与防打扰护栏）。
type CompanionConfig struct {
	MasterCareEnabled     bool `yaml:"master_care_enabled"`      // 主人电脑状态轻陪伴（熬夜催睡/长时间专注提醒）
	LateNightStartHour    int  `yaml:"late_night_start_hour"`    // 熬夜陪伴起始小时（默认 1，即凌晨 01:00）
	LateNightEndHour      int  `yaml:"late_night_end_hour"`      // 熬夜陪伴结束小时（默认 5，即凌晨 05:00）
	MaxDailyMasterCare    int  `yaml:"max_daily_master_care"`    // 每天最多主动关怀次数（默认 2，严防烦人）
	CareCooldownHours     int  `yaml:"care_cooldown_hours"`      // 两次主动关怀最短间隔小时（默认 4）
	BirthdayCareEnabled   bool `yaml:"birthday_care_enabled"`    // 生日与小本本当日重要日程自动记挂
	DailyLifeStateEnabled bool `yaml:"daily_life_state_enabled"` // 幽夜每日四时段小日子状态线
}

// MCPServerConfig 描述一个外部 MCP 工具服务端（支持 streamable HTTP / SSE 与懒加载 stdio 两种传输）。
type MCPServerConfig struct {
	Name              string            `yaml:"name"`
	Enabled           bool              `yaml:"enabled"`
	Transport         string            `yaml:"transport"` // "http" | "stdio"
	URL               string            `yaml:"url"`       // transport=http 时必填
	Command           string            `yaml:"command"`   // transport=stdio 时必填
	Args              []string          `yaml:"args"`
	Headers           map[string]string `yaml:"headers"`
	Env               map[string]string `yaml:"env"`
	Prefix            string            `yaml:"prefix"`              // 可选工具名前缀（防撞名）
	TimeoutSeconds    int               `yaml:"timeout_seconds"`     // 单次工具调用超时，默认 30s
	IdleTTLSeconds    int               `yaml:"idle_ttl_seconds"`    // stdio 空闲自动回收时间，默认 300s
	MasterPrivateOnly bool              `yaml:"master_private_only"` // 设为 true 时仅主人私聊可见
}

// Config 与现有 configs/config.yaml 完全兼容。
type Config struct {
	RobotName               string           `yaml:"robot_name"`
	MasterName              string           `yaml:"master_name"`
	MaxMessageLength        int              `yaml:"max_message_length"`
	ReceivedMessageMaxChars int              `yaml:"received_message_max_chars"`
	API                     APIConfig        `yaml:"api"`
	Model                   ModelConfig      `yaml:"model"`
	Connection              ConnectionConfig `yaml:"connection"`
	Target                  TargetConfig     `yaml:"target"`
	Diary                   DiaryConfig      `yaml:"diary"`
	Search                  SearchConfig     `yaml:"search"`
	RAG                     RAGConfig           `yaml:"rag"`
	Jargon                  JargonConfig        `yaml:"jargon"`
	ReplyStyle              ReplyStyleConfig    `yaml:"reply_style"`
	Energy                  EnergyConfig        `yaml:"energy"`
	Attention               AttentionConfig     `yaml:"attention"`
	Paths                   PathsConfig         `yaml:"paths"`
	Timing                  TimingConfig        `yaml:"timing"`
	GitHubMonitor           GitHubMonitorConfig `yaml:"github_monitor"`
	QZoneMonitor            QZoneMonitorConfig  `yaml:"qzone_monitor"`
	DailyPoster             DailyPosterConfig   `yaml:"daily_poster"`
	Companion               CompanionConfig     `yaml:"companion"`
	MCPServers              []MCPServerConfig   `yaml:"mcp_servers"`
	DailyJobs               DailyJobsConfig     `yaml:"daily_jobs"`
	StatusPullEnabled       bool             `yaml:"status_pull_enabled"`
	StatusPullURL           string           `yaml:"status_pull_url"`
	StatusPullToken         string           `yaml:"status_pull_token"`
	StatusPullTimeout       float64          `yaml:"status_pull_timeout"`
	StatusPullCacheTTL      float64          `yaml:"status_pull_cache_ttl"`
	Debug                   bool             `yaml:"debug"`

	mu             sync.RWMutex
	activeProfile  string            // "main" | "backup"
	chatProfiles   map[string]string // chatID -> "main" | "backup" | "<自定义模型名>"（持久化在 data/chat_models.json）
	chatModelsPath string
}

func Default() *Config {
	return &Config{
		RobotName:               "幽夜",
		MasterName:              "主人",
		MaxMessageLength:        150,
		ReceivedMessageMaxChars: 8000,
		API: APIConfig{
			LLMBaseURL:    "https://api.deepseek.com/v1",
			BackupBaseURL: "https://api.deepseek.com/v1",
		},
		Model: ModelConfig{
			LLM:                       "deepseek-chat",
			Backup:                    "deepseek-chat",
			Vision:                    "deepseek-flash",
			LLMNativeVisionEnabled:    true,
			BackupNativeVisionEnabled: true,
			LLMNativeMediaEnabled:     true,
			BackupNativeMediaEnabled:  false,
			NativeMediaMaxMB:          18,
			NativeVisionMaxImages:     12,
			NativeVisionHistoryTurns:  4,
			NativeVisionMaxSize:       1600,
			NativeVisionQuality:       90,
			DisableThinking:           true,
			LLMMaxRetries:             3,
			DiaryMaxTokens:            1024,
			MainChatThinking:          false,
			MainChatMaxTokens:         2048,
		},
		Connection: ConnectionConfig{
			NapCatWSURL: "ws://127.0.0.1:3100",
			MaxRetries:  3,
		},
		Diary: DiaryConfig{
			IdleSeconds: 600,
			MinTurns:    24,
			MaxLength:   80,
		},
		RAG: RAGConfig{
			Enabled:          true,
			RetrievalTopK:    20,
			KeepLastDialogue: 24,
		},
		Jargon: JargonConfig{
			Enabled:         true,
			MaxPerTurn:      3,
			CooldownSeconds: 600,
			AutoMine:        true,
			MineMinMessages: 30,
			MineCooldownHrs: 8,
			MineMaxPerRun:   3,
		},
		DailyPoster: DailyPosterConfig{
			Enabled:     false,
			Time:        "23:30",
			MinMessages: 20,
			Theme:       "gothic",
		},
		QZoneMonitor: QZoneMonitorConfig{
			Enabled:            true,
			PollInterval:       240,
			AutoPublishMood:    true,
			AutoBrowseFeeds:    true,
			AutoReplyComments:  true,
			AutoLikeFriends:    true,
			AutoCommentFriends: true,
			MaxDailyPosts:      2,
			MinPostIntervalHrs: 4,
		},
		ReplyStyle: ReplyStyleConfig{
			EchoEnabled:      true,
			EchoMinHumans:    2,
			EchoWindowSec:    120,
			EchoGroupCD:      600,
			EchoPhraseCD:     1800,
			EchoProb:         0.55,
			MultiBubble:      true,
			MaxTextBubbles:   2,
			MultiBubbleMemes: 1,
		},
		Search: SearchConfig{
			Provider:    "tavily",
			GeminiModel: "gemini-3.8-flash",
		},
		Companion: CompanionConfig{
			MasterCareEnabled:     true,
			LateNightStartHour:    1,
			LateNightEndHour:      5,
			MaxDailyMasterCare:    2,
			CareCooldownHours:     4,
			BirthdayCareEnabled:   true,
			DailyLifeStateEnabled: true,
		},
		Energy: EnergyConfig{
			Initial:        100,
			Max:            100,
			RecoveryPerMin: 0.7,
			CostPerReply:   9,
			MinActive:      35,
		},
		Attention: AttentionConfig{
			Sensitivity:   0.12,
			DecayLevel:    0.65,
			SigmoidCentre: 50,
			SigmoidAlpha:  0.08,
			Keywords:      []string{"主人", "哥哥"},
		},
		Timing: TimingConfig{
			DebounceTime:              32,
			ForceReplyDebounceSeconds: 4.5,
			ToolCallDelaySeconds:      1.2,
			ToolCallMaxRounds:         8,
			SentenceSplitEnabled:      true,
			SentenceSplitMinLength:    18,
			BubbleDelayBase:           1.0,
			BubbleDelayPerChar:        0.06,
			BubbleDelayMax:            2.8,
			RequestTimeout: RequestTimeoutConfig{
				Total:    60,
				Connect:  10,
				SockRead: 30,
			},
		},
		Debug:         true,
		activeProfile: "main",
		chatProfiles:  map[string]string{},
	}
}

// Load 从 YAML 文件加载配置，缺失字段保留默认值。
func Load(path string) (*Config, error) {
	cfg := Default()
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	if strings.TrimSpace(cfg.RobotName) == "" {
		cfg.RobotName = "幽夜"
	}
	cfg.Search.Provider = NormalizeSearchProvider(cfg.Search.Provider)
	cfg.activeProfile = "main"
	return cfg, nil
}

func (c *Config) ActiveProfile() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.activeProfile == "backup" {
		return "backup"
	}
	return "main"
}

func (c *Config) SetActiveProfile(profile string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if profile == "backup" {
		c.activeProfile = "backup"
	} else {
		c.activeProfile = "main"
	}
}

// LoadChatProfiles 从本地 JSON（如 data/chat_models.json）加载各群/会话独立模型配置并绑定持久化路径。
func (c *Config) LoadChatProfiles(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.chatModelsPath = strings.TrimSpace(path)
	if c.chatProfiles == nil {
		c.chatProfiles = map[string]string{}
	}
	if c.chatModelsPath == "" {
		return
	}
	raw, err := os.ReadFile(c.chatModelsPath)
	if err != nil {
		return
	}
	var parsed map[string]string
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return
	}
	for k, v := range parsed {
		cid := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		if cid != "" && val != "" {
			c.chatProfiles[cid] = val
		}
	}
}

// ChatProfile 返回指定会话的独立模型覆盖（"" 表示跟随全局默认，"main"/"backup"/自定义模型名）。
func (c *Config) ChatProfile(chatID string) string {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return ""
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return strings.TrimSpace(c.chatProfiles[chatID])
}

// ListChatProfiles 返回所有已单独指定模型的会话映射副本（chatID -> choice）。
func (c *Config) ListChatProfiles() map[string]string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make(map[string]string, len(c.chatProfiles))
	for k, v := range c.chatProfiles {
		if strings.TrimSpace(v) != "" {
			out[k] = v
		}
	}
	return out
}

// SetChatProfile 线程安全地为指定群/私聊设置独立模型，并原子落盘到 chat_models.json。
// choice 支持：""/"default"/"全局"/"跟随全局"（恢复跟随全局）、"main"、"backup"、或任意具体模型名。
func (c *Config) SetChatProfile(chatID, choice string) error {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return fmt.Errorf("chat_id 不能为空")
	}
	norm := strings.TrimSpace(choice)
	low := strings.ToLower(norm)

	c.mu.Lock()
	if c.chatProfiles == nil {
		c.chatProfiles = map[string]string{}
	}
	switch low {
	case "", "default", "global", "全局", "默认", "跟随全局", "恢复", "reset":
		delete(c.chatProfiles, chatID)
	case "main", "primary", "主", "主线", "主模型":
		c.chatProfiles[chatID] = "main"
	case "backup", "secondary", "备", "备线", "备用", "副模型":
		c.chatProfiles[chatID] = "backup"
	default:
		if strings.EqualFold(norm, strings.TrimSpace(c.Model.LLM)) {
			c.chatProfiles[chatID] = "main"
		} else if strings.EqualFold(norm, strings.TrimSpace(c.Model.Backup)) {
			c.chatProfiles[chatID] = "backup"
		} else {
			c.chatProfiles[chatID] = norm
		}
	}
	savePath := c.chatModelsPath
	snap := make(map[string]string, len(c.chatProfiles))
	for k, v := range c.chatProfiles {
		snap[k] = v
	}
	c.mu.Unlock()

	if savePath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(savePath), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	tmp := savePath + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, savePath)
}

// ModelHasExplicitEffortSuffix 判断模型名本身是否已带显式思考挡位后缀（如 gemini-4-hydrogen-xhigh / -low）。
// 带显式挡位后缀的模型绝不能被另一条线路的 reasoning_effort 覆盖，否则 CPA 会把 xhigh 改写为 low 导致 503。
func ModelHasExplicitEffortSuffix(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	for _, sfx := range []string{"-xhigh", "-high", "-medium", "-low", "-none", "-minimal"} {
		if strings.HasSuffix(m, sfx) {
			return true
		}
	}
	return false
}

// GetQZoneConfig 线程安全读取 QQ 空间自主动态与社交互动开关（支持 WebUI 运行时热切换）。
func (c *Config) SetSearchConfig(next SearchConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()
	next.Provider = NormalizeSearchProvider(next.Provider)
	c.Search = next
}

func (c *Config) GetSearchConfig() SearchConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()
	s := c.Search
	s.Provider = NormalizeSearchProvider(s.Provider)
	return s
}

func (c *Config) GetQZoneConfig() QZoneMonitorConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()
	q := c.QZoneMonitor
	if q.PollInterval <= 0 {
		q.PollInterval = 240
	}
	if q.MaxDailyPosts < 0 {
		q.MaxDailyPosts = 0
	}
	if q.MinPostIntervalHrs <= 0 {
		q.MinPostIntervalHrs = 4
	}
	return q
}

// SetQZoneConfig 线程安全热更新 QQ 空间自主开关，WebUI 切换后无需重启立即生效。
func (c *Config) SetQZoneConfig(next QZoneMonitorConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if next.PollInterval < 60 {
		next.PollInterval = 240
	}
	if next.MaxDailyPosts < 0 {
		next.MaxDailyPosts = 0
	}
	if next.MaxDailyPosts > 10 {
		next.MaxDailyPosts = 10
	}
	if next.MinPostIntervalHrs < 1 {
		next.MinPostIntervalHrs = 4
	}
	c.QZoneMonitor = next
}

// ReloadReport 描述一次配置热重载的结果及是否包含必须重启的底层项。
type ReloadReport struct {
	NeedsRestart   bool     `json:"needs_restart"`
	RestartReasons []string `json:"restart_reasons,omitempty"`
}

// ReloadFromFile 重新读取并校验 YAML 配置文件，将 95% 运行时配置原子热生效到内存（保留当前 activeProfile）。
// 若文件解析失败，原配置纹丝不动；仅当 NapCat 连接参数、底层数据路径或 MCP 服务列表变化时标记 NeedsRestart。
func (c *Config) ReloadFromFile(path string, testGroup int64) (ReloadReport, error) {
	next, err := Load(path)
	if err != nil {
		return ReloadReport{}, err
	}
	if testGroup > 0 {
		next.Target.Groups = []int64{testGroup}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	var reasons []string
	if strings.TrimSpace(c.Connection.NapCatWSURL) != strings.TrimSpace(next.Connection.NapCatWSURL) ||
		strings.TrimSpace(c.Connection.NapCatWSToken) != strings.TrimSpace(next.Connection.NapCatWSToken) {
		reasons = append(reasons, "NapCat 连接地址/Token")
	}
	if c.Paths != next.Paths {
		reasons = append(reasons, "数据/模型路径配置")
	}
	if !reflect.DeepEqual(c.MCPServers, next.MCPServers) {
		reasons = append(reasons, "MCP 服务列表")
	}

	// 原地替换热生效字段（保留 c.activeProfile 与已建立的底层连接字段）
	c.RobotName = next.RobotName
	c.MasterName = next.MasterName
	c.MaxMessageLength = next.MaxMessageLength
	c.ReceivedMessageMaxChars = next.ReceivedMessageMaxChars
	c.API = next.API
	c.Model = next.Model
	c.Connection.QQ = next.Connection.QQ
	c.Connection.MaxRetries = next.Connection.MaxRetries
	c.Target = next.Target
	c.Diary = next.Diary
	c.Search = next.Search
	c.RAG = next.RAG
	c.Jargon = next.Jargon
	c.ReplyStyle = next.ReplyStyle
	c.Energy = next.Energy
	c.Attention = next.Attention
	c.Timing = next.Timing
	c.GitHubMonitor = next.GitHubMonitor
	c.QZoneMonitor = next.QZoneMonitor
	c.DailyPoster = next.DailyPoster
	c.Companion = next.Companion
	c.DailyJobs = next.DailyJobs
	c.StatusPullEnabled = next.StatusPullEnabled
	c.StatusPullURL = next.StatusPullURL
	c.StatusPullToken = next.StatusPullToken
	c.StatusPullTimeout = next.StatusPullTimeout
	c.StatusPullCacheTTL = next.StatusPullCacheTTL
	c.Debug = next.Debug

	return ReloadReport{
		NeedsRestart:   len(reasons) > 0,
		RestartReasons: reasons,
	}, nil
}

// PrimaryAndBackupRoutes 按全局激活的 profile 返回 (首选线路, 备用线路)。
func (c *Config) PrimaryAndBackupRoutes() (ModelRoute, ModelRoute) {
	return c.PrimaryAndBackupRoutesForChat("")
}

// PrimaryAndBackupRoutesForChat 按指定会话（群/私聊）返回 (首选线路, 备用线路)。
// 若该会话设置了独立模型（"main" / "backup" / 自定义模型名），优先使用独立线路，其余会话仍遵循全局 activeProfile。
func (c *Config) PrimaryAndBackupRoutesForChat(chatID string) (ModelRoute, ModelRoute) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	effort := strings.ToLower(strings.TrimSpace(c.Model.ReasoningEffort))
	effortFor := func(modelName string) string {
		if effort == "" || ModelHasExplicitEffortSuffix(modelName) {
			return ""
		}
		return effort
	}
	mainRoute := ModelRoute{
		Profile:         "main",
		BaseURL:         c.API.LLMBaseURL,
		APIKey:          c.API.LLMAPIKey,
		Model:           c.Model.LLM,
		Thinking:        c.Model.MainChatThinking,
		ReasoningEffort: effortFor(c.Model.LLM),
		MaxTokens:       c.Model.MainChatMaxTokens,
		Capabilities: ModelCapabilities{
			NativeVision:  c.Model.LLMNativeVisionEnabled,
			NativeAudio:   c.Model.LLMNativeMediaEnabled,
			NativeVideo:   c.Model.LLMNativeMediaEnabled,
			SupportsTools: true,
		},
	}
	backupRoute := ModelRoute{
		Profile:         "backup",
		BaseURL:         c.API.BackupBaseURL,
		APIKey:          c.API.BackupAPIKey,
		Model:           c.Model.Backup,
		Thinking:        c.Model.MainChatThinking,
		ReasoningEffort: effortFor(c.Model.Backup),
		MaxTokens:       c.Model.MainChatMaxTokens,
		Capabilities: ModelCapabilities{
			NativeVision:  c.Model.BackupNativeVisionEnabled,
			NativeAudio:   c.Model.BackupNativeMediaEnabled,
			NativeVideo:   c.Model.BackupNativeMediaEnabled,
			SupportsTools: true,
		},
	}

	override := ""
	if cid := strings.TrimSpace(chatID); cid != "" && c.chatProfiles != nil {
		override = strings.TrimSpace(c.chatProfiles[cid])
	}
	switch {
	case override == "main":
		return mainRoute, backupRoute
	case override == "backup":
		if strings.TrimSpace(backupRoute.Model) != "" {
			return backupRoute, mainRoute
		}
		return mainRoute, backupRoute
	case override != "":
		// 自定义模型名：优先匹配同家族线路的网关地址、密钥与媒体能力
		low := strings.ToLower(override)
		useBackupHost := (strings.Contains(low, "gemini") || strings.Contains(low, "gemma")) &&
			strings.Contains(strings.ToLower(backupRoute.Model), "gemini") &&
			strings.TrimSpace(backupRoute.BaseURL) != ""
		base := mainRoute
		alt := backupRoute
		if useBackupHost {
			base = backupRoute
			alt = mainRoute
		}
		customRoute := base
		customRoute.Profile = "custom"
		customRoute.Model = override
		customRoute.ReasoningEffort = effortFor(override)
		return customRoute, alt
	}

	if c.activeProfile == "backup" && strings.TrimSpace(backupRoute.Model) != "" {
		return backupRoute, mainRoute
	}
	return mainRoute, backupRoute
}

// NativeMediaRoute 返回支持指定原生媒体能力（"audio" / "video" / "vision"）的最优线路：
// 优先采用当前激活线路；若当前激活线路不支持该原生能力，则自动借用另一条线路（主备双核互补）。
func (c *Config) NativeMediaRoute(kind string) (ModelRoute, bool) {
	if c == nil {
		return ModelRoute{}, false
	}
	primary, secondary := c.PrimaryAndBackupRoutes()
	supports := func(r ModelRoute) bool {
		if strings.TrimSpace(r.Model) == "" || strings.TrimSpace(r.BaseURL) == "" {
			return false
		}
		switch strings.ToLower(strings.TrimSpace(kind)) {
		case "audio":
			return r.Capabilities.NativeAudio
		case "video":
			return r.Capabilities.NativeVideo
		case "vision", "image":
			return r.Capabilities.NativeVision
		default:
			return false
		}
	}
	if supports(primary) {
		return primary, true
	}
	if supports(secondary) {
		return secondary, true
	}
	return primary, false
}

// IsTargetGroup 严格采用默认拒绝（fail-closed）：未显式配置授权群时一律返回 false，防止意外越界发群。
func (c *Config) IsTargetGroup(groupID int64) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if groupID <= 0 || len(c.Target.Groups) == 0 {
		return false
	}
	for _, g := range c.Target.Groups {
		if g == groupID {
			return true
		}
	}
	return false
}

func (c *Config) isWhitelistedBotLocked(userID int64) bool {
	for _, id := range c.Target.Whitelist {
		if id == userID {
			return true
		}
	}
	return false
}

func (c *Config) IsWhitelistedBot(userID int64) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.isWhitelistedBotLocked(userID)
}

func (c *Config) IsKnownBot(userID int64) bool {
	if userID <= 0 {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.isWhitelistedBotLocked(userID) {
		return true
	}
	for _, id := range c.Target.BotQQs {
		if id == userID {
			return true
		}
	}
	return false
}

// IsBotSender 结合配置 QQ 表与显示名关键词（BOT / 机器人）识别机器人账号，1:1 对齐原版 listen_main._is_bot_sender_name。
func (c *Config) IsBotSender(userID int64, displayName string) bool {
	if c.IsKnownBot(userID) {
		return true
	}
	low := strings.ToLower(strings.TrimSpace(displayName))
	if low == "" {
		return false
	}
	return strings.Contains(low, "bot") || strings.Contains(displayName, "机器人")
}

var (
	botNameSplitRe   = regexp.MustCompile(`[（）()、,，/\s]+`)
	botNameCoreRe    = regexp.MustCompile(`[（(\s]`)
	otherBotAtCQRe   = regexp.MustCompile(`\[CQ:at,qq=(\d+|all)(?:,[^\]]*)?\]`)
	otherBotAtNameRe = regexp.MustCompile(`\[CQ:at,qq=(\d+|all),name=([^\],]+)`)
	botCallPrefixRe  = regexp.MustCompile(`(让|请|叫|喊|找|麻烦|求)\s*$`)
	botCallVerbRe    = regexp.MustCompile(`(生成|画|做|写|查|找|帮我|给我|帮忙|弄|改|翻译|总结|修|跑|执行|整理|算|看看|试试)`)
)

// ExpandGroupBotNames 将本群 bots 列表按括号/分隔符拆出全部别名（如 "yuzi（柚子）" -> ["yuzi", "柚子"]），排除自身和过短碎片。
func (c *Config) ExpandGroupBotNames(groupID string) []string {
	c.mu.RLock()
	gm, ok := c.Target.GroupMembers[groupID]
	bots := append([]string(nil), gm.Bots...)
	selfLow := strings.ToLower(strings.TrimSpace(c.RobotName))
	c.mu.RUnlock()
	if !ok || len(bots) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, raw := range bots {
		for _, part := range botNameSplitRe.Split(raw, -1) {
			part = strings.TrimSpace(part)
			if len([]rune(part)) < 2 {
				continue
			}
			low := strings.ToLower(part)
			if low == selfLow || seen[low] {
				continue
			}
			seen[low] = true
			out = append(out, part)
		}
	}
	return out
}

// MentionsOtherBot 检测消息是否提到本群其他 bot 的任一别名（含括号拆词），避免插嘴其他 bot 的对话。
func (c *Config) MentionsOtherBot(groupID, text string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	aliases := c.ExpandGroupBotNames(groupID)
	if len(aliases) == 0 {
		return false
	}
	low := strings.ToLower(text)
	for _, alias := range aliases {
		if strings.Contains(low, strings.ToLower(alias)) {
			return true
		}
	}
	return false
}

// isOtherBotAtTarget 判断被 @ 的 QQ/显示名是否指向本群其他 bot（@普通群友或 @自己 返回 false）。
func (c *Config) isOtherBotAtTarget(groupID, qqStr, displayName string) bool {
	qqStr = strings.TrimSpace(qqStr)
	if qqStr == "" || strings.EqualFold(qqStr, "all") {
		return false
	}
	if qq, err := strconv.ParseInt(qqStr, 10, 64); err == nil {
		if c.Connection.QQ > 0 && qq == c.Connection.QQ {
			return false
		}
		if c.IsKnownBot(qq) {
			return true
		}
	}
	low := strings.ToLower(strings.TrimSpace(displayName))
	if low == "" {
		return false
	}
	if strings.Contains(low, "bot") || strings.Contains(displayName, "机器人") {
		return true
	}
	core := strings.TrimSpace(botNameCoreRe.Split(low, 2)[0])
	for _, alias := range c.ExpandGroupBotNames(groupID) {
		al := strings.ToLower(alias)
		if low == al || (core != "" && core == al) {
			return true
		}
	}
	return false
}

// IsCallingOtherBot 1:1 复刻 engine_decision._is_calling_other_bot：检测 @其他bot 或带命令前缀/动词点名其他 bot。
func (c *Config) IsCallingOtherBot(groupID, rawText string, rawSegs json.RawMessage) bool {
	return c.isCallingOtherBot(groupID, rawText, rawSegs)
}

// isCallingOtherBot 1:1 复刻 engine_decision._is_calling_other_bot：检测 @其他bot 或带命令前缀/动词点名其他 bot。
func (c *Config) isCallingOtherBot(groupID, rawText string, rawSegs json.RawMessage) bool {
	// 1. 检查结构化 at 段（优先）或 CQ:at
	type atSeg struct {
		Type string         `json:"type"`
		Data map[string]any `json:"data"`
	}
	var segs []atSeg
	checkedSegAt := false
	if len(rawSegs) > 0 && json.Unmarshal(rawSegs, &segs) == nil {
		for _, s := range segs {
			if s.Type != "at" {
				continue
			}
			checkedSegAt = true
			qqStr := strings.TrimSpace(fmt.Sprint(s.Data["qq"]))
			nameStr := ""
			if v, ok := s.Data["name"]; ok && v != nil {
				nameStr = strings.TrimSpace(fmt.Sprint(v))
			}
			if c.isOtherBotAtTarget(groupID, qqStr, nameStr) {
				return true
			}
		}
	}
	if !checkedSegAt && strings.Contains(rawText, "[CQ:at,") {
		names := map[string]string{}
		for _, m := range otherBotAtNameRe.FindAllStringSubmatch(rawText, -1) {
			if len(m) >= 3 {
				names[m[1]] = m[2]
			}
		}
		for _, m := range otherBotAtCQRe.FindAllStringSubmatch(rawText, -1) {
			if len(m) >= 2 && c.isOtherBotAtTarget(groupID, m[1], names[m[1]]) {
				return true
			}
		}
	}

	// 2. 检查“让/请/叫/喊/找/麻烦/求 + 别名”或“别名 + 动词（排除 得的了着过 描写态）”
	low := strings.ToLower(rawText)
	runes := []rune(low)
	for _, alias := range c.ExpandGroupBotNames(groupID) {
		alRunes := []rune(strings.ToLower(alias))
		if len(alRunes) == 0 {
			continue
		}
		for pos := 0; pos+len(alRunes) <= len(runes); pos++ {
			match := true
			for k := range alRunes {
				if runes[pos+k] != alRunes[k] {
					match = false
					break
				}
			}
			if !match {
				continue
			}
			bStart := pos - 8
			if bStart < 0 {
				bStart = 0
			}
			before := string(runes[bStart:pos])
			if botCallPrefixRe.MatchString(before) {
				return true
			}
			aEnd := pos + len(alRunes) + 8
			if aEnd > len(runes) {
				aEnd = len(runes)
			}
			after := string(runes[pos+len(alRunes) : aEnd])
			for _, loc := range botCallVerbRe.FindAllStringIndex(after, -1) {
				tail := after[loc[1]:]
				if tail != "" {
					firstTail := []rune(tail)[0]
					if strings.ContainsRune("得的了着过", firstTail) {
						continue
					}
				}
				return true
			}
		}
	}
	return false
}

// MessageTargetsOtherBot 1:1 复刻 engine_decision._message_targets_other_bot：
// 判断单条消息是否在叫/提到本群其他 bot（白名单 bot 仅明确使唤第三方 bot 才算）。
func (c *Config) MessageTargetsOtherBot(groupID, rawText string, rawSegs json.RawMessage, isWhitelistedBot bool) bool {
	if c.isCallingOtherBot(groupID, rawText, rawSegs) {
		return true
	}
	if !isWhitelistedBot && c.MentionsOtherBot(groupID, rawText) {
		return true
	}
	return false
}

// IsMultiBotGroup 判断该群是否属于配置了多只 Bot 的热闹群（如五小只群）。
func (c *Config) IsMultiBotGroup(groupID string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	gm, ok := c.Target.GroupMembers[groupID]
	return ok && len(gm.Bots) >= 2
}

// CallsGroupBots 判断消息是否在多 Bot 群里群体点名（如「五小只」），仅在多 Bot 群生效，避免单 Bot 群误触发。
func (c *Config) CallsGroupBots(groupID, text string) bool {
	if !c.IsMultiBotGroup(groupID) || strings.TrimSpace(text) == "" {
		return false
	}
	return strings.Contains(text, "五小只")
}

// LoadUserBlacklist 读取 configs/user_blacklist.json 中的黑名单 QQ 集合。
func LoadUserBlacklist(configDir string) map[int64]bool {
	out := map[int64]bool{}
	raw, err := os.ReadFile(filepath.Join(configDir, "user_blacklist.json"))
	if err != nil {
		return out
	}
	var parsed struct {
		Users map[string]any `json:"users"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return out
	}
	for k := range parsed.Users {
		if id, err := strconv.ParseInt(strings.TrimSpace(k), 10, 64); err == nil && id > 0 {
			out[id] = true
		}
	}
	return out
}

// GroupMembersNote 返回用于静态前缀的群活跃成员陈述。
func (c *Config) GroupMembersNote(groupID string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if gm, ok := c.Target.GroupMembers[groupID]; ok {
		var parts []string
		if len(gm.Bots) > 0 {
			parts = append(parts, "本群常见活跃的 bot 有："+strings.Join(gm.Bots, "、"))
		}
		if len(gm.Users) > 0 {
			parts = append(parts, "常见群友有："+strings.Join(gm.Users, "、"))
		}
		if len(parts) > 0 {
			return "【群聊名单】" + strings.Join(parts, "；") + "。"
		}
	}
	if len(c.Target.CommonActiveMembers) > 0 {
		return "【群聊名单】群里常见活跃的 bot 与用户有：" + strings.Join(c.Target.CommonActiveMembers, "、") + "。"
	}
	return ""
}


// GetCompanionConfig 线程安全获取当前主动陪伴与每日生活状态配置（支持 WebUI 热修改）。
func (c *Config) GetCompanionConfig() CompanionConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Companion
}

// SetCompanionConfig 线程安全更新主动陪伴配置并立即热生效。
func (c *Config) SetCompanionConfig(cc CompanionConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Companion = cc
}
