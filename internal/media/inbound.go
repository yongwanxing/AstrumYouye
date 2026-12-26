package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/pipeline"
)

// OneBotFetcher 抽象 NapCat 媒体/引用查询，便于单测 mock。
type OneBotFetcher interface {
	GetMsg(ctx context.Context, messageID int64) (map[string]any, error)
	GetFile(ctx context.Context, fileID string) (map[string]any, error)
	GetGroupFileURL(ctx context.Context, groupID int64, fileID string, busid int64) (string, error)
}

// ForwardFetcher 可选扩展接口：支持自动展开合并转发消息（OneBotGateway 已实现）。
type ForwardFetcher interface {
	GetForwardMsg(ctx context.Context, forwardID string) ([]map[string]any, error)
}

// InboundBundle 是一条或多条入站消息经引用展开、媒体拉取与文本文件提取后的完整产物。
type InboundBundle struct {
	Images    []ImageItem
	Media     []MediaItem
	ExtraNote string // 引用消息摘要 + 文本文件内容 + 无法直传媒体的提示
}

type rawSegment struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
}

var (
	replyCQRe   = regexp.MustCompile(`\[CQ:reply,id=(-?\d+)\]`)
	forwardCQRe = regexp.MustCompile(`\[CQ:forward,id=([^,\]]+)`)

	receivedRootMu  sync.RWMutex
	receivedRootDir string
)

// SetReceivedFilesDir 配置接收文件的项目根目录（自动持久化到 <root>/output/received_files/）。
func SetReceivedFilesDir(projectRoot string) {
	receivedRootMu.Lock()
	receivedRootDir = strings.TrimSpace(projectRoot)
	receivedRootMu.Unlock()
}

func getReceivedFilesRoot() string {
	receivedRootMu.RLock()
	defer receivedRootMu.RUnlock()
	return receivedRootDir
}

func saveReceivedFileToDisk(srcPath, origName string) (relPath string, sizeBytes int64, err error) {
	st, err := os.Stat(srcPath)
	if err != nil {
		return "", 0, err
	}
	root := getReceivedFilesRoot()
	if root == "" {
		return "", st.Size(), nil
	}
	dir := filepath.Join(root, "output", "received_files")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", st.Size(), err
	}
	base := filepath.Base(strings.TrimSpace(origName))
	if base == "" || base == "." || base == string(filepath.Separator) {
		base = filepath.Base(srcPath)
	}
	base = strings.NewReplacer("/", "_", "\\", "_", ":", "_", "*", "_", "?", "_", "\"", "_", "<", "_", ">", "_", "|", "_", "\n", "_", "\r", "_").Replace(base)
	if r := []rune(base); len(r) > 80 {
		ext := filepath.Ext(base)
		stem := strings.TrimSuffix(base, ext)
		sr := []rune(stem)
		if len(sr) > 64 {
			stem = string(sr[:64])
		}
		base = stem + ext
	}
	// 同名同体积文件若已落盘且不超过 2 小时则直接复用，避免重复引用同一大文件反复拷贝
	if entries, rErr := os.ReadDir(dir); rErr == nil {
		suffix := "_" + base
		for i := len(entries) - 1; i >= 0; i-- {
			e := entries[i]
			if e.IsDir() || !strings.HasSuffix(e.Name(), suffix) {
				continue
			}
			if info, iErr := e.Info(); iErr == nil && info.Size() == st.Size() && time.Since(info.ModTime()) < 2*time.Hour {
				return filepath.ToSlash(filepath.Join("output", "received_files", e.Name())), st.Size(), nil
			}
		}
	}
	destName := fmt.Sprintf("%s_%s", time.Now().Format("20060102_150405"), base)
	destAbs := filepath.Join(dir, destName)
	if _, statErr := os.Stat(destAbs); statErr == nil {
		destName = fmt.Sprintf("%s_%d_%s", time.Now().Format("20060102_150405"), time.Now().UnixNano()%10000, base)
		destAbs = filepath.Join(dir, destName)
	}
	inF, err := os.Open(srcPath)
	if err != nil {
		return "", st.Size(), err
	}
	defer inF.Close()
	outF, err := os.Create(destAbs)
	if err != nil {
		return "", st.Size(), err
	}
	n, cpErr := io.Copy(outF, inF)
	clErr := outF.Close()
	if cpErr != nil || clErr != nil {
		_ = os.Remove(destAbs)
		if cpErr != nil {
			return "", st.Size(), cpErr
		}
		return "", st.Size(), clErr
	}
	pruneReceivedFiles(dir, 100)
	rel := filepath.ToSlash(filepath.Join("output", "received_files", destName))
	return rel, n, nil
}

func pruneReceivedFiles(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) <= keep {
		return
	}
	type fItem struct {
		name string
		mod  time.Time
	}
	var list []fItem
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if info, err := e.Info(); err == nil {
			list = append(list, fItem{name: e.Name(), mod: info.ModTime()})
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].mod.After(list[j].mod) })
	for i := keep; i < len(list); i++ {
		_ = os.Remove(filepath.Join(dir, list[i].name))
	}
}

func formatByteSize(n int64) string {
	switch {
	case n >= 1024*1024:
		return fmt.Sprintf("%.2f MB", float64(n)/(1024*1024))
	case n >= 1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024.0)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func readFileUpTo(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxBytes))
}

// ExtractInboundBundle 解析 OneBot v11 消息段（支持 reply 引用展开 + image + video + record 语音 + file 文件）。
func ExtractInboundBundle(
	ctx context.Context,
	fetcher OneBotFetcher,
	groupID int64,
	rawText string,
	rawSegs json.RawMessage,
	maxImages int,
	maxMediaMB int,
) InboundBundle {
	return extractInboundBundle(ctx, fetcher, groupID, rawText, rawSegs, maxImages, maxMediaMB, false)
}

// ExtractInboundBundleLight 用于群聊旁听静默记录：提取图片、引用、转发文本并把文件保存到 output/received_files/，
// 但跳过重型音视频 ffmpeg 转码，避免跳过发言时浪费 CPU，也不与后续 inspect_audio 争抢资源。
func ExtractInboundBundleLight(
	ctx context.Context,
	fetcher OneBotFetcher,
	groupID int64,
	rawText string,
	rawSegs json.RawMessage,
	maxImages int,
	maxMediaMB int,
) InboundBundle {
	return extractInboundBundle(ctx, fetcher, groupID, rawText, rawSegs, maxImages, maxMediaMB, true)
}

