package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/embed"
	"AstrumYouye/internal/gateway"
	"AstrumYouye/internal/memory"
)

func TestSSRFAndHTMLTextExtraction(t *testing.T) {
	blocked := []string{
		"http://127.0.0.1:8777/api/overview",
		"http://localhost:8317/v1",
		"http://192.168.1.1/admin",
		"file:///etc/passwd",
	}
	for _, u := range blocked {
		if err := ValidatePublicURL(u); err == nil {
			t.Fatalf("expected SSRF block for %s", u)
		}
	}

	rawHTML := `<html><head><title>幽夜测试页</title><style>body{color:red}</style></head><body><script>alert(1)</script><p>Hello <b>Go</b> 世界!</p></body></html>`
	title, body := ExtractReadableText(rawHTML, 200)
	if title != "幽夜测试页" || !strings.Contains(body, "Hello Go 世界!") || strings.Contains(body, "alert") {
		t.Fatalf("unexpected extraction: title=%q body=%q", title, body)
	}
}

func TestSafeFilePathMasterBashAndProfileTool(t *testing.T) {
	root := t.TempDir()
	outImg := filepath.Join(root, "output", "art.png")
	_ = os.MkdirAll(filepath.Dir(outImg), 0o755)
	_ = os.WriteFile(outImg, []byte("png"), 0o644)
	secret := filepath.Join(root, "configs", "config.yaml")
	_ = os.MkdirAll(filepath.Dir(secret), 0o755)
	_ = os.WriteFile(secret, []byte("secret"), 0o644)

	if _, err := resolveSafeProjectFile(root, "output/art.png"); err != nil {
		t.Fatalf("expected output/art.png allowed, err=%v", err)
	}
	if _, err := resolveSafeProjectFile(root, "configs/config.yaml"); err == nil {
		t.Fatalf("expected configs/config.yaml blocked")
	}
	if _, err := resolveSafeProjectFile(root, "../../etc/passwd"); err == nil {
		t.Fatalf("expected path traversal blocked")
	}

	st, err := memory.Open(filepath.Join(root, "youye.db"), embed.NewHashedNgramEmbedder(64))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := NewRegistry()
	RegisterActionTools(reg, ActionDeps{
		Config:      config.Default(),
		Memory:      st,
		ProjectRoot: root,
		NoNapCat:    true,
	})

	// 非主人调用 run_bash 被拦截
	res := reg.Execute(context.Background(), ToolContext{ChatID: "1057020972", Mode: "group", IsMaster: false}, "run_bash", `{"command":"echo hi"}`)
	if res.Success || res.Error != "forbidden" {
		t.Fatalf("expected forbidden for non-master run_bash, got %+v", res)
	}
	// 纯沙盒模式即使主人也被拦截
	res2 := reg.Execute(context.Background(), ToolContext{ChatID: "webui_sandbox", Mode: "master_private", IsMaster: true}, "run_bash", `{"command":"echo hi"}`)
	if res2.Success || res2.Error != "sandbox_blocked" {
		t.Fatalf("expected sandbox_blocked for noNapCat run_bash, got %+v", res2)
	}

	// 记忆群友画像落库验证
	res3 := reg.Execute(context.Background(), ToolContext{ChatID: "1057020972", Mode: "group", IsMaster: true}, "remember_user_profile", `{"user_id":"12345","name":"小测试","preference":"爱喝芋泥波波","birthday":"05-30"}`)
	if !res3.Success {
		t.Fatalf("remember_user_profile failed: %+v", res3)
	}
	profTxt := st.FormatProfilesForSpeakers("1057020972", []string{"12345"}, 5)
	if !strings.Contains(profTxt, "芋泥波波") || !strings.Contains(profTxt, "05-30") {
		t.Fatalf("expected saved profile text, got %q", profTxt)
	}

	// 工具内部 panic 安全捕获不崩溃
	reg.Register(Spec{
		Name: "boom",
		Handler: func(_ context.Context, _ ToolContext, _ string) ToolResult {
			panic("simulated tool panic")
		},
	})
	res4 := reg.Execute(context.Background(), ToolContext{}, "boom", `{}`)
	if res4.Success || !strings.Contains(res4.Error, "panic") {
		t.Fatalf("expected recovered panic ToolResult, got %+v", res4)
	}
}

