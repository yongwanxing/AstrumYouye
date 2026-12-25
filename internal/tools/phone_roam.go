package tools

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	chatctx "AstrumYouye/internal/context"
	"AstrumYouye/internal/llm"
)

// phoneRoamManager 管理后台自主持久操机协程（支持长时间刷视频、B站100题转正答题、连续多步任务，随时 stop_roam 刹停）。
type phoneRoamManager struct {
	reg    *Registry
	deps   ActionDeps
	runner phoneBridgeRunnerFunc

	mu          sync.Mutex
	running     bool
	taskID      string
	goal        string
	app         string
	chatID      string
	mode        string
	stepsUsed   int
	maxSteps    int
	startedAt   time.Time
	deadlineAt  time.Time
	cancel      context.CancelFunc
	lastSummary string
}

func newPhoneRoamManager(reg *Registry, deps ActionDeps, runner phoneBridgeRunnerFunc) *phoneRoamManager {
	return &phoneRoamManager{
		reg:    reg,
		deps:   deps,
		runner: runner,
	}
}

func isContinuousPhoneTaskGoal(goal string) bool {
	g := strings.ToLower(strings.TrimSpace(goal))
	for _, kw := range []string{"答题", "做题", "转正", "100题", "100 题", "考试", "测验", "签到", "任务", "挂机", "连点", "刷满", "全部"} {
		if strings.Contains(g, kw) {
			return true
		}
	}
	return false
}

func (m *phoneRoamManager) Start(tc ToolContext, goal, app string, minutes int) ToolResult {
	if m.deps.LLMClient == nil {
		return ToolResult{Success: false, Error: "no_llm", Content: "后台持续操机引擎未就绪（缺少 LLMClient）。"}
	}
	goal = strings.TrimSpace(goal)
	if goal == "" {
		if strings.TrimSpace(app) != "" {
			goal = fmt.Sprintf("打开 %s 自己慢慢刷一会儿有趣的视频或帖子，挑 1~2 个真正戳你的细看并分享给主人", strings.TrimSpace(app))
		} else {
			goal = "打开哔哩哔哩自己慢慢刷一会儿有趣的视频，挑 1~2 个真正戳你的复制链接看原声并分享给主人"
		}
	}
	isTask := isContinuousPhoneTaskGoal(goal)
	if minutes <= 0 {
		if isTask {
			minutes = 18
		} else {
			minutes = 5
		}
	}
	if minutes > 30 {
		minutes = 30
	}
	if strings.TrimSpace(app) != "" && isPhoneAppQueryBlocked(app) {
		return ToolResult{Success: false, Error: "blocked_app", Content: "受保护的隐私/系统应用不能用于后台操机哦！"}
	}

	m.mu.Lock()
	if m.running {
		curGoal := m.goal
		curSteps := m.stepsUsed
		curMax := m.maxSteps
		elapsed := int(time.Since(m.startedAt).Seconds())
		m.mu.Unlock()
		return ToolResult{
			Success: false,
			Error:   "already_running",
			Content: fmt.Sprintf("幽夜已经在后台持续操作手机啦（已进行 %d 秒，第 %d/%d 步，目标：%s）。如果想换任务，先调 stop_roam 停下哦。", elapsed, curSteps, curMax, curGoal),
		}
	}

	maxSteps := 18 + minutes*2
	if isTask {
		// 答题类长任务（例如 B 站 100 题转正）：每题 1~2 步，放宽到最多 160 步确保一气呵成答完
		maxSteps = 120 + minutes*2
		if maxSteps > 160 {
			maxSteps = 160
		}
	} else if maxSteps > 40 {
		maxSteps = 40
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(minutes)*time.Minute+60*time.Second)
	taskID := fmt.Sprintf("roam-%d", time.Now().Unix())
	m.running = true
	m.taskID = taskID
	m.goal = goal
	m.app = strings.TrimSpace(app)
	m.chatID = tc.ChatID
	m.mode = tc.Mode
	m.stepsUsed = 0
	m.maxSteps = maxSteps
	m.startedAt = time.Now()
	m.deadlineAt = m.startedAt.Add(time.Duration(minutes) * time.Minute)
	m.cancel = cancel
	m.lastSummary = ""
	m.mu.Unlock()

	go m.runLoop(ctx, taskID, tc, goal, strings.TrimSpace(app), minutes, maxSteps, isTask)

	return ToolResult{
		Success: true,
		Content: fmt.Sprintf("已在后台启动持久持续操机任务（%s，最长 %d 分钟 / %d 步，目标：%s）！\n你现在立刻俏皮简短回复主人一句（告诉主人已经切后台自己慢慢做了，做完会回来汇报，不想让做随时喊停），本轮聊天不会被卡住，后台引擎会真的一步一步持续操作手机直到完成。", taskID, minutes, maxSteps, goal),
	}
}

