//go:build windows

package proctree

import (
	"os/exec"
	"syscall"
	"testing"
)

func assertCmdConfigured(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if cmd == nil || cmd.SysProcAttr == nil || !cmd.SysProcAttr.HideWindow {
		t.Fatalf("expected ConfigureCmd to set SysProcAttr.HideWindow=true, got %+v", cmd)
	}
}

const (
	processQueryLimitedInformation = 0x1000
	stillActiveExitCode            = 259
)

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return false
	}
	defer func() { _ = syscall.CloseHandle(h) }()
	var code uint32
	if err := syscall.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == stillActiveExitCode
}
