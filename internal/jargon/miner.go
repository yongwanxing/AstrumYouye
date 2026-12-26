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

// InferenceResult 表示 LLM 对「积累中」候选词条的自动定性与释义推断结果。
type InferenceResult struct {
	ID       int64  `json:"id"`
	IsJargon bool   `json:"is_jargon"`
	Meaning  string `json:"meaning"`
}

// Miner 负责按群低频率空闲挖掘群黑话 + 自动推断已达首阈值的「积累中」词条（严格按 chat_id 隔离，尊重 WebUI locked=1 锁定条目）。
type Miner struct {
	cfg *config.Config
	llm *llm.Client
	mem *memory.Store

	mu             sync.Mutex
	msgCount       map[string]int
	lastMined      map[string]time.Time
	running        map[string]bool
	lastInferCheck time.Time
	inferRunning   bool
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

// Tick 由后台调度器定时调用：
// 1. 优先扫描 SQLite 里达到首阈值（默认 4 轮）但仍处于「积累中」的待推断词条，自动完成推断；
// 2. 挑选满足消息数阈值和冷却时间的活跃群执行一次轻量新黑话挖掘。
func (m *Miner) Tick(ctx context.Context, now time.Time) {
	if m == nil || m.cfg == nil || m.llm == nil || m.mem == nil {
		return
	}
	jCfg := m.cfg.GetJargonConfig()
	if !jCfg.Enabled {
		return
	}

	// 1. 扫描并自动推断达标「积累中」词条（每 2 分钟最多一批 5 条，启动后即可自动清积压）
	runInfer := false
	m.mu.Lock()
	if !m.inferRunning && (m.lastInferCheck.IsZero() || now.Sub(m.lastInferCheck) >= 2*time.Minute) {
		m.inferRunning = true
		m.lastInferCheck = now
		runInfer = true
	}
	m.mu.Unlock()
	if runInfer {
		func() {
			defer func() {
				m.mu.Lock()
				m.inferRunning = false
				m.mu.Unlock()
			}()
			n, err := m.InferPending(ctx, 5)
			if err != nil {
				log.Printf("[JargonMiner] 自动推断待定黑话失败: %v", err)
			} else if n > 0 {
				log.Printf("[JargonMiner] 已自动完成 %d 条达标候选黑话的推断", n)
			}
		}()
	}

	if !jCfg.AutoMine {
		return
	}
	minMsgs := jCfg.MineMinMessages
	if minMsgs <= 0 {
		minMsgs = 30
	}
	cooldown := time.Duration(jCfg.MineCooldownHrs) * time.Hour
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
			// 只跳过已定性（明确非黑话或已有释义）的词条；仍处于「积累中」无释义的允许被补全
			if (it.IsJargon != nil && !*it.IsJargon) || strings.TrimSpace(it.Meaning) != "" {
				existing[strings.ToLower(strings.TrimSpace(it.Content))] = true
			}
			if strings.TrimSpace(it.Meaning) != "" && len(knownTerms) < 25 {
				knownTerms = append(knownTerms, it.Content)
			}
		}
	}

	maxPerRun := m.cfg.GetJargonConfig().MineMaxPerRun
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
	}, llm.ChatOptions{MaxTokens: 512, Stream: false, Background: true})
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

func (m *Miner) firstThreshold() int {
	if m.cfg != nil {
		th := m.cfg.GetJargonConfig().InferThresholds
		if len(th) > 0 && th[0] > 0 {
			return th[0]
		}
	}
	return 4
}

