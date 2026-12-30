package acpclient

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"dorothy/internal/model"
)

var (
	// npm shims record their runner in _prog, e.g. SET "_prog=%dp0%\node.exe" or SET "_prog=node".
	shimProgramRe = regexp.MustCompile(`(?i)SET\s+"_prog=(?:%dp0%\\)?([^"\\]+?)(?:\.exe)?"`)
	quotedArgRe   = regexp.MustCompile(`"([^"]+)"`)
	stripDp0Re    = regexp.MustCompile(`(?i)^%~?dp0%?\\?`)
	envVarRefRe   = regexp.MustCompile(`%[^%\\/]+%`)
	safeCmdNameRe = regexp.MustCompile(`^[\w.-]+$`)
	winAbsPathRe  = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
	slugCleanRe   = regexp.MustCompile(`[^a-z0-9_-]+`)
)

// Loopback entries merged into NO_PROXY/no_proxy so local IPC and MCP traffic
// never routes through an ambient HTTP/HTTPS proxy.
var loopbackNoProxyEntries = []string{"127.0.0.1", "localhost", "::1", "[::1]"}

// Unrelated host API keys and agent-host prefixes stripped from child environments
// unless explicitly configured via ExtraEnv or profile overrides.
var droppedHostEnvExact = map[string]struct{}{
	"ACP_BACKEND":             {},
	"OPENAI_API_KEY":          {},
	"ANTHROPIC_API_KEY":       {},
	"ANTHROPIC_AUTH_TOKEN":    {},
	"ANTHROPIC_BASE_URL":      {},
	"CLAUDE_CODE_OAUTH_TOKEN": {},
	"GEMINI_API_KEY":          {},
	"GOOGLE_API_KEY":          {},
	"XAI_API_KEY":             {},
	"ELECTRON_RUN_AS_NODE":    {},
}

var droppedHostEnvPrefixes = []string{
	"DS_BOT_",
	"DSH_",
	"DEEPSEEK_",
}

// DiscoverAgents scans PATH and common CLI install directories for all 23 built-in
// ACP CLIs plus user-registered custom agents. Every agent starts with an implicit
// "default" ("CLI 默认") model option so the UI can render and launch immediately.
func DiscoverAgents(custom []model.CustomAgentConfig) []model.DiscoveredAgent {
	agents, _ := DiscoverAgentsInDir("", custom)
	return agents
}

// DiscoverAgentsInDir scans PATH and common CLI install directories for the 23
// built-in ACP CLIs merged with local agent.json manifests in agentsDir (built-in
// < agent.json < CustomAgentConfig). Malformed or conflicting manifests are
// isolated and returned in errs without affecting other agents.
func DiscoverAgentsInDir(agentsDir string, custom []model.CustomAgentConfig) ([]model.DiscoveredAgent, []RegistryError) {
	dirs := searchDirsFn()
	winExts := windowsExecutableExtsForOS(runtime.GOOS)
	return discoverAgentsInDirWithFinder(agentsDir, custom, func(name string) (string, bool) {
		return findExecutableInDirsForOS(runtime.GOOS, name, dirs, winExts, lookPathFn)
	})
}

func discoverAgentsWithFinder(custom []model.CustomAgentConfig, finder func(string) (string, bool)) []model.DiscoveredAgent {
	agents, _ := discoverAgentsInDirWithFinder("", custom, finder)
	return agents
}

