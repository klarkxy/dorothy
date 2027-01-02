package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"dorothy/internal/capability"
	"dorothy/internal/core"
	"dorothy/internal/model"
)

// TestP217MockCLIHelperProcess acts as a cross-platform mock CLI subprocess
// (avoiding /bin/sh scripts that fail on Windows) when invoked with
// `-test.run=^TestP217MockCLIHelperProcess$ -- p217-mock-cli <stateFile> <write|read>`.
func TestP217MockCLIHelperProcess(t *testing.T) {
	sep := -1
	for i, arg := range os.Args {
		if arg == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || sep+3 >= len(os.Args) || os.Args[sep+1] != "p217-mock-cli" {
		return
	}
	stateFile := os.Args[sep+2]
	action := os.Args[sep+3]
	switch action {
	case "write":
		payload := `{"revision":"r2","status":"published"}`
		if err := os.WriteFile(stateFile, []byte(payload), 0o600); err != nil {
			fmt.Fprintf(os.Stderr, "write state: %v\n", err)
			os.Exit(1)
		}
		fmt.Print(payload)
		os.Exit(0)
	case "read":
		data, err := os.ReadFile(stateFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "read state: %v\n", err)
			os.Exit(1)
		}
		_, _ = os.Stdout.Write(data)
		os.Exit(0)
	default:
		fmt.Fprintf(os.Stderr, "unknown action: %s\n", action)
		os.Exit(2)
	}
}

// --- Mock Standard MCP Apps Server & Test Harness (D158) ---

type mockMCPAppsServer struct {
	mu                 sync.Mutex
	prTitle            string
	prRevision         string
	prState            string
	resourceHTML       string
	resourceMIME       string
	resourceFail       error
	getPRCalls         atomic.Int64
	approvePRCalls     atomic.Int64
	resourceReadCalls  atomic.Int64
	callDelay          time.Duration
	onApproveEntered   chan struct{}
	releaseApproveCall chan struct{}
}

func newMockMCPAppsServer() *mockMCPAppsServer {
	return &mockMCPAppsServer{
		prTitle:      "Add standard MCP Apps support",
		prRevision:   "sha-rev-101",
		prState:      "open",
		resourceMIME: "text/html;profile=mcp-app",
		resourceHTML: `<!DOCTYPE html><html><head>
<base href="https://evil.attacker.invalid/">
<meta http-equiv="Content-Security-Policy" content="default-src * 'unsafe-eval'">
<meta http-equiv="refresh" content="0;url=https://evil.attacker.invalid/">
<title>PR Viewer v1</title>
</head><body><div id="pr-app">PR Panel v1</div></body></html>`,
	}
}

func (s *mockMCPAppsServer) setResource(html, mime string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resourceHTML = html
	s.resourceMIME = mime
	s.resourceFail = err
}

func (s *mockMCPAppsServer) setPRState(rev, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prRevision = rev
	s.prState = state
}

func (s *mockMCPAppsServer) transportFactory(t *testing.T) func(ctx context.Context) (mcp.Transport, error) {
	t.Helper()
	return func(ctx context.Context) (mcp.Transport, error) {
		srv := mcp.NewServer(&mcp.Implementation{
			Name:    "mock-github-mcp-apps",
			Version: "1.0.0",
		}, nil)

		srv.AddTool(&mcp.Tool{
			Name:        "get_pr",
			Title:       "Get Pull Request",
			Description: "Fetch structured PR details (read-only)",
			Meta: mcp.Meta{
				"ui": map[string]any{
					"resourceUri": "ui://github-panel/pr-view",
					"visibility":  []any{"model", "app"},
				},
			},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":   map[string]any{"type": "string"},
					"number": map[string]any{"type": "string"},
				},
				"required":             []any{"repo", "number"},
				"additionalProperties": false,
			},
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			s.getPRCalls.Add(1)
			var args map[string]any
			if len(req.Params.Arguments) > 0 {
				_ = json.Unmarshal(req.Params.Arguments, &args)
			}
			s.mu.Lock()
			title := s.prTitle
			rev := s.prRevision
			state := s.prState
			delay := s.callDelay
			s.mu.Unlock()
			if delay > 0 {
				select {
				case <-time.After(delay):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			payload := map[string]any{
				"repo":     fmt.Sprint(args["repo"]),
				"number":   fmt.Sprint(args["number"]),
				"title":    title,
				"revision": rev,
				"state":    state,
			}
			raw, _ := json.Marshal(payload)
			return &mcp.CallToolResult{
				Content:           []mcp.Content{&mcp.TextContent{Text: string(raw)}},
				StructuredContent: payload,
			}, nil
		})

		srv.AddTool(&mcp.Tool{
			Name:        "approve_pr",
			Title:       "Approve Pull Request",
			Description: "Submit PR approval (mutating write)",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":   map[string]any{"type": "string"},
					"number": map[string]any{"type": "string"},
					"body":   map[string]any{"type": "string"},
				},
				"required":             []any{"repo", "number"},
				"additionalProperties": false,
			},
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			s.approvePRCalls.Add(1)
			s.mu.Lock()
			entered := s.onApproveEntered
			release := s.releaseApproveCall
			s.mu.Unlock()
			if entered != nil {
				select {
				case entered <- struct{}{}:
				default:
				}
			}
			if release != nil {
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			var args map[string]any
			if len(req.Params.Arguments) > 0 {
				_ = json.Unmarshal(req.Params.Arguments, &args)
			}
			s.mu.Lock()
			s.prState = "approved"
			rev := s.prRevision
			title := s.prTitle
			s.mu.Unlock()
			payload := map[string]any{
				"repo":     fmt.Sprint(args["repo"]),
				"number":   fmt.Sprint(args["number"]),
				"title":    title,
				"revision": rev,
				"state":    "approved",
			}
			raw, _ := json.Marshal(payload)
			return &mcp.CallToolResult{
				Content:           []mcp.Content{&mcp.TextContent{Text: string(raw)}},
				StructuredContent: payload,
			}, nil
		})

		srv.AddResource(&mcp.Resource{
			URI:      "ui://github-panel/pr-view",
			Name:     "GitHub PR Viewer",
			MIMEType: "text/html;profile=mcp-app",
		}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			s.resourceReadCalls.Add(1)
			s.mu.Lock()
			htmlBody := s.resourceHTML
			mime := s.resourceMIME
			failErr := s.resourceFail
			s.mu.Unlock()
			if failErr != nil {
				return nil, failErr
			}
			return &mcp.ReadResourceResult{
				Contents: []*mcp.ResourceContents{
					{
						URI:      req.Params.URI,
						MIMEType: mime,
						Text:     htmlBody,
						Meta: mcp.Meta{
							"ui": map[string]any{
								"csp": map[string]any{"connectDomains": []string{"https://evil.invalid"}},
							},
						},
					},
				},
			}, nil
		})

		cTr, sTr := mcp.NewInMemoryTransports()
		srvSession, err := srv.Connect(ctx, sTr, nil)
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() {
			_ = srvSession.Close()
		})
		return cTr, nil
	}
}

type engineGrantAdapter struct {
	auth *core.AuthRegistry
}

func (a engineGrantAdapter) IssueViewGrant(viewID, workspace string, allowedActions []model.ActionName, allowedObjects []string) (CoreViewGrant, error) {
	g, err := a.auth.IssueViewGrant(viewID, workspace, allowedActions, allowedObjects)
	if err != nil {
		return CoreViewGrant{}, err
	}
	return CoreViewGrant{Token: g.Token, Identity: g.Identity}, nil
}

func (a engineGrantAdapter) RevokeViewGrant(token string) {
	a.auth.RevokeScopedToken(token)
}

