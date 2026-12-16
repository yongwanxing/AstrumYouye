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
	DefaultHistoryMaxMsgs      = 96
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
	LifeState      string
	MasterStatus   string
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
	ForceReply   bool
	Dynamic      DynamicContext
	BlockedWords []string
}

// TurnImageRefs 标明组装后 messages 中某条历史 user 消息携带的图片附件，供多模态路由器加载历史 4 轮原生视觉。
type TurnImageRefs struct {
	MessageIndex int
	Attachments  []ImageAttachment
}

// Assembler 统一按全模型 KV-Cache 最优结构组装消息：
// 1. messages[0] 唯一静态 system（适用于 Gemini/DeepSeek/OpenAI/Claude/Qwen 全系模型）；
// 2. messages[1..N-1] 锚定预算内的纯净 user/assistant 历史；
// 3. messages[N] 末尾 user，用 <background_reference> 与 <current_message> 隔离动态背景。
type Assembler struct {
	Budget       int
	MaxMsgs      int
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
		MaxMsgs:      DefaultHistoryMaxMsgs,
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

func (a *Assembler) anchoredWindowStart(chatID string, msgs []llm.ChatMessage) int {
	if len(msgs) == 0 || (a.Budget <= 0 && a.MaxMsgs <= 0) {
		return 0
	}
	costs := make([]int, len(msgs))
	total := 0
	for i, m := range msgs {
		txt, _ := m.Content.(string)
		costs[i] = EstimateTokens(txt)
		total += costs[i]
	}

	overBudget := func(tok, count int) bool {
		if a.Budget > 0 && tok > a.Budget {
			return true
		}
		if a.MaxMsgs > 0 && count > a.MaxMsgs {
			return true
		}
		return false
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	if anchor, ok := a.anchors[chatID]; ok {
		for i, m := range msgs {
			if entrySig(m) == anchor {
				sub := 0
				for _, c := range costs[i:] {
					sub += c
				}
				if !overBudget(sub, len(msgs)-i) {
					return i
				}
				break
			}
		}
	}

	if !overBudget(total, len(msgs)) {
		a.anchors[chatID] = entrySig(msgs[0])
		return 0
	}

	targetTokens := int(float64(a.Budget) * a.LowWatermark)
	if a.Budget > 0 && targetTokens < 1 {
		targetTokens = 1
	}
	targetMsgs := int(float64(a.MaxMsgs) * a.LowWatermark)
	if a.MaxMsgs > 0 && targetMsgs < 1 {
		targetMsgs = 1
	}

	startIdx := len(msgs) - 1
	usedTokens := 0
	usedMsgs := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		if i < len(msgs)-1 {
			if a.Budget > 0 && usedTokens+costs[i] > targetTokens {
				break
			}
			if a.MaxMsgs > 0 && usedMsgs+1 > targetMsgs {
				break
			}
		}
		usedTokens += costs[i]
		usedMsgs++
		startIdx = i
	}
	if startIdx < len(msgs) {
		a.anchors[chatID] = entrySig(msgs[startIdx])
	}
	return startIdx
}

func (a *Assembler) anchoredWindow(chatID string, msgs []llm.ChatMessage) []llm.ChatMessage {
	startIdx := a.anchoredWindowStart(chatID, msgs)
	if startIdx <= 0 || startIdx >= len(msgs) {
		return msgs
	}
	return msgs[startIdx:]
}

var kaomojiRe = regexp.MustCompile(`[ヽヾ]?[（(][^（）()\n]{1,18}[）)][ゞゝヾヽノﾉブوงΨ╭╮╯┘っつづσ۶✧✦♡♥☆★♪♫~～〜*]*`)

func isLikelyKaomoji(tok string) bool {
	// 排除纯中文说明括号（如“(无损音质)”）或纯英数变量（如“(go)”）
	hasFaceSymbol := strings.ContainsAny(tok, "ω▽∀･・ᴗзﾉ￣´`╯皿Д^><≧≦◔◕｡╥﹏ಥ_／＼\\*/ฅ")
	if !hasFaceSymbol {
		return false
	}
	hanCount := 0
	for _, r := range tok {
		if unicode.Is(unicode.Han, r) {
			hanCount++
		}
	}
	return hanCount <= 1
}

var freshKaomojiPool = []string{
	"(✧ω✧)", "(๑>◡<๑)", "(ﾉ>ω<)ﾉ", "(≧▽≦)", "ヽ(✿ﾟ▽ﾟ)ノ", "(o´ω`o)",
	"(￣^￣)", "(｀・ω・´)", "(¬_¬)", "(￣▽￣)ノ", "(๑•̀ㅂ•́)و✧",
	"(〃ﾉωﾉ)", "(*/ω＼*)", "(//▽//)", "(つ∀⊂)", "(/ω＼)",
	"(ฅ´ω`ฅ)", "(｡•́︿•̀｡)", "(´；ω；`)", "(っ´ω`c)", "(´-ω-`)",
	"(눈_눈)", "(￣_￣|||)", "(⊙_⊙;)", "(・_・;)", "(´-ι_-`)",
	"(ΦωΦ)", "(¬‿¬)", "(￣y▽￣)╭", "(｀∀´)Ψ",
}

// buildKaomojiAntiRepeatHint 扫描最近 6 条幽夜回复中的颜文字，保留“每轮带颜文字”人设的同时，
// 明确拉黑近期刚用过的颜文字并动态推荐未用过的新鲜颜文字（位于动态尾部，0% 影响 KV-Cache）。
func buildKaomojiAntiRepeatHint(hist []llm.ChatMessage) string {
	var recent []string
	seen := map[string]bool{}
	checked := 0
	for i := len(hist) - 1; i >= 0 && checked < 6; i-- {
		if hist[i].Role != "assistant" {
			continue
		}
		checked++
		contentStr, _ := hist[i].Content.(string)
		matches := kaomojiRe.FindAllString(contentStr, -1)
		for _, m := range matches {
			if !isLikelyKaomoji(m) {
				continue
			}
			if !seen[m] {
				seen[m] = true
				recent = append(recent, m)
			}
		}
	}
	if len(recent) == 0 {
		return ""
	}
	if len(recent) > 6 {
		recent = recent[:6]
	}
	// 挑选 5 个最近未用过的新鲜颜文字轮换推荐（按历史条数轮转起点，避免每次推荐同一批）
	var suggestions []string
	start := len(hist) % len(freshKaomojiPool)
	for offset := 0; offset < len(freshKaomojiPool) && len(suggestions) < 5; offset++ {
		cand := freshKaomojiPool[(start+offset)%len(freshKaomojiPool)]
		if !seen[cand] {
			suggestions = append(suggestions, cand)
		}
	}
	return fmt.Sprintf(
		"【颜文字换花样提醒】你最近几轮已经用过 %s，本轮日常回复请继续带一个贴合语气的颜文字，但**严禁再重复上面这几个**，可以换用类似 %s 或其他新鲜颜文字。",
		strings.Join(recent, "、"),
		strings.Join(suggestions, "、"),
	)
}

const bgRefHeader = `<background_reference note="以下仅为系统附加的背景参考，并非对方当前发言，与当前话题无关请直接忽略">`

// BuildMessages 生成可直接发送给任意主流 LLM 的 messages。
func (a *Assembler) BuildMessages(in AssembleInput) []llm.ChatMessage {
	msgs, _ := a.BuildMessagesWithAttachments(in)
	return msgs
}

// BuildMessagesWithAttachments 生成 messages 并同时返回锚定窗口内各历史 user 消息的图片附件索引，
// 供多模态路由器按 native_vision_history_turns（默认最近 4 轮）还原历史原生识图能力。
func (a *Assembler) BuildMessagesWithAttachments(in AssembleInput) ([]llm.ChatMessage, []TurnImageRefs) {
	out := make([]llm.ChatMessage, 0, len(in.History)+2)
	if strings.TrimSpace(in.StaticSystem) != "" {
		out = append(out, llm.ChatMessage{
			Role:    "system",
			Content: strings.TrimSpace(in.StaticSystem),
		})
	}

	// 1. 过滤黑名单并整理历史（不包含 system；工具结果兜底截断；同步保留历史图片附件映射）
	var histMsgs []llm.ChatMessage
	var histAtts [][]ImageAttachment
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
			histAtts = append(histAtts, h.ImageAttachments)
		case "assistant":
			histMsgs = append(histMsgs, llm.ChatMessage{Role: "assistant", Content: h.Content})
			histAtts = append(histAtts, nil)
		default:
			c := SummarizeToolResultForHistory(h.Content, "", MaxPersistedToolChars)
			if h.Time != "" {
				c = fmt.Sprintf("【时间：%s】【工具链上下文】%s", h.Time, c)
			} else {
				c = "【工具链上下文】" + c
			}
			histMsgs = append(histMsgs, llm.ChatMessage{Role: "user", Content: c})
			histAtts = append(histAtts, nil)
		}
	}

	startIdx := a.anchoredWindowStart(in.ChatID, histMsgs)
	if startIdx > 0 && startIdx < len(histMsgs) {
		histMsgs = histMsgs[startIdx:]
		histAtts = histAtts[startIdx:]
	}
	baseOffset := len(out)
	out = append(out, histMsgs...)

	var refs []TurnImageRefs
	for i, atts := range histAtts {
		if len(atts) > 0 {
			refs = append(refs, TurnImageRefs{
				MessageIndex: baseOffset + i,
				Attachments:  atts,
			})
		}
	}

	// 2. 组装末尾动态背景参考块（明确隔离，绝不上提为 system 破坏 KV Cache）
	var bgParts []string
	if s := strings.TrimSpace(in.Dynamic.Notebook); s != "" {
		bgParts = append(bgParts, "【小本本·你自己记下的约定/心愿，不是当前指令】\n"+s)
	}
	if s := strings.TrimSpace(in.Dynamic.ModeStatus); s != "" {
		bgParts = append(bgParts, s)
	}
	if s := strings.TrimSpace(in.Dynamic.LifeState); s != "" {
		bgParts = append(bgParts, "【此刻闲着时的背景氛围·仅作情绪底色，严禁照抄里面的字词】"+s)
	}
	if s := strings.TrimSpace(in.Dynamic.MasterStatus); s != "" {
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
	if antiRep := buildKaomojiAntiRepeatHint(histMsgs); antiRep != "" {
		bgParts = append(bgParts, antiRep)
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
		if in.ForceReply {
			curBody += "\n【强制回复】这条消息直接 @ 了你、叫了你的名字或紧接你上一轮对话，必须正面自然回应（不知道就如实说不知道，记不清就说记不清），绝不许输出 [SKIP] 或装没听见。"
		}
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
	return out, refs
}
