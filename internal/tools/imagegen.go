package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	maxReferenceImages     = 4
	maxReferenceImageBytes = 5 * 1024 * 1024
)

var (
	personaKeywords = []string{
		"幽夜", "魅魔", "你自己", "你本人", "你的样子", "你的自设", "你的人设",
		"你的立绘", "你的形象", "画你", "画的是你", "幽夜自设", "幽夜人设",
	}
	personaComboTraits = []string{"恶魔角", "蝙蝠翅膀", "哥特女仆", "恶魔尾巴", "双马尾", "红瞳"}
	otherGenderHints   = []string{"男性角色", "男角色", "男性", "男生", "帅哥", "美少年", "男人"}
	conflictReplaces   = [][2]string{
		{"白发", "黑发"}, {"银发", "黑发"}, {"白毛", "黑发"}, {"金发", "黑发"},
		{"蓝紫色眼睛", "红色眼睛"}, {"蓝紫色眼眸", "红色眼眸"},
		{"蓝瞳", "红瞳"}, {"蓝眼", "红眼"},
		{"紫色眼睛", "红色眼睛"}, {"紫瞳", "红瞳"}, {"紫眼", "红眼"},
	}
	personaStyleAnchor = "（角色形象严格参考附图：黑色长发双马尾、红色发带、红瞳、黑色小恶魔角、蝙蝠翅膀、黑色哥特女仆裙、红色十字架装饰、恶魔尾巴；发色与瞳色以附图为准，不得改动。）"
	referenceHintRe    = regexp.MustCompile(`参考图|仿照|参照|照着|这张图|原图|图中|换成你|换成我|动作神态|套用|同款|改图|同样(的)?(风格|画风)|(风格|画风)一致|保持(这个|该|原)(风格|画风)|按(这个|该|原)(风格|画风)|(这个|原图)的(风格|画风|构图)`)
	imgTagRe           = regexp.MustCompile(`\[img:(\d{1,3})\]`)
)

// ImageIndexEntry 记录单张索引图片的元信息，便于模型回看与复用。
type ImageIndexEntry struct {
	Tag       string
	Path      string
	Source    string
	CreatedAt time.Time
}

// ImageIndexStore 管理每个会话的近期图片索引 [img:001] -> 本地绝对路径，供画图/发说说/发文件复用。
type ImageIndexStore struct {
	dir     string
	mu      sync.RWMutex
	seq     map[string]int
	idx     map[string]map[string]string   // chatID -> "001" -> absPath
	rec     map[string][]string            // chatID -> recent absPaths
	entries map[string][]ImageIndexEntry   // chatID -> recent indexed entries
	savedN  int
}

func NewImageIndexStore(projectRoot string) *ImageIndexStore {
	dir := filepath.Join(projectRoot, "data", "image_store")
	_ = os.MkdirAll(dir, 0o755)
	return &ImageIndexStore{
		dir:     dir,
		seq:     map[string]int{},
		idx:     map[string]map[string]string{},
		rec:     map[string][]string{},
		entries: map[string][]ImageIndexEntry{},
	}
}

func (s *ImageIndexStore) Save(chatID string, data []byte, mime string) (indexTag, absPath string) {
	return s.SaveWithSource(chatID, data, mime, "入站图片")
}

