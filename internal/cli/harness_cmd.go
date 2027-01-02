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

func handleSettingsCmd(ctx context.Context, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	// Preserve bare `dorothy settings` (with or without global flags) for standalone / check-headless.py.
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return handleLocalCore(ctx, "settings", args, global, stdin, stdout, stderr)
	}
	return handleConfig(ctx, args, global, stdin, stdout, stderr)
}

func handleConfigExtended(ctx context.Context, sub string, rest []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	switch sub {
	case "list":
		pf, help, err := parseFlags(rest, nil, nil, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, renderHelpText())
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for config list: %v", pf.positionals))
		}
		return callAndPrint(ctx, global, http.MethodGet, "/v1/config/schema", nil, stdout, stderr)

	case "describe":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"key": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, renderHelpText())
			return 0
		}
		key := strings.TrimSpace(pf.strVal("key"))
		if key == "" && len(pf.positionals) == 1 {
			key = strings.TrimSpace(pf.positionals[0])
		} else if len(pf.positionals) > 1 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for config describe: %v", pf.positionals))
		}
		path := "/v1/config/describe"
		if key != "" {
			path += "?key=" + url.QueryEscape(key)
		}
		return callAndPrint(ctx, global, http.MethodGet, path, nil, stdout, stderr)

	case "reset":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"key": true, "keys": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, renderHelpText())
			return 0
		}
		var keys []string
		if k := strings.TrimSpace(pf.strVal("key")); k != "" {
			keys = append(keys, k)
		}
		if ks := strings.TrimSpace(pf.strVal("keys")); ks != "" {
			for _, part := range strings.Split(ks, ",") {
				if t := strings.TrimSpace(part); t != "" {
					keys = append(keys, t)
				}
			}
		}
		for _, pos := range pf.positionals {
			if t := strings.TrimSpace(pos); t != "" {
				keys = append(keys, t)
			}
		}
		if len(keys) == 0 {
			return usageErr(stderr, errors.New("config reset requires --key <k> or positional key(s)"))
		}
		body := model.ConfigResetRequest{Keys: keys}
		if ev, ok, err := parseOptionalInt64(global.ExpectedVersion, "expected-version"); err != nil {
			return usageErr(stderr, err)
		} else if ok {
			body.ExpectedVersion = &ev
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/config/reset", body, stdout, stderr)

	case "history":
		pf, help, err := parseFlags(rest, nil, nil, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, renderHelpText())
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for config history: %v", pf.positionals))
		}
		return callAndPrint(ctx, global, http.MethodGet, "/v1/config/history", nil, stdout, stderr)

	case "rollback":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"version": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, renderHelpText())
			return 0
		}
		rawVer := strings.TrimSpace(pf.strVal("version"))
		if rawVer == "" && len(pf.positionals) == 1 {
			rawVer = strings.TrimSpace(pf.positionals[0])
		} else if len(pf.positionals) > 1 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for config rollback: %v", pf.positionals))
		}
		if rawVer == "" {
			return usageErr(stderr, errors.New("config rollback requires --version <v>"))
		}
		targetVer, err := strconv.ParseInt(rawVer, 10, 64)
		if err != nil || targetVer <= 0 {
			return usageErr(stderr, fmt.Errorf("invalid --version %q (must be a positive integer)", rawVer))
		}
		body := model.ConfigRollbackRequest{TargetVersion: targetVer}
		if ev, ok, err := parseOptionalInt64(global.ExpectedVersion, "expected-version"); err != nil {
			return usageErr(stderr, err)
		} else if ok {
			body.ExpectedVersion = &ev
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/config/rollback", body, stdout, stderr)

	default:
		return usageErr(stderr, fmt.Errorf("unknown config subcommand %q (expected list, describe, get, set, reset, history, or rollback)", sub))
	}
}

