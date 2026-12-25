package maid

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMaidDelegateDedupeStatusAndReport(t *testing.T) {
	dir := t.TempDir()
	h := NewHarnessClient(dir)

	id, dup, err := h.Delegate("1057020972", "group", "整理一份架构报告")
	if err != nil || dup || id == "" {
		t.Fatalf("delegate failed: id=%q dup=%v err=%v", id, dup, err)
	}
	// 180s 内重复派单被拦截
	_, dup2, err := h.Delegate("1057020972", "group", "整理一份架构报告")
	if err != nil || !dup2 {
		t.Fatalf("expected duplicate intercepted, dup=%v err=%v", dup2, err)
	}

	// 模拟宿主侧 maid_runner 写回 result.json
	resBytes, _ := json.Marshal(TaskResult{Status: "completed", Result: "报告已生成完成"})
	if err := os.WriteFile(filepath.Join(dir, id, "result.json"), resBytes, 0o644); err != nil {
		t.Fatalf("write result.json: %v", err)
	}

	list := h.ListStatus(5)
	if len(list) != 1 || list[0].Status != "completed" || list[0].Goal != "整理一份架构报告" {
		t.Fatalf("unexpected status list: %+v", list)
	}

	// 补报巡检只汇报一次，并写入与 Python 一致的 reported.ok
	opts := ScanOptions{
		AllowedChat: func(chatID, mode string) bool { return chatID == "1057020972" },
		MaxAge:      15 * time.Minute,
	}
	reported := 0
	h.ScanUnreported(opts, func(req TaskRequest, res TaskResult) {
		if req.ChatID == "1057020972" && res.Result == "报告已生成完成" {
			reported++
		}
	})
	h.ScanUnreported(opts, func(_ TaskRequest, _ TaskResult) { reported++ })
	if reported != 1 {
		t.Fatalf("expected exactly 1 report, got %d", reported)
	}
	if _, err := os.Stat(filepath.Join(dir, id, "reported.ok")); err != nil {
		t.Fatalf("expected Python-compatible reported.ok marker, err=%v", err)
	}
}

