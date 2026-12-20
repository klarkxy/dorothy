package core

import (
	"errors"
	"fmt"
	"strings"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

// GV-05 sentinel errors for durable pinned Generated Views.
var (
	ErrPinInvalid           = errors.New("core: invalid pinned generated view request")
	ErrPinNotFound          = errors.New("core: pinned generated view not found")
	ErrPinUnauthorized      = errors.New("core: caller is not authorized for pinned generated view")
	ErrPinWorkspaceMismatch = errors.New("core: pinned generated view workspace mismatch or out of scope")
	ErrPinRevoked           = errors.New("core: pinned generated view access has been revoked")
	ErrPinVersionConflict   = errors.New("core: pinned generated view version conflict")
	ErrPinUnavailable       = errors.New("core: pinned generated view target is unavailable")
	ErrPinForbiddenContent  = errors.New("core: pinned payload contains forbidden credentials, channel, draft, or raw html")
)

func (e *Engine) callerCanMutatePins(caller model.CallerIdentity, action model.ActionName) bool {
	if e.callerIsMaster(caller) {
		return true
	}
	if caller.Kind == model.CallerAppView && e.auth != nil {
		return e.auth.HasRegisteredViewAction(caller, "", action)
	}
	return false
}

// PinGeneratedView saves a durable, workspace-scoped, reopenable shortcut to a
// confirmed GeneratedView DefinitionRevision and immutable SnapshotID without
// creating any reflex rule, schedule, background job, or long-term grant (GV-05, D169).
func (e *Engine) PinGeneratedView(
	caller model.CallerIdentity,
	req model.ViewPinRequest,
) (model.PinnedGeneratedViewEntry, bool, error) {
	if err := e.ensureRunning(); err != nil {
		return model.PinnedGeneratedViewEntry{}, false, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: %s", ErrPinUnauthorized, authErr.Message)
	}
	if !e.callerCanMutatePins(caller, model.ActionViewPin) {
		return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: caller %s cannot pin generated views", ErrPinUnauthorized, caller.SourceLabel())
	}

	ws := strings.TrimSpace(req.WorkspaceID)
	defID := strings.TrimSpace(req.DefinitionID)
	if ws == "" || defID == "" {
		return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: workspace_id and definition_id are required", ErrPinInvalid)
	}
	if !e.callerAllowsWorkspace(caller, ws) {
		return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: workspace %q outside caller scope", ErrPinWorkspaceMismatch, ws)
	}
	if err := e.verifyCallerAllowedObject(caller, defID, ""); err != nil {
		return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: %v", ErrPinUnauthorized, err)
	}
	if _, err := model.SanitizePinnedViewPreferences(req.Preferences); err != nil {
		return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: %v", ErrPinForbiddenContent, err)
	}
	if strings.TrimSpace(req.Label) != "" {
		if _, err := model.ValidatePinLabel(req.Label); err != nil {
			return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: %v", ErrPinForbiddenContent, err)
		}
	}
	for _, rr := range req.RuleRefs {
		if rr.GrantsAuthority {
			return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: rule_ref cannot grant authority", ErrPinInvalid)
		}
		if err := rr.Validate(); err != nil {
			return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: %v", ErrPinForbiddenContent, err)
		}
	}

	ptr, okPtr, err := e.store.GetGeneratedViewActivePointer(defID)
	if err != nil {
		return model.PinnedGeneratedViewEntry{}, false, err
	}
	if !okPtr {
		return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: definition %q not found", ErrPinNotFound, defID)
	}
	if ptr.SourceKey.WorkspaceID != ws {
		return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: definition %q belongs to workspace %q, not %q", ErrPinWorkspaceMismatch, defID, ptr.SourceKey.WorkspaceID, ws)
	}

	targetRev := req.PresentationRev
	if targetRev <= 0 {
		targetRev = ptr.ActivePresentationRev
	}
	defRev, okDef, err := e.store.GetGeneratedViewDefinitionRevision(defID, targetRev)
	if err != nil {
		return model.PinnedGeneratedViewEntry{}, false, err
	}
	if !okDef {
		return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: presentation rev %d not found", ErrPinNotFound, targetRev)
	}

	targetSnapID := strings.TrimSpace(req.SnapshotID)
	if targetSnapID == "" {
		targetSnapID = ptr.ActiveSnapshotID
	}
	snap, okSnap, err := e.store.GetGeneratedViewSnapshot(targetSnapID)
	if err != nil {
		return model.PinnedGeneratedViewEntry{}, false, err
	}
	if !okSnap {
		return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: snapshot %q not found", ErrPinNotFound, targetSnapID)
	}
	if snap.DefinitionID != defID || snap.SourceKey.WorkspaceID != ws {
		return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: snapshot %q does not belong to view %q in workspace %q", ErrPinWorkspaceMismatch, targetSnapID, defID, ws)
	}
	if snap.Status == model.SnapshotStatusRevoked {
		return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: snapshot %q is revoked", ErrPinRevoked, targetSnapID)
	}
	if err := e.verifyNotRevoked(caller, caller.GrantID, defID, targetSnapID, "", ws); err != nil {
		return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: %v", ErrPinRevoked, err)
	}
	for _, obj := range snap.Objects {
		if err := e.verifyNotRevoked(caller, caller.GrantID, defID, targetSnapID, obj.ObjectID, ws); err != nil {
			return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: %v", ErrPinRevoked, err)
		}
	}

	// Verify origin history binding and segment state before pinning.
	if _, okHist, err := e.store.GetGeneratedViewMessageBinding(defRev.SourceKey); err != nil {
		return model.PinnedGeneratedViewEntry{}, false, err
	} else if !okHist {
		return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: historical message binding missing", ErrPinUnavailable)
	}
	if originNode, okOrigin, err := e.store.GetSegmentNode(defRev.SourceKey.SegmentID); err != nil {
		return model.PinnedGeneratedViewEntry{}, false, err
	} else if okOrigin && originNode.Status == model.SegmentStatusCancelled {
		return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: origin segment %q was cancelled", ErrPinWorkspaceMismatch, originNode.SegmentID)
	}

	if viewerSeg := strings.TrimSpace(req.ViewerSegmentID); viewerSeg != "" {
		if err := e.verifyCallerWorkspaceAndSegmentReach(caller, viewerSeg, defRev.SourceKey); err != nil {
			return model.PinnedGeneratedViewEntry{}, false, fmt.Errorf("%w: %v", ErrPinWorkspaceMismatch, err)
		}
	}

	entry, created, err := e.store.PinGeneratedView(storage.PinGeneratedViewStorageRequest{
		WorkspaceID:     ws,
		DefinitionID:    defID,
		PresentationRev: targetRev,
		SnapshotID:      targetSnapID,
		Label:           req.Label,
		Preferences:     req.Preferences,
		RuleRefs:        req.RuleRefs,
		PinnedBy:        caller.SourceLabel(),
		ExpectedVersion: req.ExpectedVersion,
	})
	if err != nil {
		return model.PinnedGeneratedViewEntry{}, false, translatePinStorageError(err)
	}
	return entry, created, nil
}

// InspectPinnedGeneratedViews performs a strictly local startup/list visibility
// check over workspaceID's pinned entries with ZERO query execution, ZERO model
// turns, ZERO reflex executions, and ZERO notifications (GV-05 step 3).
func (e *Engine) InspectPinnedGeneratedViews(
	caller model.CallerIdentity,
	workspaceID string,
	viewerSegmentID string,
) ([]model.PinnedViewVisibilityReport, error) {
	if err := e.ensureRunning(); err != nil {
		return nil, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return nil, fmt.Errorf("%w: %s", ErrPinUnauthorized, authErr.Message)
	}
	ws := strings.TrimSpace(workspaceID)
	if ws == "" {
		return nil, fmt.Errorf("%w: workspace_id is required", ErrPinInvalid)
	}
	if !e.callerAllowsWorkspace(caller, ws) {
		return nil, fmt.Errorf("%w: workspace %q outside caller scope", ErrPinWorkspaceMismatch, ws)
	}

	entries, corrupted, err := e.store.ListPinnedGeneratedViews(ws)
	if err != nil {
		return nil, err
	}

	effViewerSeg := strings.TrimSpace(viewerSegmentID)
	if effViewerSeg == "" && caller.Kind == model.CallerSegmentAttempt {
		effViewerSeg = strings.TrimSpace(caller.SegmentID)
	}

	reports := make([]model.PinnedViewVisibilityReport, 0, len(entries)+len(corrupted))
	for _, entry := range entries {
		rep, _, _ := e.inspectSinglePinLocal(caller, ws, effViewerSeg, entry)
		reports = append(reports, rep)
	}
	for _, bad := range corrupted {
		reports = append(reports, model.PinnedViewVisibilityReport{
			Entry: model.PinnedGeneratedViewEntry{
				PinID:       bad.PinID,
				WorkspaceID: bad.WorkspaceID,
				Label:       bad.PinID,
				Dormant:     true,
			},
			Availability:    model.PinnedViewCorrupted,
			Readable:        false,
			Removable:       true,
			Reason:          bad.Err,
			StatusLabel:     "不可用 · 数据损坏",
			CapabilityLabel: model.PinnedViewSnapshotOnly.CapabilityLabel(),
		})
	}
	return reports, nil
}

// ReopenPinnedGeneratedView reopens a saved pinned entry strictly from local
// immutable storage with ZERO query/tool/reflex execution and ZERO model turns
// (GV-05-1, D169). Works 100% offline/model-free and fails closed on cross-workspace,
// revoked, corrupted, missing, or restricted-fork targets.
func (e *Engine) ReopenPinnedGeneratedView(
	caller model.CallerIdentity,
	req model.ViewPinReopenRequest,
) (model.ReopenedPinnedViewResult, error) {
	if err := e.ensureRunning(); err != nil {
		return model.ReopenedPinnedViewResult{}, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return model.ReopenedPinnedViewResult{}, fmt.Errorf("%w: %s", ErrPinUnauthorized, authErr.Message)
	}
	ws := strings.TrimSpace(req.WorkspaceID)
	pid := strings.TrimSpace(req.PinID)
	if ws == "" || pid == "" {
		return model.ReopenedPinnedViewResult{}, fmt.Errorf("%w: workspace_id and pin_id are required", ErrPinInvalid)
	}
	if !e.callerAllowsWorkspace(caller, ws) {
		return model.ReopenedPinnedViewResult{}, fmt.Errorf("%w: workspace %q outside caller scope", ErrPinWorkspaceMismatch, ws)
	}

	entry, found, err := e.store.GetPinnedGeneratedView(ws, pid)
	if err != nil {
		return model.ReopenedPinnedViewResult{}, fmt.Errorf("%w: %v", ErrPinUnavailable, err)
	}
	if !found {
		if otherWS, exists, fErr := e.store.FindPinnedGeneratedViewWorkspace(pid); fErr == nil && exists && otherWS != ws {
			return model.ReopenedPinnedViewResult{}, fmt.Errorf("%w: pin %q belongs to workspace %q, not %q", ErrPinWorkspaceMismatch, pid, otherWS, ws)
		}
		return model.ReopenedPinnedViewResult{}, fmt.Errorf("%w: pin %q not found in workspace %q", ErrPinNotFound, pid, ws)
	}

	effViewerSeg := strings.TrimSpace(req.ViewerSegmentID)
	if effViewerSeg == "" && caller.Kind == model.CallerSegmentAttempt {
		effViewerSeg = strings.TrimSpace(caller.SegmentID)
	}

	rep, defRev, snap := e.inspectSinglePinLocal(caller, ws, effViewerSeg, entry)
	if !rep.Readable {
		switch rep.Availability {
		case model.PinnedViewRevoked:
			return model.ReopenedPinnedViewResult{}, fmt.Errorf("%w: %s", ErrPinRevoked, rep.Reason)
		case model.PinnedViewOutOfScope:
			return model.ReopenedPinnedViewResult{}, fmt.Errorf("%w: %s", ErrPinWorkspaceMismatch, rep.Reason)
		default:
			return model.ReopenedPinnedViewResult{}, fmt.Errorf("%w (%s): %s", ErrPinUnavailable, rep.Availability, rep.Reason)
		}
	}

	var ptrVer int64
	if ptr, okPtr, pErr := e.store.GetGeneratedViewActivePointer(entry.DefinitionID); pErr == nil && okPtr {
		ptrVer = ptr.PointerVersion
	}

	resolved := model.ResolvedGeneratedView{
		Mode:            model.GeneratedViewReadHistorical,
		DefinitionID:    entry.DefinitionID,
		SourceKey:       entry.SourceKey,
		Presentation:    defRev,
		Snapshot:        snap,
		PointerVersion:  ptrVer,
		OfflineReadable: true,
	}

	return model.ReopenedPinnedViewResult{
		Entry:                 entry.Clone(),
		Resolved:              resolved,
		StatusLabel:           model.PinnedViewDormancyLabel,
		CapabilityLabel:       entry.Capability.CapabilityLabel(),
		ObservedAt:            snap.ObservedAt,
		ReadOnly:              true,
		Dormant:               true,
		OfflineReadable:       true,
		QueryExecuted:         false,
		ToolExecuted:          false,
		ReflexExecuted:        false,
		ModelTurns:            0,
		BackgroundJobsCreated: 0,
		RulesCreated:          0,
		NotificationsSent:     0,
	}, nil
}

// RenamePinnedGeneratedView updates a pinned entry's display label with
// workspace validation and optimistic CAS version checking (GV-05 step 2).
func (e *Engine) RenamePinnedGeneratedView(
	caller model.CallerIdentity,
	req model.ViewPinRenameRequest,
) (model.PinnedGeneratedViewEntry, error) {
	if err := e.ensureRunning(); err != nil {
		return model.PinnedGeneratedViewEntry{}, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return model.PinnedGeneratedViewEntry{}, fmt.Errorf("%w: %s", ErrPinUnauthorized, authErr.Message)
	}
	if !e.callerCanMutatePins(caller, model.ActionViewPinRename) {
		return model.PinnedGeneratedViewEntry{}, fmt.Errorf("%w: caller %s cannot rename pinned views", ErrPinUnauthorized, caller.SourceLabel())
	}
	ws := strings.TrimSpace(req.WorkspaceID)
	if ws == "" || strings.TrimSpace(req.PinID) == "" {
		return model.PinnedGeneratedViewEntry{}, fmt.Errorf("%w: workspace_id and pin_id are required", ErrPinInvalid)
	}
	if !e.callerAllowsWorkspace(caller, ws) {
		return model.PinnedGeneratedViewEntry{}, fmt.Errorf("%w: workspace %q outside caller scope", ErrPinWorkspaceMismatch, ws)
	}
	if err := e.verifyCallerAllowedObject(caller, "", req.PinID); err != nil {
		return model.PinnedGeneratedViewEntry{}, fmt.Errorf("%w: %v", ErrPinUnauthorized, err)
	}
	if _, err := model.ValidatePinLabel(req.Label); err != nil {
		return model.PinnedGeneratedViewEntry{}, fmt.Errorf("%w: %v", ErrPinForbiddenContent, err)
	}
	updated, err := e.store.RenamePinnedGeneratedView(ws, req.PinID, req.Label, req.ExpectedVersion)
	if err != nil {
		return model.PinnedGeneratedViewEntry{}, translatePinStorageError(err)
	}
	return updated, nil
}

// ReorderPinnedGeneratedViews updates workspace pin ordering atomically with
// workspace ownership and optimistic ExpectedVersions validation.
func (e *Engine) ReorderPinnedGeneratedViews(
	caller model.CallerIdentity,
	req model.ViewPinReorderRequest,
) ([]model.PinnedGeneratedViewEntry, error) {
	if err := e.ensureRunning(); err != nil {
		return nil, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return nil, fmt.Errorf("%w: %s", ErrPinUnauthorized, authErr.Message)
	}
	if !e.callerCanMutatePins(caller, model.ActionViewPinReorder) {
		return nil, fmt.Errorf("%w: caller %s cannot reorder pinned views", ErrPinUnauthorized, caller.SourceLabel())
	}
	ws := strings.TrimSpace(req.WorkspaceID)
	if ws == "" {
		return nil, fmt.Errorf("%w: workspace_id is required", ErrPinInvalid)
	}
	if !e.callerAllowsWorkspace(caller, ws) {
		return nil, fmt.Errorf("%w: workspace %q outside caller scope", ErrPinWorkspaceMismatch, ws)
	}
	for _, pid := range req.OrderedPinIDs {
		if err := e.verifyCallerAllowedObject(caller, "", pid); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrPinUnauthorized, err)
		}
	}
	out, err := e.store.ReorderPinnedGeneratedViews(ws, req.OrderedPinIDs, req.ExpectedVersions)
	if err != nil {
		return nil, translatePinStorageError(err)
	}
	return out, nil
}

