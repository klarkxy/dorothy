package browser

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"dorothy/internal/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type stubMCPSession struct {
	mu         sync.Mutex
	calls      []recordedCall
	closeCount atomic.Int32
	onCall     func(name string, args map[string]any) (*mcp.CallToolResult, error)
}

func (s *stubMCPSession) CallTool(_ context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	args, _ := params.Arguments.(map[string]any)
	s.mu.Lock()
	s.calls = append(s.calls, recordedCall{Name: params.Name, Args: args})
	fn := s.onCall
	s.mu.Unlock()
	if fn != nil {
		return fn(params.Name, args)
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: "- Page URL: https://work.example/form\n- Page Title: Work Form"}},
	}, nil
}

func (s *stubMCPSession) ListTools(_ context.Context, _ *mcp.ListToolsParams) (*mcp.ListToolsResult, error) {
	return &mcp.ListToolsResult{}, nil
}

func (s *stubMCPSession) Close() error {
	s.closeCount.Add(1)
	return nil
}

func (s *stubMCPSession) callCount(toolName string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.calls {
		if toolName == "" || c.Name == toolName {
			n++
		}
	}
	return n
}

// TestP404_V404_MasterTakeoverAndTabSwitchRejectOldDotActions verifies that when master takes over
// input or switches tabs, stale Dot automation actions carrying old ControlVersion/TabID/Origin are
// immediately rejected and never land on the new tab (V4-04).
func TestP404_V404_MasterTakeoverAndTabSwitchRejectOldDotActions(t *testing.T) {
	stub := &stubMCPSession{}
	mgr := NewManager(ManagerOptions{DataDir: t.TempDir()})
	mgr.connectFn = func(_ context.Context) (mcpSession, error) { return stub, nil }
	defer func() { _ = mgr.Close() }()

	// 1. Dot navigates tab-0 to https://work.example/form.
	navResp, err := mgr.Execute(context.Background(), model.BrowserActionRequest{
		Action: "navigate",
		URL:    "https://work.example/form",
	})
	if err != nil || !navResp.OK {
		t.Fatalf("navigate failed: resp=%+v err=%v", navResp, err)
	}
	if navResp.TabID != "tab-0" || navResp.Origin != "https://work.example" || navResp.Controller != string(ControllerDot) {
		t.Fatalf("unexpected nav tab metadata: %+v", navResp)
	}
	vBefore := navResp.ControlVersion

	// 2. Master takes over input on tab-0 -> ControlVersion increments & Dot clicks are immediately blocked.
	takenTab, err := mgr.TakeoverControl("tab-0", "master editing form")
	if err != nil {
		t.Fatalf("TakeoverControl: %v", err)
	}
	if takenTab.Controller != ControllerMaster || takenTab.ControlVersion != vBefore+1 {
		t.Fatalf("unexpected takeover state: %+v", takenTab)
	}

	// Old Dot click carrying old version fails with ErrControlVersionConflict (0 browser_click calls).
	resp, err := mgr.Execute(context.Background(), model.BrowserActionRequest{
		Action:          "click",
		Target:          "btn-submit",
		TabID:           "tab-0",
		ExpectedVersion: vBefore,
		ExpectedOrigin:  "https://work.example",
	})
	if !errors.Is(err, ErrControlVersionConflict) || resp.ErrorCode != "control_version_conflict" {
		t.Fatalf("expected ErrControlVersionConflict, got resp=%+v err=%v", resp, err)
	}
	// Even without ExpectedVersion, Dot is blocked while master holds control.
	resp, err = mgr.Execute(context.Background(), model.BrowserActionRequest{
		Action: "type",
		Target: "input#comment",
		Text:   "stale dot text",
		Submit: true,
	})
	if !errors.Is(err, ErrMasterInControl) || resp.ErrorCode != "master_in_control" {
		t.Fatalf("expected ErrMasterInControl, got resp=%+v err=%v", resp, err)
	}
	if stub.callCount("browser_click") != 0 || stub.callCount("browser_type") != 0 {
		t.Fatalf("stale Dot actions reached Playwright during master takeover: calls=%+v", stub.calls)
	}

	// 3. Master switches to tab-1 (different site). Stale Dot action targeting tab-0 or old origin MUST NOT land on tab-1!
	tab1, err := mgr.SwitchActiveTab("tab-1", "https://bank.example/transfer", "Bank Transfer")
	if err != nil {
		t.Fatalf("SwitchActiveTab: %v", err)
	}
	if tab1.TabID != "tab-1" || tab1.Origin != "https://bank.example" {
		t.Fatalf("unexpected tab-1 state: %+v", tab1)
	}
	resp, err = mgr.Execute(context.Background(), model.BrowserActionRequest{
		Action: "click",
		Target: "btn-confirm",
		TabID:  "tab-0",
	})
	if !errors.Is(err, ErrTabMismatch) || resp.ErrorCode != "tab_mismatch" {
		t.Fatalf("expected ErrTabMismatch when tab switched, got resp=%+v err=%v", resp, err)
	}
	resp, err = mgr.Execute(context.Background(), model.BrowserActionRequest{
		Action:         "click",
		Target:         "btn-confirm",
		TabID:          "tab-1",
		ExpectedOrigin: "https://work.example",
	})
	if !errors.Is(err, ErrOriginMismatch) || resp.ErrorCode != "origin_mismatch" {
		t.Fatalf("expected ErrOriginMismatch when origin changed, got resp=%+v err=%v", resp, err)
	}
	if stub.callCount("browser_click") != 0 {
		t.Fatalf("stale Dot click landed on tab-1!")
	}

	// 4. Master hands back tab-1 with snapshot readback -> ControlVersion & NavEpoch advance, Dot can act on tab-1.
	stub.mu.Lock()
	stub.onCall = func(name string, args map[string]any) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "- Page URL: https://bank.example/transfer\n- Page Title: Bank Transfer\n- Safe readback"}},
		}, nil
	}
	stub.mu.Unlock()

	released, snap, err := mgr.ReleaseControl(context.Background(), "tab-1", true)
	if err != nil {
		t.Fatalf("ReleaseControl: %v", err)
	}
	if released.Controller != ControllerDot || released.ControlVersion <= tab1.ControlVersion || released.NavEpoch <= tab1.NavEpoch {
		t.Fatalf("expected ControlVersion & NavEpoch advance on ReleaseControl: before=%+v after=%+v", tab1, released)
	}
	if !strings.Contains(snap, `trust="untrusted"`) {
		t.Fatalf("expected D41 untrusted fence on ReleaseControl snapshot, got %q", snap)
	}
	okResp, err := mgr.Execute(context.Background(), model.BrowserActionRequest{
		Action:          "click",
		Target:          "btn-view-details",
		TabID:           "tab-1",
		ExpectedVersion: released.ControlVersion,
		ExpectedOrigin:  "https://bank.example",
	})
	if err != nil || !okResp.OK {
		t.Fatalf("expected Dot click to succeed after handback: resp=%+v err=%v", okResp, err)
	}

	// 5. Mid-connect takeover race check: master takes over during connectFn -> pre-dispatch check blocks CallTool!
	mgr2 := NewManager(ManagerOptions{DataDir: t.TempDir()})
	stub2 := &stubMCPSession{}
	mgr2.connectFn = func(_ context.Context) (mcpSession, error) {
		_, _ = mgr2.TakeoverControl("tab-0", "mid-connect master takeover")
		return stub2, nil
	}
	defer func() { _ = mgr2.Close() }()
	raceResp, raceErr := mgr2.Execute(context.Background(), model.BrowserActionRequest{
		Action: "click",
		Target: "btn-race",
	})
	if !errors.Is(raceErr, ErrMasterInControl) || raceResp.ErrorCode != "master_in_control" || stub2.callCount("browser_click") != 0 {
		t.Fatalf("expected late pre-dispatch takeover rejection with 0 clicks, got resp=%+v err=%v calls=%d", raceResp, raceErr, stub2.callCount("browser_click"))
	}
}

