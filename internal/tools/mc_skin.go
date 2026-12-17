package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	"image/png"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// RegisterMCSkinTool 注册纯 Go 离线 Minecraft 皮肤 3D 立体渲染工具 `render_mc_skin`。
// 毫秒级像素精确 UV 映射（支持 64x64 双层 / 64x32 经典 / 128x128+ 高清皮肤，自动识别 Slim 细臂与 Classic 粗臂）。
func RegisterMCSkinTool(reg *Registry, deps ActionDeps) {
	reg.Register(Spec{
		Name:        "render_mc_skin",
		Description: "将 Minecraft (MC) 皮肤贴图（64x64 / 64x32 / 高清）或正版玩家名渲染为高清 3D 立体人物展示图（像素级精确 UV 双层渲染，支持细手臂 Slim/Alex 与粗手臂 Classic/Steve，2x 抗锯齿），并自动发送到当前聊天。渲染 MC 皮肤 3D 图时必须用本工具，绝不要用 generate_image 画皮肤贴图。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"image_path": map[string]any{"type": "string", "description": "聊天中发来的 MC 皮肤图索引（如 [img:001]）或本地文件路径（与 username 二选一）"},
				"username":   map[string]any{"type": "string", "description": "可选：正版 Minecraft 玩家 ID（自动从 Mojang 拉取皮肤，与 image_path 二选一）"},
				"model":      map[string]any{"type": "string", "enum": []string{"auto", "slim", "classic"}, "description": "手臂模型：auto(默认自动检测)、slim(3px细手臂/Alex)、classic(4px粗手臂/Steve)"},
				"view":       map[string]any{"type": "string", "enum": []string{"showcase", "front", "back", "turnaround"}, "description": "视角布局：showcase(默认正反双面展示图)、front(正面立体)、back(背面立体)、turnaround(正侧背三视图)"},
				"pose":       map[string]any{"type": "string", "enum": []string{"walk", "idle", "wave"}, "description": "角色姿势：walk(默认自然迈步英雄姿)、idle(标准站姿)、wave(抬手打招呼)"},
				"background": map[string]any{"type": "string", "enum": []string{"studio", "light", "transparent"}, "description": "背景风格：studio(默认暗夜玫瑰棚拍光晕)、light(清透浅色棚拍)、transparent(纯透明底PNG)"},
			},
		},
		Handler: func(ctx context.Context, tc ToolContext, rawArgs string) ToolResult {
			var args struct {
				ImagePath  string `json:"image_path"`
				Username   string `json:"username"`
				Model      string `json:"model"`
				View       string `json:"view"`
				Pose       string `json:"pose"`
				Background string `json:"background"`
			}
			_ = json.Unmarshal([]byte(rawArgs), &args)

			var skinImg image.Image
			var label string
			var err error

			imgArg := strings.TrimSpace(args.ImagePath)
			userArg := strings.TrimSpace(args.Username)
			if imgArg == "" && userArg == "" && deps.ImageStore != nil {
				// 兜底：若用户刚发了皮肤图但模型忘了传 image_path，自动取本会话最新 1 张图
				if recent := deps.ImageStore.ListRecent(tc.ChatID, 1); len(recent) > 0 {
					imgArg = recent[0].Tag
				}
			}

			if imgArg != "" {
				resolved := imgArg
				if deps.ImageStore != nil {
					if p := deps.ImageStore.Resolve(tc.ChatID, imgArg); p != "" {
						resolved = p
					}
				}
				safePath, sErr := resolveSafeProjectFile(deps.ProjectRoot, resolved)
				if sErr != nil {
					return ToolResult{Success: false, Error: "invalid_image", Content: "皮肤图片路径无效：" + sErr.Error()}
				}
				skinImg, err = loadImageFile(safePath)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "读取皮肤图片失败：" + err.Error()}
				}
				label = strings.TrimSuffix(filepath.Base(safePath), filepath.Ext(safePath))
			} else if userArg != "" {
				skinImg, err = fetchMojangSkin(ctx, userArg)
				if err != nil {
					return ToolResult{Success: false, Error: err.Error(), Content: "拉取正版 MC 玩家皮肤失败：" + err.Error()}
				}
				label = userArg
			} else {
				return ToolResult{Success: false, Error: "missing_skin", Content: "请提供皮肤图片（如 [img:001]）或正版 Minecraft 玩家名 username。"}
			}

			opts := MCSkinRenderOptions{
				Model:      args.Model,
				View:       args.View,
				Pose:       args.Pose,
				Background: args.Background,
			}
			rendered, detectedModel, skinKind, err := RenderMCSkin3D(skinImg, opts)
			if err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "渲染 MC 皮肤失败：" + err.Error()}
			}

			outDir := filepath.Join(deps.ProjectRoot, "output", "mc_skins")
			_ = os.MkdirAll(outDir, 0o755)
			fname := fmt.Sprintf("mc_%s_%d.png", detectedModel, time.Now().UnixMilli())
			outPath := filepath.Join(outDir, fname)
			f, err := os.Create(outPath)
			if err != nil {
				return ToolResult{Success: false, Error: err.Error(), Content: "保存渲染图失败：" + err.Error()}
			}
			if encErr := png.Encode(f, rendered); encErr != nil {
				_ = f.Close()
				return ToolResult{Success: false, Error: encErr.Error(), Content: "编码 PNG 失败：" + encErr.Error()}
			}
			_ = f.Close()

			var imgTag string
			if deps.ImageStore != nil {
				if rawBytes, rErr := os.ReadFile(outPath); rErr == nil {
					imgTag, _ = deps.ImageStore.SaveWithSource(tc.ChatID, rawBytes, "image/png", "MC皮肤3D渲染")
				}
			}

			modelLabel := "细手臂 (Slim/Alex)"
			if detectedModel == "classic" {
				modelLabel = "粗手臂 (Classic/Steve)"
			}
			if deps.Gateway != nil && !deps.NoNapCat && !strings.HasPrefix(tc.ChatID, "webui_sandbox") {
				if sendErr := deps.Gateway.SendLocalImage(ctx, tc.ChatID, tc.Mode, outPath, 0); sendErr != nil {
					return ToolResult{Success: true, Content: fmt.Sprintf("3D 皮肤渲染完成（%s，%s，%s），但发 QQ 失败：%v（文件：%s）", modelLabel, skinKind, label, sendErr, outPath)}
				}
				tagNote := ""
				if imgTag != "" {
					tagNote = "，索引=" + imgTag
				}
				return ToolResult{Success: true, Content: fmt.Sprintf("MC 皮肤 3D 立体渲染完成并已发到聊天！（机型：%s | 贴图：%s%s）", modelLabel, skinKind, tagNote)}
			}
			return ToolResult{Success: true, Content: fmt.Sprintf("MC 皮肤 3D 渲染已保存到 %s（机型：%s | 贴图：%s）", outPath, modelLabel, skinKind)}
		},
	})
}

