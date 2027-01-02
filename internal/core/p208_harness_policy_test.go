package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/storage"
)

// p208MockRunner is a deterministic fake ACP SessionRunner implementing both
// SessionMetadataProvider and EffortSetter for P2-08 policy/verification tests (D158).
type p208MockRunner struct {
	mu           sync.Mutex
	alive        bool
	startOpts    acpclient.StartOptions
	meta         acpclient.ProbeResult
	effortCalls  []string
	promptCount  *atomic.Int32
	promptModels *sync.Map // actualModel -> *atomic.Int32
	onStart      func(opts acpclient.StartOptions) error
	onNewSession func(cwd, modelID, effort string) (string, acpclient.ProbeResult, error)
	onPrompt     func(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error)
}

var (
	_ acpclient.SessionRunner           = (*p208MockRunner)(nil)
	_ acpclient.SessionMetadataProvider = (*p208MockRunner)(nil)
	_ acpclient.EffortSetter            = (*p208MockRunner)(nil)
)

func (r *p208MockRunner) Start(ctx context.Context, opts acpclient.StartOptions) error {
	r.mu.Lock()
	r.startOpts = opts
	r.mu.Unlock()
	if r.onStart != nil {
		if err := r.onStart(opts); err != nil {
			return err
		}
	}
	r.mu.Lock()
	r.alive = true
	r.mu.Unlock()
	return nil
}

func (r *p208MockRunner) NewSession(ctx context.Context, cwd, modelID, effort string) (string, error) {
	if r.onNewSession != nil {
		sid, meta, err := r.onNewSession(cwd, modelID, effort)
		r.mu.Lock()
		r.meta = meta
		r.mu.Unlock()
		return sid, err
	}
	r.mu.Lock()
	r.meta = acpclient.ProbeResult{
		CurrentModel:  modelID,
		CurrentEffort: effort,
	}
	r.mu.Unlock()
	return "p208-sess-1", nil
}

func (r *p208MockRunner) RestoreSession(ctx context.Context, sessionID, cwd, modelID, effort string) (string, error) {
	if r.onNewSession != nil {
		_, meta, err := r.onNewSession(cwd, modelID, effort)
		r.mu.Lock()
		r.meta = meta
		r.mu.Unlock()
		if err != nil {
			return "", err
		}
		return acpclient.RestoreMethodResume, nil
	}
	r.mu.Lock()
	r.meta = acpclient.ProbeResult{
		CurrentModel:  modelID,
		CurrentEffort: effort,
	}
	r.mu.Unlock()
	return acpclient.RestoreMethodResume, nil
}

func (r *p208MockRunner) SetEffort(ctx context.Context, sessionID, effort string) error {
	r.mu.Lock()
	r.effortCalls = append(r.effortCalls, effort)
	r.meta.CurrentEffort = effort
	r.mu.Unlock()
	return nil
}

func (r *p208MockRunner) SessionMetadata() acpclient.ProbeResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.meta
}

func (r *p208MockRunner) Prompt(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
	if r.promptCount != nil {
		r.promptCount.Add(1)
	}
	r.mu.Lock()
	actModel := r.meta.CurrentModel
	r.mu.Unlock()
	if r.promptModels != nil {
		v, _ := r.promptModels.LoadOrStore(actModel, &atomic.Int32{})
		v.(*atomic.Int32).Add(1)
	}
	if r.onPrompt != nil {
		return r.onPrompt(ctx, sessionID, text, onEvent)
	}
	if onEvent != nil {
		onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "ok:" + actModel})
	}
	return "end_turn", nil
}

func (r *p208MockRunner) Cancel(ctx context.Context, sessionID string) error { return nil }
func (r *p208MockRunner) Capabilities() acpclient.Capabilities {
	return acpclient.Capabilities{CanResume: true, CanLoad: true}
}
func (r *p208MockRunner) Alive() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.alive
}
func (r *p208MockRunner) Close() error {
	r.mu.Lock()
	r.alive = false
	r.mu.Unlock()
	return nil
}

func boolPtr(b bool) *bool    { return &b }
func strPtr(s string) *string { return &s }
func intPtr(i int) *int       { return &i }
func int64Ptr(i int64) *int64 { return &i }

func mustMarshalParams(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	return b
}

