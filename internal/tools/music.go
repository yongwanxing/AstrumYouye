package tools

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	kgSearchURL        = "http://mobilecdn.kugou.com/api/v3/search/song"
	kgAlbumSongURL     = "http://mobilecdn.kugou.com/api/v3/album/song"
	kgTrackerURL       = "https://trackercdn.kugou.com/i/v2/"
	kgV5URL            = "https://gateway.kugou.com/v5/url"
	kgLyricSearchURL   = "http://krcs.kugou.com/search"
	kgLyricDownloadURL = "http://lyrics.kugou.com/download"

	ncmSearchURL     = "https://music.163.com/api/search/get"
	ncmAlbumURL      = "https://music.163.com/api/album/"
	ncmPlayerURL     = "https://music.163.com/api/song/enhance/player/url"
	ncmSongDetailURL = "https://music.163.com/api/v3/song/detail"
)

const (
	kgAndroidSalt    = "OIlwieks28dk2k092lksi2UIkp"
	kgSignKeySalt    = "57ae12eb6890223e355ccfcb74edf70d"
	kgCloudKeySuffix = "kgcloudv2"
	kgAppID          = 1005
	kgClientVer      = 20489
	kgPageID         = 151369488
	kgPPageID        = "463467626,350369493,788954147"
)

var (
	kgCacheMu   sync.Mutex
	kgSongCache = map[string]kgSongInfo{}
	safeNameRe  = regexp.MustCompile(`[\\/:*?"<>|\r\n\t]`)
	lrcTimeRe   = regexp.MustCompile(`\[\d{1,3}:\d{2}(?:\.\d{1,3})?\]`)
	lrcMetaRe   = regexp.MustCompile(`(?i)^\[(?:id|hash|al|ar|ti|by|offset|total|sign|qq|language):[^\]]*\]$`)
)

type kgSongInfo struct {
	Hash     string
	SQHash   string
	Hash320  string
	Name     string
	Singer   string
	Album    string
	Duration int
	Filename string
}

