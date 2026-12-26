package tools

import (
	"archive/zip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"AstrumYouye/internal/config"
	chatctx "AstrumYouye/internal/context"
	"AstrumYouye/internal/embed"
	"AstrumYouye/internal/gateway"
	"AstrumYouye/internal/llm"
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
	// 主人在混批群聊里调用 run_bash 不再被混批误杀（在 NoNapCat 沙盒下走到 sandbox_blocked 而非 mixed_batch_forbidden）
	resMix := reg.Execute(context.Background(), ToolContext{ChatID: "1057020972", Mode: "group", IsMaster: true, BatchHasNonMaster: true}, "run_bash", `{"command":"echo hi"}`)
	if resMix.Success || resMix.Error != "sandbox_blocked" {
		t.Fatalf("expected sandbox_blocked (not mixed_batch_forbidden) for master mixed batch run_bash, got %+v", resMix)
	}

	// remember_user_profile 拒绝跨出项目白名单读取 configs/config.yaml
	_ = os.MkdirAll(filepath.Join(root, "configs"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "configs", "config.yaml"), []byte("secret: abc"), 0o600)
	resLeak := reg.Execute(context.Background(), ToolContext{ChatID: "1057020972", Mode: "group", IsMaster: true}, "remember_user_profile", `{"user_id":"12345","persona_image":"configs/config.yaml"}`)
	if !resLeak.Success || !strings.Contains(resLeak.Content, "安全拦截") {
		t.Fatalf("expected persona_image path traversal blocked, got %+v", resLeak)
	}
	profsAfter := st.FormatProfilesForSpeakers("1057020972", []string{"12345"}, 5)
	if strings.Contains(profsAfter, "data/user_personas") {
		t.Fatalf("config.yaml must not be copied into user_personas")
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
	// 4. 回归测试：10 位 QQ 号经 JSON float64 解析绝不能变成科学计数法 1.23456789e+09
	if got := formatAnyIDString(float64(1234567890)); got != "1234567890" {
		t.Fatalf("expected plain decimal QQ 1234567890, got %q", got)
	}
	if ck := ensureQZoneCookieUin("p_skey=abc; skey=def", "1234567890"); !strings.Contains(ck, "p_uin=o1234567890") || !strings.Contains(ck, "uin=o1234567890") {
		t.Fatalf("expected uin/p_uin appended to cookie, got %q", ck)
	}
	// 5. QZone 好友动态解析（含 \x 转义、图片提取、过滤 appid=6600 广告）
	rawFeeds := `header{ver:1,appid:'6600',opuin:999,key:'ad1',nickname:'广告',html:'<div class="f-info">买买买</div>'}{ver:1,appid:'311',opuin:2345678901,key:'tid_abc123',nickname:'测试好友',remark:'好友备注',feedstime:'10:05',html:'<div class="f-info">今天天气\x3cb\x3e真好\x3c/b\x3e</div><img data-originurl="https://photogz.photo.store.qq.com/pic/abcdef1234567890.jpg"/>'}`
	feeds := ParseQZoneFriendFeedsRaw(rawFeeds)
	if len(feeds) != 1 || feeds[0].OpUin != "2345678901" || feeds[0].Key != "tid_abc123" || feeds[0].Content != "今天天气真好" || len(feeds[0].ImageURLs) != 1 {
		t.Fatalf("unexpected parsed qzone friend feeds: %+v", feeds)
	}
	if p := parseQZoneJSONPExtended(`_preloadCallback({"code":0,"msglist":[]});`); p == nil || int(p["code"].(float64)) != 0 {
		t.Fatalf("failed to parse _preloadCallback jsonp: %+v", p)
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

func TestMasterPrivateGroupMemorySecurityAndAccess(t *testing.T) {
	cfg := config.Default()
	cfg.Target.QQ = 2364852749
	cfg.Target.Groups = []int64{1057020972, 958146797}

	dbPath := filepath.Join(t.TempDir(), "youye.db")
	st, err := memory.Open(dbPath, embed.NewHashedNgramEmbedder(256))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	_ = st.UpsertDiary(memory.DiaryRecord{
		ID: "d_1057", Scope: "group:1057020972",
		Content: "昨晚池宇健告诉 Yuki 可以用 Markdown 做漂亮的手账卡片", SummaryTime: "2026-12-09 22:30",
	})
	_ = st.AppendHistory("1057020972", chatctx.HistoryEntry{
		Role:    "user",
		Content: `<message speaker="池宇健" user_id="2624538603" master="0" msg_id="1">哦对了，你是可以用markdown的，yuki</message>`,
		Time:    "2026-12-09 22:08",
	})

	reg := NewRegistry()
	registerMasterMemoryTool(reg, ActionDeps{Config: cfg, Memory: st})

	// 1. 群聊下即使主人本人发言也必须隐藏并物理拒绝
	groupTC := ToolContext{ChatID: "1057020972", Mode: "group", IsMaster: true, UserID: 2364852749}
	if len(reg.OpenAISchemasFor(groupTC)) != 0 {
		t.Fatalf("inspect_group_memory must be hidden in group mode")
	}
	if res := reg.Execute(context.Background(), groupTC, "inspect_group_memory", `{"action":"list_groups"}`); res.Success || res.Error != "forbidden_master_private_only" {
		t.Fatalf("group call must be blocked, got %+v", res)
	}

	// 2. 非主人私聊必须隐藏并拒绝
	strangerTC := ToolContext{ChatID: "999999", Mode: "private", IsMaster: false, UserID: 999999}
	if len(reg.OpenAISchemasFor(strangerTC)) != 0 {
		t.Fatalf("inspect_group_memory must be hidden in stranger private mode")
	}
	if res := reg.Execute(context.Background(), strangerTC, "inspect_group_memory", `{"action":"diaries","group_id":"all"}`); res.Success || res.Error != "forbidden_master_private_only" {
		t.Fatalf("stranger private call must be blocked, got %+v", res)
	}

	// 3. 伪造 master_private 但 UserID 不匹配主人 QQ 必须拒绝
	spoofTC := ToolContext{ChatID: "999999", Mode: "master_private", IsMaster: true, UserID: 888888}
	if res := reg.Execute(context.Background(), spoofTC, "inspect_group_memory", `{"action":"diaries"}`); res.Success || res.Error != "forbidden_master_private_only" {
		t.Fatalf("spoofed user_id must be blocked, got %+v", res)
	}

	// 4. 仅真实主人私聊可见且可查询列表、日记和清洗后的群聊记录
	masterTC := ToolContext{ChatID: "2364852749", Mode: "master_private", IsMaster: true, UserID: 2364852749}
	if len(reg.OpenAISchemasFor(masterTC)) != 1 {
		t.Fatalf("expected inspect_group_memory visible in master_private")
	}
	rList := reg.Execute(context.Background(), masterTC, "inspect_group_memory", `{"action":"list_groups"}`)
	if !rList.Success || !strings.Contains(rList.Content, "1057020972") {
		t.Fatalf("list_groups failed: %+v", rList)
	}
	rDiary := reg.Execute(context.Background(), masterTC, "inspect_group_memory", `{"action":"diaries","group_id":"1057020972","query":"手账卡片"}`)
	if !rDiary.Success || !strings.Contains(rDiary.Content, "Markdown") {
		t.Fatalf("diaries lookup failed: %+v", rDiary)
	}
	rHist := reg.Execute(context.Background(), masterTC, "inspect_group_memory", `{"action":"history","group_id":"1057020972"}`)
	if !rHist.Success || !strings.Contains(rHist.Content, "池宇健：哦对了，你是可以用markdown的，yuki") {
		t.Fatalf("history lookup failed: %+v", rHist)
	}
}

func TestMarkdownCardRendererAndTrim(t *testing.T) {
	md := "# 今日总结\n\n> 幽夜的手账时间\n\n- [x] 修复小女仆\n- **重点**与`代码`还有<script>alert(1)</script>\n\n| 项目 | 状态 |\n| --- | --- |\n| 内存 | 极低 |\n\n```go\nfmt.Println(\"hello\")\n```"
	htmlDoc := BuildMarkdownCardHTML("幽夜日报", "测试", md, "gothic", "幽夜")
	for _, want := range []string{"<h1>今日总结</h1>", "<blockquote>", "<strong>重点</strong>", "<code>代码</code>", "&lt;script&gt;", "<table>", `<div class="code-lang">go</div>`, "Noto Color Emoji"} {
		if !strings.Contains(htmlDoc, want) {
			t.Fatalf("expected rendered HTML to contain %q", want)
		}
	}
	if strings.Contains(htmlDoc, "<script>alert") {
		t.Fatalf("raw script tag was not escaped")
	}

	// 测试底部纯色空白裁切逻辑
	tmpPNG := filepath.Join(t.TempDir(), "test_card.png")
	img := image.NewNRGBA(image.Rect(0, 0, 200, 600))
	bg := color.NRGBA{R: 18, G: 12, B: 17, A: 255}
	fg := color.NRGBA{R: 255, G: 158, B: 196, A: 255}
	for y := 0; y < 600; y++ {
		for x := 0; x < 200; x++ {
			if y >= 20 && y < 240 && x >= 20 && x < 180 {
				img.Set(x, y, fg)
			} else {
				img.Set(x, y, bg)
			}
		}
	}
	f, _ := os.Create(tmpPNG)
	_ = png.Encode(f, img)
	_ = f.Close()

	if err := trimBottomUniformBackground(tmpPNG, 30); err != nil {
		t.Fatalf("trim failed: %v", err)
	}
	f2, _ := os.Open(tmpPNG)
	trimmed, _ := png.Decode(f2)
	_ = f2.Close()
	if h := trimmed.Bounds().Dy(); h < 260 || h > 280 {
		t.Fatalf("expected trimmed height around 270, got %d", h)
	}

	// 测试手账附带合并转发节点拆分（原文 + 独立纯代码节点）
	nodes := buildCardForwardNodes(3828104223, "幽夜", "幽夜日报", md)
	if len(nodes) != 2 {
		t.Fatalf("expected 2 forward nodes (text + go code block), got %d", len(nodes))
	}
	if !strings.Contains(nodes[0].Text, "【幽夜日报】") || !strings.Contains(nodes[1].Nickname, "代码片段#1 (go)") || strings.TrimSpace(nodes[1].Text) != `fmt.Println("hello")` {
		t.Fatalf("unexpected forward nodes: %+v", nodes)
	}
}

func TestImageIndexRegisterFileAndIsolation(t *testing.T) {
	root := t.TempDir()
	store := NewImageIndexStore(root)

	outDir := filepath.Join(root, "output")
	_ = os.MkdirAll(outDir, 0o755)
	p1 := filepath.Join(outDir, "gen1.png")
	_ = os.WriteFile(p1, []byte("fake-png-bytes"), 0o644)

	tag1 := store.RegisterFile("G_A", p1, "画图生成")
	if tag1 != "[img:001]" {
		t.Fatalf("expected [img:001], got %q", tag1)
	}
	if resolved := store.Resolve("G_A", "[img:001]"); resolved != p1 {
		t.Fatalf("expected resolve to %q, got %q", p1, resolved)
	}
	// 严格按会话隔离：隔壁群不能解析 G_A 的短索引
	if leak := store.Resolve("G_B", "[img:001]"); leak != "" {
		t.Fatalf("expected cross-chat isolation, got %q", leak)
	}
	recent := store.ListRecent("G_A", 5)
	if len(recent) != 1 || recent[0].Tag != "[img:001]" || recent[0].Source != "画图生成" {
		t.Fatalf("unexpected ListRecent: %+v", recent)
	}
}

func TestRunLoopHooksSamplingToolThoughtSkipMidTurnAndForceRetry(t *testing.T) {
	if !PromisesDrawing("这就给你画一张可爱的猫猫图！") || PromisesDrawing("人家才不画呢") {
		t.Fatalf("PromisesDrawing regex mismatch")
	}

	// 1. 验证采样参数注入 + 阶段性台词实时派发 + generate_image 轮次跳过中途合并
	var gotTemp, gotTopP float64
	round := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if v, ok := body["temperature"].(float64); ok && round == 0 {
			gotTemp = v
		}
		if v, ok := body["top_p"].(float64); ok && round == 0 {
			gotTopP = v
		}
		round++
		w.Header().Set("Content-Type", "application/json")
		if round == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role":    "assistant",
						"content": "画板开工啦，等我一下下哦～",
						"tool_calls": []map[string]any{{
							"id":   "call_draw_1",
							"type": "function",
							"function": map[string]any{
								"name":      "generate_image",
								"arguments": `{"prompt":"cat"}`,
							},
						}},
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": "画好啦，主人快看看！(✧ω✧)"},
			}},
		})
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.API.LLMBaseURL = srv.URL
	cfg.API.LLMAPIKey = "sk-test"
	cfg.Model.LLM = "deepseek-chat"
	client := llm.NewClient(cfg)

	reg := NewRegistry()
	reg.Register(Spec{
		Name: "generate_image",
		Handler: func(_ context.Context, _ ToolContext, _ string) ToolResult {
			return ToolResult{Success: true, Content: "图片已生成"}
		},
	})

	midTurnCalled := false
	var sentThought string
	res, usedTools, err := RunLoopWithHooks(
		context.Background(), client, reg,
		ToolContext{ChatID: "G_TEST", Mode: "group"},
		[]llm.ChatMessage{{Role: "user", Content: "画一张图"}},
		4, nil,
		LoopHooks{
			ForceReply: true,
			OnMidTurnDrain: func() string {
				midTurnCalled = true
				return "别人插嘴聊别的事"
			},
			OnToolThought: func(toSend, _ string) {
				sentThought = toSend
			},
		},
	)
	if err != nil || !usedTools || res == nil {
		t.Fatalf("unexpected RunLoopWithHooks result: res=%+v used=%v err=%v", res, usedTools, err)
	}
	if gotTemp != 0.9 || gotTopP != 0.8 {
		t.Fatalf("expected temperature=0.9 top_p=0.8, got temp=%v top_p=%v", gotTemp, gotTopP)
	}
	if sentThought != "画板开工啦，等我一下下哦～" {
		t.Fatalf("expected real-time tool thought sent, got %q", sentThought)
	}
	if midTurnCalled {
		t.Fatalf("expected generate_image round to skip mid-turn drain to avoid topic derail")
	}

	// 2. 验证强呼收到 [SKIP] 时自动重试并返回正面回答
	skipCalls := 0
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		skipCalls++
		w.Header().Set("Content-Type", "application/json")
		ans := "[SKIP]"
		if skipCalls >= 2 {
			ans = "在呢在呢，主人叫人家干嘛呀 (✧ω✧)"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": ans},
			}},
		})
	}))
	defer srv2.Close()

	cfg2 := config.Default()
	cfg2.API.LLMBaseURL = srv2.URL
	cfg2.API.LLMAPIKey = "sk-test"
	cfg2.Model.LLM = "gemini-4-hydrogen-xhigh"
	res2, _, err2 := RunLoopWithHooks(
		context.Background(), llm.NewClient(cfg2), NewRegistry(),
		ToolContext{ChatID: "G_TEST", Mode: "group"},
		[]llm.ChatMessage{{Role: "user", Content: "幽夜在吗"}},
		2, nil,
		LoopHooks{ForceReply: true},
	)
	if err2 != nil || skipCalls != 2 || !strings.Contains(res2.Content, "主人叫人家干嘛呀") {
		t.Fatalf("expected force-reply anti-SKIP retry to succeed on attempt 2, calls=%d res=%+v err=%v", skipCalls, res2, err2)
	}
}

