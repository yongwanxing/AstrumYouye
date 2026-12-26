package poster

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/gateway"
	"AstrumYouye/internal/llm"
	"AstrumYouye/internal/memory"
	"AstrumYouye/internal/tools"
)

var (
	posterMsgRe  = regexp.MustCompile(`<message\s+[^>]*speaker="([^"]*)"[^>]*>([\s\S]*?)</message>`)
	posterTagRe  = regexp.MustCompile(`<[^>]+>`)
	posterHourRe = regexp.MustCompile(`(\d{2}):\d{2}`)
)

type SpeakerRank struct {
	Name  string
	Count int
}

type DayStats struct {
	DateStr        string
	ChatID         string
	HumanMessages  int
	BotReplies     int
	ActiveSpeakers int
	TopSpeakers    []SpeakerRank
	Hourly         [24]int
	PeakHour       int
	PeakCount      int
	HotTerms       []string
	SampleLines    []string
}

var posterStopwords = map[string]bool{
	"哈哈": true, "哈哈哈": true, "好的": true, "不是": true, "可以": true, "没有": true,
	"什么": true, "怎么": true, "这个": true, "那个": true, "一个": true, "一下": true,
	"就是": true, "感觉": true, "觉得": true, "真的": true, "现在": true, "今天": true,
	"昨天": true, "明天": true, "知道": true, "因为": true, "所以": true, "但是": true,
	"如果": true, "已经": true, "还是": true, "我们": true, "你们": true, "他们": true,
	"自己": true, "时候": true, "这里": true, "那里": true, "这样": true, "那样": true,
	"有点": true, "应该": true, "可能": true, "不过": true, "其实": true, "确实": true,
	"的话": true, "然后": true, "还有": true, "比较": true, "非常": true, "虽然": true,
}

