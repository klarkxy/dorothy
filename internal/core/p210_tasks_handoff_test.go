package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
)

// --- Deterministic P2-10 test doubles (D158) ---

type p210MockExternalClient struct {
	mu          sync.Mutex
	queryCalls  []model.ExternalTaskRef
	cancelCalls []model.ExternalTaskRef
	onQuery     func(ref model.ExternalTaskRef) (ExternalTaskState, error)
	onCancel    func(ref model.ExternalTaskRef) (ExternalCancelResult, error)
}

func (m *p210MockExternalClient) QueryExternalTask(_ context.Context, ref model.ExternalTaskRef) (ExternalTaskState, error) {
	m.mu.Lock()
	m.queryCalls = append(m.queryCalls, ref)
	fn := m.onQuery
	m.mu.Unlock()
	if fn != nil {
		return fn(ref)
	}
	return ExternalTaskState{RemoteStatus: "in_progress"}, nil
}

func (m *p210MockExternalClient) CancelExternalTask(_ context.Context, ref model.ExternalTaskRef) (ExternalCancelResult, error) {
	m.mu.Lock()
	m.cancelCalls = append(m.cancelCalls, ref)
	fn := m.onCancel
	m.mu.Unlock()
	if fn != nil {
		return fn(ref)
	}
	return ExternalCancelResult{ConfirmedCancelled: true, RemoteStatus: "cancelled"}, nil
}

type p210MockWriteVerifier struct {
	mu       sync.Mutex
	calls    []model.PendingExternalOp
	onVerify func(op model.PendingExternalOp) (ExternalWriteVerifyResult, error)
}

func (m *p210MockWriteVerifier) VerifyExternalWrite(_ context.Context, op model.PendingExternalOp) (ExternalWriteVerifyResult, error) {
	m.mu.Lock()
	m.calls = append(m.calls, op)
	fn := m.onVerify
	m.mu.Unlock()
	if fn != nil {
		return fn(op)
	}
	return ExternalWriteVerifyResult{Status: model.PendingOpDispatchedUnverified}, nil
}

type p210MockJudge struct {
	mu      sync.Mutex
	calls   []DotTakeoverJudgmentInput
	onJudge func(in DotTakeoverJudgmentInput) (DotTakeoverDecision, error)
}

func (m *p210MockJudge) JudgeTakeover(_ context.Context, in DotTakeoverJudgmentInput) (DotTakeoverDecision, error) {
	m.mu.Lock()
	m.calls = append(m.calls, in)
	fn := m.onJudge
	m.mu.Unlock()
	if fn != nil {
		return fn(in)
	}
	if len(in.EligibleCombos) == 0 {
		return DotTakeoverDecision{Proceed: false, WaitingReason: "no_eligible_combo"}, nil
	}
	return DotTakeoverDecision{
		Proceed: true,
		Harness: in.EligibleCombos[0].Harness,
		Model:   in.EligibleCombos[0].Model,
		Reason:  "mock_dot_selected",
	}, nil
}

func p210BoolPtr(v bool) *bool { return &v }

func startP210Engine(t *testing.T, dataDir string, mutCfg func(*model.AppConfig), optsMut func(*EngineOptions)) *Engine {
	t.Helper()
	cfg := model.DefaultConfig(dataDir)
	cfg.WorkspaceDir = filepath.Join(dataDir, "workspace")
	cfg.Harness.Kind = "main-cli"
	cfg.Harness.Model = "MainModel"
	cfg.Harness.Effort = "low"
	if mutCfg != nil {
		mutCfg(&cfg)
	}
	opts := EngineOptions{
		Config:     cfg,
		ConfigPath: filepath.Join(dataDir, "config.json"),
		NewACPClient: func() acpclient.SessionRunner {
			return &p208MockRunner{}
		},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent {
			return nil
		},
	}
	if optsMut != nil {
		optsMut(&opts)
	}
	eng, err := NewEngine(opts)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("start engine: %v", err)
	}
	return eng
}

func p210PolicyAllowAutonomous(harnessID string, models ...model.ModelPermissionRule) model.HarnessPolicy {
	p := model.DefaultHarnessPolicy(harnessID)
	p.Mode = model.PolicyModeAllowlist
	for _, r := range models {
		r.PresentInCatalog = true
		p.Models[r.ModelID] = r
	}
	return p
}

func p210OwnerCaller() model.CallerIdentity {
	return model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}
}

// TestP210_V212_WriteDisconnectRestartVerifyNoReplay verifies V2-12:
// External write dispatched -> disconnect & restart -> target & request ref survive ->
// unknown remote state keeps needs_verification without replaying -> duplicate write blocked ->
// verified remote creation reuses ref cleanly.
func TestP210_V212_WriteDisconnectRestartVerifyNoReplay(t *testing.T) {
	dataDir := t.TempDir()
	ctx := context.Background()
	owner := p210OwnerCaller()

	eng1 := startP210Engine(t, dataDir, nil, nil)
	ws, _, err := eng1.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
		RootPath: filepath.Join(dataDir, "repo-a"),
		Name:     "repo-a",
	})
	if err != nil {
		t.Fatalf("resolve workspace: %v", err)
	}

	// Create task + attempt 1.
	createResp, execErr := eng1.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
		Action: model.ActionTaskCreate,
		Params: mustMarshalRaw(t, model.TaskCreateRequest{
			ID:                "task-v212",
			Title:             "Publish release tag",
			WorkspaceID:       ws.ID,
			AnchorMasterMsgID: "m-v212",
			Harness:           "a-cli",
			Model:             "Neon",
		}),
	})
	if execErr != nil {
		t.Fatalf("create task: %v", execErr)
	}
	_ = createResp
	_, att1, execErr := eng1.StartTaskAttempt(owner, "task-v212", model.TaskAttempt{
		SegmentID:    "seg-v212-1",
		Harness:      "a-cli",
		Model:        "Neon",
		WorktreePath: ws.RootPath,
	}, nil)
	if execErr != nil {
		t.Fatalf("start attempt: %v", execErr)
	}

	// Dispatch external write and simulate disconnect right after dispatch.
	_, _, op, execErr := eng1.BeginTaskExternalOp(owner, "task-v212", att1.ID, model.PendingExternalOp{
		OpID:      "req-write-001",
		Action:    "external_write",
		TargetRef: "repo:dorothy#release-v2",
		Status:    model.PendingOpDispatchedUnverified,
	})
	if execErr != nil {
		t.Fatalf("begin external op: %v", execErr)
	}
	if op.OpID != "req-write-001" || op.TargetRef != "repo:dorothy#release-v2" {
		t.Fatalf("unexpected op: %+v", op)
	}

	// Simulate Core crash/restart before receiving response.
	if err := eng1.Close(); err != nil {
		t.Fatalf("close eng1: %v", err)
	}

	remoteKnown := false
	verifier := &p210MockWriteVerifier{
		onVerify: func(op model.PendingExternalOp) (ExternalWriteVerifyResult, error) {
			if !remoteKnown {
				return ExternalWriteVerifyResult{
					Status:   model.PendingOpDispatchedUnverified,
					Evidence: "remote API unreachable",
				}, errors.New("network timeout")
			}
			return ExternalWriteVerifyResult{
				Status:    model.PendingOpVerifiedCreated,
				ResultRef: "release#v2.0.0",
				Evidence:  "found existing release created by req-write-001",
			}, nil
		},
	}
	eng2 := startP210Engine(t, dataDir, nil, func(o *EngineOptions) {
		o.ExternalWriteVerifier = verifier
	})
	defer func() { _ = eng2.Close() }()

	// After restart: target & request ref are preserved, duplicate write is blocked!
	attResp, execErr := eng2.GetTaskAttempts("task-v212")
	if execErr != nil {
		t.Fatalf("get attempts after restart: %v", execErr)
	}
	if len(attResp.PendingOps) != 1 || attResp.PendingOps[0].OpID != "req-write-001" || attResp.PendingOps[0].TargetRef != "repo:dorothy#release-v2" {
		t.Fatalf("V2-12 violated: pending op target/ref lost after restart: %+v", attResp.PendingOps)
	}
	if _, _, _, dupErr := eng2.BeginTaskExternalOp(owner, "task-v212", att1.ID, model.PendingExternalOp{
		OpID:      "req-write-002",
		Action:    "external_write",
		TargetRef: "repo:dorothy#release-v2",
	}); dupErr == nil || dupErr.Code != "unverified_external_write" {
		t.Fatalf("V2-12 violated: expected duplicate write blocked with unverified_external_write, got %v", dupErr)
	}

	// Verify while remote has no evidence -> stays needs_verification, does NOT replay!
	vRes1, execErr := eng2.VerifyTaskExternalOp(ctx, owner, "task-v212", model.TaskExternalOpVerifyRequest{
		OpID:              "req-write-001",
		UseRemoteVerifier: true,
	})
	if execErr != nil {
		t.Fatalf("verify 1: %v", execErr)
	}
	if !vRes1.StillLocked || vRes1.Task.Status != "needs_verification" || !vRes1.Task.NeedsVerification {
		t.Fatalf("V2-12 violated: unknown outcome must stay needs_verification & locked, got %+v", vRes1)
	}

	// Blind retry attempt while unknown outcome persists must be stopped & stay needs_verification!
	retryRes, execErr := eng2.HandleTaskAttemptFailure(ctx, owner, "task-v212", model.TaskRetryRequest{
		AttemptID: att1.ID,
		ErrorText: "503 temporarily unavailable",
	})
	if execErr != nil {
		t.Fatalf("retry check: %v", execErr)
	}
	if retryRes.Retried || retryRes.Disposition != model.DispositionWaitAndVerify {
		t.Fatalf("V2-12 violated: blind retry must be blocked while write outcome unknown, got %+v", retryRes)
	}

	// Now remote confirms release was created -> verified_created, ref reused, no duplicate write allowed!
	remoteKnown = true
	vRes2, execErr := eng2.VerifyTaskExternalOp(ctx, owner, "task-v212", model.TaskExternalOpVerifyRequest{
		OpID:              "req-write-001",
		UseRemoteVerifier: true,
	})
	if execErr != nil {
		t.Fatalf("verify 2: %v", execErr)
	}
	if vRes2.StillLocked || vRes2.ReusedRef != "release#v2.0.0" || vRes2.Task.NeedsVerification {
		t.Fatalf("V2-12 expected verified_created with reused ref, got %+v", vRes2)
	}
	if _, _, _, dupAfterConfirm := eng2.BeginTaskExternalOp(owner, "task-v212", att1.ID, model.PendingExternalOp{
		OpID:      "req-write-003",
		Action:    "external_write",
		TargetRef: "repo:dorothy#release-v2",
	}); dupAfterConfirm == nil || dupAfterConfirm.Code != "external_write_already_confirmed" {
		t.Fatalf("V2-12 violated: expected duplicate write rejected after confirmation, got %v", dupAfterConfirm)
	}
}

