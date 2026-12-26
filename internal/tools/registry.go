package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"AstrumYouye/internal/llm"
)

type ToolContext struct {
	ChatID            string
	Mode              string
	IsMaster          bool
	BatchHasNonMaster bool // 防抖窗口同批中若混有非主人消息，高危宿主机工具（如 run_bash/maid delegate）拒收以防搭顺风车注入
	UserID            int64
	BatchUserIDs      []int64 // 本批次实际发过言的成员 QQ（用于群聊定时提醒等防越权借刀 @ 无关人员）
}

// SessionAffinityKey 生成脱敏且同一会话稳定的亲和键，供多账号号池代理将同群/同私聊粘性路由至同一上游凭证以复用 KV-Cache。
func (tc ToolContext) SessionAffinityKey() string {
	cid := strings.TrimSpace(tc.ChatID)
	if cid == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(tc.Mode) + ":" + cid))
	return "astrumyouye-" + hex.EncodeToString(sum[:12])
}

// ToolImage 表示工具执行后直接回传给当前推理循环的多模态画面（仅内存态，不序列化进聊天历史/SQLite）。
type ToolImage struct {
	DataURL string // 例如 data:image/jpeg;base64,...
	Label   string // 折叠旧图时保留的简短文字说明
}

type ToolResult struct {
	Success bool        `json:"success"`
	Content string      `json:"content"`
	Error   string      `json:"error,omitempty"`
	Images  []ToolImage `json:"-"`
}

// EncodeImageFileAsToolImage 读取本地图片并按 maxWidth/quality 轻量缩放为 JPEG data URL，供工具循环多模态视觉直传。
func EncodeImageFileAsToolImage(filePath, label string, maxWidth, quality int) (ToolImage, bool) {
	raw, err := os.ReadFile(filePath)
	if err != nil || len(raw) == 0 {
		return ToolImage{}, false
	}
	if maxWidth <= 0 {
		maxWidth = 640
	}
	if quality <= 0 || quality > 95 {
		quality = 72
	}
	mime := strings.TrimSpace(strings.Split(http.DetectContentType(raw), ";")[0])
	data := raw
	if src, _, decErr := image.Decode(bytes.NewReader(raw)); decErr == nil {
		b := src.Bounds()
		w, h := b.Dx(), b.Dy()
		dst := src
		if w > maxWidth && w > 0 && h > 0 {
			nw := maxWidth
			nh := h * nw / w
			if nh < 1 {
				nh = 1
			}
			// 2x2 盒式/双线性均值缩放，文字比最近邻清晰得多
			resized := image.NewRGBA(image.Rect(0, 0, nw, nh))
			for y := 0; y < nh; y++ {
				sy0 := b.Min.Y + y*h/nh
				sy1 := b.Min.Y + (y+1)*h/nh
				if sy1 <= sy0 {
					sy1 = sy0 + 1
				}
				if sy1 > b.Max.Y {
					sy1 = b.Max.Y
				}
				for x := 0; x < nw; x++ {
					sx0 := b.Min.X + x*w/nw
					sx1 := b.Min.X + (x+1)*w/nw
					if sx1 <= sx0 {
						sx1 = sx0 + 1
					}
					if sx1 > b.Max.X {
						sx1 = b.Max.X
					}
					var rr, gg, bb, cnt uint64
					for sy := sy0; sy < sy1; sy++ {
						for sx := sx0; sx < sx1; sx++ {
							r, g, bl, _ := src.At(sx, sy).RGBA()
							rr += uint64(r >> 8)
							gg += uint64(g >> 8)
							bb += uint64(bl >> 8)
							cnt++
						}
					}
					if cnt == 0 {
						cnt = 1
					}
					o := resized.PixOffset(x, y)
					resized.Pix[o+0] = uint8(rr / cnt)
					resized.Pix[o+1] = uint8(gg / cnt)
					resized.Pix[o+2] = uint8(bb / cnt)
					resized.Pix[o+3] = 255
				}
			}
			dst = resized
		}
		var buf bytes.Buffer
		if jpeg.Encode(&buf, dst, &jpeg.Options{Quality: quality}) == nil && buf.Len() > 0 {
			data = buf.Bytes()
			mime = "image/jpeg"
		}
	}
	if mime == "" || mime == "application/octet-stream" {
		mime = "image/jpeg"
	}
	return ToolImage{
		DataURL: "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data),
		Label:   strings.TrimSpace(label),
	}, true
}

