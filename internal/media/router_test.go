package media

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/llm"
)

type fakeAnalyzer struct {
	cache    map[string]string
	imgCalls atomic.Int32
	audCalls atomic.Int32
	vidCalls atomic.Int32
}

func (f *fakeAnalyzer) LookupImageCache(hash string) (string, bool) {
	v, ok := f.cache[hash]
	return v, ok
}
func (f *fakeAnalyzer) DescribeImage(_ context.Context, img ImageItem) (string, error) {
	f.imgCalls.Add(1)
	time.Sleep(40 * time.Millisecond)
	return "转写-" + img.Index, nil
}
func (f *fakeAnalyzer) TranscribeAudio(_ context.Context, _ MediaItem) (string, error) {
	f.audCalls.Add(1)
	return "主人发了一段语音", nil
}
func (f *fakeAnalyzer) AnalyzeVideo(_ context.Context, _ MediaItem) (string, error) {
	f.vidCalls.Add(1)
	return "小猫转圈短视频", nil
}

func TestCapabilityRoutingAcrossModels(t *testing.T) {
	baseMsgs := []llm.ChatMessage{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "旧轮图"},
		{Role: "assistant", Content: "嗯"},
		{Role: "user", Content: "最新双图+音视频"},
	}
	turns := []TurnMedia{
		{
			MessageIndex: 1,
			Images: []ImageItem{
				{Index: "old1", Data: []byte("img1"), Mime: "image/jpeg"},
				{Index: "old2", Data: []byte("img2"), Mime: "image/jpeg"},
			},
		},
		{
			MessageIndex: 3,
			Images: []ImageItem{
				{Index: "new1", Data: []byte("img3"), Mime: "image/jpeg"},
				{Index: "new2", Data: []byte("img4"), Mime: "image/jpeg"},
			},
			Media: []MediaItem{
				{Kind: "audio", Data: []byte("mp3"), Mime: "audio/mp3"},
				{Kind: "video", Data: []byte("mp4"), Mime: "video/mp4"},
			},
		},
	}

	// 1. Gemini（全模态）+ 限额 2 张图：逆序分配保证最新轮 2 张原生图不被旧轮挤占，音视频也原生直传
	an1 := &fakeAnalyzer{cache: map[string]string{}}
	r := NewRouter(2, 4, an1)
	gemOut := r.ApplyCapabilities(context.Background(), baseMsgs, turns, config.ModelCapabilities{
		NativeVision: true, NativeAudio: true, NativeVideo: true,
	})
	latestBlocks, ok := gemOut[3].Content.([]map[string]any)
	if !ok || len(latestBlocks) != 5 { // 1 text + 2 image_url + 1 input_audio + 1 video
		t.Fatalf("gemini latest turn expected 5 multimodal blocks, got %#v", gemOut[3].Content)
	}
	if an1.audCalls.Load() != 0 || an1.vidCalls.Load() != 0 {
		t.Fatalf("gemini native media should NOT trigger secondary audio/video analysis")
	}
	// 旧轮超额自动并发转写
	oldStr, _ := gemOut[1].Content.(string)
	if !strings.Contains(oldStr, "转写-old1") || !strings.Contains(oldStr, "转写-old2") {
		t.Fatalf("expected old over-budget images transcribed, got %q", oldStr)
	}

	// 2. DeepSeek（支持原生识图，不支持原生音视频）：图片原生直传，仅音视频走二次解析
	an2 := &fakeAnalyzer{cache: map[string]string{}}
	r2 := NewRouter(4, 4, an2)
	dsOut := r2.ApplyCapabilities(context.Background(), baseMsgs, turns, config.ModelCapabilities{
		NativeVision: true, NativeAudio: false, NativeVideo: false,
	})
	dsBlocks, ok := dsOut[3].Content.([]map[string]any)
	if !ok || len(dsBlocks) != 3 { // 1 text + 2 image_url
		t.Fatalf("deepseek latest turn expected 3 blocks (text + 2 native images), got %#v", dsOut[3].Content)
	}
	if an2.imgCalls.Load() != 0 || an2.audCalls.Load() != 1 || an2.vidCalls.Load() != 1 {
		t.Fatalf("deepseek should skip image OCR and run audio+video fallback: img=%d aud=%d vid=%d",
			an2.imgCalls.Load(), an2.audCalls.Load(), an2.vidCalls.Load())
	}
	txtBlock, _ := dsBlocks[0]["text"].(string)
	if !strings.Contains(txtBlock, "主人发了一段语音") || !strings.Contains(txtBlock, "小猫转圈短视频") {
		t.Fatalf("expected audio+video notes injected for deepseek, got %q", txtBlock)
	}
}

