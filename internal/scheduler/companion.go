package scheduler

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"

	chatctx "AstrumYouye/internal/context"
	"AstrumYouye/internal/llm"
	"AstrumYouye/internal/memory"
	"AstrumYouye/internal/tools"
)

func (e *Engine) isSentGuarded(key string) bool {
	e.sentGuardMu.Lock()
	defer e.sentGuardMu.Unlock()
	return e.sentGuard[key]
}

func (e *Engine) markSentGuard(key string) {
	e.sentGuardMu.Lock()
	defer e.sentGuardMu.Unlock()
	if e.sentGuard == nil || len(e.sentGuard) > 512 {
		e.sentGuard = map[string]bool{}
	}
	e.sentGuard[key] = true
}

func (e *Engine) setCompanionKVChecked(key, val, tag string) {
	e.markSentGuard(key)
	if err := e.memory.SetCompanionKV(key, val); err != nil {
		log.Printf("[Companion:%s] 持久化防重标记 %s 失败: %v（已启用进程内防重兜底）", tag, key, err)
	}
}

func (e *Engine) hasCompanionSent(key string) bool {
	return e.isSentGuarded(key) || e.memory.GetCompanionKV(key) != ""
}

func reminderBackoffDuration(failCount int) time.Duration {
	switch {
	case failCount <= 1:
		return 30 * time.Second
	case failCount == 2:
		return 1 * time.Minute
	case failCount == 3:
		return 5 * time.Minute
	default:
		return 15 * time.Minute
	}
}

func (e *Engine) isReminderBackedOff(id int64, now time.Time) bool {
	e.remRetryMu.Lock()
	defer e.remRetryMu.Unlock()
	if st, ok := e.remRetry[id]; ok && now.Before(st.nextTryAt) {
		return true
	}
	return false
}

func (e *Engine) recordReminderFailure(id int64, now time.Time) (int, time.Duration) {
	e.remRetryMu.Lock()
	defer e.remRetryMu.Unlock()
	if e.remRetry == nil {
		e.remRetry = map[int64]reminderRetryState{}
	}
	st := e.remRetry[id]
	st.failCount++
	wait := reminderBackoffDuration(st.failCount)
	st.nextTryAt = now.Add(wait)
	e.remRetry[id] = st
	return st.failCount, wait
}

func (e *Engine) clearReminderRetry(id int64) {
	e.remRetryMu.Lock()
	defer e.remRetryMu.Unlock()
	delete(e.remRetry, id)
}

