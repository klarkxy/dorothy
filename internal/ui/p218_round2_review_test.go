package ui

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestP218_Round2_SnapshotProbeUsesDirectTextNodesAndLayoutCatchIsFailClosed(t *testing.T) {
	t.Setenv("DOROTHY_ENABLE_SAMPLE_APPS", "1")
	snapJS := BuildSnapshotProbeJS(SnapshotScopeViewport, "", SnapshotLimits{})
	if strings.Contains(snapJS, "el.innerText") {
		t.Fatalf("BuildSnapshotProbeJS must not read container el.innerText (leaks sensitive/deep descendants)")
	}
	if !strings.Contains(snapJS, "directText(el)") || !strings.Contains(snapJS, "cn.nodeType === 3") {
		t.Fatalf("BuildSnapshotProbeJS must extract direct TEXT_NODE content only")
	}

	layoutJS := BuildLayoutProbeJS(ScreenshotScopeViewport, "")
	if !strings.Contains(layoutJS, "unsupported: true") {
		t.Fatalf("BuildLayoutProbeJS catch fallback must set unsupported: true for fail-closed screenshot blocking")
	}

	focusJS := BuildFocusProbeJS("target-1", true, 200, 100)
	for _, field := range []string{"node_fingerprint:", "document_revision:", "object_id:", "findByNodeId", "pinnedEl.contains"} {
		if !strings.Contains(focusJS, field) {
			t.Fatalf("BuildFocusProbeJS missing required field/logic %q", field)
		}
	}

	// Verify ObserveScreenshot fails closed when LayoutProbePayload has Unsupported=true or 0x0 viewport.
	bridge := newFakeBridge(sampleSnapshot())
	st := NewState(bridge)
	fake := NewFakeWebViewBackend()
	st.SetWebViewBackend(fake)
	defer st.Shutdown()

	fixture := &SimulatedPageFixture{
		Layout: LayoutProbePayload{
			Origin:           "https://notes.sample.invalid",
			Unsupported:      true,
			ViewportLogicalW: 0,
			ViewportLogicalH: 0,
		},
	}
	_, _ = openSimulatedAppWithFixture(t, st, fake, SampleAppExternalID, fixture)
	obs := st.Sidebar().Observer()

	_, err := obs.ObserveScreenshot(context.Background(), ScreenshotObserveRequest{
		AppID: SampleAppExternalID,
		Agent: AgentCapabilities{SupportsVision: true},
		Scope: ScreenshotScopeViewport,
	})
	if !errors.Is(err, ErrObserveUnsupported) {
		t.Fatalf("ObserveScreenshot on unsupported/0x0 layout probe = %v, want ErrObserveUnsupported (fail-closed)", err)
	}
}

func TestP218_Round2_ExplicitQuoteFocusAndClearPendingDraftQuoteSync(t *testing.T) {
	t.Setenv("DOROTHY_ENABLE_SAMPLE_APPS", "1")
	bridge := newFakeBridge(sampleSnapshot())
	st := NewState(bridge)
	fake := NewFakeWebViewBackend()
	st.SetWebViewBackend(fake)
	defer st.Shutdown()

	// Page lost DOM selection on blur (SelectionNone), simulating unreliable blur preservation.
	fixture := &SimulatedPageFixture{
		Focus: FocusProbePayload{
			Origin:        "https://notes.sample.invalid",
			ControlKind:   ControlOther,
			SelectionKind: SelectionNone,
		},
	}
	_, _ = openSimulatedAppWithFixture(t, st, fake, SampleAppExternalID, fixture)
	sb := st.Sidebar()
	obs := sb.Observer()

	quoteRef, err := obs.ExplicitQuoteSelection(SampleAppExternalID, "doc:sec-2", "显式引用的关键段落原文", "第 2 节")
	if err != nil || quoteRef == nil {
		t.Fatalf("ExplicitQuoteSelection: ref=%+v err=%v", quoteRef, err)
	}
	pin, err := obs.PrepareMessageBinding(MessageBindOptions{
		RequestID:     "req-explicit-focus",
		MessageText:   "帮我改写这段",
		Source:        TriggerMasterMessage,
		ExplicitQuote: quoteRef,
	})
	if err != nil || pin == nil {
		t.Fatalf("PrepareMessageBinding(ExplicitQuote): pin=%+v err=%v", pin, err)
	}

	// ObserveFocus on ExplicitQuote must return the quoted excerpt even when live DOM selection is empty.
	res, err := obs.ObserveFocus(context.Background(), FocusObserveRequest{
		RequestID: "req-explicit-focus",
		Pinned:    pin,
	})
	if err != nil {
		t.Fatalf("ObserveFocus on ExplicitQuote failed: %v", err)
	}
	if res.SelectedText != "显式引用的关键段落原文" || res.ObjectID != "doc:sec-2" {
		t.Fatalf("unexpected explicit quote focus result: %+v", res)
	}

	// ClearPendingDraftQuote must also clear activeSelection and panel.Selection so stale pill disappears.
	q2, err := obs.ExplicitQuoteSelection(SampleAppExternalID, "doc:sec-3", "待移除的草稿引用", "第 3 节")
	if err != nil || q2 == nil {
		t.Fatalf("ExplicitQuoteSelection q2: %v", err)
	}
	sb.ClearPendingDraftQuote()
	snap := sb.Snapshot()
	if snap.ActiveSelection != nil {
		t.Fatalf("ActiveSelection must be nil after ClearPendingDraftQuote, got %+v", snap.ActiveSelection)
	}
	if snap.ActivePanel != nil && snap.ActivePanel.Selection != nil {
		t.Fatalf("ActivePanel.Selection must be nil after ClearPendingDraftQuote, got %+v", snap.ActivePanel.Selection)
	}
}

