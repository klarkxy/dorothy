package acpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"dorothy/internal/model"
)

func TestResolveProfileClaude(t *testing.T) {
	cwd := t.TempDir()

	// Seed an unrelated key to verify PrepareWorkspace preserves it while enforcing deny list.
	claudeDir := filepath.Join(cwd, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatalf("mkdir .claude: %v", err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.local.json"), []byte(`{"customFlag":true}`), 0o644); err != nil {
		t.Fatalf("seed settings.local.json: %v", err)
	}

	const secretToken = "sk-magpie-secret-test-value"
	cfg := model.HarnessConfig{
		Kind:         model.HarnessClaude,
		MagpieURL:    "http://127.0.0.1:3425/",
		MagpieKeyEnv: "MAGPIE_API_KEY",
		ExtraEnv: map[string]string{
			"CUSTOM_VAR": "1",
		},
	}

	profile, err := ResolveProfile(cfg)
	if err != nil {
		t.Fatalf("ResolveProfile(claude): %v", err)
	}
	if len(profile.Command) != 1 || profile.Command[0] != "claude-agent-acp" {
		t.Fatalf("unexpected default command: %v", profile.Command)
	}
	if len(profile.Fallbacks) != 1 || len(profile.Fallbacks[0]) != 1 || profile.Fallbacks[0][0] != "claude-code-acp" {
		t.Fatalf("unexpected fallbacks: %v", profile.Fallbacks)
	}
	if profile.AutoModeID != "bypassPermissions" {
		t.Fatalf("AutoModeID = %q, want bypassPermissions", profile.AutoModeID)
	}

	envOut, err := profile.PrepareWorkspace(cwd, map[string]string{
		"MAGPIE_API_KEY":    secretToken,
		"ANTHROPIC_API_KEY": "ambient-anthropic-key",
	})
	if err != nil {
		t.Fatalf("PrepareWorkspace(claude): %v", err)
	}

	if envOut["CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS"] != "0" {
		t.Fatalf("CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS = %q, want 0", envOut["CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS"])
	}
	if envOut["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:3425" {
		t.Fatalf("ANTHROPIC_BASE_URL = %q, want http://127.0.0.1:3425", envOut["ANTHROPIC_BASE_URL"])
	}
	if envOut["ANTHROPIC_AUTH_TOKEN"] != secretToken {
		t.Fatalf("ANTHROPIC_AUTH_TOKEN not forwarded to child env")
	}
	if v, ok := envOut["ANTHROPIC_API_KEY"]; !ok || v != "" {
		t.Fatalf("ANTHROPIC_API_KEY = (%q, %v), want (\"\", true) to avoid gateway conflict", v, ok)
	}
	if envOut["CUSTOM_VAR"] != "1" {
		t.Fatalf("CUSTOM_VAR = %q, want 1", envOut["CUSTOM_VAR"])
	}

	raw, err := os.ReadFile(filepath.Join(claudeDir, "settings.local.json"))
	if err != nil {
		t.Fatalf("read settings.local.json: %v", err)
	}
	if strings.Contains(string(raw), secretToken) {
		t.Fatalf("secret token leaked into settings.local.json")
	}

	var parsed struct {
		CustomFlag  bool `json:"customFlag"`
		Permissions struct {
			Deny []string `json:"deny"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal settings.local.json: %v", err)
	}
	if !parsed.CustomFlag {
		t.Fatalf("expected existing customFlag to be preserved")
	}
	denySet := make(map[string]bool, len(parsed.Permissions.Deny))
	for _, d := range parsed.Permissions.Deny {
		denySet[d] = true
	}
	for _, want := range DefaultClaudeDeniedTools {
		if !denySet[want] {
			t.Errorf("settings.local.json missing denied tool %q (got %v)", want, parsed.Permissions.Deny)
		}
	}

	// Verify ambient ANTHROPIC_BASE_URL alone also clears ANTHROPIC_API_KEY.
	profileAmbient, err := ResolveProfile(model.HarnessConfig{Kind: model.HarnessClaude})
	if err != nil {
		t.Fatalf("ResolveProfile(claude ambient): %v", err)
	}
	envAmbient, err := profileAmbient.PrepareWorkspace(cwd, map[string]string{
		"ANTHROPIC_BASE_URL": "https://gateway.example",
		"ANTHROPIC_API_KEY":  "should-be-cleared",
	})
	if err != nil {
		t.Fatalf("PrepareWorkspace(claude ambient): %v", err)
	}
	if v, ok := envAmbient["ANTHROPIC_API_KEY"]; !ok || v != "" {
		t.Fatalf("ambient gateway did not clear ANTHROPIC_API_KEY: (%q, %v)", v, ok)
	}
}

func TestResolveProfileCodex(t *testing.T) {
	cwd := t.TempDir()
	cfg := model.HarnessConfig{
		Kind:   model.HarnessCodex,
		Model:  "remote-magpie/group/deepseek-v4.1-flash",
		Effort: "low",
	}

	profile, err := ResolveProfile(cfg)
	if err != nil {
		t.Fatalf("ResolveProfile(codex): %v", err)
	}
	if len(profile.Command) != 1 || profile.Command[0] != "codex-acp" {
		t.Fatalf("unexpected codex command: %v", profile.Command)
	}
	if profile.AutoModeID != "agent-full-access" {
		t.Fatalf("AutoModeID = %q, want agent-full-access", profile.AutoModeID)
	}

	envOut, err := profile.PrepareWorkspace(cwd, map[string]string{
		"CODEX_CONFIG": `{"approval_policy":"never","features":{"multi_agent":true,"custom_feat":true}}`,
	})
	if err != nil {
		t.Fatalf("PrepareWorkspace(codex): %v", err)
	}
	if envOut["INITIAL_AGENT_MODE"] != "agent-full-access" {
		t.Fatalf("INITIAL_AGENT_MODE = %q, want agent-full-access", envOut["INITIAL_AGENT_MODE"])
	}

	var merged map[string]any
	if err := json.Unmarshal([]byte(envOut["CODEX_CONFIG"]), &merged); err != nil {
		t.Fatalf("unmarshal CODEX_CONFIG %q: %v", envOut["CODEX_CONFIG"], err)
	}
	if merged["approval_policy"] != "never" {
		t.Fatalf("existing CODEX_CONFIG key lost: %v", merged)
	}
	if merged["model"] != cfg.Model {
		t.Fatalf("CODEX_CONFIG.model = %v, want %q", merged["model"], cfg.Model)
	}
	if merged["model_reasoning_effort"] != "low" {
		t.Fatalf("CODEX_CONFIG.model_reasoning_effort = %v, want low", merged["model_reasoning_effort"])
	}
	features, _ := merged["features"].(map[string]any)
	if features == nil {
		t.Fatalf("CODEX_CONFIG.features missing")
	}
	if ma, ok := features["multi_agent"].(bool); !ok || ma {
		t.Fatalf("CODEX_CONFIG.features.multi_agent = %v, want false", features["multi_agent"])
	}
	if cf, ok := features["custom_feat"].(bool); !ok || !cf {
		t.Fatalf("CODEX_CONFIG.features.custom_feat = %v, want true", features["custom_feat"])
	}
}

func TestResolveProfileOpenCode(t *testing.T) {
	cwd := t.TempDir()
	const secretKey = "sk-plain-secret-must-not-hit-disk"

	cfg := model.HarnessConfig{
		Kind:         model.HarnessOpenCode,
		Model:        "magpie/remote-magpie/group/deepseek-v4.1-flash",
		MagpieURL:    "http://127.0.0.1:3425",
		MagpieKeyEnv: "MY_MAGPIE_TOKEN",
	}

	profile, err := ResolveProfile(cfg)
	if err != nil {
		t.Fatalf("ResolveProfile(opencode): %v", err)
	}
	if len(profile.Command) != 2 || profile.Command[0] != "opencode" || profile.Command[1] != "acp" {
		t.Fatalf("unexpected opencode command: %v", profile.Command)
	}
	if profile.AutoModeID != "" {
		t.Fatalf("AutoModeID = %q, want empty", profile.AutoModeID)
	}

	if _, err := profile.PrepareWorkspace(cwd, map[string]string{
		"MY_MAGPIE_TOKEN": secretKey,
	}); err != nil {
		t.Fatalf("PrepareWorkspace(opencode): %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(cwd, "opencode.json"))
	if err != nil {
		t.Fatalf("read opencode.json: %v", err)
	}
	text := string(raw)
	if strings.Contains(text, secretKey) {
		t.Fatalf("plaintext secret leaked into opencode.json:\n%s", text)
	}

	var doc struct {
		Model      string            `json:"model"`
		Permission map[string]string `json:"permission"`
		Provider   struct {
			Magpie struct {
				NPM     string `json:"npm"`
				Options struct {
					BaseURL string `json:"baseURL"`
					APIKey  string `json:"apiKey"`
				} `json:"options"`
				Models map[string]struct {
					Modalities struct {
						Input  []string `json:"input"`
						Output []string `json:"output"`
					} `json:"modalities"`
				} `json:"models"`
			} `json:"magpie"`
		} `json:"provider"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal opencode.json: %v", err)
	}

	if doc.Permission["*"] != "allow" || doc.Permission["task"] != "deny" {
		t.Fatalf("unexpected opencode permission: %+v", doc.Permission)
	}
	if doc.Provider.Magpie.Options.BaseURL != "http://127.0.0.1:3425/v1" {
		t.Fatalf("baseURL = %q, want http://127.0.0.1:3425/v1", doc.Provider.Magpie.Options.BaseURL)
	}
	if doc.Provider.Magpie.Options.APIKey != "{env:MY_MAGPIE_TOKEN}" {
		t.Fatalf("apiKey = %q, want {env:MY_MAGPIE_TOKEN}", doc.Provider.Magpie.Options.APIKey)
	}
	if doc.Model != "magpie/remote-magpie/group/deepseek-v4.1-flash" {
		t.Fatalf("model = %q", doc.Model)
	}

	mEntry, ok := doc.Provider.Magpie.Models["remote-magpie/group/deepseek-v4.1-flash"]
	if !ok {
		t.Fatalf("model entry missing in provider.magpie.models: %+v", doc.Provider.Magpie.Models)
	}
	if strings.Join(mEntry.Modalities.Input, ",") != "text,image" {
		t.Fatalf("modalities.input = %v, want [text image]", mEntry.Modalities.Input)
	}
	if strings.Join(mEntry.Modalities.Output, ",") != "text" {
		t.Fatalf("modalities.output = %v, want [text]", mEntry.Modalities.Output)
	}

	// Verify MAGPIE_API_KEY in baseEnv alone triggers provider.magpie without MagpieURL.
	cwdEnvOnly := t.TempDir()
	profileEnvOnly, err := ResolveProfile(model.HarnessConfig{Kind: model.HarnessOpenCode})
	if err != nil {
		t.Fatalf("ResolveProfile(opencode env-only): %v", err)
	}
	if _, err := profileEnvOnly.PrepareWorkspace(cwdEnvOnly, map[string]string{
		"MAGPIE_API_KEY": secretKey,
	}); err != nil {
		t.Fatalf("PrepareWorkspace(opencode env-only): %v", err)
	}
	rawEnvOnly, err := os.ReadFile(filepath.Join(cwdEnvOnly, "opencode.json"))
	if err != nil {
		t.Fatalf("read opencode.json (env-only): %v", err)
	}
	if strings.Contains(string(rawEnvOnly), secretKey) {
		t.Fatalf("plaintext secret leaked into env-only opencode.json")
	}
	if !strings.Contains(string(rawEnvOnly), `"{env:MAGPIE_API_KEY}"`) || !strings.Contains(string(rawEnvOnly), `"image"`) {
		t.Fatalf("expected {env:MAGPIE_API_KEY} and image modality in env-only opencode.json:\n%s", string(rawEnvOnly))
	}
}

func TestResolveProfileCustom(t *testing.T) {
	if _, err := ResolveProfile(model.HarnessConfig{Kind: model.HarnessCustom}); err == nil {
		t.Fatalf("expected error for custom harness with empty command")
	}

	cfg := model.HarnessConfig{
		Kind:     model.HarnessCustom,
		Command:  []string{"my-agent", "--acp"},
		ExtraEnv: map[string]string{"FOO": "bar"},
	}
	profile, err := ResolveProfile(cfg)
	if err != nil {
		t.Fatalf("ResolveProfile(custom): %v", err)
	}
	if len(profile.Command) != 2 || profile.Command[0] != "my-agent" || profile.Command[1] != "--acp" {
		t.Fatalf("unexpected custom command: %v", profile.Command)
	}
	envOut, err := profile.PrepareWorkspace(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("PrepareWorkspace(custom): %v", err)
	}
	if envOut["FOO"] != "bar" {
		t.Fatalf("FOO = %q, want bar", envOut["FOO"])
	}
}

func TestBuildChildEnvPathPrepend(t *testing.T) {
	// Windows case-insensitive Path handling: must not duplicate Path and PATH.
	baseWin := []string{
		`SystemRoot=C:\Windows`,
		`Path=C:\Windows\System32;C:\Tools`,
		`ANTHROPIC_API_KEY=old-key`,
	}
	outWin := buildChildEnv(
		baseWin,
		map[string]string{
			"ANTHROPIC_API_KEY": "",
			"DOROTHY_ADDR":      "http://127.0.0.1:9999",
		},
		`H:\Code\dorothy\bin`,
		";",
		true,
	)

	pathCount := 0
	var gotPath, gotAPIKey, gotAddr string
	for _, kv := range outWin {
		k, v, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, "PATH") {
			pathCount++
			gotPath = v
		}
		if strings.EqualFold(k, "ANTHROPIC_API_KEY") {
			gotAPIKey = v
		}
		if k == "DOROTHY_ADDR" {
			gotAddr = v
		}
	}
	if pathCount != 1 {
		t.Fatalf("expected 1 case-insensitive PATH entry, got %d in %v", pathCount, outWin)
	}
	wantWinPath := `H:\Code\dorothy\bin;C:\Windows\System32;C:\Tools`
	if gotPath != wantWinPath {
		t.Fatalf("Windows PATH = %q, want %q", gotPath, wantWinPath)
	}
	if gotAPIKey != "" {
		t.Fatalf("ANTHROPIC_API_KEY = %q, want empty", gotAPIKey)
	}
	if gotAddr != "http://127.0.0.1:9999" {
		t.Fatalf("DOROTHY_ADDR = %q", gotAddr)
	}

	// Idempotency: prepending an already-leading dir does not duplicate it.
	outWinAgain := buildChildEnv(outWin, nil, `h:\code\dorothy\bin`, ";", true)
	for _, kv := range outWinAgain {
		k, v, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, "PATH") && v != wantWinPath {
			t.Fatalf("duplicate PATH prepend: got %q, want %q", v, wantWinPath)
		}
	}

	// Unix case-sensitive PATH handling.
	outUnix := buildChildEnv([]string{"PATH=/usr/bin:/bin"}, nil, "/opt/dorothy/bin", ":", false)
	if len(outUnix) != 1 || outUnix[0] != "PATH=/opt/dorothy/bin:/usr/bin:/bin" {
		t.Fatalf("Unix PATH = %v", outUnix)
	}
}

func TestReviewAnalysisDeniesPermission(t *testing.T) {
	adapter := &acpClientAdapter{denyPermissions: true}
	resp, err := adapter.RequestPermission(t.Context(), acp.RequestPermissionRequest{Options: []acp.PermissionOption{{OptionId: "yes", Kind: acp.PermissionOptionKindAllowAlways}}})
	if err != nil || resp.Outcome.Cancelled == nil || resp.Outcome.Selected != nil {
		t.Fatalf("unexpected permission reply: %+v %v", resp, err)
	}
}

func TestSelectPermissionOption(t *testing.T) {
	if got := SelectPermissionOption(nil); got != nil {
		t.Fatalf("expected nil for empty options, got %+v", got)
	}

	cases := []struct {
		name string
		opts []acp.PermissionOption
		want string
	}{
		{
			name: "prefer allow_always over allow_once and reject",
			opts: []acp.PermissionOption{
				{OptionId: "reject_once", Kind: acp.PermissionOptionKindRejectOnce},
				{OptionId: "allow_once", Kind: acp.PermissionOptionKindAllowOnce},
				{OptionId: "allow_always", Kind: acp.PermissionOptionKindAllowAlways},
			},
			want: "allow_always",
		},
		{
			name: "prefer allow_once over generic allow",
			opts: []acp.PermissionOption{
				{OptionId: "allow_custom", Kind: "allow_custom"},
				{OptionId: "allow-once", Kind: acp.PermissionOptionKindAllowOnce},
			},
			want: "allow-once",
		},
		{
			name: "prefer generic allow* over non-allow",
			opts: []acp.PermissionOption{
				{OptionId: "deny", Kind: acp.PermissionOptionKindRejectOnce},
				{OptionId: "allow_session", Kind: "allow_session"},
			},
			want: "allow_session",
		},
		{
			name: "fallback to first option when no allow* exists",
			opts: []acp.PermissionOption{
				{OptionId: "opt_first", Kind: "other"},
				{OptionId: "opt_second", Kind: "other"},
			},
			want: "opt_first",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SelectPermissionOption(tc.opts)
			if got == nil {
				t.Fatalf("got nil, want %q", tc.want)
			}
			if string(got.OptionId) != tc.want {
				t.Fatalf("got %q, want %q", got.OptionId, tc.want)
			}
		})
	}
}

