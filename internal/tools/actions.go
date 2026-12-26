package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/gateway"
	"AstrumYouye/internal/llm"
	"AstrumYouye/internal/media"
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
		Description: "根据画面描述生成或编辑图片，自动强制附带幽夜自设参考图/群友人设图走图生图，保存到 output 目录并自动发送到当前聊天。动笔前请填 ack_text 先自然应一声让对方知道你开工了。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"prompt":      map[string]any{"type": "string", "description": "简短具象、全正面的画面描述（建议60~150字，只写看得见的画风材质、构图与各部位颜色，少写抽象规则与否定词）。做「照着原图换角色/梗图二创」时，明确逐部位写出怎么替换：原图保留什么画风/轮廓/五官/文字，主体肤色、眼圈/瞳色、发色（如幽夜务必写纯黑色头发）、发型头饰分别替换成什么"},
				"ack_text":    map[string]any{"type": "string", "description": "动笔前立刻发给聊天室的一句简短自然应答（8~28字，贴合幽夜口吻并点明正在画/改什么，如「好呀，只把「猫」换成「幽」这就改~」），不带[MEME:]"},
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

	// 2b. read_received_file（全员可用、不受混批限制的安全沙盒只读工具：专读 output/received_files/ 下群友/主人发来的文档）
	reg.Register(Spec{
		Name:        "read_received_file",
		Description: "安全只读查看聊天中收到的文件（output/received_files/ 目录下，全员与多人聊天混批均可用，无需 run_bash）：自动解析 Word(.docx)、Excel(.xlsx)、PPT(.pptx)、PDF(.pdf)、文本/代码与压缩包目录，支持按 offset 分页继续读取超长正文；file_path 留空可列出最近收到的文件。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"file_path": map[string]any{"type": "string", "description": "output/received_files/ 下的相对路径或文件名关键词（留空则列出最近收到的文件）"},
				"offset":    map[string]any{"type": "integer", "description": "可选：起始字符偏移量（用于翻页阅读超长文档，默认 0）"},
				"max_chars": map[string]any{"type": "integer", "description": "可选：本次最多返回字符数（默认 8000，上限 16000）"},
			},
		},
		Handler: func(ctx context.Context, _ ToolContext, rawArgs string) ToolResult {
			var args struct {
				FilePath string `json:"file_path"`
				Offset   int    `json:"offset"`
				MaxChars int    `json:"max_chars"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			baseDir, err := receivedFilesRoot(deps.ProjectRoot)
			if err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "读取接收文件目录失败：" + err.Error()}
			}
			query := strings.TrimSpace(args.FilePath)
			if query == "" {
				listing := listRecentReceivedFiles(baseDir, 15)
				if listing == "" {
					return ToolResult{Success: true, Content: "当前还没有收到并保存的聊天文件。"}
				}
				return ToolResult{Success: true, Content: "最近收到的聊天文件（可传文件名或路径调用 read_received_file 查看）：\n" + listing}
			}

			resolved, relName, err := resolveSafeReceivedFile(baseDir, query)
			if err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "无法读取该文件：" + err.Error()}
			}
			txt, kind, err := media.ExtractDocumentText(ctx, resolved)
			if err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: fmt.Sprintf("解析 %s 失败：%v", relName, err)}
			}
			if strings.TrimSpace(txt) == "" {
				return ToolResult{Success: true, Content: fmt.Sprintf("【%s】%s 的正文为空。", kind, relName)}
			}

			maxChars := args.MaxChars
			if maxChars <= 0 {
				maxChars = 8000
			}
			if maxChars > 16000 {
				maxChars = 16000
			}
			offset := args.Offset
			if offset < 0 {
				offset = 0
			}
			runes := []rune(txt)
			total := len(runes)
			if offset >= total {
				return ToolResult{Success: true, Content: fmt.Sprintf("【%s】%s 正文共 %d 字，已读到末尾（offset=%d）。", kind, relName, total, offset)}
			}
			end := offset + maxChars
			if end > total {
				end = total
			}
			chunk := string(runes[offset:end])
			header := fmt.Sprintf("【%s】%s（第 %d~%d 字 / 共 %d 字）\n", kind, relName, offset+1, end, total)
			footer := ""
			if end < total {
				footer = fmt.Sprintf("\n…（后文还有 %d 字，可继续调用 read_received_file 并传 offset=%d 翻页查看）", total-end, end)
			}
			return ToolResult{Success: true, Content: header + chunk + footer}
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

	// 3b1. send_private_msg（主动发送 QQ 私信：主人可发任意目标，普通群友仅可发给发话者本人且带 30 秒冷却，支持群临时会话兜底）
	var pmCooldownMu sync.Mutex
	pmLastSent := map[int64]time.Time{}
	reg.Register(Spec{
		Name:        "send_private_msg",
		Description: "主动向指定 QQ 发送一条私聊消息（支持填 QQ 号、群昵称/名片，或留空表示发给当前发话者本人；群聊中若对方非好友会自动尝试群临时会话）。权限规则：主人可指定发给任意群友或自己；普通群友为防骚扰第三人，仅允许请求私发给发话者本人。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"user_id": map[string]any{"type": "string", "description": "目标 QQ 号或群昵称/群名片；留空或填「我/自己」表示发给当前发话者本人；填「主人」表示发给主人"},
				"message": map[string]any{"type": "string", "description": "要发送的私聊正文内容（纯文本，不要带多余前缀）"},
			},
			"required": []string{"message"},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			var args struct {
				UserID  any    `json:"user_id"`
				Message string `json:"message"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			msg := strings.TrimSpace(args.Message)
			if msg == "" {
				return ToolResult{Success: false, Error: "empty_message", Content: "私信正文不能为空"}
			}
			maxLen := 600
			if tc.IsMaster {
				maxLen = 1200
			}
			if len([]rune(msg)) > maxLen {
				return ToolResult{Success: false, Error: "message_too_long", Content: fmt.Sprintf("私信内容过长（最多 %d 字）", maxLen)}
			}

			rawTarget := strings.TrimSpace(formatAnyIDString(args.UserID))
			var uid int64
			var targetLabel string
			var gid int64
			if tc.Mode == "group" {
				gid, _ = strconv.ParseInt(tc.ChatID, 10, 64)
			}

			lowerTarget := strings.ToLower(rawTarget)
			switch {
			case rawTarget == "" || rawTarget == "我" || rawTarget == "自己" || rawTarget == "本人" || lowerTarget == "me" || lowerTarget == "self":
				uid = tc.UserID
			case (rawTarget == "主人" || lowerTarget == "master") && deps.Config != nil && deps.Config.GetMasterQQ() > 0:
				uid = deps.Config.GetMasterQQ()
				targetLabel = "主人"
			default:
				parsed, perr := parseAnyInt64(args.UserID)
				if perr == nil && parsed > 0 {
					uid = parsed
				} else if gid > 0 {
					if matched, merr := resolveMemberInGroup(ctx, deps, gid, rawTarget); merr == nil && len(matched) > 0 {
						uid = matched[0].Member.UserID
						targetLabel = strings.TrimSpace(matched[0].Member.Card)
						if targetLabel == "" {
							targetLabel = strings.TrimSpace(matched[0].Member.Nickname)
						}
					}
				}
			}
			if uid <= 0 {
				return ToolResult{Success: false, Error: "invalid_user_id", Content: "没找到对应的目标 QQ 号，可以先调用 list_group_members 查一下群成员名单"}
			}
			if deps.Config != nil && deps.Config.Connection.QQ > 0 && uid == deps.Config.Connection.QQ {
				return ToolResult{Success: false, Error: "cannot_dm_self", Content: "不能给自己发私信哦"}
			}

			// 权限分层校验：主人全开放；普通群友仅允许私发给本人，严防借机器人骚扰第三方
			if !tc.IsMaster {
				if tc.UserID <= 0 || uid != tc.UserID {
					return ToolResult{
						Success: false,
						Error:   "permission_denied",
						Content: "为防止骚扰其他群友，普通群友目前只允许让我给你本人发私信；主动给别人发私信需要主人亲自确认。",
					}
				}
				pmCooldownMu.Lock()
				last := pmLastSent[tc.UserID]
				if !last.IsZero() && time.Since(last) < 30*time.Second {
					remain := int((30*time.Second - time.Since(last)).Seconds()) + 1
					pmCooldownMu.Unlock()
					return ToolResult{
						Success: false,
						Error:   "rate_limited",
						Content: fmt.Sprintf("刚给你发过私信啦，等 %d 秒后再试吧。", remain),
					}
				}
				pmCooldownMu.Unlock()
			}

			if deps.NoNapCat || deps.Gateway == nil || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
				if !tc.IsMaster {
					pmCooldownMu.Lock()
					pmLastSent[tc.UserID] = time.Now()
					pmCooldownMu.Unlock()
				}
				return ToolResult{Success: true, Content: fmt.Sprintf("（沙盒模式模拟已向 %d 发送私信：%s）", uid, msg)}
			}

			mid, usedTemp, err := deps.Gateway.SendPrivateMessage(ctx, uid, gid, msg)
			if err != nil {
				return ToolResult{
					Success: false,
					Error:   err.Error(),
					Content: fmt.Sprintf("给 %d 发私信失败（%v）。如果对方不是好友，可能是 QQ 拦截了陌生人临时会话，需要对方先加好友或先私聊发一句话。", uid, err),
				}
			}
			if !tc.IsMaster {
				pmCooldownMu.Lock()
				pmLastSent[tc.UserID] = time.Now()
				pmCooldownMu.Unlock()
			}
			via := "好友私聊"
			if usedTemp {
				via = "群临时会话"
			}
			who := fmt.Sprintf("%d", uid)
			if targetLabel != "" {
				who = fmt.Sprintf("%s(%d)", targetLabel, uid)
			}
			return ToolResult{
				Success: true,
				Content: fmt.Sprintf("已通过%s向 %s 发送私信（msg_id=%d）。", via, who, mid),
			}
		},
	})

	// 3b1b. set_qq_avatar（仅限主人：调用 NapCat set_qq_avatar 修改幽夜自己的 QQ 头像，支持 [img:XXX] 索引与白名单本地图）
	reg.Register(Spec{
		Name:        "set_qq_avatar",
		Description: "仅限主人使用：修改幽夜自己的 QQ 头像。支持传入聊天中的图片索引（如 [img:001]）、刚画好的图片路径（output/...）或项目白名单目录本地图片（assets/... / data/...）。非主人调用会被拒绝。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"image_path": map[string]any{"type": "string", "description": "要设为 QQ 头像的图片索引（如 [img:001]）或项目白名单目录内的本地图片路径（如 output/xxx.png、assets/youye/1.jpg）"},
			},
			"required": []string{"image_path"},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			if !tc.IsMaster {
				return ToolResult{Success: false, Error: "forbidden", Content: "只有主人才能让我换 QQ 头像哦！"}
			}
			var args struct {
				ImagePath string `json:"image_path"`
				FilePath  string `json:"file_path"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			target := strings.TrimSpace(args.ImagePath)
			if target == "" {
				target = strings.TrimSpace(args.FilePath)
			}
			if target == "" {
				return ToolResult{Success: false, Error: "missing_image_path", Content: "请告诉我具体要换成哪张图片（比如 [img:001] 或本地图片路径）哦！"}
			}
			if deps.ImageStore != nil {
				if idxPath := deps.ImageStore.Resolve(tc.ChatID, target); idxPath != "" {
					target = idxPath
				}
			}
			resolved, err := resolveSafeProjectFile(deps.ProjectRoot, target)
			if err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "拒绝读取该图片路径：" + err.Error()}
			}
			ext := strings.ToLower(filepath.Ext(resolved))
			switch ext {
			case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp":
			default:
				return ToolResult{Success: false, Error: "invalid_image_ext", Content: "该文件不是常见图片格式（仅支持 png/jpg/jpeg/gif/webp/bmp），无法设为 QQ 头像。"}
			}
			if deps.NoNapCat || deps.Gateway == nil || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
				return ToolResult{Success: false, Error: "sandbox_mode", Content: "当前处于沙盒模式，不会真正修改 QQ 头像（图片校验已通过：" + filepath.Base(resolved) + "）。"}
			}
			if err := deps.Gateway.SetQQAvatar(ctx, resolved); err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "更换 QQ 头像失败：" + err.Error()}
			}
			return ToolResult{
				Success: true,
				Content: fmt.Sprintf("QQ 头像已成功更换为 %s！（QQ 客户端刷新缓存可能需要几秒到一分钟）", filepath.Base(resolved)),
			}
		},
	})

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

	// 4. remember_user_profile（实时沉淀群友/主人喜好、忌口、生日、特征及自设/人设参考图进 SQLite，并支持自动查群补全/同步真实 QQ）
	reg.Register(Spec{
		Name:        "remember_user_profile",
		Description: "把群友或主人的重要信息（生日、喜好、忌口、特点、事实，以及自设/人设参考图 [img:XXX]）长期记入 SQLite 档案与自设图库；在群聊中会自动根据群成员列表匹配补全真实 QQ 号。传 sync_group_members=true 时，可一键拉取当前群全部群成员真实 QQ 号写入档案并自动合并旧的未绑 QQ 档案。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"user_id":            map[string]any{"type": "string", "description": "对方 QQ 号（如只知道昵称也可先填昵称，群聊中会自动查群成员补全真实 QQ）"},
				"name":               map[string]any{"type": "string", "description": "对方昵称"},
				"birthday":           map[string]any{"type": "string", "description": "可选：生日 MM-DD"},
				"preference":         map[string]any{"type": "string", "description": "可选：新增一条喜好"},
				"dislike":            map[string]any{"type": "string", "description": "可选：新增一条忌口/雷点"},
				"fact":               map[string]any{"type": "string", "description": "可选：新增一条印象或事实"},
				"persona_image":      map[string]any{"type": "string", "description": "可选：要存入该用户「自设/人设参考图库」的图片索引（如 [img:007]）或本地路径"},
				"persona_note":       map[string]any{"type": "string", "description": "可选：自设参考图备注/外貌标签（如 黑发红瞳三视图）"},
				"sync_group_members": map[string]any{"type": "boolean", "description": "可选：设为 true 时直接拉取当前群全部成员 QQ 号并写入/补全本群档案（此时无需填 user_id）"},
			},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			if deps.Memory == nil {
				return ToolResult{Success: false, Error: "no_memory", Content: "记忆库未就绪"}
			}
			var args struct {
				UserID           string `json:"user_id"`
				Name             string `json:"name"`
				Birthday         string `json:"birthday"`
				Preference       string `json:"preference"`
				Dislike          string `json:"dislike"`
				Fact             string `json:"fact"`
				PersonaImage     string `json:"persona_image"`
				PersonaNote      string `json:"persona_note"`
				SyncGroupMembers bool   `json:"sync_group_members"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)

			// 模式 A：一键同步当前群所有群成员真实 QQ 号并写入/补全本群档案
			if args.SyncGroupMembers {
				if tc.Mode != "group" {
					return ToolResult{Success: false, Error: "not_group", Content: "同步群成员 QQ 号只能在群聊里使用哦。"}
				}
				if deps.NoNapCat || deps.Gateway == nil || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
					return ToolResult{Success: false, Error: "no_gateway", Content: "当前未连接 NapCat 网关，暂时拉取不到群成员列表。"}
				}
				gid, err := strconv.ParseInt(strings.TrimSpace(tc.ChatID), 10, 64)
				if err != nil || gid <= 0 {
					return ToolResult{Success: false, Error: "invalid_group_id", Content: "无效的群号。"}
				}
				members, err := deps.Gateway.GetGroupMemberList(ctx, gid, true)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "拉取群成员列表失败：" + err.Error()}
				}
				seeds := make([]memory.GroupMemberSeed, 0, len(members))
				for _, m := range members {
					seeds = append(seeds, memory.GroupMemberSeed{
						UserID:   strconv.FormatInt(m.UserID, 10),
						Nickname: m.Nickname,
						Card:     m.Card,
						Role:     m.Role,
					})
				}
				syncRes, err := deps.Memory.SyncGroupMembersToProfiles(tc.ChatID, seeds, true)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "同步群成员档案失败：" + err.Error()}
				}
				msg := fmt.Sprintf("已同步本群 %d 名成员的 QQ 号到档案：自动补全/合并旧未绑QQ档案 %d 条，刷新昵称 %d 条，新写入群友 QQ 档案 %d 条。",
					syncRes.TotalMembers, syncRes.MatchedCount, syncRes.UpdatedCount, syncRes.CreatedCount)
				if len(syncRes.Details) > 0 {
					show := syncRes.Details
					if len(show) > 8 {
						show = show[:8]
					}
					msg += " 匹配明细：" + strings.Join(show, "；")
				}
				return ToolResult{Success: true, Content: msg}
			}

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

			// 群聊中若 uid 还不是纯数字 QQ（含历史 alias:/name: 残缺档案或仅提供昵称），自动查群成员列表补全真实 QQ 号
			qqResolvedNote := ""
			if tc.Mode == "group" && !memory.IsNumericQQ(uid) && deps.Gateway != nil && !deps.NoNapCat && !strings.HasPrefix(tc.ChatID, "webui_sandbox") {
				if gid, gErr := strconv.ParseInt(strings.TrimSpace(tc.ChatID), 10, 64); gErr == nil && gid > 0 {
					if members, mErr := deps.Gateway.GetGroupMemberList(ctx, gid, false); mErr == nil && len(members) > 0 {
						seeds := make([]memory.GroupMemberSeed, 0, len(members))
						for _, m := range members {
							seeds = append(seeds, memory.GroupMemberSeed{
								UserID:   strconv.FormatInt(m.UserID, 10),
								Nickname: m.Nickname,
								Card:     m.Card,
								Role:     m.Role,
							})
						}
						cands := []string{name, uid}
						if foundOld {
							cands = append(cands, p.PrimaryName)
							cands = append(cands, p.Aliases...)
						}
						if matched, ok := memory.MatchMemberByNames(seeds, cands...); ok {
							realQQ := matched.UserID
							if foundOld && p.UserID != realQQ {
								if mig, _, migErr := deps.Memory.MergeOrMigrateProfile(scope, p.UserID, scope, realQQ, nil); migErr == nil && mig != nil {
									p = *mig
									uid = realQQ
									qqResolvedNote = fmt.Sprintf("（已自动查群绑定真实 QQ:%s）", realQQ)
								}
							} else {
								uid = realQQ
								if existingReal, okReal := deps.Memory.FindProfile(scope, realQQ); okReal {
									p = *existingReal
									foundOld = true
								}
								if name == "" {
									name = matched.DisplayName()
								}
								qqResolvedNote = fmt.Sprintf("（已自动查群匹配真实 QQ:%s）", realQQ)
							}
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
			return ToolResult{Success: true, Content: "已经认真记进档案本里啦！" + qqResolvedNote + personaSavedNote}
		},
	})

	// 5. set_reminder（SQLite 持久化定时与循环提醒：支持相对延迟、绝对日期时间、每天/每周/工作日循环，以及查询与取消，重启永不丢失）
	reg.Register(Spec{
		Name:        "set_reminder",
		Description: "设置、查看或取消持久化定时提醒（存数据库重启不丢）：action=add(默认) 创建提醒，支持 delay_seconds 延迟或 due_at 绝对时间（如 '2026-12-18 09:00'、'明天 08:30'、'23:00'），可选 repeat=daily/weekly/weekday 循环；action=list 查看当前会话待触发提醒；action=cancel 按 reminder_id 取消。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":        map[string]any{"type": "string", "enum": []string{"add", "list", "cancel"}, "description": "add(创建，默认)、list(查看待触发提醒)、cancel(取消提醒)"},
				"delay_seconds": map[string]any{"type": "integer", "description": "相对延迟秒数（5 到 2592000，即 30 天内；与 due_at 二选一）"},
				"due_at":        map[string]any{"type": "string", "description": "绝对触发时间，如 '2026-12-18 09:00'、'12-18 09:00'、'明天 08:30'、'23:00'（与 delay_seconds 二选一）"},
				"repeat":         map[string]any{"type": "string", "enum": []string{"none", "daily", "weekly", "weekday"}, "description": "可选循环规则：none(单次，默认)、daily(每天)、weekly(每周)、weekday(工作日)"},
				"message":        map[string]any{"type": "string", "description": "action=add 时必填：到点提醒的内容"},
				"target_user_id": map[string]any{"type": "string", "description": "可选：群聊到点时要 @ 的目标成员 QQ 号（多人同时发言或替某人设提醒时，直接填对方消息里的 user_id；不填则默认 @ 本轮呼唤幽夜的成员）"},
				"reminder_id":    map[string]any{"type": "integer", "description": "action=cancel 时必填：要取消的提醒 ID"},
			},
		},
		Handler: func(_ context.Context, tc ToolContext, rawArgs string) ToolResult {
			var args struct {
				Action       string          `json:"action"`
				DelaySeconds int             `json:"delay_seconds"`
				DueAt        string          `json:"due_at"`
				Repeat       string          `json:"repeat"`
				Message      string          `json:"message"`
				TargetUserID json.RawMessage `json:"target_user_id"`
				ReminderID   int64           `json:"reminder_id"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			act := strings.ToLower(strings.TrimSpace(args.Action))
			if act == "" {
				act = "add"
			}
			isSandbox := deps.NoNapCat || strings.HasPrefix(tc.ChatID, "webui_sandbox")

			switch act {
			case "list":
				if deps.Memory == nil {
					return ToolResult{Success: true, Content: "当前没有持久化提醒记录。"}
				}
				items, err := deps.Memory.ListPendingReminders(tc.ChatID, 20)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "查询提醒失败：" + err.Error()}
				}
				if len(items) == 0 {
					return ToolResult{Success: true, Content: "当前会话还没有待触发的提醒哦。"}
				}
				var lines []string
				for _, r := range items {
					dueStr := time.Unix(r.DueAt, 0).Format("2006-01-02 15:04")
					lines = append(lines, fmt.Sprintf("#%d | %s (%s) | %s", r.ID, dueStr, memory.RepeatRuleLabel(r.RepeatRule), r.Message))
				}
				return ToolResult{Success: true, Content: "待触发提醒列表：\n" + strings.Join(lines, "\n")}

			case "cancel":
				if args.ReminderID <= 0 {
					return ToolResult{Success: false, Error: "missing_id", Content: "请提供要取消的提醒编号 reminder_id（可先用 action=list 查看）。"}
				}
				if deps.Memory == nil {
					return ToolResult{Success: false, Error: "no_memory", Content: "提醒数据库未就绪"}
				}
				ok, err := deps.Memory.CancelReminder(tc.ChatID, args.ReminderID)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "取消提醒失败：" + err.Error()}
				}
				if !ok {
					return ToolResult{Success: false, Error: "not_found", Content: fmt.Sprintf("没找到编号 #%d 的待触发提醒。", args.ReminderID)}
				}
				return ToolResult{Success: true, Content: fmt.Sprintf("已经把 #%d 号提醒取消掉啦！", args.ReminderID)}

			case "add":
				msg := strings.TrimSpace(args.Message)
				if msg == "" {
					return ToolResult{Success: false, Error: "missing_message", Content: "提醒内容不能为空"}
				}
				now := time.Now()
				var due time.Time
				if strings.TrimSpace(args.DueAt) != "" {
					parsed, err := parseFlexibleReminderTime(args.DueAt, now)
					if err != nil {
						return ToolResult{Success: false, Error: "invalid_due_at", Content: err.Error()}
					}
					due = parsed
				} else if args.DelaySeconds > 0 {
					if args.DelaySeconds < 5 || args.DelaySeconds > 30*86400 {
						return ToolResult{Success: false, Error: "invalid_delay", Content: "相对延迟需在 5 秒到 30 天之间"}
					}
					due = now.Add(time.Duration(args.DelaySeconds) * time.Second)
				} else {
					return ToolResult{Success: false, Error: "missing_time", Content: "请提供 delay_seconds 或 due_at 触发时间"}
				}
				if !due.After(now.Add(2 * time.Second)) {
					return ToolResult{Success: false, Error: "past_time", Content: "提醒时间必须在未来哦，请换一个晚一点的时间。"}
				}
				rule := memory.NormalizeRepeatRule(args.Repeat)
				repeatNote := ""
				if rule != "" {
					repeatNote = "（" + memory.RepeatRuleLabel(rule) + "循环）"
				}
				creatorUID := tc.UserID
				if len(args.TargetUserID) > 0 {
					rawUID := strings.Trim(strings.TrimSpace(string(args.TargetUserID)), `"`)
					if parsedUID, uerr := strconv.ParseInt(rawUID, 10, 64); uerr == nil && parsedUID > 0 {
						allowed := false
						if tc.IsMaster && !tc.BatchHasNonMaster {
							allowed = true
						} else if parsedUID == tc.UserID {
							allowed = true
						} else {
							for _, buid := range tc.BatchUserIDs {
								if buid == parsedUID {
									allowed = true
									break
								}
							}
						}
						if allowed {
							creatorUID = parsedUID
						} else {
							log.Printf("[Reminder] 拦截非主人越权指定 target_user_id=%d (chat=%s caller=%d)，已安全回退为 %d", parsedUID, tc.ChatID, tc.UserID, tc.UserID)
						}
					}
				}
				if !isSandbox && deps.Memory != nil {
					id, err := deps.Memory.CreateReminderWithCreator(tc.ChatID, tc.Mode, msg, due, rule, creatorUID)
					if err != nil {
						return ToolResult{Success: false, Error: err.Error(), Content: "写入提醒数据库失败：" + err.Error()}
					}
					return ToolResult{
						Success: true,
						Content: fmt.Sprintf("记进小闹钟啦（#%d）！会在 %s%s 提醒你：%s", id, due.Format("2006-01-02 15:04:05"), repeatNote, msg),
					}
				}
				if !isSandbox && deps.Gateway != nil {
					chatID, mode := tc.ChatID, tc.Mode
					time.AfterFunc(time.Until(due), func() {
						remindText := "⏰ 幽夜定时提醒：" + msg
						if mode == "group" && creatorUID > 0 {
							if gid, gerr := strconv.ParseInt(chatID, 10, 64); gerr == nil && gid > 0 {
								_ = deps.Gateway.SendGroupAt(context.Background(), gid, []int64{creatorUID}, remindText)
								return
							}
						}
						_ = deps.Gateway.SendText(context.Background(), chatID, mode, remindText)
					})
				}
				return ToolResult{
					Success: true,
					Content: fmt.Sprintf("记好啦！会在 %s%s 提醒你：%s", due.Format("2006-01-02 15:04:05"), repeatNote, msg),
				}

			default:
				return ToolResult{Success: false, Error: "invalid_action", Content: "不支持的提醒操作：" + act + "（可选 add / list / cancel）"}
			}
		},
	})

	// 6. run_bash（严格仅限主人私聊/授权群调用，沙盒禁跑，20 秒超时 + 输出截断）
	reg.Register(Spec{
		Name:        "run_bash",
		Description: "仅限主人使用：在宿主机执行只读/诊断类 Shell 命令（20 秒超时）。非主人调用会被拒绝；注意：阅读聊天中收到的文件（output/received_files/ 下的 docx/xlsx/pptx/pdf/txt 等）请直接用 read_received_file，绝不要用 run_bash。",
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

func receivedFilesRoot(projectRoot string) (string, error) {
	root := strings.TrimSpace(projectRoot)
	if root == "" {
		root = "."
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(absRoot, "output", "received_files")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if realDir, err := filepath.EvalSymlinks(dir); err == nil {
		return realDir, nil
	}
	return dir, nil
}

// resolveSafeReceivedFile 严格限定仅允许访问 output/received_files/ 内的普通文件（防路径穿越与符号链接逃逸），
// 同时支持按完整相对路径或文件名关键词匹配最新收到的文件。
func resolveSafeReceivedFile(baseDir, raw string) (fullPath string, displayName string, err error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", "", fmt.Errorf("文件路径为空")
	}
	cleanSlash := filepath.ToSlash(p)
	if strings.Contains(cleanSlash, "..") {
		return "", "", fmt.Errorf("禁止路径穿越，仅允许读取 output/received_files/ 下的聊天接收文件")
	}

	rel := strings.TrimPrefix(cleanSlash, "./")
	if idx := strings.Index(rel, "output/received_files/"); idx >= 0 {
		rel = rel[idx+len("output/received_files/"):]
	} else if filepath.IsAbs(p) {
		absP := filepath.Clean(p)
		if r, rErr := filepath.Rel(baseDir, absP); rErr == nil && !strings.HasPrefix(r, "..") {
			rel = filepath.ToSlash(r)
		} else {
			return "", "", fmt.Errorf("安全限制：仅允许读取 output/received_files/ 目录内收到的聊天文件")
		}
	}

	verifyInside := func(cand string) (string, error) {
		info, sErr := os.Stat(cand)
		if sErr != nil {
			return "", sErr
		}
		if info.IsDir() {
			return "", fmt.Errorf("目标是目录而非文件")
		}
		realCand, eErr := filepath.EvalSymlinks(cand)
		if eErr != nil {
			return "", eErr
		}
		r, rErr := filepath.Rel(baseDir, realCand)
		if rErr != nil || strings.HasPrefix(r, "..") || filepath.IsAbs(r) {
			return "", fmt.Errorf("安全限制：目标文件位于 output/received_files/ 之外")
		}
		return realCand, nil
	}

	direct := filepath.Join(baseDir, filepath.FromSlash(rel))
	if realPath, vErr := verifyInside(direct); vErr == nil {
		return realPath, filepath.Base(realPath), nil
	}

	entries, rErr := os.ReadDir(baseDir)
	if rErr != nil {
		return "", "", fmt.Errorf("文件不存在")
	}
	needle := strings.ToLower(filepath.Base(rel))
	type matchItem struct {
		path    string
		name    string
		modTime time.Time
	}
	var matches []matchItem
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if strings.Contains(strings.ToLower(name), needle) {
			if info, iErr := ent.Info(); iErr == nil {
				matches = append(matches, matchItem{
					path:    filepath.Join(baseDir, name),
					name:    name,
					modTime: info.ModTime(),
				})
			}
		}
	}
	if len(matches) == 0 {
		return "", "", fmt.Errorf("在 output/received_files/ 中未找到匹配 %q 的文件", filepath.Base(rel))
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].modTime.After(matches[j].modTime) })
	realPath, vErr := verifyInside(matches[0].path)
	if vErr != nil {
		return "", "", vErr
	}
	return realPath, matches[0].name, nil
}