// TestP210_V213_InternalAndExternalA42B42CancelAndCompletionRace verifies V2-13:
// Internal task + external A/42 and B/42 -> close/reopen client -> cancel B (offline & race) ->
// never misroutes to A, completion wins race, stale/out-of-order updates cannot overwrite,
// duplicate completions notify once, and view/API/snapshot stay consistent.
func TestP210_V213_InternalAndExternalA42B42CancelAndCompletionRace(t *testing.T) {
	dataDir := t.TempDir()
	ctx := context.Background()
	owner := p210OwnerCaller()

	bOffline := true
	raceCompleteB := false
	var eng *Engine

	extClient := &p210MockExternalClient{
		onCancel: func(ref model.ExternalTaskRef) (ExternalCancelResult, error) {
			if ref.Connection == "B" && bOffline {
				return ExternalCancelResult{Offline: true, Evidence: "tool B offline"}, errors.New("tool B unreachable")
			}
			if ref.Connection == "B" && raceCompleteB {
				// Simulate remote completion racing ahead before cancel reaches B!
				_, _ = eng.ReceiveExternalTaskEvent("B", "42", ExternalTaskEvent{
					EventID:   "ev-b-complete-1",
					RemoteSeq: 10,
					Status:    "completed",
					Summary:   "B/42 review passed before cancel",
					Evidence:  "remote_final_approved",
				})
				return ExternalCancelResult{
					AlreadyCompleted: true,
					RemoteStatus:     "completed",
					RemoteSeq:        10,
					Evidence:         "remote_final_approved",
				}, nil
			}
			return ExternalCancelResult{ConfirmedCancelled: true, RemoteStatus: "cancelled"}, nil
		},
	}

	eng = startP210Engine(t, dataDir, nil, func(o *EngineOptions) {
		o.ExternalTaskClient = extClient
	})
	defer func() { _ = eng.Close() }()

	// Create 1 internal task + 2 external tasks with colliding remote ID "42": A/42 and B/42.
	for _, req := range []model.TaskCreateRequest{
		{ID: "task-int-1", Kind: model.TaskKindInternalFork, Title: "Internal refactor"},
		{
			ID:    "task-ext-a42",
			Kind:  model.TaskKindExternalWorkflow,
			Title: "External A review 42",
			ExternalRef: &model.ExternalTaskRef{
				Connection:     "A",
				Account:        "acct-a",
				RemoteID:       "42",
				RemoteObject:   "review",
				RequestRef:     "req-a-42",
				SupportsQuery:  true,
				SupportsCancel: true,
				RemoteStatus:   "running",
			},
		},
		{
			ID:    "task-ext-b42",
			Kind:  model.TaskKindExternalWorkflow,
			Title: "External B review 42",
			ExternalRef: &model.ExternalTaskRef{
				Connection:     "B",
				Account:        "acct-b",
				RemoteID:       "42",
				RemoteObject:   "review",
				RequestRef:     "req-b-42",
				SupportsQuery:  true,
				SupportsCancel: true,
				RemoteStatus:   "running",
			},
		},
	} {
		if _, execErr := eng.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
			Action: model.ActionTaskCreate,
			Params: mustMarshalRaw(t, req),
		}); execErr != nil {
			t.Fatalf("create task %s: %v", req.ID, execErr)
		}
	}

	// Simulate closing view/client and reopening: all 3 tasks intact, zero duplicate execution.
	cl := eng.AttachClient(model.ClientAttachRequest{ClientID: "board-1", Kind: model.ClientKindDesktop})
	eng.DetachClient(cl.ClientID)
	snap := eng.Snapshot()
	if len(snap.Tasks) != 3 {
		t.Fatalf("V2-13: expected 3 tasks after close/reopen, got %d", len(snap.Tasks))
	}

	// Cancel B/42 while B is offline -> preserves state & LastCheckedAt, NEVER touches A/42!
	bAfterOffline, execErr := eng.CancelTaskManaged(ctx, owner, "task-ext-b42", model.TaskCancelRequest{Reason: "master_cancel_b"})
	if execErr != nil {
		t.Fatalf("cancel B offline: %v", execErr)
	}
	if !bAfterOffline.NeedsVerification || bAfterOffline.Status != "needs_verification" || bAfterOffline.ExternalRef == nil || !bAfterOffline.ExternalRef.Offline || bAfterOffline.ExternalRef.LastCheckedAt.IsZero() {
		t.Fatalf("V2-13: expected B offline needs_verification + LastCheckedAt, got %+v", bAfterOffline)
	}
	extClient.mu.Lock()
	for _, call := range extClient.cancelCalls {
		if call.Connection != "B" || call.RemoteID != "42" {
			t.Fatalf("V2-13 violated: cancel misrouted to %s/%s", call.Connection, call.RemoteID)
		}
	}
	extClient.mu.Unlock()
	taskA, _, _ := eng.loadTaskAuthoritative("task-ext-a42")
	if taskA.Status != "in_progress" || taskA.Cancelling {
		t.Fatalf("V2-13 violated: A/42 was unexpectedly affected: %+v", taskA)
	}

	// Now B comes online and completion races ahead during cancel!
	bOffline = false
	raceCompleteB = true
	bAfterRace, execErr := eng.CancelTaskManaged(ctx, owner, "task-ext-b42", model.TaskCancelRequest{Reason: "retry_cancel_b"})
	if execErr != nil {
		t.Fatalf("cancel B during completion race: %v", execErr)
	}
	if bAfterRace.Status != "completed" || bAfterRace.Cancelling || !bAfterRace.CompletionNotified {
		t.Fatalf("V2-13 violated: verified completion must win cancel race, got %+v", bAfterRace)
	}

	// Out-of-order stale progress (seq 5) & duplicate completion (seq 10) must NOT overwrite or re-notify!
	staleRes, execErr := eng.ReceiveExternalTaskEvent("B", "42", ExternalTaskEvent{
		EventID:   "ev-b-stale-progress",
		RemoteSeq: 5,
		Status:    "in_progress",
		Summary:   "stale running status",
	})
	if execErr != nil || staleRes.Accepted || !staleRes.Stale || staleRes.Task.Status != "completed" {
		t.Fatalf("V2-13 violated: stale progress must be rejected without overwriting completed, got res=%+v err=%v", staleRes, execErr)
	}
	dupCompRes, execErr := eng.ReceiveExternalTaskEvent("B", "42", ExternalTaskEvent{
		EventID:   "ev-b-dup-complete",
		RemoteSeq: 10,
		Status:    "completed",
		Summary:   "duplicate completion",
	})
	if execErr != nil || dupCompRes.Accepted || dupCompRes.Notified || !dupCompRes.Stale {
		t.Fatalf("V2-13 violated: duplicate completion must not trigger second notification, got res=%+v err=%v", dupCompRes, execErr)
	}

	// Snapshot, ActionTaskGet, and authoritative task all agree on identical conclusion!
	getResp, execErr := eng.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
		Action:   model.ActionTaskGet,
		TargetID: "task-ext-b42",
	})
	if execErr != nil {
		t.Fatalf("task get: %v", execErr)
	}
	gotB := getResp.Data.(model.ManagedTask)
	snap2 := eng.Snapshot()
	var snapB model.ManagedTask
	for _, tk := range snap2.Tasks {
		if tk.ID == "task-ext-b42" {
			snapB = tk
		}
	}
	if gotB.Status != "completed" || snapB.Status != "completed" || gotB.Version != snapB.Version {
		t.Fatalf("V2-13 violated: view/snapshot/API diverged: get=%+v snap=%+v", gotB, snapB)
	}
}

