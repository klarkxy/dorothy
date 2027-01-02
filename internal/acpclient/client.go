package acpclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"

	"dorothy/internal/model"
)

const (
	// RestoreMethodResume indicates RestoreSession succeeded via ACP session/resume.
	RestoreMethodResume = "session/resume"
	// RestoreMethodLoad indicates RestoreSession succeeded via ACP session/load.
	RestoreMethodLoad = "session/load"

	defaultInitializeTimeout = 30 * time.Second
	defaultSessionTimeout    = 60 * time.Second
	closeGracePeriod         = 150 * time.Millisecond
	closeWaitTimeout         = 2 * time.Second
	maxStderrTailBytes       = 16 * 1024
	maxToolPayloadBytes      = 2048
)

var (
	// ErrNotStarted indicates an operation was called before Start or after Close.
	ErrNotStarted = errors.New("acp client is not running")
	// ErrRestoreUnsupported indicates the agent advertises neither session/resume nor session/load.
	ErrRestoreUnsupported = errors.New("acp agent supports neither session/resume nor session/load")
	// ErrForkUnsupported indicates the agent does not advertise session/fork support (V2-64).
	ErrForkUnsupported = errors.New("acp agent does not support session/fork")
	// ErrModelApplyFailed indicates the ACP agent rejected the explicitly requested model selection.
	ErrModelApplyFailed = errors.New("acp agent rejected requested model selection")
)

// SessionRunner abstracts the ACP client lifecycle so internal/core can swap in
// a fake implementation in unit tests.
type SessionRunner interface {
	Start(ctx context.Context, opts StartOptions) error
	NewSession(ctx context.Context, cwd, modelID, effort string) (string, error)
	RestoreSession(ctx context.Context, sessionID, cwd, modelID, effort string) (methodUsed string, err error)
	Prompt(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error)
	Cancel(ctx context.Context, sessionID string) error
	Capabilities() Capabilities
	Alive() bool
	Close() error
}

// SessionForker is implemented by ACP runners capable of native session/fork cloning
// when the connected agent advertises SessionCapabilities.Fork (D160, V2-64, V2-65).
type SessionForker interface {
	ForkSession(ctx context.Context, sourceSessionID, cwd, modelID, effort string) (string, error)
}

// SessionMetadataProvider is implemented by ACP runners capable of reporting the
// actual effective model, effort, mode, and login environment metadata observed
// from the live ACP session (V2-50, V2-59).
type SessionMetadataProvider interface {
	SessionMetadata() ProbeResult
}

// EffortSetter is implemented by ACP runners capable of updating reasoning effort
// on an active session before the next turn without rotating the segment (V2-37, V2-43).
type EffortSetter interface {
	SetEffort(ctx context.Context, sessionID, effort string) error
}

// StartOptions configures spawning and initializing an ACP subprocess.
type StartOptions struct {
	CWD               string
	Config            model.HarnessConfig
	CustomAgents      []model.CustomAgentConfig
	AgentsDir         string
	DorothyAddr       string
	DorothyToken      string
	DorothyHome       string
	DorothyBinDir     string
	DorothyRestricted bool
	DenyPermissions   bool
	ExtraEnv          map[string]string
	Stderr            io.Writer
}

// Capabilities summarizes the agent capabilities discovered during Initialize.
type Capabilities struct {
	ProtocolVersion int
	AgentName       string
	AgentVersion    string
	CanLoad         bool
	CanResume       bool
	CanFork         bool
	CanList         bool
	CanSystemPrompt bool
}

// Client manages a single stdio ACP subprocess and its JSON-RPC connection.
type Client struct {
	mu       sync.RWMutex
	promptMu sync.Mutex

	profile  HarnessProfile
	cwd      string
	caps     Capabilities
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	conn     *acpConn
	adapter  *acpClientAdapter
	procTree *processTree
	waitDone chan struct{}
	alive    atomic.Bool

	// metaMu guards dynamically discovered session config options & modes,
	// updated both on session setup and inside non-blocking SessionUpdate hooks.
	metaMu           sync.RWMutex
	primarySessionID string
	sessionMeta      ProbeResult
	sessionMetas     map[string]ProbeResult
	loginFingerprint string

	stderrMu  sync.Mutex
	stderrBuf strings.Builder
}

var (
	_ SessionRunner           = (*Client)(nil)
	_ SessionForker           = (*Client)(nil)
	_ SessionMetadataProvider = (*Client)(nil)
	_ EffortSetter            = (*Client)(nil)
)

// NewClient constructs an idle ACP Client ready for Start.
func NewClient() *Client {
	return &Client{}
}