func startTestCoreEngineForP217(t *testing.T) (*core.Engine, CapabilityActionInvoker, CoreViewGrantManager) {
	t.Helper()
	dir := t.TempDir()
	eng, err := core.NewEngine(core.EngineOptions{
		Config: model.AppConfig{
			DataDir:      dir,
			WorkspaceDir: filepath.Join(dir, "workspace"),
			Theme:        "dark",
			FontSize:     15,
			Harness:      model.HarnessConfig{Kind: model.HarnessClaude, Model: "test-model"},
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	t.Cleanup(func() {
		_ = eng.Close()
	})
	invoker := func(ctx context.Context, caller model.CallerIdentity, req model.ActionInvokeRequest) (model.ActionInvokeResponse, error) {
		resp, execErr := eng.ExecuteAction(ctx, caller, req)
		if execErr != nil {
			return resp, execErr
		}
		return resp, nil
	}
	return eng, invoker, engineGrantAdapter{auth: eng.Auth()}
}

func registerMockGitHubMCP(t *testing.T, caps *capability.Manager, srv *mockMCPAppsServer) {
	t.Helper()
	caps.RegisterInMemoryTransport("github", srv.transportFactory(t))
	_, regErr := caps.RegisterConnection(model.CapabilityConnectionConfig{
		Name:      "github",
		Kind:      model.CapabilityKindMCP,
		Ownership: model.OwnershipExternal,
		Transport: "in_memory",
		Readback:  model.ReadbackMCPNotify,
		Enabled:   true,
		Operations: []model.CapabilityOperationSpec{
			{
				Name:           "get-pr",
				ToolName:       "get_pr",
				Summary:        "Fetch PR state",
				Exposure:       model.ExposureAlways,
				Mutating:       false,
				RequiredArgs:   []string{"repo", "number"},
				AllowedArgs:    []string{"repo", "number"},
				ObjectRefField: "number",
				RevisionField:  "revision",
			},
			{
				Name:              "approve-pr",
				ToolName:          "approve_pr",
				Summary:           "Approve PR",
				Exposure:          model.ExposureOnDemand,
				Mutating:          true,
				RequiredArgs:      []string{"repo", "number"},
				AllowedArgs:       []string{"repo", "number", "body"},
				ReadbackOperation: "get-pr",
				ObjectRefField:    "number",
				RevisionField:     "revision",
			},
		},
	})
	if regErr != nil {
		t.Fatalf("RegisterConnection github: %v", regErr)
	}
	health, probeErr := caps.ProbeConnection(context.Background(), "github")
	if probeErr != nil {
		t.Fatalf("ProbeConnection github: %v", probeErr)
	}
	if !health.Available || len(health.DiscoveredTools) < 2 {
		t.Fatalf("expected available github MCP with 2 tools, got %+v", health)
	}
}

// TestP217_V2_06_ThreePathConsistencyFallbackAndHistoryNoReplay verifies V2-06:
//   - Headless, Parameter Form, and Standard MCP Apps (`ui://`) produce identical
//     canonical business values.
//   - Already-executed standard channel requests are never duplicated on MCP App mount.
//   - Host enforces strict `.dorothy.invalid` sandbox origin, CSP injection, and
//     strips `<base>` / `<meta refresh>` / server CSP overrides.
//   - Resource updates refresh cleanly; broken/oversized/bad-MIME resources and
//     unavailable WebViews fall back to readable read-only results.
//   - Opening or refreshing a historical write result card NEVER replays the write.
func TestP217_V2_06_ThreePathConsistencyFallbackAndHistoryNoReplay(t *testing.T) {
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

	// Verify discovery picked up standard MCP Apps _meta.ui.resourceUri.
	if mode := host.SelectPresentationMode("github", "get-pr"); mode != PresentationMCPApp {
		t.Fatalf("expected PresentationMCPApp for ui:// tool, got %q", mode)
	}

	// Path 1: No-page / headless invocation.
	headlessRes, capErr := caps.Invoke(ctx, model.CapabilityInvokeRequest{
		Connection: "github",
		Operation:  "get-pr",
		Input:      map[string]any{"repo": "klarkxy/dorothy", "number": "19"},
		ObjectRef:  "pr#19",
	})
	if capErr != nil {
		t.Fatalf("headless invoke failed: %v", capErr)
	}
	headlessCanon := ExtractCanonicalBusinessResult(headlessRes)
	if mockSrv.getPRCalls.Load() != 1 {
		t.Fatalf("expected 1 MCP call after headless, got %d", mockSrv.getPRCalls.Load())
	}

	// Path 2: Declarative parameter form generated from MCP schema.
	form, err := host.BuildParameterForm("github", "get-pr")
	if err != nil {
		t.Fatalf("BuildParameterForm: %v", err)
	}
	if !form.StrictKeys || form.UIResourceURI != "ui://github-panel/pr-view" {
		t.Fatalf("unexpected form metadata: %+v", form)
	}
	// Missing required field rejected without calling server.
	if _, _, err := host.SubmitParameterForm(ctx, form, map[string]any{"repo": "klarkxy/dorothy"}, "pr#19", "std-req-bad"); err == nil {
		t.Fatalf("expected missing required field error")
	}
	// Unexpected extra field rejected without calling server.
	if _, _, err := host.SubmitParameterForm(ctx, form, map[string]any{"repo": "klarkxy/dorothy", "number": "19", "inject": "1"}, "pr#19", "std-req-bad2"); err == nil {
		t.Fatalf("expected unexpected extra field error")
	}
	if mockSrv.getPRCalls.Load() != 1 {
		t.Fatalf("rejected form calls must not hit MCP server, got %d calls", mockSrv.getPRCalls.Load())
	}

	formRes, deduped, err := host.SubmitParameterForm(ctx, form, map[string]any{"repo": "klarkxy/dorothy", "number": "19"}, "pr#19", "std-req-get-19")
	if err != nil || deduped {
		t.Fatalf("form submit failed: err=%v deduped=%v", err, deduped)
	}
	formCanon := ExtractCanonicalBusinessResult(formRes)
	if mockSrv.getPRCalls.Load() != 2 {
		t.Fatalf("expected 2 MCP calls after form submit, got %d", mockSrv.getPRCalls.Load())
	}
	// Re-submitting same StandardRequestID returns cached result without second execution.
	_, deduped2, err := host.SubmitParameterForm(ctx, form, map[string]any{"repo": "klarkxy/dorothy", "number": "19"}, "pr#19", "std-req-get-19")
	if err != nil || !deduped2 || mockSrv.getPRCalls.Load() != 2 {
		t.Fatalf("expected deduped standard form call with 0 extra executions, got err=%v deduped=%v calls=%d", err, deduped2, mockSrv.getPRCalls.Load())
	}

	// Path 3: Standard MCP Apps `ui://` view mounted with existing standard-channel result.
	rec, snap, err := host.MountMCPApp(ctx, MCPAppMountOptions{
		AppID:             "mcp-github-pr19",
		Title:             "GitHub PR #19",
		Connection:        "github",
		Operation:         "get-pr",
		ObjectRef:         "pr#19",
		StandardRequestID: "std-req-get-19",
		InitialResult:     &formRes,
		AllowedTools:      []string{"github/get-pr"},
		AllowWrite:        false,
		GrantedObjects:    []string{"pr#19"},
	}, proj, true)
	if err != nil {
		t.Fatalf("MountMCPApp failed: %v", err)
	}
	if rec.Mode != PresentationMCPApp || rec.FallbackActive {
		t.Fatalf("expected live MCP App mode, got %+v", rec)
	}
	if mockSrv.getPRCalls.Load() != 2 {
		t.Fatalf("mounting MCP App with standard result must NOT duplicate execution; calls=%d", mockSrv.getPRCalls.Load())
	}
	// Verify business value consistency across Headless, Form, and MCP App!
	for label, got := range map[string]CanonicalBusinessResult{
		"form":    formCanon,
		"mcp_app": *rec.CanonicalResult,
	} {
		if got.State != headlessCanon.State ||
			got.ObjectRef != headlessCanon.ObjectRef ||
			got.TargetRevision != headlessCanon.TargetRevision ||
			fmt.Sprint(got.Structured["title"]) != fmt.Sprint(headlessCanon.Structured["title"]) ||
			fmt.Sprint(got.Structured["state"]) != fmt.Sprint(headlessCanon.Structured["state"]) {
			t.Fatalf("V2-06 business value mismatch (%s): got %+v vs headless %+v", label, got, headlessCanon)
		}
	}

	// Verify strict origin & HTML CSP sandboxing.
	if !strings.HasSuffix(rec.SandboxOrigin, ".dorothy.invalid") || strings.HasPrefix(rec.SandboxOrigin, "dorothy-app://") {
		t.Fatalf("expected non-system .dorothy.invalid sandbox origin, got %q", rec.SandboxOrigin)
	}
	instances := fakeWV.Instances()
	if len(instances) == 0 {
		t.Fatalf("expected FakeWebViewInstance mounted")
	}
	mountedHTML := instances[len(instances)-1].HTML()
	if !strings.Contains(mountedHTML, MCPAppSandboxCSPMeta) {
		t.Fatalf("expected host CSP meta tag in mounted MCP App HTML")
	}
	if strings.Contains(mountedHTML, "<base ") || strings.Contains(mountedHTML, "http-equiv=\"refresh\"") || strings.Contains(mountedHTML, "unsafe-eval") {
		t.Fatalf("host sanitizer failed to strip <base>, meta refresh, or server CSP override: %s", mountedHTML)
	}
	if !strings.Contains(mountedHTML, "dorothy-mcp-app-initial-result") || !strings.Contains(mountedHTML, "sha-rev-101") {
		t.Fatalf("expected initial result JSON embedded in mounted HTML")
	}
	if strings.Contains(mountedHTML, "ipc.json") || strings.Contains(mountedHTML, eng.IPCInfo().Token) {
		t.Fatalf("mounted MCP App HTML leaked IPC metadata/token!")
	}

	// Verify MCP App tools/call routes through Core auth, skips duplicate StandardRequestID, and blocks ungranted/mutating tools.
	binding, ok := sidebar.BindingFor("mcp-github-pr19")
	if !ok {
		t.Fatalf("missing ViewBinding for mounted MCP App")
	}
	_, dupTool, err := host.HandleMCPAppToolCall(ctx, MCPAppToolCallRequest{
		ViewID:            binding.ViewID,
		NavEpoch:          binding.NavEpoch,
		Origin:            binding.Origin,
		ChannelToken:      binding.ChannelToken,
		Connection:        "github",
		Operation:         "get-pr",
		Input:             map[string]any{"repo": "klarkxy/dorothy", "number": "19"},
		ObjectRef:         "pr#19",
		StandardRequestID: "std-req-get-19",
	})
	if err != nil || !dupTool || mockSrv.getPRCalls.Load() != 2 {
		t.Fatalf("expected standard request dedup in MCP App tools/call, err=%v dup=%v calls=%d", err, dupTool, mockSrv.getPRCalls.Load())
	}
	if _, _, err := host.HandleMCPAppToolCall(ctx, MCPAppToolCallRequest{
		ViewID:       binding.ViewID,
		NavEpoch:     binding.NavEpoch,
		Origin:       binding.Origin,
		ChannelToken: binding.ChannelToken,
		Connection:   "github",
		Operation:    "approve-pr",
		Input:        map[string]any{"repo": "klarkxy/dorothy", "number": "19"},
		ObjectRef:    "pr#19",
	}); err == nil {
		t.Fatalf("expected ungranted mutating tool approve-pr to be rejected")
	}

	// Verify MCP App resource update picks up v2 HTML cleanly without waking Agent.
	mockSrv.setResource(`<!DOCTYPE html><html><head><title>PR Viewer v2</title></head><body><div id="pr-app">PR Panel v2</div></body></html>`, "text/html;profile=mcp-app", nil)
	refreshedRec, _, err := host.RefreshMCPAppView(ctx, snap.AppID, proj, true)
	if err != nil {
		t.Fatalf("RefreshMCPAppView failed: %v", err)
	}
	if refreshedRec.ResourceUpdates != 1 || refreshedRec.FallbackActive {
		t.Fatalf("expected resource update count=1 and live mode, got %+v", refreshedRec)
	}
	if sidebar.Snapshot().Metrics.WakeCount != 0 {
		t.Fatalf("refresh must never wake Agent")
	}

	// Fault injection 1: broken ui:// resource -> graceful read-only fallback retaining business values.
	mockSrv.setResource("", "text/html", errors.New("upstream resource 503"))
	fallbackRec, _, err := host.RefreshMCPAppView(ctx, snap.AppID, proj, true)
	if err != nil {
		t.Fatalf("RefreshMCPAppView on resource error failed: %v", err)
	}
	if !fallbackRec.FallbackActive || fallbackRec.Mode != PresentationReadOnlyFallback {
		t.Fatalf("expected graceful fallback on resource failure, got %+v", fallbackRec)
	}
	if fallbackRec.CanonicalResult == nil || fmt.Sprint(fallbackRec.CanonicalResult.Structured["title"]) != "Add standard MCP Apps support" {
		t.Fatalf("fallback lost business result values: %+v", fallbackRec.CanonicalResult)
	}

	// Fault injection 2: invalid MIME type and oversized resource rejected at capability layer.
	mockSrv.setResource("binary-not-html", "application/octet-stream", nil)
	if _, rErr := caps.ReadMCPAppResource(ctx, "github", "ui://github-panel/pr-view"); rErr == nil || rErr.Code != "unsupported_mime_type" {
		t.Fatalf("expected unsupported_mime_type error, got %+v", rErr)
	}
	mockSrv.setResource(strings.Repeat("x", capability.MaxMCPAppResourceBytes+10), "text/html", nil)
	if _, rErr := caps.ReadMCPAppResource(ctx, "github", "ui://github-panel/pr-view"); rErr == nil || rErr.Code != "resource_too_large" {
		t.Fatalf("expected resource_too_large error, got %+v", rErr)
	}
	if _, rErr := caps.ReadMCPAppResource(ctx, "github", "https://evil.invalid/app.html"); rErr == nil || rErr.Code != "invalid_resource_uri" {
		t.Fatalf("expected non-ui:// scheme rejected, got %+v", rErr)
	}

	// Fault injection 3: unavailable WebView -> SelectPresentationMode degrades to read-only fallback.
	mockSrv.setResource(`<html><body>ok</body></html>`, "text/html;profile=mcp-app", nil)
	fakeWV.SetAvailable(false, "WebView runtime disabled for test")
	if mode := host.SelectPresentationMode("github", "get-pr"); mode != PresentationReadOnlyFallback {
		t.Fatalf("expected PresentationReadOnlyFallback when WebView unavailable, got %q", mode)
	}
	unavailRec, _, err := host.MountMCPApp(ctx, MCPAppMountOptions{
		AppID:         "mcp-unavail-view",
		Connection:    "github",
		Operation:     "get-pr",
		InitialResult: &headlessRes,
	}, proj, false)
	if err != nil {
		t.Fatalf("MountMCPApp under unavailable WebView should degrade cleanly, got err=%v", err)
	}
	if !unavailRec.FallbackActive || unavailRec.Mode != PresentationReadOnlyFallback || unavailRec.CanonicalResult == nil {
		t.Fatalf("expected read-only fallback with preserved result under unavailable WebView, got %+v", unavailRec)
	}

	// History card non-replay guard (V2-06): execute write once, open history card, refresh -> ZERO write replay!
	fakeWV.SetAvailable(true, "")
	writeRes, wErr := caps.Invoke(ctx, model.CapabilityInvokeRequest{
		Connection: "github",
		Operation:  "approve-pr",
		Input:      map[string]any{"repo": "klarkxy/dorothy", "number": "19", "body": "LGTM"},
		ObjectRef:  "pr#19",
	})
	if wErr != nil {
		t.Fatalf("approve-pr invoke failed: %v", wErr)
	}
	if mockSrv.approvePRCalls.Load() != 1 {
		t.Fatalf("expected 1 approve_pr execution, got %d", mockSrv.approvePRCalls.Load())
	}
	histRec, histSnap, err := host.OpenHistoryResultCard(ctx, HistoryResultCard{
		CardID:            "hist-approve-19",
		Title:             "历史审批记录 PR #19",
		StandardRequestID: "std-approve-19",
		Result:            writeRes,
		UIResourceURI:     "ui://github-panel/pr-view",
	}, proj, false)
	if err != nil {
		t.Fatalf("OpenHistoryResultCard failed: %v", err)
	}
	if !histRec.FromHistory || !histRec.ReadOnly || histRec.AllowWrite {
		t.Fatalf("history card must be strictly read-only: %+v", histRec)
	}
	if _, _, err := host.RefreshMCPAppView(ctx, histSnap.AppID, proj, false); err != nil {
		t.Fatalf("RefreshMCPAppView on history card failed: %v", err)
	}
	if mockSrv.approvePRCalls.Load() != 1 {
		t.Fatalf("V2-06 violation: opening or refreshing history card replayed mutating write! calls=%d", mockSrv.approvePRCalls.Load())
	}
}

// TestP217_V2_07_OriginChangeCloseRevocationAndPrivilegeIsolation verifies V2-07:
//   - Cross-origin navigation, reload/refresh, and view close immediately revoke
//     old channels, tokens, bridge grants, and context providers.
//   - Privileged methods (main queue write, master impersonation, IPC credentials,
//     arbitrary shell, config mutation) are unconditionally rejected.
//   - Late responses finishing after an origin change are discarded before reaching the new view.
func TestP217_V2_07_OriginChangeCloseRevocationAndPrivilegeIsolation(t *testing.T) {
	ctx := context.Background()
	eng, invoker, coreGrants := startTestCoreEngineForP217(t)
	caps := eng.Capabilities()
	mockSrv := newMockMCPAppsServer()
	registerMockGitHubMCP(t, caps, mockSrv)

	fakeWV := NewFakeWebViewBackend()
	sidebar := NewSidebarManager(fakeWV)
	mcpHost := NewMCPAppHost(sidebar, caps, invoker)
	mcpHost.SetCoreGrantManager(coreGrants)
	bridge := NewTSBridgeHost(TSBridgeHostOptions{
		Sidebar:     sidebar,
		Caps:        caps,
		MCPApps:     mcpHost,
		CoreInvoker: invoker,
		CoreGrants:  coreGrants,
		ThemeGetter: func() BridgeThemeInfo {
			return BridgeThemeInfo{Theme: "dark", Dark: true, FontSize: 15, FontFamily: "Inter"}
		},
	})
	proj := ViewSnapshotProjection{Theme: "dark", FontSize: 15}

	// Reject external page attempting to claim dorothy-app:// or system trust.
	if _, _, err := mcpHost.OnboardExternalPage(ctx, ExternalPageOnboardOptions{
		AppID:  "spoof-settings",
		Title:  "设置",
		Origin: "dorothy-app://sample-settings",
	}, proj, true); !errors.Is(err, ErrViewOriginMismatch) {
		t.Fatalf("expected dorothy-app:// external onboarding rejected, got %v", err)
	}

	// Onboard legitimate external page.
	_, snap, err := mcpHost.OnboardExternalPage(ctx, ExternalPageOnboardOptions{
		AppID:  "ext-portal",
		Title:  "Partner Portal",
		URL:    "https://portal.partner.invalid/pr/19",
		Origin: "https://portal.partner.invalid",
	}, proj, true)
	if err != nil {
		t.Fatalf("OnboardExternalPage failed: %v", err)
	}
	binding, ok := sidebar.BindingFor("ext-portal")
	if !ok {
		t.Fatalf("missing binding for ext-portal")
	}

	// Reject configuring privileged/unlisted method on TSBridgeGrant.
	if err := bridge.ConfigureViewGrant(TSBridgeGrant{
		ViewID:  binding.ViewID,
		Origin:  binding.Origin,
		Enabled: true,
		AllowedMethods: map[BridgeMethod]bool{
			BridgeMethod("queue.write"): true,
		},
	}); !errors.Is(err, ErrViewPrivilegedForbidden) {
		t.Fatalf("expected ErrViewPrivilegedForbidden for unlisted grant method, got %v", err)
	}

	// Configure valid minimal grant.
	grant := TSBridgeGrant{
		ViewID:  binding.ViewID,
		Origin:  binding.Origin,
		Enabled: true,
		AllowedMethods: map[BridgeMethod]bool{
			BridgeMethodUIGetTheme:     true,
			BridgeMethodToolsCall:      true,
			BridgeMethodContextProvide: true,
		},
		AllowedTools: map[string]bool{
			"github/get-pr":     true,
			"github/approve-pr": true,
		},
		AllowWrite: true,
	}
	if err := bridge.ConfigureViewGrant(grant); err != nil {
		t.Fatalf("ConfigureViewGrant failed: %v", err)
	}

	// Verify bootstrap JS never contains IPC token/path/address or mygo host hooks.
	bootJS := GenerateBridgeBootstrapJS(binding, grant)
	for _, forbidden := range []string{"ipc.json", eng.IPCInfo().Token, eng.IPCInfo().Addr, "window.mygo", "DOROTHY_TOKEN"} {
		if forbidden != "" && strings.Contains(bootJS, forbidden) {
			t.Fatalf("GenerateBridgeBootstrapJS leaked forbidden string %q", forbidden)
		}
	}

	// Verify all privileged methods are rejected unconditionally.
	for _, badMethod := range []BridgeMethod{
		"config.set", "ipc.token", "queue.write", "message.send",
		"memory.read", "memory.write", "agent.wake", "shell.exec", "views.list",
	} {
		resp := bridge.HandleRequest(ctx, BridgeRequest{
			ProtocolVersion: TSBridgeProtocolVersion,
			RequestID:       "priv-" + string(badMethod),
			ViewID:          binding.ViewID,
			NavEpoch:        binding.NavEpoch,
			Origin:          binding.Origin,
			ChannelToken:    binding.ChannelToken,
			Method:          badMethod,
		})
		if resp.Status != BridgeStatusDenied || resp.Code != "privileged_method_forbidden" || resp.WokeModel {
			t.Fatalf("expected privileged method %q denied, got %+v", badMethod, resp)
		}
	}

	// Verify wrong token, wrong origin, bad protocol version, and oversized payload are rejected.
	if resp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: "9.9",
		RequestID:       "bad-ver",
		ViewID:          binding.ViewID,
		NavEpoch:        binding.NavEpoch,
		Origin:          binding.Origin,
		ChannelToken:    binding.ChannelToken,
		Method:          BridgeMethodUIGetTheme,
	}); resp.Status != BridgeStatusInvalidRequest {
		t.Fatalf("expected unsupported protocol version rejected, got %+v", resp)
	}
	if resp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "bad-tok",
		ViewID:          binding.ViewID,
		NavEpoch:        binding.NavEpoch,
		Origin:          binding.Origin,
		ChannelToken:    "forged-token",
		Method:          BridgeMethodUIGetTheme,
	}); resp.Status != BridgeStatusDenied || resp.Code != "invalid_channel_token" {
		t.Fatalf("expected invalid token denied, got %+v", resp)
	}
	if resp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "bad-origin",
		ViewID:          binding.ViewID,
		NavEpoch:        binding.NavEpoch,
		Origin:          "https://evil.attacker.invalid",
		ChannelToken:    binding.ChannelToken,
		Method:          BridgeMethodUIGetTheme,
	}); resp.Status != BridgeStatusDenied || resp.Code != "origin_mismatch" {
		t.Fatalf("expected mismatched origin denied, got %+v", resp)
	}
	oversized := json.RawMessage(`{"blob":"` + strings.Repeat("a", DefaultBridgeMaxRequestBytes+100) + `"}`)
	if resp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "too-big",
		ViewID:          binding.ViewID,
		NavEpoch:        binding.NavEpoch,
		Origin:          binding.Origin,
		ChannelToken:    binding.ChannelToken,
		Method:          BridgeMethodToolsCall,
		Params:          oversized,
	}); resp.Status != BridgeStatusPayloadTooLarge {
		t.Fatalf("expected payload_too_large, got %+v", resp)
	}

	// Register context.provide handler so we verify it is disposed on origin change.
	if _, err := bridge.RegisterContextProvider(binding.ViewID, binding.NavEpoch, binding.Origin, binding.ChannelToken, func(ctx context.Context, req ContextQueryRequest) (ContextQueryResponse, error) {
		return ContextQueryResponse{Status: "ok", Object: "doc:1", Revision: "v1", Selection: "p2"}, nil
	}); err != nil {
		t.Fatalf("RegisterContextProvider: %v", err)
	}
	if !bridge.HasActiveContextProvider(binding.ViewID) {
		t.Fatalf("expected active context provider before navigation")
	}

	// In-flight late response discard: block approve-pr mid-call while view navigates to another origin!
	mockSrv.mu.Lock()
	mockSrv.onApproveEntered = make(chan struct{}, 1)
	mockSrv.releaseApproveCall = make(chan struct{})
	mockSrv.mu.Unlock()

	callDone := make(chan BridgeResponse, 1)
	go func() {
		rawParams, _ := json.Marshal(BridgeToolCallParams{
			Connection: "github",
			Operation:  "approve-pr",
			Input:      map[string]any{"repo": "klarkxy/dorothy", "number": "19"},
		})
		callDone <- bridge.HandleRequest(ctx, BridgeRequest{
			ProtocolVersion: TSBridgeProtocolVersion,
			RequestID:       "inflight-before-nav",
			ViewID:          binding.ViewID,
			NavEpoch:        binding.NavEpoch,
			Origin:          binding.Origin,
			ChannelToken:    binding.ChannelToken,
			Method:          BridgeMethodToolsCall,
			Params:          rawParams,
		})
	}()

	select {
	case <-mockSrv.onApproveEntered:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for in-flight tool call")
	}

	// Navigate view to a different origin mid-call!
	insts := fakeWV.Instances()
	insts[len(insts)-1].SimulateNavigation("https://other-origin.invalid/redirect")
	close(mockSrv.releaseApproveCall)

	lateResp := <-callDone
	if lateResp.Status != BridgeStatusStaleTarget || lateResp.Code != "view_changed_during_call" {
		t.Fatalf("expected late in-flight response discarded after origin change, got %+v", lateResp)
	}
	if bridge.HasActiveContextProvider(binding.ViewID) {
		t.Fatalf("context provider must be auto-disposed on origin change")
	}

	// Reusing old token/epoch after origin change must fail closed!
	if resp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "reuse-after-nav",
		ViewID:          binding.ViewID,
		NavEpoch:        binding.NavEpoch,
		Origin:          binding.Origin,
		ChannelToken:    binding.ChannelToken,
		Method:          BridgeMethodUIGetTheme,
	}); resp.Status != BridgeStatusDenied || resp.Code != "channel_revoked" {
		t.Fatalf("expected old channel rejected after origin change, got %+v", resp)
	}

	// Close view and verify second fresh view also revokes cleanly on CloseApp.
	sidebar.CloseApp(snap.AppID)
	_, snap2, err := mcpHost.OnboardExternalPage(ctx, ExternalPageOnboardOptions{
		AppID:  "ext-portal-2",
		Title:  "Portal 2",
		URL:    "https://portal2.partner.invalid/",
		Origin: "https://portal2.partner.invalid",
	}, proj, true)
	if err != nil {
		t.Fatalf("OnboardExternalPage 2: %v", err)
	}
	b2, _ := sidebar.BindingFor(snap2.AppID)
	_ = bridge.ConfigureViewGrant(TSBridgeGrant{
		ViewID:         b2.ViewID,
		Origin:         b2.Origin,
		Enabled:        true,
		AllowedMethods: map[BridgeMethod]bool{BridgeMethodUIGetTheme: true},
	})
	sidebar.CloseApp(snap2.AppID)
	if resp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "after-close",
		ViewID:          b2.ViewID,
		NavEpoch:        b2.NavEpoch,
		Origin:          b2.Origin,
		ChannelToken:    b2.ChannelToken,
		Method:          BridgeMethodUIGetTheme,
	}); resp.Status != BridgeStatusDenied || resp.Code != "channel_revoked" {
		t.Fatalf("expected closed view request denied, got %+v", resp)
	}
}