// TestP210_V249_ClientDisconnectExecutorExitCoreStop verifies V2-49:
//  1. Disconnecting local client does NOT cancel active tasks.
//  2. Stopping local executor process transitions lease/task/attempt to needs_verification
//     (blocks takeover/completion until verified, does NOT falsely cancel).
//  3. Stopping/disconnecting Core never allows a second authoritative Core copy on the same DataDir.
func TestP210_V249_ClientDisconnectExecutorExitCoreStop(t *testing.T) {
	dataDir := t.TempDir()
	ctx := context.Background()
	owner := p210OwnerCaller()

	eng := startP210Engine(t, dataDir, nil, nil)
	defer func() { _ = eng.Close() }()

	ws, _, err := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
		RootPath: filepath.Join(dataDir, "wt-v249"),
		Name:     "wt-v249",
	})
	if err != nil {
		t.Fatalf("resolve workspace: %v", err)
	}
	if _, execErr := eng.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
		Action: model.ActionTaskCreate,
		Params: mustMarshalRaw(t, model.TaskCreateRequest{
			ID:          "task-v249",
			Title:       "Long-running build task",
			WorkspaceID: ws.ID,
		}),
	}); execErr != nil {
		t.Fatalf("create task: %v", execErr)
	}
	_, att1, execErr := eng.StartTaskAttempt(owner, "task-v249", model.TaskAttempt{
		SegmentID:    "seg-v249-1",
		Harness:      "a-cli",
		Model:        "Neon",
		WorktreePath: ws.RootPath,
	}, nil)
	if execErr != nil {
		t.Fatalf("start attempt: %v", execErr)
	}
	if _, err := eng.AcquireWorktreeLease(ws.ID, model.WorktreeLeaseAcquireRequest{
		SegmentID: "seg-v249-1",
		AttemptID: att1.ID,
		TaskID:    "task-v249",
	}); err != nil {
		t.Fatalf("acquire worktree lease: %v", err)
	}

	// 1. Attach and disconnect local CLI client -> task remains in_progress (NOT cancelled!).
	cl := eng.AttachClient(model.ClientAttachRequest{ClientID: "cli-1", Kind: model.ClientKindCLI})
	eng.DetachClient(cl.ClientID)
	afterDetach, _, _ := eng.loadTaskAuthoritative("task-v249")
	if afterDetach.Status != "in_progress" {
		t.Fatalf("V2-49 violated: client disconnect must not cancel task, got %s", afterDetach.Status)
	}

	// 2. Local executor process exits unexpectedly -> transitions lease + task + attempt to needs_verification!
	afterExit, attAfterExit, execErr := eng.ReportTaskAttemptProcessExit("task-v249", att1.ID, "executor_sigkill")
	if execErr != nil {
		t.Fatalf("report process exit: %v", execErr)
	}
	if afterExit.Status != "needs_verification" || !afterExit.NeedsVerification || attAfterExit.Status != model.AttemptStatusWaitingVerification {
		t.Fatalf("V2-49 violated: expected needs_verification after executor exit, got task=%+v att=%+v", afterExit, attAfterExit)
	}
	// Concurrent takeover must be blocked until worktree lease is verified!
	toRes, execErr := eng.TakeoverTask(ctx, owner, "task-v249", model.TaskTakeoverRequest{
		TargetHarness: "b-cli",
		TargetModel:   "Neon",
	})
	if execErr != nil || toRes.TakenOver || !toRes.Blocked {
		t.Fatalf("V2-49 violated: takeover must be blocked while worktree lease is unverified, got res=%+v err=%v", toRes, execErr)
	}

	// Verify worktree lease clears needs_verification cleanly.
	if _, _, err := eng.VerifyWorktreeLease(ws.ID, model.WorktreeLeaseVerifyRequest{
		SegmentID:  "seg-v249-1",
		VerifiedBy: "owner",
		Evidence:   "git status clean",
		Release:    true,
	}); err != nil {
		t.Fatalf("verify worktree lease: %v", err)
	}

	// 3. Single-Core authority: attempting to start a second Core instance on the same DataDir
	// while the authoritative Core holds bbolt lock MUST fail (no second authoritative copy!).
	dupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, _, dupErr := StartLocal(dupCtx, LocalOptions{
		DataDir:    dataDir,
		Standalone: false,
	}); dupErr == nil {
		t.Fatalf("V2-49 violated: second Core instance must not acquire authority on active DataDir")
	}
}

// TestP210_V252_BoundedRetryRestartCancelAndPermissionDenied verifies V2-52:
// - Temporary unaccepted errors retry ONLY on original (harness, model) combo.
// - Restarting Core preserves persisted retry count (never resets to 0).
// - Retries stop when budget exhausted (core-checkpoint sealed).
// - Owner cancellation and permission/policy denial stop immediately without retry or harness switching.
// - Quota exhaustion stops immediately and reports ONCE.
func TestP210_V252_BoundedRetryRestartCancelAndPermissionDenied(t *testing.T) {
	dataDir := t.TempDir()
	ctx := context.Background()
	owner := p210OwnerCaller()

	setupPolicies := func(cfg *model.AppConfig) {
		cfg.HarnessPolicies = map[string]model.HarnessPolicy{
			"a-cli": p210PolicyAllowAutonomous("a-cli", model.ModelPermissionRule{
				ModelID: "Neon", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(true),
			}),
			"b-cli": p210PolicyAllowAutonomous("b-cli", model.ModelPermissionRule{
				ModelID: "Neon", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(true),
			}),
		}
	}

	eng1 := startP210Engine(t, dataDir, setupPolicies, nil)
	_, execErr := eng1.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
		Action: model.ActionTaskCreate,
		Params: mustMarshalRaw(t, model.TaskCreateRequest{
			ID:      "task-v252-retry",
			Title:   "Retry bounded temp errors",
			Harness: "a-cli",
			Model:   "Neon",
		}),
	})
	if execErr != nil {
		t.Fatalf("create task: %v", execErr)
	}
	_, att1, execErr := eng1.StartTaskAttempt(owner, "task-v252-retry", model.TaskAttempt{
		Harness:    "a-cli",
		Model:      "Neon",
		MaxRetries: 2,
	}, nil)
	if execErr != nil {
		t.Fatalf("start attempt: %v", execErr)
	}

	// Retry #1 on original (a-cli, Neon).
	r1, execErr := eng1.HandleTaskAttemptFailure(ctx, owner, "task-v252-retry", model.TaskRetryRequest{
		AttemptID: att1.ID,
		ErrorText: "503 temporarily unavailable (unaccepted)",
	})
	if execErr != nil || !r1.Retried || r1.RetryCount != 1 || r1.Attempt.Harness != "a-cli" || r1.Attempt.Model != "Neon" {
		t.Fatalf("V2-52: expected retry 1/2 on original a-cli/Neon, got res=%+v err=%v", r1, execErr)
	}

	// Restart Core mid-retry! Retry count MUST survive restart!
	if err := eng1.Close(); err != nil {
		t.Fatalf("close eng1: %v", err)
	}
	eng2 := startP210Engine(t, dataDir, setupPolicies, nil)
	defer func() { _ = eng2.Close() }()

	// Retry #2 after restart -> count continues at 2 (NOT reset to 1!), still a-cli/Neon!
	r2, execErr := eng2.HandleTaskAttemptFailure(ctx, owner, "task-v252-retry", model.TaskRetryRequest{
		AttemptID: att1.ID,
		ErrorText: "connection refused before acceptance",
	})
	if execErr != nil || !r2.Retried || r2.RetryCount != 2 || r2.Task.CumulativeRetries != 2 || r2.Attempt.Harness != "a-cli" {
		t.Fatalf("V2-52 violated: restart must preserve retry count (2) on original combo, got res=%+v err=%v", r2, execErr)
	}

	// Failure #3 -> budget exhausted (2/2), stops retrying without switching harness!
	r3, execErr := eng2.HandleTaskAttemptFailure(ctx, owner, "task-v252-retry", model.TaskRetryRequest{
		AttemptID: att1.ID,
		ErrorText: "503 temporarily unavailable",
	})
	if execErr != nil || r3.Retried || !r3.Stopped || r3.Attempt.Harness != "a-cli" || r3.Task.Status != "blocked" {
		t.Fatalf("V2-52 violated: expected stop at retry budget exhaustion without switching harness, got res=%+v err=%v", r3, execErr)
	}

	// Owner cancel case: stops immediately, zero retries, cannot be retried afterwards!
	_, _ = eng2.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
		Action: model.ActionTaskCreate,
		Params: mustMarshalRaw(t, model.TaskCreateRequest{ID: "task-v252-cancel", Title: "Owner cancel test", Harness: "a-cli", Model: "Neon"}),
	})
	_, attCancel, _ := eng2.StartTaskAttempt(owner, "task-v252-cancel", model.TaskAttempt{Harness: "a-cli", Model: "Neon", MaxRetries: 2}, nil)
	rc, execErr := eng2.HandleTaskAttemptFailure(ctx, owner, "task-v252-cancel", model.TaskRetryRequest{
		AttemptID:      attCancel.ID,
		ExplicitCancel: true,
		ErrorText:      "master cancelled",
	})
	if execErr != nil || rc.Retried || !rc.Stopped || rc.FailureClass != model.FailureOwnerCancelled || rc.Task.Status != "cancelled" {
		t.Fatalf("V2-52 violated: owner cancel must stop immediately, got res=%+v err=%v", rc, execErr)
	}
	if _, reErr := eng2.HandleTaskAttemptFailure(ctx, owner, "task-v252-cancel", model.TaskRetryRequest{
		AttemptID: attCancel.ID,
		ErrorText: "503 temporarily unavailable",
	}); reErr == nil || reErr.Code != "task_terminal" {
		t.Fatalf("V2-52 violated: cancelled task must never auto-retry, got %v", reErr)
	}

	// Permission denial case: stops immediately, zero retries, never switches harness!
	_, _ = eng2.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
		Action: model.ActionTaskCreate,
		Params: mustMarshalRaw(t, model.TaskCreateRequest{ID: "task-v252-perm", Title: "Permission denied test", Harness: "a-cli", Model: "Neon"}),
	})
	_, attPerm, _ := eng2.StartTaskAttempt(owner, "task-v252-perm", model.TaskAttempt{Harness: "a-cli", Model: "Neon", MaxRetries: 2}, nil)
	rp, execErr := eng2.HandleTaskAttemptFailure(ctx, owner, "task-v252-perm", model.TaskRetryRequest{
		AttemptID: attPerm.ID,
		ErrorText: "403 permission denied: forbidden resource",
	})
	if execErr != nil || rp.Retried || !rp.Stopped || rp.FailureClass != model.FailurePermissionDenied || rp.Attempt.RetryCount != 0 {
		t.Fatalf("V2-52 violated: permission denial must stop immediately with 0 retries, got res=%+v err=%v", rp, execErr)
	}

	// Quota exhaustion case: stops immediately and reports ONCE (QuotaReported=true)!
	_, _ = eng2.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
		Action: model.ActionTaskCreate,
		Params: mustMarshalRaw(t, model.TaskCreateRequest{ID: "task-v252-quota", Title: "Quota once test", Harness: "a-cli", Model: "Neon"}),
	})
	_, attQuota, _ := eng2.StartTaskAttempt(owner, "task-v252-quota", model.TaskAttempt{Harness: "a-cli", Model: "Neon", MaxRetries: 2}, nil)
	rq, execErr := eng2.HandleTaskAttemptFailure(ctx, owner, "task-v252-quota", model.TaskRetryRequest{
		AttemptID: attQuota.ID,
		ErrorText: "insufficient_quota on a-cli/Neon",
	})
	if execErr != nil || rq.Retried || !rq.Stopped || rq.FailureClass != model.FailureQuotaExhausted || !rq.ReportedOnce || !rq.Attempt.QuotaReported {
		t.Fatalf("V2-52 violated: quota exhaustion must stop & report once, got res=%+v err=%v", rq, execErr)
	}
}

