package llm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"AstrumYouye/internal/config"
)

func TestDetectDialectAndSanitize(t *testing.T) {
	if got := DetectDialect("gemini-4-hydrogen-xhigh", "http://127.0.0.1:8317/v1"); got != DialectGemini {
		t.Fatalf("expected gemini, got %s", got)
	}
	if got := DetectDialect("deepseek-flash", "https://api.deepseek.com/v1"); got != DialectDeepSeek {
		t.Fatalf("expected deepseek, got %s", got)
	}
	if got := DetectDialect("o3-mini", "https://api.openai.com/v1"); got != DialectOpenAIReasoning {
		t.Fatalf("expected openai_reasoning, got %s", got)
	}

	gPayload := SanitizePayload("gemini-4-hydrogen-xhigh", "http://127.0.0.1:8317/v1", map[string]any{
		"stream":            true,
		"frequency_penalty": 0.3,
		"presence_penalty":  0.2,
	}, true)
	if _, ok := gPayload["frequency_penalty"]; ok {
		t.Fatalf("gemini should strip frequency_penalty")
	}
	if gPayload["reasoning_effort"] != "none" {
		t.Fatalf("expected reasoning_effort=none, got %v", gPayload["reasoning_effort"])
	}
	if _, ok := gPayload["stream_options"]; !ok {
		t.Fatalf("expected stream_options injected on stream=true")
	}

	dsPayload := SanitizePayload("deepseek-flash", "https://api.deepseek.com/v1", map[string]any{
		"frequency_penalty": 0.3,
	}, true)
	if dsPayload["frequency_penalty"] != 0.3 {
		t.Fatalf("deepseek should preserve frequency_penalty")
	}
}

func TestRecoverTextToolCalls(t *testing.T) {
	xml := `先帮主人查一下 <tool_call>{"name": "kg_search", "arguments": {"keyword": "循迹"}}</tool_call>`
	cleaned, calls := RecoverTextToolCalls(xml)
	if cleaned != "先帮主人查一下" || len(calls) != 1 || calls[0].Function.Name != "kg_search" {
		t.Fatalf("unexpected xml recovery: cleaned=%q calls=%+v", cleaned, calls)
	}

	dsml := `<｜｜DSML｜｜invoke name="search_web"><｜｜DSML｜｜parameter name="keyword">新时代空岛</｜｜DSML｜｜parameter></｜｜DSML｜｜invoke>`
	_, dsmlCalls := RecoverTextToolCalls(dsml)
	if len(dsmlCalls) != 1 || dsmlCalls[0].Function.Name != "search_web" {
		t.Fatalf("unexpected dsml recovery: %+v", dsmlCalls)
	}
}

func TestConsumeSSEAndContentPolicy(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"choices":[{"delta":{"content":"真的加上流式啦？"}}]}`,
		`data: {"choices":[{"delta":{"content":"太好啦~"}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10000,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":9200}}}`,
		`data: [DONE]`,
		``,
	}, "\n")
	var deltas []string
	res, err := ConsumeSSE(strings.NewReader(sse), time.Now(), func(s string) { deltas = append(deltas, s) })
	if err != nil {
		t.Fatalf("ConsumeSSE err: %v", err)
	}
	if res.Content != "真的加上流式啦？太好啦~" {
		t.Fatalf("unexpected content: %q", res.Content)
	}
	if res.Usage.CachedTokens() != 9200 {
		t.Fatalf("expected 9200 cached tokens, got %d", res.Usage.CachedTokens())
	}
	if len(deltas) != 2 {
		t.Fatalf("expected 2 deltas, got %d", len(deltas))
	}

	// CPA HTTP 200 content-policy refusal detection
	policySSE := "data: {\"choices\":[{\"delta\":{\"content\":\"The prompt could not be submitted due to Generative AI Prohibited Use Policy.\"}}]}\ndata: [DONE]\n"
	pres, err := ConsumeSSE(strings.NewReader(policySSE), time.Now(), nil)
	if err != nil || pres.FinishReason != "content_filter" || pres.Content != "" {
		t.Fatalf("expected content_filter block, got %+v err=%v", pres, err)
	}
}