// TestP404_V404_DisconnectNeverReplaysFormSubmitAndRequiresReadback verifies V4-04:
// a mid-flight disconnect on `type(submit=true)` marks the request `outcome_unknown_needs_readback`,
// forbids automatic or explicit replay after reconnect, blocks further writes until readback,
// and unblocks cleanly once a read-only `snapshot` verifies page state.
func TestP404_V404_DisconnectNeverReplaysFormSubmitAndRequiresReadback(t *testing.T) {
	var submitWireCalls atomic.Int32
	var dropFirstSubmit atomic.Bool
	dropFirstSubmit.Store(true)

	newStub := func() *stubMCPSession {
		return &stubMCPSession{
			onCall: func(name string, args map[string]any) (*mcp.CallToolResult, error) {
				switch name {
				case "browser_type":
					submitWireCalls.Add(1)
					if dropFirstSubmit.Swap(false) {
						return nil, mcp.ErrConnectionClosed
					}
					return &mcp.CallToolResult{
						Content: []mcp.Content{&mcp.TextContent{Text: "- Page URL: https://work.example/done\n- Page Title: Submitted"}},
					}, nil
				case "browser_snapshot":
					return &mcp.CallToolResult{
						Content: []mcp.Content{&mcp.TextContent{Text: "- Page URL: https://work.example/done\n- Page Title: Submitted\n- Status: Order #42 created"}},
					}, nil
				default:
					return &mcp.CallToolResult{
						Content: []mcp.Content{&mcp.TextContent{Text: "- Page URL: https://work.example/form\n- Page Title: Work Form"}},
					}, nil
				}
			},
		}
	}

	mgr := NewManager(ManagerOptions{DataDir: t.TempDir()})
	var connects atomic.Int32
	mgr.connectFn = func(_ context.Context) (mcpSession, error) {
		connects.Add(1)
		return newStub(), nil
	}
	defer func() { _ = mgr.Close() }()

	// 1. Submit form -> Playwright disconnects mid-call!
	submitReq := model.BrowserActionRequest{
		Action:    "type",
		Target:    "input#order",
		Text:      "confirm-order-42",
		Submit:    true,
		RequestID: "req-submit-42",
	}
	resp, err := mgr.Execute(context.Background(), submitReq)
	if !errors.Is(err, ErrActionOutcomeUnknown) || !resp.OutcomeUnknown || !resp.NeedsReadback || resp.ErrorCode != "outcome_unknown_needs_readback" {
		t.Fatalf("expected OutcomeUnknown+NeedsReadback on mid-submit disconnect, got resp=%+v err=%v", resp, err)
	}
	if mgr.Connected() {
		t.Fatalf("broken MCP session should be marked disconnected after ErrConnectionClosed")
	}
	rec, ok := mgr.SideEffectRecord("req-submit-42")
	if !ok || rec.Status != SideEffectOutcomeUnknown || !rec.Submit {
		t.Fatalf("expected durable SideEffectOutcomeUnknown record, got %+v ok=%v", rec, ok)
	}

	// 2. Retrying the SAME RequestID after disconnect MUST be rejected (ZERO form replay!).
	retryResp, retryErr := mgr.Execute(context.Background(), submitReq)
	if !errors.Is(retryErr, ErrActionOutcomeUnknown) || !retryResp.OutcomeUnknown || !retryResp.NeedsReadback {
		t.Fatalf("expected replay of unknown RequestID to be rejected, got resp=%+v err=%v", retryResp, retryErr)
	}

	// 3. Issuing a NEW mutating click before readback MUST be rejected with ErrReadbackRequired!
	newWriteResp, newWriteErr := mgr.Execute(context.Background(), model.BrowserActionRequest{
		Action:    "click",
		Target:    "btn-next",
		RequestID: "req-click-after-drop",
	})
	if !errors.Is(newWriteErr, ErrReadbackRequired) || !newWriteResp.NeedsReadback || newWriteResp.ErrorCode != "readback_required" {
		t.Fatalf("expected ErrReadbackRequired before snapshot readback, got resp=%+v err=%v", newWriteResp, newWriteErr)
	}
	if submitWireCalls.Load() != 1 {
		t.Fatalf("form submit was replayed! wire calls=%d want 1", submitWireCalls.Load())
	}

	// 4. Read-only `snapshot` reconnects cleanly, confirms page state, and clears PendingUnknownRequestID!
	snapResp, snapErr := mgr.Execute(context.Background(), model.BrowserActionRequest{Action: "snapshot"})
	if snapErr != nil || !snapResp.OK || !snapResp.Wrapped || !strings.Contains(snapResp.Content, "Order #42 created") {
		t.Fatalf("post-disconnect snapshot readback failed: resp=%+v err=%v", snapResp, snapErr)
	}
	if connects.Load() != 2 {
		t.Fatalf("expected clean reconnect on snapshot readback, connects=%d", connects.Load())
	}

	// Even after readback, replaying old `req-submit-42` is STILL forbidden (never replays unknown submit!).
	if _, againErr := mgr.Execute(context.Background(), submitReq); !errors.Is(againErr, ErrActionOutcomeUnknown) {
		t.Fatalf("expected old unknown RequestID to remain non-replayable, got %v", againErr)
	}
	if submitWireCalls.Load() != 1 {
		t.Fatalf("form submit wire call count must stay 1, got %d", submitWireCalls.Load())
	}

	// A brand-new verified action now succeeds, and replaying its confirmed RequestID is rejected with ErrDuplicateSideEffect.
	clickReq := model.BrowserActionRequest{Action: "click", Target: "btn-ok", RequestID: "req-post-verify-1"}
	okResp, okErr := mgr.Execute(context.Background(), clickReq)
	if okErr != nil || !okResp.OK {
		t.Fatalf("expected new click after readback to succeed: resp=%+v err=%v", okResp, okErr)
	}
	if dupResp, dupErr := mgr.Execute(context.Background(), clickReq); !errors.Is(dupErr, ErrDuplicateSideEffect) || dupResp.ErrorCode != "duplicate_request_id" {
		t.Fatalf("expected ErrDuplicateSideEffect on confirmed RequestID replay, got resp=%+v err=%v", dupResp, dupErr)
	}
}

