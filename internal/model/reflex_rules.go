package model

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// ReflexRuleStatus tracks the durable lifecycle state of a persistent reflex rule (P2-12, D138-D140).
type ReflexRuleStatus string

const (
	ReflexRuleDraft      ReflexRuleStatus = "draft"
	ReflexRuleEnabled    ReflexRuleStatus = "enabled"
	ReflexRulePaused     ReflexRuleStatus = "paused"
	ReflexRuleRevoked    ReflexRuleStatus = "revoked"
	ReflexRuleSuperseded ReflexRuleStatus = "superseded"
	ReflexRuleExpired    ReflexRuleStatus = "expired"
)

// ReflexCandidateStatus tracks the lifecycle of an isolated reflex candidate (V2-39).
type ReflexCandidateStatus string

const (
	ReflexCandidatePending  ReflexCandidateStatus = "pending"
	ReflexCandidatePromoted ReflexCandidateStatus = "promoted"
	ReflexCandidateRejected ReflexCandidateStatus = "rejected"
	ReflexCandidateArchived ReflexCandidateStatus = "archived"
)

// ReflexCandidateOrigin identifies where a reflex candidate was discovered.
type ReflexCandidateOrigin string

const (
	ReflexOriginRepeatedOp      ReflexCandidateOrigin = "repeated_operation"
	ReflexOriginDream           ReflexCandidateOrigin = "dream"
	ReflexOriginTemporaryReflex ReflexCandidateOrigin = "temporary_reflex"
	ReflexOriginManual          ReflexCandidateOrigin = "manual"
)

// ReflexGrantStatus tracks a durable owner-issued long-term authorization grant (V2-40, V2-77, V2-78).
type ReflexGrantStatus string

const (
	ReflexGrantActive  ReflexGrantStatus = "active"
	ReflexGrantRevoked ReflexGrantStatus = "revoked"
	ReflexGrantExpired ReflexGrantStatus = "expired"
)

// ReflexTriggerKind classifies how a persistent reflex rule is triggered.
type ReflexTriggerKind string

const (
	ReflexTriggerSchedule ReflexTriggerKind = "schedule"
	ReflexTriggerEvent    ReflexTriggerKind = "event"
	ReflexTriggerWebhook  ReflexTriggerKind = "webhook"
)

// ReflexConditionKind classifies deterministic condition evaluation before executing actions.
type ReflexConditionKind string

const (
	ReflexConditionAlways     ReflexConditionKind = ""
	ReflexConditionFieldMatch ReflexConditionKind = "field_match"
	ReflexConditionPRReady    ReflexConditionKind = "pr_ready"
)

// ReflexRuleRunStatus records the durable outcome of one persistent reflex rule firing.
type ReflexRuleRunStatus string

const (
	ReflexRuleRunRecorded          ReflexRuleRunStatus = "recorded"
	ReflexRuleRunSucceeded         ReflexRuleRunStatus = "succeeded"
	ReflexRuleRunSkipped           ReflexRuleRunStatus = "skipped"
	ReflexRuleRunBlockedAuth       ReflexRuleRunStatus = "blocked_auth"
	ReflexRuleRunBlockedConflict   ReflexRuleRunStatus = "blocked_conflict"
	ReflexRuleRunBlockedLoop       ReflexRuleRunStatus = "blocked_loop"
	ReflexRuleRunBlockedNeedsModel ReflexRuleRunStatus = "blocked_needs_model"
	ReflexRuleRunBlockedDependency ReflexRuleRunStatus = "blocked_dependency"
	ReflexRuleRunFailed            ReflexRuleRunStatus = "failed"
	ReflexRuleRunUnverified        ReflexRuleRunStatus = "unverified"
	ReflexRuleRunCancelled         ReflexRuleRunStatus = "cancelled"
)

// ReflexPendingJudgmentStatus tracks ambiguous events waiting for model interpretation (V2-41).
type ReflexPendingJudgmentStatus string

const (
	ReflexJudgmentPendingModel ReflexPendingJudgmentStatus = "pending_model"
	ReflexJudgmentQueued       ReflexPendingJudgmentStatus = "queued"
	ReflexJudgmentResolved     ReflexPendingJudgmentStatus = "resolved"
	ReflexJudgmentCancelled    ReflexPendingJudgmentStatus = "cancelled"
)

// ReflexAuthGrant is a durable, owner-issued long-term authorization record stored
// separately from rules so revoking or narrowing permissions takes effect immediately
// across all versions, rollbacks, and Core restarts (V2-40, V2-77, V2-78).
type ReflexAuthGrant struct {
	ID                string            `json:"id"`
	GrantedBy         string            `json:"granted_by"`
	SourceMsgID       string            `json:"source_msg_id,omitempty"`
	Basis             string            `json:"basis"`
	Workspace         string            `json:"workspace,omitempty"`
	AllowedWorkspaces []string          `json:"allowed_workspaces,omitempty"`
	AllowedActions    []ActionName      `json:"allowed_actions"`
	AllowedTargets    []string          `json:"allowed_targets,omitempty"`
	AllowNotify       bool              `json:"allow_notify"`
	AllowWrite        bool              `json:"allow_write"`
	Status            ReflexGrantStatus `json:"status"`
	ExpiresAt         *time.Time        `json:"expires_at,omitempty"`
	RevokedAt         *time.Time        `json:"revoked_at,omitempty"`
	RevokedReason     string            `json:"revoked_reason,omitempty"`
	CreatedAt         time.Time         `json:"created_at"`
	UpdatedAt         time.Time         `json:"updated_at"`
}

