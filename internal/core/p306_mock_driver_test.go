package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
)

const p306MockDriverVersion = "1.0.0-p306-mock"

// p306ExecutionWindow captures exact prompt boundaries to prove genuine
// overlapping execution between controlled tasks (V3-06, D158).
type p306ExecutionWindow struct {
	Tag        string            `json:"tag"`
	Harness    model.HarnessKind `json:"harness"`
	Model      string            `json:"model"`
	SessionID  string            `json:"session_id"`
	CWD        string            `json:"cwd"`
	StartedAt  time.Time         `json:"started_at"`
	FinishedAt time.Time         `json:"finished_at"`
}

type p306PromptRule struct {
	blockCh  <-chan struct{}
	reply    string
	onPrompt func(ctx context.Context, opts acpclient.StartOptions, sessionID, text string) (string, error)
}

// p306ProtocolMockDriver speaks protocol-shaped ACP JSON-RPC over an in-memory
// io.Pipe (Initialize, session/new, session/fork, session/resume, session/load,
// session/prompt, session/update, session/set_config_option, session/cancel)
// while recording exact execution windows, concurrency peaks, and wake counts.
type p306ProtocolMockDriver struct {
	mu              sync.Mutex
	canFork         bool
	canResume       bool
	canLoad         bool
	sessSeq         atomic.Int32
	runnerStarts    atomic.Int32
	aliveRunners    atomic.Int32
	activePrompts   atomic.Int32
	peakPrompts     atomic.Int32
	totalPrompts    atomic.Int32
	restoreCalls    atomic.Int32
	rules           map[string]p306PromptRule
	enteredByToken  map[string]chan struct{}
	windows         []p306ExecutionWindow
	modelSamplesMap map[string]int
}

func newP306ProtocolMockDriver() *p306ProtocolMockDriver {
	return &p306ProtocolMockDriver{
		canFork:         true,
		canResume:       true,
		canLoad:         true,
		rules:           make(map[string]p306PromptRule),
		enteredByToken:  make(map[string]chan struct{}),
		modelSamplesMap: make(map[string]int),
	}
}

func (d *p306ProtocolMockDriver) setRule(token string, rule p306PromptRule) <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.rules[token] = rule
	ch := make(chan struct{})
	d.enteredByToken[token] = ch
	return ch
}

func (d *p306ProtocolMockDriver) windowByTag(tag string) (p306ExecutionWindow, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := len(d.windows) - 1; i >= 0; i-- {
		if d.windows[i].Tag == tag {
			return d.windows[i], true
		}
	}
	return p306ExecutionWindow{}, false
}

func (d *p306ProtocolMockDriver) modelSamples() map[string]int {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]int, len(d.modelSamplesMap))
	for k, v := range d.modelSamplesMap {
		out[k] = v
	}
	return out
}

func (d *p306ProtocolMockDriver) newRunner() acpclient.SessionRunner {
	return &p306ProtocolMockRunner{driver: d}
}

type p306ProtocolMockRunner struct {
	driver      *p306ProtocolMockDriver
	mu          sync.RWMutex
	alive       atomic.Bool
	opts        acpclient.StartOptions
	caps        acpclient.Capabilities
	meta        acpclient.ProbeResult
	clientConn  *acp.Connection
	agentConn   *acp.Connection
	c2aR        *io.PipeReader
	c2aW        *io.PipeWriter
	a2cR        *io.PipeReader
	a2cW        *io.PipeWriter
	eventMu     sync.RWMutex
	onTurnEvent func(model.TurnEvent)
}

var (
	_ acpclient.SessionRunner           = (*p306ProtocolMockRunner)(nil)
	_ acpclient.SessionForker           = (*p306ProtocolMockRunner)(nil)
	_ acpclient.SessionMetadataProvider = (*p306ProtocolMockRunner)(nil)
	_ acpclient.EffortSetter            = (*p306ProtocolMockRunner)(nil)
)