func handleHarnessCmd(ctx context.Context, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageErr(stderr, errors.New("harness requires a subcommand: list, status, probe, use, or policy"))
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "list":
		pf, help, err := parseFlags(rest, nil, nil, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, renderHelpText())
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for harness list: %v", pf.positionals))
		}
		return callAndPrint(ctx, global, http.MethodGet, "/v1/harnesses", nil, stdout, stderr)

	case "status":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"branch": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, renderHelpText())
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for harness status: %v", pf.positionals))
		}
		path := "/v1/harness/status"
		if br := strings.TrimSpace(pf.strVal("branch")); br != "" {
			path += "?branch=" + url.QueryEscape(br)
		}
		return callAndPrint(ctx, global, http.MethodGet, path, nil, stdout, stderr)

	case "probe":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"id": true, "harness": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, renderHelpText())
			return 0
		}
		id := strings.TrimSpace(pf.strVal("id"))
		if id == "" {
			id = strings.TrimSpace(pf.strVal("harness"))
		}
		if id == "" && len(pf.positionals) == 1 {
			id = strings.TrimSpace(pf.positionals[0])
		} else if len(pf.positionals) > 1 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for harness probe: %v", pf.positionals))
		}
		if id == "" {
			return usageErr(stderr, errors.New("harness probe requires --id <harness-id>"))
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/harnesses/"+url.PathEscape(id)+"/probe", nil, stdout, stderr)

	case "use":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"id": true, "harness": true, "model": true, "effort": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, renderHelpText())
			return 0
		}
		hid := strings.TrimSpace(pf.strVal("harness"))
		if hid == "" {
			hid = strings.TrimSpace(pf.strVal("id"))
		}
		if hid == "" && len(pf.positionals) == 1 {
			hid = strings.TrimSpace(pf.positionals[0])
		} else if len(pf.positionals) > 1 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for harness use: %v", pf.positionals))
		}
		if hid == "" {
			return usageErr(stderr, errors.New("harness use requires --harness <id> (or positional <id>)"))
		}
		h := model.HarnessKind(hid)
		req := model.ConfigSetRequest{Harness: &h}
		if pf.has("model") {
			m := strings.TrimSpace(pf.strVal("model"))
			req.Model = &m
		}
		if pf.has("effort") {
			ef := strings.TrimSpace(pf.strVal("effort"))
			req.Effort = &ef
		}
		if ev, ok, err := parseOptionalInt64(global.ExpectedVersion, "expected-version"); err != nil {
			return usageErr(stderr, err)
		} else if ok {
			req.ExpectedVersion = &ev
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/config", req, stdout, stderr)

	case "policy":
		return handleHarnessPolicyCmd(ctx, rest, global, stdin, stdout, stderr)

	default:
		return usageErr(stderr, fmt.Errorf("unknown harness subcommand %q (expected list, status, probe, use, or policy)", sub))
	}
}

