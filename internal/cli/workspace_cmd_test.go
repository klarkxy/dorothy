package cli_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dorothy/internal/cli"
	"dorothy/internal/core"
	"dorothy/internal/model"
)

func runDorothy(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := cli.Run(args, strings.NewReader(""), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestCLIWorkspaceTaskIdempotencyVersionConflictAndEvents(t *testing.T) {
	dataDir := t.TempDir()
	eng, _, err := core.StartLocal(t.Context(), core.LocalOptions{
		DataDir:    dataDir,
		Standalone: true,
		OwnerToken: strings.Repeat("7", 64),
	})
	if err != nil {
		t.Fatalf("StartLocal: %v", err)
	}
	defer func() { _ = eng.Close() }()

	base := t.TempDir()
	projA := filepath.Join(base, "dir-a", "service")
	projB := filepath.Join(base, "dir-b", "service")
	_ = os.MkdirAll(projA, 0o755)
	_ = os.MkdirAll(projB, 0o755)

	// 1. Implicit workspace creation via task create + idempotent retry via --client-id/--request-id.
	code, out1, errOut := runDorothy(t,
		"--data-dir", dataDir,
		"--client-id", "cli-a",
		"--request-id", "req-t1",
		"task", "create", "--title", "Add health endpoint", "--path", projA,
	)
	if code != 0 {
		t.Fatalf("task create 1 failed (%d): stderr=%s", code, errOut)
	}
	var task1 model.ManagedTask
	if err := json.Unmarshal([]byte(out1), &task1); err != nil {
		t.Fatalf("decode task1: %v", err)
	}

	code, out2, errOut := runDorothy(t,
		"--data-dir", dataDir,
		"--client-id", "cli-a",
		"--request-id", "req-t1",
		"task", "create", "--title", "Add health endpoint", "--path", projA,
	)
	if code != 0 {
		t.Fatalf("task create retry failed (%d): stderr=%s", code, errOut)
	}
	var task1Replay model.ManagedTask
	_ = json.Unmarshal([]byte(out2), &task1Replay)
	if task1Replay.ID != task1.ID {
		t.Fatalf("idempotent CLI retry created a second task: %q vs %q", task1.ID, task1Replay.ID)
	}

	// 2. Second same-name project gets a distinct workspace ID.
	code, outB, errOut := runDorothy(t, "--data-dir", dataDir, "workspace", "resolve", "--path", projB)
	if code != 0 {
		t.Fatalf("workspace resolve B failed (%d): %s", code, errOut)
	}
	var wsB model.Workspace
	_ = json.Unmarshal([]byte(outB), &wsB)
	if wsB.ID == "" || wsB.ID == task1.Workspace {
		t.Fatalf("same-name projects collided: task1.Workspace=%q wsB=%+v", task1.Workspace, wsB)
	}

	// 3. Optimistic version check on task update: v1 succeeds (-> v2), stale v1 fails with version_conflict.
	code, updOut, errOut := runDorothy(t,
		"--data-dir", dataDir,
		"--expected-version", "1",
		"task", "update", "--id", task1.ID, "--note", "CLI-A updated",
	)
	if code != 0 {
		t.Fatalf("task update v1 failed (%d): %s", code, errOut)
	}
	var updated model.ManagedTask
	_ = json.Unmarshal([]byte(updOut), &updated)
	if updated.Version != 2 {
		t.Fatalf("expected version 2, got %+v", updated)
	}

	code, _, conflictErr := runDorothy(t,
		"--data-dir", dataDir,
		"--expected-version", "1",
		"task", "update", "--id", task1.ID, "--note", "CLI-B stale",
	)
	if code == 0 || !strings.Contains(conflictErr, "version_conflict") {
		t.Fatalf("expected version_conflict failure, got code=%d stderr=%s", code, conflictErr)
	}

	// 4. Cursor event replay, branch list, and client list commands work over IPC.
	code, evOut, errOut := runDorothy(t, "--data-dir", dataDir, "events", "--after-seq", "0")
	if code != 0 {
		t.Fatalf("events failed (%d): %s", code, errOut)
	}
	var replay model.EventReplayResponse
	if err := json.Unmarshal([]byte(evOut), &replay); err != nil || len(replay.Events) == 0 {
		t.Fatalf("unexpected events replay: %+v err=%v", replay, err)
	}

	code, brOut, errOut := runDorothy(t, "--data-dir", dataDir, "branch", "list")
	if code != 0 || !strings.Contains(brOut, `"main"`) {
		t.Fatalf("branch list failed (%d): out=%s err=%s", code, brOut, errOut)
	}

	code, clOut, errOut := runDorothy(t, "--data-dir", dataDir, "clients")
	if code != 0 || !strings.Contains(clOut, `"instance_id"`) {
		t.Fatalf("clients failed (%d): out=%s err=%s", code, clOut, errOut)
	}

	// 5. Help text advertises P2-06 global flags and subcommands.
	code, helpOut, errOut := runDorothy(t, "--help")
	if code != 0 {
		t.Fatalf("--help failed (%d): %s", code, errOut)
	}
	for _, want := range []string{
		"--client-id", "--request-id", "--expected-version",
		"dorothy workspace resolve", "dorothy task create", "dorothy branch list",
		"dorothy events", "dorothy clients", "dorothy notifications ack",
	} {
		if !strings.Contains(helpOut, want) {
			t.Errorf("dorothy --help missing %q", want)
		}
	}
}