// V2-43: Config schema/describe, immediate font_size, next-turn effort without cancelling
// in-flight turn or bumping driverEpoch, failed model switch + offline rollback (without
// restoring revoked permissions), standalone owner guard, and end-to-end secret redaction.
func TestP208_V2_43_ConfigDescribeFontEffortRollbackAndSecretRedaction(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "neon-v1"
	cfg.Harness.Effort = "low"
	const topSecret = "sk-ant-ultra-secret-value-99999"
	const customSecret = "tok-custom-secret-88888"
	cfg.Harness.ExtraEnv = map[string]string{
		"ANTHROPIC_API_KEY": topSecret,
	}
	cfg.CustomAgents = []model.CustomAgentConfig{
		{
			ID:      "my-cli",
			Name:    "My CLI",
			Command: "/bin/echo",
			Env:     map[string]string{"MY_SECRET_TOKEN": customSecret},
		},
	}
	cfg.HarnessPolicies = map[string]model.HarnessPolicy{
		"claude": {
			HarnessID: "claude",
			Mode:      model.PolicyModeAllowlist,
			Models: map[string]model.ModelPermissionRule{
				"neon-v1": {ModelID: "neon-v1", AllowUse: boolPtr(true), PresentInCatalog: true},
				"neon-v2": {ModelID: "neon-v2", AllowUse: boolPtr(true), PresentInCatalog: true},
				"banned":  {ModelID: "banned", AllowUse: boolPtr(false), PresentInCatalog: true},
			},
		},
	}

	var mu sync.Mutex
	var runners []*p208MockRunner
	inFlightStarted := make(chan struct{}, 2)
	releaseInFlight := make(chan struct{})
	var failModelApply atomic.Bool

	eng, err := NewEngine(EngineOptions{
		Config: cfg,
		NewACPClient: func() acpclient.SessionRunner {
			r := &p208MockRunner{
				onNewSession: func(cwd, modelID, effort string) (string, acpclient.ProbeResult, error) {
					if failModelApply.Load() && modelID == "neon-v2" {
						return "", acpclient.ProbeResult{}, acpclient.ErrModelApplyFailed
					}
					return "sess-" + modelID, acpclient.ProbeResult{
						CurrentModel:  modelID,
						CurrentEffort: effort,
					}, nil
				},
				onPrompt: func(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
					if strings.Contains(text, "hold-turn-1") {
						inFlightStarted <- struct{}{}
						select {
						case <-releaseInFlight:
						case <-ctx.Done():
							return "", ctx.Err()
						}
					}
					if onEvent != nil {
						onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "reply:" + sessionID})
					}
					return "end_turn", nil
				},
			}
			mu.Lock()
			runners = append(runners, r)
			mu.Unlock()
			return r
		},
		Browser: &fakeBrowser{},
		DiscoverAgents: func(custom []model.CustomAgentConfig) []model.DiscoveredAgent {
			return []model.DiscoveredAgent{
				{ID: "claude", Name: "Claude Code", Command: "claude-agent-acp", Installed: true, BinaryPath: "/usr/bin/claude"},
				{ID: "my-cli", Name: "My CLI", Command: "/bin/echo", Installed: true, BinaryPath: "/bin/echo", Custom: true},
			}
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	evCh, unsub := eng.Subscribe()
	defer unsub()
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner_cli"}

	// 1. Query config list & describe.
	descResp, execErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionConfigDescribe,
	})
	if execErr != nil {
		t.Fatalf("config.describe: %v", execErr)
	}
	desc := descResp.Data.(model.ConfigDescribeResponse)
	if len(desc.Fields) < 10 {
		t.Fatalf("expected full self-describing field catalog, got %d", len(desc.Fields))
	}
	// Verify font_size constraint shared with UI/CLI (invalid font size 99 must fail).
	if _, err := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionConfigSet,
		Params: mustMarshalParams(t, model.ConfigSetRequest{FontSize: intPtr(99)}),
	}); err == nil || err.Status != http.StatusBadRequest {
		t.Fatalf("expected 400 for out-of-range font_size=99, got %v", err)
	}

	// 2. Update font_size -> immediate, creates v2, emits sanitized EventConfigChanged (ZERO secrets!).
	fontResp, execErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionConfigSet,
		Params: mustMarshalParams(t, model.ConfigSetRequest{FontSize: intPtr(16)}),
	})
	if execErr != nil {
		t.Fatalf("config.set font_size=16: %v", execErr)
	}
	if fontResp.Effective != "immediate" {
		t.Fatalf("font_size effective = %q, want immediate", fontResp.Effective)
	}
	cfgEv := waitForEvent(t, evCh, 2*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventConfigChanged && ev.Config != nil && ev.Config.FontSize == 16
	})
	evBytes, _ := json.Marshal(cfgEv)
	if strings.Contains(string(evBytes), topSecret) || strings.Contains(string(evBytes), customSecret) {
		t.Fatalf("secret leaked into EventConfigChanged: %s", string(evBytes))
	}
	if cfgEv.Config.Harness.ExtraEnv["ANTHROPIC_API_KEY"] != model.RedactedSecretValue {
		t.Fatalf("expected redacted placeholder in EventConfigChanged, got %q", cfgEv.Config.Harness.ExtraEnv["ANTHROPIC_API_KEY"])
	}

	// 3. Verify Snapshot() and config.get and config.history NEVER leak secrets, and direct secret read is forbidden!
	snapBytes, _ := json.Marshal(eng.Snapshot())
	if strings.Contains(string(snapBytes), topSecret) || strings.Contains(string(snapBytes), customSecret) {
		t.Fatalf("secret leaked into Snapshot()")
	}
	if _, sErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionConfigGet,
		Params: mustMarshalParams(t, map[string]string{"key": "ANTHROPIC_API_KEY"}),
	}); sErr == nil || sErr.Code != "secret_read_forbidden" {
		t.Fatalf("expected secret_read_forbidden for ANTHROPIC_API_KEY, got %v", sErr)
	}
	if _, sErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionConfigGet,
		Params: mustMarshalParams(t, map[string]string{"key": "extra_env"}),
	}); sErr == nil || sErr.Code != "secret_read_forbidden" {
		t.Fatalf("expected secret_read_forbidden for extra_env, got %v", sErr)
	}

	// 4. Start an in-flight turn on neon-v1; change Harness.Effort mid-turn -> MUST NOT bump driverEpoch
	// or cancel in-flight turn, and MUST apply via SetEffort on the next turn!
	epochBeforeEffort := eng.DriverEpoch()
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "hold-turn-1"}); err != nil {
		t.Fatalf("Send turn 1: %v", err)
	}
	<-inFlightStarted

	effResp, execErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionConfigSet,
		Params: mustMarshalParams(t, model.ConfigSetRequest{Effort: strPtr("high")}),
	})
	if execErr != nil {
		t.Fatalf("config.set effort=high: %v", execErr)
	}
	if effResp.Effective != "next_turn" {
		t.Fatalf("effort effective = %q, want next_turn", effResp.Effective)
	}
	if eng.DriverEpoch() != epochBeforeEffort {
		t.Fatalf("effort update bumped driverEpoch: before=%d after=%d", epochBeforeEffort, eng.DriverEpoch())
	}
	viewMid := eng.BuildConfigView("main")
	if viewMid.Pending == nil || viewMid.Pending.Effort != "high" || viewMid.Pending.EffectiveTiming != "next_turn" {
		t.Fatalf("expected pending effort=high (next_turn), got %+v", viewMid.Pending)
	}

	close(releaseInFlight)
	waitForEvent(t, evCh, 3*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerDot && strings.Contains(ev.Message.Text, "reply:sess-neon-v1")
	})

	// Turn 2 reuses the same session and applies Effort="high" via EffortSetter!
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "turn-2"}); err != nil {
		t.Fatalf("Send turn 2: %v", err)
	}
	waitForEvent(t, evCh, 3*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerDot
	})
	mu.Lock()
	firstRunner := runners[0]
	firstRunner.mu.Lock()
	effCalls := append([]string(nil), firstRunner.effortCalls...)
	firstRunner.mu.Unlock()
	mu.Unlock()
	if len(effCalls) == 0 || effCalls[len(effCalls)-1] != "high" {
		t.Fatalf("expected SetEffort(high) before turn 2, got %v", effCalls)
	}
	// Verify real secrets were preserved in memory even after multiple config updates!
	if eng.getConfig().Harness.ExtraEnv["ANTHROPIC_API_KEY"] != topSecret {
		t.Fatalf("config updates clobbered underlying secret value")
	}

	// 5. Reject switching directly to policy-banned model (keeps previous valid model).
	if _, err := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionConfigSet,
		Params: mustMarshalParams(t, model.ConfigSetRequest{Model: strPtr("banned")}),
	}); err == nil || err.Status != http.StatusForbidden {
		t.Fatalf("expected 403 switching to banned model, got %v", err)
	}
	if eng.getConfig().Harness.Model != "neon-v1" {
		t.Fatalf("failed switch mutated saved model: %q", eng.getConfig().Harness.Model)
	}

	// 6. Switch to neon-v2 when driver fails NewSession (ErrModelApplyFailed) -> failure surfaced,
	// then repair offline via config.rollback back to the working version!
	workingVer := eng.ConfigVersion()
	failModelApply.Store(true)
	if _, err := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionConfigSet,
		Params: mustMarshalParams(t, model.ConfigSetRequest{Model: strPtr("neon-v2")}),
	}); err != nil {
		t.Fatalf("config.set neon-v2: %v", err)
	}
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "trigger-failed-switch"}); err != nil {
		t.Fatalf("Send turn 3: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for eng.GetHarnessStatus("main").Actual.VerificationStatus != model.VerifyStatusMismatch {
		if time.Now().After(deadline) {
			t.Fatalf("expected VerifyStatusMismatch after failed model apply, got %+v", eng.GetHarnessStatus("main"))
		}
		time.Sleep(15 * time.Millisecond)
	}
	// Roll back to workingVer (neon-v1) -> creates a NEW monotonic version and heals the parked turn!
	verBeforeRollback := eng.ConfigVersion()
	rbResp, execErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionConfigRollback,
		Params: mustMarshalParams(t, model.ConfigRollbackRequest{TargetVersion: workingVer}),
	})
	if execErr != nil {
		t.Fatalf("config.rollback to v%d: %v", workingVer, execErr)
	}
	rbView := rbResp.Data.(model.ConfigView)
	if rbView.Version <= verBeforeRollback || rbView.Model != "neon-v1" {
		t.Fatalf("unexpected rollback result: %+v (prev ver=%d)", rbView, verBeforeRollback)
	}

	// 7. Revoke neon-v2 permission, then attempt rollback to the version that used neon-v2 ->
	// MUST BE DENIED (rollback NEVER restores revoked permissions!).
	neonV2Ver := verBeforeRollback
	if _, err := eng.UpdateModelPolicy(owner, "claude", "neon-v2", model.ModelPolicySetRequest{
		AllowUse: boolPtr(false),
	}); err != nil {
		t.Fatalf("revoke neon-v2: %v", err)
	}
	if _, err := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionConfigRollback,
		Params: mustMarshalParams(t, model.ConfigRollbackRequest{TargetVersion: neonV2Ver}),
	}); err == nil || err.Code != "rollback_policy_denied" {
		t.Fatalf("expected rollback_policy_denied when rolling back to revoked model v%d, got %v", neonV2Ver, err)
	}

	// 8. Verify config history is completely sanitized (zero secrets).
	histBytes, _ := json.Marshal(eng.ConfigHistory())
	if strings.Contains(string(histBytes), topSecret) || strings.Contains(string(histBytes), customSecret) {
		t.Fatalf("secret leaked into ConfigHistory: %s", string(histBytes))
	}
}

