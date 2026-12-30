package model

import (
	"slices"
	"sort"
	"strings"
	"time"
)

// RedactedSecretValue replaces secret environment values in sanitized config
// snapshots, events, revision history, and CLI output (V2-43).
const RedactedSecretValue = "[REDACTED]"

// ModelPolicyMode defines the per-harness model permission mode (D120, V2-57).
type ModelPolicyMode string

const (
	PolicyModeAllowAll  ModelPolicyMode = "allow_all"
	PolicyModeDenylist  ModelPolicyMode = "denylist"
	PolicyModeAllowlist ModelPolicyMode = "allowlist"
)

// IsValid reports whether m is a recognized harness model policy mode.
func (m ModelPolicyMode) IsValid() bool {
	return m == PolicyModeAllowAll || m == PolicyModeDenylist || m == PolicyModeAllowlist
}

// LoginIsolationStatus describes whether a local harness instance has a verified
// independent login environment vs sharing a login environment with another alias (V2-50).
type LoginIsolationStatus string

const (
	LoginIsolationUnverified LoginIsolationStatus = "unverified"
	LoginIsolationShared     LoginIsolationStatus = "shared"
	LoginIsolationIsolated   LoginIsolationStatus = "isolated"
)

// HarnessAvailabilityStatus captures the last observed runtime availability of a
// local harness instance (V2-50, V2-51).
type HarnessAvailabilityStatus string

const (
	AvailabilityUnknown         HarnessAvailabilityStatus = "unknown"
	AvailabilityAvailable       HarnessAvailabilityStatus = "available"
	AvailabilityNotInstalled    HarnessAvailabilityStatus = "not_installed"
	AvailabilityUnauthenticated HarnessAvailabilityStatus = "unauthenticated"
	AvailabilityUnreachable     HarnessAvailabilityStatus = "unreachable"
	AvailabilityQuotaExhausted  HarnessAvailabilityStatus = "quota_exhausted"
	AvailabilityPolicyBlocked   HarnessAvailabilityStatus = "policy_blocked"
)

// ModelCallPurpose classifies why a model invocation is being authorized (V2-58, V2-59).
type ModelCallPurpose string

const (
	CallPurposeMainChat            ModelCallPurpose = "main_chat"
	CallPurposeBranchChat          ModelCallPurpose = "branch_chat"
	CallPurposeExplicitOneShotFork ModelCallPurpose = "explicit_one_shot_fork"
	CallPurposeAutonomousFork      ModelCallPurpose = "autonomous_fork"
	CallPurposeAutonomousTakeover  ModelCallPurpose = "autonomous_takeover"
	CallPurposeDream               ModelCallPurpose = "dream"
	CallPurposeReviewAnalysis      ModelCallPurpose = "review_analysis"
	CallPurposeReminder            ModelCallPurpose = "reminder"
	CallPurposeHandoffSummary      ModelCallPurpose = "handoff_summary"
)

// RequiresAutonomous reports whether the invocation purpose is autonomous and
// therefore requires both allow_use and allow_autonomous (V2-58).
func (p ModelCallPurpose) RequiresAutonomous() bool {
	switch p {
	case CallPurposeAutonomousFork, CallPurposeAutonomousTakeover, CallPurposeDream, CallPurposeReviewAnalysis, CallPurposeReminder:
		return true
	default:
		return false
	}
}

// Model verification status constants recorded on SegmentState and SegmentNode (V2-59).
const (
	VerifyStatusPending       = "pending"
	VerifyStatusVerified      = "verified"
	VerifyStatusUnverified    = "unverified"
	VerifyStatusMismatch      = "mismatch"
	VerifyStatusPolicyBlocked = "policy_blocked"
)

// ModelPermissionRule persists per-model permission and metadata keyed strictly by
// (harness_instance_id, real_model_id). Temporary catalog disappearance sets
// PresentInCatalog=false without erasing saved rules (V2-57).
type ModelPermissionRule struct {
	ModelID           string    `json:"model_id"`
	DisplayName       string    `json:"display_name,omitempty"`
	AllowUse          *bool     `json:"allow_use,omitempty"`
	AllowAutonomous   *bool     `json:"allow_autonomous,omitempty"`
	Paid              bool      `json:"paid,omitempty"`
	DataScope         string    `json:"data_scope,omitempty"`
	AllowedDataScopes []string  `json:"allowed_data_scopes,omitempty"`
	PresentInCatalog  bool      `json:"present_in_catalog"`
	FirstSeenAt       time.Time `json:"first_seen_at,omitempty"`
	LastSeenAt        time.Time `json:"last_seen_at,omitempty"`
	UpdatedAt         time.Time `json:"updated_at,omitempty"`
}

