package core

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"dorothy/internal/model"
)

// TestP305_OfficialCoreActionAndHTTPIPCEntrypointE2E drives a complete P3-05 workflow
// through the official Core Action gateway (Engine.ExecuteAction + HTTP IPC /v1/actions/invoke
// and /v1/workflows/...), including a restricted independent reviewer segment calling over HTTP
// with its own scoped Bearer token and verifying fail-closed denial of self-acceptance.
func TestP305_OfficialCoreActionAndHTTPIPCEntrypointE2E(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	spec := &p301MockDriverSpec{canFork: true, loginFingerprint: "fp-claude-acct-a"}
	eng := startP305TestEngine(t, "", spec)
	master := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-cli"}
	anchorID := seedP305MainAnchor(t, eng, master, "通过正式 Core 动作入口跑通委派、独立审查、返工与合入。")

	// Verify official action catalog exposes workflow.* actions to master/main!
	cat := eng.ListPermittedActions(master)
	hasPlan, hasReview, hasAccept := false, false, false
	for _, a := range cat.Actions {
		switch a.Name {
		case model.ActionWorkflowPlan:
			hasPlan = true
		case model.ActionWorkflowReviewStart:
			hasReview = true
		case model.ActionWorkflowAccept:
			hasAccept = true
		}
	}
	if !hasPlan || !hasReview || !hasAccept {
		t.Fatalf("official action catalog missing workflow actions: plan=%v review=%v accept=%v", hasPlan, hasReview, hasAccept)
	}

	// 1. Create workflow plan via official ExecuteAction(ActionWorkflowPlan).
	planResp, pErr := eng.ExecuteAction(ctx, master, model.ActionInvokeRequest{
		Action: model.ActionWorkflowPlan,
		Params: mustMarshalRaw(t, WorkflowPlanRequest{
			Title:             "Official Core Action E2E Workflow",
			AnchorMasterMsgID: anchorID,
			WorkspaceDir:      wsDir,
			Steps: []WorkflowStepSpec{
				{
					StepID:                   "impl-1",
					Title:                    "Implement config guard",
					WorkspaceDir:             wsDir,
					Harness:                  model.HarnessClaude,
					Model:                    "claude-sonnet-4",
					AcceptanceCriteria:       []string{"guard added", "reviewed cleanly"},
					RequireIndependentReview: true,
					ReviewerHarness:          model.HarnessCodex,
					ReviewerModel:            "gpt-5.3-codex",
				},
			},
		}),
	})
	if pErr != nil {
		t.Fatalf("ExecuteAction workflow.plan: %v", pErr)
	}
	wf, ok := planResp.Data.(WorkflowPlan)
	if !ok || wf.WorkflowID == "" {
		t.Fatalf("unexpected workflow.plan data: %#v", planResp.Data)
	}

	// 2. Dispatch step via official ExecuteAction(ActionWorkflowDispatch).
	dispResp, dErr := eng.ExecuteAction(ctx, master, model.ActionInvokeRequest{
		Action:   model.ActionWorkflowDispatch,
		TargetID: wf.WorkflowID,
		Params: mustMarshalRaw(t, DispatchWorkflowStepRequest{
			WorkflowID: wf.WorkflowID,
			StepID:     "impl-1",
		}),
	})
	if dErr != nil {
		t.Fatalf("ExecuteAction workflow.dispatch: %v", dErr)
	}
	disp := dispResp.Data.(WorkflowStepDispatchResult)
	if disp.Step.TaskID == "" || disp.Step.Status != StepStatusRunning {
		t.Fatalf("unexpected dispatch result: %+v", disp.Step)
	}

	// 3. Submit artifact v1 via official ExecuteAction(ActionWorkflowArtifactSubmit).
	if _, aErr := eng.ExecuteAction(ctx, master, model.ActionInvokeRequest{
		Action:   model.ActionWorkflowArtifactSubmit,
		TargetID: wf.WorkflowID,
		Params: mustMarshalRaw(t, SubmitStepArtifactRequest{
			WorkflowID:  wf.WorkflowID,
			StepID:      "impl-1",
			Summary:     "Initial guard patch v1",
			TestsPassed: true,
		}),
	}); aErr != nil {
		t.Fatalf("ExecuteAction workflow.artifact.submit v1: %v", aErr)
	}

	// 4. Start independent review #1 via official ExecuteAction(ActionWorkflowReviewStart).
	revStartResp, rErr := eng.ExecuteAction(ctx, master, model.ActionInvokeRequest{
		Action:   model.ActionWorkflowReviewStart,
		TargetID: wf.WorkflowID,
		Params: mustMarshalRaw(t, StartIndependentReviewRequest{
			WorkflowID: wf.WorkflowID,
			StepID:     "impl-1",
		}),
	})
	if rErr != nil {
		t.Fatalf("ExecuteAction workflow.review.start #1: %v", rErr)
	}
	revStart1 := revStartResp.Data.(StepReviewStartResult)
	if revStart1.Grant == nil || revStart1.Grant.Token == "" {
		t.Fatalf("expected scoped Bearer token on independent review fork")
	}

	ipcAddr := eng.IPCInfo().Addr
	if ipcAddr == "" {
		t.Fatalf("expected live HTTP IPC address")
	}

	// 5. Independent reviewer CANNOT call workflow.accept over HTTP IPC (403 forbidden!).
	statusAcceptDenied, _, httpErr := p301HTTPRequestErr(ipcAddr, revStart1.Grant.Token, http.MethodPost, "/v1/workflows/"+wf.WorkflowID+"/accept", AcceptStepRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "impl-1",
	})
	if httpErr != nil {
		t.Fatalf("HTTP accept probe err: %v", httpErr)
	}
	if statusAcceptDenied != http.StatusForbidden {
		t.Fatalf("independent reviewer must get 403 on workflow.accept, got %d", statusAcceptDenied)
	}

	// 6. Independent reviewer submits changes_requested verdict via HTTP IPC with its OWN scoped token!
	statusVerdict1, bodyVerdict1, httpErr := p301HTTPRequestErr(ipcAddr, revStart1.Grant.Token, http.MethodPost, "/v1/workflows/"+wf.WorkflowID+"/reviews/verdict", SubmitReviewVerdictRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "impl-1",
		ReviewID:   revStart1.Review.ReviewID,
		Verdict:    ReviewVerdictChangesRequested,
		Summary:    "Add nil-input guard",
		Findings:   []string{"missing nil-input guard"},
	})
	if httpErr != nil || statusVerdict1 != http.StatusOK {
		t.Fatalf("reviewer HTTP verdict #1 failed: status=%d err=%v body=%s", statusVerdict1, httpErr, string(bodyVerdict1))
	}

	// 7. Rework via official ExecuteAction(ActionWorkflowRework), submit v2, review #2 approves via HTTP IPC.
	if _, rwErr := eng.ExecuteAction(ctx, master, model.ActionInvokeRequest{
		Action:   model.ActionWorkflowRework,
		TargetID: wf.WorkflowID,
		Params: mustMarshalRaw(t, StartStepReworkRequest{
			WorkflowID: wf.WorkflowID,
			StepID:     "impl-1",
			ReviewID:   revStart1.Review.ReviewID,
		}),
	}); rwErr != nil {
		t.Fatalf("ExecuteAction workflow.rework: %v", rwErr)
	}
	if _, aErr2 := eng.ExecuteAction(ctx, master, model.ActionInvokeRequest{
		Action:   model.ActionWorkflowArtifactSubmit,
		TargetID: wf.WorkflowID,
		Params: mustMarshalRaw(t, SubmitStepArtifactRequest{
			WorkflowID:  wf.WorkflowID,
			StepID:      "impl-1",
			Summary:     "Reworked guard patch v2 with nil check",
			TestsPassed: true,
		}),
	}); aErr2 != nil {
		t.Fatalf("ExecuteAction workflow.artifact.submit v2: %v", aErr2)
	}
	revStart2Resp, rErr2 := eng.ExecuteAction(ctx, master, model.ActionInvokeRequest{
		Action:   model.ActionWorkflowReviewStart,
		TargetID: wf.WorkflowID,
		Params: mustMarshalRaw(t, StartIndependentReviewRequest{
			WorkflowID: wf.WorkflowID,
			StepID:     "impl-1",
		}),
	})
	if rErr2 != nil {
		t.Fatalf("ExecuteAction workflow.review.start #2: %v", rErr2)
	}
	revStart2 := revStart2Resp.Data.(StepReviewStartResult)
	statusVerdict2, bodyVerdict2, httpErr2 := p301HTTPRequestErr(ipcAddr, revStart2.Grant.Token, http.MethodPost, "/v1/workflows/"+wf.WorkflowID+"/reviews/verdict", SubmitReviewVerdictRequest{
		WorkflowID:     wf.WorkflowID,
		StepID:         "impl-1",
		ReviewID:       revStart2.Review.ReviewID,
		Verdict:        ReviewVerdictApproved,
		Summary:        "v2 nil check verified",
		ChecksVerified: []string{"nil-input unit check"},
	})
	if httpErr2 != nil || statusVerdict2 != http.StatusOK {
		t.Fatalf("reviewer HTTP verdict #2 failed: status=%d err=%v body=%s", statusVerdict2, httpErr2, string(bodyVerdict2))
	}

	// 8. Accept & merge via official ExecuteAction(ActionWorkflowAccept).
	accResp, accErr := eng.ExecuteAction(ctx, master, model.ActionInvokeRequest{
		Action:   model.ActionWorkflowAccept,
		TargetID: wf.WorkflowID,
		Params: mustMarshalRaw(t, AcceptStepRequest{
			WorkflowID:              wf.WorkflowID,
			StepID:                  "impl-1",
			ExpectedArtifactVersion: 2,
			ReviewID:                revStart2.Review.ReviewID,
		}),
	})
	if accErr != nil {
		t.Fatalf("ExecuteAction workflow.accept: %v", accErr)
	}
	accRes := accResp.Data.(WorkflowStepAcceptResult)
	if accRes.WorkflowStatus != WorkflowStatusCompleted || accRes.AcceptedArtifact.Version != 2 {
		t.Fatalf("unexpected accept result: %+v", accRes)
	}

	// 9. Inspect via live HTTP IPC GET /v1/workflows/{id}/inspect using owner token!
	statusInsp, bodyInsp, inspErr := p301HTTPRequestErr(ipcAddr, eng.IPCInfo().Token, http.MethodGet, "/v1/workflows/"+wf.WorkflowID+"/inspect", nil)
	if inspErr != nil || statusInsp != http.StatusOK {
		t.Fatalf("HTTP inspect failed: status=%d err=%v body=%s", statusInsp, inspErr, string(bodyInsp))
	}
	var inspReport WorkflowInspectionReport
	if err := json.Unmarshal(bodyInsp, &inspReport); err != nil {
		t.Fatalf("decode inspect JSON: %v (body=%s)", err, string(bodyInsp))
	}
	if inspReport.Plan.Status != WorkflowStatusCompleted || len(inspReport.Steps) != 1 || inspReport.Steps[0].Step.AcceptedVersion != 2 {
		t.Fatalf("unexpected HTTP inspect payload: %+v", inspReport)
	}
}

