package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

const (
	defaultReflexMaxCausalDepth = 3
	hardCapReflexMaxCausalDepth = 5
)

// --- Authorization & Live Grant Verification (V2-40, V2-77, V2-78) ---

func (e *Engine) requireReflexOwner(caller model.CallerIdentity, actionName string) *ActionExecError {
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return fromAuthError(authErr)
	}
	switch caller.Kind {
	case model.CallerOwnerClient:
		return nil
	case model.CallerLocalCLI:
		if e.standalone {
			return &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "owner_capability_required",
				Message: fmt.Sprintf("%s in standalone mode requires DORO_OWNER_TOKEN", actionName),
			}
		}
		return nil
	case model.CallerAppView:
		// Built-in Schedule system WebView App (verified via live Core-issued
		// ScopedGrant in ReverifyCaller above) may pause, resume, rollback,
		// revoke, update, or enable rules against existing owner-issued grants,
		// while grant creation/widening remains strictly owner-only (Issue #17, D86).
		switch model.ActionName(actionName) {
		case model.ActionReflexEnable,
			model.ActionReflexUpdate,
			model.ActionReflexPause,
			model.ActionReflexResume,
			model.ActionReflexRollback,
			model.ActionReflexRevoke:
			if e.auth.HasRegisteredViewAction(caller, "system-schedule/", model.ActionName(actionName)) {
				return nil
			}
		}
		return &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "owner_capability_required",
			Message: fmt.Sprintf("%s requires owner authority; caller %q may only submit candidates", actionName, caller.SourceLabel()),
		}
	default:
		return &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "owner_capability_required",
			Message: fmt.Sprintf("%s requires owner authority; caller %q may only submit candidates", actionName, caller.SourceLabel()),
		}
	}
}

func (e *Engine) requireReflexCandidateCaller(caller model.CallerIdentity) *ActionExecError {
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return fromAuthError(authErr)
	}
	switch caller.Kind {
	case model.CallerOwnerClient, model.CallerLocalCLI:
		return nil
	case model.CallerSegmentAttempt:
		if slices.Contains(caller.Scope.AllowedActions, model.ActionReflexCandidateAdd) ||
			slices.Contains(caller.Scope.AllowedActions, model.ActionDreamCandidate) {
			return nil
		}
		return &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "action_out_of_scope",
			Message: fmt.Sprintf("segment %q is not allowed to submit reflex candidates", caller.SegmentID),
		}
	default:
		return &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "action_out_of_scope",
			Message: fmt.Sprintf("caller %q cannot submit reflex candidates", caller.SourceLabel()),
		}
	}
}

// verifyRuleGrant reloads the live durable ReflexAuthGrant from bbolt and verifies
// that it is active, unexpired, and covers the rule's actions, write/notify needs,
// workspace, and target objects (V2-38, V2-40, V2-77, V2-78).
func (e *Engine) verifyRuleGrant(rule model.ReflexRule, overrideGrantID string, now time.Time) (model.ReflexAuthGrant, []model.ActionName, *ActionExecError) {
	grantID := strings.TrimSpace(overrideGrantID)
	if grantID == "" {
		grantID = strings.TrimSpace(rule.GrantID)
	}
	if grantID == "" {
		return model.ReflexAuthGrant{}, nil, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "grant_required",
			Message: "persistent reflex rule requires an active owner authorization grant",
		}
	}
	grant, found, err := e.store.GetReflexGrant(grantID)
	if err != nil {
		return model.ReflexAuthGrant{}, nil, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.ReflexAuthGrant{}, nil, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "grant_not_found",
			Message: fmt.Sprintf("authorization grant %q does not exist", grantID),
		}
	}
	if grant.Status == model.ReflexGrantRevoked {
		return model.ReflexAuthGrant{}, nil, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "grant_revoked",
			Message: fmt.Sprintf("authorization grant %q has been revoked", grantID),
		}
	}
	if !grant.IsActiveAt(now) {
		return model.ReflexAuthGrant{}, nil, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "grant_expired",
			Message: fmt.Sprintf("authorization grant %q is expired or inactive", grantID),
		}
	}

	// Verify workspace scope.
	grantRestrictsWS := strings.TrimSpace(grant.Workspace) != "" || len(grant.AllowedWorkspaces) > 0
	ruleWS := strings.TrimSpace(rule.Scope.Workspace)
	if grantRestrictsWS {
		if ruleWS == "" || !grant.AllowsWorkspace(ruleWS) {
			return model.ReflexAuthGrant{}, nil, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "workspace_out_of_scope",
				Message: fmt.Sprintf("rule workspace %q is outside grant %q scope", ruleWS, grantID),
			}
		}
	}

	// Verify target object scope.
	if len(grant.AllowedTargets) > 0 {
		targets := ruleTargetSet(rule)
		if len(targets) == 0 {
			return model.ReflexAuthGrant{}, nil, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "target_out_of_scope",
				Message: fmt.Sprintf("rule must declare explicit targets within grant %q allowed targets", grantID),
			}
		}
		for _, t := range targets {
			if !grant.AllowsTarget(t) {
				return model.ReflexAuthGrant{}, nil, &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "target_out_of_scope",
					Message: fmt.Sprintf("rule target %q is outside grant %q allowed targets", t, grantID),
				}
			}
		}
	}

	// Verify every action used by rule.Plan (and explicit scope.AllowedActions).
	planActions, hasMutating, collectErr := model.CollectRulePlanActions(rule.Plan)
	if collectErr != nil {
		return model.ReflexAuthGrant{}, nil, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_reflex_plan",
			Message: collectErr.Error(),
		}
	}
	if hasMutating && !grant.AllowWrite {
		return model.ReflexAuthGrant{}, nil, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "write_not_permitted",
			Message: fmt.Sprintf("grant %q does not permit mutating write actions", grantID),
		}
	}
	if rule.Notification != nil && !grant.AllowNotify {
		return model.ReflexAuthGrant{}, nil, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "notify_not_permitted",
			Message: fmt.Sprintf("grant %q does not permit notifications", grantID),
		}
	}

	effectiveActions := make([]model.ActionName, 0, len(planActions))
	for _, act := range planActions {
		if !grant.AllowsAction(act) {
			return model.ReflexAuthGrant{}, nil, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "action_out_of_scope",
				Message: fmt.Sprintf("action %q is not permitted by grant %q", act, grantID),
			}
		}
		if len(rule.Scope.AllowedActions) > 0 && !slices.Contains(rule.Scope.AllowedActions, act) {
			return model.ReflexAuthGrant{}, nil, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "action_out_of_scope",
				Message: fmt.Sprintf("action %q is outside rule allowed_actions", act),
			}
		}
		effectiveActions = append(effectiveActions, act)
	}
	// Verify every step's explicit workspace and target_id against grant.
	for _, st := range rule.Plan.Steps {
		if ws := strings.TrimSpace(st.Workspace); ws != "" && !grant.AllowsWorkspace(ws) {
			return model.ReflexAuthGrant{}, nil, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "workspace_out_of_scope",
				Message: fmt.Sprintf("step %q workspace %q is outside grant %q scope", st.ID, ws, grantID),
			}
		}
		if tid := strings.TrimSpace(st.TargetID); tid != "" && len(grant.AllowedTargets) > 0 && !grant.AllowsTarget(tid) {
			return model.ReflexAuthGrant{}, nil, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "target_out_of_scope",
				Message: fmt.Sprintf("step %q target %q is outside grant %q scope", st.ID, tid, grantID),
			}
		}
	}
	return grant, effectiveActions, nil
}

func ruleTargetSet(rule model.ReflexRule) []string {
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	for _, t := range rule.Scope.TargetObjects {
		add(t)
	}
	if rule.Condition != nil && rule.Condition.Kind == model.ReflexConditionPRReady && rule.Condition.Repo != "" && rule.Condition.PRNumber > 0 {
		add(fmt.Sprintf("pr:%s#%d", strings.TrimSpace(rule.Condition.Repo), rule.Condition.PRNumber))
	}
	for _, st := range rule.Plan.Steps {
		add(st.TargetID)
	}
	return out
}

// --- Durable Grants Management ---

