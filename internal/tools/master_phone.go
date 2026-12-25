package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type phoneBridgeRunnerFunc func(ctx context.Context, args []string) (stdout, stderr string, err error)

type phoneUIElem struct {
	Ref        string `json:"ref"`
	Text       string `json:"text"`
	Desc       string `json:"desc"`
	ID         string `json:"id"`
	Class      string `json:"class"`
	X          int    `json:"x"`
	Y          int    `json:"y"`
	Clickable  bool   `json:"clickable"`
	Editable   bool   `json:"editable"`
	Scrollable bool   `json:"scrollable"`
}

type phoneToolState struct {
	mu      sync.Mutex
	refs    map[string]phoneUIElem
	screenW int
	screenH int
	roam    *phoneRoamManager
}

func newPhoneToolState(reg *Registry, deps ActionDeps, runner phoneBridgeRunnerFunc) *phoneToolState {
	st := &phoneToolState{
		refs:    map[string]phoneUIElem{},
		screenW: 1080,
		screenH: 2400,
	}
	st.roam = newPhoneRoamManager(reg, deps, runner)
	return st
}

var phoneBlockedPackages = []string{
	"com.android.settings",
	"com.android.mms",
	"com.android.contacts",
	"com.android.incallui",
	"com.android.phone",
	"com.android.dialer",
	"com.android.packageinstaller",
	"com.oplus.appdetail",
	"com.coloros.safecenter",
	"com.oplus.safecenter",
	"com.heytap.wallet",
	"com.finshell.wallet",
	"com.eg.android.AlipayGphone",
	"com.tencent.mm",
	"com.unionpay",
	"com.icbc",
	"com.chinamworld.main",
	"com.cmbchina",
	"com.bankcomm",
	"com.abchina",
	"com.boc",
	"cn.gov.tax.its",
	"com.android.email",
}

var phoneAppAliases = map[string]string{
	"b站":    "tv.danmaku.bili",
	"哔哩哔哩":  "tv.danmaku.bili",
	"bilibili": "tv.danmaku.bili",
	"抖音":    "com.ss.android.ugc.aweme",
	"小红书":   "com.xingin.xhs",
	"xhs":   "com.xingin.xhs",
	"微博":    "com.sina.weibo",
	"知乎":    "com.zhihu.android",
	"快手":    "com.smile.gifmaker",
	"贴吧":    "com.baidu.tieba",
	"网易云":   "com.netease.cloudmusic",
	"网易云音乐": "com.netease.cloudmusic",
	"qq音乐":  "com.tencent.qqmusic",
	"酷安":    "com.coolapk.market",
	"taptap": "com.taptap",
	"豆瓣":    "com.douban.frodo",
	"米游社":   "com.mihoyo.hyperion",
	"森空岛":   "com.hypergryph.skland",
	"浏览器":   "com.heytap.browser",
	"chrome": "com.android.chrome",
	"高德":    "com.autonavi.minimap",
	"高德地图":  "com.autonavi.minimap",
}

var phoneURLRe = regexp.MustCompile(`https?://[^\s"'<>\]】）)]+`)

func isPhonePackageBlocked(pkg string) bool {
	p := strings.ToLower(strings.TrimSpace(pkg))
	if p == "" {
		return false
	}
	for _, b := range phoneBlockedPackages {
		bl := strings.ToLower(b)
		if p == bl || strings.HasPrefix(p, bl+".") {
			return true
		}
	}
	return false
}

func isPhoneAppQueryBlocked(query string) bool {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return false
	}
	if isPhonePackageBlocked(q) {
		return true
	}
	for _, kw := range []string{"微信", "wechat", "支付宝", "alipay", "银行", "钱包", "短信", "电话", "通讯录", "设置", "settings", "税务", "云闪付"} {
		if strings.Contains(q, kw) {
			return true
		}
	}
	return false
}

// RegisterMasterPhoneTool 注册仅限主人使用的实体安卓备用小手机控制工具（复用 /root/.dsh-qqbot/bin/phone-bridge），
// 全面支持真视觉直传、操作后自动回看、[e1] 编号点击、方向滑屏、多步连招、剪贴板链接听原声、故事板看视频及后台持久自主刷手机。
func RegisterMasterPhoneTool(reg *Registry, deps ActionDeps) {
	registerMasterPhoneToolWithRunner(reg, deps, defaultPhoneBridgeRunner)
}

