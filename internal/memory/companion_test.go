package memory

import (
	"path/filepath"
	"testing"
	"time"
)

func TestPersistentRemindersAndRepeatRules(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "youye_test.db")
	st, err := Open(dbPath, nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	loc := time.Local
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, loc) // 周三
	id1, err := st.CreateReminder("P_TEST", "master_private", "喝水", now.Add(10*time.Minute), "")
	if err != nil || id1 <= 0 {
		t.Fatalf("create one-shot reminder failed: id=%d err=%v", id1, err)
	}
	id2, err := st.CreateReminder("P_TEST", "master_private", "早睡", now.Add(5*time.Minute), "daily")
	if err != nil || id2 <= 0 {
		t.Fatalf("create daily reminder failed: id=%d err=%v", id2, err)
	}
	id3, err := st.CreateReminder("P_TEST", "master_private", "取消我", now.Add(20*time.Minute), "weekly")
	if err != nil {
		t.Fatalf("create weekly reminder failed: %v", err)
	}

	pending, err := st.ListPendingReminders("P_TEST", 10)
	if err != nil || len(pending) != 3 {
		t.Fatalf("expected 3 pending reminders, got %d err=%v", len(pending), err)
	}

	// 取消 #3
	if ok, err := st.CancelReminder("P_TEST", id3); err != nil || !ok {
		t.Fatalf("cancel reminder failed: ok=%v err=%v", ok, err)
	}

	// 模拟时间推进 12 分钟，#1 和 #2 同时到期
	fireAt := now.Add(12 * time.Minute)
	due, err := st.ListDueReminders(fireAt, 10)
	if err != nil || len(due) != 2 {
		t.Fatalf("expected 2 due reminders, got %d err=%v", len(due), err)
	}
	for _, r := range due {
		if err := st.CompleteOrAdvanceReminder(r, fireAt); err != nil {
			t.Fatalf("complete/advance failed: %v", err)
		}
	}

	// 单次提醒 #1 应完成，循环提醒 #2 应推进到次日 12:05
	after, err := st.ListPendingReminders("P_TEST", 10)
	if err != nil || len(after) != 1 || after[0].ID != id2 {
		t.Fatalf("expected only recurring #2 pending, got %+v", after)
	}
	wantNext := now.Add(5*time.Minute).AddDate(0, 0, 1).Unix()
	if after[0].DueAt != wantNext {
		t.Fatalf("expected daily next due=%d, got %d", wantNext, after[0].DueAt)
	}

	// 工作日循环跳过周六周日（周五 -> 下周一）
	fri := time.Date(2026, 12, 18, 9, 0, 0, 0, loc) // 2026-12-18 是周五
	nextWD, ok := NextReminderDueAt(fri, "weekday", fri)
	if !ok || nextWD.Weekday() != time.Monday || nextWD.Day() != 21 {
		t.Fatalf("expected weekday jump Fri->Mon 21st, got %v (%v)", nextWD, nextWD.Weekday())
	}
}

func TestDailyLifeStateAndBirthdayProfiles(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "youye_life.db")
	st, err := Open(dbPath, nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 16, 14, 30, 0, 0, time.Local)
	if err := st.SetDailyLifeState("2026-12-16", "morning", "早上刚在服务器里伸了个懒腰。"); err != nil {
		t.Fatalf("set morning life state: %v", err)
	}
	// afternoon 未生成时应回退 morning
	if got := st.LatestDailyLifeState(now); got != "早上刚在服务器里伸了个懒腰。" {
		t.Fatalf("expected fallback morning state, got %q", got)
	}
	if err := st.SetDailyLifeState("2026-12-16", "afternoon", "午后在偷偷循环听主人发的歌。"); err != nil {
		t.Fatalf("set afternoon life state: %v", err)
	}
	if got := st.LatestDailyLifeState(now); got != "午后在偷偷循环听主人发的歌。" {
		t.Fatalf("expected afternoon state, got %q", got)
	}

	if err := st.UpsertProfile(UserProfile{
		ProfileKey:       "group:G_TEST:10001",
		UserID:           "10001",
		Scope:            "group:G_TEST",
		PrimaryName:      "测试群友",
		Birthday:         "2005-12-16",
		InteractionCount: 8,
	}); err != nil {
		t.Fatalf("upsert profile: %v", err)
	}
	list, err := st.ListProfilesWithBirthday()
	if err != nil || len(list) != 1 || list[0].Birthday != "2005-12-16" {
		t.Fatalf("expected 1 birthday profile, got %+v err=%v", list, err)
	}
}
