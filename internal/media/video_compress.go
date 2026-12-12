package media

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// VideoCompressProfile 描述一档喂给多模态模型的 ffmpeg 轻量压制参数。
// 策略：优先把模型用不到的 30/60fps 砍到 1fps，尽量保住 640p/540p 分辨率以维持字幕与细节识别精度；
// 仅对更长的中长视频再逐级下调分辨率与帧率。
type VideoCompressProfile struct {
	Label         string
	MaxWidth      int
	FPS           string
	CRF           string
	AudioBitrate  string
	LowDetailHint bool
}

var videoCompressProfiles = []VideoCompressProfile{
	{Label: "640p/1fps", MaxWidth: 640, FPS: "1", CRF: "28", AudioBitrate: "64k", LowDetailHint: false},
	{Label: "540p/1fps", MaxWidth: 540, FPS: "1", CRF: "31", AudioBitrate: "48k", LowDetailHint: false},
	{Label: "480p/1fps", MaxWidth: 480, FPS: "1", CRF: "33", AudioBitrate: "40k", LowDetailHint: false},
	{Label: "360p/0.5fps", MaxWidth: 360, FPS: "0.5", CRF: "35", AudioBitrate: "32k", LowDetailHint: true},
}

// SelectVideoCompressTier 根据视频时长（秒）挑选最平衡的起始压制档位。
func SelectVideoCompressTier(durationSec float64) int {
	switch {
	case durationSec <= 0 || durationSec <= 480: // ≤ 8 分钟或未知时长：优先只砍帧率保 640p 清晰度
		return 0
	case durationSec <= 960: // 8 ~ 16 分钟
		return 1
	case durationSec <= 1560: // 16 ~ 26 分钟
		return 2
	default: // > 26 分钟超长视频
		return 3
	}
}

// CompressVideoResult 表示视频预处理结果（免转码直喂或智能瘦身后喂给多模态模型）。
type CompressVideoResult struct {
	Data          []byte
	Mime          string
	Compressed    bool
	OriginalBytes int64
	FinalBytes    int64
	DurationSec   float64
	ProfileLabel  string
	LowDetailHint bool
}

var ffmpegDurationRe = regexp.MustCompile(`Duration:\s*(\d{1,2}):(\d{2}):(\d{2}(?:\.\d+)?)`)

// ParseFFmpegDuration 从 ffmpeg/ffprobe 文本输出中提取视频时长（秒）。
func ParseFFmpegDuration(text string) float64 {
	trimmed := strings.TrimSpace(text)
	if v, err := strconv.ParseFloat(trimmed, 64); err == nil && v > 0 {
		return v
	}
	if m := ffmpegDurationRe.FindStringSubmatch(text); len(m) == 4 {
		h, _ := strconv.ParseFloat(m[1], 64)
		mi, _ := strconv.ParseFloat(m[2], 64)
		s, _ := strconv.ParseFloat(m[3], 64)
		total := h*3600 + mi*60 + s
		if total > 0 {
			return total
		}
	}
	return 0
}

// ProbeVideoDurationSec 轻量读取本地视频文件的时长（秒），失败时返回 0。
func ProbeVideoDurationSec(ctx context.Context, filePath string) float64 {
	if ffprobe, err := exec.LookPath("ffprobe"); err == nil {
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		out, pErr := exec.CommandContext(pctx, ffprobe,
			"-v", "error",
			"-show_entries", "format=duration",
			"-of", "default=noprint_wrappers=1:nokey=1",
			filePath,
		).Output()
		cancel()
		if pErr == nil {
			if sec := ParseFFmpegDuration(string(out)); sec > 0 {
				return sec
			}
		}
	}
	if ffmpeg, err := exec.LookPath("ffmpeg"); err == nil {
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		out, _ := exec.CommandContext(pctx, ffmpeg, "-hide_banner", "-i", filePath).CombinedOutput()
		cancel()
		if sec := ParseFFmpegDuration(string(out)); sec > 0 {
			return sec
		}
	}
	return 0
}

func isNativeLLMVideoMime(mime, path string) bool {
	low := strings.ToLower(strings.TrimSpace(mime))
	if strings.Contains(low, "mp4") || strings.Contains(low, "webm") || strings.Contains(low, "quicktime") {
		return true
	}
	ext := strings.ToLower(filepath.Ext(path))
	return ext == ".mp4" || ext == ".webm" || ext == ".mov" || ext == ".m4v"
}

