package acpclient

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"dorothy/internal/model"
)

func TestBuiltinCatalogAndLookup(t *testing.T) {
	cat := BuiltinCatalog()
	if len(cat) != 23 {
		t.Fatalf("BuiltinCatalog length = %d, want 23", len(cat))
	}

	wantCmds := map[model.HarnessKind][]string{
		model.HarnessClaude:    {"claude-agent-acp"},
		model.HarnessCodex:     {"codex-acp"},
		model.HarnessOpenCode:  {"opencode", "acp"},
		model.HarnessGemini:    {"gemini", "--acp"},
		model.HarnessKimi:      {"kimi", "acp"},
		model.HarnessAgy:       {"agy", "acp"},
		model.HarnessCursor:    {"cursor-agent", "acp"},
		model.HarnessCopilot:   {"copilot", "--acp"},
		model.HarnessDevin:     {"devin", "acp"},
		model.HarnessQwen:      {"qwen", "--acp"},
		model.HarnessCline:     {"cline", "--acp"},
		model.HarnessKilo:      {"kilo", "acp"},
		model.HarnessGoose:     {"goose", "acp"},
		model.HarnessGrok:      {"grok", "agent", "stdio"},
		model.HarnessMiniMax:   {"mcode", "acp"},
		model.HarnessGLM:       {"glm", "acp"},
		model.HarnessKiro:      {"kiro-cli", "acp"},
		model.HarnessAuggie:    {"auggie", "--acp"},
		model.HarnessVibe:      {"vibe-acp"},
		model.HarnessJunie:     {"junie", "--acp"},
		model.HarnessIFlow:     {"iflow", "--acp"},
		model.HarnessCodeBuddy: {"codebuddy", "--acp"},
		model.HarnessQoder:     {"qodercli", "--acp"},
	}

	for id, wantArgv := range wantCmds {
		spec, ok := LookupCatalogAgent(id)
		if !ok {
			t.Fatalf("LookupCatalogAgent(%q) not found", id)
		}
		if !reflect.DeepEqual(spec.Command, wantArgv) {
			t.Errorf("catalog[%q].Command = %v, want %v", id, spec.Command, wantArgv)
		}
	}

	// Verify Cline default env and Kilo fallback.
	clineProfile, err := ResolveProfile(model.HarnessConfig{Kind: model.HarnessCline})
	if err != nil {
		t.Fatalf("ResolveProfile(cline): %v", err)
	}
	envOut, err := clineProfile.PrepareWorkspace(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("PrepareWorkspace(cline): %v", err)
	}
	if envOut["CLINE_SESSION_BACKEND_MODE"] != "local" {
		t.Fatalf("CLINE_SESSION_BACKEND_MODE = %q, want local", envOut["CLINE_SESSION_BACKEND_MODE"])
	}

	kiloSpec, _ := LookupCatalogAgent(model.HarnessKilo)
	if len(kiloSpec.Fallbacks) == 0 || !reflect.DeepEqual(kiloSpec.Fallbacks[0], []string{"kilocode", "acp"}) {
		t.Fatalf("unexpected kilo fallbacks: %v", kiloSpec.Fallbacks)
	}

	// Verify named custom agent resolution.
	customAgents := []model.CustomAgentConfig{
		{
			ID:      "my-bot",
			Name:    "My Bot",
			Command: "/opt/my-bot",
			Args:    []string{"--acp"},
			Env:     map[string]string{"BOT_MODE": "fast", "OVERRIDE_ME": "old"},
		},
	}
	customProfile, err := ResolveProfileWithCustom(model.HarnessConfig{
		Kind:     "my-bot",
		ExtraEnv: map[string]string{"OVERRIDE_ME": "new"},
	}, customAgents)
	if err != nil {
		t.Fatalf("ResolveProfileWithCustom(my-bot): %v", err)
	}
	if !reflect.DeepEqual(customProfile.Command, []string{"/opt/my-bot", "--acp"}) {
		t.Fatalf("custom command = %v", customProfile.Command)
	}
	cEnv, err := customProfile.PrepareWorkspace(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("PrepareWorkspace(my-bot): %v", err)
	}
	if cEnv["BOT_MODE"] != "fast" || cEnv["OVERRIDE_ME"] != "new" {
		t.Fatalf("unexpected custom env: %+v", cEnv)
	}
}