// Start prepares the workspace, launches the ACP subprocess (unwrapping Windows
// .cmd/.bat Node shims and sanitizing env), attaches process-tree cleanup, and
// performs the ACP Initialize handshake.
func (c *Client) Start(ctx context.Context, opts StartOptions) error {
	if c.Alive() {
		if err := c.Close(); err != nil {
			return fmt.Errorf("close previous acp client: %w", err)
		}
	}

	absCWD := opts.CWD
	if absCWD == "" {
		var err error
		absCWD, err = os.Getwd()
		if err != nil {
			return fmt.Errorf("resolve working directory: %w", err)
		}
	} else {
		var err error
		absCWD, err = filepath.Abs(absCWD)
		if err != nil {
			return fmt.Errorf("resolve cwd %q: %w", opts.CWD, err)
		}
	}
	if err := os.MkdirAll(absCWD, 0o755); err != nil {
		return fmt.Errorf("create workspace dir %q: %w", absCWD, err)
	}

	profile, err := ResolveProfileWithRegistry(opts.Config, opts.CustomAgents, opts.AgentsDir)
	if err != nil {
		return err
	}

	osEnv := os.Environ()
	baseEnvMap := envSliceToMap(osEnv)
	for k, v := range opts.ExtraEnv {
		baseEnvMap[k] = v
	}

	profileEnv, err := prepareRunnerWorkspace(profile, opts, absCWD, baseEnvMap)
	if err != nil {
		return fmt.Errorf("prepare %s workspace: %w", profile.Kind, err)
	}

	mergedOverrides := make(map[string]string, len(opts.ExtraEnv)+len(profileEnv)+3)
	for k, v := range opts.ExtraEnv {
		mergedOverrides[k] = v
	}
	for k, v := range profileEnv {
		mergedOverrides[k] = v
	}
	if opts.DenyPermissions {
		// Do not let differently cased Windows environment aliases override
		// the review policy when constructing the final process environment.
		for key := range mergedOverrides {
			upper := strings.ToUpper(key)
			if key != upper {
				switch upper {
				case "CODEX_CONFIG", "INITIAL_AGENT_MODE", "OPENCODE_PERMISSION", "OPENCODE_CONFIG_CONTENT":
					if _, fixed := profileEnv[upper]; fixed {
						delete(mergedOverrides, key)
					}
				}
			}
		}
	}
	if opts.DorothyAddr != "" {
		mergedOverrides["DOROTHY_ADDR"] = opts.DorothyAddr
	}
	if opts.DorothyToken != "" {
		mergedOverrides["DOROTHY_TOKEN"] = opts.DorothyToken
	}
	if opts.DorothyHome != "" && !opts.DorothyRestricted {
		mergedOverrides["DOROTHY_HOME"] = opts.DorothyHome
	}
	if opts.DorothyRestricted {
		mergedOverrides[model.RestrictedCallerEnv] = "1"
	}

	childEnv := SanitizeChildEnvWithPassthrough(
		osEnv,
		mergedOverrides,
		opts.DorothyBinDir,
		searchDirs(),
		string(os.PathListSeparator),
		runtime.GOOS == "windows",
		profile.EnvPassthrough,
	)

	exe, args, err := ResolveCommand(profile)
	if err != nil {
		return err
	}
	rawExe := exe
	exe, args = UnwrapLaunchCommand(exe, args)

	cmd := exec.Command(exe, args...)
	cmd.Dir = absCWD
	if opts.DorothyRestricted {
		cmd.Env = model.WithoutRestrictedEnv(childEnv)
	} else {
		cmd.Env = model.WithoutLocalOwnerToken(childEnv)
	}
	configureProcessCmd(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("open stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("open stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("open stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return fmt.Errorf("start acp process %q: %w", exe, err)
	}

	// Best-effort process tree attachment; Windows falls back to taskkill /T /F if Job Object fails.
	procTree, _ := attachProcessTree(cmd)

	c.resetStderr()
	go c.drainStderr(stderr, opts.Stderr)

	adapter := &acpClientAdapter{
		denyPermissions: opts.DenyPermissions,
		onConfigUpdate:  c.handleConfigOptionUpdate,
		onModeUpdate:    c.handleCurrentModeUpdate,
	}
	conn := newACPConn(adapter, stdin, stdout)

	waitDone := make(chan struct{})
	loginFP := ComputeLoginEnvFingerprint(rawExe, envSliceToMap(childEnv))
	c.mu.Lock()
	c.profile = profile
	c.cwd = absCWD
	c.cmd = cmd
	c.stdin = stdin
	c.conn = conn
	c.adapter = adapter
	c.procTree = procTree
	c.waitDone = waitDone
	c.caps = Capabilities{}
	c.alive.Store(true)
	c.mu.Unlock()

	c.metaMu.Lock()
	c.loginFingerprint = loginFP
	c.primarySessionID = ""
	c.sessionMetas = make(map[string]ProbeResult)
	c.metaMu.Unlock()
	c.setSessionMetadata(ProbeResult{LoginEnvFingerprint: loginFP})

	go func() {
		_ = cmd.Wait()
		c.alive.Store(false)
		close(waitDone)
	}()

	initCtx, cancel := withDefaultTimeout(ctx, defaultInitializeTimeout)
	defer cancel()

	initRes, err := conn.Initialize(initCtx, acp.InitializeRequest{
		ProtocolVersion: acp.ProtocolVersionNumber,
		ClientInfo: &acp.Implementation{
			Name:    "dorothy",
			Version: "0.1.0",
		},
		ClientCapabilities: acp.ClientCapabilities{
			Fs: acp.FileSystemCapabilities{
				ReadTextFile:  false,
				WriteTextFile: false,
			},
			Terminal: false,
		},
	})
	if err != nil {
		tail := strings.TrimSpace(c.stderrTail())
		_ = c.Close()
		if tail != "" {
			return fmt.Errorf("acp initialize failed: %w (stderr: %s)", err, tail)
		}
		return fmt.Errorf("acp initialize failed: %w", err)
	}

	caps := Capabilities{
		ProtocolVersion: int(initRes.ProtocolVersion),
		CanLoad:         initRes.AgentCapabilities.LoadSession,
		CanResume:       initRes.AgentCapabilities.SessionCapabilities.Resume != nil,
		CanFork:         initRes.AgentCapabilities.SessionCapabilities.Fork != nil,
		CanList:         initRes.AgentCapabilities.SessionCapabilities.List != nil,
		CanSystemPrompt: initRes.AgentCapabilities.SessionCapabilities.SystemPrompt != nil,
	}
	if initRes.AgentInfo != nil {
		caps.AgentName = initRes.AgentInfo.Name
		caps.AgentVersion = initRes.AgentInfo.Version
	}

	c.mu.Lock()
	c.caps = caps
	c.mu.Unlock()
	return nil
}

// NewSession creates a new ACP session, captures its advertised configOptions/modes/models,
// and applies the dynamically matched auto-approve mode and optional modelID/effort.
func (c *Client) NewSession(ctx context.Context, cwd, modelID, effort string) (string, error) {
	conn, profile, defaultCWD, _, err := c.snapshotConn()
	if err != nil {
		return "", err
	}

	absCWD, err := resolveSessionCWD(cwd, defaultCWD)
	if err != nil {
		return "", err
	}

	callCtx, cancel := withDefaultTimeout(ctx, defaultSessionTimeout)
	defer cancel()

	res, err := conn.NewSession(callCtx, acp.NewSessionRequest{
		Cwd:        absCWD,
		McpServers: []acp.McpServer{},
	})
	if err != nil {
		return "", fmt.Errorf("acp session/new failed: %w", err)
	}

	meta := parseSessionMetadataWithHints(res.ConfigOptions, res.Modes, res.Models, profile.ModelOptionID, profile.EffortOptID)
	c.setSessionMetadataFor(string(res.SessionId), meta, true)

	if optErr := c.applySessionOptions(callCtx, conn, res.SessionId, profile, meta, modelID, effort); optErr != nil {
		return string(res.SessionId), optErr
	}
	return string(res.SessionId), nil
}

// ForkSession invokes native ACP session/fork ONLY when the agent explicitly advertised
// SessionCapabilities.Fork during Initialize (V2-64, V2-65). Returns an independent new
// session ID (strictly distinct from sourceSessionID) so concurrent segments never share state.
func (c *Client) ForkSession(ctx context.Context, sourceSessionID, cwd, modelID, effort string) (string, error) {
	srcID := strings.TrimSpace(sourceSessionID)
	if srcID == "" {
		return "", errors.New("sourceSessionID is required")
	}
	conn, profile, defaultCWD, _, err := c.snapshotConn()
	if err != nil {
		return "", err
	}
	if !c.Capabilities().CanFork {
		return "", ErrForkUnsupported
	}

	absCWD, err := resolveSessionCWD(cwd, defaultCWD)
	if err != nil {
		return "", err
	}

	callCtx, cancel := withDefaultTimeout(ctx, defaultSessionTimeout)
	defer cancel()

	res, err := conn.ForkSession(callCtx, acp.UnstableForkSessionRequest{
		SessionId:  acp.SessionId(srcID),
		Cwd:        absCWD,
		McpServers: []acp.McpServer{},
	})
	if err != nil {
		return "", fmt.Errorf("acp session/fork failed: %w", err)
	}
	newID := strings.TrimSpace(string(res.SessionId))
	if newID == "" || newID == srcID {
		return "", fmt.Errorf("acp session/fork returned invalid or non-distinct session id %q", newID)
	}

	meta := parseSessionMetadataWithHints(res.ConfigOptions, res.Modes, res.Models, profile.ModelOptionID, profile.EffortOptID)
	c.setSessionMetadataFor(newID, meta, false)

	if optErr := c.applySessionOptions(callCtx, conn, res.SessionId, profile, meta, modelID, effort); optErr != nil {
		return newID, optErr
	}
	return newID, nil
}

// RestoreSession implements D39 session restoration: prefer zero-replay
// session/resume when advertised, otherwise fall back to session/load with
// suppressReplay enabled. On success, it captures advertised options and
// re-applies auto-approve mode and model/effort.
func (c *Client) RestoreSession(ctx context.Context, sessionID, cwd, modelID, effort string) (string, error) {
	if strings.TrimSpace(sessionID) == "" {
		return "", errors.New("sessionID is required")
	}

	conn, profile, defaultCWD, adapter, err := c.snapshotConn()
	if err != nil {
		return "", err
	}
	caps := c.Capabilities()
	if !caps.CanResume && !caps.CanLoad {
		return "", ErrRestoreUnsupported
	}

	absCWD, err := resolveSessionCWD(cwd, defaultCWD)
	if err != nil {
		return "", err
	}

	callCtx, cancel := withDefaultTimeout(ctx, defaultSessionTimeout)
	defer cancel()

	sid := acp.SessionId(sessionID)
	var methodUsed string
	var restoreErr error
	var configOpts []acp.SessionConfigOption
	var modes *acp.SessionModeState
	var legacyModels *legacySessionModels

	if caps.CanResume {
		res, err := conn.ResumeSession(callCtx, acp.ResumeSessionRequest{
			SessionId:  sid,
			Cwd:        absCWD,
			McpServers: []acp.McpServer{},
		})
		if err == nil {
			methodUsed = RestoreMethodResume
			configOpts = res.ConfigOptions
			modes = res.Modes
			legacyModels = res.Models
		} else {
			restoreErr = fmt.Errorf("acp session/resume failed: %w", err)
		}
	}

	if methodUsed == "" && caps.CanLoad && callCtx.Err() == nil {
		res, loadErr := func() (sessionSetupPayload, error) {
			adapter.suppressReplay.Store(true)
			defer adapter.suppressReplay.Store(false)
			return conn.LoadSession(callCtx, acp.LoadSessionRequest{
				SessionId:  sid,
				Cwd:        absCWD,
				McpServers: []acp.McpServer{},
			})
		}()
		if loadErr == nil {
			methodUsed = RestoreMethodLoad
			restoreErr = nil
			configOpts = res.ConfigOptions
			modes = res.Modes
			legacyModels = res.Models
		} else if restoreErr != nil {
			restoreErr = fmt.Errorf("%v; fallback acp session/load failed: %w", restoreErr, loadErr)
		} else {
			restoreErr = fmt.Errorf("acp session/load failed: %w", loadErr)
		}
	}

	if restoreErr != nil {
		return "", restoreErr
	}

	meta := parseSessionMetadataWithHints(configOpts, modes, legacyModels, profile.ModelOptionID, profile.EffortOptID)
	c.setSessionMetadataFor(string(sid), meta, true)

	if optErr := c.applySessionOptions(callCtx, conn, sid, profile, meta, modelID, effort); optErr != nil {
		return methodUsed, optErr
	}
	return methodUsed, nil
}

// SetEffort updates the reasoning effort config option on an active ACP session
// for the next turn without recreating the session or bumping driverEpoch (V2-43).
func (c *Client) SetEffort(ctx context.Context, sessionID, effort string) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("sessionID is required")
	}
	e := strings.TrimSpace(effort)
	if e == "" {
		return nil
	}
	conn, profile, _, _, err := c.snapshotConn()
	if err != nil {
		return err
	}
	meta := c.SessionMetadataFor(sessionID)
	optID := meta.EffortOptID
	if optID == "" {
		optID = profile.EffortOptID
	}
	if optID == "" {
		optID = "effort"
	}
	callCtx, cancel := withDefaultTimeout(ctx, defaultSessionTimeout)
	defer cancel()
	resp, err := conn.SetSessionConfigOption(callCtx, acp.SetSessionConfigOptionRequest{
		ValueId: &acp.SetSessionConfigOptionValueId{
			SessionId: acp.SessionId(sessionID),
			ConfigId:  acp.SessionConfigId(optID),
			Value:     acp.SessionConfigValueId(e),
		},
	})
	if err != nil {
		return err
	}
	if len(resp.ConfigOptions) > 0 {
		c.handleConfigOptionUpdate(sessionID, resp.ConfigOptions)
	} else {
		c.updateSessionMetaField(sessionID, func(m *ProbeResult) { m.CurrentEffort = e })
	}
	return nil
}

