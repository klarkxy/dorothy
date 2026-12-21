package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/storage"
)

const (
	metaConfigRevisionsKey = "config:revisions"
	maxConfigRevisions     = 100
)

var (
	// ErrModelPolicyBlocked indicates the requested or actual (harness, model) is denied by policy (V2-57, V2-59).
	ErrModelPolicyBlocked = errors.New("core: model blocked by harness policy")
	// ErrModelAutonomousForbidden indicates a manual-only model was requested for autonomous execution (V2-58).
	ErrModelAutonomousForbidden = errors.New("core: model is restricted to manual use only")
	// ErrModelVerificationFailed indicates the ACP driver reported a mismatched or unverifiable actual model (V2-59).
	ErrModelVerificationFailed = errors.New("core: actual session model failed verification")
	// ErrQuotaExhausted indicates the configured harness reported quota/credit exhaustion without auto-routing (V2-51).
	ErrQuotaExhausted = errors.New("core: harness quota exhausted (auto-routing disabled)")
)

// isWaitingDriverError reports whether an inference error should park pending
// queue items in waiting_driver state rather than failing and dropping them.
func isWaitingDriverError(err error) bool {
	return errors.Is(err, ErrDriverUnavailable) ||
		errors.Is(err, ErrModelPolicyBlocked) ||
		errors.Is(err, ErrModelAutonomousForbidden) ||
		errors.Is(err, ErrModelVerificationFailed) ||
		errors.Is(err, ErrQuotaExhausted)
}

// --- Config Revision History & Sanitized Views (V2-43) ---

func (e *Engine) initConfigRevisions() {
	if e.store == nil {
		return
	}
	var revs []model.ConfigRevision
	found, err := e.store.GetMetaJSON(metaConfigRevisionsKey, &revs)
	e.policyMu.Lock()
	if err == nil && found && len(revs) > 0 {
		e.configRevisions = revs
		e.configVersion = revs[len(revs)-1].Version
		e.policyMu.Unlock()
		return
	}
	e.policyMu.Unlock()

	// Seed version 1 on fresh empty store without mutating config.json.
	cfg := e.getConfig()
	e.recordConfigRevision(cfg, "system", "initial", "initial_config", nil, 0)
}

// ConfigVersion returns the current monotonic configuration revision number.
func (e *Engine) ConfigVersion() int64 {
	e.policyMu.RLock()
	defer e.policyMu.RUnlock()
	if e.configVersion <= 0 {
		return 1
	}
	return e.configVersion
}

// ConfigHistory returns a defensive copy of sanitized configuration revisions.
func (e *Engine) ConfigHistory() []model.ConfigRevision {
	e.policyMu.RLock()
	defer e.policyMu.RUnlock()
	out := make([]model.ConfigRevision, len(e.configRevisions))
	copy(out, e.configRevisions)
	return out
}

func (e *Engine) recordConfigRevision(
	cfg model.AppConfig,
	source string,
	effective string,
	reason string,
	changedFields []string,
	rolledBackTo int64,
) int64 {
	var needsRotation bool
	if e.store != nil {
		if seg, err := e.store.GetSegmentState(); err == nil {
			needsRotation = seg.NeedsRotation
		}
	}
	sanitizedView := model.RedactConfigView(cfg, e.standalone, false, needsRotation)

	e.policyMu.Lock()
	e.configVersion++
	ver := e.configVersion
	sanitizedView.Version = ver
	rev := model.ConfigRevision{
		Version:       ver,
		Timestamp:     e.now().UTC(),
		Source:        strings.TrimSpace(source),
		Effective:     strings.TrimSpace(effective),
		Reason:        strings.TrimSpace(reason),
		ChangedFields: slices.Clone(changedFields),
		RolledBackTo:  rolledBackTo,
		Config:        sanitizedView,
	}
	e.configRevisions = append(e.configRevisions, rev)
	if len(e.configRevisions) > maxConfigRevisions {
		e.configRevisions = append([]model.ConfigRevision(nil), e.configRevisions[len(e.configRevisions)-maxConfigRevisions:]...)
	}
	snapshot := make([]model.ConfigRevision, len(e.configRevisions))
	copy(snapshot, e.configRevisions)
	e.policyMu.Unlock()

	if e.store != nil {
		_ = e.store.SetMetaJSON(metaConfigRevisionsKey, snapshot)
	}
	return ver
}

// BuildConfigView builds the redacted ConfigView distinguishing saved, pending,
// and actual/effective runtime selections for branchRef (default "main") (V2-43, V2-59).
func (e *Engine) BuildConfigView(branchRef string) model.ConfigView {
	cfg := e.getConfig()
	normRef := model.NormalizeBranchRef(branchRef)
	if normRef == "" {
		normRef = "main"
	}

	var seg model.SegmentState
	if e.store != nil {
		seg, _ = e.store.GetSegmentState()
	}

	view := model.RedactConfigView(cfg, e.standalone, e.isConfiguredHarnessAvailable(cfg), seg.NeedsRotation)
	view.Version = e.ConfigVersion()
	view.BranchRef = normRef

	saved := model.HarnessSelectionView{
		Harness: cfg.Harness.Kind,
		Model:   cfg.Harness.Model,
		Effort:  cfg.Harness.Effort,
	}
	actual := model.HarnessSelectionView{
		Harness:            seg.ActualHarness,
		Model:              seg.ActualModel,
		Effort:             seg.ActualEffort,
		VerificationStatus: seg.ModelVerificationStatus,
		VerificationReason: seg.ModelVerificationReason,
	}
	waitingReason := seg.WaitingReason

	if normRef != "main" && e.store != nil {
		if node, _, err := e.store.ResolveSegmentOrRef(normRef); err == nil {
			saved = model.HarnessSelectionView{
				Harness: firstNonEmptyHarness(node.RequestedHarness, node.Harness, cfg.Harness.Kind),
				Model:   firstNonEmptyString(node.RequestedModel, node.Model, cfg.Harness.Model),
				Effort:  firstNonEmptyString(node.RequestedEffort, cfg.Harness.Effort),
			}
			actual = model.HarnessSelectionView{
				Harness:            firstNonEmptyHarness(node.ActualHarness, node.Harness),
				Model:              firstNonEmptyString(node.ActualModel, node.Model),
				Effort:             node.ActualEffort,
				VerificationStatus: node.ModelVerificationStatus,
				VerificationReason: node.ModelVerificationReason,
			}
			waitingReason = node.WaitingReason
		}
	} else {
		if actual.Harness == "" && seg.ACPSessionID != "" {
			actual.Harness = seg.Harness
		}
		if actual.Model == "" && seg.ACPSessionID != "" {
			actual.Model = seg.Model
		}
		if actual.VerificationStatus == "" {
			if seg.ACPSessionID == "" {
				actual.VerificationStatus = model.VerifyStatusPending
			} else {
				actual.VerificationStatus = model.VerifyStatusUnverified
			}
		}
	}

	view.Saved = &saved
	view.Actual = &actual
	view.WaitingReason = waitingReason

	// Surface pending selection whenever saved differs from actual or rotation is scheduled.
	harnessOrModelDiff := saved.Harness != actual.Harness || saved.Model != actual.Model
	effortDiff := saved.Effort != "" && saved.Effort != actual.Effort
	if seg.NeedsRotation || harnessOrModelDiff || effortDiff {
		timing := "next_segment"
		if !seg.NeedsRotation && !harnessOrModelDiff && effortDiff {
			timing = "next_turn"
		}
		pending := saved
		pending.EffectiveTiming = timing
		view.Pending = &pending
	}
	return view
}

// GetHarnessStatus returns the saved, pending, and actual runtime verification
// status for branchRef along with unverified write intents and available harnesses (V2-51, V2-59).
func (e *Engine) GetHarnessStatus(branchRef string) model.HarnessStatusResponse {
	normRef := model.NormalizeBranchRef(branchRef)
	if normRef == "" {
		normRef = "main"
	}
	view := e.BuildConfigView(normRef)
	var seg model.SegmentState
	var unverifiedCount int
	if e.store != nil {
		seg, _ = e.store.GetSegmentState()
		if intents, err := e.store.ListWriteIntents(); err == nil {
			for _, rec := range intents {
				if rec.Status == model.WorkIntentDispatchedUnverified {
					unverifiedCount++
				}
			}
		}
	}
	segID := seg.SegmentID
	if normRef != "main" && e.store != nil {
		if node, _, err := e.store.ResolveSegmentOrRef(normRef); err == nil {
			segID = node.SegmentID
		}
	}

	resp := model.HarnessStatusResponse{
		BranchRef:           normRef,
		SegmentID:           segID,
		ConfigVersion:       view.Version,
		NeedsRotation:       view.NeedsRotation,
		RotationReason:      seg.RotationReason,
		WaitingReason:       view.WaitingReason,
		UnverifiedIntents:   unverifiedCount,
		AvailableHarnesses:  e.OtherAvailableHarnesses(string(view.Harness)),
		AutoRoutingDisabled: true,
	}
	if view.Saved != nil {
		resp.Saved = *view.Saved
	}
	if view.Pending != nil {
		p := *view.Pending
		resp.Pending = &p
	}
	if view.Actual != nil {
		resp.Actual = *view.Actual
	}
	return resp
}

