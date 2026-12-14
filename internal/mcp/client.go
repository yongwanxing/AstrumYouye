package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/tools"
)

const mcpProtocolVersion = "2024-11-05"

// ToolInfo 描述 MCP 服务端暴露的单个工具定义。
type ToolInfo struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Client 表示单个 MCP 服务端的连接器（支持 Streamable HTTP 与懒加载 stdio）。
type Client struct {
	cfg        config.MCPServerConfig
	httpClient *http.Client
	reqSeq     atomic.Int64

	mu          sync.Mutex
	initialized bool
	sessionID   string
	lastUsed    time.Time

	// stdio 懒加载进程状态
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Scanner
}

func NewClient(cfg config.MCPServerConfig) *Client {
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &Client{
		cfg: cfg,
		httpClient: &http.Client{
			Timeout: timeout,
		},
	}
}

func (c *Client) transport() string {
	t := strings.ToLower(strings.TrimSpace(c.cfg.Transport))
	if t == "" {
		if strings.TrimSpace(c.cfg.URL) != "" {
			return "http"
		}
		return "stdio"
	}
	return t
}

func (c *Client) callTimeout() time.Duration {
	if c.cfg.TimeoutSeconds > 0 {
		return time.Duration(c.cfg.TimeoutSeconds) * time.Second
	}
	return 30 * time.Second
}

func (c *Client) idleTTL() time.Duration {
	if c.cfg.IdleTTLSeconds > 0 {
		return time.Duration(c.cfg.IdleTTLSeconds) * time.Second
	}
	return 300 * time.Second
}

// ListTools 向服务端查询可用工具列表（自动完成 initialize 握手）。
func (c *Client) ListTools(ctx context.Context) ([]ToolInfo, error) {
	raw, err := c.call(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Tools []ToolInfo `json:"tools"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("parse tools/list: %w", err)
	}
	return parsed.Tools, nil
}

// CallTool 调用指定远程 MCP 工具并整理返回文本。
func (c *Client) CallTool(ctx context.Context, name string, args map[string]any) (string, bool, error) {
	if args == nil {
		args = map[string]any{}
	}
	raw, err := c.call(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	if err != nil {
		return "", false, err
	}
	var parsed struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			MimeType string `json:"mimeType"`
			Resource *struct {
				URI  string `json:"uri"`
				Text string `json:"text"`
			} `json:"resource"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return strings.TrimSpace(string(raw)), false, nil
	}
	var parts []string
	for _, item := range parsed.Content {
		switch item.Type {
		case "text":
			if s := strings.TrimSpace(item.Text); s != "" {
				parts = append(parts, s)
			}
		case "image":
			mt := item.MimeType
			if mt == "" {
				mt = "image"
			}
			parts = append(parts, fmt.Sprintf("[MCP 返回图片: %s]", mt))
		case "resource":
			if item.Resource != nil {
				if s := strings.TrimSpace(item.Resource.Text); s != "" {
					parts = append(parts, s)
				} else if item.Resource.URI != "" {
					parts = append(parts, "[MCP 资源: "+item.Resource.URI+"]")
				}
			}
		default:
			if s := strings.TrimSpace(item.Text); s != "" {
				parts = append(parts, s)
			}
		}
	}
	out := strings.Join(parts, "\n")
	if out == "" {
		out = strings.TrimSpace(string(raw))
	}
	return out, parsed.IsError, nil
}

// Close 主动释放 stdio 子进程与会话状态。
func (c *Client) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeStdioLocked()
	c.initialized = false
	c.sessionID = ""
}

// ReapIfIdle 检查并回收空闲超时的 stdio 子进程，保障云端零空闲内存占用。
func (c *Client) ReapIfIdle(now time.Time) bool {
	if c.transport() != "stdio" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cmd == nil || c.lastUsed.IsZero() {
		return false
	}
	if now.Sub(c.lastUsed) < c.idleTTL() {
		return false
	}
	c.closeStdioLocked()
	c.initialized = false
	log.Printf("[MCP] stdio 服务 %q 空闲超时，已自动释放子进程", c.cfg.Name)
	return true
}

func (c *Client) closeStdioLocked() {
	if c.stdin != nil {
		_ = c.stdin.Close()
		c.stdin = nil
	}
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
		_ = c.cmd.Wait()
	}
	c.cmd = nil
	c.stdout = nil
}

func (c *Client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	callCtx, cancel := context.WithTimeout(ctx, c.callTimeout())
	defer cancel()

	if err := c.ensureInitializedLocked(callCtx); err != nil {
		return nil, err
	}
	res, err := c.sendRequestLocked(callCtx, method, params)
	if err != nil && c.transport() == "http" && strings.Contains(err.Error(), "session_expired") {
		// 会话失效时自动重握手一次
		c.initialized = false
		c.sessionID = ""
		if err2 := c.ensureInitializedLocked(callCtx); err2 != nil {
			return nil, err2
		}
		res, err = c.sendRequestLocked(callCtx, method, params)
	}
	if err == nil {
		c.lastUsed = time.Now()
	}
	return res, err
}

