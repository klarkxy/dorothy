package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"dorothy/internal/core"
	"dorothy/internal/deepui"
	"dorothy/internal/model"
)

func TestGV06CLIViewBindAndRefreshOverHTTP(t *testing.T) {
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false

	eng, err := core.NewEngine(core.EngineOptions{
		Config:         cfg,
		Now:            func() time.Time { return now },
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	// Seed 2 failed tasks in ws-cli and 1 in ws-other.
	eng.RegisterTask(model.ManagedTask{ID: "t-cli-1", Workspace: "ws-cli", Title: "CLI Fail 1", Status: "failed", FailureReason: "测试失败", Version: 1, UpdatedAt: now.Add(-time.Hour)})
	eng.RegisterTask(model.ManagedTask{ID: "t-cli-2", Workspace: "ws-cli", Title: "CLI Fail 2", Status: "failed", FailureReason: "", Version: 1, UpdatedAt: now.Add(-2 * time.Hour)})
	eng.RegisterTask(model.ManagedTask{ID: "t-cli-3", Workspace: "ws-other", Title: "Other WS", Status: "failed", FailureReason: "测试失败", Version: 1, UpdatedAt: now.Add(-time.Hour)})

	info := eng.IPCInfo()
	if info.Addr == "" || info.Token == "" {
		t.Fatalf("expected live IPC info")
	}

	// 1. Verify `dorothy actions` exposes view.bind and view.refresh.
	var actOut, actErr bytes.Buffer
	code := Run([]string{"--addr", info.Addr, "--token", info.Token, "actions"}, nil, &actOut, &actErr)
	if code != 0 || !strings.Contains(actOut.String(), `"view.bind"`) || !strings.Contains(actOut.String(), `"view.refresh"`) {
		t.Fatalf("expected view.bind and view.refresh in `dorothy actions`, code=%d err=%s", code, actErr.String())
	}

	// 2. Run temporary reflex via `dorothy reflex run` over HTTP IPC!
	planJSON := `{
		"mode": "ptc",
		"workspace": "ws-cli",
		"return_steps": ["summarize_tasks"],
		"steps": [
			{"id": "fetch_tasks", "op": "task.list", "workspace": "ws-cli", "params": {"workspace": "ws-cli", "status": "failed"}, "paginate": {"page_size": 50, "max_pages": 5}},
			{"id": "summarize_tasks", "kind": "transform", "depends_on": ["fetch_tasks"], "transform": {"from": "fetch_tasks", "group_by": "failure_reason", "select_fields": ["id", "title", "workspace", "status", "failure_reason", "version", "updated_at"]}}
		]
	}`
	var runOut, runErr bytes.Buffer
	code = Run([]string{"--addr", info.Addr, "--token", info.Token, "--workspace", "ws-cli", "reflex", "run", "--json-stdin"}, strings.NewReader(planJSON), &runOut, &runErr)
	if code != 0 {
		t.Fatalf("dorothy reflex run failed (code=%d): %s", code, runErr.String())
	}
	var reflexRes model.TemporaryReflexResult
	if err := json.Unmarshal(runOut.Bytes(), &reflexRes); err != nil {
		t.Fatalf("decode reflex result: %v (%s)", err, runOut.String())
	}

	// 3. Call `dorothy view bind` over HTTP IPC using the verified execution ID!
	mainSegID := eng.Snapshot().Segment.SegmentID
	if mainSegID == "" {
		t.Fatalf("expected active main segment id in snapshot")
	}
	var bindOut, bindErr bytes.Buffer
	code = Run([]string{
		"--addr", info.Addr, "--token", info.Token, "--workspace", "ws-cli",
		"view", "bind",
		"--execution", reflexRes.RunID,
		"--step", "summarize_tasks",
		"--segment", mainSegID,
		"--block", "dv-cli-0",
		"--fields", "id,title,status,failure_reason,updated_at",
		"--window-days", "7",
		"--group-by", "failure_reason",
	}, nil, &bindOut, &bindErr)
	if code != 0 {
		t.Fatalf("dorothy view bind failed (code=%d): %s", code, bindErr.String())
	}
	var bindResp model.ViewBindActionResponse
	if err := json.Unmarshal(bindOut.Bytes(), &bindResp); err != nil {
		t.Fatalf("decode view bind response: %v (%s)", err, bindOut.String())
	}
	if !bindResp.SingleUse || bindResp.Coverage.MatchedRecords != 2 || bindResp.Coverage.UnknownCount != 1 {
		t.Fatalf("unexpected bind response: %+v", bindResp)
	}

	// 4. Host consumes single-use binding ticket once to finalize the GeneratedView.
	src := `title = "CLI 失败任务"
root = Stack([tasks])
tasks = Table([Col("id", "ID"), Col("title", "标题"), Col("failure_reason", "原因")], [["t-cli-1", "CLI Fail 1", "测试失败"]], {sortable: true})`
	layout := deepui.Project(src, deepui.ProjectOptions{SchemaVersion: model.GeneratedViewSchemaVersion})
	created, err := eng.BindFinalizedGeneratedView(context.Background(), model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "ui"}, core.FinalizeBoundGeneratedViewRequest{
		SourceKey: model.GeneratedViewSourceKey{
			WorkspaceID: "ws-cli", SegmentID: mainSegID, MessageID: mainSegID + "#001", BlockID: "dv-cli-0",
		},
		TicketID:  bindResp.TicketID,
		RawSource: src,
		Layout:    layout,
	})
	if err != nil {
		t.Fatalf("BindFinalizedGeneratedView: %v", err)
	}

	// 5. Add a 3rd failed task and run `dorothy view refresh` over HTTP IPC!
	eng.RegisterTask(model.ManagedTask{ID: "t-cli-4", Workspace: "ws-cli", Title: "CLI Fail 4", Status: "failed", FailureReason: "测试失败", Version: 1, UpdatedAt: now})
	var refOut, refErr bytes.Buffer
	code = Run([]string{
		"--addr", info.Addr, "--token", info.Token, "--workspace", "ws-cli", "--request-id", "cli-ref-1",
		"view", "refresh",
		"--id", created.Definition.DefinitionID,
		"--segment", mainSegID,
		"--generation", "1",
	}, nil, &refOut, &refErr)
	if code != 0 {
		t.Fatalf("dorothy view refresh failed (code=%d): %s", code, refErr.String())
	}
	var refResp model.GeneratedViewRefreshResponse
	if err := json.Unmarshal(refOut.Bytes(), &refResp); err != nil {
		t.Fatalf("decode view refresh response: %v (%s)", err, refOut.String())
	}
	if refResp.Status != model.RefreshStatusVerified || refResp.Snapshot == nil || len(refResp.Snapshot.ProjectedRows) != 3 {
		t.Fatalf("unexpected CLI refresh response: %+v", refResp)
	}
	if refResp.ModelTurns != 0 || refResp.PersistentRulesCreated != 0 || refResp.BackgroundPollingEnabled {
		t.Fatalf("CLI refresh violated model-free / ephemeral invariants: %+v", refResp)
	}
}