func discoverAgentsInDirWithFinder(agentsDir string, custom []model.CustomAgentConfig, finder func(string) (string, bool)) ([]model.DiscoveredAgent, []RegistryError) {
	catalog, regErrs := CatalogWithRegistry(agentsDir)
	agents := make([]model.DiscoveredAgent, 0, len(catalog)+len(custom))
	idxByID := make(map[string]int, len(catalog)+len(custom))

	for _, spec := range catalog {
		candidates := make([][]string, 0, 1+len(spec.Fallbacks))
		if len(spec.Command) > 0 {
			candidates = append(candidates, spec.Command)
		}
		candidates = append(candidates, spec.Fallbacks...)

		var matchedCmd string
		var matchedArgs []string
		var binPath string
		installed := false

		for _, argv := range candidates {
			if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
				continue
			}
			if exe, ok := finder(argv[0]); ok {
				installed = true
				binPath = exe
				matchedCmd = argv[0]
				matchedArgs = cloneStrings(argv[1:])
				break
			}
		}

		if !installed && len(spec.Command) > 0 {
			matchedCmd = spec.Command[0]
			matchedArgs = cloneStrings(spec.Command[1:])
		}

		idxByID[strings.ToLower(string(spec.ID))] = len(agents)
		agents = append(agents, model.DiscoveredAgent{
			ID:         string(spec.ID),
			Name:       spec.Name,
			Command:    matchedCmd,
			Args:       matchedArgs,
			Installed:  installed,
			BinaryPath: binPath,
			Custom:     false,
			Models:     []model.ModelOption{DefaultModelOption()},
		})
	}

	seenCustom := make(map[string]struct{}, len(custom))
	for _, ca := range custom {
		id := strings.TrimSpace(ca.ID)
		cmd := strings.TrimSpace(ca.Command)
		if id == "" || cmd == "" {
			continue
		}
		key := strings.ToLower(id)
		if _, dup := seenCustom[key]; dup {
			continue
		}
		seenCustom[key] = struct{}{}

		name := strings.TrimSpace(ca.Name)
		if name == "" {
			name = id
		}
		binPath, installed := finder(cmd)
		entry := model.DiscoveredAgent{
			ID:         id,
			Name:       name,
			Command:    cmd,
			Args:       cloneStrings(ca.Args),
			Installed:  installed,
			BinaryPath: binPath,
			Custom:     true,
			Models:     []model.ModelOption{DefaultModelOption()},
		}
		if existingIdx, exists := idxByID[key]; exists {
			agents[existingIdx] = entry
			continue
		}
		idxByID[key] = len(agents)
		agents = append(agents, entry)
	}

	return agents, regErrs
}

