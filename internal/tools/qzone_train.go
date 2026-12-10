package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/gateway"
)

const (
	qzonePublishURL = "https://user.qzone.qq.com/proxy/domain/taotao.qzone.qq.com/cgi-bin/emotion_cgi_publish_v6"
	qzoneUploadURL  = "https://up.qzone.qq.com/cgi-bin/upload/cgi_upload_image"
	qzoneUA         = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"
	trainAPIURL     = "https://api-v2.yuafeng.cn/API/12306_piaojia.php"
)

var (
	qzoneCallbackRe = []*regexp.Regexp{
		regexp.MustCompile(`(?s)frameElement\.callback\((.*)\)`),
		regexp.MustCompile(`(?s)_Callback\((.*)\)`),
		regexp.MustCompile(`(?s)callback\((.*)\)`),
		regexp.MustCompile(`(?s)\{.*\}`),
	}
	qzoneBoRe = regexp.MustCompile(`&bo=([^&]+)`)
)

// parseAnyInt64 安全解析 JSON any 中的整数（防止 10 位 QQ 号/歌曲 ID 经 float64 被 fmt.Sprint 格式化为 3.828e+09 科学计数法！）。
func parseAnyInt64(v any) (int64, error) {
	switch x := v.(type) {
	case nil:
		return 0, fmt.Errorf("nil value")
	case int64:
		return x, nil
	case int:
		return int64(x), nil
	case uint64:
		return int64(x), nil
	case float64:
		if x <= 0 {
			return 0, fmt.Errorf("non-positive number: %v", x)
		}
		return int64(x), nil
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, nil
		}
		f, err := x.Float64()
		if err != nil {
			return 0, err
		}
		return int64(f), nil
	case string:
		s := strings.TrimSpace(x)
		if s == "" || s == "<nil>" {
			return 0, fmt.Errorf("empty string")
		}
		return strconv.ParseInt(s, 10, 64)
	default:
		return strconv.ParseInt(strings.TrimSpace(fmt.Sprint(x)), 10, 64)
	}
}

func formatAnyIDString(v any) string {
	if n, err := parseAnyInt64(v); err == nil && n > 0 {
		return strconv.FormatInt(n, 10)
	}
	s := strings.TrimSpace(fmt.Sprint(v))
	if s == "<nil>" {
		return ""
	}
	return s
}

func ensureQZoneCookieUin(cookies, uin string) string {
	c := strings.TrimSpace(cookies)
	if uin == "" {
		return c
	}
	kv := parseCookieKV(c)
	var extra []string
	if kv["uin"] == "" {
		extra = append(extra, "uin=o"+uin)
	}
	if kv["p_uin"] == "" {
		extra = append(extra, "p_uin=o"+uin)
	}
	if len(extra) == 0 {
		return c
	}
	if c != "" && !strings.HasSuffix(c, ";") {
		c += "; "
	}
	return c + strings.Join(extra, "; ")
}

