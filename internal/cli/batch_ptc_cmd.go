package cli

import (
	"bytes"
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

func handleBatch(ctx context.Context, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	return runTemporaryReflexCLI(ctx, args, model.ReflexModeBatch, global, stdin, stdout, stderr)
}

func handleReflex(ctx context.Context, args []string, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageErr(stderr, errors.New("reflex requires a subcommand: run, status, list, show, save, test-run, enable, update, pause, resume, rollback, revoke, runs, candidate, grant, emit, watch-pr, show-pr, poll-pr, judgments, or resolve"))
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "run":
		return runTemporaryReflexCLI(ctx, rest, model.ReflexModePTC, global, stdin, stdout, stderr)
	case "status", "get":
		pf, help, err := parseFlags(rest, nil, map[string]bool{"id": true, "request-id": true}, &global)
		if err != nil {
			return usageErr(stderr, err)
		}
		if help {
			_, _ = io.WriteString(stdout, helpText)
			return 0
		}
		reqID := strings.TrimSpace(pf.strVal("request-id"))
		if reqID == "" {
			reqID = strings.TrimSpace(global.RequestID)
		}
		if reqID == "" {
			reqID = strings.TrimSpace(pf.strVal("id"))
		}
		if reqID == "" && len(pf.positionals) == 1 {
			reqID = strings.TrimSpace(pf.positionals[0])
		} else if reqID != "" && len(pf.positionals) > 0 {
			return usageErr(stderr, fmt.Errorf("unexpected positional arguments for reflex %s: %v", sub, pf.positionals))
		}
		if reqID == "" {
			return usageErr(stderr, fmt.Errorf("reflex %s requires --request-id <id>", sub))
		}
		return callAndPrint(ctx, global, http.MethodGet, "/v1/reflex/runs/"+url.PathEscape(reqID), nil, stdout, stderr)
	default:
		return handleReflexRuleSubcommand(ctx, sub, rest, global, stdin, stdout, stderr)
	}
}

func runTemporaryReflexCLI(ctx context.Context, args []string, defaultMode model.ReflexMode, global ClientConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	pf, help, err := parseFlags(
		args,
		map[string]bool{
			"stdin":                true,
			"json-stdin":           true,
			"dry-run":              true,
			"continue-independent": true,
			"continue-on-error":    true,
		},
		map[string]bool{
			"plan":             true,
			"file":             true,
			"request-id":       true,
			"error-policy":     true,
			"timeout-ms":       true,
			"step-timeout-ms":  true,
			"max-steps":        true,
			"max-records":      true,
			"max-concurrency":  true,
			"max-output-bytes": true,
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
		return usageErr(stderr, fmt.Errorf("unexpected positional arguments: %v", pf.positionals))
	}

	raw, err := readReflexJSONPayload(pf, stdin)
	if err != nil {
		return usageErr(stderr, err)
	}

	req, err := parseCLIReflexPayload(raw, defaultMode)
	if err != nil {
		return usageErr(stderr, err)
	}

	if pf.has("request-id") {
		req.RequestID = strings.TrimSpace(pf.strVal("request-id"))
	} else if strings.TrimSpace(global.RequestID) != "" {
		req.RequestID = strings.TrimSpace(global.RequestID)
	}
	if pf.boolVal("dry-run") {
		req.DryRun = true
	}
	if pf.boolVal("continue-independent") || pf.boolVal("continue-on-error") {
		req.ErrorPolicy = model.ReflexContinueIndependent
	}
	if pf.has("error-policy") {
		req.ErrorPolicy = model.ReflexErrorPolicy(strings.TrimSpace(pf.strVal("error-policy")))
	}
	if pf.has("timeout-ms") {
		n, err := parsePositiveInt(pf.strVal("timeout-ms"), "timeout-ms")
		if err != nil {
			return usageErr(stderr, err)
		}
		req.Budget.TimeoutMs = n
	}
	if pf.has("step-timeout-ms") {
		n, err := parsePositiveInt(pf.strVal("step-timeout-ms"), "step-timeout-ms")
		if err != nil {
			return usageErr(stderr, err)
		}
		req.Budget.StepTimeoutMs = n
	}
	if pf.has("max-steps") {
		n, err := parsePositiveInt(pf.strVal("max-steps"), "max-steps")
		if err != nil {
			return usageErr(stderr, err)
		}
		req.Budget.MaxSteps = n
	}
	if pf.has("max-records") {
		n, err := parsePositiveInt(pf.strVal("max-records"), "max-records")
		if err != nil {
			return usageErr(stderr, err)
		}
		req.Budget.MaxRecords = n
	}
	if pf.has("max-output-bytes") {
		n, err := parsePositiveInt(pf.strVal("max-output-bytes"), "max-output-bytes")
		if err != nil {
			return usageErr(stderr, err)
		}
		req.Budget.MaxOutputBytes = n
	}
	if pf.has("max-concurrency") {
		n, err := parsePositiveInt(pf.strVal("max-concurrency"), "max-concurrency")
		if err != nil {
			return usageErr(stderr, err)
		}
		req.Budget.MaxConcurrency = n
	}

	return callAndPrint(ctx, global, http.MethodPost, "/v1/reflex/run", req, stdout, stderr)
}

// readReflexJSONPayload reuses readTextSource's raw --file / --json-stdin / --stdin
// path so multi-step JSON avoids shell escaping or argument splitting (D43).
func readReflexJSONPayload(pf *parsedFlags, stdin io.Reader) ([]byte, error) {
	src, err := readTextSource(pf, "plan", true, stdin)
	if err != nil {
		return nil, err
	}
	if src.fromJSON {
		return src.jsonBytes, nil
	}
	return []byte(src.text), nil
}

func parseCLIReflexPayload(raw []byte, defaultMode model.ReflexMode) (model.TemporaryReflexRequest, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return model.TemporaryReflexRequest{}, errors.New("empty temporary reflex JSON payload")
	}
	if trimmed[0] == '[' {
		var steps []model.ReflexStep
		if err := json.Unmarshal(trimmed, &steps); err != nil {
			return model.TemporaryReflexRequest{}, fmt.Errorf("invalid steps JSON array: %w", err)
		}
		return model.TemporaryReflexRequest{
			Mode:  defaultMode,
			Steps: steps,
		}, nil
	}
	var req model.TemporaryReflexRequest
	if err := json.Unmarshal(trimmed, &req); err != nil {
		return model.TemporaryReflexRequest{}, fmt.Errorf("invalid temporary reflex JSON object: %w", err)
	}
	if req.Mode == "" {
		req.Mode = defaultMode
	}
	return req, nil
}
