package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"dorothy/internal/browser"
	"dorothy/internal/core"
	"dorothy/internal/model"
)

func p405UIWaitCond(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func p405UIHTTPDo(t *testing.T, addr, token, method, path string, body any) (*http.Response, []byte) {
	t.Helper()
	var reqBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", method, path, err)
		}
		reqBody = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, addr+path, reqBody)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("http %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response %s %s: %v", method, path, err)
	}
	return resp, raw
}

// TestP405_V405_DesktopOfflineSettingsHistoryArtifactsForegroundReturnAndExitBoundary
// verifies the V4-05 desktop acceptance criteria on a live local Core (D152, D158):
//   - Offline model-free settings repair & history readback via RemoteBridge.
//   - Deliverable / artifact refs remain locatable in Kanban without re-executing work.
//   - Foreground return from side app / narrow overlay preserves draft, attachment, and scroll.
//   - Exit boundary: closing the desktop client detaches cleanly WITHOUT stopping Core
//     or losing tasks/reminders; re-attaching sees the exact same Core InstanceID;
//     stopping Core transitions desktop to core_offline preserving unsent draft and
//     auto-reconnects cleanly after Core restarts.
func TestP405_V405_DesktopOfflineSettingsHistoryArtifactsForegroundReturnAndExitBoundary(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	repoDir := initP306UITempGitRepo(t, map[string]string{
		"cmd/demo/main.go": "package main\n\nfunc main() {}\n",
	})

	// 1. Fresh empty data dir -> real local Core (model-free).
	eng1, _, err := core.StartLocal(ctx, core.LocalOptions{
		DataDir: dataDir,
	})
	if err != nil {
		t.Fatalf("StartLocal eng1: %v", err)
	}
	eng1Closed := false
	t.Cleanup(func() {
		if !eng1Closed {
			_ = eng1.Close()
		}
	})
	firstInstanceID := eng1.InstanceID()
	ipc1 := eng1.IPCInfo()

	// Seed a real deliverable file, completed task with artifact evidence, active task, and reminder.
	artifactFile := filepath.Join(repoDir, "cmd", "demo", "main.go")
	if err := os.WriteFile(artifactFile, []byte("package main\n\n// P4-05 verified deliverable\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("update deliverable file: %v", err)
	}
	for _, spec := range []model.TaskCreateRequest{
		{ID: "task-p405-ui-dlv", Title: "桌面产物定位验证", RootPath: repoDir},
		{ID: "task-p405-ui-live", Title: "客户端退出保活任务", RootPath: repoDir},
	} {
		resp, raw := p405UIHTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/tasks", spec)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create task %s: %d %s", spec.ID, resp.StatusCode, string(raw))
		}
	}
	repResp, repRaw := p405UIHTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/tasks/task-p405-ui-dlv/report", map[string]any{
		"note":     "deliverable verified offline",
		"evidence": artifactFile + " | commit:local-worktree",
	})
	if repResp.StatusCode != http.StatusOK {
		t.Fatalf("report deliverable: %d %s", repResp.StatusCode, string(repRaw))
	}
	compResp, compRaw := p405UIHTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/tasks/task-p405-ui-dlv/complete", map[string]any{
		"note": "completed deliverable",
	})
	if compResp.StatusCode != http.StatusOK {
		t.Fatalf("complete deliverable: %d %s", compResp.StatusCode, string(compRaw))
	}
	remResp, remRaw := p405UIHTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/reminders", model.ReminderAddRequest{
		Text: "桌面离线日常提醒",
		When: "+2h",
	})
	if remResp.StatusCode != http.StatusCreated {
		t.Fatalf("create reminder: %d %s", remResp.StatusCode, string(remRaw))
	}

	// 2. Attach desktop client via RemoteBridge to the running Core.
	rb1, err := NewRemoteBridge(ctx, RemoteBridgeOptions{
		DataDir:           dataDir,
		ClientID:          "desktop-p405-client-1",
		Kind:              model.ClientKindDesktop,
		ReconnectInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewRemoteBridge rb1: %v", err)
	}
	rb1Closed := false
	t.Cleanup(func() {
		if !rb1Closed {
			_ = rb1.Close()
		}
	})
	if rb1.InstanceID() != firstInstanceID {
		t.Fatalf("desktop attached to wrong InstanceID: got %q want %q", rb1.InstanceID(), firstInstanceID)
	}

	st := NewState(rb1)
	fakeWV := NewFakeWebViewBackend()
	st.SetWebViewBackend(fakeWV)
	defer st.Shutdown()

	// 3. Offline model-free settings repair via shared Core IPC path (zero model connected).
	snap0 := rb1.Snapshot()
	if snap0.Status.AgentConnected {
		t.Fatal("expected model-free Core with AgentConnected=false")
	}
	if _, err := st.OpenSystemApp(SystemAppSettingsID); err != nil {
		t.Fatalf("OpenSystemApp settings offline: %v", err)
	}
	cfgResp, cfgRaw := p405UIHTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodPost, "/v1/config", map[string]any{
		"theme":     "dark",
		"font_size": 16,
	})
	if cfgResp.StatusCode != http.StatusOK || !strings.Contains(string(cfgRaw), `"dark"`) {
		t.Fatalf("offline settings repair failed: %d %s", cfgResp.StatusCode, string(cfgRaw))
	}

	// 4. Offline history readback & deliverable artifact ref verification.
	histResp, histRaw := p405UIHTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodGet, "/v1/history/recent?limit=10", nil)
	if histResp.StatusCode != http.StatusOK {
		t.Fatalf("offline history readback failed: %d %s", histResp.StatusCode, string(histRaw))
	}
	if _, err := st.OpenSystemApp(SystemAppBoardID); err != nil {
		t.Fatalf("OpenSystemApp board offline: %v", err)
	}
	dlvResp, dlvRaw := p405UIHTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodGet, "/v1/tasks/task-p405-ui-dlv", nil)
	if dlvResp.StatusCode != http.StatusOK || !strings.Contains(string(dlvRaw), "main.go") || !strings.Contains(string(dlvRaw), `"completed"`) {
		t.Fatalf("deliverable ref not locatable in task inspect: %d %s", dlvResp.StatusCode, string(dlvRaw))
	}

	// 5. Foreground return: preserve unsent chat draft, artifact attachment, and scroll state across narrow switch.
	const draftText = "P4-05 前台输入草稿：返回对话不能中断"
	st.SetChatDraft(draftText)
	st.AddAttachments([]string{artifactFile}, attachFile)
	st.mu.Lock()
	st.chatFollowEnd = false
	st.chatScrollSavedRow = 4
	st.mu.Unlock()

	ttNarrow := ui.NewTester(st.Render, 640, 780)
	ttNarrow.Frame()
	if err := ttNarrow.Click("返回对话"); err != nil {
		t.Fatalf("click 返回对话 on narrow screen: %v", err)
	}
	ttNarrow.Frame()
	if st.ChatDraft() != draftText {
		t.Fatalf("foreground return lost chat draft: got %q want %q", st.ChatDraft(), draftText)
	}
	st.mu.Lock()
	gotAttachments := append([]ComposerAttachment(nil), st.attachments...)
	gotFollow := st.chatFollowEnd
	gotScroll := st.chatScrollSavedRow
	st.mu.Unlock()
	if len(gotAttachments) != 1 || gotAttachments[0].Path != filepath.Clean(artifactFile) {
		t.Fatalf("foreground return lost artifact attachment: %+v", gotAttachments)
	}
	if gotFollow || gotScroll != 4 {
		t.Fatalf("foreground return lost scroll position: follow=%v row=%d", gotFollow, gotScroll)
	}

	// 6. Exit boundary: closing desktop RemoteBridge MUST NOT stop Core or drop active tasks!
	if err := rb1.Close(); err != nil {
		t.Fatalf("Close desktop rb1: %v", err)
	}
	rb1Closed = true

	// Core must still answer /v1/status with the exact same InstanceID and active task intact.
	stResp, stRaw := p405UIHTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodGet, "/v1/status", nil)
	if stResp.StatusCode != http.StatusOK || !strings.Contains(string(stRaw), firstInstanceID) {
		t.Fatalf("closing desktop client stopped or disrupted Core: %d %s", stResp.StatusCode, string(stRaw))
	}
	liveResp, liveRaw := p405UIHTTPDo(t, ipc1.Addr, ipc1.Token, http.MethodGet, "/v1/tasks/task-p405-ui-live", nil)
	if liveResp.StatusCode != http.StatusOK || strings.Contains(string(liveRaw), `"cancelled"`) {
		t.Fatalf("closing desktop client dropped active task: %d %s", liveResp.StatusCode, string(liveRaw))
	}

	// Re-attach a fresh desktop client -> binds to the STILL-RUNNING Core (same InstanceID).
	rb2, err := NewRemoteBridge(ctx, RemoteBridgeOptions{
		DataDir:           dataDir,
		ClientID:          "desktop-p405-client-2",
		Kind:              model.ClientKindDesktop,
		ReconnectInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewRemoteBridge rb2: %v", err)
	}
	defer func() { _ = rb2.Close() }()
	if rb2.InstanceID() != firstInstanceID {
		t.Fatalf("re-attached desktop saw different InstanceID: got %q want %q", rb2.InstanceID(), firstInstanceID)
	}

	st2 := NewState(rb2)
	st2.SetWebViewBackend(NewFakeWebViewBackend())
	defer st2.Shutdown()
	st2.SetChatDraft("重启期间保留的桌面草稿")

	evCh, unsub := rb2.Subscribe()
	defer unsub()
	go func() {
		for ev := range evCh {
			if st2.ApplyEvent(ev) {
				st2.Hydrate(rb2.Snapshot())
			}
		}
	}()

	// 7. Stopping Core transitions desktop to core_offline preserving draft; restarting Core reconnects cleanly.
	if err := eng1.Close(); err != nil {
		t.Fatalf("Close eng1: %v", err)
	}
	eng1Closed = true

	p405UIWaitCond(t, 3*time.Second, "desktop enters core_offline", func() bool {
		return !rb2.Connected() && st2.CoreOffline()
	})
	if st2.ChatDraft() != "重启期间保留的桌面草稿" {
		t.Fatalf("desktop lost draft while Core offline: %q", st2.ChatDraft())
	}

	eng2, _, err := core.StartLocal(ctx, core.LocalOptions{
		DataDir: dataDir,
	})
	if err != nil {
		t.Fatalf("StartLocal eng2: %v", err)
	}
	defer func() { _ = eng2.Close() }()

	p405UIWaitCond(t, 4*time.Second, "desktop reconnects to restarted Core", func() bool {
		return rb2.Connected() && rb2.InstanceID() == eng2.InstanceID() && rb2.InstanceID() != firstInstanceID
	})
	reconnectedSnap := rb2.Snapshot()
	st2.Hydrate(reconnectedSnap)
	if st2.ErrorBanner() != "" {
		t.Fatalf("expected stale offline error banner cleared after reconnect, got %q", st2.ErrorBanner())
	}
	if reconnectedSnap.Config.Theme != "dark" || reconnectedSnap.Config.FontSize != 16 {
		t.Fatalf("repaired settings not reflected after restart: theme=%q font=%d",
			reconnectedSnap.Config.Theme, reconnectedSnap.Config.FontSize)
	}
	if len(reconnectedSnap.Reminders) != 1 {
		t.Fatalf("expected 1 reminder across restart (zero duplicates), got %d", len(reconnectedSnap.Reminders))
	}
	if len(reconnectedSnap.Tasks) != 2 {
		t.Fatalf("expected 2 persisted tasks across restart, got %d", len(reconnectedSnap.Tasks))
	}
}

