package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"dorothy/internal/capability"
	"dorothy/internal/model"
)

const pluginImportHelpText = `dorothy app import-plugin - Explicitly import MCP connections from a local Agent Plugins Spec v1.1.0 directory

Usage:
  dorothy app import-plugin <local-dir> [--dry-run] [--yes] [--json] [--overwrite] [--rename <server>=<alias>[,...]]

Options:
  --dry-run                    Preview translated MCP connections locally without contacting Core or writing config
  --yes                        Confirm import non-interactively and register translated MCP connections
  --json                       Emit structured JSON output (requires --dry-run or --yes)
  --overwrite                  Allow replacing already-registered connections with the same name
  --rename <src>=<alias>[,...] Rename one or more mcpServers keys to explicit Dorothy connection aliases

Notes:
  - One-way static translator only: no plugin runtime, marketplace, version management, or background scanning.
  - Plaintext secrets / inline env values in mcp.json are forbidden; use "${ENV_VAR}" or "" so host env provides them.
  - hooks.json is NEVER parsed, registered, or executed, and is explicitly reported as ignored when present.
  - skills/*/SKILL.md files are printed as read-only path hints only; Core never scans or modifies harness configs.
`

type pluginImportOutput struct {
	DryRun            bool                                 `json:"dry_run"`
	Imported          bool                                 `json:"imported"`
	SourceDir         string                               `json:"source_dir"`
	Plugin            capability.PluginManifestSummary     `json:"plugin"`
	DorothyDisplay    *capability.DorothyDisplayMetadata   `json:"dorothy_display,omitempty"`
	Connections       []capability.PlannedPluginConnection `json:"connections"`
	Registered        []model.CapabilityHealth             `json:"registered,omitempty"`
	HooksIgnored      bool                                 `json:"hooks_ignored"`
	HooksIgnoreNotice string                               `json:"hooks_ignore_notice,omitempty"`
	SkillHints        []capability.PluginSkillHint         `json:"skill_hints,omitempty"`
	SkillsHintNotice  string                               `json:"skills_hint_notice,omitempty"`
	Warnings          []string                             `json:"warnings,omitempty"`
}

