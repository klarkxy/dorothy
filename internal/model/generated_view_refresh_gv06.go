package model

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// GV-06 refresh budget hard caps so on-demand view refreshes remain strictly
// bounded, read-only, ephemeral, and model-free (D170, GV-06).
const (
	DefaultGV06RefreshMaxSteps         = 8
	HardCapGV06RefreshMaxSteps         = 16
	DefaultGV06RefreshMaxExpandedSteps = 64
	HardCapGV06RefreshMaxExpandedSteps = 128
	DefaultGV06RefreshMaxRecords       = 1000
	HardCapGV06RefreshMaxRecords       = 2000
	DefaultGV06RefreshTimeoutMs        = 15000
	HardCapGV06RefreshTimeoutMs        = 30000
	DefaultGV06RefreshStepTimeoutMs    = 8000
	HardCapGV06RefreshStepTimeoutMs    = 15000
	DefaultGV06RefreshMaxOutputBytes   = 128 * 1024
	HardCapGV06RefreshMaxOutputBytes   = 256 * 1024
	DefaultGV06RefreshPageSize         = 50
	HardCapGV06RefreshPageSize         = 200
	DefaultGV06RefreshMaxPages         = 20
	HardCapGV06RefreshMaxPages         = 50
	DefaultGV06BindingTTL              = 15 * time.Minute
)

// AllowedTaskProjectionFields defines the closed allowlist of ManagedTask fields
// that may be projected into a host-verified GeneratedView snapshot in GV-06.
var AllowedTaskProjectionFields = []string{
	"id",
	"title",
	"workspace",
	"status",
	"failure_reason",
	"waiting_reason",
	"progress_note",
	"evidence",
	"branch_ref",
	"segment_id",
	"active_attempt_id",
	"attempt_count",
	"cumulative_retries",
	"harness",
	"model",
	"version",
	"needs_verification",
	"verification_reason",
	"created_at",
	"updated_at",
}

// IsAllowedTaskProjectionField reports whether field is in the closed GV-06
// read-only managed task projection allowlist.
func IsAllowedTaskProjectionField(field string) bool {
	return slices.Contains(AllowedTaskProjectionFields, strings.TrimSpace(field))
}

// RefreshOutcomeStatus classifies the explicit outcome of an on-demand GV-06
// refresh so timeout, missing page, revocation, out-of-scope, stale discard,
// static refusal, and deduplication each carry an independent status.
type RefreshOutcomeStatus string

const (
	RefreshStatusVerified             RefreshOutcomeStatus = "verified"
	RefreshStatusPartial              RefreshOutcomeStatus = "partial"
	RefreshStatusTimeout              RefreshOutcomeStatus = "timeout"
	RefreshStatusRevoked              RefreshOutcomeStatus = "revoked"
	RefreshStatusOutOfScope           RefreshOutcomeStatus = "out_of_scope"
	RefreshStatusStaleDiscarded       RefreshOutcomeStatus = "stale_discarded"
	RefreshStatusFailed               RefreshOutcomeStatus = "failed"
	RefreshStatusStaticNotRefreshable RefreshOutcomeStatus = "static_not_refreshable"
)

// ManagedTaskQueryRecipe is the Core-owned, strictly declarative read-only
// query recipe derived from a verified temporary reflex execution (D170, GV-06).
// It NEVER holds arbitrary scripts, SQL, shell commands, or mutating actions.
type ManagedTaskQueryRecipe struct {
	ActionName     ActionName   `json:"action_name"`
	WorkspaceID    string       `json:"workspace_id"`
	StatusFilter   string       `json:"status_filter,omitempty"`
	WindowDays     int          `json:"window_days,omitempty"`
	WindowLabel    string       `json:"window_label,omitempty"`
	TimeField      string       `json:"time_field,omitempty"`
	GroupBy        string       `json:"group_by,omitempty"`
	UnknownLabel   string       `json:"unknown_label,omitempty"`
	AllowedFields  []string     `json:"allowed_fields"`
	PageSize       int          `json:"page_size,omitempty"`
	MaxPages       int          `json:"max_pages,omitempty"`
	Budget         ReflexBudget `json:"budget,omitempty"`
	SourceStepID   string       `json:"source_step_id,omitempty"`
	SourceRunID    string       `json:"source_run_id,omitempty"`
	OriginalCursor string       `json:"original_cursor,omitempty"`
}

