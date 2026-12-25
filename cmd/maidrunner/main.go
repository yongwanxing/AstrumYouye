package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	defaultTimeoutSec = 1800
	maxTimeoutSec     = 3600
	resultMaxChars    = 12000
)

type runnerConfig struct {
	Root           string
	TasksDir       string
	WorkRoot       string
	LogFile        string
	NodeBin        string
	NodeVer        string
	NodeHasMain    bool
	DSHBin         string
	DSHHome        string
	TmpDir         string
	Profile        string
	PermissionMode string
	APIKey         string
	PollEvery      time.Duration
	DefaultWait    time.Duration
}

type taskRequest struct {
	TaskID     string `json:"task_id"`
	Goal       string `json:"goal"`
	SessionID  string `json:"session_id"`
	WorkDir    string `json:"workdir"`
	ResumeFrom string `json:"resume_from"`
	TimeoutS   int    `json:"timeout_s"`
}

type taskProgress struct {
	Status    string   `json:"status"`
	TaskID    string   `json:"task_id"`
	SessionID string   `json:"session_id,omitempty"`
	WorkDir   string   `json:"workdir,omitempty"`
	Steps     int      `json:"steps"`
	LastTool  string   `json:"last_tool,omitempty"`
	Tools     []string `json:"tools,omitempty"`
	Elapsed   float64  `json:"elapsed"`
	UpdatedAt string   `json:"updated_at"`
}

type taskResult struct {
	Status     string   `json:"status"`
	Result     string   `json:"result"`
	Detail     string   `json:"detail"`
	SessionID  string   `json:"session_id"`
	WorkDir    string   `json:"workdir,omitempty"`
	TaskID     string   `json:"task_id"`
	Steps      int      `json:"steps"`
	Tools      []string `json:"tools"`
	Elapsed    float64  `json:"elapsed"`
	FinishedAt string   `json:"finished_at"`
}

func main() {
	rootFlag := flag.String("root", "", "AstrumYouye 根目录（默认自动推算）")
	once := flag.Bool("once", false, "仅处理最多一个排队任务后退出")
	printEnv := flag.Bool("print-env", false, "打印探测到的运行环境并退出")
	flag.Parse()

	cfg := resolveConfig(*rootFlag)
	if *printEnv {
		fmt.Printf("ROOT=%s\nTASKS=%s\nWORKSPACE=%s\nNODE_BIN=%s (%s, import.meta.main=%v)\nDSH_BIN=%s\nDSH_HOME=%s\nTMPDIR=%s\nPROFILE=%s\nPERMISSION_MODE=%s\nAPI_KEY_SET=%v\n",
			cfg.Root, cfg.TasksDir, cfg.WorkRoot, cfg.NodeBin, cfg.NodeVer, cfg.NodeHasMain, cfg.DSHBin, cfg.DSHHome, cfg.TmpDir, cfg.Profile, cfg.PermissionMode, cfg.APIKey != "")
		return
	}

	_ = os.MkdirAll(cfg.TasksDir, 0o755)
	_ = os.MkdirAll(cfg.WorkRoot, 0o755)
	_ = os.MkdirAll(filepath.Dir(cfg.LogFile), 0o755)

	logf(cfg.LogFile, "AstrumMaidRunner 启动 | root=%s tasks=%s node=%s(%s,main=%v) dsh=%s home=%s profile=%s perm=%s env_key=%v",
		cfg.Root, cfg.TasksDir, cfg.NodeBin, cfg.NodeVer, cfg.NodeHasMain, cfg.DSHBin, cfg.DSHHome, cfg.Profile, cfg.PermissionMode, cfg.APIKey != "")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *once {
		ran := scanOnce(ctx, cfg)
		logf(cfg.LogFile, "--once 结束 (ran=%v)", ran)
		return
	}

	ticker := time.NewTicker(cfg.PollEvery)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			logf(cfg.LogFile, "收到退出信号，安全停止")
			return
		}
		if scanOnce(ctx, cfg) {
			continue
		}
		select {
		case <-ctx.Done():
			logf(cfg.LogFile, "收到退出信号，安全停止")
			return
		case <-ticker.C:
		}
	}
}