// IsActiveAt reports whether the grant is currently active and unexpired at now.
func (g ReflexAuthGrant) IsActiveAt(now time.Time) bool {
	if g.Status != ReflexGrantActive {
		return false
	}
	if g.ExpiresAt != nil && !g.ExpiresAt.IsZero() && !now.Before(*g.ExpiresAt) {
		return false
	}
	return true
}

// AllowsWorkspace checks whether ws is permitted by the grant's workspace restrictions.
func (g ReflexAuthGrant) AllowsWorkspace(ws string) bool {
	ws = strings.TrimSpace(ws)
	if len(g.AllowedWorkspaces) > 0 {
		return ws != "" && slices.Contains(g.AllowedWorkspaces, ws)
	}
	if gws := strings.TrimSpace(g.Workspace); gws != "" {
		return ws != "" && ws == gws
	}
	return true
}

// AllowsTarget checks whether target is permitted by the grant's target restrictions.
func (g ReflexAuthGrant) AllowsTarget(target string) bool {
	if len(g.AllowedTargets) == 0 {
		return true
	}
	target = strings.TrimSpace(target)
	return target != "" && slices.Contains(g.AllowedTargets, target)
}

// AllowsAction checks whether act is explicitly whitelisted in the grant.
func (g ReflexAuthGrant) AllowsAction(act ActionName) bool {
	return slices.Contains(g.AllowedActions, act)
}

// ReflexTriggerSpec defines when a persistent reflex rule fires.
type ReflexTriggerSpec struct {
	Kind         ReflexTriggerKind    `json:"kind"`
	CronExpr     string               `json:"cron_expr,omitempty"`
	Interval     string               `json:"interval,omitempty"`
	When         string               `json:"when,omitempty"`
	FireAt       *time.Time           `json:"fire_at,omitempty"`
	Timezone     string               `json:"timezone,omitempty"`
	MissedPolicy ReminderMissedPolicy `json:"missed_policy,omitempty"`
	EventType    string               `json:"event_type,omitempty"`
	Source       string               `json:"source,omitempty"`
	Filters      []ReflexFilter       `json:"filters,omitempty"`
	DedupFields  []string             `json:"dedup_fields,omitempty"`
}

// EffectiveCronExpr normalizes Interval shorthand into a P2-05 schedule cron expression.
func (t ReflexTriggerSpec) EffectiveCronExpr() string {
	if ce := strings.TrimSpace(t.CronExpr); ce != "" {
		return ce
	}
	if iv := strings.TrimSpace(t.Interval); iv != "" {
		if strings.HasPrefix(strings.ToLower(iv), "every ") {
			return iv
		}
		return "every " + iv
	}
	return ""
}

// ReflexScopeSpec explicitly binds fixed targets, relative time windows, and recipients
// when extracting a temporary reflex into a persistent rule (V2-77, V2-78).
type ReflexScopeSpec struct {
	Workspace      string       `json:"workspace,omitempty"`
	TargetObjects  []string     `json:"target_objects,omitempty"`
	RelativeWindow string       `json:"relative_window,omitempty"`
	Recipient      string       `json:"recipient,omitempty"`
	AllowedActions []ActionName `json:"allowed_actions,omitempty"`
}

// ReflexConditionSpec defines deterministic predicate or structured wait checks (V2-11, V2-38, V2-41).
type ReflexConditionSpec struct {
	Kind              ReflexConditionKind `json:"kind,omitempty"`
	Filters           []ReflexFilter      `json:"filters,omitempty"`
	Repo              string              `json:"repo,omitempty"`
	PRNumber          int                 `json:"pr_number,omitempty"`
	CurrentHeadSHA    string              `json:"current_head_sha,omitempty"`
	RequiredReviewers []string            `json:"required_reviewers,omitempty"`
	RequiredChecks    []string            `json:"required_checks,omitempty"`
	EscalateAmbiguous bool                `json:"escalate_ambiguous,omitempty"`
}

// ReflexNotificationSpec configures deterministic notification delivery without inference.
type ReflexNotificationSpec struct {
	Recipient     string         `json:"recipient,omitempty"`
	Title         string         `json:"title,omitempty"`
	Template      string         `json:"template,omitempty"`
	EmitEventType string         `json:"emit_event_type,omitempty"`
	EmitEventData map[string]any `json:"emit_event_data,omitempty"`
}