// tickReminders 高精度检查并触发已到期的持久化提醒（每 10 秒轮询一次，支持单次与每天/每周/工作日循环）。
func (e *Engine) tickReminders(ctx context.Context, now time.Time) {
	if e.memory == nil || e.gw == nil || !e.gw.IsConnected() {
		return
	}
	dueList, err := e.memory.ListDueReminders(now, 30)
	if err != nil {
		log.Printf("[Reminder] 查询到期提醒失败: %v", err)
		return
	}
	if len(dueList) == 0 {
		return
	}
	for _, rec := range dueList {
		if ctx.Err() != nil {
			return
		}
		if e.isReminderBackedOff(rec.ID, now) {
			continue
		}
		guardKey := fmt.Sprintf("rem:%d:%d", rec.ID, rec.DueAt)
		if e.isSentGuarded(guardKey) {
			if err := e.memory.CompleteOrAdvanceReminder(rec, now); err != nil {
				log.Printf("[Reminder] 重试推进提醒 #%d 状态仍失败: %v", rec.ID, err)
			} else {
				e.clearReminderRetry(rec.ID)
			}
			continue
		}
		if !e.memory.IsReminderPending(rec.ID) {
			e.clearReminderRetry(rec.ID)
			continue
		}
		if strings.HasPrefix(rec.ChatID, "webui_sandbox") {
			if err := e.memory.CompleteOrAdvanceReminder(rec, now); err != nil {
				log.Printf("[Reminder] 清理沙盒提醒 #%d 失败: %v", rec.ID, err)
			}
			continue
		}
		if e.gw.AllowSend != nil && !e.gw.AllowSend(rec.ChatID, rec.Mode) {
			if err := e.memory.CompleteOrAdvanceReminder(rec, now); err != nil {
				log.Printf("[Reminder] 跳过受限提醒 #%d 推进失败: %v", rec.ID, err)
			}
			continue
		}
		text := "⏰ 幽夜定时提醒：" + rec.Message
		var sendErr error
		if rec.Mode == "group" && rec.CreatorUserID > 0 {
			if gid, gerr := strconv.ParseInt(rec.ChatID, 10, 64); gerr == nil && gid > 0 {
				sendErr = e.gw.SendGroupAt(ctx, gid, []int64{rec.CreatorUserID}, text)
			} else {
				sendErr = e.gw.SendText(ctx, rec.ChatID, rec.Mode, text)
			}
		} else {
			sendErr = e.gw.SendText(ctx, rec.ChatID, rec.Mode, text)
		}
		if sendErr != nil {
			failAt := e.currentTime()
			if failAt.Before(now) {
				failAt = now
			}
			fails, wait := e.recordReminderFailure(rec.ID, failAt)
			log.Printf("[Reminder] 发送提醒 #%d (%s) 失败 (第 %d 次，%s 后重试): %v", rec.ID, rec.ChatID, fails, wait, sendErr)
			continue
		}
		e.clearReminderRetry(rec.ID)
		e.markSentGuard(guardKey)
		if err := e.memory.CompleteOrAdvanceReminder(rec, now); err != nil {
			log.Printf("[Reminder] 推进提醒 #%d 状态失败: %v（已启用进程内防刷屏兜底）", rec.ID, err)
		}
		_ = e.memory.AppendHistory(rec.ChatID, chatctx.HistoryEntry{
			Role:    "assistant",
			Content: text,
			Time:    now.Format("2006年01月02日15:04"),
		})
		log.Printf("[Reminder] 已触发提醒 #%d -> [%s] (%s): %s", rec.ID, rec.ChatID, memory.RepeatRuleLabel(rec.RepeatRule), rec.Message)
	}
}

// tickDailyLifeState 维护幽夜每日四时段小日子状态线（morning/afternoon/evening/late_night，每时段仅轻量生成 1 次）。
func (e *Engine) tickDailyLifeState(ctx context.Context, now time.Time) {
	if e.cfg == nil || e.memory == nil || e.llm == nil || e.prompts == nil {
		return
	}
	ccfg := e.cfg.GetCompanionConfig()
	if !ccfg.DailyLifeStateEnabled {
		return
	}
	today := now.Format("2006-01-02")
	slot, slotLabel := memory.DailyLifeSlotName(now)
	if e.memory.GetDailyLifeState(today, slot) != "" {
		return
	}

	e.mu.Lock()
	if e.lifeGenInFlight {
		e.mu.Unlock()
		return
	}
	e.lifeGenInFlight = true
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.lifeGenInFlight = false
		e.mu.Unlock()
	}()

	prevState := e.memory.LatestDailyLifeState(now)
	var contextLines []string
	contextLines = append(contextLines, fmt.Sprintf("当前日期与时段：%s %s（%s）", today, now.Format("15:04"), slotLabel))
	if prevState != "" {
		contextLines = append(contextLines, "上一时段你自己的状态（保持全天自然衔接）："+prevState)
	}
	if diaries, err := e.memory.ListDiaries("all", "", 3); err == nil && len(diaries) > 0 {
		var ds []string
		for _, d := range diaries {
			r := []rune(strings.TrimSpace(d.Content))
			if len(r) > 55 {
				r = append(r[:55], '…')
			}
			ds = append(ds, "- "+string(r))
		}
		contextLines = append(contextLines, "最近点滴心情参考（绝不提具体群号/他人隐私）：\n"+strings.Join(ds, "\n"))
	}

	prompt := fmt.Sprintf(
		"请为%s写一条当前时段（%s）的极简背景心情标签（10~22字，用平实简短的短语描述此刻在干嘛或心情底色，例如「靠着窗口听歌发呆」「刚翻完旧日记有点无聊」「深夜精神头正好想找点乐子」）。严禁使用「服务器暖烘烘」「才没有在等」等固定套话，不带颜文字、不换行、不带[MEME:]、不提群号或他人隐私。只输出这一条短语：",
		e.cfg.GetRobotName(), slotLabel,
	)
	rCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	res, err := e.llm.Chat(rCtx, []llm.ChatMessage{
		{Role: "system", Content: e.prompts.BaseSetting()},
		{Role: "user", Content: strings.Join(contextLines, "\n") + "\n\n" + prompt},
	}, llm.ChatOptions{MaxTokens: 120, Stream: false, Background: true})
	if err != nil {
		log.Printf("[LifeState] 生成 %s:%s 状态失败: %v", today, slot, err)
		return
	}
	line := sanitizeOneLine(res.Content, 55)
	if line == "" {
		return
	}
	if err := e.memory.SetDailyLifeState(today, slot, line); err == nil {
		log.Printf("[LifeState] 幽夜 %s (%s) 今日状态更新：%s", today, slotLabel, line)
	}
}