func TestRecallMyMessageToolListAndIsolation(t *testing.T) {
	gw := gateway.NewOneBotGateway("ws://127.0.0.1:1", "", nil)
	gw.AllowSend = func(chatID, _ string) bool { return chatID == "100001" }
	gw.RecordSentMessage("100001", "group", 5001, "text", "刚才不小心说漏嘴了")
	gw.RecordSentMessage("100001", "group", 5002, "sticker", "[表情包] shy.png")
	gw.RecordSentMessage("200002", "group", 6001, "text", "隔壁群的消息")

	reg := NewRegistry()
	RegisterActionTools(reg, ActionDeps{
		Config:   config.Default(),
		Gateway:  gw,
		NoNapCat: false,
	})

	// 1. list 模式仅列出本会话自己的消息，绝不泄露隔壁群 6001
	listRes := reg.Execute(context.Background(), ToolContext{ChatID: "100001", Mode: "group"}, "recall_my_message", `{"action":"list"}`)
	if !listRes.Success || !strings.Contains(listRes.Content, "5001") || !strings.Contains(listRes.Content, "5002") || strings.Contains(listRes.Content, "6001") {
		t.Fatalf("unexpected recall list result: %+v", listRes)
	}

	// 2. 指定隔壁群或他人 message_id 必须被工具层直接拦截
	denyRes := reg.Execute(context.Background(), ToolContext{ChatID: "100001", Mode: "group"}, "recall_my_message", `{"message_id":"6001"}`)
	if denyRes.Success || denyRes.Error != "not_own_message" {
		t.Fatalf("expected cross-chat message_id rejected, got %+v", denyRes)
	}
}

func TestWebBrowserRegistrationSSRFAndFormatting(t *testing.T) {
	// 1. SSRF 校验必须拦截本机/私网/非 HTTP 协议
	for _, bad := range []string{
		"file:///etc/passwd",
		"http://127.0.0.1:8777/",
		"http://localhost:3100/",
		"http://192.168.1.1/",
		"http://10.0.0.1/",
		"chrome://settings",
	} {
		if err := ValidateBrowserURL(bad); err == nil {
			t.Fatalf("expected SSRF block for %q", bad)
		}
	}

	// 2. 灵活 ref 解析（兼容数字和字符串 "[3]"）
	if parseFlexibleRef(json.RawMessage(`5`)) != 5 || parseFlexibleRef(json.RawMessage(`"[12]"`)) != 12 {
		t.Fatalf("unexpected parseFlexibleRef results")
	}

	// 3. 快照格式化包含标题、地址、正文和编号元素
	txt := formatBrowserSnapshot(browserSnapshot{
		URL:    "https://example.com",
		Title:  "测试页面",
		Scroll: browserScrollInfo{Y: 0, Viewport: 800, Total: 1600},
		Text:   "你好，幽夜浏览器",
		Elements: []browserElement{
			{Ref: 1, Tag: "input", Type: "text", Label: "搜索框", Value: "猫猫"},
			{Ref: 2, Tag: "button", Label: "提交按钮"},
		},
	})
	for _, want := range []string{"测试页面", "https://example.com", "[1] <input:text> 搜索框", "[2] <button> 提交按钮"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("snapshot missing %q:\n%s", want, txt)
		}
	}

	// 4. 工具注册与 status/close/SSRF 拦截全链路（统一 open_webpage 工具）
	reg := NewRegistry()
	ctrl := RegisterBrowserTools(reg, ActionDeps{ProjectRoot: t.TempDir()})
	defer ctrl.Close()

	tc := ToolContext{ChatID: "G_TEST", Mode: "group"}
	if st := reg.Execute(context.Background(), tc, "open_webpage", `{"action":"status"}`); !st.Success || !strings.Contains(st.Content, "0 MiB") {
		t.Fatalf("expected idle browser status=0 MiB, got %+v", st)
	}
	if blocked := reg.Execute(context.Background(), tc, "open_webpage", `{"action":"open","url":"http://127.0.0.1:8777"}`); blocked.Success {
		t.Fatalf("expected localhost open blocked by SSRF guard, got %+v", blocked)
	}
	if blockedFetch := reg.Execute(context.Background(), tc, "open_webpage", `{"url":"http://127.0.0.1:8777"}`); blockedFetch.Success {
		t.Fatalf("expected localhost default fetch blocked by SSRF guard, got %+v", blockedFetch)
	}
	if closed := reg.Execute(context.Background(), tc, "open_webpage", `{"action":"close"}`); !closed.Success {
		t.Fatalf("expected close ok, got %+v", closed)
	}

	// 5. 移动端分享页域名识别与抖音 _ROUTER_DATA / OG 元数据提取
	if !isMobileShareHost("https://v.douyin.com/KsEjMd-7XOI/") || !isMobileShareHost("https://xhslink.com/abc") || isMobileShareHost("https://github.com/yongwanxing/AstrumYouye") {
		t.Fatalf("unexpected isMobileShareHost classification")
	}
	dyHTML := `<html><head><title>抖音</title></head><body><script>window._ROUTER_DATA = {"loaderData":{"video_(id)/page":{"videoInfoRes":{"item_list":[{"desc":"本年最后一次油价调整预计下调","author":{"nickname":"安徽视讯"},"statistics":{"digg_count":1234,"comment_count":56}}]}}}};</script></body></html>`
	summary := ExtractSharePageSummary(dyHTML, "https://www.iesdouyin.com/share/video/123456/")
	for _, want := range []string{"安徽视讯", "本年最后一次油价调整预计下调", "点赞 1234", "评论 56"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("douyin share summary missing %q:\n%s", want, summary)
		}
	}
	ogHTML := `<html><head><meta property="og:title" content="测试图文标题"><meta property="og:description" content="这是一条小红书分享摘要"></head><body>加载中...</body></html>`
	ogSum := ExtractSharePageSummary(ogHTML, "https://www.xiaohongshu.com/explore/123")
	if !strings.Contains(ogSum, "测试图文标题") || !strings.Contains(ogSum, "这是一条小红书分享摘要") {
		t.Fatalf("unexpected OG share summary:\n%s", ogSum)
	}
}