// QZonePublishMood 封装纯 Go QQ 空间发说说（供 publish_qzone_mood 工具与后台自主发动态共用）。
func QZonePublishMood(ctx context.Context, gw *gateway.OneBotGateway, cfg *config.Config, content string, visible int, safeImagePaths []string) error {
	content = strings.TrimSpace(content)
	if content == "" {
		return fmt.Errorf("缺少说说内容")
	}
	if gw == nil {
		return fmt.Errorf("网关未就绪")
	}
	if visible != 1 && visible != 4 {
		visible = 1
	}

	cResp, err := gw.Call(ctx, "get_cookies", map[string]any{"domain": "user.qzone.qq.com"}, 10*time.Second)
	if err != nil || (cResp.Status != "ok" && cResp.Retcode != 0) {
		return fmt.Errorf("获取 QQ 空间 Cookie 失败：%v", err)
	}
	cookies := strings.TrimSpace(fmt.Sprint(cResp.Data["cookies"]))
	kv := parseCookieKV(cookies)
	pSkey := kv["p_skey"]
	skey := kv["skey"]
	if pSkey == "" {
		return fmt.Errorf("QQ 空间 Cookie 缺少 p_skey")
	}
	gtk := computeQZoneGTK(pSkey)

	lResp, err := gw.Call(ctx, "get_login_info", map[string]any{}, 10*time.Second)
	if err != nil || (lResp.Status != "ok" && lResp.Retcode != 0) {
		return fmt.Errorf("获取机器人登录 QQ 失败")
	}
	uin := formatAnyIDString(lResp.Data["user_id"])
	if uin == "" && cfg != nil && cfg.Connection.QQ > 0 {
		uin = strconv.FormatInt(cfg.Connection.QQ, 10)
	}
	if uin == "" {
		return fmt.Errorf("无法解析机器人登录 QQ 号")
	}
	cookies = ensureQZoneCookieUin(cookies, uin)
	referer := "https://user.qzone.qq.com/" + uin

	var llocs, bos []string
	for _, safePath := range safeImagePaths {
		lloc, bo, err := uploadQZoneImage(ctx, safePath, cookies, gtk, uin, skey, pSkey)
		if err != nil {
			return fmt.Errorf("上传说说配图失败：%w", err)
		}
		llocs = append(llocs, lloc)
		if bo != "" {
			bos = append(bos, bo)
		}
	}

	form := url.Values{
		"syn_tweet_verson": {"1"}, "paramstr": {"1"}, "pic_template": {""},
		"richtype": {""}, "richval": {""}, "special_url": {""}, "subrichtype": {""},
		"pic_bo": {""}, "who": {"1"}, "con": {content},
		"feedversion": {"1"}, "ver": {"1"}, "ugc_right": {strconv.Itoa(visible)},
		"to_sign": {"0"}, "hostuin": {uin}, "code_version": {"1"},
		"format": {"fs"}, "qzreferrer": {referer},
	}
	if len(llocs) > 0 {
		parts := []string{""}
		for _, ll := range llocs {
			parts = append(parts, ll, ll, ll)
		}
		parts = append(parts, "", "0", "0", "", "0", "0")
		form.Set("richtype", "1")
		form.Set("subrichtype", "1")
		form.Set("richval", strings.Join(parts, ","))
		if len(bos) > 0 {
			form.Set("pic_bo", strings.Join(bos, "\t"))
		}
	}

	raw, err := postQZoneForm(ctx, fmt.Sprintf("%s?g_tk=%d", qzonePublishURL, gtk), form, cookies, referer)
	if err != nil {
		return fmt.Errorf("发布说说网络请求失败：%w", err)
	}
	res := parseQZoneJSONP(raw)
	if res == nil {
		return fmt.Errorf("QQ 空间返回解析失败")
	}
	if codeVal, ok := res["code"].(float64); ok && int(codeVal) == 0 {
		return nil
	}
	return fmt.Errorf("说说发布失败：%v", res["message"])
}

