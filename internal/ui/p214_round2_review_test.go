package ui

import (
	"errors"
	"testing"
)

func TestP214_Round2ReviewRegressions(t *testing.T) {
	t.Setenv("DOROTHY_ENABLE_SAMPLE_APPS", "1")
	proj := ViewSnapshotProjection{
		Tasks: []ViewTaskProjection{
			{ID: "task:1", Title: "修登录", Status: "active"},
		},
	}

	t.Run("open_read_only_detail_refresh_clears_previous_active_selection", func(t *testing.T) {
		sb := NewSidebarManager(NewFakeWebViewBackend())
		defer sb.CloseAll()

		if _, err := sb.OpenReadOnlyDetail("card-r2", "初版标题", "初版内容", proj, false); err != nil {
			t.Fatalf("OpenReadOnlyDetail initial: %v", err)
		}
		board, err := sb.OpenApp(SampleAppBoardID, proj, false)
		if err != nil {
			t.Fatalf("OpenApp board: %v", err)
		}
		sb.mu.Lock()
		tok := sb.bindings[board.ViewID].ChannelToken
		sb.mu.Unlock()
		if _, err := sb.InvokeViewAction(ViewActionRequest{
			ViewID:       board.ViewID,
			NavEpoch:     board.NavEpoch,
			Origin:       board.Origin,
			ChannelToken: tok,
			Action:       ViewActionSelectObject,
			ObjectID:     "task:1",
			Payload:      map[string]string{"preview": "修登录"},
		}, proj); err != nil {
			t.Fatalf("InvokeViewAction SelectObject: %v", err)
		}
		if sb.Snapshot().ActiveSelection == nil {
			t.Fatalf("expected board selection to be active")
		}
		if _, err := sb.OpenReadOnlyDetail("card-r2", "新版标题", "更新后的摘要", proj, false); err != nil {
			t.Fatalf("OpenReadOnlyDetail refresh: %v", err)
		}
		snap := sb.Snapshot()
		if snap.ActiveAppID != "detail:card-r2" {
			t.Fatalf("expected active app detail:card-r2, got %q", snap.ActiveAppID)
		}
		if snap.ActiveSelection != nil {
			t.Fatalf("expected active selection synced to detail card (nil), got %+v", snap.ActiveSelection)
		}
	})

	t.Run("refresh_local_html_and_crash_recovery_remount_from_revoked_origin", func(t *testing.T) {
		fakeWV := NewFakeWebViewBackend()
		sb := NewSidebarManager(fakeWV)
		defer sb.CloseAll()

		panel, err := sb.OpenApp(SampleAppBoardID, proj, false)
		if err != nil {
			t.Fatalf("OpenApp board: %v", err)
		}
		refreshed, err := sb.RefreshApp(SampleAppBoardID, proj, false)
		if err != nil {
			t.Fatalf("RefreshApp live local HTML: %v", err)
		}
		if refreshed.Status != ViewStatusReady {
			t.Fatalf("expected Ready after sync LoadHTML refresh, got %s", refreshed.Status)
		}

		// Simulate cross-origin drift/revocation followed by render-process crash.
		sb.mu.Lock()
		if p := sb.panels[SampleAppBoardID]; p != nil {
			p.Binding.Origin = "https://stale-drifted.example"
		}
		sb.mu.Unlock()
		fakeWV.Instances()[0].SimulateRenderCrash("oom")

		// Crash recovery remount resets origin/URL and allows about:blank preflight while Mounting.
		recovered, err := sb.RefreshApp(SampleAppBoardID, proj, false)
		if err != nil {
			t.Fatalf("RefreshApp crash recovery: %v", err)
		}
		if recovered.Status != ViewStatusReady {
			t.Fatalf("expected Ready after crash recovery remount, got %s", recovered.Status)
		}
		sb.mu.Lock()
		b := sb.bindings[panel.ViewID]
		sb.mu.Unlock()
		if b == nil || b.Revoked {
			t.Fatalf("expected binding un-revoked after crash recovery remount, got %+v", b)
		}
		if recovered.Origin != "dorothy-app://sample-board" {
			t.Fatalf("expected binding origin restored to dorothy-app://sample-board, got %q", recovered.Origin)
		}
		if !sb.handleWillNavigate(panel.ViewID, "dorothy-app://sample-board/items") {
			t.Fatalf("expected same-origin navigation allowed after crash recovery")
		}
	})

	t.Run("open_external_app_rejects_pinned_origin_override_when_closed", func(t *testing.T) {
		sb := NewSidebarManager(NewFakeWebViewBackend())
		defer sb.CloseAll()

		orig := SideAppDescriptor{
			AppID:      "ext-pin-guard",
			Title:      "External A",
			Trust:      AppTrustExternal,
			Origin:     "https://app-a.example",
			InitialURL: "https://app-a.example/home",
		}
		if _, err := sb.OpenExternalApp(orig, proj, false); err != nil {
			t.Fatalf("OpenExternalApp initial: %v", err)
		}
		if err := sb.PinApp("ext-pin-guard"); err != nil {
			t.Fatalf("PinApp: %v", err)
		}
		if !sb.CloseApp("ext-pin-guard") {
			t.Fatalf("expected CloseApp to return true")
		}
		evil := SideAppDescriptor{
			AppID:      "ext-pin-guard",
			Title:      "External Evil",
			Trust:      AppTrustExternal,
			Origin:     "https://evil.example",
			InitialURL: "https://evil.example/phish",
		}
		if _, err := sb.OpenExternalApp(evil, proj, false); !errors.Is(err, ErrViewOriginMismatch) {
			t.Fatalf("expected ErrViewOriginMismatch overriding closed pinned app origin, got %v", err)
		}
		sb.mu.Lock()
		gotOrigin := sb.catalog["ext-pin-guard"].Origin
		sb.mu.Unlock()
		if gotOrigin != "https://app-a.example" {
			t.Fatalf("expected catalog origin unchanged, got %q", gotOrigin)
		}
	})
}

