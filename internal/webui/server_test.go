package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/llm"
	"AstrumYouye/internal/maid"
	"AstrumYouye/internal/memory"
	"AstrumYouye/internal/pipeline"
)

func newTestServer(t *testing.T) (*Server, *config.Config, string) {
	t.Helper()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "configs")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.WriteFile(filepath.Join(cfgDir, "webui.json"), []byte(`{"username":"astrbot","password":"secret123","session_ttl":3600}`), 0o600)
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	_ = os.WriteFile(cfgPath, []byte("robot_name: 幽夜\napi:\n  llm_api_key: sk-supersecret12345678\nmodel:\n  llm: gemini-4-hydrogen-xhigh\nconnection:\n  ws_url: ws://127.0.0.1:3100\ntarget:\n  qq: 100000001\n"), 0o600)

	cfg := config.Default()
	cfg.Model.LLM = "gemini-4-hydrogen-xhigh"
	cfg.Model.Backup = "deepseek-flash"

	snaps := NewSnapshotStore(10)
	snaps.Record("1057020972", "group", "qq", "main",
		[]llm.ChatMessage{{Role: "system", Content: "static"}, {Role: "user", Content: "hello sk-abc1234567890xyz"}},
		llm.ChatResult{
			Model:         "gemini-4-hydrogen-xhigh",
			Content:       "主人好呀",
			TTFT:          1200 * time.Millisecond,
			TotalDuration: 2100 * time.Millisecond,
			Usage: llm.Usage{
				PromptTokens:     1000,
				CompletionTokens: 20,
				PromptCacheHit:   850,
			},
		},
	)

	logs := NewLogBroadcaster(50)
	_, _ = logs.Write([]byte("[LLM] 测试日志 sk-mysecretkey12345678\n"))

	srv := NewServer(Deps{
		Config:            cfg,
		ConfigPath:        cfgPath,
		ConfigDir:         cfgDir,
		ProjectRoot:       tmp,
		Decision:          pipeline.NewDecisionEngine(cfg),
		Maid:              maid.NewHarnessClient(filepath.Join(tmp, "tasks", "dsh")),
		Logs:              logs,
		Snapshots:         snaps,
		IsNapCatConnected: func() bool { return true },
		RunSandbox: func(_ context.Context, req SandboxRequest) (SandboxResponse, error) {
			if req.ChatID != "webui_sandbox" {
				return SandboxResponse{}, fmt.Errorf("unexpected sandbox chat_id: %s", req.ChatID)
			}
			return SandboxResponse{Reply: "收到：" + req.Message, Model: cfg.Model.LLM, CacheHitPct: 88.5}, nil
		},
	})
	return srv, cfg, tmp
}

