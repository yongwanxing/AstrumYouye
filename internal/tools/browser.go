package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	browserMinAvailMemMB       = 320.0
	browserEmergencyAvailMemMB = 200.0
	browserMaxRSSMB            = 850.0
	browserIdleTimeout         = 300 * time.Second
	browserMaxShotsKept        = 20
	browserDefaultMaxChars     = 4500
	browserHardMaxChars        = 12000
	browserViewportW           = 1280
	browserViewportH           = 800
	browserMobileViewportW     = 390
	browserMobileViewportH     = 844
	browserDesktopUA           = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	browserMobileUA            = "Mozilla/5.0 (iPhone; CPU iPhone OS 17_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.5 Mobile/15E148 Safari/604.1"
)

var browserBlockedURLPatterns = []string{
	"*.mp4", "*.mp4?*", "*.webm", "*.webm?*", "*.m3u8", "*.m3u8?*", "*.ts?*",
	"*.mp3", "*.mp3?*", "*.wav", "*.flac", "*.ogg",
	"*doubleclick.net*", "*googlesyndication.com*", "*google-analytics.com*",
	"*googletagmanager.com*", "*hm.baidu.com*", "*cnzz.com*",
}

var fakeIPNet = func() *net.IPNet {
	_, n, _ := net.ParseCIDR("198.18.0.0/15")
	return n
}()

type cdpResponse struct {
	Result json.RawMessage
	Err    error
}

type cdpConn struct {
	ws       *websocket.Conn
	mu       sync.Mutex
	pending  map[int64]chan cdpResponse
	done     chan struct{}
	closed   bool
	closeErr error
}

func newCDPConn(ws *websocket.Conn) *cdpConn {
	c := &cdpConn{
		ws:      ws,
		pending: make(map[int64]chan cdpResponse),
		done:    make(chan struct{}),
	}
	go c.readLoop()
	return c
}