func extractInboundBundle(
	ctx context.Context,
	fetcher OneBotFetcher,
	groupID int64,
	rawText string,
	rawSegs json.RawMessage,
	maxImages int,
	maxMediaMB int,
	skipAVTranscode bool,
) InboundBundle {
	if maxImages <= 0 {
		maxImages = 6
	}
	if maxMediaMB <= 0 {
		maxMediaMB = 18
	}
	maxMediaBytes := int64(maxMediaMB) * 1024 * 1024
	maxVideoFetchBytes := maxMediaBytes * 6
	if maxVideoFetchBytes < 120*1024*1024 {
		maxVideoFetchBytes = 120 * 1024 * 1024
	}
	client := &http.Client{Timeout: 25 * time.Second}
	videoClient := &http.Client{Timeout: 60 * time.Second}

	var segs []rawSegment
	if len(rawSegs) > 0 {
		_ = json.Unmarshal(rawSegs, &segs)
	}

	var bundle InboundBundle
	var notes []string

	// 1. 展开引用消息（reply）：既拉取被引用文本，也把被引用消息里的图片/视频/语音/文件一起提取进来！
	seenReply := map[int64]bool{}
	var replyIDs []int64
	for _, s := range segs {
		if s.Type == "reply" {
			if id, err := strconv.ParseInt(strings.TrimSpace(fmt.Sprint(s.Data["id"])), 10, 64); err == nil && id != 0 && !seenReply[id] {
				seenReply[id] = true
				replyIDs = append(replyIDs, id)
			}
		}
	}
	for _, m := range replyCQRe.FindAllStringSubmatch(rawText, -1) {
		if len(m) >= 2 {
			if id, err := strconv.ParseInt(m[1], 10, 64); err == nil && id != 0 && !seenReply[id] {
				seenReply[id] = true
				replyIDs = append(replyIDs, id)
			}
		}
	}

	if fetcher != nil {
		for _, rid := range replyIDs {
			msgData, err := fetcher.GetMsg(ctx, rid)
			if err != nil || msgData == nil {
				log.Printf("[Media] 展开引用消息 id=%d 失败: %v", rid, err)
				continue
			}
			qSender := extractQuotedSender(msgData)
			qSegs := extractQuotedSegments(msgData)
			qText := summarizeQuotedText(qSegs, fmt.Sprint(msgData["raw_message"]))
			if qText != "" {
				notes = append(notes, fmt.Sprintf("【引用 %s 的消息】%s", qSender, qText))
			}
			// 把被引用消息的媒体段并入当前提取列表（图片/视频/语音/文件全都能看到！）
			segs = append(segs, qSegs...)
			log.Printf("[Media] 已展开引用消息 id=%d sender=%s segs=%d", rid, qSender, len(qSegs))
		}

		// 1b. 自动展开合并转发消息（forward）：1:1 对齐 Python _auto_expand_forward，不再让模型说“看不见里面”
		if ff, ok := fetcher.(ForwardFetcher); ok {
			seenFwd := map[string]bool{}
			var fwdIDs []string
			for _, s := range segs {
				if s.Type == "forward" {
					if fid := strField(s.Data, "id", "res_id"); fid != "" && !seenFwd[fid] {
						seenFwd[fid] = true
						fwdIDs = append(fwdIDs, fid)
					}
				}
			}
			for _, m := range forwardCQRe.FindAllStringSubmatch(rawText, -1) {
				if len(m) >= 2 {
					fid := strings.TrimSpace(m[1])
					if fid != "" && !seenFwd[fid] {
						seenFwd[fid] = true
						fwdIDs = append(fwdIDs, fid)
					}
				}
			}
			if len(fwdIDs) > 6 {
				fwdIDs = fwdIDs[:6]
			}
			for _, fid := range fwdIDs {
				nodes, err := ff.GetForwardMsg(ctx, fid)
				if err != nil || len(nodes) == 0 {
					log.Printf("[Media] 自动展开合并转发 id=%s 失败: %v", fid, err)
					continue
				}
				var lines []string
				fwdImgs, fwdFiles, fwdVideos, fwdAudios := 0, 0, 0, 0
				for idx, node := range nodes {
					if idx >= 80 {
						lines = append(lines, fmt.Sprintf("…（其余 %d 条节点已省略）", len(nodes)-80))
						break
					}
					nodeData := node
					if d, ok := node["data"].(map[string]any); ok && d != nil {
						nodeData = d
					}
					senderName := extractForwardNodeSender(nodeData)
					nSegs := extractForwardNodeSegments(nodeData)
					nText := summarizeQuotedText(nSegs, fmt.Sprint(nodeData["raw_message"]))
					if nText == "" {
						if cs, ok := nodeData["content"].(string); ok {
							nText = strings.TrimSpace(cs)
						}
					}
					if nText != "" {
						lines = append(lines, fmt.Sprintf("- %s：%s", senderName, nText))
					}
					// 宽松拉取合并转发里的文件/图片/视频/语音本体（文件基本不设低上限，满足批量保存需求）
					for _, ns := range nSegs {
						switch ns.Type {
						case "image":
							if fwdImgs < maxImages {
								segs = append(segs, ns)
								fwdImgs++
							}
						case "file":
							if fwdFiles < 50 {
								segs = append(segs, ns)
								fwdFiles++
							}
						case "video":
							if fwdVideos < 6 {
								segs = append(segs, ns)
								fwdVideos++
							}
						case "record":
							if fwdAudios < 8 {
								segs = append(segs, ns)
								fwdAudios++
							}
						}
					}
				}
				if len(lines) > 0 {
					joined := strings.Join(lines, "\n")
					if r := []rune(joined); len(r) > 6000 {
						joined = string(r[:6000]) + "\n…（合并转发过长已截断）"
					}
					notes = append(notes, fmt.Sprintf("【自动展开的合并转发(%d条)】\n%s", len(nodes), joined))
					log.Printf("[Media] 已自动展开合并转发 id=%s nodes=%d chars=%d", fid, len(nodes), len([]rune(joined)))
				}
			}
		}
	}

	// 2. 逐段提取图片、视频、语音、群/私聊文件
	for _, seg := range segs {
		switch seg.Type {
		case "image":
			if len(bundle.Images) >= maxImages {
				continue
			}
			data, mime, ok := fetchSegmentBytes(ctx, client, fetcher, groupID, seg.Data, 10<<20)
			if !ok || len(data) == 0 {
				continue
			}
			if !strings.HasPrefix(mime, "image/") {
				mime = detectImageMime(data)
			}
			subType := strings.TrimSpace(fmt.Sprint(seg.Data["sub_type"]))
			sum := sha256.Sum256(data)
			bundle.Images = append(bundle.Images, ImageItem{
				Hash:   hex.EncodeToString(sum[:8]),
				Data:   data,
				Mime:   mime,
				IsMeme: subType == "1" || subType == "1.0",
			})

		case "video":
			if skipAVTranscode {
				notes = append(notes, "[收到群视频]")
				continue
			}
			vPath, vMime, cleanup, ok := fetchSegmentToFile(ctx, videoClient, fetcher, groupID, seg.Data, maxVideoFetchBytes)
			if !ok || vPath == "" {
				notes = append(notes, "[收到视频，但 NapCat 未能拉取到视频文件数据或视频体积超过 120MB]")
				continue
			}
			res, err := CompressVideoFileForLLM(ctx, vPath, vMime, maxMediaBytes)
			cleanup()
			if err != nil {
				notes = append(notes, fmt.Sprintf("[收到视频，处理失败：%v]", err))
				continue
			}
			bundle.Media = append(bundle.Media, MediaItem{Kind: "video", Mime: res.Mime, Data: res.Data})
			if res.Compressed {
				log.Printf("[Media] 已拉取并智能压制群视频 (%s, %.2f MB -> %.2f MB, %s)", res.ProfileLabel, float64(res.OriginalBytes)/(1024*1024), float64(res.FinalBytes)/(1024*1024), res.Mime)
				if res.LowDetailHint {
					notes = append(notes, fmt.Sprintf("[提示：该长视频已压缩为 %s 低帧率轻量版供完整观看，画面极小文字可能偏糊请勿猜测]", res.ProfileLabel))
				}
			} else {
				log.Printf("[Media] 已拉取视频 (%d KB, %s)", len(res.Data)/1024, res.Mime)
			}

		case "record":
			if skipAVTranscode {
				notes = append(notes, "[收到语音]")
				continue
			}
			data, mime, ok := fetchSegmentBytes(ctx, client, fetcher, groupID, seg.Data, maxMediaBytes)
			if !ok || len(data) == 0 {
				notes = append(notes, "[收到语音，但未能拉取到音频文件]")
				continue
			}
			comp, cMime, err := prepareMediaForLLM(ctx, data, "audio", mime, maxMediaBytes)
			if err != nil {
				notes = append(notes, fmt.Sprintf("[收到语音，转码失败：%v]", err))
				continue
			}
			bundle.Media = append(bundle.Media, MediaItem{Kind: "audio", Mime: cMime, Data: comp})
			log.Printf("[Media] 已拉取语音 (%d KB -> %d KB, %s)", len(data)/1024, len(comp)/1024, cMime)

		case "file":
			fname := strField(seg.Data, "name", "file")
			if fname == "" {
				fname = "unnamed_file"
			}
			ext := strings.ToLower(filepath.Ext(fname))
			fPath, fMime, cleanup, ok := fetchSegmentToFile(ctx, videoClient, fetcher, groupID, seg.Data, maxVideoFetchBytes)
			if !ok || fPath == "" {
				notes = append(notes, fmt.Sprintf("[收到文件 %s，但 QQ 协议端未返回可用下载链接或体积超过 120MB，未能拉取本体]", fname))
				continue
			}
			// 无论文件类型（压缩包/音频/视频/文档/图片），一律自动落盘持久化到 output/received_files/ 供幽夜或小女仆随时读写发送
			savedRel, savedSize, saveErr := saveReceivedFileToDisk(fPath, fname)
			if saveErr == nil && savedRel != "" {
				notes = append(notes, fmt.Sprintf("【已自动保存接收文件】%s (%s) -> 本地路径：%s", fname, formatByteSize(savedSize), savedRel))
				log.Printf("[Media] 已保存接收文件 %s (%s) -> %s", fname, formatByteSize(savedSize), savedRel)
			}
			switch ext {
			case ".mp4", ".mov", ".webm", ".mkv", ".m4v":
				if skipAVTranscode {
					cleanup()
					continue
				}
				res, err := CompressVideoFileForLLM(ctx, fPath, fMime, maxMediaBytes)
				cleanup()
				if err != nil {
					notes = append(notes, fmt.Sprintf("[收到视频文件 %s，画面分析失败：%v]", fname, err))
					continue
				}
				bundle.Media = append(bundle.Media, MediaItem{Kind: "video", Mime: res.Mime, Data: res.Data})
				if res.Compressed && res.LowDetailHint {
					notes = append(notes, fmt.Sprintf("[提示：视频文件 %s 已压缩为 %s 轻量版，画面极小文字请勿猜测]", fname, res.ProfileLabel))
				}
			case ".mp3", ".wav", ".flac", ".ogg", ".opus", ".m4a", ".aac", ".amr":
				if skipAVTranscode {
					cleanup()
					continue
				}
				comp, cMime, err := PrepareAudioFileForLLM(ctx, fPath, fMime, maxMediaBytes)
				cleanup()
				if err != nil {
					notes = append(notes, fmt.Sprintf("[收到音频文件 %s，转码失败：%v]", fname, err))
					continue
				}
				bundle.Media = append(bundle.Media, MediaItem{Kind: "audio", Path: savedRel, Mime: cMime, Data: comp})
			case ".png", ".jpg", ".jpeg", ".webp", ".gif":
				data, rErr := readFileUpTo(fPath, 10<<20)
				cleanup()
				if rErr == nil && len(data) > 0 && len(bundle.Images) < maxImages {
					sum := sha256.Sum256(data)
					bundle.Images = append(bundle.Images, ImageItem{
						Hash: hex.EncodeToString(sum[:8]), Data: data, Mime: detectImageMime(data),
					})
				}
			default:
				if IsReadableDocumentExt(ext) {
					txt, docKind, dErr := ExtractDocumentText(ctx, fPath)
					cleanup()
					if dErr == nil && strings.TrimSpace(txt) != "" {
						runes := []rune(txt)
						totalRunes := len(runes)
						preview := txt
						if totalRunes > 8000 {
							preview = string(runes[:8000]) + fmt.Sprintf("\n…（正文共 %d 字，已展示前 8000 字；如需查看后续内容请调用 read_received_file 传 offset=8000）", totalRunes)
						}
						notes = append(notes, fmt.Sprintf("【收到%s %s】\n%s", docKind, fname, preview))
					} else if dErr != nil {
						notes = append(notes, fmt.Sprintf("[收到文件 %s，自动解析正文失败：%v]", fname, dErr))
					}
				} else {
					cleanup()
					if savedRel == "" {
						notes = append(notes, fmt.Sprintf("[收到文件 %s (%s)]", fname, formatByteSize(savedSize)))
					}
				}
			}
		}
	}

	bundle.ExtraNote = strings.Join(notes, "\n")
	return bundle
}

