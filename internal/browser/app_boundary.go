package browser

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"dorothy/internal/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Sentinel errors enforcing the Browser App vs independent managed browser boundary (P4-04, V4-04).
var (
	ErrMasterInControl        = errors.New("browser: master currently holds input control")
	ErrControlVersionConflict = errors.New("browser: stale control version")
	ErrTabMismatch            = errors.New("browser: target tab is no longer active")
	ErrOriginMismatch         = errors.New("browser: page origin changed from expected origin")
	ErrViewUnbound            = errors.New("browser: side view is not bound to target tab")
	ErrActionOutcomeUnknown   = errors.New("browser: side-effecting action disconnected; outcome unknown and readback required before retry")
	ErrDuplicateSideEffect    = errors.New("browser: side-effecting request_id already confirmed; replay rejected")
	ErrReadbackRequired       = errors.New("browser: unverified post-disconnect side effect on tab; run snapshot/tabs readback first")
	ErrTabNotFound            = errors.New("browser: managed tab not found")
)

// BrowserControllerRole identifies who currently holds interactive control over a managed tab.
type BrowserControllerRole string

const (
	ControllerDot    BrowserControllerRole = "dot"
	ControllerMaster BrowserControllerRole = "master"
)

// SideEffectStatus tracks the deterministic lifecycle of non-idempotent browser writes (V4-04).
type SideEffectStatus string

const (
	SideEffectInFlight       SideEffectStatus = "in_flight"
	SideEffectConfirmed      SideEffectStatus = "confirmed"
	SideEffectOutcomeUnknown SideEffectStatus = "outcome_unknown_needs_readback"
	SideEffectFailed         SideEffectStatus = "failed"
)

// ManagedTabState tracks an explicit managed browser tab, its linked side view (if any),
// active controller, monotonic ControlVersion, and post-disconnect readback latch.
type ManagedTabState struct {
	TabID                   string                `json:"tab_id"`
	Index                   int                   `json:"index"`
	URL                     string                `json:"url,omitempty"`
	Origin                  string                `json:"origin,omitempty"`
	Title                   string                `json:"title,omitempty"`
	Active                  bool                  `json:"active"`
	BoundViewID             string                `json:"bound_view_id,omitempty"`
	Controller              BrowserControllerRole `json:"controller"`
	ControlVersion          uint64                `json:"control_version"`
	NavEpoch                uint64                `json:"nav_epoch"`
	TakeoverReason          string                `json:"takeover_reason,omitempty"`
	PendingUnknownRequestID string                `json:"pending_unknown_request_id,omitempty"`
	LastReadbackAt          *time.Time            `json:"last_readback_at,omitempty"`
	UpdatedAt               time.Time             `json:"updated_at"`
}

// PendingSideEffectRecord records every side-effecting browser action (e.g. form submit, click,
// navigate, eval) so disconnects never trigger silent replays on reconnect (V4-04).
type PendingSideEffectRecord struct {
	RequestID      string           `json:"request_id"`
	Action         string           `json:"action"`
	TabID          string           `json:"tab_id"`
	Origin         string           `json:"origin,omitempty"`
	ControlVersion uint64           `json:"control_version"`
	Submit         bool             `json:"submit,omitempty"`
	Status         SideEffectStatus `json:"status"`
	Error          string           `json:"error,omitempty"`
	CreatedAt      time.Time        `json:"created_at"`
	UpdatedAt      time.Time        `json:"updated_at"`
}

// BrowserProfileIsolation verifies that Dorothy's managed Playwright profile is isolated
// from both the user's personal browser profile and the desktop WebView storage directory (D33, V4-04).
type BrowserProfileIsolation struct {
	ManagedProfileDir        string `json:"managed_profile_dir"`
	WebViewUserDataDir       string `json:"webview_user_data_dir"`
	ScreenshotsDir           string `json:"screenshots_dir"`
	IsolatedFromUserBrowser  bool   `json:"isolated_from_user_browser"`
	IsolatedFromWebViewStore bool   `json:"isolated_from_webview_store"`
	SharedCredentialsAllowed bool   `json:"shared_credentials_allowed"`
	UserBrowserTouched       bool   `json:"user_browser_touched"`
}

