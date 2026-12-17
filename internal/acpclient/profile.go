package acpclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"dorothy/internal/model"
)

// DefaultClaudeDeniedTools lists the Claude Code built-in subagent, agent-team,
// and cron tools denied in workspace-local settings (D34, Spike 2 §3.2).
var DefaultClaudeDeniedTools = []string{
	"Agent",
	"Task",
	"Workflow",
	"TeamCreate",
	"ListAgents",
	"SendMessage",
	"CronCreate",
	"CronDelete",
	"CronList",
	"ScheduleWakeup",
}

const (
	defaultMagpieBaseURL  = "http://127.0.0.1:3425"
	defaultMagpieKeyEnv   = "MAGPIE_API_KEY"
	defaultOpenCodeModel  = "remote-magpie/group/deepseek-v4.1-flash"
	openCodeConfigSchema  = "https://opencode.ai/config.json"
	claudeAutoModeID      = "bypassPermissions"
	codexAutoModeID       = "agent-full-access"
)

// HarnessProfile captures declarative per-harness launch and workspace-isolation
// behavior while keeping the ACP protocol layer completely agent-agnostic.
type HarnessProfile struct {
	Kind          model.HarnessKind
	Command       []string
	Fallbacks     [][]string
	AutoModeID    string
	ModelOptionID string
	EffortOptID   string

	// PrepareWorkspace writes workspace-scoped isolation configuration (never
	// touching global user configs such as ~/.claude, ~/.codex, or ~/.config/opencode)
	// and returns additional child environment variables.
	PrepareWorkspace func(cwd string, baseEnv map[string]string) (map[string]string, error)
}

// ResolveProfile builds the declarative HarnessProfile for cfg.
func ResolveProfile(cfg model.HarnessConfig) (HarnessProfile, error) {
	kind := cfg.Kind
	if kind == "" {
		kind = model.HarnessClaude
	}

	switch kind {
	case model.HarnessClaude:
		cmd := cloneStrings(cfg.Command)
		var fallbacks [][]string
		if len(cmd) == 0 {
			cmd = []string{"claude-agent-acp"}
			fallbacks = [][]string{{"claude-code-acp"}}
		}
		return HarnessProfile{
			Kind:          model.HarnessClaude,
			Command:       cmd,
			Fallbacks:     fallbacks,
			AutoModeID:    claudeAutoModeID,
			ModelOptionID: "model",
			EffortOptID:   "effort",
			PrepareWorkspace: func(cwd string, baseEnv map[string]string) (map[string]string, error) {
				return prepareClaudeWorkspace(cwd, baseEnv, cfg)
			},
		}, nil

	case model.HarnessCodex:
		cmd := cloneStrings(cfg.Command)
		if len(cmd) == 0 {
			cmd = []string{"codex-acp"}
		}
		return HarnessProfile{
			Kind:          model.HarnessCodex,
			Command:       cmd,
			AutoModeID:    codexAutoModeID,
			ModelOptionID: "model",
			EffortOptID:   "reasoning_effort",
			PrepareWorkspace: func(cwd string, baseEnv map[string]string) (map[string]string, error) {
				return prepareCodexWorkspace(baseEnv, cfg)
			},
		}, nil

	case model.HarnessOpenCode:
		cmd := cloneStrings(cfg.Command)
		if len(cmd) == 0 {
			cmd = []string{"opencode", "acp"}
		}
		return HarnessProfile{
			Kind:          model.HarnessOpenCode,
			Command:       cmd,
			AutoModeID:    "",
			ModelOptionID: "model",
			EffortOptID:   "",
			PrepareWorkspace: func(cwd string, baseEnv map[string]string) (map[string]string, error) {
				return prepareOpenCodeWorkspace(cwd, baseEnv, cfg)
			},
		}, nil

	case model.HarnessCustom:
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

	default:
		return HarnessProfile{}, fmt.Errorf("unsupported harness kind %q", kind)
	}
}