func resolveConfig(rootFlag string) runnerConfig {
	root := strings.TrimSpace(rootFlag)
	if root == "" {
		root = strings.TrimSpace(os.Getenv("ASTRUM_ROOT"))
	}
	if root == "" {
		root = strings.TrimSpace(os.Getenv("YUKI_ROOT"))
	}
	if root == "" {
		if exe, err := os.Executable(); err == nil {
			dir := filepath.Dir(exe)
			if filepath.Base(dir) == "bin" {
				root = filepath.Dir(dir)
			}
		}
	}
	if root == "" {
		root = "/root/AstrumYouye"
	}
	root, _ = filepath.Abs(root)

	dshHome := firstExistingDir(
		strings.TrimSpace(os.Getenv("YUKI_DSH_HOME")),
		"/root/dsh/home",
		filepath.Join(root, "deploy", "dsh-home"),
		"/root/Yuki-Chan-Bot/deploy/dsh-home",
	)
	if dshHome == "" {
		if home, err := os.UserHomeDir(); err == nil {
			dshHome = filepath.Join(home, ".dsh")
		}
	}

	dshBin := firstExistingFile(
		strings.TrimSpace(os.Getenv("YUKI_DSH_BIN")),
		"/root/dsh/node_modules/.bin/dsh",
		filepath.Join(root, "deploy", "dsh-runtime", "node_modules", ".bin", "dsh"),
		"/root/Yuki-Chan-Bot/deploy/dsh-runtime/node_modules/.bin/dsh",
	)
	if dshBin == "" {
		if p, err := exec.LookPath("dsh"); err == nil {
			dshBin = p
		} else {
			dshBin = "dsh"
		}
	}

	profile := strings.TrimSpace(os.Getenv("YUKI_MAID_PROFILE"))
	if profile == "" {
		profile = "yuki-maid"
	}
	if profile != "" && dshHome != "" {
		pDir := filepath.Join(dshHome, "profiles", profile)
		if _, err := os.Stat(pDir); err != nil {
			profile = "headless"
		}
	}

	permMode := strings.TrimSpace(os.Getenv("YUKI_MAID_PERMISSION_MODE"))
	if permMode == "" {
		permMode = "workspace-write"
	}
	tmpDir := strings.TrimSpace(os.Getenv("TMPDIR"))
	if tmpDir == "" && dshHome != "" {
		tmpDir = filepath.Join(dshHome, "tmp")
	}

	nodeBin, nodeVer, nodeHasMain := resolveNodeBin()

	apiKey := ""
	hasCredFile := dshHome != "" && fileExists(filepath.Join(dshHome, ".credentials.yaml"))
	if !hasCredFile || strings.TrimSpace(os.Getenv("YUKI_FORCE_API_KEY")) == "1" {
		apiKey = readAPIKey(dshHome, root)
	}

	return runnerConfig{
		Root:           root,
		TasksDir:       filepath.Join(root, "tasks", "dsh"),
		WorkRoot:       filepath.Join(root, "workspace"),
		LogFile:        filepath.Join(root, "logs", "maid_runner.log"),
		NodeBin:        nodeBin,
		NodeVer:        nodeVer,
		NodeHasMain:    nodeHasMain,
		DSHBin:         dshBin,
		DSHHome:        dshHome,
		TmpDir:         tmpDir,
		Profile:        profile,
		PermissionMode: permMode,
		APIKey:         apiKey,
		PollEvery:      2 * time.Second,
		DefaultWait:    time.Duration(defaultTimeoutSec) * time.Second,
	}
}

