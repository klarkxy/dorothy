package model

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// ReflexMode identifies how a temporary reflex execution was submitted.
// Both Batch and PTC execute on the same temporary reflex engine with zero
// persistent scheduling privileges (D135-D138, P2-11).
type ReflexMode string

const (
	ReflexModeSingle ReflexMode = "single"
	ReflexModeBatch  ReflexMode = "batch"
	ReflexModePTC    ReflexMode = "ptc"
)

// ReflexErrorPolicy controls step dispatch after a non-revocation step error (V2-74).
type ReflexErrorPolicy string

const (
	ReflexStopOnError         ReflexErrorPolicy = "stop_on_error"
	ReflexContinueIndependent ReflexErrorPolicy = "continue_independent"
)

// ReflexStepKind categorizes a step in a bounded temporary reflex plan.
type ReflexStepKind string

const (
	ReflexStepKindAction    ReflexStepKind = "action"
	ReflexStepKindForEach   ReflexStepKind = "foreach"
	ReflexStepKindTransform ReflexStepKind = "transform"
)

// ReflexStepStatus captures the explicit per-step outcome returned to callers (V2-73, V2-74).
type ReflexStepStatus string

const (
	ReflexStepSucceeded           ReflexStepStatus = "succeeded"
	ReflexStepFailed              ReflexStepStatus = "failed"
	ReflexStepSkipped             ReflexStepStatus = "skipped"
	ReflexStepPendingVerification ReflexStepStatus = "pending_verification"
	ReflexStepDryRun              ReflexStepStatus = "dry_run"
)

// ReflexRunStatus summarizes the overall temporary reflex execution result.
type ReflexRunStatus string

const (
	ReflexRunSucceeded           ReflexRunStatus = "succeeded"
	ReflexRunPartial             ReflexRunStatus = "partial"
	ReflexRunFailed              ReflexRunStatus = "failed"
	ReflexRunIncomplete          ReflexRunStatus = "incomplete"
	ReflexRunPendingVerification ReflexRunStatus = "pending_verification"
	ReflexRunCancelled           ReflexRunStatus = "cancelled"
	ReflexRunDryRun              ReflexRunStatus = "dry_run"
)

// Default and hard-cap budgets for temporary reflex execution (D137, V2-75).
const (
	DefaultReflexMaxSteps         = 64
	HardCapReflexMaxSteps         = 256
	DefaultReflexMaxExpandedSteps = 128
	HardCapReflexMaxExpandedSteps = 512
	DefaultReflexMaxRecords       = 2000
	HardCapReflexMaxRecords       = 5000
	DefaultReflexMaxConcurrency   = 4
	HardCapReflexMaxConcurrency   = 8
	DefaultReflexTimeoutMs        = 30000
	HardCapReflexTimeoutMs        = 120000
	DefaultReflexStepTimeoutMs    = 10000
	HardCapReflexStepTimeoutMs    = 60000
	DefaultReflexMaxOutputBytes   = 256 * 1024
	HardCapReflexMaxOutputBytes   = 1024 * 1024
)

// ReflexBudget bounds one entire top-level temporary reflex execution.
// Counters are shared across pagination and bounded foreach loops and never reset (V2-75).
type ReflexBudget struct {
	MaxSteps         int `json:"max_steps,omitempty"`
	MaxExpandedSteps int `json:"max_expanded_steps,omitempty"`
	MaxRecords       int `json:"max_records,omitempty"`
	MaxConcurrency   int `json:"max_concurrency,omitempty"`
	TimeoutMs        int `json:"timeout_ms,omitempty"`
	StepTimeoutMs    int `json:"step_timeout_ms,omitempty"`
	MaxOutputBytes   int `json:"max_output_bytes,omitempty"`
}

