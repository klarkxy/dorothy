package model

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// ViewInteractionKind classifies UI/system events on a GeneratedView so only an
// explicit master send can attach a frozen dialogue reference, write a master
// history record, or enter D163 foreground preemption (D168, GV-04).
type ViewInteractionKind string

const (
	ViewInteractionScroll            ViewInteractionKind = "ui_scroll"
	ViewInteractionInput             ViewInteractionKind = "ui_input"
	ViewInteractionFilter            ViewInteractionKind = "ui_filter"
	ViewInteractionSort              ViewInteractionKind = "ui_sort"
	ViewInteractionPin               ViewInteractionKind = "ui_pin"
	ViewInteractionManualRefresh     ViewInteractionKind = "ui_manual_refresh"
	ViewInteractionDraftAttach       ViewInteractionKind = "draft_attach"
	ViewInteractionBackgroundReceipt ViewInteractionKind = "background_receipt"
	ViewInteractionReminder          ViewInteractionKind = "reminder"
	ViewInteractionDream             ViewInteractionKind = "dream"
	ViewInteractionExplicitSend      ViewInteractionKind = "explicit_send"
)

// AttachesDialogueRef reports whether this interaction may bind a frozen
// dialogue reference to a model turn (GV-04 step 1).
func (k ViewInteractionKind) AttachesDialogueRef() bool {
	return k == ViewInteractionExplicitSend
}

// WritesMasterHistory reports whether this interaction writes a verbatim master
// message into segment history (generated-views.md §5).
func (k ViewInteractionKind) WritesMasterHistory() bool {
	return k == ViewInteractionExplicitSend
}

// CanTriggerPreemption reports whether this interaction may enter D163 passive
// foreground preemption (generated-views.md §5).
func (k ViewInteractionKind) CanTriggerPreemption() bool {
	return k == ViewInteractionExplicitSend
}

// StartsModelTurn reports whether this interaction may initiate a new model turn.
func (k ViewInteractionKind) StartsModelTurn() bool {
	return k == ViewInteractionExplicitSend
}

// FrozenGeneratedViewRef pins the exact target coordinates of a GeneratedView
// reference at explicit master send time so subsequent UI edits, card switches,
// presentation revisions, or workspace switches NEVER drift the target
// (D167, D168, GV-04-1).
type FrozenGeneratedViewRef struct {
	RefID                 string                  `json:"ref_id"`
	RequestID             string                  `json:"request_id"`
	ClientID              string                  `json:"client_id,omitempty"`
	ViewInstanceID        string                  `json:"view_instance_id,omitempty"`
	ViewGeneration        uint64                  `json:"view_generation,omitempty"`
	TriggerKind           ViewInteractionKind     `json:"trigger_kind"`
	WorkspaceID           string                  `json:"workspace_id"`
	RequestSegmentID      string                  `json:"request_segment_id"`
	RequestControlVersion int64                   `json:"request_control_version,omitempty"`
	SourceKey             GeneratedViewSourceKey  `json:"source_key"`
	DefinitionID          string                  `json:"definition_id"`
	PresentationRev       int64                   `json:"presentation_rev"`
	SnapshotID            string                  `json:"snapshot_id"`
	ObjectRef             *GeneratedViewObjectRef `json:"object_ref,omitempty"`
	SelectionAnchor       string                  `json:"selection_anchor,omitempty"`
	GrantID               string                  `json:"grant_id,omitempty"`
	TrustLevel            GeneratedViewTrustLevel `json:"trust_level"`
	ObservedAt            time.Time               `json:"observed_at,omitempty"`
	FrozenAt              time.Time               `json:"frozen_at"`
}

// Clone returns a deep copy of FrozenGeneratedViewRef.
func (r FrozenGeneratedViewRef) Clone() FrozenGeneratedViewRef {
	cp := r
	if r.ObjectRef != nil {
		obj := *r.ObjectRef
		cp.ObjectRef = &obj
	}
	return cp
}