// resolveNodeBin 扫描 PATH 与 nvm/fnm/volta/n/opt/home 等常见目录，
// 实测是否满足 dsh 所需全部 Node >= 22.18 特性（globSync / createZstdCompress / Promise.withResolvers / import.meta.main）。
func resolveNodeBin() (bin, ver string, hasMain bool) {
	var cands []string
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" {
			return
		}
		if st, err := os.Stat(p); err != nil || st.IsDir() {
			return
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if !seen[p] {
			seen[p] = true
			cands = append(cands, p)
		}
	}

	if envNode := strings.TrimSpace(os.Getenv("YUKI_NODE_BIN")); envNode != "" {
		add(envNode)
	}
	for _, preferred := range []string{
		"/root/.local/node24/bin/node",
	} {
		add(preferred)
	}
	if p, err := exec.LookPath("node"); err == nil {
		add(p)
	}
	home, _ := os.UserHomeDir()
	globs := []string{
		"/root/.local/node*/bin/node",
		"/root/.nvm/versions/node/*/bin/node",
		"/root/.fnm/node-versions/*/installation/bin/node",
		"/root/.local/share/fnm/node-versions/*/installation/bin/node",
		"/root/.local/share/mise/installs/node/*/bin/node",
		"/root/.asdf/installs/nodejs/*/bin/node",
		"/usr/local/n/versions/node/*/bin/node",
		"/opt/node*/bin/node",
		"/usr/local/node*/bin/node",
		"/home/*/.nvm/versions/node/*/bin/node",
		"/home/*/.fnm/node-versions/*/installation/bin/node",
		"/home/*/.local/share/fnm/node-versions/*/installation/bin/node",
		"/home/*/.volta/bin/node",
	}
	if home != "" && home != "/root" {
		globs = append(globs,
			filepath.Join(home, ".nvm/versions/node/*/bin/node"),
			filepath.Join(home, ".fnm/node-versions/*/installation/bin/node"),
		)
	}
	for _, g := range globs {
		if ms, err := filepath.Glob(g); err == nil {
			sort.Sort(sort.Reverse(sort.StringSlice(ms)))
			for _, m := range ms {
				add(m)
			}
		}
	}
	for _, fixed := range []string{
		"/root/.volta/bin/node",
		"/root/.local/bin/node",
		"/opt/node/bin/node",
		"/usr/local/bin/node",
		"/usr/bin/node",
	} {
		add(fixed)
	}

	var fallbackBin, fallbackVer string
	probe := `import { globSync } from "node:fs"; import { createZstdCompress } from "node:zlib"; process.exit(typeof globSync==="function" && typeof createZstdCompress==="function" && typeof Promise.withResolvers==="function" && Boolean(import.meta.main) ? 0 : 1);`
	for _, c := range cands {
		out, err := exec.Command(c, "-v").Output()
		if err != nil {
			continue
		}
		v := strings.TrimSpace(string(out))
		if fallbackBin == "" {
			fallbackBin, fallbackVer = c, v
		}
		chk := exec.Command(c, "--input-type=module", "-e", probe)
		if chk.Run() == nil {
			return c, v, true
		}
	}
	if fallbackBin != "" {
		return fallbackBin, fallbackVer, false
	}
	return "node", "unknown", false
}

func firstExistingDir(paths ...string) string {
	for _, p := range paths {
		if p == "" {
			continue
		}
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return p
		}
	}
	return ""
}