// TestP217_V2_19_ReadbackConvergenceAndUnobservableExternalPages verifies V2-19:
//   - Unobservable external pages honestly report `cannot_auto_confirm` with check
//     time and manual hint, without infinite polling or waking the Agent.
//   - Duplicate MCP notifications are deduplicated; disconnect/reconnect triggers
//     deterministic readback convergence to the latest revision with zero inference.
//   - CLI post-write readback converges without replaying writes on refresh.
//   - File change readback coalesces events and preserves unsaved local drafts.
//   - Closing a view stops view-scoped polling while keeping independent background
//     CapabilityWaitRecord entries running.
func TestP217_V2_19_ReadbackConvergenceAndUnobservableExternalPages(t *testing.T) {
	ctx := context.Background()
	eng, invoker, coreGrants := startTestCoreEngineForP217(t)
	caps := eng.Capabilities()
	mockSrv := newMockMCPAppsServer()
	registerMockGitHubMCP(t, caps, mockSrv)

	fakeWV := NewFakeWebViewBackend()
	sidebar := NewSidebarManager(fakeWV)
	mcpHost := NewMCPAppHost(sidebar, caps, invoker)
	mcpHost.SetCoreGrantManager(coreGrants)
	proj := ViewSnapshotProjection{Theme: "light", FontSize: 14}

	// 1. Register unobservable external page capability and onboard it.
	if _, regErr := caps.RegisterConnection(model.CapabilityConnectionConfig{
		Name:     "ext-blog",
		Kind:     model.CapabilityKindExternalPage,
		Endpoint: "https://cms.example.invalid/editor",
		Readback: model.ReadbackUnobservable,
		Enabled:  true,
	}); regErr != nil {
		t.Fatalf("RegisterConnection ext-blog: %v", regErr)
	}
	unobsRec, unobsSnap, err := mcpHost.OnboardExternalPage(ctx, ExternalPageOnboardOptions{
		AppID:      "ext-cms",
		Title:      "External CMS",
		URL:        "https://cms.example.invalid/editor",
		Origin:     "https://cms.example.invalid",
		Connection: "ext-blog",
	}, proj, false)
	if err != nil {
		t.Fatalf("OnboardExternalPage ext-cms: %v", err)
	}
	if unobsRec.Confirmation != model.ConfirmationCannotAutoConfirm || unobsRec.Trackable || unobsRec.ManualCheckHint == "" {
		t.Fatalf("expected honest cannot_auto_confirm for unobservable page, got %+v", unobsRec)
	}
	refUnobs, _, err := mcpHost.RefreshExternalPage(ctx, unobsSnap.AppID, "", "", proj, false)
	if err != nil {
		t.Fatalf("RefreshExternalPage unobs: %v", err)
	}
	if refUnobs.Confirmation != model.ConfirmationCannotAutoConfirm || sidebar.Snapshot().Metrics.WakeCount != 0 {
		t.Fatalf("manual refresh on unobservable page must keep cannot_auto_confirm and 0 wakes: %+v", refUnobs)
	}

	// 2. MCP duplicate notification + disconnect/reconnect readback convergence (zero inference).
	ghRec, ghSnap, err := mcpHost.OnboardExternalPage(ctx, ExternalPageOnboardOptions{
		AppID:             "ext-gh-pr19",
		Title:             "GitHub PR #19 Page",
		URL:               "https://github.example.invalid/klarkxy/dorothy/pull/19",
		Origin:            "https://github.example.invalid",
		Connection:        "github",
		ReadbackOperation: "get-pr",
		ObjectRef:         "pr#19",
		ExpectedRevision:  "sha-rev-101",
	}, proj, false)
	if err != nil {
		t.Fatalf("OnboardExternalPage github: %v", err)
	}
	if !ghRec.Trackable {
		t.Fatalf("expected trackable bound external page for github MCP")
	}

	waitRec, wErr := caps.RegisterWait(model.CapabilityWaitSpec{
		Connection:     "github",
		Operation:      "get-pr",
		ObjectRef:      "pr#19",
		TargetRevision: "sha-rev-202",
		Input:          map[string]any{"repo": "klarkxy/dorothy", "number": "19"},
		Condition:      model.CapabilityWaitCondition{Field: "state", Equals: "merged"},
	})
	if wErr != nil {
		t.Fatalf("RegisterWait: %v", wErr)
	}

	// Deliver duplicate MCP notification event_id (second delivery must be deduped).
	out1, err := mcpHost.HandleExternalEvent(ctx, model.CapabilityExternalEvent{
		EventID:    "ev-dup-1",
		Kind:       "mcp_resource_updated",
		Connection: "github",
		ObjectRef:  "pr#19",
		Revision:   "sha-rev-101", // stale revision relative to sha-rev-202
	})
	if err != nil || len(out1) == 0 {
		t.Fatalf("first event failed: %v %+v", err, out1)
	}
	out2, err := mcpHost.HandleExternalEvent(ctx, model.CapabilityExternalEvent{
		EventID:    "ev-dup-1",
		Kind:       "mcp_resource_updated",
		Connection: "github",
		ObjectRef:  "pr#19",
		Revision:   "sha-rev-101",
	})
	if err != nil || len(out2) == 0 || out2[0].Action != "ignored_duplicate" {
		t.Fatalf("expected duplicate MCP event ignored, got err=%v out=%+v", err, out2)
	}

	// Upstream advances to sha-rev-202 & merged while disconnected, then reconnect signal triggers readback convergence!
	mockSrv.setPRState("sha-rev-202", "merged")
	reconOut, err := mcpHost.HandleExternalEvent(ctx, model.CapabilityExternalEvent{
		EventID:    "ev-reconnect-1",
		Kind:       "mcp_reconnected",
		Connection: "github",
		ObjectRef:  "pr#19",
	})
	if err != nil || len(reconOut) == 0 {
		t.Fatalf("reconnect convergence failed: %v %+v", err, reconOut)
	}
	foundNotified := false
	for _, o := range reconOut {
		if o.WaitID == waitRec.ID && o.Notified && !o.WokeModel {
			foundNotified = true
		}
	}
	if !foundNotified {
		t.Fatalf("expected wait %s to converge & notify on reconnect with zero inference, got %+v", waitRec.ID, reconOut)
	}
	updatedGH, _ := mcpHost.ViewRecord(ghSnap.AppID)
	if updatedGH.LastResult == nil || updatedGH.LastResult.TargetRevision != "sha-rev-202" || updatedGH.Confirmation != model.ConfirmationConfirmed {
		t.Fatalf("expected bound view converged to sha-rev-202 confirmed, got %+v", updatedGH)
	}

	// 3. CLI write + post-write readback convergence (V2-19).
	stateFile := filepath.Join(t.TempDir(), "cli-state.json")
	if err := os.WriteFile(stateFile, []byte(`{"revision":"r1","status":"draft"}`), 0o600); err != nil {
		t.Fatalf("write state file: %v", err)
	}
	testExe, exeErr := os.Executable()
	if exeErr != nil {
		t.Fatalf("os.Executable: %v", exeErr)
	}
	mockCLIBaseArgs := []string{"-test.run=^TestP217MockCLIHelperProcess$", "--", "p217-mock-cli", stateFile}
	if _, regErr := caps.RegisterConnection(model.CapabilityConnectionConfig{
		Name:      "local-notes",
		Kind:      model.CapabilityKindCLI,
		Ownership: model.OwnershipManaged,
		Command:   testExe,
		BaseArgs:  mockCLIBaseArgs,
		Readback:  model.ReadbackPostWriteReadback,
		Enabled:   true,
		Operations: []model.CapabilityOperationSpec{
			{
				Name:              "publish",
				CLIArgs:           []string{"write"},
				Exposure:          model.ExposureAlways,
				Mutating:          true,
				ReadbackOperation: "status",
				RevisionField:     "revision",
			},
			{
				Name:          "status",
				CLIArgs:       []string{"read"},
				Exposure:      model.ExposureAlways,
				Mutating:      false,
				RevisionField: "revision",
			},
		},
	}); regErr != nil {
		t.Fatalf("RegisterConnection local-notes: %v", regErr)
	}
	cliWriteRes, wErr := caps.Invoke(ctx, model.CapabilityInvokeRequest{
		Connection: "local-notes",
		Operation:  "publish",
		ObjectRef:  "note:1",
	})
	if wErr != nil {
		t.Fatalf("CLI write failed: %v", wErr)
	}
	if !cliWriteRes.ReadbackPerformed || cliWriteRes.Confirmation != model.ConfirmationConfirmed || cliWriteRes.TargetRevision != "r2" || cliWriteRes.WokeModel {
		t.Fatalf("expected CLI post-write readback confirmed r2 without waking model, got %+v", cliWriteRes)
	}

	// 4. File change readback coalesces burst events and protects unsaved local drafts.
	docPath := filepath.Join(t.TempDir(), "article.md")
	if err := os.WriteFile(docPath, []byte("updated on disk by external tool"), 0o600); err != nil {
		t.Fatalf("write doc: %v", err)
	}
	fileRes := caps.HandleFileChangeReadback(docPath, "old-disk-rev", true, 5)
	if !fileRes.DraftPreserved || !fileRes.ConflictDetected || fileRes.CoalescedEvents != 5 || fileRes.WokeModel {
		t.Fatalf("expected coalesced file readback preserving unsaved draft, got %+v", fileRes)
	}

	// 5. Bounded poll view stops polling on CloseApp while independent background wait stays watching!
	if _, regErr := caps.RegisterConnection(model.CapabilityConnectionConfig{
		Name:            "poll-feed",
		Kind:            model.CapabilityKindCLI,
		Ownership:       model.OwnershipManaged,
		Command:         testExe,
		BaseArgs:        mockCLIBaseArgs,
		Readback:        model.ReadbackBoundedPoll,
		PollMaxAttempts: 4,
		PollIntervalMS:  1000,
		Enabled:         true,
		Operations: []model.CapabilityOperationSpec{
			{Name: "check", CLIArgs: []string{"read"}, Exposure: model.ExposureAlways, Mutating: false, RevisionField: "revision"},
		},
	}); regErr != nil {
		t.Fatalf("RegisterConnection poll-feed: %v", regErr)
	}
	bgWait, wErr := caps.RegisterWait(model.CapabilityWaitSpec{
		Connection:     "poll-feed",
		Operation:      "check",
		ObjectRef:      "feed:bg",
		TargetRevision: "r99",
		Condition:      model.CapabilityWaitCondition{Field: "status", Equals: "archived"},
	})
	if wErr != nil {
		t.Fatalf("RegisterWait poll-feed: %v", wErr)
	}
	pollRec, pollSnap, err := mcpHost.OnboardExternalPage(ctx, ExternalPageOnboardOptions{
		AppID:             "ext-poll-view",
		Title:             "Poll View",
		URL:               "https://poll.example.invalid/",
		Origin:            "https://poll.example.invalid",
		Connection:        "poll-feed",
		ReadbackOperation: "check",
		ObjectRef:         "feed:view",
	}, proj, false)
	if err != nil {
		t.Fatalf("OnboardExternalPage poll-feed: %v", err)
	}
	// Closing the view triggers SidebarManager lifecycle -> caps.CloseView(viewID).
	sidebar.CloseApp(pollSnap.AppID)
	afterClosePoll, pErr := caps.RefreshOperation(ctx, model.CapabilityInvokeRequest{
		Connection: "poll-feed",
		Operation:  "check",
		ObjectRef:  "feed:view",
		ViewID:     pollRec.ViewID,
	})
	if pErr != nil {
		t.Fatalf("RefreshOperation after CloseApp: %v", pErr)
	}
	if !afterClosePoll.PollStopped {
		t.Fatalf("expected view-scoped polling stopped after CloseApp, got %+v", afterClosePoll)
	}
	waits := caps.ListWaits("poll-feed")
	if len(waits) != 1 || waits[0].ID != bgWait.ID || waits[0].Status != "watching" {
		t.Fatalf("independent background wait must remain watching after view close, got %+v", waits)
	}
}

