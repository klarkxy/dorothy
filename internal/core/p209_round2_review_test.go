package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
)

type p209Round2Runner struct {
	*p209InspectRunner
	failNewSession func() error
}

func (r *p209Round2Runner) NewSession(ctx context.Context, cwd, modelID, effort string) (string, error) {
	if r.failNewSession != nil {
		if err := r.failNewSession(); err != nil {
			return "", err
		}
	}
	return r.p209InspectRunner.NewSession(ctx, cwd, modelID, effort)
}

// TestP209_Round2_ExplicitHarnessModelWithoutMasterGrantBlocked verifies review #6419569794 item 1:
// Naming req.Harness or req.Model on a task fork MUST NOT implicitly mint CallPurposeExplicitOneShotFork
// when req.ExplicitMasterGrant is false (V2-58).
func TestP209_Round2_ExplicitHarnessModelWithoutMasterGrantBlocked(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "model-default"

	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   newFakeACPFactory().New,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}
	if _, pErr := eng.UpdateModelPolicy(owner, "claude", "model-manual-only", model.ModelPolicySetRequest{
		AllowUse:        boolPtr(true),
		AllowAutonomous: boolPtr(false),
	}); pErr != nil {
		t.Fatalf("UpdateModelPolicy: %v", pErr)
	}

	// Owner task fork explicitly naming Harness + Model with ExplicitMasterGrant=false MUST fail with 403 model_autonomous_forbidden.
	if _, execErr := eng.ForkSegmentLossless(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID:     "main",
		BranchRef:           "refs/tasks/implicit-grant-attempt",
		Role:                model.SegmentRoleTask,
		Harness:             model.HarnessClaude,
		Model:               "model-manual-only",
		ExplicitMasterGrant: false,
	}); execErr == nil || execErr.Code != "model_autonomous_forbidden" {
		t.Fatalf("expected model_autonomous_forbidden when ExplicitMasterGrant=false with explicit model, got %+v", execErr)
	}

	// Direct ForkSegmentWithGrant must enforce the exact same boundary.
	if _, _, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID:     "main",
		BranchRef:           "refs/tasks/implicit-grant-direct",
		Role:                model.SegmentRoleTask,
		Harness:             model.HarnessClaude,
		Model:               "model-manual-only",
		ExplicitMasterGrant: false,
	}); execErr == nil || execErr.Code != "model_autonomous_forbidden" {
		t.Fatalf("expected ForkSegmentWithGrant model_autonomous_forbidden when ExplicitMasterGrant=false, got %+v", execErr)
	}
}

