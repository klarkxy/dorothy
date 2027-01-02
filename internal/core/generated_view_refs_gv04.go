package core

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

// GV-04 sentinel errors for frozen dialogue references, presentation revision
// proposals, optimistic CAS conflicts, revocations, and Segment DAG isolation.
var (
	ErrViewRefInvalid              = errors.New("core: invalid generated view reference request")
	ErrViewRefNotFound             = errors.New("core: generated view or reference not found")
	ErrViewRefNotExplicitSend      = errors.New("core: only explicit master send may attach a frozen view reference")
	ErrViewRefUnauthorized         = errors.New("core: caller is not authorized for generated view reference")
	ErrViewRefRevoked              = errors.New("core: generated view access has been revoked; relocate target")
	ErrViewRefWorkspaceOutOfScope  = errors.New("core: generated view workspace is outside caller scope")
	ErrViewRefSegmentUnreachable   = errors.New("core: generated view segment is unreachable in Segment DAG")
	ErrViewRefPostForkAnchor       = errors.New("core: generated view message occurred after segment fork anchor")
	ErrViewRefSegmentSealed        = errors.New("core: sealed or cancelled segment is permanently read-only")
	ErrViewRefControlConflict      = errors.New("core: segment control version or takeover conflict")
	ErrViewRefNeedsRelocate        = errors.New("core: frozen view target can no longer be verified; relocate required")
	ErrPresentationRebindRequired  = errors.New("core: presentation revision changes query target or field scope; explicit rebind required")
	ErrPresentationVersionConflict = errors.New("core: presentation revision pointer version conflict; master draft preserved")
	ErrPresentationNotAllowed      = errors.New("core: presentation revision rejected")
)

var (
	gvSecretBearerRe    = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]{8,}`)
	gvSecretOwnerEnvRe  = regexp.MustCompile(`(?i)\b(?:DOROTHY|DORO)_OWNER_TOKEN\s*=\s*[^\s"']+`)
	gvSecretKeyAssignRe = regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?token|secret|password|token)\s*[:=]\s*["']?[^\s"',;]{6,}["']?`)
	gvSecretPrefixRe    = regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{12,}|ghp_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{16,}|seg_[0-9a-f]{16,}|view_[0-9a-f]{16,}|reflex_[0-9a-f]{16,})`)
)

// FreezeGeneratedViewRefRequest freezes a GeneratedView reference at explicit
// master send time (extending FreezeTargetForRequest semantics into Core for GV-04).
type FreezeGeneratedViewRefRequest struct {
	RequestID        string
	ClientID         string
	ViewInstanceID   string
	ViewGeneration   uint64
	TriggerKind      model.ViewInteractionKind
	WorkspaceID      string
	RequestSegmentID string
	DefinitionID     string
	SourceKey        *model.GeneratedViewSourceKey
	PresentationRev  int64 // optional: defaults to active pointer rev (or historical if UseHistorical=true)
	SnapshotID       string
	UseHistorical    bool
	ObjectRef        *model.GeneratedViewObjectRef
	SelectionAnchor  string
}

// ResolveFrozenViewRefRequest resolves a previously frozen dialogue reference
// with mandatory live re-verification of caller auth, revocations, workspace
// scope, Segment DAG reachability, and optional control version fencing.
type ResolveFrozenViewRefRequest struct {
	RefID                 string
	RequestID             string
	ViewerSegmentID       string
	NeedSnapshotData      bool // false => reference-only first; true => include immutable snapshot projection
	EnforceControlVersion bool
	FromPinnedEntry       bool // pinned entries NEVER expand segment/workspace scope
}

// ResolvedFrozenViewRef is the verified resolution payload for a frozen ref.
// It never executes new queries or model turns and never drifts to another card.
type ResolvedFrozenViewRef struct {
	Ref              model.FrozenGeneratedViewRef          `json:"ref"`
	Presentation     model.GeneratedViewDefinitionRevision `json:"presentation"`
	Snapshot         model.GeneratedViewResultSnapshot     `json:"snapshot"`
	Mode             string                                `json:"mode"` // "reference_only" or "snapshot_projection"
	RedactedSummary  string                                `json:"redacted_summary"`
	ProjectedMatches []map[string]model.ProjectedValue     `json:"projected_matches,omitempty"`
	QueryExecuted    bool                                  `json:"query_executed"`
	ModelTurns       int                                   `json:"model_turns"`
	NeedsRelocate    bool                                  `json:"needs_relocate,omitempty"`
	OfflineReadable  bool                                  `json:"offline_readable"`
}

// ResolveViewInSegmentRequest resolves a view in historical or active mode
// strictly inside a segment's DAG reachability and workspace/permission scope.
type ResolveViewInSegmentRequest struct {
	SourceKey       *model.GeneratedViewSourceKey
	DefinitionID    string
	Mode            model.GeneratedViewReadMode // "historical" or "active"
	ViewerSegmentID string
	FromPinnedEntry bool // pinned entries NEVER expand segment/workspace scope
}

// ViewInteractionRequest models an ordinary UI event vs an explicit master send
// so Core guarantees ordinary interactions never attach dialogue refs, write
// master transcripts, start model turns, or trigger D163 foreground preemption.
type ViewInteractionRequest struct {
	Kind           model.ViewInteractionKind
	SegmentID      string
	BranchRef      string
	Text           string
	ExistingDraft  string
	FreezeTarget   *FreezeGeneratedViewRefRequest
	ExpectedSegVer *int64
}

// ViewInteractionOutcome reports the exact side effects (or zero side effects)
// produced by HandleGeneratedViewInteraction.
type ViewInteractionOutcome struct {
	Kind                 model.ViewInteractionKind
	LocalOnly            bool
	MasterMessageWritten bool
	Preempted            bool
	ModelTurnStarted     bool
	PreservedDraft       string
	DraftAttachmentNote  string
	FrozenRef            *model.FrozenGeneratedViewRef
	MessageResponse      *model.SegmentMessageResponse
}

// ProposePresentationRevisionRequest submits a presentation-only layout/field-order
// revision proposal bound to a specific DefinitionID (or frozen dialogue ref).
type ProposePresentationRevisionRequest struct {
	DefinitionID        string
	FrozenRefID         string
	FrozenRequestID     string
	ViewerSegmentID     string
	ClientID            string
	ProposedRawSource   string
	ProposedLayout      model.NormalizedViewLayout
	ChangeSummary       string
	CurrentLocalValues  map[string]model.ProjectedValue
	ProposedQueryTarget *model.PresentationQueryTarget
}

// AcceptPresentationProposalRequest atomically accepts a pending proposal with
// mandatory optimistic CAS on ExpectedPointerVersion.
type AcceptPresentationProposalRequest struct {
	ProposalID             string
	ExpectedPointerVersion int64
	ExpectedControlVersion *int64
	ViewerSegmentID        string
	ClientID               string
}

// AcceptPresentationProposalResult returns the newly minted presentation
// revision (on success) or the preserved conflict draft & current pointer.
type AcceptPresentationProposalResult struct {
	Revision       model.GeneratedViewDefinitionRevision
	ActivePointer  model.GeneratedViewActivePointer
	Proposal       model.GeneratedViewRevisionProposal
	DraftPreserved bool
}

// RollbackPresentationRequest atomically switches ActivePresentationRev back to
// an existing historical revision without modifying any factual snapshot or
// historical message binding.
type RollbackPresentationRequest struct {
	DefinitionID           string
	TargetRevision         int64
	ExpectedPointerVersion int64
	ExpectedControlVersion *int64
	ViewerSegmentID        string
}

// RevokeViewAccessRequest durably revokes access by grant, definition, snapshot,
// object, or workspace+caller without mutating immutable snapshots or archives.
type RevokeViewAccessRequest struct {
	GrantID      string
	DefinitionID string
	SnapshotID   string
	ObjectID     string
	WorkspaceID  string
	CallerID     string
	Reason       string
}

// BackgroundViewReceiptRequest archives a late background segment/task view
// receipt under its original provenance without altering the foreground head.
type BackgroundViewReceiptRequest struct {
	SourceSegmentID string
	DefinitionID    string
	SnapshotID      string
	ObjectRef       *model.GeneratedViewObjectRef
	AttemptID       string
	AttemptNo       int
	Summary         string
}

// HistoricalReplayResult proves offline/local historical replay performs zero
// query execution and zero model turns.
type HistoricalReplayResult struct {
	Resolved      model.ResolvedGeneratedView
	QueryExecuted bool
	ModelTurns    int
}

// DreamViewScanResult returns strictly sanitized, non-granting view references
// from main-reachable sealed segments with zero query/model/rule execution.
type DreamViewScanResult struct {
	SegmentIDs      []string
	Refs            []model.GeneratedViewHandoffRef
	QueryExecuted   bool
	ModelTurns      int
	RulesRegistered int
}