func TestDiscoverAgentsImplicitDefaultAndFallbacks(t *testing.T) {
	fakeBins := map[string]string{
		"claude-code-acp": `C:\npm\claude-code-acp.cmd`,
		"kilocode":        `C:\npm\kilocode.cmd`,
		"my-cli":          `/usr/local/bin/my-cli`,
	}
	finder := func(name string) (string, bool) {
		p, ok := fakeBins[name]
		return p, ok
	}

	agents := discoverAgentsWithFinder([]model.CustomAgentConfig{
		{ID: "my-custom", Name: "My Custom", Command: "my-cli", Args: []string{"acp"}},
	}, finder)

	if len(agents) != 24 {
		t.Fatalf("expected 23 built-in + 1 custom = 24 agents, got %d", len(agents))
	}

	byID := make(map[string]model.DiscoveredAgent, len(agents))
	for _, a := range agents {
		byID[a.ID] = a
		if len(a.Models) == 0 || a.Models[0].ID != DefaultModelID || a.Models[0].Name != "CLI 默认" {
			t.Errorf("agent %q missing implicit default model option: %+v", a.ID, a.Models)
		}
	}

	claude := byID["claude"]
	if !claude.Installed || claude.Command != "claude-code-acp" || claude.BinaryPath != `C:\npm\claude-code-acp.cmd` {
		t.Fatalf("claude fallback discovery mismatch: %+v", claude)
	}

	kilo := byID["kilo"]
	if !kilo.Installed || kilo.Command != "kilocode" || !reflect.DeepEqual(kilo.Args, []string{"acp"}) {
		t.Fatalf("kilo fallback discovery mismatch: %+v", kilo)
	}

	gemini := byID["gemini"]
	if gemini.Installed || gemini.Command != "gemini" || !reflect.DeepEqual(gemini.Args, []string{"--acp"}) {
		t.Fatalf("gemini uninstalled discovery mismatch: %+v", gemini)
	}

	custom := byID["my-custom"]
	if !custom.Custom || !custom.Installed || custom.BinaryPath != "/usr/local/bin/my-cli" {
		t.Fatalf("custom agent discovery mismatch: %+v", custom)
	}
}

func TestValidateCustomAgent(t *testing.T) {
	got, err := ValidateCustomAgent(model.CustomAgentConfig{
		Name:    "  My ACP Tool  ",
		Command: "my-acp",
		Args:    []string{" --acp ", ""},
	})
	if err != nil {
		t.Fatalf("ValidateCustomAgent valid: %v", err)
	}
	if got.ID != "my-acp-tool" || got.Name != "My ACP Tool" || !reflect.DeepEqual(got.Args, []string{"--acp"}) {
		t.Fatalf("unexpected validated custom agent: %+v", got)
	}

	if _, err := ValidateCustomAgent(model.CustomAgentConfig{Name: "", Command: "foo"}); err == nil {
		t.Fatalf("expected error for empty name")
	}
	if _, err := ValidateCustomAgent(model.CustomAgentConfig{Name: "Bad", Command: "foo bar"}); err == nil {
		t.Fatalf("expected error for command with spaces")
	}
	if _, err := ValidateCustomAgent(model.CustomAgentConfig{Name: "Bad", Command: "foo", Args: []string{"a\nb"}}); err == nil {
		t.Fatalf("expected error for arg with newline")
	}
}