// TestP405_V405_BrowserFallbackDegradationAndOffscreenPNGLayoutMatrix verifies:
//   - Browser capability unavailability degrades cleanly without crashing desktop,
//     touching the user's personal browser, or elevating WebView privileges (D152).
//   - Unavailable WebView runtime degrades cleanly to recovery view without stopping Core.
//   - Offscreen PNG verification across 3-pane (1440x900 light & dark), narrow (640x780),
//     compact mini-butler (460x780 via RenderViewPNG), and offline recovery layouts produces
//     valid non-blank PNGs with zero topbar overlap or clipping.
func TestP405_V405_BrowserFallbackDegradationAndOffscreenPNGLayoutMatrix(t *testing.T) {
	// 1. Browser fallback when interactive capture is disabled & when WebView is unavailable.
	t.Run("BrowserAndWebViewDegradation", func(t *testing.T) {
		unavailableMgr := browser.NewManagerWithTransport(browser.ManagerOptions{
			DataDir: t.TempDir(),
		}, func(context.Context) (mcp.Transport, error) {
			return nil, errors.New("playwright_mcp_unavailable_in_sandbox")
		})
		defer func() { _ = unavailableMgr.Close() }()

		// Executing a browser action when Playwright is unavailable must return an error, never fabricate success.
		if _, err := unavailableMgr.Execute(context.Background(), model.BrowserActionRequest{
			Action: "navigate",
			URL:    "https://example.com",
		}); err == nil {
			t.Fatal("expected explicit error when browser transport is unavailable")
		}

		// With UnavailableWebViewBackend on a managed tab, BrowserAppCoordinator degrades cleanly to read-only status
		// without panicking, forwarding frames to the model, or touching the user's personal browser.
		mgr := newTestPlaywrightManager(t)
		if _, err := mgr.Execute(context.Background(), model.BrowserActionRequest{
			Action: "navigate",
			URL:    "https://docs.example/guide",
		}); err != nil {
			t.Fatalf("initial navigate for degraded side view: %v", err)
		}

		degradedSidebar := NewSidebarManager(UnavailableWebViewBackend{Reason: "webview2_missing_in_env"})
		defer degradedSidebar.CloseAll()

		coord, err := NewBrowserAppCoordinator(BrowserAppOptions{
			Sidebar:            degradedSidebar,
			Browser:            mgr,
			WebViewUserDataDir: filepath.Join(t.TempDir(), "mygo-userdata"),
			InteractiveAllowed: false,
		})
		if err != nil {
			t.Fatalf("NewBrowserAppCoordinator degraded: %v", err)
		}
		bState, err := coord.OpenForTab("tab-0", "Guide", "https://docs.example/guide", BrowserModeSideInteractive, ViewSnapshotProjection{}, false)
		if err != nil {
			t.Fatalf("OpenForTab degraded should fall back cleanly, got err: %v", err)
		}
		if bState.Mode != BrowserModeReadOnlyStatus {
			t.Fatalf("degraded browser expected BrowserModeReadOnlyStatus, got %q (%+v)", bState.Mode, bState)
		}
		if !bState.ProfileIsolation.IsolatedFromUserBrowser || !bState.ProfileIsolation.IsolatedFromWebViewStore {
			t.Fatalf("profile isolation violated in degraded mode: %+v", bState.ProfileIsolation)
		}
		if !bState.Degraded || bState.FramesSentToModel != 0 {
			t.Fatalf("expected Degraded=true and FramesSentToModel=0 when WebView/interactive unavailable: %+v", bState)
		}

		// Closing browser side view leaves managed and user browser untouched and cleanly unbinds.
		closedReport := coord.CloseSideView()
		if !closedReport.SideViewClosed || !closedReport.ManagedBrowserStillAlive || !closedReport.UserBrowserUntouched {
			t.Fatalf("expected SideViewClosed, ManagedBrowserStillAlive, UserBrowserUntouched after CloseSideView: %+v", closedReport)
		}

		// Also verify system settings app renders degraded recovery fallback cleanly when WebView is unavailable.
		stDeg := NewState(newFakeBridge(p90WorkbenchSnapshot(false)))
		stDeg.SetWebViewBackend(UnavailableWebViewBackend{Reason: "webview2_missing_in_env"})
		defer stDeg.Shutdown()
		if _, err := stDeg.OpenSystemApp(SystemAppSettingsID); err != nil {
			t.Fatalf("OpenSystemApp degraded recovery failed: %v", err)
		}
		ttDeg := ui.NewTester(stDeg.Render, 960, 720)
		ttDeg.Frame()
		if stDeg.Sidebar().Snapshot().ActiveAppID != SystemAppSettingsID {
			t.Fatalf("expected degraded side pane active for settings, got %q", stDeg.Sidebar().Snapshot().ActiveAppID)
		}
	})

	// 2. Offscreen PNG layout matrix: 3-pane, narrow, compact, and offline recovery.
	t.Run("OffscreenPNGLayoutMatrix", func(t *testing.T) {
		outDir := t.TempDir()
		start := time.Now()

		// A. 1440x900 Light 3-pane workbench (with Board side app) + zero topbar overlap assertion.
		stLight := NewState(newFakeBridge(p90WorkbenchSnapshot(false)))
		stLight.SetWebViewBackend(NewFakeWebViewBackend())
		defer stLight.Shutdown()
		if _, err := stLight.OpenSystemApp(SystemAppBoardID); err != nil {
			t.Fatalf("OpenSystemApp board light: %v", err)
		}
		ttLight := ui.NewTester(stLight.Render, WorkbenchReferenceWidth, WorkbenchReferenceHeight)
		ttLight.Frame()
		assertNoPairwiseOverlap(t, ttLight, []string{"桃乐丝", "应用目录", "收起目录", "刷新", "固定", "关闭当前视图", "最小化", "最大化或还原", "收起到托盘"}, WorkbenchReferenceWidth, TopBarHeight)

		p3PaneLight := filepath.Join(outDir, "p405-3pane-light-1440x900.png")
		if err := RenderSideAppPNG(p90WorkbenchSnapshot(false), SystemAppBoardID, NewFakeWebViewBackend(), WorkbenchReferenceWidth, WorkbenchReferenceHeight, p3PaneLight); err != nil {
			t.Fatalf("RenderSideAppPNG 3-pane light: %v", err)
		}
		assertValidNonBlankPNG(t, p3PaneLight, WorkbenchReferenceWidth, WorkbenchReferenceHeight)

		// B. 1440x900 Dark 3-pane workbench (Kanban) + zero topbar overlap assertion.
		stDark := NewState(newFakeBridge(p90WorkbenchSnapshot(true)))
		stDark.SetWebViewBackend(NewFakeWebViewBackend())
		defer stDark.Shutdown()
		if _, err := stDark.OpenSystemApp(SystemAppBoardID); err != nil {
			t.Fatalf("OpenSystemApp board dark: %v", err)
		}
		ttDark := ui.NewTester(stDark.Render, WorkbenchReferenceWidth, WorkbenchReferenceHeight)
		ttDark.Frame()
		assertNoPairwiseOverlap(t, ttDark, []string{"桃乐丝", "应用目录", "收起目录", "刷新", "固定", "关闭当前视图", "最小化", "最大化或还原", "收起到托盘"}, WorkbenchReferenceWidth, TopBarHeight)

		p3PaneDark := filepath.Join(outDir, "p405-3pane-dark-1440x900.png")
		if err := RenderSideAppPNG(p90WorkbenchSnapshot(true), SystemAppBoardID, NewFakeWebViewBackend(), WorkbenchReferenceWidth, WorkbenchReferenceHeight, p3PaneDark); err != nil {
			t.Fatalf("RenderSideAppPNG 3-pane dark: %v", err)
		}
		assertValidNonBlankPNG(t, p3PaneDark, WorkbenchReferenceWidth, WorkbenchReferenceHeight)

		// C. 640x780 Narrow overlay with zero clipping and accessible 返回对话 button.
		stNarrow := NewState(newFakeBridge(p90WorkbenchSnapshot(false)))
		stNarrow.SetWebViewBackend(NewFakeWebViewBackend())
		defer stNarrow.Shutdown()
		if _, err := stNarrow.OpenSystemApp(SystemAppSettingsID); err != nil {
			t.Fatalf("OpenSystemApp narrow: %v", err)
		}
		ttNarrow := ui.NewTester(stNarrow.Render, 640, 780)
		ttNarrow.Frame()
		if !ttNarrow.HasText("返回对话") {
			t.Fatalf("narrow 640x780 missing 返回对话 button; texts=%v", ttNarrow.Texts())
		}
		pNarrow := filepath.Join(outDir, "p405-narrow-640x780.png")
		if err := RenderSideAppPNG(p90WorkbenchSnapshot(false), SystemAppSettingsID, NewFakeWebViewBackend(), 640, 780, pNarrow); err != nil {
			t.Fatalf("RenderSideAppPNG narrow: %v", err)
		}
		assertValidNonBlankPNG(t, pNarrow, 640, 780)

		// D. 460x780 Compact mini-butler via RenderViewPNG (all built-in overlays).
		pCompact := filepath.Join(outDir, "p405-compact-460x780.png")
		if err := RenderViewPNG(p90WorkbenchSnapshot(false), TabChat, CompactWidth, CompactHeight, pCompact); err != nil {
			t.Fatalf("RenderViewPNG compact chat: %v", err)
		}
		assertValidNonBlankPNG(t, pCompact, CompactWidth, CompactHeight)

		stCompact := NewState(newFakeBridge(p90WorkbenchSnapshot(false)))
		defer stCompact.Shutdown()
		ttCompact := ui.NewTester(stCompact.Render, CompactWidth, CompactHeight)
		ttCompact.Frame()
		assertNoPairwiseOverlap(t, ttCompact, []string{"桃乐丝", "工作台", "最小化", "收起到托盘"}, CompactWidth, TopBarHeight)

		// E. 1440x900 Offline Model-Free Recovery via RenderSideAppPNG.
		offlineSnap := p90WorkbenchSnapshot(false)
		offlineSnap.Status.AgentConnected = false
		offlineSnap.Status.WaitingReason = "所有模型已停用"
		offlineSnap.Status.PendingQueue = 1
		pOffline := filepath.Join(outDir, "p405-offline-recovery-1440x900.png")
		if err := RenderSideAppPNG(offlineSnap, SystemAppSettingsID, NewFakeWebViewBackend(), WorkbenchReferenceWidth, WorkbenchReferenceHeight, pOffline); err != nil {
			t.Fatalf("RenderSideAppPNG offline recovery: %v", err)
		}
		assertValidNonBlankPNG(t, pOffline, WorkbenchReferenceWidth, WorkbenchReferenceHeight)

		var totalBytes int64
		for _, p := range []string{p3PaneLight, p3PaneDark, pNarrow, pCompact, pOffline} {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatalf("stat %s: %v", p, err)
			}
			totalBytes += info.Size()
		}
		t.Logf("P4-05 offscreen PNG matrix: count=5 total_bytes=%d elapsed=%s",
			totalBytes, time.Since(start).Round(time.Millisecond))
	})
}
