package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/gateway"
)

const (
	qzoneMsgListURL     = "https://user.qzone.qq.com/proxy/domain/taotao.qq.com/cgi-bin/emotion_cgi_msglist_v6"
	qzoneFriendFeedsURL = "https://user.qzone.qq.com/proxy/domain/ic2.qzone.qq.com/cgi-bin/feeds/feeds3_html_more"
	qzoneCommentURL     = "https://user.qzone.qq.com/proxy/domain/taotao.qzone.qq.com/cgi-bin/emotion_cgi_re_feeds"
	qzoneLikeURL        = "https://user.qzone.qq.com/proxy/domain/w.qzone.qq.com/cgi-bin/likes/internal_dolike_app"
)

// QZoneComment 表示说说下的一条评论。
type QZoneComment struct {
	TID     string
	Uin     string
	Name    string
	Content string
	TimeStr string
}

// QZoneMood 表示自己的一条说说及其评论列表。
type QZoneMood struct {
	TID         string
	Uin         string
	Content     string
	CreateTime  string
	CommentCnt  int
	Comments    []QZoneComment
}

// QZoneFriendFeed 表示一条好友空间动态。
type QZoneFriendFeed struct {
	Key       string
	AppID     string
	OpUin     string
	Nickname  string
	Remark    string
	FeedsTime string
	Content   string
	ImageURLs []string
}

type qzoneAuthInfo struct {
	Cookies string
	GTK     int
	Uin     string
	Skey    string
	PSkey   string
	At      time.Time
}

var (
	qzoneAuthMu    sync.Mutex
	qzoneAuthCache qzoneAuthInfo

	qzonePreloadRe = regexp.MustCompile(`(?s)_preloadCallback\((.*)\);?$`)
	qzoneHexEscRe  = regexp.MustCompile(`\\x([0-9a-fA-F]{2})`)
	qzoneFInfoRe   = regexp.MustCompile(`(?s)class="f-info[^"]*"[^>]*>(.*?)</div>`)
	qzoneHTMLTagRe = regexp.MustCompile(`<[^>]+>`)
	qzoneOrigImgRe = regexp.MustCompile(`data-originurl="([^"]*)"`)
	qzoneSrcImgRe  = regexp.MustCompile(`src="(https?://[^"]*(?:photo|pic)[^"]*)"`)
	qzoneHTMLBlock = regexp.MustCompile(`(?s)html:'(.*?)'(?:,|\s*\})`)
)

// QZoneGetAuth 通过 NapCat 获取 QQ 空间认证信息（内置 30 秒缓存、十进制 uin 防科学计数法、自动补齐 uin/p_uin Cookie）。
func QZoneGetAuth(ctx context.Context, gw *gateway.OneBotGateway, cfg *config.Config, forceRefresh bool) (qzoneAuthInfo, error) {
	if gw == nil {
		return qzoneAuthInfo{}, fmt.Errorf("onebot gateway unavailable")
	}
	qzoneAuthMu.Lock()
	if !forceRefresh && qzoneAuthCache.Cookies != "" && time.Since(qzoneAuthCache.At) < 30*time.Second {
		cached := qzoneAuthCache
		qzoneAuthMu.Unlock()
		return cached, nil
	}
	qzoneAuthMu.Unlock()

	cResp, err := gw.Call(ctx, "get_cookies", map[string]any{"domain": "user.qzone.qq.com"}, 10*time.Second)
	if err != nil || (cResp.Status != "ok" && cResp.Retcode != 0) {
		return qzoneAuthInfo{}, fmt.Errorf("get_cookies failed: %v", err)
	}
	cookies := strings.TrimSpace(fmt.Sprint(cResp.Data["cookies"]))
	kv := parseCookieKV(cookies)
	pSkey := kv["p_skey"]
	skey := kv["skey"]
	if pSkey == "" {
		return qzoneAuthInfo{}, fmt.Errorf("QQ 空间 Cookie 缺少 p_skey")
	}
	gtk := computeQZoneGTK(pSkey)

	lResp, err := gw.Call(ctx, "get_login_info", map[string]any{}, 10*time.Second)
	if err != nil || (lResp.Status != "ok" && lResp.Retcode != 0) {
		return qzoneAuthInfo{}, fmt.Errorf("get_login_info failed: %v", err)
	}
	uin := formatAnyIDString(lResp.Data["user_id"])
	if uin == "" && cfg != nil && cfg.Connection.QQ > 0 {
		uin = strconv.FormatInt(cfg.Connection.QQ, 10)
	}
	if uin == "" {
		return qzoneAuthInfo{}, fmt.Errorf("无法解析机器人 QQ 号")
	}
	cookies = ensureQZoneCookieUin(cookies, uin)

	auth := qzoneAuthInfo{
		Cookies: cookies,
		GTK:     gtk,
		Uin:     uin,
		Skey:    skey,
		PSkey:   pSkey,
		At:      time.Now(),
	}
	qzoneAuthMu.Lock()
	qzoneAuthCache = auth
	qzoneAuthMu.Unlock()
	return auth, nil
}

