package scheduler

import (
	"context"
	"fmt"
	"log"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/gateway"
	"AstrumYouye/internal/jargon"
	"AstrumYouye/internal/llm"
	"AstrumYouye/internal/memory"
	"AstrumYouye/internal/pipeline"
	"AstrumYouye/internal/poster"
	"AstrumYouye/internal/prompts"
	"AstrumYouye/internal/tools"
)

type chatActivity struct {
	mode          string
	lastMsgAt     time.Time
	unarchived    int
	lastIceAt     time.Time
}

// Engine 统一驱动三大后台定时循环（均严格遵守授权群与出站防火墙）：
// 1. 闲置自动写日记：对话攒够 MinTurns 且静默满 IdleSeconds 后，调用 LLM 总结写入 SQLite；
// 2. 群聊自然破冰：群安静达标且精力充沛时触发无污染破冰；
// 3. 每日群打卡与点赞：按 daily_jobs 配置定时执行（灰度与沙盒模式自动收口防误触）。
type Engine struct {
	cfg         *config.Config
	llm         *llm.Client
	memory      *memory.Store
	prompts     *prompts.Manager
	decision    *pipeline.DecisionEngine
	queue       *pipeline.DebounceQueue
	gw          *gateway.OneBotGateway
	jargonMiner *jargon.Miner
	imageStore  *tools.ImageIndexStore
	projectRoot string
	testGroup   int64

	mu               sync.Mutex
	chats            map[string]*chatActivity
	lastStatusPollAt time.Time
	lastBdayCheckAt  time.Time
	lastMasterSnap   tools.MasterStatusSnapshot
	focusProcess     string
	focusStreak      int
	lifeGenInFlight  bool
	heavyTickRunning atomic.Bool
	reminderRunning  atomic.Bool
	sentGuardMu      sync.Mutex
	sentGuard        map[string]bool
	remRetryMu       sync.Mutex
	remRetry         map[int64]reminderRetryState
	nowFn            func() time.Time
}

func (e *Engine) currentTime() time.Time {
	if e != nil && e.nowFn != nil {
		return e.nowFn()
	}
	return time.Now()
}

// SyncTargetGroups 在配置热重载后同步目标群聊的活跃态记录（新增群立即纳入破冰候选）。
func (e *Engine) SyncTargetGroups(groups []int64) {
	if e == nil {
		return
	}
	now := e.currentTime()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.chats == nil {
		e.chats = map[string]*chatActivity{}
	}
	for idx, gid := range groups {
		if gid <= 0 {
			continue
		}
		cid := strconv.FormatInt(gid, 10)
		if _, exists := e.chats[cid]; !exists {
			stagger := time.Duration(idx+1) * 20 * time.Minute
			e.chats[cid] = &chatActivity{
				mode:      "group",
				lastMsgAt: now,
				lastIceAt: now.Add(-3*time.Hour + stagger),
			}
		}
	}
}

type reminderRetryState struct {
	failCount int
	nextTryAt time.Time
}

// SetExtras 挂载可选的群黑话自动矿工与每日群报海报渲染依赖。
func (e *Engine) SetExtras(jm *jargon.Miner, imgStore *tools.ImageIndexStore, projectRoot string) {
	e.jargonMiner = jm
	e.imageStore = imgStore
	e.projectRoot = projectRoot
}

func NewEngine(
	cfg *config.Config,
	llmClient *llm.Client,
	memStore *memory.Store,
	promptMgr *prompts.Manager,
	decision *pipeline.DecisionEngine,
	queue *pipeline.DebounceQueue,
	gw *gateway.OneBotGateway,
	testGroup int64,
) *Engine {
	chats := map[string]*chatActivity{}
	now := time.Now()
	if cfg != nil {
		for idx, gid := range cfg.GetTargetConfig().Groups {
			if gid > 0 {
				// 错峰初始化各群冷却时间，杜绝刚启动满 45 分钟后所有安静群在同一秒齐射破冰
				stagger := time.Duration(idx+1) * 20 * time.Minute
				chats[strconv.FormatInt(gid, 10)] = &chatActivity{
					mode:      "group",
					lastMsgAt: now,
					lastIceAt: now.Add(-3*time.Hour + stagger),
				}
			}
		}
	}
	return &Engine{
		cfg:       cfg,
		llm:       llmClient,
		memory:    memStore,
		prompts:   promptMgr,
		decision:  decision,
		queue:     queue,
		gw:        gw,
		testGroup: testGroup,
		chats:     chats,
	}
}