// ExtractOneBotImages 兼容旧调用，只返回图片列表。
func ExtractOneBotImages(ctx context.Context, rawSegs json.RawMessage, maxImages int) []ImageItem {
	return ExtractInboundBundle(ctx, nil, 0, "", rawSegs, maxImages, 18).Images
}

func strField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			s := strings.TrimSpace(fmt.Sprint(v))
			if s != "" && s != "<nil>" {
				return s
			}
		}
	}
	return ""
}

func extractQuotedSender(msgData map[string]any) string {
	if sm, ok := msgData["sender"].(map[string]any); ok {
		if card := strField(sm, "card"); card != "" {
			return card
		}
		if nick := strField(sm, "nickname"); nick != "" {
			return nick
		}
	}
	return "群友"
}

func extractQuotedSegments(msgData map[string]any) []rawSegment {
	raw, ok := msgData["message"]
	if !ok || raw == nil {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var segs []rawSegment
	_ = json.Unmarshal(b, &segs)
	return segs
}

func extractForwardNodeSender(node map[string]any) string {
	if s := strField(node, "nickname", "name"); s != "" {
		return s
	}
	if sm, ok := node["sender"].(map[string]any); ok {
		if card := strField(sm, "card"); card != "" {
			return card
		}
		if nick := strField(sm, "nickname"); nick != "" {
			return nick
		}
	}
	return "群友"
}

func extractForwardNodeSegments(node map[string]any) []rawSegment {
	for _, key := range []string{"message", "content"} {
		raw, ok := node[key]
		if !ok || raw == nil {
			continue
		}
		if _, isStr := raw.(string); isStr {
			continue
		}
		b, err := json.Marshal(raw)
		if err != nil {
			continue
		}
		var segs []rawSegment
		if json.Unmarshal(b, &segs) == nil && len(segs) > 0 {
			return segs
		}
	}
	return nil
}

func summarizeQuotedText(segs []rawSegment, fallbackRaw string) string {
	var parts []string
	for _, s := range segs {
		switch s.Type {
		case "text":
			if t := strField(s.Data, "text"); t != "" {
				parts = append(parts, t)
			}
		case "image":
			parts = append(parts, "[图片]")
		case "face", "mface":
			parts = append(parts, pipeline.FormatSegmentFace(s.Type, s.Data))
		case "video":
			parts = append(parts, "[视频]")
		case "record":
			parts = append(parts, "[语音]")
		case "file":
			parts = append(parts, "[文件:"+strField(s.Data, "file", "name")+"]")
		case "json":
			if card := summarizeInboundJSONCard(strField(s.Data, "data")); card != "" {
				parts = append(parts, card)
			} else {
				parts = append(parts, "[卡片消息]")
			}
		}
	}
	out := strings.TrimSpace(strings.Join(parts, " "))
	if out == "" && fallbackRaw != "" && fallbackRaw != "<nil>" {
		out = pipeline.SanitizeUserText(fallbackRaw)
	}
	if r := []rune(out); len(r) > 360 {
		out = string(r[:360]) + "…"
	}
	return out
}

func summarizeInboundJSONCard(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "{") {
		return ""
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(raw), &root); err != nil {
		return ""
	}
	pick := func(m map[string]any, keys ...string) string {
		for _, k := range keys {
			if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
		return ""
	}
	var source, title, link string
	prompt := pick(root, "prompt")
	if meta, ok := root["meta"].(map[string]any); ok {
		for _, sec := range []string{"detail_1", "news", "music", "video", "miniapp"} {
			sub, ok := meta[sec].(map[string]any)
			if !ok {
				continue
			}
			if source == "" {
				source = pick(sub, "title", "tag")
			}
			if title == "" {
				title = pick(sub, "desc", "title")
			}
			if link == "" {
				link = pick(sub, "qqdocurl", "jumpUrl", "url", "musicUrl", "shareUrl")
			}
		}
	}
	if title == "" {
		title = prompt
	}
	if title == "" && link == "" {
		return ""
	}
	if source == title {
		source = ""
	}
	prefix := "[分享卡片]"
	if source != "" {
		prefix = fmt.Sprintf("[分享卡片·%s]", source)
	}
	var bits []string
	bits = append(bits, prefix)
	if title != "" {
		bits = append(bits, title)
	}
	if link != "" {
		bits = append(bits, "链接："+link)
	}
	return strings.Join(bits, " ")
}

// fetchSegmentBytes 依次尝试：1) segment.url 直下；2) 本地可读路径；3) NapCat get_file (base64/url/file)；4) 群文件 get_group_file_url。
func fetchSegmentBytes(
	ctx context.Context,
	client *http.Client,
	fetcher OneBotFetcher,
	groupID int64,
	data map[string]any,
	maxBytes int64,
) ([]byte, string, bool) {
	// 1. 直接 HTTP URL
	if u := strField(data, "url"); strings.HasPrefix(u, "http") {
		if b, mime, err := downloadBytes(ctx, client, u, maxBytes); err == nil && len(b) > 0 {
			return b, mime, true
		}
	}
	// 2. 本地文件可读（宿主机同路径）
	if lp := strField(data, "path", "file"); lp != "" && !strings.HasPrefix(lp, "http") {
		if info, err := os.Stat(lp); err == nil && !info.IsDir() && info.Size() > 0 && info.Size() <= maxBytes {
			if b, err := os.ReadFile(lp); err == nil {
				return b, http.DetectContentType(b), true
			}
		}
	}
	if fetcher == nil {
		return nil, "", false
	}
	// 3. 调用 NapCat get_file
	fileID := strField(data, "file_id", "file")
	if fileID != "" {
		if res, err := fetcher.GetFile(ctx, fileID); err == nil && res != nil {
			if b64 := strField(res, "base64"); b64 != "" {
				if maxBytes <= 0 || int64(base64.StdEncoding.DecodedLen(len(b64))) <= maxBytes {
					if raw, err := base64.StdEncoding.DecodeString(b64); err == nil && len(raw) > 0 && (maxBytes <= 0 || int64(len(raw)) <= maxBytes) {
						return raw, http.DetectContentType(raw), true
					}
				}
			}
			if u := strField(res, "url"); strings.HasPrefix(u, "http") {
				if b, mime, err := downloadBytes(ctx, client, u, maxBytes); err == nil && len(b) > 0 {
					return b, mime, true
				}
			}
			if lp := strField(res, "file"); lp != "" {
				if info, err := os.Stat(lp); err == nil && !info.IsDir() && info.Size() > 0 && info.Size() <= maxBytes {
					if b, err := os.ReadFile(lp); err == nil {
						return b, http.DetectContentType(b), true
					}
				}
			}
		}
	}
	// 4. 群文件专用直链兜底
	if groupID > 0 && fileID != "" {
		var busid int64
		if bv := strField(data, "busid"); bv != "" {
			busid, _ = strconv.ParseInt(strings.TrimSuffix(bv, ".0"), 10, 64)
		}
		if u, err := fetcher.GetGroupFileURL(ctx, groupID, fileID, busid); err == nil && strings.HasPrefix(u, "http") {
			if b, mime, err := downloadBytes(ctx, client, u, maxBytes); err == nil && len(b) > 0 {
				return b, mime, true
			}
		}
	}
	return nil, "", false
}

// fetchSegmentToFile 将大体积视频优先零拷贝复用本地文件或流式落盘到临时文件，避免把百兆视频整块读进内存。
func fetchSegmentToFile(
	ctx context.Context,
	client *http.Client,
	fetcher OneBotFetcher,
	groupID int64,
	data map[string]any,
	maxBytes int64,
) (filePath, mime string, cleanup func(), ok bool) {
	noop := func() {}
	// 1. 本地文件可读（零拷贝）
	if lp := strField(data, "path", "file"); lp != "" && !strings.HasPrefix(lp, "http") {
		if info, err := os.Stat(lp); err == nil && !info.IsDir() && info.Size() > 0 && info.Size() <= maxBytes {
			return lp, "", noop, true
		}
	}
	// 2. 直接 HTTP URL 流式落盘
	if u := strField(data, "url"); strings.HasPrefix(u, "http") {
		if p, m, err := downloadToTempFile(ctx, client, u, maxBytes); err == nil {
			return p, m, func() { _ = os.Remove(p) }, true
		}
	}
	if fetcher == nil {
		return "", "", noop, false
	}
	// 3. 调用 NapCat get_file
	fileID := strField(data, "file_id", "file")
	if fileID != "" {
		if res, err := fetcher.GetFile(ctx, fileID); err == nil && res != nil {
			if lp := strField(res, "file"); lp != "" {
				if info, err := os.Stat(lp); err == nil && !info.IsDir() && info.Size() > 0 && info.Size() <= maxBytes {
					return lp, "", noop, true
				}
			}
			if u := strField(res, "url"); strings.HasPrefix(u, "http") {
				if p, m, err := downloadToTempFile(ctx, client, u, maxBytes); err == nil {
					return p, m, func() { _ = os.Remove(p) }, true
				}
			}
			if b64 := strField(res, "base64"); b64 != "" {
				if maxBytes <= 0 || int64(base64.StdEncoding.DecodedLen(len(b64))) <= maxBytes {
					if raw, err := base64.StdEncoding.DecodeString(b64); err == nil && len(raw) > 0 && (maxBytes <= 0 || int64(len(raw)) <= maxBytes) {
						if tmp, err := os.CreateTemp("", "youye_seg_vid_*.mp4"); err == nil {
							p := tmp.Name()
							_, wErr := tmp.Write(raw)
							_ = tmp.Close()
							if wErr == nil {
								return p, http.DetectContentType(raw), func() { _ = os.Remove(p) }, true
							}
							_ = os.Remove(p)
						}
					}
				}
			}
		}
	}
	// 4. 群文件专用直链流式落盘兜底
	if groupID > 0 && fileID != "" {
		var busid int64
		if bv := strField(data, "busid"); bv != "" {
			busid, _ = strconv.ParseInt(strings.TrimSuffix(bv, ".0"), 10, 64)
		}
		if u, err := fetcher.GetGroupFileURL(ctx, groupID, fileID, busid); err == nil && strings.HasPrefix(u, "http") {
			if p, m, err := downloadToTempFile(ctx, client, u, maxBytes); err == nil {
				return p, m, func() { _ = os.Remove(p) }, true
			}
		}
	}
	return "", "", noop, false
}

func downloadToTempFile(ctx context.Context, client *http.Client, targetURL string, maxBytes int64) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return "", "", fmt.Errorf("文件体积超限")
	}
	tmp, err := os.CreateTemp("", "youye_dl_vid_*.mp4")
	if err != nil {
		return "", "", err
	}
	p := tmp.Name()
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, maxBytes+1))
	_ = tmp.Close()
	if err != nil || n <= 0 || n > maxBytes {
		_ = os.Remove(p)
		if err != nil {
			return "", "", err
		}
		return "", "", fmt.Errorf("下载体积异常或超限")
	}
	mime := resp.Header.Get("Content-Type")
	if idx := strings.IndexByte(mime, ';'); idx > 0 {
		mime = mime[:idx]
	}
	return p, strings.TrimSpace(mime), nil
}