// ShouldPreferLocalPresentationOp reports whether a user request ("sort by time"
// or "filter by reason") can be satisfied purely locally on the existing layout
// without creating a new presentation revision or waking the model (generated-views.md §4.4).
func ShouldPreferLocalPresentationOp(defRev model.GeneratedViewDefinitionRevision, opKind, columnKey string) bool {
	col := strings.TrimSpace(columnKey)
	op := strings.ToLower(strings.TrimSpace(opKind))
	if col == "" || (op != "sort" && op != "filter") {
		return false
	}
	var found bool
	var walk func(n *model.ProjectedNode)
	walk = func(n *model.ProjectedNode) {
		if n == nil || found {
			return
		}
		if n.Type == model.ProjectedNodeTable {
			for _, c := range n.Columns {
				if strings.EqualFold(strings.TrimSpace(c.Key), col) || strings.EqualFold(strings.TrimSpace(c.Label), col) {
					if op == "sort" && (c.Sortable || n.Sortable) {
						found = true
						return
					}
					if op == "filter" && (c.Filterable || n.Filterable) {
						found = true
						return
					}
				}
			}
		}
		for i := range n.Children {
			walk(&n.Children[i])
		}
	}
	walk(defRev.Layout.Root)
	return found
}

// CreateGeneratedViewForSegment creates a host-owned GeneratedView anchored to
// an active (non-sealed, non-cancelled, non-dream) segment with strict workspace,
// message-segment consistency, and caller verification (D162, D167, GV-04).
func (e *Engine) CreateGeneratedViewForSegment(
	caller model.CallerIdentity,
	req storage.CreateGeneratedViewRequest,
) (storage.CreateGeneratedViewResult, error) {
	if err := e.ensureRunning(); err != nil {
		return storage.CreateGeneratedViewResult{}, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return storage.CreateGeneratedViewResult{}, fmt.Errorf("%w: %s", ErrViewRefUnauthorized, authErr.Message)
	}
	if err := req.SourceKey.Validate(); err != nil {
		return storage.CreateGeneratedViewResult{}, fmt.Errorf("%w: %v", ErrViewRefInvalid, err)
	}
	if err := validateMessageSegmentMatch(req.SourceKey); err != nil {
		return storage.CreateGeneratedViewResult{}, err
	}
	if !e.callerAllowsWorkspace(caller, req.SourceKey.WorkspaceID) {
		return storage.CreateGeneratedViewResult{}, fmt.Errorf("%w: workspace %q outside caller scope", ErrViewRefWorkspaceOutOfScope, req.SourceKey.WorkspaceID)
	}

	segNode, br, err := e.store.ResolveSegmentOrRef(req.SourceKey.SegmentID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return storage.CreateGeneratedViewResult{}, fmt.Errorf("%w: segment %q not found", ErrViewRefSegmentUnreachable, req.SourceKey.SegmentID)
		}
		return storage.CreateGeneratedViewResult{}, err
	}
	if segNode.Role == model.SegmentRoleDream || br.ReadOnly {
		return storage.CreateGeneratedViewResult{}, fmt.Errorf("%w: cannot create generated view on read-only dream segment", ErrViewRefUnauthorized)
	}
	if segNode.IsTerminal() {
		return storage.CreateGeneratedViewResult{}, fmt.Errorf("%w: segment %q is %s", ErrViewRefSegmentSealed, segNode.SegmentID, segNode.Status)
	}
	if segNode.WorkspaceID != "" && segNode.WorkspaceID != req.SourceKey.WorkspaceID {
		return storage.CreateGeneratedViewResult{}, fmt.Errorf("%w: segment %q belongs to workspace %q, not %q", ErrViewRefWorkspaceOutOfScope, segNode.SegmentID, segNode.WorkspaceID, req.SourceKey.WorkspaceID)
	}
	if caller.Kind == model.CallerSegmentAttempt {
		if caller.Scope.Role == model.SegmentRoleDream {
			return storage.CreateGeneratedViewResult{}, fmt.Errorf("%w: dream caller is read-only", ErrViewRefUnauthorized)
		}
		if caller.SegmentID != segNode.SegmentID {
			return storage.CreateGeneratedViewResult{}, fmt.Errorf("%w: segment attempt %q cannot anchor views in segment %q", ErrViewRefUnauthorized, caller.SegmentID, segNode.SegmentID)
		}
	}
	return e.store.CreateGeneratedView(req)
}

// HandleGeneratedViewInteraction enforces the strict generated-views.md §5
// boundary between local UI interactions and explicit master messages:
//   - Ordinary interactions (scroll, input, filter, sort, pin, manual refresh,
//     draft attach, background receipt, reminder, dream) NEVER attach a frozen
//     dialogue reference, NEVER write a master message, NEVER trigger D163
//     foreground preemption, and NEVER start a model turn.
//   - Only ViewInteractionExplicitSend attaches a frozen reference and writes
//     the verbatim master message once through SendSegmentMessage.
func (e *Engine) HandleGeneratedViewInteraction(
	ctx context.Context,
	caller model.CallerIdentity,
	req ViewInteractionRequest,
) (ViewInteractionOutcome, error) {
	if err := e.ensureRunning(); err != nil {
		return ViewInteractionOutcome{}, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return ViewInteractionOutcome{}, fmt.Errorf("%w: %s", ErrViewRefUnauthorized, authErr.Message)
	}

	if !req.Kind.AttachesDialogueRef() {
		out := ViewInteractionOutcome{
			Kind:                 req.Kind,
			LocalOnly:            true,
			MasterMessageWritten: false,
			Preempted:            false,
			ModelTurnStarted:     false,
			PreservedDraft:       req.ExistingDraft,
		}
		if req.Kind == model.ViewInteractionDraftAttach && req.FreezeTarget != nil {
			label := strings.TrimSpace(req.FreezeTarget.DefinitionID)
			if req.FreezeTarget.ObjectRef != nil && strings.TrimSpace(req.FreezeTarget.ObjectRef.ObjectID) != "" {
				label = fmt.Sprintf("%s/%s", label, strings.TrimSpace(req.FreezeTarget.ObjectRef.ObjectID))
			}
			out.DraftAttachmentNote = fmt.Sprintf("draft-attachment:%s", label)
		}
		return out, nil
	}

	if !e.callerIsMaster(caller) {
		return ViewInteractionOutcome{}, fmt.Errorf("%w: explicit send requires master caller", ErrViewRefUnauthorized)
	}

	var frozenRef *model.FrozenGeneratedViewRef
	if req.FreezeTarget != nil {
		freezeReq := *req.FreezeTarget
		freezeReq.TriggerKind = model.ViewInteractionExplicitSend
		if strings.TrimSpace(freezeReq.RequestSegmentID) == "" {
			freezeReq.RequestSegmentID = strings.TrimSpace(req.SegmentID)
		}
		ref, err := e.FreezeTargetForRequest(caller, freezeReq)
		if err != nil {
			return ViewInteractionOutcome{}, err
		}
		frozenRef = &ref
	}

	msgResp, execErr := e.SendSegmentMessage(ctx, caller, model.SegmentMessageRequest{
		SegmentID:       strings.TrimSpace(req.SegmentID),
		BranchRef:       strings.TrimSpace(req.BranchRef),
		Text:            req.Text,
		Speaker:         model.SpeakerMaster,
		WakeupRole:      model.WakeupRoleMaster,
		ExpectedVersion: req.ExpectedSegVer,
	})
	if execErr != nil {
		if frozenRef != nil {
			_ = e.store.DeleteFrozenGeneratedViewRef(frozenRef.RefID)
		}
		return ViewInteractionOutcome{}, execErr
	}

	return ViewInteractionOutcome{
		Kind:                 model.ViewInteractionExplicitSend,
		LocalOnly:            false,
		MasterMessageWritten: true,
		Preempted:            msgResp.Preempted,
		ModelTurnStarted:     true,
		PreservedDraft:       "",
		FrozenRef:            frozenRef,
		MessageResponse:      &msgResp,
	}, nil
}

