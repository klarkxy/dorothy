package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"dorothy/internal/core"
	"dorothy/internal/model"
)

func initP306UITempGitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	repoDir := t.TempDir()
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Dorothy UI Test")
	runGit("config", "user.email", "dorothy-ui@example.com")
	runGit("config", "core.autocrlf", "false")
	for rel, body := range files {
		abs := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	runGit("add", "-A")
	runGit("commit", "-m", "init p306 ui test repo")
	return repoDir
}

func configureP306UIPolicies(cfg *model.AppConfig) {
	yes := true
	no := false
	cfg.Dream.Enabled = false
	cfg.Harness = model.HarnessConfig{
		Kind:  model.HarnessClaude,
		Model: "claude-sonnet",
	}
	cfg.HarnessPolicies = map[string]model.HarnessPolicy{
		string(model.HarnessClaude): {
			HarnessID:              string(model.HarnessClaude),
			Mode:                   model.PolicyModeAllowAll,
			DefaultAllowAutonomous: true,
			LoginEnvFingerprint:    "fp-p306-ui-claude",
			Models: map[string]model.ModelPermissionRule{
				"claude-sonnet": {ModelID: "claude-sonnet", AllowUse: &yes, AllowAutonomous: &yes, PresentInCatalog: true},
			},
		},
		string(model.HarnessCodex): {
			HarnessID:              string(model.HarnessCodex),
			Mode:                   model.PolicyModeAllowAll,
			DefaultAllowAutonomous: true,
			LoginEnvFingerprint:    "fp-p306-ui-codex",
			Models: map[string]model.ModelPermissionRule{
				"codex-backup": {ModelID: "codex-backup", AllowUse: &yes, AllowAutonomous: &yes, PresentInCatalog: true},
			},
		},
		string(model.HarnessGemini): {
			HarnessID:              string(model.HarnessGemini),
			Mode:                   model.PolicyModeAllowAll,
			DefaultAllowAutonomous: false,
			LoginEnvFingerprint:    "fp-p306-ui-gemini",
			Models: map[string]model.ModelPermissionRule{
				"gemini-manual": {ModelID: "gemini-manual", AllowUse: &yes, AllowAutonomous: &no, PresentInCatalog: true},
			},
		},
	}
}

