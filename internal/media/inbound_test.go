package media

import (
	"archive/zip"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type mockOneBotFetcher struct{}

func (m *mockOneBotFetcher) GetMsg(_ context.Context, messageID int64) (map[string]any, error) {
	if messageID != 777 {
		return nil, nil
	}
	return map[string]any{
		"sender": map[string]any{"card": "主人"},
		"message": []map[string]any{
			{"type": "video", "data": map[string]any{"file": "vid_777.mp4"}},
		},
	}, nil
}

func (m *mockOneBotFetcher) GetFile(_ context.Context, fileID string) (map[string]any, error) {
	if fileID == "vid_777.mp4" {
		// 返回一个合法的最小 MP4 ftyp 头 base64
		fakeMP4 := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 0, 0, 0, 0}
		return map[string]any{"base64": base64.StdEncoding.EncodeToString(fakeMP4)}, nil
	}
	if fileID == "fwd_zip_001" {
		return map[string]any{"base64": base64.StdEncoding.EncodeToString([]byte("PK\x03\x04fake-zip-archive"))}, nil
	}
	return nil, nil
}

func (m *mockOneBotFetcher) GetGroupFileURL(_ context.Context, _ int64, _ string, _ int64) (string, error) {
	return "", nil
}

func (m *mockOneBotFetcher) GetForwardMsg(_ context.Context, forwardID string) ([]map[string]any, error) {
	if forwardID == "fwd_files_999" {
		return []map[string]any{
			{
				"sender": map[string]any{"card": "群友丙"},
				"message": []map[string]any{
					{"type": "file", "data": map[string]any{"name": "demo_pack.zip", "file_id": "fwd_zip_001"}},
				},
			},
		}, nil
	}
	if forwardID != "fwd_888" {
		return nil, nil
	}
	return []map[string]any{
		{
			"sender":  map[string]any{"card": "群友甲"},
			"message": []map[string]any{{"type": "text", "data": map[string]any{"text": "合并转发第一条内容"}}},
		},
		{
			"nickname": "群友乙",
			"content":  "合并转发第二条内容",
		},
	}, nil
}

func TestExtractInboundBundleReplyWithVideo(t *testing.T) {
	segs, _ := json.Marshal([]map[string]any{
		{"type": "reply", "data": map[string]any{"id": "777"}},
		{"type": "text", "data": map[string]any{"text": "幽夜看一下这个视频"}},
	})
	bundle := ExtractInboundBundle(context.Background(), &mockOneBotFetcher{}, 1102615628, "[CQ:reply,id=777]幽夜看一下这个视频", segs, 4, 18)
	if !strings.Contains(bundle.ExtraNote, "引用 主人 的消息") {
		t.Fatalf("expected quoted sender note, got %q", bundle.ExtraNote)
	}
	if len(bundle.Media) != 1 || bundle.Media[0].Kind != "video" || len(bundle.Media[0].Data) == 0 {
		t.Fatalf("expected 1 extracted video from quoted reply, got %+v", bundle.Media)
	}
}

func TestExtractInboundBundleAutoExpandForward(t *testing.T) {
	segs, _ := json.Marshal([]map[string]any{
		{"type": "forward", "data": map[string]any{"id": "fwd_888"}},
	})
	bundle := ExtractInboundBundle(context.Background(), &mockOneBotFetcher{}, 100001, "[CQ:forward,id=fwd_888]", segs, 4, 18)
	if !strings.Contains(bundle.ExtraNote, "自动展开的合并转发") ||
		!strings.Contains(bundle.ExtraNote, "群友甲：合并转发第一条内容") ||
		!strings.Contains(bundle.ExtraNote, "群友乙：合并转发第二条内容") {
		t.Fatalf("expected auto-expanded forward content, got %q", bundle.ExtraNote)
	}
}

func TestVideoCompressTierDurationAndPassthrough(t *testing.T) {
	if got := ParseFFmpegDuration("754.32\n"); got < 754.0 || got > 755.0 {
		t.Fatalf("expected ~754.32s from ffprobe output, got %v", got)
	}
	if got := ParseFFmpegDuration("  Duration: 00:12:34.50, start: 0.000000"); got < 754.0 || got > 755.0 {
		t.Fatalf("expected ~754.5s from ffmpeg stderr, got %v", got)
	}
	if SelectVideoCompressTier(120) != 0 || SelectVideoCompressTier(600) != 1 || SelectVideoCompressTier(1200) != 2 || SelectVideoCompressTier(2000) != 3 {
		t.Fatalf("unexpected video compress tier selection")
	}

	// ≤ maxBytes 的合规 MP4 必须原片直出（0 转码、100% 原画质）
	p := filepath.Join(t.TempDir(), "short.mp4")
	raw := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 0, 0, 0, 0}
	if err := os.WriteFile(p, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := CompressVideoFileForLLM(context.Background(), p, "video/mp4", 1024*1024)
	if err != nil || res.Compressed || len(res.Data) != len(raw) || res.Mime != "video/mp4" {
		t.Fatalf("expected untouched passthrough for small mp4, res=%+v err=%v", res, err)
	}
}