// UnpinGeneratedView removes ONLY the pinned shortcut entry for (workspaceID, pinID).
// Historical message bindings, definitions, snapshots, and independently managed
// persistent reflex rules are strictly preserved untouched (GV-05 step 3, GV-05-2).
func (e *Engine) UnpinGeneratedView(
	caller model.CallerIdentity,
	req model.ViewUnpinRequest,
) (model.UnpinGeneratedViewResult, error) {
	if err := e.ensureRunning(); err != nil {
		return model.UnpinGeneratedViewResult{}, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return model.UnpinGeneratedViewResult{}, fmt.Errorf("%w: %s", ErrPinUnauthorized, authErr.Message)
	}
	if !e.callerCanMutatePins(caller, model.ActionViewUnpin) {
		return model.UnpinGeneratedViewResult{}, fmt.Errorf("%w: caller %s cannot unpin generated views", ErrPinUnauthorized, caller.SourceLabel())
	}
	ws := strings.TrimSpace(req.WorkspaceID)
	pid := strings.TrimSpace(req.PinID)
	if ws == "" || pid == "" {
		return model.UnpinGeneratedViewResult{}, fmt.Errorf("%w: workspace_id and pin_id are required", ErrPinInvalid)
	}
	if !e.callerAllowsWorkspace(caller, ws) {
		return model.UnpinGeneratedViewResult{}, fmt.Errorf("%w: workspace %q outside caller scope", ErrPinWorkspaceMismatch, ws)
	}

	// Inspect linked rules (read-only) before removal so caller gets clear notice.
	var linkedRuleIDs []string
	var activeRules int
	existingDefID := ""
	if existing, ok, gErr := e.store.GetPinnedGeneratedView(ws, pid); gErr == nil && ok {
		existingDefID = existing.DefinitionID
		linkedRuleIDs, activeRules = e.inspectLinkedReflexRules(existing.RuleRefs)
	}
	if err := e.verifyCallerAllowedObject(caller, existingDefID, pid); err != nil {
		return model.UnpinGeneratedViewResult{}, fmt.Errorf("%w: %v", ErrPinUnauthorized, err)
	}

	removed, existed, err := e.store.UnpinGeneratedView(ws, pid, req.ExpectedVersion)
	if err != nil {
		return model.UnpinGeneratedViewResult{}, translatePinStorageError(err)
	}
	if !existed {
		return model.UnpinGeneratedViewResult{}, fmt.Errorf("%w: pin %q not found in workspace %q", ErrPinNotFound, pid, ws)
	}

	notice := ""
	if len(linkedRuleIDs) > 0 {
		if activeRules > 0 {
			notice = fmt.Sprintf("已取消固定；%d 条关联的持久反射规则仍将独立运行，请在反射管理中单独暂停或撤销", activeRules)
		} else {
			notice = fmt.Sprintf("已取消固定；%d 条关联的持久反射规则保持独立存在，未被删除", len(linkedRuleIDs))
		}
	}

	return model.UnpinGeneratedViewResult{
		PinID:             pid,
		WorkspaceID:       ws,
		DefinitionID:      removed.DefinitionID,
		Removed:           true,
		HistoryPreserved:  true,
		RulesPreserved:    true,
		LinkedRuleIDs:     linkedRuleIDs,
		LinkedRulesNotice: notice,
	}, nil
}