func TestAnalyzeMediaThreeTierChannelRouting(t *testing.T) {
	var v1betaFail atomic.Bool
	var v1betaHits atomic.Int32
	var openaiHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/v1beta/models/") {
			v1betaHits.Add(1)
			if v1betaFail.Load() {
				http.Error(w, "v1beta disabled", http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []map[string]any{
					{"content": map[string]any{
						"parts": []map[string]any{{"text": "原生视频内容：一只黑猫在打滚"}},
					}},
				},
			})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			openaiHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{"message": map[string]any{"content": "OpenAI兼容视频内容：一只橘猫在跳"}},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cfg := config.Default()
	an := NewVisionFallbackAnalyzer(cfg)
	route := config.ModelRoute{
		Profile: "main",
		Model:   "gemini-test",
		BaseURL: srv.URL + "/v1",
		APIKey:  "sk-test",
		Capabilities: config.ModelCapabilities{
			NativeVision: true,
			NativeAudio:  true,
			NativeVideo:  true,
		},
	}

	// Tier 1: Gemini 原生 v1beta 成功
	txt, ch, err := an.AnalyzeMedia(context.Background(), MediaItem{Kind: "video", Mime: "video/mp4", Data: []byte("vid-1")}, route)
	if err != nil || ch != "Gemini原生(v1beta)" || !strings.Contains(txt, "黑猫") {
		t.Fatalf("tier 1 expected Gemini原生(v1beta), got txt=%q ch=%q err=%v", txt, ch, err)
	}
	// 同视频命中缓存，保留渠道名且不重复请求
	txt2, ch2, err := an.AnalyzeMedia(context.Background(), MediaItem{Kind: "video", Mime: "video/mp4", Data: []byte("vid-1")}, route)
	if err != nil || ch2 != "Gemini原生(v1beta)·缓存" || txt2 != txt || v1betaHits.Load() != 1 {
		t.Fatalf("cache hit failed: txt=%q ch=%q hits=%d err=%v", txt2, ch2, v1betaHits.Load(), err)
	}

	// Tier 1 404 -> Tier 2: 自动回退 OpenAI 兼容多模态
	v1betaFail.Store(true)
	txt3, ch3, err := an.AnalyzeMedia(context.Background(), MediaItem{Kind: "video", Mime: "video/mp4", Data: []byte("vid-2")}, route)
	if err != nil || ch3 != "OpenAI原生兼容" || !strings.Contains(txt3, "橘猫") || openaiHits.Load() != 1 {
		t.Fatalf("tier 2 expected OpenAI原生兼容, got txt=%q ch=%q oaiHits=%d err=%v", txt3, ch3, openaiHits.Load(), err)
	}

	// 非原生线路（如切到备线 DeepSeek）：不调用原生接口
	backupRoute := route
	backupRoute.Capabilities.NativeAudio = false
	_, ch4, err := an.AnalyzeMedia(context.Background(), MediaItem{Kind: "audio", Mime: "audio/mp3", Data: []byte("aud-1")}, backupRoute)
	if err == nil || ch4 != "非原生语音" {
		t.Fatalf("expected non-native audio fallback, got ch=%q err=%v", ch4, err)
	}
}

