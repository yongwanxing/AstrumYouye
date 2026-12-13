package pipeline

import (
	"encoding/json"
	"fmt"
	"html"
	"regexp"
	"strconv"
	"strings"
)

var (
	cqAtRe      = regexp.MustCompile(`\[CQ:at,qq=(\d+|all)(?:,[^\]]*)?\]`)
	cqReplyRe   = regexp.MustCompile(`\[CQ:reply,[^\]]*\]`)
	cqImageRe   = regexp.MustCompile(`\[CQ:image,[^\]]*\]`)
	cqVideoRe   = regexp.MustCompile(`\[CQ:video,[^\]]*\]`)
	cqRecordRe  = regexp.MustCompile(`\[CQ:record,[^\]]*\]`)
	cqFileRe    = regexp.MustCompile(`\[CQ:file,[^\]]*\]`)
	cqFaceRe    = regexp.MustCompile(`\[CQ:face,[^\]]*\]`)
	cqMFaceRe   = regexp.MustCompile(`\[CQ:mface,[^\]]*\]`)
	cqForwardRe = regexp.MustCompile(`\[CQ:forward,[^\]]*\]`)
	cqJsonRe    = regexp.MustCompile(`\[CQ:json,[^\]]*\]`)
	injectTagRe = regexp.MustCompile(`(?i)<\s*/?\s*(?:message|background_reference|current_message|layout|system|anchor|skip)\b[^>]*>`)
	spoofAttrRe = regexp.MustCompile(`(?i)\bmaster\s*=\s*["']?1["']?`)
)

// SanitizeSpeaker 清洗发言人昵称中的 XML/换行注入字符，并在非主人 QQ 冒用主人昵称时强行打标。
func SanitizeSpeaker(name, masterName string, isMaster bool) (clean string, impersonated bool) {
	s := strings.NewReplacer("<", "＜", ">", "＞", `"`, "'", "\n", " ", "\r", " ").Replace(strings.TrimSpace(name))
	if s == "" {
		s = "路人"
	}
	if !isMaster && masterName != "" && strings.EqualFold(s, strings.TrimSpace(masterName)) {
		return s + "(冒充)", true
	}
	return s, false
}

// SanitizeUserText 清洗 OneBot CQ 码（杜绝出现“一串文件码”）并中和恶意 XML / master="1" 提示词注入。
func SanitizeUserText(raw string) string {
	return SanitizeUserTextWithResolver(raw, nil)
}

// SanitizeUserTextWithResolver 清洗 CQ 码并支持将 [CQ:at,qq=xxx] 翻译为真实群昵称（如 @Yuki / @幽夜），
// 同时避免给模型喂冷冰冰的数字 QQ 号。
func SanitizeUserTextWithResolver(raw string, resolveAt func(qq int64) string) string {
	return SanitizeUserTextWithSegments(raw, nil, resolveAt)
}

