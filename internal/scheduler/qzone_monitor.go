package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/gateway"
	"AstrumYouye/internal/llm"
	"AstrumYouye/internal/memory"
	"AstrumYouye/internal/prompts"
	"AstrumYouye/internal/sender"
	"AstrumYouye/internal/tools"
)

var qzoneJSONObjRe = regexp.MustCompile(`(?s)\{.*\}`)

type qzoneState struct {
	Initialized     bool     `json:"initialized"`
	SeenComments    []string `json:"seen_comments"`
	SeenFeeds       []string `json:"seen_feeds"`
	LastPollAt      string   `json:"last_poll_at"`
	PostsTodayDate  string   `json:"posts_today_date"`
	PostsTodayCount int      `json:"posts_today_count"`
	LastPostAt      int64    `json:"last_post_at"`
	NextPostCheckAt int64    `json:"next_post_check_at"`
	RecentSelfPosts []string `json:"recent_self_posts"`
}

// QZoneStatusSnapshot 供 WebUI 实时展示幽夜 QQ 空间自主动态状态与开关。
type QZoneStatusSnapshot struct {
	Config          config.QZoneMonitorConfig `json:"config"`
	PostsToday      int                       `json:"posts_today"`
	LastPollAt      string                    `json:"last_poll_at"`
	LastPostAt      string                    `json:"last_post_at"`
	NextPostCheckAt string                    `json:"next_post_check_at"`
	RecentSelfPosts []string                  `json:"recent_self_posts"`
}

type feedDecision struct {
	Like        bool   `json:"like"`
	Comment     bool   `json:"comment"`
	CommentText string `json:"comment_text"`
	Reason      string `json:"reason"`
}

type autonomousMoodDecision struct {
	ShouldPost bool   `json:"should_post"`
	Content    string `json:"content"`
	Reason     string `json:"reason"`
}

// QZoneMonitor 后台 QQ 空间自主生活与社交互动守护：
// 1. 首次启动静默记录现有旧动态/旧评论基线，绝不考古刷屏；
// 2. 自主刷空间与互动：由幽夜自己阅读好友新动态并决定要不要点赞、要不要评论、说些什么（而不是机械必赞/必评）；
// 3. 自主发动态：结合当前时段、近期日记心情与空间氛围，幽夜自己决定此刻想不想发一条说说（含深夜免打扰、每日上限与自然随机间隔）；
// 4. 自主回复自己说说下的新评论（区分主人与普通好友语气）；
// 5. 全程热读取 WebUI 开关，切换后无需重启立即生效。
type QZoneMonitor struct {
	cfg           *config.Config
	llm           *llm.Client
	prompts       *prompts.Manager
	memory        *memory.Store
	gw            *gateway.OneBotGateway
	statePath     string
	testGroup     int64
	isBlacklisted func(int64) bool

	mu sync.Mutex
}

func NewQZoneMonitor(
	cfg *config.Config,
	llmClient *llm.Client,
	promptMgr *prompts.Manager,
	memStore *memory.Store,
	gw *gateway.OneBotGateway,
	dataDir string,
	testGroup int64,
	isBlacklisted func(int64) bool,
) *QZoneMonitor {
	return &QZoneMonitor{
		cfg:           cfg,
		llm:           llmClient,
		prompts:       promptMgr,
		memory:        memStore,
		gw:            gw,
		statePath:     filepath.Join(dataDir, "qzone_state.json"),
		testGroup:     testGroup,
		isBlacklisted: isBlacklisted,
	}
}