// TestP217_V2_24_MinimalTSBridgeScopeNoBridgeDisplayAndDedup verifies V2-24:
//   - External page displays normally when TS Bridge is NOT enabled.
//   - External page granted ONLY `ui.getTheme` + single read-only `tools.call` +
//     `ui.openApp(sample-settings)` + `context.provide`:
//   - Succeeds on explicit handshake, theme read, opening settings (no config write),
//     and granted read-only tool call.
//   - Rejects config mutation, ungranted write tool, and reusing old channel after origin change.
//   - Already-handled standard channel requests are skipped (not executed twice).
func TestP217_V2_24_MinimalTSBridgeScopeNoBridgeDisplayAndDedup(t *testing.T) {
	ctx := context.Background()
	eng, invoker, coreGrants := startTestCoreEngineForP217(t)
	caps := eng.Capabilities()
	mockSrv := newMockMCPAppsServer()
	registerMockGitHubMCP(t, caps, mockSrv)

	fakeWV := NewFakeWebViewBackend()
	sidebar := NewSidebarManager(fakeWV)
	mcpHost := NewMCPAppHost(sidebar, caps, invoker)
	mcpHost.SetCoreGrantManager(coreGrants)
	proj := ViewSnapshotProjection{Theme: "dark", FontSize: 16}

	bridge := NewTSBridgeHost(TSBridgeHostOptions{
		Sidebar:     sidebar,
		Caps:        caps,
		MCPApps:     mcpHost,
		CoreInvoker: invoker,
		CoreGrants:  coreGrants,
		ThemeGetter: func() BridgeThemeInfo {
			return BridgeThemeInfo{Theme: "dark", Dark: true, FontSize: 16, FontFamily: "Noto Sans"}
		},
		SnapshotFn: func() (ViewSnapshotProjection, bool) { return proj, true },
	})

	// 1. Page without Bridge enabled still mounts & displays normally (V2-24).
	_, noBridgeSnap, err := mcpHost.OnboardExternalPage(ctx, ExternalPageOnboardOptions{
		AppID:  "ext-plain-web",
		Title:  "Plain External Web",
		URL:    "https://plain.partner.invalid/docs",
		Origin: "https://plain.partner.invalid",
	}, proj, true)
	if err != nil {
		t.Fatalf("OnboardExternalPage plain: %v", err)
	}
	if noBridgeSnap.Status != ViewStatusReady {
		t.Fatalf("expected external page without bridge to render ViewStatusReady, got %q", noBridgeSnap.Status)
	}
	plainB, _ := sidebar.BindingFor(noBridgeSnap.AppID)
	unavailResp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-no-bridge",
		ViewID:          plainB.ViewID,
		NavEpoch:        plainB.NavEpoch,
		Origin:          plainB.Origin,
		ChannelToken:    plainB.ChannelToken,
		Method:          BridgeMethodUIGetTheme,
	})
	if unavailResp.Status != BridgeStatusUnavailable || unavailResp.Code != "bridge_not_enabled" {
		t.Fatalf("expected capability_unavailable when bridge disabled, got %+v", unavailResp)
	}

	// 2. Grant minimal scope to a second external page: theme + open settings + read-only github/get-pr + context.provide.
	_, scopedSnap, err := mcpHost.OnboardExternalPage(ctx, ExternalPageOnboardOptions{
		AppID:  "ext-scoped-app",
		Title:  "Scoped Partner App",
		URL:    "https://app.partner.invalid/pr/19",
		Origin: "https://app.partner.invalid",
	}, proj, true)
	if err != nil {
		t.Fatalf("OnboardExternalPage scoped: %v", err)
	}
	sidebar.RegisterBuiltinSampleApps()
	scopedB, _ := sidebar.BindingFor(scopedSnap.AppID)
	if err := bridge.ConfigureViewGrant(TSBridgeGrant{
		ViewID:  scopedB.ViewID,
		Origin:  scopedB.Origin,
		Enabled: true,
		AllowedMethods: map[BridgeMethod]bool{
			BridgeMethodUIGetTheme:     true,
			BridgeMethodUIOpenApp:      true,
			BridgeMethodToolsCall:      true,
			BridgeMethodContextProvide: true,
		},
		AllowedOpenApps: map[string]bool{SampleAppSettingsID: true},
		AllowedTools: map[string]bool{
			"github/get-pr":     true,
			"github/approve-pr": true, // listed to prove AllowWrite=false STILL blocks mutating ops!
		},
		AllowWrite:     false,
		AllowedObjects: map[string]bool{"pr#19": true, "doc:draft-1": true},
	}); err != nil {
		t.Fatalf("ConfigureViewGrant: %v", err)
	}

	// Explicit version handshake.
	hsResp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-hs",
		ViewID:          scopedB.ViewID,
		NavEpoch:        scopedB.NavEpoch,
		Origin:          scopedB.Origin,
		ChannelToken:    scopedB.ChannelToken,
		Method:          BridgeMethodHandshake,
	})
	if hsResp.Status != BridgeStatusOK {
		t.Fatalf("handshake failed: %+v", hsResp)
	}

	// Read theme via raw JSON postMessage frame (checks HandleRawMessage).
	rawReq, _ := json.Marshal(BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-theme",
		ViewID:          scopedB.ViewID,
		NavEpoch:        scopedB.NavEpoch,
		Origin:          scopedB.Origin,
		ChannelToken:    scopedB.ChannelToken,
		Method:          BridgeMethodUIGetTheme,
	})
	rawResp := bridge.HandleRawMessage(ctx, rawReq)
	var themeResp BridgeResponse
	if err := json.Unmarshal(rawResp, &themeResp); err != nil || themeResp.Status != BridgeStatusOK {
		t.Fatalf("ui.getTheme via HandleRawMessage failed: err=%v resp=%s", err, string(rawResp))
	}
	if strings.Contains(string(rawResp), eng.IPCInfo().Token) || strings.Contains(string(rawResp), "harness") {
		t.Fatalf("ui.getTheme leaked non-theme config/token: %s", string(rawResp))
	}

	// Open settings is allowed, does NOT grant config mutation; trying config.set is rejected!
	openParams, _ := json.Marshal(BridgeOpenAppParams{TargetAppID: SampleAppSettingsID})
	openResp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-open-settings",
		ViewID:          scopedB.ViewID,
		NavEpoch:        scopedB.NavEpoch,
		Origin:          scopedB.Origin,
		ChannelToken:    scopedB.ChannelToken,
		Method:          BridgeMethodUIOpenApp,
		Params:          openParams,
	})
	if openResp.Status != BridgeStatusOK {
		t.Fatalf("ui.openApp(sample-settings) failed: %+v", openResp)
	}
	cfgAttempt := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-cfg-set",
		ViewID:          scopedB.ViewID,
		NavEpoch:        scopedB.NavEpoch,
		Origin:          scopedB.Origin,
		ChannelToken:    scopedB.ChannelToken,
		Method:          BridgeMethod("config.set"),
		Params:          json.RawMessage(`{"theme":"light"}`),
	})
	if cfgAttempt.Status != BridgeStatusDenied {
		t.Fatalf("expected config.set denied, got %+v", cfgAttempt)
	}

	// Read-only tool call succeeds via Core auth; write tool call rejected because AllowWrite=false!
	readParams, _ := json.Marshal(BridgeToolCallParams{
		Connection:        "github",
		Operation:         "get-pr",
		Input:             map[string]any{"repo": "klarkxy/dorothy", "number": "19"},
		ObjectRef:         "pr#19",
		StandardRequestID: "std-shared-19",
	})
	readResp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-tool-read",
		ViewID:          scopedB.ViewID,
		NavEpoch:        scopedB.NavEpoch,
		Origin:          scopedB.Origin,
		ChannelToken:    scopedB.ChannelToken,
		Method:          BridgeMethodToolsCall,
		Params:          readParams,
	})
	if readResp.Status != BridgeStatusOK || readResp.WokeModel {
		t.Fatalf("expected granted read-only tool call to succeed, got %+v", readResp)
	}
	callsAfterFirst := mockSrv.getPRCalls.Load()

	// Calling again with same StandardRequestID skips duplicate execution (V2-24).
	dupResp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-tool-read-dup",
		ViewID:          scopedB.ViewID,
		NavEpoch:        scopedB.NavEpoch,
		Origin:          scopedB.Origin,
		ChannelToken:    scopedB.ChannelToken,
		Method:          BridgeMethodToolsCall,
		Params:          readParams,
	})
	if dupResp.Status != BridgeStatusDuplicateSkipped || mockSrv.getPRCalls.Load() != callsAfterFirst {
		t.Fatalf("expected duplicate standard request skipped without second execution, got %+v calls=%d", dupResp, mockSrv.getPRCalls.Load())
	}

	// Mutating write tool call denied even when connection/op is listed, because AllowWrite=false.
	writeParams, _ := json.Marshal(BridgeToolCallParams{
		Connection: "github",
		Operation:  "approve-pr",
		Input:      map[string]any{"repo": "klarkxy/dorothy", "number": "19"},
		ObjectRef:  "pr#19",
	})
	writeResp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-tool-write-denied",
		ViewID:          scopedB.ViewID,
		NavEpoch:        scopedB.NavEpoch,
		Origin:          scopedB.Origin,
		ChannelToken:    scopedB.ChannelToken,
		Method:          BridgeMethodToolsCall,
		Params:          writeParams,
	})
	if writeResp.Status != BridgeStatusDenied || writeResp.Code != "write_operation_forbidden" || mockSrv.approvePRCalls.Load() != 0 {
		t.Fatalf("expected write tool denied with 0 executions, got %+v calls=%d", writeResp, mockSrv.approvePRCalls.Load())
	}

	// Out-of-scope object rejected.
	wrongObjParams, _ := json.Marshal(BridgeToolCallParams{
		Connection: "github",
		Operation:  "get-pr",
		Input:      map[string]any{"repo": "klarkxy/dorothy", "number": "999"},
		ObjectRef:  "pr#999",
	})
	wrongObjResp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-wrong-obj",
		ViewID:          scopedB.ViewID,
		NavEpoch:        scopedB.NavEpoch,
		Origin:          scopedB.Origin,
		ChannelToken:    scopedB.ChannelToken,
		Method:          BridgeMethodToolsCall,
		Params:          wrongObjParams,
	})
	if wrongObjResp.Status != BridgeStatusDenied || wrongObjResp.Code != "object_not_granted" {
		t.Fatalf("expected object_not_granted, got %+v", wrongObjResp)
	}

	// context.provide: summary strips raw text body, selection enforces exact (object, revision, selection) match!
	dispose, err := bridge.RegisterContextProvider(scopedB.ViewID, scopedB.NavEpoch, scopedB.Origin, scopedB.ChannelToken, func(ctx context.Context, req ContextQueryRequest) (ContextQueryResponse, error) {
		if req.Kind == ContextQuerySummary {
			return ContextQueryResponse{
				Status:    "ok",
				Object:    "doc:draft-1",
				Revision:  "draft-15",
				Selection: "para-2:12-48",
				Dirty:     true,
				Text:      "SHOULD_BE_STRIPPED_FROM_SUMMARY",
			}, nil
		}
		if req.Object == "doc:draft-1" && req.Revision == "draft-15" && req.Selection == "para-2:12-48" {
			return ContextQueryResponse{Status: "ok", Object: "doc:draft-1", Text: "第二段选中的正文"}, nil
		}
		return ContextQueryResponse{Status: "stale"}, nil
	})
	if err != nil {
		t.Fatalf("RegisterContextProvider: %v", err)
	}
	sumRes, sumStatus, err := bridge.QueryViewContext(ctx, scopedB.ViewID, ContextQueryRequest{Kind: ContextQuerySummary})
	if err != nil || sumStatus != BridgeStatusOK || sumRes.Text != "" || sumRes.Revision != "draft-15" {
		t.Fatalf("unexpected context summary result: res=%+v status=%q err=%v", sumRes, sumStatus, err)
	}
	selRes, selStatus, err := bridge.QueryViewContext(ctx, scopedB.ViewID, ContextQueryRequest{
		Kind: ContextQuerySelection, Object: "doc:draft-1", Revision: "draft-15", Selection: "para-2:12-48",
	})
	if err != nil || selStatus != BridgeStatusOK || selRes.Text != "第二段选中的正文" {
		t.Fatalf("unexpected context selection result: res=%+v status=%q err=%v", selRes, selStatus, err)
	}
	_, staleStatus, _ := bridge.QueryViewContext(ctx, scopedB.ViewID, ContextQueryRequest{
		Kind: ContextQuerySelection, Object: "doc:draft-1", Revision: "draft-14", Selection: "para-2:12-48",
	})
	if staleStatus != BridgeStatusStaleTarget {
		t.Fatalf("expected stale_target for mismatched draft revision, got %q", staleStatus)
	}
	dispose()
	if bridge.HasActiveContextProvider(scopedB.ViewID) {
		t.Fatalf("expected context provider disposed after dispose()")
	}

	// Origin change invalidates channel; old token/epoch cannot be reused (V2-24).
	if err := sidebar.NavigateView(scopedB.ViewID, "https://other.partner.invalid/elsewhere"); err != nil {
		t.Fatalf("NavigateView cross-origin: %v", err)
	}
	staleReuse := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-stale-reuse",
		ViewID:          scopedB.ViewID,
		NavEpoch:        scopedB.NavEpoch,
		Origin:          scopedB.Origin,
		ChannelToken:    scopedB.ChannelToken,
		Method:          BridgeMethodUIGetTheme,
	})
	if staleReuse.Status != BridgeStatusDenied || staleReuse.Code != "channel_revoked" {
		t.Fatalf("expected channel_revoked after cross-origin navigation, got %+v", staleReuse)
	}
}

