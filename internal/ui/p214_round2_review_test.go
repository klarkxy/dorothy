package ui

import (
	"errors"
	"testing"
)

func TestP214_Round2ReviewRegressions(t *testing.T) {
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
