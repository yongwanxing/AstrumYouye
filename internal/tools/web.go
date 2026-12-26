package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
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

	scriptRe  = regexp.MustCompile(`(?is)<(script|style|noscript|svg)[^>]*>.*?</(script|style|noscript|svg)>`)
	titleRe   = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	htmlTagRe = regexp.MustCompile(`(?s)<[^>]+>`)
	multiWSRe = regexp.MustCompile(`\s+`)

	amapBaseURL = "https://restapi.amap.com"
)

func httpClientWithTimeout(d time.Duration) *http.Client {
	return &http.Client{Timeout: d}
}

// RegisterWebTools 注册联网搜索、网页阅读、GitHub 检索、实时天气、高德地图与主人电脑状态查询工具。
func RegisterWebTools(reg *Registry, cfg *config.Config) {
	// 1. search_web（支持配置默认平台：Google Grounding / Tavily / DeepSeek 优先，失败可自动回退或指定单一平台）
	reg.Register(Spec{
		Name:        "search_web",
		Description: "搜索公开互联网实时信息（新闻、版本、价格、资料、主播/UP主、人物近况等），返回摘要与参考来源。请直接用自然关键词（如“抖音 MC 主播 凉沐沐沐沐吖”），不要滥用双引号或 site: 限定符以免漏掉结果。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"keyword": map[string]any{"type": "string", "description": "自然语言搜索关键词（避免不必要的精确双引号和 site:）"},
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
			gemBase, gemKey, gemModel := resolveGeminiSearchEndpoint(cfg, searchCfg)
			cacheKey := fmt.Sprintf("%s::%s::%s::%d", provider, gemModel, strings.ToLower(kw), args.Limit)
			searchCacheMu.Lock()
			if c, ok := searchCache[cacheKey]; ok && time.Since(c.at) < 3*time.Minute {
				searchCacheMu.Unlock()
				return ToolResult{Success: true, Content: c.content}
			}
			searchCacheMu.Unlock()

			runGoogle := func() (string, error) {
				if gemBase == "" || gemKey == "" {
					return "", fmt.Errorf("未配置 Gemini Google Search 接口地址或 Key")
				}
				return callGeminiGoogleSearch(ctx, gemBase, gemKey, gemModel, kw, args.Limit)
			}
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
			case "google":
				steps = []searchStep{
					{name: "google", fn: runGoogle, key: gemKey},
					{name: "tavily", fn: runTavily, key: strings.TrimSpace(searchCfg.TavilyAPIKey)},
					{name: "deepseek", fn: runDeepSeek, key: strings.TrimSpace(searchCfg.DeepSeekAPIKey)},
				}
			case "google_only":
				steps = []searchStep{
					{name: "google", fn: runGoogle, key: gemKey},
				}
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
			var usedProvider string
			for _, st := range steps {
				if st.key == "" && len(steps) > 1 {
					continue
				}
				if out, err := st.fn(); err == nil && out != "" {
					content = out
					usedProvider = st.name
					break
				} else if err != nil {
					lastErr = err
					log.Printf("[SearchWeb] 引擎=%s 失败: %v", st.name, err)
				}
			}
			if content == "" {
				errMsg := "未配置搜索 Key 或搜索接口暂不可用"
				if lastErr != nil {
					errMsg = lastErr.Error()
				}
				return ToolResult{Success: false, Error: errMsg, Content: "联网搜索失败：" + errMsg}
			}
			if usedProvider == "google" {
				log.Printf("[SearchWeb] 命中 google(%s) | kw=%q", gemModel, kw)
			} else if usedProvider != "" {
				log.Printf("[SearchWeb] 命中 %s | kw=%q", usedProvider, kw)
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

	// 2. github_search（4 层智能 GitHub 检索：精确仓库+Release+README / 并发用户组织 / 相关性搜索 / 限流超时自动降级网页搜索）
	registerGitHubSearchTool(reg, cfg)

	// 3. amap_search（高德地图地点/周边/地理编码查询，附带高德 v5 商圈、评分、人均、营业时间、电话与特色标签）
	reg.Register(Spec{
		Name:        "amap_search",
		Description: "高德地图地点搜索、周边检索与地址坐标查询（text=关键字查店/景点/地址，around=坐标周边检索，geocode=地址转经纬度），自动附带评分、人均消费、营业时间、电话与特色标签（若要看详细网友文字评价可配合 search_web 补充）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"keywords":    map[string]any{"type": "string", "description": "搜索关键词，如 咖啡馆、火锅、某店名或景点"},
				"search_type": map[string]any{"type": "string", "enum": []string{"text", "around", "geocode"}, "description": "检索模式：text(默认地点搜索)、around(周边检索)、geocode(地址转经纬度)"},
				"city":        map[string]any{"type": "string", "description": "可选：城市名或区县名，如 北京、长春"},
				"location":    map[string]any{"type": "string", "description": "around 模式必填：中心坐标（经度,纬度）"},
				"radius":      map[string]any{"type": "integer", "description": "around 模式半径（米），默认 3000，最大 50000"},
				"address":     map[string]any{"type": "string", "description": "geocode 模式必填：详细地址"},
				"limit":       map[string]any{"type": "integer", "description": "返回数量，默认 8，最多 15"},
			},
		},
		Handler: func(ctx context.Context, _ ToolContext, rawArgs string) ToolResult {
			return handleAmapSearch(ctx, cfg, rawArgs)
		},
	})

	// 4. get_master_status（按需拉取主人 Windows 电脑当前活跃窗口状态）
	if sp := cfg.GetStatusPullConfig(); sp.Enabled && strings.TrimSpace(sp.URL) != "" {
		reg.Register(Spec{
			Name:        "get_master_status",
			Description: "查看主人电脑当前的在线状态、正在用的软件与窗口标题（按需拉取，失败时静默降级）。",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			Handler: func(ctx context.Context, _ ToolContext, _ string) ToolResult {
				snap, err := FetchMasterStatus(ctx, cfg)
				if err != nil {
					return ToolResult{Success: false, Error: "offline", Content: "主人电脑状态服务暂时连不上（可能关机或休眠了）。"}
				}
				return ToolResult{Success: true, Content: snap.Formatted}
			},
		})
	}
}

// MasterStatusSnapshot 表示从主人电脑拉取到的结构化在线活跃窗口状态（供 get_master_status 与后台陪伴引擎共用）。
type MasterStatusSnapshot struct {
	Active      bool
	IdleSeconds float64
	Process     string
	Window      string
	Formatted   string
	FetchedAt   time.Time
}

var (
	statusSnapCached MasterStatusSnapshot
)

// FetchMasterStatus 按需拉取并缓存主人 Windows 电脑当前活跃窗口状态。
func FetchMasterStatus(ctx context.Context, cfg *config.Config) (MasterStatusSnapshot, error) {
	if cfg == nil {
		return MasterStatusSnapshot{}, fmt.Errorf("status pull disabled")
	}
	sp := cfg.GetStatusPullConfig()
	if !sp.Enabled || strings.TrimSpace(sp.URL) == "" {
		return MasterStatusSnapshot{}, fmt.Errorf("status pull disabled")
	}
	ttl := time.Duration(sp.CacheTTL) * time.Second
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	statusCacheMu.Lock()
	if statusCached != "" && time.Since(statusAt) < ttl {
		snap := statusSnapCached
		statusCacheMu.Unlock()
		return snap, nil
	}
	statusCacheMu.Unlock()

	to := time.Duration(sp.Timeout * float64(time.Second))
	if to <= 0 {
		to = 2 * time.Second
	}
	endpoint := strings.TrimRight(sp.URL, "/") + "/status"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return MasterStatusSnapshot{}, err
	}
	if sp.Token != "" {
		req.Header.Set("X-Status-Token", sp.Token)
	}
	resp, err := httpClientWithTimeout(to).Do(req)
	if err != nil {
		return MasterStatusSnapshot{}, err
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
		return MasterStatusSnapshot{}, fmt.Errorf("invalid status payload")
	}
	state := "活跃中"
	if !payload.Active {
		state = fmt.Sprintf("离开 %.0f 秒", payload.IdleSeconds)
	}
	txt := fmt.Sprintf("主人电脑状态：%s | 进程：%s | 窗口：%s", state, payload.Process, payload.Window)
	now := time.Now()
	snap := MasterStatusSnapshot{
		Active:      payload.Active,
		IdleSeconds: payload.IdleSeconds,
		Process:     strings.TrimSpace(payload.Process),
		Window:      strings.TrimSpace(payload.Window),
		Formatted:   txt,
		FetchedAt:   now,
	}
	statusCacheMu.Lock()
	statusCached = txt
	statusAt = now
	statusSnapCached = snap
	statusCacheMu.Unlock()
	return snap, nil
}

