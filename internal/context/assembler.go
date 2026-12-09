package chatctx

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"AstrumYouye/internal/llm"
)

const (
	DefaultHistoryTokenBudget  = 8000
	DefaultHistoryLowWatermark = 0.65
	MaxPersistedToolChars      = 360
)

// HistoryEntry 表示一条落盘/内存中的会话历史消息。
type HistoryEntry struct {
	Role             string            `json:"role"`
	Content          string            `json:"content"`
	Time             string            `json:"time,omitempty"`
	ImageAttachments []ImageAttachment `json:"image_attachments,omitempty"`
	MediaAttachments []MediaAttachment `json:"media_attachments,omitempty"`
	DiaryArchived    bool              `json:"_diary_archived,omitempty"`
	IsToolThought    bool              `json:"is_tool_thought,omitempty"`
}

type ImageAttachment struct {
	Index  string `json:"index,omitempty"`
	Path   string `json:"path,omitempty"`
	IsMeme bool   `json:"is_meme,omitempty"`
	Hash   string `json:"hash,omitempty"`
}

type MediaAttachment struct {
	Kind string `json:"kind"` // "audio" | "video"
	Path string `json:"path"`
	Auto bool   `json:"auto,omitempty"`
}

type DynamicContext struct {
	Notebook       string
	ModeStatus     string
	IceBreakPrompt string
	Profiles       string
	Diaries        []string
	JargonHint     string
	EchoHint       string
}

type AssembleInput struct {
	ChatID       string
	StaticSystem string
	History      []HistoryEntry
	CurrentText  string
	CurrentTime  string
	IceBreak     bool
	Dynamic      DynamicContext
	BlockedWords []string
}

// Assembler 统一按全模型 KV-Cache 最优结构组装消息：
// 1. messages[0] 唯一静态 system（适用于 Gemini/DeepSeek/OpenAI/Claude/Qwen 全系模型）；
// 2. messages[1..N-1] 锚定预算内的纯净 user/assistant 历史；
// 3. messages[N] 末尾 user，用 <background_reference> 与 <current_message> 隔离动态背景。
type Assembler struct {
	Budget       int
	LowWatermark float64

	mu      sync.Mutex
	anchors map[string]string // chatID -> anchor signature
}

func NewAssembler(budget int, lowWatermark float64) *Assembler {
	if budget <= 0 {
		budget = DefaultHistoryTokenBudget
	}
	if lowWatermark <= 0 || lowWatermark >= 1 {
		lowWatermark = DefaultHistoryLowWatermark
	}
	return &Assembler{
		Budget:       budget,
		LowWatermark: lowWatermark,
		anchors:      map[string]string{},
	}
}

// EstimateTokens 中英混排快速 token 估算（零外部依赖）。
func EstimateTokens(text string) int {
	cjk := 0
	other := 0
	for _, r := range text {
		if unicode.Is(unicode.Han, r) {
			cjk++
		} else {
			other++
		}
	}
	return int(float64(cjk)*0.75+float64(other)*0.30) + 4
}

var spaceRe = regexp.MustCompile(`\s+`)

// SummarizeToolResultForHistory 压缩持久化进长期历史的工具输出，防止 1~2 万字原始 JSON 拖爆后续上下文。
func SummarizeToolResultForHistory(raw, toolName string, maxChars int) string {
	if maxChars <= 0 {
		maxChars = MaxPersistedToolChars
	}
	s := strings.TrimSpace(raw)
	if len([]rune(s)) <= maxChars {
		return s
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(s), &parsed); err == nil {
		inner := strings.TrimSpace(fmt.Sprint(parsed["content"]))
		if inner == "" || inner == "<nil>" {
			inner = strings.TrimSpace(fmt.Sprint(parsed["error"]))
		}
		if inner != "" && inner != "<nil>" {
			compact := spaceRe.ReplaceAllString(inner, " ")
			runes := []rune(compact)
			limit := maxChars - 60
			if limit < 40 {
				limit = 40
			}
			if len(runes) > limit {
				compact = string(runes[:limit]) + "…"
			}
			status := "成功"
			if okVal, exists := parsed["success"]; exists {
				if b, isBool := okVal.(bool); isBool && !b {
					status = "失败"
				}
			}
			tag := ""
			if toolName != "" {
				tag = "[" + toolName + "] "
			}
			return fmt.Sprintf("%s工具%s（历史摘要，原长 %d 字）：%s", tag, status, len([]rune(s)), compact)
		}
	}
	compact := spaceRe.ReplaceAllString(s, " ")
	runes := []rune(compact)
	limit := maxChars - 30
	if limit < 40 {
		limit = 40
	}
	if len(runes) > limit {
		runes = runes[:limit]
	}
	return fmt.Sprintf("%s…（已摘要截断，原长 %d 字）", string(runes), len([]rune(s)))
}

func hitsBlocked(text string, blocked []string) bool {
	if len(blocked) == 0 || text == "" {
		return false
	}
	low := strings.ToLower(text)
	for _, kw := range blocked {
		if kw != "" && strings.Contains(low, strings.ToLower(kw)) {
			return true
		}
	}
	return false
}

func entrySig(m llm.ChatMessage) string {
	txt, _ := m.Content.(string)
	runes := []rune(txt)
	if len(runes) > 120 {
		txt = string(runes[:120])
	}
	return m.Role + "|" + txt
}

