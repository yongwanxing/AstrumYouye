package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/media"
)

func isInspectableAudioExt(ext string) bool {
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case ".flac", ".wav", ".mp3", ".ogg", ".opus", ".m4a", ".aac", ".amr", ".wma", ".aiff":
		return true
	}
	return false
}

// parseAudioTimeExpr 支持纯秒数 ("150"、"85.5") 或分:秒 ("02:35"、"1:02:05")。
func parseAudioTimeExpr(raw string) (float64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	if v, err := strconv.ParseFloat(s, 64); err == nil && v >= 0 {
		return v, true
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	var total float64
	for _, p := range parts {
		v, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil || v < 0 {
			return 0, false
		}
		total = total*60 + v
	}
	return total, true
}

func formatClockDuration(sec float64) string {
	if sec <= 0 {
		return "0:00"
	}
	total := int(sec + 0.5)
	m := total / 60
	s := total % 60
	return fmt.Sprintf("%d:%02d (%.1fs)", m, s, sec)
}

func findLocalAudioCandidate(projectRoot, query string) (string, error) {
	q := strings.TrimSpace(query)
	if q != "" {
		if full, err := resolveSafeProjectFile(projectRoot, q); err == nil && isInspectableAudioExt(filepath.Ext(full)) {
			return full, nil
		}
	}
	searchDirs := []string{
		filepath.Join(projectRoot, "output", "received_files"),
		filepath.Join(projectRoot, "output", "music"),
		filepath.Join(projectRoot, "workspace"),
	}
	type cand struct {
		path string
		name string
		mod  time.Time
	}
	var cands []cand
	for _, dir := range searchDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !isInspectableAudioExt(filepath.Ext(e.Name())) {
				continue
			}
			if info, err := e.Info(); err == nil && info.Size() > 0 {
				cands = append(cands, cand{
					path: filepath.Join(dir, e.Name()),
					name: e.Name(),
					mod:  info.ModTime(),
				})
			}
		}
	}
	if len(cands) == 0 {
		return "", fmt.Errorf("本地暂未找到已保存的音频文件（请先在群里发送或引用音频文件）")
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].mod.After(cands[j].mod) })
	if q == "" {
		return cands[0].path, nil
	}
	lowQ := strings.ToLower(q)
	baseQ := strings.ToLower(filepath.Base(q))
	for _, c := range cands {
		lowN := strings.ToLower(c.name)
		if strings.Contains(lowN, lowQ) || (baseQ != "" && strings.Contains(lowN, baseQ)) {
			return c.path, nil
		}
	}
	return "", fmt.Errorf("在最近保存的音频中没有找到匹配「%s」的文件（最近文件是 %s）", q, cands[0].name)
}

func listRecentLocalAudioNames(projectRoot string, limit int) []string {
	if limit <= 0 {
		limit = 5
	}
	dir := filepath.Join(projectRoot, "output", "received_files")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	type item struct {
		name string
		mod  time.Time
	}
	var list []item
	for _, e := range entries {
		if e.IsDir() || !isInspectableAudioExt(filepath.Ext(e.Name())) {
			continue
		}
		if info, err := e.Info(); err == nil && info.Size() > 0 {
			list = append(list, item{name: e.Name(), mod: info.ModTime()})
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].mod.After(list[j].mod) })
	var out []string
	for i := 0; i < len(list) && i < limit; i++ {
		out = append(out, list[i].name)
	}
	return out
}

func registerAudioInspectTool(reg *Registry, deps ActionDeps) {
	reg.Register(Spec{
		Name:        "inspect_audio",
		Description: "高保真精细聆听本地已收到的音频/歌曲/混音作品（自动匹配最近发送的文件或按路径/歌名查找），默认听全曲(full)，也支持无损截取末尾(tail)/开头(head)/指定区间(range)，或用 compare_file 把两版混音同场 A/B 盲听对比！仅当用户追问具体的混音优缺点、某一段/尾音处理、重新核实听感、或对比两个音频版本时调用；如果刚入站的新歌已附带详尽精听解析且无进一步精细追问，无需重复调用。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"file_path":    map[string]any{"type": "string", "description": "可选：本地音频路径（如 output/received_files/...）或文件名关键词（如 鹿乃、星徊）；留空默认取最近收到的一首音频"},
				"compare_file": map[string]any{"type": "string", "description": "可选：用于 A/B 对比的第二份本地音频路径或关键词（可传与上一版对比）。留空则只听单首"},
				"mode": map[string]any{
					"type":        "string",
					"enum":        []string{"full", "tail", "head", "range"},
					"description": "听音范围：full=高保真听全曲（默认，评价整首或混音优缺点必选）；tail=只听最后 N 秒（查最后一句/尾音延迟混响首选）；head=只听前 N 秒；range=指定 start~end 区间",
				},
				"seconds":  map[string]any{"type": "number", "description": "当 mode=tail 或 head 时截取的秒数（默认 35 秒，最大 90 秒）"},
				"start":    map[string]any{"type": "string", "description": "当 mode=range 时起始时间（如 \"1:20\" 或 \"80\"）"},
				"end":      map[string]any{"type": "string", "description": "当 mode=range 时结束时间（如 \"2:05\" 或 \"125\"）"},
				"question": map[string]any{"type": "string", "description": "具体要仔细鉴别听出来的问题（如：评价全曲人声与伴奏混音比例与优缺点 / 最后一句人声是不是加了延迟或大混响 / 对比新版与旧版差异）"},
			},
			"required": []string{"question"},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			return runInspectAudio(ctx, deps, tc, rawArgs)
		},
	})
}

