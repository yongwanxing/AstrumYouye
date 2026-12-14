package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"AstrumYouye/internal/config"
)

type cachedSearch struct {
	at      time.Time
	content string
}

var (
	searchCacheMu sync.Mutex
	searchCache   = map[string]cachedSearch{}

	statusCacheMu sync.Mutex
	statusCached  string
	statusAt      time.Time

	scriptRe = regexp.MustCompile(`(?is)<(script|style|noscript|svg)[^>]*>.*?</(script|style|noscript|svg)>`)
	titleRe  = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	htmlTagRe = regexp.MustCompile(`(?s)<[^>]+>`)
	multiWSRe = regexp.MustCompile(`\s+`)
)

func httpClientWithTimeout(d time.Duration) *http.Client {
	return &http.Client{Timeout: d}
}

// RegisterWebTools 注册联网搜索、网页阅读、GitHub 检索、实时天气、高德地图与主人电脑状态查询工具。
func RegisterWebTools(reg *Registry, cfg *config.Config) {
	// 1. search_web（支持配置默认平台：默认 Tavily 优先，失败可自动回退或指定单一平台）
	reg.Register(Spec{
		Name:        "search_web",
		Description: "搜索公开互联网实时信息（新闻、版本、价格、资料、人物近况等），返回标题、摘要与链接。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"keyword": map[string]any{"type": "string", "description": "搜索关键词"},
				"limit":   map[string]any{"type": "integer", "description": "返回条数，默认 5，最多 10"},
			},
			"required": []string{"keyword"},
		},
		Handler: func(ctx context.Context, _ ToolContext, rawArgs string) ToolResult {
			var args struct {
				Keyword string `json:"keyword"`
				Query   string `json:"query"`
				Limit   int    `json:"limit"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			kw := strings.TrimSpace(args.Keyword)
			if kw == "" {
				kw = strings.TrimSpace(args.Query)
			}
			if kw == "" {
				return ToolResult{Success: false, Error: "missing_keyword", Content: "缺少搜索关键词"}
			}
			if args.Limit <= 0 {
				args.Limit = 5
			}
			if args.Limit > 10 {
				args.Limit = 10
			}

			searchCfg := cfg.GetSearchConfig()
			provider := searchCfg.Provider
			cacheKey := fmt.Sprintf("%s::%s::%d", provider, strings.ToLower(kw), args.Limit)
			searchCacheMu.Lock()
			if c, ok := searchCache[cacheKey]; ok && time.Since(c.at) < 3*time.Minute {
				searchCacheMu.Unlock()
				return ToolResult{Success: true, Content: c.content}
			}
			searchCacheMu.Unlock()

			runTavily := func() (string, error) {
				tvKey := strings.TrimSpace(searchCfg.TavilyAPIKey)
				if tvKey == "" {
					return "", fmt.Errorf("未配置 Tavily Search Key")
				}
				return callTavilySearch(ctx, tvKey, kw, args.Limit)
			}
			runDeepSeek := func() (string, error) {
				dsKey := strings.TrimSpace(searchCfg.DeepSeekAPIKey)
				if dsKey == "" {
					return "", fmt.Errorf("未配置 DeepSeek Search Key")
				}
				return callDeepSeekSearch(ctx, dsKey, kw, args.Limit)
			}

			type searchStep struct {
				name string
				fn   func() (string, error)
				key  string
			}
			var steps []searchStep
			switch provider {
			case "deepseek":
				steps = []searchStep{
					{name: "deepseek", fn: runDeepSeek, key: strings.TrimSpace(searchCfg.DeepSeekAPIKey)},
					{name: "tavily", fn: runTavily, key: strings.TrimSpace(searchCfg.TavilyAPIKey)},
				}
			case "tavily_only":
				steps = []searchStep{
					{name: "tavily", fn: runTavily, key: strings.TrimSpace(searchCfg.TavilyAPIKey)},
				}
			case "deepseek_only":
				steps = []searchStep{
					{name: "deepseek", fn: runDeepSeek, key: strings.TrimSpace(searchCfg.DeepSeekAPIKey)},
				}
			default: // "tavily"
				steps = []searchStep{
					{name: "tavily", fn: runTavily, key: strings.TrimSpace(searchCfg.TavilyAPIKey)},
					{name: "deepseek", fn: runDeepSeek, key: strings.TrimSpace(searchCfg.DeepSeekAPIKey)},
				}
			}

			var content string
			var lastErr error
			for _, st := range steps {
				if st.key == "" && len(steps) > 1 {
					continue
				}
				if out, err := st.fn(); err == nil && out != "" {
					content = out
					break
				} else if err != nil {
					lastErr = err
				}
			}
			if content == "" {
				errMsg := "未配置搜索 Key 或搜索接口暂不可用"
				if lastErr != nil {
					errMsg = lastErr.Error()
				}
				return ToolResult{Success: false, Error: errMsg, Content: "联网搜索失败：" + errMsg}
			}

			searchCacheMu.Lock()
			if len(searchCache) > 64 {
				searchCache = map[string]cachedSearch{}
			}
			searchCache[cacheKey] = cachedSearch{at: time.Now(), content: content}
			searchCacheMu.Unlock()
			return ToolResult{Success: true, Content: content}
		},
	})

	// 2. open_webpage（带 SSRF 内网防护的公开网页正文抓取，支持移动端短链元数据/OG 提取）
	reg.Register(Spec{
		Name:        "open_webpage",
		Description: "打开指定公网 HTTP/HTTPS 链接并提取网页标题与纯文本正文（自动适配抖音/B站/小红书等移动端分享短链的标题、作者与文案摘要）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url": map[string]any{"type": "string", "description": "要打开的公网网页 URL"},
			},
			"required": []string{"url"},
		},
		Handler: func(ctx context.Context, _ ToolContext, rawArgs string) ToolResult {
			var args struct {
				URL string `json:"url"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			target := strings.TrimSpace(args.URL)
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
				return ToolResult{Success: false, Error: fmt.Sprintf("http_%d", resp.StatusCode), Content: fmt.Sprintf("网页返回 HTTP %d（可尝试调用 web_browser 打开）", resp.StatusCode)}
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
				return ToolResult{Success: false, Error: "empty_page", Content: "该网页未能提取出可见正文（可能是纯前端渲染页面，建议改用 web_browser 工具打开查看）。"}
			}
			if title != "" {
				return ToolResult{Success: true, Content: fmt.Sprintf("标题：%s\n链接：%s\n正文：%s", title, finalURL, text)}
			}
			return ToolResult{Success: true, Content: fmt.Sprintf("链接：%s\n正文：%s", finalURL, text)}
		},
	})

	// 3. github_search（4 层智能 GitHub 检索：精确仓库+Release+README / 并发用户组织 / 相关性搜索 / 限流超时自动降级网页搜索）
	registerGitHubSearchTool(reg, cfg)

	// 4. get_weather（升级至 uapis.cn 实时天气接口，支持城市名或 6 位 adcode）
	reg.Register(Spec{
		Name:        "get_weather",
		Description: "查询指定城市的实时天气、温度、风向风力、相对湿度与发布时间（使用 uapis.cn 接口）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"city":   map[string]any{"type": "string", "description": "城市名称，如 吉林、张掖、北京、天津"},
				"adcode": map[string]any{"type": "string", "description": "可选：6 位行政区划代码，优先级高于 city"},
			},
		},
		Handler: func(ctx context.Context, _ ToolContext, rawArgs string) ToolResult {
			var args struct {
				City   string `json:"city"`
				Adcode string `json:"adcode"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			city := strings.TrimSpace(args.City)
			adcode := strings.TrimSpace(args.Adcode)
			if city == "" && adcode == "" {
				return ToolResult{Success: false, Error: "missing_city", Content: "请提供要查询天气的城市名（如 吉林、张掖）。"}
			}
			vals := url.Values{"lang": {"zh"}}
			if adcode != "" {
				vals.Set("adcode", adcode)
			}
			if city != "" {
				vals.Set("city", city)
			}
			endpoint := "https://uapis.cn/api/v1/misc/weather?" + vals.Encode()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
			req.Header.Set("User-Agent", "AstrumYouye")
			resp, err := httpClientWithTimeout(12 * time.Second).Do(req)
			if err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "查询天气失败：" + err.Error()}
			}
			defer resp.Body.Close()
			var raw map[string]any
			if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&raw); err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "天气接口返回解析失败"}
			}
			if resp.StatusCode >= 400 {
				return ToolResult{Success: false, Error: fmt.Sprintf("http_%d", resp.StatusCode), Content: fmt.Sprintf("天气接口返回错误：%v", raw["message"])}
			}
			return formatUapisWeather(city, raw)
		},
	})

	// 5. amap_search（高德地图地点/周边/地理编码）
	reg.Register(Spec{
		Name:        "amap_search",
		Description: "高德地图地点搜索、周边检索或地名转经纬度坐标。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"keywords":    map[string]any{"type": "string", "description": "搜索关键词，如 咖啡馆、北华大学"},
				"search_type": map[string]any{"type": "string", "enum": []string{"text", "around", "geocode"}},
				"city":        map[string]any{"type": "string", "description": "城市名"},
				"location":    map[string]any{"type": "string", "description": "around 模式中心坐标（经度,纬度）"},
				"address":     map[string]any{"type": "string", "description": "geocode 模式详细地址"},
			},
		},
		Handler: func(ctx context.Context, _ ToolContext, rawArgs string) ToolResult {
			apiKey := strings.TrimSpace(cfg.Search.AmapAPIKey)
			if apiKey == "" {
				return ToolResult{Success: false, Error: "missing_amap_key", Content: "未配置高德地图 Key"}
			}
			var args struct {
				Keywords   string `json:"keywords"`
				SearchType string `json:"search_type"`
				City       string `json:"city"`
				Location   string `json:"location"`
				Address    string `json:"address"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			vals := url.Values{"key": {apiKey}}
			endpoint := "https://restapi.amap.com/v5/place/text"
			switch args.SearchType {
			case "geocode":
				endpoint = "https://restapi.amap.com/v3/geocode/geo"
				vals.Set("address", args.Address)
				if args.City != "" {
					vals.Set("city", args.City)
				}
			case "around":
				endpoint = "https://restapi.amap.com/v5/place/around"
				vals.Set("keywords", args.Keywords)
				vals.Set("location", args.Location)
				vals.Set("radius", "3000")
				vals.Set("page_size", "8")
			default:
				vals.Set("keywords", args.Keywords)
				vals.Set("page_size", "8")
				if args.City != "" {
					vals.Set("region", args.City)
				}
			}
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+vals.Encode(), nil)
			resp, err := httpClientWithTimeout(12 * time.Second).Do(req)
			if err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "高德地图请求失败"}
			}
			defer resp.Body.Close()
			var data map[string]any
			if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&data); err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "高德返回解析失败"}
			}
			if fmt.Sprint(data["status"]) != "1" {
				return ToolResult{Success: false, Error: "amap_error", Content: fmt.Sprintf("高德返回错误：%v", data["info"])}
			}
			if args.SearchType == "geocode" {
				if geos, ok := data["geocodes"].([]any); ok && len(geos) > 0 {
					var lines []string
					for i, g := range geos {
						if i >= 5 {
							break
						}
						if m, ok := g.(map[string]any); ok {
							lines = append(lines, fmt.Sprintf("- %v (%v)", m["formatted_address"], m["location"]))
						}
					}
					return ToolResult{Success: true, Content: strings.Join(lines, "\n")}
				}
				return ToolResult{Success: true, Content: "未找到该地址坐标。"}
			}
			if pois, ok := data["pois"].([]any); ok && len(pois) > 0 {
				var lines []string
				for i, p := range pois {
					if i >= 8 {
						break
					}
					if m, ok := p.(map[string]any); ok {
						lines = append(lines, fmt.Sprintf("- %v | 地址：%v | 坐标：%v", m["name"], m["address"], m["location"]))
					}
				}
				return ToolResult{Success: true, Content: strings.Join(lines, "\n")}
			}
			return ToolResult{Success: true, Content: "未找到相关地点。"}
		},
	})

	// 6. get_master_status（按需拉取主人 Windows 电脑当前活跃窗口状态）
	if cfg.StatusPullEnabled && strings.TrimSpace(cfg.StatusPullURL) != "" {
		reg.Register(Spec{
			Name:        "get_master_status",
			Description: "查看主人电脑当前的在线状态、正在用的软件与窗口标题（按需拉取，失败时静默降级）。",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			Handler: func(ctx context.Context, _ ToolContext, _ string) ToolResult {
				ttl := time.Duration(cfg.StatusPullCacheTTL) * time.Second
				if ttl <= 0 {
					ttl = 60 * time.Second
				}
				statusCacheMu.Lock()
				if statusCached != "" && time.Since(statusAt) < ttl {
					val := statusCached
					statusCacheMu.Unlock()
					return ToolResult{Success: true, Content: val}
				}
				statusCacheMu.Unlock()

				to := time.Duration(cfg.StatusPullTimeout * float64(time.Second))
				if to <= 0 {
					to = 2 * time.Second
				}
				endpoint := strings.TrimRight(cfg.StatusPullURL, "/") + "/status"
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
				if cfg.StatusPullToken != "" {
					req.Header.Set("X-Status-Token", cfg.StatusPullToken)
				}
				resp, err := httpClientWithTimeout(to).Do(req)
				if err != nil {
					return ToolResult{Success: false, Error: "offline", Content: "主人电脑状态服务暂时连不上（可能关机或休眠了）。"}
				}
				defer resp.Body.Close()
				var payload struct {
					OK          bool    `json:"ok"`
					IdleSeconds float64 `json:"idle_seconds"`
					Active      bool    `json:"active"`
					Process     string  `json:"process"`
					Window      string  `json:"window"`
				}
				if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&payload); err != nil || !payload.OK {
					return ToolResult{Success: false, Error: "invalid_status", Content: "未获取到有效的主人电脑状态。"}
				}
				state := "活跃中"
				if !payload.Active {
					state = fmt.Sprintf("离开 %.0f 秒", payload.IdleSeconds)
				}
				txt := fmt.Sprintf("主人电脑状态：%s | 进程：%s | 窗口：%s", state, payload.Process, payload.Window)
				statusCacheMu.Lock()
				statusCached = txt
				statusAt = time.Now()
				statusCacheMu.Unlock()
				return ToolResult{Success: true, Content: txt}
			},
		})
	}
}

