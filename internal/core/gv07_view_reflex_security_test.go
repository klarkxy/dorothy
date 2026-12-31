package core

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"dorothy/internal/model"
)

// TestGV07_2_UnauthorizedForkDreamAndRevokedCallersFailClosed verifies that
// restricted fork segments, task segments, dream segments, and revoked temp
// credentials can NEVER create grants, enable, or reject persistent rules.
func TestGV07_2_UnauthorizedForkDreamAndRevokedCallersFailClosed(t *testing.T) {
	dataDir := t.TempDir()
	startTime := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	clk := newFakeClock(startTime)
	eng := newP212Engine(t, dataDir, clk, &p212CountingACPFactory{}, true)
	defer func() { _ = eng.Close() }()
	owner := p212OwnerCaller()
	mainSeg := eng.Snapshot().Segment.SegmentID

	seedGV07TaskAt(t, eng, model.ManagedTask{ID: "t-sec-1", Workspace: "proj-alpha", Title: "fail", Status: "failed", FailureReason: "test_failed"}, startTime.Add(-time.Hour))
	bound, _ := bindGV07VerifiedTaskView(t, eng, owner, "proj-alpha", mainSeg, mainSeg+"#001", "dv-sec", 7)

	prop, pErr := eng.ProposeGeneratedViewReflexCandidate(context.Background(), owner, model.GeneratedViewReflexProposeRequest{
		DefinitionID:   bound.Definition.DefinitionID,
		Name:           "安全边界规则",
		Recipient:      "master",
		RelativeWindow: "7d",
		Trigger: model.ReflexTriggerSpec{
			Kind:     model.ReflexTriggerSchedule,
			CronExpr: "0 8 * * *",
			Timezone: "UTC",
		},
	})
	if pErr != nil {
		t.Fatalf("Propose: %v", pErr)
	}

	// Mint real scoped segment tokens for branch fork, task segment, and dream segment.
	asCaller := func(g SegmentAttemptGrant) model.CallerIdentity {
		return model.CallerIdentity{
			Kind:      model.CallerSegmentAttempt,
			ID:        g.SegmentID + "/" + g.AttemptID,
			SegmentID: g.SegmentID,
			AttemptID: g.AttemptID,
			Workspace: g.Scope.Workspace,
			Scope:     g.Scope,
		}
	}
	forkScope := model.DefaultSegmentScope(model.SegmentRoleBranch, "proj-alpha", "")
	forkScope.RestrictProjects = true
	forkScope.AllowedProjects = []string{"proj-alpha"}
	forkGrant, err := eng.auth.IssueSegmentAttempt("seg-fork-1", "att-fork-1", forkScope)
	if err != nil {
		t.Fatalf("IssueSegmentAttempt(branch): %v", err)
	}
	otherForkScope := model.DefaultSegmentScope(model.SegmentRoleBranch, "proj-beta", "")
	otherForkScope.RestrictProjects = true
	otherForkScope.AllowedProjects = []string{"proj-beta"}
	otherForkGrant, err := eng.auth.IssueSegmentAttempt("seg-fork-beta", "att-fork-2", otherForkScope)
	if err != nil {
		t.Fatalf("IssueSegmentAttempt(other branch): %v", err)
	}
	taskGrant, err := eng.auth.IssueSegmentAttempt("seg-task-1", "att-task-1", model.DefaultSegmentScope(model.SegmentRoleTask, "proj-alpha", "t-sec-1"))
	if err != nil {
		t.Fatalf("IssueSegmentAttempt(task): %v", err)
	}
	dreamGrant, err := eng.auth.IssueSegmentAttempt("seg-dream-1", "att-dream-1", model.DefaultSegmentScope(model.SegmentRoleDream, "proj-alpha", ""))
	if err != nil {
		t.Fatalf("IssueSegmentAttempt(dream): %v", err)
	}

	// Revoked temporary token.
	revokedGrant, err := eng.auth.IssueSegmentAttempt("seg-revoked", "att-rev", model.DefaultSegmentScope(model.SegmentRoleMain, "proj-alpha", ""))
	if err != nil {
		t.Fatalf("IssueSegmentAttempt(revoked): %v", err)
	}
	eng.auth.RevokeAttempt(revokedGrant.SegmentID, revokedGrant.AttemptID)

	// None of these restricted/non-owner callers may enable persistent rules or mint grants.
	unauthorizedCallers := []struct {
		name   string
		caller model.CallerIdentity
	}{
		{"restricted_fork_branch", asCaller(forkGrant)},
		{"task_segment", asCaller(taskGrant)},
		{"dream_segment", asCaller(dreamGrant)},
		{"revoked_token", asCaller(revokedGrant)},
		{"unauthenticated_local_cli_standalone", model.CallerIdentity{Kind: model.CallerLocalCLI, ID: "cli"}},
	}
	for _, tc := range unauthorizedCallers {
		t.Run(tc.name, func(t *testing.T) {
			if _, gErr := eng.CreateReflexGrant(tc.caller, model.ReflexGrantCreateRequest{
				Basis:          "forged",
				Workspace:      "proj-alpha",
				AllowedActions: []model.ActionName{model.ActionTaskList},
				AllowNotify:    true,
			}); gErr == nil {
				t.Fatalf("%s must not be able to create durable ReflexAuthGrant", tc.name)
			}
			if _, enErr := eng.EnableGeneratedViewReflex(tc.caller, model.GeneratedViewReflexEnableRequest{
				CandidateID:             prop.Candidate.ID,
				ExpectedCandidateDigest: prop.CandidateDigest,
				CreateGrant:             &model.GeneratedViewReflexGrantSpec{Basis: "forged"},
			}); enErr == nil {
				t.Fatalf("%s must not be able to enable persistent reflex rule", tc.name)
			}
			if _, rejErr := eng.RejectGeneratedViewReflexCandidate(tc.caller, model.GeneratedViewReflexRejectRequest{
				CandidateID: prop.Candidate.ID,
				Reason:      "forged reject",
			}); rejErr == nil {
				t.Fatalf("%s must not be able to reject owner candidate", tc.name)
			}
		})
	}

	// Dream, Task, and cross-workspace Branch segments also cannot propose from proj-alpha's view.
	for _, tc := range []struct {
		name   string
		caller model.CallerIdentity
	}{
		{"dream_propose", asCaller(dreamGrant)},
		{"task_propose", asCaller(taskGrant)},
		{"cross_ws_fork_propose", asCaller(otherForkGrant)},
		{"revoked_propose", asCaller(revokedGrant)},
	} {
		if _, err := eng.ProposeGeneratedViewReflexCandidate(context.Background(), tc.caller, model.GeneratedViewReflexProposeRequest{
			DefinitionID: bound.Definition.DefinitionID,
			Name:         "unauthorized propose",
			Recipient:    "master",
			Trigger:      model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, CronExpr: "0 8 * * *", Timezone: "UTC"},
		}); err == nil {
			t.Fatalf("%s must not be allowed to propose from proj-alpha view", tc.name)
		}
	}

	if rules, _ := eng.store.ListReflexRules(true); len(rules) != 0 {
		t.Fatalf("expected 0 rules after unauthorized attempts, got %d", len(rules))
	}
}