func TestUapisWeatherForcedPersonaImageEditAndQZoneHelpers(t *testing.T) {
	// 1. uapis.cn 天气格式化
	wRes := formatUapisWeather("吉林", map[string]any{
		"province":       "吉林省",
		"city":           "吉林市",
		"district":       "船营区",
		"weather":        "小雪",
		"temperature":    -8,
		"wind_direction": "西北风",
		"wind_power":     "3级",
		"humidity":       62,
		"report_time":    "5分钟前发布",
	})
	if !wRes.Success || !strings.Contains(wRes.Content, "吉林市") || !strings.Contains(wRes.Content, "-8℃") || !strings.Contains(wRes.Content, "小雪") {
		t.Fatalf("unexpected uapis weather result: %+v", wRes)
	}

	// 2. 幽夜自设强制参考图：确认发送 multipart /images/edits 且纠偏白发蓝瞳 -> 黑发红瞳
	root := t.TempDir()
	refFile := filepath.Join(root, "assets", "youye", "1.jpg")
	_ = os.MkdirAll(filepath.Dir(refFile), 0o755)
	_ = os.WriteFile(refFile, []byte("\xff\xd8\xff\xe0fake-jpeg"), 0o644)

	hitEdits := false
	gotMultipartFile := false
	gotPrompt := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/images/edits") {
			hitEdits = true
			if err := r.ParseMultipartForm(10 << 20); err == nil {
				gotPrompt = r.FormValue("prompt")
				if fhs := r.MultipartForm.File["image"]; len(fhs) > 0 {
					gotMultipartFile = true
				}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"b64_json": base64.StdEncoding.EncodeToString([]byte("generated-png-bytes"))},
			},
		})
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.API.ImageGenURL = srv.URL
	cfg.API.ImageGenAPIKey = "sk-test"
	cfg.Model.ImageGen = "gpt-image-2.6-sunburst"

	reg := NewRegistry()
	RegisterActionTools(reg, ActionDeps{
		Config:      cfg,
		ImageStore:  NewImageIndexStore(root),
		ProjectRoot: root,
		NoNapCat:    true,
	})
	gRes := reg.Execute(context.Background(), ToolContext{ChatID: "webui_sandbox", Mode: "master_private", IsMaster: true},
		"generate_image", `{"prompt":"画一张白发蓝瞳的幽夜在雪地里"}`)
	if !gRes.Success || !hitEdits || !gotMultipartFile {
		t.Fatalf("expected forced persona /images/edits multipart upload, res=%+v hitEdits=%v gotFile=%v", gRes, hitEdits, gotMultipartFile)
	}
	if !strings.Contains(gotPrompt, "黑发") || !strings.Contains(gotPrompt, "红瞳") || !strings.Contains(gotPrompt, "严格参考附图") {
		t.Fatalf("expected persona prompt anchor & conflict correction, got %q", gotPrompt)
	}

	// 3. QZone g_tk & JSONP 解析 + 12306 日期规整
	if gtk := computeQZoneGTK("test_p_skey"); gtk <= 0 {
		t.Fatalf("invalid g_tk: %d", gtk)
	}
	if j := parseQZoneJSONP(`frameElement.callback({"code":0,"tid":"abc123"});`); j == nil || j["tid"] != "abc123" {
		t.Fatalf("unexpected qzone jsonp parse: %+v", j)
	}
	if d := normalizeTrainDate("2026年12月08日"); d != "2026-12-08" {
		t.Fatalf("unexpected normalized train date: %q", d)
	}
}

