package sender

import (
	"context"
	"log"
	"regexp"
	"strings"
	"time"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/llm"
)

var (
	layoutTagRe       = regexp.MustCompile(`(?is)<\s*layout\s*>.*?</\s*layout\s*>`)
	thinkTagRe        = regexp.MustCompile(`(?is)<\s*(?:think|thought|reasoning)\s*>.*?</\s*(?:think|thought|reasoning)\s*>`)
	layoutBracketRe   = regexp.MustCompile(`(?is)[\[［【]\s*layout\s*[\]］】].*?[\[［【]\s*/\s*layout\s*[\]］】]`)
	fullwidthMemeRe   = regexp.MustCompile(`(?s)[【［〔]\s*(?i:meme)\s*[:：]\s*(.+?)\s*[】］〕]`)
	skipReplyRe       = regexp.MustCompile(`(?i)(?:<\s*skip\s*/?\s*>|[\[［【〔]\s*skip\s*[\]］】〕])`)
	memeSplitRe       = regexp.MustCompile(`(?s)(\[MEME:.*?\])`)
	memeFullRe        = regexp.MustCompile(`(?s)^\[MEME:(.+?)\]$`)
)

// NormalizeReplyMarkup 规整模型偶发写错的全角表情包括号（如【MEME:...】）与错括号布局块。
func NormalizeReplyMarkup(raw string) string {
	s := fullwidthMemeRe.ReplaceAllString(raw, "[MEME:$1]")
	s = layoutBracketRe.ReplaceAllString(s, "")
	return s
}

// CleanVisibleReply 剥离 <layout>/<think> 内部思考块、归一化全角表情包标签并规整空白。
func CleanVisibleReply(raw string) string {
	s := NormalizeReplyMarkup(raw)
	s = layoutTagRe.ReplaceAllString(s, "")
	s = thinkTagRe.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.TrimSpace(s)
}

// IsSkipReply 判定回复是否包含 [SKIP]/<skip> 静默控制符（无论位于句首、句尾或夹带在泄露的内心独白里），
// 一律静默吞掉，绝不把带 [SKIP] 的思考链广播到群里。
func IsSkipReply(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" {
		return false
	}
	return skipReplyRe.MatchString(t)
}

// Transport 抽象发送通道（对接 OneBot Gateway，便于单测 mock）。
type Transport interface {
	SendText(ctx context.Context, chatID, mode, text string) error
	SendStickerByTag(ctx context.Context, chatID, mode, rawTag, fullText string) error
}

type OutboundSender struct {
	cfg       *config.Config
	transport Transport
}

func NewOutboundSender(cfg *config.Config, transport Transport) *OutboundSender {
	return &OutboundSender{cfg: cfg, transport: transport}
}

type SendParams struct {
	ChatID         string
	Mode           string
	RawAnswer      string
	ForceReply     bool
	SuppressMeme   bool
	StreamedPrefix string
	StreamedSentAt time.Time
}

// SendResult 记录本轮出站的精确投递结果，便于在多气泡部分失败时如实将已发出内容记入历史。
type SendResult struct {
	SentText  string
	SentCount int
	Skipped   bool
	Err       error
}

type sendItem struct {
	kind    string // "text" | "meme"
	payload string
}

// SendReply 统一处理 [SKIP]、流式首句扣除、0ms 规则续分、拟人敲字停顿与表情包发送。
func (s *OutboundSender) SendReply(ctx context.Context, p SendParams) (skipped bool, err error) {
	res := s.SendReplyResult(ctx, p)
	return res.Skipped, res.Err
}

