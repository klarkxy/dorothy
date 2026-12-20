package core

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"dorothy/internal/model"
)

type gv07ExtractedSource struct {
	DefinitionID      string
	SourceExecutionID string
	ResultStepID      string
	WorkspaceID       string
	OriginSegmentID   string
	Recipe            model.ManagedTaskQueryRecipe
	SourcePinned      bool
}

// ProposeGeneratedViewReflexCandidate extracts strictly replayable, read-only
// managed task query steps from a verified GeneratedView (pinned OR unpinned!)
// or a verified GV-06 read-only task execution into an isolated P2-12
// ReflexCandidate along with a transparent review diff and canonical digest
// (GV-07 step 1–2, D171).
//
// Invariants:
//   - Works whether the view is pinned or NOT pinned.
//   - Rejects selections, snapshot copies, fork-local permissions, scripts, and credentials.
//   - Local card filters are NOT copied unless listed in req.ExplicitFilters.
//   - Produces ZERO notifications, ZERO business writes, ZERO active rules,
//     ZERO formal dedup records, and ZERO model calls.
func (e *Engine) ProposeGeneratedViewReflexCandidate(
	ctx context.Context,
	caller model.CallerIdentity,
	req model.GeneratedViewReflexProposeRequest,
) (model.GeneratedViewReflexProposeResponse, *ActionExecError) {
	_ = ctx
	if err := e.ensureRunning(); err != nil {
		return model.GeneratedViewReflexProposeResponse{}, &ActionExecError{
			Status:  http.StatusServiceUnavailable,
			Code:    "engine_unavailable",
			Message: err.Error(),
		}
	}
	if authErr := e.requireReflexCandidateCaller(caller); authErr != nil {
		return model.GeneratedViewReflexProposeResponse{}, authErr
	}
	if caller.Kind == model.CallerSegmentAttempt {
		if caller.Scope.Role == model.SegmentRoleDream || caller.Scope.Role == model.SegmentRoleTask {
			return model.GeneratedViewReflexProposeResponse{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "view_reflex_propose_forbidden",
				Message: fmt.Sprintf("segment role %q cannot propose persistent view reflexes", caller.Scope.Role),
			}
		}
	}
	if err := req.Validate(); err != nil {
		return model.GeneratedViewReflexProposeResponse{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_view_reflex_request",
			Message: err.Error(),
		}
	}

	// 1. Verify and normalize trigger schedule/timezone or read-only event trigger early.
	normTrigger, trigErr := e.normalizeReflexTrigger(req.Trigger)
	if trigErr != nil {
		return model.GeneratedViewReflexProposeResponse{}, trigErr
	}
	if normTrigger.Kind == model.ReflexTriggerEvent && len(normTrigger.DedupFields) == 0 {
		normTrigger.DedupFields = []string{"task_id", "attempt_id"}
	}

	// 2. Extract verified read-only ManagedTaskQueryRecipe from DefinitionID or SourceExecutionID.
	src, extractErr := e.extractVerifiedTaskQueryForGV07(caller, req)
	if extractErr != nil {
		return model.GeneratedViewReflexProposeResponse{}, extractErr
	}

	// 3. Resolve relative window, grouping, and explicitly opted-in filters.
	relWindow := strings.TrimSpace(req.RelativeWindow)
	if relWindow == "" && src.Recipe.WindowDays > 0 {
		relWindow = fmt.Sprintf("%dd", src.Recipe.WindowDays)
	}
	if relWindow != "" {
		if _, err := model.ParseGV07RelativeWindowDays(relWindow); err != nil {
			return model.GeneratedViewReflexProposeResponse{}, &ActionExecError{
				Status:  http.StatusBadRequest,
				Code:    "invalid_relative_window",
				Message: err.Error(),
			}
		}
	}

	groupBy := firstNonEmpty(req.GroupBy, src.Recipe.GroupBy)
	if groupBy == "" && strings.EqualFold(strings.TrimSpace(src.Recipe.StatusFilter), "failed") {
		groupBy = "failure_reason"
	}
	unknownLabel := firstNonEmpty(req.UnknownLabel, src.Recipe.UnknownLabel, "未知")
	recipient := strings.TrimSpace(req.Recipient)

	plan, planErr := buildGV07PersistentPlan(src.Recipe, relWindow, groupBy, unknownLabel, req.ExplicitFilters)
	if planErr != nil {
		return model.GeneratedViewReflexProposeResponse{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_view_reflex_plan",
			Message: planErr.Error(),
		}
	}

	scope := model.ReflexScopeSpec{
		Workspace:      src.WorkspaceID,
		RelativeWindow: relWindow,
		Recipient:      recipient,
		AllowedActions: []model.ActionName{model.ActionTaskList},
	}

	notifTitle := strings.TrimSpace(req.NotificationTitle)
	if notifTitle == "" {
		notifTitle = strings.TrimSpace(req.Name)
	}
	notif := &model.ReflexNotificationSpec{
		Recipient: recipient,
		Title:     notifTitle,
		Template:  strings.TrimSpace(req.NotificationTemplate),
	}

	var cond *model.ReflexConditionSpec
	if normTrigger.Kind == model.ReflexTriggerEvent && len(req.ExplicitFilters) > 0 {
		filters := make([]model.ReflexFilter, 0, len(req.ExplicitFilters))
		for _, f := range req.ExplicitFilters {
			filters = append(filters, f.ToReflexFilter())
		}
		cond = &model.ReflexConditionSpec{
			Kind:    model.ReflexConditionFieldMatch,
			Filters: filters,
		}
	}

	// Static eligibility verification with strict explicit scope check before saving candidate.
	elig := model.ValidatePersistentReflexSpec(normTrigger, scope, plan, cond, notif, "", "", true)
	if !elig.Eligible {
		return model.GeneratedViewReflexProposeResponse{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "ineligible_persistent_reflex",
			Message: strings.Join(elig.Reasons, "; "),
		}
	}
	if _, valErr := validateTemporaryReflexPlan(plan); valErr != nil {
		return model.GeneratedViewReflexProposeResponse{}, valErr
	}

	now := e.now().UTC()
	var provenance []model.ReflexProvenance
	if src.DefinitionID != "" {
		provenance = append(provenance, model.ReflexProvenance{
			Kind:       "generated_view",
			RefID:      src.DefinitionID,
			Summary:    fmt.Sprintf("workspace=%s pinned=%t", src.WorkspaceID, src.SourcePinned),
			RecordedAt: now,
		})
	}
	if src.SourceExecutionID != "" {
		provenance = append(provenance, model.ReflexProvenance{
			Kind:       "temp_reflex_run",
			RefID:      src.SourceExecutionID,
			Summary:    fmt.Sprintf("step=%s action=%s", src.ResultStepID, model.ActionTaskList),
			RecordedAt: now,
		})
	}

	notAutomated := []string{
		"禁止任何写操作或修改任务状态",
		"不复制界面选中行、历史快照、临时视图通道或分叉局部权限",
		"不自动调用模型推理，自由文本根因分析仍需人工或 Dot 另行处理",
	}

	cand, createErr := e.CreateReflexCandidate(caller, model.ReflexCandidateCreateRequest{
		Title:           strings.TrimSpace(req.Name),
		Summary:         firstNonEmpty(req.Description, buildGV07CandidateSummary(src.WorkspaceID, normTrigger, relWindow, recipient)),
		Origin:          model.ReflexOriginTemporaryReflex,
		Provenance:      provenance,
		NotAutomated:    notAutomated,
		ProposedTrigger: normTrigger,
		Scope:           scope,
		Plan:            plan,
		Condition:       cond,
		Notification:    notif,
		ExitCondition:   req.ExitCondition,
		Samples:         slices.Clone(req.Samples),
	})
	if createErr != nil {
		return model.GeneratedViewReflexProposeResponse{}, createErr
	}

	digest := model.ComputeReflexCandidateDigest(cand)
	review := buildGV07ReviewDiff(cand, digest, src, req.ExplicitFilters, req.LocalDisplayFilters, req.GrantExpiresAt)

	return model.GeneratedViewReflexProposeResponse{
		Candidate:          cand,
		CandidateDigest:    digest,
		Review:             review,
		SideEffects:        0,
		NotificationsSent:  0,
		DedupConsumed:      0,
		ActiveRulesCreated: 0,
	}, nil
}

