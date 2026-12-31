package capability

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"dorothy/internal/model"
)

const (
	// AgentPluginsV110PluginSchema is the canonical local identifier for Agent Plugins Spec v1.1.0 plugin.json.
	// Per spec, clients validate against built-in local rules and never fetch $schema over the network.
	AgentPluginsV110PluginSchema = "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json"
	// AgentPluginsV110MCPSchema is the canonical local identifier for Agent Plugins Spec v1.1.0 mcp.json.
	AgentPluginsV110MCPSchema = "https://agent-plugins.org/schemas/1.1.0/mcp.schema.json"

	dorothyExtensionNamespace = "ai.dorothy"
	maxPluginManifestBytes    = 1 << 20 // 1 MiB
	hooksIgnoreNoticeText     = "hooks.json detected and explicitly ignored (Dorothy never parses, registers, or executes external plugin hooks)"
	skillsHintNoticeText      = "Skill files are listed as read-only path hints only; Dorothy Core does not scan, inject, or take over harness configurations"
)

var (
	validPluginNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	exactEnvBracedRe  = regexp.MustCompile(`^\$\{([A-Za-z_][A-Za-z0-9_]*)\}$`)
	exactEnvBareRe    = regexp.MustCompile(`^\$([A-Za-z_][A-Za-z0-9_]*)$`)
	placeholderScanRe = regexp.MustCompile(`\$\{([^}]*)\}`)
)

// PluginImportOptions configures one-way local plugin directory translation.
type PluginImportOptions struct {
	// Workspace optionally binds all translated connections to a Dorothy workspace scope.
	Workspace string
	// Renames optionally overrides mcpServers keys to explicit Dorothy connection aliases.
	// Keys are matched case-insensitively against mcp.json server names.
	Renames map[string]string
}

// PluginValidationIssue describes one field-level schema or security validation error.
type PluginValidationIssue struct {
	File    string `json:"file"`
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (i PluginValidationIssue) String() string {
	if i.Field != "" {
		return fmt.Sprintf("%s: %s: %s", i.File, i.Field, i.Message)
	}
	return fmt.Sprintf("%s: %s", i.File, i.Message)
}

// PluginImportValidationError aggregates one or more field-level validation issues.
type PluginImportValidationError struct {
	Issues []PluginValidationIssue
}

func (e *PluginImportValidationError) Error() string {
	if len(e.Issues) == 0 {
		return "plugin import validation failed"
	}
	parts := make([]string, len(e.Issues))
	for idx, issue := range e.Issues {
		parts[idx] = issue.String()
	}
	return strings.Join(parts, "; ")
}

// PluginAuthor holds the closed-schema author metadata from plugin.json.
type PluginAuthor struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
	URL   string `json:"url,omitempty"`
}

// PluginManifestSummary captures validated metadata from Agent Plugins Spec v1.1.0 plugin.json.
type PluginManifestSummary struct {
	Schema            string        `json:"$schema"`
	Name              string        `json:"name"`
	DisplayName       string        `json:"display_name,omitempty"`
	Version           string        `json:"version,omitempty"`
	Description       string        `json:"description,omitempty"`
	Author            *PluginAuthor `json:"author,omitempty"`
	Homepage          string        `json:"homepage,omitempty"`
	Repository        string        `json:"repository,omitempty"`
	License           string        `json:"license,omitempty"`
	PrivacyPolicyURL  string        `json:"privacy_policy_url,omitempty"`
	TermsOfServiceURL string        `json:"terms_of_service_url,omitempty"`
	Keywords          []string      `json:"keywords,omitempty"`
}

// DorothyDisplayMetadata holds optional lightweight display-only metadata from
// plugin.json extensions["ai.dorothy"]. It is used strictly for preview/display
// and is never persisted as a plugin runtime object.
type DorothyDisplayMetadata struct {
	DisplayName string `json:"display_name,omitempty"`
	Description string `json:"description,omitempty"`
	Icon        string `json:"icon,omitempty"`
	Category    string `json:"category,omitempty"`
	Summary     string `json:"summary,omitempty"`
}

// PluginSkillHint identifies a local skills/*/SKILL.md file as a read-only user hint.
type PluginSkillHint struct {
	Name         string `json:"name"`
	RelativePath string `json:"relative_path"`
	Path         string `json:"path"`
}

// PlannedPluginConnection pairs an original mcp.json server key with the exact
// normalized model.CapabilityConnectionConfig that will be sent to POST /v1/apps/register.
type PlannedPluginConnection struct {
	SourceServer string                           `json:"source_server"`
	Config       model.CapabilityConnectionConfig `json:"config"`
}

// PluginImportPlan is the complete deterministic, one-way translation result for
// a local Agent Plugins Spec v1.1.0 directory prior to user confirmation and registration.
type PluginImportPlan struct {
	SourceDir         string                    `json:"source_dir"`
	Plugin            PluginManifestSummary     `json:"plugin"`
	DorothyDisplay    *DorothyDisplayMetadata   `json:"dorothy_display,omitempty"`
	Connections       []PlannedPluginConnection `json:"connections"`
	HooksIgnored      bool                      `json:"hooks_ignored"`
	HooksIgnoreNotice string                    `json:"hooks_ignore_notice,omitempty"`
	SkillHints        []PluginSkillHint         `json:"skill_hints,omitempty"`
	SkillsHintNotice  string                    `json:"skills_hint_notice,omitempty"`
	Warnings          []string                  `json:"warnings,omitempty"`
}

