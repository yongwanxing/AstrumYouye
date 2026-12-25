package sticker

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"AstrumYouye/internal/embed"
	"AstrumYouye/internal/memory"
)

func TestDualPoolStickerSelection(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "data", "youye.db")
	st, err := memory.Open(dbPath, embed.NewHashedNgramEmbedder(256))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 1. SQLite 主池命中
	stkFile := filepath.Join(root, "data", "stickers", "shy.png")
	_ = os.MkdirAll(filepath.Dir(stkFile), 0o755)
	_ = os.WriteFile(stkFile, []byte("fake-png"), 0o644)
	_ = st.UpsertSticker(memory.StickerRecord{
		ID: "s1", Path: "data/stickers/shy.png", Emotion: "撒娇",
		Description: "害羞脸红抱抱求贴贴", Tags: []string{"撒娇", "贴贴"},
	})

	mgr := NewManager(st, root)
	got := mgr.Select("1057020972", "撒娇|求抱抱", "人家才没有想抱主人呢")
	if got != stkFile {
		t.Fatalf("expected SQLite sticker %q, got %q", stkFile, got)
	}

	// 2. 本地兜底池命中（SQLite 无“震惊”图，自动走 data/sticker_packs/震惊/）
	packFile := filepath.Join(root, "data", "sticker_packs", "震惊", "shock.png")
	_ = os.MkdirAll(filepath.Dir(packFile), 0o755)
	_ = os.WriteFile(packFile, []byte("fake-shock"), 0o644)

	got2 := mgr.Select("1057020972", "震惊", "这也太离谱了吧")
	if got2 != packFile {
		t.Fatalf("expected fallback pack sticker %q, got %q", packFile, got2)
	}

	// 3. 回归测试：放错文件夹的“吐槽”图绝不能在“撒娇/害羞”兜底时被误选，且 output/ 旧绝对路径正常映射
	wrongFile := filepath.Join(root, "data", "sticker_packs", "撒娇", "misplaced_tucao.png")
	_ = os.MkdirAll(filepath.Dir(wrongFile), 0o755)
	_ = os.WriteFile(wrongFile, []byte("fake"), 0o644)
	_ = st.UpsertSticker(memory.StickerRecord{
		ID: "s_wrong", Path: "/root/Yuki-Chan-Bot/data/sticker_packs/撒娇/misplaced_tucao.png",
		Emotion: "吐槽", Description: "面无表情看书敷衍主人",
	})
	outFile := filepath.Join(root, "output", "astr_selected_20261109", "1.jpg")
	_ = os.MkdirAll(filepath.Dir(outFile), 0o755)
	_ = os.WriteFile(outFile, []byte("fake-out"), 0o644)
	_ = st.UpsertSticker(memory.StickerRecord{
		ID: "s_out", Path: "/root/Yuki-Chan-Bot/output/astr_selected_20261109/1.jpg",
		Emotion: "害羞", Description: "脸红害羞低头",
	})
	got3, emo3, src3 := mgr.SelectWithMeta("1057020972", "害羞|脸红低头", "人家自己写就是了")
	if got3 != outFile || emo3 != "害羞" || src3 != "sqlite" {
		t.Fatalf("expected mapped output/ 害羞 sticker %q, got path=%q emo=%q src=%q", outFile, got3, emo3, src3)
	}

	// 4. 宁缺毋滥回归测试：模型编造图库不存在的具体道具动作（如「撒娇|递耳机」）时必须拒发，
	//    绝不能随便在「撒娇」里凑一张「求抱抱」图或降级去 local_packs 盲抽！
	resMiss := mgr.SelectDetailed("1057020972", "撒娇|递耳机", "主人来听这首无损歌吧")
	if resMiss.Path != "" {
		t.Fatalf("expected empty sticker (skip) for unmatched specific intent 递耳机, got %+v", resMiss)
	}
	if resMiss.SkipReason == "" {
		t.Fatalf("expected non-empty SkipReason when skipped")
	}
}

func TestStickerSkipsUnrelatedCaptionAndFallsThroughToCleanCandidate(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "data", "youye.db")
	// 维度 384 激活 isDenseBERT 分支，完整复现线上 BGE-small-zh 逻辑
	st, err := memory.Open(dbPath, embed.NewHashedNgramEmbedder(384))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	capFile := filepath.Join(root, "data", "stickers", "youye_ganma.jpg")
	cleanFile := filepath.Join(root, "data", "stickers", "clean_tsundere.png")
	_ = os.MkdirAll(filepath.Dir(capFile), 0o755)
	_ = os.WriteFile(capFile, []byte("cap"), 0o644)
	_ = os.WriteFile(cleanFile, []byte("clean"), 0o644)

	// 带“配文”的图 Heat=0，干净图 Heat=15（且刚被发过一次），模拟线上配文图排第一把干净图挤到第二的场景
	_ = st.UpsertSticker(memory.StickerRecord{
		ID: "s_cap", Path: "data/stickers/youye_ganma.jpg", Emotion: "傲娇",
		Description: "黑发恶魔角少女皱眉撇嘴，配文干嘛表达被打扰的不满",
		Tags:        []string{"傲娇"},
		Heat:        0,
	})
	_ = st.UpsertSticker(memory.StickerRecord{
		ID: "s_clean", Path: "data/stickers/clean_tsundere.png", Emotion: "傲娇",
		Description: "黑发红角恶魔女孩双手抱胸，皱眉撇嘴，一脸不爽地生闷气",
		Tags:        []string{"傲娇", "叉腰"},
		Heat:        15,
	})

	mgr := NewManager(st, root)
	// 先发一次让干净图进 recent 滑窗
	first := mgr.SelectDetailed("G_CAP", "傲娇|叉腰轻哼", "哼，才没有捏着嗓子呢")
	if first.Path != cleanFile {
		t.Fatalf("first pick should choose clean sticker %q, got %+v", cleanFile, first)
	}
	// 连续再发一次：哪怕干净图带有 repeatPenalty 和高 Heat，仍应顺延选中干净图，绝不能因配文图排第一就整轮弃发
	second := mgr.SelectDetailed("G_CAP", "傲娇|叉腰轻哼", "哼，主人你到底觉得哪儿怪了呀")
	if second.Path != cleanFile {
		t.Fatalf("second pick should fall through to clean sticker %q instead of skipping, got %+v", cleanFile, second)
	}
}

