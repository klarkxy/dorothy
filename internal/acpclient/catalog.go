package acpclient

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"dorothy/internal/model"
)

// DefaultModelID is the sentinel model value meaning "keep the CLI's own default model".
const DefaultModelID = "default"

// DefaultModelOption returns the implicit instant model entry included for every agent
// before and after probing so the user never has to wait to start a session.
func DefaultModelOption() model.ModelOption {
	return model.ModelOption{
		ID:   DefaultModelID,
		Name: "CLI 默认",
	}
}

// CatalogAgent describes a built-in ACP-compatible CLI agent.
type CatalogAgent struct {
	ID                 model.HarnessKind
	Name               string
	Command            []string
	Fallbacks          [][]string
	Env                map[string]string
	AutoModeID         string
	PreferredAutoModes []string
	ModelOptionID      string
	EffortOptID        string
}

var builtinCatalog = []CatalogAgent{
	{
		ID:                 model.HarnessClaude,
		Name:               "Claude Code",
		Command:            []string{"claude-agent-acp"},
		Fallbacks:          [][]string{{"claude-code-acp"}},
		AutoModeID:         claudeAutoModeID,
		PreferredAutoModes: []string{"bypassPermissions", "bypass-permissions", "bypass"},
		ModelOptionID:      "model",
		EffortOptID:        "effort",
	},
	{
		ID:                 model.HarnessCodex,
		Name:               "Codex CLI",
		Command:            []string{"codex-acp"},
		AutoModeID:         codexAutoModeID,
		PreferredAutoModes: []string{"agent-full-access", "danger-full-access", "full-access"},
		ModelOptionID:      "model",
		EffortOptID:        "reasoning_effort",
	},
	{
		ID:            model.HarnessOpenCode,
		Name:          "OpenCode",
		Command:       []string{"opencode", "acp"},
		ModelOptionID: "model",
	},
	{
		ID:            model.HarnessGemini,
		Name:          "Gemini CLI",
		Command:       []string{"gemini", "--acp"},
		ModelOptionID: "model",
	},
	{
		ID:            model.HarnessKimi,
		Name:          "Kimi CLI",
		Command:       []string{"kimi", "acp"},
		ModelOptionID: "model",
	},
	{
		ID:                 model.HarnessAgy,
		Name:               "Antigravity",
		Command:            []string{"agy", "acp"},
		PreferredAutoModes: []string{"auto", "accept-edits"},
		ModelOptionID:      "model",
	},
	{
		ID:            model.HarnessCursor,
		Name:          "Cursor CLI",
		Command:       []string{"cursor-agent", "acp"},
		ModelOptionID: "model",
	},
	{
		ID:            model.HarnessCopilot,
		Name:          "GitHub Copilot",
		Command:       []string{"copilot", "--acp"},
		ModelOptionID: "model",
	},
	{
		ID:            model.HarnessDevin,
		Name:          "Devin CLI",
		Command:       []string{"devin", "acp"},
		ModelOptionID: "model",
	},
	{
		ID:            model.HarnessQwen,
		Name:          "Qwen Code",
		Command:       []string{"qwen", "--acp"},
		ModelOptionID: "model",
	},
	{
		ID:            model.HarnessCline,
		Name:          "Cline",
		Command:       []string{"cline", "--acp"},
		Env:           map[string]string{"CLINE_SESSION_BACKEND_MODE": "local"},
		ModelOptionID: "model",
	},
	{
		ID:            model.HarnessKilo,
		Name:          "Kilo CLI",
		Command:       []string{"kilo", "acp"},
		Fallbacks:     [][]string{{"kilocode", "acp"}},
		ModelOptionID: "model",
	},
	{
		ID:            model.HarnessGoose,
		Name:          "Goose",
		Command:       []string{"goose", "acp"},
		ModelOptionID: "model",
	},
	{
		ID:            model.HarnessGrok,
		Name:          "Grok CLI",
		Command:       []string{"grok", "agent", "stdio"},
		ModelOptionID: "model",
	},
	{
		ID:            model.HarnessMiniMax,
		Name:          "MiniMax Code",
		Command:       []string{"mcode", "acp"},
		ModelOptionID: "model",
	},
	{
		ID:            model.HarnessGLM,
		Name:          "GLM Agent",
		Command:       []string{"glm", "acp"},
		Fallbacks:     [][]string{{"glm-acp-agent"}},
		ModelOptionID: "model",
	},
	{
		ID:            model.HarnessKiro,
		Name:          "Kiro CLI",
		Command:       []string{"kiro-cli", "acp"},
		ModelOptionID: "model",
	},
	{
		ID:            model.HarnessAuggie,
		Name:          "Auggie CLI",
		Command:       []string{"auggie", "--acp"},
		ModelOptionID: "model",
	},
	{
		ID:            model.HarnessVibe,
		Name:          "Mistral Vibe",
		Command:       []string{"vibe-acp"},
		ModelOptionID: "model",
	},
	{
		ID:            model.HarnessJunie,
		Name:          "Junie",
		Command:       []string{"junie", "--acp"},
		ModelOptionID: "model",
	},
	{
		ID:            model.HarnessIFlow,
		Name:          "iFlow CLI",
		Command:       []string{"iflow", "--acp"},
		ModelOptionID: "model",
	},
	{
		ID:            model.HarnessCodeBuddy,
		Name:          "CodeBuddy Code",
		Command:       []string{"codebuddy", "--acp"},
		Fallbacks:     [][]string{{"codebuddy-code", "--acp"}},
		ModelOptionID: "model",
	},
	{
		ID:      model.HarnessQoder,
		Name:    "Qoder CLI",
		Command: []string{"qodercli", "--acp"},
		Fallbacks: [][]string{
			{"qoder", "--acp"},
			{"qoderclicn", "--acp"},
			{"qodercn", "--acp"},
			{"qoder-cn", "--acp"},
		},
		ModelOptionID: "model",
	},
}

