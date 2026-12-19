package pipeline

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"AstrumYouye/internal/config"
)

func TestDebounceForceReplyMergesFollowupAndDoesNotLeak(t *testing.T) {
	type callRecord struct {
		batch []IncomingMessage
		force bool
	}
	var mu sync.Mutex
	var calls []callRecord

	q := NewDebounceQueue(450*time.Millisecond, 150*time.Millisecond, func(_ context.Context, _, _ string, batch []IncomingMessage, forceReply, _ bool) {
		mu.Lock()
		calls = append(calls, callRecord{batch: batch, force: forceReply})
		mu.Unlock()
	})

	ctx := context.Background()
	// 先发强呼「给幽夜加了流式」，30ms 后紧接着补充「然后再观察一下速度」（未重复点名）
	q.Enqueue(ctx, &IncomingMessage{RawText: "给幽夜加了流式", Called: true}, "G", "group", true, true, false)
	time.Sleep(30 * time.Millisecond)
	q.Enqueue(ctx, &IncomingMessage{RawText: "然后再观察一下速度", Called: false}, "G", "group", true, false, false)

	// 等待短窗口结束（远小于 450ms 完整防抖）
	time.Sleep(240 * time.Millisecond)
	mu.Lock()
	if len(calls) != 1 || len(calls[0].batch) != 2 || !calls[0].force {
		t.Fatalf("expected 1 merged force batch of 2 msgs within short window, got %+v", calls)
	}
	mu.Unlock()

	// 后续普通闲聊绝不继承上一轮强呼，必须等满 450ms
	q.Enqueue(ctx, &IncomingMessage{RawText: "随便聊聊"}, "G", "group", true, false, false)
	time.Sleep(180 * time.Millisecond)
	mu.Lock()
	if len(calls) != 1 {
		t.Fatalf("normal message should wait full debounce, fired early: %d", len(calls))
	}
	mu.Unlock()
	time.Sleep(360 * time.Millisecond)
	mu.Lock()
	if len(calls) != 2 || calls[1].force {
		t.Fatalf("expected 2nd call as non-force after full debounce, got %+v", calls)
	}
	mu.Unlock()
}

func TestDecisionEngineAndIceBreak(t *testing.T) {
	cfg := config.Default()
	eng := NewDecisionEngine(cfg)

	// 叫其他 bot 必须静默
	r := eng.Decide("G1", "group", []IncomingMessage{{RawText: "月白画图"}}, false, false, true)
	if r.ShouldReply {
		t.Fatalf("should stay silent when calling other bot")
	}
	// 强呼直通
	r2 := eng.Decide("G1", "group", []IncomingMessage{{RawText: "幽夜"}}, true, false, false)
	if !r2.ShouldReply {
		t.Fatalf("force reply should pass")
	}
	// 破冰文案包含时段与最近发言防复读提示
	prompt := BuildIceBreakInstructions(time.Date(2026, 12, 7, 23, 15, 0, 0, time.Local), []string{"刚才聊到显卡了"})
	if !strings.Contains(prompt, "破冰模式指令") || !strings.Contains(prompt, "刚才聊到显卡了") {
		t.Fatalf("unexpected ice break prompt: %s", prompt)
	}
}

func TestGroupEchoDetector(t *testing.T) {
	det := NewGroupEchoDetector(2, 2*time.Minute, 10*time.Minute, 30*time.Minute)
	now := time.Now()
	// BOT 不计入队形
	if p := det.ObserveBatch("G", []IncomingMessage{{UserID: 1, IsBot: true, RawText: "草"}, {UserID: 2, IsBot: true, RawText: "草"}}, now); p != "" {
		t.Fatalf("bots should not trigger echo, got %q", p)
	}
	// 2 位不同真人触发
	if p := det.ObserveBatch("G", []IncomingMessage{{UserID: 10, RawText: "好耶"}, {UserID: 20, RawText: "好耶"}}, now); p != "好耶" {
		t.Fatalf("expected echo '好耶', got %q", p)
	}
	// 冷却期内不再触发
	if p := det.ObserveBatch("G", []IncomingMessage{{UserID: 30, RawText: "好耶"}, {UserID: 40, RawText: "好耶"}}, now.Add(time.Minute)); p != "" {
		t.Fatalf("expected cooldown suppression, got %q", p)
	}
}