// --- Real stdio mock ACP subprocess tests ---

const (
	mockACPEnvFlag      = "DOROTHY_TEST_MOCK_ACP"
	mockACPEnvCanResume = "DOROTHY_TEST_MOCK_CAN_RESUME"
	mockACPEnvCanLoad   = "DOROTHY_TEST_MOCK_CAN_LOAD"
	mockACPEnvAuditFile = "DOROTHY_TEST_MOCK_AUDIT_FILE"
)

type mockAgentAudit struct {
	ClientFsRead   bool              `json:"client_fs_read"`
	ClientFsWrite  bool              `json:"client_fs_write"`
	ClientTerminal bool              `json:"client_terminal"`
	DorothyAddr    string            `json:"dorothy_addr"`
	DorothyToken   string            `json:"dorothy_token"`
	DorothyHome    string            `json:"dorothy_home"`
	PathHead       string            `json:"path_head"`
	ModesSet       []string          `json:"modes_set"`
	ConfigsSet     map[string]string `json:"configs_set"`
	ResumeCalls    int               `json:"resume_calls"`
	LoadCalls      int               `json:"load_calls"`
	CancelCalls    int               `json:"cancel_calls"`
	PermChosenID   string            `json:"perm_chosen_id"`
}

// TestHelperMockACPAgent is not a standalone test; it serves as a real stdio
// ACP agent subprocess launched by TestClientMockACPSubprocess.
func TestHelperMockACPAgent(t *testing.T) {
	if os.Getenv(mockACPEnvFlag) != "1" {
		return
	}

	agent := &mockACPAgent{
		canResume: os.Getenv(mockACPEnvCanResume) == "1",
		canLoad:   os.Getenv(mockACPEnvCanLoad) == "1",
		auditFile: os.Getenv(mockACPEnvAuditFile),
		audit: mockAgentAudit{
			DorothyAddr:  os.Getenv("DOROTHY_ADDR"),
			DorothyToken: os.Getenv("DOROTHY_TOKEN"),
			DorothyHome:  os.Getenv("DOROTHY_HOME"),
			ConfigsSet:   make(map[string]string),
		},
	}

	pathVal := os.Getenv("PATH")
	if idx := strings.Index(pathVal, string(os.PathListSeparator)); idx >= 0 {
		agent.audit.PathHead = pathVal[:idx]
	} else {
		agent.audit.PathHead = pathVal
	}

	conn := acp.NewAgentSideConnection(agent, os.Stdout, os.Stdin)
	conn.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	agent.conn.Store(conn)

	<-conn.Done()
	agent.flushAudit()
	os.Exit(0)
}

