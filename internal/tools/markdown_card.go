package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"AstrumYouye/internal/gateway"
)

var (
	mdInlineCodeRe = regexp.MustCompile("`([^`\n]+)`")
	mdBoldRe       = regexp.MustCompile(`\*\*(.+?)\*\*`)
	mdStrikeRe     = regexp.MustCompile(`~~(.+?)~~`)
	mdItalicRe     = regexp.MustCompile(`\*([^*\n]+)\*`)
	mdLinkRe       = regexp.MustCompile(`\[([^\]]+)\]\((https?://[^\s)]+)\)`)
	mdOrderedRe    = regexp.MustCompile(`^(\d+)\.\s+(.+)$`)
)

// RenderMarkdownToHTML 是零外部依赖纯 Go Markdown -> HTML 安全渲染器（支持标题/代码块/表格/引用/列表/行内样式）。
func RenderMarkdownToHTML(md string) string {
	lines := strings.Split(strings.ReplaceAll(strings.TrimSpace(md), "\r\n", "\n"), "\n")
	var out strings.Builder

	inCode := false
	codeLang := ""
	var codeBuf []string

	inUL := false
	inOL := false
	closeLists := func() {
		if inUL {
			out.WriteString("</ul>\n")
			inUL = false
		}
		if inOL {
			out.WriteString("</ol>\n")
			inOL = false
		}
	}

	isTableSep := func(line string) bool {
		t := strings.TrimSpace(line)
		if !strings.Contains(t, "|") || !strings.Contains(t, "-") {
			return false
		}
		cleaned := strings.NewReplacer("|", "", "-", "", ":", "", " ", "", "\t", "").Replace(t)
		return cleaned == ""
	}
	splitTableRow := func(line string) []string {
		t := strings.TrimSpace(line)
		t = strings.TrimPrefix(t, "|")
		t = strings.TrimSuffix(t, "|")
		var cells []string
		var cur strings.Builder
		inCode := false
		inMath := false
		for j := 0; j < len(t); j++ {
			ch := t[j]
			if ch == '\\' && j+1 < len(t) {
				cur.WriteByte(ch)
				cur.WriteByte(t[j+1])
				j++
				continue
			}
			if ch == '`' && !inMath {
				inCode = !inCode
				cur.WriteByte(ch)
				continue
			}
			if ch == '$' && !inCode {
				inMath = !inMath
				cur.WriteByte(ch)
				continue
			}
			if ch == '|' && !inCode && !inMath {
				cells = append(cells, strings.TrimSpace(cur.String()))
				cur.Reset()
				continue
			}
			cur.WriteByte(ch)
		}
		cells = append(cells, strings.TrimSpace(cur.String()))
		return cells
	}

	for i := 0; i < len(lines); i++ {
		raw := lines[i]
		trimmed := strings.TrimSpace(raw)

		// 围栏代码块
		if strings.HasPrefix(trimmed, "```") {
			if !inCode {
				closeLists()
				inCode = true
				codeLang = strings.TrimSpace(strings.TrimPrefix(trimmed, "```"))
				codeBuf = nil
			} else {
				langTag := ""
				if codeLang != "" {
					langTag = fmt.Sprintf(`<div class="code-lang">%s</div>`, html.EscapeString(codeLang))
				}
				out.WriteString(`<div class="code-wrap">` + langTag + `<pre><code>` + html.EscapeString(strings.Join(codeBuf, "\n")) + `</code></pre></div>` + "\n")
				inCode = false
				codeLang = ""
				codeBuf = nil
			}
			continue
		}
		if inCode {
			codeBuf = append(codeBuf, raw)
			continue
		}

		if trimmed == "" {
			closeLists()
			continue
		}

		// 独立数学公式块（单行 $$...$$ / \[...\] 或多行 $$ ... $$）
		if strings.HasPrefix(trimmed, "$$") {
			closeLists()
			if len(trimmed) > 4 && strings.HasSuffix(trimmed, "$$") {
				expr := strings.TrimSpace(trimmed[2 : len(trimmed)-2])
				out.WriteString(RenderLaTeXMathToHTML(expr, true) + "\n")
				continue
			}
			var mathLines []string
			if rest := strings.TrimSpace(trimmed[2:]); rest != "" {
				mathLines = append(mathLines, rest)
			}
			for i+1 < len(lines) {
				i++
				lt := strings.TrimSpace(lines[i])
				if strings.HasSuffix(lt, "$$") {
					if pre := strings.TrimSpace(strings.TrimSuffix(lt, "$$")); pre != "" {
						mathLines = append(mathLines, pre)
					}
					break
				}
				mathLines = append(mathLines, lines[i])
			}
			out.WriteString(RenderLaTeXMathToHTML(strings.Join(mathLines, "\n"), true) + "\n")
			continue
		}
		if strings.HasPrefix(trimmed, `\[`) {
			closeLists()
			if len(trimmed) > 4 && strings.HasSuffix(trimmed, `\]`) {
				expr := strings.TrimSpace(trimmed[2 : len(trimmed)-2])
				out.WriteString(RenderLaTeXMathToHTML(expr, true) + "\n")
				continue
			}
			var mathLines []string
			if rest := strings.TrimSpace(trimmed[2:]); rest != "" {
				mathLines = append(mathLines, rest)
			}
			for i+1 < len(lines) {
				i++
				lt := strings.TrimSpace(lines[i])
				if strings.HasSuffix(lt, `\]`) {
					if pre := strings.TrimSpace(strings.TrimSuffix(lt, `\]`)); pre != "" {
						mathLines = append(mathLines, pre)
					}
					break
				}
				mathLines = append(mathLines, lines[i])
			}
			out.WriteString(RenderLaTeXMathToHTML(strings.Join(mathLines, "\n"), true) + "\n")
			continue
		}

		// 分割线
		if trimmed == "---" || trimmed == "***" || trimmed == "___" {
			closeLists()
			out.WriteString("<hr/>\n")
			continue
		}

		// Markdown 表格
		if strings.Contains(trimmed, "|") && i+1 < len(lines) && isTableSep(lines[i+1]) {
			closeLists()
			headers := splitTableRow(trimmed)
			out.WriteString(`<div class="table-wrap"><table><thead><tr>`)
			for _, h := range headers {
				out.WriteString("<th>" + renderInlineMD(h) + "</th>")
			}
			out.WriteString("</tr></thead><tbody>")
			i += 2
			for i < len(lines) {
				rowLine := strings.TrimSpace(lines[i])
				if rowLine == "" || !strings.Contains(rowLine, "|") {
					i--
					break
				}
				cells := splitTableRow(rowLine)
				out.WriteString("<tr>")
				for cIdx := 0; cIdx < len(headers); cIdx++ {
					val := ""
					if cIdx < len(cells) {
						val = cells[cIdx]
					}
					out.WriteString("<td>" + renderInlineMD(val) + "</td>")
				}
				out.WriteString("</tr>")
				i++
			}
			out.WriteString("</tbody></table></div>\n")
			continue
		}

		// 标题 H1 - H4
		if strings.HasPrefix(trimmed, "#### ") {
			closeLists()
			out.WriteString("<h4>" + renderInlineMD(strings.TrimPrefix(trimmed, "#### ")) + "</h4>\n")
			continue
		}
		if strings.HasPrefix(trimmed, "### ") {
			closeLists()
			out.WriteString("<h3>" + renderInlineMD(strings.TrimPrefix(trimmed, "### ")) + "</h3>\n")
			continue
		}
		if strings.HasPrefix(trimmed, "## ") {
			closeLists()
			out.WriteString("<h2>" + renderInlineMD(strings.TrimPrefix(trimmed, "## ")) + "</h2>\n")
			continue
		}
		if strings.HasPrefix(trimmed, "# ") {
			closeLists()
			out.WriteString("<h1>" + renderInlineMD(strings.TrimPrefix(trimmed, "# ")) + "</h1>\n")
			continue
		}

		// 引用块
		if strings.HasPrefix(trimmed, ">") {
			closeLists()
			var qLines []string
			for i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), ">") {
				q := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[i]), ">"))
				if q != "" {
					qLines = append(qLines, renderInlineMD(q))
				}
				i++
			}
			i--
			out.WriteString("<blockquote>" + strings.Join(qLines, "<br/>") + "</blockquote>\n")
			continue
		}

		// 无序/任务列表
		if strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") || strings.HasPrefix(trimmed, "• ") {
			if inOL {
				out.WriteString("</ol>\n")
				inOL = false
			}
			if !inUL {
				out.WriteString("<ul>\n")
				inUL = true
			}
			item := strings.TrimSpace(trimmed[2:])
			if strings.HasPrefix(trimmed, "• ") {
				item = strings.TrimSpace(strings.TrimPrefix(trimmed, "• "))
			}
			if strings.HasPrefix(item, "[x] ") || strings.HasPrefix(item, "[X] ") {
				out.WriteString(`<li class="todo done"><span class="chk">✓</span>` + renderInlineMD(item[4:]) + "</li>\n")
			} else if strings.HasPrefix(item, "[ ] ") {
				out.WriteString(`<li class="todo"><span class="chk">○</span>` + renderInlineMD(item[4:]) + "</li>\n")
			} else {
				out.WriteString("<li>" + renderInlineMD(item) + "</li>\n")
			}
			continue
		}

		// 有序列表（保留原始起始编号，防止中间插入公式块后下一项重置为 1.）
		if m := mdOrderedRe.FindStringSubmatch(trimmed); len(m) == 3 {
			if inUL {
				out.WriteString("</ul>\n")
				inUL = false
			}
			if !inOL {
				if m[1] != "1" {
					out.WriteString(`<ol start="` + m[1] + `">` + "\n")
				} else {
					out.WriteString("<ol>\n")
				}
				inOL = true
			}
			out.WriteString("<li>" + renderInlineMD(m[2]) + "</li>\n")
			continue
		}

		// 普通段落
		closeLists()
		out.WriteString("<p>" + renderInlineMD(trimmed) + "</p>\n")
	}

	if inCode && len(codeBuf) > 0 {
		out.WriteString(`<div class="code-wrap"><pre><code>` + html.EscapeString(strings.Join(codeBuf, "\n")) + `</code></pre></div>` + "\n")
	}
	closeLists()
	return out.String()
}

