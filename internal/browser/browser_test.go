package browser

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type recordedCall struct {
	Name string
	Args map[string]any
}

func startInMemoryMCPServer(t *testing.T, useRefSchema bool, onCall func(name string, args map[string]any) *mcp.CallToolResult) (*mcp.ClientSession, *[]recordedCall) {
	t.Helper()

	var calls []recordedCall
	server := mcp.NewServer(&mcp.Implementation{Name: "test-playwright-mcp", Version: "0.0.87"}, nil)

	targetProp := "target"
	if useRefSchema {
		targetProp = "ref"
	}

	register := func(name string, schema map[string]any) {
		server.AddTool(&mcp.Tool{
			Name:        name,
			InputSchema: schema,
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var args map[string]any
			if len(req.Params.Arguments) > 0 {
				if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
					return nil, err
				}
			}
			if args == nil {
				args = map[string]any{}
			}
			calls = append(calls, recordedCall{Name: name, Args: args})
			if onCall != nil {
				return onCall(name, args), nil
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: "ok"}},
			}, nil
		})
	}

	objSchema := func(props map[string]any, req ...string) map[string]any {
		s := map[string]any{
			"type":       "object",
			"properties": props,
		}
		if len(req) > 0 {
			s["required"] = req
		}
		return s
	}

	register("browser_navigate", objSchema(map[string]any{"url": map[string]any{"type": "string"}}, "url"))
	register("browser_snapshot", objSchema(map[string]any{}))
	register("browser_click", objSchema(map[string]any{
		"element":  map[string]any{"type": "string"},
		targetProp: map[string]any{"type": "string"},
	}, targetProp))
	register("browser_type", objSchema(map[string]any{
		"element":  map[string]any{"type": "string"},
		targetProp: map[string]any{"type": "string"},
		"text":     map[string]any{"type": "string"},
		"submit":   map[string]any{"type": "boolean"},
	}, targetProp, "text"))
	register("browser_press_key", objSchema(map[string]any{"key": map[string]any{"type": "string"}}, "key"))
	register("browser_take_screenshot", objSchema(map[string]any{
		"filename": map[string]any{"type": "string"},
		"fullPage": map[string]any{"type": "boolean"},
		"scale":    map[string]any{"type": "string"},
	}))
	register("browser_navigate_back", objSchema(map[string]any{}))
	register("browser_tabs", objSchema(map[string]any{"action": map[string]any{"type": "string"}}, "action"))
	register("browser_evaluate", objSchema(map[string]any{"function": map[string]any{"type": "string"}}, "function"))

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	go func() {
		_ = server.Run(ctx, serverTransport)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	sess, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	t.Cleanup(func() {
		_ = sess.Close()
	})
	return sess, &calls
}

func TestBuildLaunchArgs(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "dorothy-data")
	cliJS := filepath.Join(dataDir, "node_modules", "@playwright", "mcp", "cli.js")

	tests := []struct {
		name       string
		cfg        model.BrowserConfig
		chromePath string
		wantHas    []string
		wantAbsent []string
	}{
		{
			name:       "prefer chrome found and visible window",
			cfg:        model.BrowserConfig{PreferChrome: true, Headless: false},
			chromePath: `C:\Program Files\Google\Chrome\Application\chrome.exe`,
			wantHas: []string{
				cliJS,
				"--user-data-dir", filepath.Join(dataDir, "chrome-profile"),
				"--output-dir", filepath.Join(dataDir, "screenshots"),
				"--browser", "chrome",
			},
			wantAbsent: []string{"--headless", "--allow-unrestricted-file-access"},
		},
		{
			name:       "prefer chrome missing falls back to playwright chromium and headless",
			cfg:        model.BrowserConfig{PreferChrome: true, Headless: true},
			chromePath: "",
			wantHas: []string{
				cliJS,
				"--user-data-dir", filepath.Join(dataDir, "chrome-profile"),
				"--output-dir", filepath.Join(dataDir, "screenshots"),
				"--headless",
			},
			wantAbsent: []string{"--browser", "--allow-unrestricted-file-access"},
		},
		{
			name:       "prefer chrome false omits browser chrome even when chrome exists",
			cfg:        model.BrowserConfig{PreferChrome: false, Headless: false},
			chromePath: "/usr/bin/google-chrome",
			wantHas: []string{
				"--user-data-dir", filepath.Join(dataDir, "chrome-profile"),
				"--output-dir", filepath.Join(dataDir, "screenshots"),
			},
			wantAbsent: []string{"--browser", "--headless", "--allow-unrestricted-file-access"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args := BuildLaunchArgs(cliJS, dataDir, tc.cfg, tc.chromePath)
			joined := " " + strings.Join(args, " ") + " "
			for _, w := range tc.wantHas {
				if !strings.Contains(joined, " "+w+" ") {
					t.Fatalf("args %v missing expected token %q", args, w)
				}
			}
			for _, a := range tc.wantAbsent {
				if strings.Contains(joined, " "+a+" ") {
					t.Fatalf("args %v unexpectedly contained %q", args, a)
				}
			}
		})
	}
}