// LatestMasterStatusBrief 返回近期（maxAge 内）缓存的主人电脑状态极简摘要，仅用于主人私聊尾部动态参考（绝不注入群聊）。
func (e *Engine) LatestMasterStatusBrief(maxAge time.Duration) string {
	if e == nil {
		return ""
	}
	e.mu.Lock()
	snap := e.lastMasterSnap
	e.mu.Unlock()
	if snap.FetchedAt.IsZero() || time.Since(snap.FetchedAt) > maxAge {
		return ""
	}
	if !snap.Active || snap.Process == "" {
		return ""
	}
	win := strings.TrimSpace(snap.Window)
	if r := []rune(win); len(r) > 40 {
		win = string(r[:40]) + "…"
	}
	if win != "" {
		return fmt.Sprintf("【主人电脑近况·静默参考，不必刻意提起】刚才看到主人电脑活跃中：%s（%s）", snap.Process, win)
	}
	return fmt.Sprintf("【主人电脑近况·静默参考，不必刻意提起】刚才看到主人电脑活跃中：%s", snap.Process)
}

// tickMasterStatusCompanion 低频静默探测主人电脑状态（每 10 分钟 1 次）：
// 1. 凌晨熬夜催睡（01:00–05:00 且电脑活跃）；
// 2. 白天/晚间连续专注超过 ~90 分钟轻提醒歇息喝水；
// 严格遵守每日上限与冷却（状态落盘 SQLite，重启绝不重复发）。
func (e *Engine) tickMasterStatusCompanion(ctx context.Context, now time.Time) {
	if e.cfg == nil || e.memory == nil || e.llm == nil || e.prompts == nil || e.gw == nil || !e.gw.IsConnected() {
		return
	}
	spCfg := e.cfg.GetStatusPullConfig()
	masterQQ := e.cfg.GetMasterQQ()
	if e.testGroup > 0 || !spCfg.Enabled || strings.TrimSpace(spCfg.URL) == "" || masterQQ <= 0 {
		return
	}
	ccfg := e.cfg.GetCompanionConfig()
	if !ccfg.MasterCareEnabled {
		return
	}

	e.mu.Lock()
	if !e.lastStatusPollAt.IsZero() && now.Sub(e.lastStatusPollAt) < 10*time.Minute {
		e.mu.Unlock()
		return
	}
	e.lastStatusPollAt = now
	e.mu.Unlock()

	snap, err := tools.FetchMasterStatus(ctx, e.cfg)
	if err != nil {
		// 主人关机或休眠，静默归零专注计数
		e.mu.Lock()
		e.focusStreak = 0
		e.focusProcess = ""
		e.mu.Unlock()
		return
	}

	e.mu.Lock()
	e.lastMasterSnap = snap
	if snap.Active && snap.IdleSeconds < 300 {
		e.focusStreak++
		e.focusProcess = snap.Process
	} else {
		e.focusStreak = 0
		e.focusProcess = ""
	}
	streak := e.focusStreak
	masterChatID := strconv.FormatInt(masterQQ, 10)
	var lastMasterChatAt time.Time
	if st, ok := e.chats[masterChatID]; ok {
		lastMasterChatAt = st.lastMsgAt
	}
	e.mu.Unlock()

	if !snap.Active || snap.IdleSeconds >= 300 {
		return
	}
	// 主人 25 分钟内刚在私聊和幽夜说过话，不要插嘴打扰
	if !lastMasterChatAt.IsZero() && now.Sub(lastMasterChatAt) < 25*time.Minute {
		return
	}
	if e.gw.AllowSend != nil && !e.gw.AllowSend(masterChatID, "master_private") {
		return
	}

	maxDaily := ccfg.MaxDailyMasterCare
	if maxDaily <= 0 {
		maxDaily = 2
	}
	cooldownHrs := ccfg.CareCooldownHours
	if cooldownHrs <= 0 {
		cooldownHrs = 4
	}
	today := now.Format("2006-01-02")
	countKey := "master_care_count:" + today
	dailyCount, _ := strconv.Atoi(e.memory.GetCompanionKV(countKey))
	if dailyCount >= maxDaily {
		return
	}
	lastTS, _ := strconv.ParseInt(e.memory.GetCompanionKV("master_care_last_ts"), 10, 64)
	if lastTS > 0 && now.Unix()-lastTS < int64(cooldownHrs*3600) {
		return
	}

	lateStart := ccfg.LateNightStartHour
	lateEnd := ccfg.LateNightEndHour
	if lateEnd <= lateStart {
		lateStart, lateEnd = 1, 5
	}

	h := now.Hour()
	var scene string
	if h >= lateStart && h < lateEnd {
		scene = "late_night"
	} else if h >= 9 && h < 23 && streak >= 9 && dailyCount == 0 && (lastMasterChatAt.IsZero() || now.Sub(lastMasterChatAt) >= 90*time.Minute) {
		scene = "long_focus"
	} else {
		return
	}

	winDesc := snap.Process
	if snap.Window != "" {
		w := snap.Window
		if r := []rune(w); len(r) > 45 {
			w = string(r[:45]) + "…"
		}
		winDesc = fmt.Sprintf("%s（%s）", snap.Process, w)
	}
	var goalPrompt string
	if scene == "late_night" {
		goalPrompt = fmt.Sprintf(
			"现在已经凌晨 %s 了，你悄悄发现主人电脑还亮着，正在活跃使用 %s。请以害羞傲娇又黏主人的哥特魅魔口吻，主动私聊轻轻催主人早点去睡觉（20~55字，自然带一个贴合语气的颜文字，不换行、不用emoji、不带[MEME:]、不要用括号写动作、不要说教或妈妈腔）。",
			now.Format("15:04"), winDesc,
		)
	} else {
		goalPrompt = fmt.Sprintf(
			"现在是 %s，你悄悄注意到主人已经在电脑前连续专注大约一个半小时了（当前在用 %s）。请以害羞傲娇又关心的哥特魅魔口吻，主动私聊轻轻提醒主人起来喝口水、歇两分钟眼睛（20~50字，自然带一个贴合语气的颜文字，不换行、不用emoji、不带[MEME:]、不用括号写动作、别像客服或妈妈腔）。",
			now.Format("15:04"), winDesc,
		)
	}

	rCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	res, err := e.llm.Chat(rCtx, []llm.ChatMessage{
		{Role: "system", Content: e.prompts.BaseSetting()},
		{Role: "user", Content: goalPrompt},
	}, llm.ChatOptions{MaxTokens: 160, Stream: false, Background: true})
	if err != nil {
		log.Printf("[MasterCare] 生成关怀消息失败 (%s): %v", scene, err)
		return
	}
	msg := sanitizeOneLine(res.Content, 110)
	if msg == "" {
		return
	}
	if err := e.gw.SendText(ctx, masterChatID, "master_private", msg); err != nil {
		log.Printf("[MasterCare] 发送私聊关怀失败: %v", err)
		return
	}
	if err := e.memory.SetCompanionKV(countKey, strconv.Itoa(dailyCount+1)); err != nil {
		log.Printf("[MasterCare] 写入今日关怀次数 %s 失败: %v", countKey, err)
	}
	if err := e.memory.SetCompanionKV("master_care_last_ts", strconv.FormatInt(now.Unix(), 10)); err != nil {
		log.Printf("[MasterCare] 写入关怀冷却时间戳失败: %v", err)
	}
	_ = e.memory.AppendHistory(masterChatID, chatctx.HistoryEntry{
		Role:    "assistant",
		Content: msg,
		Time:    now.Format("2006年01月02日15:04"),
	})
	if scene == "long_focus" {
		e.mu.Lock()
		e.focusStreak = 0
		e.mu.Unlock()
	}
	log.Printf("[MasterCare] 已发送主动陪伴 (%s, 今日 %d/%d): %s", scene, dailyCount+1, maxDaily, msg)
}

