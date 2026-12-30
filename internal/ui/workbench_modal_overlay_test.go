package ui

import (
	"testing"

	"github.com/egoist/mygo/ui"
)

func newWorkbenchModalTestState(t *testing.T) *State {
	t.Helper()
	snap := p90WorkbenchSnapshot(false)
	st := NewState(newFakeBridge(snap))
	st.SetWebViewBackend(NewFakeWebViewBackend())
	t.Cleanup(st.Shutdown)

	// Open a side app so the 3-pane workbench renders with catalog search,
	// topbar controls, and a side app that can hold a local draft.
	if _, err := st.Sidebar().OpenExternalApp(SideAppDescriptor{
		AppID:       "mcp-github-pr61",
		Title:       "GitHub PR #61 审阅",
		Subtitle:    "MCP App · GitHub Server",
		Trust:       AppTrustExternal,
		Origin:      MCPAppSandboxOrigin("github", "ui://pr-review/61"),
		ServerLabel: "GitHub Server",
		IsMCPApp:    true,
		WorkspaceID: "ws-main",
		ReadOnly:    true,
	}, st.sanitizedViewProjectionLocked(), false); err != nil {
		t.Fatalf("OpenExternalApp: %v", err)
	}
	return st
}

// assertFocusTrappedInModal verifies that pressing Tab and Shift+Tab never
// moves focus to any background control outside the open modal dialog.
func assertFocusTrappedInModal(t *testing.T, tt *ui.Tester, allowedFocusNames map[string]bool, forbiddenBackgroundNames []string) {
	t.Helper()
	checkFocus := func(step string) {
		t.Helper()
		for _, bg := range forbiddenBackgroundNames {
			if tt.Focused(bg) {
				t.Fatalf("%s: focus escaped modal to background control %q", step, bg)
			}
		}
		if len(allowedFocusNames) > 0 {
			matched := false
			for name := range allowedFocusNames {
				if tt.Focused(name) {
					matched = true
					break
				}
			}
			if !matched {
				// Confirm at least that no background node is exposed in AT.
				for _, info := range tt.AccessAll() {
					if info.Focused {
						if !allowedFocusNames[info.Name] {
							t.Fatalf("%s: unexpected focused element %q (role=%v); allowed=%v", step, info.Name, info.Role, allowedFocusNames)
						}
					}
				}
			}
		}
	}

	checkFocus("initial")
	for i := 0; i < 8; i++ {
		tt.Key(0, ui.KeyTab)
		tt.Frame()
		checkFocus("Tab")
	}
	for i := 0; i < 8; i++ {
		tt.Key(ui.Shift, ui.KeyTab)
		tt.Frame()
		checkFocus("Shift+Tab")
	}
}

// assertCmdAndCtrlKSuspended verifies that Cmd+K and Ctrl+K do not trigger
// the background catalog search shortcut while a modal is open.
func assertCmdAndCtrlKSuspended(t *testing.T, tt *ui.Tester, st *State) {
	t.Helper()
	// Clear any pending flag first.
	_ = st.Sidebar().consumeCatalogSearchFocus()

	tt.Key(ui.Cmd, ui.KeyK)
	tt.Frame()
	if st.Sidebar().consumeCatalogSearchFocus() {
		t.Fatal("Cmd+K triggered background catalog search while modal was open")
	}

	tt.Key(ui.Ctrl, ui.KeyK)
	tt.Frame()
	if st.Sidebar().consumeCatalogSearchFocus() {
		t.Fatal("Ctrl+K triggered background catalog search while modal was open")
	}
}

// assertBackgroundInertForAT verifies that background workbench controls are
// not exposed in the accessibility tree while a modal is open.
func assertBackgroundInertForAT(t *testing.T, tt *ui.Tester, forbiddenNames []string) {
	t.Helper()
	for _, name := range forbiddenNames {
		if info, ok := tt.Access(name); ok {
			t.Fatalf("background control %q (role=%v) should be inert while modal is open", name, info.Role)
		}
	}
}