// TestP210_V253_CrossHarnessForkTakeoverSameNamedNeon verifies V2-53:
// A CLI / Neon task fork B1 exhausts quota -> B1 sealed via core-checkpoint (0 calls to exhausted A) ->
// Dot selects B CLI / Neon -> same task card gets Attempt 2 + forked segment B2 preserving anchor,
// acceptance criteria, B1 factual checkpoint -> main segment model selection unchanged ->
// late receipts from sealed B1 fenced out -> B2 completes and dynamically merges into main.
func TestP210_V253_CrossHarnessForkTakeoverSameNamedNeon(t *testing.T) {
	dataDir := t.TempDir()
	ctx := context.Background()
	owner := p210OwnerCaller()

	var aPromptCalls atomic.Int32
	wt1 := filepath.Join(dataDir, "wt-a")
	wt2 := filepath.Join(dataDir, "wt-b")
	if err := os.MkdirAll(wt1, 0o755); err != nil {
		t.Fatalf("mkdir wt1: %v", err)
	}
	if err := os.MkdirAll(wt2, 0o755); err != nil {
		t.Fatalf("mkdir wt2: %v", err)
	}

	judge := &p210MockJudge{
		onJudge: func(in DotTakeoverJudgmentInput) (DotTakeoverDecision, error) {
			for _, c := range in.EligibleCombos {
				if c.Harness == "b-cli" && c.Model == "Neon" {
					return DotTakeoverDecision{
						Proceed: true,
						Harness: "b-cli",
						Model:   "Neon",
						Reason:  "A CLI / Neon exhausted quota; Dot selected B CLI / Neon",
					}, nil
				}
			}
			return DotTakeoverDecision{Proceed: false, WaitingReason: "b-cli/Neon not eligible"}, nil
		},
	}

	eng := startP210Engine(t, dataDir, func(cfg *model.AppConfig) {
		cfg.Harness.Kind = "main-cli"
		cfg.Harness.Model = "MainModel"
		cfg.HarnessPolicies = map[string]model.HarnessPolicy{
			"main-cli": p210PolicyAllowAutonomous("main-cli", model.ModelPermissionRule{
				ModelID: "MainModel", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(true),
			}),
			"a-cli": p210PolicyAllowAutonomous("a-cli", model.ModelPermissionRule{
				ModelID: "Neon", DisplayName: "Neon", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(true),
			}),
			"b-cli": p210PolicyAllowAutonomous("b-cli", model.ModelPermissionRule{
				ModelID: "Neon", DisplayName: "Neon", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(true),
			}),
		}
		pA := cfg.HarnessPolicies["a-cli"]
		pA.LoginEnvFingerprint = "login-fp-a"
		cfg.HarnessPolicies["a-cli"] = pA
		pB := cfg.HarnessPolicies["b-cli"]
		pB.LoginEnvFingerprint = "login-fp-b"
		cfg.HarnessPolicies["b-cli"] = pB
	}, func(o *EngineOptions) {
		o.DotTakeoverJudge = judge
		o.NewACPClient = func() acpclient.SessionRunner {
			return &p208MockRunner{
				onPrompt: func(_ context.Context, _ string, _ string, _ func(model.TurnEvent)) (string, error) {
					aPromptCalls.Add(1)
					return "ok", nil
				},
			}
		}
	})
	defer func() { _ = eng.Close() }()

	ws, _, err := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: wt1, Name: "proj"})
	if err != nil {
		t.Fatalf("resolve workspace: %v", err)
	}

	// Create task T anchored to master's demand message.
	_, execErr := eng.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
		Action: model.ActionTaskCreate,
		Params: mustMarshalRaw(t, model.TaskCreateRequest{
			ID:                 "task-v253",
			Title:              "Modify settings page and submit PR",
			WorkspaceID:        ws.ID,
			AnchorMasterMsgID:  "master-msg-001",
			AcceptanceCriteria: []string{"settings page updated", "unit tests green"},
			Harness:            "a-cli",
			Model:              "Neon",
		}),
	})
	if execErr != nil {
		t.Fatalf("create task: %v", execErr)
	}

	// Fork initial task segment B1 on A CLI / Neon.
	forkB1, grantB1, execErr := eng.ForkSegmentWithGrant(ctx, owner, model.SegmentForkRequest{
		ParentSegmentID:   "main",
		BranchRef:         "task/v253-att-1",
		Role:              model.SegmentRoleTask,
		AnchorMasterMsgID: "master-msg-001",
		WorkspaceID:       ws.ID,
		WorkspaceDir:      wt1,
		TaskID:            "task-v253",
		Harness:           "a-cli",
		Model:             "Neon",
	})
	if execErr != nil {
		t.Fatalf("fork B1: %v", execErr)
	}
	_, att1, execErr := eng.StartTaskAttempt(owner, "task-v253", model.TaskAttempt{
		SegmentID:           forkB1.Segment.SegmentID,
		BranchRef:           forkB1.Branch.Ref,
		Harness:             "a-cli",
		Model:               "Neon",
		WorktreePath:        wt1,
		LoginEnvFingerprint: "login-fp-a",
	}, nil)
	if execErr != nil {
		t.Fatalf("start attempt 1: %v", execErr)
	}

	// B1 hits quota exhaustion -> sealed via core-checkpoint with ZERO calls to exhausted A!
	failRes, execErr := eng.HandleTaskAttemptFailure(ctx, owner, "task-v253", model.TaskRetryRequest{
		AttemptID: att1.ID,
		ErrorText: "quota exceeded on a-cli/Neon",
	})
	if execErr != nil || !failRes.Stopped || !failRes.ReportedOnce {
		t.Fatalf("V2-53: expected quota failure stop & report once, got res=%+v err=%v", failRes, execErr)
	}
	if aPromptCalls.Load() != 0 {
		t.Fatalf("V2-53 violated: exhausted A model must receive 0 calls during core-checkpoint seal, got %d", aPromptCalls.Load())
	}
	b1Node, okB1, _ := eng.store.GetSegmentNode(forkB1.Segment.SegmentID)
	if !okB1 || b1Node.Status != model.SegmentStatusSealed || b1Node.Handoff == nil || b1Node.Handoff.Source != "core-checkpoint" {
		t.Fatalf("V2-53: expected B1 sealed via core-checkpoint, got %+v", b1Node)
	}

	// Old B1 attempt token must be immediately revoked!
	if _, authErr := eng.Auth().AuthenticateBearer("Bearer " + grantB1.Token); authErr == nil {
		t.Fatalf("V2-53 violated: sealed B1 attempt token must be rejected")
	}

	// Dot judges and takes over onto B CLI / Neon (isolated worktree wt2 & login fp-b).
	toRes, execErr := eng.TakeoverTask(ctx, owner, "task-v253", model.TaskTakeoverRequest{
		CandidateCombos: []model.HarnessModelCombo{
			{Harness: "a-cli", Model: "Neon"},
			{Harness: "b-cli", Model: "Neon"},
		},
		WorktreePath:        wt2,
		LoginEnvFingerprint: "login-fp-b",
		Reason:              "quota_exhausted_on_a_cli",
	})
	if execErr != nil || !toRes.TakenOver {
		t.Fatalf("V2-53: expected takeover onto b-cli/Neon, got res=%+v err=%v", toRes, execErr)
	}
	if toRes.Task.ID != "task-v253" || toRes.Task.AttemptCount != 2 || toRes.Task.ActiveEpoch != 2 {
		t.Fatalf("V2-53: expected same task ID with attempt 2 / epoch 2, got %+v", toRes.Task)
	}
	if toRes.NewSegment == nil || toRes.NewSegment.ParentSegmentID != forkB1.Segment.SegmentID || toRes.NewSegment.Harness != "b-cli" || toRes.NewSegment.Model != "Neon" {
		t.Fatalf("V2-53: expected new cross-harness segment B2 parented on B1, got %+v", toRes.NewSegment)
	}
	if toRes.NewSegment.AnchorMasterMsgID != "master-msg-001" {
		t.Fatalf("V2-53: expected anchor master msg preserved on B2, got %q", toRes.NewSegment.AnchorMasterMsgID)
	}

	// Main segment's model selection MUST remain untouched (main-cli / MainModel)!
	mainCfg := eng.getConfig()
	if mainCfg.Harness.Kind != "main-cli" || mainCfg.Harness.Model != "MainModel" {
		t.Fatalf("V2-53 violated: main model selection changed to %s/%s", mainCfg.Harness.Kind, mainCfg.Harness.Model)
	}

	// Late callback from old B1 / Attempt 1 / Epoch 1 MUST be fenced out and cannot overwrite B2!
	lateRes, execErr := eng.ProcessTaskAttemptCallback("task-v253", att1.ID, forkB1.Segment.SegmentID, att1.Epoch, AttemptCallback{
		CallbackID: "late-b1-cb",
		Kind:       "completion",
		Status:     "completed",
		Evidence:   "stale output from A",
	})
	if execErr != nil || lateRes.Accepted || !lateRes.Stale || lateRes.Notified || lateRes.Task.Status != "in_progress" {
		t.Fatalf("V2-53 violated: late B1 callback must be fenced out as stale audit only, got res=%+v err=%v", lateRes, execErr)
	}

	// B2 finishes and dynamically merges handoff into main!
	doneTask, mergeResp, execErr := eng.CompleteTaskAttemptAndMerge(
		ctx,
		owner,
		"task-v253",
		toRes.NewAttempt.ID,
		toRes.NewAttempt.Epoch,
		"main",
		"B2 (b-cli/Neon) completed remaining checks and merged",
		[]string{"PR#530"},
	)
	if execErr != nil || doneTask.Status != "completed" || !doneTask.CompletionNotified || mergeResp == nil {
		t.Fatalf("V2-53: expected B2 completion & dynamic merge into main, got task=%+v merge=%+v err=%v", doneTask, mergeResp, execErr)
	}
	if len(doneTask.StaleReceipts) != 1 {
		t.Fatalf("V2-53: expected 1 preserved stale receipt from B1, got %+v", doneTask.StaleReceipts)
	}
}

