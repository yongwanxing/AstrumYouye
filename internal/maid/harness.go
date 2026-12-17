package maid

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	dedupeWindow       = 180 * time.Second
	defaultMaxAge      = 15 * time.Minute
	pythonReportedFile = "reported.ok"
	legacyReportedFile = "reported.flag"
	cancelFlagFile     = "cancel.flag"
)

type TaskRequest struct {
	TaskID    string `json:"task_id"`
	Goal      string `json:"goal"`
	ChatID    string `json:"chat_id"`
	Mode      string `json:"mode"`
	Source    string `json:"source"`
	CreatedAt string `json:"created_at"`
}

type TaskResult struct {
	Status string `json:"status"`
	Result string `json:"result"`
	Error  string `json:"error,omitempty"`
}

type TaskStatusSummary struct {
	TaskID string
	Status string
	Goal   string
	Result string
	ModAt  time.Time
}

type recentItem struct {
	at   time.Time
	goal string
}

// HarnessClient 直接复用宿主侧 deploy/maid_runner.py + dsh 的文件协议（tasks/dsh/<task_id>/），
// 实现派单防重、原子写 request.json、状态查询与后台补报巡检。
type HarnessClient struct {
	TasksDir string

	mu     sync.Mutex
	recent map[string][]recentItem
	seq    atomic.Uint64
}

func NewHarnessClient(tasksDir string) *HarnessClient {
	return &HarnessClient{
		TasksDir: tasksDir,
		recent:   map[string][]recentItem{},
	}
}

func (h *HarnessClient) isDuplicate(chatID, goal string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	norm := strings.TrimSpace(goal)
	var kept []recentItem
	dup := false
	for _, it := range h.recent[chatID] {
		if now.Sub(it.at) <= dedupeWindow {
			kept = append(kept, it)
			if strings.TrimSpace(it.goal) == norm {
				dup = true
			}
		}
	}
	h.recent[chatID] = kept
	return dup
}

func (h *HarnessClient) remember(chatID, goal string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.recent[chatID] = append(h.recent[chatID], recentItem{at: time.Now(), goal: goal})
}

func writeJSONAtomic(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d", path, os.Getpid())
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readJSON(path string, dst any) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return json.Unmarshal(data, dst) == nil
}

// Delegate 派发一个后台小女仆任务；短时间内重复目标自动拦截。
func (h *HarnessClient) Delegate(chatID, mode, goal string) (taskID string, deduped bool, err error) {
	goal = strings.TrimSpace(goal)
	if goal == "" {
		return "", false, fmt.Errorf("empty maid goal")
	}
	if h.isDuplicate(chatID, goal) {
		return "", true, nil
	}
	now := time.Now()
	seq := h.seq.Add(1) % 100
	taskID = fmt.Sprintf("%s_%03d_%02d", now.Format("20060102_150405"), os.Getpid()%1000, seq)
	req := TaskRequest{
		TaskID:    taskID,
		Goal:      goal,
		ChatID:    chatID,
		Mode:      mode,
		Source:    "AstrumYouye",
		CreatedAt: now.Format(time.RFC3339),
	}
	reqPath := filepath.Join(h.TasksDir, taskID, "request.json")
	if err := writeJSONAtomic(reqPath, req); err != nil {
		return "", false, err
	}
	h.remember(chatID, goal)
	return taskID, false, nil
}