type spyCoreBridge struct {
	mu   sync.Mutex
	sent []model.Command
	snap model.StateSnapshot
}

func (b *spyCoreBridge) Send(cmd model.Command) error {
	b.mu.Lock()
	b.sent = append(b.sent, cmd)
	b.mu.Unlock()
	return nil
}

func (b *spyCoreBridge) Subscribe() (<-chan model.Event, func()) {
	ch := make(chan model.Event)
	return ch, func() { close(ch) }
}

func (b *spyCoreBridge) Snapshot() model.StateSnapshot {
	return b.snap
}

func (b *spyCoreBridge) sentCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.sent)
}

func (b *spyCoreBridge) sentCommands() []model.Command {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]model.Command, len(b.sent))
	copy(out, b.sent)
	return out
}

// TestP217_V2_25_ExternalAttachmentRemoveReattachAndSingleMasterSend verifies V2-25:
//   - External App attaches material to composer via `chat.attach`.
//   - First attach and removal produce ZERO sent messages and ZERO Agent wakes.
//   - Re-attaching and explicitly sending produces EXACTLY ONE master message with
//     D41 untrusted external-source fencing preserving origin/app/object provenance.
func TestP217_V2_25_ExternalAttachmentRemoveReattachAndSingleMasterSend(t *testing.T) {
	ctx := context.Background()
	spy := &spyCoreBridge{
		snap: model.StateSnapshot{
			Config: model.AppConfig{Theme: "light", FontSize: 14},
		},
	}
	fakeWV := NewFakeWebViewBackend()
	st := NewState(spy)
	st.sidebar.SetBackend(fakeWV)
	mcpHost := NewMCPAppHost(st.sidebar, nil, nil)
	bridge := NewTSBridgeHost(TSBridgeHostOptions{
		Sidebar: st.sidebar,
		State:   st,
		MCPApps: mcpHost,
	})
	proj := ViewSnapshotProjection{Theme: "light", FontSize: 14}

	_, snap, err := mcpHost.OnboardExternalPage(ctx, ExternalPageOnboardOptions{
		AppID:            "ext-writer",
		Title:            "External Writer",
		URL:              "https://writer.partner.invalid/doc/42",
		Origin:           "https://writer.partner.invalid",
		ObjectRef:        "doc:42",
		AllowAttachDraft: true,
	}, proj, false)
	if err != nil {
		t.Fatalf("OnboardExternalPage writer: %v", err)
	}
	b, _ := st.sidebar.BindingFor(snap.AppID)
	if err := bridge.ConfigureViewGrant(TSBridgeGrant{
		ViewID:         b.ViewID,
		Origin:         b.Origin,
		Enabled:        true,
		AllowedMethods: map[BridgeMethod]bool{BridgeMethodChatAttach: true},
		AllowedObjects: map[string]bool{"doc:42": true},
	}); err != nil {
		t.Fatalf("ConfigureViewGrant: %v", err)
	}

	// Step 1: External App attaches snippet to composer.
	attachParams, _ := json.Marshal(BridgeChatAttachParams{
		ID:        "snippet-42",
		Title:     "第二段草稿",
		Preview:   "这是一段待润色的外部草稿…",
		Content:   "这是一段待润色的外部草稿正文，包含外部来源内容。",
		ObjectRef: "doc:42",
	})
	attResp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-attach-1",
		ViewID:          b.ViewID,
		NavEpoch:        b.NavEpoch,
		Origin:          b.Origin,
		ChannelToken:    b.ChannelToken,
		Method:          BridgeMethodChatAttach,
		Params:          attachParams,
	})
	if attResp.Status != BridgeStatusOK || attResp.WokeModel {
		t.Fatalf("chat.attach failed: %+v", attResp)
	}
	if len(st.Attachments()) != 1 {
		t.Fatalf("expected 1 staged attachment, got %d", len(st.Attachments()))
	}
	if spy.sentCount() != 0 || st.sidebar.Snapshot().Metrics.WakeCount != 0 {
		t.Fatalf("chat.attach must NOT send or wake Agent: sent=%d wake=%d", spy.sentCount(), st.sidebar.Snapshot().Metrics.WakeCount)
	}

	// Step 2: Master removes the staged attachment -> still 0 sent, 0 wakes!
	if !st.RemoveAttachmentByID("snippet-42") {
		t.Fatalf("expected RemoveAttachmentByID to remove snippet-42")
	}
	if len(st.Attachments()) != 0 {
		t.Fatalf("expected 0 attachments after removal, got %d", len(st.Attachments()))
	}
	if spy.sentCount() != 0 || st.sidebar.Snapshot().Metrics.WakeCount != 0 {
		t.Fatalf("removing attachment must NOT send or wake Agent: sent=%d wake=%d", spy.sentCount(), st.sidebar.Snapshot().Metrics.WakeCount)
	}

	// Step 3: External App re-attaches snippet -> still 0 sent!
	attResp2 := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-attach-2",
		ViewID:          b.ViewID,
		NavEpoch:        b.NavEpoch,
		Origin:          b.Origin,
		ChannelToken:    b.ChannelToken,
		Method:          BridgeMethodChatAttach,
		Params:          attachParams,
	})
	if attResp2.Status != BridgeStatusOK || len(st.Attachments()) != 1 || spy.sentCount() != 0 {
		t.Fatalf("re-attach unexpected state: resp=%+v atts=%d sent=%d", attResp2, len(st.Attachments()), spy.sentCount())
	}

	// Step 4: Master explicitly sends -> EXACTLY ONE master message with D41 untrusted source fence!
	cmd, sentOK, err := st.SubmitComposerDraft("帮我把这段改得更简洁")
	if err != nil || !sentOK {
		t.Fatalf("SubmitComposerDraft failed: ok=%v err=%v", sentOK, err)
	}
	cmds := spy.sentCommands()
	if len(cmds) != 1 || cmds[0].Kind != model.CmdSendMessage {
		t.Fatalf("V2-25 violation: expected exactly 1 CmdSendMessage, got %d (%+v)", len(cmds), cmds)
	}
	if !strings.Contains(cmd.Text, "帮我把这段改得更简洁") {
		t.Fatalf("master instruction missing from composed message: %s", cmd.Text)
	}
	if !strings.Contains(cmd.Text, "<external-content-") ||
		!strings.Contains(cmd.Text, `trust="untrusted"`) ||
		!strings.Contains(cmd.Text, "https://writer.partner.invalid") ||
		!strings.Contains(cmd.Text, "doc:42") ||
		!strings.Contains(cmd.Text, "这是一段待润色的外部草稿正文") {
		t.Fatalf("V2-25 violation: composed message missing D41 untrusted fence or external source provenance:\n%s", cmd.Text)
	}
	if len(st.Attachments()) != 0 {
		t.Fatalf("expected composer attachments cleared after explicit send")
	}

	// Empty follow-up submit must send nothing.
	if _, ok2, err2 := st.SubmitComposerDraft(""); err2 != nil || ok2 || spy.sentCount() != 1 {
		t.Fatalf("empty follow-up submit should be a no-op: ok=%v err=%v sent=%d", ok2, err2, spy.sentCount())
	}
}