func (e *Engine) CreateReflexGrant(caller model.CallerIdentity, req model.ReflexGrantCreateRequest) (model.ReflexAuthGrant, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ReflexAuthGrant{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.requireReflexOwner(caller, "reflex.grant.create"); authErr != nil {
		return model.ReflexAuthGrant{}, authErr
	}
	if strings.TrimSpace(req.Basis) == "" {
		return model.ReflexAuthGrant{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "authorization basis is required"}
	}
	for _, act := range req.AllowedActions {
		if model.IsForbiddenNestedReflexOp(act) {
			return model.ReflexAuthGrant{}, &ActionExecError{Status: http.StatusBadRequest, Code: "forbidden_action", Message: fmt.Sprintf("action %q cannot be granted to reflex rules", act)}
		}
		spec, ok := model.LookupActionSpec(act)
		if !ok {
			return model.ReflexAuthGrant{}, &ActionExecError{Status: http.StatusBadRequest, Code: "unknown_action", Message: fmt.Sprintf("unknown action %q", act)}
		}
		if !spec.Composable {
			return model.ReflexAuthGrant{}, &ActionExecError{Status: http.StatusBadRequest, Code: "non_composable_action", Message: fmt.Sprintf("action %q is not composable", act)}
		}
		if spec.Mutating && !req.AllowWrite {
			return model.ReflexAuthGrant{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_grant", Message: fmt.Sprintf("mutating action %q requires allow_write=true", act)}
		}
	}

	wsList := slices.Clone(req.AllowedWorkspaces)
	if ws := strings.TrimSpace(req.Workspace); ws != "" && len(wsList) == 0 {
		wsList = []string{ws}
	}

	g, err := e.store.CreateReflexGrant(model.ReflexAuthGrant{
		GrantedBy:         caller.SourceLabel(),
		SourceMsgID:       strings.TrimSpace(req.SourceMsgID),
		Basis:             strings.TrimSpace(req.Basis),
		Workspace:         strings.TrimSpace(req.Workspace),
		AllowedWorkspaces: wsList,
		AllowedActions:    slices.Clone(req.AllowedActions),
		AllowedTargets:    slices.Clone(req.AllowedTargets),
		AllowNotify:       req.AllowNotify,
		AllowWrite:        req.AllowWrite,
		Status:            model.ReflexGrantActive,
		ExpiresAt:         req.ExpiresAt,
	})
	if err != nil {
		return model.ReflexAuthGrant{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	return g, nil
}

func (e *Engine) authorizeReflexAction(caller model.CallerIdentity, act model.ActionName, targetWS, targetID string) *ActionExecError {
	spec, ok := model.LookupActionSpec(act)
	if !ok {
		return &ActionExecError{Status: http.StatusInternalServerError, Code: "unknown_action", Message: string(act)}
	}
	if authErr := e.auth.AuthorizeAction(caller, spec, targetWS, targetID, "", ""); authErr != nil {
		return fromAuthError(authErr)
	}
	return nil
}

func callerAllowsReflexWorkspace(caller model.CallerIdentity, ws string) bool {
	ws = strings.TrimSpace(ws)
	switch caller.Kind {
	case model.CallerOwnerClient, model.CallerLocalCLI:
		return true
	case model.CallerSegmentAttempt:
		if caller.Scope.IsProjectRestricted() {
			return caller.Scope.AllowsProject(ws)
		}
		return true
	case model.CallerAppView, model.CallerReflexRule:
		if cws := strings.TrimSpace(caller.Workspace); cws != "" {
			return ws != "" && ws == cws
		}
		return true
	default:
		return false
	}
}

func (e *Engine) ListReflexGrants(caller model.CallerIdentity) ([]model.ReflexAuthGrant, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return nil, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.requireReflexOwner(caller, "reflex.grant.list"); authErr != nil {
		return nil, authErr
	}
	items, err := e.store.ListReflexGrants()
	if err != nil {
		return nil, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	return items, nil
}

func (e *Engine) RevokeReflexGrant(caller model.CallerIdentity, grantID, reason string) (model.ReflexAuthGrant, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ReflexAuthGrant{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.requireReflexOwner(caller, "reflex.grant.revoke"); authErr != nil {
		return model.ReflexAuthGrant{}, authErr
	}
	g, err := e.store.RevokeReflexGrant(grantID, reason)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return model.ReflexAuthGrant{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "grant not found"}
		}
		return model.ReflexAuthGrant{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	// Cancel any unstarted follow-ups on rules bound to this revoked grant immediately.
	if rules, lErr := e.store.ListReflexRules(true); lErr == nil {
		for _, r := range rules {
			if r.GrantID == g.ID {
				_, _ = e.store.CancelReflexRuleFollowUps(r.ID, "grant_revoked")
			}
		}
	}
	return g, nil
}

func (e *Engine) NarrowReflexGrant(caller model.CallerIdentity, grantID string, req model.ReflexGrantNarrowRequest) (model.ReflexAuthGrant, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ReflexAuthGrant{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.requireReflexOwner(caller, "reflex.grant.narrow"); authErr != nil {
		return model.ReflexAuthGrant{}, authErr
	}
	g, err := e.store.NarrowReflexGrant(grantID, req)
	if err != nil {
		switch {
		case errors.Is(err, storage.ErrNotFound):
			return model.ReflexAuthGrant{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "grant not found"}
		case errors.Is(err, storage.ErrGrantWideningRejected):
			return model.ReflexAuthGrant{}, &ActionExecError{Status: http.StatusForbidden, Code: "grant_widening_rejected", Message: err.Error()}
		default:
			return model.ReflexAuthGrant{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
	}
	return g, nil
}

// --- Isolated Reflex Candidates (V2-39, V2-78) ---

func (e *Engine) CreateReflexCandidate(caller model.CallerIdentity, req model.ReflexCandidateCreateRequest) (model.ReflexCandidate, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ReflexCandidate{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.requireReflexCandidateCaller(caller); authErr != nil {
		return model.ReflexCandidate{}, authErr
	}
	if strings.TrimSpace(req.Title) == "" {
		return model.ReflexCandidate{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "candidate title is required"}
	}

	// Strictly reject raw scripts, temporary session credentials/refs, and non-composable actions.
	elig := model.ValidatePersistentReflexSpec(
		req.ProposedTrigger,
		req.Scope,
		req.Plan,
		req.Condition,
		req.Notification,
		req.RawScript,
		req.TempRef,
		false, // Candidates may carry un-explicitized scope until promoted, but NEVER temp creds/scripts.
	)
	if !elig.Eligible {
		return model.ReflexCandidate{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "ineligible_reflex_candidate",
			Message: strings.Join(elig.Reasons, "; "),
		}
	}
	if strings.TrimSpace(req.Scope.Workspace) == "" && caller.Kind == model.CallerSegmentAttempt && caller.Scope.IsProjectRestricted() {
		if cws := strings.TrimSpace(caller.Workspace); cws != "" {
			req.Scope.Workspace = cws
		} else if len(caller.Scope.AllowedProjects) == 1 {
			req.Scope.Workspace = strings.TrimSpace(caller.Scope.AllowedProjects[0])
		}
	}
	if !callerAllowsReflexWorkspace(caller, req.Scope.Workspace) {
		return model.ReflexCandidate{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("candidate scope workspace %q is outside caller scope", req.Scope.Workspace),
		}
	}
	if planWS := strings.TrimSpace(req.Plan.Workspace); planWS != "" && !callerAllowsReflexWorkspace(caller, planWS) {
		return model.ReflexCandidate{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("candidate plan workspace %q is outside caller scope", planWS),
		}
	}
	for _, st := range req.Plan.Steps {
		if stWS := strings.TrimSpace(st.Workspace); stWS != "" && !callerAllowsReflexWorkspace(caller, stWS) {
			return model.ReflexCandidate{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "workspace_out_of_scope",
				Message: fmt.Sprintf("candidate step %q workspace %q is outside caller scope", st.ID, stWS),
			}
		}
	}

	origin := req.Origin
	if origin == "" {
		if caller.Kind == model.CallerSegmentAttempt && caller.Scope.Role == model.SegmentRoleDream {
			origin = model.ReflexOriginDream
		} else {
			origin = model.ReflexOriginRepeatedOp
		}
	}

	cand, err := e.store.CreateReflexCandidate(model.ReflexCandidate{
		Title:           strings.TrimSpace(req.Title),
		Summary:         strings.TrimSpace(req.Summary),
		Origin:          origin,
		Status:          model.ReflexCandidatePending,
		Provenance:      slices.Clone(req.Provenance),
		NotAutomated:    slices.Clone(req.NotAutomated),
		ProposedTrigger: req.ProposedTrigger,
		Scope:           req.Scope,
		Plan:            req.Plan,
		Condition:       req.Condition,
		Notification:    req.Notification,
		ExitCondition:   req.ExitCondition,
		Samples:         slices.Clone(req.Samples),
		CreatedBy:       caller.SourceLabel(),
	})
	if err != nil {
		return model.ReflexCandidate{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	return cand, nil
}

func (e *Engine) ListReflexCandidates(caller model.CallerIdentity, includeAll bool) ([]model.ReflexCandidate, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return nil, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.authorizeReflexAction(caller, model.ActionReflexCandidateList, "", ""); authErr != nil {
		return nil, authErr
	}
	items, err := e.store.ListReflexCandidates(includeAll)
	if err != nil {
		return nil, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	filtered := make([]model.ReflexCandidate, 0, len(items))
	for _, item := range items {
		if callerAllowsReflexWorkspace(caller, item.Scope.Workspace) {
			filtered = append(filtered, item)
		}
	}
	return filtered, nil
}

func (e *Engine) PromoteReflexCandidate(caller model.CallerIdentity, candID string, req model.ReflexCandidatePromoteRequest) (model.ReflexRule, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.requireReflexOwner(caller, "reflex.candidate.promote"); authErr != nil {
		return model.ReflexRule{}, authErr
	}
	cand, found, err := e.store.GetReflexCandidate(candID)
	if err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "reflex candidate not found"}
	}

	trigger := cand.ProposedTrigger
	if req.Trigger != nil {
		trigger = *req.Trigger
	}
	scope := cand.Scope
	if req.Scope != nil {
		scope = *req.Scope
	}
	if ws := strings.TrimSpace(req.Workspace); ws != "" {
		scope.Workspace = ws
	}
	if r := strings.TrimSpace(req.Recipient); r != "" {
		scope.Recipient = r
	}
	notif := cloneNotificationSpec(cand.Notification)
	if notif != nil && strings.TrimSpace(notif.Recipient) == "" {
		notif.Recipient = scope.Recipient
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = cand.Title
	}
	desc := strings.TrimSpace(req.Description)
	if desc == "" {
		desc = cand.Summary
	}

	rule, createErr := e.CreateReflexRule(caller, model.ReflexRuleCreateRequest{
		Name:              name,
		Description:       desc,
		Trigger:           trigger,
		Scope:             scope,
		Plan:              cand.Plan,
		Condition:         cand.Condition,
		Notification:      notif,
		GrantID:           strings.TrimSpace(req.GrantID),
		ExitCondition:     cand.ExitCondition,
		SourceCandidateID: cand.ID,
		Provenance:        cand.Provenance,
	})
	if createErr != nil {
		return model.ReflexRule{}, createErr
	}

	cand.Status = model.ReflexCandidatePromoted
	cand.PromotedRuleID = rule.ID
	_ = e.store.UpdateReflexCandidate(cand)
	return rule, nil
}

// --- Persistent Reflex Rule Lifecycle (Save, Dry-Run, Enable, Update, Pause, Resume, Rollback, Revoke) ---

func (e *Engine) CreateReflexRule(caller model.CallerIdentity, req model.ReflexRuleCreateRequest) (model.ReflexRule, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.requireReflexOwner(caller, "reflex.save"); authErr != nil {
		return model.ReflexRule{}, authErr
	}
	if strings.TrimSpace(req.Name) == "" {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "rule name is required"}
	}

	// Normalize trigger schedule timezone and validate schedule expression early.
	trigger, trigErr := e.normalizeReflexTrigger(req.Trigger)
	if trigErr != nil {
		return model.ReflexRule{}, trigErr
	}

	notif := cloneNotificationSpec(req.Notification)
	if notif != nil && strings.TrimSpace(notif.Recipient) == "" {
		notif.Recipient = strings.TrimSpace(req.Scope.Recipient)
	}

	// Enforce strict eligibility, explicit scope resolution, and zero temp creds/scripts.
	elig := model.ValidatePersistentReflexSpec(
		trigger,
		req.Scope,
		req.Plan,
		req.Condition,
		notif,
		req.RawScript,
		req.TempRef,
		true,
	)
	if !elig.Eligible {
		return model.ReflexRule{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "ineligible_persistent_reflex",
			Message: strings.Join(elig.Reasons, "; "),
		}
	}

	// Validate TemporaryReflexPlan static DAG/filter/budget rules when steps exist.
	if len(req.Plan.Steps) > 0 {
		if _, valErr := validateTemporaryReflexPlan(req.Plan); valErr != nil {
			return model.ReflexRule{}, valErr
		}
	}

	maxDepth := clampCausalDepth(req.MaxConsecutiveTriggers)
	now := e.now().UTC()

	var waitState *model.ReflexWaitState
	if req.Condition != nil && req.Condition.Kind == model.ReflexConditionPRReady {
		waitState = &model.ReflexWaitState{
			Repo:           strings.TrimSpace(req.Condition.Repo),
			PRNumber:       req.Condition.PRNumber,
			CurrentHeadSHA: strings.TrimSpace(req.Condition.CurrentHeadSHA),
			Approvals:      make(map[string]string),
			Checks:         make(map[string]string),
		}
	}

	v1 := model.ReflexRuleVersion{
		Version:                1,
		Status:                 model.ReflexRuleDraft,
		Trigger:                trigger,
		Scope:                  req.Scope,
		Plan:                   sanitizePlanForPersistence(req.Plan, req.Scope.Workspace),
		Condition:              cloneConditionSpec(req.Condition),
		Notification:           notif,
		GrantID:                strings.TrimSpace(req.GrantID),
		ExitCondition:          req.ExitCondition,
		MaxConsecutiveTriggers: maxDepth,
		ChangeReason:           "initial_draft",
		ChangedBy:              caller.SourceLabel(),
		EffectiveFrom:          now,
		CreatedAt:              now,
	}

	rule, err := e.store.CreateReflexRule(model.ReflexRule{
		Name:                   strings.TrimSpace(req.Name),
		Description:            strings.TrimSpace(req.Description),
		Status:                 model.ReflexRuleDraft,
		Version:                1,
		Trigger:                v1.Trigger,
		Scope:                  v1.Scope,
		Plan:                   v1.Plan,
		Condition:              v1.Condition,
		Notification:           v1.Notification,
		GrantID:                v1.GrantID,
		ExitCondition:          v1.ExitCondition,
		MaxConsecutiveTriggers: maxDepth,
		SourceCandidateID:      strings.TrimSpace(req.SourceCandidateID),
		SourceRunID:            strings.TrimSpace(req.SourceRunID),
		OriginSegmentID:        strings.TrimSpace(req.OriginSegmentID),
		Provenance:             slices.Clone(req.Provenance),
		EffectiveFrom:          now,
		WaitState:              waitState,
		Versions:               []model.ReflexRuleVersion{v1},
		AuditLog: []model.ReflexAuditEntry{{
			Timestamp: now,
			Actor:     caller.SourceLabel(),
			Action:    "create_draft",
			Version:   1,
			ToStatus:  model.ReflexRuleDraft,
			Reason:    "saved persistent reflex draft without replaying past temporary results",
		}},
		CreatedBy: caller.SourceLabel(),
	})
	if err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	e.emitReflexRuleChanged(&rule, nil)
	return rule, nil
}

func (e *Engine) GetReflexRule(caller model.CallerIdentity, ruleID string) (model.ReflexRule, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.authorizeReflexAction(caller, model.ActionReflexList, "", ruleID); authErr != nil {
		return model.ReflexRule{}, authErr
	}
	rule, found, err := e.store.GetReflexRule(ruleID)
	if err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "reflex rule not found"}
	}
	if !callerAllowsReflexWorkspace(caller, rule.Scope.Workspace) {
		return model.ReflexRule{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("reflex rule %q workspace %q is outside caller scope", rule.ID, rule.Scope.Workspace),
		}
	}
	return rule, nil
}

func (e *Engine) ListReflexRules(caller model.CallerIdentity, includeAll bool) ([]model.ReflexRule, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return nil, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.authorizeReflexAction(caller, model.ActionReflexList, "", ""); authErr != nil {
		return nil, authErr
	}
	items, err := e.store.ListReflexRules(includeAll)
	if err != nil {
		return nil, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	filtered := make([]model.ReflexRule, 0, len(items))
	for _, item := range items {
		if callerAllowsReflexWorkspace(caller, item.Scope.Workspace) {
			filtered = append(filtered, item)
		}
	}
	return filtered, nil
}

func (e *Engine) EnableReflexRule(caller model.CallerIdentity, ruleID string, req model.ReflexRuleEnableRequest) (model.ReflexRule, *ActionExecError) {
	return e.enableReflexRuleWithAction(caller, "reflex.enable", ruleID, req)
}

func (e *Engine) enableReflexRuleWithAction(caller model.CallerIdentity, actionName, ruleID string, req model.ReflexRuleEnableRequest) (model.ReflexRule, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.requireReflexOwner(caller, actionName); authErr != nil {
		return model.ReflexRule{}, authErr
	}

	e.reflexRuleSchedMu.Lock()
	defer e.reflexRuleSchedMu.Unlock()

	rule, found, err := e.store.GetReflexRule(ruleID)
	if err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "reflex rule not found"}
	}
	if rule.Status == model.ReflexRuleRevoked {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusConflict, Code: "rule_revoked", Message: "revoked reflex rule cannot be re-enabled"}
	}
	if rule.Status == model.ReflexRuleSuperseded {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusConflict, Code: "rule_superseded", Message: "superseded reflex rule cannot be enabled"}
	}

	now := e.now().UTC()
	if rule.ExitCondition.ExpiresAt != nil && !rule.ExitCondition.ExpiresAt.IsZero() && !now.Before(*rule.ExitCondition.ExpiresAt) {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusConflict, Code: "rule_expired", Message: "reflex rule expiration time has already passed"}
	}
	if rule.ExitCondition.MaxFires > 0 && rule.FireCount >= rule.ExitCondition.MaxFires {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusConflict, Code: "rule_expired", Message: "reflex rule max_fires already reached"}
	}

	// Re-verify live durable owner grant and target/workspace scope at enable time (V2-40, V2-77, V2-78).
	grant, _, authErr := e.verifyRuleGrant(rule, req.GrantID, now)
	if authErr != nil {
		return model.ReflexRule{}, authErr
	}

	fromStatus := rule.Status
	rule.GrantID = grant.ID
	rule.Status = model.ReflexRuleEnabled
	rule.BlockedReason = ""
	rule.BlockedNextStep = ""
	rule.ConsecutiveChainCount = 0
	rule.EffectiveFrom = now

	if rule.Trigger.Kind == model.ReflexTriggerSchedule {
		nextFire, schedErr := e.computeNextRuleFire(rule.Trigger, now)
		if schedErr != nil {
			return model.ReflexRule{}, schedErr
		}
		rule.NextFireAt = nextFire.UTC()
	} else {
		rule.NextFireAt = time.Time{}
	}

	for i := range rule.Versions {
		if rule.Versions[i].Version == rule.Version {
			rule.Versions[i].Status = model.ReflexRuleEnabled
			rule.Versions[i].GrantID = grant.ID
			rule.Versions[i].EffectiveFrom = now
		}
	}

	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "enabled with verified owner grant " + grant.ID
	}
	rule.AuditLog = append(rule.AuditLog, model.ReflexAuditEntry{
		Timestamp:  now,
		Actor:      caller.SourceLabel(),
		Action:     "enable",
		Version:    rule.Version,
		FromStatus: fromStatus,
		ToStatus:   model.ReflexRuleEnabled,
		Reason:     reason,
		Detail:     "grant=" + grant.ID,
	})

	if err := e.store.SaveReflexRule(rule); err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	e.emitReflexRuleChanged(&rule, nil)
	return rule, nil
}

func (e *Engine) ResumeReflexRule(caller model.CallerIdentity, ruleID, reason string) (model.ReflexRule, *ActionExecError) {
	return e.enableReflexRuleWithAction(caller, "reflex.resume", ruleID, model.ReflexRuleEnableRequest{Reason: firstNonEmpty(reason, "resumed")})
}

func (e *Engine) UpdateReflexRule(caller model.CallerIdentity, ruleID string, req model.ReflexRuleUpdateRequest) (model.ReflexRule, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.requireReflexOwner(caller, "reflex.update"); authErr != nil {
		return model.ReflexRule{}, authErr
	}

	e.reflexRuleSchedMu.Lock()
	defer e.reflexRuleSchedMu.Unlock()

	rule, found, err := e.store.GetReflexRule(ruleID)
	if err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "reflex rule not found"}
	}
	if rule.Status == model.ReflexRuleRevoked {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusConflict, Code: "rule_revoked", Message: "revoked reflex rule cannot be updated"}
	}

	next := rule
	if req.Name != nil && strings.TrimSpace(*req.Name) != "" {
		next.Name = strings.TrimSpace(*req.Name)
	}
	if req.Description != nil {
		next.Description = strings.TrimSpace(*req.Description)
	}
	if req.Trigger != nil {
		normTrig, trigErr := e.normalizeReflexTrigger(*req.Trigger)
		if trigErr != nil {
			return model.ReflexRule{}, trigErr
		}
		next.Trigger = normTrig
	}
	if req.Scope != nil {
		next.Scope = *req.Scope
	}
	if req.Plan != nil {
		next.Plan = sanitizePlanForPersistence(*req.Plan, next.Scope.Workspace)
	}
	if req.ClearCondition {
		next.Condition = nil
		next.WaitState = nil
	} else if req.Condition != nil {
		next.Condition = cloneConditionSpec(req.Condition)
		if next.Condition.Kind == model.ReflexConditionPRReady {
			next.WaitState = &model.ReflexWaitState{
				Repo:           strings.TrimSpace(next.Condition.Repo),
				PRNumber:       next.Condition.PRNumber,
				CurrentHeadSHA: strings.TrimSpace(next.Condition.CurrentHeadSHA),
				Approvals:      make(map[string]string),
				Checks:         make(map[string]string),
			}
		} else {
			next.WaitState = nil
		}
	}
	if req.Notification != nil {
		next.Notification = cloneNotificationSpec(req.Notification)
		if strings.TrimSpace(next.Notification.Recipient) == "" {
			next.Notification.Recipient = strings.TrimSpace(next.Scope.Recipient)
		}
	}
	if req.GrantID != nil {
		next.GrantID = strings.TrimSpace(*req.GrantID)
	}
	if req.ExitCondition != nil {
		next.ExitCondition = *req.ExitCondition
	}
	if req.MaxConsecutiveTriggers != nil {
		next.MaxConsecutiveTriggers = clampCausalDepth(*req.MaxConsecutiveTriggers)
	}

	elig := model.ValidatePersistentReflexSpec(
		next.Trigger,
		next.Scope,
		next.Plan,
		next.Condition,
		next.Notification,
		req.RawScript,
		req.TempRef,
		true,
	)
	if !elig.Eligible {
		return model.ReflexRule{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "ineligible_persistent_reflex",
			Message: strings.Join(elig.Reasons, "; "),
		}
	}
	if len(next.Plan.Steps) > 0 {
		if _, valErr := validateTemporaryReflexPlan(next.Plan); valErr != nil {
			return model.ReflexRule{}, valErr
		}
	}

	now := e.now().UTC()
	// If currently enabled, the live durable grant MUST cover the updated scope/actions (V2-40, V2-77).
	if next.Status == model.ReflexRuleEnabled {
		if _, _, authErr := e.verifyRuleGrant(next, next.GrantID, now); authErr != nil {
			return model.ReflexRule{}, authErr
		}
	}

	oldVersion := rule.Version
	newVersion := oldVersion + 1
	next.Version = newVersion
	next.EffectiveFrom = now
	next.BlockedReason = ""
	next.BlockedNextStep = ""

	// Atomically switch schedule vs event trigger: unschedule old timer when switching away from schedule!
	if next.Status == model.ReflexRuleEnabled && next.Trigger.Kind == model.ReflexTriggerSchedule {
		nextFire, schedErr := e.computeNextRuleFire(next.Trigger, now)
		if schedErr != nil {
			return model.ReflexRule{}, schedErr
		}
		next.NextFireAt = nextFire.UTC()
	} else {
		next.NextFireAt = time.Time{}
	}

	for i := range next.Versions {
		if next.Versions[i].Version == oldVersion {
			next.Versions[i].Status = model.ReflexRuleSuperseded
		}
	}
	next.Versions = append(next.Versions, model.ReflexRuleVersion{
		Version:                newVersion,
		Status:                 next.Status,
		Trigger:                next.Trigger,
		Scope:                  next.Scope,
		Plan:                   next.Plan,
		Condition:              cloneConditionSpec(next.Condition),
		Notification:           cloneNotificationSpec(next.Notification),
		GrantID:                next.GrantID,
		ExitCondition:          next.ExitCondition,
		MaxConsecutiveTriggers: next.MaxConsecutiveTriggers,
		ChangeReason:           firstNonEmpty(req.ChangeReason, "rule_updated"),
		ChangedBy:              caller.SourceLabel(),
		EffectiveFrom:          now,
		CreatedAt:              now,
	})
	next.AuditLog = append(next.AuditLog, model.ReflexAuditEntry{
		Timestamp:  now,
		Actor:      caller.SourceLabel(),
		Action:     "update",
		Version:    newVersion,
		FromStatus: rule.Status,
		ToStatus:   next.Status,
		Reason:     firstNonEmpty(req.ChangeReason, "updated rule specification"),
		Detail:     fmt.Sprintf("v%d->v%d trigger=%s", oldVersion, newVersion, next.Trigger.Kind),
	})

	if err := e.store.SaveReflexRule(next); err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if rule.Trigger.Kind != next.Trigger.Kind {
		_, _ = e.store.CancelReflexRuleFollowUps(next.ID, "trigger_version_switched")
	}
	e.emitReflexRuleChanged(&next, nil)
	return next, nil
}

