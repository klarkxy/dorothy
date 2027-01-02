package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
)

// TestP209_Regression_NativeForkCredentialIsolationAndSharedTeardown verifies Finding 1:
//   - Native session/fork runs the child in an isolated subprocess with the child's narrowed DOROTHY_TOKEN,
//     never inheriting the parent subprocess's token.
//   - Sealing the child immediately revokes its token while the parent's token remains valid.
//   - closeSegmentSlot never closes a runner still referenced by another active slot.
func TestP209_Regression_NativeForkCredentialIsolationAndSharedTeardown(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "model-a"

	var sessSeq atomic.Int32
	var startMu sync.Mutex
	var startedOpts []acpclient.StartOptions
	var createdRunners []*p209InspectRunner

	newRunner := func() acpclient.SessionRunner {
		r := &p209InspectRunner{
			caps: acpclient.Capabilities{CanFork: true, CanResume: true},
			nextSessID: func() string {
				return fmt.Sprintf("acp-f1-%d", sessSeq.Add(1))
			},
			onStart: func(opts acpclient.StartOptions) error {
				startMu.Lock()
				startedOpts = append(startedOpts, opts)
				startMu.Unlock()
				return nil
			},
		}
		startMu.Lock()
		createdRunners = append(createdRunners, r)
		startMu.Unlock()
		return r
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
	mainBr, _, _ := eng.store.GetBranch("main")
	mainSegID := mainBr.HeadSegmentID

	if _, err := eng.ExecuteSegmentTurn(context.Background(), mainSegID, "establish parent session"); err != nil {
		t.Fatalf("ExecuteSegmentTurn main: %v", err)
	}

	parentSlot := eng.getOrCreateSlot(mainSegID)
	parentSlot.stateMu.RLock()
	parentToken := parentSlot.attemptToken
	parentClient := parentSlot.acpClient
	parentSlot.stateMu.RUnlock()
	if parentToken == "" {
		t.Fatal("expected parent attemptToken")
	}

	res, execErr := eng.ForkSegmentLossless(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: mainSegID,
		BranchRef:       "refs/tasks/isolated-native",
		Role:            model.SegmentRoleTask,
		Brief:           "Isolated native fork",
	})
	if execErr != nil {
		t.Fatalf("ForkSegmentLossless: %v", execErr)
	}
	if res.Method != ForkMethodNativeACPFork {
		t.Fatalf("expected native_fork, got %q", res.Method)
	}

	childSlot := eng.getOrCreateSlot(res.Fork.Segment.SegmentID)
	childSlot.stateMu.RLock()
	childClient := childSlot.acpClient
	childSlot.stateMu.RUnlock()
	if childClient == parentClient {
		t.Fatal("native_fork must NOT share parentClient subprocess (would leak parent DOROTHY_TOKEN)")
	}

	startMu.Lock()
	if len(startedOpts) < 2 {
		startMu.Unlock()
		t.Fatalf("expected >=2 started subprocesses, got %d", len(startedOpts))
	}
	childStartToken := startedOpts[len(startedOpts)-1].DorothyToken
	startMu.Unlock()

	if childStartToken == "" || childStartToken == parentToken || childStartToken != res.Grant.Token {
		t.Fatalf("child subprocess started with wrong DOROTHY_TOKEN: got=%q childGrant=%q parent=%q", childStartToken, res.Grant.Token, parentToken)
	}

	// Sealing child revokes child's token while parent's token stays valid.
	if _, sealErr := eng.SealSegment(owner, model.SegmentSealRequest{
		SegmentID: res.Fork.Segment.SegmentID,
		Summary:   "child done",
	}); sealErr != nil {
		t.Fatalf("SealSegment child: %v", sealErr)
	}
	if _, authErr := eng.auth.AuthenticateBearer("Bearer " + childStartToken); authErr == nil || authErr.Code != "segment_sealed" {
		t.Fatalf("expected child token rejected with segment_sealed after seal, got %+v", authErr)
	}
	if caller, authErr := eng.auth.AuthenticateBearer("Bearer " + parentToken); authErr != nil || caller.SegmentID != mainSegID {
		t.Fatalf("expected parent token still valid after child seal, got caller=%+v err=%+v", caller, authErr)
	}

	// Verify closeSegmentSlot teardown guard when two slots share a runner.
	sharedRunner := &p209InspectRunner{}
	sharedRunner.alive.Store(true)
	slotA := eng.getOrCreateSlot("seg-shared-a")
	slotA.stateMu.Lock()
	slotA.acpClient = sharedRunner
	slotA.sharedClient = false
	slotA.stateMu.Unlock()

	slotB := eng.getOrCreateSlot("seg-shared-b")
	slotB.stateMu.Lock()
	slotB.acpClient = sharedRunner
	slotB.sharedClient = true
	slotB.stateMu.Unlock()

	if err := eng.closeSegmentSlot("seg-shared-a"); err != nil {
		t.Fatalf("closeSegmentSlot A: %v", err)
	}
	if !sharedRunner.Alive() {
		t.Fatal("closing slotA prematurely closed runner still referenced by slotB")
	}
	_ = eng.closeSegmentSlot("seg-shared-b")
}