// Validate checks structural invariants on a frozen dialogue reference.
func (r FrozenGeneratedViewRef) Validate() error {
	if err := validateKeyComponent("request_id", r.RequestID); err != nil {
		return err
	}
	if !r.TriggerKind.AttachesDialogueRef() {
		return fmt.Errorf("trigger_kind %q cannot freeze a dialogue reference", r.TriggerKind)
	}
	if err := validateKeyComponent("workspace_id", r.WorkspaceID); err != nil {
		return err
	}
	if err := validateKeyComponent("request_segment_id", r.RequestSegmentID); err != nil {
		return err
	}
	if err := r.SourceKey.Validate(); err != nil {
		return fmt.Errorf("source_key: %w", err)
	}
	if r.SourceKey.WorkspaceID != r.WorkspaceID {
		return fmt.Errorf("workspace_id %q must match source_key.workspace_id %q", r.WorkspaceID, r.SourceKey.WorkspaceID)
	}
	if err := validateKeyComponent("definition_id", r.DefinitionID); err != nil {
		return err
	}
	if r.PresentationRev < 1 {
		return fmt.Errorf("presentation_rev must be >= 1, got %d", r.PresentationRev)
	}
	if err := validateKeyComponent("snapshot_id", r.SnapshotID); err != nil {
		return err
	}
	if r.ObjectRef != nil {
		if strings.TrimSpace(r.ObjectRef.ObjectID) == "" {
			return errors.New("object_ref.object_id is required when object_ref is present")
		}
		if r.ObjectRef.WorkspaceID != "" && r.ObjectRef.WorkspaceID != r.WorkspaceID {
			return fmt.Errorf("object_ref.workspace_id %q does not match frozen workspace_id %q", r.ObjectRef.WorkspaceID, r.WorkspaceID)
		}
		if r.ObjectRef.AttemptNo < 0 {
			return fmt.Errorf("object_ref.attempt_no must be >= 0, got %d", r.ObjectRef.AttemptNo)
		}
	}
	return nil
}

// GeneratedViewRevisionProposalStatus tracks the lifecycle of a presentation
// revision proposal (GV-04 step 2).
type GeneratedViewRevisionProposalStatus string

const (
	ProposalStatusPending    GeneratedViewRevisionProposalStatus = "pending"
	ProposalStatusAccepted   GeneratedViewRevisionProposalStatus = "accepted"
	ProposalStatusRejected   GeneratedViewRevisionProposalStatus = "rejected"
	ProposalStatusConflict   GeneratedViewRevisionProposalStatus = "conflict"
	ProposalStatusSuperseded GeneratedViewRevisionProposalStatus = "superseded"
)

// PresentationRevisionLostInput reports one master-edited local control input
// that would be invalidated or dropped if a presentation revision is accepted.
type PresentationRevisionLostInput struct {
	ControlID    string          `json:"control_id"`
	Label        string          `json:"label,omitempty"`
	Reason       string          `json:"reason"`
	CurrentValue *ProjectedValue `json:"current_value,omitempty"`
}

// PresentationRevisionDiff is the deterministic preview computed before master
// accepts a presentation revision proposal (generated-views.md §4.4, GV-04 step 2).
type PresentationRevisionDiff struct {
	BaseRevision         int64                           `json:"base_revision"`
	BasePointerVersion   int64                           `json:"base_pointer_version"`
	TitleBefore          string                          `json:"title_before,omitempty"`
	TitleAfter           string                          `json:"title_after,omitempty"`
	AddedControls        []string                        `json:"added_controls,omitempty"`
	RemovedControls      []string                        `json:"removed_controls,omitempty"`
	PreservedControls    []string                        `json:"preserved_controls,omitempty"`
	IncompatibleControls map[string]string               `json:"incompatible_controls,omitempty"`
	LostUserInputs       []PresentationRevisionLostInput `json:"lost_user_inputs,omitempty"`
	FieldOrderBefore     []string                        `json:"field_order_before,omitempty"`
	FieldOrderAfter      []string                        `json:"field_order_after,omitempty"`
	AddedColumns         []string                        `json:"added_columns,omitempty"`
	RemovedColumns       []string                        `json:"removed_columns,omitempty"`
	ColumnsReordered     bool                            `json:"columns_reordered,omitempty"`
	NodeCountBefore      int                             `json:"node_count_before"`
	NodeCountAfter       int                             `json:"node_count_after"`
	RequiresRebind       bool                            `json:"requires_rebind,omitempty"`
	RebindReasons        []string                        `json:"rebind_reasons,omitempty"`
}

