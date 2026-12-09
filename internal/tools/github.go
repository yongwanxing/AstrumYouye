package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"AstrumYouye/internal/config"
)

var (
	githubAPIBase   = "https://api.github.com"
	ghLoginRe       = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	ghRepoSlugRe    = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})/[A-Za-z0-9_.-]{1,100}$`)
	ghMDLinkRe      = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]+\)`)
	ghHTMLTagRe     = regexp.MustCompile(`<[^>]+>`)
	ghWhitespaceRe  = regexp.MustCompile(`\s+`)
)

const (
	ghAPITimeout    = 8 * time.Second
	ghCacheTTL      = 5 * time.Minute
	ghCacheMaxItems = 64
)

type ghCacheEntry struct {
	ts  time.Time
	res ToolResult
}

var (
	ghCacheMu sync.Mutex
	ghCache   = map[string]ghCacheEntry{}
)

func ghCacheGet(key string) (ToolResult, bool) {
	ghCacheMu.Lock()
	defer ghCacheMu.Unlock()
	ent, ok := ghCache[key]
	if !ok {
		return ToolResult{}, false
	}
	if time.Since(ent.ts) > ghCacheTTL {
		delete(ghCache, key)
		return ToolResult{}, false
	}
	return ent.res, true
}

func ghCacheSet(key string, res ToolResult) {
	ghCacheMu.Lock()
	defer ghCacheMu.Unlock()
	ghCache[key] = ghCacheEntry{ts: time.Now(), res: res}
	if len(ghCache) > ghCacheMaxItems {
		var oldestKey string
		var oldestTime time.Time
		for k, v := range ghCache {
			if oldestKey == "" || v.ts.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.ts
			}
		}
		delete(ghCache, oldestKey)
	}
}

type parsedGitHubQuery struct {
	Raw     string
	Repo    string
	Login   string
	Keyword string
}

// parseGitHubQuery 智能解析用户输入（完整 URL / .git / @login / owner/repo / 普通关键词）。
func parseGitHubQuery(raw string) parsedGitHubQuery {
	text := strings.TrimSpace(raw)
	if text == "" {
		return parsedGitHubQuery{}
	}
	low := strings.ToLower(text)
	if strings.Contains(low, "github.com/") {
		uStr := text
		if !strings.Contains(uStr, "://") {
			uStr = "https://" + uStr
		}
		if u, err := url.Parse(uStr); err == nil {
			var parts []string
			for _, seg := range strings.Split(strings.Trim(u.Path, "/"), "/") {
				if seg != "" {
					parts = append(parts, seg)
				}
			}
			if len(parts) >= 2 {
				repoCand := parts[0] + "/" + strings.TrimSuffix(parts[1], ".git")
				if ghRepoSlugRe.MatchString(repoCand) {
					return parsedGitHubQuery{Raw: text, Repo: repoCand, Login: parts[0], Keyword: repoCand}
				}
			}
			if len(parts) == 1 && ghLoginRe.MatchString(parts[0]) {
				return parsedGitHubQuery{Raw: text, Login: parts[0], Keyword: parts[0]}
			}
		}
	}

	cleaned := strings.Trim(strings.TrimPrefix(text, "@"), "/")
	cleaned = strings.TrimSuffix(cleaned, ".git")
	if ghRepoSlugRe.MatchString(cleaned) {
		owner := strings.SplitN(cleaned, "/", 2)[0]
		return parsedGitHubQuery{Raw: text, Repo: cleaned, Login: owner, Keyword: cleaned}
	}
	if ghLoginRe.MatchString(cleaned) {
		return parsedGitHubQuery{Raw: text, Login: cleaned, Keyword: cleaned}
	}
	return parsedGitHubQuery{Raw: text, Keyword: text}
}

func githubToken(cfg *config.Config) string {
	if cfg != nil && strings.TrimSpace(cfg.GitHubMonitor.GitHubToken) != "" {
		return strings.TrimSpace(cfg.GitHubMonitor.GitHubToken)
	}
	return strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
}