// CompressVideoFileForLLM 将本地视频文件准备为适合直接喂给 Gemini 多模态模型的 MP4 字节流：
// - 体积 ≤ maxBytes 且格式兼容时原片直出（0 转码、100% 原画质）；
// - 超过 maxBytes 时使用宿主 ffmpeg（限 2 线程护 CPU）按时长智能选档压制，最多尝试 2 档直至 ≤ maxBytes。
func CompressVideoFileForLLM(ctx context.Context, inPath, mimeHint string, maxBytes int64) (CompressVideoResult, error) {
	info, err := os.Stat(inPath)
	if err != nil {
		return CompressVideoResult{}, err
	}
	origSize := info.Size()
	if origSize <= 0 {
		return CompressVideoResult{}, fmt.Errorf("视频文件为空")
	}

	if origSize <= maxBytes && isNativeLLMVideoMime(mimeHint, inPath) {
		raw, err := os.ReadFile(inPath)
		if err != nil {
			return CompressVideoResult{}, err
		}
		outMime := "video/mp4"
		if strings.Contains(strings.ToLower(mimeHint), "webm") {
			outMime = "video/webm"
		}
		return CompressVideoResult{
			Data:          raw,
			Mime:          outMime,
			Compressed:    false,
			OriginalBytes: origSize,
			FinalBytes:    int64(len(raw)),
		}, nil
	}

	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		if origSize <= maxBytes {
			raw, rErr := os.ReadFile(inPath)
			if rErr != nil {
				return CompressVideoResult{}, rErr
			}
			return CompressVideoResult{
				Data:          raw,
				Mime:          "video/mp4",
				Compressed:    false,
				OriginalBytes: origSize,
				FinalBytes:    int64(len(raw)),
			}, nil
		}
		return CompressVideoResult{}, fmt.Errorf("视频体积 %.1f MB 超过 %.0f MB 上限，且服务器未安装 ffmpeg 无法自动瘦身",
			float64(origSize)/(1024*1024), float64(maxBytes)/(1024*1024))
	}

	durSec := ProbeVideoDurationSec(ctx, inPath)
	idx := SelectVideoCompressTier(durSec)
	lastIdx := len(videoCompressProfiles) - 1

	var lastOutSize int64
	var lastLabel string

	for attempt := 0; attempt < 2; attempt++ {
		prof := videoCompressProfiles[idx]
		lastLabel = prof.Label

		tmpOut, tErr := os.CreateTemp("", "youye_vid_llm_*.mp4")
		if tErr != nil {
			return CompressVideoResult{}, tErr
		}
		outPath := tmpOut.Name()
		_ = tmpOut.Close()

		tctx, cancel := context.WithTimeout(ctx, 120*time.Second)
		cmd := exec.CommandContext(tctx, ffmpeg,
			"-y", "-v", "error",
			"-threads", "2",
			"-i", inPath,
			"-vf", fmt.Sprintf("scale='min(%d,iw)':-2", prof.MaxWidth),
			"-r", prof.FPS,
			"-c:v", "libx264", "-preset", "veryfast", "-crf", prof.CRF, "-pix_fmt", "yuv420p",
			"-c:a", "aac", "-b:a", prof.AudioBitrate, "-ac", "1", "-ar", "22050",
			"-movflags", "+faststart",
			outPath,
		)
		runErr := cmd.Run()
		cancel()
		if runErr != nil {
			_ = os.Remove(outPath)
			return CompressVideoResult{}, fmt.Errorf("ffmpeg 压制失败(%s): %w", prof.Label, runErr)
		}

		st, sErr := os.Stat(outPath)
		if sErr != nil || st.Size() <= 0 {
			_ = os.Remove(outPath)
			return CompressVideoResult{}, fmt.Errorf("ffmpeg 压制输出为空(%s)", prof.Label)
		}
		lastOutSize = st.Size()
		if lastOutSize <= maxBytes {
			outData, rErr := os.ReadFile(outPath)
			_ = os.Remove(outPath)
			if rErr != nil {
				return CompressVideoResult{}, rErr
			}
			log.Printf("[Media] 长视频智能压制成功 (%s, 时长=%.0fs): %.2f MB -> %.2f MB",
				prof.Label, durSec, float64(origSize)/(1024*1024), float64(len(outData))/(1024*1024))
			return CompressVideoResult{
				Data:          outData,
				Mime:          "video/mp4",
				Compressed:    true,
				OriginalBytes: origSize,
				FinalBytes:    int64(len(outData)),
				DurationSec:   durSec,
				ProfileLabel:  prof.Label,
				LowDetailHint: prof.LowDetailHint,
			}, nil
		}

		_ = os.Remove(outPath)
		if idx >= lastIdx {
			break
		}
		// 若压后体积显著大于上限则直接跨两档，避免无意义的中间重试
		step := 1
		if float64(lastOutSize) > float64(maxBytes)*1.35 && idx+2 <= lastIdx {
			step = 2
		}
		log.Printf("[Media] 视频压制档位 %s 输出 %.2f MB 仍超 %.0f MB，自动降档重试",
			prof.Label, float64(lastOutSize)/(1024*1024), float64(maxBytes)/(1024*1024))
		idx += step
	}

	return CompressVideoResult{}, fmt.Errorf("视频过长，压制至 %s 后仍有 %.1f MB（上限 %.0f MB）",
		lastLabel, float64(lastOutSize)/(1024*1024), float64(maxBytes)/(1024*1024))
}
