package pipeline

import (
	"strings"
	"sync"
	"time"
)

type echoEntry struct {
	at     time.Time
	userID int64
	phrase string
}

// GroupEchoDetector 五道安全阀群聊队形检测器（过滤 BOT、长度 2~14 字、禁斜杠指令、双冷却）。
type GroupEchoDetector struct {
	MinHumans      int
	Window         time.Duration
	GroupCooldown  time.Duration
	PhraseCooldown time.Duration

	mu          sync.Mutex
	events      map[string][]echoEntry
	lastGroupAt map[string]time.Time
	lastPhrase  map[string]time.Time
}

func NewGroupEchoDetector(minHumans int, window, groupCD, phraseCD time.Duration) *GroupEchoDetector {
	if minHumans < 2 {
		minHumans = 2
	}
	return &GroupEchoDetector{
		MinHumans:      minHumans,
		Window:         window,
		GroupCooldown:  groupCD,
		PhraseCooldown: phraseCD,
		events:         map[string][]echoEntry{},
		lastGroupAt:    map[string]time.Time{},
		lastPhrase:     map[string]time.Time{},
	}
}

// UpdateConfig 线程安全热更新复读队形检测参数（无需重启）。
func (g *GroupEchoDetector) UpdateConfig(minHumans int, window, groupCD, phraseCD time.Duration) {
	if g == nil {
		return
	}
	if minHumans < 2 {
		minHumans = 2
	}
	g.mu.Lock()
	g.MinHumans = minHumans
	g.Window = window
	g.GroupCooldown = groupCD
	g.PhraseCooldown = phraseCD
	g.mu.Unlock()
}

func (g *GroupEchoDetector) ObserveBatch(chatID string, batch []IncomingMessage, now time.Time) string {
	g.mu.Lock()
	defer g.mu.Unlock()

	if last, ok := g.lastGroupAt[chatID]; ok && now.Sub(last) < g.GroupCooldown {
		return ""
	}

	cutoff := now.Add(-g.Window)
	prev := g.events[chatID]
	kept := prev[:0]
	for _, ev := range prev {
		if !ev.at.Before(cutoff) {
			kept = append(kept, ev)
		}
	}

	for _, m := range batch {
		if m.IsBot || m.UserID == 0 {
			continue
		}
		phrase := strings.TrimSpace(m.RawText)
		n := len([]rune(phrase))
		if n < 2 || n > 14 {
			continue
		}
		if strings.HasPrefix(phrase, "/") || strings.Contains(phrase, "[CQ:") || strings.Contains(phrase, "http") {
			continue
		}
		kept = append(kept, echoEntry{at: now, userID: m.UserID, phrase: phrase})
	}
	g.events[chatID] = kept

	// 统计每个短语在窗口内被多少不同真人复读
	byPhrase := map[string]map[int64]struct{}{}
	for _, ev := range kept {
		users, ok := byPhrase[ev.phrase]
		if !ok {
			users = map[int64]struct{}{}
			byPhrase[ev.phrase] = users
		}
		users[ev.userID] = struct{}{}
	}

	for phrase, users := range byPhrase {
		if len(users) < g.MinHumans {
			continue
		}
		key := chatID + "::" + phrase
		if lp, ok := g.lastPhrase[key]; ok && now.Sub(lp) < g.PhraseCooldown {
			continue
		}
		g.lastGroupAt[chatID] = now
		g.lastPhrase[key] = now
		return phrase
	}
	return ""
}
