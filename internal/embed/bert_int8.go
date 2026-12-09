package embed

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"
)

// Embedder 是纯本地向量编码器统一接口。
type Embedder interface {
	Embed(text string) ([]float32, error)
	Dim() int
	Name() string
	Loaded() bool
	Unload()
}

// QuantMatrix 保存按行对称 INT8 量化后的线性层权重（[Rows, Cols]），体积仅为 FP32 的 1/4。
type QuantMatrix struct {
	Rows   int
	Cols   int
	Data   []int8    // len = Rows * Cols
	Scales []float32 // len = Rows
}

// ModelMeta 描述纯 Go INT8 BERT 模型结构，同时兼容 bge-small-zh-v1.5 (4层512维~24MB)
// 与 text2vec-base-chinese (12层768维~102MB)。
type ModelMeta struct {
	Name             string `json:"name"`
	VocabSize        int    `json:"vocab_size"`
	HiddenSize       int    `json:"hidden_size"`
	NumLayers        int    `json:"num_layers"`
	NumHeads         int    `json:"num_heads"`
	IntermediateSize int    `json:"intermediate_size"`
	MaxPosition      int    `json:"max_position"`
	Pooling          string `json:"pooling"` // "cls" | "mean"
	LayerNormEps     float64 `json:"layer_norm_eps"`
}

type bertLayer struct {
	qW, kW, vW, attOutW QuantMatrix
	qB, kB, vB, attOutB []float32
	attLNG, attLNB      []float32

	interW, outW   QuantMatrix
	interB, outB   []float32
	outLNG, outLNB []float32
}

type bertWeights struct {
	meta      ModelMeta
	wordEmb   QuantMatrix
	posEmb    []float32 // [MaxPosition * HiddenSize]
	tokType0  []float32 // [HiddenSize]
	embLNG    []float32
	embLNB    []float32
	layers    []bertLayer
}

// BERTInt8Embedder 是零 CGo、零外部运行时的纯 Go 本地 INT8 BERT 编码器。
// 内置惰性加载 + 空闲自动卸载（默认 120s 无调用自动释放权重并归还 OS 内存），极度省内存。
type BERTInt8Embedder struct {
	binPath   string
	vocabPath string
	maxLen    int
	idleTTL   time.Duration

	mu        sync.Mutex
	meta      ModelMeta
	tok       *WordPieceTokenizer
	weights   *bertWeights
	lastUsed  time.Time
	idleTimer *time.Timer
}

var yyeMagic = [4]byte{'Y', 'Y', 'E', '1'}

func NewBERTInt8Embedder(binPath, vocabPath string, idleTTL time.Duration) (*BERTInt8Embedder, error) {
	meta, err := readBinMeta(binPath)
	if err != nil {
		return nil, err
	}
	if vocabPath == "" {
		vocabPath = filepath.Join(filepath.Dir(binPath), "vocab.txt")
	}
	tok, err := LoadWordPieceVocab(vocabPath)
	if err != nil {
		return nil, fmt.Errorf("load vocab %s: %w", vocabPath, err)
	}
	if idleTTL <= 0 {
		idleTTL = 120 * time.Second
	}
	return &BERTInt8Embedder{
		binPath:   binPath,
		vocabPath: vocabPath,
		maxLen:    128,
		idleTTL:   idleTTL,
		meta:      meta,
		tok:       tok,
	}, nil
}

func (e *BERTInt8Embedder) Dim() int { return e.meta.HiddenSize }

func (e *BERTInt8Embedder) Name() string {
	if e.meta.Name != "" {
		return e.meta.Name + " (INT8 pure-Go)"
	}
	return "bert-int8-local"
}

func (e *BERTInt8Embedder) Loaded() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.weights != nil
}

func (e *BERTInt8Embedder) Unload() {
	e.mu.Lock()
	if e.idleTimer != nil {
		e.idleTimer.Stop()
		e.idleTimer = nil
	}
	wasLoaded := e.weights != nil
	e.weights = nil
	e.mu.Unlock()
	if wasLoaded {
		runtime.GC()
		debug.FreeOSMemory()
	}
}

func (e *BERTInt8Embedder) ensureLoadedLocked() (*bertWeights, error) {
	if e.weights == nil {
		w, err := loadBinWeights(e.binPath)
		if err != nil {
			return nil, err
		}
		e.weights = w
	}
	e.lastUsed = time.Now()
	if e.idleTimer != nil {
		e.idleTimer.Stop()
	}
	e.idleTimer = time.AfterFunc(e.idleTTL, func() {
		e.mu.Lock()
		if e.weights != nil && time.Since(e.lastUsed) >= e.idleTTL {
			e.weights = nil
			e.idleTimer = nil
			e.mu.Unlock()
			runtime.GC()
			debug.FreeOSMemory()
			return
		}
		e.mu.Unlock()
	})
	return e.weights, nil
}

