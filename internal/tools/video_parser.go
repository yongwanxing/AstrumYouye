package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wujunwei928/parse-video/parser"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/llm"
	"AstrumYouye/internal/media"
)

const (
	parsedMediaKeepFiles     = 12
	parsedImageMaxBytes      = 6 * 1024 * 1024
	parsedVideoDownloadMaxMB = 150
	parsedMaxGalleryAnalyze  = 4
	parsedMaxGallerySend     = 3
)

var shareURLFindRe = regexp.MustCompile(`https?://[^\s"'<>\]】）)]+`)

// RegisterVideoParserTools 注册基于纯 Go `wujunwei928/parse-video` 的 23 平台短视频/图文解析与多模态内容解读工具，
// 当抖音直连遇 TLS/403 风控时，自动降级调用本机真实无头 Chrome（零第三方）加载自有 Cookie 读取公开页。
func RegisterVideoParserTools(reg *Registry, deps ActionDeps, browser *BrowserController) {
	reg.Register(Spec{
		Name:        "parse_video_link",
		Description: "解析抖音、小红书、B站、快手、微博、西瓜、皮皮虾、X(Twitter) 等 20+ 平台的短视频/中长视频/图文分享口令或链接，提取作者、完整文案、图集与无水印视频直链；默认自动下载图文或视频（≤18MB 原片直喂，18~150MB 自动按时长智能降帧压制）做完整画面与声音多模态解读，可选直接把高清原版无水印视频或图集发到当前聊天。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"input":      map[string]any{"type": "string", "description": "短视频/图文的分享链接或整段分享口令（如抖音/小红书复制的整段文案）"},
				"analyze":    map[string]any{"type": "boolean", "description": "是否自动下载图片/短视频做多模态画面与内容总结，默认 true"},
				"send_media": map[string]any{"type": "boolean", "description": "是否把解析到的无水印视频或图集图片直接发到当前聊天，默认 false（仅用户明确要求发送时传 true）"},
			},
			"required": []string{"input"},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			return runParseVideoLink(ctx, deps, browser, tc, rawArgs)
		},
	})
}