// TestRunGeneratedViewReflexCandidate runs a zero-side-effect dry-run of a
// proposed candidate via P2-12 TestRunReflexCandidate, guaranteeing zero real
// notifications, zero business writes, zero dedup consumption, and zero model calls.
func (e *Engine) TestRunGeneratedViewReflexCandidate(
	ctx context.Context,
	caller model.CallerIdentity,
	candID string,
	req model.ReflexTrialRequest,
) (model.ReflexTrialReport, string, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ReflexTrialReport{}, "", &ActionExecError{
			Status:  http.StatusServiceUnavailable,
			Code:    "engine_unavailable",
			Message: err.Error(),
		}
	}
	cand, found, err := e.store.GetReflexCandidate(candID)
	if err != nil {
		return model.ReflexTrialReport{}, "", &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.ReflexTrialReport{}, "", &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "reflex candidate not found"}
	}
	rep, execErr := e.TestRunReflexCandidate(ctx, caller, candID, req)
	if execErr != nil {
		return model.ReflexTrialReport{}, "", execErr
	}
	return rep, model.ComputeReflexCandidateDigest(cand), nil
}

// RejectGeneratedViewReflexCandidate declines a proposed candidate with strictly
// zero notifications, zero business writes, zero dedup consumption, and zero rules.
func (e *Engine) RejectGeneratedViewReflexCandidate(
	caller model.CallerIdentity,
	req model.GeneratedViewReflexRejectRequest,
) (model.GeneratedViewReflexRejectResponse, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.GeneratedViewReflexRejectResponse{}, &ActionExecError{
			Status:  http.StatusServiceUnavailable,
			Code:    "engine_unavailable",
			Message: err.Error(),
		}
	}
	if authErr := e.requireReflexOwner(caller, "view.reflex.reject"); authErr != nil {
		return model.GeneratedViewReflexRejectResponse{}, authErr
	}
	cid := strings.TrimSpace(req.CandidateID)
	if cid == "" {
		return model.GeneratedViewReflexRejectResponse{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_request",
			Message: "candidate_id is required",
		}
	}
	cand, found, err := e.store.GetReflexCandidate(cid)
	if err != nil {
		return model.GeneratedViewReflexRejectResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.GeneratedViewReflexRejectResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "reflex candidate not found"}
	}
	if cand.Status == model.ReflexCandidatePromoted {
		return model.GeneratedViewReflexRejectResponse{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "candidate_already_promoted",
			Message: "candidate has already been promoted to a persistent rule",
		}
	}
	cand.Status = model.ReflexCandidateRejected
	if reason := strings.TrimSpace(req.Reason); reason != "" {
		cand.Provenance = append(cand.Provenance, model.ReflexProvenance{
			Kind:       "owner_rejected",
			RefID:      caller.SourceLabel(),
			Summary:    reason,
			RecordedAt: e.now().UTC(),
		})
	}
	if err := e.store.UpdateReflexCandidate(cand); err != nil {
		return model.GeneratedViewReflexRejectResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	return model.GeneratedViewReflexRejectResponse{
		Candidate:         cand,
		Rejected:          true,
		NotificationsSent: 0,
		BusinessWrites:    0,
		DedupConsumed:     0,
		RulesCreated:      0,
	}, nil
}

