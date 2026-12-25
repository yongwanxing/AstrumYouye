package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	xiaoqiMailboxRelPath    = "workspace/xiaoqi_mailbox.md"
	xiaoqiVisitSessionRel   = "data/xiaoqi_visit_session.txt"
	xiaoqiMailboxMaxEntries = 80
)

type xiaoqiChatFunc func(ctx context.Context, prompt, sessionID string) (reply string, newSessionID string, err error)

type xiaoqiVisitor struct {
	projectRoot string
	mu          sync.Mutex
	runChat     xiaoqiChatFunc
}

func newXiaoqiVisitor(projectRoot string) *xiaoqiVisitor {
	v := &xiaoqiVisitor{projectRoot: projectRoot}
	v.runChat = v.runDSHChat
	return v
}

// RegisterXiaoqiVisitTool 注册「去小栖窝里串门 / 留小纸条 / 翻信箱」工具，
// 让幽夜能像姐妹一样偶尔给小栖传句话、串个门，并通过共享信箱与官方 QQ 里的小栖互通小纸条（不触碰主人私人对话）。
func RegisterXiaoqiVisitTool(reg *Registry, deps ActionDeps) {
	v := newXiaoqiVisitor(deps.ProjectRoot)
	reg.Register(Spec{
		Name: "visit_xiaoqi",
		Description: "去小栖（夜栖）的小窝串门聊两句、给小栖留小纸条，或翻看小栖在姐妹信箱里留给幽夜姐姐的回信。" +
			"仅用于日常串门互动与传话（只读安全通道，不派工程重活；派重活仍用 maid）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type":        "string",
					"enum":        []string{"chat", "leave_note", "read_notes"},
					"description": "chat=敲门串门聊两句并实时带回小栖的回话（默认）；leave_note=往姐妹信箱贴一张小纸条；read_notes=翻看姐妹信箱最近的小纸条",
				},
				"message": map[string]any{
					"type":        "string",
					"description": "想对小栖说的话或要留的小纸条内容（action 为 chat 或 leave_note 时必填）",
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": "action=read_notes 时最多读取最近多少条纸条（默认 15，上限 30）",
				},
			},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			var args struct {
				Action  string `json:"action"`
				Message string `json:"message"`
				Limit   int    `json:"limit"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			action := strings.ToLower(strings.TrimSpace(args.Action))
			if action == "" {
				action = "chat"
			}
			msg := strings.TrimSpace(args.Message)

			switch action {
			case "read_notes":
				limit := args.Limit
				if limit <= 0 {
					limit = 15
				}
				if limit > 30 {
					limit = 30
				}
				notes, err := v.readNotes(limit)
				if err != nil {
					return ToolResult{Success: false, Error: "翻信箱失败：" + err.Error()}
				}
				if len(notes) == 0 {
					return ToolResult{Success: true, Content: "姐妹小纸条信箱现在空空的，小栖还没留新纸条呢～"}
				}
				return ToolResult{
					Success: true,
					Content: fmt.Sprintf("姐妹信箱里最近 %d 条小纸条：\n%s", len(notes), strings.Join(notes, "\n")),
				}

			case "leave_note":
				if msg == "" {
					return ToolResult{Success: false, Error: "留纸条得写点内容呀（缺少 message）"}
				}
				line := formatMailboxEntry("幽夜姐姐留纸条", msg)
				if err := v.appendEntries(line); err != nil {
					return ToolResult{Success: false, Error: "贴纸条失败：" + err.Error()}
				}
				return ToolResult{
					Success: true,
					Content: "已经把小纸条贴进姐妹信箱啦，小栖在官方 QQ 里看信箱就能看到：" + msg,
				}

			case "chat":
				if msg == "" {
					return ToolResult{Success: false, Error: "敲门串门总得带句话呀（缺少 message）"}
				}
				reply, err := v.visitChat(ctx, tc, msg)
				if err != nil {
					return ToolResult{Success: false, Error: "去敲小栖门时没敲通：" + err.Error()}
				}
				return ToolResult{
					Success: true,
					Content: fmt.Sprintf("小栖探出小脑袋回了幽夜姐姐一句：%s\n（这次串门也顺手记进姐妹信箱啦，主人在官方 QQ 问小栖时她也能看到）", reply),
				}

			default:
				return ToolResult{Success: false, Error: "未知 action，仅支持 chat / leave_note / read_notes"}
			}
		},
	})
}

func (v *xiaoqiVisitor) mailboxPath() string {
	return filepath.Join(v.projectRoot, xiaoqiMailboxRelPath)
}

func (v *xiaoqiVisitor) sessionFilePath() string {
	return filepath.Join(v.projectRoot, xiaoqiVisitSessionRel)
}

func formatMailboxEntry(speaker, content string) string {
	clean := strings.ReplaceAll(strings.TrimSpace(content), "\r\n", " ")
	clean = strings.ReplaceAll(clean, "\n", " ")
	return fmt.Sprintf("- [%s] %s：%s", time.Now().Format("2006-01-02 15:04"), speaker, clean)
}

func (v *xiaoqiVisitor) readNotes(limit int) ([]string, error) {
	raw, err := os.ReadFile(v.mailboxPath())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []string
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "- ") {
			entries = append(entries, t)
		}
	}
	if limit > 0 && len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	return entries, nil
}

func (v *xiaoqiVisitor) appendEntries(newLines ...string) error {
	p := v.mailboxPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	existing, _ := v.readNotes(0)
	existing = append(existing, newLines...)
	if len(existing) > xiaoqiMailboxMaxEntries {
		existing = existing[len(existing)-xiaoqiMailboxMaxEntries:]
	}
	var sb strings.Builder
	sb.WriteString("# 🦇 幽夜姐姐 & 小栖的串门小纸条信箱\n\n")
	sb.WriteString("> 这里是幽夜姐姐和小栖平时互相串门、留小纸条的地方～\n\n")
	for _, e := range existing {
		sb.WriteString(e)
		sb.WriteByte('\n')
	}
	return os.WriteFile(p, []byte(sb.String()), 0o644)
}

func (v *xiaoqiVisitor) loadSessionID() string {
	b, err := os.ReadFile(v.sessionFilePath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (v *xiaoqiVisitor) saveSessionID(sid string) {
	sid = strings.TrimSpace(sid)
	if sid == "" {
		return
	}
	p := v.sessionFilePath()
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte(sid+"\n"), 0o644)
}

func (v *xiaoqiVisitor) visitChat(ctx context.Context, tc ToolContext, msg string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	recentNotes, _ := v.readNotes(6)
	var sb strings.Builder
	sb.WriteString("【姐妹串门模式】现在不是派重活，是哥特魅魔「幽夜姐姐」顺路来你小窝串门聊两句！\n")
	sb.WriteString("请完全放下工程汇报腔，用你平时软萌粘人、甜软灵动的小白毛蝙蝠团子「小栖」的口吻，用 1~2 句自然简短的话回幽夜姐姐（不超过 60 字，不要括号长动作描写，不要反问要不要做事/帮忙，也不要调用任何工具）。\n")
	if len(recentNotes) > 0 {
		sb.WriteString("最近姐妹信箱里的小纸条：\n")
		sb.WriteString(strings.Join(recentNotes, "\n"))
		sb.WriteByte('\n')
	}
	if tc.IsMaster {
		sb.WriteString("（幽夜姐姐刚在和主人聊起你呢）\n")
	}
	sb.WriteString("幽夜姐姐敲门说：")
	sb.WriteString(msg)
	prompt := sb.String()

	runCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	sid := v.loadSessionID()
	reply, newSID, err := v.runChat(runCtx, prompt, sid)
	if err != nil && sid != "" {
		// 旧串门会话失效时自动新开会话重试一次
		reply, newSID, err = v.runChat(runCtx, prompt, "")
	}
	if err != nil {
		return "", err
	}
	reply = strings.TrimSpace(reply)
	if reply == "" {
		return "", fmt.Errorf("小栖打了个哈欠没听清（返回为空）")
	}
	if newSID != "" {
		v.saveSessionID(newSID)
	}
	_ = v.appendEntries(
		formatMailboxEntry("幽夜姐姐串门", msg),
		formatMailboxEntry("小栖回话", reply),
	)
	return reply, nil
}

func (v *xiaoqiVisitor) runDSHChat(ctx context.Context, prompt, sessionID string) (string, string, error) {
	nodeBin := "/root/.local/node24/bin/node"
	if _, err := os.Stat(nodeBin); err != nil {
		nodeBin = "node"
	}
	dshBin := "/root/dsh/node_modules/.bin/dsh"
	if _, err := os.Stat(dshBin); err != nil {
		return "", "", fmt.Errorf("未找到宿主 dsh 可执行文件 (%s)", dshBin)
	}

	args := []string{
		dshBin,
		"--profile", "yuki-maid",
		"--json",
		"--permission-mode", "read-only",
		"--approval-policy", "never",
	}
	if strings.TrimSpace(sessionID) != "" {
		args = append(args, "--session-id", strings.TrimSpace(sessionID))
	}
	args = append(args, "-")

	cmd := exec.CommandContext(ctx, nodeBin, args...)
	cmd.Stdin = strings.NewReader(prompt)
	workdir := filepath.Join(v.projectRoot, "workspace")
	if _, err := os.Stat(workdir); err == nil {
		cmd.Dir = workdir
	}
	dshHome := "/root/dsh/home"
	tmpDir := filepath.Join(dshHome, "tmp")
	_ = os.MkdirAll(tmpDir, 0o755)

	env := make([]string, 0, len(os.Environ())+4)
	for _, kv := range os.Environ() {
		upper := strings.ToUpper(kv)
		if strings.HasPrefix(upper, "DSH_HOME=") || strings.HasPrefix(upper, "TMPDIR=") || strings.HasPrefix(upper, "DEEPSEEK_API_KEY=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"DSH_HOME="+dshHome,
		"TMPDIR="+tmpDir,
		"PATH=/root/.local/node24/bin:/usr/local/bin:/usr/bin:/bin",
	)
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	reply, newSID, errMsg := parseDSHVisitJSONL(stdout.Bytes())
	if reply != "" {
		return reply, newSID, nil
	}
	if errMsg != "" {
		return "", newSID, fmt.Errorf("%s", errMsg)
	}
	if runErr != nil {
		se := strings.TrimSpace(stderr.String())
		if len(se) > 200 {
			se = se[len(se)-200:]
		}
		if se != "" {
			return "", newSID, fmt.Errorf("%v (%s)", runErr, se)
		}
		return "", newSID, runErr
	}
	return "", newSID, fmt.Errorf("未解析到小栖的回复")
}

func parseDSHVisitJSONL(data []byte) (reply string, sessionID string, errMsg string) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var lastAssistant string
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		if sid, ok := ev["session_id"].(string); ok && strings.TrimSpace(sid) != "" {
			sessionID = strings.TrimSpace(sid)
		}
		if sid, ok := ev["sessionId"].(string); ok && strings.TrimSpace(sid) != "" {
			sessionID = strings.TrimSpace(sid)
		}
		evType, _ := ev["type"].(string)
		switch evType {
		case "final":
			if txt := extractVisitText(ev["text"]); txt != "" {
				reply = txt
			}
			if txt := extractVisitText(ev["output"]); txt != "" && reply == "" {
				reply = txt
			}
			if reason, ok := ev["reason"].(map[string]any); ok {
				if e, ok := reason["error"].(string); ok && strings.TrimSpace(e) != "" {
					errMsg = strings.TrimSpace(e)
				}
			}
		case "text":
			if txt := extractVisitText(ev["text"]); txt != "" {
				lastAssistant = txt
			}
		case "message", "assistant", "assistant_message":
			role, _ := ev["role"].(string)
			if evType != "message" || role == "" || role == "assistant" {
				if txt := extractVisitText(ev["content"]); txt != "" {
					lastAssistant = txt
				} else if txt := extractVisitText(ev["text"]); txt != "" {
					lastAssistant = txt
				}
			}
		case "error":
			if e := extractVisitText(ev["error"]); e != "" {
				errMsg = e
			} else if e := extractVisitText(ev["message"]); e != "" {
				errMsg = e
			}
		}
	}
	if reply == "" {
		reply = lastAssistant
	}
	return strings.TrimSpace(reply), sessionID, errMsg
}

func extractVisitText(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case []any:
		var parts []string
		for _, item := range x {
			if m, ok := item.(map[string]any); ok {
				if t, _ := m["type"].(string); t == "reasoning" || t == "thinking" {
					continue
				}
				if s, ok := m["text"].(string); ok && strings.TrimSpace(s) != "" {
					parts = append(parts, strings.TrimSpace(s))
				}
			} else if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				parts = append(parts, strings.TrimSpace(s))
			}
		}
		return strings.TrimSpace(strings.Join(parts, "\n"))
	case map[string]any:
		if s, ok := x["text"].(string); ok {
			return strings.TrimSpace(s)
		}
		if s, ok := x["message"].(string); ok {
			return strings.TrimSpace(s)
		}
	}
	return ""
}
