package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math/rand"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	watchMinTimeout = 35 * time.Second
	watchDefault    = 60 * time.Second
	watchMaxFollows = 2
	watchThreshold  = 0.55
)

var (
	watchMemeRe    = regexp.MustCompile(`\[MEME:[^\]]*\]`)
	watchTriggers  = []string{"吗", "好不好", "对不对", "是不是", "行不行", "在吗", "有人", "理我", "回我", "回答我", "要不要", "你猜"}
)

type watchEntry struct {
	timer     *time.Timer
	followups int
}

// ReplyWatch 1:1 复刻 core/reply_watch.py：
// 幽夜问完话在等回应时静默订阅；真人发言即取消；超时没人回轻轻追问一次（最多 2 次）。
type ReplyWatch struct {
	mu          sync.Mutex
	watches     map[string]*watchEntry
	lastHumanAt map[string]time.Time
	intervals   map[string][]float64
}

func NewReplyWatch() *ReplyWatch {
	return &ReplyWatch{
		watches:     map[string]*watchEntry{},
		lastHumanAt: map[string]time.Time{},
		intervals:   map[string][]float64{},
	}
}

// OnHumanMessage 真人发消息到达：记录消息间隔并立刻取消当前等待订阅。
func (w *ReplyWatch) OnHumanMessage(chatID string) {
	now := time.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	if prev, ok := w.lastHumanAt[chatID]; ok {
		gap := now.Sub(prev).Seconds()
		if gap >= 2 && gap <= 600 {
			arr := append(w.intervals[chatID], gap)
			if len(arr) > 8 {
				arr = arr[len(arr)-8:]
			}
			w.intervals[chatID] = arr
		}
	}
	w.lastHumanAt[chatID] = now
	if ent, ok := w.watches[chatID]; ok {
		if ent.timer != nil {
			ent.timer.Stop()
		}
		delete(w.watches, chatID)
		log.Printf("[ReplyWatch] [%s] 真人已回应，订阅取消", chatID)
	}
}

// ExpectationScore 计算幽夜这条回复“像在等回答的程度”。
func ExpectationScore(text string, energyRatio, bioRatio, activityRatio float64) float64 {
	clean := strings.TrimSpace(watchMemeRe.ReplaceAllString(text, ""))
	if clean == "" {
		return 0
	}
	var score float64
	if strings.HasSuffix(clean, "？") || strings.HasSuffix(clean, "?") || strings.ContainsAny(clean, "?？") {
		score += 0.40
	}
	for _, kw := range watchTriggers {
		if strings.Contains(clean, kw) {
			score += 0.15
			break
		}
	}
	score += energyRatio * 0.05
	score += bioRatio * 0.15
	score += activityRatio * 0.15
	return score
}

func (w *ReplyWatch) calcWaitLocked(chatID string) time.Duration {
	arr := w.intervals[chatID]
	if len(arr) < 2 {
		return watchDefault
	}
	var sum float64
	for _, v := range arr {
		sum += v
	}
	sec := sum/float64(len(arr)) + 20.0
	d := time.Duration(sec * float64(time.Second))
	if d < watchMinTimeout {
		return watchMinTimeout
	}
	if d > 180*time.Second {
		return 180 * time.Second
	}
	return d
}