func TestStickerCaptionNotTriggeredByGenericWordsAndRespectsCooldown(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "data", "youye.db")
	st, err := memory.Open(dbPath, embed.NewHashedNgramEmbedder(384))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	capFile := filepath.Join(root, "data", "stickers", "book_fish.png")
	cleanFile := filepath.Join(root, "data", "stickers", "clean_smug.png")
	_ = os.MkdirAll(filepath.Dir(capFile), 0o755)
	_ = os.WriteFile(capFile, []byte("cap"), 0o644)
	_ = os.WriteFile(cleanFile, []byte("clean"), 0o644)

	_ = st.UpsertSticker(memory.StickerRecord{
		ID: "s_book", Path: "data/stickers/book_fish.png", Emotion: "吐槽",
		Description: "黑发恶魔角少女面无表情看书，书名写着《如何敷衍主人骗小鱼干》",
		Tags:        []string{"恶魔", "看书", "敷衍", "小鱼干"},
		Scenarios:   []string{"群聊中吐槽老板"},
	})
	_ = st.UpsertSticker(memory.StickerRecord{
		ID: "s_clean", Path: "data/stickers/clean_smug.png", Emotion: "傲娇",
		Description: "黑发红角恶魔女孩抱胸撇嘴一脸不爽",
		Tags:        []string{"傲娇", "抱胸"},
	})

	mgr := NewManager(st, root)
	// 1. 即使 fullText 里包含“主人/你们”等泛词，也不应放行毫无关系的“骗小鱼干”特定配文图
	resCap := mgr.SelectDetailed("G_STRICT", "吐槽|叉腰瞪眼", "喂，主人和你们别瞎起哄啦")
	if resCap.Path == capFile {
		t.Fatalf("specific caption sticker should not fire on unrelated fullText, got %+v", resCap)
	}

	// 2. 开启冷却后，连续第二次普通命中应被自然跳过
	mgr.SetCooldown(30 * time.Second)
	hit1 := mgr.SelectDetailed("G_CD", "傲娇|抱胸", "哼，随便你")
	if hit1.Path != cleanFile {
		t.Fatalf("first hit expected %q, got %+v", cleanFile, hit1)
	}
	hit2 := mgr.SelectDetailed("G_CD", "傲娇|撇嘴", "懒得理你")
	if hit2.Path != "" {
		t.Fatalf("second hit inside cooldown with low lex should be skipped, got %+v", hit2)
	}
}

func TestStickerRealBGECalibration(t *testing.T) {
	if os.Getenv("CAL_STICKER") != "1" {
		t.Skip("set CAL_STICKER=1 to run local BGE calibration")
	}
	root := filepath.Join("..", "..")
	tmpDB := filepath.Join(t.TempDir(), "youye.db")
	src, err := os.Open(filepath.Join(root, "data", "youye.db"))
	if err != nil {
		t.Skip(err)
	}
	dst, _ := os.Create(tmpDB)
	_, _ = io.Copy(dst, src)
	src.Close()
	dst.Close()

	emb, err := embed.NewBERTInt8Embedder(filepath.Join(root, "models", "youye_embed_int8.bin"), "", 60*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	st, err := memory.Open(tmpDB, emb)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	mgr := NewManager(st, root)

	cases := [][2]string{
		{"撒娇|递耳机", "主人来听这首歌吧"},
		{"傲娇|递出耳机", "喏，给你听无损版"},
		{"害羞|脸红捂脸准备改稿", "人家马上重写"},
		{"开心|轻晃着尾巴干活", "这就去整理"},
		{"害羞|轻晃着尾巴偷看主人", "主人今天好温柔"},
		{"开心|轻晃着尾巴", "太好了"},
		{"傲娇|轻晃着尾巴叉腰", "才不是为了你呢"},
		{"害羞|捂脸偷看", "才没有害羞呢"},
		{"委屈|心疼摸摸头安慰", "别难过啦"},
		{"撒娇|求抱抱", "主人抱抱人家嘛"},
	}
	for _, c := range cases {
		res := mgr.SelectDetailed("cal", c[0], c[1])
		if res.Path != "" {
			t.Logf("HIT  %-22s -> %-32s emo=%-4s sem=%.3f lex=%.2f", c[0], filepath.Base(res.Path), res.Emotion, res.SemScore, res.LexScore)
		} else {
			t.Logf("SKIP %-22s -> best=%-28s reason=%s", c[0], res.BestCandidate, res.SkipReason)
		}
	}
}
