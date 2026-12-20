package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"dorothy/internal/model"
)

// GV-05 UI sentinel errors.
var (
	ErrPinnedViewBridgeUnavailable = errors.New("core bridge does not support managed view pin actions")
	ErrPinnedViewUnavailable       = errors.New("pinned generated view is unavailable")
)

// DeepViewPinMetrics records GV-05 client-side lifecycle counters proving
// zero query/tool/reflex execution, zero model turns, and zero rule creations
// across pin, restore, workspace switch, and reopen flows (GV-05-1).
type DeepViewPinMetrics struct {
	PinCalls          int
	RestoreCalls      int
	ReopenCalls       int
	RenameCalls       int
	ReorderCalls      int
	UnpinCalls        int
	QueryCount        int // invariant: always 0
	ToolCount         int // invariant: always 0
	ReflexCount       int // invariant: always 0
	ModelTurns        int // invariant: always 0
	RulesCreated      int // invariant: always 0
	NotificationsSent int // invariant: always 0
}

// --- SidebarManager GV-05 helpers (extending PinApp / PinnedApps / RestorePinnedApps) ---

func pinnedAppDedupeKey(e PinnedAppEntry) string {
	ws := strings.TrimSpace(e.WorkspaceID)
	if pid := strings.TrimSpace(e.PinID); pid != "" {
		return "pin|" + ws + "|" + pid
	}
	if defID := strings.TrimSpace(e.DefinitionID); defID != "" {
		return "def|" + ws + "|" + defID
	}
	return "app|" + ws + "|" + strings.TrimSpace(e.AppID)
}

func sanitizeRestoredPinnedAppEntry(raw PinnedAppEntry) PinnedAppEntry {
	e := raw.Clone()
	e.AppID = strings.TrimSpace(e.AppID)
	e.Title = strings.TrimSpace(e.Title)
	e.PinID = strings.TrimSpace(e.PinID)
	e.WorkspaceID = strings.TrimSpace(e.WorkspaceID)
	e.DefinitionID = strings.TrimSpace(e.DefinitionID)
	e.SnapshotID = strings.TrimSpace(e.SnapshotID)
	e.Dormant = true

	if e.AppID == "" && e.DefinitionID != "" {
		e.AppID = DeepViewSideAppID(e.DefinitionID)
	}
	if e.DefinitionID != "" {
		if e.Origin == "" {
			e.Origin = DeepViewSideAppOrigin
		}
		e.Trust = AppTrustSystem
		if e.Capability == "" {
			e.Capability = model.PinnedViewSnapshotOnly
		}
		if e.Availability == "" {
			e.Availability = model.PinnedViewAvailable
		}
		if e.StatusLabel == "" {
			if e.Availability == model.PinnedViewAvailable {
				e.StatusLabel = model.PinnedViewDormancyLabel
			} else {
				e.StatusLabel = "不可用"
			}
		}
		if e.QueryRef != nil {
			q := e.QueryRef.Clone()
			q.GrantsAuthority = false
			e.QueryRef = &q
		}
		for i := range e.RuleRefs {
			e.RuleRefs[i].GrantsAuthority = false
		}
		if e.Preferences != nil {
			if cleanPrefs, err := model.SanitizePinnedViewPreferences(*e.Preferences); err == nil {
				e.Preferences = &cleanPrefs
			} else {
				e.Preferences = nil
			}
		}
	}
	return e
}

// DeepViewPinnedSideAppID returns the dedicated side-panel AppID for a pinned
// GeneratedView entry, isolating reopened pinned views from live expanded inline
// card panels sharing the same DefinitionID and SnapshotID (D167, GV-05).
func DeepViewPinnedSideAppID(pinID string) string {
	id := strings.TrimSpace(pinID)
	if id == "" {
		id = "gvpin"
	}
	return DeepViewSideAppPrefix + "pin:" + id
}