// RegisterQZoneAndLifeTools 注册 QQ 空间发说说（支持纯文本+带图）、12306 火车票余票查询、手动群打卡与手动点赞工具。
func RegisterQZoneAndLifeTools(reg *Registry, deps ActionDeps) {
	// 1. publish_qzone_mood（1:1 复刻 modules/qzone/publisher.py）
	reg.Register(Spec{
		Name:        "publish_qzone_mood",
		Description: "发布 QQ 空间说说，支持纯文本与带图说说（image_paths 支持 [img:XXX] 索引或白名单本地路径）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"content":     map[string]any{"type": "string", "description": "说说正文"},
				"visible":     map[string]any{"type": "integer", "description": "1=公开（默认），4=仅自己可见"},
				"image_paths": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "可选：附图路径或 [img:XXX] 索引列表"},
			},
			"required": []string{"content"},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			if deps.NoNapCat || deps.Gateway == nil || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
				return ToolResult{Success: false, Error: "sandbox_mode", Content: "纯沙盒模式已禁止发布真实 QQ 空间说说。"}
			}
			var args struct {
				Content    string   `json:"content"`
				Visible    int      `json:"visible"`
				ImagePaths []string `json:"image_paths"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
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
		},
	})

	// 2. query_train_tickets（1:1 复刻 tools_train.py 12306 余票与票价查询）
	reg.Register(Spec{
		Name:        "query_train_tickets",
		Description: "查询 12306 两站之间的火车票车次、发到时刻、余票与票价。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"from_station": map[string]any{"type": "string", "description": "出发站，如 吉林、北京"},
				"to_station":   map[string]any{"type": "string", "description": "到达站，如 张掖、长春"},
				"date":         map[string]any{"type": "string", "description": "可选：乘车日期 YYYY-MM-DD，默认今天"},
			},
			"required": []string{"from_station", "to_station"},
		},
		Handler: func(ctx context.Context, _ ToolContext, rawArgs string) ToolResult {
			var args struct {
				From string `json:"from_station"`
				To   string `json:"to_station"`
				Date string `json:"date"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			from := strings.TrimSpace(args.From)
			to := strings.TrimSpace(args.To)
			if from == "" || to == "" {
				return ToolResult{Success: false, Error: "missing_station", Content: "需要出发站和到达站名称"}
			}
			rideDate := normalizeTrainDate(args.Date)
			if rideDate == "" {
				return ToolResult{Success: false, Error: "invalid_date", Content: "日期格式应为 YYYY-MM-DD"}
			}
			vals := url.Values{"from": {from}, "to": {to}, "date": {rideDate}}
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, trainAPIURL+"?"+vals.Encode(), nil)
			resp, err := httpClientWithTimeout(12 * time.Second).Do(req)
			if err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "车票接口暂不可用：" + err.Error()}
			}
			defer resp.Body.Close()
			var data map[string]any
			if err := json.NewDecoder(io.LimitReader(resp.Body, 512*1024)).Decode(&data); err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "车票返回解析失败"}
			}
			if code, _ := data["code"].(float64); int(code) != 200 {
				return ToolResult{Success: false, Error: "train_api_error", Content: fmt.Sprintf("车票接口返回错误：%v", data["message"])}
			}
			payload, _ := data["data"].(map[string]any)
			trains, _ := payload["trainList"].([]any)
			lines := []string{fmt.Sprintf("%s -> %s (%s)", from, to, rideDate)}
			if len(trains) == 0 {
				return ToolResult{Success: true, Content: lines[0] + "\n未查到可用车次，请确认站名或换个日期。"}
			}
			seatLabels := [][2]string{
				{"secondClass", "二等"}, {"firstClass", "一等"}, {"business", "商务"},
				{"hardSleeper", "硬卧"}, {"softSleeper", "软卧"}, {"hardSeat", "硬座"}, {"noSeat", "无座"},
			}
			for i, rawT := range trains {
				if i >= 8 {
					break
				}
				tm, ok := rawT.(map[string]any)
				if !ok {
					continue
				}
				tkt, _ := tm["ticket"].(map[string]any)
				prc, _ := tm["price"].(map[string]any)
				var seats []string
				for _, sl := range seatLabels {
					left := strings.TrimSpace(fmt.Sprint(tkt[sl[0]]))
					if left == "" || left == "<nil>" || left == "--" || left == "-" {
						continue
					}
					p := strings.TrimSpace(fmt.Sprint(prc[sl[0]]))
					if p != "" && p != "<nil>" && p != "--" {
						seats = append(seats, fmt.Sprintf("%s%s(%s)", sl[1], left, p))
					} else {
						seats = append(seats, fmt.Sprintf("%s%s", sl[1], left))
					}
					if len(seats) >= 3 {
						break
					}
				}
				lines = append(lines, fmt.Sprintf("%v %v-%v | %s", tm["trainNo"], tm["departTime"], tm["arriveTime"], strings.Join(seats, " ")))
			}
			return ToolResult{Success: true, Content: strings.Join(lines, "\n")}
		},
	})

	// 3. group_sign & send_like（按需群打卡与点赞，均受防火墙保护）
	reg.Register(Spec{
		Name:        "group_sign",
		Description: "在当前授权 QQ 群执行群打卡。",
		Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
		Handler: func(ctx context.Context, tc ToolContext, _ string) ToolResult {
			if deps.NoNapCat || deps.Gateway == nil || tc.Mode != "group" {
				return ToolResult{Success: false, Error: "not_group", Content: "只有在真实群聊中才能群打卡哦。"}
			}
			if deps.Gateway.AllowSend != nil && !deps.Gateway.AllowSend(tc.ChatID, "group") {
				return ToolResult{Success: false, Error: "firewall", Content: "当前群未在出站授权范围内"}
			}
			gid, _ := strconv.ParseInt(tc.ChatID, 10, 64)
			if _, err := deps.Gateway.Call(ctx, "set_group_sign", map[string]any{"group_id": gid}, 10*time.Second); err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "群打卡失败：" + err.Error()}
			}
			return ToolResult{Success: true, Content: "群打卡完成啦！"}
		},
	})

	reg.Register(Spec{
		Name:        "send_like",
		Description: "给指定 QQ 号点名片赞（每次 1~10 下，最多 50 下）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"user_id": map[string]any{"type": "string", "description": "目标 QQ 号"},
				"times":   map[string]any{"type": "integer", "description": "点赞次数（1-50，默认 10）"},
			},
			"required": []string{"user_id"},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			if deps.NoNapCat || deps.Gateway == nil || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
				return ToolResult{Success: true, Content: "（沙盒模式模拟点赞完成）"}
			}
			var args struct {
				UserID any `json:"user_id"`
				Times  int `json:"times"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			uid, err := parseAnyInt64(args.UserID)
			if err != nil || uid <= 0 {
				return ToolResult{Success: false, Error: "invalid_user", Content: "无效 QQ 号"}
			}
			times := args.Times
			if times <= 0 {
				times = 10
			}
			if times > 50 {
				times = 50
			}
			if _, err := deps.Gateway.Call(ctx, "send_like", map[string]any{"user_id": uid, "times": times}, 10*time.Second); err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "点赞失败：" + err.Error()}
			}
			return ToolResult{Success: true, Content: fmt.Sprintf("已经给 %d 点了 %d 个赞啦！", uid, times)}
		},
	})

	// 4. QQ 空间社交互动工具（看自己说说与评论 / 刷好友动态 / 点赞 / 评论）
	registerQZoneSocialTools(reg, deps)
}

func computeQZoneGTK(pSkey string) int {
	h := 5381
	for i := 0; i < len(pSkey); i++ {
		h += (h << 5) + int(pSkey[i])
	}
	return h & 0x7fffffff
}

func parseQZoneJSONP(raw string) map[string]any {
	for _, re := range qzoneCallbackRe {
		m := re.FindStringSubmatch(raw)
		if len(m) == 0 {
			continue
		}
		candidate := m[0]
		if len(m) >= 2 {
			candidate = m[1]
		}
		var out map[string]any
		if json.Unmarshal([]byte(candidate), &out) == nil {
			return out
		}
	}
	return nil
}

func postQZoneForm(ctx context.Context, targetURL string, form url.Values, cookies, referer string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Cookie", cookies)
	req.Header.Set("User-Agent", qzoneUA)
	req.Header.Set("Referer", referer)
	req.Header.Set("Origin", "https://user.qzone.qq.com")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")
	resp, err := httpClientWithTimeout(30 * time.Second).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	return string(b), err
}

func uploadQZoneImage(ctx context.Context, imagePath, cookies string, gtk int, uin, skey, pSkey string) (lloc, bo string, err error) {
	rawImg, err := os.ReadFile(imagePath)
	if err != nil {
		return "", "", err
	}
	referer := "https://user.qzone.qq.com/" + uin
	form := url.Values{
		"filename": {"image.jpg"}, "uin": {uin}, "skey": {skey},
		"zzpaneluin": {uin}, "zzpanelkey": {""}, "p_uin": {uin}, "p_skey": {pSkey},
		"qzonetoken": {""}, "uploadtype": {"1"}, "albumtype": {"7"}, "exttype": {"0"},
		"refer": {"shuoshuo"}, "output_type": {"jsonhtml"}, "charset": {"utf-8"},
		"output_charset": {"utf-8"}, "upload_hd": {"1"}, "hd_width": {"2048"},
		"hd_height": {"10000"}, "hd_quality": {"96"},
		"backUrls": {"http://upbak.photo.qzone.qq.com/cgi-bin/upload/cgi_upload_image"},
		"url": {fmt.Sprintf("%s?g_tk=%d", qzoneUploadURL, gtk)},
		"base64": {"1"}, "jsonhtml_callback": {"callback"},
		"picfile":    {base64.StdEncoding.EncodeToString(rawImg)},
		"qzreferrer": {referer},
	}
	raw, err := postQZoneForm(ctx, fmt.Sprintf("%s?g_tk=%d", qzoneUploadURL, gtk), form, cookies, referer)
	if err != nil {
		return "", "", err
	}
	res := parseQZoneJSONP(raw)
	data, _ := res["data"].(map[string]any)
	lloc = strings.TrimSpace(fmt.Sprint(data["lloc"]))
	if lloc == "" || lloc == "<nil>" {
		return "", "", fmt.Errorf("未返回图片 lloc")
	}
	bo = strings.TrimSpace(fmt.Sprint(data["bo"]))
	if bo == "" || bo == "<nil>" {
		if m := qzoneBoRe.FindStringSubmatch(fmt.Sprint(data["url"])); len(m) >= 2 {
			bo = m[1]
		} else {
			bo = ""
		}
	}
	return lloc, bo, nil
}

func normalizeTrainDate(s string) string {
	s = strings.TrimSpace(s)
	s = strings.NewReplacer("/", "-", "年", "-", "月", "-", "日", "").Replace(s)
	if s == "" {
		return time.Now().Format("2006-01-02")
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return ""
	}
	return t.Format("2006-01-02")
}
