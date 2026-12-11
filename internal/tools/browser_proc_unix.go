//go:build !windows

package tools

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func configureBrowserProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func tuneBrowserOOMScore(pid int) {
	if pid <= 0 {
		return
	}
	_ = os.WriteFile(fmt.Sprintf("/proc/%d/oom_score_adj", pid), []byte("900\n"), 0o644)
}

func killBrowserProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}

// readLinuxMemAvailableMB 读取 Linux /proc/meminfo 中的 MemAvailable（MiB），非 Linux 返回 -1。
func readLinuxMemAvailableMB() float64 {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return -1
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "MemAvailable:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if kb, err := strconv.ParseFloat(fields[1], 64); err == nil {
					return kb / 1024.0
				}
			}
		}
	}
	return -1
}

// readProcessGroupRSSMB 统计指定进程组（pgid == rootPID）的真实物理内存总和（优先读 smaps_rollup 的 Pss，
// 避免 Chrome 多进程把同一份 200+ MiB 共享代码段按 VmRSS 重复累加 5~6 次导致误杀）；无 smaps_rollup 时回退 RssAnon。
func readProcessGroupRSSMB(rootPID int) float64 {
	if rootPID <= 0 {
		return -1
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return -1
	}
	var totalKB float64
	found := false
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(ent.Name())
		if err != nil || pid <= 0 {
			continue
		}
		pgid, err := syscall.Getpgid(pid)
		if err != nil || pgid != rootPID {
			continue
		}
		if kb, ok := readProcPSSKB(ent.Name()); ok {
			totalKB += kb
			found = true
		}
	}
	if !found {
		return -1
	}
	return totalKB / 1024.0
}

func readProcPSSKB(pidStr string) (float64, bool) {
	if raw, err := os.ReadFile(filepath.Join("/proc", pidStr, "smaps_rollup")); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "Pss:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, err := strconv.ParseFloat(fields[1], 64); err == nil {
						return kb, true
					}
				}
				break
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join("/proc", pidStr, "status")); err == nil {
		var anonKB, rssKB float64
		hasAnon, hasRSS := false, false
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "RssAnon:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, err := strconv.ParseFloat(fields[1], 64); err == nil {
						anonKB = kb
						hasAnon = true
					}
				}
			} else if strings.HasPrefix(line, "VmRSS:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, err := strconv.ParseFloat(fields[1], 64); err == nil {
						rssKB = kb
						hasRSS = true
					}
				}
			}
		}
		if hasAnon {
			return anonKB, true
		}
		if hasRSS {
			return rssKB, true
		}
	}
	return 0, false
}