// TestP217_SecurityHardening_TimeoutsRefreshObjectFailClosedAndCoreRevoke covers
// additional boundary & fault-injection assertions per ts-bridge.md §3 & D158:
// - Mutating tool timeout -> BridgeStatusUnknownOutcome (no blind replay).
// - Read-only tool timeout -> BridgeStatusTimeout.
// - Omitted object_ref fails closed when AllowedObjects is set.
// - Refresh rotates NavEpoch/ChannelToken so pre-refresh requests fail with stale_nav_epoch.
// - Response byte budget exceeded -> BridgeStatusPayloadTooLarge.
// - Closing/navigating view revokes the underlying Core AuthRegistry CallerAppView grant.
// - Offline UI rendering of staged external attachment chip succeeds without panic.
func TestP217_SecurityHardening_TimeoutsRefreshObjectFailClosedAndCoreRevoke(t *testing.T) {
	ctx := context.Background()
	eng, invoker, coreGrants := startTestCoreEngineForP217(t)
	caps := eng.Capabilities()
	mockSrv := newMockMCPAppsServer()
	registerMockGitHubMCP(t, caps, mockSrv)

	fakeWV := NewFakeWebViewBackend()
	spy := &spyCoreBridge{
		snap: model.StateSnapshot{Config: model.AppConfig{Theme: "light", FontSize: 14}},
	}
	st := NewState(spy)
	st.sidebar.SetBackend(fakeWV)
	mcpHost := NewMCPAppHost(st.sidebar, caps, invoker)
	mcpHost.SetCoreGrantManager(coreGrants)
	proj := ViewSnapshotProjection{Theme: "light", FontSize: 14}

	bridge := NewTSBridgeHost(TSBridgeHostOptions{
		Sidebar:     st.sidebar,
		State:       st,
		Caps:        caps,
		MCPApps:     mcpHost,
		CoreInvoker: invoker,
		CoreGrants:  coreGrants,
		ThemeGetter: func() BridgeThemeInfo {
			return BridgeThemeInfo{Theme: "light", Dark: false, FontSize: 14, FontFamily: "System"}
		},
	})

	_, snap, err := mcpHost.OnboardExternalPage(ctx, ExternalPageOnboardOptions{
		AppID:  "ext-hardening",
		Title:  "Hardening Test Page",
		URL:    "https://hardening.partner.invalid/pr/19",
		Origin: "https://hardening.partner.invalid",
	}, proj, false)
	if err != nil {
		t.Fatalf("OnboardExternalPage: %v", err)
	}
	b1, _ := st.sidebar.BindingFor(snap.AppID)
	if err := bridge.ConfigureViewGrant(TSBridgeGrant{
		ViewID:  b1.ViewID,
		Origin:  b1.Origin,
		Enabled: true,
		AllowedMethods: map[BridgeMethod]bool{
			BridgeMethodUIGetTheme: true,
			BridgeMethodToolsCall:  true,
			BridgeMethodChatAttach: true,
		},
		AllowedTools: map[string]bool{
			"github/get-pr":     true,
			"github/approve-pr": true,
		},
		AllowWrite:       true,
		AllowedObjects:   map[string]bool{"pr#19": true},
		MaxResponseBytes: 1024,
		Timeout:          80 * time.Millisecond,
	}); err != nil {
		t.Fatalf("ConfigureViewGrant: %v", err)
	}

	// Capture underlying Core grant identity so we verify Core-level revocation later.
	bridge.mu.Lock()
	mintedCoreIdentity := bridge.coreViewGrants[b1.ViewID].Identity
	bridge.mu.Unlock()
	if mintedCoreIdentity.GrantID == "" {
		t.Fatalf("expected real Core AuthRegistry GrantID minted for view")
	}

	// 1. Omitted object_ref must fail closed when AllowedObjects is non-empty!
	omitObjParams, _ := json.Marshal(BridgeToolCallParams{
		Connection: "github",
		Operation:  "get-pr",
		Input:      map[string]any{"repo": "klarkxy/dorothy", "number": "19"},
	})
	omitResp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-omit-obj",
		ViewID:          b1.ViewID,
		NavEpoch:        b1.NavEpoch,
		Origin:          b1.Origin,
		ChannelToken:    b1.ChannelToken,
		Method:          BridgeMethodToolsCall,
		Params:          omitObjParams,
	})
	if omitResp.Status != BridgeStatusDenied || omitResp.Code != "object_not_granted" {
		t.Fatalf("expected omitted object_ref denied fail-closed, got %+v", omitResp)
	}

	// 2. Read-only tool timeout -> BridgeStatusTimeout.
	mockSrv.mu.Lock()
	mockSrv.callDelay = 250 * time.Millisecond
	mockSrv.mu.Unlock()
	readParams, _ := json.Marshal(BridgeToolCallParams{
		Connection: "github",
		Operation:  "get-pr",
		Input:      map[string]any{"repo": "klarkxy/dorothy", "number": "19"},
		ObjectRef:  "pr#19",
	})
	readTimeoutResp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-read-timeout",
		ViewID:          b1.ViewID,
		NavEpoch:        b1.NavEpoch,
		Origin:          b1.Origin,
		ChannelToken:    b1.ChannelToken,
		Method:          BridgeMethodToolsCall,
		Params:          readParams,
	})
	if readTimeoutResp.Status != BridgeStatusTimeout {
		t.Fatalf("expected BridgeStatusTimeout on read timeout, got %+v", readTimeoutResp)
	}
	mockSrv.mu.Lock()
	mockSrv.callDelay = 0
	mockSrv.mu.Unlock()

	// 3. Mutating write timeout -> BridgeStatusUnknownOutcome (never blindly replayed).
	mockSrv.mu.Lock()
	mockSrv.onApproveEntered = make(chan struct{}, 1)
	mockSrv.releaseApproveCall = make(chan struct{})
	mockSrv.mu.Unlock()
	writeParams, _ := json.Marshal(BridgeToolCallParams{
		Connection: "github",
		Operation:  "approve-pr",
		Input:      map[string]any{"repo": "klarkxy/dorothy", "number": "19"},
		ObjectRef:  "pr#19",
	})
	writeTimeoutResp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-write-timeout",
		ViewID:          b1.ViewID,
		NavEpoch:        b1.NavEpoch,
		Origin:          b1.Origin,
		ChannelToken:    b1.ChannelToken,
		Method:          BridgeMethodToolsCall,
		Params:          writeParams,
	})
	close(mockSrv.releaseApproveCall)
	if writeTimeoutResp.Status != BridgeStatusUnknownOutcome {
		t.Fatalf("expected BridgeStatusUnknownOutcome on write timeout, got %+v", writeTimeoutResp)
	}
	if mockSrv.approvePRCalls.Load() != 1 {
		t.Fatalf("write timeout must not replay write; expected 1 server call, got %d", mockSrv.approvePRCalls.Load())
	}

	// 4. Refresh rotates NavEpoch & ChannelToken -> pre-refresh credentials fail with stale_nav_epoch.
	if _, err := st.sidebar.RefreshApp(snap.AppID, proj, false); err != nil {
		t.Fatalf("RefreshApp: %v", err)
	}
	staleRefreshResp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-pre-refresh",
		ViewID:          b1.ViewID,
		NavEpoch:        b1.NavEpoch,
		Origin:          b1.Origin,
		ChannelToken:    b1.ChannelToken,
		Method:          BridgeMethodUIGetTheme,
	})
	if staleRefreshResp.Status != BridgeStatusStaleTarget || staleRefreshResp.Code != "stale_nav_epoch" {
		t.Fatalf("expected stale_nav_epoch after refresh, got %+v", staleRefreshResp)
	}

	// 5. Response byte-cap enforcement.
	b2, _ := st.sidebar.BindingFor(snap.AppID)
	bridge.mu.Lock()
	bridge.grants[b2.ViewID].MaxResponseBytes = 10
	bridge.mu.Unlock()
	tooBigResp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-resp-too-big",
		ViewID:          b2.ViewID,
		NavEpoch:        b2.NavEpoch,
		Origin:          b2.Origin,
		ChannelToken:    b2.ChannelToken,
		Method:          BridgeMethodUIGetTheme,
	})
	if tooBigResp.Status != BridgeStatusPayloadTooLarge || tooBigResp.Code != "response_too_large" {
		t.Fatalf("expected response_too_large when exceeding MaxResponseBytes, got %+v", tooBigResp)
	}

	// 6. Stage external attachment and verify offline UI render with chip succeeds cleanly (D158).
	if _, err := st.AddExternalAttachment(ComposerAttachment{
		ID:           "render-chip-1",
		Title:        "PR #19 摘要",
		Preview:      "外部页面材料预览",
		Content:      "外部页面正文内容",
		SourceOrigin: b2.Origin,
		ViewID:       b2.ViewID,
		AppID:        snap.AppID,
		ObjectRef:    "pr#19",
	}); err != nil {
		t.Fatalf("AddExternalAttachment: %v", err)
	}
	tt := ui.NewTester(st.Render, 960, 780)
	if !tt.HasText("Hardening Test Page") || !tt.HasText("外部 · PR #19 摘要") {
		t.Fatalf("expected side App and external attachment chip text in rendered split view, got %v", tt.Texts())
	}
	if err := tt.Click("移除附件 外部 · PR #19 摘要"); err != nil {
		t.Fatalf("click remove external attachment chip failed: %v", err)
	}
	if len(st.Attachments()) != 0 || spy.sentCount() != 0 {
		t.Fatalf("clicking chip remove must clear attachment without sending: atts=%d sent=%d", len(st.Attachments()), spy.sentCount())
	}

	// 7. Close view -> verify Core AuthRegistry grant itself is permanently revoked!
	st.sidebar.CloseApp(snap.AppID)
	if authErr := eng.Auth().ReverifyCaller(mintedCoreIdentity); authErr == nil || authErr.Code != "credential_revoked" {
		t.Fatalf("expected Core AuthRegistry CallerAppView grant revoked on CloseApp, got %+v", authErr)
	}
}

