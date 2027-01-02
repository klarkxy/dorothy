//go:build !windows

// Package proctree provides cross-platform process-tree isolation and
// termination helpers for child subprocesses and their descendants.
package proctree

import (
	"errors"
	"os/exec"
	"sync"
	"syscall"
)

// Tree tracks a started subprocess and its descendant process group.
type Tree struct {
	mu     sync.Mutex
	pid    int
	killed bool
}

// ConfigureCmd configures cmd prior to Start so the subprocess runs in its own
// process group (Setpgid: true), enabling whole-tree termination via -pid.
func ConfigureCmd(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// Attach records the started subprocess PID so Kill can signal its process group.
func Attach(cmd *exec.Cmd) (*Tree, error) {
	if cmd == nil || cmd.Process == nil {
		return nil, nil
	}
	return &Tree{pid: cmd.Process.Pid}, nil
}

// Active reports whether the process tree has an active process group tracked.
func (pt *Tree) Active() bool {
	if pt == nil {
		return false
	}
	pt.mu.Lock()
	defer pt.mu.Unlock()
	return !pt.killed && pt.pid > 0
}

// Kill sends SIGKILL to the subprocess's entire process group (-pid), ignoring
// ESRCH when the process group has already exited. Kill is safe for concurrent
// and repeated calls.
func (pt *Tree) Kill() error {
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
