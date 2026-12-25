package scheduler

import (
	"context"
	"testing"
	"time"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/pipeline"
)

func TestWithinDailyWindow(t *testing.T) {
	mk := func(h, m int) time.Time {
		return time.Date(2026, 12, 25, h, m, 0, 0, time.Local)
	}
	if withinDailyWindow(mk(7, 59), "08:00", 10) {
		t.Fatalf("07:59 should not trigger 08:00 window")
	}
	if !withinDailyWindow(mk(8, 0), "08:00", 10) {
		t.Fatalf("08:00 should trigger 08:00 window")
	}
	if !withinDailyWindow(mk(8, 7), "08:00", 10) {
		t.Fatalf("08:07 should trigger 08:00+10m compensation window")
	}
	if !withinDailyWindow(mk(8, 10), "08:00", 10) {
		t.Fatalf("08:10 should trigger 08:00+10m boundary")
	}
	if withinDailyWindow(mk(8, 11), "08:00", 10) {
		t.Fatalf("08:11 should be outside 08:00+10m window")
	}
}

func TestIceBreakSurvivesHeavyTickCancel(t *testing.T) {
	appCtx, appCancel := context.WithCancel(context.Background())
	defer appCancel()

	done := make(chan error, 1)
	q := pipeline.NewDebounceQueue(5*time.Millisecond, 5*time.Millisecond, func(ctx context.Context, _ string, _ string, _ []pipeline.IncomingMessage, _, iceBreak bool) {
		if !iceBreak {
			return
		}
		select {
		case <-ctx.Done():
			done <- ctx.Err()
		case <-time.After(80 * time.Millisecond):
			done <- nil
		}
	})

	cfg := config.Default()
	cfg.Energy.MinActive = 10
	cfg.Target.Groups = []int64{123456}
	dec := pipeline.NewDecisionEngine(cfg)
	eng := NewEngine(cfg, nil, nil, nil, dec, q, nil, 0)

	// 让群处于安静达标且冷却已过状态（白天时间，避开 01:00-07:00）
	now := time.Date(2026, 12, 25, 14, 0, 0, 0, time.Local)
	eng.mu.Lock()
	eng.chats["123456"] = &chatActivity{
		mode:      "group",
		lastMsgAt: now.Add(-2 * time.Hour),
		lastIceAt: now.Add(-5 * time.Hour),
	}
	eng.mu.Unlock()

	// 通过真实生产入口 runHeavyTick 触发：函数返回时内部 heavyCtx 立即 defer cancel()，
	// 破冰协程走的是 appCtx 必须不受影响并顺利完成
	eng.runHeavyTick(appCtx, now)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ice-break handler canceled prematurely after runHeavyTick returned: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("ice-break handler did not complete")
	}
}