// NormalizeAndValidate validates recipe fail-closed and returns a clamped copy.
// Only read-only ActionTaskList is permitted in GV-06 v1.
func (r ManagedTaskQueryRecipe) NormalizeAndValidate() (ManagedTaskQueryRecipe, error) {
	out := r
	if out.ActionName != ActionTaskList {
		return ManagedTaskQueryRecipe{}, fmt.Errorf("only read-only %q is allowed for GV-06 refresh, got %q", ActionTaskList, out.ActionName)
	}
	spec, known := LookupActionSpec(out.ActionName)
	if !known || spec.Mutating || !spec.Composable {
		return ManagedTaskQueryRecipe{}, fmt.Errorf("action %q is not a composable read-only action", out.ActionName)
	}
	if err := validateKeyComponent("workspace_id", out.WorkspaceID); err != nil {
		return ManagedTaskQueryRecipe{}, err
	}
	out.StatusFilter = strings.TrimSpace(out.StatusFilter)
	if containsExternalFenceMarker(out.StatusFilter) || containsExternalFenceMarker(out.WindowLabel) {
		return ManagedTaskQueryRecipe{}, errors.New("recipe fields must not contain external-content fence markers")
	}
	if out.WindowDays < 0 || out.WindowDays > 365 {
		return ManagedTaskQueryRecipe{}, fmt.Errorf("window_days must be between 0 and 365, got %d", out.WindowDays)
	}
	out.WindowLabel = strings.TrimSpace(out.WindowLabel)
	if out.WindowLabel == "" && out.WindowDays > 0 {
		out.WindowLabel = fmt.Sprintf("最近 %d 天", out.WindowDays)
	}
	out.TimeField = strings.TrimSpace(out.TimeField)
	if out.TimeField == "" {
		out.TimeField = "updated_at"
	}
	if out.TimeField != "updated_at" && out.TimeField != "created_at" {
		return ManagedTaskQueryRecipe{}, fmt.Errorf("unsupported time_field %q (allowed: updated_at, created_at)", out.TimeField)
	}
	out.GroupBy = strings.TrimSpace(out.GroupBy)
	if out.GroupBy != "" && !IsAllowedTaskProjectionField(out.GroupBy) {
		return ManagedTaskQueryRecipe{}, fmt.Errorf("group_by field %q is not in allowed task fields", out.GroupBy)
	}
	out.UnknownLabel = strings.TrimSpace(out.UnknownLabel)
	if out.UnknownLabel == "" {
		out.UnknownLabel = "未知"
	}
	if len(out.AllowedFields) == 0 {
		return ManagedTaskQueryRecipe{}, errors.New("allowed_fields must contain at least one field")
	}
	if len(out.AllowedFields) > maxBindingAllowedFields {
		return ManagedTaskQueryRecipe{}, fmt.Errorf("allowed_fields exceeds limit of %d", maxBindingAllowedFields)
	}
	seen := make(map[string]bool, len(out.AllowedFields))
	normFields := make([]string, 0, len(out.AllowedFields))
	for _, rawF := range out.AllowedFields {
		f := strings.TrimSpace(rawF)
		if !IsAllowedTaskProjectionField(f) {
			return ManagedTaskQueryRecipe{}, fmt.Errorf("field %q is not in GV-06 read-only task allowlist", rawF)
		}
		if seen[f] {
			return ManagedTaskQueryRecipe{}, fmt.Errorf("duplicate allowed_field %q", f)
		}
		seen[f] = true
		normFields = append(normFields, f)
	}
	out.AllowedFields = normFields

	if out.PageSize < 0 {
		return ManagedTaskQueryRecipe{}, errors.New("page_size must be non-negative")
	}
	if out.PageSize == 0 {
		out.PageSize = DefaultGV06RefreshPageSize
	} else if out.PageSize > HardCapGV06RefreshPageSize {
		out.PageSize = HardCapGV06RefreshPageSize
	}
	if out.MaxPages < 0 {
		return ManagedTaskQueryRecipe{}, errors.New("max_pages must be non-negative")
	}
	if out.MaxPages == 0 {
		out.MaxPages = DefaultGV06RefreshMaxPages
	} else if out.MaxPages > HardCapGV06RefreshMaxPages {
		out.MaxPages = HardCapGV06RefreshMaxPages
	}

	budget, err := ClampGV06RefreshBudget(out.Budget)
	if err != nil {
		return ManagedTaskQueryRecipe{}, err
	}
	out.Budget = budget
	return out, nil
}

