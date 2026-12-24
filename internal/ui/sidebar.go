package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"dorothy/internal/model"
)

const (
	// Built-in P2-14 local sample App IDs (Issue #16: verify side WebView
	// container with sample pages without replacing existing Stage-1 native settings).
	SampleAppSettingsID = "sample-settings"
	SampleAppBoardID    = "sample-board"
	SampleAppExternalID = "sample-external"

	// Responsive split-pane geometry.
	sidePaneDefaultWidth = 460
	wideSplitBreakpoint  = 760
	maxAuditEntries      = 256
)

// SideAppDescriptor defines a side App entry that can be opened or pinned in
// Dorothy's shared side container (apps.md §1, §3).
type SideAppDescriptor struct {
	AppID           string
	Title           string
	Subtitle        string
	Trust           AppTrustLevel
	Origin          string
	InitialURL      string
	ReadOnly        bool
	AllowedActions  map[ViewAction]bool
	GrantedObjects  map[string]bool
	DetailSummary   string                        // populated for read-only history/deepui detail cards
	CustomHTML      string                        // optional host-sanitized HTML for standard MCP Apps views
	GeneratedViewID string                        // GV-03 host-assigned GeneratedViewID (DefinitionID)
	SnapshotID      string                        // GV-03 immutable factual SnapshotID
	PresentationRev int64                         // GV-03 current presentation revision
	DeepViewCardKey string                        // GV-03 backing cardKey in deepViewStore
	DataTrust       model.GeneratedViewTrustLevel // GV-03 factual data trust badge
	ObservedAt      time.Time                     // GV-03 factual snapshot observation time
	WorkspaceID     string                        // optional workspace affinity for catalog scope filtering
	ServerLabel     string                        // optional MCP server name shown in trust pill
	IsMCPApp        bool                          // marks verified MCP App catalog entries
}

func (d SideAppDescriptor) clone() SideAppDescriptor {
	out := d
	if len(d.AllowedActions) > 0 {
		out.AllowedActions = make(map[ViewAction]bool, len(d.AllowedActions))
		for k, v := range d.AllowedActions {
			out.AllowedActions[k] = v
		}
	}
	if len(d.GrantedObjects) > 0 {
		out.GrantedObjects = make(map[string]bool, len(d.GrantedObjects))
		for k, v := range d.GrantedObjects {
			out.GrantedObjects[k] = v
		}
	}
	return out
}

// PinnedAppEntry records a pinned navigation shortcut and its ordering.
// Pinning preserves only the shortcut metadata; it never starts a WebView,
// background worker, polling loop, or Agent wake (V2-14, apps.md §3, D169, GV-05).
type PinnedAppEntry struct {
	AppID    string
	Title    string
	Trust    AppTrustLevel
	Origin   string
	PinnedAt time.Time

	// GV-05 durable GeneratedView pin metadata (zero-valued for regular apps).
	// QueryRef and RuleRefs are strictly non-granting; no channel tokens,
	// credentials, raw HTML, selections, sensitive inputs, or drafts are stored.
	PinID             string                            `json:"pin_id,omitempty"`
	WorkspaceID       string                            `json:"workspace_id,omitempty"`
	DefinitionID      string                            `json:"definition_id,omitempty"`
	PresentationRev   int64                             `json:"presentation_rev,omitempty"`
	SnapshotID        string                            `json:"snapshot_id,omitempty"`
	SourceKey         *model.GeneratedViewSourceKey     `json:"source_key,omitempty"`
	Order             int                               `json:"order,omitempty"`
	Version           int64                             `json:"version,omitempty"`
	Capability        model.PinnedViewRefreshCapability `json:"capability,omitempty"`
	DataTrust         model.GeneratedViewTrustLevel     `json:"data_trust,omitempty"`
	ObservedAt        time.Time                         `json:"observed_at,omitempty"`
	QueryRef          *model.PinnedViewQueryRef         `json:"query_ref,omitempty"`
	RuleRefs          []model.PinnedViewRuleNavRef      `json:"rule_refs,omitempty"`
	Preferences       *model.PinnedViewPreferences      `json:"preferences,omitempty"`
	Availability      model.PinnedViewAvailability      `json:"availability,omitempty"`
	UnavailableReason string                            `json:"unavailable_reason,omitempty"`
	StatusLabel       string                            `json:"status_label,omitempty"`
	Dormant           bool                              `json:"dormant,omitempty"`
}

// Clone returns a deep copy of PinnedAppEntry with non-granting invariants enforced.
func (e PinnedAppEntry) Clone() PinnedAppEntry {
	cp := e
	if e.SourceKey != nil {
		sk := *e.SourceKey
		cp.SourceKey = &sk
	}
	if e.QueryRef != nil {
		q := e.QueryRef.Clone()
		cp.QueryRef = &q
	}
	if len(e.RuleRefs) > 0 {
		cp.RuleRefs = make([]model.PinnedViewRuleNavRef, len(e.RuleRefs))
		for i, r := range e.RuleRefs {
			r.GrantsAuthority = false
			cp.RuleRefs[i] = r
		}
	}
	if e.Preferences != nil {
		p := e.Preferences.Clone()
		cp.Preferences = &p
	}
	return cp
}

// SideAppPanel holds the live per-instance state of an open side App.
type SideAppPanel struct {
	Descriptor      SideAppDescriptor
	Binding         ViewBinding
	Status          ViewStatus
	DegradedReason  string
	LastError       string
	CurrentURL      string
	ActiveObjectID  string
	LocalDraft      string
	ScrollY         float64
	Selection       *ViewSelectionRef
	RefreshCount    int
	LastRefreshedAt time.Time
	OpenedAt        time.Time

	instance     WebViewInstance
	loadFinished bool
}

// SideAppSnapshot is an immutable UI/test projection of one open SideAppPanel.
type SideAppSnapshot struct {
	AppID           string
	Title           string
	Subtitle        string
	Trust           AppTrustLevel
	ReadOnly        bool
	ViewID          string
	NavEpoch        uint64
	Origin          string
	CurrentURL      string
	Status          ViewStatus
	DegradedReason  string
	LastError       string
	Pinned          bool
	ActiveObjectID  string
	LocalDraft      string
	ScrollY         float64
	Selection       *ViewSelectionRef
	RefreshCount    int
	LastRefreshedAt time.Time
	DetailSummary   string
	NativeView      ui.NativeWebView
	GeneratedViewID string
	SnapshotID      string
	PresentationRev int64
	DeepViewCardKey string
	DataTrust       model.GeneratedViewTrustLevel
	ObservedAt      time.Time
	WorkspaceID     string
	ServerLabel     string
	IsMCPApp        bool
}

// SidebarMetrics summarizes host-level side container counters for testing
// refresh vs wake separation and lifecycle hygiene.
type SidebarMetrics struct {
	RefreshCount  int
	WakeCount     int
	OpenCount     int
	PinnedCount   int
	MountedCount  int
	DegradedCount int
	AuditCount    int
}

// SidebarSnapshot is a lock-free snapshot of the sidebar shell used during
// rendering and test inspection.
type SidebarSnapshot struct {
	ActiveAppID         string
	NarrowShowingSide   bool
	DrawerOpen          bool
	CatalogCollapsed    bool
	CatalogCount        int
	PendingCloseConfirm *PendingCloseConfirm
	BackendName         string
	BackendAvailable    bool
	UnavailableReason   string
	Pinned              []PinnedAppEntry
	OpenTabs            []SideAppSnapshot
	ActivePanel         *SideAppSnapshot
	ActiveSelection     *ViewSelectionRef
	PendingDraftQuote   *ViewSelectionRef
	Metrics             SidebarMetrics
}

// BuiltinSampleApps returns the built-in P2-14 sample App descriptors.
// System trust is granted solely through this catalog (V2-07, V2-44).
func BuiltinSampleApps() []SideAppDescriptor {
	return []SideAppDescriptor{
		{
			AppID:    SampleAppSettingsID,
			Title:    "设置样例",
			Subtitle: "系统样例页 · 只读配置预览",
			Trust:    AppTrustSystem,
			Origin:   "dorothy-app://sample-settings",
			AllowedActions: map[ViewAction]bool{
				ViewActionReadSnapshot:       true,
				ViewActionRefresh:            true,
				ViewActionSelectObject:       true,
				ViewActionProposeConfigPatch: true,
			},
			GrantedObjects: map[string]bool{
				"settings:appearance": true,
				"settings:harness":    true,
			},
		},
		{
			AppID:    SampleAppBoardID,
			Title:    "看板样例",
			Subtitle: "系统样例页 · 任务卡片视图",
			Trust:    AppTrustSystem,
			Origin:   "dorothy-app://sample-board",
			AllowedActions: map[ViewAction]bool{
				ViewActionReadSnapshot: true,
				ViewActionRefresh:      true,
				ViewActionSelectObject: true,
				ViewActionAttachDraft:  true,
			},
			GrantedObjects: map[string]bool{
				"task:sample-101": true,
				"task:sample-102": true,
			},
		},
		{
			AppID:    SampleAppExternalID,
			Title:    "外部写作样例",
			Subtitle: "外部沙箱页 · 零系统特权",
			Trust:    AppTrustExternal,
			Origin:   "https://notes.sample.invalid",
			AllowedActions: map[ViewAction]bool{
				ViewActionAttachDraft: true,
			},
			GrantedObjects: map[string]bool{
				"doc:sample-article": true,
			},
		},
	}
}

// SidebarManager coordinates the desktop WebView container lifecycle,
// side navigation tabs/pins, view-channel security bindings, and selection refs.
// Lock invariant: SidebarManager never acquires State.mu, preventing lock-order
// inversions when platform WebView callbacks fire asynchronously.
type SidebarManager struct {
	mu                     sync.Mutex
	backend                WebViewBackend
	nextViewSeq            uint64
	catalog                map[string]SideAppDescriptor
	catalogOrder           []string
	panels                 map[string]*SideAppPanel
	openOrder              []string
	pinned                 []PinnedAppEntry
	bindings               map[string]*ViewBinding
	activeAppID            string
	narrowShowingSide      bool
	wideLayoutMode         bool
	drawerOpen             bool
	activeSelection        *ViewSelectionRef
	pendingDraftQuote      *ViewSelectionRef
	expandedWindow         bool
	preExpandWidth         int
	preExpandHeight        int
	refreshCount           int
	wakeCount              int
	auditLog               []ViewAuditEntry
	onInvalidate           func()
	systemHTMLRenderer     func(appID string, proj ViewSnapshotProjection, boot *SystemViewBootstrap, dark bool) string
	systemMessageHandler   func(ctx context.Context, rawJSON string) (string, error)
	deepViewHTMLRenderer   func(appID string, boot *SystemViewBootstrap, dark bool) string
	deepViewMessageHandler func(ctx context.Context, rawJSON string) (string, error)
	lifecycleListeners     []func(event, viewID, appID string, epoch uint64)
	nowFn                  func() time.Time
	observer               *WebViewObserver

	// Issue #90 Stage B collapsible 236px App Directory & draft-protected close state
	catalogCollapsed      bool
	catalogScope          WorkbenchCatalogScope
	catalogQuery          string
	catalogFocusSearch    bool
	catalogGroupsExpanded map[string]bool
	catalogShowMore       map[string]bool
	pendingCloseConfirm   *PendingCloseConfirm
	cachedDrafts          map[string]string
	connectPopoverOpen    bool
}

// NewSidebarManager creates a SidebarManager initialized with the built-in
// System App catalog and an explicit fallback backend until a live window
// or test adapter is attached. Sample/dev fixture apps are hidden by default
// in production; opt in via RegisterBuiltinSampleApps or DOROTHY_ENABLE_SAMPLE_APPS=1.
func NewSidebarManager(backend WebViewBackend) *SidebarManager {
	if backend == nil {
		backend = UnavailableWebViewBackend{}
	}
	m := &SidebarManager{
		backend:        backend,
		catalog:        make(map[string]SideAppDescriptor),
		panels:         make(map[string]*SideAppPanel),
		bindings:       make(map[string]*ViewBinding),
		wideLayoutMode: true,
		nowFn:          time.Now,
	}
	for _, desc := range BuiltinSystemApps() {
		m.catalog[desc.AppID] = desc.clone()
		m.catalogOrder = append(m.catalogOrder, desc.AppID)
	}
	if sampleAppsEnabledByEnv() {
		m.RegisterBuiltinSampleApps()
	}
	return m
}

func sampleAppsEnabledByEnv() bool {
	v := strings.TrimSpace(os.Getenv("DOROTHY_ENABLE_SAMPLE_APPS"))
	return v == "1" || strings.EqualFold(v, "true")
}

// RegisterBuiltinSampleApps explicitly opts in to the P2-14 sample/dev fixture
// Apps (sample-settings, sample-board, sample-external) in the catalog.
func (m *SidebarManager) RegisterBuiltinSampleApps() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, desc := range BuiltinSampleApps() {
		if _, exists := m.catalog[desc.AppID]; !exists {
			m.catalogOrder = append(m.catalogOrder, desc.AppID)
		}
		m.catalog[desc.AppID] = desc.clone()
	}
}

func (m *SidebarManager) nowLocked() time.Time {
	if m.nowFn != nil {
		return m.nowFn()
	}
	return time.Now()
}

// SetBackend replaces the WebView host adapter (e.g. binding MyGoWebViewBackend
// when the desktop window becomes ready, or injecting FakeWebViewBackend in tests).
func (m *SidebarManager) SetBackend(backend WebViewBackend) {
	if backend == nil {
		backend = UnavailableWebViewBackend{}
	}
	m.mu.Lock()
	m.backend = backend
	m.mu.Unlock()
}

// Backend returns the currently configured WebViewBackend.
func (m *SidebarManager) Backend() WebViewBackend {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.backend
}

// SetInvalidateHook registers an optional callback invoked when asynchronous
// WebView lifecycle events (load, navigation, crash) update UI state.
func (m *SidebarManager) SetInvalidateHook(fn func()) {
	m.mu.Lock()
	m.onInvalidate = fn
	m.mu.Unlock()
}

// SetSystemHTMLRenderer registers an optional renderer invoked (without holding
// SidebarManager.mu) to generate live offline HTML for built-in system Apps.
func (m *SidebarManager) SetSystemHTMLRenderer(fn func(appID string, proj ViewSnapshotProjection, boot *SystemViewBootstrap, dark bool) string) {
	m.mu.Lock()
	m.systemHTMLRenderer = fn
	m.mu.Unlock()
}

// SetSystemMessageHandler registers the host message handler for interactive
// built-in system WebView App pages (never exposed to external pages).
func (m *SidebarManager) SetSystemMessageHandler(fn func(ctx context.Context, rawJSON string) (string, error)) {
	m.mu.Lock()
	m.systemMessageHandler = fn
	m.mu.Unlock()
}

// SetDeepViewHTMLRenderer registers the controlled offline HTML renderer for
// expanded GV-03 DeepUI side Apps (isolated from SystemAppHost).
func (m *SidebarManager) SetDeepViewHTMLRenderer(fn func(appID string, boot *SystemViewBootstrap, dark bool) string) {
	m.mu.Lock()
	m.deepViewHTMLRenderer = fn
	m.mu.Unlock()
}