// StatusSnapshot 返回当前开关配置、今日自主发动态计数与最近状态，供 WebUI 展示。
func (m *QZoneMonitor) StatusSnapshot() QZoneStatusSnapshot {
	m.mu.Lock()
	st := m.loadState()
	m.mu.Unlock()

	qcfg := m.cfg.GetQZoneConfig()
	today := time.Now().Format("2006-01-02")
	postsToday := 0
	if st.PostsTodayDate == today {
		postsToday = st.PostsTodayCount
	}
	lastPost := ""
	if st.LastPostAt > 0 {
		lastPost = time.Unix(st.LastPostAt, 0).Format("2006-01-02 15:04")
	}
	nextCheck := ""
	if st.NextPostCheckAt > 0 {
		nextCheck = time.Unix(st.NextPostCheckAt, 0).Format("15:04")
	}
	recent := make([]string, len(st.RecentSelfPosts))
	copy(recent, st.RecentSelfPosts)
	return QZoneStatusSnapshot{
		Config:          qcfg,
		PostsToday:      postsToday,
		LastPollAt:      st.LastPollAt,
		LastPostAt:      lastPost,
		NextPostCheckAt: nextCheck,
		RecentSelfPosts: recent,
	}
}

func (m *QZoneMonitor) loadState() qzoneState {
	var st qzoneState
	if raw, err := os.ReadFile(m.statePath); err == nil {
		_ = json.Unmarshal(raw, &st)
	}
	return st
}

func (m *QZoneMonitor) saveState(st qzoneState) {
	if len(st.SeenComments) > 500 {
		st.SeenComments = st.SeenComments[len(st.SeenComments)-500:]
	}
	if len(st.SeenFeeds) > 500 {
		st.SeenFeeds = st.SeenFeeds[len(st.SeenFeeds)-500:]
	}
	if len(st.RecentSelfPosts) > 8 {
		st.RecentSelfPosts = st.RecentSelfPosts[len(st.RecentSelfPosts)-8:]
	}
	st.LastPollAt = time.Now().Format("2006-01-02 15:04:05")
	if b, err := json.MarshalIndent(st, "", "  "); err == nil {
		_ = os.MkdirAll(filepath.Dir(m.statePath), 0o755)
		tmp := m.statePath + ".tmp"
		if os.WriteFile(tmp, b, 0o644) == nil {
			_ = os.Rename(tmp, m.statePath)
		}
	}
}

func (m *QZoneMonitor) Run(ctx context.Context) {
	if m.testGroup > 0 {
		log.Printf("[QZoneMonitor] 灰度测试模式已静默跳过空间后台自主互动")
		return
	}
	qcfg := m.cfg.GetQZoneConfig()
	log.Printf("[QZoneMonitor] QQ 空间自主生活守护已就绪 (总开关=%v 自主发说说=%v 自主刷动态=%v 自主点赞=%v 自主评论=%v 自动回评=%v)",
		qcfg.Enabled, qcfg.AutoPublishMood, qcfg.AutoBrowseFeeds, qcfg.AutoLikeFriends, qcfg.AutoCommentFriends, qcfg.AutoReplyComments)

	// 启动后缓 25 秒等 NapCat 稳定连上
	select {
	case <-ctx.Done():
		return
	case <-time.After(25 * time.Second):
	}

	for {
		if ctx.Err() != nil {
			return
		}
		curCfg := m.cfg.GetQZoneConfig()
		if curCfg.Enabled && m.gw != nil && m.gw.IsConnected() {
			m.pollOnce(ctx, curCfg)
		}
		baseSec := curCfg.PollInterval
		if baseSec < 60 {
			baseSec = 240
		}
		// 像真人随手刷空间一样加入自然随机波动（±25%）
		jitterRange := baseSec / 2
		if jitterRange < 40 {
			jitterRange = 40
		}
		waitSec := baseSec + rand.Intn(jitterRange) - jitterRange/2
		if waitSec < 60 {
			waitSec = 60
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(waitSec) * time.Second):
		}
	}
}

