package webui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

var configSaveMu sync.Mutex

type ConfigOptionSchema struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

type ConfigFieldSchema struct {
	Path    string               `json:"path"`
	Label   string               `json:"label"`
	Hint    string               `json:"hint,omitempty"`
	Type    string               `json:"type"` // "str" | "int" | "float" | "bool" | "list_int" | "list_str" | "json"
	Default any                  `json:"default"`
	Options []ConfigOptionSchema `json:"options,omitempty"`
	Secret  bool                 `json:"secret,omitempty"`
	Unit    string               `json:"unit,omitempty"`
	Min     *float64             `json:"min,omitempty"`
	Max     *float64             `json:"max,omitempty"`
	Step    *float64             `json:"step,omitempty"`
}

type ConfigSectionSchema struct {
	ID       string              `json:"id"`
	Title    string              `json:"title"`
	Subtitle string              `json:"subtitle"`
	Icon     string              `json:"icon"`
	Fields   []ConfigFieldSchema `json:"fields"`
}

var secretFieldRe = regexp.MustCompile(`(?i)key|token|secret|password|passwd`)

func fptr(v float64) *float64 { return &v }

func buildConfigSections() []ConfigSectionSchema {
	return []ConfigSectionSchema{
		{
			ID: "identity", Title: "基础身份与安全", Subtitle: "设置机器人昵称、主人称呼与消息长度护栏。", Icon: "✦",
			Fields: []ConfigFieldSchema{
				{Path: "robot_name", Label: "机器人昵称", Hint: "对外展示和提示词里的名字", Type: "str", Default: "幽夜"},
				{Path: "master_name", Label: "主人称呼", Hint: "人设中记录的机主名片", Type: "str", Default: "主人"},
				{Path: "max_message_length", Label: "单条消息长度上限", Type: "int", Default: 150, Unit: "字"},
				{Path: "received_message_max_chars", Label: "入站消息截断上限", Type: "int", Default: 8000, Unit: "字"},
			},
		},
		{
			ID: "api", Title: "API 接口与密钥", Subtitle: "配置主备对话模型、视觉理解与绘图接口地址及 API Key。", Icon: "🔑",
			Fields: []ConfigFieldSchema{
				{Path: "api.llm_base_url", Label: "主模型接口地址", Type: "str", Default: "http://127.0.0.1:8317/v1"},
				{Path: "api.llm_api_key", Label: "主模型 API Key", Type: "str", Default: "", Secret: true},
				{Path: "api.backup_base_url", Label: "备用模型接口地址", Type: "str", Default: "https://api.deepseek.com/v1"},
				{Path: "api.backup_api_key", Label: "备用模型 API Key", Type: "str", Default: "", Secret: true},
				{Path: "api.image_process_url", Label: "视觉兜底接口地址", Type: "str", Default: "https://api.deepseek.com/v1"},
				{Path: "api.image_process_api_key", Label: "视觉兜底 API Key", Type: "str", Default: "", Secret: true},
				{Path: "api.image_gen_url", Label: "画图接口地址", Type: "str", Default: "http://127.0.0.1:8317/v1"},
				{Path: "api.image_gen_api_key", Label: "画图 API Key", Type: "str", Default: "", Secret: true},
			},
		},
		{
			ID: "model", Title: "模型与多模态", Subtitle: "主备对话模型、原生高清看图/音视频、配额上限与思考控制。", Icon: "🧠",
			Fields: []ConfigFieldSchema{
				{Path: "model.llm", Label: "主对话模型", Type: "str", Default: "gemini-4-hydrogen-xhigh"},
				{Path: "model.backup", Label: "备用对话模型", Type: "str", Default: "deepseek-flash"},
				{Path: "model.vision", Label: "视觉兜底模型", Type: "str", Default: "deepseek-flash"},
				{Path: "model.image_gen", Label: "画图模型", Type: "str", Default: "gpt-image-2.6-sunburst"},
				{Path: "model.llm_native_vision_enabled", Label: "主模型原生识图", Type: "bool", Default: true},
				{Path: "model.backup_native_vision_enabled", Label: "备模型原生识图", Type: "bool", Default: true},
				{Path: "model.llm_native_media_enabled", Label: "主模型原生听音/看视频", Type: "bool", Default: true},
				{Path: "model.backup_native_media_enabled", Label: "备模型原生音视频", Type: "bool", Default: false},
				{Path: "model.native_media_max_mb", Label: "原生音视频体积上限", Type: "int", Default: 18, Unit: "MB"},
				{Path: "model.native_vision_max_images", Label: "单次最多原生图数", Type: "int", Default: 12, Unit: "张"},
				{Path: "model.main_chat_max_tokens", Label: "主对话最大输出 Token", Type: "int", Default: 2048},
				{Path: "model.disable_thinking", Label: "关闭思考模式", Type: "bool", Default: true},
				{
					Path: "model.reasoning_effort", Label: "主对话思考强度",
					Hint:    "修改后自动热生效；留空则沿用模型默认，推荐 low 兼顾机灵度与响应速度",
					Type:    "str",
					Default: "",
					Options: []ConfigOptionSchema{
						{Value: "", Label: "默认（随 disable_thinking / 模型默认）"},
						{Value: "none", Label: "关闭思考（none，最快）"},
						{Value: "low", Label: "轻思考（low，推荐：机灵且快）"},
						{Value: "medium", Label: "中度思考（medium）"},
						{Value: "high", Label: "深度思考（high，较慢）"},
					},
				},
			},
		},
		{
			ID: "connection", Title: "QQ 连接配置", Subtitle: "NapCat OneBot WebSocket 连接地址、鉴权 Token 与机器人 QQ 号。", Icon: "🔌",
			Fields: []ConfigFieldSchema{
				{Path: "connection.napcat_ws_url", Label: "NapCat WebSocket 地址", Type: "str", Default: "ws://127.0.0.1:3100"},
				{Path: "connection.napcat_ws_token", Label: "NapCat WS Token", Type: "str", Default: "", Secret: true},
				{Path: "connection.qq", Label: "机器人 QQ 号", Type: "int", Default: 0},
			},
		},
		{
			ID: "target", Title: "目标群聊与名单", Subtitle: "私聊主人 QQ、生效群号、白名单 Bot 及各群活跃成员表。", Icon: "👥",
			Fields: []ConfigFieldSchema{
				{Path: "target.qq", Label: "主人真实 QQ 号", Hint: "协议级唯一认人凭证", Type: "int", Default: 0},
				{Path: "target.groups", Label: "生效群号列表", Type: "list_int", Default: []int64{}},
				{Path: "target.whitelist", Label: "白名单 Bot QQ", Type: "list_int", Default: []int64{}},
				{Path: "target.common_active_members", Label: "常见活跃群友", Type: "list_str", Default: []string{}},
			},
		},
		{
			ID: "timing", Title: "防抖与气泡节奏", Subtitle: "群消息合并防抖窗口、LLM 语义断句分气泡、工具调用上限与网络超时。", Icon: "⏱",
			Fields: []ConfigFieldSchema{
				{Path: "timing.debounce_time", Label: "普通群聊防抖窗口", Type: "float", Default: 32.0, Unit: "秒", Step: fptr(0.5)},
				{Path: "timing.force_reply_debounce_seconds", Label: "强呼短防抖窗口", Type: "float", Default: 1.8, Unit: "秒", Step: fptr(0.1)},
				{Path: "timing.sentence_split_enabled", Label: "首句边生成边发送", Type: "bool", Default: true},
				{Path: "timing.tool_call_max_rounds", Label: "工具最大连调轮数", Type: "int", Default: 6, Unit: "轮"},
			},
		},
		{
			ID: "reply_style", Title: "队形复读与互动风格", Subtitle: "多气泡表情包上限以及群聊排队形复读的触发条件与冷却。", Icon: "💬",
			Fields: []ConfigFieldSchema{
				{Path: "reply_style.multi_bubble_enabled", Label: "启用多气泡分条回复", Type: "bool", Default: true},
				{Path: "reply_style.max_bubbles_per_reply", Label: "单次回复最多气泡数", Type: "int", Default: 3},
				{Path: "reply_style.max_memes_per_reply", Label: "单次回复最多表情包", Type: "int", Default: 1},
				{Path: "reply_style.echo_enabled", Label: "启用群聊排队形复读", Type: "bool", Default: true},
			},
		},
		{
			ID: "rag", Title: "记忆与日记 (RAG)", Subtitle: "配置向量日记召回条数、短期对话保留及自动总结写日记阈值。", Icon: "📖",
			Fields: []ConfigFieldSchema{
				{Path: "rag.enabled", Label: "启用记忆召回", Type: "bool", Default: true},
				{Path: "rag.retrieval_top_k", Label: "召回日记上限", Type: "int", Default: 20},
				{Path: "rag.keep_last_dialogue", Label: "保留短期对话轮数", Type: "int", Default: 24},
				{Path: "diary.min_turns", Label: "自动写日记最少轮数", Type: "int", Default: 24},
				{Path: "diary.idle_seconds", Label: "安静多久触发写日记", Type: "int", Default: 600, Unit: "秒"},
			},
		},
		{
			ID: "energy", Title: "精力与注意力", Subtitle: "调整“生物感”精力消耗/恢复速率、回复活跃门槛与关键词敏感度。", Icon: "⚡",
			Fields: []ConfigFieldSchema{
				{Path: "energy.initial", Label: "初始精力", Type: "float", Default: 100.0},
				{Path: "energy.max", Label: "精力上限", Type: "float", Default: 100.0},
				{Path: "energy.cost_per_reply", Label: "单次回复消耗精力", Type: "float", Default: 9.0},
				{Path: "energy.recovery_per_min", Label: "每分钟恢复精力", Type: "float", Default: 0.7, Step: fptr(0.1)},
				{Path: "energy.min_active", Label: "最低活跃精力门槛", Type: "float", Default: 35.0},
				{Path: "attention.sensitivity", Label: "群活跃度敏感系数", Type: "float", Default: 0.12, Step: fptr(0.01)},
				{Path: "attention.decay_level", Label: "10分钟半衰系数", Type: "float", Default: 0.65, Step: fptr(0.05)},
				{Path: "attention.sigmoid_centre", Label: "Sigmoid 中心点", Type: "float", Default: 50.0},
				{Path: "attention.sigmoid_alpha", Label: "Sigmoid 陡峭度", Type: "float", Default: 0.08, Step: fptr(0.01)},
			},
		},
		{
			ID: "qzone", Title: "QQ 空间自主动态", Subtitle: "由幽夜自己决定何时发说说、何时刷动态、要不要点赞与评论（默认开启，概览页支持免重启实时切换）。", Icon: "🌙",
			Fields: []ConfigFieldSchema{
				{Path: "qzone_monitor.enabled", Label: "启用 QQ 空间自主模式（总开关）", Type: "bool", Default: true},
				{Path: "qzone_monitor.auto_publish_mood", Label: "自主决定主动发说说", Hint: "有感而发时自己发动态，深夜静默防打扰", Type: "bool", Default: true},
				{Path: "qzone_monitor.auto_browse_feeds", Label: "自主刷好友空间动态", Type: "bool", Default: true},
				{Path: "qzone_monitor.auto_like_friends", Label: "允许自主决定点赞", Type: "bool", Default: true},
				{Path: "qzone_monitor.auto_comment_friends", Label: "允许自主决定评论", Type: "bool", Default: true},
				{Path: "qzone_monitor.auto_reply_comments", Label: "自主回复自己说说的新评论", Type: "bool", Default: true},
				{Path: "qzone_monitor.max_daily_posts", Label: "每日最多自主发说说", Type: "int", Default: 2, Unit: "条"},
				{Path: "qzone_monitor.min_post_interval_hours", Label: "两次发说说最短间隔", Type: "int", Default: 4, Unit: "小时"},
				{Path: "qzone_monitor.poll_interval", Label: "空间巡逻基准间隔", Type: "int", Default: 240, Unit: "秒"},
			},
		},
		{
			ID: "daily_poster", Title: "每日群聊日报海报", Subtitle: "每晚自动总结当日活跃群聊并渲染月夜群报海报（默认关闭，随时可手动点名预览）。", Icon: "🗞️",
			Fields: []ConfigFieldSchema{
				{Path: "daily_poster.enabled", Label: "启用每晚自动发群报", Type: "bool", Default: false},
				{Path: "daily_poster.time", Label: "定时发送时间 (HH:MM)", Type: "str", Default: "23:30"},
				{Path: "daily_poster.min_messages", Label: "当日最低发言门槛", Type: "int", Default: 20, Unit: "条"},
				{Path: "daily_poster.theme", Label: "默认配色主题 (gothic / cream)", Type: "str", Default: "gothic"},
			},
		},
		{
			ID: "search", Title: "外部搜索与状态感知", Subtitle: "指定默认联网搜索引擎（Google / Tavily / DeepSeek），配置高德地图、搜索密钥与主人桌面状态按需拉取。", Icon: "🌐",
			Fields: []ConfigFieldSchema{
				{
					Path: "search.provider", Label: "默认联网搜索平台",
					Hint:    "切换后无需重启立即生效；支持 Google Search Grounding（复用 Gemini 通道）或自动回退",
					Type:    "str",
					Default: "tavily",
					Options: []ConfigOptionSchema{
						{Value: "google", Label: "Google 优先（Gemini Grounding，失败回退 Tavily）"},
						{Value: "google_only", Label: "仅指定 Google（Gemini Grounding，不回退）"},
						{Value: "tavily", Label: "Tavily 优先（默认，失败回退 DeepSeek）"},
						{Value: "deepseek", Label: "DeepSeek 优先（失败回退 Tavily）"},
						{Value: "tavily_only", Label: "仅指定 Tavily（不回退）"},
						{Value: "deepseek_only", Label: "仅指定 DeepSeek（不回退）"},
					},
				},
				{Path: "search.gemini_model", Label: "Google 搜索模型", Hint: "用于 Gemini Google Search Grounding（如 gemini-3.8-flash / gemini-3.5-flash-lite）", Type: "str", Default: "gemini-3.8-flash"},
				{Path: "search.gemini_base_url", Label: "Google 搜索接口地址（可选）", Hint: "留空自动复用当前配置中的 Gemini 备线或主线 BaseURL", Type: "str", Default: ""},
				{Path: "search.gemini_api_key", Label: "Google 搜索 Key（可选）", Hint: "留空自动复用对应线路的 API Key", Type: "str", Default: "", Secret: true},
				{Path: "search.tavily_api_key", Label: "Tavily 搜索 Key", Type: "str", Default: "", Secret: true},
				{Path: "search.deepseek_api_key", Label: "DeepSeek Search Key", Type: "str", Default: "", Secret: true},
				{Path: "search.amap_api_key", Label: "高德地图 Key", Type: "str", Default: "", Secret: true},
			},
		},
		{
			ID: "companion", Title: "主动陪伴与活人感生活线", Subtitle: "控制主人电脑状态轻陪伴（熬夜催睡/专注休息）、生日与小本本日程记挂、以及幽夜每日四时段小日子状态线（修改立即热生效）。", Icon: "🌙",
			Fields: []ConfigFieldSchema{
				{Path: "companion.master_care_enabled", Label: "主人电脑状态轻陪伴", Hint: "需同时开启 status_pull_enabled；支持熬夜催睡与连续专注歇息提醒", Type: "bool", Default: true},
				{Path: "companion.late_night_start_hour", Label: "熬夜催睡起始小时", Type: "int", Default: 1, Unit: "点"},
				{Path: "companion.late_night_end_hour", Label: "熬夜催睡结束小时", Type: "int", Default: 5, Unit: "点"},
				{Path: "companion.max_daily_master_care", Label: "每日主动陪伴上限", Hint: "严格防打扰，默认每天最多 2 次", Type: "int", Default: 2, Unit: "次"},
				{Path: "companion.care_cooldown_hours", Label: "两次陪伴最短冷却", Type: "int", Default: 4, Unit: "小时"},
				{Path: "companion.birthday_care_enabled", Label: "生日与重要日程自动记挂", Hint: "自动记挂主人/幽夜/熟人生日与小本本当日约定", Type: "bool", Default: true},
				{Path: "companion.daily_life_state_enabled", Label: "幽夜每日四时段小日子状态线", Hint: "早/午/晚/深夜生成简短心情底色，仅用于冷场破冰与 QQ 空间说说灵感（绝不污染日常连续聊天）", Type: "bool", Default: true},
			},
		},
	}
}

