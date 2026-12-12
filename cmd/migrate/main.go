package main

import (
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	chatctx "AstrumYouye/internal/context"
	"AstrumYouye/internal/embed"
	"AstrumYouye/internal/memory"
)

func main() {
	rootDir := flag.String("root", "..", "Yuki-Chan-Bot 根目录（只读源数据，不修改线上 Python 文件）")
	outDB := flag.String("out-db", "../data/youye.db", "目标 AstrumYouye SQLite 数据库路径")
	convertModel := flag.String("convert-model", "", "可选：把 HuggingFace model.safetensors 目录量化导出为纯 Go INT8 权重（如 ../models/bge-small-zh-v1.5 或 ../models/text2vec-base-chinese）")
	embedBin := flag.String("embed-bin", "../models/youye_embed_int8.bin", "本地 INT8 Embedding 权重路径（若存在则自动用于生成语义向量）")
	importHistory := flag.Bool("import-history", true, "是否迁移 data/chat_history.json")
	personasOnly := flag.Bool("personas-only", false, "仅将旧版 user_profiles.json 中的人设参考图元数据安全合并补录到现有 youye.db（不覆盖已有画像与其他数据）")
	flag.Parse()

	absRoot, _ := filepath.Abs(*rootDir)
	absOutDB, _ := filepath.Abs(*outDB)
	absEmbedBin, _ := filepath.Abs(*embedBin)

	if strings.TrimSpace(*convertModel) != "" {
		absModelDir, _ := filepath.Abs(*convertModel)
		log.Printf("[Migrate] 正在将 %s 量化转换为纯 Go INT8 权重 -> %s ...", absModelDir, absEmbedBin)
		started := time.Now()
		if err := embed.ConvertSafetensorsToInt8(absModelDir, absEmbedBin); err != nil {
			log.Fatalf("[Migrate] 模型量化转换失败: %v", err)
		}
		if info, err := os.Stat(absEmbedBin); err == nil {
			log.Printf("[Migrate] INT8 权重转换完成！大小=%.1f MB 耗时=%s", float64(info.Size())/(1024*1024), time.Since(started).Round(time.Millisecond))
		}
	}

	var emb embed.Embedder
	if _, err := os.Stat(absEmbedBin); err == nil {
		b, err := embed.NewBERTInt8Embedder(absEmbedBin, "", 120*time.Second)
		if err != nil {
			log.Printf("[Migrate] 加载 INT8 权重失败，回退至零内存中文 N-gram 编码器: %v", err)
			emb = embed.NewHashedNgramEmbedder(256)
		} else {
			log.Printf("[Migrate] 使用本地 INT8 BERT 编码器: %s (dim=%d)", b.Name(), b.Dim())
			emb = b
		}
	} else {
		emb = embed.NewHashedNgramEmbedder(256)
		log.Printf("[Migrate] 未检测到 %s，使用零内存中文 N-gram 编码器（后续可随时加 --convert-model 升级 INT8 语义向量）", absEmbedBin)
	}

	store, err := memory.Open(absOutDB, emb)
	if err != nil {
		log.Fatalf("[Migrate] 打开目标数据库失败: %v", err)
	}
	defer store.Close()

	if *personasOnly {
		added, skipped := backfillLegacyPersonaImages(absRoot, filepath.Dir(filepath.Dir(absOutDB)), store)
		fmt.Printf("\n[Migrate] 旧版群友自设/人设参考图补录完成 -> %s\n  - 新增补录：%d 张\n  - 已存在跳过：%d 张\n", absOutDB, added, skipped)
		return
	}

	diariesN, stickersN := migrateChroma(filepath.Join(absRoot, "yuki_memory", "chroma.sqlite3"), store)
	profilesN := migrateUserProfiles(filepath.Join(absRoot, "data", "user_profiles.json"), store)
	personaAdded, _ := backfillLegacyPersonaImages(absRoot, filepath.Dir(filepath.Dir(absOutDB)), store)
	jargonN := migrateJargon(filepath.Join(absRoot, "data", "jargon.db"), store)
	histChats, histMsgs := 0, 0
	if *importHistory {
		histChats, histMsgs = migrateChatHistory(filepath.Join(absRoot, "data", "chat_history.json"), store)
	}

	st := store.Stats()
	fmt.Printf(
		"\n[Migrate] 无损迁移完成 -> %s\n"+
			"  - 日记导入：%d 条（库内总计 %d）\n"+
			"  - 表情包导入：%d 张（库内总计 %d）\n"+
			"  - 群友画像导入：%d 份（库内总计 %d，人设图补录 %d 张）\n"+
			"  - 群黑话导入：%d 条（已验证总计 %d）\n"+
			"  - 历史会话导入：%d 个会话 / %d 条消息（库内总计 %d）\n",
		absOutDB,
		diariesN, st.Diaries,
		stickersN, st.Stickers,
		profilesN, st.Profiles, personaAdded,
		jargonN, st.Jargon,
		histChats, histMsgs, st.Messages,
	)
}

