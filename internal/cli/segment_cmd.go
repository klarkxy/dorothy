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

func handleSegmentCmd(ctx context.Context, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageErr(stderr, errors.New("segment requires a subcommand: list, tree, read, fork, message, steer, takeover, release, pause, resume, cancel, seal, merge, or rotate"))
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
			return usageErr(stderr, fmt.Errorf("unexpected arguments for segment list: %v", pf.positionals))
		}
		return callAndPrint(ctx, global, http.MethodGet, "/v1/segments", nil, stdout, stderr)

	case "tree":
		pf, help, err := parseFlags(rest, nil, nil, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for segment tree: %v", pf.positionals))
		}
		return callAndPrint(ctx, global, http.MethodGet, "/v1/segments/tree", nil, stdout, stderr)

	case "read":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"id": true, "segment": true, "branch": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id, err := resolveSegmentTargetArg(pf, "segment read")
		if err != nil {
			return usageErr(stderr, err)
		}
		return callAndPrint(ctx, global, http.MethodGet, "/v1/segments/"+url.PathEscape(id), nil, stdout, stderr)

	case "fork":
		pf, help, err := parseFlags(rest,
			map[string]bool{"allow-fork": true},
			map[string]bool{
				"parent": true, "branch": true, "role": true,
				"from-msg": true, "anchor-msg": true, "brief": true,
				"task": true, "harness": true, "model": true, "dir": true,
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
		req := model.SegmentForkRequest{
			ParentSegmentID:   strings.TrimSpace(pf.strVal("parent")),
			BranchRef:         strings.TrimSpace(pf.strVal("branch")),
			Role:              model.SegmentRole(strings.TrimSpace(pf.strVal("role"))),
			ForkFromMsgID:     strings.TrimSpace(pf.strVal("from-msg")),
			AnchorMasterMsgID: strings.TrimSpace(pf.strVal("anchor-msg")),
			Brief:             strings.TrimSpace(pf.strVal("brief")),
			WorkspaceID:       strings.TrimSpace(global.Workspace),
			WorkspaceDir:      strings.TrimSpace(pf.strVal("dir")),
			TaskID:            strings.TrimSpace(pf.strVal("task")),
			Harness:           model.HarnessKind(strings.TrimSpace(pf.strVal("harness"))),
			Model:             strings.TrimSpace(pf.strVal("model")),
		}
		if pf.has("allow-fork") {
			v := pf.boolVal("allow-fork")
			req.AllowFork = &v
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/segments/fork", req, stdout, stderr)

	case "message":
		pf, help, err := parseFlags(rest,
			map[string]bool{"stdin": true},
			map[string]bool{"id": true, "segment": true, "branch": true, "text": true, "file": true, "controller": true, "anchor-msg": true},
			&global,
		)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id, err := resolveSegmentTargetArg(pf, "segment message")
		if err != nil {
			return usageErr(stderr, err)
		}
		src, err := readTextSource(pf, "text", false, stdin)
		if err != nil {
			return usageErr(stderr, err)
		}
		req := model.SegmentMessageRequest{
			SegmentID:         id,
			Text:              src.text,
			Controller:        strings.TrimSpace(pf.strVal("controller")),
			AnchorMasterMsgID: strings.TrimSpace(pf.strVal("anchor-msg")),
		}
		if exp, ok, pErr := parseOptionalExpectedVersion(global.ExpectedVersion); pErr != nil {
			return usageErr(stderr, pErr)
		} else if ok {
			req.ExpectedVersion = &exp
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/segments/"+url.PathEscape(id)+"/messages", req, stdout, stderr)

	case "steer":
		pf, help, err := parseFlags(rest,
			map[string]bool{"interrupt": true, "stdin": true},
			map[string]bool{"id": true, "segment": true, "branch": true, "text": true, "file": true, "anchor-msg": true, "source-segment": true},
			&global,
		)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id, err := resolveSegmentTargetArg(pf, "segment steer")
		if err != nil {
			return usageErr(stderr, err)
		}
		src, err := readTextSource(pf, "text", false, stdin)
		if err != nil {
			return usageErr(stderr, err)
		}
		req := model.SegmentSteerRequest{
			TargetSegmentID:   id,
			SourceSegmentID:   strings.TrimSpace(pf.strVal("source-segment")),
			Text:              src.text,
			Interrupt:         pf.boolVal("interrupt"),
			AnchorMasterMsgID: strings.TrimSpace(pf.strVal("anchor-msg")),
		}
		if exp, ok, pErr := parseOptionalExpectedVersion(global.ExpectedVersion); pErr != nil {
			return usageErr(stderr, pErr)
		} else if ok {
			req.ExpectedVersion = &exp
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/segments/"+url.PathEscape(id)+"/steer", req, stdout, stderr)

	case "takeover", "release", "pause", "resume", "cancel":
		pf, help, err := parseFlags(rest,
			nil,
			map[string]bool{"id": true, "segment": true, "branch": true, "controller": true, "reason": true, "note": true},
			&global,
		)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id, err := resolveSegmentTargetArg(pf, "segment "+sub)
		if err != nil {
			return usageErr(stderr, err)
		}
		req := model.SegmentControlRequest{
			SegmentID:  id,
			Controller: strings.TrimSpace(pf.strVal("controller")),
			Reason:     strings.TrimSpace(pf.strVal("reason")),
			Note:       strings.TrimSpace(pf.strVal("note")),
		}
		if exp, ok, pErr := parseOptionalExpectedVersion(global.ExpectedVersion); pErr != nil {
			return usageErr(stderr, pErr)
		} else if ok {
			req.ExpectedVersion = &exp
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/segments/"+url.PathEscape(id)+"/"+sub, req, stdout, stderr)

	case "seal":
		pf, help, err := parseFlags(rest,
			map[string]bool{"force": true},
			map[string]bool{"id": true, "segment": true, "summary": true, "source": true},
			&global,
		)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id, err := resolveSegmentTargetArg(pf, "segment seal")
		if err != nil {
			return usageErr(stderr, err)
		}
		req := model.SegmentSealRequest{
			SegmentID:     id,
			HandoffSource: strings.TrimSpace(pf.strVal("source")),
			Summary:       strings.TrimSpace(pf.strVal("summary")),
			Force:         pf.boolVal("force"),
		}
		if exp, ok, pErr := parseOptionalExpectedVersion(global.ExpectedVersion); pErr != nil {
			return usageErr(stderr, pErr)
		} else if ok {
			req.ExpectedVersion = &exp
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/segments/"+url.PathEscape(id)+"/seal", req, stdout, stderr)

	case "merge":
		pf, help, err := parseFlags(rest,
			nil,
			map[string]bool{"id": true, "segment": true, "target": true, "summary": true},
			&global,
		)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		id, err := resolveSegmentTargetArg(pf, "segment merge")
		if err != nil {
			return usageErr(stderr, err)
		}
		req := model.SegmentMergeRequest{
			SourceSegmentID: id,
			TargetRef:       strings.TrimSpace(pf.strVal("target")),
			Summary:         strings.TrimSpace(pf.strVal("summary")),
		}
		if exp, ok, pErr := parseOptionalExpectedVersion(global.ExpectedVersion); pErr != nil {
			return usageErr(stderr, pErr)
		} else if ok {
			req.ExpectedVersion = &exp
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/segments/"+url.PathEscape(id)+"/merge", req, stdout, stderr)

	case "rotate":
		pf, help, err := parseFlags(rest, map[string]bool{"force": true}, map[string]bool{"reason": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		if len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected arguments for segment rotate: %v", pf.positionals))
		}
		body := model.RotateRequest{
			Reason: pf.strVal("reason"),
			Force:  pf.boolVal("force"),
		}
		return callAndPrint(ctx, global, http.MethodPost, "/v1/segment/rotate", body, stdout, stderr)

	default:
		return usageErr(stderr, fmt.Errorf("unknown segment subcommand %q", sub))
	}
}

func handleHistoryReadSegment(ctx context.Context, args []string, global ClientConfig, stdout, stderr io.Writer) int {
	pf, help, err := parseFlags(args, nil, map[string]bool{"segment": true, "id": true, "branch": true}, &global)
	if err != nil {
		return usageErr(stderr, err)
	}
	if help {
		_, _ = io.WriteString(stdout, helpText)
		return 0
	}
	id, err := resolveSegmentTargetArg(pf, "history read")
	if err != nil {
		return usageErr(stderr, err)
	}
	return callAndPrint(ctx, global, http.MethodGet, "/v1/history/segment/"+url.PathEscape(id), nil, stdout, stderr)
}

func resolveSegmentTargetArg(pf *parsedFlags, cmdName string) (string, error) {
	for _, key := range []string{"segment", "id", "branch"} {
		if v := strings.TrimSpace(pf.strVal(key)); v != "" {
			return v, nil
		}
	}
	if len(pf.positionals) == 1 && strings.TrimSpace(pf.positionals[0]) != "" {
		return strings.TrimSpace(pf.positionals[0]), nil
	}
	return "", fmt.Errorf("%s requires --segment <id>, --id <id>, --branch <ref>, or positional <id>", cmdName)
}

func parseOptionalExpectedVersion(raw string) (int64, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, false, nil
	}
	v, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || v < 0 {
		return 0, false, fmt.Errorf("invalid --expected-version %q", raw)
	}
	return v, true, nil
}