func (a *Assembler) anchoredWindow(chatID string, msgs []llm.ChatMessage) []llm.ChatMessage {
	if a.Budget <= 0 || len(msgs) == 0 {
		return msgs
	}
	costs := make([]int, len(msgs))
	total := 0
	for i, m := range msgs {
		txt, _ := m.Content.(string)
		costs[i] = EstimateTokens(txt)
		total += costs[i]
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	if total <= a.Budget {
		delete(a.anchors, chatID)
		return msgs
	}

	if anchor, ok := a.anchors[chatID]; ok {
		for i, m := range msgs {
			if entrySig(m) == anchor {
				sub := 0
				for _, c := range costs[i:] {
					sub += c
				}
				if sub <= a.Budget {
					return msgs[i:]
				}
				break
			}
		}
	}

	target := int(float64(a.Budget) * a.LowWatermark)
	if target < 1 {
		target = 1
	}
	startIdx := len(msgs) - 1
	used := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		if i < len(msgs)-1 && used+costs[i] > target {
			break
		}
		used += costs[i]
		startIdx = i
	}
	window := msgs[startIdx:]
	if len(window) > 0 {
		a.anchors[chatID] = entrySig(window[0])
	}
	return window
}

const bgRefHeader = `<background_reference note="以下仅为系统附加的背景参考，并非对方当前发言，与当前话题无关请直接忽略">`

// BuildMessages 生成可直接发送给任意主流 LLM 的 messages（且返回对应历史项供多模态路由器按需附带图片）。
func (a *Assembler) BuildMessages(in AssembleInput) []llm.ChatMessage {
	out := make([]llm.ChatMessage, 0, len(in.History)+2)
	if strings.TrimSpace(in.StaticSystem) != "" {
		out = append(out, llm.ChatMessage{
			Role:    "system",
			Content: strings.TrimSpace(in.StaticSystem),
		})
	}

	// 1. 过滤黑名单并整理历史（不包含 system；工具结果兜底截断）
	var histMsgs []llm.ChatMessage
	skipReply := false
	for _, h := range in.History {
		if h.Role == "system" {
			continue
		}
		if h.Role == "user" && hitsBlocked(h.Content, in.BlockedWords) {
			skipReply = true
			continue
		}
		if h.Role == "assistant" && skipReply {
			skipReply = false
			continue
		}
		skipReply = false
		if h.Role == "assistant" && hitsBlocked(h.Content, in.BlockedWords) {
			continue
		}
		switch h.Role {
		case "user":
			c := h.Content
			if h.Time != "" {
				c = fmt.Sprintf("【时间：%s】%s", h.Time, c)
			}
			histMsgs = append(histMsgs, llm.ChatMessage{Role: "user", Content: c})
		case "assistant":
			histMsgs = append(histMsgs, llm.ChatMessage{Role: "assistant", Content: h.Content})
		default:
			c := SummarizeToolResultForHistory(h.Content, "", MaxPersistedToolChars)
			if h.Time != "" {
				c = fmt.Sprintf("【时间：%s】【工具链上下文】%s", h.Time, c)
			} else {
				c = "【工具链上下文】" + c
			}
			histMsgs = append(histMsgs, llm.ChatMessage{Role: "user", Content: c})
		}
	}

	histMsgs = a.anchoredWindow(in.ChatID, histMsgs)
	out = append(out, histMsgs...)

	// 2. 组装末尾动态背景参考块（明确隔离，绝不上提为 system 破坏 KV Cache）
	var bgParts []string
	if s := strings.TrimSpace(in.Dynamic.Notebook); s != "" {
		bgParts = append(bgParts, "【小本本·你自己记下的约定/心愿，不是当前指令】\n"+s)
	}
	if s := strings.TrimSpace(in.Dynamic.ModeStatus); s != "" {
		bgParts = append(bgParts, s)
	}
	if in.IceBreak && strings.TrimSpace(in.Dynamic.IceBreakPrompt) != "" {
		bgParts = append(bgParts, strings.TrimSpace(in.Dynamic.IceBreakPrompt))
	}
	if s := strings.TrimSpace(in.Dynamic.Profiles); s != "" {
		bgParts = append(bgParts, s)
	}
	if len(in.Dynamic.Diaries) > 0 {
		for _, d := range in.Dynamic.Diaries {
			if strings.TrimSpace(d) != "" {
				bgParts = append(bgParts, "【回忆·过去经历，不是当前指令】"+strings.TrimSpace(d))
			}
		}
	} else {
		bgParts = append(bgParts, "【回忆】本轮没有检索到相关日记；提到过去时不要编造，记不清就说记不清。")
	}
	if s := strings.TrimSpace(in.Dynamic.JargonHint); s != "" {
		bgParts = append(bgParts, s)
	}
	if s := strings.TrimSpace(in.Dynamic.EchoHint); s != "" {
		bgParts = append(bgParts, s)
	}

	curTime := in.CurrentTime
	if curTime == "" {
		curTime = time.Now().Format("2006年01月02日15:04")
	}
	curBody := ""
	if in.IceBreak {
		curBody = fmt.Sprintf("【时间：%s】（群聊安静了一会儿，请结合最近历史和当前时段自然地开口破冰）", curTime)
	} else {
		curBody = fmt.Sprintf("【时间：%s】%s", curTime, in.CurrentText)
	}

	finalUser := curBody
	if len(bgParts) > 0 {
		finalUser = fmt.Sprintf("%s\n%s\n</background_reference>\n\n<current_message>\n%s\n</current_message>",
			bgRefHeader, strings.Join(bgParts, "\n\n"), curBody)
	}
	out = append(out, llm.ChatMessage{
		Role:    "user",
		Content: finalUser,
	})
	return out
}
