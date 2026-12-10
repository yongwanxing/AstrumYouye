package poster

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	chatctx "AstrumYouye/internal/context"
	"AstrumYouye/internal/memory"
)

func TestAnalyzeTodayAndBuildPosterHTML(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "poster_test.db")
	st, err := memory.Open(dbPath, nil, "幽夜", "主人")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 10, 23, 30, 0, 0, time.Local)
	todayMorning := now.Format("2006年01月02日") + "10:15"
	todayNight := now.Format("2006年01月02日") + "22:40"
	yesterday := now.AddDate(0, 0, -1).Format("2006年01月02日") + "21:00"

	_, _, _ = st.UpsertJargonAuto("999001", "端水大师", "两边都夸不偏心", true)
	_ = st.AppendHistory("999001",
		chatctx.HistoryEntry{Role: "user", Time: yesterday, Content: `<message speaker="路人" user_id="1" msg_id="1">昨天的消息不该计入</message>`},
		chatctx.HistoryEntry{Role: "user", Time: todayMorning, Content: `<message speaker="小明" user_id="2" msg_id="2">今天又是端水大师上线</message> | <message speaker="小红" user_id="3" msg_id="3">端水大师太强了</message>`},
		chatctx.HistoryEntry{Role: "assistant", Time: todayMorning, Content: "哈哈确实"},
		chatctx.HistoryEntry{Role: "user", Time: todayNight, Content: `<message speaker="小明" user_id="2" msg_id="4">晚上来打游戏吗</message>`},
	)

	stats := AnalyzeToday(st, "999001", now)
	if stats.HumanMessages != 3 || stats.BotReplies != 1 || stats.ActiveSpeakers != 2 {
		t.Fatalf("unexpected today stats: %+v", stats)
	}
	if len(stats.TopSpeakers) < 2 || stats.TopSpeakers[0].Name != "小明" || stats.TopSpeakers[0].Count != 2 {
		t.Fatalf("unexpected top speakers: %+v", stats.TopSpeakers)
	}
	if stats.PeakHour != 10 || stats.PeakCount != 2 {
		t.Fatalf("expected peak hour 10 (count 2), got %d (%d)", stats.PeakHour, stats.PeakCount)
	}

	doc := BuildPosterHTML(stats, "测试群", "今晚聊得很开心 (✧ω✧)", "gothic", "幽夜")
	if !strings.Contains(doc, "月夜群报") || !strings.Contains(doc, "端水大师") || !strings.Contains(doc, "小明") {
		t.Fatalf("poster html missing expected sections")
	}
}
