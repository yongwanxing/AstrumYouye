package memory

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	chatctx "AstrumYouye/internal/context"
	"AstrumYouye/internal/embed"
)

func TestSQLiteMemoryDiariesProfilesJargonAndHistory(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "youye.db")
	st, err := Open(dbPath, embed.NewHashedNgramEmbedder(256), "幽夜")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// 1. 历史持久化
	if err := st.AppendHistory("1057020972",
		chatctx.HistoryEntry{Role: "user", Content: "晚安幽夜", Time: "2026年12月07日23:00"},
		chatctx.HistoryEntry{Role: "assistant", Content: "晚安主人(*/ω\\*)", Time: "2026年12月07日23:00"},
	); err != nil {
		t.Fatal(err)
	}
	hist, err := st.GetHistory("1057020972", 10)
	if err != nil || len(hist) != 2 || hist[1].Content != "晚安主人(*/ω\\*)" {
		t.Fatalf("unexpected history: %+v err=%v", hist, err)
	}

	// 2. 日记混合检索 + scope 隔离 + 虚词不误召回
	_ = st.UpsertDiary(DiaryRecord{ID: "d1", Scope: "group:1057020972", Content: "今天主人在吉林滑雪摔了一跤，还买了热奶茶。", SummaryTime: "2026-12-06"})
	_ = st.UpsertDiary(DiaryRecord{ID: "d2", Scope: "group:999999999", Content: "别的群去吉林滑雪的事，不该串到当前群。", SummaryTime: "2026-12-06"})
	_ = st.UpsertDiary(DiaryRecord{ID: "d3", Scope: "group:1057020972", Content: "晚上在宿舍写 Go 代码调通了控制台。", SummaryTime: "2026-12-07"})

	hits, err := st.SearchDiaries([]string{"group:1057020972"}, "去吉林滑雪摔跤喝奶茶", 3, false)
	if err != nil || len(hits) == 0 || hits[0].ID != "d1" {
		t.Fatalf("expected d1 top hit, got %+v err=%v", hits, err)
	}
	for _, h := range hits {
		if h.ID == "d2" {
			t.Fatalf("cross-group diary d2 leaked into group:1057020972")
		}
	}

	// 2b. 时间回忆直达 + 主人私聊严格不串隔壁群日记（只读 private:<Master> + shared + default）
	yest := time.Now().AddDate(0, 0, -1)
	_ = st.UpsertDiary(DiaryRecord{
		ID: "d_yest", Scope: "private:2364852749", Content: "昨天主人和幽夜私聊把防抖补丁打通了。",
		SummaryTime: yest.Format("2006-01-02 15:04"), CreatedAt: yest.Unix(),
	})
	_ = st.UpsertDiary(DiaryRecord{
		ID: "d_other_group_yest", Scope: "group:999999999", Content: "昨天隔壁群在画图，绝对不能串到主人私聊。",
		SummaryTime: yest.Format("2006-01-02 15:05"), CreatedAt: yest.Unix() + 60,
	})
	yHits, err := st.SearchDiaries([]string{"private:2364852749", "shared", "default"}, "幽夜 还记得昨天我们干什么了吗", 5, false)
	if err != nil || len(yHits) != 1 || yHits[0].ID != "d_yest" {
		t.Fatalf("expected ONLY private d_yest (no group leakage), got %+v err=%v", yHits, err)
	}

	// 3. 群友画像格式化
	_ = st.UpsertProfile(UserProfile{
		UserID: "3858767912", Scope: "group:1057020972", PrimaryName: "砂狼白子",
		Birthday: "10-30", Preferences: []string{"喜欢点赞"}, Facts: []string{"称呼幽夜为老师"},
	})
	profTxt := st.FormatProfilesForSpeakers("1057020972", []string{"3858767912"}, 5)
	if !strings.Contains(profTxt, "砂狼白子") || !strings.Contains(profTxt, "10-30") {
		t.Fatalf("unexpected profile block: %s", profTxt)
	}

	// 4. 分群黑话严格隔离 + 冷却
	yes := true
	_ = st.UpsertJargon(JargonRecord{ChatID: "1057020972", Content: "散味喵", Meaning: "群里对猫咪表情包的爱称", Count: 10, IsJargon: &yes, Enabled: true})
	_ = st.UpsertJargon(JargonRecord{ChatID: "888888888", Content: "散味喵", Meaning: "其他群的释义", Count: 10, IsJargon: &yes, Enabled: true})
	jh := st.MatchJargonHint("1057020972", "快发个散味喵看看", 3, 600)
	if !strings.Contains(jh, "爱称") || strings.Contains(jh, "其他群") {
		t.Fatalf("unexpected jargon hint: %s", jh)
	}
	// 冷却期内二次匹配返回空
	if jh2 := st.MatchJargonHint("1057020972", "再来个散味喵", 3, 600); jh2 != "" {
		t.Fatalf("expected cooldown block, got %q", jh2)
	}

	// 5. 同批命中 >= maxPerTurn 提前 break 时绝不能死锁单连接池
	for i := 1; i <= 5; i++ {
		_ = st.UpsertJargon(JargonRecord{
			ChatID: "G_LOCK", Content: fmt.Sprintf("黑话%d", i), Meaning: fmt.Sprintf("释义%d", i),
			Count: 20 - i, IsJargon: &yes, Enabled: true,
		})
	}
	if hit := st.MatchJargonHint("G_LOCK", "黑话1 黑话2 黑话3 黑话4 黑话5", 3, 600); hit == "" {
		t.Fatalf("expected MatchJargonHint hits without deadlock")
	}

	// 6. LIKE 通配符转义：含 ___ 的关键词绝不能误删无关日记
	_ = st.UpsertDiary(DiaryRecord{Scope: "group:G_DEL", Content: "普通的一天毫无波澜", SummaryTime: "2026-12-14 20:00", CreatedAt: 100})
	deleted, err := st.DeleteDiariesMatching([]string{"___", "%%%"})
	if err != nil || deleted != 0 {
		t.Fatalf("wildcard-only keyword must delete 0 rows, got deleted=%d err=%v", deleted, err)
	}
}