// ReflexExitCondition bounds how long or how many times a persistent rule may fire.
type ReflexExitCondition struct {
	MaxFires      int        `json:"max_fires,omitempty"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	FinishOnMatch bool       `json:"finish_on_match,omitempty"`
}

// ReflexWaitState persists structured wait progress (such as bound PR commit SHA,
// current approvals, and required check statuses) across restarts (V2-11, V2-38).
type ReflexWaitState struct {
	Repo           string            `json:"repo,omitempty"`
	PRNumber       int               `json:"pr_number,omitempty"`
	CurrentHeadSHA string            `json:"current_head_sha,omitempty"`
	CommitSeq      int64             `json:"commit_seq,omitempty"`
	Approvals      map[string]string `json:"approvals,omitempty"`
	Checks         map[string]string `json:"checks,omitempty"`
	MatchedHeadSHA string            `json:"matched_head_sha,omitempty"`
	Completed      bool              `json:"completed,omitempty"`
	LastEventAt    time.Time         `json:"last_event_at,omitempty"`
}

// ReflexProvenance links a candidate or rule back to its source history or temporary run (V2-39).
type ReflexProvenance struct {
	Kind       string    `json:"kind"` // history_msg, temp_reflex_run, dream_pass, repeated_op
	RefID      string    `json:"ref_id"`
	Summary    string    `json:"summary,omitempty"`
	RecordedAt time.Time `json:"recorded_at,omitempty"`
}

// ReflexTrialSample is a historical positive sample or negative counter-example used for dry-run verification (V2-39).
type ReflexTrialSample struct {
	ID               string        `json:"id"`
	Label            string        `json:"label,omitempty"`
	ExpectedMatch    bool          `json:"expected_match"`
	IsCounterExample bool          `json:"is_counter_example,omitempty"`
	Event            *ReflexEvent  `json:"event,omitempty"`
	Tasks            []ManagedTask `json:"tasks,omitempty"`
	Note             string        `json:"note,omitempty"`
}

// ReflexCandidate is stored in an isolated bucket outside the scheduler and event dispatcher
// so dream passes or restricted segments can propose candidates without ever executing them (V2-39, V2-78).
type ReflexCandidate struct {
	ID              string                  `json:"id"`
	Title           string                  `json:"title"`
	Summary         string                  `json:"summary"`
	Origin          ReflexCandidateOrigin   `json:"origin"`
	Status          ReflexCandidateStatus   `json:"status"`
	Provenance      []ReflexProvenance      `json:"provenance,omitempty"`
	NotAutomated    []string                `json:"not_automated,omitempty"`
	ProposedTrigger ReflexTriggerSpec       `json:"proposed_trigger"`
	Scope           ReflexScopeSpec         `json:"scope"`
	Plan            TemporaryReflexRequest  `json:"plan"`
	Condition       *ReflexConditionSpec    `json:"condition,omitempty"`
	Notification    *ReflexNotificationSpec `json:"notification,omitempty"`
	ExitCondition   ReflexExitCondition     `json:"exit_condition,omitempty"`
	Samples         []ReflexTrialSample     `json:"samples,omitempty"`
	RawScript       string                  `json:"raw_script,omitempty"`
	TempRef         string                  `json:"temp_ref,omitempty"`
	PromotedRuleID  string                  `json:"promoted_rule_id,omitempty"`
	CreatedBy       string                  `json:"created_by"`
	CreatedAt       time.Time               `json:"created_at"`
	UpdatedAt       time.Time               `json:"updated_at"`
}

// ReflexRuleVersion captures one immutable version of a persistent reflex rule (V2-40).
type ReflexRuleVersion struct {
	Version                int                     `json:"version"`
	Status                 ReflexRuleStatus        `json:"status"`
	Trigger                ReflexTriggerSpec       `json:"trigger"`
	Scope                  ReflexScopeSpec         `json:"scope"`
	Plan                   TemporaryReflexRequest  `json:"plan"`
	Condition              *ReflexConditionSpec    `json:"condition,omitempty"`
	Notification           *ReflexNotificationSpec `json:"notification,omitempty"`
	GrantID                string                  `json:"grant_id,omitempty"`
	ExitCondition          ReflexExitCondition     `json:"exit_condition,omitempty"`
	MaxConsecutiveTriggers int                     `json:"max_consecutive_triggers,omitempty"`
	ChangeReason           string                  `json:"change_reason,omitempty"`
	ChangedBy              string                  `json:"changed_by,omitempty"`
	RollbackFromVersion    int                     `json:"rollback_from_version,omitempty"`
	EffectiveFrom          time.Time               `json:"effective_from"`
	CreatedAt              time.Time               `json:"created_at"`
}

// ReflexAuditEntry provides an append-only audit trail for every lifecycle change on a rule (V2-40).
type ReflexAuditEntry struct {
	Timestamp  time.Time        `json:"timestamp"`
	Actor      string           `json:"actor"`
	Action     string           `json:"action"`
	Version    int              `json:"version"`
	FromStatus ReflexRuleStatus `json:"from_status,omitempty"`
	ToStatus   ReflexRuleStatus `json:"to_status,omitempty"`
	Reason     string           `json:"reason,omitempty"`
	Detail     string           `json:"detail,omitempty"`
}

// ReflexRule is a versioned persistent reflex rule managed by Core (P2-12).
type ReflexRule struct {
	ID                     string                  `json:"id"`
	Name                   string                  `json:"name"`
	Description            string                  `json:"description,omitempty"`
	Status                 ReflexRuleStatus        `json:"status"`
	Version                int                     `json:"version"`
	Trigger                ReflexTriggerSpec       `json:"trigger"`
	Scope                  ReflexScopeSpec         `json:"scope"`
	Plan                   TemporaryReflexRequest  `json:"plan"`
	Condition              *ReflexConditionSpec    `json:"condition,omitempty"`
	Notification           *ReflexNotificationSpec `json:"notification,omitempty"`
	GrantID                string                  `json:"grant_id,omitempty"`
	ExitCondition          ReflexExitCondition     `json:"exit_condition,omitempty"`
	MaxConsecutiveTriggers int                     `json:"max_consecutive_triggers,omitempty"`
	SourceCandidateID      string                  `json:"source_candidate_id,omitempty"`
	SourceRunID            string                  `json:"source_run_id,omitempty"`
	OriginSegmentID        string                  `json:"origin_segment_id,omitempty"`
	Provenance             []ReflexProvenance      `json:"provenance,omitempty"`
	NextFireAt             time.Time               `json:"next_fire_at,omitempty"`
	LastFiredAt            time.Time               `json:"last_fired_at,omitempty"`
	EffectiveFrom          time.Time               `json:"effective_from"`
	FireCount              int                     `json:"fire_count"`
	ConsecutiveChainCount  int                     `json:"consecutive_chain_count,omitempty"`
	BlockedReason          string                  `json:"blocked_reason,omitempty"`
	BlockedNextStep        string                  `json:"blocked_next_step,omitempty"`
	WaitState              *ReflexWaitState        `json:"wait_state,omitempty"`
	Versions               []ReflexRuleVersion     `json:"versions,omitempty"`
	AuditLog               []ReflexAuditEntry      `json:"audit_log,omitempty"`
	CreatedBy              string                  `json:"created_by"`
	CreatedAt              time.Time               `json:"created_at"`
	UpdatedAt              time.Time               `json:"updated_at"`
}

// ReflexRuleRun is the durable idempotent execution ledger entry for one persistent rule firing.
type ReflexRuleRun struct {
	JudgmentID       string                `json:"judgment_id,omitempty"`
	Duplicate        bool                  `json:"duplicate,omitempty"`
	ID               string                `json:"id"`
	RunID            string                `json:"run_id"`
	RuleID           string                `json:"rule_id"`
	RuleVersion      int                   `json:"rule_version"`
	TriggerKind      ReflexTriggerKind     `json:"trigger_kind"`
	TriggerSlot      *time.Time            `json:"trigger_slot,omitempty"`
	EventID          string                `json:"event_id,omitempty"`
	BusinessKey      string                `json:"business_key"`
	Status           ReflexRuleRunStatus   `json:"status"`
	Reason           string                `json:"reason,omitempty"`
	NextStep         string                `json:"next_step,omitempty"`
	ModelCalls       int                   `json:"model_calls"`
	HistoryMsgID     string                `json:"history_msg_id,omitempty"`
	NotificationSent bool                  `json:"notification_sent"`
	Delivery         ReminderDeliveryState `json:"delivery,omitempty"`
	ReachableClients int                   `json:"reachable_clients,omitempty"`
	CausalChain      []string              `json:"causal_chain,omitempty"`
	CausalDepth      int                   `json:"causal_depth,omitempty"`
	PlanCompleted    bool                  `json:"plan_completed,omitempty"`
	PlanAttempt      int                   `json:"plan_attempt,omitempty"`
	EventKind        string                `json:"event_kind,omitempty"`
	EventTargetID    string                `json:"event_target_id,omitempty"`
	StepResults      []ReflexStepReceipt   `json:"step_results,omitempty"`
	Summary          any                   `json:"summary,omitempty"`
	WriteIntentKeys  []string              `json:"write_intent_keys,omitempty"`
	FollowUpQueueID  string                `json:"follow_up_queue_id,omitempty"`
	PendingFollowUp  *ReflexEvent          `json:"pending_follow_up,omitempty"`
	CreatedAt        time.Time             `json:"created_at"`
	UpdatedAt        time.Time             `json:"updated_at"`
}

// ReflexEvent represents a confirmed business event or external webhook payload
// dispatched into persistent reflex evaluation. Event payloads are strictly data.
type ReflexEvent struct {
	// Only a Core-verified PR readback can carry this capability. A submitted
	// event, including one delivered by an owner CLI, cannot set it from JSON.
	VerifiedAnalysis   *PRReviewAnalysis `json:"-"`
	Revision           string            `json:"revision,omitempty"`
	EventID            string            `json:"event_id,omitempty"`
	Kind               string            `json:"kind"`
	Source             string            `json:"source,omitempty"`
	Workspace          string            `json:"workspace,omitempty"`
	TargetID           string            `json:"target_id,omitempty"`
	Timestamp          time.Time         `json:"timestamp,omitempty"`
	Data               map[string]any    `json:"data,omitempty"`
	OriginRuleID       string            `json:"origin_rule_id,omitempty"`
	OriginRunID        string            `json:"origin_run_id,omitempty"`
	CausalChain        []string          `json:"causal_chain,omitempty"`
	CausalDepth        int               `json:"causal_depth,omitempty"`
	RemoteDisconnected bool              `json:"remote_disconnected,omitempty"`
	MissingFields      []string          `json:"missing_fields,omitempty"`
	Ambiguous          bool              `json:"ambiguous,omitempty"`
	AmbiguousReason    string            `json:"ambiguous_reason,omitempty"`
}

// ReflexPendingJudgment records an ambiguous condition requiring semantic judgment
// when no model is available, without blocking other deterministic rules (V2-41).
type ReflexPendingJudgment struct {
	HistoryMsgID  string            `json:"history_msg_id,omitempty"`
	Analysis      *PRReviewAnalysis `json:"analysis,omitempty"`
	AnalysisError string            `json:"analysis_error,omitempty"`
	// The source's revision, the watched object and the rule have independent lifetimes.
	Source           string                      `json:"source,omitempty"`
	Revision         string                      `json:"revision,omitempty"`
	EvidenceHash     string                      `json:"evidence_hash,omitempty"`
	TargetID         string                      `json:"target_id,omitempty"`
	HeadSHA          string                      `json:"head_sha,omitempty"`
	Reviewer         string                      `json:"reviewer,omitempty"`
	EvidenceURL      string                      `json:"evidence_url,omitempty"`
	GrantID          string                      `json:"grant_id,omitempty"`
	Question         string                      `json:"question,omitempty"`
	Answer           string                      `json:"answer,omitempty"`
	AnsweredBy       string                      `json:"answered_by,omitempty"`
	AttemptID        string                      `json:"attempt_id,omitempty"`
	CancelReason     string                      `json:"cancel_reason,omitempty"`
	ID               string                      `json:"id"`
	RuleID           string                      `json:"rule_id"`
	RuleVersion      int                         `json:"rule_version"`
	EventID          string                      `json:"event_id,omitempty"`
	RunID            string                      `json:"run_id,omitempty"`
	Reason           string                      `json:"reason"`
	AmbiguousContent string                      `json:"ambiguous_content,omitempty"`
	NextStep         string                      `json:"next_step"`
	Status           ReflexPendingJudgmentStatus `json:"status"`
	FollowUpQueueID  string                      `json:"follow_up_queue_id,omitempty"`
	CreatedAt        time.Time                   `json:"created_at"`
	UpdatedAt        time.Time                   `json:"updated_at"`
}

// ReflexPredictedAction describes one action a dry-run/trial run predicts would execute.
type ReflexPredictedAction struct {
	StepID       string     `json:"step_id,omitempty"`
	Kind         string     `json:"kind"`
	Action       ActionName `json:"action,omitempty"`
	TargetID     string     `json:"target_id,omitempty"`
	Workspace    string     `json:"workspace,omitempty"`
	Recipient    string     `json:"recipient,omitempty"`
	Mutating     bool       `json:"mutating"`
	WouldExecute bool       `json:"would_execute"`
	SkipReason   string     `json:"skip_reason,omitempty"`
	ErrorCode    string     `json:"error_code,omitempty"`
	Error        string     `json:"error,omitempty"`
}

// ReflexTrialSampleResult captures the dry-run evaluation for one positive or negative sample.
type ReflexTrialSampleResult struct {
	NeedsModel          bool                    `json:"needs_model,omitempty"`
	Question            string                  `json:"question,omitempty"`
	SampleID            string                  `json:"sample_id"`
	Label               string                  `json:"label,omitempty"`
	ExpectedMatch       bool                    `json:"expected_match"`
	IsCounterExample    bool                    `json:"is_counter_example,omitempty"`
	ActualMatch         bool                    `json:"actual_match"`
	SkipReason          string                  `json:"skip_reason,omitempty"`
	FalseTriggerWarning string                  `json:"false_trigger_warning,omitempty"`
	PredictedActions    []ReflexPredictedAction `json:"predicted_actions,omitempty"`
	SummaryPreview      any                     `json:"summary_preview,omitempty"`
}

// ReflexTrialReport is the zero-side-effect preview returned by candidate and rule test-runs (V2-39).
type ReflexTrialReport struct {
	CandidateID          string                    `json:"candidate_id,omitempty"`
	RuleID               string                    `json:"rule_id,omitempty"`
	RuleVersion          int                       `json:"rule_version,omitempty"`
	DryRun               bool                      `json:"dry_run"`
	SideEffects          int                       `json:"side_effects"`
	ModelCalls           int                       `json:"model_calls"`
	Eligible             bool                      `json:"eligible"`
	EligibilityReasons   []string                  `json:"eligibility_reasons,omitempty"`
	AuthOK               bool                      `json:"auth_ok"`
	AuthError            string                    `json:"auth_error,omitempty"`
	Provenance           []ReflexProvenance        `json:"provenance,omitempty"`
	PredictedActions     []ReflexPredictedAction   `json:"predicted_actions,omitempty"`
	SummaryPreview       any                       `json:"summary_preview,omitempty"`
	SampleResults        []ReflexTrialSampleResult `json:"sample_results,omitempty"`
	SkippedReasons       []string                  `json:"skipped_reasons,omitempty"`
	FalseTriggerWarnings []string                  `json:"false_trigger_warnings,omitempty"`
	EvaluatedAt          time.Time                 `json:"evaluated_at"`
}

// --- Request DTOs ---

type ReflexGrantCreateRequest struct {
	SourceMsgID       string       `json:"source_msg_id,omitempty"`
	Basis             string       `json:"basis"`
	Workspace         string       `json:"workspace,omitempty"`
	AllowedWorkspaces []string     `json:"allowed_workspaces,omitempty"`
	AllowedActions    []ActionName `json:"allowed_actions"`
	AllowedTargets    []string     `json:"allowed_targets,omitempty"`
	AllowNotify       bool         `json:"allow_notify"`
	AllowWrite        bool         `json:"allow_write"`
	ExpiresAt         *time.Time   `json:"expires_at,omitempty"`
}

type ReflexGrantNarrowRequest struct {
	AllowedWorkspaces []string     `json:"allowed_workspaces,omitempty"`
	AllowedActions    []ActionName `json:"allowed_actions,omitempty"`
	AllowedTargets    []string     `json:"allowed_targets,omitempty"`
	AllowNotify       *bool        `json:"allow_notify,omitempty"`
	AllowWrite        *bool        `json:"allow_write,omitempty"`
	Reason            string       `json:"reason,omitempty"`
}

type ReflexCandidateCreateRequest struct {
	Title           string                  `json:"title"`
	Summary         string                  `json:"summary,omitempty"`
	Origin          ReflexCandidateOrigin   `json:"origin,omitempty"`
	Provenance      []ReflexProvenance      `json:"provenance,omitempty"`
	NotAutomated    []string                `json:"not_automated,omitempty"`
	ProposedTrigger ReflexTriggerSpec       `json:"proposed_trigger"`
	Scope           ReflexScopeSpec         `json:"scope"`
	Plan            TemporaryReflexRequest  `json:"plan"`
	Condition       *ReflexConditionSpec    `json:"condition,omitempty"`
	Notification    *ReflexNotificationSpec `json:"notification,omitempty"`
	ExitCondition   ReflexExitCondition     `json:"exit_condition,omitempty"`
	Samples         []ReflexTrialSample     `json:"samples,omitempty"`
	RawScript       string                  `json:"raw_script,omitempty"`
	TempRef         string                  `json:"temp_ref,omitempty"`
}

type ReflexRuleCreateRequest struct {
	Name                   string                  `json:"name"`
	Description            string                  `json:"description,omitempty"`
	Trigger                ReflexTriggerSpec       `json:"trigger"`
	Scope                  ReflexScopeSpec         `json:"scope"`
	Plan                   TemporaryReflexRequest  `json:"plan"`
	Condition              *ReflexConditionSpec    `json:"condition,omitempty"`
	Notification           *ReflexNotificationSpec `json:"notification,omitempty"`
	GrantID                string                  `json:"grant_id,omitempty"`
	ExitCondition          ReflexExitCondition     `json:"exit_condition,omitempty"`
	MaxConsecutiveTriggers int                     `json:"max_consecutive_triggers,omitempty"`
	SourceCandidateID      string                  `json:"source_candidate_id,omitempty"`
	SourceRunID            string                  `json:"source_run_id,omitempty"`
	OriginSegmentID        string                  `json:"origin_segment_id,omitempty"`
	Provenance             []ReflexProvenance      `json:"provenance,omitempty"`
	RawScript              string                  `json:"raw_script,omitempty"`
	TempRef                string                  `json:"temp_ref,omitempty"`
}

type ReflexRuleUpdateRequest struct {
	Name                   *string                 `json:"name,omitempty"`
	Description            *string                 `json:"description,omitempty"`
	Trigger                *ReflexTriggerSpec      `json:"trigger,omitempty"`
	Scope                  *ReflexScopeSpec        `json:"scope,omitempty"`
	Plan                   *TemporaryReflexRequest `json:"plan,omitempty"`
	Condition              *ReflexConditionSpec    `json:"condition,omitempty"`
	ClearCondition         bool                    `json:"clear_condition,omitempty"`
	Notification           *ReflexNotificationSpec `json:"notification,omitempty"`
	GrantID                *string                 `json:"grant_id,omitempty"`
	ExitCondition          *ReflexExitCondition    `json:"exit_condition,omitempty"`
	MaxConsecutiveTriggers *int                    `json:"max_consecutive_triggers,omitempty"`
	ChangeReason           string                  `json:"change_reason,omitempty"`
	RawScript              string                  `json:"raw_script,omitempty"`
	TempRef                string                  `json:"temp_ref,omitempty"`
}

type ReflexRuleEnableRequest struct {
	GrantID string `json:"grant_id,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

type ReflexRuleRollbackRequest struct {
	TargetVersion int    `json:"target_version"`
	Reason        string `json:"reason,omitempty"`
}

type ReflexRuleReasonRequest struct {
	Reason string `json:"reason,omitempty"`
}

type ReflexTrialRequest struct {
	GrantID string              `json:"grant_id,omitempty"`
	Samples []ReflexTrialSample `json:"samples,omitempty"`
}

type ReflexCandidatePromoteRequest struct {
	Name        string             `json:"name,omitempty"`
	GrantID     string             `json:"grant_id,omitempty"`
	Workspace   string             `json:"workspace,omitempty"`
	Recipient   string             `json:"recipient,omitempty"`
	Trigger     *ReflexTriggerSpec `json:"trigger,omitempty"`
	Scope       *ReflexScopeSpec   `json:"scope,omitempty"`
	Description string             `json:"description,omitempty"`
}

type ReflexEventDispatchResult struct {
	EventID          string          `json:"event_id"`
	EventKind        string          `json:"event_kind"`
	EvaluatedRules   int             `json:"evaluated_rules"`
	Runs             []ReflexRuleRun `json:"runs"`
	ModelCalls       int             `json:"model_calls"`
	ConflictDetected bool            `json:"conflict_detected,omitempty"`
	LoopDetected     bool            `json:"loop_detected,omitempty"`
}

// --- Static Validation & Security Checks (V2-38, V2-39, V2-78) ---

var forbiddenEphemeralTokens = []string{
	"doro_owner_token",
	"doro_token",
	"bearer ",
	"session_token",
	"attempt_token",
	"ephemeral_ref",
	"temp_ref",
	"selection_ref",
}

// forbiddenEphemeralPrefixes must match at a token boundary (start of string or preceded
// by a non-word character) so benign identifiers like "review_state" or "preview_text"
// are not falsely flagged for containing "view_".
var forbiddenEphemeralPrefixes = []string{
	"seg_",
	"view_",
	"reflex_",
}

var forbiddenUnresolvedTargets = []string{
	"current_project",
	"current_workspace",
	"current_selection",
	"this_session",
	"this_segment",
	"last_result",
	"me",
}

var forbiddenScriptKeys = []string{
	"script",
	"raw_script",
	"code",
	"shell",
	"bash",
	"sh",
	"eval",
	"js",
	"javascript",
	"typescript",
	"ts",
	"python",
	"command_line",
}

// ValidatePersistentReflexSpec performs strict static eligibility and security checks
// on a candidate or persistent rule definition. It reuses CheckPersistentReflexEligibility
// and blocks arbitrary scripts, ephemeral session credentials/refs, unresolved relative
// references, and non-composable/unknown actions (V2-38, V2-39, V2-78).
func ValidatePersistentReflexSpec(
	trigger ReflexTriggerSpec,
	scope ReflexScopeSpec,
	plan TemporaryReflexRequest,
	cond *ReflexConditionSpec,
	notif *ReflexNotificationSpec,
	rawScript string,
	tempRef string,
	requireExplicitScope bool,
) PersistentReflexEligibility {
	var reasons []string

	if strings.TrimSpace(rawScript) != "" {
		reasons = append(reasons, "arbitrary raw scripts cannot be persisted in reflex rules")
	}
	if strings.TrimSpace(tempRef) != "" {
		reasons = append(reasons, "temporary session/selection references cannot be persisted in reflex rules")
	}

	// Validate trigger specification.
	switch trigger.Kind {
	case ReflexTriggerSchedule:
		if trigger.EffectiveCronExpr() == "" && strings.TrimSpace(trigger.When) == "" && (trigger.FireAt == nil || trigger.FireAt.IsZero()) {
			reasons = append(reasons, "schedule trigger requires cron_expr, interval, when, or fire_at")
		}
		if _, ok := NormalizeReminderMissedPolicy(trigger.MissedPolicy); !ok {
			reasons = append(reasons, fmt.Sprintf("invalid schedule missed_policy %q", trigger.MissedPolicy))
		}
	case ReflexTriggerEvent, ReflexTriggerWebhook:
		if strings.TrimSpace(trigger.EventType) == "" {
			reasons = append(reasons, fmt.Sprintf("%s trigger requires event_type", trigger.Kind))
		}
		for i, f := range trigger.Filters {
			if strings.TrimSpace(f.Field) == "" || !ValidReflexFilterOp(f.Op) {
				reasons = append(reasons, fmt.Sprintf("trigger filter[%d] has invalid field or op %q", i, f.Op))
			}
		}
	default:
		reasons = append(reasons, fmt.Sprintf("unsupported trigger kind %q (want schedule, event, or webhook)", trigger.Kind))
	}

	// Validate condition specification.
	if cond != nil {
		switch cond.Kind {
		case ReflexConditionAlways:
		case ReflexConditionFieldMatch:
			for i, f := range cond.Filters {
				if strings.TrimSpace(f.Field) == "" || !ValidReflexFilterOp(f.Op) {
					reasons = append(reasons, fmt.Sprintf("condition filter[%d] has invalid field or op %q", i, f.Op))
				}
			}
		case ReflexConditionPRReady:
			if strings.TrimSpace(cond.Repo) == "" || cond.PRNumber <= 0 {
				reasons = append(reasons, "pr_ready condition requires repo and positive pr_number")
			}
		default:
			reasons = append(reasons, fmt.Sprintf("unsupported condition kind %q", cond.Kind))
		}
	}

	// Must have at least one composable step or deterministic notification.
	if len(plan.Steps) == 0 && notif == nil {
		reasons = append(reasons, "persistent reflex requires at least one composable step or notification")
	}

	// Reuse P2-11 static eligibility check when plan has steps.
	if len(plan.Steps) > 0 {
		elig := CheckPersistentReflexEligibility(plan)
		if !elig.Eligible {
			reasons = append(reasons, elig.Reasons...)
		}
	}

	// Inspect every step's params & metadata for forbidden script payloads or ephemeral credentials/refs.
	for _, st := range plan.Steps {
		if len(st.Params) > 0 {
			if errMsg := scanJSONForForbiddenContent(st.Params); errMsg != "" {
				reasons = append(reasons, fmt.Sprintf("step %q params rejected: %s", st.ID, errMsg))
			}
		}
		if errMsg := scanStringForEphemeralCreds(st.TargetID); errMsg != "" {
			reasons = append(reasons, fmt.Sprintf("step %q target_id rejected: %s", st.ID, errMsg))
		}
		if errMsg := scanStringForEphemeralCreds(st.TargetRef); errMsg != "" {
			reasons = append(reasons, fmt.Sprintf("step %q target_ref rejected: %s", st.ID, errMsg))
		}
		if errMsg := scanStringForEphemeralCreds(st.Workspace); errMsg != "" {
			reasons = append(reasons, fmt.Sprintf("step %q workspace rejected: %s", st.ID, errMsg))
		}
		if requireExplicitScope && isUnresolvedRelativeRef(st.Workspace) {
			reasons = append(reasons, fmt.Sprintf("step %q workspace %q must be resolved explicitly", st.ID, st.Workspace))
		}
		if requireExplicitScope && isUnresolvedRelativeRef(st.TargetID) {
			reasons = append(reasons, fmt.Sprintf("step %q target_id %q must be resolved explicitly", st.ID, st.TargetID))
		}
	}

	// Inspect scope & notification for ephemeral credentials or unresolved references.
	if errMsg := scanStringForEphemeralCreds(scope.Workspace); errMsg != "" {
		reasons = append(reasons, "scope workspace rejected: "+errMsg)
	}
	if errMsg := scanStringForEphemeralCreds(scope.Recipient); errMsg != "" {
		reasons = append(reasons, "scope recipient rejected: "+errMsg)
	}
	for _, target := range scope.TargetObjects {
		if errMsg := scanStringForEphemeralCreds(target); errMsg != "" {
			reasons = append(reasons, fmt.Sprintf("scope target %q rejected: %s", target, errMsg))
		}
		if requireExplicitScope && isUnresolvedRelativeRef(target) {
			reasons = append(reasons, fmt.Sprintf("scope target %q must be resolved explicitly", target))
		}
	}
	if notif != nil {
		if errMsg := scanStringForEphemeralCreds(notif.Title); errMsg != "" {
			reasons = append(reasons, "notification title rejected: "+errMsg)
		}
		if errMsg := scanStringForEphemeralCreds(notif.Template); errMsg != "" {
			reasons = append(reasons, "notification template rejected: "+errMsg)
		}
		if errMsg := scanValueForForbiddenContent(notif.EmitEventData, "emit_event_data"); errMsg != "" {
			reasons = append(reasons, "notification emit_event_data rejected: "+errMsg)
		}
	}
	if requireExplicitScope {
		if isUnresolvedRelativeRef(scope.Workspace) {
			reasons = append(reasons, fmt.Sprintf("scope workspace %q must be resolved explicitly", scope.Workspace))
		}
		if isUnresolvedRelativeRef(scope.Recipient) {
			reasons = append(reasons, fmt.Sprintf("scope recipient %q must be resolved explicitly", scope.Recipient))
		}
		if notif != nil {
			recip := strings.TrimSpace(notif.Recipient)
			if recip == "" {
				recip = strings.TrimSpace(scope.Recipient)
			}
			if recip == "" || isUnresolvedRelativeRef(recip) {
				reasons = append(reasons, "notification recipient must be resolved explicitly (e.g. master)")
			}
		}
	}

	// Check scope.AllowedActions for unregistered/forbidden actions (e.g., pr.merge).
	for _, act := range scope.AllowedActions {
		if IsForbiddenNestedReflexOp(act) {
			reasons = append(reasons, fmt.Sprintf("scope allowed_action %q is forbidden", act))
			continue
		}
		if spec, ok := LookupActionSpec(act); !ok {
			reasons = append(reasons, fmt.Sprintf("scope allowed_action %q is unknown", act))
		} else if !spec.Composable {
			reasons = append(reasons, fmt.Sprintf("scope allowed_action %q is not composable", act))
		}
	}

	return PersistentReflexEligibility{
		Eligible: len(reasons) == 0,
		Reasons:  reasons,
	}
}

func isUnresolvedRelativeRef(val string) bool {
	norm := strings.ToLower(strings.TrimSpace(val))
	if norm == "" {
		return false
	}
	return slices.Contains(forbiddenUnresolvedTargets, norm)
}

func isTokenWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func containsPrefixAtTokenBoundary(s, prefix string) bool {
	if prefix == "" || len(s) < len(prefix) {
		return false
	}
	offset := 0
	for {
		idx := strings.Index(s[offset:], prefix)
		if idx < 0 {
			return false
		}
		abs := offset + idx
		if abs == 0 || !isTokenWordChar(s[abs-1]) {
			return true
		}
		offset = abs + 1
	}
}

func matchForbiddenEphemeralPattern(lower string) (string, bool) {
	for _, pat := range forbiddenEphemeralTokens {
		if strings.Contains(lower, pat) {
			return pat, true
		}
	}
	for _, pref := range forbiddenEphemeralPrefixes {
		if containsPrefixAtTokenBoundary(lower, pref) {
			return pref, true
		}
	}
	return "", false
}

func scanStringForEphemeralCreds(val string) string {
	lower := strings.ToLower(strings.TrimSpace(val))
	if lower == "" {
		return ""
	}
	if pat, matched := matchForbiddenEphemeralPattern(lower); matched {
		return fmt.Sprintf("contains ephemeral credential or temporary reference pattern %q", pat)
	}
	if strings.HasPrefix(lower, "#!/") {
		return "contains executable shell script shebang"
	}
	return ""
}

func scanJSONForForbiddenContent(raw json.RawMessage) string {
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return fmt.Sprintf("invalid json: %v", err)
	}
	return scanValueForForbiddenContent(parsed, "")
}

