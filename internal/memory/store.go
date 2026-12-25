package memory

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	_ "modernc.org/sqlite"

	chatctx "AstrumYouye/internal/context"
	"AstrumYouye/internal/embed"
)

// DiaryRecord 表示一条长期回忆日记。
type DiaryRecord struct {
	ID          string    `json:"id"`
	Scope       string    `json:"scope"`
	Content     string    `json:"content"`
	SummaryTime string    `json:"summary_time"`
	CreatedAt   int64     `json:"created_at,omitempty"`
	Score       float64   `json:"score,omitempty"`
	Embedding   []float32 `json:"-"`
}

// PersonaImage 表示一条归档在群友档案里的自设/人设参考图（图生图联动）。
type PersonaImage struct {
	ID      string `json:"id"`
	Path    string `json:"path"`
	Note    string `json:"note"`
	AddedAt string `json:"added_at"`
	SHA256  string `json:"sha256,omitempty"`
}

// UserProfile 表示群友长期档案。
type UserProfile struct {
	ProfileKey       string         `json:"profile_key"`
	UserID           string         `json:"user_id"`
	Scope            string         `json:"scope"`
	PrimaryName      string         `json:"primary_name"`
	Aliases          []string       `json:"aliases"`
	Birthday         string         `json:"birthday"`
	Preferences      []string       `json:"preferences"`
	Dislikes         []string       `json:"dislikes"`
	Habits           []string       `json:"habits"`
	Traits           []string       `json:"traits"`
	Facts            []string       `json:"facts"`
	Notes            []string       `json:"notes"`
	PersonaImages    []PersonaImage `json:"persona_images"`
	InteractionCount int            `json:"interaction_count"`
	LastSeen         string         `json:"last_seen"`
}

// JargonRecord 表示一条分群隔离的黑话记录。
type JargonRecord struct {
	ID         int64    `json:"id"`
	ChatID     string   `json:"chat_id"`
	NormKey    string   `json:"norm_key"`
	Content    string   `json:"content"`
	Meaning    string   `json:"meaning"`
	Evidence   []string `json:"evidence,omitempty"`
	Count      int      `json:"count"`
	IsJargon   *bool    `json:"is_jargon"`
	Enabled    bool     `json:"enabled"`
	Locked     bool     `json:"locked"`
	LastUsedAt float64  `json:"last_used_at"`
}

// StickerRecord 表示 SQLite 中一条带向量与热度的表情包记录。
type StickerRecord struct {
	ID          string    `json:"id"`
	Path        string    `json:"path"`
	Emotion     string    `json:"emotion"`
	Description string    `json:"description"`
	Tags        []string  `json:"tags"`
	Scenarios   []string  `json:"scenarios"`
	Heat        float64   `json:"heat"`
	Source      string    `json:"source"`
	Embedding   []float32 `json:"-"`
}

// Store 是单文件 SQLite（WAL + FTS5 + 向量混合检索）统一存储引擎。
type Store struct {
	db           *sql.DB
	embedder     embed.Embedder
	mu           sync.RWMutex
	stopwords    map[string]bool
	recentRecall map[string][]DiaryRecord
}

var defaultStopwords = []string{
	"没有", "才没有", "不是", "真的", "根本", "其实", "就是", "什么", "怎么", "这个", "那个",
	"一下", "一点", "觉得", "应该", "可以", "可能", "还是", "但是", "然后", "因为", "所以",
	"现在", "刚才", "已经", "如果", "虽然", "人家", "自己", "大家", "主人", "哥哥", "幽夜",
}

func Open(dbPath string, emb embed.Embedder, extraStopwords ...string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, err
	}
	if emb == nil {
		emb = embed.NewHashedNgramEmbedder(256)
	}
	dsn := dbPath + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite 单连接最稳，杜绝 SQLITE_BUSY 写竞争
	s := &Store{
		db:           db,
		embedder:     emb,
		stopwords:    map[string]bool{},
		recentRecall: map[string][]DiaryRecord{},
	}
	for _, w := range defaultStopwords {
		s.stopwords[strings.ToLower(w)] = true
	}
	for _, w := range extraStopwords {
		if w = strings.TrimSpace(w); w != "" {
			s.stopwords[strings.ToLower(w)] = true
		}
	}
	if err := s.initSchema(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	if s.embedder != nil {
		s.embedder.Unload()
	}
	return s.db.Close()
}

func (s *Store) DB() *sql.DB                { return s.db }
func (s *Store) Embedder() embed.Embedder   { return s.embedder }

func (s *Store) initSchema() error {
	ddl := `
CREATE TABLE IF NOT EXISTS chat_history (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	chat_id TEXT NOT NULL,
	role TEXT NOT NULL,
	content TEXT NOT NULL,
	msg_time TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_chat_history_chat ON chat_history(chat_id, id);

CREATE TABLE IF NOT EXISTS diaries (
	id TEXT PRIMARY KEY,
	scope TEXT NOT NULL DEFAULT 'global',
	content TEXT NOT NULL,
	summary_time TEXT NOT NULL DEFAULT '',
	embedding BLOB,
	embed_dim INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_diaries_scope ON diaries(scope, created_at DESC);

CREATE TABLE IF NOT EXISTS user_profiles (
	profile_key TEXT PRIMARY KEY,
	user_id TEXT NOT NULL,
	scope TEXT NOT NULL,
	primary_name TEXT NOT NULL DEFAULT '',
	aliases_json TEXT NOT NULL DEFAULT '[]',
	birthday TEXT NOT NULL DEFAULT '',
	preferences_json TEXT NOT NULL DEFAULT '[]',
	dislikes_json TEXT NOT NULL DEFAULT '[]',
	habits_json TEXT NOT NULL DEFAULT '[]',
	traits_json TEXT NOT NULL DEFAULT '[]',
	facts_json TEXT NOT NULL DEFAULT '[]',
	notes_json TEXT NOT NULL DEFAULT '[]',
	persona_images_json TEXT NOT NULL DEFAULT '[]',
	interaction_count INTEGER NOT NULL DEFAULT 0,
	last_seen TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_profiles_user ON user_profiles(user_id);

CREATE TABLE IF NOT EXISTS jargon (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	chat_id TEXT NOT NULL,
	norm_key TEXT NOT NULL,
	content TEXT NOT NULL,
	meaning TEXT NOT NULL DEFAULT '',
	evidence_json TEXT NOT NULL DEFAULT '[]',
	count INTEGER NOT NULL DEFAULT 0,
	is_jargon INTEGER,
	enabled INTEGER NOT NULL DEFAULT 1,
	locked INTEGER NOT NULL DEFAULT 0,
	last_used_at REAL NOT NULL DEFAULT 0,
	UNIQUE(chat_id, norm_key)
);
CREATE INDEX IF NOT EXISTS idx_jargon_chat ON jargon(chat_id, is_jargon, enabled);

CREATE TABLE IF NOT EXISTS stickers (
	id TEXT PRIMARY KEY,
	path TEXT NOT NULL,
	emotion TEXT NOT NULL DEFAULT '中性',
	description TEXT NOT NULL DEFAULT '',
	tags_json TEXT NOT NULL DEFAULT '[]',
	scenarios_json TEXT NOT NULL DEFAULT '[]',
	heat REAL NOT NULL DEFAULT 0,
	embedding BLOB,
	embed_dim INTEGER NOT NULL DEFAULT 0,
	source TEXT NOT NULL DEFAULT 'sqlite',
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_stickers_emotion ON stickers(emotion);

CREATE TABLE IF NOT EXISTS notebook (
	scope TEXT PRIMARY KEY,
	content TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS group_state (
	chat_id TEXT PRIMARY KEY,
	active INTEGER NOT NULL DEFAULT 1,
	updated_at TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS reminders (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	chat_id TEXT NOT NULL,
	mode TEXT NOT NULL,
	message TEXT NOT NULL,
	due_at INTEGER NOT NULL,
	repeat_rule TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'pending',
	created_at INTEGER NOT NULL,
	last_fired_at INTEGER NOT NULL DEFAULT 0,
	creator_user_id INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_reminders_due ON reminders(status, due_at);

CREATE TABLE IF NOT EXISTS companion_kv (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL DEFAULT ''
);
`
	if _, err := s.db.Exec(ddl); err != nil {
		return err
	}
	// 幂等兼容老库：自动补齐 jargon.evidence_json、user_profiles.persona_images_json、chat_history.attachments_json / archived 与 reminders.creator_user_id 列，绝不丢失已有数据
	_, _ = s.db.Exec(`ALTER TABLE jargon ADD COLUMN evidence_json TEXT NOT NULL DEFAULT '[]'`)
	_, _ = s.db.Exec(`ALTER TABLE user_profiles ADD COLUMN persona_images_json TEXT NOT NULL DEFAULT '[]'`)
	_, _ = s.db.Exec(`ALTER TABLE chat_history ADD COLUMN attachments_json TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE reminders ADD COLUMN creator_user_id INTEGER NOT NULL DEFAULT 0`)
	if !s.tableHasColumn("reminders", "creator_user_id") {
		return fmt.Errorf("reminders table migration failed: missing creator_user_id column")
	}
	if _, aerr := s.db.Exec(`ALTER TABLE chat_history ADD COLUMN archived INTEGER NOT NULL DEFAULT 0`); aerr == nil {
		// 首次迁移老库时把 1 小时前的陈旧历史标记为已归档，避免把几周前写过日记的记录重复总结一遍
		cutoff := time.Now().Add(-1 * time.Hour).Unix()
		_, _ = s.db.Exec(`UPDATE chat_history SET archived = 1 WHERE created_at > 0 AND created_at < ?`, cutoff)
	}
	return nil
}

func (s *Store) tableHasColumn(table, column string) bool {
	rows, err := s.db.Query(fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk) == nil && strings.EqualFold(name, column) {
			return true
		}
	}
	return false
}

// --- 统计信息（供控制台大盘展示） ---

type Stats struct {
	Chats    int `json:"chats"`
	Messages int `json:"messages"`
	Diaries  int `json:"diaries"`
	Profiles int `json:"profiles"`
	Jargon   int `json:"jargon"`
	Stickers int `json:"stickers"`
}

func (s *Store) Stats() Stats {
	var st Stats
	_ = s.db.QueryRow(`SELECT COUNT(DISTINCT chat_id), COUNT(*) FROM chat_history`).Scan(&st.Chats, &st.Messages)
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM diaries`).Scan(&st.Diaries)
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM user_profiles`).Scan(&st.Profiles)
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM jargon WHERE is_jargon = 1 AND enabled = 1`).Scan(&st.Jargon)
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM stickers`).Scan(&st.Stickers)
	return st
}

// --- 聊天历史 ---

