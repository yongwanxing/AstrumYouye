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
	unsafeCharsRe        = regexp.MustCompile(`[\[\]<>` + "`" + `#|]|\*\*`)
	listStartRe          = regexp.MustCompile(`^\s*(?:[-•·>]|\d+[.、)）])`)
	listLineRe           = regexp.MustCompile(`(?m)^\s*(?:[-*+]|\d+[.)、])\s+`)
	kaomojiBracketRe     = regexp.MustCompile(`[\(（][^\n\)）]{1,28}[\)）]`)
	kaomojiSleepTightRe  = regexp.MustCompile(`^[zZ]+`)
	kaomojiSleepSpacedRe = regexp.MustCompile(`^(?:[ \t]*[.。·…]+[ \t]*[zZ]+|[ \t]+[zZ]{2,})(?:[ \t]*[.。·…]*[ \t]*[zZ]+)*`)
	kaomojiMultiTailRe   = regexp.MustCompile(`^(?:[ \t]*(?:︵[ \t]*┻━┻|彡[ \t]*┻━┻|┻━┻|━☆[ﾟ.*･｡]*|つ━☆[ﾟ.*･｡]*|╭☞))`)
	streamingMarkupRe    = regexp.MustCompile(`(?is)(?:[\[［【〔]\s*(?:meme\s*[:：]|skip\b)[^\]］】〕]*[\]］】〕]?|<\s*layout\b[^>]*>.*?(?:</\s*layout\s*>|$))`)
)

const (
	kaomojiMarkerRunes = "ω▽△▲▼∀дДзεΦΘΩ눈ㅂᴗ益皿囧╥╬╯╭╮┘└┌┐✧✦♡♥☆★♪♫✿❀❁◍◡‿︿﹀⌒◇□○●◎°ﾟº⁄⊙Ｔ３¬¯￣´｀ˊˋ•·･・｡；′˘³ฅ٩۶⊂⊃≧≦＞＜＾っつづﾉノゞゝヾヽ〃งو"
	kaomojiTailRunes   = "ゞゝヾヽノﾉブوงΨ╭╮╯┘└┌┐っつづσ۶✧✦♡♥☆★♪♫~～〜*/\\／＼°ﾞﾟφΦ彡━─═╬💢💧✨⭐🌟🎵🎶💕💗💓💖🔥💤☞☜;；"
	kaomojiQuoteRunes  = `"'”’〃`
	kaomojiLeftRunes   = "ヾヽﾉノ╰╭٩ฅづつε=σΨ✧✦♡☆♪*/\\／＼~～><(（"
)