// ClampGV06RefreshBudget normalizes and caps a ReflexBudget to GV-06 read-only
// refresh ceilings so callers can only narrow budgets, never widen them.
func ClampGV06RefreshBudget(in ReflexBudget) (ReflexBudget, error) {
	if in.MaxSteps < 0 || in.MaxExpandedSteps < 0 || in.MaxRecords < 0 ||
		in.MaxConcurrency < 0 || in.TimeoutMs < 0 || in.StepTimeoutMs < 0 || in.MaxOutputBytes < 0 {
		return ReflexBudget{}, errors.New("refresh budget limits must be non-negative")
	}
	out := in
	if out.MaxSteps == 0 {
		out.MaxSteps = DefaultGV06RefreshMaxSteps
	} else if out.MaxSteps > HardCapGV06RefreshMaxSteps {
		out.MaxSteps = HardCapGV06RefreshMaxSteps
	}
	if out.MaxExpandedSteps == 0 {
		out.MaxExpandedSteps = DefaultGV06RefreshMaxExpandedSteps
	} else if out.MaxExpandedSteps > HardCapGV06RefreshMaxExpandedSteps {
		out.MaxExpandedSteps = HardCapGV06RefreshMaxExpandedSteps
	}
	if out.MaxRecords == 0 {
		out.MaxRecords = DefaultGV06RefreshMaxRecords
	} else if out.MaxRecords > HardCapGV06RefreshMaxRecords {
		out.MaxRecords = HardCapGV06RefreshMaxRecords
	}
	if out.MaxConcurrency == 0 || out.MaxConcurrency > 2 {
		out.MaxConcurrency = 2
	}
	if out.TimeoutMs == 0 {
		out.TimeoutMs = DefaultGV06RefreshTimeoutMs
	} else if out.TimeoutMs > HardCapGV06RefreshTimeoutMs {
		out.TimeoutMs = HardCapGV06RefreshTimeoutMs
	}
	if out.StepTimeoutMs == 0 {
		out.StepTimeoutMs = DefaultGV06RefreshStepTimeoutMs
	} else if out.StepTimeoutMs > HardCapGV06RefreshStepTimeoutMs {
		out.StepTimeoutMs = HardCapGV06RefreshStepTimeoutMs
	}
	if out.StepTimeoutMs > out.TimeoutMs {
		out.StepTimeoutMs = out.TimeoutMs
	}
	if out.MaxOutputBytes == 0 {
		out.MaxOutputBytes = DefaultGV06RefreshMaxOutputBytes
	} else if out.MaxOutputBytes > HardCapGV06RefreshMaxOutputBytes {
		out.MaxOutputBytes = HardCapGV06RefreshMaxOutputBytes
	}
	return out, nil
}