// TestP404_V404_UnbindSideViewLeavesManagedBrowserAliveAndProfileIsolated verifies that unbinding
// a sidebar Browser App view never closes the managed Playwright browser session or touches user
// browsers, rejects stale ViewIDs, enforces profile isolation, and uses fail-closed D41 nonces.
func TestP404_V404_UnbindSideViewLeavesManagedBrowserAliveAndProfileIsolated(t *testing.T) {
	dataDir := t.TempDir()
	stub := &stubMCPSession{}
	mgr := NewManager(ManagerOptions{DataDir: dataDir})
	mgr.connectFn = func(_ context.Context) (mcpSession, error) { return stub, nil }
	defer func() { _ = mgr.Close() }()

	// Connect Playwright session and parse multi-tab output.
	stub.onCall = func(name string, args map[string]any) (*mcp.CallToolResult, error) {
		if name == "browser_tabs" {
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: "- 0: (current) [Docs](https://docs.example/p4)\n- 1: [Board](https://board.example/tasks)"}},
			}, nil
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "- Page URL: https://docs.example/p4\n- Page Title: Docs"}},
		}, nil
	}
	if _, err := mgr.Execute(context.Background(), model.BrowserActionRequest{Action: "tabs"}); err != nil {
		t.Fatalf("tabs failed: %v", err)
	}
	if tabs := mgr.ListManagedTabs(); len(tabs) != 2 {
		t.Fatalf("expected 2 parsed managed tabs, got %+v", tabs)
	}

	// Bind sidebar view-1 to tab-0.
	bound, err := mgr.BindSideView("tab-0", "view-1")
	if err != nil || bound.BoundViewID != "view-1" {
		t.Fatalf("BindSideView failed: %+v err=%v", bound, err)
	}

	// Unbinding view-1 (when sidebar Browser App closes) MUST NOT close the managed Playwright browser!
	if n := mgr.UnbindSideView("view-1"); n != 1 {
		t.Fatalf("expected 1 tab unbound, got %d", n)
	}
	if !mgr.Connected() || stub.closeCount.Load() != 0 {
		t.Fatalf("UnbindSideView must not close Playwright browser! connected=%v closes=%d", mgr.Connected(), stub.closeCount.Load())
	}

	// Stale closed ViewID MUST be rejected by precheck!
	if resp, err := mgr.Execute(context.Background(), model.BrowserActionRequest{
		Action: "snapshot",
		TabID:  "tab-0",
		ViewID: "view-1",
	}); !errors.Is(err, ErrViewUnbound) || resp.ErrorCode != "view_unbound" {
		t.Fatalf("expected ErrViewUnbound for stale view-1, got resp=%+v err=%v", resp, err)
	}

	// Profile isolation report certifies separation from WebView store and personal browser profiles.
	iso := mgr.ProfileIsolationReport(filepath.Join(dataDir, "mygo-userdata"))
	if !iso.IsolatedFromUserBrowser || !iso.IsolatedFromWebViewStore || iso.SharedCredentialsAllowed || iso.UserBrowserTouched {
		t.Fatalf("unexpected profile isolation report: %+v", iso)
	}

	// Overlapping WebView user-data dir is detected as NOT isolated!
	badIso := mgr.ProfileIsolationReport(mgr.ProfileDir())
	if badIso.IsolatedFromWebViewStore {
		t.Fatalf("expected overlapping chrome-profile / webview dir to fail isolation check: %+v", badIso)
	}

	// DefaultWrapExternal delegates to persona.WrapExternalContent with fresh random nonces.
	w1 := DefaultWrapExternal("browser:snapshot", "hello")
	w2 := DefaultWrapExternal("browser:snapshot", "hello")
	if w1 == w2 || !strings.Contains(w1, `trust="untrusted"`) {
		t.Fatalf("expected distinct D41 nonce tags, got w1=%q w2=%q", w1, w2)
	}
}

