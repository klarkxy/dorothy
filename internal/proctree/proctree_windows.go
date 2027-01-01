//go:build windows

// Package proctree provides cross-platform process-tree isolation and
// termination helpers for child subprocesses and their descendants.
package proctree

import (
	"fmt"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"unsafe"
)

const (
	jobObjectInfoClassExtendedLimitInformation = 9
	jobObjectLimitKillOnJobClose               = 0x00002000
	processSetQuota                            = 0x0100
	processTerminate                           = 0x0001
)

var (
	kernel32DLL               = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW      = kernel32DLL.NewProc("CreateJobObjectW")
	procSetInformationJobObj  = kernel32DLL.NewProc("SetInformationJobObject")
	procAssignProcessToJobObj = kernel32DLL.NewProc("AssignProcessToJobObject")
	procTerminateJobObject    = kernel32DLL.NewProc("TerminateJobObject")
)

type jobObjectBasicLimitInformation struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type ioCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

type jobObjectExtendedLimitInformation struct {
	BasicLimitInformation jobObjectBasicLimitInformation
	IoInfo                ioCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

// Tree tracks a started subprocess and its descendant process tree.
type Tree struct {
	mu       sync.Mutex
	pid      int
	job      syscall.Handle
	assigned bool
	killed   bool
}

// ConfigureCmd configures cmd prior to Start so Windows subprocesses do not
// flash a console window.
func ConfigureCmd(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
}

// Attach places the started Windows subprocess into a Job Object configured
// with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so closing the handle or crashing
// the parent process terminates the entire child process tree.
func Attach(cmd *exec.Cmd) (*Tree, error) {
	if cmd == nil || cmd.Process == nil {
		return nil, nil
	}
	pid := cmd.Process.Pid
	pt := &Tree{pid: pid}

	jobHandle, _, err := procCreateJobObjectW.Call(0, 0)
	if jobHandle == 0 {
		return pt, fmt.Errorf("CreateJobObjectW failed: %w", err)
	}
	job := syscall.Handle(jobHandle)

	var info jobObjectExtendedLimitInformation
	info.BasicLimitInformation.LimitFlags = jobObjectLimitKillOnJobClose
	r1, _, err := procSetInformationJobObj.Call(
		uintptr(job),
		uintptr(jobObjectInfoClassExtendedLimitInformation),
		uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info),
	)
	if r1 == 0 {
		_ = syscall.CloseHandle(job)
		return pt, fmt.Errorf("SetInformationJobObject failed: %w", err)
	}

	procHandle, err := syscall.OpenProcess(processSetQuota|processTerminate, false, uint32(pid))
	if err != nil {
		_ = syscall.CloseHandle(job)
		return pt, fmt.Errorf("OpenProcess(%d) failed: %w", pid, err)
	}
	defer func() { _ = syscall.CloseHandle(procHandle) }()

	r1, _, err = procAssignProcessToJobObj.Call(uintptr(job), uintptr(procHandle))
	if r1 == 0 {
		_ = syscall.CloseHandle(job)
		return pt, fmt.Errorf("AssignProcessToJobObject(%d) failed: %w", pid, err)
	}

	pt.job = job
	pt.assigned = true
	return pt, nil
}

// Active reports whether the process tree is currently attached to a Job Object.
func (pt *Tree) Active() bool {
	if pt == nil {
		return false
	}
	pt.mu.Lock()
	defer pt.mu.Unlock()
	return !pt.killed && pt.assigned && pt.job != 0
}

// Kill terminates the entire process tree via the Job Object handle and falls
// back to taskkill /T /F /PID when Job Object assignment was unavailable.
// Kill is safe for concurrent and repeated calls.
func (pt *Tree) Kill() error {
	if pt == nil {
		return nil
	}
	pt.mu.Lock()
	if pt.killed {
		pt.mu.Unlock()
		return nil
	}
	pt.killed = true
	job := pt.job
	assigned := pt.assigned
	pid := pt.pid
	pt.job = 0
	pt.assigned = false
	pt.mu.Unlock()

	var killErr error
	if job != 0 {
		if assigned {
			_, _, _ = procTerminateJobObject.Call(uintptr(job), 1)
		}
		if err := syscall.CloseHandle(job); err != nil {
			killErr = err
		}
	}

	if !assigned && pid > 0 {
		tk := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid))
		tk.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		_ = tk.Run()
	}
	return killErr
}
