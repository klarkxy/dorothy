package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

const (
	maxGV06VerifiedExecRecords = 256
	maxGV06PendingBindings     = 256
	maxGV06DedupEntries        = 256
)

// GV06PostExecHook is an optional test hook invoked after ExecuteTemporaryReflex
// completes inside RefreshGeneratedView and before post-execution auth/fencing
// checks, allowing deterministic out-of-order and mid-refresh revocation tests.
type GV06PostExecHook func(ctx context.Context, defID string, req model.GeneratedViewRefreshRequest)

type gv06VerifiedStepRecord struct {
	StepID       string
	Op           model.ActionName
	Kind         model.ReflexStepKind
	WorkspaceID  string
	StatusFilter string
	GroupBy      string
	UnknownLabel string
	PageSize     int
	MaxPages     int
	Budget       model.ReflexBudget
	Coverage     model.ReflexCoverage
	Items        []map[string]any
	Available    []string
}

type gv06VerifiedExecRecord struct {
	RunID       string
	CallerKind  model.CallerKind
	CallerID    string
	CallerScope string
	SegmentID   string
	TurnID      string
	WorkspaceID string
	ObservedAt  time.Time
	ExpiresAt   time.Time
	Steps       map[string]gv06VerifiedStepRecord
}

type gv06PendingBinding struct {
	TicketID            string
	BlockKey            string
	WorkspaceID         string
	SegmentID           string
	TurnID              string
	BlockID             string
	BlockIndex          int
	CallerKind          model.CallerKind
	CallerID            string
	CallerScope         string
	SourceExecutionID   string
	ResultStepID        string
	AllowedFields       []string
	Recipe              model.ManagedTaskQueryRecipe
	Evidence            model.VerifiedExecutionEvidence
	CreatedAt           time.Time
	ExpiresAt           time.Time
	Consumed            bool
	ConsumedBySourceKey string
	Duplicate           bool
}

type gv06ViewRefreshTrack struct {
	Recipe              model.ManagedTaskQueryRecipe
	LastPublishedGen    uint64
	LastPublishedEpoch  uint64
	LastConfirmedSnapID string
	LastConfirmedAt     time.Time
}

type gv06InFlightRefresh struct {
	done chan struct{}
	resp model.GeneratedViewRefreshResponse
	err  *ActionExecError
}

type gv06DedupEntry struct {
	resp      model.GeneratedViewRefreshResponse
	updatedAt time.Time
}

// gv06Manager stores ephemeral Core-side verified execution receipts, single-use
// turn binding tickets, verified refresh recipes, request deduplication state,
// and out-of-order refresh generation watermarks. It creates ZERO persistent
// reflex rules, ZERO schedules, and ZERO background pollers (D170, GV-06).
type gv06Manager struct {
	mu           sync.Mutex
	ticketSeq    atomic.Uint64
	execOrder    []string
	execs        map[string]*gv06VerifiedExecRecord
	pendingByKey map[string]*gv06PendingBinding
	pendingByID  map[string]*gv06PendingBinding
	views        map[string]*gv06ViewRefreshTrack // keyed by DefinitionID
	inFlight     map[string]*gv06InFlightRefresh
	dedupOrder   []string
	dedup        map[string]gv06DedupEntry
	postExecHook GV06PostExecHook
}

func newGV06Manager() *gv06Manager {
	return &gv06Manager{
		execs:        make(map[string]*gv06VerifiedExecRecord),
		pendingByKey: make(map[string]*gv06PendingBinding),
		pendingByID:  make(map[string]*gv06PendingBinding),
		views:        make(map[string]*gv06ViewRefreshTrack),
		inFlight:     make(map[string]*gv06InFlightRefresh),
		dedup:        make(map[string]gv06DedupEntry),
	}
}

func (e *Engine) ensureGV06() *gv06Manager {
	if e.gv06 != nil {
		return e.gv06
	}
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()
	if e.gv06 == nil {
		e.gv06 = newGV06Manager()
	}
	return e.gv06
}