func TestBuildCommandEnvBrowsersPath(t *testing.T) {
	base := []string{"PATH=/usr/bin", "PLAYWRIGHT_BROWSERS_PATH=/old/path"}
	got := buildCommandEnv(base, model.BrowserConfig{BrowsersPath: `H:\Caches\playwright`})
	found := ""
	count := 0
	for _, entry := range got {
		if strings.HasPrefix(entry, "PLAYWRIGHT_BROWSERS_PATH=") {
			found = entry
			count++
		}
	}
	if count != 1 || found != `PLAYWRIGHT_BROWSERS_PATH=H:\Caches\playwright` {
		t.Fatalf("unexpected env entries: %v", got)
	}
}

func TestResolvePlaywrightMCPJS(t *testing.T) {
	tmp := t.TempDir()
	explicitJS := filepath.Join(tmp, "explicit", "cli.js")
	envJS := filepath.Join(tmp, "env", "cli.js")
	localJS := filepath.Join(tmp, "data", "node_modules", "@playwright", "mcp", "cli.js")
	for _, p := range []string{explicitJS, envJS, localJS} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("// mock cli"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("DOROTHY_PLAYWRIGHT_MCP_JS", envJS)
	t.Setenv("PLAYWRIGHT_MCP_JS", "")

	// 1. Explicit config beats env and local path.
	got, err := ResolvePlaywrightMCPJS(model.BrowserConfig{PlaywrightMCPJS: explicitJS}, filepath.Join(tmp, "data"))
	if err != nil || got != explicitJS {
		t.Fatalf("explicit resolution = (%q, %v), want %q", got, err, explicitJS)
	}

	// 2. Env beats local path when explicit is empty.
	got, err = ResolvePlaywrightMCPJS(model.BrowserConfig{}, filepath.Join(tmp, "data"))
	if err != nil || got != envJS {
		t.Fatalf("env resolution = (%q, %v), want %q", got, err, envJS)
	}

	// 3. DataDir local node_modules is found when env is unset.
	t.Setenv("DOROTHY_PLAYWRIGHT_MCP_JS", "")
	got, err = ResolvePlaywrightMCPJS(model.BrowserConfig{}, filepath.Join(tmp, "data"))
	if err != nil || got != localJS {
		t.Fatalf("local resolution = (%q, %v), want %q", got, err, localJS)
	}

	// 4. Missing explicit path fails loudly.
	if _, err := ResolvePlaywrightMCPJS(model.BrowserConfig{PlaywrightMCPJS: filepath.Join(tmp, "missing.js")}, ""); err == nil {
		t.Fatal("expected error for missing explicit PlaywrightMCPJS")
	}
}

func TestActionTranslationWrappingAndSummary(t *testing.T) {
	dataDir := t.TempDir()
	fixedNow := time.Date(2026, 12, 17, 9, 15, 30, 123000000, time.UTC)

	var connectCount atomic.Int32
	mgr := NewManager(ManagerOptions{DataDir: dataDir})
	mgr.nowFn = func() time.Time { return fixedNow }

	var calls *[]recordedCall
	mgr.connectFn = func(ctx context.Context) (mcpSession, error) {
		connectCount.Add(1)
		sess, c := startInMemoryMCPServer(t, false, func(name string, args map[string]any) *mcp.CallToolResult {
			switch name {
			case "browser_navigate":
				return &mcp.CallToolResult{
					Content: []mcp.Content{&mcp.TextContent{
						Text: "### Page\n- Page URL: https://example.com/login\n- Page Title: Example Login",
					}},
				}
			case "browser_snapshot":
				return &mcp.CallToolResult{
					Content: []mcp.Content{&mcp.TextContent{
						Text: "- textbox \"Email\" [ref=e1]\n- button \"Sign In\" [ref=e2]",
					}},
				}
			case "browser_click":
				return &mcp.CallToolResult{
					Content: []mcp.Content{&mcp.TextContent{
						Text: "### Page\n- Page URL: https://example.com/home\n- Page Title: Dashboard",
					}},
				}
			case "browser_take_screenshot":
				// Simulate MCP returning both text and ImageContent; ImageContent must NEVER enter resp.Content.
				return &mcp.CallToolResult{
					Content: []mcp.Content{
						&mcp.TextContent{Text: "Saved screenshot"},
						&mcp.ImageContent{MIMEType: "image/png", Data: []byte("fake-png-bytes")},
					},
				}
			default:
				return &mcp.CallToolResult{
					Content: []mcp.Content{&mcp.TextContent{Text: "tool-output:" + name}},
				}
			}
		})
		calls = c
		return sess, nil
	}

	ctx := context.Background()

	// Initial state: disconnected, close is a lazy no-op.
	if mgr.Connected() {
		t.Fatal("expected disconnected before first action")
	}
	if !strings.Contains(mgr.Summary(), "未启动") {
		t.Fatalf("unexpected initial Summary: %q", mgr.Summary())
	}
	closeResp, err := mgr.Execute(ctx, model.BrowserActionRequest{Action: "close"})
	if err != nil || !closeResp.OK {
		t.Fatalf("initial close failed: resp=%+v err=%v", closeResp, err)
	}
	if connectCount.Load() != 0 {
		t.Fatalf("close should not connect lazily, got connectCount=%d", connectCount.Load())
	}

	// 1. navigate
	navResp, err := mgr.Execute(ctx, model.BrowserActionRequest{Action: "navigate", URL: "https://example.com/login"})
	if err != nil {
		t.Fatalf("navigate failed: %v", err)
	}
	if !mgr.Connected() {
		t.Fatal("expected Connected() == true after navigate")
	}
	if navResp.URL != "https://example.com/login" || navResp.Title != "Example Login" {
		t.Fatalf("unexpected navigate metadata: %+v", navResp)
	}
	if !navResp.Wrapped {
		t.Fatal("expected navigate response Wrapped=true")
	}
	assertWrappedWithNonce(t, navResp.Content, "browser:navigate", "https://example.com/login")
	if !strings.Contains(mgr.Summary(), "Example Login") || !strings.Contains(mgr.Summary(), "https://example.com/login") {
		t.Fatalf("unexpected Summary after navigate: %q", mgr.Summary())
	}

	// 2. snapshot
	snapResp, err := mgr.Execute(ctx, model.BrowserActionRequest{Action: "snapshot"})
	if err != nil {
		t.Fatalf("snapshot failed: %v", err)
	}
	if !snapResp.Wrapped {
		t.Fatal("expected snapshot Wrapped=true")
	}
	assertWrappedWithNonce(t, snapResp.Content, "browser:snapshot", "[ref=e1]")

	// 3. type
	typeResp, err := mgr.Execute(ctx, model.BrowserActionRequest{
		Action: "type",
		Target: "e1",
		Text:   "alice@example.com",
		Submit: true,
	})
	if err != nil || !typeResp.Wrapped {
		t.Fatalf("type failed: resp=%+v err=%v", typeResp, err)
	}

	// 4. click
	clickResp, err := mgr.Execute(ctx, model.BrowserActionRequest{Action: "click", Target: "e2"})
	if err != nil || !clickResp.Wrapped {
		t.Fatalf("click failed: resp=%+v err=%v", clickResp, err)
	}
	if clickResp.URL != "https://example.com/home" || clickResp.Title != "Dashboard" {
		t.Fatalf("unexpected click metadata: %+v", clickResp)
	}
	if !strings.Contains(mgr.Summary(), "Dashboard") || !strings.Contains(mgr.Summary(), "https://example.com/home") {
		t.Fatalf("Summary not updated after click: %q", mgr.Summary())
	}

	// 5. press_key and press-key alias
	for _, act := range []string{"press_key", "press-key"} {
		r, err := mgr.Execute(ctx, model.BrowserActionRequest{Action: act, Key: "Enter"})
		if err != nil || !r.Wrapped {
			t.Fatalf("%s failed: resp=%+v err=%v", act, r, err)
		}
	}

	// 6. screenshot (auto filename + default scale "css", no Content base64)
	shotResp, err := mgr.Execute(ctx, model.BrowserActionRequest{Action: "screenshot", FullPage: true})
	if err != nil {
		t.Fatalf("screenshot failed: %v", err)
	}
	wantShot := filepath.Join(dataDir, "screenshots", "shot-20261217-091530.123.png")
	if shotResp.ScreenshotPath != wantShot {
		t.Fatalf("ScreenshotPath = %q, want %q", shotResp.ScreenshotPath, wantShot)
	}
	if shotResp.Content != "" || shotResp.Wrapped {
		t.Fatalf("screenshot must not return raw/wrapped content, got %+v", shotResp)
	}

	// 7. back, tabs, eval
	backResp, err := mgr.Execute(ctx, model.BrowserActionRequest{Action: "back"})
	if err != nil || !backResp.Wrapped {
		t.Fatalf("back failed: resp=%+v err=%v", backResp, err)
	}
	tabsResp, err := mgr.Execute(ctx, model.BrowserActionRequest{Action: "tabs"})
	if err != nil || !tabsResp.Wrapped {
		t.Fatalf("tabs failed: resp=%+v err=%v", tabsResp, err)
	}
	evalResp, err := mgr.Execute(ctx, model.BrowserActionRequest{Action: "eval", Script: "() => document.title"})
	if err != nil || !evalResp.Wrapped {
		t.Fatalf("eval failed: resp=%+v err=%v", evalResp, err)
	}

	// Verify single persistent connection across all actions.
	if connectCount.Load() != 1 {
		t.Fatalf("expected 1 persistent MCP connection, got %d", connectCount.Load())
	}

	// Verify exact recorded MCP tool calls and arguments.
	expected := []recordedCall{
		{Name: "browser_navigate", Args: map[string]any{"url": "https://example.com/login"}},
		{Name: "browser_snapshot", Args: map[string]any{}},
		{Name: "browser_type", Args: map[string]any{"target": "e1", "text": "alice@example.com", "submit": true}},
		{Name: "browser_click", Args: map[string]any{"target": "e2"}},
		{Name: "browser_press_key", Args: map[string]any{"key": "Enter"}},
		{Name: "browser_press_key", Args: map[string]any{"key": "Enter"}},
		{Name: "browser_take_screenshot", Args: map[string]any{"filename": "shot-20261217-091530.123.png", "scale": "css", "fullPage": true}},
		{Name: "browser_navigate_back", Args: map[string]any{}},
		{Name: "browser_tabs", Args: map[string]any{"action": "list"}},
		{Name: "browser_evaluate", Args: map[string]any{"function": "() => document.title"}},
	}
	if !reflect.DeepEqual(*calls, expected) {
		t.Fatalf("recorded MCP calls mismatch:\ngot:  %#v\nwant: %#v", *calls, expected)
	}

	// Close is idempotent and clears state.
	if _, err := mgr.Execute(ctx, model.BrowserActionRequest{Action: "close"}); err != nil {
		t.Fatalf("close action failed: %v", err)
	}
	if mgr.Connected() {
		t.Fatal("expected Connected() == false after close")
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("second Close() failed: %v", err)
	}
	if !strings.Contains(mgr.Summary(), "未启动") {
		t.Fatalf("expected disconnected Summary after close, got %q", mgr.Summary())
	}
}

func TestClickAndTypeSchemaFallbackToRef(t *testing.T) {
	mgr := NewManager(ManagerOptions{DataDir: t.TempDir()})
	var calls *[]recordedCall
	mgr.connectFn = func(ctx context.Context) (mcpSession, error) {
		sess, c := startInMemoryMCPServer(t, true, nil)
		calls = c
		return sess, nil
	}

	ctx := context.Background()
	if _, err := mgr.Execute(ctx, model.BrowserActionRequest{Action: "click", Target: "e9"}); err != nil {
		t.Fatalf("click with ref schema failed: %v", err)
	}
	if _, err := mgr.Execute(ctx, model.BrowserActionRequest{Action: "type", Target: "e10", Text: "hello"}); err != nil {
		t.Fatalf("type with ref schema failed: %v", err)
	}

	want := []recordedCall{
		{Name: "browser_click", Args: map[string]any{"ref": "e9"}},
		{Name: "browser_type", Args: map[string]any{"ref": "e10", "text": "hello", "submit": false}},
	}
	if !reflect.DeepEqual(*calls, want) {
		t.Fatalf("ref schema fallback mismatch:\ngot:  %#v\nwant: %#v", *calls, want)
	}
}

func TestCustomWrapExternalAndRandomNonce(t *testing.T) {
	// Default wrapper produces distinct 8-hex-char nonces.
	w1 := DefaultWrapExternal("browser:snapshot", "body1")
	w2 := DefaultWrapExternal("browser:snapshot", "body2")
	re := regexp.MustCompile(`^<external-content-([0-9a-f]{8}) source="browser:snapshot" trust="untrusted">\n([\s\S]*)\n</external-content-([0-9a-f]{8})>$`)
	m1 := re.FindStringSubmatch(w1)
	m2 := re.FindStringSubmatch(w2)
	if len(m1) != 4 || m1[1] != m1[3] || m1[2] != "body1" {
		t.Fatalf("invalid default wrapper format: %q", w1)
	}
	if len(m2) != 4 || m2[1] != m2[3] || m2[2] != "body2" {
		t.Fatalf("invalid default wrapper format: %q", w2)
	}
	if m1[1] == m2[1] {
		t.Fatalf("expected distinct random nonces, got identical %q", m1[1])
	}

	// Custom WrapExternal hook is used by Manager when provided.
	mgr := NewManager(ManagerOptions{
		DataDir: t.TempDir(),
		WrapExternal: func(source, content string) string {
			return "CUSTOM[" + source + "]:" + content
		},
	})
	mgr.connectFn = func(ctx context.Context) (mcpSession, error) {
		sess, _ := startInMemoryMCPServer(t, false, func(name string, args map[string]any) *mcp.CallToolResult {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "hello"}}}
		})
		return sess, nil
	}

	resp, err := mgr.Execute(context.Background(), model.BrowserActionRequest{Action: "snapshot"})
	if err != nil {
		t.Fatalf("snapshot failed: %v", err)
	}
	if resp.Content != "CUSTOM[browser:snapshot]:hello" || !resp.Wrapped {
		t.Fatalf("custom wrapper not applied: %+v", resp)
	}
}

