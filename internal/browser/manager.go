// Package browser manages a core-hosted Playwright MCP server and isolated
// persistent Chrome profile for Dorothy (D33, D36, D41, D43).
package browser

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"dorothy/internal/model"
	"dorothy/internal/persona"
	"dorothy/internal/proctree"
	"dorothy/internal/proctree/mcptransport"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// BrowserController defines the browser automation surface consumed by Dorothy Core.
type BrowserController interface {
	Execute(ctx context.Context, req model.BrowserActionRequest) (model.BrowserActionResponse, error)
	Connected() bool
	Summary() string
	Close() error
}

// ManagerOptions configures a Manager instance.
type ManagerOptions struct {
	DataDir      string
	Config       model.BrowserConfig
	WrapExternal func(source, content string) string
	Stderr       io.Writer
}

type mcpSession interface {
	CallTool(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error)
	ListTools(ctx context.Context, params *mcp.ListToolsParams) (*mcp.ListToolsResult, error)
	Close() error
}

type managedBrowserSession struct {
	mcpSession
	transport *mcptransport.CommandTransport
}

func (s *managedBrowserSession) Close() error {
	closeErr := s.mcpSession.Close()
	killErr := s.transport.Kill()
	if closeErr != nil {
		return closeErr
	}
	return killErr
}

type toolSchemaInfo struct {
	properties map[string]bool
	required   map[string]bool
}

type toolCallSpec struct {
	ToolName       string
	Arguments      map[string]any
	WrapOutput     bool
	ScreenshotPath string
}

// Manager hosts a single persistent Playwright MCP session across ACP segment rotations.
type Manager struct {
	dataDir        string
	profileDir     string
	screenshotsDir string
	cfg            model.BrowserConfig
	wrapExternal   func(source, content string) string
	stderr         io.Writer

	// Hooks for deterministic testing.
	connectFn    func(ctx context.Context) (mcpSession, error)
	connectCmdFn func(ctx context.Context, cmd *exec.Cmd) (mcpSession, error)
	lookPath     func(file string) (string, error)
	findChrome   func() string
	nowFn        func() time.Time

	opMu        sync.Mutex
	session     mcpSession
	toolSchemas map[string]toolSchemaInfo

	stateMu   sync.RWMutex
	connected bool
	lastURL   string
	lastTitle string
	boundary  browserBoundaryState
}

var _ BrowserController = (*Manager)(nil)

// NewManager creates a lazy-starting Playwright MCP browser manager.
func NewManager(opts ManagerOptions) *Manager {
	dataDir := strings.TrimSpace(opts.DataDir)
	if dataDir == "" {
		dataDir = filepath.Join(os.TempDir(), "dorothy-browser")
	} else {
		dataDir = filepath.Clean(dataDir)
	}
	if abs, err := filepath.Abs(dataDir); err == nil {
		dataDir = abs
	}

	wrap := opts.WrapExternal
	if wrap == nil {
		wrap = DefaultWrapExternal
	}

	nowFn := time.Now
	m := &Manager{
		dataDir:        dataDir,
		profileDir:     filepath.Join(dataDir, "chrome-profile"),
		screenshotsDir: filepath.Join(dataDir, "screenshots"),
		cfg:            opts.Config,
		wrapExternal:   wrap,
		stderr:         opts.Stderr,
		lookPath:       exec.LookPath,
		findChrome:     FindSystemChrome,
		nowFn:          nowFn,
		boundary:       newBrowserBoundaryState(nowFn()),
	}
	m.connectFn = m.defaultConnect
	m.connectCmdFn = func(ctx context.Context, cmd *exec.Cmd) (mcpSession, error) {
		client := mcp.NewClient(&mcp.Implementation{Name: "dorothy-browser", Version: "1.0.0"}, nil)
		transport := &mcptransport.CommandTransport{Command: cmd}
		sess, err := client.Connect(ctx, transport, nil)
		if err != nil {
			_ = transport.Kill()
			return nil, fmt.Errorf("connect playwright mcp: %w", err)
		}
		return &managedBrowserSession{
			mcpSession: sess,
			transport:  transport,
		}, nil
	}
	return m
}