// RegisterMusicTools 注册统一音乐工具 `music`（整合酷狗与网易云搜歌/翻页/专辑曲目、优先无损 FLAC 下载并自动发 QQ、以及歌词查询）。
func RegisterMusicTools(reg *Registry, deps ActionDeps) {
	reg.Register(Spec{
		Name:        "music",
		Description: "点歌、查专辑曲目与查歌词统一工具，支持酷狗(kugou，默认音源)与网易云(netease)：action=search 搜歌（默认 8 条最多 20 条，支持 page 翻页，返回总条数与 album_id）；action=album 按 album_id 查看整张专辑内全部曲目（常用于找藏在专辑里的伴奏/纯音乐/Remix）；action=download 按 song_id 下载（优先无损 FLAC 自动降级 320k/128k，落盘后自动发到当前 QQ 聊天）；action=lyrics 查询歌词纯文本。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type":        "string",
					"enum":        []string{"search", "album", "download", "lyrics"},
					"description": "操作类型：search(搜歌)、album(查专辑全部曲目)、download(下载并发 QQ)、lyrics(查歌词)",
				},
				"source": map[string]any{
					"type":        "string",
					"enum":        []string{"kugou", "netease"},
					"description": "音源平台：kugou(酷狗，默认) 或 netease(网易云)",
				},
				"keyword":   map[string]any{"type": "string", "description": "action=search/lyrics 时必填：歌名、歌手或 歌名 歌手"},
				"album_id":  map[string]any{"type": "string", "description": "action=album 时必填：搜歌返回的 album_id"},
				"song_id":   map[string]any{"type": "string", "description": "action=download 时必填：搜歌或查专辑返回的酷狗 hash 或网易云 song_id"},
				"quality":   map[string]any{"type": "string", "description": "音质偏好：auto(默认优先无损FLAC)/lossless/320/128（网易云也支持 999000/320000/128000）"},
				"filename":  map[string]any{"type": "string", "description": "可选：自定义文件标题（如 歌名 - 歌手）"},
				"limit":     map[string]any{"type": "integer", "description": "返回数量：search 默认 8（上限 20），album 默认 20（上限 50）"},
				"page":      map[string]any{"type": "integer", "description": "action=search/album 页码，从 1 开始，默认 1"},
				"auto_send": map[string]any{"type": "boolean", "description": "action=download 后是否自动发到当前 QQ 聊天，默认 true"},
			},
			"required": []string{"action"},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			var args struct {
				Action   string `json:"action"`
				Source   string `json:"source"`
				Keyword  string `json:"keyword"`
				AlbumID  any    `json:"album_id"`
				SongID   any    `json:"song_id"`
				SongHash string `json:"song_hash"`
				Hash     string `json:"hash"`
				Quality  string `json:"quality"`
				Filename string `json:"filename"`
				Limit    int    `json:"limit"`
				Page     int    `json:"page"`
				AutoSend *bool  `json:"auto_send"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			act := strings.ToLower(strings.TrimSpace(args.Action))
			src := strings.ToLower(strings.TrimSpace(args.Source))
			switch src {
			case "", "kg", "kugou":
				src = "kugou"
			case "ncm", "netease", "163":
				src = "netease"
			default:
				return ToolResult{Success: false, Error: "invalid_source", Content: "不支持的音源平台：" + src + "（可选 kugou / netease）"}
			}

			switch act {
			case "search":
				kw := strings.TrimSpace(args.Keyword)
				if kw == "" {
					return ToolResult{Success: false, Error: "missing_keyword", Content: "缺少搜索关键词"}
				}
				if src == "netease" {
					return handleNCMSearch(ctx, deps, kw, args.Limit, args.Page)
				}
				return handleKGSearch(ctx, kw, args.Limit, args.Page)

			case "album":
				aid := strings.TrimSpace(formatAnyIDString(args.AlbumID))
				if aid == "" {
					return ToolResult{Success: false, Error: "missing_album_id", Content: "缺少 album_id，请先用 music(action=\"search\") 获取专辑 album_id。"}
				}
				if src == "netease" {
					return handleNCMAlbum(ctx, deps, aid, args.Limit, args.Page)
				}
				return handleKGAlbum(ctx, aid, args.Limit, args.Page)

			case "download":
				sid := formatAnyIDString(args.SongID)
				if sid == "" {
					sid = strings.TrimSpace(args.SongHash)
				}
				if sid == "" {
					sid = strings.TrimSpace(args.Hash)
				}
				if src == "netease" {
					return handleNCMDownload(ctx, tc, deps, sid, args.Quality, args.AutoSend)
				}
				return handleKGDownload(ctx, tc, deps, sid, args.Quality, args.Filename, args.AutoSend)

			case "lyrics":
				h := strings.TrimSpace(args.SongHash)
				if h == "" {
					h = strings.TrimSpace(args.Hash)
				}
				if h == "" {
					h = formatAnyIDString(args.SongID)
				}
				lrc, err := fetchKGLyrics(ctx, strings.TrimSpace(args.Keyword), h)
				if err != nil || lrc == "" {
					return ToolResult{Success: false, Error: "no_lyrics", Content: "没找到这首歌的歌词。"}
				}
				return ToolResult{Success: true, Content: lrc}

			default:
				return ToolResult{Success: false, Error: "invalid_action", Content: "不支持的音乐动作：" + act + "（可选 search / album / download / lyrics）"}
			}
		},
	})
}

func normalizeMusicLimit(limit, defaultVal, maxVal int) int {
	if limit <= 0 {
		return defaultVal
	}
	if limit > maxVal {
		return maxVal
	}
	return limit
}

func normalizeMusicPage(page int) int {
	if page <= 0 {
		return 1
	}
	return page
}

func splitKGFilename(filename, songName, singer string) (string, string) {
	name := strings.TrimSpace(songName)
	artist := strings.TrimSpace(singer)
	fn := strings.TrimSpace(filename)
	if name == "" && fn != "" {
		if parts := strings.SplitN(fn, " - ", 2); len(parts) == 2 {
			if artist == "" {
				artist = strings.TrimSpace(parts[0])
			}
			name = strings.TrimSpace(parts[1])
		} else {
			name = fn
		}
	}
	return name, artist
}

func extractJSONObjectBytes(raw []byte) []byte {
	s := strings.IndexByte(string(raw), '{')
	e := strings.LastIndexByte(string(raw), '}')
	if s >= 0 && e > s {
		return raw[s : e+1]
	}
	return raw
}

func handleKGSearch(ctx context.Context, kw string, limit, page int) ToolResult {
	limit = normalizeMusicLimit(limit, 8, 20)
	page = normalizeMusicPage(page)
	vals := url.Values{
		"format":   {"json"},
		"keyword":  {kw},
		"page":     {strconv.Itoa(page)},
		"pagesize": {strconv.Itoa(limit)},
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, kgSearchURL+"?"+vals.Encode(), nil)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android 12) AppleWebKit/537.36")
	req.Header.Set("Referer", "https://www.kugou.com/")
	resp, err := httpClientWithTimeout(12 * time.Second).Do(req)
	if err != nil {
		return ToolResult{Success: false, Error: err.Error(), Content: "酷狗搜歌失败：" + err.Error()}
	}
	defer resp.Body.Close()
	var parsed struct {
		Data struct {
			Total int `json:"total"`
			Info  []struct {
				Hash      string `json:"hash"`
				SQHash    string `json:"sqhash"`
				Hash320   string `json:"320hash"`
				SongName  string `json:"songname"`
				Singer    string `json:"singername"`
				AlbumName string `json:"album_name"`
				AlbumID   any    `json:"album_id"`
				Duration  int    `json:"duration"`
				Filename  string `json:"filename"`
			} `json:"info"`
		} `json:"data"`
	}
	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return ToolResult{Success: false, Error: err.Error(), Content: "酷狗搜歌读取失败"}
	}
	if err := json.Unmarshal(extractJSONObjectBytes(rawBody), &parsed); err != nil {
		return ToolResult{Success: false, Error: err.Error(), Content: "酷狗搜歌返回解析失败"}
	}
	if len(parsed.Data.Info) == 0 {
		if page > 1 {
			return ToolResult{Success: true, Content: fmt.Sprintf("酷狗搜索「%s」第 %d 页已没有更多歌曲。", kw, page)}
		}
		return ToolResult{Success: true, Content: "酷狗没搜到相关歌曲，换个关键词或改用 source=\"netease\" 试试网易云。"}
	}
	total := parsed.Data.Total
	if total < len(parsed.Data.Info) {
		total = len(parsed.Data.Info)
	}
	header := fmt.Sprintf("酷狗搜索「%s」共 %d 条（当前第 %d 页，展示 %d 条", kw, total, page, len(parsed.Data.Info))
	if page*limit < total {
		header += fmt.Sprintf("；可传 page=%d 翻页", page+1)
	}
	header += "；若伴奏/收录曲藏在专辑内，可调 action=\"album\" 传入 album_id 查看整张专辑）："
	lines := []string{header}
	kgCacheMu.Lock()
	for i, it := range parsed.Data.Info {
		h := strings.ToLower(strings.TrimSpace(it.Hash))
		sq := strings.ToLower(strings.TrimSpace(it.SQHash))
		h320 := strings.ToLower(strings.TrimSpace(it.Hash320))
		name, singer := splitKGFilename(it.Filename, it.SongName, it.Singer)
		info := kgSongInfo{
			Hash: h, SQHash: sq, Hash320: h320,
			Name: name, Singer: singer,
			Album: strings.TrimSpace(it.AlbumName), Duration: it.Duration, Filename: strings.TrimSpace(it.Filename),
		}
		for _, key := range []string{h, sq, h320} {
			if key != "" {
				kgSongCache[key] = info
			}
		}
		qualTag := "128k"
		if sq != "" {
			qualTag = "无损FLAC"
		} else if h320 != "" {
			qualTag = "320k"
		}
		aid := strings.TrimSpace(formatAnyIDString(it.AlbumID))
		albumSeg := info.Album
		if aid != "" && aid != "0" {
			albumSeg = fmt.Sprintf("%s (album_id=%s)", info.Album, aid)
		}
		idx := (page-1)*limit + i + 1
		lines = append(lines, fmt.Sprintf("%d. %s - %s | 专辑:%s | %d:%02d | 音质:%s | song_id=%s",
			idx, info.Name, info.Singer, albumSeg, it.Duration/60, it.Duration%60, qualTag, h))
	}
	kgCacheMu.Unlock()
	return ToolResult{Success: true, Content: strings.Join(lines, "\n")}
}

func handleKGAlbum(ctx context.Context, albumID string, limit, page int) ToolResult {
	limit = normalizeMusicLimit(limit, 20, 50)
	page = normalizeMusicPage(page)
	vals := url.Values{
		"version":   {"9108"},
		"albumid":   {albumID},
		"plat":      {"0"},
		"pagesize":  {strconv.Itoa(limit)},
		"area_code": {"1"},
		"page":      {strconv.Itoa(page)},
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, kgAlbumSongURL+"?"+vals.Encode(), nil)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android 12) AppleWebKit/537.36")
	req.Header.Set("Referer", "https://www.kugou.com/")
	resp, err := httpClientWithTimeout(12 * time.Second).Do(req)
	if err != nil {
		return ToolResult{Success: false, Error: err.Error(), Content: "酷狗查专辑曲目失败：" + err.Error()}
	}
	defer resp.Body.Close()
	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return ToolResult{Success: false, Error: err.Error(), Content: "酷狗专辑曲目读取失败"}
	}
	var parsed struct {
		Status int `json:"status"`
		Data   struct {
			Total int `json:"total"`
			Info  []struct {
				Hash      string `json:"hash"`
				SQHash    string `json:"sqhash"`
				Hash320   string `json:"320hash"`
				SongName  string `json:"songname"`
				Singer    string `json:"singername"`
				AlbumName string `json:"album_name"`
				Duration  int    `json:"duration"`
				Filename  string `json:"filename"`
			} `json:"info"`
		} `json:"data"`
	}
	if err := json.Unmarshal(extractJSONObjectBytes(rawBody), &parsed); err != nil {
		return ToolResult{Success: false, Error: err.Error(), Content: "酷狗专辑曲目解析失败"}
	}
	if len(parsed.Data.Info) == 0 {
		return ToolResult{Success: true, Content: fmt.Sprintf("酷狗专辑 album_id=%s（第 %d 页）未查到曲目。", albumID, page)}
	}
	total := parsed.Data.Total
	if total < len(parsed.Data.Info) {
		total = len(parsed.Data.Info)
	}
	header := fmt.Sprintf("酷狗专辑 album_id=%s 共 %d 首曲目（当前第 %d 页，展示 %d 首", albumID, total, page, len(parsed.Data.Info))
	if page*limit < total {
		header += fmt.Sprintf("；可传 page=%d 翻页", page+1)
	}
	header += "）："
	lines := []string{header}
	kgCacheMu.Lock()
	for i, it := range parsed.Data.Info {
		h := strings.ToLower(strings.TrimSpace(it.Hash))
		sq := strings.ToLower(strings.TrimSpace(it.SQHash))
		h320 := strings.ToLower(strings.TrimSpace(it.Hash320))
		name, singer := splitKGFilename(it.Filename, it.SongName, it.Singer)
		info := kgSongInfo{
			Hash: h, SQHash: sq, Hash320: h320,
			Name: name, Singer: singer,
			Album: strings.TrimSpace(it.AlbumName), Duration: it.Duration, Filename: strings.TrimSpace(it.Filename),
		}
		for _, key := range []string{h, sq, h320} {
			if key != "" {
				kgSongCache[key] = info
			}
		}
		qualTag := "128k"
		if sq != "" {
			qualTag = "无损FLAC"
		} else if h320 != "" {
			qualTag = "320k"
		}
		idx := (page-1)*limit + i + 1
		titlePart := info.Name
		if info.Singer != "" {
			titlePart = info.Name + " - " + info.Singer
		}
		lines = append(lines, fmt.Sprintf("%d. %s | %d:%02d | 音质:%s | song_id=%s",
			idx, titlePart, it.Duration/60, it.Duration%60, qualTag, h))
	}
	kgCacheMu.Unlock()
	return ToolResult{Success: true, Content: strings.Join(lines, "\n")}
}

func handleKGDownload(ctx context.Context, tc ToolContext, deps ActionDeps, rawHash, quality, filename string, autoSendPtr *bool) ToolResult {
	h := strings.ToLower(strings.TrimSpace(rawHash))
	if h == "" {
		return ToolResult{Success: false, Error: "missing_hash", Content: "缺少歌曲 hash/song_id，请先用 music(action=\"search\") 搜索。"}
	}
	qualities := []string{"flac", "320", "128"}
	switch strings.ToLower(strings.TrimSpace(quality)) {
	case "lossless":
		qualities = []string{"flac"}
	case "320":
		qualities = []string{"320", "128"}
	case "128":
		qualities = []string{"128"}
	}
	cookieMap := parseCookieKV(readExpandFile(deps.Config.Paths.KGCookieFile, "~/.cache/kg_cookie.txt"))

	kgCacheMu.Lock()
	cached := kgSongCache[h]
	kgCacheMu.Unlock()

	var streamURL, ext, fname string
	var errs []string
	for _, q := range qualities {
		reqHash := h
		if q == "flac" && cached.SQHash != "" {
			u, e, fn, err := fetchKGStream(ctx, h, q, cookieMap)
			if err == nil && u != "" && strings.EqualFold(e, "flac") {
				streamURL, ext, fname = u, e, fn
				break
			}
			if u2, e2, fn2, err2 := fetchKGStream(ctx, cached.SQHash, q, cookieMap); err2 == nil && u2 != "" {
				streamURL, ext, fname = u2, e2, fn2
				break
			}
			if err == nil && u != "" {
				streamURL, ext, fname = u, e, fn
				break
			}
			if err != nil {
				errs = append(errs, q+":"+err.Error())
			}
			continue
		}
		u, e, fn, err := fetchKGStream(ctx, reqHash, q, cookieMap)
		if err == nil && u != "" {
			streamURL, ext, fname = u, e, fn
			break
		}
		if err != nil {
			errs = append(errs, q+":"+err.Error())
		}
	}
	if streamURL == "" {
		return ToolResult{Success: false, Error: "no_stream", Content: "无法获取酷狗音频直链（" + strings.Join(errs, "; ") + "），可改用 source=\"netease\" 试试网易云。"}
	}

	title := pickCleanSongTitle(ctx, filename, cached, fname, h)
	if ext == "" {
		ext = "mp3"
	}
	outDir := resolveOutputSubdir(deps.ProjectRoot, deps.Config.Paths.KGDownloadDir, "output/kg")
	outPath := filepath.Join(outDir, makeSafeFilename(title, "kg_"+h[:min(8, len(h))], ext))
	size, err := downloadStreamToFile(ctx, streamURL, outPath, 120<<20)
	if err != nil {
		return ToolResult{Success: false, Error: err.Error(), Content: "下载音频失败：" + err.Error()}
	}
	autoSend := autoSendPtr == nil || *autoSendPtr
	if autoSend && deps.Gateway != nil && !deps.NoNapCat && !strings.HasPrefix(tc.ChatID, "webui_sandbox") {
		if err := deps.Gateway.SendLocalFile(ctx, tc.ChatID, tc.Mode, outPath, filepath.Base(outPath)); err != nil {
			return ToolResult{Success: true, Content: fmt.Sprintf("歌曲已下载到 output/kg/%s (%s, %.1f MB)，但发 QQ 失败：%v", filepath.Base(outPath), strings.ToUpper(ext), float64(size)/(1024*1024), err)}
		}
		return ToolResult{Success: true, Content: fmt.Sprintf("点歌成功！已把《%s》(%s, %.1f MB) 发到聊天啦。", filepath.Base(outPath), strings.ToUpper(ext), float64(size)/(1024*1024))}
	}
	return ToolResult{Success: true, Content: fmt.Sprintf("歌曲已下载：output/kg/%s (%s, %.1f MB)", filepath.Base(outPath), strings.ToUpper(ext), float64(size)/(1024*1024))}
}

func handleNCMSearch(ctx context.Context, deps ActionDeps, kw string, limit, page int) ToolResult {
	limit = normalizeMusicLimit(limit, 8, 20)
	page = normalizeMusicPage(page)
	offset := (page - 1) * limit
	cookie := readExpandFile(deps.Config.Paths.NCMCookieFile, "~/.cache/ncm_cookie.txt")
	form := fmt.Sprintf("s=%s&type=1&limit=%d&offset=%d", url.QueryEscape(kw), limit, offset)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ncmSearchURL, strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", "https://music.163.com/")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := httpClientWithTimeout(15 * time.Second).Do(req)
	if err != nil {
		return ToolResult{Success: false, Error: err.Error(), Content: "网易云搜歌失败：" + err.Error()}
	}
	defer resp.Body.Close()
	var parsed struct {
		Code   int `json:"code"`
		Result struct {
			SongCount int `json:"songCount"`
			Songs     []struct {
				ID       int64  `json:"id"`
				Name     string `json:"name"`
				Duration int    `json:"duration"`
				Artists  []struct {
					Name string `json:"name"`
				} `json:"artists"`
				Album struct {
					ID   int64  `json:"id"`
					Name string `json:"name"`
				} `json:"album"`
			} `json:"songs"`
		} `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1024*1024)).Decode(&parsed); err != nil || parsed.Code != 200 {
		return ToolResult{Success: false, Error: "ncm_search_failed", Content: "网易云搜索返回异常（可能需要刷新 ncm_cookie.txt）"}
	}
	if len(parsed.Result.Songs) == 0 {
		if page > 1 {
			return ToolResult{Success: true, Content: fmt.Sprintf("网易云搜索「%s」第 %d 页已没有更多歌曲。", kw, page)}
		}
		return ToolResult{Success: true, Content: "网易云没搜到相关歌曲，可改用 source=\"kugou\" 试试酷狗。"}
	}
	total := parsed.Result.SongCount
	if total < len(parsed.Result.Songs) {
		total = len(parsed.Result.Songs)
	}
	header := fmt.Sprintf("网易云搜索「%s」共 %d 条（当前第 %d 页，展示 %d 条", kw, total, page, len(parsed.Result.Songs))
	if page*limit < total {
		header += fmt.Sprintf("；可传 page=%d 翻页", page+1)
	}
	header += "）："
	lines := []string{header}
	for i, s := range parsed.Result.Songs {
		var ars []string
		for _, a := range s.Artists {
			ars = append(ars, a.Name)
		}
		sec := s.Duration / 1000
		albumSeg := s.Album.Name
		if s.Album.ID > 0 {
			albumSeg = fmt.Sprintf("%s (album_id=%d)", s.Album.Name, s.Album.ID)
		}
		lines = append(lines, fmt.Sprintf("%d. %s - %s | 专辑:%s | %d:%02d | song_id=%d",
			offset+i+1, s.Name, strings.Join(ars, "/"), albumSeg, sec/60, sec%60, s.ID))
	}
	return ToolResult{Success: true, Content: strings.Join(lines, "\n")}
}