// TestP404_VerifierRegressions covers verifier #112 items 1, 2, and 3:
// 1) Action "close" respects MasterInControl / ControlVersion / TabID / ViewID,
// 2) failed readback (res.IsError == true) does NOT clear PendingUnknownRequestID,
// 3) mid-flight context.Canceled on mutating action marks SideEffectOutcomeUnknown (no replay).
func TestP404_VerifierRegressions(t *testing.T) {
	// 1. Action "close" MUST be blocked while master holds control (active or non-active tab) or version is stale.
	stub := &stubMCPSession{}
	mgr := NewManager(ManagerOptions{DataDir: t.TempDir()})
	mgr.connectFn = func(_ context.Context) (mcpSession, error) { return stub, nil }
	defer func() { _ = mgr.Close() }()

	_, _ = mgr.Execute(context.Background(), model.BrowserActionRequest{Action: "navigate", URL: "https://work.example/form"})
	taken, err := mgr.TakeoverControl("tab-0", "master editing")
	if err != nil {
		t.Fatalf("TakeoverControl: %v", err)
	}
	if resp, err := mgr.Execute(context.Background(), model.BrowserActionRequest{Action: "close"}); !errors.Is(err, ErrMasterInControl) || resp.ErrorCode != "master_in_control" {
		t.Fatalf("expected ErrMasterInControl when Dot calls close under master takeover, got resp=%+v err=%v", resp, err)
	}
	if !mgr.Connected() || stub.closeCount.Load() != 0 {
		t.Fatalf("browser session must stay open when Dot close is rejected! connected=%v closes=%d", mgr.Connected(), stub.closeCount.Load())
	}
	if resp, err := mgr.Execute(context.Background(), model.BrowserActionRequest{
		Action:           "close",
		CallerController: string(ControllerMaster),
		ExpectedVersion:  taken.ControlVersion - 1,
	}); !errors.Is(err, ErrControlVersionConflict) || resp.ErrorCode != "control_version_conflict" {
		t.Fatalf("expected ErrControlVersionConflict on stale close version, got resp=%+v err=%v", resp, err)
	}

	// 2 & 3. Mid-flight context.Canceled marks SideEffectOutcomeUnknown; failed snapshot (IsError=true) keeps latch intact!
	var submitCount atomic.Int32
	var snapshotShouldFail atomic.Bool
	snapshotShouldFail.Store(true)

	stub2 := &stubMCPSession{
		onCall: func(name string, args map[string]any) (*mcp.CallToolResult, error) {
			switch name {
			case "browser_type":
				submitCount.Add(1)
				return nil, context.Canceled
			case "browser_snapshot":
				if snapshotShouldFail.Load() {
					return &mcp.CallToolResult{
						IsError: true,
						Content: []mcp.Content{&mcp.TextContent{Text: "snapshot temporarily unavailable"}},
					}, nil
				}
				return &mcp.CallToolResult{
					Content: []mcp.Content{&mcp.TextContent{Text: "- Page URL: https://work.example/done\n- Page Title: Verified"}},
				}, nil
			default:
				return &mcp.CallToolResult{
					Content: []mcp.Content{&mcp.TextContent{Text: "- Page URL: https://work.example/form\n- Page Title: Work"}},
				}, nil
			}
		},
	}
	mgr2 := NewManager(ManagerOptions{DataDir: t.TempDir()})
	mgr2.connectFn = func(_ context.Context) (mcpSession, error) { return stub2, nil }
	defer func() { _ = mgr2.Close() }()

	submitReq := model.BrowserActionRequest{
		Action:    "type",
		Target:    "input#confirm",
		Text:      "ok",
		Submit:    true,
		RequestID: "req-cancel-1",
	}
	resp, err := mgr2.Execute(context.Background(), submitReq)
	if !errors.Is(err, ErrActionOutcomeUnknown) || !resp.OutcomeUnknown || !resp.NeedsReadback {
		t.Fatalf("expected ErrActionOutcomeUnknown on mid-flight context.Canceled, got resp=%+v err=%v", resp, err)
	}
	// Replay of canceled RequestID MUST be blocked!
	if _, repErr := mgr2.Execute(context.Background(), submitReq); !errors.Is(repErr, ErrActionOutcomeUnknown) || submitCount.Load() != 1 {
		t.Fatalf("canceled submit was replayed! err=%v count=%d", repErr, submitCount.Load())
	}

	// Failed snapshot (IsError=true) MUST NOT clear PendingUnknownRequestID!
	if failSnap, failErr := mgr2.Execute(context.Background(), model.BrowserActionRequest{Action: "snapshot"}); failErr == nil || !failSnap.NeedsReadback {
		t.Fatalf("expected failed snapshot to keep NeedsReadback=true, got resp=%+v err=%v", failSnap, failErr)
	}
	if writeResp, writeErr := mgr2.Execute(context.Background(), model.BrowserActionRequest{Action: "click", Target: "btn-1"}); !errors.Is(writeErr, ErrReadbackRequired) {
		t.Fatalf("expected ErrReadbackRequired after failed snapshot readback, got resp=%+v err=%v", writeResp, writeErr)
	}

	// Successful snapshot clears latch cleanly.
	snapshotShouldFail.Store(false)
	if okSnap, okErr := mgr2.Execute(context.Background(), model.BrowserActionRequest{Action: "snapshot"}); okErr != nil || !okSnap.OK {
		t.Fatalf("expected successful snapshot readback, got resp=%+v err=%v", okSnap, okErr)
	}
	if okClick, okErr := mgr2.Execute(context.Background(), model.BrowserActionRequest{Action: "click", Target: "btn-1"}); okErr != nil || !okClick.OK {
		t.Fatalf("expected click to succeed after confirmed snapshot readback, got resp=%+v err=%v", okClick, okErr)
	}
}