func TestUnwrapWindowsCmdShims(t *testing.T) {
	npmShim := `@ECHO off
GOTO start
:find_dp0
SET dp0=%~dp0
EXIT /b
:start
SETLOCAL
CALL :find_dp0

IF EXIST "%dp0%\node.exe" (
  SET "_prog=%dp0%\node.exe"
) ELSE (
  SET "_prog=node"
  SET PATHEXT=%PATHEXT:;.JS;=;%
)

endLocal & goto #_undefined_# 2>NUL || title %COMSPEC% & "%_prog%"  "%dp0%\node_modules\@agentclientprotocol\claude-agent-acp\dist\index.js" %*
`
	pnpmShim := `@SETLOCAL
@SET PATHEXT=%PATHEXT:;.JS;=;%
@"%~dp0\node.exe" "%~dp0\global\5\node_modules\.bin\..\opencode\cli.js" %*
`
	psWrapperShim := `@echo off
set "SCRIPT_DIR=%~dp0"
%SystemRoot%\System32\WindowsPowerShell\v1.0\powershell.exe -NoProfile -File "%SCRIPT_DIR%\cursor-agent.ps1" %*
`
	exeWrapperShim := `@echo off
"%~dp0\bin\native-agent.exe" %*
`

	files := map[string]string{
		`C:\Users\me\AppData\Roaming\npm\claude-agent-acp.cmd`: npmShim,
		`C:\pnpm\opencode.cmd`:                                 pnpmShim,
		`C:\cursor\cursor-agent.cmd`:                           psWrapperShim,
		`C:\native\agent.cmd`:                                  exeWrapperShim,
	}
	existing := map[string]bool{
		`C:\Users\me\AppData\Roaming\npm\node_modules\@agentclientprotocol\claude-agent-acp\dist\index.js`: true,
		`C:\pnpm\node.exe`:                        true,
		`C:\pnpm\global\5\node_modules\opencode\cli.js`: true,
		`C:\native\bin\native-agent.exe`:          true,
	}

	readFile := func(p string) ([]byte, error) {
		if s, ok := files[p]; ok {
			return []byte(s), nil
		}
		return nil, os.ErrNotExist
	}
	exists := func(p string) bool {
		return existing[p]
	}
	finder := func(name string) (string, bool) {
		if strings.EqualFold(name, "node") {
			return `C:\Program Files\nodejs\node.exe`, true
		}
		return "", false
	}

	// 1. npm shim unwraps to node.exe + index.js + original args.
	exe, args := unwrapLaunchCommandForOS("windows", `C:\Users\me\AppData\Roaming\npm\claude-agent-acp.cmd`, []string{"--stdio"}, readFile, exists, finder)
	if exe != `C:\Program Files\nodejs\node.exe` {
		t.Fatalf("npm shim exe = %q, want node.exe", exe)
	}
	wantArgs := []string{
		`C:\Users\me\AppData\Roaming\npm\node_modules\@agentclientprotocol\claude-agent-acp\dist\index.js`,
		"--stdio",
	}
	if !reflect.DeepEqual(args, wantArgs) {
		t.Fatalf("npm shim args = %v, want %v", args, wantArgs)
	}

	// 2. pnpm shim with adjacent node.exe unwraps directly.
	exe, args = unwrapLaunchCommandForOS("windows", `C:\pnpm\opencode.cmd`, []string{"acp"}, readFile, exists, finder)
	if exe != `C:\pnpm\node.exe` {
		t.Fatalf("pnpm shim exe = %q, want C:\\pnpm\\node.exe", exe)
	}
	if !reflect.DeepEqual(args, []string{`C:\pnpm\global\5\node_modules\opencode\cli.js`, "acp"}) {
		t.Fatalf("pnpm shim args = %v", args)
	}

	// 3. Direct .exe wrapper unwraps to .exe without prepending script.
	exe, args = unwrapLaunchCommandForOS("windows", `C:\native\agent.cmd`, []string{"--acp"}, readFile, exists, finder)
	if exe != `C:\native\bin\native-agent.exe` || !reflect.DeepEqual(args, []string{"--acp"}) {
		t.Fatalf("exe wrapper = (%q, %v)", exe, args)
	}

	// 4. PowerShell batch wrapper with %SCRIPT_DIR% stays untouched.
	exe, args = unwrapLaunchCommandForOS("windows", `C:\cursor\cursor-agent.cmd`, []string{"acp"}, readFile, exists, finder)
	if exe != `C:\cursor\cursor-agent.cmd` || !reflect.DeepEqual(args, []string{"acp"}) {
		t.Fatalf("ps wrapper should not unwrap, got (%q, %v)", exe, args)
	}

	// 5. Non-Windows OS leaves .cmd path untouched.
	exe, args = unwrapLaunchCommandForOS("linux", `/tmp/foo.cmd`, []string{"acp"}, readFile, exists, finder)
	if exe != `/tmp/foo.cmd` || !reflect.DeepEqual(args, []string{"acp"}) {
		t.Fatalf("linux should not unwrap, got (%q, %v)", exe, args)
	}
}

