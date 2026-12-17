//go:build !windows

package acpclient

import (
	"errors"
	"os/exec"
	"sync"
	"syscall"
)

type processTree struct {
	mu     sync.Mutex
	pid    int
	killed bool
}

func configureProcessCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

func attachProcessTree(cmd *exec.Cmd) (*processTree, error) {
	if cmd == nil || cmd.Process == nil {
		return nil, nil
	}
	return &processTree{pid: cmd.Process.Pid}, nil
}

func (pt *processTree) active() bool {
	if pt == nil {
		return false
	}
	pt.mu.Lock()
	defer pt.mu.Unlock()
	return !pt.killed && pt.pid > 0
}

func (pt *processTree) Kill() error {
	if pt == nil {
		return nil
	}
	pt.mu.Lock()
	if pt.killed || pt.pid <= 0 {
		pt.mu.Unlock()
		return nil
	}
	pt.killed = true
	pid := pt.pid
	pt.mu.Unlock()

	err := syscall.Kill(-pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