// PinnedAppEntryFromVisibility converts a Core PinnedViewVisibilityReport into a
// dormant SidebarManager PinnedAppEntry carrying zero execution authority.
func PinnedAppEntryFromVisibility(rep model.PinnedViewVisibilityReport) PinnedAppEntry {
	e := rep.Entry
	var srcCopy *model.GeneratedViewSourceKey
	if e.SourceKey.Validate() == nil {
		sk := e.SourceKey
		srcCopy = &sk
	}
	var qCopy *model.PinnedViewQueryRef
	if e.QueryRef != nil {
		q := e.QueryRef.Clone()
		qCopy = &q
	}
	prefs := e.Preferences.Clone()
	appID := DeepViewSideAppID(e.DefinitionID)
	if strings.TrimSpace(e.PinID) != "" {
		appID = DeepViewPinnedSideAppID(e.PinID)
	} else if strings.TrimSpace(e.DefinitionID) == "" {
		appID = DeepViewSideAppPrefix + "broken:" + strings.TrimSpace(e.PinID)
	}
	title := strings.TrimSpace(e.Label)
	if title == "" {
		title = e.PinID
	}
	return sanitizeRestoredPinnedAppEntry(PinnedAppEntry{
		AppID:             appID,
		Title:             title,
		Trust:             AppTrustSystem,
		Origin:            DeepViewSideAppOrigin,
		PinnedAt:          e.PinnedAt,
		PinID:             e.PinID,
		WorkspaceID:       e.WorkspaceID,
		DefinitionID:      e.DefinitionID,
		PresentationRev:   e.PresentationRev,
		SnapshotID:        e.SnapshotID,
		SourceKey:         srcCopy,
		Order:             e.Order,
		Version:           e.Version,
		Capability:        e.Capability,
		DataTrust:         e.TrustLevel,
		ObservedAt:        e.ObservedAt,
		QueryRef:          qCopy,
		RuleRefs:          slices.Clone(e.RuleRefs),
		Preferences:       &prefs,
		Availability:      rep.Availability,
		UnavailableReason: rep.Reason,
		StatusLabel:       rep.StatusLabel,
		Dormant:           true,
	})
}

// PinnedAppEntryFromModel converts a durable PinnedGeneratedViewEntry into a
// dormant SidebarManager shortcut entry.
func PinnedAppEntryFromModel(entry model.PinnedGeneratedViewEntry) PinnedAppEntry {
	return PinnedAppEntryFromVisibility(model.PinnedViewVisibilityReport{
		Entry:           entry,
		Availability:    model.PinnedViewAvailable,
		Readable:        true,
		Removable:       true,
		StatusLabel:     model.PinnedViewDormancyLabel,
		CapabilityLabel: entry.Capability.CapabilityLabel(),
	})
}

// PinGeneratedViewEntry inserts or updates one durable GV-05 shortcut in
// SidebarManager without mounting any WebView or waking any Agent (D169).
func (m *SidebarManager) PinGeneratedViewEntry(entry PinnedAppEntry) PinnedAppEntry {
	clean := sanitizeRestoredPinnedAppEntry(entry)
	m.mu.Lock()
	defer m.mu.Unlock()
	key := pinnedAppDedupeKey(clean)
	for i, existing := range m.pinned {
		if pinnedAppDedupeKey(existing) == key ||
			(clean.PinID != "" && existing.PinID == clean.PinID && existing.WorkspaceID == clean.WorkspaceID) ||
			(clean.DefinitionID != "" && existing.DefinitionID == clean.DefinitionID && existing.WorkspaceID == clean.WorkspaceID) {
			clean.Order = i
			m.pinned[i] = clean
			return clean.Clone()
		}
	}
	clean.Order = len(m.pinned)
	m.pinned = append(m.pinned, clean)
	return clean.Clone()
}