// TestP209_Round2_MidTurnSealRejectsNonForcedAndTransitionsConstructingWorktree verifies review #6419569794 item 2:
//   - ActionSegmentSeal / SealSegmentWithHandoffRequest returns 409 turn_in_flight when !force during an active turn.
//   - Force-sealing during TurnPhaseConstructing cancels the turn and transitions active worktree leases
//     (and bound ManagedTask) to needs_verification rather than releasing them as clean.
func TestP209_Round2_MidTurnSealRejectsNonForcedAndTransitionsConstructingWorktree(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	constructingStarted := make(chan struct{})
	releaseTurn := make(chan struct{})
	var sessSeq atomic.Int32

	newRunner := func() acpclient.SessionRunner {
		return &p209InspectRunner{
			caps: acpclient.Capabilities{},
			nextSessID: func() string {
				return fmt.Sprintf("acp-r2-seal-%d", sessSeq.Add(1))
			},
			onPrompt: func(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
				if strings.Contains(text, "CONSTRUCT_TURN") {
					if onEvent != nil {
						onEvent(model.TurnEvent{
							Type:      model.TurnEventToolStart,
							ToolTitle: "write_file",
							ToolKind:  "edit",
						})
					}
					close(constructingStarted)
					select {
					case <-ctx.Done():
						return "", ctx.Err()
					case <-releaseTurn:
					}
				}
				if onEvent != nil {
					onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "done"})
				}
				return "end_turn", nil
			},
		}
	}

	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   newRunner,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}
	ws, _, err := eng.store.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
		WorkspaceID: "ws-seal-construct",
		Name:        "Seal Construct WS",
		RootPath:    dir,
	})
	if err != nil {
		t.Fatalf("ResolveOrCreateWorkspace: %v", err)
	}
	task, err := eng.store.CreateTask(model.ManagedTask{
		ID:        "task-seal-construct",
		Title:     "Constructing Task",
		Workspace: ws.ID,
		Status:    "running",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	forkRes, execErr := eng.ForkSegmentLossless(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: "main",
		BranchRef:       "refs/tasks/seal-construct",
		Role:            model.SegmentRoleTask,
		WorkspaceID:     ws.ID,
		TaskID:          task.ID,
	})
	if execErr != nil {
		t.Fatalf("ForkSegmentLossless: %+v", execErr)
	}
	segID := forkRes.Fork.Segment.SegmentID

	if _, err := eng.store.AcquireWorktreeLease(ws.ID, model.WorktreeLeaseAcquireRequest{
		TaskID:    task.ID,
		SegmentID: segID,
	}); err != nil {
		t.Fatalf("AcquireWorktreeLease: %v", err)
	}

	turnDone := make(chan error, 1)
	go func() {
		_, tErr := eng.ExecuteSegmentTurn(context.Background(), segID, "CONSTRUCT_TURN")
		turnDone <- tErr
	}()
	<-constructingStarted

	// 1. Non-forced ActionSegmentSeal MUST fail with 409 turn_in_flight.
	nonForcedParams, _ := json.Marshal(model.SegmentSealRequest{
		SegmentID: segID,
		Force:     false,
	})
	_, sealErr := eng.executeSegmentAction(context.Background(), owner, model.ActionInvokeRequest{
		ID:     "req-seal-1",
		Action: model.ActionSegmentSeal,
		Params: nonForcedParams,
	}, "", "")
	if sealErr == nil || sealErr.Code != "turn_in_flight" {
		close(releaseTurn)
		if err := <-turnDone; err != nil {
			t.Logf("in-flight turn ended: %v", err)
		}
		t.Fatalf("expected 409 turn_in_flight from ActionSegmentSeal(Force=false), got %+v", sealErr)
	}

	// 2. Forced ActionSegmentSeal during TurnPhaseConstructing MUST cancel the turn and mark worktree needs_verification.
	forcedParams, _ := json.Marshal(model.SegmentSealRequest{
		SegmentID: segID,
		Force:     true,
	})
	_, forceErr := eng.executeSegmentAction(context.Background(), owner, model.ActionInvokeRequest{
		ID:     "req-seal-2",
		Action: model.ActionSegmentSeal,
		Params: forcedParams,
	}, "", "")
	if err := <-turnDone; err != nil {
		t.Logf("in-flight turn ended: %v", err)
	}
	if forceErr != nil {
		t.Fatalf("expected forced ActionSegmentSeal to succeed, got %+v", forceErr)
	}

	updatedWS, ok, err := eng.store.GetWorkspace(ws.ID)
	if err != nil || !ok || updatedWS.WriteLease == nil {
		t.Fatalf("expected workspace write lease preserved in needs_verification: ws=%+v ok=%v err=%v", updatedWS, ok, err)
	}
	if updatedWS.WriteLease.Status != model.WorktreeLeaseNeedsVerification {
		t.Fatalf("expected WriteLease.Status=%q after forced seal during constructing, got %q",
			model.WorktreeLeaseNeedsVerification, updatedWS.WriteLease.Status)
	}
	updatedTask, okT, _ := eng.store.GetTask(task.ID)
	if !okT || !updatedTask.NeedsVerification {
		t.Fatalf("expected task NeedsVerification=true after forced seal during constructing, got %+v", updatedTask)
	}
}