// TestP404_ReviewFix_TransportErrorsLockSideEffectAndCloseSession verifies that
// io.ErrUnexpectedEOF, os.ErrClosed, net.ErrClosed, and Windows broken-pipe errors
// during mutating writes land in SideEffectOutcomeUnknown, set PendingUnknownRequestID,
// close the broken session, and block replays.
func TestP404_ReviewFix_TransportErrorsLockSideEffectAndCloseSession(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "unexpected_eof", err: io.ErrUnexpectedEOF},
		{name: "os_closed", err: os.ErrClosed},
		{name: "net_closed", err: net.ErrClosed},
		{name: "windows_pipe_ended", err: errors.New("write |1: The pipe has been ended.")},
		{name: "windows_pipe_closing", err: errors.New("write |1: The pipe is being closed.")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var wireCalls atomic.Int32
			mgr := NewManager(ManagerOptions{DataDir: t.TempDir()})
			mgr.connectFn = func(_ context.Context) (mcpSession, error) {
				return &stubMCPSession{
					onCall: func(name string, args map[string]any) (*mcp.CallToolResult, error) {
						if name == "browser_type" {
							wireCalls.Add(1)
							return nil, tc.err
						}
						return &mcp.CallToolResult{
							Content: []mcp.Content{&mcp.TextContent{Text: "- Page URL: https://work.example/form\n- Page Title: Work"}},
						}, nil
					},
				}, nil
			}
			defer func() { _ = mgr.Close() }()

			reqID := "req-transport-" + tc.name
			req := model.BrowserActionRequest{
				Action:    "type",
				Target:    "input#submit",
				Text:      "pay-now",
				Submit:    true,
				RequestID: reqID,
			}
			resp, err := mgr.Execute(context.Background(), req)
			if !errors.Is(err, ErrActionOutcomeUnknown) || !resp.OutcomeUnknown || !resp.NeedsReadback || resp.ErrorCode != "outcome_unknown_needs_readback" {
				t.Fatalf("expected OutcomeUnknown+NeedsReadback for %s, got resp=%+v err=%v", tc.name, resp, err)
			}
			if mgr.Connected() {
				t.Fatalf("expected broken session closed for %s", tc.name)
			}
			rec, ok := mgr.SideEffectRecord(reqID)
			if !ok || rec.Status != SideEffectOutcomeUnknown {
				t.Fatalf("expected SideEffectOutcomeUnknown record, got %+v ok=%v", rec, ok)
			}
			tab, ok := mgr.ActiveTab()
			if !ok || tab.PendingUnknownRequestID != reqID {
				t.Fatalf("expected PendingUnknownRequestID=%q, got %+v", reqID, tab)
			}
			// Replaying the same RequestID after reconnect MUST be blocked.
			if repResp, repErr := mgr.Execute(context.Background(), req); !errors.Is(repErr, ErrActionOutcomeUnknown) || wireCalls.Load() != 1 {
				t.Fatalf("expected replay blocked with 1 wire call, got resp=%+v err=%v calls=%d", repResp, repErr, wireCalls.Load())
			}
		})
	}
}

