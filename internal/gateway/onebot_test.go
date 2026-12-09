package gateway

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