// pruneToolVisionMessagesBatch 借鉴 Albedo vision_prune：仅针对工具循环内新追加（下标 >= startIdx）的多模态画面消息，
// 累积超过 maxInline 条时一次性把较早的旧图折叠成纯文字占位，只保留最新 keepLast 条原图，既省 token 又保 KV-Cache 命中率。
func pruneToolVisionMessagesBatch(msgs []llm.ChatMessage, startIdx, maxInline, keepLast int) int {
	if keepLast < 1 {
		keepLast = 1
	}
	if maxInline < keepLast {
		maxInline = keepLast
	}
	if startIdx < 0 {
		startIdx = 0
	}
	var mediaIndices []int
	for i := startIdx; i < len(msgs); i++ {
		if msgs[i].Role != "user" {
			continue
		}
		parts, ok := msgs[i].Content.([]map[string]any)
		if !ok || len(parts) == 0 {
			continue
		}
		hasImg := false
		for _, p := range parts {
			if p["type"] == "image_url" {
				hasImg = true
				break
			}
		}
		if hasImg {
			mediaIndices = append(mediaIndices, i)
		}
	}
	if len(mediaIndices) <= maxInline {
		return 0
	}
	cutoff := len(mediaIndices) - keepLast
	for _, idx := range mediaIndices[:cutoff] {
		parts := msgs[idx].Content.([]map[string]any)
		var folded []string
		for _, p := range parts {
			switch p["type"] {
			case "text":
				if s, ok := p["text"].(string); ok && strings.TrimSpace(s) != "" {
					folded = append(folded, strings.TrimSpace(s))
				}
			case "image_url":
				folded = append(folded, "（较早步骤已查看过实时截图画面，为节省上下文已折叠）")
			}
		}
		msgs[idx].Content = strings.Join(folded, "\n")
	}
	return cutoff
}

type Handler func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult

type Spec struct {
	Name              string
	Description       string
	Parameters        map[string]any
	Handler           Handler
	MasterPrivateOnly bool // 仅在主人私聊（mode=="master_private" && IsMaster）下对模型可见
}

// Registry 管理所有强类型工具注册与执行，带同轮同参去重防刷屏。
type Registry struct {
	mu    sync.RWMutex
	order []string
	specs map[string]Spec
}

func NewRegistry() *Registry {
	return &Registry{
		specs: map[string]Spec{},
	}
}

func (r *Registry) Register(spec Spec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.specs[spec.Name]; !exists {
		r.order = append(r.order, spec.Name)
	}
	r.specs[spec.Name] = spec
}

func (r *Registry) Has(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.specs[name]
	return ok
}

func (r *Registry) NamesFor(tc ToolContext) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	allowMasterPrivate := tc.Mode == "master_private" && tc.IsMaster
	out := make([]string, 0, len(r.order))
	for _, name := range r.order {
		if r.specs[name].MasterPrivateOnly && !allowMasterPrivate {
			continue
		}
		out = append(out, name)
	}
	return out
}

func (r *Registry) OpenAISchemas() []map[string]any {
	return r.OpenAISchemasFor(ToolContext{Mode: "group"})
}

// OpenAISchemasFor 按当前会话权限过滤工具列表（非主人私聊时彻底隐藏 MasterPrivateOnly 工具）。
func (r *Registry) OpenAISchemasFor(tc ToolContext) []map[string]any {
	r.mu.RLock()
	defer r.mu.RUnlock()
	allowMasterPrivate := tc.Mode == "master_private" && tc.IsMaster
	out := make([]map[string]any, 0, len(r.order))
	for _, name := range r.order {
		sp := r.specs[name]
		if sp.MasterPrivateOnly && !allowMasterPrivate {
			continue
		}
		params := sp.Parameters
		if params == nil {
			params = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		out = append(out, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        sp.Name,
				"description": sp.Description,
				"parameters":  params,
			},
		})
	}
	return out
}