func downloadBytes(ctx context.Context, client *http.Client, targetURL string, maxBytes int64) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if maxBytes > 0 && resp.ContentLength > maxBytes {
		return nil, "", fmt.Errorf("文件体积超限")
	}
	var reader io.Reader = resp.Body
	if maxBytes > 0 {
		reader = io.LimitReader(resp.Body, maxBytes+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, "", err
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, "", fmt.Errorf("文件体积超限")
	}
	mime := resp.Header.Get("Content-Type")
	if idx := strings.IndexByte(mime, ';'); idx > 0 {
		mime = mime[:idx]
	}
	return data, strings.TrimSpace(mime), nil
}

func detectImageMime(data []byte) string {
	mime := http.DetectContentType(data)
	if strings.HasPrefix(mime, "image/") {
		return mime
	}
	return "image/jpeg"
}

// prepareMediaForLLM 若视频/音频超过 maxBytes 或为 .amr/.silk 等不常见格式，调用宿主 ffmpeg 轻量压制转码。
func prepareMediaForLLM(ctx context.Context, raw []byte, kind, mime string, maxBytes int64) ([]byte, string, error) {
	if kind == "video" {
		if int64(len(raw)) <= maxBytes && (strings.Contains(mime, "mp4") || strings.Contains(mime, "webm") || strings.Contains(mime, "quicktime")) {
			return raw, "video/mp4", nil
		}
		tmpIn, err := os.CreateTemp("", "youye_vid_in_*")
		if err != nil {
			return nil, "", err
		}
		inPath := tmpIn.Name()
		_, _ = tmpIn.Write(raw)
		_ = tmpIn.Close()
		defer os.Remove(inPath)
		res, err := CompressVideoFileForLLM(ctx, inPath, mime, maxBytes)
		if err != nil {
			return nil, "", err
		}
		return res.Data, res.Mime, nil
	}

	// audio
	tmpIn, err := os.CreateTemp("", "youye_aud_in_*")
	if err != nil {
		return nil, "", err
	}
	inPath := tmpIn.Name()
	_, _ = tmpIn.Write(raw)
	_ = tmpIn.Close()
	defer os.Remove(inPath)
	return PrepareAudioFileForLLM(ctx, inPath, mime, maxBytes)
}