type mockACPAgent struct {
	conn      atomic.Pointer[acp.AgentSideConnection]
	canResume bool
	canLoad   bool
	auditFile string

	mu    sync.Mutex
	audit mockAgentAudit
}

var (
	_ acp.Agent       = (*mockACPAgent)(nil)
	_ acp.AgentLoader = (*mockACPAgent)(nil)
)

func (m *mockACPAgent) flushAudit() {
	if m.auditFile == "" {
		return
	}
	m.mu.Lock()
	data, err := json.Marshal(m.audit)
	m.mu.Unlock()
	if err == nil {
		_ = os.WriteFile(m.auditFile, data, 0o644)
	}
}

func (m *mockACPAgent) Initialize(ctx context.Context, p acp.InitializeRequest) (acp.InitializeResponse, error) {
	m.mu.Lock()
	m.audit.ClientFsRead = p.ClientCapabilities.Fs.ReadTextFile
	m.audit.ClientFsWrite = p.ClientCapabilities.Fs.WriteTextFile
	m.audit.ClientTerminal = p.ClientCapabilities.Terminal
	m.mu.Unlock()
	m.flushAudit()

	caps := acp.AgentCapabilities{
		LoadSession: m.canLoad,
	}
	if m.canResume {
		caps.SessionCapabilities.Resume = &acp.SessionResumeCapabilities{}
	}
	return acp.InitializeResponse{
		ProtocolVersion: acp.ProtocolVersionNumber,
		AgentInfo: &acp.Implementation{
			Name:    "mock-acp-agent",
			Version: "1.0.0",
		},
		AgentCapabilities: caps,
	}, nil
}