func (e *Engine) PauseReflexRule(caller model.CallerIdentity, ruleID, reason string) (model.ReflexRule, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.requireReflexOwner(caller, "reflex.pause"); authErr != nil {
		return model.ReflexRule{}, authErr
	}

	e.reflexRuleSchedMu.Lock()
	defer e.reflexRuleSchedMu.Unlock()

	rule, found, err := e.store.GetReflexRule(ruleID)
	if err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "reflex rule not found"}
	}
	if rule.Status == model.ReflexRuleRevoked {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusConflict, Code: "rule_revoked", Message: "revoked rule cannot be paused"}
	}

	now := e.now().UTC()
	fromStatus := rule.Status
	rule.Status = model.ReflexRulePaused
	rule.NextFireAt = time.Time{}
	for i := range rule.Versions {
		if rule.Versions[i].Version == rule.Version {
			rule.Versions[i].Status = model.ReflexRulePaused
		}
	}
	rule.AuditLog = append(rule.AuditLog, model.ReflexAuditEntry{
		Timestamp:  now,
		Actor:      caller.SourceLabel(),
		Action:     "pause",
		Version:    rule.Version,
		FromStatus: fromStatus,
		ToStatus:   model.ReflexRulePaused,
		Reason:     firstNonEmpty(reason, "paused_by_owner"),
	})
	if err := e.store.SaveReflexRule(rule); err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	_, _ = e.store.CancelReflexRuleFollowUps(rule.ID, firstNonEmpty(reason, "rule_paused"))
	e.emitReflexRuleChanged(&rule, nil)
	return rule, nil
}

func (e *Engine) RevokeReflexRule(caller model.CallerIdentity, ruleID, reason string) (model.ReflexRule, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.requireReflexOwner(caller, "reflex.revoke"); authErr != nil {
		return model.ReflexRule{}, authErr
	}

	e.reflexRuleSchedMu.Lock()
	defer e.reflexRuleSchedMu.Unlock()

	rule, found, err := e.store.GetReflexRule(ruleID)
	if err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "reflex rule not found"}
	}

	now := e.now().UTC()
	fromStatus := rule.Status
	rule.Status = model.ReflexRuleRevoked
	rule.NextFireAt = time.Time{}
	for i := range rule.Versions {
		if rule.Versions[i].Version == rule.Version {
			rule.Versions[i].Status = model.ReflexRuleRevoked
		}
	}
	rule.AuditLog = append(rule.AuditLog, model.ReflexAuditEntry{
		Timestamp:  now,
		Actor:      caller.SourceLabel(),
		Action:     "revoke",
		Version:    rule.Version,
		FromStatus: fromStatus,
		ToStatus:   model.ReflexRuleRevoked,
		Reason:     firstNonEmpty(reason, "revoked_by_owner"),
	})
	if err := e.store.SaveReflexRule(rule); err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	_, _ = e.store.CancelReflexRuleFollowUps(rule.ID, firstNonEmpty(reason, "rule_revoked"))
	e.emitReflexRuleChanged(&rule, nil)
	return rule, nil
}

// RollbackReflexRule rolls back a persistent rule to targetVersion by creating a NEW
// monotonic version with EffectiveFrom=now. It NEVER replays past runs and ALWAYS
// re-verifies live durable grants so revoked permissions can never be restored (V2-40, V2-78).
func (e *Engine) RollbackReflexRule(caller model.CallerIdentity, ruleID string, req model.ReflexRuleRollbackRequest) (model.ReflexRule, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.requireReflexOwner(caller, "reflex.rollback"); authErr != nil {
		return model.ReflexRule{}, authErr
	}
	if req.TargetVersion <= 0 {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "target_version must be positive"}
	}

	e.reflexRuleSchedMu.Lock()
	defer e.reflexRuleSchedMu.Unlock()

	rule, found, err := e.store.GetReflexRule(ruleID)
	if err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "reflex rule not found"}
	}
	if rule.Status == model.ReflexRuleRevoked {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusConflict, Code: "rule_revoked", Message: "revoked reflex rule cannot be rolled back"}
	}

	var target *model.ReflexRuleVersion
	for i := range rule.Versions {
		if rule.Versions[i].Version == req.TargetVersion {
			vCopy := rule.Versions[i]
			target = &vCopy
			break
		}
	}
	if target == nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusNotFound, Code: "version_not_found", Message: fmt.Sprintf("version %d not found on rule %q", req.TargetVersion, ruleID)}
	}

	now := e.now().UTC()
	candidate := rule
	candidate.Trigger = target.Trigger
	candidate.Scope = target.Scope
	candidate.Plan = target.Plan
	candidate.Condition = cloneConditionSpec(target.Condition)
	if candidate.Condition != nil && candidate.Condition.Kind == model.ReflexConditionPRReady {
		candidate.WaitState = &model.ReflexWaitState{
			Repo:           strings.TrimSpace(candidate.Condition.Repo),
			PRNumber:       candidate.Condition.PRNumber,
			CurrentHeadSHA: strings.TrimSpace(candidate.Condition.CurrentHeadSHA),
			Approvals:      make(map[string]string),
			Checks:         make(map[string]string),
		}
	} else {
		candidate.WaitState = nil
	}
	candidate.Notification = cloneNotificationSpec(target.Notification)
	if strings.TrimSpace(target.GrantID) != "" {
		candidate.GrantID = strings.TrimSpace(target.GrantID)
	} else {
		candidate.GrantID = strings.TrimSpace(rule.GrantID)
	}
	candidate.ExitCondition = target.ExitCondition
	candidate.MaxConsecutiveTriggers = clampCausalDepth(target.MaxConsecutiveTriggers)

	// CRITICAL (V2-40, V2-78): Live re-verification of durable grant!
	// Rolling back to an earlier version MUST NEVER restore a revoked or narrowed grant.
	if candidate.GrantID != "" || candidate.Status == model.ReflexRuleEnabled {
		if _, _, authErr := e.verifyRuleGrant(candidate, candidate.GrantID, now); authErr != nil {
			return model.ReflexRule{}, authErr
		}
	}

	oldVersion := rule.Version
	newVersion := oldVersion + 1
	candidate.Version = newVersion
	candidate.EffectiveFrom = now
	candidate.BlockedReason = ""
	candidate.BlockedNextStep = ""

	if candidate.Status == model.ReflexRuleEnabled && candidate.Trigger.Kind == model.ReflexTriggerSchedule {
		nextFire, schedErr := e.computeNextRuleFire(candidate.Trigger, now)
		if schedErr != nil {
			return model.ReflexRule{}, schedErr
		}
		candidate.NextFireAt = nextFire.UTC()
	} else {
		candidate.NextFireAt = time.Time{}
	}

	for i := range candidate.Versions {
		if candidate.Versions[i].Version == oldVersion {
			candidate.Versions[i].Status = model.ReflexRuleSuperseded
		}
	}
	candidate.Versions = append(candidate.Versions, model.ReflexRuleVersion{
		Version:                newVersion,
		Status:                 candidate.Status,
		Trigger:                candidate.Trigger,
		Scope:                  candidate.Scope,
		Plan:                   candidate.Plan,
		Condition:              cloneConditionSpec(candidate.Condition),
		Notification:           cloneNotificationSpec(candidate.Notification),
		GrantID:                candidate.GrantID,
		ExitCondition:          candidate.ExitCondition,
		MaxConsecutiveTriggers: candidate.MaxConsecutiveTriggers,
		ChangeReason:           firstNonEmpty(req.Reason, fmt.Sprintf("rollback_to_v%d", req.TargetVersion)),
		ChangedBy:              caller.SourceLabel(),
		RollbackFromVersion:    req.TargetVersion,
		EffectiveFrom:          now,
		CreatedAt:              now,
	})
	candidate.AuditLog = append(candidate.AuditLog, model.ReflexAuditEntry{
		Timestamp:  now,
		Actor:      caller.SourceLabel(),
		Action:     "rollback",
		Version:    newVersion,
		FromStatus: rule.Status,
		ToStatus:   candidate.Status,
		Reason:     firstNonEmpty(req.Reason, fmt.Sprintf("rolled back to v%d as v%d", req.TargetVersion, newVersion)),
		Detail:     fmt.Sprintf("target_v%d->v%d", req.TargetVersion, newVersion),
	})

	if err := e.store.SaveReflexRule(candidate); err != nil {
		return model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if rule.Trigger.Kind != candidate.Trigger.Kind {
		_, _ = e.store.CancelReflexRuleFollowUps(candidate.ID, "rollback_trigger_switched")
	}
	e.emitReflexRuleChanged(&candidate, nil)
	return candidate, nil
}

// --- Zero-Side-Effect Dry-Run / Trial Run (V2-39, V2-77) ---

