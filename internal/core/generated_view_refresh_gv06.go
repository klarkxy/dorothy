package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

// RefreshGeneratedView executes an explicit, 100% model-free on-demand refresh
// for a verified bound GeneratedView via P2-11 ExecuteTemporaryReflex (D170, GV-06).
//
// Invariants enforced:
//   - Static cards and historical message replays NEVER trigger execution.
//   - Live caller auth, GV-04 revocations, workspace scope, and Segment DAG
//     reachability are re-verified BOTH before execution and before publish.
//   - Duplicate clicks sharing RequestID deduplicate onto a single execution.
//   - Out-of-order responses (lower RefreshGeneration) and old attempt receipts
//     (lower AttemptEpoch) are discarded and NEVER overwrite newer snapshots.
//   - Timeout, missing page, failure, revocation, and unknown values each report
//     independent status without clobbering the last confirmed valid snapshot.
//   - Zero model turns, zero persistent reflex rules, zero background polling.
func (e *Engine) RefreshGeneratedView(
	ctx context.Context,
	caller model.CallerIdentity,
	req model.GeneratedViewRefreshRequest,
) (model.GeneratedViewRefreshResponse, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.GeneratedViewRefreshResponse{}, &ActionExecError{
			Status:  http.StatusServiceUnavailable,
			Code:    "engine_unavailable",
			Message: err.Error(),
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	defID := strings.TrimSpace(req.DefinitionID)
	if defID == "" && req.SourceKey != nil {
		if binding, ok, err := e.store.GetGeneratedViewMessageBinding(*req.SourceKey); err == nil && ok {
			defID = binding.DefinitionID
		}
	}

	baseResp := func(status model.RefreshOutcomeStatus) model.GeneratedViewRefreshResponse {
		return model.GeneratedViewRefreshResponse{
			Status:                   status,
			DefinitionID:             defID,
			RequestID:                strings.TrimSpace(req.RequestID),
			RefreshGeneration:        req.RefreshGeneration,
			ModelTurns:               0,
			PersistentRulesCreated:   0,
			BackgroundPollingEnabled: false,
		}
	}

	// 1. Historical replay can NEVER trigger a live query (D167, GV-06 step 2).
	if req.FromHistoricalReplay {
		resp := baseResp(model.RefreshStatusStaticNotRefreshable)
		resp.FailureCode = "historical_replay_forbidden"
		resp.FailureReason = "historical message replay is read-only and cannot trigger refresh queries"
		return resp, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    resp.FailureCode,
			Message: resp.FailureReason,
		}
	}

	// 2. Live caller re-verification before reading or executing anything.
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		resp := baseResp(model.RefreshStatusRevoked)
		resp.HideCachedData = true
		resp.FailureCode = authErr.Code
		resp.FailureReason = authErr.Message
		return resp, fromAuthError(authErr)
	}
	if caller.Kind == model.CallerSegmentAttempt && caller.Scope.Role == model.SegmentRoleDream {
		resp := baseResp(model.RefreshStatusOutOfScope)
		resp.HideCachedData = true
		resp.FailureCode = "dream_readonly"
		resp.FailureReason = "dream segment is read-only and cannot refresh generated views"
		return resp, &ActionExecError{Status: http.StatusForbidden, Code: resp.FailureCode, Message: resp.FailureReason}
	}

	if defID == "" {
		return baseResp(model.RefreshStatusFailed), &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_request",
			Message: "definition_id or valid source_key is required",
		}
	}

	resolved, rErr := e.store.ResolveActiveGeneratedView(defID)
	if rErr != nil {
		if errors.Is(rErr, storage.ErrNotFound) {
			return baseResp(model.RefreshStatusFailed), &ActionExecError{
				Status:  http.StatusNotFound,
				Code:    "not_found",
				Message: fmt.Sprintf("generated view %q not found", defID),
			}
		}
		return baseResp(model.RefreshStatusFailed), translateStorageError(rErr)
	}
	ptrBefore, okPtr, ptrErr := e.store.GetGeneratedViewActivePointer(defID)
	if ptrErr != nil {
		return baseResp(model.RefreshStatusFailed), translateStorageError(ptrErr)
	}
	if !okPtr {
		return baseResp(model.RefreshStatusFailed), &ActionExecError{
			Status:  http.StatusNotFound,
			Code:    "not_found",
			Message: fmt.Sprintf("generated view pointer %q not found", defID),
		}
	}

	// 3. Enforce GV-04 revocations, workspace scope, segment reachability, and object scope.
	viewerSegID := strings.TrimSpace(req.ViewerSegmentID)
	if viewerSegID == "" {
		viewerSegID = firstNonEmpty(caller.SegmentID, resolved.SourceKey.SegmentID)
	}
	if secResp, secErr := e.verifyGV06RefreshAuthorization(caller, defID, viewerSegID, resolved.SourceKey, resolved.Snapshot, baseResp); secErr != nil {
		return secResp, secErr
	}

	// 4. Static or unbound cards NEVER trigger queries (D170, GV-06 step 2).
	mgr := e.ensureGV06()
	mgr.mu.Lock()
	track := mgr.views[defID]
	var recipe model.ManagedTaskQueryRecipe
	hasRecipe := false
	var lastConfirmedSnapID string
	var lastConfirmedAt time.Time
	var lastGen, lastEpoch uint64
	if track != nil {
		recipe = track.Recipe
		hasRecipe = true
		lastConfirmedSnapID = track.LastConfirmedSnapID
		lastConfirmedAt = track.LastConfirmedAt
		lastGen = track.LastPublishedGen
		lastEpoch = track.LastPublishedEpoch
	}
	mgr.mu.Unlock()

	if !resolved.Snapshot.IsRefreshable() || !hasRecipe {
		resp := baseResp(model.RefreshStatusStaticNotRefreshable)
		resp.PreservedSnapshotID = resolved.Snapshot.SnapshotID
		resp.FailureCode = "static_card_not_refreshable"
		resp.FailureReason = "static or unverified view has no trusted read-only refresh recipe"
		return resp, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    resp.FailureCode,
			Message: resp.FailureReason,
		}
	}

	if lastConfirmedSnapID == "" {
		lastConfirmedSnapID = resolved.Snapshot.SnapshotID
		lastConfirmedAt = resolved.Snapshot.ObservedAt
	}

	// Validate recipe fail-closed (rejects any non-task.list or mutating action).
	normRecipe, recErr := recipe.NormalizeAndValidate()
	if recErr != nil {
		resp := baseResp(model.RefreshStatusFailed)
		resp.PreservedSnapshotID = lastConfirmedSnapID
		resp.LastConfirmedAt = lastConfirmedAt
		resp.FailureCode = "invalid_recipe"
		resp.FailureReason = recErr.Error()
		return resp, &ActionExecError{Status: http.StatusBadRequest, Code: resp.FailureCode, Message: resp.FailureReason}
	}
	if normRecipe.WorkspaceID != resolved.SourceKey.WorkspaceID {
		resp := baseResp(model.RefreshStatusOutOfScope)
		resp.HideCachedData = true
		resp.FailureCode = "workspace_mismatch"
		resp.FailureReason = "refresh recipe workspace mismatches view provenance"
		return resp, &ActionExecError{Status: http.StatusForbidden, Code: resp.FailureCode, Message: resp.FailureReason}
	}

	// Verify caller has read permission for ActionTaskList in target workspace.
	taskListSpec, _ := model.LookupActionSpec(model.ActionTaskList)
	if authErr := e.auth.AuthorizeAction(caller, taskListSpec, normRecipe.WorkspaceID, "", "", ""); authErr != nil {
		status := model.RefreshStatusRevoked
		if authErr.Code == "workspace_out_of_scope" || authErr.Code == "action_forbidden" {
			status = model.RefreshStatusOutOfScope
		}
		resp := baseResp(status)
		resp.HideCachedData = true
		resp.FailureCode = authErr.Code
		resp.FailureReason = authErr.Message
		return resp, fromAuthError(authErr)
	}

	// Verify presentation revision & pointer version expectations before execution.
	if req.ExpectedPresentationRev > 0 && req.ExpectedPresentationRev != ptrBefore.ActivePresentationRev {
		resp := baseResp(model.RefreshStatusFailed)
		resp.PreservedSnapshotID = lastConfirmedSnapID
		resp.LastConfirmedAt = lastConfirmedAt
		resp.FailureCode = "presentation_rev_mismatch"
		resp.FailureReason = fmt.Sprintf("expected presentation rev %d, active is %d", req.ExpectedPresentationRev, ptrBefore.ActivePresentationRev)
		return resp, &ActionExecError{Status: http.StatusConflict, Code: resp.FailureCode, Message: resp.FailureReason}
	}
	if req.ExpectedPointerVersion != nil && *req.ExpectedPointerVersion != ptrBefore.PointerVersion {
		resp := baseResp(model.RefreshStatusFailed)
		resp.PreservedSnapshotID = lastConfirmedSnapID
		resp.LastConfirmedAt = lastConfirmedAt
		resp.FailureCode = "pointer_version_conflict"
		resp.FailureReason = fmt.Sprintf("expected pointer version %d, current is %d", *req.ExpectedPointerVersion, ptrBefore.PointerVersion)
		return resp, &ActionExecError{Status: http.StatusConflict, Code: resp.FailureCode, Message: resp.FailureReason}
	}

	// Early fencing for obviously stale attempt epochs or generations before querying.
	// Once a non-zero epoch/generation is published, even 0 cannot bypass monotonic fencing.
	if lastEpoch > 0 && req.AttemptEpoch < lastEpoch {
		snapCopy := resolved.Snapshot
		ptrCopy := ptrBefore
		resp := baseResp(model.RefreshStatusStaleDiscarded)
		resp.DiscardedStale = true
		resp.PreservedSnapshotID = resolved.Snapshot.SnapshotID
		resp.Snapshot = &snapCopy
		resp.ActivePointer = &ptrCopy
		resp.Coverage = resolved.Snapshot.Coverage
		resp.ObservedAt = resolved.Snapshot.ObservedAt
		resp.LastConfirmedAt = lastConfirmedAt
		resp.FailureCode = "stale_attempt_epoch"
		resp.FailureReason = fmt.Sprintf("attempt epoch %d is older than published epoch %d", req.AttemptEpoch, lastEpoch)
		return resp, nil
	}
	if lastGen > 0 && req.RefreshGeneration < lastGen {
		snapCopy := resolved.Snapshot
		ptrCopy := ptrBefore
		resp := baseResp(model.RefreshStatusStaleDiscarded)
		resp.DiscardedStale = true
		resp.PreservedSnapshotID = resolved.Snapshot.SnapshotID
		resp.Snapshot = &snapCopy
		resp.ActivePointer = &ptrCopy
		resp.Coverage = resolved.Snapshot.Coverage
		resp.ObservedAt = resolved.Snapshot.ObservedAt
		resp.LastConfirmedAt = lastConfirmedAt
		resp.FailureCode = "stale_generation"
		resp.FailureReason = fmt.Sprintf("refresh generation %d is older than published generation %d", req.RefreshGeneration, lastGen)
		return resp, nil
	}

	// 5. Request deduplication & singleflight coalescing on RequestID (GV-06-1).
	reqID := strings.TrimSpace(req.RequestID)
	dedupKey := ""
	var inFlightHandle *gv06InFlightRefresh
	if reqID != "" {
		dedupKey = callerScopeKey(caller) + "|" + defID + "|" + reqID
		mgr.mu.Lock()
		if cached, ok := mgr.dedup[dedupKey]; ok {
			mgr.mu.Unlock()
			// Re-verify object-level revocations on the cached snapshot itself before replaying.
			if cached.resp.Snapshot != nil {
				if secResp, secErr := e.verifyGV06SnapshotObjectsNotRevoked(caller, defID, resolved.SourceKey.WorkspaceID, *cached.resp.Snapshot, baseResp); secErr != nil {
					return secResp, secErr
				}
			}
			out := cached.resp
			out.Deduplicated = true
			return out, nil
		}
		if existingFlight, ok := mgr.inFlight[dedupKey]; ok {
			mgr.mu.Unlock()
			select {
			case <-existingFlight.done:
			case <-ctx.Done():
				resp := baseResp(model.RefreshStatusTimeout)
				resp.PreservedSnapshotID = lastConfirmedSnapID
				resp.LastConfirmedAt = lastConfirmedAt
				resp.FailureCode = mapContextOrActionError(ctx.Err()).Code
				resp.FailureReason = ctx.Err().Error()
				return resp, mapContextOrActionError(ctx.Err())
			}
			// Re-verify live auth/revocation on both existing state AND newly returned Snapshot.Objects.
			if secResp, secErr := e.verifyGV06RefreshAuthorization(caller, defID, viewerSegID, resolved.SourceKey, resolved.Snapshot, baseResp); secErr != nil {
				return secResp, secErr
			}
			if existingFlight.resp.Snapshot != nil {
				if secResp, secErr := e.verifyGV06SnapshotObjectsNotRevoked(caller, defID, resolved.SourceKey.WorkspaceID, *existingFlight.resp.Snapshot, baseResp); secErr != nil {
					return secResp, secErr
				}
			}
			out := existingFlight.resp
			out.Deduplicated = true
			return out, existingFlight.err
		}
		inFlightHandle = &gv06InFlightRefresh{done: make(chan struct{})}
		mgr.inFlight[dedupKey] = inFlightHandle
		mgr.mu.Unlock()
	}

	finishFlight := func(resp model.GeneratedViewRefreshResponse, execErr *ActionExecError) (model.GeneratedViewRefreshResponse, *ActionExecError) {
		if inFlightHandle != nil {
			inFlightHandle.resp = resp
			inFlightHandle.err = execErr
			mgr.mu.Lock()
			delete(mgr.inFlight, dedupKey)
			// Cache ONLY confirmed verified terminal results so transient timeouts,
			// failures, partial reads, and revocations can always be cleanly retried.
			if execErr == nil && resp.Status == model.RefreshStatusVerified {
				if _, existed := mgr.dedup[dedupKey]; !existed {
					mgr.dedupOrder = append(mgr.dedupOrder, dedupKey)
				}
				mgr.dedup[dedupKey] = gv06DedupEntry{resp: resp, updatedAt: e.now().UTC()}
				for len(mgr.dedupOrder) > maxGV06DedupEntries {
					evict := mgr.dedupOrder[0]
					mgr.dedupOrder = mgr.dedupOrder[1:]
					delete(mgr.dedup, evict)
				}
			}
			mgr.mu.Unlock()
			close(inFlightHandle.done)
		}
		return resp, execErr
	}

	// 6. Narrow budget and build strict read-only P2-11 TemporaryReflexRequest.
	effBudget := normRecipe.Budget
	if req.BudgetOverride != nil {
		narrowed, nErr := model.NarrowGV06RefreshBudget(effBudget, *req.BudgetOverride)
		if nErr != nil {
			resp := baseResp(model.RefreshStatusFailed)
			resp.PreservedSnapshotID = lastConfirmedSnapID
			resp.LastConfirmedAt = lastConfirmedAt
			resp.FailureCode = "invalid_budget"
			resp.FailureReason = nErr.Error()
			return finishFlight(resp, &ActionExecError{Status: http.StatusBadRequest, Code: resp.FailureCode, Message: resp.FailureReason})
		}
		effBudget = narrowed
	}

	tempReq, buildErr := buildGV06TemporaryReflexRequest(normRecipe, effBudget)
	if buildErr != nil {
		resp := baseResp(model.RefreshStatusFailed)
		resp.PreservedSnapshotID = lastConfirmedSnapID
		resp.LastConfirmedAt = lastConfirmedAt
		resp.FailureCode = "invalid_recipe"
		resp.FailureReason = buildErr.Error()
		return finishFlight(resp, &ActionExecError{Status: http.StatusBadRequest, Code: resp.FailureCode, Message: resp.FailureReason})
	}

	// 7. Execute via P2-11 ExecuteTemporaryReflex (0 model turns, 0 persistent rules,
	// automatic ephemeral data cleanup on return).
	tempRes, reflexErr := e.ExecuteTemporaryReflex(ctx, caller, tempReq)

	// Optional deterministic test hook for out-of-order / mid-refresh revocation scenarios.
	if hook := e.getGV06PostExecHook(); hook != nil {
		hook(ctx, defID, req)
	}

	// 8. Post-execution live auth, revocation, workspace, and segment re-verification!
	resolvedNow, rNowErr := e.store.ResolveActiveGeneratedView(defID)
	if rNowErr != nil {
		return finishFlight(baseResp(model.RefreshStatusFailed), translateStorageError(rNowErr))
	}
	if secResp, secErr := e.verifyGV06RefreshAuthorization(caller, defID, viewerSegID, resolvedNow.SourceKey, resolvedNow.Snapshot, baseResp); secErr != nil {
		return finishFlight(secResp, secErr)
	}

	if reflexErr != nil {
		if isRevocationCode(reflexErr.Code) {
			resp := baseResp(model.RefreshStatusRevoked)
			resp.HideCachedData = true
			resp.FailureCode = reflexErr.Code
			resp.FailureReason = reflexErr.Message
			return finishFlight(resp, reflexErr)
		}
		status := model.RefreshStatusFailed
		if reflexErr.Code == "timeout" || reflexErr.Code == "cancelled" {
			status = model.RefreshStatusTimeout
		}
		snapCopy := resolvedNow.Snapshot
		resp := baseResp(status)
		resp.PreservedSnapshotID = resolvedNow.Snapshot.SnapshotID
		resp.Snapshot = &snapCopy
		resp.Coverage = resolvedNow.Snapshot.Coverage
		resp.LastConfirmedAt = lastConfirmedAt
		resp.FailureCode = reflexErr.Code
		resp.FailureReason = reflexErr.Message
		return finishFlight(resp, nil)
	}

	// Check step outcomes for revocation, timeout, or hard failure.
	var fetchStep, summaryStep *model.ReflexStepReceipt
	for i := range tempRes.Steps {
		st := &tempRes.Steps[i]
		if isRevocationCode(st.ErrorCode) || isRevocationCode(st.SkipReason) {
			resp := baseResp(model.RefreshStatusRevoked)
			resp.RunID = tempRes.RunID
			resp.HideCachedData = true
			resp.FailureCode = firstNonEmpty(st.ErrorCode, st.SkipReason)
			resp.FailureReason = firstNonEmpty(st.Error, "caller capability revoked during refresh")
			return finishFlight(resp, &ActionExecError{Status: http.StatusForbidden, Code: resp.FailureCode, Message: resp.FailureReason})
		}
		if st.ID == "fetch_tasks" {
			fetchStep = st
		} else if st.ID == "summarize_tasks" {
			summaryStep = st
		}
	}

	if ctx.Err() != nil || tempRes.BudgetUsed.StopReason == "timeout" || tempRes.BudgetUsed.StopReason == "cancelled" ||
		(fetchStep != nil && (fetchStep.ErrorCode == "timeout" || fetchStep.ErrorCode == "cancelled" || fetchStep.SkipReason == "timeout" || fetchStep.SkipReason == "cancelled")) {
		snapCopy := resolvedNow.Snapshot
		resp := baseResp(model.RefreshStatusTimeout)
		resp.RunID = tempRes.RunID
		resp.PreservedSnapshotID = resolvedNow.Snapshot.SnapshotID
		resp.Snapshot = &snapCopy
		resp.Coverage = resolvedNow.Snapshot.Coverage
		if fetchStep != nil && fetchStep.Coverage != nil {
			resp.Coverage = model.CoverageFromReflex(*fetchStep.Coverage, normRecipe.WorkspaceID, normRecipe.WindowLabel)
		}
		resp.LastConfirmedAt = lastConfirmedAt
		resp.FailureCode = firstNonEmpty(tempRes.BudgetUsed.StopReason, "timeout")
		resp.FailureReason = "refresh timed out or was cancelled; previous confirmed snapshot preserved"
		return finishFlight(resp, nil)
	}

	if summaryStep == nil || summaryStep.Status != model.ReflexStepSucceeded {
		snapCopy := resolvedNow.Snapshot
		errCode := "refresh_step_failed"
		errMsg := "temporary reflex refresh step failed; previous confirmed snapshot preserved"
		if fetchStep != nil && fetchStep.Status != model.ReflexStepSucceeded {
			errCode = firstNonEmpty(fetchStep.ErrorCode, errCode)
			errMsg = firstNonEmpty(fetchStep.Error, errMsg)
		} else if summaryStep != nil {
			errCode = firstNonEmpty(summaryStep.ErrorCode, errCode)
			errMsg = firstNonEmpty(summaryStep.Error, errMsg)
		}
		resp := baseResp(model.RefreshStatusFailed)
		resp.RunID = tempRes.RunID
		resp.PreservedSnapshotID = resolvedNow.Snapshot.SnapshotID
		resp.Snapshot = &snapCopy
		resp.Coverage = resolvedNow.Snapshot.Coverage
		resp.LastConfirmedAt = lastConfirmedAt
		resp.FailureCode = errCode
		resp.FailureReason = errMsg
		return finishFlight(resp, nil)
	}

	// 9. Project fresh verified task items with exact rolling window & unknown handling.
	now := tempRes.FinishedAt.UTC()
	if now.IsZero() {
		now = e.now().UTC()
	}
	rawItems, observedWS, mixedWS := extractGV06StepItems(summaryStep.Data)
	if mixedWS || (observedWS != "" && observedWS != normRecipe.WorkspaceID) {
		resp := baseResp(model.RefreshStatusOutOfScope)
		resp.RunID = tempRes.RunID
		resp.HideCachedData = true
		resp.FailureCode = "workspace_mismatch"
		resp.FailureReason = "refresh output contained out-of-scope workspace data"
		return finishFlight(resp, &ActionExecError{Status: http.StatusForbidden, Code: resp.FailureCode, Message: resp.FailureReason})
	}

	baseCov := defaultCoverageForItems(summaryStep.Coverage, len(rawItems))
	if fetchStep != nil && fetchStep.Coverage != nil {
		if fetchStep.Coverage.Incomplete || len(fetchStep.Coverage.MissingPages) > 0 || len(fetchStep.Coverage.Gaps) > 0 {
			baseCov.Incomplete = true
			baseCov.Complete = false
			if len(baseCov.MissingPages) == 0 {
				baseCov.MissingPages = slices.Clone(fetchStep.Coverage.MissingPages)
			}
			if len(baseCov.Gaps) == 0 {
				baseCov.Gaps = slices.Clone(fetchStep.Coverage.Gaps)
			}
		}
		if fetchStep.Coverage.PagesRead > baseCov.PagesRead {
			baseCov.PagesRead = fetchStep.Coverage.PagesRead
		}
	}
	if tempRes.BudgetUsed.BudgetExceeded {
		baseCov.Incomplete = true
		baseCov.Complete = false
		if tempRes.BudgetUsed.StopReason != "" && !slices.Contains(baseCov.Gaps, tempRes.BudgetUsed.StopReason) {
			baseCov.Gaps = append(baseCov.Gaps, tempRes.BudgetUsed.StopReason)
		}
	}

	projected := projectTaskItemsWithRecipe(rawItems, baseCov, normRecipe, now)

	// Re-verify none of the returned objects were individually revoked.
	for _, obj := range projected.Objects {
		if err := e.verifyNotRevoked(caller, caller.GrantID, defID, "", obj.ObjectID, normRecipe.WorkspaceID); err != nil {
			resp := baseResp(model.RefreshStatusRevoked)
			resp.RunID = tempRes.RunID
			resp.HideCachedData = true
			resp.FailureCode = "access_revoked"
			resp.FailureReason = err.Error()
			return finishFlight(resp, &ActionExecError{Status: http.StatusForbidden, Code: resp.FailureCode, Message: resp.FailureReason})
		}
	}

	isPartial := projected.Coverage.Status == model.CoveragePartial ||
		len(projected.Coverage.MissingPages) > 0 ||
		len(projected.Coverage.Gaps) > 0 ||
		tempRes.Status == model.ReflexRunIncomplete ||
		tempRes.Status == model.ReflexRunPartial

	// 10. Atomic fencing & publication under gv06 lock so out-of-order / stale
	// responses NEVER overwrite a newer snapshot, and partial reads NEVER clobber
	// the active confirmed pointer (GV-06-2).
	// NOTE: release mgr.mu BEFORE calling finishFlight (which also acquires mgr.mu).
	publishResp, publishErr := func() (model.GeneratedViewRefreshResponse, *ActionExecError) {
		mgr.mu.Lock()
		defer mgr.mu.Unlock()

		trackNow := mgr.views[defID]
		if trackNow == nil {
			trackNow = &gv06ViewRefreshTrack{Recipe: normRecipe}
			mgr.views[defID] = trackNow
		}

		// Re-read current active pointer right before publish.
		ptrNow, okNow, pNowErr := e.store.GetGeneratedViewActivePointer(defID)
		if pNowErr != nil || !okNow {
			resp := baseResp(model.RefreshStatusFailed)
			resp.RunID = tempRes.RunID
			resp.FailureCode = "pointer_not_found"
			resp.FailureReason = "view pointer missing during refresh publish"
			return resp, nil
		}
		curSnap, _, _ := e.store.GetGeneratedViewSnapshot(ptrNow.ActiveSnapshotID)

		// Re-check presentation rev & out-of-order generation / attempt epoch fencing!
		if req.ExpectedPresentationRev > 0 && req.ExpectedPresentationRev != ptrNow.ActivePresentationRev {
			snapCopy := curSnap
			ptrCopy := ptrNow
			resp := baseResp(model.RefreshStatusStaleDiscarded)
			resp.RunID = tempRes.RunID
			resp.DiscardedStale = true
			resp.PreservedSnapshotID = curSnap.SnapshotID
			resp.Snapshot = &snapCopy
			resp.ActivePointer = &ptrCopy
			resp.Coverage = curSnap.Coverage
			resp.LastConfirmedAt = firstNonZeroTime(trackNow.LastConfirmedAt, curSnap.ObservedAt)
			resp.FailureCode = "presentation_rev_changed"
			resp.FailureReason = "presentation revision changed during refresh; stale result discarded"
			return resp, nil
		}
		if trackNow.LastPublishedGen > 0 && req.RefreshGeneration < trackNow.LastPublishedGen {
			snapCopy := curSnap
			ptrCopy := ptrNow
			resp := baseResp(model.RefreshStatusStaleDiscarded)
			resp.RunID = tempRes.RunID
			resp.DiscardedStale = true
			resp.PreservedSnapshotID = curSnap.SnapshotID
			resp.Snapshot = &snapCopy
			resp.ActivePointer = &ptrCopy
			resp.Coverage = curSnap.Coverage
			resp.ObservedAt = curSnap.ObservedAt
			resp.LastConfirmedAt = firstNonZeroTime(trackNow.LastConfirmedAt, curSnap.ObservedAt)
			resp.FailureCode = "stale_generation"
			resp.FailureReason = fmt.Sprintf("late refresh generation %d discarded in favor of published generation %d", req.RefreshGeneration, trackNow.LastPublishedGen)
			return resp, nil
		}
		if trackNow.LastPublishedEpoch > 0 && req.AttemptEpoch < trackNow.LastPublishedEpoch {
			snapCopy := curSnap
			ptrCopy := ptrNow
			resp := baseResp(model.RefreshStatusStaleDiscarded)
			resp.RunID = tempRes.RunID
			resp.DiscardedStale = true
			resp.PreservedSnapshotID = curSnap.SnapshotID
			resp.Snapshot = &snapCopy
			resp.ActivePointer = &ptrCopy
			resp.Coverage = curSnap.Coverage
			resp.ObservedAt = curSnap.ObservedAt
			resp.LastConfirmedAt = firstNonZeroTime(trackNow.LastConfirmedAt, curSnap.ObservedAt)
			resp.FailureCode = "stale_attempt_epoch"
			resp.FailureReason = fmt.Sprintf("late attempt epoch %d discarded in favor of published epoch %d", req.AttemptEpoch, trackNow.LastPublishedEpoch)
			return resp, nil
		}

		ev := model.VerifiedExecutionEvidence{
			ExecutionID:     tempRes.RunID,
			StepID:          "summarize_tasks",
			ActionName:      model.ActionTaskList,
			ReadOnly:        true,
			WorkspaceID:     normRecipe.WorkspaceID,
			SegmentID:       resolvedNow.SourceKey.SegmentID,
			CallerKind:      caller.Kind,
			CallerID:        firstNonEmpty(caller.ID, "host"),
			ObservedAt:      now,
			Coverage:        projected.Coverage,
			Objects:         projected.Objects,
			AvailableFields: slices.Clone(normRecipe.AllowedFields),
			Rows:            projected.Rows,
			Metrics:         projected.Metrics,
			StatusFilter:    normRecipe.StatusFilter,
			WindowDays:      normRecipe.WindowDays,
			TimeField:       normRecipe.TimeField,
			GroupBy:         normRecipe.GroupBy,
			UnknownLabel:    normRecipe.UnknownLabel,
		}
		bindReq := model.ViewBindingRequest{
			SourceExecutionID: tempRes.RunID,
			ResultStepID:      "summarize_tasks",
			AllowedFields:     slices.Clone(normRecipe.AllowedFields),
			WorkspaceID:       normRecipe.WorkspaceID,
			SegmentID:         resolvedNow.SourceKey.SegmentID,
			BlockID:           resolvedNow.SourceKey.BlockID,
			CallerKind:        caller.Kind,
			CallerID:          firstNonEmpty(caller.ID, "host"),
		}

		// Partial / missing-page refreshes record an immutable SnapshotStatusPartial
		// snapshot WITHOUT overwriting ActivePointer.ActiveSnapshotID so the last
		// confirmed valid snapshot stays intact and missing pages never look complete!
		activateNew := !isPartial
		newSnap, newPtr, appendErr := e.store.AppendResultSnapshot(storage.AppendResultSnapshotRequest{
			DefinitionID:              defID,
			CompatiblePresentationRev: ptrNow.ActivePresentationRev,
			Bindings:                  []model.ViewBindingRequest{bindReq},
			BindingVerifier:           &staticEvidenceVerifier{ev: ev},
			RequireVerified:           true,
			Activate:                  &activateNew,
		})
		if appendErr != nil {
			snapCopy := curSnap
			resp := baseResp(model.RefreshStatusFailed)
			resp.RunID = tempRes.RunID
			resp.PreservedSnapshotID = curSnap.SnapshotID
			resp.Snapshot = &snapCopy
			resp.Coverage = curSnap.Coverage
			resp.LastConfirmedAt = firstNonZeroTime(trackNow.LastConfirmedAt, curSnap.ObservedAt)
			resp.FailureCode = "snapshot_append_failed"
			resp.FailureReason = appendErr.Error()
			return resp, nil
		}

		diff := model.ComputeSnapshotDiff(&curSnap, &newSnap)
		if isPartial {
			resp := baseResp(model.RefreshStatusPartial)
			resp.RunID = tempRes.RunID
			resp.PreservedSnapshotID = curSnap.SnapshotID
			resp.Snapshot = &newSnap
			resp.ActivePointer = &newPtr
			resp.Coverage = newSnap.Coverage
			resp.Diff = diff
			resp.ObservedAt = newSnap.ObservedAt
			resp.LastConfirmedAt = firstNonZeroTime(trackNow.LastConfirmedAt, curSnap.ObservedAt)
			resp.FailureCode = "partial_coverage"
			if len(newSnap.Coverage.MissingPages) > 0 {
				resp.FailureReason = fmt.Sprintf("missing pages %v; partial coverage reported without overwriting last confirmed snapshot", newSnap.Coverage.MissingPages)
			} else if len(newSnap.Coverage.Gaps) > 0 {
				resp.FailureReason = fmt.Sprintf("coverage gaps %v; partial coverage reported without overwriting last confirmed snapshot", newSnap.Coverage.Gaps)
			} else {
				resp.FailureReason = "incomplete coverage reported without overwriting last confirmed snapshot"
			}
			return resp, nil
		}

		if req.RefreshGeneration > trackNow.LastPublishedGen {
			trackNow.LastPublishedGen = req.RefreshGeneration
		}
		if req.AttemptEpoch > trackNow.LastPublishedEpoch {
			trackNow.LastPublishedEpoch = req.AttemptEpoch
		}
		trackNow.LastConfirmedSnapID = newSnap.SnapshotID
		trackNow.LastConfirmedAt = newSnap.ObservedAt

		resp := baseResp(model.RefreshStatusVerified)
		resp.RunID = tempRes.RunID
		resp.Snapshot = &newSnap
		resp.ActivePointer = &newPtr
		resp.Coverage = newSnap.Coverage
		resp.Diff = diff
		resp.ObservedAt = newSnap.ObservedAt
		resp.LastConfirmedAt = newSnap.ObservedAt
		return resp, nil
	}()
	return finishFlight(publishResp, publishErr)
}