func (r *p306ProtocolMockRunner) Start(ctx context.Context, opts acpclient.StartOptions) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	c2aR, c2aW := io.Pipe()
	a2cR, a2cW := io.Pipe()

	var agentConn *acp.Connection
	agentConn = acp.NewConnection(func(hCtx context.Context, method string, params json.RawMessage) (any, *acp.RequestError) {
		switch method {
		case acp.AgentMethodInitialize:
			caps := acp.AgentCapabilities{LoadSession: r.driver.canLoad}
			if r.driver.canResume {
				caps.SessionCapabilities.Resume = &acp.SessionResumeCapabilities{}
			}
			if r.driver.canFork {
				caps.SessionCapabilities.Fork = &acp.SessionForkCapabilities{}
			}
			return acp.InitializeResponse{
				ProtocolVersion: acp.ProtocolVersionNumber,
				AgentInfo: &acp.Implementation{
					Name:    "p306-mock-" + string(opts.Config.Kind),
					Version: p306MockDriverVersion,
				},
				AgentCapabilities: caps,
			}, nil

		case acp.AgentMethodSessionNew, "session/fork":
			prefix := "acp-p306"
			if method == "session/fork" {
				prefix = "acp-p306-fork"
			}
			sid := fmt.Sprintf("%s-%s-%03d", prefix, opts.Config.Kind, r.driver.sessSeq.Add(1))
			effModel := firstNonEmptyString(opts.Config.Model, "claude-sonnet-4")
			effEffort := firstNonEmptyString(opts.Config.Effort, "medium")
			return map[string]any{
				"sessionId": sid,
				"models": map[string]any{
					"currentModelId":  effModel,
					"availableModels": []map[string]any{{"modelId": effModel, "name": effModel}},
				},
				"configOptions": []map[string]any{
					{"id": "effort", "name": "Effort", "category": "thought_level", "type": "select", "currentValue": effEffort},
				},
			}, nil

		case acp.AgentMethodSessionResume, acp.AgentMethodSessionLoad:
			r.driver.restoreCalls.Add(1)
			return map[string]any{}, nil

		case acp.AgentMethodSessionSetConfigOption:
			return acp.SetSessionConfigOptionResponse{}, nil

		case acp.AgentMethodSessionPrompt:
			var pReq acp.PromptRequest
			_ = json.Unmarshal(params, &pReq)
			var sb strings.Builder
			for _, blk := range pReq.Prompt {
				if blk.Text != nil {
					sb.WriteString(blk.Text.Text)
				}
			}
			txt := sb.String()
			sid := string(pReq.SessionId)

			cur := r.driver.activePrompts.Add(1)
			for {
				prev := r.driver.peakPrompts.Load()
				if cur <= prev || r.driver.peakPrompts.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer r.driver.activePrompts.Add(-1)
			r.driver.totalPrompts.Add(1)

			startedAt := time.Now()
			var matchedTok string
			var rule p306PromptRule
			var enteredCh chan struct{}
			r.driver.mu.Lock()
			sampleKey := fmt.Sprintf("%s/%s", opts.Config.Kind, firstNonEmptyString(opts.Config.Model, "default"))
			r.driver.modelSamplesMap[sampleKey]++
			bestIdx := -1
			for tok, candidate := range r.driver.rules {
				idx := strings.LastIndex(txt, tok)
				if idx < 0 {
					continue
				}
				if idx > bestIdx ||
					(idx == bestIdx && len(tok) > len(matchedTok)) ||
					(idx == bestIdx && len(tok) == len(matchedTok) && tok < matchedTok) {
					bestIdx = idx
					matchedTok = tok
					rule = candidate
				}
			}
			if matchedTok != "" {
				enteredCh = r.driver.enteredByToken[matchedTok]
			}
			r.driver.mu.Unlock()

			if enteredCh != nil {
				select {
				case <-enteredCh:
				default:
					close(enteredCh)
				}
			}
			if rule.blockCh != nil {
				select {
				case <-rule.blockCh:
				case <-hCtx.Done():
					return nil, acp.NewInternalError(hCtx.Err().Error())
				}
			}
			reply := rule.reply
			if rule.onPrompt != nil {
				custom, err := rule.onPrompt(hCtx, opts, sid, txt)
				if err != nil {
					r.recordWindow(matchedTok, opts, sid, startedAt, time.Now())
					if errors.Is(err, ErrTurnYielded) {
						return nil, acp.NewInternalError("P306_ERR_TURN_YIELDED")
					}
					return nil, acp.NewInternalError(err.Error())
				}
				if strings.TrimSpace(custom) != "" {
					reply = custom
				}
			}
			if strings.TrimSpace(reply) == "" {
				reply = fmt.Sprintf("p306-mock(%s/%s) ok on %s", opts.Config.Kind, opts.Config.Model, sid)
			}
			r.recordWindow(matchedTok, opts, sid, startedAt, time.Now())

			_ = agentConn.SendNotification(hCtx, acp.ClientMethodSessionUpdate, acp.SessionNotification{
				SessionId: pReq.SessionId,
				Update:    acp.UpdateAgentMessageText(reply),
			})
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil

		default:
			return map[string]any{}, nil
		}
	}, a2cW, c2aR)

	clientConn := acp.NewConnection(func(hCtx context.Context, method string, params json.RawMessage) (any, *acp.RequestError) {
		if method == acp.ClientMethodSessionUpdate {
			var notif acp.SessionNotification
			if err := json.Unmarshal(params, &notif); err == nil {
				r.eventMu.RLock()
				cb := r.onTurnEvent
				r.eventMu.RUnlock()
				if cb != nil && notif.Update.AgentMessageChunk != nil && notif.Update.AgentMessageChunk.Content.Text != nil {
					cb(model.TurnEvent{Type: model.TurnEventTextDelta, Text: notif.Update.AgentMessageChunk.Content.Text.Text})
				}
			}
		}
		return map[string]any{}, nil
	}, c2aW, a2cR)

	agentConn.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	clientConn.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))

	initCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	initRes, err := acp.SendRequest[acp.InitializeResponse](clientConn, initCtx, acp.AgentMethodInitialize, acp.InitializeRequest{
		ProtocolVersion: acp.ProtocolVersionNumber,
		ClientInfo:      &acp.Implementation{Name: "dorothy-p306-acceptance", Version: p306MockDriverVersion},
	})
	if err != nil {
		_ = c2aW.Close()
		_ = a2cW.Close()
		_ = c2aR.Close()
		_ = a2cR.Close()
		return err
	}

	r.mu.Lock()
	r.opts = opts
	r.clientConn = clientConn
	r.agentConn = agentConn
	r.c2aR, r.c2aW, r.a2cR, r.a2cW = c2aR, c2aW, a2cR, a2cW
	r.caps = acpclient.Capabilities{
		ProtocolVersion: int(initRes.ProtocolVersion),
		AgentName:       initRes.AgentInfo.Name,
		AgentVersion:    initRes.AgentInfo.Version,
		CanLoad:         initRes.AgentCapabilities.LoadSession,
		CanResume:       initRes.AgentCapabilities.SessionCapabilities.Resume != nil,
		CanFork:         initRes.AgentCapabilities.SessionCapabilities.Fork != nil,
	}
	r.meta = acpclient.ProbeResult{
		CurrentModel:        firstNonEmptyString(opts.Config.Model, "claude-sonnet-4"),
		CurrentEffort:       firstNonEmptyString(opts.Config.Effort, "medium"),
		LoginEnvFingerprint: "fp-p306-" + string(opts.Config.Kind),
	}
	r.mu.Unlock()
	if r.alive.CompareAndSwap(false, true) {
		r.driver.runnerStarts.Add(1)
		r.driver.aliveRunners.Add(1)
	}
	return nil
}

