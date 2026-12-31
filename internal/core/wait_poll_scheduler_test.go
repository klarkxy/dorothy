package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestWaitPollSlowCLIHelperProcess is a deterministic cross-platform CLI helper
// that sleeps for a configured millisecond duration before returning JSON.
func TestWaitPollSlowCLIHelperProcess(t *testing.T) {
	sep := -1
	for i, a := range os.Args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || sep+1 >= len(os.Args) {
		return
	}
	args := os.Args[sep+1:]
	if args[0] != "slow-wait-cli" {
		return
	}
	delayMS := 300
	if len(args) >= 2 {
		if parsed, err := strconv.Atoi(args[1]); err == nil && parsed >= 0 {
			delayMS = parsed
		}
	}
	if delayMS > 0 {
		time.Sleep(time.Duration(delayMS) * time.Millisecond)
	}
	out := map[string]any{
		"object_ref":     "bench/repo#1",
		"head_sha":       "sha-bench-1",
		"reviewDecision": "APPROVED",
		"checks_passed":  true,
	}
	_ = json.NewEncoder(os.Stdout).Encode(out)
	os.Exit(0)
}

func setupEngineWithSlowCLIWaits(t *testing.T, n int, delayMS int, schedulerInterval time.Duration) (*Engine, *p212Clock) {
	t.Helper()
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	clk := newFakeClock(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	acpFactory := newFakeACPFactory()
	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      acpFactory.New,
		Browser:           &fakeBrowser{},
		DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
		Now:               clk.Now,
		SchedulerInterval: schedulerInterval,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		_ = eng.Close()
	})

	if n > 0 {
		exe := coreHelperBin(t)
		_, regErr := eng.Capabilities().RegisterConnection(model.CapabilityConnectionConfig{
			Name:            "slow-cli",
			Kind:            model.CapabilityKindCLI,
			Command:         exe,
			BaseArgs:        []string{"-test.run=^TestWaitPollSlowCLIHelperProcess$", "--", "slow-wait-cli", strconv.Itoa(delayMS)},
			Readback:        model.ReadbackBoundedPoll,
			PollIntervalMS:  1000,
			PollMaxAttempts: 5,
			Enabled:         true,
			Operations: []model.CapabilityOperationSpec{
				{Name: "status", Exposure: model.ExposureAlways},
			},
		})
		if regErr != nil {
			t.Fatalf("RegisterConnection: %v", regErr)
		}
		for i := range n {
			_, wErr := eng.Capabilities().RegisterWait(model.CapabilityWaitSpec{
				ID:             fmt.Sprintf("w-slow-%02d", i),
				Connection:     "slow-cli",
				Operation:      "status",
				ObjectRef:      fmt.Sprintf("bench/repo#%d", i+1),
				TargetRevision: "sha-bench-1",
				Condition:      model.CapabilityWaitCondition{ReviewDecision: "APPROVED"},
				PollIntervalMS: 1000,
			})
			if wErr != nil {
				t.Fatalf("RegisterWait %d: %v", i, wErr)
			}
		}
	}
	return eng, clk
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s after %s", desc, timeout)
}

func TestWaitPollSchedulerTickBenchMatrix(t *testing.T) {
	for _, n := range []int{0, 1, 3, 5} {
		t.Run(fmt.Sprintf("N=%d", n), func(t *testing.T) {
			eng, clk := setupEngineWithSlowCLIWaits(t, n, 300, time.Hour)
			clk.Advance(2 * time.Second)
			start := time.Now()
			eng.runSchedulerTick(context.Background())
			tickDur := time.Since(start)
			t.Logf("N=%d due 300ms CLI waits: runSchedulerTick=%s", n, tickDur.Round(100*time.Microsecond))
			// Threshold is well below a single 300ms CLI wait while leaving headroom for
			// bbolt reads under -race and parallel CI load.
			if tickDur >= 150*time.Millisecond {
				t.Fatalf("N=%d: expected runSchedulerTick < 150ms (non-blocking vs 300ms CLI wait), got %s", n, tickDur)
			}
			if n > 0 {
				waitForCondition(t, 5*time.Second, fmt.Sprintf("all %d waits satisfied", n), func() bool {
					for i := range n {
						w, ok := eng.Capabilities().GetWait(fmt.Sprintf("w-slow-%02d", i))
						if !ok || w.Status != "satisfied" {
							return false
						}
					}
					return true
				})
				bgDur := time.Since(start)
				t.Logf("N=%d due 300ms CLI waits: all waits satisfied in %s", n, bgDur.Round(100*time.Microsecond))
			}
		})
	}
}