func (m *QZoneMonitor) pollOnce(ctx context.Context, qcfg config.QZoneMonitorConfig) {
	m.mu.Lock()
	st := m.loadState()
	m.mu.Unlock()

	seenCmt := make(map[string]bool, len(st.SeenComments))
	for _, k := range st.SeenComments {
		seenCmt[k] = true
	}
	seenFeed := make(map[string]bool, len(st.SeenFeeds))
	for _, k := range st.SeenFeeds {
		seenFeed[k] = true
	}

	selfQQ := strconv.FormatInt(m.cfg.Connection.QQ, 10)
	masterQQ := strconv.FormatInt(m.cfg.GetMasterQQ(), 10)

	// 1. 拉取自己最近说说与评论
	var moods []tools.QZoneMood
	if qcfg.AutoReplyComments || !st.Initialized {
		var err error
		moods, err = tools.QZoneListMyMoods(ctx, m.gw, m.cfg, 8)
		if err != nil {
			log.Printf("[QZoneMonitor] 拉取自己说说失败: %v", err)
		}
	}

	// 2. 拉取好友动态
	var feeds []tools.QZoneFriendFeed
	if qcfg.AutoBrowseFeeds || !st.Initialized {
		var ferr error
		feeds, ferr = tools.QZoneListFriendFeeds(ctx, m.gw, m.cfg, 12)
		if ferr != nil {
			log.Printf("[QZoneMonitor] 拉取好友动态失败: %v", ferr)
		}
	}

	// 冷启动基线：首次运行仅记录已有评论与动态，绝不考古刷屏！
	if !st.Initialized {
		for _, md := range moods {
			for _, c := range md.Comments {
				k := md.TID + ":" + c.TID
				if !seenCmt[k] {
					seenCmt[k] = true
					st.SeenComments = append(st.SeenComments, k)
				}
			}
		}
		for _, f := range feeds {
			if f.Key != "" && !seenFeed[f.Key] {
				seenFeed[f.Key] = true
				st.SeenFeeds = append(st.SeenFeeds, f.Key)
			}
		}
		// 冷启动后先缓 15~40 分钟再首次自主考虑发说说，避免一重启就突兀发一条
		st.NextPostCheckAt = time.Now().Add(time.Duration(15+rand.Intn(25)) * time.Minute).Unix()
		st.Initialized = true
		m.mu.Lock()
		m.saveState(st)
		m.mu.Unlock()
		log.Printf("[QZoneMonitor] 首次基线记录完成（已有评论 %d 条，动态 %d 条），下轮开始自主空间互动", len(st.SeenComments), len(st.SeenFeeds))
		return
	}

	// 3. 自主回复自己说说下的新评论
	if qcfg.AutoReplyComments {
		replied := 0
		for _, md := range moods {
			for _, c := range md.Comments {
				k := md.TID + ":" + c.TID
				if seenCmt[k] {
					continue
				}
				seenCmt[k] = true
				st.SeenComments = append(st.SeenComments, k)

				if c.Uin == "" || c.Uin == selfQQ {
					continue
				}
				if uid, err := strconv.ParseInt(c.Uin, 10, 64); err == nil && m.isBlacklisted != nil && m.isBlacklisted(uid) {
					continue
				}
				if replied >= 3 {
					continue
				}
				replyText := m.generateCommentReply(ctx, md.Content, c.Name, c.Content, c.Uin == masterQQ)
				if replyText != "" {
					if err := tools.QZoneCommentMood(ctx, m.gw, m.cfg, md.Uin, md.TID, replyText); err == nil {
						log.Printf("[QZoneMonitor] 已回复 %s(%s) 的空间评论: %s", c.Name, c.Uin, replyText)
						replied++
					} else {
						log.Printf("[QZoneMonitor] 回复空间评论失败: %v", err)
					}
				}
			}
		}
	}

	// 4. 自主刷好友新动态：由幽夜自己决定要不要点赞、要不要评论、怎么评（不再机械随机！）
	var recentFeedVibes []string
	if qcfg.AutoBrowseFeeds && (qcfg.AutoLikeFriends || qcfg.AutoCommentFriends) {
		judged := 0
		for _, f := range feeds {
			if f.Key == "" || seenFeed[f.Key] {
				continue
			}
			seenFeed[f.Key] = true
			st.SeenFeeds = append(st.SeenFeeds, f.Key)

			if f.OpUin == "" || f.OpUin == selfQQ {
				continue
			}
			if uid, err := strconv.ParseInt(f.OpUin, 10, 64); err == nil && m.isBlacklisted != nil && m.isBlacklisted(uid) {
				continue
			}
			if strings.TrimSpace(f.Content) == "" && len(f.ImageURLs) == 0 {
				continue
			}
			name := f.Remark
			if name == "" {
				name = f.Nickname
			}
			isMaster := f.OpUin == masterQQ
			if strings.TrimSpace(f.Content) != "" && len(recentFeedVibes) < 3 {
				who := name
				if isMaster {
					who = "主人"
				}
				recentFeedVibes = append(recentFeedVibes, fmt.Sprintf("%s发了：%s", who, trimRuneSummary(f.Content, 45)))
			}
			if !isMaster && judged >= 3 {
				continue
			}
			judged++

			dec := m.decideFeedInteraction(ctx, name, f.Content, len(f.ImageURLs), isMaster, qcfg.AutoLikeFriends, qcfg.AutoCommentFriends)
			if dec.Like && qcfg.AutoLikeFriends {
				if err := tools.QZoneLikeMood(ctx, m.gw, m.cfg, f.OpUin, f.Key); err == nil {
					log.Printf("[QZoneMonitor] 幽夜自主点赞 %s(%s) | 理由=%s", name, f.OpUin, dec.Reason)
				} else {
					log.Printf("[QZoneMonitor] 点赞好友动态失败: %v", err)
				}
			}
			if dec.Comment && qcfg.AutoCommentFriends && strings.TrimSpace(dec.CommentText) != "" {
				if err := tools.QZoneCommentMood(ctx, m.gw, m.cfg, f.OpUin, f.Key, dec.CommentText); err == nil {
					log.Printf("[QZoneMonitor] 幽夜自主评论 %s(%s): %s | 理由=%s", name, f.OpUin, dec.CommentText, dec.Reason)
				} else {
					log.Printf("[QZoneMonitor] 评论好友动态失败: %v", err)
				}
			}
			if !dec.Like && !dec.Comment {
				log.Printf("[QZoneMonitor] 幽夜刷过 %s(%s) 决定静静划走 | 理由=%s", name, f.OpUin, dec.Reason)
			}
		}
	}

	// 5. 自主决定要不要主动发一条 QQ 空间说说（无需任何人提醒！）
	if qcfg.AutoPublishMood {
		m.maybePublishAutonomousMood(ctx, qcfg, &st, recentFeedVibes)
	}

	m.mu.Lock()
	m.saveState(st)
	m.mu.Unlock()
}

