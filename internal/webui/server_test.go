package webui

import (
	"bytes"
	"context"
	"encoding/json"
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
	"AstrumYouye/internal/pipeline"
)

func newTestServer(t *testing.T) (*Server, *config.Config, string) {
	t.Helper()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "configs")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.WriteFile(filepath.Join(cfgDir, "webui.json"), []byte(`{"username":"astrbot","password":"secret123","session_ttl":3600}`), 0o600)
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	_ = os.WriteFile(cfgPath, []byte("robot_name: 幽夜\napi:\n  llm_api_key: sk-supersecret12345678\n"), 0o600)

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
		Decision:          pipeline.NewDecisionEngine(cfg),
		Maid:              maid.NewHarnessClient(filepath.Join(tmp, "tasks", "dsh")),
		Logs:              logs,
		Snapshots:         snaps,
		IsNapCatConnected: func() bool { return true },
		RunSandbox: func(_ context.Context, req SandboxRequest) (SandboxResponse, error) {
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
	srv, cfg, _ := newTestServer(t)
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

	// 3. 对话沙盒接口
	reqSB := httptest.NewRequest(http.MethodPost, "/api/sandbox/send", bytes.NewBufferString(`{"message":"晚安幽夜"}`))
	reqSB.AddCookie(cookie)
	recSB := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recSB, reqSB)
	if recSB.Code != http.StatusOK || !strings.Contains(recSB.Body.String(), "收到：晚安幽夜") {
		t.Fatalf("sandbox failed: %d %s", recSB.Code, recSB.Body.String())
	}

	// 4. QQ 空间自主开关接口（默认全部开启，POST 热切换立即生效并落盘）
	reqQZGet := httptest.NewRequest(http.MethodGet, "/api/qzone/settings", nil)
	reqQZGet.AddCookie(cookie)
	recQZGet := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recQZGet, reqQZGet)
	if recQZGet.Code != http.StatusOK || !strings.Contains(recQZGet.Body.String(), `"auto_publish_mood":true`) {
		t.Fatalf("qzone default settings should be enabled, got %d %s", recQZGet.Code, recQZGet.Body.String())
	}

	reqQZSet := httptest.NewRequest(http.MethodPost, "/api/qzone/settings", bytes.NewBufferString(`{"auto_publish_mood":false,"auto_comment_friends":false}`))
	reqQZSet.AddCookie(cookie)
	recQZSet := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recQZSet, reqQZSet)
	if recQZSet.Code != http.StatusOK || cfg.GetQZoneConfig().AutoPublishMood || cfg.GetQZoneConfig().AutoCommentFriends || !cfg.GetQZoneConfig().Enabled {
		t.Fatalf("qzone live toggle failed: %d %s cfg=%+v", recQZSet.Code, recQZSet.Body.String(), cfg.GetQZoneConfig())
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