// TestP210_V254_DotJudgmentHardLimitsAndMissingJudge verifies V2-54:
// Task prefers M4; standing agreement allows considering DS4.1.
// 1. Paid restriction (ForbidPaid=true when DS4.1 is paid) overrides agreement -> blocked!
// 2. Data-scope conflict (RequiredDataScope="cn-private" vs DS4.1 "us-public") overrides agreement -> blocked!
// 3. Main Agent / Dot unavailable -> enters waiting_judge, ZERO automatic fallback chain!
// 4. Hard limits satisfied + Dot judge available -> Dot selects DS4.1 guided by agreement!
func TestP210_V254_DotJudgmentHardLimitsAndMissingJudge(t *testing.T) {
	dataDir := t.TempDir()
	ctx := context.Background()
	owner := p210OwnerCaller()

	wt1 := filepath.Join(dataDir, "wt-1")
	wt2 := filepath.Join(dataDir, "wt-2")
	_ = os.MkdirAll(wt1, 0o755)
	_ = os.MkdirAll(wt2, 0o755)

	judge := &p210MockJudge{
		onJudge: func(in DotTakeoverJudgmentInput) (DotTakeoverDecision, error) {
			// Dot checks standing agreements and selects DS4.1 if Core deemed it eligible.
			for _, c := range in.EligibleCombos {
				if c.Model == "DS4.1" {
					return DotTakeoverDecision{
						Proceed: true,
						Harness: c.Harness,
						Model:   c.Model,
						Reason:  "agreement allows DS4.1 when M4 exhausted",
					}, nil
				}
			}
			return DotTakeoverDecision{Proceed: false, WaitingReason: "DS4.1 not eligible"}, nil
		},
	}

	eng := startP210Engine(t, dataDir, func(cfg *model.AppConfig) {
		cfg.Harness.Kind = "main-cli"
		cfg.Harness.Model = "MainModel"
		cfg.HarnessPolicies = map[string]model.HarnessPolicy{
			"main-cli": p210PolicyAllowAutonomous("main-cli", model.ModelPermissionRule{
				ModelID: "MainModel", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(true),
			}),
			"a-cli": p210PolicyAllowAutonomous("a-cli", model.ModelPermissionRule{
				ModelID: "M4", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(true), Paid: false, DataScope: "cn-private",
			}),
			"b-cli": p210PolicyAllowAutonomous("b-cli", model.ModelPermissionRule{
				ModelID: "DS4.1", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(true), Paid: true, DataScope: "us-public",
			}),
		}
	}, func(o *EngineOptions) {
		o.DotTakeoverJudge = judge
	})
	defer func() { _ = eng.Close() }()

	// Seed verified master message & standing agreement: "普通施工优先 M4，额度用完可考虑 DS4.1".
	masterMsg, err := eng.history.Append(model.SpeakerMaster, "普通施工优先 M4，额度用完可考虑 DS4.1", "", "")
	if err != nil {
		t.Fatalf("append master msg: %v", err)
	}
	if _, err := eng.store.AddAgreement("普通施工优先 M4，额度用完可考虑 DS4.1", masterMsg.ID, masterMsg.Text); err != nil {
		t.Fatalf("add agreement: %v", err)
	}

	// Case 1: Paid restriction blocks paid DS4.1 despite standing agreement!
	_, _ = eng.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
		Action: model.ActionTaskCreate,
		Params: mustMarshalRaw(t, model.TaskCreateRequest{
			ID:             "task-v254-paid",
			Title:          "No paid fallback task",
			PreferredModel: "M4",
			ModelConstraints: &model.ModelInvocationConstraints{
				ForbidPaid: true,
			},
			Harness: "a-cli",
			Model:   "M4",
		}),
	})
	_, attPaid, _ := eng.StartTaskAttempt(owner, "task-v254-paid", model.TaskAttempt{Harness: "a-cli", Model: "M4", WorktreePath: wt1}, nil)
	_, _ = eng.HandleTaskAttemptFailure(ctx, owner, "task-v254-paid", model.TaskRetryRequest{AttemptID: attPaid.ID, ErrorText: "quota exhausted"})

	resPaid, execErr := eng.TakeoverTask(ctx, owner, "task-v254-paid", model.TaskTakeoverRequest{
		CandidateCombos: []model.HarnessModelCombo{
			{Harness: "a-cli", Model: "M4"},
			{Harness: "b-cli", Model: "DS4.1"},
		},
		WorktreePath: wt2,
	})
	if execErr != nil || resPaid.TakenOver || !resPaid.Blocked || !strings.Contains(resPaid.WaitingReason, "no_eligible_combo") {
		t.Fatalf("V2-54 violated: paid restriction must override agreement and block DS4.1, got res=%+v err=%v", resPaid, execErr)
	}

	// Case 2: Data-scope conflict (cn-private required vs DS4.1 us-public) overrides agreement!
	_, _ = eng.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
		Action: model.ActionTaskCreate,
		Params: mustMarshalRaw(t, model.TaskCreateRequest{
			ID:             "task-v254-scope",
			Title:          "Private data scope task",
			PreferredModel: "M4",
			ModelConstraints: &model.ModelInvocationConstraints{
				RequiredDataScope: "cn-private",
			},
			Harness: "a-cli",
			Model:   "M4",
		}),
	})
	_, attScope, _ := eng.StartTaskAttempt(owner, "task-v254-scope", model.TaskAttempt{Harness: "a-cli", Model: "M4", WorktreePath: wt1}, nil)
	_, _ = eng.HandleTaskAttemptFailure(ctx, owner, "task-v254-scope", model.TaskRetryRequest{AttemptID: attScope.ID, ErrorText: "quota exhausted"})

	resScope, execErr := eng.TakeoverTask(ctx, owner, "task-v254-scope", model.TaskTakeoverRequest{
		CandidateCombos: []model.HarnessModelCombo{{Harness: "b-cli", Model: "DS4.1"}},
		WorktreePath:    wt2,
	})
	if execErr != nil || resScope.TakenOver || !resScope.Blocked {
		t.Fatalf("V2-54 violated: data scope conflict must block DS4.1, got res=%+v err=%v", resScope, execErr)
	}

	// Case 3: Main Agent (Dot) unavailable -> enters waiting_judge, NO automatic fallback chain!
	// Even when DS4.1 is completely eligible (non-paid & matching scope)!
	eng.cfgMu.Lock()
	polB := eng.cfg.HarnessPolicies["b-cli"]
	ruleDS := polB.Models["DS4.1"]
	ruleDS.Paid = false
	ruleDS.DataScope = "cn-private"
	polB.Models["DS4.1"] = ruleDS
	eng.cfg.HarnessPolicies["b-cli"] = polB
	eng.cfgMu.Unlock()

	eng.RecordHarnessAvailability("main-cli", model.AvailabilityUnreachable, "main agent offline")
	resNoJudge, execErr := eng.TakeoverTask(ctx, owner, "task-v254-scope", model.TaskTakeoverRequest{
		CandidateCombos: []model.HarnessModelCombo{{Harness: "b-cli", Model: "DS4.1"}},
		WorktreePath:    wt2,
	})
	if execErr != nil || resNoJudge.TakenOver || !resNoJudge.Waiting || resNoJudge.Task.Status != "waiting_judge" {
		t.Fatalf("V2-54 violated: missing main agent judge must enter waiting_judge without auto fallback, got res=%+v err=%v", resNoJudge, execErr)
	}

	// Case 4: Main Agent recovers -> Dot judges and selects DS4.1 cleanly!
	eng.RecordHarnessAvailability("main-cli", model.AvailabilityAvailable, "")
	resOK, execErr := eng.TakeoverTask(ctx, owner, "task-v254-scope", model.TaskTakeoverRequest{
		CandidateCombos: []model.HarnessModelCombo{{Harness: "b-cli", Model: "DS4.1"}},
		WorktreePath:    wt2,
	})
	if execErr != nil || !resOK.TakenOver || resOK.SelectedHarness != "b-cli" || resOK.SelectedModel != "DS4.1" {
		t.Fatalf("V2-54: expected Dot takeover to b-cli/DS4.1 once judge & policy pass, got res=%+v err=%v", resOK, execErr)
	}
}