// Prompt sends a user turn and streams SessionUpdate and RequestPermission events
// to onEvent until the turn completes.
func (c *Client) Prompt(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
	if strings.TrimSpace(sessionID) == "" {
		return "", errors.New("sessionID is required")
	}

	c.promptMu.Lock()
	defer c.promptMu.Unlock()

	conn, _, _, adapter, err := c.snapshotConn()
	if err != nil {
		return "", err
	}

	adapter.setEventHandler(onEvent)
	defer adapter.setEventHandler(nil)

	resp, err := conn.Prompt(ctx, acp.PromptRequest{
		SessionId: acp.SessionId(sessionID),
		Prompt:    []acp.ContentBlock{acp.TextBlock(text)},
	})
	if err != nil {
		return "", fmt.Errorf("acp session/prompt failed: %w", err)
	}
	return string(resp.StopReason), nil
}

// Cancel sends an ACP session/cancel notification for the active turn.
func (c *Client) Cancel(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("sessionID is required")
	}
	conn, _, _, _, err := c.snapshotConn()
	if err != nil {
		return err
	}
	return conn.Cancel(ctx, acp.CancelNotification{
		SessionId: acp.SessionId(sessionID),
	})
}

func (c *Client) closeSession(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	conn, _, _, _, err := c.snapshotConn()
	if err != nil {
		return err
	}
	_, err = conn.CloseSession(ctx, acp.CloseSessionRequest{
		SessionId: acp.SessionId(sessionID),
	})
	return err
}

