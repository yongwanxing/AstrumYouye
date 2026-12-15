package chatctx

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestBuildMessagesUniversalKVCacheAndIceBreak(t *testing.T) {
	a := NewAssembler(8000, 0.65)
	msgs := a.BuildMessages(AssembleInput{
		ChatID:       "1057020972",
		StaticSystem: "静态人设\n\n静态规则",
		History: []HistoryEntry{
			{Role: "user", Content: "旧问题1", Time: "2026年12月07日20:00"},
			{Role: "assistant", Content: "旧回答1", Time: "2026年12月07日20:01"},
		},
		CurrentText: "人家才没有在等你呢",
		CurrentTime: "2026年12月07日20:05",
		Dynamic: DynamicContext{
			Notebook: "答应主人早点睡",
			Diaries:  []string{"昨天主人去滑雪了"},
		},
	})

	// 整个 messages 数组只能有 index 0 唯一一条静态 system
	sysCount := 0
	for i, m := range msgs {
		if m.Role == "system" {
			sysCount++
			if i != 0 {
				t.Fatalf("system message must only be at index 0, found at %d", i)
			}
		}
	}
	if sysCount != 1 {
		t.Fatalf("expected exactly 1 system message, got %d", sysCount)
	}
	lastTxt, _ := msgs[len(msgs)-1].Content.(string)
	if !strings.Contains(lastTxt, "<background_reference") || !strings.Contains(lastTxt, "<current_message>") {
		t.Fatalf("expected XML isolation in trailing user message, got:\n%s", lastTxt)
	}
	if !strings.Contains(lastTxt, "昨天主人去滑雪了") || !strings.Contains(lastTxt, "人家才没有在等你呢") {
		t.Fatalf("missing diary or current message in trailing user message")
	}

	// 破冰模式保留全部历史，不丢弃最后一条
	iceMsgs := a.BuildMessages(AssembleInput{
		ChatID:       "309168793",
		StaticSystem: "静态人设",
		History: []HistoryEntry{
			{Role: "user", Content: "最后一条真实聊天"},
		},
		IceBreak: true,
		Dynamic:  DynamicContext{IceBreakPrompt: "--- 破冰模式指令 ---"},
	})
	if len(iceMsgs) != 3 {
		t.Fatalf("expected [system, user(hist), user(ice_break)], got %d", len(iceMsgs))
	}
	if iceMsgs[1].Content != "最后一条真实聊天" {
		t.Fatalf("ice break should retain all real history, got %v", iceMsgs[1].Content)
	}
}

func TestAnchoredHistoryWindowPreservesPrefix(t *testing.T) {
	a := NewAssembler(1200, 0.65)
	var hist []HistoryEntry
	for i := 0; i < 20; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		hist = append(hist, HistoryEntry{
			Role:    role,
			Content: fmt.Sprintf("第%d条%s", i, strings.Repeat("历史聊天内容", 30)),
		})
	}
	m1 := a.BuildMessages(AssembleInput{ChatID: "G1", StaticSystem: "sys", History: hist[:14], CurrentText: "q1"})
	m2 := a.BuildMessages(AssembleInput{ChatID: "G1", StaticSystem: "sys", History: hist[:15], CurrentText: "q2"})
	if len(m1) >= 16 {
		t.Fatalf("expected budget trim, got %d msgs", len(m1))
	}
	// 新增 1 条后仍在 budget 内，锚定起点保持不变（保 KV Cache 命中）
	if m1[1].Content != m2[1].Content {
		t.Fatalf("expected anchored first history message unchanged, got %v vs %v", m1[1].Content, m2[1].Content)
	}
}

func TestAnchoredHistoryWindowShortMessagesNeverSlideEveryTurn(t *testing.T) {
	// 复现真实私聊场景：200 条短消息总 token < 8000，若只按 token 触发锚点会因 SQLite LIMIT 每轮滑动导致跨轮缓存清零；
	// 引入 MaxMsgs(96) 锚定后，窗口跳到低水位（~62条）并锁死锚点，接下来 15 轮新对话 messages[1] 必须逐字不变！
	a := NewAssembler(8000, 0.65)
	var all []HistoryEntry
	for i := 0; i < 200; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		all = append(all, HistoryEntry{
			Role:    role,
			Content: fmt.Sprintf("短消息 #%d 今天天气真不错喵", i),
			Time:    fmt.Sprintf("2026年12月15日21:%02d", i%60),
		})
	}
	base := a.BuildMessages(AssembleInput{ChatID: "P_MASTER", StaticSystem: "sys", History: all[:170], CurrentText: "q0"})
	if len(base) > DefaultHistoryMaxMsgs+2 {
		t.Fatalf("expected MaxMsgs trim, got %d", len(base))
	}
	firstHist := base[1].Content
	// 模拟连续 12 轮每轮新增 2 条消息（user+assistant），同时传入最近 240 条历史池
	for turn := 1; turn <= 12; turn++ {
		end := 170 + turn*2
		m := a.BuildMessages(AssembleInput{ChatID: "P_MASTER", StaticSystem: "sys", History: all[:end], CurrentText: fmt.Sprintf("q%d", turn)})
		if m[1].Content != firstHist {
			t.Fatalf("turn %d broke KV-Cache prefix! want %q, got %q", turn, firstHist, m[1].Content)
		}
	}
}

