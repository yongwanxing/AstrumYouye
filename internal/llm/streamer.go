package llm

import (
	"context"
	"math"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	MinSentenceWords = 6
	MinTailChars     = 5
)

var (
	// 允许颜文字里的单个 *（如 (*/ω\*)），拦截双星号 Markdown 加粗、方括号、XML 尖括号、代码块与标题
	unsafeCharsRe = regexp.MustCompile(`[\[\]<>` + "`" + `#|]|\*\*`)
	listStartRe   = regexp.MustCompile(`^\s*(?:[-•·>]|\d+[.、)）])`)
	listLineRe    = regexp.MustCompile(`(?m)^\s*(?:[-*+]|\d+[.)、])\s+`)
	kaomojiRe     = regexp.MustCompile(`[\(（][^\n\)）]{1,24}[ω▽･皿•¬¯Дз°∀￣ˊˋ╥╬╯っ✧♡〃ง´｀｡︿‿º⁄⊙Ｔ][^\n\)）]{0,24}[\)）][ゞゝヾヽノﾉブوงΨ╭╮╯┘っつづσ۶✧✦♡♥☆★♪♫~～〜*/\\°]*`)
)

// consumeKaomojiTail 吸收紧贴颜文字右括号后的常见手势/单字母装饰（如 (￣▽￣)ゞ、(￣▽￣)ノ、(￣▽￣)b、ヾ(≧▽≦*)o），
// 防止分气泡把颜文字从中间劈成两半；不会误吞后面的正常英文单词。
func consumeKaomojiTail(text string, end int) int {
	for end < len(text) {
		r := []rune(text[end:])[0]
		sz := len(string(r))
		if strings.ContainsRune("ゞゝヾヽノﾉブوงΨ╭╮╯┘っつづσ۶✧✦♡♥☆★♪♫~～〜*/\\°", r) {
			end += sz
			continue
		}
		// 单字母手势（如 (￣▽￣)b / (≧▽≦*)o）：仅当下一个字符不是英文字母/数字时吸收
		if strings.ContainsRune("bdovBD", r) {
			nextPos := end + sz
			if nextPos >= len(text) {
				end = nextPos
				continue
			}
			nr := []rune(text[nextPos:])[0]
			if !((nr >= 'a' && nr <= 'z') || (nr >= 'A' && nr <= 'Z') || (nr >= '0' && nr <= '9')) {
				end = nextPos
				continue
			}
		}
		break
	}
	return end
}

// 句末标点：明确不包含省略号 `…`，避免把「真是的……那你倒是说呀」这种连贯傲娇语气劈成两半。
func isSentenceEnd(r rune) bool {
	return strings.ContainsRune("。！？!?～~\n", r)
}

func isCloser(r rune) bool {
	return strings.ContainsRune("」』”’\"')）】", r)
}

func countWordChars(s string) int {
	n := 0
	for _, r := range s {
		if unicode.Is(unicode.Han, r) || unicode.IsLetter(r) || unicode.IsDigit(r) {
			n++
		}
	}
	return n
}

func isPlainSentence(s string) bool {
	return !unsafeCharsRe.MatchString(s) && !listStartRe.MatchString(s)
}

func stripTrailingComma(s string) string {
	trimmed := strings.TrimRight(s, "，, \t\r\n")
	if strings.TrimSpace(trimmed) != "" && len(trimmed) < len(s) && strings.ContainsAny(s[len(trimmed):], "，,") {
		return trimmed
	}
	return s
}

// FirstSentenceEnd 返回适合作为第一条气泡发出的结束字节索引；未就绪返回 -1。
func FirstSentenceEnd(text string) int {
	if len([]rune(text)) < MinSentenceWords {
		return -1
	}

	// 1. 优先识别完整颜文字收尾（包含右括号后的 ゞ/ノ/ﾉ/و/Ψ/╭/b/o 等完整手势尾巴）
	if loc := kaomojiRe.FindStringIndex(text); loc != nil {
		end := consumeKaomojiTail(text, loc[1])
		if countWordChars(text[:end]) >= MinSentenceWords {
			for end < len(text) {
				r := []rune(text[end:])[0]
				if strings.ContainsRune("，,。！？!?~～", r) {
					end += len(string(r))
				} else {
					break
				}
			}
			return end
		}
	}

	// 2. 句末标点
	runes := []rune(text)
	byteOffsets := make([]int, len(runes)+1)
	pos := 0
	for i, r := range runes {
		byteOffsets[i] = pos
		pos += len(string(r))
	}
	byteOffsets[len(runes)] = pos

	for i, r := range runes {
		if !isSentenceEnd(r) {
			continue
		}
		endIdx := i + 1
		for endIdx < len(runes) && (isSentenceEnd(runes[endIdx]) || isCloser(runes[endIdx])) {
			endIdx++
		}
		endByte := byteOffsets[endIdx]
		rest := strings.TrimLeftFunc(text[endByte:], unicode.IsSpace)
		if strings.HasPrefix(rest, "(") || strings.HasPrefix(rest, "（") {
			if loc := kaomojiRe.FindStringIndex(rest); loc != nil && loc[0] == 0 {
				found := strings.Index(text[endByte:], rest[:loc[1]])
				if found >= 0 {
					endByte = consumeKaomojiTail(text, endByte+found+loc[1])
				}
			} else if len([]rune(rest)) < 16 {
				// 颜文字可能还在流式吐字中，等拼完整
				return -1
			}
		}
		if countWordChars(text[:endByte]) >= MinSentenceWords {
			return endByte
		}
	}
	return -1
}