// FreezeTargetForRequest freezes a GeneratedView reference at explicit master
// send time, pinning (WorkspaceID, RequestSegmentID, SourceKey, DefinitionID,
// PresentationRev, SnapshotID, ObjectRef{ObjectID, ObjectVersion, AttemptID,
// AttemptNo, Field}, SelectionAnchor, ViewInstanceID, ViewGeneration, and
// RequestControlVersion) durably in bbolt so subsequent card switches, UI edits,
// active pointer updates, or workspace switches NEVER drift the target (D168, GV-04-1).
func (e *Engine) FreezeTargetForRequest(
	caller model.CallerIdentity,
	req FreezeGeneratedViewRefRequest,
) (model.FrozenGeneratedViewRef, error) {
	if err := e.ensureRunning(); err != nil {
		return model.FrozenGeneratedViewRef{}, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return model.FrozenGeneratedViewRef{}, fmt.Errorf("%w: %s", ErrViewRefUnauthorized, authErr.Message)
	}
	if !req.TriggerKind.AttachesDialogueRef() {
		return model.FrozenGeneratedViewRef{}, fmt.Errorf("%w: got trigger %q", ErrViewRefNotExplicitSend, req.TriggerKind)
	}
	if caller.Kind == model.CallerSegmentAttempt && caller.Scope.Role == model.SegmentRoleDream {
		return model.FrozenGeneratedViewRef{}, fmt.Errorf("%w: dream segment cannot freeze dialogue references", ErrViewRefUnauthorized)
	}

	reqID := strings.TrimSpace(req.RequestID)
	if reqID == "" {
		return model.FrozenGeneratedViewRef{}, fmt.Errorf("%w: request_id is required", ErrViewRefInvalid)
	}

	// Resolve target view by DefinitionID or SourceKey.
	defID := strings.TrimSpace(req.DefinitionID)
	var ptr model.GeneratedViewActivePointer
	var binding model.GeneratedViewMessageBinding
	var hasPtr, hasBinding bool
	var err error

	if req.SourceKey != nil {
		if err := req.SourceKey.Validate(); err != nil {
			return model.FrozenGeneratedViewRef{}, fmt.Errorf("%w: source_key: %v", ErrViewRefInvalid, err)
		}
		binding, hasBinding, err = e.store.GetGeneratedViewMessageBinding(*req.SourceKey)
		if err != nil {
			return model.FrozenGeneratedViewRef{}, err
		}
		if !hasBinding {
			return model.FrozenGeneratedViewRef{}, ErrViewRefNotFound
		}
		if defID != "" && defID != binding.DefinitionID {
			return model.FrozenGeneratedViewRef{}, fmt.Errorf("%w: definition_id %q does not match source_key definition %q", ErrViewRefInvalid, defID, binding.DefinitionID)
		}
		defID = binding.DefinitionID
	}
	if defID == "" {
		return model.FrozenGeneratedViewRef{}, fmt.Errorf("%w: definition_id or source_key is required", ErrViewRefInvalid)
	}
	ptr, hasPtr, err = e.store.GetGeneratedViewActivePointer(defID)
	if err != nil {
		return model.FrozenGeneratedViewRef{}, err
	}
	if !hasPtr {
		return model.FrozenGeneratedViewRef{}, ErrViewRefNotFound
	}
	if !hasBinding {
		binding, hasBinding, err = e.store.GetGeneratedViewMessageBinding(ptr.SourceKey)
		if err != nil {
			return model.FrozenGeneratedViewRef{}, err
		}
		if !hasBinding {
			return model.FrozenGeneratedViewRef{}, ErrViewRefNotFound
		}
	}

	sourceKey := ptr.SourceKey
	wsID := strings.TrimSpace(req.WorkspaceID)
	if wsID == "" {
		wsID = sourceKey.WorkspaceID
	}
	if wsID != sourceKey.WorkspaceID {
		return model.FrozenGeneratedViewRef{}, fmt.Errorf("%w: requested workspace %q does not match view workspace %q", ErrViewRefWorkspaceOutOfScope, wsID, sourceKey.WorkspaceID)
	}

	reqSegID := strings.TrimSpace(req.RequestSegmentID)
	if caller.Kind == model.CallerSegmentAttempt {
		if reqSegID != "" && reqSegID != caller.SegmentID {
			return model.FrozenGeneratedViewRef{}, fmt.Errorf("%w: segment caller %q cannot freeze under segment %q", ErrViewRefUnauthorized, caller.SegmentID, reqSegID)
		}
		reqSegID = caller.SegmentID
	}
	if reqSegID == "" {
		reqSegID = sourceKey.SegmentID
	}
	reqSegNode, reqBr, err := e.store.ResolveSegmentOrRef(reqSegID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return model.FrozenGeneratedViewRef{}, fmt.Errorf("%w: request segment %q not found", ErrViewRefSegmentUnreachable, reqSegID)
		}
		return model.FrozenGeneratedViewRef{}, err
	}
	if reqSegNode.Role == model.SegmentRoleDream || reqBr.ReadOnly {
		return model.FrozenGeneratedViewRef{}, fmt.Errorf("%w: cannot freeze dialogue reference in dream segment", ErrViewRefUnauthorized)
	}

	// Verify caller workspace scope & Segment DAG reachability at freeze time.
	if err := e.verifyCallerWorkspaceAndSegmentReach(caller, reqSegNode.SegmentID, sourceKey); err != nil {
		return model.FrozenGeneratedViewRef{}, err
	}

	// Pin exact presentation revision & snapshot ID.
	presRev := req.PresentationRev
	if presRev <= 0 {
		if req.UseHistorical {
			presRev = binding.OriginalPresentationRev
		} else {
			presRev = ptr.ActivePresentationRev
		}
	}
	defRev, okRev, err := e.store.GetGeneratedViewDefinitionRevision(defID, presRev)
	if err != nil {
		return model.FrozenGeneratedViewRef{}, err
	}
	if !okRev {
		return model.FrozenGeneratedViewRef{}, fmt.Errorf("%w: presentation revision %d for %s", ErrViewRefNotFound, presRev, defID)
	}

	snapID := strings.TrimSpace(req.SnapshotID)
	if snapID == "" {
		if req.UseHistorical {
			snapID = binding.OriginalSnapshotID
		} else {
			snapID = ptr.ActiveSnapshotID
		}
	}
	snap, okSnap, err := e.store.GetGeneratedViewSnapshot(snapID)
	if err != nil {
		return model.FrozenGeneratedViewRef{}, err
	}
	if !okSnap || snap.DefinitionID != defID || !snap.SourceKey.Equal(sourceKey) {
		return model.FrozenGeneratedViewRef{}, fmt.Errorf("%w: snapshot %q does not belong to %s", ErrViewRefNotFound, snapID, defID)
	}
	if snap.Status == model.SnapshotStatusRevoked {
		return model.FrozenGeneratedViewRef{}, fmt.Errorf("%w: snapshot %q is revoked", ErrViewRefRevoked, snapID)
	}

	var objCopy *model.GeneratedViewObjectRef
	objID := ""
	if req.ObjectRef != nil {
		o := *req.ObjectRef
		o.ObjectKind = strings.TrimSpace(o.ObjectKind)
		o.ObjectID = strings.TrimSpace(o.ObjectID)
		o.WorkspaceID = strings.TrimSpace(o.WorkspaceID)
		if o.WorkspaceID == "" {
			o.WorkspaceID = wsID
		}
		if o.WorkspaceID != wsID {
			return model.FrozenGeneratedViewRef{}, fmt.Errorf("%w: object workspace %q mismatches view workspace %q", ErrViewRefWorkspaceOutOfScope, o.WorkspaceID, wsID)
		}
		o.AttemptID = strings.TrimSpace(o.AttemptID)
		o.Field = strings.TrimSpace(o.Field)
		if snap.TrustLevel == model.ViewTrustHostVerified {
			if !snapshotContainsObjectID(snap, o.ObjectID) {
				return model.FrozenGeneratedViewRef{}, fmt.Errorf("%w: object_id %q is not present in verified snapshot %q", ErrViewRefInvalid, o.ObjectID, snap.SnapshotID)
			}
			if o.Field != "" && len(snap.ApprovedFields) > 0 && !slices.Contains(snap.ApprovedFields, o.Field) {
				return model.FrozenGeneratedViewRef{}, fmt.Errorf("%w: field %q is not in approved fields for snapshot %q", ErrViewRefInvalid, o.Field, snap.SnapshotID)
			}
		}
		objID = o.ObjectID
		objCopy = &o
	}

	// Enforce live revocations and caller allowed objects before freezing.
	if err := e.verifyNotRevoked(caller, caller.GrantID, defID, snapID, objID, wsID); err != nil {
		return model.FrozenGeneratedViewRef{}, err
	}
	if err := e.verifyCallerAllowedObject(caller, defID, objID); err != nil {
		return model.FrozenGeneratedViewRef{}, err
	}

	frozen := model.FrozenGeneratedViewRef{
		RequestID:             reqID,
		ClientID:              strings.TrimSpace(req.ClientID),
		ViewInstanceID:        strings.TrimSpace(req.ViewInstanceID),
		ViewGeneration:        req.ViewGeneration,
		TriggerKind:           model.ViewInteractionExplicitSend,
		WorkspaceID:           wsID,
		RequestSegmentID:      reqSegNode.SegmentID,
		RequestControlVersion: segmentControlVersion(reqBr, reqSegNode),
		SourceKey:             sourceKey,
		DefinitionID:          defID,
		PresentationRev:       defRev.Revision,
		SnapshotID:            snap.SnapshotID,
		ObjectRef:             objCopy,
		SelectionAnchor:       strings.TrimSpace(req.SelectionAnchor),
		GrantID:               strings.TrimSpace(caller.GrantID),
		TrustLevel:            snap.TrustLevel,
		ObservedAt:            snap.ObservedAt,
		FrozenAt:              e.now().UTC(),
	}
	return e.store.SaveFrozenGeneratedViewRef(frozen)
}

