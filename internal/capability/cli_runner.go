package capability

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/proctree"
)

const cliWaitDelay = 500 * time.Millisecond

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.limit <= 0 {
		return l.buf.Write(p)
	}
	remaining := l.limit - l.buf.Len()
	if remaining <= 0 {
		l.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		_, _ = l.buf.Write(p[:remaining])
		l.truncated = true
		return len(p), nil
	}
	return l.buf.Write(p)
}

func (l *limitedBuffer) String() string {
	return l.buf.String()
}

func (m *Manager) invokeCLI(
	ctx context.Context,
	cfg model.CapabilityConnectionConfig,
	op model.CapabilityOperationSpec,
	req model.CapabilityInvokeRequest,
) model.CapabilityInvokeResult {
	now := m.nowFn().UTC()
	baseResult := model.CapabilityInvokeResult{
		Trackable:  true,
		Source:     fmt.Sprintf("app:%s/%s", cfg.Name, op.Name),
		Connection: cfg.Name,
		Operation:  op.Name,
		Kind:       model.CapabilityKindCLI,
		Account:    cfg.Account,
		ObjectRef:  strings.TrimSpace(req.ObjectRef),
		CheckedAt:  now,
		WokeModel:  false,
	}

	resolvedBin, err := resolveCLIExecutable(cfg.Command)
	if err != nil {
		baseResult.State = model.CapabilityStateFailed
		baseResult.Confirmation = model.ConfirmationRefreshFailed
		baseResult.ErrorCode = "command_not_found"
		baseResult.Error = fmt.Sprintf("command %q not found: %v", cfg.Command, err)
		baseResult.Summary = baseResult.Error
		return baseResult
	}

	// Discrete argument slice: never concatenate into a shell string (V2-04).
	argv := make([]string, 0, len(cfg.BaseArgs)+len(op.CLIArgs)+len(req.Args))
	argv = append(argv, cfg.BaseArgs...)
	argv = append(argv, op.CLIArgs...)
	argv = append(argv, req.Args...)

	launchBin, launchArgs := acpclient.UnwrapLaunchCommand(resolvedBin, argv)

	timeout := resolveOperationTimeout(cfg, op, req)
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		treeMu   sync.Mutex
		tree     *proctree.Tree
		canceled bool
	)

	cmd := exec.CommandContext(callCtx, launchBin, launchArgs...)
	proctree.ConfigureCmd(cmd)
	cmd.WaitDelay = cliWaitDelay
	cmd.Cancel = func() error {
		treeMu.Lock()
		canceled = true
		pt := tree
		treeMu.Unlock()
		if pt != nil {
			return pt.Kill()
		}
		if pt, _ := proctree.Attach(cmd); pt != nil {
			return pt.Kill()
		}
		if cmd.Process != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	if cfg.WorkDir != "" {
		cmd.Dir = cfg.WorkDir
	}
	cmd.Env = buildSanitizedCapabilityEnv(os.Environ(), cfg.CredentialRefs)

	// D42 channels: explicit stdin, file path, or JSON-encoded structured input.
	stdinData, stdinErr := resolveCLIStdin(req)
	if stdinErr != nil {
		baseResult.State = model.CapabilityStateFailed
		baseResult.Confirmation = model.ConfirmationRefreshFailed
		baseResult.ErrorCode = "invalid_stdin"
		baseResult.Error = stdinErr.Error()
		baseResult.Summary = stdinErr.Error()
		return baseResult
	}
	if len(stdinData) > 0 {
		cmd.Stdin = bytes.NewReader(stdinData)
	}

	stdoutBuf := &limitedBuffer{limit: maxOutputBytes}
	stderrBuf := &limitedBuffer{limit: maxOutputBytes}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	runErr := cmd.Start()
	if runErr == nil {
		pt, _ := proctree.Attach(cmd)
		treeMu.Lock()
		tree = pt
		alreadyCanceled := canceled
		treeMu.Unlock()
		if alreadyCanceled && pt != nil {
			_ = pt.Kill()
		}
		runErr = cmd.Wait()
		if pt != nil {
			_ = pt.Kill()
		}
		if errors.Is(runErr, exec.ErrWaitDelay) && callCtx.Err() == nil && cmd.ProcessState != nil && cmd.ProcessState.Success() {
			runErr = nil
		}
	}
	checkedAt := m.nowFn().UTC()
	baseResult.CheckedAt = checkedAt

	if runErr != nil {
		if errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			baseResult.State = model.CapabilityStateUnknown
			baseResult.Confirmation = model.ConfirmationNeedsCheck
			baseResult.ErrorCode = "timeout"
			baseResult.Error = fmt.Sprintf("command timed out after %s; outcome is unknown", timeout)
			baseResult.Summary = baseResult.Error
			baseResult.DelayedNotice = "Command timed out before returning a confirmed state; verify before retrying."
			return baseResult
		}
		if errors.Is(callCtx.Err(), context.Canceled) {
			baseResult.State = model.CapabilityStateUnknown
			baseResult.Confirmation = model.ConfirmationNeedsCheck
			baseResult.ErrorCode = "cancelled"
			baseResult.Error = "command cancelled before completion; outcome is unknown"
			baseResult.Summary = baseResult.Error
			return baseResult
		}

		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			code := exitErr.ExitCode()
			baseResult.ExitCode = &code
			baseResult.State = model.CapabilityStateFailed
			baseResult.Confirmation = model.ConfirmationRefreshFailed
			baseResult.ErrorCode = "exit_nonzero"
			errDetail := strings.TrimSpace(stderrBuf.String())
			if errDetail == "" {
				errDetail = strings.TrimSpace(stdoutBuf.String())
			}
			if errDetail == "" {
				errDetail = runErr.Error()
			}
			baseResult.Error = fmt.Sprintf("command exited with code %d: %s", code, errDetail)
			baseResult.Summary = baseResult.Error
			if errDetail != "" {
				baseResult.Content = m.wrapExternal("cli:"+cfg.Name+"/"+op.Name+":stderr", errDetail)
				baseResult.Wrapped = true
			}
			return baseResult
		}

		baseResult.State = model.CapabilityStateFailed
		baseResult.Confirmation = model.ConfirmationRefreshFailed
		baseResult.ErrorCode = "exec_failed"
		baseResult.Error = fmt.Sprintf("failed to start %q: %v", cfg.Command, runErr)
		baseResult.Summary = baseResult.Error
		return baseResult
	}

	zero := 0
	baseResult.ExitCode = &zero
	rawOut := stdoutBuf.String()
	return m.classifyCapabilityPayload(baseResult, op, req, rawOut, nil)
}

