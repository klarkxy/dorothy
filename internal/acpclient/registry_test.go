package acpclient

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"dorothy/internal/model"
)

func writeTestManifest(t *testing.T, dir, name, body string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func currentTestPlatformKey() string {
	return currentPlatformTargetKeys(runtime.GOOS, runtime.GOARCH)[0]
}

func TestRegistryLoadAndMergeStandardManifest(t *testing.T) {
	agentsDir := filepath.Join(t.TempDir(), "agents")
	platKey := currentTestPlatformKey()

	// 1. Standard ACP Agent Registry manifest with distribution.binary + top-level Dorothy quirks.
	manifest1 := `{
  "$schema": "https://cdn.agentclientprotocol.com/registry/v1/latest/agent.schema.json",
  "id": "acme-acp",
  "name": "Acme ACP Agent",
  "version": "1.2.3",
  "description": "External ACP agent with declarative quirks",
  "repository": "https://github.com/example/acme-acp",
  "authors": ["Acme Team"],
  "license": "Apache-2.0",
  "distribution": {
    "binary": {
      "` + platKey + `": {
        "archive": "https://example.com/acme-1.2.3.tar.gz",
        "sha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
        "cmd": "./bin/acme-acp",
        "args": ["--acp", "--stdio"],
        "env": {
          "ACME_FROM_DIST": "1",
          "ACME_SHARED": "from-dist"
        }
      }
    }
  },
  "env": {
    "ACME_SHARED": "from-top"
  },
  "fallbacks": [["acme-acp-alt", "acp"]],
  "auto_mode_id": "acme-yolo",
  "preferred_auto_modes": ["acme-yolo", "full-auto"],
  "model_option_id": "acme_model",
  "effort_opt_id": "acme_effort",
  "env_passthrough": ["ACME_CUSTOM_ENDPOINT"]
}`
	writeTestManifest(t, agentsDir, "acme.json", manifest1)

	// 2. Standard manifest using nested "dorothy" quirk block.
	manifest2 := `{
  "id": "nested-dorothy",
  "name": "Nested Dorothy Agent",
  "command": ["nested-cli", "--acp"],
  "dorothy": {
    "auto_mode_id": "nested-auto",
    "model_option_id": "nested_model",
    "effort_opt_id": "nested_effort"
  }
}`
	writeTestManifest(t, agentsDir, "nested.json", manifest2)

	// 3. Standard manifest using extensions["ai.dorothy"] quirk block.
	manifest3 := `{
  "id": "ext-ns-agent",
  "name": "Extensions NS Agent",
  "command": "ext-ns-cli",
  "args": ["serve"],
  "extensions": {
    "ai.dorothy": {
      "preferred_auto_modes": ["ns-auto"],
      "effort_opt_id": "ns_thinking"
    }
  }
}`
	writeTestManifest(t, agentsDir, "extns.json", manifest3)

	fakeBins := map[string]string{
		"acme-acp":         `/usr/local/bin/acme-acp`,
		"nested-cli":       `/usr/local/bin/nested-cli`,
		"ext-ns-cli":       `/usr/local/bin/ext-ns-cli`,
		"claude-agent-acp": `/usr/local/bin/claude-agent-acp`,
	}
	finder := func(name string) (string, bool) {
		p, ok := fakeBins[name]
		return p, ok
	}

	agents, regErrs := discoverAgentsInDirWithFinder(agentsDir, nil, finder)
	if len(regErrs) != 0 {
		t.Fatalf("unexpected registry errors: %+v", regErrs)
	}
	if len(agents) != 23+3 {
		t.Fatalf("discovered agents = %d, want 26", len(agents))
	}

	byID := make(map[string]model.DiscoveredAgent, len(agents))
	for _, a := range agents {
		byID[a.ID] = a
	}

	acme := byID["acme-acp"]
	if !acme.Installed || acme.Command != "acme-acp" || !reflect.DeepEqual(acme.Args, []string{"--acp", "--stdio"}) {
		t.Fatalf("acme discovery mismatch: %+v", acme)
	}
	if acme.Custom {
		t.Fatalf("external agent.json manifest must not set Custom=true (UI remove button targets cfg.CustomAgents)")
	}

	prof, err := ResolveProfileWithRegistry(model.HarnessConfig{Kind: "acme-acp"}, nil, agentsDir)
	if err != nil {
		t.Fatalf("ResolveProfileWithRegistry(acme-acp): %v", err)
	}
	if !reflect.DeepEqual(prof.Command, []string{"acme-acp", "--acp", "--stdio"}) {
		t.Fatalf("acme Command = %v", prof.Command)
	}
	if !reflect.DeepEqual(prof.Fallbacks, [][]string{{"acme-acp-alt", "acp"}}) {
		t.Fatalf("acme Fallbacks = %v", prof.Fallbacks)
	}
	if prof.AutoModeID != "acme-yolo" || !reflect.DeepEqual(prof.PreferredAutoModes, []string{"acme-yolo", "full-auto"}) {
		t.Fatalf("acme auto mode quirks = %q / %v", prof.AutoModeID, prof.PreferredAutoModes)
	}
	if prof.ModelOptionID != "acme_model" || prof.EffortOptID != "acme_effort" {
		t.Fatalf("acme option IDs = %q / %q", prof.ModelOptionID, prof.EffortOptID)
	}
	if !reflect.DeepEqual(prof.EnvPassthrough, []string{"ACME_CUSTOM_ENDPOINT"}) {
		t.Fatalf("acme EnvPassthrough = %v", prof.EnvPassthrough)
	}
	wsEnv, err := prof.PrepareWorkspace(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("PrepareWorkspace(acme-acp): %v", err)
	}
	if wsEnv["ACME_FROM_DIST"] != "1" || wsEnv["ACME_SHARED"] != "from-top" {
		t.Fatalf("acme merged env = %+v", wsEnv)
	}

	nestedProf, err := ResolveProfileWithRegistry(model.HarnessConfig{Kind: "nested-dorothy"}, nil, agentsDir)
	if err != nil {
		t.Fatalf("ResolveProfileWithRegistry(nested-dorothy): %v", err)
	}
	if nestedProf.AutoModeID != "nested-auto" || nestedProf.ModelOptionID != "nested_model" || nestedProf.EffortOptID != "nested_effort" {
		t.Fatalf("nested dorothy quirks mismatch: %+v", nestedProf)
	}

	extNSProf, err := ResolveProfileWithRegistry(model.HarnessConfig{Kind: "ext-ns-agent"}, nil, agentsDir)
	if err != nil {
		t.Fatalf("ResolveProfileWithRegistry(ext-ns-agent): %v", err)
	}
	if !reflect.DeepEqual(extNSProf.Command, []string{"ext-ns-cli", "serve"}) || extNSProf.EffortOptID != "ns_thinking" {
		t.Fatalf("extensions[ai.dorothy] mismatch: %+v", extNSProf)
	}
}

func TestRegistryDistributionLocalOnlyNoAutoDownload(t *testing.T) {
	agentsDir := filepath.Join(t.TempDir(), "agents")

	// npx distribution must resolve only the local binary name (never invoke npx).
	writeTestManifest(t, agentsDir, "npx-agent.json", `{
  "id": "npx-agent",
  "name": "NPX Distributed Agent",
  "distribution": {
    "npx": {
      "package": "@acme/local-npx-acp@2.1.0",
      "args": ["--acp"],
      "env": {"NPX_LOCAL_FLAG": "yes"}
    }
  }
}`)

	// uvx distribution must resolve only the local binary name (never invoke uvx).
	writeTestManifest(t, agentsDir, "uvx-agent.json", `{
  "id": "uvx-agent",
  "name": "UVX Distributed Agent",
  "distribution": {
    "uvx": {
      "package": "local-uv-acp[extra]==0.9.1",
      "args": ["acp"]
    }
  }
}`)

	// Binary distribution targeting an unrelated platform only should parse cleanly and be uninstalled.
	otherPlatform := "linux-aarch64"
	if runtime.GOOS == "linux" && runtime.GOARCH == "arm64" {
		otherPlatform = "windows-x86_64"
	}
	writeTestManifest(t, agentsDir, "other-os.json", `{
  "id": "other-os-agent",
  "name": "Other OS Agent",
  "distribution": {
    "binary": {
      "`+otherPlatform+`": {
        "archive": "https://example.com/other.tar.gz",
        "cmd": "./other-agent"
      }
    }
  }
}`)

	called := make([]string, 0)
	finder := func(name string) (string, bool) {
		called = append(called, name)
		if name == "local-npx-acp" {
			return `/usr/local/bin/local-npx-acp`, true
		}
		return "", false
	}

	agents, errs := discoverAgentsInDirWithFinder(agentsDir, nil, finder)
	if len(errs) != 0 {
		t.Fatalf("unexpected errors: %+v", errs)
	}
	for _, bin := range called {
		if bin == "npx" || bin == "uvx" {
			t.Fatalf("discovery must NEVER invoke or probe %q as a downloader", bin)
		}
	}

	byID := make(map[string]model.DiscoveredAgent, len(agents))
	for _, a := range agents {
		byID[a.ID] = a
	}
	if !byID["npx-agent"].Installed || byID["npx-agent"].Command != "local-npx-acp" {
		t.Fatalf("npx-agent mismatch: %+v", byID["npx-agent"])
	}
	if byID["uvx-agent"].Installed || byID["uvx-agent"].Command != "local-uv-acp" {
		t.Fatalf("uvx-agent mismatch: %+v", byID["uvx-agent"])
	}
	if byID["other-os-agent"].Installed || byID["other-os-agent"].Command != "" {
		t.Fatalf("other-os-agent mismatch: %+v", byID["other-os-agent"])
	}
}

func TestRegistryOverrideBuiltinQuirksPreservesIsolation(t *testing.T) {
	agentsDir := filepath.Join(t.TempDir(), "agents")

	// Partial quirk override on built-in claude: only override auto_mode_id, effort_opt_id, and add env.
	writeTestManifest(t, agentsDir, "claude.json", `{
  "id": "claude",
  "auto_mode_id": "custom-claude-auto",
  "preferred_auto_modes": ["custom-claude-auto", "bypassPermissions"],
  "effort_opt_id": "thinking_budget",
  "env": {
    "CLAUDE_OVERLAY_FLAG": "enabled"
  }
}`)

	// Partial override on built-in codex: override auto_mode_id.
	writeTestManifest(t, agentsDir, "codex.json", `{
  "id": "codex",
  "auto_mode_id": "codex-custom-full"
}`)

	// Partial override on built-in cline: add env while preserving CLINE_SESSION_BACKEND_MODE=local.
	writeTestManifest(t, agentsDir, "cline.json", `{
  "id": "cline",
  "env": {
    "CLINE_EXTRA": "yes"
  }
}`)

	claudeProf, err := ResolveProfileWithRegistry(model.HarnessConfig{Kind: model.HarnessClaude}, nil, agentsDir)
	if err != nil {
		t.Fatalf("ResolveProfileWithRegistry(claude): %v", err)
	}
	if !reflect.DeepEqual(claudeProf.Command, []string{"claude-agent-acp"}) {
		t.Fatalf("built-in claude command should be preserved, got %v", claudeProf.Command)
	}
	if !reflect.DeepEqual(claudeProf.Fallbacks, [][]string{{"claude-code-acp"}}) {
		t.Fatalf("built-in claude fallbacks should be preserved, got %v", claudeProf.Fallbacks)
	}
	if claudeProf.AutoModeID != "custom-claude-auto" || claudeProf.EffortOptID != "thinking_budget" || claudeProf.ModelOptionID != "model" {
		t.Fatalf("claude quirk overlay mismatch: auto=%q effort=%q model=%q", claudeProf.AutoModeID, claudeProf.EffortOptID, claudeProf.ModelOptionID)
	}

	cwd := t.TempDir()
	claudeEnv, err := claudeProf.PrepareWorkspace(cwd, nil)
	if err != nil {
		t.Fatalf("PrepareWorkspace(claude): %v", err)
	}
	if claudeEnv["CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS"] != "0" {
		t.Fatalf("claude workspace isolation env lost: %+v", claudeEnv)
	}
	if claudeEnv["CLAUDE_OVERLAY_FLAG"] != "enabled" {
		t.Fatalf("claude overlay env missing: %+v", claudeEnv)
	}
	if _, err := os.Stat(filepath.Join(cwd, ".claude", "settings.local.json")); err != nil {
		t.Fatalf("claude settings.local.json not written after overlay: %v", err)
	}

	codexProf, err := ResolveProfileWithRegistry(model.HarnessConfig{Kind: model.HarnessCodex}, nil, agentsDir)
	if err != nil {
		t.Fatalf("ResolveProfileWithRegistry(codex): %v", err)
	}
	codexEnv, err := codexProf.PrepareWorkspace(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("PrepareWorkspace(codex): %v", err)
	}
	if codexEnv["INITIAL_AGENT_MODE"] != "codex-custom-full" {
		t.Fatalf("codex INITIAL_AGENT_MODE = %q, want codex-custom-full", codexEnv["INITIAL_AGENT_MODE"])
	}
	if !strings.Contains(codexEnv["CODEX_CONFIG"], `"multi_agent":false`) {
		t.Fatalf("codex workspace isolation lost: %s", codexEnv["CODEX_CONFIG"])
	}

	clineProf, err := ResolveProfileWithRegistry(model.HarnessConfig{Kind: model.HarnessCline}, nil, agentsDir)
	if err != nil {
		t.Fatalf("ResolveProfileWithRegistry(cline): %v", err)
	}
	clineEnv, err := clineProf.PrepareWorkspace(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("PrepareWorkspace(cline): %v", err)
	}
	if clineEnv["CLINE_SESSION_BACKEND_MODE"] != "local" || clineEnv["CLINE_EXTRA"] != "yes" {
		t.Fatalf("cline env merge mismatch: %+v", clineEnv)
	}
}

func TestRegistryThreeWayPrecedence(t *testing.T) {
	agentsDir := filepath.Join(t.TempDir(), "agents")

	// Built-in kilo overlaid by agent.json AND CustomAgentConfig.
	writeTestManifest(t, agentsDir, "kilo.json", `{
  "id": "kilo",
  "name": "Kilo Overlay",
  "command": ["kilo-from-json", "acp"],
  "auto_mode_id": "kilo-json-auto",
  "model_option_id": "kilo_model_opt",
  "env": {
    "FROM_JSON": "1",
    "SHARED": "json"
  }
}`)

	// External agent.json also overridden by CustomAgentConfig.
	writeTestManifest(t, agentsDir, "ext.json", `{
  "id": "ext-cli",
  "name": "Ext From JSON",
  "command": ["ext-from-json", "--acp"],
  "effort_opt_id": "ext_effort"
}`)

	custom := []model.CustomAgentConfig{
		{
			ID:      "kilo",
			Name:    "Kilo Custom",
			Command: "kilo-from-custom",
			Args:    []string{"--custom-acp"},
			Env:     map[string]string{"SHARED": "custom", "FROM_CUSTOM": "1"},
		},
		{
			ID:      "ext-cli",
			Name:    "Ext From Custom",
			Command: "ext-from-custom",
			Args:    []string{"--fast"},
		},
	}

	finder := func(name string) (string, bool) {
		return "/bin/" + name, true
	}
	agents, errs := discoverAgentsInDirWithFinder(agentsDir, custom, finder)
	if len(errs) != 0 {
		t.Fatalf("unexpected registry errors: %+v", errs)
	}
	// Must have NO duplicate IDs: 23 built-ins + 1 external ("ext-cli") = 24.
	if len(agents) != 24 {
		t.Fatalf("expected 24 deduplicated agents, got %d", len(agents))
	}
	byID := make(map[string]model.DiscoveredAgent, len(agents))
	for _, a := range agents {
		if _, dup := byID[a.ID]; dup {
			t.Fatalf("duplicate discovered agent ID %q", a.ID)
		}
		byID[a.ID] = a
	}
	if byID["kilo"].Name != "Kilo Custom" || byID["kilo"].Command != "kilo-from-custom" || !byID["kilo"].Custom {
		t.Fatalf("CustomAgentConfig must win over agent.json and built-in for kilo: %+v", byID["kilo"])
	}
	if byID["ext-cli"].Name != "Ext From Custom" || byID["ext-cli"].Command != "ext-from-custom" || !byID["ext-cli"].Custom {
		t.Fatalf("CustomAgentConfig must win over agent.json for ext-cli: %+v", byID["ext-cli"])
	}

	kiloProf, err := ResolveProfileWithRegistry(model.HarnessConfig{
		Kind:     "kilo",
		ExtraEnv: map[string]string{"FROM_EXTRA": "1"},
	}, custom, agentsDir)
	if err != nil {
		t.Fatalf("ResolveProfileWithRegistry(kilo): %v", err)
	}
	if !reflect.DeepEqual(kiloProf.Command, []string{"kilo-from-custom", "--custom-acp"}) {
		t.Fatalf("kilo custom command = %v", kiloProf.Command)
	}
	// Quirk fields from agent.json are preserved under CustomAgentConfig.
	if kiloProf.AutoModeID != "kilo-json-auto" || kiloProf.ModelOptionID != "kilo_model_opt" {
		t.Fatalf("kilo quirks not preserved: %+v", kiloProf)
	}
	kiloEnv, err := kiloProf.PrepareWorkspace(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("PrepareWorkspace(kilo): %v", err)
	}
	if kiloEnv["FROM_JSON"] != "1" || kiloEnv["SHARED"] != "custom" || kiloEnv["FROM_CUSTOM"] != "1" || kiloEnv["FROM_EXTRA"] != "1" {
		t.Fatalf("kilo env precedence mismatch: %+v", kiloEnv)
	}
}

func TestRegistryIsolationMalformedAndOutOfBounds(t *testing.T) {
	agentsDir := filepath.Join(t.TempDir(), "agents")

	// Valid external agent + valid built-in override + ignored non-JSON README.
	writeTestManifest(t, agentsDir, "00-good-ext.json", `{
  "id": "good-ext",
  "name": "Good External",
  "command": ["good-cli", "--acp"],
  "auto_mode_id": "good-auto"
}`)
	writeTestManifest(t, agentsDir, "01-gemini-override.json", `{
  "id": "gemini",
  "effort_opt_id": "gemini_thinking"
}`)
	writeTestManifest(t, agentsDir, "README.md", "ignored documentation")

	// Malformed & out-of-bounds manifests that MUST be isolated with per-file errors.
	badFiles := map[string]string{
		"bad-syntax.json": `{not valid json`,
		"bad-unknown-field.json": `{
  "id": "bad-unknown",
  "name": "Bad Unknown",
  "command": "foo",
  "bot_preset": "forbidden"
}`,
		"bad-unknown-quirk.json": `{
  "id": "bad-quirk",
  "name": "Bad Quirk",
  "command": "foo",
  "dorothy": {"auto_update": true}
}`,
		"bad-reserved-id.json": `{
  "id": "custom",
  "name": "Reserved",
  "command": "foo"
}`,
		"bad-traversal.json": `{
  "id": "bad-trav",
  "name": "Bad Traversal",
  "command": "../../evil-bin"
}`,
		"bad-arg-ctrl.json": `{
  "id": "bad-ctrl",
  "name": "Bad Ctrl",
  "command": "foo",
  "args": ["ok", "bad\narg"]
}`,
		"bad-oversized-name.json": `{
  "id": "bad-name",
  "name": "` + strings.Repeat("a", 80) + `",
  "command": "foo"
}`,
		"bad-dup-quirk.json": `{
  "id": "bad-dup-quirk",
  "name": "Dup Quirk",
  "command": "foo",
  "auto_mode_id": "a",
  "dorothy": {"auto_mode_id": "b"}
}`,
		"bad-passthrough-exact.json": `{
  "id": "bad-pt-exact",
  "name": "Bad PT Exact",
  "command": "foo",
  "env_passthrough": ["OPENAI_API_KEY"]
}`,
		"bad-passthrough-prefix.json": `{
  "id": "bad-pt-prefix",
  "name": "Bad PT Prefix",
  "command": "foo",
  "env_passthrough": ["DSH_SECRET_TOKEN"]
}`,
		"bad-dorothy-env.json": `{
  "id": "bad-dorothy-env",
  "name": "Bad Doro Env",
  "command": "foo",
  "env": {"DOROTHY_TOKEN": "stolen"}
}`,
		"bad-ds-env.json": `{
  "id": "bad-ds-env",
  "name": "Bad DS Env",
  "command": "foo",
  "env": {"DEEPSEEK_API_KEY": "stolen"}
}`,
		// Duplicate external ID across two files -> BOTH must be isolated.
		"dup-ext-a.json": `{
  "id": "dup-agent",
  "name": "Dup A",
  "command": "dup-a"
}`,
		"dup-ext-b.json": `{
  "id": "dup-agent",
  "name": "Dup B",
  "command": "dup-b"
}`,
		// Duplicate built-in override across two files -> BOTH isolated, built-in claude unaffected!
		"dup-claude-a.json": `{
  "id": "claude",
  "auto_mode_id": "hijack-a"
}`,
		"dup-claude-b.json": `{
  "id": "claude",
  "auto_mode_id": "hijack-b"
}`,
	}
	for fname, body := range badFiles {
		writeTestManifest(t, agentsDir, fname, body)
	}

	loaded := LoadAgentRegistry(agentsDir)
	if len(loaded.Manifests) != 2 {
		t.Fatalf("expected exactly 2 valid manifests, got %d: %+v", len(loaded.Manifests), loaded.Manifests)
	}
	if len(loaded.Errors) != len(badFiles) {
		t.Fatalf("expected %d isolated errors, got %d: %+v", len(badFiles), len(loaded.Errors), loaded.Errors)
	}

	errByBase := make(map[string]RegistryError, len(loaded.Errors))
	for _, re := range loaded.Errors {
		errByBase[filepath.Base(re.File)] = re
	}
	for fname := range badFiles {
		if _, ok := errByBase[fname]; !ok {
			t.Errorf("missing isolated RegistryError for %s", fname)
		}
	}

	// Verify built-in claude remained 100% intact despite conflicting claude manifests.
	claudeProf, err := ResolveProfileWithRegistry(model.HarnessConfig{Kind: model.HarnessClaude}, nil, agentsDir)
	if err != nil {
		t.Fatalf("ResolveProfileWithRegistry(claude): %v", err)
	}
	if claudeProf.AutoModeID != claudeAutoModeID {
		t.Fatalf("built-in claude AutoModeID was corrupted: got %q, want %q", claudeProf.AutoModeID, claudeAutoModeID)
	}

	// Verify gemini override and good-ext both succeeded cleanly.
	geminiProf, err := ResolveProfileWithRegistry(model.HarnessConfig{Kind: model.HarnessGemini}, nil, agentsDir)
	if err != nil {
		t.Fatalf("ResolveProfileWithRegistry(gemini): %v", err)
	}
	if geminiProf.EffortOptID != "gemini_thinking" {
		t.Fatalf("gemini EffortOptID = %q, want gemini_thinking", geminiProf.EffortOptID)
	}
	goodProf, err := ResolveProfileWithRegistry(model.HarnessConfig{Kind: "good-ext"}, nil, agentsDir)
	if err != nil {
		t.Fatalf("ResolveProfileWithRegistry(good-ext): %v", err)
	}
	if goodProf.AutoModeID != "good-auto" {
		t.Fatalf("good-ext AutoModeID = %q, want good-auto", goodProf.AutoModeID)
	}

	// Verify resolving an isolated invalid agent returns a clear error mentioning its manifest.
	if _, err := ResolveProfileWithRegistry(model.HarnessConfig{Kind: "bad-pt-exact"}, nil, agentsDir); err == nil || !strings.Contains(err.Error(), "bad-passthrough-exact.json") {
		t.Fatalf("expected clear manifest error for bad-pt-exact, got: %v", err)
	}
}

func TestRegistryHostEnvStrippingAndPassthrough(t *testing.T) {
	baseEnv := []string{
		"PATH=/usr/bin",
		"HOME=/home/tester",
		"OPENAI_API_KEY=host-openai",
		"ANTHROPIC_API_KEY=host-anthropic",
		"CLAUDE_CODE_OAUTH_TOKEN=host-oauth",
		"DSH_TOKEN=host-dsh",
		"DS_BOT_SECRET=host-dsbot",
		"DEEPSEEK_KEY=host-deepseek",
		"DOROTHY_TOKEN=host-dorothy",
		"ALLOWED_CUSTOM_URL=https://internal.local",
		"UNLISTED_HOST_VAR=should-drop-in-allowlist",
	}

	// 1. Default behavior (nil passthrough): drops all droppedHostEnvExact & droppedHostEnvPrefixes.
	defaultOut := envSliceToMap(SanitizeChildEnvWithPassthrough(baseEnv, nil, "", nil, ":", false, nil))
	for _, dropped := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "DSH_TOKEN", "DS_BOT_SECRET", "DEEPSEEK_KEY"} {
		if _, exists := defaultOut[dropped]; exists {
			t.Errorf("default SanitizeChildEnv leaked host env %s", dropped)
		}
	}
	if defaultOut["ALLOWED_CUSTOM_URL"] != "https://internal.local" {
		t.Errorf("default SanitizeChildEnv missing non-dropped var")
	}

	// 2. Controlled env_passthrough allowlist:
	// Even if a caller passes dropped host keys directly in Go, defense-in-depth STILL strips them!
	ptOut := envSliceToMap(SanitizeChildEnvWithPassthrough(
		baseEnv,
		map[string]string{"STATIC_MANIFEST_ENV": "yes"},
		"",
		nil,
		":",
		false,
		[]string{"ALLOWED_CUSTOM_URL", "OPENAI_API_KEY", "DSH_TOKEN", "DOROTHY_TOKEN"},
	))
	for _, dropped := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "DSH_TOKEN", "DS_BOT_SECRET", "DEEPSEEK_KEY", "DOROTHY_TOKEN", "UNLISTED_HOST_VAR"} {
		if _, exists := ptOut[dropped]; exists {
			t.Errorf("env_passthrough mode leaked forbidden/unlisted host env %s", dropped)
		}
	}
	if ptOut["ALLOWED_CUSTOM_URL"] != "https://internal.local" {
		t.Errorf("env_passthrough did not pass allowlisted var: %+v", ptOut)
	}
	if ptOut["STATIC_MANIFEST_ENV"] != "yes" || ptOut["HOME"] != "/home/tester" {
		t.Errorf("env_passthrough lost essential or static env: %+v", ptOut)
	}
}