func handleNCMAlbum(ctx context.Context, deps ActionDeps, albumID string, limit, page int) ToolResult {
	limit = normalizeMusicLimit(limit, 20, 50)
	page = normalizeMusicPage(page)
	cookie := readExpandFile(deps.Config.Paths.NCMCookieFile, "~/.cache/ncm_cookie.txt")
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ncmAlbumURL+url.PathEscape(albumID), nil)
	req.Header.Set("Referer", "https://music.163.com/")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := httpClientWithTimeout(15 * time.Second).Do(req)
	if err != nil {
		return ToolResult{Success: false, Error: err.Error(), Content: "网易云查专辑曲目失败：" + err.Error()}
	}
	defer resp.Body.Close()
	var parsed struct {
		Code  int `json:"code"`
		Album struct {
			Name  string `json:"name"`
			Songs []struct {
				ID       int64  `json:"id"`
				Name     string `json:"name"`
				Duration int    `json:"duration"`
				Artists  []struct {
					Name string `json:"name"`
				} `json:"artists"`
			} `json:"songs"`
		} `json:"album"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1024*1024)).Decode(&parsed); err != nil || parsed.Code != 200 {
		return ToolResult{Success: false, Error: "ncm_album_failed", Content: "网易云专辑接口受风控限制，请改用 source=\"kugou\" 查酷狗专辑。"}
	}
	songs := parsed.Album.Songs
	if len(songs) == 0 {
		return ToolResult{Success: true, Content: fmt.Sprintf("网易云专辑 album_id=%s 未查到曲目。", albumID)}
	}
	start := (page - 1) * limit
	if start >= len(songs) {
		return ToolResult{Success: true, Content: fmt.Sprintf("网易云专辑《%s》第 %d 页已没有更多曲目。", parsed.Album.Name, page)}
	}
	end := start + limit
	if end > len(songs) {
		end = len(songs)
	}
	header := fmt.Sprintf("网易云专辑《%s》(album_id=%s) 共 %d 首曲目（当前第 %d 页，展示 %d 首）：", parsed.Album.Name, albumID, len(songs), page, end-start)
	lines := []string{header}
	for i, s := range songs[start:end] {
		var ars []string
		for _, a := range s.Artists {
			ars = append(ars, a.Name)
		}
		sec := s.Duration / 1000
		lines = append(lines, fmt.Sprintf("%d. %s - %s | %d:%02d | song_id=%d",
			start+i+1, s.Name, strings.Join(ars, "/"), sec/60, sec%60, s.ID))
	}
	return ToolResult{Success: true, Content: strings.Join(lines, "\n")}
}

func handleNCMDownload(ctx context.Context, tc ToolContext, deps ActionDeps, sid, quality string, autoSendPtr *bool) ToolResult {
	sid = strings.TrimSpace(sid)
	if sid == "" {
		return ToolResult{Success: false, Error: "missing_song_id", Content: "缺少网易云 song_id，请先用 music(action=\"search\", source=\"netease\") 搜索。"}
	}
	brs := []string{"999000", "320000", "128000"}
	switch strings.ToLower(strings.TrimSpace(quality)) {
	case "", "auto", "lossless":
	case "320":
		brs = []string{"320000", "128000"}
	case "128":
		brs = []string{"128000"}
	default:
		brs = []string{strings.TrimSpace(quality), "320000", "128000"}
	}
	cookie := readExpandFile(deps.Config.Paths.NCMCookieFile, "~/.cache/ncm_cookie.txt")
	var streamURL, ext string
	for _, br := range brs {
		form := fmt.Sprintf("ids=[%s]&br=%s", sid, br)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ncmPlayerURL, strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Referer", "https://music.163.com/")
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
		if cookie != "" {
			req.Header.Set("Cookie", cookie)
		}
		resp, err := httpClientWithTimeout(20 * time.Second).Do(req)
		if err != nil {
			continue
		}
		var urlResp struct {
			Code int `json:"code"`
			Data []struct {
				URL  string `json:"url"`
				Type string `json:"type"`
			} `json:"data"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&urlResp)
		_ = resp.Body.Close()
		if len(urlResp.Data) > 0 && urlResp.Data[0].URL != "" {
			streamURL = urlResp.Data[0].URL
			ext = strings.ToLower(strings.TrimSpace(urlResp.Data[0].Type))
			break
		}
	}
	if streamURL == "" {
		return ToolResult{Success: false, Error: "no_stream_url", Content: "该歌曲可能 VIP/版权受限，拿不到直链；可改用 source=\"kugou\" 试试酷狗。"}
	}
	title := fetchNCMSongTitle(ctx, sid)
	if ext == "" {
		ext = "mp3"
	}
	outDir := resolveOutputSubdir(deps.ProjectRoot, deps.Config.Paths.NCMDownloadDir, "output/ncm")
	outPath := filepath.Join(outDir, makeSafeFilename(title, "ncm_"+sid, ext))
	size, err := downloadStreamToFile(ctx, streamURL, outPath, 120<<20)
	if err != nil {
		return ToolResult{Success: false, Error: err.Error(), Content: "下载歌曲失败：" + err.Error()}
	}
	autoSend := autoSendPtr == nil || *autoSendPtr
	if autoSend && deps.Gateway != nil && !deps.NoNapCat && !strings.HasPrefix(tc.ChatID, "webui_sandbox") {
		if err := deps.Gateway.SendLocalFile(ctx, tc.ChatID, tc.Mode, outPath, filepath.Base(outPath)); err != nil {
			return ToolResult{Success: true, Content: fmt.Sprintf("歌曲已下载到 output/ncm/%s (%s, %.1f MB)，但发 QQ 失败：%v", filepath.Base(outPath), strings.ToUpper(ext), float64(size)/(1024*1024), err)}
		}
		return ToolResult{Success: true, Content: fmt.Sprintf("点歌成功！已把《%s》(%s, %.1f MB) 发到聊天啦。", filepath.Base(outPath), strings.ToUpper(ext), float64(size)/(1024*1024))}
	}
	return ToolResult{Success: true, Content: fmt.Sprintf("歌曲已下载：output/ncm/%s (%s, %.1f MB)", filepath.Base(outPath), strings.ToUpper(ext), float64(size)/(1024*1024))}
}

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func kgAndroidSign(params map[string]string) string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(kgAndroidSalt)
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(params[k])
	}
	b.WriteString(kgAndroidSalt)
	return md5Hex(b.String())
}

