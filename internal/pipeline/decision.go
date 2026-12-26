package pipeline

import (
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"AstrumYouye/internal/config"
)

const (
	replyThreshold         = 58.0
	ragHormoneGain         = 80.0
	maxConsecutiveBotTurns = 4
	otherBotThresholdBonus = 40.0
)

var questionKeywords = []string{"?", "？", "吗", "呢", "怎么", "什么", "谁", "为什么"}

// GroupMoodState 1:1 复刻 Python core/brain.py 的精力、非线性活跃度、话题激素、发言欲望与连聊计数。
type GroupMoodState struct {
	Energy              float64
	Activity            float64
	TopicHormone        float64
	DesirePct           float64
	LastUpdate          time.Time
	LastMessageTime     time.Time
	IceBreakFailCount   int
	ConsecutiveBotTurns int
}

// DecisionEngine 完整 1:1 复刻幽夜的精力恢复、非线性活跃度、10 分钟半衰、生物钟高斯峰、
// 双模式 Sigmoid 欲望、话题激素、防 Bot 套娃与主人依赖加权逻辑。
type DecisionEngine struct {
	cfg *config.Config

	mu     sync.Mutex
	groups map[string]*GroupMoodState
}

func NewDecisionEngine(cfg *config.Config) *DecisionEngine {
	return &DecisionEngine{
		cfg:    cfg,
		groups: map[string]*GroupMoodState{},
	}
}

func (d *DecisionEngine) getOrCreateLocked(chatID string, now time.Time) *GroupMoodState {
	st, ok := d.groups[chatID]
	if !ok {
		st = &GroupMoodState{
			Energy:          d.cfg.GetEnergyConfig().Initial,
			Activity:        0,
			TopicHormone:    0,
			LastUpdate:      now,
			LastMessageTime: now,
		}
		d.groups[chatID] = st
	}
	return st
}

// SmoothTimeWeight 1:1 复刻 core/brain.py._calculate_smooth_time_weight：分段基准 + 早/午/晚三大高斯活跃峰。
func SmoothTimeWeight(now time.Time) float64 {
	t := float64(now.Hour()) + float64(now.Minute())/60.0
	var base float64
	switch {
	case t >= 0 && t < 7.8:
		if t < 1.0 {
			base = 0.7 - (t/1.0)*0.45
		} else if t < 7.0 {
			base = 0.25
		} else {
			base = 0.25 + ((t-7.0)/0.8)*0.45
		}
	case t >= 23.8:
		base = 0.9 - (t-23.8)*0.8
	default:
		base = 0.9
	}
	peak := func(mu, sig, amp float64) float64 {
		diff := t - mu
		return amp * math.Exp(-(diff*diff)/(2*sig*sig))
	}
	w := base + peak(8.0, 0.6, 0.5) + peak(12.8, 0.8, 0.4) + peak(20.0, 1.5, 0.4)
	if w < 0.2 {
		return 0.2
	}
	if w > 1.5 {
		return 1.5
	}
	return w
}

// RecoverEnergy 按经过的分钟数平滑恢复精力（上限 cfg.Energy.Max）。
func (d *DecisionEngine) RecoverEnergy(chatID string, now time.Time) float64 {
	eCfg := d.cfg.GetEnergyConfig()
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.getOrCreateLocked(chatID, now)
	mins := now.Sub(st.LastUpdate).Minutes()
	if mins > 0 {
		st.Energy = math.Min(eCfg.Max, st.Energy+mins*eCfg.RecoveryPerMin)
		st.LastUpdate = now
	}
	return st.Energy
}

func (d *DecisionEngine) ConsumeEnergy(chatID string) float64 {
	eCfg := d.cfg.GetEnergyConfig()
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.getOrCreateLocked(chatID, time.Now())
	st.Energy = math.Max(0, st.Energy-eCfg.CostPerReply)
	return st.Energy
}