type browserBoundaryState struct {
	tabs        map[string]*ManagedTabState
	activeTabID string
	sideEffects map[string]*PendingSideEffectRecord
	nextReqSeq  uint64
}

func newBrowserBoundaryState(now time.Time) browserBoundaryState {
	t0 := &ManagedTabState{
		TabID:          "tab-0",
		Index:          0,
		Active:         true,
		Controller:     ControllerDot,
		ControlVersion: 1,
		NavEpoch:       1,
		UpdatedAt:      now.UTC(),
	}
	return browserBoundaryState{
		tabs:        map[string]*ManagedTabState{"tab-0": t0},
		activeTabID: "tab-0",
		sideEffects: make(map[string]*PendingSideEffectRecord),
	}
}

// NewManagerWithTransport creates a Manager whose Playwright MCP connection uses transportFactory
// (e.g. mcp.NewInMemoryTransports for deterministic D158 automated testing).
func NewManagerWithTransport(opts ManagerOptions, transportFactory func(ctx context.Context) (mcp.Transport, error)) *Manager {
	m := NewManager(opts)
	if transportFactory != nil {
		m.connectFn = func(ctx context.Context) (mcpSession, error) {
			tr, err := transportFactory(ctx)
			if err != nil {
				return nil, err
			}
			client := mcp.NewClient(&mcp.Implementation{Name: "dorothy-browser-test", Version: "1.0.0"}, nil)
			return client.Connect(ctx, tr, nil)
		}
	}
	return m
}

func (m *Manager) ensureBoundaryInitLocked() {
	if m.boundary.tabs == nil {
		m.boundary = newBrowserBoundaryState(m.nowFn())
	}
}

// isMutatingBrowserAction classifies browser actions that may trigger external side effects
// (form submissions, clicks, key presses, navigations, script evals, session close) vs pure readback queries.
func isMutatingBrowserAction(action string) bool {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "navigate", "click", "type", "press_key", "press-key", "eval", "back", "close":
		return true
	default:
		return false
	}
}

func isReadbackBrowserAction(action string) bool {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "snapshot", "tabs":
		return true
	default:
		return false
	}
}

// isMasterGuardedBrowserAction returns true for any action that mutates browser state or
// captures live page DOM/pixels (snapshot, screenshot), so Dot cannot read or modify a tab
// while master holds control (e.g. entering passwords or credentials).
func isMasterGuardedBrowserAction(action string) bool {
	if isMutatingBrowserAction(action) {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "snapshot", "screenshot":
		return true
	default:
		return false
	}
}

// ProfileDir returns the isolated persistent Chrome profile directory owned by Dorothy Core.
func (m *Manager) ProfileDir() string {
	return m.profileDir
}

// ProfileIsolationReport inspects and certifies profile/session isolation between Dorothy's
// managed Playwright browser, the desktop WebView user-data store, and the user's personal browser (D33, V4-04).
func (m *Manager) ProfileIsolationReport(webviewDataDir string) BrowserProfileIsolation {
	managed := cleanAbsPath(m.profileDir)
	wvDir := cleanAbsPath(webviewDataDir)
	if wvDir == "" {
		wvDir = cleanAbsPath(filepath.Join(m.dataDir, "mygo-userdata"))
	}

	isolatedFromWebView := !pathsOverlap(managed, wvDir)
	isolatedFromUser := true
	for _, userProfile := range knownUserPersonalBrowserDirs() {
		if pathsOverlap(managed, userProfile) {
			isolatedFromUser = false
			break
		}
	}

	return BrowserProfileIsolation{
		ManagedProfileDir:        managed,
		WebViewUserDataDir:       wvDir,
		ScreenshotsDir:           cleanAbsPath(m.screenshotsDir),
		IsolatedFromUserBrowser:  isolatedFromUser,
		IsolatedFromWebViewStore: isolatedFromWebView,
		SharedCredentialsAllowed: false,
		UserBrowserTouched:       false,
	}
}

// ActiveTab returns a snapshot of the currently active managed browser tab.
func (m *Manager) ActiveTab() (ManagedTabState, bool) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.ensureBoundaryInitLocked()
	t, ok := m.boundary.tabs[m.boundary.activeTabID]
	if !ok || t == nil {
		return ManagedTabState{}, false
	}
	return cloneManagedTab(*t), true
}