// NormalizeReflexBudget fills defaults and clamps positive values to hard caps.
// Negative budget values are rejected as invalid_request.
func NormalizeReflexBudget(in ReflexBudget) (ReflexBudget, error) {
	if in.MaxSteps < 0 || in.MaxExpandedSteps < 0 || in.MaxRecords < 0 ||
		in.MaxConcurrency < 0 || in.TimeoutMs < 0 || in.StepTimeoutMs < 0 || in.MaxOutputBytes < 0 {
		return ReflexBudget{}, fmt.Errorf("budget limits must be non-negative")
	}
	out := in
	if out.MaxSteps == 0 {
		out.MaxSteps = DefaultReflexMaxSteps
	} else if out.MaxSteps > HardCapReflexMaxSteps {
		out.MaxSteps = HardCapReflexMaxSteps
	}
	if out.MaxExpandedSteps == 0 {
		out.MaxExpandedSteps = DefaultReflexMaxExpandedSteps
	} else if out.MaxExpandedSteps > HardCapReflexMaxExpandedSteps {
		out.MaxExpandedSteps = HardCapReflexMaxExpandedSteps
	}
	if out.MaxRecords == 0 {
		out.MaxRecords = DefaultReflexMaxRecords
	} else if out.MaxRecords > HardCapReflexMaxRecords {
		out.MaxRecords = HardCapReflexMaxRecords
	}
	if out.MaxConcurrency == 0 {
		out.MaxConcurrency = DefaultReflexMaxConcurrency
	} else if out.MaxConcurrency > HardCapReflexMaxConcurrency {
		out.MaxConcurrency = HardCapReflexMaxConcurrency
	}
	if out.TimeoutMs == 0 {
		out.TimeoutMs = DefaultReflexTimeoutMs
	} else if out.TimeoutMs > HardCapReflexTimeoutMs {
		out.TimeoutMs = HardCapReflexTimeoutMs
	}
	if out.StepTimeoutMs == 0 {
		out.StepTimeoutMs = DefaultReflexStepTimeoutMs
	} else if out.StepTimeoutMs > HardCapReflexStepTimeoutMs {
		out.StepTimeoutMs = HardCapReflexStepTimeoutMs
	}
	if out.StepTimeoutMs > out.TimeoutMs {
		out.StepTimeoutMs = out.TimeoutMs
	}
	if out.MaxOutputBytes == 0 {
		out.MaxOutputBytes = DefaultReflexMaxOutputBytes
	} else if out.MaxOutputBytes > HardCapReflexMaxOutputBytes {
		out.MaxOutputBytes = HardCapReflexMaxOutputBytes
	}
	return out, nil
}

// ReflexPagination configures bounded multi-page read collection inside Core.
type ReflexPagination struct {
	PageSize    int    `json:"page_size,omitempty"`
	MaxPages    int    `json:"max_pages,omitempty"`
	StartCursor string `json:"start_cursor,omitempty"`
}

// ReflexFilter defines a pure-data field predicate evaluated inside Core without scripting.
type ReflexFilter struct {
	Field  string   `json:"field"`
	Op     string   `json:"op"` // eq, neq, in, contains, exists, missing, gte, lte
	Value  string   `json:"value,omitempty"`
	Values []string `json:"values,omitempty"`
}

// ReflexTransformSpec describes bounded in-Core filtering, grouping, and summary projection.
type ReflexTransformSpec struct {
	From         string        `json:"from"`
	Filter       *ReflexFilter `json:"filter,omitempty"`
	GroupBy      string        `json:"group_by,omitempty"`
	UnknownLabel string        `json:"unknown_label,omitempty"`
	SelectFields []string      `json:"select_fields,omitempty"`
	SummaryOnly  bool          `json:"summary_only,omitempty"`
}

// ReflexForEachSpec binds a static composable action over bounded upstream items.
// Data fields can only supply parameter or target values; they can never select an action.
type ReflexForEachSpec struct {
	From           string            `json:"from"`
	Filter         *ReflexFilter     `json:"filter,omitempty"`
	MaxItems       int               `json:"max_items,omitempty"`
	TargetField    string            `json:"target_field,omitempty"`
	WorkspaceField string            `json:"workspace_field,omitempty"`
	ParamFields    map[string]string `json:"param_fields,omitempty"`
}