// BoostActivity 1:1 复刻非线性活跃度增量：increment = (10.0 - current) * sensitivity，永不超过 10.0。
func (d *DecisionEngine) BoostActivity(chatID string, count float64) float64 {
	attCfg := d.cfg.GetAttentionConfig()
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	st := d.getOrCreateLocked(chatID, now)
	sens := attCfg.Sensitivity
	if sens <= 0 || sens >= 1 {
		sens = 0.12
	}
	steps := int(math.Max(1, math.Round(count)))
	for i := 0; i < steps; i++ {
		st.Activity += (10.0 - st.Activity) * sens
	}
	st.LastMessageTime = now
	return st.Activity
}

// DecayAllActivities 每 10 分钟执行一次恒定半衰降温（匹配 brain.py decay_heartbeat）。
func (d *DecisionEngine) DecayAllActivities() {
	attCfg := d.cfg.GetAttentionConfig()
	d.mu.Lock()
	defer d.mu.Unlock()
	decay := attCfg.DecayLevel
	if decay <= 0 || decay >= 1 {
		decay = 0.65
	}
	for _, st := range d.groups {
		st.Activity *= decay
		if st.Activity < 0.1 {
			st.Activity = 0
		}
	}
}

func (d *DecisionEngine) ResetIceBreakFail(chatID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if st, ok := d.groups[chatID]; ok {
		st.IceBreakFailCount = 0
	}
}

func (d *DecisionEngine) IncIceBreakFail(chatID string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.getOrCreateLocked(chatID, time.Now())
	st.IceBreakFailCount++
	return st.IceBreakFailCount
}

func (d *DecisionEngine) IceBreakFailCount(chatID string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	if st, ok := d.groups[chatID]; ok {
		return st.IceBreakFailCount
	}
	return 0
}

func speakerKey(m IncomingMessage, idx int) string {
	if m.UserID > 0 {
		return fmt.Sprintf("uid:%d", m.UserID)
	}
	if n := strings.TrimSpace(m.Name); n != "" {
		return "name:" + n
	}
	return fmt.Sprintf("idx:%d", idx)
}

// OtherBotSpeakerKeys 1:1 复刻 Python engine_decision._other_bot_speaker_keys：按发言人归组统计在叫其他 bot 的发言人。
func OtherBotSpeakerKeys(cfg *config.Config, chatID string, batch []IncomingMessage) (allSpeakers, otherBotSpeakers map[string]bool) {
	allSpeakers = map[string]bool{}
	otherBotSpeakers = map[string]bool{}
	if cfg == nil {
		return allSpeakers, otherBotSpeakers
	}
	for i, m := range batch {
		spk := speakerKey(m, i)
		allSpeakers[spk] = true
		isWLBot := m.IsBot && cfg.IsWhitelistedBot(m.UserID)
		if cfg.MessageTargetsOtherBot(chatID, m.RawText, m.RawSegments, isWLBot) {
			otherBotSpeakers[spk] = true
		}
	}
	return allSpeakers, otherBotSpeakers
}

// IsBatchOnlyOtherBot 1:1 复刻 Python engine_decision.is_batch_only_other_bot：
// 只有当本批「所有发言人」都在叫/提到其他 bot 时才整批静默；
// 同窗口内若主人或其他群友也在正常说话，绝不连坐静默！
func IsBatchOnlyOtherBot(cfg *config.Config, chatID string, batch []IncomingMessage) bool {
	allSpeakers, otherBotSpeakers := OtherBotSpeakerKeys(cfg, chatID, batch)
	if len(otherBotSpeakers) == 0 {
		return false
	}
	for spk := range allSpeakers {
		if !otherBotSpeakers[spk] {
			return false
		}
	}
	return true
}