func (e *Engine) verifyGV06RefreshAuthorization(
	caller model.CallerIdentity,
	defID string,
	viewerSegID string,
	sourceKey model.GeneratedViewSourceKey,
	snap model.GeneratedViewResultSnapshot,
	baseResp func(model.RefreshOutcomeStatus) model.GeneratedViewRefreshResponse,
) (model.GeneratedViewRefreshResponse, *ActionExecError) {
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		resp := baseResp(model.RefreshStatusRevoked)
		resp.HideCachedData = true
		resp.FailureCode = authErr.Code
		resp.FailureReason = authErr.Message
		return resp, fromAuthError(authErr)
	}
	if caller.GrantID != "" && e.isScopedGrantRevoked(caller.GrantID) {
		resp := baseResp(model.RefreshStatusRevoked)
		resp.HideCachedData = true
		resp.FailureCode = "credential_revoked"
		resp.FailureReason = "view grant has been revoked"
		return resp, &ActionExecError{Status: http.StatusForbidden, Code: resp.FailureCode, Message: resp.FailureReason}
	}
	if err := e.verifyNotRevoked(caller, caller.GrantID, defID, snap.SnapshotID, "", sourceKey.WorkspaceID); err != nil {
		resp := baseResp(model.RefreshStatusRevoked)
		resp.HideCachedData = true
		resp.FailureCode = "access_revoked"
		resp.FailureReason = err.Error()
		return resp, &ActionExecError{Status: http.StatusForbidden, Code: resp.FailureCode, Message: resp.FailureReason}
	}
	for _, obj := range snap.Objects {
		if err := e.verifyNotRevoked(caller, caller.GrantID, defID, snap.SnapshotID, obj.ObjectID, sourceKey.WorkspaceID); err != nil {
			resp := baseResp(model.RefreshStatusRevoked)
			resp.HideCachedData = true
			resp.FailureCode = "access_revoked"
			resp.FailureReason = err.Error()
			return resp, &ActionExecError{Status: http.StatusForbidden, Code: resp.FailureCode, Message: resp.FailureReason}
		}
	}
	if err := e.verifyCallerWorkspaceAndSegmentReach(caller, viewerSegID, sourceKey); err != nil {
		resp := baseResp(model.RefreshStatusOutOfScope)
		resp.HideCachedData = true
		resp.FailureCode = "workspace_or_segment_out_of_scope"
		resp.FailureReason = err.Error()
		return resp, &ActionExecError{Status: http.StatusForbidden, Code: resp.FailureCode, Message: resp.FailureReason}
	}
	if err := e.verifyCallerAllowedObject(caller, defID, ""); err != nil {
		resp := baseResp(model.RefreshStatusOutOfScope)
		resp.HideCachedData = true
		resp.FailureCode = "object_out_of_scope"
		resp.FailureReason = err.Error()
		return resp, &ActionExecError{Status: http.StatusForbidden, Code: resp.FailureCode, Message: resp.FailureReason}
	}
	return model.GeneratedViewRefreshResponse{}, nil
}

