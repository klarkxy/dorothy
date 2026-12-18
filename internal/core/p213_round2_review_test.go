package core

import (
	"context"
	"encoding/json"
	"testing"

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
	defer eng.Close()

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