func ghAPIGet(ctx context.Context, cfg *config.Config, path string, query url.Values) (int, []byte, string) {
	base := strings.TrimRight(githubAPIBase, "/")
	fullURL := base + path
	if len(query) > 0 {
		fullURL += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return 0, nil, err.Error()
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "AstrumYouye")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if tok := githubToken(cfg); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := httpClientWithTimeout(ghAPITimeout).Do(req)
	if err != nil {
		return 0, nil, "GitHub API 网络异常或超时: " + err.Error()
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if resp.StatusCode == http.StatusOK {
		return 200, body, ""
	}
	if resp.StatusCode == http.StatusNotFound {
		return 404, body, "not_found"
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		if resp.StatusCode == http.StatusTooManyRequests || strings.Contains(strings.ToLower(string(body)), "rate limit") {
			return resp.StatusCode, body, "GitHub API 触发速率限制"
		}
		return resp.StatusCode, body, fmt.Sprintf("GitHub API 拒绝访问（HTTP %d）", resp.StatusCode)
	}
	return resp.StatusCode, body, fmt.Sprintf("GitHub API 返回 HTTP %d", resp.StatusCode)
}

type ghRepo struct {
	FullName    string   `json:"full_name"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Stars       int      `json:"stargazers_count"`
	Forks       int      `json:"forks_count"`
	OpenIssues  int      `json:"open_issues_count"`
	Language    string   `json:"language"`
	Archived    bool     `json:"archived"`
	PushedAt    string   `json:"pushed_at"`
	UpdatedAt   string   `json:"updated_at"`
	Topics      []string `json:"topics"`
	Homepage    string   `json:"homepage"`
	HTMLURL     string   `json:"html_url"`
	License     *struct {
		SPDXID string `json:"spdx_id"`
	} `json:"license"`
}

type ghAccount struct {
	Login       string `json:"login"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Bio         string `json:"bio"`
	Description string `json:"description"`
	PublicRepos int    `json:"public_repos"`
	Followers   int    `json:"followers"`
	Blog        string `json:"blog"`
	Location    string `json:"location"`
	HTMLURL     string `json:"html_url"`
}

func formatGHRepoLine(r ghRepo, idx int) string {
	name := r.FullName
	if name == "" {
		name = r.Name
	}
	lang := r.Language
	if lang == "" {
		lang = "未知语言"
	}
	updated := r.PushedAt
	if updated == "" {
		updated = r.UpdatedAt
	}
	if len(updated) > 10 {
		updated = updated[:10]
	}
	desc := strings.TrimSpace(ghWhitespaceRe.ReplaceAllString(r.Description, " "))
	if runes := []rune(desc); len(runes) > 110 {
		desc = string(runes[:110]) + "…"
	}
	head := fmt.Sprintf("%d. %s（★%d | %s", idx, name, r.Stars, lang)
	if updated != "" {
		head += " | 更新 " + updated
	}
	head += "）"
	lines := []string{head}
	if desc != "" {
		lines = append(lines, "   "+desc)
	}
	if len(r.Topics) > 0 {
		n := len(r.Topics)
		if n > 5 {
			n = 5
		}
		lines = append(lines, "   标签："+strings.Join(r.Topics[:n], ", "))
	}
	if r.HTMLURL != "" {
		lines = append(lines, "   "+r.HTMLURL)
	}
	return strings.Join(lines, "\n")
}

func formatSingleGHRepo(r ghRepo, latestTag, readmeSnippet string) string {
	name := r.FullName
	if name == "" {
		name = r.Name
	}
	desc := strings.TrimSpace(ghWhitespaceRe.ReplaceAllString(r.Description, " "))
	if desc == "" {
		desc = "（无简介）"
	}
	lang := r.Language
	if lang == "" {
		lang = "未知"
	}
	statLine := fmt.Sprintf("数据：★%d | Fork %d | Open Issues %d | 主语言：%s", r.Stars, r.Forks, r.OpenIssues, lang)
	if r.License != nil && r.License.SPDXID != "" && r.License.SPDXID != "NOASSERTION" {
		statLine += " | 协议：" + r.License.SPDXID
	}
	if latestTag != "" {
		statLine += " | 最新版本：" + latestTag
	}
	title := "GitHub 仓库：" + name
	if r.Archived {
		title += " [已归档]"
	}
	lines := []string{title, "简介：" + desc, statLine}
	updated := r.PushedAt
	if updated == "" {
		updated = r.UpdatedAt
	}
	if len(updated) > 10 {
		lines = append(lines, "最近更新："+updated[:10])
	}
	if len(r.Topics) > 0 {
		n := len(r.Topics)
		if n > 6 {
			n = 6
		}
		lines = append(lines, "标签："+strings.Join(r.Topics[:n], ", "))
	}
	if hp := strings.TrimSpace(r.Homepage); hp != "" {
		lines = append(lines, "主页："+hp)
	}
	if r.HTMLURL != "" {
		lines = append(lines, "链接："+r.HTMLURL)
	}
	if readmeSnippet != "" {
		lines = append(lines, "README 摘要："+readmeSnippet)
	}
	return strings.Join(lines, "\n")
}

func formatGHAccount(acc ghAccount, kind string, repos []ghRepo, limit int) string {
	title := "@" + acc.Login
	if acc.Name != "" && !strings.EqualFold(acc.Name, acc.Login) {
		title = fmt.Sprintf("%s（@%s）", acc.Name, acc.Login)
	}
	kindLabel := "用户"
	if kind == "org" {
		kindLabel = "组织"
	}
	stat := fmt.Sprintf("公开仓库：%d | 关注者：%d", acc.PublicRepos, acc.Followers)
	if loc := strings.TrimSpace(acc.Location); loc != "" {
		stat += " | 地区：" + loc
	}
	lines := []string{fmt.Sprintf("GitHub %s：%s", kindLabel, title), stat}
	bio := strings.TrimSpace(acc.Bio)
	if bio == "" {
		bio = strings.TrimSpace(acc.Description)
	}
	if bio != "" {
		bio = ghWhitespaceRe.ReplaceAllString(bio, " ")
		if runes := []rune(bio); len(runes) > 220 {
			bio = string(runes[:220]) + "…"
		}
		lines = append(lines, "简介："+bio)
	}
	if blog := strings.TrimSpace(acc.Blog); blog != "" {
		lines = append(lines, "主页："+blog)
	}
	u := acc.HTMLURL
	if u == "" {
		u = "https://github.com/" + acc.Login
	}
	lines = append(lines, "链接："+u)

	if len(repos) > 0 {
		sort.Slice(repos, func(i, j int) bool {
			if repos[i].Stars != repos[j].Stars {
				return repos[i].Stars > repos[j].Stars
			}
			return repos[i].PushedAt > repos[j].PushedAt
		})
		if len(repos) > limit {
			repos = repos[:limit]
		}
		lines = append(lines, fmt.Sprintf("代表性公开仓库（前 %d 个）：", len(repos)))
		for i, rp := range repos {
			lines = append(lines, formatGHRepoLine(rp, i+1))
		}
	}
	return strings.Join(lines, "\n")
}

func cleanReadmeExcerpt(b64 string) string {
	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(b64, "\n", ""))
	if err != nil || len(raw) == 0 {
		return ""
	}
	txt := string(raw)
	txt = ghHTMLTagRe.ReplaceAllString(txt, " ")
	txt = ghMDLinkRe.ReplaceAllString(txt, "$1")
	txt = strings.NewReplacer("#", "", "`", "", "*", "").Replace(txt)
	txt = strings.TrimSpace(ghWhitespaceRe.ReplaceAllString(txt, " "))
	if runes := []rune(txt); len(runes) > 280 {
		txt = string(runes[:280]) + "…"
	}
	return txt
}