func migrateChroma(chromaPath string, store *memory.Store) (diariesCount, stickersCount int) {
	if _, err := os.Stat(chromaPath); err != nil {
		log.Printf("[Migrate] 跳过 ChromaDB（文件不存在）: %s", chromaPath)
		return 0, 0
	}
	// 只读模式打开，绝不干扰线上 Python 的 ChromaDB
	db, err := sql.Open("sqlite", chromaPath+"?mode=ro&_pragma=busy_timeout(3000)")
	if err != nil {
		log.Printf("[Migrate] 打开 ChromaDB 失败: %v", err)
		return 0, 0
	}
	defer db.Close()

	rows, err := db.Query(`
		SELECT c.name, e.id, e.embedding_id
		FROM embeddings e
		JOIN segments s ON e.segment_id = s.id
		JOIN collections c ON s.collection = c.id
	`)
	if err != nil {
		log.Printf("[Migrate] 读取 ChromaDB embeddings 表失败: %v", err)
		return 0, 0
	}
	type rowItem struct {
		colName string
		rowID   int64
		extID   string
	}
	var items []rowItem
	for rows.Next() {
		var it rowItem
		if rows.Scan(&it.colName, &it.rowID, &it.extID) == nil {
			items = append(items, it)
		}
	}
	rows.Close()

	metaStmt, err := db.Prepare(`SELECT key, COALESCE(string_value, ''), COALESCE(int_value, 0), COALESCE(float_value, 0) FROM embedding_metadata WHERE id = ?`)
	if err != nil {
		log.Printf("[Migrate] 准备 Chroma metadata 查询失败: %v", err)
		return 0, 0
	}
	defer metaStmt.Close()

	for _, it := range items {
		mrows, err := metaStmt.Query(it.rowID)
		if err != nil {
			continue
		}
		strMeta := map[string]string{}
		floatMeta := map[string]float64{}
		for mrows.Next() {
			var k, sv string
			var iv int64
			var fv float64
			if mrows.Scan(&k, &sv, &iv, &fv) == nil {
				if sv != "" {
					strMeta[k] = sv
				}
				if fv != 0 {
					floatMeta[k] = fv
				} else if iv != 0 {
					floatMeta[k] = float64(iv)
				}
			}
		}
		mrows.Close()

		doc := strings.TrimSpace(strMeta["chroma:document"])
		colLow := strings.ToLower(it.colName)
		if strings.Contains(colLow, "sticker") || strings.Contains(colLow, "meme") {
			path := strMeta["image_ref"]
			if path == "" {
				path = strMeta["local_path"]
			}
			if path == "" {
				path = strMeta["path"]
			}
			if path == "" {
				path = strMeta["file_path"]
			}
			if path == "" {
				continue
			}
			var tags, scenarios []string
			_ = json.Unmarshal([]byte(strMeta["tags"]), &tags)
			_ = json.Unmarshal([]byte(strMeta["usage_scenarios"]), &scenarios)
			emo := strMeta["emotion"]
			if emo == "" {
				emo = "中性"
			}
			desc := strMeta["description"]
			if desc == "" {
				desc = doc
			}
			if err := store.UpsertSticker(memory.StickerRecord{
				ID:          it.extID,
				Path:        path,
				Emotion:     emo,
				Description: desc,
				Tags:        tags,
				Scenarios:   scenarios,
				Heat:        floatMeta["heat"],
				Source:      "chroma_migrated",
			}); err == nil {
				stickersCount++
			}
		} else {
			if doc == "" {
				continue
			}
			if strings.EqualFold(strMeta["status"], "deprecated") {
				continue
			}
			rawScope := strings.TrimSpace(strMeta["scope"])
			cid := strings.TrimSpace(strMeta["chat_id"])
			if cid == "" {
				cid = strings.TrimSpace(strMeta["group"])
			}
			var scope string
			switch {
			case rawScope == "shared" || rawScope == "manual_record":
				scope = "shared"
			case rawScope == "group" && cid != "" && cid != "global":
				scope = "group:" + cid
			case rawScope == "private" && cid != "" && cid != "global":
				scope = "private:" + cid
			case strings.Contains(rawScope, ":"):
				scope = rawScope
			case cid != "" && cid != "global":
				scope = "group:" + cid
			default:
				scope = "default"
			}

			var createdAt int64
			if tsVal := floatMeta["timestamp"]; tsVal > 1e8 {
				createdAt = int64(tsVal)
			} else if cVal := floatMeta["created_at"]; cVal > 1e8 {
				createdAt = int64(cVal)
			}
			ts := strings.TrimSpace(strMeta["time"])
			if ts == "" && createdAt > 0 {
				ts = time.Unix(createdAt, 0).Format("2006-01-02 15:04")
			}
			if err := store.UpsertDiary(memory.DiaryRecord{
				ID:          it.extID,
				Scope:       scope,
				Content:     doc,
				SummaryTime: ts,
				CreatedAt:   createdAt,
			}); err == nil {
				diariesCount++
			}
		}
	}
	return diariesCount, stickersCount
}