func (s *ImageIndexStore) SaveWithSource(chatID string, data []byte, mime, source string) (indexTag, absPath string) {
	ext := ".jpg"
	switch strings.ToLower(mime) {
	case "image/png":
		ext = ".png"
	case "image/webp":
		ext = ".webp"
	case "image/gif":
		ext = ".gif"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq[chatID]++
	n := s.seq[chatID]
	code := fmt.Sprintf("%03d", n)
	name := fmt.Sprintf("%s_%s_%d%s", chatID, code, time.Now().UnixMilli(), ext)
	full := filepath.Join(s.dir, name)
	if err := os.WriteFile(full, data, 0o644); err != nil {
		return "", ""
	}
	tag := s.recordLocked(chatID, code, full, source)
	s.savedN++
	if s.savedN%20 == 0 {
		s.pruneOldStoredFilesLocked(120)
	}
	return tag, full
}

// RegisterFile 将已落盘的生成图/手账图/海报图注册为本会话 [img:XXX] 短索引，不重复写盘。
func (s *ImageIndexStore) RegisterFile(chatID, absPath, source string) string {
	absPath = strings.TrimSpace(absPath)
	if chatID == "" || absPath == "" {
		return ""
	}
	if _, err := os.Stat(absPath); err != nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq[chatID]++
	code := fmt.Sprintf("%03d", s.seq[chatID])
	return s.recordLocked(chatID, code, absPath, source)
}

func (s *ImageIndexStore) recordLocked(chatID, code, full, source string) string {
	if s.idx[chatID] == nil {
		s.idx[chatID] = map[string]string{}
	}
	s.idx[chatID][code] = full
	s.rec[chatID] = append(s.rec[chatID], full)
	if len(s.rec[chatID]) > 40 {
		s.rec[chatID] = s.rec[chatID][len(s.rec[chatID])-40:]
	}
	if strings.TrimSpace(source) == "" {
		source = "图片"
	}
	tag := fmt.Sprintf("[img:%s]", code)
	s.entries[chatID] = append(s.entries[chatID], ImageIndexEntry{
		Tag:       tag,
		Path:      full,
		Source:    source,
		CreatedAt: time.Now(),
	})
	if len(s.entries[chatID]) > 40 {
		s.entries[chatID] = s.entries[chatID][len(s.entries[chatID])-40:]
	}
	return tag
}

// ListRecent 按从新到旧返回本会话最近注册的图片短索引列表（严格按 chatID 隔离）。
func (s *ImageIndexStore) ListRecent(chatID string, limit int) []ImageIndexEntry {
	if limit <= 0 {
		limit = 10
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	list := s.entries[chatID]
	if len(list) == 0 {
		return nil
	}
	if limit > len(list) {
		limit = len(list)
	}
	out := make([]ImageIndexEntry, 0, limit)
	for i := len(list) - 1; i >= len(list)-limit; i-- {
		out = append(out, list[i])
	}
	return out
}

func (s *ImageIndexStore) pruneOldStoredFilesLocked(maxFiles int) {
	if maxFiles <= 0 || s.dir == "" {
		return
	}
	ents, err := os.ReadDir(s.dir)
	if err != nil || len(ents) <= maxFiles {
		return
	}
	type fileAge struct {
		path string
		mod  time.Time
	}
	var files []fileAge
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, fileAge{path: filepath.Join(s.dir, e.Name()), mod: info.ModTime()})
	}
	if len(files) <= maxFiles {
		return
	}
	// 简单冒泡/选择删除最旧的一批，避免额外引入 sort 以外负担
	for i := 0; i < len(files)-1; i++ {
		for j := i + 1; j < len(files); j++ {
			if files[j].mod.Before(files[i].mod) {
				files[i], files[j] = files[j], files[i]
			}
		}
	}
	for i := 0; i < len(files)-maxFiles; i++ {
		_ = os.Remove(files[i].path)
	}
}

func (s *ImageIndexStore) Resolve(chatID, ref string) string {
	ref = strings.TrimSpace(ref)
	if m := imgTagRe.FindStringSubmatch(ref); m != nil {
		s.mu.RLock()
		defer s.mu.RUnlock()
		if mp := s.idx[chatID]; mp != nil {
			return mp[m[1]]
		}
	}
	return ""
}

func (s *ImageIndexStore) Latest(chatID string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	list := s.rec[chatID]
	if len(list) == 0 {
		return ""
	}
	return list[len(list)-1]
}

// IsPersonaPrompt 1:1 复刻 Python tools_media._is_persona_prompt：判断画图是否明确在画幽夜自己。
func IsPersonaPrompt(prompt, robotName string) bool {
	low := strings.ToLower(strings.TrimSpace(prompt))
	if low == "" {
		return false
	}
	for _, kw := range personaKeywords {
		if strings.Contains(low, strings.ToLower(kw)) {
			return true
		}
	}
	if rn := strings.ToLower(strings.TrimSpace(robotName)); rn != "" && strings.Contains(low, rn) {
		return true
	}
	for _, mh := range otherGenderHints {
		if strings.Contains(low, mh) {
			return false
		}
	}
	coreHit := false
	for _, k := range []string{"恶魔角", "蝙蝠翅膀", "哥特女仆", "恶魔尾巴"} {
		if strings.Contains(low, k) {
			coreHit = true
			break
		}
	}
	if !coreHit {
		return false
	}
	cnt := 0
	for _, k := range personaComboTraits {
		if strings.Contains(low, k) {
			cnt++
		}
	}
	return cnt >= 2
}

