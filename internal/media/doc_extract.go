package media

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxDocXMLReadBytes  = 8 << 20 // 单个 Office XML 条目最大解压 8MB，防 Zip Bomb
	maxPlainTextBytes   = 1 << 20 // 纯文本文件最大读取 1MB
	maxPDFStdoutBytes   = 1 << 20 // pdftotext 输出最大 1MB
	maxXLSXRowsPerSheet = 200
)

var plainTextExts = map[string]bool{
	".txt": true, ".md": true, ".markdown": true, ".json": true, ".jsonl": true,
	".yaml": true, ".yml": true, ".toml": true, ".ini": true, ".cfg": true, ".conf": true,
	".csv": true, ".tsv": true, ".log": true, ".xml": true, ".html": true, ".htm": true,
	".css": true, ".js": true, ".mjs": true, ".cjs": true, ".ts": true, ".tsx": true, ".jsx": true,
	".go": true, ".py": true, ".java": true, ".kt": true, ".c": true, ".h": true,
	".cpp": true, ".hpp": true, ".cc": true, ".cs": true, ".rs": true, ".php": true,
	".rb": true, ".sh": true, ".bash": true, ".zsh": true, ".bat": true, ".ps1": true,
	".sql": true, ".properties": true, ".gradle": true, ".mcmeta": true, ".lang": true,
}

// IsReadableDocumentExt 判断文件后缀是否支持纯 Go/安全只读正文提取。
func IsReadableDocumentExt(ext string) bool {
	e := strings.ToLower(strings.TrimSpace(ext))
	if plainTextExts[e] {
		return true
	}
	switch e {
	case ".docx", ".xlsx", ".pptx", ".pdf", ".zip", ".jar":
		return true
	}
	return false
}

// ExtractDocumentText 安全只读提取常见文档的正文文本（支持纯文本/代码、.docx、.xlsx、.pptx、.pdf 及 .zip 目录）。
// 全程不依赖宿主机 Shell，杜绝命令注入，适合全员与混批无障碍调用。
func ExtractDocumentText(ctx context.Context, filePath string) (text string, kind string, err error) {
	ext := strings.ToLower(filepath.Ext(filePath))
	switch {
	case plainTextExts[ext]:
		data, rErr := readFileUpTo(filePath, maxPlainTextBytes)
		if rErr != nil {
			return "", "文本文件", rErr
		}
		if len(data) == 0 {
			return "", "文本文件", nil
		}
		if !utf8.Valid(data) {
			return strings.ToValidUTF8(string(data), ""), "文本文件", nil
		}
		return string(data), "文本文件", nil
	case ext == ".docx":
		txt, dErr := extractDocxText(filePath)
		return txt, "Word 文档(.docx)", dErr
	case ext == ".xlsx":
		txt, xErr := extractXlsxText(filePath)
		return txt, "Excel 表格(.xlsx)", xErr
	case ext == ".pptx":
		txt, pErr := extractPptxText(filePath)
		return txt, "PPT 演示文稿(.pptx)", pErr
	case ext == ".pdf":
		txt, pdfErr := extractPDFText(ctx, filePath)
		return txt, "PDF 文档(.pdf)", pdfErr
	case ext == ".zip", ext == ".jar":
		txt, zErr := listZipEntries(filePath)
		return txt, "压缩包清单", zErr
	default:
		return "", "不支持的格式", fmt.Errorf("暂不支持直接解析 %s 格式的二进制文件", ext)
	}
}

func readZipFileLimited(f *zip.File, limit int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, limit))
}