// TestP305_CodexFixes_CancelWaitingPendingChildTaskAndTickets verifies Codex item #2:
// When delegation parks in Waiting=true (creating a persisted child TaskID while leaving
// step.Status == Pending) and a WaitTicket is armed on that child task, CancelWorkflow
// MUST cancel BOTH the persisted child ManagedTask AND its armed WaitTicket!
func TestP305_CodexFixes_CancelWaitingPendingChildTaskAndTickets(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	eng := startP305TestEngine(t, "", &p301MockDriverSpec{canFork: true, loginFingerprint: "fp-claude-acct-a"})
	master := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-cli"}
	anchorID := seedP305MainAnchor(t, eng, master, "测试等待中的子任务随父工作流一起取消。")

	// Mark claude unauthenticated so DelegateTaskFork persists a waiting child task and returns Waiting=true.
	eng.RecordHarnessAvailability(string(model.HarnessClaude), model.AvailabilityUnauthenticated, "login required")

	wf, execErr := eng.CreateWorkflowPlan(ctx, master, WorkflowPlanRequest{
		Title:             "Cancel waiting pending step",
		CreateParentTask:  true,
		AnchorMasterMsgID: anchorID,
		WorkspaceDir:      wsDir,
		Steps: []WorkflowStepSpec{
			{
				StepID:       "waiting-step",
				Title:        "Blocked waiting step",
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
		StepID:     "waiting-step",
	})
	if dErr != nil {
		t.Fatalf("DispatchWorkflowStep waiting: %v", dErr)
	}
	if !disp.Delegation.Waiting || disp.Step.Status != StepStatusPending || disp.Step.TaskID == "" {
		t.Fatalf("expected Waiting=true with StepStatusPending and persisted TaskID, got waiting=%v status=%s taskID=%q",
			disp.Delegation.Waiting, disp.Step.Status, disp.Step.TaskID)
	}

	// Arm a durable P3-03 WaitTicket bound to that waiting child task!
	waitResp, wErr := eng.RegisterAndYieldWait(ctx, model.WaitTicketRegisterRequest{
		TaskID:             disp.Step.TaskID,
		SegmentID:          wf.ParentSegmentID,
		TargetKind:         model.WaitTargetMasterInput,
		TargetRef:          "login:" + disp.Step.TaskID,
		ResponsibilityNote: "waiting for harness login",
		DeadlineAt:         time.Now().UTC().Add(10 * time.Minute),
		YieldActiveSlot:    p210BoolPtr(false),
	}, nil)
	if wErr != nil {
		t.Fatalf("RegisterAndYieldWait: %v", wErr)
	}

	// Cancel parent workflow -> MUST clean up persisted waiting child task AND its WaitTicket!
	cancelOut, cErr := eng.CancelWorkflow(ctx, master, WorkflowCancelRequest{
		WorkflowID: wf.WorkflowID,
		Reason:     "owner cancelled while child was waiting",
	})
	if cErr != nil {
		t.Fatalf("CancelWorkflow: %v", cErr)
	}
	if len(cancelOut.CancelledWaitingTaskIDs) != 1 || cancelOut.CancelledWaitingTaskIDs[0] != disp.Step.TaskID {
		t.Fatalf("expected waiting child task %q recorded in CancelledWaitingTaskIDs, got %+v", disp.Step.TaskID, cancelOut)
	}

	childTask, okT, _ := eng.loadTaskAuthoritative(disp.Step.TaskID)
	if !okT || childTask.Status != "cancelled" {
		t.Fatalf("expected persisted waiting child task cancelled, got %+v", childTask)
	}
	ticket, okWT, _ := eng.GetWaitTicket(waitResp.Ticket.TicketID)
	if !okWT || ticket.Status != model.WaitTicketStatusCancelled {
		t.Fatalf("expected waiting child task's WaitTicket cancelled, got %+v", ticket)
	}
}

// TestP305_CodexFixes_LateReworkVerdictCannotReopenCompletedStep verifies Codex item #3:
// When two reviews are open on v1 and review #1 approves & completes the step, review #2 is
// closed immediately and any late changes_requested verdict from review #2 is recorded as
// stale without ever flipping the completed step or task back to rework!
func TestP305_CodexFixes_LateReworkVerdictCannotReopenCompletedStep(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	eng := startP305TestEngine(t, "", &p301MockDriverSpec{canFork: true, loginFingerprint: "fp-claude-acct-a"})
	master := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-cli"}
	anchorID := seedP305MainAnchor(t, eng, master, "测试已完成步骤不被晚到退回意见重开。")

	wf, execErr := eng.CreateWorkflowPlan(ctx, master, WorkflowPlanRequest{
		Title:             "Completed step immutability against late review",
		AnchorMasterMsgID: anchorID,
		WorkspaceDir:      wsDir,
		Steps: []WorkflowStepSpec{
			{
				StepID:                   "step-1",
				Title:                    "Step 1",
				WorkspaceDir:             wsDir,
				Harness:                  model.HarnessClaude,
				Model:                    "claude-sonnet-4",
				RequireIndependentReview: true,
			},
		},
	})
	if execErr != nil {
		t.Fatalf("CreateWorkflowPlan: %v", execErr)
	}
	disp, dErr := eng.DispatchWorkflowStep(ctx, master, DispatchWorkflowStepRequest{WorkflowID: wf.WorkflowID, StepID: "step-1"})
	if dErr != nil {
		t.Fatalf("DispatchWorkflowStep: %v", dErr)
	}
	if _, aErr := eng.SubmitWorkflowStepArtifact(ctx, master, SubmitStepArtifactRequest{
		WorkflowID:  wf.WorkflowID,
		StepID:      "step-1",
		Summary:     "v1 done",
		TestsPassed: true,
	}); aErr != nil {
		t.Fatalf("SubmitWorkflowStepArtifact: %v", aErr)
	}

	// Start TWO reviews on v1 concurrently.
	rev1, rErr1 := eng.StartIndependentStepReview(ctx, master, StartIndependentReviewRequest{WorkflowID: wf.WorkflowID, StepID: "step-1"})
	if rErr1 != nil {
		t.Fatalf("start rev1: %v", rErr1)
	}
	rev2, rErr2 := eng.StartIndependentStepReview(ctx, master, StartIndependentReviewRequest{WorkflowID: wf.WorkflowID, StepID: "step-1"})
	if rErr2 != nil {
		t.Fatalf("start rev2: %v", rErr2)
	}

	// Review #1 approves and step is accepted & completed!
	if _, vErr1 := eng.SubmitIndependentReviewVerdict(ctx, master, SubmitReviewVerdictRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "step-1",
		ReviewID:   rev1.Review.ReviewID,
		Verdict:    ReviewVerdictApproved,
		Summary:    "rev1 approved",
	}); vErr1 != nil {
		t.Fatalf("approve rev1: %v", vErr1)
	}
	if _, accErr := eng.AcceptAndMergeWorkflowStep(ctx, master, AcceptStepRequest{
		WorkflowID:              wf.WorkflowID,
		StepID:                  "step-1",
		ExpectedArtifactVersion: 1,
		ReviewID:                rev1.Review.ReviewID,
	}); accErr != nil {
		t.Fatalf("AcceptAndMergeWorkflowStep: %v", accErr)
	}

	// Verify rev2 was automatically closed & cancelled upon acceptance!
	wfAfterAcc, okW, _ := eng.GetWorkflowPlan(wf.WorkflowID)
	if !okW {
		t.Fatalf("GetWorkflowPlan failed")
	}
	for _, r := range wfAfterAcc.Steps[0].Reviews {
		if r.ReviewID == rev2.Review.ReviewID {
			if r.Verdict != ReviewVerdictStale || !r.Invalidated {
				t.Fatalf("expected rev2 closed as stale on acceptance, got %+v", r)
			}
		}
	}

	// Now simulate a late changes_requested verdict arriving for rev2!
	lateRec, lateErr := eng.SubmitIndependentReviewVerdict(ctx, master, SubmitReviewVerdictRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "step-1",
		ReviewID:   rev2.Review.ReviewID,
		Verdict:    ReviewVerdictChangesRequested,
		Summary:    "late rework request after completion",
		Findings:   []string{"late nit"},
	})
	if lateErr != nil {
		t.Fatalf("late verdict unexpected error: %v", lateErr)
	}
	if lateRec.Verdict != ReviewVerdictStale || !lateRec.Invalidated {
		t.Fatalf("late verdict on completed step MUST be stale, got %+v", lateRec)
	}

	// Step and ManagedTask MUST remain strictly completed!
	wfFinal, _, _ := eng.GetWorkflowPlan(wf.WorkflowID)
	if wfFinal.Steps[0].Status != StepStatusCompleted || !wfFinal.Steps[0].Accepted {
		t.Fatalf("completed step was mutated by late verdict! got status=%s accepted=%v", wfFinal.Steps[0].Status, wfFinal.Steps[0].Accepted)
	}
	taskFinal, okT, _ := eng.loadTaskAuthoritative(disp.Step.TaskID)
	if !okT || taskFinal.Status != "completed" {
		t.Fatalf("completed ManagedTask was mutated by late verdict! got %+v", taskFinal)
	}
}

