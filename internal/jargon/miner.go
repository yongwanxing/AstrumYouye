package jargon

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/llm"
	"AstrumYouye/internal/memory"
)

var (
	xmlMsgTagRe   = regexp.MustCompile(`<message\s+[^>]*speaker="([^"]*)"[^>]*>([\s\S]*?)</message>`)
	xmlAnyTagRe   = regexp.MustCompile(`<[^>]+>`)
	jsonArrayRe   = regexp.MustCompile(`(?s)\[.*\]`)
)

// Candidate 表示 LLM 从近期群聊中提炼出的单条群黑话/群梗候选。
type Candidate struct {
	Term    string `json:"term"`
	Meaning string `json:"meaning"`
}

// Miner 负责按群低频率空闲挖掘群黑话并写入 SQLite（严格按 chat_id 隔离，尊重 WebUI locked=1 锁定条目）。
type Miner struct {
	cfg *config.Config
	llm *llm.Client
	mem *memory.Store

	mu        sync.Mutex
	msgCount  map[string]int
	lastMined map[string]time.Time
	running   map[string]bool
}

func NewMiner(cfg *config.Config, llmClient *llm.Client, memStore *memory.Store) *Miner {
	return &Miner{
		cfg:       cfg,
		llm:       llmClient,
		mem:       memStore,
		msgCount:  map[string]int{},
		lastMined: map[string]time.Time{},
		running:   map[string]bool{},
	}
}

// RecordMessage 记录某群收到真实群友发言，累计到阈值后由调度器低频触发挖掘。
func (m *Miner) RecordMessage(chatID string) {
	if m == nil || chatID == "" || strings.HasPrefix(chatID, "webui_sandbox") {
		return
	}
	m.mu.Lock()
	m.msgCount[chatID]++
	m.mu.Unlock()
}

// Tick 由后台调度器定时调用：挑选满足消息数阈值和冷却时间的活跃群执行一次轻量黑话挖掘。
func (m *Miner) Tick(ctx context.Context, now time.Time) {
	if m == nil || m.cfg == nil || m.llm == nil || m.mem == nil {
		return
	}
	if !m.cfg.Jargon.Enabled || !m.cfg.Jargon.AutoMine {
		return
	}
	minMsgs := m.cfg.Jargon.MineMinMessages
	if minMsgs <= 0 {
		minMsgs = 30
	}
	cooldown := time.Duration(m.cfg.Jargon.MineCooldownHrs) * time.Hour
	if cooldown <= 0 {
		cooldown = 8 * time.Hour
	}

	var due []string
	m.mu.Lock()
	for cid, cnt := range m.msgCount {
		if cnt < minMsgs || m.running[cid] {
			continue
		}
		if last, ok := m.lastMined[cid]; ok && now.Sub(last) < cooldown {
			continue
		}
		if !m.mem.IsGroupActive(cid) {
			continue
		}
		m.running[cid] = true
		m.msgCount[cid] = 0
		m.lastMined[cid] = now
		due = append(due, cid)
		// 每轮调度最多挖 1 个群，保持服务器平滑低负载
		break
	}
	m.mu.Unlock()

	for _, cid := range due {
		func(chatID string) {
			defer func() {
				m.mu.Lock()
				delete(m.running, chatID)
				m.mu.Unlock()
			}()
			n, err := m.MineGroup(ctx, chatID)
			if err != nil {
				log.Printf("[JargonMiner] [%s] 自动挖掘失败: %v", chatID, err)
			} else if n > 0 {
				log.Printf("[JargonMiner] [%s] 自动沉淀/更新 %d 条群黑话", chatID, n)
			}
		}(cid)
	}
}