// TestP404_ReviewFix_ColdStartRecheckValidatesAllActionsViewIDAndOrigin verifies that
// post-cold-start pre-dispatch re-checks validate ViewID, ExpectedOrigin, TabID, and
// master takeover across both mutating actions and snapshot/screenshot reads.
func TestP404_ReviewFix_ColdStartRecheckValidatesAllActionsViewIDAndOrigin(t *testing.T) {
	// 1. Side view unbound during cold start -> mutating click with old ViewID rejected.
	mgr1 := NewManager(ManagerOptions{DataDir: t.TempDir()})
	stub1 := &stubMCPSession{}
	_, _ = mgr1.BindSideView("tab-0", "view-cold-1")
	mgr1.connectFn = func(_ context.Context) (mcpSession, error) {
		mgr1.UnbindSideView("view-cold-1")
		return stub1, nil
	}
	defer func() { _ = mgr1.Close() }()

	resp1, err1 := mgr1.Execute(context.Background(), model.BrowserActionRequest{
		Action: "click",
		Target: "btn-save",
		TabID:  "tab-0",
		ViewID: "view-cold-1",
	})
	if !errors.Is(err1, ErrViewUnbound) || resp1.ErrorCode != "view_unbound" || stub1.callCount("browser_click") != 0 {
		t.Fatalf("expected ErrViewUnbound after mid-connect unbind, got resp=%+v err=%v calls=%d", resp1, err1, stub1.callCount("browser_click"))
	}

	// 2. Active tab/origin changes during cold start -> snapshot carrying old TabID/ExpectedOrigin rejected.
	mgr2 := NewManager(ManagerOptions{DataDir: t.TempDir()})
	stub2 := &stubMCPSession{}
	_, _ = mgr2.SwitchActiveTab("tab-0", "https://work.example/doc", "Doc")
	// ReleaseControl back to Dot so precheck passes.
	_, _, _ = mgr2.ReleaseControl(context.Background(), "tab-0", false)
	mgr2.connectFn = func(_ context.Context) (mcpSession, error) {
		_, _ = mgr2.SwitchActiveTab("tab-1", "https://secret.example/vault", "Vault")
		return stub2, nil
	}
	defer func() { _ = mgr2.Close() }()

	resp2, err2 := mgr2.Execute(context.Background(), model.BrowserActionRequest{
		Action:         "snapshot",
		TabID:          "tab-0",
		ExpectedOrigin: "https://work.example",
	})
	if !errors.Is(err2, ErrTabMismatch) || resp2.ErrorCode != "tab_mismatch" || stub2.callCount("browser_snapshot") != 0 {
		t.Fatalf("expected ErrTabMismatch on cold-start snapshot, got resp=%+v err=%v calls=%d", resp2, err2, stub2.callCount("browser_snapshot"))
	}

	// 3. Same tab origin changes during cold start -> snapshot carrying old ExpectedOrigin rejected.
	mgr3 := NewManager(ManagerOptions{DataDir: t.TempDir()})
	stub3 := &stubMCPSession{}
	_, _ = mgr3.SwitchActiveTab("tab-0", "https://work.example/doc", "Doc")
	_, _, _ = mgr3.ReleaseControl(context.Background(), "tab-0", false)
	mgr3.connectFn = func(_ context.Context) (mcpSession, error) {
		_, _ = mgr3.SwitchActiveTab("tab-0", "https://other.example/login", "Login")
		return stub3, nil
	}
	defer func() { _ = mgr3.Close() }()

	resp3, err3 := mgr3.Execute(context.Background(), model.BrowserActionRequest{
		Action:         "snapshot",
		TabID:          "tab-0",
		ExpectedOrigin: "https://work.example",
	})
	if !errors.Is(err3, ErrOriginMismatch) || resp3.ErrorCode != "origin_mismatch" || stub3.callCount("browser_snapshot") != 0 {
		t.Fatalf("expected ErrOriginMismatch on cold-start snapshot, got resp=%+v err=%v calls=%d", resp3, err3, stub3.callCount("browser_snapshot"))
	}

	// 4. Master takes over during cold start -> Dot screenshot rejected before wire dispatch.
	mgr4 := NewManager(ManagerOptions{DataDir: t.TempDir()})
	stub4 := &stubMCPSession{}
	mgr4.connectFn = func(_ context.Context) (mcpSession, error) {
		_, _ = mgr4.TakeoverControl("tab-0", "master typing password")
		return stub4, nil
	}
	defer func() { _ = mgr4.Close() }()

	resp4, err4 := mgr4.Execute(context.Background(), model.BrowserActionRequest{
		Action: "screenshot",
		TabID:  "tab-0",
	})
	if !errors.Is(err4, ErrMasterInControl) || resp4.ErrorCode != "master_in_control" || stub4.callCount("browser_take_screenshot") != 0 {
		t.Fatalf("expected ErrMasterInControl on cold-start screenshot, got resp=%+v err=%v calls=%d", resp4, err4, stub4.callCount("browser_take_screenshot"))
	}
}

