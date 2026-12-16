package tools

import (
	"fmt"
	"html"
	"strings"
	"unicode"
)

// RenderLaTeXMathToHTML 将常见 LaTeX 数学公式（高数/线代/概率/物理）以零外部依赖的纯 Go 递归下降方式
// 渲染为印刷级 HTML+CSS 排版（完全离线可用，不依赖外网 CDN）。
func RenderLaTeXMathToHTML(src string, display bool) string {
	expr := strings.TrimSpace(src)
	if expr == "" {
		return ""
	}
	p := &texParser{s: expr, display: display}
	inner := p.parseNodes("")
	if display {
		return `<div class="math-block">` + inner + `</div>`
	}
	return `<span class="math-inline">` + inner + `</span>`
}

type texParser struct {
	s       string
	pos     int
	display bool
}

func (p *texParser) eof() bool { return p.pos >= len(p.s) }

func (p *texParser) peek() byte {
	if p.eof() {
		return 0
	}
	return p.s[p.pos]
}

func (p *texParser) skipSpaces() {
	for !p.eof() && (p.s[p.pos] == ' ' || p.s[p.pos] == '\t' || p.s[p.pos] == '\n' || p.s[p.pos] == '\r') {
		p.pos++
	}
}

func (p *texParser) parseNodes(stop string) string {
	var b strings.Builder
	for !p.eof() {
		if stop != "" && strings.HasPrefix(p.s[p.pos:], stop) {
			p.pos += len(stop)
			break
		}
		ch := p.peek()
		if ch == '}' && stop == "" {
			p.pos++
			break
		}
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			p.skipSpaces()
			continue
		}
		node := p.parseAtomWithScripts()
		b.WriteString(node)
	}
	return b.String()
}

func (p *texParser) parseGroupOrAtom() string {
	p.skipSpaces()
	if p.eof() {
		return ""
	}
	if p.peek() == '{' {
		p.pos++
		return p.parseNodes("}")
	}
	return p.parseAtom()
}

func (p *texParser) parseRawGroup() string {
	p.skipSpaces()
	if p.eof() {
		return ""
	}
	if p.peek() != '{' {
		ch := p.s[p.pos]
		p.pos++
		return string(ch)
	}
	p.pos++
	start := p.pos
	depth := 1
	for !p.eof() && depth > 0 {
		if p.s[p.pos] == '\\' && p.pos+1 < len(p.s) {
			p.pos += 2
			continue
		}
		if p.s[p.pos] == '{' {
			depth++
		} else if p.s[p.pos] == '}' {
			depth--
			if depth == 0 {
				res := p.s[start:p.pos]
				p.pos++
				return res
			}
		}
		p.pos++
	}
	return p.s[start:p.pos]
}

func (p *texParser) parseOptionalBracket() (string, bool) {
	p.skipSpaces()
	if p.eof() || p.peek() != '[' {
		return "", false
	}
	p.pos++
	return p.parseNodes("]"), true
}

func (p *texParser) parseAtomWithScripts() string {
	base, isBigOp := p.parseAtomEx()
	var sub, sup string
	var primes int

	for {
		p.skipSpaces()
		if p.eof() {
			break
		}
		ch := p.peek()
		if ch == '\'' {
			for !p.eof() && p.peek() == '\'' {
				primes++
				p.pos++
			}
			continue
		}
		if ch == '_' && sub == "" {
			p.pos++
			sub = p.parseGroupOrAtom()
			continue
		}
		if ch == '^' && sup == "" {
			p.pos++
			sup = p.parseGroupOrAtom()
			continue
		}
		break
	}

	if primes > 0 {
		primeStr := renderPrimes(primes)
		if sup != "" {
			sup = primeStr + sup
		} else {
			sup = primeStr
		}
	}

	if sub == "" && sup == "" {
		return base
	}
	if isBigOp && p.display {
		var sb strings.Builder
		sb.WriteString(`<span class="m-bigop">`)
		if sup != "" {
			sb.WriteString(`<span class="m-lim-top">` + sup + `</span>`)
		}
		sb.WriteString(`<span class="m-op-sym">` + base + `</span>`)
		if sub != "" {
			sb.WriteString(`<span class="m-lim-bot">` + sub + `</span>`)
		}
		sb.WriteString(`</span>`)
		return sb.String()
	}
	if sub != "" && sup != "" {
		return base + `<span class="m-subsup"><span class="m-sup">` + sup + `</span><span class="m-sub">` + sub + `</span></span>`
	}
	if sup != "" {
		return base + `<sup>` + sup + `</sup>`
	}
	return base + `<sub>` + sub + `</sub>`
}