func handleAppImportPlugin(
	ctx context.Context,
	args []string,
	global ClientConfig,
	stdin io.Reader,
	stdout, stderr io.Writer,
) int {
	pf, help, err := parseFlags(
		args,
		map[string]bool{
			"dry-run":   true,
			"yes":       true,
			"json":      true,
			"overwrite": true,
		},
		map[string]bool{
			"rename": true,
		},
		&global,
	)
	if err != nil {
		return usageErr(stderr, err)
	}
	if help {
		_, _ = io.WriteString(stdout, pluginImportHelpText)
		return 0
	}
	if len(pf.positionals) != 1 || strings.TrimSpace(pf.positionals[0]) == "" {
		return usageErr(stderr, errors.New("app import-plugin requires <local-dir> (run `dorothy app import-plugin --help`)"))
	}

	dryRun := pf.boolVal("dry-run")
	autoYes := pf.boolVal("yes")
	jsonOut := pf.boolVal("json")
	overwrite := pf.boolVal("overwrite")

	if dryRun && autoYes {
		return usageErr(stderr, errors.New("app import-plugin: specify either --dry-run or --yes, not both"))
	}
	if jsonOut && !dryRun && !autoYes {
		return usageErr(stderr, errors.New("app import-plugin: --json requires --dry-run (preview only) or --yes (explicit non-interactive confirmation)"))
	}

	renames, err := parsePluginRenameFlag(pf.strVal("rename"))
	if err != nil {
		return usageErr(stderr, err)
	}

	plan, err := capability.InspectAgentPluginDir(pf.positionals[0], capability.PluginImportOptions{
		Workspace: global.Workspace,
		Renames:   renames,
	})
	if err != nil {
		var valErr *capability.PluginImportValidationError
		if errors.As(err, &valErr) {
			for _, issue := range valErr.Issues {
				_, _ = fmt.Fprintf(stderr, "dorothy: plugin validation error (%s): %s\n", issue.Code, issue.String())
			}
			return 2
		}
		_, _ = fmt.Fprintf(stderr, "dorothy: import-plugin failed: %v\n", err)
		return 2
	}

	if dryRun {
		if jsonOut {
			return writePluginImportJSON(stdout, stderr, pluginImportOutput{
				DryRun:            true,
				Imported:          false,
				SourceDir:         plan.SourceDir,
				Plugin:            plan.Plugin,
				DorothyDisplay:    plan.DorothyDisplay,
				Connections:       plan.Connections,
				HooksIgnored:      plan.HooksIgnored,
				HooksIgnoreNotice: plan.HooksIgnoreNotice,
				SkillHints:        plan.SkillHints,
				SkillsHintNotice:  plan.SkillsHintNotice,
				Warnings:          plan.Warnings,
			})
		}
		writePluginImportPreview(stdout, plan, true)
		return 0
	}

	if !autoYes {
		writePluginImportPreview(stdout, plan, false)
		_, _ = fmt.Fprintf(stderr, "Import %d managed MCP connection(s) into Dorothy? [y/N]: ", len(plan.Connections))
		confirmed, readErr := readYesNoConfirmation(stdin)
		if readErr != nil {
			_, _ = fmt.Fprintf(stderr, "dorothy: read confirmation: %v\n", readErr)
			return 1
		}
		if !confirmed {
			_, _ = fmt.Fprintln(stderr, "dorothy: import cancelled; no connections were registered (pass --yes to confirm non-interactively or --dry-run to preview)")
			return 1
		}
	}

	client, err := DiscoverIPCClient(global)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dorothy: %v\n", err)
		return 1
	}

	// Pre-flight check against existing managed catalog so conflicts abort before any write.
	var catalog model.CapabilityCatalogResponse
	if err := client.DoJSON(ctx, http.MethodGet, "/v1/apps?all=true", nil, &catalog); err != nil {
		_, _ = fmt.Fprintf(stderr, "dorothy: %v\n", err)
		return 1
	}
	existing := make(map[string]bool, len(catalog.Connections))
	for _, c := range catalog.Connections {
		existing[strings.ToLower(strings.TrimSpace(c.Connection))] = true
	}

	var conflicts []string
	for _, p := range plan.Connections {
		if existing[p.Config.Name] {
			conflicts = append(conflicts, p.Config.Name)
		}
	}
	if len(conflicts) > 0 && !overwrite {
		slices.Sort(conflicts)
		_, _ = fmt.Fprintf(stderr, "dorothy: connection name conflict: %s already registered (pass --overwrite to replace or --rename <server>=<alias> to choose another alias)\n", strings.Join(conflicts, ", "))
		return 1
	}

	registered := make([]model.CapabilityHealth, 0, len(plan.Connections))
	newlyCreated := make([]string, 0, len(plan.Connections))

	for _, planned := range plan.Connections {
		var health model.CapabilityHealth
		if err := client.DoJSON(ctx, http.MethodPost, "/v1/apps/register", planned.Config, &health); err != nil {
			rollbackNote := rollbackImportedConnections(ctx, client, newlyCreated)
			if rollbackNote != "" {
				_, _ = fmt.Fprintf(stderr, "dorothy: register %q failed: %v (%s)\n", planned.Config.Name, err, rollbackNote)
			} else {
				_, _ = fmt.Fprintf(stderr, "dorothy: register %q failed: %v\n", planned.Config.Name, err)
			}
			return 1
		}
		registered = append(registered, health)
		if !existing[planned.Config.Name] {
			newlyCreated = append(newlyCreated, planned.Config.Name)
		}
	}

	if jsonOut {
		return writePluginImportJSON(stdout, stderr, pluginImportOutput{
			DryRun:            false,
			Imported:          true,
			SourceDir:         plan.SourceDir,
			Plugin:            plan.Plugin,
			DorothyDisplay:    plan.DorothyDisplay,
			Connections:       plan.Connections,
			Registered:        registered,
			HooksIgnored:      plan.HooksIgnored,
			HooksIgnoreNotice: plan.HooksIgnoreNotice,
			SkillHints:        plan.SkillHints,
			SkillsHintNotice:  plan.SkillsHintNotice,
			Warnings:          plan.Warnings,
		})
	}

	writePluginImportResult(stdout, plan, registered)
	return 0
}