// TestP404_ReviewFix_MasterTakeoverReadIsolationReleaseRaceAndStaleTabCleanup verifies:
// 1) Dot cannot execute snapshot or screenshot during master takeover,
// 2) ReleaseControl pins TabID & ControlVersion so concurrent re-takeover or tab switch is not overwritten,
// 3) syncTabStateFromOutput prunes closed tabs and bumps ControlVersion on active tab switch.
func TestP404_ReviewFix_MasterTakeoverReadIsolationReleaseRaceAndStaleTabCleanup(t *testing.T) {
	// 1. Read isolation during master takeover.
	stub := &stubMCPSession{}
	mgr := NewManager(ManagerOptions{DataDir: t.TempDir()})
	mgr.connectFn = func(_ context.Context) (mcpSession, error) { return stub, nil }
	defer func() { _ = mgr.Close() }()

	_, _ = mgr.Execute(context.Background(), model.BrowserActionRequest{Action: "navigate", URL: "https://login.example/auth"})
	if _, err := mgr.TakeoverControl("tab-0", "entering password"); err != nil {
		t.Fatalf("TakeoverControl: %v", err)
	}
	if resp, err := mgr.Execute(context.Background(), model.BrowserActionRequest{Action: "snapshot"}); !errors.Is(err, ErrMasterInControl) || resp.ErrorCode != "master_in_control" {
		t.Fatalf("expected Dot snapshot blocked under master takeover, got resp=%+v err=%v", resp, err)
	}
	if resp, err := mgr.Execute(context.Background(), model.BrowserActionRequest{Action: "screenshot"}); !errors.Is(err, ErrMasterInControl) || resp.ErrorCode != "master_in_control" {
		t.Fatalf("expected Dot screenshot blocked under master takeover, got resp=%+v err=%v", resp, err)
	}
	if stub.callCount("browser_snapshot") != 0 || stub.callCount("browser_take_screenshot") != 0 {
		t.Fatalf("Dot read actions reached Playwright during master takeover: calls=%+v", stub.calls)
	}

	// 2a. ReleaseControl race: concurrent TakeoverControl during snapshot readback must NOT be overwritten.
	stub.mu.Lock()
	stub.onCall = func(name string, args map[string]any) (*mcp.CallToolResult, error) {
		if name == "browser_snapshot" {
			_, _ = mgr.TakeoverControl("tab-0", "master re-took control mid-release")
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "- Page URL: https://login.example/auth\n- Page Title: Auth"}},
		}, nil
	}
	stub.mu.Unlock()

	if _, _, err := mgr.ReleaseControl(context.Background(), "", true); !errors.Is(err, ErrControlVersionConflict) {
		t.Fatalf("expected ErrControlVersionConflict when TakeoverControl raced ReleaseControl, got %v", err)
	}
	cur, _ := mgr.ActiveTab()
	if cur.Controller != ControllerMaster {
		t.Fatalf("expected tab-0 to remain ControllerMaster after raced ReleaseControl, got %+v", cur)
	}

	// 2b. ReleaseControl race: concurrent SwitchActiveTab during snapshot readback (with tabID=="") must NOT overwrite new tab or old tab.
	stub.mu.Lock()
	stub.onCall = func(name string, args map[string]any) (*mcp.CallToolResult, error) {
		if name == "browser_snapshot" {
			_, _ = mgr.SwitchActiveTab("tab-1", "https://bank.example/pay", "Bank")
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "- Page URL: https://login.example/auth\n- Page Title: Auth"}},
		}, nil
	}
	stub.mu.Unlock()

	if _, _, err := mgr.ReleaseControl(context.Background(), "", true); !errors.Is(err, ErrControlVersionConflict) {
		t.Fatalf("expected ErrControlVersionConflict when SwitchActiveTab raced ReleaseControl, got %v", err)
	}
	for _, tab := range mgr.ListManagedTabs() {
		if tab.Controller != ControllerMaster {
			t.Fatalf("expected both tab-0 and tab-1 to remain ControllerMaster after raced ReleaseControl, got %+v", tab)
		}
	}

	// 3. Stale closed tab cleanup in syncTabStateFromOutput: closing master-held tab-1 in browser unblocks close.
	// Hand back tab-0 first (without snapshot) so only tab-1 is ControllerMaster.
	if _, _, err := mgr.ReleaseControl(context.Background(), "tab-0", false); err != nil {
		t.Fatalf("ReleaseControl tab-0: %v", err)
	}
	// Currently tab-1 is active & ControllerMaster -> Dot close is blocked.
	if resp, err := mgr.Execute(context.Background(), model.BrowserActionRequest{Action: "close"}); !errors.Is(err, ErrMasterInControl) || resp.ErrorCode != "master_in_control" {
		t.Fatalf("expected close blocked while tab-1 is open under master, got resp=%+v err=%v", resp, err)
	}
	// Record tab-0 version before browser_tabs reports tab-1 closed and tab-0 active.
	var tab0Before ManagedTabState
	for _, tab := range mgr.ListManagedTabs() {
		if tab.TabID == "tab-0" {
			tab0Before = tab
		}
	}
	stub.mu.Lock()
	stub.onCall = func(name string, args map[string]any) (*mcp.CallToolResult, error) {
		if name == "browser_tabs" {
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: "- 0: (current) [Login](https://login.example/auth)"}},
			}, nil
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "- Page URL: https://login.example/auth\n- Page Title: Login"}},
		}, nil
	}
	stub.mu.Unlock()

	if _, err := mgr.Execute(context.Background(), model.BrowserActionRequest{Action: "tabs"}); err != nil {
		t.Fatalf("tabs failed: %v", err)
	}
	remaining := mgr.ListManagedTabs()
	if len(remaining) != 1 || remaining[0].TabID != "tab-0" {
		t.Fatalf("expected closed tab-1 pruned from managed tabs, got %+v", remaining)
	}
	if remaining[0].ControlVersion <= tab0Before.ControlVersion {
		t.Fatalf("expected tab-0 ControlVersion bumped when active tab changed from tab-1 to tab-0: before=%d after=%d", tab0Before.ControlVersion, remaining[0].ControlVersion)
	}
	// Now Dot close succeeds cleanly since no open tab is controlled by master.
	if closeResp, closeErr := mgr.Execute(context.Background(), model.BrowserActionRequest{Action: "close"}); closeErr != nil || !closeResp.OK {
		t.Fatalf("expected close to succeed after closed master tab pruned, got resp=%+v err=%v", closeResp, closeErr)
	}
}