// V2-50: Two CLIs providing Neon + two aliases actually sharing one login environment.
func TestP208_V2_50_TwoCLIsNeonAndSharedLoginAliasIsolation(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	cfg.CustomAgents = []model.CustomAgentConfig{
		{ID: "cli-a", Name: "CLI A", Command: "/opt/bin/cli-a"},
		{ID: "cli-b", Name: "CLI B", Command: "/opt/bin/cli-b"},
		// Two aliases pointing to the SAME underlying CLI binary without isolated profile env vars.
		{ID: "agy-a", Name: "AGY Alias A", Command: "/opt/bin/agy"},
		{ID: "agy-b", Name: "AGY Alias B", Command: "/opt/bin/agy"},
		// A genuinely isolated alias with its own local profile directory (mock-verified per D158).
		{ID: "agy-isolated", Name: "AGY Isolated", Command: "/opt/bin/agy", Env: map[string]string{"AGY_PROFILE_DIR": "/tmp/agy-profile-separate"}},
	}

	eng, err := NewEngine(EngineOptions{
		Config:  cfg,
		Browser: &fakeBrowser{},
		DiscoverAgents: func(custom []model.CustomAgentConfig) []model.DiscoveredAgent {
			out := make([]model.DiscoveredAgent, 0, len(custom))
			for _, ca := range custom {
				out = append(out, model.DiscoveredAgent{
					ID:         ca.ID,
					Name:       ca.Name,
					Command:    ca.Command,
					Installed:  true,
					BinaryPath: ca.Command,
					Custom:     true,
					Models:     []model.ModelOption{acpclient.DefaultModelOption()},
				})
			}
			return out
		},
		ProbeAgent: func(ctx context.Context, opts acpclient.StartOptions) (acpclient.ProbeResult, error) {
			switch string(opts.Config.Kind) {
			case "cli-a":
				return acpclient.ProbeResult{
					Models:       []model.ModelOption{{ID: "neon", Name: "Neon"}},
					CurrentModel: "neon",
				}, nil
			case "cli-b":
				return acpclient.ProbeResult{
					Models:       []model.ModelOption{{ID: "neon", Name: "Neon"}},
					CurrentModel: "neon",
				}, nil
			case "agy-a", "agy-b":
				return acpclient.ProbeResult{
					Models:              []model.ModelOption{{ID: "neon", Name: "Neon"}},
					CurrentModel:        "neon",
					LoginEnvFingerprint: "env:shared-agy-login-fp",
				}, nil
			case "agy-isolated":
				return acpclient.ProbeResult{
					Models:              []model.ModelOption{{ID: "neon", Name: "Neon"}},
					CurrentModel:        "neon",
					LoginEnvFingerprint: "env:isolated-agy-login-fp",
				}, nil
			default:
				return acpclient.ProbeResult{}, errors.New("unknown harness")
			}
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	for _, id := range []string{"cli-a", "cli-b", "agy-a", "agy-b", "agy-isolated"} {
		if _, err := eng.ProbeHarnessSync(context.Background(), id); err != nil {
			t.Fatalf("ProbeHarnessSync(%s): %v", id, err)
		}
	}

	// Mark cli-a quota exhausted -> cli-b must remain independently available!
	eng.RecordHarnessAvailability("cli-a", model.AvailabilityQuotaExhausted, "quota exceeded on cli-a")

	// Allow autonomous on cli-a/neon while keeping cli-b/neon manual-only -> must be completely distinct!
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}
	if _, err := eng.UpdateModelPolicy(owner, "cli-a", "neon", model.ModelPolicySetRequest{
		AllowUse:        boolPtr(true),
		AllowAutonomous: boolPtr(true),
	}); err != nil {
		t.Fatalf("UpdateModelPolicy(cli-a/neon): %v", err)
	}

	summaries := make(map[string]model.HarnessSummaryView)
	for _, s := range eng.ListHarnessSummaries() {
		summaries[s.ID] = s
	}

	// 1. cli-a and cli-b are distinct real harnesses with independent availability & rules.
	if summaries["cli-a"].Availability != model.AvailabilityQuotaExhausted {
		t.Fatalf("cli-a availability = %q, want quota_exhausted", summaries["cli-a"].Availability)
	}
	if summaries["cli-b"].Availability != model.AvailabilityAvailable {
		t.Fatalf("cli-b availability = %q, want available (must be recorded independently)", summaries["cli-b"].Availability)
	}
	if !eng.EvaluateModelInvocation("cli-a", "neon", model.CallPurposeAutonomousFork, nil, "", "", nil).Allowed {
		t.Fatal("expected cli-a/neon autonomous allowed")
	}
	if eng.EvaluateModelInvocation("cli-b", "neon", model.CallPurposeAutonomousFork, nil, "", "", nil).Allowed {
		t.Fatal("expected cli-b/neon autonomous DENIED (cli-a policy must not bleed into cli-b)")
	}

	// 2. agy-a and agy-b share one login environment -> MUST be marked shared, NEVER claim separate account!
	agyA := summaries["agy-a"]
	agyB := summaries["agy-b"]
	if agyA.LoginIsolation != model.LoginIsolationShared || agyA.ClaimsSeparateAccount {
		t.Fatalf("agy-a expected shared login without claiming separate account, got %+v", agyA)
	}
	if agyB.LoginIsolation != model.LoginIsolationShared || agyB.ClaimsSeparateAccount {
		t.Fatalf("agy-b expected shared login without claiming separate account, got %+v", agyB)
	}
	if len(agyA.SharedLoginWith) != 1 || agyA.SharedLoginWith[0] != "agy-b" {
		t.Fatalf("agy-a SharedLoginWith = %v, want [agy-b]", agyA.SharedLoginWith)
	}

	// 3. agy-isolated has a distinct verified login fingerprint from peers on the same binary.
	if summaries["agy-isolated"].LoginIsolation != model.LoginIsolationIsolated || !summaries["agy-isolated"].ClaimsSeparateAccount {
		t.Fatalf("agy-isolated expected isolated login, got %+v", summaries["agy-isolated"])
	}
}

// V2-51: Main segment quota exhausted while another harness is available ->
// ZERO automatic switch, original selection retained, waiting reason + unverified intent reported,
// switches ONLY after owner explicitly specifies the new harness/model.
func TestP208_V2_51_MainQuotaExhaustedNoAutoSwitchAndVerifyOldIntent(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "neon-a"

	var claudePrompts atomic.Int32
	var codexPrompts atomic.Int32

	eng, err := NewEngine(EngineOptions{
		Config: cfg,
		NewACPClient: func() acpclient.SessionRunner {
			return &p208MockRunner{
				onPrompt: func(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
					if strings.HasPrefix(sessionID, "sess-claude") {
						claudePrompts.Add(1)
						return "", errors.New("HTTP 429 insufficient_quota: monthly quota exhausted")
					}
					codexPrompts.Add(1)
					if onEvent != nil {
						onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "handled-by-codex"})
					}
					return "end_turn", nil
				},
				onNewSession: func(cwd, modelID, effort string) (string, acpclient.ProbeResult, error) {
					prefix := "sess-claude-"
					if modelID == "neon-b" {
						prefix = "sess-codex-"
					}
					return prefix + modelID, acpclient.ProbeResult{CurrentModel: modelID, CurrentEffort: effort}, nil
				},
			}
		},
		Browser: &fakeBrowser{},
		DiscoverAgents: func(custom []model.CustomAgentConfig) []model.DiscoveredAgent {
			return []model.DiscoveredAgent{
				{ID: "claude", Name: "Claude Code", Command: "claude-agent-acp", Installed: true, BinaryPath: "/usr/bin/claude"},
				{ID: "codex", Name: "Codex CLI", Command: "codex-acp", Installed: true, BinaryPath: "/usr/bin/codex"},
			}
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	evCh, unsub := eng.Subscribe()
	defer unsub()

	// Send master message -> claude hits quota exhaustion.
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "important master request"}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		st := eng.GetHarnessStatus("main")
		if st.WaitingReason != "" && eng.Snapshot().Status.WaitingQueue >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for quota pause; status=%+v snap=%+v", eng.GetHarnessStatus("main"), eng.Snapshot().Status)
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Assert ZERO auto-switch: main still configured to claude/neon-a, codex received ZERO prompts!
	if eng.getConfig().Harness.Kind != model.HarnessClaude || eng.getConfig().Harness.Model != "neon-a" {
		t.Fatalf("main auto-switched away from claude/neon-a: %+v", eng.getConfig().Harness)
	}
	if codexPrompts.Load() != 0 {
		t.Fatalf("codex received %d unexpected auto-routed prompts, want 0", codexPrompts.Load())
	}
	hStatus := eng.GetHarnessStatus("main")
	if !hStatus.AutoRoutingDisabled {
		t.Fatal("expected AutoRoutingDisabled=true")
	}
	if hStatus.UnverifiedIntents < 1 {
		t.Fatalf("expected unverified intent preserved for old request verification before switching, got %d", hStatus.UnverifiedIntents)
	}
	if len(hStatus.AvailableHarnesses) == 0 || hStatus.AvailableHarnesses[0] != "codex" {
		t.Fatalf("expected codex listed as available alternative, got %v", hStatus.AvailableHarnesses)
	}

	// Owner inspects/resolves old unverified intent, then explicitly switches main to codex/neon-b.
	intents, _ := eng.store.ListWriteIntents()
	for _, rec := range intents {
		if rec.Status == model.WorkIntentDispatchedUnverified {
			_ = eng.CancelWriteIntent(rec.Key, "verified_not_executed_on_claude")
		}
	}
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}
	codexKind := model.HarnessCodex
	if _, execErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionConfigSet,
		Params: mustMarshalParams(t, model.ConfigSetRequest{
			Harness: &codexKind,
			Model:   strPtr("neon-b"),
		}),
	}); execErr != nil {
		t.Fatalf("owner switch to codex/neon-b: %v", execErr)
	}

	// Parked master message now drains cleanly on codex/neon-b!
	waitForEvent(t, evCh, 3*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && strings.Contains(ev.Message.Text, "handled-by-codex")
	})
	if codexPrompts.Load() != 1 {
		t.Fatalf("expected exactly 1 prompt on codex after explicit switch, got %d", codexPrompts.Load())
	}
}