// TestP305_CodexFixes_PersistentNonCollidingIDsAcrossRestart verifies Codex item #4:
// Workflow IDs and Review IDs are allocated from bbolt-persisted sequences (never in-process
// counters), so restarting Core on the same DataDir NEVER collides with prior persisted IDs
// or causes review lookups to hit old records.
func TestP305_CodexFixes_PersistentNonCollidingIDsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	wsDir := t.TempDir()
	spec := &p301MockDriverSpec{canFork: true, loginFingerprint: "fp-claude-acct-a"}
	master := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-cli"}

	// Process #1: create auto-ID workflow #1 and review #1 (changes_requested).
	eng1 := startP305TestEngine(t, dataDir, spec)
	anchor1 := seedP305MainAnchor(t, eng1, master, "跨重启 ID 持久化测试")

	wf1, err1 := eng1.CreateWorkflowPlan(ctx, master, WorkflowPlanRequest{
		Title:             "Workflow Before Restart",
		AnchorMasterMsgID: anchor1,
		WorkspaceDir:      wsDir,
		Steps: []WorkflowStepSpec{
			{StepID: "s1", Title: "Step 1", WorkspaceDir: wsDir, Harness: model.HarnessClaude, Model: "claude-sonnet-4", RequireIndependentReview: true},
		},
	})
	if err1 != nil {
		t.Fatalf("wf1: %v", err1)
	}
	if _, dErr := eng1.DispatchWorkflowStep(ctx, master, DispatchWorkflowStepRequest{WorkflowID: wf1.WorkflowID, StepID: "s1"}); dErr != nil {
		t.Fatalf("dispatch wf1: %v", dErr)
	}
	if _, aErr := eng1.SubmitWorkflowStepArtifact(ctx, master, SubmitStepArtifactRequest{WorkflowID: wf1.WorkflowID, StepID: "s1", Summary: "v1", TestsPassed: true}); aErr != nil {
		t.Fatalf("submit v1: %v", aErr)
	}
	rev1, rErr1 := eng1.StartIndependentStepReview(ctx, master, StartIndependentReviewRequest{WorkflowID: wf1.WorkflowID, StepID: "s1"})
	if rErr1 != nil {
		t.Fatalf("start rev1: %v", rErr1)
	}
	if _, vErr1 := eng1.SubmitIndependentReviewVerdict(ctx, master, SubmitReviewVerdictRequest{
		WorkflowID: wf1.WorkflowID,
		StepID:     "s1",
		ReviewID:   rev1.Review.ReviewID,
		Verdict:    ReviewVerdictChangesRequested,
		Summary:    "needs v2",
	}); vErr1 != nil {
		t.Fatalf("verdict rev1: %v", vErr1)
	}

	// Shut down Engine #1 cleanly and restart fresh Engine #2 on the SAME DataDir!
	if err := eng1.Close(); err != nil {
		t.Fatalf("close eng1: %v", err)
	}
	eng2 := startP305TestEngine(t, dataDir, spec)

	// Auto-ID workflow #2 after restart MUST NOT collide with wf1!
	wf2, err2 := eng2.CreateWorkflowPlan(ctx, master, WorkflowPlanRequest{
		Title:             "Workflow After Restart",
		AnchorMasterMsgID: anchor1,
		WorkspaceDir:      wsDir,
		Steps: []WorkflowStepSpec{
			{StepID: "s2", Title: "Step 2", WorkspaceDir: wsDir, Harness: model.HarnessClaude, Model: "claude-sonnet-4"},
		},
	})
	if err2 != nil {
		t.Fatalf("wf2 after restart: %v", err2)
	}
	if wf2.WorkflowID == wf1.WorkflowID || !strings.HasPrefix(wf2.WorkflowID, "wf-") {
		t.Fatalf("expected non-colliding persisted workflow ID after restart: wf1=%q wf2=%q", wf1.WorkflowID, wf2.WorkflowID)
	}

	// Rework wf1 -> submit v2 -> start review #2 after restart -> MUST NOT collide with rev1!
	if _, rwErr := eng2.StartWorkflowStepRework(ctx, master, StartStepReworkRequest{WorkflowID: wf1.WorkflowID, StepID: "s1", ReviewID: rev1.Review.ReviewID}); rwErr != nil {
		t.Fatalf("rework wf1 after restart: %v", rwErr)
	}
	if _, aErr2 := eng2.SubmitWorkflowStepArtifact(ctx, master, SubmitStepArtifactRequest{WorkflowID: wf1.WorkflowID, StepID: "s1", Summary: "v2", TestsPassed: true}); aErr2 != nil {
		t.Fatalf("submit v2 after restart: %v", aErr2)
	}
	rev2, rErr2 := eng2.StartIndependentStepReview(ctx, master, StartIndependentReviewRequest{WorkflowID: wf1.WorkflowID, StepID: "s1"})
	if rErr2 != nil {
		t.Fatalf("start rev2 after restart: %v", rErr2)
	}
	if rev2.Review.ReviewID == rev1.Review.ReviewID {
		t.Fatalf("review ID collided across restart! rev1=%q rev2=%q", rev1.Review.ReviewID, rev2.Review.ReviewID)
	}

	// Approve rev2 and verify rev1 stayed changes_requested while rev2 is approved and accepted!
	verdict2, vErr2 := eng2.SubmitIndependentReviewVerdict(ctx, master, SubmitReviewVerdictRequest{
		WorkflowID: wf1.WorkflowID,
		StepID:     "s1",
		ReviewID:   rev2.Review.ReviewID,
		Verdict:    ReviewVerdictApproved,
		Summary:    "v2 approved after restart",
	})
	if vErr2 != nil || verdict2.Verdict != ReviewVerdictApproved {
		t.Fatalf("verdict rev2 failed: err=%v rec=%+v", vErr2, verdict2)
	}
	if _, accErr := eng2.AcceptAndMergeWorkflowStep(ctx, master, AcceptStepRequest{
		WorkflowID:              wf1.WorkflowID,
		StepID:                  "s1",
		ExpectedArtifactVersion: 2,
		ReviewID:                rev2.Review.ReviewID,
	}); accErr != nil {
		t.Fatalf("accept wf1 v2 after restart: %v", accErr)
	}
	planAfter, _, _ := eng2.GetWorkflowPlan(wf1.WorkflowID)
	if len(planAfter.Steps[0].Reviews) != 2 ||
		planAfter.Steps[0].Reviews[0].Verdict != ReviewVerdictChangesRequested ||
		planAfter.Steps[0].Reviews[1].Verdict != ReviewVerdictApproved {
		t.Fatalf("expected distinct preserved rev1 & rev2 verdicts, got %+v", planAfter.Steps[0].Reviews)
	}
}

