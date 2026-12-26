package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestOneBotEventIsPoke(t *testing.T) {
	rawGroup := `{"post_type":"notice","notice_type":"notify","sub_type":"poke","group_id":1057020972,"user_id":2364852749,"target_id":3828104223,"self_id":3828104223}`
	var ev OneBotEvent
	if err := json.Unmarshal([]byte(rawGroup), &ev); err != nil {
		t.Fatalf("unmarshal group poke failed: %v", err)
	}
	if !ev.IsPoke() {
		t.Fatalf("expected IsPoke()=true for group poke")
	}
	if ev.EffectiveUserID() != 2364852749 || ev.TargetID != 3828104223 {
		t.Fatalf("unexpected ids: user=%d target=%d", ev.EffectiveUserID(), ev.TargetID)
	}

	rawPrivate := `{"post_type":"notice","notice_type":"notify","sub_type":"poke","sender_id":2364852749,"target_id":3828104223,"self_id":3828104223}`
	var pev OneBotEvent
	if err := json.Unmarshal([]byte(rawPrivate), &pev); err != nil {
		t.Fatalf("unmarshal private poke failed: %v", err)
	}
	if !pev.IsPoke() || pev.EffectiveUserID() != 2364852749 {
		t.Fatalf("expected private poke fallback to sender_id, got isPoke=%v uid=%d", pev.IsPoke(), pev.EffectiveUserID())
	}

	rawMsg := `{"post_type":"message","message_type":"group","group_id":1057020972,"user_id":2364852749,"raw_message":"hi"}`
	var mev OneBotEvent
	_ = json.Unmarshal([]byte(rawMsg), &mev)
	if mev.IsPoke() {
		t.Fatalf("message event should not match IsPoke()")
	}
}

func TestParseOneBotFrameArrayAndAtSegments(t *testing.T) {
	rawArr := []byte(`{"status":"ok","retcode":0,"echo":"get_group_member_list_1","data":[{"user_id":1001,"nickname":"柚子","card":"yuzi（柚子）","role":"admin"}]}`)
	ev, err := parseOneBotFrame(rawArr)
	if err != nil {
		t.Fatalf("array data frame should parse cleanly: %v", err)
	}
	if ev.Echo != "get_group_member_list_1" || len(ev.RawData) == 0 {
		t.Fatalf("unexpected frame: %+v", ev)
	}

	segs := parseGroupMessageSegments("喊一下 [CQ:at,qq=2364852749] 吃饭啦")
	if len(segs) != 3 || segs[1]["type"] != "at" {
		t.Fatalf("expected 3 segments with at in middle, got %+v", segs)
	}
	// 绝不把 qq=all 解析为艾特全体成员
	if bad := parseGroupMessageSegments("[CQ:at,qq=all] 全体注意"); bad != nil {
		t.Fatalf("expected qq=all to be ignored, got %+v", bad)
	}
}

func TestPrepareNapCatFileURIBridge(t *testing.T) {
	tmp := t.TempDir()
	srcPath := filepath.Join(tmp, "跌落尘埃 - 王子健.flac")
	if err := os.WriteFile(srcPath, []byte("fake-audio-bytes"), 0o644); err != nil {
		t.Fatalf("write src: %v", err)
	}
	bridgeHost := filepath.Join(tmp, "napcat_cfg", "filebridge")
	if err := os.MkdirAll(filepath.Dir(bridgeHost), 0o755); err != nil {
		t.Fatalf("mkdir bridge parent: %v", err)
	}
	uri, staged, err := prepareNapCatFileURI(srcPath, bridgeHost, "/app/napcat/config/filebridge")
	if err != nil {
		t.Fatalf("prepareNapCatFileURI failed: %v", err)
	}
	defer func() { _ = os.Remove(staged) }()
	if !strings.HasPrefix(uri, "file:///app/napcat/config/filebridge/") {
		t.Fatalf("unexpected container uri: %s", uri)
	}
	if !strings.Contains(uri, "%E8%B7%8C%E8%90%BD") {
		t.Fatalf("expected chinese filename percent-encoded, got %s", uri)
	}
	if _, err := os.Stat(staged); err != nil {
		t.Fatalf("expected staged bridge file to exist: %v", err)
	}
}