func TestSmoothTimeWeightBioclock(t *testing.T) {
	sleep := SmoothTimeWeight(time.Date(2026, 12, 8, 3, 0, 0, 0, time.Local))
	if sleep < 0.2 || sleep > 0.35 {
		t.Fatalf("expected deep sleep bioclock ~0.25, got %.3f", sleep)
	}
	morning := SmoothTimeWeight(time.Date(2026, 12, 8, 8, 0, 0, 0, time.Local))
	if morning < 1.2 || morning > 1.5 {
		t.Fatalf("expected morning peak >1.2, got %.3f", morning)
	}
	evening := SmoothTimeWeight(time.Date(2026, 12, 8, 20, 0, 0, 0, time.Local))
	if evening < 1.2 || evening > 1.5 {
		t.Fatalf("expected evening peak >1.2, got %.3f", evening)
	}
	if evening <= sleep*3 {
		t.Fatalf("expected evening peak >> deep sleep, got evening=%.3f sleep=%.3f", evening, sleep)
	}
}

func TestDecisionEngineEnergyBotLoopAndSnapshot(t *testing.T) {
	cfg := config.Default()
	eng := NewDecisionEngine(cfg)

	// 非线性活跃度收敛：永不超过 10.0，半衰生效
	for i := 0; i < 60; i++ {
		act := eng.BoostActivity("G2", 1)
		if act > 10.0001 {
			t.Fatalf("activity exceeded 10.0: %.4f", act)
		}
	}
	beforeDecay := eng.Snapshot()
	eng.DecayAllActivities()
	afterDecay := eng.Snapshot()
	if len(beforeDecay) != 1 || len(afterDecay) != 1 || afterDecay[0].Activity >= beforeDecay[0].Activity {
		t.Fatalf("expected activity decay, before=%+v after=%+v", beforeDecay, afterDecay)
	}
	if afterDecay[0].BioWeight < 0.2 || afterDecay[0].BioWeight > 1.5 || afterDecay[0].DesirePct <= 0 {
		t.Fatalf("unexpected snapshot telemetry: %+v", afterDecay[0])
	}

	// 低精力拦截普通人，但放行主人（高分）
	eng.mu.Lock()
	st := eng.getOrCreateLocked("G_LOW", time.Now())
	st.Energy = cfg.Energy.MinActive - 5
	eng.mu.Unlock()
	rLow := eng.Decide("G_LOW", "group", []IncomingMessage{{UserID: 123, RawText: "今天天气不错"}}, false, false, false)
	if rLow.ShouldReply || rLow.Reason != "low_energy_no_master" {
		t.Fatalf("expected low_energy_no_master, got %+v", rLow)
	}

	// 防 Bot 套娃：连续 3 轮纯 Bot 回复后第 4 轮必须拦截，真人消息到来后清零
	for i := 0; i < maxConsecutiveBotTurns; i++ {
		r := eng.Decide("G_BOT", "group", []IncomingMessage{{UserID: 999, IsBot: true, RawText: "幽夜"}}, true, false, false)
		if !r.ShouldReply {
			t.Fatalf("turn %d should pass before limit, got %+v", i+1, r)
		}
	}
	rBlocked := eng.Decide("G_BOT", "group", []IncomingMessage{{UserID: 999, IsBot: true, RawText: "幽夜"}}, true, false, false)
	if rBlocked.ShouldReply || rBlocked.Reason != "consecutive_bot_limit" {
		t.Fatalf("expected consecutive_bot_limit on turn 4, got %+v", rBlocked)
	}
	rReset := eng.Decide("G_BOT", "group", []IncomingMessage{{UserID: 1001, IsBot: false, RawText: "幽夜"}}, true, false, false)
	if !rReset.ShouldReply {
		t.Fatalf("human message should reset consecutive bot counter, got %+v", rReset)
	}

	// 校验 1:1 Python 数值：话题激素 0*0.6 + 0.5*80 = 40.0，非白名单 bot 门槛 = 58 + 40 = 98
	rHormone := eng.Decide("G_PY", "group", []IncomingMessage{
		{UserID: 1002, IsBot: false, RawText: "今天下雨了"},
		{UserID: 8888, IsBot: true, RawText: "确实"},
	}, false, false, false, 0.5)
	if rHormone.Hormone < 39.9 || rHormone.Hormone > 40.1 {
		t.Fatalf("expected Python hormone=40.0, got %.2f", rHormone.Hormone)
	}
	if rHormone.Threshold != 98.0 {
		t.Fatalf("expected Python threshold=98 (58+40), got %.1f", rHormone.Threshold)
	}
	// 真人命中关键词（主人/哥哥）直接放行
	rKw := eng.Decide("G_PY", "group", []IncomingMessage{{UserID: 1002, IsBot: false, RawText: "主人好呀"}}, false, false, false)
	if !rKw.ShouldReply || rKw.Reason != "force_or_human_calling" {
		t.Fatalf("expected human_calling pass, got %+v", rKw)
	}
}