// TouchActivity 在每次收到真实群/私聊消息（无论幽夜是否开口）时刷新最后活跃时间，
// 彻底防止「群里热聊但幽夜潜水 45 分钟后误以为冷场乱破冰」的隐形 Bug。
func (e *Engine) TouchActivity(chatID, mode string) {
	if e == nil || chatID == "" || strings.HasPrefix(chatID, "webui_sandbox") {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	st, ok := e.chats[chatID]
	if !ok {
		st = &chatActivity{mode: mode}
		e.chats[chatID] = st
	}
	st.mode = mode
	st.lastMsgAt = time.Now()
}

// RecordTurn 在每次真实回复完成后记录活跃时间与待归档轮次。
func (e *Engine) RecordTurn(chatID, mode string) {
	if strings.HasPrefix(chatID, "webui_sandbox") {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	st, ok := e.chats[chatID]
	if !ok {
		st = &chatActivity{mode: mode}
		e.chats[chatID] = st
	}
	st.mode = mode
	st.lastMsgAt = time.Now()
	st.unarchived++
}

func (e *Engine) Run(ctx context.Context) {
	reminderTicker := time.NewTicker(10 * time.Second)
	defer reminderTicker.Stop()
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	// 启动后稍等 8 秒静默初始化本时段小日子状态（不阻塞主流程）
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(8 * time.Second):
			e.tickDailyLifeState(ctx, time.Now())
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-reminderTicker.C:
			// 10 秒高频提醒独立防重入异步执行：避免群 @ 提醒同步等待回执时阻塞调度主循环
			if !e.reminderRunning.CompareAndSwap(false, true) {
				continue
			}
			remTime := now
			go func() {
				defer func() {
					if r := recover(); r != nil {
						log.Printf("[Scheduler] 定时提醒协程异常已恢复: %v\n%s", r, debug.Stack())
					}
					e.reminderRunning.Store(false)
				}()
				remCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
				defer cancel()
				e.tickReminders(remCtx, remTime)
			}()
		case now := <-ticker.C:
			// 60 秒周期内含多项大模型/IO 重型任务：放入防重入后台协程并设上限超时，避免阻塞 reminderTicker
			if !e.heavyTickRunning.CompareAndSwap(false, true) {
				continue
			}
			tickTime := now
			go func() {
				defer func() {
					if r := recover(); r != nil {
						log.Printf("[Scheduler] 重型调度协程异常已恢复: %v\n%s", r, debug.Stack())
					}
					e.heavyTickRunning.Store(false)
				}()
				e.runHeavyTick(ctx, tickTime)
			}()
		}
	}
}

// runHeavyTick 执行单轮 60s 周期任务；破冰异步入队必须继承程序级 appCtx，不随本轮 heavyCtx 结束被取消。
func (e *Engine) runHeavyTick(appCtx context.Context, tickTime time.Time) {
	heavyCtx, cancel := context.WithTimeout(appCtx, 4*time.Minute)
	defer cancel()
	e.tickAutoDiary(heavyCtx, tickTime)
	e.tickIceBreak(appCtx, tickTime)
	if heavyCtx.Err() != nil {
		return
	}
	e.tickDailyJobs(heavyCtx, tickTime)
	if heavyCtx.Err() != nil {
		return
	}
	e.tickDailyPoster(heavyCtx, tickTime)
	if heavyCtx.Err() != nil {
		return
	}
	e.tickDailyLifeState(heavyCtx, tickTime)
	if heavyCtx.Err() != nil {
		return
	}
	e.tickMasterStatusCompanion(heavyCtx, tickTime)
	if heavyCtx.Err() != nil {
		return
	}
	e.tickBirthdayAndScheduleCare(heavyCtx, tickTime)
	if heavyCtx.Err() == nil && e.jargonMiner != nil {
		e.jargonMiner.Tick(heavyCtx, tickTime)
	}
}

