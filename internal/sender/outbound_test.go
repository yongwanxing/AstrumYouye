package sender

import (
	"context"
	"testing"
	"time"

	"AstrumYouye/internal/config"
)

type fakeTransport struct {
	texts  []string
	memes  []string
}

func (f *fakeTransport) SendText(_ context.Context, _, _, text string) error {
	f.texts = append(f.texts, text)
	return nil
}
func (f *fakeTransport) SendStickerByTag(_ context.Context, _, _, rawTag, _ string) error {
	f.memes = append(f.memes, rawTag)
	return nil
}

func TestOutboundSenderStreamContinuationAndSkip(t *testing.T) {
	cfg := config.Default()
	cfg.Timing.BubbleDelayBase = 0.01
	cfg.Timing.BubbleDelayPerChar = 0.001
	cfg.Timing.BubbleDelayMax = 0.05

	tr := &fakeTransport{}
	s := NewOutboundSender(cfg, tr)

	// 1. 群聊 [SKIP] 静默不发
	skipped, err := s.SendReply(context.Background(), SendParams{
		ChatID: "G", Mode: "group", RawAnswer: "  [SKIP] ",
	})
	if err != nil || !skipped || len(tr.texts) != 0 {
		t.Fatalf("expected silent skip, skipped=%v err=%v texts=%v", skipped, err, tr.texts)
	}

	// 2. 流式首句已发，只续发尾段与最多 1 张表情包
	_, err = s.SendReply(context.Background(), SendParams{
		ChatID:         "G",
		Mode:           "group",
		RawAnswer:      "<layout>内部思考</layout>真的加上流式啦？那人家以后说话会更快哦~ [MEME:开心|笑] [MEME:害羞|捂脸]",
		StreamedPrefix: "真的加上流式啦？",
		StreamedSentAt: time.Now().Add(-200 * time.Millisecond),
	})
	if err != nil {
		t.Fatalf("SendReply err: %v", err)
	}
	if len(tr.texts) != 1 || tr.texts[0] != "那人家以后说话会更快哦~" {
		t.Fatalf("expected only tail bubble sent, got %v", tr.texts)
	}
	if len(tr.memes) != 1 || tr.memes[0] != "害羞|捂脸" {
		t.Fatalf("expected multi-bubble meme capped to last 1, got %v", tr.memes)
	}
}
