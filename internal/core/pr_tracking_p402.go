package core

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"dorothy/internal/model"
	"dorothy/internal/persona"
	"dorothy/internal/storage"
)

const prTrackingMetaPrefix = storage.PRTrackingMetaPrefix

// savePRTrackingRecordHook allows unit tests in package core to deterministically
// inject persistence failures to verify compensating rollback and error propagation.
var (
	prTrackingSaveHookMu sync.RWMutex
	prTrackingSaveHook   func(store *storage.Store, key string, rec model.PRTrackingRecord) error
)

// forbiddenPRWriteVerbs lists GitHub PR write verbs that MUST NEVER appear in a
// PR notification tracking rule or its bound read-only capability operation (V4-02, D150).
var forbiddenPRWriteVerbs = []string{
	"comment",
	"push",
	"merge",
	"approve",
	"close",
	"reopen",
	"edit",
	"delete",
	"write",
	"create",
	"update",
	"submit",
	"label",
	"assign",
	"add",
	"post",
	"put",
	"patch",
	"remove",
	"mutate",
	"dismiss",
	"revert",
	"lock",
	"unlock",
}

// forbiddenPRConcatSubstrings catches concatenated lowercase identifiers lacking
// camelCase or delimiter boundaries (e.g. "mergepullrequest", "addcomment", "pushbranch").
var forbiddenPRConcatSubstrings = []string{
	"merge",
	"push",
	"comment",
	"approve",
	"close",
	"reopen",
	"delete",
	"write",
	"create",
	"update",
	"submit",
	"mutate",
	"dismiss",
	"revert",
	"edit",
	"patch",
	"label",
	"assign",
}

func prTrackingMetaKey(ruleID string) string {
	return prTrackingMetaPrefix + strings.TrimSpace(ruleID)
}

// NewGitHubReadOnlyCLIConfig constructs an explicit, read-only capability config
// for a user-installed GitHub CLI (or sanitized deterministic replay stub).
// Per D150/D158, the external CLI manages its own login; Dorothy never copies
// GitHub credentials and enforces discrete argv + sanitized child env.
func NewGitHubReadOnlyCLIConfig(
	name string,
	workspace string,
	command string,
	baseArgs []string,
	opName string,
	opArgs []string,
	expectedFields []string,
) model.CapabilityConnectionConfig {
	if strings.TrimSpace(opName) == "" {
		opName = "pr-view"
	}
	if len(expectedFields) == 0 {
		expectedFields = []string{"head_sha"}
	}
	return model.CapabilityConnectionConfig{
		Name:              strings.TrimSpace(name),
		Kind:              model.CapabilityKindCLI,
		Ownership:         model.OwnershipManaged,
		Workspace:         strings.TrimSpace(workspace),
		Command:           strings.TrimSpace(command),
		BaseArgs:          slices.Clone(baseArgs),
		Readback:          model.ReadbackDirect,
		PollMaxAttempts:   3,
		PollIntervalMS:    5000,
		PollBackoffFactor: 2.0,
		Enabled:           true,
		Operations: []model.CapabilityOperationSpec{{
			Name:           strings.TrimSpace(opName),
			CLIArgs:        slices.Clone(opArgs),
			Summary:        "Read-only GitHub PR status query (external tool manages its own login)",
			Exposure:       model.ExposureOnDemand,
			Mutating:       false,
			ObjectRefField: "object_ref",
			RevisionField:  "head_sha",
			ExpectedFields: slices.Clone(expectedFields),
		}},
	}
}

// NewGitHubReadOnlyMCPConfig constructs an explicit, read-only capability config
// for a standard GitHub MCP server (or in-memory deterministic replay fixture).
func NewGitHubReadOnlyMCPConfig(
	name string,
	workspace string,
	transport string,
	opName string,
	toolName string,
	expectedFields []string,
) model.CapabilityConnectionConfig {
	if strings.TrimSpace(opName) == "" {
		opName = "pr-view"
	}
	if strings.TrimSpace(toolName) == "" {
		toolName = "get_pr"
	}
	if strings.TrimSpace(transport) == "" {
		transport = "in_memory"
	}
	if len(expectedFields) == 0 {
		expectedFields = []string{"head_sha"}
	}
	return model.CapabilityConnectionConfig{
		Name:              strings.TrimSpace(name),
		Kind:              model.CapabilityKindMCP,
		Ownership:         model.OwnershipExternal,
		Workspace:         strings.TrimSpace(workspace),
		Transport:         strings.TrimSpace(transport),
		Readback:          model.ReadbackMCPNotify,
		PollMaxAttempts:   3,
		PollIntervalMS:    5000,
		PollBackoffFactor: 2.0,
		Enabled:           true,
		Operations: []model.CapabilityOperationSpec{{
			Name:           strings.TrimSpace(opName),
			ToolName:       strings.TrimSpace(toolName),
			Summary:        "Read-only GitHub PR status query via standard MCP (external server manages its own login)",
			Exposure:       model.ExposureOnDemand,
			Mutating:       false,
			ObjectRefField: "object_ref",
			RevisionField:  "head_sha",
			ExpectedFields: slices.Clone(expectedFields),
		}},
	}
}

// BuildPRReadOnlyReflexPlan constructs the SINGLE unified read-only TemporaryReflexRequest
// shared identically across:
//  1. One-shot ad-hoc PR status queries (`QueryPRStatusViaReflex`)
//  2. Zero-side-effect rule dry-runs (`DryRunPRTrackingRule` / `TestRunReflexRule`)
//  3. Persistent PR wait/watch readback & verification (`ProcessPRTrackingEvent` / `PollPRTrackingRule`)
func BuildPRReadOnlyReflexPlan(
	workspace string,
	connection string,
	operation string,
	repo string,
	prNumber int,
	cliArgs []string,
	input map[string]any,
) model.TemporaryReflexRequest {
	conn := strings.ToLower(strings.TrimSpace(connection))
	op := strings.ToLower(strings.TrimSpace(operation))
	targetOp := conn + "/" + op

	reqParams := model.CapabilityInvokeRequest{
		Connection: conn,
		Operation:  op,
		ObjectRef:  model.CanonicalPRTarget(repo, prNumber),
		Args:       slices.Clone(cliArgs),
	}
	if len(input) > 0 {
		inCopy := make(map[string]any, len(input)+2)
		for k, v := range input {
			inCopy[k] = v
		}
		if _, ok := inCopy["repo"]; !ok && strings.TrimSpace(repo) != "" {
			inCopy["repo"] = strings.TrimSpace(repo)
		}
		if _, ok := inCopy["pr_number"]; !ok && prNumber > 0 {
			inCopy["pr_number"] = prNumber
		}
		reqParams.Input = inCopy
	}
	rawParams, _ := json.Marshal(reqParams)

	return model.TemporaryReflexRequest{
		Mode:      model.ReflexModeSingle,
		Workspace: strings.TrimSpace(workspace),
		Steps: []model.ReflexStep{{
			ID:        "fetch_pr_status",
			Kind:      model.ReflexStepKindAction,
			Op:        model.ActionAppRefresh,
			TargetID:  targetOp,
			Workspace: strings.TrimSpace(workspace),
			Params:    rawParams,
		}},
		ReturnSteps: []string{"fetch_pr_status"},
	}
}

// splitIdentifierTokens splits an identifier on both non-alphanumeric separators
// and camelCase / PascalCase / acronym boundaries so names like "mergePullRequest",
// "addComment", "pushBranch", and "createReview" yield discrete lowercase tokens.
func splitIdentifierTokens(s string) []string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) == 0 {
		return nil
	}
	var tokens []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			tokens = append(tokens, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if len(cur) > 0 && unicode.IsUpper(r) {
			prev := cur[len(cur)-1]
			nextIsLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextIsLower) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return tokens
}

func containsForbiddenPRWriteVerb(s string) (string, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", false
	}
	tokens := splitIdentifierTokens(trimmed)
	for _, tok := range tokens {
		if slices.Contains(forbiddenPRWriteVerbs, tok) {
			return tok, true
		}
	}
	// Defense-in-depth for all-lowercase concatenated names (e.g. "mergepullrequest", "addcomment").
	compact := strings.ToLower(strings.Join(tokens, ""))
	for _, sub := range forbiddenPRConcatSubstrings {
		if strings.Contains(compact, sub) {
			return sub, true
		}
	}
	return "", false
}