type cachedMedia struct {
	Text    string
	Channel string
}

// VisionFallbackAnalyzer 实现全能媒体解析器：
// - 图片缓存 + 视觉模型二次识图；
// - 视频/语音按当前激活线路（支持 /切换模型 与熔断联动）走 3 层瀑布流：
//   1) Gemini 原生 v1beta/models/{model}:generateContent (inline_data)；
//   2) 网关未开放 v1beta 时自动兼容 OpenAI /v1/chat/completions 多模态格式；
//   3) 备线（DeepSeek）或原生均不可用时，视频自动走 ffmpeg 抽 4 帧给视觉模型兜底。
type VisionFallbackAnalyzer struct {
	cfg    *config.Config
	client *http.Client

	mu         sync.RWMutex
	cache      map[string]string
	mediaCache map[string]cachedMedia
}

func NewVisionFallbackAnalyzer(cfg *config.Config) *VisionFallbackAnalyzer {
	return &VisionFallbackAnalyzer{
		cfg:        cfg,
		client:     &http.Client{Timeout: 120 * time.Second},
		cache:      map[string]string{},
		mediaCache: map[string]cachedMedia{},
	}
}

func (a *VisionFallbackAnalyzer) LookupImageCache(hash string) (string, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	v, ok := a.cache[hash]
	return v, ok
}

func (a *VisionFallbackAnalyzer) DescribeImage(ctx context.Context, img ImageItem) (string, error) {
	apiCfg := a.cfg.GetAPIConfig()
	modelCfg := a.cfg.GetModelConfig()
	baseURL := strings.TrimRight(strings.TrimSpace(apiCfg.ImageProcessURL), "/")
	apiKey := strings.TrimSpace(apiCfg.ImageProcessAPIKey)
	model := strings.TrimSpace(modelCfg.Vision)
	if baseURL == "" || apiKey == "" || model == "" {
		return "", fmt.Errorf("vision fallback not configured")
	}
	mime := img.Mime
	if mime == "" {
		mime = "image/jpeg"
	}
	prompt := "用 30 字以内客观描述这张图片的主要画面与文字。"
	if img.IsMeme {
		prompt = "用 20 字以内客观描述这张表情包的画面动作和配文，不要替我下情绪结论。"
	}
	return a.callVisionSingle(ctx, baseURL, apiKey, model, prompt, mime, img.Data, img.Hash)
}