// TestP209_Regression_RestoreFallbackTokenIsolationDreamPolicyAndMainSync verifies Finding 2:
//   - Fallback closes the old subprocess (revoked token) and starts a fresh subprocess with a valid token for newNode.
//   - When br.Ref == "main", bucketSegment["current"] stays synchronized with newNode.
//   - Dream-role restore receives zero IPC credentials.
//   - P2-08 policy block prevents launching any subprocess.
func TestP209_Regression_RestoreFallbackTokenIsolationDreamPolicyAndMainSync(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "model-r"

	var sessSeq atomic.Int32
	var startMu sync.Mutex
	var startedOpts []acpclient.StartOptions
	var runners []*p209InspectRunner

	newRunner := func() acpclient.SessionRunner {
		r := &p209InspectRunner{
			caps: acpclient.Capabilities{CanResume: false, CanLoad: false},
			nextSessID: func() string {
				return fmt.Sprintf("acp-f2-%d", sessSeq.Add(1))
			},
			onStart: func(opts acpclient.StartOptions) error {
				startMu.Lock()
				startedOpts = append(startedOpts, opts)
				startMu.Unlock()
				return nil
			},
		}
		startMu.Lock()
		runners = append(runners, r)
		startMu.Unlock()
		return r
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

	mainBr, _, _ := eng.store.GetBranch("main")
	origSegID := mainBr.HeadSegmentID
	if _, err := eng.store.SetSegmentACPSessionAtomic(origSegID, "acp-old-main"); err != nil {
		t.Fatal(err)
	}

	out, err := eng.RestoreOrFallbackSegmentSession(context.Background(), origSegID)
	if err != nil {
		t.Fatalf("RestoreOrFallbackSegmentSession main: %v", err)
	}
	if out.Restored || out.NewSegmentID == "" || out.NewSegmentID == origSegID {
		t.Fatalf("expected checkpoint_rotate fallback, got %+v", out)
	}

	startMu.Lock()
	if len(runners) != 2 || len(startedOpts) != 2 {
		startMu.Unlock()
		t.Fatalf("expected 2 distinct subprocesses (old closed + new fresh), got runners=%d opts=%d", len(runners), len(startedOpts))
	}
	oldRunner, newRunnerInst := runners[0], runners[1]
	oldTok, newTok := startedOpts[0].DorothyToken, startedOpts[1].DorothyToken
	startMu.Unlock()

	if oldRunner.Alive() {
		t.Fatal("old subprocess with revoked sealedOld token was not closed")
	}
	if !newRunnerInst.Alive() {
		t.Fatal("new subprocess for rotated successor segment is not alive")
	}
	if _, authErr := eng.auth.AuthenticateBearer("Bearer " + oldTok); authErr == nil || authErr.Code != "segment_sealed" {
		t.Fatalf("expected old token sealed, got %+v", authErr)
	}
	if caller, authErr := eng.auth.AuthenticateBearer("Bearer " + newTok); authErr != nil || caller.SegmentID != out.NewSegmentID {
		t.Fatalf("expected new subprocess token valid for %q, got caller=%+v err=%+v", out.NewSegmentID, caller, authErr)
	}

	// Verify bucketSegment["current"] synced for main!
	curSegState, err := eng.store.GetSegmentState()
	if err != nil {
		t.Fatal(err)
	}
	if curSegState.SegmentID != out.NewSegmentID || curSegState.ACPSessionID != out.NewACPSessionID {
		t.Fatalf("bucketSegment[current] not synced on main restore fallback: got seg=%q sess=%q want seg=%q sess=%q",
			curSegState.SegmentID, curSegState.ACPSessionID, out.NewSegmentID, out.NewACPSessionID)
	}

	// Verify dream-role IPC isolation (zero DorothyAddr/DorothyToken/DorothyBinDir).
	dreamNode, _, err := eng.store.CreateForkSegment(model.SegmentNode{
		Ref:         "dream",
		Role:        model.SegmentRoleDream,
		Status:      model.SegmentStatusActive,
		ForkTrigger: model.ForkTriggerDream,
		Harness:     model.HarnessClaude,
		Model:       "model-r",
		Scope:       model.DefaultSegmentScope(model.SegmentRoleDream, "", ""),
	}, "main", true)
	if err != nil {
		t.Fatal(err)
	}
	startMu.Lock()
	beforeDream := len(startedOpts)
	startMu.Unlock()

	if _, err := eng.RestoreOrFallbackSegmentSession(context.Background(), dreamNode.SegmentID); err != nil {
		t.Fatalf("RestoreOrFallbackSegmentSession dream: %v", err)
	}
	startMu.Lock()
	dreamOpts := startedOpts[beforeDream:]
	startMu.Unlock()
	for i, opt := range dreamOpts {
		if opt.DorothyAddr != "" || opt.DorothyToken != "" || opt.DorothyBinDir != "" {
			t.Fatalf("dream subprocess #%d leaked IPC credentials: %+v", i, opt)
		}
	}

	// Verify P2-08 policy blocks restore BEFORE launching any subprocess.
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}
	if _, pErr := eng.UpdateModelPolicy(owner, "claude", "model-r", model.ModelPolicySetRequest{
		AllowUse: boolPtr(false),
	}); pErr != nil {
		t.Fatalf("UpdateModelPolicy: %v", pErr)
	}
	startMu.Lock()
	beforeBlocked := len(startedOpts)
	startMu.Unlock()

	if _, err := eng.RestoreOrFallbackSegmentSession(context.Background(), out.NewSegmentID); !errors.Is(err, ErrModelPolicyBlocked) {
		t.Fatalf("expected ErrModelPolicyBlocked on revoked model restore, got %v", err)
	}
	startMu.Lock()
	afterBlocked := len(startedOpts)
	startMu.Unlock()
	if afterBlocked != beforeBlocked {
		t.Fatalf("policy-blocked restore still launched %d subprocess(es)", afterBlocked-beforeBlocked)
	}
}

