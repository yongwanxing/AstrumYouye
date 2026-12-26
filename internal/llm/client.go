package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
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
	ChatID           string        // 可选：会话 ID（群号/私聊 QQ），用于支持多群独立模型路由
	SessionID        string        // 可选：会话亲和标识（通过 HTTP X-Session-Id 供 CLIProxyAPI 等号池代理粘性复用同一凭证与 KV-Cache）
	IdleTimeout      time.Duration // 可选：覆盖默认 sock_read 静默超时（如长视频多模态解读传 120s）
	DisableBackup    bool          // 可选：禁止自动降级备线与触发主线熔断（如备线不支持原生视频）
	Background       bool          // 可选：标记为后台低优先级任务（自动写日记/黑话/空间/陪伴/定时群报），独立并发限流、优先让路主聊、独立连接池且失败不污染主线熔断
	OnTextDelta      func(string)
	HasCommitted     func() bool
	OnStreamReset    func()
}

type bgLaneCtxKey struct{}

// WithBackground 返回携带后台低优先级 LLM 通道标记的上下文（适用于跨函数透传如定时群报）。
func WithBackground(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, bgLaneCtxKey{}, true)
}

// IsBackgroundContext 判断上下文是否标记为后台低优先级 LLM 通道。
func IsBackgroundContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(bgLaneCtxKey{}).(bool)
	return v
}

// Client 负责长连接池、块间静默超时看门狗、主备自动熔断、前后台并发/连接隔离与全模型方言适配。
type Client struct {
	cfg          *config.Config
	httpClient   *http.Client
	bgHTTPClient *http.Client

	bgSem      chan struct{} // 后台任务并发信号量（默认 1，避免日记/黑话/空间/海报同时打满上游）
	bgYieldMax time.Duration // 前台活跃时后台单次最多让路时长（避免持续聊天导致后台永久饿死）

	fgMu     sync.Mutex
	fgActive int
	fgIdleCh chan struct{}

	mu              sync.Mutex
	degradedUntil   map[string]time.Time // 按线路 (baseURL|model) 独立熔断，避免 A 群的 Gemini 503 连坐 B 群的 GPT
	recoverySeconds float64
}

func routeCircuitKey(r config.ModelRoute) string {
	return strings.TrimRight(strings.TrimSpace(r.BaseURL), "/") + "|" + strings.TrimSpace(r.Model)
}

func NewClient(cfg *config.Config) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 32
	transport.MaxIdleConnsPerHost = 16
	transport.IdleConnTimeout = 90 * time.Second

	bgTransport := http.DefaultTransport.(*http.Transport).Clone()
	bgTransport.MaxIdleConns = 8
	bgTransport.MaxIdleConnsPerHost = 2
	bgTransport.IdleConnTimeout = 60 * time.Second

	idleCh := make(chan struct{})
	close(idleCh)

	return &Client{
		cfg: cfg,
		// 不设总 Client.Timeout：由块间静默看门狗保护，绝不误杀长流式生成
		httpClient:      &http.Client{Transport: transport},
		bgHTTPClient:    &http.Client{Transport: bgTransport},
		bgSem:           make(chan struct{}, 1),
		bgYieldMax:      8 * time.Second,
		fgIdleCh:        idleCh,
		degradedUntil:   map[string]time.Time{},
		recoverySeconds: 120.0,
	}
}

func (c *Client) fgEnter() {
	c.fgMu.Lock()
	if c.fgActive == 0 {
		c.fgIdleCh = make(chan struct{})
	}
	c.fgActive++
	c.fgMu.Unlock()
}

func (c *Client) fgLeave() {
	c.fgMu.Lock()
	c.fgActive--
	if c.fgActive == 0 {
		close(c.fgIdleCh)
	}
	c.fgMu.Unlock()
}

