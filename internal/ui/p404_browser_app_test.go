package ui

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"dorothy/internal/browser"
	"dorothy/internal/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func newTestPlaywrightManager(t *testing.T) *browser.Manager {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test-playwright-mcp", Version: "1.0.0"}, nil)
	add := func(name string) {
		srv.AddTool(&mcp.Tool{
			Name:        name,
			InputSchema: map[string]any{"type": "object"},
		}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: "- Page URL: https://docs.example/guide\n- Page Title: Guide\n- Visible heading: Collaboration"}},
			}, nil
		})
	}
	add("browser_navigate")
	add("browser_snapshot")
	add("browser_click")
	add("browser_type")
	add("browser_tabs")

	mgr := browser.NewManagerWithTransport(browser.ManagerOptions{
		DataDir: t.TempDir(),
	}, func(ctx context.Context) (mcp.Transport, error) {
		cTr, sTr := mcp.NewInMemoryTransports()
		if _, err := srv.Connect(ctx, sTr, nil); err != nil {
			return nil, err
		}
		return cTr, nil
	})
	t.Cleanup(func() { _ = mgr.Close() })
	return mgr
}

// TestP404_V404_SideViewCloseLeavesManagedAndUserBrowserAlive verifies V4-04:
// closing the sidebar Browser App (either via CloseSideView or SidebarManager.CloseApp)
// unbinds the view and halts local capture while leaving Dorothy's managed Playwright browser
// connected and never touching the user's personal browser, and enforces profile/trust isolation.
func TestP404_V404_SideViewCloseLeavesManagedAndUserBrowserAlive(t *testing.T) {
	mgr := newTestPlaywrightManager(t)
	if _, err := mgr.Execute(context.Background(), model.BrowserActionRequest{
		Action: "navigate",
		URL:    "https://docs.example/guide",
	}); err != nil {
		t.Fatalf("initial navigate failed: %v", err)
	}

	sidebar := NewSidebarManager(NewFakeWebViewBackend())
	defer sidebar.CloseAll()

	// 1. Overlapping WebView user-data dir with chrome-profile MUST be rejected.
	if _, err := NewBrowserAppCoordinator(BrowserAppOptions{
		Sidebar:            sidebar,
		Browser:            mgr,
		WebViewUserDataDir: mgr.ProfileDir(),
	}); !errors.Is(err, ErrSharedProfileForbidden) {
		t.Fatalf("expected ErrSharedProfileForbidden on overlapping profile dir, got %v", err)
	}

	// 2. Claiming a built-in system app ID MUST be rejected.
	if _, err := NewBrowserAppCoordinator(BrowserAppOptions{
		AppID:              SampleAppSettingsID,
		Sidebar:            sidebar,
		Browser:            mgr,
		WebViewUserDataDir: filepath.Join(t.TempDir(), "mygo-userdata"),
	}); !errors.Is(err, ErrUntrustedSystemClaim) {
		t.Fatalf("expected ErrUntrustedSystemClaim, got %v", err)
	}

	coord, err := NewBrowserAppCoordinator(BrowserAppOptions{
		Sidebar:            sidebar,
		Browser:            mgr,
		WebViewUserDataDir: filepath.Join(t.TempDir(), "mygo-userdata"),
		InteractiveAllowed: true,
	})
	if err != nil {
		t.Fatalf("NewBrowserAppCoordinator: %v", err)
	}

	// 3. Rejects dorothy-app:// or javascript: URLs.
	if _, err := coord.OpenForTab("tab-0", "Bad", "javascript:alert(1)", BrowserModeSnapshotLocate, ViewSnapshotProjection{}, false); !errors.Is(err, ErrViewOriginMismatch) {
		t.Fatalf("expected ErrViewOriginMismatch for javascript: URL, got %v", err)
	}
	if _, err := coord.OpenForTab("tab-0", "Spoof", "dorothy-app://sample-settings", BrowserModeSnapshotLocate, ViewSnapshotProjection{}, false); !errors.Is(err, ErrViewOriginMismatch) {
		t.Fatalf("expected ErrViewOriginMismatch for dorothy-app:// URL, got %v", err)
	}

	// 4. Open companion Browser App for tab-0.
	st, err := coord.OpenForTab("tab-0", "Guide", "https://docs.example/guide", BrowserModeSnapshotLocate, ViewSnapshotProjection{}, false)
	if err != nil {
		t.Fatalf("OpenForTab: %v", err)
	}
	if !st.SideViewOpen || !st.ManagedBrowserAlive || !st.ProfileIsolation.IsolatedFromWebViewStore || !st.ProfileIsolation.IsolatedFromUserBrowser {
		t.Fatalf("unexpected open state: %+v", st)
	}

	// Privileged host actions from the Browser App WebView are unconditionally rejected (V2-07).
	binding, ok := sidebar.BindingFor("browser-companion")
	if !ok {
		t.Fatalf("expected binding for browser-companion")
	}
	for _, priv := range []ViewAction{ViewActionWriteMainQueue, ViewActionReadCredentials, ViewActionImpersonateMaster, ViewActionExecShell} {
		_, actErr := sidebar.InvokeViewAction(ViewActionRequest{
			ViewID:       binding.ViewID,
			NavEpoch:     binding.NavEpoch,
			Origin:       binding.Origin,
			ChannelToken: binding.ChannelToken,
			Action:       priv,
		}, ViewSnapshotProjection{})
		if !errors.Is(actErr, ErrViewPrivilegedForbidden) {
			t.Fatalf("expected ErrViewPrivilegedForbidden for %s, got %v", priv, actErr)
		}
	}

	// 5. Closing sidebar Browser App MUST leave managed Playwright browser alive and user browser untouched!
	report := coord.CloseSideView()
	if !report.SideViewClosed || !report.CaptureStopped || report.TabsUnbound != 1 || !report.ManagedBrowserStillAlive || !report.UserBrowserUntouched {
		t.Fatalf("unexpected close report: %+v", report)
	}
	if !mgr.Connected() {
		t.Fatalf("managed Playwright browser was closed when side view closed!")
	}
	// Managed browser continues executing on-demand snapshots normally after side view closes.
	snap, err := mgr.Execute(context.Background(), model.BrowserActionRequest{Action: "snapshot", TabID: "tab-0"})
	if err != nil || !snap.OK || !snap.Wrapped {
		t.Fatalf("managed browser snapshot after side view close failed: resp=%+v err=%v", snap, err)
	}

	// 6. Re-open and close directly via SidebarManager.CloseApp (user clicking X button) -> lifecycle hook unbinds cleanly!
	st2, err := coord.OpenForTab("tab-0", "Guide", "https://docs.example/guide", BrowserModeSideInteractive, ViewSnapshotProjection{}, false)
	if err != nil || !st2.SideViewOpen {
		t.Fatalf("re-open failed: %+v err=%v", st2, err)
	}
	sidebar.CloseApp("browser-companion")
	afterClose := coord.State()
	if afterClose.SideViewOpen || !afterClose.CaptureStopped || afterClose.CaptureStopReason != CaptureStopViewClosed || !afterClose.ManagedBrowserAlive {
		t.Fatalf("lifecycle hook did not cleanly unbind/stop capture on direct SidebarManager.CloseApp: %+v", afterClose)
	}
	tab, _ := mgr.ActiveTab()
	if tab.BoundViewID != "" {
		t.Fatalf("expected tab BoundViewID cleared on sidebar CloseApp, got %q", tab.BoundViewID)
	}
}