func renderInlineMD(s string) string {
	// 1. 先提取行内代码占位，避免内部 * ~ $ 被误替换
	var codes []string
	masked := mdInlineCodeRe.ReplaceAllStringFunc(s, func(m string) string {
		inner := strings.TrimSuffix(strings.TrimPrefix(m, "`"), "`")
		idx := len(codes)
		codes = append(codes, "<code>"+html.EscapeString(inner)+"</code>")
		return fmt.Sprintf("\x00CODE%d\x00", idx)
	})
	// 2. 提取并渲染行内/嵌入式 LaTeX 数学公式（防止内部 * _ < > 被 Markdown 破坏）
	var maths []string
	masked = extractInlineMathTokens(masked, &maths)

	esc := html.EscapeString(masked)
	esc = mdLinkRe.ReplaceAllString(esc, `<span class="link">$1</span>`)
	esc = mdBoldRe.ReplaceAllString(esc, `<strong>$1</strong>`)
	esc = mdStrikeRe.ReplaceAllString(esc, `<del>$1</del>`)
	esc = mdItalicRe.ReplaceAllString(esc, `<em>$1</em>`)
	for i, m := range maths {
		esc = strings.ReplaceAll(esc, fmt.Sprintf("\x00MATH%d\x00", i), m)
	}
	for i, c := range codes {
		esc = strings.ReplaceAll(esc, fmt.Sprintf("\x00CODE%d\x00", i), c)
	}
	return esc
}