func TestP214_Round3ReviewRegressions(t *testing.T) {
	t.Setenv("DOROTHY_ENABLE_SAMPLE_APPS", "1")
	proj := ViewSnapshotProjection{
		Tasks: []ViewTaskProjection{
			{ID: "task:1", Title: "修登录", Status: "active"},
		},
	}

	t.Run("refresh_live_revoked_local_html_restores_ready_and_unrevokes_sync_and_async", func(t *testing.T) {
		fakeWV := NewFakeWebViewBackend()
		sb := NewSidebarManager(fakeWV)
		defer sb.CloseAll()

		panel, err := sb.OpenApp(SampleAppBoardID, proj, false)
		if err != nil {
			t.Fatalf("OpenApp board: %v", err)
		}
		inst := fakeWV.Instances()[0]

		// Simulate post-mount navigation into opaque origin (about:blank) so binding is revoked while instance stays alive.
		inst.SimulateNavigation("about:blank")
		bRevoked, ok := sb.BindingFor(SampleAppBoardID)
		if !ok || !bRevoked.Revoked || bRevoked.ChannelToken != "" {
			t.Fatalf("expected revoked binding after post-mount about:blank navigation, got %+v", bRevoked)
		}

		// Sync LoadHTML refresh on live revoked local HTML view must restore canonical origin, un-revoke, and converge to Ready.
		refreshed, err := sb.RefreshApp(SampleAppBoardID, proj, false)
		if err != nil {
			t.Fatalf("RefreshApp on live revoked local HTML: %v", err)
		}
		if refreshed.Status != ViewStatusReady {
			t.Fatalf("expected ViewStatusReady after sync refresh of revoked local HTML view, got %s", refreshed.Status)
		}
		if refreshed.Origin != "dorothy-app://sample-board" || refreshed.CurrentURL != "dorothy-app://sample-board/" {
			t.Fatalf("expected canonical origin/URL restored, got origin=%q url=%q", refreshed.Origin, refreshed.CurrentURL)
		}
		bRestored, ok := sb.BindingFor(SampleAppBoardID)
		if !ok || bRestored.Revoked || bRestored.ChannelToken == "" {
			t.Fatalf("expected un-revoked binding with fresh token, got %+v", bRestored)
		}
		if _, err := sb.InvokeViewAction(ViewActionRequest{
			ViewID:       panel.ViewID,
			NavEpoch:     bRestored.NavEpoch,
			Origin:       bRestored.Origin,
			ChannelToken: bRestored.ChannelToken,
			Action:       ViewActionSelectObject,
			ObjectID:     "task:1",
			Payload:      map[string]string{"preview": "修登录"},
		}, proj); err != nil {
			t.Fatalf("expected restored channel token to authorize SelectObject, got %v", err)
		}

		// Async native LoadHTML path: revoke again, switch backend to asyncFinishLoad, and verify Mounting -> about:blank preflight -> FinishLoad -> Ready.
		inst.SimulateNavigation("about:blank")
		fakeWV.SetAsyncFinishLoad(true)
		mountingSnap, err := sb.RefreshApp(SampleAppBoardID, proj, false)
		if err != nil {
			t.Fatalf("async RefreshApp on live revoked local HTML: %v", err)
		}
		if mountingSnap.Status != ViewStatusMounting {
			t.Fatalf("expected ViewStatusMounting while async LoadHTML is in flight, got %s", mountingSnap.Status)
		}
		if !inst.CheckWillNavigate("about:blank") {
			t.Fatalf("expected initial about:blank preflight allowed on live local HTML Mounting refresh")
		}
		inst.SimulateNavigation("about:blank")
		if gotURL := sb.Snapshot().ActivePanel.CurrentURL; gotURL != "dorothy-app://sample-board/" {
			t.Fatalf("expected transient about:blank during Mounting not to overwrite CurrentURL, got %q", gotURL)
		}
		inst.TriggerFinishLoad()
		afterAsync := sb.Snapshot().ActivePanel
		if afterAsync == nil || afterAsync.Status != ViewStatusReady {
			t.Fatalf("expected ViewStatusReady after async OnDidFinishLoad, got %+v", afterAsync)
		}
	})

	t.Run("revoked_external_view_allows_will_navigate_browsing_and_blocks_system_or_degraded", func(t *testing.T) {
		fakeWV := NewFakeWebViewBackend()
		sb := NewSidebarManager(fakeWV)
		defer sb.CloseAll()

		extSnap, err := sb.OpenExternalApp(SideAppDescriptor{
			AppID:      "ext-browse",
			Title:      "External Docs",
			Trust:      AppTrustExternal,
			Origin:     "https://docs.example.invalid",
			InitialURL: "https://docs.example.invalid/start",
		}, proj, false)
		if err != nil {
			t.Fatalf("OpenExternalApp: %v", err)
		}
		inst := fakeWV.Instances()[0]

		// Cross-origin navigation via LoadURL exercises OnWillNavigate -> OnDidNavigate and revokes channel.
		if err := inst.LoadURL("https://second.example.invalid/a"); err != nil {
			t.Fatalf("first cross-origin LoadURL: %v", err)
		}
		b1, _ := sb.BindingFor("ext-browse")
		if !b1.Revoked || b1.ChannelToken != "" {
			t.Fatalf("expected binding revoked on cross-origin jump, got %+v", b1)
		}

		// Subsequent navigation via OnWillNavigate (LoadURL / NavigateView) must still succeed while keeping binding revoked.
		if err := sb.NavigateView(extSnap.ViewID, "https://third.example.invalid/b"); err != nil {
			t.Fatalf("expected further external browsing allowed after revocation, got %v", err)
		}
		if got := sb.Snapshot().ActivePanel.CurrentURL; got != "https://third.example.invalid/b" {
			t.Fatalf("expected CurrentURL updated to third origin, got %q", got)
		}
		b2, _ := sb.BindingFor("ext-browse")
		if !b2.Revoked || b2.ChannelToken != "" {
			t.Fatalf("expected external binding to remain revoked after further navigation, got %+v", b2)
		}

		// Navigation from revoked external view into dorothy-app:// system protocol must still be blocked.
		if err := sb.NavigateView(extSnap.ViewID, "dorothy-app://sample-settings/"); !errors.Is(err, ErrViewOriginMismatch) {
			t.Fatalf("expected navigation to dorothy-app:// blocked, got %v", err)
		}

		// RefreshApp on URL-backed revoked external view reloads in-place without un-revoking.
		if _, err := sb.RefreshApp("ext-browse", proj, false); err != nil {
			t.Fatalf("RefreshApp url-backed external: %v", err)
		}
		b3, _ := sb.BindingFor("ext-browse")
		if !b3.Revoked || b3.ChannelToken != "" {
			t.Fatalf("expected url-backed external view to stay revoked on reload, got %+v", b3)
		}
	})
}