func runParseVideoLink(ctx context.Context, deps ActionDeps, browser *BrowserController, tc ToolContext, rawArgs string) ToolResult {
	var args struct {
		Input     string `json:"input"`
		URL       string `json:"url"`
		Analyze   *bool  `json:"analyze"`
		SendMedia bool   `json:"send_media"`
	}
	_ = json.Unmarshal([]byte(rawArgs), &args)
	rawInput := strings.TrimSpace(args.Input)
	if rawInput == "" {
		rawInput = strings.TrimSpace(args.URL)
	}
	if rawInput == "" {
		return ToolResult{Success: false, Error: "missing_input", Content: "请提供要解析的短视频/图文分享链接或分享口令"}
	}

	// SSRF 预校验：从分享口令中抽出所有 URL，拒绝本机/内网地址
	urls := shareURLFindRe.FindAllString(rawInput, 5)
	if len(urls) == 0 {
		return ToolResult{Success: false, Error: "no_url_found", Content: "未在输入内容中找到有效的 http/https 分享链接"}
	}
	for _, u := range urls {
		if err := ValidateBrowserURL(u); err != nil {
			return ToolResult{Success: false, Error: "ssrf_blocked", Content: "拒绝解析受限链接：" + err.Error()}
		}
	}

	// 自动展开 B 站全系短链（bili2233.cn / bili22.cn / bili33.cn / bili23.cn / acg.tv / b23.tv）及通用短链为标准长链
	if expandedInput, expandedURLs := expandShortShareURLs(ctx, rawInput, urls); expandedInput != rawInput {
		log.Printf("[VideoParser] [%s] 已展开短链 -> %v", tc.ChatID, expandedURLs)
		rawInput = expandedInput
		urls = expandedURLs
	}

	// 自动热加载 configs/douyin_cookie.txt；若未手工填写，则自动申领/续期匿名访客 ttwid（12h 缓存）
	manualDouyin := loadVideoParserCookies(deps.ProjectRoot)
	usedAutoTTWID := false
	if !manualDouyin && isDouyinShareText(rawInput) {
		if ensureAutoDouyinCookie(ctx, deps.ProjectRoot, false) {
			usedAutoTTWID = true
		}
	}

	// 在带超时保护的 goroutine 中调用 parse-video 解析（若自动 ttwid 首次失败则自动刷新重领并重试 1 次）
	parseOnce := func() (*parser.VideoParseInfo, error) {
		type parseResp struct {
			info *parser.VideoParseInfo
			err  error
		}
		ch := make(chan parseResp, 1)
		go func() {
			info, err := parser.ParseVideoShareUrlByRegexp(rawInput)
			ch <- parseResp{info: info, err: err}
		}()
		select {
		case r := <-ch:
			return r.info, r.err
		case <-time.After(20 * time.Second):
			return nil, fmt.Errorf("parse_timeout")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	info, err := parseOnce()
	if err != nil && usedAutoTTWID && err.Error() != "parse_timeout" && ctx.Err() == nil {
		log.Printf("[VideoParser] [%s] 首次解析失败(%v)，自动重领抖音访客 ttwid 重试一次", tc.ChatID, err)
		if ensureAutoDouyinCookie(ctx, deps.ProjectRoot, true) {
			info, err = parseOnce()
		}
	}
	var fallbackErr error
	if err != nil {
		if ctx.Err() != nil {
			return ToolResult{Success: false, Error: "canceled", Content: "解析任务已取消"}
		}
		// 抖音直连 Go TLS 被 403/拦截时，自动降级用本机真实 Chrome（国内直连 + 用户自有 Cookie，零第三方）打开作品页提取
		if isDouyinShareText(rawInput) && browser != nil {
			log.Printf("[VideoParser] [%s] 抖音直连解析失败(%v)，自动切换本机真实 Chrome 兜底读取", tc.ChatID, err)
			domRes, bErr := browser.ExtractDouyinPage(ctx, urls[0], os.Getenv("PARSE_VIDEO_DOUYIN_COOKIE"))
			if bErr == nil {
				if domRes.BlockedReason != "" {
					log.Printf("[VideoParser] [%s] 真实 Chrome 仍被抖音拦截: %s", tc.ChatID, domRes.BlockedReason)
					return ToolResult{
						Success: false,
						Error:   "douyin_blocked",
						Content: fmt.Sprintf("抖音页面拦截：%s（作品 ID=%s）。", domRes.BlockedReason, domRes.VideoID),
					}
				}
				if domRes.VideoURL != "" || len(domRes.Images) > 0 || domRes.Desc != "" {
					converted := &parser.VideoParseInfo{
						Title:    domRes.Desc,
						VideoUrl: domRes.VideoURL,
						CoverUrl: domRes.CoverURL,
					}
					if converted.Title == "" {
						converted.Title = domRes.Title
					}
					converted.Author.Name = domRes.Author
					if converted.VideoUrl == "" {
						for _, im := range domRes.Images {
							converted.Images = append(converted.Images, parser.ImgInfo{Url: im})
						}
					}
					info = converted
					err = nil
					log.Printf("[VideoParser] [%s] 真实 Chrome 兜底成功 video_id=%s has_video=%v imgs=%d", tc.ChatID, domRes.VideoID, converted.VideoUrl != "", len(converted.Images))
				}
			} else {
				fallbackErr = bErr
				log.Printf("[VideoParser] [%s] 真实 Chrome 兜底失败: %v", tc.ChatID, bErr)
			}
		}
		// B 站直连 Go HTTP 被 412 风控时，自动降级用本机真实 Chrome（自动带 buvid3 + html5 音画合一 MP4）提取
		if err != nil && isBilibiliShareText(rawInput) && browser != nil {
			log.Printf("[VideoParser] [%s] B站直连解析失败(%v)，自动切换本机真实 Chrome 兜底读取", tc.ChatID, err)
			bRes, bErr := browser.ExtractBilibiliPage(ctx, urls[0])
			if bErr == nil && (bRes.VideoURL != "" || bRes.Title != "" || bRes.CoverURL != "") {
				titleText := bRes.Title
				if bRes.Desc != "" && bRes.Desc != "-" {
					titleText += "\n简介：" + bRes.Desc
				}
				if bRes.Stats != "" {
					titleText += "\n数据：" + bRes.Stats
				}
				converted := &parser.VideoParseInfo{
					Title:    titleText,
					VideoUrl: bRes.VideoURL,
					CoverUrl: bRes.CoverURL,
				}
				converted.Author.Name = bRes.Author
				info = converted
				err = nil
				log.Printf("[VideoParser] [%s] B站真实 Chrome 兜底成功 bvid=%s has_video=%v", tc.ChatID, bRes.BVID, converted.VideoUrl != "")
			} else if bErr != nil {
				fallbackErr = bErr
				log.Printf("[VideoParser] [%s] B站真实 Chrome 兜底失败: %v", tc.ChatID, bErr)
			}
		}
	}
	if err != nil {
		if err.Error() == "parse_timeout" {
			return ToolResult{Success: false, Error: "parse_timeout", Content: "解析短视频链接超时（20s）"}
		}
		log.Printf("[VideoParser] [%s] 解析失败: %v", tc.ChatID, err)
		detail := fmt.Sprintf("短视频/图文链接解析失败：%v", err)
		if fallbackErr != nil {
			detail += fmt.Sprintf("；无头浏览器兜底也失败：%v", fallbackErr)
		}
		detail += "（可能是平台临时风控或链接已失效）"
		return ToolResult{
			Success: false,
			Error:   err.Error(),
			Content: detail,
		}
	}

	if info == nil || (strings.TrimSpace(info.Title) == "" && strings.TrimSpace(info.VideoUrl) == "" && len(info.Images) == 0 && strings.TrimSpace(info.CoverUrl) == "") {
		return ToolResult{Success: false, Error: "empty_parse_result", Content: "未能从该分享链接中解析出有效内容"}
	}

	doAnalyze := args.Analyze == nil || *args.Analyze
	maxVideoMB := 18
	if deps.Config != nil && deps.Config.Model.NativeMediaMaxMB > 0 {
		maxVideoMB = deps.Config.Model.NativeMediaMaxMB
	}
	if maxVideoMB > 24 {
		maxVideoMB = 24 // 保护云服务器内存
	}

	var lines []string
	lines = append(lines, "【短视频/图文解析成功】")
	if author := strings.TrimSpace(info.Author.Name); author != "" {
		lines = append(lines, "作者："+author)
	}
	if title := strings.TrimSpace(info.Title); title != "" {
		lines = append(lines, "标题/文案："+title)
	}
	mediaKind := "未知"
	switch {
	case len(info.Images) > 0:
		mediaKind = fmt.Sprintf("图集（共 %d 张图）", len(info.Images))
	case strings.TrimSpace(info.VideoUrl) != "":
		mediaKind = "无水印短视频"
	case strings.TrimSpace(info.CoverUrl) != "":
		mediaKind = "仅封面元数据"
	}
	lines = append(lines, "类型："+mediaKind)

	outDir := filepath.Join(deps.ProjectRoot, "output", "parsed_media")
	if deps.ProjectRoot == "" {
		outDir = filepath.Join(os.TempDir(), "astrumyouye_parsed_media")
	}

	// 场景 A：图集（抖音图文 / 小红书笔记等）
	if len(info.Images) > 0 {
		limit := parsedMaxGalleryAnalyze
		if args.SendMedia && parsedMaxGallerySend > limit {
			limit = parsedMaxGallerySend
		}
		if len(info.Images) < limit {
			limit = len(info.Images)
		}
		var imgBlocks []map[string]any
		var savedPaths []string
		var imgTags []string
		for i := 0; i < limit; i++ {
			imgURL := strings.TrimSpace(info.Images[i].Url)
			if imgURL == "" || ValidateBrowserURL(imgURL) != nil {
				continue
			}
			data, mime, err := downloadPublicMedia(ctx, imgURL, parsedImageMaxBytes)
			if err != nil || len(data) == 0 {
				continue
			}
			if deps.ImageStore != nil {
				if tag, absPath := deps.ImageStore.SaveWithSource(tc.ChatID, data, mime, "解析图集"); tag != "" {
					imgTags = append(imgTags, tag)
					savedPaths = append(savedPaths, absPath)
				}
			}
			if doAnalyze {
				cData, cMime := shrinkImageForToolVision(data, mime)
				imgBlocks = append(imgBlocks, map[string]any{
					"type": "image_url",
					"image_url": map[string]any{
						"url": fmt.Sprintf("data:%s;base64,%s", cMime, base64.StdEncoding.EncodeToString(cData)),
					},
				})
			}
		}
		if len(imgTags) > 0 {
			lines = append(lines, "已保存图片索引："+strings.Join(imgTags, " "))
		}
		hasVision := deps.Config == nil
		if !hasVision {
			_, hasVision = deps.Config.NativeMediaRoute("vision")
		}
		if doAnalyze && len(imgBlocks) > 0 && deps.LLMClient != nil && hasVision {
			if summary, err := summarizeParsedMediaWithLLM(ctx, deps.LLMClient, "图集", info.Title, imgBlocks, false, false, ""); err == nil && summary != "" {
				lines = append(lines, "【画面与图文内容解读】\n"+summary)
			}
		}
		if args.SendMedia && !deps.NoNapCat && deps.Gateway != nil && !strings.HasPrefix(tc.ChatID, "webui_sandbox") {
			sent := 0
			for i := 0; i < len(savedPaths) && i < parsedMaxGallerySend; i++ {
				if err := deps.Gateway.SendLocalImage(ctx, tc.ChatID, tc.Mode, savedPaths[i], 0); err == nil {
					sent++
				}
			}
			if sent > 0 {
				lines = append(lines, fmt.Sprintf("已将前 %d 张高清图发送到当前聊天。", sent))
			}
		}
		return ToolResult{Success: true, Content: strings.Join(lines, "\n")}
	}

	// 场景 B：视频（支持流式落盘最高 150MB：≤ NativeMediaMaxMB 原画直喂，超限自动按时长智能压制为 ≤ NativeMediaMaxMB 模型版，同时保留高清原片供发送）
	videoURL := strings.TrimSpace(info.VideoUrl)
	coverURL := strings.TrimSpace(info.CoverUrl)
	var savedVideoPath string
	var videoSummary string

	if videoURL != "" && ValidateBrowserURL(videoURL) == nil && (doAnalyze || args.SendMedia) {
		if mkErr := os.MkdirAll(outDir, 0o755); mkErr == nil {
			fn := fmt.Sprintf("video_%s.mp4", time.Now().Format("20060102_150405"))
			destPath := filepath.Join(outDir, fn)
			origSize, vMime, vErr := downloadPublicMediaToFile(ctx, videoURL, destPath, int64(parsedVideoDownloadMaxMB)*1024*1024)
			if vErr == nil && origSize > 0 {
				savedVideoPath = destPath
				pruneOldBrowserShots(outDir, parsedMediaKeepFiles)
				lines = append(lines, fmt.Sprintf("无水印视频体积：%.2f MB", float64(origSize)/(1024*1024)))
				videoRoute, hasNativeVideo := config.ModelRoute{}, false
				if deps.Config != nil {
					videoRoute, hasNativeVideo = deps.Config.NativeMediaRoute("video")
				}
				if doAnalyze && ((deps.Config != nil && hasNativeVideo) || (deps.Config == nil && deps.LLMClient != nil)) {
					compRes, cErr := media.CompressVideoFileForLLM(ctx, savedVideoPath, vMime, int64(maxVideoMB)*1024*1024)
					if cErr == nil && len(compRes.Data) > 0 {
						if compRes.Compressed {
							lines = append(lines, fmt.Sprintf("长视频已智能瘦身喂给视觉模型（%s，%.2f MB -> %.2f MB，本地原片保持高清）",
								compRes.ProfileLabel, float64(compRes.OriginalBytes)/(1024*1024), float64(compRes.FinalBytes)/(1024*1024)))
						}
						extraHint := ""
						kindLabel := "短视频"
						isLong := compRes.Compressed || compRes.DurationSec >= 180
						if isLong {
							kindLabel = "中长视频"
						}
						if compRes.LowDetailHint {
							extraHint = "（注意：该超长视频已压缩为低帧率轻量版，请以完整音轨口播与主要画面为准，极小文字若看不清请勿编造）"
						}
						if deps.Config != nil && hasNativeVideo {
							videoTimeout := 120 * time.Second
							if isLong {
								videoTimeout = 150 * time.Second
							}
							subCtx, cancel := context.WithTimeout(ctx, videoTimeout)
							q := fmt.Sprintf("这是一条%s（原分享文案：%s）。请同时结合画面与完整音轨说明人声口播、歌声/歌词、旋律编曲风格、字幕核心信息以及主要看点/笑点。%s",
								kindLabel, strings.TrimSpace(info.Title), extraHint)
							analyzer := media.NewVisionFallbackAnalyzer(deps.Config)
							s, ch, err := analyzer.AnalyzeMediaWithQuestion(subCtx, media.MediaItem{
								Kind: "video",
								Path: savedVideoPath,
								Mime: compRes.Mime,
								Data: compRes.Data,
							}, videoRoute, q)
							cancel()
							if err == nil && s != "" {
								videoSummary = s
								log.Printf("[VideoParser] [%s] 原生视频多模态解读成功 (model=%s, ch=%s)", tc.ChatID, videoRoute.Model, ch)
							} else if err != nil {
								log.Printf("[VideoParser] [%s] 原生视频多模态解读失败 (model=%s): %v", tc.ChatID, videoRoute.Model, err)
							}
						} else if deps.LLMClient != nil {
							vBlock := []map[string]any{{
								"type": "image_url",
								"image_url": map[string]any{
									"url": fmt.Sprintf("data:%s;base64,%s", compRes.Mime, base64.StdEncoding.EncodeToString(compRes.Data)),
								},
							}}
							if s, err := summarizeParsedMediaWithLLM(ctx, deps.LLMClient, kindLabel, info.Title, vBlock, isLong, true, extraHint); err == nil && s != "" {
								videoSummary = s
							} else if err != nil {
								log.Printf("[VideoParser] [%s] 原生视频多模态解读失败: %v", tc.ChatID, err)
							}
						}
					} else if cErr != nil {
						log.Printf("[VideoParser] [%s] 长视频压制未通过，回退封面解读: %v", tc.ChatID, cErr)
						lines = append(lines, fmt.Sprintf("提示：视频未能压制至模型上限做完整逐帧分析（%v），已回退元数据/封面解读。", cErr))
					}
				}
			} else if vErr != nil {
				lines = append(lines, fmt.Sprintf("提示：视频未能直接下载做逐帧分析（%v），已回退元数据/封面解读。", vErr))
			}
		}
	}

	hasCoverVision := deps.Config == nil
	if !hasCoverVision {
		_, hasCoverVision = deps.Config.NativeMediaRoute("vision")
	}
	if videoSummary != "" {
		lines = append(lines, "【视频画面与声音内容解读】\n"+videoSummary)
	} else if doAnalyze && coverURL != "" && ValidateBrowserURL(coverURL) == nil && deps.LLMClient != nil && hasCoverVision {
		if cBytes, cMime, err := downloadPublicMedia(ctx, coverURL, parsedImageMaxBytes); err == nil && len(cBytes) > 0 {
			if deps.ImageStore != nil {
				if tag, _ := deps.ImageStore.SaveWithSource(tc.ChatID, cBytes, cMime, "视频封面"); tag != "" {
					lines = append(lines, "封面图索引："+tag)
				}
			}
			sData, sMime := shrinkImageForToolVision(cBytes, cMime)
			cBlock := []map[string]any{{
				"type": "image_url",
				"image_url": map[string]any{
					"url": fmt.Sprintf("data:%s;base64,%s", sMime, base64.StdEncoding.EncodeToString(sData)),
				},
			}}
			if s, err := summarizeParsedMediaWithLLM(ctx, deps.LLMClient, "视频封面", info.Title, cBlock, false, false, ""); err == nil && s != "" {
				lines = append(lines, "【封面画面解读】\n"+s)
			}
		}
	}

	if args.SendMedia && savedVideoPath != "" && !deps.NoNapCat && deps.Gateway != nil && !strings.HasPrefix(tc.ChatID, "webui_sandbox") {
		if err := deps.Gateway.SendLocalFile(ctx, tc.ChatID, tc.Mode, savedVideoPath, filepath.Base(savedVideoPath)); err != nil {
			lines = append(lines, "发送视频文件失败："+err.Error())
		} else {
			lines = append(lines, "已将无水印视频文件发送到当前聊天。")
		}
	} else if savedVideoPath != "" {
		lines = append(lines, "本地缓存路径："+savedVideoPath+"（如需发到聊天可调 send_qq_file 或传 send_media=true）")
	}

	return ToolResult{Success: true, Content: strings.Join(lines, "\n")}
}

func applyMediaDownloadHeaders(req *http.Request, rawURL string) {
	lowURL := strings.ToLower(rawURL)
	switch {
	case strings.Contains(lowURL, "douyin") || strings.Contains(lowURL, "byteimg") || strings.Contains(lowURL, "zjcdn"):
		req.Header.Set("User-Agent", browserDesktopUA)
		req.Header.Set("Referer", "https://www.douyin.com/")
	case strings.Contains(lowURL, "bilivideo") || strings.Contains(lowURL, "bilibili") || strings.Contains(lowURL, "hdslb"):
		req.Header.Set("User-Agent", browserDesktopUA)
		req.Header.Set("Referer", "https://www.bilibili.com/")
	default:
		req.Header.Set("User-Agent", browserMobileUA)
	}
	req.Header.Set("Accept", "*/*")
}

func newPublicMediaHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 6 {
				return fmt.Errorf("重定向过多")
			}
			return ValidateBrowserURL(req.URL.String())
		},
	}
}