// DefaultWrapExternal wraps untrusted external text with a cryptographically random
// 8-hex-char nonce tag via persona.WrapExternalContent (D41 fail-closed).
func DefaultWrapExternal(source, content string) string {
	return persona.WrapExternalContent(source, content)
}

// Connected reports whether a Playwright MCP session is currently active.
func (m *Manager) Connected() bool {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	return m.connected
}

// Summary returns a concise browser status summary for Dorothy's Present state snapshot.
func (m *Manager) Summary() string {
	m.stateMu.RLock()
	connected := m.connected
	url := m.lastURL
	title := m.lastTitle
	m.stateMu.RUnlock()

	if !connected {
		return "浏览器未启动"
	}
	if url == "" && title == "" {
		return "浏览器已启动（暂无打开页面）"
	}
	if title != "" && url != "" {
		return fmt.Sprintf("浏览器已打开：%s (%s)", title, url)
	}
	if url != "" {
		return fmt.Sprintf("浏览器已打开：%s", url)
	}
	return fmt.Sprintf("浏览器已打开：%s", title)
}

// Close closes the active Playwright MCP session and clears connection state.
// Calling Close when disconnected is a no-op and returns nil.
func (m *Manager) Close() error {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	return m.closeLocked()
}

func (m *Manager) closeLocked() error {
	var closeErr error
	if m.session != nil {
		closeErr = m.session.Close()
		m.session = nil
	}
	m.toolSchemas = nil

	m.stateMu.Lock()
	m.connected = false
	m.lastURL = ""
	m.lastTitle = ""
	m.stateMu.Unlock()

	return closeErr
}