// SetGV06PostExecHook installs an optional deterministic test hook invoked right
// after ExecuteTemporaryReflex completes inside RefreshGeneratedView.
func (e *Engine) SetGV06PostExecHook(fn GV06PostExecHook) {
	mgr := e.ensureGV06()
	mgr.mu.Lock()
	mgr.postExecHook = fn
	mgr.mu.Unlock()
}

func (e *Engine) getGV06PostExecHook() GV06PostExecHook {
	mgr := e.ensureGV06()
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	return mgr.postExecHook
}

// RequestViewBinding implements the `view.bind` action (GV-06 step 1).
// It validates execution ID, result step, caller, segment, workspace, turn,
// block, and allowed fields, minting a single-use binding ticket consumed once
// by the host when finalizing the message block.
func (e *Engine) RequestViewBinding(
	ctx context.Context,
	caller model.CallerIdentity,
	req model.ViewBindActionRequest,
) (model.ViewBindActionResponse, *ActionExecError) {
	_ = ctx
	if err := e.ensureRunning(); err != nil {
		return model.ViewBindActionResponse{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return model.ViewBindActionResponse{}, fromAuthError(authErr)
	}
	if caller.Kind == model.CallerSegmentAttempt {
		if caller.Scope.Role == model.SegmentRoleDream || caller.Scope.Role == model.SegmentRoleTask {
			return model.ViewBindActionResponse{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "view_bind_forbidden",
				Message: fmt.Sprintf("segment role %q is not allowed to bind generated views", caller.Scope.Role),
			}
		}
	}
	if err := req.Validate(); err != nil {
		return model.ViewBindActionResponse{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_bind_request",
			Message: err.Error(),
		}
	}

	now := e.now().UTC()
	mgr := e.ensureGV06()
	mgr.mu.Lock()
	defer mgr.mu.Unlock()

	execRec, ok := mgr.execs[strings.TrimSpace(req.SourceExecutionID)]
	if !ok || execRec == nil {
		return model.ViewBindActionResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "execution_not_verified",
			Message: fmt.Sprintf("source_execution_id %q is unknown or not a verified read-only task query", req.SourceExecutionID),
		}
	}
	if !execRec.ExpiresAt.IsZero() && now.After(execRec.ExpiresAt) {
		return model.ViewBindActionResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "binding_expired",
			Message: fmt.Sprintf("execution %q expired for turn binding", req.SourceExecutionID),
		}
	}

	stepRec, hasStep := execRec.Steps[strings.TrimSpace(req.ResultStepID)]
	if !hasStep {
		return model.ViewBindActionResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "result_step_not_verified",
			Message: fmt.Sprintf("result_step_id %q is not a verified read-only task step in %q", req.ResultStepID, req.SourceExecutionID),
		}
	}

	if execRec.CallerKind != caller.Kind || execRec.CallerID != strings.TrimSpace(caller.ID) || execRec.CallerScope != callerScopeKey(caller) {
		return model.ViewBindActionResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "caller_mismatch",
			Message: "caller does not match the verified execution owner",
		}
	}

	wsID := firstNonEmpty(req.WorkspaceID, stepRec.WorkspaceID, execRec.WorkspaceID)
	if wsID == "" || wsID != stepRec.WorkspaceID {
		return model.ViewBindActionResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_mismatch",
			Message: fmt.Sprintf("requested workspace %q does not match verified execution workspace %q", req.WorkspaceID, stepRec.WorkspaceID),
		}
	}
	if !e.callerAllowsWorkspace(caller, wsID) {
		return model.ViewBindActionResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("workspace %q is outside caller scope", wsID),
		}
	}

	segID := firstNonEmpty(req.SegmentID, caller.SegmentID, execRec.SegmentID)
	if segID == "" {
		return model.ViewBindActionResponse{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_bind_request",
			Message: "segment_id is required to bind a generated view",
		}
	}
	if caller.Kind == model.CallerSegmentAttempt && caller.SegmentID != segID {
		return model.ViewBindActionResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "cross_segment_binding_forbidden",
			Message: fmt.Sprintf("caller segment %q cannot bind view in segment %q", caller.SegmentID, segID),
		}
	}
	if execRec.SegmentID != "" && execRec.SegmentID != segID {
		return model.ViewBindActionResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "cross_segment_binding_forbidden",
			Message: fmt.Sprintf("execution belongs to segment %q, cannot bind in segment %q", execRec.SegmentID, segID),
		}
	}

	segNode, br, segErr := e.store.ResolveSegmentOrRef(segID)
	if segErr != nil {
		return model.ViewBindActionResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "segment_unreachable",
			Message: fmt.Sprintf("segment %q not found", segID),
		}
	}
	if segNode.Role == model.SegmentRoleDream || br.ReadOnly || segNode.IsTerminal() {
		return model.ViewBindActionResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "segment_not_bindable",
			Message: fmt.Sprintf("segment %q (%s) cannot accept new view bindings", segNode.SegmentID, segNode.Status),
		}
	}
	if segNode.WorkspaceID != "" && segNode.WorkspaceID != wsID {
		return model.ViewBindActionResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_mismatch",
			Message: fmt.Sprintf("segment %q belongs to workspace %q, not %q", segNode.SegmentID, segNode.WorkspaceID, wsID),
		}
	}

	turnID := firstNonEmpty(req.TurnID, caller.AttemptID, execRec.TurnID)
	if caller.Kind == model.CallerSegmentAttempt && caller.AttemptID != "" && turnID != "" && turnID != caller.AttemptID {
		return model.ViewBindActionResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "turn_mismatch",
			Message: fmt.Sprintf("turn_id %q does not match active caller attempt %q", turnID, caller.AttemptID),
		}
	}
	if execRec.TurnID != "" && turnID != "" && execRec.TurnID != turnID {
		return model.ViewBindActionResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "turn_mismatch",
			Message: fmt.Sprintf("execution turn %q does not match requested turn %q", execRec.TurnID, turnID),
		}
	}

	availSet := make(map[string]bool, len(stepRec.Available))
	for _, f := range stepRec.Available {
		availSet[f] = true
	}
	if len(stepRec.Items) == 0 {
		for _, f := range model.AllowedTaskProjectionFields {
			availSet[f] = true
		}
	}
	for _, f := range req.AllowedFields {
		trimmed := strings.TrimSpace(f)
		if !availSet[trimmed] {
			return model.ViewBindActionResponse{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "field_not_approved",
				Message: fmt.Sprintf("field %q is not present in verified execution step %q", trimmed, stepRec.StepID),
			}
		}
	}

	groupBy := firstNonEmpty(req.GroupBy, stepRec.GroupBy)
	unknownLabel := firstNonEmpty(req.UnknownLabel, stepRec.UnknownLabel, "未知")
	recipe, recipeErr := (model.ManagedTaskQueryRecipe{
		ActionName:    model.ActionTaskList,
		WorkspaceID:   wsID,
		StatusFilter:  stepRec.StatusFilter,
		WindowDays:    req.WindowDays,
		WindowLabel:   strings.TrimSpace(req.WindowLabel),
		TimeField:     strings.TrimSpace(req.TimeField),
		GroupBy:       groupBy,
		UnknownLabel:  unknownLabel,
		AllowedFields: slices.Clone(req.AllowedFields),
		PageSize:      stepRec.PageSize,
		MaxPages:      stepRec.MaxPages,
		Budget:        stepRec.Budget,
		SourceStepID:  stepRec.StepID,
		SourceRunID:   execRec.RunID,
	}).NormalizeAndValidate()
	if recipeErr != nil {
		return model.ViewBindActionResponse{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_recipe",
			Message: recipeErr.Error(),
		}
	}

	blockKey := gv06BlockLocatorKey(wsID, segNode.SegmentID, turnID, req.BlockID)
	if existing, dup := mgr.pendingByKey[blockKey]; dup && existing != nil {
		existing.Duplicate = true
		return model.ViewBindActionResponse{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "duplicate_block_binding",
			Message: fmt.Sprintf("block %q already has a view binding in this turn", req.BlockID),
		}
	}

	projected := projectTaskItemsWithRecipe(stepRec.Items, stepRec.Coverage, recipe, now)

	ev := model.VerifiedExecutionEvidence{
		ExecutionID:     execRec.RunID,
		StepID:          stepRec.StepID,
		ActionName:      model.ActionTaskList,
		ReadOnly:        true,
		WorkspaceID:     wsID,
		SegmentID:       segNode.SegmentID,
		TurnID:          turnID,
		CallerKind:      caller.Kind,
		CallerID:        strings.TrimSpace(caller.ID),
		ObservedAt:      execRec.ObservedAt,
		ExpiresAt:       execRec.ExpiresAt,
		Coverage:        projected.Coverage,
		Objects:         projected.Objects,
		AvailableFields: slices.Clone(recipe.AllowedFields),
		Rows:            projected.Rows,
		Metrics:         projected.Metrics,
		StatusFilter:    recipe.StatusFilter,
		WindowDays:      recipe.WindowDays,
		TimeField:       recipe.TimeField,
		GroupBy:         recipe.GroupBy,
		UnknownLabel:    recipe.UnknownLabel,
	}

	ticketID := fmt.Sprintf("gvbind-%04d", mgr.ticketSeq.Add(1))
	pending := &gv06PendingBinding{
		TicketID:          ticketID,
		BlockKey:          blockKey,
		WorkspaceID:       wsID,
		SegmentID:         segNode.SegmentID,
		TurnID:            turnID,
		BlockID:           strings.TrimSpace(req.BlockID),
		BlockIndex:        req.BlockIndex,
		CallerKind:        caller.Kind,
		CallerID:          strings.TrimSpace(caller.ID),
		CallerScope:       callerScopeKey(caller),
		SourceExecutionID: execRec.RunID,
		ResultStepID:      stepRec.StepID,
		AllowedFields:     slices.Clone(recipe.AllowedFields),
		Recipe:            recipe,
		Evidence:          ev,
		CreatedAt:         now,
		ExpiresAt:         execRec.ExpiresAt,
	}
	mgr.pendingByKey[blockKey] = pending
	mgr.pendingByID[ticketID] = pending
	pruneGV06PendingLocked(mgr, now)

	return model.ViewBindActionResponse{
		TicketID:          ticketID,
		WorkspaceID:       wsID,
		SegmentID:         segNode.SegmentID,
		TurnID:            turnID,
		BlockID:           pending.BlockID,
		BlockIndex:        pending.BlockIndex,
		SourceExecutionID: execRec.RunID,
		ResultStepID:      stepRec.StepID,
		AllowedFields:     slices.Clone(recipe.AllowedFields),
		Coverage:          projected.Coverage,
		Recipe:            recipe,
		ExpiresAt:         pending.ExpiresAt,
		SingleUse:         true,
	}, nil
}