// ValidateCustomAgent normalizes and validates a user-supplied custom ACP agent config.
func ValidateCustomAgent(in model.CustomAgentConfig) (model.CustomAgentConfig, error) {
	name := strings.TrimSpace(in.Name)
	if len([]rune(name)) > 64 {
		name = string([]rune(name)[:64])
	}
	if name == "" {
		return model.CustomAgentConfig{}, errors.New("custom agent name is required")
	}

	cmd := strings.TrimSpace(in.Command)
	if cmd == "" {
		return model.CustomAgentConfig{}, errors.New("custom agent command is required")
	}
	if strings.ContainsAny(cmd, "\x00\r\n") {
		return model.CustomAgentConfig{}, errors.New("custom agent command must not contain control characters")
	}
	isAbs := strings.HasPrefix(cmd, "/") || strings.HasPrefix(cmd, "~/") || strings.HasPrefix(cmd, `~\`) || winAbsPathRe.MatchString(cmd)
	if !isAbs && (strings.ContainsAny(cmd, " \t") || !safeCmdNameRe.MatchString(cmd)) {
		return model.CustomAgentConfig{}, errors.New("custom agent command must be a program name, absolute path, or ~/path")
	}

	args := make([]string, 0, len(in.Args))
	for _, arg := range in.Args {
		if strings.ContainsAny(arg, "\x00\r\n") {
			return model.CustomAgentConfig{}, errors.New("custom agent arguments must not contain newlines or NUL bytes")
		}
		if trimmed := strings.TrimSpace(arg); trimmed != "" {
			args = append(args, trimmed)
		}
	}

	id := strings.TrimSpace(in.ID)
	if id == "" {
		id = slugifyAgentID(name)
	}
	if id == "" {
		id = "custom-agent"
	}
	if strings.EqualFold(id, string(model.HarnessCustom)) {
		id = "custom-agent"
	}

	return model.CustomAgentConfig{
		ID:      id,
		Name:    name,
		Command: cmd,
		Args:    args,
		Env:     cloneStringMap(in.Env),
	}, nil
}

func slugifyAgentID(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	s = slugCleanRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-_")
	if len(s) > 32 {
		s = s[:32]
	}
	return s
}

// searchDirs returns PATH entries followed by common user/package-manager CLI install
// directories, deduplicated in lookup order.
func searchDirs() []string {
	var out []string
	seen := make(map[string]struct{})
	add := func(dir string, requireExists bool) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		cleaned := filepath.Clean(dir)
		key := cleaned
		if runtime.GOOS == "windows" {
			key = strings.ToLower(cleaned)
		}
		if _, exists := seen[key]; exists {
			return
		}
		if requireExists {
			if st, err := os.Stat(cleaned); err != nil || !st.IsDir() {
				return
			}
		}
		seen[key] = struct{}{}
		out = append(out, cleaned)
	}

	for _, entry := range filepath.SplitList(os.Getenv("PATH")) {
		add(entry, false)
	}

	home, _ := os.UserHomeDir()
	extras := make([]string, 0, 20)
	if home != "" {
		extras = append(extras,
			filepath.Join(home, ".grok", "bin"),
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".local", "share", "devin", "cli", "_versions", "current", "bin"),
			filepath.Join(home, ".opencode", "bin"),
			filepath.Join(home, ".bun", "bin"),
			filepath.Join(home, ".cargo", "bin"),
			filepath.Join(home, ".kimi-code", "bin"),
			filepath.Join(home, ".npm-global", "bin"),
		)
		if runtime.GOOS == "darwin" {
			extras = append(extras, filepath.Join(home, "Library", "pnpm"))
		} else {
			extras = append(extras, filepath.Join(home, ".local", "share", "pnpm"))
		}
	}

	if runtime.GOOS == "windows" {
		appData := os.Getenv("APPDATA")
		if appData == "" && home != "" {
			appData = filepath.Join(home, "AppData", "Roaming")
		}
		localAppData := os.Getenv("LOCALAPPDATA")
		if localAppData == "" && home != "" {
			localAppData = filepath.Join(home, "AppData", "Local")
		}
		if appData != "" {
			extras = append(extras, filepath.Join(appData, "npm"))
		}
		if localAppData != "" {
			extras = append(extras,
				filepath.Join(localAppData, "npm"),
				filepath.Join(localAppData, "agy", "bin"),
				filepath.Join(localAppData, "devin", "cli", "bin"),
				filepath.Join(localAppData, "cursor-agent"),
			)
		}
		if home != "" {
			extras = append(extras, filepath.Join(home, "scoop", "shims"))
		}
		if progFiles := os.Getenv("ProgramFiles"); progFiles != "" {
			extras = append(extras, filepath.Join(progFiles, "nodejs"))
		}
	}

	if home != "" {
		extras = append(extras, filepath.Join(home, "bin"))
	}
	if runtime.GOOS != "windows" {
		extras = append(extras, "/opt/homebrew/bin", "/usr/local/bin")
	}

	for _, dir := range extras {
		add(dir, true)
	}
	return out
}

var (
	searchDirsFn = searchDirs
	lookPathFn   = exec.LookPath
)

func findExecutable(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", false
	}
	if strings.ContainsAny(name, `/\`) {
		return findExecutableInDirsForOS(runtime.GOOS, name, nil, nil, lookPathFn)
	}
	return findExecutableInDirs(name, searchDirsFn())
}

func findExecutableInDirs(name string, dirs []string) (string, bool) {
	return findExecutableInDirsForOS(runtime.GOOS, name, dirs, windowsExecutableExtsForOS(runtime.GOOS), lookPathFn)
}

func findExecutableInDirsForOS(goos, name string, dirs, winExts []string, lookPath func(string) (string, error)) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", false
	}

	if strings.ContainsAny(name, `/\`) {
		p := expandTilde(name)
		if isExecutableFileForOS(goos, p) {
			return p, true
		}
		return "", false
	}

	if goos == "windows" && winExts == nil {
		winExts = windowsExecutableExtsFn(os.Getenv("PATHEXT"))
	}

	for _, dir := range dirs {
		if exe, ok := lookInDirForOS(goos, dir, name, winExts); ok {
			return exe, true
		}
	}

	// Keep exec.LookPath as a final fallback on Windows to preserve exact PATHEXT,
	// drive-relative path (e.g. C:tool), and system lookup semantics without ever
	// returning .ps1 shims.
	if goos == "windows" && lookPath != nil {
		if exe, err := lookPath(name); err == nil {
			if strings.EqualFold(filepath.Ext(exe), ".ps1") {
				return "", false
			}
			return exe, true
		}
	}
	return "", false
}

func expandTilde(p string) string {
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func isExecutableFile(p string) bool {
	return isExecutableFileForOS(runtime.GOOS, p)
}

func isExecutableFileForOS(goos, p string) bool {
	st, err := os.Stat(p)
	if err != nil || st.IsDir() {
		return false
	}
	if goos == "windows" {
		ext := strings.ToLower(filepath.Ext(p))
		return ext != ".ps1"
	}
	return st.Mode()&0o111 != 0
}

// UnwrapLaunchCommand parses Windows npm/pnpm `.cmd`/`.bat` shims and rewrites
// them to launch `node.exe <script.js> <args...>` (or a direct `.exe`) without
// going through cmd.exe, avoiding quoting mangling and orphan wrapper shells.
// On non-Windows platforms or when a batch file cannot be safely unwrapped, it
// returns (binPath, args) unchanged.
func UnwrapLaunchCommand(binPath string, args []string) (string, []string) {
	return unwrapLaunchCommandForOS(
		runtime.GOOS,
		binPath,
		args,
		os.ReadFile,
		fileExistsRegular,
		findExecutable,
	)
}

func fileExistsRegular(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func unwrapLaunchCommandForOS(
	goos string,
	binPath string,
	args []string,
	readFile func(string) ([]byte, error),
	exists func(string) bool,
	finder func(string) (string, bool),
) (string, []string) {
	if goos != "windows" {
		return binPath, cloneStrings(args)
	}
	lower := strings.ToLower(binPath)
	if !strings.HasSuffix(lower, ".cmd") && !strings.HasSuffix(lower, ".bat") {
		return binPath, cloneStrings(args)
	}

	raw, err := readFile(binPath)
	if err != nil || len(raw) == 0 {
		return binPath, cloneStrings(args)
	}

	shimDir := winDirname(binPath)
	exe, script, ok := parseWindowsShim(string(raw), shimDir, exists, finder)
	if !ok {
		return binPath, cloneStrings(args)
	}
	if script == "" {
		return exe, cloneStrings(args)
	}
	outArgs := make([]string, 0, 1+len(args))
	outArgs = append(outArgs, script)
	outArgs = append(outArgs, args...)
	return exe, outArgs
}

func parseWindowsShim(
	shim string,
	dir string,
	exists func(string) bool,
	finder func(string) (string, bool),
) (runner string, script string, ok bool) {
	lines := strings.Split(strings.ReplaceAll(shim, "\r\n", "\n"), "\n")
	var lastLine string
	for _, line := range lines {
		if strings.Contains(line, "%*") {
			lastLine = line
		}
	}
	if lastLine == "" {
		return "", "", false
	}

	matches := quotedArgRe.FindAllStringSubmatch(lastLine, -1)
	if len(matches) == 0 {
		return "", "", false
	}
	paths := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) >= 2 {
			paths = append(paths, m[1])
		}
	}

	rawScript := stripDp0Re.ReplaceAllString(paths[len(paths)-1], "")
	if rawScript == "" || envVarRefRe.MatchString(rawScript) {
		return "", "", false
	}
	target := resolveWinRelative(dir, rawScript)

	// Single quoted .exe target (e.g. direct wrapper around a native binary).
	if len(paths) == 1 && strings.HasSuffix(strings.ToLower(target), ".exe") {
		if exists != nil && !exists(target) {
			return "", "", false
		}
		return target, "", true
	}

	if exists != nil && !exists(target) {
		return "", "", false
	}

	var named string
	if len(paths) > 1 && !strings.EqualFold(paths[0], "%_prog%") && !envVarRefRe.MatchString(stripDp0Re.ReplaceAllString(paths[0], "")) {
		cand := stripDp0Re.ReplaceAllString(paths[0], "")
		if cand != "" {
			named = resolveWinRelative(dir, cand)
		}
	}

	program := "node"
	if m := shimProgramRe.FindStringSubmatch(shim); len(m) >= 2 && strings.TrimSpace(m[1]) != "" {
		program = strings.TrimSpace(m[1])
	}

	var resolvedRunner string
	switch {
	case named != "" && exists != nil && exists(named):
		resolvedRunner = named
	case exists != nil && exists(resolveWinRelative(dir, program+".exe")):
		resolvedRunner = resolveWinRelative(dir, program+".exe")
	case finder != nil:
		if found, foundOK := finder(program); foundOK {
			resolvedRunner = found
		}
	}

	if resolvedRunner == "" || !strings.HasSuffix(strings.ToLower(resolvedRunner), ".exe") {
		return "", "", false
	}
	return resolvedRunner, target, true
}

func winDirname(p string) string {
	idx := strings.LastIndexAny(p, `\/`)
	if idx < 0 {
		return "."
	}
	if idx == 0 {
		return p[:1]
	}
	if idx == 2 && len(p) >= 2 && p[1] == ':' {
		return p[:3]
	}
	return p[:idx]
}

func resolveWinRelative(dir, rel string) string {
	if winAbsPathRe.MatchString(rel) || strings.HasPrefix(rel, `\\`) || strings.HasPrefix(rel, `/`) {
		return cleanWinPath(rel)
	}
	joined := strings.TrimRight(dir, `\/`) + `\` + strings.TrimLeft(rel, `\/`)
	return cleanWinPath(joined)
}

func cleanWinPath(p string) string {
	if runtime.GOOS == "windows" {
		return filepath.Clean(p)
	}
	// Preserve Windows-style separators in cross-platform unit tests.
	p = strings.ReplaceAll(p, "/", `\`)
	prefix := ""
	rest := p
	if winAbsPathRe.MatchString(rest) {
		prefix = rest[:2] + `\`
		rest = rest[3:]
	}
	parts := strings.Split(rest, `\`)
	stack := make([]string, 0, len(parts))
	for _, part := range parts {
		switch part {
		case "", ".":
			continue
		case "..":
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		default:
			stack = append(stack, part)
		}
	}
	return prefix + strings.Join(stack, `\`)
}

func hasDroppedHostEnvPrefix(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	for _, prefix := range droppedHostEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

// isDroppedHostEnvKey reports whether an inherited host environment variable should
// be scrubbed before launching a child ACP CLI (unless explicitly passed in overrides).
func isDroppedHostEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return true
	}
	if _, ok := droppedHostEnvExact[upper]; ok {
		return true
	}
	return hasDroppedHostEnvPrefix(upper)
}

// essentialHostEnvExact lists minimal OS/runtime/proxy/TLS variables preserved
// alongside an explicit env_passthrough allowlist so child processes can launch
// cleanly on Windows, macOS, and Linux without inheriting unrelated host secrets.
var essentialHostEnvExact = map[string]struct{}{
	"PATH":                   {},
	"PATHEXT":                {},
	"HOME":                   {},
	"USERPROFILE":            {},
	"HOMEDRIVE":              {},
	"HOMEPATH":               {},
	"APPDATA":                {},
	"LOCALAPPDATA":           {},
	"PROGRAMDATA":            {},
	"PROGRAMFILES":           {},
	"PROGRAMFILES(X86)":      {},
	"COMMONPROGRAMFILES":     {},
	"SYSTEMROOT":             {},
	"SYSTEMDRIVE":            {},
	"WINDIR":                 {},
	"COMSPEC":                {},
	"OS":                     {},
	"NUMBER_OF_PROCESSORS":   {},
	"PROCESSOR_ARCHITECTURE": {},
	"TEMP":                   {},
	"TMP":                    {},
	"TMPDIR":                 {},
	"USER":                   {},
	"USERNAME":               {},
	"LOGNAME":                {},
	"SHELL":                  {},
	"TERM":                   {},
	"COLORTERM":              {},
	"NO_COLOR":               {},
	"FORCE_COLOR":            {},
	"LANG":                   {},
	"LANGUAGE":               {},
	"TZ":                     {},
	"PWD":                    {},
	"XDG_CONFIG_HOME":        {},
	"XDG_DATA_HOME":          {},
	"XDG_CACHE_HOME":         {},
	"XDG_STATE_HOME":         {},
	"XDG_RUNTIME_DIR":        {},
	"HTTP_PROXY":             {},
	"HTTPS_PROXY":            {},
	"ALL_PROXY":              {},
	"NO_PROXY":               {},
	"SSL_CERT_FILE":          {},
	"SSL_CERT_DIR":           {},
	"REQUESTS_CA_BUNDLE":     {},
	"NODE_EXTRA_CA_CERTS":    {},
	"CURL_CA_BUNDLE":         {},
}

func isEssentialHostEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return false
	}
	if _, ok := essentialHostEnvExact[upper]; ok {
		return true
	}
	return strings.HasPrefix(upper, "LC_")
}

// SanitizeChildEnv constructs a clean child process environment:
//  1. Drops unrelated host API keys and agent-host prefixes from baseEnv.
//  2. Merges explicit overrides (ExtraEnv, workspace/profile env, DORO_*).
//  3. Scrubs ANTHROPIC_API_KEY whenever ANTHROPIC_AUTH_TOKEN is non-empty.
//  4. Prepends prependPath to PATH and appends extraSearchDirs so scripts find interpreters.
//  5. Ensures NO_PROXY (and no_proxy on POSIX) excludes 127.0.0.1,localhost,::1,[::1].
func SanitizeChildEnv(
	baseEnv []string,
	overrides map[string]string,
	prependPath string,
	extraSearchDirs []string,
	listSep string,
	caseInsensitive bool,
) []string {
	return SanitizeChildEnvWithPassthrough(
		baseEnv,
		overrides,
		prependPath,
		extraSearchDirs,
		listSep,
		caseInsensitive,
		nil,
	)
}

// SanitizeChildEnvWithPassthrough applies SanitizeChildEnv while optionally
// restricting inherited host environment variables to essential OS runtime vars
// plus the explicit envPassthrough allowlist. Default host credential stripping
// (droppedHostEnvExact, droppedHostEnvPrefixes, and reserved DORO_* keys) ALWAYS
// takes precedence and can NEVER be bypassed via envPassthrough.
func SanitizeChildEnvWithPassthrough(
	baseEnv []string,
	overrides map[string]string,
	prependPath string,
	extraSearchDirs []string,
	listSep string,
	caseInsensitive bool,
	envPassthrough []string,
) []string {
	var passthroughAllowed map[string]struct{}
	if len(envPassthrough) > 0 {
		passthroughAllowed = make(map[string]struct{}, len(envPassthrough))
		for _, rawKey := range envPassthrough {
			k := strings.TrimSpace(rawKey)
			if k == "" || isDroppedHostEnvKey(k) || isReservedDorothyEnvKey(k) {
				continue
			}
			passthroughAllowed[strings.ToUpper(k)] = struct{}{}
		}
	}

	filteredBase := make([]string, 0, len(baseEnv))
	for _, kv := range baseEnv {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || isDroppedHostEnvKey(k) {
			continue
		}
		if passthroughAllowed != nil {
			if isReservedDorothyEnvKey(k) {
				continue
			}
			if !isEssentialHostEnvKey(k) {
				if _, allowed := passthroughAllowed[strings.ToUpper(strings.TrimSpace(k))]; !allowed {
					continue
				}
			}
		}
		filteredBase = append(filteredBase, kv)
	}

	merged := buildChildEnv(filteredBase, overrides, prependPath, listSep, caseInsensitive)

	// Append extraSearchDirs to PATH without duplicating existing entries.
	if len(extraSearchDirs) > 0 {
		merged = appendSearchDirsToEnv(merged, extraSearchDirs, listSep, caseInsensitive)
	}

	// Scrub ANTHROPIC_API_KEY whenever gateway auth token is present.
	hasAuthToken := false
	for _, kv := range merged {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(k, "ANTHROPIC_AUTH_TOKEN") && strings.TrimSpace(v) != "" {
			hasAuthToken = true
			break
		}
	}
	if hasAuthToken {
		cleaned := make([]string, 0, len(merged))
		for _, kv := range merged {
			k, _, ok := strings.Cut(kv, "=")
			if ok && strings.EqualFold(k, "ANTHROPIC_API_KEY") {
				continue
			}
			cleaned = append(cleaned, kv)
		}
		merged = cleaned
	}

	return EnsureLoopbackNoProxy(merged, caseInsensitive)
}

func appendSearchDirsToEnv(env []string, extraDirs []string, listSep string, caseInsensitive bool) []string {
	pathIdx := -1
	for i, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if (caseInsensitive && strings.EqualFold(k, "PATH")) || (!caseInsensitive && k == "PATH") {
			pathIdx = i
			break
		}
	}

	var existingVal string
	pathKey := "PATH"
	if pathIdx >= 0 {
		pathKey, existingVal, _ = strings.Cut(env[pathIdx], "=")
	}

	parts := make([]string, 0, len(extraDirs)+8)
	seen := make(map[string]struct{})
	addPart := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		key := filepath.Clean(p)
		if caseInsensitive {
			key = strings.ToLower(key)
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		parts = append(parts, p)
	}

	if existingVal != "" {
		for _, p := range strings.Split(existingVal, listSep) {
			addPart(p)
		}
	}
	for _, p := range extraDirs {
		addPart(p)
	}

	joined := strings.Join(parts, listSep)
	if pathIdx >= 0 {
		env[pathIdx] = pathKey + "=" + joined
	} else if joined != "" {
		env = append(env, "PATH="+joined)
	}
	return env
}

// EnsureLoopbackNoProxy ensures NO_PROXY (and no_proxy on POSIX) excludes
// 127.0.0.1, localhost, ::1, and [::1], preserving existing entries and keeping
// a bare "*" wildcard intact.
func EnsureLoopbackNoProxy(env []string, isWindows bool) []string {
	out := make([]string, 0, len(env)+2)
	var upperRaw, lowerRaw, oddRaw string
	var hasUpper, hasLower, hasOdd bool

	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(k, "NO_PROXY") {
			switch k {
			case "NO_PROXY":
				upperRaw = v
				hasUpper = v != ""
			case "no_proxy":
				lowerRaw = v
				hasLower = v != ""
			default:
				if !hasOdd && v != "" {
					oddRaw = v
					hasOdd = true
				}
			}
			continue
		}
		out = append(out, kv)
	}

	pick := func(first, second, third string, ok1, ok2, ok3 bool) string {
		if ok1 {
			return first
		}
		if ok2 {
			return second
		}
		if ok3 {
			return third
		}
		return ""
	}

	if isWindows {
		base := pick(lowerRaw, upperRaw, oddRaw, hasLower, hasUpper, hasOdd)
		out = append(out, "NO_PROXY="+mergeLoopbackNoProxy(base))
		return out
	}

	baseUpper := pick(upperRaw, lowerRaw, oddRaw, hasUpper, hasLower, hasOdd)
	baseLower := pick(lowerRaw, upperRaw, oddRaw, hasLower, hasUpper, hasOdd)
	out = append(out, "NO_PROXY="+mergeLoopbackNoProxy(baseUpper))
	out = append(out, "no_proxy="+mergeLoopbackNoProxy(baseLower))
	return out
}

func mergeLoopbackNoProxy(raw string) string {
	// Only the exact literal "*" means global bypass in curl/undici.
	if raw == "*" {
		return "*"
	}
	values := make([]string, 0, len(loopbackNoProxyEntries)+4)
	seen := make(map[string]struct{})
	add := func(entry string) {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			return
		}
		key := strings.ToLower(trimmed)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		values = append(values, trimmed)
	}
	if raw != "" {
		for _, part := range strings.Split(raw, ",") {
			add(part)
		}
	}
	for _, entry := range loopbackNoProxyEntries {
		add(entry)
	}
	return strings.Join(values, ",")
}

// DescribeCommand formats command + args for diagnostics and UI hints.
func DescribeCommand(cmd string, args []string) string {
	if len(args) == 0 {
		return cmd
	}
	return fmt.Sprintf("%s %s", cmd, strings.Join(args, " "))
}
