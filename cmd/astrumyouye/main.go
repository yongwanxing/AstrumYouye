package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"AstrumYouye/internal/config"
	chatctx "AstrumYouye/internal/context"
	"AstrumYouye/internal/embed"
	"AstrumYouye/internal/gateway"
	"AstrumYouye/internal/jargon"
	"AstrumYouye/internal/llm"
	"AstrumYouye/internal/logger"
	"AstrumYouye/internal/maid"
	"AstrumYouye/internal/mcp"
	"AstrumYouye/internal/media"
	"AstrumYouye/internal/memory"
	"AstrumYouye/internal/pipeline"
	"AstrumYouye/internal/poster"
	"AstrumYouye/internal/prompts"
	"AstrumYouye/internal/scheduler"
	"AstrumYouye/internal/sender"
	"AstrumYouye/internal/sticker"
	"AstrumYouye/internal/tools"
	"AstrumYouye/internal/webui"
)

func resolveDefaultPath(localPath, parentPath string) string {
	if _, err := os.Stat(localPath); err == nil {
		return localPath
	}
	if _, err := os.Stat(parentPath); err == nil {
		return parentPath
	}
	return localPath
}

func main() {
	cfgPath := flag.String("config", resolveDefaultPath("configs/config.yaml", "../configs/config.yaml"), "path to config.yaml")
	dbPath := flag.String("db-path", resolveDefaultPath("data/youye.db", "../data/youye.db"), "SQLite memory database path")
	embedBin := flag.String("embed-bin", resolveDefaultPath("models/youye_embed_int8.bin", "../models/youye_embed_int8.bin"), "optional local INT8 BERT embedding weights")
	testGroup := flag.Int64("test-group", 0, "optional single group_id grayscale filter (safe testing)")
	webuiAddr := flag.String("webui-addr", "127.0.0.1:8778", "WebUI listen address (default 127.0.0.1:8778, localhost only; 'off' to disable)")
	noNapCat := flag.Bool("no-napcat", false, "run WebUI and sandbox only without connecting to NapCat")
	dryRun := flag.Bool("dry-run", false, "validate config and exit without connecting")
	flag.Parse()

	logBroadcaster := webui.NewLogBroadcaster(1000)
	log.SetOutput(io.MultiWriter(os.Stderr, logBroadcaster))

	absCfgPath, _ := filepath.Abs(*cfgPath)
	configDir := filepath.Dir(absCfgPath)
	projectRoot := filepath.Dir(configDir)
	dataDir := filepath.Join(projectRoot, "data")
	tasksDir := filepath.Join(projectRoot, "tasks", "dsh")
	historyFile := filepath.Join(dataDir, "chat_history.json")

	var logMgr *logger.Manager
	if !*dryRun {
		if lm, lerr := logger.Setup(projectRoot, func(line string) {
			_, _ = logBroadcaster.Write([]byte(line + "\n"))
		}); lerr == nil {
			logMgr = lm
			logMgr.InstallStdLog()
			defer logMgr.Close()
		}
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("[AstrumYouye] 加载配置失败: %v", err)
	}
	if *testGroup > 0 {
		cfg.Target.Groups = []int64{*testGroup}
		log.Printf("[AstrumYouye] 灰度测试模式已开启：仅监听群 %d", *testGroup)
	}

	// 初始化纯本地低内存 Embedding（有 INT8 权重则惰性加载+120s 空闲自动卸载，无则零内存中文 N-gram 兜底）
	absEmbedBin, _ := filepath.Abs(*embedBin)
	var embedder embed.Embedder
	if _, err := os.Stat(absEmbedBin); err == nil {
		if b, err := embed.NewBERTInt8Embedder(absEmbedBin, "", 120*time.Second); err == nil {
			embedder = b
		} else {
			log.Printf("[Embed] 加载本地 INT8 权重失败，降级为零内存 N-gram: %v", err)
		}
	}
	if embedder == nil {
		embedder = embed.NewHashedNgramEmbedder(256)
	}

	primary, backup := cfg.PrimaryAndBackupRoutes()
	log.Printf(
		"[AstrumYouye] 启动配置就绪 | Bot=%s | 主线=%s (vision=%v audio=%v video=%v) | 备线=%s (vision=%v audio=%v video=%v) | Embed=%s | 防抖=%.1fs/%.1fs | WebUI=%s",
		cfg.RobotName,
		primary.Model, primary.Capabilities.NativeVision, primary.Capabilities.NativeAudio, primary.Capabilities.NativeVideo,
		backup.Model, backup.Capabilities.NativeVision, backup.Capabilities.NativeAudio, backup.Capabilities.NativeVideo,
		embedder.Name(),
		cfg.Timing.ForceReplyDebounceSeconds, cfg.Timing.DebounceTime,
		*webuiAddr,
	)
	if *dryRun {
		fmt.Println("AstrumYouye config OK")
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	absDBPath, _ := filepath.Abs(*dbPath)
	memStore, err := memory.Open(absDBPath, embedder, cfg.RobotName, cfg.MasterName)
	if err != nil {
		log.Fatalf("[AstrumYouye] 打开 SQLite 记忆库失败: %v", err)
	}
	defer memStore.Close()
	ms := memStore.Stats()
	// 启动时若发现旧版只读 jargon.db 且当前黑话库缺少上下文切片，安全无损回填一次
	legacyJargonDB := filepath.Join(filepath.Dir(projectRoot), "Yuki-Chan-Bot", "data", "jargon.db")
	if filled := memStore.BackfillJargonEvidenceFromLegacy(legacyJargonDB); filled > 0 {
		log.Printf("[Memory] 已从旧版 jargon.db 无损回填 %d 条黑话真实对话上下文证据", filled)
	}
	// 启动时一次性无损回填旧版 user_profiles.json 中的群友自设/人设参考图元数据（落盘哨兵标记防误删复活）
	legacyProfilesJSON := filepath.Join(filepath.Dir(projectRoot), "Yuki-Chan-Bot", "data", "user_profiles.json")
	if filled := memStore.BackfillPersonaImagesFromLegacy(projectRoot, legacyProfilesJSON); filled > 0 {
		log.Printf("[Memory] 已从旧版 user_profiles.json 无损回填 %d 张群友自设/人设参考图", filled)
	}
	log.Printf("[Memory] SQLite 已就绪 (%s) | 日记=%d 表情=%d 画像=%d 黑话=%d 历史消息=%d",
		absDBPath, ms.Diaries, ms.Stickers, ms.Profiles, ms.Jargon, ms.Messages)

	cfg.LoadChatProfiles(filepath.Join(dataDir, "chat_models.json"))
	promptMgr := prompts.NewManager(cfg, configDir, dataDir)
	stickerMgr := sticker.NewManager(memStore, projectRoot)
	stickerMgr.SetCooldown(25 * time.Second)
	imageStore := tools.NewImageIndexStore(projectRoot)
	media.SetReceivedFilesDir(projectRoot)
	visionAnalyzer := media.NewVisionFallbackAnalyzer(cfg)
	mediaRouter := media.NewRouter(cfg.Model.NativeVisionMaxImages, cfg.Model.NativeVisionHistoryTurns, visionAnalyzer)
	llmClient := llm.NewClient(cfg)
	jargonMiner := jargon.NewMiner(cfg, llmClient, memStore)
	mcpMgr := mcp.NewManager(cfg.MCPServers)
	defer mcpMgr.Close()
	assembler := chatctx.NewAssembler(chatctx.DefaultHistoryTokenBudget, chatctx.DefaultHistoryLowWatermark)
	decision := pipeline.NewDecisionEngine(cfg)
	replyWatch := pipeline.NewReplyWatch()
	bareCall := pipeline.NewBareCallListener(60 * time.Second)
	echoDet := pipeline.NewGroupEchoDetector(
		cfg.ReplyStyle.EchoMinHumans,
		time.Duration(cfg.ReplyStyle.EchoWindowSec)*time.Second,
		time.Duration(cfg.ReplyStyle.EchoGroupCD)*time.Second,
		time.Duration(cfg.ReplyStyle.EchoPhraseCD)*time.Second,
	)

	var blMu sync.RWMutex
	userBlacklist := config.LoadUserBlacklist(configDir)
	isBlacklisted := func(uid int64) bool {
		blMu.RLock()
		defer blMu.RUnlock()
		return userBlacklist[uid]
	}
	reloadBlacklist := func() {
		next := config.LoadUserBlacklist(configDir)
		blMu.Lock()
		userBlacklist = next
		blMu.Unlock()
		log.Printf("[Blacklist] 已热重载黑名单 (%d 人)", len(next))
	}
	maidClient := maid.NewHarnessClient(tasksDir)
	snapshots := webui.NewSnapshotStore(60)

	reg := tools.NewRegistry()
	registerCoreTools(reg, cfg, llmClient, maidClient, memStore, *noNapCat)
	tools.RegisterWebTools(reg, cfg)

	// 定时半衰群活跃度（每 10 分钟执行一次，1:1 复刻 Python brain.py decay_heartbeat）
	go func() {
		ticker := time.NewTicker(10 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				decision.DecayAllActivities()
			}
		}
	}()

	// 严格对齐 Python utils/diary_scope.py 的会话隔离矩阵：
	// - 群聊：仅允许读本群 group:<chatID>，绝不串隔壁群或主人私密档案；
	// - 主人私聊 / 控制台主人沙盒：仅允许读 private:<MasterQQ> + shared + default（绝不串隔壁群日记，除非 config.yaml 显式开启 diary.shared_scope）；
	// - 普通私聊：仅允许读 private:<chatID>。
	resolveDiaryScopes := func(chatID, mode string) (scopes []string, allowAll bool) {
		switch mode {
		case "master_private":
			if cfg.GetDiaryConfig().SharedScope {
				return nil, true
			}
			masterScope := "private:" + strconv.FormatInt(cfg.GetMasterQQ(), 10)
			scopes = []string{masterScope, "shared", "default"}
			if !strings.HasPrefix(chatID, "webui_sandbox") && chatID != "" && "private:"+chatID != masterScope {
				scopes = append(scopes, "private:"+chatID)
			}
			return scopes, false
		case "private":
			return []string{"private:" + chatID}, false
		default:
			return []string{"group:" + chatID}, false
		}
	}

	var sched *scheduler.Engine

	buildDynamicContext := func(chatID, mode, queryText string, speakerIDs []string, _ bool, icePrompt, echoHint string) chatctx.DynamicContext {
		scope := "group:" + chatID
		if mode != "group" {
			scope = "private:" + chatID
		}
		var diaryTexts []string
		if cfg.GetRAGConfig().Enabled {
			var hits []memory.DiaryRecord
			if strings.TrimSpace(queryText) != "" {
				allowedScopes, allowAll := resolveDiaryScopes(chatID, mode)
				if h, err := memStore.SearchDiaries(allowedScopes, queryText, 5, allowAll); err == nil {
					hits = h
				}
			}
			// 跨轮回忆缓存：把最近 2 轮各自的 top-1 日记去重回带，防止换代词（「刚才那个」「那后来呢」）丢记忆
			hits = memStore.MergeRecentRecall(chatID, hits, 5)
			for _, h := range hits {
				line := h.Content
				if h.SummaryTime != "" {
					line = "[" + h.SummaryTime + "] " + line
				}
				diaryTexts = append(diaryTexts, line)
			}
		}
		profilesTxt := memStore.FormatProfilesForSpeakers(chatID, speakerIDs, 5)
		var jargonHint string
		if mode == "group" && strings.TrimSpace(queryText) != "" {
			jargonHint = memStore.MatchJargonHint(chatID, queryText, 3, 600)
		}
		nb := memStore.GetNotebook(scope)
		if nb == "" {
			nb = memStore.GetNotebook("global")
		}
		var lifeState string
		// 仅在群聊冷场主动破冰时附带当前小日子状态作为氛围底色；日常连续对话绝不每轮塞入，避免模型反复念台词复读。
		if icePrompt != "" && cfg.GetCompanionConfig().DailyLifeStateEnabled {
			lifeState = memStore.LatestDailyLifeState(time.Now())
		}
		var masterStatus string
		if mode == "master_private" && sched != nil {
			masterStatus = sched.LatestMasterStatusBrief(15 * time.Minute)
		}
		return chatctx.DynamicContext{
			Notebook:       nb,
			LifeState:      lifeState,
			MasterStatus:   masterStatus,
			IceBreakPrompt: icePrompt,
			Profiles:       profilesTxt,
			Diaries:        diaryTexts,
			JargonHint:     jargonHint,
			EchoHint:       echoHint,
		}
	}

	mimeFromPath := func(p string) string {
		switch strings.ToLower(filepath.Ext(p)) {
		case ".png":
			return "image/png"
		case ".webp":
			return "image/webp"
		case ".gif":
			return "image/gif"
		default:
			return "image/jpeg"
		}
	}

	// formatBatchLines 合并同一发言人连续消息（去除多余外层 XML），并把每条消息自身的图片索引与引用/转发展开就地归属给对应发言人。
	formatBatchLines := func(batch []pipeline.IncomingMessage, perMsgSuffix []string) string {
		var lines []string
		var prevUID int64
		for i, m := range batch {
			text := m.Content
			if m.UserID > 0 && m.UserID == prevUID && len(lines) > 0 {
				if body, ok := pipeline.ExtractSafeMessageBody(text); ok {
					text = body
				}
			}
			if i < len(perMsgSuffix) && strings.TrimSpace(perMsgSuffix[i]) != "" {
				text += " " + strings.TrimSpace(perMsgSuffix[i])
			}
			lines = append(lines, text)
			prevUID = m.UserID
		}
		return strings.Join(lines, "\n")
	}

	var gw *gateway.OneBotGateway
	var outSender *sender.OutboundSender
	var queue *pipeline.DebounceQueue

	queue = pipeline.NewDebounceQueue(
		time.Duration(cfg.Timing.DebounceTime*float64(time.Second)),
		time.Duration(cfg.Timing.ForceReplyDebounceSeconds*float64(time.Second)),
		func(runCtx context.Context, chatID, mode string, batch []pipeline.IncomingMessage, forceReply, iceBreak bool) {
			// 1:1 对齐 Python session_pipeline：每个批次仅提升 1 次活跃度，避免热闹群单批拉爆活跃度
			decision.BoostActivity(chatID, 1)
			var rawTexts []string
			var speakerIDs []string
			isMaster := false
			batchHasNonMaster := false
			var primaryUserID int64
			var calledUserID int64
			var batchUserIDs []int64
			seenBatchUID := map[int64]bool{}
			for _, m := range batch {
				rawTexts = append(rawTexts, m.RawText)
				if m.UserID > 0 {
					speakerIDs = append(speakerIDs, strconv.FormatInt(m.UserID, 10))
					if !seenBatchUID[m.UserID] {
						seenBatchUID[m.UserID] = true
						batchUserIDs = append(batchUserIDs, m.UserID)
					}
					primaryUserID = m.UserID
					if m.Called {
						calledUserID = m.UserID
					}
				}
				if m.IsMaster {
					isMaster = true
				} else {
					batchHasNonMaster = true
				}
				if m.Called {
					forceReply = true
				}
			}
			// 多人合并消息时优先归属明确呼唤幽夜的成员，避免被窗口内后续无关插话抢走主发言人归属
			if calledUserID > 0 {
				primaryUserID = calledUserID
			}
			plainBatch := strings.Join(rawTexts, " ")
			// 1:1 复刻 Python：按发言人隔离判定，绝不因另一群友叫其他 bot 而连坐静默主人
			otherBotMentioned := mode == "group" && !forceReply && !iceBreak && pipeline.IsBatchOnlyOtherBot(cfg, chatID, batch)

			// 复读队形检测前置到决策前：命中队形时抬高 ragInterest 到 0.85 助推自然跟风（与原版对齐）
			turnReplyStyle := cfg.GetReplyStyleConfig()
			turnRAG := cfg.GetRAGConfig()
			turnModel := cfg.GetModelConfig()
			turnTiming := cfg.GetTimingConfig()
			var echoHint string
			if mode == "group" && !iceBreak && turnReplyStyle.EchoEnabled {
				if phrase := echoDet.ObserveBatch(chatID, batch, time.Now()); phrase != "" {
					echoHint = fmt.Sprintf("【群聊队形】群友正在复读「%s」，可自然跟一句短复读（复读时不带表情包）。", phrase)
					log.Printf("[GroupEcho] [%s] 检测到群聊复读队形: 「%s」", chatID, phrase)
				}
			}

			ragInterest := 0.0
			if mode == "group" && !forceReply && !iceBreak && !otherBotMentioned && turnRAG.Enabled && strings.TrimSpace(plainBatch) != "" {
				ragInterest = memStore.ComputeTopicInterest("group:"+chatID, plainBatch)
			}
			if echoHint != "" && ragInterest < 0.85 {
				ragInterest = 0.85
			}
			nowStr := time.Now().Format("2006年01月02日15:04")

			gid, _ := strconv.ParseInt(chatID, 10, 64)
			if mode != "group" {
				gid = 0
			}

			// 静默提取本批入站图片与引用/转发信息（0 LLM Token）：保留本地路径进 chat_history.attachments_json，
			// 让后续 4 轮内幽夜再开口时能直接原生“亲眼看见”旁听期间群里发过的图！
			collectSilentBatch := func() (string, []chatctx.ImageAttachment, []string) {
				if iceBreak || len(batch) == 0 {
					return "", nil, nil
				}
				perSuffix := make([]string, len(batch))
				var atts []chatctx.ImageAttachment
				var tags []string
				for idx, m := range batch {
					hasRich := strings.Contains(string(m.RawSegments), `"image"`) ||
						strings.Contains(string(m.RawSegments), `"file"`) ||
						strings.Contains(string(m.RawSegments), `"reply"`) ||
						strings.Contains(string(m.RawSegments), `"forward"`) ||
						strings.Contains(m.RawText, "[CQ:image") ||
						strings.Contains(m.RawText, "[CQ:file") ||
						strings.Contains(m.RawText, "[CQ:reply") ||
						strings.Contains(m.RawText, "[CQ:forward")
					if !hasRich {
						continue
					}
					b := media.ExtractInboundBundleLight(runCtx, gw, gid, m.RawText, m.RawSegments, 4, turnModel.NativeMediaMaxMB)
					var sfx []string
					if b.ExtraNote != "" {
						sfx = append(sfx, b.ExtraNote)
					}
					var msgTags []string
					for _, im := range b.Images {
						if tag, absPath := imageStore.SaveWithSource(chatID, im.Data, im.Mime, "群聊旁听图"); tag != "" {
							code := strings.TrimSuffix(strings.TrimPrefix(tag, "[img:"), "]")
							tags = append(tags, tag)
							msgTags = append(msgTags, tag)
							atts = append(atts, chatctx.ImageAttachment{
								Index:  code,
								Path:   absPath,
								IsMeme: im.IsMeme,
								Hash:   im.Hash,
							})
						}
					}
					if len(msgTags) > 0 {
						sfx = append(sfx, "（图片索引："+strings.Join(msgTags, " ")+"）")
					}
					perSuffix[idx] = strings.Join(sfx, " ")
				}
				return formatBatchLines(batch, perSuffix), atts, tags
			}

			res := decision.Decide(chatID, mode, batch, forceReply, iceBreak, otherBotMentioned, ragInterest)
			if !res.ShouldReply {
				log.Printf("[Decision] [%s] 跳过发言 | reason=%s 精力=%.1f 激素=%.1f 欲=%.1f%% 生物钟=%.2f 活跃=%.2f",
					chatID, res.Reason, res.Energy, res.Hormone, res.DesirePct, res.BioWeight, res.Activity)
				// 架构关键：跳过发言 ≠ 失忆！静默把本批群聊内容与图片附件记入 chat_history，后续 4 轮内直接原生可见
				if !iceBreak && len(batch) > 0 {
					obsText, obsAtts, obsTags := collectSilentBatch()
					if obsText != "" {
						_ = memStore.AppendHistory(chatID, chatctx.HistoryEntry{
							Role: "user", Content: obsText, Time: nowStr, ImageAttachments: obsAtts,
						})
						log.Printf("[Context] [%s] 已静默记录旁听上下文 (%d 条, imgs=%v)", chatID, len(batch), obsTags)
					}
				}
				return
			}
			log.Printf("[Decision] [%s] 放行回复 | reason=%s 精力=%.1f 激素=%.1f 欲=%.1f%% 生物钟=%.2f 活跃=%.2f force=%v ice=%v",
				chatID, res.Reason, res.Energy, res.Hormone, res.DesirePct, res.BioWeight, res.Activity, forceReply, iceBreak)

			// 逐条解析本轮全模态入站媒体（引用 + 合并转发自动展开 + 图片[img:XXX]就地归属 + 音视频 + 文本文件）
			var curImages []media.ImageItem
			var curAtts []chatctx.ImageAttachment
			var allImgTags []string
			perMsgSuffix := make([]string, len(batch))
			if !iceBreak {
				activeRoute := llmClient.ActiveRouteForChat(chatID)
				turnQuestion := strings.TrimSpace(plainBatch)
				seenMediaKeys := map[string]bool{}
				for idx, m := range batch {
					bundle := media.ExtractInboundBundle(runCtx, gw, gid, m.RawText, m.RawSegments, 4, turnModel.NativeMediaMaxMB)
					var sfx []string
					if bundle.ExtraNote != "" {
						sfx = append(sfx, bundle.ExtraNote)
					}
					var msgTags []string
					for i := range bundle.Images {
						if tag, absPath := imageStore.Save(chatID, bundle.Images[i].Data, bundle.Images[i].Mime); tag != "" {
							code := strings.TrimSuffix(strings.TrimPrefix(tag, "[img:"), "]")
							bundle.Images[i].Index = code
							msgTags = append(msgTags, tag)
							allImgTags = append(allImgTags, tag)
							curAtts = append(curAtts, chatctx.ImageAttachment{
								Index:  code,
								Path:   absPath,
								IsMeme: bundle.Images[i].IsMeme,
								Hash:   bundle.Images[i].Hash,
							})
						}
					}
					if len(msgTags) > 0 {
						sfx = append(sfx, "（图片索引："+strings.Join(msgTags, " ")+"，画图/发说说可直接引用）")
					}
					curImages = append(curImages, bundle.Images...)
					for _, med := range bundle.Media {
						dedupKey := med.Kind + ":" + med.Path
						if med.Path == "" {
							dedupKey = fmt.Sprintf("%s:len=%d:mime=%s", med.Kind, len(med.Data), med.Mime)
						}
						if seenMediaKeys[dedupKey] {
							continue // 同一批内原消息与引用消息指向同一音频/视频，绝不重复转码与二次解读
						}
						seenMediaKeys[dedupKey] = true
						desc, channel, err := visionAnalyzer.AnalyzeMediaWithQuestion(runCtx, med, activeRoute, turnQuestion)
						if err != nil {
							log.Printf("[Media] [%s] %s 解析失败 (model=%s): %v", chatID, med.Kind, activeRoute.Model, err)
							sfx = append(sfx, fmt.Sprintf("[收到%s，解析失败：%v]", med.Kind, err))
						} else if desc != "" {
							label := "视频内容解析"
							if med.Kind == "audio" {
								label = "音频内容精听解析"
							}
							sfx = append(sfx, fmt.Sprintf("【%s（%s）】%s", label, channel, desc))
							log.Printf("[Media] [%s] %s 解析成功 | 渠道=%s model=%s | %s", chatID, med.Kind, channel, activeRoute.Model, desc)
						}
					}
					perMsgSuffix[idx] = strings.Join(sfx, "\n")
				}
			}
			combinedText := formatBatchLines(batch, perMsgSuffix)

			// 拉取远大于 Assembler 锚定窗口上限（MaxMsgs=96）的候选历史池，
			// 杜绝短消息会话在未触达 8000 token 前因 SQLite LIMIT 72 每轮挤掉最老 2 条消息而把跨轮 KV-Cache 打穿成 0！
			histLimit := turnRAG.KeepLastDialogue * 12
			if histLimit < 240 {
				histLimit = 240
			}
			histSnap, _ := memStore.GetHistory(chatID, histLimit)

			var icePrompt string
			ragQuery := plainBatch
			if iceBreak {
				var own []string
				var recentUsers []string
				for _, h := range histSnap {
					if h.Role == "assistant" {
						own = append(own, h.Content)
					} else if h.Role == "user" {
						recentUsers = append(recentUsers, h.Content)
					}
				}
				if ov := promptMgr.IceBreakOverride(); ov != "" {
					icePrompt = ov + "\n\n当前时间：" + time.Now().Format("2006-01-02 15:04")
				} else {
					icePrompt = pipeline.BuildIceBreakInstructions(time.Now(), own)
				}
				// 破冰仅取最近 2 条真实用户短文本检索回忆，绝不拼接 assistant/tool 噪音
				if len(recentUsers) > 2 {
					recentUsers = recentUsers[len(recentUsers)-2:]
				}
				ragQuery = strings.Join(recentUsers, " ")
			}

			staticSys := promptMgr.BuildStaticSystem(chatID, mode)
			dyn := buildDynamicContext(chatID, mode, ragQuery, speakerIDs, isMaster, icePrompt, echoHint)
			log.Printf("[RAG] [%s] 召回日记=%d 画像=%v 黑话=%v 复读提示=%v",
				chatID, len(dyn.Diaries), dyn.Profiles != "", dyn.JargonHint != "", echoHint != "")
			msgs, histImageRefs := assembler.BuildMessagesWithAttachments(chatctx.AssembleInput{
				ChatID:       chatID,
				StaticSystem: staticSys,
				History:      histSnap,
				CurrentText:  combinedText,
				CurrentTime:  nowStr,
				IceBreak:     iceBreak,
				ForceReply:   forceReply && mode == "group",
				Dynamic:      dyn,
			})

			// 全模态多轮视觉路由：优先直传本轮新图 + 最多附带最近 2 轮（25 分钟内、最多 3 张）历史近图！
			// 既保证「刚发的图下一轮亲眼可见」，又杜绝老截图长期拖爆 20k token 与首字延迟。
			if len(msgs) > 0 {
				var allTurnMedia []media.TurnMedia
				histTurnCap := turnModel.NativeVisionHistoryTurns
				if histTurnCap <= 0 || histTurnCap > 2 {
					histTurnCap = 2
				}
				startRef := 0
				if len(histImageRefs) > histTurnCap {
					startRef = len(histImageRefs) - histTurnCap
				}
				const maxHistImgs = 3
				const histImgTTL = 25 * time.Minute
				histLoaded := 0
				for _, ref := range histImageRefs[startRef:] {
					if histLoaded >= maxHistImgs {
						break
					}
					var items []media.ImageItem
					for _, att := range ref.Attachments {
						if histLoaded >= maxHistImgs || att.Path == "" {
							break
						}
						info, serr := os.Stat(att.Path)
						if serr != nil || info.IsDir() || time.Since(info.ModTime()) > histImgTTL {
							continue
						}
						rawBytes, rerr := os.ReadFile(att.Path)
						if rerr != nil || len(rawBytes) == 0 {
							continue
						}
						items = append(items, media.ImageItem{
							Index:  att.Index,
							Hash:   att.Hash,
							Data:   rawBytes,
							Mime:   mimeFromPath(att.Path),
							IsMeme: att.IsMeme,
						})
						histLoaded++
					}
					if len(items) > 0 {
						allTurnMedia = append(allTurnMedia, media.TurnMedia{
							MessageIndex: ref.MessageIndex,
							Images:       items,
						})
					}
				}
				if !iceBreak && len(curImages) > 0 {
					allTurnMedia = append(allTurnMedia, media.TurnMedia{
						MessageIndex: len(msgs) - 1,
						Images:       curImages,
					})
				}
				if len(allTurnMedia) > 0 {
					activeRoute := llmClient.ActiveRouteForChat(chatID)
					msgs = mediaRouter.ApplyCapabilities(runCtx, msgs, allTurnMedia, activeRoute.Capabilities)
					log.Printf("[Media] [%s] 已路由多轮图片: 本轮=%d 历史=%d (model=%s native_vision=%v tags=%v)",
						chatID, len(curImages), histLoaded, activeRoute.Model, activeRoute.Capabilities.NativeVision, allImgTags)
				}
			}

			var streamer *llm.FirstSentenceStreamer
			// 非强呼群聊（自由插话）模型可能最终输出 [SKIP] 或偶发把思考链+SKIP吐进正文，
			// 仅在私聊或群聊强呼（forceReply）时开启抢跑流式首句，彻底杜绝首句思考链抢跑社死。
			if turnTiming.SentenceSplitEnabled && echoHint == "" && (mode != "group" || forceReply) {
				streamer = llm.NewFirstSentenceStreamer(func(sCtx context.Context, first string) error {
					if mode == "group" && !memStore.IsGroupActive(chatID) {
						return context.Canceled
					}
					log.Printf("[StreamReply] [%s] 边生成边开口: %s", chatID, first)
					return gw.SendText(sCtx, chatID, mode, first)
				})
			}

			midTurnDrain := func() string {
				if iceBreak || queue == nil {
					return ""
				}
				extraMsgs := queue.DrainMidTurn(chatID)
				if len(extraMsgs) == 0 {
					return ""
				}
				var parts []string
				for _, em := range extraMsgs {
					if em.UserID > 0 {
						if !seenBatchUID[em.UserID] {
							seenBatchUID[em.UserID] = true
							batchUserIDs = append(batchUserIDs, em.UserID)
						}
						if em.Called {
							primaryUserID = em.UserID
						}
					}
					if em.IsMaster {
						isMaster = true
					} else if !em.IsBot {
						batchHasNonMaster = true
					}
					line := em.Content
					if strings.Contains(string(em.RawSegments), `"image"`) || strings.Contains(em.RawText, "[CQ:image") {
						b := media.ExtractInboundBundle(runCtx, gw, gid, em.RawText, em.RawSegments, 2, turnModel.NativeMediaMaxMB)
						var eTags []string
						for _, im := range b.Images {
							if tag, absPath := imageStore.SaveWithSource(chatID, im.Data, im.Mime, "回合中途图"); tag != "" {
								code := strings.TrimSuffix(strings.TrimPrefix(tag, "[img:"), "]")
								eTags = append(eTags, tag)
								curAtts = append(curAtts, chatctx.ImageAttachment{
									Index: code, Path: absPath, IsMeme: im.IsMeme, Hash: im.Hash,
								})
							}
						}
						if len(eTags) > 0 {
							line += " （图片索引：" + strings.Join(eTags, " ") + "）"
						}
					}
					if line != "" {
						parts = append(parts, line)
					}
					if mode == "group" && !em.IsBot {
						jargonMiner.RecordMessage(chatID)
					}
				}
				if len(parts) == 0 {
					return ""
				}
				joined := strings.Join(parts, "\n")
				if combinedText != "" {
					combinedText += "\n" + joined
				} else {
					combinedText = joined
				}
				log.Printf("[MidTurn] [%s] 回合中途感知到 %d 条新插话，已自然并入本轮思考", chatID, len(extraMsgs))
				return "【回合中途刚收到的新补充，请顺带一起回应】\n" + joined
			}

			var toolThoughts []string
			var sentToolThoughts []string
			chatRes, _, err := tools.RunLoopWithHooks(
				runCtx, llmClient, reg,
				tools.ToolContext{ChatID: chatID, Mode: mode, IsMaster: isMaster, BatchHasNonMaster: batchHasNonMaster, UserID: primaryUserID, BatchUserIDs: append([]int64(nil), batchUserIDs...)},
				msgs, turnTiming.ToolCallMaxRounds, streamer,
				tools.LoopHooks{
					ForceReply: forceReply,
					OnPersistToolResult: func(toolName, rawJSON string) {
						summary := chatctx.SummarizeToolResultForHistory(rawJSON, toolName, chatctx.MaxPersistedToolChars)
						_ = memStore.AppendHistory(chatID, chatctx.HistoryEntry{
							Role: "tool", Content: summary, Time: nowStr,
						})
					},
					OnMidTurnDrain: midTurnDrain,
					SyncToolContext: func(tc *tools.ToolContext) {
						tc.IsMaster = isMaster
						tc.BatchHasNonMaster = batchHasNonMaster
						tc.UserID = primaryUserID
						tc.BatchUserIDs = append([]int64(nil), batchUserIDs...)
					},
					OnToolThought: func(toSend, fullThought string) {
						if trimmed := strings.TrimSpace(toSend); trimmed != "" {
							if mode == "group" && !memStore.IsGroupActive(chatID) {
								log.Printf("[ToolThought] [%s] 会话已关闭，拦截阶段性台词发送", chatID)
								return
							}
							log.Printf("[ToolThought] [%s] 实时发出阶段性台词: %s", chatID, trimmed)
							if serr := gw.SendText(runCtx, chatID, mode, trimmed); serr == nil {
								sentToolThoughts = append(sentToolThoughts, trimmed)
							}
						}
						if strings.TrimSpace(fullThought) != "" {
							toolThoughts = append(toolThoughts, strings.TrimSpace(fullThought))
						}
					},
				},
			)
			if streamer != nil {
				streamer.Settle()
			}
			var streamedPrefix string
			var streamedAt time.Time
			if streamer != nil && streamer.HasCommitted() && streamer.SendErr() == nil {
				streamedPrefix = streamer.Committed()
				streamedAt = streamer.SentAt()
			}
			persistEarlyExit := func(partialAssistant string) {
				var entries []chatctx.HistoryEntry
				if !iceBreak && combinedText != "" {
					entries = append(entries, chatctx.HistoryEntry{
						Role: "user", Content: combinedText, Time: nowStr, ImageAttachments: curAtts,
					})
				}
				var assistantParts []string
				if len(sentToolThoughts) > 0 {
					assistantParts = append(assistantParts, sentToolThoughts...)
				}
				if p := strings.TrimSpace(partialAssistant); p != "" {
					assistantParts = append(assistantParts, p)
				}
				if len(assistantParts) > 0 {
					entries = append(entries, chatctx.HistoryEntry{
						Role: "assistant", Content: strings.Join(assistantParts, "\n"), Time: nowStr,
					})
				}
				if len(entries) > 0 {
					_ = memStore.AppendHistory(chatID, entries...)
				}
			}
			if err != nil {
				log.Printf("[Pipeline] [%s] 生成失败: %v", chatID, err)
				persistEarlyExit(streamedPrefix)
				return
			}

			source := "qq"
			if iceBreak {
				source = "ice_break"
			}
			activeChatRoute := llmClient.ActiveRouteForChat(chatID)
			snapshots.Record(chatID, mode, source, activeChatRoute.Profile, msgs, *chatRes)

			cachePct := 0.0
			if chatRes.Usage.PromptTokens > 0 && chatRes.Usage.CachedTokens() > 0 {
				cachePct = float64(chatRes.Usage.CachedTokens()) * 100.0 / float64(chatRes.Usage.PromptTokens)
			}
			log.Printf(
				"[LLM] [%s] %s 完成: 首字=%.2fs 总=%.2fs | prompt=%d cached=%d (%.1f%%) out=%d reason=%d",
				chatID, chatRes.Model, chatRes.TTFT.Seconds(), chatRes.TotalDuration.Seconds(),
				chatRes.Usage.PromptTokens, chatRes.Usage.CachedTokens(), cachePct,
				chatRes.Usage.CompletionTokens, chatRes.Usage.ReasoningTokens(),
			)

			if mode == "group" && !memStore.IsGroupActive(chatID) {
				log.Printf("[Pipeline] [%s] 群聊已关闭，丢弃本轮在途回复不发送", chatID)
				persistEarlyExit(streamedPrefix)
				return
			}

			sendRes := outSender.SendReplyResult(runCtx, sender.SendParams{
				ChatID:         chatID,
				Mode:           mode,
				RawAnswer:      chatRes.Content,
				ForceReply:     forceReply,
				SuppressMeme:   echoHint != "",
				StreamedPrefix: streamedPrefix,
				StreamedSentAt: streamedAt,
			})
			if sendRes.Err != nil {
				log.Printf("[Pipeline] [%s] 发送失败 (已发=%d段): %v", chatID, sendRes.SentCount, sendRes.Err)
				persistEarlyExit(sendRes.SentText)
				return
			}
			if sendRes.Skipped {
				// 幽夜自己选择 [SKIP] 潜水时，仍必须把群友的发言与图片附件记入历史，绝不丢上下文
				if !iceBreak && combinedText != "" {
					_ = memStore.AppendHistory(chatID, chatctx.HistoryEntry{
						Role: "user", Content: combinedText, Time: nowStr, ImageAttachments: curAtts,
					})
				}
				return
			}
			if mode == "group" {
				decision.ConsumeEnergy(chatID)
			}

			cleanReply := sender.CleanVisibleReply(chatRes.Content)
			fullAssistantReply := cleanReply
			if len(toolThoughts) > 0 {
				fullAssistantReply = strings.Join(append(toolThoughts, cleanReply), "\n")
			}
			if !iceBreak && combinedText != "" {
				_ = memStore.AppendHistory(chatID,
					chatctx.HistoryEntry{Role: "user", Content: combinedText, Time: nowStr, ImageAttachments: curAtts},
					chatctx.HistoryEntry{Role: "assistant", Content: fullAssistantReply, Time: nowStr},
				)
				if sched != nil {
					sched.RecordTurn(chatID, mode)
				}
				// 回复订阅：问完话期待回应时静默订阅，超时无人理睬轻轻追问（最多 2 次）
				eR, bR, aR := decision.RatiosForReplyWatch(chatID)
				replyWatch.MaybeSubscribe(ctx, chatID, mode, cleanReply, eR, bR, aR, func(wChat, wMode string, _ int) {
					if wMode == "group" && !memStore.IsGroupActive(wChat) {
						return
					}
					nudge := &pipeline.IncomingMessage{
						ChatID:  wChat,
						Mode:    wMode,
						RawText: "（等待了一会儿还没人回话）",
						Content: "【系统提示】刚才发完消息等了一会儿还没人回话，可以很轻很自然地撒娇或轻轻追问一句（20字以内，不要生硬）。",
						Called:  true,
					}
					queue.Enqueue(ctx, nudge, wChat, wMode, false, true, false)
				})
				// 空呼唤 60s 单次接话监听：仅当本轮是单人纯叫名字（如「幽夜～～」「@幽夜」）且无图片/正文时开启，接完下一句即毁
				if mode == "group" && len(curAtts) == 0 {
					var callerUID int64
					var callerName string
					onlyBareCall := true
					humanMsgs := 0
					for _, bm := range batch {
						if bm.IsBot || bm.UserID <= 0 {
							continue
						}
						if bm.BareCallFollowUp {
							onlyBareCall = false
							break
						}
						humanMsgs++
						if callerUID == 0 {
							callerUID = bm.UserID
							callerName = bm.Name
						} else if callerUID != bm.UserID {
							onlyBareCall = false
							break
						}
						body, _ := pipeline.ExtractSafeMessageBody(bm.Content)
						curRobotName := cfg.GetRobotName()
						if !bm.Called || !pipeline.IsBareNameCall(body, curRobotName, curRobotName+"魅魔姬") {
							onlyBareCall = false
							break
						}
					}
					if onlyBareCall && humanMsgs > 0 && callerUID > 0 {
						bareCall.Arm(chatID, callerUID)
						log.Printf("[BareCall] [%s] 收到纯名字空呼唤，已为 %s(%d) 开启 60s 单次接话监听", chatID, callerName, callerUID)
					}
				}
			} else {
				if iceBreak {
					decision.IncIceBreakFail(chatID)
				}
				_ = memStore.AppendHistory(chatID, chatctx.HistoryEntry{
					Role: "assistant", Content: fullAssistantReply, Time: nowStr,
				})
			}
		},
	)

	// 全局出站目标防火墙：无论任何模块发信前都强制校验授权目标。
	allowSend := func(chatID, mode string) bool {
		if *noNapCat {
			return false
		}
		if *testGroup > 0 {
			return mode == "group" && chatID == strconv.FormatInt(*testGroup, 10)
		}
		if mode == "group" {
			gid, err := strconv.ParseInt(chatID, 10, 64)
			if err != nil {
				return false
			}
			return cfg.IsTargetGroup(gid)
		}
		return mode == "private" || mode == "master_private"
	}

	gw = gateway.NewOneBotGateway(cfg.Connection.NapCatWSURL, cfg.Connection.NapCatWSToken, func(ev gateway.OneBotEvent) {
		// 戳一戳通知（OneBot v11 notice/notify/poke）：1:1 还原原版过滤、防冒充、连戳合并与入队
		if ev.IsPoke() {
			selfQQ := cfg.Connection.QQ
			if selfQQ <= 0 {
				selfQQ = ev.SelfID
			}
			pokerID := ev.EffectiveUserID()
			// 只处理别人戳到幽夜自己的：其他人互戳或幽夜自己回戳一律丢弃，防止自激循环
			if selfQQ <= 0 || ev.TargetID != selfQQ || pokerID <= 0 || pokerID == selfQQ {
				return
			}
			if isBlacklisted(pokerID) {
				return
			}
			evRobotName, evMasterName := cfg.GetIdentity()
			evMasterQQ := cfg.GetMasterQQ()
			isMaster := evMasterQQ > 0 && pokerID == evMasterQQ
			mode := "group"
			chatID := ""
			if ev.GroupID > 0 {
				if !cfg.IsTargetGroup(ev.GroupID) {
					return
				}
				chatID = strconv.FormatInt(ev.GroupID, 10)
				if !memStore.IsGroupActive(chatID) {
					return
				}
			} else {
				if *testGroup > 0 {
					return
				}
				chatID = strconv.FormatInt(pokerID, 10)
				if isMaster {
					mode = "master_private"
				} else {
					mode = "private"
				}
			}

			rawName := ""
			if ev.GroupID > 0 {
				card, nick := gw.GetGroupMemberInfo(ctx, ev.GroupID, pokerID)
				if card != "" {
					rawName = card
				} else if nick != "" {
					rawName = nick
				}
			} else {
				rawName = gw.GetStrangerInfo(ctx, pokerID)
			}
			if rawName == "" {
				if isMaster && strings.TrimSpace(evMasterName) != "" {
					rawName = evMasterName
				} else if dn := ev.DisplayName(); dn != "" && dn != "路人" {
					rawName = dn
				} else {
					rawName = "某人"
				}
			}
			name, impersonated := pipeline.SanitizeSpeaker(rawName, evMasterName, isMaster)
			if impersonated {
				log.Printf("[Security] 拦截戳一戳冒充主人昵称: raw=%q qq=%d", rawName, pokerID)
			}

			isKnownBot := cfg.IsBotSender(pokerID, rawName)
			if sched != nil {
				sched.TouchActivity(chatID, mode)
			}
			if !isKnownBot {
				decision.ResetIceBreakFail(chatID)
				replyWatch.OnHumanMessage(chatID)
			}
			pokeText := fmt.Sprintf("[%s 戳了戳 %s]", name, evRobotName)
			xmlContent := pipeline.BuildSafeMessageXML(name, pokerID, 0, isMaster, pokeText)
			called := mode != "group" || !isKnownBot
			log.Printf("[NapCat] 戳一戳事件: %s(%d) 戳了戳 %s(%d) (会话:%s mode=%s master=%v)", name, pokerID, evRobotName, ev.TargetID, chatID, mode, isMaster)

			msg := &pipeline.IncomingMessage{
				ChatID:    chatID,
				Mode:      mode,
				UserID:    pokerID,
				Name:      name,
				RawText:   pokeText,
				Content:   xmlContent,
				IsBot:     isKnownBot,
				IsMaster:  isMaster,
				Called:    called,
				Source:    "napcat.notice.poke",
				PokeBase:  pokeText,
				PokeCount: 1,
			}
			queue.Enqueue(ctx, msg, chatID, mode, true, called, false)
			return
		}

		if ev.UserID <= 0 || ev.UserID == cfg.Connection.QQ {
			return
		}
		if isBlacklisted(ev.UserID) {
			return
		}
		// 严格协议级 QQ 号鉴权：只认 OneBot 底层 ev.UserID == cfg.GetMasterQQ()，绝不采信昵称或消息文本
		msgMasterQQ := cfg.GetMasterQQ()
		msgRobotName, msgMasterName := cfg.GetIdentity()
		isMaster := msgMasterQQ > 0 && ev.UserID == msgMasterQQ
		raw := strings.TrimSpace(ev.RawMessage)
		if raw == "" && len(ev.Message) == 0 {
			return
		}
		mode := "group"
		chatID := strconv.FormatInt(ev.GroupID, 10)
		if ev.MessageType == "private" {
			if *testGroup > 0 {
				return
			}
			chatID = strconv.FormatInt(ev.UserID, 10)
			if isMaster {
				mode = "master_private"
			} else {
				mode = "private"
			}
		} else if ev.GroupID <= 0 || !cfg.IsTargetGroup(ev.GroupID) {
			return
		}

		// 管理员指令（仅限主人真实 QQ）：/开启 /关闭 /模型 /切换模型（支持按群独立切模型 + 全局切换）
		cmdFields := strings.Fields(raw)
		cmdHead := ""
		cmdArg := ""
		if len(cmdFields) > 0 {
			cmdHead = cmdFields[0]
		}
		if len(cmdFields) > 1 {
			cmdArg = strings.TrimSpace(strings.Join(cmdFields[1:], " "))
		}
		switch cmdHead {
		case "/开启", "/开机":
			if !isMaster {
				_ = gw.SendText(ctx, chatID, mode, "只有主人才能开关幽夜哦！")
				return
			}
			if err := memStore.SetGroupActive(chatID, true); err != nil {
				log.Printf("[Admin] 主人开启会话 %s 写库失败: %v", chatID, err)
				_ = gw.SendText(ctx, chatID, mode, "开启状态保存失败了，等一下再试吧主人 (´・ω・`)")
				return
			}
			log.Printf("[Admin] 主人开启会话 %s", chatID)
			_ = gw.SendText(ctx, chatID, mode, "幽夜回来啦，这个群已重新开启回复～(｡•̀ᴗ-)✧")
			return
		case "/关闭", "/关机", "/闭嘴":
			if !isMaster {
				_ = gw.SendText(ctx, chatID, mode, "只有主人才能让我安静哦！")
				return
			}
			if err := memStore.SetGroupActive(chatID, false); err != nil {
				log.Printf("[Admin] 主人关闭会话 %s 写库失败: %v", chatID, err)
				_ = gw.SendText(ctx, chatID, mode, "闭麦状态保存失败了，等一下再试吧主人 (´・ω・`)")
				return
			}
			if queue != nil {
				queue.ClearBuffer(chatID)
				queue.CancelInFlight(chatID)
			}
			log.Printf("[Admin] 主人关闭会话 %s（已清队列并取消在途任务）", chatID)
			_ = gw.SendText(ctx, chatID, mode, "好哦主人，这个群先安静闭麦啦，想我了再发 /开启 叫我～")
			return
		case "/模型", "/切换模型", "/全局切换模型":
			if !isMaster {
				_ = gw.SendText(ctx, chatID, mode, "只有主人才能换模型哦！")
				return
			}
			if cmdHead == "/全局切换模型" || (cmdHead == "/切换模型" && (cmdArg == "全局" || strings.EqualFold(cmdArg, "global"))) {
				next := "backup"
				if llmClient.ActiveRoute().Profile == "backup" {
					next = "main"
				}
				cfg.SetActiveProfile(next)
				llmClient.ResetCircuitBreaker()
				log.Printf("[Admin] 主人切换全局默认模型 -> profile=%s", next)
			} else if cmdHead == "/切换模型" {
				if cmdArg == "" {
					// 默认仅切换当前会话（群/私聊），不影响其他群！
					next := "backup"
					if llmClient.ActiveRouteForChat(chatID).Profile == "backup" {
						next = "main"
					}
					if err := cfg.SetChatProfile(chatID, next); err != nil {
						log.Printf("[Admin] 保存会话 %s 模型配置失败: %v", chatID, err)
					}
					llmClient.ResetCircuitBreaker()
					log.Printf("[Admin] 主人切换会话 [%s] 独立模型 -> %s", chatID, next)
				} else {
					if err := cfg.SetChatProfile(chatID, cmdArg); err != nil {
						log.Printf("[Admin] 保存会话 %s 模型配置失败: %v", chatID, err)
					}
					llmClient.ResetCircuitBreaker()
					log.Printf("[Admin] 主人设置会话 [%s] 独立模型 -> %s", chatID, cmdArg)
				}
			}
			active := llmClient.ActiveRouteForChat(chatID)
			globalRoute := llmClient.ActiveRoute()
			scopeHint := "跟随全局"
			if ov := cfg.ChatProfile(chatID); ov != "" {
				scopeHint = "本会话独立"
			}
			degradedHint := ""
			if llmClient.IsDegradedForChat(chatID) {
				degradedHint = ", 熔断降级中"
			}
			mediaHint := fmt.Sprintf("%v", active.Capabilities.NativeAudio)
			if !active.Capabilities.NativeAudio {
				if mr, ok := cfg.NativeMediaRoute("audio"); ok && mr.Model != active.Model {
					mediaHint = "借用备线 " + mr.Model
				}
			}
			extra := ""
			if cmdHead == "/模型" {
				overrides := cfg.ListChatProfiles()
				if len(overrides) > 0 {
					var keys []string
					for k := range overrides {
						keys = append(keys, k)
					}
					sort.Strings(keys)
					var parts []string
					for _, k := range keys {
						r, _ := cfg.PrimaryAndBackupRoutesForChat(k)
						parts = append(parts, fmt.Sprintf("%s=%s", k, r.Model))
					}
					extra = fmt.Sprintf(" | 全局=%s | 独立指定: %s", globalRoute.Model, strings.Join(parts, ", "))
				} else {
					extra = fmt.Sprintf(" | 全局=%s（可用 /切换模型 仅切本群、/切换模型 默认 恢复跟随全局、/切换模型 全局 切全局）", globalRoute.Model)
				}
			}
			_ = gw.SendText(ctx, chatID, mode, fmt.Sprintf("当前会话用 %s（%s, profile=%s%s, 识图=%v, 音视频=%s）%s",
				active.Model, scopeHint, active.Profile, degradedHint, active.Capabilities.NativeVision, mediaHint, extra))
			return
		}

		if mode == "group" && !memStore.IsGroupActive(chatID) {
			return
		}

		// 刷新调度活跃时间（无论幽夜是否开口，彻底杜绝热聊群误破冰）
		if sched != nil {
			sched.TouchActivity(chatID, mode)
		}

		rawDisplayName := ev.DisplayName()
		isKnownBot := cfg.IsBotSender(ev.UserID, rawDisplayName)
		name, impersonated := pipeline.SanitizeSpeaker(rawDisplayName, msgMasterName, isMaster)
		if impersonated {
			log.Printf("[Security] 拦截冒充主人昵称: raw=%q qq=%d", rawDisplayName, ev.UserID)
		}

		// 翻译 [CQ:at,qq=xxx] 为真实昵称（走 2 分钟 RAM 群成员缓存零延迟，绝不让模型猜数字 QQ）
		resolveAtName := func(qq int64) string {
			if cfg.Connection.QQ > 0 && qq == cfg.Connection.QQ {
				return msgRobotName
			}
			if msgMasterQQ > 0 && qq == msgMasterQQ && strings.TrimSpace(msgMasterName) != "" {
				return msgMasterName
			}
			if ev.GroupID > 0 {
				return gw.ResolveMemberDisplayName(ctx, ev.GroupID, qq)
			}
			return ""
		}
		cleanText := pipeline.SanitizeUserTextWithSegments(raw, ev.Message, resolveAtName)
		xmlContent := pipeline.BuildSafeMessageXML(name, ev.UserID, ev.MessageID, isMaster, cleanText)

		if !isKnownBot {
			decision.ResetIceBreakFail(chatID)
			replyWatch.OnHumanMessage(chatID)
			memStore.TouchSpeaker(chatID, mode, strconv.FormatInt(ev.UserID, 10), name)
			if mode == "group" {
				jargonMiner.RecordMessage(chatID)
			}
		} else if mode == "group" && !cfg.IsWhitelistedBot(ev.UserID) {
			// 非白名单 Bot：静默记录其群聊文本与图片进 chat_history（0 LLM Token、绝不唤醒防抖回复），
			// 既防止与野 bot 无限套娃，又能让幽夜记得群里刚刚发生了什么
			obsText := xmlContent
			var obsAtts []chatctx.ImageAttachment
			if strings.Contains(string(ev.Message), `"image"`) || strings.Contains(raw, "[CQ:image") {
				b := media.ExtractInboundBundle(ctx, gw, ev.GroupID, raw, ev.Message, 2, cfg.GetModelConfig().NativeMediaMaxMB)
				var tags []string
				for _, im := range b.Images {
					if tag, absPath := imageStore.SaveWithSource(chatID, im.Data, im.Mime, "群聊Bot图"); tag != "" {
						code := strings.TrimSuffix(strings.TrimPrefix(tag, "[img:"), "]")
						tags = append(tags, tag)
						obsAtts = append(obsAtts, chatctx.ImageAttachment{
							Index: code, Path: absPath, IsMeme: im.IsMeme, Hash: im.Hash,
						})
					}
				}
				if len(tags) > 0 {
					obsText += " （图片索引：" + strings.Join(tags, " ") + "）"
				}
			}
			_ = memStore.AppendHistory(chatID, chatctx.HistoryEntry{
				Role: "user", Content: obsText, Time: time.Now().Format("2006年01月02日15:04"), ImageAttachments: obsAtts,
			})
			return
		}

		groupBotCall := mode == "group" && !isKnownBot && cfg.CallsGroupBots(chatID, cleanText)
		directAtMe := ev.MentionsQQ(cfg.Connection.QQ)
		replyToMe := false
		if mode == "group" && !isKnownBot {
			if rids := ev.ReplyMessageIDs(); len(rids) > 0 {
				selfQQ := ev.SelfID
				if selfQQ <= 0 {
					selfQQ = cfg.Connection.QQ
				}
				if gw.IsReplyToSelf(ctx, chatID, selfQQ, rids) {
					replyToMe = true
				}
			}
		}
		lowClean := strings.ToLower(strings.TrimSpace(cleanText))
		lowRobot := strings.ToLower(strings.TrimSpace(msgRobotName))
		mentionedMyName := lowRobot != "" && strings.Contains(lowClean, lowRobot)
		// 若消息明确在使唤其他 Bot（如「月白 画一个幽夜打响指」），且未 @幽夜、也未以「幽夜」开头点名，
		// 说明「幽夜」只是被提及的对象，不判定为 called，交给 calling_other_bot 正常避让。
		if mode == "group" && mentionedMyName && !directAtMe && !groupBotCall &&
			!strings.HasPrefix(lowClean, lowRobot) && cfg.IsCallingOtherBot(chatID, raw, ev.Message) {
			mentionedMyName = false
		}
		// 若引用幽夜消息只是为了使唤/呼叫其他 Bot（如引用幽夜发言并 @月白），不抢答，交由避让逻辑处理。
		if mode == "group" && replyToMe && !directAtMe && !groupBotCall && !mentionedMyName &&
			cfg.IsCallingOtherBot(chatID, raw, ev.Message) {
			replyToMe = false
		}
		called := mode != "group" ||
			(!isKnownBot && (mentionedMyName || directAtMe || groupBotCall || replyToMe))
		bareFollowUp := false
		if mode == "group" && !isKnownBot {
			if called {
				bareCall.Cancel(chatID, ev.UserID)
			} else {
				otherTarget := pipeline.MentionsOtherUser(raw, ev.Message, cfg.Connection.QQ) ||
					cfg.MessageTargetsOtherBot(chatID, raw, ev.Message, false)
				if bareCall.Consume(chatID, ev.UserID, otherTarget) {
					called = true
					bareFollowUp = true
					log.Printf("[BareCall] [%s] 命中空呼唤 60s 单次接话: %s(%d)", chatID, name, ev.UserID)
				}
			}
		}
		prevLog := cleanText
		if r := []rune(prevLog); len(r) > 50 {
			prevLog = string(r[:50]) + "…"
		}
		replyTag := ""
		if replyToMe {
			replyTag = " reply_me=true"
		}
		log.Printf("[NapCat] 收到%s消息 [%s] %s(%d) bot=%v master=%v called=%v%s | %s", mode, chatID, name, ev.UserID, isKnownBot, isMaster, called, replyTag, prevLog)

		msg := &pipeline.IncomingMessage{
			ChatID:           chatID,
			Mode:             mode,
			UserID:           ev.UserID,
			Name:             name,
			RawText:          raw,
			Content:          xmlContent,
			MessageID:        strconv.FormatInt(ev.MessageID, 10),
			RawSegments:      ev.Message,
			IsBot:            isKnownBot,
			IsMaster:         isMaster,
			Called:           called,
			BareCallFollowUp: bareFollowUp,
		}
		queue.Enqueue(ctx, msg, chatID, mode, true, called, false)
	})
	gw.AllowSend = allowSend
	gw.StickerResolver = func(chatID, rawTag, fullText string) string {
		res := stickerMgr.SelectDetailed(chatID, rawTag, fullText)
		if res.Path != "" {
			log.Printf("[Sticker] [%s] 命中表情包 [%s] -> %s (库情绪=%s sem=%.2f lex=%.2f 源=%s)",
				chatID, rawTag, filepath.Base(res.Path), res.Emotion, res.SemScore, res.LexScore, res.Source)
			return res.Path
		}
		if res.SkipReason != "" {
			log.Printf("[Sticker] [%s] 宁缺毋滥跳过发图 [%s] | %s (最佳候选=%s)",
				chatID, rawTag, res.SkipReason, res.BestCandidate)
		}
		return ""
	}
	outSender = sender.NewOutboundSender(cfg, gw)
	actionDeps := tools.ActionDeps{
		Config:      cfg,
		Gateway:     gw,
		Memory:      memStore,
		ImageStore:  imageStore,
		LLMClient:   llmClient,
		ProjectRoot: projectRoot,
		NoNapCat:    *noNapCat,
	}
	tools.RegisterActionTools(reg, actionDeps)
	tools.RegisterXiaoqiVisitTool(reg, actionDeps)
	tools.RegisterMasterPCTool(reg, actionDeps)
	tools.RegisterMasterPhoneTool(reg, actionDeps)
	tools.RegisterMCSkinTool(reg, actionDeps)
	tools.RegisterMusicTools(reg, actionDeps)
	tools.RegisterQZoneAndLifeTools(reg, actionDeps)
	browserCtrl := tools.RegisterBrowserTools(reg, actionDeps)
	defer browserCtrl.Close()
	tools.RegisterVideoParserTools(reg, actionDeps, browserCtrl)
	poster.RegisterPosterTool(reg, cfg, llmClient, memStore, imageStore, gw, projectRoot, *noNapCat)
	if mcpCount := mcpMgr.RegisterAll(ctx, reg); mcpCount > 0 {
		log.Printf("[MCP] 共挂载 %d 个外部 MCP 工具", mcpCount)
	}
	// 将真实注册的工具名一次性固化进静态 System Prompt（不破坏 KV-Cache），避免模型幻觉“工具未加载”
	promptMgr.SetLoadedTools(
		reg.NamesFor(tools.ToolContext{Mode: "group"}),
		reg.NamesFor(tools.ToolContext{Mode: "master_private", IsMaster: true}),
	)
	sched = scheduler.NewEngine(cfg, llmClient, memStore, promptMgr, decision, queue, gw, *testGroup)
	sched.SetExtras(jargonMiner, imageStore, projectRoot)
	qzoneMon := scheduler.NewQZoneMonitor(cfg, llmClient, promptMgr, memStore, gw, dataDir, *testGroup, isBlacklisted)
	log.Printf("[Tools] 已注册 %d 个内置/扩展工具", len(reg.OpenAISchemas()))

	var flushOnce sync.Once
	flushPendingBeforeExit := func() {
		flushOnce.Do(func() {
			if queue == nil {
				return
			}
			// 1. 先原子取出所有未触发防抖缓冲并向在途推理发出取消信号
			pending := queue.DrainAllPending()
			// 2. 先等老的在途批次完成退出落盘，再把更新的未触发缓冲写入历史，保证时间线严格有序不倒置
			if ok := queue.WaitInFlight(5 * time.Second); ok {
				log.Printf("[Shutdown] 所有在途对话协程已完成落盘退出")
			} else {
				log.Printf("[Shutdown] 等待在途对话协程退出超时 (5s)，继续刷盘并关闭数据库")
			}
			nowStr := time.Now().Format("2006年01月02日15:04")
			flushedChats := 0
			flushedMsgs := 0
			for cid, batch := range pending {
				if len(batch) == 0 || strings.HasPrefix(cid, "webui_sandbox") {
					continue
				}
				txt := formatBatchLines(batch, nil)
				if strings.TrimSpace(txt) == "" {
					continue
				}
				if err := memStore.AppendHistory(cid, chatctx.HistoryEntry{
					Role:    "user",
					Content: txt,
					Time:    nowStr,
				}); err == nil {
					flushedChats++
					flushedMsgs += len(batch)
				}
			}
			if flushedMsgs > 0 {
				log.Printf("[Shutdown] 已将 %d 个会话共 %d 条未触发防抖缓冲消息安全刷盘至 SQLite", flushedChats, flushedMsgs)
			}
		})
	}

	var reloadMu sync.Mutex
	var lastCfgModNano int64
	var lastCfgSize int64
	if st, serr := os.Stat(absCfgPath); serr == nil {
		lastCfgModNano = st.ModTime().UnixNano()
		lastCfgSize = st.Size()
	}
	reloadConfig := func(source string) (config.ReloadReport, error) {
		reloadMu.Lock()
		defer reloadMu.Unlock()
		rep, rerr := cfg.ReloadFromFile(absCfgPath, *testGroup)
		if rerr != nil {
			return rep, rerr
		}
		if st, serr := os.Stat(absCfgPath); serr == nil {
			lastCfgModNano = st.ModTime().UnixNano()
			lastCfgSize = st.Size()
		}
		newTiming := cfg.GetTimingConfig()
		newModel := cfg.GetModelConfig()
		newReplyStyle := cfg.GetReplyStyleConfig()
		newTarget := cfg.GetTargetConfig()
		if queue != nil {
			queue.UpdateDelays(
				time.Duration(newTiming.DebounceTime*float64(time.Second)),
				time.Duration(newTiming.ForceReplyDebounceSeconds*float64(time.Second)),
			)
		}
		mediaRouter.UpdateLimits(newModel.NativeVisionMaxImages, newModel.NativeVisionHistoryTurns)
		echoDet.UpdateConfig(
			newReplyStyle.EchoMinHumans,
			time.Duration(newReplyStyle.EchoWindowSec)*time.Second,
			time.Duration(newReplyStyle.EchoGroupCD)*time.Second,
			time.Duration(newReplyStyle.EchoPhraseCD)*time.Second,
		)
		if sched != nil {
			sched.SyncTargetGroups(newTarget.Groups)
		}
		llmClient.ResetCircuitBreaker()
		pRoute, bRoute := cfg.PrimaryAndBackupRoutes()
		restartNote := "配置已热加载（下次请求/入队及调度周期生效）"
		if rep.NeedsRestart {
			restartNote = "部分底层项需重启: " + strings.Join(rep.RestartReasons, "、")
		}
		log.Printf(
			"[ConfigReload] 配置热重载成功 (source=%s) | 主线=%s (vision=%v audio=%v video=%v) | 备线=%s (vision=%v audio=%v video=%v) | 防抖=%.1fs/%.1fs | %s",
			source,
			pRoute.Model, pRoute.Capabilities.NativeVision, pRoute.Capabilities.NativeAudio, pRoute.Capabilities.NativeVideo,
			bRoute.Model, bRoute.Capabilities.NativeVision, bRoute.Capabilities.NativeAudio, bRoute.Capabilities.NativeVideo,
			newTiming.ForceReplyDebounceSeconds, newTiming.DebounceTime,
			restartNote,
		)
		return rep, nil
	}

	// 后台轻量监听 config.yaml 修改（每 5s 仅一次 os.Stat），支持直接编辑配置文件免重启热生效
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[ConfigReload] 文件监听协程异常已恢复: %v", r)
			}
		}()
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				st, err := os.Stat(absCfgPath)
				if err != nil {
					continue
				}
				reloadMu.Lock()
				changed := st.ModTime().UnixNano() != lastCfgModNano || st.Size() != lastCfgSize
				reloadMu.Unlock()
				if !changed {
					continue
				}
				if _, rerr := reloadConfig("file_watch"); rerr != nil {
					log.Printf("[ConfigReload] 检测到 config.yaml 变更但解析失败（已保留原配置不受影响）: %v", rerr)
					reloadMu.Lock()
					lastCfgModNano = st.ModTime().UnixNano()
					lastCfgSize = st.Size()
					reloadMu.Unlock()
				}
			}
		}
	}()

	// 启动内嵌 Go Web 控制台
	if strings.ToLower(strings.TrimSpace(*webuiAddr)) != "off" && strings.TrimSpace(*webuiAddr) != "" {
		webSrv := webui.NewServer(webui.Deps{
			Config:      cfg,
			ConfigPath:  absCfgPath,
			ConfigDir:   configDir,
			ProjectRoot: projectRoot,
			HistoryFile: historyFile,
			LLMClient:   llmClient,
			Decision:    decision,
			Maid:              maidClient,
			Memory:            memStore,
			Prompts:           promptMgr,
			Logger:            logMgr,
			Logs:              logBroadcaster,
			Snapshots:         snapshots,
			ListenAddr:        *webuiAddr,
			OnBlacklistReload: reloadBlacklist,
			OnPromptsReload:   promptMgr.Reload,
			OnConfigReload: func() (config.ReloadReport, error) {
				return reloadConfig("webui")
			},
			QZoneStatus: func() map[string]any {
				snap := qzoneMon.StatusSnapshot()
				return map[string]any{
					"config":             snap.Config,
					"posts_today":        snap.PostsToday,
					"last_poll_at":       snap.LastPollAt,
					"last_post_at":       snap.LastPostAt,
					"next_post_check_at": snap.NextPostCheckAt,
					"recent_self_posts":  snap.RecentSelfPosts,
				}
			},
			TriggerJargonInfer: func(iCtx context.Context) (int, error) {
				return jargonMiner.InferPending(iCtx, 8)
			},
			GetGroupMembers: func(gCtx context.Context, groupID int64, forceRefresh bool) ([]memory.GroupMemberSeed, error) {
				if *noNapCat || gw == nil {
					return nil, fmt.Errorf("NapCat 网关未连接")
				}
				members, err := gw.GetGroupMemberList(gCtx, groupID, forceRefresh)
				if err != nil {
					return nil, err
				}
				out := make([]memory.GroupMemberSeed, 0, len(members))
				for _, m := range members {
					out = append(out, memory.GroupMemberSeed{
						UserID:   strconv.FormatInt(m.UserID, 10),
						Nickname: m.Nickname,
						Card:     m.Card,
						Role:     m.Role,
					})
				}
				return out, nil
			},
			OnRestart: func() {
				stop()
				flushPendingBeforeExit()
				browserCtrl.Close()
				_ = memStore.Close()
				if logMgr != nil {
					_ = logMgr.Close()
				}
				execRestartSelf()
			},
			TestGroup:         *testGroup,
			NoNapCat:    *noNapCat,
			IsNapCatConnected: func() bool {
				return gw.IsConnected()
			},
			ListLiveChats: func() map[string][]chatctx.HistoryEntry {
				return memStore.ListAllChats(80)
			},
			ClearLiveChat: func(chatID string) {
				_ = memStore.ClearHistory(chatID)
				log.Printf("[WebUI] 已清空会话 %s", chatID)
			},
			RunSandbox: func(sCtx context.Context, req webui.SandboxRequest) (webui.SandboxResponse, error) {
				nowStr := time.Now().Format("2006年01月02日15:04")
				histSnap, _ := memStore.GetHistory(req.ChatID, 240)

				var icePrompt string
				currentText := ""
				ragQuery := req.Message
				if req.IceBreak {
					var own []string
					for _, h := range histSnap {
						if h.Role == "assistant" {
							own = append(own, h.Content)
						}
					}
					if ov := promptMgr.IceBreakOverride(); ov != "" {
						icePrompt = ov + "\n\n当前时间：" + time.Now().Format("2006-01-02 15:04")
					} else {
						icePrompt = pipeline.BuildIceBreakInstructions(time.Now(), own)
					}
					ragQuery = ""
				} else {
					masterAttr := ""
					if req.IsMaster {
						masterAttr = ` master="1"`
					}
					sbMasterQQ := cfg.GetMasterQQ()
					currentText = fmt.Sprintf(`<message speaker="%s" user_id="%d"%s msg_id="sandbox">%s</message>`, req.Speaker, sbMasterQQ, masterAttr, req.Message)
				}

				sbMasterQQ := cfg.GetMasterQQ()
				var spIDs []string
				if req.IsMaster && sbMasterQQ > 0 {
					spIDs = []string{strconv.FormatInt(sbMasterQQ, 10)}
				}
				dyn := buildDynamicContext(req.ChatID, req.Mode, ragQuery, spIDs, req.IsMaster, icePrompt, "")
				msgs := assembler.BuildMessages(chatctx.AssembleInput{
					ChatID:       req.ChatID,
					StaticSystem: promptMgr.BuildStaticSystem(req.ChatID, req.Mode),
					History:      histSnap,
					CurrentText:  currentText,
					CurrentTime:  nowStr,
					IceBreak:     req.IceBreak,
					Dynamic:      dyn,
				})

				var sandboxUID int64
				if req.IsMaster && req.Mode == "master_private" {
					sandboxUID = sbMasterQQ
				}
				chatRes, _, err := tools.RunLoop(
					sCtx, llmClient, reg,
					tools.ToolContext{ChatID: req.ChatID, Mode: req.Mode, IsMaster: req.IsMaster, UserID: sandboxUID},
					msgs, cfg.GetTimingConfig().ToolCallMaxRounds, nil,
					func(toolName, rawJSON string) {
						summary := chatctx.SummarizeToolResultForHistory(rawJSON, toolName, chatctx.MaxPersistedToolChars)
						_ = memStore.AppendHistory(req.ChatID, chatctx.HistoryEntry{
							Role: "tool", Content: summary, Time: nowStr,
						})
					},
				)
				if err != nil {
					return webui.SandboxResponse{}, err
				}
				src := "sandbox"
				if req.IceBreak {
					src = "ice_break"
				}
				snap := snapshots.Record(req.ChatID, req.Mode, src, llmClient.ActiveRouteForChat(req.ChatID).Profile, msgs, *chatRes)
				cleanReply := sender.CleanVisibleReply(chatRes.Content)

				if !req.IceBreak && currentText != "" {
					_ = memStore.AppendHistory(req.ChatID,
						chatctx.HistoryEntry{Role: "user", Content: currentText, Time: nowStr},
						chatctx.HistoryEntry{Role: "assistant", Content: cleanReply, Time: nowStr},
					)
				} else {
					_ = memStore.AppendHistory(req.ChatID, chatctx.HistoryEntry{
						Role: "assistant", Content: cleanReply, Time: nowStr,
					})
				}

				log.Printf("[Sandbox] [%s] %s 回复完成: 首字=%.2fs 总=%.2fs | cache=%.1f%%",
					req.ChatID, chatRes.Model, snap.TTFTSeconds, snap.TotalSeconds, snap.CacheHitPct)
				return webui.SandboxResponse{
					Reply:        cleanReply,
					Model:        snap.Model,
					Profile:      snap.Profile,
					TTFTSeconds:  snap.TTFTSeconds,
					TotalSeconds: snap.TotalSeconds,
					PromptTokens: snap.PromptTokens,
					CachedTokens: snap.CachedTokens,
					CacheHitPct:  snap.CacheHitPct,
					SnapshotID:   snap.ID,
				}, nil
			},
		})
		go func() {
			if err := webSrv.Serve(ctx, *webuiAddr); err != nil {
				log.Printf("[WebUI] 控制台启动失败（可改用 --webui-addr :8779 等空闲端口）: %v", err)
			}
		}()
	}

	if *noNapCat {
		log.Printf("[AstrumYouye] 已开启 --no-napcat（纯控制台/沙盒模式），按 Ctrl+C 退出")
		<-ctx.Done()
		return
	}

	// 小女仆补报巡检：遵循 reported.ok + 15 分钟时效截断 + 授权目标防火墙
	watchOpts := maid.ScanOptions{
		AllowedChat: allowSend,
		MaxAge:      15 * time.Minute,
	}
	if *testGroup > 0 {
		watchOpts.OnlySource = "AstrumYouye"
	}
	go maidClient.WatchLoop(ctx, 30*time.Second, watchOpts, func(req maid.TaskRequest, res maid.TaskResult) {
		log.Printf("[Maid] 任务完成，转交幽夜消化汇报 chat=%s task=%s status=%s", req.ChatID, req.TaskID, res.Status)
		statusDesc := "已完成"
		if !maid.IsSuccessStatus(res.Status) {
			statusDesc = fmt.Sprintf("执行异常(%s)", res.Status)
		}
		brief := strings.TrimSpace(res.Result)
		if r := []rune(brief); len(r) > 1200 {
			brief = string(r[:1200]) + "…（完整过程留存后台日志，不必展开复述）"
		}
		if brief == "" {
			brief = "（无额外输出）"
		}
		internalText := fmt.Sprintf(
			"【后台小女仆内部回执·请勿原文转发】\n任务ID：%s\n任务目标：%s\n执行状态：%s\n结果摘要：\n%s\n\n（请幽夜消化进度与结果后，用自己简短自然的口吻直接告诉主人/群友核心结论，绝不要把小女仆的执行过程或长报告原封不动贴到聊天里；如果结果中生成了主人需要的文件且尚未发送，请直接调用 send_qq_file 顺手发出去。）",
			req.TaskID, strings.TrimSpace(req.Goal), statusDesc, brief,
		)
		if queue != nil {
			msg := &pipeline.IncomingMessage{
				ChatID:  req.ChatID,
				Mode:    req.Mode,
				UserID:  0,
				Name:    "小女仆回执",
				RawText: internalText,
				Content: internalText,
				IsBot:   false,
				Called:  true,
			}
			queue.Enqueue(ctx, msg, req.ChatID, req.Mode, false, true, false)
			return
		}
		// 极端兜底：仅发精简一行结论（群聊已闭麦时静默跳过）
		if req.Mode == "group" && !memStore.IsGroupActive(req.ChatID) {
			log.Printf("[MaidCallback] 群 %s 已关闭，跳过后台任务兜底回执", req.ChatID)
			return
		}
		_ = gw.SendText(ctx, req.ChatID, req.Mode, fmt.Sprintf("后台任务「%s」%s啦~", strings.TrimSpace(req.Goal), statusDesc))
	})
	go sched.Run(ctx)
	go qzoneMon.Run(ctx)

	if err := gw.Run(ctx); err != nil && ctx.Err() == nil {
		log.Fatalf("[AstrumYouye] 网关退出: %v", err)
	}

	// 优雅退出落盘：将防抖缓冲里尚未触发的消息刷入 SQLite，并等待在途推理批次完成退出落盘，杜绝热重启丢失刚聊的上下文
	flushPendingBeforeExit()
}