// ReflexStep is a single declared step in a temporary reflex (Batch or PTC) plan.
type ReflexStep struct {
	ID              string               `json:"id"`
	Kind            ReflexStepKind       `json:"kind,omitempty"`
	Op              ActionName           `json:"op,omitempty"`
	Action          ActionName           `json:"action,omitempty"`
	TargetID        string               `json:"target_id,omitempty"`
	TargetRef       string               `json:"target_ref,omitempty"`
	Workspace       string               `json:"workspace,omitempty"`
	ExpectedVersion int64                `json:"expected_version,omitempty"`
	IdempotencyKey  string               `json:"idempotency_key,omitempty"`
	DependsOn       []string             `json:"depends_on,omitempty"`
	Params          json.RawMessage      `json:"params,omitempty"`
	Paginate        *ReflexPagination    `json:"paginate,omitempty"`
	Transform       *ReflexTransformSpec `json:"transform,omitempty"`
	ForEach         *ReflexForEachSpec   `json:"foreach,omitempty"`
	ExposeResult    *bool                `json:"expose_result,omitempty"`
	ClaimedCaller   string               `json:"claimed_caller,omitempty"`
	ClaimedSegment  string               `json:"claimed_segment,omitempty"`
}

// ResolvedKind returns the normalized step kind.
func (s ReflexStep) ResolvedKind() ReflexStepKind {
	k := ReflexStepKind(strings.ToLower(strings.TrimSpace(string(s.Kind))))
	if k != "" {
		return k
	}
	if s.Transform != nil {
		return ReflexStepKindTransform
	}
	if s.ForEach != nil {
		return ReflexStepKindForEach
	}
	return ReflexStepKindAction
}

// ResolvedOp resolves Op / Action alias and detects mismatches.
func (s ReflexStep) ResolvedOp() (ActionName, error) {
	op := ActionName(strings.TrimSpace(string(s.Op)))
	act := ActionName(strings.TrimSpace(string(s.Action)))
	if op != "" && act != "" && op != act {
		return "", fmt.Errorf("step %q specifies conflicting op %q and action %q", s.ID, op, act)
	}
	if op != "" {
		return op, nil
	}
	return act, nil
}

// TemporaryReflexRequest is the unified input contract for Batch, PTC, and dry-run plans.
type TemporaryReflexRequest struct {
	RequestID       string            `json:"request_id,omitempty"`
	Mode            ReflexMode        `json:"mode,omitempty"`
	ErrorPolicy     ReflexErrorPolicy `json:"error_policy,omitempty"`
	ContinueOnError bool              `json:"continue_on_error,omitempty"`
	DryRun          bool              `json:"dry_run,omitempty"`
	Workspace       string            `json:"workspace,omitempty"`
	Budget          ReflexBudget      `json:"budget,omitempty"`
	ReturnSteps     []string          `json:"return_steps,omitempty"`
	Steps           []ReflexStep      `json:"steps"`
}

// ResolvedErrorPolicy normalizes ErrorPolicy and legacy ContinueOnError boolean.
func (r TemporaryReflexRequest) ResolvedErrorPolicy() (ReflexErrorPolicy, error) {
	raw := ReflexErrorPolicy(strings.ToLower(strings.TrimSpace(string(r.ErrorPolicy))))
	switch raw {
	case "":
		if r.ContinueOnError {
			return ReflexContinueIndependent, nil
		}
		return ReflexStopOnError, nil
	case ReflexStopOnError:
		return ReflexStopOnError, nil
	case ReflexContinueIndependent:
		return ReflexContinueIndependent, nil
	default:
		return "", fmt.Errorf("invalid error_policy %q (want %q or %q)", r.ErrorPolicy, ReflexStopOnError, ReflexContinueIndependent)
	}
}