// ResolveFrozenViewRef resolves a previously frozen dialogue reference back to
// its EXACT pinned (DefinitionID, PresentationRev, SnapshotID, ObjectRef) while
// re-verifying live caller auth, revocations, workspace scope, Segment DAG
// reachability, fork anchors, and optional segment control version (D168, GV-04-1/2).
// Never drifts to a newly focused view/card and executes ZERO queries or model turns.
func (e *Engine) ResolveFrozenViewRef(
	caller model.CallerIdentity,
	req ResolveFrozenViewRefRequest,
) (ResolvedFrozenViewRef, error) {
	if err := e.ensureRunning(); err != nil {
		return ResolvedFrozenViewRef{}, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return ResolvedFrozenViewRef{}, fmt.Errorf("%w: %s", ErrViewRefUnauthorized, authErr.Message)
	}

	var ref model.FrozenGeneratedViewRef
	var found bool
	var err error
	if id := strings.TrimSpace(req.RefID); id != "" {
		ref, found, err = e.store.GetFrozenGeneratedViewRef(id)
	} else if reqID := strings.TrimSpace(req.RequestID); reqID != "" {
		ref, found, err = e.store.GetFrozenGeneratedViewRefByRequest(reqID)
	} else {
		return ResolvedFrozenViewRef{}, fmt.Errorf("%w: ref_id or request_id is required", ErrViewRefInvalid)
	}
	if err != nil {
		return ResolvedFrozenViewRef{}, err
	}
	if !found {
		return ResolvedFrozenViewRef{}, ErrViewRefNotFound
	}

	// Determine effective viewer segment (segment callers cannot spoof a broader segment).
	viewerSegID := strings.TrimSpace(req.ViewerSegmentID)
	if caller.Kind == model.CallerSegmentAttempt {
		if viewerSegID != "" && viewerSegID != caller.SegmentID {
			return ResolvedFrozenViewRef{}, fmt.Errorf("%w: segment caller %q cannot resolve as segment %q", ErrViewRefUnauthorized, caller.SegmentID, viewerSegID)
		}
		viewerSegID = caller.SegmentID
	}
	if viewerSegID == "" {
		viewerSegID = ref.RequestSegmentID
	}

	// 1. Live workspace & Segment DAG reachability verification (pinned entries never bypass!).
	if err := e.verifyCallerWorkspaceAndSegmentReach(caller, viewerSegID, ref.SourceKey); err != nil {
		return ResolvedFrozenViewRef{Ref: ref.Clone(), NeedsRelocate: true}, err
	}

	// 2. Live revocation check (checks both caller.GrantID and originating ref.GrantID).
	objID := ""
	if ref.ObjectRef != nil {
		objID = ref.ObjectRef.ObjectID
	}
	if err := e.verifyNotRevoked(caller, caller.GrantID, ref.DefinitionID, ref.SnapshotID, objID, ref.WorkspaceID); err != nil {
		return ResolvedFrozenViewRef{Ref: ref.Clone(), NeedsRelocate: true}, err
	}
	if ref.GrantID != "" && ref.GrantID != caller.GrantID {
		if err := e.verifyNotRevoked(caller, ref.GrantID, ref.DefinitionID, ref.SnapshotID, objID, ref.WorkspaceID); err != nil {
			return ResolvedFrozenViewRef{Ref: ref.Clone(), NeedsRelocate: true}, err
		}
		if e.isScopedGrantRevoked(ref.GrantID) {
			return ResolvedFrozenViewRef{Ref: ref.Clone(), NeedsRelocate: true}, fmt.Errorf("%w: originating view grant %q was revoked", ErrViewRefRevoked, ref.GrantID)
		}
	}
	if err := e.verifyCallerAllowedObject(caller, ref.DefinitionID, objID); err != nil {
		return ResolvedFrozenViewRef{Ref: ref.Clone(), NeedsRelocate: true}, err
	}

	// 3. Optional segment control-version / takeover fencing (old view channels cannot operate across takeover/control switch).
	if req.EnforceControlVersion {
		if err := e.verifySegmentControlMatch(caller, ref.RequestSegmentID, ref.RequestControlVersion); err != nil {
			return ResolvedFrozenViewRef{Ref: ref.Clone(), NeedsRelocate: true}, err
		}
	}

	// 4. Load the EXACT pinned PresentationRev and SnapshotID (never drifted ActivePointer).
	defRev, okRev, err := e.store.GetGeneratedViewDefinitionRevision(ref.DefinitionID, ref.PresentationRev)
	if err != nil {
		return ResolvedFrozenViewRef{}, err
	}
	if !okRev {
		return ResolvedFrozenViewRef{Ref: ref.Clone(), NeedsRelocate: true}, fmt.Errorf("%w: frozen presentation rev %d missing", ErrViewRefNeedsRelocate, ref.PresentationRev)
	}
	snap, okSnap, err := e.store.GetGeneratedViewSnapshot(ref.SnapshotID)
	if err != nil {
		return ResolvedFrozenViewRef{}, err
	}
	if !okSnap || snap.DefinitionID != ref.DefinitionID || !snap.SourceKey.Equal(ref.SourceKey) {
		return ResolvedFrozenViewRef{Ref: ref.Clone(), NeedsRelocate: true}, fmt.Errorf("%w: frozen snapshot %q missing or mismatched", ErrViewRefNeedsRelocate, ref.SnapshotID)
	}
	if snap.Status == model.SnapshotStatusRevoked {
		return ResolvedFrozenViewRef{Ref: ref.Clone(), NeedsRelocate: true}, fmt.Errorf("%w: frozen snapshot %q revoked", ErrViewRefRevoked, ref.SnapshotID)
	}

	mode := "reference_only"
	var matches []map[string]model.ProjectedValue
	if req.NeedSnapshotData {
		mode = "snapshot_projection"
		matches = filterSnapshotRowsForObjectRef(snap, ref.ObjectRef)
	}

	return ResolvedFrozenViewRef{
		Ref:              ref.Clone(),
		Presentation:     defRev,
		Snapshot:         snap,
		Mode:             mode,
		RedactedSummary:  redactViewSummary(defRev.RedactedSummary),
		ProjectedMatches: matches,
		QueryExecuted:    false,
		ModelTurns:       0,
		NeedsRelocate:    false,
		OfflineReadable:  true,
	}, nil
}

// ResolveGeneratedViewInSegment resolves a GeneratedView (historical or active)
// strictly within caller's workspace, permissions, and Segment DAG reachability.
// Pinned entries (`FromPinnedEntry: true`) NEVER expand a segment's visible scope.
func (e *Engine) ResolveGeneratedViewInSegment(
	caller model.CallerIdentity,
	req ResolveViewInSegmentRequest,
) (model.ResolvedGeneratedView, error) {
	if err := e.ensureRunning(); err != nil {
		return model.ResolvedGeneratedView{}, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return model.ResolvedGeneratedView{}, fmt.Errorf("%w: %s", ErrViewRefUnauthorized, authErr.Message)
	}

	mode := req.Mode
	if mode == "" {
		mode = model.GeneratedViewReadHistorical
	}

	var resolved model.ResolvedGeneratedView
	var err error
	switch mode {
	case model.GeneratedViewReadHistorical:
		var src model.GeneratedViewSourceKey
		if req.SourceKey != nil {
			src = *req.SourceKey
		} else if defID := strings.TrimSpace(req.DefinitionID); defID != "" {
			ptr, ok, pErr := e.store.GetGeneratedViewActivePointer(defID)
			if pErr != nil {
				return model.ResolvedGeneratedView{}, pErr
			}
			if !ok {
				return model.ResolvedGeneratedView{}, ErrViewRefNotFound
			}
			src = ptr.SourceKey
		} else {
			return model.ResolvedGeneratedView{}, fmt.Errorf("%w: source_key or definition_id is required", ErrViewRefInvalid)
		}
		resolved, err = e.store.ResolveHistoricalGeneratedView(src)
	case model.GeneratedViewReadActive:
		if defID := strings.TrimSpace(req.DefinitionID); defID != "" {
			resolved, err = e.store.ResolveActiveGeneratedView(defID)
		} else if req.SourceKey != nil {
			resolved, err = e.store.ResolveActiveGeneratedViewBySource(*req.SourceKey)
		} else {
			return model.ResolvedGeneratedView{}, fmt.Errorf("%w: source_key or definition_id is required", ErrViewRefInvalid)
		}
	default:
		return model.ResolvedGeneratedView{}, fmt.Errorf("%w: unsupported read mode %q", ErrViewRefInvalid, mode)
	}
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return model.ResolvedGeneratedView{}, ErrViewRefNotFound
		}
		return model.ResolvedGeneratedView{}, err
	}

	viewerSegID := strings.TrimSpace(req.ViewerSegmentID)
	if caller.Kind == model.CallerSegmentAttempt {
		if viewerSegID != "" && viewerSegID != caller.SegmentID {
			return model.ResolvedGeneratedView{}, fmt.Errorf("%w: segment caller %q cannot spoof viewer segment %q", ErrViewRefUnauthorized, caller.SegmentID, viewerSegID)
		}
		viewerSegID = caller.SegmentID
	}

	if viewerSegID != "" {
		if err := e.verifyCallerWorkspaceAndSegmentReach(caller, viewerSegID, resolved.SourceKey); err != nil {
			return model.ResolvedGeneratedView{}, err
		}
	} else {
		if !e.callerAllowsWorkspace(caller, resolved.SourceKey.WorkspaceID) {
			return model.ResolvedGeneratedView{}, fmt.Errorf("%w: workspace %q outside caller scope", ErrViewRefWorkspaceOutOfScope, resolved.SourceKey.WorkspaceID)
		}
	}

	if err := e.verifyNotRevoked(caller, caller.GrantID, resolved.DefinitionID, resolved.Snapshot.SnapshotID, "", resolved.SourceKey.WorkspaceID); err != nil {
		return model.ResolvedGeneratedView{}, err
	}
	if err := e.verifyCallerAllowedObject(caller, resolved.DefinitionID, ""); err != nil {
		return model.ResolvedGeneratedView{}, err
	}
	if resolved.Snapshot.Status == model.SnapshotStatusRevoked {
		return model.ResolvedGeneratedView{}, fmt.Errorf("%w: snapshot %q is revoked", ErrViewRefRevoked, resolved.Snapshot.SnapshotID)
	}
	return resolved, nil
}

