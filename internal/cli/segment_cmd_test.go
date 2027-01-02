package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"fmt"
	"sync/atomic"

	"dorothy/internal/acpclient"
	"dorothy/internal/core"
	"dorothy/internal/model"
)

func TestSegmentCLI_EndToEndAndV270RestrictedShell(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	var cliSessSeq atomic.Int32
	eng, err := core.NewEngine(core.EngineOptions{
		Config: cfg,
		NewACPClient: func() acpclient.SessionRunner {
			return &cliFakeACPRunner{seq: &cliSessSeq}
		},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	info := eng.IPCInfo()
	runCLI := func(args ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		code := Run(args, nil, &out, &errBuf)
		return code, out.String(), errBuf.String()
	}

	// 1. dorothy segment list & tree
	code, stdout, stderr := runCLI("--addr", info.Addr, "--token", info.Token, "segment", "tree")
	if code != 0 {
		t.Fatalf("segment tree failed (%d): %s", code, stderr)
	}
	var listResp model.SegmentListResponse
	if err := json.Unmarshal([]byte(stdout), &listResp); err != nil {
		t.Fatalf("decode segment tree: %v (raw=%s)", err, stdout)
	}
	if len(listResp.Branches) < 2 || len(listResp.Tree) == 0 {
		t.Fatalf("expected main + dream branches and tree root, got %+v", listResp)
	}

	// 2. dorothy segment fork -> dorothy segment steer -> dorothy segment takeover -> dorothy segment message -> dorothy segment release
	ws, _, err := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: t.TempDir(), Name: "cli-ws"})
	if err != nil {
		t.Fatal(err)
	}
	task := eng.RegisterTask(model.ManagedTask{ID: "task-cli-1", Workspace: ws.ID, Title: "CLI segment workflow"})

	code, stdout, stderr = runCLI(
		"--addr", info.Addr, "--token", info.Token, "--workspace", ws.ID,
		"segment", "fork", "--branch", "refs/tasks/cli-work", "--role", "task",
		"--task", task.ID, "--brief", "Forked via dorothy CLI",
	)
	if code != 0 {
		t.Fatalf("segment fork failed (%d): %s", code, stderr)
	}
	var forkResp model.SegmentForkResponse
	if err := json.Unmarshal([]byte(stdout), &forkResp); err != nil {
		t.Fatalf("decode fork: %v", err)
	}
	segID := forkResp.Segment.SegmentID

	// Soft steer via CLI
	code, stdout, stderr = runCLI(
		"--addr", info.Addr, "--token", info.Token,
		"segment", "steer", "--segment", segID, "--text", "Add edge-case test",
	)
	if code != 0 || !strings.Contains(stdout, `"mode": "soft"`) {
		t.Fatalf("segment steer failed (%d): stdout=%s stderr=%s", code, stdout, stderr)
	}

	// Consume steers so seal can later proceed, then test takeover -> message -> release via CLI.
	if _, _, err := eng.ConsumeSegmentSteers(segID); err != nil {
		t.Fatalf("ConsumeSegmentSteers: %v", err)
	}

	code, stdout, stderr = runCLI(
		"--addr", info.Addr, "--token", info.Token, "--expected-version", "1",
		"segment", "takeover", "--segment", segID, "--reason", "master CLI takeover",
	)
	if code != 0 || !strings.Contains(stdout, `"taken_over": true`) {
		t.Fatalf("segment takeover failed (%d): stdout=%s stderr=%s", code, stdout, stderr)
	}

	code, stdout, stderr = runCLI(
		"--addr", info.Addr, "--token", info.Token, "--expected-version", "2",
		"segment", "message", "--segment", segID, "--text", "Keep CLI JSON deterministic",
	)
	if code != 0 || !strings.Contains(stdout, `"speaker": "master"`) {
		t.Fatalf("segment message failed (%d): stdout=%s stderr=%s", code, stdout, stderr)
	}

	code, stdout, stderr = runCLI(
		"--addr", info.Addr, "--token", info.Token, "--expected-version", "2",
		"segment", "release", "--segment", segID,
	)
	if code != 0 || !strings.Contains(stdout, "Keep CLI JSON deterministic") {
		t.Fatalf("segment release failed (%d): stdout=%s stderr=%s", code, stdout, stderr)
	}

	// Read segment via `dorothy history read --segment <id>`
	code, stdout, stderr = runCLI("--addr", info.Addr, "--token", info.Token, "history", "read", "--segment", segID)
	if code != 0 || !strings.Contains(stdout, "Keep CLI JSON deterministic") {
		t.Fatalf("history read --segment failed (%d): stdout=%s stderr=%s", code, stdout, stderr)
	}

	// 3. V2-70: Restricted CLI shell invocation without token refuses ipc.json fallback,
	// rejects spoofed caller/segment, and rejects post-seal reused attempt token!
	taskGrant, err := eng.Auth().IssueSegmentAttempt(segID, "att-cli-1", forkResp.Scope)
	if err != nil {
		t.Fatalf("IssueSegmentAttempt: %v", err)
	}

	t.Setenv(model.RestrictedCallerEnv, "1")
	t.Setenv("DOROTHY_ADDR", info.Addr)
	t.Setenv("DOROTHY_TOKEN", "")
	t.Setenv("DOROTHY_HOME", dir)
	code, stdout, _ = runCLI("--data-dir", dir, "history", "read", "--segment", segID)
	if code == 0 {
		t.Fatalf("restricted CLI without token unexpectedly succeeded: %s", stdout)
	}

	code, _, stderr = runCLI("--restricted", "--addr", info.Addr, "--token", taskGrant.Token, "--as-caller", "owner_client", "history", "read", "--segment", segID)
	if code == 0 || !strings.Contains(stderr, "identity_spoof_rejected") {
		t.Fatalf("expected identity_spoof_rejected, code=%d stderr=%s", code, stderr)
	}

	// Seal and merge via CLI, then verify taskGrant token is immediately rejected!
	code, _, stderr = runCLI("--addr", info.Addr, "--token", info.Token, "segment", "seal", "--segment", segID, "--summary", "CLI task done")
	if code != 0 {
		t.Fatalf("segment seal failed (%d): %s", code, stderr)
	}
	code, _, stderr = runCLI("--addr", info.Addr, "--token", info.Token, "segment", "merge", "--segment", segID, "--target", "main")
	if code != 0 {
		t.Fatalf("segment merge failed (%d): %s", code, stderr)
	}

	code, _, stderr = runCLI("--restricted", "--addr", info.Addr, "--token", taskGrant.Token, "task", "report", "--id", task.ID, "--note", "post-seal attempt")
	if code == 0 || !strings.Contains(stderr, "segment_sealed") {
		t.Fatalf("expected segment_sealed after seal, code=%d stderr=%s", code, stderr)
	}
}

type cliFakeACPRunner struct {
	seq   *atomic.Int32
	alive atomic.Bool
}

func (r *cliFakeACPRunner) Start(ctx context.Context, opts acpclient.StartOptions) error {
	r.alive.Store(true)
	return nil
}
func (r *cliFakeACPRunner) NewSession(ctx context.Context, cwd, modelID, effort string) (string, error) {
	return fmt.Sprintf("cli-sess-%d", r.seq.Add(1)), nil
}
func (r *cliFakeACPRunner) RestoreSession(ctx context.Context, sessionID, cwd, modelID, effort string) (string, error) {
	return "", acpclient.ErrRestoreUnsupported
}
func (r *cliFakeACPRunner) Prompt(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
	if onEvent != nil {
		onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "ok"})
	}
	return "end_turn", nil
}
func (r *cliFakeACPRunner) Cancel(ctx context.Context, sessionID string) error { return nil }
func (r *cliFakeACPRunner) Capabilities() acpclient.Capabilities               { return acpclient.Capabilities{} }
func (r *cliFakeACPRunner) Alive() bool                                        { return r.alive.Load() }
func (r *cliFakeACPRunner) Close() error                                       { r.alive.Store(false); return nil }
