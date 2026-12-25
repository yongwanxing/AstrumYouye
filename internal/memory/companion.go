package memory

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ReminderRecord 表示一条持久化在 SQLite 中的定时/循环提醒（重启永不丢失）。
type ReminderRecord struct {
	ID            int64  `json:"id"`
	ChatID        string `json:"chat_id"`
	Mode          string `json:"mode"`
	Message       string `json:"message"`
	DueAt         int64  `json:"due_at"`
	RepeatRule    string `json:"repeat_rule"` // "" | "daily" | "weekly" | "weekday"
	Status        string `json:"status"`      // "pending" | "done" | "canceled"
	CreatedAt     int64  `json:"created_at"`
	LastFiredAt   int64  `json:"last_fired_at"`
	CreatorUserID int64  `json:"creator_user_id"` // 设置提醒者 QQ（群聊触发时用于 @ 对应成员）
}

// NormalizeRepeatRule 规范化循环提醒规则。
func NormalizeRepeatRule(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "daily", "everyday", "每天":
		return "daily"
	case "weekly", "everyweek", "每周":
		return "weekly"
	case "weekday", "weekdays", "workday", "工作日":
		return "weekday"
	default:
		return ""
	}
}

// RepeatRuleLabel 返回人类可读的循环规则标签。
func RepeatRuleLabel(rule string) string {
	switch NormalizeRepeatRule(rule) {
	case "daily":
		return "每天"
	case "weekly":
		return "每周"
	case "weekday":
		return "工作日"
	default:
		return "单次"
	}
}

// NextReminderDueAt 根据循环规则计算严格晚于 now 的下一次触发时刻（避免服务长时间离线后连环补发刷屏）。
func NextReminderDueAt(prevDue time.Time, rule string, now time.Time) (time.Time, bool) {
	r := NormalizeRepeatRule(rule)
	if r == "" {
		return time.Time{}, false
	}
	next := prevDue
	if next.IsZero() {
		next = now
	}
	for !next.After(now) {
		switch r {
		case "daily":
			next = next.AddDate(0, 0, 1)
		case "weekly":
			next = next.AddDate(0, 0, 7)
		case "weekday":
			next = next.AddDate(0, 0, 1)
			for next.Weekday() == time.Saturday || next.Weekday() == time.Sunday {
				next = next.AddDate(0, 0, 1)
			}
		default:
			return time.Time{}, false
		}
	}
	return next, true
}

// CreateReminder 写入一条新的持久化提醒并返回自增 ID（兼容旧签名，不指定创建者）。
func (s *Store) CreateReminder(chatID, mode, message string, dueAt time.Time, repeatRule string) (int64, error) {
	return s.CreateReminderWithCreator(chatID, mode, message, dueAt, repeatRule, 0)
}