func TestReplyWatchExpectationAndCancel(t *testing.T) {
	high := ExpectationScore("主人吃晚饭了吗？[MEME:委屈|拽衣角]", 0.8, 0.8, 0.6)
	low := ExpectationScore("好的，我知道了。", 0.5, 0.5, 0.2)
	if high < watchThreshold {
		t.Fatalf("expected question expectation >= %.2f, got %.2f", watchThreshold, high)
	}
	if low >= watchThreshold {
		t.Fatalf("expected statement expectation < %.2f, got %.2f", watchThreshold, low)
	}

	w := NewReplyWatch()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// 高分消息应大概率订阅成功（构造满分 0.90 避开 ±0.10 抖动边界）
	ok := w.MaybeSubscribe(ctx, "G_WATCH", "group", "主人还在吗？回答我好不好？", 1.0, 1.0, 1.0, func(_, _ string, _ int) {})
	if !ok {
		t.Fatalf("expected ReplyWatch subscription to be created")
	}
	w.OnHumanMessage("G_WATCH")
	w.mu.Lock()
	_, stillActive := w.watches["G_WATCH"]
	w.mu.Unlock()
	if stillActive {
		t.Fatalf("expected OnHumanMessage to cancel active watch")
	}
}

func TestBareNameCallAndOneShotListener(t *testing.T) {
	// 1. 纯叫名字正例与反例判定
	barePos := []string{
		"幽夜～～",
		"@幽夜 ",
		"幽夜在吗？",
		"喂 幽夜呀~",
		"幽夜在不",
		"幽夜魅魔姬～",
	}
	for _, s := range barePos {
		if !IsBareNameCall(s, "幽夜", "幽夜魅魔姬") {
			t.Fatalf("expected %q to be recognized as bare name call", s)
		}
	}
	bareNeg := []string{
		"幽夜帮我查个歌",
		"幽夜 [图片]",
		"幽夜晚安",
		"幽夜 贴贴",
		"幽夜你看看这个网页",
		"贴贴～",
	}
	for _, s := range bareNeg {
		if IsBareNameCall(s, "幽夜", "幽夜魅魔姬") {
			t.Fatalf("expected %q NOT to be bare name call", s)
		}
	}

	// 2. MentionsOtherUser 检测
	if !MentionsOtherUser("[CQ:at,qq=99999] 干嘛", nil, 9000001) {
		t.Fatalf("expected MentionsOtherUser true for other qq")
	}
	if MentionsOtherUser("[CQ:at,qq=9000001] 幽夜", nil, 9000001) {
		t.Fatalf("expected MentionsOtherUser false for self qq")
	}

	// 3. BareCallListener：60s 内同一人接话命中一次后立刻销毁；其他人不触发；转头 @ 别人放弃并销毁；超时失效
	now := time.Date(2026, 12, 17, 14, 26, 16, 0, time.Local)
	bc := NewBareCallListener(60 * time.Second)
	bc.nowFn = func() time.Time { return now }

	bc.Arm("1000001", 2000001)
	// 别人说话不触发也不消耗目标人的监听
	if bc.Consume("1000001", 2000002, false) {
		t.Fatalf("other user should not consume target's bare-call listener")
	}
	// 14 秒后同一人回「贴贴～」应精准命中
	now = now.Add(14 * time.Second)
	if !bc.Consume("1000001", 2000001, false) {
		t.Fatalf("expected same user follow-up within 60s to hit")
	}
	// 严格单次消耗：第 3 句「哦豁」绝不再触发
	now = now.Add(5 * time.Second)
	if bc.Consume("1000001", 2000001, false) {
		t.Fatalf("listener must be one-shot and not fire twice")
	}

	// 再次 Arm，若对方转头 @ 别人则放弃触发并立刻销毁
	bc.Arm("1000001", 2000001)
	if bc.Consume("1000001", 2000001, true) {
		t.Fatalf("should skip when user targets someone else")
	}
	if bc.Consume("1000001", 2000001, false) {
		t.Fatalf("listener should be consumed even when skipped")
	}

	// 再次 Arm，超过 60s 自动过期
	bc.Arm("1000001", 2000001)
	now = now.Add(61 * time.Second)
	if bc.Consume("1000001", 2000001, false) {
		t.Fatalf("listener must expire after 60s")
	}
}

