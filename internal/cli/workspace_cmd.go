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

func handleWorkspace(ctx context.Context, args []string, global ClientConfig, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageErr(stderr, errors.New("workspace requires a subcommand: list, get, or resolve"))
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
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for workspace list: %v", pf.positionals))
		}
		return callAndPrint(ctx, global, http.MethodGet, "/v1/workspaces", nil, stdout, stderr)

	case "get":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"id": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id, err := resolveIDArg(pf, "workspace get")
		if err != nil {
			return usageErr(stderr, err)
		}
		return callAndPrint(ctx, global, http.MethodGet, "/v1/workspaces/"+url.PathEscape(id), nil, stdout, stderr)

	case "resolve":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"path": true, "name": true, "repo-hint": true, "id": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		rootPath := strings.TrimSpace(pf.strVal("path"))
		if rootPath == "" && len(pf.positionals) == 1 {
			rootPath = strings.TrimSpace(pf.positionals[0])
		} else if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected positional arguments: %v", pf.positionals))
		}
		req := model.WorkspaceResolveRequest{
			WorkspaceID: strings.TrimSpace(pf.strVal("id")),
			RootPath:    rootPath,
			Name:        strings.TrimSpace(pf.strVal("name")),
			RepoHint:    strings.TrimSpace(pf.strVal("repo-hint")),
		}
		if req.WorkspaceID == "" && req.RootPath == "" {
			return usageErr(stderr, errors.New("workspace resolve requires --path <dir> or --id <ws-id>"))
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/workspaces/resolve", req, stdout, stderr)

	default:
		return usageErr(stderr, fmt.Errorf("unknown workspace subcommand %q", sub))
	}
}

