package ui

import (
	"context"
	"errors"
	"fmt"
	"html"
	"runtime"
	"strings"
	"sync"
	"time"

	"dorothy/internal/browser"
	"dorothy/internal/model"
)

// Sentinel errors for the Browser App <-> independent managed browser collaboration boundary (P4-04, V4-04).
var (
	ErrSharedProfileForbidden   = errors.New("browser app: webview user-data dir must not overlap managed chrome-profile dir")
	ErrBrowserAppCaptureStopped = errors.New("browser app: capture stopped due to focus loss, origin change, or sensitive region")
	ErrInteractiveStreamBlocked = errors.New("browser app: side interactive frame stream is unavailable or stopped")
	ErrModelFramePushForbidden  = errors.New("browser app: interactive preview frames are local-display-only and must never stream to model")
)

// BrowserInteractionMode classifies how the sidebar Browser App collaborates with the
// independent Playwright-managed browser (Issue #35, D94, D151, D152).
type BrowserInteractionMode string

const (
	// BrowserModeReadOnlyStatus is the safe fallback: independent browser window + read-only status in sidebar.
	BrowserModeReadOnlyStatus BrowserInteractionMode = "readonly_status"
	// BrowserModeSnapshotLocate uses on-demand D41-fenced snapshots and locator refs without live frame streaming.
	BrowserModeSnapshotLocate BrowserInteractionMode = "snapshot_locate"
	// BrowserModeSideInteractive enables experimental local-only interactive preview frames in the sidebar.
	BrowserModeSideInteractive BrowserInteractionMode = "side_interactive"
)

// CaptureStopReason explains why local interactive capture / sensitive observation halted (Issue #35 step 3).
type CaptureStopReason string

const (
	CaptureStopNone               CaptureStopReason = ""
	CaptureStopFocusLost          CaptureStopReason = "focus_lost"
	CaptureStopOriginChanged      CaptureStopReason = "origin_changed"
	CaptureStopPasswordField      CaptureStopReason = "password_field"
	CaptureStopTokenField         CaptureStopReason = "token_field"
	CaptureStopRestrictedSubframe CaptureStopReason = "restricted_subframe"
	CaptureStopUnmaskableRegion   CaptureStopReason = "unmaskable_region"
	CaptureStopViewClosed         CaptureStopReason = "view_closed"
	CaptureStopWebViewUnavailable CaptureStopReason = "webview_unavailable"
	CaptureStopRenderProcessGone  CaptureStopReason = "render_process_gone"
)

// BrowserAppOptions configures a BrowserAppCoordinator.
type BrowserAppOptions struct {
	AppID              string
	Sidebar            *SidebarManager
	Browser            *browser.Manager
	WebViewUserDataDir string
	InteractiveAllowed bool
	Now                func() time.Time
}

// BrowserAppState summarizes the live collaboration state between the sidebar Browser App
// and the independent Playwright-managed browser.
type BrowserAppState struct {
	AppID                  string                          `json:"app_id"`
	ViewID                 string                          `json:"view_id,omitempty"`
	TabID                  string                          `json:"tab_id,omitempty"`
	URL                    string                          `json:"url,omitempty"`
	Origin                 string                          `json:"origin,omitempty"`
	Title                  string                          `json:"title,omitempty"`
	Mode                   BrowserInteractionMode          `json:"mode"`
	Degraded               bool                            `json:"degraded"`
	DegradeReason          string                          `json:"degrade_reason,omitempty"`
	Controller             browser.BrowserControllerRole   `json:"controller"`
	ControlVersion         uint64                          `json:"control_version"`
	NavEpoch               uint64                          `json:"nav_epoch"`
	Focused                bool                            `json:"focused"`
	CaptureStopped         bool                            `json:"capture_stopped"`
	CaptureStopReason      CaptureStopReason               `json:"capture_stop_reason,omitempty"`
	LocalDisplayOnly       bool                            `json:"local_display_only"`
	FramesRenderedLocal    int                             `json:"frames_rendered_local"`
	FramesSentToModel      int                             `json:"frames_sent_to_model"`
	OnDemandSnapshotsTaken int                             `json:"on_demand_snapshots_taken"`
	ProfileIsolation       browser.BrowserProfileIsolation `json:"profile_isolation"`
	SideViewOpen           bool                            `json:"side_view_open"`
	ManagedBrowserAlive    bool                            `json:"managed_browser_alive"`
	UpdatedAt              time.Time                       `json:"updated_at"`
}