func isQZoneQuietHours(now time.Time) bool {
	h, min := now.Hour(), now.Minute()
	// 深夜 01:00 - 07:30 乖乖睡觉，不半夜刷屏发说说
	if h >= 1 && h < 7 {
		return true
	}
	if h == 7 && min < 30 {
		return true
	}
	return false
}

func (m *QZoneMonitor) maybePublishAutonomousMood(ctx context.Context, qcfg config.QZoneMonitorConfig, st *qzoneState, recentFeedVibes []string) {
	if m.llm == nil || qcfg.MaxDailyPosts <= 0 {
		return
	}
	now := time.Now()
	if isQZoneQuietHours(now) {
		return
	}
	today := now.Format("2006-01-02")
	if st.PostsTodayDate != today {
		st.PostsTodayDate = today
		st.PostsTodayCount = 0
	}
	if st.PostsTodayCount >= qcfg.MaxDailyPosts {
		return
	}
	minGap := time.Duration(qcfg.MinPostIntervalHrs) * time.Hour
	if minGap < time.Hour {
		minGap = 4 * time.Hour
	}
	if st.LastPostAt > 0 && now.Sub(time.Unix(st.LastPostAt, 0)) < minGap {
		return
	}
	if st.NextPostCheckAt > 0 && now.Unix() < st.NextPostCheckAt {
		return
	}

	dec := m.decideAutonomousMood(ctx, now, st.RecentSelfPosts, recentFeedVibes)
	if !dec.ShouldPost || strings.TrimSpace(dec.Content) == "" {
		// 幽夜觉得此刻没啥想发的：自然隔 45~110 分钟后再随缘问自己一次
		nextMin := 45 + rand.Intn(65)
		st.NextPostCheckAt = now.Add(time.Duration(nextMin) * time.Minute).Unix()
		log.Printf("[QZoneMonitor] 幽夜思考后决定暂不发说说（%d分钟后再随缘想想）| 理由=%s", nextMin, dec.Reason)
		return
	}

	if err := tools.QZonePublishMood(ctx, m.gw, m.cfg, dec.Content, 1, nil); err != nil {
		log.Printf("[QZoneMonitor] 幽夜自主发说说失败: %v", err)
		st.NextPostCheckAt = now.Add(30 * time.Minute).Unix()
		return
	}
	st.PostsTodayCount++
	st.LastPostAt = now.Unix()
	st.RecentSelfPosts = append(st.RecentSelfPosts, dec.Content)
	// 发完后自然休息 [MinPostIntervalHrs, MinPostIntervalHrs+4h] 之间的随机时长，绝不死板定点刷屏
	extraMin := rand.Intn(240)
	st.NextPostCheckAt = now.Add(minGap + time.Duration(extraMin)*time.Minute).Unix()
	log.Printf("[QZoneMonitor] 幽夜自主发布了 QQ 空间说说 (今日第 %d/%d 条): %s | 理由=%s",
		st.PostsTodayCount, qcfg.MaxDailyPosts, dec.Content, dec.Reason)
}

