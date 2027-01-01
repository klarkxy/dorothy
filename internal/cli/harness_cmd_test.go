package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"dorothy/internal/acpclient"
	"dorothy/internal/core"
	"dorothy/internal/model"
)

func TestP208_CLIConfigHarnessModelAndStandaloneOwnerGuard(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	cfg.Harness.Kind = model.HarnessClaude
	cfg.Harness.Model = "neon-1"
	const secretVal = "sk-cli-secret-never-leak-777"
	cfg.Harness.ExtraEnv = map[string]string{"ANTHROPIC_API_KEY": secretVal}

	eng, err := core.NewEngine(core.EngineOptions{
		Config: cfg,
		DiscoverAgents: func(custom []model.CustomAgentConfig) []model.DiscoveredAgent {
			return []model.DiscoveredAgent{
				{ID: "claude", Name: "Claude Code", Command: "claude-agent-acp", Installed: true, BinaryPath: "/usr/bin/claude"},
				{ID: "codex", Name: "Codex CLI", Command: "codex-acp", Installed: true, BinaryPath: "/usr/bin/codex"},
			}
		},
		ProbeAgent: func(ctx context.Context, opts acpclient.StartOptions) (acpclient.ProbeResult, error) {
			return acpclient.ProbeResult{
				Models: []model.ModelOption{
					acpclient.DefaultModelOption(),
					{ID: "neon-1", Name: "Neon 1"},
					{ID: "neon-2", Name: "Neon 2"},
				},
				CurrentModel: "neon-1",
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	info := eng.IPCInfo()
	t.Setenv("DOROTHY_ADDR", info.Addr)
	t.Setenv("DOROTHY_TOKEN", info.Token)
	t.Setenv(model.RestrictedCallerEnv, "")
	t.Setenv(model.LocalOwnerTokenEnv, "")

	// 1. dorothy config list & describe
	code, out, errOut := runCLI(t, "", "config", "list")
	if code != 0 || !strings.Contains(out, `"font_size"`) {
		t.Fatalf("config list failed: code=%d out=%s err=%s", code, out, errOut)
	}
	code, out, errOut = runCLI(t, "", "config", "describe", "--key", "effort")
	if code != 0 || !strings.Contains(out, `"next_turn"`) {
		t.Fatalf("config describe effort failed: code=%d out=%s err=%s", code, out, errOut)
	}

	// 2. dorothy config get --key ANTHROPIC_API_KEY -> forbidden, NEVER leaks secretVal!
	code, out, errOut = runCLI(t, "", "config", "get", "--key", "ANTHROPIC_API_KEY")
	if code == 0 || !strings.Contains(errOut, "secret_read_forbidden") || strings.Contains(out+errOut, secretVal) {
		t.Fatalf("expected secret_read_forbidden without secret leak: code=%d out=%s err=%s", code, out, errOut)
	}

	// 3. dorothy harness probe / list / policy set / model policy set
	code, out, errOut = runCLI(t, "", "harness", "probe", "--id", "claude")
	if code != 0 || !strings.Contains(out, `"neon-1"`) {
		t.Fatalf("harness probe failed: code=%d out=%s err=%s", code, out, errOut)
	}
	code, out, errOut = runCLI(t, "", "harness", "policy", "set", "--id", "claude", "--mode", "denylist")
	if code != 0 {
		t.Fatalf("harness policy set failed: code=%d out=%s err=%s", code, out, errOut)
	}
	code, out, errOut = runCLI(t, "", "model", "policy", "set", "--harness", "claude", "--model", "neon-2", "--allow-use=false")
	if code != 0 {
		t.Fatalf("model policy set failed: code=%d out=%s err=%s", code, out, errOut)
	}
	// Switching to denied neon-2 via `dorothy model use` must be rejected!
	code, _, errOut = runCLI(t, "", "model", "use", "--harness", "claude", "--model", "neon-2")
	if code == 0 || !strings.Contains(errOut, "model_policy_denied") {
		t.Fatalf("expected model_policy_denied on model use neon-2, got code=%d err=%s", code, errOut)
	}

	// 4. dorothy settings set -> dorothy config history -> dorothy config rollback
	code, out, errOut = runCLI(t, "", "settings", "set", "--font-size", "17", "--effort", "high")
	if code != 0 {
		t.Fatalf("settings set failed: code=%d out=%s err=%s", code, out, errOut)
	}
	code, out, errOut = runCLI(t, "", "config", "history")
	if code != 0 || strings.Contains(out, secretVal) {
		t.Fatalf("config history failed or leaked secret: code=%d out=%s err=%s", code, out, errOut)
	}
	var revs []model.ConfigRevision
	if err := json.Unmarshal([]byte(out), &revs); err != nil || len(revs) < 2 {
		t.Fatalf("expected >= 2 config revisions, got %d (err=%v)", len(revs), err)
	}
	code, out, errOut = runCLI(t, "", "config", "rollback", "--version", "1")
	if code != 0 || !strings.Contains(out, `"font_size": 14`) {
		t.Fatalf("config rollback failed: code=%d out=%s err=%s", code, out, errOut)
	}

	// 5. dorothy harness status & dorothy model list
	code, out, errOut = runCLI(t, "", "harness", "status", "--branch", "main")
	if code != 0 || !strings.Contains(out, `"auto_routing_disabled": true`) {
		t.Fatalf("harness status failed: code=%d out=%s err=%s", code, out, errOut)
	}
	code, out, errOut = runCLI(t, "", "model", "list", "--harness", "claude")
	if code != 0 || !strings.Contains(out, `"neon-1"`) {
		t.Fatalf("model list failed: code=%d out=%s err=%s", code, out, errOut)
	}
}

func TestP208_StandaloneOwnerGuardOnPolicyAndConfigRollback(t *testing.T) {
	dataDir := t.TempDir()
	ownerTok := strings.Repeat("a", 64)
	eng, _, err := core.StartLocal(context.Background(), core.LocalOptions{
		DataDir:    dataDir,
		Standalone: true,
		OwnerToken: ownerTok,
	})
	if err != nil {
		t.Fatalf("StartLocal: %v", err)
	}
	defer func() { _ = eng.Close() }()

	info := eng.IPCInfo()
	// Plain IPC token (CallerLocalCLI) in standalone mode MUST be blocked from policy/rollback mutations!
	t.Setenv("DOROTHY_ADDR", info.Addr)
	t.Setenv("DOROTHY_TOKEN", info.Token)
	t.Setenv(model.LocalOwnerTokenEnv, "")
	t.Setenv(model.RestrictedCallerEnv, "")

	code, _, errOut := runCLI(t, "", "harness", "policy", "set", "--id", "claude", "--mode", "allowlist")
	if code == 0 || !strings.Contains(errOut, "owner_capability_required") {
		t.Fatalf("expected owner_capability_required for harness policy set without DOROTHY_OWNER_TOKEN, got code=%d err=%s", code, errOut)
	}
	code, _, errOut = runCLI(t, "", "config", "rollback", "--version", "1")
	if code == 0 || !strings.Contains(errOut, "owner_capability_required") {
		t.Fatalf("expected owner_capability_required for config rollback without DOROTHY_OWNER_TOKEN, got code=%d err=%s", code, errOut)
	}

	// With explicit owner token -> succeeds!
	t.Setenv("DOROTHY_TOKEN", ownerTok)
	code, out, errOut := runCLI(t, "", "harness", "policy", "set", "--id", "claude", "--mode", "allowlist")
	if code != 0 {
		t.Fatalf("expected owner token to allow harness policy set, got code=%d out=%s err=%s", code, out, errOut)
	}
}