// CleanupOrphanGeneratedViewRevisions cleans unreferenced orphan presentation
// revisions and snapshots while protecting history, active pointers, pinned
// entries, frozen dialogue refs, and execution evidence (GV-05 step 3).
func (e *Engine) CleanupOrphanGeneratedViewRevisions(
	caller model.CallerIdentity,
	req model.ViewPinCleanupRequest,
) (model.OrphanViewCleanupReport, error) {
	if err := e.ensureRunning(); err != nil {
		return model.OrphanViewCleanupReport{}, err
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return model.OrphanViewCleanupReport{}, fmt.Errorf("%w: %s", ErrPinUnauthorized, authErr.Message)
	}
	if !e.callerIsMaster(caller) {
		return model.OrphanViewCleanupReport{}, fmt.Errorf("%w: only master may run orphan view cleanup", ErrPinUnauthorized)
	}
	ws := strings.TrimSpace(req.WorkspaceID)
	if ws != "" && !e.callerAllowsWorkspace(caller, ws) {
		return model.OrphanViewCleanupReport{}, fmt.Errorf("%w: workspace %q outside caller scope", ErrPinWorkspaceMismatch, ws)
	}
	return e.store.CleanupOrphanGeneratedViewRevisions(ws)
}

func (e *Engine) inspectSinglePinLocal(
	caller model.CallerIdentity,
	workspaceID string,
	viewerSegmentID string,
	entry model.PinnedGeneratedViewEntry,
) (model.PinnedViewVisibilityReport, model.GeneratedViewDefinitionRevision, model.GeneratedViewResultSnapshot) {
	linkedIDs, activeRules := e.inspectLinkedReflexRules(entry.RuleRefs)
	base := model.PinnedViewVisibilityReport{
		Entry:             entry.Clone(),
		Removable:         true,
		CapabilityLabel:   entry.Capability.CapabilityLabel(),
		LinkedRuleIDs:     linkedIDs,
		ActiveLinkedRules: activeRules,
	}

	if err := entry.Validate(); err != nil {
		base.Availability = model.PinnedViewCorrupted
		base.StatusLabel = "不可用 · 数据损坏"
		base.Reason = err.Error()
		return base, model.GeneratedViewDefinitionRevision{}, model.GeneratedViewResultSnapshot{}
	}
	if entry.WorkspaceID != workspaceID || entry.SourceKey.WorkspaceID != workspaceID {
		base.Availability = model.PinnedViewOutOfScope
		base.StatusLabel = "不可用 · 跨工作区隔离"
		base.Reason = "workspace mismatch"
		return base, model.GeneratedViewDefinitionRevision{}, model.GeneratedViewResultSnapshot{}
	}
	if err := e.verifyCallerAllowedObject(caller, entry.DefinitionID, entry.PinID); err != nil {
		base.Availability = model.PinnedViewOutOfScope
		base.StatusLabel = "不可用 · 超出对象权限"
		base.Reason = err.Error()
		return base, model.GeneratedViewDefinitionRevision{}, model.GeneratedViewResultSnapshot{}
	}
	if err := e.verifyNotRevoked(caller, caller.GrantID, entry.DefinitionID, entry.SnapshotID, "", workspaceID); err != nil {
		base.Availability = model.PinnedViewRevoked
		base.StatusLabel = "不可用 · 权限已撤销"
		base.Reason = err.Error()
		return base, model.GeneratedViewDefinitionRevision{}, model.GeneratedViewResultSnapshot{}
	}

	defRev, okDef, err := e.store.GetGeneratedViewDefinitionRevision(entry.DefinitionID, entry.PresentationRev)
	if err != nil {
		base.Availability = model.PinnedViewCorrupted
		base.StatusLabel = "不可用 · 定义损坏"
		base.Reason = err.Error()
		return base, model.GeneratedViewDefinitionRevision{}, model.GeneratedViewResultSnapshot{}
	}
	if !okDef {
		base.Availability = model.PinnedViewMissingDefinition
		base.StatusLabel = "不可用 · 定义缺失"
		base.Reason = fmt.Sprintf("definition %q rev %d not found", entry.DefinitionID, entry.PresentationRev)
		return base, model.GeneratedViewDefinitionRevision{}, model.GeneratedViewResultSnapshot{}
	}
	if err := defRev.Validate(); err != nil {
		base.Availability = model.PinnedViewCorrupted
		base.StatusLabel = "不可用 · 定义损坏"
		base.Reason = err.Error()
		return base, model.GeneratedViewDefinitionRevision{}, model.GeneratedViewResultSnapshot{}
	}
	if defRev.SourceKey.WorkspaceID != workspaceID {
		base.Availability = model.PinnedViewOutOfScope
		base.StatusLabel = "不可用 · 跨工作区隔离"
		base.Reason = "definition workspace mismatch"
		return base, model.GeneratedViewDefinitionRevision{}, model.GeneratedViewResultSnapshot{}
	}

	snap, okSnap, err := e.store.GetGeneratedViewSnapshot(entry.SnapshotID)
	if err != nil {
		base.Availability = model.PinnedViewCorrupted
		base.StatusLabel = "不可用 · 快照损坏"
		base.Reason = err.Error()
		return base, model.GeneratedViewDefinitionRevision{}, model.GeneratedViewResultSnapshot{}
	}
	if !okSnap {
		base.Availability = model.PinnedViewMissingSnapshot
		base.StatusLabel = "不可用 · 快照缺失"
		base.Reason = fmt.Sprintf("snapshot %q not found", entry.SnapshotID)
		return base, model.GeneratedViewDefinitionRevision{}, model.GeneratedViewResultSnapshot{}
	}
	if err := snap.Validate(); err != nil {
		base.Availability = model.PinnedViewCorrupted
		base.StatusLabel = "不可用 · 快照损坏"
		base.Reason = err.Error()
		return base, model.GeneratedViewDefinitionRevision{}, model.GeneratedViewResultSnapshot{}
	}
	if snap.DefinitionID != entry.DefinitionID || snap.SourceKey.WorkspaceID != workspaceID {
		base.Availability = model.PinnedViewOutOfScope
		base.StatusLabel = "不可用 · 快照归属不符"
		base.Reason = "snapshot ownership mismatch"
		return base, model.GeneratedViewDefinitionRevision{}, model.GeneratedViewResultSnapshot{}
	}
	if snap.Status == model.SnapshotStatusRevoked {
		base.Availability = model.PinnedViewRevoked
		base.StatusLabel = "不可用 · 权限已撤销"
		base.Reason = "snapshot revoked"
		return base, model.GeneratedViewDefinitionRevision{}, model.GeneratedViewResultSnapshot{}
	}

	// Check every object referenced in the snapshot for object-level revocation.
	for _, obj := range snap.Objects {
		if err := e.verifyNotRevoked(caller, caller.GrantID, entry.DefinitionID, entry.SnapshotID, obj.ObjectID, workspaceID); err != nil {
			base.Availability = model.PinnedViewRevoked
			base.StatusLabel = "不可用 · 权限已撤销"
			base.Reason = err.Error()
			return base, model.GeneratedViewDefinitionRevision{}, model.GeneratedViewResultSnapshot{}
		}
	}

	// Local history presence check.
	if _, okHist, err := e.store.GetGeneratedViewMessageBinding(entry.SourceKey); err != nil {
		base.Availability = model.PinnedViewCorrupted
		base.StatusLabel = "不可用 · 历史索引损坏"
		base.Reason = err.Error()
		return base, model.GeneratedViewDefinitionRevision{}, model.GeneratedViewResultSnapshot{}
	} else if !okHist {
		base.Availability = model.PinnedViewMissingHistory
		base.StatusLabel = "不可用 · 历史缺失"
		base.Reason = fmt.Sprintf("historical binding for %s not found", entry.SourceKey.CanonicalKey())
		return base, model.GeneratedViewDefinitionRevision{}, model.GeneratedViewResultSnapshot{}
	}

	originNode, okOrigin, err := e.store.GetSegmentNode(entry.SourceKey.SegmentID)
	if err != nil {
		base.Availability = model.PinnedViewCorrupted
		base.StatusLabel = "不可用 · 段记录损坏"
		base.Reason = err.Error()
		return base, model.GeneratedViewDefinitionRevision{}, model.GeneratedViewResultSnapshot{}
	}
	if !okOrigin {
		base.Availability = model.PinnedViewMissingHistory
		base.StatusLabel = "不可用 · 来源段缺失"
		base.Reason = fmt.Sprintf("origin segment %q not found", entry.SourceKey.SegmentID)
		return base, model.GeneratedViewDefinitionRevision{}, model.GeneratedViewResultSnapshot{}
	}
	if originNode.Status == model.SegmentStatusCancelled {
		base.Availability = model.PinnedViewOutOfScope
		base.StatusLabel = "不可用 · 分支已废弃"
		base.Reason = fmt.Sprintf("origin segment %q was cancelled", originNode.SegmentID)
		return base, model.GeneratedViewDefinitionRevision{}, model.GeneratedViewResultSnapshot{}
	}

	// Restricted fork & Segment DAG reachability check when viewing from a segment.
	if viewerSegmentID != "" {
		if err := e.verifyCallerWorkspaceAndSegmentReach(caller, viewerSegmentID, entry.SourceKey); err != nil {
			base.Availability = model.PinnedViewOutOfScope
			base.StatusLabel = "不可用 · 受限分叉不可见"
			base.Reason = err.Error()
			return base, model.GeneratedViewDefinitionRevision{}, model.GeneratedViewResultSnapshot{}
		}
	}

	base.Availability = model.PinnedViewAvailable
	base.Readable = true
	base.StatusLabel = model.PinnedViewDormancyLabel
	return base, defRev, snap
}