// TestStepReviewRecordLegacyVisibleDoroActionsUnmarshal verifies that persisted
// StepReviewRecord JSON written before the CLI rename (`visible_doro_actions`)
// still loads into VisibleDorothyActions and re-serializes under the new key.
func TestStepReviewRecordLegacyVisibleDoroActionsUnmarshal(t *testing.T) {
	raw := []byte(`{"review_id":"rev-legacy","step_id":"s1","task_id":"t1","artifact_version":1,"content_digest":"abc","acceptance_version":1,"review_segment_id":"seg-1","visible_doro_actions":["task.report","segment.seal"],"verdict":"approved"}`)
	var rec StepReviewRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("json.Unmarshal legacy StepReviewRecord: %v", err)
	}
	if len(rec.VisibleDorothyActions) != 2 || rec.VisibleDorothyActions[0] != model.ActionTaskReport || rec.VisibleDorothyActions[1] != model.ActionSegmentSeal {
		t.Fatalf("expected legacy visible_doro_actions preserved, got %+v", rec.VisibleDorothyActions)
	}
	encoded, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("json.Marshal StepReviewRecord: %v", err)
	}
	if !strings.Contains(string(encoded), `"visible_dorothy_actions":["task.report","segment.seal"]`) {
		t.Fatalf("expected new key on re-marshal, got %s", string(encoded))
	}
}

