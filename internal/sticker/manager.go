package sticker

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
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
	mu          sync.Mutex
	recentPaths map[string][]string // chatID -> 最近 6 张发送过的表情路径（1:1 对齐 Python recent_sent_memes）
}

func NewManager(store *memory.Store, projectRoot string) *Manager {
	return &Manager{
		store:       store,
		projectRoot: projectRoot,
		packsDir:    filepath.Join(projectRoot, "data", "sticker_packs"),
		recentPaths: map[string][]string{},
	}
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
	"害羞": {"撒娇", "傲娇", "贴贴"},
	"傲娇": {"害羞", "嫌弃", "吐槽"},
	"无语": {"无语摆烂", "嫌弃", "摸鱼", "吐槽"},
	"嫌弃": {"无语", "吐槽", "高冷"},
	"吐槽": {"无语", "抽象", "嫌弃", "吃瓜"},
	"摸鱼": {"无语摆烂", "吃瓜", "无语"},
	"委屈": {"撒娇", "贴贴", "害羞"},
	"开心": {"卖萌", "贴贴", "撒娇"},
	"震惊": {"吃瓜", "疑惑", "抽象"},
	"疑惑": {"震惊", "无语"},
	"生气": {"嫌弃", "吐槽", "傲娇"},
}

var specificCaptionMarkers = []string{
	"配文", "书名写着", "文字写着", "写着", "大喊", "台词", "字幕", "警告对方",
	"下班", "打卡", "牌子", "驳回", "准奏", "打劫", "举着", "手牌",
}

// 通用纯情绪/常见表情神态词：当 intent 仅表达这些通用神态时允许较平滑地匹配同情绪无配文通用图；
// 若 intent 含有这些词之外的冷门道具或具体场景动作（如“递耳机”“改稿”“端茶”），则触发严格意图校验。
var genericMoodKeywords = []string{
	"开心", "高兴", "微笑", "笑", "偷笑", "得意", "骄傲", "自豪", "赞", "夸",
	"撒娇", "贴贴", "卖萌", "蹭蹭", "抱抱", "求抱抱", "求夸", "表扬", "比心", "乖巧",
	"害羞", "脸红", "捂脸", "低头", "扭头", "不好意思", "羞", "慌",
	"傲娇", "叉腰", "哼", "撅嘴", "撇嘴", "别扭", "嘴硬", "鼓腮", "腮帮",
	"委屈", "泪目", "想哭", "难过", "可怜", "拽衣角", "小声", "哭",
	"无语", "无奈", "叹气", "发呆", "面无表情", "斜视", "翻白眼", "摆烂", "盯", "嫌弃",
	"吐槽", "嘲讽", "调侃", "阴阳", "看戏", "吃瓜", "乐", "抽象",
	"震惊", "惊讶", "懵", "疑惑", "问号", "困惑", "呆",
	"生气", "愤怒", "炸毛", "凶", "挥手", "高冷", "冷淡", "摸鱼", "困",
}

func hasSpecificCaption(desc string) bool {
	for _, m := range specificCaptionMarkers {
		if strings.Contains(desc, m) {
			return true
		}
	}
	return false
}

