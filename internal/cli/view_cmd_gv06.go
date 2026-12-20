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

func handleViewCmd(ctx context.Context, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageErr(stderr, errors.New("view requires a subcommand: bind or refresh"))
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "bind":
		return handleViewBind(ctx, rest, global, stdin, stdout, stderr)
	case "refresh":
		return handleViewRefresh(ctx, rest, global, stdin, stdout, stderr)
	default:
		return usageErr(stderr, fmt.Errorf("unknown view subcommand %q (expected bind or refresh)", sub))
	}
}

func handleViewBind(ctx context.Context, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	pf, help, err := parseFlags(
		args,
		map[string]bool{"json-stdin": true, "stdin": true},
		map[string]bool{
			"execution":     true,
			"step":          true,
			"block":         true,
			"block-index":   true,
			"fields":        true,
			"segment":       true,
			"turn":          true,
			"window-days":   true,
			"window-label":  true,
			"time-field":    true,
			"group-by":      true,
			"unknown-label": true,
			"file":          true,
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
		return usageErr(stderr, fmt.Errorf("unexpected positional arguments for view bind: %v", pf.positionals))
	}

	var body model.ViewBindActionRequest
	if pf.has("file") || pf.boolVal("json-stdin") || pf.boolVal("stdin") {
		src, sErr := readTextSource(pf, "", true, stdin)
		if sErr != nil {
			return usageErr(stderr, sErr)
		}
		raw := src.jsonBytes
		if len(raw) == 0 {
			raw = []byte(src.text)
		}
		if err := decodeJSONExact(raw, &body); err != nil {
			return usageErr(stderr, fmt.Errorf("invalid view bind JSON: %w", err))
		}
	}

	if v := strings.TrimSpace(pf.strVal("execution")); v != "" {
		body.SourceExecutionID = v
	}
	if v := strings.TrimSpace(pf.strVal("step")); v != "" {
		body.ResultStepID = v
	}
	if v := strings.TrimSpace(pf.strVal("block")); v != "" {
		body.BlockID = v
	}
	if pf.has("block-index") {
		idx, pErr := strconv.Atoi(strings.TrimSpace(pf.strVal("block-index")))
		if pErr != nil || idx < 0 {
			return usageErr(stderr, fmt.Errorf("invalid --block-index %q", pf.strVal("block-index")))
		}
		body.BlockIndex = idx
	}
	if v := strings.TrimSpace(pf.strVal("fields")); v != "" {
		parts := strings.Split(v, ",")
		fields := make([]string, 0, len(parts))
		for _, p := range parts {
			if f := strings.TrimSpace(p); f != "" {
				fields = append(fields, f)
			}
		}
		body.AllowedFields = fields
	}
	if v := strings.TrimSpace(pf.strVal("segment")); v != "" {
		body.SegmentID = v
	}
	if v := strings.TrimSpace(pf.strVal("turn")); v != "" {
		body.TurnID = v
	}
	if v := strings.TrimSpace(global.Workspace); v != "" && body.WorkspaceID == "" {
		body.WorkspaceID = v
	}
	if pf.has("window-days") {
		days, pErr := strconv.Atoi(strings.TrimSpace(pf.strVal("window-days")))
		if pErr != nil || days < 0 {
			return usageErr(stderr, fmt.Errorf("invalid --window-days %q", pf.strVal("window-days")))
		}
		body.WindowDays = days
	}
	if v := strings.TrimSpace(pf.strVal("window-label")); v != "" {
		body.WindowLabel = v
	}
	if v := strings.TrimSpace(pf.strVal("time-field")); v != "" {
		body.TimeField = v
	}
	if v := strings.TrimSpace(pf.strVal("group-by")); v != "" {
		body.GroupBy = v
	}
	if v := strings.TrimSpace(pf.strVal("unknown-label")); v != "" {
		body.UnknownLabel = v
	}

	if err := body.Validate(); err != nil {
		return usageErr(stderr, err)
	}
	return callAndPrint(ctx, global, http.MethodPost, "/v1/views/bind", body, stdout, stderr)
}

func handleViewRefresh(ctx context.Context, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	_ = stdin
	pf, help, err := parseFlags(
		args,
		nil,
		map[string]bool{
			"id":               true,
			"segment":          true,
			"generation":       true,
			"attempt-epoch":    true,
			"presentation-rev": true,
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
	id, err := resolveIDArg(pf, "view refresh")
	if err != nil {
		return usageErr(stderr, err)
	}

	body := model.GeneratedViewRefreshRequest{
		DefinitionID:    id,
		ViewerSegmentID: strings.TrimSpace(pf.strVal("segment")),
		RequestID:       strings.TrimSpace(global.RequestID),
		ClientID:        strings.TrimSpace(global.ClientID),
	}
	if pf.has("generation") {
		gen, pErr := strconv.ParseUint(strings.TrimSpace(pf.strVal("generation")), 10, 64)
		if pErr != nil {
			return usageErr(stderr, fmt.Errorf("invalid --generation %q", pf.strVal("generation")))
		}
		body.RefreshGeneration = gen
	}
	if pf.has("attempt-epoch") {
		ep, pErr := strconv.ParseUint(strings.TrimSpace(pf.strVal("attempt-epoch")), 10, 64)
		if pErr != nil {
			return usageErr(stderr, fmt.Errorf("invalid --attempt-epoch %q", pf.strVal("attempt-epoch")))
		}
		body.AttemptEpoch = ep
	}
	if pf.has("presentation-rev") {
		rev, pErr := strconv.ParseInt(strings.TrimSpace(pf.strVal("presentation-rev")), 10, 64)
		if pErr != nil || rev < 1 {
			return usageErr(stderr, fmt.Errorf("invalid --presentation-rev %q", pf.strVal("presentation-rev")))
		}
		body.ExpectedPresentationRev = rev
	}
	return callAndPrint(ctx, global, http.MethodPost, "/v1/views/"+url.PathEscape(id)+"/refresh", body, stdout, stderr)
}