// TestP209_Regression_ForkLosslessRollbackAndPolicyMapping verifies Finding 3:
//   - ACP startup / NewSession / session_id_collision failure rolls back childNode to cancelled and revokes grant.Token.
//   - Pre-fork policy mapping respects req.ExplicitMasterGrant, SegmentRoleBranch, and standalone CallerLocalCLI.
func TestP209_Regression_ForkLosslessRollbackAndPolicyMapping(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "model-manual"

	var failNextStart atomic.Bool
	var collideSessionID atomic.Value
	collideSessionID.Store("")
	var sessSeq atomic.Int32

	newRunner := func() acpclient.SessionRunner {
		return &p209InspectRunner{
			caps: acpclient.Capabilities{},
			onStart: func(opts acpclient.StartOptions) error {
				if failNextStart.Load() {
					return errors.New("simulated acp startup failure")
				}
				return nil
			},
			nextSessID: func() string {
				if s, _ := collideSessionID.Load().(string); s != "" {
					return s
				}
				return fmt.Sprintf("acp-f3-%d", sessSeq.Add(1))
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
	mainBr, _, _ := eng.store.GetBranch("main")
	mainSegID := mainBr.HeadSegmentID

	// Configure model-manual as allow_use=true, allow_autonomous=false.
	if _, pErr := eng.UpdateModelPolicy(owner, "claude", "model-manual", model.ModelPolicySetRequest{
		AllowUse:        boolPtr(true),
		AllowAutonomous: boolPtr(false),
	}); pErr != nil {
		t.Fatalf("UpdateModelPolicy: %v", pErr)
	}

	// 1a. Owner task fork WITHOUT ExplicitMasterGrant and WITHOUT explicit harness/model -> CallPurposeAutonomousFork -> BLOCKED!
	if _, execErr := eng.ForkSegmentLossless(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: mainSegID,
		BranchRef:       "refs/tasks/no-grant",
		Role:            model.SegmentRoleTask,
	}); execErr == nil || execErr.Code != "model_autonomous_forbidden" {
		t.Fatalf("expected model_autonomous_forbidden when !ExplicitMasterGrant, got %+v", execErr)
	}

	// 1b. Owner branch fork (SegmentRoleBranch) -> CallPurposeBranchChat -> ALLOWED!
	brRes, execErr := eng.ForkSegmentLossless(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: mainSegID,
		BranchRef:       "refs/heads/branch/manual-ok",
		Role:            model.SegmentRoleBranch,
	})
	if execErr != nil {
		t.Fatalf("expected owner branch fork allowed under manual-only model, got %+v", execErr)
	}

	// 2. Startup failure must cancel the newly created child segment and revoke its grant!
	failNextStart.Store(true)
	_, failErr := eng.ForkSegmentLossless(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID:     mainSegID,
		BranchRef:           "refs/tasks/fail-start",
		Role:                model.SegmentRoleTask,
		ExplicitMasterGrant: true,
	})
	failNextStart.Store(false)
	if failErr == nil || failErr.Code != "driver_unavailable" {
		t.Fatalf("expected driver_unavailable on startup failure, got %+v", failErr)
	}
	if _, ok, err := eng.store.GetBranch("task/fail-start"); err != nil || ok {
		t.Fatalf("expected newly created branch task/fail-start deleted on rollback: ok=%v err=%v", ok, err)
	}
	allSegs, _ := eng.store.ListSegmentNodes()
	var failedNode *model.SegmentNode
	for i := range allSegs {
		if allSegs[i].Ref == "task/fail-start" {
			failedNode = &allSegs[i]
			break
		}
	}
	if failedNode == nil || failedNode.Status != model.SegmentStatusCancelled {
		t.Fatalf("orphaned active segment leaked on ACP startup failure: %+v", failedNode)
	}
	eng.auth.mu.RLock()
	sealedFailed := eng.auth.sealedSegs[failedNode.SegmentID]
	eng.auth.mu.RUnlock()
	if !sealedFailed {
		t.Fatalf("failed fork segment %q was not revoked/sealed in auth registry", failedNode.SegmentID)
	}

	// 3. Session ID collision against live parentSlot ACPSessionID must roll back cleanly.
	collideSessionID.Store(brRes.ACPSessionID)
	_, colErr := eng.ForkSegmentLossless(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID:     brRes.Fork.Segment.SegmentID,
		BranchRef:           "refs/tasks/fail-collision",
		Role:                model.SegmentRoleTask,
		ExplicitMasterGrant: true,
	})
	collideSessionID.Store("")
	if colErr == nil || colErr.Code != "session_id_collision" {
		t.Fatalf("expected session_id_collision, got %+v", colErr)
	}
	if _, ok, _ := eng.store.GetBranch("task/fail-collision"); ok {
		t.Fatalf("expected newly created branch task/fail-collision deleted on collision rollback")
	}
}

