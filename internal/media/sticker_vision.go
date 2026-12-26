package media

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
)

// StickerAnalysis 表示视觉模型对单张表情包的结构化打标结果。
type StickerAnalysis struct {
	Description    string   `json:"description"`
	Emotion        string   `json:"emotion"`
	UsageScenarios []string `json:"usage_scenarios"`
	Tags           []string `json:"tags"`
}

var defaultStickerEmotionChoices = []string{
	"撒娇", "吐槽", "无语", "生气", "开心", "委屈", "调情", "震惊", "摸鱼", "高冷", "抽象", "群内梗", "中性",
}

// DetectStickerImageFormat 通过文件魔数与文件名校验支持的表情包图片格式。
func DetectStickerImageFormat(data []byte, filename string) (ext string, mime string, ok bool) {
	if len(data) == 0 {
		return "", "", false
	}
	detected := http.DetectContentType(data)
	switch detected {
	case "image/png":
		return ".png", "image/png", true
	case "image/jpeg":
		if strings.EqualFold(filepath.Ext(filename), ".jpeg") {
			return ".jpeg", "image/jpeg", true
		}
		return ".jpg", "image/jpeg", true
	case "image/gif":
		return ".gif", "image/gif", true
	case "image/webp":
		return ".webp", "image/webp", true
	}
	return "", "", false
}

func buildStickerAnalysisPrompt(emotions []string) string {
	seen := map[string]bool{}
	choices := make([]string, 0, len(emotions)+len(defaultStickerEmotionChoices))
	for _, raw := range emotions {
		if e := strings.TrimSpace(raw); e != "" && !seen[e] {
			seen[e] = true
			choices = append(choices, e)
		}
	}
	if len(choices) == 0 {
		for _, e := range defaultStickerEmotionChoices {
			seen[e] = true
			choices = append(choices, e)
		}
	}

	baseSet := map[string]bool{}
	for _, e := range defaultStickerEmotionChoices {
		baseSet[e] = true
	}
	var custom []string
	for _, e := range choices {
		if !baseSet[e] {
			custom = append(custom, e)
		}
	}

	prompt := fmt.Sprintf(`你是一个专业的QQ表情包语义专家。请严格按照JSON格式分析下面这张表情包，只输出合法JSON，不要任何额外文字。

{
  "description": "一句话核心描述（15-25字，包含动作、表情、意图）",
  "emotion": "主要情绪（必须从以下选择一个）：%s",
  "usage_scenarios": ["适合场景1", "适合场景2"],
  "tags": ["标签1", "标签2", "标签3"]
}

## 情绪判定规则（按画面和文字的真实意图，不要只看表面）
- 害羞、脸红、慌乱、扭捏、求关注、比心、凑近索要 → 撒娇
- 委屈巴巴、被欺负、想哭、抱怨、求安慰 → 委屈
- 攻击、威胁、愤怒、骂人、指人发火 → 生气
- 嫌弃、无奈、沉默、翻白眼、撇嘴、生无可恋 → 无语
- 嘲讽、调侃、阴阳怪气、diss 对方 → 吐槽
- 震惊、懵、瞳孔地震、大脑宕机 → 震惊
- 躺平、下班、偷懒、吃瓜看戏、摆烂 → 摸鱼
- 开心、庆祝、甜笑、欢呼、治愈 → 开心
- 撩拨、暧昧、坏笑调情 → 调情
- 冷淡、高冷、不理人 → 高冷
- 无厘头、抽象梗、离谱 → 抽象
- 群内黑话/内部梗 → 群内梗
- 实在判断不了 → 中性`, strings.Join(choices, "、"))

	if len(custom) > 0 {
		prompt += "\n\n## 用户自定义情绪（以上内置分类都不贴切时才用）\n"
		for _, c := range custom {
			prompt += "- " + c + "\n"
		}
	}
	prompt += "\n\n请直接看图进行分析。"
	return prompt
}

func stripJSONCodeFence(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.Index(s, "```json"); idx >= 0 {
		s = s[idx+len("```json"):]
		if end := strings.Index(s, "```"); end >= 0 {
			s = s[:end]
		}
	} else if idx := strings.Index(s, "```"); idx >= 0 {
		s = s[idx+len("```"):]
		if end := strings.Index(s, "```"); end >= 0 {
			s = s[:end]
		}
	}
	s = strings.TrimSpace(s)
	if l := strings.IndexByte(s, '{'); l >= 0 {
		if r := strings.LastIndexByte(s, '}'); r > l {
			s = s[l : r+1]
		}
	}
	return strings.TrimSpace(s)
}

