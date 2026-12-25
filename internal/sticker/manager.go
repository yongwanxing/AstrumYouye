package sticker

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"AstrumYouye/internal/embed"
	"AstrumYouye/internal/memory"
)

// SelectResult 表示一次表情包匹配的详细结果（含跳过原因，便于日志审计）。
type SelectResult struct {
	Path          string
	Emotion       string
	Source        string
	SemScore      float64
	LexScore      float64
	SkipReason    string
	BestCandidate string
}

// 双池表情包管理器（宁缺毋滥版）：
// 1. 主池：SQLite 语义库（聚焦 intent 语义余弦 + 词法实词命中 + 强配文防出戏 + 近6张滑窗防复读）；
//    若模型指定了具体动作/道具意图（如「递耳机」）但库里无贴合表情，宁可不发，绝不胡乱凑数！
// 2. 兜底池：data/sticker_packs/<情绪>/ 本地文件夹（仅在 SQLite 库无图且未指定具体意图时启用）。
type Manager struct {
	store       *memory.Store
	projectRoot string
	packsDir    string
	cooldown    time.Duration
	mu          sync.Mutex
	recentPaths map[string][]string  // chatID -> 最近 6 张发送过的表情路径（1:1 对齐 Python recent_sent_memes）
	lastSentAt  map[string]time.Time // chatID -> 上一次发送表情包时间（用于自然频控）
}

func NewManager(store *memory.Store, projectRoot string) *Manager {
	return &Manager{
		store:       store,
		projectRoot: projectRoot,
		packsDir:    filepath.Join(projectRoot, "data", "sticker_packs"),
		recentPaths: map[string][]string{},
		lastSentAt:  map[string]time.Time{},
	}
}

// SetCooldown 设置同一会话发送表情包的自然冷却时间；冷却期内仅放行高精准命中，防止每句必刷图。
func (m *Manager) SetCooldown(d time.Duration) {
	m.mu.Lock()
	m.cooldown = d
	m.mu.Unlock()
}

// ParseMemeTag 解析 "[MEME:撒娇|求抱抱]" 或 "撒娇|求抱抱" -> (emotion, intent)。
func ParseMemeTag(raw string) (emotion, intent string) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "[MEME:")
	s = strings.TrimSuffix(s, "]")
	s = strings.TrimSpace(s)
	if idx := strings.IndexAny(s, "|｜"); idx >= 0 {
		emotion = strings.TrimSpace(s[:idx])
		intent = strings.TrimSpace(s[idx+1:])
	} else {
		emotion = s
	}
	if emotion == "" {
		emotion = "中性"
	}
	return emotion, intent
}

var compatEmotions = map[string][]string{
	"撒娇": {"贴贴", "卖萌", "害羞", "开心"},
	"害羞": {"傲娇", "撒娇", "贴贴"},
	"傲娇": {"高冷", "嫌弃", "害羞", "吐槽"},
	"高冷": {"无语", "嫌弃", "傲娇"},
	"无语": {"高冷", "无语摆烂", "嫌弃", "摸鱼", "吐槽"},
	"嫌弃": {"高冷", "无语", "吐槽", "傲娇"},
	"吐槽": {"嫌弃", "无语", "抽象", "吃瓜"},
	"摸鱼": {"无语摆烂", "吃瓜", "无语"},
	"委屈": {"撒娇", "贴贴", "害羞"},
	"开心": {"卖萌", "贴贴", "傲娇"},
	"震惊": {"吃瓜", "疑惑", "抽象"},
	"疑惑": {"震惊", "无语"},
	"生气": {"嫌弃", "吐槽", "傲娇"},
}

var quotedCaptionRe = regexp.MustCompile(`[“「《]([^”」》]{1,24})[”」》]`)

var specificCaptionMarkers = []string{
	"配文", "书名写着", "文字写着", "写着", "大喊", "台词", "字幕", "警告对方",
	"下班", "打卡", "牌子", "驳回", "准奏", "打劫", "举着", "手牌", "水煮", "小鱼干", "写代码",
}

// extractCaptionKeywords 提取描述里明确带引号的配文内容，避免整句回复靠“主人/表情/群聊”等泛词误碰瓷特定梗图。
func extractCaptionKeywords(desc string) string {
	matches := quotedCaptionRe.FindAllStringSubmatch(desc, -1)
	if len(matches) == 0 {
		return ""
	}
	var parts []string
	for _, m := range matches {
		if len(m) >= 2 && strings.TrimSpace(m[1]) != "" {
			parts = append(parts, strings.TrimSpace(m[1]))
		}
	}
	return strings.Join(parts, " ")
}