func loadAudioModeBytes(ctx context.Context, targetPath, mode, startExpr, endExpr string, secs float64, maxBytes int64) (audioBytes []byte, audioMime, rangeLabel string, stats media.AudioStats, err error) {
	stats = media.ProbeAudioStats(ctx, targetPath)
	switch mode {
	case "tail":
		var segStart, segDur float64
		if stats.DurationSec > 0 {
			if secs > stats.DurationSec {
				secs = stats.DurationSec
			}
			segStart = stats.DurationSec - secs
			if segStart < 0 {
				segStart = 0
			}
			segDur = stats.DurationSec - segStart
			rangeLabel = fmt.Sprintf("结尾最后 %.0f 秒 (%s ~ %s)", segDur, formatClockDuration(segStart), formatClockDuration(stats.DurationSec))
		} else {
			segStart = 0
			segDur = secs
			rangeLabel = fmt.Sprintf("音频尾段 %.0f 秒", segDur)
		}
		audioBytes, audioMime, stats, err = media.ExtractAudioSegmentForLLM(ctx, targetPath, segStart, segDur, maxBytes)
	case "head":
		segDur := secs
		if stats.DurationSec > 0 && segDur > stats.DurationSec {
			segDur = stats.DurationSec
		}
		rangeLabel = fmt.Sprintf("开头 0:00 ~ %s", formatClockDuration(segDur))
		audioBytes, audioMime, stats, err = media.ExtractAudioSegmentForLLM(ctx, targetPath, 0, segDur, maxBytes)
	case "range":
		stSec, ok1 := parseAudioTimeExpr(startExpr)
		edSec, ok2 := parseAudioTimeExpr(endExpr)
		if !ok1 {
			stSec = 0
		}
		segDur := secs
		if ok2 && edSec > stSec {
			segDur = edSec - stSec
		}
		if segDur > 120 {
			segDur = 120
		}
		rangeLabel = fmt.Sprintf("指定片段 %s ~ %s", formatClockDuration(stSec), formatClockDuration(stSec+segDur))
		audioBytes, audioMime, stats, err = media.ExtractAudioSegmentForLLM(ctx, targetPath, stSec, segDur, maxBytes)
	default: // full
		rangeLabel = fmt.Sprintf("全曲高保真 (总长 %s)", formatClockDuration(stats.DurationSec))
		audioBytes, audioMime, err = media.PrepareAudioFileForLLM(ctx, targetPath, "", maxBytes)
		if err == nil {
			stats.PeakDB, stats.MeanDB = media.MeasureAudioSegmentLoudness(ctx, targetPath, 0, 0)
		}
	}
	return
}