func (d *DecisionEngine) updateDesireLocked(st *GroupMoodState, now time.Time) (desire float64, bioWeight float64) {
	recentLevel := math.Min(st.Activity/5.0, 1.0)
	followDesire := recentLevel * 80.0 * (st.Energy / 100.0)
	iceBreakDesire := (1.0 - recentLevel) * 60.0 * math.Max(0, (st.Energy-60.0)/40.0)
	bioWeight = SmoothTimeWeight(now)
	totalDesire := math.Max(followDesire, iceBreakDesire) * bioWeight

	attCfg := d.cfg.GetAttentionConfig()
	alpha := attCfg.SigmoidAlpha
	if alpha <= 0 {
		alpha = 0.08
	}
	centre := attCfg.SigmoidCentre
	if centre <= 0 {
		centre = 50.0
	}
	desire = 100.0 / (1.0 + math.Exp(-alpha*(totalDesire-centre)))
	st.DesirePct = math.Round(desire*10) / 10
	return st.DesirePct, bioWeight
}

// GroupMoodSnapshot 返回只读快照，供控制台大盘展示各群精力、活跃度、欲望与生物钟。
type GroupMoodSnapshot struct {
	ChatID            string  `json:"chat_id"`
	Energy            float64 `json:"energy"`
	Activity          float64 `json:"activity"`
	DesirePct         float64 `json:"desire_pct"`
	BioWeight         float64 `json:"bio_weight"`
	IceBreakFailCount int     `json:"ice_break_fail_count"`
	LastMessageAt     string  `json:"last_message_at"`
}

func (d *DecisionEngine) Snapshot() []GroupMoodSnapshot {
	now := time.Now()
	eCfg := d.cfg.GetEnergyConfig()
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]GroupMoodSnapshot, 0, len(d.groups))
	bioW := math.Round(SmoothTimeWeight(now)*100) / 100
	for id, st := range d.groups {
		mins := now.Sub(st.LastUpdate).Minutes()
		energy := st.Energy
		if mins > 0 {
			energy = math.Min(eCfg.Max, energy+mins*eCfg.RecoveryPerMin)
		}
		tmp := *st
		tmp.Energy = energy
		desire, _ := d.updateDesireLocked(&tmp, now)
		out = append(out, GroupMoodSnapshot{
			ChatID:            id,
			Energy:            math.Round(energy*10) / 10,
			Activity:          math.Round(st.Activity*100) / 100,
			DesirePct:         desire,
			BioWeight:         bioW,
			IceBreakFailCount: st.IceBreakFailCount,
			LastMessageAt:     st.LastMessageTime.Format("15:04:05"),
		})
	}
	return out
}

func (d *DecisionEngine) RatiosForReplyWatch(chatID string) (energyRatio, bioRatio, activityRatio float64) {
	now := time.Now()
	e := d.RecoverEnergy(chatID, now)
	d.mu.Lock()
	st := d.getOrCreateLocked(chatID, now)
	act := st.Activity
	d.mu.Unlock()
	maxE := d.cfg.GetEnergyConfig().Max
	if maxE <= 0 {
		maxE = 100
	}
	energyRatio = math.Min(1.0, math.Max(0.0, e/maxE))
	bioRatio = math.Min(1.0, math.Max(0.0, (SmoothTimeWeight(now)-0.2)/1.3))
	activityRatio = math.Min(1.0, math.Max(0.0, act/5.0))
	return
}

type DecisionResult struct {
	ShouldReply bool
	Reason      string
	Score       float64
	Threshold   float64
	Energy      float64
	DesirePct   float64
	Hormone     float64
	BioWeight   float64
	Activity    float64
}

