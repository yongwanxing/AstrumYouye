package logger

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	cTime  = "\033[90m"
	cLoc   = "\033[34m"
	cReset = "\033[0m"
)

var levelColors = map[string]string{
	"TRACE":    "\033[90m",
	"DEBUG":    "\033[90m",
	"INFO":     "\033[36m",
	"WARNING":  "\033[33m",
	"ERROR":    "\033[31m",
	"CRITICAL": "\033[1;37;41m",
}

var (
	ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	secretPatterns = []*regexp.Regexp{
		regexp.MustCompile(`sk-[A-Za-z0-9_-]{12,}`),
		regexp.MustCompile(`tp-[A-Za-z0-9_-]{12,}`),
		regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._-]+`),
		regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)[^\s,;}]+`),
		regexp.MustCompile(`(?i)(napcat[_-]?token\s*[:=]\s*)[^\s,;}]+`),
	}
)

// RedactText 1:1 对齐 Python context_snapshot.redact_text 脱敏密钥与 token。
func RedactText(s string) string {
	out := s
	for i, re := range secretPatterns {
		if i >= 3 {
			out = re.ReplaceAllString(out, "${1}<REDACTED>")
		} else {
			out = re.ReplaceAllString(out, "<REDACTED>")
		}
	}
	return out
}

// Manager 1:1 复刻 Python utils/logger.py：
// - 启动自动归档旧 logs/yuki.log -> logs/yuki_YYYYMMDD_HHMMSS.log
// - 控制台：ANSI 彩色对齐格式 [YYYY-MM-DD HH:MM:SS.mmm] LEVEL    file.go:line           │ msg
// - 文件：固定列宽对齐格式 YYYY-MM-DD HH:MM:SS.mmm | LEVEL    | file.go:line           | msg
// - 同步输出到 WebUI 实时日志缓冲，并支持 ReadTail 供 /api/logs 查询。
type Manager struct {
	mu       sync.Mutex
	logsDir  string
	logFile  string
	file     *os.File
	console  io.Writer
	useColor bool
	onLine   func(plainLine string)
	ring     []string
	ringCap  int
}

func Setup(projectRoot string, onLine func(string)) (*Manager, error) {
	logsDir := filepath.Join(projectRoot, "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		return nil, err
	}
	logFile := filepath.Join(logsDir, "yuki.log")
	archiveExistingLog(logsDir, logFile)

	f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}

	m := &Manager{
		logsDir:  logsDir,
		logFile:  logFile,
		file:     f,
		console:  os.Stdout,
		useColor: detectColorMode(os.Stdout),
		onLine:   onLine,
		ringCap:  1500,
	}
	return m, nil
}

// InstallStdLog 接管 Go 标准库 log.Printf / log.Println，自动补齐精确调用位置与原版格式。
func (m *Manager) InstallStdLog() {
	log.SetFlags(0)
	log.SetOutput(&stdLogBridge{mgr: m})
}

func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.file != nil {
		err := m.file.Close()
		m.file = nil
		return err
	}
	return nil
}

func (m *Manager) LogFilePath() string {
	if m == nil {
		return "logs/yuki.log"
	}
	return m.logFile
}

func (m *Manager) LogFileSizeMB() float64 {
	if m == nil || m.logFile == "" {
		return 0
	}
	info, err := os.Stat(m.logFile)
	if err != nil {
		return 0
	}
	return float64(int((float64(info.Size())/1024.0/1024.0)*100+0.5)) / 100.0
}