// ProposePresentationRevision creates a presentation-only revision proposal with
// deterministic diff preview and lost-input detection (generated-views.md §4.4, GV-04 step 2).
//   - If FrozenRefID / FrozenRequestID is supplied, the proposal is strictly bound
//     to the frozen original card even if the user switched UI/workspace afterward.
//   - Proposals that change query targets or add unapproved fields are rejected
//     fail-closed with ErrPresentationRebindRequired (returning the diff for confirmation).
//   - Creating a proposal NEVER mutates ActivePointer, snapshots, or sealed archives.
func (e *Engine) ProposePresentationRevision(
	caller model.CallerIdentity,
	req ProposePresentationRevisionRequest,
) (model.GeneratedViewRevisionProposal, error) {
	if err := e.ensureRunning(); err != nil {
		return model.GeneratedViewRevisionProposal{}, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return model.GeneratedViewRevisionProposal{}, fmt.Errorf("%w: %s", ErrViewRefUnauthorized, authErr.Message)
	}
	if caller.Kind == model.CallerAppView || caller.Kind == model.CallerReflexRule {
		return model.GeneratedViewRevisionProposal{}, fmt.Errorf("%w: %s caller cannot propose presentation revisions", ErrViewRefUnauthorized, caller.Kind)
	}
	if caller.Kind == model.CallerSegmentAttempt && caller.Scope.Role == model.SegmentRoleDream {
		return model.GeneratedViewRevisionProposal{}, fmt.Errorf("%w: dream caller cannot propose presentation revisions", ErrViewRefUnauthorized)
	}
	if !model.IsSupportedGeneratedViewSchemaVersion(req.ProposedLayout.SchemaVersion) {
		return model.GeneratedViewRevisionProposal{}, fmt.Errorf("%w: unsupported schema_version %d", ErrPresentationNotAllowed, req.ProposedLayout.SchemaVersion)
	}
	if err := req.ProposedLayout.Validate(); err != nil {
		return model.GeneratedViewRevisionProposal{}, fmt.Errorf("%w: %v", ErrPresentationNotAllowed, err)
	}

	defID := strings.TrimSpace(req.DefinitionID)
	frozenRefID := strings.TrimSpace(req.FrozenRefID)
	var baseSnapID string
	var frozenRef *model.FrozenGeneratedViewRef

	if frozenRefID != "" || strings.TrimSpace(req.FrozenRequestID) != "" {
		res, err := e.ResolveFrozenViewRef(caller, ResolveFrozenViewRefRequest{
			RefID:           frozenRefID,
			RequestID:       strings.TrimSpace(req.FrozenRequestID),
			ViewerSegmentID: strings.TrimSpace(req.ViewerSegmentID),
		})
		if err != nil {
			return model.GeneratedViewRevisionProposal{}, err
		}
		if defID != "" && defID != res.Ref.DefinitionID {
			return model.GeneratedViewRevisionProposal{}, fmt.Errorf("%w: proposal definition_id %q does not match frozen ref definition %q", ErrPresentationNotAllowed, defID, res.Ref.DefinitionID)
		}
		defID = res.Ref.DefinitionID
		frozenRefID = res.Ref.RefID
		baseSnapID = res.Ref.SnapshotID
		rCopy := res.Ref.Clone()
		frozenRef = &rCopy
	}
	if defID == "" {
		return model.GeneratedViewRevisionProposal{}, fmt.Errorf("%w: definition_id or frozen_ref_id is required", ErrViewRefInvalid)
	}

	ptr, ok, err := e.store.GetGeneratedViewActivePointer(defID)
	if err != nil {
		return model.GeneratedViewRevisionProposal{}, err
	}
	if !ok {
		return model.GeneratedViewRevisionProposal{}, ErrViewRefNotFound
	}

	viewerSegID := strings.TrimSpace(req.ViewerSegmentID)
	if caller.Kind == model.CallerSegmentAttempt {
		viewerSegID = caller.SegmentID
	}
	if frozenRef == nil {
		if viewerSegID != "" {
			if err := e.verifyCallerWorkspaceAndSegmentReach(caller, viewerSegID, ptr.SourceKey); err != nil {
				return model.GeneratedViewRevisionProposal{}, err
			}
		} else if !e.callerAllowsWorkspace(caller, ptr.SourceKey.WorkspaceID) {
			return model.GeneratedViewRevisionProposal{}, fmt.Errorf("%w: workspace %q outside caller scope", ErrViewRefWorkspaceOutOfScope, ptr.SourceKey.WorkspaceID)
		}
	}

	if baseSnapID == "" {
		baseSnapID = ptr.ActiveSnapshotID
	}
	if err := e.verifyNotRevoked(caller, caller.GrantID, defID, baseSnapID, "", ptr.SourceKey.WorkspaceID); err != nil {
		return model.GeneratedViewRevisionProposal{}, err
	}

	baseRev, okRev, err := e.store.GetGeneratedViewDefinitionRevision(defID, ptr.ActivePresentationRev)
	if err != nil {
		return model.GeneratedViewRevisionProposal{}, err
	}
	if !okRev {
		return model.GeneratedViewRevisionProposal{}, ErrViewRefNotFound
	}
	baseSnap, okSnap, err := e.store.GetGeneratedViewSnapshot(baseSnapID)
	if err != nil {
		return model.GeneratedViewRevisionProposal{}, err
	}
	if !okSnap {
		return model.GeneratedViewRevisionProposal{}, ErrViewRefNotFound
	}

	diff := model.ComputePresentationRevisionDiff(
		baseRev,
		ptr.PointerVersion,
		&baseSnap,
		req.ProposedLayout,
		req.CurrentLocalValues,
		req.ProposedQueryTarget,
	)

	prop := model.GeneratedViewRevisionProposal{
		DefinitionID:        defID,
		SourceKey:           ptr.SourceKey,
		FrozenRefID:         frozenRefID,
		BasePresentationRev: ptr.ActivePresentationRev,
		BasePointerVersion:  ptr.PointerVersion,
		BaseSnapshotID:      baseSnapID,
		ProposedRawSource:   req.ProposedRawSource,
		ProposedLayout:      req.ProposedLayout,
		ChangeSummary:       strings.TrimSpace(req.ChangeSummary),
		ProposedBy:          caller.SourceLabel(),
		ClientID:            strings.TrimSpace(req.ClientID),
		Diff:                diff,
		Status:              model.ProposalStatusPending,
	}

	if diff.RequiresRebind {
		return prop, fmt.Errorf("%w: %s", ErrPresentationRebindRequired, strings.Join(diff.RebindReasons, ", "))
	}

	return e.store.SaveGeneratedViewRevisionProposal(prop)
}

