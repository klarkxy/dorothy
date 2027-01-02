package core

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
)

type p305StaticTakeoverJudge struct {
	mu       sync.Mutex
	calls    int
	decision DotTakeoverDecision
	lastIn   DotTakeoverJudgmentInput
}

func (j *p305StaticTakeoverJudge) JudgeTakeover(_ context.Context, in DotTakeoverJudgmentInput) (DotTakeoverDecision, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.calls++
	j.lastIn = in
	return j.decision, nil
}

type p305MockExternalWriteVerifier struct {
	mu     sync.Mutex
	calls  int
	result ExternalWriteVerifyResult
	err    error
}

func (v *p305MockExternalWriteVerifier) VerifyExternalWrite(_ context.Context, _ model.PendingExternalOp) (ExternalWriteVerifyResult, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.calls++
	return v.result, v.err
}

func startP305TestEngine(t *testing.T, dataDir string, spec *p301MockDriverSpec) *Engine {
	t.Helper()
	if dataDir == "" {
		dataDir = t.TempDir()
	}
	var newClient func() acpclient.SessionRunner
	if spec != nil {
		newClient = spec.newRunner
	} else {
		defaultSpec := &p301MockDriverSpec{canFork: true, loginFingerprint: "fp-claude-acct-a"}
		newClient = defaultSpec.newRunner
	}

	cfg := model.DefaultConfig(dataDir)
	cfg.WorkspaceDir = filepath.Join(dataDir, "workspace")
	cfg.Harness = model.HarnessConfig{
		Kind:  model.HarnessClaude,
		Model: "claude-sonnet-4",
	}

	claudePol := p210PolicyAllowAutonomous(string(model.HarnessClaude), model.ModelPermissionRule{
		ModelID:         "claude-sonnet-4",
		AllowUse:        p210BoolPtr(true),
		AllowAutonomous: p210BoolPtr(true),
	})
	claudePol.LoginEnvFingerprint = "fp-claude-acct-a"

	codexPol := p210PolicyAllowAutonomous(string(model.HarnessCodex), model.ModelPermissionRule{
		ModelID:         "gpt-5.3-codex",
		AllowUse:        p210BoolPtr(true),
		AllowAutonomous: p210BoolPtr(true),
	})
	codexPol.LoginEnvFingerprint = "fp-codex-acct-b"

	geminiPol := p210PolicyAllowAutonomous(string(model.HarnessGemini), model.ModelPermissionRule{
		ModelID:         "gemini-manual-only",
		AllowUse:        p210BoolPtr(true),
		AllowAutonomous: p210BoolPtr(false),
	})
	geminiPol.LoginEnvFingerprint = "fp-gemini-acct-c"

	cfg.HarnessPolicies = map[string]model.HarnessPolicy{
		string(model.HarnessClaude): claudePol,
		string(model.HarnessCodex):  codexPol,
		string(model.HarnessGemini): geminiPol,
	}

	eng, err := NewEngine(EngineOptions{
		Config:       cfg,
		ConfigPath:   filepath.Join(dataDir, "config.json"),
		NewACPClient: newClient,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng
}

func seedP305MainAnchor(t *testing.T, eng *Engine, caller model.CallerIdentity, text string) string {
	t.Helper()
	res, execErr := eng.SendSegmentMessage(context.Background(), caller, model.SegmentMessageRequest{
		BranchRef: "main",
		Speaker:   model.SpeakerMaster,
		Text:      text,
	})
	if execErr != nil {
		t.Fatalf("seed main anchor: %v", execErr)
	}
	return res.Message.ID
}

// TestP305_Guardrails_DAGCycleDepthBudgetAndSingleStepDecision verifies Core's static
// and dynamic multi-step orchestration guardrails (P3-05 step 1, D10):
//   - Dot can intentionally choose single-step execution (ShouldSplit=false) or multi-step DAG.
//   - Core rejects self-loops, multi-hop dependency cycles, unknown deps, depth > MaxDepth,
//     dynamic sub-delegation cycles/depth violations, and step/attempt/concurrency/rework budgets.
func TestP305_Guardrails_DAGCycleDepthBudgetAndSingleStepDecision(t *testing.T) {
	ctx := context.Background()
	eng := startP305TestEngine(t, "", &p301MockDriverSpec{canFork: true, loginFingerprint: "fp-claude-acct-a"})
	master := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-cli"}
	anchorID := seedP305MainAnchor(t, eng, master, "请按约定判断是否拆分任务。")

	// 1. Self-loop cycle rejected.
	if err := eng.ValidateWorkflowPlan(WorkflowPlanRequest{
		Title: "self-loop",
		Steps: []WorkflowStepSpec{
			{StepID: "a", Title: "Step A", DependsOn: []string{"a"}},
		},
	}); err == nil || err.Code != "cycle_detected" {
		t.Fatalf("expected cycle_detected for self-loop, got %+v", err)
	}

	// 2. Multi-hop cycle (a -> b -> c -> a) rejected with cycle path.
	if err := eng.ValidateWorkflowPlan(WorkflowPlanRequest{
		Title: "3-cycle",
		Steps: []WorkflowStepSpec{
			{StepID: "a", Title: "A", DependsOn: []string{"b"}},
			{StepID: "b", Title: "B", DependsOn: []string{"c"}},
			{StepID: "c", Title: "C", DependsOn: []string{"a"}},
		},
	}); err == nil || err.Code != "cycle_detected" || !strings.Contains(err.Message, "->") {
		t.Fatalf("expected cycle_detected with cycle trace, got %+v", err)
	}

	// 3. Unknown dependency rejected.
	if err := eng.ValidateWorkflowPlan(WorkflowPlanRequest{
		Title: "unknown-dep",
		Steps: []WorkflowStepSpec{
			{StepID: "a", Title: "A", DependsOn: []string{"ghost"}},
		},
	}); err == nil || err.Code != "unknown_dependency" {
		t.Fatalf("expected unknown_dependency, got %+v", err)
	}

	// 4. Static delegation depth violation rejected.
	if err := eng.ValidateWorkflowPlan(WorkflowPlanRequest{
		Title:    "too-deep",
		MaxDepth: 2,
		Steps: []WorkflowStepSpec{
			{StepID: "deep", Title: "Deep Step", Depth: 3},
		},
	}); err == nil || err.Code != "delegation_depth_exceeded" {
		t.Fatalf("expected delegation_depth_exceeded, got %+v", err)
	}

	// 5. MaxSteps & MaxTotalAttempts budget enforcement.
	if err := eng.ValidateWorkflowPlan(WorkflowPlanRequest{
		Title:  "over-step-budget",
		Budget: WorkflowBudget{MaxSteps: 1, MaxTotalAttempts: 4, MaxConcurrentBranches: 2, MaxReworkRounds: 2},
		Steps: []WorkflowStepSpec{
			{StepID: "s1", Title: "S1"},
			{StepID: "s2", Title: "S2"},
		},
	}); err == nil || err.Code != "budget_exceeded" {
		t.Fatalf("expected budget_exceeded on MaxSteps, got %+v", err)
	}

	// 6. Single-step decision (D10: Dot chooses NOT to split small work).
	singlePlan, execErr := eng.CreateWorkflowPlan(ctx, master, WorkflowPlanRequest{
		Title:               "Small typo fix",
		AnchorMasterMsgID:   anchorID,
		ShouldSplit:         false,
		SplitDecisionReason: "Scope is a single-line config typo; per D10 keep as one step without splitting",
		Steps: []WorkflowStepSpec{
			{StepID: "single", Title: "Fix typo", WorkspaceDir: t.TempDir()},
		},
	})
	if execErr != nil {
		t.Fatalf("CreateWorkflowPlan single: %v", execErr)
	}
	if singlePlan.ShouldSplit || len(singlePlan.Steps) != 1 {
		t.Fatalf("expected unsplit single-step plan, got split=%v steps=%d", singlePlan.ShouldSplit, len(singlePlan.Steps))
	}

	// 7. Dynamic child-delegation guardrails (depth + cycle + concurrency + rework budget).
	wsDir := t.TempDir()
	wf, execErr := eng.CreateWorkflowPlan(ctx, master, WorkflowPlanRequest{
		Title:             "Guarded DAG",
		AnchorMasterMsgID: anchorID,
		ShouldSplit:       true,
		MaxDepth:          2,
		Budget: WorkflowBudget{
			MaxSteps:              4,
			MaxTotalAttempts:      3,
			MaxConcurrentBranches: 1,
			MaxReworkRounds:       1,
		},
		Steps: []WorkflowStepSpec{
			{StepID: "b1", Title: "Branch 1", WorkspaceDir: wsDir, Depth: 1, Harness: model.HarnessClaude, Model: "claude-sonnet-4"},
			{StepID: "b2", Title: "Branch 2", WorkspaceDir: wsDir, Depth: 1, Harness: model.HarnessClaude, Model: "claude-sonnet-4"},
			{StepID: "b3", Title: "Join Step", WorkspaceDir: wsDir, DependsOn: []string{"b1", "b2"}, Depth: 2, Harness: model.HarnessClaude, Model: "claude-sonnet-4"},
		},
	})
	if execErr != nil {
		t.Fatalf("CreateWorkflowPlan DAG: %v", execErr)
	}

	// b3 cannot dispatch before b1 and b2 finish.
	if _, dErr := eng.DispatchWorkflowStep(ctx, master, DispatchWorkflowStepRequest{WorkflowID: wf.WorkflowID, StepID: "b3"}); dErr == nil || dErr.Code != "dependencies_unmet" {
		t.Fatalf("expected dependencies_unmet for b3, got %+v", dErr)
	}

	// Dynamic sub-delegation depth=3 > MaxDepth=2 rejected.
	if cErr := eng.ValidateChildDelegation(wf.WorkflowID, "b3", "b4", 3); cErr == nil || cErr.Code != "delegation_depth_exceeded" {
		t.Fatalf("expected dynamic delegation_depth_exceeded, got %+v", cErr)
	}
	// Dynamic sub-delegation creating cycle b1 -> b3 (when b3 already depends on b1) rejected!
	if cErr := eng.ValidateChildDelegation(wf.WorkflowID, "b1", "b3", 2); cErr == nil || cErr.Code != "cycle_detected" {
		t.Fatalf("expected dynamic cycle_detected for b1 -> b3, got %+v", cErr)
	}

	// Dispatch b1 (occupies the 1 concurrent branch slot).
	if _, dErr := eng.DispatchWorkflowStep(ctx, master, DispatchWorkflowStepRequest{WorkflowID: wf.WorkflowID, StepID: "b1"}); dErr != nil {
		t.Fatalf("dispatch b1: %v", dErr)
	}
	// Dispatch b2 hits MaxConcurrentBranches=1.
	if _, dErr := eng.DispatchWorkflowStep(ctx, master, DispatchWorkflowStepRequest{WorkflowID: wf.WorkflowID, StepID: "b2"}); dErr == nil || dErr.Code != "concurrency_budget_exceeded" {
		t.Fatalf("expected concurrency_budget_exceeded for b2, got %+v", dErr)
	}

	// Rework round 1 allowed (AttemptsUsed becomes 2, ReworkCount becomes 1).
	if _, rwErr := eng.StartWorkflowStepRework(ctx, master, StartStepReworkRequest{
		WorkflowID:         wf.WorkflowID,
		StepID:             "b1",
		ReworkInstructions: "fix edge case",
	}); rwErr != nil {
		t.Fatalf("rework #1 failed: %v", rwErr)
	}
	// Rework round 2 exceeds MaxReworkRounds=1.
	if _, rwErr := eng.StartWorkflowStepRework(ctx, master, StartStepReworkRequest{
		WorkflowID:         wf.WorkflowID,
		StepID:             "b1",
		ReworkInstructions: "another rework",
	}); rwErr == nil || rwErr.Code != "budget_exceeded" {
		t.Fatalf("expected budget_exceeded on MaxReworkRounds=1, got %+v", rwErr)
	}
}

// TestP305_IndependentReviewBindingReworkInvalidationAndBoundedMainlineMerge verifies D148 & D145:
//   - Independent review runs in its own read-only fork segment (not worker's segment, no task.complete/config write).
//   - Submitting a new artifact version (rework) or updating acceptance criteria AUTOMATICALLY
//     invalidates prior approvals so ONLY the current artifact version can pass acceptance.
//   - Stale verdicts returning after a newer artifact version was submitted are marked stale.
//   - Mainline merges ONLY the concise sealed handoff + residual risks + source segment ref,
//     NEVER dumping raw intermediate worker chatter into main!
func TestP305_IndependentReviewBindingReworkInvalidationAndBoundedMainlineMerge(t *testing.T) {
	ctx := context.Background()
	repoDir, _ := initP304TempGitRepo(t, map[string]string{
		"settings.go": "package settings\n\nconst DefaultModel = \"old\"\n",
	})

	spec := &p301MockDriverSpec{
		canFork:          true,
		loginFingerprint: "fp-claude-acct-a",
		onPrompt: func(_ context.Context, _ acpclient.StartOptions, _ string, text string) (string, []model.TurnEvent, error) {
			if strings.Contains(text, "worker_verbose_step") {
				return "RAW_INTERMEDIATE_WORKER_DUMP_DO_NOT_MERGE_TO_MAIN: tried 12 debug prints and raw stack traces", nil, nil
			}
			return "verified and ready", nil, nil
		},
	}
	eng := startP305TestEngine(t, "", spec)
	master := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-cli"}
	anchorID := seedP305MainAnchor(t, eng, master, "修复模型选择并做独立审查，先别提交。")

	wf, execErr := eng.CreateWorkflowPlan(ctx, master, WorkflowPlanRequest{
		Title:             "Model selector fix with independent review",
		AnchorMasterMsgID: anchorID,
		WorkspaceDir:      repoDir,
		Constraints:       []string{"do_not_commit", "show_diff_before_publish"},
		PublishAuthorized: false,
		Steps: []WorkflowStepSpec{
			{
				StepID:                   "ui-selector",
				Title:                    "Fix model selector",
				Goal:                     "Fix settings model selector without committing",
				WorkspaceDir:             repoDir,
				Harness:                  model.HarnessClaude,
				Model:                    "claude-sonnet-4",
				AcceptanceCriteria:       []string{"dropdown preserves actual model id", "unit tests pass"},
				RequireIndependentReview: true,
				ReviewerHarness:          model.HarnessCodex,
				ReviewerModel:            "gpt-5.3-codex",
			},
		},
	})
	if execErr != nil {
		t.Fatalf("CreateWorkflowPlan: %v", execErr)
	}

	disp, dErr := eng.DispatchWorkflowStep(ctx, master, DispatchWorkflowStepRequest{
		WorkflowID:          wf.WorkflowID,
		StepID:              "ui-selector",
		UseIsolatedWorkCopy: true,
	})
	if dErr != nil {
		t.Fatalf("DispatchWorkflowStep: %v", dErr)
	}
	origTaskID := disp.Step.TaskID
	workerSegV1 := disp.Step.ActiveSegmentID

	// Produce verbose raw worker chatter in worker segment's Markdown doc (must NEVER leak to main!).
	if _, turnErr := eng.ExecuteSegmentTurn(ctx, workerSegV1, "worker_verbose_step: investigate selector"); turnErr != nil {
		t.Fatalf("worker turn v1: %v", turnErr)
	}

	// Write managed change v1 into isolated worktree.
	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    disp.WorkCopy.Lease.LeaseID,
		SegmentID:  workerSegV1,
		AttemptID:  disp.Step.ActiveAttemptID,
		TargetPath: "settings.go",
		Content:    []byte("package settings\n\nconst DefaultModel = \"claude-sonnet-4-v1\"\n"),
	}); wErr != nil {
		t.Fatalf("WriteManagedFile v1: %v", wErr)
	}

	artV1, aErr := eng.SubmitWorkflowStepArtifact(ctx, master, SubmitStepArtifactRequest{
		WorkflowID:  wf.WorkflowID,
		StepID:      "ui-selector",
		Summary:     "Initial selector fix v1",
		TestsPassed: true,
		TestEvidence: []model.WorkCopyTestEvidence{
			{Command: "go test ./...", Passed: true, Summary: "ok v1"},
		},
		ResidualRisks: []string{"edge case with empty provider list not yet covered"},
	})
	if aErr != nil {
		t.Fatalf("SubmitWorkflowStepArtifact v1: %v", aErr)
	}
	if artV1.Version != 1 {
		t.Fatalf("expected artifact v1, got v%d", artV1.Version)
	}

	// Launch independent review #1 on v1.
	revStart1, rErr := eng.StartIndependentStepReview(ctx, master, StartIndependentReviewRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "ui-selector",
	})
	if rErr != nil {
		t.Fatalf("StartIndependentStepReview v1: %v", rErr)
	}
	if revStart1.Segment.SegmentID == workerSegV1 {
		t.Fatalf("independent review MUST fork a separate segment, not reuse worker segment %s", workerSegV1)
	}
	if slices.Contains(revStart1.VisibleDorothyActions, model.ActionTaskComplete) ||
		slices.Contains(revStart1.VisibleDorothyActions, model.ActionConfigSet) ||
		slices.Contains(revStart1.VisibleDorothyActions, model.ActionSegmentFork) {
		t.Fatalf("independent review scope must be read-only, got actions: %v", revStart1.VisibleDorothyActions)
	}
	if strings.Contains(revStart1.ReviewBrief, "RAW_INTERMEDIATE_WORKER_DUMP_DO_NOT_MERGE_TO_MAIN") {
		t.Fatalf("independent review brief must not receive raw intermediate worker dump")
	}

	// Reviewer cannot self-accept the step!
	revCaller := model.CallerIdentity{
		Kind:      model.CallerSegmentAttempt,
		SegmentID: revStart1.Segment.SegmentID,
		AttemptID: revStart1.Review.ReviewAttemptID,
		Scope:     revStart1.Segment.Scope,
	}
	if _, selfAccErr := eng.AcceptAndMergeWorkflowStep(ctx, revCaller, AcceptStepRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "ui-selector",
	}); selfAccErr == nil || selfAccErr.Code != "task_self_accept_forbidden" {
		t.Fatalf("expected task_self_accept_forbidden for review segment, got %+v", selfAccErr)
	}

	// Approve v1 first (to prove rework/new artifact version AUTOMATICALLY invalidates a prior approval!).
	revV1Approved, vErr := eng.SubmitIndependentReviewVerdict(ctx, master, SubmitReviewVerdictRequest{
		WorkflowID:     wf.WorkflowID,
		StepID:         "ui-selector",
		ReviewID:       revStart1.Review.ReviewID,
		Verdict:        ReviewVerdictApproved,
		Summary:        "v1 looks good on initial criteria",
		ChecksVerified: []string{"unit tests v1"},
	})
	if vErr != nil {
		t.Fatalf("SubmitIndependentReviewVerdict v1: %v", vErr)
	}
	if revV1Approved.Verdict != ReviewVerdictApproved || revV1Approved.Invalidated {
		t.Fatalf("expected fresh approval on v1, got %+v", revV1Approved)
	}

	// Also start an in-flight review on v1 that will finish AFTER v2 lands (stale verdict test).
	staleRevStart, sErr := eng.StartIndependentStepReview(ctx, master, StartIndependentReviewRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "ui-selector",
	})
	if sErr != nil {
		t.Fatalf("StartIndependentStepReview stale probe: %v", sErr)
	}

	// Master adds a new requirement (D148) -> bumps acceptance version & invalidates revV1Approved!
	updatedStep, upErr := eng.UpdateWorkflowStepAcceptanceCriteria(master, UpdateStepAcceptanceRequest{
		WorkflowID:         wf.WorkflowID,
		StepID:             "ui-selector",
		AcceptanceCriteria: []string{"dropdown preserves actual model id", "unit tests pass", "handles empty provider list safely"},
		Reason:             "master added empty-provider check on Kanban",
	})
	if upErr != nil {
		t.Fatalf("UpdateWorkflowStepAcceptanceCriteria: %v", upErr)
	}
	if updatedStep.AcceptanceVersion != 2 {
		t.Fatalf("expected AcceptanceVersion=2, got %d", updatedStep.AcceptanceVersion)
	}

	// Attempting to accept using the old v1 approval MUST FAIL!
	if _, accErr := eng.AcceptAndMergeWorkflowStep(ctx, master, AcceptStepRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "ui-selector",
		ReviewID:   revV1Approved.ReviewID,
	}); accErr == nil || accErr.Code != "stale_review_approval" {
		t.Fatalf("expected stale_review_approval after acceptance update, got %+v", accErr)
	}

	// Start rework on the SAME ManagedTask card -> produces v2.
	rwDisp, rwErr := eng.StartWorkflowStepRework(ctx, master, StartStepReworkRequest{
		WorkflowID:         wf.WorkflowID,
		StepID:             "ui-selector",
		ReworkInstructions: "handle empty provider list safely",
	})
	if rwErr != nil {
		t.Fatalf("StartWorkflowStepRework: %v", rwErr)
	}
	if rwDisp.Step.TaskID != origTaskID {
		t.Fatalf("rework MUST preserve single ManagedTask ID %q, got %q", origTaskID, rwDisp.Step.TaskID)
	}
	if _, turnErr := eng.ExecuteSegmentTurn(ctx, rwDisp.Step.ActiveSegmentID, "worker_verbose_step: rework empty provider"); turnErr != nil {
		t.Fatalf("worker rework turn: %v", turnErr)
	}
	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    rwDisp.Step.WorkCopyLeaseID,
		SegmentID:  rwDisp.Step.ActiveSegmentID,
		AttemptID:  rwDisp.Step.ActiveAttemptID,
		TargetPath: "settings.go",
		Content:    []byte("package settings\n\nconst DefaultModel = \"claude-sonnet-4-v2\"\nconst HandleEmptyProvider = true\n"),
	}); wErr != nil {
		t.Fatalf("WriteManagedFile v2: %v", wErr)
	}
	artV2, aErr2 := eng.SubmitWorkflowStepArtifact(ctx, master, SubmitStepArtifactRequest{
		WorkflowID:  wf.WorkflowID,
		StepID:      "ui-selector",
		Summary:     "Reworked selector fix v2 with empty provider guard",
		TestsPassed: true,
		TestEvidence: []model.WorkCopyTestEvidence{
			{Command: "go test ./...", Passed: true, Summary: "ok v2"},
		},
		ResidualRisks: []string{"real desktop WebView rendering pending real-device check"},
	})
	if aErr2 != nil {
		t.Fatalf("SubmitWorkflowStepArtifact v2: %v", aErr2)
	}
	if artV2.Version != 2 || artV2.ContentDigest == artV1.ContentDigest {
		t.Fatalf("expected distinct artifact v2 digest, got v%d", artV2.Version)
	}

	// The stale review that began on v1 finishes now -> Core marks it STALE!
	staleVerdict, svErr := eng.SubmitIndependentReviewVerdict(ctx, master, SubmitReviewVerdictRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "ui-selector",
		ReviewID:   staleRevStart.Review.ReviewID,
		Verdict:    ReviewVerdictApproved,
		Summary:    "late v1 approval",
	})
	if svErr != nil {
		t.Fatalf("SubmitIndependentReviewVerdict stale: %v", svErr)
	}
	if staleVerdict.Verdict != ReviewVerdictStale || !staleVerdict.Invalidated {
		t.Fatalf("expected stale verdict to be invalidated, got %+v", staleVerdict)
	}

	// Attempting to accept v1 or using stale verdict MUST FAIL!
	if _, accErr := eng.AcceptAndMergeWorkflowStep(ctx, master, AcceptStepRequest{
		WorkflowID:              wf.WorkflowID,
		StepID:                  "ui-selector",
		ExpectedArtifactVersion: 1,
	}); accErr == nil || accErr.Code != "artifact_version_mismatch" {
		t.Fatalf("expected artifact_version_mismatch for v1, got %+v", accErr)
	}
	if _, accErr := eng.AcceptAndMergeWorkflowStep(ctx, master, AcceptStepRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "ui-selector",
		ReviewID:   staleVerdict.ReviewID,
	}); accErr == nil || accErr.Code != "stale_review_approval" {
		t.Fatalf("expected stale_review_approval for late v1 review, got %+v", accErr)
	}

	// Independent review #2 bound to current artifact v2 approves v2!
	revStart2, rErr2 := eng.StartIndependentStepReview(ctx, master, StartIndependentReviewRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "ui-selector",
	})
	if rErr2 != nil {
		t.Fatalf("StartIndependentStepReview v2: %v", rErr2)
	}
	revV2Approved, vErr2 := eng.SubmitIndependentReviewVerdict(ctx, master, SubmitReviewVerdictRequest{
		WorkflowID:     wf.WorkflowID,
		StepID:         "ui-selector",
		ReviewID:       revStart2.Review.ReviewID,
		Verdict:        ReviewVerdictApproved,
		Summary:        "v2 satisfies empty provider guard and all unit checks",
		ChecksVerified: []string{"go test ./...", "diff inspection v2"},
		ResidualRisks:  []string{"real ACP login path 待实测"},
	})
	if vErr2 != nil {
		t.Fatalf("SubmitIndependentReviewVerdict v2: %v", vErr2)
	}
	if revV2Approved.Verdict != ReviewVerdictApproved || revV2Approved.Invalidated {
		t.Fatalf("expected valid v2 approval, got %+v", revV2Approved)
	}

	// Now acceptance passes ONLY on v2, remains unpublished (PublishAuthorized=false per D148),
	// and merges ONLY bounded summary + residual risks + source segment ref into main!
	accRes, accErr := eng.AcceptAndMergeWorkflowStep(ctx, master, AcceptStepRequest{
		WorkflowID:              wf.WorkflowID,
		StepID:                  "ui-selector",
		ExpectedArtifactVersion: 2,
		ReviewID:                revV2Approved.ReviewID,
		AuthorizePublish:        false,
	})
	if accErr != nil {
		t.Fatalf("AcceptAndMergeWorkflowStep v2: %v", accErr)
	}
	if accRes.PublishAuthorized {
		t.Fatalf("expected PublishAuthorized=false when master forbade commit/publish")
	}
	if accRes.AcceptedArtifact.Version != 2 || accRes.WorkflowStatus != WorkflowStatusCompleted {
		t.Fatalf("unexpected accept result: v%d status=%s", accRes.AcceptedArtifact.Version, accRes.WorkflowStatus)
	}

	// Verify main segment Markdown contains bounded summary + residual risks + source segment ref,
	// and NEVER contains the raw intermediate worker output!
	mainNode, _, err := eng.store.ResolveSegmentOrRef("main")
	if err != nil {
		t.Fatalf("resolve main: %v", err)
	}
	_, mainMsgs, _, err := eng.segDocs.ReadSegmentDoc(mainNode.SegmentID)
	if err != nil {
		t.Fatalf("read main segment doc: %v", err)
	}
	var mainJoined strings.Builder
	for _, m := range mainMsgs {
		mainJoined.WriteString(m.Text)
		mainJoined.WriteByte('\n')
	}
	mainText := mainJoined.String()
	if strings.Contains(mainText, "RAW_INTERMEDIATE_WORKER_DUMP_DO_NOT_MERGE_TO_MAIN") {
		t.Fatalf("mainline leaked raw intermediate worker chatter! main=%s", mainText)
	}
	for _, want := range []string{
		"Residual Risks:",
		"real ACP login path 待实测",
		"Source Segment Ref: " + rwDisp.Step.ActiveSegmentID,
		"Artifact: v2",
		"pending_master_authorization",
	} {
		if !strings.Contains(mainText, want) {
			t.Fatalf("mainline handoff merge missing %q:\n%s", want, mainText)
		}
	}
}