func (a *VisionFallbackAnalyzer) callVisionSingle(ctx context.Context, baseURL, apiKey, model, prompt, mime string, data []byte, cacheHash string) (string, error) {
	payload := map[string]any{
		"model":      model,
		"max_tokens": 180,
		"messages": []map[string]any{
			{
				"role": "user",
				"content": []map[string]any{
					{"type": "text", "text": prompt},
					{"type": "image_url", "image_url": map[string]any{
						"url": fmt.Sprintf("data:%s;base64,%s", mime, base64.StdEncoding.EncodeToString(data)),
					}},
				},
			},
		},
	}
	body, _ := json.Marshal(payload)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/chat/completions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := a.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&parsed); err != nil || len(parsed.Choices) == 0 {
		return "", fmt.Errorf("vision decode failed")
	}
	desc := strings.TrimSpace(parsed.Choices[0].Message.Content)
	if cacheHash != "" && desc != "" {
		a.mu.Lock()
		if len(a.cache) > 512 {
			a.cache = map[string]string{}
		}
		a.cache[cacheHash] = desc
		a.mu.Unlock()
	}
	return desc, nil
}

// AnalyzeNativeMedia 兼容旧签名：自动按当前 ActiveProfile 解析视频/语音（支持双核自动借用备线）。
func (a *VisionFallbackAnalyzer) AnalyzeNativeMedia(ctx context.Context, item MediaItem) (string, error) {
	primary, _ := a.cfg.PrimaryAndBackupRoutes()
	text, _, err := a.AnalyzeMedia(ctx, item, primary)
	return text, err
}

func isGeminiModel(model string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(model)), "gemini")
}

// resolveNativeMediaRoute 校验传入线路是否支持指定原生媒体（audio/video）；
// 若不支持且配置了支持该原生能力的另一条线路（双核互补），自动借用另一条线路。
func (a *VisionFallbackAnalyzer) resolveNativeMediaRoute(kind string, route config.ModelRoute) (effective config.ModelRoute, supported bool, borrowed bool) {
	supportsKind := func(r config.ModelRoute) bool {
		if strings.TrimSpace(r.Model) == "" || strings.TrimSpace(r.BaseURL) == "" {
			return false
		}
		return (kind == "video" && r.Capabilities.NativeVideo) || (kind == "audio" && r.Capabilities.NativeAudio)
	}
	if supportsKind(route) {
		return route, true, false
	}
	if a.cfg != nil {
		if alt, ok := a.cfg.NativeMediaRoute(kind); ok {
			// 仅在备用配置具备真实凭据或与当前路由同网关时借用，避免未配置凭据的默认模板误触发外网请求
			if strings.TrimSpace(alt.APIKey) != "" || (strings.TrimSpace(route.BaseURL) != "" && strings.EqualFold(strings.TrimRight(alt.BaseURL, "/"), strings.TrimRight(route.BaseURL, "/"))) {
				return alt, true, true
			}
		}
	}
	return route, false, false
}

// AnalyzeMedia 按当前激活模型线路执行 3 层音视频解析瀑布流，并返回命中的渠道标签。
func (a *VisionFallbackAnalyzer) AnalyzeMedia(ctx context.Context, item MediaItem, route config.ModelRoute) (string, string, error) {
	return a.AnalyzeMediaWithQuestion(ctx, item, route, "")
}

// AnalyzeMediaWithQuestion 结合当前群友/主人的具体提问（如“最后一句是不是有处理”）按 3 层瀑布流精准解析音频或视频：
// - 主线不支持原生音视频时自动借用支持原生音视频的备线（双核互补）；
// - 非 Gemini 模型跳过无谓的 v1beta 探测，直接走 OpenAI 兼容多模态格式；
// - 问题不同时不复用旧通用概要缓存，避免二次追问返回“日语女声唱歌”之类的敷衍旧缓存；
// - 针对歌曲/混音作品重点关注段落变化、尾音混响/延迟/滤波效果、人声与伴奏细节。
func (a *VisionFallbackAnalyzer) AnalyzeMediaWithQuestion(ctx context.Context, item MediaItem, route config.ModelRoute, userQuestion string) (string, string, error) {
	kind := strings.ToLower(strings.TrimSpace(item.Kind))
	origModel := route.Model
	effRoute, nativeSupported, borrowed := a.resolveNativeMediaRoute(kind, route)
	if borrowed {
		log.Printf("[Media] 当前线路 %s 不支持原生%s，自动借用备线 %s", origModel, kind, effRoute.Model)
	}
	route = effRoute
	q := strings.TrimSpace(userQuestion)
	if r := []rune(q); len(r) > 200 {
		q = string(r[:200])
	}
	sum := sha256.Sum256(item.Data)
	qHash := ""
	if q != "" {
		qh := sha256.Sum256([]byte(q))
		qHash = ":" + hex.EncodeToString(qh[:6])
	}
	modeKey := "fallback"
	if nativeSupported {
		modeKey = "native:" + route.Model
	}
	ck := modeKey + ":" + kind + ":" + hex.EncodeToString(sum[:10]) + qHash
	a.mu.RLock()
	if hit, ok := a.mediaCache[ck]; ok && hit.Text != "" {
		a.mu.RUnlock()
		return hit.Text, hit.Channel + "·缓存", nil
	}
	a.mu.RUnlock()

	saveCache := func(text, ch string) {
		if text == "" {
			return
		}
		a.mu.Lock()
		if len(a.mediaCache) > 256 {
			a.mediaCache = map[string]cachedMedia{}
		}
		a.mediaCache[ck] = cachedMedia{Text: text, Channel: ch}
		a.mu.Unlock()
	}

	if !nativeSupported {
		log.Printf("[Media] 当前模型 %s 不支持原生%s且无可用原生备线，走非原生兜底", route.Model, kind)
		if kind == "video" {
			text, err := a.AnalyzeVideo(ctx, item)
			if err == nil {
				saveCache(text, "ffmpeg抽帧兜底")
			}
			return text, "ffmpeg抽帧兜底", err
		}
		text, err := a.TranscribeAudio(ctx, item)
		return text, "非原生语音", err
	}

	var prompt string
	switch kind {
	case "audio":
		if q != "" {
			prompt = fmt.Sprintf(
				"请认真、完整地聆听这段音频，重点回答用户的提问：「%s」。\n"+
					"如果是歌曲或混音作品，请不要只概括成一句话，而是重点关注用户提到的位置（尤其是结尾/最后一句或指定段落）有没有明显混音与人声处理（如延迟 Delay/回声、大混响 Reverb、电话/Radio 带通滤波、Auto-Tune/电音修音、失真、淡出/切干、和声叠轨等），同时简要描述歌曲风格、演唱情绪与乐器编排（200~350字）。如果听不清或不能确定细节请如实说明，绝不编造。",
				q,
			)
		} else {
			prompt = "请完整聆听这段音频并用中文详细但客观地描述（约180~280字，不要用一两句话敷衍）：1) 类型是人声说话、歌曲还是纯器乐；2) 若是说话/唱歌，写出听清的核心内容/语言/歌词情绪、唱腔咬字与风格；3) 若是歌曲，说明主要配器、全曲段落变化以及整体混音听感（如声场、人声混响/延迟、结尾收尾方式）。没听清的部分绝不编造。"
		}
	default:
		if q != "" {
			prompt = fmt.Sprintf(
				"请仔细看并听这段视频（含完整画面与音轨），重点回答用户提问：「%s」。说明画面主体变化、字幕或语音歌词细节以及音频氛围（200~350字），没看清/没听清请如实说明。",
				q,
			)
		} else {
			prompt = "请仔细看这段视频（含画面与声音），用客观中文描述（约180~250字）：1) 画面主体、动作与分镜变化；2) 听清的对白、歌声/歌词或画面文字（没听清别编）；3) 背景音乐或语气氛围。"
		}
	}

	chPrefix := ""
	if borrowed {
		chPrefix = "备线"
	}

	// Tier 1: Gemini 原生 v1beta inline_data（仅 Gemini 模型尝试，非 Gemini 跳过节省一次往返）
	var v1Err error
	if isGeminiModel(route.Model) {
		var text string
		text, v1Err = callGeminiV1BetaInline(ctx, a.client, route.BaseURL, route.APIKey, route.Model, item.Mime, item.Data, prompt)
		if v1Err == nil && strings.TrimSpace(text) != "" {
			ch := chPrefix + "Gemini原生(v1beta)"
			saveCache(text, ch)
			return text, ch, nil
		}
		log.Printf("[Media] Gemini v1beta %s 不可用 (%v)，尝试 OpenAI 兼容多模态格式 (model=%s)", kind, v1Err, route.Model)
	}

	// Tier 2: OpenAI 兼容多模态格式（非 Gemini 原生模型首选，或 Gemini 网关未开放 v1beta 时回退）
	oaiText, oaiErr := callOpenAINativeMedia(ctx, a.client, route.BaseURL, route.APIKey, route.Model, kind, item.Mime, item.Data, prompt)
	if oaiErr == nil && strings.TrimSpace(oaiText) != "" {
		ch := chPrefix + "OpenAI原生兼容"
		saveCache(oaiText, ch)
		return oaiText, ch, nil
	}

	// Tier 3: 原生均失败时降级本地抽帧兜底
	log.Printf("[Media] 原生 %s 渠道均失败 (model=%s v1beta=%v | openai=%v)，降级本地兜底", kind, route.Model, v1Err, oaiErr)
	if kind == "video" {
		fbText, fbErr := a.AnalyzeVideo(ctx, item)
		if fbErr == nil {
			saveCache(fbText, "ffmpeg抽帧兜底")
		}
		return fbText, "ffmpeg抽帧兜底", fbErr
	}
	return "", "原生失败", fmt.Errorf("v1beta=%v; openai=%v", v1Err, oaiErr)
}