// EnableGeneratedViewReflex promotes and enables a reviewed candidate ONLY when:
//  1. Caller holds explicit owner authority (fork/dream/task/unverified callers fail closed).
//  2. Candidate is still Pending and its live digest matches ExpectedCandidateDigest
//     ("仅在候选版本及独立长期授权均有效时启用" / catches "候选被改").
//  3. Candidate remains strictly read-only (ActionTaskList only, AllowWrite=false, AllowNotify=true).
//  4. An independent active owner ReflexAuthGrant strictly scopes to read-only + notify-only
//     within an explicit approved workspace (no overly broad write-capable or unrestricted grants!).
//  5. Works identically whether the source GeneratedView is pinned or NOT pinned!
func (e *Engine) EnableGeneratedViewReflex(
	caller model.CallerIdentity,
	req model.GeneratedViewReflexEnableRequest,
) (model.GeneratedViewReflexEnableResponse, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.GeneratedViewReflexEnableResponse{}, &ActionExecError{
			Status:  http.StatusServiceUnavailable,
			Code:    "engine_unavailable",
			Message: err.Error(),
		}
	}
	if authErr := e.requireReflexOwner(caller, "view.reflex.enable"); authErr != nil {
		return model.GeneratedViewReflexEnableResponse{}, authErr
	}
	if err := req.Validate(); err != nil {
		return model.GeneratedViewReflexEnableResponse{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_view_reflex_enable",
			Message: err.Error(),
		}
	}

	cand, found, err := e.store.GetReflexCandidate(req.CandidateID)
	if err != nil {
		return model.GeneratedViewReflexEnableResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.GeneratedViewReflexEnableResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "reflex candidate not found"}
	}
	if cand.Status != model.ReflexCandidatePending {
		return model.GeneratedViewReflexEnableResponse{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "candidate_not_pending",
			Message: fmt.Sprintf("candidate %q is %q and cannot be enabled", cand.ID, cand.Status),
		}
	}

	// 1. Strict candidate digest verification (blocks enabling if candidate was modified!).
	liveDigest := model.ComputeReflexCandidateDigest(cand)
	if liveDigest != strings.TrimSpace(req.ExpectedCandidateDigest) {
		return model.GeneratedViewReflexEnableResponse{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "candidate_modified",
			Message: "reflex candidate was modified after review; re-review and test-run before enabling",
		}
	}

	// 2. Enforce GV-07 strict read-only task query + managed master notification boundary.
	if err := validateGV07CandidateReadOnlyContract(cand); err != nil {
		return model.GeneratedViewReflexEnableResponse{}, err
	}
	now := e.now().UTC()
	if cand.ExitCondition.ExpiresAt != nil && !cand.ExitCondition.ExpiresAt.IsZero() && !now.Before(*cand.ExitCondition.ExpiresAt) {
		return model.GeneratedViewReflexEnableResponse{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "rule_expired",
			Message: "candidate exit_condition.expires_at has already passed",
		}
	}
	if req.CreateGrant != nil && req.CreateGrant.ExpiresAt != nil && !req.CreateGrant.ExpiresAt.IsZero() && !now.Before(*req.CreateGrant.ExpiresAt) {
		return model.GeneratedViewReflexEnableResponse{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "grant_expired",
			Message: "create_grant.expires_at has already passed",
		}
	}

	// 3. Pre-verify existing grant BEFORE promoting, or create a strictly scoped
	// read-only + notify-only independent owner grant.
	var grant model.ReflexAuthGrant
	createdNewGrant := false
	if strings.TrimSpace(req.GrantID) != "" {
		pseudoRule := model.ReflexRule{
			Name:          cand.Title,
			Trigger:       cand.ProposedTrigger,
			Scope:         cand.Scope,
			Plan:          cand.Plan,
			Condition:     cand.Condition,
			Notification:  cand.Notification,
			GrantID:       strings.TrimSpace(req.GrantID),
			ExitCondition: cand.ExitCondition,
		}
		verified, _, gErr := e.verifyRuleGrant(pseudoRule, req.GrantID, now)
		if gErr != nil {
			return model.GeneratedViewReflexEnableResponse{}, gErr
		}
		if verified.AllowWrite {
			return model.GeneratedViewReflexEnableResponse{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "grant_too_broad",
				Message: fmt.Sprintf("grant %q permits writes; GV-07 view reflex requires a read-only + notify-only grant", verified.ID),
			}
		}
		if len(verified.AllowedActions) != 1 || verified.AllowedActions[0] != model.ActionTaskList {
			return model.GeneratedViewReflexEnableResponse{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "grant_too_broad",
				Message: fmt.Sprintf("grant %q allowed_actions must be strictly [%s] for GV-07 view reflex", verified.ID, model.ActionTaskList),
			}
		}
		if !grantStrictlyScopedToWorkspace(verified, cand.Scope.Workspace) {
			return model.GeneratedViewReflexEnableResponse{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "grant_too_broad",
				Message: fmt.Sprintf("grant %q must be strictly scoped to single workspace %q for GV-07 view reflex", verified.ID, cand.Scope.Workspace),
			}
		}
		grant = verified
	} else {
		createdGrant, gErr := e.CreateReflexGrant(caller, model.ReflexGrantCreateRequest{
			SourceMsgID:       strings.TrimSpace(req.CreateGrant.SourceMsgID),
			Basis:             strings.TrimSpace(req.CreateGrant.Basis),
			Workspace:         cand.Scope.Workspace,
			AllowedWorkspaces: []string{cand.Scope.Workspace},
			AllowedActions:    []model.ActionName{model.ActionTaskList},
			AllowNotify:       true,
			AllowWrite:        false,
			ExpiresAt:         req.CreateGrant.ExpiresAt,
		})
		if gErr != nil {
			return model.GeneratedViewReflexEnableResponse{}, gErr
		}
		grant = createdGrant
		createdNewGrant = true
	}

	// 4. Promote isolated candidate to draft rule and enable via P2-12 service.
	rule, promErr := e.PromoteReflexCandidate(caller, cand.ID, model.ReflexCandidatePromoteRequest{
		Name:        strings.TrimSpace(req.Name),
		Description: strings.TrimSpace(req.Description),
		GrantID:     grant.ID,
		Workspace:   cand.Scope.Workspace,
		Recipient:   cand.Scope.Recipient,
	})
	if promErr != nil {
		if createdNewGrant {
			_, _ = e.store.RevokeReflexGrant(grant.ID, "promote_failed_rollback")
		}
		return model.GeneratedViewReflexEnableResponse{}, promErr
	}

	enabledRule, enErr := e.EnableReflexRule(caller, rule.ID, model.ReflexRuleEnableRequest{
		GrantID: grant.ID,
		Reason:  firstNonEmpty(req.Reason, "owner enabled independent persistent view reflex with grant "+grant.ID),
	})
	if enErr != nil {
		if createdNewGrant {
			_, _ = e.store.RevokeReflexGrant(grant.ID, "enable_failed_rollback")
		}
		return model.GeneratedViewReflexEnableResponse{}, enErr
	}

	sourceDefID := extractProvenanceRef(cand.Provenance, "generated_view")
	sourceExecID := extractProvenanceRef(cand.Provenance, "temp_reflex_run")
	pinned := e.isDefinitionPinnedReadOnly(cand.Scope.Workspace, sourceDefID)
	srcMeta := gv07ExtractedSource{
		DefinitionID:      sourceDefID,
		SourceExecutionID: sourceExecID,
		WorkspaceID:       cand.Scope.Workspace,
		Recipe:            extractRecipeSummaryFromCandidate(cand),
		SourcePinned:      pinned,
	}
	includedFilters := extractExplicitFiltersFromCandidate(cand)
	review := buildGV07ReviewDiff(cand, liveDigest, srcMeta, includedFilters, nil, grant.ExpiresAt)

	return model.GeneratedViewReflexEnableResponse{
		Rule:               enabledRule,
		Grant:              grant,
		CandidateID:        cand.ID,
		CandidateDigest:    liveDigest,
		Review:             review,
		SourcePinned:       pinned,
		IndependentFromPin: true,
		ModelCalls:         0,
	}, nil
}