func TestDualCoreMediaBorrowingAndSkipV1BetaForNonGemini(t *testing.T) {
	var v1betaHits atomic.Int32
	var openaiHits atomic.Int32
	var lastV1Model atomic.Value
	var lastOAIModel atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/v1beta/models/") {
			v1betaHits.Add(1)
			rest := strings.TrimPrefix(r.URL.Path, "/v1beta/models/")
			if idx := strings.Index(rest, ":"); idx > 0 {
				lastV1Model.Store(rest[:idx])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []map[string]any{
					{"content": map[string]any{
						"parts": []map[string]any{{"text": "备线Gemini原生听音/看视频结论"}},
					}},
				},
			})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			openaiHits.Add(1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if m, ok := body["model"].(string); ok {
				lastOAIModel.Store(m)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{"message": map[string]any{"content": "OpenAI原生音频结论"}},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.API.LLMBaseURL = srv.URL + "/v1"
	cfg.API.LLMAPIKey = "sk-main"
	cfg.API.BackupBaseURL = srv.URL + "/v1"
	cfg.API.BackupAPIKey = "sk-backup"
	cfg.Model.LLM = "gpt-6.3-astra"
	cfg.Model.LLMNativeVisionEnabled = true
	cfg.Model.LLMNativeMediaEnabled = false
	cfg.Model.Backup = "gemini-4-hydrogen-xhigh"
	cfg.Model.BackupNativeVisionEnabled = true
	cfg.Model.BackupNativeMediaEnabled = true

	// 1. NativeMediaRoute 双核分工断言
	visRoute, ok := cfg.NativeMediaRoute("vision")
	if !ok || visRoute.Model != "gpt-6.3-astra" {
		t.Fatalf("expected vision -> gpt-6.3-astra, got ok=%v model=%q", ok, visRoute.Model)
	}
	audRoute, ok := cfg.NativeMediaRoute("audio")
	if !ok || audRoute.Model != "gemini-4-hydrogen-xhigh" {
		t.Fatalf("expected audio -> gemini-4-hydrogen-xhigh, got ok=%v model=%q", ok, audRoute.Model)
	}
	vidRoute, ok := cfg.NativeMediaRoute("video")
	if !ok || vidRoute.Model != "gemini-4-hydrogen-xhigh" {
		t.Fatalf("expected video -> gemini-4-hydrogen-xhigh, got ok=%v model=%q", ok, vidRoute.Model)
	}

	// 2. 传入主线 (gpt-6.3-astra, NativeAudio=false, NativeVideo=false)，应自动借用备线 Gemini v1beta
	primary, _ := cfg.PrimaryAndBackupRoutes()
	an := NewVisionFallbackAnalyzer(cfg)

	txtA, chA, err := an.AnalyzeMediaWithQuestion(context.Background(), MediaItem{Kind: "audio", Mime: "audio/mp3", Data: []byte("song-1")}, primary, "尾音有没有延迟")
	if err != nil || chA != "备线Gemini原生(v1beta)" || !strings.Contains(txtA, "Gemini") {
		t.Fatalf("expected borrowed backup audio via v1beta, got txt=%q ch=%q err=%v", txtA, chA, err)
	}
	if m, _ := lastV1Model.Load().(string); m != "gemini-4-hydrogen-xhigh" {
		t.Fatalf("expected v1beta model gemini-4-hydrogen-xhigh, got %q", m)
	}

	txtV, chV, err := an.AnalyzeMediaWithQuestion(context.Background(), MediaItem{Kind: "video", Mime: "video/mp4", Data: []byte("clip-1")}, primary, "画面和配乐如何")
	if err != nil || chV != "备线Gemini原生(v1beta)" || !strings.Contains(txtV, "Gemini") {
		t.Fatalf("expected borrowed backup video via v1beta, got txt=%q ch=%q err=%v", txtV, chV, err)
	}

	// 3. A/B 双轨对比听音也应自动借用备线 Gemini
	txtCmp, chCmp, err := an.AnalyzeAudioCompare(context.Background(), []AudioCompareEntry{
		{Label: "A", Mime: "audio/mp3", Data: []byte("a1")},
		{Label: "B", Mime: "audio/mp3", Data: []byte("b1")},
	}, primary, "哪一版人声更清亮")
	if err != nil || chCmp != "备线Gemini原生多轨对比(v1beta)" || !strings.Contains(txtCmp, "Gemini") {
		t.Fatalf("expected borrowed backup A/B compare, got txt=%q ch=%q err=%v", txtCmp, chCmp, err)
	}

	// 4. 非 Gemini 原生模型（如直接给 gpt 开了 NativeAudio）应跳过 v1beta，直连 OpenAI 兼容端点
	beforeV1 := v1betaHits.Load()
	gptAudioRoute := config.ModelRoute{
		Profile: "main",
		Model:   "gpt-6.3-astra",
		BaseURL: srv.URL + "/v1",
		APIKey:  "sk-main",
		Capabilities: config.ModelCapabilities{
			NativeVision: true,
			NativeAudio:  true,
		},
	}
	txtGpt, chGpt, err := an.AnalyzeMediaWithQuestion(context.Background(), MediaItem{Kind: "audio", Mime: "audio/mp3", Data: []byte("voice-gpt")}, gptAudioRoute, "")
	if err != nil || chGpt != "OpenAI原生兼容" || !strings.Contains(txtGpt, "OpenAI") {
		t.Fatalf("expected non-gemini native audio to go straight to OpenAI, got txt=%q ch=%q err=%v", txtGpt, chGpt, err)
	}
	if v1betaHits.Load() != beforeV1 {
		t.Fatalf("expected non-gemini model to skip v1beta, hits grew from %d to %d", beforeV1, v1betaHits.Load())
	}
	if m, _ := lastOAIModel.Load().(string); m != "gpt-6.3-astra" || openaiHits.Load() != 1 {
		t.Fatalf("expected openai model gpt-6.3-astra hit=1, got model=%q hits=%d", m, openaiHits.Load())
	}
}