func resolveCLIStdin(req model.CapabilityInvokeRequest) ([]byte, error) {
	if strings.TrimSpace(req.FilePath) != "" {
		return nil, errors.New("server-side file_path is forbidden; read files client-side and pass via stdin or input")
	}
	if req.Stdin != "" {
		return []byte(req.Stdin), nil
	}
	if len(req.Input) > 0 {
		data, err := json.Marshal(req.Input)
		if err != nil {
			return nil, fmt.Errorf("encode input json: %w", err)
		}
		return data, nil
	}
	return nil, nil
}

// buildSanitizedCapabilityEnv strips all Dorothy auth/discovery env vars and unrelated
// host API keys, marks DORO_RESTRICTED=1 so external tools never implicitly gain Dorothy
// owner/segment authority (V2-71), and forwards ONLY explicitly referenced CredentialRefs.
func buildSanitizedCapabilityEnv(hostEnv []string, credRefs []model.CredentialRef) []string {
	stripped := stripDorothyAuthEnv(hostEnv)
	overrides := map[string]string{
		model.RestrictedCallerEnv: "1",
	}
	hostLookup := make(map[string]string, len(hostEnv))
	for _, entry := range hostEnv {
		if k, v, ok := strings.Cut(entry, "="); ok {
			hostLookup[k] = v
		}
	}
	for _, ref := range credRefs {
		if ref.EnvVar == "" || model.IsForbiddenCapabilityCredentialEnv(ref.EnvVar) {
			continue
		}
		if val, ok := hostLookup[ref.EnvVar]; ok {
			overrides[ref.EnvVar] = val
		}
	}
	return acpclient.SanitizeChildEnv(
		stripped,
		overrides,
		"",
		nil,
		string(os.PathListSeparator),
		runtime.GOOS == "windows",
	)
}

func stripDorothyAuthEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if model.IsForbiddenCapabilityCredentialEnv(k) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func resolveOperationTimeout(cfg model.CapabilityConnectionConfig, op model.CapabilityOperationSpec, req model.CapabilityInvokeRequest) time.Duration {
	ms := req.TimeoutMS
	if ms <= 0 {
		ms = op.TimeoutMS
	}
	if ms <= 0 {
		ms = cfg.TimeoutMS
	}
	if ms <= 0 {
		return defaultCapabilityTimeout
	}
	d := time.Duration(ms) * time.Millisecond
	if d > maxCapabilityTimeout {
		return maxCapabilityTimeout
	}
	return d
}

// classifyCapabilityPayload converts raw stdout/MCP text + optional structured map into the
// canonical four-state + ok envelope (ok, empty, failed, unknown, accepted) with D41 fencing.
func (m *Manager) classifyCapabilityPayload(
	res model.CapabilityInvokeResult,
	op model.CapabilityOperationSpec,
	req model.CapabilityInvokeRequest,
	rawText string,
	structured map[string]any,
) model.CapabilityInvokeResult {
	trimmed := strings.TrimSpace(rawText)
	if trimmed != "" {
		res.Content = m.wrapExternal(string(res.Kind)+":"+res.Connection+"/"+res.Operation, trimmed)
		res.Wrapped = true
	}

	// Parse JSON if structured wasn't provided directly by MCP StructuredContent.
	parsedKind := ""
	if structured != nil {
		res.Structured = structured
		parsedKind = "object"
	} else if trimmed != "" {
		if strings.EqualFold(trimmed, "null") {
			parsedKind = "null"
		} else if strings.HasPrefix(trimmed, "{") {
			var obj map[string]any
			if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
				res.State = model.CapabilityStateUnknown
				res.Confirmation = model.ConfirmationNeedsCheck
				res.ErrorCode = "invalid_output_json"
				res.Error = fmt.Sprintf("malformed JSON object returned by %s: %v", res.Source, err)
				res.Summary = res.Error
				return res
			}
			res.Structured = obj
			parsedKind = "object"
		} else if strings.HasPrefix(trimmed, "[") {
			var arr []any
			if err := json.Unmarshal([]byte(trimmed), &arr); err != nil {
				res.State = model.CapabilityStateUnknown
				res.Confirmation = model.ConfirmationNeedsCheck
				res.ErrorCode = "invalid_output_json"
				res.Error = fmt.Sprintf("malformed JSON array returned by %s: %v", res.Source, err)
				res.Summary = res.Error
				return res
			}
			parsedKind = "array"
			if len(arr) == 0 {
				now := res.CheckedAt
				res.State = model.CapabilityStateEmpty
				res.Confirmation = model.ConfirmationConfirmed
				res.ConfirmedAt = &now
				res.Summary = fmt.Sprintf("%s returned empty result set []", res.Source)
				return res
			}
			res.Structured = map[string]any{"items": arr, "count": len(arr)}
		}
	}

	// Empty check: explicit empty stdout, JSON null, empty object {}, or {"items": []}.
	if trimmed == "" && len(res.Structured) == 0 || parsedKind == "null" {
		now := res.CheckedAt
		res.State = model.CapabilityStateEmpty
		res.Confirmation = model.ConfirmationConfirmed
		res.ConfirmedAt = &now
		res.Summary = fmt.Sprintf("%s returned empty result", res.Source)
		return res
	}
	if res.Structured != nil && isStructuredEmpty(res.Structured) {
		now := res.CheckedAt
		res.State = model.CapabilityStateEmpty
		res.Confirmation = model.ConfirmationConfirmed
		res.ConfirmedAt = &now
		res.Summary = fmt.Sprintf("%s returned empty structured result", res.Source)
		return res
	}

	// Extract ObjectRef & TargetRevision from structured fields when available.
	if res.Structured != nil {
		if ref := extractStringField(res.Structured, op.ObjectRefField, "object_ref", "url", "id", "number"); ref != "" {
			res.ObjectRef = ref
		}
		if rev := extractStringField(res.Structured, op.RevisionField, "head_sha", "headRefOid", "target_revision", "revision", "sha", "etag"); rev != "" {
			res.TargetRevision = rev
		}
	}
	if res.ObjectRef == "" {
		res.ObjectRef = strings.TrimSpace(req.ObjectRef)
	}
	// Never echo req.ExpectedRevision into res.TargetRevision: TargetRevision must
	// come strictly from confirmed remote output (V2-11).

	// Accepted / async receipt detection (must NOT be misrepresented as completed).
	if res.Structured != nil && isAcceptedReceipt(res.Structured) {
		res.State = model.CapabilityStateAccepted
		res.Confirmation = model.ConfirmationInProgress
		res.Summary = fmt.Sprintf("%s accepted request; awaiting readback confirmation", res.Source)
		res.DelayedNotice = "Operation was accepted asynchronously; confirm final state via readback."
		return res
	}

	// Expected fields schema check: missing expected fields -> unknown (never silently treated as passing/empty!).
	if len(op.ExpectedFields) > 0 {
		var missing []string
		for _, field := range op.ExpectedFields {
			f := strings.TrimSpace(field)
			if f == "" {
				continue
			}
			if res.Structured == nil {
				missing = append(missing, f)
				continue
			}
			val, exists := res.Structured[f]
			if !exists || isEmptyValue(val) {
				missing = append(missing, f)
			}
		}
		if len(missing) > 0 {
			res.MissingFields = missing
			res.State = model.CapabilityStateUnknown
			res.Confirmation = model.ConfirmationNeedsCheck
			res.ErrorCode = "missing_expected_fields"
			res.Error = fmt.Sprintf("output missing expected fields %v; cannot confirm state", missing)
			res.Summary = res.Error
			return res
		}
	}

	// Verify expected revision against confirmed remote revision (PR #55 review item 4).
	if expRev := strings.TrimSpace(req.ExpectedRevision); expRev != "" {
		if res.TargetRevision == "" {
			res.State = model.CapabilityStateUnknown
			res.Confirmation = model.ConfirmationNeedsCheck
			res.ErrorCode = "revision_unconfirmed"
			res.Error = fmt.Sprintf("output omitted target revision; cannot confirm expected_revision %q", expRev)
			res.Summary = res.Error
			return res
		}
		if res.TargetRevision != expRev {
			res.State = model.CapabilityStateUnknown
			res.Confirmation = model.ConfirmationNeedsCheck
			res.ErrorCode = "revision_mismatch"
			res.Error = fmt.Sprintf("remote revision %q does not match expected_revision %q", res.TargetRevision, expRev)
			res.Summary = res.Error
			return res
		}
	}

	now := res.CheckedAt
	res.State = model.CapabilityStateOK
	res.Confirmation = model.ConfirmationConfirmed
	res.ConfirmedAt = &now
	if res.TargetRevision != "" && res.ObjectRef != "" {
		res.Summary = fmt.Sprintf("%s confirmed %s @ %s", res.Source, res.ObjectRef, res.TargetRevision)
	} else if res.ObjectRef != "" {
		res.Summary = fmt.Sprintf("%s confirmed %s", res.Source, res.ObjectRef)
	} else {
		res.Summary = fmt.Sprintf("%s returned confirmed output", res.Source)
	}
	return res
}