// 具体道具/场景动作词：当模型在 intent 里写了这类明确物件或具体事务动作（如「递耳机」「改稿」「敲代码」），
// 若图库中既无词法命中又无极高语义匹配，宁缺毋滥跳过发图，防止随便凑图导致上下文出戏；
// 而像「轻晃尾巴」「偷看主人」「捂脸」「心疼安慰」「叉腰」这类纯神态/情绪修饰，则允许正常匹配同情绪无配文通用图。
var concretePropOrActionMarkers = []string{
	"耳机", "递出", "递给", "递来", "递上", "递茶", "递水", "递纸", "递话筒", "递麦",
	"改稿", "写稿", "写代码", "敲代码", "编程", "干活", "打工", "加班", "上班", "下班", "打卡",
	"端茶", "倒水", "泡茶", "喝茶", "喝咖啡", "喝奶茶", "喝酒", "干杯", "吃饭", "做饭", "端碗", "喂饭",
	"手机", "电脑", "键盘", "鼠标", "吉他", "钢琴", "相机", "拍照", "录像", "话筒", "唱歌", "听歌",
	"画画", "画图", "写字", "看书", "读书", "作业", "考试", "开车", "出门", "逛街", "打游戏", "开黑",
	"送花", "举牌", "打劫", "掏枪", "拿刀", "递烟", "点烟", "点歌", "搬砖",
}

func hasSpecificCaption(desc string) bool {
	for _, m := range specificCaptionMarkers {
		if strings.Contains(desc, m) {
			return true
		}
	}
	return false
}

// isConcretePropIntent 判断意图是否明确包含图库里通常没有的冷门道具或具体事务动作。
func isConcretePropIntent(intent string) bool {
	s := strings.TrimSpace(intent)
	if s == "" {
		return false
	}
	for _, kw := range concretePropOrActionMarkers {
		if strings.Contains(s, kw) {
			return true
		}
	}
	return false
}