func TestHistoryAttachmentsUnarchivedDiaryTouchSpeakerAndRecallCache(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "youye_ext.db")
	st, err := Open(dbPath, embed.NewHashedNgramEmbedder(256), "幽夜")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// 1. 历史图片附件往返 + 未归档对话计数与分批按序归档（不跳过旧消息）
	err = st.AppendHistory("G_IMG",
		chatctx.HistoryEntry{
			Role:    "user",
			Content: "第1条最老消息 [img:001]",
			Time:    "2026年12月10日19:00",
			ImageAttachments: []chatctx.ImageAttachment{
				{Index: "001", Path: "/tmp/a.jpg", Hash: "abc123", IsMeme: false},
			},
		},
		chatctx.HistoryEntry{Role: "assistant", Content: "第2条回复", Time: "2026年12月10日19:00"},
		chatctx.HistoryEntry{Role: "user", Content: "第3条最新消息", Time: "2026年12月10日19:01"},
	)
	if err != nil {
		t.Fatal(err)
	}
	hist, err := st.GetHistory("G_IMG", 10)
	if err != nil || len(hist) != 3 || len(hist[0].ImageAttachments) != 1 || hist[0].ImageAttachments[0].Path != "/tmp/a.jpg" {
		t.Fatalf("expected persisted ImageAttachments round-trip, got %+v err=%v", hist, err)
	}
	if n := st.UnarchivedDialogueCount("G_IMG"); n != 3 {
		t.Fatalf("expected 3 unarchived dialogue entries, got %d", n)
	}
	batch1, ids1, err := st.GetUnarchivedDialogueBatch("G_IMG", 2)
	if err != nil || len(batch1) != 2 || len(ids1) != 2 || !strings.Contains(batch1[0].Content, "第1条最老消息") {
		t.Fatalf("unexpected GetUnarchivedDialogueBatch: batch=%+v ids=%v err=%v", batch1, ids1, err)
	}
	if err := st.MarkHistoryArchivedIDs(ids1); err != nil {
		t.Fatal(err)
	}
	if n := st.UnarchivedDialogueCount("G_IMG"); n != 1 {
		t.Fatalf("expected 1 unarchived left after partial batch archive, got %d", n)
	}
	batch2, ids2, err := st.GetUnarchivedDialogueBatch("G_IMG", 2)
	if err != nil || len(batch2) != 1 || !strings.Contains(batch2[0].Content, "第3条最新消息") {
		t.Fatalf("unexpected second batch: %+v err=%v", batch2, err)
	}
	if err := st.MarkHistoryArchivedIDs(ids2); err != nil {
		t.Fatal(err)
	}
	if n := st.UnarchivedDialogueCount("G_IMG"); n != 0 {
		t.Fatalf("expected 0 unarchived after MarkHistoryArchivedIDs, got %d", n)
	}

	// 2. TouchSpeaker 被动登记昵称与改名别名留痕
	st.TouchSpeaker("G_IMG", "group", "50001", "小花")
	st.TouchSpeaker("G_IMG", "group", "50001", "大花")
	profs, err := st.ListProfiles("group:G_IMG", 10)
	if err != nil || len(profs) != 1 || profs[0].PrimaryName != "大花" || profs[0].InteractionCount != 2 || len(profs[0].Aliases) != 1 || profs[0].Aliases[0] != "小花" {
		t.Fatalf("unexpected TouchSpeaker profile: %+v err=%v", profs, err)
	}

	// 3. 跨轮回忆缓存：第 2 轮搜不到关键词时仍回带第 1 轮 top-1 日记
	r1 := st.MergeRecentRecall("G_IMG", []DiaryRecord{{ID: "d_top1", Content: "刚才聊到滑雪摔跤"}}, 5)
	if len(r1) != 1 || r1[0].ID != "d_top1" {
		t.Fatalf("unexpected first recall: %+v", r1)
	}
	r2 := st.MergeRecentRecall("G_IMG", nil, 5)
	if len(r2) != 1 || r2[0].ID != "d_top1" {
		t.Fatalf("expected top-1 diary carried over when next turn has pronoun query, got %+v", r2)
	}

	// 4. ComputeTopicInterest：包含「今天/时间」的无关闲聊绝不应触发 dateHits 0.65 保底拉爆激素
	_ = st.UpsertDiary(DiaryRecord{ID: "d_ski", Scope: "group:G_TOPIC", Content: "今天在吉林滑雪摔了一跤还喝了热奶茶", SummaryTime: time.Now().Format("2006-01-02 15:04")})
	unrelated := st.ComputeTopicInterest("group:G_TOPIC", "时间还真快啊 今天同学婚礼")
	related := st.ComputeTopicInterest("group:G_TOPIC", "在吉林滑雪摔跤喝热奶茶")
	if unrelated >= 0.45 {
		t.Fatalf("unrelated chat with time words should stay low interest, got %.3f", unrelated)
	}
	if related <= unrelated {
		t.Fatalf("related topic interest (%.3f) should exceed unrelated (%.3f)", related, unrelated)
	}
}

