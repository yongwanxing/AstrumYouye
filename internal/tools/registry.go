package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"AstrumYouye/internal/llm"
)

type ToolContext struct {
	ChatID   string
	Mode     string
	IsMaster bool
	UserID   int64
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
	return RunLoopWithMidTurn(ctx, client, reg, tc, messages, maxRounds, streamer, onPersistToolResult, nil)
}

// RunLoopWithMidTurn 执行多轮 ReAct 工具循环，并在每轮工具调用落盘后检查回合中途新插话：
// - 工具完整结果仅留在当轮 toolMessages 中供模型消费；
// - 回调 onPersistToolResult 用于把精简摘要（<=360 字）写入长期历史，绝不膨胀；
// - 回调 onMidTurnDrain 若返回非空新插话，则以尾部 user 消息追加，绝不破坏 system/历史 KV-Cache 前缀；
// - 同轮重复调用「同工具+同参数」自动去重；
// - 支持传入 FirstSentenceStreamer，命中工具调用时自动静音重置。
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
	if maxRounds <= 0 {
		maxRounds = 8
	}
	toolMsgs := make([]llm.ChatMessage, len(messages))
	copy(toolMsgs, messages)
	schemas := reg.OpenAISchemasFor(tc)

	executedSigs := map[string]bool{}
	toolsExecuted := false

	for round := 0; round < maxRounds; round++ {
		opts := llm.ChatOptions{
			Tools:      schemas,
			ToolChoice: "auto",
			Stream:     true,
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
			return res, toolsExecuted, nil
		}

		if streamer != nil && !streamer.HasCommitted() {
			streamer.Reset()
		}
		toolsExecuted = true

		toolMsgs = append(toolMsgs, llm.ChatMessage{
			Role:      "assistant",
			Content:   res.Content,
			ToolCalls: res.ToolCalls,
		})

		for _, call := range res.ToolCalls {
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
			if onPersistToolResult != nil {
				onPersistToolResult(call.Function.Name, rawJSON)
			}
			toolMsgs = append(toolMsgs, llm.ChatMessage{
				Role:       "tool",
				Name:       call.Function.Name,
				ToolCallID: call.ID,
				Content:    rawJSON,
			})
		}

		// 回合中途插话感知：工具执行间隙若本群刚来了新消息，顺手以尾部 user 补充并入本轮
		if onMidTurnDrain != nil {
			if extra := strings.TrimSpace(onMidTurnDrain()); extra != "" {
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
	finalRes, err := client.Chat(ctx, toolMsgs, llm.ChatOptions{Stream: true})
	if err != nil {
		return nil, toolsExecuted, fmt.Errorf("tool loop exhausted final call: %w", err)
	}
	return finalRes, toolsExecuted, nil
}