// TestP210_V255_PRCreationDisconnectReuseAndLocalWriteFence verifies V2-55:
// Create PR -> disconnect:
// - Remote already created PR -> reuse existing PR ref on takeover, block duplicate PR creation.
// - Remote outcome unknown -> do not duplicate submit or allow takeover.
// - Old local write cannot be proven stopped -> block concurrent takeover until proven stopped.
func TestP210_V255_PRCreationDisconnectReuseAndLocalWriteFence(t *testing.T) {
	dataDir := t.TempDir()
	ctx := context.Background()
	owner := p210OwnerCaller()

	wt1 := filepath.Join(dataDir, "wt-1")
	wt2 := filepath.Join(dataDir, "wt-2")
	_ = os.MkdirAll(wt1, 0o755)
	_ = os.MkdirAll(wt2, 0o755)

	remoteState := "unknown"
	verifier := &p210MockWriteVerifier{
		onVerify: func(op model.PendingExternalOp) (ExternalWriteVerifyResult, error) {
			if remoteState == "created" {
				return ExternalWriteVerifyResult{
					Status:    model.PendingOpVerifiedCreated,
					ResultRef: "PR#101",
					Evidence:  "found open PR#101 matching branch feat-settings",
				}, nil
			}
			return ExternalWriteVerifyResult{
				Status:   model.PendingOpDispatchedUnverified,
				Evidence: "GitHub API timeout",
			}, errors.New("timeout")
		},
	}

	eng := startP210Engine(t, dataDir, func(cfg *model.AppConfig) {
		cfg.HarnessPolicies = map[string]model.HarnessPolicy{
			"a-cli": p210PolicyAllowAutonomous("a-cli", model.ModelPermissionRule{ModelID: "Neon", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(true)}),
			"b-cli": p210PolicyAllowAutonomous("b-cli", model.ModelPermissionRule{ModelID: "Neon", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(true)}),
		}
	}, func(o *EngineOptions) {
		o.ExternalWriteVerifier = verifier
		o.DotTakeoverJudge = &p210MockJudge{}
	})
	defer func() { _ = eng.Close() }()

	_, _ = eng.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
		Action: model.ActionTaskCreate,
		Params: mustMarshalRaw(t, model.TaskCreateRequest{ID: "task-v255", Title: "Create PR for settings", Harness: "a-cli", Model: "Neon"}),
	})
	_, att1, _ := eng.StartTaskAttempt(owner, "task-v255", model.TaskAttempt{
		Harness: "a-cli", Model: "Neon", WorktreePath: wt1, LoginEnvFingerprint: "fp-a",
	}, nil)

	// Dispatch create_pr with active local process, then disconnect.
	_, _, _, execErr := eng.BeginTaskExternalOp(owner, "task-v255", att1.ID, model.PendingExternalOp{
		OpID:               "op-create-pr-1",
		Action:             "create_pr",
		TargetRef:          "repo:dorothy#feat-settings",
		Status:             model.PendingOpDispatchedUnverified,
		LocalProcessActive: true,
	})
	if execErr != nil {
		t.Fatalf("begin create_pr: %v", execErr)
	}

	// 1. Unknown outcome -> concurrent takeover blocked AND duplicate PR blocked!
	toBlocked1, execErr := eng.TakeoverTask(ctx, owner, "task-v255", model.TaskTakeoverRequest{
		CandidateCombos: []model.HarnessModelCombo{{Harness: "b-cli", Model: "Neon"}},
		WorktreePath:    wt2,
	})
	if execErr != nil || toBlocked1.TakenOver || !toBlocked1.Blocked {
		t.Fatalf("V2-55 violated: unknown PR outcome must block takeover, got res=%+v err=%v", toBlocked1, execErr)
	}

	// 2. Remote verifies PR#101 created, BUT old local write process is STILL not confirmed stopped!
	remoteState = "created"
	v1, execErr := eng.VerifyTaskExternalOp(ctx, owner, "task-v255", model.TaskExternalOpVerifyRequest{
		OpID:              "op-create-pr-1",
		UseRemoteVerifier: true,
	})
	if execErr != nil || v1.ReusedRef != "PR#101" || !v1.StillLocked {
		t.Fatalf("V2-55: expected PR#101 reused but still locked while local process active, got res=%+v err=%v", v1, execErr)
	}
	toBlocked2, execErr := eng.TakeoverTask(ctx, owner, "task-v255", model.TaskTakeoverRequest{
		CandidateCombos: []model.HarnessModelCombo{{Harness: "b-cli", Model: "Neon"}},
		WorktreePath:    wt2,
	})
	if execErr != nil || toBlocked2.TakenOver || !toBlocked2.Blocked || !strings.Contains(toBlocked2.WaitingReason, "old_local_write_not_stopped") {
		t.Fatalf("V2-55 violated: unconfirmed old local write stop must block concurrent takeover, got res=%+v err=%v", toBlocked2, execErr)
	}

	// 3. Confirm old local write stopped -> takeover proceeds and reuses PR#101!
	v2, execErr := eng.VerifyTaskExternalOp(ctx, owner, "task-v255", model.TaskExternalOpVerifyRequest{
		OpID:                "op-create-pr-1",
		Status:              model.PendingOpVerifiedCreated,
		ResultRef:           "PR#101",
		LocalProcessStopped: p210BoolPtr(true),
	})
	if execErr != nil || v2.StillLocked {
		t.Fatalf("V2-55: expected unlocked after confirming local process stopped, got res=%+v err=%v", v2, execErr)
	}
	toOK, execErr := eng.TakeoverTask(ctx, owner, "task-v255", model.TaskTakeoverRequest{
		CandidateCombos:     []model.HarnessModelCombo{{Harness: "b-cli", Model: "Neon"}},
		WorktreePath:        wt2,
		LoginEnvFingerprint: "fp-b",
	})
	if execErr != nil || !toOK.TakenOver || len(toOK.ReusedArtifacts) != 1 || toOK.ReusedArtifacts[0] != "PR#101" {
		t.Fatalf("V2-55: expected takeover reusing PR#101, got res=%+v err=%v", toOK, execErr)
	}

	// Duplicate create_pr from new attempt must STILL be rejected because PR#101 is already confirmed!
	if _, _, _, dupErr := eng.BeginTaskExternalOp(owner, "task-v255", toOK.NewAttempt.ID, model.PendingExternalOp{
		OpID:      "op-create-pr-dup",
		Action:    "create_pr",
		TargetRef: "repo:dorothy#feat-settings",
	}); dupErr == nil || dupErr.Code != "external_write_already_confirmed" {
		t.Fatalf("V2-55 violated: duplicate create_pr must be rejected when PR#101 exists, got %v", dupErr)
	}
}