func TestBareCallEndToEndSimulation(t *testing.T) {
	cfg := config.Default()
	cfg.RobotName = "幽夜"
	cfg.Connection.QQ = 9000001
	cfg.Energy.Initial = 36.8
	cfg.Energy.CostPerReply = 8.3
	cfg.Energy.MinActive = 35.0

	eng := NewDecisionEngine(cfg)
	bc := NewBareCallListener(60 * time.Second)
	now := time.Date(2026, 12, 17, 14, 26, 5, 0, time.Local)
	bc.nowFn = func() time.Time { return now }

	type stepOut struct {
		called    bool
		followUp  bool
		dec       DecisionResult
		armedNext bool
	}
	simulateTurn := func(chatID string, uid int64, name, raw string) stepOut {
		clean := SanitizeUserText(raw)
		xml := BuildSafeMessageXML(name, uid, 1, false, clean)
		called := strings.Contains(strings.ToLower(clean), strings.ToLower(cfg.RobotName)) ||
			strings.Contains(raw, "[CQ:at,qq=9000001]")
		followUp := false
		if called {
			bc.Cancel(chatID, uid)
		} else {
			other := MentionsOtherUser(raw, nil, cfg.Connection.QQ) || cfg.MessageTargetsOtherBot(chatID, raw, nil, false)
			if bc.Consume(chatID, uid, other) {
				called = true
				followUp = true
			}
		}
		msg := IncomingMessage{
			ChatID:           chatID,
			Mode:             "group",
			UserID:           uid,
			Name:             name,
			RawText:          raw,
			Content:          xml,
			Called:           called,
			BareCallFollowUp: followUp,
		}
		dec := eng.Decide(chatID, "group", []IncomingMessage{msg}, called, false, false)
		armed := false
		if dec.ShouldReply {
			eng.ConsumeEnergy(chatID)
			body, _ := ExtractSafeMessageBody(msg.Content)
			if !msg.BareCallFollowUp && msg.Called && IsBareNameCall(body, cfg.RobotName, cfg.RobotName+"魅魔姬") {
				bc.Arm(chatID, uid)
				armed = true
			}
		}
		return stepOut{called: called, followUp: followUp, dec: dec, armedNext: armed}
	}

	// 场景 A：复现今天 14:26 翻车现场（精力初始 36.8，回复完跌到 28.5 < MinActive=35）
	s1 := simulateTurn("G1", 2000001, "小逸", "幽夜～～")
	t.Logf("[场景A-1] 小逸发「幽夜～～」 -> shouldReply=%v reason=%s armed60s=%v", s1.dec.ShouldReply, s1.dec.Reason, s1.armedNext)
	if !s1.dec.ShouldReply || !s1.armedNext {
		t.Fatalf("scene A-1 failed: %+v", s1)
	}

	now = now.Add(14 * time.Second)
	s2 := simulateTurn("G1", 2000001, "小逸", "贴贴～")
	t.Logf("[场景A-2] 14s后小逸发「贴贴～」(精力=%.1f) -> followUp=%v shouldReply=%v reason=%s armedNext=%v", s2.dec.Energy, s2.followUp, s2.dec.ShouldReply, s2.dec.Reason, s2.armedNext)
	if !s2.followUp || !s2.dec.ShouldReply || s2.armedNext {
		t.Fatalf("scene A-2 failed: %+v", s2)
	}

	now = now.Add(5 * time.Second)
	s3 := simulateTurn("G1", 2000001, "小逸", "哦豁")
	t.Logf("[场景A-3] 5s后小逸发「哦豁」 -> followUp=%v shouldReply=%v reason=%s", s3.followUp, s3.dec.ShouldReply, s3.dec.Reason)
	if s3.followUp || s3.dec.ShouldReply {
		t.Fatalf("scene A-3 should NOT reply (no chattiness): %+v", s3)
	}

	// 场景 B：带正事的普通呼唤 -> 不开监听，后续「谢啦」绝不强行搭话
	b1 := simulateTurn("G2", 2000001, "小逸", "幽夜帮我查个歌")
	t.Logf("[场景B-1] 小逸发「幽夜帮我查个歌」 -> shouldReply=%v armed60s=%v", b1.dec.ShouldReply, b1.armedNext)
	if !b1.dec.ShouldReply || b1.armedNext {
		t.Fatalf("scene B-1 should NOT arm listener: %+v", b1)
	}
	now = now.Add(10 * time.Second)
	b2 := simulateTurn("G2", 2000001, "小逸", "谢啦")
	t.Logf("[场景B-2] 10s后小逸发「谢啦」 -> followUp=%v shouldReply=%v reason=%s", b2.followUp, b2.dec.ShouldReply, b2.dec.Reason)
	if b2.followUp || b2.dec.ShouldReply {
		t.Fatalf("scene B-2 should NOT trigger follow-up: %+v", b2)
	}

	// 场景 C：中途群友插话不抢走监听，小逸随后补一句照常命中
	c1 := simulateTurn("G3", 2000001, "小逸", "幽夜在吗？")
	cMid := simulateTurn("G3", 2000002, "木南", "哈哈")
	now = now.Add(12 * time.Second)
	c2 := simulateTurn("G3", 2000001, "小逸", "今天好冷")
	t.Logf("[场景C] 小逸问在吗(armed=%v) -> 木南插话(followUp=%v) -> 小逸补「今天好冷」(followUp=%v reply=%v)", c1.armedNext, cMid.followUp, c2.followUp, c2.dec.ShouldReply)
	if !c1.armedNext || cMid.followUp || !c2.followUp || !c2.dec.ShouldReply {
		t.Fatalf("scene C failed: c1=%+v cMid=%+v c2=%+v", c1, cMid, c2)
	}

	// 场景 D：喊完名字后转头 @ 别人 -> 自动放弃不抢话
	d1 := simulateTurn("G4", 2000001, "小逸", "幽夜～")
	now = now.Add(8 * time.Second)
	d2 := simulateTurn("G4", 2000001, "小逸", "[CQ:at,qq=2000002] 来打游戏")
	t.Logf("[场景D] 小逸喊幽夜(armed=%v) -> 转头@木南(followUp=%v reply=%v)", d1.armedNext, d2.followUp, d2.dec.ShouldReply)
	if !d1.armedNext || d2.followUp || d2.dec.ShouldReply {
		t.Fatalf("scene D failed: d1=%+v d2=%+v", d1, d2)
	}
}

