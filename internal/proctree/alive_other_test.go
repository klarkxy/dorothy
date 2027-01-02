//go:build !windows

package proctree

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func assertCmdConfigured(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if cmd == nil || cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Fatalf("expected ConfigureCmd to set SysProcAttr.Setpgid=true, got %+v", cmd)
	}
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	// On Linux, a zombie process still responds to kill(pid, 0); treat 'Z' as dead.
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