func TestSanitizeChildEnvAndLoopbackNoProxy(t *testing.T) {
	base := []string{
		"PATH=/usr/bin:/bin",
		"OPENAI_API_KEY=host-openai-secret",
		"ANTHROPIC_API_KEY=host-anthropic-secret",
		"GEMINI_API_KEY=host-gemini-secret",
		"DS_BOT_SECRET=host-dsbot",
		"KEEP_ME=ok",
		"NO_PROXY=internal.corp,localhost",
	}

	// Case 1: Host keys scrubbed, explicit ExtraEnv preserved, POSIX gets both NO_PROXY and no_proxy.
	outPosix := SanitizeChildEnv(base, map[string]string{
		"GEMINI_API_KEY": "explicit-gemini",
		"DORO_ADDR":      "http://127.0.0.1:9999",
	}, "/opt/doro/bin", []string{"/opt/homebrew/bin"}, ":", false)

	envMap := envSliceToMap(outPosix)
	if _, leaked := envMap["OPENAI_API_KEY"]; leaked {
		t.Fatalf("OPENAI_API_KEY leaked into child env")
	}
	if _, leaked := envMap["ANTHROPIC_API_KEY"]; leaked {
		t.Fatalf("ANTHROPIC_API_KEY leaked into child env")
	}
	if _, leaked := envMap["DS_BOT_SECRET"]; leaked {
		t.Fatalf("DS_BOT_SECRET leaked into child env")
	}
	if envMap["GEMINI_API_KEY"] != "explicit-gemini" {
		t.Fatalf("explicit GEMINI_API_KEY not preserved: %q", envMap["GEMINI_API_KEY"])
	}
	if envMap["KEEP_ME"] != "ok" || envMap["DORO_ADDR"] != "http://127.0.0.1:9999" {
		t.Fatalf("expected KEEP_ME and DORO_ADDR preserved: %+v", envMap)
	}
	wantNoProxy := "internal.corp,localhost,127.0.0.1,::1,[::1]"
	if envMap["NO_PROXY"] != wantNoProxy || envMap["no_proxy"] != wantNoProxy {
		t.Fatalf("POSIX NO_PROXY=%q no_proxy=%q, want %q", envMap["NO_PROXY"], envMap["no_proxy"], wantNoProxy)
	}
	if envMap["PATH"] != "/opt/doro/bin:/usr/bin:/bin:/opt/homebrew/bin" {
		t.Fatalf("PATH = %q", envMap["PATH"])
	}

	// Case 2: Gateway ANTHROPIC_AUTH_TOKEN scrubs even an explicitly passed ANTHROPIC_API_KEY.
	outGateway := SanitizeChildEnv(base, map[string]string{
		"ANTHROPIC_AUTH_TOKEN": "gw-token",
		"ANTHROPIC_API_KEY":    "should-be-scrubbed",
	}, "", nil, ";", true)
	gwMap := envSliceToMap(outGateway)
	if gwMap["ANTHROPIC_AUTH_TOKEN"] != "gw-token" {
		t.Fatalf("ANTHROPIC_AUTH_TOKEN missing")
	}
	if _, ok := gwMap["ANTHROPIC_API_KEY"]; ok {
		t.Fatalf("ANTHROPIC_API_KEY must be scrubbed when ANTHROPIC_AUTH_TOKEN is present")
	}
	if _, hasLower := gwMap["no_proxy"]; hasLower {
		t.Fatalf("Windows child env should collapse into single NO_PROXY key, got %+v", gwMap)
	}
	if gwMap["NO_PROXY"] != wantNoProxy {
		t.Fatalf("Windows NO_PROXY = %q, want %q", gwMap["NO_PROXY"], wantNoProxy)
	}

	// Case 3: Wildcard NO_PROXY=* survives untouched.
	outWild := EnsureLoopbackNoProxy([]string{"NO_PROXY=*"}, false)
	wildMap := envSliceToMap(outWild)
	if wildMap["NO_PROXY"] != "*" || wildMap["no_proxy"] != "*" {
		t.Fatalf("wildcard NO_PROXY altered: %+v", wildMap)
	}
}