// UnpinGeneratedViewByPinID removes one pinned shortcut by (workspaceID, pinID).
func (m *SidebarManager) UnpinGeneratedViewByPinID(workspaceID, pinID string) bool {
	ws := strings.TrimSpace(workspaceID)
	pid := strings.TrimSpace(pinID)
	if pid == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, p := range m.pinned {
		if p.PinID == pid && (ws == "" || p.WorkspaceID == ws) {
			m.pinned = append(m.pinned[:i], m.pinned[i+1:]...)
			for idx := range m.pinned {
				m.pinned[idx].Order = idx
			}
			return true
		}
	}
	return false
}

// PinnedAppsForWorkspace returns a deep copy of pinned shortcuts visible in
// workspaceID (including workspace-agnostic built-in system apps plus GV-05 pins
// belonging strictly to workspaceID).
func (m *SidebarManager) PinnedAppsForWorkspace(workspaceID string) []PinnedAppEntry {
	ws := strings.TrimSpace(workspaceID)
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]PinnedAppEntry, 0, len(m.pinned))
	for _, p := range m.pinned {
		if p.WorkspaceID == "" || p.WorkspaceID == ws {
			out = append(out, p.Clone())
		}
	}
	return out
}

// RestorePinnedAppsForWorkspace replaces all GV-05 pinned entries in
// SidebarManager with the restored dormant pins for workspaceID while retaining
// non-workspace built-in system/sample app pins. Never mounts any WebView.
func (m *SidebarManager) RestorePinnedAppsForWorkspace(workspaceID string, gvEntries []PinnedAppEntry) {
	ws := strings.TrimSpace(workspaceID)
	m.mu.Lock()
	defer m.mu.Unlock()

	kept := make([]PinnedAppEntry, 0, len(m.pinned)+len(gvEntries))
	seen := make(map[string]bool)
	for _, p := range m.pinned {
		// Keep non-GeneratedView shortcuts (system/external apps).
		if p.PinID == "" && p.DefinitionID == "" && !IsDeepViewSideAppID(p.AppID) {
			k := pinnedAppDedupeKey(p)
			if !seen[k] {
				seen[k] = true
				kept = append(kept, p.Clone())
			}
		}
	}
	for _, raw := range gvEntries {
		e := sanitizeRestoredPinnedAppEntry(raw)
		if e.WorkspaceID == "" {
			e.WorkspaceID = ws
		}
		if e.WorkspaceID != ws {
			continue
		}
		k := pinnedAppDedupeKey(e)
		if seen[k] {
			continue
		}
		seen[k] = true
		kept = append(kept, e)
	}
	for i := range kept {
		kept[i].Order = i
	}
	m.pinned = kept
	m.activeSelection = nil
	m.pendingDraftQuote = nil
}

// --- DeepViewPinHost: UI <-> Core GV-05 Coordinator ---

// DeepViewPinHost wires GV-05 pin/unpin/list/rename/reorder/reopen lifecycle
// through official managed Core actions (ActionBridge) and SidebarManager,
// guaranteeing offline/model-free reopen with zero queries or background work.
type DeepViewPinHost struct {
	mu                sync.Mutex
	state             *State
	sidebar           *SidebarManager
	sideHost          *DeepViewSideAppHost
	bridge            CoreBridge
	caller            model.CallerIdentity
	lastViewerSegByWS map[string]string
	metrics           DeepViewPinMetrics
}

// NewDeepViewPinHost creates a GV-05 pin coordinator bound to UI State,
// SidebarManager, DeepViewSideAppHost, and CoreBridge.
func NewDeepViewPinHost(st *State, sidebar *SidebarManager, sideHost *DeepViewSideAppHost, bridge CoreBridge) *DeepViewPinHost {
	return &DeepViewPinHost{
		state:             st,
		sidebar:           sidebar,
		sideHost:          sideHost,
		bridge:            bridge,
		lastViewerSegByWS: make(map[string]string),
		caller: model.CallerIdentity{
			Kind: model.CallerOwnerClient,
			ID:   "ui",
		},
	}
}