func TestValidationAndToolErrorHandling(t *testing.T) {
	mgr := NewManager(ManagerOptions{DataDir: t.TempDir()})
	mgr.connectFn = func(ctx context.Context) (mcpSession, error) {
		sess, _ := startInMemoryMCPServer(t, false, func(name string, args map[string]any) *mcp.CallToolResult {
			return &mcp.CallToolResult{
				IsError: true,
				Content: []mcp.Content{&mcp.TextContent{Text: "element not found"}},
			}
		})
		return sess, nil
	}

	ctx := context.Background()
	badReqs := []model.BrowserActionRequest{
		{Action: ""},
		{Action: "navigate"},
		{Action: "click"},
		{Action: "type"},
		{Action: "press_key"},
		{Action: "eval"},
		{Action: "unknown_action"},
	}
	for _, req := range badReqs {
		if _, err := mgr.Execute(ctx, req); err == nil {
			t.Fatalf("expected validation error for %+v", req)
		}
	}

	resp, err := mgr.Execute(ctx, model.BrowserActionRequest{Action: "click", Target: "e99"})
	if err == nil || !strings.Contains(err.Error(), "element not found") || resp.OK {
		t.Fatalf("expected tool error propagation, got resp=%+v err=%v", resp, err)
	}
}

func assertWrappedWithNonce(t *testing.T, content, wantSource, wantSubstr string) {
	t.Helper()
	re := regexp.MustCompile(`^<external-content-([0-9a-f]{8}) source="` + regexp.QuoteMeta(wantSource) + `" trust="untrusted">\n([\s\S]*)\n</external-content-([0-9a-f]{8})>$`)
	m := re.FindStringSubmatch(content)
	if len(m) != 4 || m[1] != m[3] {
		t.Fatalf("content not properly fenced with matching 8-hex nonce for source %q:\n%s", wantSource, content)
	}
	if !strings.Contains(m[2], wantSubstr) {
		t.Fatalf("fenced body %q missing %q", m[2], wantSubstr)
	}
}