func (e *Engine) TestRunReflexCandidate(ctx context.Context, caller model.CallerIdentity, candID string, req model.ReflexTrialRequest) (model.ReflexTrialReport, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ReflexTrialReport{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.authorizeReflexAction(caller, model.ActionReflexTestRun, "", candID); authErr != nil {
		return model.ReflexTrialReport{}, authErr
	}
	cand, found, err := e.store.GetReflexCandidate(candID)
	if err != nil {
		return model.ReflexTrialReport{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.ReflexTrialReport{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "reflex candidate not found"}
	}
	if !callerAllowsReflexWorkspace(caller, cand.Scope.Workspace) {
		return model.ReflexTrialReport{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("candidate %q workspace %q is outside caller scope", cand.ID, cand.Scope.Workspace),
		}
	}

	samples := make([]model.ReflexTrialSample, 0, len(cand.Samples)+len(req.Samples))
	samples = append(samples, cand.Samples...)
	samples = append(samples, req.Samples...)

	pseudoRule := model.ReflexRule{
		ID:            "",
		Name:          cand.Title,
		Trigger:       cand.ProposedTrigger,
		Scope:         cand.Scope,
		Plan:          cand.Plan,
		Condition:     cand.Condition,
		Notification:  cand.Notification,
		GrantID:       strings.TrimSpace(req.GrantID),
		ExitCondition: cand.ExitCondition,
		Provenance:    cand.Provenance,
	}
	if cand.Condition != nil && cand.Condition.Kind == model.ReflexConditionPRReady {
		pseudoRule.WaitState = &model.ReflexWaitState{
			Repo:           strings.TrimSpace(cand.Condition.Repo),
			PRNumber:       cand.Condition.PRNumber,
			CurrentHeadSHA: strings.TrimSpace(cand.Condition.CurrentHeadSHA),
			Approvals:      make(map[string]string),
			Checks:         make(map[string]string),
		}
	}
	report := e.evaluateDryRun(ctx, caller, pseudoRule, cand.ID, req.GrantID, samples)
	return report, nil
}

func (e *Engine) TestRunReflexRule(ctx context.Context, caller model.CallerIdentity, ruleID string, req model.ReflexTrialRequest) (model.ReflexTrialReport, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ReflexTrialReport{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.authorizeReflexAction(caller, model.ActionReflexTestRun, "", ruleID); authErr != nil {
		return model.ReflexTrialReport{}, authErr
	}
	rule, found, err := e.store.GetReflexRule(ruleID)
	if err != nil {
		return model.ReflexTrialReport{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.ReflexTrialReport{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "reflex rule not found"}
	}
	if !callerAllowsReflexWorkspace(caller, rule.Scope.Workspace) {
		return model.ReflexTrialReport{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("reflex rule %q workspace %q is outside caller scope", rule.ID, rule.Scope.Workspace),
		}
	}
	report := e.evaluateDryRun(ctx, caller, rule, "", req.GrantID, req.Samples)
	return report, nil
}

func (e *Engine) evaluateDryRun(
	ctx context.Context,
	caller model.CallerIdentity,
	rule model.ReflexRule,
	candidateID string,
	overrideGrantID string,
	samples []model.ReflexTrialSample,
) model.ReflexTrialReport {
	now := e.now().UTC()
	elig := model.ValidatePersistentReflexSpec(
		rule.Trigger,
		rule.Scope,
		rule.Plan,
		rule.Condition,
		rule.Notification,
		"",
		"",
		candidateID == "",
	)

	report := model.ReflexTrialReport{
		CandidateID:        candidateID,
		RuleID:             rule.ID,
		RuleVersion:        rule.Version,
		DryRun:             true,
		SideEffects:        0,
		ModelCalls:         0,
		Eligible:           elig.Eligible,
		EligibilityReasons: elig.Reasons,
		Provenance:         slices.Clone(rule.Provenance),
		EvaluatedAt:        now,
	}

	grantID := firstNonEmpty(overrideGrantID, rule.GrantID)
	var verifiedGrant *model.ReflexAuthGrant
	var verifiedActions []model.ActionName
	allowLiveReadPreview := localPreviewPlan(rule.Plan)
	if grantID != "" {
		if g, effActs, gErr := e.verifyRuleGrant(rule, grantID, now); gErr != nil {
			report.AuthOK = false
			report.AuthError = gErr.Error()
			allowLiveReadPreview = false
		} else {
			report.AuthOK = true
			verifiedGrant = &g
			verifiedActions = effActs
		}
	} else {
		report.AuthOK = false
		report.AuthError = "no owner authorization grant bound yet"
	}

	// Build predicted actions & read-only summary preview with STRICT ZERO side effects.
	predicted, summaryPreview := e.previewPlanActionsReadOnly(ctx, caller, rule, nil, allowLiveReadPreview, verifiedGrant, verifiedActions)
	report.PredictedActions = predicted
	report.SummaryPreview = summaryPreview

	// Evaluate every supplied positive sample & negative counter-example without mutating state.
	for idx, sample := range samples {
		sampleID := strings.TrimSpace(sample.ID)
		if sampleID == "" {
			sampleID = fmt.Sprintf("sample-%d", idx+1)
		}
		sr := model.ReflexTrialSampleResult{
			SampleID:         sampleID,
			Label:            sample.Label,
			ExpectedMatch:    sample.ExpectedMatch,
			IsCounterExample: sample.IsCounterExample,
		}
		if sample.Event != nil {
			ev := *sample.Event
			if ev.Timestamp.IsZero() {
				ev.Timestamp = now
			}
			// Isolated copy of wait state so dry-run NEVER mutates stored wait state.
			wsCopy := cloneWaitState(rule.WaitState)
			if wsCopy == nil && rule.Condition != nil && rule.Condition.Kind == model.ReflexConditionPRReady {
				wsCopy = &model.ReflexWaitState{
					Repo:           strings.TrimSpace(rule.Condition.Repo),
					PRNumber:       rule.Condition.PRNumber,
					CurrentHeadSHA: strings.TrimSpace(rule.Condition.CurrentHeadSHA),
					Approvals:      make(map[string]string),
					Checks:         make(map[string]string),
				}
			}
			var grantTargets []string
			if verifiedGrant != nil {
				grantTargets = verifiedGrant.AllowedTargets
			}
			matched, skipReason, needsModel, _ := evaluateEventAgainstRuleDry(rule, ev, wsCopy, grantTargets)
			sr.NeedsModel = needsModel
			if needsModel {
				sr.Question = reflexQuestion(rule, ev)
			}
			sr.ActualMatch = matched
			sr.SkipReason = skipReason
			if matched {
				sr.PredictedActions, sr.SummaryPreview = e.previewPlanActionsReadOnly(ctx, caller, rule, sample.Tasks, allowLiveReadPreview, verifiedGrant, verifiedActions)
			} else if skipReason != "" {
				report.SkippedReasons = append(report.SkippedReasons, fmt.Sprintf("%s: %s", sampleID, skipReason))
			}
		} else {
			// Schedule or task-snapshot sample: evaluate read-only summary preview in memory.
			sr.ActualMatch = true
			sr.PredictedActions, sr.SummaryPreview = e.previewPlanActionsReadOnly(ctx, caller, rule, sample.Tasks, allowLiveReadPreview, verifiedGrant, verifiedActions)
		}

		if (sample.IsCounterExample || !sample.ExpectedMatch) && sr.ActualMatch {
			warn := fmt.Sprintf("counter-example %q unexpectedly matched rule trigger/condition", sampleID)
			sr.FalseTriggerWarning = warn
			report.FalseTriggerWarnings = append(report.FalseTriggerWarnings, warn)
		}
		report.SampleResults = append(report.SampleResults, sr)
	}

	return report
}

// previewPlanActionsReadOnly computes predicted actions and optional read-only summary
// previews without executing any mutating action, sending any notification, or touching
// any persistent ledger/history (V2-39, V2-77).
func (e *Engine) previewPlanActionsReadOnly(
	ctx context.Context,
	caller model.CallerIdentity,
	rule model.ReflexRule,
	sampleTasks []model.ManagedTask,
	allowLiveReadPreview bool,
	verifiedGrant *model.ReflexAuthGrant,
	verifiedActions []model.ActionName,
) ([]model.ReflexPredictedAction, any) {
	predicted := make([]model.ReflexPredictedAction, 0, len(rule.Plan.Steps)+1)
	var summaryPreview any

	// If sampleTasks are supplied, preview purely in-memory over sampleTasks.
	if len(sampleTasks) > 0 {
		resolvedPlan := resolvePlanRelativeWindow(rule.Plan, rule.Scope.RelativeWindow, e.now().UTC())
		curTasks := sampleTasks
		for _, st := range resolvedPlan.Steps {
			kind := st.ResolvedKind()
			if kind == model.ReflexStepKindTransform && st.Transform != nil {
				summaryPreview = summarizeTasksInMemory(curTasks, rule.Scope.Workspace, st.Transform)
				curTasks = filterTasksInMemory(curTasks, rule.Scope.Workspace, st.Transform)
			}
		}
	} else if allowLiveReadPreview && len(rule.Plan.Steps) > 0 && !planHasMutatingSteps(rule.Plan) {
		// Purely read-only plan: run under a freshly minted scoped read-only capability
		// bounded by the rule/candidate workspace and permitted targets (NEVER raw caller),
		// with RequestID="" so ExecuteTemporaryReflex writes zero records to reflex_runs.
		if planActions, hasMutating, collectErr := model.CollectRulePlanActions(rule.Plan); collectErr == nil && !hasMutating {
			readOnlyActions := make([]model.ActionName, 0, len(planActions))
			for _, act := range planActions {
				spec, ok := model.LookupActionSpec(act)
				if !ok || !spec.Composable || spec.Mutating {
					continue
				}
				if verifiedGrant != nil && !slices.Contains(verifiedActions, act) {
					continue
				}
				readOnlyActions = append(readOnlyActions, act)
			}
			previewWS := strings.TrimSpace(rule.Scope.Workspace)
			if previewWS == "" && verifiedGrant != nil {
				if gws := strings.TrimSpace(verifiedGrant.Workspace); gws != "" {
					previewWS = gws
				} else if len(verifiedGrant.AllowedWorkspaces) == 1 {
					previewWS = strings.TrimSpace(verifiedGrant.AllowedWorkspaces[0])
				}
			}
			if previewWS == "" {
				if cws := strings.TrimSpace(caller.Workspace); cws != "" {
					previewWS = cws
				} else if caller.Kind == model.CallerSegmentAttempt && caller.Scope.IsProjectRestricted() && len(caller.Scope.AllowedProjects) == 1 {
					previewWS = strings.TrimSpace(caller.Scope.AllowedProjects[0])
				}
			}
			var previewTargets []string
			targetsOK := true
			if verifiedGrant != nil {
				previewTargets, targetsOK = intersectGrantAndRuleTargets(verifiedGrant.AllowedTargets, rule.Scope.TargetObjects)
			} else {
				previewTargets = normalizeNonEmptyStrings(rule.Scope.TargetObjects)
			}
			if targetsOK {
				if scopedGrant, issueErr := e.auth.IssueReflexGrant("preview:"+firstNonEmpty(rule.ID, "candidate"), previewWS, readOnlyActions, previewTargets); issueErr == nil {
					defer e.auth.RevokeScopedToken(scopedGrant.Token)
					planCopy := sanitizePlanForPersistence(rule.Plan, previewWS)
					planCopy = resolvePlanRelativeWindow(planCopy, rule.Scope.RelativeWindow, e.now().UTC())
					planCopy.RequestID = ""
					planCopy.DryRun = false
					if res, err := e.ExecuteTemporaryReflex(ctx, scopedGrant.Identity, planCopy); err == nil {
						for i := len(res.Steps) - 1; i >= 0; i-- {
							if res.Steps[i].Data != nil {
								summaryPreview = res.Steps[i].Data
								break
							}
						}
					}
				}
			}
		}
	}

	// Build deterministic action preview list for every step (intercepting all mutations).
	for _, st := range rule.Plan.Steps {
		kind := st.ResolvedKind()
		op, _ := st.ResolvedOp()
		spec, hasSpec := model.LookupActionSpec(op)
		pa := model.ReflexPredictedAction{
			StepID:       st.ID,
			Kind:         string(kind),
			Action:       op,
			TargetID:     strings.TrimSpace(st.TargetID),
			Workspace:    firstNonEmpty(st.Workspace, rule.Scope.Workspace),
			Mutating:     hasSpec && spec.Mutating,
			WouldExecute: true,
		}
		if kind == model.ReflexStepKindAction || kind == model.ReflexStepKindForEach {
			if !hasSpec || !spec.Composable {
				pa.WouldExecute = false
				pa.ErrorCode = "invalid_action"
				pa.Error = fmt.Sprintf("action %q is unknown or not composable", op)
			}
		}
		predicted = append(predicted, pa)
	}
	if rule.Notification != nil {
		predicted = append(predicted, model.ReflexPredictedAction{
			Kind:         "notification",
			Recipient:    firstNonEmpty(rule.Notification.Recipient, rule.Scope.Recipient),
			Workspace:    rule.Scope.Workspace,
			Mutating:     false,
			WouldExecute: true,
		})
	}
	return predicted, summaryPreview
}

func planHasMutatingSteps(plan model.TemporaryReflexRequest) bool {
	for _, st := range plan.Steps {
		kind := st.ResolvedKind()
		if kind == model.ReflexStepKindAction || kind == model.ReflexStepKindForEach {
			if op, err := st.ResolvedOp(); err == nil {
				if spec, ok := model.LookupActionSpec(op); ok && spec.Mutating {
					return true
				}
			}
		}
	}
	return false
}

func summarizeTasksInMemory(tasks []model.ManagedTask, workspace string, spec *model.ReflexTransformSpec) model.ReflexGroupSummary {
	ws := strings.TrimSpace(workspace)
	unknownLabel := strings.TrimSpace(spec.UnknownLabel)
	if unknownLabel == "" {
		unknownLabel = "unknown"
	}
	groups := make(map[string]int)
	scanned := 0
	matched := 0
	unknownCount := 0
	for _, t := range tasks {
		if ws != "" && strings.TrimSpace(t.Workspace) != ws {
			continue
		}
		scanned++
		rec := taskToRecordMap(t)
		if spec.Filter != nil && !matchReflexFilterMap(rec, *spec.Filter) {
			continue
		}
		matched++
		if spec.GroupBy != "" {
			val := strings.TrimSpace(fmt.Sprintf("%v", rec[spec.GroupBy]))
			if val == "" || val == "<nil>" {
				val = unknownLabel
				unknownCount++
			}
			groups[val]++
		}
	}
	return model.ReflexGroupSummary{
		Empty:        matched == 0,
		Incomplete:   false,
		TotalMatched: matched,
		UnknownCount: unknownCount,
		UnknownLabel: unknownLabel,
		Groups:       groups,
		Coverage: model.ReflexCoverage{
			ScannedRecords: scanned,
			MatchedRecords: matched,
			TotalKnown:     scanned,
			Complete:       true,
			Empty:          matched == 0,
			UnknownCount:   unknownCount,
		},
	}
}

func filterTasksInMemory(tasks []model.ManagedTask, workspace string, spec *model.ReflexTransformSpec) []model.ManagedTask {
	ws := strings.TrimSpace(workspace)
	out := make([]model.ManagedTask, 0, len(tasks))
	for _, t := range tasks {
		if ws != "" && strings.TrimSpace(t.Workspace) != ws {
			continue
		}
		if spec != nil && spec.Filter != nil && !matchReflexFilterMap(taskToRecordMap(t), *spec.Filter) {
			continue
		}
		out = append(out, t)
	}
	return out
}

func taskToRecordMap(t model.ManagedTask) map[string]any {
	m := map[string]any{
		"id":             t.ID,
		"workspace":      t.Workspace,
		"parent_task_id": t.ParentTaskID,
		"title":          t.Title,
		"status":         t.Status,
		"failure_reason": t.FailureReason,
		"progress_note":  t.ProgressNote,
		"evidence":       t.Evidence,
		"updated_by":     t.UpdatedBy,
		"version":        t.Version,
	}
	if !t.UpdatedAt.IsZero() {
		m["updated_at"] = t.UpdatedAt.UTC().Format(time.RFC3339Nano)
	}
	if !t.CreatedAt.IsZero() {
		m["created_at"] = t.CreatedAt.UTC().Format(time.RFC3339Nano)
	}
	return m
}

// --- Schedule Engine Integration (Reusing P2-05 Schedule Engine) ---

func (e *Engine) normalizeReflexTrigger(t model.ReflexTriggerSpec) (model.ReflexTriggerSpec, *ActionExecError) {
	out := t
	out.Kind = model.ReflexTriggerKind(strings.ToLower(strings.TrimSpace(string(out.Kind))))
	switch out.Kind {
	case model.ReflexTriggerSchedule:
		policy, ok := model.NormalizeReminderMissedPolicy(out.MissedPolicy)
		if !ok {
			return model.ReflexTriggerSpec{}, &ActionExecError{
				Status:  http.StatusBadRequest,
				Code:    "invalid_request",
				Message: fmt.Sprintf("invalid missed_policy %q", out.MissedPolicy),
			}
		}
		out.MissedPolicy = policy
		tzName, loc, tzErr := resolveReminderTimezone(out.Timezone, e.now())
		if tzErr != nil {
			return model.ReflexTriggerSpec{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: tzErr.Error()}
		}
		out.Timezone = tzName
		if ce := out.EffectiveCronExpr(); ce != "" {
			if _, err := nextCronFireInLocation(ce, e.now().In(loc), loc); err != nil {
				return model.ReflexTriggerSpec{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: err.Error()}
			}
		} else if strings.TrimSpace(out.When) != "" {
			if _, err := parseReminderTime(out.When, e.now().In(loc)); err != nil {
				return model.ReflexTriggerSpec{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: err.Error()}
			}
		}
	case model.ReflexTriggerEvent, model.ReflexTriggerWebhook:
		out.EventType = strings.TrimSpace(out.EventType)
		out.Source = strings.TrimSpace(out.Source)
	}
	return out, nil
}

func (e *Engine) computeNextRuleFire(t model.ReflexTriggerSpec, now time.Time) (time.Time, *ActionExecError) {
	_, loc, err := resolveReminderTimezone(t.Timezone, now)
	if err != nil {
		return time.Time{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: err.Error()}
	}
	nowInLoc := now.In(loc)
	if ce := t.EffectiveCronExpr(); ce != "" {
		nxt, cErr := nextCronFireInLocation(ce, nowInLoc, loc)
		if cErr != nil {
			return time.Time{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: cErr.Error()}
		}
		return nxt.UTC(), nil
	}
	if t.FireAt != nil && !t.FireAt.IsZero() {
		return t.FireAt.UTC(), nil
	}
	if strings.TrimSpace(t.When) != "" {
		parsed, pErr := parseReminderTime(t.When, nowInLoc)
		if pErr != nil {
			return time.Time{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: pErr.Error()}
		}
		return parsed.UTC(), nil
	}
	return time.Time{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "schedule trigger requires cron_expr, interval, when, or fire_at"}
}

type scheduledReflexRun struct {
	rule model.ReflexRule
	run  model.ReflexRuleRun
}

func (e *Engine) isReflexRuleInFlightLocked(ruleID string) bool {
	return e.reflexRulesInFlight != nil && e.reflexRulesInFlight[ruleID] > 0
}

func (e *Engine) markReflexRunInFlightLocked(ruleID, runID string) bool {
	if e.reflexRunsInFlight == nil {
		e.reflexRunsInFlight = make(map[string]bool)
	}
	if e.reflexRunsInFlight[runID] {
		return false
	}
	e.reflexRunsInFlight[runID] = true
	if e.reflexRulesInFlight == nil {
		e.reflexRulesInFlight = make(map[string]int)
	}
	e.reflexRulesInFlight[ruleID]++
	return true
}

func (e *Engine) clearReflexRunInFlightLocked(item scheduledReflexRun) {
	if !e.reflexRunsInFlight[item.run.ID] {
		return
	}
	delete(e.reflexRunsInFlight, item.run.ID)
	if n := e.reflexRulesInFlight[item.rule.ID]; n <= 1 {
		delete(e.reflexRulesInFlight, item.rule.ID)
	} else {
		e.reflexRulesInFlight[item.rule.ID] = n - 1
	}
}

func (e *Engine) clearReflexRunInFlight(item scheduledReflexRun) {
	e.reflexRuleSchedMu.Lock()
	e.clearReflexRunInFlightLocked(item)
	e.reflexRuleSchedMu.Unlock()
}

func (e *Engine) clearReflexRunsInFlight(runs []scheduledReflexRun) {
	if len(runs) == 0 {
		return
	}
	e.reflexRuleSchedMu.Lock()
	for _, item := range runs {
		e.clearReflexRunInFlightLocked(item)
	}
	e.reflexRuleSchedMu.Unlock()
}

func (e *Engine) checkDueReflexRules(ctx context.Context, now time.Time, startup bool) {
	if e.store == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}

	var toRun []scheduledReflexRun

	e.reflexRuleSchedMu.Lock()
	// 1. Collect any durably recorded schedule/event runs interrupted before completion (crash recovery),
	// skipping runs already executing in a background goroutine.
	toRun = append(toRun, e.collectPendingReflexRuleRunsLocked(ctx)...)

	// 2. Scan enabled scheduled persistent rules (physically isolated from candidates).
	if due, err := e.store.DueReflexRules(now); err == nil && len(due) > 0 {
		for _, rule := range due {
			if ctx.Err() != nil {
				break
			}
			// Single-flight per rule: skip planning/committing a new fire while an
			// earlier run for the same rule is still executing so concurrent ticks
			// never overlap execution or exceed MaxFires with stale FireCount.
			if e.isReflexRuleInFlightLocked(rule.ID) {
				continue
			}
			// Check exit conditions before firing.
			if rule.ExitCondition.ExpiresAt != nil && !rule.ExitCondition.ExpiresAt.IsZero() && !now.Before(*rule.ExitCondition.ExpiresAt) {
				rule.Status = model.ReflexRuleExpired
				rule.NextFireAt = time.Time{}
				_ = e.store.SaveReflexRule(rule)
				e.emitReflexRuleChanged(&rule, nil)
				continue
			}
			if rule.ExitCondition.MaxFires > 0 && rule.FireCount >= rule.ExitCondition.MaxFires {
				rule.Status = model.ReflexRuleExpired
				rule.NextFireAt = time.Time{}
				_ = e.store.SaveReflexRule(rule)
				e.emitReflexRuleChanged(&rule, nil)
				continue
			}

			plan, planErr := planReflexRuleScheduleFire(rule, now)
			if planErr != nil {
				e.emitError(fmt.Sprintf("plan reflex rule %s: %v", rule.ID, planErr))
				continue
			}
			if len(plan.Runs) == 0 {
				continue
			}

			updatedRule, createdRuns, committed, commitErr := e.store.CommitReflexRuleFire(plan)
			if commitErr != nil {
				e.emitError(fmt.Sprintf("commit reflex rule fire %s: %v", rule.ID, commitErr))
				continue
			}
			if !committed || len(createdRuns) == 0 {
				continue
			}

			for _, run := range createdRuns {
				if run.Status == model.ReflexRuleRunSkipped {
					continue
				}
				if e.markReflexRunInFlightLocked(updatedRule.ID, run.ID) {
					toRun = append(toRun, scheduledReflexRun{rule: updatedRule, run: run})
				}
			}
		}
	}
	e.reflexRuleSchedMu.Unlock()

	if len(toRun) == 0 {
		return
	}
	if ctx.Err() != nil {
		e.clearReflexRunsInFlight(toRun)
		return
	}

	if startup {
		defer e.clearReflexRunsInFlight(toRun)
		for _, item := range toRun {
			if ctx.Err() != nil {
				return
			}
			e.finalizeScheduledReflexRuleRun(ctx, item.rule, item.run, now)
			e.clearReflexRunInFlight(item)
		}
		return
	}

	e.lifeMu.Lock()
	if e.closed || !e.started {
		e.lifeMu.Unlock()
		e.clearReflexRunsInFlight(toRun)
		return
	}
	runCtx := ctx
	if runCtx.Done() == nil && e.runCtx != nil {
		runCtx = e.runCtx
	}
	e.wg.Add(1)
	e.lifeMu.Unlock()

	go func() {
		defer e.wg.Done()
		defer e.clearReflexRunsInFlight(toRun)
		for _, item := range toRun {
			if runCtx.Err() != nil {
				return
			}
			e.finalizeScheduledReflexRuleRun(runCtx, item.rule, item.run, now)
			e.clearReflexRunInFlight(item)
		}
	}()
}

func planReflexRuleScheduleFire(rule model.ReflexRule, now time.Time) (storage.ReflexRuleFirePlan, error) {
	if rule.Status != model.ReflexRuleEnabled || rule.Trigger.Kind != model.ReflexTriggerSchedule || rule.NextFireAt.IsZero() || rule.NextFireAt.After(now) {
		return storage.ReflexRuleFirePlan{}, nil
	}

	// Reuse P2-05's exact schedule planning logic via a temporary Reminder view!
	pseudoRem := model.Reminder{
		ID:           rule.ID,
		Text:         rule.Name,
		FireAt:       rule.NextFireAt.UTC(),
		CronExpr:     rule.Trigger.EffectiveCronExpr(),
		Timezone:     rule.Trigger.Timezone,
		MissedPolicy: rule.Trigger.MissedPolicy,
		Status:       model.ReminderActive,
	}
	remPlan, err := planReminderFire(pseudoRem, now)
	if err != nil {
		return storage.ReflexRuleFirePlan{}, err
	}

	nextStatus := model.ReflexRuleEnabled
	if remPlan.NextStatus == model.ReminderFired {
		nextStatus = model.ReflexRuleExpired
	}
	if rule.ExitCondition.ExpiresAt != nil && !rule.ExitCondition.ExpiresAt.IsZero() && !remPlan.NextFireAt.Before(*rule.ExitCondition.ExpiresAt) {
		nextStatus = model.ReflexRuleExpired
	}

	runs := make([]model.ReflexRuleRun, 0, len(remPlan.Triggers))
	remainingFires := -1
	if rule.ExitCondition.MaxFires > 0 {
		remainingFires = rule.ExitCondition.MaxFires - rule.FireCount
		if remainingFires <= 0 {
			return storage.ReflexRuleFirePlan{}, nil
		}
	}
	plannedActive := 0
	for _, tr := range remPlan.Triggers {
		slot := tr.ScheduledAt.UTC()
		status := model.ReflexRuleRunRecorded
		if tr.Status == model.ReminderTriggerSkipped {
			status = model.ReflexRuleRunSkipped
		} else if remainingFires >= 0 {
			if plannedActive >= remainingFires {
				break
			}
			plannedActive++
		}
		runs = append(runs, model.ReflexRuleRun{
			ID:          storage.ReflexRuleScheduleRunID(rule.ID, slot),
			RuleID:      rule.ID,
			RuleVersion: rule.Version,
			TriggerKind: model.ReflexTriggerSchedule,
			TriggerSlot: &slot,
			BusinessKey: "slot:" + slot.Format(time.RFC3339Nano),
			Status:      status,
			Reason:      tr.Detail,
			ModelCalls:  0,
		})
	}
	if remainingFires >= 0 && plannedActive >= remainingFires {
		nextStatus = model.ReflexRuleExpired
	}

	return storage.ReflexRuleFirePlan{
		RuleID:          rule.ID,
		ExpectedVersion: rule.Version,
		ExpectedFireAt:  rule.NextFireAt.UTC(),
		NextStatus:      nextStatus,
		NextFireAt:      remPlan.NextFireAt.UTC(),
		LastFiredAt:     remPlan.LastFiredAt.UTC(),
		Runs:            runs,
	}, nil
}

func (e *Engine) collectPendingReflexRuleRunsLocked(ctx context.Context) []scheduledReflexRun {
	pending, err := e.store.ListIncompleteReflexRuleRuns()
	if err != nil || len(pending) == 0 {
		return nil
	}
	var ready []scheduledReflexRun
	claimedRules := make(map[string]bool)
	for _, run := range pending {
		if ctx != nil && ctx.Err() != nil {
			return ready
		}
		if e.reflexRunsInFlight != nil && e.reflexRunsInFlight[run.ID] {
			continue
		}
		if e.isReflexRuleInFlightLocked(run.RuleID) && !claimedRules[run.RuleID] {
			continue
		}
		rule, found, rErr := e.store.GetReflexRule(run.RuleID)
		if rErr != nil {
			continue
		}
		if !found || rule.Status == model.ReflexRulePaused || rule.Status == model.ReflexRuleRevoked || rule.Status == model.ReflexRuleDraft || rule.Status == model.ReflexRuleSuperseded {
			run.Status = model.ReflexRuleRunCancelled
			run.Reason = "rule_paused_or_revoked_on_recovery"
			_, _ = e.store.UpdateReflexRuleRun(run)
			continue
		}
		if e.markReflexRunInFlightLocked(rule.ID, run.ID) {
			claimedRules[rule.ID] = true
			ready = append(ready, scheduledReflexRun{rule: rule, run: run})
		}
	}
	return ready
}

// --- Deterministic Event & Webhook Dispatcher (V2-11, V2-38, V2-41, V2-77) ---

func (e *Engine) DispatchReflexEvent(ctx context.Context, caller model.CallerIdentity, event model.ReflexEvent) (model.ReflexEventDispatchResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ReflexEventDispatchResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.requireReflexOwner(caller, "reflex.event.dispatch"); authErr != nil {
		return model.ReflexEventDispatchResult{}, authErr
	}
	if strings.TrimSpace(event.Kind) == "" {
		return model.ReflexEventDispatchResult{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "event kind is required"}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if strings.TrimSpace(event.Source) == lifeSource {
		return model.ReflexEventDispatchResult{}, &ActionExecError{Status: http.StatusBadRequest, Code: "reserved_source", Message: "life events are produced by Core"}
	}
	// Only a scoped readback can supply an authorized analysis request.
	event.VerifiedAnalysis = nil
	return e.observe(ctx, event, nil)
}

type readyRuleMatch struct {
	rule            model.ReflexRule
	businessKey     string
	matchReason     string
	updatedWait     *model.ReflexWaitState
	finishOnMatch   bool
	mutatingTargets []mutatingTargetOp
}

type mutatingTargetOp struct {
	targetID   string
	action     model.ActionName
	paramsHash string
}

func (e *Engine) dispatchReflexEventLocked(ctx context.Context, event model.ReflexEvent) (model.ReflexEventDispatchResult, *ActionExecError) {
	now := e.now().UTC()
	if strings.TrimSpace(event.EventID) == "" {
		event.EventID = fmt.Sprintf("ev-%s-%06d", e.instanceID, e.reflexRunSeq.Add(1))
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = now
	} else {
		event.Timestamp = event.Timestamp.UTC()
	}

	rules, err := e.store.EnabledEventReflexRules()
	if err != nil {
		return model.ReflexEventDispatchResult{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}

	return e.dispatchReflexRulesLocked(ctx, event, rules)
}

func (e *Engine) dispatchReflexRulesLocked(ctx context.Context, event model.ReflexEvent, rules []model.ReflexRule) (model.ReflexEventDispatchResult, *ActionExecError) {
	now := e.now().UTC()
	out := model.ReflexEventDispatchResult{
		EventID:        event.EventID,
		EventKind:      event.Kind,
		EvaluatedRules: len(rules),
		Runs:           make([]model.ReflexRuleRun, 0),
		ModelCalls:     0,
	}

	ready := make([]readyRuleMatch, 0)

	for _, rule := range rules {
		// Exit condition checks.
		if rule.ExitCondition.ExpiresAt != nil && !rule.ExitCondition.ExpiresAt.IsZero() && !now.Before(*rule.ExitCondition.ExpiresAt) {
			rule.Status = model.ReflexRuleExpired
			_ = e.store.SaveReflexRule(rule)
			continue
		}
		if rule.ExitCondition.MaxFires > 0 && rule.FireCount >= rule.ExitCondition.MaxFires {
			rule.Status = model.ReflexRuleExpired
			_ = e.store.SaveReflexRule(rule)
			continue
		}

		// Version boundary check: do not replay events predating the current rule version (V2-40, V2-77).
		if !rule.EffectiveFrom.IsZero() && event.Timestamp.Before(rule.EffectiveFrom) {
			continue
		}

		if !eventMatchesRuleTrigger(rule, event) {
			continue
		}

		// 1. Self-trigger and cross-rule loop circuit breaker (V2-41).
		if event.OriginRuleID == rule.ID {
			out.LoopDetected = true
			run := e.recordNonExecutingRun(rule, event, "loop:self:"+event.EventID, model.ReflexRuleRunBlockedLoop, "self_trigger_echo_ignored", "self-emitted echo ignored automatically")
			out.Runs = append(out.Runs, run)
			continue
		}
		maxDepth := clampCausalDepth(rule.MaxConsecutiveTriggers)
		if slices.Contains(event.CausalChain, rule.ID) || event.CausalDepth >= maxDepth {
			out.LoopDetected = true
			rule.Status = model.ReflexRulePaused
			rule.BlockedReason = "causal_loop_detected"
			rule.BlockedNextStep = "inspect cross-rule causal chain and break cycle before resuming"
			rule.AuditLog = append(rule.AuditLog, model.ReflexAuditEntry{
				Timestamp:  now,
				Actor:      "core:loop_breaker",
				Action:     "pause_loop",
				Version:    rule.Version,
				FromStatus: model.ReflexRuleEnabled,
				ToStatus:   model.ReflexRulePaused,
				Reason:     "causal_loop_detected",
				Detail:     fmt.Sprintf("chain=%v depth=%d max=%d", event.CausalChain, event.CausalDepth, maxDepth),
			})
			_ = e.store.SaveReflexRule(rule)
			run := e.recordNonExecutingRun(rule, event, "loop:cycle:"+event.EventID, model.ReflexRuleRunBlockedLoop, "causal_loop_detected", rule.BlockedNextStep)
			e.emitReflexRuleChanged(&rule, &run)
			out.Runs = append(out.Runs, run)
			continue
		}

		// 2. Remote disconnection / missing dependency check (V2-41). Never treat missing as pass!
		if event.RemoteDisconnected {
			rule.BlockedReason = "remote_disconnected"
			rule.BlockedNextStep = "restore remote connection and re-verify current state"
			_ = e.store.SaveReflexRule(rule)
			run := e.recordNonExecutingRun(rule, event, "dep:disconnect:"+event.EventID, model.ReflexRuleRunBlockedDependency, "remote_disconnected", rule.BlockedNextStep)
			out.Runs = append(out.Runs, run)
			continue
		}
		if len(event.MissingFields) > 0 {
			rule.BlockedReason = "missing_required_fields"
			rule.BlockedNextStep = fmt.Sprintf("restore missing fields %v and re-verify", event.MissingFields)
			_ = e.store.SaveReflexRule(rule)
			run := e.recordNonExecutingRun(rule, event, "dep:missing:"+event.EventID, model.ReflexRuleRunBlockedDependency, "missing_required_fields", rule.BlockedNextStep)
			out.Runs = append(out.Runs, run)
			continue
		}

		// 3. Live grant verification BEFORE mutating wait state or executing actions (V2-40, V2-78).
		grant, _, authErr := e.verifyRuleGrant(rule, rule.GrantID, now)
		if authErr != nil {
			rule.BlockedReason = authErr.Code
			rule.BlockedNextStep = "re-authorize with a valid owner grant before resuming"
			_ = e.store.SaveReflexRule(rule)
			run := e.recordNonExecutingRun(rule, event, "auth:"+authErr.Code+":"+event.EventID, model.ReflexRuleRunBlockedAuth, authErr.Code+": "+authErr.Message, rule.BlockedNextStep)
			out.Runs = append(out.Runs, run)
			continue
		}
		if evTarget := strings.TrimSpace(event.TargetID); evTarget != "" && len(grant.AllowedTargets) > 0 && !grant.AllowsTarget(evTarget) {
			continue
		}

		// 4. Structured condition evaluation (V2-11, V2-38, V2-41).
		wsCopy := cloneWaitState(rule.WaitState)
		matched, skipReason, needsModel, bKey := evaluateEventAgainstRule(rule, event, wsCopy)

		if needsModel {
			run, err := e.recordReflexQuestion(rule, event)
			if err != nil {
				return out, err
			}
			out.Runs = append(out.Runs, run)
			continue
		}

		// Persist WaitState progression even if condition is not yet fully satisfied (e.g., head_sha advanced or 1 of 2 checks passed).
		if wsCopy != nil && !waitStateEqual(rule.WaitState, wsCopy) {
			wsCopy.LastEventAt = now
			rule.WaitState = wsCopy
			if err := e.store.SaveReflexRule(rule); err != nil {
				return out, judgmentError(err)
			}
		}

		if !matched {
			out.Runs = append(out.Runs, model.ReflexRuleRun{
				RuleID:      rule.ID,
				RuleVersion: rule.Version,
				TriggerKind: rule.Trigger.Kind,
				EventID:     event.EventID,
				BusinessKey: bKey,
				Status:      model.ReflexRuleRunSkipped,
				Reason:      skipReason,
				ModelCalls:  0,
				CreatedAt:   now,
				UpdatedAt:   now,
			})
			continue
		}

		ready = append(ready, readyRuleMatch{
			rule:            rule,
			businessKey:     bKey,
			matchReason:     "condition_satisfied",
			updatedWait:     wsCopy,
			finishOnMatch:   rule.ExitCondition.FinishOnMatch,
			mutatingTargets: collectMutatingTargets(rule),
		})
	}

	// Phase 2: Contradictory writes conflict detection across matched rules (V2-41).
	conflictedIdx := detectConflictingRuleWrites(ready)
	if len(conflictedIdx) > 0 {
		out.ConflictDetected = true
	}

	var followUpEvents []model.ReflexEvent

	// Phase 3: Execute non-conflicting matched rules idempotently (and pause conflicting ones).
	for i, m := range ready {
		if targetConflict, isConflicted := conflictedIdx[i]; isConflicted {
			rule := m.rule
			nextStep := fmt.Sprintf("resolve conflicting reflex rules targeting %q before resuming", targetConflict)
			rule.Status = model.ReflexRulePaused
			rule.BlockedReason = "conflicting_writes_on_same_target"
			rule.BlockedNextStep = nextStep
			rule.AuditLog = append(rule.AuditLog, model.ReflexAuditEntry{
				Timestamp:  now,
				Actor:      "core:conflict_guard",
				Action:     "pause_conflict",
				Version:    rule.Version,
				FromStatus: model.ReflexRuleEnabled,
				ToStatus:   model.ReflexRulePaused,
				Reason:     "conflicting_writes_on_same_target",
				Detail:     "target=" + targetConflict,
			})
			_ = e.store.SaveReflexRule(rule)
			run := e.recordNonExecutingRun(rule, event, "conflict:"+targetConflict+":"+event.EventID, model.ReflexRuleRunBlockedConflict, "conflicting_writes_on_same_target", nextStep)
			e.emitReflexRuleChanged(&rule, &run)
			out.Runs = append(out.Runs, run)
			continue
		}

		runLedgerKey := storage.ReflexRuleEventRunID(m.rule.ID, m.businessKey)
		claimed, created, cErr := e.store.ClaimEventReflexRunIdempotent(m.rule.ID, m.rule.Version, model.ReflexRuleRun{
			ID:          runLedgerKey,
			RuleID:      m.rule.ID,
			RuleVersion: m.rule.Version,
			TriggerKind: m.rule.Trigger.Kind,
			EventID:     event.EventID,
			BusinessKey: m.businessKey,
			Status:      model.ReflexRuleRunRecorded,
			Reason:      m.matchReason,
			ModelCalls:  0,
			CausalChain: slices.Clone(event.CausalChain),
			CausalDepth: event.CausalDepth,
		})
		if cErr != nil {
			continue
		}
		if !created {
			// Duplicate business trigger (e.g., duplicate webhook/PR callback or duplicate task_failed)!
			out.Runs = append(out.Runs, model.ReflexRuleRun{
				ID:          claimed.ID,
				RunID:       claimed.RunID,
				RuleID:      m.rule.ID,
				RuleVersion: m.rule.Version,
				TriggerKind: m.rule.Trigger.Kind,
				EventID:     event.EventID,
				BusinessKey: m.businessKey,
				Status:      model.ReflexRuleRunSkipped,
				Reason:      "duplicate_business_trigger",
				ModelCalls:  0,
				CreatedAt:   now,
				UpdatedAt:   now,
			})
			continue
		}

		finalRun, emitted := e.finalizeReflexRuleRunLocked(ctx, m.rule, claimed, &event, now)
		out.Runs = append(out.Runs, finalRun)
		if emitted != nil {
			followUpEvents = append(followUpEvents, *emitted)
		}
	}

	// Dispatch any rule-emitted follow-up events so self-trigger & cross-rule loops are caught!
	for _, nextEv := range followUpEvents {
		subRes, subErr := e.dispatchReflexEventLocked(ctx, nextEv)
		if subErr == nil {
			out.Runs = append(out.Runs, subRes.Runs...)
			if subRes.LoopDetected {
				out.LoopDetected = true
			}
			if subRes.ConflictDetected {
				out.ConflictDetected = true
			}
		}
	}

	return out, nil
}

func (e *Engine) recordNonExecutingRun(
	rule model.ReflexRule,
	event model.ReflexEvent,
	businessKey string,
	status model.ReflexRuleRunStatus,
	reason string,
	nextStep string,
) model.ReflexRuleRun {
	runKey := storage.ReflexRuleEventRunID(rule.ID, businessKey)
	rec, _, err := e.store.RecordNonExecutingReflexRun(rule.ID, rule.Version, model.ReflexRuleRun{
		ID:          runKey,
		RuleID:      rule.ID,
		RuleVersion: rule.Version,
		TriggerKind: rule.Trigger.Kind,
		EventID:     event.EventID,
		BusinessKey: businessKey,
		Status:      status,
		Reason:      reason,
		NextStep:    nextStep,
		ModelCalls:  0,
		CausalChain: slices.Clone(event.CausalChain),
		CausalDepth: event.CausalDepth,
	})
	if err == nil {
		return rec
	}
	now := e.now().UTC()
	return model.ReflexRuleRun{
		ID:          runKey,
		RuleID:      rule.ID,
		RuleVersion: rule.Version,
		TriggerKind: rule.Trigger.Kind,
		EventID:     event.EventID,
		BusinessKey: businessKey,
		Status:      status,
		Reason:      reason,
		NextStep:    nextStep,
		ModelCalls:  0,
		CausalChain: slices.Clone(event.CausalChain),
		CausalDepth: event.CausalDepth,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
}

func canonicalJSONParams(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return ""
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return trimmed
	}
	encoded, err := json.Marshal(parsed)
	if err != nil {
		return trimmed
	}
	return string(encoded)
}

func normalizeNonEmptyStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		t := strings.TrimSpace(item)
		if t == "" || slices.Contains(out, t) {
			continue
		}
		out = append(out, t)
	}
	return out
}

func intersectGrantAndRuleTargets(grantTargets, ruleTargets []string) ([]string, bool) {
	gNorm := normalizeNonEmptyStrings(grantTargets)
	rNorm := normalizeNonEmptyStrings(ruleTargets)
	if len(gNorm) == 0 {
		return rNorm, true
	}
	if len(rNorm) == 0 {
		return gNorm, true
	}
	out := make([]string, 0, len(rNorm))
	for _, t := range rNorm {
		if slices.Contains(gNorm, t) {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func isReflexStepAuthErrorCode(code string) bool {
	switch strings.TrimSpace(code) {
	case "target_out_of_scope",
		"workspace_out_of_scope",
		"action_out_of_scope",
		"task_out_of_scope",
		"forbidden_action",
		"nested_reflex_forbidden",
		"credential_revoked",
		"credential_unknown",
		"owner_capability_required",
		"config_write_forbidden",
		"task_self_accept_forbidden",
		"identity_spoof_rejected":
		return true
	default:
		return false
	}
}

func collectMutatingTargets(rule model.ReflexRule) []mutatingTargetOp {
	var out []mutatingTargetOp
	for _, st := range rule.Plan.Steps {
		kind := st.ResolvedKind()
		if kind != model.ReflexStepKindAction && kind != model.ReflexStepKindForEach {
			continue
		}
		op, err := st.ResolvedOp()
		if err != nil {
			continue
		}
		spec, ok := model.LookupActionSpec(op)
		if !ok || !spec.Mutating {
			continue
		}
		tgt := strings.TrimSpace(st.TargetID)
		if tgt == "" {
			tgt = string(spec.Object) + ":global"
		}
		out = append(out, mutatingTargetOp{
			targetID:   tgt,
			action:     op,
			paramsHash: canonicalJSONParams(st.Params),
		})
	}
	return out
}

func detectConflictingRuleWrites(matches []readyRuleMatch) map[int]string {
	type claim struct {
		idx int
		op  mutatingTargetOp
	}
	byTarget := make(map[string][]claim)
	for i, m := range matches {
		for _, op := range m.mutatingTargets {
			byTarget[op.targetID] = append(byTarget[op.targetID], claim{idx: i, op: op})
		}
	}
	conflicted := make(map[int]string)
	for target, claims := range byTarget {
		if len(claims) < 2 {
			continue
		}
		// Check whether claims differ in action or payload (contradictory writes).
		first := claims[0].op
		hasDiff := false
		for _, c := range claims[1:] {
			if c.op.action != first.action || c.op.paramsHash != first.paramsHash {
				hasDiff = true
				break
			}
		}
		if hasDiff {
			for _, c := range claims {
				conflicted[c.idx] = target
			}
		}
	}
	return conflicted
}

// --- Deterministic Execution & Notification Delivery (ZERO Model Calls!) ---

func (e *Engine) finalizeReflexRuleRunLocked(
	ctx context.Context,
	rule model.ReflexRule,
	run model.ReflexRuleRun,
	event *model.ReflexEvent,
	now time.Time,
) (model.ReflexRuleRun, *model.ReflexEvent) {
	return e.finalizeReflexRuleRun(ctx, rule, run, event, now, true)
}

func (e *Engine) finalizeScheduledReflexRuleRun(
	ctx context.Context,
	rule model.ReflexRule,
	run model.ReflexRuleRun,
	now time.Time,
) (model.ReflexRuleRun, *model.ReflexEvent) {
	return e.finalizeReflexRuleRun(ctx, rule, run, nil, now, false)
}

func isReflexRuleNonCommitStatus(status model.ReflexRuleStatus) bool {
	return status == model.ReflexRulePaused ||
		status == model.ReflexRuleRevoked ||
		status == model.ReflexRuleDraft ||
		status == model.ReflexRuleSuperseded
}

func (e *Engine) finalizeReflexRuleRun(
	ctx context.Context,
	rule model.ReflexRule,
	run model.ReflexRuleRun,
	event *model.ReflexEvent,
	now time.Time,
	schedLockHeld bool,
) (model.ReflexRuleRun, *model.ReflexEvent) {
	// 1. Re-load latest live rule state to guard against concurrent pause/revoke/version change/max_fires.
	latestRule, found, rErr := e.store.GetReflexRule(rule.ID)
	if rErr != nil || !found || isReflexRuleNonCommitStatus(latestRule.Status) {
		run.Status = model.ReflexRuleRunCancelled
		run.Reason = "rule_paused_or_revoked"
		if updated, uErr := e.store.UpdateReflexRuleRun(run); uErr == nil {
			run = updated
		}
		return run, nil
	}
	if latestRule.ExitCondition.MaxFires > 0 && latestRule.FireCount >= latestRule.ExitCondition.MaxFires {
		run.Status = model.ReflexRuleRunCancelled
		run.Reason = "max_fires_reached"
		if updated, uErr := e.store.UpdateReflexRuleRun(run); uErr == nil {
			run = updated
		} else if errors.Is(uErr, storage.ErrReflexRuleRunCancelled) {
			return updated, nil
		}
		shouldSave := true
		if !schedLockHeld {
			e.reflexRuleSchedMu.Lock()
			if cur, ok, err := e.store.GetReflexRule(rule.ID); err == nil && ok {
				latestRule = cur
			} else {
				shouldSave = false
			}
		}
		if shouldSave && !isReflexRuleNonCommitStatus(latestRule.Status) && latestRule.Status != model.ReflexRuleExpired {
			latestRule.Status = model.ReflexRuleExpired
			latestRule.NextFireAt = time.Time{}
			_ = e.store.SaveReflexRule(latestRule)
		}
		if !schedLockHeld {
			e.reflexRuleSchedMu.Unlock()
		}
		return run, nil
	}
	rule = latestRule

	// 2. Re-verify live durable owner grant on EVERY firing (V2-40, V2-77, V2-78).
	grant, effectiveActions, authErr := e.verifyRuleGrant(rule, rule.GrantID, now)
	if authErr != nil {
		run.Status = model.ReflexRuleRunBlockedAuth
		run.Reason = authErr.Code + ": " + authErr.Message
		run.NextStep = "restore or attach a valid owner grant to resume execution"
		if updated, uErr := e.store.UpdateReflexRuleRun(run); uErr == nil {
			run = updated
		} else if errors.Is(uErr, storage.ErrReflexRuleRunCancelled) {
			return updated, nil
		}
		shouldSave := true
		if !schedLockHeld {
			e.reflexRuleSchedMu.Lock()
			if cur, ok, err := e.store.GetReflexRule(rule.ID); err == nil && ok {
				rule = cur
			} else {
				shouldSave = false
			}
		}
		saveAllowed := shouldSave && !isReflexRuleNonCommitStatus(rule.Status)
		if saveAllowed {
			rule.BlockedReason = authErr.Code
			rule.BlockedNextStep = run.NextStep
			_ = e.store.SaveReflexRule(rule)
		}
		if !schedLockHeld {
			e.reflexRuleSchedMu.Unlock()
		}
		if saveAllowed {
			e.emitReflexRuleChanged(&rule, &run)
		}
		return run, nil
	}

	// 3. Execute rule.Plan deterministically via P2-11's ExecuteTemporaryReflex using
	// a freshly minted scoped CallerReflexRule capability derived from the live grant.
	// Sealing the originating segment NEVER invalidates this durable owner grant (V2-77).
	if len(rule.Plan.Steps) > 0 {
		effectiveWorkspace := strings.TrimSpace(rule.Scope.Workspace)
		if effectiveWorkspace == "" {
			if gws := strings.TrimSpace(grant.Workspace); gws != "" {
				effectiveWorkspace = gws
			} else if len(grant.AllowedWorkspaces) == 1 {
				effectiveWorkspace = strings.TrimSpace(grant.AllowedWorkspaces[0])
			}
		}
		effectiveTargets, targetsOK := intersectGrantAndRuleTargets(grant.AllowedTargets, rule.Scope.TargetObjects)
		if !targetsOK {
			run.Status = model.ReflexRuleRunBlockedAuth
			run.Reason = "target_scope_disjoint: grant allowed_targets and rule target_objects have no common target"
			updated, _ := e.store.UpdateReflexRuleRun(run)
			return updated, nil
		}
		scopedGrant, issueErr := e.auth.IssueReflexGrant(rule.ID, effectiveWorkspace, effectiveActions, effectiveTargets)
		if issueErr != nil {
			run.Status = model.ReflexRuleRunFailed
			run.Reason = fmt.Sprintf("issue reflex capability: %v", issueErr)
			updated, _ := e.store.UpdateReflexRuleRun(run)
			return updated, nil
		}
		defer e.auth.RevokeScopedToken(scopedGrant.Token)

		planCopy := sanitizePlanForPersistence(rule.Plan, rule.Scope.Workspace)
		planCopy = resolvePlanRelativeWindow(planCopy, rule.Scope.RelativeWindow, now)
		planCopy.RequestID = "rrun:" + run.ID
		planCopy.DryRun = false

		// Bind event data into plan if needed? Event payloads are strictly data, never actions.
		// Carry the cause through task mutations so completion events cannot
		// recursively run the originating rule, including after a restart.
		if ctx == nil {
			ctx = context.Background()
		}
		runCtx := context.WithValue(ctx, lifeOriginKey{}, run)
		res, execErr := e.ExecuteTemporaryReflex(runCtx, scopedGrant.Identity, planCopy)
		if execErr != nil {
			if execErr.Status == http.StatusForbidden {
				run.Status = model.ReflexRuleRunBlockedAuth
			} else {
				run.Status = model.ReflexRuleRunFailed
			}
			run.Reason = execErr.Code + ": " + execErr.Message
			updated, _ := e.store.UpdateReflexRuleRun(run)
			return updated, nil
		}

		run.StepResults = res.Steps
		for _, st := range res.Steps {
			if st.WriteIntentKey != "" {
				run.WriteIntentKeys = append(run.WriteIntentKeys, st.WriteIntentKey)
			}
			if st.Data != nil {
				run.Summary = st.Data
			}
		}

		if res.Status == model.ReflexRunPendingVerification {
			run.Status = model.ReflexRuleRunUnverified
			run.Reason = "write_pending_verification"
			updated, _ := e.store.UpdateReflexRuleRun(run)
			return updated, nil
		}
		hasFailedStep := false
		hasAuthError := false
		firstFailureReason := ""
		for _, st := range res.Steps {
			if st.Status == model.ReflexStepFailed || st.ErrorCode != "" {
				hasFailedStep = true
				if isReflexStepAuthErrorCode(st.ErrorCode) {
					hasAuthError = true
				}
				if firstFailureReason == "" && st.ErrorCode != "" {
					firstFailureReason = st.ErrorCode + ": " + st.Error
				}
			}
		}
		if res.Status == model.ReflexRunFailed || res.Status == model.ReflexRunCancelled || res.Status == model.ReflexRunPartial || hasFailedStep {
			if hasAuthError {
				run.Status = model.ReflexRuleRunBlockedAuth
			} else {
				run.Status = model.ReflexRuleRunFailed
			}
			if firstFailureReason != "" {
				run.Reason = firstFailureReason
			} else {
				run.Reason = "plan_execution_" + string(res.Status)
			}
			updated, _ := e.store.UpdateReflexRuleRun(run)
			return updated, nil
		}
	}

	// Attach relative time window / event summary metadata when no step produced one.
	if run.Summary == nil && event != nil && len(event.Data) > 0 {
		run.Summary = event.Data
	}

	// 4. Deterministic notification delivery (idempotent history write + EventReflexNotification, ZERO model calls).
	// When running off the scheduler lock, avoid appending notification history if the rule
	// was already paused/revoked or the run was cancelled during plan execution.
	if !schedLockHeld {
		if curRun, runFound, gErr := e.store.GetReflexRuleRun(run.ID); gErr == nil && runFound && curRun.Status == model.ReflexRuleRunCancelled {
			return curRun, nil
		}
		if curRule, ok, rErr := e.store.GetReflexRule(rule.ID); rErr != nil || !ok || isReflexRuleNonCommitStatus(curRule.Status) {
			run.Status = model.ReflexRuleRunCancelled
			run.Reason = "rule_paused_or_revoked"
			if updated, uErr := e.store.UpdateReflexRuleRun(run); uErr == nil {
				run = updated
			} else if errors.Is(uErr, storage.ErrReflexRuleRunCancelled) {
				return updated, nil
			}
			return run, nil
		}
	}
	var emittedFollowUp *model.ReflexEvent
	if rule.Notification != nil {
		if !grant.AllowNotify {
			run.Status = model.ReflexRuleRunBlockedAuth
			run.Reason = "notify_not_permitted"
			updated, _ := e.store.UpdateReflexRuleRun(run)
			return updated, nil
		}
		notifText := formatReflexNotificationText(rule, run, event)
		historyMsgID := strings.TrimSpace(run.HistoryMsgID)
		var newlyAppended *model.HistoryMessage
		if e.history != nil && historyMsgID == "" {
			if existing, exists, findErr := e.history.FindByTriggerID(run.ID); findErr == nil && exists {
				historyMsgID = existing.ID
			} else if findErr == nil {
				seg, _ := e.store.GetSegmentState()
				msg, aErr := e.history.AppendMessage(model.HistoryMessage{
					Speaker:   model.SpeakerSystem,
					Kind:      model.MessageKindReflex,
					Text:      notifText,
					SegmentID: seg.SegmentID,
					TriggerID: run.ID,
				})
				if aErr == nil {
					historyMsgID = msg.ID
					newlyAppended = &msg
				}
			}
		}
		if newlyAppended != nil {
			e.broadcast(model.Event{
				Kind:      model.EventMessageAdded,
				Timestamp: now.UTC(),
				Message:   newlyAppended,
			})
		}
		run.HistoryMsgID = historyMsgID
		run.NotificationSent = true
		run.Delivery = model.ReminderDeliveryPendingView

		if strings.TrimSpace(rule.Notification.EmitEventType) != "" {
			nextChain := append(slices.Clone(run.CausalChain), rule.ID)
			emittedFollowUp = &model.ReflexEvent{
				Kind:         strings.TrimSpace(rule.Notification.EmitEventType),
				Source:       "reflex:" + rule.ID,
				Workspace:    rule.Scope.Workspace,
				Timestamp:    now.UTC(),
				Data:         rule.Notification.EmitEventData,
				OriginRuleID: rule.ID,
				OriginRunID:  run.RunID,
				CausalChain:  nextChain,
				CausalDepth:  run.CausalDepth + 1,
			}
		}
	}

	// Atomically finalize run status and update rule fire count, wait state completion,
	// and exit conditions under reflexRuleSchedMu so FireCount never exceeds MaxFires
	// and concurrent pause/revoke/status changes are never clobbered.
	if !schedLockHeld {
		e.reflexRuleSchedMu.Lock()
		cur, ok, err := e.store.GetReflexRule(rule.ID)
		if err != nil || !ok {
			e.reflexRuleSchedMu.Unlock()
			if curRun, runFound, gErr := e.store.GetReflexRuleRun(run.ID); gErr == nil && runFound && curRun.Status == model.ReflexRuleRunCancelled {
				return curRun, nil
			}
			run.Status = model.ReflexRuleRunCancelled
			run.Reason = "rule_paused_or_revoked"
			if updated, uErr := e.store.UpdateReflexRuleRun(run); uErr == nil {
				run = updated
			} else if errors.Is(uErr, storage.ErrReflexRuleRunCancelled) {
				return updated, nil
			}
			return run, nil
		}
		rule = cur
	}
	if isReflexRuleNonCommitStatus(rule.Status) {
		if !schedLockHeld {
			e.reflexRuleSchedMu.Unlock()
		}
		if curRun, runFound, gErr := e.store.GetReflexRuleRun(run.ID); gErr == nil && runFound && curRun.Status == model.ReflexRuleRunCancelled {
			return curRun, nil
		}
		run.Status = model.ReflexRuleRunCancelled
		run.Reason = "rule_paused_or_revoked"
		if updated, uErr := e.store.UpdateReflexRuleRun(run); uErr == nil {
			run = updated
		} else if errors.Is(uErr, storage.ErrReflexRuleRunCancelled) {
			return updated, nil
		}
		return run, nil
	}
	if rule.ExitCondition.MaxFires > 0 && rule.FireCount >= rule.ExitCondition.MaxFires {
		if curRun, runFound, gErr := e.store.GetReflexRuleRun(run.ID); gErr == nil && runFound && curRun.Status == model.ReflexRuleRunCancelled {
			if !schedLockHeld {
				e.reflexRuleSchedMu.Unlock()
			}
			return curRun, nil
		}
		run.Status = model.ReflexRuleRunCancelled
		run.Reason = "max_fires_reached"
		if updated, uErr := e.store.UpdateReflexRuleRun(run); uErr == nil {
			run = updated
		} else if errors.Is(uErr, storage.ErrReflexRuleRunCancelled) {
			if !schedLockHeld {
				e.reflexRuleSchedMu.Unlock()
			}
			return updated, nil
		}
		if rule.Status != model.ReflexRuleExpired {
			rule.Status = model.ReflexRuleExpired
			rule.NextFireAt = time.Time{}
			_ = e.store.SaveReflexRule(rule)
		}
		if !schedLockHeld {
			e.reflexRuleSchedMu.Unlock()
		}
		return run, nil
	}

	run.Status = model.ReflexRuleRunSucceeded
	run.ModelCalls = 0
	if updated, uErr := e.store.UpdateReflexRuleRun(run); uErr == nil {
		run = updated
	} else if errors.Is(uErr, storage.ErrReflexRuleRunCancelled) {
		if !schedLockHeld {
			e.reflexRuleSchedMu.Unlock()
		}
		return updated, nil
	}

	rule.FireCount++
	rule.LastFiredAt = now.UTC()
	if rule.Condition != nil && rule.Condition.Kind == model.ReflexConditionPRReady && rule.WaitState != nil {
		rule.WaitState.MatchedHeadSHA = rule.WaitState.CurrentHeadSHA
		if rule.ExitCondition.FinishOnMatch {
			rule.WaitState.Completed = true
			rule.Status = model.ReflexRuleExpired
			rule.NextFireAt = time.Time{}
		}
	}
	if rule.ExitCondition.MaxFires > 0 && rule.FireCount >= rule.ExitCondition.MaxFires {
		rule.Status = model.ReflexRuleExpired
		rule.NextFireAt = time.Time{}
	}
	_ = e.store.SaveReflexRule(rule)
	if !schedLockHeld {
		e.reflexRuleSchedMu.Unlock()
	}

	if run.NotificationSent {
		ruleCopy := rule
		runCopy := run
		if reachable := e.broadcastDeliverCount(model.Event{
			Kind:       model.EventReflexNotification,
			Timestamp:  now.UTC(),
			ReflexRule: &ruleCopy,
			ReflexRun:  &runCopy,
		}); reachable > 0 {
			run.ReachableClients = reachable
			run.Delivery = model.ReminderDeliveryDelivered
			if updated, uErr := e.store.UpdateReflexRuleRun(run); uErr == nil {
				run = updated
			}
		}
	}

	e.emitReflexRuleChanged(&rule, &run)
	return run, emittedFollowUp
}

func formatReflexNotificationText(rule model.ReflexRule, run model.ReflexRuleRun, event *model.ReflexEvent) string {
	title := rule.Name
	if rule.Notification != nil && strings.TrimSpace(rule.Notification.Title) != "" {
		title = strings.TrimSpace(rule.Notification.Title)
	}
	recip := firstNonEmpty(rule.Scope.Recipient, "master")
	if rule.Notification != nil && strings.TrimSpace(rule.Notification.Recipient) != "" {
		recip = strings.TrimSpace(rule.Notification.Recipient)
	}
	var detail string
	if run.Summary != nil {
		if raw, err := json.Marshal(run.Summary); err == nil {
			detail = string(raw)
		}
	} else if event != nil {
		detail = fmt.Sprintf("event=%s target=%s", event.Kind, event.TargetID)
	}
	if rule.Notification != nil && strings.TrimSpace(rule.Notification.Template) != "" {
		msg := strings.ReplaceAll(rule.Notification.Template, "{{summary}}", detail)
		msg = strings.ReplaceAll(msg, "{{rule}}", rule.Name)
		msg = strings.ReplaceAll(msg, "{{recipient}}", recip)
		return fmt.Sprintf("[reflex:%s v%d -> %s] %s", rule.ID, rule.Version, recip, msg)
	}
	if detail != "" {
		return fmt.Sprintf("[reflex:%s v%d -> %s] %s: %s", rule.ID, rule.Version, recip, title, detail)
	}
	return fmt.Sprintf("[reflex:%s v%d -> %s] %s", rule.ID, rule.Version, recip, title)
}

// --- Pure-Data Trigger & Structured Condition Evaluators (V2-11, V2-38, V2-41) ---

func targetObjectsAllow(allowed []string, target string) bool {
	if len(allowed) == 0 {
		return true
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return true
	}
	for _, item := range allowed {
		if strings.TrimSpace(item) == target {
			return true
		}
	}
	return false
}

func eventMatchesRuleTrigger(rule model.ReflexRule, ev model.ReflexEvent) bool {
	if ev.Source == lifeSource && (rule.Trigger.Kind != model.ReflexTriggerEvent || strings.TrimSpace(rule.Trigger.Source) != lifeSource) {
		return false
	}
	wantType := strings.TrimSpace(rule.Trigger.EventType)
	if wantType != "" && wantType != "*" {
		if strings.HasSuffix(wantType, ".*") {
			prefix := strings.TrimSuffix(wantType, "*")
			if !strings.HasPrefix(ev.Kind, prefix) {
				return false
			}
		} else if ev.Kind != wantType {
			return false
		}
	}
	if wantSrc := strings.TrimSpace(rule.Trigger.Source); wantSrc != "" && strings.TrimSpace(ev.Source) != wantSrc {
		return false
	}
	if ruleWS := strings.TrimSpace(rule.Scope.Workspace); ruleWS != "" && strings.TrimSpace(ev.Workspace) != ruleWS {
		return false
	}
	if evTarget := strings.TrimSpace(ev.TargetID); evTarget != "" && len(rule.Scope.TargetObjects) > 0 && !targetObjectsAllow(rule.Scope.TargetObjects, evTarget) {
		return false
	}
	for _, f := range rule.Trigger.Filters {
		if !matchReflexFilterMap(ev.Data, f) {
			return false
		}
	}
	return true
}

func evaluateEventAgainstRuleDry(rule model.ReflexRule, ev model.ReflexEvent, ws *model.ReflexWaitState, grantTargets []string) (matched bool, skipReason string, needsModel bool, bKey string) {
	if !eventMatchesRuleTrigger(rule, ev) {
		return false, "trigger_not_matched", false, ""
	}
	if evTarget := strings.TrimSpace(ev.TargetID); evTarget != "" && len(grantTargets) > 0 && !targetObjectsAllow(grantTargets, evTarget) {
		return false, "target_out_of_scope", false, ""
	}
	if ev.RemoteDisconnected {
		return false, "remote_disconnected", false, ""
	}
	if len(ev.MissingFields) > 0 {
		return false, "missing_required_fields", false, ""
	}
	return evaluateEventAgainstRule(rule, ev, ws)
}

func evaluateEventAgainstRule(rule model.ReflexRule, ev model.ReflexEvent, ws *model.ReflexWaitState) (matched bool, skipReason string, needsModel bool, bKey string) {
	if rule.Condition == nil || rule.Condition.Kind == model.ReflexConditionAlways {
		return true, "", false, buildEventBusinessKey(rule, ev)
	}

	switch rule.Condition.Kind {
	case model.ReflexConditionFieldMatch:
		if ev.Ambiguous {
			return false, "ambiguous_event", rule.Condition.EscalateAmbiguous, ""
		}
		for _, f := range rule.Condition.Filters {
			if !matchReflexFilterMap(ev.Data, f) {
				return false, fmt.Sprintf("condition_filter_failed:%s", f.Field), false, ""
			}
		}
		return true, "", false, buildEventBusinessKey(rule, ev)

	case model.ReflexConditionPRReady:
		return evaluatePRReadyCondition(rule.Condition, ev, ws)

	default:
		return false, "unsupported_condition", false, ""
	}
}

func evaluatePRReadyCondition(cond *model.ReflexConditionSpec, ev model.ReflexEvent, ws *model.ReflexWaitState) (matched bool, skipReason string, needsModel bool, bKey string) {
	if ws == nil {
		ws = &model.ReflexWaitState{
			Repo:           strings.TrimSpace(cond.Repo),
			PRNumber:       cond.PRNumber,
			CurrentHeadSHA: strings.TrimSpace(cond.CurrentHeadSHA),
			Approvals:      make(map[string]string),
			Checks:         make(map[string]string),
		}
	}
	if ws.Approvals == nil {
		ws.Approvals = make(map[string]string)
	}
	if ws.Checks == nil {
		ws.Checks = make(map[string]string)
	}

	wantRepo := strings.TrimSpace(cond.Repo)
	wantPR := cond.PRNumber
	if wantRepo == "" || wantPR <= 0 {
		return false, "unrelated_target", false, ""
	}
	wantTarget := fmt.Sprintf("pr:%s#%d", wantRepo, wantPR)
	targetID := strings.TrimSpace(ev.TargetID)
	if targetID != "" && targetID != wantTarget {
		return false, "unrelated_target", false, ""
	}
	targetRepo, targetPR, hasParsedTarget := parsePRTargetID(targetID)

	evRepo := ""
	if ev.Data != nil {
		if rawRepo, exists := ev.Data["repo"]; exists {
			if s, ok := rawRepo.(string); ok {
				evRepo = strings.TrimSpace(s)
			}
			if evRepo == "" {
				return false, "unrelated_target", false, ""
			}
		} else if hasParsedTarget {
			evRepo = targetRepo
		}
	} else if hasParsedTarget {
		evRepo = targetRepo
	}

	evPR := 0
	if ev.Data != nil {
		if _, exists := ev.Data["pr_number"]; exists {
			n, ok := parsePositiveIntField(ev.Data, "pr_number")
			if !ok {
				return false, "unrelated_target", false, ""
			}
			evPR = n
		} else if hasParsedTarget {
			evPR = targetPR
		}
	} else if hasParsedTarget {
		evPR = targetPR
	}

	if evRepo == "" || evRepo != wantRepo || evPR <= 0 || evPR != wantPR {
		return false, "unrelated_target", false, ""
	}

	evSHA := strings.TrimSpace(stringField(ev.Data, "head_sha"))
	if evSHA == "" {
		evSHA = strings.TrimSpace(stringField(ev.Data, "commit_sha"))
	}

	// A comment is reference material even if its body or an adjacent field says "approved".
	if ev.Ambiguous || ev.Kind == "pr.comment" {
		if evSHA == "" {
			return false, "missing_head_sha", false, ""
		}
		if ws.CurrentHeadSHA != "" && evSHA != ws.CurrentHeadSHA {
			return false, "stale_commit_sha", false, ""
		}
		reviewer := strings.TrimSpace(stringField(ev.Data, "reviewer"))
		if reviewer != "" && len(cond.RequiredReviewers) > 0 && !slices.Contains(cond.RequiredReviewers, reviewer) {
			return false, "unrelated_reviewer", false, ""
		}
		if reviewer != "" && ws.Approvals[reviewer] == "approved" {
			return false, "already_approved", false, ""
		}
		return false, "ambiguous_comment_unstructured", cond.EscalateAmbiguous, ""
	}

	// Commit synchronization / new push invalidates previous commit's approvals & checks (V2-11, V2-38).
	if ev.Kind == "pr.updated" || ev.Kind == "pr.synchronize" {
		if evSHA == "" {
			return false, "missing_head_sha", false, ""
		}
		seq := int64(intField(ev.Data, "commit_seq"))
		if seq > 0 && ws.CommitSeq > 0 && seq < ws.CommitSeq {
			return false, "stale_commit_sequence", false, ""
		}
		if evSHA != ws.CurrentHeadSHA {
			ws.CurrentHeadSHA = evSHA
			if seq > 0 {
				ws.CommitSeq = seq
			}
			ws.Approvals = make(map[string]string)
			ws.Checks = make(map[string]string)
		}
		return false, "head_sha_advanced", false, ""
	}

	// Require explicit commit SHA on review/check events so missing head_sha never slips past as current.
	if evSHA == "" {
		return false, "missing_head_sha", false, ""
	}
	// Reject stale commit evidence (never treat old commit approval as valid for current head_sha!).
	if ws.CurrentHeadSHA != "" && evSHA != ws.CurrentHeadSHA {
		return false, "stale_commit_sha", false, ""
	}
	if ws.CurrentHeadSHA == "" {
		ws.CurrentHeadSHA = evSHA
	}

	// Record structured review state or check status for CurrentHeadSHA.
	if reviewer := strings.TrimSpace(stringField(ev.Data, "reviewer")); reviewer != "" {
		state := strings.ToLower(strings.TrimSpace(stringField(ev.Data, "review_state")))
		if state == "" {
			state = strings.ToLower(strings.TrimSpace(stringField(ev.Data, "state")))
		}
		if state != "" {
			ws.Approvals[reviewer] = state
		}
	}
	if checkName := strings.TrimSpace(stringField(ev.Data, "check_name")); checkName != "" {
		status := strings.ToLower(strings.TrimSpace(stringField(ev.Data, "check_status")))
		if status == "" {
			status = strings.ToLower(strings.TrimSpace(stringField(ev.Data, "status")))
		}
		if status != "" {
			ws.Checks[checkName] = status
		}
	}
	// Support combined snapshot payloads carrying maps of approvals/checks for CurrentHeadSHA.
	if rawApprovals, ok := ev.Data["approvals"].(map[string]any); ok {
		for rev, st := range rawApprovals {
			ws.Approvals[strings.TrimSpace(rev)] = strings.ToLower(strings.TrimSpace(fmt.Sprintf("%v", st)))
		}
	}
	if rawChecks, ok := ev.Data["checks"].(map[string]any); ok {
		for chk, st := range rawChecks {
			ws.Checks[strings.TrimSpace(chk)] = strings.ToLower(strings.TrimSpace(fmt.Sprintf("%v", st)))
		}
	}

	// Verify all required reviewers approved CurrentHeadSHA.
	for _, reqRev := range cond.RequiredReviewers {
		if ws.Approvals[strings.TrimSpace(reqRev)] != "approved" {
			return false, "pending_required_reviewers", false, ""
		}
	}
	// Verify all required checks passed for CurrentHeadSHA (missing check is NEVER treated as pass!).
	for _, reqChk := range cond.RequiredChecks {
		st := ws.Checks[strings.TrimSpace(reqChk)]
		if st != "passed" && st != "success" {
			return false, "missing_required_checks", false, ""
		}
	}

	bKey = fmt.Sprintf("pr_ready:%s#%d@%s", strings.TrimSpace(cond.Repo), cond.PRNumber, ws.CurrentHeadSHA)
	return true, "", false, bKey
}

func buildEventBusinessKey(rule model.ReflexRule, ev model.ReflexEvent) string {
	if len(rule.Trigger.DedupFields) > 0 {
		parts := make([]string, 0, len(rule.Trigger.DedupFields))
		for _, f := range rule.Trigger.DedupFields {
			f = strings.TrimSpace(f)
			if f == "" {
				continue
			}
			val := stringField(ev.Data, f)
			if val == "" && f == "target_id" {
				val = ev.TargetID
			}
			parts = append(parts, f+"="+val)
		}
		if len(parts) > 0 {
			return ev.Kind + ":" + strings.Join(parts, "|")
		}
	}
	if tid := strings.TrimSpace(ev.TargetID); tid != "" {
		return ev.Kind + ":" + tid + ":" + ev.EventID
	}
	return ev.Kind + ":" + ev.EventID
}

func matchReflexFilterMap(data map[string]any, f model.ReflexFilter) bool {
	if data == nil {
		return strings.ToLower(strings.TrimSpace(f.Op)) == "missing"
	}
	rawVal, exists := data[f.Field]
	strVal := ""
	if exists && rawVal != nil {
		strVal = strings.TrimSpace(fmt.Sprintf("%v", rawVal))
	}
	op := strings.ToLower(strings.TrimSpace(f.Op))
	switch op {
	case "exists":
		return exists && strVal != ""
	case "missing":
		return !exists || strVal == ""
	case "eq":
		return exists && strVal == f.Value
	case "neq":
		return !exists || strVal != f.Value
	case "in":
		return exists && slices.Contains(f.Values, strVal)
	case "contains":
		return exists && strings.Contains(strVal, f.Value)
	case "gte":
		return exists && compareOrdered(strVal, f.Value) >= 0
	case "lte":
		return exists && compareOrdered(strVal, f.Value) <= 0
	default:
		return false
	}
}

// --- Query Helpers ---

func (e *Engine) ListReflexRuleRuns(caller model.CallerIdentity, ruleID string) ([]model.ReflexRuleRun, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return nil, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.authorizeReflexAction(caller, model.ActionReflexRuns, "", ruleID); authErr != nil {
		return nil, authErr
	}
	if rid := strings.TrimSpace(ruleID); rid != "" {
		if rule, found, err := e.store.GetReflexRule(rid); err == nil && found && !callerAllowsReflexWorkspace(caller, rule.Scope.Workspace) {
			return nil, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "workspace_out_of_scope",
				Message: fmt.Sprintf("reflex rule %q workspace %q is outside caller scope", rule.ID, rule.Scope.Workspace),
			}
		}
	}
	items, err := e.store.ListReflexRuleRuns(ruleID)
	if err != nil {
		return nil, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	return e.filterReflexRunsByWorkspace(caller, items), nil
}

func (e *Engine) ListReflexPendingJudgments(caller model.CallerIdentity, ruleID string) ([]model.ReflexPendingJudgment, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return nil, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.authorizeReflexAction(caller, model.ActionReflexRuns, "", ruleID); authErr != nil {
		return nil, authErr
	}
	if rid := strings.TrimSpace(ruleID); rid != "" {
		if rule, found, err := e.store.GetReflexRule(rid); err == nil && found && !callerAllowsReflexWorkspace(caller, rule.Scope.Workspace) {
			return nil, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "workspace_out_of_scope",
				Message: fmt.Sprintf("reflex rule %q workspace %q is outside caller scope", rule.ID, rule.Scope.Workspace),
			}
		}
	}
	items, err := e.store.ListReflexPendingJudgments(ruleID)
	if err != nil {
		return nil, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	return e.filterReflexJudgmentsByWorkspace(caller, items), nil
}

func (e *Engine) filterReflexRunsByWorkspace(caller model.CallerIdentity, items []model.ReflexRuleRun) []model.ReflexRuleRun {
	if caller.Kind == model.CallerOwnerClient || caller.Kind == model.CallerLocalCLI {
		return items
	}
	ruleWS := make(map[string]string)
	if rules, err := e.store.ListReflexRules(true); err == nil {
		for _, r := range rules {
			ruleWS[r.ID] = r.Scope.Workspace
		}
	}
	filtered := make([]model.ReflexRuleRun, 0, len(items))
	for _, item := range items {
		if callerAllowsReflexWorkspace(caller, ruleWS[item.RuleID]) {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func (e *Engine) filterReflexJudgmentsByWorkspace(caller model.CallerIdentity, items []model.ReflexPendingJudgment) []model.ReflexPendingJudgment {
	if caller.Kind == model.CallerOwnerClient || caller.Kind == model.CallerLocalCLI {
		return items
	}
	ruleWS := make(map[string]string)
	if rules, err := e.store.ListReflexRules(true); err == nil {
		for _, r := range rules {
			ruleWS[r.ID] = r.Scope.Workspace
		}
	}
	filtered := make([]model.ReflexPendingJudgment, 0, len(items))
	for _, item := range items {
		if callerAllowsReflexWorkspace(caller, ruleWS[item.RuleID]) {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

// --- IPC Route Registration ---

func (e *Engine) withReflexCallerAuth(next authedIPCHandler) http.HandlerFunc {
	return e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		if spoofErr := e.auth.VerifyIdentityClaims(caller, r.Header.Get("X-Doro-Caller"), r.Header.Get("X-Doro-Segment")); spoofErr != nil {
			writeIPCError(w, spoofErr.Status, spoofErr.Code, spoofErr.Message)
			return
		}
		next(w, r, caller)
	})
}

func (e *Engine) registerReflexRuleRoutes(mux *http.ServeMux) {
	e.registerJudgmentRoutes(mux)
	e.registerPRWatchRoutes(mux)
	// Durable authorization grants
	mux.HandleFunc("GET /v1/reflex/grants", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		items, execErr := e.ListReflexGrants(caller)
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, items)
	}))
	mux.HandleFunc("POST /v1/reflex/grants", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		var req model.ReflexGrantCreateRequest
		if err := decodeIPCJSON(r, &req); err != nil {
			writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		g, execErr := e.CreateReflexGrant(caller, req)
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusCreated, g)
	}))
	mux.HandleFunc("POST /v1/reflex/grants/{id}/revoke", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		var req model.ReflexRuleReasonRequest
		if decodeErr := decodeIPCJSONOptional(r, &req); decodeErr != nil {
			writeIPCError(w, decodeErr.Status, decodeErr.Code, decodeErr.Message)
			return
		}
		g, execErr := e.RevokeReflexGrant(caller, r.PathValue("id"), req.Reason)
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, g)
	}))
	mux.HandleFunc("POST /v1/reflex/grants/{id}/narrow", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		var req model.ReflexGrantNarrowRequest
		if err := decodeIPCJSON(r, &req); err != nil {
			writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		g, execErr := e.NarrowReflexGrant(caller, r.PathValue("id"), req)
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, g)
	}))

	// Isolated reflex candidates
	mux.HandleFunc("GET /v1/reflex/candidates", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		items, execErr := e.ListReflexCandidates(caller, parseBoolQuery(r, "all"))
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, items)
	}))
	mux.HandleFunc("POST /v1/reflex/candidates", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		var req model.ReflexCandidateCreateRequest
		if err := decodeIPCJSON(r, &req); err != nil {
			writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		cand, execErr := e.CreateReflexCandidate(caller, req)
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusCreated, cand)
	}))
	mux.HandleFunc("POST /v1/reflex/candidates/{id}/test-run", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		var req model.ReflexTrialRequest
		if decodeErr := decodeIPCJSONOptional(r, &req); decodeErr != nil {
			writeIPCError(w, decodeErr.Status, decodeErr.Code, decodeErr.Message)
			return
		}
		rep, execErr := e.TestRunReflexCandidate(r.Context(), caller, r.PathValue("id"), req)
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, rep)
	}))
	mux.HandleFunc("POST /v1/reflex/candidates/{id}/promote", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		var req model.ReflexCandidatePromoteRequest
		if decodeErr := decodeIPCJSONOptional(r, &req); decodeErr != nil {
			writeIPCError(w, decodeErr.Status, decodeErr.Code, decodeErr.Message)
			return
		}
		rule, execErr := e.PromoteReflexCandidate(caller, r.PathValue("id"), req)
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusCreated, rule)
	}))

	// Persistent versioned reflex rules
	mux.HandleFunc("GET /v1/reflex/rules", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		items, execErr := e.ListReflexRules(caller, parseBoolQuery(r, "all"))
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, items)
	}))
	mux.HandleFunc("POST /v1/reflex/rules", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		var req model.ReflexRuleCreateRequest
		if err := decodeIPCJSON(r, &req); err != nil {
			writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		rule, execErr := e.CreateReflexRule(caller, req)
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusCreated, rule)
	}))
	mux.HandleFunc("GET /v1/reflex/rules/{id}", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		rule, execErr := e.GetReflexRule(caller, r.PathValue("id"))
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, rule)
	}))
	mux.HandleFunc("POST /v1/reflex/rules/{id}/test-run", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		var req model.ReflexTrialRequest
		if decodeErr := decodeIPCJSONOptional(r, &req); decodeErr != nil {
			writeIPCError(w, decodeErr.Status, decodeErr.Code, decodeErr.Message)
			return
		}
		rep, execErr := e.TestRunReflexRule(r.Context(), caller, r.PathValue("id"), req)
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, rep)
	}))
	mux.HandleFunc("POST /v1/reflex/rules/{id}/enable", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		var req model.ReflexRuleEnableRequest
		if decodeErr := decodeIPCJSONOptional(r, &req); decodeErr != nil {
			writeIPCError(w, decodeErr.Status, decodeErr.Code, decodeErr.Message)
			return
		}
		rule, execErr := e.EnableReflexRule(caller, r.PathValue("id"), req)
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, rule)
	}))
	mux.HandleFunc("POST /v1/reflex/rules/{id}/update", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		var req model.ReflexRuleUpdateRequest
		if err := decodeIPCJSON(r, &req); err != nil {
			writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		rule, execErr := e.UpdateReflexRule(caller, r.PathValue("id"), req)
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, rule)
	}))
	mux.HandleFunc("POST /v1/reflex/rules/{id}/pause", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		var req model.ReflexRuleReasonRequest
		if decodeErr := decodeIPCJSONOptional(r, &req); decodeErr != nil {
			writeIPCError(w, decodeErr.Status, decodeErr.Code, decodeErr.Message)
			return
		}
		rule, execErr := e.PauseReflexRule(caller, r.PathValue("id"), req.Reason)
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, rule)
	}))
	mux.HandleFunc("POST /v1/reflex/rules/{id}/resume", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		var req model.ReflexRuleReasonRequest
		if decodeErr := decodeIPCJSONOptional(r, &req); decodeErr != nil {
			writeIPCError(w, decodeErr.Status, decodeErr.Code, decodeErr.Message)
			return
		}
		rule, execErr := e.ResumeReflexRule(caller, r.PathValue("id"), req.Reason)
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, rule)
	}))
	mux.HandleFunc("POST /v1/reflex/rules/{id}/rollback", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		var req model.ReflexRuleRollbackRequest
		if err := decodeIPCJSON(r, &req); err != nil {
			writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		rule, execErr := e.RollbackReflexRule(caller, r.PathValue("id"), req)
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, rule)
	}))
	mux.HandleFunc("POST /v1/reflex/rules/{id}/revoke", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		var req model.ReflexRuleReasonRequest
		if decodeErr := decodeIPCJSONOptional(r, &req); decodeErr != nil {
			writeIPCError(w, decodeErr.Status, decodeErr.Code, decodeErr.Message)
			return
		}
		rule, execErr := e.RevokeReflexRule(caller, r.PathValue("id"), req.Reason)
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, rule)
	}))
	mux.HandleFunc("GET /v1/reflex/rules/{id}/runs", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		items, execErr := e.ListReflexRuleRuns(caller, r.PathValue("id"))
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, items)
	}))

	// Persistent rule run ledger, events, and pending judgments
	mux.HandleFunc("GET /v1/reflex/runs", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		items, execErr := e.ListReflexRuleRuns(caller, strings.TrimSpace(r.URL.Query().Get("rule_id")))
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, items)
	}))
	mux.HandleFunc("POST /v1/reflex/events", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		var ev model.ReflexEvent
		if err := decodeIPCJSON(r, &ev); err != nil {
			writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		res, execErr := e.DispatchReflexEvent(r.Context(), caller, ev)
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, res)
	}))
	mux.HandleFunc("GET /v1/reflex/judgments", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		items, execErr := e.ListReflexPendingJudgments(caller, strings.TrimSpace(r.URL.Query().Get("rule_id")))
		if execErr != nil {
			writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
			return
		}
		writeIPCJSON(w, http.StatusOK, items)
	}))
}