// TestP305_CodexFixes_ReworkRejectsPendingUnreadyAndNonReworkableStates verifies Codex item #5:
// StartWorkflowStepRework strictly refuses Pending steps (preventing bypass of dependency
// readiness & concurrency budget) as well as NeedsVerification, WaitingTakeover, and Completed states.
func TestP305_CodexFixes_ReworkRejectsPendingUnreadyAndNonReworkableStates(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	eng := startP305TestEngine(t, "", &p301MockDriverSpec{canFork: true, loginFingerprint: "fp-claude-acct-a"})
	master := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "master-cli"}
	anchorID := seedP305MainAnchor(t, eng, master, "验证返工入口仅允许从可返工状态进入。")

	wf, execErr := eng.CreateWorkflowPlan(ctx, master, WorkflowPlanRequest{
		Title:             "Rework state gating",
		AnchorMasterMsgID: anchorID,
		WorkspaceDir:      wsDir,
		Budget:            WorkflowBudget{MaxSteps: 4, MaxTotalAttempts: 6, MaxConcurrentBranches: 1, MaxReworkRounds: 2},
		Steps: []WorkflowStepSpec{
			{StepID: "b1", Title: "Branch 1", WorkspaceDir: wsDir, Harness: model.HarnessClaude, Model: "claude-sonnet-4"},
			{StepID: "b2", Title: "Branch 2 (depends on b1)", DependsOn: []string{"b1"}, WorkspaceDir: wsDir, Harness: model.HarnessClaude, Model: "claude-sonnet-4"},
		},
	})
	if execErr != nil {
		t.Fatalf("CreateWorkflowPlan: %v", execErr)
	}

	// Pending step b1 cannot enter rework before initial dispatch.
	if _, err := eng.StartWorkflowStepRework(ctx, master, StartStepReworkRequest{WorkflowID: wf.WorkflowID, StepID: "b1"}); err == nil || err.Code != "step_not_reworkable" {
		t.Fatalf("expected step_not_reworkable on pending b1, got %+v", err)
	}
	// Pending dependent step b2 cannot bypass dependency readiness via rework!
	if _, err := eng.StartWorkflowStepRework(ctx, master, StartStepReworkRequest{WorkflowID: wf.WorkflowID, StepID: "b2"}); err == nil || err.Code != "step_not_reworkable" {
		t.Fatalf("expected step_not_reworkable on pending dependent b2, got %+v", err)
	}

	// Dispatch b1 (fills MaxConcurrentBranches=1); b2 still rejected from rework.
	if _, dErr := eng.DispatchWorkflowStep(ctx, master, DispatchWorkflowStepRequest{WorkflowID: wf.WorkflowID, StepID: "b1"}); dErr != nil {
		t.Fatalf("dispatch b1: %v", dErr)
	}
	if _, err := eng.StartWorkflowStepRework(ctx, master, StartStepReworkRequest{WorkflowID: wf.WorkflowID, StepID: "b2"}); err == nil || err.Code != "step_not_reworkable" {
		t.Fatalf("expected step_not_reworkable on pending b2 while concurrency full, got %+v", err)
	}

	// Disconnect b1 into needs_verification -> rework rejected!
	if _, discErr := eng.HandleWorkflowStepDisconnect(ctx, master, StepDisconnectRequest{
		WorkflowID:     wf.WorkflowID,
		StepID:         "b1",
		ErrorText:      "stream interrupted during external write",
		Dispatched:     true,
		SimulatedFault: true,
		UnknownExternalWrite: &model.PendingExternalOp{
			OpID:      "op-rework-gate-1",
			Action:    "create_pr",
			TargetRef: "repo#pr",
			Status:    model.PendingOpDispatchedUnverified,
		},
	}); discErr != nil {
		t.Fatalf("disconnect b1: %v", discErr)
	}
	if _, err := eng.StartWorkflowStepRework(ctx, master, StartStepReworkRequest{WorkflowID: wf.WorkflowID, StepID: "b1"}); err == nil || err.Code != "needs_verification" {
		t.Fatalf("expected needs_verification on disconnected b1 rework, got %+v", err)
	}

	// Verify write scene -> transitions to waiting_takeover -> rework rejected (must use takeover)!
	if _, vErr := eng.VerifyWorkflowStepWriteScene(ctx, master, StepWriteSceneVerifyRequest{
		WorkflowID: wf.WorkflowID,
		StepID:     "b1",
		ExternalOpVerify: &model.TaskExternalOpVerifyRequest{
			OpID:   "op-rework-gate-1",
			Status: model.PendingOpVerifiedNotCreated,
		},
		MarkLocalProcessStopped: true,
	}); vErr != nil {
		t.Fatalf("verify b1: %v", vErr)
	}
	if _, err := eng.StartWorkflowStepRework(ctx, master, StartStepReworkRequest{WorkflowID: wf.WorkflowID, StepID: "b1"}); err == nil || err.Code != "waiting_takeover" {
		t.Fatalf("expected waiting_takeover on verified-for-takeover b1 rework, got %+v", err)
	}
}