func TestP218_Round2_WideAndNarrowVisibilityBinding(t *testing.T) {
	t.Setenv("DOROTHY_ENABLE_SAMPLE_APPS", "1")
	bridge := newFakeBridge(sampleSnapshot())
	st := NewState(bridge)
	fake := NewFakeWebViewBackend()
	st.SetWebViewBackend(fake)
	defer st.Shutdown()

	fixture := &SimulatedPageFixture{
		Focus: FocusProbePayload{
			Origin:        "https://notes.sample.invalid",
			ControlKind:   ControlTextarea,
			NodeID:        "editor-1",
			SelectionKind: SelectionRange,
			StartOffset:   0,
			EndOffset:     4,
			SelectedText:  "测试文本",
		},
	}
	_, _ = openSimulatedAppWithFixture(t, st, fake, SampleAppExternalID, fixture)
	sb := st.Sidebar()
	obs := sb.Observer()

	if _, err := obs.RecordLocalFocus(SampleAppExternalID, LocalFocusInput{
		ControlKind:      ControlTextarea,
		NodeID:           "editor-1",
		SelectionKind:    SelectionRange,
		StartOffset:      0,
		EndOffset:        4,
	}); err != nil {
		t.Fatalf("RecordLocalFocus: %v", err)
	}

	// 1. Narrow screen: user clicks BackToChat() to type "改一下这里" in composer.
	//    Screenshot must see visible=false (blocked), while send-time PrepareMessageBinding succeeds!
	sb.SetWideLayoutMode(false)
	sb.BackToChat()

	if _, err := obs.ObserveScreenshot(context.Background(), ScreenshotObserveRequest{
		AppID: SampleAppExternalID,
		Agent: AgentCapabilities{SupportsVision: true},
		Scope: ScreenshotScopeViewport,
	}); !errors.Is(err, ErrObserveViewHidden) {
		t.Fatalf("narrow BackToChat screenshot must fail with ErrObserveViewHidden, got %v", err)
	}

	narrowPin, err := obs.PrepareMessageBinding(MessageBindOptions{
		RequestID:        "req-narrow-bind",
		MessageText:      "改一下这里",
		Source:           TriggerMasterMessage,
		AutoDetectDeixis: true,
	})
	if err != nil || narrowPin == nil {
		t.Fatalf("narrow BackToChat PrepareMessageBinding failed: pin=%+v err=%v", narrowPin, err)
	}

	// 2. User widens window -> SetWideLayoutMode(true) makes side panel visible even though narrowShowingSide was false!
	sb.SetWideLayoutMode(true)
	listRes, err := obs.ObserveAppList(context.Background())
	if err != nil || len(listRes.Apps) != 1 || !listRes.Apps[0].Visible {
		t.Fatalf("wide mode after BackToChat must mark active side panel Visible=true, got %+v err=%v", listRes, err)
	}
}