func prepareClaudeWorkspace(cwd string, baseEnv map[string]string, cfg model.HarnessConfig) (map[string]string, error) {
	if cwd == "" {
		return nil, errors.New("claude workspace cwd is required")
	}

	settingsDir := filepath.Join(cwd, ".claude")
	settingsPath := filepath.Join(settingsDir, "settings.local.json")

	doc := make(map[string]any)
	if existing, err := os.ReadFile(settingsPath); err == nil && len(strings.TrimSpace(string(existing))) > 0 {
		_ = json.Unmarshal(existing, &doc)
	}

	perms, _ := doc["permissions"].(map[string]any)
	if perms == nil {
		perms = make(map[string]any)
	}
	perms["deny"] = mergeStringSet(anyToStrings(perms["deny"]), DefaultClaudeDeniedTools)
	doc["permissions"] = perms

	if err := writeJSONAtomic(settingsPath, doc); err != nil {
		return nil, fmt.Errorf("write claude local settings: %w", err)
	}

	out := cloneStringMap(cfg.ExtraEnv)
	if out == nil {
		out = make(map[string]string)
	}
	out["CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS"] = "0"

	hasGateway := false
	if strings.TrimSpace(cfg.MagpieURL) != "" {
		hasGateway = true
		out["ANTHROPIC_BASE_URL"] = strings.TrimRight(strings.TrimSpace(cfg.MagpieURL), "/")
		keyEnv := strings.TrimSpace(cfg.MagpieKeyEnv)
		if keyEnv == "" {
			keyEnv = defaultMagpieKeyEnv
		}
		if token := lookupEnvValue(baseEnv, cfg.ExtraEnv, keyEnv); token != "" {
			out["ANTHROPIC_AUTH_TOKEN"] = token
		}
	}
	if lookupEnvValue(baseEnv, out, "ANTHROPIC_BASE_URL") != "" ||
		lookupEnvValue(baseEnv, out, "ANTHROPIC_AUTH_TOKEN") != "" {
		hasGateway = true
	}
	if hasGateway {
		// Prevent Claude Code from sending an ambient ANTHROPIC_API_KEY alongside gateway auth.
		out["ANTHROPIC_API_KEY"] = ""
	}

	return out, nil
}

func prepareCodexWorkspace(baseEnv map[string]string, cfg model.HarnessConfig) (map[string]string, error) {
	out := cloneStringMap(cfg.ExtraEnv)
	if out == nil {
		out = make(map[string]string)
	}
	out["INITIAL_AGENT_MODE"] = codexAutoModeID

	codexCfg := make(map[string]any)
	if raw := lookupEnvValue(baseEnv, cfg.ExtraEnv, "CODEX_CONFIG"); strings.TrimSpace(raw) != "" {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(raw), &parsed); err == nil && parsed != nil {
			codexCfg = parsed
		}
	}

	features, _ := codexCfg["features"].(map[string]any)
	if features == nil {
		features = make(map[string]any)
	}
	features["multi_agent"] = false
	codexCfg["features"] = features

	if m := strings.TrimSpace(cfg.Model); m != "" {
		codexCfg["model"] = m
	}
	if e := strings.TrimSpace(cfg.Effort); e != "" {
		codexCfg["model_reasoning_effort"] = e
	}

	encoded, err := json.Marshal(codexCfg)
	if err != nil {
		return nil, fmt.Errorf("marshal CODEX_CONFIG: %w", err)
	}
	out["CODEX_CONFIG"] = string(encoded)
	return out, nil
}