// ListManagedTabs returns all tracked managed tabs ordered by index then TabID.
func (m *Manager) ListManagedTabs() []ManagedTabState {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.ensureBoundaryInitLocked()
	out := make([]ManagedTabState, 0, len(m.boundary.tabs))
	for _, t := range m.boundary.tabs {
		if t != nil {
			out = append(out, cloneManagedTab(*t))
		}
	}
	slices.SortFunc(out, func(a, b ManagedTabState) int {
		if c := cmp.Compare(a.Index, b.Index); c != 0 {
			return c
		}
		return cmp.Compare(a.TabID, b.TabID)
	})
	return out
}

// SideEffectRecord returns the durable-in-session record for a given RequestID.
func (m *Manager) SideEffectRecord(requestID string) (PendingSideEffectRecord, bool) {
	id := strings.TrimSpace(requestID)
	if id == "" {
		return PendingSideEffectRecord{}, false
	}
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	if m.boundary.sideEffects == nil {
		return PendingSideEffectRecord{}, false
	}
	rec, ok := m.boundary.sideEffects[id]
	if !ok || rec == nil {
		return PendingSideEffectRecord{}, false
	}
	return *rec, true
}

// TakeoverControl atomically switches tab control to master and increments ControlVersion
// so any in-flight or queued Dot automation targeting the prior version is immediately rejected (V4-04).
// Does NOT acquire opMu so master takeover is never blocked by a slow agent MCP call.
func (m *Manager) TakeoverControl(tabID, reason string) (ManagedTabState, error) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.ensureBoundaryInitLocked()
	t, err := m.resolveTabLocked(tabID)
	if err != nil {
		return ManagedTabState{}, err
	}
	t.Controller = ControllerMaster
	t.ControlVersion++
	t.TakeoverReason = strings.TrimSpace(reason)
	t.UpdatedAt = m.nowFn().UTC()
	return cloneManagedTab(*t), nil
}

// SwitchActiveTab records a tab switch (e.g. master switching to another tab in the browser),
// bumping ControlVersion on both the previous active tab and the newly active tab so old Dot
// actions can never land on the new tab (V4-04).
func (m *Manager) SwitchActiveTab(tabID, pageURL, title string) (ManagedTabState, error) {
	id := strings.TrimSpace(tabID)
	if id == "" {
		return ManagedTabState{}, errors.New("browser: tab_id is required to switch tab")
	}
	now := m.nowFn().UTC()
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.ensureBoundaryInitLocked()

	if prev := m.boundary.tabs[m.boundary.activeTabID]; prev != nil && prev.TabID != id {
		prev.Active = false
		prev.ControlVersion++
		prev.UpdatedAt = now
	}

	next, exists := m.boundary.tabs[id]
	if !exists {
		next = &ManagedTabState{
			TabID:          id,
			Index:          parseTabIndex(id, len(m.boundary.tabs)),
			Controller:     ControllerMaster,
			ControlVersion: 1,
			NavEpoch:       1,
		}
		m.boundary.tabs[id] = next
	} else {
		next.ControlVersion++
	}
	next.Active = true
	if trimmedURL := strings.TrimSpace(pageURL); trimmedURL != "" {
		if next.URL != "" && next.URL != trimmedURL {
			next.NavEpoch++
		}
		next.URL = trimmedURL
		next.Origin = normalizeBrowserOrigin(trimmedURL)
		m.lastURL = trimmedURL
	}
	if trimmedTitle := strings.TrimSpace(title); trimmedTitle != "" {
		next.Title = trimmedTitle
		m.lastTitle = trimmedTitle
	}
	next.UpdatedAt = now
	m.boundary.activeTabID = id
	return cloneManagedTab(*next), nil
}

