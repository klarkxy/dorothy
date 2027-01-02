package acpclient

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"dorothy/internal/model"
)

const (
	maxAgentManifestBytes      = 256 * 1024
	maxAgentIDLen              = 64
	maxAgentNameRunes          = 64
	maxAgentMetaShortLen       = 64
	maxAgentMetaLongLen        = 512
	maxAgentAuthors            = 32
	maxAgentAuthorRunes        = 128
	maxAgentArgs               = 64
	maxAgentArgLen             = 1024
	maxAgentFallbacks          = 16
	maxAgentPreferredAutoModes = 32
	maxAgentQuirkLen           = 128
	maxAgentEnvEntries         = 64
	maxAgentEnvKeyLen          = 128
	maxAgentEnvValLen          = 4096
	maxAgentPassthroughEntries = 64
	maxAgentArchiveLen         = 1024
	maxAgentPackageLen         = 214
)

var (
	validAgentIDRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	validEnvKeyRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	validSHA256HexRe = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	validTargetKeyRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// AgentDistribution mirrors the standard ACP Agent Registry distribution metadata.
// Dorothy NEVER fetches archives or triggers npx/uvx network downloads at runtime;
// distribution fields are validated and used only to resolve locally installed executables.
type AgentDistribution struct {
	Binary map[string]BinaryDistributionTarget `json:"binary,omitempty"`
	NPX    *PackageDistribution                `json:"npx,omitempty"`
	UVX    *PackageDistribution                `json:"uvx,omitempty"`
}

// BinaryDistributionTarget describes a per-platform binary entry in standard agent.json.
type BinaryDistributionTarget struct {
	Archive string            `json:"archive,omitempty"`
	SHA256  string            `json:"sha256,omitempty"`
	Cmd     string            `json:"cmd"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// PackageDistribution describes an npx or uvx entry in standard agent.json.
type PackageDistribution struct {
	Package string            `json:"package"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// AgentManifest represents a validated local ACP Agent Registry agent.json file
// together with optional Dorothy declarative quirk overlay fields.
type AgentManifest struct {
	Schema       string             `json:"$schema,omitempty"`
	ID           string             `json:"id"`
	Name         string             `json:"name,omitempty"`
	Version      string             `json:"version,omitempty"`
	Description  string             `json:"description,omitempty"`
	Repository   string             `json:"repository,omitempty"`
	Authors      []string           `json:"authors,omitempty"`
	License      string             `json:"license,omitempty"`
	Icon         string             `json:"icon,omitempty"`
	Command      []string           `json:"-"`
	HasCommand   bool               `json:"-"`
	Distribution *AgentDistribution `json:"distribution,omitempty"`
	Env          map[string]string  `json:"env,omitempty"`

	Fallbacks             [][]string `json:"fallbacks,omitempty"`
	HasFallbacks          bool       `json:"-"`
	AutoModeID            *string    `json:"auto_mode_id,omitempty"`
	PreferredAutoModes    []string   `json:"preferred_auto_modes,omitempty"`
	HasPreferredAutoModes bool       `json:"-"`
	ModelOptionID         *string    `json:"model_option_id,omitempty"`
	EffortOptID           *string    `json:"effort_opt_id,omitempty"`
	EnvPassthrough        []string   `json:"env_passthrough,omitempty"`
	HasEnvPassthrough     bool       `json:"-"`

	SourceFile string `json:"-"`
}

// RegistryError reports an isolated per-file parse, validation, or duplicate-ID
// conflict error while loading external agent.json declarations.
type RegistryError struct {
	File    string `json:"file"`
	AgentID string `json:"agent_id,omitempty"`
	Message string `json:"message"`
	Err     error  `json:"-"`
}

func (e RegistryError) Error() string {
	if e.AgentID != "" {
		return fmt.Sprintf("agent manifest %q (id=%q): %s", e.File, e.AgentID, e.Message)
	}
	return fmt.Sprintf("agent manifest %q: %s", e.File, e.Message)
}

func (e RegistryError) Unwrap() error {
	return e.Err
}

// RegistryLoadResult holds all validated external agent manifests and any isolated
// per-file errors encountered while scanning an agents directory.
type RegistryLoadResult struct {
	Manifests []AgentManifest
	Errors    []RegistryError
}

// rawCommandSpec decodes either a single command string ("my-cli") or an argv
// string array (["my-cli", "--acp"]) while rejecting other JSON types.
type rawCommandSpec struct {
	set  bool
	argv []string
}

func (r *rawCommandSpec) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	r.set = true
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		r.argv = []string{s}
		return nil
	}
	if trimmed[0] == '[' {
		var arr []string
		if err := json.Unmarshal(trimmed, &arr); err != nil {
			return err
		}
		r.argv = arr
		return nil
	}
	return errors.New("command must be a string or array of strings")
}

type rawDorothyQuirks struct {
	Fallbacks          *[][]string `json:"fallbacks,omitempty"`
	AutoModeID         *string     `json:"auto_mode_id,omitempty"`
	PreferredAutoModes *[]string   `json:"preferred_auto_modes,omitempty"`
	ModelOptionID      *string     `json:"model_option_id,omitempty"`
	EffortOptID        *string     `json:"effort_opt_id,omitempty"`
	EnvPassthrough     *[]string   `json:"env_passthrough,omitempty"`
}