// TestP209_Round2_RollbackFailedForkRestoresExistingBranchHeadAndTask verifies review #6419569794 item 3:
// When ForkSegmentLossless fails during ACP Start or NewSession after ForkSegmentWithGrant advanced an
// existing BranchRefState or rebound an existing ManagedTask, rollback restores both to their prior active segment.
func TestP209_Round2_RollbackFailedForkRestoresExistingBranchHeadAndTask(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	var failStart atomic.Bool
	var failNewSession atomic.Bool
	var sessSeq atomic.Int32

	newRunner := func() acpclient.SessionRunner {
		return &p209Round2Runner{
			p209InspectRunner: &p209InspectRunner{
				caps: acpclient.Capabilities{},
				onStart: func(opts acpclient.StartOptions) error {
					if failStart.Load() {
						return errors.New("boom on start")
					}
					return nil
				},
				nextSessID: func() string {
					return fmt.Sprintf("acp-r2-rb-%d", sessSeq.Add(1))
				},
			},
			failNewSession: func() error {
				if failNewSession.Load() {
					return errors.New("boom on new session")
				}
				return nil
			},
		}
	}

	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   newRunner,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}
	task, err := eng.store.CreateTask(model.ManagedTask{
		ID:     "task-existing-rb",
		Title:  "Existing Task",
		Status: "running",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Establish active existing branch & task binding on segA.
	initialFork, execErr := eng.ForkSegmentLossless(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: "main",
		BranchRef:       "refs/heads/branch/existing-rb",
		Role:            model.SegmentRoleBranch,
		TaskID:          task.ID,
	})
	if execErr != nil {
		t.Fatalf("initial ForkSegmentLossless: %+v", execErr)
	}
	segAID := initialFork.Fork.Segment.SegmentID

	// 1. Fail on Start when forking onto existing branch/existing-rb and task-existing-rb.
	failStart.Store(true)
	_, startErr := eng.ForkSegmentLossless(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: segAID,
		BranchRef:       "refs/heads/branch/existing-rb",
		Role:            model.SegmentRoleBranch,
		TaskID:          task.ID,
	})
	failStart.Store(false)
	if startErr == nil || startErr.Code != "driver_unavailable" {
		t.Fatalf("expected driver_unavailable, got %+v", startErr)
	}

	brAfterStartFail, ok, _ := eng.store.GetBranch("branch/existing-rb")
	if !ok || brAfterStartFail.HeadSegmentID != segAID {
		t.Fatalf("expected branch head restored to %q after Start failure, got %+v", segAID, brAfterStartFail)
	}
	taskAfterStartFail, okT, _ := eng.store.GetTask(task.ID)
	if !okT || taskAfterStartFail.SegmentID != segAID {
		t.Fatalf("expected task SegmentID restored to %q after Start failure, got %+v", segAID, taskAfterStartFail)
	}

	// 2. Fail on NewSession when forking onto existing branch/existing-rb and task-existing-rb.
	failNewSession.Store(true)
	_, sessErr := eng.ForkSegmentLossless(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: segAID,
		BranchRef:       "refs/heads/branch/existing-rb",
		Role:            model.SegmentRoleBranch,
		TaskID:          task.ID,
	})
	failNewSession.Store(false)
	if sessErr == nil || sessErr.Code != "session_start_failed" {
		t.Fatalf("expected session_start_failed, got %+v", sessErr)
	}

	brAfterSessFail, ok, _ := eng.store.GetBranch("branch/existing-rb")
	if !ok || brAfterSessFail.HeadSegmentID != segAID {
		t.Fatalf("expected branch head restored to %q after NewSession failure, got %+v", segAID, brAfterSessFail)
	}
	taskAfterSessFail, okT, _ := eng.store.GetTask(task.ID)
	if !okT || taskAfterSessFail.SegmentID != segAID {
		t.Fatalf("expected task SegmentID restored to %q after NewSession failure, got %+v", segAID, taskAfterSessFail)
	}

	// Subsequent operation on branch/existing-rb MUST resolve cleanly to active segA (not 409 segment_sealed).
	if _, turnErr := eng.ExecuteSegmentTurn(context.Background(), "branch/existing-rb", "continue on restored head"); turnErr != nil {
		t.Fatalf("expected ExecuteSegmentTurn on restored branch/existing-rb to succeed, got %v", turnErr)
	}
}