func loginCookie(t *testing.T, srv *Server) *http.Cookie {
	t.Helper()
	body := bytes.NewBufferString(`{"username":"astrbot","password":"secret123"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/login", body)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatalf("expected session cookie")
	}
	return cookies[0]
}

func TestWebUIAuthAndEmbeddedIndex(t *testing.T) {
	srv, _, _ := newTestServer(t)

	// 1. 首页内嵌 HTML 可直接返回
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "AstrumYouye") {
		t.Fatalf("expected embedded index html, got %d", rec.Code)
	}

	// 2. 未登录访问受保护接口返回 401
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/overview", nil))
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when unauthenticated, got %d", rec2.Code)
	}

	// 3. 登录后可读取概览与 KV-Cache 统计
	cookie := loginCookie(t, srv)
	req := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
	req.AddCookie(cookie)
	rec3 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec3, req)
	if rec3.Code != http.StatusOK {
		t.Fatalf("overview failed: %d %s", rec3.Code, rec3.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec3.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["bot_name"] != "幽夜" {
		t.Fatalf("unexpected bot_name: %v", payload["bot_name"])
	}
}

func TestWebUIModelSwitchRedactionAndSandbox(t *testing.T) {
	srv, cfg, tmp := newTestServer(t)
	cookie := loginCookie(t, srv)

	// 1. 一键热切模型
	req := httptest.NewRequest(http.MethodPost, "/api/model/switch", bytes.NewBufferString(`{"profile":"toggle"}`))
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || cfg.ActiveProfile() != "backup" {
		t.Fatalf("expected backup profile after toggle, got code=%d profile=%s", rec.Code, cfg.ActiveProfile())
	}

	// 2. 原始 YAML 与日志脱敏校验
	reqCfg := httptest.NewRequest(http.MethodGet, "/api/config/raw", nil)
	reqCfg.AddCookie(cookie)
	recCfg := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recCfg, reqCfg)
	if strings.Contains(recCfg.Body.String(), "sk-supersecret") {
		t.Fatalf("config raw leaked secret: %s", recCfg.Body.String())
	}

	reqLog := httptest.NewRequest(http.MethodGet, "/api/logs", nil)
	reqLog.AddCookie(cookie)
	recLog := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recLog, reqLog)
	if strings.Contains(recLog.Body.String(), "sk-mysecretkey") {
		t.Fatalf("logs leaked secret: %s", recLog.Body.String())
	}

	// 3. 对话沙盒接口 + 越权 chat_id 强制锁回 webui_sandbox
	reqSB := httptest.NewRequest(http.MethodPost, "/api/sandbox/send", bytes.NewBufferString(`{"chat_id":"1057020972","message":"晚安幽夜"}`))
	reqSB.AddCookie(cookie)
	recSB := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recSB, reqSB)
	if recSB.Code != http.StatusOK || !strings.Contains(recSB.Body.String(), "收到：晚安幽夜") {
		t.Fatalf("sandbox failed: %d %s", recSB.Code, recSB.Body.String())
	}

	// 3b. YAML 源码保存含 ***REDACTED*** 时保留磁盘真实密钥不损坏
	reqSaveRaw := httptest.NewRequest(http.MethodPost, "/api/config/raw", bytes.NewBufferString(`{"content":"robot_name: 新幽夜\napi:\n  llm_api_key: \"***REDACTED***\"\nmodel:\n  llm: gemini-4-hydrogen-xhigh\nconnection:\n  ws_url: ws://127.0.0.1:3100\ntarget:\n  qq: 100000001\n"}`))
	reqSaveRaw.AddCookie(cookie)
	recSaveRaw := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recSaveRaw, reqSaveRaw)
	if recSaveRaw.Code != http.StatusOK {
		t.Fatalf("save raw config failed: %d %s", recSaveRaw.Code, recSaveRaw.Body.String())
	}
	reqCfgAfter, _ := os.ReadFile(filepath.Join(tmp, "configs", "config.yaml"))
	if !strings.Contains(string(reqCfgAfter), "sk-supersecret12345678") || !strings.Contains(string(reqCfgAfter), "新幽夜") {
		t.Fatalf("expected redacted key preserved and robot_name updated, got:\n%s", string(reqCfgAfter))
	}

	// 4. QQ 空间自主开关接口（默认全部开启，POST 热切换立即生效并落盘）
	reqQZGet := httptest.NewRequest(http.MethodGet, "/api/qzone/settings", nil)
	reqQZGet.AddCookie(cookie)
	recQZGet := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recQZGet, reqQZGet)
	if recQZGet.Code != http.StatusOK || !strings.Contains(recQZGet.Body.String(), `"auto_publish_mood":true`) {
		t.Fatalf("qzone default settings should be enabled, got %d %s", recQZGet.Code, recQZGet.Body.String())
	}

	reqQZSet := httptest.NewRequest(http.MethodPost, "/api/qzone/settings", bytes.NewBufferString(`{"auto_publish_mood":false,"auto_comment_friends":false,"max_daily_posts":0}`))
	reqQZSet.AddCookie(cookie)
	recQZSet := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recQZSet, reqQZSet)
	if recQZSet.Code != http.StatusOK || cfg.GetQZoneConfig().AutoPublishMood || cfg.GetQZoneConfig().AutoCommentFriends || !cfg.GetQZoneConfig().Enabled || cfg.GetQZoneConfig().MaxDailyPosts != 0 {
		t.Fatalf("qzone live toggle failed: %d %s cfg=%+v", recQZSet.Code, recQZSet.Body.String(), cfg.GetQZoneConfig())
	}

	// 4b. 配置 schema 默认 search.provider 为 tavily，结构化保存后可热切到 tavily_only 并落盘
	reqSch := httptest.NewRequest(http.MethodGet, "/api/config/schema", nil)
	reqSch.AddCookie(cookie)
	recSch := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recSch, reqSch)
	if recSch.Code != http.StatusOK || !strings.Contains(recSch.Body.String(), `"search.provider":"tavily"`) || !strings.Contains(recSch.Body.String(), `"value":"tavily_only"`) {
		t.Fatalf("expected search.provider schema options & default tavily, got %d %s", recSch.Code, recSch.Body.String())
	}
	reqSaveSearch := httptest.NewRequest(http.MethodPost, "/api/config/structured", bytes.NewBufferString(`{"values":{"search.provider":"tavily_only"}}`))
	reqSaveSearch.AddCookie(cookie)
	recSaveSearch := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recSaveSearch, reqSaveSearch)
	if recSaveSearch.Code != http.StatusOK || cfg.GetSearchConfig().Provider != "tavily_only" {
		t.Fatalf("expected search.provider live update to tavily_only, got code=%d body=%s cur=%s", recSaveSearch.Code, recSaveSearch.Body.String(), cfg.GetSearchConfig().Provider)
	}

	// 5. 手机端 PWA manifest 与 SVG 图标端点
	recMan := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recMan, httptest.NewRequest(http.MethodGet, "/manifest.webmanifest", nil))
	if recMan.Code != http.StatusOK || !strings.Contains(recMan.Body.String(), `"display":"standalone"`) {
		t.Fatalf("manifest failed: %d %s", recMan.Code, recMan.Body.String())
	}
	recIcon := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recIcon, httptest.NewRequest(http.MethodGet, "/icon.svg", nil))
	if recIcon.Code != http.StatusOK || !strings.Contains(recIcon.Body.String(), "<svg") {
		t.Fatalf("icon.svg failed: %d", recIcon.Code)
	}
}

func TestWebUIStickerUploadAndMetadataUpdate(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "configs")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.WriteFile(filepath.Join(cfgDir, "webui.json"), []byte(`{"username":"astrbot","password":"secret123","session_ttl":3600}`), 0o600)

	visionCalls := 0
	mockVision := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		visionCalls++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{
					"message": map[string]any{
						"content": "```json\n{\"description\":\"黑发小恶魔捂嘴偷笑眨眼\",\"emotion\":\"开心\",\"usage_scenarios\":[\"吃瓜看戏\",\"调侃群友\"],\"tags\":[\"小恶魔\",\"偷笑\"]}\n```",
					},
				},
			},
		})
	}))
	defer mockVision.Close()

	cfg := config.Default()
	cfg.API.ImageProcessURL = mockVision.URL + "/v1"
	cfg.API.ImageProcessAPIKey = "sk-vision-test"
	cfg.Model.Vision = "mock-vision"

	mem, err := memory.Open(filepath.Join(tmp, "memory.db"), nil)
	if err != nil {
		t.Fatalf("open memory: %v", err)
	}
	defer mem.Close()

	srv := NewServer(Deps{
		Config:      cfg,
		ConfigPath:  filepath.Join(cfgDir, "config.yaml"),
		ConfigDir:   cfgDir,
		ProjectRoot: tmp,
		Memory:      mem,
	})
	cookie := loginCookie(t, srv)

	// 最小合法 1x1 PNG 魔数与头（供 DetectContentType 识别为 image/png）
	pngBytes := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4, 0x89,
		0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4E, 0x44,
		0xAE, 0x42, 0x60, 0x82,
	}

	buildUploadReq := func(files map[string][]byte) *http.Request {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		for name, content := range files {
			fw, wErr := mw.CreateFormFile("files", name)
			if wErr != nil {
				t.Fatal(wErr)
			}
			_, _ = io.Copy(fw, bytes.NewReader(content))
		}
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/stickers/upload", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.AddCookie(cookie)
		return req
	}

	// 1. 一次传两张（1张合法 PNG + 1张非法伪装图片），验证部分成功与精确报告
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, buildUploadReq(map[string][]byte{
		"smile.png": pngBytes,
		"fake.png":  []byte("not an image at all"),
	}))
	if rec.Code != http.StatusOK {
		t.Fatalf("upload failed status=%d body=%s", rec.Code, rec.Body.String())
	}
	var upResp struct {
		OK      bool             `json:"ok"`
		OKCount int              `json:"ok_count"`
		Total   int              `json:"total"`
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &upResp); err != nil {
		t.Fatal(err)
	}
	if upResp.OK || upResp.Total != 2 || upResp.OKCount != 1 || visionCalls != 1 {
		t.Fatalf("unexpected mixed upload result: %+v visionCalls=%d", upResp, visionCalls)
	}

	// 2. 相同图片再传一次，验证 MD5 去重与全成功 ok=true（不再触发视觉接口）
	recDup := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recDup, buildUploadReq(map[string][]byte{
		"smile_again.png": pngBytes,
	}))
	if recDup.Code != http.StatusOK {
		t.Fatalf("dup upload failed: %d %s", recDup.Code, recDup.Body.String())
	}
	var dupResp struct {
		OK      bool `json:"ok"`
		OKCount int  `json:"ok_count"`
		Total   int  `json:"total"`
	}
	_ = json.Unmarshal(recDup.Body.Bytes(), &dupResp)
	if !dupResp.OK || dupResp.OKCount != 1 || dupResp.Total != 1 || visionCalls != 1 {
		t.Fatalf("expected deduplicated ok without extra vision call: %+v visionCalls=%d", dupResp, visionCalls)
	}

	// 3. 查询并修改 tags + usage_scenarios 后持久化验证
	rows, err := mem.ListStickers("all", 20)
	if err != nil || len(rows) != 1 {
		t.Fatalf("expected 1 sticker in store, got %v len=%d", err, len(rows))
	}
	if rows[0].Emotion != "开心" || rows[0].Description != "黑发小恶魔捂嘴偷笑眨眼" {
		t.Fatalf("unexpected tagged sticker: %+v", rows[0])
	}
	updBody := bytes.NewBufferString(`{"id":"` + rows[0].ID + `","emotion":"撒娇","description":"手动修正描述","tags":["新标签"],"usage_scenarios":["新场景"]}`)
	reqUpd := httptest.NewRequest(http.MethodPost, "/api/stickers/update", updBody)
	reqUpd.AddCookie(cookie)
	recUpd := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recUpd, reqUpd)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("update failed: %d %s", recUpd.Code, recUpd.Body.String())
	}
	rows2, _ := mem.ListStickers("all", 20)
	if len(rows2) != 1 || rows2[0].Emotion != "撒娇" || len(rows2[0].Tags) != 1 || rows2[0].Tags[0] != "新标签" || len(rows2[0].Scenarios) != 1 || rows2[0].Scenarios[0] != "新场景" {
		t.Fatalf("sticker metadata update not persisted: %+v", rows2)
	}
}