// AnalyzeToday 统计某群当日在 SQLite 中的发言活跃度、话痨榜、24小时分布与热词。
func AnalyzeToday(mem *memory.Store, chatID string, now time.Time) DayStats {
	stats := DayStats{
		DateStr: now.Format("2006-01-02"),
		ChatID:  chatID,
	}
	if mem == nil || chatID == "" {
		return stats
	}
	hist, err := mem.GetHistory(chatID, 320)
	if err != nil || len(hist) == 0 {
		return stats
	}

	dayCN := now.Format("2006年01月02日")
	dayISO := now.Format("2006-01-02")

	speakerCounts := map[string]int{}
	termCounts := map[string]int{}
	var allHumanText strings.Builder

	for _, h := range hist {
		ts := strings.TrimSpace(h.Time)
		if ts != "" && !strings.Contains(ts, dayCN) && !strings.Contains(ts, dayISO) {
			continue
		}
		hour := -1
		if m := posterHourRe.FindStringSubmatch(ts); m != nil {
			if hv, err := strconv.Atoi(m[1]); err == nil && hv >= 0 && hv < 24 {
				hour = hv
			}
		}

		if h.Role == "assistant" {
			stats.BotReplies++
			continue
		}
		if h.Role != "user" {
			continue
		}

		matches := posterMsgRe.FindAllStringSubmatch(h.Content, -1)
		if len(matches) > 0 {
			for _, m := range matches {
				sp := strings.TrimSpace(m[1])
				body := strings.TrimSpace(posterTagRe.ReplaceAllString(m[2], ""))
				if body == "" {
					continue
				}
				stats.HumanMessages++
				if hour >= 0 {
					stats.Hourly[hour]++
				}
				if sp == "" {
					sp = "群友"
				}
				speakerCounts[sp]++
				allHumanText.WriteString(body)
				allHumanText.WriteByte('\n')
				collectPosterTerms(body, termCounts)
				if len(stats.SampleLines) < 36 {
					stats.SampleLines = append(stats.SampleLines, sp+": "+truncateRunes(body, 60))
				}
			}
			continue
		}

		plain := strings.TrimSpace(posterTagRe.ReplaceAllString(h.Content, ""))
		if plain == "" {
			continue
		}
		stats.HumanMessages++
		if hour >= 0 {
			stats.Hourly[hour]++
		}
		speakerCounts["群友"]++
		allHumanText.WriteString(plain)
		allHumanText.WriteByte('\n')
		collectPosterTerms(plain, termCounts)
		if len(stats.SampleLines) < 36 {
			stats.SampleLines = append(stats.SampleLines, truncateRunes(plain, 60))
		}
	}

	stats.ActiveSpeakers = len(speakerCounts)
	var ranks []SpeakerRank
	for name, cnt := range speakerCounts {
		ranks = append(ranks, SpeakerRank{Name: name, Count: cnt})
	}
	sort.Slice(ranks, func(i, j int) bool {
		if ranks[i].Count != ranks[j].Count {
			return ranks[i].Count > ranks[j].Count
		}
		return ranks[i].Name < ranks[j].Name
	})
	if len(ranks) > 3 {
		ranks = ranks[:3]
	}
	stats.TopSpeakers = ranks

	for h, c := range stats.Hourly {
		if c > stats.PeakCount {
			stats.PeakCount = c
			stats.PeakHour = h
		}
	}

	// 优先展示当天命中的本群黑话，再补充高频热词
	seenTerm := map[string]bool{}
	fullLow := strings.ToLower(allHumanText.String())
	if list, err := mem.ListJargon(chatID, 50); err == nil {
		for _, j := range list {
			if !j.Enabled {
				continue
			}
			t := strings.TrimSpace(j.Content)
			if t == "" || seenTerm[strings.ToLower(t)] {
				continue
			}
			if strings.Contains(fullLow, strings.ToLower(t)) {
				seenTerm[strings.ToLower(t)] = true
				stats.HotTerms = append(stats.HotTerms, t)
				if len(stats.HotTerms) >= 4 {
					break
				}
			}
		}
	}

	type kv struct {
		k string
		v int
	}
	var kvs []kv
	for k, v := range termCounts {
		if v >= 2 && !seenTerm[strings.ToLower(k)] {
			kvs = append(kvs, kv{k: k, v: v})
		}
	}
	sort.Slice(kvs, func(i, j int) bool {
		if kvs[i].v != kvs[j].v {
			return kvs[i].v > kvs[j].v
		}
		return len([]rune(kvs[i].k)) > len([]rune(kvs[j].k))
	})
	for _, it := range kvs {
		stats.HotTerms = append(stats.HotTerms, it.k)
		if len(stats.HotTerms) >= 8 {
			break
		}
	}
	return stats
}

func collectPosterTerms(text string, counts map[string]int) {
	var buf []rune
	flush := func() {
		if len(buf) == 0 {
			return
		}
		s := string(buf)
		buf = buf[:0]
		rs := []rune(s)
		if len(rs) < 2 {
			return
		}
		if len(rs) <= 4 {
			if !posterStopwords[s] {
				counts[s]++
			}
			return
		}
		for i := 0; i < len(rs)-1 && i < 16; i++ {
			if unicode.Is(unicode.Han, rs[i]) && unicode.Is(unicode.Han, rs[i+1]) {
				bg := string(rs[i : i+2])
				if !posterStopwords[bg] {
					counts[bg]++
				}
			}
		}
	}
	for _, r := range text {
		if unicode.Is(unicode.Han, r) || unicode.IsLetter(r) {
			buf = append(buf, unicode.ToLower(r))
		} else {
			flush()
		}
	}
	flush()
}

func truncateRunes(s string, maxR int) string {
	rs := []rune(s)
	if len(rs) <= maxR {
		return s
	}
	return string(rs[:maxR]) + "…"
}