// SetDeepViewMessageHandler registers the strictly scoped typed-control message
// handler for expanded GV-03 DeepUI side Apps (never routed to SystemAppHost).
func (m *SidebarManager) SetDeepViewMessageHandler(fn func(ctx context.Context, rawJSON string) (string, error)) {
	m.mu.Lock()
	m.deepViewMessageHandler = fn
	m.mu.Unlock()
}

func (m *SidebarManager) makeSystemOnMessage(appID string) func(string) (string, error) {
	if IsDeepViewSideAppID(appID) {
		return func(rawJSON string) (string, error) {
			m.mu.Lock()
			fn := m.deepViewMessageHandler
			m.mu.Unlock()
			if fn == nil {
				return "", ErrDeepViewActionForbidden
			}
			return fn(context.Background(), rawJSON)
		}
	}
	if _, isSys := LookupSystemAppSpec(appID); !isSys {
		return nil
	}
	return func(rawJSON string) (string, error) {
		m.mu.Lock()
		fn := m.systemMessageHandler
		m.mu.Unlock()
		if fn == nil {
			return "", ErrViewActionForbidden
		}
		return fn(context.Background(), rawJSON)
	}
}

// VerifyNativeDeepViewPage verifies that a live mygo.Page RPC caller matches
// the exact mounted GV-03 DeepUI side WebView instance for viewID.
func (m *SidebarManager) VerifyNativeDeepViewPage(viewID string, page *mygo.Page) bool {
	if page == nil || strings.TrimSpace(viewID) == "" {
		return false
	}
	m.mu.Lock()
	panel := m.findPanelByViewIDLocked(strings.TrimSpace(viewID))
	if panel == nil || panel.Binding.Revoked || !IsDeepViewSideAppID(panel.Descriptor.AppID) {
		m.mu.Unlock()
		return false
	}
	inst := panel.instance
	m.mu.Unlock()
	if inst == nil || inst.IsDestroyed() {
		return false
	}
	if mwv, ok := inst.NativeView().(*mygo.WebView); ok && mwv != nil {
		return mwv.Page() == page
	}
	return false
}

// VerifyNativePageForView verifies that a live mygo.Page RPC caller matches
// the exact mounted built-in system WebView instance for viewID.
func (m *SidebarManager) VerifyNativePageForView(viewID string, page *mygo.Page) bool {
	if page == nil || strings.TrimSpace(viewID) == "" {
		return false
	}
	m.mu.Lock()
	panel := m.findPanelByViewIDLocked(strings.TrimSpace(viewID))
	if panel == nil || panel.Binding.Revoked || panel.Descriptor.Trust != AppTrustSystem {
		m.mu.Unlock()
		return false
	}
	if _, isSys := LookupSystemAppSpec(panel.Descriptor.AppID); !isSys {
		m.mu.Unlock()
		return false
	}
	inst := panel.instance
	m.mu.Unlock()
	if inst == nil || inst.IsDestroyed() {
		return false
	}
	if mwv, ok := inst.NativeView().(*mygo.WebView); ok && mwv != nil {
		return mwv.Page() == page
	}
	return false
}

// RefreshOpenSystemViews re-renders and pushes fresh state into every mounted
// built-in system WebView App listed in appIDs without rotating NavEpoch or
// clobbering live user edits, focus, or ScrollY (Blocking 2: live Core event sync).
// In real WebViews it first attempts an in-place DOM update via Eval so focus,
// caret, unsaved [data-doro-draft] inputs, and scroll survive intact; otherwise
// it falls back to LoadHTML with LocalDraft/ScrollY embedded in the bootstrap.
func (m *SidebarManager) RefreshOpenSystemViews(appIDs []string, proj ViewSnapshotProjection, dark bool) int {
	refreshed := 0
	for _, appID := range appIDs {
		if _, isSys := LookupSystemAppSpec(appID); !isSys {
			continue
		}
		m.mu.Lock()
		panel, open := m.panels[appID]
		if !open || panel == nil || panel.Binding.Revoked || panel.Status == ViewStatusDegraded || panel.instance == nil || panel.instance.IsDestroyed() {
			m.mu.Unlock()
			continue
		}
		desc := panel.Descriptor.clone()
		boot := &SystemViewBootstrap{
			AppID:        desc.AppID,
			ViewID:       panel.Binding.ViewID,
			NavEpoch:     panel.Binding.NavEpoch,
			Origin:       panel.Binding.Origin,
			ChannelToken: panel.Binding.ChannelToken,
			LocalDraft:   panel.LocalDraft,
			ScrollY:      panel.ScrollY,
		}
		origin := panel.Binding.Origin
		inst := panel.instance
		m.mu.Unlock()

		htmlDoc := m.renderHTMLOutsideLock(desc, proj, boot, dark)
		if htmlDoc == "" {
			continue
		}
		applied := false
		if innerBody, okBody := extractSystemAppRootHTML(htmlDoc); okBody {
			bodyJSON, errB := json.Marshal(innerBody)
			bootJSON, errBoot := json.Marshal(boot)
			if errB == nil && errBoot == nil {
				script := fmt.Sprintf("(function(){ return typeof window.__dorothySystemApplyUpdate === 'function' ? Boolean(window.__dorothySystemApplyUpdate(%s, %s)) : false; })()", string(bodyJSON), string(bootJSON))
				if res, err := inst.Eval(script); err == nil {
					if okFlag, isBool := res.(bool); isBool && okFlag {
						applied = true
					}
				}
			}
		}
		if !applied {
			if err := inst.LoadHTML(htmlDoc, origin+"/"); err == nil {
				applied = true
			}
		}
		if applied {
			m.mu.Lock()
			if cur, still := m.panels[appID]; still && cur.Binding.ViewID == boot.ViewID {
				cur.LastRefreshedAt = m.nowLocked()
			}
			m.mu.Unlock()
			refreshed++
		}
	}
	if refreshed > 0 {
		m.notifyInvalidate()
	}
	return refreshed
}

func extractSystemAppRootHTML(htmlDoc string) (string, bool) {
	const openTag = `<div id="doro-app-root">`
	const closeMarker = `</div>` + "\n" + `<script>`
	start := strings.Index(htmlDoc, openTag)
	if start < 0 {
		return "", false
	}
	bodyStart := start + len(openTag)
	end := strings.Index(htmlDoc[bodyStart:], closeMarker)
	if end < 0 {
		return "", false
	}
	return htmlDoc[bodyStart : bodyStart+end], true
}

func (m *SidebarManager) renderHTMLOutsideLock(desc SideAppDescriptor, proj ViewSnapshotProjection, boot *SystemViewBootstrap, dark bool) string {
	if desc.CustomHTML != "" {
		return desc.CustomHTML
	}
	if IsDeepViewSideAppID(desc.AppID) {
		m.mu.Lock()
		fn := m.deepViewHTMLRenderer
		m.mu.Unlock()
		if fn != nil {
			if doc := fn(desc.AppID, boot, dark); doc != "" {
				return doc
			}
		}
	}
	if _, isSys := LookupSystemAppSpec(desc.AppID); isSys {
		m.mu.Lock()
		fn := m.systemHTMLRenderer
		m.mu.Unlock()
		if fn != nil {
			if doc := fn(desc.AppID, proj, boot, dark); doc != "" {
				return doc
			}
		}
		return RenderSystemAppHTML(desc.AppID, SystemAppProjection{Base: proj, ViewBootstrap: boot}, dark)
	}
	return RenderSideAppHTML(desc, proj, dark)
}

// AddLifecycleListener registers a callback invoked (without holding m.mu) when a
// view refreshes, navigates, crashes, or closes so host bridges and view-scoped
// polling can revoke immediately (P2-17, V2-07, V2-19, V2-24).
func (m *SidebarManager) AddLifecycleListener(fn func(event, viewID, appID string, epoch uint64)) {
	if fn == nil {
		return
	}
	m.mu.Lock()
	m.lifecycleListeners = append(m.lifecycleListeners, fn)
	m.mu.Unlock()
}

func (m *SidebarManager) emitLifecycle(event, viewID, appID string, epoch uint64) {
	m.mu.Lock()
	listeners := make([]func(string, string, string, uint64), len(m.lifecycleListeners))
	copy(listeners, m.lifecycleListeners)
	m.mu.Unlock()
	for _, fn := range listeners {
		fn(event, viewID, appID, epoch)
	}
}

// BindingForViewID returns a copy of the host ViewBinding for viewID (including
// revoked bindings so callers can distinguish stale/revoked from unknown).
func (m *SidebarManager) BindingForViewID(viewID string) (ViewBinding, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.bindings[strings.TrimSpace(viewID)]
	if !ok || b == nil {
		return ViewBinding{}, false
	}
	return b.Clone(), true
}

// PanelForViewID returns a snapshot of an open panel by its ViewID.
func (m *SidebarManager) PanelForViewID(viewID string) (SideAppSnapshot, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	panel := m.findPanelByViewIDLocked(strings.TrimSpace(viewID))
	if panel == nil {
		return SideAppSnapshot{}, false
	}
	return m.panelSnapshotLocked(panel), true
}

// UpdateExternalHTML updates the host-sanitized HTML document of an external
// (e.g. MCP Apps) catalog entry and open panel before a refresh.
func (m *SidebarManager) UpdateExternalHTML(appID, customHTML string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if desc, ok := m.catalog[appID]; ok {
		if desc.Trust == AppTrustSystem {
			return ErrUntrustedSystemClaim
		}
		desc.CustomHTML = customHTML
		m.catalog[appID] = desc
	}
	if panel, ok := m.panels[appID]; ok {
		if panel.Descriptor.Trust == AppTrustSystem {
			return ErrUntrustedSystemClaim
		}
		panel.Descriptor.CustomHTML = customHTML
	}
	return nil
}

func (m *SidebarManager) notifyInvalidate() {
	m.mu.Lock()
	fn := m.onInvalidate
	m.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// Catalog returns a copy of the registered App descriptors in display order.
func (m *SidebarManager) Catalog() []SideAppDescriptor {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]SideAppDescriptor, 0, len(m.catalogOrder))
	for _, id := range m.catalogOrder {
		if d, ok := m.catalog[id]; ok {
			out = append(out, d.clone())
		}
	}
	return out
}

// SetDrawerOpen toggles the compact App launcher drawer.
func (m *SidebarManager) SetDrawerOpen(open bool) {
	m.mu.Lock()
	m.drawerOpen = open
	m.mu.Unlock()
}

// OpenExternalApp validates and opens a third-party/external page in the shared
// side container. Any attempt to claim system trust, dorothy-app:// origin,
// mismatched InitialURL origin, or overwrite a system/detail catalog entry is
// rejected immediately (apps.md §1, V2-07, V2-44).
func (m *SidebarManager) OpenExternalApp(desc SideAppDescriptor, proj ViewSnapshotProjection, dark bool) (*SideAppSnapshot, error) {
	if desc.Trust == AppTrustSystem || isSystemSchemeURL(desc.Origin) || isSystemSchemeURL(desc.InitialURL) {
		m.recordAudit("", desc.AppID, 0, desc.Origin, ViewActionUpgradePrivilege, "", false, ErrUntrustedSystemClaim.Error())
		return nil, ErrUntrustedSystemClaim
	}
	appID := strings.TrimSpace(desc.AppID)
	if appID == "" {
		return nil, errors.New("external app_id is required")
	}
	if strings.HasPrefix(strings.ToLower(appID), "detail:") || IsDeepViewSideAppID(appID) {
		m.recordAudit("", appID, 0, desc.Origin, ViewActionUpgradePrivilege, "", false, ErrUntrustedSystemClaim.Error())
		return nil, ErrUntrustedSystemClaim
	}
	if _, isBuiltinSystem := m.lookupBuiltinSystemLockedSafe(appID); isBuiltinSystem {
		m.recordAudit("", appID, 0, desc.Origin, ViewActionUpgradePrivilege, "", false, ErrUntrustedSystemClaim.Error())
		return nil, ErrUntrustedSystemClaim
	}

	originSource := strings.TrimSpace(desc.Origin)
	if originSource == "" {
		originSource = strings.TrimSpace(desc.InitialURL)
	}
	normOrigin, ok := NormalizeOrigin(originSource)
	if !ok || strings.HasPrefix(normOrigin, "dorothy-app://") {
		return nil, fmt.Errorf("%w: invalid external origin %q", ErrViewOriginMismatch, originSource)
	}

	initialURL := strings.TrimSpace(desc.InitialURL)
	if initialURL != "" {
		initOrigin, initOK := NormalizeOrigin(initialURL)
		if !initOK || initOrigin != normOrigin {
			m.recordAudit("", appID, 0, initialURL, ViewActionUpgradePrivilege, "", false, ErrViewOriginMismatch.Error())
			return nil, fmt.Errorf("%w: initial URL %q does not match origin %q", ErrViewOriginMismatch, initialURL, normOrigin)
		}
	}

	sanitized := SideAppDescriptor{
		AppID:          appID,
		Title:          strings.TrimSpace(desc.Title),
		Subtitle:       strings.TrimSpace(desc.Subtitle),
		Trust:          AppTrustExternal,
		Origin:         normOrigin,
		InitialURL:     initialURL,
		ReadOnly:       desc.ReadOnly,
		AllowedActions: make(map[ViewAction]bool),
		GrantedObjects: make(map[string]bool),
		CustomHTML:     desc.CustomHTML,
		WorkspaceID:    strings.TrimSpace(desc.WorkspaceID),
		ServerLabel:    strings.TrimSpace(desc.ServerLabel),
		IsMCPApp:       isMCPAppSandboxOrigin(normOrigin),
	}
	if sanitized.Title == "" {
		sanitized.Title = normOrigin
	}
	if sanitized.Subtitle == "" {
		sanitized.Subtitle = "外部来源 · 沙箱视图"
	}
	// External pages may only receive explicit non-privileged, non-system actions.
	for act, allowed := range desc.AllowedActions {
		if !allowed || IsPrivilegedForbiddenAction(act) {
			continue
		}
		if act == ViewActionAttachDraft || act == ViewActionSelectObject {
			sanitized.AllowedActions[act] = true
		}
	}
	for obj, allowed := range desc.GrantedObjects {
		if allowed && strings.TrimSpace(obj) != "" {
			sanitized.GrantedObjects[strings.TrimSpace(obj)] = true
		}
	}

	m.mu.Lock()
	if existingCat, exists := m.catalog[appID]; exists && existingCat.Trust == AppTrustSystem {
		m.recordAuditLocked("", appID, 0, normOrigin, ViewActionUpgradePrivilege, "", false, ErrUntrustedSystemClaim.Error())
		m.mu.Unlock()
		return nil, ErrUntrustedSystemClaim
	}
	if existingPanel, open := m.panels[appID]; open {
		if existingPanel.Descriptor.Trust == AppTrustSystem {
			m.recordAuditLocked(existingPanel.Binding.ViewID, appID, existingPanel.Binding.NavEpoch, normOrigin, ViewActionUpgradePrivilege, "", false, ErrUntrustedSystemClaim.Error())
			m.mu.Unlock()
			return nil, ErrUntrustedSystemClaim
		}
		if existingPanel.Descriptor.Origin != sanitized.Origin {
			m.recordAuditLocked(existingPanel.Binding.ViewID, appID, existingPanel.Binding.NavEpoch, normOrigin, ViewActionUpgradePrivilege, "", false, "conflicting origin on already-open external app")
			m.mu.Unlock()
			return nil, fmt.Errorf("%w: app %q is already open with origin %q (cannot override with %q)", ErrViewOriginMismatch, appID, existingPanel.Descriptor.Origin, sanitized.Origin)
		}
		if !externalDescriptorsMatch(existingPanel.Descriptor, sanitized) {
			m.recordAuditLocked(existingPanel.Binding.ViewID, appID, existingPanel.Binding.NavEpoch, normOrigin, ViewActionUpgradePrivilege, "", false, "conflicting descriptor on already-open external app")
			m.mu.Unlock()
			return nil, fmt.Errorf("%w: app %q is already open with a different descriptor; close it before reconfiguring", ErrViewActionForbidden, appID)
		}
		// Identical descriptor: activate existing panel without mutating catalog.
		m.activeAppID = appID
		m.narrowShowingSide = true
		m.drawerOpen = false
		m.syncActiveSelectionLocked(existingPanel)
		snap := m.panelSnapshotLocked(existingPanel)
		m.mu.Unlock()
		return &snap, nil
	}
	for _, pinned := range m.pinned {
		if pinned.AppID == appID {
			pinnedOrigin, okPinned := NormalizeOrigin(pinned.Origin)
			if !okPinned {
				pinnedOrigin = pinned.Origin
			}
			if pinnedOrigin != "" && pinnedOrigin != sanitized.Origin {
				m.recordAuditLocked("", appID, 0, normOrigin, ViewActionUpgradePrivilege, "", false, "conflicting origin on pinned external app")
				m.mu.Unlock()
				return nil, fmt.Errorf("%w: pinned app %q has origin %q (cannot override with %q)", ErrViewOriginMismatch, appID, pinned.Origin, sanitized.Origin)
			}
			break
		}
	}
	if _, exists := m.catalog[appID]; !exists {
		m.catalogOrder = append(m.catalogOrder, appID)
	}
	m.catalog[appID] = sanitized
	m.mu.Unlock()

	return m.OpenApp(appID, proj, dark)
}