func (s *Store) AppendHistory(chatID string, entries ...chatctx.HistoryEntry) error {
	if len(entries) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		log.Printf("[Memory] 开启对话历史事务失败 (chat=%s count=%d): %v", chatID, len(entries), err)
		return err
	}
	stmt, err := tx.Prepare(`INSERT INTO chat_history(chat_id, role, content, msg_time, created_at, attachments_json, archived) VALUES(?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		_ = tx.Rollback()
		log.Printf("[Memory] 预编译对话历史语句失败 (chat=%s count=%d): %v", chatID, len(entries), err)
		return err
	}
	defer stmt.Close()
	now := time.Now().Unix()
	for _, e := range entries {
		attJSON := ""
		if len(e.ImageAttachments) > 0 {
			if b, merr := json.Marshal(e.ImageAttachments); merr == nil {
				attJSON = string(b)
			}
		}
		arch := 0
		if e.DiaryArchived {
			arch = 1
		}
		if _, err := stmt.Exec(chatID, e.Role, e.Content, e.Time, now, attJSON, arch); err != nil {
			_ = tx.Rollback()
			log.Printf("[Memory] 写入对话历史失败 (chat=%s role=%s): %v", chatID, e.Role, err)
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		log.Printf("[Memory] 提交对话历史事务失败 (chat=%s count=%d): %v", chatID, len(entries), err)
		return err
	}
	return nil
}

func (s *Store) GetHistory(chatID string, limit int) ([]chatctx.HistoryEntry, error) {
	if limit <= 0 {
		limit = 60
	}
	rows, err := s.db.Query(`
		SELECT role, content, msg_time, attachments_json, archived FROM (
			SELECT id, role, content, msg_time, attachments_json, archived FROM chat_history
			WHERE chat_id = ?
			ORDER BY id DESC LIMIT ?
		) ORDER BY id ASC
	`, chatID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []chatctx.HistoryEntry
	for rows.Next() {
		var e chatctx.HistoryEntry
		var attJSON string
		var arch int
		if err := rows.Scan(&e.Role, &e.Content, &e.Time, &attJSON, &arch); err == nil {
			if attJSON != "" && attJSON != "[]" {
				_ = json.Unmarshal([]byte(attJSON), &e.ImageAttachments)
			}
			e.DiaryArchived = arch != 0
			out = append(out, e)
		}
	}
	return out, nil
}

// UnarchivedDialogueCount 统计某会话尚未写进日记的真实 user/assistant 对话条数（重启不丢）。
func (s *Store) UnarchivedDialogueCount(chatID string) int {
	var n int
	_ = s.db.QueryRow(`
		SELECT COUNT(*) FROM chat_history
		WHERE chat_id = ? AND archived = 0 AND role IN ('user', 'assistant')
	`, chatID).Scan(&n)
	return n
}

// GetUnarchivedDialogueBatch 按时间顺序读取最早一批待归档对话及其数据库 ID 列表，防止积压超窗时跳号丢失旧消息。
func (s *Store) GetUnarchivedDialogueBatch(chatID string, limit int) ([]chatctx.HistoryEntry, []int64, error) {
	if limit <= 0 {
		limit = 60
	}
	rows, err := s.db.Query(`
		SELECT id, role, content, msg_time FROM chat_history
		WHERE chat_id = ? AND archived = 0 AND role IN ('user', 'assistant')
		ORDER BY id ASC LIMIT ?
	`, chatID, limit)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out []chatctx.HistoryEntry
	var ids []int64
	for rows.Next() {
		var id int64
		var e chatctx.HistoryEntry
		if rows.Scan(&id, &e.Role, &e.Content, &e.Time) == nil {
			out = append(out, e)
			ids = append(ids, id)
		}
	}
	return out, ids, nil
}

// MarkHistoryArchivedIDs 仅将已汇总成日记的那批消息 ID 标记为已归档。
func (s *Store) MarkHistoryArchivedIDs(ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	q := fmt.Sprintf(`UPDATE chat_history SET archived = 1 WHERE id IN (%s)`, strings.Join(placeholders, ","))
	_, err := s.db.Exec(q, args...)
	return err
}

// GetUnarchivedDialogue 保留兼容旧调用方（返回待归档列表及最大 ID）。
func (s *Store) GetUnarchivedDialogue(chatID string, limit int) ([]chatctx.HistoryEntry, int64, error) {
	out, ids, err := s.GetUnarchivedDialogueBatch(chatID, limit)
	var maxID int64
	for _, id := range ids {
		if id > maxID {
			maxID = id
		}
	}
	return out, maxID, err
}

// MarkHistoryArchived 将指定会话 upToID（含）之前的消息标记为已归档，杜绝重复写日记。
func (s *Store) MarkHistoryArchived(chatID string, upToID int64) error {
	if chatID == "" || upToID <= 0 {
		return nil
	}
	_, err := s.db.Exec(`UPDATE chat_history SET archived = 1 WHERE chat_id = ? AND id <= ?`, chatID, upToID)
	return err
}

// MergeRecentRecall 1:1 复刻 Python session_pipeline._merge_recent_recall：
// 把本会话最近两轮的 top-1 召回日记去重回带，防止群友下句换代词（「那后来呢」「刚才那个」）时丢失记忆。
func (s *Store) MergeRecentRecall(chatID string, fresh []DiaryRecord, capN int) []DiaryRecord {
	if chatID == "" {
		return fresh
	}
	if capN <= 0 {
		capN = 5
	}
	recKey := func(d DiaryRecord) string {
		if d.ID != "" {
			return d.ID
		}
		return d.SummaryTime + "::" + d.Content
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	hist := append([]DiaryRecord(nil), s.recentRecall[chatID]...)

	seen := map[string]bool{}
	var carried []DiaryRecord
	for i := len(hist) - 1; i >= 0; i-- {
		k := recKey(hist[i])
		if !seen[k] {
			seen[k] = true
			carried = append(carried, hist[i])
		}
	}

	var picked []DiaryRecord
	for _, d := range fresh {
		if len(picked)+len(carried) >= capN {
			break
		}
		k := recKey(d)
		if !seen[k] {
			seen[k] = true
			picked = append(picked, d)
		}
	}

	if len(fresh) > 0 {
		hist = append(hist, fresh[0])
		if len(hist) > 2 {
			hist = hist[len(hist)-2:]
		}
		s.recentRecall[chatID] = hist
	}
	return append(picked, carried...)
}

func (s *Store) ListAllChats(perChatLimit int) map[string][]chatctx.HistoryEntry {
	out := map[string][]chatctx.HistoryEntry{}
	rows, err := s.db.Query(`SELECT DISTINCT chat_id FROM chat_history ORDER BY chat_id`)
	if err != nil {
		return out
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if hist, err := s.GetHistory(id, perChatLimit); err == nil {
			out[id] = hist
		}
	}
	return out
}

func (s *Store) ClearHistory(chatID string) error {
	_, err := s.db.Exec(`DELETE FROM chat_history WHERE chat_id = ?`, chatID)
	return err
}

// --- 日记存储与混合检索（向量余弦 + 中文双字词法 + 停用词过滤） ---

func (s *Store) UpsertDiary(d DiaryRecord) error {
	if strings.TrimSpace(d.Content) == "" {
		return nil
	}
	if d.ID == "" {
		d.ID = fmt.Sprintf("diary_%d", time.Now().UnixNano())
	}
	if d.Scope == "" {
		d.Scope = "global"
	}
	var vecBytes []byte
	var dim int
	if len(d.Embedding) > 0 {
		vecBytes = embed.EncodeVec(d.Embedding)
		dim = len(d.Embedding)
	} else if s.embedder != nil {
		if vec, err := s.embedder.Embed(d.Content); err == nil && len(vec) > 0 {
			vecBytes = embed.EncodeVec(vec)
			dim = len(vec)
		}
	}
	created := d.CreatedAt
	if created <= 0 {
		created = time.Now().Unix()
	}
	_, err := s.db.Exec(`
		INSERT INTO diaries(id, scope, content, summary_time, embedding, embed_dim, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			scope=excluded.scope, content=excluded.content, summary_time=excluded.summary_time,
			embedding=excluded.embedding, embed_dim=excluded.embed_dim, created_at=excluded.created_at
	`, d.ID, d.Scope, d.Content, d.SummaryTime, vecBytes, dim, created)
	return err
}

// CommitDiaryAndArchive 在单个 SQLite 事务内原子写入日记并标记对应历史已归档，
// 防止写完日记后归档失败或进程中断导致下次重复总结同一批历史。
func (s *Store) CommitDiaryAndArchive(d DiaryRecord, histIDs []int64) error {
	if strings.TrimSpace(d.Content) == "" {
		return fmt.Errorf("diary content is empty")
	}
	if d.ID == "" {
		d.ID = fmt.Sprintf("diary_%d", time.Now().UnixNano())
	}
	if d.Scope == "" {
		d.Scope = "global"
	}
	// 先在事务外计算向量，避免长时间持有 SQLite 写锁
	var vecBytes []byte
	var dim int
	if len(d.Embedding) > 0 {
		vecBytes = embed.EncodeVec(d.Embedding)
		dim = len(d.Embedding)
	} else if s.embedder != nil {
		if vec, err := s.embedder.Embed(d.Content); err == nil && len(vec) > 0 {
			vecBytes = embed.EncodeVec(vec)
			dim = len(vec)
		}
	}
	created := d.CreatedAt
	if created <= 0 {
		created = time.Now().Unix()
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`
		INSERT INTO diaries(id, scope, content, summary_time, embedding, embed_dim, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			scope=excluded.scope, content=excluded.content, summary_time=excluded.summary_time,
			embedding=excluded.embedding, embed_dim=excluded.embed_dim, created_at=excluded.created_at
	`, d.ID, d.Scope, d.Content, d.SummaryTime, vecBytes, dim, created); err != nil {
		_ = tx.Rollback()
		return err
	}
	if len(histIDs) > 0 {
		placeholders := make([]string, len(histIDs))
		args := make([]any, len(histIDs))
		for i, id := range histIDs {
			placeholders[i] = "?"
			args[i] = id
		}
		q := fmt.Sprintf(`UPDATE chat_history SET archived = 1 WHERE id IN (%s)`, strings.Join(placeholders, ","))
		if _, err := tx.Exec(q, args...); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) ListDiaries(scope, keyword string, limit int) ([]DiaryRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	var args []any
	var where []string
	if scope != "" && scope != "all" {
		where = append(where, "scope = ?")
		args = append(args, scope)
	}
	if kw := strings.TrimSpace(keyword); kw != "" {
		where = append(where, "content LIKE ?")
		args = append(args, "%"+kw+"%")
	}
	q := `SELECT id, scope, content, summary_time FROM diaries`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY created_at DESC, summary_time DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DiaryRecord
	for rows.Next() {
		var d DiaryRecord
		if rows.Scan(&d.ID, &d.Scope, &d.Content, &d.SummaryTime) == nil {
			out = append(out, d)
		}
	}
	return out, nil
}

func (s *Store) extractTerms(text string) []string {
	var clean []rune
	for _, r := range strings.ToLower(text) {
		if unicode.Is(unicode.Han, r) || unicode.IsLetter(r) || unicode.IsDigit(r) {
			clean = append(clean, r)
		} else {
			clean = append(clean, ' ')
		}
	}
	seen := map[string]bool{}
	var terms []string
	for _, seg := range strings.Fields(string(clean)) {
		rs := []rune(seg)
		if len(rs) < 2 {
			continue
		}
		if !s.stopwords[seg] && !seen[seg] {
			seen[seg] = true
			terms = append(terms, seg)
		}
		// 对长中文串提取 2-gram，提升无分词器下的精确匹配度
		if len(rs) > 2 {
			for i := 0; i < len(rs)-1; i++ {
				if unicode.Is(unicode.Han, rs[i]) && unicode.Is(unicode.Han, rs[i+1]) {
					bg := string(rs[i : i+2])
					if !s.stopwords[bg] && !seen[bg] {
						seen[bg] = true
						terms = append(terms, bg)
					}
				}
			}
		}
	}
	return terms
}

// resolveTemporalDates 识别「昨天/前天/今天/最近」等时间回忆问法，返回目标日期前缀列表与是否按最新时间召回。
func resolveTemporalDates(query string, now time.Time) (datePrefixes []string, wantRecent bool) {
	if strings.Contains(query, "昨天") || strings.Contains(query, "昨日") || strings.Contains(query, "昨晚") {
		y := now.AddDate(0, 0, -1)
		datePrefixes = append(datePrefixes, y.Format("2006-01-02"), y.Format("2006年01月02日"))
	}
	if strings.Contains(query, "前天") {
		d := now.AddDate(0, 0, -2)
		datePrefixes = append(datePrefixes, d.Format("2006-01-02"), d.Format("2006年01月02日"))
	}
	if strings.Contains(query, "今天") || strings.Contains(query, "今晚") || strings.Contains(query, "刚才") {
		datePrefixes = append(datePrefixes, now.Format("2006-01-02"), now.Format("2006年01月02日"))
	}
	if len(datePrefixes) > 0 {
		return datePrefixes, true
	}
	for _, kw := range []string{"最近", "这几天", "上次", "干什么了", "干嘛了", "做了什么", "聊了什么", "还记得"} {
		if strings.Contains(query, kw) {
			return nil, true
		}
	}
	return nil, false
}

// SearchDiaries 执行「时间日期直达 + 本地向量余弦 + 中文双字词法」混合检索，严格按 allowedScopes 隔离：
// - 群聊：仅 ["group:<chatID>"]，绝不串隔壁群或主人私密档案；
// - 主人私聊 / 沙盒（默认 shared_scope=false）：仅 ["private:<MasterQQ>", "shared", "default"]，绝不串隔壁群日记；
// - 普通私聊：仅 ["private:<userID>"]；
// - 仅当显式传入 allowAll=true（例如 config.yaml 开启 diary.shared_scope 或 WebUI 全局检索）时才跨全库检索。
func (s *Store) SearchDiaries(allowedScopes []string, query string, topK int, allowAll bool) ([]DiaryRecord, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}
	if topK <= 0 {
		topK = 5
	}
	now := time.Now()
	datePrefixes, wantRecent := resolveTemporalDates(query, now)

	// 先完成词法分词与查询向量编码，再打开 SQLite 游标，避免耗时推理占用单连接池
	terms := s.extractTerms(query)
	var qVec []float32
	if s.embedder != nil {
		qVec, _ = s.embedder.Embed(query)
	}

	var rows *sql.Rows
	var err error
	if allowAll {
		rows, err = s.db.Query(`SELECT id, scope, content, summary_time, created_at, embedding, embed_dim FROM diaries ORDER BY created_at DESC, summary_time DESC`)
	} else {
		if len(allowedScopes) == 0 {
			return nil, nil
		}
		placeholders := make([]string, len(allowedScopes))
		args := make([]any, len(allowedScopes))
		for i, sc := range allowedScopes {
			placeholders[i] = "?"
			args[i] = sc
		}
		q := fmt.Sprintf(`SELECT id, scope, content, summary_time, created_at, embedding, embed_dim FROM diaries WHERE scope IN (%s) ORDER BY created_at DESC, summary_time DESC`, strings.Join(placeholders, ","))
		rows, err = s.db.Query(q, args...)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// 1. 若命中明确日期（如“昨天”-> 2026-12-06），优先直达该日记忆，不再因无主题词漏检
	var dateHits []DiaryRecord
	var recentPool []DiaryRecord

	var scored []DiaryRecord
	for rows.Next() {
		var d DiaryRecord
		var blob []byte
		var dim int
		if rows.Scan(&d.ID, &d.Scope, &d.Content, &d.SummaryTime, &d.CreatedAt, &blob, &dim) != nil {
			continue
		}
		if len(recentPool) < topK {
			cp := d
			cp.Score = 0.55
			recentPool = append(recentPool, cp)
		}
		var vecScore float64
		if len(qVec) > 0 && dim == len(qVec) && len(blob) == dim*4 {
			vecScore = float64(embed.Cosine(qVec, embed.DecodeVec(blob)))
		}

		var lexScore float64
		if len(terms) > 0 {
			low := strings.ToLower(d.Content)
			hits := 0
			for _, t := range terms {
				if strings.Contains(low, t) {
					hits++
				}
			}
			lexScore = float64(hits) / float64(len(terms))
		}

		if len(datePrefixes) > 0 {
			matchedDate := false
			for _, pfx := range datePrefixes {
				if strings.Contains(d.SummaryTime, pfx) || strings.Contains(d.Content, pfx) {
					matchedDate = true
					break
				}
			}
			if matchedDate {
				d.Score = 0.65 + vecScore*0.20 + lexScore*0.15
				dateHits = append(dateHits, d)
				continue
			}
		}

		score := vecScore*0.65 + lexScore*0.35
		if score < 0.18 {
			continue
		}
		d.Score = score
		scored = append(scored, d)
	}
	if len(dateHits) > 0 {
		sort.Slice(dateHits, func(i, j int) bool { return dateHits[i].Score > dateHits[j].Score })
		if len(dateHits) > topK {
			dateHits = dateHits[:topK]
		}
		return dateHits, nil
	}
	sort.Slice(scored, func(i, j int) bool { return scored[i].Score > scored[j].Score })
	if len(scored) > topK {
		scored = scored[:topK]
	}
	if len(scored) == 0 && wantRecent && len(recentPool) > 0 {
		return recentPool, nil
	}
	return scored, nil
}

// ComputeTopicInterest 专供群聊决策引擎计算纯话题兴趣度（0.0~0.65）：
// - 彻底剔除 dateHits（如「时间/今天/最近」）的人为 0.65 保底分与 recentPool 兜底；
// - 针对 bge-small-zh-v1.5 中文余弦天生偏高（无关句也有 0.55~0.68）做基线扣减与重映射，
//   并取 Top-5 均值（对齐原版 session_pipeline），让话题激素回归原版舒适区间（15~45），
//   不再因普通闲聊或纯其他 Bot 独白把激素顶爆到 80+ 导致话痨插话。
func (s *Store) ComputeTopicInterest(scope, query string) float64 {
	query = strings.TrimSpace(query)
	if scope == "" || query == "" {
		return 0
	}
	rows, err := s.db.Query(
		`SELECT content, embedding, embed_dim FROM diaries WHERE scope = ? ORDER BY created_at DESC LIMIT 400`,
		scope,
	)
	if err != nil {
		return 0
	}
	defer rows.Close()

	terms := s.extractTerms(query)
	var qVec []float32
	vecFloor := 0.15
	vecSpan := 0.70
	if s.embedder != nil {
		qVec, _ = s.embedder.Embed(query)
		if strings.Contains(strings.ToLower(s.embedder.Name()), "bge") {
			vecFloor = 0.60
			vecSpan = 0.32
		}
	}

	var scores []float64
	for rows.Next() {
		var content string
		var blob []byte
		var dim int
		if rows.Scan(&content, &blob, &dim) != nil {
			continue
		}
		var calVec float64
		if len(qVec) > 0 && dim == len(qVec) && len(blob) == dim*4 {
			rawCos := float64(embed.Cosine(qVec, embed.DecodeVec(blob)))
			if rawCos > vecFloor {
				calVec = (rawCos - vecFloor) / vecSpan
				if calVec > 1.0 {
					calVec = 1.0
				}
			}
		}
		var lexScore float64
		if len(terms) > 0 {
			low := strings.ToLower(content)
			hits := 0
			for _, t := range terms {
				if strings.Contains(low, t) {
					hits++
				}
			}
			lexScore = float64(hits) / float64(len(terms))
		}
		rel := calVec*0.65 + lexScore*0.35
		if rel > 0.05 {
			scores = append(scores, rel)
		}
	}
	if len(scores) == 0 {
		return 0
	}
	sort.Slice(scores, func(i, j int) bool { return scores[i] > scores[j] })
	n := len(scores)
	if n > 5 {
		n = 5
	}
	var sum float64
	for i := 0; i < n; i++ {
		sum += scores[i]
	}
	avg := sum / float64(n)
	if avg > 0.65 {
		avg = 0.65
	}
	return avg
}

// --- 群友画像 ---

func (s *Store) UpsertProfile(p UserProfile) error {
	if p.ProfileKey == "" {
		p.ProfileKey = p.Scope + ":" + p.UserID
	}
	j := func(v []string) string {
		if v == nil {
			return "[]"
		}
		b, _ := json.Marshal(v)
		return string(b)
	}
	pj := "[]"
	if len(p.PersonaImages) > 0 {
		if b, err := json.Marshal(p.PersonaImages); err == nil {
			pj = string(b)
		}
	}
	_, err := s.db.Exec(`
		INSERT INTO user_profiles(
			profile_key, user_id, scope, primary_name, aliases_json, birthday,
			preferences_json, dislikes_json, habits_json, traits_json, facts_json, notes_json, persona_images_json,
			interaction_count, last_seen, updated_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(profile_key) DO UPDATE SET
			primary_name=excluded.primary_name, aliases_json=excluded.aliases_json,
			birthday=excluded.birthday, preferences_json=excluded.preferences_json,
			dislikes_json=excluded.dislikes_json, habits_json=excluded.habits_json,
			traits_json=excluded.traits_json, facts_json=excluded.facts_json,
			notes_json=excluded.notes_json, persona_images_json=excluded.persona_images_json,
			interaction_count=excluded.interaction_count,
			last_seen=excluded.last_seen, updated_at=excluded.updated_at
	`, p.ProfileKey, p.UserID, p.Scope, p.PrimaryName, j(p.Aliases), p.Birthday,
		j(p.Preferences), j(p.Dislikes), j(p.Habits), j(p.Traits), j(p.Facts), j(p.Notes), pj,
		p.InteractionCount, p.LastSeen, time.Now().Format("2006-01-02 15:04:05"))
	return err
}

func (s *Store) ListProfiles(scope string, limit int) ([]UserProfile, error) {
	if limit <= 0 {
		limit = 50
	}
	var rows *sql.Rows
	var err error
	if scope != "" && scope != "all" {
		rows, err = s.db.Query(`SELECT profile_key, user_id, scope, primary_name, aliases_json, birthday, preferences_json, dislikes_json, habits_json, traits_json, facts_json, notes_json, persona_images_json, interaction_count, last_seen FROM user_profiles WHERE scope = ? ORDER BY interaction_count DESC LIMIT ?`, scope, limit)
	} else {
		rows, err = s.db.Query(`SELECT profile_key, user_id, scope, primary_name, aliases_json, birthday, preferences_json, dislikes_json, habits_json, traits_json, facts_json, notes_json, persona_images_json, interaction_count, last_seen FROM user_profiles ORDER BY interaction_count DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanProfiles(rows), nil
}

func scanProfiles(rows *sql.Rows) []UserProfile {
	var out []UserProfile
	for rows.Next() {
		var p UserProfile
		var al, pr, di, ha, tr, fa, no, pi string
		if rows.Scan(&p.ProfileKey, &p.UserID, &p.Scope, &p.PrimaryName, &al, &p.Birthday, &pr, &di, &ha, &tr, &fa, &no, &pi, &p.InteractionCount, &p.LastSeen) != nil {
			continue
		}
		_ = json.Unmarshal([]byte(al), &p.Aliases)
		_ = json.Unmarshal([]byte(pr), &p.Preferences)
		_ = json.Unmarshal([]byte(di), &p.Dislikes)
		_ = json.Unmarshal([]byte(ha), &p.Habits)
		_ = json.Unmarshal([]byte(tr), &p.Traits)
		_ = json.Unmarshal([]byte(fa), &p.Facts)
		_ = json.Unmarshal([]byte(no), &p.Notes)
		_ = json.Unmarshal([]byte(pi), &p.PersonaImages)
		out = append(out, p)
	}
	return out
}

// FindProfile 按 scope + userID 查找已有档案（兼容历史 `:` 或 `::` key）；若 scope 为空则返回互动最多的那条。
func (s *Store) FindProfile(scope, userID string) (*UserProfile, bool) {
	uid := strings.TrimSpace(userID)
	sc := strings.TrimSpace(scope)
	if uid == "" {
		return nil, false
	}
	var rows *sql.Rows
	var err error
	if sc != "" {
		rows, err = s.db.Query(`
			SELECT profile_key, user_id, scope, primary_name, aliases_json, birthday,
				preferences_json, dislikes_json, habits_json, traits_json, facts_json, notes_json, persona_images_json,
				interaction_count, last_seen
			FROM user_profiles WHERE scope = ? AND user_id = ? LIMIT 1
		`, sc, uid)
	} else {
		rows, err = s.db.Query(`
			SELECT profile_key, user_id, scope, primary_name, aliases_json, birthday,
				preferences_json, dislikes_json, habits_json, traits_json, facts_json, notes_json, persona_images_json,
				interaction_count, last_seen
			FROM user_profiles WHERE user_id = ? ORDER BY interaction_count DESC LIMIT 1
		`, uid)
	}
	if err != nil {
		return nil, false
	}
	defer rows.Close()
	ps := scanProfiles(rows)
	if len(ps) == 0 {
		return nil, false
	}
	return &ps[0], true
}

// IsNumericQQ 判断 user_id 是否为有效的纯数字 QQ 号（至少 5 位数字）。
func IsNumericQQ(uid string) bool {
	s := strings.TrimSpace(uid)
	if len(s) < 5 || len(s) > 15 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// GroupMemberSeed 表示从 OneBot 群成员接口拉取的一名群成员基础身份信息。
type GroupMemberSeed struct {
	UserID   string `json:"user_id"`
	Nickname string `json:"nickname"`
	Card     string `json:"card"`
	Role     string `json:"role,omitempty"`
}

// DisplayName 返回该成员优先使用的群名片（无群名片时回退 QQ 昵称）。
func (m GroupMemberSeed) DisplayName() string {
	if c := strings.TrimSpace(m.Card); c != "" {
		return c
	}
	return strings.TrimSpace(m.Nickname)
}

// SyncGroupMembersResult 汇总一次群成员 QQ 同步写入档案的统计结果。
type SyncGroupMembersResult struct {
	Scope        string   `json:"scope"`
	TotalMembers int      `json:"total_members"`
	MatchedCount int      `json:"matched_count"`
	UpdatedCount int      `json:"updated_count"`
	CreatedCount int      `json:"created_count"`
	Details      []string `json:"details,omitempty"`
	Unmatched    []string `json:"unmatched,omitempty"`
}

func mergeUniqueStrings(lists ...[]string) []string {
	seen := map[string]bool{}
	out := make([]string, 0)
	for _, list := range lists {
		for _, item := range list {
			s := strings.TrimSpace(item)
			if s == "" {
				continue
			}
			key := strings.ToLower(s)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, s)
		}
	}
	return out
}

func mergePersonaImages(lists ...[]PersonaImage) []PersonaImage {
	seen := map[string]bool{}
	out := make([]PersonaImage, 0)
	for _, list := range lists {
		for _, img := range list {
			key := strings.TrimSpace(img.Path)
			if key == "" {
				key = strings.TrimSpace(img.ID)
			}
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, img)
		}
	}
	return out
}

func stripAliasPrefix(uid string) string {
	s := strings.TrimSpace(uid)
	for _, p := range []string{"alias:", "name:", "ALIAS:", "NAME:"} {
		if strings.HasPrefix(s, p) {
			return strings.TrimSpace(s[len(p):])
		}
	}
	if !IsNumericQQ(s) {
		return s
	}
	return ""
}

// MatchMemberByNames 在群成员列表中按候选昵称/别名查找唯一匹配的真实群成员。
// 优先精确匹配（忽略大小写），若无则仅在全群唯一命中时采用 >=2 字的包含匹配，防止重名误配。
func MatchMemberByNames(members []GroupMemberSeed, names ...string) (GroupMemberSeed, bool) {
	cands := make([]string, 0, len(names))
	seen := map[string]bool{}
	for _, raw := range names {
		s := strings.ToLower(strings.TrimSpace(raw))
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		cands = append(cands, s)
	}
	if len(cands) == 0 || len(members) == 0 {
		return GroupMemberSeed{}, false
	}

	// 1. 精确匹配 Card 或 Nickname
	var exact []GroupMemberSeed
	exactSeen := map[string]bool{}
	for _, m := range members {
		if !IsNumericQQ(m.UserID) {
			continue
		}
		card := strings.ToLower(strings.TrimSpace(m.Card))
		nick := strings.ToLower(strings.TrimSpace(m.Nickname))
		for _, c := range cands {
			if (card != "" && card == c) || (nick != "" && nick == c) {
				if !exactSeen[m.UserID] {
					exactSeen[m.UserID] = true
					exact = append(exact, m)
				}
				break
			}
		}
	}
	if len(exact) == 1 {
		return exact[0], true
	}

	// 2. 唯一包含匹配（要求关键词至少 2 个字符，且全群仅唯一 1 人命中）
	var partial []GroupMemberSeed
	partialSeen := map[string]bool{}
	for _, m := range members {
		if !IsNumericQQ(m.UserID) {
			continue
		}
		card := strings.ToLower(strings.TrimSpace(m.Card))
		nick := strings.ToLower(strings.TrimSpace(m.Nickname))
		for _, c := range cands {
			if len([]rune(c)) < 2 {
				continue
			}
			hit := (card != "" && (strings.Contains(card, c) || (len([]rune(card)) >= 2 && strings.Contains(c, card)))) ||
				(nick != "" && (strings.Contains(nick, c) || (len([]rune(nick)) >= 2 && strings.Contains(c, nick))))
			if hit {
				if !partialSeen[m.UserID] {
					partialSeen[m.UserID] = true
					partial = append(partial, m)
				}
				break
			}
		}
	}
	if len(partial) == 1 {
		return partial[0], true
	}
	return GroupMemberSeed{}, false
}

// MergeOrMigrateProfile 将 (srcScope, srcUserID) 无损迁移或合并到 (dstScope, dstUserID)。
// 若 override != nil（如 WebUI 编辑表单保存），以表单显式字段为主，同时保留目标已有的人设图与互动数；
// 若 override == nil（如绑定真实 QQ 或群成员同步），将源档案所有字段无损合并进目标档案并删除源旧行。
func (s *Store) MergeOrMigrateProfile(srcScope, srcUserID, dstScope, dstUserID string, override *UserProfile) (*UserProfile, bool, error) {
	srcScope = strings.TrimSpace(srcScope)
	srcUserID = strings.TrimSpace(srcUserID)
	dstScope = strings.TrimSpace(dstScope)
	dstUserID = strings.TrimSpace(dstUserID)
	if dstScope == "" {
		dstScope = srcScope
	}
	if dstScope == "" {
		dstScope = "global"
	}
	if dstUserID == "" {
		return nil, false, fmt.Errorf("目标 QQ 号不能为空")
	}

	var src *UserProfile
	if srcUserID != "" {
		if old, ok := s.FindProfile(srcScope, srcUserID); ok {
			src = old
		}
	}
	dst, dstExists := s.FindProfile(dstScope, dstUserID)
	sameKey := srcScope == dstScope && srcUserID == dstUserID

	var result UserProfile
	merged := false
	nowStr := time.Now().Format("2006-01-02 15:04")

	if override != nil {
		result = *override
		result.Scope = dstScope
		result.UserID = dstUserID
		if dstExists {
			result.ProfileKey = dst.ProfileKey
		} else if sameKey && src != nil {
			result.ProfileKey = src.ProfileKey
		} else {
			result.ProfileKey = dstScope + ":" + dstUserID
		}
		// 保留原档案与目标已有档案的自设参考图与互动计数，防止编辑改 QQ 号时丢图
		var srcImgs, dstImgs []PersonaImage
		var srcCount, dstCount int
		if src != nil {
			srcImgs = src.PersonaImages
			srcCount = src.InteractionCount
		}
		if dstExists && !sameKey {
			merged = true
			dstImgs = dst.PersonaImages
			dstCount = dst.InteractionCount
			if result.PrimaryName == "" {
				result.PrimaryName = dst.PrimaryName
			}
			if result.Birthday == "" {
				result.Birthday = dst.Birthday
			}
			result.Aliases = mergeUniqueStrings(result.Aliases, dst.Aliases)
			if dst.PrimaryName != "" && dst.PrimaryName != result.PrimaryName {
				result.Aliases = mergeUniqueStrings(result.Aliases, []string{dst.PrimaryName})
			}
			result.Preferences = mergeUniqueStrings(result.Preferences, dst.Preferences)
			result.Dislikes = mergeUniqueStrings(result.Dislikes, dst.Dislikes)
			result.Habits = mergeUniqueStrings(result.Habits, dst.Habits)
			result.Traits = mergeUniqueStrings(result.Traits, dst.Traits)
			result.Facts = mergeUniqueStrings(result.Facts, dst.Facts)
			result.Notes = mergeUniqueStrings(result.Notes, dst.Notes)
		} else if dstExists && sameKey {
			dstImgs = dst.PersonaImages
			dstCount = dst.InteractionCount
		}
		result.PersonaImages = mergePersonaImages(result.PersonaImages, srcImgs, dstImgs)
		if sameKey {
			if result.InteractionCount < srcCount {
				result.InteractionCount = srcCount
			}
			if result.InteractionCount < dstCount {
				result.InteractionCount = dstCount
			}
		} else {
			result.InteractionCount = srcCount + dstCount
		}
		if result.LastSeen == "" {
			result.LastSeen = nowStr
		}
	} else {
		if src == nil && !dstExists {
			return nil, false, fmt.Errorf("未找到源档案")
		}
		if dstExists && !sameKey {
			merged = true
			result = *dst
		} else if src != nil {
			result = *src
			result.ProfileKey = dstScope + ":" + dstUserID
			result.Scope = dstScope
			result.UserID = dstUserID
		}
		if src != nil && (!sameKey) {
			if result.PrimaryName == "" {
				result.PrimaryName = src.PrimaryName
			}
			var extraAliases []string
			if src.PrimaryName != "" && src.PrimaryName != result.PrimaryName {
				extraAliases = append(extraAliases, src.PrimaryName)
			}
			if rawAlias := stripAliasPrefix(src.UserID); rawAlias != "" && rawAlias != result.PrimaryName {
				extraAliases = append(extraAliases, rawAlias)
			}
			result.Aliases = mergeUniqueStrings(result.Aliases, src.Aliases, extraAliases)
			if result.Birthday == "" {
				result.Birthday = src.Birthday
			}
			result.Preferences = mergeUniqueStrings(result.Preferences, src.Preferences)
			result.Dislikes = mergeUniqueStrings(result.Dislikes, src.Dislikes)
			result.Habits = mergeUniqueStrings(result.Habits, src.Habits)
			result.Traits = mergeUniqueStrings(result.Traits, src.Traits)
			result.Facts = mergeUniqueStrings(result.Facts, src.Facts)
			result.Notes = mergeUniqueStrings(result.Notes, src.Notes)
			result.PersonaImages = mergePersonaImages(result.PersonaImages, src.PersonaImages)
			if dstExists {
				result.InteractionCount = dst.InteractionCount + src.InteractionCount
			} else {
				result.InteractionCount = src.InteractionCount
			}
			if src.LastSeen > result.LastSeen {
				result.LastSeen = src.LastSeen
			}
		}
		if result.LastSeen == "" {
			result.LastSeen = nowStr
		}
	}

	if err := s.UpsertProfile(result); err != nil {
		return nil, merged, err
	}
	if !sameKey && src != nil {
		_, _ = s.db.Exec(`DELETE FROM user_profiles WHERE profile_key = ?`, src.ProfileKey)
	}
	return &result, merged, nil
}

// SyncGroupMembersToProfiles 将从 OneBot 拉取的群成员列表同步到指定群的档案中：
// 1. 自动为已有非数字 QQ（alias:/name:/纯昵称）档案匹配真实 QQ 号并无损迁移合并；
// 2. 刷新已有数字 QQ 档案的最新群名片/昵称（旧昵称保留进别名）；
// 3. 当 createMissing=true 时，为群内尚未建档的成员写入带真实 QQ 号的基础档案。
func (s *Store) SyncGroupMembersToProfiles(groupID string, members []GroupMemberSeed, createMissing bool) (SyncGroupMembersResult, error) {
	gid := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(groupID), "group:"))
	scope := "group:" + gid
	res := SyncGroupMembersResult{Scope: scope, TotalMembers: len(members)}
	if gid == "" {
		return res, fmt.Errorf("缺少群号")
	}

	existing, err := s.ListProfiles(scope, 1000)
	if err != nil {
		return res, err
	}

	// Step 1: 尝试把所有非纯数字 user_id 的残缺档案匹配到真实 QQ 号并无损合并
	for _, p := range existing {
		if IsNumericQQ(p.UserID) {
			continue
		}
		names := append([]string{p.PrimaryName, stripAliasPrefix(p.UserID)}, p.Aliases...)
		m, ok := MatchMemberByNames(members, names...)
		if !ok {
			label := p.PrimaryName
			if label == "" {
				label = p.UserID
			}
			res.Unmatched = append(res.Unmatched, label)
			continue
		}
		migrated, merged, mErr := s.MergeOrMigrateProfile(scope, p.UserID, scope, m.UserID, nil)
		if mErr != nil {
			continue
		}
		// 顺手补齐群名片/昵称
		disp := m.DisplayName()
		nick := strings.TrimSpace(m.Nickname)
		needSave := false
		if migrated.PrimaryName == "" && disp != "" {
			migrated.PrimaryName = disp
			needSave = true
		}
		if disp != "" && disp != migrated.PrimaryName {
			migrated.Aliases = mergeUniqueStrings(migrated.Aliases, []string{disp})
			needSave = true
		}
		if nick != "" && nick != migrated.PrimaryName {
			migrated.Aliases = mergeUniqueStrings(migrated.Aliases, []string{nick})
			needSave = true
		}
		if needSave {
			_ = s.UpsertProfile(*migrated)
		}
		res.MatchedCount++
		verb := "绑定"
		if merged {
			verb = "合并"
		}
		res.Details = append(res.Details, fmt.Sprintf("%s（%s）→ %s QQ:%s", p.PrimaryName, p.UserID, verb, m.UserID))
	}

	// 重新加载最新档案索引
	existing, err = s.ListProfiles(scope, 1000)
	if err != nil {
		return res, err
	}
	byUID := make(map[string]UserProfile, len(existing))
	for _, p := range existing {
		byUID[p.UserID] = p
	}

	nowStr := time.Now().Format("2006-01-02 15:04")
	// Step 2 & 3: 更新已有数字 QQ 档案昵称 + 可选为未建档成员写入基础档案
	for _, m := range members {
		uid := strings.TrimSpace(m.UserID)
		if !IsNumericQQ(uid) {
			continue
		}
		disp := m.DisplayName()
		nick := strings.TrimSpace(m.Nickname)
		if disp == "" {
			disp = uid
		}
		if cur, ok := byUID[uid]; ok {
			changed := false
			if cur.PrimaryName == "" && disp != "" {
				cur.PrimaryName = disp
				changed = true
			} else if disp != "" && cur.PrimaryName != disp {
				cur.Aliases = mergeUniqueStrings(cur.Aliases, []string{cur.PrimaryName})
				cur.PrimaryName = disp
				changed = true
			}
			if nick != "" && nick != cur.PrimaryName {
				before := len(cur.Aliases)
				cur.Aliases = mergeUniqueStrings(cur.Aliases, []string{nick})
				if len(cur.Aliases) != before {
					changed = true
				}
			}
			if changed {
				if err := s.UpsertProfile(cur); err == nil {
					res.UpdatedCount++
				}
			}
			continue
		}
		if !createMissing {
			continue
		}
		var aliases []string
		if nick != "" && nick != disp {
			aliases = []string{nick}
		}
		newProf := UserProfile{
			ProfileKey:       scope + ":" + uid,
			UserID:           uid,
			Scope:            scope,
			PrimaryName:      disp,
			Aliases:          aliases,
			InteractionCount: 0,
			LastSeen:         nowStr,
		}
		if err := s.UpsertProfile(newProf); err == nil {
			res.CreatedCount++
			byUID[uid] = newProf
		}
	}
	return res, nil
}