// BuildMarkdownCardHTML 构建幽夜专属手账卡片完整 HTML（支持 gothic 暗夜哥特玫瑰 / cream 温柔奶白手账）。
func BuildMarkdownCardHTML(title, subtitle, mdBody, theme, robotName string) string {
	if strings.TrimSpace(robotName) == "" {
		robotName = "幽夜"
	}
	if strings.TrimSpace(title) == "" {
		title = robotName + "的小手账"
	}
	if strings.TrimSpace(subtitle) == "" {
		subtitle = time.Now().Format("2006-01-02 15:04")
	}
	bodyHTML := RenderMarkdownToHTML(mdBody)

	isCream := strings.EqualFold(strings.TrimSpace(theme), "cream") || strings.EqualFold(strings.TrimSpace(theme), "light")
	bgOuter := "#120c11"
	cardBg := "linear-gradient(155deg, #211520 0%, #171019 100%)"
	borderCol := "rgba(255, 168, 206, 0.28)"
	textCol := "#f8edf3"
	mutedCol := "#bda2b2"
	accentCol := "#ff9ec4"
	accentSoft := "rgba(255, 158, 196, 0.14)"
	codeBg := "#100a10"
	codeBorder := "rgba(255, 158, 196, 0.22)"
	quoteBg := "rgba(255, 158, 196, 0.08)"
	tableHeadBg := "rgba(255, 158, 196, 0.16)"
	if isCream {
		bgOuter = "#f7eff2"
		cardBg = "linear-gradient(160deg, #fffdfd 0%, #fff6f9 100%)"
		borderCol = "rgba(218, 126, 164, 0.30)"
		textCol = "#3a2530"
		mutedCol = "#8a6878"
		accentCol = "#d65d91"
		accentSoft = "rgba(214, 93, 145, 0.10)"
		codeBg = "#faf1f5"
		codeBorder = "rgba(214, 93, 145, 0.20)"
		quoteBg = "rgba(214, 93, 145, 0.07)"
		tableHeadBg = "rgba(214, 93, 145, 0.12)"
	}

	return fmt.Sprintf(`<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8"/>
<style>
  * { box-sizing: border-box; }
  html, body {
    margin: 0; padding: 0;
    background: %s;
    color: %s;
    font-family: "Noto Sans CJK SC", "Source Han Sans SC", "PingFang SC", "Microsoft YaHei", "Noto Color Emoji", "Apple Color Emoji", "Segoe UI Emoji", sans-serif;
    -webkit-font-smoothing: antialiased;
  }
  .stage {
    width: 780px;
    padding: 26px;
    background: %s;
  }
  .card {
    background: %s;
    border: 1.5px solid %s;
    border-radius: 22px;
    padding: 28px 32px 24px;
    box-shadow: 0 18px 42px rgba(0,0,0,0.28);
    position: relative;
    overflow: hidden;
  }
  .header {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 16px;
    padding-bottom: 16px;
    margin-bottom: 18px;
    border-bottom: 1px dashed %s;
  }
  .title {
    font-size: 24px;
    font-weight: 700;
    line-height: 1.35;
    color: %s;
    letter-spacing: 0.3px;
  }
  .badge {
    flex-shrink: 0;
    font-size: 12px;
    color: %s;
    background: %s;
    border: 1px solid %s;
    border-radius: 999px;
    padding: 5px 12px;
    white-space: nowrap;
  }
  .content {
    font-size: 15.5px;
    line-height: 1.75;
    word-break: break-word;
  }
  .content h1 { font-size: 21px; margin: 18px 0 10px; color: %s; }
  .content h2 { font-size: 18.5px; margin: 16px 0 8px; color: %s; border-left: 4px solid %s; padding-left: 10px; }
  .content h3 { font-size: 16.5px; margin: 14px 0 6px; color: %s; }
  .content h4 { font-size: 15.5px; margin: 12px 0 6px; color: %s; }
  .content p { margin: 8px 0; }
  .content ul, .content ol { margin: 8px 0 10px; padding-left: 22px; }
  .content li { margin: 4px 0; }
  .content li.todo { list-style: none; margin-left: -18px; }
  .content li.todo .chk { display: inline-block; width: 20px; color: %s; font-weight: 700; }
  .content li.todo.done { opacity: 0.85; }
  .content blockquote {
    margin: 12px 0;
    padding: 10px 14px;
    border-left: 3.5px solid %s;
    background: %s;
    border-radius: 0 10px 10px 0;
    color: %s;
  }
  .content hr { border: 0; border-top: 1px dashed %s; margin: 16px 0; }
  .content code {
    font-family: "JetBrains Mono", "Fira Code", "Cascadia Mono", "Consolas", "Noto Sans CJK SC", monospace;
    font-size: 13.5px;
    background: %s;
    border: 1px solid %s;
    color: %s;
    padding: 1px 6px;
    border-radius: 6px;
  }
  .code-wrap {
    margin: 12px 0;
    background: %s;
    border: 1px solid %s;
    border-radius: 12px;
    overflow: hidden;
  }
  .code-lang {
    font-size: 11px;
    text-transform: uppercase;
    letter-spacing: 0.8px;
    color: %s;
    padding: 5px 14px;
    border-bottom: 1px solid %s;
    background: %s;
  }
  .code-wrap pre {
    margin: 0;
    padding: 12px 14px;
    overflow-x: auto;
    white-space: pre-wrap;
    word-break: break-all;
  }
  .code-wrap pre code {
    background: transparent;
    border: 0;
    padding: 0;
    color: %s;
    font-size: 13.5px;
    line-height: 1.6;
  }
  .table-wrap { margin: 12px 0; overflow: hidden; border-radius: 12px; border: 1px solid %s; }
  table { width: 100%%; border-collapse: collapse; font-size: 14px; }
  th { background: %s; color: %s; text-align: left; padding: 9px 12px; font-weight: 600; }
  td { padding: 8px 12px; border-top: 1px solid %s; }
  .link { color: %s; text-decoration: underline; }
  /* LaTeX 数学公式印刷级离线排版 */
  .math-inline, .math-block {
    font-family: "Cambria Math", "STIX Two Math", "Latin Modern Math", "Times New Roman", "Noto Serif CJK SC", Georgia, serif;
    letter-spacing: 0.2px;
  }
  .math-inline {
    display: inline-block;
    font-size: 1.06em;
    padding: 0 3px;
    vertical-align: baseline;
  }
  .math-block {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: center;
    margin: 12px 0;
    padding: 12px 18px;
    font-size: 19px;
    line-height: 1.5;
    background: %s;
    border: 1px solid %s;
    border-radius: 12px;
    overflow-x: auto;
  }
  .math-inline var, .math-block var { font-style: italic; font-weight: 500; }
  .math-inline .m-fn, .math-block .m-fn,
  .math-inline .m-rm, .math-block .m-rm { font-style: normal; }
  .math-inline .m-fn, .math-block .m-fn { margin: 0 2px; }
  .math-inline .m-bf, .math-block .m-bf { font-weight: 700; font-style: normal; }
  .math-inline .m-text, .math-block .m-text {
    font-family: "Noto Sans CJK SC", "Microsoft YaHei", sans-serif;
    font-style: normal;
    font-size: 0.92em;
    margin: 0 2px;
  }
  .math-inline .m-op, .math-block .m-op { margin: 0 3px; font-style: normal; }
  .math-inline .m-punc, .math-block .m-punc { margin-right: 4px; font-style: normal; }
  .math-inline .m-sp, .math-block .m-sp { display: inline-block; width: 4px; }
  .math-inline .m-quad, .math-block .m-quad { display: inline-block; width: 14px; }
  .math-inline .m-qquad, .math-block .m-qquad { display: inline-block; width: 26px; }
  .math-inline sup, .math-block sup,
  .math-inline sub, .math-block sub {
    font-size: 0.72em;
    line-height: 1;
    position: relative;
  }
  .math-inline sup, .math-block sup { vertical-align: super; top: -0.15em; }
  .math-inline sub, .math-block sub { vertical-align: sub; bottom: -0.08em; }
  .m-subsup {
    display: inline-flex;
    flex-direction: column;
    vertical-align: middle;
    font-size: 0.72em;
    line-height: 1.05;
    margin-left: 1px;
    text-align: left;
  }
  .m-frac {
    display: inline-flex;
    flex-direction: column;
    align-items: center;
    vertical-align: middle;
    margin: 0 4px;
    font-size: 0.92em;
    line-height: 1.25;
  }
  .m-num-part { padding: 0 4px 2px; border-bottom: 1.2px solid currentColor; text-align: center; }
  .m-den-part { padding: 2px 4px 0; text-align: center; }
  .m-sqrt-wrap { display: inline-flex; align-items: baseline; }
  .m-root-idx { font-size: 0.65em; margin-right: -3px; transform: translateY(-0.4em); }
  .m-sqrt { display: inline-flex; align-items: stretch; margin: 0 2px; }
  .m-rad { font-size: 1.12em; line-height: 1.1; margin-right: 1px; }
  .m-rad-body { border-top: 1.2px solid currentColor; padding: 1px 4px 0 3px; }
  .m-over { text-decoration: overline; padding: 0 1px; }
  .m-under { text-decoration: underline; padding: 0 1px; }
  .m-accent { display: inline-flex; flex-direction: column; align-items: center; line-height: 1; }
  .m-acc-mark { font-size: 0.65em; line-height: 0.6; margin-bottom: 1px; font-style: normal; }
  .m-bigop {
    display: inline-flex;
    flex-direction: column;
    align-items: center;
    vertical-align: middle;
    margin: 0 4px;
    line-height: 1.1;
  }
  .m-bigop .m-op-sym { font-size: 1.35em; font-style: normal; }
  .m-bigop .m-lim-top, .m-bigop .m-lim-bot { font-size: 0.68em; }
  .m-delim-lg { font-size: 1.15em; }
  .m-env { display: inline-flex; align-items: center; vertical-align: middle; margin: 0 3px; }
  .m-mat { display: inline-flex; flex-direction: column; gap: 3px; }
  .m-mat-row { display: flex; gap: 12px; align-items: center; }
  .m-mat-cell { text-align: left; }
  .m-brace-l { font-size: 2.1em; font-weight: 300; line-height: 1; margin-right: 4px; }
  .m-br-l, .m-br-r { font-size: 1.8em; font-weight: 300; line-height: 1; margin: 0 2px; }
  .footer {
    margin-top: 20px;
    padding-top: 12px;
    border-top: 1px dashed %s;
    display: flex;
    justify-content: space-between;
    font-size: 12px;
    color: %s;
  }
</style>
</head>
<body>
  <div class="stage">
    <div class="card">
      <div class="header">
        <div class="title">✦ %s</div>
        <div class="badge">%s</div>
      </div>
      <div class="content">%s</div>
      <div class="footer">
        <span>AstrumYouye · %s手账</span>
        <span>%s</span>
      </div>
    </div>
  </div>
</body>
</html>`,
		bgOuter, textCol,
		bgOuter,
		cardBg, borderCol,
		borderCol,
		accentCol,
		accentCol, accentSoft, borderCol,
		accentCol, accentCol, accentCol, accentCol, accentCol,
		accentCol,
		accentCol, quoteBg, mutedCol,
		borderCol,
		codeBg, codeBorder, accentCol,
		codeBg, codeBorder,
		mutedCol, codeBorder, accentSoft,
		textCol,
		borderCol,
		tableHeadBg, accentCol, borderCol,
		accentCol,
		quoteBg, codeBorder,
		borderCol, mutedCol,
		html.EscapeString(title),
		html.EscapeString(subtitle),
		bodyHTML,
		html.EscapeString(robotName),
		time.Now().Format("2006-01-02 15:04"),
	)
}