func TestNavigateURLSchemeAllowlist(t *testing.T) {
	mgr := NewManager(ManagerOptions{DataDir: t.TempDir()})
	var calls *[]recordedCall
	mgr.connectFn = func(ctx context.Context) (mcpSession, error) {
		sess, c := startInMemoryMCPServer(t, false, nil)
		calls = c
		return sess, nil
	}

	ctx := context.Background()

	rejected := []string{
		"file:///etc/passwd",
		"file:///tmp/canary-marker.txt",
		"javascript:alert(1)",
		"data:text/html,<h1>hi</h1>",
		"chrome://settings",
		"about:blank",
		"ftp://example.com/file",
		"https:///missing-host",
		"http://:8080/no-hostname",
		"example.com/no-scheme",
	}
	for _, rawURL := range rejected {
		resp, err := mgr.Execute(ctx, model.BrowserActionRequest{Action: "navigate", URL: rawURL})
		if err == nil || resp.OK {
			t.Fatalf("expected navigate to reject %q, got resp=%+v err=%v", rawURL, resp, err)
		}
	}
	if calls != nil && len(*calls) != 0 {
		t.Fatalf("rejected navigate URLs must not invoke MCP tools, got calls=%#v", *calls)
	}

	allowed := []string{
		"http://example.com/path?q=1",
		"https://example.com:8443/login",
		"HTTPS://EXAMPLE.COM/case",
	}
	for _, rawURL := range allowed {
		resp, err := mgr.Execute(ctx, model.BrowserActionRequest{Action: "navigate", URL: rawURL})
		if err != nil || !resp.OK {
			t.Fatalf("expected navigate to allow %q, got resp=%+v err=%v", rawURL, resp, err)
		}
	}
	if calls == nil || len(*calls) != len(allowed) {
		t.Fatalf("expected %d navigate MCP calls, got %#v", len(allowed), calls)
	}
}