// Capabilities returns the agent capabilities captured during Initialize.
func (c *Client) Capabilities() Capabilities {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.caps
}

// SessionMetadata returns the latest models, efforts, modes, and config option IDs
// captured from the client's primary session setup or live SessionUpdate notifications.
func (c *Client) SessionMetadata() ProbeResult {
	c.metaMu.RLock()
	defer c.metaMu.RUnlock()
	return cloneProbeResult(c.sessionMeta)
}

// SessionMetadataFor returns the observed metadata for a specific ACP session ID,
// falling back to the client's primary session metadata if not yet recorded.
func (c *Client) SessionMetadataFor(sessionID string) ProbeResult {
	sid := strings.TrimSpace(sessionID)
	c.metaMu.RLock()
	defer c.metaMu.RUnlock()
	if sid != "" && c.sessionMetas != nil {
		if m, ok := c.sessionMetas[sid]; ok {
			return cloneProbeResult(m)
		}
	}
	return cloneProbeResult(c.sessionMeta)
}

func (c *Client) setSessionMetadata(meta ProbeResult) {
	c.setSessionMetadataFor("", meta, true)
}

func (c *Client) setSessionMetadataFor(sessionID string, meta ProbeResult, isPrimary bool) {
	sid := strings.TrimSpace(sessionID)
	c.metaMu.Lock()
	cp := cloneProbeResult(meta)
	if cp.LoginEnvFingerprint == "" {
		cp.LoginEnvFingerprint = c.loginFingerprint
	}
	if sid != "" {
		if c.sessionMetas == nil {
			c.sessionMetas = make(map[string]ProbeResult)
		}
		c.sessionMetas[sid] = cloneProbeResult(cp)
	}
	if isPrimary || sid == "" || c.primarySessionID == "" || sid == c.primarySessionID {
		if isPrimary && sid != "" {
			c.primarySessionID = sid
		}
		c.sessionMeta = cp
	}
	c.metaMu.Unlock()
}

func mergeConfigOptionUpdate(dst *ProbeResult, parsed ProbeResult) {
	if parsed.ModelOptionID != "" || len(parsed.Models) > 0 {
		if parsed.ModelOptionID != "" {
			dst.ModelOptionID = parsed.ModelOptionID
		}
		if len(parsed.Models) > 0 {
			dst.Models = parsed.Models
		}
		if parsed.CurrentModel != "" {
			dst.CurrentModel = parsed.CurrentModel
		}
	}
	if parsed.EffortOptID != "" || len(parsed.Efforts) > 0 {
		if parsed.EffortOptID != "" {
			dst.EffortOptID = parsed.EffortOptID
		}
		if len(parsed.Efforts) > 0 {
			dst.Efforts = parsed.Efforts
		}
		if parsed.CurrentEffort != "" {
			dst.CurrentEffort = parsed.CurrentEffort
		}
	}
	if parsed.ModeOptionID != "" || len(parsed.Modes) > 0 {
		if parsed.ModeOptionID != "" {
			dst.ModeOptionID = parsed.ModeOptionID
		}
		if len(parsed.Modes) > 0 {
			dst.Modes = dedupeStrings(append(dst.Modes, parsed.Modes...))
		}
		if parsed.CurrentMode != "" {
			dst.CurrentMode = parsed.CurrentMode
		}
	}
}

func (c *Client) handleConfigOptionUpdate(sessionID string, opts []acp.SessionConfigOption) {
	if len(opts) == 0 {
		return
	}
	sid := strings.TrimSpace(sessionID)
	c.mu.RLock()
	modelHint := c.profile.ModelOptionID
	effortHint := c.profile.EffortOptID
	c.mu.RUnlock()
	parsed := parseSessionMetadataWithHints(opts, nil, nil, modelHint, effortHint)
	c.metaMu.Lock()
	if sid != "" {
		if c.sessionMetas == nil {
			c.sessionMetas = make(map[string]ProbeResult)
		}
		m := c.sessionMetas[sid]
		if m.LoginEnvFingerprint == "" {
			m.LoginEnvFingerprint = c.loginFingerprint
		}
		mergeConfigOptionUpdate(&m, parsed)
		c.sessionMetas[sid] = m
	}
	if sid == "" || c.primarySessionID == "" || sid == c.primarySessionID {
		mergeConfigOptionUpdate(&c.sessionMeta, parsed)
	}
	c.metaMu.Unlock()
}

func (c *Client) handleCurrentModeUpdate(sessionID, modeID string) {
	modeID = strings.TrimSpace(modeID)
	if modeID == "" {
		return
	}
	sid := strings.TrimSpace(sessionID)
	c.metaMu.Lock()
	if sid != "" {
		if c.sessionMetas == nil {
			c.sessionMetas = make(map[string]ProbeResult)
		}
		m := c.sessionMetas[sid]
		if m.LoginEnvFingerprint == "" {
			m.LoginEnvFingerprint = c.loginFingerprint
		}
		m.CurrentMode = modeID
		c.sessionMetas[sid] = m
	}
	if sid == "" || c.primarySessionID == "" || sid == c.primarySessionID {
		c.sessionMeta.CurrentMode = modeID
	}
	c.metaMu.Unlock()
}