// Execute runs a browser action, lazily launching Playwright MCP on first non-close action.
func (m *Manager) Execute(ctx context.Context, req model.BrowserActionRequest) (model.BrowserActionResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	if action == "" {
		return model.BrowserActionResponse{}, errors.New("browser action is required")
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	tabSnap, reqID, failResp, preErr := m.precheckBoundaryAction(action, req)
	if preErr != nil {
		return failResp, preErr
	}
	rollbackInFlight := func() {
		if reqID == "" {
			return
		}
		m.stateMu.Lock()
		if rec := m.boundary.sideEffects[reqID]; rec != nil && rec.Status == SideEffectInFlight {
			delete(m.boundary.sideEffects, reqID)
		}
		m.stateMu.Unlock()
	}

	if action == "close" {
		if err := m.closeLocked(); err != nil {
			m.recordSideEffectOutcome(reqID, tabSnap.TabID, SideEffectFailed, err.Error())
			return model.BrowserActionResponse{
				OK:             false,
				Action:         "close",
				TabID:          tabSnap.TabID,
				Controller:     string(tabSnap.Controller),
				ControlVersion: tabSnap.ControlVersion,
			}, fmt.Errorf("close browser session: %w", err)
		}
		updatedTab := m.recordSideEffectOutcome(reqID, tabSnap.TabID, SideEffectConfirmed, "")
		return model.BrowserActionResponse{
			OK:             true,
			Action:         "close",
			TabID:          updatedTab.TabID,
			Controller:     string(updatedTab.Controller),
			ControlVersion: updatedTab.ControlVersion,
			NavEpoch:       updatedTab.NavEpoch,
		}, nil
	}

	sess, err := m.ensureConnectedLocked(ctx)
	if err != nil {
		rollbackInFlight()
		return model.BrowserActionResponse{
			OK:             false,
			Action:         action,
			TabID:          tabSnap.TabID,
			Origin:         tabSnap.Origin,
			Controller:     string(tabSnap.Controller),
			ControlVersion: tabSnap.ControlVersion,
			NavEpoch:       tabSnap.NavEpoch,
		}, err
	}

	spec, err := buildToolCall(req, action, m.screenshotsDir, m.toolSchemas, m.nowFn())
	if err != nil {
		rollbackInFlight()
		return model.BrowserActionResponse{
			OK:             false,
			Action:         action,
			TabID:          tabSnap.TabID,
			Origin:         tabSnap.Origin,
			Controller:     string(tabSnap.Controller),
			ControlVersion: tabSnap.ControlVersion,
			NavEpoch:       tabSnap.NavEpoch,
		}, err
	}

	if spec.ScreenshotPath != "" {
		if err := ensureConfinedScreenshotDir(m.screenshotsDir, spec.ScreenshotPath); err != nil {
			rollbackInFlight()
			return model.BrowserActionResponse{
				OK:             false,
				Action:         action,
				TabID:          tabSnap.TabID,
				Origin:         tabSnap.Origin,
				Controller:     string(tabSnap.Controller),
				ControlVersion: tabSnap.ControlVersion,
				NavEpoch:       tabSnap.NavEpoch,
			}, err
		}
	}

	// Re-check all boundary invariants immediately prior to wire dispatch in case master took over,
	// switched tabs, navigated cross-origin, or unbound the side view while Playwright was connecting (V4-04).
	if lateResp, lateErr := m.recheckBoundaryBeforeDispatch(action, req, tabSnap); lateErr != nil {
		rollbackInFlight()
		return lateResp, lateErr
	}

	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      spec.ToolName,
		Arguments: spec.Arguments,
	})
	if err != nil {
		connErr := isConnectionError(err)
		uncertainErr := errors.Is(err, context.DeadlineExceeded) ||
			errors.Is(err, context.Canceled) ||
			errors.Is(ctx.Err(), context.DeadlineExceeded) ||
			errors.Is(ctx.Err(), context.Canceled)
		if connErr {
			_ = m.closeLocked()
		}
		if isMutatingBrowserAction(action) && (connErr || uncertainErr) {
			updatedTab := m.recordSideEffectOutcome(reqID, tabSnap.TabID, SideEffectOutcomeUnknown, err.Error())
			return model.BrowserActionResponse{
				OK:             false,
				Action:         action,
				URL:            updatedTab.URL,
				Title:          updatedTab.Title,
				TabID:          updatedTab.TabID,
				Origin:         updatedTab.Origin,
				Controller:     string(updatedTab.Controller),
				ControlVersion: updatedTab.ControlVersion,
				NavEpoch:       updatedTab.NavEpoch,
				OutcomeUnknown: true,
				NeedsReadback:  true,
				ErrorCode:      "outcome_unknown_needs_readback",
			}, fmt.Errorf("%w: call %s: %v", ErrActionOutcomeUnknown, spec.ToolName, err)
		}
		if isMutatingBrowserAction(action) {
			m.recordSideEffectOutcome(reqID, tabSnap.TabID, SideEffectFailed, err.Error())
		}
		return model.BrowserActionResponse{
			OK:             false,
			Action:         action,
			TabID:          tabSnap.TabID,
			Origin:         tabSnap.Origin,
			Controller:     string(tabSnap.Controller),
			ControlVersion: tabSnap.ControlVersion,
			NavEpoch:       tabSnap.NavEpoch,
		}, fmt.Errorf("call %s: %w", spec.ToolName, err)
	}

	rawText := extractTextContent(res)
	pageURL, pageTitle := parsePageMetadata(rawText)
	curURL, curTitle := m.updatePageState(pageURL, pageTitle)

	if res.IsError {
		msg := rawText
		if msg == "" {
			msg = "unknown tool error"
		}
		// Never clear PendingUnknownRequestID on a failed readback (verifier #112 item 2).
		updatedTab := tabSnap
		if isMutatingBrowserAction(action) {
			updatedTab = m.recordSideEffectOutcome(reqID, tabSnap.TabID, SideEffectFailed, msg)
		} else if cur, ok := m.ActiveTab(); ok {
			updatedTab = cur
		}
		return model.BrowserActionResponse{
			OK:             false,
			Action:         action,
			URL:            curURL,
			Title:          curTitle,
			TabID:          updatedTab.TabID,
			Origin:         updatedTab.Origin,
			Controller:     string(updatedTab.Controller),
			ControlVersion: updatedTab.ControlVersion,
			NavEpoch:       updatedTab.NavEpoch,
			NeedsReadback:  updatedTab.PendingUnknownRequestID != "",
			ErrorCode:      "tool_error",
		}, fmt.Errorf("%s failed: %s", spec.ToolName, msg)
	}

	updatedTab := m.syncTabStateFromOutput(action, rawText, pageURL, pageTitle)
	if isMutatingBrowserAction(action) {
		updatedTab = m.recordSideEffectOutcome(reqID, updatedTab.TabID, SideEffectConfirmed, "")
	}

	resp := model.BrowserActionResponse{
		OK:             true,
		Action:         action,
		URL:            curURL,
		Title:          curTitle,
		ScreenshotPath: spec.ScreenshotPath,
		TabID:          updatedTab.TabID,
		Origin:         updatedTab.Origin,
		Controller:     string(updatedTab.Controller),
		ControlVersion: updatedTab.ControlVersion,
		NavEpoch:       updatedTab.NavEpoch,
	}
	if spec.WrapOutput {
		resp.Content = m.wrapExternal("browser:"+action, rawText)
		resp.Wrapped = true
	}
	return resp, nil
}

