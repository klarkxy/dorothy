package acpclient

import (
	"bufio"
	"context"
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
)

var (
	// ErrNotStarted indicates an operation was called before Start or after Close.
	ErrNotStarted = errors.New("acp client is not running")
	// ErrRestoreUnsupported indicates the agent advertises neither session/resume nor session/load.
	ErrRestoreUnsupported = errors.New("acp agent supports neither session/resume nor session/load")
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

// StartOptions configures spawning and initializing an ACP subprocess.
type StartOptions struct {
	CWD        string
	Config     model.HarnessConfig
	DoroAddr   string
	DoroToken  string
	DoroHome   string
	DoroBinDir string
	ExtraEnv   map[string]string
	Stderr     io.Writer
}

// Capabilities summarizes the agent capabilities discovered during Initialize.
type Capabilities struct {
	ProtocolVersion int
	AgentName       string
	AgentVersion    string
	CanLoad         bool
	CanResume       bool
	CanList         bool
	CanSystemPrompt bool
}

// Client manages a single stdio ACP subprocess and its ClientSideConnection.
type Client struct {
	mu       sync.RWMutex
	promptMu sync.Mutex

	profile  HarnessProfile
	cwd      string
	caps     Capabilities
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	conn     *acp.ClientSideConnection
	adapter  *acpClientAdapter
	procTree *processTree
	waitDone chan struct{}
	alive    atomic.Bool

	stderrMu  sync.Mutex
	stderrBuf strings.Builder
}

var _ SessionRunner = (*Client)(nil)

// NewClient constructs an idle ACP Client ready for Start.
func NewClient() *Client {
	return &Client{}
}

// Start prepares the workspace, launches the ACP subprocess, attaches process-tree
// cleanup, and performs the ACP Initialize handshake.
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

	profile, err := ResolveProfile(opts.Config)
	if err != nil {
		return err
	}

	osEnv := os.Environ()
	baseEnvMap := envSliceToMap(osEnv)
	for k, v := range opts.ExtraEnv {
		baseEnvMap[k] = v
	}

	var profileEnv map[string]string
	if profile.PrepareWorkspace != nil {
		profileEnv, err = profile.PrepareWorkspace(absCWD, baseEnvMap)
		if err != nil {
			return fmt.Errorf("prepare %s workspace: %w", profile.Kind, err)
		}
	}

	mergedOverrides := make(map[string]string, len(opts.ExtraEnv)+len(profileEnv)+3)
	for k, v := range opts.ExtraEnv {
		mergedOverrides[k] = v
	}
	for k, v := range profileEnv {
		mergedOverrides[k] = v
	}
	if opts.DoroAddr != "" {
		mergedOverrides["DORO_ADDR"] = opts.DoroAddr
	}
	if opts.DoroToken != "" {
		mergedOverrides["DORO_TOKEN"] = opts.DoroToken
	}
	if opts.DoroHome != "" {
		mergedOverrides["DORO_HOME"] = opts.DoroHome
	}

	childEnv := buildChildEnv(
		osEnv,
		mergedOverrides,
		opts.DoroBinDir,
		string(os.PathListSeparator),
		runtime.GOOS == "windows",
	)

	exe, args, err := ResolveCommand(profile)
	if err != nil {
		return err
	}

	cmd := exec.Command(exe, args...)
	cmd.Dir = absCWD
	cmd.Env = childEnv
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

	adapter := &acpClientAdapter{}
	conn := acp.NewClientSideConnection(adapter, stdin, stdout)
	conn.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))

	waitDone := make(chan struct{})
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

// NewSession creates a new ACP session and applies the profile's AutoModeID and
// optional modelID/effort config options.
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

	applySessionOptions(callCtx, conn, res.SessionId, profile, modelID, effort)
	return string(res.SessionId), nil
}

