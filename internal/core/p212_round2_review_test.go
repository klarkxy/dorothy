package core

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"dorothy/internal/model"
)

func TestP212_Round2_PRReadyConditionFailClosed(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC))
	eng := newP212Engine(t, t.TempDir(), clk, &p212CountingACPFactory{}, false)
	defer func() { _ = eng.Close() }()

	owner := p212OwnerCaller()
	grant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:          "owner authorized PR readiness notification",
		Workspace:      "ws-pr",
		AllowedTargets: []string{"pr:klarkxy/dorothy#57"},
		AllowNotify:    true,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant: %v", gErr)
	}

	rule, rErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name: "pr-57-ready",
		Trigger: model.ReflexTriggerSpec{
			Kind:      model.ReflexTriggerEvent,
			EventType: "pr.*",
		},
		Scope: model.ReflexScopeSpec{
			Workspace:     "ws-pr",
			TargetObjects: []string{"pr:klarkxy/dorothy#57"},
			Recipient:     "master",
		},
		Condition: &model.ReflexConditionSpec{
			Kind:              model.ReflexConditionPRReady,
			Repo:              "klarkxy/dorothy",
			PRNumber:          57,
			CurrentHeadSHA:    "sha-57",
			RequiredReviewers: []string{"alice"},
			RequiredChecks:    []string{"ci/test"},
		},
		Notification: &model.ReflexNotificationSpec{
			Title:     "PR #57 ready",
			Recipient: "master",
		},
		GrantID: grant.ID,
	})
	if rErr != nil {
		t.Fatalf("CreateReflexRule: %v", rErr)
	}
	if _, eErr := eng.EnableReflexRule(owner, rule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID}); eErr != nil {
		t.Fatalf("EnableReflexRule: %v", eErr)
	}

	ctx := context.Background()

	// 1. Omitted repo and pr_number with empty TargetID must fail closed.
	res, dErr := eng.DispatchReflexEvent(ctx, owner, model.ReflexEvent{
		EventID:   "ev-missing-both",
		Kind:      "pr.review",
		Workspace: "ws-pr",
		Timestamp: clk.Now().Add(time.Second),
		Data: map[string]any{
			"head_sha":     "sha-57",
			"reviewer":     "alice",
			"review_state": "approved",
			"check_name":   "ci/test",
			"status":       "passed",
		},
	})
	if dErr != nil {
		t.Fatalf("DispatchReflexEvent missing-both: %v", dErr)
	}
	if len(res.Runs) != 1 || res.Runs[0].Status != model.ReflexRuleRunSkipped || res.Runs[0].Reason != "unrelated_target" {
		t.Fatalf("expected unrelated_target skip for omitted repo/pr_number, got %+v", res.Runs)
	}

	// 2. Unparseable pr_number must fail closed even when TargetID matches.
	res, dErr = eng.DispatchReflexEvent(ctx, owner, model.ReflexEvent{
		EventID:   "ev-bad-prnum",
		Kind:      "pr.review",
		Workspace: "ws-pr",
		TargetID:  "pr:klarkxy/dorothy#57",
		Timestamp: clk.Now().Add(2 * time.Second),
		Data: map[string]any{
			"repo":         "klarkxy/dorothy",
			"pr_number":    "not-a-number",
			"head_sha":     "sha-57",
			"reviewer":     "alice",
			"review_state": "approved",
			"check_name":   "ci/test",
			"status":       "passed",
		},
	})
	if dErr != nil {
		t.Fatalf("DispatchReflexEvent bad-prnum: %v", dErr)
	}
	if len(res.Runs) != 1 || res.Runs[0].Status != model.ReflexRuleRunSkipped || res.Runs[0].Reason != "unrelated_target" {
		t.Fatalf("expected unrelated_target skip for unparseable pr_number, got %+v", res.Runs)
	}

	// 3. Conflicting TargetID must fail closed even when ev.Data has matching repo/pr_number.
	wsCopy := &model.ReflexWaitState{
		Repo:           "klarkxy/dorothy",
		PRNumber:       57,
		CurrentHeadSHA: "sha-57",
		Approvals:      map[string]string{},
		Checks:         map[string]string{},
	}
	matched, skipReason, _, _ := evaluatePRReadyCondition(rule.Condition, model.ReflexEvent{
		EventID:  "ev-conflict-target",
		Kind:     "pr.review",
		TargetID: "pr:klarkxy/dorothy#99",
		Data: map[string]any{
			"repo":         "klarkxy/dorothy",
			"pr_number":    57,
			"head_sha":     "sha-57",
			"reviewer":     "alice",
			"review_state": "approved",
			"check_name":   "ci/test",
			"status":       "passed",
		},
	}, wsCopy)
	if matched || skipReason != "unrelated_target" {
		t.Fatalf("expected unrelated_target for conflicting TargetID, got matched=%v reason=%q", matched, skipReason)
	}

	// 4. Omitted repo/pr_number in ev.Data falls back cleanly to matching TargetID.
	res, dErr = eng.DispatchReflexEvent(ctx, owner, model.ReflexEvent{
		EventID:   "ev-fallback-target",
		Kind:      "pr.review",
		Workspace: "ws-pr",
		TargetID:  "pr:klarkxy/dorothy#57",
		Timestamp: clk.Now().Add(3 * time.Second),
		Data: map[string]any{
			"head_sha":     "sha-57",
			"reviewer":     "alice",
			"review_state": "approved",
			"check_name":   "ci/test",
			"status":       "passed",
		},
	})
	if dErr != nil {
		t.Fatalf("DispatchReflexEvent fallback-target: %v", dErr)
	}
	if len(res.Runs) != 1 || res.Runs[0].Status != model.ReflexRuleRunSucceeded {
		t.Fatalf("expected succeeded run via TargetID fallback, got %+v", res.Runs)
	}
}