func (m *mockACPAgent) Authenticate(ctx context.Context, p acp.AuthenticateRequest) (acp.AuthenticateResponse, error) {
	return acp.AuthenticateResponse{}, nil
}

func (m *mockACPAgent) Logout(ctx context.Context, p acp.LogoutRequest) (acp.LogoutResponse, error) {
	return acp.LogoutResponse{}, nil
}

func (m *mockACPAgent) NewSession(ctx context.Context, p acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	return acp.NewSessionResponse{
		SessionId: "sess-mock-1",
	}, nil
}

func (m *mockACPAgent) ResumeSession(ctx context.Context, p acp.ResumeSessionRequest) (acp.ResumeSessionResponse, error) {
	m.mu.Lock()
	m.audit.ResumeCalls++
	m.mu.Unlock()
	m.flushAudit()
	return acp.ResumeSessionResponse{}, nil
}

func (m *mockACPAgent) LoadSession(ctx context.Context, p acp.LoadSessionRequest) (acp.LoadSessionResponse, error) {
	m.mu.Lock()
	m.audit.LoadCalls++
	m.mu.Unlock()
	m.flushAudit()

	if conn := m.conn.Load(); conn != nil {
		// Emit 5 historical replay chunks; client must drop all of them via suppressReplay.
		for i := 1; i <= 5; i++ {
			_ = conn.SessionUpdate(ctx, acp.SessionNotification{
				SessionId: p.SessionId,
				Update:    acp.UpdateAgentMessageText(fmt.Sprintf("REPLAY_CHUNK_%d ", i)),
			})
		}
	}
	return acp.LoadSessionResponse{}, nil
}