func isASCIIAlnum(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

// isKaomojiBody 判断括号内部文本是否为颜文字，避免误伤中文括注（如（无类型））、
// 英文/代码括注（如 (double)、(Vol.F)、(*p)）与数学表达式（如 (1+x)）。
func isKaomojiBody(inner string) bool {
	if inner == "" {
		return false
	}
	hasMarker := false
	alnumRun := 0
	maxAlnumRun := 0
	hasDigit := false
	hasASCIISymbolFace := false
	allASCII := true

	for _, r := range inner {
		if r > 127 {
			allASCII = false
		}
		if unicode.Is(unicode.Han, r) && r != '囧' && r != '益' {
			return false
		}
		if isASCIIAlnum(r) {
			alnumRun++
			if alnumRun > maxAlnumRun {
				maxAlnumRun = alnumRun
			}
			if r >= '0' && r <= '9' {
				hasDigit = true
			}
		} else {
			alnumRun = 0
		}
		if strings.ContainsRune(kaomojiMarkerRunes, r) ||
			unicode.Is(unicode.Hiragana, r) ||
			unicode.Is(unicode.Katakana, r) ||
			unicode.Is(unicode.Hangul, r) ||
			unicode.Is(unicode.Greek, r) ||
			unicode.Is(unicode.Cyrillic, r) {
			hasMarker = true
		}
		if strings.ContainsRune("_^><\\", r) {
			hasASCIISymbolFace = true
		}
	}
	// 排除含连续 >=3 位英文/数字单词的正常括号（如 (double)、(Vol.F)、(100)）
	if maxAlnumRun >= 3 {
		return false
	}
	if hasMarker {
		return true
	}
	if allASCII && hasASCIISymbolFace {
		// 排除带运算符+数字且无颜文字眼口结构的数学式（允许 ^_^ / T_T / >_< / -_- / O_O）
		if hasDigit && !strings.ContainsAny(inner, "_^") {
			return false
		}
		return true
	}
	return false
}

// findFirstKaomoji 查找文本中第一个完整颜文字（含右括号后的完整尾巴），返回 [start, end) 字节区间。
func findFirstKaomoji(text string) (int, int, bool) {
	offset := 0
	for offset < len(text) {
		loc := kaomojiBracketRe.FindStringIndex(text[offset:])
		if loc == nil {
			return 0, 0, false
		}
		s := offset + loc[0]
		e := offset + loc[1]
		openRune := []rune(text[s:])[0]
		openLen := len(string(openRune))
		// 剥离最外层左右括号
		tailRunes := []rune(text[:e])
		closeLen := len(string(tailRunes[len(tailRunes)-1]))
		inner := text[s+openLen : e-closeLen]
		if isKaomojiBody(inner) {
			end := consumeKaomojiTail(text, e)
			return s, end, true
		}
		offset = s + openLen
	}
	return 0, 0, false
}

// matchKaomojiAtStart 检查 text 开头是否为完整颜文字（允许常见左侧手势前缀如 ヾ/ヽ/╰/ฅ/ε=/o），
// 若颜文字左括号已出现但尚未闭合，返回 pending=true 以便流式等待拼完整。
func matchKaomojiAtStart(text string) (end int, matched bool, pending bool) {
	runes := []rune(text)
	if len(runes) == 0 {
		return 0, false, false
	}
	// 扫描最多 5 个字符的左侧手势前缀找到首个左括号
	openIdx := -1
	bytePos := 0
	openByte := -1
	for i := 0; i < len(runes) && i <= 5; i++ {
		r := runes[i]
		if r == '(' || r == '（' {
			openIdx = i
			openByte = bytePos
			break
		}
		if strings.ContainsRune(kaomojiLeftRunes, r) {
			bytePos += len(string(r))
			continue
		}
		// 允许极短单字母手势前缀（如 o(╥﹏╥)o / d(￣▽￣)b / m(_ _)m），前提是下一字符紧跟 ( / （ / =
		if i == 0 && strings.ContainsRune("obdmpqOBDMPQ", r) && len(runes) > 1 && (runes[1] == '(' || runes[1] == '（' || runes[1] == '=') {
			bytePos += len(string(r))
			continue
		}
		break
	}
	if openIdx < 0 {
		return 0, false, false
	}
	// 尝试匹配从 openByte 开始的闭合括号
	if loc := kaomojiBracketRe.FindStringIndex(text[openByte:]); loc != nil && loc[0] == 0 {
		e := openByte + loc[1]
		openLen := len(string(runes[openIdx]))
		tailRunes := []rune(text[:e])
		closeLen := len(string(tailRunes[len(tailRunes)-1]))
		inner := text[openByte+openLen : e-closeLen]
		if isKaomojiBody(inner) {
			return consumeKaomojiTail(text, e), true, false
		}
		return 0, false, false
	}
	// 左括号未闭合：剥离后续系统标签后若较短且不含汉字，认为颜文字仍在流式吐字中
	vis, _ := stripStreamingMarkup(text[openByte:])
	visRunes := []rune(strings.TrimSpace(vis))
	if len(visRunes) > 0 && len(visRunes) < 24 {
		hasHan := false
		for _, r := range visRunes {
			if unicode.Is(unicode.Han, r) && r != '囧' && r != '益' {
				hasHan = true
				break
			}
		}
		if !hasHan {
			return 0, false, true
		}
	}
	return 0, false, false
}

// consumeKaomojiTail 吸收紧贴颜文字右括号后的完整手势/汗滴/打盹/掀桌/单字母装饰
// （如 (￣▽￣)"、(。-ω-)zzz、(￣o￣) . z Z、(￣▽￣)／、(￣３￣)a、(╯°□°）╯︵ ┻━┻、(￣▽￣)ゞ、ヾ(≧▽≦*)o），
// 防止分气泡把颜文字从中间劈成两半；绝不误吞后面的正常中文或英文单词。
func consumeKaomojiTail(text string, end int) int {
	for end < len(text) {
		rest := text[end:]
		// 1. 多字符抛物/掀桌/魔法棒手势（允许前导空格，如 (╯°□°）╯︵ ┻━┻）
		if loc := kaomojiMultiTailRe.FindStringIndex(rest); loc != nil && loc[0] == 0 {
			end += loc[1]
			continue
		}
		// 2. 打瞌睡尾巴：紧贴 zzz/zZ 或带点号/空格的 . z Z / zzz（后不接其他 ASCII 字母/数字）
		if loc := kaomojiSleepTightRe.FindStringIndex(rest); loc != nil && loc[0] == 0 {
			nextPos := end + loc[1]
			if nextPos >= len(text) || !isASCIIAlnum([]rune(text[nextPos:])[0]) {
				end = nextPos
				continue
			}
		}
		if loc := kaomojiSleepSpacedRe.FindStringIndex(rest); loc != nil && loc[0] == 0 {
			nextPos := end + loc[1]
			if nextPos >= len(text) || !isASCIIAlnum([]rune(text[nextPos:])[0]) {
				end = nextPos
				continue
			}
		}

		r := []rune(rest)[0]
		sz := len(string(r))
		// 3. 多余闭合右括号（如 ε=(´ο｀*)))）及常见符号/假名手势尾巴
		if r == ')' || r == '）' || strings.ContainsRune(kaomojiTailRunes, r) || strings.ContainsRune(kaomojiQuoteRunes, r) {
			end += sz
			continue
		}
		// 4. 紧贴单字母手势（如 (￣３￣)a / (￣▽￣)b / (￣▽￣)d / ヾ(≧▽≦*)o / (´･ω･`)y）：
		// 仅当下一个字符不是 ASCII 字母/数字时吸收，避免误吞后续英文单词
		if strings.ContainsRune("abdmopqvxyzBD", r) {
			nextPos := end + sz
			if nextPos >= len(text) || !isASCIIAlnum([]rune(text[nextPos:])[0]) {
				end = nextPos
				continue
			}
		}
		break
	}
	return end
}

// stripStreamingMarkup 从流式尾段中剥离 [MEME:...] / 【MEME:...】 / [SKIP] / <layout> 等系统控制标签，
// 防止标签内的文字被误算成“后续正文”，从而把句末残余颜文字尾巴单独切成第二条气泡。
// confirmedMarkup 表示已明确见到控制标签起点（如 [MEME / [SKIP / <layout）；
// partialMarkup 表示末尾可能正处于未吐完的控制标签起始符（如刚吐出 "[" 或 "<"）。
func stripStreamingMarkup(tail string) (visible string, confirmedMarkup bool) {
	cleaned := tail
	if loc := streamingMarkupRe.FindStringIndex(cleaned); loc != nil {
		confirmedMarkup = true
		cleaned = streamingMarkupRe.ReplaceAllString(cleaned, " ")
	}
	// 检查末尾是否停在尚未闭合的控制标签前缀上（流式逐字输出场景）
	trimmed := strings.TrimRight(cleaned, " \t\r\n")
	for _, openCh := range []string{"[", "【", "［", "〔", "<"} {
		idx := strings.LastIndex(trimmed, openCh)
		if idx < 0 {
			continue
		}
		frag := trimmed[idx:]
		// 如果已经闭合则不视为末尾半截标签
		if strings.ContainsAny(frag, "]】］〕>") {
			continue
		}
		upper := strings.ToUpper(strings.TrimSpace(frag[len(openCh):]))
		if openCh == "<" {
			if upper == "" || strings.HasPrefix("LAYOUT", upper) || strings.HasPrefix("SKIP", upper) {
				cleaned = trimmed[:idx]
				if len(upper) >= 2 {
					confirmedMarkup = true
				}
				break
			}
		} else {
			if upper == "" || strings.HasPrefix("MEME:", upper) || strings.HasPrefix("SKIP", upper) {
				cleaned = trimmed[:idx]
				if len(upper) >= 2 {
					confirmedMarkup = true
				}
				break
			}
		}
	}
	return strings.TrimSpace(cleaned), confirmedMarkup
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

	// 1. 优先识别完整颜文字收尾（含双层/多字符手势、汗滴引号、打盹 zzz/. z Z、掀桌等完整尾巴）
	if _, end, ok := findFirstKaomoji(text); ok {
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

	// 2. 句末标点（绝不在未闭合括号/颜文字内部切分，如 (。-ω-)zzz / (￣~￣)）
	runes := []rune(text)
	byteOffsets := make([]int, len(runes)+1)
	pos := 0
	for i, r := range runes {
		byteOffsets[i] = pos
		pos += len(string(r))
	}
	byteOffsets[len(runes)] = pos

	parenDepth := 0
	for i, r := range runes {
		if r == '(' || r == '（' {
			parenDepth++
			continue
		}
		if r == ')' || r == '）' {
			if parenDepth > 0 {
				parenDepth--
			}
			continue
		}
		if parenDepth > 0 || !isSentenceEnd(r) {
			continue
		}
		endIdx := i + 1
		for endIdx < len(runes) && (isSentenceEnd(runes[endIdx]) || isCloser(runes[endIdx])) {
			endIdx++
		}
		// 避免把引号内感叹/问句后紧跟「的/地/得」的定语劈断（如：发“赶紧整活！”的样子）
		if endIdx > i+1 && strings.ContainsRune(`”’」』"`, runes[endIdx-1]) && endIdx < len(runes) && strings.ContainsRune("的地得", runes[endIdx]) {
			continue
		}
		endByte := byteOffsets[endIdx]
		restRaw := text[endByte:]
		trimmedLeft := strings.TrimLeftFunc(restRaw, unicode.IsSpace)
		leadingSpaces := len(restRaw) - len(trimmedLeft)
		if kEnd, matched, pending := matchKaomojiAtStart(trimmedLeft); matched {
			endByte = endByte + leadingSpaces + kEnd
		} else if pending {
			// 句末标点后紧跟的颜文字还在流式吐字中，等拼完整再决定
			return -1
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

	rawTail := strings.TrimSpace(cur[end:])
	if strings.HasPrefix(rawTail, "[") || strings.HasPrefix(rawTail, "【") || strings.HasPrefix(rawTail, "［") || strings.HasPrefix(rawTail, "〔") {
		s.blocked = true
		s.mu.Unlock()
		return
	}
	visibleTail, confirmedMarkup := stripStreamingMarkup(rawTail)
	if confirmedMarkup && (len([]rune(visibleTail)) < s.minTailChars || countWordChars(visibleTail) < 3) {
		// 已经吐到 [MEME:...]/<layout> 等结束标签，标签前没有完整第二句正文，
		// 绝不把句末颜文字尾巴或残片单独劈成第二条气泡，立刻退避等整条发出。
		s.blocked = true
		s.mu.Unlock()
		return
	}
	if len([]rune(visibleTail)) < s.minTailChars || countWordChars(visibleTail) < 3 {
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