func externalDescriptorsMatch(a, b SideAppDescriptor) bool {
	if a.Origin != b.Origin || a.InitialURL != b.InitialURL || a.ReadOnly != b.ReadOnly {
		return false
	}
	if len(a.AllowedActions) != len(b.AllowedActions) || len(a.GrantedObjects) != len(b.GrantedObjects) {
		return false
	}
	for k, v := range a.AllowedActions {
		if b.AllowedActions[k] != v {
			return false
		}
	}
	for k, v := range a.GrantedObjects {
		if b.GrantedObjects[k] != v {
			return false
		}
	}
	return true
}

func (m *SidebarManager) lookupBuiltinSystemLockedSafe(appID string) (SideAppDescriptor, bool) {
	for _, b := range BuiltinSystemApps() {
		if b.AppID == appID && b.Trust == AppTrustSystem {
			return b, true
		}
	}
	for _, b := range BuiltinSampleApps() {
		if b.AppID == appID && b.Trust == AppTrustSystem {
			return b, true
		}
	}
	return SideAppDescriptor{}, false
}

// OpenReadOnlyDetail opens a read-only side detail panel for a conversation
// summary / deepui card without replaying any write actions (apps.md §3.3).
func (m *SidebarManager) OpenReadOnlyDetail(cardKey, title, summary string, proj ViewSnapshotProjection, dark bool) (*SideAppSnapshot, error) {
	cleanKey := strings.TrimSpace(cardKey)
	if cleanKey == "" {
		cleanKey = "detail-card"
	}
	appID := "detail:" + cleanKey
	if strings.TrimSpace(title) == "" {
		title = "详情视图"
	}
	desc := SideAppDescriptor{
		AppID:         appID,
		Title:         title,
		Subtitle:      "只读详情 · 不重放写操作",
		Trust:         AppTrustSystem,
		Origin:        "dorothy-app://detail",
		ReadOnly:      true,
		DetailSummary: strings.TrimSpace(summary),
		AllowedActions: map[ViewAction]bool{
			ViewActionReadSnapshot: true,
			ViewActionRefresh:      true,
		},
		GrantedObjects: map[string]bool{
			"card:" + cleanKey: true,
		},
	}

	m.mu.Lock()
	m.catalog[appID] = desc
	existing, alreadyOpen := m.panels[appID]
	needsContentRefresh := alreadyOpen && (existing.Descriptor.Title != desc.Title || existing.Descriptor.DetailSummary != desc.DetailSummary)
	if needsContentRefresh {
		existing.Descriptor.Title = desc.Title
		existing.Descriptor.DetailSummary = desc.DetailSummary
		m.activeAppID = appID
		m.narrowShowingSide = true
		m.drawerOpen = false
		m.syncActiveSelectionLocked(existing)
	}
	m.mu.Unlock()

	if needsContentRefresh {
		return m.RefreshApp(appID, proj, dark)
	}
	return m.OpenApp(appID, proj, dark)
}

// OpenDeepViewApp opens or activates a host-controlled GV-03 expanded DeepUI
// side WebView panel in the shared single-active-panel container without
// duplicating an already-open view for the same (GeneratedViewID, SnapshotID).
func (m *SidebarManager) OpenDeepViewApp(desc SideAppDescriptor, proj ViewSnapshotProjection, dark bool) (*SideAppSnapshot, error) {
	if !IsDeepViewSideAppID(desc.AppID) {
		return nil, ErrDeepViewActionForbidden
	}
	cleanDesc := desc.clone()
	cleanDesc.Origin = DeepViewSideAppOrigin
	cleanDesc.Trust = AppTrustSystem
	cleanDesc.InitialURL = ""

	m.mu.Lock()
	m.catalog[cleanDesc.AppID] = cleanDesc
	if existing, open := m.panels[cleanDesc.AppID]; open && existing != nil {
		sameSnapshot := existing.Descriptor.GeneratedViewID == cleanDesc.GeneratedViewID &&
			existing.Descriptor.SnapshotID == cleanDesc.SnapshotID
		existing.Descriptor.Title = cleanDesc.Title
		existing.Descriptor.Subtitle = cleanDesc.Subtitle
		existing.Descriptor.PresentationRev = cleanDesc.PresentationRev
		existing.Descriptor.DetailSummary = cleanDesc.DetailSummary
		existing.Descriptor.DataTrust = cleanDesc.DataTrust
		existing.Descriptor.ObservedAt = cleanDesc.ObservedAt
		if len(cleanDesc.GrantedObjects) > 0 {
			existing.Descriptor.GrantedObjects = cleanDesc.GrantedObjects
			if !existing.Binding.Revoked {
				existing.Binding.GrantedObjects = cleanDesc.GrantedObjects
				bc := existing.Binding.Clone()
				m.bindings[existing.Binding.ViewID] = &bc
			}
		}
		m.activeAppID = cleanDesc.AppID
		m.narrowShowingSide = true
		m.drawerOpen = false
		m.syncActiveSelectionLocked(existing)
		if sameSnapshot {
			snap := m.panelSnapshotLocked(existing)
			m.mu.Unlock()
			return &snap, nil
		}
		existing.Descriptor.GeneratedViewID = cleanDesc.GeneratedViewID
		existing.Descriptor.SnapshotID = cleanDesc.SnapshotID
		m.mu.Unlock()
		return m.RefreshApp(cleanDesc.AppID, proj, dark)
	}
	m.mu.Unlock()
	return m.OpenApp(cleanDesc.AppID, proj, dark)
}

// UpdateDeepViewDescriptorMeta keeps an open DeepUI side panel's host-drawn
// header title, presentation revision, read-only fallback summary, and (when
// provided) live GrantedObjects synced without rotating NavEpoch.
func (m *SidebarManager) UpdateDeepViewDescriptorMeta(appID, title string, presentationRev int64, summary string, grantedObjects map[string]bool) {
	if !IsDeepViewSideAppID(appID) {
		return
	}
	var clonedGrants map[string]bool
	if grantedObjects != nil {
		clonedGrants = make(map[string]bool, len(grantedObjects))
		for k, v := range grantedObjects {
			if v {
				clonedGrants[k] = true
			}
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if desc, ok := m.catalog[appID]; ok {
		if strings.TrimSpace(title) != "" {
			desc.Title = strings.TrimSpace(title)
		}
		if presentationRev >= 1 {
			desc.PresentationRev = presentationRev
		}
		if strings.TrimSpace(summary) != "" {
			desc.DetailSummary = strings.TrimSpace(summary)
		}
		if clonedGrants != nil {
			desc.GrantedObjects = clonedGrants
		}
		m.catalog[appID] = desc
	}
	if panel, ok := m.panels[appID]; ok && panel != nil {
		if strings.TrimSpace(title) != "" {
			panel.Descriptor.Title = strings.TrimSpace(title)
		}
		if presentationRev >= 1 {
			panel.Descriptor.PresentationRev = presentationRev
		}
		if strings.TrimSpace(summary) != "" {
			panel.Descriptor.DetailSummary = strings.TrimSpace(summary)
		}
		if clonedGrants != nil {
			panel.Descriptor.GrantedObjects = clonedGrants
			if !panel.Binding.Revoked {
				panel.Binding.GrantedObjects = clonedGrants
				bc := panel.Binding.Clone()
				m.bindings[panel.Binding.ViewID] = &bc
			}
		}
	}
}

func syncBoardTaskGrants(granted map[string]bool, tasks []ViewTaskProjection) map[string]bool {
	if granted == nil {
		granted = make(map[string]bool)
	}
	for _, t := range tasks {
		if id := strings.TrimSpace(t.ID); id != "" {
			granted[id] = true
		}
	}
	return granted
}

// OpenApp opens an App in the side container (or switches to it if already open,
// preserving its ViewID, active object, local draft, and scroll position).
// Opening a closed/new App always allocates a fresh ViewID and starts with empty
// selection so new pages never inherit stale selections (V2-14).
func (m *SidebarManager) OpenApp(appID string, proj ViewSnapshotProjection, dark bool) (*SideAppSnapshot, error) {
	m.mu.Lock()
	if existing, ok := m.panels[appID]; ok {
		m.activeAppID = appID
		m.narrowShowingSide = true
		m.drawerOpen = false
		m.syncActiveSelectionLocked(existing)
		snap := m.panelSnapshotLocked(existing)
		m.mu.Unlock()
		return &snap, nil
	}

	desc, ok := m.catalog[appID]
	if !ok {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrViewNotFound, appID)
	}
	desc = desc.clone()
	// Dynamically include live projected tasks in Board views' granted objects.
	if appID == SampleAppBoardID || appID == SystemAppBoardID {
		desc.GrantedObjects = syncBoardTaskGrants(desc.GrantedObjects, proj.Tasks)
	}

	normOrigin, validOrigin := NormalizeOrigin(desc.Origin)
	if !validOrigin {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: %q", ErrViewOriginMismatch, desc.Origin)
	}
	desc.Origin = normOrigin

	m.nextViewSeq++
	viewID := fmt.Sprintf("view-%d", m.nextViewSeq)
	now := m.nowLocked()
	binding := ViewBinding{
		ViewID:         viewID,
		AppID:          appID,
		Trust:          desc.Trust,
		Origin:         normOrigin,
		NavEpoch:       1,
		ChannelToken:   generateChannelToken(),
		ReadOnly:       desc.ReadOnly,
		Revoked:        false,
		AllowedActions: desc.AllowedActions,
		GrantedObjects: desc.GrantedObjects,
		IssuedAt:       now,
	}
	bindingCopy := binding.Clone()
	m.bindings[viewID] = &bindingCopy

	initialURL := strings.TrimSpace(desc.InitialURL)
	urlBacked := initialURL != ""
	if !urlBacked {
		initialURL = normOrigin + "/"
	}

	cachedDraft := ""
	if m.cachedDrafts != nil {
		if d, okDraft := m.cachedDrafts[appID]; okDraft {
			cachedDraft = d
			delete(m.cachedDrafts, appID)
		}
	}
	panel := &SideAppPanel{
		Descriptor:      desc,
		Binding:         binding,
		Status:          ViewStatusMounting,
		CurrentURL:      initialURL,
		LocalDraft:      cachedDraft,
		LastRefreshedAt: now,
		OpenedAt:        now,
	}
	// Pre-select a sensible initial object for built-in system views (not a user text selection).
	switch appID {
	case SampleAppSettingsID, SystemAppSettingsID:
		panel.ActiveObjectID = "settings:appearance"
	case SystemAppMemoryID:
		panel.ActiveObjectID = "memory:agreements"
	case SystemAppScheduleID:
		panel.ActiveObjectID = "schedule:reminders"
	case SampleAppBoardID, SystemAppBoardID:
		if len(proj.Tasks) > 0 {
			panel.ActiveObjectID = proj.Tasks[0].ID
		}
	}

	m.panels[appID] = panel
	m.openOrder = append(m.openOrder, appID)
	m.activeAppID = appID
	m.narrowShowingSide = true
	m.drawerOpen = false
	// New view starts with NO inherited selection!
	m.activeSelection = nil
	backend := m.backend
	openBoot := &SystemViewBootstrap{
		AppID:        desc.AppID,
		ViewID:       binding.ViewID,
		NavEpoch:     binding.NavEpoch,
		Origin:       binding.Origin,
		ChannelToken: binding.ChannelToken,
		LocalDraft:   cachedDraft,
	}
	m.mu.Unlock()

	htmlDoc := ""
	if !urlBacked {
		htmlDoc = m.renderHTMLOutsideLock(desc, proj, openBoot, dark)
	}
	bg := "#FAF7F4"
	if dark {
		bg = "#161317"
	}

	createOpts := WebViewCreateOptions{
		ViewID:          viewID,
		AppID:           appID,
		Origin:          normOrigin,
		URL:             desc.InitialURL,
		HTML:            htmlDoc,
		BaseURL:         normOrigin + "/",
		Trust:           desc.Trust,
		BackgroundColor: bg,
		ZoomFactor:      1.0,
		OnWillNavigate: func(targetURL string) bool {
			return m.handleWillNavigate(viewID, targetURL)
		},
		OnDidNavigate: func(currentURL string) {
			m.handleDidNavigate(viewID, currentURL)
		},
		OnDidFinishLoad: func() {
			m.handleDidFinishLoad(viewID)
		},
		OnDidFailLoad: func(reason string) {
			m.handleDidFailLoad(viewID, reason)
		},
		OnRenderProcessGone: func(reason string) {
			m.handleRenderProcessGone(viewID, reason)
		},
		OnMessage: m.makeSystemOnMessage(appID),
	}

	inst, err := backend.Create(createOpts)

	m.mu.Lock()
	cur, stillOpen := m.panels[appID]
	if !stillOpen || cur.Binding.ViewID != viewID {
		m.mu.Unlock()
		if inst != nil {
			inst.Destroy()
		}
		return nil, ErrViewChannelRevoked
	}
	if err != nil {
		// Failed mount must NOT leave a live ChannelToken or active grants.
		cur.Status = ViewStatusDegraded
		cur.DegradedReason = err.Error()
		cur.Binding.Revoked = true
		cur.Binding.ChannelToken = ""
		cur.Binding.AllowedActions = nil
		cur.Binding.GrantedObjects = nil
		bc := cur.Binding.Clone()
		m.bindings[cur.Binding.ViewID] = &bc
		cur.Selection = nil
		if m.activeSelection != nil && m.activeSelection.ViewID == viewID {
			m.activeSelection = nil
		}
		if m.pendingDraftQuote != nil && m.pendingDraftQuote.ViewID == viewID {
			m.pendingDraftQuote = nil
		}
		snap := m.panelSnapshotLocked(cur)
		m.mu.Unlock()
		return &snap, nil
	}
	cur.instance = inst
	// Keep ViewStatusMounting until OnDidFinishLoad fires so real async native
	// WebViews (WebView2/WKWebView/WebKitGTK) don't prematurely exit mounting
	// before initial about:blank preflight completes.
	if cur.loadFinished && cur.Status == ViewStatusMounting && !cur.Binding.Revoked {
		cur.Status = ViewStatusReady
	}
	snap := m.panelSnapshotLocked(cur)
	m.mu.Unlock()
	return &snap, nil
}

// SwitchApp activates another open App (preserving both Apps' ViewID, object,
// draft, and scroll) or opens a dormant pinned App (fresh ViewID, no old selection).
func (m *SidebarManager) SwitchApp(appID string, proj ViewSnapshotProjection, dark bool) (*SideAppSnapshot, error) {
	return m.OpenApp(appID, proj, dark)
}

// PinApp adds an App to the pinned shortcut bar in order without starting any
// background job, WebView, or Agent wake (V2-14).
func (m *SidebarManager) PinApp(appID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, p := range m.pinned {
		if p.AppID == appID {
			return nil
		}
	}
	desc, ok := m.catalog[appID]
	if !ok {
		if panel, open := m.panels[appID]; open {
			desc = panel.Descriptor
		} else {
			return fmt.Errorf("%w: %s", ErrViewNotFound, appID)
		}
	}
	entry := PinnedAppEntry{
		AppID:    desc.AppID,
		Title:    desc.Title,
		Trust:    desc.Trust,
		Origin:   desc.Origin,
		PinnedAt: m.nowLocked(),
		Order:    len(m.pinned),
		Dormant:  true,
	}
	if IsDeepViewSideAppID(desc.AppID) {
		entry.DefinitionID = desc.GeneratedViewID
		entry.PresentationRev = desc.PresentationRev
		entry.SnapshotID = desc.SnapshotID
		entry.DataTrust = desc.DataTrust
		entry.ObservedAt = desc.ObservedAt
		entry.Capability = model.PinnedViewSnapshotOnly
		entry.Availability = model.PinnedViewAvailable
		entry.StatusLabel = model.PinnedViewDormancyLabel
		if entry.Version < 1 {
			entry.Version = 1
		}
	}
	m.pinned = append(m.pinned, entry)
	return nil
}

// UnpinApp removes an App from the pinned shortcut bar.
func (m *SidebarManager) UnpinApp(appID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, p := range m.pinned {
		if p.AppID == appID {
			m.pinned = append(m.pinned[:i], m.pinned[i+1:]...)
			return
		}
	}
}

// TogglePin toggles pinned state and returns the new pinned status.
func (m *SidebarManager) TogglePin(appID string) bool {
	if m.IsPinned(appID) {
		m.UnpinApp(appID)
		return false
	}
	_ = m.PinApp(appID)
	return m.IsPinned(appID)
}

// IsPinned reports whether appID is currently pinned.
func (m *SidebarManager) IsPinned(appID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.isPinnedLocked(appID)
}

func (m *SidebarManager) isPinnedLocked(appID string) bool {
	for _, p := range m.pinned {
		if p.AppID == appID {
			return true
		}
	}
	return false
}

// RestorePinnedApps restores pinned shortcuts after a desktop restart.
// Restored pins are strictly dormant: zero mounted WebViews, zero active
// selections, zero carried-over channel tokens, and zero queries (apps.md §3, D169, GV-05).
func (m *SidebarManager) RestorePinnedApps(entries []PinnedAppEntry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pinned = nil
	seen := make(map[string]bool)
	for _, raw := range entries {
		e := sanitizeRestoredPinnedAppEntry(raw)
		id := strings.TrimSpace(e.AppID)
		if id == "" {
			continue
		}
		dedupeKey := pinnedAppDedupeKey(e)
		if seen[dedupeKey] {
			continue
		}
		seen[dedupeKey] = true
		e.Order = len(m.pinned)
		m.pinned = append(m.pinned, e)
	}
	m.activeSelection = nil
	m.pendingDraftQuote = nil
	m.pendingCloseConfirm = nil
	m.connectPopoverOpen = false
}

// PinnedApps returns a deep copy of the pinned entries in display order.
func (m *SidebarManager) PinnedApps() []PinnedAppEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]PinnedAppEntry, len(m.pinned))
	for i, e := range m.pinned {
		out[i] = e.Clone()
	}
	return out
}

