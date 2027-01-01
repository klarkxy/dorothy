package mcptransport

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPTransportHelperProcess(t *testing.T) {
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
	case "mcp-with-grandchild":
		if sep+2 >= len(args) {
			os.Exit(2)
		}
		pidFile := args[sep+2]
		gc := exec.Command(os.Args[0], "-test.run=^TestMCPTransportHelperProcess$", "--", "grandchild-sleep")
		if err := gc.Start(); err != nil {
			os.Exit(3)
		}
		if err := os.WriteFile(pidFile, []byte(strconv.Itoa(gc.Process.Pid)), 0o600); err != nil {
			os.Exit(4)
		}
		srv := mcp.NewServer(&mcp.Implementation{Name: "test-mcp", Version: "1.0.0"}, nil)
		_ = srv.Run(context.Background(), &mcp.StdioTransport{})
		os.Exit(0)

	case "hang-handshake-with-grandchild":
		if sep+2 >= len(args) {
			os.Exit(2)
		}
		pidFile := args[sep+2]
		gc := exec.Command(os.Args[0], "-test.run=^TestMCPTransportHelperProcess$", "--", "grandchild-sleep")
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

func TestCommandTransportTerminatesGrandchildOnClose(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	cmd := exec.Command(os.Args[0], "-test.run=^TestMCPTransportHelperProcess$", "--", "mcp-with-grandchild", pidFile)
	transport := &CommandTransport{Command: cmd}
	t.Cleanup(func() { _ = transport.Kill() })

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sess, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	if !transport.Tree().Active() {
		t.Fatal("expected transport.Tree().Active() == true while connected")
	}

	gcPID := waitForPIDFile(t, pidFile, 5*time.Second)
	if !processAlive(gcPID) {
		t.Fatalf("expected grandchild pid %d to be alive before Close", gcPID)
	}

	if err := sess.Close(); err != nil {
		t.Fatalf("sess.Close: %v", err)
	}
	waitForProcessExit(t, gcPID, 3*time.Second)
}

func TestCommandTransportTerminatesGrandchildOnFailedHandshake(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	cmd := exec.Command(os.Args[0], "-test.run=^TestMCPTransportHelperProcess$", "--", "hang-handshake-with-grandchild", pidFile)
	transport := &CommandTransport{
		Command:           cmd,
		TerminateDuration: 150 * time.Millisecond,
	}
	t.Cleanup(func() { _ = transport.Kill() })

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	sess, err := client.Connect(ctx, transport, nil)
	if err == nil {
		_ = sess.Close()
		t.Fatal("expected handshake timeout error, got nil")
	}
	_ = transport.Kill()

	gcPID := waitForPIDFile(t, pidFile, 2*time.Second)
	waitForProcessExit(t, gcPID, 3*time.Second)
}
