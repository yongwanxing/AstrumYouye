package media

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

type mockOneBotFetcher struct{}

func (m *mockOneBotFetcher) GetMsg(_ context.Context, messageID int64) (map[string]any, error) {
	if messageID != 777 {
		return nil, nil
	}
	return map[string]any{
		"sender": map[string]any{"card": "主人"},
		"message": []map[string]any{
			{"type": "video", "data": map[string]any{"file": "vid_777.mp4"}},
		},
	}, nil
}

func (m *mockOneBotFetcher) GetFile(_ context.Context, fileID string) (map[string]any, error) {
	if fileID == "vid_777.mp4" {
		// 返回一个合法的最小 MP4 ftyp 头 base64
		fakeMP4 := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 0, 0, 0, 0}
		return map[string]any{"base64": base64.StdEncoding.EncodeToString(fakeMP4)}, nil
	}
	return nil, nil
}

func (m *mockOneBotFetcher) GetGroupFileURL(_ context.Context, _ int64, _ string, _ int64) (string, error) {
	return "", nil
}

func TestExtractInboundBundleReplyWithVideo(t *testing.T) {
	segs, _ := json.Marshal([]map[string]any{
		{"type": "reply", "data": map[string]any{"id": "777"}},
		{"type": "text", "data": map[string]any{"text": "幽夜看一下这个视频"}},
	})
	bundle := ExtractInboundBundle(context.Background(), &mockOneBotFetcher{}, 1102615628, "[CQ:reply,id=777]幽夜看一下这个视频", segs, 4, 18)
	if !strings.Contains(bundle.ExtraNote, "引用 主人 的消息") {
		t.Fatalf("expected quoted sender note, got %q", bundle.ExtraNote)
	}
	if len(bundle.Media) != 1 || bundle.Media[0].Kind != "video" || len(bundle.Media[0].Data) == 0 {
		t.Fatalf("expected 1 extracted video from quoted reply, got %+v", bundle.Media)
	}
}
