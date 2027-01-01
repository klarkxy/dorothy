package core

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/storage"
)

const defaultAgentProbeTimeout = 20 * time.Second

// refreshAgents re-runs local binary discovery for built-in and custom agents while
// preserving cached probe results for agents whose command and binary path are unchanged.
func (e *Engine) refreshAgents() []model.DiscoveredAgent {
	cfg := e.getConfig()
	discovered := e.discoverAgents(cfg.CustomAgents)

	e.agentsMu.Lock()

	prevByID := make(map[string]model.DiscoveredAgent, len(e.agents))
	for _, prev := range e.agents {
		prevByID[strings.ToLower(prev.ID)] = prev
	}

	merged := make([]model.DiscoveredAgent, len(discovered))
	for i, next := range discovered {
		key := strings.ToLower(next.ID)
		if prev, ok := prevByID[key]; ok &&
			prev.BinaryPath == next.BinaryPath &&
			prev.Command == next.Command &&
			reflect.DeepEqual(prev.Args, next.Args) &&
			prev.Installed == next.Installed {
			if prev.Probed {
				next.Probed = true
				next.Models = cloneModelOptions(prev.Models)
				next.Efforts = cloneStrings(prev.Efforts)
				next.CurrentModel = prev.CurrentModel
				next.CurrentEffort = prev.CurrentEffort
				next.Modes = cloneStrings(prev.Modes)
				next.ProbeError = prev.ProbeError
			} else if prev.ProbeError != "" {
				next.ProbeError = prev.ProbeError
			}
		}
		if e.probing[key] {
			next.Probing = true
		}
		merged[i] = next
	}

	merged = e.RecomputeLoginIsolation(merged)
	e.agents = merged
	out := cloneDiscoveredAgents(e.agents)

	configuredAvailable := false
	if !e.standalone {
		for _, ag := range merged {
			if strings.EqualFold(ag.ID, string(cfg.Harness.Kind)) && ag.Installed {
				configuredAvailable = true
				break
			}
		}
	}
	e.agentsMu.Unlock()

	if configuredAvailable {
		_, _ = e.NotifyDriverAvailable()
	}
	return out
}

func (e *Engine) listAgents() []model.DiscoveredAgent {
	e.agentsMu.RLock()
	if e.agents != nil {
		out := cloneDiscoveredAgents(e.agents)
		e.agentsMu.RUnlock()
		return e.RecomputeLoginIsolation(out)
	}
	e.agentsMu.RUnlock()
	return e.refreshAgents()
}

func (e *Engine) addCustomAgent(in model.CustomAgentConfig) error {
	e.configWriteMu.Lock()
	defer e.configWriteMu.Unlock()
	validated, err := acpclient.ValidateCustomAgent(in)
	if err != nil {
		return fmt.Errorf("core: invalid custom agent: %w", err)
	}
	if _, isBuiltin := acpclient.LookupCatalogAgent(model.HarnessKind(validated.ID)); isBuiltin {
		return fmt.Errorf("core: custom agent ID %q conflicts with built-in agent", validated.ID)
	}

	updated := e.getConfig()
	replaced := false
	for i := range updated.CustomAgents {
		if strings.EqualFold(updated.CustomAgents[i].ID, validated.ID) {
			updated.CustomAgents[i] = validated
			replaced = true
			break
		}
	}
	if !replaced {
		updated.CustomAgents = append(updated.CustomAgents, validated)
	}
	return e.applyConfigUpdate(updated, "custom_agent_added")
}

func (e *Engine) removeCustomAgent(targetID string) error {
	e.configWriteMu.Lock()
	defer e.configWriteMu.Unlock()
	id := strings.TrimSpace(targetID)
	if id == "" {
		return fmt.Errorf("core: custom agent id is required")
	}

	updated := e.getConfig()
	filtered := make([]model.CustomAgentConfig, 0, len(updated.CustomAgents))
	removed := false
	for _, ca := range updated.CustomAgents {
		if strings.EqualFold(ca.ID, id) {
			removed = true
			continue
		}
		filtered = append(filtered, ca)
	}
	if !removed {
		return storage.ErrNotFound
	}
	updated.CustomAgents = filtered

	if strings.EqualFold(string(updated.Harness.Kind), id) {
		updated.Harness.Kind = model.HarnessClaude
		updated.Harness.Model = ""
	}
	return e.applyConfigUpdate(updated, "custom_agent_removed")
}