// TestP210_V256_WorktreeBranchToolsLoginAndNoImplicitSharing verifies V2-56:
// Pre-takeover verification checks repo/branch/commit/dirty diff, permissions, tools, login,
// and blocks implicit sharing of worktree or login state across execution attempts.
func TestP210_V256_WorktreeBranchToolsLoginAndNoImplicitSharing(t *testing.T) {
	dataDir := t.TempDir()
	ctx := context.Background()
	owner := p210OwnerCaller()

	wt1 := filepath.Join(dataDir, "wt-1")
	wt2 := filepath.Join(dataDir, "wt-2")
	_ = os.MkdirAll(wt1, 0o755)
	_ = os.MkdirAll(wt2, 0o755)

	eng := startP210Engine(t, dataDir, func(cfg *model.AppConfig) {
		cfg.HarnessPolicies = map[string]model.HarnessPolicy{
			"a-cli": p210PolicyAllowAutonomous("a-cli", model.ModelPermissionRule{ModelID: "Neon", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(true)}),
			"b-cli": p210PolicyAllowAutonomous("b-cli", model.ModelPermissionRule{ModelID: "Neon", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(true)}),
		}
	}, func(o *EngineOptions) {
		o.DotTakeoverJudge = &p210MockJudge{}
	})
	defer func() { _ = eng.Close() }()

	_, _ = eng.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
		Action: model.ActionTaskCreate,
		Params: mustMarshalRaw(t, model.TaskCreateRequest{ID: "task-v256", Title: "Verify worktree before takeover", Harness: "a-cli", Model: "Neon"}),
	})
	_, _, _ = eng.StartTaskAttempt(owner, "task-v256", model.TaskAttempt{
		Harness: "a-cli", Model: "Neon", WorktreePath: wt1, LoginEnvFingerprint: "fp-shared",
	}, nil)

	// 1. Same repo name but wrong branch, wrong commit, missing dirty file, bad permissions, missing tool, login unavailable!
	resBadEnv, execErr := eng.TakeoverTask(ctx, owner, "task-v256", model.TaskTakeoverRequest{
		CandidateCombos:     []model.HarnessModelCombo{{Harness: "b-cli", Model: "Neon"}},
		WorktreePath:        wt2,
		LoginEnvFingerprint: "fp-b",
		EnvCheck: &model.TakeoverEnvSnapshot{
			ExpectedRepoHint:   "klarkxy/dorothy",
			ActualRepoHint:     "klarkxy/dorothy",
			ExpectedBranch:     "feat/settings",
			ActualBranch:       "main",
			ExpectedHeadCommit: "abc1234",
			ActualHeadCommit:   "def5678",
			ExpectedDirtyFiles: []string{"internal/ui/settings.go"},
			DirtyFiles:         []string{},
			PermissionsOK:      p210BoolPtr(false),
			PermissionError:    "read-only mount",
			RequiredTools:      []string{"go", "git"},
			AvailableTools:     []string{"git"},
			LoginAvailable:     p210BoolPtr(false),
			LoginError:         "b-cli token expired",
		},
	})
	if execErr != nil || resBadEnv.TakenOver || !resBadEnv.Blocked || resBadEnv.EnvCheck == nil {
		t.Fatalf("V2-56: expected takeover blocked by env mismatches, got res=%+v err=%v", resBadEnv, execErr)
	}
	joined := strings.Join(resBadEnv.BlockingReasons, " | ")
	for _, must := range []string{"branch_mismatch", "commit_mismatch", "missing_expected_changes", "permission_check_failed", "required_tools_unavailable", "login_unavailable"} {
		if !strings.Contains(joined, must) {
			t.Fatalf("V2-56: expected blocking reason %q in %q", must, joined)
		}
	}

	// 2. Implicit sharing of worktree AND login fingerprint across attempts -> MUST be blocked!
	resImplicitShare, execErr := eng.TakeoverTask(ctx, owner, "task-v256", model.TaskTakeoverRequest{
		CandidateCombos:     []model.HarnessModelCombo{{Harness: "b-cli", Model: "Neon"}},
		WorktreePath:        wt1,         // same worktree as attempt 1 without explicit verification!
		LoginEnvFingerprint: "fp-shared", // same login env as attempt 1!
		EnvCheck: &model.TakeoverEnvSnapshot{
			ActualWorktreePath:  wt1,
			LoginEnvFingerprint: "fp-shared",
			PermissionsOK:       p210BoolPtr(true),
			LoginAvailable:      p210BoolPtr(true),
		},
	})
	if execErr != nil || resImplicitShare.TakenOver || !resImplicitShare.Blocked {
		t.Fatalf("V2-56 violated: implicit worktree/login sharing must be blocked, got res=%+v err=%v", resImplicitShare, execErr)
	}
	shareJoined := strings.Join(resImplicitShare.BlockingReasons, " | ")
	if !strings.Contains(shareJoined, "implicit_worktree_sharing_forbidden") || !strings.Contains(shareJoined, "implicit_login_sharing_forbidden") {
		t.Fatalf("V2-56: expected both implicit sharing blocks, got %q", shareJoined)
	}

	// 3. Isolated worktree + isolated login + verified branch/commit/changes/tools/permissions -> SUCCEEDS!
	resGood, execErr := eng.TakeoverTask(ctx, owner, "task-v256", model.TaskTakeoverRequest{
		CandidateCombos:     []model.HarnessModelCombo{{Harness: "b-cli", Model: "Neon"}},
		WorktreePath:        wt2,
		LoginEnvFingerprint: "fp-b-isolated",
		EnvCheck: &model.TakeoverEnvSnapshot{
			ExpectedRepoHint:    "klarkxy/dorothy",
			ActualRepoHint:      "klarkxy/dorothy",
			ExpectedBranch:      "feat/settings",
			ActualBranch:        "feat/settings",
			ExpectedHeadCommit:  "abc1234",
			ActualHeadCommit:    "abc1234",
			ExpectedDirtyFiles:  []string{"internal/ui/settings.go"},
			DirtyFiles:          []string{"internal/ui/settings.go"},
			ActualWorktreePath:  wt2,
			PermissionsOK:       p210BoolPtr(true),
			RequiredTools:       []string{"go", "git"},
			AvailableTools:      []string{"go", "git"},
			LoginAvailable:      p210BoolPtr(true),
			LoginEnvFingerprint: "fp-b-isolated",
		},
	})
	if execErr != nil || !resGood.TakenOver || resGood.EnvCheck == nil || !resGood.EnvCheck.Passed {
		t.Fatalf("V2-56: expected verified isolated takeover to succeed, got res=%+v err=%v", resGood, execErr)
	}
}