func TestFirstSentenceStreamer(t *testing.T) {
	ctx := context.Background()

	// 1. 颜文字 (*/ω\*) 提前触发，不误拦单星号
	var mu sync.Mutex
	var sent []string
	s := NewFirstSentenceStreamer(func(_ context.Context, text string) error {
		mu.Lock()
		sent = append(sent, text)
		mu.Unlock()
		return nil
	})
	chunks := []string{
		"哼，算你还有点良心，",
		"知道回来哄人家 (*/ω\\*) ",
		"那你可不许再",
		"突然消失这么久了 [MEME:害羞]",
	}
	for _, ch := range chunks {
		s.OnDelta(ctx, ch)
	}
	s.Settle()
	if !s.HasCommitted() || len(sent) != 1 || sent[0] != "哼，算你还有点良心，知道回来哄人家 (*/ω\\*)" {
		t.Fatalf("unexpected early commit: committed=%v sent=%v", s.HasCommitted(), sent)
	}
	tail := StripCommittedPrefix(strings.Join(chunks, ""), s.Committed())
	if tail != "那你可不许再突然消失这么久了 [MEME:害羞]" {
		t.Fatalf("unexpected stripped tail: %q", tail)
	}

	// 1b. 颜文字右侧手势尾巴（如 (￣▽￣)ゞ、(￣▽￣)ノ、(๑•̀ㅂ•́)و✧、(｀∀´)Ψ、(￣▽￣)b）绝不能被劈成两半
	kaomojiCases := []struct {
		full      string
		wantFirst string
		wantTail  string
	}{
		{
			full:      "把树莓派屏幕直接嵌进快递纸盒里，背面还挖了个洞穿线，这硬核极客手工风确实挺有意思的嘛 (￣▽￣)ゞ 不过最后配那张表情包是自己都觉得太抽象了吗~",
			wantFirst: "把树莓派屏幕直接嵌进快递纸盒里，背面还挖了个洞穿线，这硬核极客手工风确实挺有意思的嘛 (￣▽￣)ゞ",
			wantTail:  "不过最后配那张表情包是自己都觉得太抽象了吗~",
		},
		{
			full:      "这个点子听起来还挺厉害的呢 (￣▽￣)ノ 主人要不要现在试一下？",
			wantFirst: "这个点子听起来还挺厉害的呢 (￣▽￣)ノ",
			wantTail:  "主人要不要现在试一下？",
		},
		{
			full:      "哼哼，人家早就帮你准备好了 (｀∀´)Ψ 还不快夸夸幽夜呀！",
			wantFirst: "哼哼，人家早就帮你准备好了 (｀∀´)Ψ",
			wantTail:  "还不快夸夸幽夜呀！",
		},
		{
			full:      "干得漂亮主人，这次真的太稳了 (￣▽￣)b 下次继续保持哦～",
			wantFirst: "干得漂亮主人，这次真的太稳了 (￣▽￣)b",
			wantTail:  "下次继续保持哦～",
		},
	}
	for _, tc := range kaomojiCases {
		parts := SplitBubblesFast(tc.full, 18, 2)
		if len(parts) != 2 || parts[0] != tc.wantFirst || parts[1] != tc.wantTail {
			t.Fatalf("SplitBubblesFast split inside kaomoji: got=%#v want=[%q %q]", parts, tc.wantFirst, tc.wantTail)
		}
		var streamed []string
		ks := NewFirstSentenceStreamer(func(_ context.Context, text string) error {
			streamed = append(streamed, text)
			return nil
		})
		rs := []rune(tc.full)
		for i := 0; i < len(rs); i += 4 {
			e := i + 4
			if e > len(rs) {
				e = len(rs)
			}
			ks.OnDelta(ctx, string(rs[i:e]))
		}
		ks.Settle()
		if len(streamed) != 1 || streamed[0] != tc.wantFirst {
			t.Fatalf("streamer split inside kaomoji: got=%#v want=%q", streamed, tc.wantFirst)
		}
		if gotTail := StripCommittedPrefix(tc.full, ks.Committed()); gotTail != tc.wantTail {
			t.Fatalf("streamer tail mismatch: got=%q want=%q", gotTail, tc.wantTail)
		}
	}

	// 2. 省略号 …… 绝不提前劈断
	var ellSent []string
	s2 := NewFirstSentenceStreamer(func(_ context.Context, text string) error {
		ellSent = append(ellSent, text)
		return nil
	})
	sample := "哼，干嘛学人家说话呀，真是的……那你倒是说呀，主人忙完啦？(*/ω\\*) [MEME:傲娇]"
	runes := []rune(sample)
	for i := 0; i < len(runes); i += 3 {
		end := i + 3
		if end > len(runes) {
			end = len(runes)
		}
		s2.OnDelta(ctx, string(runes[i:end]))
	}
	s2.Settle()
	if len(ellSent) != 0 {
		t.Fatalf("ellipsis should not split early, got %v", ellSent)
	}

	// 3. <layout> / [SKIP] / 单句接 [MEME:] 自动退避
	for _, blocked := range []string{
		"<layout>先想想</layout>才不是担心你呢！后面还有话",
		"[SKIP] 后面不管是什么",
		"晚安主人，梦里也要想着幽夜哦 (｡•̀ᴗ-)✧ [MEME:贴贴]",
	} {
		var bSent []string
		sb := NewFirstSentenceStreamer(func(_ context.Context, text string) error {
			bSent = append(bSent, text)
			return nil
		})
		sb.OnDelta(ctx, blocked)
		sb.Settle()
		if len(bSent) != 0 {
			t.Fatalf("expected blocked for %q, got %v", blocked, bSent)
		}
	}
}