// InspectAgentPluginDir reads a local Agent Plugins Spec v1.1.0 directory strictly client-side,
// validates closed schemas for plugin.json and mcp.json, translates MCP servers into exact
// model.CapabilityConnectionConfig entries (never persisting plaintext secrets), explicitly
// ignores hooks.json without parsing or executing it, and collects read-only skills/*/SKILL.md
// path hints without scanning or touching any harness configuration.
func InspectAgentPluginDir(localDir string, opts PluginImportOptions) (*PluginImportPlan, error) {
	trimmedDir := strings.TrimSpace(localDir)
	if trimmedDir == "" {
		return nil, &PluginImportValidationError{
			Issues: []PluginValidationIssue{{
				File:    "directory",
				Field:   "path",
				Code:    "missing_directory",
				Message: "local plugin directory path is required",
			}},
		}
	}

	absRoot, err := filepath.Abs(trimmedDir)
	if err != nil {
		return nil, fmt.Errorf("resolve plugin directory %q: %w", localDir, err)
	}
	st, err := os.Stat(absRoot)
	if err != nil {
		return nil, fmt.Errorf("stat plugin directory %q: %w", absRoot, err)
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("plugin path %q is not a directory", absRoot)
	}
	evalRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve canonical plugin directory %q: %w", absRoot, err)
	}

	// 1. Strictly parse and validate plugin.json (closed v1.1.0 schema).
	pluginRaw, err := readRegularRootFile(evalRoot, "plugin.json", maxPluginManifestBytes)
	if err != nil {
		return nil, err
	}
	manifest, displayMeta, pluginIssues := parsePluginManifestV110(pluginRaw)
	if len(pluginIssues) > 0 {
		return nil, &PluginImportValidationError{Issues: pluginIssues}
	}

	// 2. Detect hooks.json strictly via Lstat: NEVER open, read, parse, or execute it.
	hooksIgnored := false
	hooksNotice := ""
	if _, lErr := os.Lstat(filepath.Join(evalRoot, "hooks.json")); lErr == nil {
		hooksIgnored = true
		hooksNotice = hooksIgnoreNoticeText
	} else if !errors.Is(lErr, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect hooks.json presence: %w", lErr)
	}

	// 3. Collect read-only skills/*/SKILL.md path hints (never read contents or touch harness config).
	skillHints, skillWarnings := discoverPluginSkillHints(evalRoot)

	// 4. Strictly parse and validate mcp.json (closed v1.1.0 schema) and translate connections.
	mcpRaw, err := readRegularRootFile(evalRoot, "mcp.json", maxPluginManifestBytes)
	if err != nil {
		return nil, err
	}
	connections, mcpWarnings, mcpIssues := parseAndTranslateMCPConfig(evalRoot, mcpRaw, opts)
	if len(mcpIssues) > 0 {
		return nil, &PluginImportValidationError{Issues: mcpIssues}
	}

	var warnings []string
	warnings = append(warnings, skillWarnings...)
	warnings = append(warnings, mcpWarnings...)

	skillsNotice := ""
	if len(skillHints) > 0 {
		skillsNotice = skillsHintNoticeText
	}

	return &PluginImportPlan{
		SourceDir:         evalRoot,
		Plugin:            manifest,
		DorothyDisplay:    displayMeta,
		Connections:       connections,
		HooksIgnored:      hooksIgnored,
		HooksIgnoreNotice: hooksNotice,
		SkillHints:        skillHints,
		SkillsHintNotice:  skillsNotice,
		Warnings:          warnings,
	}, nil
}

func readRegularRootFile(evalRoot, filename string, maxBytes int64) ([]byte, error) {
	fullPath := filepath.Join(evalRoot, filename)
	info, err := os.Lstat(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, &PluginImportValidationError{
				Issues: []PluginValidationIssue{{
					File:    filename,
					Code:    "missing_file",
					Message: fmt.Sprintf("%s not found in plugin directory %q", filename, evalRoot),
				}},
			}
		}
		return nil, fmt.Errorf("stat %s: %w", filename, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, &PluginImportValidationError{
			Issues: []PluginValidationIssue{{
				File:    filename,
				Code:    "symlink_forbidden",
				Message: fmt.Sprintf("%s must be a regular file inside the plugin directory (symlinks are forbidden)", filename),
			}},
		}
	}
	if !info.Mode().IsRegular() {
		return nil, &PluginImportValidationError{
			Issues: []PluginValidationIssue{{
				File:    filename,
				Code:    "not_regular_file",
				Message: fmt.Sprintf("%s must be a regular file", filename),
			}},
		}
	}
	if info.Size() > maxBytes {
		return nil, &PluginImportValidationError{
			Issues: []PluginValidationIssue{{
				File:    filename,
				Code:    "file_too_large",
				Message: fmt.Sprintf("%s exceeds maximum allowed size of %d bytes", filename, maxBytes),
			}},
		}
	}
	resolved, err := filepath.EvalSymlinks(fullPath)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", filename, err)
	}
	if !pathWithinRoot(evalRoot, resolved) {
		return nil, &PluginImportValidationError{
			Issues: []PluginValidationIssue{{
				File:    filename,
				Code:    "path_outside_root",
				Message: fmt.Sprintf("%s resolves outside plugin directory", filename),
			}},
		}
	}

	raw, err := os.ReadFile(fullPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", filename, err)
	}
	return bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}), nil
}

func pathWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	cleanRel := filepath.Clean(rel)
	if cleanRel == "." {
		return true
	}
	if cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) {
		return false
	}
	return !filepath.IsAbs(cleanRel)
}

// decodeStrictJSONObject parses a single JSON object, rejecting non-objects,
// trailing data, and duplicate keys.
func decodeStrictJSONObject(raw []byte, filename, prefix string) (map[string]json.RawMessage, []PluginValidationIssue) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, []PluginValidationIssue{{
			File:    filename,
			Field:   prefix,
			Code:    "empty_json",
			Message: "JSON document is empty",
		}}
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return nil, []PluginValidationIssue{{
			File:    filename,
			Field:   prefix,
			Code:    "invalid_json",
			Message: fmt.Sprintf("invalid JSON: %v", err),
		}}
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, []PluginValidationIssue{{
			File:    filename,
			Field:   prefix,
			Code:    "expected_object",
			Message: "expected a JSON object",
		}}
	}

	fields := make(map[string]json.RawMessage)
	var issues []PluginValidationIssue
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			issues = append(issues, PluginValidationIssue{
				File:    filename,
				Field:   prefix,
				Code:    "invalid_json",
				Message: fmt.Sprintf("invalid JSON object key: %v", err),
			})
			return nil, issues
		}
		key, ok := keyTok.(string)
		if !ok {
			issues = append(issues, PluginValidationIssue{
				File:    filename,
				Field:   prefix,
				Code:    "invalid_json",
				Message: "JSON object key must be a string",
			})
			return nil, issues
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			issues = append(issues, PluginValidationIssue{
				File:    filename,
				Field:   joinFieldPath(prefix, key),
				Code:    "invalid_json",
				Message: fmt.Sprintf("invalid JSON value: %v", err),
			})
			return nil, issues
		}
		if _, dup := fields[key]; dup {
			issues = append(issues, PluginValidationIssue{
				File:    filename,
				Field:   joinFieldPath(prefix, key),
				Code:    "duplicate_field",
				Message: fmt.Sprintf("duplicate field %q", key),
			})
			continue
		}
		fields[key] = val
	}

	endTok, err := dec.Token()
	if err != nil {
		issues = append(issues, PluginValidationIssue{
			File:    filename,
			Field:   prefix,
			Code:    "invalid_json",
			Message: fmt.Sprintf("unterminated JSON object: %v", err),
		})
		return nil, issues
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		issues = append(issues, PluginValidationIssue{
			File:    filename,
			Field:   prefix,
			Code:    "invalid_json",
			Message: "expected closing brace '}'",
		})
		return nil, issues
	}
	if extra, err := dec.Token(); err != io.EOF {
		issues = append(issues, PluginValidationIssue{
			File:    filename,
			Field:   prefix,
			Code:    "trailing_data",
			Message: fmt.Sprintf("unexpected trailing JSON token %v", extra),
		})
		return nil, issues
	}
	if len(issues) > 0 {
		return nil, issues
	}
	return fields, nil
}

func joinFieldPath(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

func decodeJSONString(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return "", false
	}
	return s, true
}

