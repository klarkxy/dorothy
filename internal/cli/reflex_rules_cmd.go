package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"dorothy/internal/model"
)

func handleReflexRuleSubcommand(ctx context.Context, sub string, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	switch sub {
	case "list":
		pf, help, err := parseFlags(args, map[string]bool{"all": true}, nil, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected positional arguments for reflex list: %v", pf.positionals))
		}
		path := "/v1/reflex/rules"
		if pf.boolVal("all") {
			path += "?all=true"
		}
		return callAndPrint(ctx, global, http.MethodGet, path, nil, stdout, stderr)

	case "show":
		id, ok, code := parseRequiredIDFlag(args, "reflex show", &global, stdout, stderr)
		if !ok {
			return code
		}
		return callAndPrint(ctx, global, http.MethodGet, "/v1/reflex/rules/"+url.PathEscape(id), nil, stdout, stderr)

	case "save":
		raw, ok, code := parseReflexJSONInput(args, "reflex save", &global, stdin, stdout, stderr)
		if !ok {
			return code
		}
		var req model.ReflexRuleCreateRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return usageErr(stderr, fmt.Errorf("invalid reflex rule JSON: %w", err))
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/reflex/rules", req, stdout, stderr)

	case "test-run":
		pf, help, err := parseFlags(
			args,
			map[string]bool{"stdin": true, "json-stdin": true},
			map[string]bool{"id": true, "grant": true, "file": true, "plan": true},
			&global,
		)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id := strings.TrimSpace(pf.strVal("id"))
		if id == "" && len(pf.positionals) == 1 {
			id = strings.TrimSpace(pf.positionals[0])
		}
		if id == "" {
			return usageErr(stderr, errors.New("reflex test-run requires --id <rule-id>"))
		}
		var req model.ReflexTrialRequest
		if pf.has("file") || pf.has("plan") || pf.boolVal("stdin") || pf.boolVal("json-stdin") {
			raw, rErr := readReflexJSONPayload(pf, stdin)
			if rErr != nil {
				return usageErr(stderr, rErr)
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				return usageErr(stderr, fmt.Errorf("invalid test-run JSON: %w", err))
			}
		}
		if g := strings.TrimSpace(pf.strVal("grant")); g != "" {
			req.GrantID = g
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/reflex/rules/"+url.PathEscape(id)+"/test-run", req, stdout, stderr)

	case "enable":
		pf, help, err := parseFlags(args, nil, map[string]bool{"id": true, "grant": true, "reason": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id := strings.TrimSpace(pf.strVal("id"))
		if id == "" && len(pf.positionals) == 1 {
			id = strings.TrimSpace(pf.positionals[0])
		}
		if id == "" {
			return usageErr(stderr, errors.New("reflex enable requires --id <rule-id>"))
		}
		req := model.ReflexRuleEnableRequest{
			GrantID: strings.TrimSpace(pf.strVal("grant")),
			Reason:  strings.TrimSpace(pf.strVal("reason")),
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/reflex/rules/"+url.PathEscape(id)+"/enable", req, stdout, stderr)

	case "update":
		pf, help, err := parseFlags(
			args,
			map[string]bool{"stdin": true, "json-stdin": true},
			map[string]bool{"id": true, "file": true, "plan": true},
			&global,
		)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id := strings.TrimSpace(pf.strVal("id"))
		if id == "" && len(pf.positionals) == 1 {
			id = strings.TrimSpace(pf.positionals[0])
		}
		if id == "" {
			return usageErr(stderr, errors.New("reflex update requires --id <rule-id>"))
		}
		raw, rErr := readReflexJSONPayload(pf, stdin)
		if rErr != nil {
			return usageErr(stderr, rErr)
		}
		var req model.ReflexRuleUpdateRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return usageErr(stderr, fmt.Errorf("invalid reflex update JSON: %w", err))
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/reflex/rules/"+url.PathEscape(id)+"/update", req, stdout, stderr)

	case "pause", "resume", "revoke":
		pf, help, err := parseFlags(args, nil, map[string]bool{"id": true, "reason": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id := strings.TrimSpace(pf.strVal("id"))
		if id == "" && len(pf.positionals) == 1 {
			id = strings.TrimSpace(pf.positionals[0])
		}
		if id == "" {
			return usageErr(stderr, fmt.Errorf("reflex %s requires --id <rule-id>", sub))
		}
		req := model.ReflexRuleReasonRequest{Reason: strings.TrimSpace(pf.strVal("reason"))}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/reflex/rules/"+url.PathEscape(id)+"/"+sub, req, stdout, stderr)

	case "rollback":
		pf, help, err := parseFlags(args, nil, map[string]bool{"id": true, "version": true, "reason": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id := strings.TrimSpace(pf.strVal("id"))
		if id == "" && len(pf.positionals) == 1 {
			id = strings.TrimSpace(pf.positionals[0])
		}
		if id == "" {
			return usageErr(stderr, errors.New("reflex rollback requires --id <rule-id>"))
		}
		ver, pErr := parsePositiveInt(pf.strVal("version"), "version")
		if pErr != nil {
			return usageErr(stderr, pErr)
		}
		req := model.ReflexRuleRollbackRequest{
			TargetVersion: ver,
			Reason:        strings.TrimSpace(pf.strVal("reason")),
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/reflex/rules/"+url.PathEscape(id)+"/rollback", req, stdout, stderr)

	case "runs":
		pf, help, err := parseFlags(args, nil, map[string]bool{"rule": true, "id": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		ruleID := strings.TrimSpace(pf.strVal("rule"))
		if ruleID == "" {
			ruleID = strings.TrimSpace(pf.strVal("id"))
		}
		path := "/v1/reflex/runs"
		if ruleID != "" {
			path += "?rule_id=" + url.QueryEscape(ruleID)
		}
		return callAndPrint(ctx, global, http.MethodGet, path, nil, stdout, stderr)

	case "emit":
		raw, ok, code := parseReflexJSONInput(args, "reflex emit", &global, stdin, stdout, stderr)
		if !ok {
			return code
		}
		var ev model.ReflexEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return usageErr(stderr, fmt.Errorf("invalid reflex event JSON: %w", err))
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/reflex/events", ev, stdout, stderr)

	case "watch-pr":
		raw, ok, code := parseReflexJSONInput(args, "reflex watch-pr", &global, stdin, stdout, stderr)
		if !ok {
			return code
		}
		var req model.PRTrackingSpec
		if err := json.Unmarshal(raw, &req); err != nil {
			return usageErr(stderr, fmt.Errorf("invalid PR watch JSON: %w", err))
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/reflex/pr", req, stdout, stderr)
	case "poll-pr", "show-pr":
		pf, help, err := parseFlags(args, nil, map[string]bool{"id": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id := strings.TrimSpace(pf.strVal("id"))
		if id == "" || len(pf.positionals) != 0 {
			return usageErr(stderr, fmt.Errorf("reflex %s requires --id <rule-id>", sub))
		}
		path := "/v1/reflex/pr/" + url.PathEscape(id)
		if sub == "poll-pr" {
			return callAndPrint(ctx, global, http.MethodPost, path+"/poll", nil, stdout, stderr)
		}
		return callAndPrint(ctx, global, http.MethodGet, path, nil, stdout, stderr)
	case "resolve":
		pf, help, err := parseFlags(args, nil, map[string]bool{"id": true, "answer": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id, answer := strings.TrimSpace(pf.strVal("id")), strings.TrimSpace(pf.strVal("answer"))
		if id == "" || answer == "" || len(pf.positionals) != 0 {
			return usageErr(stderr, errors.New("reflex resolve requires --id <judgment-id> --answer <text>"))
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/reflex/judgments/"+url.PathEscape(id)+"/resolve", map[string]string{"answer": answer}, stdout, stderr)

	case "judgments":
		pf, help, err := parseFlags(args, nil, map[string]bool{"rule": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		path := "/v1/reflex/judgments"
		if ruleID := strings.TrimSpace(pf.strVal("rule")); ruleID != "" {
			path += "?rule_id=" + url.QueryEscape(ruleID)
		}
		return callAndPrint(ctx, global, http.MethodGet, path, nil, stdout, stderr)

	case "candidate":
		return handleReflexCandidateCLI(ctx, args, global, stdin, stdout, stderr)

	case "grant":
		return handleReflexGrantCLI(ctx, args, global, stdin, stdout, stderr)

	default:
		return usageErr(stderr, fmt.Errorf("unknown reflex subcommand %q", sub))
	}
}

func handleReflexCandidateCLI(ctx context.Context, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageErr(stderr, errors.New("reflex candidate requires a subcommand: list, add, test-run, or promote"))
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "list":
		pf, help, err := parseFlags(rest, map[string]bool{"all": true}, nil, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		path := "/v1/reflex/candidates"
		if pf.boolVal("all") {
			path += "?all=true"
		}
		return callAndPrint(ctx, global, http.MethodGet, path, nil, stdout, stderr)

	case "add":
		raw, ok, code := parseReflexJSONInput(rest, "reflex candidate add", &global, stdin, stdout, stderr)
		if !ok {
			return code
		}
		var req model.ReflexCandidateCreateRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return usageErr(stderr, fmt.Errorf("invalid candidate JSON: %w", err))
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/reflex/candidates", req, stdout, stderr)

	case "test-run":
		pf, help, err := parseFlags(
			rest,
			map[string]bool{"stdin": true, "json-stdin": true},
			map[string]bool{"id": true, "grant": true, "file": true, "plan": true},
			&global,
		)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id := strings.TrimSpace(pf.strVal("id"))
		if id == "" && len(pf.positionals) == 1 {
			id = strings.TrimSpace(pf.positionals[0])
		}
		if id == "" {
			return usageErr(stderr, errors.New("reflex candidate test-run requires --id <cand-id>"))
		}
		var req model.ReflexTrialRequest
		if pf.has("file") || pf.has("plan") || pf.boolVal("stdin") || pf.boolVal("json-stdin") {
			raw, rErr := readReflexJSONPayload(pf, stdin)
			if rErr != nil {
				return usageErr(stderr, rErr)
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				return usageErr(stderr, fmt.Errorf("invalid test-run JSON: %w", err))
			}
		}
		if g := strings.TrimSpace(pf.strVal("grant")); g != "" {
			req.GrantID = g
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/reflex/candidates/"+url.PathEscape(id)+"/test-run", req, stdout, stderr)

	case "promote":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"id": true, "name": true, "grant": true, "recipient": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id := strings.TrimSpace(pf.strVal("id"))
		if id == "" && len(pf.positionals) == 1 {
			id = strings.TrimSpace(pf.positionals[0])
		}
		if id == "" {
			return usageErr(stderr, errors.New("reflex candidate promote requires --id <cand-id>"))
		}
		req := model.ReflexCandidatePromoteRequest{
			Name:      strings.TrimSpace(pf.strVal("name")),
			GrantID:   strings.TrimSpace(pf.strVal("grant")),
			Workspace: strings.TrimSpace(global.Workspace),
			Recipient: strings.TrimSpace(pf.strVal("recipient")),
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/reflex/candidates/"+url.PathEscape(id)+"/promote", req, stdout, stderr)

	default:
		return usageErr(stderr, fmt.Errorf("unknown reflex candidate subcommand %q", sub))
	}
}

func handleReflexGrantCLI(ctx context.Context, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageErr(stderr, errors.New("reflex grant requires a subcommand: list, add, narrow, or revoke"))
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "list":
		return callAndPrint(ctx, global, http.MethodGet, "/v1/reflex/grants", nil, stdout, stderr)

	case "add":
		raw, ok, code := parseReflexJSONInput(rest, "reflex grant add", &global, stdin, stdout, stderr)
		if !ok {
			return code
		}
		var req model.ReflexGrantCreateRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return usageErr(stderr, fmt.Errorf("invalid grant JSON: %w", err))
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/reflex/grants", req, stdout, stderr)

	case "revoke":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"id": true, "reason": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id := strings.TrimSpace(pf.strVal("id"))
		if id == "" && len(pf.positionals) == 1 {
			id = strings.TrimSpace(pf.positionals[0])
		}
		if id == "" {
			return usageErr(stderr, errors.New("reflex grant revoke requires --id <grant-id>"))
		}
		req := model.ReflexRuleReasonRequest{Reason: strings.TrimSpace(pf.strVal("reason"))}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/reflex/grants/"+url.PathEscape(id)+"/revoke", req, stdout, stderr)

	case "narrow":
		pf, help, err := parseFlags(rest, map[string]bool{"stdin": true, "json-stdin": true}, map[string]bool{"id": true, "file": true, "plan": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id := strings.TrimSpace(pf.strVal("id"))
		if id == "" && len(pf.positionals) == 1 {
			id = strings.TrimSpace(pf.positionals[0])
		}
		if id == "" {
			return usageErr(stderr, errors.New("reflex grant narrow requires --id <grant-id>"))
		}
		raw, rErr := readReflexJSONPayload(pf, stdin)
		if rErr != nil {
			return usageErr(stderr, rErr)
		}
		var req model.ReflexGrantNarrowRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return usageErr(stderr, fmt.Errorf("invalid grant narrow JSON: %w", err))
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/reflex/grants/"+url.PathEscape(id)+"/narrow", req, stdout, stderr)

	default:
		return usageErr(stderr, fmt.Errorf("unknown reflex grant subcommand %q", sub))
	}
}

func parseRequiredIDFlag(args []string, cmdName string, global *ClientConfig, stdout, stderr io.Writer) (string, bool, int) {
	pf, help, err := parseFlags(args, nil, map[string]bool{"id": true}, global)
	if err != nil {
		return "", false, usageErr(stderr, err)
	}
	if help {
		_, _ = io.WriteString(stdout, helpText)
		return "", false, 0
	}
	id := strings.TrimSpace(pf.strVal("id"))
	if id == "" && len(pf.positionals) == 1 {
		id = strings.TrimSpace(pf.positionals[0])
	}
	if id == "" {
		return "", false, usageErr(stderr, fmt.Errorf("%s requires --id <id>", cmdName))
	}
	return id, true, 0
}

func parseReflexJSONInput(args []string, cmdName string, global *ClientConfig, stdin io.Reader, stdout, stderr io.Writer) ([]byte, bool, int) {
	pf, help, err := parseFlags(
		args,
		map[string]bool{"stdin": true, "json-stdin": true},
		map[string]bool{"file": true, "plan": true},
		global,
	)
	if err != nil {
		return nil, false, usageErr(stderr, err)
	}
	if help {
		_, _ = io.WriteString(stdout, helpText)
		return nil, false, 0
	}
	if len(pf.positionals) > 0 {
		return nil, false, usageErr(stderr, fmt.Errorf("unexpected positional arguments for %s: %v", cmdName, pf.positionals))
	}
	raw, rErr := readReflexJSONPayload(pf, stdin)
	if rErr != nil {
		return nil, false, usageErr(stderr, rErr)
	}
	return raw, true, 0
}