var (
	deepSeekSearchEndpoint = "https://api.deepseek.com/v1/tools/search"
	tavilySearchEndpoint   = "https://api.tavily.com/search"
)

func resolveGeminiSearchEndpoint(cfg *config.Config, sc config.SearchConfig) (baseURL, apiKey, model string) {
	baseURL = strings.TrimSpace(sc.GeminiBaseURL)
	apiKey = strings.TrimSpace(sc.GeminiAPIKey)
	model = strings.TrimSpace(sc.GeminiModel)
	if model == "" {
		model = "gemini-3.8-flash"
	}
	if cfg != nil && (baseURL == "" || apiKey == "") {
		primary, backup := cfg.PrimaryAndBackupRoutes()
		// 优先选择模型名含 gemini 的线路（常见为备线 CPA Gemini 通道），否则依次回退 backup / primary
		ordered := []config.ModelRoute{backup, primary}
		if strings.Contains(strings.ToLower(primary.Model), "gemini") && !strings.Contains(strings.ToLower(backup.Model), "gemini") {
			ordered = []config.ModelRoute{primary, backup}
		}
		for _, r := range ordered {
			if baseURL == "" && strings.TrimSpace(r.BaseURL) != "" {
				baseURL = strings.TrimSpace(r.BaseURL)
			}
			if apiKey == "" && strings.TrimSpace(r.APIKey) != "" {
				apiKey = strings.TrimSpace(r.APIKey)
			}
			if baseURL != "" && apiKey != "" {
				break
			}
		}
	}
	return baseURL, apiKey, model
}