func (e *Engine) tickAutoDiary(ctx context.Context, now time.Time) {
	if e.memory == nil || e.llm == nil || e.prompts == nil {
		return
	}
	diaryCfg := e.cfg.GetDiaryConfig()
	modelCfg := e.cfg.GetModelConfig()
	idleSec := diaryCfg.IdleSeconds
	if idleSec <= 0 {
		idleSec = 600
	}
	minTurns := diaryCfg.MinTurns
	if minTurns <= 0 {
		minTurns = 24
	}

	type job struct {
		chatID string
		mode   string
	}
	var ready []job
	e.mu.Lock()
	for cid, st := range e.chats {
		if now.Sub(st.lastMsgAt) >= time.Duration(idleSec)*time.Second {
			ready = append(ready, job{chatID: cid, mode: st.mode})
		}
	}
	e.mu.Unlock()

	for _, j := range ready {
		// 严格基于 SQLite 持久化未归档真实对话条数判断（重启不丢失，且按 user+assistant 总条数对齐原版）
		unarchivedCount := e.memory.UnarchivedDialogueCount(j.chatID)
		if unarchivedCount < minTurns {
			continue
		}
		fetchLimit := minTurns * 2
		if fetchLimit < 40 {
			fetchLimit = 40
		}
		if fetchLimit > 80 {
			fetchLimit = 80
		}
		hist, histIDs, err := e.memory.GetUnarchivedDialogueBatch(j.chatID, fetchLimit)
		if err != nil || len(hist) < 4 {
			continue
		}
		var lines []string
		for _, h := range hist {
			if h.Role == "user" || h.Role == "assistant" {
				lines = append(lines, fmt.Sprintf("[%s] %s", h.Role, h.Content))
			}
		}
		if len(lines) == 0 {
			continue
		}
		res, err := e.llm.Chat(ctx, []llm.ChatMessage{
			{Role: "system", Content: e.prompts.SummaryPrompt()},
			{Role: "user", Content: strings.Join(lines, "\n")},
		}, llm.ChatOptions{MaxTokens: modelCfg.DiaryMaxTokens, Stream: false, Background: true})
		if err != nil || strings.TrimSpace(res.Content) == "" {
			log.Printf("[AutoDiary] [%s] 自动写日记失败: %v", j.chatID, err)
			continue
		}
		scope := "group:" + j.chatID
		if j.mode != "group" {
			scope = "private:" + j.chatID
		}
		if err := e.memory.CommitDiaryAndArchive(memory.DiaryRecord{
			Scope:       scope,
			Content:     strings.TrimSpace(res.Content),
			SummaryTime: now.Format("2006-01-02 15:04"),
			CreatedAt:   now.Unix(),
		}, histIDs); err != nil {
			log.Printf("[AutoDiary] [%s] 事务提交日记与归档失败 (scope=%s): %v", j.chatID, scope, err)
		} else {
			log.Printf("[AutoDiary] [%s] 自动归档日记成功 (scope=%s, %d 条 -> %d 字)", j.chatID, scope, len(hist), len([]rune(res.Content)))
		}
	}
}