// FirstSentenceStreamer 挂载在 SSE 流式回调上，第一句就绪且确认还有后续正文时立即异步先发。
type FirstSentenceStreamer struct {
	sendFn       func(context.Context, string) error
	minTailChars int

	mu           sync.Mutex
	buf          strings.Builder
	blocked      bool
	committed    string
	sentSentence string
	sentAt       time.Time
	sendErr      error
	wg           sync.WaitGroup
}

func NewFirstSentenceStreamer(sendFn func(context.Context, string) error) *FirstSentenceStreamer {
	return &FirstSentenceStreamer{
		sendFn:       sendFn,
		minTailChars: MinTailChars,
	}
}

func (s *FirstSentenceStreamer) HasCommitted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.committed != ""
}

func (s *FirstSentenceStreamer) Committed() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.committed
}

func (s *FirstSentenceStreamer) SentSentence() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sentSentence
}

func (s *FirstSentenceStreamer) SentAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sentAt
}

func (s *FirstSentenceStreamer) SendErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sendErr
}

func (s *FirstSentenceStreamer) Block() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.blocked = true
}

func (s *FirstSentenceStreamer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.committed == "" {
		s.buf.Reset()
		s.blocked = false
	}
}

// HardReset 在工具调用轮次结束（阶段性台词已发完/落盘）后彻底复位流式状态，
// 让下一轮工具结果收口重新拥有干净的首句流式窗口，绝不误扣后续气泡额度。
func (s *FirstSentenceStreamer) HardReset() {
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Reset()
	s.blocked = false
	s.committed = ""
	s.sentSentence = ""
	s.sentAt = time.Time{}
	s.sendErr = nil
}

func (s *FirstSentenceStreamer) OnDelta(ctx context.Context, delta string) {
	if delta == "" {
		return
	}
	s.mu.Lock()
	if s.committed != "" || s.blocked {
		s.mu.Unlock()
		return
	}
	s.buf.WriteString(delta)
	cur := s.buf.String()

	end := FirstSentenceEnd(cur)
	head := cur
	if end >= 0 {
		head = cur[:end]
	}
	if !isPlainSentence(head) {
		s.blocked = true
		s.mu.Unlock()
		return
	}
	if end < 0 {
		s.mu.Unlock()
		return
	}

	tail := strings.TrimSpace(cur[end:])
	if strings.HasPrefix(tail, "[") {
		s.blocked = true
		s.mu.Unlock()
		return
	}
	if len([]rune(tail)) < s.minTailChars || countWordChars(tail) < 3 {
		s.mu.Unlock()
		return
	}

	sentence := stripTrailingComma(strings.TrimSpace(cur[:end]))
	if sentence == "" {
		s.mu.Unlock()
		return
	}
	s.committed = cur[:end]
	s.sentSentence = sentence
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		err := s.sendFn(ctx, sentence)
		s.mu.Lock()
		if err != nil {
			s.sendErr = err
		} else {
			s.sentAt = time.Now()
		}
		s.mu.Unlock()
	}()
}

func (s *FirstSentenceStreamer) Settle() {
	s.wg.Wait()
}

// StripCommittedPrefix 从完整可见回复中精确扣除流式阶段已发出的首句前缀。
func StripCommittedPrefix(answer, committed string) string {
	if committed == "" {
		return answer
	}
	rawAns := strings.TrimLeftFunc(answer, unicode.IsSpace)
	rawPre := strings.TrimSpace(committed)
	if rawPre == "" {
		return answer
	}
	if strings.HasPrefix(rawAns, rawPre) {
		return strings.TrimLeft(rawAns[len(rawPre):], " \t\r\n，,")
	}
	cleanPre := stripTrailingComma(rawPre)
	if cleanPre != "" && strings.HasPrefix(rawAns, cleanPre) {
		return strings.TrimLeft(rawAns[len(cleanPre):], " \t\r\n，,")
	}
	return answer
}

// SplitBubblesFast 0ms 纯规则自然分气泡（最多 maxBubbles 条，跳过代码块、清单与短句）。
func SplitBubblesFast(text string, minLength, maxBubbles int) []string {
	s := strings.TrimSpace(text)
	if s == "" || maxBubbles <= 1 || len([]rune(s)) < minLength {
		if s == "" {
			return nil
		}
		return []string{s}
	}
	if strings.Contains(s, "```") || listLineRe.MatchString(s) {
		return []string{s}
	}
	end := FirstSentenceEnd(s)
	if end < 0 {
		return []string{s}
	}
	head := stripTrailingComma(strings.TrimSpace(s[:end]))
	tail := strings.TrimSpace(strings.TrimLeft(s[end:], "，, \t\r\n"))
	if countWordChars(head) < MinSentenceWords || countWordChars(tail) < MinSentenceWords {
		return []string{s}
	}
	return []string{head, tail}
}

// CalcBubbleDelay 按下一段类型与字数计算拟人停顿时长。
func CalcBubbleDelay(nextKind, nextPayload, prevKind string, baseSec, perCharSec, maxSec float64) time.Duration {
	if baseSec <= 0 {
		baseSec = 1.0
	}
	if maxSec < baseSec {
		maxSec = 2.8
	}
	if nextKind == "meme" {
		return time.Duration(math.Min(1.0, baseSec) * float64(time.Second))
	}
	n := len([]rune(strings.TrimSpace(nextPayload)))
	sec := baseSec + float64(n)*perCharSec
	if prevKind == "meme" {
		sec = math.Max(sec, baseSec)
	}
	if sec > maxSec {
		sec = maxSec
	}
	return time.Duration(sec * float64(time.Second))
}
