package main

import (
	"fmt"
	"log"
	"os"
	"strings"
)

// logf writes one structured line to stderr. It deliberately reuses the standard
// logger so `docker compose logs` shows the relay's own narration next to the
// HTTP server's messages.
func (a *App) logf(format string, args ...any) {
	log.Printf(format, args...)
}

func logFatal(err error) {
	fmt.Fprintln(os.Stderr, "启动失败："+errText(err))
	os.Exit(1)
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if strings.TrimSpace(msg) == "" {
		return "未知错误"
	}
	return msg
}
