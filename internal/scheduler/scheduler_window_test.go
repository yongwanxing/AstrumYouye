package scheduler

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/memory"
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

func TestDailyDoneSurvivesRestartAndReminderCreator(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sched.db")
	st1, err := memory.Open(dbPath, nil, "幽夜")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	eng1 := NewEngine(cfg, nil, st1, nil, nil, nil, nil, 0)

	// 1. 写入每日完成标记，然后关闭并重开数据库 + 新建调度器（模拟进程重启）
	key := "daily_poster:123456:2026-12-25"
	if eng1.isDailyDone(key) {
		t.Fatalf("expected %s not done initially", key)
	}
	eng1.markDailyDone(key, "2026-12-25", "DailyPoster")
	if !eng1.isDailyDone(key) {
		t.Fatalf("expected %s done after markDailyDone", key)
	}

	// 2. 写入带设置者 QQ 的群聊定时提醒
	due := time.Now().Add(-5 * time.Second)
	rid, err := st1.CreateReminderWithCreator("123456", "group", "记得交作业", due, "", 88888888)
	if err != nil || rid <= 0 {
		t.Fatalf("CreateReminderWithCreator failed: id=%d err=%v", rid, err)
	}
	_ = st1.Close()

	// 模拟重启后重新加载
	st2, err := memory.Open(dbPath, nil, "幽夜")
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	eng2 := NewEngine(cfg, nil, st2, nil, nil, nil, nil, 0)

	if !eng2.isDailyDone(key) {
		t.Fatalf("expected %s to remain done after restart", key)
	}
	dueList, err := st2.ListDueReminders(time.Now(), 10)
	if err != nil || len(dueList) != 1 {
		t.Fatalf("expected 1 due reminder after restart, got len=%d err=%v", len(dueList), err)
	}
	if dueList[0].CreatorUserID != 88888888 || dueList[0].Message != "记得交作业" {
		t.Fatalf("reminder creator_user_id not preserved: %+v", dueList[0])
	}
}

func TestReminderBackoffProgression(t *testing.T) {
	eng := NewEngine(config.Default(), nil, nil, nil, nil, nil, nil, 0)
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.Local)

	if eng.isReminderBackedOff(42, base) {
		t.Fatalf("fresh reminder should not be backed off")
	}
	c1, w1 := eng.recordReminderFailure(42, base)
	if c1 != 1 || w1 != 30*time.Second || !eng.isReminderBackedOff(42, base.Add(10*time.Second)) {
		t.Fatalf("1st failure expected 30s backoff, got count=%d wait=%v", c1, w1)
	}
	if eng.isReminderBackedOff(42, base.Add(31*time.Second)) {
		t.Fatalf("should exit 1st backoff after 30s")
	}
	c2, w2 := eng.recordReminderFailure(42, base.Add(31*time.Second))
	c3, w3 := eng.recordReminderFailure(42, base.Add(2*time.Minute))
	c4, w4 := eng.recordReminderFailure(42, base.Add(10*time.Minute))
	if c2 != 2 || w2 != time.Minute || c3 != 3 || w3 != 5*time.Minute || c4 != 4 || w4 != 15*time.Minute {
		t.Fatalf("unexpected backoff steps: (%d,%v) (%d,%v) (%d,%v)", c2, w2, c3, w3, c4, w4)
	}
	eng.clearReminderRetry(42)
	if eng.isReminderBackedOff(42, base.Add(10*time.Minute)) {
		t.Fatalf("backoff should clear after success")
	}
}