// TestGV07_2_CandidateModifiedAfterReviewBlocksEnable verifies that modifying
// a candidate after owner review invalidates ExpectedCandidateDigest and blocks
// enabling fail-closed with zero notifications, zero rules, and zero dedup usage.
func TestGV07_2_CandidateModifiedAfterReviewBlocksEnable(t *testing.T) {
	dataDir := t.TempDir()
	startTime := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	clk := newFakeClock(startTime)
	eng := newP212Engine(t, dataDir, clk, &p212CountingACPFactory{}, true)
	defer func() { _ = eng.Close() }()
	owner := p212OwnerCaller()
	mainSeg := eng.Snapshot().Segment.SegmentID

	seedGV07TaskAt(t, eng, model.ManagedTask{ID: "t-mod-1", Workspace: "proj-alpha", Title: "fail", Status: "failed"}, startTime.Add(-time.Hour))
	bound, _ := bindGV07VerifiedTaskView(t, eng, owner, "proj-alpha", mainSeg, mainSeg+"#001", "dv-mod", 7)

	prop, pErr := eng.ProposeGeneratedViewReflexCandidate(context.Background(), owner, model.GeneratedViewReflexProposeRequest{
		DefinitionID:   bound.Definition.DefinitionID,
		Name:           "候选版本校验",
		Recipient:      "master",
		RelativeWindow: "7d",
		Trigger: model.ReflexTriggerSpec{
			Kind:     model.ReflexTriggerSchedule,
			CronExpr: "0 8 * * *",
			Timezone: "Asia/Shanghai",
		},
	})
	if pErr != nil {
		t.Fatalf("Propose: %v", pErr)
	}

	// Simulate candidate being altered after review ("候选被改").
	cand, found, err := eng.store.GetReflexCandidate(prop.Candidate.ID)
	if err != nil || !found {
		t.Fatalf("GetReflexCandidate: found=%v err=%v", found, err)
	}
	cand.Scope.RelativeWindow = "30d"
	if err := eng.store.UpdateReflexCandidate(cand); err != nil {
		t.Fatalf("UpdateReflexCandidate: %v", err)
	}

	// Enabling with the previously reviewed digest MUST fail closed!
	_, enErr := eng.EnableGeneratedViewReflex(owner, model.GeneratedViewReflexEnableRequest{
		CandidateID:             prop.Candidate.ID,
		ExpectedCandidateDigest: prop.CandidateDigest,
		CreateGrant:             &model.GeneratedViewReflexGrantSpec{Basis: "reviewed earlier"},
	})
	if enErr == nil || enErr.Code != "candidate_modified" {
		t.Fatalf("expected candidate_modified error, got %v", enErr)
	}

	// Overly broad write-capable or workspace-unrestricted existing grant MUST also fail closed!
	freshDigest := model.ComputeReflexCandidateDigest(cand)
	writeGrant, wgErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:          "broad write grant",
		Workspace:      "proj-alpha",
		AllowedActions: []model.ActionName{model.ActionTaskList, model.ActionTaskUpdate},
		AllowNotify:    true,
		AllowWrite:     true,
	})
	if wgErr != nil {
		t.Fatalf("CreateReflexGrant(write): %v", wgErr)
	}
	if _, err := eng.EnableGeneratedViewReflex(owner, model.GeneratedViewReflexEnableRequest{
		CandidateID:             prop.Candidate.ID,
		ExpectedCandidateDigest: freshDigest,
		GrantID:                 writeGrant.ID,
	}); err == nil || err.Code != "grant_too_broad" {
		t.Fatalf("expected grant_too_broad for write-capable grant, got %v", err)
	}
	unrestrictedGrant, ugErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:          "unrestricted workspace grant",
		AllowedActions: []model.ActionName{model.ActionTaskList},
		AllowNotify:    true,
		AllowWrite:     false,
	})
	if ugErr != nil {
		t.Fatalf("CreateReflexGrant(unrestricted): %v", ugErr)
	}
	if _, err := eng.EnableGeneratedViewReflex(owner, model.GeneratedViewReflexEnableRequest{
		CandidateID:             prop.Candidate.ID,
		ExpectedCandidateDigest: freshDigest,
		GrantID:                 unrestrictedGrant.ID,
	}); err == nil || err.Code != "grant_too_broad" {
		t.Fatalf("expected grant_too_broad for workspace-unrestricted grant, got %v", err)
	}
	if rules, _ := eng.store.ListReflexRules(true); len(rules) != 0 {
		t.Fatalf("modified candidate / broad grant must create 0 rules, got %d", len(rules))
	}
	if runs, _ := eng.store.ListReflexRuleRuns(""); len(runs) != 0 {
		t.Fatalf("modified candidate / broad grant must consume 0 dedup records, got %d", len(runs))
	}
}