// --- Internal Helpers ---

func (e *Engine) emitReflexRuleChanged(rule *model.ReflexRule, run *model.ReflexRuleRun) {
	ev := model.Event{
		Kind:       model.EventReflexRuleChanged,
		Timestamp:  e.now().UTC(),
		ReflexRule: rule,
		ReflexRun:  run,
	}
	e.broadcast(ev)
}

func decodeIPCJSONOptional(r *http.Request, dst any) *ActionExecError {
	raw, rawErr := readRawIPCBody(r, false)
	if rawErr != nil {
		return rawErr
	}
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_json",
			Message: fmt.Sprintf("parse json: %v", err),
		}
	}
	return nil
}

func clampCausalDepth(v int) int {
	if v <= 0 {
		return defaultReflexMaxCausalDepth
	}
	if v > hardCapReflexMaxCausalDepth {
		return hardCapReflexMaxCausalDepth
	}
	return v
}

func sanitizePlanForPersistence(plan model.TemporaryReflexRequest, defaultWorkspace string) model.TemporaryReflexRequest {
	out := plan
	out.RequestID = ""
	out.DryRun = false
	if strings.TrimSpace(out.Workspace) == "" && strings.TrimSpace(defaultWorkspace) != "" {
		out.Workspace = strings.TrimSpace(defaultWorkspace)
	}
	steps := make([]model.ReflexStep, len(plan.Steps))
	for i, st := range plan.Steps {
		st.ClaimedCaller = ""
		st.ClaimedSegment = ""
		if strings.TrimSpace(st.Workspace) == "" && strings.TrimSpace(defaultWorkspace) != "" {
			st.Workspace = strings.TrimSpace(defaultWorkspace)
		}
		steps[i] = st
	}
	out.Steps = steps
	return out
}

