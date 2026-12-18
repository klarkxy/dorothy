package capability_test

import (
	"context"
	"encoding/json"
	"testing"

	"dorothy/internal/capability"
	"dorothy/internal/model"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestRefreshConvergeRequiresExactObjectRef(t *testing.T) {
	mgr := capability.NewManager(capability.ManagerOptions{})

	var respObjRef string
	srv := mcp.NewServer(&mcp.Implementation{Name: "refresh-obj", Version: "1.0.0"}, nil)
	srv.AddTool(&mcp.Tool{
		Name:        "status",
		Description: "check status",
		InputSchema: map[string]any{"type": "object"},
	}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		payload := map[string]any{"status": "merged"}
		if respObjRef != "" {
			payload["object_ref"] = respObjRef
		}
		raw, _ := json.Marshal(payload)
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}},
		}, nil
	})
	mgr.RegisterInMemoryTransport("refresh-obj", func(ctx context.Context) (mcp.Transport, error) {
		cTr, sTr := mcp.NewInMemoryTransports()
		if _, err := srv.Connect(ctx, sTr, nil); err != nil {
			return nil, err
		}
		return cTr, nil
	})
	if _, err := mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:      "refresh-obj",
		Kind:      model.CapabilityKindMCP,
		Transport: "in_memory",
		Ownership: model.OwnershipExternal,
		Enabled:   true,
		Operations: []model.CapabilityOperationSpec{{
			Name:     "status",
			ToolName: "status",
		}},
	}); err != nil {
		t.Fatalf("RegisterConnection: %v", err)
	}

	w1, err := mgr.RegisterWait(model.CapabilityWaitSpec{
		Connection: "refresh-obj",
		Operation:  "status",
		ObjectRef:  "pr#1",
		Condition:  model.CapabilityWaitCondition{Field: "status", Equals: "merged"},
	})
	if err != nil {
		t.Fatalf("RegisterWait w1: %v", err)
	}
	w2, err := mgr.RegisterWait(model.CapabilityWaitSpec{
		Connection: "refresh-obj",
		Operation:  "status",
		ObjectRef:  "pr#2",
		Condition:  model.CapabilityWaitCondition{Field: "status", Equals: "merged"},
	})
	if err != nil {
		t.Fatalf("RegisterWait w2: %v", err)
	}

	// Case 1: Empty res.ObjectRef must not converge any wait.
	respObjRef = ""
	if _, err := mgr.RefreshOperation(context.Background(), model.CapabilityInvokeRequest{
		Connection: "refresh-obj",
		Operation:  "status",
	}); err != nil {
		t.Fatalf("RefreshOperation empty object_ref: %v", err)
	}
	if got1, _ := mgr.GetWait(w1.ID); got1.Status != "watching" {
		t.Fatalf("w1 should stay watching when res.ObjectRef is empty, got %s", got1.Status)
	}
	if got2, _ := mgr.GetWait(w2.ID); got2.Status != "watching" {
		t.Fatalf("w2 should stay watching when res.ObjectRef is empty, got %s", got2.Status)
	}

	// Case 2: Mismatched req.ObjectRef vs res.ObjectRef must not converge any wait.
	respObjRef = "pr#2"
	if _, err := mgr.RefreshOperation(context.Background(), model.CapabilityInvokeRequest{
		Connection: "refresh-obj",
		Operation:  "status",
		ObjectRef:  "pr#1",
	}); err != nil {
		t.Fatalf("RefreshOperation mismatched object_ref: %v", err)
	}
	if got1, _ := mgr.GetWait(w1.ID); got1.Status != "watching" {
		t.Fatalf("w1 should stay watching on object_ref mismatch, got %s", got1.Status)
	}
	if got2, _ := mgr.GetWait(w2.ID); got2.Status != "watching" {
		t.Fatalf("w2 should stay watching on object_ref mismatch, got %s", got2.Status)
	}

	// Case 3: Exact res.ObjectRef converges only matching wait w1.
	respObjRef = "pr#1"
	if _, err := mgr.RefreshOperation(context.Background(), model.CapabilityInvokeRequest{
		Connection: "refresh-obj",
		Operation:  "status",
	}); err != nil {
		t.Fatalf("RefreshOperation exact object_ref: %v", err)
	}
	if got1, _ := mgr.GetWait(w1.ID); got1.Status != "satisfied" {
		t.Fatalf("w1 should converge to satisfied, got %s", got1.Status)
	}
	if got2, _ := mgr.GetWait(w2.ID); got2.Status != "watching" {
		t.Fatalf("w2 must stay watching when refresh returned pr#1, got %s", got2.Status)
	}
}
