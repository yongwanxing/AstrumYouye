package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIsTargetGroupFailClosed(t *testing.T) {
	cfg := Default()
	if cfg.IsTargetGroup(1057020972) {
		t.Fatalf("empty Target.Groups must fail closed (return false)")
	}
	cfg.Target.Groups = []int64{1057020972}
	if !cfg.IsTargetGroup(1057020972) {
		t.Fatalf("authorized group should be allowed")
	}
	if cfg.IsTargetGroup(999999999) || cfg.IsTargetGroup(0) {
		t.Fatalf("unauthorized or zero group must be blocked")
	}
}

func TestBotDetectionAndUserBlacklist(t *testing.T) {
	cfg := Default()
	cfg.RobotName = "幽夜"
	cfg.Target.Whitelist = []int64{3580583831}
	cfg.Target.BotQQs = []int64{123456}
	cfg.Target.GroupMembers = map[string]GroupMembers{
		"1057020972": {Bots: []string{"Yuki", "月白", "幽夜"}},
	}

	if !cfg.IsKnownBot(3580583831) || !cfg.IsKnownBot(123456) || cfg.IsKnownBot(2364852749) {
		t.Fatalf("unexpected IsKnownBot behavior")
	}
	if !cfg.MentionsOtherBot("1057020972", "月白帮我查一下") {
		t.Fatalf("expected MentionsOtherBot true for 月白")
	}
	if cfg.MentionsOtherBot("1057020972", "幽夜晚安") {
		t.Fatalf("mentioning self must not trigger MentionsOtherBot")
	}

	tmp := t.TempDir()
	_ = os.WriteFile(filepath.Join(tmp, "user_blacklist.json"), []byte(`{"users":{"3904372135":{"qq":"3904372135"}}}`), 0o600)
	bl := LoadUserBlacklist(tmp)
	if !bl[3904372135] || bl[2364852749] {
		t.Fatalf("unexpected blacklist: %+v", bl)
	}
}
