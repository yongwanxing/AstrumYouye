package embed

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWordPieceAndTinyInt8BERTRoundTrip(t *testing.T) {
	tmp := t.TempDir()
	vocabPath := filepath.Join(tmp, "vocab.txt")
	vocabTxt := "[PAD]\n[UNK]\n[CLS]\n[SEP]\n幽\n夜\n主\n人\ngo\n##lang\n"
	if err := os.WriteFile(vocabPath, []byte(vocabTxt), 0o644); err != nil {
		t.Fatal(err)
	}
	tok, err := LoadWordPieceVocab(vocabPath)
	if err != nil {
		t.Fatal(err)
	}
	ids := tok.Encode("幽夜 Golang", 32)
	// [CLS](2), 幽(4), 夜(5), go(8), ##lang(9), [SEP](3)
	want := []int{2, 4, 5, 8, 9, 3}
	if len(ids) != len(want) {
		t.Fatalf("unexpected token ids: got %v want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("token[%d] got %d want %d", i, ids[i], want[i])
		}
	}

	// 构造微型 1 层 8 维 INT8 BERT 权重并验证序列化 -> 加载 -> 推理 -> 空闲自动卸载
	H, inter, vocab, maxPos := 8, 16, 10, 32
	ones := func(n int) []float32 {
		s := make([]float32, n)
		for i := range s {
			s[i] = 1.0
		}
		return s
	}
	ramp := func(r, c int) QuantMatrix {
		src := make([]float32, r*c)
		for i := range src {
			src[i] = float32((i%7)-3) * 0.1
		}
		return QuantizeRowWise(src, r, c)
	}

	bw := &bertWeights{
		meta: ModelMeta{
			Name:             "tiny-bge-test",
			VocabSize:        vocab,
			HiddenSize:       H,
			NumLayers:        1,
			NumHeads:         2,
			IntermediateSize: inter,
			MaxPosition:      maxPos,
			Pooling:          "cls",
			LayerNormEps:     1e-12,
		},
		wordEmb:  ramp(vocab, H),
		posEmb:   make([]float32, maxPos*H),
		tokType0: make([]float32, H),
		embLNG:   ones(H),
		embLNB:   make([]float32, H),
		layers: []bertLayer{
			{
				qW: ramp(H, H), qB: make([]float32, H),
				kW: ramp(H, H), kB: make([]float32, H),
				vW: ramp(H, H), vB: make([]float32, H),
				attOutW: ramp(H, H), attOutB: make([]float32, H),
				attLNG: ones(H), attLNB: make([]float32, H),
				interW: ramp(inter, H), interB: make([]float32, inter),
				outW: ramp(H, inter), outB: make([]float32, H),
				outLNG: ones(H), outLNB: make([]float32, H),
			},
		},
	}

	binPath := filepath.Join(tmp, "tiny.bin")
	if err := writeBinWeights(binPath, bw); err != nil {
		t.Fatal(err)
	}

	emb, err := NewBERTInt8Embedder(binPath, vocabPath, 60*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if emb.Loaded() {
		t.Fatalf("expected lazy load (not loaded before first Embed)")
	}
	v1, err := emb.Embed("幽夜主人")
	if err != nil {
		t.Fatal(err)
	}
	if !emb.Loaded() || len(v1) != H {
		t.Fatalf("expected loaded dim=%d, got loaded=%v len=%d", H, emb.Loaded(), len(v1))
	}
	// 验证 L2 归一化接近 1.0
	norm := Cosine(v1, v1)
	if math.Abs(float64(norm)-1.0) > 1e-4 {
		t.Fatalf("expected unit norm, got %f", norm)
	}
	// 验证空闲 TTL 后自动卸载释放内存
	time.Sleep(120 * time.Millisecond)
	if emb.Loaded() {
		t.Fatalf("expected weights auto-unloaded after idle TTL")
	}
}

func TestHashedNgramEmbedderChineseSimilarity(t *testing.T) {
	h := NewHashedNgramEmbedder(256)
	v1, _ := h.Embed("主人昨天去吉林滑雪摔了一跤")
	v2, _ := h.Embed("昨天去滑雪的时候摔跤了吗")
	v3, _ := h.Embed("今天晚饭吃麻辣烫还是拉面")
	sRel := Cosine(v1, v2)
	sIrr := Cosine(v1, v3)
	if sRel <= sIrr {
		t.Fatalf("expected related similarity (%f) > unrelated (%f)", sRel, sIrr)
	}
}