func fileExists(p string) bool {
	if p == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func firstExistingFile(paths ...string) string {
	for _, p := range paths {
		if p == "" {
			continue
		}
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

var credKeyRe = regexp.MustCompile(`(?m)^\s*DEEPSEEK_API_KEY\s*:\s*['"]?([^\s'"]+)['"]?\s*$`)
var yamlDSKeyRe = regexp.MustCompile(`(?m)^\s*(?:deepseek_api_key|backup_api_key)\s*:\s*['"]?([^\s'"]+)['"]?\s*$`)

func readAPIKey(dshHome, root string) string {
	if k := strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY")); k != "" {
		return k
	}
	var candFiles []string
	if home, err := os.UserHomeDir(); err == nil {
		candFiles = append(candFiles, filepath.Join(home, ".dsh", ".credentials.yaml"))
	}
	if dshHome != "" {
		candFiles = append(candFiles, filepath.Join(dshHome, ".credentials.yaml"))
	}
	for _, f := range candFiles {
		if b, err := os.ReadFile(f); err == nil {
			if m := credKeyRe.FindSubmatch(b); len(m) >= 2 {
				return strings.TrimSpace(string(m[1]))
			}
		}
	}
	// 兜底从 config.yaml 读取 deepseek_api_key
	if b, err := os.ReadFile(filepath.Join(root, "configs", "config.yaml")); err == nil {
		if m := yamlDSKeyRe.FindSubmatch(b); len(m) >= 2 {
			return strings.TrimSpace(string(m[1]))
		}
	}
	return ""
}

func logf(logFile, format string, args ...any) {
	line := fmt.Sprintf("[%s] %s", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
	fmt.Println(line)
	if logFile == "" {
		return
	}
	if f, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		_, _ = f.WriteString(line + "\n")
		_ = f.Close()
	}
}

func scanOnce(ctx context.Context, cfg runnerConfig) bool {
	entries, err := os.ReadDir(cfg.TasksDir)
	if err != nil {
		return false
	}
	var dirs []string
	for _, ent := range entries {
		if ent.IsDir() {
			dirs = append(dirs, ent.Name())
		}
	}
	sort.Strings(dirs)

	for _, name := range dirs {
		taskDir := filepath.Join(cfg.TasksDir, name)
		resPath := filepath.Join(taskDir, "result.json")
		lockPath := filepath.Join(taskDir, "running.lock")
		cancelPath := filepath.Join(taskDir, "cancel.flag")
		if _, err := os.Stat(resPath); err == nil {
			continue
		}
		if _, err := os.Stat(cancelPath); err == nil {
			_ = writeJSONAtomic(resPath, taskResult{
				Status:     "canceled",
				Result:     "任务在启动前已被主人叫停取消。",
				TaskID:     name,
				FinishedAt: time.Now().Format("2006-01-02T15:04:05"),
			})
			logf(cfg.LogFile, "[%s] 检测到 cancel.flag，已跳过启动", name)
			continue
		}
		if _, err := os.Stat(lockPath); err == nil {
			continue
		}
		rawReq, err := os.ReadFile(filepath.Join(taskDir, "request.json"))
		if err != nil {
			continue
		}
		var req taskRequest
		if err := json.Unmarshal(rawReq, &req); err != nil {
			continue
		}

		// 原子独占锁
		lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			continue
		}
		_, _ = fmt.Fprintf(lf, "%d %s\n", os.Getpid(), time.Now().Format(time.RFC3339))
		_ = lf.Close()

		func() {
			defer func() { _ = os.Remove(lockPath) }()
			runTask(ctx, cfg, name, taskDir, req)
		}()
		return true
	}
	return false
}

func writeJSONAtomic(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d", path, os.Getpid())
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func runTask(ctx context.Context, cfg runnerConfig, taskID, taskDir string, req taskRequest) {
	started := time.Now()
	goal := strings.TrimSpace(req.Goal)
	resPath := filepath.Join(taskDir, "result.json")
	statusPath := filepath.Join(taskDir, "status.json")
	eventsPath := filepath.Join(taskDir, "events.jsonl")
	stderrPath := filepath.Join(taskDir, "stderr.log")

	workdir := strings.TrimSpace(req.WorkDir)
	if workdir == "" {
		workdir = cfg.WorkRoot
	}
	_ = os.MkdirAll(workdir, 0o755)

	var (
		sessionID = strings.TrimSpace(req.SessionID)
		steps     int
		toolsUsed []string
		lastTexts []string
		lastTool  string
		finalText string
	)

	writeProgress := func(st string) {
		tailTools := toolsUsed
		if len(tailTools) > 12 {
			tailTools = tailTools[len(tailTools)-12:]
		}
		elapsed := float64(int(time.Since(started).Seconds()*10)) / 10.0
		_ = writeJSONAtomic(statusPath, taskProgress{
			Status:    st,
			TaskID:    taskID,
			SessionID: sessionID,
			WorkDir:   workdir,
			Steps:     steps,
			LastTool:  lastTool,
			Tools:     tailTools,
			Elapsed:   elapsed,
			UpdatedAt: time.Now().Format("2006-01-02 15:04:05"),
		})
	}

	finish := func(status, detail string) {
		text := strings.TrimSpace(finalText)
		if text == "" && status != "finished" {
			var bits []string
			if len(lastTexts) > 0 {
				t := lastTexts[len(lastTexts)-1]
				if r := []rune(t); len(r) > 600 {
					t = string(r[:600])
				}
				bits = append(bits, "最后的话："+t)
			}
			if lastTool != "" {
				bits = append(bits, "最后一个动作："+lastTool)
			}
			if len(toolsUsed) > 0 {
				tail := toolsUsed
				if len(tail) > 6 {
					tail = tail[len(tail)-6:]
				}
				bits = append(bits, fmt.Sprintf("共 %d 步，工具序列（尾段）：%v", steps, tail))
			}
			text = strings.TrimSpace(fmt.Sprintf("[任务未完成：%s] %s\n%s", status, detail, strings.Join(bits, "\n")))
		}
		if text == "" {
			text = detail
		}
		if r := []rune(text); len(r) > resultMaxChars {
			text = string(r[:resultMaxChars])
		}
		if r := []rune(detail); len(r) > 3000 {
			detail = string(r[len(r)-3000:])
		}
		tailTools := toolsUsed
		if len(tailTools) > 40 {
			tailTools = tailTools[len(tailTools)-40:]
		}
		elapsed := float64(int(time.Since(started).Seconds()*10)) / 10.0
		payload := taskResult{
			Status:     status,
			Result:     text,
			Detail:     detail,
			SessionID:  sessionID,
			WorkDir:    workdir,
			TaskID:     taskID,
			Steps:      steps,
			Tools:      tailTools,
			Elapsed:    elapsed,
			FinishedAt: time.Now().Format("2006-01-02T15:04:05"),
		}
		_ = writeJSONAtomic(resPath, payload)
		writeProgress(status)
		preview := text
		if r := []rune(preview); len(r) > 120 {
			preview = string(r[:120]) + "…"
		}
		logf(cfg.LogFile, "[%s] %s: %.1fs / %d步 (sid=%s) | %s", taskID, status, elapsed, steps, sessionID, strings.ReplaceAll(preview, "\n", " "))
	}

	if goal == "" {
		finish("failed", "request.json 缺少 goal")
		return
	}
	timeoutS := req.TimeoutS
	if timeoutS <= 0 {
		timeoutS = defaultTimeoutSec
	}
	if timeoutS > maxTimeoutSec {
		timeoutS = maxTimeoutSec
	}
	writeProgress("running")

	args := []string{}
	if cfg.Profile != "" {
		args = append(args, "--profile", cfg.Profile)
	}
	args = append(args, "--json")
	if cfg.PermissionMode != "" {
		args = append(args, "--permission-mode", cfg.PermissionMode, "--approval-policy", "never")
	}
	if rs := strings.TrimSpace(req.SessionID); rs != "" {
		args = append(args, "--session-id", rs)
		logf(cfg.LogFile, "[%s] 续做已有 session %s (cwd=%s)", taskID, rs, workdir)
	}
	args = append(args, "-")

	goalPrev := goal
	if r := []rune(goalPrev); len(r) > 100 {
		goalPrev = string(r[:100]) + "…"
	}
	logf(cfg.LogFile, "[%s] 启动: %s (cwd=%s, 上限 %ds)", taskID, goalPrev, workdir, timeoutS)

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutS)*time.Second)
	defer cancel()

	if !cfg.NodeHasMain {
		finish("failed", fmt.Sprintf("当前检测到的 Node 版本过旧(%s @ %s)，@deepseek-ai/dsh 需要 Node.js >= 22.18（推荐 Node 22/24）。请在服务器安装新版 Node 或在 astrum-maid-runner.service 设置 YUKI_NODE_BIN 后重启小女仆服务。", cfg.NodeVer, cfg.NodeBin))
		return
	}
	var cmd *exec.Cmd
	if cfg.NodeBin != "" && cfg.NodeBin != "node" {
		cmd = exec.Command(cfg.NodeBin, append([]string{cfg.DSHBin}, args...)...)
	} else {
		cmd = exec.Command(cfg.DSHBin, args...)
	}
	cmd.Dir = workdir
	setProcessGroup(cmd)
	env := []string{}
	origPath := ""
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "PATH=") {
			origPath = strings.TrimPrefix(kv, "PATH=")
			continue
		}
		if strings.HasPrefix(kv, "DSH_HOME=") || strings.HasPrefix(kv, "DEEPSEEK_API_KEY=") {
			continue
		}
		env = append(env, kv)
	}
	if cfg.NodeBin != "" && filepath.IsAbs(cfg.NodeBin) {
		nodeDir := filepath.Dir(cfg.NodeBin)
		if origPath != "" {
			env = append(env, "PATH="+nodeDir+string(os.PathListSeparator)+origPath)
		} else {
			env = append(env, "PATH="+nodeDir+":/usr/local/bin:/usr/bin:/bin")
		}
	} else if origPath != "" {
		env = append(env, "PATH="+origPath)
	}
	if cfg.DSHHome != "" {
		env = append(env, "DSH_HOME="+cfg.DSHHome)
	}
	if cfg.TmpDir != "" {
		_ = os.MkdirAll(cfg.TmpDir, 0o700)
		env = append(env, "TMPDIR="+cfg.TmpDir)
	}
	if cfg.APIKey != "" {
		env = append(env, "DEEPSEEK_API_KEY="+cfg.APIKey)
	}
	env = append(env, "NO_PROXY=127.0.0.1,localhost")
	cmd.Env = env

	stderrFile, err := os.OpenFile(stderrPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		finish("failed", "创建 stderr.log 失败: "+err.Error())
		return
	}
	defer stderrFile.Close()
	cmd.Stderr = stderrFile

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		finish("failed", "打开 stdin 失败: "+err.Error())
		return
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		finish("failed", "打开 stdout 失败: "+err.Error())
		return
	}
	if err := cmd.Start(); err != nil {
		finish("failed", "无法启动 dsh: "+err.Error())
		return
	}

	// 超时或收到 cancel.flag 紧急叫停信号时，立即干掉整个子进程组
	watchDone := make(chan struct{})
	cancelPath := filepath.Join(taskDir, "cancel.flag")
	var timedOut atomic.Bool
	var canceledByUser atomic.Bool
	go func() {
		ct := time.NewTicker(500 * time.Millisecond)
		defer ct.Stop()
		for {
			select {
			case <-runCtx.Done():
				timedOut.Store(true)
				killProcessTree(cmd)
				return
			case <-ct.C:
				if _, err := os.Stat(cancelPath); err == nil {
					canceledByUser.Store(true)
					logf(cfg.LogFile, "[%s] 收到 cancel.flag 紧急叫停信号，立即终止进程组", taskID)
					killProcessTree(cmd)
					return
				}
			case <-watchDone:
				return
			}
		}
	}()

	go func() {
		_, _ = io.WriteString(stdinPipe, goal+"\n")
		_ = stdinPipe.Close()
	}()

	evFile, _ := os.OpenFile(eventsPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	scanner := bufio.NewScanner(stdoutPipe)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if evFile != nil {
			_, _ = evFile.WriteString(line + "\n")
		}
		var ev map[string]any
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		kind, _ := ev["type"].(string)
		switch kind {
		case "session":
			if sid, ok := ev["sessionId"].(string); ok && sid != "" {
				sessionID = sid
				writeProgress("running")
			}
		case "status":
			if phase, _ := ev["phase"].(string); phase == "step_start" {
				if f, ok := ev["step"].(float64); ok && int(f) > steps {
					steps = int(f)
					writeProgress("running")
				}
			}
		case "text":
			if t, ok := ev["text"].(string); ok && strings.TrimSpace(t) != "" {
				t = strings.TrimSpace(t)
				if r := []rune(t); len(r) > 1500 {
					t = string(r[:1500])
				}
				lastTexts = append(lastTexts, t)
				if len(lastTexts) > 5 {
					lastTexts = lastTexts[len(lastTexts)-5:]
				}
			}
		case "tool_call":
			if tn, ok := ev["tool"].(string); ok && tn != "" {
				toolsUsed = append(toolsUsed, tn)
				lastTool = tn
				writeProgress("running")
			}
		case "final":
			if t, ok := ev["text"].(string); ok && strings.TrimSpace(t) != "" {
				finalText = t
			}
			if finalText == "" {
				if reason, ok := ev["reason"].(map[string]any); ok && reason["kind"] == "error" {
					finalText = fmt.Sprintf("[harness 报错] %v", reason["error"])
				}
			}
		case "turn_end":
			if reason, ok := ev["reason"].(map[string]any); ok && reason["kind"] == "error" && finalText == "" {
				finalText = fmt.Sprintf("[harness 报错] %v", reason["error"])
			}
		case "error":
			if msg, ok := ev["message"].(string); ok && strings.TrimSpace(msg) != "" && finalText == "" {
				finalText = "[harness 报错] " + strings.TrimSpace(msg)
			}
		}
	}
	if evFile != nil {
		_ = evFile.Close()
	}

	waitErr := cmd.Wait()
	close(watchDone)

	if canceledByUser.Load() {
		finish("canceled", fmt.Sprintf("任务已被主人主动叫停终止（已执行 %d 步）", steps))
		return
	}
	if timedOut.Load() {
		finish("timeout", fmt.Sprintf("超过 %ds 上限，已终止（进度：%d 步）", timeoutS, steps))
		return
	}
	if waitErr != nil {
		tail := readTailText(stderrPath, 1200)
		if strings.TrimSpace(finalText) != "" {
			finish("finished", fmt.Sprintf("退出异常(%v)：%s", waitErr, tail))
			return
		}
		finish("failed", fmt.Sprintf("退出异常(%v)：%s", waitErr, tail))
		return
	}
	if strings.TrimSpace(finalText) == "" {
		tail := readTailText(stderrPath, 800)
		msg := fmt.Sprintf("进程正常退出但没有 final 结论 (node=%s/%s main=%v dsh=%s)", cfg.NodeBin, cfg.NodeVer, cfg.NodeHasMain, cfg.DSHBin)
		if tail != "" {
			msg += " stderr=" + tail
		}
		finish("failed", msg)
		return
	}
	finish("finished", fmt.Sprintf("耗时 %.1fs", time.Since(started).Seconds()))
}

func readTailText(path string, maxBytes int) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if len(b) > maxBytes {
		b = b[len(b)-maxBytes:]
	}
	return strings.TrimSpace(string(b))
}