// extractIntentBigrams 提取意图的中文 2-gram 词片，用于衡量画面描述是否真正包含该意图要素。
func extractIntentBigrams(intent string) []string {
	var runes []rune
	for _, r := range strings.TrimSpace(intent) {
		if unicode.Is(unicode.Han, r) {
			runes = append(runes, r)
		}
	}
	if len(runes) < 2 {
		if len(runes) == 1 {
			return []string{string(runes)}
		}
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for i := 0; i < len(runes)-1; i++ {
		bg := string(runes[i : i+2])
		if !seen[bg] {
			seen[bg] = true
			out = append(out, bg)
		}
	}
	return out
}

func intentLexicalMatch(intent, blob string) (hitRatio float64, exact bool) {
	in := strings.TrimSpace(intent)
	if in == "" || strings.TrimSpace(blob) == "" {
		return 0, false
	}
	if strings.Contains(blob, in) {
		return 1.0, true
	}
	grams := extractIntentBigrams(in)
	if len(grams) == 0 {
		return 0, false
	}
	hits := 0
	for _, g := range grams {
		if strings.Contains(blob, g) {
			hits++
		}
	}
	return float64(hits) / float64(len(grams)), false
}

func emotionAffinity(cand, target string) float64 {
	c := strings.TrimSpace(cand)
	t := strings.TrimSpace(target)
	if c == "" || t == "" {
		return 0
	}
	if c == t || strings.Contains(c, t) || strings.Contains(t, c) {
		return 1.0
	}
	for _, near := range compatEmotions[t] {
		if c == near || strings.Contains(c, near) {
			return 0.55
		}
	}
	return 0
}

func (m *Manager) resolvePath(stored string) string {
	p := strings.TrimSpace(stored)
	if p == "" {
		return ""
	}
	slash := strings.ReplaceAll(p, "\\", "/")
	for _, anchor := range []string{"data/", "output/", "assets/"} {
		if idx := strings.Index(slash, anchor); idx >= 0 {
			cand := filepath.Join(m.projectRoot, filepath.FromSlash(slash[idx:]))
			if _, err := os.Stat(cand); err == nil {
				return cand
			}
		}
	}
	rel := strings.TrimPrefix(slash, "./")
	cand := filepath.Join(m.projectRoot, filepath.FromSlash(rel))
	if _, err := os.Stat(cand); err == nil {
		return cand
	}
	native := filepath.FromSlash(slash)
	if filepath.IsAbs(native) {
		if _, err := os.Stat(native); err == nil {
			return native
		}
	}
	return ""
}

func (m *Manager) recordRecent(chatID, path string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	arr := append(m.recentPaths[chatID], path)
	if len(arr) > 6 {
		arr = arr[len(arr)-6:]
	}
	m.recentPaths[chatID] = arr
	m.lastSentAt[chatID] = time.Now()
}

func (m *Manager) inCooldown(chatID string) (bool, time.Duration) {
	m.mu.Lock()
	cd := m.cooldown
	last := m.lastSentAt[chatID]
	m.mu.Unlock()
	if cd <= 0 || last.IsZero() {
		return false, 0
	}
	elapsed := time.Since(last)
	if elapsed < cd {
		return true, cd - elapsed
	}
	return false, 0
}

func (m *Manager) recentSet(chatID string) (map[string]int, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	arr := m.recentPaths[chatID]
	out := make(map[string]int, len(arr))
	last := ""
	for i, p := range arr {
		out[p] = len(arr) - i // 1 表示刚发过的那张，越大越旧
		last = p
	}
	return out, last
}

// Select 根据 rawTag（如 "撒娇|求抱抱"）与整句回复挑选最佳本地表情包绝对路径；不贴合时返回空字符串。
func (m *Manager) Select(chatID, rawTag, fullText string) string {
	return m.SelectDetailed(chatID, rawTag, fullText).Path
}

// SelectWithMeta 返回 (绝对路径, 命中库情绪, 来源池)，兼容既有调用方。
func (m *Manager) SelectWithMeta(chatID, rawTag, fullText string) (string, string, string) {
	r := m.SelectDetailed(chatID, rawTag, fullText)
	return r.Path, r.Emotion, r.Source
}

// SelectDetailed 返回完整的表情包挑选或宁缺毋滥跳过结论。
func (m *Manager) SelectDetailed(chatID, rawTag, fullText string) SelectResult {
	emotion, intent := ParseMemeTag(rawTag)
	recent, prev := m.recentSet(chatID)
	cooling, remain := m.inCooldown(chatID)

	res, managedCount := m.selectFromSQLite(emotion, intent, fullText, recent)
	if res.Path != "" {
		// 冷却期内统一自然跳过（防止连续两轮回复连珠炮式刷图，像真人一样留白）
		if cooling {
			return SelectResult{
				SkipReason:    fmt.Sprintf("表情包自然冷却中(剩%.0fs, sem=%.2f)", remain.Seconds(), res.SemScore),
				SemScore:      res.SemScore,
				LexScore:      res.LexScore,
				BestCandidate: filepath.Base(res.Path),
			}
		}
		m.recordRecent(chatID, res.Path)
		return res
	}
	// 当 SQLite 已有图且带具体意图却被宁缺毋滥门限拒发时，绝对不再去 local_packs 盲抽凑数！
	if managedCount > 0 && intent != "" {
		return res
	}
	if cooling {
		return SelectResult{SkipReason: fmt.Sprintf("表情包自然冷却中(剩%.0fs)", remain.Seconds())}
	}
	if path := m.selectFromLocalPacks(emotion, prev); path != "" {
		m.recordRecent(chatID, path)
		return SelectResult{Path: path, Emotion: emotion, Source: "local_pack"}
	}
	return res
}

func (m *Manager) selectFromSQLite(emotion, intent, fullText string, recent map[string]int) (SelectResult, int) {
	if m.store == nil {
		return SelectResult{SkipReason: "no_store"}, 0
	}
	all, err := m.store.ListStickers("all", 500)
	if err != nil || len(all) == 0 {
		return SelectResult{SkipReason: "empty_library"}, 0
	}

	var qCoreVec, qFullVec []float32
	isDenseBERT := false
	if emb := m.store.Embedder(); emb != nil {
		isDenseBERT = emb.Dim() >= 384
		coreText := strings.TrimSpace(emotion + " " + intent)
		if coreText != "" {
			qCoreVec, _ = emb.Embed(coreText)
		}
		fullQ := strings.TrimSpace(emotion + " " + intent + " " + fullText)
		if fullQ != "" {
			qFullVec, _ = emb.Embed(fullQ)
		}
	}

	specificIntent := isConcretePropIntent(intent)

	type scored struct {
		rec          memory.StickerRecord
		path         string
		aff          float64
		semCore      float64
		semBlend     float64
		lexHit       float64
		exactLex     bool
		hasCap       bool
		unrelatedCap bool
		base         float64
		rankScore    float64
	}

	var cands []scored
	for _, st := range all {
		realPath := m.resolvePath(st.Path)
		if realPath == "" {
			continue
		}
		aff := emotionAffinity(st.Emotion, emotion)
		var semCore, semFull float64
		if len(qCoreVec) > 0 && len(st.Embedding) == len(qCoreVec) {
			semCore = float64(embed.Cosine(qCoreVec, st.Embedding))
		}
		if len(qFullVec) > 0 && len(st.Embedding) == len(qFullVec) {
			semFull = float64(embed.Cosine(qFullVec, st.Embedding))
		}
		semBlend := semFull
		if intent != "" && len(qCoreVec) > 0 {
			semBlend = semCore*0.80 + semFull*0.20
		} else if len(qFullVec) == 0 {
			semBlend = semCore
		}

		blob := st.Description + " " + strings.Join(st.Tags, " ") + " " + strings.Join(st.Scenarios, " ")
		lexHit, exactLex := intentLexicalMatch(intent, blob)

		// 1. 跨不兼容情绪必须语义极高（>=0.74）或精确词法命中才允许考虑
		if aff == 0 && semBlend < 0.74 && !exactLex {
			continue
		}
		// 2. 强限定配文/特定梗图（如“驳回”“准奏”“写代码”“小鱼干”“水煮黑背鲈”）必须由意图或配文关键词明确触发，
		//    禁止靠整句里泛词（如“主人/群聊/你们”）误碰瓷整段描述而放行出戏。
		hasCap := hasSpecificCaption(st.Description)
		unrelatedCap := false
		captionPenalty := 0.0
		if hasCap && lexHit < 0.25 && !exactLex {
			capMatched := false
			if capText := extractCaptionKeywords(st.Description); capText != "" {
				// 仅当回复正文真正提到配文里的具体梗词（2-gram 命中），才视为与该配文图有关
				capLex, capExact := intentLexicalMatch(capText, fullText)
				if capExact || capLex >= 0.20 {
					capMatched = true
				}
			}
			if !capMatched {
				unrelatedCap = true
				captionPenalty = 0.35
			}
		}

		intentBonus := 0.0
		if exactLex {
			intentBonus = 0.30
		} else if lexHit > 0 {
			intentBonus = 0.22 * lexHit
		}

		heatPenalty := st.Heat * 0.015
		repeatPenalty := 0.0
		if recency, seen := recent[realPath]; seen {
			repeatPenalty = 0.38 / float64(recency)
		}

		// 提升语义权重（0.55），压低纯情绪字面权重（0.45），避免仅靠“同情绪标签”无脑碾压过线
		base := aff*0.45 + semBlend*0.55 + intentBonus - captionPenalty
		rankScore := base - heatPenalty - repeatPenalty
		cands = append(cands, scored{
			rec: st, path: realPath, aff: aff,
			semCore: semCore, semBlend: semBlend,
			lexHit: lexHit, exactLex: exactLex, hasCap: hasCap, unrelatedCap: unrelatedCap,
			base: base, rankScore: rankScore,
		})
	}
	if len(cands) == 0 {
		return SelectResult{SkipReason: "no_compatible_emotion"}, len(all)
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].rankScore > cands[j].rankScore })

	// 优先顺延跳过含无关限定配文的候选图，绝不因第 1 名恰好撞上带字梗图（如“干嘛”“罢工”）
	// 就把同情绪/近亲情绪里的干净表情包一棍子打死导致整轮不发图。
	cleanCands := make([]scored, 0, len(cands))
	for _, c := range cands {
		if !c.unrelatedCap {
			cleanCands = append(cleanCands, c)
		}
	}
	if len(cleanCands) == 0 {
		best := cands[0]
		return SelectResult{
			SkipReason:    fmt.Sprintf("最佳候选含无关限定配文(sem=%.2f)", best.semCore),
			SemScore:      best.semCore,
			BestCandidate: filepath.Base(best.path),
		}, len(all)
	}

	passesGate := func(c scored) (bool, string) {
		if c.base < 0.35 {
			return false, fmt.Sprintf("综合分过低(base=%.2f)", c.base)
		}
		if specificIntent {
			if isDenseBERT {
				okByLex := c.lexHit >= 0.25 && c.semCore >= 0.56 && c.aff >= 0.55 && !c.hasCap
				okByExact := c.exactLex && c.semCore >= 0.50
				okByHighSem := c.aff >= 1.0 && c.semCore >= 0.72 && !c.hasCap
				if !(okByLex || okByExact || okByHighSem) {
					return false, fmt.Sprintf("具体道具/动作「%s」库内无匹配画面(sem=%.2f lex=%.2f)", intent, c.semCore, c.lexHit)
				}
			} else if c.lexHit == 0 && c.semCore < 0.45 {
				return false, fmt.Sprintf("具体道具/动作「%s」未命中词法且语义偏低(sem=%.2f)", intent, c.semCore)
			}
		} else if intent != "" && isDenseBERT {
			minSem := 0.56
			if c.aff < 1.0 {
				minSem = 0.64
			}
			if c.lexHit == 0 && c.semCore < minSem {
				return false, fmt.Sprintf("语义贴合度偏低(sem=%.2f < %.2f)", c.semCore, minSem)
			}
		}
		return true, ""
	}

	var passed []scored
	firstSkipReason := ""
	for _, c := range cleanCands {
		if ok, reason := passesGate(c); ok {
			passed = append(passed, c)
		} else if firstSkipReason == "" {
			firstSkipReason = reason
		}
	}
	if len(passed) == 0 {
		best := cleanCands[0]
		return SelectResult{
			SkipReason:    firstSkipReason,
			SemScore:      best.semCore,
			LexScore:      best.lexHit,
			BestCandidate: filepath.Base(best.path),
		}, len(all)
	}

	best := passed[0]
	// Top-3 仅在分差极近且均过线的干净图中微随机防审美疲劳
	var eligible []scored
	for i := 0; i < len(passed) && i < 3; i++ {
		if best.rankScore-passed[i].rankScore < 0.08 && passed[i].aff >= best.aff && (!specificIntent || passed[i].lexHit >= best.lexHit) {
			eligible = append(eligible, passed[i])
		}
	}
	pick := best
	if len(eligible) > 1 {
		pick = eligible[rand.Intn(len(eligible))]
	}
	m.store.BumpStickerHeat(pick.rec.ID, 1.0, 20.0)
	return SelectResult{
		Path:     pick.path,
		Emotion:  pick.rec.Emotion,
		Source:   "sqlite",
		SemScore: pick.semCore,
		LexScore: pick.lexHit,
	}, len(all)
}

