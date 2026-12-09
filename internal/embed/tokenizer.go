package embed

import (
	"bufio"
	"os"
	"strings"
	"unicode"
)

// WordPieceTokenizer 是零外部依赖的纯 Go 中文 BERT WordPiece 分词器，
// 100% 兼容 bge-small-zh-v1.5 / text2vec-base-chinese 的 vocab.txt。
type WordPieceTokenizer struct {
	vocab map[string]int
	clsID int
	sepID int
	unkID int
}

func LoadWordPieceVocab(path string) (*WordPieceTokenizer, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	vocab := make(map[string]int, 22000)
	scanner := bufio.NewScanner(f)
	idx := 0
	for scanner.Scan() {
		tok := strings.TrimRight(scanner.Text(), "\r\n")
		vocab[tok] = idx
		idx++
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return NewWordPieceFromMap(vocab), nil
}

func NewWordPieceFromMap(vocab map[string]int) *WordPieceTokenizer {
	get := func(tok string, fallback int) int {
		if id, ok := vocab[tok]; ok {
			return id
		}
		return fallback
	}
	return &WordPieceTokenizer{
		vocab: vocab,
		clsID: get("[CLS]", 101),
		sepID: get("[SEP]", 102),
		unkID: get("[UNK]", 100),
	}
}

func (t *WordPieceTokenizer) VocabSize() int { return len(t.vocab) }

func isCJK(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) ||
		(r >= 0x3400 && r <= 0x4DBF) ||
		(r >= 0x20000 && r <= 0x2A6DF) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0x3000 && r <= 0x303F) ||
		(r >= 0xFF00 && r <= 0xFFEF)
}

func isPunct(r rune) bool {
	if (r >= 33 && r <= 47) || (r >= 58 && r <= 64) || (r >= 91 && r <= 96) || (r >= 123 && r <= 126) {
		return true
	}
	return unicode.IsPunct(r) || unicode.IsSymbol(r)
}

func basicTokenize(text string) []string {
	var b strings.Builder
	for _, r := range text {
		if r == 0 || r == 0xFFFD || unicode.IsControl(r) {
			if r == '\t' || r == '\n' || r == '\r' {
				b.WriteByte(' ')
			}
			continue
		}
		if isCJK(r) || isPunct(r) {
			b.WriteByte(' ')
			b.WriteRune(unicode.ToLower(r))
			b.WriteByte(' ')
		} else {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return strings.Fields(b.String())
}

// Encode 把文本切分为 [CLS] ... [SEP] 的 token ID 切片，最多保留 maxLen 个 token。
func (t *WordPieceTokenizer) Encode(text string, maxLen int) []int {
	if maxLen <= 2 {
		maxLen = 256
	}
	ids := make([]int, 0, 32)
	ids = append(ids, t.clsID)

	for _, tok := range basicTokenize(text) {
		if len(ids) >= maxLen-1 {
			break
		}
		if id, ok := t.vocab[tok]; ok {
			ids = append(ids, id)
			continue
		}
		runes := []rune(tok)
		if len(runes) > 100 {
			ids = append(ids, t.unkID)
			continue
		}
		start := 0
		var subIDs []int
		bad := false
		for start < len(runes) {
			end := len(runes)
			curID := -1
			for start < end {
				substr := string(runes[start:end])
				if start > 0 {
					substr = "##" + substr
				}
				if id, ok := t.vocab[substr]; ok {
					curID = id
					break
				}
				end--
			}
			if curID < 0 {
				bad = true
				break
			}
			subIDs = append(subIDs, curID)
			start = end
		}
		if bad {
			ids = append(ids, t.unkID)
		} else {
			for _, sid := range subIDs {
				if len(ids) >= maxLen-1 {
					break
				}
				ids = append(ids, sid)
			}
		}
	}

	ids = append(ids, t.sepID)
	return ids
}