// CleanupDuplicateProfiles 在指定作用域（为空则全库）下将能唯一匹配已有真实数字 QQ 档案的 alias:/name: 残缺档案自动无损合并。
func (s *Store) CleanupDuplicateProfiles(scope string) (int, error) {
	all, err := s.ListProfiles(scope, 1000)
	if err != nil {
		return 0, err
	}
	byScope := map[string][]UserProfile{}
	for _, p := range all {
		byScope[p.Scope] = append(byScope[p.Scope], p)
	}
	mergedCount := 0
	for sc, list := range byScope {
		var seeds []GroupMemberSeed
		for _, p := range list {
			if IsNumericQQ(p.UserID) {
				seeds = append(seeds, GroupMemberSeed{
					UserID:   p.UserID,
					Card:     p.PrimaryName,
					Nickname: strings.Join(p.Aliases, " "),
				})
				// 每个别名也作为独立匹配项便于精准命中
				for _, al := range p.Aliases {
					seeds = append(seeds, GroupMemberSeed{
						UserID:   p.UserID,
						Card:     al,
						Nickname: p.PrimaryName,
					})
				}
			}
		}
		if len(seeds) == 0 {
			continue
		}
		for _, p := range list {
			if IsNumericQQ(p.UserID) {
				continue
			}
			names := append([]string{p.PrimaryName, stripAliasPrefix(p.UserID)}, p.Aliases...)
			if target, ok := MatchMemberByNames(seeds, names...); ok {
				if _, _, err := s.MergeOrMigrateProfile(sc, p.UserID, sc, target.UserID, nil); err == nil {
					mergedCount++
				}
			}
		}
	}
	return mergedCount, nil
}