var (
	deepSeekSearchEndpoint = "https://api.deepseek.com/v1/tools/search"
	tavilySearchEndpoint   = "https://api.tavily.com/search"
)

func callDeepSeekSearch(ctx context.Context, apiKey, query string, limit int) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"query": query,
		"count": limit,
	})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, deepSeekSearchEndpoint, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := httpClientWithTimeout(15 * time.Second).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", fmt.Errorf("deepseek search HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512*1024)).Decode(&parsed); err != nil {
		return "", err
	}
	var items []any
	if v, ok := parsed["results"].([]any); ok {
		items = v
	} else if d, ok := parsed["data"].(map[string]any); ok {
		if v, ok := d["results"].([]any); ok {
			items = v
		}
	}
	return formatSearchItems(items, limit), nil
}

func callTavilySearch(ctx context.Context, apiKey, query string, limit int) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"api_key":     apiKey,
		"query":       query,
		"max_results": limit,
	})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, tavilySearchEndpoint, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClientWithTimeout(15 * time.Second).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("tavily HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512*1024)).Decode(&parsed); err != nil {
		return "", err
	}
	items, _ := parsed["results"].([]any)
	return formatSearchItems(items, limit), nil
}

func formatSearchItems(items []any, limit int) string {
	var lines []string
	for i, raw := range items {
		if i >= limit {
			break
		}
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		title := strings.TrimSpace(fmt.Sprint(m["title"]))
		u := strings.TrimSpace(fmt.Sprint(m["url"]))
		snippet := strings.TrimSpace(fmt.Sprint(m["snippet"]))
		if snippet == "" || snippet == "<nil>" {
			snippet = strings.TrimSpace(fmt.Sprint(m["content"]))
		}
		if r := []rune(snippet); len(r) > 180 {
			snippet = string(r[:180]) + "…"
		}
		lines = append(lines, fmt.Sprintf("%d. %s\n   %s\n   %s", i+1, title, snippet, u))
	}
	return strings.Join(lines, "\n")
}

