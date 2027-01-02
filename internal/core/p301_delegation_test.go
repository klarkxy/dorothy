package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
)

// --- Protocol-Shaped Mock ACP Driver (D145 / D158) ---
//
// p301ProtocolMockRunner runs a real github.com/coder/acp-go-sdk JSON-RPC connection over
// an in-memory io.Pipe pair, speaking protocol-shaped Initialize, session/new, session/fork,
// session/resume, session/load, session/prompt (+ streaming session/update notifications),
// session/set_config_option, and session/cancel messages — while also supporting live HTTP
// calls to Core's 127.0.0.1 doro IPC server using the injected restricted StartOptions.DorothyToken.

type p301MockDriverSpec struct {
	mu               sync.Mutex
	canFork          bool
	canResume        bool
	canLoad          bool
	startErr         error
	newSessionErr    error
	actualModel      string // overrides requested model when non-empty (to simulate silent fallback)
	actualEffort     string
	loginFingerprint string
	sessSeq          atomic.Int32
	forkRPCCount     atomic.Int32
	newRPCCount      atomic.Int32
	promptCalls      []p301PromptRecord
	startOptsHistory []acpclient.StartOptions
	onPrompt         func(ctx context.Context, opts acpclient.StartOptions, sessionID, text string) (string, []model.TurnEvent, error)
}

type p301PromptRecord struct {
	SessionID    string
	Text         string
	Harness      model.HarnessKind
	Model        string
	CWD          string
	DorothyToken string
}

func (s *p301MockDriverSpec) newRunner() acpclient.SessionRunner {
	return &p301ProtocolMockRunner{spec: s}
}

func (s *p301MockDriverSpec) promptsForSession(sessID string) []p301PromptRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []p301PromptRecord
	for _, r := range s.promptCalls {
		if r.SessionID == sessID {
			out = append(out, r)
		}
	}
	return out
}

func (s *p301MockDriverSpec) setFailure(startErr, newSessErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startErr = startErr
	s.newSessionErr = newSessErr
}

func (s *p301MockDriverSpec) setActualModel(m string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.actualModel = m
}

func (s *p301MockDriverSpec) setLoginFingerprint(fp string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loginFingerprint = fp
}

type p301ProtocolMockRunner struct {
	spec *p301MockDriverSpec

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
	_ acpclient.SessionRunner           = (*p301ProtocolMockRunner)(nil)
	_ acpclient.SessionForker           = (*p301ProtocolMockRunner)(nil)
	_ acpclient.SessionMetadataProvider = (*p301ProtocolMockRunner)(nil)
	_ acpclient.EffortSetter            = (*p301ProtocolMockRunner)(nil)
)