func TestDebounceQueuePokeMerge(t *testing.T) {
	done := make(chan []IncomingMessage, 1)
	q := NewDebounceQueue(200*time.Millisecond, 60*time.Millisecond, func(_ context.Context, _, _ string, batch []IncomingMessage, _, _ bool) {
		done <- batch
	})
	ctx := context.Background()
	base := "[主人 戳了戳 幽夜]"
	for i := 0; i < 3; i++ {
		q.Enqueue(ctx, &IncomingMessage{
			ChatID:    "1057020972",
			Mode:      "group",
			UserID:    2364852749,
			Name:      "主人",
			RawText:   base,
			Content:   BuildSafeMessageXML("主人", 2364852749, 0, true, base),
			IsMaster:  true,
			Called:    true,
			Source:    "napcat.notice.poke",
			PokeBase:  base,
			PokeCount: 1,
		}, "1057020972", "group", true, true, false)
	}
	select {
	case batch := <-done:
		if len(batch) != 1 {
			t.Fatalf("expected 3 consecutive pokes merged into 1 entry, got %d", len(batch))
		}
		if batch[0].PokeCount != 3 {
			t.Fatalf("expected PokeCount=3, got %d", batch[0].PokeCount)
		}
		if !strings.Contains(batch[0].Content, "[主人 戳了戳 幽夜] x3") {
			t.Fatalf("expected merged XML content to include x3, got %s", batch[0].Content)
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("timed out waiting for merged poke batch")
	}
}

func TestDebounceQueueDrainMidTurn(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var drained []IncomingMessage
	runs := 0
	done := make(chan struct{}, 2)

	var q *DebounceQueue
	q = NewDebounceQueue(120*time.Millisecond, 40*time.Millisecond, func(_ context.Context, chatID, _ string, _ []IncomingMessage, _, _ bool) {
		runs++
		if runs == 1 {
			close(started)
			<-release
			drained = q.DrainMidTurn(chatID)
		}
		done <- struct{}{}
	})

	ctx := context.Background()
	q.Enqueue(ctx, &IncomingMessage{ChatID: "G_MID", Mode: "group", RawText: "第一句"}, "G_MID", "group", false, true, false)
	<-started

	// 回合进行期间又进来了新插话
	q.Enqueue(ctx, &IncomingMessage{ChatID: "G_MID", Mode: "group", RawText: "顺便补充一句"}, "G_MID", "group", true, true, false)
	close(release)
	<-done

	if len(drained) != 1 || drained[0].RawText != "顺便补充一句" {
		t.Fatalf("expected 1 mid-turn message drained, got %+v", drained)
	}
	// 确认被 DrainMidTurn 吸收的插话不会再重复触发第二轮
	select {
	case <-done:
		t.Fatalf("drained mid-turn message should not trigger duplicate turn")
	case <-time.After(180 * time.Millisecond):
	}
}

func TestMultiBotGroupCallAndQuestionThenCallMergesIntoOneBatch(t *testing.T) {
	// 五小只仅在多 Bot 群聊生效，单 Bot 群聊绝不误触发
	cfg := config.Default()
	cfg.Target.GroupMembers = map[string]config.GroupMembers{
		"G_MULTI": {Bots: []string{"Yuki", "月白", "柚子"}},
		"G_SOLO":  {Bots: []string{}},
	}
	if !cfg.CallsGroupBots("G_MULTI", "五小只来回答一下 未来是____") {
		t.Fatalf("expected 五小只 to trigger in multi-bot group")
	}
	if cfg.CallsGroupBots("G_SOLO", "五小只来回答一下") {
		t.Fatalf("expected 五小只 NOT to trigger in single-bot group")
	}

	// 复现防双回：先发普通问句（走长防抖），2s 后补喊「幽夜」（走短防抖），必须合并成 1 批只回 1 次
	var mu sync.Mutex
	var batches [][]IncomingMessage
	done := make(chan struct{}, 2)
	q := NewDebounceQueue(450*time.Millisecond, 60*time.Millisecond, func(_ context.Context, _, _ string, batch []IncomingMessage, forceReply, _ bool) {
		mu.Lock()
		batches = append(batches, append([]IncomingMessage(nil), batch...))
		mu.Unlock()
		if !forceReply {
			t.Errorf("expected merged batch with trailing call to have forceReply=true")
		}
		done <- struct{}{}
	})
	ctx := context.Background()
	q.Enqueue(ctx, &IncomingMessage{UserID: 10001, RawText: "你喜欢吗 需不需要我再修改一回"}, "G_MERGE", "group", true, false, false)
	time.Sleep(100 * time.Millisecond)
	q.Enqueue(ctx, &IncomingMessage{UserID: 10001, RawText: "幽夜", Called: true}, "G_MERGE", "group", true, true, false)

	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatalf("timed out waiting for merged batch")
	}
	select {
	case <-done:
		t.Fatalf("expected single merged reply, got duplicate second turn")
	case <-time.After(200 * time.Millisecond):
	}
	mu.Lock()
	defer mu.Unlock()
	if len(batches) != 1 || len(batches[0]) != 2 {
		t.Fatalf("expected 1 merged batch of 2 messages, got %d batches (%v)", len(batches), batches)
	}
}

