package embed

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
)

type stTensorInfo struct {
	DType   string   `json:"dtype"`
	Shape   []int    `json:"shape"`
	Offsets [2]int64 `json:"data_offsets"`
}

// ConvertSafetensorsToInt8 纯 Go 直读 HuggingFace model.safetensors + config.json，
// 按行对称 INT8 量化导出为紧凑的 youye_embed_int8.bin（零 Python / PyTorch 依赖）。
// 同时兼容 BAAI/bge-small-zh-v1.5 (~24MB) 与 shibing624/text2vec-base-chinese (~102MB)。
func ConvertSafetensorsToInt8(modelDir, outBinPath string) error {
	cfgRaw, err := os.ReadFile(filepath.Join(modelDir, "config.json"))
	if err != nil {
		return fmt.Errorf("read config.json: %w", err)
	}
	var hfCfg struct {
		VocabSize        int     `json:"vocab_size"`
		HiddenSize       int     `json:"hidden_size"`
		NumHiddenLayers  int     `json:"num_hidden_layers"`
		NumAttentionHeads int    `json:"num_attention_heads"`
		IntermediateSize int     `json:"intermediate_size"`
		MaxPosition      int     `json:"max_position_embeddings"`
		LayerNormEps     float64 `json:"layer_norm_eps"`
	}
	if err := json.Unmarshal(cfgRaw, &hfCfg); err != nil {
		return fmt.Errorf("parse config.json: %w", err)
	}

	pooling := "mean"
	baseName := strings.ToLower(filepath.Base(modelDir))
	if strings.Contains(baseName, "bge") {
		pooling = "cls"
	}
	if rawPool, err := os.ReadFile(filepath.Join(modelDir, "1_Pooling", "config.json")); err == nil {
		var pcfg struct {
			PoolingModeClsToken bool `json:"pooling_mode_cls_token"`
			PoolingModeMean     bool `json:"pooling_mode_mean_tokens"`
		}
		if json.Unmarshal(rawPool, &pcfg) == nil {
			if pcfg.PoolingModeClsToken && !pcfg.PoolingModeMean {
				pooling = "cls"
			} else if pcfg.PoolingModeMean {
				pooling = "mean"
			}
		}
	}

	stPath := filepath.Join(modelDir, "model.safetensors")
	f, err := os.Open(stPath)
	if err != nil {
		return fmt.Errorf("open model.safetensors: %w", err)
	}
	defer f.Close()

	var headerLen uint64
	if err := binary.Read(f, binary.LittleEndian, &headerLen); err != nil {
		return err
	}
	headerBytes := make([]byte, headerLen)
	if _, err := io.ReadFull(f, headerBytes); err != nil {
		return err
	}
	rawMap := map[string]json.RawMessage{}
	if err := json.Unmarshal(headerBytes, &rawMap); err != nil {
		return err
	}
	tensors := map[string]stTensorInfo{}
	for k, v := range rawMap {
		if k == "__metadata__" {
			continue
		}
		var info stTensorInfo
		if json.Unmarshal(v, &info) == nil {
			tensors[k] = info
		}
	}
	dataBase := int64(8 + headerLen)

	readF32 := func(candidates ...string) ([]float32, []int, error) {
		for _, name := range candidates {
			info, ok := tensors[name]
			if !ok {
				continue
			}
			size := info.Offsets[1] - info.Offsets[0]
			raw := make([]byte, size)
			if _, err := f.ReadAt(raw, dataBase+info.Offsets[0]); err != nil {
				return nil, nil, err
			}
			out, err := decodeTensorF32(raw, info.DType)
			return out, info.Shape, err
		}
		return nil, nil, fmt.Errorf("tensor not found: %v", candidates)
	}

	readQMat := func(candidates ...string) (QuantMatrix, error) {
		vals, shape, err := readF32(candidates...)
		if err != nil {
			return QuantMatrix{}, err
		}
		if len(shape) != 2 {
			return QuantMatrix{}, fmt.Errorf("expected 2D tensor for %v, got %v", candidates, shape)
		}
		return QuantizeRowWise(vals, shape[0], shape[1]), nil
	}

	// 支持带 "bert." 前缀和不带前缀的 safetensors 权重命名
	tNames := func(suffix string) []string {
		return []string{"bert." + suffix, suffix}
	}

	meta := ModelMeta{
		Name:             filepath.Base(modelDir),
		VocabSize:        hfCfg.VocabSize,
		HiddenSize:       hfCfg.HiddenSize,
		NumLayers:        hfCfg.NumHiddenLayers,
		NumHeads:         hfCfg.NumAttentionHeads,
		IntermediateSize: hfCfg.IntermediateSize,
		MaxPosition:      hfCfg.MaxPosition,
		Pooling:          pooling,
		LayerNormEps:     hfCfg.LayerNormEps,
	}

	bw := &bertWeights{
		meta:   meta,
		layers: make([]bertLayer, meta.NumLayers),
	}
	if bw.wordEmb, err = readQMat(tNames("embeddings.word_embeddings.weight")...); err != nil {
		return err
	}
	if bw.posEmb, _, err = readF32(tNames("embeddings.position_embeddings.weight")...); err != nil {
		return err
	}
	tokTypes, _, err := readF32(tNames("embeddings.token_type_embeddings.weight")...)
	if err != nil {
		return err
	}
	bw.tokType0 = tokTypes[:meta.HiddenSize]
	if bw.embLNG, _, err = readF32(append(tNames("embeddings.LayerNorm.weight"), tNames("embeddings.LayerNorm.gamma")...)...); err != nil {
		return err
	}
	if bw.embLNB, _, err = readF32(append(tNames("embeddings.LayerNorm.bias"), tNames("embeddings.LayerNorm.beta")...)...); err != nil {
		return err
	}

	for i := 0; i < meta.NumLayers; i++ {
		p := fmt.Sprintf("encoder.layer.%d.", i)
		ly := &bw.layers[i]
		if ly.qW, err = readQMat(tNames(p + "attention.self.query.weight")...); err != nil {
			return err
		}
		if ly.qB, _, err = readF32(tNames(p + "attention.self.query.bias")...); err != nil {
			return err
		}
		if ly.kW, err = readQMat(tNames(p + "attention.self.key.weight")...); err != nil {
			return err
		}
		if ly.kB, _, err = readF32(tNames(p + "attention.self.key.bias")...); err != nil {
			return err
		}
		if ly.vW, err = readQMat(tNames(p + "attention.self.value.weight")...); err != nil {
			return err
		}
		if ly.vB, _, err = readF32(tNames(p + "attention.self.value.bias")...); err != nil {
			return err
		}
		if ly.attOutW, err = readQMat(tNames(p + "attention.output.dense.weight")...); err != nil {
			return err
		}
		if ly.attOutB, _, err = readF32(tNames(p + "attention.output.dense.bias")...); err != nil {
			return err
		}
		if ly.attLNG, _, err = readF32(append(tNames(p+"attention.output.LayerNorm.weight"), tNames(p+"attention.output.LayerNorm.gamma")...)...); err != nil {
			return err
		}
		if ly.attLNB, _, err = readF32(append(tNames(p+"attention.output.LayerNorm.bias"), tNames(p+"attention.output.LayerNorm.beta")...)...); err != nil {
			return err
		}
		if ly.interW, err = readQMat(tNames(p + "intermediate.dense.weight")...); err != nil {
			return err
		}
		if ly.interB, _, err = readF32(tNames(p + "intermediate.dense.bias")...); err != nil {
			return err
		}
		if ly.outW, err = readQMat(tNames(p + "output.dense.weight")...); err != nil {
			return err
		}
		if ly.outB, _, err = readF32(tNames(p + "output.dense.bias")...); err != nil {
			return err
		}
		if ly.outLNG, _, err = readF32(append(tNames(p+"output.LayerNorm.weight"), tNames(p+"output.LayerNorm.gamma")...)...); err != nil {
			return err
		}
		if ly.outLNB, _, err = readF32(append(tNames(p+"output.LayerNorm.bias"), tNames(p+"output.LayerNorm.beta")...)...); err != nil {
			return err
		}
	}

	// 同目录顺带复制 vocab.txt，便于独立部署
	if vocabData, err := os.ReadFile(filepath.Join(modelDir, "vocab.txt")); err == nil {
		outVocab := filepath.Join(filepath.Dir(outBinPath), "vocab.txt")
		if outVocab != filepath.Join(modelDir, "vocab.txt") {
			_ = os.MkdirAll(filepath.Dir(outVocab), 0o755)
			_ = os.WriteFile(outVocab, vocabData, 0o644)
		}
	}

	return writeBinWeights(outBinPath, bw)
}

