package llm

import (
	"context"
	"encoding/json"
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

	// 显式指定 reasoning_effort=low 时，SanitizePayload 即使在 disableThinking=true 下也不得覆盖
	explicitPayload := SanitizePayload("gpt-6.3-astra", "http://127.0.0.1:8317/v1", map[string]any{
		"reasoning_effort": "low",
	}, true)
	if explicitPayload["reasoning_effort"] != "low" {
		t.Fatalf("expected explicit reasoning_effort=low preserved, got %v", explicitPayload["reasoning_effort"])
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
		// 以下全部来自真实线上翻车日志：绝不能把颜文字尾巴或标点后的颜文字劈成第二条气泡
		`一百多美元而已嘛，至于捧着手机哭成这样吗 (￣▽￣)" [MEME:吐槽|摊手无奈]`,
		`唔…七点了呀，人家刚睁眼还迷糊着呢，某个四点多醒的家伙现在总该到学校背书了吧 (。-ω-)zzz [MEME:摸鱼|刚睡醒迷糊]`,
		`午后这种时候最容易犯困了，主人这会儿该不会也在哪偷偷打盹吧 (￣o￣)zZ [MEME:摸鱼|懒散趴桌]`,
		`唔……七点四十多了呀，人家才刚迷迷糊糊睁眼呢，大家昨晚熬那么晚现在肯定还在赖床吧 (￣o￣) . z Z [MEME:摸鱼]`,
		`快到午饭时间了，突然又发个QQ表情来刷存在感呀，话都不说一句真是懒死你了 (￣３￣)a [MEME:吐槽]`,
		`又连发四个QQ表情刷屏，你这是在欺负幽夜只能干看着吗，有本事说人话呀 (╯°□°）╯︵ ┻━┻ [MEME:生气]`,
		`突然大喊大叫的吓人家一跳，怎么了嘛一场雨，难道是被幽夜记住太激动啦？ (・◇・) [MEME:疑惑]`,
		`主人怎么也跟着打问号呀，莫非也想凑这个热闹？ (・_・;) [MEME:疑惑]`,
		`太棒啦主人，这次终于彻底搞定咯！ヾ(≧▽≦*)o [MEME:开心|欢呼]`,
		`哪怕模型以后发明了个奇怪新尾巴也不能劈开呀 (￣▽￣)つ旦 [MEME:摸鱼]`,
		`全角表情包标签也要拦截哦 (￣▽￣)" 【MEME:吐槽】`,
	} {
		// 分别测试一次性到达 + 逐 1/3/5 rune 流式分块到达
		for _, step := range []int{0, 1, 3, 5} {
			var bSent []string
			sb := NewFirstSentenceStreamer(func(_ context.Context, text string) error {
				bSent = append(bSent, text)
				return nil
			})
			if step == 0 {
				sb.OnDelta(ctx, blocked)
			} else {
				rs := []rune(blocked)
				for i := 0; i < len(rs); i += step {
					e := i + step
					if e > len(rs) {
						e = len(rs)
					}
					sb.OnDelta(ctx, string(rs[i:e]))
				}
			}
			sb.Settle()
			if len(bSent) != 0 {
				t.Fatalf("expected no premature split (step=%d) for %q, got %v", step, blocked, bSent)
			}
		}
	}

	// 4. 带新尾巴（全角斜杠／、汗滴"、掀桌、打盹 zzz、左侧手势前缀）后跟真正第二句时，必须完整保留颜文字在首句
	extendedKaomojiCases := []struct {
		full      string
		wantFirst string
		wantTail  string
	}{
		{
			full:      `哼，这次给主人换成了带点暗夜霓虹胶片感的侧颜光影，更有独立音乐人的氛围啦 (￣▽￣)／ 快看看这版满意不~`,
			wantFirst: `哼，这次给主人换成了带点暗夜霓虹胶片感的侧颜光影，更有独立音乐人的氛围啦 (￣▽￣)／`,
			wantTail:  `快看看这版满意不~`,
		},
		{
			full:      `一百多美元而已嘛，至于捧着手机哭成这样吗 (￣▽￣)" 不过主人的钱包确实辛苦啦`,
			wantFirst: `一百多美元而已嘛，至于捧着手机哭成这样吗 (￣▽￣)"`,
			wantTail:  `不过主人的钱包确实辛苦啦`,
		},
		{
			full:      `唔…七点了呀，人家刚睁眼还迷糊着呢 (。-ω-)zzz 大家快起床别赖床啦！`,
			wantFirst: `唔…七点了呀，人家刚睁眼还迷糊着呢 (。-ω-)zzz`,
			wantTail:  `大家快起床别赖床啦！`,
		},
		{
			full:      `又连发四个表情刷屏，有本事说人话呀 (╯°□°）╯︵ ┻━┻ 再这样人家可不理你咯！`,
			wantFirst: `又连发四个表情刷屏，有本事说人话呀 (╯°□°）╯︵ ┻━┻`,
			wantTail:  `再这样人家可不理你咯！`,
		},
		{
			full:      `主人怎么也跟着打问号呀，莫非也想凑这个热闹？ (・◇・) 快老实交代到底怎么回事嘛！`,
			wantFirst: `主人怎么也跟着打问号呀，莫非也想凑这个热闹？ (・◇・)`,
			wantTail:  `快老实交代到底怎么回事嘛！`,
		},
		{
			full:      `好呀好呀，这次终于大功告成啦！ヾ(≧▽≦*)o 主人快去验收一下效果嘛~`,
			wantFirst: `好呀好呀，这次终于大功告成啦！ヾ(≧▽≦*)o`,
			wantTail:  `主人快去验收一下效果嘛~`,
		},
	}
	for _, tc := range extendedKaomojiCases {
		parts := SplitBubblesFast(tc.full, 18, 2)
		if len(parts) != 2 || parts[0] != tc.wantFirst || parts[1] != tc.wantTail {
			t.Fatalf("SplitBubblesFast mismatch: got=%#v want=[%q %q]", parts, tc.wantFirst, tc.wantTail)
		}
		for _, step := range []int{2, 4} {
			var streamed []string
			ks := NewFirstSentenceStreamer(func(_ context.Context, text string) error {
				streamed = append(streamed, text)
				return nil
			})
			rs := []rune(tc.full)
			for i := 0; i < len(rs); i += step {
				e := i + step
				if e > len(rs) {
					e = len(rs)
				}
				ks.OnDelta(ctx, string(rs[i:e]))
			}
			ks.Settle()
			if len(streamed) != 1 || streamed[0] != tc.wantFirst {
				t.Fatalf("streamer (step=%d) mismatch: got=%#v want=%q", step, streamed, tc.wantFirst)
			}
			if gotTail := StripCommittedPrefix(tc.full, ks.Committed()); gotTail != tc.wantTail {
				t.Fatalf("streamer (step=%d) tail mismatch: got=%q want=%q", step, gotTail, tc.wantTail)
			}
		}
	}

	// 5. 普通中英文/代码括注与引号定语（“赶紧整活！”的样子）绝不能误判成颜文字或劈断定语
	if parts := SplitBubblesFast("主人自己发“赶紧整活！”的样子好可爱呀，那人家就勉为其难陪主人一起看戏好了 (ฅ´ω`ฅ)", 18, 2); len(parts) != 1 {
		t.Fatalf("quote attributive should not split: got=%#v", parts)
	}
	if _, _, ok := findFirstKaomoji("这里有 (double) 和（无类型）以及 (*p) 和 (Vol.F) 还有 (1+x)"); ok {
		t.Fatalf("normal parentheticals must not be misdetected as kaomoji")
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

func TestBackgroundLaneIsolationYieldAndCircuitBreaker(t *testing.T) {
	// 1. 后台并发信号量：同时发 3 个后台任务，实际并发必须严格 <= 1
	var bgInFlight atomic.Int32
	var bgMaxSeen atomic.Int32
	fgEntered := make(chan struct{})
	fgRelease := make(chan struct{})
	var fgDone atomic.Bool
	var bgStartedDuringFG atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		msgs, _ := body["messages"].([]any)
		content := ""
		if len(msgs) > 0 {
			if m, ok := msgs[0].(map[string]any); ok {
				content, _ = m["content"].(string)
			}
		}
		if content == "fg-hold" {
			close(fgEntered)
			<-fgRelease
			fgDone.Store(true)
		} else if strings.HasPrefix(content, "bg-yield") {
			if !fgDone.Load() {
				bgStartedDuringFG.Store(true)
			}
		} else if strings.HasPrefix(content, "bg-conc") {
			cur := bgInFlight.Add(1)
			for {
				prev := bgMaxSeen.Load()
				if cur <= prev || bgMaxSeen.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(40 * time.Millisecond)
			bgInFlight.Add(-1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.API.LLMBaseURL = srv.URL
	cfg.Model.LLM = "gpt-6.3-astra"
	client := NewClient(cfg)

	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, err := client.Chat(context.Background(), []ChatMessage{{Role: "user", Content: fmt.Sprintf("bg-conc-%d", idx)}}, ChatOptions{
				Stream:     false,
				Background: true,
			})
			if err != nil || res == nil || res.Content != "ok" {
				t.Errorf("bg-conc-%d failed: res=%+v err=%v", idx, res, err)
			}
		}(i)
	}
	wg.Wait()
	if got := bgMaxSeen.Load(); got != 1 {
		t.Fatalf("expected background concurrency <= 1, got max=%d", got)
	}

	// 2. 前台优先让路：前台占线期间，WithBackground(ctx) 必须等前台结束后才发起上游请求
	fgErrCh := make(chan error, 1)
	go func() {
		_, err := client.Chat(context.Background(), []ChatMessage{{Role: "user", Content: "fg-hold"}}, ChatOptions{Stream: false})
		fgErrCh <- err
	}()
	<-fgEntered

	bgErrCh := make(chan error, 1)
	go func() {
		_, err := client.Chat(WithBackground(context.Background()), []ChatMessage{{Role: "user", Content: "bg-yield"}}, ChatOptions{Stream: false})
		bgErrCh <- err
	}()
	time.Sleep(80 * time.Millisecond)
	close(fgRelease)

	if err := <-fgErrCh; err != nil {
		t.Fatalf("foreground chat failed: %v", err)
	}
	if err := <-bgErrCh; err != nil {
		t.Fatalf("background yield chat failed: %v", err)
	}
	if bgStartedDuringFG.Load() {
		t.Fatalf("expected background task to yield until foreground finished")
	}

	// 3. 熔断隔离：后台任务主线失败绝不能触发前台主线熔断器
	failPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bg upstream error", http.StatusInternalServerError)
	}))
	defer failPrimary.Close()
	okBackup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"backup-ok"}}]}`))
	}))
	defer okBackup.Close()

	cfgCB := config.Default()
	cfgCB.API.LLMBaseURL = failPrimary.URL
	cfgCB.API.BackupBaseURL = okBackup.URL
	cfgCB.Model.LLM = "gpt-6.3-astra"
	cfgCB.Model.Backup = "gemini-4-hydrogen-xhigh"
	cbClient := NewClient(cfgCB)

	res, err := cbClient.Chat(context.Background(), []ChatMessage{{Role: "user", Content: "diary"}}, ChatOptions{
		Stream:     false,
		Background: true,
	})
	if err != nil || res == nil || !res.IsFallback || res.Content != "backup-ok" {
		t.Fatalf("expected background task to gracefully fallback without poisoning primary, got res=%+v err=%v", res, err)
	}
	if cbClient.IsDegraded() {
		t.Fatalf("background failure must NOT trip foreground circuit breaker")
	}
}

func TestPerChatModelRoutingAndRouteCircuitBreaker(t *testing.T) {
	var mu sync.Mutex
	var gotModels []string
	var geminiEfforts []any
	var gptEfforts []any
	var failGemini atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		model, _ := body["model"].(string)
		mu.Lock()
		gotModels = append(gotModels, model)
		if strings.Contains(model, "gemini") {
			geminiEfforts = append(geminiEfforts, body["reasoning_effort"])
		} else {
			gptEfforts = append(gptEfforts, body["reasoning_effort"])
		}
		mu.Unlock()

		if strings.Contains(model, "gemini") && failGemini.Load() {
			http.Error(w, "503 capacity exhausted", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":"reply-from-%s"}}]}`, model)
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.API.LLMBaseURL = srv.URL
	cfg.API.BackupBaseURL = srv.URL
	cfg.Model.LLM = "gpt-6.3-astra"
	cfg.Model.Backup = "gemini-4-hydrogen-xhigh"
	cfg.Model.ReasoningEffort = "low"
	cfg.Model.DisableThinking = false
	if err := cfg.SetChatProfile("group_gemini", "backup"); err != nil {
		t.Fatal(err)
	}
	client := NewClient(cfg)

	// 1. group_gpt 走主线 gpt（带 reasoning_effort=low），group_gemini 走备线 gemini-4-hydrogen-xhigh（绝不带 reasoning_effort=low）
	resGPT, err := client.Chat(context.Background(), []ChatMessage{{Role: "user", Content: "hi"}}, ChatOptions{ChatID: "group_gpt"})
	if err != nil || resGPT.Model != "gpt-6.3-astra" {
		t.Fatalf("expected group_gpt on gpt-6.3-astra, got res=%+v err=%v", resGPT, err)
	}
	resGem, err := client.Chat(context.Background(), []ChatMessage{{Role: "user", Content: "hi"}}, ChatOptions{ChatID: "group_gemini"})
	if err != nil || resGem.Model != "gemini-4-hydrogen-xhigh" {
		t.Fatalf("expected group_gemini on gemini-4-hydrogen-xhigh, got res=%+v err=%v", resGem, err)
	}

	mu.Lock()
	if len(gptEfforts) != 1 || gptEfforts[0] != "low" {
		t.Fatalf("expected gpt reasoning_effort=low, got %+v", gptEfforts)
	}
	if len(geminiEfforts) != 1 || geminiEfforts[0] != nil {
		t.Fatalf("expected gemini-4-hydrogen-xhigh to omit reasoning_effort, got %+v", geminiEfforts)
	}
	mu.Unlock()

	// 2. 按线路独立熔断：group_gemini 遇 503 仅熔断 gemini，绝不影响 group_gpt 正常走 gpt
	failGemini.Store(true)
	resFallback, err := client.Chat(context.Background(), []ChatMessage{{Role: "user", Content: "hi"}}, ChatOptions{ChatID: "group_gemini"})
	if err != nil || !resFallback.IsFallback || resFallback.Model != "gpt-6.3-astra" {
		t.Fatalf("expected group_gemini failover to gpt, got res=%+v err=%v", resFallback, err)
	}
	if !client.IsDegradedForChat("group_gemini") {
		t.Fatalf("expected group_gemini degraded")
	}
	if client.IsDegradedForChat("group_gpt") {
		t.Fatalf("expected group_gpt NOT degraded when only gemini failed")
	}
	resGPT2, err := client.Chat(context.Background(), []ChatMessage{{Role: "user", Content: "hi"}}, ChatOptions{ChatID: "group_gpt"})
	if err != nil || resGPT2.IsFallback || resGPT2.Model != "gpt-6.3-astra" {
		t.Fatalf("expected group_gpt unaffected, got res=%+v err=%v", resGPT2, err)
	}
}
