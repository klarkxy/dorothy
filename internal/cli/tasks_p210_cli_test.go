package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dorothy/internal/model"
)

func TestP210_TaskCLICommandsAttemptsRetryTakeoverVerifyCancel(t *testing.T) {
	var lastMethod, lastPath string
	var lastBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastPath = r.URL.Path
		lastBody = nil
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&lastBody)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":     true,
			"method": r.Method,
			"path":   r.URL.Path,
		})
	}))
	defer srv.Close()

	globalFlags := []string{"--addr", srv.URL, "--token", "test-tok"}

	run := func(cmdArgs ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		args := append(append([]string(nil), cmdArgs...), globalFlags...)
		code := Run(args, strings.NewReader(""), &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}

	// 1. dorothy task attempts --id task-001
	if code, _, stderr := run("task", "attempts", "--id", "task-001"); code != 0 {
		t.Fatalf("task attempts failed (%d): %s", code, stderr)
	}
	if lastMethod != http.MethodGet || lastPath != "/v1/tasks/task-001/attempts" {
		t.Fatalf("unexpected attempts call: %s %s", lastMethod, lastPath)
	}

	// 2. dorothy task retry --id task-001 --error "503 temporarily unavailable" --retry-after 5
	if code, _, stderr := run("task", "retry", "--id", "task-001", "--error", "503 temporarily unavailable", "--retry-after", "5"); code != 0 {
		t.Fatalf("task retry failed (%d): %s", code, stderr)
	}
	if lastMethod != http.MethodPost || lastPath != "/v1/tasks/task-001/retry" {
		t.Fatalf("unexpected retry call: %s %s", lastMethod, lastPath)
	}
	if lastBody["error_text"] != "503 temporarily unavailable" {
		t.Fatalf("expected error_text forwarded, got %+v", lastBody)
	}

	// 3. dorothy task takeover --id task-001 --harness b-cli --model Neon --worktree wt-2 --reason quota_exhausted
	if code, _, stderr := run("task", "takeover", "--id", "task-001", "--harness", "b-cli", "--model", "Neon", "--worktree", "wt-2", "--reason", "quota_exhausted"); code != 0 {
		t.Fatalf("task takeover failed (%d): %s", code, stderr)
	}
	if lastMethod != http.MethodPost || lastPath != "/v1/tasks/task-001/takeover" {
		t.Fatalf("unexpected takeover call: %s %s", lastMethod, lastPath)
	}
	if lastBody["target_harness"] != "b-cli" || lastBody["target_model"] != "Neon" || lastBody["worktree_path"] != "wt-2" {
		t.Fatalf("unexpected takeover body: %+v", lastBody)
	}

	// 4. dorothy task verify --id task-001 --op op-pr-1 --status verified_created --result-ref PR#101 --local-stopped
	if code, _, stderr := run("task", "verify", "--id", "task-001", "--op", "op-pr-1", "--status", string(model.PendingOpVerifiedCreated), "--result-ref", "PR#101", "--local-stopped"); code != 0 {
		t.Fatalf("task verify failed (%d): %s", code, stderr)
	}
	if lastMethod != http.MethodPost || lastPath != "/v1/tasks/task-001/verify" {
		t.Fatalf("unexpected verify call: %s %s", lastMethod, lastPath)
	}
	if lastBody["op_id"] != "op-pr-1" || lastBody["result_ref"] != "PR#101" || lastBody["local_process_stopped"] != true {
		t.Fatalf("unexpected verify body: %+v", lastBody)
	}

	// 5. dorothy task cancel --id task-001 --reason owner_abort --expected-version 3
	if code, _, stderr := run("task", "cancel", "--id", "task-001", "--reason", "owner_abort", "--expected-version", "3"); code != 0 {
		t.Fatalf("task cancel failed (%d): %s", code, stderr)
	}
	if lastMethod != http.MethodPost || lastPath != "/v1/tasks/task-001/cancel" {
		t.Fatalf("unexpected cancel call: %s %s", lastMethod, lastPath)
	}
	if lastBody["reason"] != "owner_abort" {
		t.Fatalf("unexpected cancel body: %+v", lastBody)
	}
}