// RefreshApp refreshes an open view's data/DOM, increments NavEpoch, rotates
// its ChannelToken (revoking pre-refresh requests), and invalidates any stale
// selection. If a view had crashed and the backend is available, refresh
// remounts a fresh instance safely without leaking on concurrent calls.
// Refresh NEVER wakes the Agent (delivery.md §3, V2-07).
func (m *SidebarManager) RefreshApp(appID string, proj ViewSnapshotProjection, dark bool) (*SideAppSnapshot, error) {
	m.mu.Lock()
	panel, ok := m.panels[appID]
	if !ok {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrViewNotFound, appID)
	}

	if appID == SampleAppBoardID || appID == SystemAppBoardID {
		panel.Descriptor.GrantedObjects = syncBoardTaskGrants(panel.Descriptor.GrantedObjects, proj.Tasks)
	}

	now := m.nowLocked()
	inst := panel.instance
	viewID := panel.Binding.ViewID
	desc := panel.Descriptor.clone()
	origin, _ := NormalizeOrigin(desc.Origin)
	if origin == "" {
		origin = desc.Origin
	}
	urlBacked := strings.TrimSpace(desc.InitialURL) != ""
	recoveringCrash := panel.Status == ViewStatusDegraded && inst == nil && m.backend != nil && m.backend.Available()
	if recoveringCrash {
		// Transition to Mounting before unlocking so concurrent RefreshApp calls
		// cannot race to create a second WebView instance. Reset origin/URL back to
		// the descriptor so post-create un-revocation and navigation preflight match.
		panel.Status = ViewStatusMounting
		panel.loadFinished = false
		panel.Binding.Origin = origin
		if urlBacked {
			panel.CurrentURL = desc.InitialURL
		} else {
			panel.CurrentURL = origin + "/"
		}
	} else if inst != nil && !inst.IsDestroyed() && !urlBacked {
		// Reset to Mounting and restore canonical origin/URL before LoadHTML so async
		// engines stay Mounting until OnDidFinishLoad fires and preflight/load callbacks
		// match canonical local HTML state even when recovering from prior revocation.
		panel.Status = ViewStatusMounting
		panel.loadFinished = false
		panel.Binding.Origin = origin
		panel.CurrentURL = origin + "/"
	}

	if panel.Binding.Revoked {
		// Keep revoked bindings revoked unless crash recovery succeeds below.
		panel.Binding.NavEpoch++
		bc := panel.Binding.Clone()
		m.bindings[panel.Binding.ViewID] = &bc
	} else {
		if appID == SampleAppBoardID || appID == SystemAppBoardID {
			panel.Binding.GrantedObjects = syncBoardTaskGrants(panel.Binding.GrantedObjects, proj.Tasks)
		}
		m.bumpEpochAndClearSelectionLocked(panel, panel.Binding.Origin, false)
	}
	panel.RefreshCount++
	panel.LastRefreshedAt = now
	m.refreshCount++

	// Pre-allocate a candidate token when recovering a revoked local HTML view
	// so the freshly rendered page carries the exact live ChannelToken once
	// recovery commits, while keeping m.bindings revoked/empty until LoadHTML
	// or backend.Create actually succeeds.
	pendingRecoveryToken := ""
	bootToken := panel.Binding.ChannelToken
	if panel.Binding.Revoked && !urlBacked && (recoveringCrash || (inst != nil && !inst.IsDestroyed())) {
		pendingRecoveryToken = generateChannelToken()
		bootToken = pendingRecoveryToken
	}

	refreshBoot := &SystemViewBootstrap{
		AppID:        desc.AppID,
		ViewID:       panel.Binding.ViewID,
		NavEpoch:     panel.Binding.NavEpoch,
		Origin:       panel.Binding.Origin,
		ChannelToken: bootToken,
		LocalDraft:   panel.LocalDraft,
		ScrollY:      panel.ScrollY,
	}
	backend := m.backend
	snap := m.panelSnapshotLocked(panel)
	m.mu.Unlock()

	htmlDoc := ""
	if !urlBacked {
		htmlDoc = m.renderHTMLOutsideLock(desc, proj, refreshBoot, dark)
	}

	if inst != nil && !inst.IsDestroyed() {
		if urlBacked {
			_ = inst.Reload()
		} else {
			loadErr := inst.LoadHTML(htmlDoc, origin+"/")
			m.mu.Lock()
			if cur, stillOpen := m.panels[appID]; stillOpen && cur.Binding.ViewID == viewID {
				if loadErr != nil {
					cur.Status = ViewStatusDegraded
					cur.DegradedReason = loadErr.Error()
					m.revokeBindingLocked(cur)
				} else {
					cur.DegradedReason = ""
					descNorm, okDesc := NormalizeOrigin(cur.Descriptor.Origin)
					if okDesc && cur.Binding.Origin == descNorm && cur.Binding.Revoked {
						cur.Binding.Revoked = false
						cur.Binding.AllowedActions = cur.Descriptor.clone().AllowedActions
						cur.Binding.GrantedObjects = cur.Descriptor.clone().GrantedObjects
						if appID == SampleAppBoardID || appID == SystemAppBoardID {
							cur.Binding.GrantedObjects = syncBoardTaskGrants(cur.Binding.GrantedObjects, proj.Tasks)
						}
						if pendingRecoveryToken != "" {
							cur.Binding.ChannelToken = pendingRecoveryToken
						} else {
							cur.Binding.ChannelToken = generateChannelToken()
						}
						bc := cur.Binding.Clone()
						m.bindings[cur.Binding.ViewID] = &bc
					}
					if cur.loadFinished && cur.Status == ViewStatusMounting && !cur.Binding.Revoked {
						cur.Status = ViewStatusReady
						cur.LastError = ""
					}
				}
				snap = m.panelSnapshotLocked(cur)
			}
			m.mu.Unlock()
		}
	} else if recoveringCrash {
		bg := "#FAF7F4"
		if dark {
			bg = "#161317"
		}
		newInst, err := backend.Create(WebViewCreateOptions{
			ViewID:          viewID,
			AppID:           appID,
			Origin:          origin,
			URL:             desc.InitialURL,
			HTML:            htmlDoc,
			BaseURL:         origin + "/",
			Trust:           desc.Trust,
			BackgroundColor: bg,
			ZoomFactor:      1.0,
			OnWillNavigate: func(targetURL string) bool {
				return m.handleWillNavigate(viewID, targetURL)
			},
			OnDidNavigate: func(currentURL string) {
				m.handleDidNavigate(viewID, currentURL)
			},
			OnDidFinishLoad: func() {
				m.handleDidFinishLoad(viewID)
			},
			OnDidFailLoad: func(reason string) {
				m.handleDidFailLoad(viewID, reason)
			},
			OnRenderProcessGone: func(reason string) {
				m.handleRenderProcessGone(viewID, reason)
			},
			OnMessage: m.makeSystemOnMessage(appID),
		})
		m.mu.Lock()
		cur, stillOpen := m.panels[appID]
		if !stillOpen || cur.Binding.ViewID != viewID {
			m.mu.Unlock()
			if newInst != nil {
				newInst.Destroy()
			}
			return nil, ErrViewChannelRevoked
		}
		if err != nil {
			cur.Status = ViewStatusDegraded
			cur.DegradedReason = err.Error()
			cur.Binding.Revoked = true
			cur.Binding.ChannelToken = ""
			cur.Binding.AllowedActions = nil
			cur.Binding.GrantedObjects = nil
			bc := cur.Binding.Clone()
			m.bindings[cur.Binding.ViewID] = &bc
		} else if cur.instance != nil && !cur.instance.IsDestroyed() {
			// Defensive guard: another mount won while unlocked; destroy extra instance.
			snap = m.panelSnapshotLocked(cur)
			m.mu.Unlock()
			if newInst != nil {
				newInst.Destroy()
			}
			m.emitLifecycle("refresh", viewID, appID, snap.NavEpoch)
			m.notifyInvalidate()
			return &snap, nil
		} else {
			cur.instance = newInst
			cur.DegradedReason = ""
			descNorm, okDesc := NormalizeOrigin(cur.Descriptor.Origin)
			if okDesc && cur.Binding.Origin == descNorm {
				cur.Binding.Revoked = false
				cur.Binding.AllowedActions = cur.Descriptor.clone().AllowedActions
				cur.Binding.GrantedObjects = cur.Descriptor.clone().GrantedObjects
				if appID == SampleAppBoardID || appID == SystemAppBoardID {
					cur.Binding.GrantedObjects = syncBoardTaskGrants(cur.Binding.GrantedObjects, proj.Tasks)
				}
				if pendingRecoveryToken != "" {
					cur.Binding.ChannelToken = pendingRecoveryToken
				} else {
					cur.Binding.ChannelToken = generateChannelToken()
				}
				bc := cur.Binding.Clone()
				m.bindings[cur.Binding.ViewID] = &bc
			}
			// Keep ViewStatusMounting until OnDidFinishLoad has completed.
			if cur.loadFinished && cur.Status == ViewStatusMounting && !cur.Binding.Revoked {
				cur.Status = ViewStatusReady
			}
		}
		snap = m.panelSnapshotLocked(cur)
		m.mu.Unlock()
	}

	m.emitLifecycle("refresh", viewID, appID, snap.NavEpoch)
	m.notifyInvalidate()
	return &snap, nil
}

// NavigateView transitions a mounted view to targetURL. If the navigation is
// blocked by policy it returns ErrViewOriginMismatch. For mounted instances,
// OnDidNavigate updates epoch/origin state when navigation completes; for
// unmounted/degraded views, handleDidNavigate applies immediately (V2-07).
func (m *SidebarManager) NavigateView(viewID, targetURL string) error {
	m.mu.Lock()
	panel := m.findPanelByViewIDLocked(viewID)
	if panel == nil {
		m.mu.Unlock()
		return ErrViewChannelRevoked
	}
	inst := panel.instance
	m.mu.Unlock()

	if !m.handleWillNavigate(viewID, targetURL) {
		return ErrViewOriginMismatch
	}
	if inst != nil && !inst.IsDestroyed() {
		return inst.LoadURL(targetURL)
	}
	m.handleDidNavigate(viewID, targetURL)
	return nil
}

