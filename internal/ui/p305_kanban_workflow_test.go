package ui

import (
	"context"
	"strings"
	"testing"
	"time"

	"dorothy/internal/core"
	"dorothy/internal/model"
)

// TestP305_KanbanSingleCardTracesReviewReworkDisconnectTakeoverAndMasterControl verifies
// V3-05 Kanban reflection:
//   - Two parallel workflow branches appear as two distinct single Kanban cards (never duplicated).
//   - Branch A completes cleanly on Attempt #1 and stays completed without being re-run.
//   - Branch B undergoes review rejection -> rework (Attempt #2) -> mid-flight disconnect +
//     write-scene verification -> Dot cross-harness takeover (Attempt #3 on codex/codex-backup) ->
//     mid-task master takeover & prompt injection & release -> independent review approval on v2 ->
//     acceptance & completion, while remaining ONE single Kanban card tracing all 3 attempts!
func TestP305_KanbanSingleCardTracesReviewReworkDisconnectTakeoverAndMasterControl(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	wsDir := t.TempDir()
	clk := newP216Clock(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	acp := &p216BlockingACPFactory{}

	yes := true
	eng := startP216Engine(t, dataDir, clk, acp, time.Hour, func(cfg *model.AppConfig) {
		cfg.Harness = model.HarnessConfig{
			Kind:  model.HarnessClaude,
			Model: "claude-sonnet",
		}
		cfg.HarnessPolicies = map[string]model.HarnessPolicy{
			string(model.HarnessClaude): {
				HarnessID:              string(model.HarnessClaude),
				Mode:                   model.PolicyModeAllowAll,
				DefaultAllowAutonomous: true,
				LoginEnvFingerprint:    "fp-claude-a",
				Models: map[string]model.ModelPermissionRule{
					"claude-sonnet": {ModelID: "claude-sonnet", AllowUse: &yes, AllowAutonomous: &yes, PresentInCatalog: true},
				},
			},
			string(model.HarnessCodex): {
				HarnessID:              string(model.HarnessCodex),
				Mode:                   model.PolicyModeAllowAll,
				DefaultAllowAutonomous: true,
				LoginEnvFingerprint:    "fp-codex-b",
				Models: map[string]model.ModelPermissionRule{
					"codex-backup": {ModelID: "codex-backup", AllowUse: &yes, AllowAutonomous: &yes, PresentInCatalog: true},
				},
			},
		}
	})
	defer func() { _ = eng.Close() }()
	eng.SetDotTakeoverJudge(p216MockJudge{})

	owner := p216Owner()
	ws, _, err := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
		RootPath: wsDir,
		Name:     "p305-kanban-repo",
	})
	if err != nil {
		t.Fatalf("ResolveOrCreateWorkspace: %v", err)
	}

	anchorResp, aErr := eng.SendSegmentMessage(ctx, owner, model.SegmentMessageRequest{
		BranchRef: "main",
		Speaker:   model.SpeakerMaster,
		Text:      "并行修好界面选择器和配置保存，先独立审查，别提交。",
	})
	if aErr != nil {
		t.Fatalf("seed main anchor: %v", aErr)
	}

	st := NewState(eng)
	st.SetWebViewBackend(NewFakeWebViewBackend())
	kb, err := NewKanbanApp(KanbanAppOptions{
		Sidebar:     st.Sidebar(),
		State:       st,
		Gateway:     &p216EngineGateway{eng: eng},
		OwnerCaller: owner,
		Workspace:   ws.ID,
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("NewKanbanApp: %v", err)
	}
	if _, err := kb.Open(ctx, true); err != nil {
		t.Fatalf("kb.Open: %v", err)
	}

	wf, wfErr := eng.CreateWorkflowPlan(ctx, owner, core.WorkflowPlanRequest{
		Title:             "V3-05 Kanban Trace Workflow",
		AnchorMasterMsgID: anchorResp.Message.ID,
		ShouldSplit:       true,
		WorkspaceID:       ws.ID,
		WorkspaceDir:      ws.RootPath,
		Steps: []core.WorkflowStepSpec{
			{
				StepID:                   "branch-a",
				Title:                    "修复设置页模型选择",
				WorkspaceID:              ws.ID,
				WorkspaceDir:             ws.RootPath,
				Harness:                  model.HarnessClaude,
				Model:                    "claude-sonnet",
				RequireIndependentReview: true,
				ReviewerHarness:          model.HarnessCodex,
				ReviewerModel:            "codex-backup",
			},
			{
				StepID:                   "branch-b",
				Title:                    "排查配置保存失败",
				WorkspaceID:              ws.ID,
				WorkspaceDir:             ws.RootPath,
				Harness:                  model.HarnessClaude,
				Model:                    "claude-sonnet",
				RequireIndependentReview: true,
				ReviewerHarness:          model.HarnessCodex,
				ReviewerModel:            "codex-backup",
			},
		},
	})
	if wfErr != nil {
		t.Fatalf("CreateWorkflowPlan: %v", wfErr)
	}

	dispA, errA := eng.DispatchWorkflowStep(ctx, owner, core.DispatchWorkflowStepRequest{WorkflowID: wf.WorkflowID, StepID: "branch-a"})
	if errA != nil {
		t.Fatalf("dispatch A: %v", errA)
	}
	dispB, errB := eng.DispatchWorkflowStep(ctx, owner, core.DispatchWorkflowStepRequest{WorkflowID: wf.WorkflowID, StepID: "branch-b"})
	if errB != nil {
		t.Fatalf("dispatch B: %v", errB)
	}
	taskA := dispA.Step.TaskID
	taskB := dispB.Step.TaskID

	// Complete Branch A on v1.
	if _, err := eng.SubmitWorkflowStepArtifact(ctx, owner, core.SubmitStepArtifactRequest{
		WorkflowID:  wf.WorkflowID,
		StepID:      "branch-a",
		Summary:     "UI selector fixed v1",
		TestsPassed: true,
	}); err != nil {
		t.Fatalf("submit A v1: %v", err)
	}
	revA, rErr := eng.StartIndependentStepReview(ctx, owner, core.StartIndependentReviewRequest{WorkflowID: wf.WorkflowID, StepID: "branch-a"})
	if rErr != nil {
		t.Fatalf("review A: %v", rErr)
	}
	if _, err := eng.SubmitIndependentReviewVerdict(ctx, owner, core.SubmitReviewVerdictRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "branch-a",
		ReviewID:   revA.Review.ReviewID,
		Verdict:    core.ReviewVerdictApproved,
		Summary:    "A approved",
	}); err != nil {
		t.Fatalf("verdict A: %v", err)
	}
	if _, err := eng.AcceptAndMergeWorkflowStep(ctx, owner, core.AcceptStepRequest{
		WorkflowID:              wf.WorkflowID,
		StepID:                  "branch-a",
		ExpectedArtifactVersion: 1,
		ReviewID:                revA.Review.ReviewID,
	}); err != nil {
		t.Fatalf("accept A: %v", err)
	}

	// Branch B: v1 rejected -> rework (Attempt #2) -> disconnect -> verify -> cross-harness takeover (Attempt #3).
	if _, err := eng.SubmitWorkflowStepArtifact(ctx, owner, core.SubmitStepArtifactRequest{
		WorkflowID:  wf.WorkflowID,
		StepID:      "branch-b",
		Summary:     "Config fix v1",
		TestsPassed: true,
	}); err != nil {
		t.Fatalf("submit B v1: %v", err)
	}
	revB1, rErr := eng.StartIndependentStepReview(ctx, owner, core.StartIndependentReviewRequest{WorkflowID: wf.WorkflowID, StepID: "branch-b"})
	if rErr != nil {
		t.Fatalf("review B1: %v", rErr)
	}
	if _, err := eng.SubmitIndependentReviewVerdict(ctx, owner, core.SubmitReviewVerdictRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "branch-b",
		ReviewID:   revB1.Review.ReviewID,
		Verdict:    core.ReviewVerdictChangesRequested,
		Summary:    "missing atomic write check",
		Findings:   []string{"use atomic temp rename"},
	}); err != nil {
		t.Fatalf("reject B1: %v", err)
	}
	if _, err := eng.StartWorkflowStepRework(ctx, owner, core.StartStepReworkRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "branch-b",
		ReviewID:   revB1.Review.ReviewID,
	}); err != nil {
		t.Fatalf("rework B: %v", err)
	}

	// Simulate mid-flight disconnect right after dispatching create_pr on Attempt #2!
	if _, err := eng.HandleWorkflowStepDisconnect(ctx, owner, core.StepDisconnectRequest{
		WorkflowID:     wf.WorkflowID,
		StepID:         "branch-b",
		ErrorText:      "quota_exhausted mid-flight during create_pr",
		Dispatched:     true,
		SimulatedFault: true,
		UnknownExternalWrite: &model.PendingExternalOp{
			OpID:      "op-kanban-pr-305",
			Action:    "create_pr",
			TargetRef: "klarkxy/dorothy#config-fix",
			Status:    model.PendingOpDispatchedUnverified,
		},
	}); err != nil {
		t.Fatalf("disconnect B: %v", err)
	}

	// Sync Kanban during needs_verification -> still strictly 2 cards, Branch B shows needs_verification, pending op, and failed combo!
	if _, err := kb.SyncFromCore(ctx); err != nil {
		t.Fatalf("SyncFromCore during disconnect: %v", err)
	}
	if got := len(kb.Cards()); got != 2 {
		t.Fatalf("expected strictly 2 Kanban cards (no duplicates), got %d", got)
	}
	cardBVerify, ok := kb.Card(taskB)
	if !ok || !cardBVerify.NeedsVerification || len(cardBVerify.PendingOps) != 1 || len(cardBVerify.FailedCombos) != 1 {
		t.Fatalf("expected Branch B Kanban card to reflect NeedsVerification=true, 1 PendingOp, 1 FailedCombo, got %+v", cardBVerify)
	}

	// Verify write scene (confirming PR#305 already exists) & perform Dot cross-harness takeover onto codex/codex-backup (Attempt #3).
	if _, err := eng.VerifyWorkflowStepWriteScene(ctx, owner, core.StepWriteSceneVerifyRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "branch-b",
		ExternalOpVerify: &model.TaskExternalOpVerifyRequest{
			OpID:      "op-kanban-pr-305",
			Status:    model.PendingOpVerifiedCreated,
			ResultRef: "https://github.com/klarkxy/dorothy/pull/305",
			Evidence:  "verified PR #305 already created",
		},
		MarkLocalProcessStopped: true,
	}); err != nil {
		t.Fatalf("verify write scene B: %v", err)
	}
	takeoverDir := t.TempDir()
	toRes, toErr := eng.TakeoverWorkflowStepCrossHarness(ctx, owner, core.StepCrossHarnessTakeoverRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "branch-b",
		Takeover: model.TaskTakeoverRequest{
			CandidateCombos:     []model.HarnessModelCombo{{Harness: model.HarnessCodex, Model: "codex-backup"}},
			WorktreePath:        takeoverDir,
			LoginEnvFingerprint: "fp-codex-b",
			Reason:              "codex backup takes over after claude quota disconnect",
		},
	})
	if toErr != nil || !toRes.Takeover.TakenOver {
		t.Fatalf("takeover B: err=%v resp=%+v", toErr, toRes)
	}

	// Master directly takes over Branch B's fork segment -> Kanban reflects TakenOver=true & master controller!
	if _, err := eng.MasterTakeoverWorkflowStep(owner, core.MasterStepTakeoverRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "branch-b",
		Reason:     "inject extra test requirement",
	}); err != nil {
		t.Fatalf("master takeover B: %v", err)
	}
	if _, err := kb.SyncFromCore(ctx); err != nil {
		t.Fatalf("SyncFromCore during master takeover: %v", err)
	}
	cardBMaster, _ := kb.Card(taskB)
	if !cardBMaster.TakenOver || !strings.HasPrefix(cardBMaster.Controller, "master:") {
		t.Fatalf("expected Kanban card to show master takeover, got takenOver=%v controller=%q", cardBMaster.TakenOver, cardBMaster.Controller)
	}

	// Master injects prompt & releases back to Dot!
	if _, err := eng.MasterInjectWorkflowStepPrompt(ctx, owner, core.MasterStepPromptRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "branch-b",
		Text:       "同时补一条 Windows 路径兼容性测试。",
	}); err != nil {
		t.Fatalf("master inject prompt B: %v", err)
	}
	if _, err := eng.MasterReleaseWorkflowStep(owner, core.MasterStepReleaseRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "branch-b",
	}); err != nil {
		t.Fatalf("master release B: %v", err)
	}

	// Submit v2 -> independent review approves v2 -> accept & merge!
	if _, err := eng.SubmitWorkflowStepArtifact(ctx, owner, core.SubmitStepArtifactRequest{
		WorkflowID:  wf.WorkflowID,
		StepID:      "branch-b",
		Summary:     "Atomic config save + Windows path compatibility test v2",
		TestsPassed: true,
	}); err != nil {
		t.Fatalf("submit B v2: %v", err)
	}
	revB2, rErr := eng.StartIndependentStepReview(ctx, owner, core.StartIndependentReviewRequest{WorkflowID: wf.WorkflowID, StepID: "branch-b"})
	if rErr != nil {
		t.Fatalf("review B2: %v", rErr)
	}
	if _, err := eng.SubmitIndependentReviewVerdict(ctx, owner, core.SubmitReviewVerdictRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "branch-b",
		ReviewID:   revB2.Review.ReviewID,
		Verdict:    core.ReviewVerdictApproved,
		Summary:    "v2 approved",
	}); err != nil {
		t.Fatalf("approve B2: %v", err)
	}
	if _, err := eng.AcceptAndMergeWorkflowStep(ctx, owner, core.AcceptStepRequest{
		WorkflowID:              wf.WorkflowID,
		StepID:                  "branch-b",
		ExpectedArtifactVersion: 2,
		ReviewID:                revB2.Review.ReviewID,
	}); err != nil {
		t.Fatalf("accept B v2: %v", err)
	}

	// Final Kanban sync + inspect: strictly 2 cards total; Branch A has 1 attempt (never re-run),
	// Branch B is ONE single card tracing ALL 3 attempts + completed handoff ref!
	if _, err := kb.SyncFromCore(ctx); err != nil {
		t.Fatalf("final SyncFromCore: %v", err)
	}
	if _, err := kb.InspectTask(ctx, taskA); err != nil {
		t.Fatalf("InspectTask A: %v", err)
	}
	if _, err := kb.InspectTask(ctx, taskB); err != nil {
		t.Fatalf("InspectTask B: %v", err)
	}
	if got := len(kb.Cards()); got != 2 {
		t.Fatalf("expected strictly 2 Kanban cards at completion, got %d", got)
	}
	finalA, okA := kb.Card(taskA)
	finalB, okB := kb.Card(taskB)
	if !okA || !okB {
		t.Fatalf("missing final cards A=%v B=%v", okA, okB)
	}
	if finalA.Status != "completed" || finalA.AttemptCount != 1 || len(finalA.Attempts) != 1 {
		t.Fatalf("Branch A card must show completed with exactly 1 attempt, got status=%s count=%d attempts=%d",
			finalA.Status, finalA.AttemptCount, len(finalA.Attempts))
	}
	if finalB.Status != "completed" || finalB.AttemptCount != 3 || len(finalB.Attempts) != 3 {
		t.Fatalf("Branch B single card must trace all 3 attempts, got status=%s count=%d attempts=%d",
			finalB.Status, finalB.AttemptCount, len(finalB.Attempts))
	}
	if finalB.TakenOver || finalB.Harness != model.HarnessCodex || finalB.Model != "codex-backup" || finalB.HandoffRef == "" {
		t.Fatalf("unexpected final Branch B card state: %+v", finalB)
	}

	// Offline HTML render contains both single task cards & attempt trace without error.
	html := kb.RenderHTML(true)
	for _, want := range []string{taskA, taskB, "修复设置页模型选择", "排查配置保存失败"} {
		if !strings.Contains(html, want) {
			t.Fatalf("rendered Kanban HTML missing %q", want)
		}
	}
}