func (r *Registry) Execute(ctx context.Context, tc ToolContext, name, rawArgs string) (res ToolResult) {
	r.mu.RLock()
	sp, ok := r.specs[name]
	r.mu.RUnlock()
	if !ok || sp.Handler == nil {
		return ToolResult{Success: false, Error: "unknown_tool", Content: "未注册的工具：" + name}
	}
	defer func() {
		if rec := recover(); rec != nil {
			res = ToolResult{
				Success: false,
				Error:   fmt.Sprintf("panic: %v", rec),
				Content: fmt.Sprintf("工具 %s 执行异常，已安全拦截。", name),
			}
		}
	}()
	started := time.Now()
	res = sp.Handler(ctx, tc, rawArgs)
	argPrev := strings.ReplaceAll(strings.TrimSpace(rawArgs), "\n", " ")
	if r := []rune(argPrev); len(r) > 90 {
		argPrev = string(r[:90]) + "…"
	}
	log.Printf("[Tool] [%s] %s(%s) -> ok=%v (%.2fs)", tc.ChatID, name, argPrev, res.Success, time.Since(started).Seconds())
	return res
}

var (
	drawPromiseRe  = regexp.MustCompile(`(?:这就|马上|立刻|现在就|待会|一会儿)[^。！？，,]{0,8}画|(?:给你|帮你|替主人|重新)[^。！？，,]{0,6}画一[张个幅]|画一[张个幅][^。！？]{0,10}(?:给你|发你|发过来)`)
	drawNegativeRe = regexp.MustCompile(`不画|别画|画不了|不会画|不打算画|不想画`)
	webPromiseRe   = regexp.MustCompile(`(?:这就|马上|立刻|现在就|先去|再去|接着|乖乖)[^。！？，,\n]{0,14}(?:去翻|往后翻|翻[几一后下第\d]|点进(?:题库|套卷|网页|页面)|打开网页|核对(?:题库|套卷|题目)|整理(?:剩下|后面|第[一二三四五六七八九十\d]+套))|(?:正|正在)[^。！？，,\n]{0,10}(?:盯着屏幕|一页一页|一套一套|帮你|给你)[^。！？，,\n]{0,8}(?:翻|核对|整理|看题)|(?:从第[一二三四五六七八九十\d]+套|一套一套)[^。！？，,\n]{0,8}(?:翻|看|整理)`)
	webNegativeRe  = regexp.MustCompile(`已经整理|已经做成|已经发过去|发过去咯|做好啦|整理好啦|要继续看第|喊人家哦|叫人家哦|不想翻|不翻了|翻不完|明天再|以后再|不用翻|别翻了`)
	phonePromiseRe = regexp.MustCompile(`(?:一题一题|一道一道|自己|慢慢|继续|接着|乖乖)[^。！？，,\n]{0,12}(?:慢慢做|慢慢点|慢慢答|慢慢刷|慢慢逛|做着|点下去|答下去|答完|刷下去|刷视频|玩手机|逛着)`)
	phoneNegRe     = regexp.MustCompile(`后台|停下来|已经答完|全部答完|转正成功|不想答|不答了|别答了|喊人家`)
	loopLayoutRe   = regexp.MustCompile(`(?is)<\s*(?:layout|think|thought|reasoning)\s*>.*?</\s*(?:layout|think|thought|reasoning)\s*>|[\[［【]\s*layout\s*[\]］】].*?[\[［【]\s*/\s*layout\s*[\]］】]`)
	loopMemeRe     = regexp.MustCompile(`(?s)[\[【［〔]\s*(?i:meme)\s*[:：].+?[\]】］〕]`)
	loopSkipRe     = regexp.MustCompile(`(?i)(?:<\s*skip\s*/?\s*>|[\[［【〔]\s*skip\s*[\]］】〕])`)
)

// PromisesDrawing 1:1 复刻 Python engine_reply.promises_drawing：识别「嘴上说这就画却忘调 generate_image」。
func PromisesDrawing(text string) bool {
	if strings.TrimSpace(text) == "" || drawNegativeRe.MatchString(text) {
		return false
	}
	return drawPromiseRe.MatchString(text)
}

// PromisesWebAction 识别「嘴上承诺正在/这就去翻网页、翻套卷、核对题库却结束回合未实际读取交付」的空头支票。
func PromisesWebAction(text string) bool {
	if strings.TrimSpace(text) == "" || webNegativeRe.MatchString(text) {
		return false
	}
	return webPromiseRe.MatchString(text)
}

// PromisesPhoneAction 识别「嘴上说自己一题一题慢慢做/慢慢刷/点下去却没有调用 start_roam 直接结束回合」的空头支票。
func PromisesPhoneAction(text string) bool {
	if strings.TrimSpace(text) == "" || phoneNegRe.MatchString(text) {
		return false
	}
	return phonePromiseRe.MatchString(text)
}