// CloseApp revokes the view channel, invalidates its selection, destroys the
// underlying WebView instance, and removes it from the open tab list. If the
// App is pinned, its dormant pin shortcut remains without running any worker.
func (m *SidebarManager) CloseApp(appID string) bool {
	m.mu.Lock()
	panel, ok := m.panels[appID]
	if !ok {
		m.mu.Unlock()
		return false
	}

	viewID := panel.Binding.ViewID
	m.revokeBindingLocked(panel)
	epoch := panel.Binding.NavEpoch
	panel.Status = ViewStatusClosed
	inst := panel.instance
	panel.instance = nil

	delete(m.panels, appID)
	for i, id := range m.openOrder {
		if id == appID {
			m.openOrder = append(m.openOrder[:i], m.openOrder[i+1:]...)
			break
		}
	}

	if m.activeAppID == appID {
		if len(m.openOrder) > 0 {
			nextID := m.openOrder[len(m.openOrder)-1]
			m.activeAppID = nextID
			m.syncActiveSelectionLocked(m.panels[nextID])
		} else {
			m.activeAppID = ""
			m.narrowShowingSide = false
			m.activeSelection = nil
		}
	}
	if m.pendingDraftQuote != nil && m.pendingDraftQuote.ViewID == viewID {
		m.pendingDraftQuote = nil
	}
	if m.pendingCloseConfirm != nil && m.pendingCloseConfirm.AppID == appID {
		m.pendingCloseConfirm = nil
	}
	m.mu.Unlock()

	if inst != nil {
		inst.Destroy()
	}
	m.emitLifecycle("close", viewID, appID, epoch)
	m.notifyInvalidate()
	return true
}

// CloseAll revokes all open view channels and destroys every mounted WebView.
// Called during desktop window/app shutdown to prevent resource leaks.
func (m *SidebarManager) CloseAll() {
	type closedRec struct {
		viewID string
		appID  string
		epoch  uint64
	}
	m.mu.Lock()
	var instances []WebViewInstance
	var closed []closedRec
	for _, panel := range m.panels {
		m.revokeBindingLocked(panel)
		closed = append(closed, closedRec{
			viewID: panel.Binding.ViewID,
			appID:  panel.Descriptor.AppID,
			epoch:  panel.Binding.NavEpoch,
		})
		panel.Status = ViewStatusClosed
		if panel.instance != nil {
			instances = append(instances, panel.instance)
			panel.instance = nil
		}
	}
	m.panels = make(map[string]*SideAppPanel)
	m.openOrder = nil
	m.activeAppID = ""
	m.narrowShowingSide = false
	m.drawerOpen = false
	m.activeSelection = nil
	m.pendingDraftQuote = nil
	m.pendingCloseConfirm = nil
	m.connectPopoverOpen = false
	if m.observer != nil {
		m.observer.clearAllEphemeral()
	}
	m.mu.Unlock()

	for _, inst := range instances {
		inst.Destroy()
	}
	for _, rec := range closed {
		m.emitLifecycle("close", rec.viewID, rec.appID, rec.epoch)
	}
}

// SetWideLayoutMode synchronizes whether the host window is currently wide enough
// (>= wideSplitBreakpoint) to render the side App alongside chat, or in narrow
// single-column mode where visibility depends on narrowShowingSide.
func (m *SidebarManager) SetWideLayoutMode(wide bool) {
	m.mu.Lock()
	changed := m.wideLayoutMode != wide
	m.wideLayoutMode = wide
	m.mu.Unlock()
	if changed {
		m.emitLifecycle("layout_changed", "", "", 0)
	}
}

// WideLayoutMode reports whether the host window is currently in wide split-pane
// layout (right-side single active panel) vs narrow-screen overlay mode.
func (m *SidebarManager) WideLayoutMode() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.wideLayoutMode
}

// EvalView evaluates a host-generated JS snippet inside a mounted WebView after
// verifying its live, unrevoked binding matches (viewID, expectedEpoch, expectedOrigin).
// SidebarManager.mu is released before invoking inst.Eval.
func (m *SidebarManager) EvalView(viewID string, expectedEpoch uint64, expectedOrigin string, script string) (any, error) {
	vid := strings.TrimSpace(viewID)
	m.mu.Lock()
	panel := m.findPanelByViewIDLocked(vid)
	if panel == nil || panel.Binding.Revoked || panel.Status == ViewStatusDegraded || panel.Status == ViewStatusClosed {
		m.mu.Unlock()
		return nil, ErrViewChannelRevoked
	}
	if expectedEpoch > 0 && panel.Binding.NavEpoch != expectedEpoch {
		m.mu.Unlock()
		return nil, ErrViewChannelRevoked
	}
	if expectedOrigin != "" && panel.Binding.Origin != expectedOrigin {
		m.mu.Unlock()
		return nil, ErrViewOriginMismatch
	}
	inst := panel.instance
	m.mu.Unlock()
	if inst == nil || inst.IsDestroyed() {
		return nil, ErrViewChannelRevoked
	}
	return inst.Eval(script)
}

// BackToChat returns to the main conversation thread in narrow-screen mode
// while keeping all open side Apps and their per-view state intact (V2-08, V2-14).
func (m *SidebarManager) BackToChat() {
	m.mu.Lock()
	m.narrowShowingSide = false
	m.drawerOpen = false
	m.mu.Unlock()
}

// ShowSidePane reveals the active side App in narrow-screen mode if one is open.
func (m *SidebarManager) ShowSidePane() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.activeAppID == "" || m.panels[m.activeAppID] == nil {
		return false
	}
	m.narrowShowingSide = true
	m.drawerOpen = false
	return true
}

// --- Per-panel local state & selection binding (V2-14, webview.md §2) ---

func (m *SidebarManager) SetPanelObject(appID, objectID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	panel, ok := m.panels[appID]
	if !ok {
		return ErrViewNotFound
	}
	panel.ActiveObjectID = strings.TrimSpace(objectID)
	return nil
}

func (m *SidebarManager) SetPanelDraft(appID, draft string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	panel, ok := m.panels[appID]
	if !ok {
		return ErrViewNotFound
	}
	panel.LocalDraft = draft
	return nil
}

func (m *SidebarManager) SetPanelScroll(appID string, scrollY float64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	panel, ok := m.panels[appID]
	if !ok {
		return ErrViewNotFound
	}
	if scrollY < 0 {
		scrollY = 0
	}
	panel.ScrollY = scrollY
	return nil
}

// SetPanelSelection records a selection/object reference bound strictly to the
// panel's current (ViewID, NavEpoch, Origin). Never wakes the Agent.
func (m *SidebarManager) SetPanelSelection(appID, objectID, textPreview, rangeLabel string) (*ViewSelectionRef, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	panel, ok := m.panels[appID]
	if !ok || panel.Binding.Revoked {
		return nil, ErrViewChannelRevoked
	}
	ref := &ViewSelectionRef{
		ViewID:      panel.Binding.ViewID,
		AppID:       panel.Descriptor.AppID,
		NavEpoch:    panel.Binding.NavEpoch,
		Origin:      panel.Binding.Origin,
		ObjectID:    strings.TrimSpace(objectID),
		TextPreview: truncateRunes(strings.TrimSpace(textPreview), 240),
		RangeLabel:  strings.TrimSpace(rangeLabel),
		SourceLabel: panel.Descriptor.Title,
		Trust:       panel.Descriptor.Trust,
		CapturedAt:  m.nowLocked(),
	}
	if ref.ObjectID != "" {
		panel.ActiveObjectID = ref.ObjectID
	}
	panel.Selection = ref
	if m.activeAppID == appID {
		cp := *ref
		m.activeSelection = &cp
	}
	cp := *ref
	return &cp, nil
}

// ClearPanelSelection clears a panel's selection (e.g. user cleared selection
// inside the page, webview.md §2.2).
func (m *SidebarManager) ClearPanelSelection(appID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	panel, ok := m.panels[appID]
	if !ok {
		return
	}
	viewID := panel.Binding.ViewID
	panel.Selection = nil
	if m.activeSelection != nil && m.activeSelection.ViewID == viewID {
		m.activeSelection = nil
	}
	if m.observer != nil {
		m.observer.invalidateSelection(viewID, "selection_cleared")
	}
}

// DismissActiveSelection explicitly removes the active selection pill above the
// chat composer so old cache cannot silently re-attach it (webview.md §2.5).
func (m *SidebarManager) DismissActiveSelection() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.activeSelection != nil {
		dismissed := *m.activeSelection
		viewID := dismissed.ViewID
		if panel := m.findPanelByViewIDLocked(viewID); panel != nil {
			panel.Selection = nil
		}
		m.activeSelection = nil
		if m.observer != nil {
			m.observer.dismissSelectionRef(viewID, &dismissed)
		}
	}
}

// AttachActiveSelectionToDraft promotes the current valid selection into the
// composer's provenance-tagged draft reference without sending or waking Agent.
func (m *SidebarManager) AttachActiveSelectionToDraft() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.activeSelection == nil {
		return false
	}
	b, ok := m.bindings[m.activeSelection.ViewID]
	if !ok || m.activeSelection.Validate(*b) != nil {
		m.activeSelection = nil
		return false
	}
	cp := *m.activeSelection
	m.pendingDraftQuote = &cp
	return true
}

// ClearPendingDraftQuote removes the attached draft quote without sending,
// and synchronously clears matching activeSelection / panel.Selection so the
// UI selection pill stays consistent with WebViewObserver's dismissed state.
func (m *SidebarManager) ClearPendingDraftQuote() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pendingDraftQuote != nil {
		dismissed := *m.pendingDraftQuote
		viewID := dismissed.ViewID
		m.pendingDraftQuote = nil
		if m.activeSelection != nil && m.activeSelection.ViewID == viewID {
			m.activeSelection = nil
		}
		if panel := m.findPanelByViewIDLocked(viewID); panel != nil && panel.Selection != nil && panel.Selection.ViewID == viewID {
			panel.Selection = nil
		}
		if m.observer != nil {
			m.observer.dismissSelectionRef(viewID, &dismissed)
		}
	}
}

// Validate at dispatch time and retain the reference until Core accepts it.
// A later attachment (even to the same view) owns a different pointer.
func (m *SidebarManager) validDraftQuote() *ViewSelectionRef {
	m.mu.Lock()
	defer m.mu.Unlock()
	q := m.pendingDraftQuote
	if q != nil {
		if b, ok := m.bindings[q.ViewID]; !ok || q.Validate(*b) != nil {
			m.pendingDraftQuote = nil
			return nil
		}
	}
	return q
}

func (m *SidebarManager) consumeDraftQuote(submitted *ViewSelectionRef) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pendingDraftQuote == submitted {
		m.pendingDraftQuote = nil
	}
}

// ResolveSelection verifies that a previously captured ViewSelectionRef is still
// valid against the host's live ViewBinding table (webview.md §2.4, V2-14).
func (m *SidebarManager) ResolveSelection(ref ViewSelectionRef) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.bindings[ref.ViewID]
	if !ok {
		return ErrSelectionExpired
	}
	return ref.Validate(*b)
}

// --- Managed View Channel Dispatcher (V2-07) ---

// BindingFor returns a copy of the current ViewBinding for an open App.
func (m *SidebarManager) BindingFor(appID string) (ViewBinding, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	panel, ok := m.panels[appID]
	if !ok {
		return ViewBinding{}, false
	}
	return panel.Binding.Clone(), true
}