// MaybeSubscribe 回复发出后自动评估是否登记期待回音订阅。
func (w *ReplyWatch) MaybeSubscribe(
	ctx context.Context,
	chatID, mode, replyText string,
	energyRatio, bioRatio, activityRatio float64,
	onTimeout func(chatID, mode string, followup int),
) bool {
	if onTimeout == nil {
		return false
	}
	base := ExpectationScore(replyText, energyRatio, bioRatio, activityRatio)
	jitter := (rand.Float64()*2 - 1) * 0.10
	if base+jitter < watchThreshold {
		return false
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	prevFollows := 0
	if old, ok := w.watches[chatID]; ok {
		if old.timer != nil {
			old.timer.Stop()
		}
		prevFollows = old.followups
	}
	if prevFollows >= watchMaxFollows {
		return false
	}
	wait := w.calcWaitLocked(chatID)
	ent := &watchEntry{followups: prevFollows}
	ent.timer = time.AfterFunc(wait, func() {
		if ctx.Err() != nil {
			return
		}
		w.mu.Lock()
		cur, ok := w.watches[chatID]
		if !ok || cur != ent {
			w.mu.Unlock()
			return
		}
		cur.followups++
		cur.timer = nil
		fNum := cur.followups
		w.mu.Unlock()
		log.Printf("[ReplyWatch] [%s] 等待 %.0fs 无人回应，触发第 %d 次轻轻追问", chatID, wait.Seconds(), fNum)
		onTimeout(chatID, mode, fNum)
	})
	w.watches[chatID] = ent
	log.Printf("[ReplyWatch] [%s] 订阅建立 | score=%.2f timeout=%.0fs", chatID, base, wait.Seconds())
	return true
}

// --- 空呼唤 60 秒单次接话监听（克制防话痨：仅在真人纯叫名字没说正事时生效，接完一次即毁） ---

var (
	bareCallFillerWords = []string{
		"在不在", "在吗", "在么", "在嘛", "在不", "请问", "那个", "hello", "hey", "hi",
		"喂", "诶", "哎", "欸", "哈喽", "你好",
	}
	bareCallTailParticles = "呀啊呐嘛呢哦喔哈啦宝酱崽喵哒捏哇呜唔"
	bareCallMediaTags     = []string{"[图片]", "[视频]", "[语音]", "[文件]", "[合并转发]", "[分享卡片", "[卡片消息]", "[QQ表情", "[QQ商城表情"}
)

// IsBareNameCall 判断一条清洗后的群聊消息是否为“只叫了幽夜名字、尚未说正事”的空呼唤（如「幽夜～～」「@幽夜」「幽夜在吗？」）。
// 凡携带实质正文或图片/表情/附件的消息一律返回 false，确保日常正常对话 0 误触发。
func IsBareNameCall(cleanText, robotName string, extraNames ...string) bool {
	s := strings.TrimSpace(cleanText)
	if s == "" {
		return false
	}
	for _, tag := range bareCallMediaTags {
		if strings.Contains(s, tag) {
			return false
		}
	}

	low := strings.ToLower(s)
	names := make([]string, 0, 1+len(extraNames))
	if rn := strings.ToLower(strings.TrimSpace(robotName)); rn != "" {
		names = append(names, rn)
	}
	for _, ex := range extraNames {
		if e := strings.ToLower(strings.TrimSpace(ex)); e != "" {
			names = append(names, e)
		}
	}
	// 先移除 @名字 与纯名字（按长度降序，避免短名先切碎长名）
	for i := 0; i < len(names); i++ {
		for j := i + 1; j < len(names); j++ {
			if len(names[j]) > len(names[i]) {
				names[i], names[j] = names[j], names[i]
			}
		}
	}
	removedName := false
	for _, nm := range names {
		if strings.Contains(low, "@"+nm) {
			low = strings.ReplaceAll(low, "@"+nm, " ")
			removedName = true
		}
		if strings.Contains(low, nm) {
			low = strings.ReplaceAll(low, nm, " ")
			removedName = true
		}
	}
	if !removedName {
		return false
	}

	// 移除纯呼唤试探词与常见标点/波浪号
	for _, fw := range bareCallFillerWords {
		low = strings.ReplaceAll(low, fw, " ")
	}
	var rem []rune
	for _, r := range low {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		if strings.ContainsRune(bareCallTailParticles, r) {
			continue
		}
		rem = append(rem, r)
	}
	return len(rem) == 0
}

// MentionsOtherUser 检查消息是否 @ 了除 selfQQ 以外的其他群成员（或全体成员）。
func MentionsOtherUser(rawText string, rawSegs json.RawMessage, selfQQ int64) bool {
	selfStr := ""
	if selfQQ > 0 {
		selfStr = strconv.FormatInt(selfQQ, 10)
	}
	if len(rawSegs) > 0 {
		var segs []struct {
			Type string         `json:"type"`
			Data map[string]any `json:"data"`
		}
		if json.Unmarshal(rawSegs, &segs) == nil {
			for _, seg := range segs {
				if seg.Type != "at" {
					continue
				}
				qq := strings.TrimSpace(fmt.Sprint(seg.Data["qq"]))
				if qq != "" && qq != "<nil>" && qq != selfStr {
					return true
				}
			}
		}
	}
	for _, m := range cqAtRe.FindAllStringSubmatch(rawText, -1) {
		if len(m) >= 2 && m[1] != "" && m[1] != selfStr {
			return true
		}
	}
	return false
}

// BareCallListener 管理“真人纯叫名字后，等待同一人在短窗口内说出下一句正事”的单次监听。
// 严格单次消耗 + 按 (chatID, userID) 锁定 + 超时自动失效，杜绝群里变话痨。
type BareCallListener struct {
	window time.Duration
	nowFn  func() time.Time

	mu      sync.Mutex
	entries map[string]time.Time // key: "chatID:userID"
}

func NewBareCallListener(window time.Duration) *BareCallListener {
	if window <= 0 {
		window = 60 * time.Second
	}
	return &BareCallListener{
		window:  window,
		nowFn:   time.Now,
		entries: map[string]time.Time{},
	}
}

func bareCallKey(chatID string, userID int64) string {
	return fmt.Sprintf("%s:%d", strings.TrimSpace(chatID), userID)
}

// Arm 为指定群的指定发言人开启一次短时接话监听。
func (b *BareCallListener) Arm(chatID string, userID int64) {
	if b == nil || chatID == "" || userID <= 0 {
		return
	}
	now := b.nowFn()
	b.mu.Lock()
	defer b.mu.Unlock()
	for k, exp := range b.entries {
		if now.After(exp) {
			delete(b.entries, k)
		}
	}
	b.entries[bareCallKey(chatID, userID)] = now.Add(b.window)
}

// Cancel 主动撤销指定发言人的监听（例如对方再次显式呼唤幽夜时）。
func (b *BareCallListener) Cancel(chatID string, userID int64) {
	if b == nil || chatID == "" || userID <= 0 {
		return
	}
	b.mu.Lock()
	delete(b.entries, bareCallKey(chatID, userID))
	b.mu.Unlock()
}

// Consume 尝试消耗同一人的单次接话监听。
// 无论 skipBecauseOtherTarget 是否为 true，一旦命中未过期监听都会立刻销毁（严格 one-shot）。
func (b *BareCallListener) Consume(chatID string, userID int64, skipBecauseOtherTarget bool) bool {
	if b == nil || chatID == "" || userID <= 0 {
		return false
	}
	now := b.nowFn()
	key := bareCallKey(chatID, userID)
	b.mu.Lock()
	exp, ok := b.entries[key]
	if ok {
		delete(b.entries, key)
	}
	b.mu.Unlock()
	if !ok || now.After(exp) {
		return false
	}
	if skipBecauseOtherTarget {
		return false
	}
	return true
}