// TestP404_V404_LocalInteractiveFramesAndCaptureCircuitBreaker verifies D94/D151/V4-04:
// interactive frames are strictly local-display-only (FramesSentToModel == 0), and focus loss,
// cross-origin navigation, or password/restricted/unmaskable regions halt capture immediately.
func TestP404_V404_LocalInteractiveFramesAndCaptureCircuitBreaker(t *testing.T) {
	mgr := newTestPlaywrightManager(t)
	_, _ = mgr.Execute(context.Background(), model.BrowserActionRequest{Action: "navigate", URL: "https://docs.example/guide"})

	sidebar := NewSidebarManager(NewFakeWebViewBackend())
	defer sidebar.CloseAll()

	coord, err := NewBrowserAppCoordinator(BrowserAppOptions{
		Sidebar:            sidebar,
		Browser:            mgr,
		WebViewUserDataDir: filepath.Join(t.TempDir(), "mygo-userdata"),
		InteractiveAllowed: true,
	})
	if err != nil {
		t.Fatalf("NewBrowserAppCoordinator: %v", err)
	}

	st, err := coord.OpenForTab("tab-0", "Interactive", "https://docs.example/guide", BrowserModeSideInteractive, ViewSnapshotProjection{}, false)
	if err != nil || st.Mode != BrowserModeSideInteractive {
		t.Fatalf("OpenForTab interactive failed: %+v err=%v", st, err)
	}

	// Local frames render ONLY locally with 0 frames sent to model!
	for i := 1; i <= 3; i++ {
		metrics, fErr := coord.RenderLocalInteractiveFrame([]byte("png-frame"), 800, 600, false)
		if fErr != nil || metrics.LocalFramesRendered != i || metrics.FramesSentToModel != 0 || !metrics.LocalDisplayOnly {
			t.Fatalf("local frame %d failed: %+v err=%v", i, metrics, fErr)
		}
	}
	// Attempting to push interactive preview frames to model MUST be rejected!
	if _, fErr := coord.RenderLocalInteractiveFrame([]byte("png-frame"), 800, 600, true); !errors.Is(fErr, ErrModelFramePushForbidden) {
		t.Fatalf("expected ErrModelFramePushForbidden when forwardToModel=true, got %v", fErr)
	}

	// On-demand snapshot works when safe & focused.
	snap, sErr := coord.RequestOnDemandSnapshot(context.Background(), "tab-0")
	if sErr != nil || !snap.OK || !strings.Contains(snap.Content, `trust="untrusted"`) {
		t.Fatalf("on-demand snapshot failed: resp=%+v err=%v", snap, sErr)
	}

	// 1. Focus loss halts local frame capture and blocks snapshot capture.
	stBlur := coord.HandleFocusLost(BlurToOtherApp)
	if !stBlur.CaptureStopped || stBlur.CaptureStopReason != CaptureStopFocusLost || stBlur.FramesSentToModel != 0 {
		t.Fatalf("expected focus loss to halt capture: %+v", stBlur)
	}
	if _, fErr := coord.RenderLocalInteractiveFrame([]byte("png-frame"), 800, 600, false); !errors.Is(fErr, ErrBrowserAppCaptureStopped) {
		t.Fatalf("expected ErrBrowserAppCaptureStopped after focus loss, got %v", fErr)
	}
	if _, sErr := coord.RequestOnDemandSnapshot(context.Background(), "tab-0"); !errors.Is(sErr, ErrBrowserAppCaptureStopped) {
		t.Fatalf("expected snapshot blocked after focus loss, got %v", sErr)
	}

	// 2. Re-open and hit password / unmaskable sensitive region -> degrades to read-only status & stops capture.
	_, _ = coord.OpenForTab("tab-0", "Interactive", "https://docs.example/guide", BrowserModeSideInteractive, ViewSnapshotProjection{}, false)
	stSens := coord.HandleSensitiveRegion(ControlPassword, false)
	if !stSens.CaptureStopped || stSens.CaptureStopReason != CaptureStopPasswordField || stSens.Mode != BrowserModeReadOnlyStatus || !stSens.Degraded {
		t.Fatalf("expected password field to halt capture & degrade to read-only: %+v", stSens)
	}
	if _, sErr := coord.RequestOnDemandSnapshot(context.Background(), "tab-0"); !errors.Is(sErr, ErrBrowserAppCaptureStopped) {
		t.Fatalf("expected snapshot blocked on password field, got %v", sErr)
	}

	// 3. Re-open and navigate cross-origin -> halts capture & degrades.
	_, _ = coord.OpenForTab("tab-0", "Interactive", "https://docs.example/guide", BrowserModeSideInteractive, ViewSnapshotProjection{}, false)
	stOrig := coord.HandleOriginChanged("https://other-origin.example/login")
	if !stOrig.CaptureStopped || stOrig.CaptureStopReason != CaptureStopOriginChanged || stOrig.Mode != BrowserModeReadOnlyStatus {
		t.Fatalf("expected origin change to halt capture & degrade: %+v", stOrig)
	}
}

