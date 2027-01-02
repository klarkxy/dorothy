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

// TestGV07_GeminiRegression_RestartPreservesUnfilteredAndEmptySnapshotsWithoutDrift
// verifies PR #106 Gemini Review item #1:
//   - Declarative read-only query params (StatusFilter, TimeField, GroupBy, UnknownLabel)
//     persist in SnapshotBindingSpec across Core restart.
//   - An empty unfiltered snapshot NEVER silently defaults StatusFilter to "failed".
//   - An unfiltered snapshot whose rows happen to share a single status ("running")
//     NEVER silently locks StatusFilter onto "running".
//   - An explicitly filtered ("failed") snapshot preserves StatusFilter="failed" across restart.
func TestGV07_GeminiRegression_RestartPreservesUnfilteredAndEmptySnapshotsWithoutDrift(t *testing.T) {
	dataDir := t.TempDir()
	startTime := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	clk := newFakeClock(startTime)
	eng := newP212Engine(t, dataDir, clk, &p212CountingACPFactory{}, true)
	owner := p212OwnerCaller()
	mainSeg := eng.Snapshot().Segment.SegmentID

	bindWithStatus := func(wsID, statusFilter, groupBy, msgID, blockID string) string {
		t.Helper()
		tempRes := runGV06TaskSummaryReflex(t, eng, owner, wsID, statusFilter, 50)
		bindResp, bindErr := eng.RequestViewBinding(context.Background(), owner, model.ViewBindActionRequest{
			SourceExecutionID: tempRes.RunID,
			ResultStepID:      "summarize_tasks",
			AllowedFields:     []string{"id", "title", "status", "failure_reason", "updated_at"},
			WorkspaceID:       wsID,
			SegmentID:         mainSeg,
			TurnID:            "turn-reg-" + blockID,
			BlockID:           blockID,
			WindowDays:        7,
			GroupBy:           groupBy,
			UnknownLabel:      "未知",
		})
		if bindErr != nil {
			t.Fatalf("RequestViewBinding(%s): %v", blockID, bindErr)
		}
		rawSrc, layout := makeGV06Layout(t)
		srcKey := model.GeneratedViewSourceKey{
			WorkspaceID: wsID,
			SegmentID:   mainSeg,
			MessageID:   msgID,
			BlockID:     blockID,
		}
		created, err := eng.BindFinalizedGeneratedView(context.Background(), owner, FinalizeBoundGeneratedViewRequest{
			SourceKey: srcKey,
			TurnID:    "turn-reg-" + blockID,
			TicketID:  bindResp.TicketID,
			RawSource: rawSrc,
			Layout:    layout,
			Provenance: model.GeneratedViewProvenance{
				SourceKey:  srcKey,
				CallerKind: owner.Kind,
				CallerID:   owner.ID,
			},
			CreatedBy: owner.SourceLabel(),
		})
		if err != nil {
			t.Fatalf("BindFinalizedGeneratedView(%s): %v", blockID, err)
		}
		return created.Definition.DefinitionID
	}

	// Case A: Empty workspace, unfiltered query (statusFilter == "").
	defEmptyUnfiltered := bindWithStatus("ws-empty", "", "", mainSeg+"#101", "dv-empty")

	// Case B: Workspace with only "running" tasks, unfiltered query (statusFilter == "").
	seedGV07TaskAt(t, eng, model.ManagedTask{ID: "t-run-1", Workspace: "ws-running", Title: "active job", Status: "running"}, startTime.Add(-time.Hour))
	defRunningUnfiltered := bindWithStatus("ws-running", "", "", mainSeg+"#102", "dv-running")

	// Case C: Workspace with explicitly filtered statusFilter == "failed" and groupBy == "failure_reason".
	seedGV07TaskAt(t, eng, model.ManagedTask{ID: "t-fail-1", Workspace: "ws-failed", Title: "broken job", Status: "failed", FailureReason: "test_failed"}, startTime.Add(-time.Hour))
	defExplicitFailed := bindWithStatus("ws-failed", "failed", "failure_reason", mainSeg+"#103", "dv-failed")

	// Restart Core so in-memory gv06.views cache is completely cleared.
	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	eng2 := newP212Engine(t, dataDir, clk, &p212CountingACPFactory{}, true)
	defer func() { _ = eng2.Close() }()

	extractFetchStatus := func(plan model.TemporaryReflexRequest) string {
		for _, st := range plan.Steps {
			if st.ID == "fetch_tasks" && len(st.Params) > 0 {
				var p model.TaskListRequest
				if err := json.Unmarshal(st.Params, &p); err != nil {
					t.Fatalf("unmarshal fetch_tasks params: %v", err)
				}
				return p.Status
			}
		}
		t.Fatalf("fetch_tasks step not found in plan: %+v", plan)
		return ""
	}

	// Verify Case A: empty unfiltered snapshot stays status=="" (NEVER silently defaults to "failed"!).
	propEmpty, pErr := eng2.ProposeGeneratedViewReflexCandidate(context.Background(), owner, model.GeneratedViewReflexProposeRequest{
		DefinitionID: defEmptyUnfiltered,
		Name:         "重启后空视图保持未筛选",
		Recipient:    "master",
		Trigger:      model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, CronExpr: "0 8 * * *", Timezone: "UTC"},
	})
	if pErr != nil {
		t.Fatalf("Propose(empty unfiltered): %v", pErr)
	}
	if got := extractFetchStatus(propEmpty.Candidate.Plan); got != "" {
		t.Fatalf("empty unfiltered snapshot drifted status filter to %q (want empty)", got)
	}
	if !strings.Contains(strings.Join(propEmpty.Review.ChangesFromOneOffQuery, "\n"), "全部状态") {
		t.Fatalf("expected explicit unfiltered status note in review diff, got %v", propEmpty.Review.ChangesFromOneOffQuery)
	}

	// Verify Case B: unfiltered snapshot with only "running" rows stays status=="" (NEVER locks onto "running"!).
	propRunning, pErr := eng2.ProposeGeneratedViewReflexCandidate(context.Background(), owner, model.GeneratedViewReflexProposeRequest{
		DefinitionID: defRunningUnfiltered,
		Name:         "重启后运行中视图保持未筛选",
		Recipient:    "master",
		Trigger:      model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, CronExpr: "0 8 * * *", Timezone: "UTC"},
	})
	if pErr != nil {
		t.Fatalf("Propose(running unfiltered): %v", pErr)
	}
	if got := extractFetchStatus(propRunning.Candidate.Plan); got != "" {
		t.Fatalf("unfiltered snapshot with running rows drifted status filter to %q (want empty)", got)
	}

	// Verify Case C: explicitly filtered "failed" view preserves status=="failed" and group_by=="failure_reason".
	propFailed, pErr := eng2.ProposeGeneratedViewReflexCandidate(context.Background(), owner, model.GeneratedViewReflexProposeRequest{
		DefinitionID: defExplicitFailed,
		Name:         "重启后失败视图保留失败筛选",
		Recipient:    "master",
		Trigger:      model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, CronExpr: "0 8 * * *", Timezone: "UTC"},
	})
	if pErr != nil {
		t.Fatalf("Propose(explicit failed): %v", pErr)
	}
	if got := extractFetchStatus(propFailed.Candidate.Plan); got != "failed" {
		t.Fatalf("expected preserved status_filter=failed after restart, got %q", got)
	}
}