func TestParseVideoLinkToolRegistrationAndGuards(t *testing.T) {
	platforms := ListSupportedVideoPlatforms()
	joined := strings.Join(platforms, ",")
	for _, want := range []string{"douyin", "redbook", "bilibili", "kuaishou"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected parse-video to support %q, got %v", want, platforms)
		}
	}

	reg := NewRegistry()
	RegisterVideoParserTools(reg, ActionDeps{ProjectRoot: t.TempDir()}, nil)
	tc := ToolContext{ChatID: "G_TEST", Mode: "group"}

	if r := reg.Execute(context.Background(), tc, "parse_video_link", `{}`); r.Success || r.Error != "missing_input" {
		t.Fatalf("expected missing_input error, got %+v", r)
	}
	if r := reg.Execute(context.Background(), tc, "parse_video_link", `{"input":"没有链接的纯文案"}`); r.Success || r.Error != "no_url_found" {
		t.Fatalf("expected no_url_found error, got %+v", r)
	}
	if r := reg.Execute(context.Background(), tc, "parse_video_link", `{"input":"http://127.0.0.1:8777/admin"}`); r.Success || r.Error != "ssrf_blocked" {
		t.Fatalf("expected ssrf_blocked error, got %+v", r)
	}

	// 验证 configs/douyin_cookie.txt 自动热加载并跳过注释行与 Cookie: 前缀
	tmpRoot := t.TempDir()
	_ = os.MkdirAll(filepath.Join(tmpRoot, "configs"), 0o755)
	_ = os.WriteFile(filepath.Join(tmpRoot, "configs", "douyin_cookie.txt"), []byte("# 注释行\nCookie: sessionid=demo_test_cookie; ttwid=abc123\n"), 0o600)
	t.Setenv("PARSE_VIDEO_DOUYIN_COOKIE", "")
	if !loadVideoParserCookies(tmpRoot) {
		t.Fatalf("expected manual douyin cookie detected")
	}
	if got := os.Getenv("PARSE_VIDEO_DOUYIN_COOKIE"); got != "sessionid=demo_test_cookie; ttwid=abc123" {
		t.Fatalf("expected hot-loaded douyin cookie, got %q", got)
	}

	// 验证自动申领与缓存抖音访客 ttwid（含强制刷新）
	hits := 0
	ttSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.SetCookie(w, &http.Cookie{Name: "ttwid", Value: fmt.Sprintf("auto_token_%d", hits)})
		w.WriteHeader(http.StatusOK)
	}))
	defer ttSrv.Close()
	oldEP := autoTTWIDEndpoint
	autoTTWIDEndpoint = ttSrv.URL
	autoTTWIDCookie = ""
	autoTTWIDAt = time.Time{}
	defer func() {
		autoTTWIDEndpoint = oldEP
		autoTTWIDCookie = ""
		autoTTWIDAt = time.Time{}
	}()
	t.Setenv("PARSE_VIDEO_DOUYIN_COOKIE", "")
	if !ensureAutoDouyinCookie(context.Background(), tmpRoot, false) || os.Getenv("PARSE_VIDEO_DOUYIN_COOKIE") != "ttwid=auto_token_1" {
		t.Fatalf("expected first auto ttwid fetch, got %q", os.Getenv("PARSE_VIDEO_DOUYIN_COOKIE"))
	}
	// 12h 内复用缓存，不应重复请求
	if !ensureAutoDouyinCookie(context.Background(), tmpRoot, false) || hits != 1 {
		t.Fatalf("expected cached ttwid reused, hits=%d", hits)
	}
	// 强制刷新后重新领一枚
	if !ensureAutoDouyinCookie(context.Background(), tmpRoot, true) || hits != 2 || os.Getenv("PARSE_VIDEO_DOUYIN_COOKIE") != "ttwid=auto_token_2" {
		t.Fatalf("expected forced refresh ttwid=auto_token_2, hits=%d got=%q", hits, os.Getenv("PARSE_VIDEO_DOUYIN_COOKIE"))
	}

	// 验证真实 Chrome Cookie 拆分与抖音作品 ID 提取
	pairs := parseCookieHeaderPairs("ttwid=1%7Cabc; sessionid=xyz123; invalid_seg; k=v=2")
	if len(pairs) != 3 || pairs[0][0] != "ttwid" || pairs[2][1] != "v=2" {
		t.Fatalf("unexpected parseCookieHeaderPairs: %+v", pairs)
	}
	vid, isNote, err := resolveDouyinVideoID(context.Background(), "https://www.douyin.com/note/7716836237688065331?from=share")
	if err != nil || vid != "7716836237688065331" || !isNote {
		t.Fatalf("unexpected resolveDouyinVideoID: vid=%q note=%v err=%v", vid, isNote, err)
	}

	// 验证 B 站全系短链识别与展开后链接规范化
	if !isExpandableShortHost("https://bili2233.cn/ZivdkLI") || !isExpandableShortHost("https://b23.tv/abc") {
		t.Fatalf("expected bili2233.cn and b23.tv recognized as expandable short hosts")
	}
	if norm := normalizeExpandedShareURL("https://www.bilibili.com/video/BV1xx411c7mD/?buvid=abc&spm_id_from=333"); norm != "https://www.bilibili.com/video/BV1xx411c7mD" {
		t.Fatalf("unexpected normalized bilibili url: %q", norm)
	}
}

func TestRememberUserProfileSavesPersonaImageAndLinksImageGen(t *testing.T) {
	root := t.TempDir()
	st, err := memory.Open(filepath.Join(root, "youye.db"), embed.NewHashedNgramEmbedder(64))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 先建立一条已有群友档案
	_ = st.UpsertProfile(memory.UserProfile{
		ProfileKey:  "group:G_PERSONA:555001",
		UserID:      "555001",
		Scope:       "group:G_PERSONA",
		PrimaryName: "汝且侯",
	})

	imgStore := NewImageIndexStore(filepath.Join(root, "data", "image_store"))
	fakePNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}
	tag1, _ := imgStore.SaveWithSource("G_PERSONA", fakePNG, "image/png", "群聊引用图")
	tag2, _ := imgStore.SaveWithSource("G_PERSONA", fakePNG, "image/png", "群聊引用图")

	deps := ActionDeps{
		Config:      config.Default(),
		Memory:      st,
		ImageStore:  imgStore,
		ProjectRoot: root,
	}
	reg := NewRegistry()
	RegisterActionTools(reg, deps)
	tc := ToolContext{ChatID: "G_PERSONA", Mode: "group", IsMaster: true}

	// 1. 显式传 persona_image="[img:001]" 入库
	r1 := reg.Execute(context.Background(), tc, "remember_user_profile", fmt.Sprintf(`{"user_id":"555001","name":"汝且侯","persona_image":%q,"persona_note":"黑发红瞳三视图"}`, tag1))
	if !r1.Success || !strings.Contains(r1.Content, "自设参考图已永久入库") {
		t.Fatalf("expected persona image saved via persona_image arg, got %+v", r1)
	}

	// 2. 即使模型漏传 persona_image、只把 [img:002] 写在 fact 里且仅传昵称，也能自动匹配档案并入库
	r2 := reg.Execute(context.Background(), tc, "remember_user_profile", fmt.Sprintf(`{"user_id":"汝且侯","fact":"自设形象为冷淡少年（三视图参考图 %s）"}`, tag2))
	if !r2.Success || !strings.Contains(r2.Content, "自设参考图已永久入库") {
		t.Fatalf("expected fallback persona image extraction from fact, got %+v", r2)
	}

	// 3. 验证 SQLite 持久化与 generate_image 自动查图联动
	prof, ok := st.FindProfile("group:G_PERSONA", "555001")
	if !ok || len(prof.PersonaImages) != 2 {
		t.Fatalf("expected 2 persona images in SQLite profile, got ok=%v prof=%+v", ok, prof)
	}
	refs := findMemberPersonaImages(deps, "汝且侯")
	if len(refs) != 2 {
		t.Fatalf("expected generate_image to find 2 persona images for 汝且侯, got %v", refs)
	}

	// 4. 验证删除人设图
	if _, err := st.DeletePersonaImage("group:G_PERSONA", "555001", prof.PersonaImages[0].ID); err != nil {
		t.Fatalf("DeletePersonaImage failed: %v", err)
	}
	prof2, _ := st.FindProfile("group:G_PERSONA", "555001")
	if len(prof2.PersonaImages) != 1 {
		t.Fatalf("expected 1 persona image left after delete, got %d", len(prof2.PersonaImages))
	}
}