// extractDocxText 纯 Go 解析 .docx（word/document.xml），保留段落换行与表格结构。
func extractDocxText(path string) (string, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return "", fmt.Errorf("无法打开 docx 压缩结构: %w", err)
	}
	defer zr.Close()

	var docFile *zip.File
	for _, f := range zr.File {
		if strings.EqualFold(f.Name, "word/document.xml") {
			docFile = f
			break
		}
	}
	if docFile == nil {
		return "", fmt.Errorf("docx 中未找到 word/document.xml")
	}
	raw, err := readZipFileLimited(docFile, maxDocXMLReadBytes)
	if err != nil {
		return "", err
	}

	dec := xml.NewDecoder(bytes.NewReader(raw))
	var out strings.Builder
	var curPara strings.Builder
	var curRow []string
	var curCell strings.Builder
	inTable := false
	inCell := false
	inText := false

	flushPara := func() {
		line := strings.TrimSpace(curPara.String())
		curPara.Reset()
		if line == "" {
			return
		}
		if inCell {
			if curCell.Len() > 0 {
				curCell.WriteString(" ")
			}
			curCell.WriteString(line)
		} else {
			if out.Len() > 0 {
				out.WriteByte('\n')
			}
			out.WriteString(line)
		}
	}

	for {
		tok, tErr := dec.Token()
		if tErr == io.EOF {
			break
		}
		if tErr != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "tbl":
				inTable = true
			case "tr":
				curRow = curRow[:0]
			case "tc":
				inCell = true
				curCell.Reset()
			case "t":
				inText = true
			case "tab":
				curPara.WriteByte('\t')
			case "br", "cr":
				curPara.WriteByte('\n')
			}
		case xml.CharData:
			if inText {
				curPara.Write(t)
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				inText = false
			case "p":
				flushPara()
			case "tc":
				flushPara()
				curRow = append(curRow, strings.TrimSpace(curCell.String()))
				curCell.Reset()
				inCell = false
			case "tr":
				nonEmpty := false
				for _, c := range curRow {
					if c != "" {
						nonEmpty = true
						break
					}
				}
				if nonEmpty {
					if out.Len() > 0 {
						out.WriteByte('\n')
					}
					out.WriteString("| ")
					out.WriteString(strings.Join(curRow, " | "))
					out.WriteString(" |")
				}
				curRow = curRow[:0]
			case "tbl":
				inTable = false
			}
		}
	}
	_ = inTable
	return strings.TrimSpace(out.String()), nil
}

// extractXlsxText 纯 Go 解析 .xlsx 共享字符串表与各工作表单元格内容。
func extractXlsxText(path string) (string, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return "", fmt.Errorf("无法打开 xlsx 压缩结构: %w", err)
	}
	defer zr.Close()

	var shared []string
	sheetFiles := make([]*zip.File, 0)
	for _, f := range zr.File {
		low := strings.ToLower(f.Name)
		if low == "xl/sharedstrings.xml" {
			if raw, rErr := readZipFileLimited(f, maxDocXMLReadBytes); rErr == nil {
				shared = parseXlsxSharedStrings(raw)
			}
		} else if strings.HasPrefix(low, "xl/worksheets/sheet") && strings.HasSuffix(low, ".xml") {
			sheetFiles = append(sheetFiles, f)
		}
	}
	if len(sheetFiles) == 0 {
		return "", fmt.Errorf("xlsx 中未找到工作表数据")
	}
	sort.Slice(sheetFiles, func(i, j int) bool {
		return naturalOrderNumber(sheetFiles[i].Name) < naturalOrderNumber(sheetFiles[j].Name)
	})

	var out strings.Builder
	for idx, sf := range sheetFiles {
		raw, rErr := readZipFileLimited(sf, maxDocXMLReadBytes)
		if rErr != nil {
			continue
		}
		rows := parseXlsxSheetRows(raw, shared, maxXLSXRowsPerSheet)
		if len(rows) == 0 {
			continue
		}
		if out.Len() > 0 {
			out.WriteString("\n\n")
		}
		fmt.Fprintf(&out, "【工作表 %d】\n", idx+1)
		for _, row := range rows {
			out.WriteString(strings.Join(row, " | "))
			out.WriteByte('\n')
		}
	}
	return strings.TrimSpace(out.String()), nil
}

func parseXlsxSharedStrings(raw []byte) []string {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var out []string
	var cur strings.Builder
	inSI := false
	inT := false
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "si" {
				inSI = true
				cur.Reset()
			} else if inSI && t.Name.Local == "t" {
				inT = true
			}
		case xml.CharData:
			if inT {
				cur.Write(t)
			}
		case xml.EndElement:
			if t.Name.Local == "t" {
				inT = false
			} else if t.Name.Local == "si" {
				out = append(out, cur.String())
				inSI = false
			}
		}
	}
	return out
}

func parseXlsxSheetRows(raw []byte, shared []string, maxRows int) [][]string {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var rows [][]string
	var curRow []string
	cellType := ""
	var valBuf strings.Builder
	inVal := false

	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "row":
				curRow = curRow[:0]
			case "c":
				cellType = ""
				for _, attr := range t.Attr {
					if attr.Name.Local == "t" {
						cellType = attr.Value
					}
				}
				valBuf.Reset()
			case "v", "t":
				inVal = true
			}
		case xml.CharData:
			if inVal {
				valBuf.Write(t)
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "v", "t":
				inVal = false
			case "c":
				v := strings.TrimSpace(valBuf.String())
				if cellType == "s" {
					if idx, convErr := strconv.Atoi(v); convErr == nil && idx >= 0 && idx < len(shared) {
						v = shared[idx]
					}
				}
				curRow = append(curRow, strings.TrimSpace(v))
				valBuf.Reset()
			case "row":
				hasAny := false
				for _, c := range curRow {
					if c != "" {
						hasAny = true
						break
					}
				}
				if hasAny {
					cp := make([]string, len(curRow))
					copy(cp, curRow)
					rows = append(rows, cp)
					if len(rows) >= maxRows {
						return rows
					}
				}
				curRow = curRow[:0]
			}
		}
	}
	return rows
}