// BrowserAppCloseReport documents what happened when the sidebar Browser App was closed (V4-04).
type BrowserAppCloseReport struct {
	AppID                    string `json:"app_id"`
	ViewID                   string `json:"view_id,omitempty"`
	SideViewClosed           bool   `json:"side_view_closed"`
	TabsUnbound              int    `json:"tabs_unbound"`
	CaptureStopped           bool   `json:"capture_stopped"`
	ManagedBrowserStillAlive bool   `json:"managed_browser_still_alive"`
	UserBrowserUntouched     bool   `json:"user_browser_untouched"`
}

// LocalFrameMetrics reports local interactive display counters while enforcing zero model frame forwarding.
type LocalFrameMetrics struct {
	LocalFramesRendered int  `json:"local_frames_rendered"`
	FramesSentToModel   int  `json:"frames_sent_to_model"`
	LastFrameBytes      int  `json:"last_frame_bytes"`
	LastFrameWidth      int  `json:"last_frame_width"`
	LastFrameHeight     int  `json:"last_frame_height"`
	LocalDisplayOnly    bool `json:"local_display_only"`
}

// PlatformBrowserCheck records D158 automated vs pending real-machine verification status.
type PlatformBrowserCheck struct {
	Platform   string `json:"platform"`
	Capability string `json:"capability"`
	Status     string `json:"status"` // "自动化通过", "仅模拟／离线", "待实测"
	Notes      string `json:"notes"`
}

// PlatformBrowserMatrix summarizes P4-04 / V4-04 verification coverage per D158.
type PlatformBrowserMatrix struct {
	HostOS          string                 `json:"host_os"`
	HostArch        string                 `json:"host_arch"`
	AutomatedChecks []PlatformBrowserCheck `json:"automated_checks"`
	RealMachineGaps []PlatformBrowserCheck `json:"real_machine_gaps"`
}

// BrowserAppCoordinator enforces the runtime collaboration boundary between the desktop
// sidebar Browser App (WebView container) and Dorothy's independent Playwright-managed
// browser (`internal/browser.Manager`) without sharing profiles, credentials, or lifecycle teardown.
type BrowserAppCoordinator struct {
	appID              string
	sidebar            *SidebarManager
	browser            *browser.Manager
	webviewUserDataDir string
	interactiveAllowed bool
	nowFn              func() time.Time

	mu                     sync.RWMutex
	viewID                 string
	tabID                  string
	boundOrigin            string
	mode                   BrowserInteractionMode
	degraded               bool
	degradeReason          string
	focused                bool
	captureStopped         bool
	captureStopReason      CaptureStopReason
	sideViewOpen           bool
	framesRenderedLocal    int
	lastFrameBytes         int
	lastFrameWidth         int
	lastFrameHeight        int
	onDemandSnapshotsTaken int
}