func TestSummarizeToolResultForHistory(t *testing.T) {
	big, _ := json.Marshal(map[string]any{
		"success": true,
		"content": strings.Repeat("搜索结果正文详情", 2000),
	})
	summary := SummarizeToolResultForHistory(string(big), "search_web", 360)
	if len([]rune(summary)) > 420 {
		t.Fatalf("expected compact summary <= 420 runes, got %d", len([]rune(summary)))
	}
	if !strings.Contains(summary, "search_web") || !strings.Contains(summary, "历史摘要") {
		t.Fatalf("unexpected summary format: %q", summary)
	}
	// 大量空白折叠后短于 limit 时绝不能发生切片越界 panic
	ws := "hello" + strings.Repeat("   \n\t  ", 200) + "world"
	wsSummary := SummarizeToolResultForHistory(ws, "raw", 360)
	if !strings.Contains(wsSummary, "hello world") {
		t.Fatalf("unexpected whitespace summary: %q", wsSummary)
	}
}

func TestKaomojiAntiRepeatHint(t *testing.T) {
	a := NewAssembler(4000, 0.65)
	// 普通中文括号不应触发误报
	mClean := a.BuildMessages(AssembleInput{
		ChatID:       "G_clean",
		StaticSystem: "sys",
		History: []HistoryEntry{
			{Role: "assistant", Content: "这首歌已经下好了（无损FLAC），快听吧"},
		},
		CurrentText: "谢谢",
	})
	if strings.Contains(fmt.Sprint(mClean[len(mClean)-1].Content), "颜文字换花样提醒") {
		t.Fatalf("normal Chinese parentheses should not trigger kaomoji anti-repeat")
	}

	// 近期使用过颜文字，应保留每轮带颜文字设计，同时拉黑刚用过的并推荐新鲜颜文字
	mRep := a.BuildMessages(AssembleInput{
		ChatID:       "G_rep",
		StaticSystem: "sys",
		History: []HistoryEntry{
			{Role: "assistant", Content: "晚安呀 (￣ω￣)"},
			{Role: "user", Content: "再聊一会"},
			{Role: "assistant", Content: "好吧陪你一会 (｡•̀ᴗ-)✧"},
		},
		CurrentText: "嗯嗯",
	})
	last := fmt.Sprint(mRep[len(mRep)-1].Content)
	if !strings.Contains(last, "严禁再重复上面这几个") || !strings.Contains(last, "(￣ω￣)") || !strings.Contains(last, "(｡•̀ᴗ-)✧") || !strings.Contains(last, "继续带一个") {
		t.Fatalf("expected kaomoji variety hint, got: %s", last)
	}
}

func TestBuildMessagesWithAttachmentsAndForceReply(t *testing.T) {
	a := NewAssembler(4000, 0.65)
	msgs, refs := a.BuildMessagesWithAttachments(AssembleInput{
		ChatID:       "G_VISION",
		StaticSystem: "静态人设",
		History: []HistoryEntry{
			{Role: "user", Content: "纯文字消息"},
			{Role: "assistant", Content: "回复1"},
			{
				Role:    "user",
				Content: "上轮发的图片 [img:003]",
				ImageAttachments: []ImageAttachment{
					{Index: "003", Path: "/tmp/img003.png"},
				},
			},
		},
		CurrentText: "幽夜我也想看你画这样",
		ForceReply:  true,
	})
	if len(refs) != 1 || refs[0].MessageIndex != 3 || len(refs[0].Attachments) != 1 || refs[0].Attachments[0].Index != "003" {
		t.Fatalf("expected exact MessageIndex=3 for historical image turn, got %+v", refs)
	}
	if !strings.Contains(fmt.Sprint(msgs[refs[0].MessageIndex].Content), "上轮发的图片") {
		t.Fatalf("MessageIndex mismatch: %v", msgs[refs[0].MessageIndex].Content)
	}
	lastTxt := fmt.Sprint(msgs[len(msgs)-1].Content)
	if !strings.Contains(lastTxt, "【强制回复】") || !strings.Contains(lastTxt, "绝不许输出 [SKIP]") {
		t.Fatalf("expected force reply constraint inside current message, got: %s", lastTxt)
	}
	// 确认仍只有 index 0 唯一静态 system，不破坏 KV Cache
	for i := 1; i < len(msgs); i++ {
		if msgs[i].Role == "system" {
			t.Fatalf("unexpected non-zero system message at %d", i)
		}
	}
}