// SetCaller overrides the CallerIdentity used for Core action invocations
// (e.g., to test workspace-restricted or revoked callers).
func (h *DeepViewPinHost) SetCaller(caller model.CallerIdentity) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.caller = caller
	h.mu.Unlock()
}

// Metrics returns a copy of GV-05 UI lifecycle counters.
func (h *DeepViewPinHost) Metrics() DeepViewPinMetrics {
	if h == nil {
		return DeepViewPinMetrics{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.metrics
}

func (h *DeepViewPinHost) invokePinAction(ctx context.Context, action model.ActionName, workspaceID, targetID string, params any, expectedVer *int64) (model.ActionInvokeResponse, error) {
	if h == nil {
		return model.ActionInvokeResponse{}, ErrPinnedViewBridgeUnavailable
	}
	h.mu.Lock()
	bridge := h.bridge
	caller := h.caller
	h.mu.Unlock()
	ab, ok := bridge.(ActionBridge)
	if !ok || ab == nil {
		return model.ActionInvokeResponse{}, ErrPinnedViewBridgeUnavailable
	}
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return model.ActionInvokeResponse{}, err
		}
		rawParams = b
	}
	return ab.InvokeAction(ctx, caller, model.ActionInvokeRequest{
		Action:          action,
		Workspace:       strings.TrimSpace(workspaceID),
		TargetID:        strings.TrimSpace(targetID),
		ExpectedVersion: expectedVer,
		Params:          rawParams,
	})
}

// PinDefinition pins a confirmed GeneratedView through Core's managed view.pin
// action and registers a dormant shortcut in SidebarManager (zero queries,
// zero WebViews mounted, zero reflex rules created).
func (h *DeepViewPinHost) PinDefinition(ctx context.Context, req model.ViewPinRequest) (PinnedAppEntry, error) {
	resp, err := h.invokePinAction(ctx, model.ActionViewPin, req.WorkspaceID, req.DefinitionID, req, req.ExpectedVersion)
	if err != nil {
		return PinnedAppEntry{}, err
	}
	var entry model.PinnedGeneratedViewEntry
	if err := decodePinActionData(resp.Data, &entry); err != nil {
		return PinnedAppEntry{}, err
	}
	pinEntry := PinnedAppEntryFromModel(entry)
	if h.sidebar != nil {
		pinEntry = h.sidebar.PinGeneratedViewEntry(pinEntry)
	}
	h.mu.Lock()
	h.metrics.PinCalls++
	h.mu.Unlock()
	return pinEntry, nil
}

// PinCard pins a finalized card from UI State by reading its host-assigned
// DefinitionID, PresentationRev, SnapshotID, and allowlisted local sort/filter
// preferences, then calling Core's view.pin action. Never persists drafts,
// selections, channel tokens, or sensitive inputs.
func (h *DeepViewPinHost) PinCard(ctx context.Context, workspaceID, cardKey, customLabel string, ruleRefs []model.PinnedViewRuleNavRef) (PinnedAppEntry, error) {
	if h == nil || h.state == nil {
		return PinnedAppEntry{}, ErrDeepViewNotFound
	}
	h.state.mu.Lock()
	if h.state.deepView == nil {
		h.state.mu.Unlock()
		return PinnedAppEntry{}, ErrDeepViewNotFound
	}
	card := h.state.deepView.cards[cardKey]
	if card == nil || card.actionsDisabled(false) {
		h.state.mu.Unlock()
		return PinnedAppEntry{}, ErrDeepViewNotExpandable
	}
	ws := strings.TrimSpace(workspaceID)
	if ws == "" {
		ws = card.workspaceID
	}
	defID := card.effectiveGeneratedViewID()
	snapID := card.effectiveSnapshotID()
	presRev := card.effectivePresentationRev()
	prefs := extractAllowlistedCardPreferencesLocked(card)
	label := strings.TrimSpace(customLabel)
	if label == "" && card.doc != nil {
		label = strings.TrimSpace(card.doc.Title)
	}
	h.state.mu.Unlock()

	return h.PinDefinition(ctx, model.ViewPinRequest{
		WorkspaceID:     ws,
		DefinitionID:    defID,
		PresentationRev: presRev,
		SnapshotID:      snapID,
		Label:           label,
		Preferences:     prefs,
		RuleRefs:        ruleRefs,
	})
}

