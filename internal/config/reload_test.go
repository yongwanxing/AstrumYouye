package config

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestReloadFromFileHotAndRestartDetection(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	initial := `robot_name: 幽夜
model:
  llm: gpt-6.3-astra
  backup: gemini-4-hydrogen-xhigh
  llm_native_vision_enabled: true
  llm_native_media_enabled: false
  backup_native_vision_enabled: true
  backup_native_media_enabled: true
timing:
  debounce_time: 20
  force_reply_debounce_seconds: 4.5
connection:
  napcat_ws_url: ws://127.0.0.1:3100
  napcat_ws_token: tok1
target:
  groups:
    - 111111
`
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetActiveProfile("backup")

	// 1. 仅改热生效字段（防抖时间、主线模型、授权群）：NeedsRestart=false，且保留 activeProfile
	updatedHot := `robot_name: 幽夜
model:
  llm: gpt-6.3-astra-v2
  backup: gemini-4-hydrogen-xhigh
  llm_native_vision_enabled: true
  llm_native_media_enabled: false
  backup_native_vision_enabled: true
  backup_native_media_enabled: true
timing:
  debounce_time: 15
  force_reply_debounce_seconds: 3.0
connection:
  napcat_ws_url: ws://127.0.0.1:3100
  napcat_ws_token: tok1
target:
  groups:
    - 111111
    - 222222
`
	if err := os.WriteFile(cfgPath, []byte(updatedHot), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := cfg.ReloadFromFile(cfgPath, 0)
	if err != nil {
		t.Fatalf("hot reload failed: %v", err)
	}
	if rep.NeedsRestart {
		t.Fatalf("expected NeedsRestart=false for hot-only changes, got %+v", rep)
	}
	if cfg.Timing.DebounceTime != 15 || cfg.Model.LLM != "gpt-6.3-astra-v2" || !cfg.IsTargetGroup(222222) {
		t.Fatalf("hot fields not applied: debounce=%v llm=%s", cfg.Timing.DebounceTime, cfg.Model.LLM)
	}
	if cfg.ActiveProfile() != "backup" {
		t.Fatalf("expected activeProfile preserved as backup, got %s", cfg.ActiveProfile())
	}

	// 2. 写入非法 YAML：必须报错且保留原配置不受影响
	if err := os.WriteFile(cfgPath, []byte("model: [invalid_yaml"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.ReloadFromFile(cfgPath, 0); err == nil {
		t.Fatalf("expected error on broken yaml")
	}
	if cfg.Model.LLM != "gpt-6.3-astra-v2" {
		t.Fatalf("broken reload corrupted live config: %s", cfg.Model.LLM)
	}

	// 3. 修改 NapCat WS URL：NeedsRestart=true 且标明原因
	updatedInfra := `robot_name: 幽夜
model:
  llm: gpt-6.3-astra-v2
  backup: gemini-4-hydrogen-xhigh
timing:
  debounce_time: 15
connection:
  napcat_ws_url: ws://127.0.0.1:3101
  napcat_ws_token: tok1
target:
  groups:
    - 111111
`
	if err := os.WriteFile(cfgPath, []byte(updatedInfra), 0o600); err != nil {
		t.Fatal(err)
	}
	rep2, err := cfg.ReloadFromFile(cfgPath, 0)
	if err != nil {
		t.Fatalf("infra reload failed: %v", err)
	}
	if !rep2.NeedsRestart || len(rep2.RestartReasons) == 0 {
		t.Fatalf("expected NeedsRestart=true on NapCat URL change, got %+v", rep2)
	}

	// 4. 并发读写竞态测试（配合 go test -race 验证零数据竞争）
	if err := os.WriteFile(cfgPath, []byte(updatedHot), 0o600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, _ = cfg.PrimaryAndBackupRoutes()
				_ = cfg.IsTargetGroup(222222)
				_ = cfg.IsKnownBot(10001)
				_ = cfg.GroupMembersNote("111111")
			}
		}()
	}
	for i := 0; i < 5; i++ {
		_, _ = cfg.ReloadFromFile(cfgPath, 0)
	}
	wg.Wait()
}

func TestConcurrentConfigReload(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	yamlA := `robot_name: 幽夜
master_name: 主人
model:
  llm: gpt-6.3-astra
  backup: gemini-4-hydrogen-xhigh
  disable_thinking: false
  reasoning_effort: low
  diary_max_tokens: 1024
timing:
  debounce_time: 20
  force_reply_debounce_seconds: 4.5
  tool_call_max_rounds: 8
target:
  qq: 10001
  groups: [111111, 222222]
  group_members:
    "111111":
      bots: ["月白"]
      users: ["临雀"]
daily_jobs:
  sign_enabled: true
  sign_time: "08:00"
  sign_groups: [111111]
  like_enabled: true
  like_time: "08:05"
  likes_per_user: 10
energy:
  initial: 100
  max: 100
  recovery_per_min: 0.7
  cost_per_reply: 9
  min_active: 35
attention:
  sensitivity: 0.12
  decay_level: 0.65
  keywords: ["主人", "幽夜"]
jargon:
  enabled: true
  infer_thresholds: [4, 8]
`
	yamlB := `robot_name: 幽夜B
master_name: 哥哥
model:
  llm: gemini-4-hydrogen-xhigh
  backup: gpt-6.3-astra
  disable_thinking: true
  reasoning_effort: medium
  diary_max_tokens: 512
timing:
  debounce_time: 12
  force_reply_debounce_seconds: 3.0
  tool_call_max_rounds: 6
target:
  qq: 10002
  groups: [222222, 333333]
  group_members:
    "222222":
      bots: ["柚子"]
      users: ["suakitsu"]
daily_jobs:
  sign_enabled: false
  sign_time: "09:00"
  sign_groups: [222222, 333333]
  like_enabled: true
  like_time: "09:05"
  likes_per_user: 20
energy:
  initial: 90
  max: 100
  recovery_per_min: 1.0
  cost_per_reply: 6
  min_active: 30
attention:
  sensitivity: 0.15
  decay_level: 0.70
  keywords: ["主人", "哥哥", "幽夜"]
jargon:
  enabled: true
  infer_thresholds: [3, 6]
`
	if err := os.WriteFile(cfgPath, []byte(yamlA), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	// 验证深拷贝隔离：修改返回的快照切片和 map 不得污染 Config 内部状态
	snapTarget := cfg.GetTargetConfig()
	snapTarget.Groups[0] = 999999
	snapTarget.GroupMembers["111111"] = GroupMembers{Bots: []string{"污染"}}
	if cfg.GetTargetConfig().Groups[0] != 111111 {
		t.Fatalf("GetTargetConfig did not deep-copy Groups slice")
	}
	if cfg.GetTargetConfig().GroupMembers["111111"].Bots[0] != "月白" {
		t.Fatalf("GetTargetConfig did not deep-copy GroupMembers map")
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_, _ = cfg.GetIdentity()
					_ = cfg.GetRobotName()
					_ = cfg.GetMasterName()
					_ = cfg.GetMasterQQ()
					_ = cfg.GetTargetConfig()
					_ = cfg.GetAPIConfig()
					_ = cfg.GetModelConfig()
					_ = cfg.GetTimingConfig()
					_ = cfg.GetDiaryConfig()
					_ = cfg.GetRAGConfig()
					_ = cfg.GetJargonConfig()
					_ = cfg.GetReplyStyleConfig()
					_ = cfg.GetEnergyConfig()
					_ = cfg.GetAttentionConfig()
					_ = cfg.GetDailyJobsConfig()
					_ = cfg.GetDailyPosterConfig()
					_ = cfg.GetGitHubMonitorConfig()
					_ = cfg.GetStatusPullConfig()
					_ = cfg.GetSearchConfig()
					_, _ = cfg.PrimaryAndBackupRoutes()
					_ = cfg.IsTargetGroup(222222)
					_ = cfg.GroupMembersNote("111111")
				}
			}
		}()
	}

	for i := 0; i < 20; i++ {
		body := yamlA
		if i%2 == 1 {
			body = yamlB
		}
		if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := cfg.ReloadFromFile(cfgPath, 0); err != nil {
			t.Fatalf("reload %d failed: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
}

func TestChatProfilesAndExplicitEffortSuffix(t *testing.T) {
	dir := t.TempDir()
	storePath := filepath.Join(dir, "chat_models.json")

	cfg := Default()
	cfg.API.LLMBaseURL = "http://127.0.0.1:8317/v1"
	cfg.API.BackupBaseURL = "http://127.0.0.1:8317/v1"
	cfg.Model.LLM = "gpt-6.3-astra"
	cfg.Model.Backup = "gemini-4-hydrogen-xhigh"
	cfg.Model.ReasoningEffort = "low"
	cfg.LoadChatProfiles(storePath)

	// 1. 带显式档位后缀的模型（gemini-4-hydrogen-xhigh）绝不被 gpt 的 reasoning_effort=low 劫持
	mainR, backupR := cfg.PrimaryAndBackupRoutes()
	if mainR.ReasoningEffort != "low" {
		t.Fatalf("expected gpt-6.3-astra to inherit reasoning_effort=low, got %q", mainR.ReasoningEffort)
	}
	if backupR.ReasoningEffort != "" {
		t.Fatalf("expected gemini-4-hydrogen-xhigh NOT to inherit reasoning_effort=low, got %q", backupR.ReasoningEffort)
	}

	// 2. 多群独立切模型 + 持久化 + 重载保留
	if err := cfg.SetChatProfile("1057020972", "backup"); err != nil {
		t.Fatalf("SetChatProfile backup failed: %v", err)
	}
	if err := cfg.SetChatProfile("1057196613", "gemini-3.8-flash"); err != nil {
		t.Fatalf("SetChatProfile custom failed: %v", err)
	}

	rA, _ := cfg.PrimaryAndBackupRoutesForChat("1057020972")
	rB, _ := cfg.PrimaryAndBackupRoutesForChat("1057196613")
	rC, _ := cfg.PrimaryAndBackupRoutesForChat("309168793")
	if rA.Model != "gemini-4-hydrogen-xhigh" || rA.Profile != "backup" || rA.ReasoningEffort != "" {
		t.Fatalf("unexpected route for 1057020972: %+v", rA)
	}
	if rB.Model != "gemini-3.8-flash" || rB.Profile != "custom" {
		t.Fatalf("unexpected route for 1057196613: %+v", rB)
	}
	if rC.Model != "gpt-6.3-astra" || rC.Profile != "main" {
		t.Fatalf("expected 309168793 to follow global main, got %+v", rC)
	}

	// 3. 重新从磁盘加载持久化文件
	cfg2 := Default()
	cfg2.Model.LLM = "gpt-6.3-astra"
	cfg2.Model.Backup = "gemini-4-hydrogen-xhigh"
	cfg2.LoadChatProfiles(storePath)
	rA2, _ := cfg2.PrimaryAndBackupRoutesForChat("1057020972")
	rB2, _ := cfg2.PrimaryAndBackupRoutesForChat("1057196613")
	if rA2.Model != "gemini-4-hydrogen-xhigh" || rB2.Model != "gemini-3.8-flash" {
		t.Fatalf("expected persisted chat profiles restored, got A=%s B=%s", rA2.Model, rB2.Model)
	}

	// 4. 恢复跟随全局
	if err := cfg2.SetChatProfile("1057020972", "默认"); err != nil {
		t.Fatalf("reset chat profile failed: %v", err)
	}
	if cfg2.ChatProfile("1057020972") != "" {
		t.Fatalf("expected override cleared, got %q", cfg2.ChatProfile("1057020972"))
	}
}