func (c *Client) ensureInitializedLocked(ctx context.Context) error {
	if c.transport() == "stdio" && c.cmd == nil {
		if err := c.spawnStdioLocked(); err != nil {
			return err
		}
		c.initialized = false
	}
	if c.initialized {
		return nil
	}
	initParams := map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    "AstrumYouye",
			"version": "1.0.0",
		},
	}
	if _, err := c.sendRequestLocked(ctx, "initialize", initParams); err != nil {
		return fmt.Errorf("mcp initialize(%s): %w", c.cfg.Name, err)
	}
	_ = c.sendNotificationLocked(ctx, "notifications/initialized", map[string]any{})
	c.initialized = true
	c.lastUsed = time.Now()
	return nil
}

func (c *Client) spawnStdioLocked() error {
	bin := strings.TrimSpace(c.cfg.Command)
	if bin == "" {
		return fmt.Errorf("mcp stdio server %q missing command", c.cfg.Name)
	}
	cmd := exec.Command(bin, c.cfg.Args...)
	if len(c.cfg.Env) > 0 {
		env := os.Environ()
		for k, v := range c.cfg.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return fmt.Errorf("start mcp stdio %q: %w", bin, err)
	}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	c.cmd = cmd
	c.stdin = stdin
	c.stdout = sc
	return nil
}

func (c *Client) sendRequestLocked(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.reqSeq.Add(1)
	req := rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}
	if c.transport() == "http" {
		return c.sendHTTPLocked(ctx, req)
	}
	return c.sendStdioLocked(ctx, req)
}

func (c *Client) sendNotificationLocked(ctx context.Context, method string, params any) error {
	req := rpcRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	if c.transport() == "http" {
		_, err := c.sendHTTPLocked(ctx, req)
		return err
	}
	if c.stdin == nil {
		return nil
	}
	line, _ := json.Marshal(req)
	_, err := c.stdin.Write(append(line, '\n'))
	return err
}

func (c *Client) sendStdioLocked(ctx context.Context, req rpcRequest) (json.RawMessage, error) {
	if c.stdin == nil || c.stdout == nil {
		return nil, fmt.Errorf("stdio pipe closed")
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if _, err := c.stdin.Write(append(payload, '\n')); err != nil {
		c.closeStdioLocked()
		return nil, fmt.Errorf("stdio write failed: %w", err)
	}

	type scanResult struct {
		line string
		ok   bool
		err  error
	}
	scanner := c.stdout
	if scanner == nil {
		return nil, fmt.Errorf("stdio pipe closed")
	}
	ch := make(chan scanResult, 1)
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				ch <- scanResult{ok: false, err: fmt.Errorf("stdio scan panic: %v", rec)}
			}
		}()
		for scanner.Scan() {
			txt := strings.TrimSpace(scanner.Text())
			if txt == "" || !strings.HasPrefix(txt, "{") {
				continue
			}
			// 跳过服务端主动推送的 notification（没有 id 字段）
			var probe rpcResponse
			if json.Unmarshal([]byte(txt), &probe) == nil && len(probe.ID) == 0 {
				continue
			}
			ch <- scanResult{line: txt, ok: true}
			return
		}
		ch <- scanResult{ok: false, err: scanner.Err()}
	}()

	select {
	case <-ctx.Done():
		c.closeStdioLocked()
		return nil, ctx.Err()
	case r := <-ch:
		if !r.ok {
			c.closeStdioLocked()
			if r.err != nil {
				return nil, r.err
			}
			return nil, io.EOF
		}
		var resp rpcResponse
		if err := json.Unmarshal([]byte(r.line), &resp); err != nil {
			return nil, fmt.Errorf("parse stdio rpc response: %w", err)
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("mcp error %d: %s", resp.Error.Code, resp.Error.Message)
		}
		return resp.Result, nil
	}
}

func (c *Client) sendHTTPLocked(ctx context.Context, req rpcRequest) (json.RawMessage, error) {
	endpoint := strings.TrimSpace(c.cfg.URL)
	if endpoint == "" {
		return nil, fmt.Errorf("mcp http server %q missing url", c.cfg.Name)
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "application/json, text/event-stream")
	if c.sessionID != "" {
		hreq.Header.Set("Mcp-Session-Id", c.sessionID)
	}
	for k, v := range c.cfg.Headers {
		hreq.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(hreq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if sid := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); sid != "" {
		c.sessionID = sid
	}
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	if resp.StatusCode == http.StatusNotFound && c.sessionID != "" {
		return nil, fmt.Errorf("session_expired: HTTP 404")
	}
	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawBody)))
	}
	if req.ID == 0 {
		return nil, nil
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	var rpcResp rpcResponse
	if strings.Contains(ct, "text/event-stream") {
		parsed, ok := parseSSERPCResponse(rawBody)
		if !ok {
			return nil, fmt.Errorf("empty SSE response from %s", endpoint)
		}
		rpcResp = parsed
	} else {
		if err := json.Unmarshal(rawBody, &rpcResp); err != nil {
			return nil, fmt.Errorf("parse http mcp json: %w", err)
		}
	}
	if rpcResp.Error != nil {
		return nil, fmt.Errorf("mcp error %d: %s", rpcResp.Error.Code, rpcResp.Error.Message)
	}
	return rpcResp.Result, nil
}