// HarnessPolicy stores per-harness model permissions, login isolation metadata,
// and independently tracked runtime availability (V2-50, V2-51, V2-57, V2-58).
type HarnessPolicy struct {
	HarnessID              string                         `json:"harness_id"`
	Mode                   ModelPolicyMode                `json:"mode"`
	DefaultAllowAutonomous bool                           `json:"default_allow_autonomous,omitempty"`
	AllowPaid              *bool                          `json:"allow_paid,omitempty"`
	AllowedDataScopes      []string                       `json:"allowed_data_scopes,omitempty"`
	Models                 map[string]ModelPermissionRule `json:"models,omitempty"`
	LoginEnvFingerprint    string                         `json:"login_env_fingerprint,omitempty"`
	LoginIsolation         LoginIsolationStatus           `json:"login_isolation,omitempty"`
	SharedLoginWith        []string                       `json:"shared_login_with,omitempty"`
	ClaimsSeparateAccount  bool                           `json:"claims_separate_account"`
	Availability           HarnessAvailabilityStatus      `json:"availability,omitempty"`
	AvailabilityReason     string                         `json:"availability_reason,omitempty"`
	AvailabilityUpdatedAt  time.Time                      `json:"availability_updated_at,omitempty"`
	UpdatedAt              time.Time                      `json:"updated_at,omitempty"`
}

// DefaultHarnessPolicy returns the clean baseline policy for a local harness instance.
// Newly discovered allowed models default to manual-only (DefaultAllowAutonomous=false).
func DefaultHarnessPolicy(harnessID string) HarnessPolicy {
	return HarnessPolicy{
		HarnessID:              NormalizeHarnessID(harnessID),
		Mode:                   PolicyModeAllowAll,
		DefaultAllowAutonomous: false,
		Models:                 make(map[string]ModelPermissionRule),
		LoginIsolation:         LoginIsolationUnverified,
		ClaimsSeparateAccount:  false,
		Availability:           AvailabilityUnknown,
	}
}

// NormalizeHarnessID canonicalizes a local harness instance identifier.
func NormalizeHarnessID(id string) string {
	return strings.ToLower(strings.TrimSpace(id))
}

// CloneHarnessPolicy returns a deep copy of p.
func CloneHarnessPolicy(p HarnessPolicy) HarnessPolicy {
	out := p
	out.AllowedDataScopes = nil
	if len(p.AllowedDataScopes) > 0 {
		out.AllowedDataScopes = slices.Clone(p.AllowedDataScopes)
	}
	out.SharedLoginWith = nil
	if len(p.SharedLoginWith) > 0 {
		out.SharedLoginWith = slices.Clone(p.SharedLoginWith)
	}
	if p.AllowPaid != nil {
		v := *p.AllowPaid
		out.AllowPaid = &v
	}
	out.Models = nil
	if p.Models != nil {
		out.Models = make(map[string]ModelPermissionRule, len(p.Models))
		for k, r := range p.Models {
			rc := r
			if r.AllowUse != nil {
				v := *r.AllowUse
				rc.AllowUse = &v
			}
			if r.AllowAutonomous != nil {
				v := *r.AllowAutonomous
				rc.AllowAutonomous = &v
			}
			rc.AllowedDataScopes = nil
			if len(r.AllowedDataScopes) > 0 {
				rc.AllowedDataScopes = slices.Clone(r.AllowedDataScopes)
			}
			out.Models[k] = rc
		}
	}
	return out
}

// CloneHarnessPolicies returns a deep copy of a harness policy map.
func CloneHarnessPolicies(in map[string]HarnessPolicy) map[string]HarnessPolicy {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]HarnessPolicy, len(in))
	for k, v := range in {
		out[k] = CloneHarnessPolicy(v)
	}
	return out
}

// HasRestrictions reports whether p imposes any model allowlist, denylist,
// paid-usage restriction, or data-scope restriction that requires verifying
// the exact actual model ID rather than accepting an unresolved "default" sentinel.
func (p HarnessPolicy) HasRestrictions() bool {
	if p.Mode == PolicyModeAllowlist || p.Mode == PolicyModeDenylist {
		return true
	}
	if p.AllowPaid != nil && !*p.AllowPaid {
		return true
	}
	if len(p.AllowedDataScopes) > 0 {
		return true
	}
	for _, r := range p.Models {
		if r.AllowUse != nil && !*r.AllowUse {
			return true
		}
		if r.AllowAutonomous != nil && !*r.AllowAutonomous {
			return true
		}
		if r.Paid || r.DataScope != "" || len(r.AllowedDataScopes) > 0 {
			return true
		}
	}
	return false
}