func (m *Manager) ensureConnectedLocked(ctx context.Context) (mcpSession, error) {
	if m.session != nil {
		return m.session, nil
	}

	if err := os.MkdirAll(m.profileDir, 0o755); err != nil {
		return nil, fmt.Errorf("create chrome profile dir: %w", err)
	}
	if err := os.MkdirAll(m.screenshotsDir, 0o755); err != nil {
		return nil, fmt.Errorf("create screenshots dir: %w", err)
	}

	sess, err := m.connectFn(ctx)
	if err != nil {
		return nil, err
	}

	schemas := discoverToolSchemas(ctx, sess)
	m.session = sess
	m.toolSchemas = schemas

	m.stateMu.Lock()
	m.connected = true
	m.stateMu.Unlock()

	return sess, nil
}

func (m *Manager) defaultConnect(ctx context.Context) (mcpSession, error) {
	cliJS, err := ResolvePlaywrightMCPJS(m.cfg, m.dataDir)
	if err != nil {
		return nil, err
	}
	lookPath := m.lookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	nodeBin, err := lookPath("node")
	if err != nil {
		return nil, fmt.Errorf("node executable not found in PATH: %w", err)
	}

	chromePath := ""
	if m.cfg.PreferChrome && m.findChrome != nil {
		chromePath = m.findChrome()
	}

	if err := os.MkdirAll(m.screenshotsDir, 0o755); err != nil {
		return nil, fmt.Errorf("create screenshots dir: %w", err)
	}

	args := BuildLaunchArgs(cliJS, m.dataDir, m.cfg, chromePath)
	cmd := exec.Command(nodeBin, args...)
	cmd.Dir = m.screenshotsDir
	cmd.Env = model.WithoutLocalOwnerToken(buildCommandEnv(os.Environ(), m.cfg))
	proctree.ConfigureCmd(cmd)
	if m.stderr != nil {
		cmd.Stderr = m.stderr
	}

	return m.connectCmdFn(ctx, cmd)
}

// BuildLaunchArgs constructs the CLI arguments passed to `node <playwright-mcp-cli.js>`.
func BuildLaunchArgs(cliJS, dataDir string, cfg model.BrowserConfig, chromePath string) []string {
	args := []string{
		cliJS,
		"--user-data-dir", filepath.Join(dataDir, "chrome-profile"),
		"--output-dir", filepath.Join(dataDir, "screenshots"),
	}
	if cfg.PreferChrome && chromePath != "" {
		args = append(args, "--browser", "chrome")
	}
	if cfg.Headless {
		args = append(args, "--headless")
	}
	return args
}

