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
	// 1. search_web（优先 DeepSeek 官方搜索接口，失败或未配时自动回退 Tavily）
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

			cacheKey := fmt.Sprintf("%s::%d", strings.ToLower(kw), args.Limit)
			searchCacheMu.Lock()
			if c, ok := searchCache[cacheKey]; ok && time.Since(c.at) < 3*time.Minute {
				searchCacheMu.Unlock()
				return ToolResult{Success: true, Content: c.content}
			}
			searchCacheMu.Unlock()

			var content string
			var lastErr error
			if dsKey := strings.TrimSpace(cfg.Search.DeepSeekAPIKey); dsKey != "" {
				if out, err := callDeepSeekSearch(ctx, dsKey, kw, args.Limit); err == nil && out != "" {
					content = out
				} else {
					lastErr = err
				}
			}
			if content == "" {
				if tvKey := strings.TrimSpace(cfg.Search.TavilyAPIKey); tvKey != "" {
					if out, err := callTavilySearch(ctx, tvKey, kw, args.Limit); err == nil && out != "" {
						content = out
					} else {
						lastErr = err
					}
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

	// 2. open_webpage（带 SSRF 内网防护的公开网页正文抓取）
	reg.Register(Spec{
		Name:        "open_webpage",
		Description: "打开指定公网 HTTP/HTTPS 链接并提取网页标题与纯文本正文。",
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
			if err := ValidatePublicURL(target); err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "拒绝访问该地址：" + err.Error()}
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
			if err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "无效链接"}
			}
			req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/126.0.0.0 Safari/537.36")
			resp, err := httpClientWithTimeout(15 * time.Second).Do(req)
			if err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "抓取网页失败：" + err.Error()}
			}
			defer resp.Body.Close()
			if resp.StatusCode >= 400 {
				return ToolResult{Success: false, Error: fmt.Sprintf("http_%d", resp.StatusCode), Content: fmt.Sprintf("网页返回 HTTP %d", resp.StatusCode)}
			}
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
			title, text := ExtractReadableText(string(raw), 3500)
			if text == "" {
				return ToolResult{Success: false, Error: "empty_page", Content: "该网页未能提取出可见正文（可能需要前端渲染）。"}
			}
			if title != "" {
				return ToolResult{Success: true, Content: fmt.Sprintf("标题：%s\n链接：%s\n正文：%s", title, target, text)}
			}
			return ToolResult{Success: true, Content: fmt.Sprintf("链接：%s\n正文：%s", target, text)}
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

func callDeepSeekSearch(ctx context.Context, apiKey, query string, limit int) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"query": query,
		"count": limit,
	})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.deepseek.com/v1/tools/search", bytes.NewReader(body))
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
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.tavily.com/search", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClientWithTimeout(15 * time.Second).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("tavily HTTP %d", resp.StatusCode)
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