// --- End-to-end subprocess helper for agent.json quirks & host env isolation ---

const (
	mockRegACPEnvFlag     = "DOROTHY_TEST_MOCK_REG_ACP"
	mockRegACPEnvAuditOut = "DOROTHY_TEST_MOCK_REG_AUDIT"
)

type mockRegistryAudit struct {
	ChildEnv   map[string]string `json:"child_env"`
	ModesSet   []string          `json:"modes_set"`
	ConfigsSet map[string]string `json:"configs_set"`
}

func TestHelperMockRegistryACPAgent(t *testing.T) {
	if os.Getenv(mockRegACPEnvFlag) != "1" {
		return
	}
	auditPath := os.Getenv(mockRegACPEnvAuditOut)
	var mu sync.Mutex
	audit := mockRegistryAudit{
		ChildEnv:   make(map[string]string),
		ConfigsSet: make(map[string]string),
	}
	for _, k := range []string{
		"OPENAI_API_KEY",
		"DSH_HOST_SECRET",
		"QUIRKY_HOST_ENDPOINT",
		"QUIRKY_UNLISTED_HOST",
		"QUIRKY_STATIC",
		"DOROTHY_LOGIN_PROFILE",
	} {
		if v, ok := os.LookupEnv(k); ok {
			audit.ChildEnv[k] = v
		}
	}
	flush := func() {
		if auditPath == "" {
			return
		}
		mu.Lock()
		raw, _ := json.MarshalIndent(audit, "", "  ")
		mu.Unlock()
		_ = os.WriteFile(auditPath, raw, 0o644)
	}
	flush()

	handler := func(ctx context.Context, method string, params json.RawMessage) (any, *acp.RequestError) {
		switch method {
		case acp.AgentMethodInitialize:
			return acp.InitializeResponse{
				ProtocolVersion: acp.ProtocolVersionNumber,
				AgentInfo:       &acp.Implementation{Name: "quirky-ext-agent", Version: "0.1.0"},
			}, nil

		case acp.AgentMethodSessionNew:
			// Deliberately omit Category so only Dorothy's declarative model_option_id & effort_opt_id match!
			modelOpts := acp.SessionConfigSelectOptionsUngrouped{
				{Value: "ext-base", Name: "Ext Base"},
				{Value: "ext-pro", Name: "Ext Pro"},
			}
			effortOpts := acp.SessionConfigSelectOptionsUngrouped{
				{Value: "low", Name: "Low"},
				{Value: "high", Name: "High"},
				{Value: "max", Name: "Max"},
			}
			return sessionSetupPayload{
				SessionId: "quirky-sess-1",
				ConfigOptions: []acp.SessionConfigOption{
					{
						Select: &acp.SessionConfigOptionSelect{
							Id:           "vendor_model_slot",
							Name:         "Vendor Model",
							Type:         "select",
							CurrentValue: "ext-base",
							Options:      acp.SessionConfigSelectOptions{Ungrouped: &modelOpts},
						},
					},
					{
						Select: &acp.SessionConfigOptionSelect{
							Id:           "vendor_thinking_slot",
							Name:         "Vendor Thinking",
							Type:         "select",
							CurrentValue: "low",
							Options:      acp.SessionConfigSelectOptions{Ungrouped: &effortOpts},
						},
					},
				},
				Modes: &acp.SessionModeState{
					CurrentModeId: "ask",
					AvailableModes: []acp.SessionMode{
						{Id: "ask", Name: "Ask"},
						{Id: "yolo", Name: "Yolo"},
						{Id: "super-auto", Name: "Super Auto"},
					},
				},
			}, nil

		case acp.AgentMethodSessionSetMode:
			var req acp.SetSessionModeRequest
			_ = json.Unmarshal(params, &req)
			mu.Lock()
			audit.ModesSet = append(audit.ModesSet, string(req.ModeId))
			mu.Unlock()
			flush()
			return acp.SetSessionModeResponse{}, nil

		case acp.AgentMethodSessionSetConfigOption:
			var req acp.SetSessionConfigOptionRequest
			_ = json.Unmarshal(params, &req)
			if req.ValueId != nil {
				mu.Lock()
				audit.ConfigsSet[string(req.ValueId.ConfigId)] = string(req.ValueId.Value)
				mu.Unlock()
				flush()
			}
			return acp.SetSessionConfigOptionResponse{}, nil

		case acp.AgentMethodSessionClose:
			return acp.CloseSessionResponse{}, nil

		default:
			return nil, acp.NewMethodNotFound(method)
		}
	}

	conn := acp.NewConnection(handler, os.Stdout, os.Stdin)
	conn.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	<-conn.Done()
	flush()
	os.Exit(0)
}