func defaultPhoneBridgeRunner(ctx context.Context, args []string) (string, string, error) {
	bin := "/root/.dsh-qqbot/bin/phone-bridge"
	if _, err := os.Stat(bin); err != nil {
		return "", "", fmt.Errorf("未检测到 phone-bridge (%s)", bin)
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return strings.TrimSpace(outBuf.String()), strings.TrimSpace(errBuf.String()), err
}

func registerMasterPhoneToolWithRunner(reg *Registry, deps ActionDeps, runner phoneBridgeRunnerFunc) {
	state := newPhoneToolState(reg, deps, runner)

	reg.Register(Spec{
		Name: "master_phone",
		Description: "仅限主人（IsMaster=true）使用：通过 Tailscale + AutoJs6 操控主人的备用安卓小手机（OPPO A95 5G）。" +
			"【真睁眼操作】screen / tap / swipe / open_app / type / key / batch 执行后会自动返回最新界面可交互控件编号 [e1]...[eN] 与实时截屏原图（你能亲眼看见屏幕，严禁盲猜点没点对！）。" +
			"支持：ping(电量状态)、screen(睁眼看屏+控件树)、ui(轻量控件树)、tap(支持 ref='e5' / text / x,y)、swipe(支持 direction='up/down/left/right' 或坐标)、key(home/back/recent/wakeup/sleep)、type(输入中文)、open_app(打开App)、apps(查已装App)、batch(多步连招)、get_clip(读手机剪贴板——在B站/抖音/小红书点分享→复制链接后用它拿链接，再立刻调 parse_video_link 几秒看完完整视频并听原声！)、watch_frames(连拍4~6帧拼成故事板看动态画面与字幕)、start_roam(后台持久连续操机——凡是需要持续做多步的任务如 B站100题转正答题、做日常、长时间刷视频、主人说『你自己慢慢做不用汇报』时必须立刻调用它转后台真正跑完！)、stop_roam(立刻停下后台操机)、roam_status(查看后台操机进度)。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type": "string",
					"enum": []string{
						"ping", "screen", "ui", "tap", "swipe", "key", "type",
						"open_app", "apps", "batch", "get_clip", "watch_frames",
						"start_roam", "stop_roam", "roam_status",
					},
					"description": "操作类型",
				},
				"ref": map[string]any{
					"type":        "string",
					"description": "action=tap 或 type 时可直接传最近一次界面返回的控件编号（如 e5）",
				},
				"text": map[string]any{
					"type":        "string",
					"description": "action=tap 时按按钮文字点击；action=type 时传要输入的文本；action=apps 时传筛选关键词",
				},
				"x":  map[string]any{"type": "integer", "description": "action=tap 时的横坐标"},
				"y":  map[string]any{"type": "integer", "description": "action=tap 时的纵坐标"},
				"x1": map[string]any{"type": "integer", "description": "action=swipe 自定义起点 X"},
				"y1": map[string]any{"type": "integer", "description": "action=swipe 自定义起点 Y"},
				"x2": map[string]any{"type": "integer", "description": "action=swipe 自定义终点 X"},
				"y2": map[string]any{"type": "integer", "description": "action=swipe 自定义终点 Y"},
				"direction": map[string]any{
					"type":        "string",
					"enum":        []string{"up", "down", "left", "right"},
					"description": "action=swipe 时的快捷滑动方向（up=向上滑刷下一个视频/往下浏览，down=下拉刷新）",
				},
				"distance": map[string]any{
					"type":        "number",
					"description": "action=swipe 快捷滑动距离比例 0.2~0.85（默认 0.58）",
				},
				"ms":    map[string]any{"type": "integer", "description": "action=swipe 滑动时长毫秒（默认 320）"},
				"key":   map[string]any{"type": "string", "description": "action=key 时的按键：home / back / recent / wakeup / sleep"},
				"app":   map[string]any{"type": "string", "description": "action=open_app 或 start_roam 时的 App 中文名（如 哔哩哔哩/抖音/小红书/知乎）或包名"},
				"enter": map[string]any{"type": "boolean", "description": "action=type 时输入完是否按回车"},
				"wait_ms": map[string]any{
					"type":        "integer",
					"description": "操作后等待界面刷新毫秒数（tap/swipe 默认 550，open_app 默认 1200）",
				},
				"include_image": map[string]any{
					"type":        "boolean",
					"description": "操作后是否自动附带实时截屏画面供你亲眼核对（screen/tap/swipe/open_app/batch 默认 true；传 false 可提速）",
				},
				"actions": map[string]any{
					"type":        "array",
					"description": "action=batch 时的多步操作列表（最多 10 步），每步含 action(tap/swipe/type/key/wait) 及对应参数",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"action":    map[string]any{"type": "string", "enum": []string{"tap", "swipe", "type", "key", "wait"}},
							"ref":       map[string]any{"type": "string"},
							"text":      map[string]any{"type": "string"},
							"x":         map[string]any{"type": "integer"},
							"y":         map[string]any{"type": "integer"},
							"direction": map[string]any{"type": "string", "enum": []string{"up", "down", "left", "right"}},
							"distance":  map[string]any{"type": "number"},
							"x1":        map[string]any{"type": "integer"},
							"y1":        map[string]any{"type": "integer"},
							"x2":        map[string]any{"type": "integer"},
							"y2":        map[string]any{"type": "integer"},
							"ms":        map[string]any{"type": "integer"},
							"key":       map[string]any{"type": "string"},
							"enter":     map[string]any{"type": "boolean"},
						},
						"required": []string{"action"},
					},
				},
				"frames": map[string]any{
					"type":        "integer",
					"description": "action=watch_frames 时连拍帧数（2~6，默认 4）",
				},
				"interval_ms": map[string]any{
					"type":        "integer",
					"description": "action=watch_frames 时相邻帧间隔毫秒（800~4000，默认 1800）",
				},
				"goal": map[string]any{
					"type":        "string",
					"description": "action=start_roam 时后台持续操机的完整目标（如「继续把当前 B 站转正答题全部答完直到提交看分」或「刷 5 分钟 B 站二次元视频，挑 1~2 个好玩的看原声并分享给主人」）",
				},
				"minutes": map[string]any{
					"type":        "integer",
					"description": "action=start_roam 时后台持续操机最长分钟数（1~30，刷视频默认 5，答 100 题等长任务建议传 15~25）",
				},
			},
			"required": []string{"action"},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			if !tc.IsMaster {
				return ToolResult{Success: false, Error: "forbidden", Content: "只有主人本人才能指挥幽夜操作他的备用小手机哦！"}
			}
			if deps.NoNapCat || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
				return ToolResult{Success: false, Error: "sandbox_blocked", Content: "纯沙盒模式已禁用实体小手机操作。"}
			}

			var args struct {
				Action       string           `json:"action"`
				Ref          string           `json:"ref"`
				Text         string           `json:"text"`
				X            int              `json:"x"`
				Y            int              `json:"y"`
				X1           int              `json:"x1"`
				Y1           int              `json:"y1"`
				X2           int              `json:"x2"`
				Y2           int              `json:"y2"`
				Direction    string           `json:"direction"`
				Distance     float64          `json:"distance"`
				Ms           int              `json:"ms"`
				Key          string           `json:"key"`
				App          string           `json:"app"`
				Enter        bool             `json:"enter"`
				WaitMs       *int             `json:"wait_ms"`
				IncludeImage *bool            `json:"include_image"`
				Actions      []phoneBatchStep `json:"actions"`
				Frames       int              `json:"frames"`
				IntervalMs   int              `json:"interval_ms"`
				Goal         string           `json:"goal"`
				Minutes      int              `json:"minutes"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			action := strings.ToLower(strings.TrimSpace(args.Action))

			wantImg := func(def bool) bool {
				if args.IncludeImage != nil {
					return *args.IncludeImage
				}
				return def
			}
			sleepWait := func(defMs int) {
				ms := defMs
				if args.WaitMs != nil {
					ms = *args.WaitMs
				}
				if ms < 0 {
					ms = 0
				}
				if ms > 5000 {
					ms = 5000
				}
				if ms > 0 {
					select {
					case <-ctx.Done():
					case <-time.After(time.Duration(ms) * time.Millisecond):
					}
				}
			}

			timeout := 45 * time.Second
			if action == "watch_frames" || action == "batch" {
				timeout = 75 * time.Second
			}
			runCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			switch action {
			case "ping":
				out, errOut, err := runner(runCtx, []string{"ping"})
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: formatPhoneBridgeErr(out, errOut, err)}
				}
				state.updateScreenSizeFromPing(out)
				extra := ""
				if st := state.roam.StatusText(); st != "" {
					extra = "\n" + st
				}
				return ToolResult{Success: true, Content: out + extra}

			case "ui":
				return state.inspectScreen(runCtx, deps.ProjectRoot, runner, wantImg(false), "")

			case "screen":
				return state.inspectScreen(runCtx, deps.ProjectRoot, runner, wantImg(true), "")

			case "tap":
				if blockedMsg := state.guardForeground(runCtx, runner); blockedMsg != "" {
					return ToolResult{Success: false, Error: "blocked_app", Content: blockedMsg}
				}
				summary, err := state.execTap(runCtx, runner, args.Ref, args.Text, args.X, args.Y)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: err.Error()}
				}
				sleepWait(550)
				return state.inspectScreen(runCtx, deps.ProjectRoot, runner, wantImg(true), "已执行点击（"+summary+"），以下为点击后的最新屏幕：")

			case "swipe":
				if blockedMsg := state.guardForeground(runCtx, runner); blockedMsg != "" {
					return ToolResult{Success: false, Error: "blocked_app", Content: blockedMsg}
				}
				summary, err := state.execSwipe(runCtx, runner, args.Direction, args.Distance, args.X1, args.Y1, args.X2, args.Y2, args.Ms)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: err.Error()}
				}
				sleepWait(550)
				return state.inspectScreen(runCtx, deps.ProjectRoot, runner, wantImg(true), "已执行滑动（"+summary+"），以下为滑动后的最新屏幕：")

			case "key":
				k := strings.ToLower(strings.TrimSpace(args.Key))
				if k == "" {
					return ToolResult{Success: false, Error: "missing_key", Content: "缺少按键 key（home/back/recent/wakeup/sleep）"}
				}
				out, errOut, err := runner(runCtx, []string{"key", k})
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: formatPhoneBridgeErr(out, errOut, err)}
				}
				if k == "sleep" {
					return ToolResult{Success: true, Content: "已按下息屏键，小手机休息去啦。"}
				}
				sleepWait(450)
				return state.inspectScreen(runCtx, deps.ProjectRoot, runner, wantImg(true), "已按下按键 "+k+"，以下为最新屏幕：")

			case "type":
				if args.Text == "" {
					return ToolResult{Success: false, Error: "missing_text", Content: "缺少要输入的 text"}
				}
				if blockedMsg := state.guardForeground(runCtx, runner); blockedMsg != "" {
					return ToolResult{Success: false, Error: "blocked_app", Content: blockedMsg}
				}
				if strings.TrimSpace(args.Ref) != "" {
					if _, err := state.execTap(runCtx, runner, args.Ref, "", 0, 0); err != nil {
						return ToolResult{Success: false, Error: err.Error(), Content: "聚焦输入框失败：" + err.Error()}
					}
					sleepWait(300)
				}
				cliArgs := []string{"type", args.Text}
				if args.Enter {
					cliArgs = append(cliArgs, "--enter")
				}
				out, errOut, err := runner(runCtx, cliArgs)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: formatPhoneBridgeErr(out, errOut, err)}
				}
				sleepWait(450)
				return state.inspectScreen(runCtx, deps.ProjectRoot, runner, wantImg(true), fmt.Sprintf("已输入文本 %q，以下为最新屏幕：", args.Text))

			case "open_app":
				app := strings.TrimSpace(args.App)
				if app == "" {
					return ToolResult{Success: false, Error: "missing_app", Content: "缺少要打开的 app 名称或包名"}
				}
				if isPhoneAppQueryBlocked(app) {
					return ToolResult{Success: false, Error: "blocked_app", Content: "该应用属于受保护隐私/支付/系统应用，禁止打开或操作！"}
				}
				resolvedApp := app
				if pkg, ok := phoneAppAliases[strings.ToLower(app)]; ok {
					resolvedApp = pkg
				}
				out, errOut, err := runner(runCtx, []string{"open-app", resolvedApp})
				if err != nil {
					// 若按包名失败且和原名不同，回退用中文名再试一次
					if resolvedApp != app {
						out2, errOut2, err2 := runner(runCtx, []string{"open-app", app})
						if err2 != nil {
							return ToolResult{Success: false, Error: err2.Error(), Content: formatPhoneBridgeErr(out2, errOut2, err2)}
						}
						out = out2
					} else {
						return ToolResult{Success: false, Error: err.Error(), Content: formatPhoneBridgeErr(out, errOut, err)}
					}
				}
				sleepWait(1200)
				return state.inspectScreen(runCtx, deps.ProjectRoot, runner, wantImg(true), fmt.Sprintf("已尝试打开应用「%s」（%s），以下为打开后的真实屏幕：", app, strings.TrimSpace(out)))

			case "apps":
				cliArgs := []string{"apps"}
				if q := strings.TrimSpace(args.Text); q != "" {
					cliArgs = append(cliArgs, q)
				}
				out, errOut, err := runner(runCtx, cliArgs)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: formatPhoneBridgeErr(out, errOut, err)}
				}
				return ToolResult{Success: true, Content: truncatePCOutput(out, 6000)}

			case "batch":
				if len(args.Actions) == 0 {
					return ToolResult{Success: false, Error: "empty_batch", Content: "actions 不能为空"}
				}
				if len(args.Actions) > 10 {
					return ToolResult{Success: false, Error: "batch_too_long", Content: "单次 batch 最多执行 10 步"}
				}
				if blockedMsg := state.guardForeground(runCtx, runner); blockedMsg != "" {
					return ToolResult{Success: false, Error: "blocked_app", Content: blockedMsg}
				}
				var logs []string
				for i, st := range args.Actions {
					stepAct := strings.ToLower(strings.TrimSpace(st.Action))
					switch stepAct {
					case "tap":
						desc, err := state.execTap(runCtx, runner, st.Ref, st.Text, st.X, st.Y)
						if err != nil {
							return ToolResult{Success: false, Error: err.Error(), Content: fmt.Sprintf("batch 第 %d 步点击失败：%v", i+1, err)}
						}
						logs = append(logs, fmt.Sprintf("#%d tap(%s)", i+1, desc))
					case "swipe":
						desc, err := state.execSwipe(runCtx, runner, st.Direction, st.Distance, st.X1, st.Y1, st.X2, st.Y2, st.Ms)
						if err != nil {
							return ToolResult{Success: false, Error: err.Error(), Content: fmt.Sprintf("batch 第 %d 步滑动失败：%v", i+1, err)}
						}
						logs = append(logs, fmt.Sprintf("#%d swipe(%s)", i+1, desc))
					case "type":
						if st.Text == "" {
							return ToolResult{Success: false, Error: "missing_text", Content: fmt.Sprintf("batch 第 %d 步缺少 text", i+1)}
						}
						if strings.TrimSpace(st.Ref) != "" {
							if _, err := state.execTap(runCtx, runner, st.Ref, "", 0, 0); err != nil {
								return ToolResult{Success: false, Error: err.Error(), Content: fmt.Sprintf("batch 第 %d 步聚焦失败：%v", i+1, err)}
							}
							time.Sleep(250 * time.Millisecond)
						}
						cliArgs := []string{"type", st.Text}
						if st.Enter {
							cliArgs = append(cliArgs, "--enter")
						}
						if out, errOut, err := runner(runCtx, cliArgs); err != nil {
							return ToolResult{Success: false, Error: err.Error(), Content: fmt.Sprintf("batch 第 %d 步输入失败：%s", i+1, formatPhoneBridgeErr(out, errOut, err))}
						}
						logs = append(logs, fmt.Sprintf("#%d type", i+1))
					case "key":
						k := strings.ToLower(strings.TrimSpace(st.Key))
						if k == "" {
							return ToolResult{Success: false, Error: "missing_key", Content: fmt.Sprintf("batch 第 %d 步缺少 key", i+1)}
						}
						if out, errOut, err := runner(runCtx, []string{"key", k}); err != nil {
							return ToolResult{Success: false, Error: err.Error(), Content: fmt.Sprintf("batch 第 %d 步按键失败：%s", i+1, formatPhoneBridgeErr(out, errOut, err))}
						}
						logs = append(logs, fmt.Sprintf("#%d key(%s)", i+1, k))
					case "wait":
						ms := st.Ms
						if ms <= 0 {
							ms = 500
						}
						if ms > 5000 {
							ms = 5000
						}
						time.Sleep(time.Duration(ms) * time.Millisecond)
						logs = append(logs, fmt.Sprintf("#%d wait(%dms)", i+1, ms))
					default:
						return ToolResult{Success: false, Error: "bad_batch_action", Content: fmt.Sprintf("batch 第 %d 步不支持 action=%q", i+1, st.Action)}
					}
					if stepAct != "wait" {
						time.Sleep(220 * time.Millisecond)
					}
				}
				sleepWait(450)
				return state.inspectScreen(runCtx, deps.ProjectRoot, runner, wantImg(true), "已完成多步连招（"+strings.Join(logs, " -> ")+"），以下为最新屏幕：")

			case "get_clip":
				out, errOut, err := runner(runCtx, []string{"clip"})
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: formatPhoneBridgeErr(out, errOut, err) + "（若提示 404，说明手机端 AutoJs6 脚本还没更新到 v2）"}
				}
				var parsed struct {
					OK   bool   `json:"ok"`
					Text string `json:"text"`
				}
				if uErr := json.Unmarshal([]byte(out), &parsed); uErr != nil {
					return ToolResult{Success: true, Content: "剪贴板原始内容：" + out}
				}
				clipText := strings.TrimSpace(parsed.Text)
				if clipText == "" {
					return ToolResult{Success: true, Content: "当前手机剪贴板为空（提示：请先在视频页面点「分享 → 复制链接」后再读剪贴板）。"}
				}
				if foundURL := phoneURLRe.FindString(clipText); foundURL != "" {
					return ToolResult{
						Success: true,
						Content: fmt.Sprintf("已读取手机剪贴板：\n%s\n\n已提取视频/图文链接：%s\n👉 如果你想完整看视频画面并听清晰原声，请立刻调用 `parse_video_link(url=%q)`（服务器直拉，0 耗手机流量，几秒就能看完原片听原声）！", clipText, foundURL, foundURL),
					}
				}
				return ToolResult{Success: true, Content: "已读取手机剪贴板：\n" + clipText}

			case "watch_frames":
				if blockedMsg := state.guardForeground(runCtx, runner); blockedMsg != "" {
					return ToolResult{Success: false, Error: "blocked_app", Content: blockedMsg}
				}
				frames := args.Frames
				if frames <= 0 {
					frames = 4
				}
				if frames < 2 {
					frames = 2
				}
				if frames > 6 {
					frames = 6
				}
				intervalMs := args.IntervalMs
				if intervalMs <= 0 {
					intervalMs = 1800
				}
				if intervalMs < 800 {
					intervalMs = 800
				}
				if intervalMs > 4000 {
					intervalMs = 4000
				}
				return state.captureStoryboard(runCtx, deps.ProjectRoot, runner, frames, intervalMs)

			case "start_roam":
				if strings.HasPrefix(tc.ChatID, "phone_roam:") {
					return ToolResult{Success: false, Error: "nested_roam", Content: "已经在后台自主刷手机任务中啦，不能再套娃开启新任务哦！"}
				}
				return state.roam.Start(tc, args.Goal, args.App, args.Minutes)

			case "stop_roam":
				return state.roam.Stop(runCtx)

			case "roam_status":
				st := state.roam.StatusText()
				if st == "" {
					return ToolResult{Success: true, Content: "当前没有在后台运行的自主刷手机任务。"}
				}
				return ToolResult{Success: true, Content: st}

			default:
				return ToolResult{Success: false, Error: "unknown_action", Content: "未知 action，支持 ping/screen/ui/tap/swipe/key/type/open_app/apps/batch/get_clip/watch_frames/start_roam/stop_roam/roam_status"}
			}
		},
	})
}

type phoneBatchStep struct {
	Action    string  `json:"action"`
	Ref       string  `json:"ref"`
	Text      string  `json:"text"`
	X         int     `json:"x"`
	Y         int     `json:"y"`
	Direction string  `json:"direction"`
	Distance  float64 `json:"distance"`
	X1        int     `json:"x1"`
	Y1        int     `json:"y1"`
	X2        int     `json:"x2"`
	Y2        int     `json:"y2"`
	Ms        int     `json:"ms"`
	Key       string  `json:"key"`
	Enter     bool    `json:"enter"`
}

func (s *phoneToolState) updateScreenSizeFromPing(raw string) {
	var parsed struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	}
	if json.Unmarshal([]byte(raw), &parsed) == nil && parsed.Width >= 300 && parsed.Height >= 400 {
		s.mu.Lock()
		s.screenW = parsed.Width
		s.screenH = parsed.Height
		s.mu.Unlock()
	}
}

type phoneUIPayload struct {
	OK       bool          `json:"ok"`
	Pkg      string        `json:"pkg"`
	Package  string        `json:"package"`
	Width    int           `json:"width"`
	Height   int           `json:"height"`
	Elements []phoneUIElem `json:"elements"`
	Items    []phoneUIElem `json:"items"`
	Texts    []string      `json:"texts"`
}

func (s *phoneToolState) parseAndStoreUI(raw string) (pkg string, lines []string, readable []string, ok bool) {
	var p phoneUIPayload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return "", nil, nil, false
	}
	pkg = strings.TrimSpace(p.Pkg)
	if pkg == "" {
		pkg = strings.TrimSpace(p.Package)
	}
	elems := p.Elements
	if len(elems) == 0 {
		elems = p.Items
	}
	s.mu.Lock()
	if p.Width >= 300 && p.Height >= 400 {
		s.screenW = p.Width
		s.screenH = p.Height
	}
	newRefs := make(map[string]phoneUIElem, len(elems))
	seenText := map[string]bool{}
	idx := 0
	for _, el := range elems {
		label := strings.TrimSpace(el.Text)
		if label == "" {
			label = strings.TrimSpace(el.Desc)
		}
		if label == "" && el.ID != "" {
			parts := strings.Split(el.ID, "/")
			tail := strings.TrimSpace(parts[len(parts)-1])
			if tail != "" && tail != "content" && tail != "container" && tail != "root" {
				label = tail
			}
		}
		if label == "" && el.X <= 0 && el.Y <= 0 {
			continue
		}
		if len([]rune(label)) > 55 {
			label = string([]rune(label)[:55]) + "…"
		}
		// 如果坐标有效则编成可点 ref
		if el.X > 0 || el.Y > 0 {
			idx++
			ref := fmt.Sprintf("e%d", idx)
			el.Ref = ref
			newRefs[ref] = el
			kind := shortAndroidClass(el.Class)
			if el.Editable {
				kind = "input"
			}
			if label == "" {
				label = "(" + kind + ")"
			}
			lines = append(lines, fmt.Sprintf("  [%s] (%s) %s @(%d,%d)", ref, kind, label, el.X, el.Y))
			if label != "" {
				seenText[label] = true
			}
			if idx >= 70 {
				break
			}
		} else if label != "" && !seenText[label] {
			seenText[label] = true
			readable = append(readable, label)
		}
	}
	for _, t := range p.Texts {
		t = strings.TrimSpace(t)
		if t != "" && !seenText[t] && len(readable) < 35 {
			seenText[t] = true
			readable = append(readable, t)
		}
	}
	if len(newRefs) > 0 {
		s.refs = newRefs
	}
	s.mu.Unlock()
	return pkg, lines, readable, true
}

func shortAndroidClass(cls string) string {
	cls = strings.TrimSpace(cls)
	if cls == "" {
		return "View"
	}
	if i := strings.LastIndex(cls, "."); i >= 0 && i+1 < len(cls) {
		return cls[i+1:]
	}
	return cls
}

func (s *phoneToolState) guardForeground(ctx context.Context, runner phoneBridgeRunnerFunc) string {
	out, _, err := runner(ctx, []string{"ui"})
	if err != nil {
		return ""
	}
	pkg, _, _, ok := s.parseAndStoreUI(out)
	if ok && isPhonePackageBlocked(pkg) {
		return fmt.Sprintf("⚠️ 当前手机前台正位于受保护的敏感应用（%s），已自动拦截操作并隐藏画面；请先调用 master_phone(action=\"key\", key=\"home\") 返回桌面。", pkg)
	}
	return ""
}

func (s *phoneToolState) inspectScreen(ctx context.Context, projectRoot string, runner phoneBridgeRunnerFunc, includeImage bool, prefix string) ToolResult {
	uiOut, uiErrOut, uiErr := runner(ctx, []string{"ui"})
	var sb strings.Builder
	if strings.TrimSpace(prefix) != "" {
		sb.WriteString(strings.TrimSpace(prefix))
		sb.WriteString("\n\n")
	}

	blocked := false
	if uiErr == nil {
		pkg, elemLines, readable, ok := s.parseAndStoreUI(uiOut)
		if ok {
			s.mu.Lock()
			w, h := s.screenW, s.screenH
			s.mu.Unlock()
			if pkg != "" {
				sb.WriteString(fmt.Sprintf("当前前台应用：%s | 屏幕尺寸：%dx%d\n", pkg, w, h))
			} else {
				sb.WriteString(fmt.Sprintf("屏幕尺寸：%dx%d\n", w, h))
			}
			if isPhonePackageBlocked(pkg) {
				blocked = true
				sb.WriteString("⚠️ 当前处于受保护敏感应用，已隐藏截屏并禁止点击；请先按 key='home' 返回桌面。\n")
			} else {
				if len(elemLines) > 0 {
					sb.WriteString("可交互控件（可直接 tap(ref='eX') 或 tap(text='...')）：\n")
					sb.WriteString(strings.Join(elemLines, "\n"))
					sb.WriteString("\n")
				}
				if len(readable) > 0 {
					sb.WriteString("页面文字：" + strings.Join(readable, " | ") + "\n")
				}
			}
		} else if strings.TrimSpace(uiOut) != "" {
			sb.WriteString("页面控件原文：" + truncatePCOutput(uiOut, 3000) + "\n")
		}
	} else {
		sb.WriteString("（拉取控件树失败：" + formatPhoneBridgeErr(uiOut, uiErrOut, uiErr) + "）\n")
	}

	var imgs []ToolImage
	if includeImage && !blocked {
		scOut, scErrOut, scErr := runner(ctx, []string{"screen"})
		if scErr != nil {
			sb.WriteString("（截屏失败：" + formatPhoneBridgeErr(scOut, scErrOut, scErr) + "）")
		} else {
			var parsed struct {
				OK        bool   `json:"ok"`
				SavedPath string `json:"saved_path"`
				Size      int64  `json:"size"`
				Dims      string `json:"dims"`
			}
			if uErr := json.Unmarshal([]byte(scOut), &parsed); uErr != nil || !parsed.OK || strings.TrimSpace(parsed.SavedPath) == "" {
				sb.WriteString("（手机截屏返回异常：" + scOut + "）")
			} else if relPath, cpErr := copyIntoYouyePhoneOutput(projectRoot, parsed.SavedPath); cpErr != nil {
				sb.WriteString("（截屏复制失败：" + cpErr.Error() + "）")
			} else {
				absPath := filepath.Join(projectRoot, filepath.FromSlash(relPath))
				if ti, ok := EncodeImageFileAsToolImage(absPath, "手机实时屏幕 "+relPath, 540, 72); ok {
					imgs = append(imgs, ti)
					sb.WriteString(fmt.Sprintf("\n📸 已实时截屏（%s，%d 字节）并直接附带了画面供你亲眼核对！文件落盘在 `%s`（如需发给主人看可直接调用 send_qq_file(file_path=%q)）。", parsed.Dims, parsed.Size, relPath, relPath))
				} else {
					sb.WriteString(fmt.Sprintf("\n📸 截屏落盘在 `%s`（%s，%d 字节），可调用 send_qq_file(file_path=%q) 发送。", relPath, parsed.Dims, parsed.Size, relPath))
				}
			}
		}
	}

	if uiErr != nil && len(imgs) == 0 {
		return ToolResult{Success: false, Error: uiErr.Error(), Content: strings.TrimSpace(sb.String())}
	}
	return ToolResult{
		Success: true,
		Content: strings.TrimSpace(sb.String()),
		Images:  imgs,
	}
}

func (s *phoneToolState) execTap(ctx context.Context, runner phoneBridgeRunnerFunc, ref, text string, x, y int) (string, error) {
	ref = strings.ToLower(strings.TrimSpace(ref))
	text = strings.TrimSpace(text)
	if ref != "" {
		s.mu.Lock()
		el, ok := s.refs[ref]
		s.mu.Unlock()
		if !ok {
			return "", fmt.Errorf("未找到控件编号 %s，请先调用 master_phone(action=\"screen\") 刷新当前页面", ref)
		}
		out, errOut, err := runner(ctx, []string{"tap", strconv.Itoa(el.X), strconv.Itoa(el.Y)})
		if err != nil {
			return "", fmt.Errorf("%s", formatPhoneBridgeErr(out, errOut, err))
		}
		lbl := strings.TrimSpace(el.Text)
		if lbl == "" {
			lbl = strings.TrimSpace(el.Desc)
		}
		if lbl == "" {
			lbl = ref
		}
		return fmt.Sprintf("%s:%s @(%d,%d)", ref, lbl, el.X, el.Y), nil
	}
	if text != "" {
		out, errOut, err := runner(ctx, []string{"tap-text", text})
		if err != nil {
			return "", fmt.Errorf("%s", formatPhoneBridgeErr(out, errOut, err))
		}
		return fmt.Sprintf("text=%q", text), nil
	}
	if x > 0 || y > 0 {
		out, errOut, err := runner(ctx, []string{"tap", strconv.Itoa(x), strconv.Itoa(y)})
		if err != nil {
			return "", fmt.Errorf("%s", formatPhoneBridgeErr(out, errOut, err))
		}
		return fmt.Sprintf("@(%d,%d)", x, y), nil
	}
	return "", fmt.Errorf("请提供控件编号 ref、按钮文字 text 或点击坐标 x, y")
}

func (s *phoneToolState) execSwipe(ctx context.Context, runner phoneBridgeRunnerFunc, direction string, distance float64, x1, y1, x2, y2, ms int) (string, error) {
	if ms <= 0 {
		ms = 320
	}
	dir := strings.ToLower(strings.TrimSpace(direction))
	if dir != "" {
		if distance <= 0 {
			distance = 0.58
		}
		if distance < 0.15 {
			distance = 0.15
		}
		if distance > 0.85 {
			distance = 0.85
		}
		s.mu.Lock()
		w, h := s.screenW, s.screenH
		s.mu.Unlock()
		cx, cy := w/2, h/2
		dy := int(float64(h) * distance / 2.0)
		dx := int(float64(w) * distance / 2.0)
		switch dir {
		case "up":
			x1, y1, x2, y2 = cx, minInt(h-180, cy+dy), cx, maxInt(180, cy-dy)
		case "down":
			x1, y1, x2, y2 = cx, maxInt(180, cy-dy), cx, minInt(h-180, cy+dy)
		case "left":
			x1, y1, x2, y2 = minInt(w-60, cx+dx), cy, maxInt(60, cx-dx), cy
		case "right":
			x1, y1, x2, y2 = maxInt(60, cx-dx), cy, minInt(w-60, cx+dx), cy
		default:
			return "", fmt.Errorf("不支持的滑动方向 %q（支持 up/down/left/right）", direction)
		}
	} else if x1 == 0 && y1 == 0 && x2 == 0 && y2 == 0 {
		// 默认向上滑
		s.mu.Lock()
		w, h := s.screenW, s.screenH
		s.mu.Unlock()
		x1, y1, x2, y2 = w/2, int(float64(h)*0.76), w/2, int(float64(h)*0.24)
		dir = "up"
	}
	out, errOut, err := runner(ctx, []string{"swipe", strconv.Itoa(x1), strconv.Itoa(y1), strconv.Itoa(x2), strconv.Itoa(y2), strconv.Itoa(ms)})
	if err != nil {
		return "", fmt.Errorf("%s", formatPhoneBridgeErr(out, errOut, err))
	}
	if dir != "" {
		return fmt.Sprintf("%s (%d,%d)->(%d,%d)", dir, x1, y1, x2, y2), nil
	}
	return fmt.Sprintf("(%d,%d)->(%d,%d)", x1, y1, x2, y2), nil
}

func (s *phoneToolState) captureStoryboard(ctx context.Context, projectRoot string, runner phoneBridgeRunnerFunc, frames, intervalMs int) ToolResult {
	var captured []image.Image
	var savedRelPaths []string
	for i := 0; i < frames; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				break
			case <-time.After(time.Duration(intervalMs) * time.Millisecond):
			}
		}
		scOut, _, scErr := runner(ctx, []string{"screen"})
		if scErr != nil {
			continue
		}
		var parsed struct {
			OK        bool   `json:"ok"`
			SavedPath string `json:"saved_path"`
		}
		if json.Unmarshal([]byte(scOut), &parsed) != nil || !parsed.OK || parsed.SavedPath == "" {
			continue
		}
		raw, err := os.ReadFile(parsed.SavedPath)
		if err != nil {
			continue
		}
		im, _, err := image.Decode(bytes.NewReader(raw))
		if err != nil {
			continue
		}
		captured = append(captured, im)
		if i == frames/2 {
			if rel, cpErr := copyIntoYouyePhoneOutput(projectRoot, parsed.SavedPath); cpErr == nil {
				savedRelPaths = append(savedRelPaths, rel)
			}
		}
	}
	if len(captured) == 0 {
		return ToolResult{Success: false, Error: "storyboard_empty", Content: "连拍故事板失败，未能抓到任何手机画面。"}
	}
	boardBytes, cols, rows, err := buildPhoneStoryboardJPEG(captured, 300, 74)
	if err != nil {
		return ToolResult{Success: false, Error: err.Error(), Content: "拼接故事板失败：" + err.Error()}
	}
	dstDir := filepath.Join(projectRoot, "output", "phone_files")
	_ = os.MkdirAll(dstDir, 0o755)
	boardName := fmt.Sprintf("storyboard_%s.jpg", time.Now().Format("20060102_150405"))
	boardAbs := filepath.Join(dstDir, boardName)
	_ = os.WriteFile(boardAbs, boardBytes, 0o644)
	pruneOldPhoneFiles(dstDir, 30)

	ti, _ := EncodeImageFileAsToolImage(boardAbs, fmt.Sprintf("手机连拍故事板 %dx%d（共 %d 帧）", cols, rows, len(captured)), 920, 76)
	shareNote := ""
	if len(savedRelPaths) > 0 {
		shareNote = fmt.Sprintf("\n干净单帧分享图已存至 `%s`（如需发给主人看可直接调用 send_qq_file(file_path=%q)）。", savedRelPaths[0], savedRelPaths[0])
	}
	return ToolResult{
		Success: true,
		Content: fmt.Sprintf("已连续捕捉 %d 帧手机动态画面（每帧间隔 %.1f 秒，按从左到右、从上到下顺序拼为 %dx%d 故事板）并直接附带画面供你查看！如果想听视频清晰原声并看完完整全片，请点「分享 → 复制链接」再用 get_clip + parse_video_link。%s",
			len(captured), float64(intervalMs)/1000.0, cols, rows, shareNote),
		Images: []ToolImage{ti},
	}
}

func buildPhoneStoryboardJPEG(frames []image.Image, cellW, quality int) ([]byte, int, int, error) {
	n := len(frames)
	cols := 2
	if n >= 5 {
		cols = 3
	}
	rows := (n + cols - 1) / cols
	b0 := frames[0].Bounds()
	cellH := b0.Dy() * cellW / maxInt(1, b0.Dx())
	if cellH < 120 {
		cellH = 120
	}
	pad := 6
	canvasW := cols*cellW + (cols+1)*pad
	canvasH := rows*cellH + (rows+1)*pad
	canvas := image.NewRGBA(image.Rect(0, 0, canvasW, canvasH))
	draw.Draw(canvas, canvas.Bounds(), &image.Uniform{C: color.RGBA{20, 20, 24, 255}}, image.Point{}, draw.Src)

	for idx, src := range frames {
		r := idx / cols
		c := idx % cols
		x0 := pad + c*(cellW+pad)
		y0 := pad + r*(cellH+pad)
		sb := src.Bounds()
		sw, sh := sb.Dx(), sb.Dy()
		for y := 0; y < cellH; y++ {
			sy := sb.Min.Y + y*sh/maxInt(1, cellH)
			for x := 0; x < cellW; x++ {
				sx := sb.Min.X + x*sw/maxInt(1, cellW)
				canvas.Set(x0+x, y0+y, src.At(sx, sy))
			}
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, canvas, &jpeg.Options{Quality: quality}); err != nil {
		return nil, 0, 0, err
	}
	return buf.Bytes(), cols, rows, nil
}

func copyIntoYouyePhoneOutput(projectRoot, srcPath string) (string, error) {
	dstDir := filepath.Join(projectRoot, "output", "phone_files")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return "", err
	}
	base := filepath.Base(srcPath)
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
	pruneOldPhoneFiles(dstDir, 30)
	return "output/phone_files/" + base, nil
}

func pruneOldPhoneFiles(dir string, keep int) {
	if keep <= 0 {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) <= keep {
		return
	}
	type fi struct {
		name string
		mod  time.Time
	}
	var list []fi
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if info, err := e.Info(); err == nil {
			list = append(list, fi{name: e.Name(), mod: info.ModTime()})
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].mod.After(list[j].mod) })
	for i := keep; i < len(list); i++ {
		_ = os.Remove(filepath.Join(dir, list[i].name))
	}
}

func formatPhoneBridgeErr(out, errOut string, err error) string {
	msg := strings.TrimSpace(errOut)
	if msg == "" {
		msg = strings.TrimSpace(out)
	}
	if msg == "" && err != nil {
		msg = err.Error()
	}
	return "连接备用小手机失败：" + msg
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