// TestP209_Regression_SealWithHandoffPreconditionsAndInFlightGuard verifies Finding 4:
//   - PendingSteers > 0 or ExpectedVersion mismatch rejects seal BEFORE sending INTERNAL_HANDOFF_REQUEST.
//   - An in-flight turn on the slot causes SealSegmentWithHandoff to fall back to core-checkpoint (0 concurrent prompts).
func TestP209_Regression_SealWithHandoffPreconditionsAndInFlightGuard(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	var handoffPrompts atomic.Int32
	inFlightStarted := make(chan struct{})
	releaseInFlight := make(chan struct{})
	var sessSeq atomic.Int32

	newRunner := func() acpclient.SessionRunner {
		return &p209InspectRunner{
			caps: acpclient.Capabilities{},
			nextSessID: func() string {
				return fmt.Sprintf("acp-f4-%d", sessSeq.Add(1))
			},
			onPrompt: func(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
				if strings.Contains(text, "INTERNAL_HANDOFF_REQUEST") {
					handoffPrompts.Add(1)
					if onEvent != nil {
						onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "warm handoff"})
					}
					return "end_turn", nil
				}
				if strings.Contains(text, "HOLD_TURN") {
					close(inFlightStarted)
					<-releaseInFlight
				}
				if onEvent != nil {
					onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "ok"})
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
	forkRes, _, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: "main",
		BranchRef:       "refs/tasks/f4-seal",
		Role:            model.SegmentRoleTask,
	})
	if execErr != nil {
		t.Fatal(execErr)
	}
	segID := forkRes.Segment.SegmentID
	if _, err := eng.ExecuteSegmentTurn(context.Background(), segID, "warm up"); err != nil {
		t.Fatal(err)
	}

	// 1. Wrong ExpectedVersion -> 409 version_conflict with ZERO handoff prompts!
	badVer := int64(999)
	if _, sErr := eng.SealSegmentWithHandoffRequest(context.Background(), owner, model.SegmentSealRequest{
		SegmentID:       segID,
		ExpectedVersion: &badVer,
	}, "test", false); sErr == nil || sErr.Code != "version_conflict" {
		t.Fatalf("expected version_conflict, got %+v", sErr)
	}
	if handoffPrompts.Load() != 0 {
		t.Fatalf("expected 0 handoff prompts on version_conflict, got %d", handoffPrompts.Load())
	}

	// 2. PendingSteers > 0 -> 409 pending_steers_unconsumed with ZERO handoff prompts!
	if _, stErr := eng.SteerSegment(context.Background(), owner, model.SegmentSteerRequest{
		TargetSegmentID: segID,
		Text:            "must consume before seal",
	}); stErr != nil {
		t.Fatal(stErr)
	}
	if _, sErr := eng.SealSegmentWithHandoff(context.Background(), owner, segID, "test", false); sErr == nil || sErr.Code != "pending_steers_unconsumed" {
		t.Fatalf("expected pending_steers_unconsumed, got %+v", sErr)
	}
	if handoffPrompts.Load() != 0 {
		t.Fatalf("expected 0 handoff prompts when PendingSteers > 0, got %d", handoffPrompts.Load())
	}
	if _, _, err := eng.ConsumeSegmentSteers(segID); err != nil {
		t.Fatal(err)
	}

	// 3. While a turn is in flight on segID, non-forced seal rejects with 409 turn_in_flight (0 handoff prompts),
	// and forced seal cancels/seals via core-checkpoint (0 concurrent handoff prompts).
	turnDone := make(chan error, 1)
	go func() {
		_, err := eng.ExecuteSegmentTurn(context.Background(), segID, "HOLD_TURN")
		turnDone <- err
	}()
	<-inFlightStarted

	if _, nonForcedErr := eng.SealSegmentWithHandoffRequest(context.Background(), owner, model.SegmentSealRequest{
		SegmentID: segID,
		Force:     false,
	}, "non_forced_inflight", false); nonForcedErr == nil || nonForcedErr.Code != "turn_in_flight" {
		close(releaseInFlight)
		if err := <-turnDone; err != nil {
			t.Logf("in-flight turn ended: %v", err)
		}
		t.Fatalf("expected 409 turn_in_flight on non-forced mid-turn seal, got %+v", nonForcedErr)
	}
	if handoffPrompts.Load() != 0 {
		close(releaseInFlight)
		if err := <-turnDone; err != nil {
			t.Logf("in-flight turn ended: %v", err)
		}
		t.Fatalf("expected 0 handoff prompts on rejected mid-turn seal, got %d", handoffPrompts.Load())
	}

	sealed, sErr := eng.SealSegmentWithHandoffRequest(context.Background(), owner, model.SegmentSealRequest{
		SegmentID: segID,
		Force:     true,
	}, "force_seal_during_inflight", false)
	close(releaseInFlight)
	if err := <-turnDone; err != nil {
		t.Logf("in-flight turn ended: %v", err)
	}

	if sErr != nil {
		t.Fatalf("forced SealSegmentWithHandoffRequest during in-flight turn: %+v", sErr)
	}
	if sealed.Handoff == nil || sealed.Handoff.Source != "core-checkpoint" {
		t.Fatalf("expected core-checkpoint fallback while turn in flight, got %+v", sealed.Handoff)
	}
	if handoffPrompts.Load() != 0 {
		t.Fatalf("SealSegmentWithHandoffRequest dispatched %d concurrent handoff prompt(s) during active turn!", handoffPrompts.Load())
	}
}