func (r *p306ProtocolMockRunner) recordWindow(tag string, opts acpclient.StartOptions, sid string, start, end time.Time) {
	r.driver.mu.Lock()
	r.driver.windows = append(r.driver.windows, p306ExecutionWindow{
		Tag: tag, Harness: opts.Config.Kind, Model: opts.Config.Model,
		SessionID: sid, CWD: opts.CWD, StartedAt: start, FinishedAt: end,
	})
	r.driver.mu.Unlock()
}

func (r *p306ProtocolMockRunner) NewSession(ctx context.Context, cwd, modelID, effort string) (string, error) {
	r.mu.RLock()
	conn := r.clientConn
	r.mu.RUnlock()
	if !r.alive.Load() || conn == nil {
		return "", acpclient.ErrNotStarted
	}
	raw, err := acp.SendRequest[map[string]any](conn, ctx, acp.AgentMethodSessionNew, acp.NewSessionRequest{
		Cwd:        cwd,
		McpServers: []acp.McpServer{},
	})
	if err != nil {
		return "", err
	}
	sid, _ := raw["sessionId"].(string)
	r.mu.Lock()
	if strings.TrimSpace(modelID) != "" {
		r.meta.CurrentModel = strings.TrimSpace(modelID)
	}
	r.mu.Unlock()
	return sid, nil
}

