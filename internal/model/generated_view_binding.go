package model

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const maxBindingAllowedFields = 64

// ViewBindingRequest is the restricted binding contract by which an authorized
// turn requests to associate an already-executed Core read-only result with a
// DeepUI block (generated-views.md §3, GV-01 step 3).
//
// It intentionally contains NO query code, script, SQL, or self-declared trust
// field. Execution wiring is delivered in GV-06; GV-01 defines and validates
// the fail-closed contract.
type ViewBindingRequest struct {
	SourceExecutionID string     `json:"source_execution_id"`
	ResultStepID      string     `json:"result_step_id"`
	AllowedFields     []string   `json:"allowed_fields"`
	WorkspaceID       string     `json:"workspace_id"`
	SegmentID         string     `json:"segment_id"`
	TurnID            string     `json:"turn_id,omitempty"`
	BlockID           string     `json:"block_id"`
	BlockIndex        int        `json:"block_index,omitempty"`
	CallerKind        CallerKind `json:"caller_kind"`
	CallerID          string     `json:"caller_id"`
}

// Validate verifies required coordinates and strict field-name allowlist syntax.
func (r ViewBindingRequest) Validate() error {
	if err := validateKeyComponent("source_execution_id", r.SourceExecutionID); err != nil {
		return err
	}
	if err := validateKeyComponent("result_step_id", r.ResultStepID); err != nil {
		return err
	}
	if err := validateKeyComponent("workspace_id", r.WorkspaceID); err != nil {
		return err
	}
	if err := validateKeyComponent("segment_id", r.SegmentID); err != nil {
		return err
	}
	if r.TurnID != "" {
		if err := validateKeyComponent("turn_id", r.TurnID); err != nil {
			return err
		}
	}
	if err := validateKeyComponent("block_id", r.BlockID); err != nil {
		return err
	}
	if r.BlockIndex < 0 {
		return fmt.Errorf("block_index must be >= 0, got %d", r.BlockIndex)
	}
	if strings.TrimSpace(string(r.CallerKind)) == "" {
		return errors.New("caller_kind is required")
	}
	if err := validateKeyComponent("caller_id", r.CallerID); err != nil {
		return err
	}
	if len(r.AllowedFields) == 0 {
		return errors.New("allowed_fields must contain at least one field")
	}
	if len(r.AllowedFields) > maxBindingAllowedFields {
		return fmt.Errorf("allowed_fields exceeds limit of %d", maxBindingAllowedFields)
	}
	seen := make(map[string]bool, len(r.AllowedFields))
	for _, f := range r.AllowedFields {
		if !isSafeFieldName(f) {
			return fmt.Errorf("invalid field name %q", f)
		}
		if seen[f] {
			return fmt.Errorf("duplicate field name %q", f)
		}
		seen[f] = true
	}
	return nil
}

func isSafeFieldName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for i, r := range name {
		isLetter := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		isDigit := r >= '0' && r <= '9'
		if i == 0 {
			if !isLetter && r != '_' {
				return false
			}
			continue
		}
		if !isLetter && !isDigit && r != '_' && r != '.' && r != '-' {
			return false
		}
	}
	return !strings.Contains(name, "..")
}

// VerifiedExecutionEvidence is returned strictly by a trusted ViewBindingVerifier
// (Core in GV-06, or a store-backed/test verifier in GV-01) after checking the
// underlying read-only execution receipt.
type VerifiedExecutionEvidence struct {
	ExecutionID     string                      `json:"execution_id"`
	StepID          string                      `json:"step_id"`
	ActionName      ActionName                  `json:"action_name"`
	ReadOnly        bool                        `json:"read_only"`
	WorkspaceID     string                      `json:"workspace_id"`
	SegmentID       string                      `json:"segment_id"`
	TurnID          string                      `json:"turn_id,omitempty"`
	CallerKind      CallerKind                  `json:"caller_kind"`
	CallerID        string                      `json:"caller_id"`
	ObservedAt      time.Time                   `json:"observed_at"`
	ExpiresAt       time.Time                   `json:"expires_at,omitempty"`
	Coverage        SnapshotCoverage            `json:"coverage"`
	Objects         []GeneratedViewObjectRef    `json:"objects,omitempty"`
	AvailableFields []string                    `json:"available_fields"`
	Rows            []map[string]ProjectedValue `json:"rows,omitempty"`
	Metrics         map[string]ProjectedValue   `json:"metrics,omitempty"`
	StatusFilter    string                      `json:"status_filter,omitempty"`
	WindowDays      int                         `json:"window_days,omitempty"`
	TimeField       string                      `json:"time_field,omitempty"`
	GroupBy         string                      `json:"group_by,omitempty"`
	UnknownLabel    string                      `json:"unknown_label,omitempty"`
}