func TestGitHubSearchFourTiersAndFallback(t *testing.T) {
	// 1. 查询解析器
	p1 := parseGitHubQuery("https://github.com/torvalds/linux.git")
	if p1.Repo != "torvalds/linux" || p1.Login != "torvalds" {
		t.Fatalf("unexpected repo parse: %+v", p1)
	}
	p2 := parseGitHubQuery("@AstrumBot")
	if p2.Login != "AstrumBot" || p2.Repo != "" {
		t.Fatalf("unexpected login parse: %+v", p2)
	}

	// 2. Mock GitHub API：精确仓库（含 Release + README）、组织账号、关键词搜索、限流降级
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/astrum":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"full_name": "owner/astrum", "description": "纯 Go QQ 机器人",
				"stargazers_count": 520, "forks_count": 42, "open_issues_count": 3,
				"language": "Go", "pushed_at": "2026-12-09T10:00:00Z",
				"topics": []string{"qq-bot", "golang"}, "html_url": "https://github.com/owner/astrum",
				"license": map[string]any{"spdx_id": "MIT"},
			})
		case "/repos/owner/astrum/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v2.1.0"})
		case "/repos/owner/astrum/readme":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"content": base64.StdEncoding.EncodeToString([]byte("# AstrumYouye\n低内存高并发纯 Go 架构。")),
			})
		case "/orgs/myorg":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"login": "myorg", "name": "My Org", "public_repos": 12, "followers": 88,
				"description": "开源组织", "html_url": "https://github.com/myorg",
			})
		case "/orgs/myorg/repos":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"full_name": "myorg/core", "stargazers_count": 300, "language": "Go", "description": "核心库", "html_url": "https://github.com/myorg/core"},
			})
		case "/search/repositories":
			if strings.Contains(r.URL.Query().Get("q"), "ratelimit") {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total_count": 1,
				"items": []map[string]any{
					{"full_name": "demo/bge-go", "stargazers_count": 99, "language": "Go", "description": "中文向量", "html_url": "https://github.com/demo/bge-go"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	oldBase := githubAPIBase
	githubAPIBase = srv.URL
	defer func() { githubAPIBase = oldBase }()
	ghCacheMu.Lock()
	ghCache = map[string]ghCacheEntry{}
	ghCacheMu.Unlock()

	reg := NewRegistry()
	cfg := config.Default()
	registerGitHubSearchTool(reg, cfg)
	// 注册模拟 search_web 用于验证 429 自动降级
	reg.Register(Spec{
		Name: "search_web",
		Handler: func(_ context.Context, _ ToolContext, rawArgs string) ToolResult {
			return ToolResult{Success: true, Content: "网页降级命中: " + rawArgs}
		},
	})

	// Tier 1: 精确仓库 + Release + README
	r1 := reg.Execute(context.Background(), ToolContext{}, "github_search", `{"query":"https://github.com/owner/astrum"}`)
	if !r1.Success || !strings.Contains(r1.Content, "v2.1.0") || !strings.Contains(r1.Content, "低内存高并发") {
		t.Fatalf("tier 1 repo lookup failed: %+v", r1)
	}
	// Tier 2: 组织账号 + 代表仓库
	r2 := reg.Execute(context.Background(), ToolContext{}, "github_search", `{"query":"myorg"}`)
	if !r2.Success || !strings.Contains(r2.Content, "GitHub 组织") || !strings.Contains(r2.Content, "myorg/core") {
		t.Fatalf("tier 2 org lookup failed: %+v", r2)
	}
	// Tier 3: 关键词 + 语言过滤
	r3 := reg.Execute(context.Background(), ToolContext{}, "github_search", `{"query":"中文 向量","language":"go"}`)
	if !r3.Success || !strings.Contains(r3.Content, "demo/bge-go") {
		t.Fatalf("tier 3 keyword search failed: %+v", r3)
	}
	// Tier 4: 429 限流无缝降级网页搜索
	r4 := reg.Execute(context.Background(), ToolContext{}, "github_search", `{"query":"ratelimit test"}`)
	if !r4.Success || !strings.Contains(r4.Content, "已自动降级网页搜索") || !strings.Contains(r4.Content, "site:github.com") {
		t.Fatalf("tier 4 rate-limit fallback failed: %+v", r4)
	}
}

func TestGroupMemberMatchingAndAtGuards(t *testing.T) {
	members := []gateway.GroupMember{
		{UserID: 2364852749, Nickname: "遇健", Card: "封心不再爱907-遇健(已死)", Role: "owner"},
		{UserID: 10001, Nickname: "yuzi", Card: "yuzi（柚子）", Role: "admin"},
		{UserID: 10002, Nickname: "eganchiyu", Card: "eganchiyu", Role: "member"},
		{UserID: 3828104223, Nickname: "幽夜", Card: "幽夜", Role: "member"},
	}
	profiles := []memory.UserProfile{
		{UserID: "10002", PrimaryName: "池宇健", Aliases: []string{"小池", "池哥"}},
	}

	// 1. 主人代称命中
	m1 := MatchGroupMembers(members, profiles, "主人", 2364852749, "封心不再爱907-遇健(已死)", 3828104223)
	if len(m1) == 0 || m1[0].Member.UserID != 2364852749 {
		t.Fatalf("expected master match, got %+v", m1)
	}
	// 2. 群名片关键词命中
	m2 := MatchGroupMembers(members, profiles, "柚子", 2364852749, "", 3828104223)
	if len(m2) == 0 || m2[0].Member.UserID != 10001 {
		t.Fatalf("expected card match for 柚子, got %+v", m2)
	}
	// 3. SQLite 长期画像外号命中
	m3 := MatchGroupMembers(members, profiles, "池哥", 2364852749, "", 3828104223)
	if len(m3) == 0 || m3[0].Member.UserID != 10002 {
		t.Fatalf("expected profile alias match for 池哥, got %+v", m3)
	}
	// 4. 禁止艾特全体成员
	reg := NewRegistry()
	registerGroupMemberTools(reg, ActionDeps{Config: config.Default(), NoNapCat: true})
	resAll := reg.Execute(context.Background(), ToolContext{ChatID: "1057020972", Mode: "group"}, "at_group_member", `{"target":"全体成员","message":"开会"}`)
	if resAll.Success || resAll.Error != "forbidden_at_all" {
		t.Fatalf("expected at-all rejection, got %+v", resAll)
	}
	// 5. 超过 3 人拦截防刷屏
	resMany := reg.Execute(context.Background(), ToolContext{ChatID: "1057020972", Mode: "group"}, "at_group_member", `{"target":"a,b,c,d"}`)
	if resMany.Success || resMany.Error != "too_many_targets" {
		t.Fatalf("expected too-many-targets rejection, got %+v", resMany)
	}
}

func TestMusicCleanFilenameAndGarbageFilter(t *testing.T) {
	if !looksLikeKGGarbageName("36CDE66993D610F5C3A6EC4E812FE57D - 140440590051072.wa") {
		t.Fatalf("expected kg cdn hex garbage name to be detected")
	}
	if looksLikeKGGarbageName("跌落尘埃 - 王子健") {
		t.Fatalf("valid song title should not be marked garbage")
	}
	cached := kgSongInfo{Name: "跌落尘埃", Singer: "王子健"}
	title := pickCleanSongTitle(context.Background(), "", cached, "36CDE66993D610F5C3A6EC4E812FE57D - 140440590051072.wa", "e126c889")
	if title != "跌落尘埃 - 王子健" {
		t.Fatalf("expected clean title '跌落尘埃 - 王子健', got %q", title)
	}
	fn := makeSafeFilename(title, "kg_fallback", "flac")
	if fn != "跌落尘埃 - 王子健.flac" {
		t.Fatalf("expected '跌落尘埃 - 王子健.flac', got %q", fn)
	}
	fnWa := makeSafeFilename("测试歌名.wa", "kg_fallback", "flac")
	if fnWa != "测试歌名.flac" {
		t.Fatalf("expected stripped .wa suffix, got %q", fnWa)
	}
}