// AcceptPresentationRevisionProposal atomically accepts a pending proposal via
// optimistic CAS on ExpectedPointerVersion (GV-04-1, generated-views.md §4.4):
//   - Concurrent edits on the same version guarantee strictly ONE winner.
//   - The losing client receives ErrPresentationVersionConflict with its draft
//     preserved (Status=conflict, ConflictDraftPreserved=true) for reload/save-as.
//   - Old definitions remain locatable; factual snapshots, historical message
//     bindings, and sealed segment Markdown archives are NEVER mutated.
func (e *Engine) AcceptPresentationRevisionProposal(
	caller model.CallerIdentity,
	req AcceptPresentationProposalRequest,
) (AcceptPresentationProposalResult, error) {
	if err := e.ensureRunning(); err != nil {
		return AcceptPresentationProposalResult{}, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return AcceptPresentationProposalResult{}, fmt.Errorf("%w: %s", ErrViewRefUnauthorized, authErr.Message)
	}
	if !e.callerIsMaster(caller) {
		return AcceptPresentationProposalResult{}, fmt.Errorf("%w: accepting a presentation revision requires master authorization", ErrViewRefUnauthorized)
	}

	prop, ok, err := e.store.GetGeneratedViewRevisionProposal(req.ProposalID)
	if err != nil {
		return AcceptPresentationProposalResult{}, err
	}
	if !ok {
		return AcceptPresentationProposalResult{}, ErrViewRefNotFound
	}
	if !e.callerAllowsWorkspace(caller, prop.SourceKey.WorkspaceID) {
		return AcceptPresentationProposalResult{}, fmt.Errorf("%w: workspace %q outside caller scope", ErrViewRefWorkspaceOutOfScope, prop.SourceKey.WorkspaceID)
	}
	if strings.TrimSpace(req.ViewerSegmentID) != "" {
		if err := e.verifyCallerWorkspaceAndSegmentReach(caller, strings.TrimSpace(req.ViewerSegmentID), prop.SourceKey); err != nil {
			return AcceptPresentationProposalResult{}, err
		}
	}
	if err := e.verifyNotRevoked(caller, caller.GrantID, prop.DefinitionID, prop.BaseSnapshotID, "", prop.SourceKey.WorkspaceID); err != nil {
		return AcceptPresentationProposalResult{}, err
	}
	if prop.FrozenRefID != "" {
		if _, fErr := e.ResolveFrozenViewRef(caller, ResolveFrozenViewRefRequest{
			RefID:           prop.FrozenRefID,
			ViewerSegmentID: strings.TrimSpace(req.ViewerSegmentID),
		}); fErr != nil {
			return AcceptPresentationProposalResult{}, fErr
		}
	}
	acceptedBy := caller.SourceLabel()
	if cid := strings.TrimSpace(req.ClientID); cid != "" {
		acceptedBy = cid
	}
	controlSegID := strings.TrimSpace(req.ViewerSegmentID)
	if controlSegID == "" {
		controlSegID = prop.SourceKey.SegmentID
	}
	rev, ptr, updatedProp, err := e.store.AcceptGeneratedViewRevisionProposalAtomic(
		prop.ProposalID,
		req.ExpectedPointerVersion,
		acceptedBy,
		controlSegID,
		req.ExpectedControlVersion,
		e.callerIsMaster(caller),
	)
	if err != nil {
		if errors.Is(err, storage.ErrSegmentSealed) {
			return AcceptPresentationProposalResult{}, fmt.Errorf("%w: %v", ErrViewRefSegmentSealed, err)
		}
		if errors.Is(err, storage.ErrControlConflict) || errors.Is(err, storage.ErrTakeoverActive) {
			return AcceptPresentationProposalResult{}, fmt.Errorf("%w: %v", ErrViewRefControlConflict, err)
		}
		var vc *storage.VersionConflictError
		if errors.As(err, &vc) {
			return AcceptPresentationProposalResult{
				ActivePointer:  ptr,
				Proposal:       updatedProp,
				DraftPreserved: updatedProp.ConflictDraftPreserved,
			}, fmt.Errorf("%w: %v", ErrPresentationVersionConflict, err)
		}
		return AcceptPresentationProposalResult{}, err
	}
	return AcceptPresentationProposalResult{
		Revision:       rev,
		ActivePointer:  ptr,
		Proposal:       updatedProp,
		DraftPreserved: false,
	}, nil
}

// RejectPresentationRevisionProposal marks a pending/conflicted proposal as rejected.
func (e *Engine) RejectPresentationRevisionProposal(
	caller model.CallerIdentity,
	proposalID string,
	reason string,
) (model.GeneratedViewRevisionProposal, error) {
	if err := e.ensureRunning(); err != nil {
		return model.GeneratedViewRevisionProposal{}, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return model.GeneratedViewRevisionProposal{}, fmt.Errorf("%w: %s", ErrViewRefUnauthorized, authErr.Message)
	}
	if !e.callerIsMaster(caller) {
		return model.GeneratedViewRevisionProposal{}, fmt.Errorf("%w: rejecting a presentation revision requires master authorization", ErrViewRefUnauthorized)
	}
	return e.store.RejectGeneratedViewRevisionProposalAtomic(proposalID, reason)
}

// RollbackPresentationRevision switches ActivePresentationRev back to an older
// immutable definition revision via optimistic CAS on ExpectedPointerVersion
// without touching ActiveSnapshotID, factual snapshots, historical bindings,
// persistent reflex rules, or sealed segment archives (D167, GV-04 step 2).
func (e *Engine) RollbackPresentationRevision(
	caller model.CallerIdentity,
	req RollbackPresentationRequest,
) (model.GeneratedViewActivePointer, error) {
	if err := e.ensureRunning(); err != nil {
		return model.GeneratedViewActivePointer{}, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return model.GeneratedViewActivePointer{}, fmt.Errorf("%w: %s", ErrViewRefUnauthorized, authErr.Message)
	}
	if !e.callerIsMaster(caller) {
		return model.GeneratedViewActivePointer{}, fmt.Errorf("%w: rollback requires master authorization", ErrViewRefUnauthorized)
	}
	if req.ExpectedPointerVersion < 1 || req.TargetRevision < 1 {
		return model.GeneratedViewActivePointer{}, fmt.Errorf("%w: expected_pointer_version and target_revision must be >= 1", ErrViewRefInvalid)
	}
	ptrBefore, ok, err := e.store.GetGeneratedViewActivePointer(req.DefinitionID)
	if err != nil {
		return model.GeneratedViewActivePointer{}, err
	}
	if !ok {
		return model.GeneratedViewActivePointer{}, ErrViewRefNotFound
	}
	if strings.TrimSpace(req.ViewerSegmentID) != "" {
		if err := e.verifyCallerWorkspaceAndSegmentReach(caller, strings.TrimSpace(req.ViewerSegmentID), ptrBefore.SourceKey); err != nil {
			return model.GeneratedViewActivePointer{}, err
		}
	}
	if err := e.verifyNotRevoked(caller, caller.GrantID, ptrBefore.DefinitionID, ptrBefore.ActiveSnapshotID, "", ptrBefore.SourceKey.WorkspaceID); err != nil {
		return model.GeneratedViewActivePointer{}, err
	}
	controlSegID := strings.TrimSpace(req.ViewerSegmentID)
	if controlSegID == "" {
		controlSegID = ptrBefore.SourceKey.SegmentID
	}
	ptr, err := e.store.SwitchActivePresentationRevisionWithControlAtomic(
		req.DefinitionID,
		req.ExpectedPointerVersion,
		req.TargetRevision,
		controlSegID,
		req.ExpectedControlVersion,
		e.callerIsMaster(caller),
	)
	if err != nil {
		if errors.Is(err, storage.ErrSegmentSealed) {
			return model.GeneratedViewActivePointer{}, fmt.Errorf("%w: %v", ErrViewRefSegmentSealed, err)
		}
		if errors.Is(err, storage.ErrControlConflict) || errors.Is(err, storage.ErrTakeoverActive) {
			return model.GeneratedViewActivePointer{}, fmt.Errorf("%w: %v", ErrViewRefControlConflict, err)
		}
		var vc *storage.VersionConflictError
		if errors.As(err, &vc) {
			return model.GeneratedViewActivePointer{}, fmt.Errorf("%w: %v", ErrPresentationVersionConflict, err)
		}
		if errors.Is(err, storage.ErrNotFound) {
			return model.GeneratedViewActivePointer{}, ErrViewRefNotFound
		}
		return model.GeneratedViewActivePointer{}, err
	}
	return ptr, nil
}

// RevokeGeneratedViewAccess durably revokes access to a grant, definition,
// snapshot, object, or workspace+caller so any previously frozen reference is
// rejected immediately on next resolution (GV-04-1) without mutating immutable
// snapshots or sealed segment archives.
func (e *Engine) RevokeGeneratedViewAccess(
	caller model.CallerIdentity,
	req RevokeViewAccessRequest,
) (model.GeneratedViewAccessRevocation, error) {
	if err := e.ensureRunning(); err != nil {
		return model.GeneratedViewAccessRevocation{}, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return model.GeneratedViewAccessRevocation{}, fmt.Errorf("%w: %s", ErrViewRefUnauthorized, authErr.Message)
	}
	if !e.callerIsMaster(caller) {
		return model.GeneratedViewAccessRevocation{}, fmt.Errorf("%w: revoking view access requires master authorization", ErrViewRefUnauthorized)
	}
	rev, err := e.store.SaveGeneratedViewRevocation(model.GeneratedViewAccessRevocation{
		GrantID:      req.GrantID,
		DefinitionID: req.DefinitionID,
		SnapshotID:   req.SnapshotID,
		ObjectID:     req.ObjectID,
		WorkspaceID:  req.WorkspaceID,
		CallerID:     req.CallerID,
		Reason:       req.Reason,
		RevokedBy:    caller.SourceLabel(),
		RevokedAt:    e.now().UTC(),
	})
	if err != nil {
		return model.GeneratedViewAccessRevocation{}, err
	}
	if rev.GrantID != "" {
		e.revokeScopedGrantByID(rev.GrantID)
	}
	return rev, nil
}