// PresentationQueryTarget captures optional query-target metadata declared by a
// presentation proposal so Core can reject silent query/scope changes that must
// go through explicit rebind confirmation (generated-views.md §4.4, GV-04 step 2).
type PresentationQueryTarget struct {
	WorkspaceID       string     `json:"workspace_id,omitempty"`
	ActionName        ActionName `json:"action_name,omitempty"`
	SourceExecutionID string     `json:"source_execution_id,omitempty"`
	ResultStepID      string     `json:"result_step_id,omitempty"`
	WindowLabel       string     `json:"window_label,omitempty"`
	AllowedFields     []string   `json:"allowed_fields,omitempty"`
}

// GeneratedViewRevisionProposal represents a pending/resolved presentation-only
// revision proposal anchored strictly to an existing DefinitionID and SourceKey.
type GeneratedViewRevisionProposal struct {
	ProposalID             string                              `json:"proposal_id"`
	DefinitionID           string                              `json:"definition_id"`
	SourceKey              GeneratedViewSourceKey              `json:"source_key"`
	FrozenRefID            string                              `json:"frozen_ref_id,omitempty"`
	BasePresentationRev    int64                               `json:"base_presentation_rev"`
	BasePointerVersion     int64                               `json:"base_pointer_version"`
	BaseSnapshotID         string                              `json:"base_snapshot_id"`
	ProposedRawSource      string                              `json:"proposed_raw_source,omitempty"`
	ProposedLayout         NormalizedViewLayout                `json:"proposed_layout"`
	ChangeSummary          string                              `json:"change_summary,omitempty"`
	ProposedBy             string                              `json:"proposed_by,omitempty"`
	ClientID               string                              `json:"client_id,omitempty"`
	Diff                   PresentationRevisionDiff            `json:"diff"`
	Status                 GeneratedViewRevisionProposalStatus `json:"status"`
	AcceptedRevision       int64                               `json:"accepted_revision,omitempty"`
	ConflictPointerVersion int64                               `json:"conflict_pointer_version,omitempty"`
	ConflictDraftPreserved bool                                `json:"conflict_draft_preserved,omitempty"`
	RejectReason           string                              `json:"reject_reason,omitempty"`
	CreatedAt              time.Time                           `json:"created_at"`
	UpdatedAt              time.Time                           `json:"updated_at"`
}

// GeneratedViewHandoffRef is the strictly sanitized, non-granting cross-segment
// view provenance record allowed in segment handoffs, summary spines, and Dream
// scans (D162, D168, GV-04 step 3). It intentionally excludes selection anchors,
// form/control values, view instances, raw sources, and authorization grants.
type GeneratedViewHandoffRef struct {
	DefinitionID    string                  `json:"definition_id"`
	PresentationRev int64                   `json:"presentation_rev"`
	SnapshotID      string                  `json:"snapshot_id"`
	SourceKey       GeneratedViewSourceKey  `json:"source_key"`
	TrustLevel      GeneratedViewTrustLevel `json:"trust_level"`
	ObservedAt      time.Time               `json:"observed_at,omitempty"`
	RedactedSummary string                  `json:"redacted_summary"`
	GrantsAuthority bool                    `json:"grants_authority"`
}

// BackgroundViewReceipt archives a late background segment/task view receipt
// under its original object and attempt provenance without switching the active
// foreground segment or bringing stale cards into a new segment (GV-04).
type BackgroundViewReceipt struct {
	ReceiptID           string                  `json:"receipt_id"`
	SourceSegmentID     string                  `json:"source_segment_id"`
	SourceWorkspaceID   string                  `json:"source_workspace_id"`
	DefinitionID        string                  `json:"definition_id,omitempty"`
	SnapshotID          string                  `json:"snapshot_id,omitempty"`
	ObjectRef           *GeneratedViewObjectRef `json:"object_ref,omitempty"`
	AttemptID           string                  `json:"attempt_id,omitempty"`
	AttemptNo           int                     `json:"attempt_no,omitempty"`
	Summary             string                  `json:"summary"`
	ForegroundSegmentID string                  `json:"foreground_segment_id,omitempty"`
	ForegroundPreserved bool                    `json:"foreground_preserved"`
	RecordedAt          time.Time               `json:"recorded_at"`
}

