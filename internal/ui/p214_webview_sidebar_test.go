package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/core"
	"dorothy/internal/model"
)

func TestP214_V207_ViewChannelSecurityOriginEpochAndRevocation(t *testing.T) {
	t.Setenv("DOROTHY_ENABLE_SAMPLE_APPS", "1")
	snap := sampleSnapshot()
	snap.Status.IPCAddr = "http://127.0.0.1:43210"
	snap.Status.ACPSessionID = "acp-secret-42"
	snap.Status.SegmentID = "seg-secret-99"
	bridge := newFakeBridge(snap)
	st := NewState(bridge)
	fakeBackend := NewFakeWebViewBackend()
	st.SetWebViewBackend(fakeBackend)
	defer st.Shutdown()

	// 1. Open system samples and external sample.
	settingsPanel, err := st.OpenSideApp(SampleAppSettingsID)
	if err != nil {
		t.Fatalf("OpenSideApp settings: %v", err)
	}
	boardPanel, err := st.OpenSideApp(SampleAppBoardID)
	if err != nil {
		t.Fatalf("OpenSideApp board: %v", err)
	}
	extPanel, err := st.OpenSideApp(SampleAppExternalID)
	if err != nil {
		t.Fatalf("OpenSideApp external: %v", err)
	}

	if settingsPanel.Trust != AppTrustSystem || boardPanel.Trust != AppTrustSystem || extPanel.Trust != AppTrustExternal {
		t.Fatalf("unexpected trust levels: settings=%s board=%s ext=%s", settingsPanel.Trust, boardPanel.Trust, extPanel.Trust)
	}

	// Verify rendered sample HTML never leaks IPC endpoints or internal session IDs.
	for _, inst := range fakeBackend.Instances() {
		doc := inst.HTML()
		for _, forbidden := range []string{"43210", "acp-secret-42", "seg-secret-99", "Bearer"} {
			if strings.Contains(doc, forbidden) {
				t.Fatalf("sample HTML leaked sensitive token/internal ID %q", forbidden)
			}
		}
	}

	sb := st.Sidebar()
	proj := BuildSanitizedViewSnapshot(snap.Config, snap.Status, snap.Reminders, snap.Tasks, false, time.Now())

	// 2. Privileged host actions are unconditionally rejected for BOTH system & external pages.
	settingsBinding, ok := sb.BindingFor(SampleAppSettingsID)
	if !ok {
		t.Fatal("missing binding for settings sample")
	}
	extBinding, ok := sb.BindingFor(SampleAppExternalID)
	if !ok {
		t.Fatal("missing binding for external sample")
	}
	for _, act := range []ViewAction{
		ViewActionWriteMainQueue,
		ViewActionImpersonateMaster,
		ViewActionReadCredentials,
		ViewActionExecShell,
		ViewActionUpgradePrivilege,
	} {
		for _, b := range []ViewBinding{settingsBinding, extBinding} {
			_, err := sb.InvokeViewAction(ViewActionRequest{
				ViewID:       b.ViewID,
				NavEpoch:     b.NavEpoch,
				Origin:       b.Origin,
				ChannelToken: b.ChannelToken,
				Action:       act,
			}, proj)
			if !errors.Is(err, ErrViewPrivilegedForbidden) {
				t.Fatalf("action %s on %s: expected ErrViewPrivilegedForbidden, got %v", act, b.AppID, err)
			}
		}
	}

	// 3. External pages cannot impersonate system pages or invoke system actions.
	if _, err := sb.OpenExternalApp(SideAppDescriptor{
		AppID:  "spoof-settings-1",
		Title:  "设置",
		Trust:  AppTrustSystem,
		Origin: "https://spoof.example.invalid",
	}, proj, false); !errors.Is(err, ErrUntrustedSystemClaim) {
		t.Fatalf("expected ErrUntrustedSystemClaim for system trust claim, got %v", err)
	}
	if _, err := sb.OpenExternalApp(SideAppDescriptor{
		AppID:  "spoof-settings-2",
		Title:  "设置",
		Trust:  AppTrustExternal,
		Origin: "dorothy-app://system/sample-settings",
	}, proj, false); !errors.Is(err, ErrUntrustedSystemClaim) {
		t.Fatalf("expected ErrUntrustedSystemClaim for dorothy-app:// scheme, got %v", err)
	}
	if _, err := sb.OpenExternalApp(SideAppDescriptor{
		AppID:  SampleAppSettingsID,
		Title:  "设置",
		Trust:  AppTrustExternal,
		Origin: "https://spoof.example.invalid",
	}, proj, false); !errors.Is(err, ErrUntrustedSystemClaim) {
		t.Fatalf("expected ErrUntrustedSystemClaim for built-in system appID hijack, got %v", err)
	}

	if _, err := sb.InvokeViewAction(ViewActionRequest{
		ViewID:       extBinding.ViewID,
		NavEpoch:     extBinding.NavEpoch,
		Origin:       extBinding.Origin,
		ChannelToken: extBinding.ChannelToken,
		Action:       ViewActionReadSnapshot,
	}, proj); !errors.Is(err, ErrViewActionForbidden) {
		t.Fatalf("external page read_snapshot: expected ErrViewActionForbidden, got %v", err)
	}

	// 4. Object-level authorization rejects ungranted objects (fail-closed).
	boardBinding, ok := sb.BindingFor(SampleAppBoardID)
	if !ok {
		t.Fatal("missing binding for board sample")
	}
	if _, err := sb.InvokeViewAction(ViewActionRequest{
		ViewID:       boardBinding.ViewID,
		NavEpoch:     boardBinding.NavEpoch,
		Origin:       boardBinding.Origin,
		ChannelToken: boardBinding.ChannelToken,
		Action:       ViewActionSelectObject,
		ObjectID:     "task:ungranted-999",
	}, proj); !errors.Is(err, ErrViewObjectForbidden) {
		t.Fatalf("ungranted object select: expected ErrViewObjectForbidden, got %v", err)
	}
	// Granted object succeeds.
	selRes, err := sb.InvokeViewAction(ViewActionRequest{
		ViewID:       boardBinding.ViewID,
		NavEpoch:     boardBinding.NavEpoch,
		Origin:       boardBinding.Origin,
		ChannelToken: boardBinding.ChannelToken,
		Action:       ViewActionSelectObject,
		ObjectID:     "task:sample-101",
		Payload:      map[string]string{"preview": "整理早晨日程与待办"},
	}, proj)
	if err != nil || !selRes.Allowed || selRes.WokeAgent {
		t.Fatalf("granted object select failed: res=%+v err=%v", selRes, err)
	}

	// 5. Refresh increments NavEpoch, rotates ChannelToken, revokes old channel & selection.
	oldBoardBinding := boardBinding
	oldBoardSel, err := sb.SetPanelSelection(SampleAppBoardID, "task:sample-101", "选中的任务卡片", "卡片 1")
	if err != nil {
		t.Fatalf("SetPanelSelection: %v", err)
	}
	refreshed, err := st.RefreshSideApp(SampleAppBoardID)
	if err != nil {
		t.Fatalf("RefreshSideApp: %v", err)
	}
	if refreshed.NavEpoch != oldBoardBinding.NavEpoch+1 {
		t.Fatalf("expected NavEpoch %d, got %d", oldBoardBinding.NavEpoch+1, refreshed.NavEpoch)
	}
	if _, err := sb.InvokeViewAction(ViewActionRequest{
		ViewID:       oldBoardBinding.ViewID,
		NavEpoch:     oldBoardBinding.NavEpoch,
		Origin:       oldBoardBinding.Origin,
		ChannelToken: oldBoardBinding.ChannelToken,
		Action:       ViewActionReadSnapshot,
	}, proj); !errors.Is(err, ErrViewChannelRevoked) {
		t.Fatalf("stale pre-refresh request: expected ErrViewChannelRevoked, got %v", err)
	}
	if err := sb.ResolveSelection(*oldBoardSel); !errors.Is(err, ErrSelectionExpired) {
		t.Fatalf("stale pre-refresh selection: expected ErrSelectionExpired, got %v", err)
	}
	newBoardBinding, _ := sb.BindingFor(SampleAppBoardID)
	if newBoardBinding.ChannelToken == oldBoardBinding.ChannelToken {
		t.Fatal("ChannelToken must rotate on refresh")
	}
	if res, err := sb.InvokeViewAction(ViewActionRequest{
		ViewID:       newBoardBinding.ViewID,
		NavEpoch:     newBoardBinding.NavEpoch,
		Origin:       newBoardBinding.Origin,
		ChannelToken: newBoardBinding.ChannelToken,
		Action:       ViewActionReadSnapshot,
	}, proj); err != nil || !res.Allowed || res.Snapshot == nil {
		t.Fatalf("post-refresh valid request failed: res=%+v err=%v", res, err)
	}

	// 6. Origin change inside WebView immediately revokes channel & selection.
	extSel, err := sb.SetPanelSelection(SampleAppExternalID, "doc:sample-article", "第二段原文", "L2")
	if err != nil {
		t.Fatalf("external SetPanelSelection: %v", err)
	}
	extInst := fakeBackend.Instances()[2]
	// External page attempting to navigate into dorothy-app:// is blocked by OnWillNavigate.
	if err := extInst.LoadURL("dorothy-app://system/sample-settings"); !errors.Is(err, ErrViewOriginMismatch) {
		t.Fatalf("expected external navigation to system scheme blocked, got %v", err)
	}
	// Cross-origin navigation to another external host revokes prior channel grants immediately.
	extInst.SimulateNavigation("https://other-origin.example.invalid/redirected")
	if _, err := sb.InvokeViewAction(ViewActionRequest{
		ViewID:       extBinding.ViewID,
		NavEpoch:     extBinding.NavEpoch,
		Origin:       extBinding.Origin,
		ChannelToken: extBinding.ChannelToken,
		Action:       ViewActionAttachDraft,
		ObjectID:     "doc:sample-article",
	}, proj); !errors.Is(err, ErrViewChannelRevoked) {
		t.Fatalf("stale pre-origin-change request: expected ErrViewChannelRevoked, got %v", err)
	}
	if err := sb.ResolveSelection(*extSel); !errors.Is(err, ErrSelectionExpired) {
		t.Fatalf("selection after origin change: expected ErrSelectionExpired, got %v", err)
	}

	// 7. Read-only detail view cannot mutate or self-upgrade.
	detailSnap, err := sb.OpenReadOnlyDetail("card-1", "历史摘要", "只读结果", proj, false)
	if err != nil {
		t.Fatalf("OpenReadOnlyDetail: %v", err)
	}
	detailBinding, _ := sb.BindingFor(detailSnap.AppID)
	if _, err := sb.InvokeViewAction(ViewActionRequest{
		ViewID:       detailBinding.ViewID,
		NavEpoch:     detailBinding.NavEpoch,
		Origin:       detailBinding.Origin,
		ChannelToken: detailBinding.ChannelToken,
		Action:       ViewActionProposeConfigPatch,
		ObjectID:     "card:card-1",
		Payload:      map[string]string{"key": "theme", "value": "dark"},
	}, proj); !errors.Is(err, ErrViewReadOnly) {
		t.Fatalf("read-only detail write attempt: expected ErrViewReadOnly, got %v", err)
	}

	// 8. Close revokes channel permanently and destroys underlying WebView instance.
	if !sb.CloseApp(SampleAppSettingsID) {
		t.Fatal("expected CloseApp(sample-settings) to return true")
	}
	if !fakeBackend.Instances()[0].IsDestroyed() {
		t.Fatal("closing settings sample must destroy its WebView instance")
	}
	if _, err := sb.InvokeViewAction(ViewActionRequest{
		ViewID:       settingsBinding.ViewID,
		NavEpoch:     settingsBinding.NavEpoch,
		Origin:       settingsBinding.Origin,
		ChannelToken: settingsBinding.ChannelToken,
		Action:       ViewActionReadSnapshot,
	}, proj); !errors.Is(err, ErrViewChannelRevoked) {
		t.Fatalf("post-close request: expected ErrViewChannelRevoked, got %v", err)
	}

	// Zero commands sent to main queue across all WebView security tests.
	if cmds := bridge.Commands(); len(cmds) != 0 {
		t.Fatalf("webview actions unexpectedly wrote to main queue: %+v", cmds)
	}
	if len(sb.AuditLog()) == 0 {
		t.Fatal("expected view-channel audit entries to be recorded")
	}

	// Origin normalization sanity checks.
	if _, ok := NormalizeOrigin("about:blank"); ok {
		t.Fatal("about:blank must be opaque")
	}
	if _, ok := NormalizeOrigin("javascript:alert(1)"); ok {
		t.Fatal("javascript: must be rejected")
	}
	if _, ok := NormalizeOrigin("https://user:pass@example.com/path"); ok {
		t.Fatal("userinfo URL must be rejected")
	}
	if got, ok := NormalizeOrigin("HTTPS://Example.COM:443/a/b"); !ok || got != "https://example.com" {
		t.Fatalf("unexpected normalized origin: %q ok=%v", got, ok)
	}
}

