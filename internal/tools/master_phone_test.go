package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"AstrumYouye/internal/llm"
)

func makeTestPhoneJPEG(t *testing.T, path string, w, h int, c color.RGBA) {
	t.Helper()
	im := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			im.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, im, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write jpeg: %v", err)
	}
}

func TestMasterPhoneToolVisionRefsBatchClipAndGuard(t *testing.T) {
	tmp := t.TempDir()
	shot := filepath.Join(tmp, "phone_test.jpg")
	makeTestPhoneJPEG(t, shot, 720, 1600, color.RGBA{30, 80, 140, 255})

	curPkg := "tv.danmaku.bili"
	var callLog []string

	reg := NewRegistry()
	registerMasterPhoneToolWithRunner(reg, ActionDeps{ProjectRoot: tmp}, func(_ context.Context, args []string) (string, string, error) {
		callLog = append(callLog, strings.Join(args, " "))
		switch args[0] {
		case "ui":
			b, _ := json.Marshal(map[string]any{
				"ok":     true,
				"pkg":    curPkg,
				"width":  1080,
				"height": 2400,
				"elements": []map[string]any{
					{"text": "同意并登录", "class": "android.widget.Button", "x": 540, "y": 1420, "clickable": true},
					{"text": "分享", "class": "android.widget.ImageView", "x": 960, "y": 1800, "clickable": true},
				},
				"texts": []string{"用户协议及隐私条款"},
			})
			return string(b), "", nil
		case "screen":
			b, _ := json.Marshal(map[string]any{"ok": true, "saved_path": shot, "size": 1024, "dims": "720x1600"})
			return string(b), "", nil
		case "tap", "tap-text", "swipe", "key", "type", "open-app":
			return `{"ok":true}`, "", nil
		case "clip":
			return `{"ok":true,"text":"【超可爱猫猫视频】 https://b23.tv/AbCdEfG 快来看看"}`, "", nil
		default:
			return `{"ok":true,"model":"PELM00","width":1080,"height":2400}`, "", nil
		}
	})

	masterTC := ToolContext{ChatID: "100001", Mode: "group", IsMaster: true}

	// 1. 非主人必须拒绝
	denied := reg.Execute(context.Background(), ToolContext{ChatID: "100001", Mode: "group", IsMaster: false}, "master_phone", `{"action":"ping"}`)
	if denied.Success || denied.Error != "forbidden" {
		t.Fatalf("expected forbidden, got %+v", denied)
	}

	// 2. screen 必须返回 [e1] 控件树 + 真视觉 ToolImage + 落盘路径
	scRes := reg.Execute(context.Background(), masterTC, "master_phone", `{"action":"screen"}`)
	if !scRes.Success || !strings.Contains(scRes.Content, "[e1]") || !strings.Contains(scRes.Content, "output/phone_files/phone_test.jpg") {
		t.Fatalf("expected screen with refs and path, got %+v", scRes)
	}
	if len(scRes.Images) != 1 || !strings.HasPrefix(scRes.Images[0].DataURL, "data:image/jpeg;base64,") {
		t.Fatalf("expected inline vision ToolImage, got %+v", scRes.Images)
	}

	// 3. tap(ref="e1") 精准点中 @(540,1420) 且自动回看带回新截图
	tapRes := reg.Execute(context.Background(), masterTC, "master_phone", `{"action":"tap","ref":"e1","wait_ms":0}`)
	if !tapRes.Success || len(tapRes.Images) != 1 {
		t.Fatalf("expected tap ref ok with auto vision re-check, got %+v", tapRes)
	}
	foundTapCoord := false
	for _, c := range callLog {
		if c == "tap 540 1420" {
			foundTapCoord = true
		}
	}
	if !foundTapCoord {
		t.Fatalf("expected tap 540 1420 in callLog, got %v", callLog)
	}

	// 4. swipe(direction="up") 自动计算纵坐标并回看画面
	swRes := reg.Execute(context.Background(), masterTC, "master_phone", `{"action":"swipe","direction":"up","wait_ms":0}`)
	if !swRes.Success || len(swRes.Images) != 1 {
		t.Fatalf("expected directional swipe ok with vision, got %+v", swRes)
	}

	// 5. get_clip 自动提取 b23.tv 链接并引导 parse_video_link
	clipRes := reg.Execute(context.Background(), masterTC, "master_phone", `{"action":"get_clip"}`)
	if !clipRes.Success || !strings.Contains(clipRes.Content, "https://b23.tv/AbCdEfG") || !strings.Contains(clipRes.Content, "parse_video_link") {
		t.Fatalf("expected extracted video url guidance, got %+v", clipRes)
	}

	// 6. watch_frames 拼出故事板 JPEG 且回传视觉图像
	wfRes := reg.Execute(context.Background(), masterTC, "master_phone", `{"action":"watch_frames","frames":2,"interval_ms":800}`)
	if !wfRes.Success || len(wfRes.Images) != 1 || !strings.Contains(wfRes.Content, "故事板") {
		t.Fatalf("expected storyboard image, got %+v", wfRes)
	}

	// 7. 敏感应用（如微信）自动拦截截屏和点击
	curPkg = "com.tencent.mm"
	blockedTap := reg.Execute(context.Background(), masterTC, "master_phone", `{"action":"tap","text":"转账"}`)
	if blockedTap.Success || blockedTap.Error != "blocked_app" {
		t.Fatalf("expected blocked_app for wechat, got %+v", blockedTap)
	}
	blockedScreen := reg.Execute(context.Background(), masterTC, "master_phone", `{"action":"screen"}`)
	if !blockedScreen.Success || len(blockedScreen.Images) != 0 || !strings.Contains(blockedScreen.Content, "受保护敏感应用") {
		t.Fatalf("expected hidden screenshot on blocked app, got %+v", blockedScreen)
	}
	blockedOpen := reg.Execute(context.Background(), masterTC, "master_phone", `{"action":"open_app","app":"微信"}`)
	if blockedOpen.Success || blockedOpen.Error != "blocked_app" {
		t.Fatalf("expected open_app blocked for wechat, got %+v", blockedOpen)
	}
}