func maskAny(v any, key string) any {
	switch tv := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(tv))
		for k, val := range tv {
			out[k] = maskAny(val, k)
		}
		return out
	case []any:
		out := make([]any, len(tv))
		for i, item := range tv {
			out[i] = maskAny(item, key)
		}
		return out
	case string:
		if secretFieldRe.MatchString(key) && strings.TrimSpace(tv) != "" {
			return "***"
		}
		return RedactSecrets(tv)
	default:
		return v
	}
}

func getNestedMap(root map[string]any, path string, def any) any {
	parts := strings.Split(path, ".")
	var cur any = root
	for _, p := range parts {
		m, ok := cur.(map[string]any)
		if !ok {
			return def
		}
		next, exists := m[p]
		if !exists || next == nil {
			return def
		}
		cur = next
	}
	return cur
}

func setNestedMap(root map[string]any, path string, val any) {
	parts := strings.Split(path, ".")
	cur := root
	for i := 0; i < len(parts)-1; i++ {
		p := parts[i]
		next, ok := cur[p].(map[string]any)
		if !ok {
			next = map[string]any{}
			cur[p] = next
		}
		cur = next
	}
	cur[parts[len(parts)-1]] = val
}

func coerceSchemaValue(f ConfigFieldSchema, raw any) (any, error) {
	switch f.Type {
	case "bool":
		switch v := raw.(type) {
		case bool:
			return v, nil
		case string:
			return strings.ToLower(strings.TrimSpace(v)) == "true" || v == "1", nil
		default:
			return false, nil
		}
	case "int":
		n, err := parseStrictInt64(raw)
		if err != nil {
			return nil, fmt.Errorf("「%s」需要整数：%v", f.Label, err)
		}
		return n, nil
	case "float":
		switch v := raw.(type) {
		case float64:
			return v, nil
		case int64:
			return float64(v), nil
		case int:
			return float64(v), nil
		case json.Number:
			return v.Float64()
		default:
			s := strings.TrimSpace(fmt.Sprint(raw))
			if s == "" {
				return 0.0, nil
			}
			return strconv.ParseFloat(s, 64)
		}
	case "list_int":
		arr, ok := raw.([]any)
		if !ok {
			return []int64{}, nil
		}
		out := make([]int64, 0, len(arr))
		for _, it := range arr {
			if it == nil {
				continue
			}
			if str, isStr := it.(string); isStr && strings.TrimSpace(str) == "" {
				continue
			}
			n, err := parseStrictInt64(it)
			if err != nil {
				return nil, fmt.Errorf("「%s」包含非整数项：%v", f.Label, it)
			}
			out = append(out, n)
		}
		return out, nil
	case "list_str":
		arr, ok := raw.([]any)
		if !ok {
			return []string{}, nil
		}
		out := make([]string, 0, len(arr))
		for _, it := range arr {
			s := strings.TrimSpace(fmt.Sprint(it))
			if s != "" {
				out = append(out, s)
			}
		}
		return out, nil
	default:
		return strings.TrimSpace(fmt.Sprint(raw)), nil
	}
}

