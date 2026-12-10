package pipeline

import (
	"context"
	"log"
	"math/rand"
	"regexp"
	"strings"
	"sync"
	"time"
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

type followUpEntry struct {
	userID   int64
	expireAt time.Time
}

// ReplyWatch 1:1 复刻 core/reply_watch.py，并增强「对话承接窗口」：
// 1. 幽夜问完话在等回应时静默订阅；真人发言即取消；超时没人回轻轻追问一次（最多 2 次）；
// 2. 幽夜刚回应完某位真人点名/提问后，为其开启 60s（纯叫名字 90s）对话承接窗口，
//    该真人紧接着发的下一句（未叫其他 Bot）走短防抖立刻接住，不被 32s 长防抖冲掉。
type ReplyWatch struct {
	mu          sync.Mutex
	watches     map[string]*watchEntry
	followUps   map[string]followUpEntry
	lastHumanAt map[string]time.Time
	intervals   map[string][]float64
}

func NewReplyWatch() *ReplyWatch {
	return &ReplyWatch{
		watches:     map[string]*watchEntry{},
		followUps:   map[string]followUpEntry{},
		lastHumanAt: map[string]time.Time{},
		intervals:   map[string][]float64{},
	}
}

// SetFollowUp 为指定群里刚互动过的真人开启短期对话承接窗口。
func (w *ReplyWatch) SetFollowUp(chatID string, userID int64, window time.Duration) {
	if w == nil || chatID == "" || userID <= 0 || window <= 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.followUps[chatID] = followUpEntry{
		userID:   userID,
		expireAt: time.Now().Add(window),
	}
}

// ConsumeFollowUp 检查同一真人是否在对话承接窗口内续接发言；命中即单次消费返回 true。
func (w *ReplyWatch) ConsumeFollowUp(chatID string, userID int64, now time.Time) bool {
	if w == nil || chatID == "" || userID <= 0 {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	ent, ok := w.followUps[chatID]
	if !ok {
		return false
	}
	if now.After(ent.expireAt) {
		delete(w.followUps, chatID)
		return false
	}
	if ent.userID != userID {
		return false
	}
	delete(w.followUps, chatID)
	return true
}

// IsPureNameCall 判断消息是否为“只叫了名字/简单打招呼还没说正事”（如「幽夜」「幽夜在吗」「幽夜？」），匹配时给予更长的 90s 承接窗口。
func IsPureNameCall(rawText, robotName string) bool {
	clean := strings.TrimSpace(SanitizeUserText(rawText))
	if clean == "" {
		return false
	}
	low := strings.ToLower(clean)
	rn := strings.ToLower(strings.TrimSpace(robotName))
	if rn != "" {
		low = strings.ReplaceAll(low, rn, "")
	}
	for _, filler := range []string{"在吗", "在不在", "在嘛", "你好", "哈喽", "喂", "哎", "呀", "啊", "呢", "哦", "？", "?", "！", "!", "。", ".", "，", ",", "~", "～", " "} {
		low = strings.ReplaceAll(low, filler, "")
	}
	return len([]rune(strings.TrimSpace(low))) <= 2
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