func TestCDPConnAsyncReadAndTimeoutPreservesConnection(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		// 模拟空闲期间浏览器持续推送异步事件
		for i := 0; i < 5; i++ {
			_ = conn.WriteJSON(map[string]any{"method": "Network.requestWillBeSent", "params": map[string]any{"n": i}})
		}
		for {
			var req struct {
				ID     int64  `json:"id"`
				Method string `json:"method"`
			}
			if err := conn.ReadJSON(&req); err != nil {
				return
			}
			switch req.Method {
			case "Page.navigate":
				// 故意不回复，触发 closeOnTimeout=false 超时
			case "Page.stopLoading":
				_ = conn.WriteJSON(map[string]any{"id": req.ID, "result": map[string]any{"stopped": true}})
			case "Browser.getVersion":
				_ = conn.WriteJSON(map[string]any{"id": req.ID, "result": map[string]any{"product": "Chrome/test"}})
			case "Test.drop":
				_ = conn.Close()
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ws, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial mock cdp failed: %v", err)
	}
	ctrl := NewBrowserController(t.TempDir())
	ctrl.cdp = newCDPConn(ws)
	defer ctrl.Close()

	ctx := context.Background()
	// 1. 允许超时的 Page.navigate 超时后，底层 WebSocket 必须保持完好，不能像旧实现一样把连接搞废
	if _, err := ctrl.callCDPWithTimeoutLocked(ctx, "Page.navigate", nil, 120*time.Millisecond, false); err == nil {
		t.Fatalf("expected Page.navigate timeout error")
	}
	if !ctrl.cdp.IsAlive() {
		t.Fatalf("expected cdp connection to remain alive after non-fatal timeout")
	}
	// 2. 紧接着在同一条连接上调用 Page.stopLoading 与 Browser.getVersion 必须正常成功
	raw, err := ctrl.callCDPWithTimeoutLocked(ctx, "Page.stopLoading", nil, 2*time.Second, true)
	if err != nil || !strings.Contains(string(raw), `"stopped":true`) {
		t.Fatalf("expected Page.stopLoading to succeed after non-fatal timeout, raw=%s err=%v", string(raw), err)
	}
	ver, err := ctrl.callCDPWithTimeoutLocked(ctx, "Browser.getVersion", nil, 2*time.Second, true)
	if err != nil || !strings.Contains(string(ver), "Chrome/test") {
		t.Fatalf("expected Browser.getVersion to succeed, raw=%s err=%v", string(ver), err)
	}
	// 3. 服务端断开后 readLoop 立即感知并把连接置为不可用
	if _, err := ctrl.callCDPWithTimeoutLocked(ctx, "Test.drop", nil, 2*time.Second, true); err == nil {
		t.Fatalf("expected error after server drops websocket")
	}
	if ctrl.cdp != nil && ctrl.cdp.IsAlive() {
		t.Fatalf("expected cdp connection closed/dead after server disconnect")
	}
}

func TestInspectQQProfileParsingAndTargetResolve(t *testing.T) {
	// 1. 验证 NapCat long_nick + 群名片 + 头衔 + 等级解析与展示
	prof := gateway.ParseQQUserProfileData(10001, map[string]any{
		"nickname":  "星光测试",
		"long_nick": "平凡也有回响",
		"sex":       "male",
		"age":       float64(21),
		"qqLevel":   float64(66),
		"qid":       "star_test",
	}, map[string]any{
		"card":  "星光群名片",
		"role":  "owner",
		"title": "星主",
		"level": "LV54",
	})
	if prof.Sign != "平凡也有回响" || prof.Card != "星光群名片" || prof.Title != "星主" || prof.Level != 66 || !strings.Contains(prof.AvatarURL, "nk=10001&s=640") {
		t.Fatalf("unexpected parsed QQUserProfile: %+v", prof)
	}
	summary := strings.Join(formatQQProfileSummary(prof), "\n")
	for _, want := range []string{"QQ：10001", "星光群名片", "个性签名：平凡也有回响", "QQ 等级：66", "群头衔：星主"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("expected %q in profile summary, got:\n%s", want, summary)
		}
	}

	// 2. 验证目标解析：我 / 主人 / 幽夜 / 纯 QQ 号 / SQLite 别名
	root := t.TempDir()
	st, err := memory.Open(filepath.Join(root, "youye.db"), embed.NewHashedNgramEmbedder(64))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.UpsertProfile(memory.UserProfile{
		ProfileKey:  "group:100000001:10088",
		UserID:      "10088",
		Scope:       "group:100000001",
		PrimaryName: "小星",
		Aliases:     []string{"阿星"},
	})
	cfg := config.Default()
	cfg.RobotName = "幽夜"
	cfg.Connection.QQ = 10003
	cfg.Target.QQ = 10001
	deps := ActionDeps{Config: cfg, Memory: st}
	tc := ToolContext{ChatID: "100000001", Mode: "group", UserID: 10002}

	if uid, _, _, err := resolveProfileTargetUID(context.Background(), deps, tc, ""); err != nil || uid != 10002 {
		t.Fatalf("expected empty target -> speaker 10002, got %d err=%v", uid, err)
	}
	if uid, _, _, err := resolveProfileTargetUID(context.Background(), deps, tc, "主人"); err != nil || uid != 10001 {
		t.Fatalf("expected 主人 -> 10001, got %d err=%v", uid, err)
	}
	if uid, _, _, err := resolveProfileTargetUID(context.Background(), deps, tc, "幽夜"); err != nil || uid != 10003 {
		t.Fatalf("expected 幽夜 -> 10003, got %d err=%v", uid, err)
	}
	if uid, _, _, err := resolveProfileTargetUID(context.Background(), deps, tc, "阿星"); err != nil || uid != 10088 {
		t.Fatalf("expected alias 阿星 -> 10088, got %d err=%v", uid, err)
	}
}

func TestInspectAudioTimeParseAndCandidateMatching(t *testing.T) {
	if s, ok := parseAudioTimeExpr("02:35"); !ok || s != 155 {
		t.Fatalf("expected 02:35 == 155s, got %v ok=%v", s, ok)
	}
	if s, ok := parseAudioTimeExpr("82.5"); !ok || s != 82.5 {
		t.Fatalf("expected 82.5s, got %v ok=%v", s, ok)
	}
	root := t.TempDir()
	recDir := filepath.Join(root, "output", "received_files")
	if err := os.MkdirAll(recDir, 0o755); err != nil {
		t.Fatal(err)
	}
	older := filepath.Join(recDir, "20261214_120000_old.mp3")
	newer := filepath.Join(recDir, "20261214_125707_鹿乃测试.flac")
	_ = os.WriteFile(older, []byte("mp3"), 0o644)
	time.Sleep(15 * time.Millisecond)
	_ = os.WriteFile(newer, []byte("flac"), 0o644)

	latest, err := findLocalAudioCandidate(root, "")
	if err != nil || filepath.Base(latest) != "20261214_125707_鹿乃测试.flac" {
		t.Fatalf("expected latest audio selected, got %q err=%v", latest, err)
	}
	matched, err := findLocalAudioCandidate(root, "鹿乃")
	if err != nil || matched != newer {
		t.Fatalf("expected fuzzy match for 鹿乃, got %q err=%v", matched, err)
	}
}

func TestSearchWebProviderPriorityAndHotSwitch(t *testing.T) {
	oldDS := deepSeekSearchEndpoint
	oldTV := tavilySearchEndpoint
	defer func() {
		deepSeekSearchEndpoint = oldDS
		tavilySearchEndpoint = oldTV
	}()

	var tavilyFail bool
	var tavilyHits, deepSeekHits int
	tvSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tavilyHits++
		if tavilyFail {
			http.Error(w, "tavily down", http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{"title": "Tavily结果", "url": "https://tavily.example", "content": "来自Tavily的搜索结果"},
			},
		})
	}))
	defer tvSrv.Close()

	dsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deepSeekHits++
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{"title": "DeepSeek结果", "url": "https://deepseek.example", "snippet": "来自DeepSeek的搜索结果"},
			},
		})
	}))
	defer dsSrv.Close()

	tavilySearchEndpoint = tvSrv.URL
	deepSeekSearchEndpoint = dsSrv.URL

	cfg := config.Default()
	cfg.Search.TavilyAPIKey = "tvly-test"
	cfg.Search.DeepSeekAPIKey = "sk-ds-test"
	reg := NewRegistry()
	RegisterWebTools(reg, cfg)

	// 1. 默认应优先走 Tavily（即便两把 Key 都配置）
	kw := fmt.Sprintf("search_switch_probe_%d", time.Now().UnixNano())
	args := fmt.Sprintf(`{"keyword":%q}`, kw)
	res1 := reg.Execute(context.Background(), ToolContext{ChatID: "1057020972", Mode: "group"}, "search_web", args)
	if !res1.Success || !strings.Contains(res1.Content, "Tavily结果") || tavilyHits != 1 || deepSeekHits != 0 {
		t.Fatalf("expected default tavily first, got res=%+v tv=%d ds=%d", res1, tavilyHits, deepSeekHits)
	}

	// 2. 热切换到 deepseek 后，搜同关键词应立即走 DeepSeek 而非命中 Tavily 缓存
	sc := cfg.GetSearchConfig()
	sc.Provider = "deepseek"
	cfg.SetSearchConfig(sc)
	res2 := reg.Execute(context.Background(), ToolContext{ChatID: "1057020972", Mode: "group"}, "search_web", args)
	if !res2.Success || !strings.Contains(res2.Content, "DeepSeek结果") || deepSeekHits != 1 {
		t.Fatalf("expected hot-switched deepseek first, got res=%+v ds=%d", res2, deepSeekHits)
	}

	// 3. tavily_only 在 Tavily 失败时绝不回退 DeepSeek
	tavilyFail = true
	sc.Provider = "tavily_only"
	cfg.SetSearchConfig(sc)
	res3 := reg.Execute(context.Background(), ToolContext{ChatID: "1057020972", Mode: "group"}, "search_web", fmt.Sprintf(`{"keyword":%q}`, kw+"_only"))
	if res3.Success || deepSeekHits != 1 {
		t.Fatalf("expected tavily_only failure without deepseek fallback, got res=%+v ds=%d", res3, deepSeekHits)
	}
}

func TestSearchWebGeminiGoogleGroundingAndFallback(t *testing.T) {
	oldTV := tavilySearchEndpoint
	defer func() {
		tavilySearchEndpoint = oldTV
	}()

	var gemFail bool
	var gemHits, tvHits int
	var gotPath string
	var gotHasGoogleSearch bool
	var gotThinkingBudget float64

	gemSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gemHits++
		gotPath = r.URL.Path
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if toolsArr, ok := body["tools"].([]any); ok && len(toolsArr) > 0 {
			if m, ok := toolsArr[0].(map[string]any); ok {
				_, gotHasGoogleSearch = m["google_search"]
			}
		}
		if gc, ok := body["generationConfig"].(map[string]any); ok {
			if tc, ok := gc["thinkingConfig"].(map[string]any); ok {
				if v, ok := tc["thinkingBudget"].(float64); ok {
					gotThinkingBudget = v
				}
			}
		}
		if gemFail {
			http.Error(w, "gemini upstream 502", http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{
				{
					"content": map[string]any{
						"parts": []map[string]any{
							{"text": "内部思考应被过滤", "thought": true},
							{"text": "凉沐沐沐沐吖是抖音MC游戏主播，主打下饭玩法。"},
						},
					},
					"groundingMetadata": map[string]any{
						"groundingChunks": []map[string]any{
							{"web": map[string]any{"title": "douyin.com", "uri": "https://douyin.example/1"}},
							{"web": map[string]any{"title": "douyin.com", "uri": "https://douyin.example/1"}},
							{"web": map[string]any{"title": "youtube.com", "uri": "https://yt.example/2"}},
						},
					},
				},
			},
		})
	}))
	defer gemSrv.Close()

	tvSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tvHits++
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{"title": "Tavily兜底结果", "url": "https://tavily.example/fb", "content": "来自Tavily的兜底结果"},
			},
		})
	}))
	defer tvSrv.Close()
	tavilySearchEndpoint = tvSrv.URL

	cfg := config.Default()
	cfg.API.BackupBaseURL = gemSrv.URL + "/v1"
	cfg.API.BackupAPIKey = "sk-cpa-test"
	cfg.Model.Backup = "gemini-4-hydrogen-xhigh"
	cfg.Search.Provider = "google"
	cfg.Search.GeminiModel = "gemini-3.8-flash"
	cfg.Search.TavilyAPIKey = "tvly-test"

	reg := NewRegistry()
	RegisterWebTools(reg, cfg)

	kw := fmt.Sprintf("douyin_mc_anchor_%d", time.Now().UnixNano())
	args := fmt.Sprintf(`{"keyword":%q,"limit":5}`, kw)

	// 1. google 模式应优先走 Gemini Grounding，自动复用 backup_base_url(/v1 -> /v1beta)
	res1 := reg.Execute(context.Background(), ToolContext{ChatID: "1057020972", Mode: "group"}, "search_web", args)
	if !res1.Success {
		t.Fatalf("expected google search success, got %+v", res1)
	}
	if gotPath != "/v1beta/models/gemini-3.8-flash:generateContent" {
		t.Fatalf("unexpected gemini path: %s", gotPath)
	}
	if !gotHasGoogleSearch || gotThinkingBudget != 0 {
		t.Fatalf("expected google_search tool and thinkingBudget=0, got tool=%v budget=%v", gotHasGoogleSearch, gotThinkingBudget)
	}
	if strings.Contains(res1.Content, "内部思考应被过滤") || !strings.Contains(res1.Content, "凉沐沐沐沐吖") || !strings.Contains(res1.Content, "douyin.com") {
		t.Fatalf("unexpected google content: %s", res1.Content)
	}
	if strings.Count(res1.Content, "https://douyin.example/1") != 1 || tvHits != 0 {
		t.Fatalf("expected deduplicated grounding chunks and 0 tavily hits, got tv=%d content=%s", tvHits, res1.Content)
	}

	// 2. 热切 gemini_model 不应命中旧缓存
	sc := cfg.GetSearchConfig()
	sc.GeminiModel = "gemini-3.5-flash-lite"
	cfg.SetSearchConfig(sc)
	resModel := reg.Execute(context.Background(), ToolContext{ChatID: "1057020972", Mode: "group"}, "search_web", args)
	if !resModel.Success || gotPath != "/v1beta/models/gemini-3.5-flash-lite:generateContent" || gemHits != 2 {
		t.Fatalf("expected hot-switched gemini model call, path=%s hits=%d res=%+v", gotPath, gemHits, resModel)
	}

	// 3. google 模式上游失败时自动回退 Tavily
	gemFail = true
	res2 := reg.Execute(context.Background(), ToolContext{ChatID: "1057020972", Mode: "group"}, "search_web", fmt.Sprintf(`{"keyword":%q}`, kw+"_fb"))
	if !res2.Success || !strings.Contains(res2.Content, "Tavily兜底结果") || tvHits != 1 {
		t.Fatalf("expected fallback to tavily when google fails, got res=%+v tv=%d", res2, tvHits)
	}

	// 4. google_only 模式失败时绝不回退 Tavily
	sc.Provider = "google_only"
	cfg.SetSearchConfig(sc)
	res3 := reg.Execute(context.Background(), ToolContext{ChatID: "1057020972", Mode: "group"}, "search_web", fmt.Sprintf(`{"keyword":%q}`, kw+"_only"))
	if res3.Success || tvHits != 1 {
		t.Fatalf("expected google_only failure without tavily fallback, got res=%+v tv=%d", res3, tvHits)
	}
}