// ViewBindingVerifier is the Core-side verification interface consumed when
// binding a DeepUI block to a factual read-only execution result (GV-01 -> GV-06).
type ViewBindingVerifier interface {
	VerifyExecutionBinding(req ViewBindingRequest) (*VerifiedExecutionEvidence, error)
}

// ViewBindingResult is the deterministic outcome of EvaluateViewBinding or
// ResolveBlockBindings. Any verification failure degrades cleanly to
// ViewTrustModelStatic with Verified=false and a clear DegradeReason.
type ViewBindingResult struct {
	Verified       bool                        `json:"verified"`
	TrustLevel     GeneratedViewTrustLevel     `json:"trust_level"`
	Status         SnapshotStatus              `json:"status"`
	DegradeReason  string                      `json:"degrade_reason,omitempty"`
	Binding        *SnapshotBindingSpec        `json:"binding,omitempty"`
	Coverage       SnapshotCoverage            `json:"coverage"`
	Objects        []GeneratedViewObjectRef    `json:"objects,omitempty"`
	ApprovedFields []string                    `json:"approved_fields,omitempty"`
	ProjectedRows  []map[string]ProjectedValue `json:"projected_rows,omitempty"`
	SummaryMetrics map[string]ProjectedValue   `json:"summary_metrics,omitempty"`
	ObservedAt     time.Time                   `json:"observed_at"`
}

func degradedBindingResult(reason string, now time.Time) ViewBindingResult {
	ts := now.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	return ViewBindingResult{
		Verified:      false,
		TrustLevel:    ViewTrustModelStatic,
		Status:        SnapshotStatusDegraded,
		DegradeReason: reason,
		Coverage:      SnapshotCoverage{Status: CoverageUnknown},
		ObservedAt:    ts,
	}
}