// ReflexCoverage reports exact scanned scope, completeness, and gaps for reads/transforms (V2-75).
type ReflexCoverage struct {
	ScannedRecords int      `json:"scanned_records"`
	MatchedRecords int      `json:"matched_records,omitempty"`
	PagesRead      int      `json:"pages_read,omitempty"`
	TotalKnown     int      `json:"total_known"`
	Complete       bool     `json:"complete"`
	Incomplete     bool     `json:"incomplete"`
	Empty          bool     `json:"empty"`
	UnknownCount   int      `json:"unknown_count,omitempty"`
	MissingPages   []int    `json:"missing_pages,omitempty"`
	Gaps           []string `json:"gaps,omitempty"`
}

// ReflexGroupSummary is the bounded PTC summary returned to callers without raw intermediate records.
type ReflexGroupSummary struct {
	Empty        bool             `json:"empty"`
	Incomplete   bool             `json:"incomplete"`
	TotalMatched int              `json:"total_matched"`
	UnknownCount int              `json:"unknown_count"`
	UnknownLabel string           `json:"unknown_label,omitempty"`
	Groups       map[string]int   `json:"groups"`
	Items        []map[string]any `json:"items,omitempty"`
	Coverage     ReflexCoverage   `json:"coverage"`
}

// ReflexStepReceipt records the ordered per-step status, evidence, and scope coverage.
type ReflexStepReceipt struct {
	ID             string           `json:"id"`
	Index          int              `json:"index"`
	Kind           ReflexStepKind   `json:"kind"`
	Op             ActionName       `json:"op,omitempty"`
	Status         ReflexStepStatus `json:"status"`
	Mutating       bool             `json:"mutating"`
	Source         string           `json:"source,omitempty"`
	Changed        bool             `json:"changed,omitempty"`
	Effective      string           `json:"effective,omitempty"`
	Data           any              `json:"data,omitempty"`
	Coverage       *ReflexCoverage  `json:"coverage,omitempty"`
	WriteIntentKey string           `json:"write_intent_key,omitempty"`
	OpRef          string           `json:"op_ref,omitempty"`
	Retryable      bool             `json:"retryable,omitempty"`
	ErrorCode      string           `json:"error_code,omitempty"`
	Error          string           `json:"error,omitempty"`
	SkipReason     string           `json:"skip_reason,omitempty"`
	DurationMs     int64            `json:"duration_ms,omitempty"`
}

// ReflexBudgetUsage summarizes actual resource consumption for one temporary reflex run.
type ReflexBudgetUsage struct {
	StepsDeclared  int    `json:"steps_declared"`
	StepsExecuted  int    `json:"steps_executed"`
	RecordsScanned int    `json:"records_scanned"`
	OutputBytes    int    `json:"output_bytes"`
	DurationMs     int64  `json:"duration_ms"`
	BudgetExceeded bool   `json:"budget_exceeded,omitempty"`
	StopReason     string `json:"stop_reason,omitempty"`
}

// TemporaryReflexResult is returned by POST /v1/reflex/run and GET /v1/reflex/runs/{id}.
// Persistent and Scheduled are always false to enforce the ephemeral boundary (V2-76).
type TemporaryReflexResult struct {
	RequestID   string              `json:"request_id,omitempty"`
	RunID       string              `json:"run_id"`
	Mode        ReflexMode          `json:"mode"`
	Persistent  bool                `json:"persistent"`
	Scheduled   bool                `json:"scheduled"`
	DryRun      bool                `json:"dry_run,omitempty"`
	Status      ReflexRunStatus     `json:"status"`
	ErrorPolicy ReflexErrorPolicy   `json:"error_policy"`
	Source      string              `json:"source"`
	CallerKind  CallerKind          `json:"caller_kind"`
	SegmentID   string              `json:"segment_id,omitempty"`
	AttemptID   string              `json:"attempt_id,omitempty"`
	Replayed    bool                `json:"replayed,omitempty"`
	BudgetUsed  ReflexBudgetUsage   `json:"budget_used"`
	Steps       []ReflexStepReceipt `json:"steps"`
	StartedAt   time.Time           `json:"started_at"`
	FinishedAt  time.Time           `json:"finished_at"`
}