// EffectiveModelPermission resolves the effective manual & autonomous permission
// for one real model ID under a harness policy (V2-57, V2-58).
type EffectiveModelPermission struct {
	HarnessID        string `json:"harness_id"`
	ModelID          string `json:"model_id"`
	DisplayName      string `json:"display_name,omitempty"`
	AllowUse         bool   `json:"allow_use"`
	AllowAutonomous  bool   `json:"allow_autonomous"`
	ExplicitRule     bool   `json:"explicit_rule"`
	PresentInCatalog bool   `json:"present_in_catalog"`
	Paid             bool   `json:"paid,omitempty"`
	DataScope        string `json:"data_scope,omitempty"`
	DeniedReason     string `json:"denied_reason,omitempty"`
}

// EvaluateEffectiveModelPermission computes the exact effective permission for
// realModelID under policy. Matching is strictly by exact real model ID on this
// harness instance; display names and other harnesses are never substituted.
func EvaluateEffectiveModelPermission(policy HarnessPolicy, realModelID string) EffectiveModelPermission {
	mid := strings.TrimSpace(realModelID)
	mode := policy.Mode
	if mode == "" {
		mode = PolicyModeAllowAll
	}
	rule, hasRule := policy.Models[mid]
	eff := EffectiveModelPermission{
		HarnessID:        NormalizeHarnessID(policy.HarnessID),
		ModelID:          mid,
		DisplayName:      rule.DisplayName,
		ExplicitRule:     hasRule && (rule.AllowUse != nil || rule.AllowAutonomous != nil),
		PresentInCatalog: rule.PresentInCatalog,
		Paid:             rule.Paid,
		DataScope:        rule.DataScope,
	}

	// Determine effective AllowUse.
	switch mode {
	case PolicyModeAllowlist:
		if hasRule && rule.AllowUse != nil && *rule.AllowUse {
			eff.AllowUse = true
		} else {
			eff.AllowUse = false
			eff.DeniedReason = "not in harness allowlist"
		}
	case PolicyModeDenylist:
		if hasRule && rule.AllowUse != nil && !*rule.AllowUse {
			eff.AllowUse = false
			eff.DeniedReason = "explicitly denied in harness denylist"
		} else {
			eff.AllowUse = true
		}
	default: // PolicyModeAllowAll
		if hasRule && rule.AllowUse != nil && !*rule.AllowUse {
			eff.AllowUse = false
			eff.DeniedReason = "explicitly disabled for this harness"
		} else {
			eff.AllowUse = true
		}
	}

	// Effective AllowAutonomous can ONLY be true when AllowUse is true.
	if !eff.AllowUse {
		eff.AllowAutonomous = false
	} else if hasRule && rule.AllowAutonomous != nil {
		eff.AllowAutonomous = *rule.AllowAutonomous
	} else {
		eff.AllowAutonomous = policy.DefaultAllowAutonomous
	}

	if eff.AllowUse && !eff.AllowAutonomous && eff.DeniedReason == "" {
		eff.DeniedReason = "manual-only (allow_autonomous is false)"
	}
	return eff
}