func registerCoreTools(reg *tools.Registry, cfg *config.Config, client *llm.Client, maidClient *maid.HarnessClient, memStore *memory.Store, noNapCat bool) {
	reg.Register(tools.Spec{
		Name:        "search_diary",
		Description: "按语义或关键词检索幽夜过去的长期记忆日记。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "想回忆的话题或关键词"},
				"top_k": map[string]any{"type": "integer", "description": "返回条数，默认 5"},
			},
			"required": []string{"query"},
		},
		Handler: func(_ context.Context, tc tools.ToolContext, rawArgs string) tools.ToolResult {
			var args struct {
				Query string `json:"query"`
				TopK  int    `json:"top_k"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			if args.TopK <= 0 {
				args.TopK = 5
			}
			var allowedScopes []string
			allowAll := false
			switch tc.Mode {
			case "master_private":
				if cfg.GetDiaryConfig().SharedScope {
					allowAll = true
				} else {
					allowedScopes = []string{"private:" + strconv.FormatInt(cfg.GetMasterQQ(), 10), "shared", "default"}
				}
			case "private":
				allowedScopes = []string{"private:" + tc.ChatID}
			default:
				allowedScopes = []string{"group:" + tc.ChatID}
			}
			hits, err := memStore.SearchDiaries(allowedScopes, args.Query, args.TopK, allowAll)
			if err != nil {
				return tools.ToolResult{Success: false, Error: err.Error(), Content: "翻日记失败：" + err.Error()}
			}
			if len(hits) == 0 {
				return tools.ToolResult{Success: true, Content: "翻了一圈日记本，没有找到相关记录。"}
			}
			var lines []string
			for _, h := range hits {
				lines = append(lines, fmt.Sprintf("- [%s] %s", h.SummaryTime, h.Content))
			}
			return tools.ToolResult{Success: true, Content: strings.Join(lines, "\n")}
		},
	})

	reg.Register(tools.Spec{
		Name:        "update_notebook",
		Description: "查看或更新幽夜的小本本（记住重要约定、心愿或待办）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":  map[string]any{"type": "string", "enum": []string{"read", "write"}},
				"content": map[string]any{"type": "string", "description": "action=write 时写入的小本本全文"},
			},
			"required": []string{"action"},
		},
		Handler: func(_ context.Context, tc tools.ToolContext, rawArgs string) tools.ToolResult {
			var args struct {
				Action  string `json:"action"`
				Content string `json:"content"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			scope := "group:" + tc.ChatID
			if tc.Mode != "group" {
				scope = "global"
			}
			if args.Action == "write" {
				if err := memStore.SetNotebook(scope, strings.TrimSpace(args.Content)); err != nil {
					return tools.ToolResult{Success: false, Error: err.Error(), Content: "写小本本失败：" + err.Error()}
				}
				return tools.ToolResult{Success: true, Content: "已经记在小本本上啦。"}
			}
			cur := memStore.GetNotebook(scope)
			if cur == "" {
				return tools.ToolResult{Success: true, Content: "小本本目前还是空的。"}
			}
			return tools.ToolResult{Success: true, Content: cur}
		},
	})

	reg.Register(tools.Spec{
		Name:        "maid",
		Description: "宿主侧小栖/小女仆后台工程助手（共享 /root/dsh 底座与账本，支持断点续跑）：action=delegate 派发重型多轮写代码/编译/大工程任务（仅主人可用；除非主人明确要求修改幽夜自身源码，否则严禁擅自派小女仆改动/重编译 /root/AstrumYouye 代码），action=resume 从上次中断/欠费/超时/取消任务的 session_id 无缝续跑（仅主人可用），action=status 查询最近任务实时进度/步数/session_id 与结果，action=cancel 立即紧急叫停正在运行或排队中的任务（仅主人可用）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":  map[string]any{"type": "string", "enum": []string{"delegate", "resume", "status", "cancel"}, "description": "delegate(派新单)、resume(按 task_id 续跑上次中断的会话)、status(查进度) 或 cancel(立即叫停)"},
				"goal":    map[string]any{"type": "string", "description": "action=delegate 时必填：任务目标与验收标准；action=resume 时可选：续跑补充指示"},
				"task_id": map[string]any{"type": "string", "description": "action=resume 时必填（或留空自动取最近一条可续跑任务）；action=cancel 时可选（留空叫停全部运行/排队任务）"},
				"limit":   map[string]any{"type": "integer", "description": "action=status 时可选：返回最近几条，默认 5"},
			},
			"required": []string{"action"},
		},
		Handler: func(_ context.Context, tc tools.ToolContext, rawArgs string) tools.ToolResult {
			var args struct {
				Action string `json:"action"`
				Goal   string `json:"goal"`
				TaskID string `json:"task_id"`
				Limit  int    `json:"limit"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			switch strings.ToLower(strings.TrimSpace(args.Action)) {
			case "delegate":
				if !tc.IsMaster {
					return tools.ToolResult{Success: false, Error: "forbidden", Content: "只有主人才能指派小栖/小女仆去执行后台任务哦！"}
				}
				if noNapCat || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
					return tools.ToolResult{Success: false, Error: "sandbox_blocked", Content: "当前处于纯沙盒模式，禁止触发真实宿主小女仆任务。"}
				}
				id, dup, err := maidClient.Delegate(tc.ChatID, tc.Mode, args.Goal)
				if err != nil {
					return tools.ToolResult{Success: false, Error: err.Error(), Content: "派单失败：" + err.Error()}
				}
				if dup {
					return tools.ToolResult{Success: true, Content: "这个任务刚才已经派发过、正在后台执行中，先等一等。"}
				}
				return tools.ToolResult{Success: true, Content: "已交给小栖后台处理（task_id=" + id + "）。"}

			case "resume":
				if !tc.IsMaster {
					return tools.ToolResult{Success: false, Error: "forbidden", Content: "只有主人才能续跑小栖/小女仆的后台任务哦！"}
				}
				if noNapCat || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
					return tools.ToolResult{Success: false, Error: "sandbox_blocked", Content: "当前处于纯沙盒模式，禁止触发真实宿主小女仆任务。"}
				}
				targetID := strings.TrimSpace(args.TaskID)
				if targetID == "" {
					for _, it := range maidClient.ListStatus(10) {
						if it.CanResume {
							targetID = it.TaskID
							break
						}
					}
				}
				if targetID == "" {
					return tools.ToolResult{Success: false, Error: "no_resumable_task", Content: "最近没有带 session_id 的可续跑任务哦。"}
				}
				newID, sid, err := maidClient.Resume(targetID, tc.ChatID, tc.Mode, args.Goal)
				if err != nil {
					return tools.ToolResult{Success: false, Error: err.Error(), Content: "续跑失败：" + err.Error()}
				}
				return tools.ToolResult{Success: true, Content: fmt.Sprintf("已接着原任务 %s（session_id=%s）发起断点续跑啦（新 task_id=%s）。", targetID, sid, newID)}

			case "cancel":
				if !tc.IsMaster {
					return tools.ToolResult{Success: false, Error: "forbidden", Content: "只有主人才能叫停小女仆的任务哦！"}
				}
				if noNapCat || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
					return tools.ToolResult{Success: false, Error: "sandbox_blocked", Content: "当前处于纯沙盒模式，不操作真实宿主小女仆进程。"}
				}
				canceled, err := maidClient.Cancel(args.TaskID)
				if err != nil {
					return tools.ToolResult{Success: false, Error: err.Error(), Content: "叫停小女仆失败：" + err.Error()}
				}
				if len(canceled) == 0 {
					return tools.ToolResult{Success: true, Content: "目前没有正在运行或排队中的小女仆任务哦。"}
				}
				return tools.ToolResult{Success: true, Content: "已经拉下紧急刹车叫停小女仆啦！已终止任务：" + strings.Join(canceled, "、")}

			case "status":
				list := maidClient.ListStatus(args.Limit)
				if len(list) == 0 {
					return tools.ToolResult{Success: true, Content: "还没有小女仆任务记录。"}
				}
				var lines []string
				for _, it := range list {
					meta := it.Status
					if it.Steps > 0 {
						meta += fmt.Sprintf("(%d步", it.Steps)
						if it.Elapsed > 0 {
							meta += fmt.Sprintf("/%.0fs", it.Elapsed)
						}
						if it.LastTool != "" {
							meta += "/最近:" + it.LastTool
						}
						meta += ")"
					}
					line := fmt.Sprintf("- %s | %s | %s", it.TaskID, meta, it.Goal)
					if it.SessionID != "" {
						line += " | sid=" + it.SessionID
					}
					if it.CanResume {
						line += " [可续跑]"
					}
					if it.Result != "" {
						line += " | 结果：" + it.Result
					}
					lines = append(lines, line)
				}
				return tools.ToolResult{Success: true, Content: strings.Join(lines, "\n")}

			default:
				return tools.ToolResult{Success: false, Error: "invalid_action", Content: "不支持的小女仆操作：" + args.Action + "（可选 delegate / resume / status / cancel）"}
			}
		},
	})

	reg.Register(tools.Spec{
		Name:        "switch_model",
		Description: "查看或切换对话模型：默认仅切换当前群/私聊的独立模型（scope=\"chat\"，不影响其他群），也可传 scope=\"global\" 切全局，或传 target=\"main\"/\"backup\"/\"default\"/具体模型名。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{"type": "string", "enum": []string{"status", "switch"}},
				"scope":  map[string]any{"type": "string", "enum": []string{"chat", "global"}, "description": "默认 chat（仅切当前群/私聊）；传 global 切换全局默认"},
				"target": map[string]any{"type": "string", "description": "可选：main / backup / default（恢复跟随全局）或具体模型名；留空则在主备之间切换"},
			},
		},
		Handler: func(_ context.Context, tc tools.ToolContext, rawArgs string) tools.ToolResult {
			var args struct {
				Action string `json:"action"`
				Scope  string `json:"scope"`
				Target string `json:"target"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			scope := strings.ToLower(strings.TrimSpace(args.Scope))
			if scope == "" {
				scope = "chat"
			}
			if args.Action == "switch" {
				if !tc.IsMaster {
					return tools.ToolResult{Success: false, Error: "forbidden", Content: "只有主人才能切换模型。"}
				}
				target := strings.TrimSpace(args.Target)
				if scope == "global" || tc.ChatID == "" {
					next := target
					if next == "" {
						if client.ActiveRoute().Profile == "backup" {
							next = "main"
						} else {
							next = "backup"
						}
					}
					cfg.SetActiveProfile(next)
				} else {
					next := target
					if next == "" {
						if client.ActiveRouteForChat(tc.ChatID).Profile == "backup" {
							next = "main"
						} else {
							next = "backup"
						}
					}
					if err := cfg.SetChatProfile(tc.ChatID, next); err != nil {
						return tools.ToolResult{Success: false, Error: err.Error(), Content: "保存当前会话模型失败：" + err.Error()}
					}
				}
				client.ResetCircuitBreaker()
			}
			r := client.ActiveRouteForChat(tc.ChatID)
			scopeLabel := "跟随全局"
			if cfg.ChatProfile(tc.ChatID) != "" {
				scopeLabel = "本会话独立"
			}
			return tools.ToolResult{
				Success: true,
				Content: fmt.Sprintf("当前会话模型：%s（%s, profile=%s）", r.Model, scopeLabel, r.Profile),
			}
		},
	})
}