// focusBackgroundControl focuses a known focusable background control by
// tabbing until it is focused, and returns its accessible name.
func focusBackgroundControl(t *testing.T, tt *ui.Tester, targetName string) {
	t.Helper()
	for i := 0; i < 40; i++ {
		if tt.Focused(targetName) {
			return
		}
		tt.Key(0, ui.KeyTab)
		tt.Frame()
	}
	t.Fatalf("could not focus background control %q via Tab", targetName)
}

func TestWorkbenchModalOverlay_CloseDraftConfirm(t *testing.T) {
	st := newWorkbenchModalTestState(t)
	tt := ui.NewTester(st.Render, WorkbenchReferenceWidth, WorkbenchReferenceHeight)
	tt.Frame()

	// Focus a background control before opening the modal so we can verify
	// focus restoration on Escape.
	opener := "接入网页 / MCP"
	focusBackgroundControl(t, tt, opener)

	// Mark an unsaved local draft and request close to open close-draft-dialog.
	if err := st.Sidebar().SetPanelDraft("mcp-github-pr61", "draft comment body"); err != nil {
		t.Fatalf("SetPanelDraft: %v", err)
	}
	if closed, needsConfirm := st.Sidebar().RequestCloseApp("mcp-github-pr61"); closed || !needsConfirm {
		t.Fatalf("expected RequestCloseApp to defer behind close-draft-dialog when draft is dirty; closed=%v needsConfirm=%v", closed, needsConfirm)
	}
	tt.Frame()

	// 1. RoleAlertDialog + accessible label + inert background.
	if _, ok := tt.AccessByRole(ui.RoleAlertDialog, "关闭前确认未保存草稿"); !ok {
		t.Fatalf("expected RoleAlertDialog named %q; access=%+v", "关闭前确认未保存草稿", tt.AccessAll())
	}
	bgControls := []string{opener, "收起目录", "刷新", "关闭当前视图"}
	assertBackgroundInertForAT(t, tt, bgControls)

	// 2. Focus trap (Tab and Shift+Tab stay inside the 3 dialog buttons).
	allowed := map[string]bool{
		"继续编辑":          true,
		"保留草稿缓存并关闭视图":   true,
		"放弃未保存草稿并关闭":    true,
	}
	assertFocusTrappedInModal(t, tt, allowed, bgControls)

	// 3. Cmd+K / Ctrl+K suspended while modal is open.
	assertCmdAndCtrlKSuspended(t, tt, st)

	// 4. Outside click must NOT dismiss close-draft-dialog (protects unsaved draft).
	tt.ClickAt(8, 8)
	tt.Frame()
	if st.Sidebar().Snapshot().PendingCloseConfirm == nil {
		t.Fatal("outside click unexpectedly dismissed close-draft-dialog")
	}
	if _, ok := tt.AccessByRole(ui.RoleAlertDialog, "关闭前确认未保存草稿"); !ok {
		t.Fatal("close-draft-dialog disappeared after outside click")
	}

	// 5. Escape cancels close confirmation and restores focus to opener.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if st.Sidebar().Snapshot().PendingCloseConfirm != nil {
		t.Fatal("Escape did not dismiss close-draft-dialog")
	}
	if !tt.Focused(opener) {
		t.Fatalf("expected focus restored to %q after Escape", opener)
	}
}