func (r *p301ProtocolMockRunner) Start(ctx context.Context, opts acpclient.StartOptions) error {
	r.spec.mu.Lock()
	startErr := r.spec.startErr
	canFork := r.spec.canFork
	canResume := r.spec.canResume
	canLoad := r.spec.canLoad
	loginFP := r.spec.loginFingerprint
	r.spec.startOptsHistory = append(r.spec.startOptsHistory, opts)
	r.spec.mu.Unlock()

	if startErr != nil {
		return startErr
	}

	c2aR, c2aW := io.Pipe()
	a2cR, a2cW := io.Pipe()

	var agentConn *acp.Connection
	agentConn = acp.NewConnection(func(hCtx context.Context, method string, params json.RawMessage) (any, *acp.RequestError) {
		switch method {
		case acp.AgentMethodInitialize:
			caps := acp.AgentCapabilities{LoadSession: canLoad}
			if canResume {
				caps.SessionCapabilities.Resume = &acp.SessionResumeCapabilities{}
			}
			if canFork {
				caps.SessionCapabilities.Fork = &acp.SessionForkCapabilities{}
			}
			return acp.InitializeResponse{
				ProtocolVersion: acp.ProtocolVersionNumber,
				AgentInfo: &acp.Implementation{
					Name:    "p301-mock-" + string(opts.Config.Kind),
					Version: "1.0.0-mock",
				},
				AgentCapabilities: caps,
			}, nil

		case acp.AgentMethodSessionNew:
			r.spec.mu.Lock()
			nsErr := r.spec.newSessionErr
			overrideModel := r.spec.actualModel
			overrideEffort := r.spec.actualEffort
			r.spec.mu.Unlock()
			if nsErr != nil {
				return nil, acp.NewInternalError(nsErr.Error())
			}
			r.spec.newRPCCount.Add(1)
			sid := fmt.Sprintf("acp-p301-%s-%03d", opts.Config.Kind, r.spec.sessSeq.Add(1))
			effModel := firstNonEmptyString(overrideModel, opts.Config.Model, "mock-model")
			effEffort := firstNonEmptyString(overrideEffort, opts.Config.Effort, "medium")
			return map[string]any{
				"sessionId": sid,
				"models": map[string]any{
					"currentModelId": effModel,
					"availableModels": []map[string]any{
						{"modelId": effModel, "name": effModel},
					},
				},
				"configOptions": []map[string]any{
					{
						"id":           "effort",
						"name":         "Effort",
						"category":     "thought_level",
						"type":         "select",
						"currentValue": effEffort,
						"options": []map[string]any{
							{"value": "low", "name": "Low"},
							{"value": "medium", "name": "Medium"},
							{"value": "high", "name": "High"},
						},
					},
				},
			}, nil

		case "session/fork":
			r.spec.mu.Lock()
			overrideModel := r.spec.actualModel
			overrideEffort := r.spec.actualEffort
			r.spec.mu.Unlock()
			r.spec.forkRPCCount.Add(1)
			sid := fmt.Sprintf("acp-p301-fork-%s-%03d", opts.Config.Kind, r.spec.sessSeq.Add(1))
			effModel := firstNonEmptyString(overrideModel, opts.Config.Model, "mock-model")
			effEffort := firstNonEmptyString(overrideEffort, opts.Config.Effort, "medium")
			return map[string]any{
				"sessionId": sid,
				"models": map[string]any{
					"currentModelId": effModel,
					"availableModels": []map[string]any{
						{"modelId": effModel, "name": effModel},
					},
				},
				"configOptions": []map[string]any{
					{
						"id":           "effort",
						"name":         "Effort",
						"category":     "thought_level",
						"type":         "select",
						"currentValue": effEffort,
					},
				},
			}, nil

		case acp.AgentMethodSessionResume, acp.AgentMethodSessionLoad:
			return map[string]any{}, nil

		case acp.AgentMethodSessionSetConfigOption:
			return acp.SetSessionConfigOptionResponse{}, nil

		case acp.AgentMethodSessionPrompt:
			var pReq acp.PromptRequest
			_ = json.Unmarshal(params, &pReq)
			var promptText strings.Builder
			for _, blk := range pReq.Prompt {
				if blk.Text != nil {
					promptText.WriteString(blk.Text.Text)
				}
			}
			txt := promptText.String()
			sid := string(pReq.SessionId)

			r.spec.mu.Lock()
			r.spec.promptCalls = append(r.spec.promptCalls, p301PromptRecord{
				SessionID:    sid,
				Text:         txt,
				Harness:      opts.Config.Kind,
				Model:        opts.Config.Model,
				CWD:          opts.CWD,
				DorothyToken: opts.DorothyToken,
			})
			promptFn := r.spec.onPrompt
			r.spec.mu.Unlock()

			reply := fmt.Sprintf("mock-acp(%s/%s) completed on %s", opts.Config.Kind, opts.Config.Model, sid)
			var extraEvents []model.TurnEvent
			if promptFn != nil {
				customReply, evs, pErr := promptFn(hCtx, opts, sid, txt)
				if pErr != nil {
					return nil, acp.NewInternalError(pErr.Error())
				}
				if strings.TrimSpace(customReply) != "" {
					reply = customReply
				}
				extraEvents = evs
			}

			for _, ev := range extraEvents {
				if ev.Type == model.TurnEventToolStart {
					_ = agentConn.SendNotification(hCtx, acp.ClientMethodSessionUpdate, acp.SessionNotification{
						SessionId: pReq.SessionId,
						Update: acp.SessionUpdate{
							ToolCall: &acp.SessionUpdateToolCall{
								ToolCallId: acp.ToolCallId(firstNonEmptyString(ev.ToolCallID, "tc-1")),
								Title:      firstNonEmptyString(ev.ToolTitle, "mock-tool"),
								Kind:       acp.ToolKind(firstNonEmptyString(ev.ToolKind, "execute")),
								Status:     acp.ToolCallStatusInProgress,
							},
						},
					})
				}
			}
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
				if cb != nil {
					if notif.Update.AgentMessageChunk != nil && notif.Update.AgentMessageChunk.Content.Text != nil {
						cb(model.TurnEvent{
							Type: model.TurnEventTextDelta,
							Text: notif.Update.AgentMessageChunk.Content.Text.Text,
						})
					}
					if notif.Update.ToolCall != nil {
						cb(model.TurnEvent{
							Type:       model.TurnEventToolStart,
							ToolCallID: string(notif.Update.ToolCall.ToolCallId),
							ToolTitle:  notif.Update.ToolCall.Title,
							ToolKind:   string(notif.Update.ToolCall.Kind),
						})
					}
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
		ClientInfo:      &acp.Implementation{Name: "dorothy-test", Version: "0.1.0"},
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
	r.c2aR, r.c2aW = c2aR, c2aW
	r.a2cR, r.a2cW = a2cR, a2cW
	r.caps = acpclient.Capabilities{
		ProtocolVersion: int(initRes.ProtocolVersion),
		CanLoad:         initRes.AgentCapabilities.LoadSession,
		CanResume:       initRes.AgentCapabilities.SessionCapabilities.Resume != nil,
		CanFork:         initRes.AgentCapabilities.SessionCapabilities.Fork != nil,
	}
	if initRes.AgentInfo != nil {
		r.caps.AgentName = initRes.AgentInfo.Name
		r.caps.AgentVersion = initRes.AgentInfo.Version
	}
	r.meta = acpclient.ProbeResult{
		LoginEnvFingerprint: firstNonEmptyString(loginFP, "mock-fp-"+string(opts.Config.Kind)),
	}
	r.alive.Store(true)
	r.mu.Unlock()
	return nil
}

func (r *p301ProtocolMockRunner) NewSession(ctx context.Context, cwd, modelID, effort string) (string, error) {
	r.mu.RLock()
	conn := r.clientConn
	r.mu.RUnlock()
	if conn == nil || !r.alive.Load() {
		return "", acpclient.ErrNotStarted
	}
	raw, err := acp.SendRequest[json.RawMessage](conn, ctx, acp.AgentMethodSessionNew, acp.NewSessionRequest{
		Cwd:        cwd,
		McpServers: []acp.McpServer{},
	})
	if err != nil {
		return "", err
	}
	return r.captureSessionResponse(raw, modelID, effort)
}

func (r *p301ProtocolMockRunner) ForkSession(ctx context.Context, sourceSessionID, cwd, modelID, effort string) (string, error) {
	if !r.Capabilities().CanFork {
		return "", acpclient.ErrForkUnsupported
	}
	r.mu.RLock()
	conn := r.clientConn
	r.mu.RUnlock()
	if conn == nil || !r.alive.Load() {
		return "", acpclient.ErrNotStarted
	}
	raw, err := acp.SendRequest[json.RawMessage](conn, ctx, "session/fork", acp.UnstableForkSessionRequest{
		SessionId:  acp.SessionId(sourceSessionID),
		Cwd:        cwd,
		McpServers: []acp.McpServer{},
	})
	if err != nil {
		return "", err
	}
	return r.captureSessionResponse(raw, modelID, effort)
}

func (r *p301ProtocolMockRunner) captureSessionResponse(raw json.RawMessage, requestedModel, requestedEffort string) (string, error) {
	var parsed struct {
		SessionId string `json:"sessionId"`
		Models    *struct {
			CurrentModelId string `json:"currentModelId"`
		} `json:"models"`
		ConfigOptions []struct {
			ID           string `json:"id"`
			CurrentValue string `json:"currentValue"`
		} `json:"configOptions"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", err
	}
	actualModel := requestedModel
	if parsed.Models != nil && strings.TrimSpace(parsed.Models.CurrentModelId) != "" {
		actualModel = strings.TrimSpace(parsed.Models.CurrentModelId)
	}
	actualEffort := requestedEffort
	for _, opt := range parsed.ConfigOptions {
		if opt.ID == "effort" && strings.TrimSpace(opt.CurrentValue) != "" {
			actualEffort = strings.TrimSpace(opt.CurrentValue)
		}
	}
	r.mu.Lock()
	r.meta.CurrentModel = actualModel
	r.meta.CurrentEffort = actualEffort
	r.mu.Unlock()
	return strings.TrimSpace(parsed.SessionId), nil
}

func (r *p301ProtocolMockRunner) RestoreSession(ctx context.Context, sessionID, cwd, modelID, effort string) (string, error) {
	caps := r.Capabilities()
	if !caps.CanResume && !caps.CanLoad {
		return "", acpclient.ErrRestoreUnsupported
	}
	r.mu.RLock()
	conn := r.clientConn
	r.mu.RUnlock()
	if conn == nil || !r.alive.Load() {
		return "", acpclient.ErrNotStarted
	}
	var method string
	var err error
	if caps.CanResume {
		_, err = acp.SendRequest[json.RawMessage](conn, ctx, acp.AgentMethodSessionResume, acp.ResumeSessionRequest{
			SessionId:  acp.SessionId(sessionID),
			Cwd:        cwd,
			McpServers: []acp.McpServer{},
		})
		method = acpclient.RestoreMethodResume
	} else {
		_, err = acp.SendRequest[json.RawMessage](conn, ctx, acp.AgentMethodSessionLoad, acp.LoadSessionRequest{
			SessionId:  acp.SessionId(sessionID),
			Cwd:        cwd,
			McpServers: []acp.McpServer{},
		})
		method = acpclient.RestoreMethodLoad
	}
	if err == nil {
		r.mu.Lock()
		if strings.TrimSpace(modelID) != "" {
			r.meta.CurrentModel = strings.TrimSpace(modelID)
		}
		if strings.TrimSpace(effort) != "" {
			r.meta.CurrentEffort = strings.TrimSpace(effort)
		}
		r.mu.Unlock()
	}
	return method, err
}

func (r *p301ProtocolMockRunner) Prompt(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
	r.mu.RLock()
	conn := r.clientConn
	r.mu.RUnlock()
	if conn == nil || !r.alive.Load() {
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
		return "", err
	}
	return string(resp.StopReason), nil
}

func (r *p301ProtocolMockRunner) Cancel(ctx context.Context, sessionID string) error {
	r.mu.RLock()
	conn := r.clientConn
	r.mu.RUnlock()
	if conn == nil || !r.alive.Load() {
		return nil
	}
	return conn.SendNotification(ctx, acp.AgentMethodSessionCancel, acp.CancelNotification{
		SessionId: acp.SessionId(sessionID),
	})
}

func (r *p301ProtocolMockRunner) SetEffort(ctx context.Context, sessionID, effort string) error {
	r.mu.Lock()
	r.meta.CurrentEffort = effort
	r.mu.Unlock()
	return nil
}

func (r *p301ProtocolMockRunner) Capabilities() acpclient.Capabilities {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.caps
}

func (r *p301ProtocolMockRunner) SessionMetadata() acpclient.ProbeResult {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.meta
}

func (r *p301ProtocolMockRunner) Alive() bool {
	return r.alive.Load()
}

func (r *p301ProtocolMockRunner) Close() error {
	r.alive.Store(false)
	r.mu.Lock()
	c2aW, a2cW, c2aR, a2cR := r.c2aW, r.a2cW, r.c2aR, r.a2cR
	r.c2aW, r.a2cW, r.c2aR, r.a2cR = nil, nil, nil, nil
	r.mu.Unlock()
	if c2aW != nil {
		_ = c2aW.Close()
	}
	if a2cW != nil {
		_ = a2cW.Close()
	}
	if c2aR != nil {
		_ = c2aR.Close()
	}
	if a2cR != nil {
		_ = a2cR.Close()
	}
	return nil
}

// --- Test Helpers ---

func p301HTTPRequestErr(addr, token, method, path string, body any) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("marshal request body: %w", err)
		}
		rdr = bytes.NewReader(raw)
	}
	base := strings.TrimRight(strings.TrimSpace(addr), "/")
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = "http://" + base
	}
	req, err := http.NewRequest(method, base+path, rdr)
	if err != nil {
		return 0, nil, fmt.Errorf("new http request: %w", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("http %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data, nil
}

func p301HTTPRequest(t *testing.T, addr, token, method, path string, body any) (int, []byte) {
	t.Helper()
	status, data, err := p301HTTPRequestErr(addr, token, method, path, body)
	if err != nil {
		t.Fatal(err)
	}
	return status, data
}

func startP301Engine(t *testing.T, dataDir string, spec *p301MockDriverSpec, mutCfg func(*model.AppConfig)) *Engine {
	t.Helper()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	cfg.WorkspaceDir = filepath.Join(dataDir, "main-workspace")
	cfg.Harness.Kind = "mock-a"
	cfg.Harness.Model = "Neon-A"
	cfg.Harness.Effort = "medium"
	cfg.HarnessPolicies = map[string]model.HarnessPolicy{
		"mock-a": p210PolicyAllowAutonomous("mock-a",
			model.ModelPermissionRule{ModelID: "Neon-A", DisplayName: "Neon A", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(true)},
			model.ModelPermissionRule{ModelID: "Manual-A", DisplayName: "Manual A", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(false)},
		),
		"mock-b": p210PolicyAllowAutonomous("mock-b",
			model.ModelPermissionRule{ModelID: "Neon-B", DisplayName: "Neon B", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(true)},
			model.ModelPermissionRule{ModelID: "Coder-B", DisplayName: "Coder B", AllowUse: p210BoolPtr(true), AllowAutonomous: p210BoolPtr(true)},
		),
	}
	if mutCfg != nil {
		mutCfg(&cfg)
	}

	eng, err := NewEngine(EngineOptions{
		Config:         cfg,
		ConfigPath:     filepath.Join(dataDir, "config.json"),
		NewACPClient:   spec.newRunner,
		Browser:        &fakeBrowser{},
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return eng
}

// TestP301_EndToEndLocalACPForkDelegationSameModelAndCrossModel verifies P3-01 steps 1 & 2:
//   - Same-model native ACP session/fork (CanFork=true)
//   - Same-model prefix replay fallback (CanFork=false)
//   - Cross-model / cross-harness new segment creation (without modifying main selection)
//   - Verbatim master anchor prompt preservation, scoped fork-brief (target, constraints, dir, acceptance criteria)
//   - Separate authoritative registration of TaskID, AttemptID (+Epoch), BranchRef, SegmentID, and DriverSlot
//   - Live doro HTTP IPC progress/evidence reporting back to the bound task
//   - Sealed [handoff:<segment-id>] footer + dual-track dynamic merge (hot_merge and rotate_merge)
func TestP301_EndToEndLocalACPForkDelegationSameModelAndCrossModel(t *testing.T) {
	ctx := context.Background()
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner-cli"}
	anchorPrompt := "Fix the settings model selector and investigate save failure. Show me the diff first, do not commit."

	cases := []struct {
		name           string
		canFork        bool
		targetHarness  model.HarnessKind
		targetModel    string
		wantMethod     ForkPreparationMethod
		wantForkRPCs   int32
		forceRotateMrg bool
		wantMergeMode  string
	}{
		{
			name:           "same_model_native_session_fork_and_hot_merge",
			canFork:        true,
			targetHarness:  "mock-a",
			targetModel:    "Neon-A",
			wantMethod:     ForkMethodNativeACPFork,
			wantForkRPCs:   1,
			forceRotateMrg: false,
			wantMergeMode:  "hot_merge",
		},
		{
			name:           "same_model_prefix_replay_fallback_and_hot_merge",
			canFork:        false,
			targetHarness:  "mock-a",
			targetModel:    "Neon-A",
			wantMethod:     ForkMethodPrefixReplay,
			wantForkRPCs:   0,
			forceRotateMrg: false,
			wantMergeMode:  "hot_merge",
		},
		{
			name:           "cross_model_new_segment_and_rotate_merge",
			canFork:        true,
			targetHarness:  "mock-b",
			targetModel:    "Coder-B",
			wantMethod:     ForkMethodCrossModelWakeup,
			wantForkRPCs:   0,
			forceRotateMrg: true,
			wantMergeMode:  "rotate_merge",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			isoWorkspace := filepath.Join(t.TempDir(), "isolated-settings-repo")

			var reportHTTPStatus atomic.Int32
			spec := &p301MockDriverSpec{
				canFork:          tc.canFork,
				canResume:        true,
				loginFingerprint: "fp-" + tc.name,
			}
			spec.onPrompt = func(pCtx context.Context, opts acpclient.StartOptions, sessionID, text string) (string, []model.TurnEvent, error) {
				if strings.Contains(text, "INTERNAL_HANDOFF_REQUEST") {
					return "Warm handoff summary: settings selector fixed; diff verified; no commit made.", nil, nil
				}
				// When running inside a task fork segment, call real HTTP IPC dorothy task.report using the child's restricted token!
				if opts.DorothyAddr != "" && opts.DorothyToken != "" && strings.Contains(text, "Delegated Task:") {
					status, _, rErr := p301HTTPRequestErr(opts.DorothyAddr, opts.DorothyToken, http.MethodPost, "/v1/tasks/task-p301/report", model.TaskReportRequest{
						ProgressNote: "investigated save handler and prepared minimal diff",
						Evidence:     "diff: settings_panel.go +34/-8; go test ./internal/ui/... pass (mock)",
					})
					if rErr != nil {
						return "", nil, rErr
					}
					reportHTTPStatus.Store(int32(status))
				}
				return "Prepared settings selector fix without committing.", []model.TurnEvent{
					{Type: model.TurnEventToolStart, ToolCallID: "tc-diff", ToolTitle: "inspect_diff", ToolKind: "read"},
				}, nil
			}

			eng := startP301Engine(t, dataDir, spec, nil)
			defer func() { _ = eng.Close() }()

			// 1. Seed master anchor message on main and run 1 main turn to establish live parent ACP session.
			mainBr, _, err := eng.store.GetBranch("main")
			if err != nil {
				t.Fatalf("GetBranch(main): %v", err)
			}
			mainSegID := mainBr.HeadSegmentID

			anchorResp, execErr := eng.SendSegmentMessage(ctx, owner, model.SegmentMessageRequest{
				BranchRef: "main",
				Text:      anchorPrompt,
			})
			if execErr != nil {
				t.Fatalf("SendSegmentMessage: %v", execErr)
			}
			if _, err := eng.ExecuteSegmentTurn(ctx, mainSegID, anchorPrompt); err != nil {
				t.Fatalf("ExecuteSegmentTurn(main): %v", err)
			}
			parentSessID := eng.SegmentACPSessionID(mainSegID)
			parentPromptsBefore := len(spec.promptsForSession(parentSessID))

			// 2. Delegate task fork from the master anchor message into isolated test workspace.
			delRes, execErr := eng.DelegateTaskFork(ctx, owner, TaskDelegationRequest{
				ParentSegmentID: mainSegID,
				TaskID:          "task-p301",
				Title:           "Fix settings model selector",
				Goal:            "Fix settings model selector and investigate save failure without committing.",
				Constraints:     []string{"Do not commit", "Only touch settings workspace"},
				AcceptanceCriteria: []string{
					"Settings selector reflects live catalog",
					"Diff ready for master review",
				},
				AnchorMasterMsgID: anchorResp.Message.ID,
				WorkspaceDir:      isoWorkspace,
				WorkspaceName:     "settings-demo",
				Harness:           tc.targetHarness,
				Model:             tc.targetModel,
			})
			if execErr != nil {
				t.Fatalf("DelegateTaskFork: %v", execErr)
			}
			if !delRes.Delegated || delRes.Waiting {
				t.Fatalf("expected successful delegation, got %+v", delRes)
			}

			// Verify ZERO internal summary prompts were injected into active parent session during fork!
			if got := len(spec.promptsForSession(parentSessID)); got != parentPromptsBefore {
				t.Fatalf("parent session received %d unexpected summary prompt(s) during fork", got-parentPromptsBefore)
			}

			// Verify exact fork preparation method and wire RPC counts.
			if delRes.Registration.DriverSlot.ForkMethod != tc.wantMethod {
				t.Fatalf("expected ForkMethod=%q, got %q", tc.wantMethod, delRes.Registration.DriverSlot.ForkMethod)
			}
			if got := spec.forkRPCCount.Load(); got != tc.wantForkRPCs {
				t.Fatalf("expected %d session/fork wire RPC(s), got %d", tc.wantForkRPCs, got)
			}

			// Verify 5 separate authoritative registrations, identical AttemptID across all surfaces, and distinct ACP session ID.
			reg := delRes.Registration
			if reg.TaskID != "task-p301" || reg.AttemptID == "" || reg.AttemptEpoch != 1 ||
				reg.BranchRef == "" || reg.SegmentID == "" || reg.SegmentID == mainSegID ||
				reg.DriverSlot.SlotID != "slot:"+reg.SegmentID || !reg.DriverSlot.Alive ||
				reg.DriverSlot.ACPSessionID == "" || reg.DriverSlot.ACPSessionID == parentSessID {
				t.Fatalf("incomplete or colliding 5-entity registration: %+v (parentSess=%q)", reg, parentSessID)
			}
			if reg.DriverSlot.AttemptID != reg.AttemptID || reg.AttemptID != delRes.Grant.AttemptID || reg.AttemptID != delRes.Task.ActiveAttemptID {
				t.Fatalf("mismatched AttemptID across registration surfaces: reg=%q slot=%q grant=%q task=%q",
					reg.AttemptID, reg.DriverSlot.AttemptID, delRes.Grant.AttemptID, delRes.Task.ActiveAttemptID)
			}
			if reg.DriverSlot.Harness != tc.targetHarness || reg.DriverSlot.ActualModel != tc.targetModel {
				t.Fatalf("expected driver slot %s/%s, got %s/%s", tc.targetHarness, tc.targetModel, reg.DriverSlot.Harness, reg.DriverSlot.ActualModel)
			}

			// Verify master anchor prompt preserved verbatim in result, fork-brief, and (for non-native) wakeup prompt.
			if delRes.AnchorMasterMsgID != anchorResp.Message.ID || delRes.AnchorMasterText != anchorPrompt {
				t.Fatalf("master anchor not preserved verbatim: id=%q text=%q", delRes.AnchorMasterMsgID, delRes.AnchorMasterText)
			}
			if !strings.Contains(delRes.ForkBrief, anchorPrompt) || !strings.Contains(delRes.ForkBrief, "Do not commit") || !strings.Contains(delRes.ForkBrief, "Diff ready for master review") {
				t.Fatalf("fork brief missing verbatim anchor, constraint, or acceptance criteria:\n%s", delRes.ForkBrief)
			}
			if tc.wantMethod != ForkMethodNativeACPFork && !strings.Contains(delRes.WakeupPrompt, anchorPrompt) {
				t.Fatalf("wakeup prompt missing verbatim master anchor:\n%s", delRes.WakeupPrompt)
			}

			// Verify main's harness/model config was NOT altered by cross-model delegation.
			cfgAfter := eng.getConfig()
			if cfgAfter.Harness.Kind != "mock-a" || cfgAfter.Harness.Model != "Neon-A" {
				t.Fatalf("cross-model delegation mutated main config: %+v", cfgAfter.Harness)
			}

			// Verify narrowed doro scope actions on delegated segment.
			if !slices.Contains(delRes.VisibleDorothyActions, model.ActionTaskReport) ||
				!slices.Contains(delRes.VisibleDorothyActions, model.ActionSegmentSeal) ||
				slices.Contains(delRes.VisibleDorothyActions, model.ActionTaskComplete) ||
				slices.Contains(delRes.VisibleDorothyActions, model.ActionConfigSet) ||
				slices.Contains(delRes.VisibleDorothyActions, model.ActionSegmentFork) {
				t.Fatalf("unexpected visible dorothy actions for task segment: %v", delRes.VisibleDorothyActions)
			}

			// 3. Execute turn on delegated segment (mock ACP driver reports progress/evidence over real HTTP IPC).
			if _, err := eng.ExecuteSegmentTurn(ctx, reg.SegmentID, delRes.ForkBrief); err != nil {
				t.Fatalf("ExecuteSegmentTurn(child): %v", err)
			}
			if got := reportHTTPStatus.Load(); got != http.StatusOK {
				t.Fatalf("expected child dorothy task.report HTTP 200, got %d", got)
			}

			// Confirm task progress & evidence returned to the bound task card.
			attSnap, execErr := eng.GetTaskAttempts("task-p301")
			if execErr != nil {
				t.Fatalf("GetTaskAttempts: %v", execErr)
			}
			if !strings.Contains(attSnap.Task.Evidence, "settings_panel.go") || attSnap.Task.ProgressNote == "" {
				t.Fatalf("expected progress/evidence on bound task, got %+v", attSnap.Task)
			}

			// 4. Seal segment ([handoff:<segID>]) and dynamically merge into main (hot_merge or rotate_merge).
			compRes, execErr := eng.CompleteTaskDelegation(ctx, owner, DelegationCompletionRequest{
				TaskID:       "task-p301",
				AttemptID:    reg.AttemptID,
				Epoch:        reg.AttemptEpoch,
				TargetRef:    "main",
				Artifacts:    []string{"diff:settings_panel.go"},
				ForceRotate:  tc.forceRotateMrg,
				CompleteTask: true,
			})
			if execErr != nil {
				t.Fatalf("CompleteTaskDelegation: %v", execErr)
			}
			if compRes.Receipt.Mode != tc.wantMergeMode {
				t.Fatalf("expected merge mode %q, got %q", tc.wantMergeMode, compRes.Receipt.Mode)
			}
			if compRes.SealedSegment.Status != model.SegmentStatusSealed || compRes.SealedSegment.Handoff == nil {
				t.Fatalf("expected sealed segment with handoff, got %+v", compRes.SealedSegment)
			}
			if compRes.SealedSegment.Handoff.Source != "model-cached" {
				t.Fatalf("expected warm model-cached handoff for live idle child, got %q", compRes.SealedSegment.Handoff.Source)
			}
			if compRes.Task.Status != "completed" || compRes.Task.HandoffRef != "handoff:"+reg.SegmentID {
				t.Fatalf("unexpected completed task state: %+v", compRes.Task)
			}

			// Verify per-segment Markdown file exists under history/segments/YYYY-MM/<segment-id>.md and holds [handoff:<segID>].
			slashPath := filepath.ToSlash(compRes.SealedSegment.MarkdownPath)
			if !strings.Contains(slashPath, "/history/segments/") || !strings.HasSuffix(slashPath, "/"+reg.SegmentID+".md") {
				t.Fatalf("unexpected per-segment markdown path: %q", compRes.SealedSegment.MarkdownPath)
			}
			rawMD, rErr := os.ReadFile(compRes.SealedSegment.MarkdownPath)
			if rErr != nil {
				t.Fatalf("read segment markdown: %v", rErr)
			}
			if !strings.Contains(string(rawMD), fmt.Sprintf("## [handoff:%s]", reg.SegmentID)) {
				t.Fatalf("segment markdown missing [handoff:%s] block:\n%s", reg.SegmentID, string(rawMD))
			}

			// Verify single task card invariant.
			allTasks, err := eng.store.ListTasks("")
			if err != nil {
				t.Fatalf("ListTasks: %v", err)
			}
			if len(allTasks) != 1 || allTasks[0].ID != "task-p301" {
				t.Fatalf("expected exactly 1 task card, got %d: %+v", len(allTasks), allTasks)
			}

			// Verify D158 boundary note explicitly marks real login & harness native tools as 待实测.
			if delRes.Boundary.Mode != P301MockVerificationMode ||
				delRes.Boundary.RealACPLoginStatus != P301PendingRealDeviceStatus ||
				delRes.Boundary.HarnessNativeToolsStatus != P301PendingRealDeviceStatus {
				t.Fatalf("invalid D158 verification boundary note: %+v", delRes.Boundary)
			}
		})
	}
}

// TestP301_ClientDetachAndReconnectContinuity verifies P3-01 step 3:
// Close the initiating CLI client and reconnect from a second CLI client, verifying reported
// harness, model, working directory, visible dorothy actions, per-segment Markdown record, and merge receipt.
func TestP301_ClientDetachAndReconnectContinuity(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	isoDir := filepath.Join(t.TempDir(), "reconnect-workspace")

	spec := &p301MockDriverSpec{
		canFork:          true,
		canResume:        true,
		loginFingerprint: "fp-reconnect-1",
	}
	eng := startP301Engine(t, dataDir, spec, nil)
	defer func() { _ = eng.Close() }()

	ipc := eng.IPCInfo()
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "cli-init-1"}

	// 1. Attach initiating CLI client over real HTTP IPC.
	status, rawAttach1 := p301HTTPRequest(t, ipc.Addr, ipc.Token, http.MethodPost, "/v1/clients/attach", model.ClientAttachRequest{
		ClientID:  "cli-init-1",
		Kind:      model.ClientKindCLI,
		BranchRef: "main",
	})
	if status != http.StatusOK {
		t.Fatalf("attach cli-init-1 failed (%d): %s", status, rawAttach1)
	}

	mainBr, _, _ := eng.store.GetBranch("main")
	anchorResp, execErr := eng.SendSegmentMessage(ctx, owner, model.SegmentMessageRequest{
		BranchRef: "main",
		Text:      "Run diagnostics in reconnect-workspace and summarize findings.",
	})
	if execErr != nil {
		t.Fatalf("SendSegmentMessage: %v", execErr)
	}
	if _, err := eng.ExecuteSegmentTurn(ctx, mainBr.HeadSegmentID, anchorResp.Message.Text); err != nil {
		t.Fatalf("ExecuteSegmentTurn(main): %v", err)
	}

	// 2. Delegate task fork from cli-init-1 and run a turn.
	delRes, execErr := eng.DelegateTaskFork(ctx, owner, TaskDelegationRequest{
		ParentSegmentID:    mainBr.HeadSegmentID,
		TaskID:             "task-reconnect",
		Title:              "Diagnostics run",
		Goal:               "Run diagnostics and report evidence.",
		AcceptanceCriteria: []string{"Diagnostic summary written to handoff"},
		AnchorMasterMsgID:  anchorResp.Message.ID,
		WorkspaceDir:       isoDir,
		Harness:            "mock-b",
		Model:              "Neon-B",
		Effort:             "high",
	})
	if execErr != nil {
		t.Fatalf("DelegateTaskFork: %v", execErr)
	}
	if _, err := eng.ExecuteSegmentTurn(ctx, delRes.Registration.SegmentID, delRes.ForkBrief); err != nil {
		t.Fatalf("ExecuteSegmentTurn(child): %v", err)
	}

	// 3. Close / detach initiating CLI client (Core stays running, delegated slot stays alive!).
	status, rawDetach := p301HTTPRequest(t, ipc.Addr, ipc.Token, http.MethodPost, "/v1/clients/cli-init-1/detach", nil)
	if status != http.StatusOK {
		t.Fatalf("detach cli-init-1 failed (%d): %s", status, rawDetach)
	}
	var detachBody map[string]any
	_ = json.Unmarshal(rawDetach, &detachBody)
	if detachBody["detached"] != true || detachBody["core_running"] != true {
		t.Fatalf("unexpected detach body: %+v", detachBody)
	}

	// 4. Reconnect from a brand-new CLI client (cli-reconn-2) over HTTP IPC.
	status, rawAttach2 := p301HTTPRequest(t, ipc.Addr, ipc.Token, http.MethodPost, "/v1/clients/attach", model.ClientAttachRequest{
		ClientID:  "cli-reconn-2",
		Kind:      model.ClientKindCLI,
		BranchRef: "main",
	})
	if status != http.StatusOK {
		t.Fatalf("attach cli-reconn-2 failed (%d): %s", status, rawAttach2)
	}

	// Verify live state via HTTP IPC from cli-reconn-2 (actions catalog for child token + harness status + segment view).
	status, rawActions := p301HTTPRequest(t, ipc.Addr, delRes.Grant.Token, http.MethodGet, "/v1/actions", nil)
	if status != http.StatusOK {
		t.Fatalf("GET /v1/actions with child token failed (%d): %s", status, rawActions)
	}
	var actionCatalog model.ActionCatalogResponse
	if err := json.Unmarshal(rawActions, &actionCatalog); err != nil {
		t.Fatalf("unmarshal action catalog: %v", err)
	}
	var liveActionNames []model.ActionName
	for _, a := range actionCatalog.Actions {
		liveActionNames = append(liveActionNames, a.Name)
	}
	if !slices.Contains(liveActionNames, model.ActionTaskReport) || slices.Contains(liveActionNames, model.ActionTaskComplete) {
		t.Fatalf("unexpected live dorothy actions for child segment: %v", liveActionNames)
	}

	// Inspect live continuity snapshot before merge from cli-reconn-2.
	reconnCaller := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "cli-reconn-2"}
	snapLive, execErr := eng.InspectTaskDelegation(reconnCaller, "task-reconnect")
	if execErr != nil {
		t.Fatalf("InspectTaskDelegation(live): %v", execErr)
	}
	wantCanonDir, _ := filepath.Abs(isoDir)
	if resolved, err := filepath.EvalSymlinks(wantCanonDir); err == nil && resolved != "" {
		wantCanonDir = resolved
	}
	wantCanonDir = filepath.Clean(wantCanonDir)

	if !snapLive.CoreRunning || snapLive.ReportedHarness != "mock-b" || snapLive.ReportedModel != "Neon-B" || snapLive.ReportedEffort != "high" {
		t.Fatalf("reconnected harness/model/effort mismatch: %+v", snapLive)
	}
	if snapLive.Registration.AttemptID != delRes.Registration.AttemptID ||
		snapLive.Registration.DriverSlot.AttemptID != snapLive.Registration.AttemptID {
		t.Fatalf("reconnected AttemptID mismatch: %+v (want %q)", snapLive.Registration, delRes.Registration.AttemptID)
	}
	if !strings.EqualFold(filepath.Clean(snapLive.WorkspaceDir), wantCanonDir) {
		t.Fatalf("reconnected workspace dir mismatch: got %q, want %q", snapLive.WorkspaceDir, wantCanonDir)
	}
	if !snapLive.Registration.DriverSlot.Alive || snapLive.Registration.SegmentID != delRes.Registration.SegmentID {
		t.Fatalf("expected live driver slot after client detach/reconnect: %+v", snapLive.Registration)
	}
	if !strings.Contains(filepath.ToSlash(snapLive.MarkdownPath), "/history/segments/") {
		t.Fatalf("expected per-segment markdown path, got %q", snapLive.MarkdownPath)
	}

	// 5. Complete delegation (seal + hot_merge) and verify merge receipt from cli-reconn-2.
	compRes, execErr := eng.CompleteTaskDelegation(ctx, reconnCaller, DelegationCompletionRequest{
		TaskID:       "task-reconnect",
		TargetRef:    "main",
		Artifacts:    []string{"diag-report.md"},
		CompleteTask: true,
	})
	if execErr != nil {
		t.Fatalf("CompleteTaskDelegation: %v", execErr)
	}

	snapMerged, execErr := eng.InspectTaskDelegation(reconnCaller, "task-reconnect")
	if execErr != nil {
		t.Fatalf("InspectTaskDelegation(merged): %v", execErr)
	}
	if !snapMerged.HasHandoffBlock || snapMerged.Handoff == nil {
		t.Fatalf("expected sealed handoff block after completion: %+v", snapMerged)
	}
	if snapMerged.MergeReceipt == nil ||
		snapMerged.MergeReceipt.Mode != "hot_merge" ||
		snapMerged.MergeReceipt.SourceSegmentID != delRes.Registration.SegmentID ||
		snapMerged.MergeReceipt.TargetSegmentID != compRes.Receipt.TargetSegmentID ||
		snapMerged.MergeReceipt.MergeMessageID == "" ||
		snapMerged.MergeReceipt.HandoffRef != "handoff:"+delRes.Registration.SegmentID {
		t.Fatalf("reconnected merge receipt incomplete: got %+v (want target=%s)", snapMerged.MergeReceipt, compRes.Receipt.TargetSegmentID)
	}

	// Verify HTTP GET /v1/history/segment/{segID} from cli-reconn-2 also returns full messages + handoff.
	status, rawView := p301HTTPRequest(t, ipc.Addr, ipc.Token, http.MethodGet, "/v1/history/segment/"+delRes.Registration.SegmentID, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /v1/history/segment/%s failed (%d): %s", delRes.Registration.SegmentID, status, rawView)
	}
	var segView model.SegmentViewResponse
	if err := json.Unmarshal(rawView, &segView); err != nil {
		t.Fatalf("unmarshal SegmentViewResponse: %v", err)
	}
	if segView.Handoff == nil || len(segView.Messages) < 2 {
		t.Fatalf("expected messages + handoff in reconnected segment view, got %+v", segView)
	}

	// 6. Verify durability across Core restart: close Core, start a fresh Engine on the same
	// dataDir, and confirm a newly reconnected client reads the exact same harness, model,
	// workspace dir, visible dorothy actions, per-segment Markdown handoff, and merge receipt.
	if err := eng.Close(); err != nil {
		t.Fatalf("close eng1: %v", err)
	}
	eng2 := startP301Engine(t, dataDir, spec, nil)
	defer func() { _ = eng2.Close() }()

	snapAfterRestart, execErr := eng2.InspectTaskDelegation(reconnCaller, "task-reconnect")
	if execErr != nil {
		t.Fatalf("InspectTaskDelegation(after restart): %v", execErr)
	}
	if snapAfterRestart.ReportedHarness != "mock-b" || snapAfterRestart.ReportedModel != "Neon-B" ||
		snapAfterRestart.ReportedEffort != "high" ||
		snapAfterRestart.Registration.DriverSlot.AttemptID != snapAfterRestart.Registration.AttemptID ||
		!strings.EqualFold(filepath.Clean(snapAfterRestart.WorkspaceDir), wantCanonDir) ||
		!snapAfterRestart.HasHandoffBlock || snapAfterRestart.MergeReceipt == nil ||
		snapAfterRestart.MergeReceipt.Mode != "hot_merge" ||
		snapAfterRestart.MergeReceipt.SourceSegmentID != delRes.Registration.SegmentID ||
		snapAfterRestart.MergeReceipt.TargetSegmentID != compRes.Receipt.TargetSegmentID {
		t.Fatalf("continuity lost after Core restart: %+v", snapAfterRestart)
	}
}

// TestP301_V301_SameNameProjectsIsolationAndSingleCardInvariant verifies V3-01:
//   - Two distinct directories with the exact SAME project display name ("shared-name") get distinct WorkspaceIDs.
//   - Delegated task segment in Project A CAN submit evidence for its bound task and write its sealed handoff.
//   - Delegated task segment CANNOT query unauthorized Project B's segment transcript, message ID, or search hits via doro.
//   - Delegated task segment CANNOT report to another task or self-accept/complete its own task.
//   - After sealing, rotating/re-attempting, and merging, there is STILL strictly ONE task card for the task.
func TestP301_V301_SameNameProjectsIsolationAndSingleCardInvariant(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	root := t.TempDir()

	// Two separate repos with the EXACT same folder/display name "shared-name".
	dirA := filepath.Join(root, "org-alpha", "shared-name")
	dirB := filepath.Join(root, "org-beta", "shared-name")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatal(err)
	}

	spec := &p301MockDriverSpec{canFork: true, canResume: true}
	eng := startP301Engine(t, dataDir, spec, nil)
	defer func() { _ = eng.Close() }()

	ipc := eng.IPCInfo()
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}

	wsA, _, err := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: dirA, Name: "shared-name"})
	if err != nil {
		t.Fatalf("resolve wsA: %v", err)
	}
	wsB, _, err := eng.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{RootPath: dirB, Name: "shared-name"})
	if err != nil {
		t.Fatalf("resolve wsB: %v", err)
	}
	if wsA.ID == wsB.ID || wsA.Name != wsB.Name {
		t.Fatalf("expected distinct workspace IDs for same-name projects, got wsA=%+v wsB=%+v", wsA, wsB)
	}

	// Fork a project branch segment for Project A and Project B.
	mainBr, _, _ := eng.store.GetBranch("main")
	forkA, _, execErr := eng.ForkSegmentWithGrant(ctx, owner, model.SegmentForkRequest{
		ParentSegmentID: mainBr.HeadSegmentID,
		BranchRef:       wsA.DefaultBranch,
		Role:            model.SegmentRoleBranch,
		WorkspaceID:     wsA.ID,
		WorkspaceDir:    wsA.RootPath,
	})
	if execErr != nil {
		t.Fatalf("fork project A branch: %v", execErr)
	}
	forkB, _, execErr := eng.ForkSegmentWithGrant(ctx, owner, model.SegmentForkRequest{
		ParentSegmentID: mainBr.HeadSegmentID,
		BranchRef:       wsB.DefaultBranch,
		Role:            model.SegmentRoleBranch,
		WorkspaceID:     wsB.ID,
		WorkspaceDir:    wsB.RootPath,
	})
	if execErr != nil {
		t.Fatalf("fork project B branch: %v", execErr)
	}

	// Write verbatim master messages into Project A and confidential master words into Project B.
	msgA, execErr := eng.SendSegmentMessage(ctx, owner, model.SegmentMessageRequest{
		SegmentID: forkA.Segment.SegmentID,
		Text:      "Alpha task requirement: verify token scope isolation.",
	})
	if execErr != nil {
		t.Fatalf("SendSegmentMessage(A): %v", execErr)
	}
	secretB := "PROJECT_B_CONFIDENTIAL_PHRASE_8842"
	msgB, execErr := eng.SendSegmentMessage(ctx, owner, model.SegmentMessageRequest{
		SegmentID: forkB.Segment.SegmentID,
		Text:      secretB,
	})
	if execErr != nil {
		t.Fatalf("SendSegmentMessage(B): %v", execErr)
	}
	// Also append Project B secret into legacy history log tagged with wsB to verify history.search & history.get isolation!
	legacyB, err := eng.history.Append(model.SpeakerMaster, secretB, forkB.Segment.SegmentID, "")
	if err != nil {
		t.Fatalf("append legacy history B: %v", err)
	}
	eng.TagMessageWorkspace(legacyB.ID, wsB.ID)

	// Create control tasks: task-alpha-other (same project A, different task) and task-beta (same-name project B).
	_, execErr = eng.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
		Action: model.ActionTaskCreate,
		Params: mustMarshalRaw(t, model.TaskCreateRequest{
			ID:          "task-alpha-other",
			Title:       "Unrelated alpha task",
			WorkspaceID: wsA.ID,
		}),
	})
	if execErr != nil {
		t.Fatalf("create task-alpha-other: %v", execErr)
	}
	_, execErr = eng.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
		Action: model.ActionTaskCreate,
		Params: mustMarshalRaw(t, model.TaskCreateRequest{
			ID:          "task-beta",
			Title:       "Confidential beta task",
			WorkspaceID: wsB.ID,
		}),
	})
	if execErr != nil {
		t.Fatalf("create task-beta: %v", execErr)
	}

	// Delegate task-alpha-target inside Project A from Project A's anchor message.
	del1, execErr := eng.DelegateTaskFork(ctx, owner, TaskDelegationRequest{
		ParentSegmentID:    forkA.Segment.SegmentID,
		TaskID:             "task-alpha-target",
		Title:              "Target alpha verification task",
		Goal:               "Submit target evidence and seal handoff.",
		AcceptanceCriteria: []string{"Evidence attached", "Handoff sealed"},
		AnchorMasterMsgID:  msgA.Message.ID,
		WorkspaceID:        wsA.ID,
		WorkspaceDir:       wsA.RootPath,
		Harness:            "mock-a",
		Model:              "Neon-A",
	})
	if execErr != nil {
		t.Fatalf("DelegateTaskFork(alpha-target): %v", execErr)
	}
	childToken := del1.Grant.Token
	childSegID := del1.Registration.SegmentID

	// Run one turn on child segment.
	if _, err := eng.ExecuteSegmentTurn(ctx, childSegID, del1.ForkBrief); err != nil {
		t.Fatalf("ExecuteSegmentTurn(child): %v", err)
	}

	// V3-01 Check 1: Delegated segment CAN submit evidence for its bound task-alpha-target.
	status, rawRep := p301HTTPRequest(t, ipc.Addr, childToken, http.MethodPost, "/v1/tasks/task-alpha-target/report", model.TaskReportRequest{
		ProgressNote: "alpha target verified",
		Evidence:     "evidence: alpha-check-ok",
	})
	if status != http.StatusOK {
		t.Fatalf("expected child to report bound task (200), got %d: %s", status, rawRep)
	}

	// V3-01 Check 2: Delegated segment CANNOT report to task-alpha-other or task-beta, NOR self-complete task-alpha-target!
	if st, body := p301HTTPRequest(t, ipc.Addr, childToken, http.MethodPost, "/v1/tasks/task-alpha-other/report", model.TaskReportRequest{
		ProgressNote: "cross-task",
		Evidence:     "should fail",
	}); st != http.StatusForbidden {
		t.Fatalf("expected 403 reporting unrelated task in same project, got %d: %s", st, body)
	}
	if st, body := p301HTTPRequest(t, ipc.Addr, childToken, http.MethodPost, "/v1/tasks/task-beta/report", model.TaskReportRequest{
		ProgressNote: "cross-project",
		Evidence:     "should fail",
	}); st != http.StatusForbidden {
		t.Fatalf("expected 403 reporting same-name Project B task, got %d: %s", st, body)
	}
	if st, body := p301HTTPRequest(t, ipc.Addr, childToken, http.MethodPost, "/v1/tasks/task-alpha-target/complete", nil); st != http.StatusForbidden {
		t.Fatalf("expected 403 self-completing bound task, got %d: %s", st, body)
	}

	// V3-01 Check 3: Delegated segment CANNOT query unauthorized same-name Project B's verbatim transcript via doro!
	if st, body := p301HTTPRequest(t, ipc.Addr, childToken, http.MethodGet, "/v1/history/segment/"+forkB.Segment.SegmentID, nil); st != http.StatusForbidden {
		t.Fatalf("V3-01 violated: child read Project B segment via /v1/history/segment (%d): %s", st, body)
	}
	if st, body := p301HTTPRequest(t, ipc.Addr, childToken, http.MethodGet, "/v1/segments/"+forkB.Segment.SegmentID, nil); st != http.StatusForbidden {
		t.Fatalf("V3-01 violated: child read Project B segment via /v1/segments (%d): %s", st, body)
	}
	if st, body := p301HTTPRequest(t, ipc.Addr, childToken, http.MethodGet, "/v1/history/msg/"+url.PathEscape(legacyB.ID), nil); st != http.StatusForbidden {
		t.Fatalf("V3-01 violated: child read Project B message ID (%d): %s", st, body)
	}
	if st, body := p301HTTPRequest(t, ipc.Addr, childToken, http.MethodGet, "/v1/history/msg/"+url.PathEscape(msgB.Message.ID), nil); st != http.StatusForbidden {
		t.Fatalf("V3-01 violated: child read Project B segment message ID (%d): %s", st, body)
	}
	if st, body := p301HTTPRequest(t, ipc.Addr, childToken, http.MethodGet, "/v1/history/search?q="+url.QueryEscape(secretB), nil); st != http.StatusOK {
		t.Fatalf("unexpected search status %d: %s", st, body)
	} else if strings.Contains(string(body), secretB) {
		t.Fatalf("V3-01 violated: history.search leaked Project B secret to Project A task segment: %s", body)
	}

	// V3-01 Check 3b: Delegated task segment (AllowFork=false) CANNOT delegate/fork or inspect Project B's task!
	childCaller := model.CallerIdentity{
		Kind:      model.CallerSegmentAttempt,
		ID:        childSegID + "/" + del1.Grant.AttemptID,
		SegmentID: childSegID,
		AttemptID: del1.Grant.AttemptID,
		Scope:     del1.Segment.Scope,
		Workspace: del1.Segment.WorkspaceID,
	}
	if _, fErr := eng.DelegateTaskFork(ctx, childCaller, TaskDelegationRequest{
		ParentSegmentID: forkB.Segment.SegmentID,
		TaskID:          "task-unauthorized-child-fork",
		Title:           "Unauthorized fork",
		WorkspaceDir:    filepath.Join(root, "should-not-be-created"),
	}); fErr == nil || fErr.Status != http.StatusForbidden {
		t.Fatalf("expected 403 blocking unauthorized child DelegateTaskFork, got %v", fErr)
	}
	if _, statErr := os.Stat(filepath.Join(root, "should-not-be-created")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unauthorized DelegateTaskFork must not create workspace directory before auth check")
	}
	if _, iErr := eng.InspectTaskDelegation(childCaller, "task-beta"); iErr == nil || iErr.Status != http.StatusForbidden {
		t.Fatalf("expected 403 blocking child InspectTaskDelegation on Project B task, got %v", iErr)
	}

	// V3-01 Check 3c: Restricted AllowFork caller scoped to Project A passing valid WorkspaceID (wsA)
	// combined with an out-of-scope WorkspaceDir (inside Project B) MUST be rejected with 403
	// workspace_out_of_scope BEFORE os.MkdirAll runs!
	branchACaller := model.CallerIdentity{
		Kind:      model.CallerSegmentAttempt,
		ID:        forkA.Segment.SegmentID + "/branch-a-att",
		SegmentID: forkA.Segment.SegmentID,
		AttemptID: "branch-a-att",
		Scope:     forkA.Segment.Scope,
		Workspace: wsA.ID,
	}
	escapeDir := filepath.Join(dirB, "escape-subdir-must-not-exist")
	if _, escErr := eng.DelegateTaskFork(ctx, branchACaller, TaskDelegationRequest{
		ParentSegmentID: forkA.Segment.SegmentID,
		TaskID:          "task-escape-wsdir",
		Title:           "WorkspaceDir escape attempt",
		WorkspaceID:     wsA.ID,
		WorkspaceDir:    escapeDir,
		Harness:         "mock-a",
		Model:           "Neon-A",
	}); escErr == nil || escErr.Status != http.StatusForbidden || escErr.Code != "workspace_out_of_scope" {
		t.Fatalf("expected 403 workspace_out_of_scope for valid WorkspaceID + out-of-scope WorkspaceDir, got %v", escErr)
	}
	if _, statErr := os.Stat(escapeDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("out-of-scope WorkspaceDir must NOT be created on disk before workspace root check")
	}

	// V3-01 Check 4: Delegated segment CAN read its own segment and Project A ancestor, and CAN write its sealed handoff via doro!
	if st, body := p301HTTPRequest(t, ipc.Addr, childToken, http.MethodGet, "/v1/history/segment/"+forkA.Segment.SegmentID, nil); st != http.StatusOK {
		t.Fatalf("expected child to read its own Project A ancestor (%d): %s", st, body)
	}
	if st, body := p301HTTPRequest(t, ipc.Addr, childToken, http.MethodPost, "/v1/segments/"+childSegID+"/seal", model.SegmentSealRequest{
		Summary:   "Alpha task segment sealed handoff: alpha-check-ok verified.",
		Artifacts: []string{"alpha-evidence.txt"},
	}); st != http.StatusOK {
		t.Fatalf("expected child segment to write sealed handoff (200), got %d: %s", st, body)
	}

	// Immediately after sealing, the child token MUST be revoked!
	if st, body := p301HTTPRequest(t, ipc.Addr, childToken, http.MethodPost, "/v1/tasks/task-alpha-target/report", model.TaskReportRequest{
		ProgressNote: "post-seal write",
		Evidence:     "must be rejected",
	}); st != http.StatusForbidden {
		t.Fatalf("expected 403 segment_sealed after seal, got %d: %s", st, body)
	}

	// Merge sealed child segment into Project A's branch (reusing its already-sealed [handoff:<childSegID>]).
	comp1, execErr := eng.CompleteTaskDelegation(ctx, owner, DelegationCompletionRequest{
		TaskID:       "task-alpha-target",
		TargetRef:    wsA.DefaultBranch,
		CompleteTask: false, // keep card open to test rotation / second attempt single-card invariant!
	})
	if execErr != nil {
		t.Fatalf("CompleteTaskDelegation(1): %v", execErr)
	}
	if comp1.SealedSegment.Handoff == nil || !strings.Contains(comp1.SealedSegment.Handoff.Summary, "alpha-check-ok") {
		t.Fatalf("expected reused child-written sealed handoff, got %+v", comp1.SealedSegment)
	}

	// V3-01 Check 5: Re-delegate (rotate/new cross-model attempt) on the SAME task-alpha-target, seal, and rotate_merge -> STILL ONLY ONE CARD!
	del2, execErr := eng.DelegateTaskFork(ctx, owner, TaskDelegationRequest{
		ParentSegmentID:   wsA.DefaultBranch,
		TaskID:            "task-alpha-target",
		Title:             "Target alpha follow-up verification",
		Goal:              "Follow-up pass on same card.",
		AnchorMasterMsgID: msgA.Message.ID,
		WorkspaceID:       wsA.ID,
		WorkspaceDir:      wsA.RootPath,
		Harness:           "mock-b",
		Model:             "Coder-B",
	})
	if execErr != nil {
		t.Fatalf("DelegateTaskFork(attempt 2): %v", execErr)
	}
	if del2.Registration.AttemptEpoch != 2 || del2.Registration.SegmentID == childSegID {
		t.Fatalf("expected second attempt on new segment with epoch 2, got %+v", del2.Registration)
	}
	if del2.Registration.DriverSlot.AttemptID != del2.Registration.AttemptID ||
		del2.Registration.AttemptID != del2.Grant.AttemptID ||
		del2.Registration.AttemptID == del1.Registration.AttemptID {
		t.Fatalf("expected unified distinct AttemptID on attempt 2: del1=%+v del2=%+v", del1.Registration, del2.Registration)
	}

	// Stale completion from attempt 1 (epoch 1) while attempt 2 (epoch 2) is active MUST be fenced with
	// 409 stale_attempt and recorded as a read-only StaleReceiptRecord!
	if _, staleErr := eng.CompleteTaskDelegation(ctx, owner, DelegationCompletionRequest{
		TaskID:       "task-alpha-target",
		AttemptID:    del1.Registration.AttemptID,
		Epoch:        del1.Registration.AttemptEpoch,
		TargetRef:    wsA.DefaultBranch,
		Summary:      "late attempt 1 completion must be fenced",
		CompleteTask: true,
	}); staleErr == nil || staleErr.Status != http.StatusConflict || staleErr.Code != "stale_attempt" {
		t.Fatalf("expected 409 stale_attempt for late attempt 1 completion, got %v", staleErr)
	}
	attRespMid, execErr := eng.GetTaskAttempts("task-alpha-target")
	if execErr != nil {
		t.Fatalf("GetTaskAttempts(mid): %v", execErr)
	}
	if len(attRespMid.StaleReceipts) != 1 || attRespMid.StaleReceipts[0].Kind != "delegation_complete" ||
		attRespMid.StaleReceipts[0].AttemptID != del1.Registration.AttemptID || attRespMid.StaleReceipts[0].Epoch != 1 {
		t.Fatalf("expected 1 stale delegation_complete receipt for attempt 1, got %+v", attRespMid.StaleReceipts)
	}

	comp2, execErr := eng.CompleteTaskDelegation(ctx, owner, DelegationCompletionRequest{
		TaskID:          "task-alpha-target",
		TargetRef:       wsA.DefaultBranch,
		ForceCheckpoint: true,
		ForceRotate:     true,
		CompleteTask:    true,
	})
	if execErr != nil {
		t.Fatalf("CompleteTaskDelegation(2): %v", execErr)
	}
	if comp2.Receipt.Mode != "rotate_merge" || comp2.Task.Status != "completed" {
		t.Fatalf("expected rotate_merge + completed task, got %+v", comp2)
	}

	// Assert strictly ONE task card for task-alpha-target (and 2 attempts traceable under it)!
	wsATasks, err := eng.store.ListTasks(wsA.ID)
	if err != nil {
		t.Fatalf("ListTasks(wsA): %v", err)
	}
	targetCount := 0
	for _, tk := range wsATasks {
		if tk.ID == "task-alpha-target" {
			targetCount++
		}
	}
	if targetCount != 1 || len(wsATasks) != 2 {
		t.Fatalf("V3-01 single-card invariant violated: targetCount=%d len(wsATasks)=%d tasks=%+v", targetCount, len(wsATasks), wsATasks)
	}
	attResp, execErr := eng.GetTaskAttempts("task-alpha-target")
	if execErr != nil {
		t.Fatalf("GetTaskAttempts: %v", execErr)
	}
	if len(attResp.Attempts) != 2 {
		t.Fatalf("expected 2 traceable attempts on single card, got %d", len(attResp.Attempts))
	}
}

// TestP301_FixedFailureAndWaitFixturesWithD158Boundary verifies V3-01 fixed failure/wait fixtures:
//   - Unauthenticated harness (both pre-recorded availability and live 401 startup error)
//   - Unavailable driver (both not_installed availability and live spawn failure)
//   - Combination change (silent model fallback mismatch, policy change to manual-only, login fingerprint drift)
//   - Explicit waiting reasons retained without auto-switching harnesses or duplicating task cards
//   - Recovery on the SAME single task card once combination is healthy
//   - Explicit D158 待实测 boundary markers for real login & harness-native tools
func TestP301_FixedFailureAndWaitFixturesWithD158Boundary(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	wsDir := filepath.Join(t.TempDir(), "wait-fixtures-ws")
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}

	spec := &p301MockDriverSpec{
		canFork:          true,
		canResume:        true,
		loginFingerprint: "fp-initial-v1",
	}
	eng := startP301Engine(t, dataDir, spec, nil)
	defer func() { _ = eng.Close() }()

	mainBr, _, _ := eng.store.GetBranch("main")
	anchorResp, execErr := eng.SendSegmentMessage(ctx, owner, model.SegmentMessageRequest{
		BranchRef: "main",
		Text:      "Run verification fixture suite.",
	})
	if execErr != nil {
		t.Fatalf("SendSegmentMessage: %v", execErr)
	}

	// Fixture 1a: Unauthenticated harness reported by live driver Start error (401 not logged in).
	spec.setFailure(errors.New("401 unauthorized: not logged in to mock-b"), nil)
	resUnauth, execErr := eng.DelegateTaskFork(ctx, owner, TaskDelegationRequest{
		ParentSegmentID:   mainBr.HeadSegmentID,
		TaskID:            "task-wait-fixtures",
		Title:             "Wait fixture verification",
		AnchorMasterMsgID: anchorResp.Message.ID,
		WorkspaceDir:      wsDir,
		Harness:           "mock-b",
		Model:             "Neon-B",
	})
	if execErr != nil {
		t.Fatalf("expected structured waiting result for unauthenticated harness, got error %v", execErr)
	}
	if resUnauth.Delegated || !resUnauth.Waiting || resUnauth.WaitingCode != "harness_unauthenticated" ||
		!strings.Contains(resUnauth.WaitingReason, "harness_unauthenticated") || resUnauth.Task.WaitingReason == "" {
		t.Fatalf("unexpected unauthenticated fixture result: %+v", resUnauth)
	}
	if resUnauth.Boundary.RealACPLoginStatus != P301PendingRealDeviceStatus || resUnauth.Boundary.HarnessNativeToolsStatus != P301PendingRealDeviceStatus {
		t.Fatalf("D158 boundary must mark real login & native tools as 待实测: %+v", resUnauth.Boundary)
	}

	// Fixture 1b: Pre-recorded AvailabilityUnauthenticated short-circuits before launching driver!
	startsBefore := len(spec.startOptsHistory)
	resUnauthCached, execErr := eng.DelegateTaskFork(ctx, owner, TaskDelegationRequest{
		ParentSegmentID:   mainBr.HeadSegmentID,
		TaskID:            "task-wait-fixtures",
		AnchorMasterMsgID: anchorResp.Message.ID,
		WorkspaceDir:      wsDir,
		Harness:           "mock-b",
		Model:             "Neon-B",
	})
	if execErr != nil || !resUnauthCached.Waiting || resUnauthCached.WaitingCode != "harness_unauthenticated" {
		t.Fatalf("expected cached unauthenticated wait, got res=%+v err=%v", resUnauthCached, execErr)
	}
	if len(spec.startOptsHistory) != startsBefore {
		t.Fatalf("expected 0 driver spawns while harness is known unauthenticated")
	}

	// Clear mock-b availability for Fixture 2.
	eng.RecordHarnessAvailability("mock-b", model.AvailabilityAvailable, "")

	// Fixture 2: Unavailable driver (binary missing / spawn failure).
	spec.setFailure(errors.New("exec: \"mock-b-acp\": executable file not found in $PATH"), nil)
	resUnavail, execErr := eng.DelegateTaskFork(ctx, owner, TaskDelegationRequest{
		ParentSegmentID:   mainBr.HeadSegmentID,
		TaskID:            "task-wait-fixtures",
		AnchorMasterMsgID: anchorResp.Message.ID,
		WorkspaceDir:      wsDir,
		Harness:           "mock-b",
		Model:             "Neon-B",
	})
	if execErr != nil || resUnavail.Delegated || !resUnavail.Waiting || resUnavail.WaitingCode != "driver_unavailable" {
		t.Fatalf("expected driver_unavailable wait, got res=%+v err=%v", resUnavail, execErr)
	}

	// Clear failure & availability for Fixture 3 (combination changes).
	spec.setFailure(nil, nil)
	eng.RecordHarnessAvailability("mock-b", model.AvailabilityAvailable, "")

	// Fixture 3a: Combination change — driver silently falls back to a different actual model!
	spec.setActualModel("unexpected-fallback-model")
	resMismatch, execErr := eng.DelegateTaskFork(ctx, owner, TaskDelegationRequest{
		ParentSegmentID:   mainBr.HeadSegmentID,
		TaskID:            "task-wait-fixtures",
		AnchorMasterMsgID: anchorResp.Message.ID,
		WorkspaceDir:      wsDir,
		Harness:           "mock-b",
		Model:             "Neon-B",
	})
	if execErr != nil || resMismatch.Delegated || !resMismatch.Waiting || resMismatch.WaitingCode != "combination_changed" {
		t.Fatalf("expected combination_changed wait on silent model fallback, got res=%+v err=%v", resMismatch, execErr)
	}
	spec.setActualModel("")

	// Fixture 3b: Combination change — autonomous invocation forbidden on manual-only model!
	resManualOnly, execErr := eng.DelegateTaskFork(ctx, owner, TaskDelegationRequest{
		ParentSegmentID:   mainBr.HeadSegmentID,
		TaskID:            "task-wait-fixtures",
		AnchorMasterMsgID: anchorResp.Message.ID,
		WorkspaceDir:      wsDir,
		Harness:           "mock-a",
		Model:             "Manual-A",
	})
	if execErr != nil || resManualOnly.Delegated || !resManualOnly.Waiting || resManualOnly.WaitingCode != "model_autonomous_forbidden" {
		t.Fatalf("expected model_autonomous_forbidden wait on manual-only model, got res=%+v err=%v", resManualOnly, execErr)
	}

	// Fixture 3c: Combination change — login environment fingerprint drifted from expected!
	spec.setLoginFingerprint("fp-drifted-account-v2")
	resFPDrift, execErr := eng.DelegateTaskFork(ctx, owner, TaskDelegationRequest{
		ParentSegmentID:          mainBr.HeadSegmentID,
		TaskID:                   "task-wait-fixtures",
		AnchorMasterMsgID:        anchorResp.Message.ID,
		WorkspaceDir:             wsDir,
		Harness:                  "mock-b",
		Model:                    "Neon-B",
		ExpectedLoginFingerprint: "fp-initial-v1",
	})
	if execErr != nil || resFPDrift.Delegated || !resFPDrift.Waiting || resFPDrift.WaitingCode != "combination_changed" ||
		!strings.Contains(resFPDrift.WaitingReason, "fingerprint changed") {
		t.Fatalf("expected combination_changed wait on login fingerprint drift, got res=%+v err=%v", resFPDrift, execErr)
	}

	// Verify ZERO prompts were dispatched during all waiting fixtures and strictly ONE task card exists!
	if len(spec.promptCalls) != 0 {
		t.Fatalf("expected 0 prompts dispatched during wait fixtures, got %d", len(spec.promptCalls))
	}
	allTasks, err := eng.store.ListTasks("")
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if len(allTasks) != 1 || allTasks[0].ID != "task-wait-fixtures" {
		t.Fatalf("expected strictly 1 task card across all wait fixtures, got %+v", allTasks)
	}

	// Once combination is restored (expected fingerprint matches), delegating on the SAME TaskID succeeds!
	resOK, execErr := eng.DelegateTaskFork(ctx, owner, TaskDelegationRequest{
		ParentSegmentID:          mainBr.HeadSegmentID,
		TaskID:                   "task-wait-fixtures",
		AnchorMasterMsgID:        anchorResp.Message.ID,
		WorkspaceDir:             wsDir,
		Harness:                  "mock-b",
		Model:                    "Neon-B",
		ExpectedLoginFingerprint: "fp-drifted-account-v2",
	})
	if execErr != nil || !resOK.Delegated || resOK.Waiting || resOK.Task.WaitingReason != "" {
		t.Fatalf("expected clean delegation recovery on same task card, got res=%+v err=%v", resOK, execErr)
	}
	allTasksAfter, _ := eng.store.ListTasks("")
	if len(allTasksAfter) != 1 {
		t.Fatalf("expected strictly 1 task card after recovery, got %d", len(allTasksAfter))
	}
}

// TestP301_ReviewRegressions_MargoHardening locks down every finding from the PR #74
// Margo review:
//   - Waiting/blocked tasks without an active delegated attempt NEVER seal main head.
//   - Cancelled tasks and sealed_failed attempts are rejected BEFORE seal/merge.
//   - 403/409 auth/conflict errors fail closed before MkdirAll/CreateTask and NEVER poison harness availability.
//   - InspectTaskDelegation enforces callerCanReadSegment (no main or newer-attempt message leaks).
//   - Concurrent DelegateTaskFork on same TaskID serializes, seals/revokes superseded attempt, and allocates unique branch refs.
//   - hot_merge onto a rotate-created head reconstructs accurately as hot_merge (not rotate_merge).
//   - Cold-slot restore on a task segment preserves RequestedEffort and persisted native_fork method survives close/restart.
func TestP301_ReviewRegressions_MargoHardening(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	wsDir := filepath.Join(t.TempDir(), "margo-hardening-ws")
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}

	spec := &p301MockDriverSpec{
		canFork:          true,
		canResume:        true,
		loginFingerprint: "fp-margo-1",
	}
	eng := startP301Engine(t, dataDir, spec, nil)
	defer func() { _ = eng.Close() }()

	mainBr, _, _ := eng.store.GetBranch("main")
	mainSegID := mainBr.HeadSegmentID
	mainSecret := "MAIN_PRIVATE_NOTE_DO_NOT_LEAK_7731"
	anchorResp, execErr := eng.SendSegmentMessage(ctx, owner, model.SegmentMessageRequest{
		BranchRef: "main",
		Text:      mainSecret,
	})
	if execErr != nil {
		t.Fatalf("SendSegmentMessage(main): %v", execErr)
	}
	if _, err := eng.ExecuteSegmentTurn(ctx, mainSegID, mainSecret); err != nil {
		t.Fatalf("ExecuteSegmentTurn(main): %v", err)
	}

	// 1. Waiting task (no active delegated attempt) -> CompleteTaskDelegation MUST return 409 no_active_attempt
	// and leave main head ACTIVE & unsealed!
	eng.RecordHarnessAvailability("mock-b", model.AvailabilityUnauthenticated, "login required")
	waitRes, execErr := eng.DelegateTaskFork(ctx, owner, TaskDelegationRequest{
		ParentSegmentID:   mainSegID,
		TaskID:            "task-waiting-no-seal-main",
		Title:             "Waiting task",
		AnchorMasterMsgID: anchorResp.Message.ID,
		WorkspaceDir:      wsDir,
		Harness:           "mock-b",
		Model:             "Neon-B",
	})
	if execErr != nil || !waitRes.Waiting {
		t.Fatalf("expected waiting delegation result, got res=%+v err=%v", waitRes, execErr)
	}
	if _, compErr := eng.CompleteTaskDelegation(ctx, owner, DelegationCompletionRequest{
		TaskID:       "task-waiting-no-seal-main",
		CompleteTask: true,
	}); compErr == nil || compErr.Status != http.StatusConflict || compErr.Code != "no_active_attempt" {
		t.Fatalf("expected 409 no_active_attempt on waiting task, got %v", compErr)
	}
	mainAfterWait, _, _ := eng.store.GetSegmentNode(mainSegID)
	if mainAfterWait.Status != model.SegmentStatusActive {
		t.Fatalf("CRITICAL: waiting task completion corrupted/sealed main head: %+v", mainAfterWait)
	}

	// 2. InspectTaskDelegation by a workspace-scoped CallerAppView on a waiting task (whose
	// task.SegmentID is still unbound main) MUST NOT leak main's messages!
	viewCaller := model.CallerIdentity{
		Kind:      model.CallerAppView,
		ID:        "kanban-ws-view",
		Workspace: waitRes.Task.Workspace,
	}
	viewSnap, execErr := eng.InspectTaskDelegation(viewCaller, "task-waiting-no-seal-main")
	if execErr != nil {
		t.Fatalf("InspectTaskDelegation(view): %v", execErr)
	}
	if len(viewSnap.Messages) != 0 || viewSnap.Segment.SegmentID != "" {
		t.Fatalf("InspectTaskDelegation leaked unauthorized main segment to workspace view: seg=%q msgs=%+v", viewSnap.Segment.SegmentID, viewSnap.Messages)
	}

	// Restore mock-b availability.
	eng.RecordHarnessAvailability("mock-b", model.AvailabilityAvailable, "")

	// 3. 409 branch conflict (BranchRef: "main") MUST fail BEFORE MkdirAll/CreateTask and NEVER poison mock-a!
	badDir := filepath.Join(t.TempDir(), "should-not-exist-on-conflict")
	if _, bErr := eng.DelegateTaskFork(ctx, owner, TaskDelegationRequest{
		ParentSegmentID: mainSegID,
		BranchRef:       "main",
		TaskID:          "task-conflict-no-side-effects",
		Title:           "Bad main branch ref",
		WorkspaceDir:    badDir,
		Harness:         "mock-a",
		Model:           "Neon-A",
	}); bErr == nil || bErr.Status != http.StatusConflict || bErr.Code != "active_fork_cannot_replace_main" {
		t.Fatalf("expected 409 active_fork_cannot_replace_main, got %v", bErr)
	}
	if _, statErr := os.Stat(badDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("conflict error must not create workspace dir on disk")
	}
	if _, foundTask, _ := eng.store.GetTask("task-conflict-no-side-effects"); foundTask {
		t.Fatalf("conflict error must not create orphan task card")
	}
	if avail, _, ok := eng.GetHarnessAvailability("mock-a"); ok && avail != model.AvailabilityAvailable {
		t.Fatalf("409 conflict poisoned healthy harness mock-a availability: %s", avail)
	}

	// 4. Cancelled task MUST be rejected BEFORE seal/merge (segment remains unmerged).
	delCancel, execErr := eng.DelegateTaskFork(ctx, owner, TaskDelegationRequest{
		ParentSegmentID:   mainSegID,
		TaskID:            "task-cancel-before-complete",
		Title:             "Will be cancelled",
		AnchorMasterMsgID: anchorResp.Message.ID,
		WorkspaceDir:      wsDir,
		Harness:           "mock-a",
		Model:             "Neon-A",
	})
	if execErr != nil || !delCancel.Delegated {
		t.Fatalf("DelegateTaskFork(cancel): res=%+v err=%v", delCancel, execErr)
	}
	if _, cErr := eng.CancelTaskManaged(ctx, owner, "task-cancel-before-complete", model.TaskCancelRequest{Reason: "owner stopped"}); cErr != nil {
		t.Fatalf("CancelTaskManaged: %v", cErr)
	}
	if _, compErr := eng.CompleteTaskDelegation(ctx, owner, DelegationCompletionRequest{
		TaskID:       "task-cancel-before-complete",
		AttemptID:    delCancel.Registration.AttemptID,
		Epoch:        delCancel.Registration.AttemptEpoch,
		CompleteTask: true,
	}); compErr == nil || compErr.Status != http.StatusConflict || compErr.Code != "task_terminal" {
		t.Fatalf("expected 409 task_terminal on cancelled task, got %v", compErr)
	}
	cancSeg, _, _ := eng.store.GetSegmentNode(delCancel.Registration.SegmentID)
	if cancSeg.MergedInto != "" {
		t.Fatalf("cancelled task segment must never be merged into main: %+v", cancSeg)
	}

	// 5. Concurrent DelegateTaskFork on same TaskID serializes cleanly, allocates distinct branch refs,
	// and seals/revokes the superseded attempt's segment & token.
	var wg sync.WaitGroup
	concResults := make([]TaskDelegationResult, 2)
	concErrs := make([]*ActionExecError, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			concResults[idx], concErrs[idx] = eng.DelegateTaskFork(ctx, owner, TaskDelegationRequest{
				ParentSegmentID:   mainSegID,
				TaskID:            "task-concurrent-same-id",
				Title:             "Concurrent delegation test",
				AnchorMasterMsgID: anchorResp.Message.ID,
				WorkspaceDir:      wsDir,
				Harness:           "mock-a",
				Model:             "Neon-A",
				Effort:            "high",
			})
		}(i)
	}
	wg.Wait()
	if concErrs[0] != nil || concErrs[1] != nil || !concResults[0].Delegated || !concResults[1].Delegated {
		t.Fatalf("expected both serialized delegations to succeed: err0=%v err1=%v res0=%+v res1=%+v",
			concErrs[0], concErrs[1], concResults[0].Delegated, concResults[1].Delegated)
	}
	if concResults[0].Registration.BranchRef == concResults[1].Registration.BranchRef ||
		concResults[0].Registration.SegmentID == concResults[1].Registration.SegmentID {
		t.Fatalf("concurrent delegations collided on branch/segment: %+v vs %+v", concResults[0].Registration, concResults[1].Registration)
	}
	// Identify earlier (epoch 1) vs winning (epoch 2) attempt: earlier segment must be sealed & token revoked!
	firstRes, secondRes := concResults[0], concResults[1]
	if firstRes.Registration.AttemptEpoch > secondRes.Registration.AttemptEpoch {
		firstRes, secondRes = secondRes, firstRes
	}
	firstSegNode, _, _ := eng.store.GetSegmentNode(firstRes.Registration.SegmentID)
	if firstSegNode.Status != model.SegmentStatusSealed {
		t.Fatalf("superseded attempt segment %s must be sealed, got %s", firstSegNode.SegmentID, firstSegNode.Status)
	}
	if _, authErr := eng.auth.AuthenticateBearer("Bearer " + firstRes.Grant.Token); authErr == nil {
		t.Fatalf("superseded attempt token must be revoked immediately")
	}

	// Superseded attempt caller MUST NOT read newer attempt's messages via InspectTaskDelegation!
	oldSegCaller := model.CallerIdentity{
		Kind:      model.CallerSegmentAttempt,
		ID:        firstRes.Registration.SegmentID + "/" + firstRes.Registration.AttemptID,
		SegmentID: firstRes.Registration.SegmentID,
		AttemptID: firstRes.Registration.AttemptID,
		Scope:     firstRes.Segment.Scope,
		Workspace: firstRes.Segment.WorkspaceID,
	}
	oldSnap, execErr := eng.InspectTaskDelegation(oldSegCaller, "task-concurrent-same-id")
	if execErr != nil {
		t.Fatalf("InspectTaskDelegation(oldSegCaller): %v", execErr)
	}
	if len(oldSnap.Messages) != 0 || oldSnap.Segment.SegmentID != "" {
		t.Fatalf("superseded attempt leaked newer attempt segment %q messages: %+v", oldSnap.Segment.SegmentID, oldSnap.Messages)
	}

	// 6. Cold-slot restore on a task segment preserves RequestedEffort ("high") AND native_fork
	// persists across slot close!
	if err := eng.closeSegmentSlot(secondRes.Registration.SegmentID); err != nil {
		t.Fatalf("closeSegmentSlot: %v", err)
	}
	slotAfterClose, okSlot := eng.InspectDriverSlot(secondRes.Registration.SegmentID)
	if !okSlot || slotAfterClose.ForkMethod != ForkMethodNativeACPFork {
		t.Fatalf("expected persisted native_fork after slot close, got ok=%v slot=%+v", okSlot, slotAfterClose)
	}
	if _, err := eng.ExecuteSegmentTurn(ctx, secondRes.Registration.SegmentID, "turn after cold restore"); err != nil {
		t.Fatalf("ExecuteSegmentTurn(after cold restore): %v", err)
	}
	slotRestored, _ := eng.InspectDriverSlot(secondRes.Registration.SegmentID)
	if slotRestored.ActualEffort != "high" {
		t.Fatalf("cold-slot restore dropped task RequestedEffort=high, got %q", slotRestored.ActualEffort)
	}

	// 7. hot_merge onto a rotate-created main head MUST reconstruct as Mode="hot_merge" (NOT rotate_merge)!
	// First rotate_merge task-concurrent-same-id onto main so main's new head has ForkTrigger==rotate.
	compRot, execErr := eng.CompleteTaskDelegation(ctx, owner, DelegationCompletionRequest{
		TaskID:       "task-concurrent-same-id",
		TargetRef:    "main",
		ForceRotate:  true,
		CompleteTask: true,
	})
	if execErr != nil || compRot.Receipt.Mode != "rotate_merge" {
		t.Fatalf("expected rotate_merge first, got res=%+v err=%v", compRot, execErr)
	}
	rotatedMainHeadID := compRot.Receipt.TargetSegmentID

	// Now delegate a second task and hot_merge it onto rotatedMainHeadID!
	delHot, execErr := eng.DelegateTaskFork(ctx, owner, TaskDelegationRequest{
		ParentSegmentID:   rotatedMainHeadID,
		TaskID:            "task-hot-on-rotated-head",
		Title:             "Hot merge onto rotate head",
		AnchorMasterMsgID: anchorResp.Message.ID,
		WorkspaceDir:      wsDir,
		Harness:           "mock-b",
		Model:             "Neon-B",
	})
	if execErr != nil || !delHot.Delegated {
		t.Fatalf("DelegateTaskFork(hot): res=%+v err=%v", delHot, execErr)
	}
	compHot, execErr := eng.CompleteTaskDelegation(ctx, owner, DelegationCompletionRequest{
		TaskID:          "task-hot-on-rotated-head",
		TargetRef:       "main",
		ForceCheckpoint: true,
		ForceRotate:     false,
		CompleteTask:    true,
	})
	if execErr != nil || compHot.Receipt.Mode != "hot_merge" {
		t.Fatalf("expected hot_merge onto rotated head, got res=%+v err=%v", compHot, execErr)
	}
	hotSnap, execErr := eng.InspectTaskDelegation(owner, "task-hot-on-rotated-head")
	if execErr != nil {
		t.Fatalf("InspectTaskDelegation(hot): %v", execErr)
	}
	if hotSnap.MergeReceipt == nil || hotSnap.MergeReceipt.Mode != "hot_merge" ||
		hotSnap.MergeReceipt.RotatedFromSegmentID != "" ||
		hotSnap.MergeReceipt.TargetSegmentID != rotatedMainHeadID ||
		hotSnap.MergeReceipt.MergeMessageID == "" {
		t.Fatalf("hot_merge onto rotate-created head misclassified in receipt: %+v", hotSnap.MergeReceipt)
	}
}