type rawAgentExtensions struct {
	Dorothy *rawDorothyQuirks `json:"ai.dorothy,omitempty"`
}

type rawAgentManifest struct {
	Schema       string              `json:"$schema,omitempty"`
	ID           string              `json:"id"`
	Name         string              `json:"name,omitempty"`
	Version      string              `json:"version,omitempty"`
	Description  string              `json:"description,omitempty"`
	Repository   string              `json:"repository,omitempty"`
	Authors      []string            `json:"authors,omitempty"`
	License      string              `json:"license,omitempty"`
	Icon         string              `json:"icon,omitempty"`
	Command      rawCommandSpec      `json:"command,omitempty"`
	Args         []string            `json:"args,omitempty"`
	Env          map[string]string   `json:"env,omitempty"`
	Distribution *AgentDistribution  `json:"distribution,omitempty"`
	Dorothy      *rawDorothyQuirks   `json:"dorothy,omitempty"`
	Extensions   *rawAgentExtensions `json:"extensions,omitempty"`

	// Optional top-level Dorothy quirk overlay fields (strictly checked against duplicates).
	Fallbacks          *[][]string `json:"fallbacks,omitempty"`
	AutoModeID         *string     `json:"auto_mode_id,omitempty"`
	PreferredAutoModes *[]string   `json:"preferred_auto_modes,omitempty"`
	ModelOptionID      *string     `json:"model_option_id,omitempty"`
	EffortOptID        *string     `json:"effort_opt_id,omitempty"`
	EnvPassthrough     *[]string   `json:"env_passthrough,omitempty"`
}

// LoadAgentRegistry scans agentsDir for *.json manifests, validates each file in
// isolation, rejects duplicate agent IDs across conflicting files, and returns
// all valid manifests alongside per-file errors without aborting on bad files.
func LoadAgentRegistry(agentsDir string) RegistryLoadResult {
	return loadAgentRegistryForPlatform(agentsDir, runtime.GOOS, runtime.GOARCH)
}

func loadAgentRegistryForPlatform(agentsDir, goos, goarch string) RegistryLoadResult {
	var res RegistryLoadResult
	dir := strings.TrimSpace(agentsDir)
	if dir == "" {
		return res
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return res
		}
		res.Errors = append(res.Errors, RegistryError{
			File:    dir,
			Message: fmt.Sprintf("read agents directory: %v", err),
			Err:     err,
		})
		return res
	}

	parsed := make([]AgentManifest, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if !strings.EqualFold(filepath.Ext(name), ".json") {
			continue
		}
		fullPath := filepath.Join(dir, name)
		if entry.IsDir() {
			err := errors.New("expected regular json file, found directory")
			res.Errors = append(res.Errors, RegistryError{
				File:    fullPath,
				Message: err.Error(),
				Err:     err,
			})
			continue
		}

		info, statErr := os.Stat(fullPath)
		if statErr != nil {
			res.Errors = append(res.Errors, RegistryError{
				File:    fullPath,
				Message: fmt.Sprintf("stat file: %v", statErr),
				Err:     statErr,
			})
			continue
		}
		if info.IsDir() {
			err := errors.New("expected regular json file, found directory")
			res.Errors = append(res.Errors, RegistryError{
				File:    fullPath,
				Message: err.Error(),
				Err:     err,
			})
			continue
		}
		if info.Size() > maxAgentManifestBytes {
			err := fmt.Errorf("file size %d exceeds limit of %d bytes", info.Size(), maxAgentManifestBytes)
			res.Errors = append(res.Errors, RegistryError{
				File:    fullPath,
				Message: err.Error(),
				Err:     err,
			})
			continue
		}

		raw, readErr := os.ReadFile(fullPath)
		if readErr != nil {
			res.Errors = append(res.Errors, RegistryError{
				File:    fullPath,
				Message: fmt.Sprintf("read file: %v", readErr),
				Err:     readErr,
			})
			continue
		}

		m, partialID, parseErr := parseAgentManifestForPlatform(raw, fullPath, goos, goarch)
		if parseErr != nil {
			res.Errors = append(res.Errors, RegistryError{
				File:    fullPath,
				AgentID: partialID,
				Message: parseErr.Error(),
				Err:     parseErr,
			})
			continue
		}
		parsed = append(parsed, m)
	}

	// Isolate duplicate IDs deterministically: if two or more files declare the
	// same ID (case-insensitive), reject all conflicting files so neither silently
	// shadows the other and built-in/other valid agents stay unaffected.
	byID := make(map[string][]AgentManifest, len(parsed))
	for _, m := range parsed {
		key := strings.ToLower(m.ID)
		byID[key] = append(byID[key], m)
	}

	for _, m := range parsed {
		key := strings.ToLower(m.ID)
		group := byID[key]
		if len(group) > 1 {
			peers := make([]string, 0, len(group)-1)
			for _, other := range group {
				if other.SourceFile != m.SourceFile {
					peers = append(peers, filepath.Base(other.SourceFile))
				}
			}
			slices.Sort(peers)
			dupErr := fmt.Errorf("duplicate agent id %q conflicts with %s", m.ID, strings.Join(peers, ", "))
			res.Errors = append(res.Errors, RegistryError{
				File:    m.SourceFile,
				AgentID: m.ID,
				Message: dupErr.Error(),
				Err:     dupErr,
			})
			continue
		}
		res.Manifests = append(res.Manifests, m)
	}

	return res
}