func renderPrimes(n int) string {
	switch n {
	case 1:
		return "′"
	case 2:
		return "″"
	case 3:
		return "‴"
	default:
		return strings.Repeat("′", n)
	}
}

func (p *texParser) parseAtom() string {
	s, _ := p.parseAtomEx()
	return s
}

func (p *texParser) parseAtomEx() (string, bool) {
	p.skipSpaces()
	if p.eof() {
		return "", false
	}
	ch := p.peek()

	// 分组 { ... }
	if ch == '{' {
		p.pos++
		return p.parseNodes("}"), false
	}

	// 命令 \...
	if ch == '\\' {
		return p.parseCommand()
	}

	// 连续数字（含小数点）
	if ch >= '0' && ch <= '9' {
		start := p.pos
		for !p.eof() && ((p.s[p.pos] >= '0' && p.s[p.pos] <= '9') || (p.s[p.pos] == '.' && p.pos+1 < len(p.s) && p.s[p.pos+1] >= '0' && p.s[p.pos+1] <= '9')) {
			p.pos++
		}
		return `<span class="m-num">` + html.EscapeString(p.s[start:p.pos]) + `</span>`, false
	}

	// 单个拉丁字母变量 -> 数学斜体
	if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') {
		p.pos++
		return `<var>` + string(ch) + `</var>`, false
	}

	// 常见运算符与分隔符
	p.pos++
	switch ch {
	case '+':
		return `<span class="m-op">+</span>`, false
	case '-':
		return `<span class="m-op">−</span>`, false
	case '=':
		return `<span class="m-op">=</span>`, false
	case '<':
		return `<span class="m-op">&lt;</span>`, false
	case '>':
		return `<span class="m-op">&gt;</span>`, false
	case ',':
		return `<span class="m-punc">,</span>`, false
	case ';':
		return `<span class="m-punc">;</span>`, false
	case ':':
		return `<span class="m-op">:</span>`, false
	case '(':
		return `<span class="m-delim">(</span>`, false
	case ')':
		return `<span class="m-delim">)</span>`, false
	case '[':
		return `<span class="m-delim">[</span>`, false
	case ']':
		return `<span class="m-delim">]</span>`, false
	case '|':
		return `<span class="m-delim">|</span>`, false
	case '*':
		return `<span class="m-op">∗</span>`, false
	case '/':
		return `<span class="m-op">/</span>`, false
	case '!':
		return `!`, false
	case '\'':
		return `′`, false
	default:
		// 处理多字节 UTF-8（如公式里的中文）
		p.pos--
		r := []rune(p.s[p.pos:])[0]
		p.pos += len(string(r))
		if unicode.Is(unicode.Han, r) {
			return `<span class="m-text">` + html.EscapeString(string(r)) + `</span>`, false
		}
		return html.EscapeString(string(r)), false
	}
}