func findHeadlessBrowser() string {
	if custom := strings.TrimSpace(os.Getenv("YUKI_CHROME_BIN")); custom != "" {
		if st, err := os.Stat(custom); err == nil && !st.IsDir() {
			return custom
		}
	}
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "microsoft-edge"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	globs := []string{
		"/root/.cache/ms-playwright/chromium-*/chrome-linux/chrome",
		"/root/.cache/ms-playwright/chromium-*/chrome-linux64/chrome",
		"/usr/bin/google-chrome*",
		"/usr/bin/chromium*",
		"/opt/google/chrome/chrome",
	}
	for _, g := range globs {
		if ms, err := filepath.Glob(g); err == nil && len(ms) > 0 {
			return ms[len(ms)-1]
		}
	}
	return ""
}

// trimBottomUniformBackground 扫描 PNG 底部与右下角同色的多余空白行，保留 padPx 边距，实现精确自适应内容高度。
func trimBottomUniformBackground(pngPath string, padPx int) error {
	f, err := os.Open(pngPath)
	if err != nil {
		return err
	}
	img, err := png.Decode(f)
	_ = f.Close()
	if err != nil {
		return err
	}
	b := img.Bounds()
	if b.Dx() < 10 || b.Dy() < 10 {
		return nil
	}
	bg := color.NRGBAModel.Convert(img.At(b.Min.X+2, b.Max.Y-2)).(color.NRGBA)
	nearBg := func(c color.Color) bool {
		n := color.NRGBAModel.Convert(c).(color.NRGBA)
		dr := int(n.R) - int(bg.R)
		dg := int(n.G) - int(bg.G)
		db := int(n.B) - int(bg.B)
		if dr < 0 {
			dr = -dr
		}
		if dg < 0 {
			dg = -dg
		}
		if db < 0 {
			db = -db
		}
		return dr <= 4 && dg <= 4 && db <= 4
	}
	lastContentY := b.Max.Y - 1
	for y := b.Max.Y - 1; y >= b.Min.Y; y-- {
		rowIsBg := true
		for x := b.Min.X; x < b.Max.X; x += 2 {
			if !nearBg(img.At(x, y)) {
				rowIsBg = false
				break
			}
		}
		if !rowIsBg {
			lastContentY = y
			break
		}
	}
	newH := lastContentY - b.Min.Y + 1 + padPx
	if newH < 200 {
		newH = 200
	}
	if newH >= b.Dy()-16 {
		return nil
	}
	cropped := image.NewNRGBA(image.Rect(0, 0, b.Dx(), newH))
	for y := 0; y < newH; y++ {
		for x := 0; x < b.Dx(); x++ {
			cropped.Set(x, y, img.At(b.Min.X+x, b.Min.Y+y))
		}
	}
	tmp := pngPath + ".crop.tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if err := png.Encode(out, cropped); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	_ = out.Close()
	return os.Rename(tmp, pngPath)
}