func resolvePlanRelativeWindow(plan model.TemporaryReflexRequest, relativeWindow string, now time.Time) model.TemporaryReflexRequest {
	dur, ok := parseRelativeDuration(relativeWindow)
	if !ok || dur <= 0 {
		return plan
	}
	nowStr := now.UTC().Format(time.RFC3339)
	winStartStr := now.UTC().Add(-dur).Format(time.RFC3339)
	replace := func(s string) string {
		s = strings.ReplaceAll(s, "{{window_start}}", winStartStr)
		s = strings.ReplaceAll(s, "{{now}}", nowStr)
		return s
	}
	out := plan
	steps := make([]model.ReflexStep, len(plan.Steps))
	for i, st := range plan.Steps {
		if st.Transform != nil {
			trCopy := *st.Transform
			if trCopy.Filter != nil {
				fCopy := *trCopy.Filter
				fCopy.Value = replace(fCopy.Value)
				trCopy.Filter = &fCopy
			}
			st.Transform = &trCopy
		}
		if st.ForEach != nil {
			feCopy := *st.ForEach
			if feCopy.Filter != nil {
				fCopy := *feCopy.Filter
				fCopy.Value = replace(fCopy.Value)
				feCopy.Filter = &fCopy
			}
			st.ForEach = &feCopy
		}
		steps[i] = st
	}
	out.Steps = steps
	return out
}