func (m *Manager) Emit(level, location, message string) {
	now := time.Now()
	ts := now.Format("2006-01-02 15:04:05.000")
	lvl := normalizeLevel(level)
	loc := strings.TrimSpace(location)
	if loc == "" {
		loc = "astrum.go:0"
	}
	cleanMsg := strings.TrimRight(ansiRe.ReplaceAllString(message, ""), "\r\n")
	if cleanMsg == "" {
		return
	}
	lines := strings.Split(cleanMsg, "\n")

	fileBlock := formatFileRecord(ts, lvl, loc, lines)
	consoleBlock := formatConsoleRecord(ts, lvl, loc, lines, m.useColor)

	m.mu.Lock()
	if m.console != nil {
		_, _ = io.WriteString(m.console, consoleBlock+"\n")
	}
	if m.file != nil {
		_, _ = io.WriteString(m.file, fileBlock+"\n")
	}
	for _, fl := range strings.Split(fileBlock, "\n") {
		if len(m.ring) >= m.ringCap {
			m.ring = append(m.ring[1:], fl)
		} else {
			m.ring = append(m.ring, fl)
		}
	}
	cb := m.onLine
	m.mu.Unlock()

	if cb != nil {
		for _, fl := range strings.Split(fileBlock, "\n") {
			cb(fl)
		}
	}
}

// ReadTail 1:1 对齐 Python _read_log_tail(lines, level, keyword)。
func (m *Manager) ReadTail(lines int, level, keyword string) (out []string, totalScanned int, relFile string) {
	if lines < 10 {
		lines = 10
	}
	if lines > 3000 {
		lines = 3000
	}
	relFile = "logs/yuki.log"
	var rows []string

	if m != nil && m.logFile != "" {
		if data, err := readFileTailBytes(m.logFile, maxInt64(64*1024, int64(lines)*400)); err == nil && len(data) > 0 {
			chunk := string(data)
			if len(data) >= 64*1024 {
				if idx := strings.IndexByte(chunk, '\n'); idx >= 0 {
					chunk = chunk[idx+1:]
				}
			}
			rows = strings.Split(strings.TrimRight(chunk, "\r\n"), "\n")
		}
	}
	if len(rows) == 0 && m != nil {
		m.mu.Lock()
		rows = append(rows, m.ring...)
		m.mu.Unlock()
	}
	if len(rows) > lines {
		rows = rows[len(rows)-lines:]
	}
	totalScanned = len(rows)

	lvl := strings.ToUpper(strings.TrimSpace(level))
	kw := strings.ToLower(strings.TrimSpace(keyword))
	out = make([]string, 0, len(rows))
	for _, row := range rows {
		if row == "" {
			continue
		}
		if lvl != "" && !strings.Contains(strings.ToUpper(row), lvl) {
			continue
		}
		if kw != "" && !strings.Contains(strings.ToLower(row), kw) {
			continue
		}
		out = append(out, RedactText(row))
	}
	return out, totalScanned, relFile
}

type stdLogBridge struct {
	mgr *Manager
}

func (b *stdLogBridge) Write(p []byte) (int, error) {
	msg := strings.TrimRight(string(p), "\r\n")
	if msg == "" {
		return len(p), nil
	}
	loc := findCallerLocation()
	lvl := inferLevel(msg)
	b.mgr.Emit(lvl, loc, msg)
	return len(p), nil
}

func findCallerLocation() string {
	var pcs [16]uintptr
	n := runtime.Callers(3, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		fr, more := frames.Next()
		file := filepath.ToSlash(fr.File)
		if !strings.HasSuffix(file, "/log/log.go") &&
			!strings.Contains(file, "/internal/logger/") &&
			!strings.HasPrefix(fr.Function, "log.") {
			return fmt.Sprintf("%s:%d", filepath.Base(fr.File), fr.Line)
		}
		if !more {
			break
		}
	}
	return "astrum.go:0"
}

