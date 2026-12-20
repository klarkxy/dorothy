package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"dorothy/internal/model"
)

func handleActions(ctx context.Context, args []string, global ClientConfig, stdout, stderr io.Writer) int {
	pf, help, err := parseFlags(args, nil, nil, &global)
	if err != nil {
		return usageErr(stderr, err)
	}
	if help {
		_, _ = io.WriteString(stdout, renderHelpText())
		return 0
	}
	if len(pf.positionals) > 0 {
		return usageErr(stderr, fmt.Errorf("unexpected arguments for actions: %v", pf.positionals))
	}
	return callAndPrint(ctx, global, http.MethodGet, "/v1/actions", nil, stdout, stderr)
}

func handleConfig(ctx context.Context, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageErr(stderr, errors.New("config requires a subcommand: list, describe, get, set, reset, history, or rollback"))
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "get":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"branch": true, "key": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, renderHelpText())
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for config get: %v", pf.positionals))
		}
		path := "/v1/config"
		var qp []string
		if br := strings.TrimSpace(pf.strVal("branch")); br != "" {
			qp = append(qp, "branch="+url.QueryEscape(br))
		}
		if k := strings.TrimSpace(pf.strVal("key")); k != "" {
			qp = append(qp, "key="+url.QueryEscape(k))
		}
		if len(qp) > 0 {
			path += "?" + strings.Join(qp, "&")
		}
		return callAndPrint(ctx, global, http.MethodGet, path, nil, stdout, stderr)

	case "set":
		pf, help, err := parseFlags(rest,
			map[string]bool{
				"json-stdin":           true,
				"show-thought":         true,
				"enable-deep-ui":       true,
				"system-notifications": true,
			},
			map[string]bool{
				"theme":         true,
				"address":       true,
				"persona":       true,
				"font-size":     true,
				"font-family":   true,
				"harness":       true,
				"model":         true,
				"effort":        true,
				"workspace-dir": true,
			},
			&global,
		)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, renderHelpText())
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for config set: %v", pf.positionals))
		}

		var req model.ConfigSetRequest
		hasField := false

		if pf.boolVal("json-stdin") {
			raw, err := io.ReadAll(stdin)
			if err != nil {
				return usageErr(stderr, fmt.Errorf("read json stdin: %w", err))
			}
			if err := decodeJSONExact(raw, &req); err != nil {
				return usageErr(stderr, err)
			}
			hasField = true
		}
		if pf.has("theme") {
			v := pf.strVal("theme")
			req.Theme = &v
			hasField = true
		}
		if pf.has("address") {
			v := pf.strVal("address")
			req.Address = &v
			hasField = true
		}
		if pf.has("persona") {
			v := pf.strVal("persona")
			req.Persona = &v
			hasField = true
		}
		if pf.has("font-size") {
			n, err := strconv.Atoi(strings.TrimSpace(pf.strVal("font-size")))
			if err != nil {
				return usageErr(stderr, fmt.Errorf("--font-size must be an integer, got %q", pf.strVal("font-size")))
			}
			req.FontSize = &n
			hasField = true
		}
		if pf.has("font-family") {
			v := pf.strVal("font-family")
			req.FontFamily = &v
			hasField = true
		}
		if pf.has("harness") {
			h := model.HarnessKind(strings.TrimSpace(pf.strVal("harness")))
			req.Harness = &h
			hasField = true
		}
		if pf.has("model") {
			v := pf.strVal("model")
			req.Model = &v
			hasField = true
		}
		if pf.has("effort") {
			v := pf.strVal("effort")
			req.Effort = &v
			hasField = true
		}
		if pf.has("workspace-dir") {
			v := pf.strVal("workspace-dir")
			req.WorkspaceDir = &v
			hasField = true
		}
		if pf.has("show-thought") {
			v := pf.boolVal("show-thought")
			req.ShowThought = &v
			hasField = true
		}
		if pf.has("enable-deep-ui") {
			v := pf.boolVal("enable-deep-ui")
			req.EnableDeepUI = &v
			hasField = true
		}
		if pf.has("system-notifications") {
			v := pf.boolVal("system-notifications")
			req.SystemNotifications = &v
			hasField = true
		}
		if ev, ok, err := parseOptionalInt64(global.ExpectedVersion, "expected-version"); err != nil {
			return usageErr(stderr, err)
		} else if ok {
			req.ExpectedVersion = &ev
		}
		if !hasField {
			return usageErr(stderr, errors.New("config set requires at least one setting flag or --json-stdin"))
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/config", req, stdout, stderr)

	default:
		return handleConfigExtended(ctx, sub, rest, global, stdin, stdout, stderr)
	}
}

func renderHelpText() string {
	var b strings.Builder
	b.WriteString(helpText)
	b.WriteString("\nAction Catalog, Config & Workspaces:\n")
	for _, spec := range model.BuiltinActionSpecs() {
		if spec.Name == model.ActionList || spec.Object == "config" ||
			spec.Object == "workspace" || spec.Object == "task" ||
			spec.Object == "branch" || spec.Object == "notification" {
			if spec.CLIUsage != "" {
				b.WriteString("  ")
				b.WriteString(spec.CLIUsage)
				b.WriteByte('\n')
			}
		}
	}
	return b.String()
}