// TestP210_V267_ExternalWriteCrashRestartLateOldInstanceAndTakeoverDisconnect verifies V2-67:
// External write dispatched -> crash & restart -> checkpoint preserves pending op & cumulative
// retry count -> remote checked first (unverified does not replay; verified reuses ref) ->
// takeover to B2 -> late old instance B1 arrives after restart (cannot trigger second write,
// merge, or completion notification) -> takeover B2 disconnects again and survives another restart!
func TestP210_V267_ExternalWriteCrashRestartLateOldInstanceAndTakeoverDisconnect(t *testing.T) {
	dataDir := t.TempDir()
	ctx := context.Background()
	owner := p210OwnerCaller()

	wt1 := filepath.Join(dataDir, "wt-1")
	wt2 := filepath.Join(dataDir, "wt-2")
	_ = os.MkdirAll(wt1, 0o755)
	_ = os.MkdirAll(wt2, 0o755)

	setupCfg := func(cfg *model.AppConfig) {
		cfg.HarnessPolicies = map[string]model.HarnessPolicy{
			"a-cli": p210PolicyAllowAutonomous("a-cli", model.ModelPermissionRule{ModelID: "Neon", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(true)}),
			"b-cli": p210PolicyAllowAutonomous("b-cli", model.ModelPermissionRule{ModelID: "Neon", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(true)}),
		}
	}

	// --- Boot 1: Attempt 1 accumulates 1 retry + dispatches external PR write, then crashes ---
	eng1 := startP210Engine(t, dataDir, setupCfg, nil)
	ws, _, _ := eng1.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: wt1, Name: "repo"})
	_, _ = eng1.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
		Action: model.ActionTaskCreate,
		Params: mustMarshalRaw(t, model.TaskCreateRequest{
			ID: "task-v267", Title: "Crash-resilient PR pipeline", WorkspaceID: ws.ID, Harness: "a-cli", Model: "Neon",
		}),
	})
	forkB1, _, execErr := eng1.ForkSegmentWithGrant(ctx, owner, model.SegmentForkRequest{
		ParentSegmentID: "main", BranchRef: "task/v267-att-1", Role: model.SegmentRoleTask,
		WorkspaceID: ws.ID, WorkspaceDir: wt1, TaskID: "task-v267", Harness: "a-cli", Model: "Neon",
	})
	if execErr != nil {
		t.Fatalf("fork B1: %v", execErr)
	}
	_, att1, execErr := eng1.StartTaskAttempt(owner, "task-v267", model.TaskAttempt{
		SegmentID: forkB1.Segment.SegmentID, BranchRef: forkB1.Branch.Ref,
		Harness: "a-cli", Model: "Neon", WorktreePath: wt1, LoginEnvFingerprint: "fp-a",
	}, nil)
	if execErr != nil {
		t.Fatalf("start att1: %v", execErr)
	}
	if _, execErr := eng1.HandleTaskAttemptFailure(ctx, owner, "task-v267", model.TaskRetryRequest{
		AttemptID: att1.ID, ErrorText: "503 temporarily unavailable",
	}); execErr != nil {
		t.Fatalf("record initial retry: %v", execErr)
	}
	if _, _, _, execErr := eng1.BeginTaskExternalOp(owner, "task-v267", att1.ID, model.PendingExternalOp{
		OpID:      "op-pr-v267",
		Action:    "create_pr",
		TargetRef: "repo:dorothy#feat-v267",
		Status:    model.PendingOpDispatchedUnverified,
	}); execErr != nil {
		t.Fatalf("begin external op: %v", execErr)
	}
	// Simulate crash!
	if err := eng1.Close(); err != nil {
		t.Fatalf("close eng1: %v", err)
	}

	// --- Boot 2: Verify persisted checkpoint + retry count, check remote first, takeover to B2 ---
	remoteConfirmed := false
	verifier := &p210MockWriteVerifier{
		onVerify: func(op model.PendingExternalOp) (ExternalWriteVerifyResult, error) {
			if !remoteConfirmed {
				return ExternalWriteVerifyResult{Status: model.PendingOpDispatchedUnverified}, errors.New("still unknown")
			}
			return ExternalWriteVerifyResult{Status: model.PendingOpVerifiedCreated, ResultRef: "PR#202"}, nil
		},
	}
	eng2 := startP210Engine(t, dataDir, setupCfg, func(o *EngineOptions) {
		o.ExternalWriteVerifier = verifier
		o.DotTakeoverJudge = &p210MockJudge{}
	})

	b1AfterRestart, okB1, _ := eng2.store.GetSegmentNode(forkB1.Segment.SegmentID)
	if !okB1 || b1AfterRestart.Checkpoint == nil || len(b1AfterRestart.Checkpoint.PendingWriteIntents) == 0 {
		t.Fatalf("V2-67 violated: segment checkpoint lost pending write intents after crash: %+v", b1AfterRestart)
	}
	attInfo, _ := eng2.GetTaskAttempts("task-v267")
	if attInfo.Task.CumulativeRetries != 1 || len(attInfo.PendingOps) != 1 {
		t.Fatalf("V2-67 violated: expected 1 cumulative retry and 1 pending op after restart, got %+v", attInfo)
	}

	// Remote cannot confirm yet -> stays locked, no replay!
	vUnknown, _ := eng2.VerifyTaskExternalOp(ctx, owner, "task-v267", model.TaskExternalOpVerifyRequest{
		OpID: "op-pr-v267", UseRemoteVerifier: true,
	})
	if !vUnknown.StillLocked {
		t.Fatalf("V2-67: expected still locked when remote cannot confirm")
	}

	// Remote confirms PR#202 -> takeover to B2!
	remoteConfirmed = true
	vFound, _ := eng2.VerifyTaskExternalOp(ctx, owner, "task-v267", model.TaskExternalOpVerifyRequest{
		OpID: "op-pr-v267", UseRemoteVerifier: true,
	})
	if vFound.StillLocked || vFound.ReusedRef != "PR#202" {
		t.Fatalf("V2-67: expected verified PR#202, got %+v", vFound)
	}
	toB2, execErr := eng2.TakeoverTask(ctx, owner, "task-v267", model.TaskTakeoverRequest{
		CandidateCombos:     []model.HarnessModelCombo{{Harness: "b-cli", Model: "Neon"}},
		WorktreePath:        wt2,
		LoginEnvFingerprint: "fp-b",
	})
	if execErr != nil || !toB2.TakenOver || toB2.NewAttempt == nil {
		t.Fatalf("V2-67: expected takeover to B2, got res=%+v err=%v", toB2, execErr)
	}

	// Old instance B1 arrives late after restart:
	// (a) Late second external write from B1 -> REJECTED!
	if _, _, _, staleWriteErr := eng2.BeginTaskExternalOp(owner, "task-v267", att1.ID, model.PendingExternalOp{
		OpID: "op-late-write-b1", Action: "create_pr", TargetRef: "repo:dorothy#other",
	}); staleWriteErr == nil || staleWriteErr.Code != "stale_attempt" {
		t.Fatalf("V2-67 violated: late B1 write must be rejected with stale_attempt, got %v", staleWriteErr)
	}
	// (b) Late completion & merge from sealed B1 -> REJECTED, ZERO merge, ZERO notification!
	if _, lateMerge, lateCompErr := eng2.CompleteTaskAttemptAndMerge(ctx, owner, "task-v267", att1.ID, att1.Epoch, "main", "late B1 done", nil); lateCompErr == nil || lateMerge != nil {
		t.Fatalf("V2-67 violated: late sealed B1 completion must be rejected, got merge=%+v err=%v", lateMerge, lateCompErr)
	}
	// (c) Late callback from sealed B1 -> fenced as read-only stale receipt!
	cbRes, _ := eng2.ProcessTaskAttemptCallback("task-v267", att1.ID, forkB1.Segment.SegmentID, att1.Epoch, AttemptCallback{
		Kind: "completion", Status: "completed", Evidence: "late B1 callback",
	})
	if cbRes.Accepted || !cbRes.Stale || cbRes.Notified {
		t.Fatalf("V2-67 violated: late B1 callback must be fenced with zero notification, got %+v", cbRes)
	}

	// Now takeover attempt B2 disconnects during a second write op, and Core restarts AGAIN!
	if _, _, _, execErr := eng2.BeginTaskExternalOp(owner, "task-v267", toB2.NewAttempt.ID, model.PendingExternalOp{
		OpID:      "op-merge-pr-202",
		Action:    "merge_pr",
		TargetRef: "PR#202",
		Status:    model.PendingOpDispatchedUnverified,
	}); execErr != nil {
		t.Fatalf("begin B2 op: %v", execErr)
	}
	if _, execErr := eng2.HandleTaskAttemptFailure(ctx, owner, "task-v267", model.TaskRetryRequest{
		AttemptID:  toB2.NewAttempt.ID,
		Dispatched: true,
		ErrorText:  "connection reset during merge_pr",
	}); execErr != nil {
		t.Fatalf("B2 disconnect failure: %v", execErr)
	}
	if err := eng2.Close(); err != nil {
		t.Fatalf("close eng2: %v", err)
	}

	// --- Boot 3: Verify B2's pending op, cumulative retry count, reused PR#202, and B1 stale receipts all survived ---
	eng3 := startP210Engine(t, dataDir, setupCfg, nil)
	defer func() { _ = eng3.Close() }()

	finalInfo, execErr := eng3.GetTaskAttempts("task-v267")
	if execErr != nil {
		t.Fatalf("get attempts on boot 3: %v", execErr)
	}
	if finalInfo.Task.CumulativeRetries != 1 || finalInfo.Task.ActiveAttemptID != toB2.NewAttempt.ID || !finalInfo.Task.NeedsVerification {
		t.Fatalf("V2-67 violated on boot 3: task=%+v", finalInfo.Task)
	}
	if len(finalInfo.PendingOps) != 2 || len(finalInfo.StaleReceipts) < 2 || len(finalInfo.Task.ReusedArtifacts) != 1 || finalInfo.Task.ReusedArtifacts[0] != "PR#202" {
		t.Fatalf("V2-67 violated: expected 2 ops, >=2 stale receipts, and PR#202 preserved on boot 3, got %+v", finalInfo)
	}
}

// TestP210_HTTPActionsAndScopeEnforcement verifies the managed HTTP IPC endpoints and ensures
// restricted task-segment callers cannot invoke task.retry, task.takeover, or task.verify.
func TestP210_HTTPActionsAndScopeEnforcement(t *testing.T) {
	dataDir := t.TempDir()
	eng := startP210Engine(t, dataDir, func(cfg *model.AppConfig) {
		cfg.HarnessPolicies = map[string]model.HarnessPolicy{
			"a-cli": p210PolicyAllowAutonomous("a-cli", model.ModelPermissionRule{ModelID: "Neon", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(true)}),
		}
	}, nil)
	defer func() { _ = eng.Close() }()

	info := eng.IPCInfo()
	ws, _, err := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
		RootPath: filepath.Join(dataDir, "http-ws"),
		Name:     "http-ws",
	})
	if err != nil {
		t.Fatalf("resolve workspace: %v", err)
	}
	resp, raw := ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/tasks", model.TaskCreateRequest{
		ID:          "task-http-1",
		Title:       "HTTP P2-10 test",
		WorkspaceID: ws.ID,
		Harness:     "a-cli",
		Model:       "Neon",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/tasks expected 201, got %d: %s", resp.StatusCode, string(raw))
	}

	// Owner CLI can call /attempts and /retry via HTTP IPC.
	resp, raw = ipcDoWithToken(t, info.Addr, info.Token, http.MethodPost, "/v1/tasks/task-http-1/retry", model.TaskRetryRequest{
		ErrorText: "503 temporarily unavailable",
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/tasks/{id}/retry expected 200, got %d: %s", resp.StatusCode, string(raw))
	}
	resp, raw = ipcDoWithToken(t, info.Addr, info.Token, http.MethodGet, "/v1/tasks/task-http-1/attempts", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/tasks/{id}/attempts expected 200, got %d: %s", resp.StatusCode, string(raw))
	}
	var attResp model.TaskAttemptsResponse
	if err := json.Unmarshal(raw, &attResp); err != nil || len(attResp.Attempts) != 1 || attResp.Attempts[0].RetryCount != 1 {
		t.Fatalf("unexpected attempts JSON: err=%v resp=%+v", err, attResp)
	}

	// Restricted SegmentRoleTask token can inspect its bound task's attempts,
	// but MUST get 403 action_out_of_scope on retry, takeover, and verify!
	taskGrant, err := eng.Auth().IssueSegmentAttempt("seg-task-1", "att-1", model.DefaultSegmentScope(model.SegmentRoleTask, ws.ID, "task-http-1"))
	if err != nil {
		t.Fatalf("issue task grant: %v", err)
	}
	resp, bodyAtt := ipcDoWithToken(t, info.Addr, taskGrant.Token, http.MethodGet, "/v1/tasks/task-http-1/attempts", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("task segment should be allowed GET /attempts on bound task, got %d: %s", resp.StatusCode, string(bodyAtt))
	}
	for _, tc := range []struct {
		path string
		body any
	}{
		{"/v1/tasks/task-http-1/retry", model.TaskRetryRequest{ErrorText: "503"}},
		{"/v1/tasks/task-http-1/takeover", model.TaskTakeoverRequest{TargetHarness: "a-cli", TargetModel: "Neon"}},
		{"/v1/tasks/task-http-1/verify", model.TaskExternalOpVerifyRequest{OpID: "op-1"}},
	} {
		r, body := ipcDoWithToken(t, info.Addr, taskGrant.Token, http.MethodPost, tc.path, tc.body, nil)
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for task segment calling %s, got %d: %s", tc.path, r.StatusCode, string(body))
		}
	}
}

func mustMarshalRaw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal json: %v", err)
	}
	return b
}
