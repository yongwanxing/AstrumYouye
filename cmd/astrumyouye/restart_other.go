//go:build !unix

package main

import (
	"log"
	"os"
)

func execRestartSelf() {
	log.Printf("[WebUI] 收到重启请求，当前平台请由守护进程拉起")
	os.Exit(0)
}