func (p *texParser) parseCommand() (string, bool) {
	p.pos++ // skip '\'
	if p.eof() {
		return "", false
	}
	ch := p.peek()
	// 单符号转义命令：\\ \, \; \: \! \{ \} \| \% \_ \space
	if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')) {
		p.pos++
		switch ch {
		case '\\':
			return `<br/>`, false
		case ',', ';', ':', ' ':
			return `<span class="m-sp"></span>`, false
		case '!':
			return ``, false
		case '{', '}', '|', '%', '_', '#', '&', '$':
			return html.EscapeString(string(ch)), false
		default:
			return html.EscapeString(string(ch)), false
		}
	}

	start := p.pos
	for !p.eof() && ((p.s[p.pos] >= 'a' && p.s[p.pos] <= 'z') || (p.s[p.pos] >= 'A' && p.s[p.pos] <= 'Z')) {
		p.pos++
	}
	cmd := p.s[start:p.pos]

	switch cmd {
	case "frac", "dfrac", "tfrac", "cfrac":
		num := p.parseGroupOrAtom()
		den := p.parseGroupOrAtom()
		return `<span class="m-frac"><span class="m-num-part">` + num + `</span><span class="m-den-part">` + den + `</span></span>`, false

	case "sqrt":
		idx, hasIdx := p.parseOptionalBracket()
		body := p.parseGroupOrAtom()
		if hasIdx {
			return `<span class="m-sqrt-wrap"><sup class="m-root-idx">` + idx + `</sup><span class="m-sqrt"><span class="m-rad">√</span><span class="m-rad-body">` + body + `</span></span></span>`, false
		}
		return `<span class="m-sqrt"><span class="m-rad">√</span><span class="m-rad-body">` + body + `</span></span>`, false

	case "text", "textrm", "mbox", "operatorname":
		raw := p.parseRawGroup()
		return `<span class="m-text">` + html.EscapeString(raw) + `</span>`, false

	case "mathrm", "rm":
		inner := p.parseGroupOrAtom()
		return `<span class="m-rm">` + inner + `</span>`, false

	case "mathbf", "bf", "boldsymbol", "bm":
		inner := p.parseGroupOrAtom()
		return `<span class="m-bf">` + inner + `</span>`, false

	case "mathbb":
		raw := strings.TrimSpace(p.parseRawGroup())
		return `<span class="m-bb">` + html.EscapeString(toBlackboardBold(raw)) + `</span>`, false

	case "mathcal":
		inner := p.parseGroupOrAtom()
		return `<span class="m-cal">` + inner + `</span>`, false

	case "overline", "bar":
		inner := p.parseGroupOrAtom()
		return `<span class="m-over">` + inner + `</span>`, false

	case "underline":
		inner := p.parseGroupOrAtom()
		return `<span class="m-under">` + inner + `</span>`, false

	case "vec":
		inner := p.parseGroupOrAtom()
		return `<span class="m-accent"><span class="m-acc-mark">→</span>` + inner + `</span>`, false

	case "hat", "widehat":
		inner := p.parseGroupOrAtom()
		return `<span class="m-accent"><span class="m-acc-mark">^</span>` + inner + `</span>`, false

	case "tilde", "widetilde":
		inner := p.parseGroupOrAtom()
		return `<span class="m-accent"><span class="m-acc-mark">~</span>` + inner + `</span>`, false

	case "dot":
		inner := p.parseGroupOrAtom()
		return `<span class="m-accent"><span class="m-acc-mark">·</span>` + inner + `</span>`, false

	case "ddot":
		inner := p.parseGroupOrAtom()
		return `<span class="m-accent"><span class="m-acc-mark">··</span>` + inner + `</span>`, false

	case "left", "right", "big", "Big", "bigg", "Bigg", "bigl", "bigr", "Bigl", "Bigr":
		p.skipSpaces()
		if p.eof() {
			return "", false
		}
		if p.peek() == '.' {
			p.pos++
			return "", false
		}
		if p.peek() == '\\' {
			sym, _ := p.parseCommand()
			return `<span class="m-delim-lg">` + sym + `</span>`, false
		}
		d := p.s[p.pos]
		p.pos++
		return `<span class="m-delim-lg">` + html.EscapeString(string(d)) + `</span>`, false

	case "quad":
		return `<span class="m-quad"></span>`, false
	case "qquad":
		return `<span class="m-qquad"></span>`, false
	case "displaystyle", "textstyle", "scriptstyle", "limits", "nolimits":
		return "", false

	case "begin":
		env := strings.TrimSpace(p.parseRawGroup())
		endTag := `\end{` + env + `}`
		endIdx := strings.Index(p.s[p.pos:], endTag)
		var envBody string
		if endIdx >= 0 {
			envBody = p.s[p.pos : p.pos+endIdx]
			p.pos += endIdx + len(endTag)
		} else {
			envBody = p.s[p.pos:]
			p.pos = len(p.s)
		}
		return renderTexEnvironment(env, envBody), false

	case "sum":
		return `∑`, true
	case "prod":
		return `∏`, true
	case "int":
		return `∫`, true
	case "iint":
		return `∬`, true
	case "iiint":
		return `∭`, true
	case "oint":
		return `∮`, true
	case "bigcup":
		return `⋃`, true
	case "bigcap":
		return `⋂`, true
	case "lim":
		return `<span class="m-fn">lim</span>`, true
	case "limsup":
		return `<span class="m-fn">lim sup</span>`, true
	case "liminf":
		return `<span class="m-fn">lim inf</span>`, true
	case "max", "min", "sup", "inf":
		return `<span class="m-fn">` + cmd + `</span>`, true
	}

	// 标准正体数学函数名
	if isMathFuncName(cmd) {
		return `<span class="m-fn">` + cmd + `</span>`, false
	}

	// 希腊字母（小写斜体，大写正体）与数学符号
	if sym, isGreekLower, ok := lookupTexSymbol(cmd); ok {
		if isGreekLower {
			return `<var class="m-greek">` + sym + `</var>`, false
		}
		return `<span class="m-sym">` + sym + `</span>`, false
	}

	// 未知命令温和降级显示，绝不崩溃或吞字
	return `<span class="m-rm">` + html.EscapeString(cmd) + `</span>`, false
}