// ReleaseControl hands control of tabID back to Dot, bumping ControlVersion and NavEpoch.
// When refreshSnapshot is true and the managed Playwright session is connected, it runs an
// on-demand read-only snapshot first so Dot observes the latest post-takeover state before acting.
func (m *Manager) ReleaseControl(ctx context.Context, tabID string, refreshSnapshot bool) (ManagedTabState, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	// Pin concrete TabID and initial ControlVersion before any snapshot RPC so concurrent
	// TakeoverControl or SwitchActiveTab cannot be silently overwritten back to ControllerDot.
	m.stateMu.Lock()
	m.ensureBoundaryInitLocked()
	initialTab, err := m.resolveTabLocked(tabID)
	if err != nil {
		m.stateMu.Unlock()
		return ManagedTabState{}, "", err
	}
	pinnedTabID := initialTab.TabID
	pinnedVersion := initialTab.ControlVersion
	m.stateMu.Unlock()

	var snapContent string
	if refreshSnapshot && m.Connected() {
		snapResp, err := m.Execute(ctx, model.BrowserActionRequest{
			Action:           "snapshot",
			TabID:            pinnedTabID,
			ExpectedVersion:  pinnedVersion,
			CallerController: string(ControllerMaster),
		})
		if err != nil {
			return ManagedTabState{}, "", fmt.Errorf("release control readback snapshot: %w", err)
		}
		snapContent = snapResp.Content
	}

	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.ensureBoundaryInitLocked()
	t, err := m.resolveTabLocked(pinnedTabID)
	if err != nil {
		return ManagedTabState{}, "", err
	}
	if t.ControlVersion != pinnedVersion {
		return cloneManagedTab(*t), "", fmt.Errorf("%w: control version changed from %d to %d during control handback", ErrControlVersionConflict, pinnedVersion, t.ControlVersion)
	}
	t.Controller = ControllerDot
	t.ControlVersion++
	t.NavEpoch++
	t.TakeoverReason = ""
	t.UpdatedAt = m.nowFn().UTC()
	return cloneManagedTab(*t), snapContent, nil
}

// BindSideView associates a sidebar Browser App ViewID with a managed tab without merging
// their lifecycle or storage profiles (D76, V4-04).
func (m *Manager) BindSideView(tabID, viewID string) (ManagedTabState, error) {
	vid := strings.TrimSpace(viewID)
	if vid == "" {
		return ManagedTabState{}, errors.New("browser: view_id is required")
	}
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.ensureBoundaryInitLocked()
	t, err := m.resolveTabLocked(tabID)
	if err != nil {
		return ManagedTabState{}, err
	}
	t.BoundViewID = vid
	t.UpdatedAt = m.nowFn().UTC()
	return cloneManagedTab(*t), nil
}

// UnbindSideView detaches a closed sidebar Browser App ViewID from any managed tabs.
// CRITICAL (V4-04): Closing the side view NEVER calls Manager.Close() and never closes
// the managed Playwright browser session or the user's personal browser!
func (m *Manager) UnbindSideView(viewID string) int {
	vid := strings.TrimSpace(viewID)
	if vid == "" {
		return 0
	}
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.ensureBoundaryInitLocked()
	unbound := 0
	now := m.nowFn().UTC()
	for _, t := range m.boundary.tabs {
		if t != nil && t.BoundViewID == vid {
			t.BoundViewID = ""
			t.UpdatedAt = now
			unbound++
		}
	}
	return unbound
}