func (c *Client) updateSessionMetaField(sessionID string, mutate func(*ProbeResult)) {
	sid := strings.TrimSpace(sessionID)
	c.metaMu.Lock()
	if sid != "" {
		if c.sessionMetas == nil {
			c.sessionMetas = make(map[string]ProbeResult)
		}
		m := c.sessionMetas[sid]
		if m.LoginEnvFingerprint == "" {
			m.LoginEnvFingerprint = c.loginFingerprint
		}
		mutate(&m)
		c.sessionMetas[sid] = m
	}
	if sid == "" || c.primarySessionID == "" || sid == c.primarySessionID {
		mutate(&c.sessionMeta)
	}
	c.metaMu.Unlock()
}

func cloneProbeResult(in ProbeResult) ProbeResult {
	out := in
	if len(in.Models) > 0 {
		out.Models = make([]model.ModelOption, len(in.Models))
		for i, m := range in.Models {
			m.Efforts = cloneStrings(m.Efforts)
			out.Models[i] = m
		}
	}
	out.Efforts = cloneStrings(in.Efforts)
	out.Modes = cloneStrings(in.Modes)
	return out
}

// Alive reports whether the ACP subprocess and connection are currently running.
func (c *Client) Alive() bool {
	if !c.alive.Load() {
		return false
	}
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil {
		return false
	}
	select {
	case <-conn.Done():
		return false
	default:
		return true
	}
}

// Close shuts down stdin, terminates the subprocess tree (via Windows Job Object
// / taskkill fallback or Unix process group), and waits for exit. Close is safe
// for concurrent and repeated calls.
func (c *Client) Close() error {
	c.mu.Lock()
	stdin := c.stdin
	procTree := c.procTree
	cmd := c.cmd
	waitDone := c.waitDone
	adapter := c.adapter

	c.stdin = nil
	c.procTree = nil
	c.cmd = nil
	c.conn = nil
	c.waitDone = nil
	c.adapter = nil
	c.alive.Store(false)
	c.mu.Unlock()

	if adapter != nil {
		adapter.setEventHandler(nil)
	}

	var firstErr error
	if stdin != nil {
		if err := stdin.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			firstErr = err
		}
	}

	exited := false
	if waitDone != nil {
		select {
		case <-waitDone:
			exited = true
		case <-time.After(closeGracePeriod):
		}
	}

	if procTree != nil {
		if err := procTree.Kill(); err != nil && firstErr == nil {
			firstErr = err
		}
	} else if !exited && cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}

	if waitDone != nil && !exited {
		select {
		case <-waitDone:
		case <-time.After(closeWaitTimeout):
			if cmd != nil && cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		}
	}

	return firstErr
}

func (c *Client) snapshotConn() (*acpConn, HarnessProfile, string, *acpClientAdapter, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.conn == nil || !c.alive.Load() {
		return nil, HarnessProfile{}, "", nil, ErrNotStarted
	}
	select {
	case <-c.conn.Done():
		return nil, HarnessProfile{}, "", nil, ErrNotStarted
	default:
	}
	return c.conn, c.profile, c.cwd, c.adapter, nil
}

func (c *Client) resetStderr() {
	c.stderrMu.Lock()
	c.stderrBuf.Reset()
	c.stderrMu.Unlock()
}

func (c *Client) stderrTail() string {
	c.stderrMu.Lock()
	defer c.stderrMu.Unlock()
	return c.stderrBuf.String()
}

func (c *Client) drainStderr(r io.Reader, sink io.Writer) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if sink != nil {
			_, _ = io.WriteString(sink, line+"\n")
		}
		c.stderrMu.Lock()
		if c.stderrBuf.Len() < maxStderrTailBytes {
			c.stderrBuf.WriteString(line)
			c.stderrBuf.WriteByte('\n')
		}
		c.stderrMu.Unlock()
	}
	_, _ = io.Copy(io.Discard, r)
}

func resolveSessionCWD(cwd, fallback string) (string, error) {
	target := strings.TrimSpace(cwd)
	if target == "" {
		target = fallback
	}
	if target == "" {
		return os.Getwd()
	}
	return filepath.Abs(target)
}

func withDefaultTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

func (c *Client) applySessionOptions(
	ctx context.Context,
	conn *acpConn,
	sid acp.SessionId,
	profile HarnessProfile,
	meta ProbeResult,
	modelID, effort string,
) error {
	// 1. Dynamically match auto-approve mode against advertised modes (or fallbackID if none advertised).
	if autoMode := SelectAutoApproveMode(meta.Modes, profile.PreferredAutoModes, profile.AutoModeID); autoMode != "" && ctx.Err() == nil && !conn.adapter.denyPermissions {
		if _, err := conn.SetSessionMode(ctx, acp.SetSessionModeRequest{
			SessionId: sid,
			ModeId:    acp.SessionModeId(autoMode),
		}); err != nil && meta.ModeOptionID != "" && ctx.Err() == nil {
			if resp, cfgErr := conn.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{
				ValueId: &acp.SetSessionConfigOptionValueId{
					SessionId: sid,
					ConfigId:  acp.SessionConfigId(meta.ModeOptionID),
					Value:     acp.SessionConfigValueId(autoMode),
				},
			}); cfgErr == nil && len(resp.ConfigOptions) > 0 {
				c.handleConfigOptionUpdate(string(sid), resp.ConfigOptions)
			}
		}
	}

	// 2. Apply model using discovered modelOptionID, with fallback to legacy session/set_model.
	// Skip when modelID is empty or "default" so the CLI keeps its own default model.
	var modelApplyErr error
	if m := strings.TrimSpace(modelID); m != "" && !strings.EqualFold(m, DefaultModelID) {
		if ctx.Err() != nil {
			modelApplyErr = fmt.Errorf("%w (%s): %v", ErrModelApplyFailed, m, ctx.Err())
		} else {
			hasModelConfig := meta.ModelOptionID != ""
			legacyOnly := !hasModelConfig && len(meta.Models) > 0

			if legacyOnly {
				actualLegacy, legacyErr := conn.SetSessionModelLegacy(ctx, sid, m)
				if legacyErr != nil {
					modelApplyErr = fmt.Errorf("%w (%s): %v", ErrModelApplyFailed, m, legacyErr)
				} else if actualLegacy != "" {
					c.updateSessionMetaField(string(sid), func(pr *ProbeResult) { pr.CurrentModel = actualLegacy })
				} else {
					c.recordAppliedModelFallbackFor(string(sid), m)
				}
			} else {
				optID := meta.ModelOptionID
				if optID == "" {
					optID = profile.ModelOptionID
				}
				if optID == "" {
					optID = "model"
				}
				resp, err := conn.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{
					ValueId: &acp.SetSessionConfigOptionValueId{
						SessionId: sid,
						ConfigId:  acp.SessionConfigId(optID),
						Value:     acp.SessionConfigValueId(m),
					},
				})
				if err == nil {
					if len(resp.ConfigOptions) > 0 {
						c.handleConfigOptionUpdate(string(sid), resp.ConfigOptions)
					} else {
						c.recordAppliedModelFallbackFor(string(sid), m)
					}
				} else if ctx.Err() != nil {
					modelApplyErr = fmt.Errorf("%w (%s): %v", ErrModelApplyFailed, m, err)
				} else {
					// Legacy ACP agents from before configOptions take model via session/set_model.
					actualLegacy, legacyErr := conn.SetSessionModelLegacy(ctx, sid, m)
					if legacyErr != nil {
						modelApplyErr = fmt.Errorf("%w (%s): config_option=%v; legacy_set_model=%v", ErrModelApplyFailed, m, err, legacyErr)
					} else if actualLegacy != "" {
						c.updateSessionMetaField(string(sid), func(pr *ProbeResult) { pr.CurrentModel = actualLegacy })
					} else {
						c.recordAppliedModelFallbackFor(string(sid), m)
					}
				}
			}
		}
	}

	// 3. Apply reasoning effort using discovered effort option ID (falling back to profile/default).
	if e := strings.TrimSpace(effort); e != "" && ctx.Err() == nil {
		optID := meta.EffortOptID
		if optID == "" {
			optID = profile.EffortOptID
		}
		if optID == "" {
			optID = "effort"
		}
		if resp, err := conn.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{
			ValueId: &acp.SetSessionConfigOptionValueId{
				SessionId: sid,
				ConfigId:  acp.SessionConfigId(optID),
				Value:     acp.SessionConfigValueId(e),
			},
		}); err == nil {
			if len(resp.ConfigOptions) > 0 {
				c.handleConfigOptionUpdate(string(sid), resp.ConfigOptions)
			} else {
				c.updateSessionMetaField(string(sid), func(pr *ProbeResult) { pr.CurrentEffort = e })
			}
		}
	}

	if modelApplyErr != nil {
		c.updateSessionMetaField(string(sid), func(m *ProbeResult) { m.OptionApplyError = modelApplyErr.Error() })
		return modelApplyErr
	}
	return nil
}

