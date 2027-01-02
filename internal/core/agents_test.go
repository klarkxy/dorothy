package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
)

func TestEngineAgentsDiscoveryCustomCRUDProbeAndIPC(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false

	factory := newFakeACPFactory()

	var probeCalls atomic.Int32
	probeGate := make(chan struct{})
	probeStarted := make(chan string, 4)

	discoverFn := func(custom []model.CustomAgentConfig) []model.DiscoveredAgent {
		out := []model.DiscoveredAgent{
			{
				ID:         "claude",
				Name:       "Claude Code",
				Command:    "claude-agent-acp",
				Installed:  true,
				BinaryPath: "/usr/local/bin/claude-agent-acp",
				Models:     []model.ModelOption{acpclient.DefaultModelOption()},
			},
			{
				ID:         "opencode",
				Name:       "OpenCode",
				Command:    "opencode",
				Args:       []string{"acp"},
				Installed:  true,
				BinaryPath: "/usr/local/bin/opencode",
				Models:     []model.ModelOption{acpclient.DefaultModelOption()},
			},
		}
		for _, ca := range custom {
			out = append(out, model.DiscoveredAgent{
				ID:         ca.ID,
				Name:       ca.Name,
				Command:    ca.Command,
				Args:       append([]string(nil), ca.Args...),
				Installed:  true,
				BinaryPath: ca.Command,
				Custom:     true,
				Models:     []model.ModelOption{acpclient.DefaultModelOption()},
			})
		}
		return out
	}

	probeFn := func(ctx context.Context, opts acpclient.StartOptions) (acpclient.ProbeResult, error) {
		probeCalls.Add(1)
		probeStarted <- string(opts.Config.Kind)
		if opts.Config.Kind == "opencode" {
			select {
			case <-probeGate:
			case <-ctx.Done():
				return acpclient.ProbeResult{}, ctx.Err()
			}
			return acpclient.ProbeResult{
				Models: []model.ModelOption{
					acpclient.DefaultModelOption(),
					{ID: "gpt-5", Name: "GPT-5", Efforts: []string{"low", "high"}},
				},
				Efforts:       []string{"low", "medium", "high"},
				Modes:         []string{"default", "auto"},
				CurrentModel:  "gpt-5",
				CurrentEffort: "medium",
			}, nil
		}
		return acpclient.ProbeResult{}, errors.New("probe failed for " + string(opts.Config.Kind))
	}

	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: 50 * time.Millisecond,
		DiscoverAgents:    discoverFn,
		ProbeAgent:        probeFn,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// 1. Snapshot and GET /v1/agents expose discovered catalog immediately.
	snap := eng.Snapshot()
	if len(snap.Agents) != 2 {
		t.Fatalf("Snapshot().Agents len = %d, want 2", len(snap.Agents))
	}

	info := eng.IPCInfo()
	unauthResp, _ := ipcDo(t, info, http.MethodGet, "/v1/agents", nil, false)
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /v1/agents without auth status = %d, want 401", unauthResp.StatusCode)
	}
	resp, raw := ipcDo(t, info, http.MethodGet, "/v1/agents", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/agents status = %d body=%s", resp.StatusCode, string(raw))
	}
	var ipcAgents []model.DiscoveredAgent
	if err := json.Unmarshal(raw, &ipcAgents); err != nil {
		t.Fatalf("unmarshal /v1/agents: %v", err)
	}
	if len(ipcAgents) != 2 || ipcAgents[0].ID != "claude" || ipcAgents[1].ID != "opencode" {
		t.Fatalf("unexpected /v1/agents: %+v", ipcAgents)
	}

	evCh, unsub := eng.Subscribe()
	defer unsub()

	// 2. CmdProbeAgent sets Probing=true, deduplicates concurrent calls, caches result, and emits EventAgentsUpdated.
	if err := eng.Send(model.Command{Kind: model.CmdProbeAgent, TargetID: "opencode"}); err != nil {
		t.Fatalf("CmdProbeAgent(opencode): %v", err)
	}
	waitForEvent(t, evCh, 2*time.Second, func(ev model.Event) bool {
		if ev.Kind != model.EventAgentsUpdated {
			return false
		}
		for _, a := range ev.Agents {
			if a.ID == "opencode" && a.Probing {
				return true
			}
		}
		return false
	})
	<-probeStarted

	// Duplicate probe while in-flight is a no-op.
	if err := eng.Send(model.Command{Kind: model.CmdProbeAgent, TargetID: "opencode"}); err != nil {
		t.Fatalf("duplicate CmdProbeAgent: %v", err)
	}
	close(probeGate)

	probedEv := waitForEvent(t, evCh, 3*time.Second, func(ev model.Event) bool {
		if ev.Kind != model.EventAgentsUpdated {
			return false
		}
		for _, a := range ev.Agents {
			if a.ID == "opencode" && !a.Probing && a.Probed {
				return true
			}
		}
		return false
	})
	if probeCalls.Load() != 1 {
		t.Fatalf("expected 1 probe call (deduplicated), got %d", probeCalls.Load())
	}
	var opencodeAgent model.DiscoveredAgent
	for _, a := range probedEv.Agents {
		if a.ID == "opencode" {
			opencodeAgent = a
		}
	}
	if opencodeAgent.CurrentModel != "gpt-5" || opencodeAgent.CurrentEffort != "medium" || !reflect.DeepEqual(opencodeAgent.Efforts, []string{"low", "medium", "high"}) {
		t.Fatalf("unexpected probed opencode state: %+v", opencodeAgent)
	}

	// Probe failure records ProbeError cleanly.
	if err := eng.Send(model.Command{Kind: model.CmdProbeAgent, TargetID: "claude"}); err != nil {
		t.Fatalf("CmdProbeAgent(claude): %v", err)
	}
	<-probeStarted
	errEv := waitForEvent(t, evCh, 3*time.Second, func(ev model.Event) bool {
		if ev.Kind != model.EventAgentsUpdated {
			return false
		}
		for _, a := range ev.Agents {
			if a.ID == "claude" && !a.Probing && a.ProbeError != "" {
				return true
			}
		}
		return false
	})
	var claudeAgent model.DiscoveredAgent
	for _, a := range errEv.Agents {
		if a.ID == "claude" {
			claudeAgent = a
		}
	}
	if claudeAgent.Probed || claudeAgent.ProbeError != "probe failed for claude" {
		t.Fatalf("unexpected failed probe state: %+v", claudeAgent)
	}

	// 3. CmdAddCustomAgent rejects built-in ID collision.
	if err := eng.Send(model.Command{
		Kind: model.CmdAddCustomAgent,
		CustomAgent: &model.CustomAgentConfig{
			ID:      "claude",
			Name:    "Fake Claude",
			Command: "/opt/fake",
		},
	}); err == nil {
		t.Fatalf("expected error on built-in ID collision")
	}

	// Add valid custom agent -> persisted, appears in Snapshot & /v1/agents, preserves cached opencode probe.
	if err := eng.Send(model.Command{
		Kind: model.CmdAddCustomAgent,
		CustomAgent: &model.CustomAgentConfig{
			ID:      "my-acp",
			Name:    "My ACP",
			Command: "/opt/my-acp",
			Args:    []string{"--acp"},
			Env:     map[string]string{"MY_ENV": "1"},
		},
	}); err != nil {
		t.Fatalf("CmdAddCustomAgent: %v", err)
	}
	addedEv := waitForEvent(t, evCh, 2*time.Second, func(ev model.Event) bool {
		if ev.Kind != model.EventAgentsUpdated {
			return false
		}
		for _, a := range ev.Agents {
			if a.ID == "my-acp" && a.Custom {
				return true
			}
		}
		return false
	})
	// Verify opencode's cached probe survived the catalog refresh!
	foundCachedOpenCode := false
	for _, a := range addedEv.Agents {
		if a.ID == "opencode" && a.Probed && a.CurrentModel == "gpt-5" {
			foundCachedOpenCode = true
		}
	}
	if !foundCachedOpenCode {
		t.Fatalf("expected cached opencode probe to survive refresh: %+v", addedEv.Agents)
	}

	loadedCfg, err := model.LoadConfig(filepath.Join(dataDir, "config.json"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(loadedCfg.CustomAgents) != 1 || loadedCfg.CustomAgents[0].ID != "my-acp" {
		t.Fatalf("custom agent not persisted: %+v", loadedCfg.CustomAgents)
	}

	// 4. Switch active harness to custom agent and deliver a turn -> passes CustomAgents to StartOptions.
	if err := eng.Send(model.Command{
		Kind:    model.CmdSwitchHarness,
		Harness: &model.HarnessConfig{Kind: "my-acp", Model: "default"},
	}); err != nil {
		t.Fatalf("CmdSwitchHarness(my-acp): %v", err)
	}
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "hello custom agent"}); err != nil {
		t.Fatalf("CmdSendMessage: %v", err)
	}
	waitForEvent(t, evCh, 5*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerDot
	})

	clients := factory.allClients()
	if len(clients) == 0 {
		t.Fatalf("expected ACP client to start for custom agent")
	}
	lastClient := clients[len(clients)-1]
	lastClient.mu.Lock()
	gotOpts := lastClient.startOpts
	lastClient.mu.Unlock()
	if gotOpts.Config.Kind != "my-acp" || len(gotOpts.CustomAgents) != 1 || gotOpts.CustomAgents[0].ID != "my-acp" {
		t.Fatalf("StartOptions missing custom agent config: %+v", gotOpts)
	}

	// 5. CmdRemoveCustomAgent removes custom agent and falls back active harness from my-acp to claude.
	if err := eng.Send(model.Command{Kind: model.CmdRemoveCustomAgent, TargetID: "my-acp"}); err != nil {
		t.Fatalf("CmdRemoveCustomAgent: %v", err)
	}
	waitForEvent(t, evCh, 2*time.Second, func(ev model.Event) bool {
		if ev.Kind != model.EventAgentsUpdated {
			return false
		}
		for _, a := range ev.Agents {
			if a.ID == "my-acp" {
				return false
			}
		}
		return true
	})

	afterRemoveCfg := eng.Snapshot().Config
	if len(afterRemoveCfg.CustomAgents) != 0 {
		t.Fatalf("expected CustomAgents empty after remove, got %+v", afterRemoveCfg.CustomAgents)
	}
	if afterRemoveCfg.Harness.Kind != model.HarnessClaude {
		t.Fatalf("expected active harness reset to claude after removing active custom agent, got %q", afterRemoveCfg.Harness.Kind)
	}
}