func TestP212_Round2_EventWorkspaceAndTargetScoping(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC))
	eng := newP212Engine(t, t.TempDir(), clk, &p212CountingACPFactory{}, false)
	defer func() { _ = eng.Close() }()

	owner := p212OwnerCaller()
	grant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:          "owner authorized scoped workspace & target rule",
		Workspace:      "ws-alpha",
		AllowedTargets: []string{"task-allowed"},
		AllowNotify:    true,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant: %v", gErr)
	}

	rule, rErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name: "scoped-rule",
		Trigger: model.ReflexTriggerSpec{
			Kind:      model.ReflexTriggerEvent,
			EventType: "task.failed",
		},
		Scope: model.ReflexScopeSpec{
			Workspace:     "ws-alpha",
			TargetObjects: []string{"task-allowed"},
			Recipient:     "master",
		},
		Notification: &model.ReflexNotificationSpec{
			Title:     "Task failed",
			Recipient: "master",
		},
		GrantID: grant.ID,
	})
	if rErr != nil {
		t.Fatalf("CreateReflexRule: %v", rErr)
	}
	if _, eErr := eng.EnableReflexRule(owner, rule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID}); eErr != nil {
		t.Fatalf("EnableReflexRule: %v", eErr)
	}

	ctx := context.Background()

	// 1. Empty ev.Workspace must NOT bypass ruleWS.
	res, dErr := eng.DispatchReflexEvent(ctx, owner, model.ReflexEvent{
		EventID:   "ev-empty-ws",
		Kind:      "task.failed",
		Workspace: "",
		TargetID:  "task-allowed",
		Timestamp: clk.Now().Add(time.Second),
	})
	if dErr != nil {
		t.Fatalf("DispatchReflexEvent empty-ws: %v", dErr)
	}
	if len(res.Runs) != 0 {
		t.Fatalf("expected 0 runs when ev.Workspace is empty for workspace-scoped rule, got %+v", res.Runs)
	}

	// 2. Mismatched ev.TargetID outside rule.Scope.TargetObjects must be rejected.
	res, dErr = eng.DispatchReflexEvent(ctx, owner, model.ReflexEvent{
		EventID:   "ev-wrong-target",
		Kind:      "task.failed",
		Workspace: "ws-alpha",
		TargetID:  "task-other",
		Timestamp: clk.Now().Add(2 * time.Second),
	})
	if dErr != nil {
		t.Fatalf("DispatchReflexEvent wrong-target: %v", dErr)
	}
	if len(res.Runs) != 0 {
		t.Fatalf("expected 0 runs when ev.TargetID is outside rule TargetObjects, got %+v", res.Runs)
	}

	// 3. Matching workspace + target fires cleanly.
	res, dErr = eng.DispatchReflexEvent(ctx, owner, model.ReflexEvent{
		EventID:   "ev-valid",
		Kind:      "task.failed",
		Workspace: "ws-alpha",
		TargetID:  "task-allowed",
		Timestamp: clk.Now().Add(3 * time.Second),
	})
	if dErr != nil {
		t.Fatalf("DispatchReflexEvent valid: %v", dErr)
	}
	if len(res.Runs) != 1 || res.Runs[0].Status != model.ReflexRuleRunSucceeded {
		t.Fatalf("expected 1 succeeded run for matching workspace+target, got %+v", res.Runs)
	}
}