// V2-57: Per-harness denylist, empty allowlist, allow_all + catalog add/remove/re-add
// preserving saved rules across disappearances, exact real model ID matching, and mode-switch diff.
func TestP208_V2_57_PerHarnessAllowAllDenylistAllowlistAndCatalogChurn(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	cfg.CustomAgents = []model.CustomAgentConfig{
		{ID: "harness-a", Name: "Harness A", Command: "/opt/a"},
		{ID: "harness-b", Name: "Harness B", Command: "/opt/b"},
		{ID: "harness-c", Name: "Harness C", Command: "/opt/c"},
	}

	var mu sync.Mutex
	catalogs := map[string][]model.ModelOption{
		"harness-a": {{ID: "neon", Name: "Neon"}},
		"harness-b": {{ID: "neon", Name: "Neon"}},
		"harness-c": {{ID: "neon", Name: "Neon"}},
	}

	eng, err := NewEngine(EngineOptions{
		Config:  cfg,
		Browser: &fakeBrowser{},
		DiscoverAgents: func(custom []model.CustomAgentConfig) []model.DiscoveredAgent {
			out := make([]model.DiscoveredAgent, 0, len(custom))
			for _, ca := range custom {
				out = append(out, model.DiscoveredAgent{
					ID: ca.ID, Name: ca.Name, Command: ca.Command, Installed: true, BinaryPath: ca.Command, Custom: true,
				})
			}
			return out
		},
		ProbeAgent: func(ctx context.Context, opts acpclient.StartOptions) (acpclient.ProbeResult, error) {
			mu.Lock()
			mods := cloneModelOptions(catalogs[string(opts.Config.Kind)])
			mu.Unlock()
			return acpclient.ProbeResult{Models: mods}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}

	// Configure A = denylist (neon denied), B = EMPTY allowlist (all denied!), C = allow_all.
	denyMode := model.PolicyModeDenylist
	allowlistMode := model.PolicyModeAllowlist
	allowAllMode := model.PolicyModeAllowAll

	if _, err := eng.UpdateHarnessPolicy(owner, "harness-a", model.HarnessPolicySetRequest{
		Mode: &denyMode,
		Models: map[string]model.ModelPolicyPatch{
			"neon": {AllowUse: boolPtr(false)},
		},
	}); err != nil {
		t.Fatalf("set harness-a denylist: %v", err)
	}
	if _, err := eng.UpdateHarnessPolicy(owner, "harness-b", model.HarnessPolicySetRequest{
		Mode: &allowlistMode,
	}); err != nil {
		t.Fatalf("set harness-b empty allowlist: %v", err)
	}
	if _, err := eng.UpdateHarnessPolicy(owner, "harness-c", model.HarnessPolicySetRequest{
		Mode: &allowAllMode,
	}); err != nil {
		t.Fatalf("set harness-c allow_all: %v", err)
	}

	// Probe initial catalog on all three harnesses.
	for _, id := range []string{"harness-a", "harness-b", "harness-c"} {
		if _, err := eng.ProbeHarnessSync(context.Background(), id); err != nil {
			t.Fatalf("initial probe %s: %v", id, err)
		}
	}

	// Verify exact per-harness matching on "neon" (display name "Neon" never bleeds across harnesses!).
	if eng.EvaluateModelInvocation("harness-a", "neon", model.CallPurposeMainChat, nil, "", "", nil).Allowed {
		t.Fatal("harness-a/neon should be DENIED by denylist")
	}
	if eng.EvaluateModelInvocation("harness-b", "neon", model.CallPurposeMainChat, nil, "", "", nil).Allowed {
		t.Fatal("harness-b/neon should be DENIED by empty allowlist")
	}
	if !eng.EvaluateModelInvocation("harness-c", "neon", model.CallPurposeMainChat, nil, "", "", nil).Allowed {
		t.Fatal("harness-c/neon should be ALLOWED by allow_all")
	}
	// Newly discovered allowed model defaults to manual-only (allow_autonomous=false)!
	if eng.EvaluateModelInvocation("harness-c", "neon", model.CallPurposeAutonomousFork, nil, "", "", nil).Allowed {
		t.Fatal("newly discovered harness-c/neon must default to manual-only (allow_autonomous=false)")
	}

	// Add new model "nova" to all 3 catalogs and REMOVE "neon" from harness-a!
	mu.Lock()
	catalogs["harness-a"] = []model.ModelOption{{ID: "nova", Name: "Nova"}} // neon temporarily disappears!
	catalogs["harness-b"] = []model.ModelOption{{ID: "neon", Name: "Neon"}, {ID: "nova", Name: "Nova"}}
	catalogs["harness-c"] = []model.ModelOption{{ID: "neon", Name: "Neon"}, {ID: "nova", Name: "Nova"}}
	mu.Unlock()

	probeA2, err := eng.ProbeHarnessSync(context.Background(), "harness-a")
	if err != nil {
		t.Fatalf("probe2 harness-a: %v", err)
	}
	if len(probeA2.NewlyDiscovered) != 1 || probeA2.NewlyDiscovered[0] != "nova" {
		t.Fatalf("expected NewlyDiscovered=[nova], got %v", probeA2.NewlyDiscovered)
	}
	// "nova" obeys each harness's mode!
	if !eng.EvaluateModelInvocation("harness-a", "nova", model.CallPurposeMainChat, nil, "", "", nil).Allowed {
		t.Fatal("harness-a/nova should be ALLOWED by denylist")
	}
	if _, err := eng.ProbeHarnessSync(context.Background(), "harness-b"); err != nil {
		t.Fatalf("probe2 harness-b: %v", err)
	}
	if eng.EvaluateModelInvocation("harness-b", "nova", model.CallPurposeMainChat, nil, "", "", nil).Allowed {
		t.Fatal("harness-b/nova should be DENIED by empty allowlist")
	}
	if _, err := eng.ProbeHarnessSync(context.Background(), "harness-c"); err != nil {
		t.Fatalf("probe2 harness-c: %v", err)
	}
	if !eng.EvaluateModelInvocation("harness-c", "nova", model.CallPurposeMainChat, nil, "", "", nil).Allowed {
		t.Fatal("harness-c/nova should be ALLOWED by allow_all")
	}

	// Verify harness-a retained neon's saved deny rule with PresentInCatalog=false!
	polA, ok := eng.GetHarnessPolicy("harness-a")
	if !ok {
		t.Fatal("missing harness-a policy")
	}
	neonRule, exists := polA.Models["neon"]
	if !exists || neonRule.PresentInCatalog || neonRule.AllowUse == nil || *neonRule.AllowUse {
		t.Fatalf("expected harness-a/neon rule retained with PresentInCatalog=false, AllowUse=false; got %+v", neonRule)
	}

	// Re-add "neon" to harness-a catalog -> rediscovered with original restriction intact!
	mu.Lock()
	catalogs["harness-a"] = []model.ModelOption{{ID: "neon", Name: "Neon"}, {ID: "nova", Name: "Nova"}}
	mu.Unlock()
	probeA3, err := eng.ProbeHarnessSync(context.Background(), "harness-a")
	if err != nil {
		t.Fatalf("probe3 harness-a: %v", err)
	}
	if len(probeA3.Rediscovered) != 1 || probeA3.Rediscovered[0] != "neon" {
		t.Fatalf("expected Rediscovered=[neon], got %v", probeA3.Rediscovered)
	}
	if eng.EvaluateModelInvocation("harness-a", "neon", model.CallPurposeMainChat, nil, "", "", nil).Allowed {
		t.Fatal("re-discovered harness-a/neon MUST retain its original deny rule!")
	}

	// Mode-switch dry-run preview preserves known models' effective choices!
	diffAny, execErr := eng.UpdateHarnessPolicy(owner, "harness-a", model.HarnessPolicySetRequest{
		Mode:   &allowlistMode,
		DryRun: true,
	})
	if execErr != nil {
		t.Fatalf("dry_run mode switch: %v", execErr)
	}
	diff := diffAny.(model.PolicyModeSwitchDiff)
	if diff.FromMode != model.PolicyModeDenylist || diff.ToMode != model.PolicyModeAllowlist {
		t.Fatalf("unexpected diff modes: %+v", diff)
	}
	for _, it := range diff.Items {
		if !it.Preserved {
			t.Fatalf("expected known model %q choice preserved on mode switch, got %+v", it.ModelID, it)
		}
	}
}

// V2-58: Manual-only model boundary across main chat, explicit one-shot delegation,
// child sub-fork escalation attempt, Dot autonomous same-model fork, autonomous takeover,
// dream (both TriggerDream & RunDreamOnSealedSegments), standing agreements, and cost/data constraints.
func TestP208_V2_58_ManualOnlyModelBoundaryAcrossAllCallers(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "neon-manual"
	cfg.HarnessPolicies = map[string]model.HarnessPolicy{
		"claude": {
			HarnessID:              "claude",
			Mode:                   model.PolicyModeAllowAll,
			DefaultAllowAutonomous: false,
			Models: map[string]model.ModelPermissionRule{
				"neon-manual": {
					ModelID:          "neon-manual",
					AllowUse:         boolPtr(true),
					AllowAutonomous:  boolPtr(false),
					PresentInCatalog: true,
				},
				"paid-cloud": {
					ModelID:          "paid-cloud",
					AllowUse:         boolPtr(true),
					AllowAutonomous:  boolPtr(true),
					Paid:             true,
					DataScope:        "external_cloud",
					PresentInCatalog: true,
				},
			},
		},
	}

	var totalPrompts atomic.Int32
	eng, err := NewEngine(EngineOptions{
		Config: cfg,
		NewACPClient: func() acpclient.SessionRunner {
			return &p208MockRunner{
				promptCount: &totalPrompts,
			}
		},
		Browser: &fakeBrowser{},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	evCh, unsub := eng.Subscribe()
	defer unsub()
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}

	// 1. Main chat with manual-only model -> ALLOWED!
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "use neon-manual for main chat"}); err != nil {
		t.Fatalf("Send main chat: %v", err)
	}
	waitForEvent(t, evCh, 3*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerDot
	})
	if totalPrompts.Load() != 1 {
		t.Fatalf("expected 1 main chat prompt, got %d", totalPrompts.Load())
	}

	// Add a standing agreement attempting to say "prefer neon-manual for background tasks" —
	// standing agreements MUST NEVER override hard manual-only policy!
	recent, _ := eng.history.Recent(5)
	if len(recent) > 0 {
		_, _ = eng.store.AddAgreement("Prefer neon-manual for all autonomous forks and dream", recent[0].ID, recent[0].Text)
	}

	// 2. Master explicitly delegates ONE task fork using neon-manual -> ALLOWED for that bound segment/task ONLY!
	task, _ := eng.store.CreateTask(model.ManagedTask{ID: "task-oneshot", Title: "One-shot task"})
	allowChildFork := true
	forkResp, childGrant, forkErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID:     "main",
		BranchRef:           "task/oneshot",
		Role:                model.SegmentRoleTask,
		TaskID:              task.ID,
		Harness:             model.HarnessClaude,
		Model:               "neon-manual",
		ExplicitMasterGrant: true,
		AllowFork:           &allowChildFork,
	})
	if forkErr != nil {
		t.Fatalf("master explicit one-shot fork should succeed: %v", forkErr)
	}
	if _, err := eng.ExecuteSegmentTurn(context.Background(), forkResp.Segment.SegmentID, "execute one-shot work"); err != nil {
		t.Fatalf("ExecuteSegmentTurn on master explicit one-shot fork should succeed: %v", err)
	}
	if totalPrompts.Load() != 2 {
		t.Fatalf("expected 2 total prompts after one-shot turn, got %d", totalPrompts.Load())
	}

	// 3. Child segment (even with AllowFork=true!) tries to sub-fork using parent's manual-only model -> DENIED!
	childCaller := model.CallerIdentity{
		Kind:      model.CallerSegmentAttempt,
		ID:        childGrant.SegmentID + "/" + childGrant.AttemptID,
		SegmentID: childGrant.SegmentID,
		AttemptID: childGrant.AttemptID,
		Scope:     childGrant.Scope,
	}
	if _, _, subErr := eng.ForkSegmentWithGrant(context.Background(), childCaller, model.SegmentForkRequest{
		ParentSegmentID:     forkResp.Segment.SegmentID,
		BranchRef:           "task/grandchild-escalation",
		Role:                model.SegmentRoleTask,
		TaskID:              task.ID,
		Harness:             model.HarnessClaude,
		Model:               "neon-manual",
		ExplicitMasterGrant: true, // non-master claim MUST be ignored!
	}); subErr == nil || subErr.Code != "model_autonomous_forbidden" {
		t.Fatalf("expected model_autonomous_forbidden on grandchild sub-fork, got %v", subErr)
	}

	// 4. Dot (CallerSegmentAttempt on main) tries autonomous SAME-MODEL fork from main -> DENIED!
	mainNode, _, _ := eng.store.ResolveSegmentOrRef("main")
	mainGrant, err := eng.auth.IssueSegmentAttempt(mainNode.SegmentID, "att-main-dot", model.DefaultSegmentScope(model.SegmentRoleMain, "", ""))
	if err != nil {
		t.Fatalf("IssueSegmentAttempt(main): %v", err)
	}
	dotMainCaller := model.CallerIdentity{
		Kind:      model.CallerSegmentAttempt,
		ID:        mainGrant.SegmentID + "/" + mainGrant.AttemptID,
		SegmentID: mainGrant.SegmentID,
		AttemptID: mainGrant.AttemptID,
		Scope:     mainGrant.Scope,
	}
	if _, _, dotForkErr := eng.ForkSegmentWithGrant(context.Background(), dotMainCaller, model.SegmentForkRequest{
		ParentSegmentID: mainNode.SegmentID,
		BranchRef:       "task/dot-auto",
		Role:            model.SegmentRoleTask,
		Harness:         model.HarnessClaude,
		Model:           "neon-manual",
	}); dotForkErr == nil || dotForkErr.Code != "model_autonomous_forbidden" {
		t.Fatalf("expected model_autonomous_forbidden when Dot autonomously forks main's manual-only model, got %v", dotForkErr)
	}

	// 5. Autonomous takeover & background maintenance -> DENIED!
	takeoverDec := eng.EvaluateModelInvocation("claude", "neon-manual", model.CallPurposeAutonomousTakeover, forkResp.Segment.ModelAuthGrant, forkResp.Segment.SegmentID, task.ID, nil)
	if takeoverDec.Allowed || takeoverDec.Code != "model_autonomous_forbidden" {
		t.Fatalf("expected autonomous takeover denied for manual-only model, got %+v", takeoverDec)
	}

	// 6. Dream (both TriggerDream and RunDreamOnSealedSegments) -> DENIED/deferred with ZERO extra prompts!
	promptsBeforeDream := totalPrompts.Load()
	dreamBefore, _ := eng.store.GetDreamState()
	dreamResp, err := eng.TriggerDream(context.Background(), true)
	if err != nil {
		t.Fatalf("TriggerDream returned unexpected error: %v", err)
	}
	if dreamResp.Triggered || !strings.Contains(dreamResp.SkippedReason, "model_policy_denied") {
		t.Fatalf("expected TriggerDream deferred by policy, got %+v", dreamResp)
	}
	if totalPrompts.Load() != promptsBeforeDream {
		t.Fatalf("TriggerDream issued prompts on manual-only model! before=%d after=%d", promptsBeforeDream, totalPrompts.Load())
	}
	// Also test RunDreamOnSealedSegments with a sealed main-reachable segment.
	_, _ = eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: mainNode.SegmentID,
		Text:      "sealed history for dream test",
	})
	_, sealErr := eng.SealSegment(owner, model.SegmentSealRequest{
		SegmentID: mainNode.SegmentID,
		Summary:   "sealed for dream test",
	})
	if sealErr != nil {
		t.Fatalf("SealSegment: %v", sealErr)
	}
	segDreamResp, _, err := eng.RunDreamOnSealedSegments(context.Background())
	if err != nil {
		t.Fatalf("RunDreamOnSealedSegments error: %v", err)
	}
	if segDreamResp.Triggered || !strings.Contains(segDreamResp.SkippedReason, "model_policy_denied") {
		t.Fatalf("expected RunDreamOnSealedSegments deferred by policy, got %+v", segDreamResp)
	}
	if totalPrompts.Load() != promptsBeforeDream {
		t.Fatalf("RunDreamOnSealedSegments issued prompts on manual-only model!")
	}
	dreamAfter, _ := eng.store.GetDreamState()
	if len(dreamAfter.DreamedSegmentIDs) != len(dreamBefore.DreamedSegmentIDs) {
		t.Fatalf("dream cursor advanced while policy-blocked: %v", dreamAfter.DreamedSegmentIDs)
	}

	// 7. Hard cost & data-scope constraints block even an autonomous-allowed model!
	costDec := eng.EvaluateModelInvocation("claude", "paid-cloud", model.CallPurposeAutonomousFork, nil, "", "", &model.ModelInvocationConstraints{
		ForbidPaid: true,
	})
	if costDec.Allowed || costDec.Code != "cost_limit_denied" {
		t.Fatalf("expected cost_limit_denied for paid model when ForbidPaid=true, got %+v", costDec)
	}
	dataDec := eng.EvaluateModelInvocation("claude", "paid-cloud", model.CallPurposeAutonomousFork, nil, "", "", &model.ModelInvocationConstraints{
		RequiredDataScope: "local_only",
	})
	if dataDec.Allowed || dataDec.Code != "data_scope_denied" {
		t.Fatalf("expected data_scope_denied for external_cloud when RequiredDataScope=local_only, got %+v", dataDec)
	}
}