// BuildConfigDescribe returns the self-describing field schema along with live
// harness catalog and availability metadata (operations.md §3, V2-43).
func (e *Engine) BuildConfigDescribe(key string) model.ConfigDescribeResponse {
	specs := model.BuiltinConfigFieldSpecs()
	normKey := strings.ToLower(strings.TrimSpace(key))
	if normKey != "" {
		filtered := make([]model.ConfigFieldSpec, 0, 1)
		for _, s := range specs {
			if strings.EqualFold(s.Key, normKey) {
				filtered = append(filtered, s)
			}
		}
		specs = filtered
	}
	return model.ConfigDescribeResponse{
		Version:   e.ConfigVersion(),
		Fields:    specs,
		Harnesses: e.ListHarnessSummaries(),
	}
}

func isSecretConfigKey(cfg model.AppConfig, key string) bool {
	k := strings.TrimSpace(key)
	lower := strings.ToLower(k)
	if lower == "extra_env" || lower == "custom_agents.env" ||
		strings.HasPrefix(lower, "extra_env.") ||
		strings.Contains(lower, ".env") ||
		strings.Contains(lower, "secret") ||
		strings.Contains(lower, "token") ||
		strings.Contains(lower, "password") ||
		strings.Contains(lower, "api_key") {
		return true
	}
	if _, ok := cfg.Harness.ExtraEnv[k]; ok {
		return true
	}
	for ek := range cfg.Harness.ExtraEnv {
		if strings.EqualFold(ek, k) {
			return true
		}
	}
	for _, ca := range cfg.CustomAgents {
		for ek := range ca.Env {
			if strings.EqualFold(ek, k) {
				return true
			}
		}
	}
	if agentsDir := cfg.AgentsDir(); agentsDir != "" {
		reg := acpclient.LoadAgentRegistry(agentsDir)
		for _, m := range reg.Manifests {
			for ek := range m.Env {
				if strings.EqualFold(ek, k) {
					return true
				}
			}
		}
	}
	return false
}

// --- Per-Harness Policy Evaluation, Catalog Sync & Login Isolation (V2-50, V2-57, V2-58, V2-59) ---

// GetHarnessPolicy returns the persisted HarnessPolicy for harnessID if configured.
func (e *Engine) GetHarnessPolicy(harnessID string) (model.HarnessPolicy, bool) {
	normID := model.NormalizeHarnessID(harnessID)
	if normID == "" {
		return model.HarnessPolicy{}, false
	}
	cfg := e.getConfig()
	if cfg.HarnessPolicies == nil {
		return model.HarnessPolicy{}, false
	}
	p, ok := cfg.HarnessPolicies[normID]
	if !ok {
		return model.HarnessPolicy{}, false
	}
	return model.CloneHarnessPolicy(p), true
}

// EvaluateModelInvocation is Core's single authoritative pre-dispatch model
// permission gate shared across main chat, project branches, explicit one-shot
// task delegation, Dot autonomous forks/takeovers, dream, and segment handoff (V2-57, V2-58, V2-59).
func (e *Engine) EvaluateModelInvocation(
	harnessID string,
	modelID string,
	purpose model.ModelCallPurpose,
	grant *model.SegmentModelGrant,
	segID string,
	taskID string,
	constraints *model.ModelInvocationConstraints,
) model.ModelPolicyDecision {
	normHarness := model.NormalizeHarnessID(harnessID)
	mid := strings.TrimSpace(modelID)
	policy, hasPolicy := e.GetHarnessPolicy(normHarness)

	// Legacy unconfigured harness mode: when no HarnessPolicy has been created or
	// probed for this harness yet, preserve Phase 1/P2-04/P2-07 defaults EXCEPT
	// explicit hard cost/data-scope constraints, which MUST fail closed because
	// an unconfigured harness cannot prove compliance (V2-58).
	if !hasPolicy {
		if constraints != nil {
			if reqScope := strings.TrimSpace(constraints.RequiredDataScope); reqScope != "" {
				return model.ModelPolicyDecision{
					Allowed:   false,
					Code:      "data_scope_denied",
					Reason:    fmt.Sprintf("harness %q has no configured policy declaring support for required data scope %q", normHarness, reqScope),
					HarnessID: normHarness,
					ModelID:   mid,
					Purpose:   purpose,
				}
			}
			if constraints.ForbidPaid {
				return model.ModelPolicyDecision{
					Allowed:   false,
					Code:      "cost_limit_denied",
					Reason:    fmt.Sprintf("harness %q has no configured policy proving model %q is non-paid", normHarness, mid),
					HarnessID: normHarness,
					ModelID:   mid,
					Purpose:   purpose,
				}
			}
		}
		return model.ModelPolicyDecision{
			Allowed:   true,
			HarnessID: normHarness,
			ModelID:   mid,
			Purpose:   purpose,
			Effective: model.EffectiveModelPermission{
				HarnessID:       normHarness,
				ModelID:         mid,
				AllowUse:        true,
				AllowAutonomous: true,
			},
		}
	}

	eff := model.EvaluateEffectiveModelPermission(policy, mid)
	dec := model.ModelPolicyDecision{
		HarnessID: normHarness,
		ModelID:   mid,
		Purpose:   purpose,
		Effective: eff,
	}

	// 1. Hard allow_use check: when false, even master manual use and one-shot grants are blocked.
	if !eff.AllowUse {
		dec.Allowed = false
		dec.Code = "model_policy_denied"
		dec.Reason = fmt.Sprintf("model %q on harness %q is disallowed (%s)", mid, normHarness, eff.DeniedReason)
		return dec
	}

	// 2. Hard cost and data-destination constraints (cannot be overridden by standing agreements).
	rule := policy.Models[mid]
	forbidPaid := (policy.AllowPaid != nil && !*policy.AllowPaid) || (constraints != nil && constraints.ForbidPaid)
	if forbidPaid && rule.Paid {
		dec.Allowed = false
		dec.Code = "cost_limit_denied"
		dec.Reason = fmt.Sprintf("model %q on harness %q incurs paid usage and violates cost policy", mid, normHarness)
		return dec
	}
	if len(policy.AllowedDataScopes) > 0 && rule.DataScope != "" && !slices.Contains(policy.AllowedDataScopes, rule.DataScope) {
		dec.Allowed = false
		dec.Code = "data_scope_denied"
		dec.Reason = fmt.Sprintf("model %q data scope %q is outside harness allowed data scopes %v", mid, rule.DataScope, policy.AllowedDataScopes)
		return dec
	}
	if constraints != nil && strings.TrimSpace(constraints.RequiredDataScope) != "" {
		reqScope := strings.TrimSpace(constraints.RequiredDataScope)
		if len(policy.AllowedDataScopes) > 0 && !slices.Contains(policy.AllowedDataScopes, reqScope) {
			dec.Allowed = false
			dec.Code = "data_scope_denied"
			dec.Reason = fmt.Sprintf("harness %q does not permit required data scope %q", normHarness, reqScope)
			return dec
		}
		if rule.DataScope != "" {
			if rule.DataScope != reqScope && !slices.Contains(rule.AllowedDataScopes, reqScope) {
				dec.Allowed = false
				dec.Code = "data_scope_denied"
				dec.Reason = fmt.Sprintf("model %q on harness %q (data_scope=%q) does not satisfy required data scope %q", mid, normHarness, rule.DataScope, reqScope)
				return dec
			}
		} else if !slices.Contains(rule.AllowedDataScopes, reqScope) && !slices.Contains(policy.AllowedDataScopes, reqScope) {
			// Fail closed: an unlabelled model on a harness without an explicit matching data scope
			// cannot satisfy a RequiredDataScope constraint!
			dec.Allowed = false
			dec.Code = "data_scope_denied"
			dec.Reason = fmt.Sprintf("model %q on harness %q has no declared data scope satisfying required data scope %q", mid, normHarness, reqScope)
			return dec
		}
	}

	// 3. Purpose-specific authorization (V2-58, V2-59).
	switch purpose {
	case model.CallPurposeAutonomousFork, model.CallPurposeAutonomousTakeover, model.CallPurposeDream, model.CallPurposeReviewAnalysis, model.CallPurposeReminder:
		if !eff.AllowAutonomous {
			dec.Allowed = false
			dec.Code = "model_autonomous_forbidden"
			dec.Reason = fmt.Sprintf("model %q on harness %q is manual-only (allow_autonomous=false) and cannot be used for %s", mid, normHarness, purpose)
			return dec
		}
	case model.CallPurposeExplicitOneShotFork:
		if grant != nil {
			if !grant.Matches(segID, taskID, model.HarnessKind(normHarness), mid) {
				dec.Allowed = false
				dec.Code = "one_shot_grant_mismatch"
				dec.Reason = fmt.Sprintf("one-shot manual grant does not match segment=%q task=%q harness=%q model=%q", segID, taskID, normHarness, mid)
				return dec
			}
			dec.UsedOneShotGrant = true
		}
	case model.CallPurposeHandoffSummary:
		if policy.Availability == model.AvailabilityQuotaExhausted ||
			policy.Availability == model.AvailabilityUnauthenticated ||
			policy.Availability == model.AvailabilityPolicyBlocked {
			dec.Allowed = false
			dec.Code = "handoff_model_unavailable"
			dec.Reason = fmt.Sprintf("harness %q is %s; skipping model handoff summary in favor of core-checkpoint", normHarness, policy.Availability)
			return dec
		}
	}

	dec.Allowed = true
	return dec
}