func formatUapisWeather(fallbackCity string, raw map[string]any) ToolResult {
	s := func(k string) string {
		v, ok := raw[k]
		if !ok || v == nil {
			return ""
		}
		str := strings.TrimSpace(fmt.Sprint(v))
		if str == "<nil>" {
			return ""
		}
		return str
	}
	if code := s("code"); code != "" && code != "0" && code != "200" {
		msg := s("message")
		if msg == "" {
			msg = code
		}
		return ToolResult{Success: false, Error: code, Content: "天气查询失败：" + msg}
	}
	weather := s("weather")
	temp := s("temperature")
	if weather == "" && temp == "" {
		return ToolResult{Success: false, Error: "weather_no_data", Content: "没查到该城市的天气数据，换个城市名试试。"}
	}
	locParts := []string{}
	for _, k := range []string{"province", "city", "district"} {
		if v := s(k); v != "" {
			dup := false
			for _, ex := range locParts {
				if ex == v {
					dup = true
					break
				}
			}
			if !dup {
				locParts = append(locParts, v)
			}
		}
	}
	loc := strings.Join(locParts, " ")
	if loc == "" {
		loc = fallbackCity
	}
	head := fmt.Sprintf("%s 当前：%s", loc, weather)
	if temp != "" {
		head += " " + temp + "℃"
	}
	var extra []string
	if hum := s("humidity"); hum != "" {
		extra = append(extra, "湿度"+hum+"%")
	}
	if wd := s("wind_direction"); wd != "" {
		wp := s("wind_power")
		extra = append(extra, wd+wp)
	}
	if rt := s("report_time"); rt != "" {
		extra = append(extra, "更新:"+rt)
	}
	lines := []string{head}
	if len(extra) > 0 {
		lines = append(lines, strings.Join(extra, " | "))
	}
	return ToolResult{Success: true, Content: strings.Join(lines, "\n")}
}