// parseStrictInt64 兼容 JSON 解码出来的 float64（如 10 位 QQ 号避免 fmt.Sprint 变成科学计数法 3.58e+09）、
// json.Number、int/int64 以及纯整数字符串，同时拒绝真正的小数或非法字符。
func parseStrictInt64(raw any) (int64, error) {
	switch v := raw.(type) {
	case int64:
		return v, nil
	case int:
		return int64(v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, fmt.Errorf("%v", v)
		}
		return int64(v), nil
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n, nil
		}
		f, err := v.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
			return 0, fmt.Errorf("%s", v.String())
		}
		return int64(f), nil
	default:
		s := strings.TrimSpace(fmt.Sprint(raw))
		if s == "" {
			return 0, nil
		}
		return strconv.ParseInt(s, 10, 64)
	}
}

// restoreRedactedYAMLFields 当源码编辑器回传了 ***REDACTED*** 或部分脱敏占位值时，
// 从磁盘已有配置文件中自动保留原明文密钥，防止保存普通配置时覆盖毁坏密钥。
func restoreRedactedYAMLFields(cfgPath, newContent string) (string, error) {
	if strings.TrimSpace(cfgPath) == "" {
		return newContent, nil
	}
	oldBytes, err := os.ReadFile(cfgPath)
	if err != nil || len(bytes.TrimSpace(oldBytes)) == 0 {
		return newContent, nil
	}
	var oldDoc, newDoc yaml.Node
	if err := yaml.Unmarshal(oldBytes, &oldDoc); err != nil {
		return newContent, nil
	}
	if err := yaml.Unmarshal([]byte(newContent), &newDoc); err != nil {
		return newContent, err
	}
	oldScalars := map[string]*yaml.Node{}
	collectScalarNodes(&oldDoc, "", oldScalars)
	if restoreYAMLNode(&newDoc, "", oldScalars) {
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(&newDoc); err == nil {
			_ = enc.Close()
			return buf.String(), nil
		}
	}
	return newContent, nil
}