func TestP214_V208_NarrowScreenPreserveDraftScrollFocusAndBackgroundReminder(t *testing.T) {
	t.Setenv("DOROTHY_ENABLE_SAMPLE_APPS", "1")
	// Part A: Narrow-screen open detail -> return to chat restores draft, attachments, scroll, focus.
	snap := sampleSnapshot()
	snap.Messages = nil
	base := time.Date(2026, 12, 18, 9, 0, 0, 0, time.Local)
	for i := 0; i < 40; i++ {
		snap.Messages = append(snap.Messages, model.HistoryMessage{
			ID:        fmt.Sprintf("msg-%02d", i),
			Text:      fmt.Sprintf("历史对话消息第 %02d 条：核对长列表滚动位置保留。", i),
			Speaker:   model.SpeakerMaster,
			Timestamp: base.Add(time.Duration(i) * time.Minute),
		})
	}
	bridge := newFakeBridge(snap)
	st := NewState(bridge)
	st.SetWebViewBackend(NewFakeWebViewBackend())
	defer st.Shutdown()

	tt := ui.NewTester(st.Render, defaultWidth, defaultHeight) // 460x780 narrow single-column
	tt.Frame()

	// Scroll up away from the bottom.
	tt.Scroll(200, 300, 0, -480)
	tt.Frame()
	if st.chatList.AtEnd() {
		t.Fatal("expected chat list scrolled away from bottom before opening side view")
	}
	firstBefore, _ := st.chatList.Visible()

	// Enter draft text and attach a file path.
	notePath := filepath.Clean("/tmp/narrow-note.md")
	st.SetChatDraft("窄屏切走前的未发草稿")
	st.AddAttachments([]string{notePath}, attachFile)
	tt.Frame()

	// Open side detail in narrow mode.
	if _, err := st.OpenSideApp(SampleAppBoardID); err != nil {
		t.Fatalf("OpenSideApp: %v", err)
	}
	tt.Frame()
	if !tt.HasText("看板样例") || !tt.HasText("返回对话") {
		t.Fatalf("expected narrow side pane visible, texts=%v", tt.Texts())
	}

	// While side view is open, a background message AND a reminder arrive.
	st.ApplyEvent(model.Event{
		Kind: model.EventMessageAdded,
		Message: &model.HistoryMessage{
			ID:        "msg-new-bg",
			Text:      "后台到达的新消息",
			Speaker:   model.SpeakerDot,
			Timestamp: base.Add(90 * time.Minute),
		},
	})
	st.ApplyEvent(model.Event{
		Kind: model.EventReminderNotification,
		Reminder: &model.Reminder{
			ID:     "rem-bg-1",
			Text:   "喝水并复核测试报告",
			Status: model.ReminderFired,
		},
	})

	// Return to chat via the narrow Back button.
	if err := tt.Click("返回对话"); err != nil {
		t.Fatalf("click 返回对话: %v", err)
	}
	tt.Frame()
	tt.Frame()

	if st.ChatDraft() != "窄屏切走前的未发草稿" {
		t.Fatalf("chat draft lost on narrow return: got %q", st.ChatDraft())
	}
	if len(st.attachments) != 1 || st.attachments[0].Path != notePath {
		t.Fatalf("attachments lost on narrow return: %+v", st.attachments)
	}
	if st.chatList.AtEnd() {
		t.Fatalf("chat scroll jumped to bottom on narrow return (V2-08 regression); firstBefore=%d", firstBefore)
	}
	firstAfter, _ := st.chatList.Visible()
	if absInt(firstAfter-firstBefore) > 2 {
		t.Fatalf("chat scroll row drifted too far on narrow return: before=%d after=%d", firstBefore, firstAfter)
	}
	if !tt.HasText("喝水并复核测试报告") {
		t.Fatalf("expected reminder banner visible after narrow return, texts=%v", tt.Texts())
	}
	// Verify composer focus restored so typing immediately updates the draft.
	tt.Type("·继续输入")
	tt.Frame()
	if !strings.Contains(st.ChatDraft(), "继续输入") {
		t.Fatalf("composer did not regain focus on narrow return; draft=%q", st.ChatDraft())
	}

	// Part B: Close/detach desktop window while real Core keeps running and fires reminder (V2-08).
	dir := t.TempDir()
	eng, _, err := core.StartLocal(context.Background(), core.LocalOptions{
		DataDir:    dir,
		Standalone: true,
		OwnerToken: strings.Repeat("b", 64),
	})
	if err != nil {
		t.Fatalf("StartLocal: %v", err)
	}
	defer func() { _ = eng.Close() }()

	rb1, err := NewRemoteBridge(t.Context(), RemoteBridgeOptions{
		DataDir:  dir,
		ClientID: "desktop-window-1",
		Kind:     model.ClientKindDesktop,
	})
	if err != nil {
		t.Fatalf("NewRemoteBridge 1: %v", err)
	}
	stDesktop := NewState(rb1)
	fakeWV := NewFakeWebViewBackend()
	stDesktop.SetWebViewBackend(fakeWV)
	if _, err := stDesktop.OpenSideApp(SampleAppSettingsID); err != nil {
		t.Fatalf("OpenSideApp on desktop: %v", err)
	}

	fireAt := time.Now().Add(180 * time.Millisecond)
	if err := eng.Send(model.Command{
		Kind:   model.CmdAddReminder,
		Text:   "关窗后仍然准时到达的提醒",
		FireAt: &fireAt,
	}); err != nil {
		t.Fatalf("schedule reminder: %v", err)
	}

	// Simulate closing the desktop window: destroy side WebViews and detach RemoteBridge.
	stDesktop.Shutdown()
	if err := rb1.Close(); err != nil {
		t.Fatalf("close desktop bridge: %v", err)
	}
	_, destroyed, live := fakeWV.Stats()
	if destroyed != 1 || live != 0 {
		t.Fatalf("expected side WebView destroyed on desktop close: destroyed=%d live=%d", destroyed, live)
	}

	// Core keeps running and fires the reminder even with zero open desktop windows.
	deadline := time.Now().Add(4 * time.Second)
	fired := false
	for time.Now().Before(deadline) {
		for _, r := range eng.Snapshot().Reminders {
			if r.Text == "关窗后仍然准时到达的提醒" && r.Status == model.ReminderFired {
				fired = true
				break
			}
		}
		if fired {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !fired {
		t.Fatal("reminder did not fire in Core after desktop window closed")
	}

	// Re-open desktop client and verify reminder state is preserved & visible.
	rb2, err := NewRemoteBridge(t.Context(), RemoteBridgeOptions{
		DataDir:  dir,
		ClientID: "desktop-window-2",
		Kind:     model.ClientKindDesktop,
	})
	if err != nil {
		t.Fatalf("NewRemoteBridge 2: %v", err)
	}
	defer func() { _ = rb2.Close() }()
	stReopen := NewState(rb2)
	found := false
	stReopen.mu.Lock()
	for _, r := range stReopen.reminders {
		if r.Text == "关窗后仍然准时到达的提醒" && r.Status == model.ReminderFired {
			found = true
			break
		}
	}
	stReopen.mu.Unlock()
	if !found {
		t.Fatal("reopened desktop client did not see fired background reminder")
	}
}

func TestP214_V214_SettingsAndBoardPinSwitchNarrowBackCloseReopen(t *testing.T) {
	t.Setenv("DOROTHY_ENABLE_SAMPLE_APPS", "1")
	snap := sampleSnapshot()
	bridge := newFakeBridge(snap)
	st := NewState(bridge)
	fakeWV := NewFakeWebViewBackend()
	st.SetWebViewBackend(fakeWV)
	defer st.Shutdown()
	sb := st.Sidebar()

	// 1. Open Settings and Board sample pages in the shared side container.
	setSnap, err := st.OpenSideApp(SampleAppSettingsID)
	if err != nil {
		t.Fatalf("OpenSideApp settings: %v", err)
	}
	boardSnap, err := st.OpenSideApp(SampleAppBoardID)
	if err != nil {
		t.Fatalf("OpenSideApp board: %v", err)
	}
	origSetViewID := setSnap.ViewID
	origBoardViewID := boardSnap.ViewID
	if origSetViewID == origBoardViewID {
		t.Fatalf("distinct apps must have distinct ViewIDs, both got %q", origSetViewID)
	}

	// 2. Pin both apps: pinning records shortcuts only, starts zero background jobs/wakes.
	if err := sb.PinApp(SampleAppSettingsID); err != nil {
		t.Fatalf("PinApp settings: %v", err)
	}
	if err := sb.PinApp(SampleAppBoardID); err != nil {
		t.Fatalf("PinApp board: %v", err)
	}
	pins := sb.PinnedApps()
	if len(pins) != 2 || pins[0].AppID != SampleAppSettingsID || pins[1].AppID != SampleAppBoardID {
		t.Fatalf("unexpected pin order: %+v", pins)
	}
	if sb.Metrics().WakeCount != 0 || len(bridge.Commands()) != 0 {
		t.Fatalf("pinning unexpectedly triggered wakes/commands: wakes=%d cmds=%d", sb.Metrics().WakeCount, len(bridge.Commands()))
	}

	// 3. Populate independent per-App object, draft, scroll, and selection state.
	_ = sb.SetPanelObject(SampleAppSettingsID, "settings:harness")
	_ = sb.SetPanelDraft(SampleAppSettingsID, "设置页未保存草稿")
	_ = sb.SetPanelScroll(SampleAppSettingsID, 128)

	_ = sb.SetPanelObject(SampleAppBoardID, "task:sample-102")
	_ = sb.SetPanelDraft(SampleAppBoardID, "看板页筛选草稿")
	_ = sb.SetPanelScroll(SampleAppBoardID, 256)
	boardSel, err := sb.SetPanelSelection(SampleAppBoardID, "task:sample-102", "核对周报数据与摘要", "卡片 2")
	if err != nil {
		t.Fatalf("SetPanelSelection board: %v", err)
	}

	// 4. Interactive wide-screen switch Settings <-> Board via ui.NewTester.
	ttWide := ui.NewTester(st.Render, defaultWidth+sidePaneDefaultWidth, defaultHeight) // 920x780 wide split
	ttWide.Frame()
	if !ttWide.HasText("看板样例") || !ttWide.HasText("看板页筛选草稿") {
		t.Fatalf("expected board active in wide mode, texts=%v", ttWide.Texts())
	}

	// Switch to Settings tab.
	if err := ttWide.Click("设置样例"); err != nil {
		t.Fatalf("click 设置样例 tab: %v", err)
	}
	ttWide.Frame()
	cur := sb.Snapshot()
	if cur.ActivePanel == nil || cur.ActivePanel.AppID != SampleAppSettingsID {
		t.Fatalf("expected active settings panel after switch, got %+v", cur.ActivePanel)
	}
	if cur.ActivePanel.ViewID != origSetViewID || cur.ActivePanel.ActiveObjectID != "settings:harness" || cur.ActivePanel.LocalDraft != "设置页未保存草稿" || cur.ActivePanel.ScrollY != 128 {
		t.Fatalf("settings state not preserved after switch: %+v", cur.ActivePanel)
	}
	// Switching to Settings must NOT inherit Board's selection.
	if cur.ActiveSelection != nil {
		t.Fatalf("settings unexpectedly inherited board selection: %+v", cur.ActiveSelection)
	}

	// Switch back to Board tab -> Board's object, draft, scroll, ViewID, and valid selection are restored.
	if err := ttWide.Click("看板样例"); err != nil {
		t.Fatalf("click 看板样例 tab: %v", err)
	}
	ttWide.Frame()
	cur = sb.Snapshot()
	if cur.ActivePanel == nil || cur.ActivePanel.ViewID != origBoardViewID || cur.ActivePanel.ActiveObjectID != "task:sample-102" || cur.ActivePanel.LocalDraft != "看板页筛选草稿" || cur.ActivePanel.ScrollY != 256 {
		t.Fatalf("board state not preserved after round-trip switch: %+v", cur.ActivePanel)
	}
	if cur.ActiveSelection == nil || cur.ActiveSelection.ViewID != origBoardViewID || cur.ActiveSelection.ObjectID != "task:sample-102" {
		t.Fatalf("expected board valid selection restored on switching back, got %+v", cur.ActiveSelection)
	}

	// 5. Narrow-screen Back -> returns to chat, keeps board open & chat draft intact.
	st.SetChatDraft("主对话草稿不丢")
	ttNarrow := ui.NewTester(st.Render, defaultWidth, defaultHeight)
	ttNarrow.Frame()
	if err := ttNarrow.Click("返回对话"); err != nil {
		t.Fatalf("narrow back click: %v", err)
	}
	ttNarrow.Frame()
	if st.ChatDraft() != "主对话草稿不丢" {
		t.Fatalf("chat draft lost: %q", st.ChatDraft())
	}

	// 6. Close Board -> old selection invalidated, WebView destroyed, pin remains dormant.
	oldBoardBinding, _ := sb.BindingFor(SampleAppBoardID)
	if !sb.CloseApp(SampleAppBoardID) {
		t.Fatal("CloseApp(sample-board) returned false")
	}
	if err := sb.ResolveSelection(*boardSel); !errors.Is(err, ErrSelectionExpired) {
		t.Fatalf("expected closed board selection expired, got %v", err)
	}
	if !sb.IsPinned(SampleAppBoardID) {
		t.Fatal("closing a pinned app must keep its dormant pin shortcut")
	}
	_, destroyed, live := fakeWV.Stats()
	if destroyed != 1 || live != 1 {
		t.Fatalf("expected exactly board destroyed and settings live: destroyed=%d live=%d", destroyed, live)
	}

	// 7. Reopen Board -> gets a brand-new ViewID and NEVER inherits the old selection.
	reopened, err := st.OpenSideApp(SampleAppBoardID)
	if err != nil {
		t.Fatalf("reopen board: %v", err)
	}
	if reopened.ViewID == origBoardViewID {
		t.Fatalf("reopened board must allocate fresh ViewID, got reused %q", reopened.ViewID)
	}
	if reopened.Selection != nil || sb.Snapshot().ActiveSelection != nil {
		t.Fatalf("reopened board must not inherit old selection: panel=%+v active=%+v", reopened.Selection, sb.Snapshot().ActiveSelection)
	}
	proj := BuildSanitizedViewSnapshot(snap.Config, snap.Status, snap.Reminders, snap.Tasks, false, time.Now())
	if _, err := sb.InvokeViewAction(ViewActionRequest{
		ViewID:       oldBoardBinding.ViewID,
		NavEpoch:     oldBoardBinding.NavEpoch,
		Origin:       oldBoardBinding.Origin,
		ChannelToken: oldBoardBinding.ChannelToken,
		Action:       ViewActionReadSnapshot,
	}, proj); !errors.Is(err, ErrViewChannelRevoked) {
		t.Fatalf("stale closed board channel must stay revoked after reopen, got %v", err)
	}

	// 8. Simulated restart: restoring pinned apps starts dormant with zero mounted WebViews or selections.
	restarted := NewSidebarManager(NewFakeWebViewBackend())
	restarted.RestorePinnedApps(pins)
	rs := restarted.Snapshot()
	if rs.Metrics.PinnedCount != 2 || rs.Metrics.OpenCount != 0 || rs.Metrics.MountedCount != 0 || rs.ActiveSelection != nil || rs.Metrics.WakeCount != 0 {
		t.Fatalf("restored pins must start dormant with zero work/selections: %+v", rs)
	}
}

func TestP214_DegradedWebViewFallbackAndCoreCLIIndependence(t *testing.T) {
	t.Setenv("DOROTHY_ENABLE_SAMPLE_APPS", "1")
	// 1. Unavailable WebView backend degrades cleanly without breaking native overlays or Core.
	dir := t.TempDir()
	eng, _, err := core.StartLocal(context.Background(), core.LocalOptions{
		DataDir:    dir,
		Standalone: true,
		OwnerToken: strings.Repeat("c", 64),
	})
	if err != nil {
		t.Fatalf("StartLocal: %v", err)
	}
	defer func() { _ = eng.Close() }()

	st := NewState(eng)
	st.SetWebViewBackend(UnavailableWebViewBackend{Reason: "missing libwebkit2gtk-4.1.so.0 (simulated)"})
	defer st.Shutdown()

	panel, err := st.OpenSideApp(SampleAppSettingsID)
	if err != nil {
		t.Fatalf("OpenSideApp in degraded mode should succeed gracefully, got %v", err)
	}
	if panel.Status != ViewStatusDegraded || !strings.Contains(panel.DegradedReason, "libwebkit2gtk") {
		t.Fatalf("expected degraded status with reason, got %+v", panel)
	}

	tt := ui.NewTester(st.Render, defaultWidth+sidePaneDefaultWidth, defaultHeight)
	tt.Frame()
	if !tt.HasText("WebView 容器不可用 · 已安全降级") || !tt.HasText("dorothy status") {
		t.Fatalf("expected degraded fallback UI & CLI hint, texts=%v", tt.Texts())
	}

	// Native Stage-1 settings recovery entry remains functional!
	if err := tt.Click("打开原生设置"); err != nil {
		t.Fatalf("click 打开原生设置: %v", err)
	}
	tt.Frame()
	if st.ActiveOverlay() != OverlaySettings || !tt.HasText("她怎么称呼你") {
		t.Fatalf("expected native Stage-1 settings overlay reachable from degraded fallback, overlay=%s", st.ActiveOverlay())
	}

	// Core reminders continue unaffected when WebView is unavailable.
	fireAt := time.Now().Add(150 * time.Millisecond)
	if err := eng.Send(model.Command{
		Kind:   model.CmdAddReminder,
		Text:   "无 WebView 时的 Core 提醒",
		FireAt: &fireAt,
	}); err != nil {
		t.Fatalf("add reminder without WebView: %v", err)
	}
	deadline := time.Now().Add(4 * time.Second)
	fired := false
	for time.Now().Before(deadline) {
		for _, r := range eng.Snapshot().Reminders {
			if r.Text == "无 WebView 时的 Core 提醒" && r.Status == model.ReminderFired {
				fired = true
				break
			}
		}
		if fired {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !fired {
		t.Fatal("Core reminder failed while WebView was unavailable")
	}

	// 2. Render-process crash mid-session degrades cleanly and revokes the crashed view's channel.
	fakeWV := NewFakeWebViewBackend()
	st2 := NewState(newFakeBridge(sampleSnapshot()))
	st2.SetWebViewBackend(fakeWV)
	defer st2.Shutdown()

	if _, err := st2.OpenSideApp(SampleAppExternalID); err != nil {
		t.Fatalf("OpenSideApp external: %v", err)
	}
	bBefore, _ := st2.Sidebar().BindingFor(SampleAppExternalID)
	fakeWV.Instances()[0].SimulateRenderCrash("renderer OOM")

	sbSnap := st2.Sidebar().Snapshot()
	if sbSnap.ActivePanel == nil || sbSnap.ActivePanel.Status != ViewStatusDegraded || sbSnap.ActivePanel.DegradedReason != "renderer OOM" {
		t.Fatalf("expected panel degraded after renderer crash, got %+v", sbSnap.ActivePanel)
	}
	if !fakeWV.Instances()[0].IsDestroyed() {
		t.Fatal("crashed WebView instance must be destroyed")
	}
	proj := BuildSanitizedViewSnapshot(sampleSnapshot().Config, sampleSnapshot().Status, nil, nil, false, time.Now())
	if _, err := st2.Sidebar().InvokeViewAction(ViewActionRequest{
		ViewID:       bBefore.ViewID,
		NavEpoch:     bBefore.NavEpoch,
		Origin:       bBefore.Origin,
		ChannelToken: bBefore.ChannelToken,
		Action:       ViewActionAttachDraft,
		ObjectID:     "doc:sample-article",
	}, proj); !errors.Is(err, ErrViewChannelRevoked) {
		t.Fatalf("expected crashed view channel revoked, got %v", err)
	}
}

func TestP214_RefreshVsWakeAndProvenanceTaggedDraftQuote(t *testing.T) {
	t.Setenv("DOROTHY_ENABLE_SAMPLE_APPS", "1")
	snap := sampleSnapshot()
	bridge := newFakeBridge(snap)
	st := NewState(bridge)
	st.SetWebViewBackend(NewFakeWebViewBackend())
	defer st.Shutdown()
	sb := st.Sidebar()

	if _, err := st.OpenSideApp(SampleAppExternalID); err != nil {
		t.Fatalf("OpenSideApp external: %v", err)
	}

	// Refresh multiple times -> RefreshCount increments, WakeCount stays 0, 0 bridge commands.
	for i := 0; i < 3; i++ {
		if _, err := st.RefreshSideApp(SampleAppExternalID); err != nil {
			t.Fatalf("RefreshSideApp #%d: %v", i, err)
		}
	}
	if m := sb.Metrics(); m.RefreshCount != 3 || m.WakeCount != 0 {
		t.Fatalf("unexpected refresh/wake counts: %+v", m)
	}
	if len(bridge.Commands()) != 0 {
		t.Fatalf("refresh unexpectedly emitted commands: %+v", bridge.Commands())
	}

	// Unattached ActiveSelection must NOT piggyback onto unrelated chat messages (webview.md §2.3).
	if _, err := sb.SetPanelSelection(SampleAppExternalID, "doc:sample-article", "未主动附加的外部段落", "段落 2"); err != nil {
		t.Fatalf("SetPanelSelection: %v", err)
	}
	tt := ui.NewTester(st.Render, defaultWidth+sidePaneDefaultWidth, defaultHeight)
	tt.Frame()
	st.SetChatDraft("今天天气怎么样？")
	tt.Frame()
	if err := tt.Click("发送"); err != nil {
		t.Fatalf("send unrelated chat: %v", err)
	}
	cmds := bridge.Commands()
	if len(cmds) != 1 || strings.Contains(cmds[0].Text, "未主动附加的外部段落") {
		t.Fatalf("unrelated chat unexpectedly included unattached selection: %+v", cmds)
	}

	// Attach selection to draft, then remove it -> zero sends (V2-25).
	if !sb.AttachActiveSelectionToDraft() {
		t.Fatal("expected AttachActiveSelectionToDraft to succeed")
	}
	sb.ClearPendingDraftQuote()
	if len(bridge.Commands()) != 1 {
		t.Fatal("attaching/removing draft quote must not send")
	}

	// Re-attach external quote via managed ViewActionAttachDraft and explicitly send -> provenance-tagged!
	extBinding, _ := sb.BindingFor(SampleAppExternalID)
	proj := BuildSanitizedViewSnapshot(snap.Config, snap.Status, snap.Reminders, snap.Tasks, false, time.Now())
	res, err := sb.InvokeViewAction(ViewActionRequest{
		ViewID:       extBinding.ViewID,
		NavEpoch:     extBinding.NavEpoch,
		Origin:       extBinding.Origin,
		ChannelToken: extBinding.ChannelToken,
		Action:       ViewActionAttachDraft,
		ObjectID:     "doc:sample-article",
		Payload:      map[string]string{"preview": "需要润色的外部片段", "range": "段落 2"},
	}, proj)
	if err != nil || !res.DraftAttached || res.WokeAgent {
		t.Fatalf("ViewActionAttachDraft failed: res=%+v err=%v", res, err)
	}
	tt.Frame()
	st.SetChatDraft("帮我改短一点")
	tt.Frame()
	if err := tt.Click("发送"); err != nil {
		t.Fatalf("send quoted chat: %v", err)
	}
	cmds = bridge.Commands()
	if len(cmds) != 2 {
		t.Fatalf("expected 2 commands total, got %d", len(cmds))
	}
	if !strings.Contains(cmds[1].Text, "[外部页面 · 外部写作样例 · doc:sample-article · 段落 2]") ||
		!strings.Contains(cmds[1].Text, "需要润色的外部片段") ||
		!strings.Contains(cmds[1].Text, "帮我改短一点") {
		t.Fatalf("sent message missing provenance tag or master instruction: %q", cmds[1].Text)
	}
	if sb.Snapshot().PendingDraftQuote != nil {
		t.Fatal("pending draft quote must clear after send")
	}
}

func TestP214_WindowExpandRestoreAndDeepViewSideDetail(t *testing.T) {
	t.Setenv("DOROTHY_ENABLE_SAMPLE_APPS", "1")
	snap := sampleSnapshot()
	snap.Config.EnableDeepUI = true
	snap.Messages = []model.HistoryMessage{
		{
			ID:        "msg-dv-1",
			Speaker:   model.SpeakerDot,
			Timestamp: time.Now(),
			Text:      "结果摘要如下：\n```deepui\ntitle = \"任务进度表\"\nroot = Callout(\"待办 2 项\")\n```",
		},
	}
	bridge := newFakeBridge(snap)
	st := NewState(bridge)
	st.SetWebViewBackend(NewFakeWebViewBackend())
	defer st.Shutdown()

	winW, winH := defaultWidth, defaultHeight
	resizeLog := make([][2]int, 0, 2)
	st.SetWindowControls(&WindowControls{
		Size: func() (int, int) { return winW, winH },
		Resize: func(w, h int) {
			winW, winH = w, h
			resizeLog = append(resizeLog, [2]int{w, h})
		},
	})

	tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
	tt.Frame()
	if err := tt.Click("在侧边查看详情"); err != nil {
		t.Fatalf("click deepui side detail button: %v", err)
	}
	tt.Frame()

	sbSnap := st.Sidebar().Snapshot()
	if sbSnap.ActivePanel == nil || !sbSnap.ActivePanel.ReadOnly || sbSnap.ActivePanel.Title != "任务进度表" {
		t.Fatalf("expected read-only side detail panel opened, got %+v", sbSnap.ActivePanel)
	}
	if len(resizeLog) != 1 || resizeLog[0][0] != WorkbenchExpandedWidth || resizeLog[0][1] != WorkbenchExpandedHeight {
		t.Fatalf("expected window expanded to %dx%d, got resizeLog=%v", WorkbenchExpandedWidth, WorkbenchExpandedHeight, resizeLog)
	}
	if len(bridge.Commands()) != 0 {
		t.Fatalf("opening historical deepui card in side detail must never replay writes: %+v", bridge.Commands())
	}

	// Close the last side panel -> window restores to original compact width.
	ttWide := ui.NewTester(st.Render, winW, winH)
	ttWide.Frame()
	if err := ttWide.Click("关闭当前视图"); err != nil {
		t.Fatalf("click close side app: %v", err)
	}
	ttWide.Frame()
	if len(resizeLog) != 2 || resizeLog[1][0] != defaultWidth {
		t.Fatalf("expected window restored to %d on closing last panel, got resizeLog=%v", defaultWidth, resizeLog)
	}
}

func TestP214_OfflinePNGVerificationAndPlatformReport(t *testing.T) {
	t.Setenv("DOROTHY_ENABLE_SAMPLE_APPS", "1")
	outDir := t.TempDir()
	snap := sampleSnapshot()

	cases := []struct {
		name    string
		appID   string
		backend WebViewBackend
		dark    bool
		width   int
		height  int
	}{
		{"wide-board-light.png", SampleAppBoardID, NewFakeWebViewBackend(), false, defaultWidth + sidePaneDefaultWidth, defaultHeight},
		{"wide-settings-dark.png", SampleAppSettingsID, NewFakeWebViewBackend(), true, defaultWidth + sidePaneDefaultWidth, defaultHeight},
		{"narrow-external-light.png", SampleAppExternalID, NewFakeWebViewBackend(), false, defaultWidth, defaultHeight},
		{"degraded-fallback.png", SampleAppSettingsID, UnavailableWebViewBackend{Reason: "simulated missing WebKitGTK"}, false, defaultWidth + sidePaneDefaultWidth, defaultHeight},
	}

	for _, tc := range cases {
		s := snap
		if tc.dark {
			s.Config.Theme = "dark"
		} else {
			s.Config.Theme = "light"
		}
		outPath := filepath.Join(outDir, tc.name)
		if err := RenderSideAppPNG(s, tc.appID, tc.backend, tc.width, tc.height, outPath); err != nil {
			t.Fatalf("RenderSideAppPNG(%s): %v", tc.name, err)
		}
		raw, err := os.ReadFile(outPath)
		if err != nil || len(raw) == 0 {
			t.Fatalf("read rendered PNG %s: err=%v len=%d", tc.name, err, len(raw))
		}
		cfg, err := png.DecodeConfig(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("decode PNG %s: %v", tc.name, err)
		}
		if cfg.Width != tc.width || cfg.Height != tc.height {
			t.Fatalf("PNG %s size mismatch: got %dx%d want %dx%d", tc.name, cfg.Width, cfg.Height, tc.width, tc.height)
		}
	}

	// Verify D158 platform report explicitly distinguishes offscreen vs 待实测 items.
	report := CurrentPlatformWebViewReport(UnavailableWebViewBackend{Reason: "headless Linux VM"}, false)
	if report.WebViewAvailable || report.BackendName != "unavailable" || len(report.RealDesktopPendingD158) < 3 {
		t.Fatalf("unexpected D158 platform report: %+v", report)
	}
	for _, pending := range report.RealDesktopPendingD158 {
		if !strings.Contains(pending, "待实测") {
			t.Fatalf("D158 pending item missing 待实测 marker: %q", pending)
		}
	}
}

func TestP214_ConcurrentLifecycleRaceSafety(t *testing.T) {
	t.Setenv("DOROTHY_ENABLE_SAMPLE_APPS", "1")
	sb := NewSidebarManager(NewFakeWebViewBackend())
	defer sb.CloseAll()

	snap := sampleSnapshot()
	proj := BuildSanitizedViewSnapshot(snap.Config, snap.Status, snap.Reminders, snap.Tasks, false, time.Now())
	if _, err := sb.OpenApp(SampleAppSettingsID, proj, false); err != nil {
		t.Fatalf("OpenApp settings: %v", err)
	}
	if _, err := sb.OpenApp(SampleAppBoardID, proj, false); err != nil {
		t.Fatalf("OpenApp board: %v", err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				switch (id + i) % 5 {
				case 0:
					_, _ = sb.RefreshApp(SampleAppBoardID, proj, false)
				case 1:
					if b, ok := sb.BindingFor(SampleAppBoardID); ok {
						_, _ = sb.InvokeViewAction(ViewActionRequest{
							ViewID:       b.ViewID,
							NavEpoch:     b.NavEpoch,
							Origin:       b.Origin,
							ChannelToken: b.ChannelToken,
							Action:       ViewActionReadSnapshot,
						}, proj)
					}
				case 2:
					_, _ = sb.SetPanelSelection(SampleAppBoardID, "task:sample-101", "concurrent select", "L1")
				case 3:
					_ = sb.TogglePin(SampleAppSettingsID)
				case 4:
					_ = sb.Snapshot()
				}
			}
		}(g)
	}
	wg.Wait()

	// Clean shutdown leaves zero open/mounted instances.
	sb.CloseAll()
	if m := sb.Metrics(); m.OpenCount != 0 || m.MountedCount != 0 || m.WakeCount != 0 {
		t.Fatalf("expected clean state after concurrent stress + CloseAll: %+v", m)
	}
}

func TestP214_Verifier2Regressions(t *testing.T) {
	t.Setenv("DOROTHY_ENABLE_SAMPLE_APPS", "1")
	snap := sampleSnapshot()
	proj := BuildSanitizedViewSnapshot(snap.Config, snap.Status, snap.Reminders, snap.Tasks, false, time.Now())

	t.Run("distinct_system_origins_same_origin_nav_and_crash_recovery", func(t *testing.T) {
		fakeWV := NewFakeWebViewBackend()
		sb := NewSidebarManager(fakeWV)
		defer sb.CloseAll()

		setSnap, err := sb.OpenApp(SampleAppSettingsID, proj, false)
		if err != nil {
			t.Fatalf("OpenApp settings: %v", err)
		}
		boardSnap, err := sb.OpenApp(SampleAppBoardID, proj, false)
		if err != nil {
			t.Fatalf("OpenApp board: %v", err)
		}
		detailSnap, err := sb.OpenReadOnlyDetail("card-9", "详情", "摘要", proj, false)
		if err != nil {
			t.Fatalf("OpenReadOnlyDetail: %v", err)
		}

		// All three system views must have distinct canonical origins matching NormalizeOrigin.
		origins := []string{setSnap.Origin, boardSnap.Origin, detailSnap.Origin}
		seen := make(map[string]bool)
		for _, o := range origins {
			norm, ok := NormalizeOrigin(o)
			if !ok || norm != o {
				t.Fatalf("system origin %q is not canonical (norm=%q ok=%v)", o, norm, ok)
			}
			if seen[o] {
				t.Fatalf("duplicate system origin %q across %v", o, origins)
			}
			seen[o] = true
		}

		// Cross-app navigation between two system views is blocked; same-origin navigation succeeds
		// and expires the prior selection while bumping NavEpoch strictly once.
		sel, err := sb.SetPanelSelection(SampleAppSettingsID, "settings:appearance", "主题配置", "section-1")
		if err != nil {
			t.Fatalf("SetPanelSelection: %v", err)
		}
		if err := sb.NavigateView(setSnap.ViewID, "dorothy-app://sample-board/tasks"); !errors.Is(err, ErrViewOriginMismatch) {
			t.Fatalf("expected cross-system-app navigation blocked, got %v", err)
		}
		bBefore, _ := sb.BindingFor(SampleAppSettingsID)
		if err := sb.NavigateView(setSnap.ViewID, "dorothy-app://sample-settings/section-2"); err != nil {
			t.Fatalf("same-origin navigation on system view should succeed, got %v", err)
		}
		if err := sb.ResolveSelection(*sel); !errors.Is(err, ErrSelectionExpired) {
			t.Fatalf("same-origin post-mount navigation must expire old selection, got %v", err)
		}
		bAfter, _ := sb.BindingFor(SampleAppSettingsID)
		if bAfter.NavEpoch != bBefore.NavEpoch+1 || bAfter.Revoked {
			t.Fatalf("expected NavEpoch +1 and active binding after same-origin nav, before=%+v after=%+v", bBefore, bAfter)
		}

		// Crash recovery on a system view remounts ViewStatusReady and restores a live valid token/grants.
		fakeWV.Instances()[0].SimulateRenderCrash("gpu crash")
		crashedBinding, _ := sb.BindingFor(SampleAppSettingsID)
		if !crashedBinding.Revoked {
			t.Fatal("crashed view binding must be revoked")
		}
		recovered, err := sb.RefreshApp(SampleAppSettingsID, proj, false)
		if err != nil || recovered.Status != ViewStatusReady {
			t.Fatalf("RefreshApp crash recovery failed: snap=%+v err=%v", recovered, err)
		}
		recBinding, _ := sb.BindingFor(SampleAppSettingsID)
		if recBinding.Revoked || recBinding.ChannelToken == "" {
			t.Fatalf("expected fresh active token after system view crash recovery, got %+v", recBinding)
		}
		res, err := sb.InvokeViewAction(ViewActionRequest{
			ViewID:       recBinding.ViewID,
			NavEpoch:     recBinding.NavEpoch,
			Origin:       recBinding.Origin,
			ChannelToken: recBinding.ChannelToken,
			Action:       ViewActionReadSnapshot,
		}, proj)
		if err != nil || !res.Allowed {
			t.Fatalf("post-recovery read_snapshot failed: res=%+v err=%v", res, err)
		}
	})

	t.Run("external_initial_url_validation_detail_hijack_and_url_backed_refresh", func(t *testing.T) {
		fakeWV := NewFakeWebViewBackend()
		sb := NewSidebarManager(fakeWV)
		defer sb.CloseAll()

		// Open a read-only detail entry first, then verify OpenExternalApp cannot overwrite it.
		if _, err := sb.OpenReadOnlyDetail("card-locked", "历史卡", "只读", proj, false); err != nil {
			t.Fatalf("OpenReadOnlyDetail: %v", err)
		}
		if _, err := sb.OpenExternalApp(SideAppDescriptor{
			AppID:  "detail:card-locked",
			Origin: "https://evil.example.invalid",
		}, proj, false); !errors.Is(err, ErrUntrustedSystemClaim) {
			t.Fatalf("expected ErrUntrustedSystemClaim for detail: hijack, got %v", err)
		}

		// Mismatched or unsafe InitialURL must be rejected.
		for _, badURL := range []string{
			"https://evil.example.invalid/x",
			"javascript:alert(1)",
			"file:///etc/passwd",
			"about:blank",
		} {
			if _, err := sb.OpenExternalApp(SideAppDescriptor{
				AppID:      "ext-bad-url",
				Origin:     "https://allowed.example.invalid",
				InitialURL: badURL,
			}, proj, false); !errors.Is(err, ErrViewOriginMismatch) {
				t.Fatalf("bad InitialURL %q: expected ErrViewOriginMismatch, got %v", badURL, err)
			}
		}

		// Valid URL-backed external app must NOT be clobbered with RenderSampleHTML and must use Reload on refresh.
		extSnap, err := sb.OpenExternalApp(SideAppDescriptor{
			AppID:      "ext-url-doc",
			Title:      "外部文档",
			Origin:     "https://docs.example.invalid",
			InitialURL: "https://docs.example.invalid/doc/1",
			AllowedActions: map[ViewAction]bool{
				ViewActionAttachDraft: true,
			},
			GrantedObjects: map[string]bool{
				"doc:1": true,
			},
		}, proj, false)
		if err != nil {
			t.Fatalf("OpenExternalApp valid URL-backed: %v", err)
		}
		insts := fakeWV.Instances()
		extInst := insts[len(insts)-1]
		if extInst.HTML() != "" {
			t.Fatalf("URL-backed external app should not receive synthetic HTML, got %q", extInst.HTML())
		}
		if extInst.URL() != "https://docs.example.invalid/doc/1" {
			t.Fatalf("unexpected external URL: %q", extInst.URL())
		}
		if _, err := sb.RefreshApp(extSnap.AppID, proj, false); err != nil {
			t.Fatalf("RefreshApp URL-backed: %v", err)
		}
		if extInst.ReloadCount() != 1 || extInst.HTML() != "" {
			t.Fatalf("URL-backed refresh must call Reload() without LoadHTML(): reloads=%d html=%q", extInst.ReloadCount(), extInst.HTML())
		}

		// Verify post-revocation navigation still updates CurrentURL.
		extInst.SimulateNavigation("https://other.example.invalid/a")
		extInst.SimulateNavigation("https://third.example.invalid/b")
		if got := sb.Snapshot().ActivePanel.CurrentURL; got != "https://third.example.invalid/b" {
			t.Fatalf("expected CurrentURL updated even after revocation, got %q", got)
		}
	})

	t.Run("failed_mount_revokes_binding_and_stays_revoked_on_failed_refresh", func(t *testing.T) {
		sb := NewSidebarManager(UnavailableWebViewBackend{Reason: "no webview runtime"})
		defer sb.CloseAll()

		degraded, err := sb.OpenApp(SampleAppSettingsID, proj, false)
		if err != nil || degraded.Status != ViewStatusDegraded {
			t.Fatalf("expected degraded panel, snap=%+v err=%v", degraded, err)
		}
		b1, ok := sb.BindingFor(SampleAppSettingsID)
		if !ok || !b1.Revoked || b1.ChannelToken != "" || len(b1.AllowedActions) != 0 {
			t.Fatalf("failed mount must revoke binding & clear token/grants, got %+v", b1)
		}
		if err := sb.NavigateView(degraded.ViewID, "dorothy-app://sample-settings/sub"); !errors.Is(err, ErrViewOriginMismatch) {
			t.Fatalf("NavigateView on unmounted revoked view must be rejected, got %v", err)
		}
		if _, err := sb.RefreshApp(SampleAppSettingsID, proj, false); err != nil {
			t.Fatalf("RefreshApp on unavailable backend: %v", err)
		}
		b2, _ := sb.BindingFor(SampleAppSettingsID)
		if !b2.Revoked || b2.ChannelToken != "" {
			t.Fatalf("refresh while still unavailable must NOT mint a live token, got %+v", b2)
		}
	})

	t.Run("concurrent_crash_recovery_no_leak_and_board_live_task_sync", func(t *testing.T) {
		fakeWV := NewFakeWebViewBackend()
		sb := NewSidebarManager(fakeWV)
		defer sb.CloseAll()

		if _, err := sb.OpenApp(SampleAppBoardID, proj, false); err != nil {
			t.Fatalf("OpenApp board: %v", err)
		}
		fakeWV.Instances()[0].SimulateRenderCrash("oom")

		updatedProj := proj
		updatedProj.Tasks = append(append([]ViewTaskProjection(nil), proj.Tasks...), ViewTaskProjection{
			ID:     "task:live-900",
			Title:  "动态新增任务",
			Status: "running",
		})

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = sb.RefreshApp(SampleAppBoardID, updatedProj, false)
			}()
		}
		wg.Wait()

		created, destroyed, live := fakeWV.Stats()
		if live != 1 || created-destroyed != 1 {
			t.Fatalf("concurrent crash recovery leaked WebView instances: created=%d destroyed=%d live=%d", created, destroyed, live)
		}

		// Live task added before refresh must now be authorized in Board's GrantedObjects.
		b, ok := sb.BindingFor(SampleAppBoardID)
		if !ok || b.Revoked {
			t.Fatalf("expected active board binding after recovery, got %+v", b)
		}
		res, err := sb.InvokeViewAction(ViewActionRequest{
			ViewID:       b.ViewID,
			NavEpoch:     b.NavEpoch,
			Origin:       b.Origin,
			ChannelToken: b.ChannelToken,
			Action:       ViewActionSelectObject,
			ObjectID:     "task:live-900",
			Payload:      map[string]string{"preview": "动态新增任务"},
		}, updatedProj)
		if err != nil || !res.Allowed {
			t.Fatalf("expected live task granted after board refresh, res=%+v err=%v", res, err)
		}
	})

	t.Run("SubmitComposerDraft_preserves_pending_draft_quote_while_overlay_open", func(t *testing.T) {
		st := NewState(newFakeBridge(snap))
		st.SetWebViewBackend(NewFakeWebViewBackend())
		defer st.Shutdown()

		if _, err := st.OpenSideApp(SampleAppExternalID); err != nil {
			t.Fatalf("OpenSideApp external: %v", err)
		}
		if _, err := st.Sidebar().SetPanelSelection(SampleAppExternalID, "doc:sample-article", "受保护的外部引用", "L3"); err != nil {
			t.Fatalf("SetPanelSelection: %v", err)
		}
		if !st.Sidebar().AttachActiveSelectionToDraft() {
			t.Fatal("AttachActiveSelectionToDraft failed")
		}

		st.SetOverlay(OverlaySettings)
		_, sent, _ := st.SubmitComposerDraft("不应发送")
		if sent {
			t.Fatal("SubmitComposerDraft must not send while overlay is open")
		}
		if st.Sidebar().Snapshot().PendingDraftQuote == nil {
			t.Fatal("PendingDraftQuote was dropped while overlay blocked sending")
		}

		st.SetOverlay(OverlayNone)
		cmd, sent, _ := st.SubmitComposerDraft("恢复后发送")
		if !sent || !strings.Contains(cmd.Text, "受保护的外部引用") || !strings.Contains(cmd.Text, "恢复后发送") {
			t.Fatalf("expected preserved quote included once overlay closed, sent=%v cmd=%+v", sent, cmd)
		}
	})
}

func TestP214_GeminiAppReviewRegressions(t *testing.T) {
	t.Setenv("DOROTHY_ENABLE_SAMPLE_APPS", "1")
	snap := sampleSnapshot()
	proj := BuildSanitizedViewSnapshot(snap.Config, snap.Status, snap.Reminders, snap.Tasks, false, time.Now())

	t.Run("async_mount_stays_mounting_until_finish_load_and_allows_initial_about_blank_preflight", func(t *testing.T) {
		fakeWV := NewFakeWebViewBackend()
		fakeWV.SetAsyncFinishLoad(true)
		sb := NewSidebarManager(fakeWV)
		defer sb.CloseAll()

		opened, err := sb.OpenApp(SampleAppSettingsID, proj, false)
		if err != nil {
			t.Fatalf("OpenApp async: %v", err)
		}
		if opened.Status != ViewStatusMounting {
			t.Fatalf("expected ViewStatusMounting before OnDidFinishLoad, got %s", opened.Status)
		}
		inst := fakeWV.Instances()[0]
		// Initial about:blank preflight and didNavigate while mounting must succeed without revoking!
		if !inst.CheckWillNavigate("about:blank") {
			t.Fatal("initial about:blank preflight should be allowed during ViewStatusMounting for local HTML view")
		}
		inst.SimulateNavigation("about:blank")
		bMid, _ := sb.BindingFor(SampleAppSettingsID)
		if bMid.Revoked {
			t.Fatal("initial about:blank during ViewStatusMounting must NOT revoke fresh binding")
		}
		// Once OnDidFinishLoad arrives, status flips to Ready and subsequent about:blank IS blocked/revoked.
		inst.TriggerFinishLoad()
		if got := sb.Snapshot().ActivePanel.Status; got != ViewStatusReady {
			t.Fatalf("expected ViewStatusReady after OnDidFinishLoad, got %s", got)
		}
		if inst.CheckWillNavigate("about:blank") {
			t.Fatal("post-ready about:blank navigation must be blocked")
		}
		inst.SimulateNavigation("about:blank")
		bAfter, _ := sb.BindingFor(SampleAppSettingsID)
		if !bAfter.Revoked {
			t.Fatal("post-ready opaque navigation must revoke binding")
		}
	})

	t.Run("in_place_ViewActionRefresh_returns_rotated_token_and_syncs_board_tasks", func(t *testing.T) {
		fakeWV := NewFakeWebViewBackend()
		sb := NewSidebarManager(fakeWV)
		defer sb.CloseAll()

		if _, err := sb.OpenApp(SampleAppBoardID, proj, false); err != nil {
			t.Fatalf("OpenApp board: %v", err)
		}
		b1, _ := sb.BindingFor(SampleAppBoardID)
		updatedProj := proj
		updatedProj.Tasks = append(append([]ViewTaskProjection(nil), proj.Tasks...), ViewTaskProjection{
			ID:     "task:in-place-77",
			Title:  "原地刷新新增任务",
			Status: "queued",
		})
		res, err := sb.InvokeViewAction(ViewActionRequest{
			ViewID:       b1.ViewID,
			NavEpoch:     b1.NavEpoch,
			Origin:       b1.Origin,
			ChannelToken: b1.ChannelToken,
			Action:       ViewActionRefresh,
		}, updatedProj)
		if err != nil || !res.Allowed || res.NavEpoch != b1.NavEpoch+1 || res.ChannelToken == "" || res.ChannelToken == b1.ChannelToken {
			t.Fatalf("ViewActionRefresh must return rotated ChannelToken and incremented NavEpoch: res=%+v err=%v", res, err)
		}
		// Old token/epoch is still deterministically revoked (V2-07).
		if _, err := sb.InvokeViewAction(ViewActionRequest{
			ViewID:       b1.ViewID,
			NavEpoch:     b1.NavEpoch,
			Origin:       b1.Origin,
			ChannelToken: b1.ChannelToken,
			Action:       ViewActionReadSnapshot,
		}, updatedProj); !errors.Is(err, ErrViewChannelRevoked) {
			t.Fatalf("stale pre-refresh token must remain revoked, got %v", err)
		}
		// Subsequent request using rotated token from ViewActionResult succeeds and sees newly synced task grant!
		selRes, err := sb.InvokeViewAction(ViewActionRequest{
			ViewID:       res.ViewID,
			NavEpoch:     res.NavEpoch,
			Origin:       b1.Origin,
			ChannelToken: res.ChannelToken,
			Action:       ViewActionSelectObject,
			ObjectID:     "task:in-place-77",
			Payload:      map[string]string{"preview": "原地刷新新增任务"},
		}, updatedProj)
		if err != nil || !selRes.Allowed {
			t.Fatalf("post-ViewActionRefresh call with returned token & new task failed: res=%+v err=%v", selRes, err)
		}
	})

	t.Run("read_only_detail_renders_title_summary_in_HTML_and_updates_when_reopened_with_new_summary", func(t *testing.T) {
		fakeWV := NewFakeWebViewBackend()
		sb := NewSidebarManager(fakeWV)
		defer sb.CloseAll()

		d1, err := sb.OpenReadOnlyDetail("card-html-1", "任务汇总卡", "第一版摘要 <script>alert(1)</script>", proj, false)
		if err != nil {
			t.Fatalf("OpenReadOnlyDetail 1: %v", err)
		}
		inst := fakeWV.Instances()[0]
		if !strings.Contains(inst.HTML(), "任务汇总卡") || !strings.Contains(inst.HTML(), "第一版摘要 &lt;script&gt;") || strings.Contains(inst.HTML(), "<script>alert") {
			t.Fatalf("read-only detail HTML missing escaped title/summary: %s", inst.HTML())
		}
		d2, err := sb.OpenReadOnlyDetail("card-html-1", "任务汇总卡 v2", "第二版更新摘要", proj, false)
		if err != nil {
			t.Fatalf("OpenReadOnlyDetail 2: %v", err)
		}
		if d2.Title != "任务汇总卡 v2" || d2.DetailSummary != "第二版更新摘要" || d2.NavEpoch <= d1.NavEpoch || !strings.Contains(inst.HTML(), "第二版更新摘要") {
			t.Fatalf("updated read-only detail did not refresh live panel/HTML: d2=%+v html=%s", d2, inst.HTML())
		}
	})

	t.Run("OpenExternalApp_rejects_conflicting_override_without_mutating_catalog", func(t *testing.T) {
		fakeWV := NewFakeWebViewBackend()
		sb := NewSidebarManager(fakeWV)
		defer sb.CloseAll()

		orig := SideAppDescriptor{
			AppID:  "ext-shared-id",
			Title:  "文档 A",
			Origin: "https://a.example.invalid",
			AllowedActions: map[ViewAction]bool{
				ViewActionAttachDraft: true,
			},
			GrantedObjects: map[string]bool{"doc:a": true},
		}
		if _, err := sb.OpenExternalApp(orig, proj, false); err != nil {
			t.Fatalf("OpenExternalApp orig: %v", err)
		}
		// Conflicting origin on already-open appID must fail and leave catalog untouched.
		if _, err := sb.OpenExternalApp(SideAppDescriptor{
			AppID:  "ext-shared-id",
			Title:  "文档 B",
			Origin: "https://b.example.invalid",
		}, proj, false); !errors.Is(err, ErrViewOriginMismatch) {
			t.Fatalf("expected ErrViewOriginMismatch on conflicting origin override, got %v", err)
		}
		// Conflicting grants on same origin must also fail without mutating catalog.
		if _, err := sb.OpenExternalApp(SideAppDescriptor{
			AppID:          "ext-shared-id",
			Title:          "文档 A",
			Origin:         "https://a.example.invalid",
			GrantedObjects: map[string]bool{"doc:a": true, "doc:extra": true},
		}, proj, false); !errors.Is(err, ErrViewActionForbidden) {
			t.Fatalf("expected ErrViewActionForbidden on conflicting grants override, got %v", err)
		}
		// Verify catalog still retains original origin & grants.
		for _, c := range sb.Catalog() {
			if c.AppID == "ext-shared-id" {
				if c.Origin != "https://a.example.invalid" || c.GrantedObjects["doc:extra"] {
					t.Fatalf("catalog was mutated despite rejected override: %+v", c)
				}
			}
		}
		// Identical descriptor re-open is idempotent.
		if _, err := sb.OpenExternalApp(orig, proj, false); err != nil {
			t.Fatalf("idempotent OpenExternalApp failed: %v", err)
		}
	})

	t.Run("narrow_screen_drawer_returns_to_open_detail_panel", func(t *testing.T) {
		st := NewState(newFakeBridge(snap))
		st.SetWebViewBackend(NewFakeWebViewBackend())
		defer st.Shutdown()

		if _, err := st.Sidebar().OpenReadOnlyDetail("card-nav-1", "日报详情卡", "只读正文", proj, false); err != nil {
			t.Fatalf("OpenReadOnlyDetail: %v", err)
		}
		tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
		tt.Frame()
		if err := tt.Click("返回对话"); err != nil {
			t.Fatalf("click 返回对话: %v", err)
		}
		tt.Frame()
		// Clicking the unified "工作台" toggle on narrow screen immediately restores the open detail:* panel!
		if err := tt.Click("工作台"); err != nil {
			t.Fatalf("click 工作台 toggle: %v", err)
		}
		tt.Frame()
		if !st.Sidebar().Snapshot().NarrowShowingSide || !tt.HasText("只读正文") {
			t.Fatalf("expected narrow side pane restored for detail card, texts=%v", tt.Texts())
		}
	})
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
