package llm

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

type ToolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

type Usage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptCacheHit      int `json:"prompt_cache_hit_tokens,omitempty"`
	PromptCacheMiss     int `json:"prompt_cache_miss_tokens,omitempty"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details,omitempty"`
	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details,omitempty"`
}

func (u Usage) CachedTokens() int {
	if u.PromptCacheHit > 0 {
		return u.PromptCacheHit
	}
	if u.PromptTokensDetails != nil {
		return u.PromptTokensDetails.CachedTokens
	}
	return 0
}

func (u Usage) ReasoningTokens() int {
	if u.CompletionTokensDetails != nil {
		return u.CompletionTokensDetails.ReasoningTokens
	}
	return 0
}

// ChatResult 表示一次 SSE 或非流式 LLM 调用的完整聚合结果。
type ChatResult struct {
	Content          string
	ReasoningContent string
	ToolCalls        []ToolCall
	FinishReason     string
	Usage            Usage
	TTFT             time.Duration
	TotalDuration    time.Duration
	IsFallback       bool
	Model            string
}

type sseFrame struct {
	Error   any    `json:"error"`
	Usage   *Usage `json:"usage"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Delta        struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
}

// ConsumeSSE 逐行消费 OpenAI 兼容 SSE 流，实时推送正文增量并聚合 tool_calls 与 usage。
func ConsumeSSE(reader io.Reader, started time.Time, onDelta func(string)) (*ChatResult, error) {
	var contentBuf strings.Builder
	var reasonBuf strings.Builder
	toolByIdx := map[int]*ToolCall{}
	var finishReason string
	var usage Usage
	var firstTokenAt time.Time
	deltasMuted := false

	br := bufio.NewReaderSize(reader, 64*1024)
	for {
		line, readErr := br.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, ":") && !strings.HasPrefix(trimmed, "event:") && strings.HasPrefix(trimmed, "data:") {
				data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if data == "[DONE]" {
					break
				}
				if data != "" {
					var frame sseFrame
					if err := json.Unmarshal([]byte(data), &frame); err == nil {
						if frame.Error != nil {
							return nil, fmt.Errorf("sse error: %v", frame.Error)
						}
						if frame.Usage != nil && (frame.Usage.PromptTokens > 0 || frame.Usage.CompletionTokens > 0 || frame.Usage.TotalTokens > 0) {
							usage = *frame.Usage
						}
						for _, ch := range frame.Choices {
							if ch.FinishReason != "" {
								finishReason = ch.FinishReason
							}
							if ch.Delta.ReasoningContent != "" {
								reasonBuf.WriteString(ch.Delta.ReasoningContent)
							}
							if len(ch.Delta.ToolCalls) > 0 {
								deltasMuted = true
								for _, tc := range ch.Delta.ToolCalls {
									acc, ok := toolByIdx[tc.Index]
									if !ok {
										acc = &ToolCall{Type: "function"}
										toolByIdx[tc.Index] = acc
									}
									if tc.ID != "" {
										acc.ID = tc.ID
									}
									if tc.Type != "" {
										acc.Type = tc.Type
									}
									if tc.Function.Name != "" {
										acc.Function.Name += tc.Function.Name
									}
									if tc.Function.Arguments != "" {
										acc.Function.Arguments += tc.Function.Arguments
									}
								}
							}
							if ch.Delta.Content != "" {
								if firstTokenAt.IsZero() {
									firstTokenAt = time.Now()
								}
								contentBuf.WriteString(ch.Delta.Content)
								if onDelta != nil && !deltasMuted {
									if IsContentPolicyBlock(contentBuf.String()) {
										deltasMuted = true
									} else {
										onDelta(ch.Delta.Content)
									}
								}
							}
						}
					}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, readErr
		}
	}

	fullContent := contentBuf.String()
	totalDur := time.Since(started)
	var ttft time.Duration
	if !firstTokenAt.IsZero() {
		ttft = firstTokenAt.Sub(started)
	}

	if IsContentPolicyBlock(fullContent) {
		return &ChatResult{
			Content:       "",
			FinishReason:  "content_filter",
			TotalDuration: totalDur,
		}, nil
	}

	var calls []ToolCall
	if len(toolByIdx) > 0 {
		indices := make([]int, 0, len(toolByIdx))
		for idx := range toolByIdx {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		for _, idx := range indices {
			calls = append(calls, *toolByIdx[idx])
		}
	} else {
		cleaned, recovered := RecoverTextToolCalls(fullContent)
		if len(recovered) > 0 {
			fullContent = cleaned
			calls = recovered
		}
	}

	if finishReason == "" {
		finishReason = "stop"
	}

	return &ChatResult{
		Content:          fullContent,
		ReasoningContent: reasonBuf.String(),
		ToolCalls:        calls,
		FinishReason:     finishReason,
		Usage:            usage,
		TTFT:             ttft,
		TotalDuration:    totalDur,
	}, nil
}