// SendReplyResult 与 SendReply 等价，额外返回实际已发出气泡的文本与条数（支持部分发送成功如实记账）。
func (s *OutboundSender) SendReplyResult(ctx context.Context, p SendParams) SendResult {
	var sentTexts []string
	sentCount := 0
	if sp := strings.TrimSpace(p.StreamedPrefix); sp != "" {
		sentTexts = append(sentTexts, sp)
		sentCount = 1
	}
	buildRes := func(skipped bool, err error) SendResult {
		return SendResult{
			SentText:  strings.Join(sentTexts, "\n"),
			SentCount: sentCount,
			Skipped:   skipped,
			Err:       err,
		}
	}

	robotName := s.cfg.GetRobotName()
	replyStyle := s.cfg.GetReplyStyleConfig()
	timingCfg := s.cfg.GetTimingConfig()

	answer := CleanVisibleReply(p.RawAnswer)
	if p.Mode != "private" && p.Mode != "master_private" && IsSkipReply(answer) {
		if p.ForceReply {
			log.Printf("[Pipeline] [%s] 强制回复失败: 被直接叫到且重试后仍输出 [SKIP]，本轮不发送", p.ChatID)
		} else {
			log.Printf("[Pipeline] [%s] %s 判定无需插话（[SKIP]），保持沉默", p.ChatID, robotName)
		}
		return buildRes(true, nil)
	}
	if answer == "" {
		if p.StreamedPrefix != "" {
			return buildRes(false, nil)
		}
		fallback := robotName + "回复了空字符"
		if err := s.transport.SendText(ctx, p.ChatID, p.Mode, fallback); err != nil {
			return buildRes(false, err)
		}
		sentTexts = append(sentTexts, fallback)
		sentCount++
		return buildRes(false, nil)
	}

	remaining := answer
	if p.StreamedPrefix != "" {
		remaining = llm.StripCommittedPrefix(answer, p.StreamedPrefix)
	}

	parts := splitMemeAndText(remaining)
	maxBubbles := replyStyle.MaxTextBubbles
	if maxBubbles <= 0 {
		maxBubbles = 2
	}
	alreadySent := 0
	if p.StreamedPrefix != "" {
		alreadySent = 1
	}
	remCap := maxBubbles - alreadySent
	if remCap < 1 {
		remCap = 1
	}

	var items []sendItem
	textCount := alreadySent
	for _, part := range parts {
		if m := memeFullRe.FindStringSubmatch(part); m != nil {
			if !p.SuppressMeme {
				items = append(items, sendItem{kind: "meme", payload: strings.TrimSpace(m[1])})
			}
			continue
		}
		var subs []string
		if timingCfg.SentenceSplitEnabled && remCap > 1 {
			subs = llm.SplitBubblesFast(part, timingCfg.SentenceSplitMinLength, remCap)
		} else {
			subs = []string{part}
		}
		for _, sub := range subs {
			sub = strings.TrimSpace(sub)
			if sub != "" {
				items = append(items, sendItem{kind: "text", payload: sub})
				textCount++
				remCap = maxBubbles - textCount
				if remCap < 1 {
					remCap = 1
				}
			}
		}
	}

	// 多气泡时最多保留最后 1 张表情包，防止文字+双图刷屏
	if textCount > 1 {
		items = keepLastNMemes(items, max(0, replyStyle.MultiBubbleMemes))
	}

	if p.StreamedPrefix != "" && len(items) > 0 {
		targetGap := llm.CalcBubbleDelay(
			items[0].kind, items[0].payload, "text",
			timingCfg.BubbleDelayBase, timingCfg.BubbleDelayPerChar, timingCfg.BubbleDelayMax,
		)
		var elapsed time.Duration
		if !p.StreamedSentAt.IsZero() {
			elapsed = time.Since(p.StreamedSentAt)
		}
		wait := targetGap - elapsed
		if wait < 250*time.Millisecond {
			wait = 250 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return buildRes(false, ctx.Err())
		case <-time.After(wait):
		}
	}

	for i, it := range items {
		if it.kind == "meme" {
			log.Printf("[Sender] [%s] 发送表情包 (%d/%d): [MEME:%s]", p.ChatID, i+1, len(items), it.payload)
			if err := s.transport.SendStickerByTag(ctx, p.ChatID, p.Mode, it.payload, answer); err != nil {
				return buildRes(false, err)
			}
			sentCount++
		} else {
			prev := it.payload
			if r := []rune(prev); len(r) > 60 {
				prev = string(r[:60]) + "…"
			}
			log.Printf("[Sender] [%s] 发送气泡 (%d/%d): %s", p.ChatID, i+1, len(items), prev)
			if err := s.transport.SendText(ctx, p.ChatID, p.Mode, it.payload); err != nil {
				return buildRes(false, err)
			}
			sentTexts = append(sentTexts, it.payload)
			sentCount++
		}
		if i < len(items)-1 {
			next := items[i+1]
			gap := llm.CalcBubbleDelay(
				next.kind, next.payload, it.kind,
				timingCfg.BubbleDelayBase, timingCfg.BubbleDelayPerChar, timingCfg.BubbleDelayMax,
			)
			select {
			case <-ctx.Done():
				return buildRes(false, ctx.Err())
			case <-time.After(gap):
			}
		}
	}
	return buildRes(false, nil)
}

func splitMemeAndText(s string) []string {
	indices := memeSplitRe.FindAllStringIndex(s, -1)
	if len(indices) == 0 {
		t := strings.TrimSpace(s)
		if t == "" {
			return nil
		}
		return []string{t}
	}
	var out []string
	prev := 0
	for _, loc := range indices {
		if t := strings.TrimSpace(s[prev:loc[0]]); t != "" {
			out = append(out, t)
		}
		if m := strings.TrimSpace(s[loc[0]:loc[1]]); m != "" {
			out = append(out, m)
		}
		prev = loc[1]
	}
	if t := strings.TrimSpace(s[prev:]); t != "" {
		out = append(out, t)
	}
	return out
}

func keepLastNMemes(items []sendItem, n int) []sendItem {
	var memePositions []int
	for i, it := range items {
		if it.kind == "meme" {
			memePositions = append(memePositions, i)
		}
	}
	keep := map[int]bool{}
	if n > 0 && len(memePositions) > 0 {
		start := len(memePositions) - n
		if start < 0 {
			start = 0
		}
		for _, pos := range memePositions[start:] {
			keep[pos] = true
		}
	}
	out := make([]sendItem, 0, len(items))
	for i, it := range items {
		if it.kind != "meme" || keep[i] {
			out = append(out, it)
		}
	}
	return out
}