func buildCommandEnv(baseEnv []string, cfg model.BrowserConfig) []string {
	browsersPath := strings.TrimSpace(cfg.BrowsersPath)
	if browsersPath == "" {
		browsersPath = strings.TrimSpace(os.Getenv("PLAYWRIGHT_BROWSERS_PATH"))
	}
	if browsersPath == "" {
		return baseEnv
	}

	out := make([]string, 0, len(baseEnv)+1)
	for _, entry := range baseEnv {
		if strings.HasPrefix(strings.ToUpper(entry), "PLAYWRIGHT_BROWSERS_PATH=") {
			continue
		}
		out = append(out, entry)
	}
	out = append(out, "PLAYWRIGHT_BROWSERS_PATH="+browsersPath)
	return out
}

// ResolvePlaywrightMCPJS locates `@playwright/mcp/cli.js` in priority order:
// 1. Explicit cfg.PlaywrightMCPJS
// 2. DOROTHY_PLAYWRIGHT_MCP_JS or PLAYWRIGHT_MCP_JS env vars
// 3. Known local paths and global npm root
func ResolvePlaywrightMCPJS(cfg model.BrowserConfig, dataDir string) (string, error) {
	if explicit := strings.TrimSpace(cfg.PlaywrightMCPJS); explicit != "" {
		cleaned := filepath.Clean(explicit)
		if isRegularFile(cleaned) {
			return absOrClean(cleaned), nil
		}
		return "", fmt.Errorf("configured playwright_mcp_js not found: %s", explicit)
	}

	for _, envName := range []string{"DOROTHY_PLAYWRIGHT_MCP_JS", "PLAYWRIGHT_MCP_JS"} {
		if val := strings.TrimSpace(os.Getenv(envName)); val != "" {
			cleaned := filepath.Clean(val)
			if isRegularFile(cleaned) {
				return absOrClean(cleaned), nil
			}
			return "", fmt.Errorf("env %s points to missing file: %s", envName, val)
		}
	}

	candidates := knownPlaywrightMCPPaths(dataDir)
	for _, candidate := range candidates {
		if isRegularFile(candidate) {
			return absOrClean(candidate), nil
		}
	}

	if globalRoot := discoverGlobalNPMRoot(); globalRoot != "" {
		p := filepath.Join(globalRoot, "@playwright", "mcp", "cli.js")
		if isRegularFile(p) {
			return absOrClean(p), nil
		}
		candidates = append(candidates, p)
	}

	return "", fmt.Errorf("playwright mcp cli.js not found; checked: %s", strings.Join(candidates, ", "))
}

func knownPlaywrightMCPPaths(dataDir string) []string {
	var paths []string
	if strings.TrimSpace(dataDir) != "" {
		paths = append(paths, filepath.Join(dataDir, "node_modules", "@playwright", "mcp", "cli.js"))
	}
	paths = append(paths, filepath.Join(".", "node_modules", "@playwright", "mcp", "cli.js"))

	if runtime.GOOS == "windows" {
		if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
			paths = append(paths, filepath.Join(appData, "npm", "node_modules", "@playwright", "mcp", "cli.js"))
		}
	}
	return paths
}