// TemporaryReflexRunRecord is the compact sanitized receipt stored for reconnect
// verification and idempotency checks. It never stores raw intermediate PTC bodies
// and never creates any scheduled trigger or persistent reflex rule (V2-74, V2-76).
type TemporaryReflexRunRecord struct {
	Key         string                `json:"key"`
	CallerScope string                `json:"caller_scope"`
	RequestID   string                `json:"request_id"`
	PayloadHash string                `json:"payload_hash"`
	Result      TemporaryReflexResult `json:"result"`
	CreatedAt   time.Time             `json:"created_at"`
	UpdatedAt   time.Time             `json:"updated_at"`
}

// PersistentReflexEligibility reports whether a temporary reflex plan can be safely
// extracted into a persistent reflex rule in P2-12 (#14) without copying ephemeral
// session/selection/attempt bindings.
type PersistentReflexEligibility struct {
	Eligible bool     `json:"eligible"`
	Reasons  []string `json:"reasons,omitempty"`
}

// IsForbiddenNestedReflexOp reports whether an op name tries to recursively submit
// a batch/reflex execution or execute arbitrary code/commands (V2-75).
func IsForbiddenNestedReflexOp(op ActionName) bool {
	norm := strings.ToLower(strings.TrimSpace(string(op)))
	switch norm {
	case "batch", "batch.run", "actions.batch", "actions.invoke",
		"reflex", "reflex.run", "reflex.exec", "ptc", "ptc.run",
		"browser.eval", "eval", "shell", "exec":
		return true
	default:
		return strings.HasPrefix(norm, "reflex.") || strings.HasPrefix(norm, "batch.") || strings.HasPrefix(norm, "ptc.")
	}
}

// ValidReflexFilterOp reports whether op is in the closed pure-data predicate set.
func ValidReflexFilterOp(op string) bool {
	switch strings.ToLower(strings.TrimSpace(op)) {
	case "eq", "neq", "in", "contains", "exists", "missing", "gte", "lte":
		return true
	default:
		return false
	}
}

// CheckPersistentReflexEligibility is a pure static check reserved for P2-12 (#14)
// to verify that a temporary reflex plan uses only composable deterministic steps
// and does not bind ephemeral session/attempt claims.
func CheckPersistentReflexEligibility(req TemporaryReflexRequest) PersistentReflexEligibility {
	var reasons []string
	if len(req.Steps) == 0 {
		reasons = append(reasons, "plan has no steps")
	}
	seen := make([]string, 0, len(req.Steps))
	for _, step := range req.Steps {
		id := strings.TrimSpace(step.ID)
		if id == "" {
			reasons = append(reasons, "step missing id")
		} else if slices.Contains(seen, id) {
			reasons = append(reasons, fmt.Sprintf("duplicate step id %q", id))
		} else {
			seen = append(seen, id)
		}
		if strings.TrimSpace(step.ClaimedSegment) != "" || strings.TrimSpace(step.ClaimedCaller) != "" {
			reasons = append(reasons, fmt.Sprintf("step %q carries ephemeral caller/segment claim", id))
		}
		kind := step.ResolvedKind()
		if kind == ReflexStepKindAction || kind == ReflexStepKindForEach {
			op, err := step.ResolvedOp()
			if err != nil {
				reasons = append(reasons, err.Error())
				continue
			}
			if IsForbiddenNestedReflexOp(op) {
				reasons = append(reasons, fmt.Sprintf("step %q uses forbidden nested op %q", id, op))
				continue
			}
			spec, ok := LookupActionSpec(op)
			if !ok {
				reasons = append(reasons, fmt.Sprintf("step %q references unknown action %q", id, op))
			} else if !spec.Composable {
				reasons = append(reasons, fmt.Sprintf("step %q action %q is not composable", id, op))
			}
		}
	}
	return PersistentReflexEligibility{
		Eligible: len(reasons) == 0,
		Reasons:  reasons,
	}
}