// VerifyActualSessionModel compares the requested model against the actual model
// reported by the live ACP session BEFORE sending the first Prompt (V2-59).
func (e *Engine) VerifyActualSessionModel(
	harnessID string,
	requestedModel string,
	actualModel string,
	hasMetadata bool,
	purpose model.ModelCallPurpose,
	grant *model.SegmentModelGrant,
	segID string,
	taskID string,
	constraints *model.ModelInvocationConstraints,
) (string, string, error) {
	normHarness := model.NormalizeHarnessID(harnessID)
	reqM := strings.TrimSpace(requestedModel)
	actM := strings.TrimSpace(actualModel)
	policy, hasPolicy := e.GetHarnessPolicy(normHarness)
	restrictive := hasPolicy && (policy.HasRestrictions() || purpose.RequiresAutonomous())

	// 1. Detect unresolved default or silent fallback whenever an explicit non-default model was requested.
	if reqM != "" && !strings.EqualFold(reqM, acpclient.DefaultModelID) && hasMetadata {
		if (actM == "" || strings.EqualFold(actM, acpclient.DefaultModelID)) && restrictive {
			reason := fmt.Sprintf("harness %q reported unresolved model %q for requested %q under restrictive policy", normHarness, actM, reqM)
			return model.VerifyStatusUnverified, reason, fmt.Errorf("%w: %s", ErrModelVerificationFailed, reason)
		}
		if actM != "" && !strings.EqualFold(actM, acpclient.DefaultModelID) && actM != reqM {
			reason := fmt.Sprintf("driver silently fell back on harness %q: requested %q, actual %q", normHarness, reqM, actM)
			return model.VerifyStatusMismatch, reason, fmt.Errorf("%w: %s", ErrModelVerificationFailed, reason)
		}
	}

	// 2. Reject unresolved "default" sentinel under restrictive policy (allowlist/denylist/cost/data/autonomous).
	if (reqM == "" || strings.EqualFold(reqM, acpclient.DefaultModelID)) && restrictive {
		if !hasMetadata || actM == "" || strings.EqualFold(actM, acpclient.DefaultModelID) {
			reason := fmt.Sprintf("harness %q cannot run unresolved %q model under restrictive policy; select an explicit verified model ID", normHarness, acpclient.DefaultModelID)
			return model.VerifyStatusUnverified, reason, fmt.Errorf("%w: %s", ErrModelVerificationFailed, reason)
		}
	}

	// 3. Re-verify the actual effective model ID against current policy before dispatch.
	effectiveModel := actM
	if effectiveModel == "" {
		effectiveModel = reqM
	}
	dec := e.EvaluateModelInvocation(normHarness, effectiveModel, purpose, grant, segID, taskID, constraints)
	if !dec.Allowed {
		if dec.Code == "model_autonomous_forbidden" {
			return model.VerifyStatusPolicyBlocked, dec.Reason, fmt.Errorf("%w: %s", ErrModelAutonomousForbidden, dec.Reason)
		}
		return model.VerifyStatusPolicyBlocked, dec.Reason, fmt.Errorf("%w: %s", ErrModelPolicyBlocked, dec.Reason)
	}

	if hasMetadata && actM != "" && !strings.EqualFold(actM, acpclient.DefaultModelID) {
		return model.VerifyStatusVerified, "", nil
	}
	return model.VerifyStatusUnverified, "", nil
}

// CanUseModelForHandoff re-checks whether a segment's model is still permitted
// and healthy before issuing a model-cached handoff summary prompt (D160, V2-59).
func (e *Engine) CanUseModelForHandoff(harnessID, modelID string) bool {
	if avail, _, _ := e.GetHarnessAvailability(harnessID); avail == model.AvailabilityQuotaExhausted ||
		avail == model.AvailabilityUnauthenticated ||
		avail == model.AvailabilityPolicyBlocked {
		return false
	}
	dec := e.EvaluateModelInvocation(harnessID, modelID, model.CallPurposeHandoffSummary, nil, "", "", nil)
	return dec.Allowed
}

// BuildCoreCheckpointSummary builds a zero-inference factual handoff block from
// Core's confirmed segment metadata when the old model is revoked or exhausted (D160, V2-59).
func BuildCoreCheckpointSummary(seg model.SegmentState, node *model.SegmentNode, reason string) string {
	var parts []string
	parts = append(parts, "core-checkpoint handoff (model summary skipped; zero requests sent to revoked/unavailable model)")
	if seg.SegmentID != "" {
		parts = append(parts, fmt.Sprintf("segment=%s turns=%d", seg.SegmentID, seg.TurnCount))
	} else if node != nil && node.SegmentID != "" {
		parts = append(parts, fmt.Sprintf("segment=%s turns=%d", node.SegmentID, node.TurnCount))
	}
	if seg.LastConfirmedMsgID != "" {
		parts = append(parts, "last_confirmed_msg="+seg.LastConfirmedMsgID)
	} else if node != nil && node.LastMessageID != "" {
		parts = append(parts, "last_msg="+node.LastMessageID)
	}
	if strings.TrimSpace(reason) != "" {
		parts = append(parts, "reason="+strings.TrimSpace(reason))
	}
	return strings.Join(parts, "; ")
}

type harnessAvailState struct {
	status    model.HarnessAvailabilityStatus
	reason    string
	updatedAt int64
}

// GetHarnessAvailability returns the last observed runtime availability for harnessID.
func (e *Engine) GetHarnessAvailability(harnessID string) (model.HarnessAvailabilityStatus, string, bool) {
	normID := model.NormalizeHarnessID(harnessID)
	if normID == "" {
		return model.AvailabilityUnknown, "", false
	}
	e.policyMu.RLock()
	st, ok := e.harnessAvail[normID]
	e.policyMu.RUnlock()
	if ok && st.status != "" {
		return st.status, st.reason, true
	}
	if p, hasPol := e.GetHarnessPolicy(normID); hasPol && p.Availability != "" {
		return p.Availability, p.AvailabilityReason, true
	}
	return model.AvailabilityUnknown, "", false
}

// ClassifyDriverError maps an ACP driver/session/prompt error to a structured
// per-harness availability state (V2-50, V2-51).
func ClassifyDriverError(err error) (model.HarnessAvailabilityStatus, string) {
	if err == nil {
		return model.AvailabilityAvailable, ""
	}
	msg := strings.TrimSpace(err.Error())
	lower := strings.ToLower(msg)
	switch {
	case errors.Is(err, ErrQuotaExhausted) ||
		strings.Contains(lower, "quota") ||
		strings.Contains(lower, "insufficient_quota") ||
		strings.Contains(lower, "credit") ||
		strings.Contains(lower, "billing") ||
		strings.Contains(lower, "usage limit") ||
		strings.Contains(lower, "rate_limit") ||
		strings.Contains(lower, "429"):
		return model.AvailabilityQuotaExhausted, msg
	case strings.Contains(lower, "unauthorized") ||
		strings.Contains(lower, "unauthenticated") ||
		strings.Contains(lower, "not logged in") ||
		strings.Contains(lower, "login expired") ||
		strings.Contains(lower, "invalid api key") ||
		strings.Contains(lower, "401"):
		return model.AvailabilityUnauthenticated, msg
	case errors.Is(err, ErrModelPolicyBlocked) || errors.Is(err, ErrModelAutonomousForbidden) || errors.Is(err, ErrModelVerificationFailed):
		return model.AvailabilityPolicyBlocked, msg
	case strings.Contains(lower, "not found") || strings.Contains(lower, "executable file not found"):
		return model.AvailabilityNotInstalled, msg
	default:
		return model.AvailabilityUnreachable, msg
	}
}

// RecordHarnessAvailability records per-harness runtime availability independently
// without fabricating model policies, overwriting other harnesses, or auto-switching main (V2-50, V2-51).
func (e *Engine) RecordHarnessAvailability(harnessID string, status model.HarnessAvailabilityStatus, reason string) {
	normID := model.NormalizeHarnessID(harnessID)
	if normID == "" {
		return
	}
	now := e.now().UTC()
	e.policyMu.Lock()
	if e.harnessAvail == nil {
		e.harnessAvail = make(map[string]harnessAvailState)
	}
	e.harnessAvail[normID] = harnessAvailState{
		status:    status,
		reason:    strings.TrimSpace(reason),
		updatedAt: now.UnixNano(),
	}
	e.policyMu.Unlock()

	// Mirror onto existing HarnessPolicy if already configured, without creating a new policy.
	e.cfgMu.Lock()
	if e.cfg.HarnessPolicies != nil {
		if p, ok := e.cfg.HarnessPolicies[normID]; ok {
			p.Availability = status
			p.AvailabilityReason = strings.TrimSpace(reason)
			p.AvailabilityUpdatedAt = now
			e.cfg.HarnessPolicies[normID] = p
		}
	}
	e.cfgMu.Unlock()

	e.agentsMu.Lock()
	for i := range e.agents {
		if strings.EqualFold(e.agents[i].ID, normID) {
			e.agents[i].Availability = status
			e.agents[i].AvailabilityReason = strings.TrimSpace(reason)
			break
		}
	}
	e.agentsMu.Unlock()
	if status == model.AvailabilityAvailable && e.store != nil {
		e.resumeBranchDriver(normID)
	}
}