func (e *Engine) tickIceBreak(ctx context.Context, now time.Time) {
	if e.queue == nil || e.decision == nil {
		return
	}
	// 深夜 01:00–07:00 不主动破冰打扰群友睡觉
	if h := now.Hour(); h >= 1 && h < 7 {
		return
	}
	const quietThreshold = 45 * time.Minute
	const baseIceCooldown = 3 * time.Hour

	e.mu.Lock()
	var targets []string
	for cid, st := range e.chats {
		if st.mode != "group" {
			continue
		}
		if e.memory != nil && !e.memory.IsGroupActive(cid) {
			continue
		}
		if e.queue.HasPending(cid) {
			continue
		}
		failCnt := e.decision.IceBreakFailCount(cid)
		// 连续 2 次破冰无人理睬则暂停，等有真人冒泡重置后再恢复
		if failCnt >= 2 {
			continue
		}
		cooldown := baseIceCooldown
		if failCnt == 1 {
			cooldown = baseIceCooldown * 2
		}
		if now.Sub(st.lastMsgAt) >= quietThreshold && now.Sub(st.lastIceAt) >= cooldown {
			if e.gw != nil && e.gw.AllowSend != nil && !e.gw.AllowSend(cid, "group") {
				continue
			}
			st.lastIceAt = now
			targets = append(targets, cid)
		}
	}
	e.mu.Unlock()

	minActive := e.cfg.GetEnergyConfig().MinActive
	for _, cid := range targets {
		energy := e.decision.RecoverEnergy(cid, now)
		if energy < minActive {
			continue
		}
		log.Printf("[IceBreak] [%s] 群安静达标（精力=%.1f），触发自然破冰", cid, energy)
		e.queue.Enqueue(ctx, nil, cid, "group", false, false, true)
	}
}

// withinDailyWindow 判断当前时间是否处于计划时间 targetHHMM（如 "08:00"）起往后 windowMin 分钟内的补偿窗口，
// 防止重型调度轮次跨过精确分钟时导致每日打卡/点赞/海报漏执行。
func withinDailyWindow(now time.Time, targetHHMM string, windowMin int) bool {
	parts := strings.Split(strings.TrimSpace(targetHHMM), ":")
	if len(parts) != 2 {
		return false
	}
	th, err1 := strconv.Atoi(parts[0])
	tm, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || th < 0 || th > 23 || tm < 0 || tm > 59 {
		return false
	}
	if windowMin < 0 {
		windowMin = 0
	}
	nowMin := now.Hour()*60 + now.Minute()
	targetMin := th*60 + tm
	diff := nowMin - targetMin
	return diff >= 0 && diff <= windowMin
}

func (e *Engine) isDailyDone(key string) bool {
	if e.isSentGuarded(key) {
		return true
	}
	if e.memory != nil {
		val, err := e.memory.GetCompanionKVChecked(key)
		if err != nil {
			log.Printf("[DailyTask] 查询持久化完成标记 %s 失败: %v（本轮保守跳过，待下次补偿重试）", key, err)
			return true
		}
		if val != "" {
			e.markSentGuard(key)
			return true
		}
	}
	return false
}

func (e *Engine) markDailyDone(key, today, tag string) {
	e.markSentGuard(key)
	if e.memory != nil {
		if err := e.memory.SetCompanionKV(key, today); err != nil {
			log.Printf("[%s] 持久化每日完成标记 %s 失败: %v（已启用进程内防重）", tag, key, err)
		}
	}
}

func (e *Engine) tickDailyJobs(ctx context.Context, now time.Time) {
	if e.gw == nil || !e.gw.IsConnected() {
		return
	}
	// 灰度测试群模式下不抢跑线上 Python 的每日打卡和点赞，防止双打双赞
	if e.testGroup > 0 {
		return
	}
	today := now.Format("2006-01-02")
	jobs := e.cfg.GetDailyJobsConfig()
	masterQQ := e.cfg.GetMasterQQ()

	if jobs.SignEnabled && withinDailyWindow(now, jobs.SignTime, 10) {
		for _, gid := range jobs.SignGroups {
			if ctx.Err() != nil {
				return
			}
			signKey := fmt.Sprintf("daily_sign:%d:%s", gid, today)
			if e.isDailyDone(signKey) {
				continue
			}
			gidStr := strconv.FormatInt(gid, 10)
			if e.gw.AllowSend != nil && !e.gw.AllowSend(gidStr, "group") {
				continue
			}
			resp, err := e.gw.Call(ctx, "set_group_sign", map[string]any{"group_id": gid}, 10*time.Second)
			if err != nil {
				log.Printf("[DailyJobs] 群 %d 打卡通信失败: %v", gid, err)
				continue
			}
			if !resp.IsSuccess() {
				log.Printf("[DailyJobs] 群 %d 打卡业务失败: %s", gid, resp.ErrorDetail())
				continue
			}
			e.markDailyDone(signKey, today, "DailyJobs")
			log.Printf("[DailyJobs] 群 %d 每日打卡完成", gid)
		}
	}

	if jobs.LikeEnabled && withinDailyWindow(now, jobs.LikeTime, 10) && masterQQ > 0 {
		if ctx.Err() != nil {
			return
		}
		likeKey := fmt.Sprintf("daily_like:%d:%s", masterQQ, today)
		if !e.isDailyDone(likeKey) {
			times := jobs.LikesPerUser
			if times <= 0 || times > 50 {
				times = 10
			}
			resp, err := e.gw.Call(ctx, "send_like", map[string]any{"user_id": masterQQ, "times": times}, 10*time.Second)
			if err != nil {
				log.Printf("[DailyJobs] 给主人点赞通信失败: %v", err)
			} else if !resp.IsSuccess() {
				log.Printf("[DailyJobs] 给主人点赞业务失败: %s", resp.ErrorDetail())
			} else {
				e.markDailyDone(likeKey, today, "DailyJobs")
				log.Printf("[DailyJobs] 给主人每日点赞 %d 次完成", times)
			}
		}
	}
}