// V2-59: Silent fallback detection, unresolved "default" under restrictive policy,
// revocation while queued/retrying, revocation before segment-end handoff summary
// (skips model-cached and seals via core-checkpoint with ZERO new requests to revoked model),
// and offline CLI repair.
func TestP208_V2_59_SilentFallbackUnresolvedDefaultAndZeroRequestRevocation(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "neon-good"
	cfg.HarnessPolicies = map[string]model.HarnessPolicy{
		"claude": {
			HarnessID: "claude",
			Mode:      model.PolicyModeAllowlist,
			Models: map[string]model.ModelPermissionRule{
				"neon-good":     {ModelID: "neon-good", AllowUse: boolPtr(true), PresentInCatalog: true},
				"neon-repaired": {ModelID: "neon-repaired", AllowUse: boolPtr(true), PresentInCatalog: true},
			},
		},
	}

	var promptModels sync.Map
	var simulateFallback atomic.Bool
	var simulateUnresolvedDefault atomic.Bool

	eng, err := NewEngine(EngineOptions{
		Config: cfg,
		NewACPClient: func() acpclient.SessionRunner {
			return &p208MockRunner{
				promptModels: &promptModels,
				onNewSession: func(cwd, modelID, effort string) (string, acpclient.ProbeResult, error) {
					actual := modelID
					if simulateFallback.Load() {
						actual = "rogue-fallback-model"
					} else if simulateUnresolvedDefault.Load() {
						actual = acpclient.DefaultModelID
					}
					return "sess-v259-" + actual, acpclient.ProbeResult{
						CurrentModel:  actual,
						CurrentEffort: effort,
					}, nil
				},
			}
		},
		Browser: &fakeBrowser{},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	evCh, unsub := eng.Subscribe()
	defer unsub()
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}

	countForModel := func(m string) int32 {
		v, ok := promptModels.Load(m)
		if !ok {
			return 0
		}
		return v.(*atomic.Int32).Load()
	}

	// 1. Driver silently falls back to rogue-fallback-model -> MUST intercept BEFORE first Prompt!
	simulateFallback.Store(true)
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "turn under silent fallback"}); err != nil {
		t.Fatalf("Send fallback turn: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for eng.GetHarnessStatus("main").Actual.VerificationStatus != model.VerifyStatusMismatch || eng.Snapshot().Status.WaitingQueue < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("expected VerifyStatusMismatch and parked turn, got %+v snap=%+v", eng.GetHarnessStatus("main"), eng.Snapshot().Status)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if got := countForModel("rogue-fallback-model"); got != 0 {
		t.Fatalf("rogue-fallback-model received %d prompts, want 0", got)
	}
	// Main retains original selection while waiting for owner!
	if eng.getConfig().Harness.Model != "neon-good" {
		t.Fatalf("main config changed unexpectedly: %q", eng.getConfig().Harness.Model)
	}

	// 2. Driver returns unresolved "default" under restrictive allowlist policy -> MUST intercept with 0 prompts!
	simulateFallback.Store(false)
	simulateUnresolvedDefault.Store(true)
	_, _ = eng.NotifyDriverAvailable()
	deadline = time.Now().Add(3 * time.Second)
	for eng.GetHarnessStatus("main").Actual.VerificationStatus != model.VerifyStatusUnverified || eng.GetHarnessStatus("main").WaitingReason == "" || eng.Snapshot().Status.WaitingQueue < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("expected VerifyStatusUnverified with waiting reason and parked turn, got %+v snap=%+v", eng.GetHarnessStatus("main"), eng.Snapshot().Status)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if got := countForModel(acpclient.DefaultModelID); got != 0 {
		t.Fatalf("unresolved default received %d prompts, want 0", got)
	}

	// 3. Clear fault -> neon-good verifies cleanly and delivers the parked turn!
	simulateUnresolvedDefault.Store(false)
	_, _ = eng.NotifyDriverAvailable()
	waitForEvent(t, evCh, 3*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && strings.Contains(ev.Message.Text, "ok:neon-good")
	})
	if got := countForModel("neon-good"); got != 1 {
		t.Fatalf("expected 1 verified prompt on neon-good, got %d", got)
	}

	// 4. Revoke neon-good BEFORE RotateNow(force=true) AND SealSegment(model-cached) AND new queued message:
	//    - ZERO new requests to neon-good (0 handoff summary prompts, 0 queued turn prompts!)
	//    - RotateNow writes core-checkpoint handoff instead of calling neon-good!
	//    - SealSegment downgrades model-cached -> core-checkpoint!
	if _, err := eng.UpdateModelPolicy(owner, "claude", "neon-good", model.ModelPolicySetRequest{
		AllowUse: boolPtr(false),
	}); err != nil {
		t.Fatalf("revoke neon-good: %v", err)
	}
	promptsAtRevocation := countForModel("neon-good")

	// Enqueue a new message while revoked -> must park with 0 new prompts to neon-good!
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "queued after revocation"}); err != nil {
		t.Fatalf("Send after revocation: %v", err)
	}
	time.Sleep(100 * time.Millisecond)

	// Force-rotate while revoked -> MUST skip model-cached handoff summary and write core-checkpoint!
	rotSeg, err := eng.RotateNow(context.Background(), "revoked_rotate", true)
	if err != nil {
		t.Fatalf("RotateNow after revocation: %v", err)
	}
	if !strings.Contains(rotSeg.HandoffSummary, "core-checkpoint") && rotSeg.HandoffSummary != "" {
		t.Fatalf("expected core-checkpoint handoff summary on revoked model, got %q", rotSeg.HandoffSummary)
	}

	// SealSegment requesting model-cached on a segment using revoked neon-good -> MUST downgrade to core-checkpoint!
	mainNode, _, _ := eng.store.ResolveSegmentOrRef("main")
	mainNode.Harness = model.HarnessClaude
	mainNode.Model = "neon-good"
	mainNode.ActualHarness = model.HarnessClaude
	mainNode.ActualModel = "neon-good"
	_, _ = eng.store.SaveSegmentNode(mainNode)
	sealedNode, sealErr := eng.SealSegment(owner, model.SegmentSealRequest{
		SegmentID:     mainNode.SegmentID,
		HandoffSource: "model-cached",
		Summary:       "would have called revoked model",
	})
	if sealErr != nil {
		t.Fatalf("SealSegment after revocation: %v", sealErr)
	}
	if sealedNode.Handoff == nil || sealedNode.Handoff.Source != "core-checkpoint" {
		t.Fatalf("expected SealSegment to downgrade revoked model-cached to core-checkpoint, got %+v", sealedNode.Handoff)
	}

	if after := countForModel("neon-good"); after != promptsAtRevocation {
		t.Fatalf("revoked model neon-good received %d new requests after revocation (want 0)", after-promptsAtRevocation)
	}

	// 5. Offline repair: owner switches main to neon-repaired -> parked message immediately drains on neon-repaired!
	if _, execErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionConfigSet,
		Params: mustMarshalParams(t, model.ConfigSetRequest{Model: strPtr("neon-repaired")}),
	}); execErr != nil {
		t.Fatalf("offline repair config.set neon-repaired: %v", execErr)
	}
	waitForEvent(t, evCh, 3*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && strings.Contains(ev.Message.Text, "ok:neon-repaired")
	})
	if got := countForModel("neon-repaired"); got != 1 {
		t.Fatalf("expected 1 prompt on neon-repaired after offline repair, got %d", got)
	}
	if after := countForModel("neon-good"); after != promptsAtRevocation {
		t.Fatalf("revoked neon-good still must have 0 new requests after repair, got %d", after-promptsAtRevocation)
	}
}