// downloadPublicMediaToFile 将公网视频流式写入本地文件，几乎不占用内存（支持高达 150MB 的中长视频）。
func downloadPublicMediaToFile(ctx context.Context, rawURL, destPath string, maxBytes int64) (int64, string, error) {
	if err := ValidateBrowserURL(rawURL); err != nil {
		return 0, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, "", err
	}
	applyMediaDownloadHeaders(req, rawURL)
	resp, err := newPublicMediaHTTPClient(65 * time.Second).Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return 0, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return 0, "", fmt.Errorf("体积 %.1f MB 超过下载上限 %.0f MB", float64(resp.ContentLength)/(1024*1024), float64(maxBytes)/(1024*1024))
	}
	f, err := os.Create(destPath)
	if err != nil {
		return 0, "", err
	}
	n, copyErr := io.Copy(f, io.LimitReader(resp.Body, maxBytes+1))
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(destPath)
		if copyErr != nil {
			return 0, "", copyErr
		}
		return 0, "", closeErr
	}
	if n <= 0 {
		_ = os.Remove(destPath)
		return 0, "", fmt.Errorf("视频响应内容为空")
	}
	if n > maxBytes {
		_ = os.Remove(destPath)
		return 0, "", fmt.Errorf("超过下载上限 %.0f MB", float64(maxBytes)/(1024*1024))
	}
	mime := strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0])
	if mime == "" || mime == "application/octet-stream" || !strings.HasPrefix(mime, "video/") {
		mime = "video/mp4"
	}
	return n, mime, nil
}

