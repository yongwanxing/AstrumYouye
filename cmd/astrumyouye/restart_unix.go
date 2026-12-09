//go:build unix

package main

import (
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func execRestartSelf() {
	exe, err := os.Executable()
	if err != nil {
		log.Printf("[WebUI] 获取可执行文件路径失败: %v", err)
		return
	}
	// Linux 下二进制被原子替换后，/proc/self/exe 会带 " (deleted)" 后缀
	exe = strings.TrimSuffix(exe, " (deleted)")
	if _, statErr := os.Stat(exe); statErr != nil && len(os.Args) > 0 {
		if fallback, ferr := filepath.Abs(os.Args[0]); ferr == nil {
			exe = fallback
		}
	}
	// 防止经 Windows SMB 更新二进制后丢失可执行位 (+x)
	if cerr := os.Chmod(exe, 0o755); cerr != nil {
		log.Printf("[WebUI] 自动补齐可执行权限失败（将继续尝试启动）: %v", cerr)
	}
	log.Printf("[WebUI] 收到重启请求，原地 execv 重启: %s %v", exe, os.Args[1:])
	if err := syscall.Exec(exe, os.Args, os.Environ()); err != nil {
		log.Printf("[WebUI] 原地重启失败: %v", err)
	}
}