// AddPersonaImage 将一张自设/人设参考图正式写入指定用户的 SQLite 档案（按路径去重，不存在档案时自动建档）。
func (s *Store) AddPersonaImage(scope, userID, primaryName string, img PersonaImage) (*UserProfile, error) {
	uid := strings.TrimSpace(userID)
	sc := strings.TrimSpace(scope)
	if uid == "" {
		return nil, fmt.Errorf("missing user_id")
	}
	if sc == "" {
		sc = "global"
	}
	if strings.TrimSpace(img.ID) == "" {
		img.ID = fmt.Sprintf("pi_%d", time.Now().UnixNano())
	}
	if strings.TrimSpace(img.AddedAt) == "" {
		img.AddedAt = time.Now().Format("2006-01-02 15:04")
	}
	var p UserProfile
	if old, ok := s.FindProfile(sc, uid); ok {
		p = *old
		if p.PrimaryName == "" && strings.TrimSpace(primaryName) != "" {
			p.PrimaryName = strings.TrimSpace(primaryName)
		}
	} else {
		p = UserProfile{
			ProfileKey:       sc + ":" + uid,
			UserID:           uid,
			Scope:            sc,
			PrimaryName:      strings.TrimSpace(primaryName),
			InteractionCount: 1,
		}
	}
	p.LastSeen = time.Now().Format("2006-01-02 15:04:05")
	replaced := false
	for i := range p.PersonaImages {
		if p.PersonaImages[i].Path == img.Path {
			if img.Note != "" {
				p.PersonaImages[i].Note = img.Note
			}
			replaced = true
			break
		}
	}
	if !replaced {
		p.PersonaImages = append(p.PersonaImages, img)
	}
	if err := s.UpsertProfile(p); err != nil {
		return nil, err
	}
	return &p, nil
}