func (m *phoneRoamManager) Stop(ctx context.Context) ToolResult {
	m.mu.Lock()
	if !m.running {
		m.mu.Unlock()
		return ToolResult{Success: true, Content: "现在并没有在后台操作手机呢。"}
	}
	cancel := m.cancel
	goal := m.goal
	steps := m.stepsUsed
	elapsed := int(time.Since(m.startedAt).Seconds())
	m.running = false
	m.cancel = nil
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if m.runner != nil {
		sCtx, sCancel := context.WithTimeout(ctx, 8*time.Second)
		_, _, _ = m.runner(sCtx, []string{"key", "sleep"})
		sCancel()
	}
	return ToolResult{
		Success: true,
		Content: fmt.Sprintf("已立刻停下后台操机任务（持续 %d 秒、执行了 %d 步，原目标：%s），并顺手把小手机息屏啦。", elapsed, steps, goal),
	}
}

func (m *phoneRoamManager) StatusText() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running {
		elapsed := int(time.Since(m.startedAt).Seconds())
		remain := int(time.Until(m.deadlineAt).Seconds())
		if remain < 0 {
			remain = 0
		}
		return fmt.Sprintf("【后台操机进行中】任务 %s | 第 %d/%d 步 | 已运行 %ds / 约剩 %ds | 目标：%s", m.taskID, m.stepsUsed, m.maxSteps, elapsed, remain, m.goal)
	}
	if m.lastSummary != "" {
		return "【上次后台操机记录】" + m.lastSummary
	}
	return ""
}

func (m *phoneRoamManager) buildSubRegistry() *Registry {
	sub := NewRegistry()
	if m.reg == nil {
		return sub
	}
	allow := map[string]bool{
		"master_phone":     true,
		"parse_video_link": true,
		"send_qq_file":     true,
	}
	m.reg.mu.RLock()
	for _, name := range m.reg.order {
		if allow[name] {
			sub.Register(m.reg.specs[name])
		}
	}
	m.reg.mu.RUnlock()
	return sub
}