// precheckBoundaryAction enforces tab identity, control ownership, optimistic control version,
// origin matching, view binding, and disconnect no-replay guards right before dispatching an MCP tool.
func (m *Manager) precheckBoundaryAction(action string, req model.BrowserActionRequest) (ManagedTabState, string, model.BrowserActionResponse, error) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.ensureBoundaryInitLocked()

	active := m.boundary.tabs[m.boundary.activeTabID]
	if active == nil {
		active = &ManagedTabState{
			TabID:          "tab-0",
			Index:          0,
			Active:         true,
			Controller:     ControllerDot,
			ControlVersion: 1,
			NavEpoch:       1,
			UpdatedAt:      m.nowFn().UTC(),
		}
		m.boundary.tabs["tab-0"] = active
		m.boundary.activeTabID = "tab-0"
	}

	makeFail := func(code string, unknown, needsReadback bool) model.BrowserActionResponse {
		return model.BrowserActionResponse{
			OK:             false,
			Action:         action,
			URL:            active.URL,
			Title:          active.Title,
			TabID:          active.TabID,
			Origin:         active.Origin,
			Controller:     string(active.Controller),
			ControlVersion: active.ControlVersion,
			NavEpoch:       active.NavEpoch,
			OutcomeUnknown: unknown,
			NeedsReadback:  needsReadback,
			ErrorCode:      code,
		}
	}

	// Enforce explicit ViewID binding if supplied (including rejecting stale/closed views after unbind).
	if vid := strings.TrimSpace(req.ViewID); vid != "" && active.BoundViewID != vid {
		return cloneManagedTab(*active), "", makeFail("view_unbound", false, false),
			fmt.Errorf("%w: active tab %s is bound to view %q, not %q", ErrViewUnbound, active.TabID, active.BoundViewID, vid)
	}

	// Enforce explicit TabID matching active tab (except `tabs` list which inspects all tabs).
	if reqTab := strings.TrimSpace(req.TabID); reqTab != "" && action != "tabs" && reqTab != active.TabID {
		return cloneManagedTab(*active), "", makeFail("tab_mismatch", false, false),
			fmt.Errorf("%w: requested tab %q but active tab is %q", ErrTabMismatch, reqTab, active.TabID)
	}

	// Enforce optimistic ControlVersion if supplied.
	if req.ExpectedVersion > 0 && req.ExpectedVersion != active.ControlVersion {
		return cloneManagedTab(*active), "", makeFail("control_version_conflict", false, false),
			fmt.Errorf("%w: expected version %d, current version is %d (controller=%s)", ErrControlVersionConflict, req.ExpectedVersion, active.ControlVersion, active.Controller)
	}

	// Enforce explicit ExpectedOrigin if supplied.
	if expOrig := strings.TrimSpace(req.ExpectedOrigin); expOrig != "" {
		normExp := normalizeBrowserOrigin(expOrig)
		if normExp == "" || active.Origin == "" || normExp != active.Origin {
			return cloneManagedTab(*active), "", makeFail("origin_mismatch", false, false),
				fmt.Errorf("%w: expected origin %q, current origin is %q", ErrOriginMismatch, normExp, active.Origin)
		}
	}

	// Master control lock: Dot cannot execute mutating actions or live DOM/pixel reads
	// (snapshot/screenshot) while master holds control (V4-04).
	callerRole := BrowserControllerRole(strings.ToLower(strings.TrimSpace(req.CallerController)))
	if callerRole == "" {
		callerRole = ControllerDot
	}
	if isMasterGuardedBrowserAction(action) && active.Controller == ControllerMaster && callerRole != ControllerMaster {
		return cloneManagedTab(*active), "", makeFail("master_in_control", false, false),
			fmt.Errorf("%w: tab %s (version=%d) is currently controlled by master", ErrMasterInControl, active.TabID, active.ControlVersion)
	}

	mutating := isMutatingBrowserAction(action)
	if !mutating {
		return cloneManagedTab(*active), "", model.BrowserActionResponse{}, nil
	}
	if action == "close" && callerRole != ControllerMaster {
		for _, t := range m.boundary.tabs {
			if t != nil && t.Controller == ControllerMaster {
				return cloneManagedTab(*t), "", makeFail("master_in_control", false, false),
					fmt.Errorf("%w: cannot close browser while master controls tab %s", ErrMasterInControl, t.TabID)
			}
		}
	}

	// RequestID idempotency & post-disconnect no-replay check (V4-04).
	reqID := strings.TrimSpace(req.RequestID)
	if reqID != "" {
		if prev, exists := m.boundary.sideEffects[reqID]; exists && prev != nil {
			switch prev.Status {
			case SideEffectOutcomeUnknown:
				return cloneManagedTab(*active), reqID, makeFail("outcome_unknown_needs_readback", true, true),
					fmt.Errorf("%w: request_id %q (%s) disconnected earlier; replay forbidden", ErrActionOutcomeUnknown, reqID, prev.Action)
			case SideEffectConfirmed:
				return cloneManagedTab(*active), reqID, makeFail("duplicate_request_id", false, false),
					fmt.Errorf("%w: request_id %q already confirmed", ErrDuplicateSideEffect, reqID)
			case SideEffectInFlight:
				return cloneManagedTab(*active), reqID, makeFail("outcome_unknown_needs_readback", true, true),
					fmt.Errorf("%w: request_id %q is already in flight", ErrActionOutcomeUnknown, reqID)
			}
		}
	}

	// Block any new mutating action on a tab that has an unverified post-disconnect side effect
	// until a read-only snapshot/tabs readback confirms the actual page state.
	if active.PendingUnknownRequestID != "" {
		return cloneManagedTab(*active), reqID, makeFail("readback_required", false, true),
			fmt.Errorf("%w: tab %s has unverified side effect %q", ErrReadbackRequired, active.TabID, active.PendingUnknownRequestID)
	}

	if reqID == "" {
		m.boundary.nextReqSeq++
		reqID = fmt.Sprintf("breq-%04d", m.boundary.nextReqSeq)
	}
	now := m.nowFn().UTC()
	m.boundary.sideEffects[reqID] = &PendingSideEffectRecord{
		RequestID:      reqID,
		Action:         action,
		TabID:          active.TabID,
		Origin:         active.Origin,
		ControlVersion: active.ControlVersion,
		Submit:         req.Submit,
		Status:         SideEffectInFlight,
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	return cloneManagedTab(*active), reqID, model.BrowserActionResponse{}, nil
}

