package core

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"dorothy/internal/model"
)

func TestP213_Round2ReviewRegressions(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   newFakeACPFactory().New,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ctx := context.Background()
	regConn := func(name, workspace string) {
		_, err := eng.Capabilities().RegisterConnection(model.CapabilityConnectionConfig{
			Name:      name,
			Kind:      model.CapabilityKindMCP,
			Transport: "in_memory",
			Ownership: model.OwnershipExternal,
			Enabled:   true,
			Workspace: workspace,
			Operations: []model.CapabilityOperationSpec{{
				Name:     "op",
				ToolName: "op",
			}},
		})
		if err != nil {
			t.Fatalf("RegisterConnection(%s): %v", name, err)
		}
	}
	regConn("conn-a", "proj-a")
	regConn("conn-b", "proj-b")
	regConn("global-conn", "")

	scope := model.DefaultSegmentScope(model.SegmentRoleBranch, "proj-a", "")
	scope.AllowedActions = []model.ActionName{model.ActionAppRevoke, model.ActionAppInvoke}
	grant, err := eng.Auth().IssueSegmentAttempt("seg-branch-a", "att-r2", scope)
	if err != nil {
		t.Fatalf("IssueSegmentAttempt: %v", err)
	}
	branchA := model.CallerIdentity{
		Kind:      model.CallerSegmentAttempt,
		SegmentID: grant.SegmentID,
		AttemptID: grant.AttemptID,
		Scope:     scope,
	}

	// Slashless target_id for cross-workspace conn-b must be denied.
	if _, err := eng.ExecuteAction(ctx, branchA, model.ActionInvokeRequest{
		Action:   model.ActionAppRevoke,
		TargetID: "conn-b",
	}); err == nil || err.Code != "workspace_out_of_scope" {
		t.Fatalf("expected workspace_out_of_scope for slashless conn-b revoke, got %v", err)
	}

	// Slashless target_id for unbound global-conn must be denied for project-restricted caller.
	if _, err := eng.ExecuteAction(ctx, branchA, model.ActionInvokeRequest{
		Action:   model.ActionAppRevoke,
		TargetID: "global-conn",
	}); err == nil || err.Code != "workspace_out_of_scope" {
		t.Fatalf("expected workspace_out_of_scope for slashless global-conn revoke, got %v", err)
	}

	// Slashless target_id with mismatched params.connection must return target_mismatch.
	if _, err := eng.ExecuteAction(ctx, branchA, model.ActionInvokeRequest{
		Action:   model.ActionAppRevoke,
		TargetID: "conn-a",
		Params:   json.RawMessage(`{"connection":"conn-b"}`),
	}); err == nil || err.Code != "target_mismatch" {
		t.Fatalf("expected target_mismatch for slashless target_id vs params.connection, got %v", err)
	}
}