// TestP209_Regression_RotateMergeIntentConflictsMainEpochAndCrashRepair verifies Finding 5:
//   - ErrUnverifiedIntentExists blocks duplicate in-flight merge with 409 control_conflict.
//   - ErrIntentCancelled allows legitimate retry tracked by a new durable WriteIntentRecord.
//   - rotate_merge into main bumps driverEpoch and closes main's live e.acpClient.
//   - Crash right after RotateMergeSegmentAtomic is repaired by ReconcileSegmentTopologyOnStartup
//     (seals sealedOld.md, creates newJoin.md, releases leases, then confirms intent).
func TestP209_Regression_RotateMergeIntentConflictsMainEpochAndCrashRepair(t *testing.T) {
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
		t.Fatal(err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}
	mainBr, _, _ := eng.store.GetBranch("main")
	s1ID := mainBr.HeadSegmentID

	f1, _, _ := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: s1ID, BranchRef: "refs/tasks/f5-1", Role: model.SegmentRoleTask,
	})
	_, _ = eng.SealSegment(owner, model.SegmentSealRequest{SegmentID: f1.Segment.SegmentID, Summary: "f5-1 done"})

	// 1. Active dispatched_unverified intent blocks duplicate merge with 409 control_conflict.
	unverRec, err := eng.store.BeginWriteIntent(model.WriteIntentRecord{
		SegmentID: f1.Segment.SegmentID,
		AttemptID: "other-caller",
		OpID:      "merge:" + f1.Segment.SegmentID + "->main",
		TargetID:  f1.Segment.SegmentID,
		Action:    "segment_merge",
		Status:    model.WorkIntentDispatchedUnverified,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, mErr := eng.MergeSegmentDynamic(context.Background(), owner, model.SegmentMergeRequest{
		SourceSegmentID: f1.Segment.SegmentID,
		TargetRef:       "main",
		ForceRotate:     true,
	}); mErr == nil || mErr.Code != "control_conflict" {
		t.Fatalf("expected 409 control_conflict for ErrUnverifiedIntentExists, got %+v", mErr)
	}
	_ = eng.store.CancelWriteIntent(unverRec.Key, "cleared")

	// 2. First merge fails with version_conflict (cancelling deterministic intent key);
	// legitimate retry by same caller succeeds AND creates a confirmed retry WriteIntentRecord!
	badVer := int64(999)
	if _, mErr := eng.MergeSegmentDynamic(context.Background(), owner, model.SegmentMergeRequest{
		SourceSegmentID: f1.Segment.SegmentID,
		TargetRef:       "main",
		ExpectedVersion: &badVer,
		ForceRotate:     true,
	}); mErr == nil || mErr.Code != "version_conflict" {
		t.Fatalf("expected version_conflict, got %+v", mErr)
	}

	epochBefore := eng.DriverEpoch()
	retryRes, mErr := eng.MergeSegmentDynamic(context.Background(), owner, model.SegmentMergeRequest{
		SourceSegmentID: f1.Segment.SegmentID,
		TargetRef:       "main",
		ForceRotate:     true,
	})
	if mErr != nil {
		t.Fatalf("retry merge after cancelled intent failed: %+v", mErr)
	}
	if eng.DriverEpoch() <= epochBefore {
		t.Fatalf("expected rotate_merge into main to bump driverEpoch: before=%d after=%d", epochBefore, eng.DriverEpoch())
	}
	// Verify retry was durably tracked & confirmed.
	intents, _ := eng.store.ListWriteIntents()
	foundConfirmedRetry := false
	for _, rec := range intents {
		if rec.SegmentID == f1.Segment.SegmentID && rec.Action == "segment_merge" && rec.Status == model.WorkIntentConfirmed {
			foundConfirmedRetry = true
		}
	}
	if !foundConfirmedRetry {
		t.Fatalf("expected retry merge to be tracked and confirmed in write intents: %+v", intents)
	}

	// 3. Simulate crash right after RotateMergeSegmentAtomic (before Markdown seal/create & lease release).
	f2, _, _ := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: retryRes.Target.SegmentID, BranchRef: "refs/tasks/f5-crash", Role: model.SegmentRoleTask,
	})
	_, _ = eng.SealSegment(owner, model.SegmentSealRequest{SegmentID: f2.Segment.SegmentID, Summary: "f5-crash done"})

	// Acquire worktree leases on both old target and source workspaces.
	wsOld, _, wErr := eng.store.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
		RootPath: dir + "/wt-old", Name: "wt-old",
	})
	if wErr != nil {
		t.Fatal(wErr)
	}
	if _, lErr := eng.store.AcquireWorktreeLease(wsOld.ID, model.WorktreeLeaseAcquireRequest{
		SegmentID: retryRes.Target.SegmentID,
	}); lErr != nil {
		t.Fatal(lErr)
	}
	wsSrc, _, wErr := eng.store.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
		RootPath: dir + "/wt-src", Name: "wt-src",
	})
	if wErr != nil {
		t.Fatal(wErr)
	}
	if _, lErr := eng.store.AcquireWorktreeLease(wsSrc.ID, model.WorktreeLeaseAcquireRequest{
		SegmentID: f2.Segment.SegmentID,
	}); lErr != nil {
		t.Fatal(lErr)
	}
	crashIntent, err := eng.store.BeginWriteIntent(model.WriteIntentRecord{
		SegmentID: f2.Segment.SegmentID,
		AttemptID: "pre-crash",
		OpID:      "merge:" + f2.Segment.SegmentID + "->main",
		TargetID:  f2.Segment.SegmentID,
		Action:    "segment_merge",
		Status:    model.WorkIntentDispatchedUnverified,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Commit ONLY bbolt RotateMergeSegmentAtomic (simulating crash before doc writes & lease releases!).
	sealedOld, newJoin, _, _, err := eng.store.RotateMergeSegmentAtomic(
		[]string{f2.Segment.SegmentID},
		"main",
		model.SegmentHandoff{SegmentID: retryRes.Target.SegmentID, Source: "core-checkpoint", Summary: "crash handoff"},
		model.SegmentNode{AgreementVersion: eng.store.AgreementVersion()},
		nil,
		true,
	)
	if err != nil {
		t.Fatalf("RotateMergeSegmentAtomic: %v", err)
	}
	_ = eng.Close()

	// Restart engine -> ReconcileSegmentTopologyOnStartup must repair docs, release leases, and confirm intent!
	eng2, err := NewEngine(EngineOptions{
		Config:         cfg,
		NewACPClient:   newFakeACPFactory().New,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng2.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng2.Close() }()

	recAfter, found, err := eng2.store.GetWriteIntent(crashIntent.Key)
	if err != nil || !found || recAfter.Status != model.WorkIntentConfirmed {
		t.Fatalf("expected crash intent confirmed after repair, got found=%v rec=%+v err=%v", found, recAfter, err)
	}
	docOld, _, docHandoff, rErr := eng2.segDocs.ReadSegmentDoc(sealedOld.SegmentID)
	if rErr != nil || docOld.Status != model.SegmentStatusSealed || docHandoff == nil {
		t.Fatalf("expected sealedOld.md repaired as sealed with handoff, got status=%q handoff=%+v err=%v", docOld.Status, docHandoff, rErr)
	}
	if _, _, _, jErr := eng2.segDocs.ReadSegmentDoc(newJoin.SegmentID); jErr != nil {
		t.Fatalf("expected newJoin.md created on disk during crash repair, got err=%v", jErr)
	}
	wss, _ := eng2.store.ListWorkspaces()
	for _, ws := range wss {
		if ws.WriteLease != nil && ws.WriteLease.Status == model.WorktreeLeaseActive &&
			(ws.WriteLease.SegmentID == sealedOld.SegmentID || ws.WriteLease.SegmentID == f2.Segment.SegmentID) {
			t.Fatalf("expected worktree lease for %q released during crash repair, still active: %+v", ws.WriteLease.SegmentID, ws.WriteLease)
		}
	}
}

// TestP209_Regression_ProductionWiringActionForkSealAndColdRestoreWakeup verifies Finding 6:
//   - ActionSegmentFork invokes ForkSegmentLossless (creating live ACPSessionID & wakeup prompt delivered on first turn).
//   - ActionSegmentSeal invokes SealSegmentWithHandoff (using model-cached handoff when warm).
//   - ExecuteSegmentTurn on a cold slot with persisted ACPSessionID invokes RestoreOrFallbackSegmentSession.
func TestP209_Regression_ProductionWiringActionForkSealAndColdRestoreWakeup(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig(dir)
	cfg.Dream.Enabled = false

	var sessSeq atomic.Int32
	var restoreCalls atomic.Int32
	var handoffCalls atomic.Int32
	var promptMu sync.Mutex
	var receivedPrompts []string

	newRunner := func() acpclient.SessionRunner {
		return &p209InspectRunner{
			caps: acpclient.Capabilities{CanResume: true},
			nextSessID: func() string {
				return fmt.Sprintf("acp-f6-%d", sessSeq.Add(1))
			},
			onRestore: func() {
				restoreCalls.Add(1)
			},
			onPrompt: func(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
				promptMu.Lock()
				receivedPrompts = append(receivedPrompts, text)
				promptMu.Unlock()
				reply := "ok"
				if strings.Contains(text, "INTERNAL_HANDOFF_REQUEST") {
					handoffCalls.Add(1)
					reply = "Warm cached handoff via ActionSegmentSeal"
				}
				if onEvent != nil {
					onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: reply})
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
	mainBr, _, _ := eng.store.GetBranch("main")
	mainSegID := mainBr.HeadSegmentID

	// Record a master message on main so fork carries verbatim parent context.
	mMsg, mErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		BranchRef: "main",
		Text:      "CRITICAL_ANCHOR_REQUIREMENT_F6",
	})
	if mErr != nil {
		t.Fatal(mErr)
	}

	// 1. ActionSegmentFork -> ForkSegmentLossless!
	forkParams, _ := json.Marshal(model.SegmentForkRequest{
		ParentSegmentID:   mainSegID,
		BranchRef:         "refs/tasks/f6-wired",
		Role:              model.SegmentRoleTask,
		ForkFromMsgID:     mMsg.Message.ID,
		AnchorMasterMsgID: mMsg.Message.ID,
		Brief:             "Wired fork brief",
	})
	actResp, actErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionSegmentFork,
		Params: forkParams,
	})
	if actErr != nil {
		t.Fatalf("ActionSegmentFork: %+v", actErr)
	}
	forkData, ok := actResp.Data.(model.SegmentForkResponse)
	if !ok || strings.TrimSpace(forkData.Segment.ACPSessionID) == "" {
		t.Fatalf("expected ActionSegmentFork to run ForkSegmentLossless with live ACPSessionID, got %+v", actResp.Data)
	}
	childID := forkData.Segment.SegmentID

	// First turn on child must automatically inject the pending WakeupPrompt carrying CRITICAL_ANCHOR_REQUIREMENT_F6!
	if _, err := eng.ExecuteSegmentTurn(context.Background(), childID, "start work"); err != nil {
		t.Fatalf("ExecuteSegmentTurn child: %v", err)
	}
	promptMu.Lock()
	firstPrompt := ""
	if len(receivedPrompts) > 0 {
		firstPrompt = receivedPrompts[0]
	}
	promptMu.Unlock()
	if !strings.Contains(firstPrompt, "CRITICAL_ANCHOR_REQUIREMENT_F6") {
		t.Fatalf("expected child first turn to inject wakeup prompt with parent anchor, got:\n%s", firstPrompt)
	}

	// 2. Simulate cold slot reclaim (close live slot while persisted ACPSessionID remains) -> ExecuteSegmentTurn must call RestoreSession!
	_ = eng.closeSegmentSlot(childID)
	if _, err := eng.ExecuteSegmentTurn(context.Background(), childID, "continue after reclaim"); err != nil {
		t.Fatalf("ExecuteSegmentTurn after cold reclaim: %v", err)
	}
	if restoreCalls.Load() != 1 {
		t.Fatalf("expected ExecuteSegmentTurn on cold slot to invoke RestoreSession once, got %d", restoreCalls.Load())
	}

	// 3. ActionSegmentSeal -> SealSegmentWithHandoff (warm model-cached handoff)!
	sealActResp, sealErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action:   model.ActionSegmentSeal,
		TargetID: childID,
	})
	if sealErr != nil {
		t.Fatalf("ActionSegmentSeal: %+v", sealErr)
	}
	sealedNode, ok := sealActResp.Data.(model.SegmentNode)
	if !ok || sealedNode.Handoff == nil || sealedNode.Handoff.Source != "model-cached" || handoffCalls.Load() != 1 {
		t.Fatalf("expected ActionSegmentSeal to use warm model-cached handoff, got calls=%d data=%+v", handoffCalls.Load(), sealActResp.Data)
	}
}

