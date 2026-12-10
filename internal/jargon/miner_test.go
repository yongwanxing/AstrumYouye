package jargon

import (
	"path/filepath"
	"testing"

	"AstrumYouye/internal/memory"
)

func TestParseJargonCandidatesAndLockedProtection(t *testing.T) {
	raw := "```json\n[\n  {\"term\": \"草履虫\", \"meaning\": \"群里调侃某人忘性大\"},\n  {\"term\": \"a\", \"meaning\": \"太短应该过滤\"},\n  {\"term\": \"草履虫\", \"meaning\": \"重复项\"},\n  {\"term\": \"端水大师\", \"meaning\": \"每次两边都夸不偏心的人\"}\n]\n```"
	cands := ParseJargonCandidates(raw, 3)
	if len(cands) != 2 {
		t.Fatalf("expected 2 valid candidates, got %d: %+v", len(cands), cands)
	}
	if cands[0].Term != "草履虫" || cands[1].Term != "端水大师" {
		t.Fatalf("unexpected candidates: %+v", cands)
	}

	dbPath := filepath.Join(t.TempDir(), "jargon_test.db")
	st, err := memory.Open(dbPath, nil, "幽夜", "主人")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	// 自动写入新词条
	ins, skipped, err := st.UpsertJargonAuto("10001", "端水大师", "两边都夸不偏心", false)
	if err != nil || !ins || skipped {
		t.Fatalf("expected insert ok, got ins=%v skipped=%v err=%v", ins, skipped, err)
	}

	// 模拟主人在 WebUI 手动锁定修改
	list, err := st.ListJargon("10001", 10)
	if err != nil || len(list) != 1 {
		t.Fatalf("expected 1 jargon row, got %+v err=%v", list, err)
	}
	if err := st.UpdateJargon(list[0].ID, "主人手动定稿释义", true); err != nil {
		t.Fatalf("UpdateJargon failed: %v", err)
	}

	// 自动矿工再次尝试写入时必须尊重 locked=1，绝不覆盖
	ins2, skipped2, err2 := st.UpsertJargonAuto("10001", "端水大师", "矿工瞎改的新释义", false)
	if err2 != nil || ins2 || !skipped2 {
		t.Fatalf("expected locked row skipped, got ins=%v skipped=%v err=%v", ins2, skipped2, err2)
	}
	after, _ := st.ListJargon("10001", 10)
	if after[0].Meaning != "主人手动定稿释义" {
		t.Fatalf("locked meaning overwritten: %q", after[0].Meaning)
	}
}