// AudioCompareEntry 表示同场 A/B 对比听音中的其中一段音频。
type AudioCompareEntry struct {
	Label string
	Mime  string
	Data  []byte
}

// AnalyzeAudioCompare 将多段音频（如 A 版与 B 版混音）在同一次多模态请求中并行送听，实现真正 A/B 盲听级对比。
func (a *VisionFallbackAnalyzer) AnalyzeAudioCompare(ctx context.Context, entries []AudioCompareEntry, route config.ModelRoute, question string) (string, string, error) {
	if len(entries) == 0 {
		return "", "", fmt.Errorf("未提供可对比的音频")
	}
	origModel := route.Model
	effRoute, supported, borrowed := a.resolveNativeMediaRoute("audio", route)
	if !supported {
		return "", "", fmt.Errorf("当前激活模型 %s 及备线均不支持原生多音频输入对比", origModel)
	}
	if borrowed {
		log.Printf("[Media] A/B 对比听音：主线 %s 不支持原生音频，自动借用备线 %s", origModel, effRoute.Model)
	}
	route = effRoute
	var labelDesc []string
	for i, e := range entries {
		labelDesc = append(labelDesc, fmt.Sprintf("第 %d 段音频=%s", i+1, e.Label))
	}
	q := strings.TrimSpace(question)
	if q == "" {
		q = "请从人声位置、伴奏比例、高低频平衡、声场/混响与母带响度等方面详细对比这两段音频的异同与优劣。"
	}
	prompt := fmt.Sprintf(
		"以下是同一场 A/B 对比的 %d 段音频（按顺序依次为：%s）。\n请认真对比细听并直接回答提问：「%s」。\n要求：逐项对比差异（人声清晰度与贴耳度、齿音与高频毛刺、伴奏掩蔽程度、延迟/混响空间感、低频下潜与整体响度），指出哪一版更优或各自还要调整哪里（250~450字）。未听清处绝不编造。",
		len(entries), strings.Join(labelDesc, "；"), q,
	)

	var v1Parts []map[string]any
	var oaiParts []map[string]any
	oaiParts = append(oaiParts, map[string]any{"type": "text", "text": prompt})
	for i, e := range entries {
		b64 := base64.StdEncoding.EncodeToString(e.Data)
		v1Parts = append(v1Parts, map[string]any{"text": fmt.Sprintf("【音频 %c：%s】", 'A'+i, e.Label)})
		v1Parts = append(v1Parts, map[string]any{
			"inline_data": map[string]any{"mime_type": e.Mime, "data": b64},
		})
		lowM := strings.ToLower(e.Mime)
		shortFmt := "mp3"
		switch {
		case strings.Contains(lowM, "wav"):
			shortFmt = "wav"
		case strings.Contains(lowM, "flac"):
			shortFmt = "flac"
		case strings.Contains(lowM, "ogg"):
			shortFmt = "ogg"
		case strings.Contains(lowM, "aac"):
			shortFmt = "aac"
		case strings.Contains(lowM, "mp4"), strings.Contains(lowM, "m4a"):
			shortFmt = "mp4"
		}
		oaiParts = append(oaiParts, map[string]any{"type": "text", "text": fmt.Sprintf("【音频 %c：%s】", 'A'+i, e.Label)})
		oaiParts = append(oaiParts, map[string]any{
			"type":        "input_audio",
			"input_audio": map[string]any{"data": b64, "format": shortFmt},
		})
	}
	v1Parts = append(v1Parts, map[string]any{"text": prompt})

	chPrefix := ""
	if borrowed {
		chPrefix = "备线"
	}

	var v1Err error
	if isGeminiModel(route.Model) {
		var text string
		text, v1Err = callGeminiV1BetaParts(ctx, a.client, route.BaseURL, route.APIKey, route.Model, v1Parts)
		if v1Err == nil && strings.TrimSpace(text) != "" {
			return text, chPrefix + "Gemini原生多轨对比(v1beta)", nil
		}
	}
	oaiText, oaiErr := callOpenAIParts(ctx, a.client, route.BaseURL, route.APIKey, route.Model, oaiParts)
	if oaiErr == nil && strings.TrimSpace(oaiText) != "" {
		return oaiText, chPrefix + "OpenAI原生多轨对比", nil
	}
	return "", "对比失败", fmt.Errorf("v1beta=%v; openai=%v", v1Err, oaiErr)
}