// FinalizeBoundGeneratedViewRequest is invoked by the host when finalizing a
// DeepUI message block, consuming at most one verified single-use turn binding.
type FinalizeBoundGeneratedViewRequest struct {
	SourceKey              model.GeneratedViewSourceKey
	StreamKey              *model.GeneratedViewStreamKey
	TurnID                 string
	TicketID               string
	RawSource              string
	Layout                 model.NormalizedViewLayout
	Provenance             model.GeneratedViewProvenance
	ChangeSummary          string
	CreatedBy              string
	FromToolOutputFence    bool
	ExplicitBindingAttempt *model.ViewBindingRequest
}

// BindFinalizedGeneratedView consumes a pending turn binding at most ONCE and
// creates the durable GeneratedView. Missing, duplicate, expired, forged,
// already-consumed, cross-segment, or tool-fence bindings ALWAYS degrade cleanly
// to a static non-refreshable card (D170, GV-06 step 1 & 2).
func (e *Engine) BindFinalizedGeneratedView(
	ctx context.Context,
	caller model.CallerIdentity,
	req FinalizeBoundGeneratedViewRequest,
) (storage.CreateGeneratedViewResult, error) {
	_ = ctx
	if err := e.ensureRunning(); err != nil {
		return storage.CreateGeneratedViewResult{}, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return storage.CreateGeneratedViewResult{}, fmt.Errorf("%w: %s", ErrViewRefUnauthorized, authErr.Message)
	}
	if err := req.SourceKey.Validate(); err != nil {
		return storage.CreateGeneratedViewResult{}, fmt.Errorf("%w: %v", ErrViewRefInvalid, err)
	}

	now := e.now().UTC()
	if req.FromToolOutputFence || containsExternalFence(req.RawSource) {
		return e.createDegradedStaticView(caller, req, "untrusted_tool_output_fence")
	}

	mgr := e.ensureGV06()
	turnID := strings.TrimSpace(req.TurnID)
	if turnID == "" && req.StreamKey != nil {
		turnID = strings.TrimSpace(req.StreamKey.TurnID)
	}
	blockKey := gv06BlockLocatorKey(req.SourceKey.WorkspaceID, req.SourceKey.SegmentID, turnID, req.SourceKey.BlockID)

	var (
		matchedTicket *gv06PendingBinding
		degradeReason string
	)

	mgr.mu.Lock()
	if tid := strings.TrimSpace(req.TicketID); tid != "" {
		t := mgr.pendingByID[tid]
		if t == nil {
			degradeReason = "binding_ticket_not_found"
		} else {
			matchedTicket = t
		}
	} else {
		matchedTicket = mgr.pendingByKey[blockKey]
	}

	if matchedTicket != nil && degradeReason == "" {
		switch {
		case matchedTicket.Duplicate:
			degradeReason = "duplicate_block_binding"
		case matchedTicket.Consumed:
			degradeReason = "binding_already_consumed"
		case !matchedTicket.ExpiresAt.IsZero() && now.After(matchedTicket.ExpiresAt):
			degradeReason = "binding_expired"
		case matchedTicket.WorkspaceID != req.SourceKey.WorkspaceID:
			degradeReason = "binding_workspace_mismatch"
		case matchedTicket.SegmentID != req.SourceKey.SegmentID:
			degradeReason = "binding_segment_mismatch"
		case matchedTicket.BlockID != req.SourceKey.BlockID:
			degradeReason = "binding_block_mismatch"
		case matchedTicket.TurnID != "" && matchedTicket.TurnID != turnID:
			degradeReason = "binding_turn_mismatch"
		default:
			matchedTicket.Consumed = true
			matchedTicket.ConsumedBySourceKey = req.SourceKey.CanonicalKey()
		}
	}
	mgr.mu.Unlock()

	if degradeReason != "" {
		return e.createDegradedStaticView(caller, req, degradeReason)
	}

	if matchedTicket == nil {
		createReq := storage.CreateGeneratedViewRequest{
			SourceKey:     req.SourceKey,
			StreamKey:     req.StreamKey,
			Provenance:    req.Provenance,
			RawSource:     req.RawSource,
			Layout:        req.Layout,
			ChangeSummary: req.ChangeSummary,
			CreatedBy:     req.CreatedBy,
		}
		if req.ExplicitBindingAttempt != nil {
			createReq.Bindings = []model.ViewBindingRequest{*req.ExplicitBindingAttempt}
			createReq.BindingVerifier = e.store.NewReflexRunBindingVerifier()
		}
		return e.CreateGeneratedViewForSegment(caller, createReq)
	}

	bindReq := model.ViewBindingRequest{
		SourceExecutionID: matchedTicket.SourceExecutionID,
		ResultStepID:      matchedTicket.ResultStepID,
		AllowedFields:     slices.Clone(matchedTicket.AllowedFields),
		WorkspaceID:       matchedTicket.WorkspaceID,
		SegmentID:         matchedTicket.SegmentID,
		TurnID:            matchedTicket.TurnID,
		BlockID:           matchedTicket.BlockID,
		BlockIndex:        matchedTicket.BlockIndex,
		CallerKind:        matchedTicket.CallerKind,
		CallerID:          matchedTicket.CallerID,
	}
	verifier := &staticEvidenceVerifier{ev: matchedTicket.Evidence}

	res, err := e.CreateGeneratedViewForSegment(caller, storage.CreateGeneratedViewRequest{
		SourceKey:       req.SourceKey,
		StreamKey:       req.StreamKey,
		Provenance:      req.Provenance,
		RawSource:       req.RawSource,
		Layout:          req.Layout,
		ChangeSummary:   req.ChangeSummary,
		CreatedBy:       req.CreatedBy,
		Bindings:        []model.ViewBindingRequest{bindReq},
		BindingVerifier: verifier,
	})
	if err != nil {
		return storage.CreateGeneratedViewResult{}, err
	}

	if res.Snapshot.IsRefreshable() {
		mgr.mu.Lock()
		mgr.views[res.Definition.DefinitionID] = &gv06ViewRefreshTrack{
			Recipe:              matchedTicket.Recipe,
			LastConfirmedSnapID: res.Snapshot.SnapshotID,
			LastConfirmedAt:     res.Snapshot.ObservedAt,
		}
		mgr.mu.Unlock()
	}

	return res, nil
}