func loadImageFile(path string) (image.Image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	return img, err
}

func fetchMojangSkin(ctx context.Context, username string) (image.Image, error) {
	u := strings.TrimSpace(username)
	if u == "" {
		return nil, fmt.Errorf("玩家名为空")
	}
	client := httpClientWithTimeout(12 * time.Second)
	req1, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.mojang.com/users/profiles/minecraft/"+url.PathEscape(u), nil)
	resp1, err := client.Do(req1)
	if err != nil {
		return nil, err
	}
	defer resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("未找到正版玩家 %s (HTTP %d)", u, resp1.StatusCode)
	}
	var prof struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp1.Body, 64*1024)).Decode(&prof); err != nil || prof.ID == "" {
		return nil, fmt.Errorf("解析玩家 UUID 失败")
	}

	req2, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://sessionserver.mojang.com/session/minecraft/profile/"+prof.ID, nil)
	resp2, err := client.Do(req2)
	if err != nil {
		return nil, err
	}
	defer resp2.Body.Close()
	var sess struct {
		Properties []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"properties"`
	}
	if err := json.NewDecoder(io.LimitReader(resp2.Body, 128*1024)).Decode(&sess); err != nil {
		return nil, fmt.Errorf("解析玩家档案失败")
	}
	var skinURL string
	for _, prop := range sess.Properties {
		if prop.Name == "textures" {
			raw, err := base64.StdEncoding.DecodeString(prop.Value)
			if err != nil {
				continue
			}
			var tex struct {
				Textures struct {
					Skin struct {
						URL string `json:"url"`
					} `json:"SKIN"`
				} `json:"textures"`
			}
			if json.Unmarshal(raw, &tex) == nil && tex.Textures.Skin.URL != "" {
				skinURL = tex.Textures.Skin.URL
				break
			}
		}
	}
	if skinURL == "" {
		return nil, fmt.Errorf("该玩家未设置自定义皮肤")
	}
	req3, _ := http.NewRequestWithContext(ctx, http.MethodGet, skinURL, nil)
	resp3, err := client.Do(req3)
	if err != nil {
		return nil, err
	}
	defer resp3.Body.Close()
	img, _, err := image.Decode(io.LimitReader(resp3.Body, 4<<20))
	return img, err
}

// MCSkinRenderOptions 配置纯 Go 3D 皮肤渲染器的机型、视角、姿势与背景。
type MCSkinRenderOptions struct {
	Model      string // "auto" | "slim" | "classic"
	View       string // "showcase" | "front" | "back" | "turnaround"
	Pose       string // "walk" | "idle" | "wave"
	Background string // "studio" | "light" | "transparent"
}

// DetectMCSkinFormat 验证图片是否合法 MC 皮肤贴图，返回 (rgba, scale, isLegacy64x32, autoSlim)。
func DetectMCSkinFormat(src image.Image) (*image.NRGBA, int, bool, bool, error) {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 64 || h < 32 {
		return nil, 0, false, false, fmt.Errorf("图片尺寸过小 (%dx%d)，标准 MC 皮肤应为 64×64 或 64×32", w, h)
	}
	isSquare := w == h
	isLegacy := w == h*2
	if !isSquare && !isLegacy {
		return nil, 0, false, false, fmt.Errorf("图片比例 (%dx%d) 不是标准 MC 皮肤（需要 1:1 如 64×64 或 2:1 如 64×32）", w, h)
	}
	scale := w / 64
	if scale < 1 {
		scale = 1
	}
	rgba := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			rgba.Set(x, y, src.At(b.Min.X+x, b.Min.Y+y))
		}
	}

	// 自动检测 Slim（3px 细臂）：检查右臂 UV 经典第 4 列区域 (54, 20) 和 (55, 20) 以及左臂 (46, 52) 是否全透明
	autoSlim := false
	if !isLegacy {
		sampleAlpha := func(tx, ty int) uint8 {
			px := tx * scale
			py := ty * scale
			if px >= w || py >= h {
				return 0
			}
			return rgba.NRGBAAt(px, py).A
		}
		if sampleAlpha(54, 20) == 0 && sampleAlpha(55, 20) == 0 && sampleAlpha(54, 25) == 0 {
			autoSlim = true
		}
	}
	return rgba, scale, isLegacy, autoSlim, nil
}

// RenderMCSkin3D 使用纯 Go 软件 3D Z-Buffer + 2x SSAA 超采样渲染高清 Minecraft 皮肤立体图。
func RenderMCSkin3D(src image.Image, opts MCSkinRenderOptions) (*image.NRGBA, string, string, error) {
	skin, scale, isLegacy, autoSlim, err := DetectMCSkinFormat(src)
	if err != nil {
		return nil, "", "", err
	}

	model := strings.ToLower(strings.TrimSpace(opts.Model))
	slim := autoSlim
	switch model {
	case "slim", "alex", "3px", "thin":
		slim = true
		model = "slim"
	case "classic", "steve", "4px", "wide":
		slim = false
		model = "classic"
	default:
		if slim {
			model = "slim"
		} else {
			model = "classic"
		}
	}

	view := strings.ToLower(strings.TrimSpace(opts.View))
	if view == "" {
		view = "showcase"
	}
	pose := strings.ToLower(strings.TrimSpace(opts.Pose))
	if pose == "" {
		pose = "walk"
	}
	bgMode := strings.ToLower(strings.TrimSpace(opts.Background))
	if bgMode == "" {
		bgMode = "studio"
	}

	skinKind := fmt.Sprintf("%dx%d 双层", skin.Bounds().Dx(), skin.Bounds().Dy())
	if isLegacy {
		skinKind = fmt.Sprintf("%dx%d 经典单层", skin.Bounds().Dx(), skin.Bounds().Dy())
	}

	tris := buildMinecraftCharacterMesh(skin, scale, isLegacy, slim, pose)

	// 决定画布尺寸与相机编排（使用 2x 超采样抗锯齿渲染后再 2x2 下采样，边缘丝滑无锯齿）
	const ssaa = 2
	var outW, outH int
	type camSlot struct {
		yawDeg   float64
		pitchDeg float64
		cxFrac   float64 // 渲染中心在画布中的水平位置 (0..1)
		cyFrac   float64
		fovScale float64
	}
	var slots []camSlot

	switch view {
	case "front":
		outW, outH = 680, 900
		slots = []camSlot{{yawDeg: 24, pitchDeg: 11, cxFrac: 0.50, cyFrac: 0.51, fovScale: 1.0}}
	case "back":
		outW, outH = 680, 900
		slots = []camSlot{{yawDeg: 204, pitchDeg: 11, cxFrac: 0.50, cyFrac: 0.51, fovScale: 1.0}}
	case "turnaround":
		outW, outH = 1200, 760
		slots = []camSlot{
			{yawDeg: 20, pitchDeg: 9, cxFrac: 0.20, cyFrac: 0.52, fovScale: 0.86},
			{yawDeg: 95, pitchDeg: 9, cxFrac: 0.50, cyFrac: 0.52, fovScale: 0.86},
			{yawDeg: 198, pitchDeg: 9, cxFrac: 0.80, cyFrac: 0.52, fovScale: 0.86},
		}
	default: // "showcase": 正面大英雄角 + 背面展示角
		outW, outH = 1040, 820
		slots = []camSlot{
			{yawDeg: 25, pitchDeg: 11, cxFrac: 0.34, cyFrac: 0.52, fovScale: 1.02},
			{yawDeg: 202, pitchDeg: 11, cxFrac: 0.72, cyFrac: 0.53, fovScale: 0.90},
		}
	}

	hiW, hiH := outW*ssaa, outH*ssaa
	canvas := image.NewNRGBA(image.Rect(0, 0, hiW, hiH))
	drawStudioBackground(canvas, bgMode)

	for _, sl := range slots {
		// 先在地面画一圈柔和接触阴影（仅非透明背景）
		if bgMode != "transparent" {
			drawGroundShadow(canvas, int(float64(hiW)*sl.cxFrac), int(float64(hiH)*(sl.cyFrac+0.34*sl.fovScale)), float64(hiH)*0.16*sl.fovScale, float64(hiH)*0.042*sl.fovScale, bgMode)
		}
		renderMeshIntoCanvas(canvas, skin, tris, sl.yawDeg, sl.pitchDeg, sl.cxFrac, sl.cyFrac, sl.fovScale)
	}

	out := downsample2x(canvas)
	return out, model, skinKind, nil
}

type vec3 struct{ x, y, z float64 }

func (a vec3) add(b vec3) vec3 { return vec3{a.x + b.x, a.y + b.y, a.z + b.z} }
func (a vec3) sub(b vec3) vec3 { return vec3{a.x - b.x, a.y - b.y, a.z - b.z} }
func (a vec3) mul(s float64) vec3 { return vec3{a.x * s, a.y * s, a.z * s} }
func (a vec3) dot(b vec3) float64 { return a.x*b.x + a.y*b.y + a.z*b.z }
func (a vec3) cross(b vec3) vec3 {
	return vec3{
		a.y*b.z - a.z*b.y,
		a.z*b.x - a.x*b.z,
		a.x*b.y - a.y*b.x,
	}
}
func (a vec3) norm() vec3 {
	l := math.Sqrt(a.x*a.x + a.y*a.y + a.z*a.z)
	if l < 1e-9 {
		return vec3{}
	}
	return vec3{a.x / l, a.y / l, a.z / l}
}

func rotX(v vec3, deg float64) vec3 {
	r := deg * math.Pi / 180
	c, s := math.Cos(r), math.Sin(r)
	return vec3{v.x, v.y*c - v.z*s, v.y*s + v.z*c}
}
func rotY(v vec3, deg float64) vec3 {
	r := deg * math.Pi / 180
	c, s := math.Cos(r), math.Sin(r)
	return vec3{v.x*c + v.z*s, v.y, -v.x*s + v.z*c}
}
func rotZ(v vec3, deg float64) vec3 {
	r := deg * math.Pi / 180
	c, s := math.Cos(r), math.Sin(r)
	return vec3{v.x*c - v.y*s, v.x*s + v.y*c, v.z}
}

type uvRect struct {
	u, v, w, h float64 // 在标准 64x64 皮肤坐标系中的矩形
	flipX      bool
}

type skinTri struct {
	p0, p1, p2 vec3
	u0, v0     float64 // 纹理像素坐标（已乘 scale）
	u1, v1     float64
	u2, v2     float64
	normal     vec3
	overlay    bool
}

type boxPart struct {
	size      vec3   // (W, H, D) in MC pixels
	offset    vec3   // box center relative to pivot
	pivot     vec3   // pivot in character world coords
	rotDeg    vec3   // Euler rotation (rx, ry, rz)
	uvOriginU int    // standard 64x64 UV box origin U
	uvOriginV int    // standard 64x64 UV box origin V
	uvW, uvH, uvD int
	inflate   float64
	overlay   bool
	mirrorUV  bool // legacy 64x32 left limb mirroring
}

func buildMinecraftCharacterMesh(skin *image.NRGBA, scale int, isLegacy, slim bool, pose string) []skinTri {
	armW := 4
	if slim {
		armW = 3
	}
	armF := float64(armW)
	armPivotX := 4.0 + armF/2.0

	// 根据姿势设置各部位欧拉角（单位：度）
	var headRot, rArmRot, lArmRot, rLegRot, lLegRot vec3
	switch pose {
	case "idle":
		headRot = vec3{2, -6, 0}
		rArmRot = vec3{0, 0, -4}
		lArmRot = vec3{0, 0, 4}
	case "wave":
		headRot = vec3{-4, -10, 5}
		rArmRot = vec3{-145, 0, -24}
		lArmRot = vec3{10, 0, 8}
		rLegRot = vec3{-6, 0, -2}
		lLegRot = vec3{6, 0, 2}
	default: // "walk" 自然英雄迈步姿
		headRot = vec3{3, -8, 2}
		rArmRot = vec3{-20, 0, -6}
		lArmRot = vec3{22, 0, 6}
		rLegRot = vec3{18, 0, -1.5}
		lLegRot = vec3{-18, 0, 1.5}
	}

	parts := []boxPart{
		// 内层 6 部位
		{size: vec3{8, 8, 8}, offset: vec3{0, 4, 0}, pivot: vec3{0, 24, 0}, rotDeg: headRot, uvOriginU: 0, uvOriginV: 0, uvW: 8, uvH: 8, uvD: 8},
		{size: vec3{8, 12, 4}, offset: vec3{0, 0, 0}, pivot: vec3{0, 18, 0}, uvOriginU: 16, uvOriginV: 16, uvW: 8, uvH: 12, uvD: 4},
		{size: vec3{armF, 12, 4}, offset: vec3{0, -4, 0}, pivot: vec3{-armPivotX, 22, 0}, rotDeg: rArmRot, uvOriginU: 40, uvOriginV: 16, uvW: armW, uvH: 12, uvD: 4},
		{size: vec3{4, 12, 4}, offset: vec3{0, -6, 0}, pivot: vec3{-2, 12, 0}, rotDeg: rLegRot, uvOriginU: 0, uvOriginV: 16, uvW: 4, uvH: 12, uvD: 4},
	}
	if isLegacy {
		// 64x32 老皮肤：左臂镜像右臂，左腿镜像右腿
		parts = append(parts,
			boxPart{size: vec3{armF, 12, 4}, offset: vec3{0, -4, 0}, pivot: vec3{armPivotX, 22, 0}, rotDeg: lArmRot, uvOriginU: 40, uvOriginV: 16, uvW: armW, uvH: 12, uvD: 4, mirrorUV: true},
			boxPart{size: vec3{4, 12, 4}, offset: vec3{0, -6, 0}, pivot: vec3{2, 12, 0}, rotDeg: lLegRot, uvOriginU: 0, uvOriginV: 16, uvW: 4, uvH: 12, uvD: 4, mirrorUV: true},
		)
	} else {
		parts = append(parts,
			boxPart{size: vec3{armF, 12, 4}, offset: vec3{0, -4, 0}, pivot: vec3{armPivotX, 22, 0}, rotDeg: lArmRot, uvOriginU: 32, uvOriginV: 48, uvW: armW, uvH: 12, uvD: 4},
			boxPart{size: vec3{4, 12, 4}, offset: vec3{0, -6, 0}, pivot: vec3{2, 12, 0}, rotDeg: lLegRot, uvOriginU: 16, uvOriginV: 48, uvW: 4, uvH: 12, uvD: 4},
		)
	}

	// 外层装饰层（帽子全格式都有；64x64 额外拥有外套/左右袖/左右裤腿）
	parts = append(parts, boxPart{
		size: vec3{8, 8, 8}, offset: vec3{0, 4, 0}, pivot: vec3{0, 24, 0}, rotDeg: headRot,
		uvOriginU: 32, uvOriginV: 0, uvW: 8, uvH: 8, uvD: 8, inflate: 0.52, overlay: true,
	})
	if !isLegacy {
		parts = append(parts,
			boxPart{size: vec3{8, 12, 4}, offset: vec3{0, 0, 0}, pivot: vec3{0, 18, 0}, uvOriginU: 16, uvOriginV: 32, uvW: 8, uvH: 12, uvD: 4, inflate: 0.28, overlay: true},
			boxPart{size: vec3{armF, 12, 4}, offset: vec3{0, -4, 0}, pivot: vec3{-armPivotX, 22, 0}, rotDeg: rArmRot, uvOriginU: 40, uvOriginV: 32, uvW: armW, uvH: 12, uvD: 4, inflate: 0.28, overlay: true},
			boxPart{size: vec3{armF, 12, 4}, offset: vec3{0, -4, 0}, pivot: vec3{armPivotX, 22, 0}, rotDeg: lArmRot, uvOriginU: 48, uvOriginV: 48, uvW: armW, uvH: 12, uvD: 4, inflate: 0.28, overlay: true},
			boxPart{size: vec3{4, 12, 4}, offset: vec3{0, -6, 0}, pivot: vec3{-2, 12, 0}, rotDeg: rLegRot, uvOriginU: 0, uvOriginV: 32, uvW: 4, uvH: 12, uvD: 4, inflate: 0.28, overlay: true},
			boxPart{size: vec3{4, 12, 4}, offset: vec3{0, -6, 0}, pivot: vec3{2, 12, 0}, rotDeg: lLegRot, uvOriginU: 0, uvOriginV: 48, uvW: 4, uvH: 12, uvD: 4, inflate: 0.28, overlay: true},
		)
	}

	var tris []skinTri
	for _, bp := range parts {
		tris = append(tris, buildBoxTriangles(bp, float64(scale))...)
	}
	return tris
}

func buildBoxTriangles(bp boxPart, scale float64) []skinTri {
	hx := bp.size.x/2 + bp.inflate
	hy := bp.size.y/2 + bp.inflate
	hz := bp.size.z/2 + bp.inflate

	xform := func(local vec3) vec3 {
		v := local.add(bp.offset)
		if bp.rotDeg.x != 0 {
			v = rotX(v, bp.rotDeg.x)
		}
		if bp.rotDeg.y != 0 {
			v = rotY(v, bp.rotDeg.y)
		}
		if bp.rotDeg.z != 0 {
			v = rotZ(v, bp.rotDeg.z)
		}
		return v.add(bp.pivot)
	}

	u0 := float64(bp.uvOriginU)
	v0 := float64(bp.uvOriginV)
	W := float64(bp.uvW)
	H := float64(bp.uvH)
	D := float64(bp.uvD)

	type faceSpec struct {
		// 顺次：左上 TL, 右上 TR, 右下 BR, 左下 BL（面向外侧观察）
		tl, tr, br, bl vec3
		uv             uvRect
	}

	uvFront := uvRect{u: u0 + D, v: v0 + D, w: W, h: H, flipX: bp.mirrorUV}
	uvBack := uvRect{u: u0 + D + W + D, v: v0 + D, w: W, h: H, flipX: bp.mirrorUV}
	uvRight := uvRect{u: u0, v: v0 + D, w: D, h: H, flipX: bp.mirrorUV}
	uvLeft := uvRect{u: u0 + D + W, v: v0 + D, w: D, h: H, flipX: bp.mirrorUV}
	uvTop := uvRect{u: u0 + D, v: v0, w: W, h: D, flipX: bp.mirrorUV}
	uvBot := uvRect{u: u0 + D + W, v: v0, w: W, h: D, flipX: bp.mirrorUV}
	if bp.mirrorUV {
		uvRight, uvLeft = uvLeft, uvRight
	}

	faces := []faceSpec{
		// Front (+Z): 角色正面
		{tl: vec3{-hx, +hy, +hz}, tr: vec3{+hx, +hy, +hz}, br: vec3{+hx, -hy, +hz}, bl: vec3{-hx, -hy, +hz}, uv: uvFront},
		// Back (-Z): 角色背面
		{tl: vec3{+hx, +hy, -hz}, tr: vec3{-hx, +hy, -hz}, br: vec3{-hx, -hy, -hz}, bl: vec3{+hx, -hy, -hz}, uv: uvBack},
		// Character Right (-X, 观察者左侧)
		{tl: vec3{-hx, +hy, -hz}, tr: vec3{-hx, +hy, +hz}, br: vec3{-hx, -hy, +hz}, bl: vec3{-hx, -hy, -hz}, uv: uvRight},
		// Character Left (+X, 观察者右侧)
		{tl: vec3{+hx, +hy, +hz}, tr: vec3{+hx, +hy, -hz}, br: vec3{+hx, -hy, -hz}, bl: vec3{+hx, -hy, +hz}, uv: uvLeft},
		// Top (+Y)
		{tl: vec3{-hx, +hy, -hz}, tr: vec3{+hx, +hy, -hz}, br: vec3{+hx, +hy, +hz}, bl: vec3{-hx, +hy, +hz}, uv: uvTop},
		// Bottom (-Y)
		{tl: vec3{-hx, -hy, +hz}, tr: vec3{+hx, -hy, +hz}, br: vec3{+hx, -hy, -hz}, bl: vec3{-hx, -hy, -hz}, uv: uvBot},
	}

	out := make([]skinTri, 0, 12)
	for _, fc := range faces {
		pTL := xform(fc.tl)
		pTR := xform(fc.tr)
		pBR := xform(fc.br)
		pBL := xform(fc.bl)
		n := pBL.sub(pTL).cross(pTR.sub(pTL)).norm()

		uL := fc.uv.u * scale
		uR := (fc.uv.u + fc.uv.w) * scale
		vT := fc.uv.v * scale
		vB := (fc.uv.v + fc.uv.h) * scale
		if fc.uv.flipX {
			uL, uR = uR, uL
		}

		out = append(out,
			skinTri{p0: pTL, p1: pTR, p2: pBR, u0: uL, v0: vT, u1: uR, v1: vT, u2: uR, v2: vB, normal: n, overlay: bp.overlay},
			skinTri{p0: pTL, p1: pBR, p2: pBL, u0: uL, v0: vT, u1: uR, v1: vB, u2: uL, v2: vB, normal: n, overlay: bp.overlay},
		)
	}
	return out
}

func renderMeshIntoCanvas(canvas *image.NRGBA, skin *image.NRGBA, tris []skinTri, yawDeg, pitchDeg, cxFrac, cyFrac, fovScale float64) {
	cw := canvas.Bounds().Dx()
	ch := canvas.Bounds().Dy()
	zbuf := make([]float64, cw*ch)
	for i := range zbuf {
		zbuf[i] = math.Inf(1)
	}

	// 构建透视相机：绕角色中心 (0, 16, 0) 旋转
	target := vec3{0, 16, 0}
	dist := 64.0
	yaw := yawDeg * math.Pi / 180
	pitch := pitchDeg * math.Pi / 180

	camPos := vec3{
		x: target.x + dist*math.Cos(pitch)*math.Sin(yaw),
		y: target.y + dist*math.Sin(pitch),
		z: target.z + dist*math.Cos(pitch)*math.Cos(yaw),
	}
	forward := target.sub(camPos).norm()
	worldUp := vec3{0, 1, 0}
	right := forward.cross(worldUp).norm()
	up := right.cross(forward).norm()

	// 柔光三点方向光（主光在镜头右上方，确保正面与背面旋转后都能打亮立体层次）
	keyLight := right.mul(0.42).add(up.mul(0.62)).sub(forward.mul(0.66)).norm()
	fillLight := right.mul(-0.55).add(up.mul(0.25)).sub(forward.mul(0.35)).norm()

	focal := float64(ch) * 1.48 * fovScale
	cx := float64(cw) * cxFrac
	cy := float64(ch) * cyFrac

	sw, sh := skin.Bounds().Dx(), skin.Bounds().Dy()

	// 先渲染内层实体，再渲染外层装饰（确保外层帽子/外套/袖子正确浮雕覆盖在内层上）
	for pass := 0; pass < 2; pass++ {
		wantOverlay := pass == 1
		for _, t := range tris {
			if t.overlay != wantOverlay {
				continue
			}
			// 转换到相机空间
			c0 := toCam(t.p0, camPos, right, up, forward)
			c1 := toCam(t.p1, camPos, right, up, forward)
			c2 := toCam(t.p2, camPos, right, up, forward)
			if c0.z <= 1 || c1.z <= 1 || c2.z <= 1 {
				continue
			}

			// 内层执行背面剔除；外层双面渲染（可看到帽子/衣领内壁厚度感！）
			viewDir := camPos.sub(t.p0).norm()
			facing := t.normal.dot(viewDir)
			if !wantOverlay && facing <= 0 {
				continue
			}
			effNormal := t.normal
			if facing < 0 {
				effNormal = effNormal.mul(-1)
			}

			// 温和方向光 + 环境光（保持原皮肤鲜艳色彩不发灰，同时有明显 3D 体积感）
			ndKey := math.Max(0, effNormal.dot(keyLight))
			ndFill := math.Max(0, effNormal.dot(fillLight))
			shade := 0.68 + 0.30*ndKey + 0.10*ndFill
			if facing < 0 {
				shade *= 0.80 // 外层内壁略暗，立体层次更强
			}
			if shade > 1.06 {
				shade = 1.06
			}

			// 透视投影到屏幕坐标
			sx0, sy0, invZ0 := cx+(c0.x/c0.z)*focal, cy-(c0.y/c0.z)*focal, 1.0/c0.z
			sx1, sy1, invZ1 := cx+(c1.x/c1.z)*focal, cy-(c1.y/c1.z)*focal, 1.0/c1.z
			sx2, sy2, invZ2 := cx+(c2.x/c2.z)*focal, cy-(c2.y/c2.z)*focal, 1.0/c2.z

			area := edgeFn(sx0, sy0, sx1, sy1, sx2, sy2)
			if math.Abs(area) < 1e-4 {
				continue
			}

			minX := int(math.Floor(math.Min(sx0, math.Min(sx1, sx2))))
			maxX := int(math.Ceil(math.Max(sx0, math.Max(sx1, sx2))))
			minY := int(math.Floor(math.Min(sy0, math.Min(sy1, sy2))))
			maxY := int(math.Ceil(math.Max(sy0, math.Max(sy1, sy2))))
			if minX < 0 {
				minX = 0
			}
			if minY < 0 {
				minY = 0
			}
			if maxX >= cw {
				maxX = cw - 1
			}
			if maxY >= ch {
				maxY = ch - 1
			}

			u0z, v0z := t.u0*invZ0, t.v0*invZ0
			u1z, v1z := t.u1*invZ1, t.v1*invZ1
			u2z, v2z := t.u2*invZ2, t.v2*invZ2

			for py := minY; py <= maxY; py++ {
				fy := float64(py) + 0.5
				rowOff := py * cw
				for px := minX; px <= maxX; px++ {
					fx := float64(px) + 0.5
					w0 := edgeFn(sx1, sy1, sx2, sy2, fx, fy) / area
					if w0 < -1e-5 {
						continue
					}
					w1 := edgeFn(sx2, sy2, sx0, sy0, fx, fy) / area
					if w1 < -1e-5 {
						continue
					}
					w2 := 1.0 - w0 - w1
					if w2 < -1e-5 {
						continue
					}

					invZ := w0*invZ0 + w1*invZ1 + w2*invZ2
					if invZ <= 0 {
						continue
					}
					z := 1.0 / invZ
					idx := rowOff + px
					if z >= zbuf[idx] {
						continue
					}

					// 透视校正最近邻 UV 采样（100% 保留 Minecraft 锐利像素风！）
					u := (w0*u0z + w1*u1z + w2*u2z) * z
					v := (w0*v0z + w1*v1z + w2*v2z) * z
					tx := int(math.Floor(u))
					ty := int(math.Floor(v))
					if tx < 0 {
						tx = 0
					} else if tx >= sw {
						tx = sw - 1
					}
					if ty < 0 {
						ty = 0
					} else if ty >= sh {
						ty = sh - 1
					}

					texel := skin.NRGBAAt(tx, ty)
					if wantOverlay {
						if texel.A <= 10 {
							continue
						}
					} else {
						// 内层极少数皮肤存在镂空像素时也兼容，不透明像素正常写入
						if texel.A <= 10 {
							continue
						}
					}

					r := clampByte(float64(texel.R) * shade)
					g := clampByte(float64(texel.G) * shade)
					b := clampByte(float64(texel.B) * shade)

					if texel.A >= 250 {
						zbuf[idx] = z
						canvas.SetNRGBA(px, py, color.NRGBA{R: r, G: g, B: b, A: 255})
					} else {
						// 半透明像素与背景/内层柔和 Alpha 混合
						dst := canvas.NRGBAAt(px, py)
						a := float64(texel.A) / 255.0
						dstA := float64(dst.A) / 255.0
						outA := a + dstA*(1-a)
						if outA > 1e-4 {
							or := (float64(r)*a + float64(dst.R)*dstA*(1-a)) / outA
							og := (float64(g)*a + float64(dst.G)*dstA*(1-a)) / outA
							ob := (float64(b)*a + float64(dst.B)*dstA*(1-a)) / outA
							canvas.SetNRGBA(px, py, color.NRGBA{
								R: clampByte(or),
								G: clampByte(og),
								B: clampByte(ob),
								A: clampByte(outA * 255.0),
							})
						}
					}
				}
			}
		}
	}
}

func toCam(p, camPos, right, up, forward vec3) vec3 {
	d := p.sub(camPos)
	return vec3{
		x: d.dot(right),
		y: d.dot(up),
		z: d.dot(forward),
	}
}

func edgeFn(ax, ay, bx, by, cx, cy float64) float64 {
	return (cx-ax)*(by-ay) - (cy-ay)*(bx-ax)
}

func clampByte(v float64) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(v + 0.5)
}

func drawStudioBackground(img *image.NRGBA, mode string) {
	if mode == "transparent" {
		return
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	cx, cy := float64(w)*0.45, float64(h)*0.42
	maxR := math.Hypot(float64(w), float64(h)) * 0.65

	for y := 0; y < h; y++ {
		fy := float64(y) / float64(h)
		for x := 0; x < w; x++ {
			d := math.Hypot(float64(x)-cx, float64(y)-cy) / maxR
			if d > 1 {
				d = 1
			}
			glow := 1.0 - d*d
			if mode == "light" {
				r := 236 + 15*glow - 12*fy
				g := 232 + 16*glow - 14*fy
				b := 242 + 12*glow - 8*fy
				img.SetNRGBA(x, y, color.NRGBA{R: clampByte(r), G: clampByte(g), B: clampByte(b), A: 255})
			} else {
				// 幽夜暗夜玫瑰微光展台背景
				r := 22 + 24*glow - 6*fy
				g := 16 + 15*glow - 5*fy
				b := 28 + 26*glow - 6*fy
				img.SetNRGBA(x, y, color.NRGBA{R: clampByte(r), G: clampByte(g), B: clampByte(b), A: 255})
			}
		}
	}
}

func drawGroundShadow(img *image.NRGBA, cx, cy int, rx, ry float64, mode string) {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	minX := int(math.Max(0, float64(cx)-rx))
	maxX := int(math.Min(float64(w-1), float64(cx)+rx))
	minY := int(math.Max(0, float64(cy)-ry))
	maxY := int(math.Min(float64(h-1), float64(cy)+ry))
	strength := 0.42
	if mode == "light" {
		strength = 0.22
	}
	for y := minY; y <= maxY; y++ {
		dy := (float64(y) - float64(cy)) / ry
		for x := minX; x <= maxX; x++ {
			dx := (float64(x) - float64(cx)) / rx
			dist2 := dx*dx + dy*dy
			if dist2 >= 1 {
				continue
			}
			factor := 1.0 - strength*math.Pow(1.0-dist2, 1.8)
			c := img.NRGBAAt(x, y)
			img.SetNRGBA(x, y, color.NRGBA{
				R: clampByte(float64(c.R) * factor),
				G: clampByte(float64(c.G) * factor),
				B: clampByte(float64(c.B) * factor),
				A: c.A,
			})
		}
	}
}

func downsample2x(hi *image.NRGBA) *image.NRGBA {
	w := hi.Bounds().Dx() / 2
	h := hi.Bounds().Dy() / 2
	out := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c00 := hi.NRGBAAt(x*2, y*2)
			c10 := hi.NRGBAAt(x*2+1, y*2)
			c01 := hi.NRGBAAt(x*2, y*2+1)
			c11 := hi.NRGBAAt(x*2+1, y*2+1)
			// 预乘 Alpha 平均，保证透明底边缘绝不出现黑边！
			aSum := int(c00.A) + int(c10.A) + int(c01.A) + int(c11.A)
			if aSum == 0 {
				continue
			}
			rSum := int(c00.R)*int(c00.A) + int(c10.R)*int(c10.A) + int(c01.R)*int(c01.A) + int(c11.R)*int(c11.A)
			gSum := int(c00.G)*int(c00.A) + int(c10.G)*int(c10.A) + int(c01.G)*int(c01.A) + int(c11.G)*int(c11.A)
			bSum := int(c00.B)*int(c00.A) + int(c10.B)*int(c10.A) + int(c01.B)*int(c01.A) + int(c11.B)*int(c11.A)
			out.SetNRGBA(x, y, color.NRGBA{
				R: uint8(rSum / aSum),
				G: uint8(gSum / aSum),
				B: uint8(bSum / aSum),
				A: uint8(aSum / 4),
			})
		}
	}
	return out
}
