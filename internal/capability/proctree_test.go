package capability_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"dorothy/internal/capability"
	"dorothy/internal/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestCapabilityProcTreeHelperProcess(t *testing.T) {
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
	case "stdio-mcp-grandchild":
		if sep+2 >= len(args) {
			os.Exit(2)
		}
		pidFile := args[sep+2]
		gc := exec.Command(os.Args[0], "-test.run=^TestCapabilityProcTreeHelperProcess$", "--", "grandchild-sleep")
		if err := gc.Start(); err != nil {
			os.Exit(3)
		}
		if err := os.WriteFile(pidFile, []byte(strconv.Itoa(gc.Process.Pid)), 0o600); err != nil {
			os.Exit(4)
		}
		srv := mcp.NewServer(&mcp.Implementation{Name: "managed-stdio-mcp", Version: "1.0.0"}, nil)
		srv.AddTool(&mcp.Tool{
			Name:        "ping",
			Description: "Ping tool",
			InputSchema: map[string]any{"type": "object"},
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: `{"ok":true}`}},
			}, nil
		})
		_ = srv.Run(context.Background(), &mcp.StdioTransport{})
		os.Exit(0)

	case "stdio-mcp-hang":
		if sep+2 >= len(args) {
			os.Exit(2)
		}
		pidFile := args[sep+2]
		gc := exec.Command(os.Args[0], "-test.run=^TestCapabilityProcTreeHelperProcess$", "--", "grandchild-sleep")
		if err := gc.Start(); err != nil {
			os.Exit(3)
		}
		if err := os.WriteFile(pidFile, []byte(strconv.Itoa(gc.Process.Pid)), 0o600); err != nil {
			os.Exit(4)
		}
		time.Sleep(60 * time.Second)
		os.Exit(0)

	case "cli-grandchild-pipes":
		if sep+2 >= len(args) {
			os.Exit(2)
		}
		pidFile := args[sep+2]
		gc := exec.Command(os.Args[0], "-test.run=^TestCapabilityProcTreeHelperProcess$", "--", "grandchild-sleep")
		// Inherit stdout and stderr so a leaky single-PID kill would hang cmd.Wait on open pipes.
		gc.Stdout = os.Stdout
		gc.Stderr = os.Stderr
		if err := gc.Start(); err != nil {
			os.Exit(3)
		}
		if err := os.WriteFile(pidFile, []byte(strconv.Itoa(gc.Process.Pid)), 0o600); err != nil {
			os.Exit(4)
		}
		time.Sleep(60 * time.Second)
		os.Exit(0)

	case "cli-exit0-grandchild-pipes":
		if sep+2 >= len(args) {
			os.Exit(2)
		}
		pidFile := args[sep+2]
		gc := exec.Command(os.Args[0], "-test.run=^TestCapabilityProcTreeHelperProcess$", "--", "grandchild-sleep")
		// Inherit stdout and stderr so cmd.Wait hits WaitDelay after the direct child exits 0.
		gc.Stdout = os.Stdout
		gc.Stderr = os.Stderr
		if err := gc.Start(); err != nil {
			os.Exit(3)
		}
		if err := os.WriteFile(pidFile, []byte(strconv.Itoa(gc.Process.Pid)), 0o600); err != nil {
			os.Exit(4)
		}
		_, _ = os.Stdout.WriteString(`{"ok":true}`)
		os.Exit(0)

	case "grandchild-sleep":
		time.Sleep(60 * time.Second)
		os.Exit(0)
	}
}

func waitForCapabilityPIDFile(t *testing.T, path string, timeout time.Duration) int {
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

func waitForCapabilityProcessExit(t *testing.T, pid int, timeout time.Duration) {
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

func TestManagedStdioMCPCloseTerminatesGrandchild(t *testing.T) {
	mgr := capability.NewManager(capability.ManagerOptions{})
	t.Cleanup(func() { _ = mgr.Close() })

	pidFile := filepath.Join(t.TempDir(), "mcp-close.pid")
	_, regErr := mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:      "managed-stdio-close",
		Kind:      model.CapabilityKindMCP,
		Transport: "stdio",
		Ownership: model.OwnershipManaged,
		Enabled:   true,
		Command:   os.Args[0],
		BaseArgs:  []string{"-test.run=^TestCapabilityProcTreeHelperProcess$", "--", "stdio-mcp-grandchild", pidFile},
		Operations: []model.CapabilityOperationSpec{
			{Name: "ping", ToolName: "ping", Exposure: model.ExposureAlways},
		},
	})
	if regErr != nil {
		t.Fatalf("RegisterConnection: %v", regErr)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	health, probeErr := mgr.ProbeConnection(ctx, "managed-stdio-close")
	if probeErr != nil {
		t.Fatalf("ProbeConnection: %v", probeErr)
	}
	if !health.Connected || !health.Available {
		t.Fatalf("expected connected & available health, got %+v", health)
	}

	gcPID := waitForCapabilityPIDFile(t, pidFile, 5*time.Second)
	if !processAlive(gcPID) {
		t.Fatalf("expected grandchild pid %d to be alive before RemoveConnection", gcPID)
	}

	report, rmErr := mgr.RemoveConnection("managed-stdio-close")
	if rmErr != nil {
		t.Fatalf("RemoveConnection: %v", rmErr)
	}
	if !report.ProcessTerminated {
		t.Fatalf("expected RemoveConnection to report ProcessTerminated=true for OwnershipManaged stdio server, got %+v", report)
	}

	waitForCapabilityProcessExit(t, gcPID, 3*time.Second)
}

func TestManagedStdioMCPFailedHandshakeTerminatesGrandchild(t *testing.T) {
	mgr := capability.NewManager(capability.ManagerOptions{})
	t.Cleanup(func() { _ = mgr.Close() })

	pidFile := filepath.Join(t.TempDir(), "mcp-hang.pid")
	_, regErr := mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:      "managed-stdio-hang",
		Kind:      model.CapabilityKindMCP,
		Transport: "stdio",
		Ownership: model.OwnershipManaged,
		Enabled:   true,
		TimeoutMS: 500,
		Command:   os.Args[0],
		BaseArgs:  []string{"-test.run=^TestCapabilityProcTreeHelperProcess$", "--", "stdio-mcp-hang", pidFile},
		Operations: []model.CapabilityOperationSpec{
			{Name: "ping", ToolName: "ping", Exposure: model.ExposureAlways},
		},
	})
	if regErr != nil {
		t.Fatalf("RegisterConnection: %v", regErr)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	health, probeErr := mgr.ProbeConnection(ctx, "managed-stdio-hang")
	elapsed := time.Since(start)
	if probeErr != nil {
		t.Fatalf("ProbeConnection unexpected error: %v", probeErr)
	}
	if health.Connected || health.State != "unavailable" {
		t.Fatalf("expected unavailable health on failed handshake, got %+v", health)
	}
	if elapsed > 2500*time.Millisecond {
		t.Fatalf("failed stdio MCP handshake took %s; expected bounded termination delay", elapsed)
	}

	gcPID := waitForCapabilityPIDFile(t, pidFile, 2*time.Second)
	waitForCapabilityProcessExit(t, gcPID, 3*time.Second)
}