func TestP213_ReflexPreAuthorizeCapabilityParity(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   newFakeACPFactory().New,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Attach deterministic in-memory MCP server for conn-a so app.invoke succeeds end-to-end.
	srv := mcp.NewServer(&mcp.Implementation{Name: "r2-test-mcp", Version: "1.0.0"}, nil)
	srv.AddTool(&mcp.Tool{
		Name:        "op",
		Description: "Test operation",
		InputSchema: map[string]any{"type": "object"},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: `{"ok":true}`}},
		}, nil
	})
	eng.Capabilities().RegisterInMemoryTransport("conn-a", func(ctx context.Context) (mcp.Transport, error) {
		cTr, sTr := mcp.NewInMemoryTransports()
		if _, err := srv.Connect(ctx, sTr, nil); err != nil {
			return nil, err
		}
		return cTr, nil
	})

	regConn := func(name, workspace string) {
		_, err := eng.Capabilities().RegisterConnection(model.CapabilityConnectionConfig{
			Name:      name,
			Kind:      model.CapabilityKindMCP,
			Transport: "in_memory",
			Ownership: model.OwnershipExternal,
			Enabled:   true,
			Workspace: workspace,
			Operations: []model.CapabilityOperationSpec{{
				Name:     "op",
				ToolName: "op",
				Exposure: model.ExposureAlways,
			}},
		})
		if err != nil {
			t.Fatalf("RegisterConnection(%s): %v", name, err)
		}
	}
	regConn("conn-a", "proj-a")
	regConn("conn-b", "proj-b")
	regConn("global-conn", "")

	ctx := context.Background()

	// (a) Connection-level AllowedObjects ("conn-a") must permit op-level target ("conn-a/op")
	// in Batch/PTC ExecuteTemporaryReflex (both dry_run and live execution).
	viewGrant, err := eng.Auth().IssueViewGrant("view-conn-a", "proj-a", []model.ActionName{model.ActionAppInvoke}, []string{"conn-a"})
	if err != nil {
		t.Fatalf("IssueViewGrant: %v", err)
	}
	appView := viewGrant.Identity

	dryRes, execErr := eng.ExecuteTemporaryReflex(ctx, appView, model.TemporaryReflexRequest{
		Mode:   model.ReflexModeBatch,
		DryRun: true,
		Steps: []model.ReflexStep{{
			ID:       "s1",
			Op:       model.ActionAppInvoke,
			TargetID: "conn-a/op",
		}},
	})
	if execErr != nil {
		t.Fatalf("unexpected dry-run error for connection-level grant: %v", execErr)
	}
	if dryRes.Status != model.ReflexRunDryRun || len(dryRes.Steps) != 1 || dryRes.Steps[0].Status != model.ReflexStepDryRun {
		t.Fatalf("expected dry-run success for connection-level AllowedObjects, got status=%s receipts=%+v", dryRes.Status, dryRes.Steps)
	}

	liveRes, execErr := eng.ExecuteTemporaryReflex(ctx, appView, model.TemporaryReflexRequest{
		Mode: model.ReflexModeBatch,
		Steps: []model.ReflexStep{{
			ID:       "s1",
			Op:       model.ActionAppInvoke,
			TargetID: "conn-a/op",
		}},
	})
	if execErr != nil {
		t.Fatalf("unexpected live batch error for connection-level grant: %v", execErr)
	}
	if liveRes.Status != model.ReflexRunSucceeded || len(liveRes.Steps) != 1 || liveRes.Steps[0].Status != model.ReflexStepSucceeded {
		t.Fatalf("expected live batch success for connection-level AllowedObjects, got status=%s receipts=%+v", liveRes.Status, liveRes.Steps)
	}

	// (b) dry_run: true must reject cross-workspace conn-b, unbound global-conn, and target_mismatch.
	scope := model.DefaultSegmentScope(model.SegmentRoleBranch, "proj-a", "")
	scope.AllowedActions = []model.ActionName{model.ActionAppInvoke}
	grant, err := eng.Auth().IssueSegmentAttempt("seg-branch-reflex", "att-r2-reflex", scope)
	if err != nil {
		t.Fatalf("IssueSegmentAttempt: %v", err)
	}
	branchA := model.CallerIdentity{
		Kind:      model.CallerSegmentAttempt,
		SegmentID: grant.SegmentID,
		AttemptID: grant.AttemptID,
		Scope:     scope,
	}

	dryCases := []struct {
		name     string
		step     model.ReflexStep
		wantCode string
	}{
		{
			name: "cross-workspace conn-b",
			step: model.ReflexStep{
				ID:       "s-cross-ws",
				Op:       model.ActionAppInvoke,
				TargetID: "conn-b/op",
			},
			wantCode: "workspace_out_of_scope",
		},
		{
			name: "unbound global-conn",
			step: model.ReflexStep{
				ID:       "s-global",
				Op:       model.ActionAppInvoke,
				TargetID: "global-conn/op",
			},
			wantCode: "workspace_out_of_scope",
		},
		{
			name: "target_mismatch",
			step: model.ReflexStep{
				ID:       "s-mismatch",
				Op:       model.ActionAppInvoke,
				TargetID: "conn-a/op",
				Params:   json.RawMessage(`{"connection":"conn-b"}`),
			},
			wantCode: "target_mismatch",
		},
	}

	for _, tc := range dryCases {
		res, err := eng.ExecuteTemporaryReflex(ctx, branchA, model.TemporaryReflexRequest{
			Mode:   model.ReflexModeBatch,
			DryRun: true,
			Steps:  []model.ReflexStep{tc.step},
		})
		if err != nil {
			t.Fatalf("%s: unexpected top-level error: %v", tc.name, err)
		}
		if res.Status != model.ReflexRunFailed || len(res.Steps) != 1 || res.Steps[0].ErrorCode != tc.wantCode {
			t.Fatalf("%s: expected dry-run failure %q, got status=%s receipts=%+v", tc.name, tc.wantCode, res.Status, res.Steps)
		}
	}

	// (c) Unauthorized omitted-target_id capability step must fail pre-authorization
	// and persist ZERO WriteIntent records.
	intentsBefore, err := eng.store.ListWriteIntents()
	if err != nil {
		t.Fatalf("ListWriteIntents before: %v", err)
	}

	omitRes, execErr := eng.ExecuteTemporaryReflex(ctx, branchA, model.TemporaryReflexRequest{
		Mode: model.ReflexModeBatch,
		Steps: []model.ReflexStep{{
			ID:     "s-omit-target",
			Op:     model.ActionAppInvoke,
			Params: json.RawMessage(`{"connection":"conn-b","operation":"op"}`),
		}},
	})
	if execErr != nil {
		t.Fatalf("unexpected top-level error for omitted-target_id step: %v", execErr)
	}
	if omitRes.Status != model.ReflexRunFailed || len(omitRes.Steps) != 1 || omitRes.Steps[0].ErrorCode != "workspace_out_of_scope" {
		t.Fatalf("expected workspace_out_of_scope for omitted-target_id conn-b step, got status=%s receipts=%+v", omitRes.Status, omitRes.Steps)
	}

	intentsAfter, err := eng.store.ListWriteIntents()
	if err != nil {
		t.Fatalf("ListWriteIntents after: %v", err)
	}
	if len(intentsAfter) != len(intentsBefore) {
		t.Fatalf("unauthorized omitted-target_id step persisted write intent: before=%d after=%d intents=%+v", len(intentsBefore), len(intentsAfter), intentsAfter)
	}
}