// InvokeViewAction validates and executes a scoped action submitted through a
// side view's host channel. Rejects privileged actions, revoked/stale epochs,
// mismatched origins, disallowed actions, read-only writes, and ungranted objects.
func (m *SidebarManager) InvokeViewAction(req ViewActionRequest, proj ViewSnapshotProjection) (ViewActionResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if IsPrivilegedForbiddenAction(req.Action) {
		m.recordAuditLocked(req.ViewID, "", req.NavEpoch, req.Origin, req.Action, req.ObjectID, false, ErrViewPrivilegedForbidden.Error())
		return ViewActionResult{Allowed: false, Action: req.Action, ViewID: req.ViewID}, ErrViewPrivilegedForbidden
	}

	binding, exists := m.bindings[req.ViewID]
	if !exists || binding == nil || binding.Revoked {
		m.recordAuditLocked(req.ViewID, "", req.NavEpoch, req.Origin, req.Action, req.ObjectID, false, ErrViewChannelRevoked.Error())
		return ViewActionResult{Allowed: false, Action: req.Action, ViewID: req.ViewID}, ErrViewChannelRevoked
	}

	if req.NavEpoch != binding.NavEpoch || !constantTimeTokenEqual(req.ChannelToken, binding.ChannelToken) {
		m.recordAuditLocked(req.ViewID, binding.AppID, req.NavEpoch, req.Origin, req.Action, req.ObjectID, false, ErrViewChannelRevoked.Error())
		return ViewActionResult{Allowed: false, Action: req.Action, ViewID: req.ViewID, NavEpoch: binding.NavEpoch}, ErrViewChannelRevoked
	}

	normOrigin, ok := NormalizeOrigin(req.Origin)
	if !ok || normOrigin != binding.Origin {
		m.recordAuditLocked(req.ViewID, binding.AppID, req.NavEpoch, req.Origin, req.Action, req.ObjectID, false, ErrViewOriginMismatch.Error())
		return ViewActionResult{Allowed: false, Action: req.Action, ViewID: req.ViewID, NavEpoch: binding.NavEpoch}, ErrViewOriginMismatch
	}

	if binding.ReadOnly && isMutatingViewAction(req.Action) {
		m.recordAuditLocked(req.ViewID, binding.AppID, req.NavEpoch, normOrigin, req.Action, req.ObjectID, false, ErrViewReadOnly.Error())
		return ViewActionResult{Allowed: false, Action: req.Action, ViewID: req.ViewID, NavEpoch: binding.NavEpoch}, ErrViewReadOnly
	}

	if !binding.AllowedActions[req.Action] {
		m.recordAuditLocked(req.ViewID, binding.AppID, req.NavEpoch, normOrigin, req.Action, req.ObjectID, false, ErrViewActionForbidden.Error())
		return ViewActionResult{Allowed: false, Action: req.Action, ViewID: req.ViewID, NavEpoch: binding.NavEpoch}, ErrViewActionForbidden
	}

	// Object-level authorization is fail-closed whenever an object is targeted
	// or the action requires a granted object.
	objID := strings.TrimSpace(req.ObjectID)
	if objID != "" || req.Action == ViewActionSelectObject || req.Action == ViewActionProposeConfigPatch {
		if objID == "" || !binding.GrantedObjects[objID] {
			m.recordAuditLocked(req.ViewID, binding.AppID, req.NavEpoch, normOrigin, req.Action, objID, false, ErrViewObjectForbidden.Error())
			return ViewActionResult{Allowed: false, Action: req.Action, ViewID: req.ViewID, NavEpoch: binding.NavEpoch}, ErrViewObjectForbidden
		}
	}

	panel := m.findPanelByViewIDLocked(req.ViewID)
	if panel == nil {
		m.recordAuditLocked(req.ViewID, binding.AppID, req.NavEpoch, normOrigin, req.Action, objID, false, ErrViewChannelRevoked.Error())
		return ViewActionResult{Allowed: false, Action: req.Action, ViewID: req.ViewID}, ErrViewChannelRevoked
	}

	res := ViewActionResult{
		Allowed:   true,
		Action:    req.Action,
		ViewID:    req.ViewID,
		NavEpoch:  binding.NavEpoch,
		WokeAgent: false,
	}

	switch req.Action {
	case ViewActionReadSnapshot:
		snapCopy := proj
		res.Snapshot = &snapCopy

	case ViewActionRefresh:
		now := m.nowLocked()
		if panel.Descriptor.AppID == SampleAppBoardID || panel.Descriptor.AppID == SystemAppBoardID {
			panel.Descriptor.GrantedObjects = syncBoardTaskGrants(panel.Descriptor.GrantedObjects, proj.Tasks)
			panel.Binding.GrantedObjects = syncBoardTaskGrants(panel.Binding.GrantedObjects, proj.Tasks)
		}
		m.bumpEpochAndClearSelectionLocked(panel, panel.Binding.Origin, false)
		panel.RefreshCount++
		panel.LastRefreshedAt = now
		m.refreshCount++
		res.NavEpoch = panel.Binding.NavEpoch
		res.ChannelToken = panel.Binding.ChannelToken
		snapCopy := proj
		res.Snapshot = &snapCopy

	case ViewActionSelectObject:
		panel.ActiveObjectID = objID
		preview := ""
		rangeLbl := ""
		if req.Payload != nil {
			preview = req.Payload["preview"]
			rangeLbl = req.Payload["range"]
		}
		ref := &ViewSelectionRef{
			ViewID:      panel.Binding.ViewID,
			AppID:       panel.Descriptor.AppID,
			NavEpoch:    panel.Binding.NavEpoch,
			Origin:      panel.Binding.Origin,
			ObjectID:    objID,
			TextPreview: truncateRunes(strings.TrimSpace(preview), 240),
			RangeLabel:  strings.TrimSpace(rangeLbl),
			SourceLabel: panel.Descriptor.Title,
			Trust:       panel.Descriptor.Trust,
			CapturedAt:  m.nowLocked(),
		}
		panel.Selection = ref
		if m.activeAppID == panel.Descriptor.AppID {
			cp := *ref
			m.activeSelection = &cp
		}
		res.SelectedObject = objID

	case ViewActionAttachDraft:
		preview := ""
		rangeLbl := ""
		if req.Payload != nil {
			preview = req.Payload["preview"]
			rangeLbl = req.Payload["range"]
		}
		ref := &ViewSelectionRef{
			ViewID:      panel.Binding.ViewID,
			AppID:       panel.Descriptor.AppID,
			NavEpoch:    panel.Binding.NavEpoch,
			Origin:      panel.Binding.Origin,
			ObjectID:    objID,
			TextPreview: truncateRunes(strings.TrimSpace(preview), 240),
			RangeLabel:  strings.TrimSpace(rangeLbl),
			SourceLabel: panel.Descriptor.Title,
			Trust:       panel.Descriptor.Trust,
			CapturedAt:  m.nowLocked(),
		}
		m.pendingDraftQuote = ref
		res.DraftAttached = true

	case ViewActionProposeConfigPatch:
		// Sample system page only records a validated local preview proposal;
		// real settings migration belongs to P2-15.
		key := ""
		val := ""
		if req.Payload != nil {
			key = strings.TrimSpace(req.Payload["key"])
			val = strings.TrimSpace(req.Payload["value"])
		}
		lowKey := strings.ToLower(key)
		if key == "" ||
			strings.Contains(lowKey, "token") ||
			strings.Contains(lowKey, "secret") ||
			strings.Contains(lowKey, "password") ||
			strings.Contains(lowKey, "credential") ||
			strings.Contains(lowKey, "api_key") ||
			strings.Contains(lowKey, "apikey") {
			m.recordAuditLocked(req.ViewID, binding.AppID, req.NavEpoch, normOrigin, req.Action, objID, false, ErrViewActionForbidden.Error())
			return ViewActionResult{Allowed: false, Action: req.Action, ViewID: req.ViewID}, ErrViewActionForbidden
		}
		res.ProposedSummary = fmt.Sprintf("%s=%s", key, val)
	}

	m.recordAuditLocked(req.ViewID, binding.AppID, req.NavEpoch, normOrigin, req.Action, objID, true, "ok")
	return res, nil
}

// --- WebView backend callbacks (never acquire State.mu) ---

func (m *SidebarManager) handleWillNavigate(viewID, targetURL string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	panel := m.findPanelByViewIDLocked(viewID)
	if panel == nil {
		return false
	}
	if panel.Status == ViewStatusDegraded || panel.Status == ViewStatusClosed {
		return false
	}
	trimmed := strings.TrimSpace(targetURL)
	// Allow initial about:blank preflight while any local HTML-backed WebView is mounting
	// (initial mount, live local HTML refresh, or crash recovery remount).
	if panel.Status == ViewStatusMounting && strings.TrimSpace(panel.Descriptor.InitialURL) == "" &&
		(trimmed == "" || strings.EqualFold(trimmed, "about:blank")) {
		return true
	}
	norm, ok := NormalizeOrigin(targetURL)
	if !ok {
		return false
	}
	descOrigin, descOK := NormalizeOrigin(panel.Descriptor.Origin)
	// System pages must never navigate off their own canonical dorothy-app:// origin.
	if panel.Descriptor.Trust == AppTrustSystem && (!descOK || norm != descOrigin) {
		m.recordAuditLocked(viewID, panel.Descriptor.AppID, panel.Binding.NavEpoch, targetURL, ViewActionUpgradePrivilege, "", false, "blocked cross-origin navigation on system view")
		return false
	}
	// External pages may never navigate into dorothy-app:// system origins.
	if panel.Descriptor.Trust == AppTrustExternal && strings.HasPrefix(norm, "dorothy-app://") {
		m.recordAuditLocked(viewID, panel.Descriptor.AppID, panel.Binding.NavEpoch, targetURL, ViewActionUpgradePrivilege, "", false, ErrUntrustedSystemClaim.Error())
		return false
	}
	// Sandboxed MCP App / CustomHTML views (.dorothy.invalid) must never navigate
	// off their own sandbox origin so inline script cannot exfiltrate embedded
	// initial result payloads via top-level navigation query strings.
	if panel.Descriptor.Trust == AppTrustExternal && (panel.Descriptor.CustomHTML != "" || isSandboxedMCPAppOrigin(descOrigin)) {
		if !descOK || norm != descOrigin {
			m.recordAuditLocked(viewID, panel.Descriptor.AppID, panel.Binding.NavEpoch, targetURL, ViewActionUpgradePrivilege, "", false, "blocked cross-origin navigation on sandboxed mcp app view")
			return false
		}
	}
	return true
}

func isSandboxedMCPAppOrigin(origin string) bool {
	u, err := url.Parse(strings.TrimSpace(origin))
	if err != nil {
		return false
	}
	return strings.HasSuffix(strings.ToLower(u.Hostname()), ".dorothy.invalid")
}

func (m *SidebarManager) handleDidNavigate(viewID, currentURL string) {
	m.mu.Lock()
	panel := m.findPanelByViewIDLocked(viewID)
	if panel == nil {
		m.mu.Unlock()
		return
	}
	trimmedURL := strings.TrimSpace(currentURL)
	// Ignore transient initial about:blank emitted while a WebView is mounting
	// (initial mount, live local HTML refresh, or crash recovery remount).
	if panel.Status == ViewStatusMounting && (trimmedURL == "" || strings.EqualFold(trimmedURL, "about:blank")) {
		m.mu.Unlock()
		return
	}
	if panel.Binding.Revoked {
		if trimmedURL != "" {
			panel.CurrentURL = currentURL
		}
		m.mu.Unlock()
		m.notifyInvalidate()
		return
	}
	prevURL := strings.TrimSpace(panel.CurrentURL)
	panel.CurrentURL = currentURL
	appID := panel.Descriptor.AppID
	norm, ok := NormalizeOrigin(currentURL)
	if !ok {
		// Navigated to an opaque origin (e.g. about:blank / data:) -> revoke channel!
		m.bumpEpochAndClearSelectionLocked(panel, "", true)
		epoch := panel.Binding.NavEpoch
		m.mu.Unlock()
		m.emitLifecycle("origin_changed", viewID, appID, epoch)
		m.notifyInvalidate()
		return
	}
	lifecycleEv := ""
	if norm != panel.Binding.Origin {
		// Origin changed! Immediately increment NavEpoch, revoke old token &
		// selection, and strip previously granted actions/objects (V2-07).
		m.bumpEpochAndClearSelectionLocked(panel, norm, true)
		lifecycleEv = "origin_changed"
	} else if panel.Status != ViewStatusMounting && trimmedURL != "" && trimmedURL != prevURL {
		// Same-origin post-mount navigation invalidates prior selections and rotates
		// the channel epoch while preserving same-origin grants (webview.md §2.4).
		m.bumpEpochAndClearSelectionLocked(panel, norm, false)
		lifecycleEv = "navigate"
	}
	epoch := panel.Binding.NavEpoch
	m.mu.Unlock()
	if lifecycleEv != "" {
		m.emitLifecycle(lifecycleEv, viewID, appID, epoch)
	}
	m.notifyInvalidate()
}

func (m *SidebarManager) handleDidFinishLoad(viewID string) {
	m.mu.Lock()
	panel := m.findPanelByViewIDLocked(viewID)
	if panel != nil {
		panel.loadFinished = true
		if !panel.Binding.Revoked && panel.Status != ViewStatusDegraded {
			panel.Status = ViewStatusReady
			panel.LastError = ""
		}
	}
	m.mu.Unlock()
	m.notifyInvalidate()
}

func (m *SidebarManager) handleDidFailLoad(viewID, reason string) {
	m.mu.Lock()
	panel := m.findPanelByViewIDLocked(viewID)
	if panel != nil && !panel.Binding.Revoked {
		panel.LastError = strings.TrimSpace(reason)
	}
	m.mu.Unlock()
	m.notifyInvalidate()
}

func (m *SidebarManager) handleRenderProcessGone(viewID, reason string) {
	m.mu.Lock()
	panel := m.findPanelByViewIDLocked(viewID)
	if panel == nil {
		m.mu.Unlock()
		return
	}
	appID := panel.Descriptor.AppID
	m.bumpEpochAndClearSelectionLocked(panel, panel.Binding.Origin, true)
	epoch := panel.Binding.NavEpoch
	panel.Status = ViewStatusDegraded
	if strings.TrimSpace(reason) == "" {
		reason = "WebView 渲染进程异常退出"
	}
	panel.DegradedReason = reason
	inst := panel.instance
	panel.instance = nil
	m.mu.Unlock()

	if inst != nil {
		inst.Destroy()
	}
	m.emitLifecycle("crash", viewID, appID, epoch)
	m.notifyInvalidate()
}

// --- Internal helpers (caller holds m.mu) ---

func (m *SidebarManager) findPanelByViewIDLocked(viewID string) *SideAppPanel {
	for _, p := range m.panels {
		if p.Binding.ViewID == viewID {
			return p
		}
	}
	return nil
}

func (m *SidebarManager) bumpEpochAndClearSelectionLocked(panel *SideAppPanel, newOrigin string, dropGrants bool) {
	panel.Binding.NavEpoch++
	panel.Binding.Origin = newOrigin
	if dropGrants {
		panel.Binding.ChannelToken = ""
		panel.Binding.Revoked = true
		panel.Binding.AllowedActions = nil
		panel.Binding.GrantedObjects = nil
	} else {
		panel.Binding.ChannelToken = generateChannelToken()
	}
	bindingCopy := panel.Binding.Clone()
	m.bindings[panel.Binding.ViewID] = &bindingCopy

	viewID := panel.Binding.ViewID
	panel.Selection = nil
	if m.activeSelection != nil && m.activeSelection.ViewID == viewID {
		m.activeSelection = nil
	}
	if m.pendingDraftQuote != nil && m.pendingDraftQuote.ViewID == viewID {
		m.pendingDraftQuote = nil
	}
	if m.observer != nil {
		m.observer.invalidateView(viewID, "epoch_changed")
	}
}

func (m *SidebarManager) revokeBindingLocked(panel *SideAppPanel) {
	panel.Binding.NavEpoch++
	panel.Binding.Revoked = true
	panel.Binding.ChannelToken = ""
	bindingCopy := panel.Binding.Clone()
	m.bindings[panel.Binding.ViewID] = &bindingCopy

	viewID := panel.Binding.ViewID
	panel.Selection = nil
	if m.activeSelection != nil && m.activeSelection.ViewID == viewID {
		m.activeSelection = nil
	}
	if m.observer != nil {
		m.observer.invalidateView(viewID, "view_revoked")
	}
}

func (m *SidebarManager) syncActiveSelectionLocked(panel *SideAppPanel) {
	if panel == nil || panel.Selection == nil {
		m.activeSelection = nil
		return
	}
	if panel.Selection.Validate(panel.Binding) != nil {
		panel.Selection = nil
		m.activeSelection = nil
		return
	}
	cp := *panel.Selection
	m.activeSelection = &cp
}

func (m *SidebarManager) recordAudit(viewID, appID string, epoch uint64, origin string, action ViewAction, objectID string, allowed bool, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recordAuditLocked(viewID, appID, epoch, origin, action, objectID, allowed, reason)
}

func (m *SidebarManager) recordAuditLocked(viewID, appID string, epoch uint64, origin string, action ViewAction, objectID string, allowed bool, reason string) {
	entry := ViewAuditEntry{
		Timestamp: m.nowLocked(),
		ViewID:    viewID,
		AppID:     appID,
		NavEpoch:  epoch,
		Origin:    origin,
		Action:    action,
		ObjectID:  objectID,
		Allowed:   allowed,
		Reason:    reason,
	}
	if len(m.auditLog) >= maxAuditEntries {
		m.auditLog = append(m.auditLog[1:], entry)
	} else {
		m.auditLog = append(m.auditLog, entry)
	}
}

func (m *SidebarManager) panelSnapshotLocked(p *SideAppPanel) SideAppSnapshot {
	var sel *ViewSelectionRef
	if p.Selection != nil {
		cp := *p.Selection
		sel = &cp
	}
	var nativeWV ui.NativeWebView
	if p.instance != nil && !p.instance.IsDestroyed() && p.Status != ViewStatusDegraded {
		nativeWV = p.instance.NativeView()
	}
	return SideAppSnapshot{
		AppID:           p.Descriptor.AppID,
		Title:           p.Descriptor.Title,
		Subtitle:        p.Descriptor.Subtitle,
		Trust:           p.Descriptor.Trust,
		ReadOnly:        p.Descriptor.ReadOnly,
		ViewID:          p.Binding.ViewID,
		NavEpoch:        p.Binding.NavEpoch,
		Origin:          p.Binding.Origin,
		CurrentURL:      p.CurrentURL,
		Status:          p.Status,
		DegradedReason:  p.DegradedReason,
		LastError:       p.LastError,
		Pinned:          m.isPinnedLocked(p.Descriptor.AppID),
		ActiveObjectID:  p.ActiveObjectID,
		LocalDraft:      p.LocalDraft,
		ScrollY:         p.ScrollY,
		Selection:       sel,
		RefreshCount:    p.RefreshCount,
		LastRefreshedAt: p.LastRefreshedAt,
		DetailSummary:   p.Descriptor.DetailSummary,
		NativeView:      nativeWV,
		GeneratedViewID: p.Descriptor.GeneratedViewID,
		SnapshotID:      p.Descriptor.SnapshotID,
		PresentationRev: p.Descriptor.PresentationRev,
		DeepViewCardKey: p.Descriptor.DeepViewCardKey,
		DataTrust:       p.Descriptor.DataTrust,
		ObservedAt:      p.Descriptor.ObservedAt,
		WorkspaceID:     p.Descriptor.WorkspaceID,
		ServerLabel:     p.Descriptor.ServerLabel,
		IsMCPApp:        p.Descriptor.IsMCPApp || isMCPAppSandboxOrigin(p.Binding.Origin),
	}
}