func (r *p306ProtocolMockRunner) ForkSession(ctx context.Context, sourceSessionID, cwd, modelID, effort string) (string, error) {
	r.mu.RLock()
	conn := r.clientConn
	r.mu.RUnlock()
	if !r.alive.Load() || conn == nil {
		return "", acpclient.ErrNotStarted
	}
	raw, err := acp.SendRequest[map[string]any](conn, ctx, "session/fork", map[string]any{
		"sessionId": sourceSessionID,
		"cwd":       cwd,
	})
	if err != nil {
		return "", err
	}
	sid, _ := raw["sessionId"].(string)
	return sid, nil
}

func (r *p306ProtocolMockRunner) RestoreSession(ctx context.Context, sessionID, cwd, modelID, effort string) (string, error) {
	r.mu.RLock()
	conn := r.clientConn
	r.mu.RUnlock()
	if !r.alive.Load() || conn == nil {
		return "", acpclient.ErrNotStarted
	}
	if _, err := acp.SendRequest[map[string]any](conn, ctx, acp.AgentMethodSessionResume, map[string]any{
		"sessionId": sessionID,
		"cwd":       cwd,
	}); err != nil {
		return "", err
	}
	return acpclient.RestoreMethodResume, nil
}

func (r *p306ProtocolMockRunner) Prompt(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
	r.mu.RLock()
	conn := r.clientConn
	r.mu.RUnlock()
	if !r.alive.Load() || conn == nil {
		return "", acpclient.ErrNotStarted
	}
	r.eventMu.Lock()
	r.onTurnEvent = onEvent
	r.eventMu.Unlock()
	defer func() {
		r.eventMu.Lock()
		r.onTurnEvent = nil
		r.eventMu.Unlock()
	}()
	resp, err := acp.SendRequest[acp.PromptResponse](conn, ctx, acp.AgentMethodSessionPrompt, acp.PromptRequest{
		SessionId: acp.SessionId(sessionID),
		Prompt:    []acp.ContentBlock{acp.TextBlock(text)},
	})
	if err != nil {
		if strings.Contains(err.Error(), "P306_ERR_TURN_YIELDED") {
			return "", ErrTurnYielded
		}
		return "", err
	}
	return string(resp.StopReason), nil
}

func (r *p306ProtocolMockRunner) Cancel(ctx context.Context, sessionID string) error {
	r.mu.RLock()
	conn := r.clientConn
	r.mu.RUnlock()
	if !r.alive.Load() || conn == nil {
		return nil
	}
	return conn.SendNotification(ctx, acp.AgentMethodSessionCancel, acp.CancelNotification{SessionId: acp.SessionId(sessionID)})
}

func (r *p306ProtocolMockRunner) SetEffort(ctx context.Context, sessionID, effort string) error {
	return nil
}

func (r *p306ProtocolMockRunner) Capabilities() acpclient.Capabilities {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.caps
}

func (r *p306ProtocolMockRunner) SessionMetadata() acpclient.ProbeResult {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.meta
}

func (r *p306ProtocolMockRunner) Alive() bool { return r.alive.Load() }