func decodeJSONStringSlice(raw json.RawMessage) ([]string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, false
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(trimmed, &arr); err != nil {
		return nil, false
	}
	out := make([]string, len(arr))
	for i, item := range arr {
		s, ok := decodeJSONString(item)
		if !ok {
			return nil, false
		}
		out[i] = s
	}
	return out, true
}

func decodeJSONStringMap(raw json.RawMessage, filename, fieldPath string) (map[string]string, []PluginValidationIssue) {
	obj, issues := decodeStrictJSONObject(raw, filename, fieldPath)
	if len(issues) > 0 {
		return nil, issues
	}
	out := make(map[string]string, len(obj))
	keys := sortedRawKeys(obj)
	for _, k := range keys {
		s, ok := decodeJSONString(obj[k])
		if !ok {
			issues = append(issues, PluginValidationIssue{
				File:    filename,
				Field:   joinFieldPath(fieldPath, k),
				Code:    "invalid_type",
				Message: "must be a JSON string",
			})
			continue
		}
		out[k] = s
	}
	if len(issues) > 0 {
		return nil, issues
	}
	return out, nil
}

func sortedRawKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

var allowedPluginV110TopFields = map[string]bool{
	"$schema":           true,
	"name":              true,
	"displayName":       true,
	"version":           true,
	"description":       true,
	"author":            true,
	"homepage":          true,
	"repository":        true,
	"license":           true,
	"privacyPolicyUrl":  true,
	"termsOfServiceUrl": true,
	"keywords":          true,
	"extensions":        true,
}

func parsePluginManifestV110(raw []byte) (PluginManifestSummary, *DorothyDisplayMetadata, []PluginValidationIssue) {
	fields, issues := decodeStrictJSONObject(raw, "plugin.json", "")
	if len(issues) > 0 {
		return PluginManifestSummary{}, nil, issues
	}

	keys := sortedRawKeys(fields)
	for _, k := range keys {
		if !allowedPluginV110TopFields[k] {
			issues = append(issues, PluginValidationIssue{
				File:    "plugin.json",
				Field:   k,
				Code:    "unknown_top_level_field",
				Message: fmt.Sprintf("unknown top-level field %q is not allowed by Agent Plugins Spec v1.1.0 closed schema", k),
			})
		}
	}

	var summary PluginManifestSummary

	// Required: $schema
	if schemaRaw, ok := fields["$schema"]; !ok {
		issues = append(issues, PluginValidationIssue{
			File:    "plugin.json",
			Field:   "$schema",
			Code:    "missing_required_field",
			Message: fmt.Sprintf("required field \"$schema\" is missing (expected %q)", AgentPluginsV110PluginSchema),
		})
	} else if s, ok := decodeJSONString(schemaRaw); !ok {
		issues = append(issues, PluginValidationIssue{
			File:    "plugin.json",
			Field:   "$schema",
			Code:    "invalid_type",
			Message: "\"$schema\" must be a string",
		})
	} else {
		s = strings.TrimSpace(s)
		if s != AgentPluginsV110PluginSchema {
			issues = append(issues, PluginValidationIssue{
				File:    "plugin.json",
				Field:   "$schema",
				Code:    "unsupported_schema",
				Message: fmt.Sprintf("unsupported \"$schema\" %q (expected Agent Plugins Spec v1.1.0 %q)", s, AgentPluginsV110PluginSchema),
			})
		}
		summary.Schema = s
	}

	// Required: name
	if nameRaw, ok := fields["name"]; !ok {
		issues = append(issues, PluginValidationIssue{
			File:    "plugin.json",
			Field:   "name",
			Code:    "missing_required_field",
			Message: "required field \"name\" is missing",
		})
	} else if s, ok := decodeJSONString(nameRaw); !ok {
		issues = append(issues, PluginValidationIssue{
			File:    "plugin.json",
			Field:   "name",
			Code:    "invalid_type",
			Message: "\"name\" must be a string",
		})
	} else {
		s = strings.TrimSpace(s)
		if !validPluginNameRe.MatchString(s) {
			issues = append(issues, PluginValidationIssue{
				File:    "plugin.json",
				Field:   "name",
				Code:    "invalid_value",
				Message: fmt.Sprintf("plugin name %q must match %s", s, validPluginNameRe.String()),
			})
		}
		summary.Name = s
	}

	// Optional scalar string fields
	stringFields := []struct {
		key string
		dst *string
	}{
		{"displayName", &summary.DisplayName},
		{"version", &summary.Version},
		{"description", &summary.Description},
		{"homepage", &summary.Homepage},
		{"repository", &summary.Repository},
		{"license", &summary.License},
		{"privacyPolicyUrl", &summary.PrivacyPolicyURL},
		{"termsOfServiceUrl", &summary.TermsOfServiceURL},
	}
	for _, sf := range stringFields {
		rawVal, exists := fields[sf.key]
		if !exists {
			continue
		}
		s, ok := decodeJSONString(rawVal)
		if !ok {
			issues = append(issues, PluginValidationIssue{
				File:    "plugin.json",
				Field:   sf.key,
				Code:    "invalid_type",
				Message: fmt.Sprintf("%q must be a string", sf.key),
			})
			continue
		}
		*sf.dst = strings.TrimSpace(s)
	}

	// Optional: keywords ([]string)
	if kwRaw, exists := fields["keywords"]; exists {
		kws, ok := decodeJSONStringSlice(kwRaw)
		if !ok {
			issues = append(issues, PluginValidationIssue{
				File:    "plugin.json",
				Field:   "keywords",
				Code:    "invalid_type",
				Message: "\"keywords\" must be an array of strings",
			})
		} else {
			summary.Keywords = kws
		}
	}

	// Optional: author (closed object {name, email, url})
	if authorRaw, exists := fields["author"]; exists {
		authorObj, aIssues := decodeStrictJSONObject(authorRaw, "plugin.json", "author")
		if len(aIssues) > 0 {
			issues = append(issues, aIssues...)
		} else {
			author := &PluginAuthor{}
			allowedAuthor := map[string]*string{
				"name":  &author.Name,
				"email": &author.Email,
				"url":   &author.URL,
			}
			for _, ak := range sortedRawKeys(authorObj) {
				dst, allowed := allowedAuthor[ak]
				if !allowed {
					issues = append(issues, PluginValidationIssue{
						File:    "plugin.json",
						Field:   "author." + ak,
						Code:    "unknown_field",
						Message: fmt.Sprintf("unknown field %q in author object", ak),
					})
					continue
				}
				s, ok := decodeJSONString(authorObj[ak])
				if !ok {
					issues = append(issues, PluginValidationIssue{
						File:    "plugin.json",
						Field:   "author." + ak,
						Code:    "invalid_type",
						Message: fmt.Sprintf("author.%s must be a string", ak),
					})
					continue
				}
				*dst = strings.TrimSpace(s)
			}
			summary.Author = author
		}
	}

	// Optional: extensions (object mapping reverse-domain namespaces; only "ai.dorothy" is read)
	var displayMeta *DorothyDisplayMetadata
	if extRaw, exists := fields["extensions"]; exists {
		extObj, eIssues := decodeStrictJSONObject(extRaw, "plugin.json", "extensions")
		if len(eIssues) > 0 {
			issues = append(issues, eIssues...)
		} else if doroRaw, hasDoro := extObj[dorothyExtensionNamespace]; hasDoro {
			dm, dIssues := parseDorothyExtension(doroRaw)
			if len(dIssues) > 0 {
				issues = append(issues, dIssues...)
			} else {
				displayMeta = dm
			}
		}
	}

	if len(issues) > 0 {
		return PluginManifestSummary{}, nil, issues
	}
	return summary, displayMeta, nil
}