// DeletePersonaImage 从指定用户档案中移除一张自设参考图，返回被删除图片的相对路径。
func (s *Store) DeletePersonaImage(scope, userID, imageID string) (string, error) {
	old, ok := s.FindProfile(scope, userID)
	if !ok {
		return "", fmt.Errorf("未找到用户档案")
	}
	target := strings.TrimSpace(imageID)
	var removedPath string
	var kept []PersonaImage
	for _, pi := range old.PersonaImages {
		if pi.ID == target || pi.Path == target {
			removedPath = pi.Path
			continue
		}
		kept = append(kept, pi)
	}
	if removedPath == "" {
		return "", fmt.Errorf("未找到对应人设图")
	}
	old.PersonaImages = kept
	if err := s.UpsertProfile(*old); err != nil {
		return "", err
	}
	return removedPath, nil
}

// FindPersonaImagesByTarget 按 QQ 号、主昵称或别名跨群检索某位群友已归档的自设/人设参考图（供 generate_image 联动图生图）。
func (s *Store) FindPersonaImagesByTarget(target string) []PersonaImage {
	tu := strings.TrimSpace(target)
	if tu == "" {
		return nil
	}
	all, err := s.ListProfiles("", 500)
	if err != nil {
		return nil
	}
	low := strings.ToLower(tu)
	seenPath := map[string]bool{}
	seenHash := map[string]bool{}
	var out []PersonaImage
	for _, p := range all {
		if len(p.PersonaImages) == 0 {
			continue
		}
		matched := p.UserID == tu ||
			strings.ToLower(strings.TrimSpace(p.PrimaryName)) == low ||
			(len([]rune(low)) >= 2 && strings.Contains(strings.ToLower(p.PrimaryName), low))
		if !matched {
			for _, al := range p.Aliases {
				alLow := strings.ToLower(strings.TrimSpace(al))
				if alLow == low || (len([]rune(low)) >= 2 && strings.Contains(alLow, low)) {
					matched = true
					break
				}
			}
		}
		if !matched {
			continue
		}
		for _, pi := range p.PersonaImages {
			if pi.Path == "" || seenPath[pi.Path] {
				continue
			}
			if pi.SHA256 != "" && seenHash[pi.SHA256] {
				continue
			}
			seenPath[pi.Path] = true
			if pi.SHA256 != "" {
				seenHash[pi.SHA256] = true
			}
			out = append(out, pi)
		}
	}
	return out
}

