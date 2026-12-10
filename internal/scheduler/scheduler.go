package scheduler

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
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

	mu          sync.Mutex
	chats       map[string]*chatActivity
	lastSignD   string
	lastLikeD   string
	lastPosterD string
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
	return &Engine{
		cfg:       cfg,
		llm:       llmClient,
		memory:    memStore,
		prompts:   promptMgr,
		decision:  decision,
		queue:     queue,
		gw:        gw,
		testGroup: testGroup,
		chats:     map[string]*chatActivity{},
	}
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
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			e.tickAutoDiary(ctx, now)
			e.tickIceBreak(ctx, now)
			e.tickDailyJobs(ctx, now)
			e.tickDailyPoster(ctx, now)
			if e.jargonMiner != nil {
				e.jargonMiner.Tick(ctx, now)
			}
		}
	}
}

func (e *Engine) tickAutoDiary(ctx context.Context, now time.Time) {
	if e.memory == nil || e.llm == nil || e.prompts == nil {
		return
	}
	idleSec := e.cfg.Diary.IdleSeconds
	if idleSec <= 0 {
		idleSec = 600
	}
	minTurns := e.cfg.Diary.MinTurns
	if minTurns <= 0 {
		minTurns = 24
	}

	type job struct {
		chatID string
		mode   string
		turns  int
	}
	var ready []job
	e.mu.Lock()
	for cid, st := range e.chats {
		if st.unarchived >= minTurns && now.Sub(st.lastMsgAt) >= time.Duration(idleSec)*time.Second {
			ready = append(ready, job{chatID: cid, mode: st.mode, turns: st.unarchived})
			st.unarchived = 0
		}
	}
	e.mu.Unlock()

	for _, j := range ready {
		hist, err := e.memory.GetHistory(j.chatID, min(j.turns*2+4, 60))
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
		}, llm.ChatOptions{MaxTokens: e.cfg.Model.DiaryMaxTokens, Stream: false})
		if err != nil || strings.TrimSpace(res.Content) == "" {
			log.Printf("[AutoDiary] [%s] 自动写日记失败: %v", j.chatID, err)
			continue
		}
		scope := "group:" + j.chatID
		if j.mode != "group" {
			scope = "private:" + j.chatID
		}
		if err := e.memory.UpsertDiary(memory.DiaryRecord{
			Scope:       scope,
			Content:     strings.TrimSpace(res.Content),
			SummaryTime: now.Format("2006-01-02 15:04"),
			CreatedAt:   now.Unix(),
		}); err == nil {
			log.Printf("[AutoDiary] [%s] 自动归档日记成功 (scope=%s, %d 字)", j.chatID, scope, len([]rune(res.Content)))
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
	const iceCooldown = 3 * time.Hour

	e.mu.Lock()
	var targets []string
	for cid, st := range e.chats {
		if st.mode != "group" {
			continue
		}
		if e.memory != nil && !e.memory.IsGroupActive(cid) {
			continue
		}
		if now.Sub(st.lastMsgAt) >= quietThreshold && now.Sub(st.lastIceAt) >= iceCooldown {
			if e.gw != nil && e.gw.AllowSend != nil && !e.gw.AllowSend(cid, "group") {
				continue
			}
			st.lastIceAt = now
			targets = append(targets, cid)
		}
	}
	e.mu.Unlock()

	for _, cid := range targets {
		energy := e.decision.RecoverEnergy(cid, now)
		if energy < e.cfg.Energy.MinActive {
			continue
		}
		log.Printf("[IceBreak] [%s] 群安静达标（精力=%.1f），触发自然破冰", cid, energy)
		e.queue.Enqueue(ctx, nil, cid, "group", false, false, true)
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
	hhmm := now.Format("15:04")

	if e.cfg.DailyJobs.SignEnabled && hhmm == strings.TrimSpace(e.cfg.DailyJobs.SignTime) && e.lastSignD != today {
		e.lastSignD = today
		for _, gid := range e.cfg.DailyJobs.SignGroups {
			gidStr := strconv.FormatInt(gid, 10)
			if e.gw.AllowSend != nil && !e.gw.AllowSend(gidStr, "group") {
				continue
			}
			if _, err := e.gw.Call(ctx, "set_group_sign", map[string]any{"group_id": gid}, 10*time.Second); err != nil {
				log.Printf("[DailyJobs] 群 %d 打卡失败: %v", gid, err)
			} else {
				log.Printf("[DailyJobs] 群 %d 每日打卡完成", gid)
			}
		}
	}

	if e.cfg.DailyJobs.LikeEnabled && hhmm == strings.TrimSpace(e.cfg.DailyJobs.LikeTime) && e.lastLikeD != today {
		e.lastLikeD = today
		if e.cfg.Target.QQ > 0 {
			times := e.cfg.DailyJobs.LikesPerUser
			if times <= 0 || times > 50 {
				times = 10
			}
			if _, err := e.gw.Call(ctx, "send_like", map[string]any{"user_id": e.cfg.Target.QQ, "times": times}, 10*time.Second); err != nil {
				log.Printf("[DailyJobs] 给主人点赞失败: %v", err)
			} else {
				log.Printf("[DailyJobs] 给主人每日点赞 %d 次完成", times)
			}
		}
	}
}

// tickDailyPoster 按 daily_poster 配置定时渲染并发送群聊日报海报（默认 enabled=false，需手动开启）。
func (e *Engine) tickDailyPoster(ctx context.Context, now time.Time) {
	if e.cfg == nil || !e.cfg.DailyPoster.Enabled || e.gw == nil || !e.gw.IsConnected() || e.testGroup > 0 {
		return
	}
	targetTime := strings.TrimSpace(e.cfg.DailyPoster.Time)
	if targetTime == "" {
		targetTime = "23:30"
	}
	today := now.Format("2006-01-02")
	if now.Format("15:04") != targetTime || e.lastPosterD == today {
		return
	}
	e.lastPosterD = today

	groups := e.cfg.DailyPoster.Groups
	if len(groups) == 0 {
		groups = e.cfg.Target.Groups
	}
	minMsgs := e.cfg.DailyPoster.MinMessages
	if minMsgs <= 0 {
		minMsgs = 20
	}
	for _, gid := range groups {
		gidStr := strconv.FormatInt(gid, 10)
		if e.gw.AllowSend != nil && !e.gw.AllowSend(gidStr, "group") {
			continue
		}
		if e.memory != nil && !e.memory.IsGroupActive(gidStr) {
			continue
		}
		outPath, _, stats, err := poster.GenerateGroupPoster(
			ctx, e.cfg, e.llm, e.memory, e.imageStore, e.projectRoot,
			gidStr, "", e.cfg.DailyPoster.Theme, minMsgs, false,
		)
		if err != nil {
			log.Printf("[DailyPoster] 群 %s 渲染群报失败: %v", gidStr, err)
			continue
		}
		if outPath == "" {
			log.Printf("[DailyPoster] 群 %s 今日消息不足 (%d < %d)，跳过发送", gidStr, stats.HumanMessages, minMsgs)
			continue
		}
		if err := e.gw.SendLocalImage(ctx, gidStr, "group", outPath, 0); err != nil {
			log.Printf("[DailyPoster] 群 %s 发送群报失败: %v", gidStr, err)
		} else {
			log.Printf("[DailyPoster] 群 %s 今日月夜群报发送成功（统计 %d 条消息）", gidStr, stats.HumanMessages)
		}
	}
}