// OtherAvailableHarnesses lists installed local harnesses (excluding excludeID)
// that are not known to be quota-exhausted or unauthenticated. Used strictly as
// informational options for the master — Core NEVER auto-switches main (V2-51).
func (e *Engine) OtherAvailableHarnesses(excludeID string) []string {
	normExclude := model.NormalizeHarnessID(excludeID)
	agents := e.listAgents()
	out := make([]string, 0, len(agents))
	for _, ag := range agents {
		nid := model.NormalizeHarnessID(ag.ID)
		if nid == "" || nid == normExclude || !ag.Installed {
			continue
		}
		if avail, _, ok := e.GetHarnessAvailability(nid); ok {
			if avail == model.AvailabilityQuotaExhausted ||
				avail == model.AvailabilityUnauthenticated ||
				avail == model.AvailabilityNotInstalled {
				continue
			}
		}
		out = append(out, ag.ID)
	}
	sort.Strings(out)
	return out
}

// SyncDiscoveredModelsToPolicy updates a harness policy's catalog map from a probe
// result while preserving saved rules for temporarily missing models (V2-57).
func (e *Engine) SyncDiscoveredModelsToPolicy(harnessID string, probe acpclient.ProbeResult) ([]string, []string) {
	normID := model.NormalizeHarnessID(harnessID)
	if normID == "" {
		return nil, nil
	}
	now := e.now().UTC()
	e.RecordHarnessAvailability(normID, model.AvailabilityAvailable, "")

	e.configWriteMu.Lock()
	defer e.configWriteMu.Unlock()

	e.cfgMu.Lock()
	if e.cfg.HarnessPolicies == nil {
		e.cfg.HarnessPolicies = make(map[string]model.HarnessPolicy)
	}
	p, ok := e.cfg.HarnessPolicies[normID]
	if !ok {
		p = model.DefaultHarnessPolicy(normID)
	}
	updated, newlyDisc, redisc := model.SyncPolicyCatalog(p, probe.Models, now)
	if fp := strings.TrimSpace(probe.LoginEnvFingerprint); fp != "" {
		updated.LoginEnvFingerprint = fp
	}
	updated.Availability = model.AvailabilityAvailable
	updated.AvailabilityReason = ""
	updated.AvailabilityUpdatedAt = now
	e.cfg.HarnessPolicies[normID] = updated
	cfgSnapshot := cloneAppConfig(e.cfg)
	e.cfgMu.Unlock()

	_ = model.SaveConfig(e.configPath, cfgSnapshot)
	return newlyDisc, redisc
}

// RecomputeLoginIsolation inspects local harness aliases and detects when two
// aliases point to the same executable & login environment without copying or
// mutating credentials. Unverified aliases NEVER claim separate accounts (V2-50).
func (e *Engine) RecomputeLoginIsolation(agents []model.DiscoveredAgent) []model.DiscoveredAgent {
	cfg := e.getConfig()
	agentEnvByID := make(map[string]map[string]string, len(cfg.CustomAgents)+8)
	if agentsDir := cfg.AgentsDir(); agentsDir != "" {
		catalog, _ := acpclient.CatalogWithRegistry(agentsDir)
		for _, spec := range catalog {
			if len(spec.Env) > 0 {
				agentEnvByID[model.NormalizeHarnessID(string(spec.ID))] = cloneStringMap(spec.Env)
			}
		}
	}
	for _, ca := range cfg.CustomAgents {
		nid := model.NormalizeHarnessID(ca.ID)
		if len(ca.Env) == 0 {
			continue
		}
		base := agentEnvByID[nid]
		merged := make(map[string]string, len(base)+len(ca.Env))
		for k, v := range base {
			merged[k] = v
		}
		for k, v := range ca.Env {
			merged[k] = v
		}
		agentEnvByID[nid] = merged
	}

	out := cloneDiscoveredAgents(agents)
	byFP := make(map[string][]int)
	byBin := make(map[string][]int)

	for i := range out {
		nid := model.NormalizeHarnessID(out[i].ID)
		p, hasPolicy := cfg.HarnessPolicies[nid]

		fp := strings.TrimSpace(out[i].LoginEnvFingerprint)
		if fp == "" && hasPolicy && strings.TrimSpace(p.LoginEnvFingerprint) != "" {
			fp = strings.TrimSpace(p.LoginEnvFingerprint)
		}
		binKey := strings.TrimSpace(out[i].BinaryPath)
		if binKey == "" {
			binKey = strings.TrimSpace(out[i].Command)
		}
		if fp == "" && binKey != "" {
			env := agentEnvByID[nid]
			if strings.EqualFold(string(cfg.Harness.Kind), out[i].ID) && len(cfg.Harness.ExtraEnv) > 0 {
				merged := make(map[string]string, len(env)+len(cfg.Harness.ExtraEnv))
				for k, v := range env {
					merged[k] = v
				}
				for k, v := range cfg.Harness.ExtraEnv {
					merged[k] = v
				}
				env = merged
			}
			fp = acpclient.ComputeLoginEnvFingerprint(binKey, env)
		}
		out[i].LoginEnvFingerprint = fp
		if fp != "" {
			byFP[fp] = append(byFP[fp], i)
		}
		if binKey != "" {
			byBin[binKey] = append(byBin[binKey], i)
		}

		// Sync per-harness availability independently.
		if avail, availReason, ok := e.GetHarnessAvailability(nid); ok && avail != model.AvailabilityUnknown {
			out[i].Availability = avail
			out[i].AvailabilityReason = availReason
		} else if !out[i].Installed {
			out[i].Availability = model.AvailabilityNotInstalled
		} else if out[i].ProbeError != "" {
			st, reason := ClassifyDriverError(errors.New(out[i].ProbeError))
			out[i].Availability = st
			out[i].AvailabilityReason = reason
		} else if out[i].Probed {
			out[i].Availability = model.AvailabilityAvailable
		} else {
			out[i].Availability = model.AvailabilityUnknown
		}
	}

	for i := range out {
		fp := out[i].LoginEnvFingerprint
		peers := byFP[fp]
		if fp != "" && len(peers) > 1 {
			sharedWith := make([]string, 0, len(peers)-1)
			for _, idx := range peers {
				if idx != i {
					sharedWith = append(sharedWith, out[idx].ID)
				}
			}
			sort.Strings(sharedWith)
			out[i].LoginIsolation = model.LoginIsolationShared
			out[i].SharedLoginWith = sharedWith
			out[i].ClaimsSeparateAccount = false
			continue
		}

		binKey := strings.TrimSpace(out[i].BinaryPath)
		if binKey == "" {
			binKey = strings.TrimSpace(out[i].Command)
		}
		// Only claim isolated login when every peer sharing the same binary has been
		// probed with a non-empty, distinct login fingerprint (never against unprobed peers).
		sameBin := byBin[binKey]
		allSameBinProbed := len(sameBin) > 1
		for _, idx := range sameBin {
			if !out[idx].Probed || strings.TrimSpace(out[idx].LoginEnvFingerprint) == "" {
				allSameBinProbed = false
				break
			}
		}
		if out[i].Probed && fp != "" && allSameBinProbed {
			out[i].LoginIsolation = model.LoginIsolationIsolated
			out[i].SharedLoginWith = nil
			out[i].ClaimsSeparateAccount = true
		} else {
			out[i].LoginIsolation = model.LoginIsolationUnverified
			out[i].SharedLoginWith = nil
			out[i].ClaimsSeparateAccount = false
		}
	}

	return out
}

