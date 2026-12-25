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

	// 1b. 上游偶发把思考链连同 [SKIP] 吐进正文时也必须静默吞掉
	skipped, err = s.SendReply(context.Background(), SendParams{
		ChatID:    "G",
		Mode:      "group",
		RawAnswer: "临雀说的这是在接上面池宇健问的。没有叫幽夜，是临雀在和池宇健聊，直接 `[SKIP]` 吧。[SKIP]",
	})
	if err != nil || !skipped || len(tr.texts) != 0 {
		t.Fatalf("expected leaked-thought skip suppressed, skipped=%v err=%v texts=%v", skipped, err, tr.texts)
	}

	// 1c. <think> 思考块应被剥离
	if got := CleanVisibleReply("<think>先想想怎么说</think>哼，本魅魔才不告诉你呢"); got != "哼，本魅魔才不告诉你呢" {
		t.Fatalf("expected <think> stripped, got %q", got)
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