func cloneConditionSpec(c *model.ReflexConditionSpec) *model.ReflexConditionSpec {
	if c == nil {
		return nil
	}
	cp := *c
	cp.Filters = slices.Clone(c.Filters)
	cp.RequiredReviewers = slices.Clone(c.RequiredReviewers)
	cp.RequiredChecks = slices.Clone(c.RequiredChecks)
	return &cp
}

func cloneNotificationSpec(n *model.ReflexNotificationSpec) *model.ReflexNotificationSpec {
	if n == nil {
		return nil
	}
	cp := *n
	if n.EmitEventData != nil {
		cp.EmitEventData = make(map[string]any, len(n.EmitEventData))
		for k, v := range n.EmitEventData {
			cp.EmitEventData[k] = v
		}
	}
	return &cp
}

func cloneWaitState(w *model.ReflexWaitState) *model.ReflexWaitState {
	if w == nil {
		return nil
	}
	cp := *w
	if w.Approvals != nil {
		cp.Approvals = make(map[string]string, len(w.Approvals))
		for k, v := range w.Approvals {
			cp.Approvals[k] = v
		}
	}
	if w.Checks != nil {
		cp.Checks = make(map[string]string, len(w.Checks))
		for k, v := range w.Checks {
			cp.Checks[k] = v
		}
	}
	return &cp
}