func fetchKGStream(ctx context.Context, songHash, quality string, cookie map[string]string) (streamURL, ext, fname string, err error) {
	// 1. 有 token 时走酷狗 v5/url 签名接口（支持 VIP/FLAC/320k）
	if tok := cookie["token"]; tok != "" {
		uid := cookie["userid"]
		if uid == "" {
			uid = "0"
		}
		mid := cookie["mid"]
		if mid == "" {
			mid = md5Hex(fmt.Sprintf("%d", time.Now().UnixNano()))
		}
		dfid := cookie["dfid"]
		if dfid == "" {
			dfid = mid[:24]
		}
		nowStr := strconv.FormatInt(time.Now().Unix(), 10)
		params := map[string]string{
			"dfid": dfid, "mid": mid, "uuid": "-",
			"appid": strconv.Itoa(kgAppID), "clientver": strconv.Itoa(kgClientVer),
			"clienttime": nowStr, "album_id": "0", "area_code": "1",
			"hash": songHash, "ssa_flag": "is_fromtrack", "version": "11430",
			"page_id": strconv.Itoa(kgPageID), "quality": quality,
			"album_audio_id": "0", "behavior": "play", "pid": "2", "cmd": "26",
			"pidversion": "3001", "IsFreePart": "0", "ppage_id": kgPPageID,
			"cdnBackup": "1", "module": "", "token": tok, "userid": uid,
		}
		params["key"] = md5Hex(fmt.Sprintf("%s%s%d%s%s", songHash, kgSignKeySalt, kgAppID, mid, uid))
		params["signature"] = kgAndroidSign(params)

		vals := url.Values{}
		for k, v := range params {
			vals.Set(k, v)
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, kgV5URL+"?"+vals.Encode(), nil)
		req.Header.Set("User-Agent", "Android15-1070-11083-46-0-DiscoveryDRADProtocol-wifi")
		req.Header.Set("x-router", "trackercdn.kugou.com")
		req.Header.Set("dfid", dfid)
		req.Header.Set("mid", mid)
		req.Header.Set("clienttime", nowStr)
		req.Header.Set("kg-rc", "1")
		req.Header.Set("kg-thash", "5d816a0")
		req.Header.Set("kg-rec", "1")
		req.Header.Set("kg-rf", "B9EDA08A64250DEFFBCADDEE00F8F25F")
		req.Header.Set("Cookie", fmt.Sprintf("kg_mid=%s; kg_dfid=%s; token=%s; userid=%s", mid, dfid, tok, uid))
		if resp, e := httpClientWithTimeout(20 * time.Second).Do(req); e == nil {
			defer resp.Body.Close()
			var data map[string]any
			if json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&data) == nil && fmt.Sprint(data["status"]) == "1" {
				if u := extractFirstURL(data["url"], data["backupUrl"]); u != "" {
					return u, strings.ToLower(fmt.Sprint(data["extName"])), fmt.Sprint(data["fileName"]), nil
				}
			}
		}
	}

	// 2. 免登录兜底：trackercdn v2
	legacyBR := map[string]string{"flac": "sq", "320": "hq", "128": "lq"}[quality]
	if legacyBR == "" {
		legacyBR = "lq"
	}
	vals := url.Values{
		"key":      {md5Hex(songHash + kgCloudKeySuffix)},
		"hash":     {songHash},
		"br":       {legacyBR},
		"appid":    {"1005"},
		"pid":      {"2"},
		"cmd":      {"25"},
		"behavior": {"play"},
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, kgTrackerURL+"?"+vals.Encode(), nil)
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, e := httpClientWithTimeout(15 * time.Second).Do(req)
	if e != nil {
		return "", "", "", e
	}
	defer resp.Body.Close()
	var data map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&data); err != nil {
		return "", "", "", err
	}
	if fmt.Sprint(data["status"]) == "1" {
		if u := extractFirstURL(data["url"], data["backupUrl"]); u != "" {
			extVal := strings.ToLower(fmt.Sprint(data["extName"]))
			if extVal == "" || extVal == "<nil>" {
				extVal = "mp3"
			}
			fnVal := fmt.Sprint(data["fileName"])
			if fnVal == "<nil>" {
				fnVal = ""
			}
			return u, extVal, fnVal, nil
		}
	}
	return "", "", "", fmt.Errorf("status=%v", data["status"])
}