// SanitizeUserTextWithSegments 清洗 CQ 码并结合 OneBot v11 原始消息段数组（ev.Message）
// 精准还原 NapCat 自带的 QQ 系统表情名（raw.faceText）与商城大表情名（mface.summary），
// 缺失时回退内置 QQ 表情字典。
func SanitizeUserTextWithSegments(raw string, rawSegments json.RawMessage, resolveAt func(qq int64) string) string {
	hints := extractFaceHintsFromSegments(rawSegments)
	s := raw
	s = cqReplyRe.ReplaceAllString(s, "")
	s = cqAtRe.ReplaceAllStringFunc(s, func(match string) string {
		sub := cqAtRe.FindStringSubmatch(match)
		if len(sub) < 2 {
			return ""
		}
		if strings.EqualFold(sub[1], "all") {
			return "@全体成员 "
		}
		if resolveAt != nil {
			if qq, err := strconv.ParseInt(sub[1], 10, 64); err == nil && qq > 0 {
				if name := strings.TrimSpace(resolveAt(qq)); name != "" {
					cleanName := strings.NewReplacer("<", "＜", ">", "＞", `"`, "'", "\n", " ", "\r", " ").Replace(name)
					return "@" + cleanName + " "
				}
			}
		}
		return "@QQ:" + sub[1] + " "
	})
	s = cqImageRe.ReplaceAllString(s, "[图片]")
	s = cqVideoRe.ReplaceAllString(s, "[视频]")
	s = cqRecordRe.ReplaceAllString(s, "[语音]")
	s = cqFileRe.ReplaceAllString(s, "[文件]")
	faceIdx := 0
	s = cqFaceRe.ReplaceAllStringFunc(s, func(match string) string {
		var label string
		if faceIdx < len(hints.faceOrdered) && hints.faceOrdered[faceIdx] != "" {
			label = hints.faceOrdered[faceIdx]
		}
		faceIdx++
		if label != "" && label != "[QQ表情]" {
			return label
		}
		inner := strings.TrimSuffix(strings.TrimPrefix(match, "[CQ:face,"), "]")
		if m := cqParamSummaryRe.FindStringSubmatch(inner); len(m) >= 2 {
			if nm := cleanFaceLabel(m[1]); nm != "" {
				return "[QQ表情:" + nm + "]"
			}
		}
		if m := cqParamIDRe.FindStringSubmatch(inner); len(m) >= 2 {
			return ResolveQQFaceLabel(m[1], hints.byID)
		}
		return "[QQ表情]"
	})
	mfaceIdx := 0
	s = cqMFaceRe.ReplaceAllStringFunc(s, func(match string) string {
		var label string
		if mfaceIdx < len(hints.mfaceOrdered) && hints.mfaceOrdered[mfaceIdx] != "" {
			label = hints.mfaceOrdered[mfaceIdx]
		}
		mfaceIdx++
		if label != "" {
			return label
		}
		inner := strings.TrimSuffix(strings.TrimPrefix(match, "[CQ:mface,"), "]")
		if m := cqParamSummaryRe.FindStringSubmatch(inner); len(m) >= 2 {
			if nm := cleanFaceLabel(m[1]); nm != "" {
				return "[QQ商城表情:" + nm + "]"
			}
		}
		return "[QQ商城表情]"
	})
	s = cqForwardRe.ReplaceAllString(s, "[合并转发]")
	s = replaceCQJsonCards(s)

	// 解码 OneBot CQ 码转义的安全符号（绝不解码 &lt;/&gt; 防止绕过下方 XML 防注入）
	s = strings.NewReplacer("&#91;", "[", "&#93;", "]", "&#44;", ",", "&amp;", "&").Replace(s)

	// 防注入：中和伪造的 <message ... master="1"> / <background_reference> / <system> 标签
	s = injectTagRe.ReplaceAllStringFunc(s, func(m string) string {
		return strings.NewReplacer("<", "＜", ">", "＞").Replace(m)
	})
	s = spoofAttrRe.ReplaceAllString(s, "master_claim=blocked")
	return strings.TrimSpace(s)
}

// BuildSafeMessageXML 生成强身份校验的消息 XML：
// master="1" 严格仅由 OneBot 协议层 ev.UserID == cfg.Target.QQ 决定，其余一律显式标记 master="0"。
func BuildSafeMessageXML(speaker string, userID, msgID int64, isMaster bool, cleanText string) string {
	mVal := "0"
	if isMaster {
		mVal = "1"
	}
	return fmt.Sprintf(`<message speaker="%s" user_id="%d" master="%s" msg_id="%d">%s</message>`,
		speaker, userID, mVal, msgID, cleanText)
}

// ExtractSafeMessageBody 从 BuildSafeMessageXML 生成的 XML 中提取正文（用于同一人连发合并去重外壳）。
func ExtractSafeMessageBody(xmlMsg string) (string, bool) {
	if !strings.HasPrefix(xmlMsg, "<message ") || !strings.HasSuffix(xmlMsg, "</message>") {
		return xmlMsg, false
	}
	idx := strings.IndexByte(xmlMsg, '>')
	if idx < 0 || idx+1 >= len(xmlMsg)-len("</message>") {
		return "", true
	}
	return xmlMsg[idx+1 : len(xmlMsg)-len("</message>")], true
}

// replaceCQJsonCards 使用 JSON 花括号平衡扫描替换 [CQ:json,data={...}]，
// 避免卡片内含 `[QQ小程序]` 或数组 `[]` 时被普通正则 `[^\]]*` 提前截断。
func replaceCQJsonCards(s string) string {
	const prefix = "[CQ:json,"
	if !strings.Contains(s, prefix) {
		return s
	}
	var out strings.Builder
	i := 0
	for i < len(s) {
		pos := strings.Index(s[i:], prefix)
		if pos < 0 {
			out.WriteString(s[i:])
			break
		}
		start := i + pos
		out.WriteString(s[i:start])
		// 查找 data= 之后的 JSON 起点 '{'
		dataIdx := strings.Index(s[start:], "data=")
		end := -1
		if dataIdx >= 0 {
			braceStart := start + dataIdx + len("data=")
			for braceStart < len(s) && (s[braceStart] == ' ' || s[braceStart] == '\t') {
				braceStart++
			}
			if braceStart < len(s) && s[braceStart] == '{' {
				depth := 0
				inStr := false
				escaped := false
				for j := braceStart; j < len(s); j++ {
					ch := s[j]
					if inStr {
						if escaped {
							escaped = false
							continue
						}
						if ch == '\\' {
							escaped = true
						} else if ch == '"' {
							inStr = false
						}
						continue
					}
					switch ch {
					case '"':
						inStr = true
					case '{':
						depth++
					case '}':
						depth--
						if depth == 0 {
							// 紧随的闭合 ']'
							if k := strings.IndexByte(s[j+1:], ']'); k >= 0 {
								end = j + 1 + k + 1
							} else {
								end = j + 1
							}
						}
					}
					if end > 0 {
						break
					}
				}
			}
		}
		if end < 0 {
			if closeIdx := strings.IndexByte(s[start:], ']'); closeIdx >= 0 {
				end = start + closeIdx + 1
			} else {
				out.WriteString(s[start:])
				break
			}
		}
		seg := s[start:end]
		if card := SummarizeCQJsonCard(seg); card != "" {
			out.WriteString(card)
		} else {
			out.WriteString("[卡片消息]")
		}
		i = end
	}
	return out.String()
}

