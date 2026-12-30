package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	nethtml "golang.org/x/net/html"

	"dorothy/internal/model"
)

// simulatedExtAppsGuest simulates an unmodified community @modelcontextprotocol/ext-apps
// `ui://` page that speaks pure JSON-RPC 2.0 over PostMessageTransport and knows
// nothing about Dorothy's internal ViewID, NavEpoch, ChannelToken, or CoreViewGrant.
type simulatedExtAppsGuest struct {
	mu               sync.Mutex
	host             *MCPAppHost
	handle           MCPExtAppSessionHandle
	nextID           int
	toolInputs       []map[string]any
	toolResults      []MCPExtAppCallToolResult
	contextUpdates   []MCPExtAppHostContext
	rawNotifications []MCPExtAppJSONRPCMessage
	lastAppliedTheme string
	lastAppliedFont  int
	lastDisplayMode  MCPExtDisplayMode
	lastLayoutMode   DorothyLayoutMode
}

func attachSimulatedExtAppsGuest(t *testing.T, host *MCPAppHost, handle MCPExtAppSessionHandle, inst *FakeWebViewInstance) *simulatedExtAppsGuest {
	t.Helper()
	g := &simulatedExtAppsGuest{
		host:   host,
		handle: handle,
	}
	if inst != nil {
		inst.SetEvalHandler(func(script string) (any, error) {
			const prefix = "window.__dorothyDeliverMCPMessage&&window.__dorothyDeliverMCPMessage("
			const suffix = ");"
			if strings.HasPrefix(script, prefix) && strings.HasSuffix(script, suffix) {
				raw := strings.TrimSuffix(strings.TrimPrefix(script, prefix), suffix)
				var msg MCPExtAppJSONRPCMessage
				if err := json.Unmarshal([]byte(raw), &msg); err != nil {
					return nil, fmt.Errorf("guest failed to parse delivered MCP JSON-RPC: %w", err)
				}
				g.onHostNotification(msg)
			}
			return "ok", nil
		})
	}
	return g
}

func (g *simulatedExtAppsGuest) onHostNotification(msg MCPExtAppJSONRPCMessage) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rawNotifications = append(g.rawNotifications, msg)
	switch msg.Method {
	case MCPExtMethodToolInput:
		var p struct {
			Arguments map[string]any `json:"arguments"`
		}
		if json.Unmarshal(msg.Params, &p) == nil {
			g.toolInputs = append(g.toolInputs, p.Arguments)
		}
	case MCPExtMethodToolResult:
		var res MCPExtAppCallToolResult
		if json.Unmarshal(msg.Params, &res) == nil {
			g.toolResults = append(g.toolResults, res)
		}
	case MCPExtMethodHostContextChanged:
		var ctx MCPExtAppHostContext
		if json.Unmarshal(msg.Params, &ctx) == nil {
			g.contextUpdates = append(g.contextUpdates, ctx)
			if ctx.Theme != "" {
				g.lastAppliedTheme = ctx.Theme
			}
			if ctx.FontSize > 0 {
				g.lastAppliedFont = ctx.FontSize
			}
			if ctx.DisplayMode != "" {
				g.lastDisplayMode = ctx.DisplayMode
			}
			if ctx.LayoutMode != "" {
				g.lastLayoutMode = ctx.LayoutMode
			}
		}
	}
}

func (g *simulatedExtAppsGuest) sendRequest(ctx context.Context, method string, params any) (MCPExtAppJSONRPCMessage, error) {
	g.mu.Lock()
	g.nextID++
	id := g.nextID
	handle := g.handle
	g.mu.Unlock()

	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return MCPExtAppJSONRPCMessage{}, err
		}
		rawParams = b
	}
	wire, err := json.Marshal(MCPExtAppJSONRPCMessage{
		JSONRPC: MCPExtAppsJSONRPCVersion,
		ID:      json.RawMessage(fmt.Sprintf("%d", id)),
		Method:  method,
		Params:  rawParams,
	})
	if err != nil {
		return MCPExtAppJSONRPCMessage{}, err
	}
	respBytes, err := g.host.HandleExtAppMessage(ctx, handle, wire)
	if err != nil {
		return MCPExtAppJSONRPCMessage{}, err
	}
	var resp MCPExtAppJSONRPCMessage
	if err := json.Unmarshal(respBytes, &resp); err != nil {
		return MCPExtAppJSONRPCMessage{}, err
	}
	return resp, nil
}

func (g *simulatedExtAppsGuest) sendNotification(ctx context.Context, method string, params any) error {
	g.mu.Lock()
	handle := g.handle
	g.mu.Unlock()

	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		rawParams = b
	}
	wire, err := json.Marshal(MCPExtAppJSONRPCMessage{
		JSONRPC: MCPExtAppsJSONRPCVersion,
		Method:  method,
		Params:  rawParams,
	})
	if err != nil {
		return err
	}
	_, err = g.host.HandleExtAppMessage(ctx, handle, wire)
	return err
}

func (g *simulatedExtAppsGuest) initialize(ctx context.Context, protocolVersion, appName string, modes []string) (MCPExtAppInitializeResult, *MCPExtAppJSONRPCError, error) {
	resp, err := g.sendRequest(ctx, MCPExtMethodUIInitialize, MCPExtAppInitializeParams{
		ProtocolVersion: protocolVersion,
		AppInfo:         MCPExtAppImplementation{Name: appName, Version: "1.0.0"},
		AppCapabilities: MCPExtAppCapabilities{AvailableDisplayModes: modes},
	})
	if err != nil {
		return MCPExtAppInitializeResult{}, nil, err
	}
	if resp.Error != nil {
		return MCPExtAppInitializeResult{}, resp.Error, nil
	}
	raw, _ := json.Marshal(resp.Result)
	var out MCPExtAppInitializeResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return MCPExtAppInitializeResult{}, nil, err
	}
	g.mu.Lock()
	g.lastAppliedTheme = out.HostContext.Theme
	g.lastAppliedFont = out.HostContext.FontSize
	g.lastDisplayMode = out.HostContext.DisplayMode
	g.lastLayoutMode = out.HostContext.LayoutMode
	g.mu.Unlock()
	return out, nil, nil
}

func (g *simulatedExtAppsGuest) requestDisplayMode(ctx context.Context, mode string) (MCPExtDisplayModeResult, *MCPExtAppJSONRPCError, error) {
	resp, err := g.sendRequest(ctx, MCPExtMethodUIRequestDisplayMode, MCPExtDisplayModeRequest{Mode: mode})
	if err != nil {
		return MCPExtDisplayModeResult{}, nil, err
	}
	if resp.Error != nil {
		return MCPExtDisplayModeResult{}, resp.Error, nil
	}
	raw, _ := json.Marshal(resp.Result)
	var out MCPExtDisplayModeResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return MCPExtDisplayModeResult{}, nil, err
	}
	return out, nil, nil
}

func (g *simulatedExtAppsGuest) callServerTool(ctx context.Context, name string, args map[string]any, meta map[string]any) (MCPExtAppCallToolResult, *MCPExtAppJSONRPCError, error) {
	resp, err := g.sendRequest(ctx, MCPExtMethodToolsCall, MCPExtAppToolCallParams{
		Name:      name,
		Arguments: args,
		Meta:      meta,
	})
	if err != nil {
		return MCPExtAppCallToolResult{}, nil, err
	}
	if resp.Error != nil {
		return MCPExtAppCallToolResult{}, resp.Error, nil
	}
	raw, _ := json.Marshal(resp.Result)
	var out MCPExtAppCallToolResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return MCPExtAppCallToolResult{}, nil, err
	}
	return out, nil, nil
}

