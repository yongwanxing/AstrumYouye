package media

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"strings"
	"sync"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/llm"
)

// ImageItem 表示待路由的一张图片（来自群聊/私聊当前轮或历史轮）。
type ImageItem struct {
	Index  string
	Hash   string
	Data   []byte
	Mime   string
	IsMeme bool
}

// MediaItem 表示待路由的音频或短视频附件。
type MediaItem struct {
	Kind string // "audio" | "video"
	Path string
	Mime string
	Data []byte
}

// TurnMedia 关联到某条 user 消息索引的附件集合。
type TurnMedia struct {
	MessageIndex int
	Images       []ImageItem
	Media        []MediaItem
}

// Analyzer 定义非全模态线路按需触发的二次解析回调（图片视觉转写、语音 ASR、短视频抽帧+音轨解析）。
type Analyzer interface {
	LookupImageCache(hash string) (string, bool)
	DescribeImage(ctx context.Context, img ImageItem) (string, error)
	TranscribeAudio(ctx context.Context, item MediaItem) (string, error)
	AnalyzeVideo(ctx context.Context, item MediaItem) (string, error)
}

// Router 按当前激活线路的能力位自动路由：
// - Gemini（全模态）：图/音/视频全原生直传（逆序分配 image_budget 优先保当前轮）；
// - DeepSeek（原生识图、无原生音视频）：图片原生直传，仅音视频按需二次解析；
// - 纯文本模型：图片优先读哈希缓存，未命中则并发转写。
type Router struct {
	mu           sync.RWMutex
	MaxImages    int
	HistoryTurns int
	Analyzer     Analyzer
}

func NewRouter(maxImages, historyTurns int, analyzer Analyzer) *Router {
	if maxImages <= 0 {
		maxImages = 12
	}
	if historyTurns <= 0 {
		historyTurns = 4
	}
	return &Router{
		MaxImages:    maxImages,
		HistoryTurns: historyTurns,
		Analyzer:     analyzer,
	}
}

// UpdateLimits 线程安全热更新单轮最多直传图片数与历史图保留轮次（无需重启）。
func (r *Router) UpdateLimits(maxImages, historyTurns int) {
	if r == nil {
		return
	}
	if maxImages <= 0 {
		maxImages = 12
	}
	if historyTurns <= 0 {
		historyTurns = 4
	}
	r.mu.Lock()
	r.MaxImages = maxImages
	r.HistoryTurns = historyTurns
	r.mu.Unlock()
}

// ApplyCapabilities 把附件按 caps 注入到 messages 副本中（绝不修改原切片）。
func (r *Router) ApplyCapabilities(
	ctx context.Context,
	messages []llm.ChatMessage,
	turns []TurnMedia,
	caps config.ModelCapabilities,
) []llm.ChatMessage {
	out := make([]llm.ChatMessage, len(messages))
	copy(out, messages)
	if len(turns) == 0 {
		return out
	}

	r.mu.RLock()
	maxImages := r.MaxImages
	historyTurns := r.HistoryTurns
	r.mu.RUnlock()

	// 只保留最近 HistoryTurns 个含图/媒体的轮次
	allowed := map[int]TurnMedia{}
	start := 0
	if len(turns) > historyTurns {
		start = len(turns) - historyTurns
	}
	for _, t := range turns[start:] {
		if t.MessageIndex >= 0 && t.MessageIndex < len(out) {
			allowed[t.MessageIndex] = t
		}
	}

	// 逆序分配 image_budget：最新一轮优先占满高清原生视觉槽位，绝不被历史旧图挤占
	budget := maxImages
	for pos := len(out) - 1; pos >= 0; pos-- {
		tm, ok := allowed[pos]
		if !ok {
			continue
		}
		rendered, remaining := r.renderTurn(ctx, out[pos], tm, caps, budget)
		out[pos] = rendered
		budget = remaining
	}
	return out
}