func TestWaitPollLiveSchedulerReminderLatency(t *testing.T) {
	const tickInterval = 50 * time.Millisecond
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	clk := newFakeClock(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	acpFactory := newFakeACPFactory()
	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      acpFactory.New,
		Browser:           &fakeBrowser{},
		DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
		Now:               clk.Now,
		SchedulerInterval: tickInterval,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	pollStarted := make(chan struct{}, 8)
	releasePolls := make(chan struct{})
	var completedPolls atomic.Int32

	eng.Capabilities().RegisterInMemoryTransport("slow-live-mcp", func(ctx context.Context) (mcp.Transport, error) {
		server := mcp.NewServer(&mcp.Implementation{Name: "slow-live-mcp", Version: "1.0.0"}, nil)
		server.AddTool(&mcp.Tool{
			Name:        "status",
			Description: "blocks until released by test",
			InputSchema: map[string]any{"type": "object"},
		}, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			select {
			case pollStarted <- struct{}{}:
			default:
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-releasePolls:
			}
			completedPolls.Add(1)
			raw, _ := json.Marshal(map[string]any{
				"head_sha":       "sha-bench-1",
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

	if _, regErr := eng.Capabilities().RegisterConnection(model.CapabilityConnectionConfig{
		Name:            "slow-live-mcp",
		Kind:            model.CapabilityKindMCP,
		Transport:       "in_memory",
		Ownership:       model.OwnershipExternal,
		Readback:        model.ReadbackBoundedPoll,
		PollIntervalMS:  1000,
		PollMaxAttempts: 5,
		Enabled:         true,
		Operations:      []model.CapabilityOperationSpec{{Name: "status", ToolName: "status", Exposure: model.ExposureAlways}},
	}); regErr != nil {
		t.Fatalf("RegisterConnection: %v", regErr)
	}
	if _, pErr := eng.Capabilities().ProbeConnection(context.Background(), "slow-live-mcp"); pErr != nil {
		t.Fatalf("ProbeConnection: %v", pErr)
	}

	// Register 5 waits (NextCheckAt = now + 1s).
	for i := range 5 {
		if _, wErr := eng.Capabilities().RegisterWait(model.CapabilityWaitSpec{
			ID:             fmt.Sprintf("w-live-%02d", i),
			Connection:     "slow-live-mcp",
			Operation:      "status",
			ObjectRef:      fmt.Sprintf("bench/live#%d", i+1),
			TargetRevision: "sha-bench-1",
			Condition:      model.CapabilityWaitCondition{ReviewDecision: "APPROVED"},
			PollIntervalMS: 1000,
		}); wErr != nil {
			t.Fatalf("RegisterWait %d: %v", i, wErr)
		}
	}

	// Advance fake clock by 2s so all 5 waits become immediately due on the next live tick.
	clk.Advance(2 * time.Second)

	// Wait until the live schedulerLoop has launched the background wait poll pass and
	// at least one worker is actively blocked inside the external MCP call.
	select {
	case <-pollStarted:
	case <-time.After(3 * time.Second):
		close(releasePolls)
		t.Fatal("background wait poll pass did not reach MCP tool")
	}
	if !eng.pollingWaits.Load() {
		close(releasePolls)
		t.Fatal("expected pollingWaits=true while slow MCP waits are blocked")
	}

	// Schedule a reminder and advance the controlled clock past fireAt while all 5 waits
	// remain blocked on releasePolls. The live schedulerLoop must confirm the reminder
	// without waiting for the blocked capability polls to finish.
	owner := p212OwnerCaller()
	fireAt := clk.Now().Add(100 * time.Millisecond)
	_, remErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionReminderAdd,
		Params: json.RawMessage(fmt.Sprintf(`{"text":"timely reminder","fire_at":%q}`, fireAt.Format(time.RFC3339Nano))),
	})
	if remErr != nil {
		close(releasePolls)
		t.Fatalf("ActionReminderAdd: %v", remErr)
	}
	clk.Set(fireAt.Add(10 * time.Millisecond))

	waitForCondition(t, 3*time.Second, "reminder trigger confirmed while slow waits are still blocked", func() bool {
		trigs, _ := eng.store.ListReminderTriggers("", false)
		return len(trigs) == 1 && trigs[0].Status == model.ReminderTriggerConfirmed
	})

	// Deterministically verify that the reminder fired while the slow wait poll pass was still blocked.
	if !eng.pollingWaits.Load() {
		close(releasePolls)
		t.Fatal("expected background wait poll pass to still be in flight when reminder confirmed")
	}
	if got := completedPolls.Load(); got != 0 {
		close(releasePolls)
		t.Fatalf("expected 0 completed wait polls before release, got %d", got)
	}

	// Release the blocked polls and verify all 5 waits finish cleanly.
	close(releasePolls)
	waitForCondition(t, 5*time.Second, "all 5 live waits satisfied", func() bool {
		if eng.pollingWaits.Load() {
			return false
		}
		for i := range 5 {
			w, ok := eng.Capabilities().GetWait(fmt.Sprintf("w-live-%02d", i))
			if !ok || w.Status != "satisfied" {
				return false
			}
		}
		return true
	})
}

func TestRegression_OnClockDoesNotRunWaitPollsSynchronouslyAndSingleFlight(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	clk := newFakeClock(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	acpFactory := newFakeACPFactory()
	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      acpFactory.New,
		Browser:           &fakeBrowser{},
		DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
		Now:               clk.Now,
		SchedulerInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var calls atomic.Int32

	eng.Capabilities().RegisterInMemoryTransport("block-mcp", func(ctx context.Context) (mcp.Transport, error) {
		server := mcp.NewServer(&mcp.Implementation{Name: "block-mcp", Version: "1.0.0"}, nil)
		server.AddTool(&mcp.Tool{
			Name:        "status",
			Description: "blocks until released",
			InputSchema: map[string]any{"type": "object"},
		}, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			calls.Add(1)
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
			}
			raw, _ := json.Marshal(map[string]any{
				"head_sha":       "rev-block-1",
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

	if _, regErr := eng.Capabilities().RegisterConnection(model.CapabilityConnectionConfig{
		Name:            "block-mcp",
		Kind:            model.CapabilityKindMCP,
		Transport:       "in_memory",
		Ownership:       model.OwnershipExternal,
		Readback:        model.ReadbackBoundedPoll,
		PollIntervalMS:  1000,
		PollMaxAttempts: 5,
		Enabled:         true,
		Operations:      []model.CapabilityOperationSpec{{Name: "status", ToolName: "status", Exposure: model.ExposureAlways}},
	}); regErr != nil {
		t.Fatalf("RegisterConnection: %v", regErr)
	}
	if _, pErr := eng.Capabilities().ProbeConnection(context.Background(), "block-mcp"); pErr != nil {
		t.Fatalf("ProbeConnection: %v", pErr)
	}
	if _, wErr := eng.Capabilities().RegisterWait(model.CapabilityWaitSpec{
		ID:             "w-block-1",
		Connection:     "block-mcp",
		Operation:      "status",
		ObjectRef:      "repo/block#1",
		TargetRevision: "rev-block-1",
		Condition:      model.CapabilityWaitCondition{ReviewDecision: "APPROVED"},
		PollIntervalMS: 1000,
	}); wErr != nil {
		t.Fatalf("RegisterWait: %v", wErr)
	}

	clk.Advance(2 * time.Second)

	// If onClock executed ProcessDueWaitPolls synchronously, this call would deadlock because release is still closed/blocked.
	tickDone := make(chan struct{})
	go func() {
		eng.runSchedulerTick(context.Background())
		close(tickDone)
	}()

	select {
	case <-tickDone:
	case <-time.After(500 * time.Millisecond):
		close(release)
		t.Fatal("regression: onClock executed ProcessDueWaitPolls synchronously")
	}

	// Wait for the background poll to actually reach the MCP server.
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("background wait poll did not start")
	}

	// Single-flight guard: a second tick while pollingWaits is active must not launch a second pass.
	eng.runSchedulerTick(context.Background())
	time.Sleep(30 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		close(release)
		t.Fatalf("expected single-flight guard to keep calls=1 during active pass, got %d", got)
	}

	close(release)
	waitForCondition(t, 2*time.Second, "w-block-1 satisfied and pollingWaits cleared", func() bool {
		w, ok := eng.Capabilities().GetWait("w-block-1")
		return ok && w.Status == "satisfied" && !eng.pollingWaits.Load()
	})
}

func TestRegression_CheckDueReflexRulesReleasesSchedMuBeforeExecuteTemporaryReflex(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	acp := &p212CountingACPFactory{}
	eng := newP212Engine(t, dir, clk, acp, true)
	defer func() { _ = eng.Close() }()
	owner := p212OwnerCaller()

	started := make(chan struct{}, 1)
	release := make(chan struct{})

	eng.Capabilities().RegisterInMemoryTransport("reflex-slow-mcp", func(ctx context.Context) (mcp.Transport, error) {
		server := mcp.NewServer(&mcp.Implementation{Name: "reflex-slow-mcp", Version: "1.0.0"}, nil)
		server.AddTool(&mcp.Tool{
			Name:        "check",
			Description: "slow capability invoked by scheduled reflex rule",
			InputSchema: map[string]any{"type": "object"},
		}, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: `{"ok":true}`}},
			}, nil
		})
		ct, st := mcp.NewInMemoryTransports()
		if _, err := server.Connect(ctx, st, nil); err != nil {
			return nil, err
		}
		return ct, nil
	})

	if _, regErr := eng.Capabilities().RegisterConnection(model.CapabilityConnectionConfig{
		Name:       "reflex-slow-mcp",
		Kind:       model.CapabilityKindMCP,
		Transport:  "in_memory",
		Ownership:  model.OwnershipExternal,
		Workspace:  "proj-alpha",
		Enabled:    true,
		Operations: []model.CapabilityOperationSpec{{Name: "check", ToolName: "check", Exposure: model.ExposureAlways}},
	}); regErr != nil {
		t.Fatalf("RegisterConnection: %v", regErr)
	}
	if _, pErr := eng.Capabilities().ProbeConnection(context.Background(), "reflex-slow-mcp"); pErr != nil {
		t.Fatalf("ProbeConnection: %v", pErr)
	}

	grant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:          "allow slow capability reflex",
		Workspace:      "proj-alpha",
		AllowedActions: []model.ActionName{model.ActionAppInvoke},
		AllowWrite:     true,
		AllowNotify:    true,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant: %v", gErr)
	}

	fireAt := clk.Now().Add(time.Minute)
	rule, rErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name:    "slow scheduled reflex",
		Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, FireAt: &fireAt},
		Scope: model.ReflexScopeSpec{
			Workspace:      "proj-alpha",
			Recipient:      "master",
			AllowedActions: []model.ActionName{model.ActionAppInvoke},
		},
		Plan: model.TemporaryReflexRequest{
			Steps: []model.ReflexStep{
				{
					ID:       "invoke-slow",
					Action:   model.ActionAppInvoke,
					TargetID: "reflex-slow-mcp/check",
					Params:   json.RawMessage(`{"connection":"reflex-slow-mcp","operation":"check"}`),
				},
			},
		},
		Notification: &model.ReflexNotificationSpec{Recipient: "master", Title: "Slow reflex done"},
	})
	if rErr != nil {
		t.Fatalf("CreateReflexRule: %v", rErr)
	}
	if _, enErr := eng.EnableReflexRule(owner, rule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID}); enErr != nil {
		t.Fatalf("EnableReflexRule: %v", enErr)
	}

	clk.Set(fireAt.Add(time.Second))

	// runSchedulerTick must not block waiting for ExecuteTemporaryReflex.
	tickDone := make(chan struct{})
	go func() {
		eng.runSchedulerTick(context.Background())
		close(tickDone)
	}()

	select {
	case <-tickDone:
	case <-time.After(500 * time.Millisecond):
		close(release)
		t.Fatal("regression: checkDueReflexRules blocked scheduler tick on ExecuteTemporaryReflex")
	}

	// Wait until ExecuteTemporaryReflex is actively executing the slow capability step.
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("scheduled reflex step did not start executing")
	}

	// Regression check: reflexRuleSchedMu MUST NOT be held during ExecuteTemporaryReflex.
	if !eng.reflexRuleSchedMu.TryLock() {
		close(release)
		t.Fatal("regression: reflexRuleSchedMu is still held during ExecuteTemporaryReflex")
	}
	eng.reflexRuleSchedMu.Unlock()

	// Overlapping scheduler tick must NOT duplicate-execute the in-flight run.
	eng.runSchedulerTick(context.Background())

	close(release)
	waitForCondition(t, 2*time.Second, "scheduled reflex run succeeded", func() bool {
		runs, _ := eng.ListReflexRuleRuns(owner, rule.ID)
		return len(runs) == 1 && runs[0].Status == model.ReflexRuleRunSucceeded
	})
}

