package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"sync"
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
			if tickDur >= 10*time.Millisecond {
				t.Fatalf("N=%d: expected runSchedulerTick < 10ms, got %s", n, tickDur)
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

	var offsetMu sync.Mutex
	baseTime := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	extraOffset := time.Duration(0)
	startedWall := time.Now()
	nowFn := func() time.Time {
		offsetMu.Lock()
		off := extraOffset
		offsetMu.Unlock()
		return baseTime.Add(off).Add(time.Since(startedWall))
	}

	acpFactory := newFakeACPFactory()
	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      acpFactory.New,
		Browser:           &fakeBrowser{},
		DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
		Now:               nowFn,
		SchedulerInterval: tickInterval,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Close()

	exe := coreHelperBin(t)
	if _, regErr := eng.Capabilities().RegisterConnection(model.CapabilityConnectionConfig{
		Name:            "slow-cli",
		Kind:            model.CapabilityKindCLI,
		Command:         exe,
		BaseArgs:        []string{"-test.run=^TestWaitPollSlowCLIHelperProcess$", "--", "slow-wait-cli", "300"},
		Readback:        model.ReadbackBoundedPoll,
		PollIntervalMS:  1000,
		PollMaxAttempts: 5,
		Enabled:         true,
		Operations:      []model.CapabilityOperationSpec{{Name: "status", Exposure: model.ExposureAlways}},
	}); regErr != nil {
		t.Fatalf("RegisterConnection: %v", regErr)
	}

	// Register 5 waits (NextCheckAt = now + 1s).
	for i := range 5 {
		if _, wErr := eng.Capabilities().RegisterWait(model.CapabilityWaitSpec{
			ID:             fmt.Sprintf("w-live-%02d", i),
			Connection:     "slow-cli",
			Operation:      "status",
			ObjectRef:      fmt.Sprintf("bench/live#%d", i+1),
			TargetRevision: "sha-bench-1",
			Condition:      model.CapabilityWaitCondition{ReviewDecision: "APPROVED"},
			PollIntervalMS: 1000,
		}); wErr != nil {
			t.Fatalf("RegisterWait %d: %v", i, wErr)
		}
	}

	// Advance clock by 2s so all 5 waits become immediately due on the next 50ms tick.
	offsetMu.Lock()
	extraOffset = 2 * time.Second
	offsetMu.Unlock()

	// Wait until the live schedulerLoop has started the background wait poll pass.
	waitForCondition(t, 2*time.Second, "background wait poll pass active", func() bool {
		return eng.pollingWaits.Load()
	})

	// Schedule a reminder due 60ms from now while the 5 slow CLI waits are actively polling.
	owner := p212OwnerCaller()
	fireAt := nowFn().Add(60 * time.Millisecond)
	fireWall := time.Now().Add(60 * time.Millisecond)
	_, remErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionReminderAdd,
		Params: json.RawMessage(fmt.Sprintf(`{"text":"timely reminder","fire_at":%q}`, fireAt.Format(time.RFC3339Nano))),
	})
	if remErr != nil {
		t.Fatalf("ActionReminderAdd: %v", remErr)
	}

	waitForCondition(t, 2*time.Second, "reminder trigger confirmed", func() bool {
		trigs, _ := eng.store.ListReminderTriggers("", false)
		return len(trigs) == 1 && trigs[0].Status == model.ReminderTriggerConfirmed
	})
	delay := time.Since(fireWall)
	t.Logf("live 50ms schedulerLoop reminder delay with 5x300ms CLI waits: %s", delay.Round(100*time.Microsecond))
	// Must fire within ~1 scheduler tick (+ small polling/scheduling margin), never stalled by 300ms-1500ms polls.
	if delay > 120*time.Millisecond {
		t.Fatalf("reminder delayed by %s (>120ms) during slow capability polls", delay)
	}

	// Ensure all 5 background waits also finish cleanly.
	waitForCondition(t, 5*time.Second, "all 5 live waits satisfied", func() bool {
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
	defer eng.Close()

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
	defer eng.Close()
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