// TestP306_V306_ChatAndKanbanAuthoritativeReadbackAcrossCoreRestart verifies V3-06
// across a real client disconnect + Core restart over localhost IPC:
//   - Single master instruction spawns a multi-task workflow on an isolated Git repo.
//   - Branch A completes on v1 (reviewed, accepted & merged to main, unpublished).
//   - Branch B undergoes review rejection -> rework -> disconnect -> verify -> cross-harness
//     takeover (codex/codex-backup), plus a second same-machine CLI updating acceptance criteria
//     via HTTP IPC while an active wait ticket + cancelled wait ticket + reminder exist.
//   - Core stops (simulated desktop enters core_offline preserving unsent draft) and restarts
//     on the same dataDir -> RemoteBridge reconnects to new InstanceID -> chat (main history &
//     workflow inspection) and Kanban model read back the EXACT SAME authoritative result for
//     completed Branch A, while unfinished Branch B retains owner, harness/model, all 3 attempts,
//     updated criteria, and next step (zero duplicate reminders, zero resurfaced cancelled items).
func TestP306_V306_ChatAndKanbanAuthoritativeReadbackAcrossCoreRestart(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	repoDir := initP306UITempGitRepo(t, map[string]string{
		"ui/selector.go":   "package ui\n\nconst Fixed = false\n",
		"config/loader.go": "package config\n\nconst Atomic = false\n",
	})

	clk := newP216Clock(time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC))
	acp := &p216BlockingACPFactory{}
	owner := p216Owner()

	eng1 := startP216Engine(t, dataDir, clk, acp, time.Hour, configureP306UIPolicies)
	eng1Closed := false
	t.Cleanup(func() {
		if !eng1Closed {
			_ = eng1.Close()
		}
	})
	eng1.SetDotTakeoverJudge(p216MockJudge{})
	firstInstanceID := eng1.InstanceID()

	ws, _, err := eng1.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
		RootPath: repoDir,
		Name:     "p306-ade-repo",
	})
	if err != nil {
		t.Fatalf("ResolveOrCreateWorkspace: %v", err)
	}

	// Attach simulated desktop client via real RemoteBridge + NewRemoteKanbanGateway.
	rb, err := NewRemoteBridge(t.Context(), RemoteBridgeOptions{
		DataDir:           dataDir,
		ClientID:          "desktop-p306-sim",
		Kind:              model.ClientKindDesktop,
		ReconnectInterval: 40 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewRemoteBridge: %v", err)
	}
	defer func() { _ = rb.Close() }()

	st := NewState(rb)
	st.SetWebViewBackend(NewFakeWebViewBackend())
	defer st.Shutdown()
	evCh, unsub := rb.Subscribe()
	defer unsub()
	go func() {
		for ev := range evCh {
			if st.ApplyEvent(ev) {
				st.Hydrate(rb.Snapshot())
			}
		}
	}()

	kb, err := NewKanbanApp(KanbanAppOptions{
		Sidebar:     st.Sidebar(),
		State:       st,
		Gateway:     NewRemoteKanbanGateway(rb),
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

	// Seed a reminder via IPC before workflow starts.
	ipc1 := eng1.IPCInfo()
	remResp, remRaw := p220HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/reminders", model.ReminderAddRequest{
		Text: "P306 看板重启核对提醒",
		When: "+2h",
	})
	if remResp.StatusCode != http.StatusCreated {
		t.Fatalf("create reminder: %d %s", remResp.StatusCode, string(remRaw))
	}

	// Single master instruction on main -> create 2-branch workflow (unpublished) + 1 cancelled task.
	anchorResp, aErr := eng1.SendSegmentMessage(ctx, owner, model.SegmentMessageRequest{
		BranchRef: "main",
		Speaker:   model.SpeakerMaster,
		Text:      "修好设置页模型选择并排查配置保存失败，做完给我看差异，先别提交。",
	})
	if aErr != nil {
		t.Fatalf("seed main anchor: %v", aErr)
	}
	cancDel, cancDelErr := eng1.DelegateTaskFork(ctx, owner, core.TaskDelegationRequest{
		ParentSegmentID: "main",
		TaskID:          "task-p306-cancelled",
		Title:           "重启前已取消任务",
		Goal:            "Cancelled before Core restart to prove zero resurfacing",
		WorkspaceID:     ws.ID,
		WorkspaceDir:    ws.RootPath,
		Harness:         model.HarnessClaude,
		Model:           "claude-sonnet",
	})
	if cancDelErr != nil || !cancDel.Delegated {
		t.Fatalf("delegate cancelled task: err=%v res=%+v", cancDelErr, cancDel)
	}
	cancResp, cancRaw := p220HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/tasks/task-p306-cancelled/cancel", map[string]string{
		"reason": "cancelled_before_core_restart",
	})
	if cancResp.StatusCode != http.StatusOK {
		t.Fatalf("cancel standalone task: %d %s", cancResp.StatusCode, string(cancRaw))
	}
	wf, wfErr := eng1.CreateWorkflowPlan(ctx, owner, core.WorkflowPlanRequest{
		WorkflowID:        "wf-p306-ui-restart",
		Title:             "P3-06 Chat & Kanban Restart Readback",
		AnchorMasterMsgID: anchorResp.Message.ID,
		ShouldSplit:       true,
		WorkspaceID:       ws.ID,
		WorkspaceDir:      ws.RootPath,
		Constraints:       []string{"do_not_commit", "show_diff_before_publish"},
		PublishAuthorized: false,
		Steps: []core.WorkflowStepSpec{
			{
				StepID:                   "branch-a-ui",
				Title:                    "修复设置页模型选择",
				WorkspaceID:              ws.ID,
				WorkspaceDir:             ws.RootPath,
				Harness:                  model.HarnessClaude,
				Model:                    "claude-sonnet",
				AcceptanceCriteria:       []string{"ui selector fixed"},
				RequireIndependentReview: true,
				ReviewerHarness:          model.HarnessCodex,
				ReviewerModel:            "codex-backup",
			},
			{
				StepID:                   "branch-b-config",
				Title:                    "排查配置保存失败",
				WorkspaceID:              ws.ID,
				WorkspaceDir:             ws.RootPath,
				Harness:                  model.HarnessClaude,
				Model:                    "claude-sonnet",
				AcceptanceCriteria:       []string{"atomic config save"},
				RequireIndependentReview: true,
				ReviewerHarness:          model.HarnessCodex,
				ReviewerModel:            "codex-backup",
			},
		},
	})
	if wfErr != nil {
		t.Fatalf("CreateWorkflowPlan: %v", wfErr)
	}

	dispA, errA := eng1.DispatchWorkflowStep(ctx, owner, core.DispatchWorkflowStepRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-a-ui", UseIsolatedWorkCopy: true,
	})
	dispB, errB := eng1.DispatchWorkflowStep(ctx, owner, core.DispatchWorkflowStepRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-b-config", UseIsolatedWorkCopy: true,
	})
	if errA != nil || errB != nil {
		t.Fatalf("dispatch branches failed: A=%v B=%v", errA, errB)
	}
	taskA := dispA.Step.TaskID
	taskB := dispB.Step.TaskID

	// Complete Branch A cleanly on v1 -> reviewed -> accepted & merged to main!
	if _, err := eng1.SubmitWorkflowStepArtifact(ctx, owner, core.SubmitStepArtifactRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-a-ui", Summary: "UI selector fixed v1", TestsPassed: true,
	}); err != nil {
		t.Fatalf("submit A v1: %v", err)
	}
	revA, rErr := eng1.StartIndependentStepReview(ctx, owner, core.StartIndependentReviewRequest{WorkflowID: wf.WorkflowID, StepID: "branch-a-ui"})
	if rErr != nil {
		t.Fatalf("review A: %v", rErr)
	}
	if _, err := eng1.SubmitIndependentReviewVerdict(ctx, owner, core.SubmitReviewVerdictRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-a-ui", ReviewID: revA.Review.ReviewID,
		Verdict: core.ReviewVerdictApproved, Summary: "Branch A v1 approved",
	}); err != nil {
		t.Fatalf("verdict A: %v", err)
	}
	if _, err := eng1.AcceptAndMergeWorkflowStep(ctx, owner, core.AcceptStepRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-a-ui", ExpectedArtifactVersion: 1, ReviewID: revA.Review.ReviewID,
	}); err != nil {
		t.Fatalf("accept A: %v", err)
	}

	// Branch B: v1 rejected -> rework (Attempt #2) -> disconnect -> verify -> takeover onto codex (Attempt #3).
	if _, err := eng1.SubmitWorkflowStepArtifact(ctx, owner, core.SubmitStepArtifactRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-b-config", Summary: "Config save v1", TestsPassed: true,
	}); err != nil {
		t.Fatalf("submit B v1: %v", err)
	}
	revB1, rErr := eng1.StartIndependentStepReview(ctx, owner, core.StartIndependentReviewRequest{WorkflowID: wf.WorkflowID, StepID: "branch-b-config"})
	if rErr != nil {
		t.Fatalf("review B1: %v", rErr)
	}
	if _, err := eng1.SubmitIndependentReviewVerdict(ctx, owner, core.SubmitReviewVerdictRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-b-config", ReviewID: revB1.Review.ReviewID,
		Verdict: core.ReviewVerdictChangesRequested, Summary: "needs atomic rename", Findings: []string{"temp rename"},
	}); err != nil {
		t.Fatalf("reject B1: %v", err)
	}
	if _, err := eng1.StartWorkflowStepRework(ctx, owner, core.StartStepReworkRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-b-config", ReviewID: revB1.Review.ReviewID,
	}); err != nil {
		t.Fatalf("rework B: %v", err)
	}
	if _, err := eng1.HandleWorkflowStepDisconnect(ctx, owner, core.StepDisconnectRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-b-config",
		ErrorText: "quota_exhausted mid-flight", MarkWorkCopyLost: true, SimulatedFault: true,
	}); err != nil {
		t.Fatalf("disconnect B: %v", err)
	}
	if _, err := eng1.VerifyWorkflowStepWriteScene(ctx, owner, core.StepWriteSceneVerifyRequest{
		WorkflowID: wf.WorkflowID, StepID: "branch-b-config",
		VerifyWorkCopy: true, WorkCopyResolution: "verified_clean", MarkLocalProcessStopped: true,
	}); err != nil {
		t.Fatalf("verify write scene B: %v", err)
	}
	toRes, toErr := eng1.TakeoverWorkflowStepCrossHarness(ctx, owner, core.StepCrossHarnessTakeoverRequest{
		WorkflowID:           wf.WorkflowID,
		StepID:               "branch-b-config",
		PrepareFreshWorkCopy: true,
		Takeover: model.TaskTakeoverRequest{
			CandidateCombos:     []model.HarnessModelCombo{{Harness: model.HarnessCodex, Model: "codex-backup"}},
			LoginEnvFingerprint: "fp-p306-ui-codex",
			Reason:              "codex backup takes over after claude disconnect",
		},
	})
	if toErr != nil || !toRes.Takeover.TakenOver {
		t.Fatalf("takeover B: err=%v res=%+v", toErr, toRes)
	}

	// Register an armed wait ticket (next step across restart) + a cancelled wait ticket on Branch B.
	activeWTResp, err := eng1.RegisterAndYieldWait(ctx, model.WaitTicketRegisterRequest{
		TaskID: taskB, AttemptID: toRes.Step.ActiveAttemptID, SegmentID: toRes.Step.ActiveSegmentID,
		TargetKind: model.WaitTargetExternalCheck, TargetRef: "ci/windows-atomic-save", ExpectedTargetVersion: "v2",
		DeadlineAt:         clk.Now().Add(2 * time.Hour),
		Condition:          model.WaitWakeupCondition{Kind: model.WaitTargetExternalCheck, ExpectedStatus: "passed", Summary: "await Windows CI"},
		ResponsibilityNote: "Submit final v2 artifact after Windows atomic save check passes",
	}, nil)
	if err != nil {
		t.Fatalf("RegisterAndYieldWait active: %v", err)
	}
	cancWTResp, err := eng1.RegisterAndYieldWait(ctx, model.WaitTicketRegisterRequest{
		TaskID: taskB, AttemptID: toRes.Step.ActiveAttemptID, SegmentID: toRes.Step.ActiveSegmentID,
		TargetKind: model.WaitTargetExternalCheck, TargetRef: "ci/obsolete", ExpectedTargetVersion: "v1",
		DeadlineAt:         clk.Now().Add(2 * time.Hour),
		Condition:          model.WaitWakeupCondition{Kind: model.WaitTargetExternalCheck, ExpectedStatus: "passed", Summary: "obsolete"},
		ResponsibilityNote: "Obsolete wait",
	}, nil)
	if err != nil {
		t.Fatalf("RegisterAndYieldWait cancel: %v", err)
	}
	if _, err := eng1.CancelWaitTicket(cancWTResp.Ticket.TicketID, "obsolete_pre_restart"); err != nil {
		t.Fatalf("CancelWaitTicket: %v", err)
	}

	// Second same-machine CLI updates Branch B acceptance criteria over localhost IPC!
	accUpResp, accUpRaw := p220HTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/workflows/"+wf.WorkflowID+"/acceptance", core.UpdateStepAcceptanceRequest{
		WorkflowID:         wf.WorkflowID,
		StepID:             "branch-b-config",
		AcceptanceCriteria: []string{"atomic config save", "windows path atomic rename verified"},
		Reason:             "second CLI updated acceptance criteria before restart",
	})
	if accUpResp.StatusCode != http.StatusOK {
		t.Fatalf("second CLI acceptance update failed: %d %s", accUpResp.StatusCode, string(accUpRaw))
	}

	// Simulated desktop holds an unsent draft & syncs Kanban before Core stops.
	st.SetChatDraft("P3-06 desktop draft preserved across Core restart")
	if _, err := kb.SyncFromCore(ctx); err != nil {
		t.Fatalf("pre-restart SyncFromCore: %v", err)
	}

	// STOP Core eng1 -> simulated desktop transitions to core_offline keeping local draft.
	if err := eng1.Close(); err != nil {
		t.Fatalf("Close eng1: %v", err)
	}
	eng1Closed = true
	p220DesktopWaitCond(t, 3*time.Second, "desktop enters core_offline on Core stop", func() bool {
		return !rb.Connected() && st.CoreOffline()
	})
	if st.ChatDraft() != "P3-06 desktop draft preserved across Core restart" {
		t.Fatalf("unsent desktop draft lost during core_offline: %q", st.ChatDraft())
	}

	// RESTART Core eng2 on the EXACT SAME dataDir!
	eng2 := startP216Engine(t, dataDir, clk, acp, time.Hour, configureP306UIPolicies)
	defer func() { _ = eng2.Close() }()
	eng2.SetDotTakeoverJudge(p216MockJudge{})

	p220DesktopWaitCond(t, 4*time.Second, "desktop RemoteBridge reconnects to eng2", func() bool {
		return rb.Connected() && rb.InstanceID() == eng2.InstanceID() && rb.InstanceID() != firstInstanceID
	})

	// Hydrate chat snapshot AND sync Kanban from restarted Core over live IPC!
	snapAfter := rb.Snapshot()
	st.Hydrate(snapAfter)
	if _, err := kb.SyncFromCore(ctx); err != nil {
		t.Fatalf("post-restart SyncFromCore: %v", err)
	}
	if _, err := kb.InspectTask(ctx, taskA); err != nil {
		t.Fatalf("post-restart InspectTask A: %v", err)
	}
	if _, err := kb.InspectTask(ctx, taskB); err != nil {
		t.Fatalf("post-restart InspectTask B: %v", err)
	}

	// 1. Authoritative consistency between Chat (main segment readback + workflow inspect) and Kanban!
	ipc2 := eng2.IPCInfo()
	mainSegResp, mainSegRaw := p220HTTPDo(t, ipc2.Addr, ipc2.Token, http.MethodGet, "/v1/segments/main", nil)
	if mainSegResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/segments/main after restart: %d %s", mainSegResp.StatusCode, string(mainSegRaw))
	}
	inspResp, inspRaw := p220HTTPDo(t, ipc2.Addr, ipc2.Token, http.MethodGet, "/v1/workflows/"+wf.WorkflowID+"/inspect", nil)
	if inspResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/workflows/inspect after restart: %d %s", inspResp.StatusCode, string(inspRaw))
	}
	if !strings.Contains(string(mainSegRaw), dispA.Step.ActiveSegmentID) ||
		!strings.Contains(string(mainSegRaw), "pending_master_authorization") ||
		!strings.Contains(string(inspRaw), `"completed"`) ||
		!strings.Contains(string(inspRaw), `"windows path atomic rename verified"`) {
		t.Fatalf("chat/workflow readback missing authoritative Branch A merge or updated Branch B criteria:\nmain=%s\ninsp=%s",
			string(mainSegRaw), string(inspRaw))
	}

	// Strictly 3 cards (taskA, taskB, task-p306-cancelled) — zero duplicates!
	if got := len(kb.Cards()); got != 3 {
		t.Fatalf("expected strictly 3 Kanban cards after restart, got %d", got)
	}
	cardA, okA := kb.Card(taskA)
	cardB, okB := kb.Card(taskB)
	cardCanc, okCanc := kb.Card("task-p306-cancelled")
	if !okA || !okB || !okCanc {
		t.Fatalf("missing Kanban cards after restart: A=%v B=%v canc=%v", okA, okB, okCanc)
	}
	// Completed Branch A matches chat & workflow result identically!
	if cardA.Status != "completed" || cardA.AttemptCount != 1 || cardA.HandoffRef != "handoff:"+dispA.Step.ActiveSegmentID {
		t.Fatalf("Branch A Kanban card mismatch after restart: got %+v want handoff:%s", cardA, dispA.Step.ActiveSegmentID)
	}
	// Unfinished Branch B retains owner/controller, codex/codex-backup, all 3 attempts, updated criteria & next step!
	if cardB.Status == "completed" || cardB.AttemptCount != 3 || len(cardB.Attempts) != 3 {
		t.Fatalf("unfinished Branch B Kanban card lost attempt trace across restart: status=%s count=%d attempts=%d",
			cardB.Status, cardB.AttemptCount, len(cardB.Attempts))
	}
	if cardB.Controller == "" || cardB.Harness != model.HarnessCodex || cardB.Model != "codex-backup" || cardB.ActiveSegmentID == "" {
		t.Fatalf("unfinished Branch B lost active harness/owner across restart: %+v", cardB)
	}
	if !slices.Contains(cardB.AcceptanceCriteria, "windows path atomic rename verified") {
		t.Fatalf("unfinished Branch B Kanban card missing second-CLI acceptance criterion: %+v", cardB.AcceptanceCriteria)
	}
	// Cancelled task stayed cancelled; wait tickets & reminders stayed exact (zero duplicates/resurfacing)!
	if cardCanc.Status != "cancelled" {
		t.Fatalf("cancelled task resurfaced on Kanban after restart: %+v", cardCanc)
	}
	if len(snapAfter.Reminders) != 1 {
		t.Fatalf("expected strictly 1 reminder after restart, got %d", len(snapAfter.Reminders))
	}
	wtActiveAfter, okWT, err := eng2.GetWaitTicket(activeWTResp.Ticket.TicketID)
	if err != nil || !okWT || wtActiveAfter.Status != model.WaitTicketStatusArmed ||
		wtActiveAfter.ResponsibilityNote != "Submit final v2 artifact after Windows atomic save check passes" {
		t.Fatalf("expected active wait ticket armed with next step after restart, got ok=%v ticket=%+v err=%v", okWT, wtActiveAfter, err)
	}
	wtCancAfter, okCWT, err := eng2.GetWaitTicket(cancWTResp.Ticket.TicketID)
	if err != nil || !okCWT || wtCancAfter.Status != model.WaitTicketStatusCancelled {
		t.Fatalf("cancelled wait ticket resurfaced after restart: ok=%v status=%s err=%v", okCWT, wtCancAfter.Status, err)
	}
	// Verify JSON-serialized Kanban card & offline HTML render reflect both tasks cleanly.
	html := kb.RenderHTML(true)
	for _, want := range []string{taskA, taskB, "修复设置页模型选择", "排查配置保存失败"} {
		if !strings.Contains(html, want) {
			t.Fatalf("rendered Kanban HTML after restart missing %q", want)
		}
	}
	cardJSON, _ := json.Marshal(cardB)
	t.Logf("P3-06 UI Kanban Restart Readback Verified (instance %s -> %s): cardB=%s",
		firstInstanceID, eng2.InstanceID(), string(cardJSON))
}