// extractPptxText 纯 Go 按页号提取 .pptx 每页幻灯片文字。
func extractPptxText(path string) (string, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return "", fmt.Errorf("无法打开 pptx 压缩结构: %w", err)
	}
	defer zr.Close()

	var slides []*zip.File
	for _, f := range zr.File {
		low := strings.ToLower(f.Name)
		if strings.HasPrefix(low, "ppt/slides/slide") && strings.HasSuffix(low, ".xml") {
			slides = append(slides, f)
		}
	}
	if len(slides) == 0 {
		return "", fmt.Errorf("pptx 中未找到幻灯片正文")
	}
	sort.Slice(slides, func(i, j int) bool {
		return naturalOrderNumber(slides[i].Name) < naturalOrderNumber(slides[j].Name)
	})

	var out strings.Builder
	for idx, sf := range slides {
		raw, rErr := readZipFileLimited(sf, maxDocXMLReadBytes)
		if rErr != nil {
			continue
		}
		txt := extractXMLTextNodes(raw, "t", "p")
		if txt == "" {
			continue
		}
		if out.Len() > 0 {
			out.WriteString("\n\n")
		}
		fmt.Fprintf(&out, "【第 %d 页】\n%s", idx+1, txt)
	}
	return strings.TrimSpace(out.String()), nil
}

func extractXMLTextNodes(raw []byte, textTag, paraTag string) string {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var out strings.Builder
	var cur strings.Builder
	inText := false
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == textTag {
				inText = true
			}
		case xml.CharData:
			if inText {
				cur.Write(t)
			}
		case xml.EndElement:
			if t.Name.Local == textTag {
				inText = false
			} else if t.Name.Local == paraTag {
				if line := strings.TrimSpace(cur.String()); line != "" {
					if out.Len() > 0 {
						out.WriteByte('\n')
					}
					out.WriteString(line)
				}
				cur.Reset()
			}
		}
	}
	if line := strings.TrimSpace(cur.String()); line != "" {
		if out.Len() > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(line)
	}
	return strings.TrimSpace(out.String())
}

// extractPDFText 通过无 Shell 参数化调用系统 pdftotext（10s 超时）安全提取 PDF 纯文本。
func extractPDFText(ctx context.Context, path string) (string, error) {
	bin, err := exec.LookPath("pdftotext")
	if err != nil {
		return "", fmt.Errorf("服务器未安装 pdftotext，暂无法解析 PDF 文本")
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		absPath = path
	}
	tctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tctx, bin, "-enc", "UTF-8", absPath, "-")
	var stdout bytes.Buffer
	cmd.Stdout = &limitedBuffer{buf: &stdout, max: maxPDFStdoutBytes}
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("pdftotext 解析失败: %w", err)
	}
	txt := strings.TrimSpace(strings.ToValidUTF8(stdout.String(), ""))
	if txt == "" {
		return "（该 PDF 未检测到可复制文本层，可能是纯扫描图片型 PDF）", nil
	}
	return txt, nil
}

type limitedBuffer struct {
	buf *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	rem := l.max - l.buf.Len()
	if rem <= 0 {
		return len(p), nil
	}
	if len(p) > rem {
		l.buf.Write(p[:rem])
		return len(p), nil
	}
	return l.buf.Write(p)
}

func listZipEntries(path string) (string, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return "", fmt.Errorf("无法读取压缩包目录: %w", err)
	}
	defer zr.Close()
	var lines []string
	const maxList = 80
	for i, f := range zr.File {
		if i >= maxList {
			lines = append(lines, fmt.Sprintf("… 共 %d 个条目（仅展示前 %d 项）", len(zr.File), maxList))
			break
		}
		lines = append(lines, fmt.Sprintf("- %s (%s)", f.Name, formatByteSize(int64(f.UncompressedSize64))))
	}
	if len(lines) == 0 {
		return "（空压缩包）", nil
	}
	return strings.Join(lines, "\n"), nil
}

func naturalOrderNumber(name string) int {
	base := filepath.Base(name)
	var digits strings.Builder
	for _, r := range base {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
		}
	}
	if digits.Len() == 0 {
		return 0
	}
	n, _ := strconv.Atoi(digits.String())
	return n
}