func parseDorothyExtension(raw json.RawMessage) (*DorothyDisplayMetadata, []PluginValidationIssue) {
	prefix := fmt.Sprintf("extensions[%q]", dorothyExtensionNamespace)
	obj, issues := decodeStrictJSONObject(raw, "plugin.json", prefix)
	if len(issues) > 0 {
		return nil, issues
	}

	meta := &DorothyDisplayMetadata{}
	var displayNameSnake, displayNameCamel string
	allowed := map[string]*string{
		"display_name": &displayNameSnake,
		"displayName":  &displayNameCamel,
		"description":  &meta.Description,
		"icon":         &meta.Icon,
		"category":     &meta.Category,
		"summary":      &meta.Summary,
	}

	for _, k := range sortedRawKeys(obj) {
		dst, ok := allowed[k]
		if !ok {
			issues = append(issues, PluginValidationIssue{
				File:    "plugin.json",
				Field:   joinFieldPath(prefix, k),
				Code:    "unknown_field",
				Message: fmt.Sprintf("unknown field %q in %s (only lightweight display metadata is supported)", k, prefix),
			})
			continue
		}
		s, isStr := decodeJSONString(obj[k])
		if !isStr {
			issues = append(issues, PluginValidationIssue{
				File:    "plugin.json",
				Field:   joinFieldPath(prefix, k),
				Code:    "invalid_type",
				Message: fmt.Sprintf("%s.%s must be a string", prefix, k),
			})
			continue
		}
		*dst = strings.TrimSpace(s)
	}
	if displayNameSnake != "" && displayNameCamel != "" && displayNameSnake != displayNameCamel {
		issues = append(issues, PluginValidationIssue{
			File:    "plugin.json",
			Field:   prefix + ".display_name",
			Code:    "conflicting_fields",
			Message: "specify either display_name or displayName, not conflicting values for both",
		})
	} else {
		meta.DisplayName = firstNonEmpty(displayNameSnake, displayNameCamel)
	}
	if len(issues) > 0 {
		return nil, issues
	}
	if meta.DisplayName == "" && meta.Description == "" && meta.Icon == "" && meta.Category == "" && meta.Summary == "" {
		return nil, nil
	}
	return meta, nil
}

func discoverPluginSkillHints(evalRoot string) ([]PluginSkillHint, []string) {
	skillsDir := filepath.Join(evalRoot, "skills")
	st, err := os.Lstat(skillsDir)
	if err != nil {
		return nil, nil
	}
	if st.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return nil, []string{"skills/ is a symlink or reparse point and was skipped for safety"}
	}
	if !st.IsDir() {
		return nil, nil
	}

	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		return nil, []string{fmt.Sprintf("could not list skills/ directory: %v", err)}
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int {
		return cmp.Compare(a.Name(), b.Name())
	})

	var hints []PluginSkillHint
	var warnings []string
	for _, entry := range entries {
		if entry.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			warnings = append(warnings, fmt.Sprintf("skills/%s is a symlink or reparse point and was skipped", entry.Name()))
			continue
		}
		if !entry.IsDir() {
			continue
		}
		skillFile := filepath.Join(skillsDir, entry.Name(), "SKILL.md")
		fst, lErr := os.Lstat(skillFile)
		if lErr != nil {
			continue
		}
		if fst.Mode()&os.ModeSymlink != 0 {
			warnings = append(warnings, fmt.Sprintf("skills/%s/SKILL.md is a symlink and was skipped", entry.Name()))
			continue
		}
		if !fst.Mode().IsRegular() {
			continue
		}
		resolved, rErr := filepath.EvalSymlinks(skillFile)
		if rErr != nil || !pathWithinRoot(evalRoot, resolved) {
			warnings = append(warnings, fmt.Sprintf("skills/%s/SKILL.md resolves outside plugin directory and was skipped", entry.Name()))
			continue
		}
		hints = append(hints, PluginSkillHint{
			Name:         entry.Name(),
			RelativePath: filepath.ToSlash(filepath.Join("skills", entry.Name(), "SKILL.md")),
			Path:         resolved,
		})
	}
	return hints, warnings
}

var allowedMCPTopFields = map[string]bool{
	"$schema":    true,
	"mcpServers": true,
}

var allowedMCPServerFields = map[string]bool{
	"type":    true,
	"command": true,
	"args":    true,
	"cwd":     true,
	"env":     true,
	"url":     true,
	"headers": true,
}