func extractFirstURL(vals ...any) string {
	for _, v := range vals {
		switch x := v.(type) {
		case string:
			if strings.HasPrefix(x, "http") {
				return x
			}
		case []any:
			for _, it := range x {
				if s, ok := it.(string); ok && strings.HasPrefix(s, "http") {
					return s
				}
			}
		}
	}
	return ""
}

func fetchKGLyrics(ctx context.Context, keyword, songHash string) (string, error) {
	vals := url.Values{"ver": {"1"}, "man": {"yes"}, "client": {"mobi"}, "keyword": {keyword}}
	if songHash != "" {
		vals.Set("hash", songHash)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, kgLyricSearchURL+"?"+vals.Encode(), nil)
	resp, err := httpClientWithTimeout(12 * time.Second).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var sRes struct {
		Candidates []struct {
			ID        string `json:"id"`
			AccessKey string `json:"accesskey"`
		} `json:"candidates"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&sRes); err != nil || len(sRes.Candidates) == 0 {
		return "", fmt.Errorf("no candidate")
	}
	c := sRes.Candidates[0]
	dVals := url.Values{"ver": {"1"}, "client": {"pc"}, "id": {c.ID}, "accesskey": {c.AccessKey}, "fmt": {"lrc"}, "charset": {"utf8"}}
	req2, _ := http.NewRequestWithContext(ctx, http.MethodGet, kgLyricDownloadURL+"?"+dVals.Encode(), nil)
	resp2, err := httpClientWithTimeout(12 * time.Second).Do(req2)
	if err != nil {
		return "", err
	}
	defer resp2.Body.Close()
	var dRes struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(io.LimitReader(resp2.Body, 512*1024)).Decode(&dRes); err != nil || dRes.Content == "" {
		return "", fmt.Errorf("empty lyric")
	}
	decoded, err := base64.StdEncoding.DecodeString(dRes.Content)
	if err != nil {
		return "", err
	}
	var lines []string
	for _, rawLine := range strings.Split(string(decoded), "\n") {
		s := strings.TrimSpace(rawLine)
		if s == "" || lrcMetaRe.MatchString(s) {
			continue
		}
		if clean := strings.TrimSpace(lrcTimeRe.ReplaceAllString(s, "")); clean != "" {
			lines = append(lines, clean)
		}
	}
	txt := strings.Join(lines, "\n")
	if r := []rune(txt); len(r) > 1800 {
		txt = string(r[:1800]) + "\n…（歌词过长已截断）"
	}
	return txt, nil
}

func fetchNCMSongTitle(ctx context.Context, songID string) string {
	form := url.Values{"c": {fmt.Sprintf(`[{"id":%s,"v":0}]`, songID)}}.Encode()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ncmSongDetailURL, strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", "https://music.163.com/")
	resp, err := httpClientWithTimeout(10 * time.Second).Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var d struct {
		Songs []struct {
			Name string `json:"name"`
			Ar   []struct {
				Name string `json:"name"`
			} `json:"ar"`
		} `json:"songs"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 128*1024)).Decode(&d) == nil && len(d.Songs) > 0 {
		var ars []string
		for _, a := range d.Songs[0].Ar {
			ars = append(ars, a.Name)
		}
		if len(ars) > 0 {
			return d.Songs[0].Name + " - " + strings.Join(ars, "/")
		}
		return d.Songs[0].Name
	}
	return ""
}