// Snapshot returns a thread-safe copy of the sidebar shell state.
func (m *SidebarManager) Snapshot() SidebarSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()

	snap := SidebarSnapshot{
		ActiveAppID:       m.activeAppID,
		NarrowShowingSide: m.narrowShowingSide,
		DrawerOpen:        m.drawerOpen,
		CatalogCollapsed:  m.catalogCollapsed,
		CatalogCount:      len(m.catalog),
		Pinned:            make([]PinnedAppEntry, len(m.pinned)),
		OpenTabs:          make([]SideAppSnapshot, 0, len(m.openOrder)),
	}
	if m.pendingCloseConfirm != nil {
		cp := *m.pendingCloseConfirm
		snap.PendingCloseConfirm = &cp
	}
	copy(snap.Pinned, m.pinned)
	if m.backend != nil {
		snap.BackendName = m.backend.Name()
		snap.BackendAvailable = m.backend.Available()
		snap.UnavailableReason = m.backend.UnavailableReason()
	}
	if m.activeSelection != nil {
		cp := *m.activeSelection
		snap.ActiveSelection = &cp
	}
	if m.pendingDraftQuote != nil {
		cp := *m.pendingDraftQuote
		snap.PendingDraftQuote = &cp
	}

	mounted, degraded := 0, 0
	for _, id := range m.openOrder {
		if p, ok := m.panels[id]; ok {
			ps := m.panelSnapshotLocked(p)
			if p.instance != nil && !p.instance.IsDestroyed() {
				mounted++
			}
			if p.Status == ViewStatusDegraded {
				degraded++
			}
			snap.OpenTabs = append(snap.OpenTabs, ps)
			if id == m.activeAppID {
				activeCopy := ps
				snap.ActivePanel = &activeCopy
			}
		}
	}
	snap.Metrics = SidebarMetrics{
		RefreshCount:  m.refreshCount,
		WakeCount:     m.wakeCount,
		OpenCount:     len(m.panels),
		PinnedCount:   len(m.pinned),
		MountedCount:  mounted,
		DegradedCount: degraded,
		AuditCount:    len(m.auditLog),
	}
	return snap
}

// Metrics returns current sidebar counters.
func (m *SidebarManager) Metrics() SidebarMetrics {
	return m.Snapshot().Metrics
}

// AuditLog returns a copy of the view-channel audit entries.
func (m *SidebarManager) AuditLog() []ViewAuditEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ViewAuditEntry, len(m.auditLog))
	copy(out, m.auditLog)
	return out
}

// WindowResizePlan computes whether opening or closing side panels should
// expand or restore the desktop host window width.
func (m *SidebarManager) PlanWindowExpand(curW, curH int) (int, int, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.expandedWindow || curW <= 0 || curW >= wideSplitBreakpoint {
		return 0, 0, false
	}
	m.expandedWindow = true
	m.preExpandWidth = curW
	m.preExpandHeight = curH
	newW := curW + sidePaneDefaultWidth
	if newW < WorkbenchExpandedWidth {
		newW = WorkbenchExpandedWidth
	}
	newH := curH
	if newH < WorkbenchExpandedHeight {
		newH = WorkbenchExpandedHeight
	}
	return newW, newH, true
}

func (m *SidebarManager) PlanWindowRestore() (int, int, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.expandedWindow || len(m.panels) > 0 {
		return 0, 0, false
	}
	m.expandedWindow = false
	w, h := m.preExpandWidth, m.preExpandHeight
	m.preExpandWidth, m.preExpandHeight = 0, 0
	if w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return w, h, true
}

// --- Side Navigation & Container UI Rendering ---

func (s *State) sanitizedViewProjectionLocked() ViewSnapshotProjection {
	return BuildSanitizedViewSnapshot(s.config, s.status, s.reminders, s.tasks, s.coreOffline, s.now())
}

func (s *State) renderSideAppContainer(c *ui.Context, colors palette, sb SidebarSnapshot, narrow bool, deferAction func(func())) {
	if sb.ActivePanel == nil {
		return
	}
	panel := *sb.ActivePanel
	proj := s.sanitizedViewProjectionLocked()
	dark := colors.Dark

	container := ui.Column(c.Key("side-app-container")).
		Fill().
		Background(colors.Canvas)
	if narrow && container.OverlayShortcut(0, ui.KeyEscape) {
		s.restoreChatScrollPending = true
		s.restoreComposerFocus = true
		if s.sidebar != nil {
			s.sidebar.BackToChat()
		}
	}
	container.Children(func() {
		// Unified Side App Header Bar
		ui.Row(c.Key("side-app-header")).
			FillWidth().
			Height(52).
			Background(colors.Canvas).
			BorderWidth(0, 0, 1, 0).
			BorderColor(colors.Line).
			Padding(0, 10, 0, 12).
			Gap(6).
			AlignItems(ui.Center).
			Shrink(0).
			Children(func() {
				if narrow {
					backBtn := uiButton(c, "side-back-chat", "返回对话", iconArrowLeft, btnGhost, colors, false)
					if backBtn.Clicked() {
						s.restoreChatScrollPending = true
						s.restoreComposerFocus = true
						if s.sidebar != nil {
							s.sidebar.BackToChat()
						}
					}
				}

				ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, panel.Title).
							Font(fontDisplay).
							FontSize(14).
							FontWeight(600).
							TextColor(colors.Text).
							MaxLines(1).
							Ellipsis("…")
						trustText := "系统 App"
						if strings.HasPrefix(panel.AppID, "sample-") {
							trustText = "系统样例"
						}
						trustBg := colors.AccentSoft
						trustFg := colors.Accent
						if IsDeepViewSideAppID(panel.AppID) {
							trustText = humanizeDeepViewTrust(panel.DataTrust)
							if panel.DataTrust != model.ViewTrustHostVerified {
								trustBg = colors.Surface2
								trustFg = colors.Text2
							}
						} else if panel.Trust == AppTrustExternal {
							trustText = "外部来源"
							trustBg = colors.Surface2
							trustFg = colors.Text2
						}
						ui.Box(c).Padding(1, 6).Radius(6).Background(trustBg).Shrink(0).Children(func() {
							ui.Text(c, trustText).FontSize(10.5).FontWeight(500).TextColor(trustFg).NoWrap()
						})
					})
					statusText := fmt.Sprintf("%s · epoch %d", panel.ViewID, panel.NavEpoch)
					if IsDeepViewSideAppID(panel.AppID) {
						obs := "—"
						if !panel.ObservedAt.IsZero() {
							obs = panel.ObservedAt.UTC().Format("2006-01-02 15:04 UTC")
						}
						statusText = fmt.Sprintf("%s · %s · v%d · %s", panel.GeneratedViewID, panel.SnapshotID, max(int64(1), panel.PresentationRev), obs)
					}
					if panel.Status == ViewStatusDegraded {
						statusText = "WebView 不可用 · 原生降级"
					}
					ui.Text(c, statusText).FontSize(11).TextColor(colors.Text3).MaxLines(1).Ellipsis("…")
				})

				pinLabel := "固定"
				if panel.Pinned {
					pinLabel = "已固定"
				}
				if uiIconButton(c, "side-pin", pinLabel, iconPin, iconBtnBar, colors, panel.Pinned).Clicked() {
					if s.sidebar != nil {
						s.sidebar.TogglePin(panel.AppID)
					}
				}

				// Static DeepUI cards have no verified refreshable data source (generated-views.md §6).
				showRefresh := !IsDeepViewSideAppID(panel.AppID) || panel.DataTrust == model.ViewTrustHostVerified
				if showRefresh && uiIconButton(c, "side-refresh", "刷新视图", iconRefresh, iconBtnBar, colors, false).Clicked() {
					if s.sidebar != nil {
						appID := panel.AppID
						deferAction(func() {
							_, _ = s.sidebar.RefreshApp(appID, proj, dark)
						})
					}
				}

				if uiIconButton(c, "side-close", "关闭侧边 App", iconX, iconBtnBar, colors, false).Clicked() {
					if s.sidebar != nil {
						appID := panel.AppID
						controls := s.windowControls
						if narrow && len(sb.OpenTabs) <= 1 {
							s.restoreChatScrollPending = true
							s.restoreComposerFocus = true
						}
						deferAction(func() {
							s.sidebar.CloseApp(appID)
							if controls != nil && controls.Resize != nil {
								if w, h, ok := s.sidebar.PlanWindowRestore(); ok {
									controls.Resize(w, h)
								}
							}
						})
					}
				}
			})

		// Shared Tab & Pin Strip (pinned shortcuts + open panels)
		if len(sb.OpenTabs) > 1 || len(sb.Pinned) > 0 {
			ui.Row(c.Key("side-app-tabs")).
				FillWidth().
				Padding(6, 12).
				Gap(6).
				Background(colors.Surface).
				BorderWidth(0, 0, 1, 0).
				BorderColor(colors.Line).
				Wrap().
				Shrink(0).
				Children(func() {
					shown := make(map[string]bool)
					for _, pin := range sb.Pinned {
						shown[pin.AppID] = true
						active := pin.AppID == panel.AppID
						pinID := pin.AppID
						if uiQChip(c, "side-tab-"+pinID, pin.Title, iconPin, active, colors).Clicked() {
							if s.sidebar != nil {
								deferAction(func() {
									_, _ = s.sidebar.SwitchApp(pinID, proj, dark)
								})
							}
						}
					}
					for _, tab := range sb.OpenTabs {
						if shown[tab.AppID] {
							continue
						}
						active := tab.AppID == panel.AppID
						tabID := tab.AppID
						if uiQChip(c, "side-tab-"+tabID, tab.Title, nil, active, colors).Clicked() {
							if s.sidebar != nil {
								deferAction(func() {
									_, _ = s.sidebar.SwitchApp(tabID, proj, dark)
								})
							}
						}
					}
				})
		}

		// Body: native WebView surface, degraded fallback, or offline container preview
		ui.Column(c.Key("side-app-body")).
			FillWidth().
			Grow(1).
			MinHeight(0).
			Children(func() {
				switch {
				case panel.Status == ViewStatusDegraded:
					s.renderSideDegradedFallback(c, colors, panel, proj)
				case panel.NativeView != nil:
					ui.WebView(c, panel.NativeView).FillWidth().Grow(1)
				default:
					s.renderSideSimulatedPreview(c, colors, panel, proj)
				}
			})
	})
}

func (s *State) renderSideDegradedFallback(c *ui.Context, colors palette, panel SideAppSnapshot, proj ViewSnapshotProjection) {
	ui.Scroll(c.Key("side-degraded-scroll")).Fill().Padding(16).Gap(12).Children(func() {
		ui.Column(c).
			FillWidth().
			Padding(14).
			Gap(8).
			Radius(12).
			Background(colors.DangerSoft).
			Border(1, colors.Danger.Alpha(0.24)).
			Children(func() {
				ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Icon(c, iconTriangleAlert).FontSize(16).TextColor(colors.Danger)
					ui.Text(c, "WebView 容器不可用 · 已安全降级").FontSize(13.5).FontWeight(600).TextColor(colors.Danger)
				})
				reason := panel.DegradedReason
				if reason == "" {
					reason = "当前平台缺少系统 WebView 运行时，主对话、提醒与 Core 后台运行不受影响。"
				}
				ui.Text(c, reason).FontSize(12.5).LineHeight(1.5).TextColor(colors.Text)
			})

		if panel.DetailSummary != "" {
			ui.Column(c).
				FillWidth().
				Padding(14).
				Gap(6).
				Radius(12).
				Background(colors.Surface).
				Border(1, colors.Line).
				Children(func() {
					ui.Text(c, "只读摘要（离线降级可读）").FontSize(13).FontWeight(600).TextColor(colors.Text)
					ui.Text(c, panel.DetailSummary).Font(fontMono).FontSize(11.5).LineHeight(1.5).TextColor(colors.Text2).Selectable()
					if uiButton(c, "degraded-back-chat", "返回对话继续", iconArrowLeft, btnPrimary, colors, false).Clicked() {
						s.restoreChatScrollPending = true
						s.restoreComposerFocus = true
						if s.sidebar != nil {
							s.sidebar.BackToChat()
						}
					}
				})
		}

		ui.Column(c).
			FillWidth().
			Padding(14).
			Gap(8).
			Radius(12).
			Background(colors.Surface).
			Border(1, colors.Line).
			Children(func() {
				ui.Text(c, "最小恢复入口与 CLI 诊断").FontSize(13).FontWeight(600).TextColor(colors.Text)
				ui.Text(c, fmt.Sprintf("Core 持续运行 · 活跃提醒：%d 条 · 队列待处理：%d 项", proj.ActiveReminder, proj.PendingQueue)).
					FontSize(12).TextColor(colors.Text2)
				ui.Text(c, fmt.Sprintf("当前底座：%s · 模型：%s（无模型亦可离线修复配置）", proj.HarnessKind, proj.Model)).
					FontSize(12).TextColor(colors.Text2)
				ui.Text(c, "本地 CLI 恢复命令：doro status · doro config get · doro config rollback --version <v> · doro reminder list").
					Font(fontMono).FontSize(11.5).TextColor(colors.Text2).Selectable()
				ui.Row(c).Gap(8).Wrap().Margin(4, 0, 0, 0).Children(func() {
					if uiButton(c, "degraded-open-settings", "打开原生设置", iconSettings, btnPrimary, colors, false).Clicked() {
						s.restoreChatScrollPending = true
						if s.sidebar != nil {
							s.sidebar.BackToChat()
						}
						s.activeOverlay = OverlaySettings
					}
					if uiButton(c, "degraded-open-reminders", "打开原生提醒", iconBell, btnGhost, colors, false).Clicked() {
						s.restoreChatScrollPending = true
						if s.sidebar != nil {
							s.sidebar.BackToChat()
						}
						s.activeOverlay = OverlayReminders
					}
				})
			})
	})
}