func TestProfileIsolationCanonicalAndOverlapCases(t *testing.T) {
	t.Run("symlinked profile overlaps", func(t *testing.T) {
		root := t.TempDir()
		realDataDir := filepath.Join(root, "real-data")
		realProfileDir := filepath.Join(realDataDir, "chrome-profile")
		if err := os.MkdirAll(realProfileDir, 0o755); err != nil {
			t.Fatal(err)
		}
		aliasDataDir := filepath.Join(root, "alias-data")
		createTestDirLink(t, realDataDir, aliasDataDir)
		aliasProfileDir := filepath.Join(root, "alias-profile")
		createTestDirLink(t, realProfileDir, aliasProfileDir)

		mgr := NewManager(ManagerOptions{DataDir: aliasDataDir})

		overlappingWebViewDirs := []struct {
			name string
			dir  string
		}{
			{name: "canonical target dir", dir: realProfileDir},
			{name: "symlinked profile dir", dir: aliasProfileDir},
			{name: "nonexistent nested under symlinked profile", dir: filepath.Join(aliasProfileDir, "nested", "sub")},
		}
		for _, tc := range overlappingWebViewDirs {
			t.Run(tc.name, func(t *testing.T) {
				iso := mgr.ProfileIsolationReport(tc.dir)
				if iso.IsolatedFromWebViewStore {
					t.Fatalf("expected webview dir %q to overlap managed profile %q, got iso=%+v", tc.dir, iso.ManagedProfileDir, iso)
				}
			})
		}

		t.Run("sibling userdata dir", func(t *testing.T) {
			siblingDir := filepath.Join(realDataDir, "mygo-userdata")
			iso := mgr.ProfileIsolationReport(siblingDir)
			if !iso.IsolatedFromWebViewStore {
				t.Fatalf("expected webview dir %q to be isolated from managed profile %q, got iso=%+v", siblingDir, iso.ManagedProfileDir, iso)
			}
		})
	})

	t.Run("double-dot and sibling overlap checks", func(t *testing.T) {
		root := t.TempDir()
		realDataDir := filepath.Join(root, "real-data")
		realProfileDir := filepath.Join(realDataDir, "chrome-profile")
		if err := os.MkdirAll(realProfileDir, 0o755); err != nil {
			t.Fatal(err)
		}

		mgr := NewManager(ManagerOptions{DataDir: realDataDir})

		overlappingWebViewDirs := []struct {
			name string
			dir  string
		}{
			{name: "double-dot prefixed child dir", dir: filepath.Join(realProfileDir, "..hidden")},
			{name: "nested under double-dot prefixed child dir", dir: filepath.Join(realProfileDir, "..hidden", "sub")},
		}
		for _, tc := range overlappingWebViewDirs {
			t.Run(tc.name, func(t *testing.T) {
				iso := mgr.ProfileIsolationReport(tc.dir)
				if iso.IsolatedFromWebViewStore {
					t.Fatalf("expected webview dir %q to overlap managed profile %q, got iso=%+v", tc.dir, iso.ManagedProfileDir, iso)
				}
			})
		}

		isolatedWebViewDirs := []struct {
			name string
			dir  string
		}{
			{name: "sibling userdata dir", dir: filepath.Join(realDataDir, "mygo-userdata")},
			{name: "double-dot prefixed sibling dir", dir: filepath.Join(realDataDir, "..sibling")},
			{name: "prefix-sharing sibling dir", dir: filepath.Join(realDataDir, "chrome-profile-2")},
		}
		for _, tc := range isolatedWebViewDirs {
			t.Run(tc.name, func(t *testing.T) {
				iso := mgr.ProfileIsolationReport(tc.dir)
				if !iso.IsolatedFromWebViewStore {
					t.Fatalf("expected webview dir %q to be isolated from managed profile %q, got iso=%+v", tc.dir, iso.ManagedProfileDir, iso)
				}
			})
		}
	})

	t.Run("pathsOverlapWithCase", func(t *testing.T) {
		root := t.TempDir()
		caseTests := []struct {
			name            string
			a               string
			b               string
			caseInsensitive bool
			want            bool
		}{
			{
				name:            "identical path differing in case (windows)",
				a:               filepath.Join(root, "Dorothy", "Chrome-Profile"),
				b:               filepath.Join(root, "dorothy", "chrome-profile"),
				caseInsensitive: true,
				want:            true,
			},
			{
				name:            "identical path differing in case (case-sensitive)",
				a:               filepath.Join(root, "Dorothy", "Chrome-Profile"),
				b:               filepath.Join(root, "dorothy", "chrome-profile"),
				caseInsensitive: false,
				want:            false,
			},
			{
				name:            "nested path differing in case (windows)",
				a:               filepath.Join(root, "Dorothy", "Chrome-Profile"),
				b:               filepath.Join(root, "dorothy", "chrome-profile", "Default"),
				caseInsensitive: true,
				want:            true,
			},
			{
				name:            "parent-child reversed differing in case (windows)",
				a:               filepath.Join(root, "dorothy", "chrome-profile", "Default"),
				b:               filepath.Join(root, "Dorothy", "Chrome-Profile"),
				caseInsensitive: true,
				want:            true,
			},
			{
				name:            "nested path differing in case (case-sensitive)",
				a:               filepath.Join(root, "Dorothy", "Chrome-Profile"),
				b:               filepath.Join(root, "dorothy", "chrome-profile", "Default"),
				caseInsensitive: false,
				want:            false,
			},
			{
				name:            "double-dot prefixed child differing in case (windows)",
				a:               filepath.Join(root, "Dorothy", "Chrome-Profile"),
				b:               filepath.Join(root, "dorothy", "chrome-profile", "..cache"),
				caseInsensitive: true,
				want:            true,
			},
			{
				name:            "prefix-sharing sibling differing in case (windows)",
				a:               filepath.Join(root, "Dorothy", "Chrome-Profile"),
				b:               filepath.Join(root, "dorothy", "chrome-profile-2"),
				caseInsensitive: true,
				want:            false,
			},
			{
				name:            "empty path does not overlap",
				a:               "",
				b:               filepath.Join(root, "dorothy", "chrome-profile"),
				caseInsensitive: true,
				want:            false,
			},
		}
		for _, tc := range caseTests {
			t.Run(tc.name, func(t *testing.T) {
				if got := pathsOverlapWithCase(tc.a, tc.b, tc.caseInsensitive); got != tc.want {
					t.Fatalf("pathsOverlapWithCase(%q, %q, %v) = %v, want %v", tc.a, tc.b, tc.caseInsensitive, got, tc.want)
				}
			})
		}
	})
}