func buildGeminiGenerateContentURL(baseURL, model string) string {
	root := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	for _, suf := range []string{"/v1beta/openai", "/v1beta", "/v1"} {
		if strings.HasSuffix(strings.ToLower(root), suf) {
			root = root[:len(root)-len(suf)]
			break
		}
	}
	root = strings.TrimRight(root, "/")
	return fmt.Sprintf("%s/v1beta/models/%s:generateContent", root, url.PathEscape(model))
}

func callGeminiGoogleSearch(ctx context.Context, baseURL, apiKey, model, query string, limit int) (string, error) {
	endpoint := buildGeminiGenerateContentURL(baseURL, model)
	prompt := fmt.Sprintf(
		"请使用 Google 搜索查询以下关键词的公开实时资料，简明准确地列出核心事实（平台/身份/定位/关键细节/近期动态），不要编造未查到的内容。关键词：%s",
		query,
	)
	payload := map[string]any{
		"contents": []map[string]any{
			{"role": "user", "parts": []map[string]any{{"text": prompt}}},
		},
		"tools": []map[string]any{
			{"google_search": map[string]any{}},
		},
		"generationConfig": map[string]any{
			"temperature":     0.1,
			"maxOutputTokens": 700,
			"thinkingConfig":  map[string]any{"thinkingBudget": 0},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", apiKey)
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := httpClientWithTimeout(22 * time.Second).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", fmt.Errorf("gemini google search HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var parsed struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text    string `json:"text"`
					Thought bool   `json:"thought"`
				} `json:"parts"`
			} `json:"content"`
			GroundingMetadata struct {
				WebSearchQueries []string `json:"webSearchQueries"`
				GroundingChunks  []struct {
					Web struct {
						URI   string `json:"uri"`
						Title string `json:"title"`
					} `json:"web"`
				} `json:"groundingChunks"`
			} `json:"groundingMetadata"`
		} `json:"candidates"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1024*1024)).Decode(&parsed); err != nil {
		return "", err
	}
	if len(parsed.Candidates) == 0 {
		return "", fmt.Errorf("gemini google search 返回空候选")
	}

	cand := parsed.Candidates[0]
	var textBuf strings.Builder
	for _, p := range cand.Content.Parts {
		if p.Thought {
			continue
		}
		textBuf.WriteString(p.Text)
	}
	summary := strings.TrimSpace(textBuf.String())

	var sources []string
	seen := map[string]bool{}
	for _, ch := range cand.GroundingMetadata.GroundingChunks {
		title := strings.TrimSpace(ch.Web.Title)
		uri := strings.TrimSpace(ch.Web.URI)
		if title == "" && uri == "" {
			continue
		}
		dedupKey := title + "|" + uri
		if seen[dedupKey] {
			continue
		}
		seen[dedupKey] = true
		if title != "" && uri != "" {
			sources = append(sources, fmt.Sprintf("%d. %s (%s)", len(sources)+1, title, uri))
		} else if title != "" {
			sources = append(sources, fmt.Sprintf("%d. %s", len(sources)+1, title))
		} else {
			sources = append(sources, fmt.Sprintf("%d. %s", len(sources)+1, uri))
		}
		if limit > 0 && len(sources) >= limit {
			break
		}
	}

	if summary == "" && len(sources) == 0 {
		return "", fmt.Errorf("gemini google search 未返回有效内容")
	}
	if len(sources) == 0 {
		return summary, nil
	}
	if summary == "" {
		return "【Google 搜索参考来源】\n" + strings.Join(sources, "\n"), nil
	}
	return summary + "\n\n【参考来源】\n" + strings.Join(sources, "\n"), nil
}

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

func amapStr(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case float64:
		return strings.TrimSpace(fmt.Sprintf("%g", t))
	default:
		return ""
	}
}

func handleAmapSearch(ctx context.Context, cfg *config.Config, rawArgs string) ToolResult {
	apiKey := ""
	if cfg != nil {
		apiKey = strings.TrimSpace(cfg.GetSearchConfig().AmapAPIKey)
	}
	if apiKey == "" {
		return ToolResult{Success: false, Error: "missing_amap_key", Content: "未配置高德地图 Key（请在 WebUI 配置 search.amap_api_key）。"}
	}
	var args struct {
		Keywords   string `json:"keywords"`
		SearchType string `json:"search_type"`
		City       string `json:"city"`
		Location   string `json:"location"`
		Radius     int    `json:"radius"`
		Address    string `json:"address"`
		Limit      int    `json:"limit"`
	}
	_ = json.Unmarshal([]byte(rawArgs), &args)

	mode := strings.ToLower(strings.TrimSpace(args.SearchType))
	if mode == "" {
		mode = "text"
	}
	limit := args.Limit
	if limit <= 0 {
		limit = 8
	}
	if limit > 15 {
		limit = 15
	}
	base := strings.TrimRight(amapBaseURL, "/")
	vals := url.Values{"key": {apiKey}}
	endpoint := base + "/v5/place/text"

	switch mode {
	case "geocode":
		addr := strings.TrimSpace(args.Address)
		if addr == "" {
			addr = strings.TrimSpace(args.Keywords)
		}
		if addr == "" {
			return ToolResult{Success: false, Error: "missing_address", Content: "缺少要查询坐标的详细地址（address）。"}
		}
		endpoint = base + "/v3/geocode/geo"
		vals.Set("address", addr)
		if c := strings.TrimSpace(args.City); c != "" {
			vals.Set("city", c)
		}
	case "around":
		loc := strings.TrimSpace(args.Location)
		if loc == "" {
			return ToolResult{Success: false, Error: "missing_location", Content: "around 周边检索缺少中心坐标 location（格式：经度,纬度；可先用 geocode 或 text 查坐标）。"}
		}
		radius := args.Radius
		if radius <= 0 {
			radius = 3000
		}
		if radius > 50000 {
			radius = 50000
		}
		endpoint = base + "/v5/place/around"
		if kw := strings.TrimSpace(args.Keywords); kw != "" {
			vals.Set("keywords", kw)
		}
		vals.Set("location", loc)
		vals.Set("radius", fmt.Sprintf("%d", radius))
		vals.Set("page_size", fmt.Sprintf("%d", limit))
		vals.Set("show_fields", "business")
	case "text":
		kw := strings.TrimSpace(args.Keywords)
		if kw == "" {
			kw = strings.TrimSpace(args.Address)
		}
		if kw == "" {
			return ToolResult{Success: false, Error: "missing_keywords", Content: "缺少高德地点搜索关键词（keywords）。"}
		}
		vals.Set("keywords", kw)
		vals.Set("page_size", fmt.Sprintf("%d", limit))
		vals.Set("show_fields", "business")
		if c := strings.TrimSpace(args.City); c != "" {
			vals.Set("region", c)
		}
	default:
		return ToolResult{Success: false, Error: "invalid_search_type", Content: "不支持的 search_type：" + mode + "（可选 text / around / geocode）"}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+vals.Encode(), nil)
	if err != nil {
		return ToolResult{Success: false, Error: err.Error(), Content: "高德地图请求构造失败"}
	}
	req.Header.Set("User-Agent", "AstrumYouye")
	resp, err := httpClientWithTimeout(12 * time.Second).Do(req)
	if err != nil {
		return ToolResult{Success: false, Error: err.Error(), Content: "高德地图请求失败：" + err.Error()}
	}
	defer resp.Body.Close()

	var data map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512*1024)).Decode(&data); err != nil {
		return ToolResult{Success: false, Error: err.Error(), Content: "高德地图返回解析失败"}
	}
	if fmt.Sprint(data["status"]) != "1" {
		return ToolResult{Success: false, Error: "amap_error", Content: fmt.Sprintf("高德返回错误：%v", data["info"])}
	}

	if mode == "geocode" {
		geos, _ := data["geocodes"].([]any)
		if len(geos) == 0 {
			return ToolResult{Success: true, Content: "未找到该地址对应的经纬度坐标。"}
		}
		var lines []string
		for i, g := range geos {
			if i >= 5 {
				break
			}
			m, ok := g.(map[string]any)
			if !ok {
				continue
			}
			formatted := amapStr(m, "formatted_address")
			loc := amapStr(m, "location")
			level := amapStr(m, "level")
			line := fmt.Sprintf("- %s | 坐标：%s", formatted, loc)
			if level != "" {
				line += " | 级别：" + level
			}
			lines = append(lines, line)
		}
		if len(lines) == 0 {
			return ToolResult{Success: true, Content: "未找到该地址对应的经纬度坐标。"}
		}
		return ToolResult{Success: true, Content: strings.Join(lines, "\n")}
	}

	pois, _ := data["pois"].([]any)
	if len(pois) == 0 {
		return ToolResult{Success: true, Content: "高德地图未找到相关地点。"}
	}
	var lines []string
	for i, p := range pois {
		if i >= limit {
			break
		}
		m, ok := p.(map[string]any)
		if !ok {
			continue
		}
		name := amapStr(m, "name")
		if name == "" {
			continue
		}
		parts := []string{fmt.Sprintf("%d. %s", len(lines)+1, name)}
		if typ := amapStr(m, "type"); typ != "" {
			segs := strings.Split(typ, ";")
			lastSeg := strings.TrimSpace(segs[len(segs)-1])
			if lastSeg != "" {
				parts[0] += " [" + lastSeg + "]"
			}
		}
		region := strings.TrimSpace(amapStr(m, "cityname") + amapStr(m, "adname"))
		addr := amapStr(m, "address")
		if addr != "" && region != "" && !strings.HasPrefix(addr, region) {
			parts = append(parts, "地址："+region+" "+addr)
		} else if addr != "" {
			parts = append(parts, "地址："+addr)
		} else if region != "" {
			parts = append(parts, "区域："+region)
		}
		if biz, ok := m["business"].(map[string]any); ok {
			if rating := amapStr(biz, "rating"); rating != "" {
				parts = append(parts, "评分："+rating)
			}
			if cost := amapStr(biz, "cost"); cost != "" {
				parts = append(parts, "人均："+cost+"元")
			}
			if open := amapStr(biz, "opentime_today"); open != "" {
				parts = append(parts, "今日营业："+open)
			} else if openW := amapStr(biz, "opentime_week"); openW != "" {
				parts = append(parts, "营业："+openW)
			}
			if tel := amapStr(biz, "tel"); tel != "" {
				parts = append(parts, "电话："+tel)
			}
			if tag := amapStr(biz, "tag"); tag != "" {
				parts = append(parts, "标签："+tag)
			}
		}
		if dist := amapStr(m, "distance"); dist != "" {
			parts = append(parts, "距离："+dist+"米")
		}
		if loc := amapStr(m, "location"); loc != "" {
			parts = append(parts, "坐标："+loc)
		}
		lines = append(lines, strings.Join(parts, " | "))
	}
	if len(lines) == 0 {
		return ToolResult{Success: true, Content: "高德地图未找到相关地点。"}
	}
	return ToolResult{Success: true, Content: strings.Join(lines, "\n")}
}