// Decide 1:1 照抄 Python core/engine/engine_decision.py 的完整决策链与全部数值：
// 1. 私聊直通；
// 2. 话题激素：new_hormone = min(current * 0.60 + clamp(ragInterest,0,1) * 80.0, 100.0)；
// 3. 纯 Bot 连续互聊上限 4 轮拦截（MAX_CONSECUTIVE_BOT_REPLIES = 4）；
// 4. 强呼 / 真人命中关键词(human_calling) / 破冰直通；
// 5. 点名其他 bot 静默；
// 6. 精力枯竭（< MinActive 且无主人）拒绝；
// 7. 模糊地带综合打分：精力*0.4 + Sigmoid欲望*0.2 + 话题激素*0.2 + 充沛加成(>=85:+15) + 问句(+10) + 主人依赖(+20)，
//    对比基础门槛 58（非白名单 bot 伴随人类闲聊时 +40 = 98）。
func (d *DecisionEngine) Decide(
	chatID, mode string,
	batch []IncomingMessage,
	forceReply, iceBreak bool,
	otherBotMentioned bool,
	ragInterest ...float64,
) DecisionResult {
	if mode != "group" {
		return DecisionResult{ShouldReply: true, Reason: "private_chat"}
	}
	now := time.Now()
	energy := d.RecoverEnergy(chatID, now)

	interest := 0.0
	if len(ragInterest) > 0 {
		interest = math.Max(0, math.Min(1, ragInterest[0]))
	}

	hasMaster := false
	hasHuman := false
	humanCalling := false
	hasNonWhitelistedBot := false
	hasQuestion := false

	_, otherBotSpeakers := OtherBotSpeakerKeys(d.cfg, chatID, batch)
	var normalBatch []IncomingMessage
	for i, m := range batch {
		if !otherBotSpeakers[speakerKey(m, i)] {
			normalBatch = append(normalBatch, m)
		}
	}
	evalBatch := normalBatch
	if len(evalBatch) == 0 {
		evalBatch = batch
	}

	attCfg := d.cfg.GetAttentionConfig()
	eCfg := d.cfg.GetEnergyConfig()
	for _, m := range batch {
		if !m.IsBot {
			hasHuman = true
		} else if !d.cfg.IsWhitelistedBot(m.UserID) {
			hasNonWhitelistedBot = true
		}
		if !m.IsBot {
			low := strings.ToLower(m.RawText)
			for _, kw := range attCfg.Keywords {
				if kw != "" && strings.Contains(low, strings.ToLower(kw)) {
					humanCalling = true
					break
				}
			}
		}
	}
	for _, m := range evalBatch {
		if m.IsMaster {
			hasMaster = true
		}
		low := strings.ToLower(m.RawText)
		for _, qk := range questionKeywords {
			if strings.Contains(low, qk) {
				hasQuestion = true
				break
			}
		}
	}
	botCallingOnly := len(batch) > 0 && !hasHuman

	d.mu.Lock()
	st := d.getOrCreateLocked(chatID, now)
	// 1:1 照抄 engine_decision.py: new_hormone = min(current * 0.60 + rag_interest * 80.0, 100.0)
	st.TopicHormone = math.Min(st.TopicHormone*0.60+interest*ragHormoneGain, 100.0)
	desire, bioWeight := d.updateDesireLocked(st, now)
	hormone := st.TopicHormone
	activity := st.Activity

	if !botCallingOnly {
		st.ConsecutiveBotTurns = 0
	} else if st.ConsecutiveBotTurns >= maxConsecutiveBotTurns {
		d.mu.Unlock()
		return DecisionResult{
			ShouldReply: false, Reason: "consecutive_bot_limit",
			Energy: energy, DesirePct: desire, Hormone: hormone, BioWeight: bioWeight, Activity: activity,
		}
	}

	finish := func(res DecisionResult) DecisionResult {
		if res.ShouldReply && botCallingOnly {
			st.ConsecutiveBotTurns++
		}
		d.mu.Unlock()
		return res
	}

	if forceReply || humanCalling || iceBreak {
		return finish(DecisionResult{
			ShouldReply: true, Reason: "force_or_human_calling",
			Energy: energy, DesirePct: desire, Hormone: hormone, BioWeight: bioWeight, Activity: activity,
		})
	}
	if otherBotMentioned {
		return finish(DecisionResult{
			ShouldReply: false, Reason: "calling_other_bot",
			Energy: energy, DesirePct: desire, Hormone: hormone, BioWeight: bioWeight, Activity: activity,
		})
	}
	if energy < eCfg.MinActive && !hasMaster {
		return finish(DecisionResult{
			ShouldReply: false, Reason: "low_energy_no_master",
			Energy: energy, DesirePct: desire, Hormone: hormone, BioWeight: bioWeight, Activity: activity,
		})
	}

	energyBonus := 0.0
	if energy >= 85 {
		energyBonus = 15.0
	}
	score := energy*0.4 + desire*0.2 + hormone*0.2 + energyBonus
	if hasQuestion {
		score += 10.0
	}
	if hasMaster {
		score += 20.0
	}
	threshold := replyThreshold
	if !hasQuestion && !hasMaster && !humanCalling && hasNonWhitelistedBot {
		threshold += otherBotThresholdBonus
	}
	willReply := score >= threshold
	return finish(DecisionResult{
		ShouldReply: willReply,
		Reason:      fmt.Sprintf("fuzzy=%.1f/%.0f", score, threshold),
		Score:       score,
		Threshold:   threshold,
		Energy:      energy,
		DesirePct:   desire,
		Hormone:     hormone,
		BioWeight:   bioWeight,
		Activity:    activity,
	})
}