func TestConsolidatedAndPrunedToolRegistry(t *testing.T) {
	cfg := config.Default()
	cfg.StatusPullEnabled = true
	cfg.StatusPullURL = "http://127.0.0.1:18999"

	reg := NewRegistry()
	deps := ActionDeps{
		Config:      cfg,
		ProjectRoot: t.TempDir(),
		NoNapCat:    true,
	}
	RegisterWebTools(reg, cfg)
	RegisterActionTools(reg, deps)
	RegisterMusicTools(reg, deps)
	RegisterQZoneAndLifeTools(reg, deps)
	ctrl := RegisterBrowserTools(reg, deps)
	defer ctrl.Close()

	names := map[string]bool{}
	for _, n := range reg.NamesFor(ToolContext{Mode: "master_private", IsMaster: true}) {
		names[n] = true
	}

	for _, mustKeep := range []string{
		"search_web", "github_search", "amap_search", "get_master_status",
		"set_reminder", "music", "qzone", "open_webpage", "send_like",
	} {
		if !names[mustKeep] {
			t.Fatalf("expected tool %q to be registered", mustKeep)
		}
	}
	for _, mustDrop := range []string{
		"query_train_tickets", "get_weather", "group_sign",
		"record_group_jargon", "list_recent_images", "web_browser",
		"kg_search", "kg_download", "kg_lyrics", "ncm_search", "ncm_download",
		"qzone_read_feeds", "qzone_like_mood", "qzone_comment_mood", "publish_qzone_mood",
	} {
		if names[mustDrop] {
			t.Fatalf("expected pruned/merged tool %q not to be registered", mustDrop)
		}
	}

	tc := ToolContext{ChatID: "webui_sandbox_test", Mode: "master_private", IsMaster: true}
	if res := reg.Execute(context.Background(), tc, "music", `{"action":"download","source":"netease"}`); res.Success || res.Error != "missing_song_id" {
		t.Fatalf("expected netease download missing_song_id, got %+v", res)
	}
	if res := reg.Execute(context.Background(), tc, "music", `{"action":"search","source":"invalid"}`); res.Success || res.Error != "invalid_source" {
		t.Fatalf("expected invalid_source error, got %+v", res)
	}
	if res := reg.Execute(context.Background(), tc, "qzone", `{"action":"publish","content":"hi"}`); res.Success || res.Error != "sandbox_mode" {
		t.Fatalf("expected sandbox_mode block on qzone publish, got %+v", res)
	}
	if res := reg.Execute(context.Background(), tc, "qzone", `{"action":"read_feeds","target":"friends"}`); !res.Success {
		t.Fatalf("expected sandbox read_feeds ok, got %+v", res)
	}
}


func TestPersistentSetReminderTool(t *testing.T) {
	st, err := memory.Open(filepath.Join(t.TempDir(), "rem.db"), nil)
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	reg := NewRegistry()
	RegisterActionTools(reg, ActionDeps{
		Config:      config.Default(),
		Memory:      st,
		ProjectRoot: t.TempDir(),
		NoNapCat:    false,
	})
	tc := ToolContext{ChatID: "P_REM_TEST", Mode: "master_private", IsMaster: true}

	// 1. 绝对时间 + 每天循环
	add1 := reg.Execute(context.Background(), tc, "set_reminder", `{"due_at":"明天 08:30","repeat":"daily","message":"记得吃早饭"}`)
	if !add1.Success || !strings.Contains(add1.Content, "每天循环") || !strings.Contains(add1.Content, "#1") {
		t.Fatalf("expected persistent daily reminder #1, got %+v", add1)
	}
	// 2. 相对延迟
	add2 := reg.Execute(context.Background(), tc, "set_reminder", `{"delay_seconds":600,"message":"十分钟后看锅"}`)
	if !add2.Success || !strings.Contains(add2.Content, "#2") {
		t.Fatalf("expected persistent relative reminder #2, got %+v", add2)
	}
	// 3. 查询待触发列表
	ls := reg.Execute(context.Background(), tc, "set_reminder", `{"action":"list"}`)
	if !ls.Success || !strings.Contains(ls.Content, "记得吃早饭") || !strings.Contains(ls.Content, "十分钟后看锅") {
		t.Fatalf("expected both reminders listed, got %+v", ls)
	}
	// 4. 取消 #2
	cn := reg.Execute(context.Background(), tc, "set_reminder", `{"action":"cancel","reminder_id":2}`)
	if !cn.Success {
		t.Fatalf("expected cancel #2 ok, got %+v", cn)
	}
	ls2 := reg.Execute(context.Background(), tc, "set_reminder", `{"action":"list"}`)
	if strings.Contains(ls2.Content, "十分钟后看锅") || !strings.Contains(ls2.Content, "记得吃早饭") {
		t.Fatalf("expected #2 removed and #1 kept, got %+v", ls2)
	}

	// 5. 群聊提醒归属与防借刀 @ 骚扰护栏：
	// - 非主人默认用 tc.UserID；
	// - 非主人指定本批次内真实发言人（BatchUserIDs）允许纠偏；
	// - 非主人指定无关路人 QQ 必须被拦截并安全回退为 tc.UserID；
	// - 纯主人批次（IsMaster && !BatchHasNonMaster）允许指定任意群友 QQ。
	grpTC := ToolContext{ChatID: "G_REM_AT", Mode: "group", UserID: 111111, BatchUserIDs: []int64{111111, 222222}}
	addDefault := reg.Execute(context.Background(), grpTC, "set_reminder", `{"delay_seconds":600,"message":"默认提醒小明"}`)
	addInBatch := reg.Execute(context.Background(), grpTC, "set_reminder", `{"delay_seconds":600,"message":"批次内纠偏提醒小红","target_user_id":"222222"}`)
	addHijack := reg.Execute(context.Background(), grpTC, "set_reminder", `{"delay_seconds":600,"message":"越权尝试艾特无关路人","target_user_id":"999999"}`)
	masterTC := ToolContext{ChatID: "G_REM_AT", Mode: "group", IsMaster: true, BatchHasNonMaster: false, UserID: 100001}
	addByMaster := reg.Execute(context.Background(), masterTC, "set_reminder", `{"delay_seconds":600,"message":"主人指定提醒群友","target_user_id":"888888"}`)
	if !addDefault.Success || !addInBatch.Success || !addHijack.Success || !addByMaster.Success {
		t.Fatalf("group reminders failed: %+v / %+v / %+v / %+v", addDefault, addInBatch, addHijack, addByMaster)
	}
	grpItems, err := st.ListPendingReminders("G_REM_AT", 10)
	if err != nil || len(grpItems) != 4 {
		t.Fatalf("expected 4 group reminders, got len=%d err=%v", len(grpItems), err)
	}
	if grpItems[0].CreatorUserID != 111111 ||
		grpItems[1].CreatorUserID != 222222 ||
		grpItems[2].CreatorUserID != 111111 ||
		grpItems[3].CreatorUserID != 888888 {
		t.Fatalf("unexpected reminder creators (expected [111111, 222222, 111111, 888888]): %+v", grpItems)
	}
}


func TestRenderMarkdownMathFormulasAndOrderedList(t *testing.T) {
	md := `### 一、标准形式
$$y'' + py' + qy = 0$$

### 二、解题两步走
1. 写特征方程：把 $y'' \to r^2$，$y' \to r$，$y \to 1$，得到：

$$r^2 + pr + q = 0$$

2. 求特征根 $r_1, r_2$，直接套通解公式：

| 特征根的情况 | 通解公式 |
| --- | --- |
| 两个不等实根 ($r_1 \neq r_2$) | $y = C_1 e^{r_1 x} + C_2 e^{r_2 x}$ |
| 一对共轭复根 ($r = \alpha \pm \beta i$) | $y = e^{\alpha x}(C_1 \cos \beta x + C_2 \sin \beta x)$ |

> 顺便测试积分与分式：$\int_0^\infty \frac{1}{\sqrt{1+x^2}} dx$，以及货币 $10 到 $20 和代码 ` + "`$HOME`" + `。`

	rendered := RenderMarkdownToHTML(md)
	for _, want := range []string{
		`<div class="math-block">`,
		`″`,
		`<ol start="2">`,
		`≠`,
		`α`,
		`±`,
		`β`,
		`<span class="m-fn">cos</span>`,
		`<span class="m-fn">sin</span>`,
		`<sup><var>r</var><sub><span class="m-num">1</span></sub><var>x</var></sup>`,
		`<span class="m-frac">`,
		`<span class="m-sqrt">`,
		`∞`,
		`<code>$HOME</code>`,
		`$10 到 $20`,
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered markdown missing %q:\n%s", want, rendered)
		}
	}
	for _, rawLeak := range []string{`$$`, `\to`, `\neq`, `\alpha`, `\beta`, `\cos`, `\frac`} {
		if strings.Contains(rendered, rawLeak) {
			t.Fatalf("raw LaTeX %q leaked into HTML:\n%s", rawLeak, rendered)
		}
	}
}