func TestCLITimeoutTerminatesGrandchildHoldingPipes(t *testing.T) {
	mgr := capability.NewManager(capability.ManagerOptions{})
	t.Cleanup(func() { _ = mgr.Close() })

	pidFile := filepath.Join(t.TempDir(), "cli-timeout.pid")
	_, regErr := mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:      "cli-timeout-tree",
		Kind:      model.CapabilityKindCLI,
		Ownership: model.OwnershipManaged,
		Enabled:   true,
		TimeoutMS: 300,
		Command:   os.Args[0],
		BaseArgs:  []string{"-test.run=^TestCapabilityProcTreeHelperProcess$", "--", "cli-grandchild-pipes", pidFile},
		Operations: []model.CapabilityOperationSpec{
			{Name: "run", Exposure: model.ExposureAlways},
		},
	})
	if regErr != nil {
		t.Fatalf("RegisterConnection: %v", regErr)
	}

	start := time.Now()
	res, invErr := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{
		Connection: "cli-timeout-tree",
		Operation:  "run",
	})
	elapsed := time.Since(start)
	if invErr != nil {
		t.Fatalf("Invoke unexpected domain error: %v", invErr)
	}
	if res.State != model.CapabilityStateUnknown || res.ErrorCode != "timeout" {
		t.Fatalf("expected timeout unknown result, got %+v", res)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("CLI timeout took %s; expected bounded return within WaitDelay", elapsed)
	}

	gcPID := waitForCapabilityPIDFile(t, pidFile, 2*time.Second)
	waitForCapabilityProcessExit(t, gcPID, 3*time.Second)
}

func TestCLIExitZeroWithGrandchildHoldingPipesSucceeds(t *testing.T) {
	mgr := capability.NewManager(capability.ManagerOptions{})
	t.Cleanup(func() { _ = mgr.Close() })

	pidFile := filepath.Join(t.TempDir(), "cli-exit0.pid")
	_, regErr := mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:      "cli-exit0-tree",
		Kind:      model.CapabilityKindCLI,
		Ownership: model.OwnershipManaged,
		Enabled:   true,
		TimeoutMS: 5000,
		Command:   os.Args[0],
		BaseArgs:  []string{"-test.run=^TestCapabilityProcTreeHelperProcess$", "--", "cli-exit0-grandchild-pipes", pidFile},
		Operations: []model.CapabilityOperationSpec{
			{Name: "run", Exposure: model.ExposureAlways},
		},
	})
	if regErr != nil {
		t.Fatalf("RegisterConnection: %v", regErr)
	}

	start := time.Now()
	res, invErr := mgr.Invoke(context.Background(), model.CapabilityInvokeRequest{
		Connection: "cli-exit0-tree",
		Operation:  "run",
	})
	elapsed := time.Since(start)
	if invErr != nil {
		t.Fatalf("Invoke unexpected domain error: %v", invErr)
	}
	if res.State != model.CapabilityStateOK || res.ErrorCode != "" {
		t.Fatalf("expected ok result when direct child exited 0 and grandchild held pipes, got %+v", res)
	}
	if res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("expected exit code 0, got %+v", res.ExitCode)
	}
	if okVal, _ := res.Structured["ok"].(bool); !okVal {
		t.Fatalf("expected parsed stdout payload ok=true, got %+v", res.Structured)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("CLI exit-0 with grandchild holding pipes took %s; expected bounded return within WaitDelay", elapsed)
	}

	gcPID := waitForCapabilityPIDFile(t, pidFile, 2*time.Second)
	waitForCapabilityProcessExit(t, gcPID, 3*time.Second)
}