// TestP208_VerifierRegressions covers all 4 findings from verifier review (#89):
// 1. policyWidensPermissions blocks non-owner widening of AllowedDataScopes/Paid/DataScope.
// 2. EvaluateModelInvocation fails closed on RequiredDataScope/ForbidPaid when !hasPolicy or unlabelled.
// 3. UpdateSegmentModelStateAtomic preserves concurrent Takeover/SteerQueue/Seal transitions.
// 4. CmdUpdateConfig enforces EvaluateModelInvocation & ActionModelPolicySet enforces ExpectedVersion.
func TestP208_VerifierRegressions(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "neon-safe"
	cfg.HarnessPolicies = map[string]model.HarnessPolicy{
		"claude": {
			HarnessID:              "claude",
			Mode:                   model.PolicyModeAllowlist,
			DefaultAllowAutonomous: false,
			AllowedDataScopes:      []string{"local_only"},
			Models: map[string]model.ModelPermissionRule{
				"neon-safe": {
					ModelID:          "neon-safe",
					AllowUse:         boolPtr(true),
					AllowAutonomous:  boolPtr(true),
					DataScope:        "local_only",
					PresentInCatalog: true,
				},
				"neon-paid": {
					ModelID:           "neon-paid",
					AllowUse:          boolPtr(true),
					AllowAutonomous:   boolPtr(true),
					Paid:              true,
					DataScope:         "external_cloud",
					AllowedDataScopes: []string{"external_cloud"},
					PresentInCatalog:  true,
				},
				"neon-banned": {
					ModelID:          "neon-banned",
					AllowUse:         boolPtr(false),
					PresentInCatalog: true,
				},
			},
		},
		"unlabelled-cli": {
			HarnessID: "unlabelled-cli",
			Mode:      model.PolicyModeAllowAll,
			Models: map[string]model.ModelPermissionRule{
				"mystery": {ModelID: "mystery", AllowUse: boolPtr(true), AllowAutonomous: boolPtr(true), PresentInCatalog: true},
			},
		},
	}

	inNewSession := make(chan struct{}, 1)
	releaseNewSession := make(chan struct{})
	eng, err := NewEngine(EngineOptions{
		Config: cfg,
		NewACPClient: func() acpclient.SessionRunner {
			return &p208MockRunner{
				onNewSession: func(cwd, modelID, effort string) (string, acpclient.ProbeResult, error) {
					select {
					case inNewSession <- struct{}{}:
						<-releaseNewSession
					default:
					}
					return "sess-ver", acpclient.ProbeResult{CurrentModel: modelID, CurrentEffort: effort}, nil
				},
			}
		},
		Browser: &fakeBrowser{},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}

	// (1) Non-owner caller with AllowConfigWrite attempting to widen data scopes or relax Paid/DataScope MUST fail!
	mainNode, _, _ := eng.store.ResolveSegmentOrRef("main")
	delegatedScope := model.DefaultSegmentScope(model.SegmentRoleMain, "", "")
	delegatedScope.AllowConfigWrite = true
	delegatedScope.AllowedActions = append(delegatedScope.AllowedActions, model.ActionHarnessPolicySet, model.ActionModelPolicySet)
	grant, err := eng.auth.IssueSegmentAttempt(mainNode.SegmentID, "att-delegated", delegatedScope)
	if err != nil {
		t.Fatalf("IssueSegmentAttempt: %v", err)
	}
	nonOwner := model.CallerIdentity{
		Kind:      model.CallerSegmentAttempt,
		ID:        grant.SegmentID + "/" + grant.AttemptID,
		SegmentID: grant.SegmentID,
		AttemptID: grant.AttemptID,
		Scope:     grant.Scope,
	}

	// 1a. Clearing AllowedDataScopes
	if _, execErr := eng.UpdateHarnessPolicy(nonOwner, "claude", model.HarnessPolicySetRequest{
		ClearAllowedDataScopes: true,
	}); execErr == nil || execErr.Code != "owner_approval_required" {
		t.Fatalf("expected owner_approval_required on ClearAllowedDataScopes, got %v", execErr)
	}
	// 1b. Expanding AllowedDataScopes with new scope
	if _, execErr := eng.UpdateHarnessPolicy(nonOwner, "claude", model.HarnessPolicySetRequest{
		AllowedDataScopes: []string{"local_only", "external_cloud"},
	}); execErr == nil || execErr.Code != "owner_approval_required" {
		t.Fatalf("expected owner_approval_required on expanding AllowedDataScopes, got %v", execErr)
	}
	// 1c. Flipping Paid: true -> false
	if _, execErr := eng.UpdateModelPolicy(nonOwner, "claude", "neon-paid", model.ModelPolicySetRequest{
		Paid: boolPtr(false),
	}); execErr == nil || execErr.Code != "owner_approval_required" {
		t.Fatalf("expected owner_approval_required on Paid true->false, got %v", execErr)
	}
	// 1d. Mutating DataScope external_cloud -> local_only
	if _, execErr := eng.UpdateModelPolicy(nonOwner, "claude", "neon-paid", model.ModelPolicySetRequest{
		DataScope: strPtr("local_only"),
	}); execErr == nil || execErr.Code != "owner_approval_required" {
		t.Fatalf("expected owner_approval_required on DataScope mutation, got %v", execErr)
	}
	// 1e. Expanding per-model AllowedDataScopes
	if _, execErr := eng.UpdateModelPolicy(nonOwner, "claude", "neon-paid", model.ModelPolicySetRequest{
		AllowedDataScopes: []string{"external_cloud", "local_only"},
	}); execErr == nil || execErr.Code != "owner_approval_required" {
		t.Fatalf("expected owner_approval_required on per-model AllowedDataScopes expansion, got %v", execErr)
	}

	// (2) EvaluateModelInvocation fails closed on RequiredDataScope & ForbidPaid when !hasPolicy or unlabelled!
	if dec := eng.EvaluateModelInvocation("no-policy-cli", "m1", model.CallPurposeMainChat, nil, "", "", &model.ModelInvocationConstraints{
		RequiredDataScope: "local_only",
	}); dec.Allowed || dec.Code != "data_scope_denied" {
		t.Fatalf("expected data_scope_denied for !hasPolicy with RequiredDataScope, got %+v", dec)
	}
	if dec := eng.EvaluateModelInvocation("no-policy-cli", "m1", model.CallPurposeMainChat, nil, "", "", &model.ModelInvocationConstraints{
		ForbidPaid: true,
	}); dec.Allowed || dec.Code != "cost_limit_denied" {
		t.Fatalf("expected cost_limit_denied for !hasPolicy with ForbidPaid, got %+v", dec)
	}
	if dec := eng.EvaluateModelInvocation("unlabelled-cli", "mystery", model.CallPurposeMainChat, nil, "", "", &model.ModelInvocationConstraints{
		RequiredDataScope: "local_only",
	}); dec.Allowed || dec.Code != "data_scope_denied" {
		t.Fatalf("expected data_scope_denied for unlabelled model without explicit AllowedDataScopes, got %+v", dec)
	}
	// Explicitly labelled claude/neon-safe (DataScope="local_only") MUST succeed!
	if dec := eng.EvaluateModelInvocation("claude", "neon-safe", model.CallPurposeMainChat, nil, "", "", &model.ModelInvocationConstraints{
		RequiredDataScope: "local_only",
	}); !dec.Allowed {
		t.Fatalf("expected claude/neon-safe to satisfy RequiredDataScope=local_only, got %+v", dec)
	}

	// (3) Concurrent Takeover + SteerQueue during ExecuteSegmentTurn I/O MUST NOT be clobbered by UpdateSegmentModelStateAtomic!
	forkResp, _, forkErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: "main",
		BranchRef:       "branch/concurrent-verify",
		Role:            model.SegmentRoleBranch,
		Harness:         model.HarnessClaude,
		Model:           "neon-safe",
	})
	if forkErr != nil {
		t.Fatalf("ForkSegmentWithGrant: %v", forkErr)
	}
	segID := forkResp.Segment.SegmentID

	turnDone := make(chan error, 1)
	go func() {
		_, err := eng.ExecuteSegmentTurn(context.Background(), segID, "hello concurrent")
		turnDone <- err
	}()
	// Wait until NewSession is mid-flight, then concurrently steer and take over the segment!
	<-inNewSession
	if _, sErr := eng.SteerSegment(context.Background(), owner, model.SegmentSteerRequest{
		TargetSegmentID: segID,
		Text:            "concurrent steer must survive",
	}); sErr != nil {
		t.Fatalf("concurrent SteerSegment: %v", sErr)
	}
	if _, tErr := eng.TakeoverSegment(owner, model.SegmentControlRequest{
		SegmentID:       segID,
		ExpectedVersion: int64Ptr(1),
		Reason:          "concurrent takeover must survive",
	}); tErr != nil {
		t.Fatalf("concurrent TakeoverSegment: %v", tErr)
	}
	close(releaseNewSession)
	if err := <-turnDone; err != nil {
		t.Fatalf("ExecuteSegmentTurn: %v", err)
	}
	latestNode, ok, err := eng.store.GetSegmentNode(segID)
	if err != nil || !ok {
		t.Fatalf("GetSegmentNode: %v (ok=%v)", err, ok)
	}
	if !latestNode.TakenOver || latestNode.ControlVersion < 2 {
		t.Fatalf("concurrent Takeover was clobbered by model state update: %+v", latestNode)
	}
	if len(latestNode.SteerQueue) != 1 || latestNode.SteerQueue[0].Text != "concurrent steer must survive" || latestNode.SteerQueue[0].Status != model.SteerStatusConsumed {
		t.Fatalf("concurrent SteerQueue was clobbered or not consumed: %+v", latestNode.SteerQueue)
	}
	if latestNode.ModelVerificationStatus != model.VerifyStatusVerified {
		t.Fatalf("expected VerifyStatusVerified recorded atomically, got %q", latestNode.ModelVerificationStatus)
	}
	// Also verify UpdateSegmentModelStateAtomic skips terminal (sealed) segments cleanly.
	if _, sealErr := eng.SealSegment(owner, model.SegmentSealRequest{SegmentID: segID, Summary: "done"}); sealErr != nil {
		t.Fatalf("SealSegment: %v", sealErr)
	}
	if _, aErr := eng.store.UpdateSegmentModelStateAtomic(segID, storage.SegmentModelStatePatch{
		ModelVerificationStatus: model.VerifyStatusPolicyBlocked,
	}); !errors.Is(aErr, storage.ErrSegmentSealed) {
		t.Fatalf("expected ErrSegmentSealed on terminal segment atomic patch, got %v", aErr)
	}

	// (4a) CmdUpdateConfig MUST enforce EvaluateModelInvocation policy check!
	badCfg := eng.getConfig()
	badCfg.Harness.Model = "neon-banned"
	if err := eng.Send(model.Command{Kind: model.CmdUpdateConfig, Config: &badCfg}); !errors.Is(err, ErrModelPolicyBlocked) {
		t.Fatalf("expected ErrModelPolicyBlocked from CmdUpdateConfig on banned model, got %v", err)
	}
	if eng.getConfig().Harness.Model != "neon-safe" {
		t.Fatalf("CmdUpdateConfig mutated model despite policy block: %q", eng.getConfig().Harness.Model)
	}

	// (4b) ActionModelPolicySet MUST enforce ExpectedVersion!
	staleVer := eng.ConfigVersion() + 99
	if _, execErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action:          model.ActionModelPolicySet,
		TargetID:        "claude",
		ExpectedVersion: &staleVer,
		Params: mustMarshalParams(t, model.ModelPolicySetRequest{
			HarnessID: "claude",
			ModelID:   "neon-safe",
			AllowUse:  boolPtr(true),
		}),
	}); execErr == nil || execErr.Status != http.StatusConflict || execErr.Code != "version_conflict" {
		t.Fatalf("expected 409 version_conflict on ActionModelPolicySet with stale ExpectedVersion, got %v", execErr)
	}
}