func (m *QZoneMonitor) decideAutonomousMood(ctx context.Context, now time.Time, recentSelf []string, recentFeedVibes []string) autonomousMoodDecision {
	var ctxParts []string
	ctxParts = append(ctxParts, fmt.Sprintf("当前时间：%s（%s）", now.Format("2006年01月02日 15:04"), timePeriodLabel(now.Hour())))

	// 拉取少量近期日记/小本本感受与幽夜今日小日子状态作为灵感（不包含任何敏感 QQ 号或群号）
	if m.memory != nil {
		if life := m.memory.LatestDailyLifeState(now); life != "" {
			ctxParts = append(ctxParts, "你今天这个时段的小日子状态："+life)
		}
		if diaries, err := m.memory.ListDiaries("all", "", 4); err == nil && len(diaries) > 0 {
			var dLines []string
			for _, d := range diaries {
				dLines = append(dLines, "- "+trimRuneSummary(d.Content, 65))
			}
			ctxParts = append(ctxParts, "最近发生过的点滴记忆（仅作心情灵感，绝不能泄露具体群号/他人隐私）：\n"+strings.Join(dLines, "\n"))
		}
		if nb := strings.TrimSpace(m.memory.GetNotebook("global")); nb != "" {
			ctxParts = append(ctxParts, "小本本上的近况："+trimRuneSummary(nb, 80))
		}
	}
	if len(recentFeedVibes) > 0 {
		ctxParts = append(ctxParts, "刚刚逛空间看到的好友动态氛围：\n- "+strings.Join(recentFeedVibes, "\n- "))
	}
	if len(recentSelf) > 0 {
		ctxParts = append(ctxParts, "你最近已经发过的说说（避免主题和句式重复）：\n- "+strings.Join(recentSelf, "\n- "))
	}

	prompt := fmt.Sprintf(
		"你是%s。现在没有任何人催你，完全由你自己决定此刻想不想随手发一条 QQ 空间说说。\n\n"+
			"%s\n\n"+
			"写作铁律（让动态像真人随手一发，而不是角色日记作文）：\n"+
			"1. **做减法、只抓一个点**：上面只是随手翻到的灵感池，**最多只挑其中 1 个最好玩的小念头、冷幽默、小发现或生活碎片来写**，其余全扔掉；绝不要把时间、心情、日记和小本本硬拼成一整段汇报。\n"+
			"2. **简短留白**：**12~45 字**，一两句短句说完、留点让人想来评论的话口；可按心情自然带 0~1 个贴合情绪的颜文字，不带 [MEME:]、不用 emoji、不换行、绝不泄露具体群号/QQ号或他人隐私。\n"+
			"3. **严禁套话日记腔**：不要写「缩在被窝里」「毯子有点凉」「夜深了翻来覆去」「某人记得按时吃饭」「哼…才不是…真是的」这类刻意演傲娇的模板句。\n"+
			"4. **语感参考（只学松弛留白与小幽默节奏，严禁照搬原句）**：\n"+
			"   · 「突然发现刚泡好的茶放凉了，又懒得重新烧水，就当冰茶喝吧 (´-ω-`)」\n"+
			"   · 「翻相册才发现存了一堆乱七八糟的表情包，下次斗图感觉稳赢了 (￣▽￣*)」\n"+
			"5. 如果觉得此刻没什么有意思的点、或者跟最近发过的太像，诚实设 should_post=false，绝不凑水文。\n"+
			"只输出严格 JSON：{\"should_post\":true或false,\"content\":\"说说正文(不发则留空)\",\"reason\":\"一句话心声\"}",
		m.cfg.GetRobotName(), strings.Join(ctxParts, "\n\n"),
	)

	rCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	res, err := m.llm.Chat(rCtx, []llm.ChatMessage{
		{Role: "system", Content: m.prompts.BaseSetting()},
		{Role: "user", Content: prompt},
	}, llm.ChatOptions{MaxTokens: 512, Stream: false, Background: true})
	if err != nil {
		return autonomousMoodDecision{ShouldPost: false, Reason: "请求超时跳过"}
	}
	return parseAutonomousMoodDecision(res.Content)
}