func TestNormalizeEffortsAndParseSessionMetadata(t *testing.T) {
	gotEfforts := NormalizeEfforts([]string{"xhigh", "custom2", "high", "low", "OFF", "medium", "max", "minimal", "none", "low", "custom1"})
	wantEfforts := []string{"OFF", "none", "minimal", "low", "medium", "high", "xhigh", "max", "custom2", "custom1"}
	if !reflect.DeepEqual(gotEfforts, wantEfforts) {
		t.Fatalf("NormalizeEfforts = %v, want %v", gotEfforts, wantEfforts)
	}

	catModel := acp.SessionConfigOptionCategory("model")
	catThought := acp.SessionConfigOptionCategory("thought_level")
	catMode := acp.SessionConfigOptionCategory("mode")
	descFast := "Fast default model"

	opusMeta, err := acp.NewMeta(map[string]any{"reasoningEfforts": []string{"max", "low"}})
	if err != nil {
		t.Fatalf("acp.NewMeta: %v", err)
	}
	groupedModels := acp.SessionConfigSelectOptionsGrouped{
		{
			Group: "anthropic",
			Name:  "Anthropic",
			Options: []acp.SessionConfigSelectOption{
				{Value: "claude-sonnet-4", Name: "Claude Sonnet 4", Description: &descFast},
				{Value: "claude-opus-4", Name: "Claude Opus 4", Meta: opusMeta},
			},
		},
	}
	ungroupedEfforts := acp.SessionConfigSelectOptionsUngrouped{
		{Value: "high", Name: "High"},
		{Value: "low", Name: "Low"},
		{Value: "medium", Name: "Medium"},
	}
	ungroupedModes := acp.SessionConfigSelectOptionsUngrouped{
		{Value: "default", Name: "Default"},
		{Value: "auto", Name: "Auto"},
	}

	configOpts := []acp.SessionConfigOption{
		{
			Select: &acp.SessionConfigOptionSelect{
				Id:           "selected_model",
				Name:         "Model",
				Category:     &catModel,
				CurrentValue: "claude-sonnet-4",
				Options:      acp.SessionConfigSelectOptions{Grouped: &groupedModels},
			},
		},
		{
			Select: &acp.SessionConfigOptionSelect{
				Id:           "reasoning_effort",
				Name:         "Effort",
				Category:     &catThought,
				CurrentValue: "medium",
				Options:      acp.SessionConfigSelectOptions{Ungrouped: &ungroupedEfforts},
			},
		},
		{
			Select: &acp.SessionConfigOptionSelect{
				Id:           "session_mode",
				Name:         "Mode",
				Category:     &catMode,
				CurrentValue: "default",
				Options:      acp.SessionConfigSelectOptions{Ungrouped: &ungroupedModes},
			},
		},
	}

	modes := &acp.SessionModeState{
		CurrentModeId: "default",
		AvailableModes: []acp.SessionMode{
			{Id: "default", Name: "Default"},
			{Id: "accept-edits", Name: "Accept Edits"},
			{Id: "auto", Name: "Auto"},
		},
	}

	meta := parseSessionMetadata(configOpts, modes, nil)
	if meta.ModelOptionID != "selected_model" || meta.CurrentModel != "claude-sonnet-4" {
		t.Fatalf("unexpected model meta: %+v", meta)
	}
	if meta.EffortOptID != "reasoning_effort" || meta.CurrentEffort != "medium" {
		t.Fatalf("unexpected effort meta: %+v", meta)
	}
	if !reflect.DeepEqual(meta.Efforts, []string{"low", "medium", "high"}) {
		t.Fatalf("meta.Efforts = %v, want [low medium high]", meta.Efforts)
	}
	if len(meta.Models) != 2 {
		t.Fatalf("len(meta.Models) = %d, want 2", len(meta.Models))
	}
	if meta.Models[0].Description != descFast || !reflect.DeepEqual(meta.Models[0].Efforts, []string{"low", "medium", "high"}) {
		t.Fatalf("model[0] = %+v", meta.Models[0])
	}
	if !reflect.DeepEqual(meta.Models[1].Efforts, []string{"low", "max"}) {
		t.Fatalf("model[1] per-model efforts = %v, want [low max]", meta.Models[1].Efforts)
	}
	if !reflect.DeepEqual(meta.Modes, []string{"default", "auto", "accept-edits"}) {
		t.Fatalf("meta.Modes = %v", meta.Modes)
	}

	// Dynamic auto-approve mode matching.
	if got := SelectAutoApproveMode([]string{"ask", "yolo"}, nil, ""); got != "yolo" {
		t.Fatalf("SelectAutoApproveMode(yolo) = %q, want yolo", got)
	}
	if got := SelectAutoApproveMode([]string{"default", "accept-edits", "auto"}, []string{"auto", "accept-edits"}, ""); got != "auto" {
		t.Fatalf("SelectAutoApproveMode(agy preferred) = %q, want auto", got)
	}
	if got := SelectAutoApproveMode([]string{"ask", "plan"}, nil, "bypassPermissions"); got != "" {
		t.Fatalf("SelectAutoApproveMode(no match) = %q, want empty", got)
	}
	if got := SelectAutoApproveMode(nil, nil, "bypassPermissions"); got != "bypassPermissions" {
		t.Fatalf("SelectAutoApproveMode(empty advertised) = %q, want fallback", got)
	}
}

// --- Real stdio mock ACP subprocess test for ProbeAgent, dynamic options, and legacy session/set_model ---

const (
	mockRichACPEnvFlag     = "DOROTHY_TEST_MOCK_RICH_ACP"
	mockRichACPEnvLegacy   = "DOROTHY_TEST_MOCK_RICH_LEGACY"
	mockRichACPEnvAuditOut = "DOROTHY_TEST_MOCK_RICH_AUDIT"
)