func collectScalarNodes(n *yaml.Node, prefix string, out map[string]*yaml.Node) {
	if n == nil {
		return
	}
	switch n.Kind {
	case yaml.DocumentNode:
		for _, ch := range n.Content {
			collectScalarNodes(ch, prefix, out)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			path := k.Value
			if prefix != "" {
				path = prefix + "." + k.Value
			}
			collectScalarNodes(v, path, out)
		}
	case yaml.SequenceNode:
		for i, ch := range n.Content {
			collectScalarNodes(ch, fmt.Sprintf("%s[%d]", prefix, i), out)
		}
	case yaml.ScalarNode:
		if prefix != "" {
			out[prefix] = n
		}
	}
}

func isRedactedPlaceholder(val string) bool {
	v := strings.TrimSpace(val)
	return v == "***REDACTED***" || strings.Contains(v, "…***…")
}

func restoreYAMLNode(n *yaml.Node, prefix string, oldScalars map[string]*yaml.Node) bool {
	if n == nil {
		return false
	}
	changed := false
	switch n.Kind {
	case yaml.DocumentNode:
		for _, ch := range n.Content {
			if restoreYAMLNode(ch, prefix, oldScalars) {
				changed = true
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			path := k.Value
			if prefix != "" {
				path = prefix + "." + k.Value
			}
			if restoreYAMLNode(v, path, oldScalars) {
				changed = true
			}
		}
	case yaml.SequenceNode:
		for i, ch := range n.Content {
			if restoreYAMLNode(ch, fmt.Sprintf("%s[%d]", prefix, i), oldScalars) {
				changed = true
			}
		}
	case yaml.ScalarNode:
		if prefix != "" && isRedactedPlaceholder(n.Value) {
			if orig, ok := oldScalars[prefix]; ok && orig != nil && strings.TrimSpace(orig.Value) != "" {
				n.Value = orig.Value
				n.Tag = orig.Tag
				n.Style = orig.Style
				changed = true
			}
		}
	}
	return changed
}

func saveConfigYAMLWithBackup(projectRoot, cfgPath, content string) (string, error) {
	if strings.TrimSpace(content) == "" {
		return "", fmt.Errorf("配置内容为空")
	}
	var parsed map[string]any
	if err := yaml.Unmarshal([]byte(content), &parsed); err != nil {
		return "", fmt.Errorf("YAML 语法错误: %w", err)
	}
	if len(parsed) == 0 {
		return "", fmt.Errorf("配置顶层必须是键值对象")
	}
	for _, req := range []string{"robot_name", "api", "model", "connection", "target"} {
		if _, ok := parsed[req]; !ok {
			return "", fmt.Errorf("缺少必要配置项：%s", req)
		}
	}
	configSaveMu.Lock()
	defer configSaveMu.Unlock()

	backupDir := filepath.Join(projectRoot, "backups")
	_ = os.MkdirAll(backupDir, 0o755)
	backupName := fmt.Sprintf("config_%s.yaml", time.Now().Format("20060102_150405"))
	if old, err := os.ReadFile(cfgPath); err == nil {
		_ = os.WriteFile(filepath.Join(backupDir, backupName), old, 0o600)
	}
	tmpFile, err := os.CreateTemp(filepath.Dir(cfgPath), "config.*.tmp")
	if err != nil {
		return "", err
	}
	tmpName := tmpFile.Name()
	if _, err := tmpFile.WriteString(content); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := os.Rename(tmpName, cfgPath); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	return backupName, nil
}