// SummarizeCQJsonCard 从 OneBot `[CQ:json,data=...]`（QQ 小程序/哔哩哔哩/网易云/小红书分享卡片）
// 提取可读标题、来源与真实跳转链接，让幽夜直接看到卡片背后的 URL 并可调用 parse_video_link 解析。
func SummarizeCQJsonCard(cq string) string {
	idx := strings.Index(cq, "data=")
	if idx < 0 {
		return ""
	}
	raw := cq[idx+len("data="):]
	raw = strings.TrimSuffix(raw, "]")
	raw = html.UnescapeString(strings.NewReplacer(
		"&#44;", ",",
		"&#91;", "[",
		"&#93;", "]",
		"&#38;", "&",
	).Replace(raw))
	return SummarizeQQCardJSON(raw)
}

// SummarizeQQCardJSON 解析 QQ 小程序/分享卡片的原始 JSON 字符串，返回 `[分享卡片·来源] 标题 链接：...`。
func SummarizeQQCardJSON(rawJSON string) string {
	rawJSON = strings.TrimSpace(rawJSON)
	if rawJSON == "" || !strings.HasPrefix(rawJSON, "{") {
		return ""
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(rawJSON), &root); err != nil {
		return ""
	}
	strVal := func(m map[string]any, keys ...string) string {
		for _, k := range keys {
			if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
		return ""
	}
	var source, title, link string
	prompt := strVal(root, "prompt")
	if meta, ok := root["meta"].(map[string]any); ok {
		for _, sectionKey := range []string{"detail_1", "news", "music", "video", "miniapp"} {
			sub, ok := meta[sectionKey].(map[string]any)
			if !ok {
				continue
			}
			if source == "" {
				source = strVal(sub, "title", "tag")
			}
			if title == "" {
				title = strVal(sub, "desc", "title")
			}
			if link == "" {
				link = strVal(sub, "qqdocurl", "jumpUrl", "url", "musicUrl", "shareUrl")
			}
		}
		if link == "" {
			link = findCardURLRecursive(meta, 0)
		}
	}
	if title == "" {
		title = prompt
	}
	if title == "" && link == "" {
		return ""
	}
	cleanStr := func(v string) string {
		return strings.NewReplacer("<", "＜", ">", "＞", "\n", " ", "\r", " ").Replace(strings.TrimSpace(v))
	}
	source = cleanStr(source)
	title = cleanStr(title)
	link = cleanStr(link)
	if source == title {
		source = ""
	}
	prefix := "[分享卡片]"
	if source != "" {
		prefix = fmt.Sprintf("[分享卡片·%s]", source)
	}
	var parts []string
	parts = append(parts, prefix)
	if title != "" {
		if r := []rune(title); len(r) > 80 {
			title = string(r[:80]) + "…"
		}
		parts = append(parts, title)
	}
	if link != "" {
		parts = append(parts, "链接："+link)
	}
	return strings.Join(parts, " ")
}

func findCardURLRecursive(v any, depth int) string {
	if depth > 6 {
		return ""
	}
	switch cur := v.(type) {
	case map[string]any:
		for _, k := range []string{"qqdocurl", "jumpUrl", "url", "link", "shareUrl", "targetUrl"} {
			if s, ok := cur[k].(string); ok && isShareCardTargetURL(s) {
				return strings.TrimSpace(s)
			}
		}
		for k, child := range cur {
			kl := strings.ToLower(k)
			if kl == "preview" || kl == "icon" || kl == "avatar" || kl == "pic" || kl == "cover" {
				continue
			}
			if found := findCardURLRecursive(child, depth+1); found != "" {
				return found
			}
		}
	case []any:
		for _, it := range cur {
			if found := findCardURLRecursive(it, depth+1); found != "" {
				return found
			}
		}
	}
	return ""
}

func isShareCardTargetURL(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	if !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://") {
		return false
	}
	for _, imgExt := range []string{".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".ico"} {
		if strings.HasSuffix(strings.Split(s, "?")[0], imgExt) {
			return false
		}
	}
	return true
}