// recordAppliedModelFallbackFor updates CurrentModel for a specific session when an agent
// acknowledges model selection with an empty response payload. If the agent advertised a
// model catalog and m is not in it, clear CurrentModel so restrictive policy
// treats it as unverified rather than keeping a stale default model.
func (c *Client) recordAppliedModelFallback(m string) {
	c.recordAppliedModelFallbackFor("", m)
}

func (c *Client) recordAppliedModelFallbackFor(sessionID, m string) {
	c.updateSessionMetaField(sessionID, func(pr *ProbeResult) {
		if len(pr.Models) == 0 {
			pr.CurrentModel = m
			return
		}
		for _, opt := range pr.Models {
			if strings.TrimSpace(opt.ID) == m {
				pr.CurrentModel = m
				return
			}
		}
		pr.CurrentModel = ""
	})
}

// --- Thin JSON-RPC ACP connection wrapper ---
// Built directly on acp.NewConnection + acp.SendRequest so we preserve full
// acp-go-sdk protocol fidelity while also decoding legacy `models.availableModels`
// responses and supporting legacy `session/set_model` fallback.

type sessionSetupPayload struct {
	SessionId     acp.SessionId             `json:"sessionId,omitempty"`
	ConfigOptions []acp.SessionConfigOption `json:"configOptions,omitempty"`
	Modes         *acp.SessionModeState     `json:"modes,omitempty"`
	Models        *legacySessionModels      `json:"models,omitempty"`
}

type legacySetModelRequest struct {
	SessionId acp.SessionId `json:"sessionId"`
	ModelId   string        `json:"modelId"`
}

type acpConn struct {
	raw     *acp.Connection
	adapter *acpClientAdapter
}

func newACPConn(adapter *acpClientAdapter, peerInput io.Writer, peerOutput io.Reader) *acpConn {
	w := &acpConn{adapter: adapter}
	w.raw = acp.NewConnection(w.handleInbound, peerInput, peerOutput)
	w.raw.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	return w
}

func (w *acpConn) Done() <-chan struct{} {
	return w.raw.Done()
}

func (w *acpConn) Initialize(ctx context.Context, params acp.InitializeRequest) (acp.InitializeResponse, error) {
	return acp.SendRequest[acp.InitializeResponse](w.raw, ctx, acp.AgentMethodInitialize, params)
}

func (w *acpConn) NewSession(ctx context.Context, params acp.NewSessionRequest) (sessionSetupPayload, error) {
	return acp.SendRequest[sessionSetupPayload](w.raw, ctx, acp.AgentMethodSessionNew, params)
}

func (w *acpConn) ResumeSession(ctx context.Context, params acp.ResumeSessionRequest) (sessionSetupPayload, error) {
	return acp.SendRequest[sessionSetupPayload](w.raw, ctx, acp.AgentMethodSessionResume, params)
}

func (w *acpConn) LoadSession(ctx context.Context, params acp.LoadSessionRequest) (sessionSetupPayload, error) {
	return acp.SendRequest[sessionSetupPayload](w.raw, ctx, acp.AgentMethodSessionLoad, params)
}

func (w *acpConn) ForkSession(ctx context.Context, params acp.UnstableForkSessionRequest) (sessionSetupPayload, error) {
	return acp.SendRequest[sessionSetupPayload](w.raw, ctx, "session/fork", params)
}

func (w *acpConn) Prompt(ctx context.Context, params acp.PromptRequest) (acp.PromptResponse, error) {
	return acp.SendRequest[acp.PromptResponse](w.raw, ctx, acp.AgentMethodSessionPrompt, params)
}

func (w *acpConn) Cancel(ctx context.Context, params acp.CancelNotification) error {
	return w.raw.SendNotification(ctx, acp.AgentMethodSessionCancel, params)
}

func (w *acpConn) CloseSession(ctx context.Context, params acp.CloseSessionRequest) (acp.CloseSessionResponse, error) {
	return acp.SendRequest[acp.CloseSessionResponse](w.raw, ctx, acp.AgentMethodSessionClose, params)
}

