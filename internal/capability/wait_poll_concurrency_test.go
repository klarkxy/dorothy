package capability

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestProcessDueWaitPollsBoundedConcurrencyAndDeterministicOrder(t *testing.T) {
	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	var active atomic.Int32
	var maxActive atomic.Int32
	var notifyCount atomic.Int32

	mgr := NewManager(ManagerOptions{
		Now: nowFn,
		OnNotify: func(_ model.CapabilityWaitRecord, _ model.CapabilityInvokeResult) {
			notifyCount.Add(1)
		},
	})
	defer func() { _ = mgr.Close() }()

	// Register 6 waits across distinct connections in unsorted ID order to verify
	// bounded concurrency (<= defaultWaitPollConcurrency) and deterministic sorted dueIDs output.
	ids := []string{"w-06", "w-02", "w-05", "w-01", "w-04", "w-03"}
	for _, id := range ids {
		connName := "conc-mcp-" + id
		mgr.RegisterInMemoryTransport(connName, func(ctx context.Context) (mcp.Transport, error) {
			server := mcp.NewServer(&mcp.Implementation{Name: connName, Version: "1.0.0"}, nil)
			server.AddTool(&mcp.Tool{
				Name:        "status",
				Description: "slow bounded-poll status",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"item": map[string]any{"type": "string"},
					},
				},
			}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				cur := active.Add(1)
				for {
					prev := maxActive.Load()
					if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
						break
					}
				}
				defer active.Add(-1)

				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(120 * time.Millisecond):
				}

				raw, _ := json.Marshal(map[string]any{
					"head_sha":       "rev-conc-1",
					"reviewDecision": "APPROVED",
					"checks_passed":  true,
				})
				return &mcp.CallToolResult{
					Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}},
				}, nil
			})
			ct, st := mcp.NewInMemoryTransports()
			if _, err := server.Connect(ctx, st, nil); err != nil {
				return nil, err
			}
			return ct, nil
		})

		if _, err := mgr.RegisterConnection(model.CapabilityConnectionConfig{
			Name:            connName,
			Kind:            model.CapabilityKindMCP,
			Transport:       "in_memory",
			Ownership:       model.OwnershipExternal,
			Readback:        model.ReadbackBoundedPoll,
			PollIntervalMS:  1000,
			PollMaxAttempts: 5,
			Enabled:         true,
			Operations:      []model.CapabilityOperationSpec{{Name: "status", ToolName: "status", Exposure: model.ExposureAlways}},
		}); err != nil {
			t.Fatalf("RegisterConnection %s: %v", connName, err)
		}
		if _, err := mgr.ProbeConnection(context.Background(), connName); err != nil {
			t.Fatalf("ProbeConnection %s: %v", connName, err)
		}
		if _, err := mgr.RegisterWait(model.CapabilityWaitSpec{
			ID:             id,
			Connection:     connName,
			Operation:      "status",
			ObjectRef:      "repo/pr#" + id,
			TargetRevision: "rev-conc-1",
			Condition:      model.CapabilityWaitCondition{ReviewDecision: "APPROVED"},
			PollIntervalMS: 1000,
		}); err != nil {
			t.Fatalf("RegisterWait %s: %v", id, err)
		}
	}

	if mgr.HasDueWaitPolls(nowFn()) {
		t.Fatal("expected HasDueWaitPolls=false before NextCheckAt")
	}

	nowMu.Lock()
	curNow = curNow.Add(2 * time.Second)
	nowMu.Unlock()

	if !mgr.HasDueWaitPolls(nowFn()) {
		t.Fatal("expected HasDueWaitPolls=true after NextCheckAt")
	}

	outcomes := mgr.ProcessDueWaitPolls(context.Background(), nowFn())
	if len(outcomes) != len(ids) {
		t.Fatalf("expected %d outcomes, got %d (%+v)", len(ids), len(outcomes), outcomes)
	}

	expectedOrder := []string{"w-01", "w-02", "w-03", "w-04", "w-05", "w-06"}
	for i, wantID := range expectedOrder {
		if outcomes[i].WaitID != wantID {
			t.Fatalf("outcome[%d]: expected WaitID %q, got %q", i, wantID, outcomes[i].WaitID)
		}
		if outcomes[i].Action != "wait_satisfied_notified" || !outcomes[i].Notified {
			t.Fatalf("outcome[%d]: expected wait_satisfied_notified, got %+v", i, outcomes[i])
		}
		w, ok := mgr.GetWait(wantID)
		if !ok || w.Status != "satisfied" || w.NotifiedCount != 1 {
			t.Fatalf("wait %s: expected satisfied with NotifiedCount=1, got %+v ok=%v", wantID, w, ok)
		}
	}

	if gotMax := maxActive.Load(); gotMax < 2 || gotMax > defaultWaitPollConcurrency {
		t.Fatalf("expected concurrency in [2, %d], got maxActive=%d", defaultWaitPollConcurrency, gotMax)
	}
	if gotNotifies := notifyCount.Load(); gotNotifies != int32(len(ids)) {
		t.Fatalf("expected %d notifications, got %d", len(ids), gotNotifies)
	}
	if mgr.HasDueWaitPolls(nowFn()) {
		t.Fatal("expected HasDueWaitPolls=false after all waits satisfied")
	}
}

func TestProcessDueWaitPollsContextCancellation(t *testing.T) {
	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	mgr := NewManager(ManagerOptions{Now: nowFn})
	defer func() { _ = mgr.Close() }()

	started := make(chan struct{}, 8)
	mgr.RegisterInMemoryTransport("cancel-mcp", func(ctx context.Context) (mcp.Transport, error) {
		server := mcp.NewServer(&mcp.Implementation{Name: "cancel-mcp", Version: "1.0.0"}, nil)
		server.AddTool(&mcp.Tool{
			Name:        "status",
			Description: "blocks until ctx cancelled",
			InputSchema: map[string]any{"type": "object"},
		}, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return nil, ctx.Err()
		})
		ct, st := mcp.NewInMemoryTransports()
		if _, err := server.Connect(ctx, st, nil); err != nil {
			return nil, err
		}
		return ct, nil
	})

	if _, err := mgr.RegisterConnection(model.CapabilityConnectionConfig{
		Name:            "cancel-mcp",
		Kind:            model.CapabilityKindMCP,
		Transport:       "in_memory",
		Ownership:       model.OwnershipExternal,
		Readback:        model.ReadbackBoundedPoll,
		PollIntervalMS:  1000,
		PollMaxAttempts: 5,
		Enabled:         true,
		Operations:      []model.CapabilityOperationSpec{{Name: "status", ToolName: "status", Exposure: model.ExposureAlways}},
	}); err != nil {
		t.Fatalf("RegisterConnection: %v", err)
	}
	if _, err := mgr.ProbeConnection(context.Background(), "cancel-mcp"); err != nil {
		t.Fatalf("ProbeConnection: %v", err)
	}

	for i := range 6 {
		if _, err := mgr.RegisterWait(model.CapabilityWaitSpec{
			ID:             fmt.Sprintf("w-cancel-%02d", i),
			Connection:     "cancel-mcp",
			Operation:      "status",
			ObjectRef:      fmt.Sprintf("repo/cancel#%d", i),
			PollIntervalMS: 1000,
		}); err != nil {
			t.Fatalf("RegisterWait: %v", err)
		}
	}

	nowMu.Lock()
	curNow = curNow.Add(2 * time.Second)
	nowMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.ProcessDueWaitPolls(ctx, nowFn())
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for poll to start")
	}
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ProcessDueWaitPolls did not exit promptly after context cancellation")
	}
}