func scanValueForForbiddenContent(v any, keyPath string) string {
	switch tv := v.(type) {
	case map[string]any:
		for k, sub := range tv {
			kl := strings.ToLower(strings.TrimSpace(k))
			if slices.Contains(forbiddenScriptKeys, kl) {
				return fmt.Sprintf("forbidden script/code key %q", k)
			}
			if _, matched := matchForbiddenEphemeralPattern(kl); matched {
				return fmt.Sprintf("forbidden ephemeral credential/ref key %q", k)
			}
			if msg := scanValueForForbiddenContent(sub, k); msg != "" {
				return msg
			}
		}
	case []any:
		for _, item := range tv {
			if msg := scanValueForForbiddenContent(item, keyPath); msg != "" {
				return msg
			}
		}
	case string:
		if msg := scanStringForEphemeralCreds(tv); msg != "" {
			return msg
		}
	}
	return ""
}

// CollectRulePlanActions returns the deduplicated list of ActionNames used by a rule's plan
// and reports whether any step is mutating.
func CollectRulePlanActions(plan TemporaryReflexRequest) ([]ActionName, bool, error) {
	var actions []ActionName
	var hasMutating bool
	for _, st := range plan.Steps {
		kind := st.ResolvedKind()
		if kind != ReflexStepKindAction && kind != ReflexStepKindForEach {
			continue
		}
		op, err := st.ResolvedOp()
		if err != nil {
			return nil, false, err
		}
		if op == "" {
			return nil, false, fmt.Errorf("step %q missing action/op", st.ID)
		}
		spec, ok := LookupActionSpec(op)
		if !ok {
			return nil, false, fmt.Errorf("step %q references unknown action %q", st.ID, op)
		}
		if spec.Mutating {
			hasMutating = true
		}
		if !slices.Contains(actions, op) {
			actions = append(actions, op)
		}
	}
	return actions, hasMutating, nil
}