func (e *BERTInt8Embedder) Embed(text string) ([]float32, error) {
	e.mu.Lock()
	w, err := e.ensureLoadedLocked()
	e.mu.Unlock()
	if err != nil {
		return nil, err
	}
	ids := e.tok.Encode(text, e.maxLen)
	return forwardBERT(w, ids), nil
}

func forwardBERT(w *bertWeights, ids []int) []float32 {
	seqLen := len(ids)
	H := w.meta.HiddenSize
	heads := w.meta.NumHeads
	headDim := H / heads
	inter := w.meta.IntermediateSize
	eps := float32(w.meta.LayerNormEps)
	if eps <= 0 {
		eps = 1e-12
	}

	// 1. Embeddings: word + pos + token_type_0 + LayerNorm
	hidden := make([]float32, seqLen*H)
	for s, id := range ids {
		if id < 0 || id >= w.wordEmb.Rows {
			id = 0
		}
		rowScale := w.wordEmb.Scales[id]
		wOff := id * H
		pOff := s * H
		if pOff+H > len(w.posEmb) {
			pOff = 0
		}
		dst := hidden[s*H : (s+1)*H]
		for j := 0; j < H; j++ {
			dst[j] = float32(w.wordEmb.Data[wOff+j])*rowScale + w.posEmb[pOff+j] + w.tokType0[j]
		}
		layerNormInPlace(dst, w.embLNG, w.embLNB, eps)
	}

	qBuf := make([]float32, seqLen*H)
	kBuf := make([]float32, seqLen*H)
	vBuf := make([]float32, seqLen*H)
	ctxBuf := make([]float32, seqLen*H)
	projBuf := make([]float32, seqLen*H)
	interBuf := make([]float32, seqLen*inter)
	invSqrtD := float32(1.0 / math.Sqrt(float64(headDim)))

	// 2. Encoder Layers
	for li := range w.layers {
		ly := &w.layers[li]
		linearInt8Seq(hidden, seqLen, &ly.qW, ly.qB, qBuf)
		linearInt8Seq(hidden, seqLen, &ly.kW, ly.kB, kBuf)
		linearInt8Seq(hidden, seqLen, &ly.vW, ly.vB, vBuf)

		// Multi-head self-attention
		scores := make([]float32, seqLen)
		for i := range ctxBuf {
			ctxBuf[i] = 0
		}
		for h := 0; h < heads; h++ {
			hOff := h * headDim
			for i := 0; i < seqLen; i++ {
				qVec := qBuf[i*H+hOff : i*H+hOff+headDim]
				maxS := float32(-1e30)
				for j := 0; j < seqLen; j++ {
					kVec := kBuf[j*H+hOff : j*H+hOff+headDim]
					var dot float32
					for d := 0; d < headDim; d++ {
						dot += qVec[d] * kVec[d]
					}
					dot *= invSqrtD
					scores[j] = dot
					if dot > maxS {
						maxS = dot
					}
				}
				var sumExp float32
				for j := 0; j < seqLen; j++ {
					eVal := float32(math.Exp(float64(scores[j] - maxS)))
					scores[j] = eVal
					sumExp += eVal
				}
				invSum := 1.0 / sumExp
				dst := ctxBuf[i*H+hOff : i*H+hOff+headDim]
				for j := 0; j < seqLen; j++ {
					prob := scores[j] * invSum
					vVec := vBuf[j*H+hOff : j*H+hOff+headDim]
					for d := 0; d < headDim; d++ {
						dst[d] += prob * vVec[d]
					}
				}
			}
		}

		// Attention output projection + residual + LayerNorm
		linearInt8Seq(ctxBuf, seqLen, &ly.attOutW, ly.attOutB, projBuf)
		for s := 0; s < seqLen; s++ {
			off := s * H
			for j := 0; j < H; j++ {
				hidden[off+j] += projBuf[off+j]
			}
			layerNormInPlace(hidden[off:off+H], ly.attLNG, ly.attLNB, eps)
		}

		// FFN intermediate + GELU + output + residual + LayerNorm
		linearInt8Seq(hidden, seqLen, &ly.interW, ly.interB, interBuf)
		for i, x := range interBuf {
			interBuf[i] = gelu(x)
		}
		linearInt8Seq(interBuf, seqLen, &ly.outW, ly.outB, projBuf)
		for s := 0; s < seqLen; s++ {
			off := s * H
			for j := 0; j < H; j++ {
				hidden[off+j] += projBuf[off+j]
			}
			layerNormInPlace(hidden[off:off+H], ly.outLNG, ly.outLNB, eps)
		}
	}

	// 3. Pooling (CLS or Mean) + L2 Normalize
	out := make([]float32, H)
	if strings.EqualFold(w.meta.Pooling, "mean") {
		inv := float32(1.0 / float64(seqLen))
		for s := 0; s < seqLen; s++ {
			off := s * H
			for j := 0; j < H; j++ {
				out[j] += hidden[off+j] * inv
			}
		}
	} else {
		copy(out, hidden[:H])
	}
	l2NormalizeInPlace(out)
	return out
}