// FormatProfilesForSpeakers 为当前发言的 QQ 用户提取简洁档案，注入 <background_reference>。
func (s *Store) FormatProfilesForSpeakers(chatID string, userIDs []string, maxProfiles int) string {
	if len(userIDs) == 0 {
		return ""
	}
	if maxProfiles <= 0 {
		maxProfiles = 5
	}
	scope := "group:" + chatID
	seen := map[string]bool{}
	var lines []string
	for _, uid := range userIDs {
		if uid == "" || seen[uid] || len(lines) >= maxProfiles {
			continue
		}
		seen[uid] = true
		rows, err := s.db.Query(`
			SELECT profile_key, user_id, scope, primary_name, aliases_json, birthday,
				preferences_json, dislikes_json, habits_json, traits_json, facts_json, notes_json, persona_images_json,
				interaction_count, last_seen
			FROM user_profiles
			WHERE user_id = ?
			ORDER BY CASE WHEN scope = ? THEN 0 ELSE 1 END, interaction_count DESC
			LIMIT 1
		`, uid, scope)
		if err != nil {
			continue
		}
		ps := scanProfiles(rows)
		rows.Close()
		if len(ps) == 0 {
			continue
		}
		p := ps[0]
		var bits []string
		if p.Birthday != "" {
			bits = append(bits, "生日:"+p.Birthday)
		}
		if len(p.Preferences) > 0 {
			bits = append(bits, "喜好:"+strings.Join(p.Preferences, "、"))
		}
		if len(p.Dislikes) > 0 {
			bits = append(bits, "忌口/雷点:"+strings.Join(p.Dislikes, "、"))
		}
		if len(p.Traits) > 0 {
			bits = append(bits, "特点:"+strings.Join(p.Traits, "、"))
		}
		if len(p.Facts) > 0 {
			bits = append(bits, "印象:"+strings.Join(p.Facts, "；"))
		}
		// 汇总当前档案与跨群同 QQ 已存档的自设/人设参考图（按路径与内容指纹去重），让模型无需翻目录即知晓人设图库存
		mergedPersonas := make([]PersonaImage, 0, len(p.PersonaImages))
		seenPPath := map[string]bool{}
		seenPHash := map[string]bool{}
		addPersona := func(pi PersonaImage) {
			if strings.TrimSpace(pi.Path) == "" || seenPPath[pi.Path] {
				return
			}
			if pi.SHA256 != "" && seenPHash[pi.SHA256] {
				return
			}
			seenPPath[pi.Path] = true
			if pi.SHA256 != "" {
				seenPHash[pi.SHA256] = true
			}
			mergedPersonas = append(mergedPersonas, pi)
		}
		for _, pi := range p.PersonaImages {
			addPersona(pi)
		}
		for _, pi := range s.FindPersonaImagesByTarget(uid) {
			addPersona(pi)
		}
		if len(mergedPersonas) > 0 {
			var descs []string
			for i, pi := range mergedPersonas {
				if i >= 4 {
					break
				}
				label := strings.TrimSpace(pi.Note)
				if label == "" {
					label = filepath.Base(pi.Path)
				}
				descs = append(descs, fmt.Sprintf("%s(%s)", label, pi.Path))
			}
			bits = append(bits, fmt.Sprintf("已存档自设参考图(%d张): %s", len(mergedPersonas), strings.Join(descs, "、")))
		}
		if len(bits) == 0 {
			continue
		}
		name := p.PrimaryName
		if name == "" {
			name = uid
		}
		lines = append(lines, fmt.Sprintf("- %s(%s)：%s", name, uid, strings.Join(bits, " | ")))
	}
	if len(lines) == 0 {
		return ""
	}
	return "【群友档案·长期记忆参考】\n" + strings.Join(lines, "\n")
}

// TouchSpeaker 被动登记发言人的当前昵称与历史别名（0 LLM Token，即使潜水也沉淀），
// 对齐原版 user_profile_store.touch_speakers，方便后续艾特找人与群黑话推断。
func (s *Store) TouchSpeaker(chatID, mode, userID, displayName string) {
	userID = strings.TrimSpace(userID)
	displayName = strings.TrimSpace(displayName)
	if chatID == "" || userID == "" || displayName == "" || displayName == "路人" || displayName == "某人" {
		return
	}
	scope := "group:" + chatID
	if mode != "group" {
		scope = "private:" + chatID
	}
	key := scope + ":" + userID
	nowStr := time.Now().Format("2006-01-02 15:04:05")

	var oldName, aliasesJSON string
	var count int
	err := s.db.QueryRow(
		`SELECT primary_name, aliases_json, interaction_count FROM user_profiles WHERE profile_key = ?`,
		key,
	).Scan(&oldName, &aliasesJSON, &count)
	if err != nil {
		// 首次出现，插入轻量档案行
		_, _ = s.db.Exec(`
			INSERT OR IGNORE INTO user_profiles(
				profile_key, user_id, scope, primary_name, aliases_json, interaction_count, last_seen, updated_at
			) VALUES(?, ?, ?, ?, '[]', 1, ?, ?)
		`, key, userID, scope, displayName, nowStr, nowStr)
		return
	}
	var aliases []string
	_ = json.Unmarshal([]byte(aliasesJSON), &aliases)
	if oldName != "" && oldName != displayName {
		found := false
		for _, a := range aliases {
			if a == oldName {
				found = true
				break
			}
		}
		if !found {
			aliases = append(aliases, oldName)
			if len(aliases) > 8 {
				aliases = aliases[len(aliases)-8:]
			}
		}
	}
	alBytes, _ := json.Marshal(aliases)
	if aliases == nil {
		alBytes = []byte("[]")
	}
	_, _ = s.db.Exec(`
		UPDATE user_profiles
		SET primary_name = ?, aliases_json = ?, interaction_count = ?, last_seen = ?, updated_at = ?
		WHERE profile_key = ?
	`, displayName, string(alBytes), count+1, nowStr, nowStr, key)
}

// --- 群黑话（严格按 chat_id 隔离） ---

func (s *Store) UpsertJargon(j JargonRecord) error {
	norm := strings.ToLower(strings.TrimSpace(j.NormKey))
	if norm == "" {
		norm = strings.ToLower(strings.Join(strings.Fields(j.Content), " "))
	}
	var isJ any
	if j.IsJargon != nil {
		if *j.IsJargon {
			isJ = 1
		} else {
			isJ = 0
		}
	}
	en, lk := 0, 0
	if j.Enabled {
		en = 1
	}
	if j.Locked {
		lk = 1
	}
	evJSON := "[]"
	if len(j.Evidence) > 0 {
		if b, merr := json.Marshal(j.Evidence); merr == nil {
			evJSON = string(b)
		}
	}
	_, err := s.db.Exec(`
		INSERT INTO jargon(chat_id, norm_key, content, meaning, evidence_json, count, is_jargon, enabled, locked, last_used_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(chat_id, norm_key) DO UPDATE SET
			content=excluded.content, meaning=excluded.meaning,
			evidence_json=CASE WHEN excluded.evidence_json != '[]' THEN excluded.evidence_json ELSE jargon.evidence_json END,
			count=excluded.count, is_jargon=excluded.is_jargon, enabled=excluded.enabled, locked=excluded.locked,
			last_used_at=excluded.last_used_at
	`, j.ChatID, norm, j.Content, j.Meaning, evJSON, j.Count, isJ, en, lk, j.LastUsedAt)
	return err
}

// UpsertJargonAuto 自动挖掘或当场学梗写入本群黑话：
// - 若条目已被主人在 WebUI 锁定（locked=1）且非手动强制写入，则严格跳过绝不覆盖；
// - 已存在未锁定条目则累加出现次数并刷新释义，严格按 chat_id 隔离不串群。
func (s *Store) UpsertJargonAuto(chatID, term, meaning string, manualLock bool) (inserted bool, skippedLocked bool, err error) {
	chatID = strings.TrimSpace(chatID)
	term = strings.TrimSpace(term)
	meaning = strings.TrimSpace(meaning)
	if chatID == "" || term == "" || meaning == "" {
		return false, false, nil
	}
	norm := strings.ToLower(strings.Join(strings.Fields(term), " "))
	var id int64
	var count, locked int
	qErr := s.db.QueryRow(`SELECT id, count, locked FROM jargon WHERE chat_id = ? AND norm_key = ?`, chatID, norm).Scan(&id, &count, &locked)
	if qErr == nil {
		if locked != 0 && !manualLock {
			return false, true, nil
		}
		lk := locked
		if manualLock {
			lk = 1
		}
		_, err = s.db.Exec(
			`UPDATE jargon SET content = ?, meaning = ?, count = ?, is_jargon = 1, enabled = 1, locked = ? WHERE id = ?`,
			term, meaning, count+1, lk, id,
		)
		return false, false, err
	}
	lk := 0
	if manualLock {
		lk = 1
	}
	_, err = s.db.Exec(`
		INSERT INTO jargon(chat_id, norm_key, content, meaning, count, is_jargon, enabled, locked, last_used_at)
		VALUES(?, ?, ?, ?, 1, 1, 1, ?, 0)
	`, chatID, norm, term, meaning, lk)
	return true, false, err
}

func (s *Store) MatchJargonHint(chatID, text string, maxPerTurn int, cooldownSec float64) string {
	low := strings.ToLower(strings.TrimSpace(text))
	if low == "" || chatID == "" {
		return ""
	}
	if maxPerTurn <= 0 {
		maxPerTurn = 3
	}
	rows, err := s.db.Query(`
		SELECT id, content, meaning, last_used_at FROM jargon
		WHERE chat_id = ? AND is_jargon = 1 AND enabled = 1 AND meaning != ''
		ORDER BY count DESC
	`, chatID)
	if err != nil {
		return ""
	}
	defer rows.Close()

	now := float64(time.Now().Unix())
	var lines []string
	var usedIDs []int64
	for rows.Next() {
		var id int64
		var content, meaning string
		var lastUsed float64
		if rows.Scan(&id, &content, &meaning, &lastUsed) != nil {
			continue
		}
		if cooldownSec > 0 && now-lastUsed < cooldownSec {
			continue
		}
		if strings.Contains(low, strings.ToLower(strings.TrimSpace(content))) {
			lines = append(lines, fmt.Sprintf("- 「%s」：%s", content, meaning))
			usedIDs = append(usedIDs, id)
			if len(lines) >= maxPerTurn {
				break
			}
		}
	}
	// 必须在执行后续 UPDATE 前显式关闭游标，避免 break 提前退出时在 MaxOpenConns(1) 下发生死锁
	_ = rows.Close()
	for _, id := range usedIDs {
		_, _ = s.db.Exec(`UPDATE jargon SET last_used_at = ? WHERE id = ?`, now, id)
	}
	if len(lines) == 0 {
		return ""
	}
	return "【本群黑话释义】\n" + strings.Join(lines, "\n")
}