// EnforcePolicyRevocation immediately cancels affected in-flight turns, parks
// pending/retry items, and flags affected active segments so revoked combinations
// receive ZERO new requests (including handoff summaries) (V2-59).
func (e *Engine) EnforcePolicyRevocation(harnessID string) {
	normID := model.NormalizeHarnessID(harnessID)
	cfg := e.getConfig()

	// 1. Check main segment & main foreground turn.
	if strings.EqualFold(string(cfg.Harness.Kind), normID) {
		var seg model.SegmentState
		if e.store != nil {
			seg, _ = e.store.GetSegmentState()
		}
		checkModel := firstNonEmptyString(seg.ActualModel, seg.Model, cfg.Harness.Model)
		dec := e.EvaluateModelInvocation(normID, checkModel, model.CallPurposeMainChat, nil, seg.SegmentID, "", nil)
		if !dec.Allowed {
			// Unconditionally bump driverEpoch and revoke attempt credentials OUTSIDE
			// acpMu.TryLock() so an active deliverTurn sitting between NewSession and Prompt
			// is fenced off and CANNOT send a Prompt to the revoked model (V2-59).
			newEpoch := e.driverEpoch.Add(1)
			if seg.SegmentID != "" && e.auth != nil {
				e.auth.RevokeAttempt(seg.SegmentID, "")
			}
			e.cancelTurnForOlderEpoch(newEpoch)
			e.cancelCurrentTurn()
			if e.acpMu.TryLock() {
				if e.acpClient != nil {
					_ = e.closeACPClientLocked()
				}
				e.acpMu.Unlock()
			}
			if e.store != nil {
				_, _ = e.updateSegmentState(func(st *model.SegmentState) {
					st.DriverEpoch = newEpoch
					st.ACPSessionID = ""
					st.ModelVerificationStatus = model.VerifyStatusPolicyBlocked
					st.ModelVerificationReason = dec.Reason
					st.WaitingReason = dec.Reason
				})
				_, _ = e.store.ParkPendingMatching(isInferenceQueueItem, dec.Reason)
			}
		}
		// Also cancel any in-flight background dream if autonomous/dream usage was revoked
		// even when main manual chat remains allowed (V2-59).
		dreamDec := e.EvaluateModelInvocation(normID, checkModel, model.CallPurposeDream, nil, "", "", nil)
		if !dreamDec.Allowed {
			e.cancelActiveDream()
		}
	}

	// 2. Check all active DAG segment slots (branch/*, task/*, dream).
	if e.store != nil {
		if nodes, err := e.store.ListSegmentNodes(); err == nil {
			for _, node := range nodes {
				if node.IsTerminal() {
					continue
				}
				nh := model.NormalizeHarnessID(string(firstNonEmptyHarness(node.ActualHarness, node.Harness, cfg.Harness.Kind)))
				if nh != normID {
					continue
				}
				nm := firstNonEmptyString(node.ActualModel, node.Model, cfg.Harness.Model)
				purpose := segmentTurnPurpose(node)
				dec := e.EvaluateModelInvocation(nh, nm, purpose, node.ModelAuthGrant, node.SegmentID, node.TaskID, nil)
				if !dec.Allowed {
					if e.auth != nil {
						e.auth.RevokeAttempt(node.SegmentID, "")
					}
					_, _ = e.cancelSegmentSlotTurn(node.SegmentID)
					_ = e.closeSegmentSlot(node.SegmentID)
					_, _ = e.store.UpdateSegmentModelStateAtomic(node.SegmentID, storage.SegmentModelStatePatch{
						ModelVerificationStatus: model.VerifyStatusPolicyBlocked,
						ModelVerificationReason: dec.Reason,
						WaitingReason:           dec.Reason,
					})
				}
			}
		}
	}
	e.emitStatusChanged()
}

func effectiveSegmentModelGrant(node model.SegmentNode) *model.SegmentModelGrant {
	if node.ModelAuthGrant == nil || node.ModelAuthGrant.Revoked {
		return nil
	}
	if node.ModelAuthGrant.OneShot && node.TurnCount > 0 {
		return nil
	}
	return node.ModelAuthGrant
}

func segmentTurnPurpose(node model.SegmentNode) model.ModelCallPurpose {
	switch node.Role {
	case model.SegmentRoleMain:
		return model.CallPurposeMainChat
	case model.SegmentRoleBranch:
		return model.CallPurposeBranchChat
	case model.SegmentRoleDream:
		return model.CallPurposeDream
	case model.SegmentRoleTask:
		if node.TurnCount == 0 && node.ModelAuthGrant != nil && node.ModelAuthGrant.OneShot && !node.ModelAuthGrant.Revoked {
			return model.CallPurposeExplicitOneShotFork
		}
		return model.CallPurposeAutonomousFork
	default:
		return model.CallPurposeAutonomousFork
	}
}

// --- Harness & Policy Management Actions ---

// ListHarnessSummaries returns the unified view of all local harness instances
// with login isolation, availability, effective per-model permissions, and affected branches.
func (e *Engine) ListHarnessSummaries() []model.HarnessSummaryView {
	cfg := e.getConfig()
	agents := e.RecomputeLoginIsolation(e.listAgents())

	affected := make(map[string][]string)
	if e.store != nil {
		if branches, err := e.store.ListBranches(); err == nil {
			for _, br := range branches {
				h := model.NormalizeHarnessID(string(cfg.Harness.Kind))
				if br.HeadSegmentID != "" {
					if node, ok, nErr := e.store.GetSegmentNode(br.HeadSegmentID); nErr == nil && ok {
						if nh := firstNonEmptyHarness(node.ActualHarness, node.Harness); nh != "" {
							h = model.NormalizeHarnessID(string(nh))
						}
					}
				}
				if h != "" && !slices.Contains(affected[h], br.Ref) {
					affected[h] = append(affected[h], br.Ref)
				}
			}
		}
	}

	out := make([]model.HarnessSummaryView, 0, len(agents))
	seen := make(map[string]bool, len(agents))
	for _, ag := range agents {
		nid := model.NormalizeHarnessID(ag.ID)
		seen[nid] = true
		p, ok := cfg.HarnessPolicies[nid]
		if !ok {
			p = model.DefaultHarnessPolicy(nid)
		}
		p.LoginEnvFingerprint = ag.LoginEnvFingerprint
		p.LoginIsolation = ag.LoginIsolation
		p.SharedLoginWith = slices.Clone(ag.SharedLoginWith)
		p.ClaimsSeparateAccount = ag.ClaimsSeparateAccount
		p.Availability = ag.Availability
		p.AvailabilityReason = ag.AvailabilityReason

		modelIDs := collectHarnessModelIDs(p, ag.Models)
		effModels := make([]model.EffectiveModelPermission, 0, len(modelIDs))
		for _, mid := range modelIDs {
			effModels = append(effModels, model.EvaluateEffectiveModelPermission(p, mid))
		}
		branches := affected[nid]
		sort.Strings(branches)
		out = append(out, model.HarnessSummaryView{
			ID:                    ag.ID,
			Name:                  ag.Name,
			Command:               ag.Command,
			Args:                  cloneStrings(ag.Args),
			Installed:             ag.Installed,
			BinaryPath:            ag.BinaryPath,
			Custom:                ag.Custom,
			Probed:                ag.Probed,
			ProbeError:            ag.ProbeError,
			LoginEnvFingerprint:   ag.LoginEnvFingerprint,
			LoginIsolation:        ag.LoginIsolation,
			SharedLoginWith:       slices.Clone(ag.SharedLoginWith),
			ClaimsSeparateAccount: ag.ClaimsSeparateAccount,
			Availability:          ag.Availability,
			AvailabilityReason:    ag.AvailabilityReason,
			AvailabilityUpdatedAt: p.AvailabilityUpdatedAt,
			Policy:                p,
			Models:                effModels,
			AffectedBranches:      branches,
		})
	}

	// Include any configured HarnessPolicies whose harness ID is not currently in discovered agents.
	extraIDs := make([]string, 0)
	for nid := range cfg.HarnessPolicies {
		if !seen[nid] {
			extraIDs = append(extraIDs, nid)
		}
	}
	sort.Strings(extraIDs)
	for _, nid := range extraIDs {
		p := model.CloneHarnessPolicy(cfg.HarnessPolicies[nid])
		modelIDs := collectHarnessModelIDs(p, nil)
		effModels := make([]model.EffectiveModelPermission, 0, len(modelIDs))
		for _, mid := range modelIDs {
			effModels = append(effModels, model.EvaluateEffectiveModelPermission(p, mid))
		}
		out = append(out, model.HarnessSummaryView{
			ID:                    p.HarnessID,
			Name:                  p.HarnessID,
			Installed:             false,
			LoginEnvFingerprint:   p.LoginEnvFingerprint,
			LoginIsolation:        p.LoginIsolation,
			SharedLoginWith:       slices.Clone(p.SharedLoginWith),
			ClaimsSeparateAccount: p.ClaimsSeparateAccount,
			Availability:          p.Availability,
			AvailabilityReason:    p.AvailabilityReason,
			AvailabilityUpdatedAt: p.AvailabilityUpdatedAt,
			Policy:                p,
			Models:                effModels,
			AffectedBranches:      affected[nid],
		})
	}

	return out
}

