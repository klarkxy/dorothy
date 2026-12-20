package core

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"dorothy/internal/model"
)

// TestGV06_GeminiReviewRegressions covers all 4 Gemini App review findings on PR #103:
//  1. Transient timeout/failure/partial responses are NOT cached in mgr.dedup, so
//     retries with the same RequestID succeed cleanly once the fault clears.
//  2. Omitting req.TurnID (with StreamKey == nil) cannot bypass turn verification
//     and consume another turn's binding ticket.
//  3. collectAvailableTaskFields enforces upstream transform select_fields narrowing
//     instead of unconditionally widening to all AllowedTaskProjectionFields.
//  4. RefreshGeneration == 0 / AttemptEpoch == 0 cannot bypass a previously
//     published non-zero watermark, and concurrent/cached waiters re-verify
//     object-level revocations on newly returned Snapshot.Objects.
func TestGV06_GeminiReviewRegressions(t *testing.T) {
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	eng, _ := startGV04TestEngine(t, t.TempDir(), func() time.Time { return now })
	mainSeg := seedGV06ActiveMainSegment(t, eng, "ws-alpha")

	src := &gv06TaskSource{
		tasks: []model.ManagedTask{
			{ID: "task-1", Workspace: "ws-alpha", Title: "T1", Status: "failed", FailureReason: "测试失败", Evidence: "secret-ev", Version: 1, UpdatedAt: now.Add(-time.Hour)},
			{ID: "task-2", Workspace: "ws-alpha", Title: "T2", Status: "failed", FailureReason: "构建失败", Evidence: "ev-2", Version: 1, UpdatedAt: now.Add(-2 * time.Hour)},
		},
	}
	eng.SetTaskListSource(src)

	segGrant, err := eng.auth.IssueSegmentAttempt(mainSeg.SegmentID, "turn-A", model.DefaultSegmentScope(model.SegmentRoleMain, "ws-alpha", ""))
	if err != nil {
		t.Fatalf("IssueSegmentAttempt: %v", err)
	}
	dotCaller, _ := eng.auth.AuthenticateBearer("Bearer " + segGrant.Token)
	ownerCaller := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "ui"}
	rawSrc, layout := makeGV06Layout(t)

	// --- Regression #3: transform select_fields strictly respected (cannot widen to unselected `evidence`) ---
	params, _ := json.Marshal(model.TaskListRequest{Workspace: "ws-alpha", Status: "failed", PageSize: 50})
	expose := true
	hide := false
	narrowRes, nErr := eng.ExecuteTemporaryReflex(context.Background(), dotCaller, model.TemporaryReflexRequest{
		Mode:        model.ReflexModePTC,
		Workspace:   "ws-alpha",
		ReturnSteps: []string{"summarize_narrow"},
		Steps: []model.ReflexStep{
			{ID: "fetch_tasks", Kind: model.ReflexStepKindAction, Op: model.ActionTaskList, Workspace: "ws-alpha", Params: params, ExposeResult: &hide, Paginate: &model.ReflexPagination{PageSize: 50, MaxPages: 5}},
			{ID: "summarize_narrow", Kind: model.ReflexStepKindTransform, DependsOn: []string{"fetch_tasks"}, Workspace: "ws-alpha", ExposeResult: &expose, Transform: &model.ReflexTransformSpec{
				From:         "fetch_tasks",
				GroupBy:      "failure_reason",
				SelectFields: []string{"id", "title", "workspace", "status", "failure_reason", "updated_at"},
			}},
		},
	})
	if nErr != nil {
		t.Fatalf("ExecuteTemporaryReflex narrow: %v", nErr)
	}
	if _, widenErr := eng.RequestViewBinding(context.Background(), dotCaller, model.ViewBindActionRequest{
		SourceExecutionID: narrowRes.RunID,
		ResultStepID:      "summarize_narrow",
		AllowedFields:     []string{"id", "title", "evidence"}, // `evidence` was NOT in select_fields!
		WorkspaceID:       "ws-alpha",
		SegmentID:         mainSeg.SegmentID,
		TurnID:            "turn-A",
		BlockID:           "dv-narrow",
	}); widenErr == nil || widenErr.Code != "field_not_approved" {
		t.Fatalf("expected field_not_approved when requesting field omitted from transform select_fields, got %v", widenErr)
	}

	// Mint valid binding ticket for turn-A.
	bindResp, bErr := eng.RequestViewBinding(context.Background(), dotCaller, model.ViewBindActionRequest{
		SourceExecutionID: narrowRes.RunID,
		ResultStepID:      "summarize_narrow",
		AllowedFields:     []string{"id", "title", "status", "failure_reason", "updated_at"},
		WorkspaceID:       "ws-alpha",
		SegmentID:         mainSeg.SegmentID,
		TurnID:            "turn-A",
		BlockID:           "dv-turn-check",
		WindowDays:        7,
		GroupBy:           "failure_reason",
	})
	if bErr != nil {
		t.Fatalf("RequestViewBinding valid: %v", bErr)
	}

	// --- Regression #2: omitting req.TurnID (StreamKey == nil) MUST fail closed, not consume turn-A's ticket! ---
	omittedTurnRes, err := eng.BindFinalizedGeneratedView(context.Background(), ownerCaller, FinalizeBoundGeneratedViewRequest{
		SourceKey: model.GeneratedViewSourceKey{
			WorkspaceID: "ws-alpha", SegmentID: mainSeg.SegmentID, MessageID: mainSeg.SegmentID + "#101", BlockID: "dv-turn-check",
		},
		TurnID:    "", // Omitted!
		TicketID:  bindResp.TicketID,
		RawSource: rawSrc,
		Layout:    layout,
	})
	if err != nil {
		t.Fatalf("BindFinalizedGeneratedView omitted turn: %v", err)
	}
	if omittedTurnRes.Snapshot.IsVerified() || omittedTurnRes.Snapshot.IsRefreshable() || !strings.Contains(omittedTurnRes.Snapshot.DegradeReason, "binding_turn_mismatch") {
		t.Fatalf("omitted TurnID must fail closed with binding_turn_mismatch, got trust=%s reason=%q",
			omittedTurnRes.Snapshot.TrustLevel, omittedTurnRes.Snapshot.DegradeReason)
	}

	// Because the omitted-turn attempt failed closed BEFORE consumption, the genuine turn-A host finalize still succeeds!
	created, err := eng.BindFinalizedGeneratedView(context.Background(), ownerCaller, FinalizeBoundGeneratedViewRequest{
		SourceKey: model.GeneratedViewSourceKey{
			WorkspaceID: "ws-alpha", SegmentID: mainSeg.SegmentID, MessageID: mainSeg.SegmentID + "#102", BlockID: "dv-turn-check",
		},
		TurnID:    "turn-A",
		TicketID:  bindResp.TicketID,
		RawSource: rawSrc,
		Layout:    layout,
	})
	if err != nil || !created.Snapshot.IsRefreshable() {
		t.Fatalf("genuine turn-A finalize should succeed, err=%v refreshable=%v", err, created.Snapshot.IsRefreshable())
	}
	defID := created.Definition.DefinitionID

	// --- Regression #1: transient timeout & partial MUST NOT be cached in mgr.dedup ---
	src.mu.Lock()
	src.delay = 150 * time.Millisecond
	src.mu.Unlock()
	toCtx, toCancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer toCancel()
	toResp, _ := eng.RefreshGeneratedView(toCtx, ownerCaller, model.GeneratedViewRefreshRequest{
		DefinitionID:      defID,
		ViewerSegmentID:   mainSeg.SegmentID,
		RequestID:         "retryable-req-1",
		RefreshGeneration: 1,
	})
	if toResp.Status != model.RefreshStatusTimeout {
		t.Fatalf("expected timeout on first attempt, got %+v", toResp)
	}
	// Clear delay and retry with the EXACT SAME RequestID -> must execute freshly & succeed!
	src.mu.Lock()
	src.delay = 0
	src.mu.Unlock()
	retryResp, retryErr := eng.RefreshGeneratedView(context.Background(), ownerCaller, model.GeneratedViewRefreshRequest{
		DefinitionID:      defID,
		ViewerSegmentID:   mainSeg.SegmentID,
		RequestID:         "retryable-req-1",
		RefreshGeneration: 1,
		AttemptEpoch:      2,
	})
	if retryErr != nil || retryResp.Status != model.RefreshStatusVerified || retryResp.Deduplicated {
		t.Fatalf("retry after timeout with same RequestID must execute freshly and succeed, got resp=%+v err=%v", retryResp, retryErr)
	}

	// Also verify partial missing-page response is NOT cached in mgr.dedup!
	src.SetMissingPage(1, "transient page 1 fault")
	partResp, _ := eng.RefreshGeneratedView(context.Background(), ownerCaller, model.GeneratedViewRefreshRequest{
		DefinitionID:      defID,
		ViewerSegmentID:   mainSeg.SegmentID,
		RequestID:         "retryable-partial-1",
		RefreshGeneration: 2,
		AttemptEpoch:      2,
	})
	if partResp.Status != model.RefreshStatusPartial {
		t.Fatalf("expected partial on missing page 1, got %+v", partResp)
	}
	src.SetMissingPage(1, "")
	partRetryResp, partRetryErr := eng.RefreshGeneratedView(context.Background(), ownerCaller, model.GeneratedViewRefreshRequest{
		DefinitionID:      defID,
		ViewerSegmentID:   mainSeg.SegmentID,
		RequestID:         "retryable-partial-1",
		RefreshGeneration: 2,
		AttemptEpoch:      2,
	})
	if partRetryErr != nil || partRetryResp.Status != model.RefreshStatusVerified || partRetryResp.Deduplicated {
		t.Fatalf("retry after partial with same RequestID must execute freshly and succeed, got resp=%+v err=%v", partRetryResp, partRetryErr)
	}

	// --- Regression #4a: RefreshGeneration == 0 or AttemptEpoch == 0 cannot bypass published non-zero watermark ---
	zeroGenResp, zeroGenErr := eng.RefreshGeneratedView(context.Background(), ownerCaller, model.GeneratedViewRefreshRequest{
		DefinitionID:      defID,
		ViewerSegmentID:   mainSeg.SegmentID,
		RequestID:         "zero-gen-bypass",
		RefreshGeneration: 0, // < published gen 2!
		AttemptEpoch:      2,
	})
	if zeroGenErr != nil || zeroGenResp.Status != model.RefreshStatusStaleDiscarded || !zeroGenResp.DiscardedStale {
		t.Fatalf("RefreshGeneration=0 must not bypass published gen 2, got resp=%+v err=%v", zeroGenResp, zeroGenErr)
	}
	zeroEpochResp, zeroEpochErr := eng.RefreshGeneratedView(context.Background(), ownerCaller, model.GeneratedViewRefreshRequest{
		DefinitionID:      defID,
		ViewerSegmentID:   mainSeg.SegmentID,
		RequestID:         "zero-epoch-bypass",
		RefreshGeneration: 3,
		AttemptEpoch:      0, // < published epoch 2!
	})
	if zeroEpochErr != nil || zeroEpochResp.Status != model.RefreshStatusStaleDiscarded || !zeroEpochResp.DiscardedStale {
		t.Fatalf("AttemptEpoch=0 must not bypass published epoch 2, got resp=%+v err=%v", zeroEpochResp, zeroEpochErr)
	}

	// --- Regression #4b: concurrent waiter & dedup replay re-verify object-level revocation on newly returned Snapshot.Objects ---
	// Add a brand-new task-new that wasn't in the pre-refresh snapshot, then revoke task-new right after leader finishes!
	src.SetTasks(append(src.tasks, model.ManagedTask{
		ID: "task-secret", Workspace: "ws-alpha", Title: "Secret New Task", Status: "failed", FailureReason: "测试失败", Version: 1, UpdatedAt: now,
	}))
	leaderStarted := make(chan struct{})
	leaderRelease := make(chan struct{})
	eng.SetGV06PostExecHook(func(_ context.Context, _ string, req model.GeneratedViewRefreshRequest) {
		if req.RequestID == "shared-obj-revoke" {
			close(leaderStarted)
			<-leaderRelease
		}
	})

	var wg sync.WaitGroup
	var leaderResp, waiterResp model.GeneratedViewRefreshResponse
	var leaderErr, waiterErr *ActionExecError
	wg.Add(2)
	go func() {
		defer wg.Done()
		leaderResp, leaderErr = eng.RefreshGeneratedView(context.Background(), ownerCaller, model.GeneratedViewRefreshRequest{
			DefinitionID:      defID,
			ViewerSegmentID:   mainSeg.SegmentID,
			RequestID:         "shared-obj-revoke",
			RefreshGeneration: 4,
			AttemptEpoch:      2,
		})
	}()
	<-leaderStarted
	go func() {
		defer wg.Done()
		waiterResp, waiterErr = eng.RefreshGeneratedView(context.Background(), ownerCaller, model.GeneratedViewRefreshRequest{
			DefinitionID:      defID,
			ViewerSegmentID:   mainSeg.SegmentID,
			RequestID:         "shared-obj-revoke",
			RefreshGeneration: 4,
			AttemptEpoch:      2,
		})
	}()
	time.Sleep(15 * time.Millisecond)
	close(leaderRelease)
	wg.Wait()
	eng.SetGV06PostExecHook(nil)
	if leaderErr != nil || leaderResp.Status != model.RefreshStatusVerified || waiterErr != nil {
		t.Fatalf("expected shared refresh before revocation to succeed, leader=(%+v,%v) waiter=(%+v,%v)", leaderResp, leaderErr, waiterResp, waiterErr)
	}

	// Now revoke ONLY the newly returned object `task-secret` (not the definition itself)!
	// Replaying the cached RequestID "shared-obj-revoke" MUST fail closed with HideCachedData=true!
	if _, err := eng.RevokeGeneratedViewAccess(ownerCaller, RevokeViewAccessRequest{ObjectID: "task-secret", Reason: "object_revoked"}); err != nil {
		t.Fatalf("RevokeGeneratedViewAccess(task-secret): %v", err)
	}
	replayRevResp, replayRevErr := eng.RefreshGeneratedView(context.Background(), ownerCaller, model.GeneratedViewRefreshRequest{
		DefinitionID:      defID,
		ViewerSegmentID:   mainSeg.SegmentID,
		RequestID:         "shared-obj-revoke",
		RefreshGeneration: 4,
		AttemptEpoch:      2,
	})
	if replayRevErr == nil || replayRevResp.Status != model.RefreshStatusRevoked || !replayRevResp.HideCachedData {
		t.Fatalf("cached dedup replay MUST fail closed when a returned Snapshot.Object is revoked, got resp=%+v err=%v", replayRevResp, replayRevErr)
	}
}