// TestP305_V305_ParallelBranchesReviewRejectionAndCrossHarnessTakeoverE2E executes the
// flagship V3-05 scenario end-to-end:
//   - Two independent parallel branches run concurrently in isolated git worktrees (master's
//     uncommitted WIP draft stays byte-for-byte intact).
//   - Branch A completes on v1 and passes independent review -> accepted & merged.
//   - Branch B hits review rejection on v1 -> reworks on SAME task card -> hits mid-flight
//     harness disconnect (quota_exhausted) -> old segment sealed via core-checkpoint (0 calls
//     to failed model) -> write scene verified -> Dot selects authorized P2-08 combo
//     (codex/gpt-5.3-codex, rejecting manual-only gemini) -> cross-harness takeover WITHOUT
//     changing main's model -> submits v2 -> passes independent review -> ONLY v2 accepted!
//   - Proves Branch A is NEVER re-run (ExecutionCount==1), Branch B has ONE task card tracing
//     all 3 attempts, survives Core restart, and reports D158 real-ACP 待实测 boundary!
func TestP305_V305_ParallelBranchesReviewRejectionAndCrossHarnessTakeoverE2E(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	repoDir, _ := initP304TempGitRepo(t, map[string]string{
		"ui/selector.go":   "package ui\n\nconst SelectorFix = false\n",
		"config/loader.go": "package config\n\nconst SaveBugFixed = false\n",
	})

	// Master keeps an uncommitted WIP file in the main repo throughout the entire workflow.
	masterDraftPath := filepath.Join(repoDir, "master_wip.txt")
	masterDraftContent := "MASTER UNCOMMITTED DRAFT — MUST REMAIN INTACT\n"
	if err := os.WriteFile(masterDraftPath, []byte(masterDraftContent), 0o644); err != nil {
		t.Fatalf("write master draft: %v", err)
	}
	_, masterHashBefore, _, _ := hashFile(masterDraftPath)

	var claudeFailedCalls atomic.Int32
	var codexCalls atomic.Int32
	var rejectClaudeB2 atomic.Bool

	spec := &p301MockDriverSpec{
		canFork:          true,
		loginFingerprint: "fp-claude-acct-a",
		onPrompt: func(_ context.Context, opts acpclient.StartOptions, _ string, text string) (string, []model.TurnEvent, error) {
			if opts.Config.Kind == model.HarnessCodex {
				codexCalls.Add(1)
				return "codex takeover completed config fix with regression test", nil, nil
			}
			if rejectClaudeB2.Load() && strings.Contains(text, "should_not_call_sealed_claude") {
				claudeFailedCalls.Add(1)
				return "", nil, fmt.Errorf("quota_exhausted")
			}
			return "mock-acp reply: " + text, nil, nil
		},
	}

	eng := startP305TestEngine(t, dataDir, spec)
	judge := &p305StaticTakeoverJudge{
		decision: DotTakeoverDecision{
			Proceed: true,
			Harness: model.HarnessCodex,
			Model:   "gpt-5.3-codex",
			Reason:  "claude-sonnet-4 quota exhausted; codex/gpt-5.3-codex is authorized for autonomous takeover",
		},
	}
	eng.SetDotTakeoverJudge(judge)

	master := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-cli"}
	anchorID := seedP305MainAnchor(t, eng, master, "帮我把设置页的模型选择修好，顺便查查保存失败的原因。做完给我看差异，先别提交。")

	mainHBefore, mainMBefore := eng.inspectMainHarnessModel()

	wf, execErr := eng.CreateWorkflowPlan(ctx, master, WorkflowPlanRequest{
		WorkflowID:          "wf-v305-main",
		Title:               "Fix selector + investigate config save failure",
		CreateParentTask:    true,
		AnchorMasterMsgID:   anchorID,
		ShouldSplit:         true,
		SplitDecisionReason: "Two independent domains (UI selector vs config persistence) can run in parallel",
		AppliedAgreements:   []string{"prefer codex/gpt-5.3-codex when claude quota exhausted"},
		WorkspaceDir:        repoDir,
		Constraints:         []string{"do_not_commit", "show_diff_before_publish"},
		PublishAuthorized:   false,
		MaxDepth:            3,
		Budget: WorkflowBudget{
			MaxSteps:              4,
			MaxTotalAttempts:      8,
			MaxConcurrentBranches: 2,
			MaxReworkRounds:       3,
		},
		Steps: []WorkflowStepSpec{
			{
				StepID:                   "branch-a-ui",
				Title:                    "Fix settings model selector",
				Goal:                     "Fix model selector UI dropdown",
				WorkspaceDir:             repoDir,
				WritableTargets:          []string{"ui/selector.go"},
				Harness:                  model.HarnessClaude,
				Model:                    "claude-sonnet-4",
				AcceptanceCriteria:       []string{"ui/selector.go fixed", "tests pass"},
				RequireIndependentReview: true,
				ReviewerHarness:          model.HarnessCodex,
				ReviewerModel:            "gpt-5.3-codex",
			},
			{
				StepID:                   "branch-b-config",
				Title:                    "Fix config save failure",
				Goal:                     "Investigate and fix config persistence failure",
				WorkspaceDir:             repoDir,
				WritableTargets:          []string{"config/loader.go"},
				Harness:                  model.HarnessClaude,
				Model:                    "claude-sonnet-4",
				AcceptanceCriteria:       []string{"config/loader.go saves atomically", "regression test added"},
				RequireIndependentReview: true,
				ReviewerHarness:          model.HarnessCodex,
				ReviewerModel:            "gpt-5.3-codex",
			},
		},
	})
	if execErr != nil {
		t.Fatalf("CreateWorkflowPlan: %v", execErr)
	}

	// Dispatch BOTH independent branches concurrently!
	var dispA, dispB WorkflowStepDispatchResult
	var errA, errB *ActionExecError
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		dispA, errA = eng.DispatchWorkflowStep(ctx, master, DispatchWorkflowStepRequest{
			WorkflowID:          wf.WorkflowID,
			StepID:              "branch-a-ui",
			UseIsolatedWorkCopy: true,
		})
	}()
	go func() {
		defer wg.Done()
		dispB, errB = eng.DispatchWorkflowStep(ctx, master, DispatchWorkflowStepRequest{
			WorkflowID:          wf.WorkflowID,
			StepID:              "branch-b-config",
			UseIsolatedWorkCopy: true,
		})
	}()
	wg.Wait()
	if errA != nil {
		t.Fatalf("dispatch branch A: %v", errA)
	}
	if errB != nil {
		t.Fatalf("dispatch branch B: %v", errB)
	}
	taskA := dispA.Step.TaskID
	taskB := dispB.Step.TaskID
	if taskA == "" || taskB == "" || taskA == taskB {
		t.Fatalf("expected distinct task cards for parallel branches, got A=%q B=%q", taskA, taskB)
	}
	if dispA.WorkCopy.Lease.WorkCopyPath == dispB.WorkCopy.Lease.WorkCopyPath {
		t.Fatalf("parallel branches must use separate isolated worktrees")
	}

	// --- Branch A finishes cleanly on v1, passes independent review, accepts & merges ---
	if _, err := eng.ExecuteSegmentTurn(ctx, dispA.Step.ActiveSegmentID, "implement branch A UI selector fix"); err != nil {
		t.Fatalf("branch A turn: %v", err)
	}
	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    dispA.WorkCopy.Lease.LeaseID,
		SegmentID:  dispA.Step.ActiveSegmentID,
		AttemptID:  dispA.Step.ActiveAttemptID,
		TargetPath: "ui/selector.go",
		Content:    []byte("package ui\n\nconst SelectorFix = true\n"),
	}); wErr != nil {
		t.Fatalf("write branch A: %v", wErr)
	}
	if _, aErr := eng.SubmitWorkflowStepArtifact(ctx, master, SubmitStepArtifactRequest{
		WorkflowID:  wf.WorkflowID,
		StepID:      "branch-a-ui",
		Summary:     "Selector dropdown fixed cleanly",
		TestsPassed: true,
		TestEvidence: []model.WorkCopyTestEvidence{
			{Command: "go test ./ui/...", Passed: true, Summary: "PASS"},
		},
	}); aErr != nil {
		t.Fatalf("submit branch A artifact: %v", aErr)
	}
	revA, rErr := eng.StartIndependentStepReview(ctx, master, StartIndependentReviewRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "branch-a-ui",
	})
	if rErr != nil {
		t.Fatalf("start review A: %v", rErr)
	}
	if _, vErr := eng.SubmitIndependentReviewVerdict(ctx, master, SubmitReviewVerdictRequest{
		WorkflowID:     wf.WorkflowID,
		StepID:         "branch-a-ui",
		ReviewID:       revA.Review.ReviewID,
		Verdict:        ReviewVerdictApproved,
		Summary:        "Branch A verified cleanly",
		ChecksVerified: []string{"ui selector test"},
	}); vErr != nil {
		t.Fatalf("verdict A: %v", vErr)
	}
	if _, accErr := eng.AcceptAndMergeWorkflowStep(ctx, master, AcceptStepRequest{
		WorkflowID:              wf.WorkflowID,
		StepID:                  "branch-a-ui",
		ExpectedArtifactVersion: 1,
		ReviewID:                revA.Review.ReviewID,
	}); accErr != nil {
		t.Fatalf("accept branch A: %v", accErr)
	}

	// Verify completed Branch A CANNOT be re-run!
	if _, rerunErr := eng.DispatchWorkflowStep(ctx, master, DispatchWorkflowStepRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "branch-a-ui",
	}); rerunErr == nil || rerunErr.Code != "step_already_completed" {
		t.Fatalf("completed branch A must NOT be re-run, got %+v", rerunErr)
	}

	// --- Branch B: v1 -> Review Rejection -> Rework (Attempt #2) -> Disconnect -> Verify -> Takeover (Attempt #3) -> v2 Approved ---
	if _, err := eng.ExecuteSegmentTurn(ctx, dispB.Step.ActiveSegmentID, "implement branch B config fix v1"); err != nil {
		t.Fatalf("branch B turn 1: %v", err)
	}
	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    dispB.WorkCopy.Lease.LeaseID,
		SegmentID:  dispB.Step.ActiveSegmentID,
		AttemptID:  dispB.Step.ActiveAttemptID,
		TargetPath: "config/loader.go",
		Content:    []byte("package config\n\nconst SaveBugFixed = true // missing atomic rename\n"),
	}); wErr != nil {
		t.Fatalf("write branch B v1: %v", wErr)
	}
	if _, aErr := eng.SubmitWorkflowStepArtifact(ctx, master, SubmitStepArtifactRequest{
		WorkflowID:  wf.WorkflowID,
		StepID:      "branch-b-config",
		Summary:     "Initial config save patch v1",
		TestsPassed: true,
	}); aErr != nil {
		t.Fatalf("submit branch B v1: %v", aErr)
	}

	// Independent review REJECTS Branch B v1!
	revB1, rErr := eng.StartIndependentStepReview(ctx, master, StartIndependentReviewRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "branch-b-config",
	})
	if rErr != nil {
		t.Fatalf("start review B1: %v", rErr)
	}
	verdictB1, vErr := eng.SubmitIndependentReviewVerdict(ctx, master, SubmitReviewVerdictRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "branch-b-config",
		ReviewID:   revB1.Review.ReviewID,
		Verdict:    ReviewVerdictChangesRequested,
		Summary:    "Save is not atomic on crash; add temp-file rename and regression test",
		Findings:   []string{"missing atomic temp-file rename", "missing regression test"},
	})
	if vErr != nil {
		t.Fatalf("submit review rejection B1: %v", vErr)
	}
	if verdictB1.Verdict != ReviewVerdictChangesRequested {
		t.Fatalf("expected changes_requested, got %s", verdictB1.Verdict)
	}
	// Attempting to accept rejected v1 MUST fail!
	if _, accErr := eng.AcceptAndMergeWorkflowStep(ctx, master, AcceptStepRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "branch-b-config",
		ReviewID:   verdictB1.ReviewID,
	}); accErr == nil || accErr.Code != "review_not_approved" {
		t.Fatalf("expected review_not_approved on rejected v1, got %+v", accErr)
	}

	// Start Rework on Branch B -> Attempt #2 on the EXACT SAME TaskID!
	reworkB, rwErr := eng.StartWorkflowStepRework(ctx, master, StartStepReworkRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "branch-b-config",
		ReviewID:   verdictB1.ReviewID,
	})
	if rwErr != nil {
		t.Fatalf("StartWorkflowStepRework B: %v", rwErr)
	}
	if reworkB.Step.TaskID != taskB {
		t.Fatalf("rework must keep single task card %q, got %q", taskB, reworkB.Step.TaskID)
	}

	// Simulate mid-flight harness disconnect (quota_exhausted + lost workcopy process) on Attempt #2!
	rejectClaudeB2.Store(true)
	discRes, discErr := eng.HandleWorkflowStepDisconnect(ctx, master, StepDisconnectRequest{
		WorkflowID:       wf.WorkflowID,
		StepID:           "branch-b-config",
		ErrorText:        "harness claude disconnected mid-flight: insufficient_quota",
		MarkWorkCopyLost: true,
		SimulatedFault:   true,
	})
	if discErr != nil {
		t.Fatalf("HandleWorkflowStepDisconnect: %v", discErr)
	}
	if discRes.HandoffSource != "core-checkpoint" || !discRes.NeedsVerification {
		t.Fatalf("expected core-checkpoint seal and NeedsVerification=true, got %+v", discRes)
	}
	if claudeFailedCalls.Load() != 0 {
		t.Fatalf("core-checkpoint must NEVER invoke disconnected/exhausted claude model, got %d calls", claudeFailedCalls.Load())
	}

	// Premature takeover BEFORE verifying write scene MUST be blocked!
	prematureTO, pErr := eng.TakeoverWorkflowStepCrossHarness(ctx, master, StepCrossHarnessTakeoverRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "branch-b-config",
		Takeover: model.TaskTakeoverRequest{
			CandidateCombos: []model.HarnessModelCombo{
				{Harness: model.HarnessGemini, Model: "gemini-manual-only"},
				{Harness: model.HarnessCodex, Model: "gpt-5.3-codex"},
			},
			Reason: "premature takeover test",
		},
	})
	if pErr != nil {
		t.Fatalf("premature takeover unexpected error: %v", pErr)
	}
	if prematureTO.Takeover.TakenOver || !prematureTO.Takeover.Blocked {
		t.Fatalf("expected takeover to be blocked until write scene verified, got %+v", prematureTO.Takeover)
	}

	// Verify actual write scene first!
	verifyRes, verErr := eng.VerifyWorkflowStepWriteScene(ctx, master, StepWriteSceneVerifyRequest{
		WorkflowID:          wf.WorkflowID,
		StepID:              "branch-b-config",
		VerifyWorkCopy:      true,
		ProcessAliveChecker: func(int) bool { return false },
		WorkCopyResolution:  "verified no stray local writes after claude disconnect",
	})
	if verErr != nil {
		t.Fatalf("VerifyWorkflowStepWriteScene: %v", verErr)
	}
	if !verifyRes.Verified || verifyRes.StillBlocked {
		t.Fatalf("expected write scene verified, got %+v", verifyRes)
	}

	// Dot cross-harness takeover onto codex/gpt-5.3-codex (Attempt #3 on SAME TaskID!).
	// Include claude/claude-sonnet-4 (already failed -> anti-pingpong) and gemini/gemini-manual-only
	// (manual-only -> rejected by P2-08 hard policy) alongside codex/gpt-5.3-codex!
	spec.setLoginFingerprint("fp-codex-acct-b")
	toRes, toErr := eng.TakeoverWorkflowStepCrossHarness(ctx, master, StepCrossHarnessTakeoverRequest{
		WorkflowID:           wf.WorkflowID,
		StepID:               "branch-b-config",
		PrepareFreshWorkCopy: true,
		Takeover: model.TaskTakeoverRequest{
			CandidateCombos: []model.HarnessModelCombo{
				{Harness: model.HarnessClaude, Model: "claude-sonnet-4"},
				{Harness: model.HarnessGemini, Model: "gemini-manual-only"},
				{Harness: model.HarnessCodex, Model: "gpt-5.3-codex"},
			},
			LoginEnvFingerprint: "fp-codex-acct-b",
			Reason:              "claude quota exhausted; hand off to authorized codex/gpt-5.3-codex",
		},
	})
	if toErr != nil {
		t.Fatalf("TakeoverWorkflowStepCrossHarness: %v", toErr)
	}
	if !toRes.Takeover.TakenOver {
		t.Fatalf("expected takeover to succeed, got %+v", toRes.Takeover)
	}
	if !toRes.MainModelUnchanged || toRes.MainHarnessAfter != mainHBefore || toRes.MainModelAfter != mainMBefore {
		t.Fatalf("main model must NOT change on cross-harness takeover! before=%s/%s after=%s/%s",
			mainHBefore, mainMBefore, toRes.MainHarnessAfter, toRes.MainModelAfter)
	}
	if toRes.Step.TaskID != taskB || toRes.Step.Harness != model.HarnessCodex || toRes.Step.Model != "gpt-5.3-codex" {
		t.Fatalf("unexpected takeover step state: %+v", toRes.Step)
	}
	// Verify Dot judge only received the ONE eligible combo (codex/gpt-5.3-codex); claude & gemini were filtered by Core!
	if len(judge.lastIn.EligibleCombos) != 1 || judge.lastIn.EligibleCombos[0].Harness != model.HarnessCodex {
		t.Fatalf("expected Core P2-08 + anti-pingpong to filter candidates down to codex only, got %+v", judge.lastIn.EligibleCombos)
	}

	// Execute live mock-ACP turn on the newly forked codex takeover segment & produce artifact v2!
	if _, turnErr := eng.ExecuteSegmentTurn(ctx, toRes.Step.ActiveSegmentID, "complete atomic config save with regression test"); turnErr != nil {
		t.Fatalf("codex takeover turn: %v", turnErr)
	}
	if codexCalls.Load() < 1 {
		t.Fatalf("expected codex takeover driver to execute at least 1 turn")
	}
	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    toRes.Step.WorkCopyLeaseID,
		SegmentID:  toRes.Step.ActiveSegmentID,
		AttemptID:  toRes.Step.ActiveAttemptID,
		TargetPath: "config/loader.go",
		Content:    []byte("package config\n\nconst SaveBugFixed = true\nconst AtomicTempRename = true\n"),
	}); wErr != nil {
		t.Fatalf("write branch B v2: %v", wErr)
	}
	artB2, aErr := eng.SubmitWorkflowStepArtifact(ctx, master, SubmitStepArtifactRequest{
		WorkflowID:  wf.WorkflowID,
		StepID:      "branch-b-config",
		Summary:     "Atomic config save with regression test (v2 via codex takeover)",
		TestsPassed: true,
		TestEvidence: []model.WorkCopyTestEvidence{
			{Command: "go test ./config/...", Passed: true, Summary: "PASS"},
		},
	})
	if aErr != nil {
		t.Fatalf("submit branch B v2: %v", aErr)
	}
	if artB2.Version != 2 {
		t.Fatalf("expected artifact v2, got v%d", artB2.Version)
	}

	// Independent review approves v2 -> ONLY v2 passes acceptance!
	revB2, rErr := eng.StartIndependentStepReview(ctx, master, StartIndependentReviewRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "branch-b-config",
	})
	if rErr != nil {
		t.Fatalf("start review B2: %v", rErr)
	}
	if _, vErr := eng.SubmitIndependentReviewVerdict(ctx, master, SubmitReviewVerdictRequest{
		WorkflowID:     wf.WorkflowID,
		StepID:         "branch-b-config",
		ReviewID:       revB2.Review.ReviewID,
		Verdict:        ReviewVerdictApproved,
		Summary:        "v2 atomic temp-file rename and tests verified",
		ChecksVerified: []string{"go test ./config/..."},
	}); vErr != nil {
		t.Fatalf("verdict B2: %v", vErr)
	}

	// Old v1 still rejected; current v2 accepted!
	if _, oldAccErr := eng.AcceptAndMergeWorkflowStep(ctx, master, AcceptStepRequest{
		WorkflowID:              wf.WorkflowID,
		StepID:                  "branch-b-config",
		ExpectedArtifactVersion: 1,
	}); oldAccErr == nil || oldAccErr.Code != "artifact_version_mismatch" {
		t.Fatalf("expected v1 acceptance rejected, got %+v", oldAccErr)
	}
	accB, accErr := eng.AcceptAndMergeWorkflowStep(ctx, master, AcceptStepRequest{
		WorkflowID:              wf.WorkflowID,
		StepID:                  "branch-b-config",
		ExpectedArtifactVersion: 2,
		ReviewID:                revB2.Review.ReviewID,
	})
	if accErr != nil {
		t.Fatalf("accept branch B v2: %v", accErr)
	}
	if accB.WorkflowStatus != WorkflowStatusCompleted {
		t.Fatalf("expected workflow completed after both branches finish, got %s", accB.WorkflowStatus)
	}

	// Verify master's uncommitted WIP draft in main repo stayed byte-for-byte intact!
	_, masterHashAfter, _, _ := hashFile(masterDraftPath)
	if masterHashBefore != masterHashAfter {
		t.Fatalf("master uncommitted draft was modified!")
	}

	// Close and restart Core Engine on the same DataDir to verify durable persistence & full trace!
	if err := eng.Close(); err != nil {
		t.Fatalf("close engine before restart: %v", err)
	}
	eng2 := startP305TestEngine(t, dataDir, spec)
	report, repErr := eng2.InspectWorkflow(wf.WorkflowID)
	if repErr != nil {
		t.Fatalf("InspectWorkflow after restart: %v", repErr)
	}
	if report.Plan.Status != WorkflowStatusCompleted {
		t.Fatalf("expected persisted completed workflow, got %s", report.Plan.Status)
	}
	if report.MainHarness != mainHBefore || report.MainModel != mainMBefore {
		t.Fatalf("main model drifted across restart: got %s/%s want %s/%s", report.MainHarness, report.MainModel, mainHBefore, mainMBefore)
	}

	var stepAInfo, stepBInfo *WorkflowStepInspection
	for i := range report.Steps {
		switch report.Steps[i].Step.StepID {
		case "branch-a-ui":
			stepAInfo = &report.Steps[i]
		case "branch-b-config":
			stepBInfo = &report.Steps[i]
		}
	}
	if stepAInfo == nil || stepBInfo == nil {
		t.Fatalf("missing step inspections after restart")
	}
	// V3-05: Completed branch A was NOT re-run!
	if stepAInfo.Step.ExecutionCount != 1 || len(stepAInfo.Attempts) != 1 {
		t.Fatalf("completed branch A must execute exactly once, got exec=%d attempts=%d", stepAInfo.Step.ExecutionCount, len(stepAInfo.Attempts))
	}
	// V3-05: Branch B traces all 3 attempts on the SINGLE original task card!
	if stepBInfo.Step.TaskID != taskB || len(stepBInfo.Attempts) != 3 || len(stepBInfo.Step.AttemptHistory) != 3 {
		t.Fatalf("branch B must trace 3 attempts on single task card %q, got task=%q storeAttempts=%d trace=%d",
			taskB, stepBInfo.Step.TaskID, len(stepBInfo.Attempts), len(stepBInfo.Step.AttemptHistory))
	}
	if stepBInfo.Step.AcceptedVersion != 2 {
		t.Fatalf("branch B must accept ONLY v2, got v%d", stepBInfo.Step.AcceptedVersion)
	}

	// D158 & V3-05 boundary report check: simulated faults listed separately, real ACP paths marked 待实测!
	if !report.Boundary.MockACPVerified || !report.Boundary.SimulatedFaultsIsolated {
		t.Fatalf("expected mock-ACP + isolated simulated fault boundary report, got %+v", report.Boundary)
	}
	if len(report.Boundary.RealACPExecutionPaths) == 0 || report.Boundary.RealACPExecutionPaths[0].Status != P305PendingRealACPStatus {
		t.Fatalf("expected at least one real ACP execution path marked 待实测, got %+v", report.Boundary.RealACPExecutionPaths)
	}
	for _, kind := range []string{"review_rejected", "harness_disconnect", "cross_harness_takeover"} {
		if !slices.Contains(report.Boundary.SimulatedFaultKinds, kind) {
			t.Fatalf("expected simulated fault kind %q in boundary report, got %v", kind, report.Boundary.SimulatedFaultKinds)
		}
	}
}