// RecordBackgroundViewReceipt archives a late background segment/task receipt
// under its original segment, object, and attempt provenance without switching
// the foreground head or overwriting active foreground views (GV-04).
func (e *Engine) RecordBackgroundViewReceipt(
	caller model.CallerIdentity,
	req BackgroundViewReceiptRequest,
) (model.BackgroundViewReceipt, error) {
	if err := e.ensureRunning(); err != nil {
		return model.BackgroundViewReceipt{}, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return model.BackgroundViewReceipt{}, fmt.Errorf("%w: %s", ErrViewRefUnauthorized, authErr.Message)
	}
	srcNode, srcBr, err := e.store.ResolveSegmentOrRef(req.SourceSegmentID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return model.BackgroundViewReceipt{}, ErrViewRefNotFound
		}
		return model.BackgroundViewReceipt{}, err
	}
	if srcNode.Role == model.SegmentRoleDream || srcBr.ReadOnly {
		return model.BackgroundViewReceipt{}, fmt.Errorf("%w: cannot record background receipt for dream segment", ErrViewRefUnauthorized)
	}
	if caller.Kind == model.CallerSegmentAttempt && caller.SegmentID != srcNode.SegmentID {
		return model.BackgroundViewReceipt{}, fmt.Errorf("%w: segment caller %q cannot record background receipt for %q", ErrViewRefUnauthorized, caller.SegmentID, srcNode.SegmentID)
	}
	if !e.callerAllowsWorkspace(caller, srcNode.WorkspaceID) {
		return model.BackgroundViewReceipt{}, fmt.Errorf("%w: workspace %q outside caller scope", ErrViewRefWorkspaceOutOfScope, srcNode.WorkspaceID)
	}

	var objCopy *model.GeneratedViewObjectRef
	if req.ObjectRef != nil {
		o := *req.ObjectRef
		if o.WorkspaceID == "" {
			o.WorkspaceID = srcNode.WorkspaceID
		}
		objCopy = &o
	}
	rec := model.BackgroundViewReceipt{
		SourceSegmentID:     srcNode.SegmentID,
		SourceWorkspaceID:   srcNode.WorkspaceID,
		DefinitionID:        strings.TrimSpace(req.DefinitionID),
		SnapshotID:          strings.TrimSpace(req.SnapshotID),
		ObjectRef:           objCopy,
		AttemptID:           strings.TrimSpace(req.AttemptID),
		AttemptNo:           req.AttemptNo,
		Summary:             redactViewSummary(req.Summary),
		ForegroundSegmentID: srcBr.HeadSegmentID,
		ForegroundPreserved: true,
		RecordedAt:          e.now().UTC(),
	}
	return e.store.SaveBackgroundViewReceipt(rec)
}

// BuildSanitizedViewHandoff builds strictly sanitized, non-granting view
// provenance references for segment handoff / fork / hot-merge / summary spine
// (GV-04 step 3, generated-views.md §5).
//   - Carries ONLY verifiable provenance and secret-redacted summary with GrantsAuthority=false.
//   - Refuses to inherit selection anchors, form/control values, grants, or view instances.
//   - Excludes cancelled/discarded branches and unmerged sibling branches.
func (e *Engine) BuildSanitizedViewHandoff(
	caller model.CallerIdentity,
	segmentID string,
) ([]model.GeneratedViewHandoffRef, error) {
	if err := e.ensureRunning(); err != nil {
		return nil, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return nil, fmt.Errorf("%w: %s", ErrViewRefUnauthorized, authErr.Message)
	}
	node, _, err := e.store.ResolveSegmentOrRef(segmentID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, ErrViewRefNotFound
		}
		return nil, err
	}
	if node.Status == model.SegmentStatusCancelled {
		return nil, fmt.Errorf("%w: cancelled segment %q cannot emit handoff view references", ErrViewRefSegmentUnreachable, node.SegmentID)
	}
	if caller.Kind == model.CallerSegmentAttempt {
		if caller.Scope.Role == model.SegmentRoleDream {
			return nil, fmt.Errorf("%w: dream caller cannot build mutable segment handoffs", ErrViewRefUnauthorized)
		}
		reach, rErr := e.store.ComputeSegmentReachability(caller.SegmentID)
		if rErr != nil {
			return nil, rErr
		}
		if _, ok := reach[node.SegmentID]; !ok {
			return nil, fmt.Errorf("%w: segment %q is not reachable from %q", ErrViewRefSegmentUnreachable, node.SegmentID, caller.SegmentID)
		}
	}
	if !e.callerAllowsWorkspace(caller, node.WorkspaceID) {
		return nil, fmt.Errorf("%w: workspace %q outside caller scope", ErrViewRefWorkspaceOutOfScope, node.WorkspaceID)
	}

	bindings, err := e.store.ListGeneratedViewBindingsBySegment(node.SegmentID)
	if err != nil {
		return nil, err
	}
	out := make([]model.GeneratedViewHandoffRef, 0, len(bindings))
	for _, b := range bindings {
		if node.Scope.IsProjectRestricted() && !node.Scope.AllowsProject(b.SourceKey.WorkspaceID) {
			continue
		}
		if !e.callerAllowsWorkspace(caller, b.SourceKey.WorkspaceID) {
			continue
		}
		resolved, rErr := e.store.ResolveHistoricalGeneratedView(b.SourceKey)
		if rErr != nil {
			continue
		}
		out = append(out, model.GeneratedViewHandoffRef{
			DefinitionID:    resolved.DefinitionID,
			PresentationRev: resolved.Presentation.Revision,
			SnapshotID:      resolved.Snapshot.SnapshotID,
			SourceKey:       resolved.SourceKey,
			TrustLevel:      resolved.Snapshot.TrustLevel,
			ObservedAt:      resolved.Snapshot.ObservedAt,
			RedactedSummary: redactViewSummary(resolved.Presentation.RedactedSummary),
			GrantsAuthority: false,
		})
	}
	return out, nil
}

// ReplayHistoricalGeneratedView replays a historical DeepUI message card purely
// from local immutable storage with ZERO query execution, ZERO model turns, and
// ZERO archive mutation (D167, GV-04-2).
func (e *Engine) ReplayHistoricalGeneratedView(
	caller model.CallerIdentity,
	sourceKey model.GeneratedViewSourceKey,
	viewerSegmentID string,
) (HistoricalReplayResult, error) {
	resolved, err := e.ResolveGeneratedViewInSegment(caller, ResolveViewInSegmentRequest{
		SourceKey:       &sourceKey,
		Mode:            model.GeneratedViewReadHistorical,
		ViewerSegmentID: viewerSegmentID,
	})
	if err != nil {
		return HistoricalReplayResult{}, err
	}
	return HistoricalReplayResult{
		Resolved:      resolved,
		QueryExecuted: false,
		ModelTurns:    0,
	}, nil
}

// CollectDreamReadableViewRefs implements the strictly read-only Dream view scan
// boundary (D162, D168, GV-04-2):
//   - Visits ONLY sealed non-dream segments causally reachable from refs/heads/main
//     (respecting fork anchors; excluding active segments, unmerged forks, and
//     cancelled/discarded branches).
//   - Returns strictly sanitized, non-granting provenance references (no selection,
//     no form values, no auth grants).
//   - Executes ZERO queries, ZERO model turns, and registers ZERO agreements/rules.
func (e *Engine) CollectDreamReadableViewRefs(caller model.CallerIdentity) (DreamViewScanResult, error) {
	if err := e.ensureRunning(); err != nil {
		return DreamViewScanResult{}, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return DreamViewScanResult{}, fmt.Errorf("%w: %s", ErrViewRefUnauthorized, authErr.Message)
	}
	if caller.Kind == model.CallerSegmentAttempt && caller.Scope.Role != model.SegmentRoleDream && caller.Scope.Role != model.SegmentRoleMain {
		return DreamViewScanResult{}, fmt.Errorf("%w: caller role %q cannot invoke dream view scan", ErrViewRefUnauthorized, caller.Scope.Role)
	}

	reach, err := e.store.ComputeSegmentReachability("dream")
	if err != nil {
		return DreamViewScanResult{}, err
	}
	segIDs := make([]string, 0, len(reach))
	for segID := range reach {
		segIDs = append(segIDs, segID)
	}
	slices.Sort(segIDs)

	var refs []model.GeneratedViewHandoffRef
	for _, segID := range segIDs {
		maxSeq := reach[segID]
		bindings, err := e.store.ListGeneratedViewBindingsBySegment(segID)
		if err != nil {
			return DreamViewScanResult{}, err
		}
		for _, b := range bindings {
			if maxSeq < storage.SegmentReachUnbounded {
				if maxSeq == 0 {
					continue
				}
				msgSeg, msgSeq, parsed := storage.ParseSegmentMessageID(b.SourceKey.MessageID)
				if !parsed || msgSeg != segID || msgSeq > maxSeq {
					continue
				}
			}
			if !e.callerAllowsWorkspace(caller, b.SourceKey.WorkspaceID) {
				continue
			}
			resolved, rErr := e.store.ResolveHistoricalGeneratedView(b.SourceKey)
			if rErr != nil {
				continue
			}
			refs = append(refs, model.GeneratedViewHandoffRef{
				DefinitionID:    resolved.DefinitionID,
				PresentationRev: resolved.Presentation.Revision,
				SnapshotID:      resolved.Snapshot.SnapshotID,
				SourceKey:       resolved.SourceKey,
				TrustLevel:      resolved.Snapshot.TrustLevel,
				ObservedAt:      resolved.Snapshot.ObservedAt,
				RedactedSummary: redactViewSummary(resolved.Presentation.RedactedSummary),
				GrantsAuthority: false,
			})
		}
	}

	return DreamViewScanResult{
		SegmentIDs:      segIDs,
		Refs:            refs,
		QueryExecuted:   false,
		ModelTurns:      0,
		RulesRegistered: 0,
	}, nil
}

// --- Internal verification & sanitization helpers ---

