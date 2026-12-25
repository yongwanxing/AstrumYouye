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
