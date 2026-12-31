package core

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"dorothy/internal/model"
)

func TestP212_Round3_IntersectGrantAndRuleTargetsFailClosed(t *testing.T) {
	// 1. Whitespace-only rule target must NOT turn grantTargets into empty (unrestricted).
	got, ok := intersectGrantAndRuleTargets([]string{"task-1"}, []string{"   ", ""})
	if !ok || len(got) != 1 || got[0] != "task-1" {
		t.Fatalf("expected [task-1], ok=true for whitespace rule targets, got %v, ok=%v", got, ok)
	}

	// 2. Disjoint non-empty grant and rule targets must fail closed (ok=false), never return empty unrestricted slice.
	got, ok = intersectGrantAndRuleTargets([]string{"task-1"}, []string{"task-2"})
	if ok || len(got) != 0 {
		t.Fatalf("expected nil, ok=false for disjoint targets, got %v, ok=%v", got, ok)
	}

	// 3. Trimmed overlap succeeds with normalized targets.
	got, ok = intersectGrantAndRuleTargets([]string{" task-1 ", "task-2"}, []string{"task-2", "task-3"})
	if !ok || len(got) != 1 || got[0] != "task-2" {
		t.Fatalf("expected [task-2], ok=true for trimmed overlap, got %v, ok=%v", got, ok)
	}

	// 4. Both empty remains unrestricted (ok=true, len=0).
	got, ok = intersectGrantAndRuleTargets(nil, []string{"  "})
	if !ok || len(got) != 0 {
		t.Fatalf("expected empty, ok=true when both sides empty, got %v, ok=%v", got, ok)
	}
}

func TestP212_Round3_PartialRunBlocksSuccessNotificationAndEvent(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 19, 1, 0, 0, 0, time.UTC))
	eng := newP212Engine(t, t.TempDir(), clk, &p212CountingACPFactory{}, false)
	defer func() { _ = eng.Close() }()

	ctx := context.Background()
	owner := p212OwnerCaller()

	// Seed two tasks in ws-partial: task-allowed and task-forbidden.
	eng.RegisterTask(model.ManagedTask{ID: "task-allowed", Title: "task-forbidden", Workspace: "ws-partial", Status: "in_progress"})
	eng.RegisterTask(model.ManagedTask{ID: "task-forbidden", Title: "Task forbidden", Workspace: "ws-partial", Status: "in_progress"})

	// Grant allows task.list and task.report, but ONLY on task-allowed.
	grant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:          "owner authorized partial-failure guard test",
		Workspace:      "ws-partial",
		AllowedActions: []model.ActionName{model.ActionTaskList, model.ActionTaskReport},
		AllowedTargets: []string{"task-allowed"},
		AllowNotify:    true,
		AllowWrite:     true,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant: %v", gErr)
	}

	// Multi-step plan: step 0 lists tasks (succeeds), step 1 ForEach reports on every listed task
	// (fails with target_out_of_scope on task-forbidden -> ReflexRunPartial).
	rule, rErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name:    "partial-failure-guard",
		GrantID: grant.ID,
		Trigger: model.ReflexTriggerSpec{
			Kind:      model.ReflexTriggerEvent,
			EventType: "task.sync",
		},
		Scope: model.ReflexScopeSpec{
			Workspace:      "ws-partial",
			Recipient:      "master",
			AllowedActions: []model.ActionName{model.ActionTaskList, model.ActionTaskReport},
			TargetObjects:  []string{"task-allowed"},
		},
		Plan: model.TemporaryReflexRequest{
			Workspace: "ws-partial",
			Steps: []model.ReflexStep{
				{
					ID:        "list_tasks",
					Kind:      model.ReflexStepKindAction,
					Action:    model.ActionTaskList,
					Workspace: "ws-partial",
				},
				{
					ID:        "report_each",
					Kind:      model.ReflexStepKindForEach,
					Action:    model.ActionTaskReport,
					Workspace: "ws-partial",
					ForEach:   &model.ReflexForEachSpec{From: "list_tasks", TargetField: "title"},
					Params:    json.RawMessage(`{"summary":"synced"}`),
				},
			},
		},
		Notification: &model.ReflexNotificationSpec{
			Recipient:     "master",
			Title:         "should-not-fire",
			Template:      "all tasks reported",
			EmitEventType: "task.sync.done",
		},
	})
	if rErr != nil {
		t.Fatalf("CreateReflexRule: %v", rErr)
	}
	if _, eErr := eng.EnableReflexRule(owner, rule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID}); eErr != nil {
		t.Fatalf("EnableReflexRule: %v", eErr)
	}

	res, dErr := eng.DispatchReflexEvent(ctx, owner, model.ReflexEvent{
		EventID:   "ev-partial-1",
		Kind:      "task.sync",
		Workspace: "ws-partial",
		Timestamp: clk.Now().Add(time.Second),
	})
	if dErr != nil {
		t.Fatalf("DispatchReflexEvent: %v", dErr)
	}
	if len(res.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(res.Runs))
	}
	if res.Runs[0].Status != model.ReflexRuleRunBlockedAuth {
		t.Fatalf("expected ReflexRuleRunBlockedAuth for partial plan with target_out_of_scope, got %q (reason=%q)", res.Runs[0].Status, res.Runs[0].Reason)
	}
	if res.Runs[0].HistoryMsgID != "" {
		t.Fatalf("expected no notification history message on partial failure, got %q", res.Runs[0].HistoryMsgID)
	}

	// Verify rule was NOT finished and FireCount was NOT incremented.
	reloaded, ok, gErr2 := eng.store.GetReflexRule(rule.ID)
	if gErr2 != nil || !ok {
		t.Fatalf("GetReflexRule: ok=%v err=%v", ok, gErr2)
	}
	if reloaded.FireCount != 0 {
		t.Fatalf("expected FireCount=0 after partial failure, got %d", reloaded.FireCount)
	}
	if reloaded.Status != model.ReflexRuleEnabled {
		t.Fatalf("expected rule to remain enabled after partial failure, got %q", reloaded.Status)
	}
}