// RestoreWorkspacePins runs a strictly local startup visibility check via
// Core's view.pin.list action and hydrates SidebarManager's dormant pin bar
// without mounting any WebView or executing any query/model/reflex (GV-05-1).
func (h *DeepViewPinHost) RestoreWorkspacePins(ctx context.Context, workspaceID, viewerSegmentID string) ([]model.PinnedViewVisibilityReport, error) {
	ws := strings.TrimSpace(workspaceID)
	vSeg := strings.TrimSpace(viewerSegmentID)
	resp, err := h.invokePinAction(ctx, model.ActionViewPinList, ws, "", model.ViewPinListRequest{
		WorkspaceID:     ws,
		ViewerSegmentID: vSeg,
	}, nil)
	if err != nil {
		return nil, err
	}
	var reports []model.PinnedViewVisibilityReport
	if err := decodePinActionData(resp.Data, &reports); err != nil {
		return nil, err
	}
	entries := make([]PinnedAppEntry, 0, len(reports))
	for _, rep := range reports {
		entries = append(entries, PinnedAppEntryFromVisibility(rep))
	}
	if h.sidebar != nil {
		h.sidebar.RestorePinnedAppsForWorkspace(ws, entries)
	}
	h.mu.Lock()
	if h.lastViewerSegByWS == nil {
		h.lastViewerSegByWS = make(map[string]string)
	}
	h.lastViewerSegByWS[ws] = vSeg
	h.metrics.RestoreCalls++
	h.mu.Unlock()
	return reports, nil
}

// SwitchWorkspace revokes open DeepUI views from previousWorkspaceID, closes
// any open DeepUI side panels, and restores strictly dormant pins for
// nextWorkspaceID with zero queries or wakes.
func (h *DeepViewPinHost) SwitchWorkspace(ctx context.Context, prevWorkspaceID, nextWorkspaceID, viewerSegmentID string) ([]model.PinnedViewVisibilityReport, error) {
	if h.sideHost != nil && strings.TrimSpace(prevWorkspaceID) != "" {
		h.sideHost.RevokeWorkspace(prevWorkspaceID)
	}
	if h.sidebar != nil {
		snap := h.sidebar.Snapshot()
		for _, tab := range snap.OpenTabs {
			if IsDeepViewSideAppID(tab.AppID) {
				h.sidebar.CloseApp(tab.AppID)
			}
		}
	}
	return h.RestoreWorkspacePins(ctx, nextWorkspaceID, viewerSegmentID)
}