// RenderHTMLToPNG 复用本地无头 Chrome 2x 截图与纯 Go 底部留白裁切，供手账卡片和每日群报海报共用。
func RenderHTMLToPNG(ctx context.Context, htmlContent, outPNG string) error {
	return renderHTMLToCardPNG(ctx, htmlContent, outPNG)
}

func renderHTMLToCardPNG(ctx context.Context, htmlContent, outPNG string) error {
	chromeBin := findHeadlessBrowser()
	if chromeBin == "" {
		return fmt.Errorf("未找到本地无头浏览器 (google-chrome / chromium)")
	}
	tmpHTML := outPNG + ".html"
	if err := os.WriteFile(tmpHTML, []byte(htmlContent), 0o644); err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmpHTML) }()

	absHTML, _ := filepath.Abs(tmpHTML)
	absPNG, _ := filepath.Abs(outPNG)
	fileURL := "file://" + filepath.ToSlash(absHTML)

	// 估算一个足够宽裕的初始高度，再用 trimBottomUniformBackground 精确裁剪底边
	estHeight := 1600 + strings.Count(htmlContent, "<p>")*42 + strings.Count(htmlContent, "<li>")*34 + strings.Count(htmlContent, "\n")*12
	if estHeight < 1800 {
		estHeight = 1800
	}
	if estHeight > 6000 {
		estHeight = 6000
	}

	rCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	args := []string{
		"--headless=new",
		"--no-sandbox",
		"--disable-gpu",
		"--disable-dev-shm-usage",
		"--hide-scrollbars",
		"--force-device-scale-factor=2",
		fmt.Sprintf("--window-size=780,%d", estHeight),
		"--screenshot=" + absPNG,
		fileURL,
	}
	cmd := exec.CommandContext(rCtx, chromeBin, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		// 兼容较老 Chromium 不支持 --headless=new
		args[0] = "--headless"
		cmd2 := exec.CommandContext(rCtx, chromeBin, args...)
		if out2, err2 := cmd2.CombinedOutput(); err2 != nil {
			return fmt.Errorf("chrome 截图失败: %v (%s / %s)", err2, strings.TrimSpace(string(out)), strings.TrimSpace(string(out2)))
		}
	}
	if _, err := os.Stat(absPNG); err != nil {
		return fmt.Errorf("未生成卡片图片: %w", err)
	}
	// 2x DPI 下保留 52px（视觉 26px）均匀底边距，与顶部 26px 对称
	_ = trimBottomUniformBackground(absPNG, 52)
	return nil
}