// MineGroup 对指定群的近期人类对话执行一次轻量黑话提炼并写入 SQLite。
func (m *Miner) MineGroup(ctx context.Context, chatID string) (int, error) {
	if m.llm == nil || m.mem == nil {
		return 0, nil
	}
	hist, err := m.mem.GetHistory(chatID, 60)
	if err != nil || len(hist) < 8 {
		return 0, err
	}
	var lines []string
	for _, h := range hist {
		if h.Role != "user" {
			continue
		}
		for _, ln := range extractCleanHumanLines(h.Content) {
			lines = append(lines, ln)
		}
	}
	if len(lines) < 10 {
		return 0, nil
	}
	if len(lines) > 45 {
		lines = lines[len(lines)-45:]
	}

	existing := map[string]bool{}
	var knownTerms []string
	if list, err := m.mem.ListJargon(chatID, 60); err == nil {
		for _, it := range list {
			existing[strings.ToLower(strings.TrimSpace(it.Content))] = true
			if len(knownTerms) < 25 {
				knownTerms = append(knownTerms, it.Content)
			}
		}
	}

	maxPerRun := m.cfg.Jargon.MineMaxPerRun
	if maxPerRun <= 0 || maxPerRun > 5 {
		maxPerRun = 3
	}
	knownStr := "（暂无）"
	if len(knownTerms) > 0 {
		knownStr = strings.Join(knownTerms, "、")
	}

	sysPrompt := fmt.Sprintf(
		"你是群聊黑话整理员。请从下面这段 QQ 群近期对话中，提炼最多 %d 个真正属于这个群的专属黑话、内部梗、外号简称或特殊缩写。\n"+
			"严格规则：\n"+
			"1. 宁缺毋滥！如果对话只是普通闲聊没有明显群梗，直接输出空数组 []；\n"+
			"2. 禁止提取普通日常词汇（如吃饭、睡觉、早安、哈哈、好的、收到）、纯表情符号、常规网络泛用词或普通人名；\n"+
			"3. 跳过已知词条：%s；\n"+
			"4. 只输出严格 JSON 数组，不要任何多余解释，格式：[{\"term\":\"词条\",\"meaning\":\"简短释义(10-40字)\"}]。",
		maxPerRun, knownStr,
	)

	mineCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := m.llm.Chat(mineCtx, []llm.ChatMessage{
		{Role: "system", Content: sysPrompt},
		{Role: "user", Content: strings.Join(lines, "\n")},
	}, llm.ChatOptions{MaxTokens: 512, Stream: false})
	if err != nil {
		return 0, err
	}

	cands := ParseJargonCandidates(res.Content, maxPerRun)
	saved := 0
	for _, c := range cands {
		if existing[strings.ToLower(c.Term)] {
			continue
		}
		_, skippedLocked, uerr := m.mem.UpsertJargonAuto(chatID, c.Term, c.Meaning, false)
		if uerr == nil && !skippedLocked {
			saved++
		}
	}
	return saved, nil
}

// ParseJargonCandidates 健壮解析 LLM 返回的 JSON 候选数组并过滤过短/过长/明显噪音词条。
func ParseJargonCandidates(raw string, maxItems int) []Candidate {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if m := jsonArrayRe.FindString(raw); m != "" {
		raw = m
	}
	var parsed []Candidate
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil
	}
	if maxItems <= 0 {
		maxItems = 3
	}
	seen := map[string]bool{}
	var out []Candidate
	for _, c := range parsed {
		term := strings.TrimSpace(c.Term)
		meaning := strings.TrimSpace(c.Meaning)
		tr := []rune(term)
		mr := []rune(meaning)
		if len(tr) < 2 || len(tr) > 16 || len(mr) < 4 || len(mr) > 120 {
			continue
		}
		low := strings.ToLower(term)
		if seen[low] {
			continue
		}
		seen[low] = true
		out = append(out, Candidate{Term: term, Meaning: meaning})
		if len(out) >= maxItems {
			break
		}
	}
	return out
}

func extractCleanHumanLines(raw string) []string {
	matches := xmlMsgTagRe.FindAllStringSubmatch(raw, -1)
	if len(matches) > 0 {
		var out []string
		for _, m := range matches {
			speaker := strings.TrimSpace(m[1])
			body := strings.TrimSpace(xmlAnyTagRe.ReplaceAllString(m[2], ""))
			if body == "" {
				continue
			}
			if speaker != "" {
				out = append(out, speaker+": "+body)
			} else {
				out = append(out, body)
			}
		}
		return out
	}
	plain := strings.TrimSpace(xmlAnyTagRe.ReplaceAllString(raw, ""))
	if plain == "" {
		return nil
	}
	return []string{plain}
}