// TestGV07_2_DuplicateEventsGrantNarrowingPauseExpiryAndImmediateRevocation
// verifies GV-07-2:
//   - Duplicate task.failed events deduplicate strictly by business key (1 notification).
//   - Narrowing grant (AllowNotify=false) immediately blocks subsequent calls & rollback.
//   - Pausing across a due scheduled slot produces 0 fires while paused, and resuming
//     schedules ONLY the next future slot without backfilling missed/completed slots.
//   - Expiring during pause blocks resume fail-closed (`rule_expired`).
//   - Immediate revocation blocks subsequent fires across Core restart & rollback.
func TestGV07_2_DuplicateEventsGrantNarrowingPauseExpiryAndImmediateRevocation(t *testing.T) {
	dataDir := t.TempDir()
	shanghai, _ := time.LoadLocation("Asia/Shanghai")
	startTime := time.Date(2026, 12, 18, 7, 30, 0, 0, shanghai)
	clk := newFakeClock(startTime)
	acp := &p212CountingACPFactory{}
	eng := newP212Engine(t, dataDir, clk, acp, true)
	owner := p212OwnerCaller()
	mainSeg := eng.Snapshot().Segment.SegmentID

	seedGV07TaskAt(t, eng, model.ManagedTask{ID: "t-ev-1", Workspace: "proj-alpha", Title: "ci test", Status: "failed", FailureReason: "test_failed"}, startTime.Add(-time.Hour))
	bound, _ := bindGV07VerifiedTaskView(t, eng, owner, "proj-alpha", mainSeg, mainSeg+"#001", "dv-ev", 7)

	// --- Part A: Duplicate events & grant narrowing ---
	evProp, pErr := eng.ProposeGeneratedViewReflexCandidate(context.Background(), owner, model.GeneratedViewReflexProposeRequest{
		DefinitionID: bound.Definition.DefinitionID,
		Name:         "失败事件实时通知",
		Recipient:    "master",
		Trigger: model.ReflexTriggerSpec{
			Kind:        model.ReflexTriggerEvent,
			EventType:   "task.failed",
			DedupFields: []string{"task_id", "attempt_id"},
		},
	})
	if pErr != nil {
		t.Fatalf("Propose event reflex: %v", pErr)
	}
	evEn, enErr := eng.EnableGeneratedViewReflex(owner, model.GeneratedViewReflexEnableRequest{
		CandidateID:             evProp.Candidate.ID,
		ExpectedCandidateDigest: evProp.CandidateDigest,
		CreateGrant:             &model.GeneratedViewReflexGrantSpec{Basis: "event notify approved"},
	})
	if enErr != nil {
		t.Fatalf("Enable event reflex: %v", enErr)
	}

	clk.Advance(time.Minute)
	ev1 := model.ReflexEvent{
		EventID:   "ev-dup-a",
		Kind:      "task.failed",
		Workspace: "proj-alpha",
		TargetID:  "t-ev-1",
		Timestamp: clk.Now().UTC(),
		Data:      map[string]any{"task_id": "t-ev-1", "attempt_id": "att-1", "failure_reason": "test_failed"},
	}
	res1, dErr1 := eng.DispatchReflexEvent(context.Background(), owner, ev1)
	if dErr1 != nil || len(res1.Runs) != 1 || res1.Runs[0].Status != model.ReflexRuleRunSucceeded || !res1.Runs[0].NotificationSent {
		t.Fatalf("expected 1 succeeded event run, got res=%+v err=%v", res1, dErr1)
	}
	// Duplicate business event with different EventID but same (task_id, attempt_id) -> skipped!
	ev1Dup := ev1
	ev1Dup.EventID = "ev-dup-b"
	res2, dErr2 := eng.DispatchReflexEvent(context.Background(), owner, ev1Dup)
	if dErr2 != nil || len(res2.Runs) != 1 || res2.Runs[0].Status != model.ReflexRuleRunSkipped || res2.Runs[0].Reason != "duplicate_business_trigger" {
		t.Fatalf("expected duplicate_business_trigger skip, got res=%+v err=%v", res2, dErr2)
	}

	// Narrow grant: remove AllowNotify! Subsequent event MUST be blocked_auth with 0 notifications!
	falseVal := false
	if _, nErr := eng.NarrowReflexGrant(owner, evEn.Grant.ID, model.ReflexGrantNarrowRequest{
		AllowNotify: &falseVal,
		Reason:      "narrowed notify permission",
	}); nErr != nil {
		t.Fatalf("NarrowReflexGrant: %v", nErr)
	}
	evNext := model.ReflexEvent{
		EventID:   "ev-after-narrow",
		Kind:      "task.failed",
		Workspace: "proj-alpha",
		TargetID:  "t-ev-1",
		Timestamp: clk.Now().UTC().Add(time.Minute),
		Data:      map[string]any{"task_id": "t-ev-1", "attempt_id": "att-2", "failure_reason": "test_failed"},
	}
	res3, dErr3 := eng.DispatchReflexEvent(context.Background(), owner, evNext)
	if dErr3 != nil || len(res3.Runs) != 1 || res3.Runs[0].Status != model.ReflexRuleRunBlockedAuth || res3.Runs[0].NotificationSent {
		t.Fatalf("expected blocked_auth after narrowing grant, got res=%+v err=%v", res3, dErr3)
	}
	// Rollback to v1 MUST NOT restore the narrowed grant!
	if _, rbErr := eng.RollbackReflexRule(owner, evEn.Rule.ID, model.ReflexRuleRollbackRequest{TargetVersion: 1, Reason: "try bypass narrow"}); rbErr == nil || rbErr.Code != "notify_not_permitted" {
		t.Fatalf("expected rollback blocked by narrowed grant, got %v", rbErr)
	}

	// --- Part B: Pause across due slot, resume without backfill, expire during pause ---
	schedProp, spErr := eng.ProposeGeneratedViewReflexCandidate(context.Background(), owner, model.GeneratedViewReflexProposeRequest{
		DefinitionID:   bound.Definition.DefinitionID,
		Name:           "暂停恢复不补发测试",
		Recipient:      "master",
		RelativeWindow: "7d",
		Trigger: model.ReflexTriggerSpec{
			Kind:     model.ReflexTriggerSchedule,
			CronExpr: "0 8 * * *",
			Timezone: "Asia/Shanghai",
		},
	})
	if spErr != nil {
		t.Fatalf("Propose schedule: %v", spErr)
	}
	schedEn, seErr := eng.EnableGeneratedViewReflex(owner, model.GeneratedViewReflexEnableRequest{
		CandidateID:             schedProp.Candidate.ID,
		ExpectedCandidateDigest: schedProp.CandidateDigest,
		CreateGrant:             &model.GeneratedViewReflexGrantSpec{Basis: "schedule pause test"},
	})
	if seErr != nil {
		t.Fatalf("Enable schedule: %v", seErr)
	}

	// Pause BEFORE 08:00.
	if _, pauseErr := eng.PauseReflexRule(owner, schedEn.Rule.ID, "paused before 08:00"); pauseErr != nil {
		t.Fatalf("PauseReflexRule: %v", pauseErr)
	}
	// Advance past 08:00 (to 09:00) and tick -> MUST NOT fire while paused!
	clk.Set(time.Date(2026, 12, 18, 9, 0, 0, 0, shanghai))
	eng.runSchedulerTick(context.Background())
	if runs, _ := eng.store.ListReflexRuleRuns(schedEn.Rule.ID); len(runs) != 0 {
		t.Fatalf("paused rule must not fire when slot becomes due, got %d runs", len(runs))
	}
	// Resume at 09:00 -> MUST schedule Day 2 08:00, NOT backfill Day 1 08:00!
	resumed, resErr := eng.ResumeReflexRule(owner, schedEn.Rule.ID, "resumed at 09:00")
	if resErr != nil {
		t.Fatalf("ResumeReflexRule: %v", resErr)
	}
	wantDay2 := time.Date(2026, 12, 19, 8, 0, 0, 0, shanghai).UTC()
	if !resumed.NextFireAt.Equal(wantDay2) {
		t.Fatalf("resumed rule must point to next future slot %s, got %s", wantDay2, resumed.NextFireAt)
	}
	clk.Advance(time.Minute)
	eng.runSchedulerTick(context.Background())
	if runs, _ := eng.store.ListReflexRuleRuns(schedEn.Rule.ID); len(runs) != 0 {
		t.Fatalf("resumed rule must NOT backfill missed 08:00 slot, got %d runs", len(runs))
	}

	// Expire during pause ("暂停中到期"):
	shortExp := clk.Now().Add(2 * time.Hour).UTC()
	expProp, _ := eng.ProposeGeneratedViewReflexCandidate(context.Background(), owner, model.GeneratedViewReflexProposeRequest{
		DefinitionID: bound.Definition.DefinitionID,
		Name:         "暂停中到期规则",
		Recipient:    "master",
		Trigger:      model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, CronExpr: "0 8 * * *", Timezone: "Asia/Shanghai"},
		ExitCondition: model.ReflexExitCondition{
			ExpiresAt: &shortExp,
		},
	})
	expEn, eErr := eng.EnableGeneratedViewReflex(owner, model.GeneratedViewReflexEnableRequest{
		CandidateID:             expProp.Candidate.ID,
		ExpectedCandidateDigest: expProp.CandidateDigest,
		CreateGrant:             &model.GeneratedViewReflexGrantSpec{Basis: "short expiry test"},
	})
	if eErr != nil {
		t.Fatalf("Enable expiring rule: %v", eErr)
	}
	if _, err := eng.PauseReflexRule(owner, expEn.Rule.ID, "pause before expiry"); err != nil {
		t.Fatalf("Pause expiring rule: %v", err)
	}
	clk.Set(shortExp.Add(time.Minute))
	if _, rErr := eng.ResumeReflexRule(owner, expEn.Rule.ID, "resume after expiry"); rErr == nil || rErr.Code != "rule_expired" {
		t.Fatalf("expected rule_expired when resuming a rule that expired during pause, got %v", rErr)
	}

	// --- Part C: Immediate revocation survives restart & blocks subsequent execution ---
	if _, revErr := eng.RevokeReflexRule(owner, schedEn.Rule.ID, "owner revoked immediately"); revErr != nil {
		t.Fatalf("RevokeReflexRule: %v", revErr)
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	eng2 := newP212Engine(t, dataDir, clk, acp, true)
	defer func() { _ = eng2.Close() }()

	// Advance to Day 2 08:05 -> revoked rule MUST NOT fire!
	clk.Set(wantDay2.Add(5 * time.Minute))
	eng2.runSchedulerTick(context.Background())
	if runs, _ := eng2.store.ListReflexRuleRuns(schedEn.Rule.ID); len(runs) != 0 {
		t.Fatalf("revoked rule must never fire after restart, got %d runs", len(runs))
	}
	if _, rbErr := eng2.RollbackReflexRule(owner, schedEn.Rule.ID, model.ReflexRuleRollbackRequest{TargetVersion: 1}); rbErr == nil || rbErr.Code != "rule_revoked" {
		t.Fatalf("expected rule_revoked on rollback after revocation, got %v", rbErr)
	}
	if acp.starts.Load() != 0 || acp.prompts.Load() != 0 {
		t.Fatalf("expected 0 model calls, got starts=%d prompts=%d", acp.starts.Load(), acp.prompts.Load())
	}
}

