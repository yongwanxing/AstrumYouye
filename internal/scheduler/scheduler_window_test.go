package scheduler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/gateway"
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

func TestReminderBackoffUsesFailureTime(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "rem_fail_time.db")
	st, err := memory.Open(dbPath, nil, "幽夜")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	tickStart := time.Date(2026, 12, 26, 10, 0, 0, 0, time.Local)
	actualFailAt := tickStart.Add(36 * time.Second)
	id, err := st.CreateReminderWithCreator("1057020972", "group", "交周报", tickStart.Add(-time.Minute), "once", 123456)
	if err != nil {
		t.Fatalf("CreateReminderWithCreator: %v", err)
	}

	// 启本地假 NapCat WebSocket：收到 send_group_msg 后回业务失败，验证按实际失败时刻计算退避
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, uerr := upgrader.Upgrade(w, r, nil)
		if uerr != nil {
			return
		}
		defer conn.Close()
		for {
			_, msg, rerr := conn.ReadMessage()
			if rerr != nil {
				return
			}
			var req struct {
				Echo string `json:"echo"`
			}
			_ = json.Unmarshal(msg, &req)
			_ = conn.WriteJSON(map[string]any{
				"echo":    req.Echo,
				"status":  "failed",
				"retcode": 100,
				"wording": "simulated send failure",
			})
		}
	}))
	defer wsSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http")
	gw := gateway.NewOneBotGateway(wsURL, "", nil)
	gwCtx, gwCancel := context.WithCancel(context.Background())
	defer gwCancel()
	go func() { _ = gw.Run(gwCtx) }()
	deadline := time.Now().Add(3 * time.Second)
	for !gw.IsConnected() && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if !gw.IsConnected() {
		t.Fatalf("mock gateway failed to connect")
	}

	eng := NewEngine(config.Default(), nil, st, nil, nil, nil, gw, 0)
	eng.nowFn = func() time.Time { return actualFailAt }
	eng.tickReminders(context.Background(), tickStart)

	// 首次退避 30s 必须以 actualFailAt(10:00:36) 为基准 -> 10:01:06 到期，
	// 因此在 10:00:50 仍应处于退避中（若误用 tickStart 10:00:00，则 10:00:30 就已过退避）。
	if !eng.isReminderBackedOff(id, tickStart.Add(50*time.Second)) {
		t.Fatalf("expected reminder #%d still backed off at +50s based on actual failure time +36s", id)
	}
	if eng.isReminderBackedOff(id, actualFailAt.Add(31*time.Second)) {
		t.Fatalf("expected reminder #%d out of backoff after 30s from actual failure time", id)
	}
}

func TestSyncTargetGroupsAddsNewGroup(t *testing.T) {
	cfg := config.Default()
	cfg.Target.Groups = []int64{111111}
	eng := NewEngine(cfg, nil, nil, nil, nil, nil, nil, 0)

	eng.mu.Lock()
	origLastIce := eng.chats["111111"].lastIceAt
	eng.mu.Unlock()

	eng.SyncTargetGroups([]int64{111111, 222222})

	eng.mu.Lock()
	defer eng.mu.Unlock()
	if _, ok := eng.chats["222222"]; !ok {
		t.Fatalf("expected SyncTargetGroups to register newly added group 222222")
	}
	if !eng.chats["111111"].lastIceAt.Equal(origLastIce) {
		t.Fatalf("SyncTargetGroups should not overwrite existing group state")
	}
}