// tickDailyPoster 按 daily_poster 配置定时渲染并发送群聊日报海报（默认 enabled=false，需手动开启）。
func (e *Engine) tickDailyPoster(ctx context.Context, now time.Time) {
	if e.cfg == nil || e.gw == nil || !e.gw.IsConnected() || e.testGroup > 0 {
		return
	}
	posterCfg := e.cfg.GetDailyPosterConfig()
	if !posterCfg.Enabled {
		return
	}
	targetTime := strings.TrimSpace(posterCfg.Time)
	if targetTime == "" {
		targetTime = "23:30"
	}
	today := now.Format("2006-01-02")
	if !withinDailyWindow(now, targetTime, 10) {
		return
	}

	groups := posterCfg.Groups
	if len(groups) == 0 {
		groups = e.cfg.GetTargetConfig().Groups
	}
	minMsgs := posterCfg.MinMessages
	if minMsgs <= 0 {
		minMsgs = 20
	}
	for _, gid := range groups {
		gidStr := strconv.FormatInt(gid, 10)
		posterKey := fmt.Sprintf("daily_poster:%s:%s", gidStr, today)
		if e.isDailyDone(posterKey) {
			continue
		}
		if e.gw.AllowSend != nil && !e.gw.AllowSend(gidStr, "group") {
			continue
		}
		if e.memory != nil && !e.memory.IsGroupActive(gidStr) {
			continue
		}
		outPath, _, stats, err := poster.GenerateGroupPoster(
			llm.WithBackground(ctx), e.cfg, e.llm, e.memory, e.imageStore, e.projectRoot,
			gidStr, "", posterCfg.Theme, minMsgs, false,
		)
		if err != nil {
			log.Printf("[DailyPoster] 群 %s 渲染群报失败: %v", gidStr, err)
			continue
		}
		if outPath == "" {
			e.markDailyDone(posterKey, today, "DailyPoster")
			log.Printf("[DailyPoster] 群 %s 今日消息不足 (%d < %d)，跳过发送", gidStr, stats.HumanMessages, minMsgs)
			continue
		}
		if ctx.Err() != nil {
			return
		}
		if e.memory != nil && !e.memory.IsGroupActive(gidStr) {
			log.Printf("[DailyPoster] 群 %s 在海报生成期间已闭麦，取消发送", gidStr)
			continue
		}
		if err := e.gw.SendLocalImage(ctx, gidStr, "group", outPath, 0); err != nil {
			log.Printf("[DailyPoster] 群 %s 发送群报失败: %v", gidStr, err)
		} else {
			e.markDailyDone(posterKey, today, "DailyPoster")
			log.Printf("[DailyPoster] 群 %s 今日月夜群报发送成功（统计 %d 条消息）", gidStr, stats.HumanMessages)
		}
	}
}