func inferLevel(msg string) string {
	upper := strings.ToUpper(msg)
	switch {
	case strings.Contains(upper, "[CRITICAL]") || strings.Contains(upper, "FATAL"):
		return "CRITICAL"
	case strings.Contains(upper, "[ERROR]") ||
		strings.Contains(msg, "失败:") ||
		strings.Contains(msg, "异常:") ||
		strings.Contains(msg, "网关退出"):
		return "ERROR"
	case strings.Contains(upper, "[WARN]") ||
		strings.Contains(upper, "[WARNING]") ||
		strings.Contains(msg, "拦截") ||
		strings.Contains(msg, "降级") ||
		strings.Contains(msg, "跳过") ||
		strings.Contains(msg, "不可用"):
		return "WARNING"
	case strings.Contains(upper, "[DEBUG]"):
		return "DEBUG"
	default:
		return "INFO"
	}
}

func normalizeLevel(level string) string {
	switch strings.ToUpper(strings.TrimSpace(level)) {
	case "TRACE":
		return "TRACE"
	case "DEBUG":
		return "DEBUG"
	case "WARN", "WARNING":
		return "WARNING"
	case "ERR", "ERROR":
		return "ERROR"
	case "CRIT", "CRITICAL", "FATAL":
		return "CRITICAL"
	default:
		return "INFO"
	}
}

func formatFileRecord(ts, level, loc string, lines []string) string {
	prefix := fmt.Sprintf("%s | %-8s | %-22s |", ts, level, truncateLoc(loc, 22))
	cont := strings.Repeat(" ", len(prefix)) + "├"
	var sb strings.Builder
	for i, line := range lines {
		if i > 0 {
			sb.WriteByte('\n')
			sb.WriteString(cont)
			sb.WriteByte(' ')
			sb.WriteString(line)
		} else {
			sb.WriteString(prefix)
			sb.WriteByte(' ')
			sb.WriteString(line)
		}
	}
	return sb.String()
}

func formatConsoleRecord(ts, level, loc string, lines []string, useColor bool) string {
	locPad := fmt.Sprintf("%-22s", truncateLoc(loc, 22))
	lvlPad := fmt.Sprintf("%-8s", level)
	plainPrefix := fmt.Sprintf("[%s] %s %s │", ts, lvlPad, locPad)
	var prefix string
	if useColor {
		cLvl := levelColors[level]
		if cLvl == "" {
			cLvl = cReset
		}
		prefix = fmt.Sprintf("%s[%s]%s %s%s%s %s%s%s │", cTime, ts, cReset, cLvl, lvlPad, cReset, cLoc, locPad, cReset)
	} else {
		prefix = plainPrefix
	}
	// rune count for alignment (│ is 1 col)
	plainCols := len([]rune(plainPrefix))
	cont := strings.Repeat(" ", maxInt(plainCols-1, 0)) + "├ "
	var sb strings.Builder
	for i, line := range lines {
		if i > 0 {
			sb.WriteByte('\n')
			sb.WriteString(cont)
			sb.WriteString(line)
		} else {
			sb.WriteString(prefix)
			sb.WriteByte(' ')
			sb.WriteString(line)
		}
	}
	return sb.String()
}

func truncateLoc(loc string, max int) string {
	if len(loc) <= max {
		return loc
	}
	return loc[len(loc)-max:]
}

func archiveExistingLog(logsDir, logFile string) {
	info, err := os.Stat(logFile)
	if err != nil || info.Size() == 0 {
		return
	}
	stamp := info.ModTime().Format("20060102_150405")
	base := filepath.Join(logsDir, "yuki_"+stamp)
	dst := base + ".log"
	for i := 1; ; i++ {
		if _, err := os.Stat(dst); os.IsNotExist(err) {
			break
		}
		dst = fmt.Sprintf("%s_%d.log", base, i)
	}
	_ = os.Rename(logFile, dst)
}

func detectColorMode(f *os.File) bool {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("YUKI_LOG_COLOR")))
	if mode == "always" {
		return true
	}
	if mode == "never" || os.Getenv("NO_COLOR") != "" {
		return false
	}
	if f == nil {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

func readFileTailBytes(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := info.Size()
	if size == 0 {
		return nil, nil
	}
	start := size - maxBytes
	if start < 0 {
		start = 0
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(f)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