func TestMaidScanSafetyGuards(t *testing.T) {
	dir := t.TempDir()
	h := NewHarnessClient(dir)

	makeTask := func(id, chatID, source string, withPythonOK bool, age time.Duration) {
		tdir := filepath.Join(dir, id)
		_ = os.MkdirAll(tdir, 0o755)
		reqB, _ := json.Marshal(TaskRequest{TaskID: id, Goal: "test " + id, ChatID: chatID, Mode: "group", Source: source})
		resB, _ := json.Marshal(TaskResult{Status: "completed", Result: "done"})
		_ = os.WriteFile(filepath.Join(tdir, "request.json"), reqB, 0o644)
		resPath := filepath.Join(tdir, "result.json")
		_ = os.WriteFile(resPath, resB, 0o644)
		if age > 0 {
			old := time.Now().Add(-age)
			_ = os.Chtimes(resPath, old, old)
		}
		if withPythonOK {
			_ = os.WriteFile(filepath.Join(tdir, "reported.ok"), []byte("ok"), 0o644)
		}
	}

	// 1. Python 已通过 reported.ok 汇报过的任务 -> 绝不重播
	makeTask("t_py_ok", "1057020972", "AstrumYouye", true, 0)
	// 2. 超过 15 分钟的历史任务 -> 绝不翻旧账
	makeTask("t_stale", "1057020972", "AstrumYouye", false, 30*time.Minute)
	// 3. 未授权群聊的任务 -> 绝不发送，且不写 reported.ok
	makeTask("t_unauth", "999999999", "AstrumYouye", false, 0)
	// 4. Python 派发的任务在 OnlySource="AstrumYouye" 时 -> 绝不抢单
	makeTask("t_other_src", "1057020972", "toolchain", false, 0)
	// 5. 唯一合法的新任务 -> 应当汇报
	makeTask("t_valid", "1057020972", "AstrumYouye", false, 0)

	var got []string
	h.ScanUnreported(ScanOptions{
		AllowedChat: func(chatID, mode string) bool { return chatID == "1057020972" && mode == "group" },
		OnlySource:  "AstrumYouye",
		MaxAge:      15 * time.Minute,
	}, func(req TaskRequest, _ TaskResult) {
		got = append(got, req.TaskID)
	})

	if len(got) != 1 || got[0] != "t_valid" {
		t.Fatalf("expected only [t_valid], got %v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "t_unauth", "reported.ok")); err == nil {
		t.Fatalf("unauthorized task directory should not be touched")
	}
}


func TestHarnessCancelRunningAndQueuedTasks(t *testing.T) {
	dir := t.TempDir()
	h := NewHarnessClient(dir)

	// 1. 创建一个排队中任务 + 一个运行中任务
	idQueued, _, err := h.Delegate("G_TEST", "group", "排队中的测试任务")
	if err != nil {
		t.Fatalf("delegate queued: %v", err)
	}
	idRunning, _, err := h.Delegate("G_TEST", "group", "运行中的测试任务")
	if err != nil {
		t.Fatalf("delegate running: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, idRunning, "running.lock"), []byte("12345\n"), 0o644); err != nil {
		t.Fatalf("write lock: %v", err)
	}

	canceled, err := h.Cancel("")
	if err != nil {
		t.Fatalf("cancel all failed: %v", err)
	}
	if len(canceled) != 2 {
		t.Fatalf("expected 2 canceled tasks, got %v", canceled)
	}
	// 运行中任务应写入 cancel.flag + reported.ok
	if _, err := os.Stat(filepath.Join(dir, idRunning, cancelFlagFile)); err != nil {
		t.Fatalf("expected cancel.flag on running task: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, idRunning, pythonReportedFile)); err != nil {
		t.Fatalf("expected reported.ok on canceled running task: %v", err)
	}
	// 排队中任务应直接收尾为 canceled 的 result.json
	var qRes TaskResult
	if !readJSON(filepath.Join(dir, idQueued, "result.json"), &qRes) || qRes.Status != "canceled" {
		t.Fatalf("expected queued task marked canceled, got %+v", qRes)
	}
}

func TestHarnessResumeAndDetail(t *testing.T) {
	dir := t.TempDir()
	h := NewHarnessClient(dir)

	origID, _, err := h.Delegate("G_TEST", "group", "整理 20 套题库")
	if err != nil {
		t.Fatalf("delegate orig: %v", err)
	}
	origDir := filepath.Join(dir, origID)
	_ = writeJSONAtomic(filepath.Join(origDir, "status.json"), TaskProgress{
		Status: "failed", TaskID: origID, SessionID: "session-abc-123", WorkDir: "/tmp/ws", Steps: 4, LastTool: "bash", Elapsed: 12.5,
	})
	_ = writeJSONAtomic(filepath.Join(origDir, "result.json"), TaskResult{
		Status: "failed", Result: "[harness 报错] balance insufficient", Detail: "exit 1", SessionID: "session-abc-123", WorkDir: "/tmp/ws", Steps: 4, Elapsed: 12.5,
	})
	_ = os.WriteFile(filepath.Join(origDir, "events.jsonl"), []byte("{\"type\":\"session\",\"sessionId\":\"session-abc-123\"}\n{\"type\":\"tool_call\",\"tool\":\"bash\"}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(origDir, "stderr.log"), []byte("insufficient quota\n"), 0o644)

	list := h.ListStatus(5)
	if len(list) != 1 || !list[0].CanResume || list[0].SessionID != "session-abc-123" || list[0].Steps != 4 {
		t.Fatalf("unexpected ListStatus: %+v", list)
	}

	detail, err := h.ReadTaskDetail(origID)
	if err != nil || detail.SessionID != "session-abc-123" || len(detail.Events) != 2 || !strings.Contains(detail.Stderr, "insufficient quota") {
		t.Fatalf("unexpected ReadTaskDetail: err=%v detail=%+v", err, detail)
	}

	newID, sid, err := h.Resume(origID, "", "", "充完钱啦，接着继续")
	if err != nil || sid != "session-abc-123" || newID == "" || newID == origID {
		t.Fatalf("resume failed: newID=%q sid=%q err=%v", newID, sid, err)
	}
	var resumedReq TaskRequest
	if !readJSON(filepath.Join(dir, newID, "request.json"), &resumedReq) {
		t.Fatalf("missing resumed request.json")
	}
	if resumedReq.SessionID != "session-abc-123" || resumedReq.WorkDir != "/tmp/ws" || resumedReq.ResumeFrom != origID {
		t.Fatalf("unexpected resumed request: %+v", resumedReq)
	}
}
