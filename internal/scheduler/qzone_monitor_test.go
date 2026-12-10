package scheduler

import (
	"testing"
	"time"
)

func TestQZoneAutonomousDecisionParsersAndQuietHours(t *testing.T) {
	// 1. 好友动态自主决策 JSON（支持 Markdown 代码块包裹）
	rawFeed := "```json\n{\"like\": true, \"comment\": true, \"comment_text\": \"今天月色真好看呀 (✧ω✧)\", \"reason\": \"是主人分享的夜景\"}\n```"
	fd := parseFeedDecision(rawFeed)
	if !fd.Like || !fd.Comment || fd.CommentText != "今天月色真好看呀 (✧ω✧)" {
		t.Fatalf("unexpected feed decision: %+v", fd)
	}

	// 决定不评论时（SKIP）自动置空
	fdSkip := parseFeedDecision(`{"like": true, "comment": true, "comment_text": "SKIP", "reason": "只点赞不打扰"}`)
	if !fdSkip.Like || fdSkip.Comment || fdSkip.CommentText != "" {
		t.Fatalf("expected comment cleared on SKIP, got %+v", fdSkip)
	}

	// 2. 自主发说说决策 JSON
	md := parseAutonomousMoodDecision(`{"should_post": true, "content": "泡了一杯热可可准备听歌摸鱼啦，今晚的风好温柔 (ฅ´ω｀ฅ)", "reason": "晚上心情很好"}`)
	if !md.ShouldPost || md.Content == "" {
		t.Fatalf("expected valid autonomous mood, got %+v", md)
	}
	mdShort := parseAutonomousMoodDecision(`{"should_post": true, "content": "嗯", "reason": "太短"}`)
	if mdShort.ShouldPost {
		t.Fatalf("too-short mood should be rejected: %+v", mdShort)
	}

	// 3. 深夜静默时段判断（01:00-07:30 静默，其余时间允许自主思考）
	if !isQZoneQuietHours(time.Date(2026, 12, 10, 3, 15, 0, 0, time.Local)) {
		t.Fatalf("03:15 should be quiet hours")
	}
	if !isQZoneQuietHours(time.Date(2026, 12, 10, 7, 15, 0, 0, time.Local)) {
		t.Fatalf("07:15 should be quiet hours")
	}
	if isQZoneQuietHours(time.Date(2026, 12, 10, 23, 30, 0, 0, time.Local)) {
		t.Fatalf("23:30 should allow autonomous mood")
	}
}