func TestPruneToolVisionMessagesBatch(t *testing.T) {
	// 初始 1 条系统 + 1 条用户上传原图（下标 1，不应被折叠）
	msgs := []llm.ChatMessage{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: []map[string]any{
			{"type": "text", "text": "用户原图"},
			{"type": "image_url", "image_url": map[string]any{"url": "data:image/jpeg;base64,USERIMG"}},
		}},
	}
	// 追加 9 条工具内联视觉消息（> maxInline=8）
	for i := 0; i < 9; i++ {
		msgs = append(msgs, llm.ChatMessage{
			Role: "user",
			Content: []map[string]any{
				{"type": "text", "text": "工具截图"},
				{"type": "image_url", "image_url": map[string]any{"url": "data:image/jpeg;base64,TOOLIMG"}},
			},
		})
	}

	folded := pruneToolVisionMessagesBatch(msgs, 2, 8, 2)
	if folded != 7 {
		t.Fatalf("expected 7 folded tool vision messages, got %d", folded)
	}
	// 用户原图（下标 1）必须保留原样
	if _, ok := msgs[1].Content.([]map[string]any); !ok {
		t.Fatalf("expected original user image message untouched")
	}
	// 最早 7 条工具图（下标 2..8）应被折叠成 string
	for i := 2; i <= 8; i++ {
		s, ok := msgs[i].Content.(string)
		if !ok || !strings.Contains(s, "已折叠") {
			t.Fatalf("expected msg %d folded to string, got %#v", i, msgs[i].Content)
		}
	}
	// 最新 2 条工具图（下标 9, 10）应保留原图切片
	for i := 9; i <= 10; i++ {
		if _, ok := msgs[i].Content.([]map[string]any); !ok {
			t.Fatalf("expected recent tool image %d kept intact", i)
		}
	}
}

func TestPromisesPhoneActionAndTaskDetect(t *testing.T) {
	if !PromisesPhoneAction("好哒，那主人忙自己的去吧，幽夜自己一题一题慢慢做着就行啦 (っ´ω`c)") {
		t.Fatalf("expected PromisesPhoneAction to catch hollow promise")
	}
	if PromisesPhoneAction("好哒，幽夜已经在后台启动持续答题任务啦，答完回来汇报！") {
		t.Fatalf("expected PromisesPhoneAction not to trigger when background task started")
	}
	if !isContinuousPhoneTaskGoal("把当前 B 站转正答题 100 题全部答完") {
		t.Fatalf("expected quiz goal recognized as continuous task")
	}
}