// ListStatus 查询最近 limit 条小女仆任务状态（进行中/已完成）。
func (h *HarnessClient) ListStatus(limit int) []TaskStatusSummary {
	if limit <= 0 {
		limit = 5
	}
	if limit > 10 {
		limit = 10
	}
	entries, err := os.ReadDir(h.TasksDir)
	if err != nil {
		return nil
	}
	var out []TaskStatusSummary
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		dir := filepath.Join(h.TasksDir, ent.Name())
		info, err := ent.Info()
		if err != nil {
			continue
		}
		var req TaskRequest
		_ = readJSON(filepath.Join(dir, "request.json"), &req)
		var res TaskResult
		hasRes := readJSON(filepath.Join(dir, "result.json"), &res)
		_, lockErr := os.Stat(filepath.Join(dir, "running.lock"))
		_, cancelErr := os.Stat(filepath.Join(dir, cancelFlagFile))
		status := "排队中"
		if cancelErr == nil && !hasRes {
			status = "正在取消"
		} else if lockErr == nil && !hasRes {
			status = "进行中"
		} else if hasRes {
			status = res.Status
			if status == "" {
				status = "已完成"
			}
		}
		summary := strings.ReplaceAll(strings.TrimSpace(res.Result), "\n", " ")
		if runes := []rune(summary); len(runes) > 80 {
			summary = string(runes[:80]) + "…"
		}
		out = append(out, TaskStatusSummary{
			TaskID: ent.Name(),
			Status: status,
			Goal:   strings.ReplaceAll(strings.TrimSpace(req.Goal), "\n", " "),
			Result: summary,
			ModAt:  info.ModTime(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ModAt.After(out[j].ModAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Cancel 立即叫停指定或当前所有「进行中 / 排队中」的小女仆任务：
// 1. 写入 cancel.flag 通知 AstrumMaidRunner 在 0.5 秒内终止整个子进程树；
// 2. 提前写入 reported.ok 静音，避免叫停后重复补报刷屏；
// 3. 尚未被 runner 认领的排队任务直接写 canceled 的 result.json。
func (h *HarnessClient) Cancel(taskID string) ([]string, error) {
	if h == nil || strings.TrimSpace(h.TasksDir) == "" {
		return nil, fmt.Errorf("tasks dir not configured")
	}
	targetID := strings.TrimSpace(taskID)
	var targets []string
	if targetID != "" {
		if strings.Contains(targetID, "/") || strings.Contains(targetID, "\\") || strings.Contains(targetID, "..") {
			return nil, fmt.Errorf("invalid task_id")
		}
		dir := filepath.Join(h.TasksDir, targetID)
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			return nil, fmt.Errorf("未找到任务 %s", targetID)
		}
		targets = []string{targetID}
	} else {
		entries, err := os.ReadDir(h.TasksDir)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, nil
			}
			return nil, err
		}
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			dir := filepath.Join(h.TasksDir, ent.Name())
			if _, err := os.Stat(filepath.Join(dir, "result.json")); err == nil {
				continue
			}
			if _, err := os.Stat(filepath.Join(dir, "request.json")); err != nil {
				continue
			}
			targets = append(targets, ent.Name())
		}
	}

	now := time.Now()
	nowStr := now.Format(time.RFC3339)
	var canceled []string
	for _, id := range targets {
		dir := filepath.Join(h.TasksDir, id)
		if _, err := os.Stat(filepath.Join(dir, "result.json")); err == nil {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, cancelFlagFile), []byte(nowStr+"\n"), 0o644); err != nil {
			return canceled, err
		}
		// 提前静音，防止叫停后 WatchLoop 再次补报
		_ = os.WriteFile(filepath.Join(dir, pythonReportedFile), []byte(nowStr), 0o644)
		// 尚未启动的排队任务直接收尾
		if _, lockErr := os.Stat(filepath.Join(dir, "running.lock")); lockErr != nil {
			_ = writeJSONAtomic(filepath.Join(dir, "result.json"), TaskResult{
				Status: "canceled",
				Result: "任务已在排队阶段被主人叫停取消。",
			})
		}
		canceled = append(canceled, id)
	}
	sort.Strings(canceled)
	return canceled, nil
}

// ScanOptions 控制补报巡检的安全围栏：
// 1. 兼容 Python 的 reported.ok（与 reported.flag），绝不重复播报历史已汇报任务；
// 2. MaxAge 截断超过时效的陈年任务（默认 15 分钟）；
// 3. AllowedChat 强校验授权群/私聊目标，未授权目标直接跳过且不篡改其目录；
// 4. OnlySource 可在灰度共存期仅认领 AstrumYouye 自己派发的任务，避免与 Python 抢单。
type ScanOptions struct {
	AllowedChat func(chatID, mode string) bool
	OnlySource  string
	MaxAge      time.Duration
}

// ScanUnreported 扫描近期已完成但尚未汇报的授权任务，原子写入 reported.ok 防止重复播报。
func (h *HarnessClient) ScanUnreported(opts ScanOptions, onReport func(req TaskRequest, res TaskResult)) {
	entries, err := os.ReadDir(h.TasksDir)
	if err != nil {
		return
	}
	maxAge := opts.MaxAge
	if maxAge <= 0 {
		maxAge = defaultMaxAge
	}
	now := time.Now()
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		dir := filepath.Join(h.TasksDir, ent.Name())
		// 同时识别 Python 的 reported.ok 与旧版 reported.flag
		if _, err := os.Stat(filepath.Join(dir, pythonReportedFile)); err == nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, legacyReportedFile)); err == nil {
			continue
		}
		resPath := filepath.Join(dir, "result.json")
		resInfo, err := os.Stat(resPath)
		if err != nil {
			continue
		}
		// 严禁翻旧账：超过 MaxAge 的历史完成任务一律静默跳过
		if now.Sub(resInfo.ModTime()) > maxAge {
			continue
		}
		var res TaskResult
		if !readJSON(resPath, &res) {
			continue
		}
		var req TaskRequest
		if !readJSON(filepath.Join(dir, "request.json"), &req) || strings.TrimSpace(req.ChatID) == "" {
			continue
		}
		if opts.OnlySource != "" && req.Source != opts.OnlySource {
			continue
		}
		if opts.AllowedChat != nil && !opts.AllowedChat(req.ChatID, req.Mode) {
			continue
		}
		// 统一写入与 Python 一致的 reported.ok，先落盘再回调防双播
		if err := os.WriteFile(filepath.Join(dir, pythonReportedFile), []byte(now.Format(time.RFC3339)), 0o644); err != nil {
			continue
		}
		if onReport != nil {
			onReport(req, res)
		}
	}
}

// WatchLoop 后台 30 秒补报巡检（带授权围栏、时效截断与 reported.ok 协议兼容）。
func (h *HarnessClient) WatchLoop(ctx context.Context, interval time.Duration, opts ScanOptions, onReport func(req TaskRequest, res TaskResult)) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.ScanUnreported(opts, onReport)
		}
	}
}