func TestP212_Round2_BlockedLoopAndConflictDurablePersistence(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC))
	eng := newP212Engine(t, t.TempDir(), clk, &p212CountingACPFactory{}, false)
	defer func() { _ = eng.Close() }()

	owner := p212OwnerCaller()
	ctx := context.Background()

	// Subscribe to events to verify emitReflexRuleChanged carries &run for both loop and conflict pauses.
	evCh, unsub := eng.Subscribe()
	defer unsub()

	// --- Part A: Cross-rule causal loop ---
	loopGrant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:       "owner authorized ping-pong rules",
		Workspace:   "ws-loop",
		AllowNotify: true,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant loop: %v", gErr)
	}
	ruleA, rErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name: "loop-a",
		Trigger: model.ReflexTriggerSpec{
			Kind:      model.ReflexTriggerEvent,
			EventType: "loop.ping",
		},
		Scope: model.ReflexScopeSpec{Workspace: "ws-loop", Recipient: "master"},
		Notification: &model.ReflexNotificationSpec{
			Title:         "A",
			Recipient:     "master",
			EmitEventType: "loop.pong",
		},
		GrantID: loopGrant.ID,
	})
	if rErr != nil {
		t.Fatalf("CreateReflexRule A: %v", rErr)
	}
	ruleB, rErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name: "loop-b",
		Trigger: model.ReflexTriggerSpec{
			Kind:      model.ReflexTriggerEvent,
			EventType: "loop.pong",
		},
		Scope: model.ReflexScopeSpec{Workspace: "ws-loop", Recipient: "master"},
		Notification: &model.ReflexNotificationSpec{
			Title:         "B",
			Recipient:     "master",
			EmitEventType: "loop.ping",
		},
		GrantID: loopGrant.ID,
	})
	if rErr != nil {
		t.Fatalf("CreateReflexRule B: %v", rErr)
	}
	if _, eErr := eng.EnableReflexRule(owner, ruleA.ID, model.ReflexRuleEnableRequest{GrantID: loopGrant.ID}); eErr != nil {
		t.Fatalf("Enable A: %v", eErr)
	}
	if _, eErr := eng.EnableReflexRule(owner, ruleB.ID, model.ReflexRuleEnableRequest{GrantID: loopGrant.ID}); eErr != nil {
		t.Fatalf("Enable B: %v", eErr)
	}

	loopRes, dErr := eng.DispatchReflexEvent(ctx, owner, model.ReflexEvent{
		EventID:   "ev-start-loop",
		Kind:      "loop.ping",
		Workspace: "ws-loop",
		Timestamp: clk.Now().Add(time.Second),
	})
	if dErr != nil {
		t.Fatalf("DispatchReflexEvent loop: %v", dErr)
	}
	if !loopRes.LoopDetected {
		t.Fatalf("expected LoopDetected=true")
	}

	// Verify blocked_loop run is durably persisted in bbolt.
	runsA, err := eng.store.ListReflexRuleRuns(ruleA.ID)
	if err != nil {
		t.Fatalf("ListReflexRuleRuns(ruleA): %v", err)
	}
	foundPersistedLoop := false
	for _, r := range runsA {
		if r.Status == model.ReflexRuleRunBlockedLoop && r.Reason == "causal_loop_detected" {
			foundPersistedLoop = true
			break
		}
	}
	if !foundPersistedLoop {
		t.Fatalf("expected blocked_loop run durably persisted for ruleA, got %+v", runsA)
	}

	// --- Part B: Contradictory writes conflict ---
	task := model.ManagedTask{ID: "task-conflict-shared", Workspace: "ws-conflict", Title: "shared target task", Status: "in_progress"}
	eng.RegisterTask(task)
	conflictGrant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:          "owner authorized task updates",
		Workspace:      "ws-conflict",
		AllowedActions: []model.ActionName{model.ActionTaskReport},
		AllowedTargets: []string{task.ID},
		AllowWrite:     true,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant conflict: %v", gErr)
	}
	makeConflictRule := func(name, note string) model.ReflexRule {
		r, cErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
			Name: name,
			Trigger: model.ReflexTriggerSpec{
				Kind:      model.ReflexTriggerEvent,
				EventType: "deploy.done",
			},
			Scope: model.ReflexScopeSpec{
				Workspace:      "ws-conflict",
				AllowedActions: []model.ActionName{model.ActionTaskReport},
				TargetObjects:  []string{task.ID},
			},
			Plan: model.TemporaryReflexRequest{
				Mode:      model.ReflexModePTC,
				Workspace: "ws-conflict",
				Steps: []model.ReflexStep{{
					ID:        "upd",
					Kind:      model.ReflexStepKindAction,
					Op:        model.ActionTaskReport,
					Workspace: "ws-conflict",
					TargetID:  task.ID,
					Params:    json.RawMessage(`{"progress_note":"` + note + `"}`),
				}},
			},
			GrantID: conflictGrant.ID,
		})
		if cErr != nil {
			t.Fatalf("CreateReflexRule %s: %v", name, cErr)
		}
		if _, eErr := eng.EnableReflexRule(owner, r.ID, model.ReflexRuleEnableRequest{GrantID: conflictGrant.ID}); eErr != nil {
			t.Fatalf("EnableReflexRule %s: %v", name, eErr)
		}
		return r
	}
	cRule1 := makeConflictRule("conflict-1", "note-a")
	cRule2 := makeConflictRule("conflict-2", "note-b")

	confRes, dErr := eng.DispatchReflexEvent(ctx, owner, model.ReflexEvent{
		EventID:   "ev-conflict",
		Kind:      "deploy.done",
		Workspace: "ws-conflict",
		TargetID:  task.ID,
		Timestamp: clk.Now().Add(2 * time.Second),
	})
	if dErr != nil {
		t.Fatalf("DispatchReflexEvent conflict: %v", dErr)
	}
	if !confRes.ConflictDetected {
		t.Fatalf("expected ConflictDetected=true")
	}

	for _, rid := range []string{cRule1.ID, cRule2.ID} {
		runs, lErr := eng.store.ListReflexRuleRuns(rid)
		if lErr != nil {
			t.Fatalf("ListReflexRuleRuns(%s): %v", rid, lErr)
		}
		found := false
		for _, r := range runs {
			if r.Status == model.ReflexRuleRunBlockedConflict {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected blocked_conflict run durably persisted for %s, got %+v", rid, runs)
		}
	}

	// Drain broadcast events and verify EventReflexRuleChanged included non-nil ReflexRun for both loop and conflict.
	var sawLoopEvent, sawConflictEvent bool
drainLoop:
	for {
		select {
		case ev := <-evCh:
			if ev.Kind == model.EventReflexRuleChanged && ev.ReflexRun != nil {
				if ev.ReflexRun.Status == model.ReflexRuleRunBlockedLoop {
					sawLoopEvent = true
				}
				if ev.ReflexRun.Status == model.ReflexRuleRunBlockedConflict {
					sawConflictEvent = true
				}
			}
		default:
			break drainLoop
		}
	}
	if !sawLoopEvent || !sawConflictEvent {
		t.Fatalf("expected EventReflexRuleChanged with ReflexRun for loop (%v) and conflict (%v)", sawLoopEvent, sawConflictEvent)
	}
}

