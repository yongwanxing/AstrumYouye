package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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
	Profile      string
	BaseURL      string
	APIKey       string
	Model        string
	Thinking     bool
	MaxTokens    int
	Capabilities ModelCapabilities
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
	AmapAPIKey     string `yaml:"amap_api_key"`
	TavilyAPIKey   string `yaml:"tavily_api_key"`
	DeepSeekAPIKey string `yaml:"deepseek_api_key"`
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
	MCPServers              []MCPServerConfig   `yaml:"mcp_servers"`
	DailyJobs               DailyJobsConfig     `yaml:"daily_jobs"`
	StatusPullEnabled       bool             `yaml:"status_pull_enabled"`
	StatusPullURL           string           `yaml:"status_pull_url"`
	StatusPullToken         string           `yaml:"status_pull_token"`
	StatusPullTimeout       float64          `yaml:"status_pull_timeout"`
	StatusPullCacheTTL      float64          `yaml:"status_pull_cache_ttl"`
	Debug                   bool             `yaml:"debug"`

	mu            sync.RWMutex
	activeProfile string // "main" | "backup"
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
			ForceReplyDebounceSeconds: 1.8,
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

// GetQZoneConfig 线程安全读取 QQ 空间自主动态与社交互动开关（支持 WebUI 运行时热切换）。
func (c *Config) GetQZoneConfig() QZoneMonitorConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()
	q := c.QZoneMonitor
	if q.PollInterval <= 0 {
		q.PollInterval = 240
	}
	if q.MaxDailyPosts <= 0 {
		q.MaxDailyPosts = 2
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

// PrimaryAndBackupRoutes 按当前激活的 profile 返回 (首选线路, 备用线路)。
func (c *Config) PrimaryAndBackupRoutes() (ModelRoute, ModelRoute) {
	mainRoute := ModelRoute{
		Profile:   "main",
		BaseURL:   c.API.LLMBaseURL,
		APIKey:    c.API.LLMAPIKey,
		Model:     c.Model.LLM,
		Thinking:  c.Model.MainChatThinking,
		MaxTokens: c.Model.MainChatMaxTokens,
		Capabilities: ModelCapabilities{
			NativeVision:  c.Model.LLMNativeVisionEnabled,
			NativeAudio:   c.Model.LLMNativeMediaEnabled,
			NativeVideo:   c.Model.LLMNativeMediaEnabled,
			SupportsTools: true,
		},
	}
	backupRoute := ModelRoute{
		Profile:   "backup",
		BaseURL:   c.API.BackupBaseURL,
		APIKey:    c.API.BackupAPIKey,
		Model:     c.Model.Backup,
		Thinking:  c.Model.MainChatThinking,
		MaxTokens: c.Model.MainChatMaxTokens,
		Capabilities: ModelCapabilities{
			NativeVision:  c.Model.BackupNativeVisionEnabled,
			NativeAudio:   c.Model.BackupNativeMediaEnabled,
			NativeVideo:   c.Model.BackupNativeMediaEnabled,
			SupportsTools: true,
		},
	}
	if c.ActiveProfile() == "backup" && strings.TrimSpace(backupRoute.Model) != "" {
		return backupRoute, mainRoute
	}
	return mainRoute, backupRoute
}

// IsTargetGroup 严格采用默认拒绝（fail-closed）：未显式配置授权群时一律返回 false，防止意外越界发群。
func (c *Config) IsTargetGroup(groupID int64) bool {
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

func (c *Config) IsWhitelistedBot(userID int64) bool {
	for _, id := range c.Target.Whitelist {
		if id == userID {
			return true
		}
	}
	return false
}

func (c *Config) IsKnownBot(userID int64) bool {
	if userID <= 0 {
		return false
	}
	if c.IsWhitelistedBot(userID) {
		return true
	}
	for _, id := range c.Target.BotQQs {
		if id == userID {
			return true
		}
	}
	return false
}

// MentionsOtherBot 检测消息是否在点名本群其他 bot（而非幽夜），避免插嘴其他 bot 的对话。
func (c *Config) MentionsOtherBot(groupID, text string) bool {
	gm, ok := c.Target.GroupMembers[groupID]
	if !ok || len(gm.Bots) == 0 || strings.TrimSpace(text) == "" {
		return false
	}
	low := strings.ToLower(text)
	selfLow := strings.ToLower(strings.TrimSpace(c.RobotName))
	for _, botName := range gm.Bots {
		bn := strings.ToLower(strings.TrimSpace(botName))
		if bn == "" || bn == selfLow {
			continue
		}
		if strings.Contains(low, bn) {
			return true
		}
	}
	return false
}

// IsMultiBotGroup 判断该群是否属于配置了多只 Bot 的热闹群（如五小只群）。
func (c *Config) IsMultiBotGroup(groupID string) bool {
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