func parsePluginRenameFlag(raw string) (map[string]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	out := make(map[string]string)
	for _, entry := range strings.Split(trimmed, ",") {
		part := strings.TrimSpace(entry)
		if part == "" {
			continue
		}
		src, alias, ok := strings.Cut(part, "=")
		src = strings.TrimSpace(src)
		alias = strings.TrimSpace(alias)
		if !ok || src == "" || alias == "" {
			return nil, fmt.Errorf("invalid --rename entry %q (expected <server>=<alias>)", part)
		}
		key := strings.ToLower(src)
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("duplicate --rename source %q", src)
		}
		out[key] = alias
	}
	if len(out) == 0 {
		return nil, errors.New("--rename requires at least one <server>=<alias> mapping")
	}
	return out, nil
}

func readYesNoConfirmation(stdin io.Reader) (bool, error) {
	if stdin == nil {
		return false, nil
	}
	reader := bufio.NewReader(stdin)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes", nil
}

func rollbackImportedConnections(ctx context.Context, client *IPCClient, newlyCreated []string) string {
	if len(newlyCreated) == 0 {
		return ""
	}
	baseCtx := context.Background()
	if ctx != nil {
		baseCtx = context.WithoutCancel(ctx)
	}
	rollbackCtx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
	defer cancel()

	var rolledBack []string
	var rollbackFailed []string
	for i := len(newlyCreated) - 1; i >= 0; i-- {
		name := newlyCreated[i]
		if _, err := client.DoRaw(rollbackCtx, http.MethodPost, "/v1/apps/"+url.PathEscape(name)+"/remove", nil); err != nil {
			rollbackFailed = append(rollbackFailed, fmt.Sprintf("%s: %v", name, err))
		} else {
			rolledBack = append(rolledBack, name)
		}
	}
	parts := make([]string, 0, 2)
	if len(rolledBack) > 0 {
		parts = append(parts, "rolled back: "+strings.Join(rolledBack, ", "))
	}
	if len(rollbackFailed) > 0 {
		parts = append(parts, "rollback failed: "+strings.Join(rollbackFailed, "; "))
	}
	return strings.Join(parts, "; ")
}

func writePluginImportJSON(stdout, stderr io.Writer, payload pluginImportOutput) int {
	raw, err := json.Marshal(payload)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dorothy: encode json output: %v\n", err)
		return 1
	}
	if err := writeFormattedJSON(stdout, raw); err != nil {
		_, _ = fmt.Fprintf(stderr, "dorothy: write output: %v\n", err)
		return 1
	}
	return 0
}