func TestWorkbenchModalOverlay_ConnectAppPopover(t *testing.T) {
	st := newWorkbenchModalTestState(t)
	tt := ui.NewTester(st.Render, WorkbenchReferenceWidth, WorkbenchReferenceHeight)
	tt.Frame()

	opener := "接入网页 / MCP"
	focusBackgroundControl(t, tt, opener)

	// Open connect-app-dialog.
	st.Sidebar().mu.Lock()
	st.Sidebar().connectPopoverOpen = true
	st.Sidebar().mu.Unlock()
	tt.Frame()

	// 1. RoleDialog + accessible label + inert background.
	if _, ok := tt.AccessByRole(ui.RoleDialog, "接入外部网页或 MCP App"); !ok {
		t.Fatalf("expected RoleDialog named %q; access=%+v", "接入外部网页或 MCP App", tt.AccessAll())
	}
	bgControls := []string{opener, "收起目录", "刷新", "关闭当前视图"}
	assertBackgroundInertForAT(t, tt, bgControls)

	// 2. Focus trap (Tab and Shift+Tab stay inside connect-app-dialog).
	allowed := map[string]bool{
		"外部网页地址": true,
		"取消":     true,
		"以沙箱打开":  true,
	}
	assertFocusTrappedInModal(t, tt, allowed, bgControls)

	// 3. Cmd+K / Ctrl+K suspended.
	assertCmdAndCtrlKSuspended(t, tt, st)

	// 4. Escape closes connect-app-dialog and restores focus to opener.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if st.Sidebar().isConnectPopoverOpen() {
		t.Fatal("Escape did not dismiss connect-app-dialog")
	}
	if !tt.Focused(opener) {
		t.Fatalf("expected focus restored to %q after Escape", opener)
	}

	// 5. Re-open and verify outside click dismisses connect-app-dialog.
	st.Sidebar().mu.Lock()
	st.Sidebar().connectPopoverOpen = true
	st.Sidebar().mu.Unlock()
	tt.Frame()
	if _, ok := tt.AccessByRole(ui.RoleDialog, "接入外部网页或 MCP App"); !ok {
		t.Fatal("expected connect-app-dialog to reopen")
	}
	tt.ClickAt(8, 8)
	tt.Frame()
	if st.Sidebar().isConnectPopoverOpen() {
		t.Fatal("outside click did not dismiss connect-app-dialog")
	}
}

func TestWorkbenchModalOverlay_AppsDrawerPopover(t *testing.T) {
	st := newWorkbenchModalTestState(t)
	// Use compact width so the apps drawer trigger and drawer flow are natural,
	// while still having topbar controls above TopBarHeight.
	const compactW, compactH = 520, 780
	tt := ui.NewTester(st.Render, compactW, compactH)
	tt.Frame()

	// Focus a topbar control above TopBarHeight before opening the drawer.
	opener := "收起目录"
	// In compact/narrow mode, pick a visible topbar control.
	if _, ok := tt.Access(opener); !ok {
		opener = "关闭当前视图"
	}
	if _, ok := tt.Access(opener); !ok {
		for _, info := range tt.AccessAll() {
			if info.Role == ui.RoleButton && info.Name != "" {
				opener = info.Name
				break
			}
		}
	}
	focusBackgroundControl(t, tt, opener)

	// Open apps-drawer-card.
	st.Sidebar().SetDrawerOpen(true)
	tt.Frame()

	// 1. RoleDialog + accessible label + inert background (including topbar above TopBarHeight).
	drawerInfo, ok := tt.AccessByRole(ui.RoleDialog, "侧边 App")
	if !ok {
		t.Fatalf("expected RoleDialog named %q; access=%+v", "侧边 App", tt.AccessAll())
	}
	if drawerInfo.Bounds.Y < TopBarHeight {
		t.Fatalf("expected apps-drawer-card positioned below TopBarHeight (%v), got bounds=%+v", TopBarHeight, drawerInfo.Bounds)
	}
	bgControls := []string{opener}
	assertBackgroundInertForAT(t, tt, bgControls)

	// 2. Focus trap (Tab / Shift+Tab must NOT reach topbar controls above TopBarHeight).
	assertFocusTrappedInModal(t, tt, nil, bgControls)

	// 3. Cmd+K / Ctrl+K suspended.
	assertCmdAndCtrlKSuspended(t, tt, st)

	// 4. Escape closes apps-drawer-card and restores focus to opener.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if st.Sidebar().Snapshot().DrawerOpen {
		t.Fatal("Escape did not dismiss apps-drawer-card")
	}
	if !tt.Focused(opener) {
		t.Fatalf("expected focus restored to %q after Escape", opener)
	}

	// 5. Re-open: clicking inside apps-drawer-card triggers drawer action
	// without closing early via PressedOutside.
	st.Sidebar().SetDrawerOpen(true)
	tt.Frame()
	// Click inside the drawer on a catalog item (e.g., "记忆" or "提醒" or "设置").
	catalog := st.Sidebar().Catalog()
	if len(catalog) == 0 {
		t.Fatal("expected non-empty sidebar catalog for drawer click test")
	}
	targetTitle := catalog[0].Title
	if err := tt.Click(targetTitle); err != nil {
		t.Fatalf("click inside apps-drawer-card on %q: %v", targetTitle, err)
	}
	tt.Frame()
	if active := st.Sidebar().Snapshot().ActivePanel; active == nil || active.AppID != catalog[0].AppID {
		t.Fatalf("expected clicking %q inside apps-drawer-card to open %q, got active=%+v", targetTitle, catalog[0].AppID, active)
	}

	// 6. Re-open and verify outside click dismisses apps-drawer-card.
	st.Sidebar().SetDrawerOpen(true)
	tt.Frame()
	if !st.Sidebar().Snapshot().DrawerOpen {
		t.Fatal("expected apps-drawer-card to reopen")
	}
	// Click on the left scrim area outside the right-anchored drawer card.
	tt.ClickAt(20, TopBarHeight+40)
	tt.Frame()
	if st.Sidebar().Snapshot().DrawerOpen {
		t.Fatal("outside click did not dismiss apps-drawer-card")
	}
}

