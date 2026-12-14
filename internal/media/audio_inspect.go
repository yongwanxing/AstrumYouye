package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// AudioStats 描述音频文件的客观技术指标（来自 ffprobe / ffmpeg volumedetect）。
type AudioStats struct {
	DurationSec float64
	SampleRate  int
	Channels    int
	BitrateKbps int
	Codec       string
	PeakDB      string
	MeanDB      string
}

var (
	audioPeakDBRe = regexp.MustCompile(`max_volume:\s*([-+]?\d+(?:\.\d+)?)\s*dB`)
	audioMeanDBRe = regexp.MustCompile(`mean_volume:\s*([-+]?\d+(?:\.\d+)?)\s*dB`)
)

// ProbeAudioStats 读取音频文件的时长、采样率、声道、编码与响度峰值等客观参数。
func ProbeAudioStats(ctx context.Context, filePath string) AudioStats {
	var st AudioStats
	st.DurationSec = ProbeVideoDurationSec(ctx, filePath)

	if ffprobe, err := exec.LookPath("ffprobe"); err == nil {
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		out, pErr := exec.CommandContext(pctx, ffprobe,
			"-v", "error",
			"-select_streams", "a:0",
			"-show_entries", "stream=codec_name,sample_rate,channels,bit_rate",
			"-of", "default=noprint_wrappers=1:nokey=0",
			filePath,
		).Output()
		cancel()
		if pErr == nil {
			for _, ln := range strings.Split(string(out), "\n") {
				kv := strings.SplitN(strings.TrimSpace(ln), "=", 2)
				if len(kv) != 2 {
					continue
				}
				switch kv[0] {
				case "codec_name":
					st.Codec = kv[1]
				case "sample_rate":
					st.SampleRate, _ = strconv.Atoi(kv[1])
				case "channels":
					st.Channels, _ = strconv.Atoi(kv[1])
				case "bit_rate":
					if br, err := strconv.Atoi(kv[1]); err == nil && br > 0 {
						st.BitrateKbps = br / 1000
					}
				}
			}
		}
	}
	return st
}

// MeasureAudioSegmentLoudness 测量音频（或局部切片）的峰值与平均音量电平，辅助混音听感核验。
func MeasureAudioSegmentLoudness(ctx context.Context, filePath string, startSec, durSec float64) (peakDB, meanDB string) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return "", ""
	}
	args := []string{"-hide_banner", "-nostats"}
	if startSec > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.2f", startSec))
	}
	if durSec > 0 {
		args = append(args, "-t", fmt.Sprintf("%.2f", durSec))
	}
	args = append(args, "-i", filePath, "-af", "volumedetect", "-vn", "-f", "null", "-")

	tctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(tctx, ffmpeg, args...).CombinedOutput()
	txt := string(out)
	if m := audioPeakDBRe.FindStringSubmatch(txt); len(m) == 2 {
		peakDB = m[1] + " dB"
	}
	if m := audioMeanDBRe.FindStringSubmatch(txt); len(m) == 2 {
		meanDB = m[1] + " dB"
	}
	return peakDB, meanDB
}

// SelectAudioEncodeParams 根据音频时长（秒）和模型内联上限，计算保真度最高且不超限的转码参数。
// 对音乐优先保留立体声 44.1kHz + 192~320kbps，告别 22050Hz 单声道 64k 糊音质！
func SelectAudioEncodeParams(durationSec float64, maxBytes int64) (channels, sampleRate, bitrateKbps int) {
	channels = 2
	sampleRate = 44100
	if maxBytes <= 0 {
		maxBytes = 18 * 1024 * 1024
	}
	if durationSec <= 0 {
		return 2, 44100, 192
	}
	// 留 15% 安全冗余防头部/VBR 溢出
	targetBits := float64(maxBytes) * 8.0 * 0.85
	maxKbps := int(targetBits / durationSec / 1000.0)
	switch {
	case maxKbps >= 320:
		bitrateKbps = 320
	case maxKbps >= 256:
		bitrateKbps = 256
	case maxKbps >= 192:
		bitrateKbps = 192
	case maxKbps >= 160:
		bitrateKbps = 160
	case maxKbps >= 128:
		bitrateKbps = 128
	case maxKbps >= 96:
		bitrateKbps = 96
	default:
		channels = 1
		sampleRate = 24000
		if maxKbps >= 64 {
			bitrateKbps = 64
		} else {
			bitrateKbps = 48
		}
	}
	return channels, sampleRate, bitrateKbps
}

func isGeminiNativeAudioMime(mime, path string) bool {
	low := strings.ToLower(strings.TrimSpace(mime))
	if strings.Contains(low, "mpeg") || strings.Contains(low, "mp3") ||
		strings.Contains(low, "wav") || strings.Contains(low, "ogg") ||
		strings.Contains(low, "flac") || strings.Contains(low, "aac") ||
		strings.Contains(low, "mp4") || strings.Contains(low, "m4a") {
		return true
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3", ".wav", ".ogg", ".flac", ".aac", ".m4a":
		return true
	}
	return false
}