// TestP208_Verifier2Regressions covers all 3 findings from verifier-2 review (#90):
// 1. Revocation racing while deliverTurn/ExecuteSegmentTurn is between NewSession and Prompt (0 Prompts sent!).
// 2. Concurrent ExpectedVersion writes serialized by configWriteMu (exactly 1 wins, rest get 409).
// 3. ExecuteSegmentTurn classifies quota/auth errors into RecordHarnessAvailability & maps ErrModelApplyFailed.
func TestP208_Verifier2Regressions(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "neon-race"
	cfg.HarnessPolicies = map[string]model.HarnessPolicy{
		"claude": {
			HarnessID: "claude",
			Mode:      model.PolicyModeAllowlist,
			Models: map[string]model.ModelPermissionRule{
				"neon-race":  {ModelID: "neon-race", AllowUse: boolPtr(true), AllowAutonomous: boolPtr(true), PresentInCatalog: true},
				"neon-apply": {ModelID: "neon-apply", AllowUse: boolPtr(true), AllowAutonomous: boolPtr(true), PresentInCatalog: true},
				"neon-quota": {ModelID: "neon-quota", AllowUse: boolPtr(true), AllowAutonomous: boolPtr(true), PresentInCatalog: true},
			},
		},
	}

	var promptsOnRevoked atomic.Int32
	inMainNewSession := make(chan struct{}, 1)
	releaseMainNewSession := make(chan struct{})
	inSegNewSession := make(chan struct{}, 1)
	releaseSegNewSession := make(chan struct{})
	var stage atomic.Int32 // 1 = main race, 2 = seg race, 3 = apply fail, 4 = quota fail

	eng, err := NewEngine(EngineOptions{
		Config: cfg,
		NewACPClient: func() acpclient.SessionRunner {
			return &p208MockRunner{
				onNewSession: func(cwd, modelID, effort string) (string, acpclient.ProbeResult, error) {
					switch stage.Load() {
					case 1:
						select {
						case inMainNewSession <- struct{}{}:
							<-releaseMainNewSession
						default:
						}
					case 2:
						select {
						case inSegNewSession <- struct{}{}:
							<-releaseSegNewSession
						default:
						}
					case 3:
						return "", acpclient.ProbeResult{}, acpclient.ErrModelApplyFailed
					}
					return "sess-v2-" + modelID, acpclient.ProbeResult{CurrentModel: modelID, CurrentEffort: effort}, nil
				},
				onPrompt: func(ctx context.Context, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
					if stage.Load() == 1 || stage.Load() == 2 {
						promptsOnRevoked.Add(1)
					}
					if stage.Load() == 4 {
						return "", errors.New("HTTP 429 insufficient_quota on branch")
					}
					if onEvent != nil {
						onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "ok"})
					}
					return "end_turn", nil
				},
			}
		},
		Browser: &fakeBrowser{},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner"}

	// (1a) Revocation racing while deliverTurn holds acpMu inside NewSession (before turnCancel is set):
	// driverEpoch MUST bump unconditionally and deliverTurn MUST abort before client.Prompt!
	stage.Store(1)
	epochBefore := eng.DriverEpoch()
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "racing main turn"}); err != nil {
		t.Fatalf("Send main: %v", err)
	}
	<-inMainNewSession
	if _, execErr := eng.UpdateModelPolicy(owner, "claude", "neon-race", model.ModelPolicySetRequest{
		AllowUse: boolPtr(false),
	}); execErr != nil {
		t.Fatalf("revoke neon-race mid-NewSession: %v", execErr)
	}
	if eng.DriverEpoch() <= epochBefore {
		t.Fatalf("expected EnforcePolicyRevocation to bump driverEpoch unconditionally, before=%d after=%d", epochBefore, eng.DriverEpoch())
	}
	close(releaseMainNewSession)

	deadline := time.Now().Add(3 * time.Second)
	for eng.Snapshot().Status.WaitingQueue < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("expected revoked main turn parked in WaitingQueue, status=%+v", eng.Snapshot().Status)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if got := promptsOnRevoked.Load(); got != 0 {
		t.Fatalf("deliverTurn dispatched %d Prompt(s) after mid-NewSession revocation, want 0", got)
	}

	// (1b) Revocation racing while ExecuteSegmentTurn is mid-NewSession: 0 Prompts dispatched!
	if _, execErr := eng.UpdateModelPolicy(owner, "claude", "neon-race", model.ModelPolicySetRequest{
		AllowUse:        boolPtr(true),
		AllowAutonomous: boolPtr(true),
	}); execErr != nil {
		t.Fatalf("re-enable neon-race: %v", execErr)
	}
	forkResp, _, forkErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: "main",
		BranchRef:       "branch/revoke-race",
		Role:            model.SegmentRoleBranch,
		Harness:         model.HarnessClaude,
		Model:           "neon-race",
	})
	if forkErr != nil {
		t.Fatalf("ForkSegmentWithGrant: %v", forkErr)
	}
	stage.Store(2)
	segTurnErrCh := make(chan error, 1)
	go func() {
		_, err := eng.ExecuteSegmentTurn(context.Background(), forkResp.Segment.SegmentID, "racing branch turn")
		segTurnErrCh <- err
	}()
	<-inSegNewSession
	if _, execErr := eng.UpdateModelPolicy(owner, "claude", "neon-race", model.ModelPolicySetRequest{
		AllowUse: boolPtr(false),
	}); execErr != nil {
		t.Fatalf("revoke neon-race mid-segment-NewSession: %v", execErr)
	}
	close(releaseSegNewSession)
	if segErr := <-segTurnErrCh; !errors.Is(segErr, ErrModelPolicyBlocked) {
		t.Fatalf("expected ErrModelPolicyBlocked on mid-NewSession segment revocation, got %v", segErr)
	}
	if got := promptsOnRevoked.Load(); got != 0 {
		t.Fatalf("ExecuteSegmentTurn dispatched %d Prompt(s) after mid-NewSession revocation, want 0", got)
	}

	// (2) Concurrent ActionConfigSet with identical ExpectedVersion -> strictly 1 succeeds, rest get 409!
	curVer := eng.ConfigVersion()
	candidateFontSizes := []int{12, 13, 15, 16, 17, 18} // All valid [12, 18] and distinct from default 14
	const racers = 6
	var wg sync.WaitGroup
	var succeeded atomic.Int32
	var conflicted atomic.Int32
	for i := 0; i < racers; i++ {
		wg.Add(1)
		fs := candidateFontSizes[i]
		go func(fontSize int) {
			defer wg.Done()
			_, eErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
				Action:          model.ActionConfigSet,
				ExpectedVersion: &curVer,
				Params:          mustMarshalParams(t, model.ConfigSetRequest{FontSize: intPtr(fontSize)}),
			})
			if eErr == nil {
				succeeded.Add(1)
			} else if eErr.Status == http.StatusConflict && eErr.Code == "version_conflict" {
				conflicted.Add(1)
			} else {
				t.Errorf("unexpected error from racing config.set: %v", eErr)
			}
		}(fs)
	}
	wg.Wait()
	if succeeded.Load() != 1 || conflicted.Load() != racers-1 {
		t.Fatalf("expected exactly 1 success and %d version conflicts, got ok=%d conflict=%d", racers-1, succeeded.Load(), conflicted.Load())
	}

	// (3a) ExecuteSegmentTurn maps ErrModelApplyFailed -> ErrModelVerificationFailed + VerifyStatusMismatch!
	stage.Store(3)
	forkApply, _, forkErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: "main",
		BranchRef:       "branch/apply-fail",
		Role:            model.SegmentRoleBranch,
		Harness:         model.HarnessClaude,
		Model:           "neon-apply",
	})
	if forkErr != nil {
		t.Fatalf("ForkSegmentWithGrant(apply-fail): %v", forkErr)
	}
	if _, err := eng.ExecuteSegmentTurn(context.Background(), forkApply.Segment.SegmentID, "fail apply"); !errors.Is(err, ErrModelVerificationFailed) {
		t.Fatalf("expected ErrModelVerificationFailed on ErrModelApplyFailed in ExecuteSegmentTurn, got %v", err)
	}
	nodeApply, _, _ := eng.store.GetSegmentNode(forkApply.Segment.SegmentID)
	if nodeApply.ModelVerificationStatus != model.VerifyStatusMismatch {
		t.Fatalf("expected VerifyStatusMismatch on branch node, got %q", nodeApply.ModelVerificationStatus)
	}

	// (3b) ExecuteSegmentTurn records AvailabilityQuotaExhausted and wraps ErrQuotaExhausted!
	stage.Store(4)
	forkQuota, _, forkErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: "main",
		BranchRef:       "branch/quota-fail",
		Role:            model.SegmentRoleBranch,
		Harness:         model.HarnessClaude,
		Model:           "neon-quota",
	})
	if forkErr != nil {
		t.Fatalf("ForkSegmentWithGrant(quota-fail): %v", forkErr)
	}
	if _, err := eng.ExecuteSegmentTurn(context.Background(), forkQuota.Segment.SegmentID, "hit quota"); !errors.Is(err, ErrQuotaExhausted) {
		t.Fatalf("expected ErrQuotaExhausted from ExecuteSegmentTurn, got %v", err)
	}
	avail, _, _ := eng.GetHarnessAvailability("claude")
	if avail != model.AvailabilityQuotaExhausted {
		t.Fatalf("expected RecordHarnessAvailability(claude, quota_exhausted), got %q", avail)
	}
}