// NewBrowserAppCoordinator validates profile/storage isolation and hooks sidebar lifecycle events.
func NewBrowserAppCoordinator(opts BrowserAppOptions) (*BrowserAppCoordinator, error) {
	if opts.Sidebar == nil {
		return nil, errors.New("browser app: sidebar manager is required")
	}
	if opts.Browser == nil {
		return nil, errors.New("browser app: browser manager is required")
	}

	appID := strings.TrimSpace(opts.AppID)
	if appID == "" {
		appID = "browser-companion"
	}
	if strings.HasPrefix(strings.ToLower(appID), "detail:") || isBuiltinSystemAppID(appID) {
		return nil, ErrUntrustedSystemClaim
	}

	isolation := opts.Browser.ProfileIsolationReport(opts.WebViewUserDataDir)
	if !isolation.IsolatedFromWebViewStore {
		return nil, fmt.Errorf("%w: webview=%q chrome_profile=%q", ErrSharedProfileForbidden, isolation.WebViewUserDataDir, isolation.ManagedProfileDir)
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	c := &BrowserAppCoordinator{
		appID:              appID,
		sidebar:            opts.Sidebar,
		browser:            opts.Browser,
		webviewUserDataDir: isolation.WebViewUserDataDir,
		interactiveAllowed: opts.InteractiveAllowed,
		nowFn:              nowFn,
		mode:               BrowserModeSnapshotLocate,
	}

	// Hook sidebar lifecycle so closing, crashing, or cross-origin navigation in the side
	// view immediately halts capture and unbinds the tab WITHOUT closing the managed browser (V4-04).
	opts.Sidebar.AddLifecycleListener(func(event, viewID, appID string, _ uint64) {
		c.handleSidebarLifecycle(event, viewID, appID)
	})

	return c, nil
}

func isBuiltinSystemAppID(appID string) bool {
	for _, sys := range BuiltinSampleApps() {
		if sys.AppID == appID {
			return true
		}
	}
	return false
}

func (c *BrowserAppCoordinator) handleSidebarLifecycle(event, viewID, appID string) {
	if appID != c.appID {
		return
	}
	switch event {
	case "close", "closed":
		c.mu.Lock()
		matches := c.viewID == "" || c.viewID == viewID
		if matches {
			c.sideViewOpen = false
			c.focused = false
			c.captureStopped = true
			c.captureStopReason = CaptureStopViewClosed
			c.viewID = ""
		}
		c.mu.Unlock()
		// CRITICAL (V4-04): Unbind side view only; NEVER close managed Playwright or user browser!
		if matches && viewID != "" {
			c.browser.UnbindSideView(viewID)
		}

	case "crash", "render_process_gone":
		c.mu.Lock()
		matches := c.viewID != "" && c.viewID == viewID
		if matches {
			c.focused = false
			c.captureStopped = true
			c.captureStopReason = CaptureStopRenderProcessGone
			c.mode = BrowserModeReadOnlyStatus
			c.degraded = true
			c.degradeReason = "sidebar webview render process exited; independent browser remains active in read-only fallback"
		}
		c.mu.Unlock()
		if matches {
			c.browser.UnbindSideView(viewID)
		}

	case "origin_changed":
		c.mu.Lock()
		matches := c.viewID != "" && c.viewID == viewID
		if matches {
			c.focused = false
			c.captureStopped = true
			c.captureStopReason = CaptureStopOriginChanged
			c.mode = BrowserModeReadOnlyStatus
			c.degraded = true
			c.degradeReason = "sidebar view origin changed; capture halted until re-authorized"
		}
		c.mu.Unlock()
		if matches {
			c.browser.UnbindSideView(viewID)
		}
	}
}

// OpenForTab binds a sidebar Browser App view to a managed browser tab for an approved origin.
// When WebView or interactive streaming is unavailable, it degrades cleanly to BrowserModeReadOnlyStatus
// while keeping the independent Playwright-managed browser completely usable.
func (c *BrowserAppCoordinator) OpenForTab(
	tabID string,
	title string,
	targetURL string,
	desiredMode BrowserInteractionMode,
	proj ViewSnapshotProjection,
	dark bool,
) (BrowserAppState, error) {
	normOrigin, ok := NormalizeOrigin(targetURL)
	if !ok || strings.HasPrefix(normOrigin, "dorothy-app://") {
		return BrowserAppState{}, fmt.Errorf("%w: %q is not an allowed external http(s) origin", ErrViewOriginMismatch, targetURL)
	}

	if desiredMode == "" {
		desiredMode = BrowserModeSnapshotLocate
	}

	effectiveMode := desiredMode
	degraded := false
	degradeReason := ""
	captureStopped := false
	var stopReason CaptureStopReason

	if desiredMode == BrowserModeSideInteractive && !c.interactiveAllowed {
		effectiveMode = BrowserModeReadOnlyStatus
		degraded = true
		degradeReason = "interactive side preview disabled on this platform; degraded to independent browser window + read-only status"
		captureStopped = true
		stopReason = CaptureStopWebViewUnavailable
	}

	if strings.TrimSpace(title) == "" {
		title = "浏览器协作视图"
	}

	c.mu.Lock()
	prevViewID := c.viewID
	c.mu.Unlock()
	if prevViewID != "" {
		c.browser.UnbindSideView(prevViewID)
	}
	// Always tear down any existing sidebar panel before reopening so same-origin tab/path switches,
	// revoked cross-origin views, or crashed render processes rebuild a fresh WebView instance
	// with rotated ViewID/NavEpoch and updated GrantedObjects instead of reusing stale panel state.
	c.sidebar.CloseApp(c.appID)

	desc := SideAppDescriptor{
		AppID:         c.appID,
		Title:         title,
		Subtitle:      normOrigin,
		Trust:         AppTrustExternal,
		Origin:        normOrigin,
		InitialURL:    targetURL,
		ReadOnly:      true,
		DetailSummary: "Read-only companion view bound to Dorothy's isolated managed browser tab",
		AllowedActions: map[ViewAction]bool{
			ViewActionReadSnapshot: true,
			ViewActionRefresh:      true,
			ViewActionSelectObject: true,
		},
		GrantedObjects: map[string]bool{
			firstTabID(tabID): true,
		},
	}

	panelSnap, openErr := c.sidebar.OpenExternalApp(desc, proj, dark)
	if openErr != nil {
		return BrowserAppState{}, openErr
	}

	viewID := panelSnap.ViewID
	binding, hasBinding := c.sidebar.BindingFor(c.appID)
	if panelSnap.Status == ViewStatusDegraded || (hasBinding && binding.Revoked) || !c.sidebar.Backend().Available() {
		effectiveMode = BrowserModeReadOnlyStatus
		degraded = true
		if hasBinding && binding.Revoked {
			degradeReason = "sidebar view binding revoked; independent managed browser remains active in read-only fallback"
			stopReason = CaptureStopOriginChanged
		} else {
			degradeReason = "desktop webview unavailable; independent managed browser remains active with read-only status"
			stopReason = CaptureStopWebViewUnavailable
		}
		captureStopped = true
	}

	boundTab, bindErr := c.browser.BindSideView(tabID, viewID)
	if bindErr != nil {
		// Still clean up view if tab did not exist.
		c.sidebar.CloseApp(c.appID)
		return BrowserAppState{}, bindErr
	}

	// Render safe read-only status HTML when degraded (never exposes tokens or credentials).
	if degraded {
		_ = c.sidebar.UpdateExternalHTML(c.appID, renderDegradedBrowserStatusHTML(boundTab, degradeReason))
	}

	c.mu.Lock()
	c.viewID = viewID
	c.tabID = boundTab.TabID
	c.boundOrigin = normOrigin
	c.mode = effectiveMode
	c.degraded = degraded
	c.degradeReason = degradeReason
	c.focused = !degraded
	c.captureStopped = captureStopped
	c.captureStopReason = stopReason
	c.sideViewOpen = true
	c.mu.Unlock()

	return c.State(), nil
}

// CloseSideView closes ONLY the sidebar Browser App view and stops local capture.
// CRITICAL (V4-04): Does NOT close Dorothy's managed Playwright browser or the user's personal browser!
func (c *BrowserAppCoordinator) CloseSideView() BrowserAppCloseReport {
	c.mu.Lock()
	vid := c.viewID
	c.sideViewOpen = false
	c.focused = false
	c.captureStopped = true
	c.captureStopReason = CaptureStopViewClosed
	c.viewID = ""
	c.mu.Unlock()

	unbound := 0
	if vid != "" {
		unbound = c.browser.UnbindSideView(vid)
	}
	closed := c.sidebar.CloseApp(c.appID)

	return BrowserAppCloseReport{
		AppID:                    c.appID,
		ViewID:                   vid,
		SideViewClosed:           closed,
		TabsUnbound:              unbound,
		CaptureStopped:           true,
		ManagedBrowserStillAlive: c.browser.Connected(),
		UserBrowserUntouched:     true,
	}
}

// RenderLocalInteractiveFrame accepts a frame for local sidebar display ONLY (D94, D151, V4-04).
// Frames are NEVER forwarded to any LLM/ACP model (`FramesSentToModel` is always 0).
func (c *BrowserAppCoordinator) RenderLocalInteractiveFrame(frameBytes []byte, width, height int, forwardToModel bool) (LocalFrameMetrics, error) {
	if forwardToModel {
		return LocalFrameMetrics{LocalDisplayOnly: true, FramesSentToModel: 0}, ErrModelFramePushForbidden
	}
	if len(frameBytes) == 0 || width <= 0 || height <= 0 {
		return LocalFrameMetrics{LocalDisplayOnly: true, FramesSentToModel: 0}, errors.New("browser app: non-empty frame with positive dimensions required")
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.sideViewOpen {
		return LocalFrameMetrics{LocalDisplayOnly: true, FramesSentToModel: 0}, fmt.Errorf("%w: side view closed", ErrInteractiveStreamBlocked)
	}
	if c.mode != BrowserModeSideInteractive {
		return LocalFrameMetrics{LocalDisplayOnly: true, FramesSentToModel: 0}, fmt.Errorf("%w: current mode is %s", ErrInteractiveStreamBlocked, c.mode)
	}
	if c.captureStopped || !c.focused {
		return LocalFrameMetrics{LocalDisplayOnly: true, FramesSentToModel: 0}, fmt.Errorf("%w: %s", ErrBrowserAppCaptureStopped, c.captureStopReason)
	}

	c.framesRenderedLocal++
	c.lastFrameBytes = len(frameBytes)
	c.lastFrameWidth = width
	c.lastFrameHeight = height

	return LocalFrameMetrics{
		LocalFramesRendered: c.framesRenderedLocal,
		FramesSentToModel:   0,
		LastFrameBytes:      c.lastFrameBytes,
		LastFrameWidth:      c.lastFrameWidth,
		LastFrameHeight:     c.lastFrameHeight,
		LocalDisplayOnly:    true,
	}, nil
}

// HandleFocusLost immediately stops local capture when input focus leaves the Browser App (Issue #35 step 3).
func (c *BrowserAppCoordinator) HandleFocusLost(target BlurTarget) BrowserAppState {
	c.mu.Lock()
	c.focused = false
	c.captureStopped = true
	c.captureStopReason = CaptureStopFocusLost
	c.mu.Unlock()
	return c.State()
}

// HandleOriginChanged immediately halts capture whenever the observed browser page crosses origin boundaries.
func (c *BrowserAppCoordinator) HandleOriginChanged(newURL string) BrowserAppState {
	newOrigin, _ := NormalizeOrigin(newURL)
	c.mu.Lock()
	if newOrigin != c.boundOrigin {
		c.captureStopped = true
		c.captureStopReason = CaptureStopOriginChanged
		c.mode = BrowserModeReadOnlyStatus
		c.degraded = true
		c.degradeReason = fmt.Sprintf("page navigated to %q outside bound origin %q; capture halted", newOrigin, c.boundOrigin)
	}
	c.mu.Unlock()
	return c.State()
}

// HandleSensitiveRegion trips the sensitive capture circuit-breaker when password inputs,
// token fields, restricted cross-origin subframes, or unmaskable regions are encountered (Issue #35 step 3, V2-31).
func (c *BrowserAppCoordinator) HandleSensitiveRegion(kind ControlKind, maskable bool) BrowserAppState {
	reason := CaptureStopUnmaskableRegion
	switch kind {
	case ControlPassword:
		reason = CaptureStopPasswordField
	case ControlRestrictedSubframe:
		reason = CaptureStopRestrictedSubframe
	default:
		if !maskable {
			reason = CaptureStopUnmaskableRegion
		} else {
			reason = CaptureStopTokenField
		}
	}

	c.mu.Lock()
	c.captureStopped = true
	c.captureStopReason = reason
	c.mode = BrowserModeReadOnlyStatus
	c.degraded = true
	c.degradeReason = fmt.Sprintf("sensitive/unmaskable region (%s) detected; stopped capture and degraded to read-only status", reason)
	c.mu.Unlock()
	return c.State()
}

// MasterTakeover hands interactive input control to master immediately, incrementing ControlVersion
// so any in-flight Dot automation targeting the previous version is rejected (V4-04).
func (c *BrowserAppCoordinator) MasterTakeover(tabID, reason string) (browser.ManagedTabState, error) {
	c.mu.RLock()
	if tabID == "" {
		tabID = c.tabID
	}
	c.mu.RUnlock()
	return c.browser.TakeoverControl(tabID, reason)
}

// MasterSwitchTab records master switching to a new tab, bumping ControlVersion on both tabs
// and halting stale capture if the new tab's origin differs from the bound view origin (V4-04).
func (c *BrowserAppCoordinator) MasterSwitchTab(newTabID, newURL, newTitle string) (browser.ManagedTabState, error) {
	tab, err := c.browser.SwitchActiveTab(newTabID, newURL, newTitle)
	if err != nil {
		return browser.ManagedTabState{}, err
	}
	c.mu.Lock()
	hasBinding := c.sideViewOpen || c.boundOrigin != "" || c.tabID != ""
	originMismatch := tab.Origin == "" || (c.boundOrigin != "" && tab.Origin != c.boundOrigin)
	tabChanged := c.tabID != "" && tab.TabID != c.tabID
	if hasBinding && (originMismatch || tabChanged) {
		c.focused = false
		c.captureStopped = true
		c.mode = BrowserModeReadOnlyStatus
		c.degraded = true
		if originMismatch {
			c.captureStopReason = CaptureStopOriginChanged
			c.degradeReason = fmt.Sprintf("master switched to tab %s with origin %q outside bound origin %q; capture halted in read-only fallback", tab.TabID, tab.Origin, c.boundOrigin)
		} else {
			c.captureStopReason = CaptureStopFocusLost
			c.degradeReason = fmt.Sprintf("master switched active tab from %s to %s; capture halted in read-only fallback", c.tabID, tab.TabID)
		}
	}
	c.mu.Unlock()
	return tab, nil
}

// MasterHandback returns control of tabID to Dot with an explicit snapshot readback and bumped ControlVersion/NavEpoch.
func (c *BrowserAppCoordinator) MasterHandback(ctx context.Context, tabID string, refreshSnapshot bool) (browser.ManagedTabState, string, error) {
	c.mu.RLock()
	if tabID == "" {
		tabID = c.tabID
	}
	c.mu.RUnlock()
	return c.browser.ReleaseControl(ctx, tabID, refreshSnapshot)
}

// RequestOnDemandSnapshot executes a single on-demand D41-fenced read-only snapshot from the
// managed browser, failing closed when the side view is closed/crashed, bound origin drifted,
// or any capture circuit-breaker is tripped (verifier #112 item 4).
func (c *BrowserAppCoordinator) RequestOnDemandSnapshot(ctx context.Context, tabID string) (model.BrowserActionResponse, error) {
	c.mu.RLock()
	open := c.sideViewOpen
	stopped := c.captureStopped
	reason := c.captureStopReason
	vid := c.viewID
	boundOrig := c.boundOrigin
	if tabID == "" {
		tabID = c.tabID
	}
	c.mu.RUnlock()

	if !open || vid == "" {
		stopReason := reason
		if stopReason == CaptureStopNone {
			stopReason = CaptureStopViewClosed
		}
		return model.BrowserActionResponse{
			OK:        false,
			Action:    "snapshot",
			TabID:     tabID,
			ErrorCode: string(stopReason),
		}, fmt.Errorf("%w: %s", ErrBrowserAppCaptureStopped, stopReason)
	}
	if stopped && isSensitiveOrSecurityStop(reason) {
		return model.BrowserActionResponse{
			OK:        false,
			Action:    "snapshot",
			TabID:     tabID,
			ErrorCode: string(reason),
		}, fmt.Errorf("%w: %s", ErrBrowserAppCaptureStopped, reason)
	}

	resp, err := c.browser.Execute(ctx, model.BrowserActionRequest{
		Action:         "snapshot",
		TabID:          tabID,
		ViewID:         vid,
		ExpectedOrigin: boundOrig,
	})
	if err != nil {
		return resp, err
	}
	c.mu.Lock()
	c.onDemandSnapshotsTaken++
	c.mu.Unlock()
	return resp, nil
}

// State returns an immutable snapshot of the BrowserAppCoordinator state.
func (c *BrowserAppCoordinator) State() BrowserAppState {
	c.mu.RLock()
	st := BrowserAppState{
		AppID:                  c.appID,
		ViewID:                 c.viewID,
		TabID:                  c.tabID,
		Origin:                 c.boundOrigin,
		Mode:                   c.mode,
		Degraded:               c.degraded,
		DegradeReason:          c.degradeReason,
		Focused:                c.focused,
		CaptureStopped:         c.captureStopped,
		CaptureStopReason:      c.captureStopReason,
		LocalDisplayOnly:       true,
		FramesRenderedLocal:    c.framesRenderedLocal,
		FramesSentToModel:      0,
		OnDemandSnapshotsTaken: c.onDemandSnapshotsTaken,
		ProfileIsolation:       c.browser.ProfileIsolationReport(c.webviewUserDataDir),
		SideViewOpen:           c.sideViewOpen,
		ManagedBrowserAlive:    c.browser.Connected(),
		UpdatedAt:              c.nowFn().UTC(),
	}
	c.mu.RUnlock()

	if tab, ok := c.browser.ActiveTab(); ok {
		if st.TabID == "" {
			st.TabID = tab.TabID
		}
		st.URL = tab.URL
		st.Title = tab.Title
		if st.Origin == "" {
			st.Origin = tab.Origin
		}
		st.Controller = tab.Controller
		st.ControlVersion = tab.ControlVersion
		st.NavEpoch = tab.NavEpoch
	}
	return st
}

// BuildPlatformVerificationMatrix returns the D158-compliant verification matrix separating
// automated/simulated checks from per-platform real-machine items (`待实测`).
func BuildPlatformVerificationMatrix() PlatformBrowserMatrix {
	automated := []PlatformBrowserCheck{
		{Platform: runtime.GOOS + "/" + runtime.GOARCH, Capability: "tab_control_takeover_and_tab_switch_guard", Status: "自动化通过", Notes: "Optimistic ControlVersion, TabID, Origin, and MasterInControl block stale Dot actions (V4-04)."},
		{Platform: runtime.GOOS + "/" + runtime.GOARCH, Capability: "side_view_close_isolation", Status: "自动化通过", Notes: "Closing sidebar Browser App unbinds ViewID and halts local capture without closing managed Playwright or user personal browser (V4-04)."},
		{Platform: runtime.GOOS + "/" + runtime.GOARCH, Capability: "disconnect_no_replay_form_submit", Status: "自动化通过", Notes: "Mid-flight disconnect on submit=true marks request outcome_unknown_needs_readback; reconnect never replays form submission (V4-04)."},
		{Platform: runtime.GOOS + "/" + runtime.GOARCH, Capability: "profile_and_credential_isolation", Status: "自动化通过", Notes: "chrome-profile is strictly separated from mygo-userdata and personal Chrome/Edge profiles; D41 fail-closed nonce fencing verified."},
		{Platform: runtime.GOOS + "/" + runtime.GOARCH, Capability: "sensitive_blur_origin_capture_stop_and_local_frames", Status: "仅模拟／离线", Notes: "Focus loss, cross-origin navigation, password/restricted/unmaskable regions halt capture and degrade to read-only status; local frames never forward to model (FramesSentToModel==0)."},
	}

	var gaps []PlatformBrowserCheck
	for _, plat := range []string{"windows/amd64", "darwin/arm64", "linux/amd64"} {
		gaps = append(gaps,
			PlatformBrowserCheck{Platform: plat, Capability: "live_chromium_playwright_fps_latency_memory", Status: "待实测", Notes: "Measure real Chromium/Playwright frame rate, input latency, CPU/RAM footprint, and resource release on real hardware."},
			PlatformBrowserCheck{Platform: plat, Capability: "native_ime_clipboard_file_picker_hidpi", Status: "待实测", Notes: "Verify CJK IME composition, OS clipboard, native file picker, HiDPI scaling, and real-site login flows on native desktop WebView + Chromium."},
		)
	}

	return PlatformBrowserMatrix{
		HostOS:          runtime.GOOS,
		HostArch:        runtime.GOARCH,
		AutomatedChecks: automated,
		RealMachineGaps: gaps,
	}
}

func isSensitiveOrSecurityStop(reason CaptureStopReason) bool {
	switch reason {
	case CaptureStopPasswordField,
		CaptureStopTokenField,
		CaptureStopRestrictedSubframe,
		CaptureStopUnmaskableRegion,
		CaptureStopOriginChanged,
		CaptureStopFocusLost,
		CaptureStopViewClosed,
		CaptureStopRenderProcessGone:
		return true
	default:
		return false
	}
}

func firstTabID(tabID string) string {
	if t := strings.TrimSpace(tabID); t != "" {
		return t
	}
	return "tab-0"
}

func renderDegradedBrowserStatusHTML(tab browser.ManagedTabState, reason string) string {
	return fmt.Sprintf(
		`<!doctype html><html><body data-mode="readonly_status"><h3>独立浏览器协作状态（只读降级）</h3><p>Tab: %s · Controller: %s (v%d)</p><p>URL: %s</p><p>Reason: %s</p></body></html>`,
		html.EscapeString(tab.TabID),
		html.EscapeString(string(tab.Controller)),
		tab.ControlVersion,
		html.EscapeString(tab.URL),
		html.EscapeString(reason),
	)
}