// GeneratedViewAccessRevocation records a durable revocation targeting a grant,
// view definition, factual snapshot, business object, or workspace+caller pair.
// Storing revocations separately keeps factual snapshots and sealed archives
// permanently immutable while failing closed immediately on subsequent lookups.
type GeneratedViewAccessRevocation struct {
	RevocationID string    `json:"revocation_id"`
	GrantID      string    `json:"grant_id,omitempty"`
	DefinitionID string    `json:"definition_id,omitempty"`
	SnapshotID   string    `json:"snapshot_id,omitempty"`
	ObjectID     string    `json:"object_id,omitempty"`
	WorkspaceID  string    `json:"workspace_id,omitempty"`
	CallerID     string    `json:"caller_id,omitempty"`
	Reason       string    `json:"reason,omitempty"`
	RevokedBy    string    `json:"revoked_by,omitempty"`
	RevokedAt    time.Time `json:"revoked_at"`
}

// Matches reports whether this revocation blocks access for the given context.
// Every non-empty selector on the revocation must match (logical AND across
// populated fields so narrow revocations do not over-block unrelated resources).
func (rv GeneratedViewAccessRevocation) Matches(
	grantID, defID, snapID, objectID, workspaceID, callerID string,
) bool {
	hasSelector := false
	if rv.GrantID != "" {
		hasSelector = true
		if rv.GrantID != grantID {
			return false
		}
	}
	if rv.DefinitionID != "" {
		hasSelector = true
		if rv.DefinitionID != defID {
			return false
		}
	}
	if rv.SnapshotID != "" {
		hasSelector = true
		if rv.SnapshotID != snapID {
			return false
		}
	}
	if rv.ObjectID != "" {
		hasSelector = true
		if rv.ObjectID != objectID {
			return false
		}
	}
	if rv.WorkspaceID != "" {
		hasSelector = true
		if rv.WorkspaceID != workspaceID {
			return false
		}
	}
	if rv.CallerID != "" {
		hasSelector = true
		if rv.CallerID != callerID {
			return false
		}
	}
	return hasSelector
}