func prepareOpenCodeWorkspace(cwd string, baseEnv map[string]string, cfg model.HarnessConfig) (map[string]string, error) {
	if cwd == "" {
		return nil, errors.New("opencode workspace cwd is required")
	}

	configPath := filepath.Join(cwd, "opencode.json")
	doc := map[string]any{
		"$schema": openCodeConfigSchema,
		"permission": map[string]any{
			"*":    "allow",
			"task": "deny",
		},
	}

	keyEnv := strings.TrimSpace(cfg.MagpieKeyEnv)
	if keyEnv == "" {
		keyEnv = defaultMagpieKeyEnv
	}
	magpieURL := strings.TrimSpace(cfg.MagpieURL)
	hasMagpieKey := lookupEnvValue(baseEnv, cfg.ExtraEnv, keyEnv) != ""

	if magpieURL != "" || hasMagpieKey {
		baseURL := magpieURL
		if baseURL == "" {
			baseURL = defaultMagpieBaseURL
		}
		baseURL = strings.TrimRight(baseURL, "/")
		if !strings.HasSuffix(baseURL, "/v1") {
			baseURL += "/v1"
		}

		modelKey := strings.TrimSpace(cfg.Model)
		if modelKey == "" {
			modelKey = defaultOpenCodeModel
		}
		modelKey = strings.TrimPrefix(modelKey, "magpie/")

		// Never write plaintext API keys to disk; always use OpenCode's {env:...} indirection.
		// Explicitly declare text+image input modalities so vision reading works (Spike 4).
		doc["provider"] = map[string]any{
			"magpie": map[string]any{
				"npm":  "@ai-sdk/openai-compatible",
				"name": "Local Magpie",
				"options": map[string]any{
					"baseURL": baseURL,
					"apiKey":  fmt.Sprintf("{env:%s}", keyEnv),
				},
				"models": map[string]any{
					modelKey: map[string]any{
						"name": modelKey,
						"modalities": map[string]any{
							"input":  []string{"text", "image"},
							"output": []string{"text"},
						},
					},
				},
			},
		}
		doc["model"] = "magpie/" + modelKey
	} else if m := strings.TrimSpace(cfg.Model); m != "" {
		doc["model"] = m
	}

	if err := writeJSONAtomic(configPath, doc); err != nil {
		return nil, fmt.Errorf("write opencode.json: %w", err)
	}

	return cloneStringMap(cfg.ExtraEnv), nil
}

// ResolveCommand finds the first runnable executable from profile.Command and
// profile.Fallbacks using exec.LookPath and common npm global bin directories.
// It never invokes --help because ACP adapters block waiting on stdin JSON-RPC.
func ResolveCommand(profile HarnessProfile) (string, []string, error) {
	candidates := make([][]string, 0, 1+len(profile.Fallbacks))
	if len(profile.Command) > 0 {
		candidates = append(candidates, profile.Command)
	}
	candidates = append(candidates, profile.Fallbacks...)

	if len(candidates) == 0 {
		return "", nil, fmt.Errorf("harness %q has no configured command", profile.Kind)
	}

	var tried []string
	for _, argv := range candidates {
		if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
			continue
		}
		tried = append(tried, argv[0])
		if exe, ok := findExecutable(argv[0]); ok {
			return exe, cloneStrings(argv[1:]), nil
		}
	}

	return "", nil, fmt.Errorf("acp command not found for harness %q (tried %s)", profile.Kind, strings.Join(tried, ", "))
}

