package browser

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"dorothy/internal/model"
	"dorothy/internal/proctree"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestBrowserProcTreeHelperProcess(t *testing.T) {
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
		gc := exec.Command(os.Args[0], "-test.run=^TestBrowserProcTreeHelperProcess$", "--", "grandchild-sleep")
		if err := gc.Start(); err != nil {
			os.Exit(3)
		}
		if err := os.WriteFile(pidFile, []byte(strconv.Itoa(gc.Process.Pid)), 0o600); err != nil {
			os.Exit(4)
		}
		srv := mcp.NewServer(&mcp.Implementation{Name: "fake-playwright-mcp", Version: "1.0.0"}, nil)
		srv.AddTool(&mcp.Tool{
			Name:        "browser_navigate",
			Description: "Navigate to URL",
			InputSchema: map[string]any{"type": "object"},
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: "- Page URL: https://example.com/\n- Page Title: Example"},
				},
			}, nil
		})
		_ = srv.Run(context.Background(), &mcp.StdioTransport{})
		os.Exit(0)

	case "hang-handshake-with-grandchild":
		if sep+2 >= len(args) {
			os.Exit(2)
		}
		pidFile := args[sep+2]
		gc := exec.Command(os.Args[0], "-test.run=^TestBrowserProcTreeHelperProcess$", "--", "grandchild-sleep")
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

func waitForBrowserPIDFile(t *testing.T, path string, timeout time.Duration) int {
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

func waitForBrowserProcessExit(t *testing.T, pid int, timeout time.Duration) {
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

func TestDefaultConnectConfiguresProcessTree(t *testing.T) {
	tmp := t.TempDir()
	fakeCLI := filepath.Join(tmp, "playwright-mcp-cli.js")
	if err := os.WriteFile(fakeCLI, []byte("// mock cli"), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(ManagerOptions{
		DataDir: filepath.Join(tmp, "data"),
		Config:  model.BrowserConfig{PlaywrightMCPJS: fakeCLI},
	})
	mgr.lookPath = func(file string) (string, error) {
		return "/usr/bin/node", nil
	}

	var gotCmd *exec.Cmd
	mgr.connectCmdFn = func(ctx context.Context, cmd *exec.Cmd) (mcpSession, error) {
		gotCmd = cmd
		sess, _ := startInMemoryMCPServer(t, false, nil)
		return sess, nil
	}

	sess, err := mgr.defaultConnect(context.Background())
	if err != nil || sess == nil {
		t.Fatalf("defaultConnect failed: sess=%v err=%v", sess, err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	if gotCmd == nil || gotCmd.SysProcAttr == nil {
		t.Fatalf("expected defaultConnect to configure SysProcAttr via proctree.ConfigureCmd, got %+v", gotCmd)
	}
}

func TestManagerCloseTerminatesGrandchild(t *testing.T) {
	tmp := t.TempDir()
	pidFile := filepath.Join(tmp, "chrome-grandchild.pid")

	mgr := NewManager(ManagerOptions{
		DataDir: filepath.Join(tmp, "data"),
	})
	t.Cleanup(func() { _ = mgr.Close() })

	mgr.connectFn = func(ctx context.Context) (mcpSession, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestBrowserProcTreeHelperProcess$", "--", "mcp-with-grandchild", pidFile)
		proctree.ConfigureCmd(cmd)
		return mgr.connectCmdFn(ctx, cmd)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	resp, err := mgr.Execute(ctx, model.BrowserActionRequest{
		Action: "navigate",
		URL:    "https://example.com/",
	})
	if err != nil || !resp.OK {
		t.Fatalf("navigate failed: resp=%+v err=%v", resp, err)
	}

	gcPID := waitForBrowserPIDFile(t, pidFile, 5*time.Second)
	if !processAlive(gcPID) {
		t.Fatalf("expected grandchild pid %d to be alive while connected", gcPID)
	}

	if err := mgr.Close(); err != nil {
		t.Fatalf("mgr.Close: %v", err)
	}
	waitForBrowserProcessExit(t, gcPID, 3*time.Second)
}

func TestManagerFailedHandshakeTerminatesGrandchild(t *testing.T) {
	tmp := t.TempDir()
	pidFile := filepath.Join(tmp, "chrome-grandchild-hang.pid")

	mgr := NewManager(ManagerOptions{
		DataDir: filepath.Join(tmp, "data"),
	})
	t.Cleanup(func() { _ = mgr.Close() })

	mgr.connectFn = func(ctx context.Context) (mcpSession, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestBrowserProcTreeHelperProcess$", "--", "hang-handshake-with-grandchild", pidFile)
		proctree.ConfigureCmd(cmd)
		return mgr.connectCmdFn(ctx, cmd)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := mgr.Execute(ctx, model.BrowserActionRequest{
		Action: "navigate",
		URL:    "https://example.com/",
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected handshake failure error, got nil")
	}
	if elapsed > 2500*time.Millisecond {
		t.Fatalf("failed handshake took %s; expected bounded termination delay", elapsed)
	}

	gcPID := waitForBrowserPIDFile(t, pidFile, 2*time.Second)
	waitForBrowserProcessExit(t, gcPID, 3*time.Second)
}