// ComputePresentationRevisionDiff deterministically computes control compatibility,
// lost local user inputs, column/field order changes, and query-target rebind
// requirements between baseRev/baseSnap and proposedLayout (GV-04 step 2).
func ComputePresentationRevisionDiff(
	baseRev GeneratedViewDefinitionRevision,
	basePointerVersion int64,
	baseSnap *GeneratedViewResultSnapshot,
	proposedLayout NormalizedViewLayout,
	currentLocalValues map[string]ProjectedValue,
	proposedTarget *PresentationQueryTarget,
) PresentationRevisionDiff {
	diff := PresentationRevisionDiff{
		BaseRevision:       baseRev.Revision,
		BasePointerVersion: basePointerVersion,
		TitleBefore:        baseRev.Layout.Title,
		TitleAfter:         proposedLayout.Title,
		NodeCountBefore:    baseRev.Layout.Stats.NodeCount,
		NodeCountAfter:     proposedLayout.Stats.NodeCount,
	}

	baseControls := make(map[string]ControlDescriptor, len(baseRev.Layout.Controls))
	for _, c := range baseRev.Layout.Controls {
		id := c.EffectiveID()
		if id != "" {
			baseControls[id] = c
		}
	}
	nextControls := make(map[string]ControlDescriptor, len(proposedLayout.Controls))
	for _, c := range proposedLayout.Controls {
		id := c.EffectiveID()
		if id != "" {
			nextControls[id] = c
		}
	}

	for id := range nextControls {
		if _, ok := baseControls[id]; !ok {
			diff.AddedControls = append(diff.AddedControls, id)
		}
	}
	slices.Sort(diff.AddedControls)

	baseControlIDs := make([]string, 0, len(baseControls))
	for id := range baseControls {
		baseControlIDs = append(baseControlIDs, id)
	}
	slices.Sort(baseControlIDs)

	for _, id := range baseControlIDs {
		oldCtrl := baseControls[id]
		newCtrl, stillExists := nextControls[id]
		curVal, hasUserEdit := currentLocalValues[id]

		if !stillExists {
			diff.RemovedControls = append(diff.RemovedControls, id)
			if hasUserEdit {
				valCopy := curVal.Clone()
				diff.LostUserInputs = append(diff.LostUserInputs, PresentationRevisionLostInput{
					ControlID:    id,
					Label:        oldCtrl.Label,
					Reason:       "control_removed",
					CurrentValue: &valCopy,
				})
			}
			continue
		}

		compat, reason := oldCtrl.CompatibleWith(newCtrl)
		if !compat {
			if diff.IncompatibleControls == nil {
				diff.IncompatibleControls = make(map[string]string)
			}
			diff.IncompatibleControls[id] = reason
			if hasUserEdit {
				valCopy := curVal.Clone()
				diff.LostUserInputs = append(diff.LostUserInputs, PresentationRevisionLostInput{
					ControlID:    id,
					Label:        oldCtrl.Label,
					Reason:       reason,
					CurrentValue: &valCopy,
				})
			}
			continue
		}

		if hasUserEdit {
			if err := newCtrl.ValidateValue(curVal); err != nil {
				if diff.IncompatibleControls == nil {
					diff.IncompatibleControls = make(map[string]string)
				}
				diff.IncompatibleControls[id] = "value_out_of_range: " + err.Error()
				valCopy := curVal.Clone()
				diff.LostUserInputs = append(diff.LostUserInputs, PresentationRevisionLostInput{
					ControlID:    id,
					Label:        oldCtrl.Label,
					Reason:       "value_out_of_range: " + err.Error(),
					CurrentValue: &valCopy,
				})
				continue
			}
		}
		diff.PreservedControls = append(diff.PreservedControls, id)
	}

	diff.FieldOrderBefore = extractLayoutFieldOrder(baseRev.Layout)
	diff.FieldOrderAfter = extractLayoutFieldOrder(proposedLayout)

	beforeSet := make(map[string]bool, len(diff.FieldOrderBefore))
	for _, f := range diff.FieldOrderBefore {
		beforeSet[f] = true
	}
	afterSet := make(map[string]bool, len(diff.FieldOrderAfter))
	for _, f := range diff.FieldOrderAfter {
		afterSet[f] = true
		if !beforeSet[f] {
			diff.AddedColumns = append(diff.AddedColumns, f)
		}
	}
	for _, f := range diff.FieldOrderBefore {
		if !afterSet[f] {
			diff.RemovedColumns = append(diff.RemovedColumns, f)
		}
	}
	// Detect pure ordering changes among shared fields.
	var commonBefore, commonAfter []string
	for _, f := range diff.FieldOrderBefore {
		if afterSet[f] {
			commonBefore = append(commonBefore, f)
		}
	}
	for _, f := range diff.FieldOrderAfter {
		if beforeSet[f] {
			commonAfter = append(commonAfter, f)
		}
	}
	diff.ColumnsReordered = !slices.Equal(commonBefore, commonAfter)

	// Rebind guard: verify query target & approved fields did not expand or shift.
	var rebindReasons []string
	var approvedSet map[string]bool
	if baseSnap != nil && len(baseSnap.ApprovedFields) > 0 {
		approvedSet = make(map[string]bool, len(baseSnap.ApprovedFields))
		for _, f := range baseSnap.ApprovedFields {
			approvedSet[strings.TrimSpace(f)] = true
		}
	}
	if len(approvedSet) > 0 {
		for _, fm := range proposedLayout.FieldMappings {
			sf := strings.TrimSpace(fm.SourceField)
			if sf != "" && !approvedSet[sf] {
				rebindReasons = append(rebindReasons, fmt.Sprintf("unapproved_source_field:%s", sf))
			}
		}
		for _, colKey := range extractTableColumnKeys(proposedLayout.Root) {
			if colKey != "" && !approvedSet[colKey] {
				rebindReasons = append(rebindReasons, fmt.Sprintf("unapproved_table_column:%s", colKey))
			}
		}
	}
	if proposedTarget != nil {
		if ws := strings.TrimSpace(proposedTarget.WorkspaceID); ws != "" && ws != baseRev.SourceKey.WorkspaceID {
			rebindReasons = append(rebindReasons, fmt.Sprintf("workspace_changed:%s->%s", baseRev.SourceKey.WorkspaceID, ws))
		}
		if baseSnap != nil {
			if baseSnap.Binding != nil {
				if proposedTarget.ActionName != "" && proposedTarget.ActionName != baseSnap.Binding.ActionName {
					rebindReasons = append(rebindReasons, fmt.Sprintf("action_changed:%s->%s", baseSnap.Binding.ActionName, proposedTarget.ActionName))
				}
				if execID := strings.TrimSpace(proposedTarget.SourceExecutionID); execID != "" && execID != baseSnap.Binding.SourceExecutionID {
					rebindReasons = append(rebindReasons, "source_execution_changed")
				}
				if stepID := strings.TrimSpace(proposedTarget.ResultStepID); stepID != "" && stepID != baseSnap.Binding.ResultStepID {
					rebindReasons = append(rebindReasons, "result_step_changed")
				}
			} else if proposedTarget.ActionName != "" || strings.TrimSpace(proposedTarget.SourceExecutionID) != "" {
				rebindReasons = append(rebindReasons, "static_view_cannot_bind_query_via_presentation_revision")
			}
			if wl := strings.TrimSpace(proposedTarget.WindowLabel); wl != "" && baseSnap.Coverage.WindowLabel != "" && wl != baseSnap.Coverage.WindowLabel {
				rebindReasons = append(rebindReasons, fmt.Sprintf("window_changed:%s->%s", baseSnap.Coverage.WindowLabel, wl))
			}
			if len(proposedTarget.AllowedFields) > 0 {
				if len(approvedSet) == 0 {
					rebindReasons = append(rebindReasons, "query_fields_added_without_binding")
				} else {
					for _, f := range proposedTarget.AllowedFields {
						f = strings.TrimSpace(f)
						if f != "" && !approvedSet[f] {
							rebindReasons = append(rebindReasons, fmt.Sprintf("query_field_expanded:%s", f))
						}
					}
				}
			}
		}
	}
	if len(rebindReasons) > 0 {
		slices.Sort(rebindReasons)
		diff.RequiresRebind = true
		diff.RebindReasons = slices.Compact(rebindReasons)
	}

	return diff
}

