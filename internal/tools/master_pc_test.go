package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMasterPCToolAuthAndFetch(t *testing.T) {
	tmp := t.TempDir()
	srcFile := filepath.Join(tmp, "111.png")
	if err := os.WriteFile(srcFile, []byte("PNGDATA"), 0o644); err != nil {
		t.Fatalf("write src: %v", err)
	}

	reg := NewRegistry()
	registerMasterPCToolWithRunner(reg, ActionDeps{
		ProjectRoot: tmp,
		NoNapCat:    false,
	}, func(_ context.Context, args []string) (string, string, error) {
		if len(args) >= 2 && args[0] == "fetch" {
			b, _ := json.Marshal(map[string]any{
				"ok":         true,
				"saved_path": srcFile,
				"size":       7,
				"name":       "111.png",
			})
			return string(b), "", nil
		}
		return `{"ok":true,"hostname":"demo-pc"}`, "", nil
	})

	// 1. 非主人必须 100% 拒绝
	denied := reg.Execute(context.Background(), ToolContext{ChatID: "123456789", Mode: "group", IsMaster: false}, "master_pc", `{"action":"ping"}`)
	if denied.Success || denied.Error != "forbidden" {
		t.Fatalf("expected forbidden for non-master, got %+v", denied)
	}

	// 2. 主人 fetch 自动拷进 output/pc_files/ 并返回可供 send_qq_file 使用的相对路径
	okRes := reg.Execute(context.Background(), ToolContext{ChatID: "123456789", Mode: "group", IsMaster: true}, "master_pc", `{"action":"fetch","path":"C:\\Users\\demo\\Desktop\\111.png"}`)
	if !okRes.Success || !strings.Contains(okRes.Content, "output/pc_files/111.png") {
		t.Fatalf("expected output/pc_files/111.png in result, got %+v", okRes)
	}
	got, err := os.ReadFile(filepath.Join(tmp, "output", "pc_files", "111.png"))
	if err != nil || string(got) != "PNGDATA" {
		t.Fatalf("expected copied file content PNGDATA, got %q err=%v", string(got), err)
	}
}