func TestBackfillPersonaImagesFromLegacy(t *testing.T) {
	root := t.TempDir()
	imgRel := "data/user_personas/group_100000001/10001_p_legacy.jpg"
	imgAbs := filepath.Join(root, filepath.FromSlash(imgRel))
	if err := os.MkdirAll(filepath.Dir(imgAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imgAbs, []byte("fake-jpg"), 0o644); err != nil {
		t.Fatal(err)
	}

	legacyJSON := `{
  "version": 1,
  "profiles": {
    "group:100000001:10001": {
      "user_id": "10001",
      "scope": "group:100000001",
      "primary_name": "测试群友",
      "persona_images": [
        {"id": "p_legacy_1", "path": "data/user_personas/group_100000001/10001_p_legacy.jpg", "note": "常服立绘", "added_at": "2026-12-05 11:32:14"}
      ]
    }
  }
}`
	if err := os.WriteFile(filepath.Join(root, "data", "user_profiles.json"), []byte(legacyJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := Open(filepath.Join(root, "data", "youye.db"), embed.NewHashedNgramEmbedder(64), "幽夜")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 先存入一张现有新图，验证回填不会覆盖它，且保留原有 LastSeen
	if err := st.UpsertProfile(UserProfile{
		ProfileKey:    "group:100000001:10001",
		UserID:        "10001",
		Scope:         "group:100000001",
		PrimaryName:   "测试群友",
		LastSeen:      "2026-12-10 10:00:00",
		PersonaImages: []PersonaImage{{ID: "p_new_1", Path: "data/user_personas/new.jpg", Note: "新图"}},
	}); err != nil {
		t.Fatal(err)
	}

	if added := st.BackfillPersonaImagesFromLegacy(root, ""); added != 1 {
		t.Fatalf("expected 1 legacy persona image backfilled, got %d", added)
	}
	prof, ok := st.FindProfile("group:100000001", "10001")
	if !ok || len(prof.PersonaImages) != 2 || prof.LastSeen != "2026-12-10 10:00:00" {
		t.Fatalf("expected merged 2 persona images and preserved LastSeen, got %+v", prof)
	}
	formatted := st.FormatProfilesForSpeakers("100000001", []string{"10001"}, 5)
	if !strings.Contains(formatted, "已存档自设参考图(2张)") || !strings.Contains(formatted, "常服立绘") {
		t.Fatalf("expected persona images surfaced in speaker profile prompt, got %q", formatted)
	}

	// 用户手动删除旧图后，再次调用回填不得复活（由哨兵标记保护）
	if _, err := st.DeletePersonaImage("group:100000001", "10001", "p_legacy_1"); err != nil {
		t.Fatal(err)
	}
	if added2 := st.BackfillPersonaImagesFromLegacy(root, ""); added2 != 0 {
		t.Fatalf("expected 0 on second run due to sentinel marker, got %d", added2)
	}
	prof2, _ := st.FindProfile("group:100000001", "10001")
	if len(prof2.PersonaImages) != 1 || prof2.PersonaImages[0].ID != "p_new_1" {
		t.Fatalf("expected deleted legacy image to stay deleted, got %+v", prof2.PersonaImages)
	}
}

func TestProfileMergeAndSyncGroupMembers(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "test.db"), embed.NewHashedNgramEmbedder(64), "幽夜")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 1. 准备 alias:卡咔（带人设图与喜好）和同群已有数字 QQ 档案（带生日）
	_ = st.UpsertProfile(UserProfile{
		ProfileKey:       "group:888001:alias:卡咔",
		UserID:           "alias:卡咔",
		Scope:            "group:888001",
		PrimaryName:      "卡咔",
		Preferences:      []string{"喝冰美式"},
		PersonaImages:    []PersonaImage{{ID: "pi1", Path: "data/user_personas/kaka.png", Note: "立绘"}},
		InteractionCount: 3,
	})
	_ = st.UpsertProfile(UserProfile{
		ProfileKey:       "group:888001:12345678",
		UserID:           "12345678",
		Scope:            "group:888001",
		PrimaryName:      "卡咔同学",
		Birthday:         "05-12",
		InteractionCount: 5,
	})

	// 2. SyncGroupMembersToProfiles 应自动把 alias:卡咔 合并进 12345678，并为新群友 87654321 建档
	res, err := st.SyncGroupMembersToProfiles("888001", []GroupMemberSeed{
		{UserID: "12345678", Card: "卡咔", Nickname: "KakaChan"},
		{UserID: "87654321", Card: "新群友小桃", Nickname: "Peach"},
	}, true)
	if err != nil {
		t.Fatalf("SyncGroupMembersToProfiles err: %v", err)
	}
	if res.MatchedCount != 1 || res.CreatedCount != 1 {
		t.Fatalf("unexpected sync result: %+v", res)
	}
	if _, exists := st.FindProfile("group:888001", "alias:卡咔"); exists {
		t.Fatalf("old alias profile should be removed after merge")
	}
	merged, ok := st.FindProfile("group:888001", "12345678")
	if !ok {
		t.Fatalf("expected merged numeric profile")
	}
	if merged.Birthday != "05-12" || len(merged.Preferences) != 1 || len(merged.PersonaImages) != 1 || merged.InteractionCount != 8 {
		t.Fatalf("merged profile lost fields: %+v", merged)
	}
	created, ok := st.FindProfile("group:888001", "87654321")
	if !ok || created.PrimaryName != "新群友小桃" {
		t.Fatalf("expected newly created member profile, got %+v", created)
	}

	// 3. 测试 WebUI 编辑弹窗修改 QQ 号（override != nil）迁移并保留人设图
	_ = st.UpsertProfile(UserProfile{
		ProfileKey:       "group:888001:alias:阿明",
		UserID:           "alias:阿明",
		Scope:            "group:888001",
		PrimaryName:      "阿明",
		PersonaImages:    []PersonaImage{{ID: "pi2", Path: "data/user_personas/aming.png", Note: "自设"}},
		InteractionCount: 2,
	})
	mig, _, err := st.MergeOrMigrateProfile("group:888001", "alias:阿明", "group:888001", "55566677", &UserProfile{
		PrimaryName: "阿明",
		Preferences: []string{"打音游"},
	})
	if err != nil {
		t.Fatalf("MergeOrMigrateProfile override err: %v", err)
	}
	if mig.UserID != "55566677" || len(mig.PersonaImages) != 1 || mig.InteractionCount != 2 {
		t.Fatalf("migrated profile unexpected: %+v", mig)
	}
	if _, exists := st.FindProfile("group:888001", "alias:阿明"); exists {
		t.Fatalf("old alias:阿明 should be removed after migrate")
	}
}

func TestCommitDiaryAndArchiveAtomic(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "atomic.db"), embed.NewHashedNgramEmbedder(64), "幽夜")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if err := st.AppendHistory("G_ATOMIC",
		chatctx.HistoryEntry{Role: "user", Content: "第一句测试对话", Time: "2026-12-25 10:00"},
		chatctx.HistoryEntry{Role: "assistant", Content: "第一句测试回复", Time: "2026-12-25 10:01"},
	); err != nil {
		t.Fatal(err)
	}
	_, ids, err := st.GetUnarchivedDialogueBatch("G_ATOMIC", 10)
	if err != nil || len(ids) != 2 {
		t.Fatalf("expected 2 unarchived ids, got len=%d err=%v", len(ids), err)
	}

	// 空内容应报错且不误标历史为已归档
	if err := st.CommitDiaryAndArchive(DiaryRecord{Scope: "group:G_ATOMIC", Content: "   "}, ids); err == nil {
		t.Fatalf("expected error on empty diary content")
	}
	if cnt := st.UnarchivedDialogueCount("G_ATOMIC"); cnt != 2 {
		t.Fatalf("history must remain unarchived on failure, got %d", cnt)
	}

	// 正常提交：日记写入与历史归档在同一事务内同时完成
	if err := st.CommitDiaryAndArchive(DiaryRecord{
		Scope:       "group:G_ATOMIC",
		Content:     "今天和大家一起聊了测试话题，很开心。",
		SummaryTime: "2026-12-25 10:10",
		CreatedAt:   time.Now().Unix(),
	}, ids); err != nil {
		t.Fatalf("CommitDiaryAndArchive failed: %v", err)
	}
	if cnt := st.UnarchivedDialogueCount("G_ATOMIC"); cnt != 0 {
		t.Fatalf("expected 0 unarchived after atomic commit, got %d", cnt)
	}
	diaries, err := st.ListDiaries("group:G_ATOMIC", "", 10)
	if err != nil || len(diaries) != 1 {
		t.Fatalf("expected 1 committed diary, got len=%d err=%v", len(diaries), err)
	}

	// 真实事务回滚验证：日记插入成功但归档更新触发 SQLite 报错时，整个事务必须回滚（日记不落盘、历史仍未归档）
	if err := st.AppendHistory("G_ROLLBACK",
		chatctx.HistoryEntry{Role: "user", Content: "回滚测试对话", Time: "2026-12-25 11:00"},
	); err != nil {
		t.Fatal(err)
	}
	_, rbIDs, err := st.GetUnarchivedDialogueBatch("G_ROLLBACK", 10)
	if err != nil || len(rbIDs) != 1 {
		t.Fatalf("expected 1 rollback test id, got %d err=%v", len(rbIDs), err)
	}
	if _, err := st.db.Exec(`CREATE TRIGGER fail_archive_update BEFORE UPDATE OF archived ON chat_history BEGIN SELECT RAISE(ABORT, 'simulated archive failure'); END;`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	if err := st.CommitDiaryAndArchive(DiaryRecord{
		Scope:       "group:G_ROLLBACK",
		Content:     "这条日记应该随归档失败一起回滚掉。",
		SummaryTime: "2026-12-25 11:05",
		CreatedAt:   time.Now().Unix(),
	}, rbIDs); err == nil {
		t.Fatalf("expected CommitDiaryAndArchive to fail when archive update aborts")
	}
	if cnt := st.UnarchivedDialogueCount("G_ROLLBACK"); cnt != 1 {
		t.Fatalf("expected rollback history still unarchived (1), got %d", cnt)
	}
	rbDiaries, err := st.ListDiaries("group:G_ROLLBACK", "", 10)
	if err != nil || len(rbDiaries) != 0 {
		t.Fatalf("expected diary rolled back (0), got len=%d err=%v", len(rbDiaries), err)
	}
}