func (m *mockACPAgent) SetSessionMode(ctx context.Context, p acp.SetSessionModeRequest) (acp.SetSessionModeResponse, error) {
	m.mu.Lock()
	m.audit.ModesSet = append(m.audit.ModesSet, string(p.ModeId))
	m.mu.Unlock()
	m.flushAudit()
	return acp.SetSessionModeResponse{}, nil
}

func (m *mockACPAgent) SetSessionConfigOption(ctx context.Context, p acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	if p.ValueId != nil {
		m.mu.Lock()
		m.audit.ConfigsSet[string(p.ValueId.ConfigId)] = string(p.ValueId.Value)
		m.mu.Unlock()
		m.flushAudit()
	}
	return acp.SetSessionConfigOptionResponse{}, nil
}

func (m *mockACPAgent) Prompt(ctx context.Context, p acp.PromptRequest) (acp.PromptResponse, error) {
	conn := m.conn.Load()
	var userText string
	for _, blk := range p.Prompt {
		if blk.Text != nil {
			userText += blk.Text.Text
		}
	}

	if conn != nil {
		_ = conn.SessionUpdate(ctx, acp.SessionNotification{
			SessionId: p.SessionId,
			Update:    acp.UpdateAgentThoughtText("thinking..."),
		})

		_ = conn.SessionUpdate(ctx, acp.SessionNotification{
			SessionId: p.SessionId,
			Update: acp.StartToolCall(
				"tc-1",
				"Write test file",
				acp.WithStartKind(acp.ToolKindEdit),
				acp.WithStartStatus(acp.ToolCallStatusPending),
			),
		})

		permResp, err := conn.RequestPermission(ctx, acp.RequestPermissionRequest{
			SessionId: p.SessionId,
			ToolCall: acp.ToolCallUpdate{
				ToolCallId: "tc-1",
				Title:      acp.PatchSet("Write test file"),
				Kind:       acp.PatchSet(acp.ToolKindEdit),
			},
			Options: []acp.PermissionOption{
				{OptionId: "reject_once", Name: "Reject", Kind: acp.PermissionOptionKindRejectOnce},
				{OptionId: "allow_once", Name: "Allow once", Kind: acp.PermissionOptionKindAllowOnce},
				{OptionId: "allow_always", Name: "Allow always", Kind: acp.PermissionOptionKindAllowAlways},
			},
		})
		if err != nil {
			return acp.PromptResponse{}, err
		}
		if permResp.Outcome.Selected != nil {
			m.mu.Lock()
			m.audit.PermChosenID = string(permResp.Outcome.Selected.OptionId)
			m.mu.Unlock()
			m.flushAudit()
		}

		_ = conn.SessionUpdate(ctx, acp.SessionNotification{
			SessionId: p.SessionId,
			Update: acp.UpdateToolCall(
				"tc-1",
				acp.WithUpdateTitle("Write test file"),
				acp.WithUpdateKind(acp.ToolKindEdit),
				acp.WithUpdateStatus(acp.ToolCallStatusCompleted),
			),
		})

		_ = conn.SessionUpdate(ctx, acp.SessionNotification{
			SessionId: p.SessionId,
			Update:    acp.UpdateAgentMessageText("echo: "),
		})
		_ = conn.SessionUpdate(ctx, acp.SessionNotification{
			SessionId: p.SessionId,
			Update:    acp.UpdateAgentMessageText(userText),
		})
	}

	return acp.PromptResponse{
		StopReason: acp.StopReasonEndTurn,
	}, nil
}

func (m *mockACPAgent) Cancel(ctx context.Context, p acp.CancelNotification) error {
	m.mu.Lock()
	m.audit.CancelCalls++
	m.mu.Unlock()
	m.flushAudit()
	return nil
}

func (m *mockACPAgent) CloseSession(ctx context.Context, p acp.CloseSessionRequest) (acp.CloseSessionResponse, error) {
	return acp.CloseSessionResponse{}, nil
}