func TestEngineProbeAgentAsyncCloseRace(t *testing.T) {
	const (
		iterations = 32
		workers    = 8
	)

	discovered := make([]model.DiscoveredAgent, workers)
	for i := range workers {
		id := fmt.Sprintf("agent-%d", i)
		discovered[i] = model.DiscoveredAgent{
			ID:         id,
			Name:       id,
			Command:    id,
			Installed:  true,
			BinaryPath: "/usr/local/bin/" + id,
			Models:     []model.ModelOption{acpclient.DefaultModelOption()},
		}
	}
	discoverFn := func([]model.CustomAgentConfig) []model.DiscoveredAgent {
		out := make([]model.DiscoveredAgent, len(discovered))
		copy(out, discovered)
		return out
	}

	newUnstartedEngine := func(t *testing.T) *Engine {
		t.Helper()
		cfg := model.DefaultConfig(t.TempDir())
		cfg.Dream.Enabled = false
		eng, err := NewEngine(EngineOptions{
			Config:         cfg,
			NewACPClient:   newFakeACPFactory().New,
			Browser:        &fakeBrowser{},
			DiscoverAgents: discoverFn,
			ProbeAgent: func(context.Context, acpclient.StartOptions) (acpclient.ProbeResult, error) {
				return acpclient.ProbeResult{}, errors.New("unexpected probe invocation on unstarted engine")
			},
		})
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		return eng
	}

	// Verify deterministic errors before Start and after Close.
	edgeEng := newUnstartedEngine(t)
	if err := edgeEng.probeAgentAsync(discovered[0].ID); !errors.Is(err, ErrEngineNotStarted) {
		t.Fatalf("probeAgentAsync before Start = %v, want %v", err, ErrEngineNotStarted)
	}
	if err := edgeEng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := edgeEng.probeAgentAsync(discovered[0].ID); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("probeAgentAsync after Close = %v, want %v", err, ErrEngineClosed)
	}

	// Exercise concurrent probeAgentAsync and Close on unstarted engines under -race.
	for iter := range iterations {
		ready := make(chan struct{})
		var readyOnce sync.Once
		cfg := model.DefaultConfig(t.TempDir())
		cfg.Dream.Enabled = false
		eng, err := NewEngine(EngineOptions{
			Config:       cfg,
			NewACPClient: newFakeACPFactory().New,
			Browser:      &fakeBrowser{},
			DiscoverAgents: func(custom []model.CustomAgentConfig) []model.DiscoveredAgent {
				out := discoverFn(custom)
				readyOnce.Do(func() { close(ready) })
				return out
			},
			ProbeAgent: func(context.Context, acpclient.StartOptions) (acpclient.ProbeResult, error) {
				return acpclient.ProbeResult{}, errors.New("unexpected probe invocation on unstarted engine")
			},
		})
		if err != nil {
			t.Fatalf("iter %d: NewEngine: %v", iter, err)
		}

		start := make(chan struct{})
		errCh := make(chan error, workers)
		var wg sync.WaitGroup

		for w := range workers {
			agentID := discovered[w].ID
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errCh <- eng.probeAgentAsync(agentID)
			}()
		}

		wg.Add(1)
		var closeErr error
		go func() {
			defer wg.Done()
			<-ready
			closeErr = eng.Close()
		}()

		close(start)
		wg.Wait()
		close(errCh)

		if closeErr != nil {
			t.Fatalf("iter %d: Close: %v", iter, closeErr)
		}
		for err := range errCh {
			if !errors.Is(err, ErrEngineNotStarted) && !errors.Is(err, ErrEngineClosed) {
				t.Fatalf("iter %d: probeAgentAsync returned %v, want %v or %v", iter, err, ErrEngineNotStarted, ErrEngineClosed)
			}
		}
	}
}