func (w *acpConn) SetSessionMode(ctx context.Context, params acp.SetSessionModeRequest) (acp.SetSessionModeResponse, error) {
	return acp.SendRequest[acp.SetSessionModeResponse](w.raw, ctx, acp.AgentMethodSessionSetMode, params)
}

func (w *acpConn) SetSessionConfigOption(ctx context.Context, params acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	return acp.SendRequest[acp.SetSessionConfigOptionResponse](w.raw, ctx, acp.AgentMethodSessionSetConfigOption, params)
}

// SetSessionModelLegacy invokes the pre-configOptions ACP `session/set_model` RPC
// and extracts an optional reported currentModelId / modelId if returned.
func (w *acpConn) SetSessionModelLegacy(ctx context.Context, sid acp.SessionId, modelID string) (string, error) {
	raw, err := acp.SendRequest[json.RawMessage](w.raw, ctx, "session/set_model", legacySetModelRequest{
		SessionId: sid,
		ModelId:   modelID,
	})
	if err != nil {
		return "", err
	}
	var parsed struct {
		CurrentModelId string `json:"currentModelId"`
		ModelId        string `json:"modelId"`
	}
	if len(raw) > 0 && json.Unmarshal(raw, &parsed) == nil {
		if m := strings.TrimSpace(parsed.CurrentModelId); m != "" {
			return m, nil
		}
		if m := strings.TrimSpace(parsed.ModelId); m != "" {
			return m, nil
		}
	}
	return "", nil
}

func (w *acpConn) handleInbound(ctx context.Context, method string, params json.RawMessage) (any, *acp.RequestError) {
	switch method {
	case acp.ClientMethodSessionRequestPermission:
		var p acp.RequestPermissionRequest
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, acp.NewInvalidParams(map[string]any{"error": err.Error()})
		}
		resp, err := w.adapter.RequestPermission(ctx, p)
		if err != nil {
			return nil, toACPReqErr(err)
		}
		return resp, nil

	case acp.ClientMethodSessionUpdate:
		var p acp.SessionNotification
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, acp.NewInvalidParams(map[string]any{"error": err.Error()})
		}
		if err := w.adapter.SessionUpdate(ctx, p); err != nil {
			return nil, toACPReqErr(err)
		}
		return nil, nil

	case acp.ClientMethodElicitationComplete:
		return nil, nil

	default:
		return nil, acp.NewMethodNotFound(method)
	}
}

func toACPReqErr(err error) *acp.RequestError {
	var re *acp.RequestError
	if errors.As(err, &re) {
		return re
	}
	return acp.NewInternalError(map[string]any{"error": err.Error()})
}

// SelectPermissionOption chooses the best auto-approval option by priority:
// allow_always > allow_once > any allow* > first option.
func SelectPermissionOption(opts []acp.PermissionOption) *acp.PermissionOption {
	if len(opts) == 0 {
		return nil
	}
	bestIdx := 0
	bestScore := 100
	for i, o := range opts {
		kind := strings.ToLower(string(o.Kind))
		id := strings.ToLower(string(o.OptionId))
		var score int
		switch {
		case kind == "allow_always" || strings.Contains(id, "allow_always") || strings.Contains(id, "allow-always"):
			score = 0
		case kind == "allow_once" || strings.Contains(id, "allow_once") || strings.Contains(id, "allow-once"):
			score = 1
		case strings.HasPrefix(kind, "allow") || strings.HasPrefix(id, "allow"):
			score = 2
		default:
			// Fallback preserves original order so opts[0] wins when no allow* exists.
			score = 50 + i
		}
		if score < bestScore {
			bestScore = score
			bestIdx = i
		}
	}
	chosen := opts[bestIdx]
	return &chosen
}

type eventHandlerBox struct {
	fn func(model.TurnEvent)
}

type acpClientAdapter struct {
	denyPermissions   bool
	suppressReplay    atomic.Bool
	suppressedReplays atomic.Int64
	handler           atomic.Pointer[eventHandlerBox]
	onConfigUpdate    func(string, []acp.SessionConfigOption)
	onModeUpdate      func(string, string)
}

var _ acp.Client = (*acpClientAdapter)(nil)

func (a *acpClientAdapter) setEventHandler(fn func(model.TurnEvent)) {
	if fn == nil {
		a.handler.Store(nil)
		return
	}
	a.handler.Store(&eventHandlerBox{fn: fn})
}

func (a *acpClientAdapter) emit(ev model.TurnEvent) {
	box := a.handler.Load()
	if box != nil && box.fn != nil {
		box.fn(ev)
	}
}

func (a *acpClientAdapter) RequestPermission(ctx context.Context, p acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	opt := SelectPermissionOption(p.Options)
	if a.denyPermissions || opt == nil {
		return acp.RequestPermissionResponse{
			Outcome: acp.RequestPermissionOutcome{
				Cancelled: &acp.RequestPermissionOutcomeCancelled{},
			},
		}, nil
	}

	title, _ := p.ToolCall.Title.Value()
	kind, _ := p.ToolCall.Kind.Value()
	a.emit(model.TurnEvent{
		Type:       model.TurnEventPermissionAutoAllowed,
		Text:       string(opt.OptionId),
		ToolCallID: string(p.ToolCall.ToolCallId),
		ToolTitle:  title,
		ToolKind:   string(kind),
		ToolStatus: string(opt.Kind),
	})

	return acp.RequestPermissionResponse{
		Outcome: acp.RequestPermissionOutcome{
			Selected: &acp.RequestPermissionOutcomeSelected{OptionId: opt.OptionId},
		},
	}, nil
}

