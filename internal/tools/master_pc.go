package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type pcBridgeRunnerFunc func(ctx context.Context, args []string) (stdout, stderr string, err error)

// RegisterMasterPCTool 注册仅限主人使用的只读本机电脑桥接工具（复用宿主机 /root/.dsh-qqbot/bin/pc-bridge），
// 让幽夜 0 额外 DeepSeek token 秒速帮主人查/搜/拉取电脑文件或截屏，并自动落盘到 output/pc_files/ 供 send_qq_file 直发。
func RegisterMasterPCTool(reg *Registry, deps ActionDeps) {
	registerMasterPCToolWithRunner(reg, deps, defaultPCBridgeRunner)
}

func defaultPCBridgeRunner(ctx context.Context, args []string) (string, string, error) {
	bin := "/root/.dsh-qqbot/bin/pc-bridge"
	if _, err := os.Stat(bin); err != nil {
		return "", "", fmt.Errorf("未检测到 pc-bridge (%s)", bin)
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return strings.TrimSpace(outBuf.String()), strings.TrimSpace(errBuf.String()), err
}

func registerMasterPCToolWithRunner(reg *Registry, deps ActionDeps, runner pcBridgeRunnerFunc) {
	reg.Register(Spec{
		Name: "master_pc",
		Description: "仅限主人（IsMaster=true）使用：直连主人的 Windows 电脑（pro16）执行只读查询、搜索文件、拉取文件或截屏（0 额外 token，无需绕道派单小栖）。" +
			"fetch/screenshot 会自动把文件保存到 output/pc_files/ 下并返回可直接交给 send_qq_file 发送的相对路径。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type":        "string",
					"enum":        []string{"ping", "ls", "search", "read", "fetch", "screenshot"},
					"description": "ping=看电脑在线与盘符；ls=列目录(支持 desktop/documents/downloads/drives 或路径)；search=按关键词在电脑本地搜文件；read=读文本片段；fetch=拉取文件到 output/pc_files/；screenshot=截取主人桌面压缩图到 output/pc_files/",
				},
				"path": map[string]any{
					"type":        "string",
					"description": "目录或文件路径（ls/search/read/fetch 使用，ls/search 默认 desktop）",
				},
				"query": map[string]any{
					"type":        "string",
					"description": "action=search 时的文件名关键词",
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": "action=search 时的最大返回条数（默认 20）",
				},
				"force_large": map[string]any{
					"type":        "boolean",
					"description": "action=fetch 时若文件大于 25MB 且主人明确确认要传，置 true 放宽至 80MB",
				},
			},
			"required": []string{"action"},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			if !tc.IsMaster {
				return ToolResult{Success: false, Error: "forbidden", Content: "只有主人本人才能让我访问他的电脑哦，群友不许偷看！"}
			}
			if deps.NoNapCat || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
				return ToolResult{Success: false, Error: "sandbox_blocked", Content: "纯沙盒模式已禁用主人电脑桥接访问。"}
			}
			var args struct {
				Action     string `json:"action"`
				Path       string `json:"path"`
				Query      string `json:"query"`
				Limit      int    `json:"limit"`
				ForceLarge bool   `json:"force_large"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			action := strings.ToLower(strings.TrimSpace(args.Action))

			timeout := 45 * time.Second
			if action == "fetch" {
				timeout = 150 * time.Second
			}
			runCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			switch action {
			case "ping":
				out, errOut, err := runner(runCtx, []string{"ping"})
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: formatPCBridgeErr(out, errOut, err)}
				}
				return ToolResult{Success: true, Content: out}

			case "ls":
				p := strings.TrimSpace(args.Path)
				if p == "" {
					p = "desktop"
				}
				out, errOut, err := runner(runCtx, []string{"ls", p})
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: formatPCBridgeErr(out, errOut, err)}
				}
				return ToolResult{Success: true, Content: truncatePCOutput(out, 6000)}

			case "search":
				q := strings.TrimSpace(args.Query)
				if q == "" {
					return ToolResult{Success: false, Error: "missing_query", Content: "搜索电脑文件需要提供 query 关键词"}
				}
				root := strings.TrimSpace(args.Path)
				if root == "" {
					root = "desktop"
				}
				limit := args.Limit
				if limit <= 0 {
					limit = 20
				}
				if limit > 50 {
					limit = 50
				}
				out, errOut, err := runner(runCtx, []string{"search", root, q, strconv.Itoa(limit)})
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: formatPCBridgeErr(out, errOut, err)}
				}
				return ToolResult{Success: true, Content: truncatePCOutput(out, 6000)}

			case "read":
				p := strings.TrimSpace(args.Path)
				if p == "" {
					return ToolResult{Success: false, Error: "missing_path", Content: "缺少要读取的电脑文件路径 path"}
				}
				out, errOut, err := runner(runCtx, []string{"read", p, "0", "16384"})
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: formatPCBridgeErr(out, errOut, err)}
				}
				return ToolResult{Success: true, Content: truncatePCOutput(out, 8000)}

			case "fetch", "screenshot":
				var cliArgs []string
				if action == "fetch" {
					p := strings.TrimSpace(args.Path)
					if p == "" {
						return ToolResult{Success: false, Error: "missing_path", Content: "缺少要拉取的电脑文件路径 path"}
					}
					cliArgs = []string{"fetch", p}
					if args.ForceLarge {
						cliArgs = append(cliArgs, "--force-large")
					}
				} else {
					cliArgs = []string{"screenshot"}
				}
				out, errOut, err := runner(runCtx, cliArgs)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: formatPCBridgeErr(out, errOut, err)}
				}
				var parsed struct {
					OK        bool   `json:"ok"`
					SavedPath string `json:"saved_path"`
					Size      int64  `json:"size"`
					Name      string `json:"name"`
				}
				if uErr := json.Unmarshal([]byte(out), &parsed); uErr != nil || !parsed.OK || strings.TrimSpace(parsed.SavedPath) == "" {
					return ToolResult{Success: false, Error: "bad_bridge_response", Content: "拉取返回格式异常：" + out}
				}
				relPath, cpErr := copyIntoYouyeOutput(deps.ProjectRoot, parsed.SavedPath)
				if cpErr != nil {
					return ToolResult{Success: false, Error: cpErr.Error(), Content: "已拉取但复制到幽夜白名单目录失败：" + cpErr.Error()}
				}
				res := ToolResult{
					Success: true,
					Content: fmt.Sprintf("已从主人电脑拿到文件（大小 %d 字节），已放到 `%s`。现在可以直接调用 send_qq_file(file_path=%q) 发送到当前聊天！", parsed.Size, relPath, relPath),
				}
				if action == "screenshot" {
					absImg := filepath.Join(deps.ProjectRoot, filepath.FromSlash(relPath))
					if ti, ok := EncodeImageFileAsToolImage(absImg, "主人电脑桌面截屏 "+relPath, 1024, 75); ok {
						res.Images = []ToolImage{ti}
						res.Content = fmt.Sprintf("已截取主人电脑桌面（大小 %d 字节）并直接附带了画面供你亲眼查看，文件落盘在 `%s`，若主人想看图可直接调用 send_qq_file(file_path=%q) 发出！", parsed.Size, relPath, relPath)
					}
				}
				return res

			default:
				return ToolResult{Success: false, Error: "unknown_action", Content: "未知 action，仅支持 ping / ls / search / read / fetch / screenshot（幽夜侧仅只读，不直接执行电脑命令）"}
			}
		},
	})
}

func copyIntoYouyeOutput(projectRoot, srcPath string) (string, error) {
	dstDir := filepath.Join(projectRoot, "output", "pc_files")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return "", err
	}
	base := filepath.Base(srcPath)
	if base == "" || base == "." || base == string(os.PathSeparator) {
		base = fmt.Sprintf("pc_file_%d", time.Now().Unix())
	}
	dstPath := filepath.Join(dstDir, base)
	in, err := os.Open(srcPath)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.Create(dstPath)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return "", err
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	return "output/pc_files/" + base, nil
}

func formatPCBridgeErr(out, errOut string, err error) string {
	msg := strings.TrimSpace(errOut)
	if msg == "" {
		msg = strings.TrimSpace(out)
	}
	if msg == "" && err != nil {
		msg = err.Error()
	}
	return "连接主人电脑失败：" + msg
}

func truncatePCOutput(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "\n...[已截断]"
}