// recheckBoundaryBeforeDispatch re-validates ViewID, TabID, ExpectedVersion, ExpectedOrigin,
// and master control right before wire dispatch across all actions (including snapshot/screenshot)
// so state transitions during cold-start connection cannot bypass precheckBoundaryAction.
func (m *Manager) recheckBoundaryBeforeDispatch(action string, req model.BrowserActionRequest, tabSnap ManagedTabState) (model.BrowserActionResponse, error) {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()

	curTab := m.boundary.tabs[m.boundary.activeTabID]
	if curTab == nil {
		return model.BrowserActionResponse{}, nil
	}
	snap := cloneManagedTab(*curTab)
	makeFail := func(code string) model.BrowserActionResponse {
		return model.BrowserActionResponse{
			OK:             false,
			Action:         action,
			URL:            snap.URL,
			Title:          snap.Title,
			TabID:          snap.TabID,
			Origin:         snap.Origin,
			Controller:     string(snap.Controller),
			ControlVersion: snap.ControlVersion,
			NavEpoch:       snap.NavEpoch,
			ErrorCode:      code,
		}
	}

	if vid := strings.TrimSpace(req.ViewID); vid != "" && curTab.BoundViewID != vid {
		return makeFail("view_unbound"),
			fmt.Errorf("%w: active tab %s is bound to view %q, not %q before dispatch", ErrViewUnbound, curTab.TabID, curTab.BoundViewID, vid)
	}
	if action != "tabs" {
		reqTab := strings.TrimSpace(req.TabID)
		if (reqTab != "" && curTab.TabID != reqTab) || curTab.TabID != tabSnap.TabID {
			return makeFail("tab_mismatch"),
				fmt.Errorf("%w: active tab switched from %q to %q before dispatch", ErrTabMismatch, tabSnap.TabID, curTab.TabID)
		}
	}
	if req.ExpectedVersion > 0 && curTab.ControlVersion != req.ExpectedVersion {
		return makeFail("control_version_conflict"),
			fmt.Errorf("%w: expected version %d, current version is %d before dispatch", ErrControlVersionConflict, req.ExpectedVersion, curTab.ControlVersion)
	}
	if expOrig := strings.TrimSpace(req.ExpectedOrigin); expOrig != "" {
		normExp := normalizeBrowserOrigin(expOrig)
		if normExp == "" || curTab.Origin == "" || normExp != curTab.Origin {
			return makeFail("origin_mismatch"),
				fmt.Errorf("%w: expected origin %q, current origin is %q before dispatch", ErrOriginMismatch, normExp, curTab.Origin)
		}
	}

	callerRole := BrowserControllerRole(strings.ToLower(strings.TrimSpace(req.CallerController)))
	if callerRole == "" {
		callerRole = ControllerDot
	}
	if isMasterGuardedBrowserAction(action) && curTab.Controller == ControllerMaster && callerRole != ControllerMaster {
		return makeFail("master_in_control"),
			fmt.Errorf("%w: master took control of tab %s before dispatch", ErrMasterInControl, curTab.TabID)
	}
	if isMutatingBrowserAction(action) && curTab.ControlVersion != tabSnap.ControlVersion {
		return makeFail("control_version_conflict"),
			fmt.Errorf("%w: control version changed from %d to %d before dispatch", ErrControlVersionConflict, tabSnap.ControlVersion, curTab.ControlVersion)
	}

	return model.BrowserActionResponse{}, nil
}

