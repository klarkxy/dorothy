package ui

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
)

func catalogSearchShortcutLabel() string {
	return catalogSearchShortcutLabelForOS(runtime.GOOS)
}

func catalogSearchShortcutLabelForOS(goos string) string {
	if goos == "darwin" {
		return "⌘K"
	}
	return "Ctrl+K"
}

// WorkbenchCatalogScope switches the 236px App Directory between workspace-local
// entries and the full registered catalog (README.md §2.2).
type WorkbenchCatalogScope string

const (
	CatalogScopeWorkspace WorkbenchCatalogScope = "workspace"
	CatalogScopeAll       WorkbenchCatalogScope = "all"
)

const (
	catalogGroupOpen     = "open"
	catalogGroupPinned   = "pinned"
	catalogGroupSystem   = "system"
	catalogGroupMCP      = "mcp"
	catalogGroupExternal = "external"

	catalogGroupPreviewLimit = 3
)

// WorkbenchCatalogEntry is a single lock-free item displayed inside the
// 236px collapsible categorized App Directory.
type WorkbenchCatalogEntry struct {
	AppID         string
	Title         string
	Subtitle      string
	Origin        string
	ServerLabel   string
	WorkspaceID   string
	Trust         AppTrustLevel
	TrustDomain   WorkbenchTrustDomain
	IsOpen        bool
	IsActive      bool
	IsPinned      bool
	HasLocalDraft bool
	ReadOnly      bool
	ViewID        string
	Status        ViewStatus
}

// WorkbenchCatalogSnapshot captures the filtered, categorized view of all
// desktop workbench Apps without inventing a parallel state machine.
type WorkbenchCatalogSnapshot struct {
	Scope              WorkbenchCatalogScope
	Query              string
	Collapsed          bool
	WorkspaceCount     int
	AllCount           int
	OpenItems          []WorkbenchCatalogEntry
	PinnedDormantItems []WorkbenchCatalogEntry
	SystemItems        []WorkbenchCatalogEntry
	MCPItems           []WorkbenchCatalogEntry
	ExternalItems      []WorkbenchCatalogEntry
	ReclaimableCount   int
}

// ReclaimInactiveResult records which inactive open views were closed and which
// views were preserved (active view + any view holding LocalDraft).
type ReclaimInactiveResult struct {
	ClosedAppIDs         []string
	PreservedActiveAppID string
	PreservedDraftAppIDs []string
}

// PendingCloseConfirm stores the view-scoped confirmation state when closing a
// panel that carries an unsaved local draft (LocalDraft != "").
type PendingCloseConfirm struct {
	AppID        string
	Title        string
	ViewID       string
	DraftPreview string
}

// CatalogCollapsed reports whether the 236px App Directory shelf is collapsed
// into 2-pane focus mode.
func (m *SidebarManager) CatalogCollapsed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.catalogCollapsed
}

// SetCatalogCollapsed switches between expanded 3-pane mode (false) and
// collapsed 2-pane focus mode (true).
func (m *SidebarManager) SetCatalogCollapsed(collapsed bool) {
	m.mu.Lock()
	m.catalogCollapsed = collapsed
	m.mu.Unlock()
	m.notifyInvalidate()
}

// CatalogScope returns the active catalog scope filter (workspace vs all).
func (m *SidebarManager) CatalogScope() WorkbenchCatalogScope {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.catalogScope == "" {
		return CatalogScopeAll
	}
	return m.catalogScope
}

// SetCatalogScope sets the active catalog scope filter.
func (m *SidebarManager) SetCatalogScope(scope WorkbenchCatalogScope) {
	if scope != CatalogScopeWorkspace && scope != CatalogScopeAll {
		scope = CatalogScopeAll
	}
	m.mu.Lock()
	m.catalogScope = scope
	m.mu.Unlock()
	m.notifyInvalidate()
}

// CatalogSearchQuery returns the current directory search query.
func (m *SidebarManager) CatalogSearchQuery() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.catalogQuery
}

// SetCatalogSearchQuery updates the directory search filter text.
func (m *SidebarManager) SetCatalogSearchQuery(query string) {
	m.mu.Lock()
	m.catalogQuery = query
	m.mu.Unlock()
}