// DiscoverGeneratedViewReflexRules lists independently managed persistent reflex
// rules — including unpinned / orphan-entry rules ("无入口规则") — alongside
// non-granting pin navigation links, live grant status, and the read-only latest
// confirmed execution result (GV-07 step 3).
func (e *Engine) DiscoverGeneratedViewReflexRules(
	caller model.CallerIdentity,
	req model.GeneratedViewReflexDiscoverRequest,
) (model.GeneratedViewReflexDiscoveryResponse, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.GeneratedViewReflexDiscoveryResponse{}, &ActionExecError{
			Status:  http.StatusServiceUnavailable,
			Code:    "engine_unavailable",
			Message: err.Error(),
		}
	}
	if authErr := e.authorizeReflexAction(caller, model.ActionViewReflexDiscover, strings.TrimSpace(req.WorkspaceID), strings.TrimSpace(req.DefinitionID)); authErr != nil {
		return model.GeneratedViewReflexDiscoveryResponse{}, authErr
	}
	filterWS := strings.TrimSpace(req.WorkspaceID)
	if filterWS != "" && !callerAllowsReflexWorkspace(caller, filterWS) {
		return model.GeneratedViewReflexDiscoveryResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("workspace %q is outside caller scope", filterWS),
		}
	}
	filterDefID := strings.TrimSpace(req.DefinitionID)

	rules, err := e.store.ListReflexRules(req.IncludeAll)
	if err != nil {
		return model.GeneratedViewReflexDiscoveryResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}

	// Cache workspace pinned entries read-only to correlate optional navigation links.
	pinsByWS := make(map[string][]model.PinnedGeneratedViewEntry)
	loadPins := func(ws string) []model.PinnedGeneratedViewEntry {
		ws = strings.TrimSpace(ws)
		if ws == "" {
			return nil
		}
		if cached, ok := pinsByWS[ws]; ok {
			return cached
		}
		entries, _, pErr := e.store.ListPinnedGeneratedViews(ws)
		if pErr != nil {
			entries = nil
		}
		pinsByWS[ws] = entries
		return entries
	}

	items := make([]model.GeneratedViewReflexDiscoveryItem, 0, len(rules))
	orphanCount := 0
	for _, r := range rules {
		if !callerAllowsReflexWorkspace(caller, r.Scope.Workspace) {
			continue
		}
		if filterWS != "" && r.Scope.Workspace != filterWS {
			continue
		}
		sourceDefID := extractProvenanceRef(r.Provenance, "generated_view")
		if filterDefID != "" && sourceDefID != filterDefID {
			continue
		}

		var linkedPins []string
		for _, pin := range loadPins(r.Scope.Workspace) {
			matched := false
			if sourceDefID != "" && pin.DefinitionID == sourceDefID {
				matched = true
			}
			for _, rr := range pin.RuleRefs {
				if rr.RuleID == r.ID {
					matched = true
					break
				}
			}
			if matched && !slices.Contains(linkedPins, pin.PinID) {
				linkedPins = append(linkedPins, pin.PinID)
			}
		}

		var grantStatus model.ReflexGrantStatus
		var grantExpires *time.Time
		if r.GrantID != "" {
			if g, ok, gErr := e.store.GetReflexGrant(r.GrantID); gErr == nil && ok {
				grantStatus = g.Status
				grantExpires = g.ExpiresAt
			}
		}

		var latestConfirmed *model.ReflexRuleRun
		var latestAttemptStatus model.ReflexRuleRunStatus
		var latestAttemptReason string
		if runs, runErr := e.store.ListReflexRuleRuns(r.ID); runErr == nil && len(runs) > 0 {
			last := runs[len(runs)-1]
			latestAttemptStatus = last.Status
			latestAttemptReason = last.Reason
			for i := len(runs) - 1; i >= 0; i-- {
				if runs[i].Status == model.ReflexRuleRunSucceeded {
					cp := runs[i]
					latestConfirmed = &cp
					break
				}
			}
		}

		hasPin := len(linkedPins) > 0
		if !hasPin {
			orphanCount++
		}
		items = append(items, model.GeneratedViewReflexDiscoveryItem{
			Rule:                    r,
			GrantStatus:             grantStatus,
			GrantExpiresAt:          grantExpires,
			SourceDefinitionID:      sourceDefID,
			LinkedPinIDs:            linkedPins,
			HasPinnedEntry:          hasPin,
			OrphanFromPins:          !hasPin,
			LatestConfirmedRun:      latestConfirmed,
			LatestAttemptStatus:     latestAttemptStatus,
			LatestAttemptReason:     latestAttemptReason,
			ManageableInScheduleApp: true,
			ReadOnlyResultView:      true,
		})
	}

	return model.GeneratedViewReflexDiscoveryResponse{
		WorkspaceID:      filterWS,
		Items:            items,
		TotalRules:       len(items),
		OrphanEntryCount: orphanCount,
	}, nil
}