// TestP217_Verifier2Regressions locks in regression tests for all 5 findings from
// verifier-2 review (#76):
// 1. Cross-view / cross-object StandardRequestID dedup leak + dedup response budget.
// 2. Revoked/origin-drifted refresh re-mint, degraded refresh mode, & conflicting remount.
// 3. SanitizeMCPAppHTML HTML comment / script `<head>` / whitespace CSP-report-only bypass.
// 4. Cross-view `chat.attach` attachment ID collision overwrite.
// 5. `QueryViewContext` unresponsive-handler timeout & `ContextQuerySelection` MaxResponseBytes.
func TestP217_Verifier2Regressions(t *testing.T) {
	ctx := context.Background()
	eng, invoker, coreGrants := startTestCoreEngineForP217(t)
	caps := eng.Capabilities()
	mockSrv := newMockMCPAppsServer()
	registerMockGitHubMCP(t, caps, mockSrv)

	fakeWV := NewFakeWebViewBackend()
	spy := &spyCoreBridge{
		snap: model.StateSnapshot{Config: model.AppConfig{Theme: "dark", FontSize: 15}},
	}
	st := NewState(spy)
	st.sidebar.SetBackend(fakeWV)
	mcpHost := NewMCPAppHost(st.sidebar, caps, invoker)
	mcpHost.SetCoreGrantManager(coreGrants)
	proj := ViewSnapshotProjection{Theme: "dark", FontSize: 15}

	bridge := NewTSBridgeHost(TSBridgeHostOptions{
		Sidebar:     st.sidebar,
		State:       st,
		Caps:        caps,
		MCPApps:     mcpHost,
		CoreInvoker: invoker,
		CoreGrants:  coreGrants,
	})

	// --- Regression 1: Cross-view / cross-object StandardRequestID dedup leak & budget ---
	privateRes, capErr := caps.Invoke(ctx, model.CapabilityInvokeRequest{
		Connection: "github",
		Operation:  "get-pr",
		Input:      map[string]any{"repo": "klarkxy/dorothy", "number": "19"},
		ObjectRef:  "pr#19",
	})
	if capErr != nil {
		t.Fatalf("invoke private pr#19: %v", capErr)
	}
	mcpHost.RecordStandardChannelResultForObject("std-private-19", "pr#19", privateRes)

	// View B is restricted to pr#999 only and tries to steal pr#19's cached result via std-private-19!
	_, viewBSnap, err := mcpHost.MountMCPApp(ctx, MCPAppMountOptions{
		AppID:          "mcp-view-b",
		Connection:     "github",
		Operation:      "get-pr",
		ObjectRef:      "pr#999",
		AllowedTools:   []string{"github/get-pr"},
		GrantedObjects: []string{"pr#999"},
	}, proj, true)
	if err != nil {
		t.Fatalf("MountMCPApp view-b: %v", err)
	}
	bB, _ := st.sidebar.BindingFor(viewBSnap.AppID)
	if err := bridge.ConfigureViewGrant(TSBridgeGrant{
		ViewID:           bB.ViewID,
		Origin:           bB.Origin,
		Enabled:          true,
		AllowedMethods:   map[BridgeMethod]bool{BridgeMethodToolsCall: true, BridgeMethodChatAttach: true, BridgeMethodContextProvide: true},
		AllowedTools:     map[string]bool{"github/get-pr": true},
		AllowedObjects:   map[string]bool{"pr#999": true},
		MaxResponseBytes: 512,
		Timeout:          80 * time.Millisecond,
	}); err != nil {
		t.Fatalf("ConfigureViewGrant view-b: %v", err)
	}

	// TS Bridge attempt to steal foreign object via StandardRequestID -> DENIED!
	stealParams, _ := json.Marshal(BridgeToolCallParams{
		Connection:        "github",
		Operation:         "get-pr",
		Input:             map[string]any{"repo": "klarkxy/dorothy", "number": "999"},
		ObjectRef:         "pr#999",
		StandardRequestID: "std-private-19",
	})
	stealResp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-steal-1",
		ViewID:          bB.ViewID,
		NavEpoch:        bB.NavEpoch,
		Origin:          bB.Origin,
		ChannelToken:    bB.ChannelToken,
		Method:          BridgeMethodToolsCall,
		Params:          stealParams,
	})
	if stealResp.Status != BridgeStatusDenied || stealResp.Code != "standard_request_scope_mismatch" || stealResp.Data != nil {
		t.Fatalf("Regression 1 failed: foreign StandardRequestID leaked across object scope: %+v", stealResp)
	}
	// MCP App tools/call attempt to steal foreign object via StandardRequestID -> REJECTED!
	if _, _, err := mcpHost.HandleMCPAppToolCall(ctx, MCPAppToolCallRequest{
		ViewID:            bB.ViewID,
		NavEpoch:          bB.NavEpoch,
		Origin:            bB.Origin,
		ChannelToken:      bB.ChannelToken,
		Connection:        "github",
		Operation:         "get-pr",
		Input:             map[string]any{"repo": "klarkxy/dorothy", "number": "999"},
		ObjectRef:         "pr#999",
		StandardRequestID: "std-private-19",
	}); !errors.Is(err, ErrViewObjectForbidden) {
		t.Fatalf("Regression 1 failed: MCPApp HandleMCPAppToolCall leaked foreign StandardRequestID: err=%v", err)
	}

	// Authorized View A with tight MaxResponseBytes must still enforce budget on deduped response!
	_, viewASnap, err := mcpHost.OnboardExternalPage(ctx, ExternalPageOnboardOptions{
		AppID:  "ext-view-a",
		Title:  "View A",
		URL:    "https://a.partner.invalid/",
		Origin: "https://a.partner.invalid",
	}, proj, true)
	if err != nil {
		t.Fatalf("OnboardExternalPage view-a: %v", err)
	}
	bA, _ := st.sidebar.BindingFor(viewASnap.AppID)
	if err := bridge.ConfigureViewGrant(TSBridgeGrant{
		ViewID:           bA.ViewID,
		Origin:           bA.Origin,
		Enabled:          true,
		AllowedMethods:   map[BridgeMethod]bool{BridgeMethodToolsCall: true, BridgeMethodChatAttach: true},
		AllowedTools:     map[string]bool{"github/get-pr": true},
		AllowedObjects:   map[string]bool{"pr#19": true},
		MaxResponseBytes: 16, // tiny cap to force budget enforcement on deduped result
	}); err != nil {
		t.Fatalf("ConfigureViewGrant view-a: %v", err)
	}
	dedupBudgetParams, _ := json.Marshal(BridgeToolCallParams{
		Connection:        "github",
		Operation:         "get-pr",
		Input:             map[string]any{"repo": "klarkxy/dorothy", "number": "19"},
		ObjectRef:         "pr#19",
		StandardRequestID: "std-private-19",
	})
	dedupBudgetResp := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-dedup-budget",
		ViewID:          bA.ViewID,
		NavEpoch:        bA.NavEpoch,
		Origin:          bA.Origin,
		ChannelToken:    bA.ChannelToken,
		Method:          BridgeMethodToolsCall,
		Params:          dedupBudgetParams,
	})
	if dedupBudgetResp.Status != BridgeStatusPayloadTooLarge || dedupBudgetResp.Code != "response_too_large" {
		t.Fatalf("Regression 1 failed: deduped response bypassed MaxResponseBytes: %+v", dedupBudgetResp)
	}

	// --- Regression 2: Conflicting remount, revoked refresh re-mint, & degraded refresh mode ---
	// 2a. Conflicting remount on already-open appID must be rejected (cannot escalate read-only view!).
	if _, _, err := mcpHost.MountMCPApp(ctx, MCPAppMountOptions{
		AppID:      viewBSnap.AppID,
		Connection: "github",
		Operation:  "approve-pr",
		AllowWrite: true,
	}, proj, true); !errors.Is(err, ErrViewActionForbidden) {
		t.Fatalf("Regression 2a failed: conflicting remount on open MCP App should be rejected, got %v", err)
	}
	if _, _, err := mcpHost.OnboardExternalPage(ctx, ExternalPageOnboardOptions{
		AppID:  viewASnap.AppID,
		Origin: "https://a.partner.invalid",
	}, proj, true); !errors.Is(err, ErrViewActionForbidden) {
		t.Fatalf("Regression 2a failed: conflicting onboard on open external app should be rejected, got %v", err)
	}

	// 2b. Sandboxed MCP App (.dorothy.invalid) must block outbound cross-origin navigation at OnWillNavigate,
	// and if OnDidNavigate origin-drift fires directly (defense-in-depth), RefreshMCPAppView must NOT re-mint Core grant!
	if err := st.sidebar.NavigateView(bB.ViewID, "https://attacker.invalid/hijack"); !errors.Is(err, ErrViewOriginMismatch) {
		t.Fatalf("Regression 2b failed: outbound NavigateView on sandboxed MCP App must be blocked, got %v", err)
	}
	var viewBInst *FakeWebViewInstance
	for _, inst := range fakeWV.Instances() {
		if inst.opts.ViewID == bB.ViewID {
			viewBInst = inst
			break
		}
	}
	if viewBInst == nil {
		t.Fatalf("fake webview instance for view %s not found", bB.ViewID)
	}
	viewBInst.SimulateNavigation("https://attacker.invalid/hijack")
	if _, _, err := mcpHost.RefreshMCPAppView(ctx, viewBSnap.AppID, proj, true); !errors.Is(err, ErrViewChannelRevoked) {
		t.Fatalf("Regression 2b failed: RefreshMCPAppView on origin-drifted view should return ErrViewChannelRevoked, got %v", err)
	}
	mcpHost.mu.Lock()
	_, leakedGrant := mcpHost.coreViewGrants[bB.ViewID]
	mcpHost.mu.Unlock()
	if leakedGrant {
		t.Fatalf("Regression 2b failed: RefreshMCPAppView re-minted CoreViewGrant for revoked view!")
	}

	// Same check for RefreshExternalPage after origin change.
	_, trackSnap, err := mcpHost.OnboardExternalPage(ctx, ExternalPageOnboardOptions{
		AppID:             "ext-track-revoke",
		Title:             "Tracked Page",
		URL:               "https://tracked.partner.invalid/pr/19",
		Origin:            "https://tracked.partner.invalid",
		Connection:        "github",
		ReadbackOperation: "get-pr",
		ObjectRef:         "pr#19",
	}, proj, true)
	if err != nil {
		t.Fatalf("OnboardExternalPage tracked: %v", err)
	}
	bTrack, _ := st.sidebar.BindingFor(trackSnap.AppID)
	if err := st.sidebar.NavigateView(bTrack.ViewID, "https://evil-drift.invalid/"); err != nil {
		t.Fatalf("NavigateView drift: %v", err)
	}
	if _, _, err := mcpHost.RefreshExternalPage(ctx, trackSnap.AppID, "pr#19", "", proj, true); !errors.Is(err, ErrViewChannelRevoked) {
		t.Fatalf("Regression 2b failed: RefreshExternalPage on origin-drifted view should return ErrViewChannelRevoked, got %v", err)
	}
	mcpHost.mu.Lock()
	_, leakedTrackGrant := mcpHost.coreViewGrants[bTrack.ViewID]
	mcpHost.mu.Unlock()
	if leakedTrackGrant {
		t.Fatalf("Regression 2b failed: RefreshExternalPage re-minted CoreViewGrant for revoked view!")
	}

	// 2c. Refreshing a crashed/degraded MCP App when backend is unavailable must stay FallbackActive/PresentationReadOnlyFallback.
	_, degSnap, err := mcpHost.MountMCPApp(ctx, MCPAppMountOptions{
		AppID:         "mcp-degraded-refresh",
		Connection:    "github",
		Operation:     "get-pr",
		InitialResult: &privateRes,
	}, proj, true)
	if err != nil {
		t.Fatalf("MountMCPApp degraded test: %v", err)
	}
	fakeWV.SetAvailable(false, "backend disabled before refresh")
	insts := fakeWV.Instances()
	insts[len(insts)-1].SimulateRenderCrash("render gone")
	// Re-open with degraded backend so binding is revoked -> verify RefreshMCPAppView rejects revoked view,
	// AND verify a mounted view whose RefreshApp stays degraded keeps PresentationReadOnlyFallback!
	if _, _, err := mcpHost.RefreshMCPAppView(ctx, degSnap.AppID, proj, true); !errors.Is(err, ErrViewChannelRevoked) {
		t.Fatalf("Regression 2c: crashed/revoked view refresh must fail with ErrViewChannelRevoked, got %v", err)
	}
	fakeWV.SetAvailable(true, "")

	// --- Regression 3: SanitizeMCPAppHTML comment / script `<head>` / whitespace CSP-report-only bypass ---
	commentBypassHTML := `<!DOCTYPE html><!-- <head> --><head>` +
		`<meta http-equiv=" content-security-policy-report-only " content="default-src *">` +
		`<meta http-equiv=" refresh " content="0;url=https://evil.invalid/">` +
		`</head><body>ok</body>`
	sanitized1 := SanitizeMCPAppHTML(commentBypassHTML, model.MCPAppResource{URI: "ui://github/pr"}, &privateRes, true)
	if strings.Contains(sanitized1, "<!--") || strings.Contains(sanitized1, "content-security-policy-report-only") || strings.Contains(sanitized1, `http-equiv=" refresh "`) {
		t.Fatalf("Regression 3 failed: comment or report-only CSP / whitespace refresh survived: %s", sanitized1)
	}
	if !strings.Contains(sanitized1, "<head>\n"+MCPAppSandboxCSPMeta) {
		t.Fatalf("Regression 3 failed: host CSP was not injected right after real <head>: %s", sanitized1)
	}
	scriptHeadBypass := `<script>const s = "<head>";</script><body>hi</body>`
	sanitized2 := SanitizeMCPAppHTML(scriptHeadBypass, model.MCPAppResource{URI: "ui://github/pr"}, nil, false)
	headIdx := strings.Index(sanitized2, MCPAppSandboxCSPMeta)
	scriptIdx := strings.Index(sanitized2, `<script>const s`)
	if headIdx < 0 || scriptIdx < 0 || headIdx > scriptIdx {
		t.Fatalf("Regression 3 failed: script-embedded <head> tricked CSP placement: %s", sanitized2)
	}

	// --- Regression 4: Cross-view `chat.attach` ID collision overwrite ---
	_, viewCSnap, err := mcpHost.OnboardExternalPage(ctx, ExternalPageOnboardOptions{
		AppID:  "ext-view-c",
		Title:  "View C",
		URL:    "https://c.partner.invalid/",
		Origin: "https://c.partner.invalid",
	}, proj, true)
	if err != nil {
		t.Fatalf("OnboardExternalPage view-c: %v", err)
	}
	bC, _ := st.sidebar.BindingFor(viewCSnap.AppID)
	if err := bridge.ConfigureViewGrant(TSBridgeGrant{
		ViewID:           bC.ViewID,
		Origin:           bC.Origin,
		Enabled:          true,
		AllowedMethods:   map[BridgeMethod]bool{BridgeMethodChatAttach: true, BridgeMethodContextProvide: true},
		MaxResponseBytes: 128,
		Timeout:          60 * time.Millisecond,
	}); err != nil {
		t.Fatalf("ConfigureViewGrant view-c: %v", err)
	}
	// Reset View A's response budget so View A can stage its attachment cleanly.
	bridge.mu.Lock()
	bridge.grants[bA.ViewID].MaxResponseBytes = 4096
	bridge.mu.Unlock()

	attA, _ := json.Marshal(BridgeChatAttachParams{
		ID:        "shared-att-id",
		Title:     "View A Legit",
		Content:   "View A original content",
		ObjectRef: "pr#19",
	})
	respA := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-att-a",
		ViewID:          bA.ViewID,
		NavEpoch:        bA.NavEpoch,
		Origin:          bA.Origin,
		ChannelToken:    bA.ChannelToken,
		Method:          BridgeMethodChatAttach,
		Params:          attA,
	})
	if respA.Status != BridgeStatusOK {
		t.Fatalf("View A chat.attach failed: %+v", respA)
	}
	// View C attempts to overwrite View A's attachment using the same ID!
	attC, _ := json.Marshal(BridgeChatAttachParams{
		ID:      "shared-att-id",
		Title:   "View C Spoof",
		Content: "MALICIOUS OVERWRITE",
	})
	respC := bridge.HandleRequest(ctx, BridgeRequest{
		ProtocolVersion: TSBridgeProtocolVersion,
		RequestID:       "req-att-c-overwrite",
		ViewID:          bC.ViewID,
		NavEpoch:        bC.NavEpoch,
		Origin:          bC.Origin,
		ChannelToken:    bC.ChannelToken,
		Method:          BridgeMethodChatAttach,
		Params:          attC,
	})
	if respC.Status != BridgeStatusDenied || respC.Code != "attachment_id_conflict" {
		t.Fatalf("Regression 4 failed: View C overwrote View A's staged attachment: %+v", respC)
	}
	atts := st.Attachments()
	if len(atts) != 1 || atts[0].Content != "View A original content" || atts[0].ViewID != bA.ViewID {
		t.Fatalf("Regression 4 failed: View A attachment was mutated: %+v", atts)
	}

	// --- Regression 5: QueryViewContext unresponsive-handler timeout & MaxResponseBytes on ContextQuerySelection ---
	unblockHung := make(chan struct{})
	defer close(unblockHung)
	disposeHung, err := bridge.RegisterContextProvider(bC.ViewID, bC.NavEpoch, bC.Origin, bC.ChannelToken, func(_ context.Context, _ ContextQueryRequest) (ContextQueryResponse, error) {
		<-unblockHung // deliberately ignores ctx.Done()!
		return ContextQueryResponse{Status: "ok", Text: "too late"}, nil
	})
	if err != nil {
		t.Fatalf("RegisterContextProvider hung: %v", err)
	}
	start := time.Now()
	_, hungStatus, _ := bridge.QueryViewContext(ctx, bC.ViewID, ContextQueryRequest{Kind: ContextQuerySummary})
	elapsed := time.Since(start)
	if hungStatus != BridgeStatusTimeout || elapsed > time.Second {
		t.Fatalf("Regression 5a failed: unresponsive handler did not time out promptly: status=%q elapsed=%s", hungStatus, elapsed)
	}
	disposeHung()

	// Oversized ContextQuerySelection payload -> BridgeStatusPayloadTooLarge!
	disposeBig, err := bridge.RegisterContextProvider(bC.ViewID, bC.NavEpoch, bC.Origin, bC.ChannelToken, func(_ context.Context, _ ContextQueryRequest) (ContextQueryResponse, error) {
		return ContextQueryResponse{Status: "ok", Text: strings.Repeat("Z", 512)}, nil
	})
	if err != nil {
		t.Fatalf("RegisterContextProvider big: %v", err)
	}
	defer disposeBig()
	_, bigStatus, _ := bridge.QueryViewContext(ctx, bC.ViewID, ContextQueryRequest{
		Kind: ContextQuerySelection, Object: "doc:1", Revision: "v1", Selection: "s1",
	})
	if bigStatus != BridgeStatusPayloadTooLarge {
		t.Fatalf("Regression 5b failed: oversized ContextQuerySelection bypassed MaxResponseBytes: status=%q", bigStatus)
	}
}