func TestRegression_SlowScheduledReflexSingleFlightAndMaxFires(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	acp := &p212CountingACPFactory{}
	eng := newP212Engine(t, dir, clk, acp, true)
	defer func() { _ = eng.Close() }()
	owner := p212OwnerCaller()

	started := make(chan int32, 8)
	release := make(chan struct{}, 8)
	var inFlight atomic.Int32
	var maxConcurrent atomic.Int32
	var totalCalls atomic.Int32

	eng.Capabilities().RegisterInMemoryTransport("reflex-maxfires-mcp", func(ctx context.Context) (mcp.Transport, error) {
		server := mcp.NewServer(&mcp.Implementation{Name: "reflex-maxfires-mcp", Version: "1.0.0"}, nil)
		server.AddTool(&mcp.Tool{
			Name:        "check",
			Description: "slow capability invoked by recurring scheduled reflex rule",
			InputSchema: map[string]any{"type": "object"},
		}, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			cur := inFlight.Add(1)
			for {
				prev := maxConcurrent.Load()
				if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)

			callNum := totalCalls.Add(1)
			started <- callNum
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(`{"ok":true,"call":%d}`, callNum)}},
			}, nil
		})
		ct, st := mcp.NewInMemoryTransports()
		if _, err := server.Connect(ctx, st, nil); err != nil {
			return nil, err
		}
		return ct, nil
	})

	if _, regErr := eng.Capabilities().RegisterConnection(model.CapabilityConnectionConfig{
		Name:       "reflex-maxfires-mcp",
		Kind:       model.CapabilityKindMCP,
		Transport:  "in_memory",
		Ownership:  model.OwnershipExternal,
		Workspace:  "proj-alpha",
		Enabled:    true,
		Operations: []model.CapabilityOperationSpec{{Name: "check", ToolName: "check", Exposure: model.ExposureAlways}},
	}); regErr != nil {
		t.Fatalf("RegisterConnection: %v", regErr)
	}
	if _, pErr := eng.Capabilities().ProbeConnection(context.Background(), "reflex-maxfires-mcp"); pErr != nil {
		t.Fatalf("ProbeConnection: %v", pErr)
	}

	grant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:          "allow recurring slow capability reflex with max_fires",
		Workspace:      "proj-alpha",
		AllowedActions: []model.ActionName{model.ActionAppInvoke},
		AllowWrite:     true,
		AllowNotify:    true,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant: %v", gErr)
	}

	rule, rErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name: "slow recurring reflex max_fires=2",
		Trigger: model.ReflexTriggerSpec{
			Kind:     model.ReflexTriggerSchedule,
			CronExpr: "* * * * *",
		},
		ExitCondition: model.ReflexExitCondition{MaxFires: 2},
		Scope: model.ReflexScopeSpec{
			Workspace:      "proj-alpha",
			Recipient:      "master",
			AllowedActions: []model.ActionName{model.ActionAppInvoke},
		},
		Plan: model.TemporaryReflexRequest{
			Steps: []model.ReflexStep{
				{
					ID:       "invoke-slow",
					Action:   model.ActionAppInvoke,
					TargetID: "reflex-maxfires-mcp/check",
					Params:   json.RawMessage(`{"connection":"reflex-maxfires-mcp","operation":"check"}`),
				},
			},
		},
		Notification: &model.ReflexNotificationSpec{Recipient: "master", Title: "Slow recurring reflex done"},
	})
	if rErr != nil {
		t.Fatalf("CreateReflexRule: %v", rErr)
	}
	enabledRule, enErr := eng.EnableReflexRule(owner, rule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID})
	if enErr != nil {
		t.Fatalf("EnableReflexRule: %v", enErr)
	}

	// Tick 1: first due slot starts R0 in the background.
	clk.Set(enabledRule.NextFireAt.Add(time.Second))
	eng.runSchedulerTick(context.Background())

	select {
	case callNum := <-started:
		if callNum != 1 {
			t.Fatalf("expected first callNum=1, got %d", callNum)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first scheduled reflex run did not start")
	}

	// Overlapping ticks while R0 is still executing must NOT schedule concurrent runs for the same rule.
	clk.Advance(time.Minute)
	eng.runSchedulerTick(context.Background())
	clk.Advance(time.Minute)
	eng.runSchedulerTick(context.Background())
	time.Sleep(30 * time.Millisecond)

	if got := totalCalls.Load(); got != 1 {
		close(release)
		t.Fatalf("regression: overlapping tick started concurrent execution while R0 in-flight (totalCalls=%d)", got)
	}
	if got := maxConcurrent.Load(); got != 1 {
		close(release)
		t.Fatalf("regression: expected maxConcurrent=1, got %d", got)
	}

	// Release R0 and wait for it to finalize FireCount=1 and clear single-flight state.
	release <- struct{}{}
	waitForCondition(t, 3*time.Second, "R0 finalized with FireCount=1", func() bool {
		cur, ok, err := eng.store.GetReflexRule(rule.ID)
		if err != nil || !ok || cur.FireCount != 1 {
			return false
		}
		eng.reflexRuleSchedMu.Lock()
		inFl := eng.isReflexRuleInFlightLocked(rule.ID)
		eng.reflexRuleSchedMu.Unlock()
		return !inFl
	})

	// Tick 4: next due slot starts R1 (the 2nd and final allowed fire).
	clk.Advance(time.Minute)
	eng.runSchedulerTick(context.Background())

	select {
	case callNum := <-started:
		if callNum != 2 {
			t.Fatalf("expected second callNum=2, got %d", callNum)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("second scheduled reflex run did not start")
	}

	// Another overlapping tick while R1 is still executing must NOT start a 3rd run.
	clk.Advance(time.Minute)
	eng.runSchedulerTick(context.Background())
	time.Sleep(30 * time.Millisecond)

	if got := totalCalls.Load(); got != 2 {
		close(release)
		t.Fatalf("regression: overlapping tick exceeded MaxFires=2 while R1 in-flight (totalCalls=%d)", got)
	}

	// Release R1 and wait for rule to reach FireCount=2 and Expired.
	release <- struct{}{}
	waitForCondition(t, 3*time.Second, "R1 finalized and rule expired at MaxFires=2", func() bool {
		cur, ok, err := eng.store.GetReflexRule(rule.ID)
		if err != nil || !ok {
			return false
		}
		return cur.FireCount == 2 && cur.Status == model.ReflexRuleExpired
	})

	// Subsequent ticks after reaching MaxFires must never fire again.
	clk.Advance(time.Minute)
	eng.runSchedulerTick(context.Background())
	time.Sleep(30 * time.Millisecond)

	if got := totalCalls.Load(); got != 2 {
		t.Fatalf("expected exactly 2 total executions (MaxFires=2), got %d", got)
	}
	if got := maxConcurrent.Load(); got != 1 {
		t.Fatalf("expected maxConcurrent=1 across all ticks, got %d", got)
	}
	finalRule, ok, err := eng.store.GetReflexRule(rule.ID)
	if err != nil || !ok {
		t.Fatalf("GetReflexRule: ok=%v err=%v", ok, err)
	}
	if finalRule.FireCount != 2 {
		t.Fatalf("expected final FireCount=2 (<= MaxFires), got %d", finalRule.FireCount)
	}
	if finalRule.Status != model.ReflexRuleExpired {
		t.Fatalf("expected final Status=%s, got %s", model.ReflexRuleExpired, finalRule.Status)
	}
}

func TestRegression_ScheduledReflexPausedOrRevokedDuringExecution(t *testing.T) {
	type scenario struct {
		name           string
		maxFires       int
		midRunAction   func(t *testing.T, eng *Engine, owner model.CallerIdentity, ruleID string)
		expectedStatus model.ReflexRuleStatus
		expectedFires  int
	}

	scenarios := []scenario{
		{
			name:     "paused_during_execution",
			maxFires: 2,
			midRunAction: func(t *testing.T, eng *Engine, owner model.CallerIdentity, ruleID string) {
				t.Helper()
				if _, err := eng.PauseReflexRule(owner, ruleID, "paused_mid_run"); err != nil {
					t.Fatalf("PauseReflexRule: %v", err)
				}
			},
			expectedStatus: model.ReflexRulePaused,
			expectedFires:  0,
		},
		{
			name:     "revoked_during_execution",
			maxFires: 2,
			midRunAction: func(t *testing.T, eng *Engine, owner model.CallerIdentity, ruleID string) {
				t.Helper()
				if _, err := eng.RevokeReflexRule(owner, ruleID, "revoked_mid_run"); err != nil {
					t.Fatalf("RevokeReflexRule: %v", err)
				}
			},
			expectedStatus: model.ReflexRuleRevoked,
			expectedFires:  0,
		},
		{
			name:     "paused_then_resumed_during_execution_respects_cancelled_run",
			maxFires: 2,
			midRunAction: func(t *testing.T, eng *Engine, owner model.CallerIdentity, ruleID string) {
				t.Helper()
				paused, err := eng.PauseReflexRule(owner, ruleID, "paused_mid_run")
				if err != nil {
					t.Fatalf("PauseReflexRule: %v", err)
				}
				if _, err := eng.EnableReflexRule(owner, ruleID, model.ReflexRuleEnableRequest{GrantID: paused.GrantID}); err != nil {
					t.Fatalf("EnableReflexRule: %v", err)
				}
			},
			expectedStatus: model.ReflexRuleEnabled,
			expectedFires:  0,
		},
		{
			name:     "paused_with_max_fires_reached_never_overwritten_to_expired",
			maxFires: 1,
			midRunAction: func(t *testing.T, eng *Engine, _ model.CallerIdentity, ruleID string) {
				t.Helper()
				// Simulate a rule state transition to Paused with FireCount already at MaxFires
				// while the in-flight run has not yet been marked cancelled in storage.
				eng.reflexRuleSchedMu.Lock()
				cur, ok, err := eng.store.GetReflexRule(ruleID)
				if err != nil || !ok {
					eng.reflexRuleSchedMu.Unlock()
					t.Fatalf("GetReflexRule: ok=%v err=%v", ok, err)
				}
				cur.Status = model.ReflexRulePaused
				cur.FireCount = 1
				cur.NextFireAt = time.Time{}
				if err := eng.store.SaveReflexRule(cur); err != nil {
					eng.reflexRuleSchedMu.Unlock()
					t.Fatalf("SaveReflexRule: %v", err)
				}
				eng.reflexRuleSchedMu.Unlock()
			},
			expectedStatus: model.ReflexRulePaused,
			expectedFires:  1,
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			dir := t.TempDir()
			clk := newFakeClock(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
			acp := &p212CountingACPFactory{}
			eng := newP212Engine(t, dir, clk, acp, true)
			defer func() { _ = eng.Close() }()
			owner := p212OwnerCaller()

			started := make(chan struct{}, 1)
			release := make(chan struct{})

			eng.Capabilities().RegisterInMemoryTransport("reflex-control-mcp", func(ctx context.Context) (mcp.Transport, error) {
				server := mcp.NewServer(&mcp.Implementation{Name: "reflex-control-mcp", Version: "1.0.0"}, nil)
				server.AddTool(&mcp.Tool{
					Name:        "check",
					Description: "slow capability invoked by scheduled reflex rule",
					InputSchema: map[string]any{"type": "object"},
				}, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					select {
					case started <- struct{}{}:
					default:
					}
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-release:
					}
					return &mcp.CallToolResult{
						Content: []mcp.Content{&mcp.TextContent{Text: `{"ok":true}`}},
					}, nil
				})
				ct, st := mcp.NewInMemoryTransports()
				if _, err := server.Connect(ctx, st, nil); err != nil {
					return nil, err
				}
				return ct, nil
			})

			if _, regErr := eng.Capabilities().RegisterConnection(model.CapabilityConnectionConfig{
				Name:       "reflex-control-mcp",
				Kind:       model.CapabilityKindMCP,
				Transport:  "in_memory",
				Ownership:  model.OwnershipExternal,
				Workspace:  "proj-alpha",
				Enabled:    true,
				Operations: []model.CapabilityOperationSpec{{Name: "check", ToolName: "check", Exposure: model.ExposureAlways}},
			}); regErr != nil {
				t.Fatalf("RegisterConnection: %v", regErr)
			}
			if _, pErr := eng.Capabilities().ProbeConnection(context.Background(), "reflex-control-mcp"); pErr != nil {
				t.Fatalf("ProbeConnection: %v", pErr)
			}

			grant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
				Basis:          "allow slow capability reflex",
				Workspace:      "proj-alpha",
				AllowedActions: []model.ActionName{model.ActionAppInvoke},
				AllowWrite:     true,
				AllowNotify:    true,
			})
			if gErr != nil {
				t.Fatalf("CreateReflexGrant: %v", gErr)
			}

			rule, rErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
				Name: "slow reflex mid-run control test",
				Trigger: model.ReflexTriggerSpec{
					Kind:     model.ReflexTriggerSchedule,
					CronExpr: "* * * * *",
				},
				ExitCondition: model.ReflexExitCondition{MaxFires: sc.maxFires},
				Scope: model.ReflexScopeSpec{
					Workspace:      "proj-alpha",
					Recipient:      "master",
					AllowedActions: []model.ActionName{model.ActionAppInvoke},
				},
				Plan: model.TemporaryReflexRequest{
					Steps: []model.ReflexStep{
						{
							ID:       "invoke-slow",
							Action:   model.ActionAppInvoke,
							TargetID: "reflex-control-mcp/check",
							Params:   json.RawMessage(`{"connection":"reflex-control-mcp","operation":"check"}`),
						},
					},
				},
				Notification: &model.ReflexNotificationSpec{Recipient: "master", Title: "Slow reflex done"},
			})
			if rErr != nil {
				t.Fatalf("CreateReflexRule: %v", rErr)
			}
			enabledRule, enErr := eng.EnableReflexRule(owner, rule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID})
			if enErr != nil {
				t.Fatalf("EnableReflexRule: %v", enErr)
			}

			clk.Set(enabledRule.NextFireAt.Add(time.Second))
			eng.runSchedulerTick(context.Background())

			select {
			case <-started:
			case <-time.After(3 * time.Second):
				close(release)
				t.Fatal("scheduled reflex step did not start executing")
			}

			sc.midRunAction(t, eng, owner, rule.ID)
			close(release)

			waitForCondition(t, 3*time.Second, "in-flight reflex run cleared", func() bool {
				eng.reflexRuleSchedMu.Lock()
				inFl := eng.isReflexRuleInFlightLocked(rule.ID)
				eng.reflexRuleSchedMu.Unlock()
				return !inFl
			})

			finalRule, ok, err := eng.store.GetReflexRule(rule.ID)
			if err != nil || !ok {
				t.Fatalf("GetReflexRule: ok=%v err=%v", ok, err)
			}
			if finalRule.Status != sc.expectedStatus {
				t.Fatalf("expected final rule Status=%s, got %s", sc.expectedStatus, finalRule.Status)
			}
			if finalRule.FireCount != sc.expectedFires {
				t.Fatalf("expected final rule FireCount=%d, got %d", sc.expectedFires, finalRule.FireCount)
			}

			runs, lErr := eng.ListReflexRuleRuns(owner, rule.ID)
			if lErr != nil {
				t.Fatalf("ListReflexRuleRuns: %v", lErr)
			}
			if len(runs) != 1 {
				t.Fatalf("expected 1 run, got %d", len(runs))
			}
			if runs[0].Status != model.ReflexRuleRunCancelled {
				t.Fatalf("expected run Status=%s, got %s (reason=%q)", model.ReflexRuleRunCancelled, runs[0].Status, runs[0].Reason)
			}
		})
	}
}
