package pipeline

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	cqAtRe      = regexp.MustCompile(`\[CQ:at,qq=(\d+)[^\]]*\]`)
	cqReplyRe   = regexp.MustCompile(`\[CQ:reply,[^\]]*\]`)
	cqImageRe   = regexp.MustCompile(`\[CQ:image,[^\]]*\]`)
	cqVideoRe   = regexp.MustCompile(`\[CQ:video,[^\]]*\]`)
	cqRecordRe  = regexp.MustCompile(`\[CQ:record,[^\]]*\]`)
	cqFileRe    = regexp.MustCompile(`\[CQ:file,[^\]]*\]`)
	cqFaceRe    = regexp.MustCompile(`\[CQ:face,[^\]]*\]`)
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
	s := raw
	s = cqReplyRe.ReplaceAllString(s, "")
	s = cqAtRe.ReplaceAllString(s, "@QQ:$1 ")
	s = cqImageRe.ReplaceAllString(s, "[图片]")
	s = cqVideoRe.ReplaceAllString(s, "[视频]")
	s = cqRecordRe.ReplaceAllString(s, "[语音]")
	s = cqFileRe.ReplaceAllString(s, "[文件]")
	s = cqFaceRe.ReplaceAllString(s, "[QQ表情]")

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