func writePluginImportPreview(w io.Writer, plan *capability.PluginImportPlan, dryRun bool) {
	header := "Plugin Import Preview"
	if dryRun {
		header = "Plugin Import Preview (dry-run; no changes written)"
	}
	_, _ = fmt.Fprintf(w, "%s\n", header)
	_, _ = fmt.Fprintf(w, "  Source:  %s\n", plan.SourceDir)
	pluginLine := plan.Plugin.Name
	if plan.Plugin.Version != "" {
		pluginLine += " @" + plan.Plugin.Version
	}
	if plan.Plugin.DisplayName != "" {
		pluginLine += fmt.Sprintf(" (%s)", plan.Plugin.DisplayName)
	}
	_, _ = fmt.Fprintf(w, "  Plugin:  %s\n", pluginLine)
	if plan.Plugin.Description != "" {
		_, _ = fmt.Fprintf(w, "  Desc:    %s\n", plan.Plugin.Description)
	}

	if dm := plan.DorothyDisplay; dm != nil {
		_, _ = fmt.Fprintln(w, "\nDisplay Metadata (extensions[\"ai.dorothy\"], preview-only):")
		if dm.DisplayName != "" {
			_, _ = fmt.Fprintf(w, "  Display Name: %s\n", dm.DisplayName)
		}
		if dm.Category != "" {
			_, _ = fmt.Fprintf(w, "  Category:     %s\n", dm.Category)
		}
		if dm.Icon != "" {
			_, _ = fmt.Fprintf(w, "  Icon:         %s\n", dm.Icon)
		}
		if dm.Summary != "" {
			_, _ = fmt.Fprintf(w, "  Summary:      %s\n", dm.Summary)
		}
		if dm.Description != "" {
			_, _ = fmt.Fprintf(w, "  Description:  %s\n", dm.Description)
		}
	}

	_, _ = fmt.Fprintf(w, "\nPlanned Managed MCP Connections (%d):\n", len(plan.Connections))
	for _, p := range plan.Connections {
		cfg := p.Config
		aliasNote := ""
		if p.SourceServer != cfg.Name {
			aliasNote = fmt.Sprintf(" (from mcpServers.%s)", p.SourceServer)
		}
		_, _ = fmt.Fprintf(w, "  - %s%s\n", cfg.Name, aliasNote)
		_, _ = fmt.Fprintf(w, "      kind=%s transport=%s ownership=%s enabled=%t\n", cfg.Kind, cfg.Transport, cfg.Ownership, cfg.Enabled)
		if cfg.Command != "" {
			_, _ = fmt.Fprintf(w, "      command=%q", cfg.Command)
			if len(cfg.BaseArgs) > 0 {
				_, _ = fmt.Fprintf(w, " args=%q", cfg.BaseArgs)
			}
			_, _ = fmt.Fprintln(w)
		}
		if cfg.WorkDir != "" {
			_, _ = fmt.Fprintf(w, "      work_dir=%q\n", cfg.WorkDir)
		}
		if cfg.Endpoint != "" {
			_, _ = fmt.Fprintf(w, "      endpoint=%s\n", cfg.Endpoint)
		}
		if cfg.Workspace != "" {
			_, _ = fmt.Fprintf(w, "      workspace=%s\n", cfg.Workspace)
		}
		if len(cfg.CredentialRefs) > 0 {
			envNames := make([]string, len(cfg.CredentialRefs))
			for i, ref := range cfg.CredentialRefs {
				envNames[i] = ref.EnvVar
			}
			_, _ = fmt.Fprintf(w, "      credential_refs (host env only, no plaintext stored): %s\n", strings.Join(envNames, ", "))
		}
	}

	writePluginImportNotices(w, plan)
}

func writePluginImportResult(w io.Writer, plan *capability.PluginImportPlan, registered []model.CapabilityHealth) {
	_, _ = fmt.Fprintf(w, "Imported %d managed MCP connection(s) from plugin %q:\n", len(registered), plan.Plugin.Name)
	for _, h := range registered {
		_, _ = fmt.Fprintf(w, "  - %s (kind=%s ownership=%s state=%s) -> next: `dorothy app probe %s`\n",
			h.Connection, h.Kind, h.Ownership, h.State, h.Connection)
	}
	if dm := plan.DorothyDisplay; dm != nil && dm.DisplayName != "" {
		_, _ = fmt.Fprintf(w, "  Display label (preview metadata): %s\n", dm.DisplayName)
	}
	writePluginImportNotices(w, plan)
}

func writePluginImportNotices(w io.Writer, plan *capability.PluginImportPlan) {
	if plan.HooksIgnored {
		_, _ = fmt.Fprintf(w, "\nNotice [hooks.json]: %s\n", plan.HooksIgnoreNotice)
	}
	if len(plan.SkillHints) > 0 {
		_, _ = fmt.Fprintf(w, "\nSkill Path Hints (optional, not scanned or injected by Dorothy Core):\n")
		for _, hint := range plan.SkillHints {
			_, _ = fmt.Fprintf(w, "  - %s: %s\n", hint.Name, hint.Path)
		}
		if plan.SkillsHintNotice != "" {
			_, _ = fmt.Fprintf(w, "  Note: %s\n", plan.SkillsHintNotice)
		}
	}
	if len(plan.Warnings) > 0 {
		_, _ = fmt.Fprintln(w, "\nWarnings:")
		for _, warn := range plan.Warnings {
			_, _ = fmt.Fprintf(w, "  - %s\n", warn)
		}
	}
}