func isGenericMoodIntent(intent string) bool {
	s := strings.TrimSpace(intent)
	if s == "" {
		return true
	}
	rem := s
	for _, kw := range genericMoodKeywords {
		rem = strings.ReplaceAll(rem, kw, "")
	}
	// 去除常见修饰副词与助词后，若还剩 >=2 个实字，说明含具体场景/道具动作（如“递出耳机”“准备改稿”）
	for _, filler := range []string{"轻轻", "微微", "小声", "有点", "一脸", "准备", "正在", "看着", "着", "的", "地", "得", "了", "一下", "一下下"} {
		rem = strings.ReplaceAll(rem, filler, "")
	}
	remainRunes := 0
	for _, r := range rem {
		if unicode.Is(unicode.Han, r) || unicode.IsLetter(r) {
			remainRunes++
		}
	}
	return remainRunes <= 1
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

	res, managedCount := m.selectFromSQLite(emotion, intent, fullText, recent)
	if res.Path != "" {
		m.recordRecent(chatID, res.Path)
		return res
	}
	// 当 SQLite 已有图且带具体意图却被宁缺毋滥门限拒发时，绝对不再去 local_packs 盲抽凑数！
	if managedCount > 0 && intent != "" {
		return res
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

	specificIntent := intent != "" && !isGenericMoodIntent(intent)

	type scored struct {
		rec       memory.StickerRecord
		path      string
		aff       float64
		semCore   float64
		semBlend  float64
		lexHit    float64
		exactLex  bool
		hasCap    bool
		base      float64
		rankScore float64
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
		// 2. 强限定配文/特定手牌图（如“驳回”“准奏”“宣布下班”）若与当前意图/语境无词法关联，降重权防出戏
		hasCap := hasSpecificCaption(st.Description)
		captionPenalty := 0.0
		if hasCap && lexHit == 0 {
			// 再看整句回复是否提到了描述里的核心词
			fullLex, _ := intentLexicalMatch(fullText, blob)
			if fullLex == 0 {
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
			lexHit: lexHit, exactLex: exactLex, hasCap: hasCap,
			base: base, rankScore: rankScore,
		})
	}
	if len(cands) == 0 {
		return SelectResult{SkipReason: "no_compatible_emotion"}, len(all)
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].rankScore > cands[j].rankScore })

	best := cands[0]
	bestName := filepath.Base(best.path)

	// === 宁缺毋滥严格意图门限 ===
	// A) 具体场景/道具意图（如「递出耳机」「准备改稿」「轻晃尾巴干活」）：
	//    库里必须真的有对应画面词命中，或语义非常贴合，绝不随便拿一张同情绪无关图硬凑！
	if specificIntent {
		if isDenseBERT {
			// BGE-small-zh-v1.5 语义刻度：
			// - 有词法命中（>=1个实词2-gram重合）：要求 semCore >= 0.56 且情绪兼容
			// - 完全无词法命中：必须同情绪且语义极高（>= 0.72），否则宁缺毋滥放弃发图
			okByLex := best.lexHit >= 0.25 && best.semCore >= 0.56 && best.aff >= 0.55 && !best.hasCap
			okByExact := best.exactLex && best.semCore >= 0.50
			okByHighSem := best.aff >= 1.0 && best.semCore >= 0.72 && !best.hasCap
			if !(okByLex || okByExact || okByHighSem) {
				return SelectResult{
					SkipReason:    fmt.Sprintf("具体意图「%s」库内无匹配画面(sem=%.2f lex=%.2f)", intent, best.semCore, best.lexHit),
					SemScore:      best.semCore,
					LexScore:      best.lexHit,
					BestCandidate: bestName,
				}, len(all)
			}
		} else {
			// N-gram 兜底模式（主要供无模型环境与单测）：具体意图必须至少词法命中或高 N-gram 相似度
			if best.lexHit == 0 && best.semCore < 0.45 {
				return SelectResult{
					SkipReason:    fmt.Sprintf("具体意图「%s」未命中词法且语义偏低(sem=%.2f)", intent, best.semCore),
					SemScore:      best.semCore,
					LexScore:      best.lexHit,
					BestCandidate: bestName,
				}, len(all)
			}
		}
	} else if intent != "" {
		// B) 通用纯情绪神态意图（如「害羞捂脸」「傲娇叉腰」「无语盯」）：
		//    要求情绪准确且语义合理，同时过滤强限定配文图
		if isDenseBERT {
			if best.hasCap && best.lexHit == 0 {
				return SelectResult{
					SkipReason:    fmt.Sprintf("最佳候选含无关限定配文(sem=%.2f)", best.semCore),
					SemScore:      best.semCore,
					BestCandidate: bestName,
				}, len(all)
			}
			minSem := 0.52
			if best.aff < 1.0 {
				minSem = 0.62 // 跨近义情绪（如 傲娇->害羞）门槛更高
			}
			if best.lexHit == 0 && best.semCore < minSem {
				return SelectResult{
					SkipReason:    fmt.Sprintf("语义贴合度不足(sem=%.2f < %.2f)", best.semCore, minSem),
					SemScore:      best.semCore,
					BestCandidate: bestName,
				}, len(all)
			}
		}
	}

	if best.base < 0.35 {
		return SelectResult{
			SkipReason:    fmt.Sprintf("综合分过低(base=%.2f)", best.base),
			SemScore:      best.semCore,
			BestCandidate: bestName,
		}, len(all)
	}

	// Top-3 仅在分差极近且均过线时微随机防审美疲劳
	var eligible []scored
	for i := 0; i < len(cands) && i < 3; i++ {
		if best.rankScore-cands[i].rankScore < 0.08 && cands[i].aff >= best.aff && (!specificIntent || cands[i].lexHit >= best.lexHit) {
			eligible = append(eligible, cands[i])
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