// ApplyPersonaPrompt 纠偏冲突发色/瞳色并追加幽夜参考图形象锚点（仅用于无外部风格底图的纯自设生成）。
func ApplyPersonaPrompt(prompt string) string {
	out := fixPersonaColorConflicts(prompt)
	return out + "\n" + personaStyleAnchor
}

func fixPersonaColorConflicts(prompt string) string {
	out := prompt
	for _, pair := range conflictReplaces {
		out = strings.ReplaceAll(out, pair[0], pair[1])
	}
	return out
}

// buildMultiRefPersonaAnchor 用于「外部底图/梗图 + 幽夜自设图」的多图编辑场景：
// 极简全正面视觉分工指令，高权重锁定图1画风造型与图2幽夜的纯黑发色/红眼部配色，避免长篇元规则与否定词稀释颜色权重。
func buildMultiRefPersonaAnchor(selfImgOrder int) string {
	return fmt.Sprintf(
		"（严格以第1张参考图为底图，完整保留其原有画风、材质、构图、五官比例与文字；将主体替换为第%d张参考图的角色「幽夜」，务必保持纯黑色头发（jet black hair）、黑发螺旋双马尾、黑色心形呆毛、红黑条纹小恶魔角、红色蝴蝶结发带与红色眼部配色，自然融入第1张图的原有画风与造型。）",
		selfImgOrder,
	)
}

func buildMultiRefMemberAnchor(memberImgOrder int, targetUser string) string {
	name := strings.TrimSpace(targetUser)
	if name == "" {
		name = "目标角色"
	}
	return fmt.Sprintf(
		"（严格以第1张参考图为底图，完整保留其原有画风、材质、构图、五官比例与文字；将主体替换为第%d张参考图的角色「%s」，准确还原其发色、发型、头饰与眼部配色，自然融入第1张图的原有画风与造型。）",
		memberImgOrder, name,
	)
}

// rewriteImageTagsForAPI 把模型 prompt 里写的内部索引 [img:130] 替换为生图接口能理解的「第1张参考图」等序号表述。
func rewriteImageTagsForAPI(prompt string, tagOrder map[string]int) string {
	if !strings.Contains(prompt, "[img:") {
		return prompt
	}
	return imgTagRe.ReplaceAllStringFunc(prompt, func(match string) string {
		if ord, ok := tagOrder[match]; ok && ord > 0 {
			return fmt.Sprintf("第%d张参考图", ord)
		}
		return "参考图"
	})
}