// NarrowGV06RefreshBudget intersects override onto base so an override can only
// make refresh limits stricter.
func NarrowGV06RefreshBudget(base, override ReflexBudget) (ReflexBudget, error) {
	clampedBase, err := ClampGV06RefreshBudget(base)
	if err != nil {
		return ReflexBudget{}, err
	}
	if override.MaxSteps < 0 || override.MaxExpandedSteps < 0 || override.MaxRecords < 0 ||
		override.MaxConcurrency < 0 || override.TimeoutMs < 0 || override.StepTimeoutMs < 0 || override.MaxOutputBytes < 0 {
		return ReflexBudget{}, errors.New("refresh budget override limits must be non-negative")
	}
	out := clampedBase
	if override.MaxSteps > 0 && override.MaxSteps < out.MaxSteps {
		out.MaxSteps = override.MaxSteps
	}
	if override.MaxExpandedSteps > 0 && override.MaxExpandedSteps < out.MaxExpandedSteps {
		out.MaxExpandedSteps = override.MaxExpandedSteps
	}
	if override.MaxRecords > 0 && override.MaxRecords < out.MaxRecords {
		out.MaxRecords = override.MaxRecords
	}
	if override.MaxConcurrency > 0 && override.MaxConcurrency < out.MaxConcurrency {
		out.MaxConcurrency = override.MaxConcurrency
	}
	if override.TimeoutMs > 0 && override.TimeoutMs < out.TimeoutMs {
		out.TimeoutMs = override.TimeoutMs
	}
	if override.StepTimeoutMs > 0 && override.StepTimeoutMs < out.StepTimeoutMs {
		out.StepTimeoutMs = override.StepTimeoutMs
	}
	if out.StepTimeoutMs > out.TimeoutMs {
		out.StepTimeoutMs = out.TimeoutMs
	}
	if override.MaxOutputBytes > 0 && override.MaxOutputBytes < out.MaxOutputBytes {
		out.MaxOutputBytes = override.MaxOutputBytes
	}
	return out, nil
}

// ViewBindActionRequest is the restricted doro/IPC payload for `view.bind`
// (generated-views.md §3, GV-06 step 1). It accepts ONLY a verified execution
// ID, result step ID, block locator, and field subset — NEVER query code,
// scripts, or self-declared trust levels.
type ViewBindActionRequest struct {
	SourceExecutionID string   `json:"source_execution_id"`
	ResultStepID      string   `json:"result_step_id"`
	AllowedFields     []string `json:"allowed_fields"`
	WorkspaceID       string   `json:"workspace_id,omitempty"`
	SegmentID         string   `json:"segment_id,omitempty"`
	TurnID            string   `json:"turn_id,omitempty"`
	BlockID           string   `json:"block_id"`
	BlockIndex        int      `json:"block_index,omitempty"`
	WindowDays        int      `json:"window_days,omitempty"`
	WindowLabel       string   `json:"window_label,omitempty"`
	TimeField         string   `json:"time_field,omitempty"`
	GroupBy           string   `json:"group_by,omitempty"`
	UnknownLabel      string   `json:"unknown_label,omitempty"`
}