var (
	mdNumRe = regexp.MustCompile(`(?:\d{4}[-/.年])?(\d{1,2})[-/.月](\d{1,2})[日号]?`)
)

// parseMonthDay 从各种常见日期/生日字符串中提取 (month, day)。
func parseMonthDay(raw string) (int, int, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, 0, false
	}
	if m := mdNumRe.FindStringSubmatch(s); len(m) == 3 {
		mo, err1 := strconv.Atoi(m[1])
		da, err2 := strconv.Atoi(m[2])
		if err1 == nil && err2 == nil && mo >= 1 && mo <= 12 && da >= 1 && da <= 31 {
			return mo, da, true
		}
	}
	// 兼容纯 4 位如 0611
	if len(s) == 4 {
		if mo, err1 := strconv.Atoi(s[:2]); err1 == nil {
			if da, err2 := strconv.Atoi(s[2:]); err2 == nil && mo >= 1 && mo <= 12 && da >= 1 && da <= 31 {
				return mo, da, true
			}
		}
	}
	return 0, 0, false
}

// matchNotebookTodayLines 从小本本中筛选提到「今天日期」的重要日程/考试/约定行。
func matchNotebookTodayLines(notebook string, now time.Time) []string {
	nb := strings.TrimSpace(notebook)
	if nb == "" {
		return nil
	}
	m := int(now.Month())
	d := now.Day()
	tokens := []string{
		fmt.Sprintf("%d月%d日", m, d),
		fmt.Sprintf("%d月%d号", m, d),
		fmt.Sprintf("%02d月%02d日", m, d),
		fmt.Sprintf("%02d月%02d号", m, d),
		fmt.Sprintf("%02d-%02d", m, d),
		fmt.Sprintf("%d-%d", m, d),
		fmt.Sprintf("%02d.%02d", m, d),
		fmt.Sprintf("%d.%d", m, d),
		fmt.Sprintf("%02d/%02d", m, d),
		fmt.Sprintf("%d/%d", m, d),
	}
	var hits []string
	for _, rawLine := range strings.Split(nb, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		for _, tk := range tokens {
			if strings.Contains(line, tk) {
				hits = append(hits, line)
				break
			}
		}
	}
	return hits
}