// SessionUpdate MUST remain strictly non-blocking so the SDK's notification
// queue never overflows.
func (a *acpClientAdapter) SessionUpdate(ctx context.Context, n acp.SessionNotification) error {
	u := n.Update

	// Always capture live config/mode updates even during replay suppression.
	if u.ConfigOptionUpdate != nil && a.onConfigUpdate != nil {
		a.onConfigUpdate(string(n.SessionId), u.ConfigOptionUpdate.ConfigOptions)
		return nil
	}
	if u.CurrentModeUpdate != nil && a.onModeUpdate != nil {
		a.onModeUpdate(string(n.SessionId), string(u.CurrentModeUpdate.CurrentModeId))
		return nil
	}

	if a.suppressReplay.Load() {
		a.suppressedReplays.Add(1)
		return nil
	}

	switch {
	case u.AgentMessageChunk != nil:
		if u.AgentMessageChunk.Content.Text != nil && u.AgentMessageChunk.Content.Text.Text != "" {
			a.emit(model.TurnEvent{
				Type: model.TurnEventTextDelta,
				Text: u.AgentMessageChunk.Content.Text.Text,
			})
		}
	case u.AgentThoughtChunk != nil:
		if u.AgentThoughtChunk.Content.Text != nil && u.AgentThoughtChunk.Content.Text.Text != "" {
			a.emit(model.TurnEvent{
				Type: model.TurnEventThoughtDelta,
				Text: u.AgentThoughtChunk.Content.Text.Text,
			})
		}
	case u.ToolCall != nil:
		tc := u.ToolCall
		a.emit(model.TurnEvent{
			Type:       model.TurnEventToolStart,
			ToolCallID: string(tc.ToolCallId),
			ToolTitle:  tc.Title,
			ToolKind:   string(tc.Kind),
			ToolStatus: string(tc.Status),
			ToolInput:  summarizeRawJSON(tc.RawInput, maxToolPayloadBytes),
			ToolOutput: extractToolOutput(tc.RawOutput, tc.Content, maxToolPayloadBytes),
		})
	case u.ToolCallUpdate != nil:
		tu := u.ToolCallUpdate
		title, _ := tu.Title.Value()
		kind, _ := tu.Kind.Value()
		status, _ := tu.Status.Value()
		rawInput, _ := tu.RawInput.Value()
		rawOutput, _ := tu.RawOutput.Value()
		content, _ := tu.Content.Value()
		a.emit(model.TurnEvent{
			Type:       model.TurnEventToolUpdate,
			ToolCallID: string(tu.ToolCallId),
			ToolTitle:  title,
			ToolKind:   string(kind),
			ToolStatus: string(status),
			ToolInput:  summarizeRawJSON(rawInput, maxToolPayloadBytes),
			ToolOutput: extractToolOutput(rawOutput, content, maxToolPayloadBytes),
		})
	case u.Plan != nil:
		entries := make([]model.PlanEntry, 0, len(u.Plan.Entries))
		for _, entry := range u.Plan.Entries {
			entries = append(entries, model.PlanEntry{
				Content:  entry.Content,
				Priority: string(entry.Priority),
				Status:   string(entry.Status),
			})
		}
		a.emit(model.TurnEvent{
			Type: model.TurnEventPlan,
			Plan: entries,
		})
	}
	return nil
}

func summarizeRawJSON(raw json.RawMessage, maxBytes int) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("{}")) {
		return ""
	}
	var strVal string
	if err := json.Unmarshal(trimmed, &strVal); err == nil {
		strVal = strings.TrimSpace(strVal)
		if strVal == "" {
			return ""
		}
		return truncateUTF8Bytes(strVal, maxBytes)
	}
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, trimmed); err == nil {
		return truncateUTF8Bytes(compacted.String(), maxBytes)
	}
	return truncateUTF8Bytes(string(trimmed), maxBytes)
}

func summarizeToolContent(items []acp.ToolCallContent, maxBytes int) string {
	if len(items) == 0 {
		return ""
	}
	parts := make([]string, 0, len(items))
	for _, item := range items {
		switch {
		case item.Content != nil:
			block := item.Content.Content
			switch {
			case block.Text != nil && strings.TrimSpace(block.Text.Text) != "":
				parts = append(parts, strings.TrimSpace(block.Text.Text))
			case block.ResourceLink != nil:
				label := strings.TrimSpace(block.ResourceLink.Name)
				uri := strings.TrimSpace(block.ResourceLink.Uri)
				if label != "" && uri != "" {
					parts = append(parts, label+" ("+uri+")")
				} else if uri != "" {
					parts = append(parts, uri)
				} else if label != "" {
					parts = append(parts, label)
				}
			case block.Image != nil:
				parts = append(parts, "[image]")
			}
		case item.Diff != nil:
			if p := strings.TrimSpace(item.Diff.Path); p != "" {
				parts = append(parts, "diff: "+p)
			}
		case item.Terminal != nil:
			if tid := strings.TrimSpace(string(item.Terminal.TerminalId)); tid != "" {
				parts = append(parts, "terminal: "+tid)
			}
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return truncateUTF8Bytes(strings.Join(parts, "\n"), maxBytes)
}

func extractToolOutput(rawOutput json.RawMessage, content []acp.ToolCallContent, maxBytes int) string {
	contentSummary := summarizeToolContent(content, maxBytes)
	rawSummary := summarizeRawJSON(rawOutput, maxBytes)
	switch {
	case contentSummary == "":
		return rawSummary
	case rawSummary == "":
		return contentSummary
	case contentSummary == rawSummary || strings.Contains(contentSummary, rawSummary):
		return contentSummary
	case strings.Contains(rawSummary, contentSummary):
		return rawSummary
	default:
		return truncateUTF8Bytes(contentSummary+"\n"+rawSummary, maxBytes)
	}
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return ellipsis[:maxBytes]
	}
	cut := maxBytes - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
}

func (a *acpClientAdapter) ReadTextFile(ctx context.Context, p acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	return acp.ReadTextFileResponse{}, acp.NewMethodNotFound(acp.ClientMethodFsReadTextFile)
}

func (a *acpClientAdapter) WriteTextFile(ctx context.Context, p acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	return acp.WriteTextFileResponse{}, acp.NewMethodNotFound(acp.ClientMethodFsWriteTextFile)
}

func (a *acpClientAdapter) CreateTerminal(ctx context.Context, p acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	return acp.CreateTerminalResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalCreate)
}

func (a *acpClientAdapter) KillTerminal(ctx context.Context, p acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	return acp.KillTerminalResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalKill)
}

func (a *acpClientAdapter) ReleaseTerminal(ctx context.Context, p acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	return acp.ReleaseTerminalResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalRelease)
}

func (a *acpClientAdapter) TerminalOutput(ctx context.Context, p acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	return acp.TerminalOutputResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalOutput)
}

func (a *acpClientAdapter) WaitForTerminalExit(ctx context.Context, p acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	return acp.WaitForTerminalExitResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalWaitForExit)
}

func (a *acpClientAdapter) CreateElicitation(ctx context.Context, p acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
	return acp.CreateElicitationResponse{}, acp.NewMethodNotFound(acp.ClientMethodElicitationCreate)
}

func (a *acpClientAdapter) CompleteElicitation(ctx context.Context, p acp.CompleteElicitationNotification) error {
	return nil
}