// TestGV07_GeminiRegression_ExistingGrantStrictLeastPrivilege verifies PR #106
// Gemini Review item #2 + bonus item:
//   - Existing GrantID with extra read-only actions ([task.list, task.get]) -> grant_too_broad.
//   - Existing GrantID with multiple workspaces ([proj-alpha, proj-beta]) -> grant_too_broad.
//   - Existing GrantID strictly scoped to [task.list] + single workspace [proj-alpha] +
//     AllowWrite=false + AllowNotify=true succeeds and returns real Review.IncludedFilters!
func TestGV07_GeminiRegression_ExistingGrantStrictLeastPrivilege(t *testing.T) {
	dataDir := t.TempDir()
	startTime := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	clk := newFakeClock(startTime)
	eng := newP212Engine(t, dataDir, clk, &p212CountingACPFactory{}, true)
	defer func() { _ = eng.Close() }()
	owner := p212OwnerCaller()
	mainSeg := eng.Snapshot().Segment.SegmentID

	seedGV07TaskAt(t, eng, model.ManagedTask{ID: "t-lp-1", Workspace: "proj-alpha", Title: "fail", Status: "failed", FailureReason: "test_failed"}, startTime.Add(-time.Hour))
	bound, _ := bindGV07VerifiedTaskView(t, eng, owner, "proj-alpha", mainSeg, mainSeg+"#201", "dv-lp", 7)

	prop, pErr := eng.ProposeGeneratedViewReflexCandidate(context.Background(), owner, model.GeneratedViewReflexProposeRequest{
		DefinitionID:   bound.Definition.DefinitionID,
		Name:           "最小权限授权校验",
		Recipient:      "master",
		RelativeWindow: "7d",
		Trigger:        model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, CronExpr: "0 8 * * *", Timezone: "UTC"},
		ExplicitFilters: []model.GeneratedViewReflexFilter{
			{Field: "failure_reason", Op: "eq", Value: "test_failed"},
		},
	})
	if pErr != nil {
		t.Fatalf("Propose: %v", pErr)
	}

	// 1. Multi-action read-only grant ([task.list, task.get]) -> rejected grant_too_broad!
	multiActGrant, err := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:             "multi-action read grant",
		Workspace:         "proj-alpha",
		AllowedWorkspaces: []string{"proj-alpha"},
		AllowedActions:    []model.ActionName{model.ActionTaskList, model.ActionTaskGet},
		AllowNotify:       true,
		AllowWrite:        false,
	})
	if err != nil {
		t.Fatalf("CreateReflexGrant(multi-action): %v", err)
	}
	if _, enErr := eng.EnableGeneratedViewReflex(owner, model.GeneratedViewReflexEnableRequest{
		CandidateID:             prop.Candidate.ID,
		ExpectedCandidateDigest: prop.CandidateDigest,
		GrantID:                 multiActGrant.ID,
	}); enErr == nil || enErr.Code != "grant_too_broad" {
		t.Fatalf("expected grant_too_broad for multi-action grant, got %v", enErr)
	}

	// 2. Multi-workspace grant ([proj-alpha, proj-beta]) -> rejected grant_too_broad!
	multiWSGrant, err := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:             "multi-workspace grant",
		AllowedWorkspaces: []string{"proj-alpha", "proj-beta"},
		AllowedActions:    []model.ActionName{model.ActionTaskList},
		AllowNotify:       true,
		AllowWrite:        false,
	})
	if err != nil {
		t.Fatalf("CreateReflexGrant(multi-ws): %v", err)
	}
	if _, enErr := eng.EnableGeneratedViewReflex(owner, model.GeneratedViewReflexEnableRequest{
		CandidateID:             prop.Candidate.ID,
		ExpectedCandidateDigest: prop.CandidateDigest,
		GrantID:                 multiWSGrant.ID,
	}); enErr == nil || enErr.Code != "grant_too_broad" {
		t.Fatalf("expected grant_too_broad for multi-workspace grant, got %v", enErr)
	}

	// 3. Strictly scoped least-privilege grant succeeds and preserves Review.IncludedFilters!
	exactGrant, err := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:             "strict single-workspace task.list notify-only grant",
		Workspace:         "proj-alpha",
		AllowedWorkspaces: []string{"proj-alpha"},
		AllowedActions:    []model.ActionName{model.ActionTaskList},
		AllowNotify:       true,
		AllowWrite:        false,
	})
	if err != nil {
		t.Fatalf("CreateReflexGrant(exact): %v", err)
	}
	enResp, enErr := eng.EnableGeneratedViewReflex(owner, model.GeneratedViewReflexEnableRequest{
		CandidateID:             prop.Candidate.ID,
		ExpectedCandidateDigest: prop.CandidateDigest,
		GrantID:                 exactGrant.ID,
	})
	if enErr != nil {
		t.Fatalf("Enable with exact least-privilege grant failed: %v", enErr)
	}
	if len(enResp.Review.IncludedFilters) != 1 || enResp.Review.IncludedFilters[0].Field != "failure_reason" || enResp.Review.IncludedFilters[0].Value != "test_failed" {
		t.Fatalf("expected real IncludedFilters in Enable response Review, got %+v", enResp.Review.IncludedFilters)
	}
	if !slices.Contains(enResp.Review.ChangesFromOneOffQuery, "显式纳入规则筛选：failure_reason eq \"test_failed\"") {
		t.Fatalf("expected explicit filter diff line in Enable response Review, got %v", enResp.Review.ChangesFromOneOffQuery)
	}
}

