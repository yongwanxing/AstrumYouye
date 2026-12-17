package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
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

type ToolResult struct {
	Success bool   `json:"success"`
	Content string `json:"content"`
	Error   string `json:"error,omitempty"`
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
	loopLayoutRe   = regexp.MustCompile(`(?is)<\s*layout\s*>.*?</\s*layout\s*>|[\[［【]\s*layout\s*[\]］】].*?[\[［【]\s*/\s*layout\s*[\]］】]`)
	loopMemeRe     = regexp.MustCompile(`(?s)[\[【［〔]\s*(?i:meme)\s*[:：].+?[\]】］〕]`)
	loopSkipRe     = regexp.MustCompile(`(?i)^\s*\W{0,3}\s*(?:<\s*skip\s*/?\s*>|[\[［【〔]\s*skip\s*[\]］】〕])`)
)

// PromisesDrawing 1:1 复刻 Python engine_reply.promises_drawing：识别「嘴上说这就画却忘调 generate_image」。
func PromisesDrawing(text string) bool {
	if strings.TrimSpace(text) == "" || drawNegativeRe.MatchString(text) {
		return false
	}
	return drawPromiseRe.MatchString(text)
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
	toolMsgs := make([]llm.ChatMessage, len(messages))
	copy(toolMsgs, messages)
	schemas := reg.OpenAISchemasFor(tc)

	defaultTemp := 0.9
	defaultTopP := 0.8
	defaultFreqPen := 0.3
	defaultPresPen := 0.2
	retryTemp := 0.8

	executedSigs := map[string]bool{}
	sentThoughts := map[string]bool{}
	toolsExecuted := false
	drawForced := false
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

	for round := 0; round < maxRounds; round++ {
		opts := llm.ChatOptions{
			Temperature:      &defaultTemp,
			TopP:             &defaultTopP,
			FrequencyPenalty: &defaultFreqPen,
			PresencePenalty:  &defaultPresPen,
			Tools:            schemas,
			ToolChoice:       "auto",
			Stream:           true,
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
		for _, call := range res.ToolCalls {
			if call.Function.Name == "generate_image" || call.Function.Name == "generate_group_poster" {
				skipMidTurnForLongTool = true
			}
			sig := call.Function.Name + "::" + strings.TrimSpace(call.Function.Arguments)
			var result ToolResult
			if executedSigs[sig] {
				result = ToolResult{
					Success: true,
					Content: "重复调用已跳过：这一步刚才已经执行过，结果在上一轮，直接继续就好。",
				}
			} else {
				executedSigs[sig] = true
				result = reg.Execute(ctx, tc, call.Function.Name, call.Function.Arguments)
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

		// 回合中途插话感知：工具执行间隙若本群刚来了新消息，顺手以尾部 user 补充并入本轮；
		// 但画图/生成群报耗时 60~90 秒，跳过合并让新闲聊留给下一轮，绝不把画图回复带跑题！
		if hooks.OnMidTurnDrain != nil && !skipMidTurnForLongTool {
			if extra := strings.TrimSpace(hooks.OnMidTurnDrain()); extra != "" {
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
