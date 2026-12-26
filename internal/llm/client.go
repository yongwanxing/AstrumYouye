package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"AstrumYouye/internal/config"
)

// ChatMessage 是发往 OpenAI 兼容接口的通用消息结构。
// Content 可为 string 或 []map[string]any（多模态 text + image_url 块）。
type ChatMessage struct {
	Role       string     `json:"role"`
	Content    any        `json:"content,omitempty"`
	Name       string     `json:"name,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
}

type ChatOptions struct {
	Temperature      *float64
	TopP             *float64
	FrequencyPenalty *float64
	PresencePenalty  *float64
	MaxTokens        int
	Tools            []map[string]any
	ToolChoice       any
	Stream           bool
	SessionID        string        // 可选：会话亲和标识（通过 HTTP X-Session-Id 供 CLIProxyAPI 等号池代理粘性复用同一凭证与 KV-Cache）
	IdleTimeout      time.Duration // 可选：覆盖默认 sock_read 静默超时（如长视频多模态解读传 120s）
	DisableBackup    bool          // 可选：禁止自动降级备线与触发主线熔断（如备线不支持原生视频）
	OnTextDelta      func(string)
	HasCommitted     func() bool
	OnStreamReset    func()
}

// Client 负责长连接池、块间静默超时看门狗、主备自动熔断与全模型方言适配。
type Client struct {
	cfg        *config.Config
	httpClient *http.Client

	mu              sync.Mutex
	degraded        bool
	lastFailTime    time.Time
	recoverySeconds float64
}

func NewClient(cfg *config.Config) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 32
	transport.MaxIdleConnsPerHost = 16
	transport.IdleConnTimeout = 90 * time.Second
	return &Client{
		cfg: cfg,
		// 不设总 Client.Timeout：由块间静默看门狗保护，绝不误杀长流式生成
		httpClient:      &http.Client{Transport: transport},
		recoverySeconds: 120.0,
	}
}

func (c *Client) IsDegraded() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.degraded {
		return false
	}
	if time.Since(c.lastFailTime).Seconds() >= c.recoverySeconds {
		return false
	}
	return true
}

func (c *Client) ResetCircuitBreaker() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.degraded = false
	c.lastFailTime = time.Time{}
}

func (c *Client) ActiveRoute() config.ModelRoute {
	primary, backup := c.cfg.PrimaryAndBackupRoutes()
	if c.IsDegraded() && strings.TrimSpace(backup.Model) != "" {
		return backup
	}
	return primary
}

// Chat 支持主线路优先、失败自动熔断切换备用线路（但一旦流式首句已发出，严禁重试/切线）。
func (c *Client) Chat(ctx context.Context, messages []ChatMessage, opts ChatOptions) (*ChatResult, error) {
	primary, backup := c.cfg.PrimaryAndBackupRoutes()
	useBackupFirst := c.IsDegraded() && strings.TrimSpace(backup.Model) != ""

	route := primary
	altRoute := backup
	if useBackupFirst {
		route = backup
		altRoute = primary
	}

	res, err := c.callRoute(ctx, route, messages, opts)
	if err == nil {
		if !useBackupFirst {
			c.ResetCircuitBreaker()
		}
		res.IsFallback = useBackupFirst
		return res, nil
	}

	// 上层主动取消（例如退出/超时/沙盒断开）：绝不触发熔断或重试备用线路
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// 流式首句已经发出：绝不重试或切备线，避免群里出现双份回复
	if opts.HasCommitted != nil && opts.HasCommitted() {
		return nil, fmt.Errorf("primary failed after stream committed: %w", err)
	}

	// 调用方显式禁用备线（如发送原生视频而备线不支持视频）：直接返回主线错误，不误触熔断
	if opts.DisableBackup {
		return nil, err
	}

	if !useBackupFirst {
		c.mu.Lock()
		c.degraded = true
		c.lastFailTime = time.Now()
		c.mu.Unlock()
	}

	if strings.TrimSpace(altRoute.Model) == "" || strings.TrimSpace(altRoute.BaseURL) == "" {
		return nil, err
	}
	if opts.OnStreamReset != nil {
		opts.OnStreamReset()
	}

	res2, err2 := c.callRoute(ctx, altRoute, messages, opts)
	if err2 != nil {
		return nil, fmt.Errorf("primary (%v) and backup (%v) both failed", err, err2)
	}
	res2.IsFallback = true
	return res2, nil
}

func (c *Client) callRoute(ctx context.Context, route config.ModelRoute, messages []ChatMessage, opts ChatOptions) (*ChatResult, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(route.BaseURL), "/")
	if strings.HasSuffix(baseURL, "/chat/completions") {
		baseURL = strings.TrimSuffix(baseURL, "/chat/completions")
	}
	endpoint := baseURL + "/chat/completions"

	wantStream := opts.Stream || opts.OnTextDelta != nil
	payload := map[string]any{
		"model":    route.Model,
		"messages": messages,
		"stream":   wantStream,
	}
	if opts.Temperature != nil {
		payload["temperature"] = *opts.Temperature
	}
	if opts.TopP != nil {
		payload["top_p"] = *opts.TopP
	}
	if opts.FrequencyPenalty != nil {
		payload["frequency_penalty"] = *opts.FrequencyPenalty
	}
	if opts.PresencePenalty != nil {
		payload["presence_penalty"] = *opts.PresencePenalty
	}
	if opts.MaxTokens > 0 {
		payload["max_tokens"] = opts.MaxTokens
	} else if route.MaxTokens > 0 {
		payload["max_tokens"] = route.MaxTokens
	}
	if len(opts.Tools) > 0 {
		payload["tools"] = opts.Tools
		if opts.ToolChoice != nil {
			payload["tool_choice"] = opts.ToolChoice
		} else {
			payload["tool_choice"] = "auto"
		}
	}

	if effort := strings.ToLower(strings.TrimSpace(route.ReasoningEffort)); effort != "" {
		switch effort {
		case "none", "low", "medium", "high", "xhigh":
			payload["reasoning_effort"] = effort
		}
	}

	modelCfg := c.cfg.GetModelConfig()
	disableThinking := !route.Thinking && modelCfg.DisableThinking
	payload = SanitizePayload(route.Model, route.BaseURL, payload, disableThinking)

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal llm payload: %w", err)
	}

	idleTimeout := opts.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = time.Duration(c.cfg.GetTimingConfig().RequestTimeout.SockRead * float64(time.Second))
	}
	if idleTimeout <= 0 {
		idleTimeout = 30 * time.Second
	}
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	wd := newSilenceWatchdog(idleTimeout, cancel)
	defer wd.stop()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if sid := strings.TrimSpace(opts.SessionID); sid != "" {
		req.Header.Set("X-Session-Id", sid)
		req.Header.Set("Session-Id", sid)
		req.Header.Set("X-Conversation-Id", sid)
	}
	if strings.TrimSpace(route.APIKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(route.APIKey))
	}

	started := time.Now()
	resp, err := c.httpClient.Do(req)
	if err != nil {
		if wd.fired() {
			return nil, fmt.Errorf("llm idle timeout (%s)", idleTimeout)
		}
		return nil, err
	}
	defer resp.Body.Close()

	body := &idleReadCloser{ReadCloser: resp.Body, wd: wd}
	if resp.StatusCode >= 400 {
		errRaw, _ := io.ReadAll(io.LimitReader(body, 64*1024))
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errRaw)))
	}

	ctype := strings.ToLower(resp.Header.Get("Content-Type"))
	if wantStream && !strings.Contains(ctype, "application/json") {
		res, err := ConsumeSSE(body, started, opts.OnTextDelta)
		if err != nil {
			if wd.fired() {
				return nil, fmt.Errorf("llm stream idle timeout (%s)", idleTimeout)
			}
			return nil, err
		}
		res.Model = route.Model
		return res, nil
	}

	// 非流式 JSON 兼容回退（限制单次响应最大 16MB 防内存放大）
	raw, err := io.ReadAll(io.LimitReader(body, 16<<20))
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Usage   Usage `json:"usage"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content          string     `json:"content"`
				ReasoningContent string     `json:"reasoning_content"`
				ToolCalls        []ToolCall `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode llm json: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return nil, errors.New("empty choices in llm response")
	}
	ch := parsed.Choices[0]
	content := ch.Message.Content
	if IsContentPolicyBlock(content) {
		return &ChatResult{
			Content:       "",
			FinishReason:  "content_filter",
			TotalDuration: time.Since(started),
			Model:         route.Model,
		}, nil
	}
	calls := ch.Message.ToolCalls
	if len(calls) == 0 {
		cleaned, recovered := RecoverTextToolCalls(content)
		if len(recovered) > 0 {
			content = cleaned
			calls = recovered
		}
	}
	return &ChatResult{
		Content:          content,
		ReasoningContent: ch.Message.ReasoningContent,
		ToolCalls:        calls,
		FinishReason:     ch.FinishReason,
		Usage:            parsed.Usage,
		TTFT:             time.Since(started),
		TotalDuration:    time.Since(started),
		Model:            route.Model,
	}, nil
}

type silenceWatchdog struct {
	timeout time.Duration
	timer   *time.Timer
	hit     atomic.Bool
}

func newSilenceWatchdog(timeout time.Duration, cancel context.CancelFunc) *silenceWatchdog {
	w := &silenceWatchdog{timeout: timeout}
	w.timer = time.AfterFunc(timeout, func() {
		w.hit.Store(true)
		cancel()
	})
	return w
}

func (w *silenceWatchdog) reset() { w.timer.Reset(w.timeout) }
func (w *silenceWatchdog) stop()  { w.timer.Stop() }
func (w *silenceWatchdog) fired() bool {
	return w.hit.Load()
}

type idleReadCloser struct {
	io.ReadCloser
	wd *silenceWatchdog
}

func (r *idleReadCloser) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		r.wd.reset()
	}
	return n, err
}