func (s *State) renderSideSimulatedPreview(c *ui.Context, colors palette, panel SideAppSnapshot, proj ViewSnapshotProjection) {
	ui.Scroll(c.Key("side-preview-scroll")).Fill().Padding(16).Gap(12).Children(func() {
		ui.Column(c).
			FillWidth().
			Padding(14).
			Gap(8).
			Radius(12).
			Background(colors.Surface).
			Border(1, colors.Line).
			Children(func() {
				ui.Text(c, panel.Subtitle).FontSize(12).TextColor(colors.Text2)
				ui.Text(c, fmt.Sprintf("来源：%s · 视图：%s · 代次：%d · 刷新：%d 次", panel.Origin, panel.ViewID, panel.NavEpoch, panel.RefreshCount)).
					Font(fontMono).FontSize(11).TextColor(colors.Text3)
				if panel.ActiveObjectID != "" {
					ui.Text(c, "当前对象："+panel.ActiveObjectID).FontSize(12).FontWeight(500).TextColor(colors.Accent)
				}
				if panel.Selection != nil {
					uiSelectionAccentRow(c, "side-preview-selection", colors, func() {
						ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
							selText := strings.TrimSpace(panel.Selection.TextPreview)
							if selText == "" {
								selText = strings.TrimSpace(panel.Selection.ObjectID)
							}
							ui.Text(c, selText).FontSize(12).TextColor(colors.OnAccentSoft).MaxLines(2).Ellipsis("…").Grow(1).MinWidth(0)
							uiSelectionReferencedBadge(c, panel.Selection.RangeLabel, colors)
						})
					})
				}
				if panel.LocalDraft != "" {
					ui.Text(c, "面板草稿："+panel.LocalDraft).FontSize(12).TextColor(colors.Text2)
				}
			})

		switch panel.AppID {
		case SystemAppSettingsID:
			ui.Column(c).FillWidth().Padding(14).Gap(6).Radius(12).Background(colors.Surface).Border(1, colors.Line).Children(func() {
				ui.Text(c, "设置（系统 WebView App）").FontSize(13).FontWeight(600).TextColor(colors.Text)
				ui.Text(c, fmt.Sprintf("主题：%s · 字号：%dpx · 字体：%s", proj.Theme, proj.FontSize, proj.FontFamily)).FontSize(12.5).TextColor(colors.Text2)
				ui.Text(c, fmt.Sprintf("底座：%s · 模型：%s", proj.HarnessKind, proj.Model)).FontSize(12.5).TextColor(colors.Text2)
				if s.lastConfigChange != nil {
					ui.Text(c, fmt.Sprintf("最近变更：v%d · 来源 %s · 生效时机 %s", s.lastConfigChange.Version, s.lastConfigChange.Source, s.lastConfigChange.Effective)).FontSize(11.5).TextColor(colors.Text3)
				}
			})
		case SystemAppMemoryID:
			ui.Column(c).FillWidth().Padding(14).Gap(6).Radius(12).Background(colors.Surface).Border(1, colors.Line).Children(func() {
				ui.Text(c, "记忆（系统 WebView App）").FontSize(13).FontWeight(600).TextColor(colors.Text)
				ui.Text(c, fmt.Sprintf("活跃约定：%d 条 · 活跃认知：%d 条 · 存储版本 v%d", len(s.activeAgreementsLocked()), len(s.activeCognitionsLocked()), s.dream.CognitionStoreVersion)).FontSize(12.5).TextColor(colors.Text2)
			})
		case SystemAppScheduleID:
			ui.Column(c).FillWidth().Padding(14).Gap(6).Radius(12).Background(colors.Surface).Border(1, colors.Line).Children(func() {
				ui.Text(c, "日程与反射（系统 WebView App）").FontSize(13).FontWeight(600).TextColor(colors.Text)
				ui.Text(c, fmt.Sprintf("活跃提醒：%d 条 · 持久反射：%d 条", proj.ActiveReminder, len(s.reflexRules))).FontSize(12.5).TextColor(colors.Text2)
			})
		case SystemAppBoardID:
			ui.Column(c).FillWidth().Padding(14).Gap(8).Radius(12).Background(colors.Surface).Border(1, colors.Line).Children(func() {
				ui.Text(c, "任务看板（系统 WebView App）").FontSize(13).FontWeight(600).TextColor(colors.Text)
				for _, task := range proj.Tasks {
					tItem := task
					ui.Row(c.Key("sys-board-task-"+tItem.ID)).FillWidth().Padding(8, 10).Radius(8).Background(colors.Surface2).Justify(ui.SpaceBetween).Children(func() {
						ui.Text(c, tItem.Title).FontSize(12.5).TextColor(colors.Text)
						ui.Text(c, tItem.Status).FontSize(11).TextColor(colors.Text3)
					})
				}
			})
		case SampleAppSettingsID:
			ui.Column(c).FillWidth().Padding(14).Gap(6).Radius(12).Background(colors.Surface).Border(1, colors.Line).Children(func() {
				ui.Text(c, "设置快照（脱敏只读样例）").FontSize(13).FontWeight(600).TextColor(colors.Text)
				ui.Text(c, fmt.Sprintf("主题：%s · 字号：%dpx · 字体：%s", proj.Theme, proj.FontSize, proj.FontFamily)).FontSize(12.5).TextColor(colors.Text2)
				ui.Text(c, fmt.Sprintf("底座：%s · 模型：%s", proj.HarnessKind, proj.Model)).FontSize(12.5).TextColor(colors.Text2)
			})
		case SampleAppBoardID:
			ui.Column(c).FillWidth().Padding(14).Gap(8).Radius(12).Background(colors.Surface).Border(1, colors.Line).Children(func() {
				ui.Text(c, "任务看板样例").FontSize(13).FontWeight(600).TextColor(colors.Text)
				for _, task := range proj.Tasks {
					tItem := task
					selected := panel.ActiveObjectID == tItem.ID
					rowBg := colors.Surface2
					if selected {
						rowBg = colors.AccentSoft
					}
					card := ui.ButtonBase(c.Key("board-task-"+tItem.ID)).
						FillWidth().
						Padding(10, 12).
						Radius(10).
						Background(rowBg).
						Border(1, colors.Line).
						Cursor(ui.CursorPointer)
					card.Children(func() {
						ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
							ui.Text(c, tItem.Title).FontSize(12.5).FontWeight(500).TextColor(colors.Text)
							ui.Text(c, tItem.Status).FontSize(11).TextColor(colors.Text3)
						})
					})
					if card.Clicked() && s.sidebar != nil {
						_, _ = s.sidebar.SetPanelSelection(SampleAppBoardID, tItem.ID, tItem.Title, "卡片 "+tItem.ID)
					}
				}
			})
		case SampleAppExternalID:
			ui.Column(c).FillWidth().Padding(14).Gap(8).Radius(12).Background(colors.Surface).Border(1, colors.Line).Children(func() {
				ui.Text(c, "外部页面沙箱预览").FontSize(13).FontWeight(600).TextColor(colors.Text)
				ui.Text(c, "外部页默认无系统特权，不能写主队列、冒充主人或读取全局 IPC 凭据。").FontSize(12).LineHeight(1.5).TextColor(colors.Text2)
				if uiButton(c, "external-quote-sample", "引用样例片段到草稿", iconArrowUpRight, btnGhost, colors, false).Clicked() && s.sidebar != nil {
					if _, err := s.sidebar.SetPanelSelection(SampleAppExternalID, "doc:sample-article", "第二段：导航换源或关闭视图后，旧视图通道立即失效。", "段落 2"); err == nil {
						s.sidebar.AttachActiveSelectionToDraft()
					}
				}
			})
		default:
			if panel.DetailSummary != "" {
				heading := "只读详情摘要"
				if IsDeepViewSideAppID(panel.AppID) {
					heading = "交互式生成视图（离线模拟预览）"
				}
				ui.Column(c).FillWidth().Padding(14).Gap(6).Radius(12).Background(colors.Surface).Border(1, colors.Line).Children(func() {
					ui.Text(c, heading).FontSize(13).FontWeight(600).TextColor(colors.Text)
					ui.Text(c, panel.DetailSummary).FontSize(12.5).LineHeight(1.5).TextColor(colors.Text2).Selectable()
				})
			}
		}
	})
}

func (s *State) renderAppsDrawerPopover(c *ui.Context, colors palette, sb SidebarSnapshot, deferAction func(func())) {
	if !sb.DrawerOpen || s.sidebar == nil {
		return
	}
	proj := s.sanitizedViewProjectionLocked()
	dark := colors.Dark
	catalog := s.sidebar.Catalog()

	scrim := ui.Box(c.Key("apps-drawer-scrim")).
		Absolute().
		Top(TopBarHeight).
		Right(0).
		Bottom(0).
		Left(0).
		Background(colors.Scrim).
		OnClick(func() {
			s.sidebar.SetDrawerOpen(false)
		})
	if scrim.OverlayShortcut(0, ui.KeyEscape) {
		s.sidebar.SetDrawerOpen(false)
		return
	}

	ui.Column(c.Key("apps-drawer-card")).
		Absolute().
		Top(TopBarHeight+6).
		Right(12).
		Width(272).
		Padding(12).
		Gap(8).
		Radius(14).
		Background(colors.Surface).
		Border(1, colors.LineStrong).
		Shadow(0, 8, 24, 0, colors.ShadowPop).
		Children(func() {
			ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "侧边 App").FontSize(13).FontWeight(600).TextColor(colors.Text)
				status := "降级"
				if sb.BackendAvailable {
					status = "就绪"
				}
				ui.Text(c, status).FontSize(11).TextColor(colors.Text3)
			})
			if sb.ActivePanel != nil && !sb.NarrowShowingSide {
				activeTitle := sb.ActivePanel.Title
				retBtn := ui.ButtonBase(c.Key("drawer-return-active")).
					FillWidth().
					Padding(8, 10).
					Radius(9).
					Background(colors.AccentSoft).
					Cursor(ui.CursorPointer)
				retBtn.Children(func() {
					ui.Text(c, "回到已打开面板 · "+activeTitle).FontSize(12).FontWeight(500).TextColor(colors.Accent).MaxLines(1).Ellipsis("…")
				})
				if retBtn.Clicked() {
					s.sidebar.ShowSidePane()
				}
			}
			inCatalog := make(map[string]bool, len(catalog))
			for _, item := range catalog {
				inCatalog[item.AppID] = true
			}
			for _, openTab := range sb.OpenTabs {
				if inCatalog[openTab.AppID] {
					continue
				}
				tab := openTab
				row := ui.ButtonBase(c.Key("drawer-open-live-"+tab.AppID)).
					FillWidth().
					Padding(8, 10).
					Radius(9).
					Background(colors.Surface2).
					Cursor(ui.CursorPointer)
				if row.Hovered() {
					row.Background(colors.AccentSoft)
				}
				row.Children(func() {
					ui.Column(c).FillWidth().Gap(2).Children(func() {
						ui.Text(c, tab.Title).FontSize(12.5).FontWeight(500).TextColor(colors.Text)
						ui.Text(c, tab.Subtitle).FontSize(11).TextColor(colors.Text2).MaxLines(1).Ellipsis("…")
					})
				})
				if row.Clicked() {
					appID := tab.AppID
					deferAction(func() {
						_, _ = s.sidebar.SwitchApp(appID, proj, dark)
					})
				}
			}
			for _, item := range catalog {
				desc := item
				row := ui.ButtonBase(c.Key("drawer-open-"+desc.AppID)).
					FillWidth().
					Padding(8, 10).
					Radius(9).
					Background(colors.Surface2).
					Cursor(ui.CursorPointer)
				if row.Hovered() {
					row.Background(colors.AccentSoft)
				}
				row.Children(func() {
					ui.Column(c).FillWidth().Gap(2).Children(func() {
						ui.Text(c, desc.Title).FontSize(12.5).FontWeight(500).TextColor(colors.Text)
						ui.Text(c, desc.Subtitle).FontSize(11).TextColor(colors.Text2).MaxLines(1).Ellipsis("…")
					})
				})
				if row.Clicked() {
					appID := desc.AppID
					if !sb.BackendAvailable {
						s.sidebar.SetDrawerOpen(false)
						switch appID {
						case SystemAppMemoryID:
							s.activeOverlay = OverlayMemory
							continue
						case SystemAppScheduleID:
							s.activeOverlay = OverlayReminders
							continue
						case SystemAppSettingsID:
							s.activeOverlay = OverlaySettings
							s.settingsSaved = ""
							continue
						}
					}
					controls := s.windowControls
					deferAction(func() {
						if controls != nil && controls.Size != nil && controls.Resize != nil {
							curW, curH := controls.Size()
							if newW, newH, ok := s.sidebar.PlanWindowExpand(curW, curH); ok {
								controls.Resize(newW, newH)
							}
						}
						if _, isSys := LookupSystemAppSpec(appID); isSys {
							_, _ = s.OpenSystemApp(appID)
							return
						}
						_, _ = s.sidebar.OpenApp(appID, proj, dark)
					})
				}
			}
		})
}

func (s *State) renderSideSelectionBar(c *ui.Context, colors palette, sb SidebarSnapshot) {
	ref := sb.PendingDraftQuote
	isDraftQuote := ref != nil
	if ref == nil {
		ref = sb.ActiveSelection
	}
	if ref == nil {
		return
	}

	label := fmt.Sprintf("选区 · %s", ref.SourceLabel)
	if isDraftQuote {
		label = fmt.Sprintf("已引用 · %s", ref.SourceLabel)
	}
	if ref.ObjectID != "" {
		label += " · " + ref.ObjectID
	}

	ui.Row(c.Key("side-selection-bar")).
		FillWidth().
		AlignItems(ui.Center).
		Justify(ui.SpaceBetween).
		Gap(6).
		Padding(6, 10).
		Radius(9).
		Background(colors.AccentSoft).
		Border(1, colors.Accent.Alpha(0.22)).
		Children(func() {
			ui.Text(c, label).FontSize(11.5).FontWeight(500).TextColor(colors.Accent).MaxLines(1).Ellipsis("…").Grow(1).MinWidth(0)
			if !isDraftQuote {
				if uiButton(c, "sel-attach-draft", "引用选区", nil, btnGhost, colors, false).Clicked() && s.sidebar != nil {
					s.sidebar.AttachActiveSelectionToDraft()
				}
			}
			if uiIconButton(c, "sel-dismiss", "移除选区引用", iconX, iconBtnSmall, colors, false).Clicked() && s.sidebar != nil {
				if isDraftQuote {
					s.sidebar.ClearPendingDraftQuote()
				} else {
					s.sidebar.DismissActiveSelection()
				}
			}
		})
}

// RenderSideAppPNG renders a single offline frame of Dorothy with a side App
// opened (supporting wide split-pane, narrow single-column, and degraded
// fallback verification via mygo's pure-Go ui.Render).
func RenderSideAppPNG(snap model.StateSnapshot, appID string, backend WebViewBackend, width, height int, outPath string) error {
	if width <= 0 {
		width = WorkbenchExpandedWidth
	}
	if height <= 0 {
		height = WorkbenchExpandedHeight
	}
	if outPath == "" {
		return errors.New("outPath is required")
	}

	st := NewStateFromSnapshot(snap, OverlayNone)
	if backend != nil {
		st.SetWebViewBackend(backend)
	}
	if strings.TrimSpace(appID) != "" {
		if _, err := st.OpenSideApp(appID); err != nil {
			return fmt.Errorf("open side app %q: %w", appID, err)
		}
	}

	img := ui.Render(st.Render, width, height, 1)
	st.Shutdown()

	if dir := filepath.Dir(outPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create output directory %q: %w", dir, err)
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return fmt.Errorf("encode side app PNG: %w", err)
	}
	if err := os.WriteFile(outPath, buf.Bytes(), 0o644); err != nil {
		return fmt.Errorf("write side app PNG %q: %w", outPath, err)
	}
	return nil
}