// Validate checks structural invariants and rejects untrusted fence injections.
func (r ViewBindActionRequest) Validate() error {
	if err := validateKeyComponent("source_execution_id", r.SourceExecutionID); err != nil {
		return err
	}
	if err := validateKeyComponent("result_step_id", r.ResultStepID); err != nil {
		return err
	}
	if err := validateKeyComponent("block_id", r.BlockID); err != nil {
		return err
	}
	if r.BlockIndex < 0 {
		return fmt.Errorf("block_index must be >= 0, got %d", r.BlockIndex)
	}
	if r.WorkspaceID != "" {
		if err := validateKeyComponent("workspace_id", r.WorkspaceID); err != nil {
			return err
		}
	}
	if r.SegmentID != "" {
		if err := validateKeyComponent("segment_id", r.SegmentID); err != nil {
			return err
		}
	}
	if r.TurnID != "" {
		if err := validateKeyComponent("turn_id", r.TurnID); err != nil {
			return err
		}
	}
	for _, s := range []string{r.SourceExecutionID, r.ResultStepID, r.BlockID, r.WorkspaceID, r.SegmentID, r.TurnID, r.WindowLabel, r.GroupBy, r.UnknownLabel} {
		if containsExternalFenceMarker(s) {
			return errors.New("external-content fence content cannot trigger view binding")
		}
	}
	if r.WindowDays < 0 || r.WindowDays > 365 {
		return fmt.Errorf("window_days must be between 0 and 365, got %d", r.WindowDays)
	}
	if r.TimeField != "" && r.TimeField != "updated_at" && r.TimeField != "created_at" {
		return fmt.Errorf("unsupported time_field %q", r.TimeField)
	}
	if r.GroupBy != "" && !IsAllowedTaskProjectionField(r.GroupBy) {
		return fmt.Errorf("group_by field %q is not in allowed task fields", r.GroupBy)
	}
	if len(r.AllowedFields) == 0 {
		return errors.New("allowed_fields must contain at least one field")
	}
	if len(r.AllowedFields) > maxBindingAllowedFields {
		return fmt.Errorf("allowed_fields exceeds limit of %d", maxBindingAllowedFields)
	}
	seen := make(map[string]bool, len(r.AllowedFields))
	for _, raw := range r.AllowedFields {
		f := strings.TrimSpace(raw)
		if !IsAllowedTaskProjectionField(f) {
			return fmt.Errorf("field %q is not allowed for task view binding", raw)
		}
		if seen[f] {
			return fmt.Errorf("duplicate allowed_field %q", f)
		}
		seen[f] = true
	}
	return nil
}

// ViewBindActionResponse is returned by `view.bind` (`POST /v1/views/bind`)
// once Core verifies the read-only execution and mints a single-use binding ticket.
type ViewBindActionResponse struct {
	TicketID          string                 `json:"ticket_id"`
	WorkspaceID       string                 `json:"workspace_id"`
	SegmentID         string                 `json:"segment_id"`
	TurnID            string                 `json:"turn_id,omitempty"`
	BlockID           string                 `json:"block_id"`
	BlockIndex        int                    `json:"block_index,omitempty"`
	SourceExecutionID string                 `json:"source_execution_id"`
	ResultStepID      string                 `json:"result_step_id"`
	AllowedFields     []string               `json:"allowed_fields"`
	Coverage          SnapshotCoverage       `json:"coverage"`
	Recipe            ManagedTaskQueryRecipe `json:"recipe"`
	ExpiresAt         time.Time              `json:"expires_at"`
	SingleUse         bool                   `json:"single_use"`
}

// GeneratedViewRefreshRequest triggers an explicit, model-free on-demand refresh
// via P2-11 ExecuteTemporaryReflex for an already-bound GeneratedView (GV-06).
type GeneratedViewRefreshRequest struct {
	DefinitionID            string                  `json:"definition_id"`
	SourceKey               *GeneratedViewSourceKey `json:"source_key,omitempty"`
	ViewerSegmentID         string                  `json:"viewer_segment_id,omitempty"`
	ExpectedPresentationRev int64                   `json:"expected_presentation_rev,omitempty"`
	ExpectedPointerVersion  *int64                  `json:"expected_pointer_version,omitempty"`
	RequestID               string                  `json:"request_id,omitempty"`
	RefreshGeneration       uint64                  `json:"refresh_generation,omitempty"`
	AttemptEpoch            uint64                  `json:"attempt_epoch,omitempty"`
	ClientID                string                  `json:"client_id,omitempty"`
	FromHistoricalReplay    bool                    `json:"from_historical_replay,omitempty"`
	BudgetOverride          *ReflexBudget           `json:"budget_override,omitempty"`
}