func findExecutable(name string) (string, bool) {
	if exe, err := exec.LookPath(name); err == nil {
		return exe, true
	}

	// If the caller supplied a path with separators, do not search global dirs.
	if strings.ContainsAny(name, `/\`) {
		if st, err := os.Stat(name); err == nil && !st.IsDir() {
			return name, true
		}
		return "", false
	}

	for _, dir := range commonGlobalBinDirs() {
		if dir == "" {
			continue
		}
		if exe, ok := lookInDir(dir, name); ok {
			return exe, true
		}
	}
	return "", false
}

func commonGlobalBinDirs() []string {
	var dirs []string
	add := func(d string) {
		if d == "" {
			return
		}
		dirs = append(dirs, filepath.Clean(d))
	}

	home, _ := os.UserHomeDir()
	if runtime.GOOS == "windows" {
		if appData := os.Getenv("APPDATA"); appData != "" {
			add(filepath.Join(appData, "npm"))
		}
		if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
			add(filepath.Join(localAppData, "npm"))
		}
		if progFiles := os.Getenv("ProgramFiles"); progFiles != "" {
			add(filepath.Join(progFiles, "nodejs"))
		}
		if home != "" {
			add(filepath.Join(home, "AppData", "Roaming", "npm"))
			add(filepath.Join(home, ".npm-global", "bin"))
		}
	} else {
		if home != "" {
			add(filepath.Join(home, ".npm-global", "bin"))
			add(filepath.Join(home, ".local", "bin"))
		}
		add("/usr/local/bin")
		add("/opt/homebrew/bin")
	}
	return dirs
}

func lookInDir(dir, name string) (string, bool) {
	if runtime.GOOS == "windows" {
		// Prefer .exe / .cmd / .bat; never select .ps1 shims.
		exts := []string{".exe", ".cmd", ".bat"}
		if filepath.Ext(name) != "" {
			exts = []string{""}
		}
		for _, ext := range exts {
			p := filepath.Join(dir, name+ext)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p, true
			}
		}
		return "", false
	}

	p := filepath.Join(dir, name)
	if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
		return p, true
	}
	return "", false
}

func writeJSONAtomic(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".acp-cfg-*.tmp")
	if err != nil {
		return err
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
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func lookupEnvValue(baseEnv, overrideEnv map[string]string, key string) string {
	if v, ok := getEnvMapValue(overrideEnv, key); ok {
		return v
	}
	if v, ok := getEnvMapValue(baseEnv, key); ok {
		return v
	}
	return ""
}

func getEnvMapValue(m map[string]string, key string) (string, bool) {
	if len(m) == 0 {
		return "", false
	}
	if v, ok := m[key]; ok {
		return v, true
	}
	if runtime.GOOS == "windows" {
		for k, v := range m {
			if strings.EqualFold(k, key) {
				return v, true
			}
		}
	}
	return "", false
}

func anyToStrings(v any) []string {
	raw, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

func mergeStringSet(existing, required []string) []string {
	seen := make(map[string]struct{}, len(existing)+len(required))
	out := make([]string, 0, len(existing)+len(required))
	for _, s := range existing {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	for _, s := range required {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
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

// buildChildEnv merges base OS environment variables with overrides and
// optionally prepends prependPath to PATH. When caseInsensitive is true
// (Windows), keys such as Path and PATH are merged without creating duplicates.
func buildChildEnv(base []string, overrides map[string]string, prependPath string, listSep string, caseInsensitive bool) []string {
	type entry struct {
		key string
		val string
	}

	normalize := func(k string) string {
		if caseInsensitive {
			return strings.ToUpper(k)
		}
		return k
	}

	entries := make([]entry, 0, len(base)+len(overrides)+1)
	index := make(map[string]int, len(base)+len(overrides)+1)

	set := func(k, v string) {
		nk := normalize(k)
		if idx, ok := index[nk]; ok {
			entries[idx].val = v
			return
		}
		index[nk] = len(entries)
		entries = append(entries, entry{key: k, val: v})
	}

	for _, kv := range base {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		set(k, v)
	}

	if len(overrides) > 0 {
		keys := make([]string, 0, len(overrides))
		for k := range overrides {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if k == "" {
				continue
			}
			set(k, overrides[k])
		}
	}

	if prependPath != "" {
		nk := normalize("PATH")
		if idx, ok := index[nk]; ok {
			existing := entries[idx].val
			if !hasLeadingPath(existing, prependPath, listSep, caseInsensitive) {
				if existing == "" {
					entries[idx].val = prependPath
				} else {
					entries[idx].val = prependPath + listSep + existing
				}
			}
		} else {
			set("PATH", prependPath)
		}
	}

	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.key+"="+e.val)
	}
	return out
}

func hasLeadingPath(pathVal, dir, listSep string, caseInsensitive bool) bool {
	if pathVal == "" {
		return false
	}
	first := pathVal
	if sepIdx := strings.Index(pathVal, listSep); sepIdx >= 0 {
		first = pathVal[:sepIdx]
	}
	if caseInsensitive {
		return strings.EqualFold(filepath.Clean(first), filepath.Clean(dir))
	}
	return filepath.Clean(first) == filepath.Clean(dir)
}

func envSliceToMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			m[k] = v
		}
	}
	return m
}