func TestDebounceIceBreakDoesNotSwallowBufferAndMaxWait(t *testing.T) {
	var mu sync.Mutex
	var gotBatches [][]IncomingMessage
	var gotIce []bool

	q := NewDebounceQueue(180*time.Millisecond, 70*time.Millisecond, func(_ context.Context, _, _ string, batch []IncomingMessage, _, iceBreak bool) {
		mu.Lock()
		gotBatches = append(gotBatches, batch)
		gotIce = append(gotIce, iceBreak)
		mu.Unlock()
	})
	ctx := context.Background()

	// 1. 缓冲里已有真人消息时触发破冰：破冰必须放弃，绝不吞掉或取消真人消息定时器
	q.Enqueue(ctx, &IncomingMessage{UserID: 1001, RawText: "还没发出去的真人话"}, "G_ICE", "group", true, false, false)
	q.Enqueue(ctx, nil, "G_ICE", "group", false, false, true)
	time.Sleep(260 * time.Millisecond)

	mu.Lock()
	if len(gotBatches) != 1 || gotIce[0] || len(gotBatches[0]) != 1 || gotBatches[0][0].RawText != "还没发出去的真人话" {
		t.Fatalf("ice-break must not swallow pending user message: batches=%+v ice=%+v", gotBatches, gotIce)
	}
	mu.Unlock()

	// 2. 防无限延期：持续每 45ms 发消息，强呼窗口 maxForceWait = 70*3 = 210ms 必须强制放行而不是永远饥饿
	fired := make(chan int, 4)
	q2 := NewDebounceQueue(400*time.Millisecond, 70*time.Millisecond, func(_ context.Context, _, _ string, batch []IncomingMessage, _, _ bool) {
		fired <- len(batch)
	})
	for i := 0; i < 6; i++ {
		q2.Enqueue(ctx, &IncomingMessage{UserID: int64(2000 + i), RawText: "连续刷屏", Called: i == 0}, "G_CAP", "group", true, i == 0, false)
		time.Sleep(45 * time.Millisecond)
	}
	select {
	case n := <-fired:
		if n < 2 {
			t.Fatalf("expected merged batch >=2 before max wait cap, got %d", n)
		}
	case <-time.After(400 * time.Millisecond):
		t.Fatalf("debounce starved indefinitely instead of hitting maxForceWait cap")
	}
}

