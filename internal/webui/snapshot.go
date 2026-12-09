package webui

import (
	"fmt"
	"math"
	"regexp"
	"sync"
	"time"

	"AstrumYouye/internal/llm"
)

var (
	secretKeyRe = regexp.MustCompile(`(?i)\b(sk-[a-zA-Z0-9_-]{8,}|tvly-[a-zA-Z0-9_-]{8,}|ghp_[a-zA-Z0-9]{10,}|Bearer\s+[a-zA-Z0-9._-]{10,})\b`)
	yamlKeyRe   = regexp.MustCompile(`(?im)^(\s*(?:[a-z0-9_]*(?:api_key|token|password|secret)[a-z0-9_]*)\s*:\s*)(.+)$`)
)

// RedactSecrets 对日志、快照和原始 YAML 中的敏感密钥脱敏。
func RedactSecrets(s string) string {
	if s == "" {
		return ""
	}
	s = secretKeyRe.ReplaceAllStringFunc(s, func(m string) string {
		if len(m) <= 10 {
			return "***"
		}
		return m[:6] + "…***…" + m[len(m)-3:]
	})
	return s
}

func RedactYAML(raw string) string {
	s := yamlKeyRe.ReplaceAllStringFunc(raw, func(line string) string {
		sub := yamlKeyRe.FindStringSubmatch(line)
		if len(sub) < 3 {
			return line
		}
		val := sub[2]
		if val == "''" || val == `""` || val == "" {
			return line
		}
		return sub[1] + `"***REDACTED***"`
	})
	return RedactSecrets(s)
}

// SnapshotMessage 脱敏后的上下文消息视图。
type SnapshotMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	Chars   int    `json:"chars"`
}

// ContextSnapshot 记录单次 LLM 推理的完整上下文与性能指标。
type ContextSnapshot struct {
	ID               string            `json:"id"`
	Timestamp        string            `json:"timestamp"`
	ChatID           string            `json:"chat_id"`
	Mode             string            `json:"mode"`
	Source           string            `json:"source"` // "qq" | "sandbox" | "ice_break"
	Model            string            `json:"model"`
	Profile          string            `json:"profile"`
	TTFTSeconds      float64           `json:"ttft_seconds"`
	TotalSeconds     float64           `json:"total_seconds"`
	PromptTokens     int               `json:"prompt_tokens"`
	CachedTokens     int               `json:"cached_tokens"`
	CacheHitPct      float64           `json:"cache_hit_pct"`
	CompletionTokens int               `json:"completion_tokens"`
	ReasoningTokens  int               `json:"reasoning_tokens"`
	MessageCount     int               `json:"message_count"`
	ReplyPreview     string            `json:"reply_preview"`
	ReplyFull        string            `json:"reply_full,omitempty"`
	Messages         []SnapshotMessage `json:"messages,omitempty"`
}

// SnapshotStore 保存最近 N 次上下文快照（内存环形缓冲，零磁盘负担）。
type SnapshotStore struct {
	mu      sync.RWMutex
	maxSize int
	seq     int64
	items   []ContextSnapshot
}

func NewSnapshotStore(maxSize int) *SnapshotStore {
	if maxSize <= 0 {
		maxSize = 50
	}
	return &SnapshotStore{
		maxSize: maxSize,
		items:   make([]ContextSnapshot, 0, maxSize),
	}
}

func (s *SnapshotStore) Record(chatID, mode, source, profile string, msgs []llm.ChatMessage, res llm.ChatResult) ContextSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	id := fmt.Sprintf("snap_%d_%d", time.Now().Unix(), s.seq)

	sm := make([]SnapshotMessage, 0, len(msgs))
	for _, m := range msgs {
		text := RedactSecrets(fmt.Sprint(m.Content))
		sm = append(sm, SnapshotMessage{
			Role:    m.Role,
			Content: text,
			Chars:   len([]rune(text)),
		})
	}
	cached := res.Usage.CachedTokens()
	cachePct := 0.0
	if res.Usage.PromptTokens > 0 && cached > 0 {
		cachePct = math.Round(float64(cached)*1000.0/float64(res.Usage.PromptTokens)) / 10.0
	}
	reply := RedactSecrets(res.Content)
	preview := reply
	if runes := []rune(preview); len(runes) > 120 {
		preview = string(runes[:120]) + "…"
	}
	snap := ContextSnapshot{
		ID:               id,
		Timestamp:        time.Now().Format("2006-01-02 15:04:05"),
		ChatID:           chatID,
		Mode:             mode,
		Source:           source,
		Model:            res.Model,
		Profile:          profile,
		TTFTSeconds:      math.Round(res.TTFT.Seconds()*100) / 100,
		TotalSeconds:     math.Round(res.TotalDuration.Seconds()*100) / 100,
		PromptTokens:     res.Usage.PromptTokens,
		CachedTokens:     cached,
		CacheHitPct:      cachePct,
		CompletionTokens: res.Usage.CompletionTokens,
		ReasoningTokens:  res.Usage.ReasoningTokens(),
		MessageCount:     len(sm),
		ReplyPreview:     preview,
		ReplyFull:        reply,
		Messages:         sm,
	}
	if len(s.items) >= s.maxSize {
		copy(s.items, s.items[1:])
		s.items[len(s.items)-1] = snap
	} else {
		s.items = append(s.items, snap)
	}
	return snap
}

// List 返回倒序摘要列表（不含冗长 messages 正文，按需点击详情拉取）。
func (s *SnapshotStore) List(limit int) []ContextSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 || limit > len(s.items) {
		limit = len(s.items)
	}
	out := make([]ContextSnapshot, 0, limit)
	for i := len(s.items) - 1; i >= 0 && len(out) < limit; i-- {
		cp := s.items[i]
		cp.Messages = nil
		cp.ReplyFull = ""
		out = append(out, cp)
	}
	return out
}

func (s *SnapshotStore) Get(id string) (ContextSnapshot, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := len(s.items) - 1; i >= 0; i-- {
		if s.items[i].ID == id {
			return s.items[i], true
		}
	}
	return ContextSnapshot{}, false
}

// MetricsSummary 汇总最近请求的平均首字延迟与 KV-Cache 命中率。
type MetricsSummary struct {
	TotalRequests  int     `json:"total_requests"`
	AvgTTFTSeconds float64 `json:"avg_ttft_seconds"`
	AvgCacheHitPct float64 `json:"avg_cache_hit_pct"`
	LastModel      string  `json:"last_model"`
	LastTTFT       float64 `json:"last_ttft_seconds"`
	LastCacheHit   float64 `json:"last_cache_hit_pct"`
}

func (s *SnapshotStore) Summary() MetricsSummary {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := len(s.items)
	if n == 0 {
		return MetricsSummary{}
	}
	var sumTTFT, sumCache float64
	var cacheSamples int
	for _, it := range s.items {
		sumTTFT += it.TTFTSeconds
		if it.PromptTokens > 0 {
			sumCache += it.CacheHitPct
			cacheSamples++
		}
	}
	last := s.items[n-1]
	avgCache := 0.0
	if cacheSamples > 0 {
		avgCache = math.Round((sumCache/float64(cacheSamples))*10) / 10
	}
	return MetricsSummary{
		TotalRequests:  n,
		AvgTTFTSeconds: math.Round((sumTTFT/float64(n))*100) / 100,
		AvgCacheHitPct: avgCache,
		LastModel:      last.Model,
		LastTTFT:       last.TTFTSeconds,
		LastCacheHit:   last.CacheHitPct,
	}
}