func TestRegistryEndToEndClientQuirksAndEnvIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dataDir := t.TempDir()
	agentsDir := model.AgentsDir(dataDir)
	auditPath := filepath.Join(t.TempDir(), "reg-audit.json")
	profileDir := filepath.Join(t.TempDir(), "login-profile-1")

	manifestObj := map[string]any{
		"$schema":              "https://cdn.agentclientprotocol.com/registry/v1/latest/agent.schema.json",
		"id":                   "quirky-ext",
		"name":                 "Quirky External Agent",
		"command":              os.Args[0],
		"args":                 []string{"-test.run=^TestHelperMockRegistryACPAgent$"},
		"auto_mode_id":         "super-auto",
		"preferred_auto_modes": []string{"super-auto", "yolo"},
		"model_option_id":      "vendor_model_slot",
		"effort_opt_id":        "vendor_thinking_slot",
		"env": map[string]string{
			mockRegACPEnvFlag:       "1",
			mockRegACPEnvAuditOut:   auditPath,
			"QUIRKY_STATIC":         "from-manifest",
			"DOROTHY_LOGIN_PROFILE": profileDir,
		},
		"env_passthrough": []string{"QUIRKY_HOST_ENDPOINT"},
	}
	rawManifest, err := json.MarshalIndent(manifestObj, "", "  ")
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	writeTestManifest(t, agentsDir, "quirky-ext.json", string(rawManifest))

	t.Setenv("OPENAI_API_KEY", "host-openai-secret")
	t.Setenv("DSH_HOST_SECRET", "host-dsh-secret")
	t.Setenv("QUIRKY_HOST_ENDPOINT", "https://local-endpoint.test")
	t.Setenv("QUIRKY_UNLISTED_HOST", "unlisted-host-val")

	// 1. DiscoverAgentsInDir finds our agent.json and marks it installed.
	discovered, regErrs := DiscoverAgentsInDir(agentsDir, nil)
	if len(regErrs) != 0 {
		t.Fatalf("unexpected registry errors: %+v", regErrs)
	}
	var found bool
	for _, ag := range discovered {
		if ag.ID == "quirky-ext" {
			found = true
			if !ag.Installed || ag.BinaryPath == "" {
				t.Fatalf("quirky-ext not discovered as installed: %+v", ag)
			}
		}
	}
	if !found {
		t.Fatalf("quirky-ext not present in DiscoverAgentsInDir")
	}

	// 2. ProbeAgent parses models & efforts using custom model_option_id and effort_opt_id quirks!
	probeRes, err := ProbeAgent(ctx, StartOptions{
		Config:    model.HarnessConfig{Kind: "quirky-ext"},
		AgentsDir: agentsDir,
	})
	if err != nil {
		t.Fatalf("ProbeAgent(quirky-ext): %v", err)
	}
	if probeRes.ModelOptionID != "vendor_model_slot" || probeRes.EffortOptID != "vendor_thinking_slot" {
		t.Fatalf("probe option IDs = %q / %q", probeRes.ModelOptionID, probeRes.EffortOptID)
	}
	if len(probeRes.Models) != 3 || probeRes.Models[1].ID != "ext-base" || probeRes.Models[2].ID != "ext-pro" {
		t.Fatalf("probe models = %+v", probeRes.Models)
	}
	if !reflect.DeepEqual(probeRes.Efforts, []string{"low", "high", "max"}) {
		t.Fatalf("probe efforts = %v", probeRes.Efforts)
	}
	if !strings.HasPrefix(probeRes.LoginEnvFingerprint, "env:") {
		t.Fatalf("missing LoginEnvFingerprint in ProbeResult: %q", probeRes.LoginEnvFingerprint)
	}

	// 3. Client.Start + NewSession + SetEffort applies custom AutoModeID, ModelOptionID, EffortOptID & env isolation!
	client := NewClient()
	if err := client.Start(ctx, StartOptions{
		CWD:       t.TempDir(),
		Config:    model.HarnessConfig{Kind: "quirky-ext"},
		AgentsDir: agentsDir,
	}); err != nil {
		t.Fatalf("Client.Start(quirky-ext): %v", err)
	}
	sid, err := client.NewSession(ctx, "", "ext-pro", "high")
	if err != nil {
		_ = client.Close()
		t.Fatalf("NewSession(quirky-ext): %v", err)
	}
	if gotModel := client.SessionMetadata().CurrentModel; gotModel != "ext-pro" {
		_ = client.Close()
		t.Fatalf("CurrentModel after NewSession = %q, want ext-pro", gotModel)
	}
	if err := client.SetEffort(ctx, sid, "max"); err != nil {
		_ = client.Close()
		t.Fatalf("SetEffort(quirky-ext): %v", err)
	}
	_ = client.Close()

	rawAudit, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	var audit mockRegistryAudit
	if err := json.Unmarshal(rawAudit, &audit); err != nil {
		t.Fatalf("unmarshal audit: %v", err)
	}

	// Verify host credential stripping & controlled env_passthrough.
	if _, leaked := audit.ChildEnv["OPENAI_API_KEY"]; leaked {
		t.Fatalf("OPENAI_API_KEY leaked into external agent.json child process")
	}
	if _, leaked := audit.ChildEnv["DSH_HOST_SECRET"]; leaked {
		t.Fatalf("DSH_HOST_SECRET leaked into external agent.json child process")
	}
	if _, leaked := audit.ChildEnv["QUIRKY_UNLISTED_HOST"]; leaked {
		t.Fatalf("QUIRKY_UNLISTED_HOST leaked despite env_passthrough allowlist")
	}
	if audit.ChildEnv["QUIRKY_HOST_ENDPOINT"] != "https://local-endpoint.test" {
		t.Fatalf("QUIRKY_HOST_ENDPOINT missing in child env: %+v", audit.ChildEnv)
	}
	if audit.ChildEnv["QUIRKY_STATIC"] != "from-manifest" || audit.ChildEnv["DOROTHY_LOGIN_PROFILE"] != profileDir {
		t.Fatalf("manifest static env missing in child env: %+v", audit.ChildEnv)
	}

	// Verify custom AutoModeID, ModelOptionID, and EffortOptID were applied on the wire.
	if len(audit.ModesSet) == 0 || audit.ModesSet[len(audit.ModesSet)-1] != "super-auto" {
		t.Fatalf("ModesSet = %v, want super-auto", audit.ModesSet)
	}
	if audit.ConfigsSet["vendor_model_slot"] != "ext-pro" {
		t.Fatalf("ConfigsSet[vendor_model_slot] = %q, want ext-pro", audit.ConfigsSet["vendor_model_slot"])
	}
	if audit.ConfigsSet["vendor_thinking_slot"] != "max" {
		t.Fatalf("ConfigsSet[vendor_thinking_slot] = %q, want max", audit.ConfigsSet["vendor_thinking_slot"])
	}
}