func normalizeAudioMime(mime, path string) string {
	low := strings.ToLower(strings.TrimSpace(mime))
	ext := strings.ToLower(filepath.Ext(path))
	switch {
	case strings.Contains(low, "wav") || ext == ".wav":
		return "audio/wav"
	case strings.Contains(low, "flac") || ext == ".flac":
		return "audio/flac"
	case strings.Contains(low, "ogg") || ext == ".ogg":
		return "audio/ogg"
	case strings.Contains(low, "aac") || ext == ".aac":
		return "audio/aac"
	case strings.Contains(low, "m4a") || strings.Contains(low, "mp4") || ext == ".m4a":
		return "audio/mp4"
	default:
		return "audio/mp3"
	}
}

func audioFileFingerprint(path string, origSize, maxBytes int64) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%d|%d|", origSize, maxBytes)
	if f, err := os.Open(path); err == nil {
		defer f.Close()
		var buf [65536]byte
		if n, _ := f.Read(buf[:]); n > 0 {
			_, _ = h.Write(buf[:n])
		}
		if origSize > int64(len(buf)) {
			if _, sErr := f.Seek(-int64(len(buf)), io.SeekEnd); sErr == nil {
				if n, _ := f.Read(buf[:]); n > 0 {
					_, _ = h.Write(buf[:n])
				}
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

func pruneTempDirFiles(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) <= keep {
		return
	}
	type item struct {
		name string
		mod  time.Time
	}
	var list []item
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if info, err := e.Info(); err == nil {
			list = append(list, item{name: e.Name(), mod: info.ModTime()})
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].mod.After(list[j].mod) })
	for i := keep; i < len(list); i++ {
		_ = os.Remove(filepath.Join(dir, list[i].name))
	}
}

// PrepareAudioFileForLLM 为多模态模型准备高保真音频字节：
// - ≤ maxBytes 且属原生格式直接原片直传（0 转码损失）；
// - 超限时按时长动态选取 192~320kbps 立体声 44.1kHz MP3，并按文件内容指纹本地缓存，二次精听 0 秒复用不重复压制。
func PrepareAudioFileForLLM(ctx context.Context, inPath, mimeHint string, maxBytes int64) ([]byte, string, error) {
	info, err := os.Stat(inPath)
	if err != nil {
		return nil, "", err
	}
	origSize := info.Size()
	if origSize <= 0 {
		return nil, "", fmt.Errorf("音频文件为空")
	}
	if origSize <= maxBytes && isGeminiNativeAudioMime(mimeHint, inPath) {
		raw, err := os.ReadFile(inPath)
		if err != nil {
			return nil, "", err
		}
		return raw, normalizeAudioMime(mimeHint, inPath), nil
	}

	// 检查高保真转码缓存，避免同一首 69MB WAV 在入站与工具精听之间反复耗时转码
	cacheDir := filepath.Join(os.TempDir(), "astrumyouye_hifi_audio_cache")
	fp := audioFileFingerprint(inPath, origSize, maxBytes)
	cacheFile := filepath.Join(cacheDir, fp+".mp3")
	if cData, cErr := os.ReadFile(cacheFile); cErr == nil && len(cData) > 0 && int64(len(cData)) <= maxBytes {
		return cData, "audio/mp3", nil
	}

	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		if origSize <= maxBytes {
			raw, rErr := os.ReadFile(inPath)
			return raw, "audio/mp3", rErr
		}
		return nil, "", fmt.Errorf("音频 %.1f MB 超过 %.0f MB 上限且服务器缺少 ffmpeg",
			float64(origSize)/(1024*1024), float64(maxBytes)/(1024*1024))
	}

	durSec := ProbeVideoDurationSec(ctx, inPath)
	ch, sr, kbps := SelectAudioEncodeParams(durSec, maxBytes)

	tmpOut, err := os.CreateTemp("", "youye_aud_hifi_*.mp3")
	if err != nil {
		return nil, "", err
	}
	outPath := tmpOut.Name()
	_ = tmpOut.Close()
	defer os.Remove(outPath)

	tctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tctx, ffmpeg, "-y", "-v", "error", "-threads", "2", "-i", inPath,
		"-vn", "-ac", strconv.Itoa(ch), "-ar", strconv.Itoa(sr), "-b:a", fmt.Sprintf("%dk", kbps), outPath)
	if err := cmd.Run(); err != nil {
		return nil, "", fmt.Errorf("ffmpeg 高保真音频压制失败: %w", err)
	}
	out, err := os.ReadFile(outPath)
	if err != nil {
		return nil, "", err
	}
	if int64(len(out)) > maxBytes {
		// 极端 VBR 略微超限时自动压低一档重编
		kbps = kbps * 3 / 4
		if kbps < 48 {
			kbps = 48
		}
		_ = os.Remove(outPath)
		tctx2, cancel2 := context.WithTimeout(ctx, 90*time.Second)
		cmd2 := exec.CommandContext(tctx2, ffmpeg, "-y", "-v", "error", "-threads", "2", "-i", inPath,
			"-vn", "-ac", strconv.Itoa(ch), "-ar", strconv.Itoa(sr), "-b:a", fmt.Sprintf("%dk", kbps), outPath)
		err2 := cmd2.Run()
		cancel2()
		if err2 != nil {
			return nil, "", err2
		}
		out, err = os.ReadFile(outPath)
		if err != nil {
			return nil, "", err
		}
	}
	if os.MkdirAll(cacheDir, 0o755) == nil {
		_ = os.WriteFile(cacheFile, out, 0o644)
		pruneTempDirFiles(cacheDir, 8)
	}
	log.Printf("[Media] 高保真音频转码完成 (%dch/%dHz/%dkbps, 时长=%.0fs): %.2f MB -> %.2f MB",
		ch, sr, kbps, durSec, float64(origSize)/(1024*1024), float64(len(out))/(1024*1024))
	return out, "audio/mp3", nil
}