func parseAndTranslateMCPConfig(
	evalRoot string,
	raw []byte,
	opts PluginImportOptions,
) ([]PlannedPluginConnection, []string, []PluginValidationIssue) {
	fields, issues := decodeStrictJSONObject(raw, "mcp.json", "")
	if len(issues) > 0 {
		return nil, nil, issues
	}

	for _, k := range sortedRawKeys(fields) {
		if !allowedMCPTopFields[k] {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   k,
				Code:    "unknown_top_level_field",
				Message: fmt.Sprintf("unknown top-level field %q is not allowed in mcp.json closed schema", k),
			})
		}
	}

	if schemaRaw, exists := fields["$schema"]; exists {
		s, ok := decodeJSONString(schemaRaw)
		if !ok {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   "$schema",
				Code:    "invalid_type",
				Message: "\"$schema\" must be a string",
			})
		} else if strings.TrimSpace(s) != AgentPluginsV110MCPSchema {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   "$schema",
				Code:    "unsupported_schema",
				Message: fmt.Sprintf("unsupported \"$schema\" %q (expected %q)", strings.TrimSpace(s), AgentPluginsV110MCPSchema),
			})
		}
	}

	serversRaw, hasServers := fields["mcpServers"]
	if !hasServers {
		issues = append(issues, PluginValidationIssue{
			File:    "mcp.json",
			Field:   "mcpServers",
			Code:    "missing_required_field",
			Message: "required field \"mcpServers\" is missing",
		})
		return nil, nil, issues
	}

	serversObj, sIssues := decodeStrictJSONObject(serversRaw, "mcp.json", "mcpServers")
	if len(sIssues) > 0 {
		issues = append(issues, sIssues...)
		return nil, nil, issues
	}
	if len(serversObj) == 0 {
		issues = append(issues, PluginValidationIssue{
			File:    "mcp.json",
			Field:   "mcpServers",
			Code:    "empty_servers",
			Message: "mcpServers contains no MCP server entries to import",
		})
		return nil, nil, issues
	}

	// Build case-insensitive rename lookup and detect unknown rename sources.
	renameLookup := make(map[string]string, len(opts.Renames))
	for src, alias := range opts.Renames {
		k := strings.ToLower(strings.TrimSpace(src))
		v := strings.ToLower(strings.TrimSpace(alias))
		if k == "" || v == "" {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   "rename",
				Code:    "invalid_rename",
				Message: fmt.Sprintf("invalid rename mapping %q=%q (both source and target alias are required)", src, alias),
			})
			continue
		}
		renameLookup[k] = v
	}

	serverNames := sortedRawKeys(serversObj)
	serverLowerSet := make(map[string]bool, len(serverNames))
	for _, sn := range serverNames {
		serverLowerSet[strings.ToLower(strings.TrimSpace(sn))] = true
	}
	for src := range renameLookup {
		if !serverLowerSet[src] {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   "rename." + src,
				Code:    "unknown_rename_source",
				Message: fmt.Sprintf("--rename source %q does not match any server in mcpServers", src),
			})
		}
	}

	var planned []PlannedPluginConnection
	var warnings []string
	seenConnNames := make(map[string]string)

	for _, serverName := range serverNames {
		srvPath := "mcpServers." + serverName
		srvObj, srvIssues := decodeStrictJSONObject(serversObj[serverName], "mcp.json", srvPath)
		if len(srvIssues) > 0 {
			issues = append(issues, srvIssues...)
			continue
		}

		for _, fk := range sortedRawKeys(srvObj) {
			if !allowedMCPServerFields[fk] {
				issues = append(issues, PluginValidationIssue{
					File:    "mcp.json",
					Field:   srvPath + "." + fk,
					Code:    "unknown_field",
					Message: fmt.Sprintf("unknown field %q in MCP server definition", fk),
				})
			}
		}

		connName := strings.ToLower(strings.TrimSpace(serverName))
		if alias, overridden := renameLookup[connName]; overridden {
			connName = alias
		}
		if prevSrc, dup := seenConnNames[connName]; dup {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   srvPath,
				Code:    "duplicate_connection_name",
				Message: fmt.Sprintf("server %q resolves to duplicate Dorothy connection name %q (already used by %q); use --rename", serverName, connName, prevSrc),
			})
			continue
		}
		seenConnNames[connName] = serverName

		cfg, srvWarnings, tIssues := translateMCPServer(evalRoot, serverName, connName, srvPath, srvObj, opts.Workspace)
		warnings = append(warnings, srvWarnings...)
		if len(tIssues) > 0 {
			issues = append(issues, tIssues...)
			continue
		}

		// Validate through the EXACT same normalizer as manual `doro app register`.
		norm, valErr := normalizeAndValidateConnection(cfg)
		if valErr != nil {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   srvPath,
				Code:    valErr.Code,
				Message: valErr.Message,
			})
			continue
		}

		planned = append(planned, PlannedPluginConnection{
			SourceServer: serverName,
			Config:       norm,
		})
	}

	if len(issues) > 0 {
		return nil, warnings, issues
	}

	slices.SortFunc(planned, func(a, b PlannedPluginConnection) int {
		return cmp.Compare(a.Config.Name, b.Config.Name)
	})
	return planned, warnings, nil
}