func isStructuredEmpty(obj map[string]any) bool {
	if len(obj) == 0 {
		return true
	}
	if len(obj) == 1 {
		if items, ok := obj["items"]; ok {
			if arr, isArr := items.([]any); isArr && len(arr) == 0 {
				return true
			}
		}
		if results, ok := obj["results"]; ok {
			if arr, isArr := results.([]any); isArr && len(arr) == 0 {
				return true
			}
		}
	}
	return false
}

func isAcceptedReceipt(obj map[string]any) bool {
	if v, ok := obj["accepted"].(bool); ok && v {
		return true
	}
	if status, ok := obj["status"].(string); ok {
		switch strings.ToLower(strings.TrimSpace(status)) {
		case "accepted", "queued", "pending_confirmation", "in_progress":
			return true
		}
	}
	return false
}

func extractStringField(obj map[string]any, candidates ...string) string {
	for _, key := range candidates {
		k := strings.TrimSpace(key)
		if k == "" {
			continue
		}
		val, ok := obj[k]
		if !ok || val == nil {
			continue
		}
		switch x := val.(type) {
		case string:
			if s := strings.TrimSpace(x); s != "" {
				return s
			}
		case float64:
			return fmt.Sprintf("%.0f", x)
		case int:
			return fmt.Sprintf("%d", x)
		case json.Number:
			if s := strings.TrimSpace(x.String()); s != "" {
				return s
			}
		}
	}
	return ""
}