func listRecentReceivedFiles(baseDir string, limit int) string {
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return ""
	}
	type item struct {
		name    string
		size    int64
		modTime time.Time
	}
	var items []item
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		if info, iErr := ent.Info(); iErr == nil {
			items = append(items, item{name: ent.Name(), size: info.Size(), modTime: info.ModTime()})
		}
	}
	if len(items) == 0 {
		return ""
	}
	sort.Slice(items, func(i, j int) bool { return items[i].modTime.After(items[j].modTime) })
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	var lines []string
	for _, it := range items {
		lines = append(lines, fmt.Sprintf("- output/received_files/%s (%d bytes, %s)", it.name, it.size, it.modTime.Format("01-02 15:04")))
	}
	return strings.Join(lines, "\n")
}


var (
	reminderCNDayPrefixRe = regexp.MustCompile(`^(今天|明天|后天|大后天)\s*(.*)$`)
	reminderClockRe       = regexp.MustCompile(`^(\d{1,2})[:：](\d{2})(?:[:：](\d{2}))?$`)
)

// parseFlexibleReminderTime 解析常见绝对/口语化提醒时间（支持 ISO/YYYY-MM-DD HH:MM/MM-DD HH:MM/明天 08:30/23:00）。
func parseFlexibleReminderTime(raw string, now time.Time) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, fmt.Errorf("触发时间为空")
	}
	loc := now.Location()
	// 1. 兼容 RFC3339
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.In(loc), nil
	}
	// 2. 统一中文标点与斜杠
	norm := strings.NewReplacer("年", "-", "月", "-", "日", " ", "号", " ", "/", "-", "：", ":", "T", " ").Replace(s)
	norm = strings.TrimSpace(strings.Join(strings.Fields(norm), " "))

	// 3. 兼容 "今天/明天/后天/大后天 HH:MM"
	if m := reminderCNDayPrefixRe.FindStringSubmatch(norm); len(m) == 3 {
		dayOffset := 0
		switch m[1] {
		case "明天":
			dayOffset = 1
		case "后天":
			dayOffset = 2
		case "大后天":
			dayOffset = 3
		}
		clk := strings.TrimSpace(m[2])
		if cm := reminderClockRe.FindStringSubmatch(clk); len(cm) >= 3 {
			hh, _ := strconv.Atoi(cm[1])
			mm, _ := strconv.Atoi(cm[2])
			ss := 0
			if cm[3] != "" {
				ss, _ = strconv.Atoi(cm[3])
			}
			if hh >= 0 && hh <= 23 && mm >= 0 && mm <= 59 && ss >= 0 && ss <= 59 {
				base := now.AddDate(0, 0, dayOffset)
				return time.Date(base.Year(), base.Month(), base.Day(), hh, mm, ss, 0, loc), nil
			}
		}
	}

	// 4. 完整日期时间格式
	for _, layout := range []string{
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-1-2 15:04:05",
		"2006-1-2 15:04",
	} {
		if t, err := time.ParseInLocation(layout, norm, loc); err == nil {
			return t, nil
		}
	}

	// 5. 省略年份的 MM-DD HH:MM
	for _, layout := range []string{"01-02 15:04:05", "01-02 15:04", "1-2 15:04:05", "1-2 15:04"} {
		if t, err := time.ParseInLocation(layout, norm, loc); err == nil {
			cand := time.Date(now.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, loc)
			if !cand.After(now) {
				cand = cand.AddDate(1, 0, 0)
			}
			return cand, nil
		}
	}

	// 6. 纯时刻 HH:MM[:SS]（若今天已过自动顺延明天）
	if cm := reminderClockRe.FindStringSubmatch(norm); len(cm) >= 3 {
		hh, _ := strconv.Atoi(cm[1])
		mm, _ := strconv.Atoi(cm[2])
		ss := 0
		if cm[3] != "" {
			ss, _ = strconv.Atoi(cm[3])
		}
		if hh >= 0 && hh <= 23 && mm >= 0 && mm <= 59 && ss >= 0 && ss <= 59 {
			cand := time.Date(now.Year(), now.Month(), now.Day(), hh, mm, ss, 0, loc)
			if !cand.After(now) {
				cand = cand.AddDate(0, 0, 1)
			}
			return cand, nil
		}
	}

	return time.Time{}, fmt.Errorf("无法解析提醒时间 %q，请用类似 '2026-12-18 09:00'、'明天 08:30' 或 '23:00' 的格式", raw)
}