// TestP404_V404_DegradedWebViewFallbackMasterTakeoverAndD158Matrix verifies degraded fallback when
// WebView is unavailable, master takeover/tab-switch coordination, and the D158 platform matrix.
func TestP404_V404_DegradedWebViewFallbackMasterTakeoverAndD158Matrix(t *testing.T) {
	mgr := newTestPlaywrightManager(t)
	_, _ = mgr.Execute(context.Background(), model.BrowserActionRequest{Action: "navigate", URL: "https://docs.example/guide"})

	// Unavailable desktop WebView backend -> degrades gracefully to BrowserModeReadOnlyStatus while Playwright stays live!
	sidebar := NewSidebarManager(UnavailableWebViewBackend{Reason: "no native webview in headless Linux"})
	defer sidebar.CloseAll()

	coord, err := NewBrowserAppCoordinator(BrowserAppOptions{
		Sidebar:            sidebar,
		Browser:            mgr,
		WebViewUserDataDir: filepath.Join(t.TempDir(), "mygo-userdata"),
		InteractiveAllowed: true,
	})
	if err != nil {
		t.Fatalf("NewBrowserAppCoordinator: %v", err)
	}

	st, err := coord.OpenForTab("tab-0", "Guide", "https://docs.example/guide", BrowserModeSideInteractive, ViewSnapshotProjection{}, false)
	if err != nil {
		t.Fatalf("OpenForTab in degraded mode should succeed with fallback: %v", err)
	}
	if !st.Degraded || st.Mode != BrowserModeReadOnlyStatus || !st.ManagedBrowserAlive {
		t.Fatalf("expected degraded readonly_status with live managed browser: %+v", st)
	}

	// Master takeover through coordinator blocks Dot clicks; handback restores Dot control with snapshot.
	taken, err := coord.MasterTakeover("tab-0", "master filling credentials")
	if err != nil || taken.Controller != browser.ControllerMaster {
		t.Fatalf("MasterTakeover failed: %+v err=%v", taken, err)
	}
	if _, clickErr := mgr.Execute(context.Background(), model.BrowserActionRequest{Action: "click", Target: "btn-1"}); !errors.Is(clickErr, browser.ErrMasterInControl) {
		t.Fatalf("expected ErrMasterInControl after MasterTakeover, got %v", clickErr)
	}
	released, snap, err := coord.MasterHandback(context.Background(), "tab-0", true)
	if err != nil || released.Controller != browser.ControllerDot || snap == "" {
		t.Fatalf("MasterHandback failed: %+v snap=%q err=%v", released, snap, err)
	}

	// Verify D158 platform verification matrix separates automated vs 待实测 per platform.
	matrix := BuildPlatformVerificationMatrix()
	if len(matrix.AutomatedChecks) < 5 || len(matrix.RealMachineGaps) < 6 {
		t.Fatalf("unexpected D158 verification matrix sizes: auto=%d gaps=%d", len(matrix.AutomatedChecks), len(matrix.RealMachineGaps))
	}
	for _, g := range matrix.RealMachineGaps {
		if g.Status != "待实测" {
			t.Fatalf("expected real-machine gap marked 待实测 per D158, got %+v", g)
		}
	}
}