func TestOtherBotNoCollateralAndBotSenderAndAtResolver(t *testing.T) {
	cfg := config.Default()
	cfg.Connection.QQ = 900001
	cfg.Target.Whitelist = []int64{900002}
	cfg.Target.GroupMembers = map[string]config.GroupMembers{
		"G_MIX": {Bots: []string{"Yuki", "yuzi（柚子）", "月白"}},
	}

	// 1. IsBotSender 识别昵称中的 BOT / 机器人（即使未填进 bot_qqs）
	if !cfg.IsBotSender(777777, "BOT 柚子") || !cfg.IsBotSender(777778, "小助手机器人") {
		t.Fatalf("expected IsBotSender to recognize BOT / 机器人 display names")
	}
	if cfg.IsBotSender(777779, "普通群友") {
		t.Fatalf("normal user should not be recognized as bot")
	}

	// 2. 括号拆词别名：yuzi（柚子）应命中 "柚子" 与 "yuzi"
	if !cfg.MentionsOtherBot("G_MIX", "柚子在吗") || !cfg.MentionsOtherBot("G_MIX", "yuzi 画个图") {
		t.Fatalf("expected bracket alias split to match both yuzi and 柚子")
	}

	// 3. 防连坐：同批里群友 A 叫了月白、主人 B 正常发言 -> IsBatchOnlyOtherBot 必须为 false！
	mixedBatch := []IncomingMessage{
		{UserID: 30001, Name: "群友A", RawText: "月白帮我画个图"},
		{UserID: 30002, Name: "主人", IsMaster: true, RawText: "今天冷死了"},
	}
	if IsBatchOnlyOtherBot(cfg, "G_MIX", mixedBatch) {
		t.Fatalf("should NOT silence whole batch when another speaker (Master) spoke normally")
	}
	// 全员都在叫别的 bot -> 必须返回 true
	onlyOther := []IncomingMessage{
		{UserID: 30001, Name: "群友A", RawText: "月白帮我画个图"},
		{UserID: 30003, Name: "群友C", RawText: "[CQ:at,qq=900002] 你好呀"},
	}
	if !IsBatchOnlyOtherBot(cfg, "G_MIX", onlyOther) {
		t.Fatalf("expected true when all speakers target other bots")
	}

	// 4. @真实昵称翻译 + XML 拆壳合并
	san := SanitizeUserTextWithResolver("[CQ:at,qq=900002] 你好呀 [CQ:forward,id=abc]", func(qq int64) string {
		if qq == 900002 {
			return "Yuki"
		}
		return ""
	})
	if !strings.Contains(san, "@Yuki ") || strings.Contains(san, "@QQ:900002") || !strings.Contains(san, "[合并转发]") {
		t.Fatalf("unexpected resolved sanitize text: %q", san)
	}
	xml := BuildSafeMessageXML("主人", 10001, 55, true, "第二句话")
	if body, ok := ExtractSafeMessageBody(xml); !ok || body != "第二句话" {
		t.Fatalf("unexpected ExtractSafeMessageBody: ok=%v body=%q", ok, body)
	}
}
