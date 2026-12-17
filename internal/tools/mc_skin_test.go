package tools

import (
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeSyntheticMCSkin(w, h int, slim bool) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	scale := w / 64
	fill := func(x, y, rw, rh int, c color.NRGBA) {
		for dy := 0; dy < rh*scale; dy++ {
			for dx := 0; dx < rw*scale; dx++ {
				px, py := x*scale+dx, y*scale+dy
				if px >= 0 && px < w && py >= 0 && py < h {
					img.SetNRGBA(px, py, c)
				}
			}
		}
	}
	// Head (face + eyes)
	fill(0, 8, 32, 8, color.NRGBA{245, 215, 195, 255})
	fill(8, 0, 16, 8, color.NRGBA{80, 45, 110, 255})
	fill(9, 11, 2, 2, color.NRGBA{120, 40, 200, 255})  // eye
	fill(13, 11, 2, 2, color.NRGBA{120, 40, 200, 255}) // eye
	// Hat overlay (crown band, semi-transparent brim)
	fill(32, 8, 32, 3, color.NRGBA{90, 35, 130, 255})
	// Body
	fill(16, 16, 24, 16, color.NRGBA{45, 35, 58, 255})
	// Right Leg
	fill(0, 16, 16, 16, color.NRGBA{30, 26, 40, 255})
	// Right Arm (classic 16 wide vs slim 14 wide)
	if slim {
		fill(40, 20, 14, 12, color.NRGBA{240, 210, 190, 255})
		fill(44, 16, 6, 4, color.NRGBA{240, 210, 190, 255})
	} else {
		fill(40, 20, 16, 12, color.NRGBA{240, 210, 190, 255})
		fill(44, 16, 8, 4, color.NRGBA{240, 210, 190, 255})
	}
	if h == w {
		// Left Leg & Left Arm + Overlays
		fill(16, 48, 16, 16, color.NRGBA{30, 26, 40, 255})
		if slim {
			fill(32, 52, 14, 12, color.NRGBA{240, 210, 190, 255})
			fill(36, 48, 6, 4, color.NRGBA{240, 210, 190, 255})
		} else {
			fill(32, 52, 16, 12, color.NRGBA{240, 210, 190, 255})
			fill(36, 48, 8, 4, color.NRGBA{240, 210, 190, 255})
		}
		// Jacket overlay
		fill(20, 36, 8, 10, color.NRGBA{195, 70, 135, 220})
	}
	return img
}

func TestRenderMCSkin3DAutoSlimClassicAndLegacy(t *testing.T) {
	// 1. 64x64 Slim 自动检测 + 透明背景渲染验证
	slimSkin := makeSyntheticMCSkin(64, 64, true)
	out, model, kind, err := RenderMCSkin3D(slimSkin, MCSkinRenderOptions{
		Model:      "auto",
		View:       "showcase",
		Pose:       "walk",
		Background: "transparent",
	})
	if err != nil {
		t.Fatalf("render slim skin failed: %v", err)
	}
	if model != "slim" || !strings.Contains(kind, "64x64") {
		t.Fatalf("expected auto slim 64x64, got model=%q kind=%q", model, kind)
	}
	if out.Bounds().Dx() != 1040 || out.Bounds().Dy() != 820 {
		t.Fatalf("unexpected showcase size: %v", out.Bounds())
	}
	// 四角应完全透明，人物区域应有大量不透明像素
	if out.NRGBAAt(2, 2).A != 0 {
		t.Fatalf("expected transparent corner, got alpha=%d", out.NRGBAAt(2, 2).A)
	}
	opaquePixels := 0
	for y := 0; y < out.Bounds().Dy(); y += 4 {
		for x := 0; x < out.Bounds().Dx(); x += 4 {
			if out.NRGBAAt(x, y).A > 200 {
				opaquePixels++
			}
		}
	}
	if opaquePixels < 2500 {
		t.Fatalf("expected rich rendered character silhouette, got only %d sampled opaque pixels", opaquePixels)
	}

	// 2. 64x64 Classic 自动检测
	classicSkin := makeSyntheticMCSkin(64, 64, false)
	_, model2, _, err := RenderMCSkin3D(classicSkin, MCSkinRenderOptions{Model: "auto", View: "front", Pose: "wave", Background: "studio"})
	if err != nil || model2 != "classic" {
		t.Fatalf("expected auto classic, got model=%q err=%v", model2, err)
	}

	// 3. 64x32 老皮肤兼容 + 128x128 高清皮肤兼容
	legacySkin := makeSyntheticMCSkin(64, 32, false)
	_, _, kindLegacy, err := RenderMCSkin3D(legacySkin, MCSkinRenderOptions{View: "turnaround", Pose: "idle", Background: "light"})
	if err != nil || !strings.Contains(kindLegacy, "64x32") {
		t.Fatalf("legacy 64x32 render failed: kind=%q err=%v", kindLegacy, err)
	}
	hdSkin := makeSyntheticMCSkin(128, 128, true)
	_, modelHD, kindHD, err := RenderMCSkin3D(hdSkin, MCSkinRenderOptions{Model: "auto", View: "back"})
	if err != nil || modelHD != "slim" || !strings.Contains(kindHD, "128x128") {
		t.Fatalf("HD 128x128 render failed: model=%q kind=%q err=%v", modelHD, kindHD, err)
	}
}

func TestRenderMCSkinToolEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	imgStore := NewImageIndexStore(filepath.Join(tmp, "data", "image_store"))
	slimSkin := makeSyntheticMCSkin(64, 64, true)
	skinPath := filepath.Join(tmp, "assets", "test_skin.png")
	_ = os.MkdirAll(filepath.Dir(skinPath), 0o755)
	f, _ := os.Create(skinPath)
	_ = png.Encode(f, slimSkin)
	_ = f.Close()
	raw, _ := os.ReadFile(skinPath)
	tag, _ := imgStore.SaveWithSource("G_MC", raw, "image/png", "群友皮肤")

	reg := NewRegistry()
	RegisterMCSkinTool(reg, ActionDeps{
		ProjectRoot: tmp,
		ImageStore:  imgStore,
		NoNapCat:    true,
	})
	res := reg.Execute(context.Background(), ToolContext{ChatID: "G_MC", Mode: "group"}, "render_mc_skin", `{"image_path":"`+tag+`","model":"slim","view":"showcase"}`)
	if !res.Success || !strings.Contains(res.Content, "细手臂") || !strings.Contains(res.Content, "mc_slim_") {
		t.Fatalf("unexpected render_mc_skin tool result: %+v", res)
	}
}