func (c *cdpConn) readLoop() {
	defer close(c.done)
	for {
		_, msgBytes, err := c.ws.ReadMessage()
		if err != nil {
			c.mu.Lock()
			c.closed = true
			c.closeErr = err
			for id, ch := range c.pending {
				delete(c.pending, id)
				select {
				case ch <- cdpResponse{Err: err}:
				default:
				}
			}
			c.mu.Unlock()
			return
		}
		var env struct {
			ID     int64           `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(msgBytes, &env) != nil || env.ID == 0 {
			continue // 持续消费并丢弃异步 CDP 事件，防止空闲期间塞满管道卡死 Chrome
		}
		c.mu.Lock()
		ch, ok := c.pending[env.ID]
		if ok {
			delete(c.pending, env.ID)
		}
		c.mu.Unlock()
		if !ok {
			continue
		}
		var resp cdpResponse
		if env.Error != nil {
			resp.Err = fmt.Errorf("CDP 错误: %s", env.Error.Message)
		} else {
			resp.Result = env.Result
		}
		select {
		case ch <- resp:
		default:
		}
	}
}

func (c *cdpConn) IsAlive() bool {
	if c == nil {
		return false
	}
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

func (c *cdpConn) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	_ = c.ws.Close()
}

// BrowserController 维护单实例、按需启动、防 OOM、空闲自动销毁的纯 Go CDP 无头浏览器。
type BrowserController struct {
	mu          sync.Mutex
	cmd         *exec.Cmd
	cdp         *cdpConn
	userDataDir string
	debugPort   int
	nextID      int64
	lastUsedAt  time.Time
	idleTimer   *time.Timer
	currentURL  string
	currentTit  string
	projectRoot string
}

// NewBrowserController 创建一个空闲占 0 内存的可交互浏览器控制器。
func NewBrowserController(projectRoot string) *BrowserController {
	return &BrowserController{projectRoot: projectRoot}
}

type browserElement struct {
	Ref   int    `json:"ref"`
	Tag   string `json:"tag"`
	Type  string `json:"type,omitempty"`
	Label string `json:"label"`
	Href  string `json:"href,omitempty"`
	Value string `json:"value,omitempty"`
}

type browserScrollInfo struct {
	Y        int `json:"y"`
	Viewport int `json:"viewport"`
	Total    int `json:"total"`
}

type browserSnapshot struct {
	URL        string            `json:"url"`
	Title      string            `json:"title"`
	Scroll     browserScrollInfo `json:"scroll"`
	Text       string            `json:"text"`
	TextOffset int               `json:"textOffset"`
	TextEnd    int               `json:"textEnd"`
	TextTotal  int               `json:"textTotal"`
	Elements   []browserElement  `json:"elements"`
}

type browserTargetPos struct {
	Found   bool    `json:"found"`
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	Tag     string  `json:"tag"`
	Reason  string  `json:"reason,omitempty"`
	Clicked bool    `json:"clicked,omitempty"`
}

// ValidateBrowserURL 严格校验公网 http/https URL，防范 SSRF 访问本机 WebUI/NapCat 或内网；放行 Clash Fake-IP 网段。
func ValidateBrowserURL(raw string) error {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("无效 URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("仅允许访问 http/https 公网页面")
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return fmt.Errorf("禁止访问本机或内网域名")
	}
	if ip := net.ParseIP(host); ip != nil {
		if isPrivateIP(ip) {
			return fmt.Errorf("禁止访问私网 IP")
		}
		return nil
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return fmt.Errorf("域名解析失败")
	}
	for _, ip := range ips {
		if fakeIPNet != nil && fakeIPNet.Contains(ip) {
			continue
		}
		if isPrivateIP(ip) {
			return fmt.Errorf("目标域名解析到内网地址")
		}
	}
	return nil
}

func findInteractiveBrowserBinary() string {
	if p := findHeadlessBrowser(); p != "" {
		return p
	}
	for _, name := range []string{"chrome-headless-shell", "chrome", "msedge"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	globs := []string{
		"/root/.cache/ms-playwright/chromium_headless_shell-*/chrome-linux/headless_shell",
		"/root/.cache/ms-playwright/chromium_headless_shell-*/chrome-linux64/chrome-headless-shell",
	}
	for _, g := range globs {
		if ms, err := filepath.Glob(g); err == nil && len(ms) > 0 {
			sort.Strings(ms)
			return ms[len(ms)-1]
		}
	}
	return ""
}

func pickFreeLocalPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// Close 立即销毁无头浏览器进程组并清理临时数据目录，释放全部内存。
func (b *BrowserController) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closeLocked("manual_or_shutdown")
}

func (b *BrowserController) closeLocked(reason string) {
	if b.idleTimer != nil {
		b.idleTimer.Stop()
		b.idleTimer = nil
	}
	if b.cdp != nil {
		b.cdp.Close()
		b.cdp = nil
	}
	if b.cmd != nil {
		killBrowserProcessTree(b.cmd)
		_ = b.cmd.Wait()
		log.Printf("[WebBrowser] 已销毁无头浏览器进程 (reason=%s)", reason)
		b.cmd = nil
	}
	if b.userDataDir != "" {
		_ = os.RemoveAll(b.userDataDir)
		b.userDataDir = ""
	}
	b.debugPort = 0
	b.currentURL = ""
	b.currentTit = ""
}

func (b *BrowserController) touchIdleLocked() {
	b.lastUsedAt = time.Now()
	if b.idleTimer != nil {
		b.idleTimer.Stop()
	}
	b.idleTimer = time.AfterFunc(browserIdleTimeout, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.cmd != nil && time.Since(b.lastUsedAt) >= browserIdleTimeout-time.Second {
			b.closeLocked("idle_timeout")
		}
	})
}

func (b *BrowserController) checkMemoryGuardLocked(starting bool) error {
	avail := readLinuxMemAvailableMB()
	if starting && avail >= 0 && avail < browserMinAvailMemMB {
		return fmt.Errorf("服务器可用内存不足（当前仅剩 %.0f MiB，要求 ≥ %.0f MiB），已拒绝启动浏览器防 OOM", avail, browserMinAvailMemMB)
	}
	if !starting && avail >= 0 && avail < browserEmergencyAvailMemMB {
		b.closeLocked("emergency_low_mem")
		return fmt.Errorf("服务器可用内存跌破 %.0f MiB（当前 %.0f MiB），已紧急关闭浏览器保底", browserEmergencyAvailMemMB, avail)
	}
	if !starting && b.cmd != nil && b.cmd.Process != nil {
		pss := readProcessGroupRSSMB(b.cmd.Process.Pid)
		if pss > browserMaxRSSMB {
			log.Printf("[WebBrowser] 真实物理内存 PSS=%.0f MiB 超过上限 %.0f MiB，触发自动回收", pss, browserMaxRSSMB)
			b.closeLocked("rss_limit_exceeded")
			return fmt.Errorf("浏览器真实物理内存占用过高（%.0f MiB > %.0f MiB），已自动回收防 OOM", pss, browserMaxRSSMB)
		}
	}
	return nil
}

func (b *BrowserController) isRunningLocked() bool {
	return b.cmd != nil && b.cmd.Process != nil && b.cdp != nil && b.cdp.IsAlive()
}

func (b *BrowserController) ensureStartedLocked(ctx context.Context) error {
	if b.isRunningLocked() {
		if err := b.checkMemoryGuardLocked(false); err != nil {
			// 内存守卫已销毁旧实例；若是物理内存超限则尝试按启动门槛重新拉起干净实例，避免本次直接失败
			if memErr := b.checkMemoryGuardLocked(true); memErr != nil {
				return err
			}
		} else if _, pingErr := b.callCDPWithTimeoutLocked(ctx, "Browser.getVersion", nil, 2*time.Second, true); pingErr == nil {
			b.touchIdleLocked()
			return nil
		} else {
			log.Printf("[WebBrowser] 复用前健康探活失败(%v)，自动销毁并重建全新实例", pingErr)
			b.closeLocked("health_check_failed")
		}
	}
	b.closeLocked("stale_cleanup")
	if err := b.checkMemoryGuardLocked(true); err != nil {
		return err
	}
	bin := findInteractiveBrowserBinary()
	if bin == "" {
		return fmt.Errorf("服务器上未找到可用的 Chromium/Chrome 可执行文件")
	}
	port, err := pickFreeLocalPort()
	if err != nil {
		return fmt.Errorf("分配调试端口失败: %w", err)
	}
	tmpDir, err := os.MkdirTemp("", "astrumyouye-browser-*")
	if err != nil {
		return fmt.Errorf("创建临时目录失败: %w", err)
	}

	args := []string{
		"--no-sandbox",
		"--disable-setuid-sandbox",
		"--disable-gpu",
		"--disable-software-rasterizer",
		"--disable-dev-shm-usage",
		"--renderer-process-limit=1",
		"--disable-extensions",
		"--disable-background-networking",
		"--disable-background-timer-throttling",
		"--disable-default-apps",
		"--disable-sync",
		"--disable-translate",
		"--disable-component-update",
		"--disable-domain-reliability",
		"--disable-client-side-phishing-detection",
		"--disable-crash-reporter",
		"--disable-features=Translate,BackForwardCache,AcceptCHFrame,MediaRouter,OptimizationHints",
		"--metrics-recording-only",
		"--mute-audio",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-blink-features=AutomationControlled",
		"--lang=zh-CN",
		"--disk-cache-size=16777216",
		"--hide-scrollbars",
		fmt.Sprintf("--window-size=%d,%d", browserViewportW, browserViewportH),
		"--js-flags=--max-old-space-size=320",
		"--remote-debugging-address=127.0.0.1",
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--user-data-dir=" + tmpDir,
	}
	if proxyURL := resolveOutboundProxy(b.projectRoot); proxyURL != "" {
		args = append(args,
			"--proxy-server="+proxyURL,
			// 国内主流站点直连，避免海外出口代理触发抖音/B站/小红书地区锁区，同时海外站仍正常走代理
			"--proxy-bypass-list=localhost;127.0.0.1;*.douyin.com;*.iesdouyin.com;*.douyinvod.com;*.douyincdn.com;*.byteimg.com;*.bilibili.com;*.b23.tv;*.bilivideo.com;*.xiaohongshu.com;*.xhslink.com;*.kuaishou.com;*.weibo.com;*.weibo.cn;*.qq.com",
		)
	}
	args = append(args, "about:blank")
	baseLower := strings.ToLower(filepath.Base(bin))
	if !strings.Contains(baseLower, "headless") {
		args = append([]string{"--headless=new"}, args...)
	}

	cmd := exec.Command(bin, args...)
	configureBrowserProcess(cmd)
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(tmpDir)
		return fmt.Errorf("启动无头浏览器失败: %w", err)
	}
	tuneBrowserOOMScore(cmd.Process.Pid)

	b.cmd = cmd
	b.userDataDir = tmpDir
	b.debugPort = port

	wsURL, err := waitCDPPageWSURL(ctx, port, 10*time.Second)
	if err != nil {
		b.closeLocked("cdp_wait_failed")
		return err
	}
	dialer := websocket.Dialer{HandshakeTimeout: 6 * time.Second}
	conn, _, err := dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		b.closeLocked("cdp_dial_failed")
		return fmt.Errorf("连接 CDP WebSocket 失败: %w", err)
	}
	conn.SetReadLimit(16 * 1024 * 1024)
	b.cdp = newCDPConn(conn)

	// 初始化核心 CDP 域与低内存拦截（不开 Runtime.enable 避免页面 console 洪峰阻塞读循环）
	_, _ = b.callCDPLocked(ctx, "Page.enable", nil)
	_, _ = b.callCDPLocked(ctx, "Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": `Object.defineProperty(navigator, 'webdriver', { get: () => undefined });`,
	})
	_, _ = b.callCDPLocked(ctx, "Network.enable", nil)
	_, _ = b.callCDPLocked(ctx, "Network.setBlockedURLs", map[string]any{"urls": browserBlockedURLPatterns})
	b.applyViewportAndUALocked(ctx, false)

	b.touchIdleLocked()
	log.Printf("[WebBrowser] 已按需启动无头浏览器 (pid=%d port=%d bin=%s)", cmd.Process.Pid, port, filepath.Base(bin))
	return nil
}

func waitCDPPageWSURL(ctx context.Context, port int, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 1500 * time.Millisecond}
	listURL := fmt.Sprintf("http://127.0.0.1:%d/json/list", port)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, listURL, nil)
		resp, err := client.Do(req)
		if err == nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
			_ = resp.Body.Close()
			var targets []struct {
				Type                 string `json:"type"`
				WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
			}
			if json.Unmarshal(body, &targets) == nil {
				for _, t := range targets {
					if t.Type == "page" && t.WebSocketDebuggerURL != "" {
						return t.WebSocketDebuggerURL, nil
					}
				}
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	return "", fmt.Errorf("等待无头浏览器 CDP 就绪超时")
}

func (b *BrowserController) applyViewportAndUALocked(ctx context.Context, mobile bool) {
	if mobile {
		_, _ = b.callCDPWithTimeoutLocked(ctx, "Network.setUserAgentOverride", map[string]any{
			"userAgent":      browserMobileUA,
			"acceptLanguage": "zh-CN,zh;q=0.9",
			"platform":       "iPhone",
		}, 5*time.Second, false)
		_, _ = b.callCDPWithTimeoutLocked(ctx, "Emulation.setDeviceMetricsOverride", map[string]any{
			"width":             browserMobileViewportW,
			"height":            browserMobileViewportH,
			"deviceScaleFactor": 2,
			"mobile":            true,
		}, 5*time.Second, false)
		return
	}
	_, _ = b.callCDPWithTimeoutLocked(ctx, "Network.setUserAgentOverride", map[string]any{
		"userAgent":      browserDesktopUA,
		"acceptLanguage": "zh-CN,zh;q=0.9",
	}, 5*time.Second, false)
	_, _ = b.callCDPWithTimeoutLocked(ctx, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width":             browserViewportW,
		"height":            browserViewportH,
		"deviceScaleFactor": 1,
		"mobile":            false,
	}, 5*time.Second, false)
}

func (b *BrowserController) callCDPLocked(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	return b.callCDPWithTimeoutLocked(ctx, method, params, 20*time.Second, true)
}

func (b *BrowserController) callCDPWithTimeoutLocked(ctx context.Context, method string, params map[string]any, timeout time.Duration, closeOnTimeout bool) (json.RawMessage, error) {
	c := b.cdp
	if c == nil || !c.IsAlive() {
		if b.cmd != nil {
			b.closeLocked("cdp_conn_closed")
		}
		return nil, fmt.Errorf("浏览器连接未就绪")
	}
	b.nextID++
	reqID := b.nextID
	payload := map[string]any{
		"id":     reqID,
		"method": method,
	}
	if params != nil {
		payload["params"] = params
	}
	ch := make(chan cdpResponse, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		b.closeLocked("cdp_conn_closed")
		return nil, fmt.Errorf("浏览器连接已关闭")
	}
	c.pending[reqID] = ch
	c.mu.Unlock()

	writeDl := time.Now().Add(5 * time.Second)
	if ctxDl, ok := ctx.Deadline(); ok && ctxDl.Before(writeDl) {
		writeDl = ctxDl
	}
	_ = c.ws.SetWriteDeadline(writeDl)
	if err := c.ws.WriteJSON(payload); err != nil {
		c.mu.Lock()
		delete(c.pending, reqID)
		c.mu.Unlock()
		b.closeLocked("cdp_write_err")
		return nil, fmt.Errorf("CDP 发送失败(%s): %w", method, err)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case resp := <-ch:
		if resp.Err != nil {
			if !c.IsAlive() {
				b.closeLocked("cdp_read_err")
				return nil, fmt.Errorf("CDP 读取失败(%s): %w", method, resp.Err)
			}
			return nil, fmt.Errorf("%s: %w", method, resp.Err)
		}
		return resp.Result, nil
	case <-timer.C:
		c.mu.Lock()
		delete(c.pending, reqID)
		c.mu.Unlock()
		if closeOnTimeout {
			b.closeLocked("cdp_timeout")
		}
		// closeOnTimeout=false 时不触碰底层 WS 读状态，连接保持完好，上层可安全调用 Page.stopLoading
		return nil, fmt.Errorf("CDP 等待超时(%s)", method)
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, reqID)
		c.mu.Unlock()
		if closeOnTimeout {
			b.closeLocked("cdp_ctx_canceled")
		}
		return nil, ctx.Err()
	}
}

func (b *BrowserController) evalJSONLocked(ctx context.Context, js string, dst any) error {
	raw, err := b.callCDPLocked(ctx, "Runtime.evaluate", map[string]any{
		"expression":    js,
		"returnByValue": true,
		"awaitPromise":  true,
	})
	if err != nil {
		return err
	}
	var wrap struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &wrap); err != nil {
		return err
	}
	if wrap.ExceptionDetails != nil {
		return fmt.Errorf("页面脚本异常: %s", wrap.ExceptionDetails.Text)
	}
	if dst == nil || len(wrap.Result.Value) == 0 || string(wrap.Result.Value) == "null" {
		return nil
	}
	return json.Unmarshal(wrap.Result.Value, dst)
}

func (b *BrowserController) waitPageReadyLocked(ctx context.Context, maxWait time.Duration) {
	deadline := time.Now().Add(maxWait)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return
		}
		var state string
		if b.evalJSONLocked(ctx, "document.readyState", &state) == nil && (state == "complete" || state == "interactive") {
			if state == "complete" {
				time.Sleep(600 * time.Millisecond) // 给前端 SPA 水合一点余量
				return
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func buildSnapshotJS(maxChars, textOffset, maxEls int) string {
	return fmt.Sprintf(`(() => {
  const MAX_TEXT = %d;
  const TEXT_OFFSET = Math.max(0, %d);
  const MAX_ELS = %d;
  const isVisible = (el) => {
    if (!el || !el.getBoundingClientRect) return false;
    const style = window.getComputedStyle(el);
    if (!style || style.display === 'none' || style.visibility === 'hidden' || style.opacity === '0') return false;
    const rect = el.getBoundingClientRect();
    return rect.width >= 2 && rect.height >= 2;
  };
  document.querySelectorAll('[data-youye-ref]').forEach(n => n.removeAttribute('data-youye-ref'));
  const selector = [
    'a[href]', 'button', 'input:not([type="hidden"])', 'textarea', 'select',
    '[role="button"]', '[role="link"]', '[role="textbox"]', '[role="tab"]',
    '[contenteditable="true"]', '[onclick]'
  ].join(',');
  const nodes = Array.from(document.querySelectorAll(selector));
  const elements = [];
  let ref = 1;
  for (const el of nodes) {
    if (elements.length >= MAX_ELS) break;
    if (!isVisible(el)) continue;
    const tag = (el.tagName || '').toLowerCase();
    const type = (el.getAttribute('type') || '').toLowerCase();
    const label = (
      el.innerText || el.getAttribute('aria-label') || el.getAttribute('placeholder') ||
      el.getAttribute('title') || el.getAttribute('value') || el.getAttribute('name') || ''
    ).replace(/\s+/g, ' ').trim().slice(0, 80);
    const href = tag === 'a' ? (el.getAttribute('href') || '').slice(0, 160) : '';
    if (!label && !href && tag !== 'input' && tag !== 'textarea' && tag !== 'select') continue;
    el.setAttribute('data-youye-ref', String(ref));
    const item = { ref, tag, label };
    if (type) item.type = type;
    if (href) item.href = href;
    if ((tag === 'input' || tag === 'textarea' || tag === 'select') && el.value) {
      item.value = String(el.value).slice(0, 60);
    }
    elements.push(item);
    ref += 1;
  }
  const rawText = (document.body && document.body.innerText) ? document.body.innerText : '';
  const fullText = rawText.replace(/\r/g, '').split('\n').map(l => l.trim()).filter(Boolean).join('\n');
  const textTotal = fullText.length;
  const start = Math.min(TEXT_OFFSET, textTotal);
  const cleanedText = fullText.slice(start, start + MAX_TEXT);
  const textEnd = start + cleanedText.length;
  const docEl = document.documentElement || document.body;
  const scrollY = Math.round(window.scrollY || 0);
  const viewH = Math.round(window.innerHeight || %d);
  const totalH = Math.round((docEl && docEl.scrollHeight) || viewH);
  return {
    url: location.href,
    title: (document.title || '').trim(),
    scroll: { y: scrollY, viewport: viewH, total: totalH },
    text: cleanedText,
    textOffset: start,
    textEnd: textEnd,
    textTotal: textTotal,
    elements,
  };
})()`, maxChars, textOffset, maxEls, browserViewportH)
}

func (b *BrowserController) snapshotLocked(ctx context.Context, maxChars, textOffset int) (browserSnapshot, error) {
	if maxChars <= 0 {
		maxChars = browserDefaultMaxChars
	}
	if maxChars > browserHardMaxChars {
		maxChars = browserHardMaxChars
	}
	if textOffset < 0 {
		textOffset = 0
	}
	var snap browserSnapshot
	if err := b.evalJSONLocked(ctx, buildSnapshotJS(maxChars, textOffset, 55), &snap); err != nil {
		return snap, err
	}
	// 防护：跳转后若意外落入本机/内网页面，立即拦截并退出到空白页
	if snap.URL != "" && snap.URL != "about:blank" {
		if err := ValidateBrowserURL(snap.URL); err != nil {
			_, _ = b.callCDPLocked(ctx, "Page.navigate", map[string]any{"url": "about:blank"})
			return browserSnapshot{}, fmt.Errorf("页面跳转到了受限地址（%s），已自动阻断", err.Error())
		}
	}
	b.currentURL = snap.URL
	b.currentTit = snap.Title
	b.touchIdleLocked()
	return snap, nil
}

func formatBrowserSnapshot(snap browserSnapshot) string {
	var sb strings.Builder
	title := snap.Title
	if title == "" {
		title = "(无标题)"
	}
	fmt.Fprintf(&sb, "【网页】%s\n", title)
	fmt.Fprintf(&sb, "【地址】%s\n", snap.URL)
	if snap.Scroll.Total > 0 {
		pct := int(float64(snap.Scroll.Y+snap.Scroll.Viewport) / float64(snap.Scroll.Total) * 100)
		if pct > 100 {
			pct = 100
		}
		fmt.Fprintf(&sb, "【滚动】%d/%d px（视口位置约 %d%%）\n", snap.Scroll.Y, snap.Scroll.Total, pct)
	}
	if snap.TextTotal > 0 {
		startDisp := snap.TextOffset + 1
		if snap.TextEnd <= snap.TextOffset {
			startDisp = snap.TextOffset
		}
		readPct := int(float64(snap.TextEnd) / float64(snap.TextTotal) * 100)
		if readPct > 100 {
			readPct = 100
		}
		if snap.TextEnd < snap.TextTotal {
			fmt.Fprintf(&sb, "【正文进度】第 %d~%d / 共 %d 字（已读 %d%%；未读完！续读后文请直接调 open_webpage(action=\"snapshot\", text_offset=%d, max_chars=8000)，不要只靠 scroll 盲滚）\n",
				startDisp, snap.TextEnd, snap.TextTotal, readPct, snap.TextEnd)
		} else {
			fmt.Fprintf(&sb, "【正文进度】第 %d~%d / 共 %d 字（已读完全文 100%%）\n",
				startDisp, snap.TextEnd, snap.TextTotal)
		}
	}
	if snap.Text != "" {
		sb.WriteString("【可见正文】\n")
		sb.WriteString(snap.Text)
		sb.WriteString("\n")
	}
	if len(snap.Elements) > 0 {
		sb.WriteString("【可交互元素（可用 ref 编号执行 click/type）】\n")
		for _, el := range snap.Elements {
			tagDesc := el.Tag
			if el.Type != "" {
				tagDesc += ":" + el.Type
			}
			line := fmt.Sprintf("[%d] <%s> %s", el.Ref, tagDesc, el.Label)
			if el.Value != "" {
				line += fmt.Sprintf(" (当前值=%q)", el.Value)
			}
			if el.Href != "" {
				line += fmt.Sprintf(" -> %s", el.Href)
			}
			sb.WriteString(line + "\n")
		}
	}
	return strings.TrimSpace(sb.String())
}

// Open 打开指定公网 URL 并返回页面快照；支持 mobile 手机视口/UA（移动端短链默认自动启用），导航超时自动 stopLoading 降级抓快照而非直接杀进程。
func (b *BrowserController) Open(ctx context.Context, targetURL string, mobile *bool) (browserSnapshot, error) {
	return b.OpenWithLimit(ctx, targetURL, mobile, 0)
}

// OpenWithLimit 打开指定公网 URL 并按 maxChars 截取正文快照（<=0 使用默认值）。
func (b *BrowserController) OpenWithLimit(ctx context.Context, targetURL string, mobile *bool, maxChars int) (browserSnapshot, error) {
	targetURL = strings.TrimSpace(targetURL)
	if !strings.HasPrefix(strings.ToLower(targetURL), "http://") && !strings.HasPrefix(strings.ToLower(targetURL), "https://") {
		targetURL = "https://" + targetURL
	}
	if err := ValidateBrowserURL(targetURL); err != nil {
		return browserSnapshot{}, err
	}
	useMobile := isMobileShareHost(targetURL)
	if mobile != nil {
		useMobile = *mobile
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.ensureStartedLocked(ctx); err != nil {
		return browserSnapshot{}, err
	}
	b.applyViewportAndUALocked(ctx, useMobile)
	navTimedOut := false
	if _, err := b.callCDPWithTimeoutLocked(ctx, "Page.navigate", map[string]any{"url": targetURL}, 15*time.Second, false); err != nil {
		// 导航阶段若因长连接/重型反爬挂起超时，不直接销毁进程：停止加载后尝试读取已渲染出的内容或提示
		navTimedOut = true
		log.Printf("[WebBrowser] Page.navigate 超时，尝试停止加载并抓取当前页面状态: %v", err)
		_, _ = b.callCDPWithTimeoutLocked(ctx, "Page.stopLoading", nil, 3*time.Second, false)
	}
	if !navTimedOut {
		b.waitPageReadyLocked(ctx, 8*time.Second)
	} else {
		time.Sleep(500 * time.Millisecond)
	}
	if err := b.checkMemoryGuardLocked(false); err != nil {
		return browserSnapshot{}, err
	}
	snap, err := b.snapshotLocked(ctx, maxChars, 0)
	if err != nil && navTimedOut {
		b.closeLocked("nav_timeout_unrecoverable")
		return browserSnapshot{}, fmt.Errorf("目标页面加载超时且无响应（可能存在强反爬/登录墙或网络不通）")
	}
	return snap, err
}

// Snapshot 抓取当前页面快照，支持 textOffset 分页续读长网页正文。
func (b *BrowserController) Snapshot(ctx context.Context, maxChars, textOffset int) (browserSnapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.isRunningLocked() {
		return browserSnapshot{}, fmt.Errorf("浏览器尚未打开网页，请先调用 open_webpage(action=\"open\", url=\"...\")")
	}
	if err := b.checkMemoryGuardLocked(false); err != nil {
		return browserSnapshot{}, err
	}
	return b.snapshotLocked(ctx, maxChars, textOffset)
}

func buildLocateExpr(ref int, selector string) string {
	if ref > 0 {
		return fmt.Sprintf(`document.querySelector('[data-youye-ref="%d"]')`, ref)
	}
	selJSON, _ := json.Marshal(selector)
	return fmt.Sprintf(`document.querySelector(%s)`, string(selJSON))
}

// Click 点击指定 ref 或 CSS selector 元素并返回新快照。
func (b *BrowserController) Click(ctx context.Context, ref int, selector string, maxChars ...int) (browserSnapshot, error) {
	limit := 0
	if len(maxChars) > 0 {
		limit = maxChars[0]
	}
	if ref <= 0 && strings.TrimSpace(selector) == "" {
		return browserSnapshot{}, fmt.Errorf("请提供元素编号 ref（来自页面快照）或 CSS selector")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.isRunningLocked() {
		return browserSnapshot{}, fmt.Errorf("浏览器尚未打开网页，请先调用 action=open")
	}
	if err := b.checkMemoryGuardLocked(false); err != nil {
		return browserSnapshot{}, err
	}
	locate := buildLocateExpr(ref, strings.TrimSpace(selector))
	js := fmt.Sprintf(`(() => {
  const el = %s;
  if (!el) return { found: false, reason: '未找到目标元素（页面可能已刷新，请先 snapshot 重新获取 ref）' };
  el.scrollIntoView({ behavior: 'instant', block: 'center', inline: 'center' });
  const r = el.getBoundingClientRect();
  if (r.width < 1 || r.height < 1) {
    el.click();
    return { found: true, clicked: true, tag: (el.tagName||'').toLowerCase() };
  }
  return { found: true, clicked: false, x: r.left + r.width / 2, y: r.top + r.height / 2, tag: (el.tagName||'').toLowerCase() };
})()`, locate)

	var pos browserTargetPos
	if err := b.evalJSONLocked(ctx, js, &pos); err != nil {
		return browserSnapshot{}, err
	}
	if !pos.Found {
		return browserSnapshot{}, fmt.Errorf("%s", pos.Reason)
	}
	if !pos.Clicked {
		_, _ = b.callCDPLocked(ctx, "Input.dispatchMouseEvent", map[string]any{
			"type": "mouseMoved", "x": pos.X, "y": pos.Y,
		})
		_, _ = b.callCDPLocked(ctx, "Input.dispatchMouseEvent", map[string]any{
			"type": "mousePressed", "x": pos.X, "y": pos.Y, "button": "left", "clickCount": 1,
		})
		_, _ = b.callCDPLocked(ctx, "Input.dispatchMouseEvent", map[string]any{
			"type": "mouseReleased", "x": pos.X, "y": pos.Y, "button": "left", "clickCount": 1,
		})
	}
	time.Sleep(450 * time.Millisecond)
	b.waitPageReadyLocked(ctx, 6*time.Second)
	if err := b.checkMemoryGuardLocked(false); err != nil {
		return browserSnapshot{}, err
	}
	return b.snapshotLocked(ctx, limit, 0)
}

// TypeText 向指定输入框填入文本，可选清空与回车提交。
func (b *BrowserController) TypeText(ctx context.Context, ref int, selector, text string, clearFirst, pressEnter bool) (browserSnapshot, error) {
	if ref <= 0 && strings.TrimSpace(selector) == "" {
		return browserSnapshot{}, fmt.Errorf("请提供输入框编号 ref 或 CSS selector")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.isRunningLocked() {
		return browserSnapshot{}, fmt.Errorf("浏览器尚未打开网页，请先调用 action=open")
	}
	if err := b.checkMemoryGuardLocked(false); err != nil {
		return browserSnapshot{}, err
	}
	locate := buildLocateExpr(ref, strings.TrimSpace(selector))
	textJSON, _ := json.Marshal(text)
	js := fmt.Sprintf(`(() => {
  const el = %s;
  if (!el) return { found: false, reason: '未找到目标输入框（请先 snapshot 刷新编号）' };
  el.scrollIntoView({ behavior: 'instant', block: 'center' });
  el.focus();
  const clearFirst = %t;
  const val = %s;
  const tag = (el.tagName || '').toLowerCase();
  if (el.isContentEditable) {
    if (clearFirst) el.innerText = '';
    el.innerText = (el.innerText || '') + val;
    el.dispatchEvent(new Event('input', { bubbles: true }));
    return { found: true, tag };
  }
  const proto = tag === 'textarea' ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
  const setter = Object.getOwnPropertyDescriptor(proto, 'value')?.set;
  const nextVal = clearFirst ? val : ((el.value || '') + val);
  if (setter) { setter.call(el, nextVal); } else { el.value = nextVal; }
  el.dispatchEvent(new Event('input', { bubbles: true }));
  el.dispatchEvent(new Event('change', { bubbles: true }));
  return { found: true, tag };
})()`, locate, clearFirst, string(textJSON))

	var pos browserTargetPos
	if err := b.evalJSONLocked(ctx, js, &pos); err != nil {
		return browserSnapshot{}, err
	}
	if !pos.Found {
		return browserSnapshot{}, fmt.Errorf("%s", pos.Reason)
	}
	if pressEnter {
		_, _ = b.callCDPLocked(ctx, "Input.dispatchKeyEvent", map[string]any{
			"type": "keyDown", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13, "nativeVirtualKeyCode": 13,
		})
		_, _ = b.callCDPLocked(ctx, "Input.dispatchKeyEvent", map[string]any{
			"type": "keyUp", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13, "nativeVirtualKeyCode": 13,
		})
		time.Sleep(500 * time.Millisecond)
		b.waitPageReadyLocked(ctx, 6*time.Second)
	} else {
		time.Sleep(250 * time.Millisecond)
	}
	return b.snapshotLocked(ctx, 0, 0)
}

// Scroll 滚动当前网页（down/up/top/bottom）并返回新快照。
func (b *BrowserController) Scroll(ctx context.Context, direction string, amount int, opts ...int) (browserSnapshot, error) {
	maxChars, textOffset := 0, 0
	if len(opts) > 0 {
		maxChars = opts[0]
	}
	if len(opts) > 1 {
		textOffset = opts[1]
	}
	if amount <= 0 {
		amount = 600
	}
	if amount > 3000 {
		amount = 3000
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.isRunningLocked() {
		return browserSnapshot{}, fmt.Errorf("浏览器尚未打开网页，请先调用 action=open")
	}
	if err := b.checkMemoryGuardLocked(false); err != nil {
		return browserSnapshot{}, err
	}
	var js string
	switch strings.ToLower(strings.TrimSpace(direction)) {
	case "up":
		js = fmt.Sprintf("window.scrollBy(0, -%d)", amount)
	case "top":
		js = "window.scrollTo(0, 0)"
	case "bottom":
		js = "window.scrollTo(0, document.documentElement.scrollHeight || document.body.scrollHeight || 0)"
	default:
		js = fmt.Sprintf("window.scrollBy(0, %d)", amount)
	}
	if err := b.evalJSONLocked(ctx, js, nil); err != nil {
		return browserSnapshot{}, err
	}
	time.Sleep(350 * time.Millisecond)
	return b.snapshotLocked(ctx, maxChars, textOffset)
}

// Back 后退到上一页并返回快照。
func (b *BrowserController) Back(ctx context.Context) (browserSnapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.isRunningLocked() {
		return browserSnapshot{}, fmt.Errorf("浏览器尚未打开网页")
	}
	if err := b.checkMemoryGuardLocked(false); err != nil {
		return browserSnapshot{}, err
	}
	_ = b.evalJSONLocked(ctx, "window.history.back()", nil)
	time.Sleep(500 * time.Millisecond)
	b.waitPageReadyLocked(ctx, 6*time.Second)
	return b.snapshotLocked(ctx, 0, 0)
}

// Screenshot 截取当前页面画面并保存为压缩 JPEG 到 output/browser_shots/。
func (b *BrowserController) Screenshot(ctx context.Context, fullPage bool) (absPath string, sizeKB int, title, pageURL string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.isRunningLocked() {
		return "", 0, "", "", fmt.Errorf("浏览器尚未打开网页，请先调用 action=open")
	}
	if err := b.checkMemoryGuardLocked(false); err != nil {
		return "", 0, "", "", err
	}
	params := map[string]any{
		"format":  "jpeg",
		"quality": 82,
	}
	if fullPage {
		params["captureBeyondViewport"] = true
	}
	raw, err := b.callCDPLocked(ctx, "Page.captureScreenshot", params)
	if err != nil {
		return "", 0, "", "", err
	}
	var resp struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || resp.Data == "" {
		return "", 0, "", "", fmt.Errorf("截图返回数据为空")
	}
	imgBytes, err := base64.StdEncoding.DecodeString(resp.Data)
	if err != nil {
		return "", 0, "", "", fmt.Errorf("解码截图失败: %w", err)
	}

	shotsDir := filepath.Join(b.projectRoot, "output", "browser_shots")
	if b.projectRoot == "" {
		shotsDir = filepath.Join(os.TempDir(), "astrumyouye_browser_shots")
	}
	if err := os.MkdirAll(shotsDir, 0o755); err != nil {
		return "", 0, "", "", err
	}
	fileName := fmt.Sprintf("shot_%s.jpg", time.Now().Format("20060102_150405"))
	absPath = filepath.Join(shotsDir, fileName)
	if err := os.WriteFile(absPath, imgBytes, 0o644); err != nil {
		return "", 0, "", "", err
	}
	pruneOldBrowserShots(shotsDir, browserMaxShotsKept)
	b.touchIdleLocked()
	return absPath, (len(imgBytes) + 1023) / 1024, b.currentTit, b.currentURL, nil
}

func pruneOldBrowserShots(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) <= keep {
		return
	}
	type item struct {
		name string
		mod  time.Time
	}
	var files []item
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if info, err := e.Info(); err == nil {
			files = append(files, item{name: e.Name(), mod: info.ModTime()})
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	for i := keep; i < len(files); i++ {
		_ = os.Remove(filepath.Join(dir, files[i].name))
	}
}

// StatusText 返回当前无头浏览器运行状态与内存占用说明。
func (b *BrowserController) StatusText() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	avail := readLinuxMemAvailableMB()
	if !b.isRunningLocked() {
		if avail >= 0 {
			return fmt.Sprintf("无头浏览器当前未启动（占 0 MiB，服务器可用内存 %.0f MiB）。", avail)
		}
		return "无头浏览器当前未启动（占 0 MiB）。"
	}
	pid := b.cmd.Process.Pid
	rss := readProcessGroupRSSMB(pid)
	rssTxt := "未知"
	if rss >= 0 {
		rssTxt = fmt.Sprintf("%.0f MiB", rss)
	}
	idleSec := int(time.Since(b.lastUsedAt).Seconds())
	page := b.currentTit
	if page == "" {
		page = b.currentURL
	}
	return fmt.Sprintf("无头浏览器运行中（PID=%d，物理内存=%s/%.0f MiB，空闲=%ds/%.0fs），当前页面：%s",
		pid, rssTxt, browserMaxRSSMB, idleSec, browserIdleTimeout.Seconds(), page)
}

func parseFlexibleRef(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	var n int
	if json.Unmarshal(raw, &n) == nil {
		return n
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		s = strings.TrimSpace(strings.Trim(s, "[]"))
		if v, err := strconv.Atoi(s); err == nil {
			return v
		}
	}
	return 0
}

// DouyinDOMResult 表示通过真实无头 Chrome 打开抖音详情页后提取到的公开内容与媒体地址。
type DouyinDOMResult struct {
	VideoID       string   `json:"video_id"`
	PageURL       string   `json:"page_url"`
	Title         string   `json:"title"`
	Author        string   `json:"author"`
	Desc          string   `json:"desc"`
	VideoURL      string   `json:"video_url"`
	CoverURL      string   `json:"cover_url"`
	Images        []string `json:"images"`
	BlockedReason string   `json:"blocked_reason,omitempty"`
}

var douyinVideoIDRe = regexp.MustCompile(`/(?:video|note)/(\d{15,22})`)

// resolveDouyinVideoID 跟随短链 302 提取抖音作品 ID 与是否为图文 note（直连国内，不走海外代理，且每跳做 SSRF 校验）。
func resolveDouyinVideoID(ctx context.Context, rawURL string) (videoID string, isNote bool, err error) {
	if m := douyinVideoIDRe.FindStringSubmatch(rawURL); len(m) >= 2 {
		return m[1], strings.Contains(rawURL, "/note/"), nil
	}
	if u, uErr := url.Parse(rawURL); uErr == nil {
		if mid := strings.TrimSpace(u.Query().Get("modal_id")); len(mid) >= 15 {
			return mid, false, nil
		}
	}
	finalURL := rawURL
	client := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 6 {
				return http.ErrUseLastResponse
			}
			if err := ValidateBrowserURL(req.URL.String()); err != nil {
				return err
			}
			finalURL = req.URL.String()
			if douyinVideoIDRe.MatchString(finalURL) || req.URL.Query().Get("modal_id") != "" {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set("User-Agent", browserMobileUA)
	resp, err := client.Do(req)
	if err != nil {
		return "", false, err
	}
	_ = resp.Body.Close()
	if loc := resp.Header.Get("Location"); loc != "" {
		if baseU, bErr := url.Parse(finalURL); bErr == nil {
			if nextU, nErr := baseU.Parse(loc); nErr == nil {
				finalURL = nextU.String()
			}
		}
	}
	if m := douyinVideoIDRe.FindStringSubmatch(finalURL); len(m) >= 2 {
		return m[1], strings.Contains(finalURL, "/note/"), nil
	}
	if u, uErr := url.Parse(finalURL); uErr == nil {
		if mid := strings.TrimSpace(u.Query().Get("modal_id")); len(mid) >= 15 {
			return mid, false, nil
		}
	}
	return "", false, fmt.Errorf("未能从链接提取抖音作品 ID（最终跳转=%s）", finalURL)
}

func parseCookieHeaderPairs(cookieStr string) [][2]string {
	var out [][2]string
	for _, seg := range strings.Split(cookieStr, ";") {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		eq := strings.IndexByte(seg, '=')
		if eq <= 0 {
			continue
		}
		k := strings.TrimSpace(seg[:eq])
		v := strings.TrimSpace(seg[eq+1:])
		if k == "" || v == "" {
			continue
		}
		out = append(out, [2]string{k, v})
	}
	return out
}

// ExtractDouyinPage 使用本机真实无头 Chrome（国内直连 + 用户自有 Cookie，零第三方服务）打开抖音作品页，
// 优先捕获浏览器自身请求回来的 /aweme/v1/web/aweme/detail/ 响应 JSON 及首屏 SSR 嵌入数据提取无水印 MP4/图集直链，
// 每次使用全新干净的 Chrome 实例，完成后无论成败立即销毁无头浏览器进程组释放全部内存。
// 若页面触发人机验证码/登录墙，如实返回 BlockedReason，绝不绕过验证码。
func (b *BrowserController) ExtractDouyinPage(ctx context.Context, shareURL, cookieStr string) (DouyinDOMResult, error) {
	videoID, isNote, err := resolveDouyinVideoID(ctx, shareURL)
	if err != nil {
		return DouyinDOMResult{}, err
	}
	targetURL := fmt.Sprintf("https://www.douyin.com/video/%s", videoID)
	if isNote {
		targetURL = fmt.Sprintf("https://www.douyin.com/note/%s", videoID)
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cmd != nil || b.cdp != nil {
		b.closeLocked("fresh_for_video_extract")
	}
	if err := b.ensureStartedLocked(ctx); err != nil {
		return DouyinDOMResult{}, err
	}
	b.applyViewportAndUALocked(ctx, false)

	// 注册一次性 XHR/Fetch 观察钩子，无侵入记录抖音页面自己请求回来的 aweme/detail 详情 JSON
	var hookID string
	hookScript := fmt.Sprintf(`(() => {
  const TARGET_ID = %q;
  window.__YOUYE_DY_DETAIL = null;
  const captureText = (url, text) => {
    if (!text || typeof text !== 'string' || text.length < 40) return;
    if (!url || (!url.includes('/aweme/detail') && !url.includes('aweme_detail') && !url.includes('/aweme/slidesinfo'))) return;
    try {
      const obj = JSON.parse(text);
      const d = obj && (obj.aweme_detail || (Array.isArray(obj.aweme_details) && obj.aweme_details[0]));
      if (d && (!TARGET_ID || String(d.aweme_id || '') === TARGET_ID || !window.__YOUYE_DY_DETAIL)) {
        window.__YOUYE_DY_DETAIL = d;
      }
    } catch (_) {}
  };
  const origFetch = window.fetch;
  if (typeof origFetch === 'function') {
    window.fetch = function(...args) {
      const url = typeof args[0] === 'string' ? args[0] : (args[0] && args[0].url) || '';
      return origFetch.apply(this, args).then(resp => {
        try {
          if (url && (url.includes('/aweme/detail') || url.includes('/aweme/slidesinfo'))) {
            resp.clone().text().then(t => captureText(url, t)).catch(() => {});
          }
        } catch (_) {}
        return resp;
      });
    };
  }
  const origOpen = XMLHttpRequest.prototype.open;
  const origSend = XMLHttpRequest.prototype.send;
  XMLHttpRequest.prototype.open = function(method, url) {
    this.__youye_url = String(url || '');
    return origOpen.apply(this, arguments);
  };
  XMLHttpRequest.prototype.send = function() {
    this.addEventListener('load', function() {
      try {
        if (this.__youye_url && (this.__youye_url.includes('/aweme/detail') || this.__youye_url.includes('/aweme/slidesinfo'))) {
          captureText(this.__youye_url, this.responseText);
        }
      } catch (_) {}
    });
    return origSend.apply(this, arguments);
  };
})();`, videoID)
	if rawHook, hErr := b.callCDPWithTimeoutLocked(ctx, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": hookScript}, 5*time.Second, false); hErr == nil {
		var hResp struct {
			Identifier string `json:"identifier"`
		}
		if json.Unmarshal(rawHook, &hResp) == nil {
			hookID = hResp.Identifier
		}
	}
	// 无论成败，一次性视频提取结束后立刻销毁无头浏览器进程组并释放全部内存，
	// 避免旧进程/旧会话残留污染下一次解析（冷启动仅 ~0.3s）
	defer func() {
		if b.cmd != nil || b.cdp != nil {
			if hookID != "" && b.isRunningLocked() {
				_, _ = b.callCDPWithTimeoutLocked(context.Background(), "Page.removeScriptToEvaluateOnNewDocument", map[string]any{"identifier": hookID}, 1*time.Second, false)
			}
			b.closeLocked("video_extract_done")
		}
	}()

	// 注入用户自有抖音 Cookie 到真实 Chrome 会话（让真浏览器自带真 TLS 与 JS 环境访问）
	if pairs := parseCookieHeaderPairs(cookieStr); len(pairs) > 0 {
		var cdpCookies []map[string]any
		for _, kv := range pairs {
			cdpCookies = append(cdpCookies, map[string]any{
				"name":   kv[0],
				"value":  kv[1],
				"domain": ".douyin.com",
				"path":   "/",
				"secure": true,
			})
		}
		_, _ = b.callCDPWithTimeoutLocked(ctx, "Network.setCookies", map[string]any{"cookies": cdpCookies}, 5*time.Second, false)
	}

	if _, err := b.callCDPWithTimeoutLocked(ctx, "Page.navigate", map[string]any{"url": targetURL}, 15*time.Second, false); err != nil {
		_, _ = b.callCDPWithTimeoutLocked(ctx, "Page.stopLoading", nil, 3*time.Second, false)
	}

	// 等待 XHR 捕获到 aweme_detail、或页面内嵌出 play_addr / 拦截提示（最多等 9s）
	deadline := time.Now().Add(9 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil || !b.isRunningLocked() {
			break
		}
		var ready bool
		evalErr := b.evalJSONLocked(ctx, `(() => {
  if (window.__YOUYE_DY_DETAIL) return true;
  const txt = (document.body && document.body.innerText) || '';
  if (txt.includes('验证码') || txt.includes('验证以继续') || txt.includes('滑块') || txt.includes('请尝试在抖音')) return true;
  const rd = document.getElementById('RENDER_DATA');
  if (rd && rd.textContent && rd.textContent.includes('play_addr')) return true;
  if (document.querySelector('video') && document.querySelector('[data-e2e="detail-video-info"], [data-e2e="video-desc"]')) {
    const scripts = Array.from(document.scripts || []);
    for (const sc of scripts) {
      if (sc.textContent && sc.textContent.includes('play_addr') && sc.textContent.includes('url_list')) return true;
    }
  }
  return false;
})()`, &ready)
		if evalErr != nil && !b.isRunningLocked() {
			break
		}
		if ready {
			time.Sleep(450 * time.Millisecond)
			break
		}
		time.Sleep(350 * time.Millisecond)
	}

	if err := b.checkMemoryGuardLocked(false); err != nil {
		return DouyinDOMResult{}, err
	}

	var res DouyinDOMResult
	extractJS := fmt.Sprintf(`(() => {
  const TARGET_ID = %q;
  const bodyText = ((document.body && document.body.innerText) || '').replace(/\r/g, '');
  const title = (document.title || '').trim();
  let blocked = '';
  if (bodyText.includes('拖动滑块') || bodyText.includes('安全验证') || bodyText.includes('完成验证') || title.includes('验证码')) {
    blocked = '抖音对当前服务器 IP 弹出了人机安全验证（无法自动绕过）';
  } else if (bodyText.includes('抱歉出错了') || bodyText.includes('请尝试在抖音')) {
    blocked = '抖音页面拒绝播放（提示需在抖音 App 内观看或当前 IP 受限）';
  }

  const pickBestVideoURL = (videoObj) => {
    if (!videoObj || typeof videoObj !== 'object') return '';
    // 优先在 bit_rate 里挑体积合适（<= 16MB）的 H.264/MP4 无水印直链，下载最快且不超多模态 18MB 上限
    const rates = Array.isArray(videoObj.bit_rate) ? videoObj.bit_rate : [];
    const cands = [];
    for (const r of rates) {
      const pa = r && r.play_addr;
      const urls = (pa && Array.isArray(pa.url_list)) ? pa.url_list : [];
      const u = urls.find(x => typeof x === 'string' && /^https?:\/\//i.test(x) && !x.includes('playwm')) || urls.find(x => typeof x === 'string' && /^https?:\/\//i.test(x));
      if (!u) continue;
      const sz = Number((pa && pa.data_size) || 0);
      const isH265 = Number(r.is_h265 || 0) === 1;
      cands.push({ url: u.replace('playwm', 'play'), size: sz, isH265 });
    }
    if (cands.length > 0) {
      const maxOK = 16 * 1024 * 1024;
      const fit = cands.filter(c => c.size > 0 && c.size <= maxOK);
      const pool = fit.length > 0 ? fit : cands;
      pool.sort((a, b) => {
        if (a.isH265 !== b.isH265) return a.isH265 ? 1 : -1;
        return (a.size || 9e12) - (b.size || 9e12);
      });
      return pool[0].url;
    }
    const pa = videoObj.play_addr;
    if (pa && Array.isArray(pa.url_list)) {
      const u = pa.url_list.find(x => typeof x === 'string' && /^https?:\/\//i.test(x));
      if (u) return u.replace('playwm', 'play');
    }
    return '';
  };

  let videoUrl = '';
  let coverUrl = '';
  let desc = '';
  let author = '';
  const imgList = [];

  const applyDetailObj = (d) => {
    if (!d || typeof d !== 'object') return;
    if (!desc && typeof d.desc === 'string') desc = d.desc.trim();
    if (!author && d.author && typeof d.author.nickname === 'string') author = d.author.nickname.trim();
    if (!videoUrl && d.video) videoUrl = pickBestVideoURL(d.video);
    if (!coverUrl && d.video && d.video.cover && Array.isArray(d.video.cover.url_list)) {
      const cu = d.video.cover.url_list.find(x => typeof x === 'string' && /^https?:\/\//i.test(x));
      if (cu) coverUrl = cu;
    }
    if (Array.isArray(d.images) && d.images.length > 0) {
      for (const im of d.images) {
        const ul = im && Array.isArray(im.url_list) ? im.url_list : [];
        const iu = ul.find(x => typeof x === 'string' && /^https?:\/\//i.test(x) && !x.includes('.webp')) || ul.find(x => typeof x === 'string' && /^https?:\/\//i.test(x));
        if (iu && imgList.length < 6) imgList.push(iu);
      }
    }
  };

  // 1. 优先读取 XHR/Fetch 捕获的完整 aweme_detail JSON
  if (window.__YOUYE_DY_DETAIL) {
    applyDetailObj(window.__YOUYE_DY_DETAIL);
  }

  // 2. 扫描首屏 SSR 内嵌数据（RENDER_DATA 或 script 中的 aweme_detail / play_addr）
  const scanForAweme = (node, depth = 0) => {
    if (!node || typeof node !== 'object' || depth > 8) return null;
    if (node.aweme_id && (String(node.aweme_id) === TARGET_ID || !TARGET_ID) && (node.video || node.images)) {
      return node;
    }
    if (Array.isArray(node)) {
      for (const it of node) {
        const found = scanForAweme(it, depth + 1);
        if (found) return found;
      }
      return null;
    }
    for (const k of Object.keys(node)) {
      const found = scanForAweme(node[k], depth + 1);
      if (found) return found;
    }
    return null;
  };

  if (!videoUrl && imgList.length === 0) {
    const rd = document.getElementById('RENDER_DATA');
    if (rd && rd.textContent) {
      try {
        const parsed = JSON.parse(decodeURIComponent(rd.textContent));
        const found = scanForAweme(parsed);
        if (found) applyDetailObj(found);
      } catch (_) {}
    }
  }

  // 3. 兜底扫描页面脚本文本中的 douyinvod / play_addr 直链（支持 Next.js/React SSR 逃逸字符串）
  if (!videoUrl && imgList.length === 0) {
    const scripts = Array.from(document.scripts || []);
    for (const sc of scripts) {
      const raw = sc.textContent || '';
      if (!raw.includes('douyinvod.com') && !raw.includes('play_addr')) continue;
      const unesc = raw.replace(/\\u002F/gi, '/').replace(/\\u0026/gi, '&').replace(/\\\//g, '/').replace(/\\"/g, '"');
      const m = unesc.match(/https?:\/\/[a-z0-9.\-]*douyinvod\.com\/[^\s"'<>\\]+/i);
      if (m && m[0]) {
        videoUrl = m[0].replace('playwm', 'play');
        break;
      }
    }
  }

  // 4. DOM 文本与 video/img 元素兜底
  const vids = Array.from(document.querySelectorAll('video'));
  for (const v of vids) {
    if (!coverUrl && v.poster && /^https?:\/\//i.test(v.poster)) coverUrl = v.poster;
    if (!videoUrl) {
      const cand = [v.currentSrc, v.src, ...Array.from(v.querySelectorAll('source')).map(s => s.src)];
      for (const c of cand) {
        if (c && /^https?:\/\//i.test(c) && !c.startsWith('blob:')) { videoUrl = c; break; }
      }
    }
  }
  const pickText = (sels) => {
    for (const s of sels) {
      const el = document.querySelector(s);
      if (el && el.innerText && el.innerText.trim()) return el.innerText.trim();
    }
    return '';
  };
  if (!desc) desc = pickText(['[data-e2e="detail-video-info"] h1', '[data-e2e="video-desc"]', 'h1']);
  if (!author) author = pickText(['[data-e2e="user-info"] a', '[data-e2e="detail-video-info"] a[href*="/user/"]', 'a[href*="/user/"]']);
  if (!desc) {
    const metaDesc = document.querySelector('meta[name="description"], meta[property="og:description"]');
    if (metaDesc) desc = (metaDesc.getAttribute('content') || '').trim();
  }
  if (!desc) {
    desc = bodyText.split('\n').map(l => l.trim()).filter(l => l.length > 4).slice(0, 12).join('\n').slice(0, 800);
  }
  if (imgList.length === 0 && !videoUrl) {
    for (const img of Array.from(document.querySelectorAll('img'))) {
      const src = img.currentSrc || img.src || '';
      if (!/^https?:\/\//i.test(src)) continue;
      const r = img.getBoundingClientRect();
      if (r.width >= 260 && r.height >= 200 && !src.includes('avatar') && !src.includes('logo')) {
        imgList.push(src);
      }
      if (imgList.length >= 6) break;
    }
  }
  if (!coverUrl && imgList.length > 0) coverUrl = imgList[0];

  return {
    page_url: location.href,
    title,
    author: author.slice(0, 80),
    desc: desc.slice(0, 1000),
    video_url: videoUrl,
    cover_url: coverUrl,
    images: imgList,
    blocked_reason: blocked,
  };
})()`, videoID)

	if err := b.evalJSONLocked(ctx, extractJS, &res); err != nil {
		return DouyinDOMResult{}, err
	}
	res.VideoID = videoID
	return res, nil
}

// BilibiliDOMResult 表示通过真实无头 Chrome 打开 B 站视频页提取到的完整元数据与音画合一 HTML5 MP4 直链。
type BilibiliDOMResult struct {
	BVID     string `json:"bvid"`
	Title    string `json:"title"`
	Author   string `json:"author"`
	Desc     string `json:"desc"`
	CoverURL string `json:"cover_url"`
	VideoURL string `json:"video_url"`
	Stats    string `json:"stats"`
}

// ExtractBilibiliPage 使用真实无头 Chrome（国内直连）先打开极轻量的 bilibili.com 同源页（0.2s、零重型 JS 卡顿），
// 在真浏览器 TLS 与同源上下文里领 buvid3 并调用 view + html5 playurl（qn=32/64 音画合一 MP4），
// 每次使用全新干净的 Chrome 实例，完成后无论成败立即销毁无头浏览器进程组释放全部内存。
func (b *BrowserController) ExtractBilibiliPage(ctx context.Context, rawURL string) (BilibiliDOMResult, error) {
	bv := biliBVRe.FindString(rawURL)
	if bv == "" {
		return BilibiliDOMResult{}, fmt.Errorf("未从链接中提取到 B 站 BV 号")
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cmd != nil || b.cdp != nil {
		b.closeLocked("fresh_for_video_extract")
	}
	if err := b.ensureStartedLocked(ctx); err != nil {
		return BilibiliDOMResult{}, err
	}
	b.applyViewportAndUALocked(ctx, false)

	// 无论成败，一次性 B 站视频提取结束后立刻销毁无头浏览器进程组并释放全部内存
	defer func() {
		if b.cmd != nil || b.cdp != nil {
			b.closeLocked("video_extract_done")
		}
	}()

	// 1. 先打开极轻量的 bilibili.com/robots.txt 建立同源上下文（0 JS、不阻塞主线程、不吃内存）
	if _, err := b.callCDPWithTimeoutLocked(ctx, "Page.navigate", map[string]any{"url": "https://www.bilibili.com/robots.txt"}, 10*time.Second, false); err != nil {
		_, _ = b.callCDPWithTimeoutLocked(ctx, "Page.stopLoading", nil, 2*time.Second, false)
	}
	time.Sleep(400 * time.Millisecond)

	var res BilibiliDOMResult
	apiJS := fmt.Sprintf(`(async () => {
  const bvid = %q;
  // 先请求 spi 接口让 B 站给真浏览器种下合法的 buvid3/buvid4 Cookie
  try {
    const spi = await fetch('https://api.bilibili.com/x/frontend/finger/spi', { credentials: 'include' });
    if (spi.ok) {
      const sj = await spi.json();
      if (sj && sj.data && sj.data.b_3) {
        document.cookie = 'buvid3=' + encodeURIComponent(sj.data.b_3) + '; domain=.bilibili.com; path=/';
      }
      if (sj && sj.data && sj.data.b_4) {
        document.cookie = 'buvid4=' + encodeURIComponent(sj.data.b_4) + '; domain=.bilibili.com; path=/';
      }
    }
  } catch (_) {}

  const vr = await fetch('https://api.bilibili.com/x/web-interface/view?bvid=' + encodeURIComponent(bvid), { credentials: 'include' });
  if (!vr.ok) return { bvid, title: '', author: '', desc: '', cover_url: '', video_url: '', stats: 'HTTP_' + vr.status };
  const vj = await vr.json();
  if (!vj || vj.code !== 0 || !vj.data) {
    return { bvid, title: '', author: '', desc: '', cover_url: '', video_url: '', stats: 'CODE_' + (vj ? vj.code : 'nil') };
  }
  const vd = vj.data;
  const title = String(vd.title || '').trim();
  const author = (vd.owner && vd.owner.name) ? String(vd.owner.name).trim() : '';
  const desc = String(vd.desc || '').trim();
  let cover = String(vd.pic || '').trim();
  if (cover.startsWith('//')) cover = 'https:' + cover;
  const stat = vd.stat || {};
  const statBits = [];
  if (stat.view) statBits.push('播放 ' + stat.view);
  if (stat.like) statBits.push('点赞 ' + stat.like);
  if (stat.danmaku) statBits.push('弹幕 ' + stat.danmaku);
  if (stat.coin) statBits.push('投币 ' + stat.coin);

  let videoUrl = '';
  const cid = vd.cid || (Array.isArray(vd.pages) && vd.pages[0] && vd.pages[0].cid) || 0;
  if (cid) {
    for (const qn of [32, 64, 16]) {
      try {
        const api = 'https://api.bilibili.com/x/player/playurl?otype=json&fnver=0&fnval=0&qn=' + qn + '&bvid=' + encodeURIComponent(bvid) + '&cid=' + cid + '&platform=html5';
        const resp = await fetch(api, { credentials: 'include' });
        if (resp.ok) {
          const j = await resp.json();
          const durl = j && j.data && Array.isArray(j.data.durl) && j.data.durl[0];
          if (durl && durl.url && /^https?:\/\//i.test(durl.url)) {
            videoUrl = durl.url;
            break;
          }
        }
      } catch (_) {}
    }
  }
  return {
    bvid,
    title: title.slice(0, 200),
    author: author.slice(0, 80),
    desc: desc.slice(0, 600),
    cover_url: cover,
    video_url: videoUrl,
    stats: statBits.join(' | '),
  };
})()`, bv)

	if err := b.evalJSONLocked(ctx, apiJS, &res); err != nil {
		return BilibiliDOMResult{}, err
	}
	if res.Title == "" && res.VideoURL == "" {
		return res, fmt.Errorf("B站接口返回为空(%s)", res.Stats)
	}
	return res, nil
}

// fetchWebpageFast 带 SSRF 内网防护的轻量 HTTP 网页抓取（零浏览器内存开销，自动适配移动端短链/OG 元数据）。
func fetchWebpageFast(ctx context.Context, rawURL string) ToolResult {
	target := strings.TrimSpace(rawURL)
	if err := ValidateBrowserURL(target); err != nil {
		return ToolResult{Success: false, Error: err.Error(), Content: "拒绝访问该地址：" + err.Error()}
	}
	isMobile := isMobileShareHost(target)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if proxyStr := resolveOutboundProxy(""); proxyStr != "" {
		if pu, pErr := url.Parse(proxyStr); pErr == nil {
			transport.Proxy = http.ProxyURL(pu)
		}
	}
	client := &http.Client{
		Timeout:   15 * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 8 {
				return fmt.Errorf("重定向次数过多")
			}
			if err := ValidateBrowserURL(req.URL.String()); err != nil {
				return fmt.Errorf("重定向目标受限: %w", err)
			}
			if isMobile {
				req.Header.Set("User-Agent", browserMobileUA)
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return ToolResult{Success: false, Error: err.Error(), Content: "无效链接"}
	}
	if isMobile {
		req.Header.Set("User-Agent", browserMobileUA)
	} else {
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/131.0.0.0 Safari/537.36")
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	resp, err := client.Do(req)
	if err != nil {
		return ToolResult{Success: false, Error: err.Error(), Content: "抓取网页失败：" + err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return ToolResult{Success: false, Error: fmt.Sprintf("http_%d", resp.StatusCode), Content: fmt.Sprintf("网页返回 HTTP %d（可改传 action=\"open\" 用无头浏览器打开）", resp.StatusCode)}
	}
	rawBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	rawHTML := string(rawBytes)
	finalURL := target
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	if shareSummary := ExtractSharePageSummary(rawHTML, finalURL); shareSummary != "" {
		return ToolResult{Success: true, Content: shareSummary}
	}
	title, text := ExtractReadableText(rawHTML, 3500)
	if text == "" {
		return ToolResult{Success: false, Error: "empty_page", Content: "该网页未能提取出可见正文（可能是纯前端渲染页面，请改传 action=\"open\" 用无头浏览器打开查看）。"}
	}
	if title != "" {
		return ToolResult{Success: true, Content: fmt.Sprintf("标题：%s\n链接：%s\n正文：%s", title, finalURL, text)}
	}
	return ToolResult{Success: true, Content: fmt.Sprintf("链接：%s\n正文：%s", finalURL, text)}
}

// RegisterBrowserTools 注册统一网页工具 `open_webpage`（整合轻量 HTTP 直抓与可交互无头浏览器），返回控制器供视频解析与退出清理共用。
func RegisterBrowserTools(reg *Registry, deps ActionDeps) *BrowserController {
	ctrl := NewBrowserController(deps.ProjectRoot)
	reg.Register(Spec{
		Name:        "open_webpage",
		Description: "打开公网网页或操作无头浏览器：默认 action=fetch 轻量极速直抓正文（零内存开销）；遇到动态渲染/反爬/需要点击填表/截网页图时，传 action=open/snapshot/click/type/scroll/back/screenshot/status/close 按需启停无头浏览器（空闲 300s 自动销毁防 OOM）。长网页读全文请传较大 max_chars（默认 4500，上限 12000）或用 action=snapshot 配合 text_offset 分页续读，不要只靠 scroll 盲滚。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type":        "string",
					"enum":        []string{"fetch", "open", "snapshot", "click", "type", "scroll", "back", "screenshot", "status", "close"},
					"description": "动作：fetch(默认，轻量快速提取正文)、open(无头浏览器打开动态页)、snapshot(刷新页面与元素编号，支持 text_offset 分页续读长正文)、click(点击)、type(填字)、scroll(滚动加载或移视口)、back(后退)、screenshot(截网页图)、status(查浏览器状态内存)、close(关闭释放内存)",
				},
				"url":          map[string]any{"type": "string", "description": "action=fetch/open 时必填：目标公网 http/https 网址"},
				"mobile":       map[string]any{"type": "boolean", "description": "action=open 时可选：是否使用手机端 UA 与视口（短链默认自动开启）"},
				"ref":          map[string]any{"type": "integer", "description": "action=click/type 时使用：来自页面快照的元素编号 [1]、[2]..."},
				"selector":     map[string]any{"type": "string", "description": "可选 CSS 选择器（无 ref 时兜底）"},
				"text":         map[string]any{"type": "string", "description": "action=type 时必填：要输入的文字"},
				"press_enter":  map[string]any{"type": "boolean", "description": "action=type 时可选：输入后是否按回车提交，默认 false"},
				"clear":        map[string]any{"type": "boolean", "description": "action=type 时可选：输入前是否清空原内容，默认 true"},
				"direction":    map[string]any{"type": "string", "enum": []string{"down", "up", "top", "bottom"}, "description": "action=scroll 方向，默认 down"},
				"amount":       map[string]any{"type": "integer", "description": "action=scroll 滚动像素，默认 600"},
				"full_page":    map[string]any{"type": "boolean", "description": "action=screenshot 时是否截整页，默认 false"},
				"send_to_chat": map[string]any{"type": "boolean", "description": "action=screenshot 时是否直接把截图发回当前聊天，默认 false"},
				"max_chars":    map[string]any{"type": "integer", "description": "open/click/snapshot/scroll 时正文最大字数，默认 4500，最高 12000（长套卷/长文档可直接传 8000~12000）"},
				"text_offset":  map[string]any{"type": "integer", "description": "action=snapshot/scroll 时正文起始字符偏移（默认 0），用于分页续读超出 max_chars 的长网页后文"},
			},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			var args struct {
				Action     string          `json:"action"`
				URL        string          `json:"url"`
				Mobile     *bool           `json:"mobile"`
				Ref        json.RawMessage `json:"ref"`
				Selector   string          `json:"selector"`
				Text       string          `json:"text"`
				PressEnter bool            `json:"press_enter"`
				Clear      *bool           `json:"clear"`
				Direction  string          `json:"direction"`
				Amount     int             `json:"amount"`
				FullPage   bool            `json:"full_page"`
				SendToChat bool            `json:"send_to_chat"`
				MaxChars   int             `json:"max_chars"`
				TextOffset int             `json:"text_offset"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			act := strings.ToLower(strings.TrimSpace(args.Action))
			if act == "" {
				if strings.TrimSpace(args.URL) != "" {
					act = "fetch"
				} else {
					act = "snapshot"
				}
			}
			ref := parseFlexibleRef(args.Ref)
			clearFirst := true
			if args.Clear != nil {
				clearFirst = *args.Clear
			}

			switch act {
			case "fetch":
				if strings.TrimSpace(args.URL) == "" {
					return ToolResult{Success: false, Error: "missing_url", Content: "缺少要打开的网址 url"}
				}
				return fetchWebpageFast(ctx, args.URL)

			case "open":
				if strings.TrimSpace(args.URL) == "" {
					return ToolResult{Success: false, Error: "missing_url", Content: "缺少要打开的网址 url"}
				}
				snap, err := ctrl.OpenWithLimit(ctx, args.URL, args.Mobile, args.MaxChars)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "打开网页失败：" + err.Error()}
				}
				return ToolResult{Success: true, Content: formatBrowserSnapshot(snap)}

			case "snapshot":
				snap, err := ctrl.Snapshot(ctx, args.MaxChars, args.TextOffset)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "抓取页面快照失败：" + err.Error()}
				}
				return ToolResult{Success: true, Content: formatBrowserSnapshot(snap)}

			case "click":
				snap, err := ctrl.Click(ctx, ref, args.Selector, args.MaxChars)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "点击元素失败：" + err.Error()}
				}
				return ToolResult{Success: true, Content: formatBrowserSnapshot(snap)}

			case "type":
				snap, err := ctrl.TypeText(ctx, ref, args.Selector, args.Text, clearFirst, args.PressEnter)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "输入文本失败：" + err.Error()}
				}
				return ToolResult{Success: true, Content: formatBrowserSnapshot(snap)}

			case "scroll":
				snap, err := ctrl.Scroll(ctx, args.Direction, args.Amount, args.MaxChars, args.TextOffset)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "滚动网页失败：" + err.Error()}
				}
				return ToolResult{Success: true, Content: formatBrowserSnapshot(snap)}

			case "back":
				snap, err := ctrl.Back(ctx)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "网页后退失败：" + err.Error()}
				}
				return ToolResult{Success: true, Content: formatBrowserSnapshot(snap)}

			case "screenshot":
				shotPath, sizeKB, title, pageURL, err := ctrl.Screenshot(ctx, args.FullPage)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "网页截图失败：" + err.Error()}
				}
				var tagNote string
				if deps.ImageStore != nil {
					if data, rErr := os.ReadFile(shotPath); rErr == nil {
						if tag, _ := deps.ImageStore.SaveWithSource(tc.ChatID, data, "image/jpeg", "网页截图"); tag != "" {
							tagNote = "，图片索引=" + tag
						}
					}
				}
				sentNote := ""
				if args.SendToChat && !deps.NoNapCat && deps.Gateway != nil && !strings.HasPrefix(tc.ChatID, "webui_sandbox") {
					if err := deps.Gateway.SendLocalImage(ctx, tc.ChatID, tc.Mode, shotPath, 0); err != nil {
						sentNote = "（发图失败：" + err.Error() + "）"
					} else {
						sentNote = "（已直接发送到当前聊天）"
					}
				}
				label := title
				if label == "" {
					label = pageURL
				}
				return ToolResult{
					Success: true,
					Content: fmt.Sprintf("网页截图已保存%s：%s（%d KB%s，页面：%s）。", sentNote, shotPath, sizeKB, tagNote, label),
				}

			case "status":
				return ToolResult{Success: true, Content: ctrl.StatusText()}

			case "close":
				ctrl.Close()
				return ToolResult{Success: true, Content: "已关闭无头浏览器并释放内存。"}

			default:
				return ToolResult{
					Success: false,
					Error:   "invalid_action",
					Content: fmt.Sprintf("不支持的网页动作：%s（可选 fetch/open/snapshot/click/type/scroll/back/screenshot/status/close）", act),
				}
			}
		},
	})
	return ctrl
}