func runInspectAudio(ctx context.Context, deps ActionDeps, _ ToolContext, rawArgs string) ToolResult {
	var args struct {
		FilePath    string  `json:"file_path"`
		CompareFile string  `json:"compare_file"`
		Mode        string  `json:"mode"`
		Seconds     float64 `json:"seconds"`
		Start       string  `json:"start"`
		End         string  `json:"end"`
		Question    string  `json:"question"`
	}
	_ = json.Unmarshal([]byte(rawArgs), &args)

	targetPath, err := findLocalAudioCandidate(deps.ProjectRoot, args.FilePath)
	if err != nil {
		recent := listRecentLocalAudioNames(deps.ProjectRoot, 5)
		if len(recent) > 0 {
			return ToolResult{Success: false, Error: "audio_not_found", Content: err.Error() + "\n最近收到的本地音频：" + strings.Join(recent, "、")}
		}
		return ToolResult{Success: false, Error: "audio_not_found", Content: err.Error()}
	}
	st, statErr := os.Stat(targetPath)
	if statErr != nil || st.IsDir() || st.Size() <= 0 {
		return ToolResult{Success: false, Error: "audio_unreadable", Content: "无法读取音频文件"}
	}

	maxMB := 18
	if deps.Config != nil && deps.Config.Model.NativeMediaMaxMB > 0 {
		maxMB = deps.Config.Model.NativeMediaMaxMB
	}
	maxBytes := int64(maxMB) * 1024 * 1024

	mode := strings.ToLower(strings.TrimSpace(args.Mode))
	if mode == "" {
		if args.Start != "" || args.End != "" {
			mode = "range"
		} else {
			mode = "full"
		}
	}
	secs := args.Seconds
	if secs <= 0 {
		secs = 35
	}
	if secs > 90 {
		secs = 90
	}

	var route config.ModelRoute
	if deps.Config != nil {
		primary, backup := deps.Config.PrimaryAndBackupRoutes()
		route = primary
		if deps.Config.ActiveProfile() == "backup" && backup.Model != "" {
			route = backup
		}
	}
	if !route.Capabilities.NativeAudio && deps.Config != nil {
		primary, _ := deps.Config.PrimaryAndBackupRoutes()
		if primary.Capabilities.NativeAudio {
			route = primary
		}
	}

	analyzer := media.NewVisionFallbackAnalyzer(deps.Config)
	q := strings.TrimSpace(args.Question)
	if q == "" {
		q = "请精细聆听这段音频的演唱咬字、人声与伴奏比例、混响延迟、立体声声场及尾奏处理细节。"
	}

	// 双音频同场 A/B 对比模式
	if cmpQ := strings.TrimSpace(args.CompareFile); cmpQ != "" {
		comparePath, cErr := findLocalAudioCandidate(deps.ProjectRoot, cmpQ)
		if cErr != nil {
			return ToolResult{Success: false, Error: "compare_audio_not_found", Content: "未找到对比音频：" + cErr.Error()}
		}
		perMax := maxBytes / 2
		b1, m1, rl1, st1, e1 := loadAudioModeBytes(ctx, targetPath, mode, args.Start, args.End, secs, perMax)
		if e1 != nil {
			return ToolResult{Success: false, Error: e1.Error(), Content: "加载主音频失败：" + e1.Error()}
		}
		b2, m2, rl2, st2, e2 := loadAudioModeBytes(ctx, comparePath, mode, args.Start, args.End, secs, perMax)
		if e2 != nil {
			return ToolResult{Success: false, Error: e2.Error(), Content: "加载对比音频失败：" + e2.Error()}
		}
		cmpText, ch, cErr2 := analyzer.AnalyzeAudioCompare(ctx, []media.AudioCompareEntry{
			{Label: filepath.Base(targetPath) + " (" + rl1 + ")", Mime: m1, Data: b1},
			{Label: filepath.Base(comparePath) + " (" + rl2 + ")", Mime: m2, Data: b2},
		}, route, q)
		if cErr2 != nil {
			return ToolResult{Success: false, Error: cErr2.Error(), Content: "A/B 对比精听失败：" + cErr2.Error()}
		}
		return ToolResult{
			Success: true,
			Content: fmt.Sprintf(
				"【双音频 A/B 盲听级对比结果】（渠道=%s）\n"+
					"- 音频 A：%s | %s | 峰值=%s 均响=%s\n"+
					"- 音频 B：%s | %s | 峰值=%s 均响=%s\n"+
					"【对比结论】\n%s",
				ch,
				filepath.Base(targetPath), rl1, st1.PeakDB, st1.MeanDB,
				filepath.Base(comparePath), rl2, st2.PeakDB, st2.MeanDB,
				cmpText,
			),
		}
	}

	audioBytes, audioMime, rangeLabel, stats, err := loadAudioModeBytes(ctx, targetPath, mode, args.Start, args.End, secs, maxBytes)
	if err != nil {
		return ToolResult{Success: false, Error: err.Error(), Content: "提取高保真音频失败：" + err.Error()}
	}
	if len(audioBytes) == 0 {
		return ToolResult{Success: false, Error: "empty_audio", Content: "提取后的音频数据为空"}
	}

	enrichedQ := fmt.Sprintf("[%s | %s] %s", filepath.Base(targetPath), rangeLabel, q)
	desc, ch, aErr := analyzer.AnalyzeMediaWithQuestion(ctx, media.MediaItem{
		Kind: "audio",
		Path: targetPath,
		Mime: audioMime,
		Data: audioBytes,
	}, route, enrichedQ)
	if aErr != nil {
		return ToolResult{Success: false, Error: aErr.Error(), Content: "多模态精听失败：" + aErr.Error()}
	}

	var lines []string
	lines = append(lines, fmt.Sprintf("【音频高保真精听结果】文件：%s", filepath.Base(targetPath)))
	lines = append(lines, fmt.Sprintf("监听片段：%s（送听格式=%s，体积=%.2f MB，渠道=%s）",
		rangeLabel, audioMime, float64(len(audioBytes))/(1024*1024), ch))
	var tech []string
	if stats.DurationSec > 0 {
		tech = append(tech, "总时长="+formatClockDuration(stats.DurationSec))
	}
	if stats.SampleRate > 0 {
		tech = append(tech, fmt.Sprintf("采样率=%dHz", stats.SampleRate))
	}
	if stats.Channels > 0 {
		tech = append(tech, fmt.Sprintf("声道=%dch", stats.Channels))
	}
	if stats.Codec != "" {
		tech = append(tech, "编码="+stats.Codec)
	}
	if stats.PeakDB != "" {
		tech = append(tech, "片段峰值="+stats.PeakDB)
	}
	if stats.MeanDB != "" {
		tech = append(tech, "片段平均响度="+stats.MeanDB)
	}
	if len(tech) > 0 {
		lines = append(lines, "工程参数："+strings.Join(tech, " | "))
	}
	lines = append(lines, "【细听结论】\n"+desc)
	return ToolResult{Success: true, Content: strings.Join(lines, "\n")}
}
