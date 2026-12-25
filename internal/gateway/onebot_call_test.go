package gateway

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestCanceledCallDoesNotWrite(t *testing.T) {
	gw := NewOneBotGateway("ws://127.0.0.1:1", "", nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := gw.Call(ctx, "set_group_sign", map[string]any{"group_id": int64(123456)}, time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled before websocket write, got %v", err)
	}
}

func TestOneBotEventIsSuccess(t *testing.T) {
	cases := []struct {
		ev   OneBotEvent
		want bool
	}{
		{OneBotEvent{Status: "ok", Retcode: 0}, true},
		{OneBotEvent{Status: "", Retcode: 0}, true},
		{OneBotEvent{Status: "failed", Retcode: 0}, false},
		{OneBotEvent{Status: "ok", Retcode: 100}, false},
		{OneBotEvent{Status: "failed", Retcode: 100}, false},
	}
	for _, tc := range cases {
		if got := tc.ev.IsSuccess(); got != tc.want {
			t.Fatalf("IsSuccess(%+v) = %v, want %v", tc.ev, got, tc.want)
		}
	}
}