func (m *Manager) recordSideEffectOutcome(reqID, tabID string, status SideEffectStatus, errText string) ManagedTabState {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.ensureBoundaryInitLocked()
	now := m.nowFn().UTC()

	if reqID != "" {
		if rec := m.boundary.sideEffects[reqID]; rec != nil {
			rec.Status = status
			rec.Error = errText
			rec.UpdatedAt = now
		}
	}

	t := m.boundary.tabs[tabID]
	if t == nil {
		t = m.boundary.tabs[m.boundary.activeTabID]
	}
	if t != nil {
		if status == SideEffectOutcomeUnknown {
			t.PendingUnknownRequestID = reqID
			t.ControlVersion++
			t.UpdatedAt = now
		}
		return cloneManagedTab(*t)
	}
	return ManagedTabState{}
}

func (m *Manager) syncTabStateFromOutput(action, rawText, pageURL, pageTitle string) ManagedTabState {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.ensureBoundaryInitLocked()
	now := m.nowFn().UTC()

	if action == "tabs" {
		if parsed := parseManagedTabList(rawText); len(parsed) > 0 {
			prevActiveID := m.boundary.activeTabID
			seen := make(map[string]bool, len(parsed))
			newActiveID := ""
			for _, pt := range parsed {
				seen[pt.TabID] = true
				existing, ok := m.boundary.tabs[pt.TabID]
				if !ok {
					existing = &ManagedTabState{
						TabID:          pt.TabID,
						Index:          pt.Index,
						Controller:     ControllerDot,
						ControlVersion: 1,
						NavEpoch:       1,
					}
					m.boundary.tabs[pt.TabID] = existing
				}
				existing.Index = pt.Index
				if pt.URL != "" {
					if existing.URL != "" && existing.URL != pt.URL {
						existing.NavEpoch++
					}
					existing.URL = pt.URL
					existing.Origin = normalizeBrowserOrigin(pt.URL)
				}
				if pt.Title != "" {
					existing.Title = pt.Title
				}
				existing.Active = pt.Active
				existing.UpdatedAt = now
				if pt.Active {
					newActiveID = pt.TabID
					m.boundary.activeTabID = pt.TabID
					if pt.URL != "" {
						m.lastURL = pt.URL
					}
					if pt.Title != "" {
						m.lastTitle = pt.Title
					}
				}
			}
			// Prune tabs closed in the live browser so stale ControllerMaster tabs cannot linger and block close.
			for id := range m.boundary.tabs {
				if !seen[id] {
					delete(m.boundary.tabs, id)
				}
			}
			if newActiveID == "" {
				if _, ok := m.boundary.tabs[m.boundary.activeTabID]; !ok {
					newActiveID = parsed[0].TabID
					m.boundary.activeTabID = newActiveID
					m.boundary.tabs[newActiveID].Active = true
				}
			}
			if newActiveID != "" && prevActiveID != "" && newActiveID != prevActiveID {
				if prev := m.boundary.tabs[prevActiveID]; prev != nil {
					prev.Active = false
					prev.ControlVersion++
					prev.UpdatedAt = now
				}
				if cur := m.boundary.tabs[newActiveID]; cur != nil {
					cur.ControlVersion++
					cur.UpdatedAt = now
				}
			}
		}
	}

	active := m.boundary.tabs[m.boundary.activeTabID]
	if active == nil {
		active = &ManagedTabState{
			TabID:          "tab-0",
			Index:          0,
			Active:         true,
			Controller:     ControllerDot,
			ControlVersion: 1,
			NavEpoch:       1,
		}
		m.boundary.tabs["tab-0"] = active
		m.boundary.activeTabID = "tab-0"
	}

	if pageURL != "" {
		if active.URL != "" && active.URL != pageURL {
			active.NavEpoch++
		}
		active.URL = pageURL
		active.Origin = normalizeBrowserOrigin(pageURL)
	}
	if pageTitle != "" {
		active.Title = pageTitle
	}
	if isReadbackBrowserAction(action) {
		active.PendingUnknownRequestID = ""
		t := now
		active.LastReadbackAt = &t
	}
	active.UpdatedAt = now
	return cloneManagedTab(*active)
}