// TestP209_Round2_RestoreFallbackBackgroundHeadGrantRebindAndCleanup verifies review #6419569794 item 4:
//   - Rotating a demoted background segment on restore fallback preserves foreground HeadSegmentID,
//     keeps the rotated successor in BackgroundSegments, releases old worktree leases, and rebinds ManagedTask.
//   - Unconsumed (TurnCount == 0) one-shot ModelAuthGrant is rebound to newSegID on fallback rotation
//     and succeeds on turn 1; consumed (TurnCount > 0) one-shot ModelAuthGrant is NOT copied to rotated
//     successors and blocks autonomous turn 2 on manual-only models.
func TestP209_Round2_RestoreFallbackBackgroundHeadGrantRebindAndCleanup(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "model-auto"

	var sessSeq atomic.Int32
	newNoResumeRunner := func() acpclient.SessionRunner {
		return &p209InspectRunner{
			caps: acpclient.Capabilities{CanResume: false, CanLoad: false},
			nextSessID: func() string {
				return fmt.Sprintf("acp-r2-fb-%d", sessSeq.Add(1))
			},
		}
	}

	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   newNoResumeRunner,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}
	ws, _, _ := eng.store.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
		WorkspaceID: "ws-bg-rotate",
		Name:        "BG Rotate WS",
		RootPath:    dir,
	})
	bgTask, _ := eng.store.CreateTask(model.ManagedTask{
		ID:        "task-bg-rotate",
		Title:     "Background Demoted Task",
		Workspace: ws.ID,
		Status:    "running",
	})

	// 1. Create branch/bg-rot with foreground head S1, warm its session, bind task & worktree lease, then preempt S1 -> S2.
	brFork, execErr := eng.ForkSegmentLossless(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: "main",
		BranchRef:       "refs/heads/branch/bg-rot",
		Role:            model.SegmentRoleBranch,
		WorkspaceID:     ws.ID,
		TaskID:          bgTask.ID,
	})
	if execErr != nil {
		t.Fatalf("ForkSegmentLossless branch/bg-rot: %+v", execErr)
	}
	s1ID := brFork.Fork.Segment.SegmentID
	if _, err := eng.ExecuteSegmentTurn(context.Background(), s1ID, "turn before demotion"); err != nil {
		t.Fatalf("ExecuteSegmentTurn S1: %v", err)
	}
	if _, err := eng.store.AcquireWorktreeLease(ws.ID, model.WorktreeLeaseAcquireRequest{
		TaskID:    bgTask.ID,
		SegmentID: s1ID,
	}); err != nil {
		t.Fatalf("AcquireWorktreeLease S1: %v", err)
	}

	demotedS1, fgS2, preemptBr, _, err := eng.store.PreemptForegroundSegmentAtomic("branch/bg-rot", model.SegmentNode{
		Role:        model.SegmentRoleBranch,
		Harness:     model.HarnessClaude,
		Model:       "model-auto",
		WorkspaceID: ws.ID,
		Controller:  "master:owner",
		Scope:       brFork.Fork.Segment.Scope,
	}, "", "master_interrupt")
	if err != nil {
		t.Fatalf("PreemptForegroundSegmentAtomic: %v", err)
	}
	if preemptBr.HeadSegmentID != fgS2.SegmentID || !demotedS1.Background {
		t.Fatalf("unexpected preempt state: head=%q fgS2=%q demotedBg=%v", preemptBr.HeadSegmentID, fgS2.SegmentID, demotedS1.Background)
	}

	// Simulate process reclaim of demoted S1's live slot and trigger RestoreOrFallbackSegmentSession.
	_ = eng.closeSegmentSlot(s1ID)
	outcome, rErr := eng.RestoreOrFallbackSegmentSession(context.Background(), s1ID)
	if rErr != nil {
		t.Fatalf("RestoreOrFallbackSegmentSession on demoted background S1: %v", rErr)
	}
	if outcome.Restored || outcome.Method != "checkpoint_rotate" {
		t.Fatalf("expected checkpoint_rotate fallback, got %+v", outcome)
	}
	s3ID := outcome.NewSegmentID

	brAfterBgRot, _, _ := eng.store.GetBranch("branch/bg-rot")
	if brAfterBgRot.HeadSegmentID != fgS2.SegmentID {
		t.Fatalf("background fallback rotation clobbered foreground HeadSegmentID: expected %q, got %q",
			fgS2.SegmentID, brAfterBgRot.HeadSegmentID)
	}
	if slices.Contains(brAfterBgRot.BackgroundSegments, s1ID) || !slices.Contains(brAfterBgRot.BackgroundSegments, s3ID) {
		t.Fatalf("expected BackgroundSegments to replace %q with %q, got %v", s1ID, s3ID, brAfterBgRot.BackgroundSegments)
	}
	s3Node, _, _ := eng.store.GetSegmentNode(s3ID)
	if !s3Node.Background {
		t.Fatalf("expected rotated successor S3 to preserve Background=true")
	}
	wsAfterBgRot, _, _ := eng.store.GetWorkspace(ws.ID)
	if wsAfterBgRot.WriteLease != nil && wsAfterBgRot.WriteLease.Status == model.WorktreeLeaseActive && wsAfterBgRot.WriteLease.SegmentID == s1ID {
		t.Fatalf("expected sealed S1 active worktree lease released on fallback rotation, got %+v", wsAfterBgRot.WriteLease)
	}
	taskAfterBgRot, _, _ := eng.store.GetTask(bgTask.ID)
	if taskAfterBgRot.SegmentID != s3ID {
		t.Fatalf("expected ManagedTask.SegmentID rebound from %q to %q, got %q", s1ID, s3ID, taskAfterBgRot.SegmentID)
	}

	// 2. Unconsumed (TurnCount == 0) one-shot ModelAuthGrant rebinds to rotated successor and succeeds on turn 1;
	//    subsequent cold-restore fallback after turn 1 (TurnCount == 1) drops consumed grant and blocks turn 2.
	if _, pErr := eng.UpdateModelPolicy(owner, "claude", "model-manual-rot", model.ModelPolicySetRequest{
		AllowUse:        boolPtr(true),
		AllowAutonomous: boolPtr(false),
	}); pErr != nil {
		t.Fatal(pErr)
	}

	oneShotRes, execErr := eng.ForkSegmentLossless(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID:     "main",
		BranchRef:           "refs/tasks/oneshot-rot",
		Role:                model.SegmentRoleTask,
		Harness:             model.HarnessClaude,
		Model:               "model-manual-rot",
		ExplicitMasterGrant: true,
	})
	if execErr != nil {
		t.Fatalf("ForkSegmentLossless with ExplicitMasterGrant: %+v", execErr)
	}
	c1ID := oneShotRes.Fork.Segment.SegmentID

	// Reclaim C1's slot BEFORE turn 1 (TurnCount == 0, ACPSessionID persisted) -> fallback rotates C1 -> C2
	// and MUST rebind ModelAuthGrant.SegmentID to C2 so turn 1 succeeds!
	_ = eng.closeSegmentSlot(c1ID)
	if _, turn1Err := eng.ExecuteSegmentTurn(context.Background(), "task/oneshot-rot", "turn 1 with rebound one-shot grant"); turn1Err != nil {
		t.Fatalf("expected turn 1 after TurnCount==0 fallback rotation to succeed with rebound grant, got %v", turn1Err)
	}

	rotBr, _, _ := eng.store.GetBranch("task/oneshot-rot")
	c2ID := rotBr.HeadSegmentID
	if c2ID == c1ID {
		t.Fatalf("expected C1 (%s) to have rotated to C2 before turn 1", c1ID)
	}

	// Reclaim C2's slot AFTER turn 1 (TurnCount == 1, one-shot grant consumed) -> turn 2 MUST be blocked with ErrModelAutonomousForbidden!
	_ = eng.closeSegmentSlot(c2ID)
	if _, turn2Err := eng.ExecuteSegmentTurn(context.Background(), "task/oneshot-rot", "turn 2 without new grant"); !errors.Is(turn2Err, ErrModelAutonomousForbidden) {
		t.Fatalf("expected turn 2 after consumed one-shot grant to fail with ErrModelAutonomousForbidden, got %v", turn2Err)
	}
}