// RenamePinnedView renames a pinned entry through Core's view.pin.rename action
// with optimistic CAS version verification and syncs SidebarManager while
// preserving each entry's live local availability status.
func (h *DeepViewPinHost) RenamePinnedView(ctx context.Context, workspaceID, pinID, newLabel string, expectedVersion int64) (PinnedAppEntry, error) {
	ws := strings.TrimSpace(workspaceID)
	pid := strings.TrimSpace(pinID)
	resp, err := h.invokePinAction(ctx, model.ActionViewPinRename, ws, pid, model.ViewPinRenameRequest{
		WorkspaceID:     ws,
		PinID:           pid,
		Label:           newLabel,
		ExpectedVersion: expectedVersion,
	}, &expectedVersion)
	if err != nil {
		return PinnedAppEntry{}, err
	}
	var updated model.PinnedGeneratedViewEntry
	if err := decodePinActionData(resp.Data, &updated); err != nil {
		return PinnedAppEntry{}, err
	}
	pinEntry := PinnedAppEntryFromModel(updated)
	// Re-verify local availability (zero queries/wakes) so renaming an unavailable
	// entry never resets its status to available.
	h.mu.Lock()
	viewerSeg := h.lastViewerSegByWS[ws]
	h.mu.Unlock()
	if listResp, listErr := h.invokePinAction(ctx, model.ActionViewPinList, ws, "", model.ViewPinListRequest{
		WorkspaceID:     ws,
		ViewerSegmentID: viewerSeg,
	}, nil); listErr == nil {
		var reports []model.PinnedViewVisibilityReport
		if decodePinActionData(listResp.Data, &reports) == nil {
			entries := make([]PinnedAppEntry, 0, len(reports))
			for _, rep := range reports {
				pe := PinnedAppEntryFromVisibility(rep)
				entries = append(entries, pe)
				if pe.PinID == updated.PinID {
					pinEntry = pe
				}
			}
			if h.sidebar != nil {
				h.sidebar.RestorePinnedAppsForWorkspace(ws, entries)
			}
			h.mu.Lock()
			h.metrics.RenameCalls++
			h.mu.Unlock()
			return pinEntry, nil
		}
	}
	if h.sidebar != nil {
		pinEntry = h.sidebar.PinGeneratedViewEntry(pinEntry)
	}
	h.mu.Lock()
	h.metrics.RenameCalls++
	h.mu.Unlock()
	return pinEntry, nil
}

// ReorderPinnedViews persists a new pin order for workspaceID through Core's
// view.pin.reorder action and refreshes local visibility in SidebarManager so
// unavailable entries keep their true status and corrupted entries remain
// visible and removable (zero queries, zero wakes).
func (h *DeepViewPinHost) ReorderPinnedViews(ctx context.Context, workspaceID string, orderedPinIDs []string, expectedVersions map[string]int64) ([]PinnedAppEntry, error) {
	ws := strings.TrimSpace(workspaceID)
	resp, err := h.invokePinAction(ctx, model.ActionViewPinReorder, ws, "", model.ViewPinReorderRequest{
		WorkspaceID:      ws,
		OrderedPinIDs:    orderedPinIDs,
		ExpectedVersions: expectedVersions,
	}, nil)
	if err != nil {
		return nil, err
	}
	var ordered []model.PinnedGeneratedViewEntry
	if err := decodePinActionData(resp.Data, &ordered); err != nil {
		return nil, err
	}

	h.mu.Lock()
	viewerSeg := h.lastViewerSegByWS[ws]
	h.mu.Unlock()

	// Re-check local visibility (zero queries/wakes) so revoked/missing/out-of-scope
	// availability is preserved and corrupted entries omitted from storage order
	// stay visible and removable in SidebarManager.
	var entries []PinnedAppEntry
	if listResp, listErr := h.invokePinAction(ctx, model.ActionViewPinList, ws, "", model.ViewPinListRequest{
		WorkspaceID:     ws,
		ViewerSegmentID: viewerSeg,
	}, nil); listErr == nil {
		var reports []model.PinnedViewVisibilityReport
		if decodePinActionData(listResp.Data, &reports) == nil {
			entries = make([]PinnedAppEntry, 0, len(reports))
			for _, rep := range reports {
				entries = append(entries, PinnedAppEntryFromVisibility(rep))
			}
		}
	}
	if entries == nil {
		// Fallback: merge ordered entries with any existing sidebar availability & corrupted items.
		existingByPin := make(map[string]PinnedAppEntry)
		var preservedCorrupted []PinnedAppEntry
		if h.sidebar != nil {
			for _, cur := range h.sidebar.PinnedAppsForWorkspace(ws) {
				if cur.PinID != "" {
					existingByPin[cur.PinID] = cur
					if cur.Availability == model.PinnedViewCorrupted {
						preservedCorrupted = append(preservedCorrupted, cur)
					}
				}
			}
		}
		entries = make([]PinnedAppEntry, 0, len(ordered)+len(preservedCorrupted))
		seen := make(map[string]bool, len(ordered))
		for _, e := range ordered {
			pe := PinnedAppEntryFromModel(e)
			if prev, ok := existingByPin[pe.PinID]; ok && prev.Availability != "" {
				pe.Availability = prev.Availability
				pe.UnavailableReason = prev.UnavailableReason
				if prev.StatusLabel != "" {
					pe.StatusLabel = prev.StatusLabel
				}
			}
			seen[pe.PinID] = true
			entries = append(entries, pe)
		}
		for _, bad := range preservedCorrupted {
			if !seen[bad.PinID] {
				entries = append(entries, bad)
			}
		}
	}

	if h.sidebar != nil {
		h.sidebar.RestorePinnedAppsForWorkspace(ws, entries)
	}
	h.mu.Lock()
	h.metrics.ReorderCalls++
	h.mu.Unlock()
	return entries, nil
}