// TestP305_UnknownExternalWriteVerifyFirstAndReuseExistingRef verifies that when a mid-flight
// disconnect occurs after an external write intent (e.g. create_pr) was dispatched, Core:
//   - Refuses takeover, artifact submission, and acceptance until remote state is verified,
//   - Keeps the task locked if remote verification is still uncertain (dispatched_unverified),
//   - Reuses an existing remote PR ref once verified_created (zero duplicate write replay!).
func TestP305_UnknownExternalWriteVerifyFirstAndReuseExistingRef(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	spec := &p301MockDriverSpec{canFork: true, loginFingerprint: "fp-claude-acct-a"}
	eng := startP305TestEngine(t, "", spec)

	verifier := &p305MockExternalWriteVerifier{
		result: ExternalWriteVerifyResult{
			Status:   model.PendingOpDispatchedUnverified,
			Evidence: "remote API timeout; PR status still unknown",
		},
	}
	eng.SetExternalWriteVerifier(verifier)
	eng.SetDotTakeoverJudge(&p305StaticTakeoverJudge{
		decision: DotTakeoverDecision{
			Proceed: true,
			Harness: model.HarnessCodex,
			Model:   "gpt-5.3-codex",
			Reason:  "take over after external PR verified",
		},
	})

	master := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-cli"}
	anchorID := seedP305MainAnchor(t, eng, master, "帮我提交设置修复并创建 PR。")

	wf, execErr := eng.CreateWorkflowPlan(ctx, master, WorkflowPlanRequest{
		Title:             "External PR write verification flow",
		AnchorMasterMsgID: anchorID,
		WorkspaceDir:      wsDir,
		Steps: []WorkflowStepSpec{
			{
				StepID:       "pr-step",
				Title:        "Create settings PR",
				WorkspaceDir: wsDir,
				Harness:      model.HarnessClaude,
				Model:        "claude-sonnet-4",
			},
		},
	})
	if execErr != nil {
		t.Fatalf("CreateWorkflowPlan: %v", execErr)
	}
	disp, dErr := eng.DispatchWorkflowStep(ctx, master, DispatchWorkflowStepRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "pr-step",
	})
	if dErr != nil {
		t.Fatalf("DispatchWorkflowStep: %v", dErr)
	}

	// Simulate mid-flight disconnect right after issuing create_pr (outcome unknown!).
	discRes, discErr := eng.HandleWorkflowStepDisconnect(ctx, master, StepDisconnectRequest{
		WorkflowID:     wf.WorkflowID,
		StepID:         "pr-step",
		ErrorText:      "stream interrupted during create_pr",
		Dispatched:     true,
		SimulatedFault: true,
		UnknownExternalWrite: &model.PendingExternalOp{
			OpID:      "op-create-pr-1",
			Action:    "create_pr",
			TargetRef: "klarkxy/dorothy#settings-fix",
			Status:    model.PendingOpDispatchedUnverified,
		},
	})
	if discErr != nil {
		t.Fatalf("HandleWorkflowStepDisconnect: %v", discErr)
	}
	if !discRes.NeedsVerification || discRes.PendingOp == nil {
		t.Fatalf("expected NeedsVerification=true with pending external op, got %+v", discRes)
	}

	// Attempt 1: verify while remote still uncertain -> MUST remain locked!
	ver1, vErr1 := eng.VerifyWorkflowStepWriteScene(ctx, master, StepWriteSceneVerifyRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "pr-step",
		ExternalOpVerify: &model.TaskExternalOpVerifyRequest{
			OpID:              "op-create-pr-1",
			UseRemoteVerifier: true,
		},
	})
	if vErr1 != nil {
		t.Fatalf("VerifyWorkflowStepWriteScene uncertain: %v", vErr1)
	}
	if ver1.Verified || !ver1.StillBlocked {
		t.Fatalf("expected write scene to remain blocked while remote outcome is unknown, got %+v", ver1)
	}

	// Blind takeover MUST still be blocked!
	blockedTO, bErr := eng.TakeoverWorkflowStepCrossHarness(ctx, master, StepCrossHarnessTakeoverRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "pr-step",
		Takeover: model.TaskTakeoverRequest{
			CandidateCombos: []model.HarnessModelCombo{{Harness: model.HarnessCodex, Model: "gpt-5.3-codex"}},
		},
	})
	if bErr != nil {
		t.Fatalf("blocked takeover unexpected err: %v", bErr)
	}
	if blockedTO.Takeover.TakenOver || !blockedTO.Takeover.Blocked {
		t.Fatalf("expected takeover blocked while external write unverified, got %+v", blockedTO.Takeover)
	}

	// Attempt 2: remote verifier confirms PR #999 ALREADY exists!
	verifier.mu.Lock()
	verifier.result = ExternalWriteVerifyResult{
		Status:    model.PendingOpVerifiedCreated,
		ResultRef: "https://github.com/klarkxy/dorothy/pull/999",
		Evidence:  "found existing PR #999 matching head branch",
	}
	verifier.mu.Unlock()

	ver2, vErr2 := eng.VerifyWorkflowStepWriteScene(ctx, master, StepWriteSceneVerifyRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "pr-step",
		ExternalOpVerify: &model.TaskExternalOpVerifyRequest{
			OpID:              "op-create-pr-1",
			UseRemoteVerifier: true,
		},
		MarkLocalProcessStopped: true,
	})
	if vErr2 != nil {
		t.Fatalf("VerifyWorkflowStepWriteScene confirmed: %v", vErr2)
	}
	if !ver2.Verified || ver2.StillBlocked {
		t.Fatalf("expected write scene verified after remote PR confirmation, got %+v", ver2)
	}
	if !slices.Contains(ver2.Task.ReusedArtifacts, "https://github.com/klarkxy/dorothy/pull/999") {
		t.Fatalf("expected existing PR #999 reused in task artifacts, got %v", ver2.Task.ReusedArtifacts)
	}

	// Now cross-harness takeover succeeds and carries the reused PR ref without re-creating it!
	spec.setLoginFingerprint("fp-codex-acct-b")
	takeoverDir := t.TempDir()
	toRes, toErr := eng.TakeoverWorkflowStepCrossHarness(ctx, master, StepCrossHarnessTakeoverRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "pr-step",
		Takeover: model.TaskTakeoverRequest{
			CandidateCombos:     []model.HarnessModelCombo{{Harness: model.HarnessCodex, Model: "gpt-5.3-codex"}},
			WorktreePath:        takeoverDir,
			LoginEnvFingerprint: "fp-codex-acct-b",
			Reason:              "resume after confirming PR #999 exists",
		},
	})
	if toErr != nil {
		t.Fatalf("TakeoverWorkflowStepCrossHarness: %v", toErr)
	}
	if !toRes.Takeover.TakenOver || !slices.Contains(toRes.Takeover.ReusedArtifacts, "https://github.com/klarkxy/dorothy/pull/999") {
		t.Fatalf("expected takeover with reused PR #999, got %+v", toRes.Takeover)
	}
	if toRes.Step.TaskID != disp.Step.TaskID {
		t.Fatalf("expected same single task card across takeover")
	}
}