func callOpenAINativeMedia(ctx context.Context, client *http.Client, baseURL, apiKey, model, kind, mime string, data []byte, prompt string) (string, error) {
	b64 := base64.StdEncoding.EncodeToString(data)
	var mediaBlock map[string]any
	if kind == "audio" {
		lowM := strings.ToLower(mime)
		shortFmt := "mp3"
		switch {
		case strings.Contains(lowM, "wav"):
			shortFmt = "wav"
		case strings.Contains(lowM, "flac"):
			shortFmt = "flac"
		case strings.Contains(lowM, "ogg"):
			shortFmt = "ogg"
		case strings.Contains(lowM, "aac"):
			shortFmt = "aac"
		case strings.Contains(lowM, "mp4"), strings.Contains(lowM, "m4a"):
			shortFmt = "mp4"
		}
		mediaBlock = map[string]any{
			"type": "input_audio",
			"input_audio": map[string]any{
				"data":   b64,
				"format": shortFmt,
			},
		}
	} else {
		if mime == "" {
			mime = "video/mp4"
		}
		mediaBlock = map[string]any{
			"type": "image_url",
			"image_url": map[string]any{
				"url": fmt.Sprintf("data:%s;base64,%s", mime, b64),
			},
		}
	}
	return callOpenAIParts(ctx, client, baseURL, apiKey, model, []map[string]any{
		{"type": "text", "text": prompt},
		mediaBlock,
	})
}

func callOpenAIParts(ctx context.Context, client *http.Client, baseURL, apiKey, model string, content []map[string]any) (string, error) {
	payload := map[string]any{
		"model":       model,
		"temperature": 0.2,
		"max_tokens":  900,
		"messages": []map[string]any{
			{
				"role":    "user",
				"content": content,
			},
		},
	}
	body, _ := json.Marshal(payload)
	endpoint := strings.TrimRight(strings.TrimSpace(baseURL), "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", fmt.Errorf("openai media HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512*1024)).Decode(&parsed); err != nil {
		return "", err
	}
	if len(parsed.Choices) == 0 || strings.TrimSpace(parsed.Choices[0].Message.Content) == "" {
		return "", fmt.Errorf("empty openai media response")
	}
	return strings.TrimSpace(parsed.Choices[0].Message.Content), nil
}

func callGeminiV1BetaInline(ctx context.Context, client *http.Client, baseURL, apiKey, model, mime string, data []byte, prompt string) (string, error) {
	return callGeminiV1BetaParts(ctx, client, baseURL, apiKey, model, []map[string]any{
		{"inline_data": map[string]any{
			"mime_type": mime,
			"data":      base64.StdEncoding.EncodeToString(data),
		}},
		{"text": prompt},
	})
}

func callGeminiV1BetaParts(ctx context.Context, client *http.Client, baseURL, apiKey, model string, parts []map[string]any) (string, error) {
	root := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	root = strings.TrimSuffix(root, "/v1")
	endpoint := fmt.Sprintf("%s/v1beta/models/%s:generateContent", root, model)
	payload := map[string]any{
		"contents": []map[string]any{
			{
				"role":  "user",
				"parts": parts,
			},
		},
		"generationConfig": map[string]any{
			"temperature":     0.2,
			"maxOutputTokens": 1200,
		},
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("x-goog-api-key", apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", fmt.Errorf("v1beta HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text    string `json:"text"`
					Thought bool   `json:"thought"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512*1024)).Decode(&parsed); err != nil {
		return "", err
	}
	var out, thoughtFallback []string
	if len(parsed.Candidates) > 0 {
		for _, p := range parsed.Candidates[0].Content.Parts {
			if t := strings.TrimSpace(p.Text); t != "" {
				if p.Thought {
					thoughtFallback = append(thoughtFallback, t)
				} else {
					out = append(out, t)
				}
			}
		}
	}
	if len(out) == 0 {
		out = thoughtFallback
	}
	if len(out) == 0 {
		return "", fmt.Errorf("empty v1beta response")
	}
	return strings.Join(out, "\n"), nil
}

func (a *VisionFallbackAnalyzer) TranscribeAudio(_ context.Context, _ MediaItem) (string, error) {
	return "", fmt.Errorf("当前备线不支持原生语音且未配置本地 Whisper，切回 Gemini 主线可原生听语音")
}

// AnalyzeVideo 非原生视频线路（例如 DeepSeek）兜底：用 ffmpeg 抽取 4 帧关键画面交给视觉模型概括。
func (a *VisionFallbackAnalyzer) AnalyzeVideo(ctx context.Context, item MediaItem) (string, error) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return "", fmt.Errorf("未安装 ffmpeg，无法对非原生模型抽帧解析视频")
	}
	tmpDir, err := os.MkdirTemp("", "youye_frames_*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpDir)
	inPath := filepath.Join(tmpDir, "in.mp4")
	if err := os.WriteFile(inPath, item.Data, 0o600); err != nil {
		return "", err
	}
	tctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tctx, ffmpeg, "-y", "-v", "error", "-i", inPath,
		"-vf", "fps=0.5,scale='min(640,iw)':-2", "-frames:v", "4", filepath.Join(tmpDir, "f_%02d.jpg"))
	if err := cmd.Run(); err != nil {
		return "", err
	}
	matches, _ := filepath.Glob(filepath.Join(tmpDir, "f_*.jpg"))
	if len(matches) == 0 {
		return "", fmt.Errorf("视频抽帧为空")
	}
	apiCfg := a.cfg.GetAPIConfig()
	modelCfg := a.cfg.GetModelConfig()
	baseURL := strings.TrimRight(strings.TrimSpace(apiCfg.ImageProcessURL), "/")
	apiKey := strings.TrimSpace(apiCfg.ImageProcessAPIKey)
	model := strings.TrimSpace(modelCfg.Vision)
	if baseURL == "" || apiKey == "" || model == "" {
		return "", fmt.Errorf("未配置视觉兜底模型")
	}
	parts := []map[string]any{{"type": "text", "text": "以下是同一段短视频按时间顺序抽取的几张关键帧，请用80字以内概括视频发生了什么画面和内容。"}}
	for _, fp := range matches {
		b, err := os.ReadFile(fp)
		if err != nil || len(b) == 0 {
			continue
		}
		parts = append(parts, map[string]any{
			"type": "image_url",
			"image_url": map[string]any{
				"url": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(b),
			},
		})
	}
	payload := map[string]any{
		"model":      model,
		"max_tokens": 200,
		"messages":   []map[string]any{{"role": "user", "content": parts}},
	}
	body, _ := json.Marshal(payload)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/chat/completions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := a.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&parsed); err != nil || len(parsed.Choices) == 0 {
		return "", fmt.Errorf("video keyframes vision decode failed")
	}
	return strings.TrimSpace(parsed.Choices[0].Message.Content), nil
}