func waitStateEqual(a, b *model.ReflexWaitState) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.Repo != b.Repo || a.PRNumber != b.PRNumber || a.CurrentHeadSHA != b.CurrentHeadSHA ||
		a.CommitSeq != b.CommitSeq || a.MatchedHeadSHA != b.MatchedHeadSHA || a.Completed != b.Completed {
		return false
	}
	if len(a.Approvals) != len(b.Approvals) || len(a.Checks) != len(b.Checks) {
		return false
	}
	for k, v := range a.Approvals {
		if b.Approvals[k] != v {
			return false
		}
	}
	for k, v := range a.Checks {
		if b.Checks[k] != v {
			return false
		}
	}
	return true
}

func stringField(data map[string]any, key string) string {
	if data == nil {
		return ""
	}
	v, ok := data[key]
	if !ok || v == nil {
		return ""
	}
	switch tv := v.(type) {
	case string:
		return tv
	default:
		return fmt.Sprintf("%v", tv)
	}
}

func parsePRTargetID(targetID string) (string, int, bool) {
	targetID = strings.TrimSpace(targetID)
	if !strings.HasPrefix(targetID, "pr:") {
		return "", 0, false
	}
	rest := strings.TrimPrefix(targetID, "pr:")
	idx := strings.LastIndex(rest, "#")
	if idx <= 0 || idx == len(rest)-1 {
		return "", 0, false
	}
	repo := strings.TrimSpace(rest[:idx])
	numStr := strings.TrimSpace(rest[idx+1:])
	n, err := strconv.Atoi(numStr)
	if repo == "" || err != nil || n <= 0 {
		return "", 0, false
	}
	return repo, n, true
}

func parsePositiveIntField(data map[string]any, key string) (int, bool) {
	if data == nil {
		return 0, false
	}
	v, ok := data[key]
	if !ok || v == nil {
		return 0, false
	}
	switch tv := v.(type) {
	case int:
		return tv, tv > 0
	case int64:
		return int(tv), tv > 0
	case float64:
		if tv <= 0 || tv != float64(int(tv)) {
			return 0, false
		}
		return int(tv), true
	case json.Number:
		n, err := tv.Int64()
		if err != nil || n <= 0 {
			return 0, false
		}
		return int(n), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(tv))
		if err != nil || n <= 0 {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

func intField(data map[string]any, key string) int {
	if data == nil {
		return 0
	}
	v, ok := data[key]
	if !ok || v == nil {
		return 0
	}
	switch tv := v.(type) {
	case int:
		return tv
	case int64:
		return int(tv)
	case float64:
		return int(tv)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(tv))
		return n
	default:
		return 0
	}
}