func (e *Engine) createDegradedStaticView(
	caller model.CallerIdentity,
	req FinalizeBoundGeneratedViewRequest,
	reason string,
) (storage.CreateGeneratedViewResult, error) {
	failVerifier := &alwaysFailBindingVerifier{reason: reason}
	dummyBind := model.ViewBindingRequest{
		SourceExecutionID: "unverified",
		ResultStepID:      "unverified",
		AllowedFields:     []string{"id"},
		WorkspaceID:       req.SourceKey.WorkspaceID,
		SegmentID:         req.SourceKey.SegmentID,
		TurnID:            strings.TrimSpace(req.TurnID),
		BlockID:           req.SourceKey.BlockID,
		CallerKind:        caller.Kind,
		CallerID:          firstNonEmpty(caller.ID, "host"),
	}
	return e.CreateGeneratedViewForSegment(caller, storage.CreateGeneratedViewRequest{
		SourceKey:       req.SourceKey,
		StreamKey:       req.StreamKey,
		Provenance:      req.Provenance,
		RawSource:       req.RawSource,
		Layout:          req.Layout,
		ChangeSummary:   req.ChangeSummary,
		CreatedBy:       req.CreatedBy,
		Bindings:        []model.ViewBindingRequest{dummyBind},
		BindingVerifier: failVerifier,
	})
}

type staticEvidenceVerifier struct {
	ev model.VerifiedExecutionEvidence
}

func (v *staticEvidenceVerifier) VerifyExecutionBinding(_ model.ViewBindingRequest) (*model.VerifiedExecutionEvidence, error) {
	cp := v.ev
	return &cp, nil
}

type alwaysFailBindingVerifier struct {
	reason string
}

func (v *alwaysFailBindingVerifier) VerifyExecutionBinding(_ model.ViewBindingRequest) (*model.VerifiedExecutionEvidence, error) {
	return nil, errors.New(v.reason)
}