func (e *Engine) probeAgentAsync(targetID string) error {
	if e.standalone {
		return ErrStandaloneInference
	}
	id := strings.TrimSpace(targetID)
	if id == "" {
		return fmt.Errorf("core: target agent id is required")
	}
	key := strings.ToLower(id)

	// Refresh catalog before probing so newly installed CLIs are detected.
	e.refreshAgents()

	e.agentsMu.Lock()
	foundIdx := -1
	for i := range e.agents {
		if strings.EqualFold(e.agents[i].ID, id) {
			foundIdx = i
			break
		}
	}
	if foundIdx < 0 {
		e.agentsMu.Unlock()
		return fmt.Errorf("core: unknown agent %q", id)
	}
	if e.probing[key] {
		e.agentsMu.Unlock()
		return nil
	}

	agentID := e.agents[foundIdx].ID
	e.probing[key] = true
	e.agents[foundIdx].Probing = true
	e.agents[foundIdx].ProbeError = ""
	initialAgents := cloneDiscoveredAgents(e.agents)
	e.agentsMu.Unlock()

	e.lifeMu.Lock()
	if e.closed || !e.started {
		closed := e.closed
		e.lifeMu.Unlock()
		e.agentsMu.Lock()
		delete(e.probing, key)
		for i := range e.agents {
			if strings.EqualFold(e.agents[i].ID, agentID) {
				e.agents[i].Probing = false
				break
			}
		}
		e.agentsMu.Unlock()
		if closed {
			return ErrEngineClosed
		}
		return ErrEngineNotStarted
	}
	runCtx := e.runCtx
	e.wg.Add(1)
	e.lifeMu.Unlock()

	e.emitAgentsUpdated(initialAgents)

	go func() {
		defer e.wg.Done()

		cfg := e.getConfig()
		probeCfg := model.HarnessConfig{
			Kind: model.HarnessKind(agentID),
		}
		if strings.EqualFold(string(cfg.Harness.Kind), agentID) {
			probeCfg.Command = cloneStrings(cfg.Harness.Command)
			probeCfg.ExtraEnv = cloneStringMap(cfg.Harness.ExtraEnv)
			probeCfg.MagpieURL = cfg.Harness.MagpieURL
			probeCfg.MagpieKeyEnv = cfg.Harness.MagpieKeyEnv
		}

		probeCtx, cancel := context.WithTimeout(runCtx, defaultAgentProbeTimeout)
		defer cancel()

		res, err := e.probeAgent(probeCtx, acpclient.StartOptions{
			Config:       probeCfg,
			CustomAgents: cfg.CustomAgents,
			AgentsDir:    cfg.AgentsDir(),
		})

		if err != nil {
			st, reason := ClassifyDriverError(err)
			e.RecordHarnessAvailability(agentID, st, reason)
		} else {
			e.SyncDiscoveredModelsToPolicy(agentID, res)
		}

		e.agentsMu.Lock()
		delete(e.probing, key)
		for i := range e.agents {
			if strings.EqualFold(e.agents[i].ID, agentID) {
				e.agents[i].Probing = false
				if err != nil {
					e.agents[i].Probed = false
					e.agents[i].ProbeError = err.Error()
				} else {
					e.agents[i].Probed = true
					e.agents[i].ProbeError = ""
					if len(res.Models) > 0 {
						e.agents[i].Models = cloneModelOptions(res.Models)
					}
					e.agents[i].Efforts = cloneStrings(res.Efforts)
					e.agents[i].Modes = cloneStrings(res.Modes)
					e.agents[i].CurrentModel = res.CurrentModel
					e.agents[i].CurrentEffort = res.CurrentEffort
					if res.LoginEnvFingerprint != "" {
						e.agents[i].LoginEnvFingerprint = res.LoginEnvFingerprint
					}
				}
				break
			}
		}
		e.agents = e.RecomputeLoginIsolation(e.agents)
		updatedAgents := cloneDiscoveredAgents(e.agents)
		e.agentsMu.Unlock()

		e.emitAgentsUpdated(updatedAgents)
		if err == nil && strings.EqualFold(string(e.getConfig().Harness.Kind), agentID) {
			_, _ = e.NotifyDriverAvailable()
		}
	}()

	return nil
}

func (e *Engine) emitAgentsUpdated(agents []model.DiscoveredAgent) {
	e.broadcast(model.Event{
		Kind:      model.EventAgentsUpdated,
		Timestamp: e.now().UTC(),
		Agents:    cloneDiscoveredAgents(agents),
	})
}

func cloneDiscoveredAgents(in []model.DiscoveredAgent) []model.DiscoveredAgent {
	if len(in) == 0 {
		return []model.DiscoveredAgent{}
	}
	out := make([]model.DiscoveredAgent, len(in))
	for i, a := range in {
		a.Args = cloneStrings(a.Args)
		a.Models = cloneModelOptions(a.Models)
		a.Efforts = cloneStrings(a.Efforts)
		a.Modes = cloneStrings(a.Modes)
		a.SharedLoginWith = cloneStrings(a.SharedLoginWith)
		out[i] = a
	}
	return out
}

func cloneModelOptions(in []model.ModelOption) []model.ModelOption {
	if len(in) == 0 {
		return nil
	}
	out := make([]model.ModelOption, len(in))
	for i, m := range in {
		m.Efforts = cloneStrings(m.Efforts)
		out[i] = m
	}
	return out
}

func cloneCustomAgents(in []model.CustomAgentConfig) []model.CustomAgentConfig {
	if len(in) == 0 {
		return nil
	}
	out := make([]model.CustomAgentConfig, len(in))
	for i, ca := range in {
		ca.Args = cloneStrings(ca.Args)
		ca.Env = cloneStringMap(ca.Env)
		out[i] = ca
	}
	return out
}

func cloneStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