func TestGatewayTrackAndRecallOwnMessage(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var mu sync.Mutex
	var deletedIDs []int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var seq int64 = 9000
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				Action string         `json:"action"`
				Params map[string]any `json:"params"`
				Echo   string         `json:"echo"`
			}
			if json.Unmarshal(raw, &req) != nil {
				continue
			}
			switch req.Action {
			case "send_group_msg":
				seq++
				_ = conn.WriteJSON(map[string]any{
					"status":  "ok",
					"retcode": 0,
					"echo":    req.Echo,
					"data":    map[string]any{"message_id": seq},
				})
			case "delete_msg":
				mid := extractOneBotMessageID(req.Params)
				mu.Lock()
				deletedIDs = append(deletedIDs, mid)
				mu.Unlock()
				_ = conn.WriteJSON(map[string]any{
					"status":  "ok",
					"retcode": 0,
					"echo":    req.Echo,
					"data":    map[string]any{},
				})
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	gw := NewOneBotGateway(wsURL, "", nil)
	gw.AllowSend = func(chatID, _ string) bool { return chatID == "100001" }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = gw.Run(ctx) }()

	// 等待连上 mock NapCat
	for i := 0; i < 40 && !gw.IsConnected(); i++ {
		time.Sleep(25 * time.Millisecond)
	}
	if !gw.IsConnected() {
		t.Fatalf("gateway failed to connect mock ws")
	}

	if err := gw.SendText(ctx, "100001", "group", "才不是害羞才撤回的呢"); err != nil {
		t.Fatalf("SendText failed: %v", err)
	}
	// 等待异步回执登记 message_id
	var sent []SentMessage
	for i := 0; i < 40; i++ {
		sent = gw.ListSentMessages("100001", 5)
		if len(sent) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(sent) != 1 || sent[0].MessageID != 9001 {
		t.Fatalf("expected async tracked message_id=9001, got %+v", sent)
	}

	// 严禁撤回未登记的他人消息 ID 或跨群消息
	if _, err := gw.RecallOwnMessage(ctx, "100001", "group", 88888); err == nil {
		t.Fatalf("should refuse recalling unknown/non-own message_id")
	}
	if _, err := gw.RecallOwnMessage(ctx, "200002", "group", 9001); err == nil {
		t.Fatalf("should refuse cross-chat recall")
	}

	// 正常撤回自己刚发出的消息
	recalled, err := gw.RecallOwnMessage(ctx, "100001", "group", 9001)
	if err != nil || !recalled.Recalled {
		t.Fatalf("RecallOwnMessage failed: %+v err=%v", recalled, err)
	}
	// 撤回后从可撤回列表中消失，且不可重复撤回
	if left := gw.ListSentMessages("100001", 5); len(left) != 0 {
		t.Fatalf("expected 0 un-recalled messages left, got %+v", left)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(deletedIDs) != 1 || deletedIDs[0] != 9001 {
		t.Fatalf("expected delete_msg(9001), got %+v", deletedIDs)
	}
}

func TestReplyMessageIDsAndIsReplyToSelf(t *testing.T) {
	// 1. JSON reply 段与 CQ:reply 均能提取且去重
	ev := OneBotEvent{
		RawMessage: `[CQ:reply,id=2043558019] 怎么说 [CQ:reply,id=2043558019]`,
		Message:    json.RawMessage(`[{"type":"reply","data":{"id":"2043558019"}},{"type":"reply","data":{"id":998877}},{"type":"text","data":{"text":"怎么说"}}]`),
	}
	ids := ev.ReplyMessageIDs()
	if len(ids) != 2 || ids[0] != 2043558019 || ids[1] != 998877 {
		t.Fatalf("unexpected ReplyMessageIDs: %+v", ids)
	}

	// 2. Tier 1: 本地近期发送缓存 0ms 命中（无需 WS 连接）
	offlineGW := NewOneBotGateway("ws://127.0.0.1:0", "", nil)
	offlineGW.RecordSentMessage("1057020972", "group", 2043558019, "text", "我给你拆开分析一下～")
	if !offlineGW.IsReplyToSelf(context.Background(), "1057020972", 3828104223, []int64{2043558019}) {
		t.Fatalf("expected Tier-1 sentMsgs cache hit to return true")
	}
	if offlineGW.IsReplyToSelf(context.Background(), "other_group", 3828104223, []int64{2043558019}) {
		t.Fatalf("expected cross-chat cache lookup to miss when offline")
	}

	// 3. Tier 2: 缓存未命中时走 get_msg 兜底（区分幽夜本人 vs 他人）
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				Action string         `json:"action"`
				Params map[string]any `json:"params"`
				Echo   string         `json:"echo"`
			}
			_ = json.Unmarshal(raw, &req)
			if req.Action == "get_msg" {
				mid := int64(req.Params["message_id"].(float64))
				senderUID := int64(2364852749)
				if mid == 77777 {
					senderUID = 3828104223
				}
				_ = conn.WriteJSON(map[string]any{
					"status":  "ok",
					"retcode": 0,
					"echo":    req.Echo,
					"data": map[string]any{
						"message_id": mid,
						"sender":     map[string]any{"user_id": senderUID, "nickname": "test"},
					},
				})
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	gw := NewOneBotGateway(wsURL, "", nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go gw.Run(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		gw.connMu.Lock()
		connected := gw.conn != nil
		gw.connMu.Unlock()
		if connected {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	if !gw.IsReplyToSelf(ctx, "1057020972", 3828104223, []int64{77777}) {
		t.Fatalf("expected Tier-2 get_msg hit for selfQQ to return true")
	}
	if gw.IsReplyToSelf(ctx, "1057020972", 3828104223, []int64{88888}) {
		t.Fatalf("expected Tier-2 get_msg for other user to return false")
	}
}