func linearInt8Seq(in []float32, seqLen int, w *QuantMatrix, bias []float32, out []float32) {
	rows := w.Rows
	cols := w.Cols
	workers := runtime.GOMAXPROCS(0)
	if workers > 4 {
		workers = 4
	}
	if workers < 1 || rows < 64 {
		workers = 1
	}
	chunk := (rows + workers - 1) / workers
	var wg sync.WaitGroup
	for wk := 0; wk < workers; wk++ {
		rStart := wk * chunk
		if rStart >= rows {
			break
		}
		rEnd := rStart + chunk
		if rEnd > rows {
			rEnd = rows
		}
		wg.Add(1)
		go func(rs, re int) {
			defer wg.Done()
			for r := rs; r < re; r++ {
				wRow := w.Data[r*cols : (r+1)*cols]
				scale := w.Scales[r]
				bVal := bias[r]
				for s := 0; s < seqLen; s++ {
					xRow := in[s*cols : (s+1)*cols]
					var sum float32
					c := 0
					for ; c+3 < cols; c += 4 {
						sum += xRow[c]*float32(wRow[c]) +
							xRow[c+1]*float32(wRow[c+1]) +
							xRow[c+2]*float32(wRow[c+2]) +
							xRow[c+3]*float32(wRow[c+3])
					}
					for ; c < cols; c++ {
						sum += xRow[c] * float32(wRow[c])
					}
					out[s*rows+r] = sum*scale + bVal
				}
			}
		}(rStart, rEnd)
	}
	wg.Wait()
}

func layerNormInPlace(x, gamma, beta []float32, eps float32) {
	n := float32(len(x))
	var mean float32
	for _, v := range x {
		mean += v
	}
	mean /= n
	var variance float32
	for _, v := range x {
		d := v - mean
		variance += d * d
	}
	invStd := float32(1.0 / math.Sqrt(float64(variance/n+eps)))
	for i, v := range x {
		x[i] = (v-mean)*invStd*gamma[i] + beta[i]
	}
}

const invSqrt2 = 0.7071067811865475

func gelu(x float32) float32 {
	return 0.5 * x * float32(1.0+math.Erf(float64(x)*invSqrt2))
}

func l2NormalizeInPlace(v []float32) {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum <= 0 {
		return
	}
	inv := float32(1.0 / math.Sqrt(sum))
	for i := range v {
		v[i] *= inv
	}
}

// --- 二进制权重读写 (YYE1) ---

func writeFloat32Slice(w io.Writer, s []float32) error {
	var n uint32 = uint32(len(s))
	if err := binary.Write(w, binary.LittleEndian, n); err != nil {
		return err
	}
	return binary.Write(w, binary.LittleEndian, s)
}

func readFloat32Slice(r io.Reader) ([]float32, error) {
	var n uint32
	if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
		return nil, err
	}
	out := make([]float32, n)
	if err := binary.Read(r, binary.LittleEndian, out); err != nil {
		return nil, err
	}
	return out, nil
}

func writeQuantMatrix(w io.Writer, m *QuantMatrix) error {
	if err := binary.Write(w, binary.LittleEndian, uint32(m.Rows)); err != nil {
		return err
	}
	if err := binary.Write(w, binary.LittleEndian, uint32(m.Cols)); err != nil {
		return err
	}
	if err := binary.Write(w, binary.LittleEndian, m.Scales); err != nil {
		return err
	}
	return binary.Write(w, binary.LittleEndian, m.Data)
}