// ValidatePublicURL 阻断 file://、localhost、环回和私网 IP，防范 SSRF。
func ValidatePublicURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("无效 URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("仅允许 http/https 协议")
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
		if isPrivateIP(ip) {
			return fmt.Errorf("目标域名解析到内网地址")
		}
	}
	return nil
}

func isPrivateIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}

// ExtractReadableText 剥离脚本样式和 HTML 标签，返回清洗后的标题与截断正文。
func ExtractReadableText(rawHTML string, maxRunes int) (title, body string) {
	if m := titleRe.FindStringSubmatch(rawHTML); len(m) >= 2 {
		title = strings.TrimSpace(html.UnescapeString(multiWSRe.ReplaceAllString(m[1], " ")))
	}
	noScript := scriptRe.ReplaceAllString(rawHTML, " ")
	plain := htmlTagRe.ReplaceAllString(noScript, " ")
	plain = html.UnescapeString(plain)
	plain = strings.TrimSpace(multiWSRe.ReplaceAllString(plain, " "))
	runes := []rune(plain)
	if maxRunes > 0 && len(runes) > maxRunes {
		plain = string(runes[:maxRunes]) + "…"
	}
	return title, plain
}

var (
	metaTagRe    = regexp.MustCompile(`(?is)<meta\s+[^>]+>`)
	metaAttrRe   = regexp.MustCompile(`(?is)(property|name|content)\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	routerDataRe = regexp.MustCompile(`(?is)window\._ROUTER_DATA\s*=\s*(\{.*?\})\s*;?\s*</script>`)
)

func isMobileShareHost(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	h := strings.ToLower(strings.TrimSpace(u.Hostname()))
	for _, pat := range []string{
		"v.douyin.com", "m.douyin.com", "iesdouyin.com", "www.iesdouyin.com", "douyin.com",
		"xhslink.com", "xiaohongshu.com", "b23.tv", "m.bilibili.com",
		"v.kuaishou.com", "m.weibo.cn", "weibo.cn",
	} {
		if h == pat || strings.HasSuffix(h, "."+pat) {
			return true
		}
	}
	return false
}

// ExtractSharePageSummary 从抖音/小红书/B站等移动端分享页 HTML 中提取内嵌元数据（_ROUTER_DATA 或 OpenGraph meta），
// 当页面正文只是纯客户端加载壳时也能还原视频/图文标题、作者、文案与互动数据。
func ExtractSharePageSummary(rawHTML, finalURL string) string {
	if rawHTML == "" {
		return ""
	}
	// 1. 优先解析抖音移动分享页内嵌 window._ROUTER_DATA
	if m := routerDataRe.FindStringSubmatch(rawHTML); len(m) >= 2 {
		var root any
		if json.Unmarshal([]byte(m[1]), &root) == nil {
			if item := findDouyinItemMap(root); item != nil {
				desc := strings.TrimSpace(asStringField(item["desc"]))
				var author string
				if au, ok := item["author"].(map[string]any); ok {
					author = strings.TrimSpace(asStringField(au["nickname"]))
				}
				var stats []string
				if st, ok := item["statistics"].(map[string]any); ok {
					if v := asInt64Field(st["digg_count"]); v > 0 {
						stats = append(stats, fmt.Sprintf("点赞 %d", v))
					}
					if v := asInt64Field(st["comment_count"]); v > 0 {
						stats = append(stats, fmt.Sprintf("评论 %d", v))
					}
					if v := asInt64Field(st["collect_count"]); v > 0 {
						stats = append(stats, fmt.Sprintf("收藏 %d", v))
					}
					if v := asInt64Field(st["share_count"]); v > 0 {
						stats = append(stats, fmt.Sprintf("转发 %d", v))
					}
				}
				if desc != "" || author != "" {
					var lines []string
					lines = append(lines, "【移动端分享页元数据】")
					if author != "" {
						lines = append(lines, "作者："+author)
					}
					if desc != "" {
						lines = append(lines, "文案/标题："+desc)
					}
					if len(stats) > 0 {
						lines = append(lines, "互动数据："+strings.Join(stats, " | "))
					}
					if finalURL != "" {
						lines = append(lines, "链接："+finalURL)
					}
					return strings.Join(lines, "\n")
				}
			}
		}
	}

	// 2. 兜底提取标准 OpenGraph / description 元数据（仅当可见正文过短/是空壳且 OG 信息完整时启用）
	if !isMobileShareHost(finalURL) {
		return ""
	}
	metas := extractMetaMap(rawHTML)
	ogTitle := strings.TrimSpace(metas["og:title"])
	ogDesc := strings.TrimSpace(metas["og:description"])
	if ogDesc == "" {
		ogDesc = strings.TrimSpace(metas["description"])
	}
	if ogTitle == "" && ogDesc == "" {
		return ""
	}
	_, body := ExtractReadableText(rawHTML, 500)
	if len([]rune(body)) >= 120 {
		// 已经有完整正文，让常规正文流程返回更全的信息
		return ""
	}
	var lines []string
	if ogTitle != "" {
		lines = append(lines, "标题："+ogTitle)
	}
	if ogDesc != "" && ogDesc != ogTitle {
		lines = append(lines, "摘要："+ogDesc)
	}
	if finalURL != "" {
		lines = append(lines, "链接："+finalURL)
	}
	return strings.Join(lines, "\n")
}

func extractMetaMap(rawHTML string) map[string]string {
	out := map[string]string{}
	for _, tag := range metaTagRe.FindAllString(rawHTML, 80) {
		var key, val string
		for _, mm := range metaAttrRe.FindAllStringSubmatch(tag, -1) {
			k := strings.ToLower(mm[1])
			v := mm[2]
			if v == "" {
				v = mm[3]
			}
			v = html.UnescapeString(strings.TrimSpace(v))
			if k == "property" || k == "name" {
				key = strings.ToLower(v)
			} else if k == "content" {
				val = v
			}
		}
		if key != "" && val != "" {
			if _, exists := out[key]; !exists {
				out[key] = val
			}
		}
	}
	return out
}

func findDouyinItemMap(v any) map[string]any {
	switch cur := v.(type) {
	case map[string]any:
		if list, ok := cur["item_list"].([]any); ok && len(list) > 0 {
			if first, ok := list[0].(map[string]any); ok {
				return first
			}
		}
		for _, child := range cur {
			if found := findDouyinItemMap(child); found != nil {
				return found
			}
		}
	case []any:
		for _, child := range cur {
			if found := findDouyinItemMap(child); found != nil {
				return found
			}
		}
	}
	return nil
}

func asStringField(v any) string {
	s, _ := v.(string)
	return s
}

func asInt64Field(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	}
	return 0
}

// resolveOutboundProxy 读取 configs/proxy.json（或代理环境变量）并做 350ms TCP 探活，不可达自动回退直连。
func resolveOutboundProxy(projectRoot string) string {
	var candidates []string
	if projectRoot != "" {
		candidates = append(candidates, filepath.Join(projectRoot, "configs", "proxy.json"))
	}
	candidates = append(candidates, filepath.Join("configs", "proxy.json"))

	var proxyStr string
	for _, p := range candidates {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != "" {
			proxyStr = strings.TrimSpace(s)
			break
		}
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil {
			for _, k := range []string{"https", "http", "all", "proxy"} {
				if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
					proxyStr = strings.TrimSpace(v)
					break
				}
			}
		}
		if proxyStr != "" {
			break
		}
	}
	if proxyStr == "" {
		for _, envKey := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
			if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
				proxyStr = v
				break
			}
		}
	}
	if proxyStr == "" {
		return ""
	}
	u, err := url.Parse(proxyStr)
	if err != nil || u.Host == "" {
		return ""
	}
	addr := u.Host
	if _, _, err := net.SplitHostPort(addr); err != nil {
		if u.Scheme == "https" {
			addr += ":443"
		} else {
			addr += ":80"
		}
	}
	conn, err := net.DialTimeout("tcp", addr, 350*time.Millisecond)
	if err != nil {
		return ""
	}
	_ = conn.Close()
	return proxyStr
}