// BuildIceBreakInstructions 生成分时段破冰指令（附最近自己说过的 3 句话防止重复炒同一个梗）。
func BuildIceBreakInstructions(now time.Time, recentOwnLines []string) string {
	hour := now.Hour()
	var timeDesc, timeTip string
	switch {
	case hour >= 1 && hour <= 5:
		timeDesc = "深夜"
		timeTip = "这个点群里大都没睡，语气要飘、要轻，别提「早上好」「今天」这种白天词。"
	case hour >= 6 && hour <= 9:
		timeDesc = "早上"
		timeTip = "刚醒的时间点，可以说刚睁眼、做了个梦之类，别装得精神抖擞。"
	case hour >= 10 && hour <= 12:
		timeDesc = "上午"
		timeTip = "上午的口气，日常一点。"
	case hour >= 13 && hour <= 16:
		timeDesc = "午后"
		timeTip = "午后容易犯困，可以带点懒散。"
	case hour >= 17 && hour <= 19:
		timeDesc = "傍晚"
		timeTip = "傍晚可以说天色、说饿。"
	default:
		timeDesc = "晚上"
		timeTip = "晚上语气放松一点。"
	}

	var histBlock string
	var cleanLines []string
	for _, l := range recentOwnLines {
		l = strings.TrimSpace(l)
		if l != "" {
			runes := []rune(l)
			if len(runes) > 60 {
				l = string(runes[:60])
			}
			cleanLines = append(cleanLines, "  - "+l)
		}
	}
	if len(cleanLines) > 3 {
		cleanLines = cleanLines[len(cleanLines)-3:]
	}
	if len(cleanLines) > 0 {
		histBlock = "\n【你最近在群里说过的话】（**换角度，别重复，别又说一遍同样的梗**）\n" +
			strings.Join(cleanLines, "\n") + "\n"
	}

	return fmt.Sprintf(
		"--- 破冰模式指令 ---\n"+
			"当前环境：群里安静了一段时间，没人说话。\n"+
			"当前时间：%s（%s）\n%s\n"+
			"【怎么开口】\n"+
			"1. 先看最近历史里最后几条，能接就接——接着上一个话题补一句比凭空起新话题自然得多。\n"+
			"2. 实在没话头，就用当前时间点的真实状态开口：%s\n"+
			"3. 像真人一样自然，不一定要提问，也不必每次都问「有人吗」。\n"+
			"4. 30-60 字，一句话说完，仅在特别贴合时偶尔配一个 [MEME:情绪|意图]，不用硬带。\n",
		now.Format("2006-01-02 15:04"),
		timeDesc,
		histBlock,
		timeTip,
	)
}
