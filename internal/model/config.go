package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// HarnessKind selects a built-in ACP agent adapter profile or a custom stdio ACP command (D9, D34, D45).
type HarnessKind string

const (
	HarnessClaude   HarnessKind = "claude"
	HarnessCodex    HarnessKind = "codex"
	HarnessOpenCode HarnessKind = "opencode"
	HarnessCustom   HarnessKind = "custom"
)

// HarnessConfig configures the active ACP agent runtime and optional Magpie gateway routing.
type HarnessConfig struct {
	Kind         HarnessKind       `json:"kind"`
	Command      []string          `json:"command,omitempty"`
	Model        string            `json:"model,omitempty"`
	Effort       string            `json:"effort,omitempty"`
	ExtraEnv     map[string]string `json:"extra_env,omitempty"`
	MagpieURL    string            `json:"magpie_url,omitempty"`
	MagpieKeyEnv string            `json:"magpie_key_env,omitempty"`
}

// BrowserConfig configures the core-managed Playwright MCP browser instance (D33, D36, D43).
type BrowserConfig struct {
	PreferChrome    bool   `json:"prefer_chrome"`
	Headless        bool   `json:"headless"`
	PlaywrightMCPJS string `json:"playwright_mcp_js,omitempty"`
	BrowsersPath    string `json:"browsers_path,omitempty"`
}

// RotationConfig defines the deterministic triggers for seamless segment rotation (D14, D40).
type RotationConfig struct {
	MaxTokens     int `json:"max_tokens"`
	MaxTurns      int `json:"max_turns"`
	IdleMinutes   int `json:"idle_minutes"`
	IdleMinTokens int `json:"idle_min_tokens"`
	RecentTurns   int `json:"recent_turns"`
}

// DreamConfig configures background cognition reflection passes (D37).
type DreamConfig struct {
	Enabled       bool `json:"enabled"`
	IntervalHours int  `json:"interval_hours"`
	IdleMinutes   int  `json:"idle_minutes"`
}

// AppConfig is the top-level persisted configuration for a Dorothy instance.
type AppConfig struct {
	DataDir         string         `json:"data_dir"`
	WorkspaceDir    string         `json:"workspace_dir"`
	Harness         HarnessConfig  `json:"harness"`
	Browser         BrowserConfig  `json:"browser"`
	Rotation        RotationConfig `json:"rotation"`
	Dream           DreamConfig    `json:"dream"`
	IdleReapMinutes int            `json:"idle_reap_minutes"`
}

// DefaultConfig returns a complete AppConfig populated with Phase 1 defaults for dataDir.
func DefaultConfig(dataDir string) AppConfig {
	cleanDataDir := ""
	workspaceDir := ""
	if dataDir != "" {
		cleanDataDir = filepath.Clean(dataDir)
		workspaceDir = filepath.Join(cleanDataDir, "workspace")
	}

	return AppConfig{
		DataDir:      cleanDataDir,
		WorkspaceDir: workspaceDir,
		Harness: HarnessConfig{
			Kind:   HarnessClaude,
			Effort: "low",
		},
		Browser: BrowserConfig{
			PreferChrome: true,
			Headless:     false,
		},
		Rotation: RotationConfig{
			MaxTokens:     120000,
			MaxTurns:      24,
			IdleMinutes:   120,
			IdleMinTokens: 16000,
			RecentTurns:   4,
		},
		Dream: DreamConfig{
			Enabled:       true,
			IntervalHours: 24,
			IdleMinutes:   30,
		},
		IdleReapMinutes: 15,
	}
}

// LoadConfig reads a JSON config file at path and merges it onto DefaultConfig so that
// omitted fields keep their default values. If the file does not exist, DefaultConfig is returned.
func LoadConfig(path string) (AppConfig, error) {
	baseDir := filepath.Dir(path)
	cfg := DefaultConfig(baseDir)

	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return AppConfig{}, fmt.Errorf("read config %q: %w", path, err)
	}

	var topKeys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &topKeys); err != nil {
		return AppConfig{}, fmt.Errorf("parse config %q: %w", path, err)
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return AppConfig{}, fmt.Errorf("decode config %q: %w", path, err)
	}

	if cfg.DataDir != "" {
		cfg.DataDir = filepath.Clean(cfg.DataDir)
	} else if baseDir != "" {
		cfg.DataDir = filepath.Clean(baseDir)
	}

	if _, hasWorkspace := topKeys["workspace_dir"]; !hasWorkspace || cfg.WorkspaceDir == "" {
		if cfg.DataDir != "" {
			cfg.WorkspaceDir = filepath.Join(cfg.DataDir, "workspace")
		}
	} else {
		cfg.WorkspaceDir = filepath.Clean(cfg.WorkspaceDir)
	}

	if cfg.Harness.Kind == "" {
		cfg.Harness.Kind = HarnessClaude
	}

	return cfg, nil
}

// SaveConfig atomically writes cfg as indented JSON to path, creating parent directories if needed.
func SaveConfig(path string, cfg AppConfig) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create config dir %q: %w", dir, err)
	}

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, "config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp config: %w", err)
	}

	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace config %q: %w", path, err)
	}
	cleanup = false
	return nil
}