// TestGV07_GeminiRegression_DiscoverDoesNotFallbackLatestConfirmedRunToBlocked
// verifies PR #106 Gemini Review item #3:
// when a rule has only non-succeeded runs (e.g. blocked_auth), DiscoverGeneratedViewReflexRules
// MUST keep LatestConfirmedRun == nil while reporting LatestAttemptStatus separately.
func TestGV07_GeminiRegression_DiscoverDoesNotFallbackLatestConfirmedRunToBlocked(t *testing.T) {
	dataDir := t.TempDir()
	startTime := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	clk := newFakeClock(startTime)
	eng := newP212Engine(t, dataDir, clk, &p212CountingACPFactory{}, true)
	defer func() { _ = eng.Close() }()
	owner := p212OwnerCaller()
	mainSeg := eng.Snapshot().Segment.SegmentID

	seedGV07TaskAt(t, eng, model.ManagedTask{ID: "t-blk-1", Workspace: "proj-alpha", Title: "fail", Status: "failed"}, startTime.Add(-time.Hour))
	bound, _ := bindGV07VerifiedTaskView(t, eng, owner, "proj-alpha", mainSeg, mainSeg+"#301", "dv-blk", 7)

	prop, pErr := eng.ProposeGeneratedViewReflexCandidate(context.Background(), owner, model.GeneratedViewReflexProposeRequest{
		DefinitionID: bound.Definition.DefinitionID,
		Name:         "失败或阻断不冒充已确认结果",
		Recipient:    "master",
		Trigger:      model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent, EventType: "task.failed"},
	})
	if pErr != nil {
		t.Fatalf("Propose: %v", pErr)
	}
	en, enErr := eng.EnableGeneratedViewReflex(owner, model.GeneratedViewReflexEnableRequest{
		CandidateID:             prop.Candidate.ID,
		ExpectedCandidateDigest: prop.CandidateDigest,
		CreateGrant:             &model.GeneratedViewReflexGrantSpec{Basis: "test blocked attempt"},
	})
	if enErr != nil {
		t.Fatalf("Enable: %v", enErr)
	}

	// Revoke grant BEFORE any succeeded run so the only run is blocked_auth.
	if _, rErr := eng.RevokeReflexGrant(owner, en.Grant.ID, "revoked before first run"); rErr != nil {
		t.Fatalf("RevokeReflexGrant: %v", rErr)
	}
	clk.Advance(time.Minute)
	if _, dErr := eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID:   "ev-blocked-only",
		Kind:      "task.failed",
		Workspace: "proj-alpha",
		TargetID:  "t-blk-1",
		Timestamp: clk.Now().UTC(),
		Data:      map[string]any{"task_id": "t-blk-1", "attempt_id": "att-1"},
	}); dErr != nil {
		t.Fatalf("DispatchReflexEvent: %v", dErr)
	}

	disc, discErr := eng.DiscoverGeneratedViewReflexRules(owner, model.GeneratedViewReflexDiscoverRequest{
		WorkspaceID: "proj-alpha",
	})
	if discErr != nil {
		t.Fatalf("DiscoverGeneratedViewReflexRules: %v", discErr)
	}
	if len(disc.Items) != 1 {
		t.Fatalf("expected 1 discovered rule, got %d", len(disc.Items))
	}
	item := disc.Items[0]
	if item.LatestConfirmedRun != nil {
		t.Fatalf("LatestConfirmedRun must be nil when no run succeeded, got %+v", item.LatestConfirmedRun)
	}
	if item.LatestAttemptStatus != model.ReflexRuleRunBlockedAuth {
		t.Fatalf("expected LatestAttemptStatus=blocked_auth, got %q", item.LatestAttemptStatus)
	}
}