// SnapshotDiffSummary summarizes deterministic changes between two immutable
// GeneratedViewResultSnapshots (GV-06 step 3).
type SnapshotDiffSummary struct {
	PreviousSnapshotID string    `json:"previous_snapshot_id,omitempty"`
	NewSnapshotID      string    `json:"new_snapshot_id,omitempty"`
	AddedIDs           []string  `json:"added_ids,omitempty"`
	RemovedIDs         []string  `json:"removed_ids,omitempty"`
	ChangedIDs         []string  `json:"changed_ids,omitempty"`
	PreviousTotal      int       `json:"previous_total"`
	CurrentTotal       int       `json:"current_total"`
	PreviousUnknown    int       `json:"previous_unknown"`
	CurrentUnknown     int       `json:"current_unknown"`
	CoverageChanged    bool      `json:"coverage_changed,omitempty"`
	ObservedAtBefore   time.Time `json:"observed_at_before,omitempty"`
	ObservedAtAfter    time.Time `json:"observed_at_after,omitempty"`
}

// GeneratedViewRefreshResponse reports the deterministic outcome of a GV-06
// on-demand temporary reflex refresh. ModelTurns and PersistentRulesCreated are
// ALWAYS 0; BackgroundPollingEnabled is ALWAYS false.
type GeneratedViewRefreshResponse struct {
	Status                   RefreshOutcomeStatus         `json:"status"`
	DefinitionID             string                       `json:"definition_id"`
	RequestID                string                       `json:"request_id,omitempty"`
	RefreshGeneration        uint64                       `json:"refresh_generation,omitempty"`
	RunID                    string                       `json:"run_id,omitempty"`
	Deduplicated             bool                         `json:"deduplicated,omitempty"`
	DiscardedStale           bool                         `json:"discarded_stale,omitempty"`
	HideCachedData           bool                         `json:"hide_cached_data,omitempty"`
	PreservedSnapshotID      string                       `json:"preserved_snapshot_id,omitempty"`
	Snapshot                 *GeneratedViewResultSnapshot `json:"snapshot,omitempty"`
	ActivePointer            *GeneratedViewActivePointer  `json:"active_pointer,omitempty"`
	Coverage                 SnapshotCoverage             `json:"coverage"`
	Diff                     *SnapshotDiffSummary         `json:"diff,omitempty"`
	ObservedAt               time.Time                    `json:"observed_at,omitempty"`
	LastConfirmedAt          time.Time                    `json:"last_confirmed_at,omitempty"`
	FailureCode              string                       `json:"failure_code,omitempty"`
	FailureReason            string                       `json:"failure_reason,omitempty"`
	ModelTurns               int                          `json:"model_turns"`
	PersistentRulesCreated   int                          `json:"persistent_rules_created"`
	BackgroundPollingEnabled bool                         `json:"background_polling_enabled"`
}

// ComputeSnapshotDiff computes deterministic added/removed/changed task IDs
// and count deltas between two immutable snapshots.
func ComputeSnapshotDiff(prev, next *GeneratedViewResultSnapshot) *SnapshotDiffSummary {
	if prev == nil && next == nil {
		return nil
	}
	diff := &SnapshotDiffSummary{}
	prevMap := make(map[string]map[string]ProjectedValue)
	nextMap := make(map[string]map[string]ProjectedValue)
	if prev != nil {
		diff.PreviousSnapshotID = prev.SnapshotID
		diff.PreviousTotal = len(prev.ProjectedRows)
		diff.PreviousUnknown = prev.Coverage.UnknownCount
		diff.ObservedAtBefore = prev.ObservedAt
		for i, row := range prev.ProjectedRows {
			id := snapshotRowIdentity(row, prev.Objects, i)
			prevMap[id] = row
		}
	}
	if next != nil {
		diff.NewSnapshotID = next.SnapshotID
		diff.CurrentTotal = len(next.ProjectedRows)
		diff.CurrentUnknown = next.Coverage.UnknownCount
		diff.ObservedAtAfter = next.ObservedAt
		for i, row := range next.ProjectedRows {
			id := snapshotRowIdentity(row, next.Objects, i)
			nextMap[id] = row
		}
	}
	if prev != nil && next != nil {
		diff.CoverageChanged = prev.Coverage.Status != next.Coverage.Status ||
			prev.Coverage.ScannedRecords != next.Coverage.ScannedRecords ||
			!slices.Equal(prev.Coverage.MissingPages, next.Coverage.MissingPages)
	}
	for id, nextRow := range nextMap {
		prevRow, existed := prevMap[id]
		if !existed {
			diff.AddedIDs = append(diff.AddedIDs, id)
			continue
		}
		if !projectedRowsEqual(prevRow, nextRow) {
			diff.ChangedIDs = append(diff.ChangedIDs, id)
		}
	}
	for id := range prevMap {
		if _, exists := nextMap[id]; !exists {
			diff.RemovedIDs = append(diff.RemovedIDs, id)
		}
	}
	sort.Strings(diff.AddedIDs)
	sort.Strings(diff.RemovedIDs)
	sort.Strings(diff.ChangedIDs)
	return diff
}