// TestP305_MidTaskMasterTakeoverPromptInjectionAndReleaseBack verifies P3-05 step 3:
//   - Master directly takes over an active task fork segment with optimistic version fencing,
//   - Automated agent dispatch and premature acceptance are paused while master holds control,
//   - Master injects verbatim SpeakerMaster prompt directly into the fork segment Markdown doc,
//   - Master releases control back to Dot -> requirements sync to the single task card,
//     AcceptanceVersion bumps, prior approvals invalidate (D148), and main's model is unchanged.
func TestP305_MidTaskMasterTakeoverPromptInjectionAndReleaseBack(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	spec := &p301MockDriverSpec{canFork: true, loginFingerprint: "fp-claude-acct-a"}
	eng := startP305TestEngine(t, "", spec)
	master := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-cli"}
	anchorID := seedP305MainAnchor(t, eng, master, "帮我重构配置页。")
	mainHBefore, mainMBefore := eng.inspectMainHarnessModel()

	wf, execErr := eng.CreateWorkflowPlan(ctx, master, WorkflowPlanRequest{
		Title:             "Master mid-task takeover flow",
		AnchorMasterMsgID: anchorID,
		WorkspaceDir:      wsDir,
		Steps: []WorkflowStepSpec{
			{
				StepID:                   "refactor-ui",
				Title:                    "Refactor settings UI",
				WorkspaceDir:             wsDir,
				Harness:                  model.HarnessClaude,
				Model:                    "claude-sonnet-4",
				AcceptanceCriteria:       []string{"preserve keyboard shortcuts"},
				RequireIndependentReview: true,
			},
		},
	})
	if execErr != nil {
		t.Fatalf("CreateWorkflowPlan: %v", execErr)
	}
	disp, dErr := eng.DispatchWorkflowStep(ctx, master, DispatchWorkflowStepRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "refactor-ui",
	})
	if dErr != nil {
		t.Fatalf("DispatchWorkflowStep: %v", dErr)
	}
	segID := disp.Step.ActiveSegmentID

	// Submit v1 and approve it BEFORE master's mid-task takeover so we prove handback
	// with new master requirements invalidates the pre-existing approval (D148)!
	if _, aErr := eng.SubmitWorkflowStepArtifact(ctx, master, SubmitStepArtifactRequest{
		WorkflowID:  wf.WorkflowID,
		StepID:      "refactor-ui",
		Summary:     "v1 layout refactor",
		TestsPassed: true,
	}); aErr != nil {
		t.Fatalf("submit v1: %v", aErr)
	}
	rev1, rErr := eng.StartIndependentStepReview(ctx, master, StartIndependentReviewRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "refactor-ui",
	})
	if rErr != nil {
		t.Fatalf("start review 1: %v", rErr)
	}
	if _, vErr := eng.SubmitIndependentReviewVerdict(ctx, master, SubmitReviewVerdictRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "refactor-ui",
		ReviewID:   rev1.Review.ReviewID,
		Verdict:    ReviewVerdictApproved,
		Summary:    "v1 approved",
	}); vErr != nil {
		t.Fatalf("approve v1: %v", vErr)
	}

	// Stale expected_version on master takeover MUST be rejected!
	staleVer := int64(999)
	if _, stErr := eng.MasterTakeoverWorkflowStep(master, MasterStepTakeoverRequest{
		WorkflowID:      wf.WorkflowID,
		StepID:          "refactor-ui",
		ExpectedVersion: &staleVer,
	}); stErr == nil || stErr.Code != "version_conflict" {
		t.Fatalf("expected version_conflict on stale takeover version, got %+v", stErr)
	}

	// Master takes over the active fork segment cleanly.
	toResp, toErr := eng.MasterTakeoverWorkflowStep(master, MasterStepTakeoverRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "refactor-ui",
		Reason:     "need to clarify dark-theme contrast directly",
	})
	if toErr != nil {
		t.Fatalf("MasterTakeoverWorkflowStep: %v", toErr)
	}
	if !toResp.Branch.TakenOver {
		t.Fatalf("expected branch TakenOver=true")
	}

	// While master holds control, auto-acceptance is blocked (`takeover_active`).
	if _, accErr := eng.AcceptAndMergeWorkflowStep(ctx, master, AcceptStepRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "refactor-ui",
		ReviewID:   rev1.Review.ReviewID,
	}); accErr == nil || accErr.Code != "takeover_active" {
		t.Fatalf("expected takeover_active while master holds segment, got %+v", accErr)
	}

	// Master injects verbatim SpeakerMaster instruction directly into the fork segment!
	masterPrompt := "请保留浅色和深色两套对比度检查，并且不要改快捷键绑定。"
	msgResp, mErr := eng.MasterInjectWorkflowStepPrompt(ctx, master, MasterStepPromptRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "refactor-ui",
		Text:       masterPrompt,
	})
	if mErr != nil {
		t.Fatalf("MasterInjectWorkflowStepPrompt: %v", mErr)
	}
	if msgResp.Message.Speaker != model.SpeakerMaster || msgResp.Message.Text != masterPrompt {
		t.Fatalf("expected verbatim master message in fork segment, got %+v", msgResp.Message)
	}

	// Verify the fork segment's Markdown archive preserves master's verbatim words!
	_, segMsgs, _, dReadErr := eng.segDocs.ReadSegmentDoc(segID)
	if dReadErr != nil {
		t.Fatalf("read fork segment doc: %v", dReadErr)
	}
	foundMasterVerbatim := false
	for _, m := range segMsgs {
		if m.Speaker == model.SpeakerMaster && m.Text == masterPrompt {
			foundMasterVerbatim = true
			break
		}
	}
	if !foundMasterVerbatim {
		t.Fatalf("fork segment Markdown history missing verbatim master prompt")
	}

	// Master releases control back to Dot -> syncs requirement & invalidates pre-takeover approval!
	relResp, relErr := eng.MasterReleaseWorkflowStep(master, MasterStepReleaseRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "refactor-ui",
	})
	if relErr != nil {
		t.Fatalf("MasterReleaseWorkflowStep: %v", relErr)
	}
	if relResp.Branch.TakenOver || relResp.Task == nil || !strings.Contains(relResp.Task.ProgressNote, masterPrompt) {
		t.Fatalf("expected control released and master note synced to task, got branch=%+v task=%+v", relResp.Branch, relResp.Task)
	}

	// Pre-takeover v1 approval is now invalidated by master's new requirement (D148)!
	if _, accErr := eng.AcceptAndMergeWorkflowStep(ctx, master, AcceptStepRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "refactor-ui",
		ReviewID:   rev1.Review.ReviewID,
	}); accErr == nil || accErr.Code != "stale_review_approval" {
		t.Fatalf("expected stale_review_approval after master takeover added requirements, got %+v", accErr)
	}

	// Main model remained untouched throughout!
	mainHAfter, mainMAfter := eng.inspectMainHarnessModel()
	if mainHBefore != mainHAfter || mainMBefore != mainMAfter {
		t.Fatalf("main model changed during master fork takeover: %s/%s -> %s/%s", mainHBefore, mainMBefore, mainHAfter, mainMAfter)
	}
}

