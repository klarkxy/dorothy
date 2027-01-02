package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
)

// TestP306_V306_EndToEndMultiTaskOverlapWaitReworkTakeoverRestart runs the full
// integrated P3-06 / V3-06 local multi-task ADE acceptance suite on an isolated
// temporary Git repository using the protocol-shaped mock ACP driver (D145-D148, D158).
func TestP306_V306_EndToEndMultiTaskOverlapWaitReworkTakeoverRestart(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	clk := newControllableClock(time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC))

	// 1. Isolated Git repository with master's uncommitted edits + untracked WIP draft.
	repoDir, _ := initP304TempGitRepo(t, map[string]string{
		"ui/selector.go":   "package ui\n\nconst SelectorFixed = false\n",
		"config/loader.go": "package config\n\nconst AtomicSave = false\n",
		"docs/audit.md":    "# Audit Checklist\n- pending\n",
	})
	masterSelectorPath := filepath.Join(repoDir, "ui", "selector.go")
	if err := os.WriteFile(masterSelectorPath, []byte("package ui\n\n// MASTER UNCOMMITTED WIP\nconst SelectorFixed = false\n"), 0o644); err != nil {
		t.Fatalf("write master selector wip: %v", err)
	}
	masterDraftPath := filepath.Join(repoDir, "master_wip.txt")
	if err := os.WriteFile(masterDraftPath, []byte("MASTER PRIVATE UNTRACKED DRAFT\n"), 0o644); err != nil {
		t.Fatalf("write master draft: %v", err)
	}
	_, selectorHashBefore, _, _ := hashFile(masterSelectorPath)
	_, draftHashBefore, _, _ := hashFile(masterDraftPath)

	driver := newP306ProtocolMockDriver()
	eng1 := startP306Engine(t, dataDir, driver, clk)
	closedEng1 := false
	t.Cleanup(func() {
		if !closedEng1 {
			_ = eng1.Close()
		}
	})

	judge := &p305StaticTakeoverJudge{
		decision: DotTakeoverDecision{
			Proceed: true,
			Harness: model.HarnessCodex,
			Model:   "gpt-5.3-codex",
			Reason:  "claude-sonnet-4 quota exhausted; switch branch-b-config to authorized codex/gpt-5.3-codex",
		},
	}
	eng1.SetDotTakeoverJudge(judge)

	master := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "cli-primary-p306"}

	// Seed two deterministic reminders via real HTTP IPC (1 fires under full background load, 1 survives restart).
	ipc1 := eng1.IPCInfo()
	dueResp, dueRaw := p306HTTPDo(t, ipc1.Addr, ipc1.Token, "cli-primary-p306", http.MethodPost, "/v1/reminders", model.ReminderAddRequest{
		Text: "P306 并发期确定性提醒", When: "+5m",
	})
	if dueResp.StatusCode != http.StatusCreated {
		t.Fatalf("create due reminder: %d %s", dueResp.StatusCode, string(dueRaw))
	}
	var dueRem model.Reminder
	if err := json.Unmarshal(dueRaw, &dueRem); err != nil {
		t.Fatalf("unmarshal due reminder: %v", err)
	}
	futResp, futRaw := p306HTTPDo(t, ipc1.Addr, ipc1.Token, "cli-primary-p306", http.MethodPost, "/v1/reminders", model.ReminderAddRequest{
		Text: "P306 重启后保留提醒", When: "+2h",
	})
	if futResp.StatusCode != http.StatusCreated {
		t.Fatalf("create future reminder: %d %s", futResp.StatusCode, string(futRaw))
	}
	var futureRem model.Reminder
	if err := json.Unmarshal(futRaw, &futureRem); err != nil {
		t.Fatalf("unmarshal future reminder: %v", err)
	}

	// Single master instruction on main -> spawns multi-step workflow plan (PublishAuthorized=false).
	anchorID := seedP305MainAnchor(t, eng1, master, "帮我把设置页的模型选择修好，顺便查查保存失败的原因，再补一份回归核对。做完给我看差异，先别提交。")
	wf, wfErr := eng1.CreateWorkflowPlan(ctx, master, WorkflowPlanRequest{
		WorkflowID:          "wf-p306-e2e",
		Title:               "P3-06 Local Multi-Task ADE Acceptance",
		CreateParentTask:    true,
		AnchorMasterMsgID:   anchorID,
		ShouldSplit:         true,
		SplitDecisionReason: "Independent UI, config, and audit tasks benefit from isolated parallel execution",
		WorkspaceDir:        repoDir,
		Constraints:         []string{"do_not_commit", "show_diff_before_publish"},
		PublishAuthorized:   false,
		MaxDepth:            3,
		Budget: WorkflowBudget{
			MaxSteps: 4, MaxTotalAttempts: 10, MaxConcurrentBranches: 3, MaxReworkRounds: 4,
		},
		Steps: []WorkflowStepSpec{
			{
				StepID:                   "branch-a-ui",
				Title:                    "修复设置页模型选择",
				Goal:                     "Fix model selector preserving actual model ID",
				WorkspaceDir:             repoDir,
				WritableTargets:          []string{"ui/selector.go"},
				Harness:                  model.HarnessClaude,
				Model:                    "claude-sonnet-4",
				AcceptanceCriteria:       []string{"ui/selector.go fixed", "unit tests pass"},
				RequireIndependentReview: true,
				ReviewerHarness:          model.HarnessCodex,
				ReviewerModel:            "gpt-5.3-codex",
			},
			{
				StepID:                   "branch-b-config",
				Title:                    "排查配置保存失败",
				Goal:                     "Fix non-atomic config save and add Windows path check",
				WorkspaceDir:             repoDir,
				WritableTargets:          []string{"config/loader.go"},
				Harness:                  model.HarnessClaude,
				Model:                    "claude-sonnet-4",
				AcceptanceCriteria:       []string{"config/loader.go saves atomically", "regression test added"},
				RequireIndependentReview: true,
				ReviewerHarness:          model.HarnessCodex,
				ReviewerModel:            "gpt-5.3-codex",
			},
			{
				StepID:                   "branch-c-audit",
				Title:                    "整理回归核对清单",
				Goal:                     "Keep audit checklist waiting on external signoff across restart",
				WorkspaceDir:             repoDir,
				WritableTargets:          []string{"docs/audit.md"},
				Harness:                  model.HarnessClaude,
				Model:                    "claude-sonnet-4",
				AcceptanceCriteria:       []string{"docs/audit.md updated after signoff"},
				RequireIndependentReview: false,
			},
		},
	})
	if wfErr != nil {
		t.Fatalf("CreateWorkflowPlan: %v", wfErr)
	}

	// Dispatch all 3 branches into distinct isolated Dorothy-owned Git worktrees.
	dispA, errA := eng1.DispatchWorkflowStep(ctx, master, DispatchWorkflowStepRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-a-ui", UseIsolatedWorkCopy: true,
	})
	dispB, errB := eng1.DispatchWorkflowStep(ctx, master, DispatchWorkflowStepRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-b-config", UseIsolatedWorkCopy: true,
	})
	dispC, errC := eng1.DispatchWorkflowStep(ctx, master, DispatchWorkflowStepRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-c-audit", UseIsolatedWorkCopy: true,
	})
	if errA != nil || errB != nil || errC != nil {
		t.Fatalf("dispatch failed: A=%v B=%v C=%v", errA, errB, errC)
	}
	if dispA.WorkCopy.Lease.WorkCopyPath == dispB.WorkCopy.Lease.WorkCopyPath ||
		dispA.WorkCopy.Lease.WorkCopyPath == dispC.WorkCopy.Lease.WorkCopyPath ||
		dispB.WorkCopy.Lease.WorkCopyPath == dispC.WorkCopy.Lease.WorkCopyPath {
		t.Fatalf("expected 3 distinct isolated worktree paths")
	}

	// 2. V3-06 Provable overlapping execution across branch-a-ui and branch-b-config
	//    while branch-c-audit queues and foreground chat + reminder stay responsive!
	releaseA := make(chan struct{})
	releaseB := make(chan struct{})
	enteredA := driver.setRule("OVERLAP_BRANCH_A", p306PromptRule{
		blockCh: releaseA,
		reply:   "RAW_WORKER_A_DEBUG_DUMP_DO_NOT_MERGE_TO_MAIN: ui selector investigated",
	})
	enteredB := driver.setRule("OVERLAP_BRANCH_B", p306PromptRule{
		blockCh: releaseB,
		reply:   "branch-b initial analysis complete",
	})
	enteredC := driver.setRule("QUEUED_BRANCH_C", p306PromptRule{
		reply: "branch-c prepared audit draft",
	})
	driver.setRule("FG_CHAT_UNDER_LOAD", p306PromptRule{
		reply: "前台已立即响应，两项后台任务正在独立工作树中并行。",
	})

	subA, err := eng1.SubmitSegmentTurn(ctx, SegmentTurnSubmitRequest{
		QueueID: "p306-q-a", SegmentID: dispA.Step.ActiveSegmentID, Prompt: "OVERLAP_BRANCH_A: fix selector",
	})
	if err != nil {
		t.Fatalf("SubmitSegmentTurn A: %v", err)
	}
	subB, err := eng1.SubmitSegmentTurn(ctx, SegmentTurnSubmitRequest{
		QueueID: "p306-q-b", SegmentID: dispB.Step.ActiveSegmentID, Prompt: "OVERLAP_BRANCH_B: diagnose config save",
	})
	if err != nil {
		t.Fatalf("SubmitSegmentTurn B: %v", err)
	}

	waitForSignal(t, enteredA, "branch-a-ui entering overlap window")
	waitForSignal(t, enteredB, "branch-b-config entering overlap window")
	time.Sleep(35 * time.Millisecond)

	snapBusy := eng1.ConcurrencySnapshot()
	if snapBusy.BackgroundActive != 2 || snapBusy.Metrics.PeakBackgroundActiveTurns < 2 {
		t.Fatalf("expected 2/2 concurrent background turns, got active=%d peak=%d",
			snapBusy.BackgroundActive, snapBusy.Metrics.PeakBackgroundActiveTurns)
	}

	cQueuedCh := make(chan QueuedTurnInfo, 1)
	subC, err := eng1.SubmitSegmentTurn(ctx, SegmentTurnSubmitRequest{
		QueueID:   "p306-q-c",
		SegmentID: dispC.Step.ActiveSegmentID,
		Prompt:    "QUEUED_BRANCH_C: prepare audit",
		OnQueued: func(qi QueuedTurnInfo) {
			select {
			case cQueuedCh <- qi:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("SubmitSegmentTurn C: %v", err)
	}
	select {
	case qi := <-cQueuedCh:
		if qi.WaitReason != WaitReasonBackgroundSlotsFull {
			t.Fatalf("expected branch-c queued with background_slots_full, got %s", qi.WaitReason)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for branch-c queued notification")
	}

	// Foreground turn under 2/2 full background load -> measure first-response latency.
	mainSeg, _, err := eng1.store.ResolveSegmentOrRef("main")
	if err != nil {
		t.Fatalf("resolve main: %v", err)
	}
	fgStart := time.Now()
	subFG, err := eng1.SubmitSegmentTurn(ctx, SegmentTurnSubmitRequest{
		QueueID: "p306-q-fg", SegmentID: mainSeg.SegmentID, Prompt: "FG_CHAT_UNDER_LOAD: 现在进度如何？",
	})
	if err != nil {
		t.Fatalf("SubmitSegmentTurn FG: %v", err)
	}
	if _, err := subFG.Wait(ctx); err != nil {
		t.Fatalf("foreground turn failed under background load: %v", err)
	}
	fgLatencyMs := time.Since(fgStart).Milliseconds()

	// Deterministic reminder fires under full background load with ZERO extra ACP prompts.
	wakesBeforeRem := driver.totalPrompts.Load()
	clk.Advance(6 * time.Minute)
	eng1.checkDueReminders(ctx, clk.Now())
	if driver.totalPrompts.Load() != wakesBeforeRem {
		t.Fatalf("deterministic reminder must invoke 0 ACP wakes, got delta=%d", driver.totalPrompts.Load()-wakesBeforeRem)
	}
	triggersBeforeRestart, err := eng1.store.ListReminderTriggers(dueRem.ID, false)
	if err != nil || len(triggersBeforeRestart) != 1 {
		t.Fatalf("expected exactly 1 reminder trigger for %s, got %d (err=%v)", dueRem.ID, len(triggersBeforeRestart), err)
	}

	// Release both overlapping background tasks and prove strict execution overlap!
	close(releaseA)
	close(releaseB)
	if _, err := subA.Wait(ctx); err != nil {
		t.Fatalf("branch-a turn failed: %v", err)
	}
	if _, err := subB.Wait(ctx); err != nil {
		t.Fatalf("branch-b turn failed: %v", err)
	}
	waitForSignal(t, enteredC, "queued branch-c launching after slot freed")
	if _, err := subC.Wait(ctx); err != nil {
		t.Fatalf("branch-c turn failed: %v", err)
	}

	winA, okA := driver.windowByTag("OVERLAP_BRANCH_A")
	winB, okB := driver.windowByTag("OVERLAP_BRANCH_B")
	if !okA || !okB {
		t.Fatalf("missing execution windows: okA=%v okB=%v", okA, okB)
	}
	overlapStart := winA.StartedAt
	if winB.StartedAt.After(overlapStart) {
		overlapStart = winB.StartedAt
	}
	overlapEnd := winA.FinishedAt
	if winB.FinishedAt.Before(overlapEnd) {
		overlapEnd = winB.FinishedAt
	}
	overlapDur := overlapEnd.Sub(overlapStart)
	if overlapDur <= 0 {
		t.Fatalf("V3-06 FAILED: expected provable overlap between branch-a and branch-b, got A=[%v,%v] B=[%v,%v]",
			winA.StartedAt, winA.FinishedAt, winB.StartedAt, winB.FinishedAt)
	}

	// 3. Mid-flight Wait-Ticket Yield / Resume + Duplicate Delivery + Cancelled Wait!
	var regWaitB model.WaitTicketRegisterResponse
	driver.setRule("WAIT_YIELD_B", p306PromptRule{
		onPrompt: func(pCtx context.Context, _ acpclient.StartOptions, _, _ string) (string, error) {
			var wErr error
			regWaitB, wErr = eng1.RegisterAndYieldWait(pCtx, model.WaitTicketRegisterRequest{
				TaskID:                dispB.Step.TaskID,
				AttemptID:             dispB.Step.ActiveAttemptID,
				SegmentID:             dispB.Step.ActiveSegmentID,
				TargetKind:            model.WaitTargetExternalCheck,
				TargetRef:             "ci/config-save-test",
				ExpectedTargetVersion: "rev-b1",
				DeadlineAt:            clk.Now().Add(30 * time.Minute),
				Condition: model.WaitWakeupCondition{
					Kind: model.WaitTargetExternalCheck, ExpectedStatus: "passed", Summary: "await CI repro matrix",
				},
				ResponsibilityNote:   "Resume branch-b-config after CI matrix passes",
				ResumePromptTemplate: "RESUME_WAIT_B ticket={{ticket_id}} outcome={{outcome}}",
			}, nil)
			if wErr != nil {
				return "", wErr
			}
			return "", ErrTurnYielded
		},
	})
	resumedBCh := driver.setRule("RESUME_WAIT_B", p306PromptRule{reply: "branch-b resumed cleanly after wait ticket"})

	subYieldB, err := eng1.SubmitSegmentTurn(ctx, SegmentTurnSubmitRequest{
		QueueID: "p306-q-b-yield", SegmentID: dispB.Step.ActiveSegmentID, Prompt: "WAIT_YIELD_B: register wait and yield slot",
	})
	if err != nil {
		t.Fatalf("SubmitSegmentTurn yield B: %v", err)
	}
	if _, yieldErr := subYieldB.Wait(ctx); !errors.Is(yieldErr, ErrTurnYielded) {
		t.Fatalf("expected ErrTurnYielded for branch-b wait yield, got %v", yieldErr)
	}
	if regWaitB.Ticket.TicketID == "" {
		t.Fatal("expected registered wait ticket ID for branch-b")
	}

	deliv1, err := eng1.DeliverWaitResult(ctx, model.WaitResultDelivery{
		TicketID: regWaitB.Ticket.TicketID, ReceiptID: "deliv-b-1", TargetKind: model.WaitTargetExternalCheck,
		TargetRef: "ci/config-save-test", TargetVersion: "rev-b1", Status: "passed", Summary: "repro confirmed",
	})
	if err != nil || !deliv1.Accepted {
		t.Fatalf("DeliverWaitResult #1 failed: err=%v resp=%+v", err, deliv1)
	}
	waitForSignal(t, resumedBCh, "branch-b wait ticket resume")
	if _, err := eng1.AwaitWaitTicketResume(ctx, regWaitB.Ticket.TicketID); err != nil {
		t.Fatalf("AwaitWaitTicketResume B: %v", err)
	}
	deliv2, err := eng1.DeliverWaitResult(ctx, model.WaitResultDelivery{
		TicketID: regWaitB.Ticket.TicketID, ReceiptID: "deliv-b-2-dup", TargetKind: model.WaitTargetExternalCheck,
		TargetRef: "ci/config-save-test", TargetVersion: "rev-b1", Status: "passed", Summary: "duplicate webhook",
	})
	if err != nil || deliv2.TriggeredWakeup {
		t.Fatalf("duplicate wait delivery must NOT trigger second wake: err=%v resp=%+v", err, deliv2)
	}

	pendingWaitCResp, err := eng1.RegisterAndYieldWait(ctx, model.WaitTicketRegisterRequest{
		TaskID: dispC.Step.TaskID, AttemptID: dispC.Step.ActiveAttemptID, SegmentID: dispC.Step.ActiveSegmentID,
		TargetKind: model.WaitTargetExternalCheck, TargetRef: "qa/signoff-checklist", ExpectedTargetVersion: "audit-v1",
		DeadlineAt:         clk.Now().Add(2 * time.Hour),
		Condition:          model.WaitWakeupCondition{Kind: model.WaitTargetExternalCheck, ExpectedStatus: "approved", Summary: "await QA signoff"},
		ResponsibilityNote: "Finalize docs/audit.md after QA signoff", ResumePromptTemplate: "RESUME_WAIT_C ticket={{ticket_id}}",
	}, nil)
	if err != nil {
		t.Fatalf("RegisterAndYieldWait C pending: %v", err)
	}
	pendingWaitC := pendingWaitCResp.Ticket
	cancelledWaitCResp, err := eng1.RegisterAndYieldWait(ctx, model.WaitTicketRegisterRequest{
		TaskID: dispC.Step.TaskID, AttemptID: dispC.Step.ActiveAttemptID, SegmentID: dispC.Step.ActiveSegmentID,
		TargetKind: model.WaitTargetExternalCheck, TargetRef: "qa/obsolete-gate", ExpectedTargetVersion: "audit-v0",
		DeadlineAt:         clk.Now().Add(2 * time.Hour),
		Condition:          model.WaitWakeupCondition{Kind: model.WaitTargetExternalCheck, ExpectedStatus: "approved", Summary: "obsolete gate"},
		ResponsibilityNote: "Obsolete wait ticket",
	}, nil)
	if err != nil {
		t.Fatalf("RegisterAndYieldWait C cancel: %v", err)
	}
	cancelledWaitC := cancelledWaitCResp.Ticket
	if _, err := eng1.CancelWaitTicket(cancelledWaitC.TicketID, "obsolete_before_restart"); err != nil {
		t.Fatalf("CancelWaitTicket C: %v", err)
	}

	// 4. Branch A completes cleanly on v1 -> independent review -> accept & merge to main (unpublished).
	var managedWrites []string
	var artifactLocations []string
	wPathA, wErr := eng1.WriteManagedFile(ManagedWriteRequest{
		LeaseID: dispA.WorkCopy.Lease.LeaseID, SegmentID: dispA.Step.ActiveSegmentID,
		AttemptID: dispA.Step.ActiveAttemptID, TargetPath: "ui/selector.go",
		Content: []byte("package ui\n\nconst SelectorFixed = true\n"),
	})
	if wErr != nil {
		t.Fatalf("WriteManagedFile branch-a: %v", wErr)
	}
	managedWrites = append(managedWrites, "branch-a-ui:"+filepath.Base(wPathA))
	artA, aErr := eng1.SubmitWorkflowStepArtifact(ctx, master, SubmitStepArtifactRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-a-ui", Summary: "Settings model selector fixed cleanly on v1",
		TestsPassed:   true,
		TestEvidence:  []model.WorkCopyTestEvidence{{Command: "go test ./internal/ui/...", Passed: true, Summary: "PASS v1"}},
		ResidualRisks: []string{"real desktop WebView rendering 待实测"},
	})
	if aErr != nil {
		t.Fatalf("SubmitWorkflowStepArtifact A: %v", aErr)
	}
	artifactLocations = append(artifactLocations, fmt.Sprintf("branch-a-ui:v%d:%s", artA.Version, dispA.WorkCopy.Lease.WorkCopyPath))
	revA, rErrA := eng1.StartIndependentStepReview(ctx, master, StartIndependentReviewRequest{WorkflowID: wf.WorkflowID, StepID: "branch-a-ui"})
	if rErrA != nil {
		t.Fatalf("StartIndependentStepReview A: %v", rErrA)
	}
	if _, vErr := eng1.SubmitIndependentReviewVerdict(ctx, master, SubmitReviewVerdictRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-a-ui", ReviewID: revA.Review.ReviewID,
		Verdict: ReviewVerdictApproved, Summary: "Branch A v1 verified", ChecksVerified: []string{"ui selector unit tests"},
	}); vErr != nil {
		t.Fatalf("verdict A: %v", vErr)
	}
	accA, accErrA := eng1.AcceptAndMergeWorkflowStep(ctx, master, AcceptStepRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-a-ui", ExpectedArtifactVersion: 1, ReviewID: revA.Review.ReviewID,
	})
	if accErrA != nil || accA.PublishAuthorized {
		t.Fatalf("AcceptAndMerge branch-a failed: err=%v pub=%v", accErrA, accA.PublishAuthorized)
	}

	// 5. Branch B: v1 -> Review Rejection -> Rework (Attempt #2) -> Disconnect + Write-Scene Verify ->
	//    Cross-Harness Takeover onto codex/gpt-5.3-codex (Attempt #3) -> v2 Approved ->
	//    Second same-machine CLI updates acceptance criteria via HTTP IPC (invalidating v2 approval!).
	wPathB1, wErr := eng1.WriteManagedFile(ManagedWriteRequest{
		LeaseID: dispB.WorkCopy.Lease.LeaseID, SegmentID: dispB.Step.ActiveSegmentID,
		AttemptID: dispB.Step.ActiveAttemptID, TargetPath: "config/loader.go",
		Content: []byte("package config\n\nconst AtomicSave = true // v1 missing temp rename\n"),
	})
	if wErr != nil {
		t.Fatalf("WriteManagedFile branch-b v1: %v", wErr)
	}
	managedWrites = append(managedWrites, "branch-b-config:v1:"+filepath.Base(wPathB1))
	if _, aErr := eng1.SubmitWorkflowStepArtifact(ctx, master, SubmitStepArtifactRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-b-config", Summary: "Config save v1", TestsPassed: true,
	}); aErr != nil {
		t.Fatalf("submit branch-b v1: %v", aErr)
	}
	revB1, rErrB1 := eng1.StartIndependentStepReview(ctx, master, StartIndependentReviewRequest{WorkflowID: wf.WorkflowID, StepID: "branch-b-config"})
	if rErrB1 != nil {
		t.Fatalf("review branch-b v1: %v", rErrB1)
	}
	if _, vErr := eng1.SubmitIndependentReviewVerdict(ctx, master, SubmitReviewVerdictRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-b-config", ReviewID: revB1.Review.ReviewID,
		Verdict: ReviewVerdictChangesRequested, Summary: "non-atomic write; needs temp rename", Findings: []string{"temp rename required"},
	}); vErr != nil {
		t.Fatalf("reject branch-b v1: %v", vErr)
	}
	if _, rwErr := eng1.StartWorkflowStepRework(ctx, master, StartStepReworkRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-b-config", ReviewID: revB1.Review.ReviewID,
	}); rwErr != nil {
		t.Fatalf("rework branch-b: %v", rwErr)
	}

	if _, dErr := eng1.HandleWorkflowStepDisconnect(ctx, master, StepDisconnectRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-b-config",
		ErrorText: "harness claude disconnected mid-flight: insufficient_quota", MarkWorkCopyLost: true, SimulatedFault: true,
	}); dErr != nil {
		t.Fatalf("disconnect branch-b: %v", dErr)
	}
	if _, vErr := eng1.VerifyWorkflowStepWriteScene(ctx, master, StepWriteSceneVerifyRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-b-config",
		VerifyWorkCopy: true, WorkCopyResolution: "verified_clean_local_tree", MarkLocalProcessStopped: true,
	}); vErr != nil {
		t.Fatalf("verify write scene branch-b: %v", vErr)
	}
	toRes, toErr := eng1.TakeoverWorkflowStepCrossHarness(ctx, master, StepCrossHarnessTakeoverRequest{
		WorkflowID:           wf.WorkflowID,
		StepID:               "branch-b-config",
		PrepareFreshWorkCopy: true,
		Takeover: model.TaskTakeoverRequest{
			CandidateCombos: []model.HarnessModelCombo{
				{Harness: model.HarnessGemini, Model: "gemini-manual-only"},
				{Harness: model.HarnessCodex, Model: "gpt-5.3-codex"},
			},
			LoginEnvFingerprint: "fp-p306-codex",
			Reason:              "codex takes over after claude quota disconnect",
		},
	})
	if toErr != nil || !toRes.Takeover.TakenOver || toRes.Step.Harness != model.HarnessCodex {
		t.Fatalf("cross-harness takeover failed: err=%v res=%+v", toErr, toRes)
	}
	if mainH, mainM := eng1.inspectMainHarnessModel(); mainH != model.HarnessClaude || mainM != "claude-sonnet-4" {
		t.Fatalf("main harness/model must remain unchanged after takeover, got %s/%s", mainH, mainM)
	}
	if _, turnErr := eng1.ExecuteSegmentTurn(ctx, toRes.Step.ActiveSegmentID, "codex takeover turn: implement atomic config save"); turnErr != nil {
		t.Fatalf("codex takeover segment turn failed: %v", turnErr)
	}

	wPathB2, wErr := eng1.WriteManagedFile(ManagedWriteRequest{
		LeaseID: toRes.Step.WorkCopyLeaseID, SegmentID: toRes.Step.ActiveSegmentID,
		AttemptID: toRes.Step.ActiveAttemptID, TargetPath: "config/loader.go",
		Content: []byte("package config\n\nconst AtomicSave = true\nconst TempRename = true\n"),
	})
	if wErr != nil {
		t.Fatalf("WriteManagedFile branch-b v2: %v", wErr)
	}
	managedWrites = append(managedWrites, "branch-b-config:v2:"+filepath.Base(wPathB2))
	artB2, aErr := eng1.SubmitWorkflowStepArtifact(ctx, master, SubmitStepArtifactRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-b-config", Summary: "Atomic config save v2 via codex", TestsPassed: true,
	})
	if aErr != nil {
		t.Fatalf("submit branch-b v2: %v", aErr)
	}
	revB2, rErrB2 := eng1.StartIndependentStepReview(ctx, master, StartIndependentReviewRequest{WorkflowID: wf.WorkflowID, StepID: "branch-b-config"})
	if rErrB2 != nil {
		t.Fatalf("review branch-b v2: %v", rErrB2)
	}
	if _, vErr := eng1.SubmitIndependentReviewVerdict(ctx, master, SubmitReviewVerdictRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-b-config", ReviewID: revB2.Review.ReviewID,
		Verdict: ReviewVerdictApproved, Summary: "v2 approved before criteria update",
	}); vErr != nil {
		t.Fatalf("approve branch-b v2: %v", vErr)
	}

	// Second same-machine CLI modifies acceptance criteria over real localhost HTTP IPC!
	cli2Resp, cli2Raw := p306HTTPDo(t, ipc1.Addr, ipc1.Token, "cli-secondary-p306", http.MethodPost,
		"/v1/workflows/"+wf.WorkflowID+"/acceptance", UpdateStepAcceptanceRequest{
			WorkflowID: wf.WorkflowID,
			StepID:     "branch-b-config",
			AcceptanceCriteria: []string{
				"config/loader.go saves atomically",
				"regression test added",
				"windows path atomic rename verified",
			},
			Reason: "second CLI added Windows rename verification criterion",
		})
	if cli2Resp.StatusCode != http.StatusOK {
		t.Fatalf("second CLI acceptance update failed: status=%d body=%s", cli2Resp.StatusCode, string(cli2Raw))
	}
	if _, accErr := eng1.AcceptAndMergeWorkflowStep(ctx, master, AcceptStepRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-b-config", ReviewID: revB2.Review.ReviewID,
	}); accErr == nil || accErr.Code != "stale_review_approval" {
		t.Fatalf("expected stale_review_approval after second CLI criteria update, got %+v", accErr)
	}

	snapPreStop := eng1.ConcurrencySnapshot()
	assertP303NoSlotLeaks(t, eng1)

	// 6. Disconnect simulated client & RESTART CORE on the exact same dataDir!
	if err := eng1.Close(); err != nil {
		t.Fatalf("Close eng1: %v", err)
	}
	closedEng1 = true

	eng2 := startP306Engine(t, dataDir, driver, clk)
	defer func() { _ = eng2.Close() }()
	eng2.SetDotTakeoverJudge(judge)

	// Re-run reminder scan right after restart -> zero duplicate triggers for dueRem, futureRem intact!
	eng2.checkDueReminders(ctx, clk.Now())
	triggersAfterRestart, err := eng2.store.ListReminderTriggers(dueRem.ID, false)
	if err != nil || len(triggersAfterRestart) != 1 {
		t.Fatalf("duplicate reminder trigger detected across restart: got %d (err=%v)", len(triggersAfterRestart), err)
	}
	allRems, err := eng2.store.ListReminders(false)
	if err != nil || !slices.ContainsFunc(allRems, func(r model.Reminder) bool { return r.ID == futureRem.ID }) {
		t.Fatalf("future reminder %s missing after restart (count=%d err=%v)", futureRem.ID, len(allRems), err)
	}

	// Verify authoritative chat (main segment Markdown) & workflow inspection match EXACTLY!
	mainAfter, _, err := eng2.store.ResolveSegmentOrRef("main")
	if err != nil {
		t.Fatalf("resolve main after restart: %v", err)
	}
	_, mainMsgs, _, err := eng2.segDocs.ReadSegmentDoc(mainAfter.SegmentID)
	if err != nil {
		t.Fatalf("read main segment doc after restart: %v", err)
	}
	var mainJoined strings.Builder
	for _, m := range mainMsgs {
		mainJoined.WriteString(m.Text)
		mainJoined.WriteByte('\n')
	}
	mainText := mainJoined.String()
	if strings.Contains(mainText, "RAW_WORKER_A_DEBUG_DUMP_DO_NOT_MERGE_TO_MAIN") {
		t.Fatal("mainline leaked raw intermediate worker A debug output")
	}
	if !strings.Contains(mainText, "Source Segment Ref: "+dispA.Step.ActiveSegmentID) ||
		!strings.Contains(mainText, "pending_master_authorization") {
		t.Fatalf("mainline missing authoritative branch-a handoff across restart:\n%s", mainText)
	}

	inspAfter, err := eng2.InspectWorkflow(wf.WorkflowID)
	if err != nil {
		t.Fatalf("InspectWorkflow after restart: %v", err)
	}
	if inspAfter.Plan.PublishAuthorized {
		t.Fatal("PublishAuthorized must stay false across restart")
	}
	var stepAAfter, stepBAfter, stepCAfter *WorkflowStepState
	for _, st := range inspAfter.Plan.Steps {
		switch st.StepID {
		case "branch-a-ui":
			stepAAfter = st
		case "branch-b-config":
			stepBAfter = st
		case "branch-c-audit":
			stepCAfter = st
		}
	}
	if stepAAfter == nil || stepBAfter == nil || stepCAfter == nil {
		t.Fatalf("missing workflow steps after restart")
	}
	if stepAAfter.Status != StepStatusCompleted || stepAAfter.ExecutionCount != 1 {
		t.Fatalf("branch-a must stay completed with 1 execution after restart, got %+v", stepAAfter)
	}
	if stepBAfter.Harness != model.HarnessCodex || stepBAfter.Model != "gpt-5.3-codex" ||
		stepBAfter.AcceptanceVersion != 2 || !slices.Contains(stepBAfter.AcceptanceCriteria, "windows path atomic rename verified") {
		t.Fatalf("unfinished branch-b lost owner/criteria across restart: %+v", stepBAfter)
	}
	if stepCAfter.Status == StepStatusCompleted || stepCAfter.ActiveSegmentID == "" {
		t.Fatalf("unfinished branch-c lost active owner/segment across restart: %+v", stepCAfter)
	}

	// Verify authorizations (harness policies including manual-only gemini) survived restart intact!
	polGemini, okPol := eng2.getConfig().HarnessPolicies[string(model.HarnessGemini)]
	if !okPol || polGemini.Models["gemini-manual-only"].AllowAutonomous == nil || *polGemini.Models["gemini-manual-only"].AllowAutonomous {
		t.Fatalf("expected gemini-manual-only AllowAutonomous=false preserved across restart, got %+v", polGemini)
	}

	// Verify wait tickets across restart: active wt-c-pending intact (armed) with next step, cancelled wt-c-cancelled NOT resurfaced!
	wtPendingAfter, okPend, err := eng2.GetWaitTicket(pendingWaitC.TicketID)
	if err != nil || !okPend || wtPendingAfter.Status != model.WaitTicketStatusArmed ||
		wtPendingAfter.ResponsibilityNote != "Finalize docs/audit.md after QA signoff" ||
		wtPendingAfter.TargetRef != "qa/signoff-checklist" {
		t.Fatalf("expected active wait ticket %s armed with next step after restart, got ok=%v ticket=%+v err=%v",
			pendingWaitC.TicketID, okPend, wtPendingAfter, err)
	}
	wtCancAfter, okCanc, err := eng2.GetWaitTicket(cancelledWaitC.TicketID)
	if err != nil || !okCanc || wtCancAfter.Status != model.WaitTicketStatusCancelled {
		t.Fatalf("cancelled wait ticket resurfaced after restart: ok=%v status=%s err=%v", okCanc, wtCancAfter.Status, err)
	}
	// Late delivery to cancelled wait ticket after restart must NOT wake anything!
	lateCancDeliv, err := eng2.DeliverWaitResult(ctx, model.WaitResultDelivery{
		TicketID: cancelledWaitC.TicketID, ReceiptID: "late-after-restart", TargetKind: model.WaitTargetExternalCheck,
		TargetRef: "qa/obsolete-gate", TargetVersion: "audit-v0", Status: "approved", Summary: "late obsolete signal",
	})
	if err != nil || lateCancDeliv.TriggeredWakeup {
		t.Fatalf("late delivery to cancelled wait ticket must not wake: err=%v resp=%+v", err, lateCancDeliv)
	}

	// Complete branch-b-config v3 after restart -> independent review approves v3 -> accept & merge!
	rwB3, rwErr := eng2.StartWorkflowStepRework(ctx, master, StartStepReworkRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-b-config", ReworkInstructions: "verify windows atomic rename",
	})
	if rwErr != nil {
		t.Fatalf("StartWorkflowStepRework v3 after restart: %v", rwErr)
	}
	if rwB3.Step.TaskID != dispB.Step.TaskID {
		t.Fatalf("branch-b must remain ONE ManagedTask across rework & restart: want %s got %s", dispB.Step.TaskID, rwB3.Step.TaskID)
	}
	wPathB3, wErr := eng2.WriteManagedFile(ManagedWriteRequest{
		LeaseID: rwB3.Step.WorkCopyLeaseID, SegmentID: rwB3.Step.ActiveSegmentID,
		AttemptID: rwB3.Step.ActiveAttemptID, TargetPath: "config/loader.go",
		Content: []byte("package config\n\nconst AtomicSave = true\nconst WindowsRenameVerified = true\n"),
	})
	if wErr != nil {
		t.Fatalf("WriteManagedFile branch-b v3: %v", wErr)
	}
	managedWrites = append(managedWrites, "branch-b-config:v3:"+filepath.Base(wPathB3))
	artB3, aErr := eng2.SubmitWorkflowStepArtifact(ctx, master, SubmitStepArtifactRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-b-config",
		Summary: "Atomic config save + Windows rename verified v3", TestsPassed: true,
		TestEvidence: []model.WorkCopyTestEvidence{{Command: "go test ./internal/core/...", Passed: true, Summary: "PASS v3"}},
	})
	if aErr != nil || artB3.Version != 3 || artB3.ContentDigest == artB2.ContentDigest {
		t.Fatalf("submit branch-b v3 failed: err=%v v=%d", aErr, artB3.Version)
	}
	artifactLocations = append(artifactLocations, fmt.Sprintf("branch-b-config:v%d:%s", artB3.Version, rwB3.Step.WorkCopyLeaseID))
	revB3, rErrB3 := eng2.StartIndependentStepReview(ctx, master, StartIndependentReviewRequest{WorkflowID: wf.WorkflowID, StepID: "branch-b-config"})
	if rErrB3 != nil {
		t.Fatalf("review branch-b v3: %v", rErrB3)
	}
	if _, vErr := eng2.SubmitIndependentReviewVerdict(ctx, master, SubmitReviewVerdictRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-b-config", ReviewID: revB3.Review.ReviewID,
		Verdict: ReviewVerdictApproved, Summary: "v3 satisfies all updated criteria",
	}); vErr != nil {
		t.Fatalf("approve branch-b v3: %v", vErr)
	}
	if _, accErr := eng2.AcceptAndMergeWorkflowStep(ctx, master, AcceptStepRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-b-config", ExpectedArtifactVersion: 3, ReviewID: revB3.Review.ReviewID,
	}); accErr != nil {
		t.Fatalf("accept branch-b v3: %v", accErr)
	}

	// Verify master's uncommitted WIP files remained byte-for-byte untouched!
	_, selectorHashAfter, _, _ := hashFile(masterSelectorPath)
	_, draftHashAfter, _, _ := hashFile(masterDraftPath)
	if selectorHashBefore != selectorHashAfter || draftHashBefore != draftHashAfter {
		t.Fatalf("master uncommitted WIP modified! selector %s->%s draft %s->%s",
			selectorHashBefore, selectorHashAfter, draftHashBefore, draftHashAfter)
	}

	snapPostRestart := eng2.ConcurrencySnapshot()
	assertP303NoSlotLeaks(t, eng2)
	wtCounters, err := eng2.WaitTicketCounters()
	if err != nil {
		t.Fatalf("WaitTicketCounters: %v", err)
	}

	metrics := p306AcceptanceMetrics{
		MockDriverVersion:         p306MockDriverVersion,
		TaskModelSamples:          driver.modelSamples(),
		OverlapTaskA:              winA,
		OverlapTaskB:              winB,
		OverlapDurationMs:         float64(overlapDur.Microseconds()) / 1000.0,
		Overlapped:                overlapDur > 0,
		PeakBackgroundActive:      snapPreStop.Metrics.PeakBackgroundActiveTurns,
		PeakTotalActive:           snapPreStop.Metrics.PeakTotalActiveTurns,
		PeakResidentProcesses:     snapPreStop.Metrics.PeakResidentProcesses,
		SlotsAcquiredBeforeStop:   snapPreStop.Metrics.TotalAcquired,
		SlotsReleasedBeforeStop:   snapPreStop.Metrics.TotalReleased,
		SlotsReleasedByYield:      snapPreStop.Metrics.ReleasedByYield,
		SlotsLeakedBeforeStop:     int64(snapPreStop.Metrics.TotalAcquired - snapPreStop.Metrics.TotalReleased),
		SlotsLeakedAfterRestart:   int64(snapPostRestart.Metrics.TotalAcquired - snapPostRestart.Metrics.TotalReleased),
		ForegroundFirstResponseMs: fgLatencyMs,
		TotalACPWakes:             driver.totalPrompts.Load(),
		WaitTickets:               wtCounters,
		ReminderTriggers:          len(triggersAfterRestart),
		ManagedWrites:             managedWrites,
		ArtifactLocations:         append(artifactLocations, mainAfter.MarkdownPath),
		PublishAuthorized:         inspAfter.Plan.PublishAuthorized,
		D158PendingRealChecks: []string{
			"real_acp_two_task_overlap:待实测",
			"real_desktop_close_reopen_presentation:待实测",
			"real_multi_harness_login_isolation:待实测",
			"real_hardware_concurrency_capacity_and_perf:待实测",
		},
	}
	rawMetrics, _ := json.MarshalIndent(metrics, "", "  ")
	t.Logf("P3-06 V3-06 Acceptance Metrics:\n%s", string(rawMetrics))
}