func normalizeStickerEmotion(raw string, allowed []string) string {
	val := strings.TrimSpace(raw)
	if val == "" {
		return "中性"
	}
	pool := allowed
	if len(pool) == 0 {
		pool = defaultStickerEmotionChoices
	}
	for _, e := range pool {
		if e == val {
			return e
		}
	}
	for _, e := range pool {
		if e != "" && (strings.Contains(val, e) || strings.Contains(e, val)) {
			return e
		}
	}
	return "中性"
}

func cleanStickerStringSlice(items []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(items))
	for _, it := range items {
		t := strings.TrimSpace(it)
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

func parseStickerAnalysisJSON(raw string, emotions []string) (StickerAnalysis, error) {
	cleaned := stripJSONCodeFence(raw)
	if cleaned == "" {
		return StickerAnalysis{}, fmt.Errorf("视觉模型未返回 JSON")
	}
	var parsed StickerAnalysis
	if err := json.Unmarshal([]byte(cleaned), &parsed); err != nil {
		return StickerAnalysis{}, fmt.Errorf("解析打标 JSON 失败: %w", err)
	}
	parsed.Description = strings.TrimSpace(parsed.Description)
	if parsed.Description == "" {
		return StickerAnalysis{}, fmt.Errorf("视觉模型返回描述为空")
	}
	parsed.Emotion = normalizeStickerEmotion(parsed.Emotion, emotions)
	parsed.Tags = cleanStickerStringSlice(parsed.Tags)
	parsed.UsageScenarios = cleanStickerStringSlice(parsed.UsageScenarios)
	return parsed, nil
}

// AnalyzeStickerMeta 调用专用视觉模型（或具备原生视觉能力的主/备模型）自动为上传的表情包打标。
func (a *VisionFallbackAnalyzer) AnalyzeStickerMeta(ctx context.Context, imgBytes []byte, mime string, emotions []string) (StickerAnalysis, error) {
	if a == nil || a.cfg == nil {
		return StickerAnalysis{}, fmt.Errorf("未加载配置，无法调用视觉模型")
	}
	if len(imgBytes) == 0 {
		return StickerAnalysis{}, fmt.Errorf("图片内容为空")
	}
	if strings.TrimSpace(mime) == "" {
		mime = "image/jpeg"
	}
	prompt := buildStickerAnalysisPrompt(emotions)
	dataURL := fmt.Sprintf("data:%s;base64,%s", mime, base64.StdEncoding.EncodeToString(imgBytes))

	var lastErr error
	tryOpenAI := func(baseURL, apiKey, model string) (StickerAnalysis, error) {
		raw, err := callOpenAIParts(ctx, a.client, baseURL, apiKey, model, []map[string]any{
			{"type": "image_url", "image_url": map[string]any{"url": dataURL}},
			{"type": "text", "text": prompt},
		})
		if err != nil {
			return StickerAnalysis{}, err
		}
		return parseStickerAnalysisJSON(raw, emotions)
	}

	// 1. 优先走独立视觉模型通道（与原版 VISION_MODEL 保持一致）
	apiCfg := a.cfg.GetAPIConfig()
	modelCfg := a.cfg.GetModelConfig()
	vURL := strings.TrimRight(strings.TrimSpace(apiCfg.ImageProcessURL), "/")
	vKey := strings.TrimSpace(apiCfg.ImageProcessAPIKey)
	vModel := strings.TrimSpace(modelCfg.Vision)
	if vURL != "" && vKey != "" && vModel != "" {
		res, err := tryOpenAI(vURL, vKey, vModel)
		if err == nil {
			return res, nil
		}
		lastErr = err
	}

	// 2. 兜底走主/备路线中开启了 NativeVision 的多模态通道
	primary, backup := a.cfg.PrimaryAndBackupRoutes()
	for _, route := range []struct {
		url, key, model string
		vision          bool
	}{
		{primary.BaseURL, primary.APIKey, primary.Model, primary.Capabilities.NativeVision},
		{backup.BaseURL, backup.APIKey, backup.Model, backup.Capabilities.NativeVision},
	} {
		if !route.vision || strings.TrimSpace(route.url) == "" || strings.TrimSpace(route.key) == "" || strings.TrimSpace(route.model) == "" {
			continue
		}
		if strings.Contains(strings.ToLower(route.model), "gemini") {
			if raw, err := callGeminiV1BetaInline(ctx, a.client, route.url, route.key, route.model, mime, imgBytes, prompt); err == nil {
				if parsed, pErr := parseStickerAnalysisJSON(raw, emotions); pErr == nil {
					return parsed, nil
				} else {
					lastErr = pErr
				}
			} else {
				lastErr = err
			}
		}
		if res, err := tryOpenAI(route.url, route.key, route.model); err == nil {
			return res, nil
		} else {
			lastErr = err
		}
	}

	if lastErr == nil {
		return StickerAnalysis{}, fmt.Errorf("未配置可用的视觉模型（请检查 image_process_url / vision 或主线原生视觉配置）")
	}
	return StickerAnalysis{}, lastErr
}