// checkForbiddenPRCLIArgs enforces a fail-closed read-only allowlist on discrete
// CLI args for GitHub PR tracking:
//   - Only explicit read-only flags (`--repo`, `-R`, `--json`, `--jq`, `-q`,
//     `--template`, `-t`, Go test `-test.run=...`, and `--`) are permitted.
//   - Any other `-*` flag (including `-X`, `--method`, `-a`, `-b`, `-c`, `-d`,
//     `-f`, `-F`, `-m`, `-s`, `--approve`, `--merge`, `--comment`, etc.) is rejected.
//   - Explicitly rejects `api`, `graphql`, HTTP write methods (`POST`/`PUT`/`PATCH`/`DELETE`),
//     mutating `gh pr` subcommands (`review`, `checkout`, `ready`, `lock`, `unlock`,
//     `revert`, `update-branch`), slash-bearing API paths (`repos/...`), and any
//     identifier matching `containsForbiddenPRWriteVerb`.
//   - Benign repo slugs immediately following `--repo`/`-R` (e.g. `acme/merge-tool`)
//     and read-only field expressions after `--json`/`--jq`/`--template` are allowed.
func checkForbiddenPRCLIArgs(args []string) (string, string, bool) {
	allowedValueFlags := map[string]bool{
		"--repo":     true,
		"-R":         true,
		"--json":     true,
		"--jq":       true,
		"-q":         true,
		"--template": true,
		"-t":         true,
	}
	allowedEqualsPrefixes := []string{
		"--repo=",
		"--json=",
		"--jq=",
		"--template=",
		"-test.run=",
		"--test.run=",
	}
	forbiddenSubcommands := map[string]bool{
		"api":           true,
		"graphql":       true,
		"post":          true,
		"put":           true,
		"patch":         true,
		"delete":        true,
		"review":        true,
		"checkout":      true,
		"ready":         true,
		"lock":          true,
		"unlock":        true,
		"revert":        true,
		"update-branch": true,
	}

	expectValueFor := ""
	hasGoTestRun := false
	afterDoubleDash := false
	expectReplayFixturePath := false
	for _, raw := range args {
		arg := strings.TrimSpace(raw)
		if arg == "" {
			continue
		}
		if expectValueFor != "" {
			if strings.HasPrefix(arg, "-") {
				return arg, "missing_flag_value", true
			}
			if expectValueFor == "--repo" || expectValueFor == "-R" {
				// Repo value must be an owner/repo slug (single slash, no API path segments).
				if strings.Count(arg, "/") != 1 || strings.Contains(arg, "\\") {
					return arg, "invalid_repo_slug", true
				}
			}
			expectValueFor = ""
			continue
		}
		if expectReplayFixturePath {
			// Only permitted inside Go test helper invocation (`-test.run=... -- p402-gh-replay <file.json>`).
			expectReplayFixturePath = false
			if strings.HasPrefix(arg, "-") || !strings.HasSuffix(strings.ToLower(arg), ".json") {
				return arg, "invalid_replay_fixture_path", true
			}
			continue
		}
		if arg == "--" {
			afterDoubleDash = true
			continue
		}
		if arg == "p402-gh-replay" && hasGoTestRun && afterDoubleDash {
			expectReplayFixturePath = true
			continue
		}
		if allowedValueFlags[arg] {
			expectValueFor = arg
			continue
		}
		lower := strings.ToLower(arg)
		if strings.HasPrefix(arg, "-") {
			allowedEq := false
			for _, pfx := range allowedEqualsPrefixes {
				if strings.HasPrefix(lower, pfx) {
					val := arg[len(pfx):]
					if pfx == "--repo=" && (strings.Count(val, "/") != 1 || strings.Contains(val, "\\")) {
						return arg, "invalid_repo_slug", true
					}
					if pfx == "-test.run=" || pfx == "--test.run=" {
						hasGoTestRun = true
					}
					allowedEq = true
					break
				}
			}
			if !allowedEq {
				return arg, strings.TrimLeft(lower, "-"), true
			}
			continue
		}
		if forbiddenSubcommands[lower] {
			return arg, lower, true
		}
		// Reject unflagged slash-bearing paths (such as `repos/owner/repo/issues/33/comments`
		// or `repos/owner/repo/pulls/33/merge`). Repo slugs must be passed via `--repo`/`-R`.
		if strings.ContainsAny(arg, `/\`) {
			return arg, "unflagged_path_arg", true
		}
		if verb, bad := containsForbiddenPRWriteVerb(arg); bad {
			return arg, verb, true
		}
	}
	if expectValueFor != "" {
		return expectValueFor, "missing_flag_value", true
	}
	if expectReplayFixturePath {
		return "p402-gh-replay", "missing_replay_fixture_path", true
	}
	return "", "", false
}

// ValidatePRNotifyOnlyBoundary enforces the strict V4-02 / D150 security boundary:
// a PR tracking/notification rule may ONLY hold read-only query (`app.refresh`)
// and local notification permissions — NEVER comment, push, merge, or write.
func (e *Engine) ValidatePRNotifyOnlyBoundary(spec model.PRTrackingSpec) (model.PRPermissionBoundary, model.CapabilityKind, *ActionExecError) {
	boundary := model.PRPermissionBoundary{
		ReadOnlyCapability: true,
		AllowNotify:        true,
		AllowWrite:         false,
		AllowComment:       false,
		AllowPush:          false,
		AllowMerge:         false,
		AllowedActions:     []model.ActionName{model.ActionAppRefresh},
		DeniedCapabilities: []string{"pr.comment", "pr.push", "pr.merge", "allow_write"},
	}

	if strings.TrimSpace(spec.Repo) == "" || spec.PRNumber <= 0 {
		return model.PRPermissionBoundary{}, "", &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_request",
			Message: "repo and positive pr_number are required for PR tracking",
		}
	}
	if spec.AllowWrite {
		return model.PRPermissionBoundary{}, "", &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "pr_notify_only_violation",
			Message: "PR notification rules must never grant allow_write, comment, push, or merge permissions",
		}
	}
	for _, act := range spec.RequestedExtraActions {
		if act == model.ActionAppRefresh {
			continue
		}
		if verb, bad := containsForbiddenPRWriteVerb(string(act)); bad {
			return model.PRPermissionBoundary{}, "", &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "pr_notify_only_violation",
				Message: fmt.Sprintf("PR notification rule cannot hold %q permission (action %q denied)", verb, act),
			}
		}
		if aSpec, ok := model.LookupActionSpec(act); !ok || aSpec.Mutating || !aSpec.Composable {
			return model.PRPermissionBoundary{}, "", &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "pr_notify_only_violation",
				Message: fmt.Sprintf("PR notification rule only permits read-only action %q; %q is denied", model.ActionAppRefresh, act),
			}
		}
	}

	conn := strings.ToLower(strings.TrimSpace(spec.Connection))
	op := strings.ToLower(strings.TrimSpace(spec.Operation))
	if conn == "" || op == "" {
		return model.PRPermissionBoundary{}, "", &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_request",
			Message: "read-only capability connection and operation are required",
		}
	}
	if verb, bad := containsForbiddenPRWriteVerb(op); bad {
		return model.PRPermissionBoundary{}, "", &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "pr_notify_only_violation",
			Message: fmt.Sprintf("capability operation %s/%s contains forbidden write verb %q", conn, op, verb),
		}
	}
	if e.caps == nil {
		return model.PRPermissionBoundary{}, "", &ActionExecError{
			Status:  http.StatusServiceUnavailable,
			Code:    "capability_unavailable",
			Message: "capability manager is not initialized",
		}
	}

	cat := e.caps.ListCatalog(true, "", nil)
	var foundHealth *model.CapabilityHealth
	for i := range cat.Connections {
		if cat.Connections[i].Connection == conn {
			h := cat.Connections[i]
			foundHealth = &h
			break
		}
	}
	if foundHealth == nil {
		return model.PRPermissionBoundary{}, "", &ActionExecError{
			Status:  http.StatusNotFound,
			Code:    "capability_unavailable",
			Message: fmt.Sprintf("read-only capability connection %q is not registered", conn),
		}
	}
	var foundOp *model.CapabilityOperationStatus
	for i := range cat.Operations {
		if cat.Operations[i].Connection == conn && cat.Operations[i].Operation == op {
			o := cat.Operations[i]
			foundOp = &o
			break
		}
	}
	if foundOp == nil {
		return model.PRPermissionBoundary{}, "", &ActionExecError{
			Status:  http.StatusNotFound,
			Code:    "operation_not_found",
			Message: fmt.Sprintf("operation %s/%s is not registered", conn, op),
		}
	}
	if foundOp.Mutating {
		return model.PRPermissionBoundary{}, "", &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "pr_notify_only_violation",
			Message: fmt.Sprintf("capability operation %s/%s is mutating; PR tracking requires strictly read-only operations", conn, op),
		}
	}
	if foundOp.Revoked || foundOp.Exposure == model.ExposureDisabled {
		return model.PRPermissionBoundary{}, "", &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "action_revoked",
			Message: fmt.Sprintf("capability operation %s/%s is revoked or disabled", conn, op),
		}
	}
	if verb, bad := containsForbiddenPRWriteVerb(foundOp.ToolName); bad {
		return model.PRPermissionBoundary{}, "", &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "pr_notify_only_violation",
			Message: fmt.Sprintf("upstream tool %q on %s/%s contains forbidden write verb %q", foundOp.ToolName, conn, op, verb),
		}
	}
	// Also inspect persisted CLI args if stored so comment/push/merge subcommands cannot slip past.
	if e.store != nil {
		if cfgs, err := e.store.ListCapabilityConnections(); err == nil {
			for _, cfg := range cfgs {
				if !strings.EqualFold(cfg.Name, conn) {
					continue
				}
				for _, opSpec := range cfg.Operations {
					if !strings.EqualFold(opSpec.Name, op) {
						continue
					}
					if badArg, verb, bad := checkForbiddenPRCLIArgs(append(slices.Clone(cfg.BaseArgs), opSpec.CLIArgs...)); bad {
						return model.PRPermissionBoundary{}, "", &ActionExecError{
							Status:  http.StatusForbidden,
							Code:    "pr_notify_only_violation",
							Message: fmt.Sprintf("capability CLI arg %q on %s/%s contains forbidden write verb %q", badArg, conn, op, verb),
						}
					}
				}
			}
		}
	}
	if badArg, verb, bad := checkForbiddenPRCLIArgs(spec.CLIArgs); bad {
		return model.PRPermissionBoundary{}, "", &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "pr_notify_only_violation",
			Message: fmt.Sprintf("requested CLI arg %q contains forbidden write verb %q", badArg, verb),
		}
	}

	return boundary, foundHealth.Kind, nil
}

func buildPRVerificationBoundary(spec model.PRTrackingSpec, capKind model.CapabilityKind) model.PRVerificationBoundary {
	liveStatus := model.PRRealTestPending
	realDesc := "Live read-only GitHub CLI/MCP query with user's own login is marked 待实测 per D158; external tool manages its own login and Dorothy never stores GitHub tokens."
	simDesc := "Development verification uses sanitized deterministic replay fixtures standing in for read-only GitHub CLI/MCP output and webhook events."
	if !spec.SimulatedReplay {
		simDesc = "Direct read-only capability invocation configured; live external login verification remains tracked separately per D158."
	}
	return model.PRVerificationBoundary{
		LiveReadOnlyQuery:          liveStatus,
		SimulatedReplayUsed:        spec.SimulatedReplay,
		ExternalLoginManagedByTool: true,
		RealRequestBoundary:        realDesc,
		SimulatedEventBoundary:     simDesc,
		CapabilityKind:             capKind,
		CapabilityConnection:       strings.ToLower(strings.TrimSpace(spec.Connection)),
		CapabilityOperation:        strings.ToLower(strings.TrimSpace(spec.Operation)),
	}
}

// --- Mode 1: One-Shot Ad-Hoc PR Query via Unified Reflex Pipeline ---

// QueryPRStatusViaReflex performs a one-shot read-only PR query using the EXACT
// SAME unified reflex pipeline (`BuildPRReadOnlyReflexPlan` -> `ExecuteTemporaryReflex`)
// and condition evaluator (`evaluatePRReadyCondition`) used by dry-runs and persistent
// PR wait rules. Zero persistent rules, notifications, or model calls are produced.
func (e *Engine) QueryPRStatusViaReflex(
	ctx context.Context,
	caller model.CallerIdentity,
	spec model.PRTrackingSpec,
) (model.PRQueryReport, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.PRQueryReport{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	permBoundary, capKind, bErr := e.ValidatePRNotifyOnlyBoundary(spec)
	if bErr != nil {
		return model.PRQueryReport{}, bErr
	}
	verifyBoundary := buildPRVerificationBoundary(spec, capKind)

	plan := BuildPRReadOnlyReflexPlan(
		spec.Workspace,
		spec.Connection,
		spec.Operation,
		spec.Repo,
		spec.PRNumber,
		spec.CLIArgs,
		spec.Input,
	)
	plan.RequestID = "" // Strictly temporary, zero persistent reflex runs or rules.

	tempRes, execErr := e.ExecuteTemporaryReflex(ctx, caller, plan)
	if execErr != nil {
		return model.PRQueryReport{}, execErr
	}
	if len(tempRes.Steps) == 0 {
		return model.PRQueryReport{}, &ActionExecError{
			Status:  http.StatusInternalServerError,
			Code:    "empty_reflex_result",
			Message: "unified PR query reflex produced no step receipts",
		}
	}
	step := tempRes.Steps[0]
	if step.Status == model.ReflexStepFailed {
		return model.PRQueryReport{}, &ActionExecError{
			Status:  http.StatusBadGateway,
			Code:    firstNonEmpty(step.ErrorCode, "pr_query_failed"),
			Message: firstNonEmpty(step.Error, "PR read-only capability query failed"),
		}
	}

	capRes, ok := decodeCapabilityInvokeResult(step.Data)
	if !ok {
		return model.PRQueryReport{}, &ActionExecError{
			Status:  http.StatusInternalServerError,
			Code:    "invalid_capability_result",
			Message: "unable to decode CapabilityInvokeResult from unified reflex step",
		}
	}

	snap := ParsePRSnapshotFromCapability(spec.Repo, spec.PRNumber, spec.DirectEvidenceURL, capRes)
	ready, skipReason, missingReviewers, missingChecks := evaluatePRSnapshotReadiness(spec, snap)

	return model.PRQueryReport{
		UnifiedReflexRun:     tempRes,
		Snapshot:             snap,
		Ready:                ready,
		SkipReason:           skipReason,
		MissingReviewers:     missingReviewers,
		MissingChecks:        missingChecks,
		DirectEvidenceURL:    firstNonEmpty(snap.CommitEvidenceURL, snap.DirectEvidenceURL, model.DefaultPREvidenceURL(spec.Repo, spec.PRNumber, snap.HeadSHA)),
		ModelCalls:           0,
		PermissionBoundary:   permBoundary,
		VerificationBoundary: verifyBoundary,
	}, nil
}

// --- Mode 2 & 3: Persistent PR Tracking Rule Creation, Dry-Run, Lifecycle, and WaitTicket ---

// CreatePRTrackingRule saves a persistent PR tracking rule using the unified
// read-only reflex plan, strict notify-only owner grant, and durable bbolt metadata.
func (e *Engine) CreatePRTrackingRule(
	caller model.CallerIdentity,
	spec model.PRTrackingSpec,
) (model.PRTrackingRecord, model.ReflexRule, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.PRTrackingRecord{}, model.ReflexRule{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.requireReflexOwner(caller, "pr_tracking.create"); authErr != nil {
		return model.PRTrackingRecord{}, model.ReflexRule{}, authErr
	}
	if specErr := validatePRWatch(spec); specErr != nil {
		return model.PRTrackingRecord{}, model.ReflexRule{}, specErr
	}

	permBoundary, capKind, bErr := e.ValidatePRNotifyOnlyBoundary(spec)
	if bErr != nil {
		return model.PRTrackingRecord{}, model.ReflexRule{}, bErr
	}
	verifyBoundary := buildPRVerificationBoundary(spec, capKind)

	repo := strings.TrimSpace(spec.Repo)
	conn := strings.ToLower(strings.TrimSpace(spec.Connection))
	op := strings.ToLower(strings.TrimSpace(spec.Operation))
	targetPR := model.CanonicalPRTarget(repo, spec.PRNumber)
	targetCapOp := conn + "/" + op
	recipient := firstNonEmpty(spec.Recipient, "master")
	directURL := firstNonEmpty(spec.DirectEvidenceURL, model.DefaultPREvidenceURL(repo, spec.PRNumber, ""))
	commitURL := model.DefaultPREvidenceURL(repo, spec.PRNumber, spec.InitialHeadSHA)

	// Enforce notify-only + read-only grant (never allow_write, comment, push, or merge!).
	grantID := strings.TrimSpace(spec.GrantID)
	createdDedicatedGrant := false
	if grantID == "" {
		grant, gErr := e.CreateReflexGrant(caller, model.ReflexGrantCreateRequest{
			Basis:          fmt.Sprintf("Read-only PR tracking and notification for %s via %s", targetPR, targetCapOp),
			Workspace:      strings.TrimSpace(spec.Workspace),
			AllowedActions: []model.ActionName{model.ActionAppRefresh},
			AllowedTargets: []string{targetPR, targetCapOp},
			AllowNotify:    true,
			AllowWrite:     false,
		})
		if gErr != nil {
			return model.PRTrackingRecord{}, model.ReflexRule{}, gErr
		}
		grantID = grant.ID
		createdDedicatedGrant = true
	} else {
		grant, found, err := e.store.GetReflexGrant(grantID)
		if err != nil {
			return model.PRTrackingRecord{}, model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
		if !found {
			return model.PRTrackingRecord{}, model.ReflexRule{}, &ActionExecError{Status: http.StatusForbidden, Code: "grant_not_found", Message: fmt.Sprintf("grant %q not found", grantID)}
		}
		if grant.AllowWrite {
			return model.PRTrackingRecord{}, model.ReflexRule{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "pr_notify_only_violation",
				Message: fmt.Sprintf("grant %q has allow_write=true; PR notification rule requires a strictly read-only notify-only grant", grantID),
			}
		}
		for _, act := range grant.AllowedActions {
			if aSpec, ok := model.LookupActionSpec(act); !ok || aSpec.Mutating {
				return model.PRTrackingRecord{}, model.ReflexRule{}, &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "pr_notify_only_violation",
					Message: fmt.Sprintf("grant %q permits mutating/unknown action %q; PR notification rule requires strictly read-only grant", grantID, act),
				}
			}
		}
	}

	escalateAmbiguous := true
	if spec.EscalateAmbiguous != nil {
		escalateAmbiguous = *spec.EscalateAmbiguous
	}
	verifyBeforeNotify := true
	if spec.VerifyBeforeNotify != nil {
		verifyBeforeNotify = *spec.VerifyBeforeNotify
	}

	plan := BuildPRReadOnlyReflexPlan(
		spec.Workspace,
		conn,
		op,
		repo,
		spec.PRNumber,
		spec.CLIArgs,
		spec.Input,
	)

	ruleName := strings.TrimSpace(spec.Name)
	if ruleName == "" {
		ruleName = fmt.Sprintf("Track PR %s#%d", repo, spec.PRNumber)
	}
	rule, rErr := e.CreateReflexRule(caller, model.ReflexRuleCreateRequest{
		Name:        ruleName,
		Description: firstNonEmpty(spec.Description, fmt.Sprintf("Read-only PR review/check watch for %s#%d (notify-only, no comment/push/merge)", repo, spec.PRNumber)),
		Trigger: model.ReflexTriggerSpec{
			Kind:      model.ReflexTriggerWebhook,
			EventType: "pr.*",
		},
		Scope: model.ReflexScopeSpec{
			Workspace:      strings.TrimSpace(spec.Workspace),
			TargetObjects:  []string{targetPR, targetCapOp},
			Recipient:      recipient,
			AllowedActions: []model.ActionName{model.ActionAppRefresh},
		},
		Plan: plan,
		Condition: &model.ReflexConditionSpec{
			Kind:              model.ReflexConditionPRReady,
			Repo:              repo,
			PRNumber:          spec.PRNumber,
			CurrentHeadSHA:    strings.TrimSpace(spec.InitialHeadSHA),
			RequiredReviewers: normalizeNonEmptyStrings(spec.RequiredReviewers),
			RequiredChecks:    normalizeNonEmptyStrings(spec.RequiredChecks),
			EscalateAmbiguous: escalateAmbiguous,
		},
		Notification: &model.ReflexNotificationSpec{
			Recipient: recipient,
			Title:     fmt.Sprintf("PR %s#%d ready", repo, spec.PRNumber),
			Template:  fmt.Sprintf("PR %s#%d ready | evidence: %s | {{summary}}", repo, spec.PRNumber, directURL),
		},
		GrantID: grantID,
		ExitCondition: model.ReflexExitCondition{
			FinishOnMatch: spec.FinishOnMatch,
		},
	})
	if rErr != nil {
		if createdDedicatedGrant {
			_, _ = e.RevokeReflexGrant(caller, grantID, "rollback_failed_pr_rule_create")
		}
		return model.PRTrackingRecord{}, model.ReflexRule{}, rErr
	}

	now := e.now().UTC()
	backoff := spec.Backoff.Normalize()
	rec := model.PRTrackingRecord{
		WatchVersion:            rule.Version,
		PollInterval:            strings.TrimSpace(spec.PollInterval),
		ReviewAnalysis:          spec.ReviewAnalysis,
		RuleID:                  rule.ID,
		GrantID:                 grantID,
		Workspace:               strings.TrimSpace(spec.Workspace),
		Recipient:               recipient,
		Repo:                    repo,
		PRNumber:                spec.PRNumber,
		CurrentHeadSHA:          strings.TrimSpace(spec.InitialHeadSHA),
		RequiredReviewers:       normalizeNonEmptyStrings(spec.RequiredReviewers),
		RequiredChecks:          normalizeNonEmptyStrings(spec.RequiredChecks),
		Connection:              conn,
		Operation:               op,
		CLIArgs:                 slices.Clone(spec.CLIArgs),
		Input:                   cloneAnyMap(spec.Input),
		DirectEvidenceURL:       directURL,
		LatestCommitEvidenceURL: commitURL,
		VerifyBeforeNotify:      verifyBeforeNotify,
		VerificationState:       model.PRVerifyWatching,
		BackoffPolicy:           backoff,
		CurrentBackoffMS:        backoff.BaseDelayMS,
		PermissionBoundary:      permBoundary,
		VerificationBoundary:    verifyBoundary,
		CreatedAt:               now,
		UpdatedAt:               now,
	}

	if spec.AttachWaitTicket != nil {
		wtReq := *spec.AttachWaitTicket
		if wtReq.TargetKind == "" {
			wtReq.TargetKind = model.WaitTargetExternalCheck
		}
		if strings.TrimSpace(wtReq.TargetRef) == "" {
			wtReq.TargetRef = targetPR
		}
		if strings.TrimSpace(wtReq.Condition.ExpectedStatus) == "" {
			wtReq.Condition.ExpectedStatus = "approved"
		}
		if strings.TrimSpace(wtReq.ResponsibilityNote) == "" {
			wtReq.ResponsibilityNote = fmt.Sprintf("Waiting on %s via reflex rule %s (%s)", targetPR, rule.ID, directURL)
		}
		wtResp, wtErr := e.RegisterAndYieldWait(context.Background(), wtReq, nil)
		if wtErr != nil {
			_, _ = e.RevokeReflexRule(caller, rule.ID, "rollback_failed_wait_ticket_attach")
			if createdDedicatedGrant {
				_, _ = e.RevokeReflexGrant(caller, grantID, "rollback_failed_wait_ticket_attach")
			}
			return model.PRTrackingRecord{}, model.ReflexRule{}, &ActionExecError{
				Status:  http.StatusBadRequest,
				Code:    "wait_ticket_attach_failed",
				Message: wtErr.Error(),
			}
		}
		rec.AttachedWaitTicketID = wtResp.Ticket.TicketID
	}

	if err := e.savePRTrackingRecord(rec); err != nil {
		// Compensate cleanly so a persistence error never leaves orphaned rule, grant, or wait ticket.
		if strings.TrimSpace(rec.AttachedWaitTicketID) != "" {
			_, _ = e.CancelWaitTicket(rec.AttachedWaitTicketID, "rollback_failed_pr_tracking_save")
		}
		_, _ = e.RevokeReflexRule(caller, rule.ID, "rollback_failed_pr_tracking_save")
		if createdDedicatedGrant {
			_, _ = e.RevokeReflexGrant(caller, grantID, "rollback_failed_pr_tracking_save")
		}
		return model.PRTrackingRecord{}, model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	return rec, rule, nil
}

// AttachPRTrackingWaitTicket binds an existing PR tracking rule to a P3-03
// WaitTicket, persisting follow-up responsibility before yielding the caller's
// active concurrency slot.
func (e *Engine) AttachPRTrackingWaitTicket(
	ctx context.Context,
	caller model.CallerIdentity,
	ruleID string,
	req model.WaitTicketRegisterRequest,
	lease *TurnLease,
) (model.WaitTicketRegisterResponse, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.WaitTicketRegisterResponse{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.requireReflexOwner(caller, "pr_tracking.attach_wait_ticket"); authErr != nil {
		return model.WaitTicketRegisterResponse{}, authErr
	}
	unlock := e.acquireReflexRequestLock(prTrackingMetaKey(ruleID))
	defer unlock()
	rec, found, err := e.GetPRTrackingRecord(ruleID)
	if err != nil {
		return model.WaitTicketRegisterResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.WaitTicketRegisterResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "PR tracking record not found"}
	}
	if req.TargetKind == "" {
		req.TargetKind = model.WaitTargetExternalCheck
	}
	if strings.TrimSpace(req.TargetRef) == "" {
		req.TargetRef = model.CanonicalPRTarget(rec.Repo, rec.PRNumber)
	}
	if strings.TrimSpace(req.Condition.ExpectedStatus) == "" {
		req.Condition.ExpectedStatus = "approved"
	}
	if strings.TrimSpace(req.ResponsibilityNote) == "" {
		req.ResponsibilityNote = fmt.Sprintf("Waiting on PR %s#%d via rule %s (%s)", rec.Repo, rec.PRNumber, rec.RuleID, rec.DirectEvidenceURL)
	}
	resp, wtErr := e.RegisterAndYieldWait(ctx, req, lease)
	if wtErr != nil {
		return model.WaitTicketRegisterResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "wait_ticket_attach_failed", Message: wtErr.Error()}
	}
	rec.AttachedWaitTicketID = resp.Ticket.TicketID
	rec.UpdatedAt = e.now().UTC()
	if sErr := e.savePRTrackingRecord(rec); sErr != nil {
		_, _ = e.CancelWaitTicket(resp.Ticket.TicketID, "rollback_failed_pr_tracking_save")
		return model.WaitTicketRegisterResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: sErr.Error()}
	}
	return resp, nil
}

// DryRunPRTrackingRule dry-runs the saved PR tracking rule using the unified
// reflex evaluator (`TestRunReflexRule` + isolated in-memory replay simulation)
// with strictly ZERO side effects, ZERO notifications, ZERO wait-state mutations,
// and ZERO model calls.
func (e *Engine) DryRunPRTrackingRule(
	ctx context.Context,
	caller model.CallerIdentity,
	ruleID string,
	samples []model.ReflexTrialSample,
	replayEvents []model.PRTrackingEvent,
) (model.PRDryRunReport, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.PRDryRunReport{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rec, found, err := e.GetPRTrackingRecord(ruleID)
	if err != nil {
		return model.PRDryRunReport{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.PRDryRunReport{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "PR tracking record not found"}
	}
	rule, rErr := e.GetReflexRule(caller, ruleID)
	if rErr != nil {
		return model.PRDryRunReport{}, rErr
	}

	trialRep, tErr := e.TestRunReflexRule(ctx, caller, ruleID, model.ReflexTrialRequest{
		GrantID: rec.GrantID,
		Samples: samples,
	})
	if tErr != nil {
		return model.PRDryRunReport{}, tErr
	}

	// Simulate replayEvents sequentially on an isolated copy of WaitState so
	// dry-run predicts stale approval invalidation, new commit reset, and
	// per-(rule, PR, head_sha) deduplication without mutating stored state.
	wsSim := cloneWaitState(rule.WaitState)
	if wsSim == nil && rule.Condition != nil {
		wsSim = &model.ReflexWaitState{
			Repo:           strings.TrimSpace(rule.Condition.Repo),
			PRNumber:       rule.Condition.PRNumber,
			CurrentHeadSHA: strings.TrimSpace(rule.Condition.CurrentHeadSHA),
			Approvals:      make(map[string]string),
			Checks:         make(map[string]string),
		}
	}
	seenKeys := make(map[string]bool)
	steps := make([]model.PRDryRunReplayStep, 0, len(replayEvents))
	predictedNotifs := 0
	for i, ev := range replayEvents {
		reflexEv := prTrackingEventToReflexEvent(rec, ev, e.now().UTC())
		matched, skipReason, needsModel, bKey := evaluateEventAgainstRuleDry(rule, reflexEv, wsSim, []string{model.CanonicalPRTarget(rec.Repo, rec.PRNumber)})
		deduped := false
		wouldNotify := false
		if matched {
			if seenKeys[bKey] {
				deduped = true
				skipReason = "duplicate_business_trigger"
			} else {
				seenKeys[bKey] = true
				wouldNotify = true
				predictedNotifs++
			}
		}
		simSHA := ""
		if wsSim != nil {
			simSHA = wsSim.CurrentHeadSHA
		}
		steps = append(steps, model.PRDryRunReplayStep{
			StepIndex:    i,
			EventID:      ev.EventID,
			Kind:         ev.Kind,
			HeadSHA:      firstNonEmpty(ev.HeadSHA, simSHA),
			Matched:      matched,
			WouldNotify:  wouldNotify,
			SkipReason:   skipReason,
			NeedsModel:   needsModel,
			Deduplicated: deduped,
		})
	}

	return model.PRDryRunReport{
		RuleID:                 rule.ID,
		TrialReport:            trialRep,
		ReplaySteps:            steps,
		PredictedNotifications: predictedNotifs,
		SideEffects:            0,
		ModelCalls:             0,
		PermissionBoundary:     rec.PermissionBoundary,
		VerificationBoundary:   rec.VerificationBoundary,
	}, nil
}

// EnablePRTrackingRule activates the PR tracking rule after live grant verification.
func (e *Engine) EnablePRTrackingRule(
	caller model.CallerIdentity,
	ruleID string,
	reason string,
) (model.PRTrackingRecord, model.ReflexRule, *ActionExecError) {
	unlock := e.acquireReflexRequestLock(prTrackingMetaKey(ruleID))
	defer unlock()
	rec, found, err := e.GetPRTrackingRecord(ruleID)
	if err != nil {
		return model.PRTrackingRecord{}, model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.PRTrackingRecord{}, model.ReflexRule{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "PR tracking record not found"}
	}
	rule, enErr := e.EnableReflexRule(caller, ruleID, model.ReflexRuleEnableRequest{
		GrantID: rec.GrantID,
		Reason:  firstNonEmpty(reason, "enable PR tracking reflex"),
	})
	if enErr != nil {
		return model.PRTrackingRecord{}, model.ReflexRule{}, enErr
	}
	rec.VerificationState = model.PRVerifyWatching
	rec.BlockedReason = ""
	rec.BlockedNextStep = ""
	rec.BackoffAttempts = 0
	rec.CurrentBackoffMS = rec.BackoffPolicy.Normalize().BaseDelayMS
	rec.NextRetryAt = nil
	rec.UpdatedAt = e.now().UTC()
	if sErr := e.savePRTrackingRecord(rec); sErr != nil {
		return model.PRTrackingRecord{}, model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: sErr.Error()}
	}
	return rec, rule, nil
}

// PausePRTrackingRule immediately pauses the rule so all subsequent events and
// polls perform ZERO external capability calls and ZERO notifications (V4-02).
func (e *Engine) PausePRTrackingRule(
	caller model.CallerIdentity,
	ruleID string,
	reason string,
) (model.PRTrackingRecord, model.ReflexRule, *ActionExecError) {
	unlock := e.acquireReflexRequestLock(prTrackingMetaKey(ruleID))
	defer unlock()
	rec, found, err := e.GetPRTrackingRecord(ruleID)
	if err != nil {
		return model.PRTrackingRecord{}, model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.PRTrackingRecord{}, model.ReflexRule{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "PR tracking record not found"}
	}
	rule, pErr := e.PauseReflexRule(caller, ruleID, firstNonEmpty(reason, "paused PR tracking by owner"))
	if pErr != nil {
		return model.PRTrackingRecord{}, model.ReflexRule{}, pErr
	}
	rec.VerificationState = model.PRVerifyPaused
	rec.NextRetryAt = nil
	rec.BlockedReason = firstNonEmpty(reason, "paused_by_owner")
	rec.BlockedNextStep = "resume PR tracking rule when ready to continue watching"
	rec.UpdatedAt = e.now().UTC()
	if sErr := e.savePRTrackingRecord(rec); sErr != nil {
		return model.PRTrackingRecord{}, model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: sErr.Error()}
	}
	return rec, rule, nil
}

// ResumePRTrackingRule resumes a paused PR tracking rule after re-verifying its
// live read-only + notify-only owner grant.
func (e *Engine) ResumePRTrackingRule(
	caller model.CallerIdentity,
	ruleID string,
	reason string,
) (model.PRTrackingRecord, model.ReflexRule, *ActionExecError) {
	unlock := e.acquireReflexRequestLock(prTrackingMetaKey(ruleID))
	defer unlock()
	rec, found, err := e.GetPRTrackingRecord(ruleID)
	if err != nil {
		return model.PRTrackingRecord{}, model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.PRTrackingRecord{}, model.ReflexRule{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "PR tracking record not found"}
	}
	rule, rErr := e.ResumeReflexRule(caller, ruleID, firstNonEmpty(reason, "resumed PR tracking by owner"))
	if rErr != nil {
		return model.PRTrackingRecord{}, model.ReflexRule{}, rErr
	}
	rec.VerificationState = model.PRVerifyWatching
	rec.BlockedReason = ""
	rec.BlockedNextStep = ""
	rec.BackoffAttempts = 0
	rec.CurrentBackoffMS = rec.BackoffPolicy.Normalize().BaseDelayMS
	rec.NextRetryAt = nil
	rec.UpdatedAt = e.now().UTC()
	if sErr := e.savePRTrackingRecord(rec); sErr != nil {
		return model.PRTrackingRecord{}, model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: sErr.Error()}
	}
	return rec, rule, nil
}

// RevokePRTrackingRule permanently revokes the PR tracking rule and cancels any
// open attached P3-03 WaitTicket, guaranteeing ZERO subsequent capability calls
// or notifications (V4-02).
func (e *Engine) RevokePRTrackingRule(
	caller model.CallerIdentity,
	ruleID string,
	reason string,
) (model.PRTrackingRecord, model.ReflexRule, *ActionExecError) {
	unlock := e.acquireReflexRequestLock(prTrackingMetaKey(ruleID))
	defer unlock()
	rec, found, err := e.GetPRTrackingRecord(ruleID)
	if err != nil {
		return model.PRTrackingRecord{}, model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.PRTrackingRecord{}, model.ReflexRule{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "PR tracking record not found"}
	}
	rule, rvErr := e.RevokeReflexRule(caller, ruleID, firstNonEmpty(reason, "revoked PR tracking by owner"))
	if rvErr != nil {
		return model.PRTrackingRecord{}, model.ReflexRule{}, rvErr
	}
	if strings.TrimSpace(rec.AttachedWaitTicketID) != "" {
		_, _ = e.CancelWaitTicket(rec.AttachedWaitTicketID, firstNonEmpty(reason, "pr_tracking_rule_revoked"))
	}
	rec.VerificationState = model.PRVerifyRevoked
	rec.NextRetryAt = nil
	rec.BlockedReason = firstNonEmpty(reason, "revoked_by_owner")
	rec.BlockedNextStep = "rule permanently revoked; create a new rule to watch again"
	rec.UpdatedAt = e.now().UTC()
	if sErr := e.savePRTrackingRecord(rec); sErr != nil {
		return model.PRTrackingRecord{}, model.ReflexRule{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: sErr.Error()}
	}
	return rec, rule, nil
}

// GetPRTrackingRecord loads the persisted P4-02 PR tracking metadata record from bbolt.
func (e *Engine) GetPRTrackingRecord(ruleID string) (model.PRTrackingRecord, bool, error) {
	if e == nil || e.store == nil {
		return model.PRTrackingRecord{}, false, ErrEngineNotStarted
	}
	var rec model.PRTrackingRecord
	found, err := e.store.GetMetaJSON(prTrackingMetaKey(ruleID), &rec)
	if err != nil || !found {
		return model.PRTrackingRecord{}, found, err
	}
	return rec, true, nil
}

func (e *Engine) savePRTrackingRecord(rec model.PRTrackingRecord) error {
	if e == nil || e.store == nil {
		return ErrEngineNotStarted
	}
	key := prTrackingMetaKey(rec.RuleID)
	prTrackingSaveHookMu.RLock()
	hook := prTrackingSaveHook
	prTrackingSaveHookMu.RUnlock()
	if hook != nil {
		return hook(e.store, key, rec)
	}
	return e.store.SetMetaJSON(key, rec)
}

func (e *Engine) retryFailedPRNotificationRun(
	ctx context.Context,
	rule model.ReflexRule,
	rec model.PRTrackingRecord,
	headSHA string,
	ev *model.ReflexEvent,
	now time.Time,
) (model.ReflexRuleRun, bool) {
	if e.store == nil || strings.TrimSpace(headSHA) == "" {
		return model.ReflexRuleRun{}, false
	}
	bKey := fmt.Sprintf("pr_ready:%s#%d@%s", rec.Repo, rec.PRNumber, strings.TrimSpace(headSHA))
	runKey := storage.ReflexRuleEventRunID(rule.ID, bKey)

	e.reflexRuleSchedMu.Lock()
	defer e.reflexRuleSchedMu.Unlock()

	runs, err := e.store.ListReflexRuleRuns(rule.ID)
	if err != nil {
		return model.ReflexRuleRun{}, false
	}
	var existing *model.ReflexRuleRun
	for i := range runs {
		if runs[i].ID == runKey {
			cp := runs[i]
			existing = &cp
			break
		}
	}
	if existing == nil || existing.NotificationSent || existing.Status == model.ReflexRuleRunSucceeded {
		return model.ReflexRuleRun{}, false
	}
	if existing.Status != model.ReflexRuleRunFailed && existing.Status != model.ReflexRuleRunBlockedAuth && existing.Status != model.ReflexRuleRunBlockedDependency {
		return model.ReflexRuleRun{}, false
	}

	existing.Status = model.ReflexRuleRunRecorded
	existing.Reason = "retry_after_transient_failure"
	existing.StepResults = nil
	existing.PlanCompleted = false
	existing.PlanAttempt++
	existing.PendingFollowUp = nil
	updatedRun, uErr := e.store.UpdateReflexRuleRun(*existing)
	if uErr != nil {
		return model.ReflexRuleRun{}, false
	}
	finalRun, emitted := e.finalizeReflexRuleRunLocked(ctx, rule, updatedRun, ev, now)
	if emitted != nil {
		if _, dErr := e.dispatchPendingReflexFollowUpLocked(ctx, finalRun, emitted); dErr == nil {
			finalRun.PendingFollowUp = nil
		}
	}
	return finalRun, true
}

func prTrackingInBackoffCooldown(rec model.PRTrackingRecord, now time.Time) bool {
	return rec.VerificationState == model.PRVerifyBackoffWaiting &&
		rec.NextRetryAt != nil &&
		now.Before(*rec.NextRetryAt)
}

func backoffCooldownOutcome(rule model.ReflexRule, rec model.PRTrackingRecord, eventID string) model.PRTrackingEventOutcome {
	curSHA := currentTrackedSHA(rule, rec)
	return model.PRTrackingEventOutcome{
		RuleID:            rule.ID,
		EventID:           eventID,
		Outcome:           "backoff_waiting",
		CurrentHeadSHA:    curSHA,
		CapabilityCalls:   0,
		ModelCalls:        0,
		VerificationState: model.PRVerifyBackoffWaiting,
		DirectEvidenceURL: bestPREvidenceURL(rec, curSHA),
		BlockedReason:     rec.BlockedReason,
		NextStep:          rec.BlockedNextStep,
		BackoffAttempts:   rec.BackoffAttempts,
		NextRetryAt:       cloneTimePtr(rec.NextRetryAt),
	}
}

// --- Runtime Event Processing, Automatic Missing-Field Readback, and Bounded Backoff ---

// ProcessPRTrackingEvent processes an inbound PR webhook/replay event for ruleID:
//   - Paused/revoked/expired/draft rules immediately return with 0 capability calls & 0 notifications.
//   - Explicit disconnect enters bounded exponential backoff (`backoff_waiting` -> `failed`).
//   - Ambiguous free-text comments are wrapped with D41 untrusted fencing and deferred to Dot (`pending_model`, 0 model calls).
//   - Events missing critical fields trigger automatic readback via the unified read-only reflex pipeline.
//   - Unconfirmed readback explicitly marks `needs_verification` (never treated as pass!).
//   - New commit SHA invalidates prior commit's approvals; notifications deduplicate strictly by `(rule, PR, head_commit_sha)`.
func (e *Engine) ProcessPRTrackingEvent(
	ctx context.Context,
	caller model.CallerIdentity,
	ruleID string,
	ev model.PRTrackingEvent,
) (model.PRTrackingEventOutcome, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.PRTrackingEventOutcome{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.requireReflexOwner(caller, "pr_tracking.event"); authErr != nil {
		return model.PRTrackingEventOutcome{}, authErr
	}
	return e.routePR(ctx, prInput{ruleID: ruleID, webhook: &ev})
}

func (e *Engine) onPRWebhook(ctx context.Context, ruleID string, ev model.PRTrackingEvent) (model.PRTrackingEventOutcome, *ActionExecError) {
	unlock := e.acquireReflexRequestLock(prTrackingMetaKey(ruleID))
	defer unlock()

	rec, found, err := e.GetPRTrackingRecord(ruleID)
	if err != nil {
		return model.PRTrackingEventOutcome{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.PRTrackingEventOutcome{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "PR tracking record not found"}
	}

	rule, rFound, rErr := e.store.GetReflexRule(ruleID)
	if rErr != nil {
		return model.PRTrackingEventOutcome{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: rErr.Error()}
	}
	if !rFound {
		return model.PRTrackingEventOutcome{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "reflex rule not found"}
	}

	// STRICT ZERO-CALL GUARD (V4-02): disabled, paused, revoked, or expired rules
	// MUST NEVER invoke external capabilities or emit notifications.
	if rule.Status != model.ReflexRuleEnabled {
		state := rec.VerificationState
		switch rule.Status {
		case model.ReflexRulePaused:
			state = model.PRVerifyPaused
		case model.ReflexRuleRevoked:
			state = model.PRVerifyRevoked
		}
		return model.PRTrackingEventOutcome{
			RuleID:            rule.ID,
			EventID:           ev.EventID,
			Outcome:           "rule_inactive",
			CurrentHeadSHA:    currentTrackedSHA(rule, rec),
			CapabilityCalls:   0,
			ModelCalls:        0,
			VerificationState: state,
			DirectEvidenceURL: bestPREvidenceURL(rec, currentTrackedSHA(rule, rec)),
			BlockedReason:     "rule_status_" + string(rule.Status),
		}, nil
	}

	now := e.now().UTC()
	if ev.Timestamp.IsZero() {
		ev.Timestamp = now
	}
	if strings.TrimSpace(ev.EventID) == "" {
		ev.EventID = fmt.Sprintf("pr-ev-%s-%06d", e.instanceID, e.reflexRunSeq.Add(1))
	}

	// Target mismatch check before any capability call.
	if evRepo := strings.TrimSpace(ev.Repo); evRepo != "" && evRepo != rec.Repo {
		return model.PRTrackingEventOutcome{
			RuleID:            rule.ID,
			EventID:           ev.EventID,
			Outcome:           "unrelated_target",
			CurrentHeadSHA:    currentTrackedSHA(rule, rec),
			CapabilityCalls:   0,
			ModelCalls:        0,
			VerificationState: rec.VerificationState,
			DirectEvidenceURL: bestPREvidenceURL(rec, currentTrackedSHA(rule, rec)),
		}, nil
	}
	if ev.PRNumber > 0 && ev.PRNumber != rec.PRNumber {
		return model.PRTrackingEventOutcome{
			RuleID:            rule.ID,
			EventID:           ev.EventID,
			Outcome:           "unrelated_target",
			CurrentHeadSHA:    currentTrackedSHA(rule, rec),
			CapabilityCalls:   0,
			ModelCalls:        0,
			VerificationState: rec.VerificationState,
			DirectEvidenceURL: bestPREvidenceURL(rec, currentTrackedSHA(rule, rec)),
		}, nil
	}

	// Live grant verification (and notify-only enforcement) BEFORE any capability call.
	grant, _, authErr := e.verifyRuleGrant(rule, rule.GrantID, now)
	if authErr != nil {
		rec.BlockedReason = authErr.Code
		rec.BlockedNextStep = "re-authorize with a valid read-only notify-only owner grant"
		rec.VerificationState = model.PRVerifyFailed
		rec.UpdatedAt = now
		if sErr := e.savePRTrackingRecord(rec); sErr != nil {
			return model.PRTrackingEventOutcome{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: sErr.Error()}
		}
		return model.PRTrackingEventOutcome{
			RuleID:            rule.ID,
			EventID:           ev.EventID,
			Outcome:           "failed",
			CurrentHeadSHA:    currentTrackedSHA(rule, rec),
			CapabilityCalls:   0,
			ModelCalls:        0,
			VerificationState: model.PRVerifyFailed,
			DirectEvidenceURL: bestPREvidenceURL(rec, currentTrackedSHA(rule, rec)),
			BlockedReason:     authErr.Code,
			NextStep:          rec.BlockedNextStep,
		}, nil
	}
	if grant.AllowWrite {
		return model.PRTrackingEventOutcome{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "pr_notify_only_violation",
			Message: "bound grant unexpectedly has allow_write=true",
		}
	}

	// 1. Explicit remote disconnect event -> bounded exponential backoff.
	if ev.RemoteDisconnected || strings.EqualFold(strings.TrimSpace(ev.Kind), "pr.disconnected") {
		return e.handlePRDisconnectEvent(ctx, rule, &rec, ev, now)
	}

	// 2. Ambiguous review comment -> D41 untrusted fencing + defer to Dot (pending_model when model-free).
	if ev.Ambiguous || strings.EqualFold(strings.TrimSpace(ev.Kind), "pr.comment") {
		return e.handlePRAmbiguousCommentEvent(ctx, rule, &rec, ev, now, nil)
	}

	// 3. Missing critical fields -> respect backoff cooldown before automatic readback!
	missingFields := detectMissingPRFields(ev)
	if len(missingFields) > 0 {
		if prTrackingInBackoffCooldown(rec, now) {
			return backoffCooldownOutcome(rule, rec, ev.EventID), nil
		}
		return e.performReadbackAndEvaluate(ctx, rule, &rec, ev.EventID, missingFields, now)
	}

	// 4. Complete event: check whether already deduplicated for this (rule, PR, head_sha).
	reflexEv := prTrackingEventToReflexEvent(rec, ev, now)
	isSync := reflexEv.Kind == "pr.synchronize" || reflexEv.Kind == "pr.updated"
	alreadyNotifiedForSHA := !isSync && ev.HeadSHA != "" && e.isPRHeadSHANotified(rule, rec, ev.HeadSHA)
	if alreadyNotifiedForSHA {
		return e.dispatchAndSyncPRTracking(ctx, rule, &rec, reflexEv, 0, false, now)
	}

	// 5. Verify-before-notify: if this complete event would satisfy readiness,
	// respect backoff cooldown first, then perform a read-only readback to verify
	// the remote is reachable and no newer commit invalidated the approval.
	capCalls := 0
	readbackPerformed := false
	if rec.VerifyBeforeNotify {
		wsSim := cloneWaitState(rule.WaitState)
		wouldMatch, _, _, _ := evaluateEventAgainstRule(rule, reflexEv, wsSim)
		if wouldMatch {
			if prTrackingInBackoffCooldown(rec, now) {
				return backoffCooldownOutcome(rule, rec, ev.EventID), nil
			}
			capRes, rbExecErr := e.executePRReadbackViaReflex(ctx, rule, &rec, now)
			capCalls++
			readbackPerformed = true
			if rbExecErr != nil {
				if rbExecErr.Code == "storage_error" {
					return model.PRTrackingEventOutcome{}, rbExecErr
				}
				return e.handlePRReadbackFailure(ctx, rule, &rec, ev.EventID, rbExecErr.Code, rbExecErr.Message, false, capCalls, now)
			}
			// Re-verify rule was not paused/revoked concurrently during readback.
			if liveRule, ok, _ := e.store.GetReflexRule(rule.ID); !ok || liveRule.Status != model.ReflexRuleEnabled {
				return model.PRTrackingEventOutcome{
					RuleID:            rule.ID,
					EventID:           ev.EventID,
					Outcome:           "rule_inactive",
					CurrentHeadSHA:    currentTrackedSHA(rule, rec),
					ReadbackPerformed: true,
					CapabilityCalls:   capCalls,
					ModelCalls:        0,
					VerificationState: rec.VerificationState,
					DirectEvidenceURL: bestPREvidenceURL(rec, currentTrackedSHA(rule, rec)),
				}, nil
			}
			if capRes.State != model.CapabilityStateOK {
				return e.handleNonOKReadbackResult(ctx, rule, &rec, ev.EventID, capRes, capCalls, now)
			}
			snap := ParsePRSnapshotFromCapability(rec.Repo, rec.PRNumber, rec.DirectEvidenceURL, capRes)
			if strings.TrimSpace(snap.HeadSHA) == "" {
				return e.markPRNeedsVerification(&rec, ev.EventID, "missing_head_sha_on_readback", "readback response omitted head_sha; cannot confirm current commit", capCalls, true, now)
			}
			// Always evaluate against the authoritative readback snapshot so stale/spoofed
			// webhook events or dismissed approvals can never emit a false notification.
			return e.applyConfirmedPRSnapshot(ctx, rule, &rec, ev.EventID, snap, capCalls, now)
		}
	}

	return e.dispatchAndSyncPRTracking(ctx, rule, &rec, reflexEv, capCalls, readbackPerformed, now)
}

// PollPRTrackingRule executes a bounded scheduled/manual readback poll for ruleID.
// Enforces zero capability calls when paused/revoked/expired, inside a backoff
// cooldown window, or after backoff budget exhaustion.
func (e *Engine) PollPRTrackingRule(
	ctx context.Context,
	caller model.CallerIdentity,
	ruleID string,
) (model.PRTrackingEventOutcome, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.PRTrackingEventOutcome{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.requireReflexOwner(caller, "pr_tracking.poll"); authErr != nil {
		return model.PRTrackingEventOutcome{}, authErr
	}
	return e.pollPRWatch(ctx, ruleID, false)
}

func (e *Engine) pollPRWatch(ctx context.Context, ruleID string, scheduled bool) (model.PRTrackingEventOutcome, *ActionExecError) {
	return e.routePR(ctx, prInput{ruleID: ruleID, scheduled: scheduled})
}

func (e *Engine) onPRPoll(ctx context.Context, ruleID string, scheduled bool) (model.PRTrackingEventOutcome, *ActionExecError) {
	unlock := e.acquireReflexRequestLock(prTrackingMetaKey(ruleID))
	defer unlock()

	rec, found, err := e.GetPRTrackingRecord(ruleID)
	if err != nil {
		return model.PRTrackingEventOutcome{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.PRTrackingEventOutcome{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "PR tracking record not found"}
	}
	rule, rFound, rErr := e.store.GetReflexRule(ruleID)
	if rErr != nil {
		return model.PRTrackingEventOutcome{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: rErr.Error()}
	}
	if !rFound {
		return model.PRTrackingEventOutcome{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "reflex rule not found"}
	}

	// STRICT ZERO-CALL GUARD (V4-02).
	if rule.Status != model.ReflexRuleEnabled {
		state := rec.VerificationState
		switch rule.Status {
		case model.ReflexRulePaused:
			state = model.PRVerifyPaused
		case model.ReflexRuleRevoked:
			state = model.PRVerifyRevoked
		}
		return model.PRTrackingEventOutcome{
			RuleID:            rule.ID,
			Outcome:           "rule_inactive",
			CurrentHeadSHA:    currentTrackedSHA(rule, rec),
			CapabilityCalls:   0,
			ModelCalls:        0,
			VerificationState: state,
			DirectEvidenceURL: bestPREvidenceURL(rec, currentTrackedSHA(rule, rec)),
			BlockedReason:     "rule_status_" + string(rule.Status),
		}, nil
	}

	now := e.now().UTC()

	if scheduled {
		if due := nextPRPoll(rec); due.IsZero() || due.After(now) {
			return model.PRTrackingEventOutcome{RuleID: ruleID, Outcome: "not_due"}, nil
		}
	}
	if _, err := e.livePRRule(rule); err != nil {
		return model.PRTrackingEventOutcome{}, err
	}
	if ctx.Err() != nil {
		return model.PRTrackingEventOutcome{}, mapContextOrActionError(ctx.Err())
	}

	// Respect bounded backoff cooldown window: ZERO calls before NextRetryAt!
	if prTrackingInBackoffCooldown(rec, now) {
		return backoffCooldownOutcome(rule, rec, ""), nil
	}

	// Stop unbounded retries once backoff budget is exhausted (explicit failed / needs_verification).
	if rec.VerificationState == model.PRVerifyFailed || rec.VerificationState == model.PRVerifyNeedsVerification {
		if rec.BackoffAttempts >= rec.BackoffPolicy.Normalize().MaxAttempts {
			return model.PRTrackingEventOutcome{
				RuleID:            rule.ID,
				Outcome:           string(rec.VerificationState),
				CurrentHeadSHA:    currentTrackedSHA(rule, rec),
				CapabilityCalls:   0,
				ModelCalls:        0,
				VerificationState: rec.VerificationState,
				DirectEvidenceURL: bestPREvidenceURL(rec, currentTrackedSHA(rule, rec)),
				BlockedReason:     rec.BlockedReason,
				NextStep:          rec.BlockedNextStep,
				BackoffAttempts:   rec.BackoffAttempts,
			}, nil
		}
	}

	eventID := fmt.Sprintf("pr-poll-%s-%06d", e.instanceID, e.reflexRunSeq.Add(1))
	return e.performReadbackAndEvaluate(ctx, rule, &rec, eventID, []string{"poll_refresh"}, now)
}

func (e *Engine) performReadbackAndEvaluate(
	ctx context.Context,
	rule model.ReflexRule,
	rec *model.PRTrackingRecord,
	eventID string,
	missingFields []string,
	now time.Time,
) (model.PRTrackingEventOutcome, *ActionExecError) {
	capRes, rbExecErr := e.executePRReadbackViaReflex(ctx, rule, rec, now)
	if rbExecErr != nil {
		if rbExecErr.Code == "storage_error" {
			return model.PRTrackingEventOutcome{}, rbExecErr
		}
		return e.handlePRReadbackFailure(ctx, rule, rec, eventID, rbExecErr.Code, rbExecErr.Message, false, 1, now)
	}

	// Re-verify rule was not paused/revoked concurrently while readback ran.
	if liveRule, ok, _ := e.store.GetReflexRule(rule.ID); !ok || liveRule.Status != model.ReflexRuleEnabled {
		return model.PRTrackingEventOutcome{
			RuleID:            rule.ID,
			EventID:           eventID,
			Outcome:           "rule_inactive",
			CurrentHeadSHA:    currentTrackedSHA(rule, *rec),
			ReadbackPerformed: true,
			CapabilityCalls:   1,
			ModelCalls:        0,
			VerificationState: rec.VerificationState,
			DirectEvidenceURL: bestPREvidenceURL(*rec, currentTrackedSHA(rule, *rec)),
		}, nil
	}

	if capRes.State != model.CapabilityStateOK {
		return e.handleNonOKReadbackResult(ctx, rule, rec, eventID, capRes, 1, now)
	}

	snap := ParsePRSnapshotFromCapability(rec.Repo, rec.PRNumber, rec.DirectEvidenceURL, capRes)
	if strings.TrimSpace(snap.HeadSHA) == "" || len(snap.MissingFields) > 0 {
		reason := fmt.Sprintf("readback still missing critical fields (requested=%v, missing=%v)", missingFields, snap.MissingFields)
		return e.markPRNeedsVerification(rec, eventID, "missing_critical_fields_after_readback", reason, 1, true, now)
	}

	return e.applyConfirmedPRSnapshot(ctx, rule, rec, eventID, snap, 1, now)
}

func (e *Engine) executePRReadbackViaReflex(
	ctx context.Context,
	rule model.ReflexRule,
	rec *model.PRTrackingRecord,
	now time.Time,
) (model.CapabilityInvokeResult, *ActionExecError) {
	// Live re-check rule status & durable owner grant right before execution.
	liveRule, liveErr := e.livePRRule(rule)
	if liveErr != nil {
		return model.CapabilityInvokeResult{}, liveErr
	}
	if liveRule.GrantID != rec.GrantID || (rec.WatchVersion != 0 && liveRule.Version != rec.WatchVersion) ||
		liveRule.Condition.Repo != rec.Repo || liveRule.Condition.PRNumber != rec.PRNumber {
		return model.CapabilityInvokeResult{}, &ActionExecError{Status: http.StatusConflict, Code: "watch_revised", Message: "watch configuration changed, create a new PR watch"}
	}
	grant, effectiveActions, authErr := e.verifyRuleGrant(liveRule, liveRule.GrantID, now)
	if authErr != nil {
		return model.CapabilityInvokeResult{}, authErr
	}
	if grant.AllowWrite {
		return model.CapabilityInvokeResult{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "pr_notify_only_violation",
			Message: "PR tracking rule grant must remain strictly read-only",
		}
	}
	effectiveTargets, targetsOK := intersectGrantAndRuleTargets(grant.AllowedTargets, liveRule.Scope.TargetObjects)
	if !targetsOK {
		return model.CapabilityInvokeResult{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "target_scope_disjoint",
			Message: "grant targets and rule targets have no overlap",
		}
	}

	scopedGrant, issueErr := e.auth.IssueReflexGrant(liveRule.ID+":readback", liveRule.Scope.Workspace, effectiveActions, effectiveTargets)
	if issueErr != nil {
		return model.CapabilityInvokeResult{}, &ActionExecError{
			Status:  http.StatusInternalServerError,
			Code:    "scoped_grant_error",
			Message: issueErr.Error(),
		}
	}
	defer e.auth.RevokeScopedToken(scopedGrant.Token)

	planCopy := sanitizePlanForPersistence(liveRule.Plan, liveRule.Scope.Workspace)
	planCopy.RequestID = "" // Read-only readback does not write to reflex_runs ledger.
	planCopy.DryRun = false

	res, execErr := e.ExecuteTemporaryReflex(ctx, scopedGrant.Identity, planCopy)
	rec.ReadbackCalls++
	checkedAt := e.now().UTC()
	rec.LastCheckedAt = &checkedAt
	rec.UpdatedAt = checkedAt
	if execErr != nil {
		rec.LastErrorCode = execErr.Code
		rec.LastError = execErr.Message
		if sErr := e.savePRTrackingRecord(*rec); sErr != nil {
			return model.CapabilityInvokeResult{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: sErr.Error()}
		}
		return model.CapabilityInvokeResult{}, execErr
	}
	if len(res.Steps) == 0 {
		return model.CapabilityInvokeResult{}, &ActionExecError{
			Status:  http.StatusInternalServerError,
			Code:    "empty_readback_result",
			Message: "readback reflex produced no step results",
		}
	}
	st := res.Steps[0]
	if st.Status == model.ReflexStepFailed {
		rec.LastErrorCode = firstNonEmpty(st.ErrorCode, "readback_failed")
		rec.LastError = st.Error
		if sErr := e.savePRTrackingRecord(*rec); sErr != nil {
			return model.CapabilityInvokeResult{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: sErr.Error()}
		}
		return model.CapabilityInvokeResult{}, &ActionExecError{
			Status:  http.StatusBadGateway,
			Code:    firstNonEmpty(st.ErrorCode, "readback_failed"),
			Message: firstNonEmpty(st.Error, "PR readback step failed"),
		}
	}
	capRes, ok := decodeCapabilityInvokeResult(st.Data)
	if !ok {
		return model.CapabilityInvokeResult{}, &ActionExecError{
			Status:  http.StatusInternalServerError,
			Code:    "invalid_readback_payload",
			Message: "unable to decode capability result from readback step",
		}
	}
	rec.LastReadbackState = capRes.State
	rec.LastConfirmation = capRes.Confirmation
	if capRes.ConfirmedAt != nil {
		ts := capRes.ConfirmedAt.UTC()
		rec.LastConfirmedAt = &ts
	}
	if capRes.ErrorCode != "" {
		rec.LastErrorCode = capRes.ErrorCode
		rec.LastError = capRes.Error
	}
	if sErr := e.savePRTrackingRecord(*rec); sErr != nil {
		return model.CapabilityInvokeResult{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: sErr.Error()}
	}
	return capRes, nil
}

func (e *Engine) handleNonOKReadbackResult(
	ctx context.Context,
	rule model.ReflexRule,
	rec *model.PRTrackingRecord,
	eventID string,
	capRes model.CapabilityInvokeResult,
	capCalls int,
	now time.Time,
) (model.PRTrackingEventOutcome, *ActionExecError) {
	code := strings.ToLower(strings.TrimSpace(capRes.ErrorCode))
	switch {
	case isTransientDisconnectCode(code):
		isUnknown := capRes.State == model.CapabilityStateUnknown
		return e.handlePRReadbackFailure(ctx, rule, rec, eventID, firstNonEmpty(capRes.ErrorCode, "remote_disconnected"), firstNonEmpty(capRes.Error, capRes.Summary), isUnknown, capCalls, now)
	case capRes.State == model.CapabilityStateUnknown || capRes.State == model.CapabilityStateAccepted || capRes.State == model.CapabilityStateEmpty:
		reason := firstNonEmpty(capRes.ErrorCode, "unconfirmed_"+string(capRes.State))
		detail := firstNonEmpty(capRes.Error, capRes.Summary, "readback returned unconfirmed state; never treated as pass")
		return e.markPRNeedsVerification(rec, eventID, reason, detail, capCalls, true, now)
	default:
		// Explicit failed readback (e.g. non-zero exit / network failure) -> bounded backoff then explicit failed.
		return e.handlePRReadbackFailure(ctx, rule, rec, eventID, firstNonEmpty(capRes.ErrorCode, "readback_failed"), firstNonEmpty(capRes.Error, capRes.Summary), false, capCalls, now)
	}
}

func isTransientDisconnectCode(code string) bool {
	switch code {
	case "transport_disconnected", "mcp_connect_failed", "timeout", "cancelled", "exec_failed", "exit_nonzero", "command_not_found", "remote_disconnected":
		return true
	default:
		return false
	}
}

func (e *Engine) handlePRDisconnectEvent(
	ctx context.Context,
	rule model.ReflexRule,
	rec *model.PRTrackingRecord,
	ev model.PRTrackingEvent,
	now time.Time,
) (model.PRTrackingEventOutcome, *ActionExecError) {
	reason := firstNonEmpty(ev.AmbiguousReason, "remote_disconnected")
	outcome, bErr := e.advancePRBackoff(rec, ev.EventID, "remote_disconnected", reason, false, 0, false, now)
	if bErr != nil {
		return model.PRTrackingEventOutcome{}, bErr
	}

	// Record blocked_dependency on the persistent reflex rule as well (0 model calls).
	dispRes, dErr := e.dispatchPRObservation(ctx, rule, model.ReflexEvent{
		EventID:            ev.EventID,
		Kind:               "pr.disconnected",
		Workspace:          rec.Workspace,
		TargetID:           model.CanonicalPRTarget(rec.Repo, rec.PRNumber),
		Timestamp:          now,
		RemoteDisconnected: true,
		Data: map[string]any{
			"repo":      rec.Repo,
			"pr_number": rec.PRNumber,
			"head_sha":  currentTrackedSHA(rule, *rec),
		},
	})
	if dErr == nil {
		outcome.RuleRuns = dispRes.Runs
	}
	return outcome, nil
}

func (e *Engine) handlePRReadbackFailure(
	ctx context.Context,
	rule model.ReflexRule,
	rec *model.PRTrackingRecord,
	eventID string,
	code string,
	detail string,
	exhaustToNeedsVerification bool,
	capCalls int,
	now time.Time,
) (model.PRTrackingEventOutcome, *ActionExecError) {
	outcome, bErr := e.advancePRBackoff(rec, eventID, code, detail, exhaustToNeedsVerification, capCalls, true, now)
	if bErr != nil {
		return model.PRTrackingEventOutcome{}, bErr
	}
	dispRes, dErr := e.dispatchPRObservation(ctx, rule, model.ReflexEvent{
		EventID:            eventID + ":dep",
		Kind:               "pr.disconnected",
		Workspace:          rec.Workspace,
		TargetID:           model.CanonicalPRTarget(rec.Repo, rec.PRNumber),
		Timestamp:          now,
		RemoteDisconnected: true,
		Data: map[string]any{
			"repo":      rec.Repo,
			"pr_number": rec.PRNumber,
			"head_sha":  currentTrackedSHA(rule, *rec),
			"error":     detail,
		},
	})
	if dErr == nil {
		outcome.RuleRuns = dispRes.Runs
	}
	return outcome, nil
}

func (e *Engine) advancePRBackoff(
	rec *model.PRTrackingRecord,
	eventID string,
	code string,
	detail string,
	exhaustToNeedsVerification bool,
	capCalls int,
	readbackPerformed bool,
	now time.Time,
) (model.PRTrackingEventOutcome, *ActionExecError) {
	pol := rec.BackoffPolicy.Normalize()
	rec.BackoffPolicy = pol
	rec.BackoffAttempts++
	rec.LastErrorCode = code
	rec.LastError = detail
	rec.UpdatedAt = now

	if rec.BackoffAttempts < pol.MaxAttempts {
		delayMS := pol.BaseDelayMS
		if rec.BackoffAttempts > 1 {
			scaled := float64(pol.BaseDelayMS) * math.Pow(pol.Factor, float64(rec.BackoffAttempts-1))
			if scaled > float64(pol.MaxDelayMS) {
				delayMS = pol.MaxDelayMS
			} else {
				delayMS = int(math.Round(scaled))
			}
		}
		if delayMS > pol.MaxDelayMS {
			delayMS = pol.MaxDelayMS
		}
		nextAt := now.Add(time.Duration(delayMS) * time.Millisecond)
		rec.CurrentBackoffMS = delayMS
		rec.NextRetryAt = &nextAt
		rec.VerificationState = model.PRVerifyBackoffWaiting
		rec.BlockedReason = firstNonEmpty(code, "remote_disconnected")
		rec.BlockedNextStep = fmt.Sprintf("retry read-only PR readback after backoff (%dms, attempt %d/%d) or check external GitHub tool connection", delayMS, rec.BackoffAttempts, pol.MaxAttempts)
		if sErr := e.savePRTrackingRecord(*rec); sErr != nil {
			return model.PRTrackingEventOutcome{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: sErr.Error()}
		}
		return model.PRTrackingEventOutcome{
			RuleID:            rec.RuleID,
			EventID:           eventID,
			Outcome:           "backoff_waiting",
			CurrentHeadSHA:    rec.CurrentHeadSHA,
			ReadbackPerformed: readbackPerformed,
			CapabilityCalls:   capCalls,
			ModelCalls:        0,
			VerificationState: model.PRVerifyBackoffWaiting,
			DirectEvidenceURL: bestPREvidenceURL(*rec, rec.CurrentHeadSHA),
			BlockedReason:     rec.BlockedReason,
			NextStep:          rec.BlockedNextStep,
			BackoffAttempts:   rec.BackoffAttempts,
			NextRetryAt:       cloneTimePtr(rec.NextRetryAt),
		}, nil
	}

	// Bounded backoff exhausted -> explicit failure or needs_verification (never silently passes!).
	rec.NextRetryAt = nil
	finalState := model.PRVerifyFailed
	outcomeLabel := "failed"
	if exhaustToNeedsVerification {
		finalState = model.PRVerifyNeedsVerification
		outcomeLabel = "needs_verification"
	}
	rec.VerificationState = finalState
	rec.BlockedReason = fmt.Sprintf("%s (backoff exhausted %d/%d)", firstNonEmpty(code, "remote_disconnected"), rec.BackoffAttempts, pol.MaxAttempts)
	rec.BlockedNextStep = fmt.Sprintf("restore external GitHub CLI/MCP connectivity and verify PR directly at %s before resuming", bestPREvidenceURL(*rec, rec.CurrentHeadSHA))
	if sErr := e.savePRTrackingRecord(*rec); sErr != nil {
		return model.PRTrackingEventOutcome{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: sErr.Error()}
	}

	return model.PRTrackingEventOutcome{
		RuleID:            rec.RuleID,
		EventID:           eventID,
		Outcome:           outcomeLabel,
		CurrentHeadSHA:    rec.CurrentHeadSHA,
		ReadbackPerformed: readbackPerformed,
		CapabilityCalls:   capCalls,
		ModelCalls:        0,
		VerificationState: finalState,
		DirectEvidenceURL: bestPREvidenceURL(*rec, rec.CurrentHeadSHA),
		BlockedReason:     rec.BlockedReason,
		NextStep:          rec.BlockedNextStep,
		BackoffAttempts:   rec.BackoffAttempts,
	}, nil
}

func (e *Engine) markPRNeedsVerification(
	rec *model.PRTrackingRecord,
	eventID string,
	code string,
	detail string,
	capCalls int,
	readbackPerformed bool,
	now time.Time,
) (model.PRTrackingEventOutcome, *ActionExecError) {
	rec.VerificationState = model.PRVerifyNeedsVerification
	rec.LastErrorCode = code
	rec.LastError = detail
	rec.BlockedReason = code
	rec.BlockedNextStep = fmt.Sprintf("verify PR state directly at %s (%s)", bestPREvidenceURL(*rec, rec.CurrentHeadSHA), detail)
	rec.UpdatedAt = now
	if sErr := e.savePRTrackingRecord(*rec); sErr != nil {
		return model.PRTrackingEventOutcome{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: sErr.Error()}
	}

	return model.PRTrackingEventOutcome{
		RuleID:            rec.RuleID,
		EventID:           eventID,
		Outcome:           "needs_verification",
		CurrentHeadSHA:    rec.CurrentHeadSHA,
		ReadbackPerformed: readbackPerformed,
		CapabilityCalls:   capCalls,
		ModelCalls:        0,
		VerificationState: model.PRVerifyNeedsVerification,
		DirectEvidenceURL: bestPREvidenceURL(*rec, rec.CurrentHeadSHA),
		BlockedReason:     code,
		NextStep:          rec.BlockedNextStep,
	}, nil
}

func (e *Engine) handlePRAmbiguousCommentEvent(
	ctx context.Context,
	rule model.ReflexRule,
	rec *model.PRTrackingRecord,
	ev model.PRTrackingEvent,
	now time.Time,
	analysis *model.PRReviewAnalysis,
) (model.PRTrackingEventOutcome, *ActionExecError) {
	rawComment := firstNonEmpty(ev.Comment, ev.AmbiguousReason, "ambiguous PR review comment")
	source := fmt.Sprintf("github-pr:%s#%d", rec.Repo, rec.PRNumber)
	headSHA := strings.TrimSpace(ev.HeadSHA)
	evidenceURL := firstNonEmpty(ev.EvidenceURL, bestPREvidenceURL(*rec, headSHA))

	rawReviewState := strings.ToLower(strings.TrimSpace(ev.ReviewState))
	// Never pass review_state="approved" into evaluatePRReadyCondition when ev.Ambiguous
	// is true, or P2-12 would skip the ambiguous branch and emit a notification while
	// this function reports Outcome="needs_model".
	safeReviewState := rawReviewState
	if safeReviewState == "" || safeReviewState == "approved" {
		safeReviewState = "ambiguous_unconfirmed"
	}

	reflexEv := model.ReflexEvent{
		EventID:          ev.EventID,
		Source:           source,
		Revision:         ev.Revision,
		Kind:             "pr.comment",
		Workspace:        rec.Workspace,
		TargetID:         model.CanonicalPRTarget(rec.Repo, rec.PRNumber),
		Timestamp:        now,
		Ambiguous:        true,
		AmbiguousReason:  rawComment,
		VerifiedAnalysis: analysis,
		Data: map[string]any{
			"repo":             rec.Repo,
			"pr_number":        rec.PRNumber,
			"head_sha":         headSHA,
			"reviewer":         strings.TrimSpace(ev.Reviewer),
			"review_state":     safeReviewState,
			"raw_review_state": rawReviewState,
			"comment":          rawComment,
			"evidence_url":     evidenceURL,
		},
	}

	dispRes, dErr := e.dispatchPRObservation(ctx, rule, reflexEv)
	if dErr != nil {
		return model.PRTrackingEventOutcome{}, dErr
	}

	var run model.ReflexRuleRun
	for _, r := range dispRes.Runs {
		if r.RuleID == rule.ID {
			run = r
			break
		}
	}
	if run.Status != model.ReflexRuleRunBlockedNeedsModel || run.JudgmentID == "" {
		label := "watching"
		switch run.Reason {
		case "stale_commit_sha", "stale_commit_sequence":
			label = "stale_ignored"
		case "unrelated_reviewer", "unrelated_target":
			label = "unrelated_target"
		case "judgment_resolved", "judgment_cancelled":
			label = "duplicate_ignored"
		case "missing_head_sha":
			label = "needs_verification"
		}
		return model.PRTrackingEventOutcome{RuleID: rule.ID, EventID: ev.EventID, Outcome: label,
			CurrentHeadSHA: currentTrackedSHA(rule, *rec), VerificationState: rec.VerificationState,
			BlockedReason: run.Reason, RuleRuns: dispRes.Runs, Deduplicated: run.Duplicate}, nil
	}
	judgmentID := run.JudgmentID

	rec.VerificationState = model.PRVerifyNeedsModel
	rec.BlockedReason = "ambiguous_comment_needs_model"
	rec.BlockedNextStep = run.NextStep
	rec.UpdatedAt = now
	if sErr := e.savePRTrackingRecord(*rec); sErr != nil {
		return model.PRTrackingEventOutcome{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: sErr.Error()}
	}

	if analysis != nil {
		e.reviewPending.Store(true)
	}
	// If a P3-03 WaitTicket is attached, record ambiguous evidence without falsely fulfilling it.
	if strings.TrimSpace(rec.AttachedWaitTicketID) != "" && !run.Duplicate {
		_, _ = e.DeliverWaitResult(ctx, model.WaitResultDelivery{
			ReceiptID:     "pr_ambig:" + rule.ID + ":" + judgmentID,
			TicketID:      rec.AttachedWaitTicketID,
			TargetKind:    model.WaitTargetExternalCheck,
			TargetRef:     model.CanonicalPRTarget(rec.Repo, rec.PRNumber),
			TargetVersion: headSHA,
			Status:        "ambiguous_comment",
			Summary:       persona.WrapExternalContent(source, rawComment),
			ArtifactRefs:  []string{evidenceURL},
			Ambiguous:     true,
			Source:        "pr_tracking:" + rule.ID,
			ReceivedAt:    now,
		})
	}

	return model.PRTrackingEventOutcome{
		RuleID:             rule.ID,
		EventID:            ev.EventID,
		Outcome:            "needs_model",
		CurrentHeadSHA:     headSHA,
		Matched:            false,
		NotificationSent:   false,
		CapabilityCalls:    0,
		ModelCalls:         0,
		VerificationState:  model.PRVerifyNeedsModel,
		DirectEvidenceURL:  evidenceURL,
		BlockedReason:      rec.BlockedReason,
		NextStep:           rec.BlockedNextStep,
		PendingJudgmentID:  judgmentID,
		PendingJudgmentIDs: []string{judgmentID},
		Deduplicated:       run.Duplicate,
		WaitTicketID:       rec.AttachedWaitTicketID,
		RuleRuns:           dispRes.Runs,
	}, nil
}

func (e *Engine) applyConfirmedPRSnapshot(
	ctx context.Context,
	rule model.ReflexRule,
	rec *model.PRTrackingRecord,
	eventID string,
	snap model.PRSnapshot,
	capCalls int,
	now time.Time,
) (model.PRTrackingEventOutcome, *ActionExecError) {
	if !strings.EqualFold(snap.Repo, rec.Repo) || snap.PRNumber != rec.PRNumber || snap.HeadSHA == "" || len(snap.MissingFields) > 0 {
		return e.markPRNeedsVerification(rec, eventID, "unverified_pr_snapshot", "readback does not establish the tracked PR and commit", capCalls, true, now)
	}
	rule, shaAdvanced, applyErr := e.acceptPRFacts(rule, rec, snap, now)
	if applyErr != nil {
		return model.PRTrackingEventOutcome{}, applyErr
	}

	// Reset backoff on confirmed readback!
	rec.BackoffAttempts = 0
	rec.CurrentBackoffMS = rec.BackoffPolicy.Normalize().BaseDelayMS
	rec.NextRetryAt = nil
	rec.BlockedReason = ""
	rec.BlockedNextStep = ""
	rec.LastErrorCode = ""
	rec.LastError = ""
	if snap.DirectEvidenceURL != "" {
		rec.DirectEvidenceURL = snap.DirectEvidenceURL
	}
	if snap.CommitEvidenceURL != "" {
		rec.LatestCommitEvidenceURL = snap.CommitEvidenceURL
	} else if snap.HeadSHA != "" {
		rec.LatestCommitEvidenceURL = model.DefaultPREvidenceURL(rec.Repo, rec.PRNumber, snap.HeadSHA)
	}
	if snap.ConfirmedAt != nil {
		ts := snap.ConfirmedAt.UTC()
		rec.LastConfirmedAt = &ts
	}

	if closedPR(snap) {
		rec.VerificationState = model.PRVerifyFinished
		rec.BlockedReason = rule.BlockedReason
		rec.UpdatedAt = now
		if err := e.savePRTrackingRecord(*rec); err != nil {
			return model.PRTrackingEventOutcome{}, judgmentError(err)
		}
		if rec.AttachedWaitTicketID != "" {
			_, _ = e.CancelWaitTicket(rec.AttachedWaitTicketID, rule.BlockedReason)
		}
		return model.PRTrackingEventOutcome{RuleID: rule.ID, EventID: eventID, CurrentHeadSHA: snap.HeadSHA, Outcome: rule.BlockedReason,
			VerificationState: rec.VerificationState, ReadbackPerformed: true, CapabilityCalls: capCalls, DirectEvidenceURL: rec.DirectEvidenceURL}, nil
	}

	// Build structured snapshot payload for current head_sha.
	approvalsAny := make(map[string]any, len(snap.Approvals))
	for k, v := range snap.Approvals {
		approvalsAny[k] = v
	}
	checksAny := make(map[string]any, len(snap.Checks))
	for k, v := range snap.Checks {
		checksAny[k] = v
	}
	snapEv := model.ReflexEvent{
		EventID:   eventID + ":snap",
		Kind:      "pr.snapshot",
		Workspace: rec.Workspace,
		TargetID:  model.CanonicalPRTarget(rec.Repo, rec.PRNumber),
		Timestamp: now,
		Data: map[string]any{
			"repo":         rec.Repo,
			"pr_number":    rec.PRNumber,
			"head_sha":     snap.HeadSHA,
			"commit_seq":   snap.CommitSeq,
			"approvals":    approvalsAny,
			"checks":       checksAny,
			"evidence_url": bestPREvidenceURL(*rec, snap.HeadSHA),
		},
	}

	if rule.Condition.EscalateAmbiguous {
		pending, err := e.observePRComments(ctx, rule, rec, snap, now)
		if err != nil {
			return pending, err
		}
		if pending.PendingJudgmentID != "" {
			pending.ReadbackPerformed = true
			pending.CapabilityCalls = capCalls
			return pending, nil
		}
	}

	out, dErr := e.dispatchAndSyncPRTracking(ctx, rule, rec, snapEv, capCalls, true, now)
	if dErr == nil && shaAdvanced && !out.NotificationSent && out.Outcome == "watching" {
		out.Outcome = "head_sha_advanced"
	}
	return out, dErr
}

func (e *Engine) dispatchAndSyncPRTracking(
	ctx context.Context,
	rule model.ReflexRule,
	rec *model.PRTrackingRecord,
	reflexEv model.ReflexEvent,
	priorCapCalls int,
	readbackPerformed bool,
	now time.Time,
) (model.PRTrackingEventOutcome, *ActionExecError) {
	dispRes, dErr := e.dispatchPRObservation(ctx, rule, reflexEv)
	if dErr != nil {
		return model.PRTrackingEventOutcome{}, dErr
	}

	// Reload updated rule state from bbolt.
	updatedRule := rule
	if refreshed, ok, _ := e.store.GetReflexRule(rule.ID); ok {
		updatedRule = refreshed
	}
	curSHA := currentTrackedSHA(updatedRule, *rec)
	if curSHA != "" {
		rec.CurrentHeadSHA = curSHA
		rec.LatestCommitEvidenceURL = model.DefaultPREvidenceURL(rec.Repo, rec.PRNumber, curSHA)
	}
	if updatedRule.WaitState != nil && updatedRule.WaitState.CommitSeq > 0 {
		rec.CommitSeq = updatedRule.WaitState.CommitSeq
	}

	capCalls := priorCapCalls
	matched := false
	notifSent := false
	deduped := false
	outcomeLabel := "watching"
	blockedReason := ""
	nextStep := ""

	for _, run := range dispRes.Runs {
		if run.RuleID != rule.ID {
			continue
		}
		capCalls += len(run.StepResults)
		switch run.Status {
		case model.ReflexRuleRunSucceeded:
			matched = true
			if run.NotificationSent {
				notifSent = true
				outcomeLabel = "notified"
			} else {
				outcomeLabel = "confirmed"
			}
		case model.ReflexRuleRunSkipped:
			switch run.Reason {
			case "duplicate_business_trigger":
				deduped = true
				outcomeLabel = "duplicate_ignored"
			case "stale_commit_sha", "stale_commit_sequence":
				outcomeLabel = "stale_ignored"
			case "head_sha_advanced":
				outcomeLabel = "head_sha_advanced"
			case "unrelated_target":
				outcomeLabel = "unrelated_target"
			default:
				outcomeLabel = "watching"
			}
		case model.ReflexRuleRunBlockedNeedsModel:
			outcomeLabel = "needs_model"
			blockedReason = run.Reason
			nextStep = run.NextStep
		case model.ReflexRuleRunBlockedDependency:
			outcomeLabel = "backoff_waiting"
			blockedReason = run.Reason
			nextStep = run.NextStep
		case model.ReflexRuleRunBlockedAuth, model.ReflexRuleRunFailed:
			outcomeLabel = "failed"
			blockedReason = run.Reason
			nextStep = run.NextStep
		}
	}

	// If a prior attempt for the same (rule, PR, head_sha) business key failed transiently
	// (NotificationSent=false, Status=failed/blocked_auth/blocked_dependency), P2-12's
	// ClaimEventReflexRunIdempotent returns duplicate_business_trigger without retrying.
	// Retry that exact ledger run idempotently so transient failures never permanently burn
	// the business key, while succeeded notifications remain strictly once-only forever.
	if deduped && !notifSent && curSHA != "" {
		if retriedRun, retried := e.retryFailedPRNotificationRun(ctx, updatedRule, *rec, curSHA, &reflexEv, now); retried {
			dispRes.Runs = append(dispRes.Runs, retriedRun)
			capCalls += len(retriedRun.StepResults)
			deduped = false
			if refreshed, ok, _ := e.store.GetReflexRule(rule.ID); ok {
				updatedRule = refreshed
			}
			switch retriedRun.Status {
			case model.ReflexRuleRunSucceeded:
				matched = true
				if retriedRun.NotificationSent {
					notifSent = true
					outcomeLabel = "notified"
				} else {
					outcomeLabel = "confirmed"
				}
			case model.ReflexRuleRunBlockedAuth, model.ReflexRuleRunFailed:
				outcomeLabel = "failed"
				blockedReason = retriedRun.Reason
				nextStep = retriedRun.NextStep
			case model.ReflexRuleRunBlockedDependency:
				outcomeLabel = "backoff_waiting"
				blockedReason = retriedRun.Reason
				nextStep = retriedRun.NextStep
			}
		}
	}

	if notifSent {
		rec.NotificationCount++
		if curSHA != "" && !slices.Contains(rec.NotifiedHeadSHAs, curSHA) {
			rec.NotifiedHeadSHAs = append(rec.NotifiedHeadSHAs, curSHA)
		}
		rec.VerificationState = model.PRVerifyNotified
		rec.BlockedReason = ""
		rec.BlockedNextStep = ""
	} else if outcomeLabel == "failed" {
		rec.VerificationState = model.PRVerifyFailed
		rec.BlockedReason = blockedReason
		rec.BlockedNextStep = nextStep
	} else if outcomeLabel == "watching" || outcomeLabel == "head_sha_advanced" || outcomeLabel == "stale_ignored" {
		// Preserve exhausted/blocked states (backoff_waiting, needs_verification, failed)
		// on unconfirmed/unmatched events; only return to watching when a confirmed readback
		// ran or the tracker was already healthy.
		isBlockedState := rec.VerificationState == model.PRVerifyBackoffWaiting ||
			rec.VerificationState == model.PRVerifyNeedsVerification ||
			rec.VerificationState == model.PRVerifyFailed
		// A check update is independent of a pending interpretation on the same
		// revision. Approval and revision changes invalidate old questions.
		if rec.VerificationState == model.PRVerifyNeedsModel {
			questions, err := e.store.ListReflexPendingJudgments(rule.ID)
			if err != nil {
				return model.PRTrackingEventOutcome{}, judgmentError(err)
			}
			for _, j := range questions {
				if j.RuleVersion == updatedRule.Version && j.HeadSHA == curSHA && (j.Status == model.ReflexJudgmentPendingModel || j.Status == model.ReflexJudgmentQueued) {
					rec.BlockedReason, rec.BlockedNextStep = j.Reason, j.NextStep
					blockedReason, nextStep = j.Reason, j.NextStep
					outcomeLabel = "needs_model"
					break
				}
			}
		}
		if outcomeLabel != "needs_model" && rec.VerificationState != model.PRVerifyNotified && (readbackPerformed || !isBlockedState) {
			rec.VerificationState = model.PRVerifyWatching
			rec.BlockedReason, rec.BlockedNextStep = "", ""
		}
	}
	rec.UpdatedAt = now
	if sErr := e.savePRTrackingRecord(*rec); sErr != nil {
		return model.PRTrackingEventOutcome{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: sErr.Error()}
	}

	evidenceURL := bestPREvidenceURL(*rec, curSHA)
	waitTicketDelivered := false
	if notifSent && strings.TrimSpace(rec.AttachedWaitTicketID) != "" {
		wtRes, wtErr := e.DeliverWaitResult(ctx, model.WaitResultDelivery{
			ReceiptID:     fmt.Sprintf("pr_ready:%s:%s#%d@%s", rule.ID, rec.Repo, rec.PRNumber, curSHA),
			TicketID:      rec.AttachedWaitTicketID,
			TargetKind:    model.WaitTargetExternalCheck,
			TargetRef:     model.CanonicalPRTarget(rec.Repo, rec.PRNumber),
			TargetVersion: curSHA,
			Status:        "approved",
			Summary:       fmt.Sprintf("PR %s#%d approved and required checks passed for %s (%s)", rec.Repo, rec.PRNumber, curSHA, evidenceURL),
			Fields: map[string]string{
				"repo":         rec.Repo,
				"pr_number":    fmt.Sprintf("%d", rec.PRNumber),
				"head_sha":     curSHA,
				"evidence_url": evidenceURL,
			},
			ArtifactRefs: []string{evidenceURL},
			Source:       "pr_tracking:" + rule.ID,
			ReceivedAt:   now,
		})
		if wtErr == nil && wtRes.Accepted {
			waitTicketDelivered = true
		}
	}

	return model.PRTrackingEventOutcome{
		RuleID:              rule.ID,
		EventID:             reflexEv.EventID,
		Outcome:             outcomeLabel,
		CurrentHeadSHA:      curSHA,
		Matched:             matched,
		NotificationSent:    notifSent,
		Deduplicated:        deduped,
		ReadbackPerformed:   readbackPerformed,
		CapabilityCalls:     capCalls,
		ModelCalls:          0,
		VerificationState:   rec.VerificationState,
		DirectEvidenceURL:   evidenceURL,
		BlockedReason:       blockedReason,
		NextStep:            nextStep,
		WaitTicketDelivered: waitTicketDelivered,
		WaitTicketID:        rec.AttachedWaitTicketID,
		RuleRuns:            dispRes.Runs,
	}, nil
}

// --- Snapshot Parsing & Readiness Evaluation Helpers ---

// ParsePRSnapshotFromCapability parses either canonical `gh pr view --json ...`
// output or flat sanitized replay fixture output into a tool-agnostic PRSnapshot.
// Strictly binds approvals/checks to the current head commit SHA and wraps
// untrusted review comments with D41 fencing.
func ParsePRSnapshotFromCapability(
	defaultRepo string,
	defaultPR int,
	defaultURL string,
	res model.CapabilityInvokeResult,
) model.PRSnapshot {
	snap := model.PRSnapshot{
		Repo:            strings.TrimSpace(defaultRepo),
		PRNumber:        defaultPR,
		Approvals:       make(map[string]string),
		Checks:          make(map[string]string),
		MissingFields:   slices.Clone(res.MissingFields),
		Source:          res.Source,
		ConfirmedAt:     cloneTimePtr(res.ConfirmedAt),
		CapabilityState: res.State,
		Confirmation:    res.Confirmation,
	}

	obj := res.Structured
	if obj != nil {
		if r := strings.TrimSpace(stringField(obj, "repo")); r != "" {
			snap.Repo = r
		}
		if n, ok := parsePositiveIntField(obj, "pr_number"); ok {
			snap.PRNumber = n
		} else if n, ok := parsePositiveIntField(obj, "number"); ok {
			snap.PRNumber = n
		}
		snap.Title = strings.TrimSpace(stringField(obj, "title"))
		snap.State = strings.ToLower(strings.TrimSpace(stringField(obj, "state")))
		snap.HeadSHA = firstNonEmpty(
			stringField(obj, "head_sha"),
			stringField(obj, "headRefOid"),
			stringField(obj, "commit_sha"),
			res.TargetRevision,
		)
		snap.CommitSeq = int64(intField(obj, "commit_seq"))
		snap.DirectEvidenceURL = firstNonEmpty(
			stringField(obj, "url"),
			stringField(obj, "html_url"),
			stringField(obj, "evidence_url"),
			defaultURL,
			model.DefaultPREvidenceURL(snap.Repo, snap.PRNumber, ""),
		)
		snap.CommitEvidenceURL = firstNonEmpty(
			stringField(obj, "commit_url"),
			model.DefaultPREvidenceURL(snap.Repo, snap.PRNumber, snap.HeadSHA),
		)

		// 1. Flat approvals map (assumed already bound to snapshot HeadSHA unless stale reviews array overrides).
		if rawApprovals, ok := obj["approvals"].(map[string]any); ok {
			for rev, st := range rawApprovals {
				rName := strings.TrimSpace(rev)
				if rName != "" {
					snap.Approvals[rName] = normalizePRReviewState(fmt.Sprintf("%v", st))
				}
			}
		}

		// 2. Structured reviews array (supports both GitHub CLI `reviews` and replay fixture entries).
		if rawReviews, ok := obj["reviews"].([]any); ok {
			for _, item := range rawReviews {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				rec := parsePRReviewMap(snap.Repo, snap.PRNumber, snap.HeadSHA, m)
				if rec.Reviewer == "" {
					continue
				}
				// Commit-SHA binding: approvals on older commits NEVER satisfy the current head_sha!
				if rec.CommitSHA == "" || rec.CommitSHA != snap.HeadSHA {
					snap.StaleReviews = append(snap.StaleReviews, rec)
					continue
				}
				snap.Reviews = append(snap.Reviews, rec)
				if rec.Ambiguous || (rec.State == "commented" && rec.Body != "") {
					snap.AmbiguousComments = append(snap.AmbiguousComments, rec)
					continue
				}
				if rec.State != "" {
					snap.Approvals[rec.Reviewer] = rec.State
				}
			}
		}

		// 3. Flat checks map.
		if rawChecks, ok := obj["checks"].(map[string]any); ok {
			for chk, st := range rawChecks {
				cName := strings.TrimSpace(chk)
				if cName != "" {
					snap.Checks[cName] = normalizePRCheckStatus(fmt.Sprintf("%v", st))
				}
			}
		}

		// 4. GitHub CLI `statusCheckRollup` array.
		if rawRollup, ok := obj["statusCheckRollup"].([]any); ok {
			for _, item := range rawRollup {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				cName := firstNonEmpty(stringField(m, "name"), stringField(m, "context"))
				if cName == "" {
					continue
				}
				cSHA := firstNonEmpty(stringField(m, "head_sha"), stringField(m, "commit_sha"))
				if cSHA != "" && snap.HeadSHA != "" && cSHA != snap.HeadSHA {
					continue
				}
				cStatus := normalizePRCheckStatus(firstNonEmpty(stringField(m, "conclusion"), stringField(m, "state"), stringField(m, "status")))
				if cStatus != "" {
					snap.Checks[cName] = cStatus
					snap.ChecksDetailed = append(snap.ChecksDetailed, model.PRCheckRecord{
						Name:        cName,
						Status:      cStatus,
						CommitSHA:   firstNonEmpty(cSHA, snap.HeadSHA),
						EvidenceURL: firstNonEmpty(stringField(m, "detailsUrl"), stringField(m, "targetUrl"), stringField(m, "url")),
					})
				}
			}
		}
	} else {
		snap.HeadSHA = strings.TrimSpace(res.TargetRevision)
		snap.DirectEvidenceURL = firstNonEmpty(defaultURL, model.DefaultPREvidenceURL(snap.Repo, snap.PRNumber, ""))
		snap.CommitEvidenceURL = model.DefaultPREvidenceURL(snap.Repo, snap.PRNumber, snap.HeadSHA)
	}

	return snap
}

func parsePRReviewMap(repo string, prNum int, defaultSHA string, m map[string]any) model.PRReviewRecord {
	reviewer := firstNonEmpty(stringField(m, "reviewer"), stringField(m, "login"))
	if reviewer == "" {
		if author, ok := m["author"].(map[string]any); ok {
			reviewer = strings.TrimSpace(stringField(author, "login"))
		}
	}
	commitSHA := firstNonEmpty(stringField(m, "commit_sha"), stringField(m, "commit_id"))
	if commitSHA == "" {
		if commitObj, ok := m["commit"].(map[string]any); ok {
			commitSHA = firstNonEmpty(stringField(commitObj, "oid"), stringField(commitObj, "sha"))
		}
	}
	state := normalizePRReviewState(firstNonEmpty(stringField(m, "state"), stringField(m, "review_state")))
	body := strings.TrimSpace(firstNonEmpty(stringField(m, "body"), stringField(m, "comment")))
	fenced := ""
	if body != "" {
		fenced = persona.WrapExternalContent(fmt.Sprintf("github-pr:%s#%d:review:%s", repo, prNum, reviewer), body)
	}
	ambiguous := false
	if v, ok := m["ambiguous"].(bool); ok {
		ambiguous = v
	}
	if state == "commented" && body != "" {
		ambiguous = true
	}
	evURL := firstNonEmpty(stringField(m, "url"), stringField(m, "html_url"), model.DefaultPREvidenceURL(repo, prNum, firstNonEmpty(commitSHA, defaultSHA)))
	return model.PRReviewRecord{
		ID:          firstNonEmpty(stringField(m, "id"), stringField(m, "node_id"), stringField(m, "databaseId"), stringField(m, "url"), stringField(m, "html_url")),
		Revision:    firstNonEmpty(stringField(m, "updatedAt"), stringField(m, "updated_at")),
		Reviewer:    reviewer,
		State:       state,
		CommitSHA:   commitSHA,
		Body:        body,
		BodyFenced:  fenced,
		Ambiguous:   ambiguous,
		EvidenceURL: evURL,
	}
}

func normalizePRReviewState(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "approved", "approve":
		return "approved"
	case "changes_requested":
		return "changes_requested"
	case "commented", "comment":
		return "commented"
	case "dismissed":
		return "dismissed"
	case "pending":
		return "pending"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func normalizePRCheckStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "passed", "pass", "success", "succeeded":
		return "passed"
	case "failed", "failure", "error", "timed_out":
		return "failed"
	case "pending", "queued", "in_progress", "expected":
		return "pending"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func evaluatePRSnapshotReadiness(spec model.PRTrackingSpec, snap model.PRSnapshot) (ready bool, skipReason string, missingReviewers []string, missingChecks []string) {
	if !strings.EqualFold(snap.Repo, strings.TrimSpace(spec.Repo)) || snap.PRNumber != spec.PRNumber || closedPR(snap) || len(snap.MissingFields) > 0 {
		return false, "inactive_or_unverified_pr", slices.Clone(spec.RequiredReviewers), slices.Clone(spec.RequiredChecks)
	}
	if snap.CapabilityState != "" && snap.CapabilityState != model.CapabilityStateOK {
		return false, "capability_state_" + string(snap.CapabilityState), slices.Clone(spec.RequiredReviewers), slices.Clone(spec.RequiredChecks)
	}
	if strings.TrimSpace(snap.HeadSHA) == "" {
		return false, "missing_head_sha", slices.Clone(spec.RequiredReviewers), slices.Clone(spec.RequiredChecks)
	}
	cond := &model.ReflexConditionSpec{
		Kind:              model.ReflexConditionPRReady,
		Repo:              strings.TrimSpace(spec.Repo),
		PRNumber:          spec.PRNumber,
		CurrentHeadSHA:    snap.HeadSHA,
		RequiredReviewers: normalizeNonEmptyStrings(spec.RequiredReviewers),
		RequiredChecks:    normalizeNonEmptyStrings(spec.RequiredChecks),
	}
	approvalsAny := make(map[string]any, len(snap.Approvals))
	for k, v := range snap.Approvals {
		approvalsAny[k] = v
	}
	checksAny := make(map[string]any, len(snap.Checks))
	for k, v := range snap.Checks {
		checksAny[k] = v
	}
	ws := &model.ReflexWaitState{
		Repo:           cond.Repo,
		PRNumber:       cond.PRNumber,
		CurrentHeadSHA: snap.HeadSHA,
		Approvals:      make(map[string]string),
		Checks:         make(map[string]string),
	}
	ev := model.ReflexEvent{
		Kind:     "pr.snapshot",
		TargetID: model.CanonicalPRTarget(cond.Repo, cond.PRNumber),
		Data: map[string]any{
			"repo":      cond.Repo,
			"pr_number": cond.PRNumber,
			"head_sha":  snap.HeadSHA,
			"approvals": approvalsAny,
			"checks":    checksAny,
		},
	}
	matched, reason, _, _ := evaluatePRReadyCondition(cond, ev, ws)
	for _, r := range cond.RequiredReviewers {
		if snap.Approvals[r] != "approved" {
			missingReviewers = append(missingReviewers, r)
		}
	}
	for _, c := range cond.RequiredChecks {
		st := snap.Checks[c]
		if st != "passed" && st != "success" {
			missingChecks = append(missingChecks, c)
		}
	}
	return matched, reason, missingReviewers, missingChecks
}

func detectMissingPRFields(ev model.PRTrackingEvent) []string {
	var missing []string
	add := func(f string) {
		if f != "" && !slices.Contains(missing, f) {
			missing = append(missing, f)
		}
	}
	for _, f := range ev.MissingFields {
		add(strings.TrimSpace(f))
	}
	if ev.Incomplete {
		add("incomplete_payload")
	}
	kind := strings.ToLower(strings.TrimSpace(ev.Kind))
	if kind == "pr.reconnected" || kind == "pr.webhook" || kind == "pr.status_changed" {
		add("snapshot")
	}
	if strings.TrimSpace(ev.HeadSHA) == "" {
		add("head_sha")
	}
	switch kind {
	case "pr.review":
		if len(ev.Approvals) == 0 {
			if strings.TrimSpace(ev.Reviewer) == "" {
				add("reviewer")
			}
			if strings.TrimSpace(ev.ReviewState) == "" {
				add("review_state")
			}
		}
	case "pr.check":
		if len(ev.Checks) == 0 {
			if strings.TrimSpace(ev.CheckName) == "" {
				add("check_name")
			}
			if strings.TrimSpace(ev.CheckStatus) == "" {
				add("check_status")
			}
		}
	}
	return missing
}

func prTrackingEventToReflexEvent(rec model.PRTrackingRecord, ev model.PRTrackingEvent, now time.Time) model.ReflexEvent {
	repo := firstNonEmpty(ev.Repo, rec.Repo)
	prNum := ev.PRNumber
	if prNum <= 0 {
		prNum = rec.PRNumber
	}
	ts := ev.Timestamp
	if ts.IsZero() {
		ts = now
	}
	data := map[string]any{
		"repo":         repo,
		"pr_number":    prNum,
		"evidence_url": firstNonEmpty(ev.EvidenceURL, bestPREvidenceURL(rec, firstNonEmpty(ev.HeadSHA, rec.CurrentHeadSHA))),
	}
	if sha := strings.TrimSpace(ev.HeadSHA); sha != "" {
		data["head_sha"] = sha
	}
	if ev.CommitSeq > 0 {
		data["commit_seq"] = ev.CommitSeq
	}
	if rev := strings.TrimSpace(ev.Reviewer); rev != "" {
		data["reviewer"] = rev
	}
	if st := normalizePRReviewState(ev.ReviewState); st != "" {
		data["review_state"] = st
	}
	if c := strings.TrimSpace(ev.Comment); c != "" {
		data["comment"] = c
	}
	if cn := strings.TrimSpace(ev.CheckName); cn != "" {
		data["check_name"] = cn
	}
	if cs := normalizePRCheckStatus(ev.CheckStatus); cs != "" {
		data["check_status"] = cs
	}
	if len(ev.Approvals) > 0 {
		m := make(map[string]any, len(ev.Approvals))
		for k, v := range ev.Approvals {
			m[k] = normalizePRReviewState(v)
		}
		data["approvals"] = m
	}
	if len(ev.Checks) > 0 {
		m := make(map[string]any, len(ev.Checks))
		for k, v := range ev.Checks {
			m[k] = normalizePRCheckStatus(v)
		}
		data["checks"] = m
	}

	return model.ReflexEvent{
		EventID:            ev.EventID,
		Revision:           ev.Revision,
		Kind:               strings.TrimSpace(ev.Kind),
		Workspace:          rec.Workspace,
		TargetID:           model.CanonicalPRTarget(repo, prNum),
		Timestamp:          ts.UTC(),
		Data:               data,
		RemoteDisconnected: ev.RemoteDisconnected,
		MissingFields:      slices.Clone(ev.MissingFields),
		Ambiguous:          ev.Ambiguous,
		AmbiguousReason:    ev.AmbiguousReason,
	}
}

func (e *Engine) isPRHeadSHANotified(rule model.ReflexRule, rec model.PRTrackingRecord, headSHA string) bool {
	headSHA = strings.TrimSpace(headSHA)
	if headSHA == "" {
		return false
	}
	if slices.Contains(rec.NotifiedHeadSHAs, headSHA) {
		return true
	}
	if rule.WaitState != nil && strings.TrimSpace(rule.WaitState.MatchedHeadSHA) == headSHA {
		return true
	}
	if e.store != nil {
		bKey := fmt.Sprintf("pr_ready:%s#%d@%s", rec.Repo, rec.PRNumber, headSHA)
		runKey := storage.ReflexRuleEventRunID(rule.ID, bKey)
		if runs, err := e.store.ListReflexRuleRuns(rule.ID); err == nil {
			for _, r := range runs {
				if r.ID == runKey && r.Status == model.ReflexRuleRunSucceeded {
					return true
				}
			}
		}
	}
	return false
}

func currentTrackedSHA(rule model.ReflexRule, rec model.PRTrackingRecord) string {
	if rule.WaitState != nil && strings.TrimSpace(rule.WaitState.CurrentHeadSHA) != "" {
		return strings.TrimSpace(rule.WaitState.CurrentHeadSHA)
	}
	if strings.TrimSpace(rec.CurrentHeadSHA) != "" {
		return strings.TrimSpace(rec.CurrentHeadSHA)
	}
	if rule.Condition != nil {
		return strings.TrimSpace(rule.Condition.CurrentHeadSHA)
	}
	return ""
}

func bestPREvidenceURL(rec model.PRTrackingRecord, sha string) string {
	if s := strings.TrimSpace(sha); s != "" {
		if url := model.DefaultPREvidenceURL(rec.Repo, rec.PRNumber, s); url != "" {
			return url
		}
	}
	return firstNonEmpty(rec.LatestCommitEvidenceURL, rec.DirectEvidenceURL, model.DefaultPREvidenceURL(rec.Repo, rec.PRNumber, ""))
}

func decodeCapabilityInvokeResult(data any) (model.CapabilityInvokeResult, bool) {
	if data == nil {
		return model.CapabilityInvokeResult{}, false
	}
	switch v := data.(type) {
	case model.CapabilityInvokeResult:
		return v, true
	case *model.CapabilityInvokeResult:
		if v == nil {
			return model.CapabilityInvokeResult{}, false
		}
		return *v, true
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return model.CapabilityInvokeResult{}, false
		}
		var out model.CapabilityInvokeResult
		if err := json.Unmarshal(raw, &out); err != nil {
			return model.CapabilityInvokeResult{}, false
		}
		return out, true
	}
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}

func cloneAnyMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