// --- 表情包元数据 ---

func buildStickerEmbedDoc(st StickerRecord) string {
	var parts []string
	if d := strings.TrimSpace(st.Description); d != "" {
		parts = append(parts, d)
	}
	if e := strings.TrimSpace(st.Emotion); e != "" {
		parts = append(parts, "情绪："+e)
	}
	if len(st.Scenarios) > 0 {
		parts = append(parts, "场景："+strings.Join(st.Scenarios, " "))
	}
	if len(st.Tags) > 0 {
		parts = append(parts, "标签："+strings.Join(st.Tags, " "))
	}
	return strings.TrimSpace(strings.Join(parts, " | "))
}

func (s *Store) UpsertSticker(st StickerRecord) error {
	if st.ID == "" {
		st.ID = fmt.Sprintf("stk_%d", time.Now().UnixNano())
	}
	tagsB, _ := json.Marshal(st.Tags)
	scenB, _ := json.Marshal(st.Scenarios)
	var vecBytes []byte
	var dim int
	if len(st.Embedding) > 0 {
		vecBytes = embed.EncodeVec(st.Embedding)
		dim = len(st.Embedding)
	} else if s.embedder != nil {
		doc := buildStickerEmbedDoc(st)
		if doc != "" {
			if vec, err := s.embedder.Embed(doc); err == nil && len(vec) > 0 {
				vecBytes = embed.EncodeVec(vec)
				dim = len(vec)
			}
		}
	}
	_, err := s.db.Exec(`
		INSERT INTO stickers(id, path, emotion, description, tags_json, scenarios_json, heat, embedding, embed_dim, source, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			path=excluded.path, emotion=excluded.emotion, description=excluded.description,
			tags_json=excluded.tags_json, scenarios_json=excluded.scenarios_json,
			embedding=excluded.embedding, embed_dim=excluded.embed_dim
	`, st.ID, st.Path, st.Emotion, st.Description, string(tagsB), string(scenB), st.Heat, vecBytes, dim, st.Source, time.Now().Unix())
	return err
}

func (s *Store) FindStickerByPath(relPath string) (*StickerRecord, error) {
	norm := strings.TrimSpace(relPath)
	if norm == "" {
		return nil, nil
	}
	var st StickerRecord
	var tagsS, scenS string
	var blob []byte
	var dim int
	err := s.db.QueryRow(`SELECT id, path, emotion, description, tags_json, scenarios_json, heat, embedding, embed_dim, source FROM stickers WHERE path = ? LIMIT 1`, norm).
		Scan(&st.ID, &st.Path, &st.Emotion, &st.Description, &tagsS, &scenS, &st.Heat, &blob, &dim, &st.Source)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(tagsS), &st.Tags)
	_ = json.Unmarshal([]byte(scenS), &st.Scenarios)
	if dim > 0 && len(blob) == dim*4 {
		st.Embedding = embed.DecodeVec(blob)
	}
	return &st, nil
}

func (s *Store) ListStickers(emotion string, limit int) ([]StickerRecord, error) {
	if limit <= 0 {
		limit = 200
	}
	var rows *sql.Rows
	var err error
	if emotion != "" && emotion != "all" {
		rows, err = s.db.Query(`SELECT id, path, emotion, description, tags_json, scenarios_json, heat, embedding, embed_dim, source FROM stickers WHERE emotion = ? ORDER BY heat ASC, created_at DESC LIMIT ?`, emotion, limit)
	} else {
		rows, err = s.db.Query(`SELECT id, path, emotion, description, tags_json, scenarios_json, heat, embedding, embed_dim, source FROM stickers ORDER BY heat ASC, created_at DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StickerRecord
	for rows.Next() {
		var st StickerRecord
		var tagsS, scenS string
		var blob []byte
		var dim int
		if rows.Scan(&st.ID, &st.Path, &st.Emotion, &st.Description, &tagsS, &scenS, &st.Heat, &blob, &dim, &st.Source) != nil {
			continue
		}
		_ = json.Unmarshal([]byte(tagsS), &st.Tags)
		_ = json.Unmarshal([]byte(scenS), &st.Scenarios)
		if dim > 0 && len(blob) == dim*4 {
			st.Embedding = embed.DecodeVec(blob)
		}
		out = append(out, st)
	}
	return out, nil
}

func (s *Store) BumpStickerHeat(id string, delta, maxHeat float64) {
	if maxHeat <= 0 {
		maxHeat = 20.0
	}
	_, _ = s.db.Exec(`UPDATE stickers SET heat = MIN(?, heat + ?) WHERE id = ?`, maxHeat, delta, id)
}

// --- 小本本 ---

func (s *Store) GetNotebook(scope string) string {
	var content string
	_ = s.db.QueryRow(`SELECT content FROM notebook WHERE scope = ?`, scope).Scan(&content)
	return content
}

func (s *Store) SetNotebook(scope, content string) error {
	_, err := s.db.Exec(`
		INSERT INTO notebook(scope, content, updated_at) VALUES(?, ?, ?)
		ON CONFLICT(scope) DO UPDATE SET content=excluded.content, updated_at=excluded.updated_at
	`, scope, content, time.Now().Format("2006-01-02 15:04:05"))
	return err
}

// --- 群开关状态 (/开启 /关闭 持久化) ---

func (s *Store) IsGroupActive(chatID string) bool {
	var active int
	if err := s.db.QueryRow(`SELECT active FROM group_state WHERE chat_id = ?`, chatID).Scan(&active); err != nil {
		if err != sql.ErrNoRows {
			log.Printf("[Memory] 查询群聊开关状态失败 (chat=%s): %v", chatID, err)
		}
		return true
	}
	return active != 0
}

func (s *Store) SetGroupActive(chatID string, active bool) error {
	v := 0
	if active {
		v = 1
	}
	_, err := s.db.Exec(`
		INSERT INTO group_state(chat_id, active, updated_at) VALUES(?, ?, ?)
		ON CONFLICT(chat_id) DO UPDATE SET active=excluded.active, updated_at=excluded.updated_at
	`, chatID, v, time.Now().Format("2006-01-02 15:04:05"))
	return err
}

// --- 控制台管理接口：黑话与表情包增删改查 ---

func (s *Store) ListJargon(chatID string, limit int) ([]JargonRecord, error) {
	if limit <= 0 {
		limit = 200
	}
	var rows *sql.Rows
	var err error
	if chatID != "" && chatID != "all" {
		rows, err = s.db.Query(`SELECT id, chat_id, norm_key, content, meaning, COALESCE(evidence_json,'[]'), count, is_jargon, enabled, locked, last_used_at FROM jargon WHERE chat_id = ? ORDER BY count DESC LIMIT ?`, chatID, limit)
	} else {
		rows, err = s.db.Query(`SELECT id, chat_id, norm_key, content, meaning, COALESCE(evidence_json,'[]'), count, is_jargon, enabled, locked, last_used_at FROM jargon ORDER BY count DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JargonRecord
	for rows.Next() {
		var r JargonRecord
		var evRaw string
		var isJ sql.NullInt64
		var en, lk int
		if rows.Scan(&r.ID, &r.ChatID, &r.NormKey, &r.Content, &r.Meaning, &evRaw, &r.Count, &isJ, &en, &lk, &r.LastUsedAt) != nil {
			continue
		}
		_ = json.Unmarshal([]byte(evRaw), &r.Evidence)
		if isJ.Valid {
			b := isJ.Int64 != 0
			r.IsJargon = &b
		}
		r.Enabled = en != 0
		r.Locked = lk != 0
		out = append(out, r)
	}
	return out, nil
}

func (s *Store) UpdateJargon(id int64, meaning string, enabled bool) error {
	en := 0
	if enabled {
		en = 1
	}
	_, err := s.db.Exec(`UPDATE jargon SET meaning = ?, enabled = ?, is_jargon = 1, locked = 1 WHERE id = ?`, strings.TrimSpace(meaning), en, id)
	return err
}

// PatchJargon 按传入字段局部更新黑话记录（支持单独修改 meaning / enabled / locked / status，绝不误清空未传字段）。
func (s *Store) PatchJargon(id int64, meaning *string, enabled *bool, locked *bool, status *string) error {
	var sets []string
	var args []any
	if meaning != nil {
		sets = append(sets, "meaning = ?")
		args = append(args, strings.TrimSpace(*meaning))
	}
	if enabled != nil {
		v := 0
		if *enabled {
			v = 1
		}
		sets = append(sets, "enabled = ?")
		args = append(args, v)
	}
	if locked != nil {
		v := 0
		if *locked {
			v = 1
		}
		sets = append(sets, "locked = ?")
		args = append(args, v)
	}
	if status != nil {
		switch strings.ToLower(strings.TrimSpace(*status)) {
		case "jargon":
			sets = append(sets, "is_jargon = 1")
		case "not_jargon":
			sets = append(sets, "is_jargon = 0")
		case "pending":
			sets = append(sets, "is_jargon = NULL")
		}
	}
	if len(sets) == 0 {
		return nil
	}
	args = append(args, id)
	_, err := s.db.Exec(`UPDATE jargon SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
	return err
}

// ResetJargonForRecheck 将指定词条解锁并重置为待推断状态（若轮次不足 minCount 则抬升至 minCount），供 WebUI 一键重新推断。
func (s *Store) ResetJargonForRecheck(id int64, minCount int) error {
	if minCount <= 0 {
		minCount = 4
	}
	_, err := s.db.Exec(`UPDATE jargon SET is_jargon = NULL, meaning = '', locked = 0, count = MAX(count, ?) WHERE id = ?`, minCount, id)
	return err
}

// BackfillJargonEvidenceFromLegacy 幂等从旧版只读 jargon.db 回填缺失的 evidence_json 上下文切片（仅填充空列，绝不覆盖已有数据）。
func (s *Store) BackfillJargonEvidenceFromLegacy(legacyPath string) int {
	if strings.TrimSpace(legacyPath) == "" {
		return 0
	}
	if _, err := os.Stat(legacyPath); err != nil {
		return 0
	}
	var emptyCnt int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM jargon WHERE COALESCE(evidence_json,'[]') IN ('', '[]')`).Scan(&emptyCnt)
	if emptyCnt == 0 {
		return 0
	}
	legDB, err := sql.Open("sqlite", legacyPath+"?mode=ro")
	if err != nil {
		return 0
	}
	defer legDB.Close()

	rows, err := legDB.Query(`SELECT chat_id, norm_key, evidence_json FROM jargon WHERE COALESCE(evidence_json,'[]') NOT IN ('', '[]')`)
	if err != nil {
		return 0
	}
	defer rows.Close()

	updated := 0
	for rows.Next() {
		var cid, nk, ev string
		if rows.Scan(&cid, &nk, &ev) != nil || strings.TrimSpace(ev) == "" || ev == "[]" {
			continue
		}
		res, uerr := s.db.Exec(
			`UPDATE jargon SET evidence_json = ? WHERE chat_id = ? AND norm_key = ? AND COALESCE(evidence_json,'[]') IN ('', '[]')`,
			ev, cid, nk,
		)
		if uerr == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				updated += int(n)
			}
		}
	}
	return updated
}

