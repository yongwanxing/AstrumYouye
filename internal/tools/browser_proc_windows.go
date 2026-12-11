//go:build windows

package tools

import "os/exec"

func configureBrowserProcess(_ *exec.Cmd) {}

func tuneBrowserOOMScore(_ int) {}

func killBrowserProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}

func readLinuxMemAvailableMB() float64 {
	return -1
}

func readProcessGroupRSSMB(_ int) float64 {
	return -1
}
