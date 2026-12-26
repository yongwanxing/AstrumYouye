package pipeline

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestDebounceCancelInFlightAndPanicRecovery(t *testing.T) {
	started := make(chan struct{}, 1)
	canceled := make(chan struct{}, 1)
	var panicCount atomic.Int32
	var afterPanicDone atomic.Bool

	q := NewDebounceQueue(5*time.Millisecond, 5*time.Millisecond, func(ctx context.Context, chatID, _ string, batch []IncomingMessage, _, _ bool) {
		if len(batch) > 0 && batch[0].RawText == "panic_me" {
			panicCount.Add(1)
			panic("boom-for-test")
		}
		if len(batch) > 0 && batch[0].RawText == "after_panic" {
			afterPanicDone.Store(true)
			return
		}
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		select {
		case canceled <- struct{}{}:
		default:
		}
	})

	// 1. 在途任务收到 CancelInFlight 后必须立刻取消 ctx
	q.Enqueue(context.Background(), &IncomingMessage{ChatID: "G_CANCEL", Mode: "group", RawText: "hello"}, "G_CANCEL", "group", false, true, false)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("handler did not start")
	}
	q.CancelInFlight("G_CANCEL")
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatalf("in-flight handler ctx was not canceled by CancelInFlight")
	}

	// 2. Handler panic 时应优雅恢复且不阻塞后续批次
	q.Enqueue(context.Background(), &IncomingMessage{ChatID: "G_PANIC", Mode: "group", RawText: "panic_me"}, "G_PANIC", "group", false, true, false)
	time.Sleep(40 * time.Millisecond)
	if panicCount.Load() != 1 {
		t.Fatalf("expected panic handler called once, got %d", panicCount.Load())
	}
	q.Enqueue(context.Background(), &IncomingMessage{ChatID: "G_PANIC", Mode: "group", RawText: "after_panic"}, "G_PANIC", "group", false, true, false)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !afterPanicDone.Load() {
		time.Sleep(15 * time.Millisecond)
	}
	if !afterPanicDone.Load() {
		t.Fatalf("queue failed to recover and process next batch after panic")
	}
}

func TestDebounceGracefulShutdownDrainAndWait(t *testing.T) {
	started := make(chan struct{}, 1)
	var persisted atomic.Bool

	q := NewDebounceQueue(5*time.Second, 5*time.Second, func(ctx context.Context, chatID, _ string, _ []IncomingMessage, _, _ bool) {
		if chatID == "G_INFLIGHT" {
			select {
			case started <- struct{}{}:
			default:
			}
			<-ctx.Done()
			time.Sleep(40 * time.Millisecond)
			persisted.Store(true)
		}
	})

	// 1. G_BUFFERED 进入 5 秒防抖缓冲（未触发）
	q.Enqueue(context.Background(), &IncomingMessage{ChatID: "G_BUFFERED", Mode: "group", RawText: "还没触发的群消息1"}, "G_BUFFERED", "group", true, false, false)
	q.Enqueue(context.Background(), &IncomingMessage{ChatID: "G_BUFFERED", Mode: "group", RawText: "还没触发的群消息2"}, "G_BUFFERED", "group", true, false, false)

	// 2. G_INFLIGHT 立即进入执行态
	q.Enqueue(context.Background(), &IncomingMessage{ChatID: "G_INFLIGHT", Mode: "group", RawText: "正在推理的消息"}, "G_INFLIGHT", "group", false, true, false)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("in-flight handler did not start")
	}

	// 模拟优雅退出：DrainAllPending 应取出 G_BUFFERED 的 2 条消息并取消 G_INFLIGHT
	pending := q.DrainAllPending()
	if len(pending["G_BUFFERED"]) != 2 {
		t.Fatalf("expected 2 buffered messages drained, got %d", len(pending["G_BUFFERED"]))
	}
	if !q.WaitInFlight(2 * time.Second) {
		t.Fatalf("WaitInFlight timed out before handler finished persisting")
	}
	if !persisted.Load() {
		t.Fatalf("expected in-flight handler to finish persist before WaitInFlight returned")
	}
}
