package cli

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dorothy/internal/model"
)

func TestBatchReflexAndTaskCLICommands(t *testing.T) {
	const tok = "cli-p211-tok"
	srv, reqs := startTestIPCServer(t, tok, func(w http.ResponseWriter, r *http.Request, rec recordedReq) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/reflex/run":
			var req model.TemporaryReflexRequest
			if err := json.Unmarshal(rec.Body, &req); err != nil {
				t.Fatalf("decode TemporaryReflexRequest: %v", err)
			}
			if req.RequestID == "req-batch-1" && req.Budget.MaxOutputBytes != 32768 {
				t.Errorf("missing byte budget: %+v", req.Budget)
			}
			status := model.ReflexRunSucceeded
			stepStatus := model.ReflexStepSucceeded
			if req.DryRun {
				status = model.ReflexRunDryRun
				stepStatus = model.ReflexStepDryRun
			}
			steps := make([]model.ReflexStepReceipt, len(req.Steps))
			for i, st := range req.Steps {
				op, _ := st.ResolvedOp()
				steps[i] = model.ReflexStepReceipt{
					ID:     st.ID,
					Index:  i,
					Kind:   st.ResolvedKind(),
					Op:     op,
					Status: stepStatus,
					Source: "cli",
				}
			}
			_ = json.NewEncoder(w).Encode(model.TemporaryReflexResult{
				RequestID:   req.RequestID,
				RunID:       "run-0001",
				Mode:        req.Mode,
				Persistent:  false,
				Scheduled:   false,
				DryRun:      req.DryRun,
				Status:      status,
				ErrorPolicy: req.ErrorPolicy,
				Source:      "cli",
				Steps:       steps,
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v1/reflex/runs/req-cli-1":
			_ = json.NewEncoder(w).Encode(model.TemporaryReflexResult{
				RequestID:  "req-cli-1",
				RunID:      "run-0001",
				Mode:       model.ReflexModePTC,
				Persistent: false,
				Scheduled:  false,
				Replayed:   true,
				Status:     model.ReflexRunSucceeded,
				Source:     "cli",
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks":
			if r.URL.Query().Get("workspace") != "proj-dorothy" || r.URL.Query().Get("status") != "failed" || r.URL.Query().Get("page") != "2" || r.URL.Query().Get("page_size") != "50" {
				t.Fatalf("unexpected task list query: %s", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(model.TaskListResponse{
				Items:    []model.ManagedTask{{ID: "t-1", Workspace: "proj-dorothy", Status: "failed"}},
				Page:     2,
				PageSize: 50,
				Total:    1,
				HasMore:  false,
			})

		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	})

	t.Setenv("DORO_ADDR", srv.URL)
	t.Setenv("DORO_TOKEN", tok)

	// 1. doro batch --json-stdin with bare JSON array (operations.md syntax) + --request-id + --continue-independent
	arrayInput := `[
		{"id": "tasks", "op": "task.list"},
		{"id": "reminders", "op": "reminder.list"}
	]`
	code, out, errOut := runCLI(t, arrayInput, "batch", "--json-stdin", "--request-id", "req-batch-1", "--continue-independent", "--max-output-bytes", "32768")
	if code != 0 {
		t.Fatalf("doro batch failed: code=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, `"mode": "batch"`) || !strings.Contains(out, `"request_id": "req-batch-1"`) || !strings.Contains(out, `"error_policy": "continue_independent"`) {
		t.Fatalf("unexpected doro batch output: %s", out)
	}

	// 2. doro reflex run --file <path> with quotes/escapes preserved verbatim + --dry-run
	planFile := filepath.Join(t.TempDir(), "ptc_plan.json")
	planJSON := `{
		"request_id": "req-cli-1",
		"steps": [
			{"id": "fetch", "op": "task.list", "paginate": {"page_size": 100, "max_pages": 10}},
			{"id": "sum", "kind": "transform", "transform": {"from": "fetch", "filter": {"field": "status", "op": "eq", "value": "failed"}, "group_by": "failure_reason", "summary_only": true}}
		]
	}`
	if err := os.WriteFile(planFile, []byte(planJSON), 0o600); err != nil {
		t.Fatalf("write plan file: %v", err)
	}
	code, out, errOut = runCLI(t, "", "reflex", "run", "--file", planFile, "--dry-run", "--timeout-ms", "5000", "--max-steps", "16")
	if code != 0 {
		t.Fatalf("doro reflex run --file failed: code=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, `"mode": "ptc"`) || !strings.Contains(out, `"dry_run": true`) || !strings.Contains(out, `"status": "dry_run"`) {
		t.Fatalf("unexpected doro reflex run output: %s", out)
	}

	// 3. doro reflex status --request-id req-cli-1
	code, out, errOut = runCLI(t, "", "reflex", "status", "--request-id", "req-cli-1")
	if code != 0 {
		t.Fatalf("doro reflex status failed: code=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, `"replayed": true`) || !strings.Contains(out, `"persistent": false`) {
		t.Fatalf("unexpected doro reflex status output: %s", out)
	}

	// 4. doro task list --workspace proj-dorothy --status failed --page 2 --page-size 50
	code, out, errOut = runCLI(t, "", "task", "list", "--workspace", "proj-dorothy", "--status", "failed", "--page", "2", "--page-size", "50")
	if code != 0 {
		t.Fatalf("doro task list failed: code=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, `"id": "t-1"`) {
		t.Fatalf("unexpected doro task list output: %s", out)
	}

	// 5. Usage errors on missing input or invalid flags
	code, _, errOut = runCLI(t, "", "batch")
	if code != 2 || !strings.Contains(errOut, "is required") {
		t.Fatalf("expected exit 2 on missing batch input, got code=%d err=%s", code, errOut)
	}
	code, _, errOut = runCLI(t, "", "reflex")
	if code != 2 {
		t.Fatalf("expected exit 2 on bare reflex command, got code=%d err=%s", code, errOut)
	}

	if len(*reqs) != 4 {
		t.Fatalf("expected 4 HTTP requests, got %d", len(*reqs))
	}
}
