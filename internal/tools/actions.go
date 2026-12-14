package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/gateway"
	"AstrumYouye/internal/llm"
	"AstrumYouye/internal/memory"
)

var imgShortTagRe = regexp.MustCompile(`(?i)\[img:\d+\]`)

// ActionDeps 汇聚动作类工具所需的网关、存储与安全开关。
type ActionDeps struct {
	Config      *config.Config
	Gateway     *gateway.OneBotGateway
	Memory      *memory.Store
	ImageStore  *ImageIndexStore
	LLMClient   *llm.Client
	ProjectRoot string
	NoNapCat    bool
}

// RegisterActionTools 注册画图（含强制自设参考图）、发图/发文件、戳一戳、记忆用户画像、定时提醒、打卡/点赞与仅限主人的 Shell 工具。
func RegisterActionTools(reg *Registry, deps ActionDeps) {
	// 1. generate_image（1:1 复刻强制自设图 assets/youye/1.jpg、群友人设图、自动参考图与 /images/edits multipart 图生图）
	reg.Register(Spec{
		Name:        "generate_image",
		Description: "根据画面描述生成或编辑图片，自动强制附带幽夜自设参考图/群友人设图走图生图，保存到 output 目录并自动发送到当前聊天。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"prompt":      map[string]any{"type": "string", "description": "详细的画面描述（含风格、人物外貌、光线、构图）"},
				"size":        map[string]any{"type": "string", "description": "分辨率，默认 1024x1024"},
				"image_paths": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "可选：参考图路径或 [img:XXX] 索引列表（最多 4 张）"},
				"target_user": map[string]any{"type": "string", "description": "可选：要画某位群友的自设形象时传对方 QQ 号或昵称，自动附带其人设图"},
			},
			"required": []string{"prompt"},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			return runGenerateImage(ctx, deps, tc, rawArgs)
		},
	})

	// 2. send_qq_file（支持图片、[img:XXX] 索引、以及下载的歌曲/音频/普通文件，经白名单目录 + 防火墙发送）
	reg.Register(Spec{
		Name:        "send_qq_file",
		Description: "发送项目白名单目录（output / assets / data/stickers / data/image_store）中的本地图片、音频或文件到当前聊天，支持 [img:XXX] 索引。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"file_path": map[string]any{"type": "string", "description": "相对或绝对文件路径，或 [img:XXX] 索引"},
			},
			"required": []string{"file_path"},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			if deps.NoNapCat || deps.Gateway == nil || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
				return ToolResult{Success: false, Error: "sandbox_mode", Content: "当前处于沙盒模式，不向 QQ 发送文件。"}
			}
			var args struct {
				FilePath string `json:"file_path"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			target := strings.TrimSpace(args.FilePath)
			if deps.ImageStore != nil {
				if idxPath := deps.ImageStore.Resolve(tc.ChatID, target); idxPath != "" {
					target = idxPath
				}
			}
			resolved, err := resolveSafeProjectFile(deps.ProjectRoot, target)
			if err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "拒绝发送该路径：" + err.Error()}
			}
			ext := strings.ToLower(filepath.Ext(resolved))
			switch ext {
			case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp":
				if err := deps.Gateway.SendLocalImage(ctx, tc.ChatID, tc.Mode, resolved, 0); err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "发送图片失败：" + err.Error()}
				}
				return ToolResult{Success: true, Content: "图片已发送：" + filepath.Base(resolved)}
			default:
				if err := deps.Gateway.SendLocalFile(ctx, tc.ChatID, tc.Mode, resolved, filepath.Base(resolved)); err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "发送文件失败：" + err.Error()}
				}
				return ToolResult{Success: true, Content: "文件已发送：" + filepath.Base(resolved)}
			}
		},
	})

	// 2b. list_recent_images（查看本会话近期 [img:XXX] 短图片索引，方便改图/发说说/发图精准引用）
	reg.Register(Spec{
		Name:        "list_recent_images",
		Description: "列出当前会话最近入站或生成的图片短索引（如 [img:001]、[img:002]），方便在画图参考、发说说或发文件时直接引用，避免拼错路径。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"limit": map[string]any{"type": "integer", "description": "返回最近几张，默认 10"},
			},
		},
		Handler: func(_ context.Context, tc ToolContext, rawArgs string) ToolResult {
			if deps.ImageStore == nil {
				return ToolResult{Success: false, Error: "no_image_store", Content: "图片索引库未就绪"}
			}
			var args struct {
				Limit int `json:"limit"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			items := deps.ImageStore.ListRecent(tc.ChatID, args.Limit)
			if len(items) == 0 {
				return ToolResult{Success: true, Content: "当前会话最近还没有记录图片索引。"}
			}
			var lines []string
			for _, it := range items {
				lines = append(lines, fmt.Sprintf("- %s | %s | %s (%s)", it.Tag, it.Source, filepath.Base(it.Path), it.CreatedAt.Format("15:04:05")))
			}
			return ToolResult{Success: true, Content: "本会话近期图片索引（从新到旧）：\n" + strings.Join(lines, "\n")}
		},
	})

	// 3. poke_user（群聊/私聊戳一戳，支持填 QQ 号或群友昵称/外号，经出站防火墙校验）
	reg.Register(Spec{
		Name:        "poke_user",
		Description: "在当前群聊或私聊里戳一戳指定 QQ 号或昵称/外号的群友或主人。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"user_id": map[string]any{"type": "string", "description": "目标 QQ 号（群聊里也可直接填群友昵称、群名片或外号）"},
			},
			"required": []string{"user_id"},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			if deps.NoNapCat || deps.Gateway == nil || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
				return ToolResult{Success: true, Content: "（沙盒模式模拟戳了戳对方）"}
			}
			if deps.Gateway.AllowSend != nil && !deps.Gateway.AllowSend(tc.ChatID, tc.Mode) {
				return ToolResult{Success: false, Error: "firewall", Content: "出站防火墙拦截了本次戳一戳"}
			}
			var args struct {
				UserID any `json:"user_id"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			rawTarget := formatAnyIDString(args.UserID)
			uid, err := parseAnyInt64(args.UserID)
			if (err != nil || uid <= 0) && tc.Mode == "group" {
				if gid, gerr := strconv.ParseInt(tc.ChatID, 10, 64); gerr == nil && gid > 0 {
					if matched, merr := resolveMemberInGroup(ctx, deps, gid, rawTarget); merr == nil && len(matched) > 0 {
						uid = matched[0].Member.UserID
						err = nil
					}
				}
			}
			if err != nil || uid <= 0 {
				return ToolResult{Success: false, Error: "invalid_user_id", Content: "没找到对应的目标 QQ 号，可以先调用 list_group_members 查一下名单"}
			}
			action := "friend_poke"
			params := map[string]any{"user_id": uid}
			if tc.Mode == "group" {
				gid, err := strconv.ParseInt(tc.ChatID, 10, 64)
				if err != nil {
					return ToolResult{Success: false, Error: "invalid_group_id", Content: "无效群号"}
				}
				action = "send_poke"
				params["group_id"] = gid
			}
			if resp, err := deps.Gateway.Call(ctx, action, params, 8*time.Second); err != nil || (resp.Status != "ok" && resp.Retcode != 0) {
				// 兜底尝试 group_poke / friend_poke
				fallbackAction := "friend_poke"
				if tc.Mode == "group" {
					fallbackAction = "group_poke"
				}
				if fallbackAction != action {
					if resp2, err2 := deps.Gateway.Call(ctx, fallbackAction, params, 8*time.Second); err2 == nil && (resp2.Status == "ok" || resp2.Retcode == 0) {
						return ToolResult{Success: true, Content: fmt.Sprintf("已经戳了戳 %d 啦！", uid)}
					}
				}
				errMsg := "接口返回失败"
				if err != nil {
					errMsg = err.Error()
				} else {
					errMsg = fmt.Sprintf("status=%s retcode=%d", resp.Status, resp.Retcode)
				}
				return ToolResult{Success: false, Error: errMsg, Content: "戳一戳失败：" + errMsg}
			}
			return ToolResult{Success: true, Content: fmt.Sprintf("已经戳了戳 %d 啦！", uid)}
		},
	})

	// 3b. list_group_members & at_group_member（群成员名单查看 + 智能查 QQ 艾特）
	registerGroupMemberTools(reg, deps)

	// 3b2. recall_my_message（撤回幽夜自己刚发出的消息，严格限定本会话且仅限自己发出的消息）
	reg.Register(Spec{
		Name:        "recall_my_message",
		Description: "撤回幽夜自己在本会话中刚发出的消息（文字、表情包、图片或文件均可；仅限自己发出的消息，通常需在 2 分钟内）。适合发错图/发错话、主人让你撤回、或说完羞耻话害羞撤回时使用。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":     map[string]any{"type": "string", "enum": []string{"recall", "list"}, "description": "recall=立即撤回（默认），list=查看最近自己发出的可撤回消息列表"},
				"message_id": map[string]any{"type": "string", "description": "可选：指定要撤回的某条消息 ID（不填则撤回最近发出的）"},
				"count":      map[string]any{"type": "integer", "description": "可选：连续撤回最近几条自己发的消息（1~3，默认 1）"},
				"keyword":    map[string]any{"type": "string", "description": "可选：按内容关键词匹配并撤回最近对应那条自己发的消息（如“表情包”“图片”或正文片段）"},
			},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			if deps.NoNapCat || deps.Gateway == nil || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
				return ToolResult{Success: true, Content: "（沙盒模式模拟撤回了刚才发出的消息）"}
			}
			var args struct {
				Action    string `json:"action"`
				MessageID any    `json:"message_id"`
				Count     int    `json:"count"`
				Keyword   string `json:"keyword"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			act := strings.ToLower(strings.TrimSpace(args.Action))
			if act == "" {
				act = "recall"
			}

			recent := deps.Gateway.ListSentMessages(tc.ChatID, 15)
			if act == "list" {
				if len(recent) == 0 {
					return ToolResult{Success: true, Content: "本会话最近没有记录到幽夜自己发出的可撤回消息。"}
				}
				var lines []string
				for _, m := range recent {
					age := int(time.Since(m.SentAt).Seconds())
					hint := fmt.Sprintf("%d秒前", age)
					if age > 120 {
						hint = fmt.Sprintf("%d分%d秒前，可能已超QQ两分钟撤回时限", age/60, age%60)
					}
					lines = append(lines, fmt.Sprintf("- id=%d | %s | %s (%s)", m.MessageID, m.Kind, m.Preview, hint))
				}
				return ToolResult{Success: true, Content: "本会话最近自己发出的消息（从新到旧）：\n" + strings.Join(lines, "\n")}
			}

			if len(recent) == 0 {
				return ToolResult{Success: false, Error: "no_sent_messages", Content: "本会话里最近没有记录到我刚发出的可撤回消息（可能重启前发的或已经撤回过了）。"}
			}

			var targets []gateway.SentMessage
			if mid, err := parseAnyInt64(args.MessageID); err == nil && mid != 0 {
				for _, m := range recent {
					if m.MessageID == mid {
						targets = append(targets, m)
						break
					}
				}
				if len(targets) == 0 {
					return ToolResult{Success: false, Error: "not_own_message", Content: fmt.Sprintf("没在本会话自己刚发的消息里找到 id=%d，只能撤回幽夜自己刚发的消息哦。", mid)}
				}
			} else if kw := strings.ToLower(strings.TrimSpace(args.Keyword)); kw != "" {
				wantCount := args.Count
				if wantCount <= 0 {
					wantCount = 1
				}
				if wantCount > 3 {
					wantCount = 3
				}
				for _, m := range recent {
					if strings.Contains(strings.ToLower(m.Preview), kw) || strings.Contains(strings.ToLower(m.Kind), kw) {
						targets = append(targets, m)
						if len(targets) >= wantCount {
							break
						}
					}
				}
				if len(targets) == 0 {
					return ToolResult{Success: false, Error: "keyword_not_found", Content: fmt.Sprintf("最近自己发的消息里没有匹配「%s」的条目，可以先用 action=list 看一眼。", args.Keyword)}
				}
			} else {
				wantCount := args.Count
				if wantCount <= 0 {
					wantCount = 1
				}
				if wantCount > 3 {
					wantCount = 3
				}
				if wantCount > len(recent) {
					wantCount = len(recent)
				}
				targets = recent[:wantCount]
			}

			var okLines []string
			var errLines []string
			for _, t := range targets {
				recalled, err := deps.Gateway.RecallOwnMessage(ctx, tc.ChatID, tc.Mode, t.MessageID)
				if err != nil {
					age := int(time.Since(t.SentAt).Seconds())
					extra := ""
					if age > 120 {
						extra = "（可能已超过 QQ 两分钟撤回时限）"
					}
					errLines = append(errLines, fmt.Sprintf("id=%d「%s」撤回失败：%v%s", t.MessageID, t.Preview, err, extra))
					continue
				}
				okLines = append(okLines, fmt.Sprintf("id=%d「%s」", recalled.MessageID, recalled.Preview))
			}
			if len(okLines) == 0 {
				return ToolResult{Success: false, Error: "recall_failed", Content: strings.Join(errLines, "；")}
			}
			msg := "已经撤回啦：" + strings.Join(okLines, "、")
			if len(errLines) > 0 {
				msg += "；另外：" + strings.Join(errLines, "；")
			}
			return ToolResult{Success: true, Content: msg}
		},
	})

	// 3c. inspect_group_memory（仅限主人私聊专属跨群记忆查看，四重物理隔离）
	registerMasterMemoryTool(reg, deps)

	// 3d. send_markdown_card（幽夜专属 Markdown 手账卡片渲染发图）
	registerMarkdownCardTool(reg, deps)

	// 4. remember_user_profile（实时沉淀群友/主人喜好、忌口、生日、特征及自设/人设参考图进 SQLite）
	reg.Register(Spec{
		Name:        "remember_user_profile",
		Description: "把群友或主人的重要信息（生日、喜好、忌口、特点、事实，以及自设/人设参考图 [img:XXX]）长期记入 SQLite 档案与自设图库（供画图自动图生图联动）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"user_id":       map[string]any{"type": "string", "description": "对方 QQ 号（如只知道昵称也可先填昵称，自动匹配本群档案）"},
				"name":          map[string]any{"type": "string", "description": "对方昵称"},
				"birthday":      map[string]any{"type": "string", "description": "可选：生日 MM-DD"},
				"preference":    map[string]any{"type": "string", "description": "可选：新增一条喜好"},
				"dislike":       map[string]any{"type": "string", "description": "可选：新增一条忌口/雷点"},
				"fact":          map[string]any{"type": "string", "description": "可选：新增一条印象或事实"},
				"persona_image": map[string]any{"type": "string", "description": "可选：要存入该用户「自设/人设参考图库」的图片索引（如 [img:007]）或本地路径"},
				"persona_note":  map[string]any{"type": "string", "description": "可选：自设参考图备注/外貌标签（如 黑发红瞳三视图）"},
			},
			"required": []string{"user_id"},
		},
		Handler: func(_ context.Context, tc ToolContext, rawArgs string) ToolResult {
			if deps.Memory == nil {
				return ToolResult{Success: false, Error: "no_memory", Content: "记忆库未就绪"}
			}
			var args struct {
				UserID       string `json:"user_id"`
				Name         string `json:"name"`
				Birthday     string `json:"birthday"`
				Preference   string `json:"preference"`
				Dislike      string `json:"dislike"`
				Fact         string `json:"fact"`
				PersonaImage string `json:"persona_image"`
				PersonaNote  string `json:"persona_note"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			uid := strings.TrimSpace(args.UserID)
			name := strings.TrimSpace(args.Name)
			if uid == "" && name == "" {
				return ToolResult{Success: false, Error: "missing_user_id", Content: "缺少用户 QQ 号或昵称"}
			}
			scope := "group:" + tc.ChatID
			if tc.Mode != "group" {
				scope = "private:" + tc.ChatID
			}

			var p memory.UserProfile
			foundOld := false
			if list, err := deps.Memory.ListProfiles(scope, 300); err == nil {
				// 优先按 QQ 精确匹配，其次按昵称/别名匹配（防模型把昵称填进 user_id 或漏填 QQ）
				for _, old := range list {
					if uid != "" && old.UserID == uid {
						p = old
						foundOld = true
						break
					}
				}
				if !foundOld {
					matchName := name
					if matchName == "" {
						matchName = uid
					}
					low := strings.ToLower(matchName)
					for _, old := range list {
						if strings.ToLower(strings.TrimSpace(old.PrimaryName)) == low ||
							(len([]rune(low)) >= 2 && strings.Contains(strings.ToLower(old.PrimaryName), low)) {
							p = old
							uid = old.UserID
							foundOld = true
							break
						}
						for _, al := range old.Aliases {
							if strings.ToLower(strings.TrimSpace(al)) == low {
								p = old
								uid = old.UserID
								foundOld = true
								break
							}
						}
						if foundOld {
							break
						}
					}
				}
			}
			if !foundOld {
				if uid == "" {
					uid = "name:" + name
				}
				p = memory.UserProfile{
					ProfileKey:       scope + ":" + uid,
					UserID:           uid,
					Scope:            scope,
					PrimaryName:      name,
					Birthday:         strings.TrimSpace(args.Birthday),
					InteractionCount: 1,
					LastSeen:         time.Now().Format("2006-01-02 15:04:05"),
				}
			} else {
				if name != "" {
					p.PrimaryName = name
				}
				if args.Birthday != "" {
					p.Birthday = strings.TrimSpace(args.Birthday)
				}
				p.InteractionCount++
				p.LastSeen = time.Now().Format("2006-01-02 15:04:05")
			}

			appendUnique := func(sl []string, v string) []string {
				v = strings.TrimSpace(v)
				if v == "" {
					return sl
				}
				for _, ex := range sl {
					if ex == v {
						return sl
					}
				}
				return append(sl, v)
			}
			p.Preferences = appendUnique(p.Preferences, args.Preference)
			p.Dislikes = appendUnique(p.Dislikes, args.Dislike)
			p.Facts = appendUnique(p.Facts, args.Fact)

			// 自动解析并永久落盘自设/人设参考图：支持显式 persona_image，也兜底识别 fact 中夹带的 [img:XXX]
			imgRef := strings.TrimSpace(args.PersonaImage)
			if imgRef == "" && args.Fact != "" {
				if m := imgShortTagRe.FindString(args.Fact); m != "" {
					for _, kw := range []string{"自设", "人设", "三视图", "立绘", "参考图", "形象", "档案"} {
						if strings.Contains(args.Fact, kw) {
							imgRef = m
							break
						}
					}
				}
			}
			personaSavedNote := ""
			if imgRef != "" {
				srcPath := ""
				if deps.ImageStore != nil {
					srcPath = deps.ImageStore.Resolve(tc.ChatID, imgRef)
				}
				if srcPath == "" {
					if safePath, sErr := resolveSafeProjectFile(deps.ProjectRoot, imgRef); sErr == nil {
						srcPath = safePath
					} else {
						personaSavedNote = "（安全拦截：自设图只允许使用近期图片索引 [img:XXX] 或项目图库目录内的图片文件）"
					}
				}
				if srcPath != "" {
					if data, rErr := os.ReadFile(srcPath); rErr == nil && len(data) > 0 {
						var ext string
						switch http.DetectContentType(data) {
						case "image/png":
							ext = ".png"
						case "image/jpeg":
							ext = ".jpg"
						case "image/gif":
							ext = ".gif"
						case "image/webp":
							ext = ".webp"
						}
						if ext == "" {
							personaSavedNote = "（安全拦截：该文件不是有效图片，无法存为自设参考图）"
						} else {
							safeUID := strings.NewReplacer(":", "_", "/", "_", "\\", "_", " ", "_").Replace(uid)
							relPath := filepath.ToSlash(filepath.Join("data", "user_personas", fmt.Sprintf("%s_%d%s", safeUID, time.Now().UnixNano(), ext)))
							absPath := filepath.Join(deps.ProjectRoot, filepath.FromSlash(relPath))
							if deps.ProjectRoot == "" {
								absPath = filepath.FromSlash(relPath)
							}
							_ = os.MkdirAll(filepath.Dir(absPath), 0o755)
							if wErr := os.WriteFile(absPath, data, 0o644); wErr == nil {
								note := strings.TrimSpace(args.PersonaNote)
								if note == "" {
									note = strings.TrimSpace(args.Fact)
									if len([]rune(note)) > 36 {
										note = string([]rune(note)[:36]) + "…"
									}
								}
								if note == "" {
									note = "群聊归档自设图"
								}
								p.PersonaImages = append(p.PersonaImages, memory.PersonaImage{
									ID:      fmt.Sprintf("pi_%d", time.Now().UnixNano()),
									Path:    relPath,
									Note:    note,
									AddedAt: time.Now().Format("2006-01-02 15:04"),
								})
								personaSavedNote = fmt.Sprintf("（自设参考图已永久入库至 %s，共 %d 张，画图时自动图生图联动）", relPath, len(p.PersonaImages))
							}
						}
					}
				}
			}

			if err := deps.Memory.UpsertProfile(p); err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "更新档案失败：" + err.Error()}
			}
			return ToolResult{Success: true, Content: "已经认真记进档案本里啦！" + personaSavedNote}
		},
	})

	// 4b. record_group_jargon（当群友科普本群黑话/内部梗时，幽夜当场记入本群 SQLite 黑话库）
	reg.Register(Spec{
		Name:        "record_group_jargon",
		Description: "当群友解释或科普某个本群专属黑话、内部梗或外号简称时，立刻把它记入本群黑话库（严格按群隔离，不会串到其他群）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"term":    map[string]any{"type": "string", "description": "黑话或群梗词条（2-16字）"},
				"meaning": map[string]any{"type": "string", "description": "清晰简短的释义"},
			},
			"required": []string{"term", "meaning"},
		},
		Handler: func(_ context.Context, tc ToolContext, rawArgs string) ToolResult {
			if tc.Mode != "group" {
				return ToolResult{Success: false, Error: "group_only", Content: "群黑话只能在群聊里记录哦。"}
			}
			if deps.Memory == nil {
				return ToolResult{Success: false, Error: "no_memory", Content: "记忆库未就绪"}
			}
			var args struct {
				Term    string `json:"term"`
				Meaning string `json:"meaning"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			term := strings.TrimSpace(args.Term)
			meaning := strings.TrimSpace(args.Meaning)
			if len([]rune(term)) < 2 || len([]rune(meaning)) < 2 {
				return ToolResult{Success: false, Error: "invalid_args", Content: "词条和释义都不能为空哦"}
			}
			_, _, err := deps.Memory.UpsertJargonAuto(tc.ChatID, term, meaning, true)
			if err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "记录群黑话失败：" + err.Error()}
			}
			return ToolResult{Success: true, Content: fmt.Sprintf("记住啦！本群黑话「%s」= %s。", term, meaning)}
		},
	})

	// 5. set_reminder（轻量进程内定时提醒，到点通过防火墙发回原会话）
	reg.Register(Spec{
		Name:        "set_reminder",
		Description: "设置一个定时提醒，在指定秒数或分钟后自动提醒当前会话。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"delay_seconds": map[string]any{"type": "integer", "description": "延迟秒数（10 到 86400）"},
				"message":       map[string]any{"type": "string", "description": "到点提醒的内容"},
			},
			"required": []string{"delay_seconds", "message"},
		},
		Handler: func(_ context.Context, tc ToolContext, rawArgs string) ToolResult {
			var args struct {
				DelaySeconds int    `json:"delay_seconds"`
				Message      string `json:"message"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			if args.DelaySeconds < 5 || args.DelaySeconds > 86400 {
				return ToolResult{Success: false, Error: "invalid_delay", Content: "提醒时长需在 5 秒到 24 小时之间"}
			}
			msg := strings.TrimSpace(args.Message)
			if msg == "" {
				return ToolResult{Success: false, Error: "missing_message", Content: "提醒内容不能为空"}
			}
			if deps.Gateway != nil && !deps.NoNapCat && !strings.HasPrefix(tc.ChatID, "webui_sandbox") {
				chatID, mode := tc.ChatID, tc.Mode
				time.AfterFunc(time.Duration(args.DelaySeconds)*time.Second, func() {
					_ = deps.Gateway.SendText(context.Background(), chatID, mode, "⏰ 幽夜定时提醒："+msg)
				})
			}
			due := time.Now().Add(time.Duration(args.DelaySeconds) * time.Second).Format("15:04:05")
			return ToolResult{Success: true, Content: fmt.Sprintf("记好啦！会在 %s（%d 秒后）提醒你：%s", due, args.DelaySeconds, msg)}
		},
	})

	// 6. run_bash（严格仅限主人私聊/授权群调用，沙盒禁跑，20 秒超时 + 输出截断）
	reg.Register(Spec{
		Name:        "run_bash",
		Description: "仅限主人使用：在宿主机执行只读/诊断类 Shell 命令（20 秒超时）。非主人调用将被拒绝。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{"type": "string", "description": "要执行的命令"},
			},
			"required": []string{"command"},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			if !tc.IsMaster {
				return ToolResult{Success: false, Error: "forbidden", Content: "只有主人才能让我执行系统命令哦！"}
			}
			if tc.BatchHasNonMaster {
				return ToolResult{Success: false, Error: "mixed_batch_forbidden", Content: "当前防抖窗口混有其他群友的消息，为防误触命令，请主人单独发一条或私聊我执行~"}
			}
			if deps.NoNapCat || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
				return ToolResult{Success: false, Error: "sandbox_blocked", Content: "纯沙盒模式已禁用宿主机 Shell 命令执行。"}
			}
			var args struct {
				Command string `json:"command"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			cmdStr := strings.TrimSpace(args.Command)
			if cmdStr == "" {
				return ToolResult{Success: false, Error: "empty_command", Content: "命令不能为空"}
			}
			execCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			var cmd *exec.Cmd
			if runtime.GOOS == "windows" {
				cmd = exec.CommandContext(execCtx, "powershell", "-NoProfile", "-Command", cmdStr)
			} else {
				cmd = exec.CommandContext(execCtx, "bash", "-c", cmdStr)
			}
			cmd.Dir = deps.ProjectRoot
			out, err := cmd.CombinedOutput()
			txt := strings.TrimSpace(string(out))
			if r := []rune(txt); len(r) > 2000 {
				txt = string(r[:2000]) + "\n…（输出已截断）"
			}
			if err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: fmt.Sprintf("命令退出异常 (%v)：\n%s", err, txt)}
			}
			if txt == "" {
				txt = "(无输出，执行成功)"
			}
			return ToolResult{Success: true, Content: txt}
		},
	})

	registerAudioInspectTool(reg, deps)
}

var allowedSendFileRoots = []string{
	"output",
	"assets",
	"data/stickers",
	"data/sticker_packs",
	"data/user_personas",
	"data/image_store",
	"workspace",
}

func resolveSafeProjectFile(projectRoot, raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", fmt.Errorf("路径为空")
	}
	absRoot, err := filepath.Abs(projectRoot)
	if err != nil {
		return "", err
	}
	var full string
	if filepath.IsAbs(p) {
		full = filepath.Clean(p)
	} else {
		full = filepath.Clean(filepath.Join(absRoot, filepath.FromSlash(strings.TrimPrefix(p, "./"))))
	}
	rel, err := filepath.Rel(absRoot, full)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("禁止访问项目根目录之外的文件")
	}
	relSlash := filepath.ToSlash(rel)
	allowed := false
	for _, root := range allowedSendFileRoots {
		if strings.HasPrefix(relSlash, root+"/") {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", fmt.Errorf("仅允许发送 output / assets / data/stickers 等白名单目录内的文件")
	}
	if _, err := os.Stat(full); err != nil {
		return "", fmt.Errorf("文件不存在")
	}
	return full, nil
}