type mockRichAudit struct {
	ModesSet        []string          `json:"modes_set"`
	ConfigsSet      map[string]string `json:"configs_set"`
	LegacyModelsSet []string          `json:"legacy_models_set"`
	CloseCalls      int               `json:"close_calls"`
}

func TestHelperMockRichACPAgent(t *testing.T) {
	if os.Getenv(mockRichACPEnvFlag) != "1" {
		return
	}

	legacyMode := os.Getenv(mockRichACPEnvLegacy) == "1"
	auditFile := os.Getenv(mockRichACPEnvAuditOut)

	var mu sync.Mutex
	audit := mockRichAudit{ConfigsSet: make(map[string]string)}
	flush := func() {
		if auditFile == "" {
			return
		}
		mu.Lock()
		b, err := json.Marshal(audit)
		mu.Unlock()
		if err == nil {
			_ = os.WriteFile(auditFile, b, 0o644)
		}
	}

	var conn *acp.Connection
	handler := func(ctx context.Context, method string, params json.RawMessage) (any, *acp.RequestError) {
		switch method {
		case acp.AgentMethodInitialize:
			return acp.InitializeResponse{
				ProtocolVersion: acp.ProtocolVersionNumber,
				AgentInfo:       &acp.Implementation{Name: "rich-mock-agent", Version: "2.0.0"},
			}, nil

		case acp.AgentMethodSessionNew:
			if legacyMode {
				return map[string]any{
					"sessionId": "sess-legacy-1",
					"modes": map[string]any{
						"currentModeId": "default",
						"availableModes": []map[string]any{
							{"id": "default", "name": "Default"},
							{"id": "yolo", "name": "YOLO"},
						},
					},
					"models": map[string]any{
						"currentModelId": "legacy-pro",
						"availableModels": []map[string]any{
							{"modelId": "legacy-pro", "name": "Legacy Pro", "_meta": map[string]any{"reasoningEfforts": []string{"high", "low"}}},
							{"modelId": "legacy-flash", "name": "Legacy Flash"},
						},
					},
				}, nil
			}

			catModel := acp.SessionConfigOptionCategory("model")
			catThought := acp.SessionConfigOptionCategory("thought_level")
			modelOpts := acp.SessionConfigSelectOptionsUngrouped{
				{Value: "model-alpha", Name: "Model Alpha"},
				{Value: "model-beta", Name: "Model Beta"},
			}
			effortOpts := acp.SessionConfigSelectOptionsUngrouped{
				{Value: "xhigh", Name: "Extra High"},
				{Value: "low", Name: "Low"},
				{Value: "high", Name: "High"},
			}
			return acp.NewSessionResponse{
				SessionId: "sess-rich-1",
				Modes: &acp.SessionModeState{
					CurrentModeId: "ask",
					AvailableModes: []acp.SessionMode{
						{Id: "ask", Name: "Ask"},
						{Id: "full-auto", Name: "Full Auto"},
					},
				},
				ConfigOptions: []acp.SessionConfigOption{
					{
						Select: &acp.SessionConfigOptionSelect{
							Id:           "model_choice",
							Name:         "Model",
							Category:     &catModel,
							CurrentValue: "model-alpha",
							Options:      acp.SessionConfigSelectOptions{Ungrouped: &modelOpts},
						},
					},
					{
						Select: &acp.SessionConfigOptionSelect{
							Id:           "thinking_level",
							Name:         "Thinking",
							Category:     &catThought,
							CurrentValue: "high",
							Options:      acp.SessionConfigSelectOptions{Ungrouped: &effortOpts},
						},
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
			if conn != nil {
				_ = conn.SendNotification(ctx, acp.ClientMethodSessionUpdate, acp.SessionNotification{
					SessionId: req.SessionId,
					Update: acp.SessionUpdate{
						CurrentModeUpdate: &acp.SessionCurrentModeUpdate{
							SessionUpdate: "current_mode_update",
							CurrentModeId: req.ModeId,
						},
					},
				})
			}
			return acp.SetSessionModeResponse{}, nil

		case acp.AgentMethodSessionSetConfigOption:
			if legacyMode {
				return nil, acp.NewMethodNotFound(method)
			}
			var req acp.SetSessionConfigOptionRequest
			_ = json.Unmarshal(params, &req)
			if req.ValueId != nil {
				mu.Lock()
				audit.ConfigsSet[string(req.ValueId.ConfigId)] = string(req.ValueId.Value)
				mu.Unlock()
				flush()
			}
			return acp.SetSessionConfigOptionResponse{}, nil

		case "session/set_model":
			var req legacySetModelRequest
			_ = json.Unmarshal(params, &req)
			mu.Lock()
			audit.LegacyModelsSet = append(audit.LegacyModelsSet, req.ModelId)
			mu.Unlock()
			flush()
			return map[string]any{}, nil

		case acp.AgentMethodSessionClose:
			mu.Lock()
			audit.CloseCalls++
			mu.Unlock()
			flush()
			return acp.CloseSessionResponse{}, nil

		default:
			return nil, acp.NewMethodNotFound(method)
		}
	}

	conn = acp.NewConnection(handler, os.Stdout, os.Stdin)
	conn.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	<-conn.Done()
	flush()
	os.Exit(0)
}

func TestProbeAgentAndDynamicConfigOptions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. Modern configOptions probe.
	auditFile := filepath.Join(t.TempDir(), "rich-audit.json")
	res, err := ProbeAgent(ctx, StartOptions{
		Config: model.HarnessConfig{
			Kind:    model.HarnessCustom,
			Command: []string{os.Args[0], "-test.run=^TestHelperMockRichACPAgent$"},
		},
		ExtraEnv: map[string]string{
			mockRichACPEnvFlag:     "1",
			mockRichACPEnvAuditOut: auditFile,
		},
	})
	if err != nil {
		t.Fatalf("ProbeAgent(modern): %v", err)
	}
	if res.Capabilities.AgentName != "rich-mock-agent" {
		t.Fatalf("AgentName = %q", res.Capabilities.AgentName)
	}
	if len(res.Models) != 3 || res.Models[0].ID != DefaultModelID || res.Models[1].ID != "model-alpha" || res.Models[2].ID != "model-beta" {
		t.Fatalf("probed models = %+v", res.Models)
	}
	if !reflect.DeepEqual(res.Efforts, []string{"low", "high", "xhigh"}) {
		t.Fatalf("probed efforts = %v, want [low high xhigh]", res.Efforts)
	}
	if res.CurrentModel != "model-alpha" || res.CurrentEffort != "high" {
		t.Fatalf("current model/effort = %q / %q", res.CurrentModel, res.CurrentEffort)
	}
	if !reflect.DeepEqual(res.Modes, []string{"ask", "full-auto"}) {
		t.Fatalf("probed modes = %v", res.Modes)
	}

	// Verify Client applies discovered option IDs, dynamic auto-approve mode, and skips "default".
	auditFile2 := filepath.Join(t.TempDir(), "rich-client-audit.json")
	client := NewClient()
	if err := client.Start(ctx, StartOptions{
		CWD: t.TempDir(),
		Config: model.HarnessConfig{
			Kind:    model.HarnessCustom,
			Command: []string{os.Args[0], "-test.run=^TestHelperMockRichACPAgent$"},
		},
		ExtraEnv: map[string]string{
			mockRichACPEnvFlag:     "1",
			mockRichACPEnvAuditOut: auditFile2,
		},
	}); err != nil {
		t.Fatalf("Client.Start(modern): %v", err)
	}

	if _, err := client.NewSession(ctx, "", "default", "low"); err != nil {
		t.Fatalf("NewSession(default): %v", err)
	}
	if _, err := client.NewSession(ctx, "", "model-beta", "xhigh"); err != nil {
		t.Fatalf("NewSession(model-beta): %v", err)
	}
	meta := client.SessionMetadata()
	if meta.CurrentMode != "full-auto" {
		t.Fatalf("expected CurrentModeUpdate to set full-auto, got %q", meta.CurrentMode)
	}
	_ = client.Close()

	rawAudit, err := os.ReadFile(auditFile2)
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	var audit mockRichAudit
	if err := json.Unmarshal(rawAudit, &audit); err != nil {
		t.Fatalf("unmarshal audit: %v", err)
	}
	if len(audit.ModesSet) != 2 || audit.ModesSet[0] != "full-auto" {
		t.Fatalf("expected dynamic auto-approve mode full-auto, got %v", audit.ModesSet)
	}
	if audit.ConfigsSet["model_choice"] != "model-beta" {
		t.Fatalf("expected discovered model_choice=model-beta, got %+v", audit.ConfigsSet)
	}
	if audit.ConfigsSet["thinking_level"] != "xhigh" {
		t.Fatalf("expected discovered thinking_level=xhigh, got %+v", audit.ConfigsSet)
	}

	// 2. Legacy ACP agent: discovers models.availableModels and falls back to session/set_model.
	legacyAuditFile := filepath.Join(t.TempDir(), "legacy-audit.json")
	legacyRes, err := ProbeAgent(ctx, StartOptions{
		Config: model.HarnessConfig{
			Kind:    model.HarnessCustom,
			Command: []string{os.Args[0], "-test.run=^TestHelperMockRichACPAgent$"},
		},
		ExtraEnv: map[string]string{
			mockRichACPEnvFlag:     "1",
			mockRichACPEnvLegacy:   "1",
			mockRichACPEnvAuditOut: legacyAuditFile,
		},
	})
	if err != nil {
		t.Fatalf("ProbeAgent(legacy): %v", err)
	}
	if len(legacyRes.Models) != 3 || legacyRes.Models[1].ID != "legacy-pro" || !reflect.DeepEqual(legacyRes.Models[1].Efforts, []string{"low", "high"}) {
		t.Fatalf("unexpected legacy probed models: %+v", legacyRes.Models)
	}

	legacyClient := NewClient()
	if err := legacyClient.Start(ctx, StartOptions{
		CWD: t.TempDir(),
		Config: model.HarnessConfig{
			Kind:    model.HarnessCustom,
			Command: []string{os.Args[0], "-test.run=^TestHelperMockRichACPAgent$"},
		},
		ExtraEnv: map[string]string{
			mockRichACPEnvFlag:     "1",
			mockRichACPEnvLegacy:   "1",
			mockRichACPEnvAuditOut: legacyAuditFile,
		},
	}); err != nil {
		t.Fatalf("Client.Start(legacy): %v", err)
	}
	if _, err := legacyClient.NewSession(ctx, "", "legacy-flash", ""); err != nil {
		t.Fatalf("NewSession(legacy): %v", err)
	}
	_ = legacyClient.Close()

	rawLegacy, err := os.ReadFile(legacyAuditFile)
	if err != nil {
		t.Fatalf("read legacy audit: %v", err)
	}
	var legacyAudit mockRichAudit
	if err := json.Unmarshal(rawLegacy, &legacyAudit); err != nil {
		t.Fatalf("unmarshal legacy audit: %v", err)
	}
	if !reflect.DeepEqual(legacyAudit.LegacyModelsSet, []string{"legacy-flash"}) {
		t.Fatalf("expected legacy session/set_model [legacy-flash], got %v", legacyAudit.LegacyModelsSet)
	}
	if len(legacyAudit.ModesSet) == 0 || legacyAudit.ModesSet[len(legacyAudit.ModesSet)-1] != "yolo" {
		t.Fatalf("expected dynamic auto-approve mode yolo, got %v", legacyAudit.ModesSet)
	}
}

func TestDiscoverAgentsLocalSmoke(t *testing.T) {
	agents := DiscoverAgents(nil)
	if len(agents) != 23 {
		t.Fatalf("DiscoverAgents(nil) len = %d, want 23", len(agents))
	}
	var installed []string
	for _, a := range agents {
		if len(a.Models) == 0 || a.Models[0].ID != DefaultModelID {
			t.Fatalf("agent %q missing default model option", a.ID)
		}
		if a.Installed {
			exe, args := UnwrapLaunchCommand(a.BinaryPath, a.Args)
			installed = append(installed, a.ID+" ("+a.BinaryPath+" -> "+exe+" "+strings.Join(args, " ")+")")
		}
	}
	t.Logf("installed local agents (%d): %s", len(installed), strings.Join(installed, "; "))
}

func TestComputeLoginEnvFingerprintIsolationAndSecretExclusion(t *testing.T) {
	// Two aliases with same binary & same profile dirs must produce identical fingerprints
	// even if unrelated secret vars differ (secrets are excluded from fingerprint input).
	fp1 := ComputeLoginEnvFingerprint("/usr/bin/agy", map[string]string{
		"HOME":            "/tmp/home-a",
		"ANTHROPIC_TOKEN": "secret-1",
	})
	fp2 := ComputeLoginEnvFingerprint("/usr/bin/agy", map[string]string{
		"HOME":            "/tmp/home-a",
		"ANTHROPIC_TOKEN": "secret-2",
	})
	if fp1 != fp2 || !strings.HasPrefix(fp1, "env:") {
		t.Fatalf("expected identical non-secret fingerprints for shared login aliases, got %q vs %q", fp1, fp2)
	}

	// Distinct login profile directory produces a distinct fingerprint.
	fp3 := ComputeLoginEnvFingerprint("/usr/bin/agy", map[string]string{
		"HOME":            "/tmp/home-a",
		"AGY_PROFILE_DIR": "/tmp/agy-profile-b",
	})
	if fp3 == fp1 {
		t.Fatalf("expected distinct fingerprint for isolated AGY_PROFILE_DIR, got %q", fp3)
	}
}
