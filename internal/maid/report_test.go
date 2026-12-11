package maid

import (
	"strings"
	"testing"
)

func TestShouldForwardMaidReportAndChunking(t *testing.T) {
	// 1. 简短汇报不走合并转发，保持直接发送
	if ShouldForwardMaidReport("帮我重启服务", "已经重启好啦，一切正常。") {
		t.Fatalf("short maid report should stay plain text")
	}

	// 2. 超过字数阈值自动走合并转发
	longBody := strings.Repeat("这是一段较长的小女仆工程排查汇报内容。", 20)
	if !ShouldForwardMaidReport("排查日志", longBody) {
		t.Fatalf("long maid report (>260 runes) should use forward msg")
	}

	// 3. 即使单行很短，行数 >= 8 也应走合并转发防刷屏
	multiLine := "line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8"
	if !ShouldForwardMaidReport("列出文件", multiLine) {
		t.Fatalf("multi-line maid report (>=8 lines) should use forward msg")
	}

	// 4. 超长正文按换行切分多段节点，首节点包含任务目标
	hugeBody := strings.Repeat("详细输出日志行内容测试示例 1234567890\n", 120)
	nodes, src, summary := BuildMaidForwardNodes(1000001, "幽夜", TaskRequest{Goal: "完整巡检仓库"}, TaskResult{Status: "finished", Result: hugeBody})
	if len(nodes) < 3 {
		t.Fatalf("expected header + multiple chunk nodes, got %d", len(nodes))
	}
	if !strings.Contains(nodes[0].Text, "完整巡检仓库") || !strings.Contains(src, "小女仆任务汇报") || summary == "" {
		t.Fatalf("unexpected forward metadata: node0=%q src=%q summary=%q", nodes[0].Text, src, summary)
	}
	for i, n := range nodes {
		if len([]rune(n.Text)) > maidForwardChunkRunes+50 {
			t.Fatalf("node %d exceeded chunk limit: %d runes", i, len([]rune(n.Text)))
		}
	}
}