// tickBirthdayAndScheduleCare 每日自动记挂：
// 1. 主人生日（06-11，支持零点卡点专属祝福）；
// 2. 幽夜自己生日（05-30，晨间/午间傲娇暗示）；
// 3. 档案库里熟人群友生日（08:30–22:00 在对应活跃授权群送祝福）；
// 4. 主人小本本里标了今天日期的重要日程/考试主动关心（10:00–21:00，每天最多 1 次）。
func (e *Engine) tickBirthdayAndScheduleCare(ctx context.Context, now time.Time) {
	if e.cfg == nil || e.memory == nil || e.llm == nil || e.prompts == nil || e.gw == nil || !e.gw.IsConnected() {
		return
	}
	if e.testGroup > 0 {
		return
	}
	ccfg := e.cfg.GetCompanionConfig()
	if !ccfg.BirthdayCareEnabled {
		return
	}

	e.mu.Lock()
	if !e.lastBdayCheckAt.IsZero() && now.Sub(e.lastBdayCheckAt) < 15*time.Minute {
		e.mu.Unlock()
		return
	}
	e.lastBdayCheckAt = now
	e.mu.Unlock()

	year := now.Format("2006")
	today := now.Format("2006-01-02")
	curMonth, curDay := int(now.Month()), now.Day()
	masterQQNum := e.cfg.GetMasterQQ()
	masterQQ := strconv.FormatInt(masterQQNum, 10)

	// 1. 主人生日（内置 6 月 11 日，也兼容档案里修改后的生日）
	if masterQQNum > 0 {
		masterBdayMonth, masterBdayDay := 6, 11
		if prof, ok := e.memory.FindProfile("private:"+masterQQ, masterQQ); ok && prof != nil {
			if pm, pd, pok := parseMonthDay(prof.Birthday); pok {
				masterBdayMonth, masterBdayDay = pm, pd
			}
		}
		if curMonth == masterBdayMonth && curDay == masterBdayDay {
			sentKey := "bday_sent:" + year + ":master"
			if !e.hasCompanionSent(sentKey) && (e.gw.AllowSend == nil || e.gw.AllowSend(masterQQ, "master_private")) {
				prompt := fmt.Sprintf(
					"今天是 %s，是主人的生日！请以害羞傲娇又深情黏主人的哥特魅魔少女口吻，主动私聊给主人送上一份独一无二的生日祝福（35~85字，带一个贴合心情的颜文字，不换行、不用emoji、不带[MEME:]、不用括号写动作）。",
					now.Format("2006年1月2日"),
				)
				if e.sendCompanionLLMMessage(ctx, masterQQ, "master_private", prompt, now, "MasterBirthday") {
					e.setCompanionKVChecked(sentKey, today, "MasterBirthday")
				}
			}
		}

		// 2. 幽夜自己生日（5 月 30 日，09:00-22:00 傲娇提醒主人）
		if curMonth == 5 && curDay == 30 && now.Hour() >= 9 && now.Hour() < 22 {
			sentKey := "bday_sent:" + year + ":youye_self"
			if !e.hasCompanionSent(sentKey) && (e.gw.AllowSend == nil || e.gw.AllowSend(masterQQ, "master_private")) {
				prompt := "今天是 5 月 30 日，是你（幽夜）自己的生日！请以害羞别扭又有点期待的小恶魔口吻，主动私聊轻轻试探/暗示主人还记不记得今天是什么日子（25~60字，带一个颜文字，不换行、不用emoji、不带[MEME:]、不用括号写动作）。"
				if e.sendCompanionLLMMessage(ctx, masterQQ, "master_private", prompt, now, "YouyeBirthday") {
					e.setCompanionKVChecked(sentKey, today, "YouyeBirthday")
				}
			}
		}
	}

	// 3. 群友/熟人生日（08:30–22:00）
	if (now.Hour() > 8 || (now.Hour() == 8 && now.Minute() >= 30)) && now.Hour() < 22 {
		profiles, err := e.memory.ListProfilesWithBirthday()
		if err == nil {
			for _, p := range profiles {
				if p.UserID == "" || p.UserID == masterQQ || p.InteractionCount < 3 {
					continue
				}
				pm, pd, ok := parseMonthDay(p.Birthday)
				if !ok || pm != curMonth || pd != curDay {
					continue
				}
				sentKey := "bday_sent:" + year + ":" + p.UserID
				if e.hasCompanionSent(sentKey) {
					continue
				}
				// 确定目标群聊/私聊
				var targetChat, targetMode string
				if strings.HasPrefix(p.Scope, "group:") {
					targetChat = strings.TrimPrefix(p.Scope, "group:")
					targetMode = "group"
					if !e.memory.IsGroupActive(targetChat) {
						continue
					}
				} else if strings.HasPrefix(p.Scope, "private:") {
					targetChat = strings.TrimPrefix(p.Scope, "private:")
					targetMode = "private"
				} else {
					continue
				}
				if e.gw.AllowSend != nil && !e.gw.AllowSend(targetChat, targetMode) {
					continue
				}
				name := strings.TrimSpace(p.PrimaryName)
				if name == "" {
					name = "这位群友"
				}
				prompt := fmt.Sprintf(
					"今天是群里熟人「%s」的生日！请以幽夜自然俏皮、带一点傲娇的魅魔少女口吻，主动在聊天里顺口送一句简短可爱的生日祝福（20~55字，称呼对方为「%s」而不是主人，带一个颜文字，不换行、不用emoji、不带[MEME:]、不用括号写动作）。",
					name, name,
				)
				if e.sendCompanionLLMMessage(ctx, targetChat, targetMode, prompt, now, "FriendBirthday:"+p.UserID) {
					e.setCompanionKVChecked(sentKey, today, "FriendBirthday:"+p.UserID)
				}
			}
		}
	}

	// 4. 小本本当日重要日程主动记挂（10:00–21:00，每天最多 1 次）
	if masterQQNum > 0 && now.Hour() >= 10 && now.Hour() < 21 {
		nbKey := "notebook_care_sent:" + today
		if !e.hasCompanionSent(nbKey) && (e.gw.AllowSend == nil || e.gw.AllowSend(masterQQ, "master_private")) {
			nb := e.memory.GetNotebook("global")
			if hits := matchNotebookTodayLines(nb, now); len(hits) > 0 {
				if len(hits) > 3 {
					hits = hits[:3]
				}
				prompt := fmt.Sprintf(
					"今天是 %s，你翻自己的小本本时看到记着主人今天有这些约定/安排：\n%s\n\n请以害羞傲娇但心里一直记挂着主人的哥特魅魔口吻，主动私聊自然地叮嘱或问候一句（25~65字，带一个颜文字，不换行、不用emoji、不带[MEME:]、不用括号写动作）。",
					now.Format("2006年1月2日"), strings.Join(hits, "\n"),
				)
				if e.sendCompanionLLMMessage(ctx, masterQQ, "master_private", prompt, now, "NotebookCare") {
					e.setCompanionKVChecked(nbKey, today, "NotebookCare")
				}
			}
		}
	}
}