func collectHarnessModelIDs(policy model.HarnessPolicy, discovered []model.ModelOption) []string {
	set := make(map[string]struct{}, len(policy.Models)+len(discovered))
	for mid := range policy.Models {
		if mid != "" && !strings.EqualFold(mid, acpclient.DefaultModelID) {
			set[mid] = struct{}{}
		}
	}
	for _, opt := range discovered {
		mid := strings.TrimSpace(opt.ID)
		if mid != "" && !strings.EqualFold(mid, acpclient.DefaultModelID) {
			set[mid] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for mid := range set {
		out = append(out, mid)
	}
	sort.Strings(out)
	return out
}

// ProbeHarnessSync synchronously probes harnessID, syncs discovered models into
// its policy without dropping rules for missing models, and updates availability.
func (e *Engine) ProbeHarnessSync(ctx context.Context, harnessID string) (model.HarnessProbeResponse, error) {
	if e.standalone {
		return model.HarnessProbeResponse{}, ErrStandaloneInference
	}
	id := strings.TrimSpace(harnessID)
	if id == "" {
		return model.HarnessProbeResponse{}, errors.New("core: harness id is required")
	}
	e.refreshAgents()

	cfg := e.getConfig()
	probeCfg := model.HarnessConfig{Kind: model.HarnessKind(id)}
	if strings.EqualFold(string(cfg.Harness.Kind), id) {
		probeCfg.Command = cloneStrings(cfg.Harness.Command)
		probeCfg.ExtraEnv = cloneStringMap(cfg.Harness.ExtraEnv)
		probeCfg.MagpieURL = cfg.Harness.MagpieURL
		probeCfg.MagpieKeyEnv = cfg.Harness.MagpieKeyEnv
	}

	probeCtx, cancel := context.WithTimeout(ctx, defaultAgentProbeTimeout)
	defer cancel()

	res, err := e.probeAgent(probeCtx, acpclient.StartOptions{
		Config:       probeCfg,
		CustomAgents: cfg.CustomAgents,
		AgentsDir:    cfg.AgentsDir(),
	})
	if err != nil {
		st, reason := ClassifyDriverError(err)
		e.RecordHarnessAvailability(id, st, reason)
		e.agentsMu.Lock()
		for i := range e.agents {
			if strings.EqualFold(e.agents[i].ID, id) {
				e.agents[i].Probed = false
				e.agents[i].ProbeError = err.Error()
				e.agents[i].Availability = st
				e.agents[i].AvailabilityReason = reason
				break
			}
		}
		updatedAgents := e.RecomputeLoginIsolation(e.agents)
		e.agents = updatedAgents
		e.agentsMu.Unlock()
		e.emitAgentsUpdated(updatedAgents)
		return model.HarnessProbeResponse{}, err
	}

	newlyDisc, redisc := e.SyncDiscoveredModelsToPolicy(id, res)
	e.agentsMu.Lock()
	for i := range e.agents {
		if strings.EqualFold(e.agents[i].ID, id) {
			e.agents[i].Probed = true
			e.agents[i].ProbeError = ""
			if len(res.Models) > 0 {
				e.agents[i].Models = cloneModelOptions(res.Models)
			}
			e.agents[i].Efforts = cloneStrings(res.Efforts)
			e.agents[i].Modes = cloneStrings(res.Modes)
			e.agents[i].CurrentModel = res.CurrentModel
			e.agents[i].CurrentEffort = res.CurrentEffort
			if res.LoginEnvFingerprint != "" {
				e.agents[i].LoginEnvFingerprint = res.LoginEnvFingerprint
			}
			e.agents[i].Availability = model.AvailabilityAvailable
			e.agents[i].AvailabilityReason = ""
			break
		}
	}
	updatedAgents := e.RecomputeLoginIsolation(e.agents)
	e.agents = updatedAgents
	e.agentsMu.Unlock()
	e.emitAgentsUpdated(updatedAgents)

	var summary model.HarnessSummaryView
	for _, s := range e.ListHarnessSummaries() {
		if strings.EqualFold(s.ID, id) {
			summary = s
			break
		}
	}
	return model.HarnessProbeResponse{
		Harness:         summary,
		NewlyDiscovered: newlyDisc,
		Rediscovered:    redisc,
	}, nil
}

func isOwnerCaller(standalone bool, caller model.CallerIdentity) bool {
	if caller.Kind == model.CallerOwnerClient {
		return true
	}
	return !standalone && caller.Kind == model.CallerLocalCLI
}

func policyWidensPermissions(before, after model.HarnessPolicy) bool {
	// Check mode widening.
	modeRank := func(m model.ModelPolicyMode) int {
		switch m {
		case model.PolicyModeAllowlist:
			return 0
		case model.PolicyModeDenylist:
			return 1
		default:
			return 2
		}
	}
	if modeRank(after.Mode) > modeRank(before.Mode) {
		return true
	}
	if !before.DefaultAllowAutonomous && after.DefaultAllowAutonomous {
		return true
	}
	if before.AllowPaid != nil && !*before.AllowPaid && (after.AllowPaid == nil || *after.AllowPaid) {
		return true
	}
	// Harness-level data-scope widening: clearing AllowedDataScopes or adding new scopes
	// that were not previously permitted widens data-destination authorization.
	if len(before.AllowedDataScopes) > 0 {
		if len(after.AllowedDataScopes) == 0 {
			return true
		}
		for _, scope := range after.AllowedDataScopes {
			if !slices.Contains(before.AllowedDataScopes, scope) {
				return true
			}
		}
	} else if len(after.AllowedDataScopes) > 0 {
		// Adding explicit data scopes on a previously unlabelled harness widens eligibility
		// for requests specifying RequiredDataScope.
		return true
	}

	keys := make(map[string]struct{}, len(before.Models)+len(after.Models))
	for k := range before.Models {
		keys[k] = struct{}{}
	}
	for k := range after.Models {
		keys[k] = struct{}{}
	}
	for mid := range keys {
		bEff := model.EvaluateEffectiveModelPermission(before, mid)
		aEff := model.EvaluateEffectiveModelPermission(after, mid)
		if (!bEff.AllowUse && aEff.AllowUse) || (!bEff.AllowAutonomous && aEff.AllowAutonomous) {
			return true
		}
		bRule := before.Models[mid]
		aRule := after.Models[mid]
		// Flipping Paid: true -> false relaxes cost restrictions.
		if bRule.Paid && !aRule.Paid {
			return true
		}
		// Mutating or clearing a model's declared DataScope can bypass data-scope limits.
		if bRule.DataScope != aRule.DataScope {
			return true
		}
		// Clearing or adding any per-model AllowedDataScopes widens data-scope matching.
		if len(bRule.AllowedDataScopes) > 0 && len(aRule.AllowedDataScopes) == 0 {
			return true
		}
		for _, scope := range aRule.AllowedDataScopes {
			if !slices.Contains(bRule.AllowedDataScopes, scope) {
				return true
			}
		}
	}
	return false
}

// UpdateHarnessPolicy updates per-harness model permissions, enforces owner-only
// permission widening, previews mode switches on dry_run, and triggers immediate
// revocation enforcement when permissions tighten (V2-57, V2-58, V2-59).
func (e *Engine) UpdateHarnessPolicy(
	caller model.CallerIdentity,
	harnessID string,
	req model.HarnessPolicySetRequest,
) (any, *ActionExecError) {
	id := strings.TrimSpace(harnessID)
	if id == "" {
		id = strings.TrimSpace(req.HarnessID)
	}
	normID := model.NormalizeHarnessID(id)
	if normID == "" {
		return nil, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "harness_id is required"}
	}

	e.configWriteMu.Lock()
	if req.ExpectedVersion != nil && *req.ExpectedVersion != e.ConfigVersion() {
		curVer := e.ConfigVersion()
		e.configWriteMu.Unlock()
		return nil, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "version_conflict",
			Message: fmt.Sprintf("config version conflict: expected v%d, current v%d", *req.ExpectedVersion, curVer),
		}
	}

	cfg := e.getConfig()
	before, hadPolicy := cfg.HarnessPolicies[normID]
	if !hadPolicy {
		before = model.DefaultHarnessPolicy(normID)
	}
	next := model.CloneHarnessPolicy(before)
	if next.Models == nil {
		next.Models = make(map[string]model.ModelPermissionRule)
	}

	var modeDiff *model.PolicyModeSwitchDiff
	if req.Mode != nil {
		if !req.Mode.IsValid() {
			e.configWriteMu.Unlock()
			return nil, &ActionExecError{
				Status:  http.StatusBadRequest,
				Code:    "invalid_policy_mode",
				Message: fmt.Sprintf("invalid policy mode %q (want allow_all, denylist, or allowlist)", *req.Mode),
			}
		}
		if req.DryRun {
			_, diff := model.PreviewPolicyModeSwitch(next, *req.Mode)
			e.configWriteMu.Unlock()
			return diff, nil
		}
		if *req.Mode != next.Mode && len(next.Models) > 0 && len(req.Models) == 0 {
			switched, diff := model.PreviewPolicyModeSwitch(next, *req.Mode)
			next = switched
			modeDiff = &diff
		} else {
			next.Mode = *req.Mode
		}
	}
	if req.DefaultAllowAutonomous != nil {
		next.DefaultAllowAutonomous = *req.DefaultAllowAutonomous
	}
	if req.AllowPaid != nil {
		v := *req.AllowPaid
		next.AllowPaid = &v
	}
	if req.ClearAllowedDataScopes {
		next.AllowedDataScopes = nil
	} else if req.AllowedDataScopes != nil {
		cleaned := make([]string, 0, len(req.AllowedDataScopes))
		for _, s := range req.AllowedDataScopes {
			if t := strings.TrimSpace(s); t != "" && !slices.Contains(cleaned, t) {
				cleaned = append(cleaned, t)
			}
		}
		next.AllowedDataScopes = cleaned
	}

	now := e.now().UTC()
	for rawMid, patch := range req.Models {
		mid := strings.TrimSpace(rawMid)
		if mid == "" {
			continue
		}
		rule, exists := next.Models[mid]
		if !exists {
			rule = model.ModelPermissionRule{ModelID: mid}
		}
		if patch.AllowUse != nil {
			v := *patch.AllowUse
			rule.AllowUse = &v
			if !v {
				f := false
				rule.AllowAutonomous = &f
			}
		}
		if patch.AllowAutonomous != nil {
			v := *patch.AllowAutonomous
			if v {
				// Cannot enable autonomous calling for a model that is not allowed for use.
				temp := model.CloneHarnessPolicy(next)
				temp.Models[mid] = rule
				if !model.EvaluateEffectiveModelPermission(temp, mid).AllowUse {
					e.configWriteMu.Unlock()
					return nil, &ActionExecError{
						Status:  http.StatusBadRequest,
						Code:    "invalid_policy",
						Message: fmt.Sprintf("cannot enable allow_autonomous on model %q while allow_use is false", mid),
					}
				}
			}
			rule.AllowAutonomous = &v
		}
		if patch.Paid != nil {
			rule.Paid = *patch.Paid
		}
		if patch.DataScope != nil {
			rule.DataScope = strings.TrimSpace(*patch.DataScope)
		}
		if patch.AllowedDataScopes != nil {
			rule.AllowedDataScopes = slices.Clone(patch.AllowedDataScopes)
		}
		rule.UpdatedAt = now
		next.Models[mid] = rule
	}
	next.UpdatedAt = now

	if !isOwnerCaller(e.standalone, caller) && policyWidensPermissions(before, next) {
		e.configWriteMu.Unlock()
		return nil, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "owner_approval_required",
			Message: "widening harness/model permissions requires explicit owner authorization",
		}
	}

	if req.DryRun {
		e.configWriteMu.Unlock()
		return map[string]any{"harness_id": normID, "policy": next, "dry_run": true}, nil
	}

	updatedCfg := cloneAppConfig(cfg)
	if updatedCfg.HarnessPolicies == nil {
		updatedCfg.HarnessPolicies = make(map[string]model.HarnessPolicy)
	}
	updatedCfg.HarnessPolicies[normID] = next

	if err := e.applyConfigUpdateWithMeta(updatedCfg, caller.SourceLabel(), "immediate", "harness_policy_updated", []string{"harness_policies." + normID}, 0); err != nil {
		e.configWriteMu.Unlock()
		return nil, &ActionExecError{Status: http.StatusInternalServerError, Code: "config_error", Message: err.Error()}
	}
	ver := e.ConfigVersion()
	e.configWriteMu.Unlock()

	// Immediately enforce any tightened or revoked permissions across main and active segments (V2-59).
	e.EnforcePolicyRevocation(normID)

	// Resume parked items if main's model is now newly permitted!
	if strings.EqualFold(string(updatedCfg.Harness.Kind), normID) && e.store != nil {
		dec := e.EvaluateModelInvocation(normID, updatedCfg.Harness.Model, model.CallPurposeMainChat, nil, "", "", nil)
		if dec.Allowed {
			_, _ = e.updateSegmentState(func(st *model.SegmentState) {
				if st.ModelVerificationStatus == model.VerifyStatusPolicyBlocked {
					st.ModelVerificationStatus = model.VerifyStatusPending
					st.ModelVerificationReason = ""
					st.WaitingReason = ""
				}
			})
			_, _ = e.NotifyDriverAvailable()
		}
	}

	resp := map[string]any{
		"harness_id": normID,
		"policy":     next,
		"version":    ver,
	}
	if modeDiff != nil {
		resp["mode_switch_diff"] = modeDiff
	}
	return resp, nil
}