// ExtractAudioSegmentForLLM 截取本地音频文件的指定局部（tail 结尾 / head 开头 / range 区间），
// 默认优先输出 16-bit 44.1kHz 立体声无损 WAV（若超 maxBytes 自动切 320kbps 立体声 MP3），
// 让模型能像监听耳机一样零失真细听尾音混响/延迟/滤波/咬字等微处理。
func ExtractAudioSegmentForLLM(ctx context.Context, inPath string, startSec, durSec float64, maxBytes int64) ([]byte, string, AudioStats, error) {
	stats := ProbeAudioStats(ctx, inPath)
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		// 无 ffmpeg 时若整文件够小则退回整文件
		data, mime, pErr := PrepareAudioFileForLLM(ctx, inPath, "", maxBytes)
		return data, mime, stats, pErr
	}

	if maxBytes <= 0 {
		maxBytes = 18 * 1024 * 1024
	}
	// 估算无损 16-bit 44.1kHz 立体声 WAV 体积 (~176.4 KB/s)，若可装入 maxBytes 则零损失直出 WAV
	useWAV := durSec > 0 && durSec*176400*1.05 <= float64(maxBytes)

	buildArgs := func(outPath string, wav bool) []string {
		args := []string{"-y", "-v", "error", "-threads", "2"}
		if startSec > 0 {
			args = append(args, "-ss", fmt.Sprintf("%.2f", startSec))
		}
		args = append(args, "-i", inPath)
		if durSec > 0 {
			args = append(args, "-t", fmt.Sprintf("%.2f", durSec))
		}
		args = append(args, "-vn")
		if wav {
			args = append(args, "-c:a", "pcm_s16le", "-ac", "2", "-ar", "44100", outPath)
		} else {
			ch, sr, kbps := SelectAudioEncodeParams(durSec, maxBytes)
			args = append(args, "-ac", strconv.Itoa(ch), "-ar", strconv.Itoa(sr), "-b:a", fmt.Sprintf("%dk", kbps), outPath)
		}
		return args
	}

	ext := ".mp3"
	mime := "audio/mp3"
	if useWAV {
		ext = ".wav"
		mime = "audio/wav"
	}
	tmpOut, err := os.CreateTemp("", "youye_aud_seg_*"+ext)
	if err != nil {
		return nil, "", stats, err
	}
	outPath := tmpOut.Name()
	_ = tmpOut.Close()
	defer os.Remove(outPath)

	tctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if runErr := exec.CommandContext(tctx, ffmpeg, buildArgs(outPath, useWAV)...).Run(); runErr != nil {
		return nil, "", stats, fmt.Errorf("截取音频片段失败: %w", runErr)
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		return nil, "", stats, err
	}
	if int64(len(data)) > maxBytes && useWAV {
		// 实际高采样率/多声道 WAV 万一超出则安全回退 320k MP3
		_ = os.Remove(outPath)
		mp3Path := strings.TrimSuffix(outPath, ".wav") + ".mp3"
		defer os.Remove(mp3Path)
		if runErr := exec.CommandContext(tctx, ffmpeg, buildArgs(mp3Path, false)...).Run(); runErr != nil {
			return nil, "", stats, runErr
		}
		data, err = os.ReadFile(mp3Path)
		mime = "audio/mp3"
	}
	stats.PeakDB, stats.MeanDB = MeasureAudioSegmentLoudness(ctx, inPath, startSec, durSec)
	return data, mime, stats, err
}