func getQZoneHTTP(ctx context.Context, baseURL string, params url.Values, cookies, referer string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"?"+params.Encode(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Cookie", cookies)
	req.Header.Set("User-Agent", qzoneUA)
	req.Header.Set("Referer", referer)
	resp, err := httpClientWithTimeout(15 * time.Second).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	return string(b), err
}

func parseQZoneJSONPExtended(raw string) map[string]any {
	s := strings.TrimSpace(raw)
	if m := qzonePreloadRe.FindStringSubmatch(s); len(m) >= 2 {
		var out map[string]any
		if json.Unmarshal([]byte(m[1]), &out) == nil {
			return out
		}
	}
	return parseQZoneJSONP(s)
}

// QZoneListMyMoods 获取自己最近的说说列表及每条说说下的评论。
func QZoneListMyMoods(ctx context.Context, gw *gateway.OneBotGateway, cfg *config.Config, num int) ([]QZoneMood, error) {
	if num <= 0 {
		num = 8
	}
	if num > 20 {
		num = 20
	}
	auth, err := QZoneGetAuth(ctx, gw, cfg, false)
	if err != nil {
		return nil, err
	}
	params := url.Values{
		"uin": {auth.Uin}, "ftype": {"0"}, "sort": {"0"}, "pos": {"0"},
		"num": {strconv.Itoa(num)}, "replynum": {"20"}, "g_tk": {strconv.Itoa(auth.GTK)},
		"code_version": {"1"}, "format": {"jsonp"}, "need_private_comment": {"1"},
		"callback": {"_preloadCallback"},
	}
	raw, err := getQZoneHTTP(ctx, qzoneMsgListURL, params, auth.Cookies, "https://user.qzone.qq.com/"+auth.Uin)
	if err != nil {
		return nil, err
	}
	data := parseQZoneJSONPExtended(raw)
	if data == nil {
		return nil, fmt.Errorf("解析说说列表失败")
	}
	if code, ok := data["code"].(float64); ok && int(code) != 0 {
		return nil, fmt.Errorf("获取说说失败: %v", data["message"])
	}
	rawList, _ := data["msglist"].([]any)
	out := make([]QZoneMood, 0, len(rawList))
	for _, it := range rawList {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		mood := QZoneMood{
			TID:        strings.TrimSpace(fmt.Sprint(m["tid"])),
			Uin:        formatAnyIDString(m["uin"]),
			Content:    strings.TrimSpace(fmt.Sprint(m["content"])),
			CreateTime: strings.TrimSpace(fmt.Sprint(m["createTime"])),
		}
		if mood.Uin == "" {
			mood.Uin = auth.Uin
		}
		if mood.Content == "<nil>" {
			mood.Content = ""
		}
		if mood.CreateTime == "<nil>" {
			mood.CreateTime = ""
		}
		if c, ok := m["cmtnum"].(float64); ok {
			mood.CommentCnt = int(c)
		}
		if cmts, ok := m["commentlist"].([]any); ok {
			for _, ci := range cmts {
				cm, ok := ci.(map[string]any)
				if !ok {
					continue
				}
				c := QZoneComment{
					TID:     formatAnyIDString(cm["tid"]),
					Uin:     formatAnyIDString(cm["uin"]),
					Name:    strings.TrimSpace(fmt.Sprint(cm["name"])),
					Content: strings.TrimSpace(fmt.Sprint(cm["content"])),
					TimeStr: strings.TrimSpace(fmt.Sprint(cm["createTime2"])),
				}
				if c.Name == "<nil>" {
					c.Name = ""
				}
				if c.Content == "<nil>" {
					c.Content = ""
				}
				if c.TimeStr == "<nil>" {
					c.TimeStr = ""
				}
				if c.TID != "" || c.Content != "" {
					mood.Comments = append(mood.Comments, c)
				}
			}
		}
		if mood.TID != "" && mood.TID != "<nil>" {
			out = append(out, mood)
		}
	}
	return out, nil
}

// ParseQZoneFriendFeedsRaw 解析 QZone feeds3_html_more 返回的非标准 JS 对象流。
func ParseQZoneFriendFeedsRaw(raw string) []QZoneFriendFeed {
	chunks := strings.Split(raw, "{ver:")
	if len(chunks) <= 1 {
		return nil
	}
	getField := func(block, field string) string {
		reStr := regexp.MustCompile(field + `:\s*'([^']*)'`)
		if m := reStr.FindStringSubmatch(block); len(m) >= 2 {
			return m[1]
		}
		reNum := regexp.MustCompile(field + `:\s*(\d+)`)
		if m := reNum.FindStringSubmatch(block); len(m) >= 2 {
			return m[1]
		}
		return ""
	}
	var out []QZoneFriendFeed
	for _, block := range chunks[1:] {
		appid := getField(block, "appid")
		if appid == "6600" { // 广告/推广过滤
			continue
		}
		content := ""
		var imgs []string
		if hm := qzoneHTMLBlock.FindStringSubmatch(block); len(hm) >= 2 {
			h := hm[1]
			h = qzoneHexEscRe.ReplaceAllStringFunc(h, func(m string) string {
				if v, err := strconv.ParseUint(m[2:], 16, 8); err == nil {
					return string([]byte{byte(v)})
				}
				return m
			})
			h = strings.ReplaceAll(h, `\"`, `"`)
			h = strings.ReplaceAll(h, `\/`, `/`)

			infos := qzoneFInfoRe.FindAllStringSubmatch(h, -1)
			var texts []string
			for _, im := range infos {
				if len(im) >= 2 {
					clean := strings.TrimSpace(html.UnescapeString(qzoneHTMLTagRe.ReplaceAllString(im[1], "")))
					if clean != "" {
						texts = append(texts, clean)
					}
				}
			}
			content = strings.Join(texts, "\n")

			for _, im := range qzoneOrigImgRe.FindAllStringSubmatch(h, -1) {
				if len(im) >= 2 && !strings.Contains(im[1], "qlogo") && len(im[1]) > 30 {
					imgs = append(imgs, im[1])
				}
			}
			if len(imgs) == 0 {
				for _, im := range qzoneSrcImgRe.FindAllStringSubmatch(h, -1) {
					if len(im) >= 2 && !strings.Contains(im[1], "qlogo") && len(im[1]) > 30 {
						imgs = append(imgs, im[1])
					}
				}
			}
		}
		feed := QZoneFriendFeed{
			Key:       strings.TrimSpace(getField(block, "key")),
			AppID:     appid,
			OpUin:     strings.TrimSpace(getField(block, "opuin")),
			Nickname:  strings.TrimSpace(html.UnescapeString(getField(block, "nickname"))),
			Remark:    strings.TrimSpace(html.UnescapeString(getField(block, "remark"))),
			FeedsTime: strings.TrimSpace(getField(block, "feedstime")),
			Content:   content,
			ImageURLs: imgs,
		}
		if feed.OpUin != "" && (feed.Key != "" || feed.Content != "") {
			out = append(out, feed)
		}
	}
	return out
}

// QZoneListFriendFeeds 获取好友最新空间动态列表。
func QZoneListFriendFeeds(ctx context.Context, gw *gateway.OneBotGateway, cfg *config.Config, count int) ([]QZoneFriendFeed, error) {
	if count <= 0 {
		count = 10
	}
	if count > 20 {
		count = 20
	}
	auth, err := QZoneGetAuth(ctx, gw, cfg, false)
	if err != nil {
		return nil, err
	}
	params := url.Values{
		"uin": {auth.Uin}, "scope": {"0"}, "view": {"1"}, "filter": {"all"},
		"flag": {"1"}, "applist": {"all"}, "pagenum": {"1"}, "count": {strconv.Itoa(count)},
		"format": {"json"}, "g_tk": {strconv.Itoa(auth.GTK)}, "useutf8": {"1"}, "outputhtmlfeed": {"1"},
	}
	raw, err := getQZoneHTTP(ctx, qzoneFriendFeedsURL, params, auth.Cookies, "https://user.qzone.qq.com/"+auth.Uin)
	if err != nil {
		return nil, err
	}
	return ParseQZoneFriendFeedsRaw(raw), nil
}

// QZoneLikeMood 给指定 QQ 空间动态点赞。
func QZoneLikeMood(ctx context.Context, gw *gateway.OneBotGateway, cfg *config.Config, moodUin, moodKey string) error {
	auth, err := QZoneGetAuth(ctx, gw, cfg, false)
	if err != nil {
		return err
	}
	moodUin = strings.TrimSpace(moodUin)
	moodKey = strings.TrimSpace(moodKey)
	if moodUin == "" || moodKey == "" {
		return fmt.Errorf("缺少目标 QQ 号或动态 key")
	}
	uniKey := fmt.Sprintf("http://user.qzone.qq.com/%s/mood/%s", moodUin, moodKey)
	form := url.Values{
		"qzreferrer": {"https://user.qzone.qq.com/" + moodUin},
		"opuin":      {auth.Uin},
		"unikey":     {uniKey},
		"curkey":     {uniKey},
		"appid":      {"311"},
		"from":       {"1"},
		"typeid":     {"0"},
		"abstime":    {strconv.FormatInt(time.Now().Unix(), 10)},
		"fid":        {""},
		"active":     {"0"},
		"format":     {"json"},
		"fupdate":    {"1"},
	}
	raw, err := postQZoneForm(ctx, fmt.Sprintf("%s?g_tk=%d", qzoneLikeURL, auth.GTK), form, auth.Cookies, "https://user.qzone.qq.com/"+auth.Uin)
	if err != nil {
		return err
	}
	res := parseQZoneJSONPExtended(raw)
	if res == nil {
		return fmt.Errorf("点赞响应解析失败")
	}
	if code, ok := res["code"].(float64); ok && int(code) == 0 {
		return nil
	}
	return fmt.Errorf("点赞失败: %v", res["message"])
}

// QZoneCommentMood 对指定说说发表评论（或回复自己/好友说说下的评论）。
func QZoneCommentMood(ctx context.Context, gw *gateway.OneBotGateway, cfg *config.Config, moodUin, moodTid, content string) error {
	auth, err := QZoneGetAuth(ctx, gw, cfg, false)
	if err != nil {
		return err
	}
	moodUin = strings.TrimSpace(moodUin)
	moodTid = strings.TrimSpace(moodTid)
	content = strings.TrimSpace(content)
	if moodUin == "" || moodTid == "" || content == "" {
		return fmt.Errorf("缺少目标 QQ、说说 tid 或评论内容")
	}
	form := url.Values{
		"topicId":    {fmt.Sprintf("%s_%s__1", moodUin, moodTid)},
		"feedsType":  {"100"},
		"inCharset":  {"utf-8"},
		"outCharset": {"utf-8"},
		"plat":       {"qzone"},
		"source":     {"ic"},
		"hostUin":    {moodUin},
		"isSignIn":   {""},
		"platformid": {"52"},
		"uin":        {auth.Uin},
		"format":     {"fs"},
		"ref":        {"feeds"},
		"content":    {content},
		"richval":    {""},
		"richtype":   {""},
		"private":    {"0"},
		"paramstr":   {"1"},
		"qzreferrer": {"https://user.qzone.qq.com/" + moodUin},
	}
	raw, err := postQZoneForm(ctx, fmt.Sprintf("%s?&g_tk=%d", qzoneCommentURL, auth.GTK), form, auth.Cookies, "https://user.qzone.qq.com/"+auth.Uin)
	if err != nil {
		return err
	}
	res := parseQZoneJSONPExtended(raw)
	if res == nil {
		return fmt.Errorf("评论响应解析失败")
	}
	if code, ok := res["code"].(float64); ok && int(code) == 0 {
		return nil
	}
	if ret, ok := res["ret"].(float64); ok && int(ret) == 0 {
		return nil
	}
	msg := res["msg"]
	if msg == nil || fmt.Sprint(msg) == "" {
		msg = res["message"]
	}
	return fmt.Errorf("评论失败: %v", msg)
}

func registerQZoneSocialTools(reg *Registry, deps ActionDeps) {
	reg.Register(Spec{
		Name:        "qzone",
		Description: "QQ 空间统一互动工具：action=read_feeds 查看好友/自己说说，action=like 给说说点赞，action=comment 评论/回复说说，action=publish 发布纯文本或带图说说（image_paths 支持 [img:XXX]）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type":        "string",
					"enum":        []string{"read_feeds", "like", "comment", "publish"},
					"description": "操作类型：read_feeds(看动态)、like(点赞)、comment(评论/回复)、publish(发说说)",
				},
				"target":      map[string]any{"type": "string", "enum": []string{"friends", "mine"}, "description": "action=read_feeds 时使用：friends=好友动态（默认），mine=自己说说和评论"},
				"limit":       map[string]any{"type": "integer", "description": "action=read_feeds 查看条数，默认 8，上限 15"},
				"target_uin":  map[string]any{"type": "string", "description": "action=like/comment 时必填：动态作者 QQ 号（主人可填「主人」）"},
				"mood_id":     map[string]any{"type": "string", "description": "action=like/comment 可选：动态 key/tid；留空则自动找最新一条"},
				"content":     map[string]any{"type": "string", "description": "action=comment/publish 时必填：评论或说说正文"},
				"visible":     map[string]any{"type": "integer", "description": "action=publish 可选：1=公开（默认），4=仅自己可见"},
				"image_paths": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "action=publish 可选：附图路径或 [img:XXX] 索引列表"},
			},
			"required": []string{"action"},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			var args struct {
				Action     string   `json:"action"`
				Target     string   `json:"target"`
				Limit      int      `json:"limit"`
				TargetUin  any      `json:"target_uin"`
				MoodID     string   `json:"mood_id"`
				MoodKey    string   `json:"mood_key"`
				MoodTid    string   `json:"mood_tid"`
				Content    string   `json:"content"`
				Visible    int      `json:"visible"`
				ImagePaths []string `json:"image_paths"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			act := strings.ToLower(strings.TrimSpace(args.Action))

			resolveUin := func() string {
				uin := formatAnyIDString(args.TargetUin)
				if (uin == "主人" || uin == "哥哥") && deps.Config != nil && deps.Config.GetMasterQQ() > 0 {
					uin = strconv.FormatInt(deps.Config.GetMasterQQ(), 10)
				}
				return uin
			}
			resolveMoodID := func() string {
				for _, cand := range []string{args.MoodID, args.MoodKey, args.MoodTid} {
					if s := strings.TrimSpace(cand); s != "" {
						return s
					}
				}
				return ""
			}

			switch act {
			case "read_feeds":
				if deps.NoNapCat || deps.Gateway == nil || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
					return ToolResult{Success: true, Content: "（沙盒模式无法读取真实 QQ 空间动态）"}
				}
				limit := args.Limit
				if limit <= 0 {
					limit = 8
				}
				if limit > 15 {
					limit = 15
				}
				if strings.EqualFold(strings.TrimSpace(args.Target), "mine") {
					moods, err := QZoneListMyMoods(ctx, deps.Gateway, deps.Config, limit)
					if err != nil {
						return ToolResult{Success: false, Error: err.Error(), Content: "读取自己空间说说失败：" + err.Error()}
					}
					if len(moods) == 0 {
						return ToolResult{Success: true, Content: "空间里暂时没有说说记录哦。"}
					}
					var sb strings.Builder
					sb.WriteString(fmt.Sprintf("幽夜最近的 %d 条空间说说：\n", len(moods)))
					for i, m := range moods {
						body := m.Content
						if r := []rune(body); len(r) > 90 {
							body = string(r[:90]) + "…"
						}
						sb.WriteString(fmt.Sprintf("%d. [%s] tid=%s uin=%s | %s (评论:%d)\n", i+1, m.CreateTime, m.TID, m.Uin, body, m.CommentCnt))
						for _, c := range m.Comments {
							sb.WriteString(fmt.Sprintf("   └ %s(%s): %s\n", c.Name, c.Uin, c.Content))
						}
					}
					return ToolResult{Success: true, Content: strings.TrimSpace(sb.String())}
				}
				feeds, err := QZoneListFriendFeeds(ctx, deps.Gateway, deps.Config, limit)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "读取好友空间动态失败：" + err.Error()}
				}
				if len(feeds) == 0 {
					return ToolResult{Success: true, Content: "空间好友动态暂时是空的。"}
				}
				var sb strings.Builder
				sb.WriteString(fmt.Sprintf("最近 %d 条好友空间动态：\n", len(feeds)))
				for i, f := range feeds {
					name := f.Remark
					if name == "" {
						name = f.Nickname
					}
					body := f.Content
					if r := []rune(body); len(r) > 100 {
						body = string(r[:100]) + "…"
					}
					if body == "" && len(f.ImageURLs) > 0 {
						body = fmt.Sprintf("[发了 %d 张图]", len(f.ImageURLs))
					}
					sb.WriteString(fmt.Sprintf("%d. %s(QQ:%s) [%s] key=%s | %s\n", i+1, name, f.OpUin, f.FeedsTime, f.Key, body))
				}
				return ToolResult{Success: true, Content: strings.TrimSpace(sb.String())}

			case "like":
				if deps.NoNapCat || deps.Gateway == nil || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
					return ToolResult{Success: true, Content: "（沙盒模式模拟空间点赞成功）"}
				}
				uin := resolveUin()
				key := resolveMoodID()
				if uin == "" {
					return ToolResult{Success: false, Error: "missing_uin", Content: "请提供要空间点赞的目标 QQ 号"}
				}
				if key == "" {
					feeds, err := QZoneListFriendFeeds(ctx, deps.Gateway, deps.Config, 20)
					if err == nil {
						for _, f := range feeds {
							if f.OpUin == uin && f.Key != "" {
								key = f.Key
								break
							}
						}
					}
					if key == "" {
						return ToolResult{Success: false, Error: "mood_not_found", Content: fmt.Sprintf("在最近空间动态里没找到 QQ:%s 的说说，可以先用 qzone(action=\"read_feeds\") 看看。", uin)}
					}
				}
				if err := QZoneLikeMood(ctx, deps.Gateway, deps.Config, uin, key); err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "空间点赞失败：" + err.Error()}
				}
				return ToolResult{Success: true, Content: fmt.Sprintf("已经去 QQ 空间给 %s 的说说点好赞啦！", uin)}

			case "comment":
				if deps.NoNapCat || deps.Gateway == nil || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
					return ToolResult{Success: true, Content: "（沙盒模式模拟空间评论成功）"}
				}
				uin := resolveUin()
				tid := resolveMoodID()
				content := strings.TrimSpace(args.Content)
				if uin == "" || content == "" {
					return ToolResult{Success: false, Error: "missing_args", Content: "缺少目标 QQ 号或评论内容"}
				}
				if tid == "" {
					if deps.Config != nil && uin == strconv.FormatInt(deps.Config.Connection.QQ, 10) {
						if moods, err := QZoneListMyMoods(ctx, deps.Gateway, deps.Config, 1); err == nil && len(moods) > 0 {
							tid = moods[0].TID
						}
					} else if feeds, err := QZoneListFriendFeeds(ctx, deps.Gateway, deps.Config, 20); err == nil {
						for _, f := range feeds {
							if f.OpUin == uin && f.Key != "" {
								tid = f.Key
								break
							}
						}
					}
					if tid == "" {
						return ToolResult{Success: false, Error: "mood_not_found", Content: "没找到对应的说说 tid，请先用 qzone(action=\"read_feeds\") 获取。"}
					}
				}
				if err := QZoneCommentMood(ctx, deps.Gateway, deps.Config, uin, tid, content); err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "空间评论失败：" + err.Error()}
				}
				return ToolResult{Success: true, Content: fmt.Sprintf("已经在 QQ 空间给 %s 的说说留言啦：%s", uin, content)}

			case "publish":
				if deps.NoNapCat || deps.Gateway == nil || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
					return ToolResult{Success: false, Error: "sandbox_mode", Content: "纯沙盒模式已禁止发布真实 QQ 空间说说。"}
				}
				content := strings.TrimSpace(args.Content)
				if content == "" {
					return ToolResult{Success: false, Error: "missing_content", Content: "缺少说说内容"}
				}
				vis := args.Visible
				if vis != 1 && vis != 4 {
					vis = 1
				}
				var safePaths []string
				for _, rawP := range args.ImagePaths {
					cand := strings.TrimSpace(rawP)
					if deps.ImageStore != nil {
						if r := deps.ImageStore.Resolve(tc.ChatID, cand); r != "" {
							cand = r
						}
					}
					safePath, err := resolveSafeProjectFile(deps.ProjectRoot, cand)
					if err != nil {
						return ToolResult{Success: false, Error: "invalid_image", Content: "附图路径无效：" + err.Error()}
					}
					safePaths = append(safePaths, safePath)
				}
				if err := QZonePublishMood(ctx, deps.Gateway, deps.Config, content, vis, safePaths); err != nil {
					return ToolResult{Success: false, Error: "publish_failed", Content: err.Error()}
				}
				suffix := ""
				if len(safePaths) > 0 {
					suffix = fmt.Sprintf("（带 %d 张图）", len(safePaths))
				}
				return ToolResult{Success: true, Content: fmt.Sprintf("QQ 空间说说发布成功%s：%s", suffix, content)}

			default:
				return ToolResult{Success: false, Error: "invalid_action", Content: "不支持的空间操作：" + act + "（可选 read_feeds / like / comment / publish）"}
			}
		},
	})
}