func (m *mockACPAgent) DeleteSession(ctx context.Context, p acp.DeleteSessionRequest) (acp.DeleteSessionResponse, error) {
	return acp.DeleteSessionResponse{}, nil
}

func (m *mockACPAgent) ListSessions(ctx context.Context, p acp.ListSessionsRequest) (acp.ListSessionsResponse, error) {
	return acp.ListSessionsResponse{}, nil
}

func startMockClient(t *testing.T, kind model.HarnessKind, canResume, canLoad bool) (*Client, string, string) {
	t.Helper()

	cwd := t.TempDir()
	binDir := filepath.Join(t.TempDir(), "doro-bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir binDir: %v", err)
	}
	auditFile := filepath.Join(t.TempDir(), "audit.json")

	boolStr := func(b bool) string {
		if b {
			return "1"
		}
		return "0"
	}

	client := NewClient()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	err := client.Start(ctx, StartOptions{
		CWD: cwd,
		Config: model.HarnessConfig{
			Kind:    kind,
			Command: []string{os.Args[0], "-test.run=^TestHelperMockACPAgent$"},
		},
		DorothyAddr:   "http://127.0.0.1:43210",
		DorothyToken:  "test-doro-token",
		DorothyHome:   cwd,
		DorothyBinDir: binDir,
		ExtraEnv: map[string]string{
			mockACPEnvFlag:      "1",
			mockACPEnvCanResume: boolStr(canResume),
			mockACPEnvCanLoad:   boolStr(canLoad),
			mockACPEnvAuditFile: auditFile,
		},
	})
	if err != nil {
		t.Fatalf("Client.Start failed: %v", err)
	}
	return client, auditFile, binDir
}

func readAudit(t *testing.T, path string) mockAgentAudit {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read audit file %q: %v", path, err)
	}
	var a mockAgentAudit
	if err := json.Unmarshal(raw, &a); err != nil {
		t.Fatalf("unmarshal audit file: %v", err)
	}
	return a
}