func TestWorkbenchModalOverlay_AgentPickerPopover(t *testing.T) {
	st := newWorkbenchModalTestState(t)
	tt := ui.NewTester(st.Render, WorkbenchReferenceWidth, WorkbenchReferenceHeight)
	tt.Frame()

	opener := "接入网页 / MCP"
	focusBackgroundControl(t, tt, opener)

	// Open agent picker popover.
	st.mu.Lock()
	st.activeOverlay = OverlayAgentPicker
	st.pickerOrigin = OverlayNone
	st.mu.Unlock()
	tt.Frame()

	// 1. RoleDialog + accessible label + inert background.
	if _, ok := tt.AccessByRole(ui.RoleDialog, "Agent 与模型"); !ok {
		t.Fatalf("expected RoleDialog named %q; access=%+v", "Agent 与模型", tt.AccessAll())
	}
	bgControls := []string{opener, "收起目录", "刷新", "关闭当前视图"}
	assertBackgroundInertForAT(t, tt, bgControls)

	// 2. Focus trap.
	assertFocusTrappedInModal(t, tt, nil, bgControls)

	// 3. Cmd+K / Ctrl+K suspended.
	assertCmdAndCtrlKSuspended(t, tt, st)

	// 4. Escape closes picker and restores focus to opener.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	st.mu.Lock()
	overlay := st.activeOverlay
	st.mu.Unlock()
	if overlay == OverlayAgentPicker {
		t.Fatal("Escape did not dismiss picker-panel")
	}
	if !tt.Focused(opener) {
		t.Fatalf("expected focus restored to %q after Escape", opener)
	}

	// 5. Re-open and verify outside click closes picker.
	st.mu.Lock()
	st.activeOverlay = OverlayAgentPicker
	st.pickerOrigin = OverlayNone
	st.mu.Unlock()
	tt.Frame()
	tt.ClickAt(8, 8)
	tt.Frame()
	st.mu.Lock()
	overlay = st.activeOverlay
	st.mu.Unlock()
	if overlay == OverlayAgentPicker {
		t.Fatal("outside click did not dismiss picker-panel")
	}
}