var imgExts = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true}

func (m *Manager) indexedEmotionsByBase() map[string]string {
	out := map[string]string{}
	if m.store == nil {
		return out
	}
	if all, err := m.store.ListStickers("all", 500); err == nil {
		for _, st := range all {
			base := filepath.Base(strings.ReplaceAll(st.Path, "\\", "/"))
			if base != "" && st.Emotion != "" {
				out[base] = st.Emotion
			}
		}
	}
	return out
}

func (m *Manager) selectFromLocalPacks(emotion, prevPath string) string {
	indexed := m.indexedEmotionsByBase()
	dirsToTry := append([]string{emotion}, compatEmotions[emotion]...)
	for _, sub := range dirsToTry {
		dir := filepath.Join(m.packsDir, sub)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		var files []string
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			ext := strings.ToLower(filepath.Ext(ent.Name()))
			if !imgExts[ext] {
				continue
			}
			if dbEmo, ok := indexed[ent.Name()]; ok && emotionAffinity(dbEmo, emotion) == 0 {
				continue
			}
			files = append(files, filepath.Join(dir, ent.Name()))
		}
		if len(files) == 0 {
			continue
		}
		if len(files) == 1 {
			return files[0]
		}
		var nonPrev []string
		for _, f := range files {
			if f != prevPath {
				nonPrev = append(nonPrev, f)
			}
		}
		if len(nonPrev) > 0 {
			return nonPrev[rand.Intn(len(nonPrev))]
		}
		return files[rand.Intn(len(files))]
	}
	return ""
}