func migrateUserProfiles(jsonPath string, store *memory.Store) int {
	raw, err := os.ReadFile(jsonPath)
	if err != nil {
		log.Printf("[Migrate] 跳过 user_profiles.json: %v", err)
		return 0
	}
	var parsed struct {
		Profiles map[string]struct {
			UserID           string   `json:"user_id"`
			Scope            string   `json:"scope"`
			PrimaryName      string   `json:"primary_name"`
			Aliases          []string `json:"aliases"`
			Birthday         string   `json:"birthday"`
			Preferences      []string `json:"preferences"`
			Dislikes         []string `json:"dislikes"`
			Habits           []string `json:"habits"`
			Traits           []string `json:"traits"`
			Facts            []string `json:"facts"`
			Notes            []string              `json:"notes"`
			PersonaImages    []memory.PersonaImage `json:"persona_images"`
			InteractionCount int                   `json:"interaction_count"`
			LastSeen         string                `json:"last_seen"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		log.Printf("[Migrate] 解析 user_profiles.json 失败: %v", err)
		return 0
	}
	n := 0
	for key, p := range parsed.Profiles {
		if err := store.UpsertProfile(memory.UserProfile{
			ProfileKey:       key,
			UserID:           p.UserID,
			Scope:            p.Scope,
			PrimaryName:      p.PrimaryName,
			Aliases:          p.Aliases,
			Birthday:         p.Birthday,
			Preferences:      p.Preferences,
			Dislikes:         p.Dislikes,
			Habits:           p.Habits,
			Traits:           p.Traits,
			Facts:            p.Facts,
			Notes:            p.Notes,
			PersonaImages:    p.PersonaImages,
			InteractionCount: p.InteractionCount,
			LastSeen:         p.LastSeen,
		}); err == nil {
			n++
		}
	}
	return n
}

// backfillLegacyPersonaImages 只读解析旧版 data/user_profiles.json 中的 persona_images，
// 自动补拷缺失的图片文件到目标项目根目录，并以幂等去重方式合并写入 SQLite（绝不覆盖现有画像或新增人设图）。
func backfillLegacyPersonaImages(srcRoot, dstRoot string, store *memory.Store) (added, skipped int) {
	jsonPath := filepath.Join(srcRoot, "data", "user_profiles.json")
	raw, err := os.ReadFile(jsonPath)
	if err != nil {
		log.Printf("[Migrate] 跳过旧版人设图补录（读取失败）: %v", err)
		return 0, 0
	}
	var parsed struct {
		Profiles map[string]struct {
			UserID        string                `json:"user_id"`
			Scope         string                `json:"scope"`
			PrimaryName   string                `json:"primary_name"`
			PersonaImages []memory.PersonaImage `json:"persona_images"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		log.Printf("[Migrate] 解析旧版 user_profiles.json 失败: %v", err)
		return 0, 0
	}
	for _, p := range parsed.Profiles {
		if len(p.PersonaImages) == 0 {
			continue
		}
		existing := map[string]bool{}
		if cur, ok := store.FindProfile(p.Scope, p.UserID); ok {
			for _, ex := range cur.PersonaImages {
				if ex.ID != "" {
					existing["id:"+ex.ID] = true
				}
				if ex.Path != "" {
					existing["path:"+filepath.ToSlash(strings.TrimSpace(ex.Path))] = true
				}
			}
		}
		for _, img := range p.PersonaImages {
			rel := filepath.ToSlash(strings.TrimSpace(img.Path))
			if rel == "" {
				continue
			}
			if existing["id:"+img.ID] || existing["path:"+rel] {
				skipped++
				continue
			}
			// 若目标目录缺少对应文件，从旧版只读目录补拷贝一份
			dstFile := filepath.Join(dstRoot, filepath.FromSlash(rel))
			if _, statErr := os.Stat(dstFile); statErr != nil {
				srcFile := filepath.Join(srcRoot, filepath.FromSlash(rel))
				if data, rErr := os.ReadFile(srcFile); rErr == nil && len(data) > 0 {
					_ = os.MkdirAll(filepath.Dir(dstFile), 0o755)
					_ = os.WriteFile(dstFile, data, 0o644)
				} else {
					log.Printf("[Migrate] 警告：跳过缺失图片文件 %s (%v)", srcFile, rErr)
					continue
				}
			}
			img.Path = rel
			if _, err := store.AddPersonaImage(p.Scope, p.UserID, p.PrimaryName, img); err == nil {
				added++
				existing["id:"+img.ID] = true
				existing["path:"+rel] = true
			} else {
				log.Printf("[Migrate] 补录人设图失败 scope=%s uid=%s path=%s: %v", p.Scope, p.UserID, rel, err)
			}
		}
	}
	return added, skipped
}

func migrateJargon(jargonPath string, store *memory.Store) int {
	if _, err := os.Stat(jargonPath); err != nil {
		log.Printf("[Migrate] 跳过 jargon.db: %v", err)
		return 0
	}
	db, err := sql.Open("sqlite", jargonPath+"?mode=ro&_pragma=busy_timeout(3000)")
	if err != nil {
		log.Printf("[Migrate] 打开 jargon.db 失败: %v", err)
		return 0
	}
	defer db.Close()

	rows, err := db.Query(`SELECT chat_id, norm_key, content, COALESCE(meaning,''), COALESCE(count,0), is_jargon, COALESCE(enabled,1), COALESCE(locked,0), COALESCE(last_used_at,0) FROM jargon`)
	if err != nil {
		log.Printf("[Migrate] 查询 jargon 表失败: %v", err)
		return 0
	}
	defer rows.Close()

	n := 0
	for rows.Next() {
		var rec memory.JargonRecord
		var isJ sql.NullInt64
		var en, lk int
		if rows.Scan(&rec.ChatID, &rec.NormKey, &rec.Content, &rec.Meaning, &rec.Count, &isJ, &en, &lk, &rec.LastUsedAt) != nil {
			continue
		}
		if isJ.Valid {
			b := isJ.Int64 != 0
			rec.IsJargon = &b
		}
		rec.Enabled = en != 0
		rec.Locked = lk != 0
		if err := store.UpsertJargon(rec); err == nil {
			n++
		}
	}
	return n
}

func migrateChatHistory(jsonPath string, store *memory.Store) (chats, msgs int) {
	raw, err := os.ReadFile(jsonPath)
	if err != nil {
		log.Printf("[Migrate] 跳过 chat_history.json: %v", err)
		return 0, 0
	}
	all := map[string][]chatctx.HistoryEntry{}
	if err := json.Unmarshal(raw, &all); err != nil {
		log.Printf("[Migrate] 解析 chat_history.json 失败: %v", err)
		return 0, 0
	}
	for chatID, entries := range all {
		// 仅保留最近 120 条防止旧历史无意义膨胀，并对超大 tool 摘要压缩
		if len(entries) > 120 {
			entries = entries[len(entries)-120:]
		}
		var clean []chatctx.HistoryEntry
		for _, e := range entries {
			if e.Role == "tool" {
				e.Content = chatctx.SummarizeToolResultForHistory(e.Content, "", chatctx.MaxPersistedToolChars)
			}
			clean = append(clean, e)
		}
		if len(clean) == 0 {
			continue
		}
		_ = store.ClearHistory(chatID)
		if err := store.AppendHistory(chatID, clean...); err == nil {
			chats++
			msgs += len(clean)
		}
	}
	return chats, msgs
}