func TestGenerateImageInstantAckBeforeExecution(t *testing.T) {
	// 验证：当模型静默发起 generate_image（Content 为空）时，动笔前会立刻先通过 OnToolThought 发出应答
	// 1) 模型传了 ack_text -> 优先使用 ack_text，且严格早于 generate_image 实际执行
	// 2) 模型没传 ack_text -> 使用自然幽夜口吻兜底，且同样严格早于 generate_image 执行
	for _, tcCase := range []struct {
		name     string
		toolArgs string
		wantSub  string
	}{
		{
			name:     "custom_ack_text",
			toolArgs: `{"prompt":"edit text","ack_text":"好呀，只把「猫」换成「幽」这就改！","image_paths":["[img:001]"]}`,
			wantSub:  "好呀，只把「猫」换成「幽」这就改！",
		},
		{
			name:     "fallback_ack_text",
			toolArgs: `{"prompt":"draw gothic girl","image_paths":["[img:002]"]}`,
			wantSub:  "主人",
		},
	} {
		t.Run(tcCase.name, func(t *testing.T) {
			round := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				round++
				w.Header().Set("Content-Type", "text/event-stream")
				if round == 1 {
					chunk, _ := json.Marshal(map[string]any{
						"choices": []map[string]any{{
							"delta": map[string]any{
								"tool_calls": []map[string]any{{
									"index": 0,
									"id":    "call_draw_1",
									"type":  "function",
									"function": map[string]any{
										"name":      "generate_image",
										"arguments": tcCase.toolArgs,
									},
								}},
							},
						}},
					})
					fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
					return
				}
				chunk, _ := json.Marshal(map[string]any{
					"choices": []map[string]any{{
						"delta": map[string]any{"content": "画好啦，快看看满不满意~"},
					}},
				})
				fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
			}))
			defer srv.Close()

			cfg := config.Default()
			cfg.API.LLMBaseURL = srv.URL + "/v1"
			cfg.API.LLMAPIKey = "sk-test"
			cfg.Model.LLM = "mock-llm"
			client := llm.NewClient(cfg)

			var events []string
			reg := NewRegistry()
			reg.Register(Spec{
				Name: "generate_image",
				Handler: func(_ context.Context, _ ToolContext, _ string) ToolResult {
					events = append(events, "exec:generate_image")
					return ToolResult{Success: true, Content: "图片已生成并发送"}
				},
			})

			res, used, err := RunLoopWithHooks(
				context.Background(), client, reg,
				ToolContext{ChatID: "G_DRAW", Mode: "group", IsMaster: true},
				[]llm.ChatMessage{{Role: "user", Content: "把图里的猫改成幽"}},
				4, nil,
				LoopHooks{
					OnToolThought: func(toSend, _ string) {
						events = append(events, "ack:"+toSend)
					},
				},
			)
			if err != nil || !used || res == nil {
				t.Fatalf("unexpected run loop result: res=%+v used=%v err=%v", res, used, err)
			}
			if len(events) != 2 || !strings.HasPrefix(events[0], "ack:") || events[1] != "exec:generate_image" {
				t.Fatalf("expected ack strictly before generate_image execution, got events=%v", events)
			}
			if !strings.Contains(events[0], tcCase.wantSub) {
				t.Fatalf("expected ack containing %q, got %q", tcCase.wantSub, events[0])
			}
		})
	}
}