// BuildPosterHTML 生成精致的竖版「幽夜月夜群报」HTML（零外部依赖，支持 gothic / cream 双主题）。
func BuildPosterHTML(stats DayStats, groupTitle, diaryText, theme, robotName string) string {
	if strings.TrimSpace(robotName) == "" {
		robotName = "幽夜"
	}
	if strings.TrimSpace(groupTitle) == "" {
		groupTitle = "群聊 " + stats.ChatID
	}
	if strings.TrimSpace(diaryText) == "" {
		diaryText = fmt.Sprintf("今天群里一共冒出了 %d 条热闹消息，大家都聊得很开心呢。", stats.HumanMessages)
	}
	cream := strings.EqualFold(strings.TrimSpace(theme), "cream")

	bgOuter := "#120d17"
	cardBg := "linear-gradient(160deg, #1f1729 0%, #171120 62%, #23162a 100%)"
	cardBorder := "rgba(214, 146, 179, 0.28)"
	textMain := "#f4eaf3"
	textMuted := "#b5a0ba"
	accent := "#e07aa8"
	accentSoft := "rgba(224, 122, 168, 0.16)"
	panelBg := "rgba(255, 255, 255, 0.04)"
	barTrack := "rgba(255, 255, 255, 0.08)"
	if cream {
		bgOuter = "#f7f1ea"
		cardBg = "linear-gradient(165deg, #fffdf9 0%, #fbf3ea 100%)"
		cardBorder = "rgba(182, 122, 138, 0.25)"
		textMain = "#342630"
		textMuted = "#7d6875"
		accent = "#b85478"
		accentSoft = "rgba(184, 84, 120, 0.12)"
		panelBg = "rgba(184, 84, 120, 0.045)"
		barTrack = "rgba(184, 84, 120, 0.12)"
	}

	// 24 小时柱状图 HTML
	maxH := stats.PeakCount
	if maxH <= 0 {
		maxH = 1
	}
	var bars strings.Builder
	for h := 0; h < 24; h++ {
		c := stats.Hourly[h]
		pct := c * 100 / maxH
		if c > 0 && pct < 12 {
			pct = 12
		}
		peakCls := ""
		if c > 0 && h == stats.PeakHour {
			peakCls = " peak"
		}
		lbl := ""
		if h%4 == 0 {
			lbl = fmt.Sprintf("%02d", h)
		}
		bars.WriteString(fmt.Sprintf(
			`<div class="bar-col"><div class="bar-fill%s" style="height:%d%%"></div><div class="bar-lbl">%s</div></div>`,
			peakCls, pct, lbl,
		))
	}

	// 话痨榜 Top 3
	var rankHTML strings.Builder
	medals := []string{"🥇", "🥈", "🥉"}
	if len(stats.TopSpeakers) == 0 {
		rankHTML.WriteString(`<div class="empty-note">今天群里安安静静的，大家都在潜水蓄力～</div>`)
	} else {
		topMax := stats.TopSpeakers[0].Count
		if topMax <= 0 {
			topMax = 1
		}
		for i, sp := range stats.TopSpeakers {
			pct := sp.Count * 100 / topMax
			if pct < 10 {
				pct = 10
			}
			medal := medals[i]
			rankHTML.WriteString(fmt.Sprintf(
				`<div class="rank-row"><div class="rank-top"><span class="rank-name">%s %s</span><span class="rank-cnt">%d 条</span></div><div class="rank-track"><div class="rank-bar" style="width:%d%%"></div></div></div>`,
				medal, html.EscapeString(sp.Name), sp.Count, pct,
			))
		}
	}

	// 热词胶囊
	var chipsHTML strings.Builder
	if len(stats.HotTerms) == 0 {
		chipsHTML.WriteString(`<span class="chip">日常闲聊</span><span class="chip">轻松氛围</span>`)
	} else {
		for _, t := range stats.HotTerms {
			chipsHTML.WriteString(`<span class="chip"># ` + html.EscapeString(t) + `</span>`)
		}
	}

	peakStr := fmt.Sprintf("%02d:00", stats.PeakHour)
	if stats.PeakCount == 0 {
		peakStr = "--:--"
	}

	return fmt.Sprintf(`<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8"/>
<style>
  * { box-sizing: border-box; margin: 0; padding: 0; }
  body {
    width: 780px;
    background: %s;
    color: %s;
    font-family: "Noto Sans CJK SC", "Microsoft YaHei", "PingFang SC", "Noto Color Emoji", sans-serif;
    padding: 26px;
  }
  .poster {
    background: %s;
    border: 1.5px solid %s;
    border-radius: 24px;
    padding: 34px 36px 28px;
    box-shadow: 0 18px 46px rgba(0,0,0,0.34);
  }
  .header {
    display: flex;
    justify-content: space-between;
    align-items: flex-end;
    border-bottom: 1px dashed %s;
    padding-bottom: 18px;
    margin-bottom: 22px;
  }
  .kicker {
    font-size: 13px;
    letter-spacing: 2.5px;
    color: %s;
    font-weight: 700;
    margin-bottom: 6px;
  }
  .title {
    font-size: 30px;
    font-weight: 800;
    line-height: 1.25;
  }
  .date-badge {
    background: %s;
    color: %s;
    padding: 8px 16px;
    border-radius: 999px;
    font-size: 14px;
    font-weight: 700;
    white-space: nowrap;
  }
  .metrics {
    display: grid;
    grid-template-columns: repeat(3, 1fr);
    gap: 14px;
    margin-bottom: 22px;
  }
  .metric {
    background: %s;
    border: 1px solid %s;
    border-radius: 16px;
    padding: 16px 18px;
  }
  .metric-val {
    font-size: 28px;
    font-weight: 800;
    color: %s;
    margin-bottom: 4px;
  }
  .metric-lbl {
    font-size: 13px;
    color: %s;
  }
  .sec {
    background: %s;
    border: 1px solid %s;
    border-radius: 18px;
    padding: 18px 20px;
    margin-bottom: 18px;
  }
  .sec-title {
    font-size: 15px;
    font-weight: 700;
    color: %s;
    margin-bottom: 14px;
    letter-spacing: 0.5px;
  }
  .chart {
    height: 92px;
    display: flex;
    align-items: flex-end;
    gap: 6px;
    padding-top: 8px;
  }
  .bar-col {
    flex: 1;
    height: 100%%;
    display: flex;
    flex-direction: column;
    justify-content: flex-end;
    align-items: center;
  }
  .bar-fill {
    width: 100%%;
    min-height: 3px;
    border-radius: 6px 6px 2px 2px;
    background: %s;
  }
  .bar-fill.peak {
    background: %s;
    box-shadow: 0 0 12px %s;
  }
  .bar-lbl {
    font-size: 10px;
    color: %s;
    margin-top: 6px;
    height: 14px;
  }
  .rank-row { margin-bottom: 12px; }
  .rank-row:last-child { margin-bottom: 0; }
  .rank-top {
    display: flex;
    justify-content: space-between;
    font-size: 15px;
    margin-bottom: 6px;
  }
  .rank-name { font-weight: 600; }
  .rank-cnt { color: %s; font-size: 13px; }
  .rank-track {
    height: 8px;
    border-radius: 999px;
    background: %s;
    overflow: hidden;
  }
  .rank-bar {
    height: 100%%;
    border-radius: 999px;
    background: linear-gradient(90deg, %s, #f2a7c8);
  }
  .chips {
    display: flex;
    flex-wrap: wrap;
    gap: 10px;
  }
  .chip {
    background: %s;
    color: %s;
    padding: 6px 14px;
    border-radius: 999px;
    font-size: 14px;
    font-weight: 600;
  }
  .diary {
    font-size: 16px;
    line-height: 1.85;
    white-space: pre-wrap;
  }
  .empty-note { font-size: 14px; color: %s; }
  .footer {
    margin-top: 10px;
    display: flex;
    justify-content: space-between;
    font-size: 12px;
    color: %s;
    padding-top: 12px;
    border-top: 1px dashed %s;
  }
</style>
</head>
<body>
  <div class="poster">
    <div class="header">
      <div>
        <div class="kicker">🌙 ASTRUMYOUYE · DAILY CHRONICLE</div>
        <div class="title">%s · 月夜群报</div>
      </div>
      <div class="date-badge">%s</div>
    </div>

    <div class="metrics">
      <div class="metric">
        <div class="metric-val">%d</div>
        <div class="metric-lbl">今日群友发言（含%s回复 %d）</div>
      </div>
      <div class="metric">
        <div class="metric-val">%d</div>
        <div class="metric-lbl">今日活跃群友</div>
      </div>
      <div class="metric">
        <div class="metric-val">%s</div>
        <div class="metric-lbl">最热闹高峰时段</div>
      </div>
    </div>

    <div class="sec">
      <div class="sec-title">📈 24 小时群聊脉搏</div>
      <div class="chart">%s</div>
    </div>

    <div class="sec">
      <div class="sec-title">👑 今日话痨榜 Top 3</div>
      %s
    </div>

    <div class="sec">
      <div class="sec-title">✨ 今日热梗与高频词</div>
      <div class="chips">%s</div>
    </div>

    <div class="sec">
      <div class="sec-title">🖋️ %s 的今日手记</div>
      <div class="diary">%s</div>
    </div>

    <div class="footer">
      <span>Generated by %s (Pure-Go Engine)</span>
      <span>晚安，愿今晚也有好梦 🌙</span>
    </div>
  </div>
</body>
</html>`,
		bgOuter, textMain,
		cardBg, cardBorder,
		cardBorder,
		accent,
		accentSoft, accent,
		panelBg, cardBorder, accent, textMuted,
		panelBg, cardBorder, accent,
		accentSoft, accent, accentSoft, textMuted,
		textMuted, barTrack, accent,
		accentSoft, accent,
		textMuted,
		textMuted, cardBorder,
		html.EscapeString(groupTitle), html.EscapeString(stats.DateStr),
		stats.HumanMessages, html.EscapeString(robotName), stats.BotReplies,
		stats.ActiveSpeakers,
		html.EscapeString(peakStr),
		bars.String(),
		rankHTML.String(),
		chipsHTML.String(),
		html.EscapeString(robotName), html.EscapeString(strings.TrimSpace(diaryText)),
		html.EscapeString(robotName),
	)
}