func TestClientFailoverAndNoRetryAfterCommit(t *testing.T) {
	var backupHits atomic.Int32
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream down", http.StatusBadGateway)
	}))
	defer primarySrv.Close()

	backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"备用线兜底成功\"}}]}\ndata: [DONE]\n")
	}))
	defer backupSrv.Close()

	cfg := config.Default()
	cfg.API.LLMBaseURL = primarySrv.URL
	cfg.API.BackupBaseURL = backupSrv.URL
	cfg.Model.LLM = "gemini-4-hydrogen-xhigh"
	cfg.Model.Backup = "deepseek-flash"

	client := NewClient(cfg)
	res, err := client.Chat(context.Background(), []ChatMessage{{Role: "user", Content: "hi"}}, ChatOptions{Stream: true})
	if err != nil || !res.IsFallback || res.Content != "备用线兜底成功" {
		t.Fatalf("expected backup failover, got res=%+v err=%v", res, err)
	}

	// 若流式首句已发出，失败时绝不切备线重试
	client.ResetCircuitBreaker()
	before := backupHits.Load()
	_, err = client.Chat(context.Background(), []ChatMessage{{Role: "user", Content: "hi"}}, ChatOptions{
		Stream:       true,
		HasCommitted: func() bool { return true },
	})
	if err == nil {
		t.Fatalf("expected error when primary fails after commit")
	}
	if backupHits.Load() != before {
		t.Fatalf("backup must NOT be called after stream already committed")
	}

	// DisableBackup=true 且主线成功时，必须正常返回结果而非 (nil, nil)
	var gotSessionHeader string
	okPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSessionHeader = r.Header.Get("X-Session-Id")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"视频解析结果正常"}}]}`))
	}))
	defer okPrimary.Close()
	cfgOK := config.Default()
	cfgOK.API.LLMBaseURL = okPrimary.URL
	cfgOK.API.BackupBaseURL = backupSrv.URL
	cfgOK.Model.LLM = "gemini-4-hydrogen-xhigh"
	cfgOK.Model.Backup = "deepseek-flash"
	clientOK := NewClient(cfgOK)
	okRes, okErr := clientOK.Chat(context.Background(), []ChatMessage{{Role: "user", Content: "看视频"}}, ChatOptions{
		Stream:        false,
		DisableBackup: true,
		SessionID:     "astrumyouye-test-session",
	})
	if okErr != nil || okRes == nil || okRes.Content != "视频解析结果正常" || gotSessionHeader != "astrumyouye-test-session" {
		t.Fatalf("expected non-nil result and X-Session-Id header, got res=%+v err=%v header=%q", okRes, okErr, gotSessionHeader)
	}

	// DisableBackup=true 且主线失败时，绝不切到备线
	before2 := backupHits.Load()
	_, failErr := client.Chat(context.Background(), []ChatMessage{{Role: "user", Content: "看视频"}}, ChatOptions{
		Stream:        false,
		DisableBackup: true,
	})
	if failErr == nil {
		t.Fatalf("expected error when DisableBackup=true fails on primary")
	}
	if backupHits.Load() != before2 {
		t.Fatalf("backup must NOT be called when DisableBackup=true")
	}
}