func TestReadReceivedFileAllUsersAndSandbox(t *testing.T) {
	root := t.TempDir()
	recDir := filepath.Join(root, "output", "received_files")
	if err := os.MkdirAll(recDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 放一个敏感配置文件，验证 read_received_file 绝不能越权读取
	_ = os.MkdirAll(filepath.Join(root, "configs"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "configs", "config.yaml"), []byte("api_key: super-secret"), 0o600)

	// 在 output/received_files/ 下创建一个合法 .docx
	docxFile := filepath.Join(recDir, "20261218_230640_轩辕主题神器套装.docx")
	f, err := os.Create(docxFile)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("word/document.xml")
	_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>轩辕神弓第一段正文内容</w:t></w:r></w:p><w:p><w:r><w:t>穿墙十二格与天雷特效</w:t></w:r></w:p></w:body></w:document>`))
	_ = zw.Close()
	_ = f.Close()

	reg := NewRegistry()
	RegisterActionTools(reg, ActionDeps{
		Config:      config.Default(),
		ProjectRoot: root,
		NoNapCat:    true,
	})

	// 1. 普通群友 + 混批场景，调用 read_received_file 必须畅通无阻
	ctxMixedNonMaster := ToolContext{ChatID: "G_1001", Mode: "group", IsMaster: false, BatchHasNonMaster: true}
	res := reg.Execute(context.Background(), ctxMixedNonMaster, "read_received_file", `{"file_path":"轩辕主题神器套装.docx"}`)
	if !res.Success || !strings.Contains(res.Content, "轩辕神弓第一段正文内容") || !strings.Contains(res.Content, "穿墙十二格与天雷特效") {
		t.Fatalf("expected non-master mixed-batch read_received_file success, got %+v", res)
	}

	// 2. 分页读取 offset/max_chars
	resPage := reg.Execute(context.Background(), ctxMixedNonMaster, "read_received_file", `{"file_path":"output/received_files/20261218_230640_轩辕主题神器套装.docx","offset":4,"max_chars":8}`)
	if !resPage.Success || !strings.Contains(resPage.Content, "第 5~12 字") {
		t.Fatalf("expected paged read_received_file output, got %+v", resPage)
	}

	// 3. 路径穿越与越权访问必须被严格拦截
	for _, bad := range []string{"../../configs/config.yaml", "../configs/config.yaml", filepath.Join(root, "configs", "config.yaml")} {
		argsJSON, _ := json.Marshal(map[string]any{"file_path": bad})
		resBad := reg.Execute(context.Background(), ToolContext{ChatID: "G_1001", Mode: "group", IsMaster: true}, "read_received_file", string(argsJSON))
		if resBad.Success || strings.Contains(resBad.Content, "super-secret") {
			t.Fatalf("expected traversal blocked for %q, got %+v", bad, resBad)
		}
	}
}

func TestMusicSearchLimitClampPaginationAndAlbumLookup(t *testing.T) {
	var lastSearchQuery url.Values
	var lastAlbumQuery url.Values

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search":
			lastSearchQuery = r.URL.Query()
			_, _ = w.Write([]byte(`{
				"data": {
					"total": 304,
					"info": [
						{"hash": "AAA111", "sqhash": "SQAAA111", "songname": "地表一望无际", "singername": "王子健", "album_name": "地表一望无际", "album_id": "133374061", "duration": 239}
					]
				}
			}`))
		case "/album":
			lastAlbumQuery = r.URL.Query()
			_, _ = w.Write([]byte(`<!--KG_TAG_RES_START-->{
				"status": 1,
				"data": {
					"total": 2,
					"info": [
						{"filename": "王子健 - 地表一望无际", "hash": "397487C9", "sqhash": "9E1F3464", "duration": 239},
						{"filename": "王子健 - 地表一望无际 (伴奏)", "hash": "FFDACA43", "sqhash": "04D91752", "duration": 239}
					]
				}
			}<!--KG_TAG_RES_END-->`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	oldSearch, oldAlbum := kgSearchURL, kgAlbumSongURL
	kgSearchURL = srv.URL + "/search"
	kgAlbumSongURL = srv.URL + "/album"
	defer func() {
		kgSearchURL = oldSearch
		kgAlbumSongURL = oldAlbum
	}()

	reg := NewRegistry()
	RegisterMusicTools(reg, ActionDeps{Config: config.Default(), ProjectRoot: t.TempDir(), NoNapCat: true})
	tc := ToolContext{ChatID: "G_MUSIC", Mode: "group", IsMaster: true}

	// 1. limit=10 不得再被静默打回 5，应原样传 pagesize=10，且支持 page=2 翻页并展示 total 与 album_id
	res := reg.Execute(context.Background(), tc, "music", `{"action":"search","source":"kugou","keyword":"王子健 伴奏","limit":10,"page":2}`)
	if !res.Success {
		t.Fatalf("expected kg search success, got %+v", res)
	}
	if lastSearchQuery.Get("pagesize") != "10" || lastSearchQuery.Get("page") != "2" {
		t.Fatalf("expected pagesize=10 page=2, got %v", lastSearchQuery)
	}
	if !strings.Contains(res.Content, "共 304 条") || !strings.Contains(res.Content, "album_id=133374061") || !strings.Contains(res.Content, "page=3") {
		t.Fatalf("expected total/album_id/next-page hints, got:\n%s", res.Content)
	}

	// 2. limit=99 应 clamp 到上限 20（而非打回 5）
	_ = reg.Execute(context.Background(), tc, "music", `{"action":"search","source":"kugou","keyword":"王子健","limit":99}`)
	if lastSearchQuery.Get("pagesize") != "20" {
		t.Fatalf("expected pagesize clamped to 20, got %q", lastSearchQuery.Get("pagesize"))
	}

	// 3. action=album 按 album_id 查专辑全部曲目并缓存伴奏 hash
	resAlb := reg.Execute(context.Background(), tc, "music", `{"action":"album","source":"kugou","album_id":"133374061"}`)
	if !resAlb.Success {
		t.Fatalf("expected kg album success, got %+v", resAlb)
	}
	if lastAlbumQuery.Get("albumid") != "133374061" {
		t.Fatalf("expected albumid=133374061, got %v", lastAlbumQuery)
	}
	if !strings.Contains(resAlb.Content, "地表一望无际 (伴奏) - 王子健") || !strings.Contains(resAlb.Content, "song_id=ffdaca43") {
		t.Fatalf("expected album instrumental track in output, got:\n%s", resAlb.Content)
	}
	kgCacheMu.Lock()
	cached, ok := kgSongCache["ffdaca43"]
	kgCacheMu.Unlock()
	if !ok || cached.SQHash != "04d91752" || cached.Name != "地表一望无际 (伴奏)" {
		t.Fatalf("expected album song cached for download, got ok=%v cached=%+v", ok, cached)
	}
}

func TestAmapSearchTextAroundGeocodeAndBusinessFields(t *testing.T) {
	var lastPath string
	var lastQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastPath = r.URL.Path
		lastQuery = r.URL.Query()
		switch r.URL.Path {
		case "/v5/place/text":
			_, _ = w.Write([]byte(`{
				"status": "1",
				"info": "OK",
				"pois": [
					{
						"name": "星光咖啡馆",
						"type": "餐饮服务;咖啡厅;特色咖啡",
						"cityname": "北京市",
						"adname": "朝阳区",
						"address": "三里屯路19号",
						"location": "116.454755,39.934478",
						"business": {
							"rating": "4.6",
							"cost": "38.00",
							"opentime_today": "09:00-22:00",
							"tel": "010-12345678",
							"tag": "手冲咖啡,下午茶"
						}
					}
				]
			}`))
		case "/v3/geocode/geo":
			_, _ = w.Write([]byte(`{
				"status": "1",
				"info": "OK",
				"geocodes": [
					{"formatted_address": "北京市朝阳区三里屯路19号", "location": "116.454755,39.934478", "level": "门牌号"}
				]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	oldBase := amapBaseURL
	amapBaseURL = srv.URL
	defer func() { amapBaseURL = oldBase }()

	// 1. 未配置 Key 时清晰提示
	cfgEmpty := config.Default()
	cfgEmpty.Search.AmapAPIKey = ""
	regEmpty := NewRegistry()
	RegisterWebTools(regEmpty, cfgEmpty)
	resNoKey := regEmpty.Execute(context.Background(), ToolContext{Mode: "group"}, "amap_search", `{"keywords":"咖啡"}`)
	if resNoKey.Success || resNoKey.Error != "missing_amap_key" {
		t.Fatalf("expected missing_amap_key error, got %+v", resNoKey)
	}

	// 2. text 检索自动带 show_fields=business 并格式化评分/人均/营业时间/电话/标签
	cfg := config.Default()
	cfg.Search.AmapAPIKey = "test_amap_key"
	reg := NewRegistry()
	RegisterWebTools(reg, cfg)
	resText := reg.Execute(context.Background(), ToolContext{Mode: "group"}, "amap_search", `{"keywords":"星光咖啡馆","city":"北京"}`)
	if !resText.Success {
		t.Fatalf("expected amap text search success, got %+v", resText)
	}
	if lastPath != "/v5/place/text" || lastQuery.Get("show_fields") != "business" || lastQuery.Get("region") != "北京" {
		t.Fatalf("unexpected amap text query: path=%s query=%v", lastPath, lastQuery)
	}
	for _, want := range []string{"星光咖啡馆 [特色咖啡]", "北京市朝阳区 三里屯路19号", "评分：4.6", "人均：38.00元", "今日营业：09:00-22:00", "电话：010-12345678", "标签：手冲咖啡,下午茶"} {
		if !strings.Contains(resText.Content, want) {
			t.Fatalf("expected %q in amap output:\n%s", want, resText.Content)
		}
	}

	// 3. geocode 模式支持地址转坐标
	resGeo := reg.Execute(context.Background(), ToolContext{Mode: "group"}, "amap_search", `{"search_type":"geocode","address":"北京市朝阳区三里屯路19号"}`)
	if !resGeo.Success || !strings.Contains(resGeo.Content, "116.454755,39.934478") {
		t.Fatalf("expected geocode coords, got %+v", resGeo)
	}
}

func TestBrowserSnapshotTextPaginationAndFormat(t *testing.T) {
	js := buildSnapshotJS(8000, 4500, 55)
	if !strings.Contains(js, "const MAX_TEXT = 8000;") || !strings.Contains(js, "const TEXT_OFFSET = Math.max(0, 4500);") || !strings.Contains(js, "fullText.slice(start, start + MAX_TEXT)") {
		t.Fatalf("unexpected snapshot pagination js:\n%s", js)
	}

	partial := formatBrowserSnapshot(browserSnapshot{
		URL:        "https://example.com/exam",
		Title:      "第一套",
		Scroll:     browserScrollInfo{Y: 0, Viewport: 800, Total: 16000},
		Text:       "题1...",
		TextOffset: 0,
		TextEnd:    4500,
		TextTotal:  14200,
	})
	if !strings.Contains(partial, "第 1~4500 / 共 14200 字") || !strings.Contains(partial, `text_offset=4500`) {
		t.Fatalf("expected pagination hint in partial snapshot, got:\n%s", partial)
	}

	complete := formatBrowserSnapshot(browserSnapshot{
		URL:        "https://example.com/exam",
		Title:      "第一套",
		Text:       "最后一题...",
		TextOffset: 9000,
		TextEnd:    14200,
		TextTotal:  14200,
	})
	if !strings.Contains(complete, "已读完全文 100%") || strings.Contains(complete, "未读完") {
		t.Fatalf("expected complete indicator in final snapshot, got:\n%s", complete)
	}
}

func TestPromisesWebActionAndAntiEmptyPromiseLoop(t *testing.T) {
	mustMatch := []string{
		"知道啦，人家这就从第四套接着往后翻，主人先去背前面那几张卡片嘛 (￣^￣)",
		"在看啦在看啦，人家正盯着屏幕翻呢，主人不许催嘛",
		"才没有偷懒哦，人家正一页一页给你核对题库呢，马上就好啦",
		"好啦好啦，人家已经重新把网页打开啦，这就乖乖点进题库和套卷给你翻着看",
		"知道啦知道啦，人家这就一套一套老老实实翻，保证不再发呆超时了嘛",
	}
	for _, s := range mustMatch {
		if !PromisesWebAction(s) {
			t.Fatalf("expected PromisesWebAction=true for %q", s)
		}
	}

	mustNotMatch := []string{
		"第三套的选择和判断解析已经做成手账卡片发过去咯，主人看完要继续看第四套就叫人家哦~",
		"好呀，今天天气真不错，主人吃饭了吗",
		"20套卷子太多啦翻不完，主人明天再刷吧",
	}
	for _, s := range mustNotMatch {
		if PromisesWebAction(s) {
			t.Fatalf("expected PromisesWebAction=false for %q", s)
		}
	}

	// 验证工具循环在模型空口承诺「这就从第四套往后翻」时自动拉回并真正执行 open_webpage
	var step int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		step++
		w.Header().Set("Content-Type", "application/json")
		switch step {
		case 1:
			// 第一轮模型嘴炮说这就往后翻但不调工具
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"知道啦，人家这就从第四套接着往后翻，主人先背前面的嘛"},"finish_reason":"stop"}]}`))
		case 2:
			// 被系统提醒拉回后，模型真正调用 open_webpage
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"open_webpage","arguments":"{\"action\":\"snapshot\",\"text_offset\":4500,\"max_chars\":8000}"}}]},"finish_reason":"tool_calls"}]}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"第四套已经整理好啦，答案都给你列出来了~"},"finish_reason":"stop"}]}`))
		}
	}))
	defer srv.Close()

	reg := NewRegistry()
	var webCalled bool
	reg.Register(Spec{
		Name: "open_webpage",
		Handler: func(_ context.Context, _ ToolContext, rawArgs string) ToolResult {
			webCalled = true
			return ToolResult{Success: true, Content: "第四套全部题目内容"}
		},
	})

	cfg := config.Default()
	cfg.API.LLMBaseURL = srv.URL
	cfg.API.LLMAPIKey = "sk-test"
	cfg.Model.LLM = "mock-model"
	client := llm.NewClient(cfg)
	res, usedTools, err := RunLoopWithHooks(
		context.Background(), client, reg,
		ToolContext{ChatID: "G_WEB_PROMISE", Mode: "group", IsMaster: true},
		[]llm.ChatMessage{{Role: "user", Content: "剩下的也一起看哈"}},
		6, nil, LoopHooks{},
	)
	if err != nil {
		t.Fatalf("RunLoopWithHooks failed: %v", err)
	}
	if !webCalled || !usedTools || !strings.Contains(res.Content, "第四套已经整理好啦") {
		t.Fatalf("expected anti-empty-promise guard to force open_webpage call, got webCalled=%v usedTools=%v content=%q", webCalled, usedTools, res.Content)
	}
}

func TestGenerateImageMultiRefPreservesTemplateStyleAndRewritesTags(t *testing.T) {
	root := t.TempDir()
	youyeDir := filepath.Join(root, "assets", "youye")
	if err := os.MkdirAll(youyeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakePNG := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x02\x00\x00\x00\x90wS\xde\x00\x00\x00\x0cIDATx\x9cc```\x00\x00\x00\x04\x00\x01\xf6\x178U\x00\x00\x00\x00IEND\xaeB`\x82")
	if err := os.WriteFile(filepath.Join(youyeDir, "1.jpg"), fakePNG, 0o644); err != nil {
		t.Fatal(err)
	}

	var gotPrompt string
	var gotImageCount int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/images/edits" {
			t.Errorf("expected /images/edits, got %s", r.URL.Path)
		}
		if err := r.ParseMultipartForm(10 << 20); err != nil {
			t.Errorf("parse multipart failed: %v", err)
		}
		gotPrompt = r.FormValue("prompt")
		if r.MultipartForm != nil {
			gotImageCount = len(r.MultipartForm.File["image[]"])
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]string{
				{"b64_json": base64.StdEncoding.EncodeToString(fakePNG)},
			},
		})
	}))
	defer srv.Close()

	imgStore := NewImageIndexStore(root)
	tag, _ := imgStore.SaveWithSource("G_MEME", fakePNG, "image/png", "群友梗图")

	cfg := config.Default()
	cfg.API.ImageGenURL = srv.URL
	cfg.API.ImageGenAPIKey = "sk-test"
	cfg.Model.ImageGen = "gpt-image-2.6-sunburst"

	reg := NewRegistry()
	RegisterActionTools(reg, ActionDeps{
		Config:      cfg,
		ImageStore:  imgStore,
		ProjectRoot: root,
		NoNapCat:    true,
	})

	args := fmt.Sprintf(`{"prompt":"保持 %s 的3D蛋蛋头造型和分叉大眼不变，把角色换成幽夜","image_paths":[%q]}`, tag, tag)
	res := reg.Execute(context.Background(), ToolContext{ChatID: "G_MEME", Mode: "group", IsMaster: false}, "generate_image", args)
	if !res.Success {
		t.Fatalf("expected multi-ref generate_image success, got %+v", res)
	}
	if gotImageCount != 2 {
		t.Fatalf("expected 2 multipart images (template + youye), got %d", gotImageCount)
	}
	if strings.Contains(gotPrompt, "[img:") {
		t.Fatalf("expected internal [img:XXX] tag rewritten before API call, got %q", gotPrompt)
	}
	if !strings.Contains(gotPrompt, "第1张参考图") || !strings.Contains(gotPrompt, "jet black hair") || !strings.Contains(gotPrompt, "第2张参考图的角色「幽夜」") {
		t.Fatalf("expected concise positive multi-ref persona anchor, got %q", gotPrompt)
	}
	if strings.Contains(gotPrompt, "黑色哥特女仆裙、红色十字架装饰、恶魔尾巴") {
		t.Fatalf("must not inject rigid full-body 2D maid anchor on external meme template, got %q", gotPrompt)
	}
}