// GenerateGroupPoster 统计指定群当日活跃数据、调用 LLM 写一句群记并渲染 2x 高清 PNG 海报。
func GenerateGroupPoster(
	ctx context.Context,
	cfg *config.Config,
	llmClient *llm.Client,
	memStore *memory.Store,
	imageStore *tools.ImageIndexStore,
	projectRoot, chatID, groupTitle, theme string,
	minMsgs int,
	forceManual bool,
) (outPath, imgTag string, stats DayStats, err error) {
	now := time.Now()
	stats = AnalyzeToday(memStore, chatID, now)
	if !forceManual && minMsgs > 0 && stats.HumanMessages < minMsgs {
		return "", "", stats, nil
	}

	robotName := "幽夜"
	if cfg != nil {
		if rn := strings.TrimSpace(cfg.GetRobotName()); rn != "" {
			robotName = rn
		}
	}
	if strings.TrimSpace(theme) == "" && cfg != nil {
		theme = cfg.GetDailyPosterConfig().Theme
	}

	diaryText := fmt.Sprintf("今天群里一共冒出了 %d 条消息，%d 位小伙伴出来冒了泡，最热闹是在 %02d 点左右～", stats.HumanMessages, stats.ActiveSpeakers, stats.PeakHour)
	if llmClient != nil && len(stats.SampleLines) >= 2 {
		sumCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		sys := fmt.Sprintf("你是 %s（哥特魅魔少女）。请根据下面今天群里的部分对话片段，用你自然可爱的第一人称口吻写一段 70-120 字的「今日群聊手记」，概括今天的氛围和有趣的事，不要分点、不要 Markdown 符号，可以带 1 个颜文字。", robotName)
		res, lerr := llmClient.Chat(sumCtx, []llm.ChatMessage{
			{Role: "system", Content: sys},
			{Role: "user", Content: strings.Join(stats.SampleLines, "\n")},
		}, llm.ChatOptions{MaxTokens: 256, Stream: false})
		cancel()
		if lerr == nil && strings.TrimSpace(res.Content) != "" {
			diaryText = strings.TrimSpace(res.Content)
		}
	}

	outDir := filepath.Join(projectRoot, "output", "posters")
	_ = os.MkdirAll(outDir, 0o755)
	outPath = filepath.Join(outDir, fmt.Sprintf("poster_%s_%s_%d.png", chatID, now.Format("20060102"), now.UnixMilli()))
	htmlDoc := BuildPosterHTML(stats, groupTitle, diaryText, theme, robotName)
	if err := tools.RenderHTMLToPNG(ctx, htmlDoc, outPath); err != nil {
		return "", "", stats, err
	}
	if imageStore != nil {
		imgTag = imageStore.RegisterFile(chatID, outPath, "群聊日报海报")
	}
	return outPath, imgTag, stats, nil
}