func (r *Router) renderTurn(
	ctx context.Context,
	msg llm.ChatMessage,
	tm TurnMedia,
	caps config.ModelCapabilities,
	budget int,
) (llm.ChatMessage, int) {
	baseText, _ := msg.Content.(string)
	blocks := []map[string]any{{"type": "text", "text": baseText}}

	type ocrJob struct {
		slot int
		img  ImageItem
	}
	descSlots := make([]string, 0, len(tm.Images))
	var ocrJobs []ocrJob

	for _, img := range tm.Images {
		if len(img.Data) == 0 {
			descSlots = append(descSlots, "[图片已过期]")
			continue
		}
		if caps.NativeVision && budget > 0 {
			mime := img.Mime
			if mime == "" {
				mime = "image/jpeg"
			}
			sendData, sendMime := compressImageForVision(img.Data, mime, 1280, 82)
			b64 := base64.StdEncoding.EncodeToString(sendData)
			blocks = append(blocks, map[string]any{
				"type": "image_url",
				"image_url": map[string]any{
					"url": fmt.Sprintf("data:%s;base64,%s", sendMime, b64),
				},
			})
			budget--
			continue
		}
		// 需要二次视觉转写：先查本地哈希缓存，未命中则入并发队列
		if r.Analyzer != nil && img.Hash != "" {
			if cached, hit := r.Analyzer.LookupImageCache(img.Hash); hit && cached != "" {
				descSlots = append(descSlots, formatImageDesc(cached, img))
				continue
			}
		}
		slot := len(descSlots)
		descSlots = append(descSlots, "")
		ocrJobs = append(ocrJobs, ocrJob{slot: slot, img: img})
	}

	// 并发执行所有未命中缓存的图片转写，保持原顺序
	if len(ocrJobs) > 0 {
		var wg sync.WaitGroup
		for _, job := range ocrJobs {
			wg.Add(1)
			go func(j ocrJob) {
				defer wg.Done()
				desc := "未知图片"
				if r.Analyzer != nil {
					if d, err := r.Analyzer.DescribeImage(ctx, j.img); err == nil && strings.TrimSpace(d) != "" {
						desc = strings.TrimSpace(d)
					}
				}
				descSlots[j.slot] = formatImageDesc(desc, j.img)
			}(job)
		}
		wg.Wait()
	}

	// 音频与短视频按能力位路由：支持原生则直传，否则并发走二次解析
	var mediaNotes []string
	var mediaMu sync.Mutex
	var mwg sync.WaitGroup
	for _, m := range tm.Media {
		kind := strings.ToLower(m.Kind)
		if kind == "audio" && caps.NativeAudio && len(m.Data) > 0 {
			mime := m.Mime
			if mime == "" {
				mime = "audio/mp3"
			}
			blocks = append(blocks, map[string]any{
				"type": "input_audio",
				"input_audio": map[string]any{
					"data":   base64.StdEncoding.EncodeToString(m.Data),
					"format": strings.TrimPrefix(mime, "audio/"),
				},
			})
			continue
		}
		if kind == "video" && caps.NativeVideo && len(m.Data) > 0 {
			mime := m.Mime
			if mime == "" {
				mime = "video/mp4"
			}
			blocks = append(blocks, map[string]any{
				"type": "image_url",
				"image_url": map[string]any{
					"url": fmt.Sprintf("data:%s;base64,%s", mime, base64.StdEncoding.EncodeToString(m.Data)),
				},
			})
			continue
		}
		// 非原生线路（例如 DeepSeek）：二次解析转文字
		if r.Analyzer == nil {
			continue
		}
		mwg.Add(1)
		go func(item MediaItem, k string) {
			defer mwg.Done()
			var note string
			if k == "audio" {
				if txt, err := r.Analyzer.TranscribeAudio(ctx, item); err == nil && strings.TrimSpace(txt) != "" {
					note = "[语音识别（二次解析）]\n" + strings.TrimSpace(txt)
				}
			} else if k == "video" {
				if txt, err := r.Analyzer.AnalyzeVideo(ctx, item); err == nil && strings.TrimSpace(txt) != "" {
					note = "[视频识别（二次解析）]\n" + strings.TrimSpace(txt)
				}
			}
			if note != "" {
				mediaMu.Lock()
				mediaNotes = append(mediaNotes, note)
				mediaMu.Unlock()
			}
		}(m, kind)
	}
	mwg.Wait()

	var extras []string
	for _, d := range descSlots {
		if d != "" {
			extras = append(extras, d)
		}
	}
	extraText := strings.Join(extras, " ")
	if len(mediaNotes) > 0 {
		if extraText != "" {
			extraText += "\n" + strings.Join(mediaNotes, "\n")
		} else {
			extraText = strings.Join(mediaNotes, "\n")
		}
	}

	if len(blocks) > 1 {
		if extraText != "" {
			blocks[0]["text"] = strings.TrimSpace(baseText + " " + extraText)
		}
		msg.Content = blocks
	} else if extraText != "" {
		msg.Content = strings.TrimSpace(baseText + " " + extraText)
	}
	return msg, budget
}

func formatImageDesc(desc string, img ImageItem) string {
	idxTag := ""
	if img.Index != "" {
		idxTag = "[img:" + img.Index + "]"
	}
	if img.IsMeme {
		return fmt.Sprintf("[表情画面:%s]%s（仅画面描述，不含情绪结论；情绪请结合最近聊天上下文判断）", desc, idxTag)
	}
	return fmt.Sprintf("[图片:%s]%s", desc, idxTag)
}

// compressImageForVision 纯 Go 轻量压缩超大截图/高清原图（>220KB 时缩放到 maxEdge 并转 JPEG q82），
// 大幅降低发往视觉模型的请求体积与首字延迟，同时保持清晰度（动图 GIF 或解码失败则原样返回）。
func compressImageForVision(data []byte, mime string, maxEdge, quality int) ([]byte, string) {
	if len(data) <= 220*1024 || strings.EqualFold(mime, "image/gif") {
		return data, mime
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return data, mime
	}
	bounds := src.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return data, mime
	}
	dst := src
	if maxEdge > 0 && (w > maxEdge || h > maxEdge) {
		nw, nh := w, h
		if w >= h {
			nw = maxEdge
			nh = h * maxEdge / w
		} else {
			nh = maxEdge
			nw = w * maxEdge / h
		}
		if nw < 1 {
			nw = 1
		}
		if nh < 1 {
			nh = 1
		}
		scaled := image.NewRGBA(image.Rect(0, 0, nw, nh))
		for y := 0; y < nh; y++ {
			sy := bounds.Min.Y + y*h/nh
			for x := 0; x < nw; x++ {
				sx := bounds.Min.X + x*w/nw
				scaled.Set(x, y, src.At(sx, sy))
			}
		}
		dst = scaled
	}
	var buf bytes.Buffer
	if quality <= 0 || quality > 95 {
		quality = 82
	}
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: quality}); err != nil {
		return data, mime
	}
	if buf.Len() > 0 && buf.Len() < len(data) {
		return buf.Bytes(), "image/jpeg"
	}
	return data, mime
}