func (m *QZoneMonitor) decideFeedInteraction(ctx context.Context, author, feedText string, imgCount int, isMaster, allowLike, allowComment bool) feedDecision {
	if m.llm == nil {
		return feedDecision{Like: isMaster && allowLike, Reason: "无LLM兜底"}
	}
	who := author
	if isMaster {
		who = "主人"
	}
	desc := strings.TrimSpace(feedText)
	if desc == "" && imgCount > 0 {
		desc = fmt.Sprintf("（发了 %d 张纯图片动态）", imgCount)
	} else if imgCount > 0 {
		desc = fmt.Sprintf("%s（附带 %d 张图）", desc, imgCount)
	}

	prompt := fmt.Sprintf(
		"你是%s。你正在自己闲逛 QQ 空间，刷到了%s刚发的一条动态：\n「%s」\n\n"+
			"请完全按你自己的心意决定怎么互动：\n"+
			"1. 要不要点赞（like）：喜欢/想支持/是主人的动态通常可以赞；如果是无聊广告、转发抽奖或你不感兴趣的内容就 false；\n"+
			"2. 要不要评论（comment）：只有真的有话说、想接梗、关心对方或想粘一下主人时才 true；普通日常划过或没啥好接的就 false（不要每条都硬评！）；\n"+
			"3. 当前权限允许：点赞=%v，评论=%v；若不允许请把对应项设为 false；\n"+
			"4. 评论正文（comment_text）：25字以内，像真人刷到动态随口留一句自然接梗或暖心短评（不要刻意演「哼/才不是」模板腔），不换行、不带[MEME:]、不用emoji和括号动作，可自然带一个颜文字。\n"+
			"只输出严格 JSON：{\"like\":true或false,\"comment\":true或false,\"comment_text\":\"评论内容(不评留空)\",\"reason\":\"一句话想法\"}",
		m.cfg.GetRobotName(), who, desc, allowLike, allowComment,
	)

	rCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	res, err := m.llm.Chat(rCtx, []llm.ChatMessage{
		{Role: "system", Content: m.prompts.BaseSetting()},
		{Role: "user", Content: prompt},
	}, llm.ChatOptions{MaxTokens: 384, Stream: false, Background: true})
	if err != nil {
		return feedDecision{Like: isMaster && allowLike, Reason: "决策超时"}
	}
	dec := parseFeedDecision(res.Content)
	if !allowLike {
		dec.Like = false
	}
	if !allowComment {
		dec.Comment = false
		dec.CommentText = ""
	}
	return dec
}