func discoverGlobalNPMRoot() string {
	npmBin, err := exec.LookPath("npm")
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, npmBin, "root", "-g")
	cmd.Env = model.WithoutLocalOwnerToken(os.Environ())
	cmd.Stdin = nil
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// FindSystemChrome searches standard installation paths for Google Chrome.
func FindSystemChrome() string {
	var candidates []string
	switch runtime.GOOS {
	case "windows":
		for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)", "LocalAppData"} {
			if base := strings.TrimSpace(os.Getenv(env)); base != "" {
				candidates = append(candidates, filepath.Join(base, "Google", "Chrome", "Application", "chrome.exe"))
			}
		}
		candidates = append(candidates,
			`C:\Program Files\Google\Chrome\Application\chrome.exe`,
			`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
		)
	case "darwin":
		candidates = append(candidates, "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome")
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			candidates = append(candidates, filepath.Join(home, "Applications", "Google Chrome.app", "Contents/MacOS", "Google Chrome"))
		}
	default:
		for _, bin := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser"} {
			if p, err := exec.LookPath(bin); err == nil && p != "" {
				return p
			}
		}
		candidates = append(candidates,
			"/usr/bin/google-chrome",
			"/usr/bin/google-chrome-stable",
			"/opt/google/chrome/google-chrome",
		)
	}

	for _, c := range candidates {
		if isRegularFile(c) {
			return c
		}
	}
	return ""
}

func discoverToolSchemas(ctx context.Context, sess mcpSession) map[string]toolSchemaInfo {
	schemas := make(map[string]toolSchemaInfo)
	listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	res, err := sess.ListTools(listCtx, nil)
	if err != nil || res == nil {
		return schemas
	}
	for _, t := range res.Tools {
		if t == nil {
			continue
		}
		schemas[t.Name] = parseToolSchema(t.InputSchema)
	}
	return schemas
}

func parseToolSchema(raw any) toolSchemaInfo {
	info := toolSchemaInfo{
		properties: make(map[string]bool),
		required:   make(map[string]bool),
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return info
	}
	if props, ok := m["properties"].(map[string]any); ok {
		for k := range props {
			info.properties[k] = true
		}
	}
	if reqs, ok := m["required"].([]any); ok {
		for _, r := range reqs {
			if s, ok := r.(string); ok {
				info.required[s] = true
			}
		}
	}
	return info
}

func resolveTargetField(schema toolSchemaInfo) string {
	if schema.properties["target"] {
		return "target"
	}
	if schema.properties["ref"] {
		return "ref"
	}
	return "target"
}

func buildToolCall(req model.BrowserActionRequest, action, screenshotsDir string, schemas map[string]toolSchemaInfo, now time.Time) (toolCallSpec, error) {
	switch action {
	case "navigate":
		navURL, err := validateNavigateURL(req.URL)
		if err != nil {
			return toolCallSpec{}, err
		}
		return toolCallSpec{
			ToolName:   "browser_navigate",
			Arguments:  map[string]any{"url": navURL},
			WrapOutput: true,
		}, nil

	case "snapshot":
		args := map[string]any{}
		if strings.TrimSpace(req.Target) != "" {
			args["target"] = req.Target
		}
		return toolCallSpec{
			ToolName:   "browser_snapshot",
			Arguments:  args,
			WrapOutput: true,
		}, nil

	case "click":
		if strings.TrimSpace(req.Target) == "" {
			return toolCallSpec{}, errors.New("click requires target")
		}
		schema := schemas["browser_click"]
		field := resolveTargetField(schema)
		args := map[string]any{field: req.Target}
		if schema.required["element"] {
			args["element"] = req.Target
		}
		return toolCallSpec{
			ToolName:   "browser_click",
			Arguments:  args,
			WrapOutput: true,
		}, nil

	case "type":
		if strings.TrimSpace(req.Target) == "" {
			return toolCallSpec{}, errors.New("type requires target")
		}
		schema := schemas["browser_type"]
		field := resolveTargetField(schema)
		args := map[string]any{
			field:    req.Target,
			"text":   req.Text,
			"submit": req.Submit,
		}
		if schema.required["element"] {
			args["element"] = req.Target
		}
		return toolCallSpec{
			ToolName:   "browser_type",
			Arguments:  args,
			WrapOutput: true,
		}, nil

	case "press_key", "press-key":
		if strings.TrimSpace(req.Key) == "" {
			return toolCallSpec{}, errors.New("press_key requires key")
		}
		return toolCallSpec{
			ToolName:   "browser_press_key",
			Arguments:  map[string]any{"key": req.Key},
			WrapOutput: true,
		}, nil

	case "screenshot":
		outPath, relPath, err := resolveScreenshotPath(screenshotsDir, req.OutPath, now)
		if err != nil {
			return toolCallSpec{}, err
		}

		scale := strings.TrimSpace(req.Scale)
		if scale == "" {
			scale = "css"
		}
		args := map[string]any{
			"filename": relPath,
			"scale":    scale,
		}
		if req.FullPage {
			args["fullPage"] = true
		}
		return toolCallSpec{
			ToolName:       "browser_take_screenshot",
			Arguments:      args,
			WrapOutput:     false,
			ScreenshotPath: outPath,
		}, nil

	case "back":
		return toolCallSpec{
			ToolName:   "browser_navigate_back",
			Arguments:  map[string]any{},
			WrapOutput: true,
		}, nil

	case "tabs":
		return toolCallSpec{
			ToolName:   "browser_tabs",
			Arguments:  map[string]any{"action": "list"},
			WrapOutput: true,
		}, nil

	case "eval":
		if strings.TrimSpace(req.Script) == "" {
			return toolCallSpec{}, errors.New("eval requires script")
		}
		return toolCallSpec{
			ToolName:   "browser_evaluate",
			Arguments:  map[string]any{"function": req.Script},
			WrapOutput: true,
		}, nil

	default:
		return toolCallSpec{}, fmt.Errorf("unsupported browser action %q", req.Action)
	}
}

func extractTextContent(res *mcp.CallToolResult) string {
	if res == nil {
		return ""
	}
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

var currentTabPattern = regexp.MustCompile(`(?m)^-\s+\d+:\s*\(current\)\s+\[([^\]]*)\]\(([^)\s]+)`)

func parsePageMetadata(raw string) (pageURL, pageTitle string) {
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "- Page URL:") {
			pageURL = strings.TrimSpace(strings.TrimPrefix(trimmed, "- Page URL:"))
		} else if strings.HasPrefix(trimmed, "- Page Title:") {
			pageTitle = strings.TrimSpace(strings.TrimPrefix(trimmed, "- Page Title:"))
		}
	}
	if pageURL == "" {
		if m := currentTabPattern.FindStringSubmatch(raw); len(m) == 3 {
			pageTitle = strings.TrimSpace(m[1])
			pageURL = strings.TrimSpace(m[2])
		}
	}
	return pageURL, pageTitle
}

func (m *Manager) updatePageState(pageURL, pageTitle string) (curURL, curTitle string) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if pageURL != "" {
		m.lastURL = pageURL
		m.lastTitle = pageTitle
	} else if pageTitle != "" {
		m.lastTitle = pageTitle
	}
	return m.lastURL, m.lastTitle
}

func isConnectionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, mcp.ErrConnectionClosed) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, os.ErrClosed) ||
		errors.Is(err, net.ErrClosed) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection closed") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "unexpected eof") ||
		strings.Contains(msg, "the pipe has been ended") ||
		strings.Contains(msg, "the pipe is being closed") ||
		strings.Contains(msg, "file already closed") ||
		strings.Contains(msg, "use of closed network connection")
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func absOrClean(path string) string {
	cleaned := filepath.Clean(path)
	if abs, err := filepath.Abs(cleaned); err == nil {
		return abs
	}
	return cleaned
}

func validateNavigateURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("navigate requires url")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid navigate url: %w", err)
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("unsupported navigate url scheme %q: only http and https are allowed", parsed.Scheme)
	}
	if strings.TrimSpace(parsed.Host) == "" || strings.TrimSpace(parsed.Hostname()) == "" {
		return "", errors.New("navigate url must include a non-empty host")
	}
	return trimmed, nil
}

func resolveScreenshotPath(screenshotsDir, rawOutPath string, now time.Time) (absPath string, relPath string, err error) {
	baseDir, err := filepath.Abs(filepath.Clean(screenshotsDir))
	if err != nil {
		return "", "", fmt.Errorf("resolve screenshots dir: %w", err)
	}

	outPath := strings.TrimSpace(rawOutPath)
	if outPath == "" {
		defaultName := fmt.Sprintf("shot-%s.png", now.Format("20060102-150405.000"))
		candidate := filepath.Join(baseDir, defaultName)
		if _, _, err := verifyConfinedScreenshotTarget(baseDir, candidate); err != nil {
			return "", "", err
		}
		return candidate, defaultName, nil
	}

	if strings.ContainsRune(outPath, 0) {
		return "", "", errors.New("screenshot out_path must not contain NUL bytes")
	}
	if strings.HasSuffix(outPath, "/") || strings.HasSuffix(outPath, string(filepath.Separator)) {
		return "", "", errors.New("screenshot out_path must include a filename")
	}
	if !filepath.IsAbs(outPath) && filepath.VolumeName(outPath) != "" {
		return "", "", fmt.Errorf("screenshot out_path %q escapes screenshots directory", rawOutPath)
	}

	candidate := outPath
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(baseDir, candidate)
	}
	candidate, err = filepath.Abs(filepath.Clean(candidate))
	if err != nil {
		return "", "", fmt.Errorf("resolve screenshot out_path: %w", err)
	}

	lexicalRel, err := confinedRelativePath(baseDir, candidate)
	if err != nil {
		return "", "", fmt.Errorf("screenshot out_path %q must stay inside screenshots directory: %w", rawOutPath, err)
	}

	resolvedTarget, canonicalRel, err := verifyConfinedScreenshotTarget(baseDir, candidate)
	if err != nil {
		return "", "", fmt.Errorf("screenshot out_path %q must stay inside screenshots directory: %w", rawOutPath, err)
	}
	if info, statErr := os.Stat(resolvedTarget); statErr == nil && info.IsDir() {
		return "", "", fmt.Errorf("screenshot out_path %q must be a file path, not a directory", rawOutPath)
	}

	// Prefer canonicalRel when an in-tree symlink redirected within screenshotsDir,
	// otherwise lexicalRel == canonicalRel.
	relPath = canonicalRel
	if relPath == "" {
		relPath = lexicalRel
	}
	return filepath.Join(baseDir, relPath), relPath, nil
}

func ensureConfinedScreenshotDir(screenshotsDir, screenshotPath string) error {
	baseDir, err := filepath.Abs(filepath.Clean(screenshotsDir))
	if err != nil {
		return fmt.Errorf("resolve screenshots dir: %w", err)
	}
	resolvedTarget, _, err := verifyConfinedScreenshotTarget(baseDir, screenshotPath)
	if err != nil {
		return fmt.Errorf("screenshot path escapes screenshots directory: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(resolvedTarget), 0o755); err != nil {
		return fmt.Errorf("create screenshot dir: %w", err)
	}
	return nil
}

func verifyConfinedScreenshotTarget(baseDir, targetPath string) (resolvedTarget string, relPath string, err error) {
	canonicalBase, err := resolvePathWithSymlinks(baseDir)
	if err != nil {
		return "", "", fmt.Errorf("canonicalize screenshots dir: %w", err)
	}
	resolvedTarget, err = resolvePathWithSymlinks(targetPath)
	if err != nil {
		return "", "", fmt.Errorf("canonicalize screenshot path: %w", err)
	}
	relPath, err = confinedRelativePath(canonicalBase, resolvedTarget)
	if err != nil {
		return "", "", err
	}
	return resolvedTarget, relPath, nil
}

func confinedRelativePath(baseDir, targetPath string) (string, error) {
	rel, err := filepath.Rel(baseDir, targetPath)
	if err != nil {
		return "", err
	}
	rel = filepath.Clean(rel)
	if rel == "" || rel == "." {
		return "", errors.New("path resolves to screenshots directory itself without a filename")
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", errors.New("path traverses outside screenshots directory")
	}
	return rel, nil
}

// resolvePathWithSymlinks resolves symlinks on the deepest existing path
// component (using Lstat so dangling symlinks are detected and rejected)
// and re-appends any non-existent trailing segments.
func resolvePathWithSymlinks(p string) (string, error) {
	abs, err := filepath.Abs(filepath.Clean(p))
	if err != nil {
		return "", err
	}
	cur := abs
	var missing []string
	for {
		_, err := os.Lstat(cur)
		if err == nil {
			resolved, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", err
			}
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		missing = append(missing, filepath.Base(cur))
		cur = parent
	}
}