// ParseAgentManifest parses and strictly validates a single standard ACP Agent
// Registry agent.json document (with optional Dorothy quirk overlay fields).
func ParseAgentManifest(raw []byte, sourceFile string) (AgentManifest, error) {
	m, _, err := parseAgentManifestForPlatform(raw, sourceFile, runtime.GOOS, runtime.GOARCH)
	return m, err
}

func parseAgentManifestForPlatform(raw []byte, sourceFile, goos, goarch string) (AgentManifest, string, error) {
	if len(raw) > maxAgentManifestBytes {
		return AgentManifest{}, "", fmt.Errorf("manifest size %d exceeds limit of %d bytes", len(raw), maxAgentManifestBytes)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return AgentManifest{}, "", errors.New("manifest must be a JSON object")
	}

	// Best-effort ID extraction so validation errors still report which agent ID failed.
	var idProbe struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(trimmed, &idProbe)
	partialID := strings.TrimSpace(idProbe.ID)

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()

	var doc rawAgentManifest
	if err := dec.Decode(&doc); err != nil {
		return AgentManifest{}, partialID, fmt.Errorf("invalid agent.json: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return AgentManifest{}, partialID, errors.New("invalid agent.json: unexpected trailing content after JSON object")
	}

	m, err := validateAndNormalizeManifest(doc, sourceFile, goos, goarch)
	if err != nil {
		return AgentManifest{}, partialID, err
	}
	return m, m.ID, nil
}

func validateAndNormalizeManifest(doc rawAgentManifest, sourceFile, goos, goarch string) (AgentManifest, error) {
	id := strings.TrimSpace(doc.ID)
	if id == "" {
		return AgentManifest{}, errors.New("field \"id\" is required")
	}
	if len(id) > maxAgentIDLen || !validAgentIDRe.MatchString(id) {
		return AgentManifest{}, fmt.Errorf("field \"id\" (%q) must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$", id)
	}
	if strings.EqualFold(id, string(model.HarnessCustom)) {
		return AgentManifest{}, fmt.Errorf("field \"id\" cannot use reserved value %q", model.HarnessCustom)
	}

	_, isBuiltin := LookupCatalogAgent(model.HarnessKind(id))

	name := strings.TrimSpace(doc.Name)
	if err := validateSingleLineText("name", name, maxAgentNameRunes); err != nil {
		return AgentManifest{}, err
	}
	if !isBuiltin && name == "" {
		return AgentManifest{}, errors.New("field \"name\" is required for external agents")
	}

	if err := validateSingleLineText("$schema", doc.Schema, maxAgentMetaLongLen); err != nil {
		return AgentManifest{}, err
	}
	if err := validateSingleLineText("version", doc.Version, maxAgentMetaShortLen); err != nil {
		return AgentManifest{}, err
	}
	if strings.ContainsRune(doc.Description, '\x00') {
		return AgentManifest{}, errors.New("field \"description\" must not contain NUL bytes")
	}
	if utf8.RuneCountInString(doc.Description) > maxAgentMetaLongLen {
		return AgentManifest{}, fmt.Errorf("field \"description\" exceeds max length of %d runes", maxAgentMetaLongLen)
	}
	if err := validateSingleLineText("repository", doc.Repository, maxAgentMetaLongLen); err != nil {
		return AgentManifest{}, err
	}
	if err := validateSingleLineText("license", doc.License, maxAgentMetaShortLen); err != nil {
		return AgentManifest{}, err
	}
	if err := validateSingleLineText("icon", doc.Icon, maxAgentMetaLongLen); err != nil {
		return AgentManifest{}, err
	}

	if len(doc.Authors) > maxAgentAuthors {
		return AgentManifest{}, fmt.Errorf("field \"authors\" exceeds limit of %d entries", maxAgentAuthors)
	}
	authors := make([]string, 0, len(doc.Authors))
	for i, a := range doc.Authors {
		trimmed := strings.TrimSpace(a)
		if trimmed == "" {
			return AgentManifest{}, fmt.Errorf("field \"authors[%d]\" must not be empty", i)
		}
		if err := validateSingleLineText(fmt.Sprintf("authors[%d]", i), trimmed, maxAgentAuthorRunes); err != nil {
			return AgentManifest{}, err
		}
		authors = append(authors, trimmed)
	}

	topEnv, err := validateManifestEnv("env", doc.Env)
	if err != nil {
		return AgentManifest{}, err
	}

	// Validate explicit command / args if provided.
	var explicitCmd []string
	if doc.Command.set {
		if len(doc.Command.argv) == 0 {
			return AgentManifest{}, errors.New("field \"command\" must not be empty")
		}
		bin := strings.TrimSpace(doc.Command.argv[0])
		if err := validateExecutableRef("command", bin, false); err != nil {
			return AgentManifest{}, err
		}
		extraArgs := make([]string, 0, len(doc.Command.argv)-1+len(doc.Args))
		extraArgs = append(extraArgs, doc.Command.argv[1:]...)
		extraArgs = append(extraArgs, doc.Args...)
		validArgs, argErr := validateManifestArgs("args", extraArgs)
		if argErr != nil {
			return AgentManifest{}, argErr
		}
		explicitCmd = append([]string{bin}, validArgs...)
	} else if len(doc.Args) > 0 {
		return AgentManifest{}, errors.New("field \"args\" requires \"command\" to be set")
	}

	// Validate distribution metadata (never downloaded or executed via npx/uvx).
	var dist *AgentDistribution
	var distCmd []string
	var distEnv map[string]string
	if doc.Distribution != nil {
		var dErr error
		dist, distCmd, distEnv, dErr = validateAndResolveDistribution(doc.Distribution, goos, goarch)
		if dErr != nil {
			return AgentManifest{}, dErr
		}
	}

	resolvedCmd := explicitCmd
	hasCommand := len(explicitCmd) > 0
	if !hasCommand && len(distCmd) > 0 {
		resolvedCmd = distCmd
		hasCommand = true
	}

	if !isBuiltin && !hasCommand && (dist == nil || len(dist.Binary) == 0) {
		return AgentManifest{}, errors.New("external agent must declare \"command\" or a non-empty \"distribution\"")
	}

	// Merge distribution env underneath explicit top-level env.
	mergedEnv := mergeEnvMaps(distEnv, topEnv)

	// Merge Dorothy quirk overlay fields from top-level, dorothy, or extensions["ai.dorothy"].
	quirks, err := collectDorothyQuirks(doc)
	if err != nil {
		return AgentManifest{}, err
	}

	out := AgentManifest{
		Schema:       strings.TrimSpace(doc.Schema),
		ID:           id,
		Name:         name,
		Version:      strings.TrimSpace(doc.Version),
		Description:  strings.TrimSpace(doc.Description),
		Repository:   strings.TrimSpace(doc.Repository),
		Authors:      authors,
		License:      strings.TrimSpace(doc.License),
		Icon:         strings.TrimSpace(doc.Icon),
		Command:      resolvedCmd,
		HasCommand:   hasCommand,
		Distribution: dist,
		Env:          mergedEnv,
		SourceFile:   sourceFile,
	}

	if quirks.Fallbacks != nil {
		fbs, fbErr := validateManifestFallbacks(*quirks.Fallbacks)
		if fbErr != nil {
			return AgentManifest{}, fbErr
		}
		out.Fallbacks = fbs
		out.HasFallbacks = true
	}

	if quirks.AutoModeID != nil {
		val, qErr := validateQuirkIdentifier("auto_mode_id", *quirks.AutoModeID)
		if qErr != nil {
			return AgentManifest{}, qErr
		}
		out.AutoModeID = &val
	}

	if quirks.PreferredAutoModes != nil {
		modes, qErr := validatePreferredAutoModes(*quirks.PreferredAutoModes)
		if qErr != nil {
			return AgentManifest{}, qErr
		}
		out.PreferredAutoModes = modes
		out.HasPreferredAutoModes = true
	}

	if quirks.ModelOptionID != nil {
		val, qErr := validateQuirkIdentifier("model_option_id", *quirks.ModelOptionID)
		if qErr != nil {
			return AgentManifest{}, qErr
		}
		out.ModelOptionID = &val
	}

	if quirks.EffortOptID != nil {
		val, qErr := validateQuirkIdentifier("effort_opt_id", *quirks.EffortOptID)
		if qErr != nil {
			return AgentManifest{}, qErr
		}
		out.EffortOptID = &val
	}

	if quirks.EnvPassthrough != nil {
		pt, qErr := validateEnvPassthrough(*quirks.EnvPassthrough)
		if qErr != nil {
			return AgentManifest{}, qErr
		}
		out.EnvPassthrough = pt
		out.HasEnvPassthrough = true
	}

	return out, nil
}

func collectDorothyQuirks(doc rawAgentManifest) (rawDorothyQuirks, error) {
	top := rawDorothyQuirks{
		Fallbacks:          doc.Fallbacks,
		AutoModeID:         doc.AutoModeID,
		PreferredAutoModes: doc.PreferredAutoModes,
		ModelOptionID:      doc.ModelOptionID,
		EffortOptID:        doc.EffortOptID,
		EnvPassthrough:     doc.EnvPassthrough,
	}

	var ext *rawDorothyQuirks
	if doc.Extensions != nil {
		ext = doc.Extensions.Dorothy
	}

	sources := []*rawDorothyQuirks{&top, doc.Dorothy, ext}
	var merged rawDorothyQuirks
	for _, src := range sources {
		if src == nil {
			continue
		}
		if src.Fallbacks != nil {
			if merged.Fallbacks != nil {
				return rawDorothyQuirks{}, errors.New("field \"fallbacks\" specified in multiple sections")
			}
			merged.Fallbacks = src.Fallbacks
		}
		if src.AutoModeID != nil {
			if merged.AutoModeID != nil {
				return rawDorothyQuirks{}, errors.New("field \"auto_mode_id\" specified in multiple sections")
			}
			merged.AutoModeID = src.AutoModeID
		}
		if src.PreferredAutoModes != nil {
			if merged.PreferredAutoModes != nil {
				return rawDorothyQuirks{}, errors.New("field \"preferred_auto_modes\" specified in multiple sections")
			}
			merged.PreferredAutoModes = src.PreferredAutoModes
		}
		if src.ModelOptionID != nil {
			if merged.ModelOptionID != nil {
				return rawDorothyQuirks{}, errors.New("field \"model_option_id\" specified in multiple sections")
			}
			merged.ModelOptionID = src.ModelOptionID
		}
		if src.EffortOptID != nil {
			if merged.EffortOptID != nil {
				return rawDorothyQuirks{}, errors.New("field \"effort_opt_id\" specified in multiple sections")
			}
			merged.EffortOptID = src.EffortOptID
		}
		if src.EnvPassthrough != nil {
			if merged.EnvPassthrough != nil {
				return rawDorothyQuirks{}, errors.New("field \"env_passthrough\" specified in multiple sections")
			}
			merged.EnvPassthrough = src.EnvPassthrough
		}
	}
	return merged, nil
}

func validateAndResolveDistribution(in *AgentDistribution, goos, goarch string) (*AgentDistribution, []string, map[string]string, error) {
	if in == nil {
		return nil, nil, nil, nil
	}
	if len(in.Binary) == 0 && in.NPX == nil && in.UVX == nil {
		return nil, nil, nil, errors.New("field \"distribution\" must specify at least one of \"binary\", \"npx\", or \"uvx\"")
	}

	out := &AgentDistribution{}
	if len(in.Binary) > 0 {
		out.Binary = make(map[string]BinaryDistributionTarget, len(in.Binary))
		for targetKey, tgt := range in.Binary {
			tk := strings.TrimSpace(targetKey)
			if tk == "" || !validTargetKeyRe.MatchString(tk) {
				return nil, nil, nil, fmt.Errorf("distribution.binary target key %q is invalid", targetKey)
			}
			if err := validateSingleLineText("distribution.binary."+tk+".archive", tgt.Archive, maxAgentArchiveLen); err != nil {
				return nil, nil, nil, err
			}
			if s := strings.TrimSpace(tgt.SHA256); s != "" && !validSHA256HexRe.MatchString(s) {
				return nil, nil, nil, fmt.Errorf("distribution.binary.%s.sha256 must be a 64-character hex digest", tk)
			}
			cmd := strings.TrimSpace(tgt.Cmd)
			if err := validateExecutableRef("distribution.binary."+tk+".cmd", cmd, true); err != nil {
				return nil, nil, nil, err
			}
			args, err := validateManifestArgs("distribution.binary."+tk+".args", tgt.Args)
			if err != nil {
				return nil, nil, nil, err
			}
			env, err := validateManifestEnv("distribution.binary."+tk+".env", tgt.Env)
			if err != nil {
				return nil, nil, nil, err
			}
			out.Binary[tk] = BinaryDistributionTarget{
				Archive: strings.TrimSpace(tgt.Archive),
				SHA256:  strings.TrimSpace(tgt.SHA256),
				Cmd:     cmd,
				Args:    args,
				Env:     env,
			}
		}
	}

	if in.NPX != nil {
		pkg, err := validatePackageDistribution("distribution.npx", in.NPX)
		if err != nil {
			return nil, nil, nil, err
		}
		out.NPX = pkg
	}

	if in.UVX != nil {
		pkg, err := validatePackageDistribution("distribution.uvx", in.UVX)
		if err != nil {
			return nil, nil, nil, err
		}
		out.UVX = pkg
	}

	// Resolve local-only launch command (NEVER invokes npx/uvx or downloads archives).
	if len(out.Binary) > 0 {
		for _, wantKey := range currentPlatformTargetKeys(goos, goarch) {
			if tgt, ok := lookupPlatformTarget(out.Binary, wantKey); ok {
				localCmd := normalizeLocalDistributionCmd(tgt.Cmd)
				argv := append([]string{localCmd}, cloneStrings(tgt.Args)...)
				return out, argv, cloneStringMap(tgt.Env), nil
			}
		}
	}
	if out.NPX != nil {
		if bin, ok := localBinFromPackage(out.NPX.Package); ok {
			argv := append([]string{bin}, cloneStrings(out.NPX.Args)...)
			return out, argv, cloneStringMap(out.NPX.Env), nil
		}
	}
	if out.UVX != nil {
		if bin, ok := localBinFromPackage(out.UVX.Package); ok {
			argv := append([]string{bin}, cloneStrings(out.UVX.Args)...)
			return out, argv, cloneStringMap(out.UVX.Env), nil
		}
	}

	return out, nil, nil, nil
}

func validatePackageDistribution(field string, in *PackageDistribution) (*PackageDistribution, error) {
	pkg := strings.TrimSpace(in.Package)
	if pkg == "" {
		return nil, fmt.Errorf("%s.package is required", field)
	}
	if len(pkg) > maxAgentPackageLen || strings.ContainsAny(pkg, "\x00\r\n \t") {
		return nil, fmt.Errorf("%s.package %q contains invalid whitespace or control characters", field, pkg)
	}
	if strings.HasPrefix(pkg, "-") || strings.Contains(pkg, "..") {
		return nil, fmt.Errorf("%s.package %q is invalid", field, pkg)
	}
	if _, ok := localBinFromPackage(pkg); !ok {
		return nil, fmt.Errorf("%s.package %q does not yield a valid local executable name", field, pkg)
	}
	args, err := validateManifestArgs(field+".args", in.Args)
	if err != nil {
		return nil, err
	}
	env, err := validateManifestEnv(field+".env", in.Env)
	if err != nil {
		return nil, err
	}
	return &PackageDistribution{
		Package: pkg,
		Args:    args,
		Env:     env,
	}, nil
}

// localBinFromPackage extracts a safe local executable name from an npm or PyPI
// package specifier (e.g. "@scope/my-acp@1.2.3" -> "my-acp", "my-tool[acp]==0.4" -> "my-tool").
// Dorothy uses this solely to detect locally pre-installed CLIs and never invokes npx/uvx.
func localBinFromPackage(pkg string) (string, bool) {
	s := strings.TrimSpace(pkg)
	if s == "" {
		return "", false
	}
	if strings.HasPrefix(s, "@") {
		slash := strings.IndexByte(s, '/')
		if slash <= 1 || slash >= len(s)-1 {
			return "", false
		}
		s = s[slash+1:]
	}
	if idx := strings.IndexAny(s, "@[=<>!~;"); idx >= 0 {
		s = s[:idx]
	}
	s = strings.TrimSpace(s)
	if s == "" || !safeCmdNameRe.MatchString(s) || strings.Contains(s, "..") {
		return "", false
	}
	return s, true
}

func currentPlatformTargetKeys(goos, goarch string) []string {
	switch goos {
	case "windows":
		switch goarch {
		case "arm64":
			return []string{"windows-aarch64", "aarch64-pc-windows-msvc", "windows-arm64"}
		default:
			return []string{"windows-x86_64", "x86_64-pc-windows-msvc", "windows-amd64"}
		}
	case "darwin":
		switch goarch {
		case "arm64":
			return []string{"darwin-aarch64", "aarch64-apple-darwin", "darwin-arm64"}
		default:
			return []string{"darwin-x86_64", "x86_64-apple-darwin", "darwin-amd64"}
		}
	default:
		switch goarch {
		case "arm64":
			return []string{"linux-aarch64", "aarch64-unknown-linux-gnu", "linux-arm64"}
		default:
			return []string{"linux-x86_64", "x86_64-unknown-linux-gnu", "linux-amd64"}
		}
	}
}

func lookupPlatformTarget(targets map[string]BinaryDistributionTarget, want string) (BinaryDistributionTarget, bool) {
	if tgt, ok := targets[want]; ok {
		return tgt, true
	}
	for k, tgt := range targets {
		if strings.EqualFold(k, want) {
			return tgt, true
		}
	}
	return BinaryDistributionTarget{}, false
}

// normalizeLocalDistributionCmd converts standard archive-relative "./bin/agent"
// entries into a safe local binary lookup name ("agent") while preserving absolute
// or ~/ paths so Dorothy never executes relative to CWD or downloads archives.
func normalizeLocalDistributionCmd(cmd string) string {
	c := strings.TrimSpace(cmd)
	if strings.HasPrefix(c, "./") || strings.HasPrefix(c, `.\`) {
		norm := strings.ReplaceAll(c, `\`, "/")
		return filepath.Base(norm)
	}
	return c
}

func validateExecutableRef(field, cmd string, allowDotSlash bool) error {
	if cmd == "" {
		return fmt.Errorf("field %q is required", field)
	}
	if len(cmd) > maxAgentMetaLongLen {
		return fmt.Errorf("field %q exceeds max length of %d bytes", field, maxAgentMetaLongLen)
	}
	if strings.ContainsAny(cmd, "\x00\r\n") {
		return fmt.Errorf("field %q must not contain control characters", field)
	}
	if hasPathTraversal(cmd) {
		return fmt.Errorf("field %q must not contain path traversal segments", field)
	}
	if allowDotSlash && (strings.HasPrefix(cmd, "./") || strings.HasPrefix(cmd, `.\`)) {
		base := normalizeLocalDistributionCmd(cmd)
		if base == "" || base == "." || base == ".." || !safeCmdNameRe.MatchString(base) {
			return fmt.Errorf("field %q (%q) must resolve to a safe executable name", field, cmd)
		}
		return nil
	}
	isAbs := strings.HasPrefix(cmd, "/") || strings.HasPrefix(cmd, "~/") || strings.HasPrefix(cmd, `~\`) || winAbsPathRe.MatchString(cmd)
	if !isAbs && (strings.ContainsAny(cmd, " \t") || !safeCmdNameRe.MatchString(cmd)) {
		return fmt.Errorf("field %q (%q) must be a program name, absolute path, or ~/path", field, cmd)
	}
	return nil
}

func hasPathTraversal(p string) bool {
	norm := strings.ReplaceAll(p, `\`, "/")
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func validateManifestArgs(field string, in []string) ([]string, error) {
	if len(in) > maxAgentArgs {
		return nil, fmt.Errorf("field %q exceeds limit of %d arguments", field, maxAgentArgs)
	}
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(in))
	for i, arg := range in {
		if strings.ContainsAny(arg, "\x00\r\n") {
			return nil, fmt.Errorf("field \"%s[%d]\" must not contain newlines or NUL bytes", field, i)
		}
		if len(arg) > maxAgentArgLen {
			return nil, fmt.Errorf("field \"%s[%d]\" exceeds max length of %d bytes", field, i, maxAgentArgLen)
		}
		out = append(out, arg)
	}
	return out, nil
}

func validateManifestFallbacks(in [][]string) ([][]string, error) {
	if len(in) > maxAgentFallbacks {
		return nil, fmt.Errorf("field \"fallbacks\" exceeds limit of %d entries", maxAgentFallbacks)
	}
	if len(in) == 0 {
		return nil, nil
	}
	out := make([][]string, 0, len(in))
	for i, fb := range in {
		if len(fb) == 0 {
			return nil, fmt.Errorf("field \"fallbacks[%d]\" must not be empty", i)
		}
		bin := strings.TrimSpace(fb[0])
		if err := validateExecutableRef(fmt.Sprintf("fallbacks[%d][0]", i), bin, false); err != nil {
			return nil, err
		}
		args, err := validateManifestArgs(fmt.Sprintf("fallbacks[%d]", i), fb[1:])
		if err != nil {
			return nil, err
		}
		entry := make([]string, 0, 1+len(args))
		entry = append(entry, bin)
		entry = append(entry, args...)
		out = append(out, entry)
	}
	return out, nil
}

func validateQuirkIdentifier(field, raw string) (string, error) {
	if strings.ContainsAny(raw, "\x00\r\n\t") {
		return "", fmt.Errorf("field %q must not contain control characters", field)
	}
	trimmed := strings.TrimSpace(raw)
	if raw != "" && trimmed == "" {
		return "", fmt.Errorf("field %q must not be whitespace-only", field)
	}
	if len(trimmed) > maxAgentQuirkLen {
		return "", fmt.Errorf("field %q exceeds max length of %d bytes", field, maxAgentQuirkLen)
	}
	return trimmed, nil
}

func validatePreferredAutoModes(in []string) ([]string, error) {
	if len(in) > maxAgentPreferredAutoModes {
		return nil, fmt.Errorf("field \"preferred_auto_modes\" exceeds limit of %d entries", maxAgentPreferredAutoModes)
	}
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for i, raw := range in {
		val, err := validateQuirkIdentifier(fmt.Sprintf("preferred_auto_modes[%d]", i), raw)
		if err != nil {
			return nil, err
		}
		if val == "" {
			return nil, fmt.Errorf("field \"preferred_auto_modes[%d]\" must not be empty", i)
		}
		if _, dup := seen[val]; dup {
			continue
		}
		seen[val] = struct{}{}
		out = append(out, val)
	}
	return out, nil
}

func validateManifestEnv(field string, in map[string]string) (map[string]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > maxAgentEnvEntries {
		return nil, fmt.Errorf("field %q exceeds limit of %d entries", field, maxAgentEnvEntries)
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		key := strings.TrimSpace(k)
		if key == "" || len(key) > maxAgentEnvKeyLen || !validEnvKeyRe.MatchString(key) {
			return nil, fmt.Errorf("field %q contains invalid environment variable name %q", field, k)
		}
		if isReservedDorothyEnvKey(key) {
			return nil, fmt.Errorf("field %q cannot declare reserved Dorothy environment variable %q", field, key)
		}
		if hasDroppedHostEnvPrefix(key) {
			return nil, fmt.Errorf("field %q cannot declare host-restricted prefix environment variable %q", field, key)
		}
		if strings.ContainsAny(v, "\x00\r\n") {
			return nil, fmt.Errorf("field \"%s.%s\" value must not contain control characters", field, key)
		}
		if len(v) > maxAgentEnvValLen {
			return nil, fmt.Errorf("field \"%s.%s\" value exceeds max length of %d bytes", field, key, maxAgentEnvValLen)
		}
		out[key] = v
	}
	return out, nil
}

func validateEnvPassthrough(in []string) ([]string, error) {
	if len(in) > maxAgentPassthroughEntries {
		return nil, fmt.Errorf("field \"env_passthrough\" exceeds limit of %d entries", maxAgentPassthroughEntries)
	}
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for i, raw := range in {
		key := strings.TrimSpace(raw)
		if key == "" || len(key) > maxAgentEnvKeyLen || !validEnvKeyRe.MatchString(key) {
			return nil, fmt.Errorf("field \"env_passthrough[%d]\" (%q) is not a valid environment variable name", i, raw)
		}
		if isDroppedHostEnvKey(key) {
			return nil, fmt.Errorf("field \"env_passthrough[%d]\" (%q) is forbidden by default host credential stripping policy", i, key)
		}
		if isReservedDorothyEnvKey(key) {
			return nil, fmt.Errorf("field \"env_passthrough[%d]\" (%q) cannot passthrough reserved Dorothy environment variable", i, key)
		}
		upper := strings.ToUpper(key)
		if _, dup := seen[upper]; dup {
			continue
		}
		seen[upper] = struct{}{}
		out = append(out, key)
	}
	return out, nil
}

func validateSingleLineText(field, val string, maxRunes int) error {
	if strings.ContainsAny(val, "\x00\r\n") {
		return fmt.Errorf("field %q must not contain newlines or NUL bytes", field)
	}
	if utf8.RuneCountInString(val) > maxRunes {
		return fmt.Errorf("field %q exceeds max length of %d runes", field, maxRunes)
	}
	return nil
}

// isReservedDorothyEnvKey reports whether key is a Dorothy internal IPC/auth
// environment variable that external manifests must never override or passthrough.
func isReservedDorothyEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return true
	}
	if model.IsForbiddenCapabilityCredentialEnv(upper) {
		return true
	}
	if strings.HasPrefix(upper, "DOROTHY_LOCAL_") || strings.HasPrefix(upper, "DOROTHY_INTERNAL") {
		return true
	}
	return false
}

// MergeCatalog overlays validated external AgentManifest entries onto builtins by ID
// (case-insensitive). Local manifests can selectively override quirks on built-in
// agents while adding new external ACP agents cleanly.
func MergeCatalog(builtins []CatalogAgent, manifests []AgentManifest) []CatalogAgent {
	out := make([]CatalogAgent, len(builtins))
	idxByID := make(map[string]int, len(builtins)+len(manifests))
	for i, item := range builtins {
		out[i] = cloneCatalogAgent(item)
		idxByID[strings.ToLower(string(item.ID))] = i
	}

	sorted := make([]AgentManifest, len(manifests))
	copy(sorted, manifests)
	slices.SortFunc(sorted, func(a, b AgentManifest) int {
		return cmp.Compare(strings.ToLower(a.ID), strings.ToLower(b.ID))
	})

	for _, m := range sorted {
		key := strings.ToLower(strings.TrimSpace(m.ID))
		if idx, exists := idxByID[key]; exists {
			base := out[idx]
			if m.Name != "" {
				base.Name = m.Name
			}
			if m.HasCommand {
				base.Command = cloneStrings(m.Command)
			}
			if m.HasFallbacks {
				base.Fallbacks = cloneStringSlices(m.Fallbacks)
			}
			if len(m.Env) > 0 {
				base.Env = mergeEnvMaps(base.Env, m.Env)
			}
			if m.HasEnvPassthrough {
				base.EnvPassthrough = cloneStrings(m.EnvPassthrough)
			}
			if m.AutoModeID != nil {
				base.AutoModeID = *m.AutoModeID
			}
			if m.HasPreferredAutoModes {
				base.PreferredAutoModes = cloneStrings(m.PreferredAutoModes)
			}
			if m.ModelOptionID != nil {
				base.ModelOptionID = *m.ModelOptionID
			}
			if m.EffortOptID != nil {
				base.EffortOptID = *m.EffortOptID
			}
			if m.Distribution != nil {
				base.Distribution = cloneAgentDistribution(m.Distribution)
			}
			base.SourceFile = m.SourceFile
			out[idx] = base
			continue
		}

		modelOptID := "model"
		if m.ModelOptionID != nil {
			modelOptID = *m.ModelOptionID
		}
		autoModeID := ""
		if m.AutoModeID != nil {
			autoModeID = *m.AutoModeID
		}
		effortOptID := ""
		if m.EffortOptID != nil {
			effortOptID = *m.EffortOptID
		}

		spec := CatalogAgent{
			ID:                 model.HarnessKind(m.ID),
			Name:               m.Name,
			Command:            cloneStrings(m.Command),
			Fallbacks:          cloneStringSlices(m.Fallbacks),
			Env:                cloneStringMap(m.Env),
			EnvPassthrough:     cloneStrings(m.EnvPassthrough),
			AutoModeID:         autoModeID,
			PreferredAutoModes: cloneStrings(m.PreferredAutoModes),
			ModelOptionID:      modelOptID,
			EffortOptID:        effortOptID,
			Distribution:       cloneAgentDistribution(m.Distribution),
			SourceFile:         m.SourceFile,
			External:           true,
		}
		idxByID[key] = len(out)
		out = append(out, spec)
	}

	return out
}

// CatalogWithRegistry returns the built-in 23-agent catalog merged with all valid
// agent.json manifests in agentsDir, plus any isolated per-file registry errors.
func CatalogWithRegistry(agentsDir string) ([]CatalogAgent, []RegistryError) {
	builtins := BuiltinCatalog()
	if strings.TrimSpace(agentsDir) == "" {
		return builtins, nil
	}
	loaded := LoadAgentRegistry(agentsDir)
	return MergeCatalog(builtins, loaded.Manifests), loaded.Errors
}

// LookupCatalogAgentInDir looks up id in the merged catalog (built-ins + agentsDir).
func LookupCatalogAgentInDir(agentsDir string, id model.HarnessKind) (CatalogAgent, bool, []RegistryError) {
	catalog, errs := CatalogWithRegistry(agentsDir)
	norm := strings.ToLower(strings.TrimSpace(string(id)))
	for _, item := range catalog {
		if strings.EqualFold(string(item.ID), norm) {
			return cloneCatalogAgent(item), true, errs
		}
	}
	return CatalogAgent{}, false, errs
}

func cloneStringSlices(in [][]string) [][]string {
	if len(in) == 0 {
		return nil
	}
	out := make([][]string, len(in))
	for i, s := range in {
		out[i] = cloneStrings(s)
	}
	return out
}

func cloneAgentDistribution(in *AgentDistribution) *AgentDistribution {
	if in == nil {
		return nil
	}
	out := &AgentDistribution{}
	if len(in.Binary) > 0 {
		out.Binary = make(map[string]BinaryDistributionTarget, len(in.Binary))
		for k, v := range in.Binary {
			out.Binary[k] = BinaryDistributionTarget{
				Archive: v.Archive,
				SHA256:  v.SHA256,
				Cmd:     v.Cmd,
				Args:    cloneStrings(v.Args),
				Env:     cloneStringMap(v.Env),
			}
		}
	}
	if in.NPX != nil {
		out.NPX = &PackageDistribution{
			Package: in.NPX.Package,
			Args:    cloneStrings(in.NPX.Args),
			Env:     cloneStringMap(in.NPX.Env),
		}
	}
	if in.UVX != nil {
		out.UVX = &PackageDistribution{
			Package: in.UVX.Package,
			Args:    cloneStrings(in.UVX.Args),
			Env:     cloneStringMap(in.UVX.Env),
		}
	}
	return out
}