func (e *Engine) callerIsMaster(caller model.CallerIdentity) bool {
	return caller.Kind == model.CallerOwnerClient || (!e.standalone && caller.Kind == model.CallerLocalCLI)
}

func validateMessageSegmentMatch(src model.GeneratedViewSourceKey) error {
	if msgSeg, _, parsed := storage.ParseSegmentMessageID(src.MessageID); parsed && msgSeg != src.SegmentID {
		return fmt.Errorf("%w: message_id %q belongs to segment %q, not %q", ErrViewRefInvalid, src.MessageID, msgSeg, src.SegmentID)
	}
	return nil
}

func (e *Engine) verifyCallerWorkspaceAndSegmentReach(
	caller model.CallerIdentity,
	viewerSegID string,
	sourceKey model.GeneratedViewSourceKey,
) error {
	if err := validateMessageSegmentMatch(sourceKey); err != nil {
		return err
	}
	if !e.callerAllowsWorkspace(caller, sourceKey.WorkspaceID) {
		return fmt.Errorf("%w: view workspace %q is outside caller scope", ErrViewRefWorkspaceOutOfScope, sourceKey.WorkspaceID)
	}

	var reachTarget string
	if model.NormalizeBranchRef(viewerSegID) == "dream" {
		reachTarget = "dream"
	} else {
		viewerNode, _, err := e.store.ResolveSegmentOrRef(viewerSegID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return fmt.Errorf("%w: viewer segment %q not found", ErrViewRefSegmentUnreachable, viewerSegID)
			}
			return err
		}
		if viewerNode.Status == model.SegmentStatusCancelled {
			return fmt.Errorf("%w: viewer segment %q was cancelled/discarded", ErrViewRefSegmentUnreachable, viewerNode.SegmentID)
		}
		if viewerNode.Scope.IsProjectRestricted() && !viewerNode.Scope.AllowsProject(sourceKey.WorkspaceID) {
			return fmt.Errorf("%w: view workspace %q is outside segment %q allowed projects %v", ErrViewRefWorkspaceOutOfScope, sourceKey.WorkspaceID, viewerNode.SegmentID, viewerNode.Scope.AllowedProjects)
		}
		reachTarget = viewerNode.SegmentID
	}

	originNode, okOrigin, err := e.store.GetSegmentNode(sourceKey.SegmentID)
	if err != nil {
		return err
	}
	if !okOrigin {
		return fmt.Errorf("%w: origin segment %q not found", ErrViewRefSegmentUnreachable, sourceKey.SegmentID)
	}
	if originNode.WorkspaceID != "" && originNode.WorkspaceID != sourceKey.WorkspaceID {
		return fmt.Errorf("%w: origin segment %q workspace %q mismatches view workspace %q", ErrViewRefWorkspaceOutOfScope, originNode.SegmentID, originNode.WorkspaceID, sourceKey.WorkspaceID)
	}
	if originNode.Status == model.SegmentStatusCancelled {
		return fmt.Errorf("%w: origin segment %q was cancelled/discarded", ErrViewRefSegmentUnreachable, originNode.SegmentID)
	}

	reach, err := e.store.ComputeSegmentReachability(reachTarget)
	if err != nil {
		return err
	}
	maxSeq, reachable := reach[sourceKey.SegmentID]
	if !reachable {
		return fmt.Errorf("%w: segment %q is not reachable from %q", ErrViewRefSegmentUnreachable, sourceKey.SegmentID, reachTarget)
	}
	if maxSeq < storage.SegmentReachUnbounded {
		if maxSeq == 0 {
			return fmt.Errorf("%w: message %q in %q is after fork anchor (parent had 0 messages at fork)", ErrViewRefPostForkAnchor, sourceKey.MessageID, sourceKey.SegmentID)
		}
		msgSeg, msgSeq, parsed := storage.ParseSegmentMessageID(sourceKey.MessageID)
		if !parsed || msgSeg != sourceKey.SegmentID || msgSeq > maxSeq {
			return fmt.Errorf("%w: message %q exceeds fork anchor limit #%03d in %q", ErrViewRefPostForkAnchor, sourceKey.MessageID, maxSeq, sourceKey.SegmentID)
		}
	}
	return nil
}

func (e *Engine) verifyNotRevoked(
	caller model.CallerIdentity,
	grantID, defID, snapID, objectID, workspaceID string,
) error {
	rev, found, err := e.store.FindMatchingGeneratedViewRevocation(grantID, defID, snapID, objectID, workspaceID, caller.ID)
	if err != nil {
		return err
	}
	if found {
		reason := rev.Reason
		if reason == "" {
			reason = rev.RevocationID
		}
		return fmt.Errorf("%w: %s", ErrViewRefRevoked, reason)
	}
	return nil
}

func (e *Engine) verifyCallerAllowedObject(caller model.CallerIdentity, defID, objectID string) error {
	if (caller.Kind != model.CallerAppView && caller.Kind != model.CallerReflexRule) || len(caller.AllowedObjects) == 0 {
		return nil
	}
	if objectID != "" && slices.Contains(caller.AllowedObjects, objectID) {
		return nil
	}
	if defID != "" && slices.Contains(caller.AllowedObjects, defID) {
		return nil
	}
	return fmt.Errorf("%w: target (def=%q, obj=%q) is not in caller allowed objects", ErrViewRefUnauthorized, defID, objectID)
}

func (e *Engine) verifySegmentControlMatch(caller model.CallerIdentity, segmentID string, expectedControlVersion int64) error {
	node, br, err := e.store.ResolveSegmentOrRef(segmentID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return ErrViewRefSegmentUnreachable
		}
		return err
	}
	if node.IsTerminal() {
		return fmt.Errorf("%w: segment %q is %s", ErrViewRefSegmentSealed, node.SegmentID, node.Status)
	}
	curVer := segmentControlVersion(br, node)
	if expectedControlVersion > 0 && curVer != expectedControlVersion {
		return fmt.Errorf("%w: segment %q control version drifted (expected v%d, current v%d)", ErrViewRefControlConflict, node.SegmentID, expectedControlVersion, curVer)
	}
	takenOver, takenBy := segmentTakenOverState(br, node)
	if takenOver && !e.callerIsMaster(caller) {
		return fmt.Errorf("%w: segment %q is taken over by %s", ErrViewRefControlConflict, node.SegmentID, takenBy)
	}
	return nil
}

func (e *Engine) revokeScopedGrantByID(grantID string) {
	if e.auth == nil || strings.TrimSpace(grantID) == "" {
		return
	}
	e.auth.mu.Lock()
	defer e.auth.mu.Unlock()
	for _, g := range e.auth.scopedTokens {
		if g.Identity.GrantID == grantID {
			g.Revoked = true
		}
	}
}

func (e *Engine) isScopedGrantRevoked(grantID string) bool {
	if e.auth == nil || strings.TrimSpace(grantID) == "" {
		return false
	}
	e.auth.mu.RLock()
	defer e.auth.mu.RUnlock()
	for _, g := range e.auth.scopedTokens {
		if g.Identity.GrantID == grantID {
			return g.Revoked
		}
	}
	return false
}

func snapshotContainsObjectID(snap model.GeneratedViewResultSnapshot, objectID string) bool {
	if len(snap.Objects) == 0 && len(snap.ProjectedRows) == 0 {
		return false
	}
	for _, obj := range snap.Objects {
		if obj.ObjectID == objectID {
			return true
		}
	}
	for _, row := range snap.ProjectedRows {
		if idVal, ok := row["id"]; ok && idVal.Kind == model.ProjectedValString && idVal.Str == objectID {
			return true
		}
	}
	return false
}

func filterSnapshotRowsForObjectRef(snap model.GeneratedViewResultSnapshot, obj *model.GeneratedViewObjectRef) []map[string]model.ProjectedValue {
	if len(snap.ProjectedRows) == 0 {
		return nil
	}
	out := make([]map[string]model.ProjectedValue, 0, len(snap.ProjectedRows))
	for _, row := range snap.ProjectedRows {
		if obj != nil && obj.ObjectID != "" {
			idVal, hasID := row["id"]
			if !hasID || idVal.Kind != model.ProjectedValString || idVal.Str != obj.ObjectID {
				continue
			}
		}
		cloned := make(map[string]model.ProjectedValue, len(row))
		if obj != nil && obj.Field != "" {
			if idVal, ok := row["id"]; ok {
				cloned["id"] = idVal.Clone()
			}
			if fv, ok := row[obj.Field]; ok {
				cloned[obj.Field] = fv.Clone()
			}
		} else {
			for k, v := range row {
				cloned[k] = v.Clone()
			}
		}
		out = append(out, cloned)
	}
	return out
}

func redactViewSummary(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = gvSecretBearerRe.ReplaceAllString(s, "Bearer [REDACTED]")
	s = gvSecretOwnerEnvRe.ReplaceAllString(s, "DOROTHY_OWNER_TOKEN=[REDACTED]")
	s = gvSecretKeyAssignRe.ReplaceAllString(s, "$1=[REDACTED]")
	s = gvSecretPrefixRe.ReplaceAllString(s, "[REDACTED]")
	return s
}