func (c *Client) acquireBackgroundLane(ctx context.Context) (func(), error) {
	if c.bgSem != nil {
		select {
		case c.bgSem <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	release := func() {
		if c.bgSem != nil {
			<-c.bgSem
		}
	}

	c.fgMu.Lock()
	idleCh := c.fgIdleCh
	c.fgMu.Unlock()

	if idleCh != nil {
		select {
		case <-idleCh:
			// 前台当前空闲，后台立刻放行
		default:
			yieldMax := c.bgYieldMax
			if yieldMax <= 0 {
				yieldMax = 8 * time.Second
			}
			timer := time.NewTimer(yieldMax)
			select {
			case <-idleCh:
				timer.Stop()
			case <-timer.C:
				// 达到有界让路上限，放行以防后台任务在热聊期永久饿死
			case <-ctx.Done():
				timer.Stop()
				release()
				return nil, ctx.Err()
			}
		}
	}
	return release, nil
}

func (c *Client) isRouteDegraded(r config.ModelRoute) bool {
	key := routeCircuitKey(r)
	if key == "|" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	until, ok := c.degradedUntil[key]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(c.degradedUntil, key)
		return false
	}
	return true
}

func (c *Client) markRouteDegraded(r config.ModelRoute) {
	key := routeCircuitKey(r)
	if key == "|" {
		return
	}
	rec := c.recoverySeconds
	if rec <= 0 {
		rec = 120.0
	}
	c.mu.Lock()
	if c.degradedUntil == nil {
		c.degradedUntil = map[string]time.Time{}
	}
	c.degradedUntil[key] = time.Now().Add(time.Duration(rec * float64(time.Second)))
	c.mu.Unlock()
}

func (c *Client) clearRouteDegraded(r config.ModelRoute) {
	key := routeCircuitKey(r)
	c.mu.Lock()
	delete(c.degradedUntil, key)
	c.mu.Unlock()
}

func (c *Client) IsDegraded() bool {
	return c.IsDegradedForChat("")
}

func (c *Client) IsDegradedForChat(chatID string) bool {
	primary, _ := c.cfg.PrimaryAndBackupRoutesForChat(chatID)
	return c.isRouteDegraded(primary)
}

func (c *Client) ResetCircuitBreaker() {
	c.mu.Lock()
	c.degradedUntil = map[string]time.Time{}
	c.mu.Unlock()
}

func (c *Client) ActiveRoute() config.ModelRoute {
	return c.ActiveRouteForChat("")
}

func (c *Client) ActiveRouteForChat(chatID string) config.ModelRoute {
	primary, backup := c.cfg.PrimaryAndBackupRoutesForChat(chatID)
	if c.isRouteDegraded(primary) && strings.TrimSpace(backup.Model) != "" {
		return backup
	}
	return primary
}

// Chat 支持多群独立模型路由、主线路优先、按线路独立熔断切换备用线路（但一旦流式首句已发出，严禁重试/切线）。
// 后台任务（opts.Background 或 llm.WithBackground(ctx)）自动走独立并发信号量、前台让路与独立连接池，且失败不会污染前台主线熔断器。
func (c *Client) Chat(ctx context.Context, messages []ChatMessage, opts ChatOptions) (*ChatResult, error) {
	isBG := opts.Background || IsBackgroundContext(ctx)
	if isBG {
		release, err := c.acquireBackgroundLane(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
	} else {
		c.fgEnter()
		defer c.fgLeave()
	}

	primary, backup := c.cfg.PrimaryAndBackupRoutesForChat(opts.ChatID)
	useBackupFirst := c.isRouteDegraded(primary) && strings.TrimSpace(backup.Model) != ""

	route := primary
	altRoute := backup
	if useBackupFirst {
		route = backup
		altRoute = primary
	}

	res, err := c.callRoute(ctx, route, messages, opts, isBG)
	if err == nil {
		if !isBG && !useBackupFirst {
			c.clearRouteDegraded(primary)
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

	// 后台任务失败绝不污染前台主线熔断状态（避免一次写日记/空间超时把主聊强制切到备线）
	breakerNote := ""
	if !isBG && !useBackupFirst {
		c.markRouteDegraded(primary)
		breakerNote = fmt.Sprintf("（已为 %s 熔断 %.0fs）", primary.Model, c.recoverySeconds)
	}

	if strings.TrimSpace(altRoute.Model) == "" || strings.TrimSpace(altRoute.BaseURL) == "" {
		return nil, err
	}
	log.Printf("[LLM] 线路 %s(%s) 调用失败 (%v)，自动降级切往 %s(%s)%s",
		route.Model, route.Profile, err, altRoute.Model, altRoute.Profile, breakerNote)
	if opts.OnStreamReset != nil {
		opts.OnStreamReset()
	}

	res2, err2 := c.callRoute(ctx, altRoute, messages, opts, isBG)
	if err2 != nil {
		return nil, fmt.Errorf("primary (%v) and backup (%v) both failed", err, err2)
	}
	res2.IsFallback = true
	return res2, nil
}

func (c *Client) callRoute(ctx context.Context, route config.ModelRoute, messages []ChatMessage, opts ChatOptions, isBG bool) (*ChatResult, error) {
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

	if effort := strings.ToLower(strings.TrimSpace(route.ReasoningEffort)); effort != "" && !config.ModelHasExplicitEffortSuffix(route.Model) {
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
	httpCli := c.httpClient
	if isBG && c.bgHTTPClient != nil {
		httpCli = c.bgHTTPClient
	}
	resp, err := httpCli.Do(req)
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
