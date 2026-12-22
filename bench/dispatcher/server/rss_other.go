//go:build !linux

package server

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// Linux 밖에서는 개발 중 동작 확인용으로 ps를 쓴다.
func rssKB() (int64, error) {
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
}