func handleTask(ctx context.Context, args []string, global ClientConfig, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageErr(stderr, errors.New("task requires a subcommand: list, create, get, update, report, complete, or cancel"))
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "list":
		pf, help, err := parseFlags(
			rest,
			nil,
			map[string]bool{
				"status":    true,
				"cursor":    true,
				"page":      true,
				"page-size": true,
			},
			&global,
		)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for task list: %v", pf.positionals))
		}
		q := url.Values{}
		if ws := strings.TrimSpace(global.Workspace); ws != "" {
			q.Set("workspace", ws)
		}
		if st := strings.TrimSpace(pf.strVal("status")); st != "" {
			q.Set("status", st)
		}
		if cur := strings.TrimSpace(pf.strVal("cursor")); cur != "" {
			q.Set("cursor", cur)
		}
		if pf.has("page") {
			n, err := parsePositiveInt(pf.strVal("page"), "page")
			if err != nil {
				return usageErr(stderr, err)
			}
			q.Set("page", strconv.Itoa(n))
		}
		if pf.has("page-size") {
			n, err := parsePositiveInt(pf.strVal("page-size"), "page-size")
			if err != nil {
				return usageErr(stderr, err)
			}
			q.Set("page_size", strconv.Itoa(n))
		}
		path := "/v1/tasks"
		if enc := q.Encode(); enc != "" {
			path += "?" + enc
		}
		return callAndPrint(ctx, global, http.MethodGet, path, nil, stdout, stderr)

	case "create":
		pf, help, err := parseFlags(rest, nil, map[string]bool{
			"id": true, "title": true, "path": true, "workspace-name": true, "branch": true, "segment": true,
		}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		title := strings.TrimSpace(pf.strVal("title"))
		if title == "" && len(pf.positionals) > 0 {
			title = strings.TrimSpace(strings.Join(pf.positionals, " "))
		}
		if title == "" {
			return usageErr(stderr, errors.New("task create requires --title <title>"))
		}
		req := model.TaskCreateRequest{
			ID:            strings.TrimSpace(pf.strVal("id")),
			Title:         title,
			WorkspaceID:   strings.TrimSpace(global.Workspace),
			RootPath:      strings.TrimSpace(pf.strVal("path")),
			WorkspaceName: strings.TrimSpace(pf.strVal("workspace-name")),
			BranchRef:     strings.TrimSpace(pf.strVal("branch")),
			SegmentID:     strings.TrimSpace(pf.strVal("segment")),
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/tasks", req, stdout, stderr)

	case "get":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"id": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id, err := resolveIDArg(pf, "task get")
		if err != nil {
			return usageErr(stderr, err)
		}
		return callAndPrint(ctx, global, http.MethodGet, "/v1/tasks/"+url.PathEscape(id), nil, stdout, stderr)

	case "update":
		pf, help, err := parseFlags(rest, nil, map[string]bool{
			"id": true, "title": true, "status": true, "note": true, "evidence": true, "branch": true,
		}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id, err := resolveIDArg(pf, "task update")
		if err != nil {
			return usageErr(stderr, err)
		}
		var req model.TaskUpdateRequest
		if pf.has("title") {
			v := pf.strVal("title")
			req.Title = &v
		}
		if pf.has("status") {
			v := pf.strVal("status")
			req.Status = &v
		}
		if pf.has("note") {
			v := pf.strVal("note")
			req.ProgressNote = &v
		}
		if pf.has("evidence") {
			v := pf.strVal("evidence")
			req.Evidence = &v
		}
		if pf.has("branch") {
			v := pf.strVal("branch")
			req.BranchRef = &v
		}
		if strings.TrimSpace(global.ExpectedVersion) != "" {
			v, pErr := strconv.Atoi(strings.TrimSpace(global.ExpectedVersion))
			if pErr != nil {
				return usageErr(stderr, fmt.Errorf("invalid --expected-version %q", global.ExpectedVersion))
			}
			req.ExpectedVersion = &v
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/tasks/"+url.PathEscape(id), req, stdout, stderr)

	case "report":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"id": true, "note": true, "evidence": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id, err := resolveIDArg(pf, "task report")
		if err != nil {
			return usageErr(stderr, err)
		}
		req := model.TaskReportRequest{
			ProgressNote: pf.strVal("note"),
			Evidence:     pf.strVal("evidence"),
		}
		if strings.TrimSpace(global.ExpectedVersion) != "" {
			v, pErr := strconv.Atoi(strings.TrimSpace(global.ExpectedVersion))
			if pErr != nil {
				return usageErr(stderr, fmt.Errorf("invalid --expected-version %q", global.ExpectedVersion))
			}
			req.ExpectedVersion = &v
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/tasks/"+url.PathEscape(id)+"/report", req, stdout, stderr)

	case "complete", "cancel":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"id": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id, err := resolveIDArg(pf, "task "+sub)
		if err != nil {
			return usageErr(stderr, err)
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/tasks/"+url.PathEscape(id)+"/"+sub, nil, stdout, stderr)

	default:
		return usageErr(stderr, fmt.Errorf("unknown task subcommand %q", sub))
	}
}

func handleBranch(ctx context.Context, args []string, global ClientConfig, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "list" {
		rest := args
		if len(args) > 0 && args[0] == "list" {
			rest = args[1:]
		}
		pf, help, err := parseFlags(rest, nil, nil, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for branch list: %v", pf.positionals))
		}
		return callAndPrint(ctx, global, http.MethodGet, "/v1/branches", nil, stdout, stderr)
	}
	return usageErr(stderr, fmt.Errorf("unknown branch subcommand %q", args[0]))
}

func handleEvents(ctx context.Context, args []string, global ClientConfig, stdout, stderr io.Writer) int {
	pf, help, err := parseFlags(args, nil, map[string]bool{
		"after-seq": true, "limit": true, "branch": true, "segment": true, "instance-id": true,
	}, &global)
	if err != nil {
		return usageErr(stderr, err)
	}
	if help {
		_, _ = io.WriteString(stdout, helpText)
		return 0
	}
	if len(pf.positionals) > 0 {
		return usageErr(stderr, fmt.Errorf("unexpected arguments for events: %v", pf.positionals))
	}
	params := url.Values{}
	if pf.has("after-seq") {
		if _, err := strconv.ParseUint(strings.TrimSpace(pf.strVal("after-seq")), 10, 64); err != nil {
			return usageErr(stderr, fmt.Errorf("invalid --after-seq %q", pf.strVal("after-seq")))
		}
		params.Set("after_seq", strings.TrimSpace(pf.strVal("after-seq")))
	}
	if pf.has("limit") {
		limit, err := parsePositiveInt(pf.strVal("limit"), "limit")
		if err != nil {
			return usageErr(stderr, err)
		}
		params.Set("limit", strconv.Itoa(limit))
	}
	if pf.has("branch") {
		params.Set("branch", strings.TrimSpace(pf.strVal("branch")))
	}
	if pf.has("segment") {
		params.Set("segment", strings.TrimSpace(pf.strVal("segment")))
	}
	if pf.has("instance-id") {
		params.Set("instance_id", strings.TrimSpace(pf.strVal("instance-id")))
	}
	path := "/v1/events"
	if encoded := params.Encode(); encoded != "" {
		path += "?" + encoded
	}
	return callAndPrint(ctx, global, http.MethodGet, path, nil, stdout, stderr)
}

func handleClients(ctx context.Context, args []string, global ClientConfig, stdout, stderr io.Writer) int {
	pf, help, err := parseFlags(args, nil, nil, &global)
	if err != nil {
		return usageErr(stderr, err)
	}
	if help {
		_, _ = io.WriteString(stdout, helpText)
		return 0
	}
	if len(pf.positionals) > 0 {
		return usageErr(stderr, fmt.Errorf("unexpected arguments for clients: %v", pf.positionals))
	}
	return callAndPrint(ctx, global, http.MethodGet, "/v1/clients", nil, stdout, stderr)
}

func handleNotifications(ctx context.Context, args []string, global ClientConfig, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageErr(stderr, errors.New("notifications requires a subcommand: list or ack"))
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
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for notifications list: %v", pf.positionals))
		}
		path := "/v1/notifications/pending"
		if pf.boolVal("all") {
			path += "?all=true"
		}
		return callAndPrint(ctx, global, http.MethodGet, path, nil, stdout, stderr)
	case "ack":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"id": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id, err := resolveIDArg(pf, "notifications ack")
		if err != nil {
			return usageErr(stderr, err)
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/notifications/"+url.PathEscape(id)+"/ack", nil, stdout, stderr)
	default:
		return usageErr(stderr, fmt.Errorf("unknown notifications subcommand %q", sub))
	}
}