// TriggerCatalogSearchFocus expands the directory shelf if collapsed and
// schedules focus on the 34px directory search input (⌘K / Ctrl+K).
func (m *SidebarManager) TriggerCatalogSearchFocus() {
	m.mu.Lock()
	m.catalogCollapsed = false
	m.catalogFocusSearch = true
	m.mu.Unlock()
	m.notifyInvalidate()
}

func (m *SidebarManager) consumeCatalogSearchFocus() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.catalogFocusSearch {
		return false
	}
	m.catalogFocusSearch = false
	return true
}

// SetCatalogGroupExpanded updates the collapsed/expanded disclosure state of
// one directory category group.
func (m *SidebarManager) SetCatalogGroupExpanded(group string, expanded bool) {
	m.mu.Lock()
	if m.catalogGroupsExpanded == nil {
		m.catalogGroupsExpanded = make(map[string]bool)
	}
	m.catalogGroupsExpanded[group] = expanded
	m.mu.Unlock()
}

// IsCatalogGroupExpanded reports whether a catalog category group is expanded.
func (m *SidebarManager) IsCatalogGroupExpanded(group string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.catalogGroupsExpanded != nil {
		if open, ok := m.catalogGroupsExpanded[group]; ok {
			return open
		}
	}
	return true
}

func (m *SidebarManager) isCatalogGroupShowAll(group string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.catalogShowMore != nil && m.catalogShowMore[group]
}

func (m *SidebarManager) setCatalogGroupShowAll(group string, showAll bool) {
	m.mu.Lock()
	if m.catalogShowMore == nil {
		m.catalogShowMore = make(map[string]bool)
	}
	m.catalogShowMore[group] = showAll
	m.mu.Unlock()
}