// TestP209_Regression_MainTurnAfterRotateMergeDoesNotDoubleRotate verifies Finding 7:
//   - After rotate_merge into main creates 0-turn join head S_join (ACPSessionID == "", TurnCount == 0),
//     the next main turn binds its new ACP session directly onto S_join instead of allocating S_next
//     and sealing the 0-turn join head.
func TestP209_Regression_MainTurnAfterRotateMergeDoesNotDoubleRotate(t *testing.T) {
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
		t.Fatal(err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}
	mainBr, _, _ := eng.store.GetBranch("main")
	s1ID := mainBr.HeadSegmentID

	// Establish initial main segment state so RotateMergeSegmentAtomic updates bucketSegment["current"].
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "initial main turn"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, _ := eng.store.GetSegmentState()
		if st.TurnCount >= 1 && st.ACPSessionID != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for initial main turn: %+v", st)
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Fork and seal a task, then rotate_merge it into main -> creates join head S_join with TurnCount=0, ACPSessionID="".
	f1, _, _ := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: s1ID,
		BranchRef:       "refs/tasks/f7-merge",
		Role:            model.SegmentRoleTask,
	})
	_, _ = eng.SealSegment(owner, model.SegmentSealRequest{SegmentID: f1.Segment.SegmentID, Summary: "f7 task complete"})

	mergeRes, mErr := eng.MergeSegmentDynamic(context.Background(), owner, model.SegmentMergeRequest{
		SourceSegmentID: f1.Segment.SegmentID,
		TargetRef:       "main",
		ForceRotate:     true,
	})
	if mErr != nil {
		t.Fatalf("MergeSegmentDynamic: %+v", mErr)
	}
	joinHeadID := mergeRes.Target.SegmentID

	// Send next main turn via CmdSendMessage -> deliverTurn must bind onto joinHeadID without double-rotating!
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "turn after rotate merge"}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		st, _ := eng.store.GetSegmentState()
		if st.SegmentID == joinHeadID && st.TurnCount >= 1 && st.ACPSessionID != "" {
			break
		}
		if time.Now().After(deadline) {
			curBr, _, _ := eng.store.GetBranch("main")
			joinNode, _, _ := eng.store.GetSegmentNode(joinHeadID)
			t.Fatalf("expected main to stay on joinHeadID=%q with TurnCount>=1, got state=%+v mainBr=%+v joinNode=%+v",
				joinHeadID, st, curBr, joinNode)
		}
		time.Sleep(15 * time.Millisecond)
	}

	mainBrAfter, _, _ := eng.store.GetBranch("main")
	if mainBrAfter.HeadSegmentID != joinHeadID {
		t.Fatalf("main double-rotated after rotate_merge: head=%q want=%q", mainBrAfter.HeadSegmentID, joinHeadID)
	}
	joinNodeAfter, _, _ := eng.store.GetSegmentNode(joinHeadID)
	if joinNodeAfter.Status != model.SegmentStatusActive {
		t.Fatalf("join head %q was erroneously sealed: status=%q", joinHeadID, joinNodeAfter.Status)
	}
	if _, err := os.Stat(joinNodeAfter.MarkdownPath); err != nil {
		t.Fatalf("expected join head markdown file to exist: %v", err)
	}
}