// EvaluateViewBinding verifies a single ViewBindingRequest fail-closed against
// verifier. Forged execution IDs, missing/expired/mismatched bindings, mutating
// actions, cross-workspace/segment/caller claims, or unapproved fields can NEVER
// obtain ViewTrustHostVerified (GV-01-2, D170).
func EvaluateViewBinding(req ViewBindingRequest, verifier ViewBindingVerifier, now time.Time) ViewBindingResult {
	ts := now.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	if err := req.Validate(); err != nil {
		return degradedBindingResult("invalid_binding_request: "+err.Error(), ts)
	}
	if verifier == nil {
		return degradedBindingResult("binding_verifier_unavailable", ts)
	}
	ev, err := verifier.VerifyExecutionBinding(req)
	if err != nil || ev == nil {
		reason := "execution_not_verified"
		if err != nil {
			reason = "execution_not_verified: " + err.Error()
		}
		return degradedBindingResult(reason, ts)
	}
	if strings.TrimSpace(ev.ExecutionID) == "" || ev.ExecutionID != req.SourceExecutionID {
		return degradedBindingResult("execution_id_mismatch", ts)
	}
	if strings.TrimSpace(ev.StepID) == "" || ev.StepID != req.ResultStepID {
		return degradedBindingResult("result_step_mismatch", ts)
	}
	if !ev.ReadOnly {
		return degradedBindingResult("mutating_execution_forbidden", ts)
	}
	spec, known := LookupActionSpec(ev.ActionName)
	if !known || spec.Mutating {
		return degradedBindingResult("action_not_allowed_readonly", ts)
	}
	if ev.WorkspaceID != req.WorkspaceID {
		return degradedBindingResult("workspace_mismatch", ts)
	}
	if ev.SegmentID != req.SegmentID {
		return degradedBindingResult("segment_mismatch", ts)
	}
	if (req.TurnID != "" || ev.TurnID != "") && ev.TurnID != req.TurnID {
		return degradedBindingResult("turn_mismatch", ts)
	}
	if ev.CallerKind != req.CallerKind || ev.CallerID != req.CallerID {
		return degradedBindingResult("caller_mismatch", ts)
	}
	if !ev.ExpiresAt.IsZero() && ts.After(ev.ExpiresAt.UTC()) {
		return degradedBindingResult("binding_expired", ts)
	}
	for _, obj := range ev.Objects {
		if obj.WorkspaceID != "" && obj.WorkspaceID != req.WorkspaceID {
			return degradedBindingResult("object_workspace_mismatch", ts)
		}
	}

	available := make(map[string]bool, len(ev.AvailableFields))
	for _, f := range ev.AvailableFields {
		available[f] = true
	}
	approved := make([]string, 0, len(req.AllowedFields))
	for _, f := range req.AllowedFields {
		if !available[f] {
			return degradedBindingResult(fmt.Sprintf("field_not_approved:%s", f), ts)
		}
		approved = append(approved, f)
	}

	projectedRows := make([]map[string]ProjectedValue, 0, len(ev.Rows))
	for _, row := range ev.Rows {
		outRow := make(map[string]ProjectedValue, len(approved))
		for _, f := range approved {
			if val, ok := row[f]; ok {
				outRow[f] = val.Clone()
			} else {
				// Preserve missing values explicitly as null; never silently fill zero.
				outRow[f] = ProjectedNull()
			}
		}
		projectedRows = append(projectedRows, outRow)
	}

	var metrics map[string]ProjectedValue
	if len(ev.Metrics) > 0 {
		metrics = make(map[string]ProjectedValue, len(ev.Metrics))
		for k, v := range ev.Metrics {
			metrics[k] = v.Clone()
		}
	}

	status := SnapshotStatusVerified
	if ev.Coverage.Status == CoveragePartial || len(ev.Coverage.MissingPages) > 0 || len(ev.Coverage.Gaps) > 0 {
		status = SnapshotStatusPartial
	}
	observedAt := ev.ObservedAt.UTC()
	if observedAt.IsZero() {
		observedAt = ts
	}

	cov := ev.Coverage
	cov.MissingPages = slices.Clone(cov.MissingPages)
	cov.Gaps = slices.Clone(cov.Gaps)
	if cov.WorkspaceID == "" {
		cov.WorkspaceID = ev.WorkspaceID
	}

	return ViewBindingResult{
		Verified:   true,
		TrustLevel: ViewTrustHostVerified,
		Status:     status,
		Binding: &SnapshotBindingSpec{
			ActionName:        ev.ActionName,
			SourceExecutionID: ev.ExecutionID,
			ResultStepID:      ev.StepID,
			AllowedFields:     slices.Clone(approved),
			Refreshable:       true,
			StatusFilter:      strings.TrimSpace(ev.StatusFilter),
			WindowDays:        ev.WindowDays,
			TimeField:         strings.TrimSpace(ev.TimeField),
			GroupBy:           strings.TrimSpace(ev.GroupBy),
			UnknownLabel:      strings.TrimSpace(ev.UnknownLabel),
		},
		Coverage:       cov,
		Objects:        slices.Clone(ev.Objects),
		ApprovedFields: approved,
		ProjectedRows:  projectedRows,
		SummaryMetrics: metrics,
		ObservedAt:     observedAt,
	}
}

// ResolveBlockBindings adjudicates 0, 1, or multiple binding requests targeting
// the same finalized block (generated-views.md §3, PR #89 review note #2):
//   - 0 bindings: normal static model card (no error, not degraded).
//   - 1 binding: evaluated fail-closed via EvaluateViewBinding.
//   - >1 bindings for the same block_id: fail-closed degradation to static card
//     ("duplicate_block_binding") so conflicting bindings never silently win.
func ResolveBlockBindings(reqs []ViewBindingRequest, verifier ViewBindingVerifier, now time.Time) ViewBindingResult {
	ts := now.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	switch len(reqs) {
	case 0:
		return ViewBindingResult{
			Verified:   false,
			TrustLevel: ViewTrustModelStatic,
			Status:     SnapshotStatusStatic,
			Coverage:   SnapshotCoverage{Status: CoverageUnknown},
			ObservedAt: ts,
		}
	case 1:
		return EvaluateViewBinding(reqs[0], verifier, ts)
	default:
		return degradedBindingResult("duplicate_block_binding", ts)
	}
}