// TestP404_UIVerifierRegressions covers verifier #112 item 4:
// - RequestOnDemandSnapshot fails closed after CloseSideView / RenderProcessGone and checks ExpectedOrigin
// - Reopening OpenForTab cleanly unbinds prior ViewID from old tabs
func TestP404_UIVerifierRegressions(t *testing.T) {
	mgr := newTestPlaywrightManager(t)
	_, _ = mgr.Execute(context.Background(), model.BrowserActionRequest{Action: "navigate", URL: "https://docs.example/guide"})

	sidebar := NewSidebarManager(NewFakeWebViewBackend())
	defer sidebar.CloseAll()

	coord, err := NewBrowserAppCoordinator(BrowserAppOptions{
		Sidebar:            sidebar,
		Browser:            mgr,
		WebViewUserDataDir: filepath.Join(t.TempDir(), "mygo-userdata"),
		InteractiveAllowed: true,
	})
	if err != nil {
		t.Fatalf("NewBrowserAppCoordinator: %v", err)
	}

	st1, err := coord.OpenForTab("tab-0", "Guide", "https://docs.example/guide", BrowserModeSnapshotLocate, ViewSnapshotProjection{}, false)
	if err != nil {
		t.Fatalf("OpenForTab tab-0: %v", err)
	}

	// 1. After CloseSideView, RequestOnDemandSnapshot MUST fail closed!
	coord.CloseSideView()
	if _, sErr := coord.RequestOnDemandSnapshot(context.Background(), "tab-0"); !errors.Is(sErr, ErrBrowserAppCaptureStopped) {
		t.Fatalf("expected ErrBrowserAppCaptureStopped after CloseSideView, got %v", sErr)
	}

	// 2. Re-open on tab-0, then simulate managed browser navigating cross-origin without notifying UI ->
	//    RequestOnDemandSnapshot passes ExpectedOrigin and fails with browser.ErrOriginMismatch!
	st2, err := coord.OpenForTab("tab-0", "Guide", "https://docs.example/guide", BrowserModeSnapshotLocate, ViewSnapshotProjection{}, false)
	if err != nil || st2.ViewID == st1.ViewID {
		t.Fatalf("re-open tab-0: st2=%+v err=%v", st2, err)
	}
	_, _ = mgr.SwitchActiveTab("tab-1", "https://evil-other.example/secret", "Other")
	_, _ = mgr.BindSideView("tab-1", st2.ViewID)
	if _, sErr := coord.RequestOnDemandSnapshot(context.Background(), "tab-1"); !errors.Is(sErr, browser.ErrOriginMismatch) {
		t.Fatalf("expected ErrOriginMismatch when managed browser origin differs from boundOrigin, got %v", sErr)
	}

	// 3. Reopening OpenForTab on tab-1 cleanly unbinds prior ViewID from tab-0 (no leaked BoundViewID)!
	_, _ = mgr.SwitchActiveTab("tab-0", "https://docs.example/guide", "Guide")
	_, err = coord.OpenForTab("tab-0", "Guide", "https://docs.example/guide", BrowserModeSnapshotLocate, ViewSnapshotProjection{}, false)
	if err != nil {
		t.Fatalf("OpenForTab tab-0 again: %v", err)
	}
	// Close and open on tab-1 with a fresh viewID -> tab-0 must not retain a stale BoundViewID!
	_, _ = mgr.SwitchActiveTab("tab-1", "https://other.example/page", "Other")
	st3, err := coord.OpenForTab("tab-1", "Other", "https://other.example/page", BrowserModeSnapshotLocate, ViewSnapshotProjection{}, false)
	if err != nil {
		t.Fatalf("OpenForTab tab-1: %v", err)
	}
	for _, tab := range mgr.ListManagedTabs() {
		if tab.TabID == "tab-0" && tab.BoundViewID != "" {
			t.Fatalf("expected prior tab-0 BoundViewID cleared after OpenForTab on tab-1, got %+v", tab)
		}
		if tab.TabID == "tab-1" && tab.BoundViewID != st3.ViewID {
			t.Fatalf("expected tab-1 bound to %s, got %+v", st3.ViewID, tab)
		}
	}

	// 4. Simulated render process crash fails closed on RequestOnDemandSnapshot!
	coord.handleSidebarLifecycle("crash", st3.ViewID, "browser-companion")
	if _, sErr := coord.RequestOnDemandSnapshot(context.Background(), "tab-1"); !errors.Is(sErr, ErrBrowserAppCaptureStopped) {
		t.Fatalf("expected ErrBrowserAppCaptureStopped after render process crash, got %v", sErr)
	}
}