func renderTexEnvironment(env, body string) string {
	rows := splitTexRows(body)
	var tb strings.Builder
	tb.WriteString(`<span class="m-mat">`)
	for _, r := range rows {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		cols := strings.Split(r, "&")
		tb.WriteString(`<span class="m-mat-row">`)
		for _, c := range cols {
			subP := &texParser{s: strings.TrimSpace(c), display: false}
			tb.WriteString(`<span class="m-mat-cell">` + subP.parseNodes("") + `</span>`)
		}
		tb.WriteString(`</span>`)
	}
	tb.WriteString(`</span>`)

	switch env {
	case "cases":
		return `<span class="m-env m-cases"><span class="m-brace-l">{</span>` + tb.String() + `</span>`
	case "pmatrix":
		return `<span class="m-env m-pmatrix"><span class="m-br-l">(</span>` + tb.String() + `<span class="m-br-r">)</span></span>`
	case "bmatrix":
		return `<span class="m-env m-bmatrix"><span class="m-br-l">[</span>` + tb.String() + `<span class="m-br-r">]</span></span>`
	case "Bmatrix":
		return `<span class="m-env"><span class="m-br-l">{</span>` + tb.String() + `<span class="m-br-r">}</span></span>`
	case "vmatrix":
		return `<span class="m-env"><span class="m-br-l">|</span>` + tb.String() + `<span class="m-br-r">|</span></span>`
	case "Vmatrix":
		return `<span class="m-env"><span class="m-br-l">‖</span>` + tb.String() + `<span class="m-br-r">‖</span></span>`
	default:
		return `<span class="m-env">` + tb.String() + `</span>`
	}
}

func splitTexRows(body string) []string {
	var out []string
	var cur strings.Builder
	depth := 0
	for i := 0; i < len(body); i++ {
		if body[i] == '{' {
			depth++
			cur.WriteByte('{')
			continue
		}
		if body[i] == '}' {
			if depth > 0 {
				depth--
			}
			cur.WriteByte('}')
			continue
		}
		if depth == 0 && body[i] == '\\' && i+1 < len(body) && body[i+1] == '\\' {
			out = append(out, cur.String())
			cur.Reset()
			i++
			continue
		}
		cur.WriteByte(body[i])
	}
	if strings.TrimSpace(cur.String()) != "" {
		out = append(out, cur.String())
	}
	return out
}