func parseSSERPCResponse(raw []byte) (rpcResponse, bool) {
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 16*1024), 4*1024*1024)
	var last rpcResponse
	var found bool
	var dataBuf []string

	flush := func() {
		if len(dataBuf) == 0 {
			return
		}
		joined := strings.TrimSpace(strings.Join(dataBuf, "\n"))
		dataBuf = nil
		if joined == "" || !strings.HasPrefix(joined, "{") {
			return
		}
		var cand rpcResponse
		if json.Unmarshal([]byte(joined), &cand) == nil && (len(cand.ID) > 0 || cand.Result != nil || cand.Error != nil) {
			last = cand
			found = true
		}
	}

	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataBuf = append(dataBuf, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	flush()
	return last, found
}

// Manager 统一管理所有配置的外部 MCP 服务并注册到 tools.Registry。
type Manager struct {
	clients []*Client
	stopCh  chan struct{}
	once    sync.Once
}

func NewManager(servers []config.MCPServerConfig) *Manager {
	m := &Manager{stopCh: make(chan struct{})}
	for _, s := range servers {
		if !s.Enabled {
			continue
		}
		m.clients = append(m.clients, NewClient(s))
	}
	if len(m.clients) > 0 {
		go m.reapLoop()
	}
	return m
}

func (m *Manager) reapLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.stopCh:
			return
		case now := <-ticker.C:
			for _, cl := range m.clients {
				cl.ReapIfIdle(now)
			}
		}
	}
}

// RegisterAll 发现所有已启用 MCP 服务的工具并注册进 tools.Registry；单个服务异常不会阻断主程序启动。
func (m *Manager) RegisterAll(ctx context.Context, reg *tools.Registry) int {
	if reg == nil || len(m.clients) == 0 {
		return 0
	}
	total := 0
	for _, cl := range m.clients {
		discCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		list, err := cl.ListTools(discCtx)
		cancel()
		if err != nil {
			log.Printf("[MCP] 连接服务 %q (%s) 失败，已跳过: %v", cl.cfg.Name, cl.transport(), err)
			cl.Close()
			continue
		}
		// stdio 服务启动期发现完工具后即刻释放子进程，保持云端零常驻内存，待真正调用时再懒拉起
		if cl.transport() == "stdio" {
			cl.Close()
		}
		prefix := strings.TrimSpace(cl.cfg.Prefix)
		for _, t := range list {
			remoteName := strings.TrimSpace(t.Name)
			if remoteName == "" {
				continue
			}
			localName := prefix + remoteName
			clientRef := cl
			masterOnly := cl.cfg.MasterPrivateOnly
			desc := strings.TrimSpace(t.Description)
			if desc == "" {
				desc = fmt.Sprintf("外部 MCP 服务 %s 提供的工具 %s", cl.cfg.Name, remoteName)
			}
			schema := t.InputSchema
			if schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			reg.Register(tools.Spec{
				Name:              localName,
				Description:       desc,
				Parameters:        schema,
				MasterPrivateOnly: masterOnly,
				Handler: func(callCtx context.Context, tc tools.ToolContext, rawArgs string) tools.ToolResult {
					if masterOnly && !(tc.Mode == "master_private" && tc.IsMaster) {
						return tools.ToolResult{
							Success: false,
							Error:   "forbidden",
							Content: "该外部工具仅允许在主人私聊中调用。",
						}
					}
					var args map[string]any
					if strings.TrimSpace(rawArgs) != "" {
						_ = json.Unmarshal([]byte(rawArgs), &args)
					}
					out, isErr, err := clientRef.CallTool(callCtx, remoteName, args)
					if err != nil {
						return tools.ToolResult{Success: false, Error: err.Error(), Content: "MCP 工具调用失败：" + err.Error()}
					}
					if isErr {
						return tools.ToolResult{Success: false, Error: "mcp_tool_error", Content: out}
					}
					return tools.ToolResult{Success: true, Content: out}
				},
			})
			total++
		}
		log.Printf("[MCP] 服务 %q (%s) 已注册 %d 个工具 (master_only=%v)", cl.cfg.Name, cl.transport(), len(list), cl.cfg.MasterPrivateOnly)
	}
	return total
}

func (m *Manager) Close() {
	m.once.Do(func() {
		close(m.stopCh)
		for _, cl := range m.clients {
			cl.Close()
		}
	})
}