// TestP404_ReviewFix_SameOriginOpenForTabLifecycleUnbindAndMasterSwitchTab verifies:
//  1. Same-origin OpenForTab rebuilds a fresh panel (rotates ViewID, updates URL & GrantedObjects),
//  2. "origin_changed" and "crash" lifecycle callbacks unbind ViewID on browser.Manager,
//     and reopening OpenForTab rebuilds cleanly instead of reusing a revoked/crashed panel,
//  3. MasterSwitchTab halts capture and degrades to read-only status on empty origin (about:blank)
//     and on same-origin cross-tab switches.
func TestP404_ReviewFix_SameOriginOpenForTabLifecycleUnbindAndMasterSwitchTab(t *testing.T) {
	mgr := newTestPlaywrightManager(t)
	_, _ = mgr.Execute(context.Background(), model.BrowserActionRequest{Action: "navigate", URL: "https://docs.example/page-a"})

	sidebar := NewSidebarManager(NewFakeWebViewBackend())
	defer sidebar.CloseAll()

	coord, err := NewBrowserAppCoordinator(BrowserAppOptions{
		Sidebar:            sidebar,
		Browser:            mgr,
		WebViewUserDataDir: filepath.Join(t.TempDir(), "mygo-userdata"),
		InteractiveAllowed: true,
	})
	if err != nil {
		t.Fatalf("NewBrowserAppCoordinator: %v", err)
	}

	// 1. Open tab-0 at https://docs.example/page-a, then switch to tab-1 on same origin /page-b.
	st1, err := coord.OpenForTab("tab-0", "Page A", "https://docs.example/page-a", BrowserModeSideInteractive, ViewSnapshotProjection{}, false)
	if err != nil || !st1.SideViewOpen {
		t.Fatalf("OpenForTab tab-0: st=%+v err=%v", st1, err)
	}
	_, _ = mgr.SwitchActiveTab("tab-1", "https://docs.example/page-b", "Page B")
	st2, err := coord.OpenForTab("tab-1", "Page B", "https://docs.example/page-b", BrowserModeSideInteractive, ViewSnapshotProjection{}, false)
	if err != nil {
		t.Fatalf("OpenForTab same-origin tab-1: %v", err)
	}
	if st2.ViewID == st1.ViewID {
		t.Fatalf("expected rotated ViewID on same-origin tab/path switch, still got %q", st2.ViewID)
	}
	snap2, ok := sidebar.PanelForViewID(st2.ViewID)
	if !ok || snap2.CurrentURL != "https://docs.example/page-b" {
		t.Fatalf("expected sidebar panel navigated to /page-b, got snap=%+v ok=%v", snap2, ok)
	}
	bind2, ok := sidebar.BindingFor("browser-companion")
	if !ok || !bind2.GrantedObjects["tab-1"] || bind2.GrantedObjects["tab-0"] {
		t.Fatalf("expected GrantedObjects updated to tab-1 only, got %+v ok=%v", bind2, ok)
	}

	// 2. Cross-origin in-page navigation ("origin_changed") unbinds ViewID and revokes binding;
	//    reopening OpenForTab for the original origin rebuilds a fresh non-revoked panel.
	sidebar.handleDidNavigate(st2.ViewID, "https://evil.example/phish")
	activeTab, _ := mgr.ActiveTab()
	if activeTab.BoundViewID != "" {
		t.Fatalf("expected BoundViewID cleared on origin_changed, got %q", activeTab.BoundViewID)
	}
	if stAfterOrig := coord.State(); !stAfterOrig.CaptureStopped || stAfterOrig.CaptureStopReason != CaptureStopOriginChanged || stAfterOrig.Mode != BrowserModeReadOnlyStatus {
		t.Fatalf("expected capture stopped & readonly after origin_changed, got %+v", stAfterOrig)
	}
	st3, err := coord.OpenForTab("tab-1", "Page B", "https://docs.example/page-b", BrowserModeSideInteractive, ViewSnapshotProjection{}, false)
	if err != nil {
		t.Fatalf("reopen after origin_changed: %v", err)
	}
	if st3.ViewID == st2.ViewID || st3.Degraded || st3.CaptureStopped || st3.Mode != BrowserModeSideInteractive {
		t.Fatalf("expected clean rebuilt panel after origin_changed reopen, got %+v", st3)
	}
	bind3, ok := sidebar.BindingFor("browser-companion")
	if !ok || bind3.Revoked || bind3.Origin != "https://docs.example" {
		t.Fatalf("expected fresh non-revoked binding after reopen, got %+v ok=%v", bind3, ok)
	}

	// 3. Render process crash ("crash") unbinds ViewID; reopening same-origin rebuilds healthy panel.
	sidebar.handleRenderProcessGone(st3.ViewID, "renderer killed")
	activeTab, _ = mgr.ActiveTab()
	if activeTab.BoundViewID != "" {
		t.Fatalf("expected BoundViewID cleared on crash, got %q", activeTab.BoundViewID)
	}
	st4, err := coord.OpenForTab("tab-1", "Page B", "https://docs.example/page-b", BrowserModeSideInteractive, ViewSnapshotProjection{}, false)
	if err != nil {
		t.Fatalf("reopen after crash: %v", err)
	}
	if st4.ViewID == st3.ViewID || st4.Degraded || st4.CaptureStopped || st4.Mode != BrowserModeSideInteractive {
		t.Fatalf("expected clean rebuilt panel after crash reopen, got %+v", st4)
	}

	// 4. MasterSwitchTab to empty origin (about:blank) halts capture & degrades to readonly_status.
	if _, err := coord.MasterSwitchTab("tab-2", "about:blank", "Blank"); err != nil {
		t.Fatalf("MasterSwitchTab about:blank: %v", err)
	}
	stBlank := coord.State()
	if !stBlank.CaptureStopped || stBlank.CaptureStopReason != CaptureStopOriginChanged || stBlank.Mode != BrowserModeReadOnlyStatus || !stBlank.Degraded {
		t.Fatalf("expected capture stopped & degraded on about:blank switch, got %+v", stBlank)
	}
	if _, fErr := coord.RenderLocalInteractiveFrame([]byte("frame"), 100, 100, false); fErr == nil {
		t.Fatalf("expected local interactive frame blocked after about:blank tab switch")
	}

	// 5. MasterSwitchTab to a different tab on the SAME origin also halts capture & degrades to readonly_status.
	_, _ = mgr.SwitchActiveTab("tab-0", "https://docs.example/page-a", "Page A")
	if _, err := coord.OpenForTab("tab-0", "Page A", "https://docs.example/page-a", BrowserModeSideInteractive, ViewSnapshotProjection{}, false); err != nil {
		t.Fatalf("reopen tab-0: %v", err)
	}
	if _, err := coord.MasterSwitchTab("tab-3", "https://docs.example/other", "Other Same-Origin Tab"); err != nil {
		t.Fatalf("MasterSwitchTab same-origin tab-3: %v", err)
	}
	stSameOrig := coord.State()
	if !stSameOrig.CaptureStopped || stSameOrig.Mode != BrowserModeReadOnlyStatus || !stSameOrig.Degraded {
		t.Fatalf("expected capture stopped & degraded on same-origin cross-tab switch, got %+v", stSameOrig)
	}
	if _, fErr := coord.RenderLocalInteractiveFrame([]byte("frame"), 100, 100, false); fErr == nil {
		t.Fatalf("expected local interactive frame blocked after same-origin cross-tab switch")
	}
}