func (r *p306ProtocolMockRunner) Close() error {
	if r.alive.CompareAndSwap(true, false) {
		r.driver.aliveRunners.Add(-1)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range []io.Closer{r.c2aW, r.a2cW, r.c2aR, r.a2cR} {
		if c != nil {
			_ = c.Close()
		}
	}
	return nil
}

// p306AcceptanceMetrics records all concrete P3-06 / V3-06 metrics & D158 boundaries.
type p306AcceptanceMetrics struct {
	MockDriverVersion         string                   `json:"mock_driver_version"`
	TaskModelSamples          map[string]int           `json:"task_model_samples"`
	OverlapTaskA              p306ExecutionWindow      `json:"overlap_task_a"`
	OverlapTaskB              p306ExecutionWindow      `json:"overlap_task_b"`
	OverlapDurationMs         float64                  `json:"overlap_duration_ms"`
	Overlapped                bool                     `json:"overlapped"`
	PeakBackgroundActive      int                      `json:"peak_background_active"`
	PeakTotalActive           int                      `json:"peak_total_active"`
	PeakResidentProcesses     int                      `json:"peak_resident_processes"`
	SlotsAcquiredBeforeStop   uint64                   `json:"slots_acquired_before_stop"`
	SlotsReleasedBeforeStop   uint64                   `json:"slots_released_before_stop"`
	SlotsReleasedByYield      uint64                   `json:"slots_released_by_yield"`
	SlotsLeakedBeforeStop     int64                    `json:"slots_leaked_before_stop"`
	SlotsLeakedAfterRestart   int64                    `json:"slots_leaked_after_restart"`
	ForegroundFirstResponseMs int64                    `json:"foreground_first_response_ms"`
	TotalACPWakes             int32                    `json:"total_acp_wakes"`
	WaitTickets               model.WaitTicketCounters `json:"wait_tickets"`
	ReminderTriggers          int                      `json:"reminder_triggers"`
	ManagedWrites             []string                 `json:"managed_writes"`
	ArtifactLocations         []string                 `json:"artifact_locations"`
	PublishAuthorized         bool                     `json:"publish_authorized"`
	D158PendingRealChecks     []string                 `json:"d158_pending_real_checks"`
}

func startP306Engine(t *testing.T, dataDir string, driver *p306ProtocolMockDriver, clk *controllableClock) *Engine {
	t.Helper()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	cfg.WorkspaceDir = filepath.Join(dataDir, "workspace")
	cfg.Harness = model.HarnessConfig{
		Kind:   model.HarnessClaude,
		Model:  "claude-sonnet-4",
		Effort: "medium",
	}

	claudePol := p210PolicyAllowAutonomous(string(model.HarnessClaude), model.ModelPermissionRule{
		ModelID: "claude-sonnet-4", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(true),
	})
	claudePol.LoginEnvFingerprint = "fp-p306-claude"

	codexPol := p210PolicyAllowAutonomous(string(model.HarnessCodex), model.ModelPermissionRule{
		ModelID: "gpt-5.3-codex", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(true),
	})
	codexPol.LoginEnvFingerprint = "fp-p306-codex"

	geminiPol := p210PolicyAllowAutonomous(string(model.HarnessGemini), model.ModelPermissionRule{
		ModelID: "gemini-manual-only", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(false),
	})
	geminiPol.LoginEnvFingerprint = "fp-p306-gemini"

	cfg.HarnessPolicies = map[string]model.HarnessPolicy{
		string(model.HarnessClaude): claudePol,
		string(model.HarnessCodex):  codexPol,
		string(model.HarnessGemini): geminiPol,
	}

	opts := EngineOptions{
		Config:            cfg,
		ConfigPath:        filepath.Join(dataDir, "config.json"),
		NewACPClient:      driver.newRunner,
		SchedulerInterval: 24 * time.Hour,
		DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	}
	if clk != nil {
		opts.Now = clk.Now
	}

	eng, err := NewEngine(opts)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	concCfg := DefaultConcurrencyConfig()
	concCfg.ReservedForegroundSlots = 1
	concCfg.MaxBackgroundActiveTurns = 2
	concCfg.MaxIdleResidentProcesses = 4
	eng.SetConcurrencyConfig(concCfg)
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	eng.RecordHarnessAvailability(string(model.HarnessClaude), model.AvailabilityAvailable, "")
	eng.RecordHarnessAvailability(string(model.HarnessCodex), model.AvailabilityAvailable, "")
	return eng
}

func p306HTTPDo(t *testing.T, addr, token, clientID, method, path string, body any) (*http.Response, []byte) {
	t.Helper()
	var reqBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", method, path, err)
		}
		reqBody = strings.NewReader(string(b))
	}
	req, err := http.NewRequest(method, addr+path, reqBody)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if clientID != "" {
		req.Header.Set("X-Dorothy-Client-Id", clientID)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("http %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}
