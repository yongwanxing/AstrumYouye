package llm

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Dialect 标识目标上游网关/模型家族，便于精确适配参数与异常格式。
type Dialect string

const (
	DialectGeneric         Dialect = "generic"
	DialectGemini          Dialect = "gemini"
	DialectDeepSeek        Dialect = "deepseek"
	DialectOpenAIReasoning Dialect = "openai_reasoning"
	DialectClaude          Dialect = "claude"
)

func DetectDialect(model, baseURL string) Dialect {
	m := strings.ToLower(strings.TrimSpace(model))
	u := strings.ToLower(strings.TrimSpace(baseURL))
	blob := m + " " + u
	switch {
	case strings.Contains(blob, "generativelanguage.googleapis.com") ||
		strings.Contains(blob, "gemini") ||
		strings.Contains(blob, "gemma-"):
		return DialectGemini
	case (u != "" && strings.Contains(u, "deepseek")) ||
		(u == "" && strings.Contains(m, "deepseek")):
		return DialectDeepSeek
	case strings.HasPrefix(m, "o1") || strings.HasPrefix(m, "o3") || strings.HasPrefix(m, "o4"):
		return DialectOpenAIReasoning
	case strings.Contains(m, "claude"):
		return DialectClaude
	default:
		return DialectGeneric
	}
}

var contentPolicyMarkers = []string{
	"the prompt could not be submitted",
	"prompt contains sensitive words",
	"generative ai prohibited use policy",
}

// IsContentPolicyBlock 识别 Gemini/CPA 返回 HTTP 200 但正文实为策略拦截文案的情况。
func IsContentPolicyBlock(text string) bool {
	norm := strings.ToLower(strings.TrimSpace(text))
	if norm == "" {
		return false
	}
	for _, marker := range contentPolicyMarkers {
		if strings.Contains(norm, marker) {
			return true
		}
	}
	return false
}

// SanitizePayload 根据目标模型 Dialect 裁剪不兼容采样参数并注入思考开关与流式 usage。
func SanitizePayload(model, baseURL string, payload map[string]any, disableThinking bool) map[string]any {
	dialect := DetectDialect(model, baseURL)
	if _, exists := payload["reasoning_effort"]; !exists && disableThinking {
		switch dialect {
		case DialectDeepSeek, DialectGemini:
			payload["reasoning_effort"] = "none"
		case DialectOpenAIReasoning:
			payload["reasoning_effort"] = "low"
		}
	}
	if strings.Contains(strings.ToLower(model), "vl") {
		delete(payload, "response_format")
	}
	if dialect == DialectGemini {
		delete(payload, "frequency_penalty")
		delete(payload, "presence_penalty")
		delete(payload, "logit_bias")
	}
	if streamVal, ok := payload["stream"].(bool); ok && streamVal {
		if _, exists := payload["stream_options"]; !exists {
			payload["stream_options"] = map[string]any{"include_usage": true}
		}
	}
	return payload
}

var (
	xmlToolCallRe = regexp.MustCompile(`(?s)<tool_call>\s*(\{.*?\})\s*</tool_call>`)
	dsmlBlockRe   = regexp.MustCompile(`(?s)<[｜|]{2}DSML[｜|]{2}invoke\s+name="([^"]+)"[^>]*>(.*?)</[｜|]{2}DSML[｜|]{2}invoke>`)
	dsmlParamRe   = regexp.MustCompile(`(?s)<[｜|]{2}DSML[｜|]{2}parameter\s+name="([^"]+)"[^>]*>(.*?)</[｜|]{2}DSML[｜|]{2}parameter>`)
)

// RecoverTextToolCalls 当 DeepSeek 等网关把 tool_calls 写成 XML 或 DSML 文本时，还原为结构化 ToolCall。
func RecoverTextToolCalls(content string) (cleaned string, calls []ToolCall) {
	if content == "" {
		return "", nil
	}
	// 1. XML <tool_call>{"name": "...", "arguments": {...}}</tool_call>
	if strings.Contains(content, "<tool_call>") {
		idx := 0
		cleaned = xmlToolCallRe.ReplaceAllStringFunc(content, func(m string) string {
			sub := xmlToolCallRe.FindStringSubmatch(m)
			if len(sub) < 2 {
				return m
			}
			var obj struct {
				Name      string `json:"name"`
				Arguments any    `json:"arguments"`
			}
			if err := json.Unmarshal([]byte(sub[1]), &obj); err != nil || strings.TrimSpace(obj.Name) == "" {
				return ""
			}
			argBytes, _ := json.Marshal(obj.Arguments)
			idx++
			calls = append(calls, ToolCall{
				ID:   fmt.Sprintf("recovered_xml_%d", idx),
				Type: "function",
				Function: ToolFunction{
					Name:      strings.TrimSpace(obj.Name),
					Arguments: string(argBytes),
				},
			})
			return ""
		})
		return strings.TrimSpace(cleaned), calls
	}

	// 2. DeepSeek DSML markup
	if strings.Contains(content, "DSML") {
		idx := 0
		cleaned = dsmlBlockRe.ReplaceAllStringFunc(content, func(m string) string {
			sub := dsmlBlockRe.FindStringSubmatch(m)
			if len(sub) < 3 {
				return m
			}
			name := strings.TrimSpace(sub[1])
			body := sub[2]
			args := map[string]any{}
			for _, pm := range dsmlParamRe.FindAllStringSubmatch(body, -1) {
				if len(pm) >= 3 {
					args[strings.TrimSpace(pm[1])] = strings.TrimSpace(pm[2])
				}
			}
			argBytes, _ := json.Marshal(args)
			idx++
			calls = append(calls, ToolCall{
				ID:   fmt.Sprintf("recovered_dsml_%d", idx),
				Type: "function",
				Function: ToolFunction{
					Name:      name,
					Arguments: string(argBytes),
				},
			})
			return ""
		})
		return strings.TrimSpace(cleaned), calls
	}
	return content, nil
}