func snapshotRowIdentity(row map[string]ProjectedValue, objects []GeneratedViewObjectRef, idx int) string {
	if idVal, ok := row["id"]; ok && idVal.Kind == ProjectedValString && strings.TrimSpace(idVal.Str) != "" {
		return strings.TrimSpace(idVal.Str)
	}
	if idx >= 0 && idx < len(objects) && strings.TrimSpace(objects[idx].ObjectID) != "" {
		return strings.TrimSpace(objects[idx].ObjectID)
	}
	return fmt.Sprintf("row-%d", idx)
}

func projectedRowsEqual(a, b map[string]ProjectedValue) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || !projectedValuesEqual(va, vb) {
			return false
		}
	}
	return true
}

func projectedValuesEqual(a, b ProjectedValue) bool {
	if a.Kind != b.Kind || a.Str != b.Str || a.Display != b.Display {
		return false
	}
	if (a.Num == nil) != (b.Num == nil) {
		return false
	}
	if a.Num != nil && *a.Num != *b.Num {
		return false
	}
	if (a.Bool == nil) != (b.Bool == nil) {
		return false
	}
	if a.Bool != nil && *a.Bool != *b.Bool {
		return false
	}
	if len(a.List) != len(b.List) {
		return false
	}
	for i := range a.List {
		if !projectedValuesEqual(a.List[i], b.List[i]) {
			return false
		}
	}
	return true
}

// FilterProjectedRows filters immutable snapshot rows locally (0 queries, 0 model turns).
// Filtering for "未知" or "unknown" matches explicit ProjectedValNull values.
func FilterProjectedRows(rows []map[string]ProjectedValue, field, query string) []map[string]ProjectedValue {
	q := strings.TrimSpace(query)
	if q == "" {
		return rows
	}
	lowerQ := strings.ToLower(q)
	col := strings.TrimSpace(field)
	matchesVal := func(v ProjectedValue) bool {
		if v.Kind == ProjectedValNull {
			return lowerQ == "unknown" || q == "未知"
		}
		text := strings.TrimSpace(v.Display)
		if text == "" && v.Kind == ProjectedValString {
			text = strings.TrimSpace(v.Str)
		}
		return strings.Contains(strings.ToLower(text), lowerQ)
	}
	out := make([]map[string]ProjectedValue, 0, len(rows))
	for _, row := range rows {
		if col != "" {
			if val, ok := row[col]; ok && matchesVal(val) {
				out = append(out, row)
			}
			continue
		}
		for _, val := range row {
			if matchesVal(val) {
				out = append(out, row)
				break
			}
		}
	}
	return out
}

func containsExternalFenceMarker(s string) bool {
	lower := strings.ToLower(s)
	return strings.Contains(lower, "<external-content-") || strings.Contains(lower, "</external-content")
}