// UpdateModelPolicy updates a single model's permission rule on harnessID.
func (e *Engine) UpdateModelPolicy(
	caller model.CallerIdentity,
	harnessID string,
	modelID string,
	req model.ModelPolicySetRequest,
) (any, *ActionExecError) {
	hid := strings.TrimSpace(harnessID)
	if hid == "" {
		hid = strings.TrimSpace(req.HarnessID)
	}
	mid := strings.TrimSpace(modelID)
	if mid == "" {
		mid = strings.TrimSpace(req.ModelID)
	}
	if hid == "" || mid == "" {
		return nil, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "harness_id and model_id are required"}
	}
	return e.UpdateHarnessPolicy(caller, hid, model.HarnessPolicySetRequest{
		HarnessID:       hid,
		ExpectedVersion: req.ExpectedVersion,
		Models: map[string]model.ModelPolicyPatch{
			mid: {
				AllowUse:          req.AllowUse,
				AllowAutonomous:   req.AllowAutonomous,
				Paid:              req.Paid,
				DataScope:         req.DataScope,
				AllowedDataScopes: req.AllowedDataScopes,
			},
		},
	})
}

// RollbackConfig rolls non-secret settings back to a prior sanitized revision,
// creates a brand-new monotonic version, and re-verifies against CURRENT policies
// so revoked permissions or credentials are NEVER restored (operations.md §3, V2-43).
func (e *Engine) RollbackConfig(caller model.CallerIdentity, req model.ConfigRollbackRequest) (model.ConfigView, *ActionExecError) {
	if req.TargetVersion <= 0 {
		return model.ConfigView{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "target_version must be >= 1"}
	}

	e.configWriteMu.Lock()
	curVer := e.ConfigVersion()
	if req.ExpectedVersion != nil && *req.ExpectedVersion != curVer {
		e.configWriteMu.Unlock()
		return model.ConfigView{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "version_conflict",
			Message: fmt.Sprintf("config version conflict: expected v%d, current v%d", *req.ExpectedVersion, curVer),
		}
	}

	var target *model.ConfigRevision
	for _, rev := range e.ConfigHistory() {
		if rev.Version == req.TargetVersion {
			cp := rev
			target = &cp
			break
		}
	}
	if target == nil {
		e.configWriteMu.Unlock()
		return model.ConfigView{}, &ActionExecError{
			Status:  http.StatusNotFound,
			Code:    "not_found",
			Message: fmt.Sprintf("config revision v%d not found", req.TargetVersion),
		}
	}

	// Re-check target revision's (harness, model) against CURRENT policy.
	// Rollback MUST NEVER restore revoked model permissions or revoked credentials!
	dec := e.EvaluateModelInvocation(string(target.Config.Harness), target.Config.Model, model.CallPurposeMainChat, nil, "", "", nil)
	if !dec.Allowed {
		e.configWriteMu.Unlock()
		return model.ConfigView{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "rollback_policy_denied",
			Message: fmt.Sprintf("cannot rollback to v%d: %s (rollback never restores revoked permissions)", target.Version, dec.Reason),
		}
	}

	current := e.getConfig()
	next := cloneAppConfig(current)
	// Restore non-secret configuration fields ONLY; keep current HarnessPolicies and secret ExtraEnv/CustomAgents intact!
	next.Theme = target.Config.Theme
	next.Address = target.Config.Address
	next.Persona = target.Config.Persona
	next.FontSize = target.Config.FontSize
	next.FontFamily = target.Config.FontFamily
	next.ShowThought = target.Config.ShowThought
	next.SystemNotifications = target.Config.SystemNotifications
	next.EnableDeepUI = target.Config.EnableDeepUI
	next.WorkspaceDir = target.Config.WorkspaceDir
	next.Harness.Kind = target.Config.Harness
	next.Harness.Model = target.Config.Model
	next.Harness.Effort = target.Config.Effort

	changedFields, effective := diffConfigFields(current, next)
	if err := e.applyConfigUpdateWithMeta(next, caller.SourceLabel(), effective, "config_rollback", changedFields, target.Version); err != nil {
		e.configWriteMu.Unlock()
		return model.ConfigView{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "config_error", Message: err.Error()}
	}
	e.configWriteMu.Unlock()
	return e.BuildConfigView("main"), nil
}

// ResetConfig resets specified configuration keys back to defaults while
// preserving current policies and secrets, and re-verifying model permissions.
func (e *Engine) ResetConfig(caller model.CallerIdentity, req model.ConfigResetRequest) (model.ConfigView, *ActionExecError) {
	if len(req.Keys) == 0 {
		return model.ConfigView{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "at least one config key is required"}
	}

	e.configWriteMu.Lock()
	curVer := e.ConfigVersion()
	if req.ExpectedVersion != nil && *req.ExpectedVersion != curVer {
		e.configWriteMu.Unlock()
		return model.ConfigView{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "version_conflict",
			Message: fmt.Sprintf("config version conflict: expected v%d, current v%d", *req.ExpectedVersion, curVer),
		}
	}

	current := e.getConfig()
	def := model.DefaultConfig(current.DataDir)
	next := cloneAppConfig(current)

	for _, rawKey := range req.Keys {
		switch strings.ToLower(strings.TrimSpace(rawKey)) {
		case "theme":
			next.Theme = def.Theme
		case "font_size":
			next.FontSize = def.FontSize
		case "font_family":
			next.FontFamily = def.FontFamily
		case "address":
			next.Address = def.Address
		case "persona":
			next.Persona = def.Persona
		case "show_thought":
			next.ShowThought = def.ShowThought
		case "system_notifications":
			next.SystemNotifications = def.SystemNotifications
		case "enable_deep_ui":
			next.EnableDeepUI = def.EnableDeepUI
		case "harness":
			next.Harness.Kind = def.Harness.Kind
		case "model":
			next.Harness.Model = def.Harness.Model
		case "effort":
			next.Harness.Effort = def.Harness.Effort
		default:
			e.configWriteMu.Unlock()
			return model.ConfigView{}, &ActionExecError{
				Status:  http.StatusBadRequest,
				Code:    "invalid_config_key",
				Message: fmt.Sprintf("config key %q cannot be reset", rawKey),
			}
		}
	}

	dec := e.EvaluateModelInvocation(string(next.Harness.Kind), next.Harness.Model, model.CallPurposeMainChat, nil, "", "", nil)
	if !dec.Allowed {
		e.configWriteMu.Unlock()
		return model.ConfigView{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "model_policy_denied",
			Message: dec.Reason,
		}
	}

	changedFields, effective := diffConfigFields(current, next)
	if len(changedFields) == 0 {
		e.configWriteMu.Unlock()
		return e.BuildConfigView("main"), nil
	}
	if err := e.applyConfigUpdateWithMeta(next, caller.SourceLabel(), effective, "config_reset", changedFields, 0); err != nil {
		e.configWriteMu.Unlock()
		return model.ConfigView{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "config_error", Message: err.Error()}
	}
	e.configWriteMu.Unlock()
	return e.BuildConfigView("main"), nil
}