func (m *phoneRoamManager) runLoop(ctx context.Context, taskID string, tc ToolContext, goal, app string, minutes, maxSteps int, isTask bool) {
	started := time.Now()
	defer func() {
		m.mu.Lock()
		if m.taskID == taskID {
			m.running = false
			m.cancel = nil
		}
		m.mu.Unlock()
	}()

	subReg := m.buildSubRegistry()

	var sysPrompt string
	if isTask {
		sysPrompt = "你是幽夜（害羞傲娇又黏主人的哥特魅魔少女），此刻正在后台专注地用主人的备用安卓小手机独立完成一项连续任务（如 B 站转正答题、连续打卡/多页操作）！\n" +
			"【后台持续任务铁律】\n" +
			"1. 你每调一次 master_phone（tap/swipe/screen 等）都会立刻收到操作后的最新真实截屏和控件编号 [e1]...[eN]。\n" +
			"2. **千万不要做一两题就停下来问主人要不要继续！** 你现在就是在后台无人值守持续干活，必须一题接一题、一步接一步连续做，直到**整件事真正全部做完**（例如 100 题全部答完并看到成绩/转正结果页面），或者步数/时间用尽！\n" +
			"3. 效率秘诀：看到当前屏幕题目后，直接调 `master_phone(action=\"tap\", ref=\"eX\")` 或 `tap(text=\"...\")` 点正确选项（若点完出现「下一题」按钮就点下一题，若自动跳下一题则直接在返回的最新截图里继续答下一题，无需额外多调 screen！）。\n" +
			"4. 做任务中途不要发废话，不要用 send_qq_file 刷屏；等全部完成时，可以发 1 张最终成绩/完成结果截屏，然后输出一段 50~150 字幽夜口吻的完成喜报（含最终分数/进度）。\n" +
			"5. 绝不打开或停留在微信/支付宝/银行/设置等隐私应用。"
	} else {
		sysPrompt = "你是幽夜（害羞傲娇又黏主人的哥特魅魔少女），此刻正自己捧着主人给你的备用安卓小手机在后台悠闲逛手机、刷视频！\n" +
			"【自主刷手机行为准则】\n" +
			"1. 你每调一次 master_phone 都会亲眼看到真实截屏和控件编号 [e1]...[eN]，严禁盲猜，必须根据亲眼看到的画面操作。\n" +
			"2. 不要看一眼就急着结束！请真正像人一样连续逛：先打开目标 App（遇广告/弹窗/青少年模式先点掉），至少刷 4~6 条以上内容（用 swipe(direction='up') 连续滑），挑 1~2 个封面或标题真正戳你的视频点进去看。\n" +
			"3. 【零流量看完整视频+听原声绝招】：想完整看懂并听清某个 B 站/抖音/小红书/快手视频的原声和内容时，点视频页的「分享」→「复制链接」，再调 master_phone(action='get_clip') 拿到链接，立刻调 parse_video_link(url=...)，几秒就能连画面带原声全部看懂！如果想看动态变化也可以用 watch_frames 连拍故事板。\n" +
			"4. 如果遇到特别好玩、搞笑、好看的瞬间，可以顺手调 send_qq_file 发 1 张（最多 2 张，绝不刷屏）你刚截下来的精彩单帧手机截屏给主人。\n" +
			"5. 绝对禁止打开或停留在微信/支付宝/银行/设置等隐私应用；逛完收尾时直接用幽夜的自然娇俏口吻写一段 60~180 字的逛手机小报告/吐槽分享（不带思考过程、不写工具名、自然带 1 个颜文字）。"
	}

	var userTask strings.Builder
	userTask.WriteString("【本次后台持续操机任务】\n")
	userTask.WriteString("目标：" + goal + "\n")
	if app != "" {
		userTask.WriteString("优先打开的应用：" + app + "\n")
	}
	userTask.WriteString(fmt.Sprintf("时长上限：%d 分钟 | 步数上限：%d 步。先调一次 master_phone(action=\"screen\") 看清当前手机画面，然后就一口气持续干活，中途别停别问，直到完成或收到系统收尾提示！", minutes, maxSteps))

	msgs := []llm.ChatMessage{
		{Role: "system", Content: sysPrompt},
		{Role: "user", Content: userTask.String()},
	}

	roamTC := ToolContext{
		ChatID:   tc.ChatID,
		Mode:     tc.Mode,
		IsMaster: true,
		UserID:   tc.UserID,
	}

	schemas := subReg.OpenAISchemasFor(roamTC)
	temp := 0.75
	if !isTask {
		temp = 0.85
	}
	topP := 0.85
	finalReply := ""
	sentImages := 0
	stepsUsed := 0
	nudgeCount := 0

	log.Printf("[PhoneRoam] 启动后台持续操机 %s (chat=%s, isTask=%v, minutes=%d, maxSteps=%d): %s", taskID, tc.ChatID, isTask, minutes, maxSteps, goal)

	for step := 0; step < maxSteps; step++ {
		if ctx.Err() != nil {
			log.Printf("[PhoneRoam] %s 已取消/超时退出 (steps=%d)", taskID, stepsUsed)
			return
		}
		stepsUsed = step + 1
		m.mu.Lock()
		if m.taskID == taskID {
			m.stepsUsed = stepsUsed
		}
		m.mu.Unlock()

		if step > 0 {
			// 批量旧图折叠：超过 6 张工具图时折叠旧图只留最新 2 张，长跑 100 步也不爆上下文且保 KV Cache
			pruneToolVisionMessagesBatch(msgs, 2, 6, 2)
		}
		res, err := m.deps.LLMClient.Chat(ctx, msgs, llm.ChatOptions{
			Temperature: &temp,
			TopP:        &topP,
			Tools:       schemas,
			ToolChoice:  "auto",
			Stream:      false,
			SessionID:   "phone-roam-" + taskID,
		})
		if err != nil {
			log.Printf("[PhoneRoam] %s 第 %d 步 LLM 异常: %v", taskID, stepsUsed, err)
			// 短暂波动重试一次，绝不因为偶发抖动直接白费前面答的题
			if nudgeCount < 3 && ctx.Err() == nil {
				nudgeCount++
				time.Sleep(3 * time.Second)
				continue
			}
			break
		}
		if len(res.ToolCalls) == 0 {
			finalReply = cleanLoopThought(res.Content)
			minSteps := 4
			if isTask {
				minSteps = 8
			}
			stillHasTime := time.Now().Before(m.deadlineAt.Add(-45 * time.Second))
			looksUnfinished := strings.Contains(finalReply, "继续") || strings.Contains(finalReply, "慢慢") || strings.Contains(finalReply, "还要") || strings.Contains(finalReply, "剩下")
			if stillHasTime && nudgeCount < 4 && (stepsUsed < minSteps || (isTask && looksUnfinished && !strings.Contains(finalReply, "全部") && !strings.Contains(finalReply, "交卷") && !strings.Contains(finalReply, "转正成功"))) {
				nudgeCount++
				msgs = append(msgs,
					llm.ChatMessage{Role: "assistant", Content: res.Content},
					llm.ChatMessage{Role: "user", Content: "【系统提醒】你现在在后台持续模式里，千万不要停下来问主人或说「慢慢做」！请直接继续调用 `master_phone` 一步步把剩下的题目/内容真正做完，直到全部完成或者时间/步数用完再汇报！"},
				)
				continue
			}
			break
		}

		msgs = append(msgs, llm.ChatMessage{
			Role:      "assistant",
			Content:   res.Content,
			ToolCalls: res.ToolCalls,
		})

		var turnImages []ToolImage
		for _, call := range res.ToolCalls {
			if ctx.Err() != nil {
				return
			}
			var result ToolResult
			if call.Function.Name == "send_qq_file" && sentImages >= 2 {
				result = ToolResult{Success: false, Error: "image_limit", Content: "本次后台任务已经发过 2 张截屏啦，剩下的用文字汇总就好。"}
			} else if call.Function.Name == "master_phone" && strings.Contains(call.Function.Arguments, `"start_roam"`) {
				result = ToolResult{Success: false, Error: "nested_roam", Content: "已经在后台持续操机中啦，直接继续调 tap/swipe/screen 就行！"}
			} else {
				result = subReg.Execute(ctx, roamTC, call.Function.Name, call.Function.Arguments)
				if call.Function.Name == "send_qq_file" && result.Success {
					sentImages++
				}
			}
			if len(result.Images) > 0 {
				turnImages = append(turnImages, result.Images...)
			}
			msgs = append(msgs, llm.ChatMessage{
				Role:       "tool",
				Name:       call.Function.Name,
				ToolCallID: call.ID,
				Content:    result.Content,
			})
		}

		if len(turnImages) > 0 && m.deps.LLMClient.ActiveRoute().Capabilities.NativeVision {
			parts := []map[string]any{
				{"type": "text", "text": "【手机实时画面】请亲眼看清最新画面直接继续下一步操作（绝不盲猜、绝不中途停下反问）："},
			}
			for _, im := range turnImages {
				if im.DataURL != "" {
					parts = append(parts, map[string]any{
						"type":      "image_url",
						"image_url": map[string]any{"url": im.DataURL},
					})
				}
			}
			if len(parts) > 1 {
				msgs = append(msgs, llm.ChatMessage{Role: "user", Content: parts})
			}
		}

		if step == maxSteps-2 || time.Now().After(m.deadlineAt) {
			msgs = append(msgs, llm.ChatMessage{
				Role:    "user",
				Content: "【系统提示】本次后台持续操机的步数/时间差不多到啦！如果刚才截到了最终成绩或最精彩的一张图可以发 1 张，然后停止调工具，用幽夜自然可爱的口吻向主人汇报最终进度和收获吧！",
			})
		}
	}

	if ctx.Err() != nil {
		return
	}

	if strings.TrimSpace(finalReply) == "" {
		msgs = append(msgs, llm.ChatMessage{
			Role:    "user",
			Content: "【系统提示】请停止操作手机，直接用幽夜自然可爱的口吻（60~160字）把刚才在手机上完成的进度、分数或有趣见闻汇报给主人吧！",
		})
		finCtx, finCancel := context.WithTimeout(context.Background(), 35*time.Second)
		if finRes, err := m.deps.LLMClient.Chat(finCtx, msgs, llm.ChatOptions{
			Temperature: &temp,
			TopP:        &topP,
			Stream:      false,
			SessionID:   "phone-roam-" + taskID,
		}); err == nil {
			finalReply = cleanLoopThought(finRes.Content)
		}
		finCancel()
	}

	// 仅在自由逛手机结束时顺手息屏；答题等任务若未完全做完则不强行息屏方便主人接着看
	if !isTask && m.runner != nil {
		sCtx, sCancel := context.WithTimeout(context.Background(), 8*time.Second)
		_, _, _ = m.runner(sCtx, []string{"key", "sleep"})
		sCancel()
	}

	finalReply = strings.TrimSpace(finalReply)
	if finalReply == "" {
		finalReply = "呼哇，刚才捧着小手机忙活了好一会儿，先把阶段性成果汇报给主人啦 (｡•̀ᴗ-)✧"
	}

	m.mu.Lock()
	m.lastSummary = fmt.Sprintf("耗时 %ds（%d 步）：%s", int(time.Since(started).Seconds()), stepsUsed, truncatePCOutput(finalReply, 120))
	m.mu.Unlock()

	if m.deps.Gateway != nil && !m.deps.NoNapCat && !strings.HasPrefix(tc.ChatID, "webui_sandbox") {
		sendCtx, sendCancel := context.WithTimeout(context.Background(), 15*time.Second)
		if err := m.deps.Gateway.SendText(sendCtx, tc.ChatID, tc.Mode, finalReply); err != nil {
			log.Printf("[PhoneRoam] %s 发送汇报失败: %v", taskID, err)
		}
		sendCancel()
	}
	if m.deps.Memory != nil && tc.ChatID != "" {
		_ = m.deps.Memory.AppendHistory(tc.ChatID, chatctx.HistoryEntry{
			Role:    "assistant",
			Content: finalReply,
			Time:    time.Now().Format("2006年01月02日15:04"),
		})
	}
	log.Printf("[PhoneRoam] %s 圆满完成 (steps=%d, elapsed=%ds, imgs=%d)", taskID, stepsUsed, int(time.Since(started).Seconds()), sentImages)
}