func readExpandFile(cfgPath, fallback string) string {
	p := strings.TrimSpace(cfgPath)
	if p == "" {
		p = fallback
	}
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[2:])
		}
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func parseCookieKV(raw string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(raw, ";") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) == 2 {
			k := strings.TrimSpace(kv[0])
			if k != "" {
				out[k] = strings.TrimSpace(kv[1])
			}
		}
	}
	return out
}

func resolveOutputSubdir(projectRoot, cfgDir, fallbackRel string) string {
	p := strings.TrimSpace(cfgDir)
	if p == "" {
		p = fallbackRel
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(projectRoot, strings.TrimPrefix(p, "./"))
	}
	_ = os.MkdirAll(p, 0o755)
	return p
}

var kgHashGarbageRe = regexp.MustCompile(`(?i)^[0-9a-f]{24,}(?:\s*-\s*\d+)?(?:\.[a-z0-9]{1,5})*$`)

func looksLikeKGGarbageName(s string) bool {
	t := strings.TrimSpace(s)
	if t == "" || t == "<nil>" {
		return true
	}
	if kgHashGarbageRe.MatchString(t) {
		return true
	}
	low := strings.ToLower(t)
	if strings.HasSuffix(low, ".wa") || strings.Contains(low, ".wa.") {
		return true
	}
	return false
}