// BuiltinCatalog returns a defensive copy of all built-in ACP CLI catalog entries.
func BuiltinCatalog() []CatalogAgent {
	out := make([]CatalogAgent, len(builtinCatalog))
	for i, item := range builtinCatalog {
		out[i] = cloneCatalogAgent(item)
	}
	return out
}

// LookupCatalogAgent returns the built-in catalog entry matching id.
func LookupCatalogAgent(id model.HarnessKind) (CatalogAgent, bool) {
	norm := strings.ToLower(strings.TrimSpace(string(id)))
	for _, item := range builtinCatalog {
		if strings.EqualFold(string(item.ID), norm) {
			return cloneCatalogAgent(item), true
		}
	}
	return CatalogAgent{}, false
}

func cloneCatalogAgent(in CatalogAgent) CatalogAgent {
	out := in
	out.Command = cloneStrings(in.Command)
	out.PreferredAutoModes = cloneStrings(in.PreferredAutoModes)
	out.Env = cloneStringMap(in.Env)
	if len(in.Fallbacks) > 0 {
		out.Fallbacks = make([][]string, len(in.Fallbacks))
		for i, fb := range in.Fallbacks {
			out.Fallbacks[i] = cloneStrings(fb)
		}
	}
	return out
}

// ResolveProfileWithCustom builds the declarative HarnessProfile for cfg, resolving
// both built-in catalog agents (with workspace isolation hooks for claude/codex/opencode)
// and user-defined custom agents.
func ResolveProfileWithCustom(cfg model.HarnessConfig, custom []model.CustomAgentConfig) (HarnessProfile, error) {
	kind := model.HarnessKind(strings.TrimSpace(string(cfg.Kind)))
	if kind == "" {
		kind = model.HarnessClaude
	}

	// 1. Legacy inline custom harness mode ("custom" + cfg.Command).
	if kind == model.HarnessCustom {
		if len(cfg.Command) == 0 || strings.TrimSpace(cfg.Command[0]) == "" {
			return HarnessProfile{}, errors.New("custom harness requires non-empty command")
		}
		return HarnessProfile{
			Kind:          model.HarnessCustom,
			Command:       cloneStrings(cfg.Command),
			AutoModeID:    "",
			ModelOptionID: "model",
			EffortOptID:   "effort",
			PrepareWorkspace: func(cwd string, baseEnv map[string]string) (map[string]string, error) {
				return cloneStringMap(cfg.ExtraEnv), nil
			},
		}, nil
	}

	// 2. Named user-defined custom agent in cfg.CustomAgents.
	for _, ca := range custom {
		if strings.EqualFold(strings.TrimSpace(ca.ID), string(kind)) {
			cmd := cloneStrings(cfg.Command)
			if len(cmd) == 0 {
				if strings.TrimSpace(ca.Command) == "" {
					return HarnessProfile{}, fmt.Errorf("custom agent %q requires non-empty command", ca.ID)
				}
				cmd = append([]string{strings.TrimSpace(ca.Command)}, cloneStrings(ca.Args)...)
			}
			customEnv := cloneStringMap(ca.Env)
			return HarnessProfile{
				Kind:          model.HarnessKind(ca.ID),
				Command:       cmd,
				AutoModeID:    "",
				ModelOptionID: "model",
				EffortOptID:   "effort",
				PrepareWorkspace: func(cwd string, baseEnv map[string]string) (map[string]string, error) {
					return mergeEnvMaps(customEnv, cfg.ExtraEnv), nil
				},
			}, nil
		}
	}

	// 3. Built-in 23-agent catalog.
	spec, ok := LookupCatalogAgent(kind)
	if !ok {
		return HarnessProfile{}, fmt.Errorf("unsupported harness kind %q", kind)
	}

	cmd := cloneStrings(cfg.Command)
	var fallbacks [][]string
	if len(cmd) == 0 {
		cmd = cloneStrings(spec.Command)
		fallbacks = spec.Fallbacks
	}

	profile := HarnessProfile{
		Kind:               spec.ID,
		Command:            cmd,
		Fallbacks:          fallbacks,
		AutoModeID:         spec.AutoModeID,
		PreferredAutoModes: cloneStrings(spec.PreferredAutoModes),
		ModelOptionID:      spec.ModelOptionID,
		EffortOptID:        spec.EffortOptID,
	}

	switch spec.ID {
	case model.HarnessClaude:
		profile.PrepareWorkspace = func(cwd string, baseEnv map[string]string) (map[string]string, error) {
			return prepareClaudeWorkspace(cwd, baseEnv, cfg)
		}
	case model.HarnessCodex:
		profile.PrepareWorkspace = func(cwd string, baseEnv map[string]string) (map[string]string, error) {
			return prepareCodexWorkspace(baseEnv, cfg)
		}
	case model.HarnessOpenCode:
		profile.PrepareWorkspace = func(cwd string, baseEnv map[string]string) (map[string]string, error) {
			return prepareOpenCodeWorkspace(cwd, baseEnv, cfg)
		}
	default:
		defaultEnv := cloneStringMap(spec.Env)
		profile.PrepareWorkspace = func(cwd string, baseEnv map[string]string) (map[string]string, error) {
			return mergeEnvMaps(defaultEnv, cfg.ExtraEnv), nil
		}
	}

	return profile, nil
}