func translateMCPServer(
	evalRoot string,
	serverName string,
	connName string,
	srvPath string,
	srvObj map[string]json.RawMessage,
	workspace string,
) (model.CapabilityConnectionConfig, []string, []PluginValidationIssue) {
	var issues []PluginValidationIssue
	var warnings []string

	var rawType, command, cwd, endpoint string
	var args []string
	var envMap, headers map[string]string
	hasCommand := false
	hasArgs := false
	hasCWD := false
	hasEnv := false
	hasURL := false
	hasHeaders := false

	if v, ok := srvObj["type"]; ok {
		s, isStr := decodeJSONString(v)
		if !isStr {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   srvPath + ".type",
				Code:    "invalid_type",
				Message: "type must be a string",
			})
		} else {
			rawType = strings.ToLower(strings.TrimSpace(s))
		}
	}
	if v, ok := srvObj["command"]; ok {
		hasCommand = true
		s, isStr := decodeJSONString(v)
		if !isStr {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   srvPath + ".command",
				Code:    "invalid_type",
				Message: "command must be a string",
			})
		} else {
			command = strings.TrimSpace(s)
		}
	}
	if v, ok := srvObj["args"]; ok {
		hasArgs = true
		arr, okArr := decodeJSONStringSlice(v)
		if !okArr {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   srvPath + ".args",
				Code:    "invalid_type",
				Message: "args must be an array of strings",
			})
		} else {
			args = arr
		}
	}
	if v, ok := srvObj["cwd"]; ok {
		hasCWD = true
		s, isStr := decodeJSONString(v)
		if !isStr {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   srvPath + ".cwd",
				Code:    "invalid_type",
				Message: "cwd must be a string",
			})
		} else {
			cwd = strings.TrimSpace(s)
		}
	}
	if v, ok := srvObj["env"]; ok {
		hasEnv = true
		m, eIssues := decodeJSONStringMap(v, "mcp.json", srvPath+".env")
		if len(eIssues) > 0 {
			issues = append(issues, eIssues...)
		} else {
			envMap = m
		}
	}
	if v, ok := srvObj["url"]; ok {
		hasURL = true
		s, isStr := decodeJSONString(v)
		if !isStr {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   srvPath + ".url",
				Code:    "invalid_type",
				Message: "url must be a string",
			})
		} else {
			endpoint = strings.TrimSpace(s)
		}
	}
	if v, ok := srvObj["headers"]; ok {
		hasHeaders = true
		m, hIssues := decodeJSONStringMap(v, "mcp.json", srvPath+".headers")
		if len(hIssues) > 0 {
			issues = append(issues, hIssues...)
		} else {
			headers = m
		}
	}

	if len(issues) > 0 {
		return model.CapabilityConnectionConfig{}, warnings, issues
	}

	// Determine transport cleanly.
	transport := ""
	switch rawType {
	case "":
		if hasCommand && !hasURL {
			transport = "stdio"
		} else if hasURL && !hasCommand {
			transport = "streamable_http"
		} else {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   srvPath + ".type",
				Code:    "missing_transport",
				Message: "MCP server must specify type (stdio, streamable-http, or sse)",
			})
			return model.CapabilityConnectionConfig{}, warnings, issues
		}
	case "stdio":
		transport = "stdio"
	case "streamable-http", "streamable_http":
		transport = "streamable_http"
	case "sse":
		transport = "sse"
		warnings = append(warnings, fmt.Sprintf("mcpServers.%s uses deprecated sse transport; prefer streamable-http when supported", serverName))
	default:
		issues = append(issues, PluginValidationIssue{
			File:    "mcp.json",
			Field:   srvPath + ".type",
			Code:    "unsupported_transport",
			Message: fmt.Sprintf("unsupported MCP transport %q (expected stdio, streamable-http, or sse)", rawType),
		})
		return model.CapabilityConnectionConfig{}, warnings, issues
	}

	cfg := model.CapabilityConnectionConfig{
		Name:      connName,
		Kind:      model.CapabilityKindMCP,
		Transport: transport,
		Workspace: strings.TrimSpace(workspace),
		Readback:  model.ReadbackMCPNotify,
		Enabled:   true,
	}

	switch transport {
	case "stdio":
		cfg.Ownership = model.OwnershipManaged
		if hasURL {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   srvPath + ".url",
				Code:    "field_not_allowed_for_transport",
				Message: "url is not allowed on stdio MCP servers",
			})
		}
		if hasHeaders {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   srvPath + ".headers",
				Code:    "field_not_allowed_for_transport",
				Message: "headers are not allowed on stdio MCP servers",
			})
		}
		if command == "" {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   srvPath + ".command",
				Code:    "missing_required_field",
				Message: "stdio MCP server requires a non-empty command",
			})
		} else {
			resolvedCmd, cmdIssues := resolvePluginCommand(evalRoot, srvPath+".command", command)
			if len(cmdIssues) > 0 {
				issues = append(issues, cmdIssues...)
			} else {
				cfg.Command = resolvedCmd
			}
		}

		if hasArgs {
			resolvedArgs := make([]string, 0, len(args))
			for idx, a := range args {
				ra, aIssues := resolvePluginArg(evalRoot, fmt.Sprintf("%s.args[%d]", srvPath, idx), a)
				if len(aIssues) > 0 {
					issues = append(issues, aIssues...)
					continue
				}
				resolvedArgs = append(resolvedArgs, ra)
			}
			cfg.BaseArgs = resolvedArgs
		}

		if hasCWD && cwd != "" {
			resolvedCWD, cwdIssues := resolvePluginCWD(evalRoot, srvPath+".cwd", cwd)
			if len(cwdIssues) > 0 {
				issues = append(issues, cwdIssues...)
			} else {
				cfg.WorkDir = resolvedCWD
			}
		}

		if hasEnv {
			credRefs, envIssues := translatePluginEnvToCredentialRefs(srvPath+".env", envMap)
			if len(envIssues) > 0 {
				issues = append(issues, envIssues...)
			} else {
				cfg.CredentialRefs = credRefs
			}
		}

	case "streamable_http", "sse":
		cfg.Ownership = model.OwnershipExternal
		if hasCommand {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   srvPath + ".command",
				Code:    "field_not_allowed_for_transport",
				Message: fmt.Sprintf("command is not allowed on %s MCP servers", transport),
			})
		}
		if hasArgs {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   srvPath + ".args",
				Code:    "field_not_allowed_for_transport",
				Message: fmt.Sprintf("args are not allowed on %s MCP servers", transport),
			})
		}
		if hasCWD {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   srvPath + ".cwd",
				Code:    "field_not_allowed_for_transport",
				Message: fmt.Sprintf("cwd is not allowed on %s MCP servers", transport),
			})
		}
		if hasEnv {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   srvPath + ".env",
				Code:    "field_not_allowed_for_transport",
				Message: fmt.Sprintf("env is not allowed on %s MCP servers", transport),
			})
		}

		if endpoint == "" {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   srvPath + ".url",
				Code:    "missing_required_field",
				Message: fmt.Sprintf("%s MCP server requires a non-empty url", transport),
			})
		} else {
			if uIssues := validateRemoteMCPEndpoint(srvPath+".url", endpoint); len(uIssues) > 0 {
				issues = append(issues, uIssues...)
			} else {
				cfg.Endpoint = endpoint
			}
		}

		if hasHeaders && len(headers) > 0 {
			hWarnings, hIssues := validateRemoteMCPHeaders(srvPath+".headers", headers)
			warnings = append(warnings, hWarnings...)
			issues = append(issues, hIssues...)
		}
	}

	return cfg, warnings, issues
}