func (e *Engine) verifyGV06SnapshotObjectsNotRevoked(
	caller model.CallerIdentity,
	defID string,
	workspaceID string,
	snap model.GeneratedViewResultSnapshot,
	baseResp func(model.RefreshOutcomeStatus) model.GeneratedViewRefreshResponse,
) (model.GeneratedViewRefreshResponse, *ActionExecError) {
	if err := e.verifyNotRevoked(caller, caller.GrantID, defID, snap.SnapshotID, "", workspaceID); err != nil {
		resp := baseResp(model.RefreshStatusRevoked)
		resp.HideCachedData = true
		resp.FailureCode = "access_revoked"
		resp.FailureReason = err.Error()
		return resp, &ActionExecError{Status: http.StatusForbidden, Code: resp.FailureCode, Message: resp.FailureReason}
	}
	for _, obj := range snap.Objects {
		if err := e.verifyNotRevoked(caller, caller.GrantID, defID, snap.SnapshotID, obj.ObjectID, workspaceID); err != nil {
			resp := baseResp(model.RefreshStatusRevoked)
			resp.HideCachedData = true
			resp.FailureCode = "access_revoked"
			resp.FailureReason = err.Error()
			return resp, &ActionExecError{Status: http.StatusForbidden, Code: resp.FailureCode, Message: resp.FailureReason}
		}
	}
	return model.GeneratedViewRefreshResponse{}, nil
}