func TestWebUIPromptsReturnsRealDefaultTemplates(t *testing.T) {
	tmp := t.TempDir()
	_ = os.WriteFile(filepath.Join(tmp, "webui.json"), []byte(`{"username":"astrbot","password":"secret123","session_ttl":3600}`), 0o600)
	cfg := config.Default()
	cfg.RobotName = "幽夜"
	cfg.MasterName = "测试主人"
	srv := NewServer(Deps{
		Config:      cfg,
		ConfigDir:   tmp,
		ProjectRoot: tmp,
	})
	cookie := loginCookie(t, srv)

	req := httptest.NewRequest(http.MethodGet, "/api/prompts", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/prompts status=%d body=%s", rec.Code, rec.Body.String())
	}
	var parsed struct {
		OK       bool `json:"ok"`
		Segments []struct {
			Key           string `json:"key"`
			Text          string `json:"text"`
			Default       string `json:"default"`
			DefaultLength int    `json:"default_length"`
		} `json:"segments"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil || !parsed.OK || len(parsed.Segments) != 6 {
		t.Fatalf("unexpected prompts response: %s", rec.Body.String())
	}
	wantSub := map[string]string{
		"base":                "身份与背景",
		"yuki_group":          "QQ群聊",
		"yuki_private":        "当前场景：私聊",
		"yuki_master_private": "当前场景：主人私聊",
		"ice_break":           "破冰模式指令",
		"summary":             "写一篇 200 字以内的日记",
	}
	for _, seg := range parsed.Segments {
		if strings.Contains(seg.Text, "内置默认模板") || seg.DefaultLength < 100 {
			t.Fatalf("prompt %q still placeholder or too short: len=%d text=%q", seg.Key, seg.DefaultLength, seg.Text)
		}
		if sub, ok := wantSub[seg.Key]; ok && !strings.Contains(seg.Default, sub) {
			t.Fatalf("prompt %q missing expected content %q", seg.Key, sub)
		}
	}
}

func TestProfileEditQQAndSyncGroupMembers(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "configs")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.WriteFile(filepath.Join(cfgDir, "webui.json"), []byte(`{"username":"astrbot","password":"secret123","session_ttl":3600}`), 0o600)

	mem, err := memory.Open(filepath.Join(tmp, "memory.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()

	_ = mem.UpsertProfile(memory.UserProfile{
		ProfileKey:  "group:999001:alias:卡咔",
		UserID:      "alias:卡咔",
		Scope:       "group:999001",
		PrimaryName: "卡咔",
		Preferences: []string{"喝拿铁"},
	})
	_ = mem.UpsertProfile(memory.UserProfile{
		ProfileKey:  "group:999001:alias:小雪",
		UserID:      "alias:小雪",
		Scope:       "group:999001",
		PrimaryName: "小雪",
	})

	cfg := config.Default()
	cfg.Target.Groups = []int64{999001}
	srv := NewServer(Deps{
		Config:      cfg,
		ConfigDir:   cfgDir,
		ProjectRoot: tmp,
		Memory:      mem,
		GetGroupMembers: func(_ context.Context, groupID int64, _ bool) ([]memory.GroupMemberSeed, error) {
			if groupID != 999001 {
				return nil, nil
			}
			return []memory.GroupMemberSeed{
				{UserID: "10086001", Card: "卡咔", Nickname: "Kaka"},
				{UserID: "10086002", Card: "小雪", Nickname: "Snow"},
				{UserID: "10086003", Card: "新成员阿喵", Nickname: "Meow"},
			}, nil
		},
	})
	cookie := loginCookie(t, srv)

	// 1. GET /api/profiles 应把 alias: 识别为 pending_qq=true
	reqList := httptest.NewRequest(http.MethodGet, "/api/profiles?scope=group:999001", nil)
	reqList.AddCookie(cookie)
	recList := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recList, reqList)
	if recList.Code != http.StatusOK || !strings.Contains(recList.Body.String(), `"pending_qq":true`) {
		t.Fatalf("expected pending_qq=true for alias profile, got %d %s", recList.Code, recList.Body.String())
	}

	// 2. 通过 upsert 编辑弹窗把 alias:卡咔 改成真实 QQ 10086001
	editBody := `{"action":"upsert","orig_scope":"group:999001","orig_user_id":"alias:卡咔","scope":"group:999001","user_id":"10086001","primary_name":"卡咔","preferences":"喝拿铁\n爱听歌"}`
	reqEdit := httptest.NewRequest(http.MethodPost, "/api/profiles", strings.NewReader(editBody))
	reqEdit.AddCookie(cookie)
	recEdit := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recEdit, reqEdit)
	if recEdit.Code != http.StatusOK || !strings.Contains(recEdit.Body.String(), `"ok":true`) {
		t.Fatalf("upsert migrate failed: %d %s", recEdit.Code, recEdit.Body.String())
	}
	if _, stillOld := mem.FindProfile("group:999001", "alias:卡咔"); stillOld {
		t.Fatalf("old alias:卡咔 should be deleted after QQ update")
	}
	if p, ok := mem.FindProfile("group:999001", "10086001"); !ok || len(p.Preferences) != 2 {
		t.Fatalf("expected migrated profile 10086001 with 2 preferences, got %+v", p)
	}

	// 3. GET /api/profiles/group_members 拉取群成员
	reqMem := httptest.NewRequest(http.MethodGet, "/api/profiles/group_members?scope=group:999001", nil)
	reqMem.AddCookie(cookie)
	recMem := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recMem, reqMem)
	if recMem.Code != http.StatusOK || !strings.Contains(recMem.Body.String(), "10086003") {
		t.Fatalf("group_members failed: %d %s", recMem.Code, recMem.Body.String())
	}

	// 4. POST action=sync_group_members 应自动把 alias:小雪 绑定为 10086002，并新建 10086003
	syncBody := `{"action":"sync_group_members","scope":"group:999001","create_missing":true}`
	reqSync := httptest.NewRequest(http.MethodPost, "/api/profiles", strings.NewReader(syncBody))
	reqSync.AddCookie(cookie)
	recSync := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recSync, reqSync)
	if recSync.Code != http.StatusOK || !strings.Contains(recSync.Body.String(), `"matched_count":1`) || !strings.Contains(recSync.Body.String(), `"created_count":1`) {
		t.Fatalf("sync_group_members unexpected response: %d %s", recSync.Code, recSync.Body.String())
	}
	if _, ok := mem.FindProfile("group:999001", "10086002"); !ok {
		t.Fatalf("expected alias:小雪 synced to 10086002")
	}
	if p3, ok := mem.FindProfile("group:999001", "10086003"); !ok || p3.PrimaryName != "新成员阿喵" {
		t.Fatalf("expected new member 10086003 created, got %+v", p3)
	}
}

func TestConfigStructuredLargeQQIntList(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "configs")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.WriteFile(filepath.Join(cfgDir, "webui.json"), []byte(`{"username":"astrbot","password":"secret123","session_ttl":3600}`), 0o600)
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	_ = os.WriteFile(cfgPath, []byte("robot_name: 幽夜\nmaster_name: 主人\nconnection:\n  qq: 10001\napi:\n  llm_base_url: http://127.0.0.1:8317/v1\nmodel:\n  llm: gemini-helium-medium\ntarget:\n  groups:\n    - 100000001\n  whitelist:\n    - 3000000001\n"), 0o644)

	srv := NewServer(Deps{
		Config:      config.Default(),
		ConfigPath:  cfgPath,
		ConfigDir:   cfgDir,
		ProjectRoot: tmp,
	})
	cookie := loginCookie(t, srv)

	// 1. 混合 10 位 JSON 数字（Unmarshal 为 float64，旧代码会变成 3.000000001e+09 报错）与字符串 QQ 号，必须成功保存为整数
	body := `{"values":{"target.whitelist":[3000000001, 3000000002, "2000000003"]}}`
	req := httptest.NewRequest(http.MethodPost, "/api/config/structured", strings.NewReader(body))
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("expected structured save ok for 10-digit QQ list, got %d %s", rec.Code, rec.Body.String())
	}
	saved, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(saved), "3000000001") || !strings.Contains(string(saved), "2000000003") || strings.Contains(string(saved), "e+09") {
		t.Fatalf("saved yaml corrupted large QQ ints: %s", string(saved))
	}

	// 2. 真正的小数或非法字符仍必须被拦截
	badBody := `{"values":{"target.whitelist":[3000000001, 123.45]}}`
	reqBad := httptest.NewRequest(http.MethodPost, "/api/config/structured", strings.NewReader(badBody))
	reqBad.AddCookie(cookie)
	recBad := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for float item in list_int, got %d %s", recBad.Code, recBad.Body.String())
	}
}