func TestP212_Round2_CandidateWorkspaceAndDryRunIsolation(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC))
	eng := newP212Engine(t, t.TempDir(), clk, &p212CountingACPFactory{}, false)
	defer func() { _ = eng.Close() }()

	owner := p212OwnerCaller()
	ctx := context.Background()

	// Seed tasks in ws-alpha and ws-beta.
	eng.RegisterTask(model.ManagedTask{ID: "t-alpha", Workspace: "ws-alpha", Title: "alpha task", Status: "failed", FailureReason: "alpha_err"})
	eng.RegisterTask(model.ManagedTask{ID: "t-beta", Workspace: "ws-beta", Title: "beta secret task", Status: "failed", FailureReason: "beta_err"})

	// 1. Project-restricted segment caller cannot submit candidate for out-of-scope workspace or step workspace.
	segScope := model.DefaultSegmentScope(model.SegmentRoleTask, "ws-alpha", "")
	segScope.AllowedActions = append(segScope.AllowedActions, model.ActionReflexCandidateAdd, model.ActionReflexTestRun)
	segAttempt, err := eng.auth.IssueSegmentAttempt("seg-alpha", "att-1", segScope)
	if err != nil {
		t.Fatalf("IssueSegmentAttempt: %v", err)
	}
	segCaller := model.CallerIdentity{
		Kind:      model.CallerSegmentAttempt,
		ID:        segAttempt.SegmentID + "/" + segAttempt.AttemptID,
		SegmentID: segAttempt.SegmentID,
		AttemptID: segAttempt.AttemptID,
		Scope:     segAttempt.Scope,
	}

	_, cErr := eng.CreateReflexCandidate(segCaller, model.ReflexCandidateCreateRequest{
		Title:           "cross-ws-scope",
		ProposedTrigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, CronExpr: "0 9 * * *", Timezone: "UTC"},
		Scope:           model.ReflexScopeSpec{Workspace: "ws-beta"},
		Plan:            p212FailureSummaryPlan("ws-beta"),
	})
	if cErr == nil || cErr.Code != "workspace_out_of_scope" {
		t.Fatalf("expected workspace_out_of_scope for candidate Scope.Workspace, got %+v", cErr)
	}

	badStepPlan := p212FailureSummaryPlan("ws-alpha")
	badStepPlan.Steps[0].Workspace = "ws-beta"
	_, cErr = eng.CreateReflexCandidate(segCaller, model.ReflexCandidateCreateRequest{
		Title:           "cross-ws-step",
		ProposedTrigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, CronExpr: "0 9 * * *", Timezone: "UTC"},
		Scope:           model.ReflexScopeSpec{Workspace: "ws-alpha"},
		Plan:            badStepPlan,
	})
	if cErr == nil || cErr.Code != "workspace_out_of_scope" {
		t.Fatalf("expected workspace_out_of_scope for candidate step workspace, got %+v", cErr)
	}

	// Valid ws-alpha candidate succeeds.
	cand, cErr := eng.CreateReflexCandidate(segCaller, model.ReflexCandidateCreateRequest{
		Title:           "alpha-summary",
		ProposedTrigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, CronExpr: "0 9 * * *", Timezone: "UTC"},
		Scope:           model.ReflexScopeSpec{Workspace: "ws-alpha"},
		Plan:            p212FailureSummaryPlan("ws-alpha"),
	})
	if cErr != nil {
		t.Fatalf("CreateReflexCandidate valid: %v", cErr)
	}

	// 2. Dry-run preview must write ZERO records to reflex_runs in bbolt and stay bounded to ws-alpha.
	rep, tErr := eng.TestRunReflexCandidate(ctx, owner, cand.ID, model.ReflexTrialRequest{})
	if tErr != nil {
		t.Fatalf("TestRunReflexCandidate: %v", tErr)
	}
	if rep.SideEffects != 0 {
		t.Fatalf("expected SideEffects=0, got %d", rep.SideEffects)
	}
	if rep.SummaryPreview == nil {
		t.Fatalf("expected non-nil read-only SummaryPreview for valid read-only plan")
	}
	tempRuns, lErr := eng.store.ListReflexRuns()
	if lErr != nil {
		t.Fatalf("ListReflexRuns: %v", lErr)
	}
	if len(tempRuns) != 0 {
		t.Fatalf("expected 0 durable reflex_runs records after dry-run preview, got %d", len(tempRuns))
	}

	// 3. Dry-run with a revoked grant (AuthOK=false) must skip live plan execution.
	grant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:          "owner authorized alpha summary",
		Workspace:      "ws-alpha",
		AllowedActions: []model.ActionName{model.ActionTaskList},
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant: %v", gErr)
	}
	if _, rvErr := eng.RevokeReflexGrant(owner, grant.ID, "revoked_for_test"); rvErr != nil {
		t.Fatalf("RevokeReflexGrant: %v", rvErr)
	}
	repRevoked, tErr := eng.TestRunReflexCandidate(ctx, owner, cand.ID, model.ReflexTrialRequest{GrantID: grant.ID})
	if tErr != nil {
		t.Fatalf("TestRunReflexCandidate revoked grant: %v", tErr)
	}
	if repRevoked.AuthOK {
		t.Fatalf("expected AuthOK=false for revoked grant")
	}
	if repRevoked.SummaryPreview != nil {
		t.Fatalf("expected SummaryPreview=nil when grant verification fails, got %#v", repRevoked.SummaryPreview)
	}
}