// InferPending 自动扫描 SQLite 中已达到首阈值但仍处于「积累中」的词条，
// 联合四源真实证据（evidence_json 对话切片 + 全量群聊检索 + 本群日记 + 本群群友画像/名单）调用 LLM 精准推断，严禁照抄百度百科泛化瞎编。
func (m *Miner) InferPending(ctx context.Context, batchSize int) (int, error) {
	if m.llm == nil || m.mem == nil {
		return 0, nil
	}
	if batchSize <= 0 {
		batchSize = 5
	}
	pending, err := m.mem.ListPendingJargon(m.firstThreshold(), batchSize)
	if err != nil || len(pending) == 0 {
		return 0, err
	}

	// 按群缓存本群群友名单（画像主名 + 外号 + 配置活跃成员），帮助模型精准识别拼音缩写/群友外号（如 lq大人 -> 临雀）
	rosterCache := map[string]string{}
	buildRoster := func(chatID string) string {
		if s, ok := rosterCache[chatID]; ok {
			return s
		}
		var members []string
		seen := map[string]bool{}
		if profs, perr := m.mem.ListProfiles("group:"+chatID, 45); perr == nil {
			for _, p := range profs {
				nm := strings.TrimSpace(p.PrimaryName)
				if nm == "" {
					continue
				}
				entry := nm
				if len(p.Aliases) > 0 {
					entry += "(外号:" + strings.Join(p.Aliases, "/") + ")"
				}
				if !seen[entry] {
					seen[entry] = true
					members = append(members, entry)
				}
			}
		}
		if m.cfg != nil {
			if gm, ok := m.cfg.GetTargetConfig().GroupMembers[chatID]; ok {
				for _, u := range append(append([]string{}, gm.Users...), gm.Bots...) {
					u = strings.TrimSpace(u)
					if u != "" && !seen[u] {
						seen[u] = true
						members = append(members, u)
					}
				}
			}
		}
		res := "（暂无群友名单）"
		if len(members) > 0 {
			if len(members) > 35 {
				members = members[:35]
			}
			res = strings.Join(members, "、")
		}
		rosterCache[chatID] = res
		return res
	}

	var itemBlocks []string
	validIDs := map[int64]memory.JargonRecord{}
	for _, r := range pending {
		validIDs[r.ID] = r
		var evParts []string
		// 证据 1：沉淀的真实前后对话切片 evidence_json
		for i, ev := range r.Evidence {
			if i >= 6 {
				break
			}
			ev = strings.TrimSpace(ev)
			if ev != "" {
				evParts = append(evParts, fmt.Sprintf("[对话片段%d]\n%s", i+1, truncateSnippet(ev, 260)))
			}
		}
		// 证据 2：本群全量 chat_history 关键词命中
		if len(evParts) < 5 {
			for _, raw := range m.mem.SearchGroupChatExamples(r.ChatID, r.Content, 4) {
				lines := extractCleanHumanLines(raw)
				if len(lines) > 0 {
					evParts = append(evParts, "[群聊记录] "+truncateSnippet(strings.Join(lines, " | "), 220))
				}
			}
		}
		// 证据 3：本群长期日记命中
		for _, d := range m.mem.SearchGroupDiaryExamples(r.ChatID, r.Content, 3) {
			evParts = append(evParts, "[本群日记] "+truncateSnippet(d, 200))
		}

		evText := "（本群暂无直接对话证据）"
		if len(evParts) > 0 {
			evText = strings.Join(evParts, "\n")
		}
		block := fmt.Sprintf(
			"=== 候选 id=%d | 群=%s | 词条=「%s」 | 出现轮次=%d ===\n本群已知群友与Bot名单：%s\n本群真实上下文证据：\n%s",
			r.ID, r.ChatID, r.Content, r.Count, buildRoster(r.ChatID), evText,
		)
		itemBlocks = append(itemBlocks, block)
	}

	sysPrompt := "你是 QQ 群内部黑话与群梗分析员。请严格依据下面给出的【本群群友名单】和【本群真实上下文证据】，判断每个候选词条是否是「这个群特有的黑话/人物外号/内部简称/群梗」：\n" +
		"铁律（务必遵守）：\n" +
		"1. 【严禁背百度百科或写泛化词典释义！】绝不要写「源自东北方言的网络梗…」「对昵称缩写为xx的群友的尊称」这种空洞废话！\n" +
		"2. 【必须落地到本群真实人物与语境】：如果词条是某位群友的拼音首字母缩写（例如结合群友名单「临雀」推出 lq大人=对群友临雀/月白开发者的尊称）或对话里明确指代某位群友的外号/戏称，必须在 meaning 里直接写明具体指代哪位群友及本群用法；\n" +
		"3. 【宁缺毋滥】：如果该词只是普通日常词、全网通用感叹词/泛用词（如「水群」「wdf」「大佬」「哈哈」），或者现有证据完全看不出本群专属含义，必须诚实设 is_jargon=false 且 meaning 留空，绝不瞎编；\n" +
		"4. 必须覆盖每个 id，只输出严格 JSON 数组，不要多余解释，格式：[{\"id\":1,\"is_jargon\":true,\"meaning\":\"本群具体释义(10-55字)\"}]。"

	inferCtx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	res, err := m.llm.Chat(inferCtx, []llm.ChatMessage{
		{Role: "system", Content: sysPrompt},
		{Role: "user", Content: strings.Join(itemBlocks, "\n\n")},
	}, llm.ChatOptions{MaxTokens: 800, Stream: false, Background: true})
	if err != nil {
		return 0, err
	}

	results := ParseInferenceResults(res.Content)
	updated := 0
	for _, ir := range results {
		rec, ok := validIDs[ir.ID]
		if !ok {
			continue
		}
		meaning := strings.TrimSpace(ir.Meaning)
		isJ := ir.IsJargon && len([]rune(meaning)) >= 2
		if err := m.mem.SetJargonInference(rec.ID, isJ, meaning); err == nil {
			updated++
			if isJ {
				log.Printf("[JargonMiner] [%s] 证据推断完成「%s」(轮次 %d) -> 黑话：%s", rec.ChatID, rec.Content, rec.Count, meaning)
			} else {
				log.Printf("[JargonMiner] [%s] 证据推断完成「%s」(轮次 %d) -> 判定为非本群专属黑话", rec.ChatID, rec.Content, rec.Count)
			}
		}
	}
	return updated, nil
}

func truncateSnippet(s string, maxR int) string {
	s = strings.TrimSpace(s)
	rs := []rune(s)
	if len(rs) <= maxR {
		return s
	}
	return string(rs[:maxR]) + "…"
}

// ParseInferenceResults 健壮解析 LLM 返回的待推断词条批量判定结果。
func ParseInferenceResults(raw string) []InferenceResult {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if m := jsonArrayRe.FindString(raw); m != "" {
		raw = m
	}
	var parsed []InferenceResult
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil
	}
	return parsed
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