// TestGV07_2_IndependentLifecycleFromPinUnpinAndCardRetention verifies:
//   - Pinning NEVER creates a persistent reflex rule.
//   - Unpinning NEVER stops an enabled rule (and reports active linked rules); rule keeps firing!
//   - Revoking a rule NEVER deletes the card, historical message binding, snapshot, or pinned entry.
func TestGV07_2_IndependentLifecycleFromPinUnpinAndCardRetention(t *testing.T) {
	dataDir := t.TempDir()
	shanghai, _ := time.LoadLocation("Asia/Shanghai")
	startTime := time.Date(2026, 12, 18, 7, 30, 0, 0, shanghai)
	clk := newFakeClock(startTime)
	eng := newP212Engine(t, dataDir, clk, &p212CountingACPFactory{}, true)
	defer func() { _ = eng.Close() }()
	owner := p212OwnerCaller()
	mainSeg := eng.Snapshot().Segment.SegmentID

	seedGV07TaskAt(t, eng, model.ManagedTask{ID: "t-pin-1", Workspace: "proj-alpha", Title: "fail", Status: "failed", FailureReason: "test_failed"}, startTime.Add(-2*time.Hour))
	bound, _ := bindGV07VerifiedTaskView(t, eng, owner, "proj-alpha", mainSeg, mainSeg+"#001", "dv-pin", 7)
	defID := bound.Definition.DefinitionID

	// 1. Pin first -> MUST create 0 reflex rules!
	pin1, created, err := eng.PinGeneratedView(owner, model.ViewPinRequest{
		WorkspaceID:  "proj-alpha",
		DefinitionID: defID,
		Label:        "失败任务快捷入口",
	})
	if err != nil || !created {
		t.Fatalf("PinGeneratedView: err=%v created=%v", err, created)
	}
	if rules, _ := eng.store.ListReflexRules(true); len(rules) != 0 {
		t.Fatalf("pinning must NEVER create a reflex rule, got %d", len(rules))
	}

	// 2. Propose & enable persistent rule independently.
	prop, pErr := eng.ProposeGeneratedViewReflexCandidate(context.Background(), owner, model.GeneratedViewReflexProposeRequest{
		DefinitionID:   defID,
		Name:           "独立于固定的每日汇总",
		Recipient:      "master",
		RelativeWindow: "7d",
		Trigger:        model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, CronExpr: "0 8 * * *", Timezone: "Asia/Shanghai"},
	})
	if pErr != nil {
		t.Fatalf("Propose: %v", pErr)
	}
	if !prop.Review.SourcePinned {
		t.Fatalf("expected SourcePinned=true when view is pinned")
	}
	en, enErr := eng.EnableGeneratedViewReflex(owner, model.GeneratedViewReflexEnableRequest{
		CandidateID:             prop.Candidate.ID,
		ExpectedCandidateDigest: prop.CandidateDigest,
		CreateGrant:             &model.GeneratedViewReflexGrantSpec{Basis: "independent rule"},
	})
	if enErr != nil {
		t.Fatalf("Enable: %v", enErr)
	}

	// Attach non-granting nav ref to pin, then UNPIN!
	pin2, _, err := eng.PinGeneratedView(owner, model.ViewPinRequest{
		WorkspaceID:  "proj-alpha",
		DefinitionID: defID,
		Label:        "失败任务快捷入口",
		RuleRefs:     []model.PinnedViewRuleNavRef{{RuleID: en.Rule.ID, RuleName: en.Rule.Name, GrantsAuthority: false}},
	})
	if err != nil {
		t.Fatalf("update pin with RuleRefs: %v", err)
	}
	unpinRes, uErr := eng.UnpinGeneratedView(owner, model.ViewUnpinRequest{
		WorkspaceID: "proj-alpha",
		PinID:       pin2.PinID,
	})
	if uErr != nil {
		t.Fatalf("UnpinGeneratedView: %v", uErr)
	}
	if !unpinRes.Removed || !unpinRes.RulesPreserved || !unpinRes.HistoryPreserved || !strings.Contains(unpinRes.LinkedRulesNotice, "独立运行") {
		t.Fatalf("unexpected unpin result: %+v", unpinRes)
	}

	// Advance to 08:00 after unpinning -> rule STILL fires cleanly!
	clk.Set(time.Date(2026, 12, 18, 8, 0, 5, 0, shanghai))
	eng.runSchedulerTick(context.Background())
	var runs []model.ReflexRuleRun
	waitForCondition(t, 2*time.Second, "unpinned scheduled reflex run succeeded", func() bool {
		runs, _ = eng.store.ListReflexRuleRuns(en.Rule.ID)
		return len(runs) == 1 && runs[0].Status == model.ReflexRuleRunSucceeded
	})
	if len(runs) != 1 || runs[0].Status != model.ReflexRuleRunSucceeded {
		t.Fatalf("unpinning must NOT stop enabled rule; expected 1 succeeded run, got %+v", runs)
	}

	// Re-pin the view, then REVOKE the rule -> card, snapshot, history & pin MUST stay intact!
	pinAgain, _, err := eng.PinGeneratedView(owner, model.ViewPinRequest{
		WorkspaceID:  "proj-alpha",
		DefinitionID: defID,
		Label:        "撤销后仍保留",
	})
	if err != nil {
		t.Fatalf("re-pin: %v", err)
	}
	if _, revErr := eng.RevokeReflexRule(owner, en.Rule.ID, "revoke rule only"); revErr != nil {
		t.Fatalf("RevokeReflexRule: %v", revErr)
	}

	// Verify card, historical binding, snapshot, and pinned entry are ALL preserved and readable offline!
	if _, okHist, hErr := eng.store.GetGeneratedViewMessageBinding(bound.Definition.SourceKey); hErr != nil || !okHist {
		t.Fatalf("historical message binding must survive rule revocation: ok=%v err=%v", okHist, hErr)
	}
	reopened, rErr := eng.ReopenPinnedGeneratedView(owner, model.ViewPinReopenRequest{
		WorkspaceID: "proj-alpha",
		PinID:       pinAgain.PinID,
	})
	if rErr != nil || !reopened.OfflineReadable || reopened.QueryExecuted || reopened.Resolved.Snapshot.SnapshotID != bound.Snapshot.SnapshotID {
		t.Fatalf("pinned view & card snapshot must remain intact after rule revocation: reopened=%+v err=%v", reopened, rErr)
	}
	_ = pin1
}