// TestMCPAppExt_HandshakeInitialResultAndThemeFontSizeSync verifies:
// 1. An unmodified @modelcontextprotocol/ext-apps ui:// page completes ui/initialize
//   - ui/notifications/initialized and receives tool-input & tool-result without re-running the tool.
//     2. Host Theme (light/dark/system) & FontSize are synced on handshake AND pushed live via
//     ui/notifications/host-context-changed on State config/system-dark changes WITHOUT
//     calling RefreshApp, rotating NavEpoch/ChannelToken, or waking the Agent.
//     3. Sanitized HTML keeps host CSP first in <head>, strips comments, and leaks zero credentials.
func TestMCPAppExt_HandshakeInitialResultAndThemeFontSizeSync(t *testing.T) {
	ctx := context.Background()
	eng, invoker, coreGrants := startTestCoreEngineForP217(t)
	caps := eng.Capabilities()
	mockSrv := newMockMCPAppsServer()
	registerMockGitHubMCP(t, caps, mockSrv)

	fakeWV := NewFakeWebViewBackend()
	spy := &spyCoreBridge{
		snap: model.StateSnapshot{
			Config: model.AppConfig{
				Theme:      "dark",
				FontSize:   15,
				FontFamily: "Microsoft YaHei UI",
			},
		},
	}
	st := NewState(spy)
	st.SetWebViewBackend(fakeWV)

	host := NewMCPAppHost(st.Sidebar(), caps, invoker)
	host.SetCoreGrantManager(coreGrants)
	st.SetMCPAppHost(host)

	// Run initial tool once on the standard channel.
	initInput := map[string]any{"repo": "klarkxy/dorothy", "number": "19"}
	initRes, capErr := caps.Invoke(ctx, model.CapabilityInvokeRequest{
		Connection: "github",
		Operation:  "get-pr",
		Input:      initInput,
		ObjectRef:  "19",
	})
	if capErr != nil {
		t.Fatalf("initial get-pr invoke failed: %v", capErr)
	}
	callsBeforeMount := mockSrv.getPRCalls.Load()

	proj := ViewSnapshotProjection{Theme: "dark", FontSize: 15, FontFamily: "微软雅黑"}
	rec, snap, err := host.MountMCPApp(ctx, MCPAppMountOptions{
		AppID:          "ext-pr-view",
		Title:          "PR #19 Viewer",
		Connection:     "github",
		Operation:      "get-pr",
		ObjectRef:      "19",
		InitialInput:   initInput,
		InitialResult:  &initRes,
		AllowedTools:   []string{"github/get-pr"},
		AllowWrite:     false,
		GrantedObjects: []string{"19"},
	}, proj, true)
	if err != nil {
		t.Fatalf("MountMCPApp: %v", err)
	}
	if rec.Mode != PresentationMCPApp || rec.FallbackActive {
		t.Fatalf("expected active PresentationMCPApp, got %+v", rec)
	}

	// Verify sanitized HTML preserves host CSP first in <head>, has no comments,
	// carries read-only theme/font-size meta + PostMessage shim, and leaks zero secrets.
	insts := fakeWV.Instances()
	if len(insts) == 0 {
		t.Fatalf("expected FakeWebViewInstance")
	}
	inst := insts[len(insts)-1]
	mountedHTML := inst.HTML()
	if !strings.Contains(mountedHTML, MCPAppSandboxCSPMeta) {
		t.Fatalf("missing host CSP meta tag")
	}
	if !strings.Contains(mountedHTML, `name="dorothy-theme-preference" content="dark"`) {
		t.Fatalf("missing dorothy-theme-preference meta tag in sanitized HTML")
	}
	if !strings.Contains(mountedHTML, `name="dorothy-font-size" content="15"`) {
		t.Fatalf("missing dorothy-font-size meta tag in sanitized HTML")
	}
	if !strings.Contains(mountedHTML, `id="dorothy-mcp-ext-apps-shim"`) {
		t.Fatalf("missing PostMessage transport shim script in sanitized HTML")
	}
	bindingBefore, ok := st.Sidebar().BindingFor(snap.AppID)
	if !ok {
		t.Fatalf("missing ViewBinding")
	}
	for _, forbidden := range []string{"ipc.json", eng.IPCInfo().Token, bindingBefore.ChannelToken, "window.mygo", "unsafe-eval", "<!--"} {
		if forbidden != "" && strings.Contains(mountedHTML, forbidden) {
			t.Fatalf("sanitized MCP App HTML leaked or preserved forbidden string %q", forbidden)
		}
	}
	// Verify CSP is still the very first element in <head> via HTML5 parser.
	doc, parseErr := nethtml.Parse(strings.NewReader(mountedHTML))
	if parseErr != nil {
		t.Fatalf("parse sanitized HTML: %v", parseErr)
	}
	var headFirstEl *nethtml.Node
	var findHead func(*nethtml.Node)
	findHead = func(n *nethtml.Node) {
		if n.Type == nethtml.CommentNode {
			t.Fatalf("HTML comment survived sanitization")
		}
		if n.Type == nethtml.ElementNode && n.Data == "head" && headFirstEl == nil {
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if c.Type == nethtml.ElementNode {
					headFirstEl = c
					break
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			findHead(c)
		}
	}
	findHead(doc)
	if headFirstEl == nil || headFirstEl.Data != "meta" {
		t.Fatalf("first <head> element must be host CSP <meta>, got %+v", headFirstEl)
	}

	// Host creates the host-side session handle; guest page remains completely unmodified.
	handle, ok := host.SessionHandleForApp(snap.AppID)
	if !ok {
		t.Fatalf("SessionHandleForApp failed")
	}
	guest := attachSimulatedExtAppsGuest(t, host, handle, inst)

	// Step 1: Standard `ui/initialize` handshake.
	initResp, rpcErr, err := guest.initialize(ctx, MCPExtAppsProtocolVersion, "community-pr-viewer", []string{"inline", "fullscreen"})
	if err != nil || rpcErr != nil {
		t.Fatalf("ui/initialize failed: err=%v rpcErr=%+v", err, rpcErr)
	}
	if initResp.ProtocolVersion != MCPExtAppsProtocolVersion {
		t.Fatalf("expected protocolVersion %q, got %q", MCPExtAppsProtocolVersion, initResp.ProtocolVersion)
	}
	if initResp.HostInfo.Name != MCPExtAppsHostName {
		t.Fatalf("expected hostInfo.name=%q, got %+v", MCPExtAppsHostName, initResp.HostInfo)
	}
	if initResp.HostCapabilities.ServerTools == nil {
		t.Fatalf("expected hostCapabilities.serverTools declared when view has AllowedTools")
	}
	hc := initResp.HostContext
	if hc.Theme != "dark" || hc.ThemePreference != "dark" || hc.FontSize != 15 {
		t.Fatalf("unexpected initial hostContext theme/fontSize: %+v", hc)
	}
	if hc.DisplayMode != MCPExtDisplayModeInline || len(hc.AvailableDisplayModes) != 1 || hc.AvailableDisplayModes[0] != MCPExtDisplayModeInline {
		t.Fatalf("unexpected displayMode capabilities: %+v", hc)
	}
	if hc.LayoutMode != DorothyLayoutSidePanel || hc.SingleActivePanel == nil || !*hc.SingleActivePanel {
		t.Fatalf("expected wide side_panel singleActivePanel=true, got %+v", hc)
	}
	if hc.Styles == nil || hc.Styles.Variables["--font-text-md-size"] != "15px" || hc.Styles.Variables["--color-background-primary"] != "#161317" {
		t.Fatalf("unexpected initial host CSS variables: %+v", hc.Styles)
	}
	if hc.ToolInfo == nil || hc.ToolInfo.Tool.Name != "get_pr" {
		t.Fatalf("expected toolInfo.tool.name=get_pr, got %+v", hc.ToolInfo)
	}

	// Step 2: Guest sends `ui/notifications/initialized` -> receives initial tool-input & tool-result
	// WITHOUT re-executing the MCP tool!
	if err := guest.sendNotification(ctx, MCPExtMethodUIInitialized, map[string]any{}); err != nil {
		t.Fatalf("ui/notifications/initialized failed: %v", err)
	}
	if mockSrv.getPRCalls.Load() != callsBeforeMount {
		t.Fatalf("handshake must NOT re-execute MCP tool (calls %d -> %d)", callsBeforeMount, mockSrv.getPRCalls.Load())
	}
	guest.mu.Lock()
	gotInputs := len(guest.toolInputs)
	gotResults := len(guest.toolResults)
	var firstResult MCPExtAppCallToolResult
	if gotResults > 0 {
		firstResult = guest.toolResults[0]
	}
	guest.mu.Unlock()
	if gotInputs != 1 || gotResults != 1 {
		t.Fatalf("expected 1 tool-input and 1 tool-result after initialized, got inputs=%d results=%d", gotInputs, gotResults)
	}
	if firstResult.IsError || fmt.Sprint(firstResult.StructuredContent["revision"]) != "sha-rev-101" {
		t.Fatalf("unexpected initial tool-result delivered to guest: %+v", firstResult)
	}

	// Step 3: Live Theme & FontSize updates via State.ApplyEvent(EventConfigChanged) -> pushed to guest
	// WITHOUT calling RefreshApp, rotating NavEpoch/ChannelToken, or waking the Agent!
	st.ApplyEvent(model.Event{
		Kind: model.EventConfigChanged,
		Seq:  10,
		Config: &model.AppConfig{
			Theme:      "light",
			FontSize:   18,
			FontFamily: "SimSun",
		},
	})

	// Switch to Theme="system" and toggle OS dark mode (true -> false).
	st.ApplyEvent(model.Event{
		Kind: model.EventConfigChanged,
		Seq:  11,
		Config: &model.AppConfig{
			Theme:      "system",
			FontSize:   13,
			FontFamily: "",
		},
	})
	st.SetSystemDark(true)
	st.SetSystemDark(false)

	// Unrelated config change (Persona/Address only) must NOT emit spurious host-context-changed.
	guest.mu.Lock()
	updatesBeforeNoop := len(guest.contextUpdates)
	guest.mu.Unlock()
	st.ApplyEvent(model.Event{
		Kind: model.EventConfigChanged,
		Seq:  12,
		Config: &model.AppConfig{
			Theme:      "system",
			FontSize:   13,
			FontFamily: "",
			Persona:    "温柔细心",
		},
	})
	guest.mu.Lock()
	updatesAfterNoop := len(guest.contextUpdates)
	guest.mu.Unlock()
	if updatesAfterNoop != updatesBeforeNoop {
		t.Fatalf("unrelated config update must not emit spurious host-context-changed (%d -> %d)", updatesBeforeNoop, updatesAfterNoop)
	}

	// Verify NavEpoch, ChannelToken, RefreshCount, and WakeCount remained completely untouched!
	bindingAfter, ok := st.Sidebar().BindingFor(snap.AppID)
	if !ok {
		t.Fatalf("missing ViewBinding after theme broadcasts")
	}
	if bindingAfter.NavEpoch != bindingBefore.NavEpoch || bindingAfter.ChannelToken != bindingBefore.ChannelToken {
		t.Fatalf("hot theme/font-size sync must NOT rotate NavEpoch or ChannelToken: before=(%d) after=(%d)", bindingBefore.NavEpoch, bindingAfter.NavEpoch)
	}
	metrics := st.Sidebar().Metrics()
	if metrics.RefreshCount != 0 || metrics.WakeCount != 0 {
		t.Fatalf("hot theme/font-size sync must NOT refresh or wake Agent: %+v", metrics)
	}

	guest.mu.Lock()
	updates := append([]MCPExtAppHostContext(nil), guest.contextUpdates...)
	guest.mu.Unlock()
	if len(updates) < 4 {
		t.Fatalf("expected at least 4 host-context-changed updates (light/18, system-light/13, system-dark/13, system-light/13), got %d: %+v", len(updates), updates)
	}
	if updates[0].Theme != "light" || updates[0].ThemePreference != "light" || updates[0].FontSize != 18 || updates[0].Styles.Variables["--font-text-md-size"] != "18px" || updates[0].Styles.Variables["--color-background-primary"] != "#FAF7F4" {
		t.Fatalf("unexpected update[0] (light/18): %+v", updates[0])
	}
	if updates[2].Theme != "dark" || updates[2].ThemePreference != "system" || updates[2].FontSize != 13 || updates[2].Styles.Variables["--color-background-primary"] != "#161317" {
		t.Fatalf("unexpected update[2] (system dark/13): %+v", updates[2])
	}
	if updates[3].Theme != "light" || updates[3].ThemePreference != "system" || updates[3].FontSize != 13 || updates[3].Styles.Variables["--color-background-primary"] != "#FAF7F4" {
		t.Fatalf("unexpected update[3] (system light/13): %+v", updates[3])
	}

	// Step 4: External MCP notification converges a wait & pushes live tool-result notification.
	if _, wErr := caps.RegisterWait(model.CapabilityWaitSpec{
		Connection:     "github",
		Operation:      "get-pr",
		ObjectRef:      "19",
		TargetRevision: "sha-rev-202",
		Input:          map[string]any{"repo": "klarkxy/dorothy", "number": "19"},
		Condition:      model.CapabilityWaitCondition{Field: "state", Equals: "merged"},
	}); wErr != nil {
		t.Fatalf("RegisterWait: %v", wErr)
	}
	mockSrv.setPRState("sha-rev-202", "merged")
	_, evErr := host.HandleExternalEvent(ctx, model.CapabilityExternalEvent{
		EventID:    "ev-pr-202",
		Kind:       "mcp_notification",
		Connection: "github",
		ObjectRef:  "19",
		Revision:   "sha-rev-202",
		ReceivedAt: time.Now().UTC(),
	})
	if evErr != nil {
		t.Fatalf("HandleExternalEvent: %v", evErr)
	}
	guest.mu.Lock()
	finalResults := append([]MCPExtAppCallToolResult(nil), guest.toolResults...)
	guest.mu.Unlock()
	if len(finalResults) < 2 || fmt.Sprint(finalResults[len(finalResults)-1].StructuredContent["revision"]) != "sha-rev-202" {
		t.Fatalf("expected live tool-result notification with revision sha-rev-202, got %+v", finalResults)
	}
}

// TestMCPAppExt_DisplayModeMappingAndOutOfBoundsRejection verifies:
//   - Display modes map accurately to apps.md §3 right-side single active panel (wide)
//     and narrow-screen overlay (narrow).
//   - Out-of-bounds modes (fullscreen, pip, popup, window, standalone, modal, detached)
//     are explicitly rejected and fall back cleanly to "inline" with audit records.
//   - Live wide <-> narrow window transitions push host-context-changed without reload.
//   - UI renders single active panel / narrow overlay with NO persistent left nav rail.
func TestMCPAppExt_DisplayModeMappingAndOutOfBoundsRejection(t *testing.T) {
	ctx := context.Background()
	eng, invoker, coreGrants := startTestCoreEngineForP217(t)
	caps := eng.Capabilities()
	mockSrv := newMockMCPAppsServer()
	registerMockGitHubMCP(t, caps, mockSrv)

	fakeWV := NewFakeWebViewBackend()
	st := NewState(&spyCoreBridge{
		snap: model.StateSnapshot{Config: model.AppConfig{Theme: "light", FontSize: 14}},
	})
	st.SetWebViewBackend(fakeWV)
	host := NewMCPAppHost(st.Sidebar(), caps, invoker)
	host.SetCoreGrantManager(coreGrants)
	st.SetMCPAppHost(host)

	// Start in wide split-pane layout (right-side single active panel).
	st.Sidebar().SetWideLayoutMode(true)
	_, snap, err := host.MountMCPApp(ctx, MCPAppMountOptions{
		AppID:        "ext-layout-test",
		Title:        "Layout Test App",
		Connection:   "github",
		Operation:    "get-pr",
		AllowedTools: []string{"github/get-pr"},
	}, ViewSnapshotProjection{Theme: "light", FontSize: 14}, false)
	if err != nil {
		t.Fatalf("MountMCPApp: %v", err)
	}

	insts := fakeWV.Instances()
	handle, _ := host.SessionHandleForApp(snap.AppID)
	guest := attachSimulatedExtAppsGuest(t, host, handle, insts[len(insts)-1])

	// Guest declares ONLY out-of-bounds modes ["fullscreen", "pip"] -> host enforces "inline" fallback.
	initResp, rpcErr, err := guest.initialize(ctx, MCPExtAppsProtocolVersion, "fullscreen-only-app", []string{"fullscreen", "pip"})
	if err != nil || rpcErr != nil {
		t.Fatalf("ui/initialize failed: err=%v rpcErr=%+v", err, rpcErr)
	}
	if initResp.HostContext.DisplayMode != MCPExtDisplayModeInline ||
		len(initResp.HostContext.AvailableDisplayModes) != 1 ||
		initResp.HostContext.AvailableDisplayModes[0] != MCPExtDisplayModeInline ||
		initResp.HostContext.LayoutMode != DorothyLayoutSidePanel {
		t.Fatalf("host must enforce inline/side_panel even when guest declares fullscreen/pip: %+v", initResp.HostContext)
	}
	sessState, ok := host.ExtAppSession(snap.ViewID)
	if !ok || !sessState.FallbackDisplayMode {
		t.Fatalf("expected FallbackDisplayMode=true in session state, got %+v", sessState)
	}

	// Requesting "inline" succeeds and maps to side_panel.
	inlineRes, rpcErr, err := guest.requestDisplayMode(ctx, "inline")
	if err != nil || rpcErr != nil {
		t.Fatalf("inline displayMode request failed: err=%v rpcErr=%+v", err, rpcErr)
	}
	if !inlineRes.Accepted || inlineRes.Rejected || inlineRes.Mode != MCPExtDisplayModeInline || inlineRes.LayoutMode != DorothyLayoutSidePanel || !inlineRes.SingleActivePanel {
		t.Fatalf("unexpected inline displayMode result: %+v", inlineRes)
	}

	// Render in narrow 460x780 single-column shell -> switches to narrow_overlay and notifies guest!
	ttNarrow := ui.NewTester(st.Render, defaultWidth, defaultHeight)
	ttNarrow.Frame()
	if st.Sidebar().WideLayoutMode() {
		t.Fatalf("expected narrow layout mode after 460x780 render")
	}

	guest.mu.Lock()
	var sawNarrowUpdate bool
	for _, u := range guest.contextUpdates {
		if u.LayoutMode == DorothyLayoutNarrowOverlay && u.DisplayMode == MCPExtDisplayModeInline {
			sawNarrowUpdate = true
		}
	}
	guest.mu.Unlock()
	if !sawNarrowUpdate {
		t.Fatalf("expected host-context-changed with narrow_overlay on narrow render")
	}

	// Explicitly reject every out-of-bounds displayMode and fall back cleanly to "inline" + narrow_overlay!
	for _, badMode := range []string{"fullscreen", "pip", "popup", "window", "standalone", "modal", "detached", "left-rail"} {
		res, rErr, callErr := guest.requestDisplayMode(ctx, badMode)
		if callErr != nil || rErr != nil {
			t.Fatalf("out-of-bounds mode %q should return structured fallback result, got err=%v rpcErr=%+v", badMode, callErr, rErr)
		}
		if res.Accepted || !res.Rejected || res.Mode != MCPExtDisplayModeInline || res.FallbackMode != MCPExtDisplayModeInline || res.RequestedMode != badMode || res.LayoutMode != DorothyLayoutNarrowOverlay || !res.SingleActivePanel {
			t.Fatalf("out-of-bounds mode %q did not reject+fallback cleanly: %+v", badMode, res)
		}
	}

	// Empty display mode must fail with JSON-RPC -32602 Invalid Params.
	_, emptyErr, err := guest.requestDisplayMode(ctx, "   ")
	if err != nil || emptyErr == nil || emptyErr.Code != mcpExtErrInvalidParams {
		t.Fatalf("expected -32602 for empty display mode, got err=%v rpcErr=%+v", err, emptyErr)
	}

	// Switch back to wide 920x780 split shell -> pushes side_panel notification, single active panel, no left nav rail.
	ttWide := ui.NewTester(st.Render, defaultWidth+sidePaneDefaultWidth, defaultHeight)
	ttWide.Frame()
	if !st.Sidebar().WideLayoutMode() {
		t.Fatalf("expected wide layout mode after 920x780 render")
	}
	guest.mu.Lock()
	lastLayout := guest.lastLayoutMode
	guest.mu.Unlock()
	if lastLayout != DorothyLayoutSidePanel {
		t.Fatalf("expected guest lastLayoutMode=side_panel after returning to wide layout, got %q", lastLayout)
	}

	// Verify audit trail recorded out-of-bounds rejections.
	audit := host.ExtAppAuditLog()
	rejectedCount := 0
	for _, entry := range audit {
		if entry.Method == MCPExtMethodUIRequestDisplayMode && entry.Code == "display_mode_rejected_fallback" && !entry.Allowed {
			rejectedCount++
		}
	}
	if rejectedCount != 8 {
		t.Fatalf("expected 8 audited displayMode rejections, got %d", rejectedCount)
	}
}

// TestMCPAppExt_ManagedToolsCallAuthChainAndHistoryNonReplay verifies:
//   - Standard `tools/call` routes strictly through HandleMCPAppToolCall -> CoreViewGrant
//     -> core.Engine.ExecuteAction (P2-03) -> P2-13 capability validation.
//   - Unauthorized tools, read-only writes, ungranted objects, cross-connection tools,
//     and revoked CoreViewGrants are rejected fail-closed with zero server calls.
//   - History cards complete handshake & deliver stored result with zero write replay.
func TestMCPAppExt_ManagedToolsCallAuthChainAndHistoryNonReplay(t *testing.T) {
	ctx := context.Background()
	eng, invoker, coreGrants := startTestCoreEngineForP217(t)
	caps := eng.Capabilities()
	mockSrv := newMockMCPAppsServer()
	registerMockGitHubMCP(t, caps, mockSrv)

	fakeWV := NewFakeWebViewBackend()
	sidebar := NewSidebarManager(fakeWV)
	host := NewMCPAppHost(sidebar, caps, invoker)
	host.SetCoreGrantManager(coreGrants)
	proj := ViewSnapshotProjection{Theme: "dark", FontSize: 15}

	// Mount a read-only MCP App granted ONLY github/get-pr on object "19".
	_, roSnap, err := host.MountMCPApp(ctx, MCPAppMountOptions{
		AppID:          "ext-ro-app",
		Connection:     "github",
		Operation:      "get-pr",
		ObjectRef:      "19",
		AllowedTools:   []string{"github/get-pr"},
		AllowWrite:     false,
		ReadOnly:       true,
		GrantedObjects: []string{"19"},
	}, proj, true)
	if err != nil {
		t.Fatalf("MountMCPApp ro: %v", err)
	}
	roHandle, _ := host.SessionHandleForApp(roSnap.AppID)
	roInsts := fakeWV.Instances()
	roGuest := attachSimulatedExtAppsGuest(t, host, roHandle, roInsts[len(roInsts)-1])
	if _, rErr, err := roGuest.initialize(ctx, MCPExtAppsProtocolVersion, "ro-pr-app", []string{"inline"}); err != nil || rErr != nil {
		t.Fatalf("ro ui/initialize failed: err=%v rpcErr=%+v", err, rErr)
	}

	// Authorized read tool using unmodified MCP tool name "get_pr" succeeds through Core auth!
	readRes, rErr, err := roGuest.callServerTool(ctx, "get_pr", map[string]any{"repo": "klarkxy/dorothy", "number": "19"}, nil)
	if err != nil || rErr != nil {
		t.Fatalf("authorized tools/call get_pr failed: err=%v rpcErr=%+v", err, rErr)
	}
	if readRes.IsError || len(readRes.Content) == 0 || fmt.Sprint(readRes.StructuredContent["title"]) != "Add standard MCP Apps support" {
		t.Fatalf("unexpected tools/call result: %+v", readRes)
	}
	if mockSrv.getPRCalls.Load() != 1 {
		t.Fatalf("expected 1 get_pr call, got %d", mockSrv.getPRCalls.Load())
	}

	// Ungranted object ("999" != granted "19") is rejected fail-closed!
	_, objErr, err := roGuest.callServerTool(ctx, "get_pr", map[string]any{"repo": "klarkxy/dorothy", "number": "999"}, nil)
	if err != nil || objErr == nil || objErr.Code != mcpExtErrForbidden {
		t.Fatalf("expected ungranted object rejected with -32001, got err=%v rpcErr=%+v", err, objErr)
	}
	// Spoofing _meta.objectRef="19" while passing ungranted arguments.number="999" MUST be rejected!
	_, spoofErr, err := roGuest.callServerTool(ctx, "get_pr", map[string]any{"repo": "klarkxy/dorothy", "number": "999"}, map[string]any{"objectRef": "19"})
	if err != nil || spoofErr == nil || spoofErr.Code != mcpExtErrForbidden {
		t.Fatalf("expected conflicting _meta.objectRef spoofing rejected with -32001, got err=%v rpcErr=%+v", err, spoofErr)
	}
	// Unauthorized tool ("approve_pr" not in AllowedTools) is rejected!
	_, unauthErr, err := roGuest.callServerTool(ctx, "approve_pr", map[string]any{"repo": "klarkxy/dorothy", "number": "19"}, nil)
	if err != nil || unauthErr == nil || unauthErr.Code != mcpExtErrForbidden {
		t.Fatalf("expected unauthorized tool rejected with -32001, got err=%v rpcErr=%+v", err, unauthErr)
	}
	// Cross-connection tool is rejected!
	_, crossErr, err := roGuest.callServerTool(ctx, "other-conn/delete-all", map[string]any{}, nil)
	if err != nil || crossErr == nil || crossErr.Code != mcpExtErrForbidden {
		t.Fatalf("expected cross-connection tool rejected with -32001, got err=%v rpcErr=%+v", err, crossErr)
	}
	if mockSrv.getPRCalls.Load() != 1 || mockSrv.approvePRCalls.Load() != 0 {
		t.Fatalf("rejected tools/call must NEVER hit MCP server: getPR=%d approvePR=%d", mockSrv.getPRCalls.Load(), mockSrv.approvePRCalls.Load())
	}

	// Verify CoreViewGrant is genuinely enforced by Core's AuthRegistry (cannot bypass P2-03!).
	host.mu.Lock()
	grant := host.coreViewGrants[roSnap.ViewID]
	host.mu.Unlock()
	if grant.Token == "" || grant.Identity.GrantID == "" {
		t.Fatalf("expected real CoreViewGrant minted for mounted MCP App view")
	}
	eng.Auth().RevokeScopedToken(grant.Token)
	_, revokedCoreErr, err := roGuest.callServerTool(ctx, "get_pr", map[string]any{"repo": "klarkxy/dorothy", "number": "19"}, nil)
	if err != nil || revokedCoreErr == nil || revokedCoreErr.Code != mcpExtErrForbidden {
		t.Fatalf("revoked CoreViewGrant must block tools/call at Core P2-03 auth, got err=%v rpcErr=%+v", err, revokedCoreErr)
	}
	if mockSrv.getPRCalls.Load() != 1 {
		t.Fatalf("revoked CoreViewGrant must prevent MCP server execution, got calls=%d", mockSrv.getPRCalls.Load())
	}

	// Mount writable view -> approve_pr succeeds when explicitly granted + AllowWrite=true.
	_, rwSnap, err := host.MountMCPApp(ctx, MCPAppMountOptions{
		AppID:          "ext-rw-app",
		Connection:     "github",
		Operation:      "get-pr",
		ObjectRef:      "19",
		AllowedTools:   []string{"github/get-pr", "github/approve-pr"},
		AllowWrite:     true,
		GrantedObjects: []string{"19"},
	}, proj, true)
	if err != nil {
		t.Fatalf("MountMCPApp rw: %v", err)
	}
	rwHandle, _ := host.SessionHandleForApp(rwSnap.AppID)
	rwInsts := fakeWV.Instances()
	rwGuest := attachSimulatedExtAppsGuest(t, host, rwHandle, rwInsts[len(rwInsts)-1])
	if _, rErr, err := rwGuest.initialize(ctx, MCPExtAppsProtocolVersion, "rw-pr-app", []string{"inline"}); err != nil || rErr != nil {
		t.Fatalf("rw ui/initialize failed: err=%v rpcErr=%+v", err, rErr)
	}
	writeRes, rErr, err := rwGuest.callServerTool(ctx, "approve_pr", map[string]any{"repo": "klarkxy/dorothy", "number": "19", "body": "LGTM"}, nil)
	if err != nil || rErr != nil {
		t.Fatalf("authorized write tools/call approve_pr failed: err=%v rpcErr=%+v", err, rErr)
	}
	if writeRes.IsError || fmt.Sprint(writeRes.StructuredContent["state"]) != "approved" || mockSrv.approvePRCalls.Load() != 1 {
		t.Fatalf("unexpected approve_pr result: %+v calls=%d", writeRes, mockSrv.approvePRCalls.Load())
	}

	// History card: handshake completes & delivers stored result with ZERO write replay,
	// omits serverTools capability, and denies mutating tools/call.
	histCapRes := model.CapabilityInvokeResult{
		Connection:     "github",
		Operation:      "approve-pr",
		State:          model.CapabilityStateOK,
		Confirmation:   model.ConfirmationConfirmed,
		ObjectRef:      "19",
		TargetRevision: "sha-rev-101",
		Summary:        "PR #19 approved",
		Structured:     map[string]any{"number": "19", "state": "approved"},
		CheckedAt:      time.Now().UTC(),
	}
	_, histSnap, err := host.OpenHistoryResultCard(ctx, HistoryResultCard{
		CardID:        "hist-ext-19",
		Title:         "历史审批 PR #19",
		Result:        histCapRes,
		UIResourceURI: "ui://github-panel/pr-view",
	}, proj, false)
	if err != nil {
		t.Fatalf("OpenHistoryResultCard: %v", err)
	}
	histHandle, _ := host.SessionHandleForApp(histSnap.AppID)
	histInsts := fakeWV.Instances()
	histGuest := attachSimulatedExtAppsGuest(t, host, histHandle, histInsts[len(histInsts)-1])
	histInit, rErr, err := histGuest.initialize(ctx, MCPExtAppsProtocolVersion, "hist-pr-app", []string{"inline"})
	if err != nil || rErr != nil {
		t.Fatalf("history ui/initialize failed: err=%v rpcErr=%+v", err, rErr)
	}
	if histInit.HostCapabilities.ServerTools != nil {
		t.Fatalf("history card must NOT advertise serverTools capability: %+v", histInit.HostCapabilities)
	}
	if err := histGuest.sendNotification(ctx, MCPExtMethodUIInitialized, map[string]any{}); err != nil {
		t.Fatalf("history ui/notifications/initialized failed: %v", err)
	}
	histGuest.mu.Lock()
	histResults := len(histGuest.toolResults)
	histGuest.mu.Unlock()
	if histResults != 1 || mockSrv.approvePRCalls.Load() != 1 {
		t.Fatalf("history card must deliver stored tool-result without replaying write: results=%d calls=%d", histResults, mockSrv.approvePRCalls.Load())
	}
	_, histWriteErr, err := histGuest.callServerTool(ctx, "approve_pr", map[string]any{"repo": "klarkxy/dorothy", "number": "19"}, nil)
	if err != nil || histWriteErr == nil || histWriteErr.Code != mcpExtErrForbidden || mockSrv.approvePRCalls.Load() != 1 {
		t.Fatalf("history card must deny mutating tools/call: err=%v rpcErr=%+v calls=%d", err, histWriteErr, mockSrv.approvePRCalls.Load())
	}
}

// TestMCPAppExt_SecurityBoundariesV206V207AndReplayRejection verifies all V2-06 / V2-07
// security invariants on the standard MCP Apps (ext-apps) protocol surface:
// - Pre-handshake calls rejected.
// - Unsupported protocol versions & oversized payloads rejected.
// - Privileged / unsupported host methods unconditionally rejected with zero model wake.
// - Undeclared-origin navigation blocked; forced cross-origin navigation revokes channel & Core grant.
// - Replay of old channel_token / nav_epoch after refresh, origin change, crash, or close rejected.
// - In-flight tools/call during origin change discards late response.
// - Fallback/degraded views cannot execute ext-apps protocol; broadcasts skip closed/revoked views.
func TestMCPAppExt_SecurityBoundariesV206V207AndReplayRejection(t *testing.T) {
	ctx := context.Background()
	eng, invoker, coreGrants := startTestCoreEngineForP217(t)
	caps := eng.Capabilities()
	mockSrv := newMockMCPAppsServer()
	registerMockGitHubMCP(t, caps, mockSrv)

	fakeWV := NewFakeWebViewBackend()
	st := NewState(&spyCoreBridge{
		snap: model.StateSnapshot{Config: model.AppConfig{Theme: "dark", FontSize: 15}},
	})
	st.SetWebViewBackend(fakeWV)
	host := NewMCPAppHost(st.Sidebar(), caps, invoker)
	host.SetCoreGrantManager(coreGrants)
	st.SetMCPAppHost(host)
	proj := ViewSnapshotProjection{Theme: "dark", FontSize: 15}

	_, snap, err := host.MountMCPApp(ctx, MCPAppMountOptions{
		AppID:          "ext-sec-app",
		Connection:     "github",
		Operation:      "get-pr",
		ObjectRef:      "19",
		AllowedTools:   []string{"github/get-pr", "github/approve-pr"},
		AllowWrite:     true,
		GrantedObjects: []string{"19"},
	}, proj, true)
	if err != nil {
		t.Fatalf("MountMCPApp: %v", err)
	}
	insts := fakeWV.Instances()
	inst := insts[len(insts)-1]
	handleEpoch1, ok := host.SessionHandleForApp(snap.AppID)
	if !ok {
		t.Fatalf("missing session handle")
	}
	guest := attachSimulatedExtAppsGuest(t, host, handleEpoch1, inst)

	// 1. Pre-handshake calls rejected.
	_, preToolErr, err := guest.callServerTool(ctx, "get_pr", map[string]any{"repo": "klarkxy/dorothy", "number": "19"}, nil)
	if err != nil || preToolErr == nil || preToolErr.Code != mcpExtErrForbidden {
		t.Fatalf("expected pre-handshake tools/call rejected, got err=%v rpcErr=%+v", err, preToolErr)
	}
	_, preModeErr, err := guest.requestDisplayMode(ctx, "inline")
	if err != nil || preModeErr == nil || preModeErr.Code != mcpExtErrForbidden {
		t.Fatalf("expected pre-handshake displayMode rejected, got err=%v rpcErr=%+v", err, preModeErr)
	}

	// 2. Unsupported & empty protocol versions rejected with -32602.
	for _, badVer := range []string{"", "9.9.9", "2020-01-01"} {
		_, verErr, err := guest.initialize(ctx, badVer, "bad-ver-app", []string{"inline"})
		if err != nil || verErr == nil || verErr.Code != mcpExtErrInvalidParams {
			t.Fatalf("expected -32602 for protocolVersion %q, got err=%v rpcErr=%+v", badVer, err, verErr)
		}
	}

	// 3. Complete valid handshake.
	if _, rErr, err := guest.initialize(ctx, MCPExtAppsProtocolVersion, "sec-test-app", []string{"inline"}); err != nil || rErr != nil {
		t.Fatalf("valid ui/initialize failed: err=%v rpcErr=%+v", err, rErr)
	}

	// 4. Forbidden & unsupported host methods unconditionally rejected with -32601.
	for _, forbiddenMethod := range []string{
		"ui/open-link",
		"ui/download-file",
		"ui/message",
		"ui/update-model-context",
		"sampling/createMessage",
		"config.set",
		"ipc.token",
		"queue.write",
		"memory.read",
		"memory.write",
		"shell.exec",
		"fs.read",
		"fs.write",
		"agent.wake",
	} {
		resp, err := guest.sendRequest(ctx, forbiddenMethod, map[string]any{"x": 1})
		if err != nil || resp.Error == nil || resp.Error.Code != mcpExtErrMethodNotFound {
			t.Fatalf("expected forbidden method %q rejected with -32601, got err=%v resp=%+v", forbiddenMethod, err, resp)
		}
	}
	if st.Sidebar().Metrics().WakeCount != 0 {
		t.Fatalf("forbidden methods must never wake Agent")
	}

	// 5. Oversized payload (> 64 KiB) rejected with -32002 before parsing.
	oversized := []byte(`{"jsonrpc":"2.0","id":99,"method":"tools/call","params":{"name":"get_pr","arguments":{"blob":"` + strings.Repeat("A", maxMCPAppPayloadBytes+128) + `"}}}`)
	overRespBytes, err := host.HandleExtAppMessage(ctx, handleEpoch1, oversized)
	if err != nil {
		t.Fatalf("HandleExtAppMessage oversized returned unexpected err: %v", err)
	}
	var overResp MCPExtAppJSONRPCMessage
	_ = json.Unmarshal(overRespBytes, &overResp)
	if overResp.Error == nil || overResp.Error.Code != mcpExtErrPayloadTooLarge {
		t.Fatalf("expected -32002 for oversized payload, got %+v", overResp)
	}

	// 6. Undeclared-origin navigation blocked by SidebarManager.
	for _, badURL := range []string{
		"https://evil.attacker.invalid/steal",
		"http://127.0.0.1:9999/ipc",
		"dorothy-app://sample-settings",
	} {
		if navErr := st.Sidebar().NavigateView(snap.ViewID, badURL); !errors.Is(navErr, ErrViewOriginMismatch) {
			t.Fatalf("expected undeclared-origin navigation to %q blocked with ErrViewOriginMismatch, got %v", badURL, navErr)
		}
	}

	// 7. Refresh rotates NavEpoch + ChannelToken: replaying old handleEpoch1 fails closed!
	if _, _, err := host.RefreshMCPAppView(ctx, snap.AppID, proj, true); err != nil {
		t.Fatalf("RefreshMCPAppView: %v", err)
	}
	_, staleAfterRefreshErr, err := guest.callServerTool(ctx, "get_pr", map[string]any{"repo": "klarkxy/dorothy", "number": "19"}, nil)
	if err != nil || staleAfterRefreshErr == nil || staleAfterRefreshErr.Code != mcpExtErrChannelRevoked {
		t.Fatalf("replaying old channel_token after refresh must fail with -32000, got err=%v rpcErr=%+v", err, staleAfterRefreshErr)
	}
	// Replaying old channel_token on ui/initialize also fails closed!
	_, staleInitErr, err := guest.initialize(ctx, MCPExtAppsProtocolVersion, "replay-app", []string{"inline"})
	if err != nil || staleInitErr == nil || staleInitErr.Code != mcpExtErrChannelRevoked {
		t.Fatalf("replaying old channel_token on ui/initialize must fail with -32000, got err=%v rpcErr=%+v", err, staleInitErr)
	}

	// Fresh host handle for epoch 2 succeeds!
	handleEpoch2, ok := host.SessionHandleForApp(snap.AppID)
	if !ok || handleEpoch2.NavEpoch <= handleEpoch1.NavEpoch || handleEpoch2.ChannelToken == handleEpoch1.ChannelToken {
		t.Fatalf("expected rotated epoch & token after refresh: e1=%+v e2=%+v", handleEpoch1, handleEpoch2)
	}
	guest.handle = handleEpoch2
	if _, rErr, err := guest.initialize(ctx, MCPExtAppsProtocolVersion, "sec-test-app", []string{"inline"}); err != nil || rErr != nil {
		t.Fatalf("fresh epoch ui/initialize failed: err=%v rpcErr=%+v", err, rErr)
	}

	// 8. In-flight tools/call interrupted by cross-origin navigation discards late response & revokes grant!
	mockSrv.mu.Lock()
	mockSrv.onApproveEntered = make(chan struct{}, 1)
	mockSrv.releaseApproveCall = make(chan struct{})
	mockSrv.mu.Unlock()

	type toolCallOut struct {
		rpcErr *MCPExtAppJSONRPCError
		err    error
	}
	doneCh := make(chan toolCallOut, 1)
	go func() {
		_, rErr, cErr := guest.callServerTool(ctx, "approve_pr", map[string]any{"repo": "klarkxy/dorothy", "number": "19"}, nil)
		doneCh <- toolCallOut{rpcErr: rErr, err: cErr}
	}()
	select {
	case <-mockSrv.onApproveEntered:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for in-flight approve_pr")
	}

	inst.SimulateNavigation("https://hijacked.attacker.invalid/evil")
	close(mockSrv.releaseApproveCall)

	late := <-doneCh
	if late.err != nil || late.rpcErr == nil || late.rpcErr.Code != mcpExtErrChannelRevoked {
		t.Fatalf("expected in-flight tools/call discarded with -32000 after origin change, got %+v", late)
	}
	// Session must be invalidated and subsequent calls rejected.
	if _, hasSess := host.ExtAppSession(snap.ViewID); hasSess {
		t.Fatalf("ext-apps session must be cleared on origin_changed")
	}
	_, afterNavErr, err := guest.callServerTool(ctx, "get_pr", map[string]any{"repo": "klarkxy/dorothy", "number": "19"}, nil)
	if err != nil || afterNavErr == nil || afterNavErr.Code != mcpExtErrChannelRevoked {
		t.Fatalf("post-origin-change call must fail with -32000, got err=%v rpcErr=%+v", err, afterNavErr)
	}

	// 9. Mount second view, close it, and verify close revokes channel_token & skips theme broadcasts.
	_, closeSnap, err := host.MountMCPApp(ctx, MCPAppMountOptions{
		AppID:          "ext-close-app",
		Connection:     "github",
		Operation:      "get-pr",
		ObjectRef:      "19",
		AllowedTools:   []string{"github/get-pr"},
		GrantedObjects: []string{"19"},
	}, proj, true)
	if err != nil {
		t.Fatalf("MountMCPApp close test: %v", err)
	}
	closeInsts := fakeWV.Instances()
	closeInst := closeInsts[len(closeInsts)-1]
	closeHandle, _ := host.SessionHandleForApp(closeSnap.AppID)
	closeGuest := attachSimulatedExtAppsGuest(t, host, closeHandle, closeInst)
	if _, rErr, err := closeGuest.initialize(ctx, MCPExtAppsProtocolVersion, "close-test", []string{"inline"}); err != nil || rErr != nil {
		t.Fatalf("close-test ui/initialize failed: err=%v rpcErr=%+v", err, rErr)
	}

	evalsBeforeClose := len(closeInst.EvalHistory())
	st.Sidebar().CloseApp(closeSnap.AppID)

	// Replaying old channel_token after CloseApp fails closed with -32000!
	_, closedCallErr, err := closeGuest.callServerTool(ctx, "get_pr", map[string]any{"repo": "klarkxy/dorothy", "number": "19"}, nil)
	if err != nil || closedCallErr == nil || closedCallErr.Code != mcpExtErrChannelRevoked {
		t.Fatalf("replaying channel_token after CloseApp must fail with -32000, got err=%v rpcErr=%+v", err, closedCallErr)
	}
	// Broadcasting theme change after CloseApp must not attempt Eval on closed view.
	st.ApplyEvent(model.Event{
		Kind:   model.EventConfigChanged,
		Seq:    99,
		Config: &model.AppConfig{Theme: "light", FontSize: 17},
	})
	if len(closeInst.EvalHistory()) != evalsBeforeClose {
		t.Fatalf("theme broadcast must skip closed view (evals %d -> %d)", evalsBeforeClose, len(closeInst.EvalHistory()))
	}

	// 10. Degraded / fallback view rejects ext-apps handshake fail-closed.
	mockSrv.setResource("", "text/html", errors.New("upstream 503"))
	_, fbSnap, err := host.MountMCPApp(ctx, MCPAppMountOptions{
		AppID:        "ext-fallback-app",
		Connection:   "github",
		Operation:    "get-pr",
		AllowedTools: []string{"github/get-pr"},
	}, proj, true)
	if err != nil {
		t.Fatalf("MountMCPApp fallback: %v", err)
	}
	fbHandle, _ := host.SessionHandleForApp(fbSnap.AppID)
	fbGuest := attachSimulatedExtAppsGuest(t, host, fbHandle, nil)
	_, fbErr, err := fbGuest.initialize(ctx, MCPExtAppsProtocolVersion, "fallback-guest", []string{"inline"})
	if err != nil || fbErr == nil || fbErr.Code != mcpExtErrChannelRevoked {
		t.Fatalf("fallback/readonly_fallback view must reject ext-apps handshake, got err=%v rpcErr=%+v", err, fbErr)
	}

	// 11. FontFamily containing </script> cannot break out of injected shim script.
	evilApp := BuildMCPAppHostAppearance("dark", true, 16, `Evil</script><script>alert(1)</script>`)
	safeHTML := SanitizeMCPAppHTMLWithContext(`<html><head></head><body>ok</body></html>`, model.MCPAppResource{URI: "ui://github-panel/pr-view"}, nil, evilApp)
	if strings.Contains(safeHTML, `alert(1)</script>`) && !strings.Contains(safeHTML, `<\/script>`) {
		t.Fatalf("FontFamily </script> breakout was not escaped: %s", safeHTML)
	}
	if strings.Count(safeHTML, "</script>") != 1 {
		t.Fatalf("expected exactly one </script> closing tag for shim, got %d in %s", strings.Count(safeHTML, "</script>"), safeHTML)
	}
}

// TestMCPAppExt_PumpOutboxAndStringJSONRPCID verifies the bidirectional WebView
// PostMessageTransport outbox pump (`PumpExtAppView`) + string JSON-RPC IDs.
func TestMCPAppExt_PumpOutboxAndStringJSONRPCID(t *testing.T) {
	ctx := context.Background()
	eng, invoker, coreGrants := startTestCoreEngineForP217(t)
	caps := eng.Capabilities()
	mockSrv := newMockMCPAppsServer()
	registerMockGitHubMCP(t, caps, mockSrv)

	fakeWV := NewFakeWebViewBackend()
	sidebar := NewSidebarManager(fakeWV)
	host := NewMCPAppHost(sidebar, caps, invoker)
	host.SetCoreGrantManager(coreGrants)
	proj := ViewSnapshotProjection{Theme: "dark", FontSize: 16}

	_, snap, err := host.MountMCPApp(ctx, MCPAppMountOptions{
		AppID:          "ext-pump-app",
		Connection:     "github",
		Operation:      "get-pr",
		ObjectRef:      "19",
		AllowedTools:   []string{"github/get-pr"},
		GrantedObjects: []string{"19"},
	}, proj, true)
	if err != nil {
		t.Fatalf("MountMCPApp: %v", err)
	}

	insts := fakeWV.Instances()
	inst := insts[len(insts)-1]
	queued := []string{
		`{"jsonrpc":"2.0","id":"init-str-1","method":"ui/initialize","params":{"protocolVersion":"2026-01-26","appInfo":{"name":"pump-guest","version":"1.0.0"}}}`,
		`{"jsonrpc":"2.0","method":"ui/notifications/initialized","params":{}}`,
		`{"jsonrpc":"2.0","id":"tool-str-2","method":"tools/call","params":{"name":"get_pr","arguments":{"repo":"klarkxy/dorothy","number":"19"}}}`,
	}
	var delivered []MCPExtAppJSONRPCMessage
	inst.SetEvalHandler(func(script string) (any, error) {
		if strings.Contains(script, "__dorothyMCPOutbox") {
			out := "[" + strings.Join(queued, ",") + "]"
			queued = nil
			return out, nil
		}
		const prefix = "window.__dorothyDeliverMCPMessage&&window.__dorothyDeliverMCPMessage("
		const suffix = ");"
		if strings.HasPrefix(script, prefix) && strings.HasSuffix(script, suffix) {
			raw := strings.TrimSuffix(strings.TrimPrefix(script, prefix), suffix)
			var msg MCPExtAppJSONRPCMessage
			if err := json.Unmarshal([]byte(raw), &msg); err != nil {
				return nil, err
			}
			delivered = append(delivered, msg)
		}
		return "ok", nil
	})

	n, err := host.PumpExtAppView(ctx, snap.ViewID)
	if err != nil || n != 3 {
		t.Fatalf("PumpExtAppView expected 3 messages processed, got n=%d err=%v", n, err)
	}
	if len(delivered) != 2 {
		t.Fatalf("expected 2 JSON-RPC responses delivered back to guest (init + tools/call), got %d: %+v", len(delivered), delivered)
	}
	if string(delivered[0].ID) != `"init-str-1"` || delivered[0].Error != nil {
		t.Fatalf("unexpected init response via pump: %+v", delivered[0])
	}
	if string(delivered[1].ID) != `"tool-str-2"` || delivered[1].Error != nil {
		t.Fatalf("unexpected tools/call response via pump: %+v", delivered[1])
	}
	// Verify standalone MountMCPApp without State wiring still propagated proj Theme/FontSize.
	rawInit, _ := json.Marshal(delivered[0].Result)
	var initRes MCPExtAppInitializeResult
	_ = json.Unmarshal(rawInit, &initRes)
	if initRes.HostContext.Theme != "dark" || initRes.HostContext.FontSize != 16 {
		t.Fatalf("expected standalone mount appearance dark/16, got %+v", initRes.HostContext)
	}
}

// TestMCPAppExt_HostStylesDualThemeAndTrustDomainSync verifies BuildMCPExtAppHostStyles
// exports all DESIGN.md dual-theme, 3-tier trust domain, selection accent, offline
// resilience, switch pill, and top bar CSS variables while preserving every
// backward-compatible ext-apps CSS variable across light <-> dark switches.
func TestMCPAppExt_HostStylesDualThemeAndTrustDomainSync(t *testing.T) {
	lightStyles := BuildMCPExtAppHostStyles(BuildMCPAppHostAppearance("light", false, 14, ""))
	darkStyles := BuildMCPExtAppHostStyles(BuildMCPAppHostAppearance("dark", true, 16, ""))

	assertVars := func(name string, got map[string]string, want map[string]string) {
		t.Helper()
		for k, wv := range want {
			if gv := got[k]; gv != wv {
				t.Errorf("%s[%q] = %q, want %q", name, k, gv, wv)
			}
		}
	}

	assertVars("light", lightStyles.Variables, map[string]string{
		// Backward-compatible core variables
		"--color-background-primary":   "#FAF7F4",
		"--color-background-secondary": "#FFFFFF",
		"--color-background-tertiary":  "#F3ECE7",
		"--color-text-primary":         "#2B2127",
		"--color-text-secondary":       "#5D4E57",
		"--color-text-tertiary":        "#74636E",
		"--color-border-primary":       "#E6DCE0",
		"--color-border-secondary":     "#D4C4CB",
		"--color-control-border":       "#8F7D87",
		"--color-accent-primary":       "#A83862",
		"--color-accent-secondary":     "#F7EAEF",
		"--font-text-md-size":          "14px",
		"--dorothy-theme-preference":   "light",
		"--dorothy-font-size":          "14px",
		// DESIGN.md semantic & 3-tier trust domain variables
		"--color-on-accent":              "#FFFFFF",
		"--color-on-accent-secondary":    "#851B47",
		"--color-success":                "#2F7D4F",
		"--color-success-soft":           "#E9F5EE",
		"--color-warning":                "#9A5B13",
		"--color-warning-soft":           "#FEF6E7",
		"--color-warning-banner":         "#FEF9EE",
		"--color-warning-line":           "#F2D9A6",
		"--color-danger":                 "#B42318",
		"--color-danger-soft":            "#FDECEC",
		"--dorothy-trust-system-fg":      "#2F7D4F",
		"--dorothy-trust-system-bg":      "#E9F5EE",
		"--dorothy-trust-mcp-fg":         "#851B47",
		"--dorothy-trust-mcp-bg":         "#F7EAEF",
		"--dorothy-trust-sandbox-fg":     "#9A5B13",
		"--dorothy-trust-sandbox-bg":     "#FEF6E7",
		"--dorothy-trust-sandbox-banner": "#FEF9EE",
		"--dorothy-trust-sandbox-line":   "#F2D9A6",
		"--dorothy-selection-bar":        "#A83862",
		"--dorothy-selection-bar-width":  "3px",
		"--dorothy-selection-bg":         "#F7EAEF",
		"--dorothy-selection-fg":         "#851B47",
		"--dorothy-offline-fg":           "#9A5B13",
		"--dorothy-offline-banner":       "#FEF9EE",
		"--dorothy-offline-line":         "#F2D9A6",
		"--dorothy-offline-chip":         "#FEF6E7",
		"--dorothy-switch-track-on":      "#A83862",
		"--dorothy-switch-track-off":     "#8F7D87",
		"--dorothy-switch-knob":          "#FFFFFF",
		"--dorothy-switch-knob-on":       "#FFFFFF",
		"--dorothy-topbar-height":        "48px",
	})

	assertVars("dark", darkStyles.Variables, map[string]string{
		"--color-background-primary":     "#161317",
		"--color-background-secondary":   "#1F1A20",
		"--color-background-tertiary":    "#282129",
		"--color-text-primary":           "#F1E9ED",
		"--color-text-secondary":         "#C2B3BC",
		"--color-text-tertiary":          "#AB99A5",
		"--color-border-primary":         "#312832",
		"--color-border-secondary":       "#443846",
		"--color-control-border":         "#827385",
		"--color-accent-primary":         "#E58AAA",
		"--color-accent-secondary":       "#2D1F28",
		"--color-on-accent":              "#3F001C",
		"--color-on-accent-secondary":    "#FFB1C6",
		"--color-success":                "#5CB883",
		"--color-success-soft":           "#182A20",
		"--color-warning":                "#F0B96B",
		"--color-warning-soft":           "#2D2314",
		"--color-warning-banner":         "#261E12",
		"--color-warning-line":           "#594221",
		"--color-danger":                 "#E5776B",
		"--color-danger-soft":            "#311B1D",
		"--dorothy-trust-system-fg":      "#5CB883",
		"--dorothy-trust-system-bg":      "#182A20",
		"--dorothy-trust-mcp-fg":         "#FFB1C6",
		"--dorothy-trust-mcp-bg":         "#2D1F28",
		"--dorothy-trust-sandbox-fg":     "#F0B96B",
		"--dorothy-trust-sandbox-bg":     "#2D2314",
		"--dorothy-trust-sandbox-banner": "#261E12",
		"--dorothy-trust-sandbox-line":   "#594221",
		"--dorothy-selection-bar":        "#E58AAA",
		"--dorothy-selection-bar-width":  "3px",
		"--dorothy-selection-bg":         "#2D1F28",
		"--dorothy-selection-fg":         "#FFB1C6",
		"--dorothy-offline-fg":           "#F0B96B",
		"--dorothy-offline-banner":       "#261E12",
		"--dorothy-offline-line":         "#594221",
		"--dorothy-offline-chip":         "#2D2314",
		"--dorothy-switch-track-on":      "#E58AAA",
		"--dorothy-switch-track-off":     "#827385",
		"--dorothy-switch-knob":          "#FFFFFF",
		"--dorothy-switch-knob-on":       "#3F001C",
		"--dorothy-topbar-height":        "48px",
		"--font-text-md-size":            "16px",
		"--dorothy-theme-preference":     "dark",
		"--dorothy-font-size":            "16px",
	})
}