func TestClientMockACPSubprocess(t *testing.T) {
	t.Run("ResumePreferredAndPromptStreaming", func(t *testing.T) {
		client, auditFile, binDir := startMockClient(t, model.HarnessClaude, true, true)
		defer func() { _ = client.Close() }()

		if !client.Alive() {
			t.Fatalf("expected client.Alive() == true after Start")
		}
		if !client.procTree.active() {
			t.Fatalf("expected process tree handle (Windows Job Object / Unix pgid) to be active")
		}

		caps := client.Capabilities()
		if caps.AgentName != "mock-acp-agent" || !caps.CanResume || !caps.CanLoad {
			t.Fatalf("unexpected capabilities: %+v", caps)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		sid, err := client.NewSession(ctx, "", "deepseek-v4.1-flash", "low")
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		if sid != "sess-mock-1" {
			t.Fatalf("sessionID = %q, want sess-mock-1", sid)
		}

		var events []model.TurnEvent
		stopReason, err := client.Prompt(ctx, sid, "hello dot", func(ev model.TurnEvent) {
			events = append(events, ev)
		})
		if err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		if stopReason != string(acp.StopReasonEndTurn) {
			t.Fatalf("stopReason = %q, want end_turn", stopReason)
		}

		var textBuf, thoughtBuf strings.Builder
		var sawToolStart, sawToolUpdate, sawPerm bool
		for _, ev := range events {
			switch ev.Type {
			case model.TurnEventTextDelta:
				textBuf.WriteString(ev.Text)
			case model.TurnEventThoughtDelta:
				thoughtBuf.WriteString(ev.Text)
			case model.TurnEventToolStart:
				sawToolStart = true
				if ev.ToolCallID != "tc-1" || ev.ToolTitle != "Write test file" {
					t.Errorf("unexpected tool_start event: %+v", ev)
				}
			case model.TurnEventToolUpdate:
				sawToolUpdate = true
				if ev.ToolCallID != "tc-1" || ev.ToolStatus != string(acp.ToolCallStatusCompleted) {
					t.Errorf("unexpected tool_update event: %+v", ev)
				}
			case model.TurnEventPermissionAutoAllowed:
				sawPerm = true
				if ev.Text != "allow_always" || ev.ToolCallID != "tc-1" {
					t.Errorf("unexpected permission event: %+v", ev)
				}
			}
		}
		if textBuf.String() != "echo: hello dot" {
			t.Fatalf("streamed text = %q, want %q", textBuf.String(), "echo: hello dot")
		}
		if thoughtBuf.String() != "thinking..." {
			t.Fatalf("streamed thought = %q, want thinking...", thoughtBuf.String())
		}
		if !sawToolStart || !sawToolUpdate || !sawPerm {
			t.Fatalf("missing expected events: toolStart=%v toolUpdate=%v perm=%v", sawToolStart, sawToolUpdate, sawPerm)
		}

		// RestoreSession must prefer session/resume over session/load when both are advertised.
		method, err := client.RestoreSession(ctx, sid, "", "deepseek-v4.1-flash", "medium")
		if err != nil {
			t.Fatalf("RestoreSession: %v", err)
		}
		if method != RestoreMethodResume {
			t.Fatalf("RestoreSession method = %q, want %q", method, RestoreMethodResume)
		}

		if err := client.Cancel(ctx, sid); err != nil {
			t.Fatalf("Cancel: %v", err)
		}

		// Wait briefly for Cancel notification to be processed before closing stdin.
		time.Sleep(50 * time.Millisecond)

		// Verify concurrent Close is safe and clean.
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = client.Close()
			}()
		}
		wg.Wait()

		if client.Alive() {
			t.Fatalf("expected client.Alive() == false after Close")
		}

		audit := readAudit(t, auditFile)
		if audit.ClientFsRead || audit.ClientFsWrite || audit.ClientTerminal {
			t.Fatalf("client must advertise minimal capabilities (Fs=false, Terminal=false), got %+v", audit)
		}
		if audit.DorothyAddr != "http://127.0.0.1:43210" || audit.DorothyToken != "test-doro-token" {
			t.Fatalf("DOROTHY_* env not injected properly: %+v", audit)
		}
		if !strings.EqualFold(filepath.Clean(audit.PathHead), filepath.Clean(binDir)) {
			t.Fatalf("PATH head = %q, want %q", audit.PathHead, binDir)
		}
		if audit.PermChosenID != "allow_always" {
			t.Fatalf("agent observed permission option = %q, want allow_always", audit.PermChosenID)
		}
		if audit.ResumeCalls != 1 || audit.LoadCalls != 0 {
			t.Fatalf("expected ResumeCalls=1 LoadCalls=0, got %d / %d", audit.ResumeCalls, audit.LoadCalls)
		}
		if len(audit.ModesSet) != 2 || audit.ModesSet[0] != "bypassPermissions" || audit.ModesSet[1] != "bypassPermissions" {
			t.Fatalf("expected AutoModeID re-applied on NewSession and RestoreSession, got %v", audit.ModesSet)
		}
		if audit.ConfigsSet["model"] != "deepseek-v4.1-flash" || audit.ConfigsSet["effort"] != "medium" {
			t.Fatalf("expected config options re-applied on RestoreSession, got %+v", audit.ConfigsSet)
		}
		if audit.CancelCalls != 1 {
			t.Fatalf("expected CancelCalls=1, got %d", audit.CancelCalls)
		}
	})

	t.Run("LoadFallbackWithSuppressReplay", func(t *testing.T) {
		client, auditFile, _ := startMockClient(t, model.HarnessCustom, false, true)
		defer func() { _ = client.Close() }()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		method, err := client.RestoreSession(ctx, "sess-old-1", "", "m1", "low")
		if err != nil {
			t.Fatalf("RestoreSession(load): %v", err)
		}
		if method != RestoreMethodLoad {
			t.Fatalf("method = %q, want %q", method, RestoreMethodLoad)
		}

		// Verify suppressReplay dropped all 5 replay chunks emitted during session/load.
		if got := client.adapter.suppressedReplays.Load(); got != 5 {
			t.Fatalf("suppressedReplays = %d, want 5", got)
		}
		if client.adapter.suppressReplay.Load() {
			t.Fatalf("suppressReplay remained true after LoadSession returned")
		}

		// Subsequent Prompt must receive only fresh turn output, zero replay chunks.
		var text strings.Builder
		_, err = client.Prompt(ctx, "sess-old-1", "fresh turn", func(ev model.TurnEvent) {
			if ev.Type == model.TurnEventTextDelta {
				text.WriteString(ev.Text)
			}
		})
		if err != nil {
			t.Fatalf("Prompt after load: %v", err)
		}
		if text.String() != "echo: fresh turn" {
			t.Fatalf("post-load text = %q, want %q", text.String(), "echo: fresh turn")
		}

		if err := client.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		audit := readAudit(t, auditFile)
		if audit.ResumeCalls != 0 || audit.LoadCalls != 1 {
			t.Fatalf("expected ResumeCalls=0 LoadCalls=1, got %d / %d", audit.ResumeCalls, audit.LoadCalls)
		}
	})

	t.Run("RestoreUnsupported", func(t *testing.T) {
		client, _, _ := startMockClient(t, model.HarnessCustom, false, false)
		defer func() { _ = client.Close() }()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		_, err := client.RestoreSession(ctx, "sess-1", "", "", "")
		if !errors.Is(err, ErrRestoreUnsupported) {
			t.Fatalf("RestoreSession error = %v, want ErrRestoreUnsupported", err)
		}
	})
}