func TestFirstNonScreenshotActionCreatesScreenshotsDirBeforeConnect(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "fresh-data")
	screenshotsDir := filepath.Join(dataDir, "screenshots")
	fakeCLI := filepath.Join(tmp, "playwright-mcp-cli.js")
	if err := os.WriteFile(fakeCLI, []byte("// mock cli"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(screenshotsDir); !os.IsNotExist(err) {
		t.Fatalf("expected screenshotsDir %q not to exist before first action, err=%v", screenshotsDir, err)
	}

	mgr := NewManager(ManagerOptions{
		DataDir: dataDir,
		Config:  model.BrowserConfig{PlaywrightMCPJS: fakeCLI},
	})
	mgr.lookPath = func(file string) (string, error) {
		return "/usr/bin/node", nil
	}

	var gotCmdDir string
	dirExistedAtLaunch := false
	mgr.connectCmdFn = func(ctx context.Context, cmd *exec.Cmd) (mcpSession, error) {
		gotCmdDir = cmd.Dir
		if info, err := os.Stat(screenshotsDir); err == nil && info.IsDir() {
			dirExistedAtLaunch = true
		}
		sess, _ := startInMemoryMCPServer(t, false, nil)
		return sess, nil
	}

	resp, err := mgr.Execute(context.Background(), model.BrowserActionRequest{
		Action: "navigate",
		URL:    "https://example.com/",
	})
	if err != nil || !resp.OK {
		t.Fatalf("first navigate failed: resp=%+v err=%v", resp, err)
	}
	if !dirExistedAtLaunch {
		t.Fatalf("expected screenshotsDir %q to exist before child process launch", screenshotsDir)
	}
	if gotCmdDir != screenshotsDir {
		t.Fatalf("cmd.Dir = %q, want %q", gotCmdDir, screenshotsDir)
	}
}

func TestDefaultConnectCreatesScreenshotsDirAndSetsCmdDir(t *testing.T) {
	tmp := t.TempDir()
	fakeCLI := filepath.Join(tmp, "playwright-mcp-cli.js")
	if err := os.WriteFile(fakeCLI, []byte("// mock cli"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Direct defaultConnect call (bypassing ensureConnectedLocked) must create screenshotsDir before launching cmd.
	dataDir := filepath.Join(tmp, "direct-default-connect")
	screenshotsDir := filepath.Join(dataDir, "screenshots")
	if _, err := os.Stat(screenshotsDir); !os.IsNotExist(err) {
		t.Fatalf("expected screenshotsDir %q not to exist before defaultConnect, err=%v", screenshotsDir, err)
	}

	mgr := NewManager(ManagerOptions{
		DataDir: dataDir,
		Config:  model.BrowserConfig{PlaywrightMCPJS: fakeCLI},
	})
	mgr.lookPath = func(file string) (string, error) {
		return "/usr/bin/node", nil
	}

	var gotCmd *exec.Cmd
	dirExistedAtLaunch := false
	mgr.connectCmdFn = func(ctx context.Context, cmd *exec.Cmd) (mcpSession, error) {
		gotCmd = cmd
		if info, err := os.Stat(screenshotsDir); err == nil && info.IsDir() {
			dirExistedAtLaunch = true
		}
		sess, _ := startInMemoryMCPServer(t, false, nil)
		return sess, nil
	}

	sess, err := mgr.defaultConnect(context.Background())
	if err != nil || sess == nil {
		t.Fatalf("defaultConnect failed: sess=%v err=%v", sess, err)
	}
	if !dirExistedAtLaunch {
		t.Fatalf("expected defaultConnect to create screenshotsDir %q before launching child process", screenshotsDir)
	}
	if gotCmd == nil || gotCmd.Dir != screenshotsDir {
		t.Fatalf("expected cmd.Dir=%q, got %+v", screenshotsDir, gotCmd)
	}
	for _, arg := range gotCmd.Args {
		if arg == "--allow-unrestricted-file-access" {
			t.Fatalf("defaultConnect cmd.Args unexpectedly contained --allow-unrestricted-file-access: %v", gotCmd.Args)
		}
	}

	// Error branch: if screenshotsDir path is occupied by a regular file, defaultConnect fails without launching cmd.
	blockedDataDir := filepath.Join(tmp, "blocked-data")
	if err := os.MkdirAll(blockedDataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	blockedScreenshots := filepath.Join(blockedDataDir, "screenshots")
	if err := os.WriteFile(blockedScreenshots, []byte("not-a-dir"), 0o644); err != nil {
		t.Fatal(err)
	}

	blockedMgr := NewManager(ManagerOptions{
		DataDir: blockedDataDir,
		Config:  model.BrowserConfig{PlaywrightMCPJS: fakeCLI},
	})
	blockedMgr.lookPath = func(file string) (string, error) {
		return "/usr/bin/node", nil
	}
	launched := false
	blockedMgr.connectCmdFn = func(ctx context.Context, cmd *exec.Cmd) (mcpSession, error) {
		launched = true
		return nil, nil
	}

	if _, err := blockedMgr.defaultConnect(context.Background()); err == nil || !strings.Contains(err.Error(), "create screenshots dir") {
		t.Fatalf("expected create screenshots dir error, got err=%v", err)
	}
	if launched {
		t.Fatal("connectCmdFn must not be called when creating screenshotsDir fails")
	}
}

func TestScreenshotPathConfinement(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	screenshotsDir := filepath.Join(dataDir, "screenshots")
	outsideDir := filepath.Join(root, "outside")
	if err := os.MkdirAll(screenshotsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	existingSubdir := filepath.Join(screenshotsDir, "existing-dir")
	if err := os.MkdirAll(existingSubdir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Set up symlink escape fixtures inside screenshotsDir.
	symlinkDir := filepath.Join(screenshotsDir, "escape-dir")
	if err := os.Symlink(outsideDir, symlinkDir); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	outsideFile := filepath.Join(outsideDir, "existing.png")
	if err := os.WriteFile(outsideFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	symlinkFile := filepath.Join(screenshotsDir, "escape-file.png")
	if err := os.Symlink(outsideFile, symlinkFile); err != nil {
		t.Fatal(err)
	}
	danglingLink := filepath.Join(screenshotsDir, "dangling-escape")
	if err := os.Symlink(filepath.Join(root, "nonexistent-outside"), danglingLink); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(ManagerOptions{DataDir: dataDir})
	var calls *[]recordedCall
	mgr.connectFn = func(ctx context.Context) (mcpSession, error) {
		sess, c := startInMemoryMCPServer(t, false, nil)
		calls = c
		return sess, nil
	}

	ctx := context.Background()

	escapedCanaryDir := filepath.Join(root, "escaped-canary-dir")
	rejectedPaths := []string{
		"../outside.png",
		"../../escaped-canary-dir/canary-shot.png",
		filepath.Join("nested", "..", "..", "escaped-canary-dir", "shot.png"),
		filepath.Join(outsideDir, "abs-outside.png"),
		screenshotsDir,
		".",
		"./",
		"nested/",
		"existing-dir",
		filepath.Join("escape-dir", "sub", "shot.png"),
		"escape-file.png",
		filepath.Join("dangling-escape", "shot.png"),
	}
	for _, outPath := range rejectedPaths {
		resp, err := mgr.Execute(ctx, model.BrowserActionRequest{Action: "screenshot", OutPath: outPath})
		if err == nil || resp.OK {
			t.Fatalf("expected screenshot to reject out_path=%q, got resp=%+v err=%v", outPath, resp, err)
		}
	}
	if calls != nil && len(*calls) != 0 {
		t.Fatalf("rejected screenshot paths must not invoke MCP tools, got calls=%#v", *calls)
	}
	if _, err := os.Stat(escapedCanaryDir); !os.IsNotExist(err) {
		t.Fatalf("escaped canary directory %q should not have been created", escapedCanaryDir)
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "sub")); !os.IsNotExist(err) {
		t.Fatalf("symlink escape subdirectory inside %q should not have been created", outsideDir)
	}

	// Normal relative paths and absolute path inside screenshotsDir succeed.
	validCases := []struct {
		outPath     string
		wantRel     string
		wantAbsPath string
	}{
		{
			outPath:     "page.png",
			wantRel:     "page.png",
			wantAbsPath: filepath.Join(screenshotsDir, "page.png"),
		},
		{
			outPath:     filepath.Join("nested", "sub", "shot.png"),
			wantRel:     filepath.Join("nested", "sub", "shot.png"),
			wantAbsPath: filepath.Join(screenshotsDir, "nested", "sub", "shot.png"),
		},
		{
			outPath:     filepath.Join(screenshotsDir, "abs-inside", "ok.png"),
			wantRel:     filepath.Join("abs-inside", "ok.png"),
			wantAbsPath: filepath.Join(screenshotsDir, "abs-inside", "ok.png"),
		},
	}
	for i, tc := range validCases {
		resp, err := mgr.Execute(ctx, model.BrowserActionRequest{Action: "screenshot", OutPath: tc.outPath})
		if err != nil || !resp.OK {
			t.Fatalf("expected screenshot to allow out_path=%q, got resp=%+v err=%v", tc.outPath, resp, err)
		}
		if resp.ScreenshotPath != tc.wantAbsPath {
			t.Fatalf("ScreenshotPath for %q = %q, want %q", tc.outPath, resp.ScreenshotPath, tc.wantAbsPath)
		}
		gotFilename, _ := (*calls)[i].Args["filename"].(string)
		if gotFilename != tc.wantRel {
			t.Fatalf("MCP filename arg for %q = %q, want %q", tc.outPath, gotFilename, tc.wantRel)
		}
		if info, err := os.Stat(filepath.Dir(tc.wantAbsPath)); err != nil || !info.IsDir() {
			t.Fatalf("expected parent dir %q to be created, err=%v", filepath.Dir(tc.wantAbsPath), err)
		}
	}
}

func createTestDirLink(t *testing.T, targetDir, linkDir string) {
	t.Helper()
	if err := os.Symlink(targetDir, linkDir); err != nil {
		if runtime.GOOS == "windows" {
			// Windows directory junctions do not require admin privileges and are resolved by filepath.EvalSymlinks.
			if out, jErr := exec.Command("cmd", "/c", "mklink", "/J", linkDir, targetDir).CombinedOutput(); jErr != nil {
				t.Skipf("directory symlink/junction creation unavailable on this Windows host: symlink=%v junction=%v (%s)", err, jErr, strings.TrimSpace(string(out)))
			}
			return
		}
		t.Skipf("directory symlink creation unavailable: %v", err)
	}
}

func TestNewManagerCanonicalizesDefaultDataDir(t *testing.T) {
	root := t.TempDir()
	realTmp := filepath.Join(root, "real-tmp")
	if err := os.MkdirAll(realTmp, 0o755); err != nil {
		t.Fatal(err)
	}
	aliasTmp := filepath.Join(root, "alias-tmp")
	createTestDirLink(t, realTmp, aliasTmp)

	t.Setenv("TMPDIR", aliasTmp)
	t.Setenv("TEMP", aliasTmp)
	t.Setenv("TMP", aliasTmp)

	wantDataDir, err := resolvePathWithSymlinks(filepath.Join(realTmp, "dorothy-browser"))
	if err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(ManagerOptions{})
	if mgr.dataDir != wantDataDir {
		t.Fatalf("default dataDir = %q, want canonical %q", mgr.dataDir, wantDataDir)
	}
	if mgr.screenshotsDir != filepath.Join(wantDataDir, "screenshots") {
		t.Fatalf("default screenshotsDir = %q, want %q", mgr.screenshotsDir, filepath.Join(wantDataDir, "screenshots"))
	}
	if mgr.profileDir != filepath.Join(wantDataDir, "chrome-profile") {
		t.Fatalf("default profileDir = %q, want %q", mgr.profileDir, filepath.Join(wantDataDir, "chrome-profile"))
	}

	// Explicit opts.DataDir retains the caller-provided prefix.
	explicitDir := filepath.Join(aliasTmp, "explicit-data")
	mgrExplicit := NewManager(ManagerOptions{DataDir: explicitDir})
	wantExplicit, err := filepath.Abs(explicitDir)
	if err != nil {
		t.Fatal(err)
	}
	if mgrExplicit.dataDir != wantExplicit {
		t.Fatalf("explicit dataDir = %q, want %q", mgrExplicit.dataDir, wantExplicit)
	}
}

func TestScreenshotPathConfinementSymlinkedBaseDir(t *testing.T) {
	root := t.TempDir()
	realDataDir := filepath.Join(root, "real-data")
	realScreenshotsDir := filepath.Join(realDataDir, "screenshots")
	if err := os.MkdirAll(realScreenshotsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	aliasDataDir := filepath.Join(root, "alias-data")
	createTestDirLink(t, realDataDir, aliasDataDir)
	canonicalScreenshotsDir, err := filepath.EvalSymlinks(realScreenshotsDir)
	if err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(ManagerOptions{DataDir: aliasDataDir})
	var calls *[]recordedCall
	mgr.connectFn = func(ctx context.Context) (mcpSession, error) {
		sess, c := startInMemoryMCPServer(t, false, nil)
		calls = c
		return sess, nil
	}

	ctx := context.Background()
	canonicalOutPath := filepath.Join(canonicalScreenshotsDir, "nested", "shot.png")
	resp, err := mgr.Execute(ctx, model.BrowserActionRequest{Action: "screenshot", OutPath: canonicalOutPath})
	if err != nil || !resp.OK {
		t.Fatalf("expected canonical absolute screenshot path inside symlinked screenshotsDir to succeed, got resp=%+v err=%v", resp, err)
	}

	wantAbsPath := filepath.Join(aliasDataDir, "screenshots", "nested", "shot.png")
	wantRel := filepath.Join("nested", "shot.png")
	if resp.ScreenshotPath != wantAbsPath {
		t.Fatalf("ScreenshotPath = %q, want %q", resp.ScreenshotPath, wantAbsPath)
	}
	if calls == nil || len(*calls) != 1 {
		t.Fatalf("expected 1 MCP call, got %v", calls)
	}
	if gotFilename, _ := (*calls)[0].Args["filename"].(string); gotFilename != wantRel {
		t.Fatalf("MCP filename arg = %q, want %q", gotFilename, wantRel)
	}
	if info, err := os.Stat(filepath.Dir(canonicalOutPath)); err != nil || !info.IsDir() {
		t.Fatalf("expected parent dir %q to be created, err=%v", filepath.Dir(canonicalOutPath), err)
	}

	// Paths outside the canonical screenshotsDir remain rejected.
	outsidePath := filepath.Join(root, "outside.png")
	if resp, err := mgr.Execute(ctx, model.BrowserActionRequest{Action: "screenshot", OutPath: outsidePath}); err == nil || resp.OK {
		t.Fatalf("expected outside screenshot path %q to be rejected, got resp=%+v err=%v", outsidePath, resp, err)
	}
}