// RestoreSession implements D39 session restoration: prefer zero-replay
// session/resume when advertised, otherwise fall back to session/load with
// suppressReplay enabled. On success, it re-applies AutoModeID and model/effort.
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

	if caps.CanResume {
		_, err := conn.ResumeSession(callCtx, acp.ResumeSessionRequest{
			SessionId:  sid,
			Cwd:        absCWD,
			McpServers: []acp.McpServer{},
		})
		if err == nil {
			methodUsed = RestoreMethodResume
		} else {
			restoreErr = fmt.Errorf("acp session/resume failed: %w", err)
		}
	}

	if methodUsed == "" && caps.CanLoad && callCtx.Err() == nil {
		loadErr := func() error {
			adapter.suppressReplay.Store(true)
			defer adapter.suppressReplay.Store(false)
			_, err := conn.LoadSession(callCtx, acp.LoadSessionRequest{
				SessionId:  sid,
				Cwd:        absCWD,
				McpServers: []acp.McpServer{},
			})
			return err
		}()
		if loadErr == nil {
			methodUsed = RestoreMethodLoad
			restoreErr = nil
		} else if restoreErr != nil {
			restoreErr = fmt.Errorf("%v; fallback acp session/load failed: %w", restoreErr, loadErr)
		} else {
			restoreErr = fmt.Errorf("acp session/load failed: %w", loadErr)
		}
	}

	if restoreErr != nil {
		return "", restoreErr
	}

	applySessionOptions(callCtx, conn, sid, profile, modelID, effort)
	return methodUsed, nil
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

// Capabilities returns the agent capabilities captured during Initialize.
func (c *Client) Capabilities() Capabilities {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.caps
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

func (c *Client) snapshotConn() (*acp.ClientSideConnection, HarnessProfile, string, *acpClientAdapter, error) {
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

func applySessionOptions(
	ctx context.Context,
	conn *acp.ClientSideConnection,
	sid acp.SessionId,
	profile HarnessProfile,
	modelID, effort string,
) {
	if profile.AutoModeID != "" && ctx.Err() == nil {
		_, _ = conn.SetSessionMode(ctx, acp.SetSessionModeRequest{
			SessionId: sid,
			ModeId:    acp.SessionModeId(profile.AutoModeID),
		})
	}
	if m := strings.TrimSpace(modelID); m != "" && ctx.Err() == nil {
		optID := profile.ModelOptionID
		if optID == "" {
			optID = "model"
		}
		_, _ = conn.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{
			ValueId: &acp.SetSessionConfigOptionValueId{
				SessionId: sid,
				ConfigId:  acp.SessionConfigId(optID),
				Value:     acp.SessionConfigValueId(m),
			},
		})
	}
	if e := strings.TrimSpace(effort); e != "" && ctx.Err() == nil {
		optID := profile.EffortOptID
		if optID == "" {
			optID = "effort"
		}
		_, _ = conn.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{
			ValueId: &acp.SetSessionConfigOptionValueId{
				SessionId: sid,
				ConfigId:  acp.SessionConfigId(optID),
				Value:     acp.SessionConfigValueId(e),
			},
		})
	}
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
		score := 50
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
	suppressReplay    atomic.Bool
	suppressedReplays atomic.Int64
	handler           atomic.Pointer[eventHandlerBox]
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
	if opt == nil {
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

// SessionUpdate MUST remain strictly non-blocking so the SDK's 1024-entry
// notification queue never overflows.
func (a *acpClientAdapter) SessionUpdate(ctx context.Context, n acp.SessionNotification) error {
	if a.suppressReplay.Load() {
		a.suppressedReplays.Add(1)
		return nil
	}

	u := n.Update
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
		})
	case u.ToolCallUpdate != nil:
		tu := u.ToolCallUpdate
		title, _ := tu.Title.Value()
		kind, _ := tu.Kind.Value()
		status, _ := tu.Status.Value()
		a.emit(model.TurnEvent{
			Type:       model.TurnEventToolUpdate,
			ToolCallID: string(tu.ToolCallId),
			ToolTitle:  title,
			ToolKind:   string(kind),
			ToolStatus: string(status),
		})
	}
	return nil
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