// fetchKGSongTitleByHash 跨重启未命中搜索缓存时，反查酷狗 getSongInfo 获取「歌名 - 歌手」。
func fetchKGSongTitleByHash(ctx context.Context, songHash string) string {
	vals := url.Values{"cmd": {"playInfo"}, "hash": {songHash}, "from": {"mkugou"}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://m.kugou.com/app/i/getSongInfo.php?"+vals.Encode(), nil)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android 12) AppleWebKit/537.36")
	resp, err := httpClientWithTimeout(8 * time.Second).Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var info struct {
		SongName   string `json:"songName"`
		SingerName string `json:"singerName"`
		FileName   string `json:"fileName"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 128*1024)).Decode(&info) != nil {
		return ""
	}
	sn := strings.TrimSpace(info.SongName)
	sg := strings.TrimSpace(info.SingerName)
	if sn != "" && sg != "" {
		return sn + " - " + sg
	}
	if sn != "" {
		return sn
	}
	if fn := strings.TrimSpace(info.FileName); !looksLikeKGGarbageName(fn) {
		return fn
	}
	return ""
}

func pickCleanSongTitle(ctx context.Context, explicitName string, cached kgSongInfo, streamFname, songHash string) string {
	if s := strings.TrimSpace(explicitName); !looksLikeKGGarbageName(s) {
		return s
	}
	if cached.Name != "" && cached.Singer != "" {
		return cached.Name + " - " + cached.Singer
	}
	if cached.Name != "" {
		return cached.Name
	}
	if cached.Filename != "" && !looksLikeKGGarbageName(cached.Filename) {
		return cached.Filename
	}
	if !looksLikeKGGarbageName(streamFname) {
		return strings.TrimSpace(streamFname)
	}
	if remote := fetchKGSongTitleByHash(ctx, songHash); remote != "" {
		return remote
	}
	return ""
}

func makeSafeFilename(title, fallback, ext string) string {
	s := strings.TrimSpace(safeNameRe.ReplaceAllString(title, "_"))
	// 剥离尾部残留音频/加密后缀（如 .wa / .mp3 / .flac），防止拼出双后缀
	for _, suf := range []string{".wa", ".mp3", ".flac", ".m4a", ".ape", ".ogg", ".wav"} {
		if strings.HasSuffix(strings.ToLower(s), suf) {
			s = strings.TrimSpace(s[:len(s)-len(suf)])
		}
	}
	if r := []rune(s); len(r) > 70 {
		s = string(r[:70])
	}
	if s == "" || s == "<nil>" {
		s = fallback
	}
	ext = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(ext)), ".")
	if ext != "" && !strings.HasSuffix(strings.ToLower(s), "."+ext) {
		s += "." + ext
	}
	return filepath.Base(s)
}

func downloadStreamToFile(ctx context.Context, targetURL, destPath string, maxBytes int64) (int64, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := httpClientWithTimeout(120 * time.Second).Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return 0, fmt.Errorf("download HTTP %d", resp.StatusCode)
	}
	f, err := os.Create(destPath)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return io.Copy(f, io.LimitReader(resp.Body, maxBytes))
}