func handleHarnessPolicyCmd(ctx context.Context, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageErr(stderr, errors.New("harness policy requires a subcommand: get or set"))
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "get":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"id": true, "harness": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, renderHelpText())
			return 0
		}
		id := strings.TrimSpace(pf.strVal("id"))
		if id == "" {
			id = strings.TrimSpace(pf.strVal("harness"))
		}
		if id == "" && len(pf.positionals) == 1 {
			id = strings.TrimSpace(pf.positionals[0])
		}
		if id == "" {
			return usageErr(stderr, errors.New("harness policy get requires --id <harness-id>"))
		}
		return callAndPrint(ctx, global, http.MethodGet, "/v1/harnesses/"+url.PathEscape(id)+"/policy", nil, stdout, stderr)

	case "set":
		pf, help, err := parseFlags(rest,
			map[string]bool{
				"json-stdin":         true,
				"default-autonomous": true,
				"allow-paid":         true,
				"clear-data-scopes":  true,
				"dry-run":            true,
			},
			map[string]bool{
				"id":          true,
				"harness":     true,
				"mode":        true,
				"data-scopes": true,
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
		var body model.HarnessPolicySetRequest
		if pf.boolVal("json-stdin") {
			raw, err := io.ReadAll(stdin)
			if err != nil {
				return usageErr(stderr, fmt.Errorf("read json stdin: %w", err))
			}
			if err := decodeJSONExact(raw, &body); err != nil {
				return usageErr(stderr, err)
			}
		}
		id := strings.TrimSpace(pf.strVal("id"))
		if id == "" {
			id = strings.TrimSpace(pf.strVal("harness"))
		}
		if id == "" && len(pf.positionals) == 1 {
			id = strings.TrimSpace(pf.positionals[0])
		}
		if id == "" {
			id = strings.TrimSpace(body.HarnessID)
		}
		if id == "" {
			return usageErr(stderr, errors.New("harness policy set requires --id <harness-id>"))
		}
		body.HarnessID = id
		if pf.has("mode") {
			m := model.ModelPolicyMode(strings.TrimSpace(pf.strVal("mode")))
			body.Mode = &m
		}
		if pf.has("default-autonomous") {
			v := pf.boolVal("default-autonomous")
			body.DefaultAllowAutonomous = &v
		}
		if pf.has("allow-paid") {
			v := pf.boolVal("allow-paid")
			body.AllowPaid = &v
		}
		if pf.has("clear-data-scopes") {
			body.ClearAllowedDataScopes = pf.boolVal("clear-data-scopes")
		}
		if pf.has("data-scopes") {
			parts := strings.Split(pf.strVal("data-scopes"), ",")
			for _, p := range parts {
				if t := strings.TrimSpace(p); t != "" {
					body.AllowedDataScopes = append(body.AllowedDataScopes, t)
				}
			}
		}
		if pf.has("dry-run") {
			body.DryRun = pf.boolVal("dry-run")
		}
		if ev, ok, err := parseOptionalInt64(global.ExpectedVersion, "expected-version"); err != nil {
			return usageErr(stderr, err)
		} else if ok {
			body.ExpectedVersion = &ev
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/harnesses/"+url.PathEscape(id)+"/policy", body, stdout, stderr)

	default:
		return usageErr(stderr, fmt.Errorf("unknown harness policy subcommand %q (expected get or set)", sub))
	}
}

func handleModelCmd(ctx context.Context, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageErr(stderr, errors.New("model requires a subcommand: list, use, or policy"))
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "list":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"harness": true, "id": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, renderHelpText())
			return 0
		}
		hid := strings.TrimSpace(pf.strVal("harness"))
		if hid == "" {
			hid = strings.TrimSpace(pf.strVal("id"))
		}
		if hid != "" {
			return callAndPrint(ctx, global, http.MethodGet, "/v1/harnesses/"+url.PathEscape(hid)+"/policy", nil, stdout, stderr)
		}
		return callAndPrint(ctx, global, http.MethodGet, "/v1/harnesses", nil, stdout, stderr)

	case "use":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"harness": true, "model": true, "effort": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, renderHelpText())
			return 0
		}
		mid := strings.TrimSpace(pf.strVal("model"))
		if mid == "" && len(pf.positionals) == 1 {
			mid = strings.TrimSpace(pf.positionals[0])
		}
		if mid == "" {
			return usageErr(stderr, errors.New("model use requires --model <model-id> (or positional <model-id>)"))
		}
		req := model.ConfigSetRequest{Model: &mid}
		if pf.has("harness") {
			h := model.HarnessKind(strings.TrimSpace(pf.strVal("harness")))
			req.Harness = &h
		}
		if pf.has("effort") {
			ef := strings.TrimSpace(pf.strVal("effort"))
			req.Effort = &ef
		}
		if ev, ok, err := parseOptionalInt64(global.ExpectedVersion, "expected-version"); err != nil {
			return usageErr(stderr, err)
		} else if ok {
			req.ExpectedVersion = &ev
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/config", req, stdout, stderr)

	case "policy":
		if len(rest) == 0 || rest[0] != "set" {
			return usageErr(stderr, errors.New("model policy requires subcommand: set"))
		}
		pf, help, err := parseFlags(rest[1:],
			map[string]bool{
				"json-stdin":       true,
				"allow-use":        true,
				"allow-autonomous": true,
				"paid":             true,
			},
			map[string]bool{
				"harness":             true,
				"model":               true,
				"data-scope":          true,
				"allowed-data-scopes": true,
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
		var body model.ModelPolicySetRequest
		if pf.boolVal("json-stdin") {
			raw, err := io.ReadAll(stdin)
			if err != nil {
				return usageErr(stderr, fmt.Errorf("read json stdin: %w", err))
			}
			if err := decodeJSONExact(raw, &body); err != nil {
				return usageErr(stderr, err)
			}
		}
		if pf.has("harness") {
			body.HarnessID = strings.TrimSpace(pf.strVal("harness"))
		}
		if pf.has("model") {
			body.ModelID = strings.TrimSpace(pf.strVal("model"))
		}
		if body.HarnessID == "" || body.ModelID == "" {
			return usageErr(stderr, errors.New("model policy set requires --harness <id> and --model <model-id>"))
		}
		if pf.has("allow-use") {
			v := pf.boolVal("allow-use")
			body.AllowUse = &v
		}
		if pf.has("allow-autonomous") {
			v := pf.boolVal("allow-autonomous")
			body.AllowAutonomous = &v
		}
		if pf.has("paid") {
			v := pf.boolVal("paid")
			body.Paid = &v
		}
		if pf.has("data-scope") {
			v := strings.TrimSpace(pf.strVal("data-scope"))
			body.DataScope = &v
		}
		if pf.has("allowed-data-scopes") {
			for _, p := range strings.Split(pf.strVal("allowed-data-scopes"), ",") {
				if t := strings.TrimSpace(p); t != "" {
					body.AllowedDataScopes = append(body.AllowedDataScopes, t)
				}
			}
		}
		if ev, ok, err := parseOptionalInt64(global.ExpectedVersion, "expected-version"); err != nil {
			return usageErr(stderr, err)
		} else if ok {
			body.ExpectedVersion = &ev
		}
		path := "/v1/harnesses/" + url.PathEscape(body.HarnessID) + "/models/" + url.PathEscape(body.ModelID) + "/policy"
		return callAndPrint(ctx, global, http.MethodPost, path, body, stdout, stderr)

	default:
		return usageErr(stderr, fmt.Errorf("unknown model subcommand %q (expected list, use, or policy)", sub))
	}
}

func parseOptionalInt64(raw, name string) (int64, bool, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false, nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("invalid --%s %q: %w", name, s, err)
	}
	return v, true, nil
}