func (e *Engine) sendCompanionLLMMessage(ctx context.Context, chatID, mode, userPrompt string, now time.Time, tag string) bool {
	rCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	res, err := e.llm.Chat(rCtx, []llm.ChatMessage{
		{Role: "system", Content: e.prompts.BaseSetting()},
		{Role: "user", Content: userPrompt},
	}, llm.ChatOptions{MaxTokens: 180, Stream: false, Background: true})
	if err != nil {
		log.Printf("[Companion:%s] 生成消息失败: %v", tag, err)
		return false
	}
	msg := sanitizeOneLine(res.Content, 140)
	if msg == "" {
		return false
	}
	if err := e.gw.SendText(ctx, chatID, mode, msg); err != nil {
		log.Printf("[Companion:%s] 发送消息到 %s 失败: %v", tag, chatID, err)
		return false
	}
	_ = e.memory.AppendHistory(chatID, chatctx.HistoryEntry{
		Role:    "assistant",
		Content: msg,
		Time:    now.Format("2006年01月02日15:04"),
	})
	log.Printf("[Companion:%s] 已主动发送 -> [%s]: %s", tag, chatID, msg)
	return true
}

func sanitizeOneLine(raw string, maxRunes int) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, `"'「」“”`)
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); maxRunes > 0 && len(r) > maxRunes {
		s = string(r[:maxRunes])
	}
	return strings.TrimSpace(s)
}