// TestP305_ScopedParentCancellationPreservesCompletedAndBlocksSubsequentDispatch verifies
// V3-05 cancellation requirements:
//   - Canceling parent workflow stops ALL subsequent child dispatches (pending steps skipped,
//     active steps cancelled, future dispatch/rework/review/takeover rejected).
//   - Already-completed branches are preserved intact with their artifacts and merge receipts.
func TestP305_ScopedParentCancellationPreservesCompletedAndBlocksSubsequentDispatch(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	spec := &p301MockDriverSpec{canFork: true, loginFingerprint: "fp-claude-acct-a"}
	eng := startP305TestEngine(t, "", spec)
	master := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-cli"}
	anchorID := seedP305MainAnchor(t, eng, master, "分三步处理，必要时允许取消未完成部分并保留已完成分支。")

	wf, execErr := eng.CreateWorkflowPlan(ctx, master, WorkflowPlanRequest{
		Title:             "Scoped cancellation workflow",
		CreateParentTask:  true,
		AnchorMasterMsgID: anchorID,
		ShouldSplit:       true,
		WorkspaceDir:      wsDir,
		Steps: []WorkflowStepSpec{
			{StepID: "step-done", Title: "Done branch", WorkspaceDir: wsDir, Harness: model.HarnessClaude, Model: "claude-sonnet-4"},
			{StepID: "step-active", Title: "Active branch", WorkspaceDir: wsDir, Harness: model.HarnessClaude, Model: "claude-sonnet-4"},
			{StepID: "step-downstream", Title: "Downstream branch", WorkspaceDir: wsDir, DependsOn: []string{"step-active"}, Harness: model.HarnessClaude, Model: "claude-sonnet-4"},
		},
	})
	if execErr != nil {
		t.Fatalf("CreateWorkflowPlan: %v", execErr)
	}

	// Complete step-done and merge it into main.
	if _, dErr := eng.DispatchWorkflowStep(ctx, master, DispatchWorkflowStepRequest{WorkflowID: wf.WorkflowID, StepID: "step-done"}); dErr != nil {
		t.Fatalf("dispatch step-done: %v", dErr)
	}
	if _, aErr := eng.SubmitWorkflowStepArtifact(ctx, master, SubmitStepArtifactRequest{
		WorkflowID:  wf.WorkflowID,
		StepID:      "step-done",
		Summary:     "Completed branch 1 artifact",
		TestsPassed: true,
	}); aErr != nil {
		t.Fatalf("submit step-done: %v", aErr)
	}
	if _, accErr := eng.AcceptAndMergeWorkflowStep(ctx, master, AcceptStepRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "step-done",
	}); accErr != nil {
		t.Fatalf("accept step-done: %v", accErr)
	}

	// Dispatch step-active (currently in flight).
	activeDisp, dErr := eng.DispatchWorkflowStep(ctx, master, DispatchWorkflowStepRequest{WorkflowID: wf.WorkflowID, StepID: "step-active"})
	if dErr != nil {
		t.Fatalf("dispatch step-active: %v", dErr)
	}

	// Cancel parent workflow preserving completed branches!
	preserve := true
	cancelOut, cErr := eng.CancelWorkflow(ctx, master, WorkflowCancelRequest{
		WorkflowID:                wf.WorkflowID,
		Reason:                    "master requested stop on remaining branches",
		PreserveCompletedBranches: &preserve,
	})
	if cErr != nil {
		t.Fatalf("CancelWorkflow: %v", cErr)
	}
	if !slices.Contains(cancelOut.PreservedCompletedSteps, "step-done") {
		t.Fatalf("expected step-done preserved, got %+v", cancelOut)
	}
	if !slices.Contains(cancelOut.CancelledActiveSteps, "step-active") {
		t.Fatalf("expected step-active cancelled, got %+v", cancelOut)
	}
	if !slices.Contains(cancelOut.SkippedPendingSteps, "step-downstream") {
		t.Fatalf("expected step-downstream skipped, got %+v", cancelOut)
	}
	if !cancelOut.ParentTaskCancelled {
		t.Fatalf("expected parent task cancelled")
	}

	// Verify active segment & task were cancelled on Core.
	activeTask, okT, _ := eng.loadTaskAuthoritative(activeDisp.Step.TaskID)
	if !okT || activeTask.Status != "cancelled" {
		t.Fatalf("expected active step task cancelled, got %+v", activeTask)
	}

	// ReadyWorkflowSteps returns ZERO steps after cancellation.
	ready, rErr := eng.ReadyWorkflowSteps(wf.WorkflowID)
	if rErr != nil || len(ready) != 0 {
		t.Fatalf("expected 0 ready steps after parent cancel, got ready=%v err=%v", ready, rErr)
	}

	// Attempting ANY subsequent child action MUST be rejected with workflow_cancelled!
	if _, err := eng.DispatchWorkflowStep(ctx, master, DispatchWorkflowStepRequest{WorkflowID: wf.WorkflowID, StepID: "step-downstream"}); err == nil || err.Code != "workflow_cancelled" {
		t.Fatalf("expected workflow_cancelled on subsequent dispatch, got %+v", err)
	}
	if _, err := eng.StartWorkflowStepRework(ctx, master, StartStepReworkRequest{WorkflowID: wf.WorkflowID, StepID: "step-active"}); err == nil || err.Code != "workflow_cancelled" {
		t.Fatalf("expected workflow_cancelled on subsequent rework, got %+v", err)
	}
	if _, err := eng.StartIndependentStepReview(ctx, master, StartIndependentReviewRequest{WorkflowID: wf.WorkflowID, StepID: "step-active"}); err == nil || err.Code != "workflow_cancelled" {
		t.Fatalf("expected workflow_cancelled on subsequent review, got %+v", err)
	}
	if _, err := eng.TakeoverWorkflowStepCrossHarness(ctx, master, StepCrossHarnessTakeoverRequest{WorkflowID: wf.WorkflowID, StepID: "step-active"}); err == nil || err.Code != "workflow_cancelled" {
		t.Fatalf("expected workflow_cancelled on subsequent takeover, got %+v", err)
	}

	// Verify step-done's completed task card and merge receipt remain intact!
	rep, repErr := eng.InspectWorkflow(wf.WorkflowID)
	if repErr != nil {
		t.Fatalf("InspectWorkflow: %v", repErr)
	}
	for _, s := range rep.Steps {
		if s.Step.StepID == "step-done" {
			if s.Step.Status != StepStatusCompleted || s.Step.MergeReceipt == nil || s.Task == nil || s.Task.Status != "completed" {
				t.Fatalf("preserved completed branch lost state after parent cancel: %+v", s)
			}
		}
	}
}