// TestP306_V306_ConcurrencyHonestySingleHarnessCapSharedLoginAndCancelRace verifies
// V3-06's explicit non-claims & recovery boundaries:
//   - Single-harness cap=1 serializes same-harness tasks with harness_concurrency_cap.
//   - Shared-login aliases are disclosed via SharedLoginWith (never claimed isolated).
//   - Cancelling a queued turn leaves zero spurious launches and zero slot leaks.
func TestP306_V306_ConcurrencyHonestySingleHarnessCapSharedLoginAndCancelRace(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	clk := newControllableClock(time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC))
	driver := newP306ProtocolMockDriver()

	eng := startP306Engine(t, dataDir, driver, clk)
	eng.SetHarnessMaxActiveTurns(model.HarnessClaude, 1)

	seg1 := forkBackgroundTaskSegment(t, eng, "p306-ser-1", model.HarnessClaude, "claude-sonnet-4")
	seg2 := forkBackgroundTaskSegment(t, eng, "p306-ser-2", model.HarnessClaude, "claude-sonnet-4")
	seg3 := forkBackgroundTaskSegment(t, eng, "p306-ser-3", model.HarnessClaude, "claude-sonnet-4")

	release1 := make(chan struct{})
	entered1 := driver.setRule("SERIAL_TASK_1", p306PromptRule{blockCh: release1, reply: "ser-1-done"})
	driver.setRule("SERIAL_TASK_2", p306PromptRule{reply: "ser-2-done"})
	driver.setRule("SERIAL_TASK_3_CANCEL", p306PromptRule{reply: "must-never-launch"})

	sub1, err := eng.SubmitSegmentTurn(ctx, SegmentTurnSubmitRequest{
		QueueID: "ser-q-1", SegmentID: seg1.SegmentID, Prompt: "SERIAL_TASK_1",
	})
	if err != nil {
		t.Fatalf("submit serial 1: %v", err)
	}
	waitForSignal(t, entered1, "serial task 1 running")

	q2Ch := make(chan QueuedTurnInfo, 1)
	sub2, err := eng.SubmitSegmentTurn(ctx, SegmentTurnSubmitRequest{
		QueueID: "ser-q-2", SegmentID: seg2.SegmentID, Prompt: "SERIAL_TASK_2",
		OnQueued: func(qi QueuedTurnInfo) {
			select {
			case q2Ch <- qi:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("submit serial 2: %v", err)
	}
	select {
	case qi := <-q2Ch:
		if qi.WaitReason != WaitReasonHarnessConcurrencyCap {
			t.Fatalf("expected harness_concurrency_cap when single harness cap=1, got %s", qi.WaitReason)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for harness_concurrency_cap queue event")
	}

	sub3, err := eng.SubmitSegmentTurn(ctx, SegmentTurnSubmitRequest{
		QueueID: "ser-q-3", SegmentID: seg3.SegmentID, Prompt: "SERIAL_TASK_3_CANCEL",
	})
	if err != nil {
		t.Fatalf("submit serial 3: %v", err)
	}
	if !eng.CancelQueuedTurn("ser-q-3") {
		t.Fatal("expected ser-q-3 to be cancelled while queued")
	}
	if _, err := sub3.Wait(ctx); !errors.Is(err, ErrTurnQueueCancelled) {
		t.Fatalf("expected ErrTurnQueueCancelled for ser-q-3, got %v", err)
	}

	close(release1)
	if _, err := sub1.Wait(ctx); err != nil {
		t.Fatalf("serial 1 failed: %v", err)
	}
	if _, err := sub2.Wait(ctx); err != nil {
		t.Fatalf("serial 2 failed: %v", err)
	}

	w1, _ := driver.windowByTag("SERIAL_TASK_1")
	w2, _ := driver.windowByTag("SERIAL_TASK_2")
	if w2.StartedAt.Before(w1.FinishedAt) {
		t.Fatalf("single-harness cap=1 must serialize execution, got w1.End=%v > w2.Start=%v", w1.FinishedAt, w2.StartedAt)
	}
	if _, ran := driver.windowByTag("SERIAL_TASK_3_CANCEL"); ran {
		t.Fatal("cancelled queued task 3 must never execute")
	}
	assertP303NoSlotLeaks(t, eng)
	_ = eng.Close()

	// Verify shared-login aliases are disclosed honestly via SharedLoginWith (never claimed isolated).
	aliasDir := t.TempDir()
	cfg := model.DefaultConfig(aliasDir)
	cfg.Dream.Enabled = false
	cfg.CustomAgents = []model.CustomAgentConfig{
		{ID: "alias-a", Name: "Alias A", Command: "/opt/bin/shared-cli"},
		{ID: "alias-b", Name: "Alias B", Command: "/opt/bin/shared-cli"},
		{ID: "alias-iso", Name: "Alias Isolated", Command: "/opt/bin/shared-cli", Env: map[string]string{"XDG_CONFIG_HOME": "/tmp/iso-profile"}},
	}
	engAlias, err := NewEngine(EngineOptions{
		Config:  cfg,
		Browser: &fakeBrowser{},
		DiscoverAgents: func(custom []model.CustomAgentConfig) []model.DiscoveredAgent {
			out := make([]model.DiscoveredAgent, 0, len(custom))
			for _, ca := range custom {
				out = append(out, model.DiscoveredAgent{
					ID: ca.ID, Name: ca.Name, Command: ca.Command,
					Installed: true, BinaryPath: ca.Command, Custom: true,
					Models: []model.ModelOption{acpclient.DefaultModelOption()},
				})
			}
			return out
		},
		ProbeAgent: func(_ context.Context, opts acpclient.StartOptions) (acpclient.ProbeResult, error) {
			cmd := "/opt/bin/shared-cli"
			var env map[string]string
			for _, ca := range opts.CustomAgents {
				if ca.ID == string(opts.Config.Kind) {
					cmd = ca.Command
					env = ca.Env
					break
				}
			}
			fp := acpclient.ComputeLoginEnvFingerprint(cmd, env)
			return acpclient.ProbeResult{CurrentModel: "neon", LoginEnvFingerprint: fp}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewEngine alias honesty: %v", err)
	}
	if err := engAlias.Start(ctx); err != nil {
		t.Fatalf("Start alias honesty: %v", err)
	}
	defer func() { _ = engAlias.Close() }()

	for _, id := range []string{"alias-a", "alias-b", "alias-iso"} {
		if _, err := engAlias.ProbeHarnessSync(ctx, id); err != nil {
			t.Fatalf("ProbeHarnessSync(%s): %v", id, err)
		}
	}
	byID := make(map[string]model.HarnessSummaryView)
	for _, a := range engAlias.ListHarnessSummaries() {
		byID[a.ID] = a
	}
	if !slices.Contains(byID["alias-a"].SharedLoginWith, "alias-b") || !slices.Contains(byID["alias-b"].SharedLoginWith, "alias-a") {
		t.Fatalf("expected alias-a and alias-b flagged as SharedLoginWith each other, got a=%+v b=%+v",
			byID["alias-a"].SharedLoginWith, byID["alias-b"].SharedLoginWith)
	}
	if len(byID["alias-iso"].SharedLoginWith) != 0 {
		t.Fatalf("expected isolated profile alias to have empty SharedLoginWith, got %+v", byID["alias-iso"].SharedLoginWith)
	}
}
