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
	browserIdleTimeout         = 180 * time.Second
	browserMaxShotsKept        = 20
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

// BrowserController 维护单实例、按需启动、防 OOM、空闲自动销毁的纯 Go CDP 无头浏览器。
type BrowserController struct {
	mu          sync.Mutex
	cmd         *exec.Cmd
	ws          *websocket.Conn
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
	URL      string            `json:"url"`
	Title    string            `json:"title"`
	Scroll   browserScrollInfo `json:"scroll"`
	Text     string            `json:"text"`
	Elements []browserElement  `json:"elements"`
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
	if b.ws != nil {
		_ = b.ws.Close()
		b.ws = nil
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
		rss := readProcessGroupRSSMB(b.cmd.Process.Pid)
		if rss > browserMaxRSSMB {
			b.closeLocked("rss_limit_exceeded")
			return fmt.Errorf("浏览器内存占用过高（%.0f MiB > %.0f MiB），已自动回收防 OOM", rss, browserMaxRSSMB)
		}
	}
	return nil
}

func (b *BrowserController) isRunningLocked() bool {
	return b.cmd != nil && b.cmd.Process != nil && b.ws != nil
}

func (b *BrowserController) ensureStartedLocked(ctx context.Context) error {
	if b.isRunningLocked() {
		if err := b.checkMemoryGuardLocked(false); err != nil {
			return err
		}
		b.touchIdleLocked()
		return nil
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
		"--disable-dev-shm-usage",
		"--disable-extensions",
		"--disable-background-networking",
		"--disable-default-apps",
		"--disable-sync",
		"--disable-translate",
		"--metrics-recording-only",
		"--mute-audio",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-blink-features=AutomationControlled",
		"--hide-scrollbars",
		fmt.Sprintf("--window-size=%d,%d", browserViewportW, browserViewportH),
		"--js-flags=--max-old-space-size=320",
		"--remote-debugging-address=127.0.0.1",
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--user-data-dir=" + tmpDir,
		"about:blank",
	}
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
	b.ws = conn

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
	if b.ws == nil {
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
	dl := time.Now().Add(timeout)
	if ctxDl, ok := ctx.Deadline(); ok && ctxDl.Before(dl) {
		dl = ctxDl
	}
	_ = b.ws.SetWriteDeadline(dl)
	if err := b.ws.WriteJSON(payload); err != nil {
		b.closeLocked("cdp_write_err")
		return nil, fmt.Errorf("CDP 发送失败(%s): %w", method, err)
	}
	_ = b.ws.SetReadDeadline(dl)
	for {
		_, msgBytes, err := b.ws.ReadMessage()
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() && !closeOnTimeout {
				// 仅超时且允许容错时保留浏览器实例，由上层决定 stopLoading 并抓取当前已渲染内容
				_ = b.ws.SetReadDeadline(time.Time{})
				return nil, fmt.Errorf("CDP 等待超时(%s): %w", method, err)
			}
			b.closeLocked("cdp_read_err")
			return nil, fmt.Errorf("CDP 读取失败(%s): %w", method, err)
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
			continue // 忽略 CDP 异步事件推送
		}
		if env.ID != reqID {
			continue
		}
		if env.Error != nil {
			return nil, fmt.Errorf("CDP 错误(%s): %s", method, env.Error.Message)
		}
		return env.Result, nil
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

func buildSnapshotJS(maxChars, maxEls int) string {
	return fmt.Sprintf(`(() => {
  const MAX_TEXT = %d;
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
  const cleanedText = rawText.replace(/\r/g, '').split('\n').map(l => l.trim()).filter(Boolean).join('\n').slice(0, MAX_TEXT);
  const docEl = document.documentElement || document.body;
  const scrollY = Math.round(window.scrollY || 0);
  const viewH = Math.round(window.innerHeight || %d);
  const totalH = Math.round((docEl && docEl.scrollHeight) || viewH);
  return {
    url: location.href,
    title: (document.title || '').trim(),
    scroll: { y: scrollY, viewport: viewH, total: totalH },
    text: cleanedText,
    elements,
  };
})()`, maxChars, maxEls, browserViewportH)
}

func (b *BrowserController) snapshotLocked(ctx context.Context, maxChars int) (browserSnapshot, error) {
	if maxChars <= 0 {
		maxChars = 2600
	}
	if maxChars > 6000 {
		maxChars = 6000
	}
	var snap browserSnapshot
	if err := b.evalJSONLocked(ctx, buildSnapshotJS(maxChars, 55), &snap); err != nil {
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
		fmt.Fprintf(&sb, "【滚动】%d/%d px（已看约 %d%%）\n", snap.Scroll.Y, snap.Scroll.Total, pct)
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
	snap, err := b.snapshotLocked(ctx, 2600)
	if err != nil && navTimedOut {
		b.closeLocked("nav_timeout_unrecoverable")
		return browserSnapshot{}, fmt.Errorf("目标页面加载超时且无响应（可能存在强反爬/登录墙或网络不通）")
	}
	return snap, err
}

// Snapshot 抓取当前页面快照。
func (b *BrowserController) Snapshot(ctx context.Context, maxChars int) (browserSnapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.isRunningLocked() {
		return browserSnapshot{}, fmt.Errorf("浏览器尚未打开网页，请先调用 web_browser(action=\"open\", url=\"...\")")
	}
	if err := b.checkMemoryGuardLocked(false); err != nil {
		return browserSnapshot{}, err
	}
	return b.snapshotLocked(ctx, maxChars)
}

func buildLocateExpr(ref int, selector string) string {
	if ref > 0 {
		return fmt.Sprintf(`document.querySelector('[data-youye-ref="%d"]')`, ref)
	}
	selJSON, _ := json.Marshal(selector)
	return fmt.Sprintf(`document.querySelector(%s)`, string(selJSON))
}

// Click 点击指定 ref 或 CSS selector 元素并返回新快照。
func (b *BrowserController) Click(ctx context.Context, ref int, selector string) (browserSnapshot, error) {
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
	return b.snapshotLocked(ctx, 2600)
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
	return b.snapshotLocked(ctx, 2600)
}

// Scroll 滚动当前网页（down/up/top/bottom）并返回新快照。
func (b *BrowserController) Scroll(ctx context.Context, direction string, amount int) (browserSnapshot, error) {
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
	return b.snapshotLocked(ctx, 2600)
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
	return b.snapshotLocked(ctx, 2600)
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

// RegisterBrowserTools 注册可交互无头浏览器工具 `web_browser`，返回控制器供进程退出时回收子进程。
func RegisterBrowserTools(reg *Registry, deps ActionDeps) *BrowserController {
	ctrl := NewBrowserController(deps.ProjectRoot)
	reg.Register(Spec{
		Name:        "web_browser",
		Description: "轻量级真实可交互无头浏览器（按需启动、防 OOM、空闲 180s 自动销毁）。支持打开动态网页、查看带 ref 编号的按钮/链接/输入框、点击元素、输入文字回车提交、上下滚动、后退、截图并直接发到当前聊天。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type":        "string",
					"enum":        []string{"open", "snapshot", "click", "type", "scroll", "back", "screenshot", "status", "close"},
					"description": "动作：open(打开网页)、snapshot(刷新页面与元素编号)、click(点击按钮/链接)、type(向输入框填字)、scroll(滚动页面)、back(后退)、screenshot(截网页图)、status(查状态内存)、close(关闭释放内存)",
				},
				"url":          map[string]any{"type": "string", "description": "action=open 时必填：目标公网 http/https 网址"},
				"mobile":       map[string]any{"type": "boolean", "description": "action=open 时可选：是否使用手机端 UA 与视口（抖音/小红书/B站短链默认自动开启）"},
				"ref":          map[string]any{"type": "integer", "description": "action=click/type 时使用：来自页面快照的元素编号 [1]、[2]..."},
				"selector":     map[string]any{"type": "string", "description": "可选 CSS 选择器（无 ref 时兜底）"},
				"text":         map[string]any{"type": "string", "description": "action=type 时必填：要输入的文字"},
				"press_enter":  map[string]any{"type": "boolean", "description": "action=type 时可选：输入后是否按回车提交，默认 false"},
				"clear":        map[string]any{"type": "boolean", "description": "action=type 时可选：输入前是否清空原内容，默认 true"},
				"direction":    map[string]any{"type": "string", "enum": []string{"down", "up", "top", "bottom"}, "description": "action=scroll 方向，默认 down"},
				"amount":       map[string]any{"type": "integer", "description": "action=scroll 滚动像素，默认 600"},
				"full_page":    map[string]any{"type": "boolean", "description": "action=screenshot 时是否截整页，默认 false"},
				"send_to_chat": map[string]any{"type": "boolean", "description": "action=screenshot 时是否直接把截图发回当前聊天，默认 false"},
				"max_chars":    map[string]any{"type": "integer", "description": "action=snapshot 时正文最大字数，默认 2600"},
			},
			"required": []string{"action"},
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
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			act := strings.ToLower(strings.TrimSpace(args.Action))
			if act == "" {
				if strings.TrimSpace(args.URL) != "" {
					act = "open"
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
			case "open":
				if strings.TrimSpace(args.URL) == "" {
					return ToolResult{Success: false, Error: "missing_url", Content: "缺少要打开的网址 url"}
				}
				snap, err := ctrl.Open(ctx, args.URL, args.Mobile)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "打开网页失败：" + err.Error()}
				}
				return ToolResult{Success: true, Content: formatBrowserSnapshot(snap)}

			case "snapshot":
				snap, err := ctrl.Snapshot(ctx, args.MaxChars)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "抓取页面快照失败：" + err.Error()}
				}
				return ToolResult{Success: true, Content: formatBrowserSnapshot(snap)}

			case "click":
				snap, err := ctrl.Click(ctx, ref, args.Selector)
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
				snap, err := ctrl.Scroll(ctx, args.Direction, args.Amount)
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
					Content: fmt.Sprintf("不支持的浏览器动作：%s（可选 open/snapshot/click/type/scroll/back/screenshot/status/close）", act),
				}
			}
		},
	})
	return ctrl
}