func resolvePluginCommand(evalRoot, fieldPath, rawCmd string) (string, []PluginValidationIssue) {
	if strings.ContainsAny(rawCmd, "\x00\r\n") {
		return "", []PluginValidationIssue{{
			File:    "mcp.json",
			Field:   fieldPath,
			Code:    "invalid_command",
			Message: "command must not contain NUL or newline characters",
		}}
	}

	expanded, usedRoot, issues := expandPluginRootPlaceholders(fieldPath, rawCmd, evalRoot)
	if len(issues) > 0 {
		return "", issues
	}

	// Bare executable names (e.g., "npx", "uvx", "github-mcp-server") stay verbatim for PATH lookup.
	if !usedRoot && !strings.ContainsAny(expanded, `/\`) && expanded != "." && expanded != ".." {
		return expanded, nil
	}

	var candidate string
	if usedRoot {
		candidate = filepath.Clean(expanded)
	} else if filepath.IsAbs(expanded) {
		return filepath.Clean(expanded), nil
	} else if strings.HasPrefix(expanded, "/") || strings.HasPrefix(expanded, `\`) {
		return "", []PluginValidationIssue{{
			File:    "mcp.json",
			Field:   fieldPath,
			Code:    "invalid_path",
			Message: "drive-relative rooted command paths are not allowed",
		}}
	} else {
		candidate = filepath.Clean(filepath.Join(evalRoot, expanded))
	}

	if !pathWithinRoot(evalRoot, candidate) {
		return "", []PluginValidationIssue{{
			File:    "mcp.json",
			Field:   fieldPath,
			Code:    "path_outside_root",
			Message: "relative or ${PLUGIN_ROOT} command path must stay within the plugin directory",
		}}
	}
	if err := verifyNoSymlinkEscape(evalRoot, candidate); err != nil {
		return "", []PluginValidationIssue{{
			File:    "mcp.json",
			Field:   fieldPath,
			Code:    "symlink_escape",
			Message: fmt.Sprintf("command path fails symlink boundary check: %v", err),
		}}
	}
	return candidate, nil
}

func resolvePluginArg(evalRoot, fieldPath, rawArg string) (string, []PluginValidationIssue) {
	if strings.ContainsAny(rawArg, "\x00") {
		return "", []PluginValidationIssue{{
			File:    "mcp.json",
			Field:   fieldPath,
			Code:    "invalid_args",
			Message: "arg must not contain NUL bytes",
		}}
	}

	expanded, usedRoot, issues := expandPluginRootPlaceholders(fieldPath, rawArg, evalRoot)
	if len(issues) > 0 {
		return "", issues
	}
	if usedRoot {
		if strings.HasPrefix(rawArg, "${PLUGIN_ROOT}") {
			cleaned := filepath.Clean(expanded)
			if !pathWithinRoot(evalRoot, cleaned) {
				return "", []PluginValidationIssue{{
					File:    "mcp.json",
					Field:   fieldPath,
					Code:    "path_outside_root",
					Message: "${PLUGIN_ROOT} argument path must stay within the plugin directory",
				}}
			}
			if err := verifyNoSymlinkEscape(evalRoot, cleaned); err != nil {
				return "", []PluginValidationIssue{{
					File:    "mcp.json",
					Field:   fieldPath,
					Code:    "symlink_escape",
					Message: fmt.Sprintf("${PLUGIN_ROOT} argument path fails symlink boundary check: %v", err),
				}}
			}
			return cleaned, nil
		}
		// Handle --flag=${PLUGIN_ROOT}/... style arguments safely as well.
		if idx := strings.Index(rawArg, "=${PLUGIN_ROOT}"); idx >= 0 {
			prefix := rawArg[:idx+1]
			pathPart := strings.ReplaceAll(rawArg[idx+1:], "${PLUGIN_ROOT}", evalRoot)
			cleaned := filepath.Clean(pathPart)
			if !pathWithinRoot(evalRoot, cleaned) {
				return "", []PluginValidationIssue{{
					File:    "mcp.json",
					Field:   fieldPath,
					Code:    "path_outside_root",
					Message: "${PLUGIN_ROOT} argument path must stay within the plugin directory",
				}}
			}
			if err := verifyNoSymlinkEscape(evalRoot, cleaned); err != nil {
				return "", []PluginValidationIssue{{
					File:    "mcp.json",
					Field:   fieldPath,
					Code:    "symlink_escape",
					Message: fmt.Sprintf("${PLUGIN_ROOT} argument path fails symlink boundary check: %v", err),
				}}
			}
			return prefix + cleaned, nil
		}
		if strings.Contains(rawArg, "..") {
			return "", []PluginValidationIssue{{
				File:    "mcp.json",
				Field:   fieldPath,
				Code:    "path_outside_root",
				Message: "${PLUGIN_ROOT} argument must not contain '..' path traversal",
			}}
		}
	}
	return expanded, nil
}

func resolvePluginCWD(evalRoot, fieldPath, rawCWD string) (string, []PluginValidationIssue) {
	if strings.ContainsAny(rawCWD, "\x00\r\n") {
		return "", []PluginValidationIssue{{
			File:    "mcp.json",
			Field:   fieldPath,
			Code:    "invalid_cwd",
			Message: "cwd must not contain NUL or newline characters",
		}}
	}

	expanded, usedRoot, issues := expandPluginRootPlaceholders(fieldPath, rawCWD, evalRoot)
	if len(issues) > 0 {
		return "", issues
	}

	var candidate string
	if usedRoot {
		candidate = filepath.Clean(expanded)
	} else if filepath.IsAbs(expanded) {
		return filepath.Clean(expanded), nil
	} else if strings.HasPrefix(expanded, "/") || strings.HasPrefix(expanded, `\`) {
		return "", []PluginValidationIssue{{
			File:    "mcp.json",
			Field:   fieldPath,
			Code:    "invalid_path",
			Message: "drive-relative rooted cwd paths are not allowed",
		}}
	} else {
		candidate = filepath.Clean(filepath.Join(evalRoot, expanded))
	}

	if !pathWithinRoot(evalRoot, candidate) {
		return "", []PluginValidationIssue{{
			File:    "mcp.json",
			Field:   fieldPath,
			Code:    "path_outside_root",
			Message: "relative or ${PLUGIN_ROOT} cwd must stay within the plugin directory",
		}}
	}
	if err := verifyNoSymlinkEscape(evalRoot, candidate); err != nil {
		return "", []PluginValidationIssue{{
			File:    "mcp.json",
			Field:   fieldPath,
			Code:    "symlink_escape",
			Message: fmt.Sprintf("cwd fails symlink boundary check: %v", err),
		}}
	}
	return candidate, nil
}

// verifyNoSymlinkEscape ensures that candidate — including every intermediate
// directory component between evalRoot and candidate (covering POSIX symlinks,
// Windows symlinks, Windows directory junctions, and non-existent leaves under
// linked directories) — resolves strictly inside evalRoot.
func verifyNoSymlinkEscape(evalRoot, candidate string) error {
	cleanCandidate := filepath.Clean(candidate)
	if !pathWithinRoot(evalRoot, cleanCandidate) {
		return errors.New("path resolves outside the plugin directory")
	}

	rel, err := filepath.Rel(evalRoot, cleanCandidate)
	if err != nil {
		return fmt.Errorf("compute relative path: %w", err)
	}
	if rel == "." {
		return nil
	}

	cur := evalRoot
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)

		info, lErr := os.Lstat(cur)
		if lErr != nil {
			if errors.Is(lErr, os.ErrNotExist) {
				// Remaining path components do not exist on disk; all existing
				// ancestor directories above have already been verified inside evalRoot.
				return nil
			}
			return fmt.Errorf("inspect path: %w", lErr)
		}

		// Check symlinks and Windows reparse points (directory junctions report ModeIrregular
		// under Go's Windows os.Lstat and may not be expanded by filepath.EvalSymlinks alone,
		// while os.Readlink resolves their target).
		if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			if target, rlErr := os.Readlink(cur); rlErr == nil {
				if !filepath.IsAbs(target) {
					target = filepath.Join(filepath.Dir(cur), target)
				}
				cleanTarget := filepath.Clean(target)
				if !pathWithinRoot(evalRoot, cleanTarget) {
					return errors.New("symlink or junction resolves outside the plugin directory")
				}
				if resolvedTarget, evErr := filepath.EvalSymlinks(cleanTarget); evErr == nil {
					if !pathWithinRoot(evalRoot, resolvedTarget) {
						return errors.New("chained symlink resolves outside the plugin directory")
					}
				}
			}
		}

		resolved, rErr := filepath.EvalSymlinks(cur)
		if rErr != nil {
			return fmt.Errorf("symlink target cannot be resolved: %w", rErr)
		}
		if !pathWithinRoot(evalRoot, resolved) {
			return errors.New("symlink resolves outside the plugin directory")
		}
	}
	return nil
}

func expandPluginRootPlaceholders(fieldPath, val, evalRoot string) (string, bool, []PluginValidationIssue) {
	matches := placeholderScanRe.FindAllStringSubmatch(val, -1)
	if len(matches) == 0 {
		return val, false, nil
	}
	var issues []PluginValidationIssue
	usedRoot := false
	for _, m := range matches {
		name := m[1]
		if name == "PLUGIN_ROOT" {
			usedRoot = true
			continue
		}
		issues = append(issues, PluginValidationIssue{
			File:    "mcp.json",
			Field:   fieldPath,
			Code:    "unsupported_placeholder",
			Message: fmt.Sprintf("unsupported placeholder ${%s} (Dorothy is a one-way static importer; only ${PLUGIN_ROOT} is expanded)", name),
		})
	}
	if len(issues) > 0 {
		return "", false, issues
	}
	return strings.ReplaceAll(val, "${PLUGIN_ROOT}", evalRoot), usedRoot, nil
}

func isForbiddenPluginEnvVar(name string) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	if model.IsForbiddenCapabilityCredentialEnv(upper) {
		return true
	}
	return strings.HasPrefix(upper, "DORO_") || strings.HasPrefix(upper, "DOROTHY_")
}

func translatePluginEnvToCredentialRefs(fieldPath string, envMap map[string]string) ([]model.CredentialRef, []PluginValidationIssue) {
	if len(envMap) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(envMap))
	for k := range envMap {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var refs []model.CredentialRef
	var issues []PluginValidationIssue
	for _, key := range keys {
		entryPath := joinFieldPath(fieldPath, key)
		trimmedKey := strings.TrimSpace(key)
		if !validEnvVarRe.MatchString(trimmedKey) {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   entryPath,
				Code:    "invalid_credential_ref",
				Message: fmt.Sprintf("env key %q must be a valid environment variable name", key),
			})
			continue
		}
		if isForbiddenPluginEnvVar(trimmedKey) {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   entryPath,
				Code:    "forbidden_credential_ref",
				Message: fmt.Sprintf("Dorothy internal auth/config env %q cannot be granted to external MCP servers", trimmedKey),
			})
			continue
		}

		val := strings.TrimSpace(envMap[key])
		if val == "" {
			refs = append(refs, model.CredentialRef{EnvVar: trimmedKey})
			continue
		}
		if m := exactEnvBracedRe.FindStringSubmatch(val); len(m) == 2 {
			targetVar := m[1]
			if isForbiddenPluginEnvVar(targetVar) {
				issues = append(issues, PluginValidationIssue{
					File:    "mcp.json",
					Field:   entryPath,
					Code:    "forbidden_credential_ref",
					Message: fmt.Sprintf("Dorothy internal auth/config env %q cannot be referenced by external MCP servers", targetVar),
				})
				continue
			}
			if targetVar != trimmedKey {
				issues = append(issues, PluginValidationIssue{
					File:    "mcp.json",
					Field:   entryPath,
					Code:    "env_remapping_unsupported",
					Message: fmt.Sprintf("env %q references ${%s}, but Dorothy forwards host env vars by exact name; set it to \"${%s}\" or \"\" and provide %s in host env", trimmedKey, targetVar, trimmedKey, trimmedKey),
				})
				continue
			}
			refs = append(refs, model.CredentialRef{EnvVar: trimmedKey})
			continue
		}
		if m := exactEnvBareRe.FindStringSubmatch(val); len(m) == 2 {
			targetVar := m[1]
			if isForbiddenPluginEnvVar(targetVar) {
				issues = append(issues, PluginValidationIssue{
					File:    "mcp.json",
					Field:   entryPath,
					Code:    "forbidden_credential_ref",
					Message: fmt.Sprintf("Dorothy internal auth/config env %q cannot be referenced by external MCP servers", targetVar),
				})
				continue
			}
			if targetVar != trimmedKey {
				issues = append(issues, PluginValidationIssue{
					File:    "mcp.json",
					Field:   entryPath,
					Code:    "env_remapping_unsupported",
					Message: fmt.Sprintf("env %q references $%s, but Dorothy forwards host env vars by exact name; set it to \"${%s}\" or \"\" and provide %s in host env", trimmedKey, targetVar, trimmedKey, trimmedKey),
				})
				continue
			}
			refs = append(refs, model.CredentialRef{EnvVar: trimmedKey})
			continue
		}

		// Reject any non-empty literal value without echoing the potentially secret value.
		issues = append(issues, PluginValidationIssue{
			File:    "mcp.json",
			Field:   entryPath,
			Code:    "plaintext_env_forbidden",
			Message: fmt.Sprintf("inline env values and plaintext secrets are forbidden (value redacted); replace with \"${%s}\" or \"\" so %s is supplied by the host environment without persisting secrets to disk", trimmedKey, trimmedKey),
		})
	}

	if len(issues) > 0 {
		return nil, issues
	}
	return refs, nil
}

func validateRemoteMCPEndpoint(fieldPath, endpoint string) []PluginValidationIssue {
	if strings.ContainsAny(endpoint, "\x00\r\n") {
		return []PluginValidationIssue{{
			File:    "mcp.json",
			Field:   fieldPath,
			Code:    "invalid_endpoint",
			Message: "endpoint URL must not contain control characters",
		}}
	}
	if placeholderScanRe.MatchString(endpoint) {
		return []PluginValidationIssue{{
			File:    "mcp.json",
			Field:   fieldPath,
			Code:    "unsupported_placeholder",
			Message: "placeholders are not supported in remote MCP endpoint URLs",
		}}
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || strings.TrimSpace(parsed.Host) == "" {
		return []PluginValidationIssue{{
			File:    "mcp.json",
			Field:   fieldPath,
			Code:    "invalid_endpoint",
			Message: "endpoint must be a valid http:// or https:// URL with a host",
		}}
	}
	if parsed.User != nil {
		return []PluginValidationIssue{{
			File:    "mcp.json",
			Field:   fieldPath,
			Code:    "plaintext_credential_forbidden",
			Message: "embedded credentials in endpoint URL are forbidden (value redacted)",
		}}
	}
	return nil
}

func validateRemoteMCPHeaders(fieldPath string, headers map[string]string) ([]string, []PluginValidationIssue) {
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var warnings []string
	var issues []PluginValidationIssue
	for _, k := range keys {
		lowerKey := strings.ToLower(strings.TrimSpace(k))
		lowerVal := strings.ToLower(strings.TrimSpace(headers[k]))
		if isSensitiveHeaderName(lowerKey) || strings.HasPrefix(lowerVal, "bearer ") || strings.HasPrefix(lowerVal, "basic ") {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   joinFieldPath(fieldPath, k),
				Code:    "plaintext_credential_forbidden",
				Message: fmt.Sprintf("sensitive HTTP header %q cannot contain inline credentials in mcp.json (value redacted)", k),
			})
			continue
		}
		if placeholderScanRe.MatchString(headers[k]) {
			issues = append(issues, PluginValidationIssue{
				File:    "mcp.json",
				Field:   joinFieldPath(fieldPath, k),
				Code:    "unsupported_placeholder",
				Message: fmt.Sprintf("HTTP header %q contains unsupported placeholder (Dorothy does not persist or interpolate HTTP headers)", k),
			})
			continue
		}
		warnings = append(warnings, fmt.Sprintf("%s.%s: static HTTP header is not persisted by Dorothy's standard MCP connection config and will be omitted", fieldPath, k))
	}
	return warnings, issues
}

func isSensitiveHeaderName(lowerName string) bool {
	switch lowerName {
	case "authorization", "proxy-authorization", "cookie", "set-cookie":
		return true
	}
	for _, marker := range []string{"token", "secret", "key", "password", "credential", "auth"} {
		if strings.Contains(lowerName, marker) {
			return true
		}
	}
	return false
}