func extractLayoutFieldOrder(layout NormalizedViewLayout) []string {
	if len(layout.FieldMappings) > 0 {
		out := make([]string, 0, len(layout.FieldMappings))
		for _, fm := range layout.FieldMappings {
			key := strings.TrimSpace(fm.SourceField)
			if key == "" {
				key = strings.TrimSpace(fm.ColumnKey)
			}
			if key == "" {
				key = strings.TrimSpace(fm.SlotID)
			}
			if key != "" {
				out = append(out, key)
			}
		}
		return out
	}
	var cols []string
	var walk func(n *ProjectedNode)
	walk = func(n *ProjectedNode) {
		if n == nil {
			return
		}
		if n.Type == ProjectedNodeTable {
			for _, col := range n.Columns {
				k := strings.TrimSpace(col.Key)
				if k == "" {
					k = strings.TrimSpace(col.Label)
				}
				if k != "" {
					cols = append(cols, k)
				}
			}
		}
		for i := range n.Children {
			walk(&n.Children[i])
		}
	}
	walk(layout.Root)
	return cols
}

func extractTableColumnKeys(root *ProjectedNode) []string {
	var keys []string
	var walk func(n *ProjectedNode)
	walk = func(n *ProjectedNode) {
		if n == nil {
			return
		}
		if n.Type == ProjectedNodeTable {
			for _, col := range n.Columns {
				if k := strings.TrimSpace(col.Key); k != "" {
					keys = append(keys, k)
				}
			}
		}
		for i := range n.Children {
			walk(&n.Children[i])
		}
	}
	walk(root)
	return keys
}