// QuantizeRowWise 把 FP32 矩阵按行对称量化为 INT8（范围 -127..127）。
func QuantizeRowWise(src []float32, rows, cols int) QuantMatrix {
	data := make([]int8, rows*cols)
	scales := make([]float32, rows)
	for r := 0; r < rows; r++ {
		off := r * cols
		var maxAbs float32
		for c := 0; c < cols; c++ {
			v := src[off+c]
			if v < 0 {
				v = -v
			}
			if v > maxAbs {
				maxAbs = v
			}
		}
		if maxAbs == 0 {
			scales[r] = 1.0
			continue
		}
		scale := maxAbs / 127.0
		scales[r] = scale
		inv := 1.0 / scale
		for c := 0; c < cols; c++ {
			q := int(math.Round(float64(src[off+c] * inv)))
			if q > 127 {
				q = 127
			} else if q < -127 {
				q = -127
			}
			data[off+c] = int8(q)
		}
	}
	return QuantMatrix{Rows: rows, Cols: cols, Data: data, Scales: scales}
}

func decodeTensorF32(raw []byte, dtype string) ([]float32, error) {
	switch strings.ToUpper(dtype) {
	case "F32":
		n := len(raw) / 4
		out := make([]float32, n)
		for i := 0; i < n; i++ {
			out[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:]))
		}
		return out, nil
	case "BF16":
		n := len(raw) / 2
		out := make([]float32, n)
		for i := 0; i < n; i++ {
			bits := uint32(binary.LittleEndian.Uint16(raw[i*2:])) << 16
			out[i] = math.Float32frombits(bits)
		}
		return out, nil
	case "F16":
		n := len(raw) / 2
		out := make([]float32, n)
		for i := 0; i < n; i++ {
			out[i] = float16To32(binary.LittleEndian.Uint16(raw[i*2:]))
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported safetensors dtype: %s", dtype)
	}
}

func float16To32(h uint16) float32 {
	sign := uint32((h >> 15) & 1)
	exp := uint32((h >> 10) & 0x1F)
	frac := uint32(h & 0x3FF)
	switch exp {
	case 0:
		if frac == 0 {
			return math.Float32frombits(sign << 31)
		}
		val := float32(frac) / 1024.0 * float32(math.Pow(2, -14))
		if sign == 1 {
			return -val
		}
		return val
	case 0x1F:
		return math.Float32frombits((sign << 31) | 0x7F800000 | (frac << 13))
	default:
		return math.Float32frombits((sign << 31) | ((exp + 112) << 23) | (frac << 13))
	}
}