func toBlackboardBold(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case 'R':
			b.WriteRune('ℝ')
		case 'N':
			b.WriteRune('ℕ')
		case 'Z':
			b.WriteRune('ℤ')
		case 'Q':
			b.WriteRune('ℚ')
		case 'C':
			b.WriteRune('ℂ')
		case 'P':
			b.WriteRune('ℙ')
		case 'E':
			b.WriteRune('𝔼')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isMathFuncName(cmd string) bool {
	switch cmd {
	case "sin", "cos", "tan", "cot", "sec", "csc",
		"arcsin", "arccos", "arctan",
		"sinh", "cosh", "tanh", "coth",
		"ln", "log", "lg", "exp",
		"det", "dim", "ker", "rank", "tr", "arg", "deg", "gcd", "lcm", "mod", "bmod", "pmod":
		return true
	}
	return false
}

func lookupTexSymbol(cmd string) (string, bool, bool) {
	switch cmd {
	// 小写希腊字母
	case "alpha":
		return "α", true, true
	case "beta":
		return "β", true, true
	case "gamma":
		return "γ", true, true
	case "delta":
		return "δ", true, true
	case "epsilon", "varepsilon":
		return "ε", true, true
	case "zeta":
		return "ζ", true, true
	case "eta":
		return "η", true, true
	case "theta", "vartheta":
		return "θ", true, true
	case "iota":
		return "ι", true, true
	case "kappa":
		return "κ", true, true
	case "lambda":
		return "λ", true, true
	case "mu":
		return "μ", true, true
	case "nu":
		return "ν", true, true
	case "xi":
		return "ξ", true, true
	case "pi", "varpi":
		return "π", true, true
	case "rho", "varrho":
		return "ρ", true, true
	case "sigma", "varsigma":
		return "σ", true, true
	case "tau":
		return "τ", true, true
	case "upsilon":
		return "υ", true, true
	case "phi", "varphi":
		return "φ", true, true
	case "chi":
		return "χ", true, true
	case "psi":
		return "ψ", true, true
	case "omega":
		return "ω", true, true

	// 大写希腊字母
	case "Gamma":
		return "Γ", false, true
	case "Delta":
		return "Δ", false, true
	case "Theta":
		return "Θ", false, true
	case "Lambda":
		return "Λ", false, true
	case "Xi":
		return "Ξ", false, true
	case "Pi":
		return "Π", false, true
	case "Sigma":
		return "Σ", false, true
	case "Upsilon":
		return "Υ", false, true
	case "Phi":
		return "Φ", false, true
	case "Psi":
		return "Ψ", false, true
	case "Omega":
		return "Ω", false, true

	// 箭头、关系、微积分与集合符号
	case "to", "rightarrow":
		return " → ", false, true
	case "leftarrow", "gets":
		return " ← ", false, true
	case "leftrightarrow":
		return " ↔ ", false, true
	case "Rightarrow", "implies":
		return " ⇒ ", false, true
	case "Leftarrow":
		return " ⇐ ", false, true
	case "Leftrightarrow", "iff":
		return " ⇔ ", false, true
	case "mapsto":
		return " ↦ ", false, true
	case "neq", "ne":
		return " ≠ ", false, true
	case "le", "leq", "leqslant":
		return " ≤ ", false, true
	case "ge", "geq", "geqslant":
		return " ≥ ", false, true
	case "approx":
		return " ≈ ", false, true
	case "equiv":
		return " ≡ ", false, true
	case "sim":
		return " ∼ ", false, true
	case "simeq", "cong":
		return " ≅ ", false, true
	case "propto":
		return " ∝ ", false, true
	case "pm":
		return " ± ", false, true
	case "mp":
		return " ∓ ", false, true
	case "times":
		return " × ", false, true
	case "div":
		return " ÷ ", false, true
	case "cdot":
		return "·", false, true
	case "circ":
		return "°", false, true
	case "degree":
		return "°", false, true
	case "cdots":
		return "⋯", false, true
	case "ldots", "dots":
		return "…", false, true
	case "vdots":
		return "⋮", false, true
	case "ddots":
		return "⋱", false, true
	case "infty":
		return "∞", false, true
	case "partial":
		return "∂", false, true
	case "nabla":
		return "∇", false, true
	case "forall":
		return "∀", false, true
	case "exists":
		return "∃", false, true
	case "in":
		return " ∈ ", false, true
	case "notin":
		return " ∉ ", false, true
	case "subset":
		return " ⊂ ", false, true
	case "subseteq":
		return " ⊆ ", false, true
	case "supset":
		return " ⊃ ", false, true
	case "supseteq":
		return " ⊇ ", false, true
	case "cup":
		return " ∪ ", false, true
	case "cap":
		return " ∩ ", false, true
	case "emptyset", "varnothing":
		return "∅", false, true
	case "neg", "lnot":
		return "¬", false, true
	case "land", "wedge":
		return " ∧ ", false, true
	case "lor", "vee":
		return " ∨ ", false, true
	case "oplus":
		return " ⊕ ", false, true
	case "otimes":
		return " ⊗ ", false, true
	case "angle":
		return "∠", false, true
	case "perp":
		return " ⊥ ", false, true
	case "parallel":
		return " ∥ ", false, true
	case "triangle":
		return "△", false, true
	case "therefore":
		return "∴", false, true
	case "because":
		return "∵", false, true
	case "ell":
		return "ℓ", true, true
	case "hbar":
		return "ℏ", true, true
	case "Re":
		return "Re", false, true
	case "Im":
		return "Im", false, true
	case "langle":
		return "⟨", false, true
	case "rangle":
		return "⟩", false, true
	case "lfloor":
		return "⌊", false, true
	case "rfloor":
		return "⌋", false, true
	case "lceil":
		return "⌈", false, true
	case "rceil":
		return "⌉", false, true
	case "mid":
		return " | ", false, true
	}
	return "", false, false
}

// extractInlineMathTokens 在 Markdown 行内渲染阶段先抽出 $$...$$、\(...\) 与 $...$ 并转为 HTML 占位符，
// 防止内部 * _ ~ < > 被 Markdown 斜体/粗体或 HTML 转义破坏，同时避开正常价格文本（如 $100）。
func extractInlineMathTokens(s string, store *[]string) string {
	var out strings.Builder
	n := len(s)
	for i := 0; i < n; {
		// 1. 块级行内 $$...$$
		if i+1 < n && s[i] == '$' && s[i+1] == '$' {
			end := strings.Index(s[i+2:], "$$")
			if end > 0 {
				expr := s[i+2 : i+2+end]
				idx := len(*store)
				*store = append(*store, RenderLaTeXMathToHTML(expr, true))
				out.WriteString(fmt.Sprintf("\x00MATH%d\x00", idx))
				i = i + 2 + end + 2
				continue
			}
		}
		// 2. \(...\) 行内公式
		if i+1 < n && s[i] == '\\' && s[i+1] == '(' {
			end := strings.Index(s[i+2:], `\)`)
			if end > 0 {
				expr := s[i+2 : i+2+end]
				idx := len(*store)
				*store = append(*store, RenderLaTeXMathToHTML(expr, false))
				out.WriteString(fmt.Sprintf("\x00MATH%d\x00", idx))
				i = i + 2 + end + 2
				continue
			}
		}
		// 3. \[...\] 块级公式
		if i+1 < n && s[i] == '\\' && s[i+1] == '[' {
			end := strings.Index(s[i+2:], `\]`)
			if end > 0 {
				expr := s[i+2 : i+2+end]
				idx := len(*store)
				*store = append(*store, RenderLaTeXMathToHTML(expr, true))
				out.WriteString(fmt.Sprintf("\x00MATH%d\x00", idx))
				i = i + 2 + end + 2
				continue
			}
		}
		// 4. 转义 \$ 保留原样
		if i+1 < n && s[i] == '\\' && s[i+1] == '$' {
			out.WriteByte('$')
			i += 2
			continue
		}
		// 5. 行内 $...$（不跨行，开头不为空格，结尾不为空格；避开纯价格如 "$10 与 $20" 仅当内部明显像公式或紧跟配对）
		if s[i] == '$' && i+1 < n && s[i+1] != ' ' && s[i+1] != '\t' && s[i+1] != '$' {
			end := -1
			for j := i + 1; j < n; j++ {
				if s[j] == '\\' && j+1 < n {
					j++
					continue
				}
				if s[j] == '\n' {
					break
				}
				if s[j] == '$' {
					if j > i+1 && s[j-1] != ' ' && s[j-1] != '\t' {
						end = j
					}
					break
				}
			}
			if end > i+1 {
				expr := s[i+1 : end]
				if !looksLikeTwoPrices(expr) {
					idx := len(*store)
					*store = append(*store, RenderLaTeXMathToHTML(expr, false))
					out.WriteString(fmt.Sprintf("\x00MATH%d\x00", idx))
					i = end + 1
					continue
				}
			}
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String()
}

// looksLikeTwoPrices 防止把 "$10 到 $20" 这种普通货币文本误判成数学公式。
func looksLikeTwoPrices(expr string) bool {
	if len(expr) == 0 || expr[0] < '0' || expr[0] > '9' {
		return false
	}
	// 如果含中文字符且不含常见数学运算符/反斜杠/上下标，更可能是两个价格中间夹中文
	hasHan := false
	for _, r := range expr {
		if unicode.Is(unicode.Han, r) {
			hasHan = true
			break
		}
	}
	if hasHan && !strings.ContainsAny(expr, `\^_=+-*/<>`) {
		return true
	}
	return false
}