// BackfillPersonaImagesFromLegacy 一次性无损回填旧版 user_profiles.json 中的群友自设/人设参考图元数据到 SQLite。
// 完成后在 data/.legacy_personas_migrated 写入哨兵标记，避免用户在 WebUI 手动删除旧图后下次重启死灰复燃。
func (s *Store) BackfillPersonaImagesFromLegacy(projectRoot, legacyJSONPath string) int {
	if strings.TrimSpace(projectRoot) == "" {
		return 0
	}
	markerPath := filepath.Join(projectRoot, "data", ".legacy_personas_migrated")
	if _, err := os.Stat(markerPath); err == nil {
		return 0
	}
	var srcJSON, srcRoot string
	for _, cand := range []struct {
		jsonPath string
		rootDir  string
	}{
		{jsonPath: filepath.Join(projectRoot, "data", "user_profiles.json"), rootDir: projectRoot},
		{jsonPath: strings.TrimSpace(legacyJSONPath), rootDir: filepath.Dir(filepath.Dir(strings.TrimSpace(legacyJSONPath)))},
	} {
		if cand.jsonPath == "" {
			continue
		}
		if _, err := os.Stat(cand.jsonPath); err == nil {
			srcJSON = cand.jsonPath
			srcRoot = cand.rootDir
			break
		}
	}
	if srcJSON == "" {
		return 0
	}
	raw, err := os.ReadFile(srcJSON)
	if err != nil {
		return 0
	}
	var parsed struct {
		Profiles map[string]struct {
			UserID        string         `json:"user_id"`
			Scope         string         `json:"scope"`
			PrimaryName   string         `json:"primary_name"`
			PersonaImages []PersonaImage `json:"persona_images"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return 0
	}

	added := 0
	for key, lp := range parsed.Profiles {
		if len(lp.PersonaImages) == 0 {
			continue
		}
		uid := strings.TrimSpace(lp.UserID)
		sc := strings.TrimSpace(lp.Scope)
		if uid == "" {
			continue
		}
		if sc == "" {
			sc = "global"
		}
		var prof UserProfile
		if old, ok := s.FindProfile(sc, uid); ok {
			prof = *old
		} else {
			pk := strings.TrimSpace(key)
			if pk == "" {
				pk = sc + ":" + uid
			}
			prof = UserProfile{
				ProfileKey:       pk,
				UserID:           uid,
				Scope:            sc,
				PrimaryName:      strings.TrimSpace(lp.PrimaryName),
				InteractionCount: 1,
			}
		}
		existing := map[string]bool{}
		for _, ex := range prof.PersonaImages {
			if ex.ID != "" {
				existing["id:"+ex.ID] = true
			}
			if ex.Path != "" {
				existing["path:"+filepath.ToSlash(strings.TrimSpace(ex.Path))] = true
			}
		}
		changed := false
		for _, img := range lp.PersonaImages {
			rel := filepath.ToSlash(strings.TrimSpace(img.Path))
			if rel == "" {
				continue
			}
			if existing["id:"+img.ID] || existing["path:"+rel] {
				continue
			}
			dstFile := filepath.Join(projectRoot, filepath.FromSlash(rel))
			if _, statErr := os.Stat(dstFile); statErr != nil {
				copied := false
				for _, rDir := range []string{srcRoot, filepath.Dir(filepath.Dir(strings.TrimSpace(legacyJSONPath)))} {
					if rDir == "" {
						continue
					}
					srcFile := filepath.Join(rDir, filepath.FromSlash(rel))
					if data, rErr := os.ReadFile(srcFile); rErr == nil && len(data) > 0 {
						_ = os.MkdirAll(filepath.Dir(dstFile), 0o755)
						if os.WriteFile(dstFile, data, 0o644) == nil {
							copied = true
							break
						}
					}
				}
				if !copied {
					continue
				}
			}
			if strings.TrimSpace(img.ID) == "" {
				img.ID = fmt.Sprintf("pi_legacy_%d", time.Now().UnixNano())
			}
			img.Path = rel
			prof.PersonaImages = append(prof.PersonaImages, img)
			existing["id:"+img.ID] = true
			existing["path:"+rel] = true
			changed = true
			added++
		}
		if changed {
			_ = s.UpsertProfile(prof)
		}
	}

	_ = os.MkdirAll(filepath.Dir(markerPath), 0o755)
	_ = os.WriteFile(markerPath, []byte(fmt.Sprintf("migrated_at=%s added=%d\n", time.Now().Format(time.RFC3339), added)), 0o644)
	return added
}

// ListPendingJargon 查出所有达到首阈值但仍处于「积累中」（未判定或无释义）且未人工锁定的候选词条。
func (s *Store) ListPendingJargon(minCount, limit int) ([]JargonRecord, error) {
	if minCount <= 0 {
		minCount = 4
	}
	if limit <= 0 {
		limit = 10
	}
	rows, err := s.db.Query(`
		SELECT id, chat_id, norm_key, content, meaning, COALESCE(evidence_json,'[]'), count, is_jargon, enabled, locked, last_used_at
		FROM jargon
		WHERE locked = 0 AND count >= ? AND (is_jargon IS NULL OR (is_jargon = 1 AND TRIM(meaning) = ''))
		ORDER BY count DESC, id ASC
		LIMIT ?
	`, minCount, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JargonRecord
	for rows.Next() {
		var r JargonRecord
		var evRaw string
		var isJ sql.NullInt64
		var en, lk int
		if rows.Scan(&r.ID, &r.ChatID, &r.NormKey, &r.Content, &r.Meaning, &evRaw, &r.Count, &isJ, &en, &lk, &r.LastUsedAt) != nil {
			continue
		}
		_ = json.Unmarshal([]byte(evRaw), &r.Evidence)
		if isJ.Valid {
			b := isJ.Int64 != 0
			r.IsJargon = &b
		}
		r.Enabled = en != 0
		r.Locked = lk != 0
		out = append(out, r)
	}
	return out, nil
}

// SearchGroupChatExamples 在本群全量 chat_history 中检索包含指定词条的真实聊天片段。
func (s *Store) SearchGroupChatExamples(chatID, term string, limit int) []string {
	term = strings.TrimSpace(term)
	if chatID == "" || term == "" {
		return nil
	}
	if limit <= 0 {
		limit = 5
	}
	rows, err := s.db.Query(`
		SELECT content FROM chat_history
		WHERE chat_id = ? AND role = 'user' AND lower(content) LIKE lower(?)
		ORDER BY id DESC LIMIT ?
	`, chatID, "%"+term+"%", limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if rows.Scan(&c) == nil && strings.TrimSpace(c) != "" {
			out = append(out, c)
		}
	}
	return out
}

// SearchGroupDiaryExamples 在本群全部长期日记中检索提及该词条的回忆片段。
func (s *Store) SearchGroupDiaryExamples(chatID, term string, limit int) []string {
	term = strings.TrimSpace(term)
	if chatID == "" || term == "" {
		return nil
	}
	if limit <= 0 {
		limit = 4
	}
	rows, err := s.db.Query(`
		SELECT summary_time, content FROM diaries
		WHERE scope = ? AND lower(content) LIKE lower(?)
		ORDER BY created_at DESC LIMIT ?
	`, "group:"+chatID, "%"+term+"%", limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var ts, c string
		if rows.Scan(&ts, &c) == nil && strings.TrimSpace(c) != "" {
			if ts != "" {
				out = append(out, "["+ts+"] "+strings.TrimSpace(c))
			} else {
				out = append(out, strings.TrimSpace(c))
			}
		}
	}
	return out
}

// SetJargonInference 将后台自动推断结果写回 SQLite（严格不覆盖 locked=1 的人工锁定词条）。
func (s *Store) SetJargonInference(id int64, isJargon bool, meaning string) error {
	if isJargon {
		_, err := s.db.Exec(`UPDATE jargon SET is_jargon = 1, enabled = 1, meaning = ? WHERE id = ? AND locked = 0`, strings.TrimSpace(meaning), id)
		return err
	}
	_, err := s.db.Exec(`UPDATE jargon SET is_jargon = 0, enabled = 0 WHERE id = ? AND locked = 0`, id)
	return err
}

func (s *Store) DeleteJargon(id int64) error {
	_, err := s.db.Exec(`DELETE FROM jargon WHERE id = ?`, id)
	return err
}

func (s *Store) UpdateSticker(id, emotion, description string) error {
	return s.UpdateStickerMeta(id, emotion, description, nil, nil, false)
}

func (s *Store) UpdateStickerMeta(id, emotion, description string, tags, scenarios []string, replaceLabels bool) error {
	var oldTagsS, oldScenS string
	if !replaceLabels {
		_ = s.db.QueryRow(`SELECT tags_json, scenarios_json FROM stickers WHERE id = ?`, id).Scan(&oldTagsS, &oldScenS)
		_ = json.Unmarshal([]byte(oldTagsS), &tags)
		_ = json.Unmarshal([]byte(oldScenS), &scenarios)
	}
	emo := strings.TrimSpace(emotion)
	desc := strings.TrimSpace(description)
	tagsB, _ := json.Marshal(tags)
	scenB, _ := json.Marshal(scenarios)

	if s.embedder != nil {
		doc := buildStickerEmbedDoc(StickerRecord{
			Emotion:     emo,
			Description: desc,
			Tags:        tags,
			Scenarios:   scenarios,
		})
		if doc != "" {
			if vec, err := s.embedder.Embed(doc); err == nil && len(vec) > 0 {
				vecBytes := embed.EncodeVec(vec)
				_, err = s.db.Exec(
					`UPDATE stickers SET emotion = ?, description = ?, tags_json = ?, scenarios_json = ?, embedding = ?, embed_dim = ? WHERE id = ?`,
					emo, desc, string(tagsB), string(scenB), vecBytes, len(vec), id,
				)
				return err
			}
		}
	}
	_, err := s.db.Exec(
		`UPDATE stickers SET emotion = ?, description = ?, tags_json = ?, scenarios_json = ? WHERE id = ?`,
		emo, desc, string(tagsB), string(scenB), id,
	)
	return err
}

func (s *Store) DeleteSticker(id string) error {
	_, err := s.db.Exec(`DELETE FROM stickers WHERE id = ?`, id)
	return err
}

func (s *Store) DeleteProfile(scope, userID string) error {
	if scope != "" {
		_, err := s.db.Exec(`DELETE FROM user_profiles WHERE scope = ? AND user_id = ?`, scope, userID)
		return err
	}
	_, err := s.db.Exec(`DELETE FROM user_profiles WHERE user_id = ?`, userID)
	return err
}

func escapeSQLLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func (s *Store) DeleteDiariesMatching(keywords []string) (int64, error) {
	var total int64
	for _, kw := range keywords {
		kw = strings.TrimSpace(kw)
		// 去掉通配符后有效字符不足 2 个直接跳过，防止 ___ / %%% 等昵称误删全库日记
		stripped := strings.TrimSpace(strings.NewReplacer("%", "", "_", "", `\`, "").Replace(kw))
		if len([]rune(stripped)) < 2 {
			continue
		}
		pattern := "%" + escapeSQLLike(kw) + "%"
		res, err := s.db.Exec(`DELETE FROM diaries WHERE content LIKE ? ESCAPE '\'`, pattern)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
	}
	return total, nil
}