// CreateReminderWithCreator 写入一条带设置者 QQ 的持久化提醒，群聊触发时可精准 @ 对应成员。
func (s *Store) CreateReminderWithCreator(chatID, mode, message string, dueAt time.Time, repeatRule string, creatorUserID int64) (int64, error) {
	msg := strings.TrimSpace(message)
	if chatID == "" || msg == "" {
		return 0, fmt.Errorf("chat_id or message empty")
	}
	if creatorUserID < 0 {
		creatorUserID = 0
	}
	rule := NormalizeRepeatRule(repeatRule)
	res, err := s.db.Exec(
		`INSERT INTO reminders(chat_id, mode, message, due_at, repeat_rule, status, created_at, last_fired_at, creator_user_id)
		 VALUES(?, ?, ?, ?, ?, 'pending', ?, 0, ?)`,
		chatID, mode, msg, dueAt.Unix(), rule, time.Now().Unix(), creatorUserID,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListPendingReminders 列出某会话当前未触发（或循环生效中）的提醒，按到期时间升序排列。
func (s *Store) ListPendingReminders(chatID string, limit int) ([]ReminderRecord, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	rows, err := s.db.Query(
		`SELECT id, chat_id, mode, message, due_at, repeat_rule, status, created_at, last_fired_at, COALESCE(creator_user_id, 0)
		 FROM reminders WHERE chat_id = ? AND status = 'pending'
		 ORDER BY due_at ASC LIMIT ?`,
		chatID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReminderRecord
	for rows.Next() {
		var r ReminderRecord
		if err := rows.Scan(&r.ID, &r.ChatID, &r.Mode, &r.Message, &r.DueAt, &r.RepeatRule, &r.Status, &r.CreatedAt, &r.LastFiredAt, &r.CreatorUserID); err == nil {
			out = append(out, r)
		}
	}
	return out, nil
}

// CancelReminder 取消指定会话下的某条待触发提醒。
func (s *Store) CancelReminder(chatID string, id int64) (bool, error) {
	res, err := s.db.Exec(
		`UPDATE reminders SET status = 'canceled' WHERE id = ? AND chat_id = ? AND status = 'pending'`,
		id, chatID,
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ListDueReminders 查询所有已到期且仍处于 pending 状态的提醒。
func (s *Store) ListDueReminders(now time.Time, limit int) ([]ReminderRecord, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.Query(
		`SELECT id, chat_id, mode, message, due_at, repeat_rule, status, created_at, last_fired_at, COALESCE(creator_user_id, 0)
		 FROM reminders WHERE status = 'pending' AND due_at <= ?
		 ORDER BY due_at ASC LIMIT ?`,
		now.Unix(), limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReminderRecord
	for rows.Next() {
		var r ReminderRecord
		if err := rows.Scan(&r.ID, &r.ChatID, &r.Mode, &r.Message, &r.DueAt, &r.RepeatRule, &r.Status, &r.CreatedAt, &r.LastFiredAt, &r.CreatorUserID); err == nil {
			out = append(out, r)
		}
	}
	return out, nil
}

// IsReminderPending 在实际发送前复核提醒是否仍处于 pending 状态，避免刚刚取消的提醒在批量发送窗口内被误发。
func (s *Store) IsReminderPending(id int64) bool {
	var status string
	if err := s.db.QueryRow(`SELECT status FROM reminders WHERE id = ?`, id).Scan(&status); err != nil {
		return false
	}
	return status == "pending"
}

// CompleteOrAdvanceReminder 在提醒触发后更新状态：单次提醒标记 done，循环提醒平滑推进到下一次 due_at。
func (s *Store) CompleteOrAdvanceReminder(rec ReminderRecord, now time.Time) error {
	if next, ok := NextReminderDueAt(time.Unix(rec.DueAt, 0), rec.RepeatRule, now); ok {
		_, err := s.db.Exec(
			`UPDATE reminders SET due_at = ?, last_fired_at = ? WHERE id = ? AND status = 'pending'`,
			next.Unix(), now.Unix(), rec.ID,
		)
		return err
	}
	_, err := s.db.Exec(
		`UPDATE reminders SET status = 'done', last_fired_at = ? WHERE id = ? AND status = 'pending'`,
		now.Unix(), rec.ID,
	)
	return err
}

// --- 陪伴系统通用持久化 KV（每日小日子状态、生日去重、主机主动关怀冷却等） ---

// GetCompanionKVChecked 区分“记录不存在”与真实 SQLite 查询异常，供防重关键路径做保守判定。
func (s *Store) GetCompanionKVChecked(key string) (string, error) {
	var val string
	err := s.db.QueryRow(`SELECT value FROM companion_kv WHERE key = ?`, key).Scan(&val)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return val, nil
}

func (s *Store) GetCompanionKV(key string) string {
	val, err := s.GetCompanionKVChecked(key)
	if err != nil {
		return ""
	}
	return val
}

func (s *Store) SetCompanionKV(key, value string) error {
	_, err := s.db.Exec(
		`INSERT INTO companion_kv(key, value, updated_at) VALUES(?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
		key, value, time.Now().Format("2006-01-02 15:04:05"),
	)
	return err
}

// DailyLifeSlotName 根据本地小时划分幽夜的四个自然生活时段。
func DailyLifeSlotName(now time.Time) (slotKey, slotLabel string) {
	h := now.Hour()
	switch {
	case h >= 6 && h < 12:
		return "morning", "清晨/上午"
	case h >= 12 && h < 18:
		return "afternoon", "午后"
	case h >= 18 && h < 23:
		return "evening", "傍晚/夜间"
	default:
		return "late_night", "深夜"
	}
}

func dailyLifeKVKey(dateStr, slot string) string {
	return "life_state:" + dateStr + ":" + slot
}

func (s *Store) GetDailyLifeState(dateStr, slot string) string {
	return strings.TrimSpace(s.GetCompanionKV(dailyLifeKVKey(dateStr, slot)))
}

func (s *Store) SetDailyLifeState(dateStr, slot, text string) error {
	return s.SetCompanionKV(dailyLifeKVKey(dateStr, slot), strings.TrimSpace(text))
}

// LatestDailyLifeState 返回当前时段（若尚未生成则优雅回退到当日上一时段）的幽夜生活状态文本。
func (s *Store) LatestDailyLifeState(now time.Time) string {
	today := now.Format("2006-01-02")
	curSlot, _ := DailyLifeSlotName(now)
	if v := s.GetDailyLifeState(today, curSlot); v != "" {
		return v
	}
	// 按时段倒序回退同日最近一条，避免刚跨时段还没来得及生成时为空
	order := []string{"late_night", "evening", "afternoon", "morning"}
	for _, sl := range order {
		if v := s.GetDailyLifeState(today, sl); v != "" {
			return v
		}
	}
	// 凌晨 00:00-05:59 可回退昨晚深夜状态
	if now.Hour() < 6 {
		yest := now.AddDate(0, 0, -1).Format("2006-01-02")
		if v := s.GetDailyLifeState(yest, "late_night"); v != "" {
			return v
		}
	}
	return ""
}

// ListProfilesWithBirthday 列出所有记录了生日信息的群友/主人档案（全量扫描完立即 Close，遵守单连接安全规范）。
func (s *Store) ListProfilesWithBirthday() ([]UserProfile, error) {
	rows, err := s.db.Query(
		`SELECT profile_key, user_id, scope, primary_name, aliases_json, birthday, interaction_count, last_seen
		 FROM user_profiles WHERE TRIM(birthday) != ''
		 ORDER BY interaction_count DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserProfile
	for rows.Next() {
		var p UserProfile
		var aliasesRaw string
		if err := rows.Scan(&p.ProfileKey, &p.UserID, &p.Scope, &p.PrimaryName, &aliasesRaw, &p.Birthday, &p.InteractionCount, &p.LastSeen); err == nil {
			_ = json.Unmarshal([]byte(aliasesRaw), &p.Aliases)
			out = append(out, p)
		}
	}
	return out, nil
}