func (e *Engine) inspectLinkedReflexRules(refs []model.PinnedViewRuleNavRef) ([]string, int) {
	if len(refs) == 0 || e.store == nil {
		return nil, 0
	}
	ids := make([]string, 0, len(refs))
	active := 0
	for _, r := range refs {
		if strings.TrimSpace(r.RuleID) == "" {
			continue
		}
		ids = append(ids, r.RuleID)
		if rule, ok, err := e.store.GetReflexRule(r.RuleID); err == nil && ok && rule.Status == model.ReflexRuleEnabled {
			active++
		}
	}
	return ids, active
}

func translatePinStorageError(err error) error {
	if err == nil {
		return nil
	}
	var conflict *storage.VersionConflictError
	if errors.As(err, &conflict) {
		return fmt.Errorf("%w: %v", ErrPinVersionConflict, err)
	}
	switch {
	case errors.Is(err, storage.ErrPinCrossWorkspace):
		return fmt.Errorf("%w: %v", ErrPinWorkspaceMismatch, err)
	case errors.Is(err, storage.ErrNotFound):
		return fmt.Errorf("%w: %v", ErrPinNotFound, err)
	case errors.Is(err, storage.ErrInvalidGeneratedView):
		return fmt.Errorf("%w: %v", ErrPinInvalid, err)
	default:
		return err
	}
}