// buildCardForwardNodes 将 Markdown 手账拆分成便于在 QQ 合并转发里一键复制的节点：
// 节点 1 为完整原文（带标题），若正文含围栏代码块，每个代码块额外拆出独立纯代码节点方便手机长按复制。
func buildCardForwardNodes(botQQ int64, robotName, title, md string) []gateway.ForwardNode {
	if strings.TrimSpace(robotName) == "" {
		robotName = "幽夜"
	}
	var nodes []gateway.ForwardNode
	header := strings.TrimSpace(title)
	fullText := strings.TrimSpace(md)
	if header != "" {
		fullText = "【" + header + "】\n\n" + fullText
	}
	// QQ 单条转发节点不宜过长，超过 3500 字按段落切分
	for _, chunk := range splitForwardChunks(fullText, 3500) {
		nodes = append(nodes, gateway.ForwardNode{
			UserID:   botQQ,
			Nickname: robotName + " · 手账原文",
			Text:     chunk,
		})
	}
	// 提取围栏代码块为独立纯代码节点，方便手机 QQ 一键全选复制
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	inCode := false
	codeLang := ""
	var buf []string
	codeIdx := 0
	for _, ln := range lines {
		tr := strings.TrimSpace(ln)
		if strings.HasPrefix(tr, "```") {
			if !inCode {
				inCode = true
				codeLang = strings.TrimSpace(strings.TrimPrefix(tr, "```"))
				buf = nil
			} else {
				code := strings.TrimSpace(strings.Join(buf, "\n"))
				if code != "" {
					codeIdx++
					label := fmt.Sprintf("%s · 代码片段#%d", robotName, codeIdx)
					if codeLang != "" {
						label += " (" + codeLang + ")"
					}
					nodes = append(nodes, gateway.ForwardNode{
						UserID:   botQQ,
						Nickname: label,
						Text:     code,
					})
				}
				inCode = false
				codeLang = ""
				buf = nil
			}
			continue
		}
		if inCode {
			buf = append(buf, ln)
		}
	}
	return nodes
}