func TestSendPrivateMsgPermissionsAndCooldown(t *testing.T) {
	cfg := config.Default()
	cfg.Connection.QQ = 39990001
	cfg.Target.QQ = 10000001

	reg := NewRegistry()
	RegisterActionTools(reg, ActionDeps{
		Config:   cfg,
		NoNapCat: true,
	})

	// 1. 普通群友试图给第三人发私信 -> 严拒
	rDeny := reg.Execute(context.Background(), ToolContext{
		ChatID:   "888888",
		Mode:     "group",
		IsMaster: false,
		UserID:   20000001,
	}, "send_private_msg", `{"user_id":"20000002","message":"你好"}`)
	if rDeny.Success || rDeny.Error != "permission_denied" {
		t.Fatalf("expected non-master DM to third party denied, got %+v", rDeny)
	}

	// 2. 普通群友请求给自己发私信（留空 user_id） -> 放行
	rSelf := reg.Execute(context.Background(), ToolContext{
		ChatID:   "888888",
		Mode:     "group",
		IsMaster: false,
		UserID:   20000001,
	}, "send_private_msg", `{"message":"测试私信给自己"}`)
	if !rSelf.Success || !strings.Contains(rSelf.Content, "20000001") {
		t.Fatalf("expected non-master DM to self succeed, got %+v", rSelf)
	}

	// 3. 普通群友 30 秒内连续触发 -> 冷却拦截
	rCool := reg.Execute(context.Background(), ToolContext{
		ChatID:   "888888",
		Mode:     "group",
		IsMaster: false,
		UserID:   20000001,
	}, "send_private_msg", `{"user_id":"20000001","message":"再来一条"}`)
	if rCool.Success || rCool.Error != "rate_limited" {
		t.Fatalf("expected non-master DM rate limited, got %+v", rCool)
	}

	// 4. 主人给任意群友发私信 -> 放行
	rMaster := reg.Execute(context.Background(), ToolContext{
		ChatID:   "888888",
		Mode:     "group",
		IsMaster: true,
		UserID:   10000001,
	}, "send_private_msg", `{"user_id":"20000002","message":"主人让你测一下私聊"}`)
	if !rMaster.Success || !strings.Contains(rMaster.Content, "20000002") {
		t.Fatalf("expected master DM to third party succeed, got %+v", rMaster)
	}

	// 5. 禁止给机器人自己发私信
	rBotSelf := reg.Execute(context.Background(), ToolContext{
		ChatID:   "888888",
		Mode:     "group",
		IsMaster: true,
		UserID:   10000001,
	}, "send_private_msg", `{"user_id":"39990001","message":"自言自语"}`)
	if rBotSelf.Success || rBotSelf.Error != "cannot_dm_self" {
		t.Fatalf("expected bot self DM rejected, got %+v", rBotSelf)
	}
}

func TestSetQQAvatarTool(t *testing.T) {
	root := t.TempDir()
	outDir := filepath.Join(root, "output")
	cfgDir := filepath.Join(root, "configs")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	avatarPath := filepath.Join(outDir, "new_avatar.png")
	if err := os.WriteFile(avatarPath, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, 0o644); err != nil {
		t.Fatal(err)
	}
	txtPath := filepath.Join(outDir, "note.txt")
	if err := os.WriteFile(txtPath, []byte("not an image"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte("secret: 1"), 0o644); err != nil {
		t.Fatal(err)
	}

	imgStore := NewImageIndexStore(root)
	idxTag := imgStore.RegisterFile("G_AVATAR", avatarPath, "测试新头像")

	reg := NewRegistry()
	RegisterActionTools(reg, ActionDeps{
		Config:      config.Default(),
		ImageStore:  imgStore,
		ProjectRoot: root,
		NoNapCat:    true,
	})

	// 1. 非主人调用 -> forbidden
	rNonMaster := reg.Execute(context.Background(), ToolContext{
		ChatID:   "G_AVATAR",
		Mode:     "group",
		IsMaster: false,
		UserID:   20000001,
	}, "set_qq_avatar", fmt.Sprintf(`{"image_path":%q}`, idxTag))
	if rNonMaster.Success || rNonMaster.Error != "forbidden" {
		t.Fatalf("expected forbidden for non-master set_qq_avatar, got %+v", rNonMaster)
	}

	// 2. 主人缺参 -> missing_image_path
	rEmpty := reg.Execute(context.Background(), ToolContext{
		ChatID:   "G_AVATAR",
		Mode:     "group",
		IsMaster: true,
		UserID:   10000001,
	}, "set_qq_avatar", `{}`)
	if rEmpty.Success || rEmpty.Error != "missing_image_path" {
		t.Fatalf("expected missing_image_path, got %+v", rEmpty)
	}

	// 3. 主人传白名单外路径 -> 拒绝
	rOutside := reg.Execute(context.Background(), ToolContext{
		ChatID:   "G_AVATAR",
		Mode:     "group",
		IsMaster: true,
		UserID:   10000001,
	}, "set_qq_avatar", `{"image_path":"configs/config.yaml"}`)
	if rOutside.Success {
		t.Fatalf("expected configs/config.yaml rejected, got %+v", rOutside)
	}

	// 4. 主人传非图片文件 -> invalid_image_ext
	rTxt := reg.Execute(context.Background(), ToolContext{
		ChatID:   "G_AVATAR",
		Mode:     "group",
		IsMaster: true,
		UserID:   10000001,
	}, "set_qq_avatar", `{"image_path":"output/note.txt"}`)
	if rTxt.Success || rTxt.Error != "invalid_image_ext" {
		t.Fatalf("expected invalid_image_ext, got %+v", rTxt)
	}

	// 5. 主人传合法 [img:XXX] 索引 -> 通过所有校验并进入 sandbox_mode
	rValid := reg.Execute(context.Background(), ToolContext{
		ChatID:   "G_AVATAR",
		Mode:     "group",
		IsMaster: true,
		UserID:   10000001,
	}, "set_qq_avatar", fmt.Sprintf(`{"image_path":%q}`, idxTag))
	if rValid.Success || rValid.Error != "sandbox_mode" || !strings.Contains(rValid.Content, "new_avatar.png") {
		t.Fatalf("expected sandbox_mode with resolved new_avatar.png, got %+v", rValid)
	}
}

func TestReminderMidTurnSpeakerSync(t *testing.T) {
	dir := t.TempDir()
	st, err := memory.Open(filepath.Join(dir, "midturn_rem.db"), nil, "幽夜")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	cfg := config.Default()
	cfg.Target.QQ = 10000001
	reg := NewRegistry()
	RegisterActionTools(reg, ActionDeps{
		Config:      cfg,
		Memory:      st,
		ProjectRoot: dir,
		NoNapCat:    false,
	})

	// 构造假 LLM 服务：
	// 第 1 轮先调用 list_reminders（触发 OnMidTurnDrain 注入中途新群友 33333333），
	// 第 2 轮同时调用：a) 给中途新群友 33333333 设提醒（应放行）；b) 尝试借主人权限给陌生 QQ 99999999 设提醒（应被降权拦截为本人）
	var round int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		round++
		w.Header().Set("Content-Type", "application/json")
		switch round {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"message": map[string]any{
						"role":    "assistant",
						"content": "",
						"tool_calls": []map[string]any{{
							"id":   "call_1",
							"type": "function",
							"function": map[string]any{
								"name":      "set_reminder",
								"arguments": `{"action":"list"}`,
							},
						}},
					},
				}},
			})
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"message": map[string]any{
						"role":    "assistant",
						"content": "",
						"tool_calls": []map[string]any{
							{
								"id":   "call_2a",
								"type": "function",
								"function": map[string]any{
									"name":      "set_reminder",
									"arguments": `{"action":"add","delay_seconds":600,"message":"中途群友提醒","target_user_id":"33333333"}`,
								},
							},
							{
								"id":   "call_2b",
								"type": "function",
								"function": map[string]any{
									"name":      "set_reminder",
									"arguments": `{"action":"add","delay_seconds":600,"message":"尝试越权","target_user_id":"99999999"}`,
								},
							},
						},
					},
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"message": map[string]any{
						"role":    "assistant",
						"content": "都记好啦～",
					},
				}},
			})
		}
	}))
	defer srv.Close()

	cfg.API.LLMBaseURL = srv.URL
	cfg.API.LLMAPIKey = "test-key"
	cfg.Model.LLM = "test-model"
	client := llm.NewClient(cfg)

	batchUIDs := []int64{10000001}
	batchHasNonMaster := false
	primaryUID := int64(10000001)
	drained := false

	_, _, err = RunLoopWithHooks(
		context.Background(), client, reg,
		ToolContext{
			ChatID:            "1057020972",
			Mode:              "group",
			IsMaster:          true,
			BatchHasNonMaster: batchHasNonMaster,
			UserID:            primaryUID,
			BatchUserIDs:      append([]int64(nil), batchUIDs...),
		},
		[]llm.ChatMessage{{Role: "user", Content: "查一下提醒"}},
		5, nil,
		LoopHooks{
			OnMidTurnDrain: func() string {
				if drained {
					return ""
				}
				drained = true
				batchUIDs = append(batchUIDs, 33333333)
				batchHasNonMaster = true
				primaryUID = 33333333
				return "中途群友(33333333)：幽夜十分钟后提醒我"
			},
			SyncToolContext: func(tc *ToolContext) {
				tc.BatchHasNonMaster = batchHasNonMaster
				tc.UserID = primaryUID
				tc.BatchUserIDs = append([]int64(nil), batchUIDs...)
			},
		},
	)
	if err != nil {
		t.Fatalf("RunLoopWithHooks failed: %v", err)
	}

	rems, err := st.ListPendingReminders("1057020972", 10)
	if err != nil || len(rems) != 2 {
		t.Fatalf("expected 2 reminders saved, got len=%d err=%v", len(rems), err)
	}
	byMsg := map[string]int64{}
	for _, r := range rems {
		byMsg[r.Message] = r.CreatorUserID
	}
	if byMsg["中途群友提醒"] != 33333333 {
		t.Fatalf("expected mid-turn speaker 33333333 preserved, got %d", byMsg["中途群友提醒"])
	}
	if byMsg["尝试越权"] == 99999999 {
		t.Fatalf("expected stranger 99999999 blocked after non-master joined mid-turn, got 99999999")
	}
}
