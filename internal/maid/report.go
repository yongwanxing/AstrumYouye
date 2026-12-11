package maid

import (
	"fmt"
	"strings"

	"AstrumYouye/internal/gateway"
)

const (
	// MaidForwardRuneThreshold 超过该字数或达到换行上限时，小女仆汇报自动改用 QQ 合并转发防刷屏。
	MaidForwardRuneThreshold = 260
	MaidForwardLineThreshold = 8
	maidForwardChunkRunes    = 1500
)

// IsSuccessStatus 判断小女仆任务状态是否为正常完成。
func IsSuccessStatus(status string) bool {
	st := strings.ToLower(strings.TrimSpace(status))
	return st == "finished" || st == "completed" || st == "ok"
}

// ShouldForwardMaidReport 判断小女仆任务汇报是否过长（超过 260 字或 ≥ 8 行），需要用合并转发避免群聊刷屏。
func ShouldForwardMaidReport(goal, result string) bool {
	combined := strings.TrimSpace(goal) + "\n" + strings.TrimSpace(result)
	if len([]rune(combined)) > MaidForwardRuneThreshold {
		return true
	}
	if strings.Count(strings.ReplaceAll(strings.TrimSpace(result), "\r\n", "\n"), "\n")+1 >= MaidForwardLineThreshold {
		return true
	}
	return false
}

// BuildMaidForwardNodes 将过长的小女仆汇报打包成结构清晰的合并转发节点（任务概要 + 分段正文）。
func BuildMaidForwardNodes(botQQ int64, robotName string, req TaskRequest, res TaskResult) (nodes []gateway.ForwardNode, source, summary string) {
	rn := strings.TrimSpace(robotName)
	if rn == "" {
		rn = "幽夜"
	}
	ok := IsSuccessStatus(res.Status)
	headerTitle := "小女仆完成任务啦"
	source = rn + " · 小女仆任务汇报"
	if !ok {
		headerTitle = fmt.Sprintf("小女仆任务遇到点状况(%s)", strings.TrimSpace(res.Status))
		source = rn + " · 小女仆异常汇报"
	}

	goal := strings.TrimSpace(req.Goal)
	headText := headerTitle
	if goal != "" {
		headText = fmt.Sprintf("【%s】\n任务目标：%s", headerTitle, goal)
	}
	nodes = append(nodes, gateway.ForwardNode{
		UserID:   botQQ,
		Nickname: rn + "的小女仆",
		Text:     headText,
	})

	chunks := splitMaidForwardChunks(res.Result, maidForwardChunkRunes)
	for i, ch := range chunks {
		nick := rn + "的小女仆 · 汇报正文"
		if len(chunks) > 1 {
			nick = fmt.Sprintf("%s的小女仆 · 第 %d/%d 段", rn, i+1, len(chunks))
		}
		nodes = append(nodes, gateway.ForwardNode{
			UserID:   botQQ,
			Nickname: nick,
			Text:     ch,
		})
	}
	summary = fmt.Sprintf("共 %d 条记录，点击展开查看完整汇报", len(nodes))
	return nodes, source, summary
}

func splitMaidForwardChunks(s string, maxRunes int) []string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	if s == "" {
		return nil
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return []string{s}
	}
	var out []string
	for len(runes) > 0 {
		if len(runes) <= maxRunes {
			if part := strings.TrimSpace(string(runes)); part != "" {
				out = append(out, part)
			}
			break
		}
		cut := maxRunes
		minSearch := maxRunes - 300
		if minSearch < 0 {
			minSearch = 0
		}
		for i := maxRunes; i > minSearch; i-- {
			if runes[i] == '\n' {
				cut = i
				break
			}
		}
		if part := strings.TrimSpace(string(runes[:cut])); part != "" {
			out = append(out, part)
		}
		runes = runes[cut:]
	}
	return out
}