func fallbackGitHubWebSearch(ctx context.Context, reg *Registry, tctx ToolContext, query string, limit int, reason string) ToolResult {
	log.Printf("[GitHubSearch] 降级网页搜索 query=%q reason=%s", query, reason)
	args1, _ := json.Marshal(map[string]any{"query": "site:github.com " + query, "limit": limit})
	res := reg.Execute(ctx, tctx, "search_web", string(args1))
	if !res.Success || strings.Contains(res.Content, "未找到") {
		args2, _ := json.Marshal(map[string]any{"query": "github " + query, "limit": limit})
		res = reg.Execute(ctx, tctx, "search_web", string(args2))
	}
	if res.Success {
		return ToolResult{
			Success: true,
			Content: fmt.Sprintf("GitHub API 未直接返回结果（%s），已自动降级网页搜索：\n%s", reason, res.Content),
		}
	}
	return ToolResult{
		Success: false,
		Error:   "github_search_failed",
		Content: fmt.Sprintf("GitHub API 失败（%s），且降级网页搜索也未找到「%s」相关内容。", reason, query),
	}
}

func registerGitHubSearchTool(reg *Registry, cfg *config.Config) {
	reg.Register(Spec{
		Name:        "github_search",
		Description: "智能搜索 GitHub 仓库、用户或组织：支持直接传 owner/repo 或链接查详情（含最新版本与 README 摘要）、查用户/组织代表仓库、按相关性/星标/更新搜索仓库；API 限流或超时时自动降级网页搜索。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query":       map[string]any{"type": "string", "description": "搜索关键词、owner/repo、用户名、组织名或 GitHub 链接"},
				"target_type": map[string]any{"type": "string", "enum": []string{"auto", "repo", "user", "org"}, "description": "目标类型，默认 auto 自动判断"},
				"sort":        map[string]any{"type": "string", "enum": []string{"best_match", "stars", "updated"}, "description": "搜索排序：默认 best_match 相关性优先（精准搜项目名更准），需要看热门时用 stars"},
				"language":    map[string]any{"type": "string", "description": "可选：按编程语言过滤，如 go、python、rust"},
				"limit":       map[string]any{"type": "integer", "description": "返回数量（1~10），默认 5"},
			},
			"required": []string{"query"},
		},
		Handler: func(ctx context.Context, tctx ToolContext, rawArgs string) ToolResult {
			var args struct {
				Query      string `json:"query"`
				TargetType string `json:"target_type"`
				Sort       string `json:"sort"`
				Language   string `json:"language"`
				Limit      int    `json:"limit"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			rawQ := strings.TrimSpace(args.Query)
			if rawQ == "" {
				return ToolResult{Success: false, Error: "missing_query", Content: "缺少 GitHub 搜索关键词或账号名"}
			}
			targetType := strings.ToLower(strings.TrimSpace(args.TargetType))
			if targetType != "repo" && targetType != "user" && targetType != "org" {
				targetType = "auto"
			}
			sortBy := strings.ToLower(strings.TrimSpace(args.Sort))
			if sortBy != "stars" && sortBy != "updated" {
				sortBy = "best_match"
			}
			langFilter := strings.TrimSpace(args.Language)
			limit := args.Limit
			if limit <= 0 || limit > 10 {
				limit = 5
			}

			cacheKey := fmt.Sprintf("%s|%s|%s|%s|%d", strings.ToLower(rawQ), targetType, sortBy, strings.ToLower(langFilter), limit)
			if cached, hit := ghCacheGet(cacheKey); hit {
				return cached
			}

			parsed := parseGitHubQuery(rawQ)
			var reasons []string

			// 1. 精确仓库直查：owner/repo（并发拉取仓库详情 + 最新 Release + README 摘要）
			if parsed.Repo != "" && (targetType == "auto" || targetType == "repo") {
				parts := strings.SplitN(parsed.Repo, "/", 2)
				owner, repoName := url.PathEscape(parts[0]), url.PathEscape(parts[1])
				var (
					repoStatus int
					repoBody   []byte
					repoErr    string
					latestTag  string
					readmeTxt  string
				)
				var wg sync.WaitGroup
				wg.Add(3)
				go func() {
					defer wg.Done()
					repoStatus, repoBody, repoErr = ghAPIGet(ctx, cfg, fmt.Sprintf("/repos/%s/%s", owner, repoName), nil)
				}()
				go func() {
					defer wg.Done()
					st, b, _ := ghAPIGet(ctx, cfg, fmt.Sprintf("/repos/%s/%s/releases/latest", owner, repoName), nil)
					if st == 200 {
						var rel struct {
							TagName string `json:"tag_name"`
						}
						if json.Unmarshal(b, &rel) == nil {
							latestTag = strings.TrimSpace(rel.TagName)
						}
					}
				}()
				go func() {
					defer wg.Done()
					st, b, _ := ghAPIGet(ctx, cfg, fmt.Sprintf("/repos/%s/%s/readme", owner, repoName), nil)
					if st == 200 {
						var rm struct {
							Content string `json:"content"`
						}
						if json.Unmarshal(b, &rm) == nil {
							readmeTxt = cleanReadmeExcerpt(rm.Content)
						}
					}
				}()
				wg.Wait()

				if repoStatus == 200 {
					var repo ghRepo
					if json.Unmarshal(repoBody, &repo) == nil && repo.FullName != "" {
						res := ToolResult{Success: true, Content: formatSingleGHRepo(repo, latestTag, readmeTxt)}
						ghCacheSet(cacheKey, res)
						return res
					}
				}
				if repoErr != "" && repoStatus != 404 {
					return fallbackGitHubWebSearch(ctx, reg, tctx, rawQ, limit, repoErr)
				}
				if repoStatus == 404 {
					reasons = append(reasons, "仓库不存在或为私有")
				}
			}

			// 2. 精确用户 / 组织直查：并发请求 /users/{login} 与 /orgs/{login}
			if parsed.Login != "" && parsed.Repo == "" && (targetType == "auto" || targetType == "user" || targetType == "org") {
				enc := url.PathEscape(parsed.Login)
				var (
					uSt, oSt   int
					uBody, oB  []byte
					uErr, oErr string
				)
				var wg sync.WaitGroup
				if targetType == "auto" || targetType == "user" {
					wg.Add(1)
					go func() {
						defer wg.Done()
						uSt, uBody, uErr = ghAPIGet(ctx, cfg, "/users/"+enc, nil)
					}()
				}
				if targetType == "auto" || targetType == "org" {
					wg.Add(1)
					go func() {
						defer wg.Done()
						oSt, oB, oErr = ghAPIGet(ctx, cfg, "/orgs/"+enc, nil)
					}()
				}
				wg.Wait()

				var matchedKind string
				var matchedAcc ghAccount
				if oSt == 200 && json.Unmarshal(oB, &matchedAcc) == nil && matchedAcc.Login != "" {
					matchedKind = "org"
				} else if uSt == 200 && json.Unmarshal(uBody, &matchedAcc) == nil && matchedAcc.Login != "" {
					if strings.EqualFold(matchedAcc.Type, "Organization") {
						matchedKind = "org"
					} else {
						matchedKind = "user"
					}
				}
				if matchedKind != "" {
					rPath := "/users/" + enc + "/repos"
					if matchedKind == "org" {
						rPath = "/orgs/" + enc + "/repos"
					}
					q := url.Values{"sort": {"updated"}, "per_page": {fmt.Sprintf("%d", max(limit, 10))}}
					rSt, rBody, _ := ghAPIGet(ctx, cfg, rPath, q)
					var repos []ghRepo
					if rSt == 200 {
						_ = json.Unmarshal(rBody, &repos)
					}
					res := ToolResult{Success: true, Content: formatGHAccount(matchedAcc, matchedKind, repos, limit)}
					ghCacheSet(cacheKey, res)
					return res
				}
				if oErr != "" && oSt != 404 {
					return fallbackGitHubWebSearch(ctx, reg, tctx, rawQ, limit, oErr)
				}
				if uErr != "" && uSt != 404 {
					return fallbackGitHubWebSearch(ctx, reg, tctx, rawQ, limit, uErr)
				}
				reasons = append(reasons, fmt.Sprintf("未找到名为 %s 的用户或组织", parsed.Login))
			}

			// 3. 仓库关键词搜索（相关性优先，支持 language 过滤与 stars/updated 排序）
			searchQ := parsed.Keyword
			if langFilter != "" && !strings.Contains(strings.ToLower(searchQ), "language:") {
				searchQ += " language:" + langFilter
			}
			qVals := url.Values{
				"q":        {searchQ},
				"per_page": {fmt.Sprintf("%d", limit)},
			}
			if sortBy == "stars" || sortBy == "updated" {
				qVals.Set("sort", sortBy)
				qVals.Set("order", "desc")
			}
			sSt, sBody, sErr := ghAPIGet(ctx, cfg, "/search/repositories", qVals)
			if sSt == 200 {
				var parsedSearch struct {
					TotalCount int      `json:"total_count"`
					Items      []ghRepo `json:"items"`
				}
				if json.Unmarshal(sBody, &parsedSearch) == nil && len(parsedSearch.Items) > 0 {
					items := parsedSearch.Items
					if len(items) > limit {
						items = items[:limit]
					}
					lines := []string{fmt.Sprintf("GitHub 搜索「%s」共命中约 %d 个仓库（展示前 %d 个）：", rawQ, parsedSearch.TotalCount, len(items))}
					for i, rp := range items {
						lines = append(lines, formatGHRepoLine(rp, i+1))
					}
					res := ToolResult{Success: true, Content: strings.Join(lines, "\n")}
					ghCacheSet(cacheKey, res)
					return res
				}
				reasons = append(reasons, "GitHub API 搜索无结果")
			} else if sErr != "" {
				reasons = append(reasons, sErr)
			}

			// 4. 兜底降级网页搜索
			reason := strings.Join(reasons, "；")
			if reason == "" {
				reason = "未找到结果"
			}
			return fallbackGitHubWebSearch(ctx, reg, tctx, rawQ, limit, reason)
		},
	})
}