// SyncPolicyCatalog merges a newly probed model catalog into policy without
// deleting rules for temporarily missing models (V2-57). Returns the updated
// policy, newly discovered model IDs, and rediscovered (previously missing) IDs.
func SyncPolicyCatalog(policy HarnessPolicy, models []ModelOption, now time.Time) (HarnessPolicy, []string, []string) {
	out := CloneHarnessPolicy(policy)
	if out.Mode == "" {
		out.Mode = PolicyModeAllowAll
	}
	if out.Models == nil {
		out.Models = make(map[string]ModelPermissionRule)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	seen := make(map[string]bool, len(models))
	var newlyDiscovered []string
	var rediscovered []string

	for _, opt := range models {
		mid := strings.TrimSpace(opt.ID)
		if mid == "" || strings.EqualFold(mid, "default") {
			continue
		}
		seen[mid] = true
		existing, ok := out.Models[mid]
		if !ok {
			newlyDiscovered = append(newlyDiscovered, mid)
			out.Models[mid] = ModelPermissionRule{
				ModelID:          mid,
				DisplayName:      strings.TrimSpace(opt.Name),
				PresentInCatalog: true,
				FirstSeenAt:      now,
				LastSeenAt:       now,
				UpdatedAt:        now,
			}
		} else {
			if !existing.PresentInCatalog {
				rediscovered = append(rediscovered, mid)
			}
			if name := strings.TrimSpace(opt.Name); name != "" {
				existing.DisplayName = name
			}
			existing.PresentInCatalog = true
			if existing.FirstSeenAt.IsZero() {
				existing.FirstSeenAt = now
			}
			existing.LastSeenAt = now
			out.Models[mid] = existing
		}
	}

	// Mark missing models PresentInCatalog=false while preserving all saved rules!
	for mid, rule := range out.Models {
		if !seen[mid] {
			rule.PresentInCatalog = false
			out.Models[mid] = rule
		}
	}

	out.UpdatedAt = now
	sort.Strings(newlyDiscovered)
	sort.Strings(rediscovered)
	return out, newlyDiscovered, rediscovered
}

// PolicyModeDiffItem summarizes a single model's effective permission change or preservation.
type PolicyModeDiffItem struct {
	ModelID          string `json:"model_id"`
	BeforeAllowUse   bool   `json:"before_allow_use"`
	AfterAllowUse    bool   `json:"after_allow_use"`
	BeforeAutonomous bool   `json:"before_autonomous"`
	AfterAutonomous  bool   `json:"after_autonomous"`
	Preserved        bool   `json:"preserved"`
}

// PolicyModeSwitchDiff previews the effect of switching a harness's policy mode
// while preserving effective selections for known models (handoff.md §1).
type PolicyModeSwitchDiff struct {
	HarnessID          string               `json:"harness_id"`
	FromMode           ModelPolicyMode      `json:"from_mode"`
	ToMode             ModelPolicyMode      `json:"to_mode"`
	NewModelsDefaultTo string               `json:"new_models_default_to"`
	Items              []PolicyModeDiffItem `json:"items,omitempty"`
}

// PreviewPolicyModeSwitch computes the before/after diff when changing policy.Mode
// to targetMode while preserving known models' effective AllowUse selections.
func PreviewPolicyModeSwitch(policy HarnessPolicy, targetMode ModelPolicyMode) (HarnessPolicy, PolicyModeSwitchDiff) {
	fromMode := policy.Mode
	if fromMode == "" {
		fromMode = PolicyModeAllowAll
	}
	next := CloneHarnessPolicy(policy)
	if next.Models == nil {
		next.Models = make(map[string]ModelPermissionRule)
	}

	keys := make([]string, 0, len(next.Models))
	for k := range next.Models {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// Capture effective choices before mode change so known models keep their effective AllowUse.
	before := make(map[string]EffectiveModelPermission, len(keys))
	for _, mid := range keys {
		before[mid] = EvaluateEffectiveModelPermission(policy, mid)
	}

	next.Mode = targetMode
	for _, mid := range keys {
		rule := next.Models[mid]
		prev := before[mid]
		// Explicitly materialize the previous effective choice when the new mode default differs.
		switch targetMode {
		case PolicyModeAllowlist:
			v := prev.AllowUse
			rule.AllowUse = &v
		case PolicyModeDenylist:
			if !prev.AllowUse {
				v := false
				rule.AllowUse = &v
			} else {
				rule.AllowUse = nil
			}
		case PolicyModeAllowAll:
			if !prev.AllowUse {
				v := false
				rule.AllowUse = &v
			} else {
				rule.AllowUse = nil
			}
		}
		next.Models[mid] = rule
	}

	items := make([]PolicyModeDiffItem, 0, len(keys))
	for _, mid := range keys {
		prev := before[mid]
		after := EvaluateEffectiveModelPermission(next, mid)
		items = append(items, PolicyModeDiffItem{
			ModelID:          mid,
			BeforeAllowUse:   prev.AllowUse,
			AfterAllowUse:    after.AllowUse,
			BeforeAutonomous: prev.AllowAutonomous,
			AfterAutonomous:  after.AllowAutonomous,
			Preserved:        prev.AllowUse == after.AllowUse && prev.AllowAutonomous == after.AllowAutonomous,
		})
	}

	newDefault := "allow_use"
	if targetMode == PolicyModeAllowlist {
		newDefault = "deny_until_approved"
	}
	return next, PolicyModeSwitchDiff{
		HarnessID:          NormalizeHarnessID(policy.HarnessID),
		FromMode:           fromMode,
		ToMode:             targetMode,
		NewModelsDefaultTo: newDefault,
		Items:              items,
	}
}

// ModelInvocationConstraints captures hard per-request cost and data-destination limits (V2-54, V2-58).
type ModelInvocationConstraints struct {
	ForbidPaid        bool   `json:"forbid_paid,omitempty"`
	RequiredDataScope string `json:"required_data_scope,omitempty"`
}

// SegmentModelGrant binds a master's explicit one-shot manual model grant strictly
// to one (SegmentID, TaskID, Harness, Model) so child forks, handbacks, or task
// switches can never inherit or widen it (V2-58).
type SegmentModelGrant struct {
	SegmentID string      `json:"segment_id,omitempty"`
	TaskID    string      `json:"task_id,omitempty"`
	Harness   HarnessKind `json:"harness"`
	Model     string      `json:"model"`
	OneShot   bool        `json:"one_shot"`
	GrantedBy string      `json:"granted_by,omitempty"`
	GrantedAt time.Time   `json:"granted_at,omitempty"`
	Revoked   bool        `json:"revoked,omitempty"`
}

// Matches reports whether the one-shot grant matches the exact segment, task, harness, and model.
func (g *SegmentModelGrant) Matches(segID, taskID string, harness HarnessKind, modelID string) bool {
	if g == nil || g.Revoked || !g.OneShot {
		return false
	}
	if strings.TrimSpace(g.SegmentID) != strings.TrimSpace(segID) {
		return false
	}
	if strings.TrimSpace(g.TaskID) != strings.TrimSpace(taskID) {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(string(g.Harness)), strings.TrimSpace(string(harness))) {
		return false
	}
	return strings.TrimSpace(g.Model) == strings.TrimSpace(modelID)
}

// ModelPolicyDecision captures the result of Core's unified pre-dispatch policy gate.
type ModelPolicyDecision struct {
	Allowed          bool                     `json:"allowed"`
	Code             string                   `json:"code,omitempty"`
	Reason           string                   `json:"reason,omitempty"`
	HarnessID        string                   `json:"harness_id"`
	ModelID          string                   `json:"model_id"`
	Purpose          ModelCallPurpose         `json:"purpose"`
	Effective        EffectiveModelPermission `json:"effective"`
	UsedOneShotGrant bool                     `json:"used_one_shot_grant,omitempty"`
}

// HarnessSelectionView distinguishes saved, pending, and actual/effective runtime selections (V2-43, V2-59).
type HarnessSelectionView struct {
	Harness            HarnessKind `json:"harness"`
	Model              string      `json:"model,omitempty"`
	Effort             string      `json:"effort,omitempty"`
	VerificationStatus string      `json:"verification_status,omitempty"`
	VerificationReason string      `json:"verification_reason,omitempty"`
	EffectiveTiming    string      `json:"effective_timing,omitempty"`
}

// SecretStatusView reports that a sensitive configuration key is present without exposing its value (V2-43).
type SecretStatusView struct {
	Scope      string `json:"scope"` // "harness.extra_env", "custom_agent:<id>.env", "harness.magpie_key_env"
	Key        string `json:"key"`
	Configured bool   `json:"configured"`
	Redacted   bool   `json:"redacted"`
}

// RedactedCustomAgentView exposes a custom agent's non-secret metadata only (V2-43).
type RedactedCustomAgentView struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Command string   `json:"command"`
	Args    []string `json:"args,omitempty"`
	EnvKeys []string `json:"env_keys,omitempty"`
}

// SanitizeAppConfig returns a deep copy of cfg with every secret env value replaced by
// RedactedSecretValue so secrets never enter snapshots, events, history, or logs (V2-43).
func SanitizeAppConfig(cfg AppConfig) AppConfig {
	out := cfg
	if len(cfg.Harness.Command) > 0 {
		out.Harness.Command = slices.Clone(cfg.Harness.Command)
	}
	if len(cfg.Harness.ExtraEnv) > 0 {
		out.Harness.ExtraEnv = make(map[string]string, len(cfg.Harness.ExtraEnv))
		for k := range cfg.Harness.ExtraEnv {
			out.Harness.ExtraEnv[k] = RedactedSecretValue
		}
	}
	if len(cfg.CustomAgents) > 0 {
		out.CustomAgents = make([]CustomAgentConfig, len(cfg.CustomAgents))
		for i, ca := range cfg.CustomAgents {
			cp := ca
			cp.Args = slices.Clone(ca.Args)
			if len(ca.Env) > 0 {
				cp.Env = make(map[string]string, len(ca.Env))
				for k := range ca.Env {
					cp.Env[k] = RedactedSecretValue
				}
			}
			out.CustomAgents[i] = cp
		}
	}
	out.HarnessPolicies = CloneHarnessPolicies(cfg.HarnessPolicies)
	return out
}

// RestoreRedactedSecrets preserves existing plaintext env values whenever an incoming
// config update carries RedactedSecretValue placeholders from a sanitized snapshot.
func RestoreRedactedSecrets(next, existing AppConfig) AppConfig {
	if len(next.Harness.ExtraEnv) > 0 && len(existing.Harness.ExtraEnv) > 0 {
		restored := make(map[string]string, len(next.Harness.ExtraEnv))
		for k, v := range next.Harness.ExtraEnv {
			if v == RedactedSecretValue {
				if prev, ok := existing.Harness.ExtraEnv[k]; ok {
					restored[k] = prev
					continue
				}
			}
			restored[k] = v
		}
		next.Harness.ExtraEnv = restored
	}
	if len(next.CustomAgents) > 0 && len(existing.CustomAgents) > 0 {
		prevByID := make(map[string]CustomAgentConfig, len(existing.CustomAgents))
		for _, ca := range existing.CustomAgents {
			prevByID[strings.ToLower(strings.TrimSpace(ca.ID))] = ca
		}
		for i := range next.CustomAgents {
			ca := &next.CustomAgents[i]
			if len(ca.Env) == 0 {
				continue
			}
			prev, ok := prevByID[strings.ToLower(strings.TrimSpace(ca.ID))]
			if !ok || len(prev.Env) == 0 {
				continue
			}
			restored := make(map[string]string, len(ca.Env))
			for k, v := range ca.Env {
				if v == RedactedSecretValue {
					if pv, exists := prev.Env[k]; exists {
						restored[k] = pv
						continue
					}
				}
				restored[k] = v
			}
			ca.Env = restored
		}
	}
	return next
}

// --- Self-Describing Config Schema, History, and Rollback DTOs (operations.md §3, V2-43) ---

// ConfigFieldSpec describes one managed configuration setting shared by CLI and Settings App.
type ConfigFieldSpec struct {
	Key             string   `json:"key"`
	Label           string   `json:"label"`
	Description     string   `json:"description"`
	Type            string   `json:"type"` // string | int | bool | map_secret
	Default         any      `json:"default,omitempty"`
	AllowedValues   []string `json:"allowed_values,omitempty"`
	Min             *int     `json:"min,omitempty"`
	Max             *int     `json:"max,omitempty"`
	Dependencies    []string `json:"dependencies,omitempty"`
	Sensitive       bool     `json:"sensitive"`
	Readable        bool     `json:"readable"`
	AllowedOps      []string `json:"allowed_ops"`
	EffectiveTiming string   `json:"effective_timing"` // immediate | next_turn | next_segment | restart
}

// BuiltinConfigFieldSpecs returns the authoritative self-describing setting catalog.
func BuiltinConfigFieldSpecs() []ConfigFieldSpec {
	minFont := MinFontSize
	maxFont := MaxFontSize
	return []ConfigFieldSpec{
		{
			Key: "theme", Label: "Theme", Description: "UI color theme",
			Type: "string", Default: "system", AllowedValues: []string{"system", "light", "dark"},
			Sensitive: false, Readable: true, AllowedOps: []string{"get", "set", "reset"}, EffectiveTiming: "immediate",
		},
		{
			Key: "font_size", Label: "Font Size", Description: "Base UI font size in pixels",
			Type: "int", Default: DefaultFontSize, Min: &minFont, Max: &maxFont,
			Sensitive: false, Readable: true, AllowedOps: []string{"get", "set", "reset"}, EffectiveTiming: "immediate",
		},
		{
			Key: "font_family", Label: "Font Family", Description: "Custom UI font family override",
			Type: "string", Default: "",
			Sensitive: false, Readable: true, AllowedOps: []string{"get", "set", "reset"}, EffectiveTiming: "immediate",
		},
		{
			Key: "address", Label: "Master Address", Description: "How Dot addresses the master",
			Type: "string", Default: DefaultAddress,
			Sensitive: false, Readable: true, AllowedOps: []string{"get", "set", "reset"}, EffectiveTiming: "immediate",
		},
		{
			Key: "persona", Label: "Persona", Description: "Custom Dorothy persona prompt",
			Type: "string", Default: "",
			Sensitive: false, Readable: true, AllowedOps: []string{"get", "set", "reset"}, EffectiveTiming: "next_segment",
		},
		{
			Key: "show_thought", Label: "Show Thought", Description: "Display reasoning thoughts in chat stream",
			Type: "bool", Default: true,
			Sensitive: false, Readable: true, AllowedOps: []string{"get", "set", "reset"}, EffectiveTiming: "immediate",
		},
		{
			Key: "system_notifications", Label: "System Notifications", Description: "Enable OS notifications for reminders and completions",
			Type: "bool", Default: true,
			Sensitive: false, Readable: true, AllowedOps: []string{"get", "set", "reset"}, EffectiveTiming: "immediate",
		},
		{
			Key: "enable_deep_ui", Label: "Enable Deep UI", Description: "Allow structured Deep View rendering",
			Type: "bool", Default: true,
			Sensitive: false, Readable: true, AllowedOps: []string{"get", "set", "reset"}, EffectiveTiming: "immediate",
		},
		{
			Key: "harness", Label: "Main Harness", Description: "Local ACP CLI harness for the main branch",
			Type: "string", Default: string(HarnessClaude),
			Sensitive: false, Readable: true, AllowedOps: []string{"get", "set", "reset"}, EffectiveTiming: "next_segment",
		},
		{
			Key: "model", Label: "Main Model", Description: "Real model ID on the selected main harness (verified before prompt)",
			Type: "string", Default: "", Dependencies: []string{"harness"},
			Sensitive: false, Readable: true, AllowedOps: []string{"get", "set", "reset"}, EffectiveTiming: "next_segment",
		},
		{
			Key: "effort", Label: "Reasoning Effort", Description: "Reasoning effort applied on the next turn without cancelling in-flight turns",
			Type: "string", Default: "low", Dependencies: []string{"harness", "model"},
			Sensitive: false, Readable: true, AllowedOps: []string{"get", "set", "reset"}, EffectiveTiming: "next_turn",
		},
		{
			Key: "workspace_dir", Label: "Workspace Directory", Description: "Default local working directory for main turns",
			Type: "string", Default: "",
			Sensitive: false, Readable: true, AllowedOps: []string{"get", "set"}, EffectiveTiming: "next_segment",
		},
		{
			Key: "extra_env", Label: "Harness Secret Environment", Description: "Protected harness environment variables (values are never readable via CLI/events/history)",
			Type: "map_secret", Sensitive: true, Readable: false, AllowedOps: []string{"status"}, EffectiveTiming: "next_segment",
		},
		{
			Key: "custom_agents.env", Label: "Custom Agent Secret Environment", Description: "Protected per-custom-agent environment variables (values are never readable)",
			Type: "map_secret", Sensitive: true, Readable: false, AllowedOps: []string{"status"}, EffectiveTiming: "next_segment",
		},
	}
}

// ConfigDescribeResponse returns self-describing setting metadata plus live harness/model availability.
type ConfigDescribeResponse struct {
	Version   int64                `json:"version"`
	Fields    []ConfigFieldSpec    `json:"fields"`
	Harnesses []HarnessSummaryView `json:"harnesses,omitempty"`
}

// ConfigRevision records one immutable sanitized configuration revision for audit and rollback (V2-43).
type ConfigRevision struct {
	Version       int64      `json:"version"`
	Timestamp     time.Time  `json:"timestamp"`
	Source        string     `json:"source"`
	Effective     string     `json:"effective"`
	Reason        string     `json:"reason,omitempty"`
	ChangedFields []string   `json:"changed_fields,omitempty"`
	RolledBackTo  int64      `json:"rolled_back_to,omitempty"`
	Config        ConfigView `json:"config"`
}

// ConfigChangeMeta is attached to EventConfigChanged alongside sanitized Config (operations.md §1).
type ConfigChangeMeta struct {
	Version       int64    `json:"version"`
	ChangedFields []string `json:"changed_fields,omitempty"`
	Effective     string   `json:"effective"`
	Source        string   `json:"source"`
	OpID          string   `json:"op_id,omitempty"`
	Reason        string   `json:"reason,omitempty"`
}

// ConfigResetRequest resets one or more config keys to their defaults.
type ConfigResetRequest struct {
	Keys            []string `json:"keys"`
	ExpectedVersion *int64   `json:"expected_version,omitempty"`
}

// ConfigRollbackRequest rolls configuration back to a prior sanitized revision,
// producing a new monotonic version and re-checking current policies (V2-43).
type ConfigRollbackRequest struct {
	TargetVersion   int64  `json:"target_version"`
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
}

// --- Harness & Model Policy IPC DTOs ---

// HarnessPolicySetRequest updates a harness instance's model permission mode and/or rules.
type HarnessPolicySetRequest struct {
	HarnessID              string                      `json:"harness_id,omitempty"`
	Mode                   *ModelPolicyMode            `json:"mode,omitempty"`
	DefaultAllowAutonomous *bool                       `json:"default_allow_autonomous,omitempty"`
	AllowPaid              *bool                       `json:"allow_paid,omitempty"`
	AllowedDataScopes      []string                    `json:"allowed_data_scopes,omitempty"`
	ClearAllowedDataScopes bool                        `json:"clear_allowed_data_scopes,omitempty"`
	Models                 map[string]ModelPolicyPatch `json:"models,omitempty"`
	DryRun                 bool                        `json:"dry_run,omitempty"`
	ExpectedVersion        *int64                      `json:"expected_version,omitempty"`
}

// ModelPolicyPatch updates one model's rule under a specific harness instance.
type ModelPolicyPatch struct {
	AllowUse          *bool    `json:"allow_use,omitempty"`
	AllowAutonomous   *bool    `json:"allow_autonomous,omitempty"`
	Paid              *bool    `json:"paid,omitempty"`
	DataScope         *string  `json:"data_scope,omitempty"`
	AllowedDataScopes []string `json:"allowed_data_scopes,omitempty"`
}

// ModelPolicySetRequest targets a single (harness_id, model_id) rule update.
type ModelPolicySetRequest struct {
	HarnessID         string   `json:"harness_id,omitempty"`
	ModelID           string   `json:"model_id,omitempty"`
	AllowUse          *bool    `json:"allow_use,omitempty"`
	AllowAutonomous   *bool    `json:"allow_autonomous,omitempty"`
	Paid              *bool    `json:"paid,omitempty"`
	DataScope         *string  `json:"data_scope,omitempty"`
	AllowedDataScopes []string `json:"allowed_data_scopes,omitempty"`
	ExpectedVersion   *int64   `json:"expected_version,omitempty"`
}

// HarnessSummaryView combines local discovery, login isolation, availability,
// effective per-model permissions, and affected branches for one local harness instance.
type HarnessSummaryView struct {
	ID                    string                     `json:"id"`
	Name                  string                     `json:"name"`
	Command               string                     `json:"command"`
	Args                  []string                   `json:"args,omitempty"`
	Installed             bool                       `json:"installed"`
	BinaryPath            string                     `json:"binary_path,omitempty"`
	Custom                bool                       `json:"custom,omitempty"`
	Probed                bool                       `json:"probed,omitempty"`
	ProbeError            string                     `json:"probe_error,omitempty"`
	LoginEnvFingerprint   string                     `json:"login_env_fingerprint,omitempty"`
	LoginIsolation        LoginIsolationStatus       `json:"login_isolation"`
	SharedLoginWith       []string                   `json:"shared_login_with,omitempty"`
	ClaimsSeparateAccount bool                       `json:"claims_separate_account"`
	Availability          HarnessAvailabilityStatus  `json:"availability"`
	AvailabilityReason    string                     `json:"availability_reason,omitempty"`
	AvailabilityUpdatedAt time.Time                  `json:"availability_updated_at,omitempty"`
	Policy                HarnessPolicy              `json:"policy"`
	Models                []EffectiveModelPermission `json:"models,omitempty"`
	AffectedBranches      []string                   `json:"affected_branches,omitempty"`
}

// HarnessStatusResponse exposes saved, pending, and actual runtime selections for a branch (V2-43, V2-51, V2-59).
type HarnessStatusResponse struct {
	BranchRef           string                `json:"branch_ref"`
	SegmentID           string                `json:"segment_id,omitempty"`
	ConfigVersion       int64                 `json:"config_version"`
	Saved               HarnessSelectionView  `json:"saved"`
	Pending             *HarnessSelectionView `json:"pending,omitempty"`
	Actual              HarnessSelectionView  `json:"actual"`
	NeedsRotation       bool                  `json:"needs_rotation"`
	RotationReason      string                `json:"rotation_reason,omitempty"`
	WaitingReason       string                `json:"waiting_reason,omitempty"`
	UnverifiedIntents   int                   `json:"unverified_intents,omitempty"`
	AvailableHarnesses  []string              `json:"available_harnesses,omitempty"`
	AutoRoutingDisabled bool                  `json:"auto_routing_disabled"`
}

// HarnessProbeResponse reports the result of probing a harness and syncing its model catalog.
type HarnessProbeResponse struct {
	Harness         HarnessSummaryView `json:"harness"`
	NewlyDiscovered []string           `json:"newly_discovered,omitempty"`
	Rediscovered    []string           `json:"rediscovered,omitempty"`
}