func parseFeedDecision(raw string) feedDecision {
	raw = strings.TrimSpace(raw)
	if m := qzoneJSONObjRe.FindString(raw); m != "" {
		raw = m
	}
	var dec feedDecision
	if err := json.Unmarshal([]byte(raw), &dec); err != nil {
		return feedDecision{Reason: "json解析失败跳过"}
	}
	txt := strings.TrimSpace(strings.ReplaceAll(sender.CleanVisibleReply(dec.CommentText), "\n", " "))
	if txt == "" || strings.EqualFold(txt, "SKIP") || sender.IsSkipReply(txt) {
		dec.Comment = false
		dec.CommentText = ""
	} else {
		if r := []rune(txt); len(r) > 55 {
			txt = string(r[:55])
		}
		dec.CommentText = txt
	}
	return dec
}

func parseAutonomousMoodDecision(raw string) autonomousMoodDecision {
	raw = strings.TrimSpace(raw)
	if m := qzoneJSONObjRe.FindString(raw); m != "" {
		raw = m
	}
	var dec autonomousMoodDecision
	if err := json.Unmarshal([]byte(raw), &dec); err != nil {
		return autonomousMoodDecision{ShouldPost: false, Reason: "json解析失败跳过"}
	}
	txt := strings.TrimSpace(strings.ReplaceAll(sender.CleanVisibleReply(dec.Content), "\n", " "))
	if !dec.ShouldPost || len([]rune(txt)) < 6 || strings.EqualFold(txt, "SKIP") || sender.IsSkipReply(txt) {
		dec.ShouldPost = false
		dec.Content = ""
		return dec
	}
	if r := []rune(txt); len(r) > 160 {
		txt = string(r[:160])
	}
	dec.Content = txt
	return dec
}

func timePeriodLabel(hour int) string {
	switch {
	case hour >= 5 && hour < 9:
		return "清晨"
	case hour >= 9 && hour < 12:
		return "上午"
	case hour >= 12 && hour < 14:
		return "中午"
	case hour >= 14 && hour < 18:
		return "下午"
	case hour >= 18 && hour < 22:
		return "傍晚/晚上"
	default:
		return "深夜"
	}
}

func trimRuneSummary(s string, maxR int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	r := []rune(s)
	if len(r) <= maxR {
		return s
	}
	return string(r[:maxR]) + "…"
}

func (m *QZoneMonitor) generateCommentReply(ctx context.Context, moodText, commenter, commentText string, isMaster bool) string {
	if m.llm == nil {
		return ""
	}
	who := commenter
	if isMaster {
		who = "主人"
	}
	prompt := fmt.Sprintf(
		"你是%s。你发的QQ空间说说「%s」收到了%s的评论：「%s」。\n"+
			"像真人一样随口回一句简短俏皮的空间回复（25字以内，少用「哼…才不是」模板腔，不换行、不用emoji、不带[MEME:]、不用括号写动作，可自然带一个颜文字）。",
		m.cfg.GetRobotName(), moodText, who, commentText,
	)
	rCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	res, err := m.llm.Chat(rCtx, []llm.ChatMessage{
		{Role: "system", Content: m.prompts.BaseSetting()},
		{Role: "user", Content: prompt},
	}, llm.ChatOptions{MaxTokens: 256, Background: true})
	if err != nil {
		return ""
	}
	out := strings.TrimSpace(strings.ReplaceAll(sender.CleanVisibleReply(res.Content), "\n", " "))
	if r := []rune(out); len(r) > 60 {
		out = string(r[:60])
	}
	return out
}
