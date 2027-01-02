package proctree

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestProcTreeHelperProcess(t *testing.T) {
	args := os.Args
	sep := -1
	for i, a := range args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || sep+1 >= len(args) {
		return
	}
	mode := args[sep+1]
	switch mode {
	case "spawn-grandchild":
		if sep+2 >= len(args) {
			os.Exit(2)
		}
		pidFile := args[sep+2]
		gc := exec.Command(os.Args[0], "-test.run=^TestProcTreeHelperProcess$", "--", "grandchild-sleep")
		if err := gc.Start(); err != nil {
			os.Exit(3)
		}
		if err := os.WriteFile(pidFile, []byte(strconv.Itoa(gc.Process.Pid)), 0o600); err != nil {
			os.Exit(4)
		}
		time.Sleep(60 * time.Second)
		os.Exit(0)
	case "grandchild-sleep":
		time.Sleep(60 * time.Second)
		os.Exit(0)
	}
}

func waitForPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for PID file %q", path)
	return 0
}

func waitForProcessExit(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("process %d is still alive after %s", pid, timeout)
}

func TestConfigureCmdAndNilSafety(t *testing.T) {
	ConfigureCmd(nil)
	if pt, err := Attach(nil); pt != nil || err != nil {
		t.Fatalf("Attach(nil) = (%v, %v), want (nil, nil)", pt, err)
	}
	var nilTree *Tree
	if nilTree.Active() {
		t.Fatal("nil Tree.Active() = true, want false")
	}
	if err := nilTree.Kill(); err != nil {
		t.Fatalf("nil Tree.Kill() = %v, want nil", err)
	}

	cmd := exec.Command("echo", "ok")
	ConfigureCmd(cmd)
	assertCmdConfigured(t, cmd)
}

func TestKillTerminatesGrandchildAndIsIdempotent(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	cmd := exec.Command(os.Args[0], "-test.run=^TestProcTreeHelperProcess$", "--", "spawn-grandchild", pidFile)
	ConfigureCmd(cmd)

	if err := cmd.Start(); err != nil {
		t.Fatalf("cmd.Start: %v", err)
	}
	tree, err := Attach(cmd)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	t.Cleanup(func() {
		_ = tree.Kill()
		_ = cmd.Wait()
	})

	if !tree.Active() {
		t.Fatal("expected tree.Active() == true after Attach")
	}

	gcPID := waitForPIDFile(t, pidFile, 5*time.Second)
	if !processAlive(gcPID) {
		t.Fatalf("expected grandchild pid %d to be alive before Kill", gcPID)
	}

	if err := tree.Kill(); err != nil {
		t.Fatalf("tree.Kill: %v", err)
	}
	if tree.Active() {
		t.Fatal("expected tree.Active() == false after Kill")
	}
	// Repeated Kill must be a safe no-op.
	if err := tree.Kill(); err != nil {
		t.Fatalf("second tree.Kill: %v", err)
	}

	_ = cmd.Wait()
	waitForProcessExit(t, gcPID, 3*time.Second)
}