// UnpinView removes a pinned shortcut entry through Core's view.unpin action
// (works for both healthy and broken/revoked entries) without deleting history
// or independently managed reflex rules.
func (h *DeepViewPinHost) UnpinView(ctx context.Context, workspaceID, pinID string, expectedVersion *int64) (model.UnpinGeneratedViewResult, error) {
	ws := strings.TrimSpace(workspaceID)
	pid := strings.TrimSpace(pinID)
	resp, err := h.invokePinAction(ctx, model.ActionViewUnpin, ws, pid, model.ViewUnpinRequest{
		WorkspaceID:     ws,
		PinID:           pid,
		ExpectedVersion: expectedVersion,
	}, expectedVersion)
	if err != nil {
		return model.UnpinGeneratedViewResult{}, err
	}
	var res model.UnpinGeneratedViewResult
	if err := decodePinActionData(resp.Data, &res); err != nil {
		return model.UnpinGeneratedViewResult{}, err
	}
	if h.sidebar != nil {
		h.sidebar.UnpinGeneratedViewByPinID(ws, pid)
	}
	h.mu.Lock()
	h.metrics.UnpinCalls++
	h.mu.Unlock()
	return res, nil
}

// ReopenPinnedView reopens a saved pinned entry strictly from local immutable
// storage through Core's view.pin.reopen action and mounts an interactive,
// offline/model-free side view in SidebarManager with a brand-new ViewID and
// Generation (GV-05-1, D167, D169).
//
// Invariants:
//   - ZERO query/tool/reflex execution and ZERO model turns.
//   - Displays explicit dormant/read-only status ("已固定 · 休眠"), capability
//     ("仅快照" or "可刷新"), and snapshot freshness timestamp.
//   - Fails closed on cross-workspace, revoked, missing, corrupted, or
//     restricted-fork targets.
func (h *DeepViewPinHost) ReopenPinnedView(
	ctx context.Context,
	workspaceID string,
	pinID string,
	viewerSegmentID string,
	dark bool,
) (*SideAppSnapshot, model.ReopenedPinnedViewResult, error) {
	ws := strings.TrimSpace(workspaceID)
	pid := strings.TrimSpace(pinID)
	resp, err := h.invokePinAction(ctx, model.ActionViewPinReopen, ws, pid, model.ViewPinReopenRequest{
		WorkspaceID:     ws,
		PinID:           pid,
		ViewerSegmentID: strings.TrimSpace(viewerSegmentID),
	}, nil)
	if err != nil {
		return nil, model.ReopenedPinnedViewResult{}, err
	}
	var reopened model.ReopenedPinnedViewResult
	if err := decodePinActionData(resp.Data, &reopened); err != nil {
		return nil, model.ReopenedPinnedViewResult{}, err
	}

	if h.state == nil || h.sidebar == nil {
		h.mu.Lock()
		h.metrics.ReopenCalls++
		h.mu.Unlock()
		return nil, reopened, nil
	}

	cardKey := fmt.Sprintf("pinned:%s:%s", reopened.Entry.WorkspaceID, reopened.Entry.PinID)
	appID := DeepViewPinnedSideAppID(reopened.Entry.PinID)

	// Rehydrate a clean local card state under State.mu, then release State.mu
	// before touching SidebarManager (strict lock-order invariant!).
	h.state.mu.Lock()
	if h.state.deepView == nil {
		h.state.deepView = newDeepViewStore()
	}
	card := hydrateCardStateFromReopenedPinLocked(h.state.deepView, cardKey, reopened)
	fontSize := model.ClampFontSize(h.state.config.FontSize)
	fontFamily := chatFontLabel(h.state.config.FontFamily)
	proj := ComputeDeepViewProjection(card, dark, fontSize, fontFamily)
	grantedObjects := collectCardGrantedObjects(card, reopened.Entry.DefinitionID)
	viewProj := h.state.sanitizedViewProjectionLocked()
	h.state.mu.Unlock()

	subtitle := FormatPinnedViewSubtitle(reopened)
	fallbackSummary := FormatPinnedViewFallbackSummary(reopened, proj)
	desc := SideAppDescriptor{
		AppID:           appID,
		Title:           reopened.Entry.Label,
		Subtitle:        subtitle,
		Trust:           AppTrustSystem,
		Origin:          DeepViewSideAppOrigin,
		ReadOnly:        true,
		DetailSummary:   fallbackSummary,
		GeneratedViewID: reopened.Entry.DefinitionID,
		SnapshotID:      reopened.Entry.SnapshotID,
		PresentationRev: reopened.Entry.PresentationRev,
		DeepViewCardKey: cardKey,
		DataTrust:       reopened.Resolved.Snapshot.TrustLevel,
		ObservedAt:      reopened.ObservedAt,
		AllowedActions: map[ViewAction]bool{
			ViewActionReadSnapshot: true,
			ViewActionSelectObject: true,
			ViewActionAttachDraft:  true,
		},
		GrantedObjects: grantedObjects,
	}

	// Close any already-open panel for this pinned AppID so reopening ALWAYS
	// allocates a fresh ViewID/Generation, drops prior selection/local edits,
	// and renders the exact saved presentation + snapshot + preferences (D167).
	h.sidebar.CloseApp(appID)

	if h.sideHost != nil {
		h.sideHost.mu.Lock()
		h.sideHost.appToCardKey[appID] = cardKey
		h.sideHost.mu.Unlock()
	}

	snap, err := h.sidebar.OpenDeepViewApp(desc, viewProj, dark)
	if err != nil {
		return nil, reopened, err
	}

	if h.sideHost != nil && snap != nil && snap.Status != ViewStatusDegraded && snap.ViewID != "" {
		if b, ok := h.sidebar.BindingForViewID(snap.ViewID); ok && !b.Revoked {
			now := h.sideHost.now()
			h.sideHost.mu.Lock()
			ttl := h.sideHost.ttl
			if ttl <= 0 {
				ttl = DefaultDeepViewChannelTTL
			}
			h.sideHost.sessionsByID[b.ViewID] = &deepViewSideSession{
				appID:              appID,
				cardKey:            cardKey,
				workspaceID:        reopened.Entry.WorkspaceID,
				generatedViewID:    reopened.Entry.DefinitionID,
				snapshotID:         reopened.Entry.SnapshotID,
				presentationRev:    reopened.Entry.PresentationRev,
				viewID:             b.ViewID,
				generation:         b.NavEpoch,
				origin:             b.Origin,
				channelToken:       b.ChannelToken,
				issuedAt:           now,
				expiresAt:          now.Add(ttl),
				lastSyncedStateVer: proj.LocalStateVersion,
				lastSyncedPresRev:  reopened.Entry.PresentationRev,
				lastSyncedDark:     dark,
				lastSyncedFontSize: fontSize,
			}
			h.sideHost.mu.Unlock()
		}
	}

	h.mu.Lock()
	h.metrics.ReopenCalls++
	h.mu.Unlock()
	return snap, reopened, nil
}