func readQuantMatrix(r io.Reader) (QuantMatrix, error) {
	var rows, cols uint32
	if err := binary.Read(r, binary.LittleEndian, &rows); err != nil {
		return QuantMatrix{}, err
	}
	if err := binary.Read(r, binary.LittleEndian, &cols); err != nil {
		return QuantMatrix{}, err
	}
	scales := make([]float32, rows)
	if err := binary.Read(r, binary.LittleEndian, scales); err != nil {
		return QuantMatrix{}, err
	}
	data := make([]int8, int(rows)*int(cols))
	if err := binary.Read(r, binary.LittleEndian, data); err != nil {
		return QuantMatrix{}, err
	}
	return QuantMatrix{Rows: int(rows), Cols: int(cols), Scales: scales, Data: data}, nil
}

func writeBinWeights(path string, bw *bertWeights) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	buf := bufio.NewWriterSize(f, 256*1024)
	if _, err := buf.Write(yyeMagic[:]); err != nil {
		f.Close()
		return err
	}
	metaBytes, _ := json.Marshal(bw.meta)
	if err := binary.Write(buf, binary.LittleEndian, uint32(len(metaBytes))); err != nil {
		f.Close()
		return err
	}
	if _, err := buf.Write(metaBytes); err != nil {
		f.Close()
		return err
	}
	writeSteps := []func() error{
		func() error { return writeQuantMatrix(buf, &bw.wordEmb) },
		func() error { return writeFloat32Slice(buf, bw.posEmb) },
		func() error { return writeFloat32Slice(buf, bw.tokType0) },
		func() error { return writeFloat32Slice(buf, bw.embLNG) },
		func() error { return writeFloat32Slice(buf, bw.embLNB) },
	}
	for _, fn := range writeSteps {
		if err := fn(); err != nil {
			f.Close()
			return err
		}
	}
	for i := range bw.layers {
		ly := &bw.layers[i]
		lSteps := []func() error{
			func() error { return writeQuantMatrix(buf, &ly.qW) },
			func() error { return writeFloat32Slice(buf, ly.qB) },
			func() error { return writeQuantMatrix(buf, &ly.kW) },
			func() error { return writeFloat32Slice(buf, ly.kB) },
			func() error { return writeQuantMatrix(buf, &ly.vW) },
			func() error { return writeFloat32Slice(buf, ly.vB) },
			func() error { return writeQuantMatrix(buf, &ly.attOutW) },
			func() error { return writeFloat32Slice(buf, ly.attOutB) },
			func() error { return writeFloat32Slice(buf, ly.attLNG) },
			func() error { return writeFloat32Slice(buf, ly.attLNB) },
			func() error { return writeQuantMatrix(buf, &ly.interW) },
			func() error { return writeFloat32Slice(buf, ly.interB) },
			func() error { return writeQuantMatrix(buf, &ly.outW) },
			func() error { return writeFloat32Slice(buf, ly.outB) },
			func() error { return writeFloat32Slice(buf, ly.outLNG) },
			func() error { return writeFloat32Slice(buf, ly.outLNB) },
		}
		for _, fn := range lSteps {
			if err := fn(); err != nil {
				f.Close()
				return err
			}
		}
	}
	if err := buf.Flush(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readBinMeta(path string) (ModelMeta, error) {
	f, err := os.Open(path)
	if err != nil {
		return ModelMeta{}, err
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return ModelMeta{}, err
	}
	if magic != yyeMagic {
		return ModelMeta{}, fmt.Errorf("invalid embed bin magic: %q", string(magic[:]))
	}
	var mlen uint32
	if err := binary.Read(f, binary.LittleEndian, &mlen); err != nil {
		return ModelMeta{}, err
	}
	raw := make([]byte, mlen)
	if _, err := io.ReadFull(f, raw); err != nil {
		return ModelMeta{}, err
	}
	var meta ModelMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return ModelMeta{}, err
	}
	return meta, nil
}

