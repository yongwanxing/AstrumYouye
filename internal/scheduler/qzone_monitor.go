package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/gateway"
	"AstrumYouye/internal/llm"
	"AstrumYouye/internal/prompts"
	"AstrumYouye/internal/sender"
	"AstrumYouye/internal/tools"
)

type qzoneState struct {
	Initialized  bool     `json:"initialized"`
	SeenComments []string `json:"seen_comments"`
	SeenFeeds    []string `json:"seen_feeds"`
	LastPollAt   string   `json:"last_poll_at"`
}

// QZoneMonitor 后台 QQ 空间社交互动守护：
// 1. 首次启动静默记录现有旧动态/旧评论基线，绝不考古刷屏；
// 2. 自动回复自己说说下的新评论（区分主人与普通好友语气）；
// 3. 自动浏览好友新动态：主人动态必赞+暖心互动，普通好友动态适量点赞/偶尔评论（每轮限额防风控）。
type QZoneMonitor struct {
	cfg           *config.Config
	llm           *llm.Client
	prompts       *prompts.Manager
	gw            *gateway.OneBotGateway
	statePath     string
	testGroup     int64
	isBlacklisted func(int64) bool
}

func NewQZoneMonitor(
	cfg *config.Config,
	llmClient *llm.Client,
	promptMgr *prompts.Manager,
	gw *gateway.OneBotGateway,
	dataDir string,
	testGroup int64,
	isBlacklisted func(int64) bool,
) *QZoneMonitor {
	return &QZoneMonitor{
		cfg:           cfg,
		llm:           llmClient,
		prompts:       promptMgr,
		gw:            gw,
		statePath:     filepath.Join(dataDir, "qzone_state.json"),
		testGroup:     testGroup,
		isBlacklisted: isBlacklisted,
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
		log.Printf("[QZoneMonitor] 灰度测试模式已静默跳过空间后台互动")
		return
	}
	if !m.cfg.QZoneMonitor.Enabled {
		return
	}
	log.Printf("[QZoneMonitor] QQ 空间后台社交互动已启动 (自动回评=%v 好友点赞=%v 好友评论=%v)",
		m.cfg.QZoneMonitor.AutoReplyComments, m.cfg.QZoneMonitor.AutoLikeFriends, m.cfg.QZoneMonitor.AutoCommentFriends)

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
		if m.gw != nil && m.gw.IsConnected() && m.cfg.QZoneMonitor.Enabled {
			m.pollOnce(ctx)
		}
		baseSec := m.cfg.QZoneMonitor.PollInterval
		if baseSec < 60 {
			baseSec = 240
		}
		jitter := rand.Intn(60) - 30
		wait := time.Duration(baseSec+jitter) * time.Second
		if wait < 60*time.Second {
			wait = 60 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (m *QZoneMonitor) pollOnce(ctx context.Context) {
	st := m.loadState()
	seenCmt := make(map[string]bool, len(st.SeenComments))
	for _, k := range st.SeenComments {
		seenCmt[k] = true
	}
	seenFeed := make(map[string]bool, len(st.SeenFeeds))
	for _, k := range st.SeenFeeds {
		seenFeed[k] = true
	}

	selfQQ := strconv.FormatInt(m.cfg.Connection.QQ, 10)
	masterQQ := strconv.FormatInt(m.cfg.Target.QQ, 10)

	// 1. 拉取自己最近说说与评论
	moods, err := tools.QZoneListMyMoods(ctx, m.gw, m.cfg, 8)
	if err != nil {
		log.Printf("[QZoneMonitor] 拉取自己说说失败: %v", err)
	}
	// 2. 拉取好友动态
	feeds, ferr := tools.QZoneListFriendFeeds(ctx, m.gw, m.cfg, 12)
	if ferr != nil {
		log.Printf("[QZoneMonitor] 拉取好友动态失败: %v", ferr)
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
		st.Initialized = true
		m.saveState(st)
		log.Printf("[QZoneMonitor] 首次基线记录完成（已有评论 %d 条，动态 %d 条），下轮开始监听新互动", len(st.SeenComments), len(st.SeenFeeds))
		return
	}

	// 处理自己说说的新评论
	if m.cfg.QZoneMonitor.AutoReplyComments {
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

	// 处理好友新动态
	interacted := 0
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
		isMaster := f.OpUin == masterQQ
		if !isMaster && interacted >= 2 {
			continue
		}
		name := f.Remark
		if name == "" {
			name = f.Nickname
		}
		if m.cfg.QZoneMonitor.AutoLikeFriends && (isMaster || rand.Float64() < 0.75) {
			if err := tools.QZoneLikeMood(ctx, m.gw, m.cfg, f.OpUin, f.Key); err == nil {
				log.Printf("[QZoneMonitor] 已点赞好友动态: %s(%s)", name, f.OpUin)
				interacted++
			}
		}
		if m.cfg.QZoneMonitor.AutoCommentFriends && strings.TrimSpace(f.Content) != "" && (isMaster || rand.Float64() < 0.35) {
			cmt := m.generateFeedComment(ctx, name, f.Content, isMaster)
			if cmt != "" {
				if err := tools.QZoneCommentMood(ctx, m.gw, m.cfg, f.OpUin, f.Key, cmt); err == nil {
					log.Printf("[QZoneMonitor] 已评论好友动态 %s(%s): %s", name, f.OpUin, cmt)
				}
			}
		}
	}

	m.saveState(st)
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
		"你是%s（害羞傲娇又温柔的哥特魅魔少女）。你发的QQ空间说说「%s」收到了%s的评论：「%s」。\n"+
			"请用你的口吻写一句简短自然的空间回复（30字以内，不换行，不带[MEME:]，不要用括号写动作，可以自然带一个颜文字）。",
		m.cfg.RobotName, moodText, who, commentText,
	)
	rCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	res, err := m.llm.Chat(rCtx, []llm.ChatMessage{
		{Role: "system", Content: m.prompts.BaseSetting()},
		{Role: "user", Content: prompt},
	}, llm.ChatOptions{MaxTokens: 120})
	if err != nil {
		return ""
	}
	out := strings.TrimSpace(strings.ReplaceAll(sender.CleanVisibleReply(res.Content), "\n", " "))
	if r := []rune(out); len(r) > 60 {
		out = string(r[:60])
	}
	return out
}

func (m *QZoneMonitor) generateFeedComment(ctx context.Context, author, feedText string, isMaster bool) string {
	if m.llm == nil {
		return ""
	}
	who := author
	if isMaster {
		who = "主人"
	}
	prompt := fmt.Sprintf(
		"你是%s（害羞傲娇又温柔的哥特魅魔少女）。你在QQ空间刷到了%s刚发的动态：「%s」。\n"+
			"请写一句简短、真诚又贴合你人设的空间留言（25字以内，不换行，不带[MEME:]，如果觉得不适合评论就只输出 SKIP）。",
		m.cfg.RobotName, who, feedText,
	)
	rCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	res, err := m.llm.Chat(rCtx, []llm.ChatMessage{
		{Role: "system", Content: m.prompts.BaseSetting()},
		{Role: "user", Content: prompt},
	}, llm.ChatOptions{MaxTokens: 100})
	if err != nil {
		return ""
	}
	out := strings.TrimSpace(strings.ReplaceAll(sender.CleanVisibleReply(res.Content), "\n", " "))
	if out == "" || strings.EqualFold(out, "SKIP") || sender.IsSkipReply(out) {
		return ""
	}
	if r := []rune(out); len(r) > 50 {
		out = string(r[:50])
	}
	return out
}