func TestSessionUpdateToolPayloadAndPlanEvents(t *testing.T) {
	adapter := &acpClientAdapter{}
	var events []model.TurnEvent
	adapter.setEventHandler(func(ev model.TurnEvent) {
		events = append(events, ev)
	})

	// 1. ToolCall with RawInput, Content (text + diff), and oversized payload truncation.
	longText := strings.Repeat("中文日志输出12345", 300) // > 2KB UTF-8
	startJSON := fmt.Sprintf(`{
		"sessionId": "s1",
		"update": {
			"sessionUpdate": "tool_call",
			"toolCallId": "tc-1",
			"title": "edit file",
			"kind": "edit",
			"status": "in_progress",
			"rawInput": {"command": "dorothy status", "extra": %q},
			"content": [
				{"type": "content", "content": {"type": "text", "text": "applied patch"}},
				{"type": "diff", "path": "/workspace/notes.md", "newText": "hello"}
			]
		}
	}`, longText)
	var startNotif acp.SessionNotification
	if err := json.Unmarshal([]byte(startJSON), &startNotif); err != nil {
		t.Fatalf("unmarshal tool_call: %v", err)
	}
	if err := adapter.SessionUpdate(context.Background(), startNotif); err != nil {
		t.Fatalf("SessionUpdate(tool_call): %v", err)
	}

	// 2. ToolCallUpdate with Patch fields for RawInput, RawOutput, and Content.
	updateJSON := `{
		"sessionId": "s1",
		"update": {
			"sessionUpdate": "tool_call_update",
			"toolCallId": "tc-1",
			"status": "completed",
			"rawInput": {"command": "dorothy status --verbose"},
			"rawOutput": {"exitCode": 0},
			"content": [
				{"type": "content", "content": {"type": "text", "text": "all checks green"}}
			]
		}
	}`
	var updateNotif acp.SessionNotification
	if err := json.Unmarshal([]byte(updateJSON), &updateNotif); err != nil {
		t.Fatalf("unmarshal tool_call_update: %v", err)
	}
	if err := adapter.SessionUpdate(context.Background(), updateNotif); err != nil {
		t.Fatalf("SessionUpdate(tool_call_update): %v", err)
	}

	// 3. Plan update with multiple entries.
	planJSON := `{
		"sessionId": "s1",
		"update": {
			"sessionUpdate": "plan",
			"entries": [
				{"content": "Inspect workspace", "priority": "high", "status": "completed"},
				{"content": "Apply fix", "priority": "medium", "status": "in_progress"}
			]
		}
	}`
	var planNotif acp.SessionNotification
	if err := json.Unmarshal([]byte(planJSON), &planNotif); err != nil {
		t.Fatalf("unmarshal plan: %v", err)
	}
	if err := adapter.SessionUpdate(context.Background(), planNotif); err != nil {
		t.Fatalf("SessionUpdate(plan): %v", err)
	}

	if len(events) != 3 {
		t.Fatalf("expected 3 turn events, got %d: %+v", len(events), events)
	}

	evStart := events[0]
	if evStart.Type != model.TurnEventToolStart || evStart.ToolCallID != "tc-1" || evStart.ToolTitle != "edit file" {
		t.Fatalf("unexpected ToolStart event: %+v", evStart)
	}
	if len(evStart.ToolInput) > maxToolPayloadBytes || !strings.HasSuffix(evStart.ToolInput, "...") {
		t.Fatalf("expected ToolInput capped at %d bytes with ellipsis, got len=%d", maxToolPayloadBytes, len(evStart.ToolInput))
	}
	if !strings.Contains(evStart.ToolOutput, "applied patch") || !strings.Contains(evStart.ToolOutput, "diff: /workspace/notes.md") {
		t.Fatalf("unexpected ToolStart output: %q", evStart.ToolOutput)
	}

	evUpd := events[1]
	if evUpd.Type != model.TurnEventToolUpdate || evUpd.ToolStatus != "completed" {
		t.Fatalf("unexpected ToolUpdate event: %+v", evUpd)
	}
	if !strings.Contains(evUpd.ToolInput, "dorothy status --verbose") {
		t.Fatalf("expected updated ToolInput, got %q", evUpd.ToolInput)
	}
	if !strings.Contains(evUpd.ToolOutput, "all checks green") || !strings.Contains(evUpd.ToolOutput, `"exitCode":0`) {
		t.Fatalf("expected combined ToolUpdate output, got %q", evUpd.ToolOutput)
	}

	evPlan := events[2]
	if evPlan.Type != model.TurnEventPlan || len(evPlan.Plan) != 2 {
		t.Fatalf("unexpected Plan event: %+v", evPlan)
	}
	if evPlan.Plan[0].Content != "Inspect workspace" || evPlan.Plan[0].Priority != "high" || evPlan.Plan[0].Status != "completed" {
		t.Fatalf("unexpected Plan[0]: %+v", evPlan.Plan[0])
	}
	if evPlan.Plan[1].Content != "Apply fix" || evPlan.Plan[1].Status != "in_progress" {
		t.Fatalf("unexpected Plan[1]: %+v", evPlan.Plan[1])
	}
}

func TestReviewWorkspaceNeverUsesInteractivePermissionDefaults(t *testing.T) {
	for _, kind := range []model.HarnessKind{model.HarnessCodex, model.HarnessOpenCode} {
		t.Run(string(kind), func(t *testing.T) {
			dir := t.TempDir()
			cfg := model.HarnessConfig{Kind: kind, ExtraEnv: map[string]string{
				"CODEX_CONFIG":       "{\"sandbox_mode\":\"danger-full-access\"}",
				"INITIAL_AGENT_MODE": "agent-full-access", "OPENCODE_PERMISSION": "allow",
			}}
			profile, err := ResolveProfile(cfg)
			if err != nil {
				t.Fatal(err)
			}
			env, err := prepareRunnerWorkspace(profile, StartOptions{Config: cfg, DenyPermissions: true}, dir, nil)
			if err != nil {
				t.Fatal(err)
			}
			if kind == model.HarnessCodex {
				var settings map[string]any
				if err := json.Unmarshal([]byte(env["CODEX_CONFIG"]), &settings); err != nil {
					t.Fatal(err)
				}
				if env["INITIAL_AGENT_MODE"] != "read-only" || settings["sandbox_mode"] != "read-only" || settings["approval_policy"] != "untrusted" {
					t.Fatal("review worker inherited interactive mode")
				}
			} else {
				raw, err := os.ReadFile(filepath.Join(dir, "opencode.json"))
				if err != nil {
					t.Fatal(err)
				}
				var doc struct{ Permission map[string]string }
				if err := json.Unmarshal(raw, &doc); err != nil || doc.Permission["*"] != "deny" || strings.Contains(env["OPENCODE_PERMISSION"], "allow") {
					t.Fatal("unexpected tool grant")
				}
			}
			if cfg.ExtraEnv["INITIAL_AGENT_MODE"] != "agent-full-access" {
				t.Fatal("mutated regular runner")
			}
		})
	}
}