func TestExtractInboundBundleSavesForwardArchiveFile(t *testing.T) {
	root := t.TempDir()
	SetReceivedFilesDir(root)
	defer SetReceivedFilesDir("")

	segs, _ := json.Marshal([]map[string]any{
		{"type": "forward", "data": map[string]any{"id": "fwd_files_999"}},
	})
	bundle := ExtractInboundBundle(context.Background(), &mockOneBotFetcher{}, 100001, "[CQ:forward,id=fwd_files_999]", segs, 4, 18)
	if !strings.Contains(bundle.ExtraNote, "【已自动保存接收文件】demo_pack.zip") || !strings.Contains(bundle.ExtraNote, "output/received_files/") {
		t.Fatalf("expected forward archive file auto-saved to output/received_files/, got %q", bundle.ExtraNote)
	}
	entries, err := os.ReadDir(filepath.Join(root, "output", "received_files"))
	if err != nil || len(entries) != 1 || !strings.HasSuffix(entries[0].Name(), "_demo_pack.zip") {
		t.Fatalf("expected saved zip file on disk, entries=%v err=%v", entries, err)
	}
}

func TestSelectAudioEncodeParamsAndQuestionCacheIsolation(t *testing.T) {
	// 1. 4分钟歌曲在 18MB 上限下必须优先保留立体声 44.1kHz + 320kbps 高保真（绝不压成 64kbps 单声道）
	ch, sr, kbps := SelectAudioEncodeParams(240, 18*1024*1024)
	if ch != 2 || sr != 44100 || kbps < 192 {
		t.Fatalf("expected hi-fi stereo 44.1kHz >=192kbps for 4m song, got ch=%d sr=%d kbps=%d", ch, sr, kbps)
	}
	// 2. 10分钟长曲仍保持立体声高音质
	ch2, sr2, kbps2 := SelectAudioEncodeParams(600, 18*1024*1024)
	if ch2 != 2 || sr2 != 44100 || kbps2 < 128 {
		t.Fatalf("expected stereo >=128kbps for 10m track, got ch=%d sr=%d kbps=%d", ch2, sr2, kbps2)
	}
}

func writeTestZip(t *testing.T, dst string, files map[string]string) {
	t.Helper()
	f, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestExtractDocumentTextDocxXlsxPptxZip(t *testing.T) {
	dir := t.TempDir()

	// 1. .docx（段落 + 表格）
	docxPath := filepath.Join(dir, "demo.docx")
	writeTestZip(t, docxPath, map[string]string{
		"word/document.xml": `<?xml version="1.0" encoding="UTF-8"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>
  <w:p><w:r><w:t>星穹猎影 · 轩辕主题神器套装</w:t></w:r></w:p>
  <w:tbl><w:tr><w:tc><w:p><w:r><w:t>轩辕弓</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:t>穿墙12格+天雷</w:t></w:r></w:p></w:tc></w:tr></w:tbl>
</w:body></w:document>`,
	})
	txt, kind, err := ExtractDocumentText(context.Background(), docxPath)
	if err != nil || !strings.Contains(kind, "docx") || !strings.Contains(txt, "轩辕主题神器套装") || !strings.Contains(txt, "| 轩辕弓 | 穿墙12格+天雷 |") {
		t.Fatalf("docx extract unexpected: kind=%q txt=%q err=%v", kind, txt, err)
	}

	// 2. .xlsx
	xlsxPath := filepath.Join(dir, "sheet.xlsx")
	writeTestZip(t, xlsxPath, map[string]string{
		"xl/sharedStrings.xml": `<sst><si><t>装备</t></si><si><t>伤害</t></si></sst>`,
		"xl/worksheets/sheet1.xml": `<worksheet><sheetData><row><c t="s"><v>0</v></c><c t="s"><v>1</v></c></row><row><c t="inlineStr"><is><t>轩辕剑</t></is></c><c><v>999</v></c></row></sheetData></worksheet>`,
	})
	xtxt, _, err := ExtractDocumentText(context.Background(), xlsxPath)
	if err != nil || !strings.Contains(xtxt, "装备 | 伤害") || !strings.Contains(xtxt, "轩辕剑 | 999") {
		t.Fatalf("xlsx extract unexpected: txt=%q err=%v", xtxt, err)
	}

	// 3. .pptx
	pptxPath := filepath.Join(dir, "slides.pptx")
	writeTestZip(t, pptxPath, map[string]string{
		"ppt/slides/slide1.xml": `<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><p:cSld><p:spTree><p:sp><p:txBody><a:p><a:r><a:t>第一页标题</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:sld>`,
	})
	ptxt, _, err := ExtractDocumentText(context.Background(), pptxPath)
	if err != nil || !strings.Contains(ptxt, "【第 1 页】") || !strings.Contains(ptxt, "第一页标题") {
		t.Fatalf("pptx extract unexpected: txt=%q err=%v", ptxt, err)
	}

	// 4. .zip 仅列清单
	zipPath := filepath.Join(dir, "pack.zip")
	writeTestZip(t, zipPath, map[string]string{"readme.txt": "hello"})
	ztxt, _, err := ExtractDocumentText(context.Background(), zipPath)
	if err != nil || !strings.Contains(ztxt, "readme.txt") {
		t.Fatalf("zip list unexpected: txt=%q err=%v", ztxt, err)
	}
}