func TestP212_Round3_CandidateDefaultWorkspaceAndNotifEphemeralScan(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 19, 1, 0, 0, 0, time.UTC))
	eng := newP212Engine(t, t.TempDir(), clk, &p212CountingACPFactory{}, false)
	defer func() { _ = eng.Close() }()

	// 1. Restricted segment omitting Scope.Workspace inherits its own workspace instead of 403.
	segScope := model.DefaultSegmentScope(model.SegmentRoleTask, "ws-alpha", "")
	segScope.AllowedActions = append(segScope.AllowedActions, model.ActionReflexCandidateAdd)
	segAttempt, err := eng.auth.IssueSegmentAttempt("seg-alpha-r3", "att-1", segScope)
	if err != nil {
		t.Fatalf("IssueSegmentAttempt: %v", err)
	}
	segCaller := model.CallerIdentity{
		Kind:      model.CallerSegmentAttempt,
		ID:        segAttempt.SegmentID + "/" + segAttempt.AttemptID,
		SegmentID: segAttempt.SegmentID,
		AttemptID: segAttempt.AttemptID,
		Workspace: "ws-alpha",
		Scope:     segAttempt.Scope,
	}
	cand, cErr := eng.CreateReflexCandidate(segCaller, model.ReflexCandidateCreateRequest{
		Title:           "default-ws-cand",
		ProposedTrigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, CronExpr: "0 9 * * *", Timezone: "UTC"},
		Scope:           model.ReflexScopeSpec{}, // omitted workspace
		Plan:            p212FailureSummaryPlan("ws-alpha"),
	})
	if cErr != nil {
		t.Fatalf("expected omitted Scope.Workspace to inherit caller workspace, got %+v", cErr)
	}
	if cand.Scope.Workspace != "ws-alpha" {
		t.Fatalf("expected backfilled Scope.Workspace=ws-alpha, got %q", cand.Scope.Workspace)
	}

	// 2. ValidatePersistentReflexSpec rejects ephemeral tokens in notif.Title and notif.EmitEventData even when requireExplicitScope=false.
	trig := model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, CronExpr: "0 9 * * *", Timezone: "UTC"}
	plan := p212FailureSummaryPlan("ws-alpha")
	eligTitle := model.ValidatePersistentReflexSpec(trig, model.ReflexScopeSpec{Workspace: "ws-alpha"}, plan, nil, &model.ReflexNotificationSpec{
		Title: "token bearer secret123",
	}, "", "", false)
	if eligTitle.Eligible {
		t.Fatalf("expected ephemeral token in notif.Title to be rejected even in candidate mode")
	}
	eligData := model.ValidatePersistentReflexSpec(trig, model.ReflexScopeSpec{Workspace: "ws-alpha"}, plan, nil, &model.ReflexNotificationSpec{
		Title:         "clean",
		EmitEventData: map[string]any{"leak": "seg_12345"},
	}, "", "", false)
	if eligData.Eligible {
		t.Fatalf("expected ephemeral token in notif.EmitEventData to be rejected even in candidate mode")
	}
}
