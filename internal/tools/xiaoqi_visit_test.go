package tools

import (
	"context"
	"strings"
	"testing"
)

func TestXiaoqiVisitMailboxAndChat(t *testing.T) {
	tmp := t.TempDir()
	v := newXiaoqiVisitor(tmp)

	var seenSessions []string
	v.runChat = func(_ context.Context, prompt, sessionID string) (string, string, error) {
		seenSessions = append(seenSessions, sessionID)
		if !strings.Contains(prompt, "幽夜姐姐敲门说：") {
			t.Fatalf("unexpected prompt: %s", prompt)
		}
		return "幽夜姐姐来啦！小栖刚在暖风口打盹呢 (｡･ω･｡)", "sess-visit-001", nil
	}

	// 1. 留纸条 + 读纸条
	if err := v.appendEntries(formatMailboxEntry("小栖留纸条", "姐姐晚上别熬夜哦")); err != nil {
		t.Fatalf("appendEntries err: %v", err)
	}
	notes, err := v.readNotes(10)
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0], "姐姐晚上别熬夜哦") {
		t.Fatalf("unexpected notes: %v err=%v", notes, err)
	}

	// 2. 敲门串门 -> 落盘 session_id 并把对话记进信箱
	reply, err := v.visitChat(context.Background(), ToolContext{IsMaster: true}, "小栖在干嘛呀？")
	if err != nil {
		t.Fatalf("visitChat err: %v", err)
	}
	if !strings.Contains(reply, "幽夜姐姐来啦") {
		t.Fatalf("unexpected reply: %s", reply)
	}
	if got := v.loadSessionID(); got != "sess-visit-001" {
		t.Fatalf("expected persisted session_id sess-visit-001, got %q", got)
	}

	// 3. 第二次串门应自动带上保存好的 session_id
	_, err = v.visitChat(context.Background(), ToolContext{}, "给你带小鱼干来啦")
	if err != nil {
		t.Fatalf("second visitChat err: %v", err)
	}
	if len(seenSessions) != 2 || seenSessions[0] != "" || seenSessions[1] != "sess-visit-001" {
		t.Fatalf("expected session reuse, got %v", seenSessions)
	}

	notes, err = v.readNotes(10)
	if err != nil || len(notes) != 5 {
		t.Fatalf("expected 5 mailbox entries, got %d: %v", len(notes), notes)
	}
}

func TestParseDSHVisitJSONL(t *testing.T) {
	raw := strings.Join([]string{
		`{"type":"session","session_id":"sid-xyz"}`,
		`{"type":"message","role":"assistant","content":[{"type":"reasoning","text":"想一下"},{"type":"text","text":"在呢幽夜姐姐～"}]}`,
		`{"type":"final","text":"在呢幽夜姐姐～ (*ˊᗜˋ*)"}`,
	}, "\n")
	reply, sid, errMsg := parseDSHVisitJSONL([]byte(raw))
	if errMsg != "" || sid != "sid-xyz" || reply != "在呢幽夜姐姐～ (*ˊᗜˋ*)" {
		t.Fatalf("unexpected parse result: reply=%q sid=%q err=%q", reply, sid, errMsg)
	}
}