// TestGV07_2_P402ReadOnlyPRTrackingRegressionSample verifies the Issue #87 &
// generated-views.md §6 P4-02 (#33) read-only regression sample:
// new commit invalidates old approval, shows pending review only, and strictly
// denies comment, push, and merge permissions.
func TestGV07_2_P402ReadOnlyPRTrackingRegressionSample(t *testing.T) {
	dataDir := t.TempDir()
	startTime := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	clk := newFakeClock(startTime)
	acp := &p212CountingACPFactory{}
	eng := newP402ModelFreeEngine(t, dataDir, clk, acp)
	defer func() { _ = eng.Close() }()
	owner := p212OwnerCaller()

	fixture := newP402ReplayMCPFixture("gv07-pr-ro")
	registerP402ReadOnlyMCP(t, eng, owner, "gv07-pr-ro", "proj-alpha", fixture)

	// Commit sha-1 had alice approval + checks; then new commit sha-2 is pushed!
	fixture.SetPayload(map[string]any{
		"object_ref": "pr:klarkxy/dorothy#33",
		"repo":       "klarkxy/dorothy",
		"pr_number":  33,
		"title":      "PR #33 read-only regression sample",
		"state":      "open",
		"head_sha":   "sha-2",
		"commit_seq": 2,
		"url":        "https://github.com/klarkxy/dorothy/pull/33",
		"reviews": []any{
			map[string]any{"reviewer": "alice", "state": "APPROVED", "commit_sha": "sha-1"},
		},
		"checks": map[string]any{"ci/test": "passed"},
	})

	spec := model.PRTrackingSpec{
		Name:              "GV-07 P4-02 Read-Only Regression",
		Workspace:         "proj-alpha",
		Recipient:         "master",
		Repo:              "klarkxy/dorothy",
		PRNumber:          33,
		InitialHeadSHA:    "sha-1",
		RequiredReviewers: []string{"alice"},
		RequiredChecks:    []string{"ci/test"},
		Connection:        "gv07-pr-ro",
		Operation:         "pr-view",
		DirectEvidenceURL: "https://github.com/klarkxy/dorothy/pull/33",
		SimulatedReplay:   true,
	}

	// 1. Read-only query on sha-2: old approval on sha-1 MUST be invalidated -> Ready=false, pending alice!
	qRep, qErr := eng.QueryPRStatusViaReflex(context.Background(), owner, spec)
	if qErr != nil {
		t.Fatalf("QueryPRStatusViaReflex: %v", qErr)
	}
	if qRep.Ready || !slices.Contains(qRep.MissingReviewers, "alice") {
		t.Fatalf("expected sha-1 approval invalidated on sha-2 (pending alice), got %+v", qRep)
	}

	// 2. Persistent read-only rule MUST have AllowWrite=false and MUST reject comment/push/merge!
	rec, rule, cErr := eng.CreatePRTrackingRule(owner, spec)
	if cErr != nil {
		t.Fatalf("CreatePRTrackingRule: %v", cErr)
	}
	grant, okGrant, gErr := eng.store.GetReflexGrant(rule.GrantID)
	if gErr != nil || !okGrant || grant.AllowWrite || !grant.AllowNotify {
		t.Fatalf("PR tracking grant must be strictly read-only + notify-only: ok=%v err=%v grant=%+v", okGrant, gErr, grant)
	}
	if rec.PermissionBoundary.AllowComment || rec.PermissionBoundary.AllowPush || rec.PermissionBoundary.AllowMerge {
		t.Fatalf("PR tracking permission boundary must deny comment/push/merge: %+v", rec.PermissionBoundary)
	}

	for _, forbiddenVerb := range []string{"comment", "push", "merge"} {
		badSpec := spec
		badSpec.Operation = "pr-" + forbiddenVerb
		if _, _, err := eng.CreatePRTrackingRule(owner, badSpec); err == nil {
			t.Fatalf("PR tracking rule must reject %q operation", forbiddenVerb)
		}
	}

	// Also verify HTTP action gateway payload for view.reflex.enable rejects unknown/write attempts cleanly.
	rawBad, _ := json.Marshal(map[string]any{"candidate_id": "cand-missing", "expected_candidate_digest": "deadbeef", "raw_script": "gh pr merge 33"})
	if _, execErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionViewReflexEnable,
		Params: rawBad,
	}); execErr == nil || execErr.Code != "forbidden_view_reflex_content" {
		t.Fatalf("expected forbidden_view_reflex_content on script injection, got %v", execErr)
	}
	if acp.starts.Load() != 0 || acp.prompts.Load() != 0 {
		t.Fatalf("expected 0 model calls in P4-02 regression sample")
	}
}