func downloadPublicMedia(ctx context.Context, rawURL string, maxBytes int64) ([]byte, string, error) {
	if err := ValidateBrowserURL(rawURL); err != nil {
		return nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	applyMediaDownloadHeaders(req, rawURL)
	resp, err := newPublicMediaHTTPClient(25 * time.Second).Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return nil, "", fmt.Errorf("体积 %.1f MB 超过上限 %.0f MB", float64(resp.ContentLength)/(1024*1024), float64(maxBytes)/(1024*1024))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > maxBytes {
		return nil, "", fmt.Errorf("超过体积上限 %.0f MB", float64(maxBytes)/(1024*1024))
	}
	mime := strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0])
	if mime == "" || mime == "application/octet-stream" {
		mime = http.DetectContentType(data)
	}
	return data, mime, nil
}

func shrinkImageForToolVision(data []byte, mime string) ([]byte, string) {
	if len(data) <= 240*1024 {
		if mime == "" {
			mime = "image/jpeg"
		}
		return data, mime
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return data, mime
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	maxEdge := 1280
	dst := src
	if w > maxEdge || h > maxEdge {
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
		resized := image.NewRGBA(image.Rect(0, 0, nw, nh))
		for y := 0; y < nh; y++ {
			sy := b.Min.Y + y*h/nh
			for x := 0; x < nw; x++ {
				sx := b.Min.X + x*w/nw
				resized.Set(x, y, src.At(sx, sy))
			}
		}
		dst = resized
	}
	var out bytes.Buffer
	if jpeg.Encode(&out, dst, &jpeg.Options{Quality: 80}) != nil || out.Len() >= len(data) {
		return data, mime
	}
	return out.Bytes(), "image/jpeg"
}

func summarizeParsedMediaWithLLM(ctx context.Context, client *llm.Client, kind, title string, mediaBlocks []map[string]any, isLong, isVideo bool, extraHint string) (string, error) {
	wordLimit := 180
	maxTok := 450
	timeout := 55 * time.Second
	idleTO := 55 * time.Second
	if isVideo {
		wordLimit = 260
		maxTok = 600
		timeout = 120 * time.Second
		idleTO = 120 * time.Second
	}
	if isLong {
		wordLimit = 300
		maxTok = 700
		timeout = 150 * time.Second
		idleTO = 150 * time.Second
	}
	prompt := fmt.Sprintf(
		"请客观、简明地解读这条%s内容（原分享文案：%s）。用中文在 %d 字以内直接说明：1）画面/图片里展示了什么；2）若是视频或MV，请务必同时结合完整音轨说明人声口播、歌声/歌词、旋律编曲风格与情绪听感，以及字幕核心信息；3）这条内容的主要看点、亮点或笑点。不要编造没看到或没听到的内容。%s",
		kind, strings.TrimSpace(title), wordLimit, extraHint,
	)
	content := make([]map[string]any, 0, 1+len(mediaBlocks))
	content = append(content, map[string]any{"type": "text", "text": prompt})
	content = append(content, mediaBlocks...)

	subCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	temp := 0.2
	res, err := client.Chat(subCtx, []llm.ChatMessage{{Role: "user", Content: content}}, llm.ChatOptions{
		Temperature:   &temp,
		MaxTokens:     maxTok,
		Stream:        false,
		IdleTimeout:   idleTO,
		DisableBackup: isVideo,
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(res.Content), nil
}

// ListSupportedVideoPlatforms 返回当前纯 Go 解析器支持的平台名称列表（供文档与测试核验）。
func ListSupportedVideoPlatforms() []string {
	keys := make([]string, 0, len(parser.VideoSourceInfoMapping))
	for k := range parser.VideoSourceInfoMapping {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

var biliBVRe = regexp.MustCompile(`BV[0-9A-Za-z]{10}`)

func isExpandableShortHost(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	h := strings.ToLower(strings.TrimSpace(u.Hostname()))
	for _, dom := range []string{
		"bili2233.cn", "bili22.cn", "bili33.cn", "bili23.cn", "b23.tv", "acg.tv",
		"t.cn", "url.cn", "dwz.cn",
	} {
		if h == dom || strings.HasSuffix(h, "."+dom) {
			return true
		}
	}
	return false
}

// expandShortShareURLs 跟随 B 站及常见短链的 302 跳转（每跳执行 SSRF 校验），将 bili2233.cn 等非标短链规范化为标准长链。
func expandShortShareURLs(ctx context.Context, rawInput string, urls []string) (string, []string) {
	updated := rawInput
	outURLs := append([]string(nil), urls...)
	for i, orig := range urls {
		if !isExpandableShortHost(orig) {
			continue
		}
		resolved := resolveShortRedirectURL(ctx, orig)
		if resolved == "" || resolved == orig {
			continue
		}
		updated = strings.ReplaceAll(updated, orig, resolved)
		outURLs[i] = resolved
	}
	return updated, outURLs
}

func resolveShortRedirectURL(ctx context.Context, rawURL string) string {
	finalURL := rawURL
	client := &http.Client{
		Timeout: 8 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 6 {
				return http.ErrUseLastResponse
			}
			nextStr := req.URL.String()
			if err := ValidateBrowserURL(nextStr); err != nil {
				return err
			}
			finalURL = nextStr
			// 一旦落到 B 站标准视频链接立即停下，不必下载整页 HTML
			if biliBVRe.MatchString(nextStr) && strings.Contains(strings.ToLower(req.URL.Hostname()), "bilibili.com") {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", browserDesktopUA)
	resp, err := client.Do(req)
	if err != nil {
		if finalURL != rawURL {
			return normalizeExpandedShareURL(finalURL)
		}
		return ""
	}
	_ = resp.Body.Close()
	if loc := resp.Header.Get("Location"); loc != "" {
		if baseU, bErr := url.Parse(finalURL); bErr == nil {
			if nextU, nErr := baseU.Parse(loc); nErr == nil {
				if ValidateBrowserURL(nextU.String()) == nil {
					finalURL = nextU.String()
				}
			}
		}
	}
	return normalizeExpandedShareURL(finalURL)
}

func normalizeExpandedShareURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return rawURL
	}
	if strings.Contains(strings.ToLower(u.Hostname()), "bilibili.com") {
		if bv := biliBVRe.FindString(u.Path); bv != "" {
			return "https://www.bilibili.com/video/" + bv
		}
	}
	return rawURL
}

var (
	autoTTWIDMu       sync.Mutex
	autoTTWIDCookie   string
	autoTTWIDAt       time.Time
	autoTTWIDEndpoint = "https://ttwid.bytedance.com/ttwid/union/register/"
)

const autoTTWIDTTL = 12 * time.Hour

func isDouyinShareText(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, "douyin.com") || strings.Contains(low, "iesdouyin.com")
}

func isBilibiliShareText(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, "bilibili.com") || strings.Contains(low, "b23.tv") || strings.Contains(low, "bili2233.cn") || biliBVRe.MatchString(s)
}

// loadVideoParserCookies 每次解析前轻量热加载 configs/*_cookie.txt 到 parse-video 读取的环境变量，
// 跳过 # 注释行并合并换行，改完文件立刻生效、无需重启服务。返回值表示是否从手工文件加载到了抖音 Cookie。
func loadVideoParserCookies(projectRoot string) bool {
	mapping := []struct {
		file string
		env  string
	}{
		{file: "douyin_cookie.txt", env: "PARSE_VIDEO_DOUYIN_COOKIE"},
		{file: "weibo_cookie.txt", env: "PARSE_VIDEO_WEIBO_COOKIE"},
		{file: "xigua_cookie.txt", env: "PARSE_VIDEO_XIGUA_COOKIE"},
	}
	manualDouyin := false
	for _, m := range mapping {
		var paths []string
		if projectRoot != "" {
			paths = append(paths, filepath.Join(projectRoot, "configs", m.file))
		}
		paths = append(paths, filepath.Join("configs", m.file))
		for _, p := range paths {
			raw, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			var parts []string
			for _, ln := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
				ln = strings.TrimSpace(ln)
				if ln == "" || strings.HasPrefix(ln, "#") {
					continue
				}
				parts = append(parts, ln)
			}
			val := strings.TrimSpace(strings.Join(parts, " "))
			if strings.HasPrefix(strings.ToLower(val), "cookie:") {
				val = strings.TrimSpace(val[len("cookie:"):])
			}
			if val != "" {
				_ = os.Setenv(m.env, val)
				if m.env == "PARSE_VIDEO_DOUYIN_COOKIE" {
					manualDouyin = true
				}
			}
			break
		}
	}
	return manualDouyin
}

// ensureAutoDouyinCookie 在未配置手工抖音 Cookie 时自动向公开访客接口申领并 12 小时缓存 ttwid，实现零人工维护。
func ensureAutoDouyinCookie(ctx context.Context, _ string, forceRefresh bool) bool {
	autoTTWIDMu.Lock()
	if !forceRefresh && autoTTWIDCookie != "" && time.Since(autoTTWIDAt) < autoTTWIDTTL {
		ck := autoTTWIDCookie
		autoTTWIDMu.Unlock()
		_ = os.Setenv("PARSE_VIDEO_DOUYIN_COOKIE", ck)
		return true
	}
	endpoint := autoTTWIDEndpoint
	autoTTWIDMu.Unlock()

	ck, err := fetchAnonymousDouyinTTWID(ctx, endpoint)
	if err != nil || ck == "" {
		log.Printf("[VideoParser] 自动申领抖音访客 ttwid 失败: %v", err)
		return false
	}
	autoTTWIDMu.Lock()
	autoTTWIDCookie = ck
	autoTTWIDAt = time.Now()
	autoTTWIDMu.Unlock()
	_ = os.Setenv("PARSE_VIDEO_DOUYIN_COOKIE", ck)
	log.Printf("[VideoParser] 已自动申领/续期抖音访客 ttwid Cookie（12h 有效）")
	return true
}

func fetchAnonymousDouyinTTWID(ctx context.Context, endpoint string) (string, error) {
	payload := `{"region":"cn","aid":1768,"needFid":false,"service":"www.ixigua.com","migrate_info":{"ticket":"","source":"node"},"cbUrlProtocol":"https","union":true}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", browserDesktopUA)

	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	for _, c := range resp.Cookies() {
		if strings.EqualFold(c.Name, "ttwid") && strings.TrimSpace(c.Value) != "" {
			return "ttwid=" + strings.TrimSpace(c.Value), nil
		}
	}
	for _, raw := range resp.Header.Values("Set-Cookie") {
		part := strings.TrimSpace(strings.Split(raw, ";")[0])
		if strings.HasPrefix(strings.ToLower(part), "ttwid=") && len(part) > len("ttwid=") {
			return part, nil
		}
	}
	return "", fmt.Errorf("未从响应中拿到 ttwid (HTTP %d)", resp.StatusCode)
}