func (m *Manager) resolveTabLocked(tabID string) (*ManagedTabState, error) {
	id := strings.TrimSpace(tabID)
	if id == "" {
		id = m.boundary.activeTabID
	}
	t, ok := m.boundary.tabs[id]
	if !ok || t == nil {
		return nil, fmt.Errorf("%w: %q", ErrTabNotFound, id)
	}
	return t, nil
}

var tabListLinePattern = regexp.MustCompile(`(?m)^-\s+(\d+):\s*(\(current\)\s+)?\[([^\]]*)\]\(([^)\s]+)\)`)

func parseManagedTabList(raw string) []ManagedTabState {
	matches := tabListLinePattern.FindAllStringSubmatch(raw, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make([]ManagedTabState, 0, len(matches))
	for _, m := range matches {
		idx, _ := strconv.Atoi(m[1])
		out = append(out, ManagedTabState{
			TabID:  fmt.Sprintf("tab-%d", idx),
			Index:  idx,
			Active: strings.TrimSpace(m[2]) != "",
			Title:  strings.TrimSpace(m[3]),
			URL:    strings.TrimSpace(m[4]),
			Origin: normalizeBrowserOrigin(strings.TrimSpace(m[4])),
		})
	}
	return out
}

func normalizeBrowserOrigin(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil {
		return ""
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return ""
	}
	host := strings.ToLower(strings.TrimSpace(u.Host))
	if host == "" {
		return ""
	}
	return scheme + "://" + host
}

func parseTabIndex(tabID string, fallback int) int {
	if strings.HasPrefix(tabID, "tab-") {
		if n, err := strconv.Atoi(strings.TrimPrefix(tabID, "tab-")); err == nil && n >= 0 {
			return n
		}
	}
	return fallback
}

func cloneManagedTab(in ManagedTabState) ManagedTabState {
	out := in
	if in.LastReadbackAt != nil {
		t := *in.LastReadbackAt
		out.LastReadbackAt = &t
	}
	return out
}

func cleanAbsPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	cleaned := filepath.Clean(p)
	if resolved, err := resolvePathWithSymlinks(cleaned); err == nil {
		return resolved
	}
	if abs, err := filepath.Abs(cleaned); err == nil {
		return abs
	}
	return cleaned
}

func pathsOverlap(a, b string) bool {
	return pathsOverlapWithCase(a, b, runtime.GOOS == "windows")
}

func pathsOverlapWithCase(a, b string, caseInsensitive bool) bool {
	if a == "" || b == "" {
		return false
	}
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if caseInsensitive {
		a = strings.ToLower(a)
		b = strings.ToLower(b)
	}
	if a == b {
		return true
	}
	return pathContains(a, b) || pathContains(b, a)
}

func pathContains(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	rel = filepath.Clean(rel)
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func knownUserPersonalBrowserDirs() []string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return nil
	}
	switch runtime.GOOS {
	case "darwin":
		return []string{
			cleanAbsPath(filepath.Join(home, "Library", "Application Support", "Google", "Chrome")),
			cleanAbsPath(filepath.Join(home, "Library", "Application Support", "Chromium")),
			cleanAbsPath(filepath.Join(home, "Library", "Application Support", "Microsoft Edge")),
		}
	case "windows":
		local := strings.TrimSpace(os.Getenv("LOCALAPPDATA"))
		if local == "" {
			return nil
		}
		return []string{
			cleanAbsPath(filepath.Join(local, "Google", "Chrome", "User Data")),
			cleanAbsPath(filepath.Join(local, "Chromium", "User Data")),
			cleanAbsPath(filepath.Join(local, "Microsoft", "Edge", "User Data")),
		}
	default:
		return []string{
			cleanAbsPath(filepath.Join(home, ".config", "google-chrome")),
			cleanAbsPath(filepath.Join(home, ".config", "chromium")),
			cleanAbsPath(filepath.Join(home, ".config", "microsoft-edge")),
		}
	}
}