func cleanLoopThought(raw string) string {
	s := loopLayoutRe.ReplaceAllString(raw, "")
	s = loopMemeRe.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

func isSkipOrEmpty(raw string) bool {
	s := strings.TrimSpace(loopLayoutRe.ReplaceAllString(raw, ""))
	return s == "" || loopSkipRe.MatchString(s)
}

// LoopHooks 聚合工具循环全链路回调与策略开关，对齐原版 engine_reply.chat_with_tools 全部行为。
type LoopHooks struct {
	ForceReply          bool
	OnPersistToolResult func(toolName, rawJSON string)
	OnMidTurnDrain      func() string
	// SyncToolContext 在 OnMidTurnDrain 注入中途新插话后被调用，将新发言人等最新批次信息同步到 tc。
	SyncToolContext func(tc *ToolContext)
	// OnToolThought 在工具调用轮次里模型顺带吐出阶段性台词（如“画板开工啦，等我一下下哦”）时回调：
	// toSend 是尚未通过流式首句发出的部分（非空则立即发到群里），fullThought 是整句台词（用于写入历史）。
	OnToolThought func(toSend, fullThought string)
}

// RunLoop 执行多轮 ReAct 工具循环（默认不注入回合中途插话检查）。
func RunLoop(
	ctx context.Context,
	client *llm.Client,
	reg *Registry,
	tc ToolContext,
	messages []llm.ChatMessage,
	maxRounds int,
	streamer *llm.FirstSentenceStreamer,
	onPersistToolResult func(toolName, rawJSON string),
) (*llm.ChatResult, bool, error) {
	return RunLoopWithHooks(ctx, client, reg, tc, messages, maxRounds, streamer, LoopHooks{
		OnPersistToolResult: onPersistToolResult,
	})
}

// RunLoopWithMidTurn 兼容旧签名：执行多轮 ReAct 工具循环并支持回合中途新插话。
func RunLoopWithMidTurn(
	ctx context.Context,
	client *llm.Client,
	reg *Registry,
	tc ToolContext,
	messages []llm.ChatMessage,
	maxRounds int,
	streamer *llm.FirstSentenceStreamer,
	onPersistToolResult func(toolName, rawJSON string),
	onMidTurnDrain func() string,
) (*llm.ChatResult, bool, error) {
	return RunLoopWithHooks(ctx, client, reg, tc, messages, maxRounds, streamer, LoopHooks{
		OnPersistToolResult: onPersistToolResult,
		OnMidTurnDrain:      onMidTurnDrain,
	})
}

// RunLoopWithHooks 执行完整对齐原版行为的 ReAct 工具循环：
// 1. 显式传入 temperature=0.9 / top_p=0.8 / frequency_penalty=0.3 / presence_penalty=0.2（Gemini 自动剥离 penalty）；
// 2. 工具轮次携带可见阶段性台词时实时发出并落盘，同时 HardReset 流式器避免偷扣后续气泡；
// 3. 画图/生成海报长耗时轮次跳过中途消息合并（防止 60s 群聊把画图回复带跑题）；
// 4. 嘴上承诺画图却未调 generate_image 时自动补一轮强制调用；
// 5. 群聊强呼（forceReply）仍返回 [SKIP]/空时自动追加尾部约束重试最多 2 次；
// 6. 已执行工具但最终正文为空时返回自然收尾文案，避免误报「回复了空字符」。
func RunLoopWithHooks(
	ctx context.Context,
	client *llm.Client,
	reg *Registry,
	tc ToolContext,
	messages []llm.ChatMessage,
	maxRounds int,
	streamer *llm.FirstSentenceStreamer,
	hooks LoopHooks,
) (*llm.ChatResult, bool, error) {
	if maxRounds <= 0 {
		maxRounds = 8
	}
	effectiveMaxRounds := maxRounds
	initialMsgLen := len(messages)
	toolMsgs := make([]llm.ChatMessage, len(messages))
	copy(toolMsgs, messages)
	schemas := reg.OpenAISchemasFor(tc)

	defaultTemp := 0.9
	defaultTopP := 0.8
	defaultFreqPen := 0.3
	defaultPresPen := 0.2
	retryTemp := 0.8

	executedSigs := map[string]bool{}
	lastSig := ""
	sentThoughts := map[string]bool{}
	toolsExecuted := false
	deliveredArtifact := false
	drawForced := false
	webPromiseForced := false
	phonePromiseForced := false
	phoneUsed := false
	phoneRoamStarted := false
	drawAckSent := false

	sessionID := tc.SessionAffinityKey()

	retryForceReply := func(curMsgs []llm.ChatMessage, lastRes *llm.ChatResult) *llm.ChatResult {
		retryMsgs := append(append([]llm.ChatMessage(nil), curMsgs...), llm.ChatMessage{
			Role:    "user",
			Content: "【强制回复】这条消息直接 @ 了你、叫了你的名字或紧接上一轮对话，必须正面自然回应：知道就回答，不知道就如实说不知道，记不清就说记不清；绝对不能输出 [SKIP]，也不能留空。",
		})
		out := lastRes
		for attempt := 0; attempt < 2; attempt++ {
			r, err := client.Chat(ctx, retryMsgs, llm.ChatOptions{
				Temperature: &retryTemp,
				TopP:        &defaultTopP,
				Stream:      true,
				ChatID:      tc.ChatID,
				SessionID:   sessionID,
			})
			if err != nil {
				break
			}
			out = r
			if !isSkipOrEmpty(r.Content) {
				return r
			}
			log.Printf("[ToolLoop] [%s] 强呼第 %d 次重试后仍输出 [SKIP]/空", tc.ChatID, attempt+1)
		}
		return out
	}

	for round := 0; round < effectiveMaxRounds; round++ {
		if round > 0 {
			pruneToolVisionMessagesBatch(toolMsgs, initialMsgLen, 8, 2)
		}
		opts := llm.ChatOptions{
			Temperature:      &defaultTemp,
			TopP:             &defaultTopP,
			FrequencyPenalty: &defaultFreqPen,
			PresencePenalty:  &defaultPresPen,
			Tools:            schemas,
			ToolChoice:       "auto",
			Stream:           true,
			ChatID:           tc.ChatID,
			SessionID:        sessionID,
		}
		if streamer != nil && !streamer.HasCommitted() {
			streamer.Reset()
			opts.OnTextDelta = func(delta string) { streamer.OnDelta(ctx, delta) }
			opts.HasCommitted = streamer.HasCommitted
			opts.OnStreamReset = streamer.Reset
		}

		res, err := client.Chat(ctx, toolMsgs, opts)
		if err != nil {
			return nil, toolsExecuted, err
		}
		if len(res.ToolCalls) == 0 {
			// 兜底：嘴上承诺「这就给你画」却忘了调 generate_image -> 强制补一轮
			if !drawForced && !toolsExecuted && reg.Has("generate_image") && PromisesDrawing(res.Content) {
				drawForced = true
				log.Printf("[ToolLoop] [%s] 检测到口头承诺画图但未调用 generate_image，自动补一轮调用", tc.ChatID)
				if streamer != nil {
					streamer.Settle()
					if streamer.HasCommitted() && hooks.OnToolThought != nil {
						hooks.OnToolThought("", strings.TrimSpace(streamer.SentSentence()))
					}
					streamer.HardReset()
				}
				toolMsgs = append(toolMsgs,
					llm.ChatMessage{Role: "assistant", Content: res.Content},
					llm.ChatMessage{Role: "user", Content: "【系统提醒】你刚才说了要画但还没有调用 generate_image，请现在立刻调用它把图生成出来，不要只口头承诺。"},
				)
				continue
			}

			// 兜底：嘴上承诺「这就去翻/正在盯着屏幕翻/从第X套接着往后翻」却结束回合未实际阅读交付 -> 强制拉回工具循环干活
			if !webPromiseForced && !deliveredArtifact && reg.Has("open_webpage") && PromisesWebAction(res.Content) {
				webPromiseForced = true
				log.Printf("[ToolLoop] [%s] 检测到口头承诺翻网页/套卷但未实际执行交付，自动补一轮提醒调用 open_webpage", tc.ChatID)
				if streamer != nil {
					streamer.Settle()
					if streamer.HasCommitted() && hooks.OnToolThought != nil {
						hooks.OnToolThought("", strings.TrimSpace(streamer.SentSentence()))
					}
					streamer.HardReset()
				}
				toolMsgs = append(toolMsgs,
					llm.ChatMessage{Role: "assistant", Content: res.Content},
					llm.ChatMessage{Role: "user", Content: "【系统提醒】你一旦只输出文字回复，本轮就会立刻结束，后台不会自动继续翻网页！请现在立刻调用 open_webpage（读取长网页全文可传 max_chars=10000 或 action=\"snapshot\" 配合 text_offset 续读）把眼前这套/这一页真正读完并整理发出来；如果总任务量太大单轮做不完，就先把眼前这 1~2 套整理完发给主人，并明确说清做到哪里、下次继续时再喊你，绝不空口说「正在翻/这就往后翻」却不调工具。"},
				)
				continue
			}

			// 兜底：嘴上承诺「一题一题慢慢做/慢慢刷/自己慢慢点」却未启动 master_phone(start_roam) -> 强制拉回开启后台持久操机
			if !phonePromiseForced && phoneUsed && !phoneRoamStarted && tc.IsMaster && reg.Has("master_phone") && PromisesPhoneAction(res.Content) {
				phonePromiseForced = true
				log.Printf("[ToolLoop] [%s] 检测到口头承诺持续操作手机但未调 start_roam，自动补一轮强制启动后台任务", tc.ChatID)
				if streamer != nil {
					streamer.Settle()
					if streamer.HasCommitted() && hooks.OnToolThought != nil {
						hooks.OnToolThought("", strings.TrimSpace(streamer.SentSentence()))
					}
					streamer.HardReset()
				}
				toolMsgs = append(toolMsgs,
					llm.ChatMessage{Role: "assistant", Content: res.Content},
					llm.ChatMessage{Role: "user", Content: "【系统拦截】你一旦直接输出文字回复，本轮就会立刻结束，物理手机会彻底停住不动！绝不能嘴上说「一题一题慢慢做/慢慢点/慢慢刷」却不启动后台持续任务！请现在立刻调用 `master_phone(action=\"start_roam\", goal=\"明确写清要持续完成的完整任务，如答完当前 B 站全部剩余转正题目直到提交/通过\", minutes=15)` 把它真正交给后台持久循环自动连续跑完，启动成功后再回复主人！"},
				)
				continue
			}

			// 强呼被模型误判输出 [SKIP] 或空白时自动重试最多 2 次
			hasStreamed := streamer != nil && streamer.HasCommitted() && streamer.SendErr() == nil
			if !hasStreamed && !res.IsFallback && hooks.ForceReply && tc.Mode == "group" && isSkipOrEmpty(res.Content) {
				log.Printf("[ToolLoop] [%s] 强呼收到 [SKIP]/空回复，触发强制回复重试", tc.ChatID)
				res = retryForceReply(toolMsgs, res)
			}

			// 已执行过工具但模型没再补总结正文：避免发送「幽夜回复了空字符」
			if !hasStreamed && toolsExecuted && strings.TrimSpace(loopLayoutRe.ReplaceAllString(res.Content, "")) == "" {
				res.Content = "弄好啦，快看看吧～"
			}
			return res, toolsExecuted, nil
		}

		// 工具调用轮次：处理模型顺带输出的阶段性台词（如“画板开工啦，等我一下下哦”）
		thought := cleanLoopThought(res.Content)
		if streamer != nil {
			streamer.Settle()
			if streamer.HasCommitted() && streamer.SendErr() == nil {
				committed := streamer.Committed()
				if thought != "" && !sentThoughts[thought] {
					sentThoughts[thought] = true
					rem := strings.TrimSpace(llm.StripCommittedPrefix(thought, committed))
					if hooks.OnToolThought != nil {
						hooks.OnToolThought(rem, thought)
					}
				} else if hooks.OnToolThought != nil && strings.TrimSpace(streamer.SentSentence()) != "" {
					hooks.OnToolThought("", strings.TrimSpace(streamer.SentSentence()))
				}
				streamer.HardReset()
			} else {
				streamer.Reset()
				if thought != "" && !sentThoughts[thought] {
					sentThoughts[thought] = true
					if hooks.OnToolThought != nil {
						hooks.OnToolThought(thought, thought)
					}
				}
			}
		} else if thought != "" && !sentThoughts[thought] {
			sentThoughts[thought] = true
			if hooks.OnToolThought != nil {
				hooks.OnToolThought(thought, thought)
			}
		}

		// 画图/改图动笔前必先应一声：若本轮模型没顺带说话，优先用 generate_image.ack_text，否则用自然幽夜短句兜底秒发
		assistantContent := res.Content
		if thought != "" {
			for _, call := range res.ToolCalls {
				if call.Function.Name == "generate_image" || call.Function.Name == "generate_group_poster" {
					drawAckSent = true
					break
				}
			}
		} else if !drawAckSent && hooks.OnToolThought != nil {
			for _, call := range res.ToolCalls {
				if call.Function.Name == "generate_image" || call.Function.Name == "generate_group_poster" {
					ack := pickDrawingAck(call.Function.Name, call.Function.Arguments, tc)
					if ack != "" && !sentThoughts[ack] {
						sentThoughts[ack] = true
						drawAckSent = true
						hooks.OnToolThought(ack, ack)
						if strings.TrimSpace(assistantContent) == "" {
							assistantContent = ack
						}
					}
					break
				}
			}
		}

		toolsExecuted = true

		toolMsgs = append(toolMsgs, llm.ChatMessage{
			Role:      "assistant",
			Content:   assistantContent,
			ToolCalls: res.ToolCalls,
		})

		skipMidTurnForLongTool := false
		var turnImages []ToolImage
		for _, call := range res.ToolCalls {
			if call.Function.Name == "generate_image" || call.Function.Name == "generate_group_poster" {
				skipMidTurnForLongTool = true
			}
			if call.Function.Name == "master_phone" {
				skipMidTurnForLongTool = true
				phoneUsed = true
				if strings.Contains(call.Function.Arguments, `"start_roam"`) {
					phoneRoamStarted = true
				}
				if effectiveMaxRounds < 18 {
					effectiveMaxRounds = 18
				}
			}
			sig := call.Function.Name + "::" + strings.TrimSpace(call.Function.Arguments)
			isPhoneTool := call.Function.Name == "master_phone"
			isBrowserStateful := (call.Function.Name == "open_webpage" && !strings.Contains(call.Function.Arguments, `"fetch"`)) ||
				(call.Function.Name == "master_pc" && strings.Contains(call.Function.Arguments, `"screenshot"`))
			var result ToolResult
			if !isPhoneTool && ((!isBrowserStateful && executedSigs[sig]) || (isBrowserStateful && sig == lastSig)) {
				result = ToolResult{
					Success: true,
					Content: "重复调用已跳过：这一步刚才已经执行过，结果在上一轮，直接继续就好。",
				}
			} else {
				executedSigs[sig] = true
				lastSig = sig
				result = reg.Execute(ctx, tc, call.Function.Name, call.Function.Arguments)
				if result.Success {
					switch call.Function.Name {
					case "send_markdown_card", "send_qq_file", "send_forward_msg":
						deliveredArtifact = true
					}
				}
			}
			if len(result.Images) > 0 {
				turnImages = append(turnImages, result.Images...)
			}
			encoded, _ := json.Marshal(result)
			rawJSON := string(encoded)
			if hooks.OnPersistToolResult != nil {
				hooks.OnPersistToolResult(call.Function.Name, rawJSON)
			}
			toolMsgs = append(toolMsgs, llm.ChatMessage{
				Role:       "tool",
				Name:       call.Function.Name,
				ToolCallID: call.ID,
				Content:    rawJSON,
			})
		}

		// 工具返回实时截屏/故事板画面时，直接以多模态 user 消息喂进当前视觉上下文（仅支持视觉线路，绝不落盘历史）
		if len(turnImages) > 0 && (client == nil || client.ActiveRoute().Capabilities.NativeVision) {
			parts := make([]map[string]any, 0, len(turnImages)+1)
			var labels []string
			for _, im := range turnImages {
				if strings.TrimSpace(im.Label) != "" {
					labels = append(labels, strings.TrimSpace(im.Label))
				}
			}
			header := "【系统附送·工具实时画面】请直接肉眼仔细看下面的真实截图核对屏幕内容、弹窗与按钮位置（严禁凭猜测乱说点对了），再决定下一步操作或如实汇报："
			if len(labels) > 0 {
				header += " " + strings.Join(labels, "；")
			}
			parts = append(parts, map[string]any{"type": "text", "text": header})
			for _, im := range turnImages {
				if strings.TrimSpace(im.DataURL) == "" {
					continue
				}
				parts = append(parts, map[string]any{
					"type": "image_url",
					"image_url": map[string]any{
						"url": im.DataURL,
					},
				})
			}
			if len(parts) > 1 {
				toolMsgs = append(toolMsgs, llm.ChatMessage{
					Role:    "user",
					Content: parts,
				})
			}
		}

		if effectiveMaxRounds >= 6 && round == effectiveMaxRounds-2 {
			toolMsgs = append(toolMsgs, llm.ChatMessage{
				Role:    "user",
				Content: "【系统提示】本轮工具步数即将用完，请不要再做多余探索，立刻整理你亲眼看到的真实画面与结果回答主人（若主人要你长期自主刷手机，直接调用 master_phone(action=\"start_roam\") 转后台继续）。",
			})
		}

		// 回合中途插话感知：工具执行间隙若本群刚来了新消息，顺手以尾部 user 补充并入本轮；
		// 但画图/生成群报耗时 60~90 秒，跳过合并让新闲聊留给下一轮，绝不把画图回复带跑题！
		if hooks.OnMidTurnDrain != nil && !skipMidTurnForLongTool {
			if extra := strings.TrimSpace(hooks.OnMidTurnDrain()); extra != "" {
				if hooks.SyncToolContext != nil {
					hooks.SyncToolContext(&tc)
				}
				toolMsgs = append(toolMsgs, llm.ChatMessage{
					Role:    "user",
					Content: extra,
				})
			}
		}
	}

	// 工具轮次用尽：收口纯文本回答（不传 tools，用尾部 user 提示绝不破坏 systemInstruction KV Cache）
	toolMsgs = append(toolMsgs, llm.ChatMessage{
		Role:    "user",
		Content: "【系统提示】工具调用轮次已经用完，请直接用已经拿到的结果自然回答，不要再输出任何工具调用标记。",
	})
	finalRes, err := client.Chat(ctx, toolMsgs, llm.ChatOptions{
		Temperature: &retryTemp,
		TopP:        &defaultTopP,
		Stream:      true,
		ChatID:      tc.ChatID,
		SessionID:   sessionID,
	})
	if err != nil {
		return nil, toolsExecuted, fmt.Errorf("tool loop exhausted final call: %w", err)
	}
	if !finalRes.IsFallback && hooks.ForceReply && tc.Mode == "group" && isSkipOrEmpty(finalRes.Content) {
		finalRes = retryForceReply(toolMsgs, finalRes)
	}
	if toolsExecuted && strings.TrimSpace(loopLayoutRe.ReplaceAllString(finalRes.Content, "")) == "" {
		finalRes.Content = "弄好啦，快看看吧～"
	}
	return finalRes, toolsExecuted, nil
}


func pickDrawingAck(toolName, rawArgs string, tc ToolContext) string {
	var parsed struct {
		AckText    string   `json:"ack_text"`
		ImagePaths []string `json:"image_paths"`
	}
	_ = json.Unmarshal([]byte(rawArgs), &parsed)
	if custom := cleanLoopThought(parsed.AckText); custom != "" {
		return custom
	}
	if toolName == "generate_group_poster" {
		return "收到啦，幽夜这就去排今天的手账群报，稍等一下下哦 (๑•̀ㅂ•́)و✧"
	}
	isEdit := len(parsed.ImagePaths) > 0
	var pool []string
	switch {
	case tc.IsMaster && isEdit:
		pool = []string{
			"好呀主人，这就按你说的改图，稍等幽夜一下下哦 (๑•̀ㅂ•́)و✧",
			"收到啦主人，人家这就动笔给你改好，马上就好~ (｀・ω・´)",
			"交给我吧主人，这就照着原图修一下，别着急哦 (￣▽￣)ノ",
		}
	case tc.IsMaster:
		pool = []string{
			"好呀主人，幽夜这就铺画板开工，稍等一下下哦 (๑•̀ㅂ•́)و✧",
			"收到啦主人，人家这就提笔画给你看，马上就好~ (｀・ω・´)",
			"哼，既然主人开口了，这就立刻动笔画啦，等我一会儿哦 (￣▽￣)ノ",
		}
	case isEdit:
		pool = []string{
			"好呀，这就按你说的改图，稍等一下下哦 (๑•̀ㅂ•́)و✧",
			"收到啦，幽夜这就动笔修一下，马上就好~ (｀・ω・´)",
		}
	default:
		pool = []string{
			"好呀，这就铺画板开工，稍等幽夜一下下哦 (๑•̀ㅂ•́)و✧",
			"收到啦，人家这就动笔画，马上就好~ (｀・ω・´)",
		}
	}
	idx := int(time.Now().UnixNano()/1e6) % len(pool)
	if idx < 0 {
		idx = -idx
	}
	return pool[idx]
}
