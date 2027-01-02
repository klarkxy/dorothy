package core

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"dorothy/internal/model"
)

func gv08InitTempGitRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	dir := filepath.Join(t.TempDir(), "gv08-repo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Dorothy GV08")
	runGit("config", "user.email", "gv08@example.invalid")
	runGit("config", "core.autocrlf", "false")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package app\n\nfunc Version() string { return \"v1\" }\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "init gv08 repo")
	return dir
}

// TestGV08_2_CrossIntegrationKanbanP216DeliverablesP401AndPRTrackingP402 verifies explicit
// cross-integration requirements of #80 / #88 GV-08-2:
//  1. Real wiring with #18 (P2-16 ManagedTask / Kanban) and #32 (P4-01 WorkCopyArtifactBundle
//     deliverable versions): bound Generated View references the real task ID, version, attempt,
//     and matches the submitted artifact bundle version without mutating task or artifact history.
//  2. Real wiring with #33 (P4-02 Read-Only PR Tracking sample): old commit approval is invalidated
//     by new commit push (MUST NOT mark as passed; shows pending re-review), stale approval is
//     rejected, duplicate events deduplicate, 0 forbidden write calls (comment/push/merge),
//     0 model calls, ValidatePRNotifyOnlyBoundary rejects write ops, and revocation stops future runs.
func TestGV08_2_CrossIntegrationKanbanP216DeliverablesP401AndPRTrackingP402(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	startTime := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	clk := newFakeClock(startTime)
	acp := &p212CountingACPFactory{}

	eng := newP402ModelFreeEngine(t, dataDir, clk, acp)
	defer func() { _ = eng.Close() }()
	owner := p212OwnerCaller()

	// --- Part A: Real wiring with #18 (P2-16 ManagedTask) + #32 (P4-01 Deliverable Artifact Versions) ---
	repoDir := gv08InitTempGitRepo(t)
	ws, _, err := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: repoDir})
	if err != nil {
		t.Fatalf("ResolveOrCreateWorkspace: %v", err)
	}
	mainSeg := eng.Snapshot().Segment.SegmentID
	forkRes, _, fErr := eng.ForkSegmentWithGrant(ctx, owner, model.SegmentForkRequest{
		ParentSegmentID: mainSeg,
		WorkspaceID:     ws.ID,
		BranchRef:       "task/gv08-deliverable-check",
		Role:            model.SegmentRoleTask,
	})
	if fErr != nil {
		t.Fatalf("ForkSegmentWithGrant: %v", fErr)
	}

	createTaskParams, _ := json.Marshal(model.TaskCreateRequest{
		ID:                 "task-gv08-p401",
		Kind:               model.TaskKindInternalFork,
		Title:              "修复核心配置超时",
		WorkspaceID:        ws.ID,
		SegmentID:          forkRes.Segment.SegmentID,
		BranchRef:          forkRes.Branch.Ref,
		AcceptanceCriteria: []string{"go test passes", "deliverable diff readable"},
	})
	createTaskResp, tErr := eng.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
		Action:    model.ActionTaskCreate,
		Workspace: ws.ID,
		Params:    createTaskParams,
	})
	if tErr != nil {
		t.Fatalf("ActionTaskCreate: %v", tErr)
	}
	task := createTaskResp.Data.(model.ManagedTask)

	// Prepare real workcopy & submit v1 artifact bundle (#32 P4-01).
	prep, pErr := eng.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		TaskID:      task.ID,
		AttemptID:   task.ActiveAttemptID,
		SegmentID:   forkRes.Segment.SegmentID,
		WorkspaceID: ws.ID,
		SourceDir:   repoDir,
	})
	if pErr != nil {
		t.Fatalf("PrepareWorkCopy: %v", pErr)
	}
	if _, wErr := eng.WriteManagedFile(ManagedWriteRequest{
		LeaseID:    prep.Lease.LeaseID,
		SegmentID:  forkRes.Segment.SegmentID,
		AttemptID:  task.ActiveAttemptID,
		TargetPath: "main.go",
		Content:    []byte("package app\n\nfunc Version() string { return \"v2-failed-test\" }\n"),
	}); wErr != nil {
		t.Fatalf("WriteManagedFile: %v", wErr)
	}
	bundle1, bErr := eng.SubmitWorkCopyResult(ctx, owner, SubmitWorkCopyResultRequest{
		LeaseID:   prep.Lease.LeaseID,
		SegmentID: forkRes.Segment.SegmentID,
		AttemptID: task.ActiveAttemptID,
		Summary:   "v1 submission failed unit test",
		TestEvidence: []model.WorkCopyTestEvidence{
			{Command: "go test ./...", Passed: false, Summary: "1 test failed"},
		},
	})
	if bErr != nil {
		t.Fatalf("SubmitWorkCopyResult: %v", bErr)
	}
	if bundle1.ArtifactID == "" || len(bundle1.ChangedFiles) == 0 || bundle1.ArtifactVersion != 1 {
		t.Fatalf("expected non-empty v1 P4-01 deliverable bundle, got %+v", bundle1)
	}

	// Mark task failed with failure_reason="测试失败" & bump version, then bind real Generated View!
	loadedTask, okTask, err := eng.store.GetTask(task.ID)
	if err != nil || !okTask {
		t.Fatalf("GetTask(%s): ok=%v err=%v", task.ID, okTask, err)
	}
	loadedTask.Status = "failed"
	loadedTask.FailureReason = "测试失败"
	loadedTask.Version++
	loadedTask.UpdatedAt = clk.Now().UTC()
	savedTask, err := eng.store.SaveTask(loadedTask)
	if err != nil {
		t.Fatalf("SaveTask: %v", err)
	}
	eng.syncTaskCache(savedTask)

	boundTaskView, _ := bindGV07VerifiedTaskView(t, eng, owner, ws.ID, mainSeg, mainSeg+"#010", "dv-0", 7)
	if len(boundTaskView.Snapshot.Objects) != 1 {
		t.Fatalf("expected 1 bound managed task object ref, got %+v", boundTaskView.Snapshot.Objects)
	}
	objRef := boundTaskView.Snapshot.Objects[0]
	if objRef.ObjectKind != "task" || objRef.ObjectID != savedTask.ID || objRef.ObjectVersion != int64(savedTask.Version) || objRef.AttemptID != savedTask.ActiveAttemptID {
		t.Fatalf("GV-08 <-> #18/#32 object identity mismatch: ref=%+v task=%+v", objRef, savedTask)
	}
	// Verify P4-01 deliverable bundle remains intact & aligned with the same task/attempt!
	bundles, listErr := eng.ListWorkCopyArtifacts(savedTask.ID, "")
	if listErr != nil || len(bundles) != 1 || bundles[0].ArtifactID != bundle1.ArtifactID || bundles[0].AttemptID != objRef.AttemptID || bundles[0].ArtifactVersion != 1 {
		t.Fatalf("P4-01 deliverable bundle alignment mismatch: bundles=%+v err=%v", bundles, listErr)
	}

	// --- Part B: Real wiring with #33 (P4-02 Read-Only PR Tracking Sample) ---
	fixture := newP402ReplayMCPFixture("gh-gv08-ro")
	registerP402ReadOnlyMCP(t, eng, owner, "gh-gv08-ro", "proj-dorothy", fixture)

	// Confirm forbidden write actions (comment / push / merge) are unconditionally rejected!
	for _, badOp := range []string{"comment_pr", "push_branch", "merge_pr"} {
		badSpec := model.PRTrackingSpec{
			Name:       "Forbidden " + badOp,
			Workspace:  "proj-dorothy",
			Recipient:  "master",
			Repo:       "klarkxy/dorothy",
			PRNumber:   88,
			Connection: "gh-gv08-ro",
			Operation:  badOp,
		}
		if _, _, vErr := eng.ValidatePRNotifyOnlyBoundary(badSpec); vErr == nil {
			t.Fatalf("GV-08-2: expected ValidatePRNotifyOnlyBoundary to reject write op %q", badOp)
		}
	}

	// Seed PR #88 on old commit sha-old-111 (approved by alice, ci/test passed, ci/vet pending).
	fixture.SetPayload(map[string]any{
		"object_ref": "pr:klarkxy/dorothy#88",
		"repo":       "klarkxy/dorothy",
		"pr_number":  88,
		"title":      "feat(gv-08): generated views acceptance",
		"state":      "open",
		"head_sha":   "sha-old-111",
		"commit_seq": 1,
		"url":        "https://github.com/klarkxy/dorothy/pull/88",
		"reviews": []any{
			map[string]any{"reviewer": "alice", "state": "APPROVED", "commit_sha": "sha-old-111"},
		},
		"checks": map[string]any{
			"ci/test": "passed",
			"ci/vet":  "pending",
		},
	})

	prSpec := model.PRTrackingSpec{
		Name:              "GV-08 Read-Only PR #88 Sample",
		Workspace:         "proj-dorothy",
		Recipient:         "master",
		Repo:              "klarkxy/dorothy",
		PRNumber:          88,
		InitialHeadSHA:    "sha-old-111",
		RequiredReviewers: []string{"alice"},
		RequiredChecks:    []string{"ci/test", "ci/vet"},
		Connection:        "gh-gv08-ro",
		Operation:         "pr-view",
		DirectEvidenceURL: "https://github.com/klarkxy/dorothy/pull/88",
		FinishOnMatch:     false,
		SimulatedReplay:   true,
	}

	// 1. One-shot read-only PR query (0 persistent rules).
	qRep, qErr := eng.QueryPRStatusViaReflex(ctx, owner, prSpec)
	if qErr != nil || qRep.Ready || qRep.Snapshot.HeadSHA != "sha-old-111" {
		t.Fatalf("QueryPRStatusViaReflex: rep=%+v err=%v", qRep, qErr)
	}
	if rules, _ := eng.ListReflexRules(owner, true); len(rules) != 0 {
		t.Fatalf("one-shot PR query must create 0 rules, got %d", len(rules))
	}

	// 2. Create draft -> Dry-run (0 side effects) -> Enable.
	prRec, prRule, cErr := eng.CreatePRTrackingRule(owner, prSpec)
	if cErr != nil {
		t.Fatalf("CreatePRTrackingRule: %v", cErr)
	}
	if !prRec.PermissionBoundary.ReadOnlyCapability || !prRec.PermissionBoundary.AllowNotify || prRec.PermissionBoundary.AllowWrite || prRec.PermissionBoundary.AllowComment || prRec.PermissionBoundary.AllowPush || prRec.PermissionBoundary.AllowMerge {
		t.Fatalf("GV-08-2: PR permission boundary must be strictly read-only & notify-only (no comment/push/merge): %+v", prRec.PermissionBoundary)
	}
	dryRep, dErr := eng.DryRunPRTrackingRule(ctx, owner, prRule.ID, nil, []model.PRTrackingEvent{
		{EventID: "gv08-dry-1", Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 88, HeadSHA: "sha-old-111", Reviewer: "alice", ReviewState: "approved"},
		{EventID: "gv08-dry-2", Kind: "pr.synchronize", Repo: "klarkxy/dorothy", PRNumber: 88, HeadSHA: "sha-new-222", CommitSeq: 2},
		{EventID: "gv08-dry-3", Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 88, HeadSHA: "sha-old-111", Reviewer: "alice", ReviewState: "approved"},
		{EventID: "gv08-dry-4", Kind: "pr.check", Repo: "klarkxy/dorothy", PRNumber: 88, HeadSHA: "sha-new-222", CheckName: "ci/test", CheckStatus: "passed"},
		{EventID: "gv08-dry-5", Kind: "pr.check", Repo: "klarkxy/dorothy", PRNumber: 88, HeadSHA: "sha-new-222", CheckName: "ci/vet", CheckStatus: "passed"},
		{EventID: "gv08-dry-6", Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 88, HeadSHA: "sha-new-222", Reviewer: "alice", ReviewState: "approved"},
		{EventID: "gv08-dry-7", Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 88, HeadSHA: "sha-new-222", Reviewer: "alice", ReviewState: "approved"},
	})
	if dErr != nil || dryRep.SideEffects != 0 || dryRep.ModelCalls != 0 || dryRep.PredictedNotifications != 1 {
		t.Fatalf("DryRunPRTrackingRule: rep=%+v err=%v", dryRep, dErr)
	}
	if dryRep.ReplaySteps[2].SkipReason != "stale_commit_sha" || dryRep.ReplaySteps[4].Matched || !dryRep.ReplaySteps[5].WouldNotify || !dryRep.ReplaySteps[6].Deduplicated {
		t.Fatalf("unexpected PR dry-run replay outcomes: %+v", dryRep.ReplaySteps)
	}

	if _, _, enErr := eng.EnablePRTrackingRule(owner, prRule.ID, "enable GV-08 PR sample"); enErr != nil {
		t.Fatalf("EnablePRTrackingRule: %v", enErr)
	}
	getPRNotifs, stopPRCollect := startNotifCollector(eng)

	// Step 1: Old approval on sha-old-111 -> watching, NOT passed.
	clk.Advance(time.Second)
	out1, err1 := eng.ProcessPRTrackingEvent(ctx, owner, prRule.ID, model.PRTrackingEvent{
		EventID: "gv08-ev-1", Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 88,
		HeadSHA: "sha-old-111", Reviewer: "alice", ReviewState: "approved",
	})
	if err1 != nil || out1.NotificationSent || out1.Matched {
		t.Fatalf("step 1 old approval must not notify: out=%+v err=%v", out1, err1)
	}

	// Step 2: New commit sha-new-222 pushed -> invalidates old approval!
	clk.Advance(time.Second)
	fixture.SetPayload(map[string]any{
		"object_ref": "pr:klarkxy/dorothy#88",
		"repo":       "klarkxy/dorothy",
		"pr_number":  88,
		"head_sha":   "sha-new-222",
		"commit_seq": 2,
		"state":      "open",
		"url":        "https://github.com/klarkxy/dorothy/pull/88",
		"reviews": []any{
			map[string]any{"reviewer": "alice", "state": "APPROVED", "commit_sha": "sha-old-111"},
		},
		"checks": map[string]any{
			"ci/test": "passed",
			"ci/vet":  "passed",
		},
	})
	out2, err2 := eng.ProcessPRTrackingEvent(ctx, owner, prRule.ID, model.PRTrackingEvent{
		EventID: "gv08-ev-2-new-commit", Kind: "pr.synchronize", Repo: "klarkxy/dorothy", PRNumber: 88,
		HeadSHA: "sha-new-222", CommitSeq: 2,
	})
	if err2 != nil || out2.Matched || out2.NotificationSent {
		t.Fatalf("GV-08-2: new commit must invalidate old approval and NOT mark passed: out=%+v err=%v", out2, err2)
	}

	// Step 3: Stale approval on sha-old-111 rejected; checks passing on sha-new-222 still awaits re-review!
	clk.Advance(time.Second)
	out3, err3 := eng.ProcessPRTrackingEvent(ctx, owner, prRule.ID, model.PRTrackingEvent{
		EventID: "gv08-ev-3-stale", Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 88,
		HeadSHA: "sha-old-111", Reviewer: "alice", ReviewState: "approved",
	})
	if err3 != nil || out3.Matched || out3.NotificationSent || out3.Outcome != "stale_ignored" || len(out3.RuleRuns) == 0 || out3.RuleRuns[0].Reason != "stale_commit_sha" {
		t.Fatalf("GV-08-2: stale approval must be rejected with stale_ignored/stale_commit_sha: out=%+v err=%v", out3, err3)
	}
	clk.Advance(time.Second)
	out4a, err4a := eng.ProcessPRTrackingEvent(ctx, owner, prRule.ID, model.PRTrackingEvent{
		EventID: "gv08-ev-4a-check-test", Kind: "pr.check", Repo: "klarkxy/dorothy", PRNumber: 88,
		HeadSHA: "sha-new-222", CheckName: "ci/test", CheckStatus: "passed",
	})
	if err4a != nil || out4a.Matched || out4a.NotificationSent {
		t.Fatalf("GV-08-2: ci/test passing without new-commit approval must stay pending: out=%+v err=%v", out4a, err4a)
	}
	clk.Advance(time.Second)
	out4b, err4b := eng.ProcessPRTrackingEvent(ctx, owner, prRule.ID, model.PRTrackingEvent{
		EventID: "gv08-ev-4b-check-vet", Kind: "pr.check", Repo: "klarkxy/dorothy", PRNumber: 88,
		HeadSHA: "sha-new-222", CheckName: "ci/vet", CheckStatus: "passed",
	})
	if err4b != nil || out4b.Matched || out4b.NotificationSent {
		t.Fatalf("GV-08-2: all checks passing without new-commit approval must stay pending re-review: out=%+v err=%v", out4b, err4b)
	}

	// Step 4: Fresh approval on sha-new-222 -> notifies ONCE; duplicate event deduplicated!
	clk.Advance(time.Second)
	fixture.SetPayload(map[string]any{
		"object_ref": "pr:klarkxy/dorothy#88",
		"repo":       "klarkxy/dorothy",
		"pr_number":  88,
		"head_sha":   "sha-new-222",
		"commit_seq": 2,
		"state":      "open",
		"url":        "https://github.com/klarkxy/dorothy/pull/88",
		"reviews": []any{
			map[string]any{"reviewer": "alice", "state": "APPROVED", "commit_sha": "sha-new-222"},
		},
		"checks": map[string]any{
			"ci/test": "passed",
			"ci/vet":  "passed",
		},
	})
	out5, err5 := eng.ProcessPRTrackingEvent(ctx, owner, prRule.ID, model.PRTrackingEvent{
		EventID: "gv08-ev-5-approved", Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 88,
		HeadSHA: "sha-new-222", Reviewer: "alice", ReviewState: "approved",
	})
	if err5 != nil || !out5.Matched || !out5.NotificationSent {
		t.Fatalf("expected single notification on new commit approval: out=%+v err=%v", out5, err5)
	}
	out6, err6 := eng.ProcessPRTrackingEvent(ctx, owner, prRule.ID, model.PRTrackingEvent{
		EventID: "gv08-ev-6-dup", Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 88,
		HeadSHA: "sha-new-222", Reviewer: "alice", ReviewState: "approved",
	})
	if err6 != nil || out6.NotificationSent || !out6.Deduplicated {
		t.Fatalf("duplicate approval event must be deduplicated: out=%+v err=%v", out6, err6)
	}

	// Revoke PR rule -> subsequent commit event blocked with zero capability calls and zero notifications!
	if _, _, rErr := eng.RevokePRTrackingRule(owner, prRule.ID, "GV-08 revoke PR watch"); rErr != nil {
		t.Fatalf("RevokePRTrackingRule: %v", rErr)
	}
	out7, postRevErr := eng.ProcessPRTrackingEvent(ctx, owner, prRule.ID, model.PRTrackingEvent{
		EventID: "gv08-ev-7-after-revoke", Kind: "pr.review", Repo: "klarkxy/dorothy", PRNumber: 88,
		HeadSHA: "sha-new-333", Reviewer: "alice", ReviewState: "approved",
	})
	if postRevErr != nil || out7.Outcome != "rule_inactive" || out7.VerificationState != model.PRVerifyRevoked || out7.CapabilityCalls != 0 || out7.NotificationSent || out7.Matched {
		t.Fatalf("expected revoked PR rule to block with zero calls/notifications: out=%+v err=%v", out7, postRevErr)
	}

	stopPRCollect()
	if len(getPRNotifs()) != 1 {
		t.Fatalf("expected exactly 1 PR notification across entire replay, got %d", len(getPRNotifs()))
	}
	if fixture.writeCalls.Load() != 0 {
		t.Fatalf("GV-08-2 VIOLATION: PR tracking invoked %d forbidden write tools (comment/push/merge)!", fixture.writeCalls.Load())
	}
	if acp.starts.Load() != 0 || acp.prompts.Load() != 0 {
		t.Fatalf("expected 0 model calls in P4-02 PR sample, got starts=%d prompts=%d", acp.starts.Load(), acp.prompts.Load())
	}
	if len(prRule.Plan.Steps) == 0 || prRule.Plan.Steps[0].Op != model.ActionAppRefresh {
		t.Fatalf("expected unified app.refresh read-only plan step, got %+v", prRule.Plan.Steps)
	}
}