// RegisterPosterTool 注册手动生成群聊日报海报工具（即便 daily_poster.enabled=false，主人或群友也能随时点名预览）。
func RegisterPosterTool(
	reg *tools.Registry,
	cfg *config.Config,
	llmClient *llm.Client,
	memStore *memory.Store,
	imageStore *tools.ImageIndexStore,
	gw *gateway.OneBotGateway,
	projectRoot string,
	noNapCat bool,
) {
	reg.Register(tools.Spec{
		Name:        "generate_group_poster",
		Description: "统计当前群今天的聊天活跃度、话痨榜与热梗，渲染一张精致的「幽夜月夜群报」竖版海报图片发送到群里。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"title": map[string]any{"type": "string", "description": "可选：群名称或海报标题"},
				"theme": map[string]any{"type": "string", "enum": []string{"gothic", "cream"}, "description": "海报配色主题，默认 gothic（暗夜月光），可选 cream（温暖手账）"},
			},
		},
		Handler: func(ctx context.Context, tc tools.ToolContext, rawArgs string) tools.ToolResult {
			if tc.Mode != "group" {
				return tools.ToolResult{Success: false, Error: "group_only", Content: "群聊日报海报只能在群聊里生成哦。"}
			}
			var args struct {
				Title string `json:"title"`
				Theme string `json:"theme"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			outPath, tag, stats, err := GenerateGroupPoster(
				ctx, cfg, llmClient, memStore, imageStore, projectRoot,
				tc.ChatID, args.Title, args.Theme, 0, true,
			)
			if err != nil {
				log.Printf("[Poster] [%s] 生成群报失败: %v", tc.ChatID, err)
				return tools.ToolResult{Success: false, Error: err.Error(), Content: "渲染今日群报海报失败：" + err.Error()}
			}
			tagNote := ""
			if tag != "" {
				tagNote = "（短索引 " + tag + "）"
			}
			if noNapCat || gw == nil || strings.HasPrefix(tc.ChatID, "webui_sandbox") {
				return tools.ToolResult{Success: true, Content: fmt.Sprintf("（沙盒模式）今日群报海报已生成至 %s%s（今日共 %d 条消息）。", outPath, tagNote, stats.HumanMessages)}
			}
			if err := gw.SendLocalImage(ctx, tc.ChatID, tc.Mode, outPath, 0); err != nil {
				return tools.ToolResult{Success: false, Error: err.Error(), Content: "海报已渲染但发送到 QQ 失败：" + err.Error()}
			}
			return tools.ToolResult{Success: true, Content: fmt.Sprintf("今日月夜群报海报已经画好发到群里啦%s（今日共统计 %d 条群友发言、%d 位活跃成员）！", tagNote, stats.HumanMessages, stats.ActiveSpeakers)}
		},
	})
}
