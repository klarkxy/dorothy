//go:build !windows

package capability_test

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"
)

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
		if idx := strings.LastIndex(string(raw), ")"); idx >= 0 && idx+2 < len(raw) {
			fields := strings.Fields(string(raw[idx+1:]))
			if len(fields) > 0 && fields[0] == "Z" {
				return false
			}
		}
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