func loadBinWeights(path string) (*bertWeights, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 256*1024)
	var magic [4]byte
	if _, err := io.ReadFull(br, magic[:]); err != nil {
		return nil, err
	}
	if magic != yyeMagic {
		return nil, fmt.Errorf("invalid embed bin magic")
	}
	var mlen uint32
	if err := binary.Read(br, binary.LittleEndian, &mlen); err != nil {
		return nil, err
	}
	raw := make([]byte, mlen)
	if _, err := io.ReadFull(br, raw); err != nil {
		return nil, err
	}
	var meta ModelMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, err
	}
	bw := &bertWeights{meta: meta, layers: make([]bertLayer, meta.NumLayers)}
	if bw.wordEmb, err = readQuantMatrix(br); err != nil {
		return nil, err
	}
	if bw.posEmb, err = readFloat32Slice(br); err != nil {
		return nil, err
	}
	if bw.tokType0, err = readFloat32Slice(br); err != nil {
		return nil, err
	}
	if bw.embLNG, err = readFloat32Slice(br); err != nil {
		return nil, err
	}
	if bw.embLNB, err = readFloat32Slice(br); err != nil {
		return nil, err
	}
	for i := 0; i < meta.NumLayers; i++ {
		ly := &bw.layers[i]
		if ly.qW, err = readQuantMatrix(br); err != nil {
			return nil, err
		}
		if ly.qB, err = readFloat32Slice(br); err != nil {
			return nil, err
		}
		if ly.kW, err = readQuantMatrix(br); err != nil {
			return nil, err
		}
		if ly.kB, err = readFloat32Slice(br); err != nil {
			return nil, err
		}
		if ly.vW, err = readQuantMatrix(br); err != nil {
			return nil, err
		}
		if ly.vB, err = readFloat32Slice(br); err != nil {
			return nil, err
		}
		if ly.attOutW, err = readQuantMatrix(br); err != nil {
			return nil, err
		}
		if ly.attOutB, err = readFloat32Slice(br); err != nil {
			return nil, err
		}
		if ly.attLNG, err = readFloat32Slice(br); err != nil {
			return nil, err
		}
		if ly.attLNB, err = readFloat32Slice(br); err != nil {
			return nil, err
		}
		if ly.interW, err = readQuantMatrix(br); err != nil {
			return nil, err
		}
		if ly.interB, err = readFloat32Slice(br); err != nil {
			return nil, err
		}
		if ly.outW, err = readQuantMatrix(br); err != nil {
			return nil, err
		}
		if ly.outB, err = readFloat32Slice(br); err != nil {
			return nil, err
		}
		if ly.outLNG, err = readFloat32Slice(br); err != nil {
			return nil, err
		}
		if ly.outLNB, err = readFloat32Slice(br); err != nil {
			return nil, err
		}
	}
	return bw, nil
}

// --- 向量工具函数 + 零内存中文 N-gram 兜底编码器 ---

func Cosine(a, b []float32) float32 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot float32
	for i := range a {
		dot += a[i] * b[i]
	}
	return dot
}

func EncodeVec(v []float32) []byte {
	if len(v) == 0 {
		return nil
	}
	buf := make([]byte, len(v)*4)
	for i, x := range v {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(x))
	}
	return buf
}

func DecodeVec(b []byte) []float32 {
	if len(b) == 0 || len(b)%4 != 0 {
		return nil
	}
	n := len(b) / 4
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return out
}

// HashedNgramEmbedder 是零外部模型文件的轻量中文单字+双字+词组哈希向量编码器（内存占用 < 1KB），
// 当本地尚未转换 INT8 BERT 权重时无缝兜底，配合 SQLite FTS5 提供高召回混合检索。
type HashedNgramEmbedder struct {
	dim int
}

func NewHashedNgramEmbedder(dim int) *HashedNgramEmbedder {
	if dim <= 0 {
		dim = 256
	}
	return &HashedNgramEmbedder{dim: dim}
}

func (h *HashedNgramEmbedder) Dim() int     { return h.dim }
func (h *HashedNgramEmbedder) Name() string { return "zh-ngram-hybrid (zero-RAM fallback)" }
func (h *HashedNgramEmbedder) Loaded() bool { return true }
func (h *HashedNgramEmbedder) Unload()      {}

func fnv1a32(s string) uint32 {
	var hash uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		hash ^= uint32(s[i])
		hash *= 16777619
	}
	return hash
}

func (h *HashedNgramEmbedder) Embed(text string) ([]float32, error) {
	vec := make([]float32, h.dim)
	norm := strings.ToLower(strings.TrimSpace(text))
	if norm == "" {
		return vec, nil
	}
	addFeature := func(feat string, weight float32) {
		hv := fnv1a32(feat)
		idx := int(hv % uint32(h.dim))
		sign := float32(1.0)
		if (hv>>31)&1 == 1 {
			sign = -1.0
		}
		vec[idx] += sign * weight
	}
	runes := []rune(norm)
	for i, r := range runes {
		if isPunct(r) || r == ' ' || r == '\n' || r == '\t' {
			continue
		}
		if isCJK(r) {
			addFeature("u:"+string(r), 1.0)
			if i+1 < len(runes) && isCJK(runes[i+1]) {
				addFeature("b:"+string(runes[i:i+2]), 1.8)
			}
		}
	}
	for _, tok := range basicTokenize(norm) {
		if len([]rune(tok)) >= 2 {
			addFeature("w:"+tok, 2.0)
		}
	}
	l2NormalizeInPlace(vec)
	return vec, nil
}