func splitForwardChunks(s string, maxRunes int) []string {
	s = strings.TrimSpace(s)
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
			out = append(out, strings.TrimSpace(string(runes)))
			break
		}
		cut := maxRunes
		for i := maxRunes; i > maxRunes-400 && i > 0; i-- {
			if runes[i] == '\n' {
				cut = i
				break
			}
		}
		out = append(out, strings.TrimSpace(string(runes[:cut])))
		runes = runes[cut:]
	}
	return out
}

func registerMarkdownCardTool(reg *Registry, deps ActionDeps) {
	reg.Register(Spec{
		Name:        "send_markdown_card",
		Description: "把较长的 Markdown 资料、代码片段、对比表格、总结报告渲染成一张精致的幽夜专属手账卡片图片发到当前 QQ 聊天，并默认紧跟附带一条合并转发消息（内含可复制原文与独立代码片段，方便查看与复制）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"title":          map[string]any{"type": "string", "description": "手账卡片标题（简短吸睛）"},
				"markdown":       map[string]any{"type": "string", "description": "完整的 Markdown 正文（支持标题、粗体、列表、引用、代码块、表格）"},
				"theme":          map[string]any{"type": "string", "enum": []string{"gothic", "cream"}, "description": "配色风格：gothic(幽夜暗夜玫瑰，默认) 或 cream(温柔奶白手账)"},
				"subtitle":       map[string]any{"type": "string", "description": "可选：右上角小标签（如分类名或日期）"},
				"attach_forward": map[string]any{"type": "boolean", "description": "发完卡片图后是否紧跟一条可复制原文的合并转发消息，默认 true"},
			},
			"required": []string{"title", "markdown"},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			var args struct {
				Title         string `json:"title"`
				Markdown      string `json:"markdown"`
				Theme         string `json:"theme"`
				Subtitle      string `json:"subtitle"`
				AttachForward *bool  `json:"attach_forward"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			md := strings.TrimSpace(args.Markdown)
			if md == "" {
				return ToolResult{Success: false, Error: "empty_markdown", Content: "Markdown 内容不能为空哦"}
			}
			robotName := "幽夜"
			var botQQ int64
			if deps.Config != nil {
				if strings.TrimSpace(deps.Config.RobotName) != "" {
					robotName = deps.Config.RobotName
				}
				botQQ = deps.Config.Connection.QQ
			}
			outDir := filepath.Join(deps.ProjectRoot, "output", "cards")
			_ = os.MkdirAll(outDir, 0o755)
			outPath := filepath.Join(outDir, fmt.Sprintf("card_%d.png", time.Now().UnixMilli()))

			htmlDoc := BuildMarkdownCardHTML(args.Title, args.Subtitle, md, args.Theme, robotName)
			if err := renderHTMLToCardPNG(ctx, htmlDoc, outPath); err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "渲染手账卡片失败：" + err.Error()}
			}
			tagNote := ""
			if deps.ImageStore != nil {
				if tag := deps.ImageStore.RegisterFile(tc.ChatID, outPath, "手账卡片"); tag != "" {
					tagNote = "（短索引 " + tag + "）"
				}
			}
			if deps.NoNapCat || deps.Gateway == nil || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
				return ToolResult{Success: true, Content: fmt.Sprintf("（沙盒模式）手账卡片已渲染保存到 %s%s", outPath, tagNote)}
			}
			if err := deps.Gateway.SendLocalImage(ctx, tc.ChatID, tc.Mode, outPath, 0); err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "卡片已渲染但发 QQ 失败：" + err.Error()}
			}
			attachFwd := args.AttachForward == nil || *args.AttachForward
			fwdNote := ""
			if attachFwd {
				nodes := buildCardForwardNodes(botQQ, robotName, args.Title, md)
				sourceTitle := robotName + "的手账"
				if t := strings.TrimSpace(args.Title); t != "" {
					sourceTitle = "幽夜手账 · " + t
				}
				if ferr := deps.Gateway.SendForwardMsg(ctx, tc.ChatID, tc.Mode, nodes, sourceTitle, fmt.Sprintf("共 %d 条节点（点开可直接复制原文/代码）", len(nodes))); ferr == nil {
					fwdNote = "，并已附带一条可复制原文/代码的合并转发消息"
				} else {
					fwdNote = fmt.Sprintf("（附带合并转发失败：%v）", ferr)
				}
			}
			return ToolResult{
				Success: true,
				Content: fmt.Sprintf("已将《%s》渲染成精致手账卡片发到聊天里啦%s%s！接下来只需简单说一两句收尾，不用把长正文再文字复述一遍。", strings.TrimSpace(args.Title), tagNote, fwdNote),
			}
		},
	})

	// send_forward_msg：独立合并转发消息发送工具（长文本/多段整理不刷屏）
	reg.Register(Spec{
		Name:        "send_forward_msg",
		Description: "把多段长文本、代码、参考链接或清单打包成一条 QQ 合并转发消息发到当前群聊或私聊，既方便复制又不会刷屏。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"title": map[string]any{"type": "string", "description": "合并转发卡片外显标题（如「幽夜整理的资料」）"},
				"items": map[string]any{
					"type":        "array",
					"description": "转发节点列表，每个元素是一段文本",
					"items":       map[string]any{"type": "string"},
				},
			},
			"required": []string{"items"},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			var args struct {
				Title string   `json:"title"`
				Items []string `json:"items"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			robotName := "幽夜"
			var botQQ int64
			if deps.Config != nil {
				if strings.TrimSpace(deps.Config.RobotName) != "" {
					robotName = deps.Config.RobotName
				}
				botQQ = deps.Config.Connection.QQ
			}
			var nodes []gateway.ForwardNode
			for _, it := range args.Items {
				if s := strings.TrimSpace(it); s != "" {
					nodes = append(nodes, gateway.ForwardNode{UserID: botQQ, Nickname: robotName, Text: s})
				}
			}
			if len(nodes) == 0 {
				return ToolResult{Success: false, Error: "empty_items", Content: "合并转发内容不能为空哦"}
			}
			if deps.NoNapCat || deps.Gateway == nil || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
				return ToolResult{Success: true, Content: fmt.Sprintf("（沙盒模式）已模拟发送 %d 条合并转发节点", len(nodes))}
			}
			src := strings.TrimSpace(args.Title)
			if src == "" {
				src = robotName + "的整理记录"
			}
			if err := deps.Gateway.SendForwardMsg(ctx, tc.ChatID, tc.Mode, nodes, src, fmt.Sprintf("共 %d 条消息，点开查看详情", len(nodes))); err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "发送合并转发失败：" + err.Error()}
			}
			return ToolResult{Success: true, Content: fmt.Sprintf("已把 %d 段内容打包成合并转发发到聊天里啦！", len(nodes))}
		},
	})
}