func TestReminderCreatorMigrationFromLegacyDB(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy_rem.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// 创建不含 creator_user_id 列的旧版 reminders 表并写入老记录
	legacyDDL := `
CREATE TABLE reminders (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	chat_id TEXT NOT NULL,
	mode TEXT NOT NULL,
	message TEXT NOT NULL,
	due_at INTEGER NOT NULL,
	repeat_rule TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'pending',
	created_at INTEGER NOT NULL,
	last_fired_at INTEGER NOT NULL DEFAULT 0
);`
	if _, err := rawDB.Exec(legacyDDL); err != nil {
		t.Fatalf("create legacy table: %v", err)
	}
	past := time.Now().Add(-10 * time.Second).Unix()
	if _, err := rawDB.Exec(
		`INSERT INTO reminders(chat_id, mode, message, due_at, repeat_rule, status, created_at, last_fired_at)
		 VALUES('123456', 'group', '老版本提醒', ?, '', 'pending', ?, 0)`,
		past, past,
	); err != nil {
		t.Fatalf("insert legacy reminder: %v", err)
	}
	_ = rawDB.Close()

	// 使用当前 Store 打开老库，应自动迁移出 creator_user_id 且保留老提醒
	st, err := Open(dbPath, nil, "幽夜")
	if err != nil {
		t.Fatalf("open legacy db failed: %v", err)
	}
	defer st.Close()

	due, err := st.ListDueReminders(time.Now(), 10)
	if err != nil || len(due) != 1 {
		t.Fatalf("expected 1 migrated legacy reminder, got len=%d err=%v", len(due), err)
	}
	if due[0].Message != "老版本提醒" || due[0].CreatorUserID != 0 {
		t.Fatalf("unexpected legacy reminder after migration: %+v", due[0])
	}

	// 新建带设置者 QQ 的提醒应完整保留 creator_user_id
	newID, err := st.CreateReminderWithCreator("123456", "group", "新版本带艾特提醒", time.Now().Add(-5*time.Second), "", 77777777)
	if err != nil || newID <= 0 {
		t.Fatalf("CreateReminderWithCreator err: %v", err)
	}
	// 取消后 IsReminderPending 应为 false，且 CompleteOrAdvanceReminder 不应把 canceled 覆盖成 done
	if ok, err := st.CancelReminder("123456", newID); err != nil || !ok {
		t.Fatalf("CancelReminder failed: ok=%v err=%v", ok, err)
	}
	if st.IsReminderPending(newID) {
		t.Fatalf("canceled reminder must not report pending")
	}
	_ = st.CompleteOrAdvanceReminder(ReminderRecord{ID: newID, DueAt: past}, time.Now())
	var status string
	if err := st.db.QueryRow(`SELECT status FROM reminders WHERE id = ?`, newID).Scan(&status); err != nil || status != "canceled" {
		t.Fatalf("canceled status must not be overwritten, got %q err=%v", status, err)
	}
}