// RegisterExternalCatalogApp registers a dormant external or MCP App entry in
// the App Directory without mounting a WebView or waking the Agent.
// Fail-closed: any attempt to claim AppTrustSystem or a dorothy-app:// origin
// is rejected with ErrUntrustedSystemClaim.
func (m *SidebarManager) RegisterExternalCatalogApp(desc SideAppDescriptor) error {
	if desc.Trust == AppTrustSystem || isSystemSchemeURL(desc.Origin) || isSystemSchemeURL(desc.InitialURL) {
		m.recordAudit("", desc.AppID, 0, desc.Origin, ViewActionUpgradePrivilege, "", false, ErrUntrustedSystemClaim.Error())
		return ErrUntrustedSystemClaim
	}
	appID := strings.TrimSpace(desc.AppID)
	if appID == "" {
		return errors.New("external app_id is required")
	}
	if strings.HasPrefix(strings.ToLower(appID), "detail:") || IsDeepViewSideAppID(appID) {
		m.recordAudit("", appID, 0, desc.Origin, ViewActionUpgradePrivilege, "", false, ErrUntrustedSystemClaim.Error())
		return ErrUntrustedSystemClaim
	}
	if _, isBuiltin := m.lookupBuiltinSystemLockedSafe(appID); isBuiltin {
		m.recordAudit("", appID, 0, desc.Origin, ViewActionUpgradePrivilege, "", false, ErrUntrustedSystemClaim.Error())
		return ErrUntrustedSystemClaim
	}

	originSrc := strings.TrimSpace(desc.Origin)
	if originSrc == "" {
		originSrc = strings.TrimSpace(desc.InitialURL)
	}
	if originSrc == "" {
		return fmt.Errorf("%w: external origin is required", ErrViewOriginMismatch)
	}
	normOrigin, ok := NormalizeOrigin(originSrc)
	if !ok || strings.HasPrefix(normOrigin, "dorothy-app://") {
		return fmt.Errorf("%w: invalid external origin %q", ErrViewOriginMismatch, originSrc)
	}

	isVerifiedMCP := isMCPAppSandboxOrigin(normOrigin)

	sanitized := desc.clone()
	sanitized.AppID = appID
	sanitized.Trust = AppTrustExternal
	sanitized.Origin = normOrigin
	sanitized.IsMCPApp = isVerifiedMCP
	sanitized.Title = strings.TrimSpace(desc.Title)
	if sanitized.Title == "" {
		sanitized.Title = normOrigin
	}
	sanitized.Subtitle = strings.TrimSpace(desc.Subtitle)
	if sanitized.Subtitle == "" {
		if isVerifiedMCP {
			sanitized.Subtitle = "MCP App"
		} else {
			sanitized.Subtitle = "外部沙箱 · 只读观察"
		}
	}
	sanitized.ServerLabel = strings.TrimSpace(desc.ServerLabel)
	sanitized.WorkspaceID = strings.TrimSpace(desc.WorkspaceID)
	sanitized.AllowedActions = make(map[ViewAction]bool)
	for act, allowed := range desc.AllowedActions {
		if !allowed || IsPrivilegedForbiddenAction(act) {
			continue
		}
		if act == ViewActionAttachDraft || act == ViewActionSelectObject {
			sanitized.AllowedActions[act] = true
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, exists := m.catalog[appID]; exists && existing.Trust == AppTrustSystem {
		m.recordAuditLocked("", appID, 0, normOrigin, ViewActionUpgradePrivilege, "", false, ErrUntrustedSystemClaim.Error())
		return ErrUntrustedSystemClaim
	}
	if _, exists := m.catalog[appID]; !exists {
		m.catalogOrder = append(m.catalogOrder, appID)
	}
	m.catalog[appID] = sanitized
	return nil
}

// RequestCloseApp closes appID immediately when it holds no unsaved LocalDraft.
// When LocalDraft is non-empty, it refuses silent discard and opens a view-scoped
// confirmation prompt (README.md §2.3, DESIGN.md).
func (m *SidebarManager) RequestCloseApp(appID string) (closed bool, needsConfirm bool) {
	m.mu.Lock()
	panel, ok := m.panels[appID]
	if !ok {
		m.mu.Unlock()
		return false, false
	}
	draft := strings.TrimSpace(panel.LocalDraft)
	if draft != "" {
		m.pendingCloseConfirm = &PendingCloseConfirm{
			AppID:        panel.Descriptor.AppID,
			Title:        panel.Descriptor.Title,
			ViewID:       panel.Binding.ViewID,
			DraftPreview: truncateRunes(draft, 96),
		}
		m.mu.Unlock()
		m.notifyInvalidate()
		return false, true
	}
	if m.pendingCloseConfirm != nil && m.pendingCloseConfirm.AppID == appID {
		m.pendingCloseConfirm = nil
	}
	m.mu.Unlock()
	return m.CloseApp(appID), false
}

// ConfirmCloseKeepDraftCache caches the view's LocalDraft locally before closing
// the targeted App view without discarding user work.
func (m *SidebarManager) ConfirmCloseKeepDraftCache(appID string) bool {
	m.mu.Lock()
	if panel, ok := m.panels[appID]; ok && strings.TrimSpace(panel.LocalDraft) != "" {
		if m.cachedDrafts == nil {
			m.cachedDrafts = make(map[string]string)
		}
		m.cachedDrafts[appID] = panel.LocalDraft
	}
	if m.pendingCloseConfirm != nil && m.pendingCloseConfirm.AppID == appID {
		m.pendingCloseConfirm = nil
	}
	m.mu.Unlock()
	return m.CloseApp(appID)
}

// ConfirmCloseDiscardDraft explicitly discards any unsaved LocalDraft and cached
// draft for appID before closing the targeted App view.
func (m *SidebarManager) ConfirmCloseDiscardDraft(appID string) bool {
	m.mu.Lock()
	if panel, ok := m.panels[appID]; ok {
		panel.LocalDraft = ""
	}
	delete(m.cachedDrafts, appID)
	if m.pendingCloseConfirm != nil && m.pendingCloseConfirm.AppID == appID {
		m.pendingCloseConfirm = nil
	}
	m.mu.Unlock()
	return m.CloseApp(appID)
}

// CancelCloseConfirm dismisses any pending close confirmation ("继续编辑")
// without closing the view or touching its LocalDraft.
func (m *SidebarManager) CancelCloseConfirm() {
	m.mu.Lock()
	m.pendingCloseConfirm = nil
	m.mu.Unlock()
	m.notifyInvalidate()
}

// PendingCloseConfirm returns a copy of the active unsaved-draft close prompt,
// or nil when no confirmation is pending.
func (m *SidebarManager) PendingCloseConfirm() *PendingCloseConfirm {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pendingCloseConfirm == nil {
		return nil
	}
	cp := *m.pendingCloseConfirm
	return &cp
}

// CachedDraft returns any client-local draft preserved via
// ConfirmCloseKeepDraftCache for appID.
func (m *SidebarManager) CachedDraft(appID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cachedDrafts == nil {
		return ""
	}
	return m.cachedDrafts[appID]
}

// ReclaimInactiveApps closes all inactive open side App views that have NO
// unsaved LocalDraft, while strictly preserving:
//   - the currently active view (m.activeAppID), and
//   - every open view holding a non-empty LocalDraft.
func (m *SidebarManager) ReclaimInactiveApps() ReclaimInactiveResult {
	m.mu.Lock()
	var toClose []string
	res := ReclaimInactiveResult{
		PreservedActiveAppID: m.activeAppID,
	}
	for _, id := range m.openOrder {
		panel, ok := m.panels[id]
		if !ok || panel == nil {
			continue
		}
		if id == m.activeAppID {
			continue
		}
		if strings.TrimSpace(panel.LocalDraft) != "" {
			res.PreservedDraftAppIDs = append(res.PreservedDraftAppIDs, id)
			continue
		}
		toClose = append(toClose, id)
	}
	m.mu.Unlock()

	for _, id := range toClose {
		if m.CloseApp(id) {
			res.ClosedAppIDs = append(res.ClosedAppIDs, id)
		}
	}
	return res
}

// CollapseWorkbench closes all clean (draft-free) open side App views to return
// to 460x780 single-column mode. If any open view still holds an unsaved
// LocalDraft, it is activated and routed through RequestCloseApp so unsaved
// user work is never silently discarded.
func (m *SidebarManager) CollapseWorkbench() (collapsed bool, needsConfirm bool) {
	m.mu.Lock()
	var cleanIDs []string
	firstDraftID := ""
	for _, id := range m.openOrder {
		panel, ok := m.panels[id]
		if !ok || panel == nil {
			continue
		}
		if strings.TrimSpace(panel.LocalDraft) != "" {
			if firstDraftID == "" {
				firstDraftID = id
			}
			continue
		}
		cleanIDs = append(cleanIDs, id)
	}
	m.mu.Unlock()

	for _, id := range cleanIDs {
		m.CloseApp(id)
	}
	if firstDraftID != "" {
		m.mu.Lock()
		if p, ok := m.panels[firstDraftID]; ok && p != nil {
			m.activeAppID = firstDraftID
			m.syncActiveSelectionLocked(p)
		}
		m.mu.Unlock()
		return m.RequestCloseApp(firstDraftID)
	}
	return true, false
}

// BuildCatalogSnapshot builds the live categorized App Directory projection
// scoped by activeWorkspaceID and filtered by the current search query.
func (m *SidebarManager) BuildCatalogSnapshot(activeWorkspaceID string) WorkbenchCatalogSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()

	scope := m.catalogScope
	if scope == "" {
		scope = CatalogScopeAll
	}
	query := strings.TrimSpace(m.catalogQuery)
	lowerQuery := strings.ToLower(query)
	wsID := strings.TrimSpace(activeWorkspaceID)

	matchesWorkspace := func(desc SideAppDescriptor, isOpen, isPinned bool) bool {
		if isOpen || isPinned {
			return true
		}
		if desc.Trust == AppTrustSystem && !strings.HasPrefix(desc.AppID, "detail:") && !IsDeepViewSideAppID(desc.AppID) {
			return true
		}
		if wsID == "" || desc.WorkspaceID == "" {
			return true
		}
		return strings.EqualFold(desc.WorkspaceID, wsID)
	}

	matchesQuery := func(entry WorkbenchCatalogEntry) bool {
		if lowerQuery == "" {
			return true
		}
		hay := strings.ToLower(entry.Title + " " + entry.Subtitle + " " + entry.AppID + " " + entry.ServerLabel + " " + entry.Origin)
		return strings.Contains(hay, lowerQuery)
	}

	out := WorkbenchCatalogSnapshot{
		Scope:     scope,
		Query:     query,
		Collapsed: m.catalogCollapsed,
	}

	// Count all unique registered & open entries for workspace vs all pills.
	seenAll := make(map[string]bool)
	for _, id := range m.catalogOrder {
		desc, ok := m.catalog[id]
		if !ok {
			continue
		}
		seenAll[id] = true
		_, isOpen := m.panels[id]
		isPinned := m.isPinnedLocked(id)
		out.AllCount++
		if matchesWorkspace(desc, isOpen, isPinned) {
			out.WorkspaceCount++
		}
	}
	for _, id := range m.openOrder {
		if seenAll[id] {
			continue
		}
		if p, ok := m.panels[id]; ok && p != nil {
			seenAll[id] = true
			out.AllCount++
			out.WorkspaceCount++
		}
	}

	// Group 1: Open panels (active + open WebViews).
	for _, id := range m.openOrder {
		p, ok := m.panels[id]
		if !ok || p == nil {
			continue
		}
		domain := ResolveWorkbenchTrustDomain(p.Descriptor.Trust, p.Binding.Origin, p.Descriptor.IsMCPApp)
		hasDraft := strings.TrimSpace(p.LocalDraft) != ""
		isActive := id == m.activeAppID
		if !isActive && !hasDraft {
			out.ReclaimableCount++
		}
		entry := WorkbenchCatalogEntry{
			AppID:         p.Descriptor.AppID,
			Title:         p.Descriptor.Title,
			Subtitle:      p.Descriptor.Subtitle,
			Origin:        p.Binding.Origin,
			ServerLabel:   p.Descriptor.ServerLabel,
			WorkspaceID:   p.Descriptor.WorkspaceID,
			Trust:         p.Descriptor.Trust,
			TrustDomain:   domain,
			IsOpen:        true,
			IsActive:      isActive,
			IsPinned:      m.isPinnedLocked(id),
			HasLocalDraft: hasDraft,
			ReadOnly:      p.Descriptor.ReadOnly,
			ViewID:        p.Binding.ViewID,
			Status:        p.Status,
		}
		if matchesQuery(entry) {
			out.OpenItems = append(out.OpenItems, entry)
		}
	}

	// Group 2: Pinned Dormant (pinned shortcuts NOT currently open; zero occupancy).
	for _, pin := range m.pinned {
		if _, isOpen := m.panels[pin.AppID]; isOpen {
			continue
		}
		desc, ok := m.catalog[pin.AppID]
		if !ok {
			desc = SideAppDescriptor{
				AppID:  pin.AppID,
				Title:  pin.Title,
				Trust:  pin.Trust,
				Origin: pin.Origin,
			}
		}
		domain := ResolveWorkbenchTrustDomain(desc.Trust, desc.Origin, desc.IsMCPApp)
		entry := WorkbenchCatalogEntry{
			AppID:       desc.AppID,
			Title:       desc.Title,
			Subtitle:    desc.Subtitle,
			Origin:      desc.Origin,
			ServerLabel: desc.ServerLabel,
			WorkspaceID: desc.WorkspaceID,
			Trust:       desc.Trust,
			TrustDomain: domain,
			IsPinned:    true,
		}
		if matchesQuery(entry) {
			out.PinnedDormantItems = append(out.PinnedDormantItems, entry)
		}
	}

	// Groups 3-5: System Apps, MCP Apps, External Web & Detail Cards.
	for _, id := range m.catalogOrder {
		desc, ok := m.catalog[id]
		if !ok {
			continue
		}
		_, isOpen := m.panels[id]
		isPinned := m.isPinnedLocked(id)
		if scope == CatalogScopeWorkspace && !matchesWorkspace(desc, isOpen, isPinned) {
			continue
		}
		domain := ResolveWorkbenchTrustDomain(desc.Trust, desc.Origin, desc.IsMCPApp)
		hasDraft := false
		if p, okP := m.panels[id]; okP && p != nil {
			hasDraft = strings.TrimSpace(p.LocalDraft) != ""
		}
		entry := WorkbenchCatalogEntry{
			AppID:         desc.AppID,
			Title:         desc.Title,
			Subtitle:      desc.Subtitle,
			Origin:        desc.Origin,
			ServerLabel:   desc.ServerLabel,
			WorkspaceID:   desc.WorkspaceID,
			Trust:         desc.Trust,
			TrustDomain:   domain,
			IsOpen:        isOpen,
			IsActive:      id == m.activeAppID,
			IsPinned:      isPinned,
			HasLocalDraft: hasDraft,
			ReadOnly:      desc.ReadOnly,
		}
		if !matchesQuery(entry) {
			continue
		}
		isDetail := strings.HasPrefix(desc.AppID, "detail:") || IsDeepViewSideAppID(desc.AppID)
		switch {
		case domain == TrustDomainSystem && !isDetail:
			out.SystemItems = append(out.SystemItems, entry)
		case domain == TrustDomainMCP:
			out.MCPItems = append(out.MCPItems, entry)
		default:
			out.ExternalItems = append(out.ExternalItems, entry)
		}
	}

	return out
}