func TestP212_Round2_OptionalJSONStrictAndNonBlockingNotes(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC))
	eng := newP212Engine(t, t.TempDir(), clk, &p212CountingACPFactory{}, true)
	defer func() { _ = eng.Close() }()

	owner := p212OwnerCaller()

	// --- Non-blocking #1: decodeIPCJSONOptional rejects malformed non-empty JSON across all 8 POST handlers ---
	mux := http.NewServeMux()
	eng.registerReflexRuleRoutes(mux)

	paths := []string{
		"/v1/reflex/grants/gr-1/revoke",
		"/v1/reflex/candidates/cand-1/test-run",
		"/v1/reflex/candidates/cand-1/promote",
		"/v1/reflex/rules/rule-1/test-run",
		"/v1/reflex/rules/rule-1/enable",
		"/v1/reflex/rules/rule-1/pause",
		"/v1/reflex/rules/rule-1/resume",
		"/v1/reflex/rules/rule-1/revoke",
	}
	for _, p := range paths {
		req := httptest.NewRequest(http.MethodPost, p, bytes.NewBufferString("{malformed json"))
		req.Header.Set("Authorization", "Bearer "+eng.ownerToken)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("POST %s with malformed JSON: expected 400, got %d (%s)", p, rec.Code, rec.Body.String())
		}
		var errBody struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil || errBody.Code != "invalid_json" {
			t.Fatalf("POST %s with malformed JSON: expected invalid_json, got %s", p, rec.Body.String())
		}
	}

	// --- Non-blocking #2: forbiddenEphemeralTokens boundary matching ---
	benignElig := model.ValidatePersistentReflexSpec(
		model.ReflexTriggerSpec{
			Kind:      model.ReflexTriggerEvent,
			EventType: "pr.review",
			Filters:   []model.ReflexFilter{{Field: "review_state", Op: "eq", Value: "approved"}},
		},
		model.ReflexScopeSpec{Workspace: "ws-alpha", Recipient: "master"},
		model.TemporaryReflexRequest{},
		nil,
		&model.ReflexNotificationSpec{Title: "summary", Template: "preview_text summary", Recipient: "master"},
		"",
		"",
		true,
	)
	if !benignElig.Eligible {
		t.Fatalf("expected benign words review_state/preview_text to pass eligibility, got reasons=%v", benignElig.Reasons)
	}

	ephemeralElig := model.ValidatePersistentReflexSpec(
		model.ReflexTriggerSpec{
			Kind:      model.ReflexTriggerEvent,
			EventType: "pr.review",
		},
		model.ReflexScopeSpec{Workspace: "ws-alpha", Recipient: "master"},
		model.TemporaryReflexRequest{},
		nil,
		&model.ReflexNotificationSpec{Title: "summary", Template: "bound to view_12345", Recipient: "master"},
		"",
		"",
		true,
	)
	if ephemeralElig.Eligible {
		t.Fatalf("expected ephemeral token view_12345 to be rejected")
	}

	// --- Non-blocking #3: Rollback to pre-enable draft version preserves active GrantID ---
	grant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:       "owner authorized rollback grant test",
		Workspace:   "ws-rb",
		AllowNotify: true,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant: %v", gErr)
	}
	// Create draft v1 with GrantID == "".
	rule, rErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name:         "rollback-grant-rule",
		Trigger:      model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent, EventType: "build.failed"},
		Scope:        model.ReflexScopeSpec{Workspace: "ws-rb", Recipient: "master"},
		Notification: &model.ReflexNotificationSpec{Title: "v1 title", Recipient: "master"},
	})
	if rErr != nil {
		t.Fatalf("CreateReflexRule: %v", rErr)
	}
	// Update draft to v2 (still draft, so v1 keeps GrantID == "").
	v2Notif := &model.ReflexNotificationSpec{Title: "v2 title", Recipient: "master"}
	rule, uErr := eng.UpdateReflexRule(owner, rule.ID, model.ReflexRuleUpdateRequest{
		Notification: v2Notif,
		ChangeReason: "update_draft_v2",
	})
	if uErr != nil {
		t.Fatalf("UpdateReflexRule: %v", uErr)
	}
	// Enable v2 with grant.ID.
	rule, eErr := eng.EnableReflexRule(owner, rule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID})
	if eErr != nil {
		t.Fatalf("EnableReflexRule: %v", eErr)
	}
	// Rollback to v1 (whose GrantID was "") must preserve active grant.ID.
	rolled, rbErr := eng.RollbackReflexRule(owner, rule.ID, model.ReflexRuleRollbackRequest{
		TargetVersion: 1,
		Reason:        "revert_to_v1",
	})
	if rbErr != nil {
		t.Fatalf("RollbackReflexRule to pre-enable v1: %v", rbErr)
	}
	if rolled.GrantID != grant.ID {
		t.Fatalf("expected rolled-back rule to preserve active GrantID %q, got %q", grant.ID, rolled.GrantID)
	}
	if rolled.Status != model.ReflexRuleEnabled {
		t.Fatalf("expected rolled-back rule to remain enabled, got %s", rolled.Status)
	}
}