func personaRefImagePath(projectRoot string) string {
	for _, name := range []string{"1.jpg", "1.png"} {
		p := filepath.Join(projectRoot, "assets", "youye", name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	entries, err := os.ReadDir(filepath.Join(projectRoot, "assets", "youye"))
	if err == nil {
		for _, ent := range entries {
			if !ent.IsDir() {
				ext := strings.ToLower(filepath.Ext(ent.Name()))
				if ext == ".jpg" || ext == ".jpeg" || ext == ".png" || ext == ".webp" {
					return filepath.Join(projectRoot, "assets", "youye", ent.Name())
				}
			}
		}
	}
	return ""
}

// findMemberPersonaImages 优先从 SQLite 群友档案（并兼容旧版 user_profiles.json）查找目标群友的自设参考图。
func findMemberPersonaImages(deps ActionDeps, targetUser string) []string {
	tu := strings.TrimSpace(targetUser)
	if tu == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	addPath := func(rel string) {
		rel = strings.TrimSpace(rel)
		if rel == "" || rel == "<nil>" {
			return
		}
		if full, err := resolveSafeProjectFile(deps.ProjectRoot, rel); err == nil && !seen[full] {
			seen[full] = true
			out = append(out, full)
		}
	}
	if deps.Memory != nil {
		for _, pi := range deps.Memory.FindPersonaImagesByTarget(tu) {
			addPath(pi.Path)
		}
		lowTU := strings.ToLower(tu)
		if (lowTU == "主人" || lowTU == "master") && deps.Config != nil && deps.Config.GetMasterQQ() > 0 {
			for _, pi := range deps.Memory.FindPersonaImagesByTarget(fmt.Sprint(deps.Config.GetMasterQQ())) {
				addPath(pi.Path)
			}
		}
	}
	raw, err := os.ReadFile(filepath.Join(deps.ProjectRoot, "data", "user_profiles.json"))
	if err != nil {
		return out
	}
	var parsed struct {
		Profiles map[string]struct {
			UserID        string   `json:"user_id"`
			PrimaryName   string   `json:"primary_name"`
			Aliases       []string `json:"aliases"`
			PersonaImages []any    `json:"persona_images"`
		} `json:"profiles"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return out
	}
	low := strings.ToLower(tu)
	for _, p := range parsed.Profiles {
		if len(p.PersonaImages) == 0 {
			continue
		}
		matched := p.UserID == tu || strings.ToLower(p.PrimaryName) == low
		if !matched {
			for _, al := range p.Aliases {
				if strings.ToLower(al) == low {
					matched = true
					break
				}
			}
		}
		if !matched {
			continue
		}
		for _, item := range p.PersonaImages {
			switch v := item.(type) {
			case string:
				addPath(v)
			case map[string]any:
				addPath(fmt.Sprint(v["path"]))
			}
		}
	}
	return out
}

func runGenerateImage(ctx context.Context, deps ActionDeps, tc ToolContext, rawArgs string) ToolResult {
	var args struct {
		Prompt     string `json:"prompt"`
		Size       string `json:"size"`
		ImagePaths any    `json:"image_paths"`
		TargetUser string `json:"target_user"`
	}
	_ = json.Unmarshal([]byte(rawArgs), &args)
	rawPrompt := strings.TrimSpace(args.Prompt)
	if rawPrompt == "" {
		return ToolResult{Success: false, Error: "missing_prompt", Content: "缺少画面描述"}
	}

	type refCandidate struct {
		raw      string
		kind     string // "external" | "member" | "self"
		origTag  string // e.g. "[img:130]"
	}
	var refInputs []refCandidate
	addInput := func(raw, kind string) {
		raw = strings.TrimSpace(raw)
		if raw == "" || raw == "<nil>" {
			return
		}
		origTag := ""
		if m := imgTagRe.FindString(raw); m != "" {
			origTag = m
		}
		refInputs = append(refInputs, refCandidate{raw: raw, kind: kind, origTag: origTag})
	}
	switch v := args.ImagePaths.(type) {
	case string:
		addInput(v, "external")
	case []any:
		for _, it := range v {
			addInput(fmt.Sprint(it), "external")
		}
	}

	// 1. “按这张图/参考图的风格”却没传 image_paths：自动挑当前会话最新一张图
	if len(refInputs) == 0 && referenceHintRe.MatchString(rawPrompt) && deps.ImageStore != nil {
		if latest := deps.ImageStore.Latest(tc.ChatID); latest != "" {
			addInput(latest, "external")
			log.Printf("[ImageGen] 自动附带最近图片作为参考图: %s", filepath.Base(latest))
		}
	}

	// 2. 群友自设参考图自动挂载（优先从 SQLite 档案实时读取，兼容旧版 user_profiles.json）
	if strings.TrimSpace(args.TargetUser) != "" {
		for _, mr := range findMemberPersonaImages(deps, args.TargetUser) {
			addInput(mr, "member")
		}
	}

	// 3. 幽夜自设场景强制挂载 assets/youye/1.jpg（多图改图场景下区分分工，避免强行拽回 2D 全身立绘）
	isPersona := IsPersonaPrompt(rawPrompt, deps.Config.GetRobotName())
	if isPersona {
		if selfRef := personaRefImagePath(deps.ProjectRoot); selfRef != "" {
			hasSelf := false
			for i, r := range refInputs {
				if strings.Contains(filepath.ToSlash(r.raw), "assets/youye") {
					refInputs[i].kind = "self"
					hasSelf = true
					break
				}
			}
			if !hasSelf {
				if len(refInputs) >= maxReferenceImages {
					refInputs = refInputs[:maxReferenceImages-1]
				}
				addInput(selfRef, "self")
				log.Printf("[ImageGen] 画面涉及幽夜自设，强制挂载参考图: %s", selfRef)
			}
		}
	}

	// 解析并校验所有参考图路径（[img:XXX] + 白名单目录 + 5MB 大小限制）
	var refPaths []string
	tagOrder := map[string]int{}
	seen := map[string]bool{}
	hasExternalRef := false
	selfRefOrder := 0
	memberRefOrder := 0
	for _, ref := range refInputs {
		if len(refPaths) >= maxReferenceImages {
			break
		}
		candidate := ref.raw
		if deps.ImageStore != nil {
			if resolved := deps.ImageStore.Resolve(tc.ChatID, ref.raw); resolved != "" {
				candidate = resolved
			}
		}
		safePath, err := resolveSafeProjectFile(deps.ProjectRoot, candidate)
		if err != nil {
			continue
		}
		info, err := os.Stat(safePath)
		if err != nil || info.Size() == 0 || info.Size() > maxReferenceImageBytes {
			continue
		}
		if !seen[safePath] {
			seen[safePath] = true
			refPaths = append(refPaths, safePath)
			ord := len(refPaths)
			if ref.origTag != "" {
				tagOrder[ref.origTag] = ord
			}
			kind := ref.kind
			if strings.Contains(filepath.ToSlash(safePath), "assets/youye") {
				kind = "self"
			}
			switch kind {
			case "external":
				hasExternalRef = true
			case "self":
				if selfRefOrder == 0 {
					selfRefOrder = ord
				}
			case "member":
				if memberRefOrder == 0 {
					memberRefOrder = ord
				}
			}
		}
	}

	// 根据是否同时存在「外部底图 + 角色自设图」组装最贴合的 prompt，并把内部 [img:XXX] 转成「第N张参考图」
	prompt := rewriteImageTagsForAPI(rawPrompt, tagOrder)
	if isPersona {
		if hasExternalRef && selfRefOrder > 0 {
			prompt = fixPersonaColorConflicts(prompt) + "\n" + buildMultiRefPersonaAnchor(selfRefOrder)
		} else {
			prompt = ApplyPersonaPrompt(prompt)
		}
	} else if hasExternalRef && memberRefOrder > 0 {
		prompt = prompt + "\n" + buildMultiRefMemberAnchor(memberRefOrder, args.TargetUser)
	}

	apiCfg := deps.Config.GetAPIConfig()
	modelCfg := deps.Config.GetModelConfig()
	apiKey := strings.TrimSpace(apiCfg.ImageGenAPIKey)
	baseURL := strings.TrimRight(strings.TrimSpace(apiCfg.ImageGenURL), "/")
	model := strings.TrimSpace(modelCfg.ImageGen)
	if apiKey == "" || baseURL == "" || model == "" {
		return ToolResult{Success: false, Error: "missing_image_gen_config", Content: "未配置画图接口或模型"}
	}
	size := strings.ReplaceAll(strings.TrimSpace(args.Size), "*", "x")
	if size == "" {
		size = "1024x1024"
	}

	var imgBytes []byte
	var genErr error
	log.Printf("[ImageGen] 最终提示词: %s", prompt)
	if len(refPaths) > 0 {
		log.Printf("[ImageGen] 图生图模式（%d 张参考图）: model=%s refs=%v", len(refPaths), model, refPaths)
		imgBytes, genErr = callOpenAIImageEdit(ctx, baseURL, apiKey, model, prompt, size, refPaths)
	} else {
		imgBytes, genErr = callOpenAIImageGenerate(ctx, baseURL, apiKey, model, prompt, size)
	}
	if genErr != nil {
		return ToolResult{Success: false, Error: genErr.Error(), Content: "画图失败：" + genErr.Error()}
	}

	outDir := filepath.Join(deps.ProjectRoot, "output")
	_ = os.MkdirAll(outDir, 0o755)
	outPath := filepath.Join(outDir, fmt.Sprintf("youye_gen_%d.png", time.Now().UnixMilli()))
	if err := os.WriteFile(outPath, imgBytes, 0o644); err != nil {
		return ToolResult{Success: false, Error: err.Error(), Content: "保存画图结果失败"}
	}

	tagNote := ""
	if deps.ImageStore != nil {
		if tag := deps.ImageStore.RegisterFile(tc.ChatID, outPath, "画图生成"); tag != "" {
			tagNote = "，短索引 " + tag
		}
	}
	refNote := ""
	if len(refPaths) > 0 {
		refNote = fmt.Sprintf("（已带 %d 张参考图图生图）", len(refPaths))
	}
	if deps.Gateway != nil && !deps.NoNapCat && !strings.HasPrefix(tc.ChatID, "webui_sandbox") {
		if err := deps.Gateway.SendLocalImage(ctx, tc.ChatID, tc.Mode, outPath, 0); err != nil {
			return ToolResult{Success: true, Content: fmt.Sprintf("图片已生成%s并保存到 %s%s，但发 QQ 失败：%v", refNote, outPath, tagNote, err)}
		}
		return ToolResult{Success: true, Content: fmt.Sprintf("画好啦%s！已发到聊天并保存至 output/%s%s（后续改图或发说说可直接引用该短索引）。", refNote, filepath.Base(outPath), tagNote)}
	}
	return ToolResult{Success: true, Content: fmt.Sprintf("图片已生成%s并保存至 output/%s%s（沙盒模式不发 QQ）。", refNote, filepath.Base(outPath), tagNote)}
}

func callOpenAIImageGenerate(ctx context.Context, baseURL, apiKey, model, prompt, size string) ([]byte, error) {
	reqBody, _ := json.Marshal(map[string]any{
		"model":           model,
		"prompt":          prompt,
		"size":            size,
		"n":               1,
		"response_format": "b64_json",
	})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/images/generations", bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	return execImageAPIRequest(req)
}

// callOpenAIImageEdit 使用 multipart/form-data 调用 /images/edits，1:1 复刻 OpenAI SDK client.images.edit(image=handles)。
func callOpenAIImageEdit(ctx context.Context, baseURL, apiKey, model, prompt, size string, refPaths []string) ([]byte, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("model", model)
	_ = mw.WriteField("prompt", prompt)
	_ = mw.WriteField("size", size)
	_ = mw.WriteField("n", "1")
	_ = mw.WriteField("response_format", "b64_json")

	fieldName := "image"
	if len(refPaths) > 1 {
		fieldName = "image[]"
	}
	for _, p := range refPaths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		mime := http.DetectContentType(data)
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, fieldName, filepath.Base(p)))
		h.Set("Content-Type", mime)
		part, err := mw.CreatePart(h)
		if err != nil {
			return nil, err
		}
		if _, err := part.Write(data); err != nil {
			return nil, err
		}
	}
	_ = mw.Close()

	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/images/edits", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+apiKey)
	return execImageAPIRequest(req)
}

func execImageAPIRequest(req *http.Request) ([]byte, error) {
	resp, err := httpClientWithTimeout(120 * time.Second).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		Data []struct {
			B64JSON string `json:"b64_json"`
			URL     string `json:"url"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&parsed); err != nil || len(parsed.Data) == 0 {
		return nil, fmt.Errorf("画图接口未返回有效图片数据")
	}
	if parsed.Data[0].B64JSON != "" {
		return base64.StdEncoding.DecodeString(parsed.Data[0].B64JSON)
	}
	if parsed.Data[0].URL != "" {
		r2, err := httpClientWithTimeout(30 * time.Second).Get(parsed.Data[0].URL)
		if err != nil {
			return nil, err
		}
		defer r2.Body.Close()
		return io.ReadAll(io.LimitReader(r2.Body, 25<<20))
	}
	return nil, fmt.Errorf("模型未返回图片内容")
}
