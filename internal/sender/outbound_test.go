package sender

import (
	"context"
	"errors"
	"strings"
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

type failOnSecondTransport struct {
	sent []string
}

func (f *failOnSecondTransport) SendText(_ context.Context, _, _, text string) error {
	if len(f.sent) >= 1 {
		return errors.New("network timeout on bubble 2")
	}
	f.sent = append(f.sent, text)
	return nil
}
func (f *failOnSecondTransport) SendStickerByTag(_ context.Context, _, _, _, _ string) error {
	return nil
}

func TestSendReplyResultPartialFailure(t *testing.T) {
	cfg := config.Default()
	cfg.Timing.SentenceSplitEnabled = true
	cfg.Timing.SentenceSplitMinLength = 4
	cfg.Timing.BubbleDelayBase = 0.005
	cfg.Timing.BubbleDelayPerChar = 0.001
	cfg.Timing.BubbleDelayMax = 0.02
	cfg.ReplyStyle.MaxTextBubbles = 3

	tr := &failOnSecondTransport{}
	s := NewOutboundSender(cfg, tr)

	res := s.SendReplyResult(context.Background(), SendParams{
		ChatID:         "G_PARTIAL",
		Mode:           "group",
		RawAnswer:      "先发出的流式首句。然后第一段续句在这里。第三段会撞超时失败！",
		StreamedPrefix: "先发出的流式首句。",
		StreamedSentAt: time.Now().Add(-100 * time.Millisecond),
	})
	if res.Err == nil {
		t.Fatalf("expected error on second bubble")
	}
	if res.SentCount != 2 {
		t.Fatalf("expected SentCount=2 (streamed prefix + 1st tail bubble), got %d", res.SentCount)
	}
	if !strings.Contains(res.SentText, "先发出的流式首句。") || !strings.Contains(res.SentText, "然后第一段续句在这里。") {
		t.Fatalf("expected SentText to contain actually delivered bubbles, got %q", res.SentText)
	}
	if strings.Contains(res.SentText, "第三段会撞超时失败") {
		t.Fatalf("failed bubble must not appear in SentText: %q", res.SentText)
	}
}