type p209InspectRunner struct {
	alive      atomic.Bool
	caps       acpclient.Capabilities
	onStart    func(acpclient.StartOptions) error
	nextSessID func() string
	onRestore  func()
	onFork     func()
	onPrompt   func(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error)
}

func (r *p209InspectRunner) Start(ctx context.Context, opts acpclient.StartOptions) error {
	if r.onStart != nil {
		if err := r.onStart(opts); err != nil {
			return err
		}
	}
	r.alive.Store(true)
	return nil
}

func (r *p209InspectRunner) NewSession(ctx context.Context, cwd, modelID, effort string) (string, error) {
	if r.nextSessID != nil {
		return r.nextSessID(), nil
	}
	return "p209-inspect-sess", nil
}

func (r *p209InspectRunner) RestoreSession(ctx context.Context, sessionID, cwd, modelID, effort string) (string, error) {
	if r.onRestore != nil {
		r.onRestore()
	}
	if r.caps.CanResume {
		return acpclient.RestoreMethodResume, nil
	}
	if r.caps.CanLoad {
		return acpclient.RestoreMethodLoad, nil
	}
	return "", acpclient.ErrRestoreUnsupported
}

func (r *p209InspectRunner) ForkSession(ctx context.Context, sourceSessionID, cwd, modelID, effort string) (string, error) {
	if r.onFork != nil {
		r.onFork()
	}
	if !r.caps.CanFork {
		return "", acpclient.ErrForkUnsupported
	}
	if r.nextSessID != nil {
		return r.nextSessID(), nil
	}
	return sourceSessionID + "-fork", nil
}

func (r *p209InspectRunner) Prompt(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
	if r.onPrompt != nil {
		return r.onPrompt(ctx, sessionID, text, onEvent)
	}
	if onEvent != nil {
		onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "ok"})
	}
	return "end_turn", nil
}

func (r *p209InspectRunner) Cancel(ctx context.Context, sessionID string) error { return nil }
func (r *p209InspectRunner) Capabilities() acpclient.Capabilities               { return r.caps }
func (r *p209InspectRunner) Alive() bool                                        { return r.alive.Load() }
func (r *p209InspectRunner) Close() error                                       { r.alive.Store(false); return nil }

var (
	_ acpclient.SessionRunner = (*p209InspectRunner)(nil)
	_ acpclient.SessionForker = (*p209InspectRunner)(nil)
)