func mergeEnvMaps(base, override map[string]string) map[string]string {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(override))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range override {
		out[k] = v
	}
	return out
}

// loginProfileEnvKeys lists non-secret directory/profile environment variables
// that determine which local CLI login directory an ACP harness uses (V2-50).
// Secret tokens and API keys are intentionally excluded so fingerprints never
// leak or replicate credentials.
var loginProfileEnvKeys = []string{
	"HOME",
	"USERPROFILE",
	"XDG_CONFIG_HOME",
	"XDG_DATA_HOME",
	"APPDATA",
	"LOCALAPPDATA",
	"CLAUDE_CONFIG_DIR",
	"CODEX_HOME",
	"OPENCODE_CONFIG_DIR",
	"GEMINI_CLI_HOME",
	"AGY_HOME",
	"AGY_PROFILE_DIR",
	"AGY_PROFILE",
	"DOROTHY_LOGIN_PROFILE",
}

// ComputeLoginEnvFingerprint returns a deterministic, non-secret SHA-256 prefix
// identifying the local executable + login/profile directory environment for a
// harness instance. Two aliases with the same binary and identical login profile
// paths produce the same fingerprint so Core detects shared login state (V2-50).
func ComputeLoginEnvFingerprint(binaryOrCmd string, env map[string]string) string {
	normBin := strings.TrimSpace(binaryOrCmd)
	if normBin != "" {
		if resolved, err := filepath.EvalSymlinks(normBin); err == nil && resolved != "" {
			normBin = resolved
		}
		normBin = filepath.Clean(normBin)
	}

	keys := append([]string(nil), loginProfileEnvKeys...)
	sort.Strings(keys)

	h := sha256.New()
	_, _ = h.Write([]byte("bin=" + normBin + "\n"))
	for _, k := range keys {
		val := ""
		if v, ok := env[k]; ok && strings.TrimSpace(v) != "" {
			val = strings.TrimSpace(v)
		} else if hostVal := strings.TrimSpace(os.Getenv(k)); hostVal != "" {
			val = hostVal
		}
		if val != "" {
			_, _ = h.Write([]byte(k + "=" + filepath.Clean(val) + "\n"))
		}
	}
	sum := hex.EncodeToString(h.Sum(nil))
	return "env:" + sum[:16]
}
