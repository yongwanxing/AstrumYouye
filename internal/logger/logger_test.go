package logger

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoggerFormatArchiveAndTail(t *testing.T) {
	tmp := t.TempDir()
	logsDir := filepath.Join(tmp, "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 预置旧日志，验证启动自动归档
	oldLog := filepath.Join(logsDir, "yuki.log")
	if err := os.WriteFile(oldLog, []byte("old line\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var streamed []string
	mgr, err := Setup(tmp, func(line string) { streamed = append(streamed, line) })
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	var conBuf bytes.Buffer
	mgr.console = &conBuf
	mgr.useColor = true

	mgr.Emit("INFO", "main.go:88", "[System] 启动完成 Bearer sk-1234567890abcdef")
	mgr.Emit("WARNING", "decision.go:250", "[Decision] 跳过发言\n第二行明细")

	// 验证旧日志被归档
	archives, _ := filepath.Glob(filepath.Join(logsDir, "yuki_*.log"))
	if len(archives) != 1 {
		t.Fatalf("expected 1 archived log, got %v", archives)
	}
	// 验证控制台彩色与 │ / ├ 对齐
	conStr := conBuf.String()
	if !strings.Contains(conStr, "\033[36mINFO    \033[0m") || !strings.Contains(conStr, "│ [System]") || !strings.Contains(conStr, "├ 第二行明细") {
		t.Fatalf("unexpected console format:\n%s", conStr)
	}
	// 验证文件格式与 ReadTail 脱敏 + 筛选
	lines, total, rel := mgr.ReadTail(50, "INFO", "启动")
	if rel != "logs/yuki.log" || total < 3 || len(lines) != 1 {
		t.Fatalf("unexpected tail: total=%d len=%d rel=%s lines=%v", total, len(lines), rel, lines)
	}
	if strings.Contains(lines[0], "sk-1234567890abcdef") || !strings.Contains(lines[0], "<REDACTED>") {
		t.Fatalf("expected secret redacted in ReadTail, got %q", lines[0])
	}
	if !strings.Contains(lines[0], " | INFO     | main.go:88             | ") {
		t.Fatalf("expected exact Python PrettyFormatter columns, got %q", lines[0])
	}
	if len(streamed) < 3 {
		t.Fatalf("expected streamed lines, got %d", len(streamed))
	}
}