func diffConfigFields(oldCfg, newCfg model.AppConfig) ([]string, string) {
	var changed []string
	effective := "immediate"
	if oldCfg.Theme != newCfg.Theme {
		changed = append(changed, "theme")
	}
	if oldCfg.FontSize != newCfg.FontSize {
		changed = append(changed, "font_size")
	}
	if oldCfg.FontFamily != newCfg.FontFamily {
		changed = append(changed, "font_family")
	}
	if oldCfg.Address != newCfg.Address {
		changed = append(changed, "address")
	}
	if oldCfg.Persona != newCfg.Persona {
		changed = append(changed, "persona")
		effective = "next_segment"
	}
	if oldCfg.ShowThought != newCfg.ShowThought {
		changed = append(changed, "show_thought")
	}
	if oldCfg.SystemNotifications != newCfg.SystemNotifications {
		changed = append(changed, "system_notifications")
	}
	if oldCfg.EnableDeepUI != newCfg.EnableDeepUI {
		changed = append(changed, "enable_deep_ui")
	}
	if oldCfg.Harness.Effort != newCfg.Harness.Effort {
		changed = append(changed, "effort")
		if effective == "immediate" {
			effective = "next_turn"
		}
	}
	if oldCfg.Harness.Kind != newCfg.Harness.Kind {
		changed = append(changed, "harness")
		effective = "next_segment"
	}
	if oldCfg.Harness.Model != newCfg.Harness.Model {
		changed = append(changed, "model")
		effective = "next_segment"
	}
	if oldCfg.WorkspaceDir != newCfg.WorkspaceDir {
		changed = append(changed, "workspace_dir")
		effective = "next_segment"
	}
	if !reflect.DeepEqual(oldCfg.HarnessPolicies, newCfg.HarnessPolicies) {
		changed = append(changed, "harness_policies")
	}
	if !reflect.DeepEqual(oldCfg.CustomAgents, newCfg.CustomAgents) {
		changed = append(changed, "custom_agents")
	}
	return changed, effective
}

// --- Unified Action & HTTP IPC Dispatch for P2-08 ---

func (e *Engine) executeHarnessPolicyAction(
	ctx context.Context,
	caller model.CallerIdentity,
	req model.ActionInvokeRequest,
	targetID string,
) (model.ActionInvokeResponse, *ActionExecError) {
	source := caller.SourceLabel()
	switch req.Action {
	case model.ActionConfigList:
		return model.ActionInvokeResponse{
			ID:     req.ID,
			Action: req.Action,
			Source: source,
			Data:   model.BuiltinConfigFieldSpecs(),
		}, nil

	case model.ActionConfigDescribe:
		var p struct {
			Key string `json:"key"`
		}
		_ = decodeRawParams(req.Params, &p, false)
		return model.ActionInvokeResponse{
			ID:     req.ID,
			Action: req.Action,
			Source: source,
			Data:   e.BuildConfigDescribe(p.Key),
		}, nil

	case model.ActionConfigReset:
		var in model.ConfigResetRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if in.ExpectedVersion == nil && req.ExpectedVersion != nil {
			v := *req.ExpectedVersion
			in.ExpectedVersion = &v
		}
		view, execErr := e.ResetConfig(caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{
			ID: req.ID, Action: req.Action, Source: source, Changed: true, Effective: "applied", Data: view,
		}, nil

	case model.ActionConfigHistory:
		return model.ActionInvokeResponse{
			ID:     req.ID,
			Action: req.Action,
			Source: source,
			Data:   e.ConfigHistory(),
		}, nil

	case model.ActionConfigRollback:
		var in model.ConfigRollbackRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if in.ExpectedVersion == nil && req.ExpectedVersion != nil {
			v := *req.ExpectedVersion
			in.ExpectedVersion = &v
		}
		view, execErr := e.RollbackConfig(caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{
			ID: req.ID, Action: req.Action, Source: source, Changed: true, Effective: "rolled_back", Data: view,
		}, nil

	case model.ActionHarnessList:
		return model.ActionInvokeResponse{
			ID:     req.ID,
			Action: req.Action,
			Source: source,
			Data:   e.ListHarnessSummaries(),
		}, nil

	case model.ActionHarnessStatus:
		var p struct {
			BranchRef string `json:"branch_ref"`
		}
		_ = decodeRawParams(req.Params, &p, false)
		return model.ActionInvokeResponse{
			ID:     req.ID,
			Action: req.Action,
			Source: source,
			Data:   e.GetHarnessStatus(p.BranchRef),
		}, nil

	case model.ActionHarnessProbe:
		hid := strings.TrimSpace(targetID)
		if hid == "" {
			var p struct {
				HarnessID string `json:"harness_id"`
			}
			_ = decodeRawParams(req.Params, &p, false)
			hid = strings.TrimSpace(p.HarnessID)
		}
		res, err := e.ProbeHarnessSync(ctx, hid)
		if err != nil {
			status := http.StatusBadRequest
			code := "probe_failed"
			if errors.Is(err, ErrStandaloneInference) {
				status = http.StatusNotFound
				code = "unavailable_in_standalone"
			}
			return model.ActionInvokeResponse{}, &ActionExecError{Status: status, Code: code, Message: err.Error()}
		}
		return model.ActionInvokeResponse{
			ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res,
		}, nil

	case model.ActionHarnessPolicyGet:
		hid := strings.TrimSpace(targetID)
		if hid == "" {
			var p struct {
				HarnessID string `json:"harness_id"`
			}
			_ = decodeRawParams(req.Params, &p, false)
			hid = strings.TrimSpace(p.HarnessID)
		}
		if hid == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "harness_id is required"}
		}
		for _, s := range e.ListHarnessSummaries() {
			if strings.EqualFold(s.ID, hid) {
				return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: s}, nil
			}
		}
		p, ok := e.GetHarnessPolicy(hid)
		if !ok {
			p = model.DefaultHarnessPolicy(hid)
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: p}, nil

	case model.ActionHarnessPolicySet:
		var in model.HarnessPolicySetRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if in.HarnessID == "" {
			in.HarnessID = targetID
		}
		if in.ExpectedVersion == nil && req.ExpectedVersion != nil {
			v := *req.ExpectedVersion
			in.ExpectedVersion = &v
		}
		res, execErr := e.UpdateHarnessPolicy(caller, in.HarnessID, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{
			ID: req.ID, Action: req.Action, Source: source, Changed: !in.DryRun, Effective: "immediate", Data: res,
		}, nil

	case model.ActionModelPolicySet:
		var in model.ModelPolicySetRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if in.HarnessID == "" {
			in.HarnessID = targetID
		}
		if in.ExpectedVersion == nil && req.ExpectedVersion != nil {
			v := *req.ExpectedVersion
			in.ExpectedVersion = &v
		}
		res, execErr := e.UpdateModelPolicy(caller, in.HarnessID, in.ModelID, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{
			ID: req.ID, Action: req.Action, Source: source, Changed: true, Effective: "immediate", Data: res,
		}, nil

	default:
		return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "unknown_action", Message: string(req.Action)}
	}
}

func (e *Engine) registerHarnessPolicyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/config/schema", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionConfigList, "", nil, http.StatusOK, true)
	}))
	mux.HandleFunc("GET /v1/config/describe", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionConfigDescribe, "", map[string]string{
			"key": strings.TrimSpace(r.URL.Query().Get("key")),
		}, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/config/reset", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionConfigReset, "", raw, http.StatusOK, false)
	}))
	mux.HandleFunc("GET /v1/config/history", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionConfigHistory, "", nil, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/config/rollback", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionConfigRollback, "", raw, http.StatusOK, false)
	}))
	mux.HandleFunc("GET /v1/harnesses", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionHarnessList, "", nil, http.StatusOK, true)
	}))
	mux.HandleFunc("GET /v1/harness/status", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionHarnessStatus, "", map[string]string{
			"branch_ref": strings.TrimSpace(r.URL.Query().Get("branch")),
		}, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/harnesses/{id}/probe", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionHarnessProbe, r.PathValue("id"), nil, http.StatusOK, true)
	}))
	mux.HandleFunc("GET /v1/harnesses/{id}/policy", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionHarnessPolicyGet, r.PathValue("id"), nil, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/harnesses/{id}/policy", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionHarnessPolicySet, r.PathValue("id"), raw, http.StatusOK, false)
	}))
	mux.HandleFunc("POST /v1/harnesses/{id}/models/{model_id}/policy", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		var req model.ModelPolicySetRequest
		if err := decodeIPCJSON(r, &req); err != nil {
			writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		req.HarnessID = r.PathValue("id")
		req.ModelID = r.PathValue("model_id")
		e.invokeHTTPAction(w, r, caller, model.ActionModelPolicySet, req.HarnessID, req, http.StatusOK, false)
	}))
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func firstNonEmptyHarness(vals ...model.HarnessKind) model.HarnessKind {
	for _, v := range vals {
		if strings.TrimSpace(string(v)) != "" {
			return v
		}
	}
	return ""
}
