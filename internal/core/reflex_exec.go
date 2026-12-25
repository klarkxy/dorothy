package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

// ErrMissingPage marks an incomplete paginated read when an upstream page is unavailable (V2-75).
var ErrMissingPage = errors.New("core: missing page")

// ErrWriteReceiptLost simulates or signals a lost acknowledgement after a mutating step
// has been dispatched, leaving it pending_verification until checked on reconnect (V2-74).
var ErrWriteReceiptLost = errors.New("core: write receipt lost after dispatch")

// MissingPageError reports a missing page number and reason during paginated reads.
type MissingPageError struct {
	Page   int
	Reason string
}

func (e *MissingPageError) Error() string {
	if strings.TrimSpace(e.Reason) != "" {
		return fmt.Sprintf("missing page %d: %s", e.Page, e.Reason)
	}
	return fmt.Sprintf("missing page %d", e.Page)
}

func (e *MissingPageError) Unwrap() error {
	return ErrMissingPage
}

// TaskPageQuery defines parameters passed to a pluggable read-only TaskListSource.
// P2-11 uses deterministic mock/in-memory task datasets; P2-16 (#18) and P2-20 (#22)
// can plug real task storage into this exact interface and re-run V2-72..V2-76.
type TaskPageQuery struct {
	Workspace string
	Status    string
	Cursor    string
	Page      int
	PageSize  int
}

// TaskPageResult is one page returned by a TaskListSource.
type TaskPageResult struct {
	Items      []model.ManagedTask
	Page       int
	PageSize   int
	NextCursor string
	Total      int
	HasMore    bool
}

// TaskListSource abstracts paginated read-only task listing so P2-11 can test
// 1,000-record PTC grouping and fault injection cleanly while staying ready for
// P2-16/P2-20 real task storage integration.
type TaskListSource interface {
	ListTaskPage(ctx context.Context, q TaskPageQuery) (TaskPageResult, error)
}

// TaskGetter is an optional extension of TaskListSource allowing task.get to read
// individual task details from the same backing store.
type TaskGetter interface {
	GetTask(ctx context.Context, id string) (model.ManagedTask, bool, error)
}

// ReflexWriteVerifier checks whether an unverified write intent actually succeeded
// before retrying or reporting status on reconnect (V2-74).
type ReflexWriteVerifier func(ctx context.Context, caller model.CallerIdentity, intent model.WriteIntentRecord) (verified bool, evidence string, err error)

// ReflexDispatchHook is an optional hook invoked immediately after a mutating step
// executes (used in deterministic fault-injection tests to simulate lost receipts).
type ReflexDispatchHook func(ctx context.Context, step model.ReflexStep, intentKey string) error

// ReflexActionObserver is an optional hook invoked right before ExecuteAction runs
// (used in tests to verify bounded read parallelism, barriers, or mid-batch revocation).
type ReflexActionObserver func(ctx context.Context, caller model.CallerIdentity, req model.ActionInvokeRequest) error

// SetTaskListSource replaces the Engine's paginated task read source at runtime.
func (e *Engine) SetTaskListSource(src TaskListSource) {
	e.taskMu.Lock()
	e.taskListSource = src
	e.taskMu.Unlock()
}

// SetReflexHooks installs optional verification and fault-injection hooks for temporary reflex runs.
func (e *Engine) SetReflexHooks(verifier ReflexWriteVerifier, afterMutate ReflexDispatchHook) {
	e.reflexMu.Lock()
	e.reflexWriteVerifier = verifier
	e.reflexAfterMutateHook = afterMutate
	e.reflexMu.Unlock()
}

// SetReflexActionObserver installs an optional pre-action observer hook.
func (e *Engine) SetReflexActionObserver(obs ReflexActionObserver) {
	e.reflexMu.Lock()
	e.reflexActionObserver = obs
	e.reflexMu.Unlock()
}

func (e *Engine) getReflexActionObserver() ReflexActionObserver {
	e.reflexMu.Lock()
	obs := e.reflexActionObserver
	e.reflexMu.Unlock()
	return obs
}

func (e *Engine) getReflexHooks() (ReflexWriteVerifier, ReflexDispatchHook) {
	e.reflexMu.Lock()
	v := e.reflexWriteVerifier
	h := e.reflexAfterMutateHook
	e.reflexMu.Unlock()
	return v, h
}

type reflexRequestLock struct {
	mu   sync.Mutex
	refs int
}

func (e *Engine) acquireReflexRequestLock(runKey string) func() {
	e.reflexMu.Lock()
	if e.reflexReqLocks == nil {
		e.reflexReqLocks = make(map[string]*reflexRequestLock)
	}
	entry, ok := e.reflexReqLocks[runKey]
	if !ok {
		entry = &reflexRequestLock{}
		e.reflexReqLocks[runKey] = entry
	}
	entry.refs++
	e.reflexMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		e.reflexMu.Lock()
		entry.refs--
		if entry.refs <= 0 {
			delete(e.reflexReqLocks, runKey)
		}
		e.reflexMu.Unlock()
	}
}

func mapContextOrActionError(err error) *ActionExecError {
	if err == nil {
		return nil
	}
	var execErr *ActionExecError
	if errors.As(err, &execErr) {
		return execErr
	}
	var authErr *AuthError
	if errors.As(err, &authErr) {
		return fromAuthError(authErr)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &ActionExecError{Status: http.StatusGatewayTimeout, Code: "timeout", Message: "step timed out"}
	}
	if errors.Is(err, context.Canceled) {
		return &ActionExecError{Status: http.StatusRequestTimeout, Code: "cancelled", Message: "execution cancelled"}
	}
	return &ActionExecError{Status: http.StatusInternalServerError, Code: "action_error", Message: err.Error()}
}

func optInt64Ptr(v int64) *int64 {
	if v <= 0 {
		return nil
	}
	return &v
}

func optInt64Val(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func (e *Engine) lookupTask(ctx context.Context, id string) (model.ManagedTask, bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return model.ManagedTask{}, false, nil
	}
	e.taskMu.RLock()
	t, exists := e.tasks[id]
	src := e.taskListSource
	e.taskMu.RUnlock()
	if exists {
		return t, true, nil
	}
	if e.store != nil {
		stored, ok, err := e.store.GetTask(id)
		if err != nil {
			return model.ManagedTask{}, false, err
		}
		if ok {
			e.syncTaskCache(stored)
			return stored, true, nil
		}
	}
	if getter, ok := src.(TaskGetter); ok && getter != nil {
		return getter.GetTask(ctx, id)
	}
	return model.ManagedTask{}, false, nil
}

func (e *Engine) taskAllowedForCaller(caller model.CallerIdentity, task model.ManagedTask, requestedWorkspace string) bool {
	taskWS := strings.TrimSpace(task.Workspace)
	if reqWS := strings.TrimSpace(requestedWorkspace); reqWS != "" && taskWS != reqWS {
		return false
	}
	switch caller.Kind {
	case model.CallerSegmentAttempt:
		if caller.Scope.Role == model.SegmentRoleTask {
			return caller.Scope.TaskID != "" && task.ID == caller.Scope.TaskID
		}
		if caller.Scope.IsProjectRestricted() {
			return caller.Scope.AllowsProject(taskWS)
		}
	case model.CallerAppView, model.CallerReflexRule:
		if ws := strings.TrimSpace(caller.Workspace); ws != "" && taskWS != ws {
			return false
		}
		if len(caller.AllowedObjects) > 0 && !slices.Contains(caller.AllowedObjects, task.ID) {
			return false
		}
	}
	return true
}

func (e *Engine) executeTaskList(ctx context.Context, caller model.CallerIdentity, in model.TaskListRequest, resultLimit int) (model.TaskListResponse, *ActionExecError) {
	if ctx != nil && ctx.Err() != nil {
		return model.TaskListResponse{}, mapContextOrActionError(ctx.Err())
	}
	page := in.Page
	if page <= 0 {
		if in.Cursor != "" {
			if parsed, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(in.Cursor), "page:")); err == nil && parsed > 0 {
				page = parsed
			}
		}
	}
	if page <= 0 {
		page = 1
	}
	pageSize := in.PageSize
	if pageSize <= 0 {
		pageSize = 50
	}
	if resultLimit > 0 && pageSize > resultLimit {
		pageSize = resultLimit
	}
	reqWS := strings.TrimSpace(in.Workspace)
	statusFilter := strings.TrimSpace(in.Status)

	e.taskMu.RLock()
	src := e.taskListSource
	e.taskMu.RUnlock()

	if src != nil {
		res, err := src.ListTaskPage(ctx, TaskPageQuery{
			Workspace: reqWS,
			Status:    statusFilter,
			Cursor:    strings.TrimSpace(in.Cursor),
			Page:      page,
			PageSize:  pageSize,
		})
		if err != nil {
			var mp *MissingPageError
			if errors.As(err, &mp) {
				return model.TaskListResponse{}, &ActionExecError{
					Status:  http.StatusBadGateway,
					Code:    "missing_page",
					Message: mp.Error(),
				}
			}
			if errors.Is(err, ErrMissingPage) {
				return model.TaskListResponse{}, &ActionExecError{
					Status:  http.StatusBadGateway,
					Code:    "missing_page",
					Message: err.Error(),
				}
			}
			return model.TaskListResponse{}, mapContextOrActionError(err)
		}
		filtered := make([]model.ManagedTask, 0, len(res.Items))
		dropped := 0
		for _, item := range res.Items {
			if statusFilter != "" && !strings.EqualFold(strings.TrimSpace(item.Status), statusFilter) {
				dropped++
				continue
			}
			if !e.taskAllowedForCaller(caller, item, reqWS) {
				dropped++
				continue
			}
			filtered = append(filtered, item)
		}
		total := res.Total
		if dropped > 0 && total >= dropped {
			total = -1
		}
		return model.TaskListResponse{
			Items:      filtered,
			Page:       max(res.Page, page),
			PageSize:   max(res.PageSize, pageSize),
			NextCursor: res.NextCursor,
			Total:      total,
			HasMore:    res.HasMore,
		}, nil
	}

	merged := make(map[string]model.ManagedTask)
	if e.store != nil {
		if stored, err := e.store.ListTasks(reqWS); err == nil {
			for _, t := range stored {
				merged[t.ID] = t
			}
		}
	}
	e.taskMu.RLock()
	for _, t := range e.tasks {
		if _, exists := merged[t.ID]; !exists {
			merged[t.ID] = t
		}
	}
	e.taskMu.RUnlock()

	all := make([]model.ManagedTask, 0, len(merged))
	for _, t := range merged {
		if statusFilter != "" && !strings.EqualFold(strings.TrimSpace(t.Status), statusFilter) {
			continue
		}
		if !e.taskAllowedForCaller(caller, t, reqWS) {
			continue
		}
		all = append(all, t)
	}

	sort.Slice(all, func(i, j int) bool {
		return all[i].ID < all[j].ID
	})

	total := len(all)
	start := (page - 1) * pageSize
	if start >= total {
		return model.TaskListResponse{
			Items:    []model.ManagedTask{},
			Page:     page,
			PageSize: pageSize,
			Total:    total,
			HasMore:  false,
		}, nil
	}
	end := start + pageSize
	if end > total {
		end = total
	}
	items := slices.Clone(all[start:end])
	hasMore := end < total
	nextCursor := ""
	if hasMore {
		nextCursor = fmt.Sprintf("page:%d", page+1)
	}
	return model.TaskListResponse{
		Items:      items,
		Page:       page,
		PageSize:   pageSize,
		NextCursor: nextCursor,
		Total:      total,
		HasMore:    hasMore,
	}, nil
}

// --- Unified Temporary Reflex (Batch & PTC) Planner & Executor ---

type compiledReflexStep struct {
	index    int
	step     model.ReflexStep
	kind     model.ReflexStepKind
	op       model.ActionName
	spec     model.ActionSpec
	mutating bool
	deps     []string
	depIdx   []int
}

type compiledReflexPlan struct {
	mode                 model.ReflexMode
	policy               model.ReflexErrorPolicy
	budget               model.ReflexBudget
	steps                []compiledReflexStep
	indexByID            map[string]int
	consumedByDownstream map[string]bool
	returnStepsSet       map[string]bool
}

func callerScopeKey(caller model.CallerIdentity) string {
	grantScope := strings.TrimSpace(caller.GrantID)
	if caller.Kind == model.CallerReflexRule && strings.TrimSpace(caller.AttemptID) != "" {
		// CallerReflexRule capabilities are minted per execution by IssueReflexGrant
		// with an ephemeral auto-incremented GrantID. When AttemptID carries the
		// durable per-run scope (e.g. "rrun:<run.ID>" or "rrun:<run.ID>:attempt:<N>"),
		// omitting the ephemeral GrantID keeps runKey and explicit write-intent
		// deduplication stable across retries/restarts of the same run while
		// isolating distinct runs of the same rule.
		grantScope = ""
	}
	return strings.Join([]string{
		string(caller.Kind),
		strings.TrimSpace(caller.ID),
		strings.TrimSpace(caller.SegmentID),
		strings.TrimSpace(caller.AttemptID),
		grantScope,
	}, "|")
}

func validateTemporaryReflexPlan(req model.TemporaryReflexRequest) (*compiledReflexPlan, *ActionExecError) {
	if len(req.Steps) == 0 {
		return nil, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "empty_plan",
			Message: "temporary reflex plan must contain at least one step",
		}
	}

	budget, err := model.NormalizeReflexBudget(req.Budget)
	if err != nil {
		return nil, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_budget", Message: err.Error()}
	}
	if len(req.Steps) > budget.MaxSteps {
		return nil, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "budget_exceeded",
			Message: fmt.Sprintf("plan declares %d steps, exceeding max_steps %d", len(req.Steps), budget.MaxSteps),
		}
	}

	policy, err := req.ResolvedErrorPolicy()
	if err != nil {
		return nil, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_policy", Message: err.Error()}
	}

	mode := req.Mode
	if mode == "" {
		mode = model.ReflexModeBatch
	}
	switch mode {
	case model.ReflexModeSingle, model.ReflexModeBatch, model.ReflexModePTC:
	default:
		return nil, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_mode",
			Message: fmt.Sprintf("unsupported temporary reflex mode %q", mode),
		}
	}

	compiled := make([]compiledReflexStep, len(req.Steps))
	indexByID := make(map[string]int, len(req.Steps))
	consumedByDownstream := make(map[string]bool)

	for i, raw := range req.Steps {
		id := strings.TrimSpace(raw.ID)
		if id == "" {
			return nil, &ActionExecError{
				Status:  http.StatusBadRequest,
				Code:    "invalid_step_id",
				Message: fmt.Sprintf("step at index %d requires a non-empty unique id", i),
			}
		}
		if _, dup := indexByID[id]; dup {
			return nil, &ActionExecError{
				Status:  http.StatusBadRequest,
				Code:    "duplicate_step_id",
				Message: fmt.Sprintf("duplicate step id %q", id),
			}
		}
		raw.ID = id
		if strings.TrimSpace(raw.Workspace) == "" && strings.TrimSpace(req.Workspace) != "" {
			raw.Workspace = strings.TrimSpace(req.Workspace)
		}
		indexByID[id] = i

		kind := raw.ResolvedKind()
		switch kind {
		case model.ReflexStepKindAction, model.ReflexStepKindForEach, model.ReflexStepKindTransform:
		default:
			return nil, &ActionExecError{
				Status:  http.StatusBadRequest,
				Code:    "invalid_step_kind",
				Message: fmt.Sprintf("step %q has unsupported kind %q", id, kind),
			}
		}

		op, opErr := raw.ResolvedOp()
		if opErr != nil {
			return nil, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: opErr.Error()}
		}

		var spec model.ActionSpec
		mutating := false
		if kind == model.ReflexStepKindAction || kind == model.ReflexStepKindForEach {
			if op == "" {
				return nil, &ActionExecError{
					Status:  http.StatusBadRequest,
					Code:    "invalid_request",
					Message: fmt.Sprintf("step %q requires a composable action op", id),
				}
			}
			if model.IsForbiddenNestedReflexOp(op) {
				return nil, &ActionExecError{
					Status:  http.StatusBadRequest,
					Code:    "nested_reflex_forbidden",
					Message: fmt.Sprintf("step %q cannot recursively invoke %q inside temporary reflex", id, op),
				}
			}
			foundSpec, ok := model.LookupActionSpec(op)
			if !ok {
				return nil, &ActionExecError{
					Status:  http.StatusBadRequest,
					Code:    "unknown_action",
					Message: fmt.Sprintf("step %q references unknown action %q", id, op),
				}
			}
			if !foundSpec.Composable {
				return nil, &ActionExecError{
					Status:  http.StatusBadRequest,
					Code:    "action_not_composable",
					Message: fmt.Sprintf("step %q action %q is not allowed in Batch/PTC composition", id, op),
				}
			}
			spec = foundSpec
			mutating = spec.Mutating
		} else {
			if op != "" {
				return nil, &ActionExecError{
					Status:  http.StatusBadRequest,
					Code:    "invalid_request",
					Message: fmt.Sprintf("transform step %q must not specify action op %q", id, op),
				}
			}
		}

		if raw.Paginate != nil {
			if kind != model.ReflexStepKindAction || mutating {
				return nil, &ActionExecError{
					Status:  http.StatusBadRequest,
					Code:    "invalid_request",
					Message: fmt.Sprintf("step %q pagination is only supported on read-only action steps", id),
				}
			}
			if raw.Paginate.PageSize < 0 || raw.Paginate.MaxPages < 0 {
				return nil, &ActionExecError{
					Status:  http.StatusBadRequest,
					Code:    "invalid_request",
					Message: fmt.Sprintf("step %q pagination limits must be non-negative", id),
				}
			}
		}

		depsSet := make(map[string]struct{})
		addDep := func(refStepID string) {
			refStepID = strings.TrimSpace(refStepID)
			if refStepID != "" {
				depsSet[refStepID] = struct{}{}
			}
		}

		for _, d := range raw.DependsOn {
			addDep(d)
		}
		if tr := strings.TrimSpace(raw.TargetRef); tr != "" {
			stepRef, _ := splitRefPath(tr)
			if stepRef == "" {
				return nil, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_ref", Message: fmt.Sprintf("step %q has invalid target_ref %q", id, tr)}
			}
			addDep(stepRef)
		}

		if len(raw.Params) > 0 {
			var parsed any
			if err := json.Unmarshal(raw.Params, &parsed); err != nil {
				return nil, &ActionExecError{
					Status:  http.StatusBadRequest,
					Code:    "invalid_json",
					Message: fmt.Sprintf("step %q params invalid json: %v", id, err),
				}
			}
			refs, refErr := collectParamRefs(parsed)
			if refErr != nil {
				return nil, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_ref", Message: fmt.Sprintf("step %q: %v", id, refErr)}
			}
			for _, ref := range refs {
				addDep(ref)
			}
		}

		if kind == model.ReflexStepKindTransform {
			if raw.Transform == nil || strings.TrimSpace(raw.Transform.From) == "" {
				return nil, &ActionExecError{
					Status:  http.StatusBadRequest,
					Code:    "invalid_request",
					Message: fmt.Sprintf("transform step %q requires transform.from", id),
				}
			}
			if err := validateReflexFilter(raw.Transform.Filter); err != nil {
				return nil, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_filter", Message: fmt.Sprintf("step %q: %v", id, err)}
			}
			fromID, _ := splitRefPath(raw.Transform.From)
			addDep(fromID)
			consumedByDownstream[fromID] = true
		}

		if kind == model.ReflexStepKindForEach {
			if raw.ForEach == nil || strings.TrimSpace(raw.ForEach.From) == "" {
				return nil, &ActionExecError{
					Status:  http.StatusBadRequest,
					Code:    "invalid_request",
					Message: fmt.Sprintf("foreach step %q requires foreach.from", id),
				}
			}
			if raw.ForEach.MaxItems < 0 {
				return nil, &ActionExecError{
					Status:  http.StatusBadRequest,
					Code:    "invalid_request",
					Message: fmt.Sprintf("foreach step %q max_items must be non-negative", id),
				}
			}
			if err := validateReflexFilter(raw.ForEach.Filter); err != nil {
				return nil, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_filter", Message: fmt.Sprintf("step %q: %v", id, err)}
			}
			fromID, _ := splitRefPath(raw.ForEach.From)
			addDep(fromID)
			consumedByDownstream[fromID] = true
		}

		deps := make([]string, 0, len(depsSet))
		for d := range depsSet {
			deps = append(deps, d)
		}
		sort.Strings(deps)

		compiled[i] = compiledReflexStep{
			index:    i,
			step:     raw,
			kind:     kind,
			op:       op,
			spec:     spec,
			mutating: mutating,
			deps:     deps,
		}
	}

	// Validate all referenced step IDs exist and check for cycles before forward-ref checks
	// so mutual references (a -> b -> a) are always reported clearly as cyclic_dependency (V2-73).
	for i := range compiled {
		for _, depID := range compiled[i].deps {
			if depID == compiled[i].step.ID {
				return nil, &ActionExecError{
					Status:  http.StatusBadRequest,
					Code:    "cyclic_dependency",
					Message: fmt.Sprintf("step %q cannot depend on itself", depID),
				}
			}
			depIdx, ok := indexByID[depID]
			if !ok {
				return nil, &ActionExecError{
					Status:  http.StatusBadRequest,
					Code:    "unknown_step_ref",
					Message: fmt.Sprintf("step %q references unknown step %q", compiled[i].step.ID, depID),
				}
			}
			compiled[i].depIdx = append(compiled[i].depIdx, depIdx)
		}
	}

	// 3-color DFS cycle detection across the entire plan.
	const (
		colorUnvisited = 0
		colorVisiting  = 1
		colorVisited   = 2
	)
	colors := make([]int, len(compiled))
	var dfs func(int) *ActionExecError
	dfs = func(u int) *ActionExecError {
		colors[u] = colorVisiting
		for _, dep := range compiled[u].depIdx {
			if colors[dep] == colorVisiting {
				return &ActionExecError{
					Status:  http.StatusBadRequest,
					Code:    "cyclic_dependency",
					Message: fmt.Sprintf("cyclic dependency detected involving steps %q and %q", compiled[u].step.ID, compiled[dep].step.ID),
				}
			}
			if colors[dep] == colorUnvisited {
				if err := dfs(dep); err != nil {
					return err
				}
			}
		}
		colors[u] = colorVisited
		return nil
	}
	for i := range compiled {
		if colors[i] == colorUnvisited {
			if err := dfs(i); err != nil {
				return nil, err
			}
		}
	}

	// Enforce declaration order: steps may only depend on earlier steps so write barriers
	// and submission-order causality can never be violated (V2-73).
	for i := range compiled {
		for _, dep := range compiled[i].depIdx {
			if dep >= i {
				return nil, &ActionExecError{
					Status:  http.StatusBadRequest,
					Code:    "forward_step_ref",
					Message: fmt.Sprintf("step %q cannot reference later step %q", compiled[i].step.ID, compiled[dep].step.ID),
				}
			}
		}
	}

	retSet := make(map[string]bool, len(req.ReturnSteps))
	for _, id := range req.ReturnSteps {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			if _, ok := indexByID[trimmed]; !ok {
				return nil, &ActionExecError{
					Status:  http.StatusBadRequest,
					Code:    "unknown_step_ref",
					Message: fmt.Sprintf("return_steps references unknown step %q", trimmed),
				}
			}
			retSet[trimmed] = true
		}
	}

	return &compiledReflexPlan{
		mode:                 mode,
		policy:               policy,
		budget:               budget,
		steps:                compiled,
		indexByID:            indexByID,
		consumedByDownstream: consumedByDownstream,
		returnStepsSet:       retSet,
	}, nil
}

func validateReflexFilter(f *model.ReflexFilter) error {
	if f == nil {
		return nil
	}
	if strings.TrimSpace(f.Field) == "" {
		return errors.New("filter.field is required")
	}
	if !model.ValidReflexFilterOp(f.Op) {
		return fmt.Errorf("unsupported filter.op %q", f.Op)
	}
	return nil
}

func splitRefPath(ref string) (stepID string, fieldPath []string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", nil
	}
	parts := strings.Split(ref, ".")
	stepID = strings.TrimSpace(parts[0])
	if len(parts) > 1 {
		for _, p := range parts[1:] {
			if trimmed := strings.TrimSpace(p); trimmed != "" {
				fieldPath = append(fieldPath, trimmed)
			}
		}
	}
	return stepID, fieldPath
}

func collectParamRefs(v any) ([]string, error) {
	var refs []string
	var walk func(any) error
	walk = func(node any) error {
		switch x := node.(type) {
		case map[string]any:
			if len(x) == 1 {
				if rawRef, ok := x["$ref"]; ok {
					refStr, isStr := rawRef.(string)
					if !isStr || strings.TrimSpace(refStr) == "" {
						return errors.New("$ref must be a non-empty string")
					}
					stepID, _ := splitRefPath(refStr)
					if stepID == "" {
						return fmt.Errorf("invalid $ref %q", refStr)
					}
					refs = append(refs, stepID)
					return nil
				}
			}
			for _, val := range x {
				if err := walk(val); err != nil {
					return err
				}
			}
		case []any:
			for _, item := range x {
				if err := walk(item); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(v); err != nil {
		return nil, err
	}
	return refs, nil
}

func computeReflexPayloadHash(req model.TemporaryReflexRequest, plan *compiledReflexPlan) string {
	type canonicalStep struct {
		ID              string                     `json:"id"`
		Kind            model.ReflexStepKind       `json:"kind"`
		Op              model.ActionName           `json:"op,omitempty"`
		TargetID        string                     `json:"target_id,omitempty"`
		TargetRef       string                     `json:"target_ref,omitempty"`
		Workspace       string                     `json:"workspace,omitempty"`
		ExpectedVersion int64                      `json:"expected_version,omitempty"`
		IdempotencyKey  string                     `json:"idempotency_key,omitempty"`
		DependsOn       []string                   `json:"depends_on,omitempty"`
		Params          any                        `json:"params,omitempty"`
		Paginate        *model.ReflexPagination    `json:"paginate,omitempty"`
		Transform       *model.ReflexTransformSpec `json:"transform,omitempty"`
		ForEach         *model.ReflexForEachSpec   `json:"foreach,omitempty"`
		ExposeResult    *bool                      `json:"expose_result,omitempty"`
	}
	steps := make([]canonicalStep, len(plan.steps))
	for i, cs := range plan.steps {
		var p any
		if len(cs.step.Params) > 0 {
			_ = json.Unmarshal(cs.step.Params, &p)
		}
		deps := slices.Clone(cs.step.DependsOn)
		sort.Strings(deps)
		steps[i] = canonicalStep{
			ID:              cs.step.ID,
			Kind:            cs.kind,
			Op:              cs.op,
			TargetID:        strings.TrimSpace(cs.step.TargetID),
			TargetRef:       strings.TrimSpace(cs.step.TargetRef),
			Workspace:       strings.TrimSpace(cs.step.Workspace),
			ExpectedVersion: cs.step.ExpectedVersion,
			IdempotencyKey:  strings.TrimSpace(cs.step.IdempotencyKey),
			DependsOn:       deps,
			Params:          p,
			Paginate:        cs.step.Paginate,
			Transform:       cs.step.Transform,
			ForEach:         cs.step.ForEach,
			ExposeResult:    cs.step.ExposeResult,
		}
	}
	ret := slices.Clone(req.ReturnSteps)
	sort.Strings(ret)
	envelope := struct {
		Mode        model.ReflexMode        `json:"mode"`
		Policy      model.ReflexErrorPolicy `json:"policy"`
		DryRun      bool                    `json:"dry_run"`
		Workspace   string                  `json:"workspace,omitempty"`
		Budget      model.ReflexBudget      `json:"budget"`
		ReturnSteps []string                `json:"return_steps,omitempty"`
		Steps       []canonicalStep         `json:"steps"`
	}{
		Mode:        plan.mode,
		Policy:      plan.policy,
		DryRun:      req.DryRun,
		Workspace:   strings.TrimSpace(req.Workspace),
		Budget:      plan.budget,
		ReturnSteps: ret,
		Steps:       steps,
	}
	raw, _ := json.Marshal(envelope)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type reflexBudgetTracker struct {
	budget model.ReflexBudget

	stepsExecuted  atomic.Int64
	recordsScanned atomic.Int64
	exceeded       atomic.Bool

	mu         sync.Mutex
	stopReason string
}

func newReflexBudgetTracker(budget model.ReflexBudget) *reflexBudgetTracker {
	return &reflexBudgetTracker{budget: budget}
}

func (b *reflexBudgetTracker) consumeStep() bool {
	for {
		cur := b.stepsExecuted.Load()
		if int(cur) >= b.budget.MaxExpandedSteps {
			b.markExceeded("max_expanded_steps_exceeded")
			return false
		}
		if b.stepsExecuted.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

func (b *reflexBudgetTracker) consumeRecords(n int) (allowed int, ok bool) {
	if n <= 0 {
		return 0, true
	}
	for {
		cur := b.recordsScanned.Load()
		rem := b.budget.MaxRecords - int(cur)
		if rem <= 0 {
			b.markExceeded("max_records_exceeded")
			return 0, false
		}
		take := n
		exceeded := false
		if take > rem {
			take = rem
			exceeded = true
		}
		if b.recordsScanned.CompareAndSwap(cur, cur+int64(take)) {
			if exceeded {
				b.markExceeded("max_records_exceeded")
				return take, false
			}
			return take, true
		}
	}
}

func (b *reflexBudgetTracker) markExceeded(reason string) {
	b.exceeded.Store(true)
	b.setStopReason(reason)
}

func (b *reflexBudgetTracker) setStopReason(reason string) {
	if strings.TrimSpace(reason) == "" {
		return
	}
	b.mu.Lock()
	if b.stopReason == "" {
		b.stopReason = reason
	}
	b.mu.Unlock()
}

func (b *reflexBudgetTracker) getStopReason() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stopReason
}

// ExecuteTemporaryReflex is the unified execution engine for single actions, Batch,
// and PTC temporary reflexes. It enforces static DAG/whitelist/budget pre-validation,
// write-barrier staging with bounded parallel reads, per-step live auth re-verification,
// idempotency keys, write-intent verification on reconnect, data-vs-instruction
// separation, and ephemeral resource release with zero persistent scheduling rights
// (D135-D140, V2-72..V2-76).
func (e *Engine) ExecuteTemporaryReflex(ctx context.Context, caller model.CallerIdentity, req model.TemporaryReflexRequest) (model.TemporaryReflexResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.TemporaryReflexResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	// Re-verify caller validity before doing anything.
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return model.TemporaryReflexResult{}, fromAuthError(authErr)
	}
	for _, st := range req.Steps {
		if spoofErr := e.auth.VerifyIdentityClaims(caller, st.ClaimedCaller, st.ClaimedSegment); spoofErr != nil {
			return model.TemporaryReflexResult{}, fromAuthError(spoofErr)
		}
	}

	// Static validation runs BEFORE any side effect or ledger write (V2-73).
	plan, valErr := validateTemporaryReflexPlan(req)
	if valErr != nil {
		return model.TemporaryReflexResult{}, valErr
	}

	reqID := strings.TrimSpace(req.RequestID)
	scopeKey := callerScopeKey(caller)
	payloadHash := computeReflexPayloadHash(req, plan)

	if reqID != "" && !req.DryRun {
		runKey := scopeKey + "|" + reqID
		unlock := e.acquireReflexRequestLock(runKey)
		defer unlock()

		existing, found, err := e.store.GetReflexRun(runKey)
		if err != nil {
			return model.TemporaryReflexResult{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
		if found {
			if existing.PayloadHash != payloadHash {
				return model.TemporaryReflexResult{}, &ActionExecError{
					Status:  http.StatusConflict,
					Code:    "idempotency_conflict",
					Message: fmt.Sprintf("request_id %q was already used with a different payload", reqID),
				}
			}
			reconciled := e.reconcileReflexRunRecord(ctx, caller, existing)
			reconciled.Result.Replayed = true
			return reconciled.Result, nil
		}
	}

	startedAt := e.now().UTC()
	runID := fmt.Sprintf("run-%04d", e.reflexRunSeq.Add(1))

	// Dry-run validates plan + per-step permissions with ZERO side effects and ZERO events.
	if req.DryRun {
		return e.executeTemporaryReflexDryRun(ctx, caller, reqID, runID, plan, startedAt), nil
	}

	receipts := make([]model.ReflexStepReceipt, len(plan.steps))
	var receiptMu sync.RWMutex

	// Ephemeral in-Core intermediate storage wiped unconditionally on return (V2-75, V2-76).
	var ephMu sync.RWMutex
	ephemeralData := make(map[string]any, len(plan.steps))
	defer func() {
		ephMu.Lock()
		clear(ephemeralData)
		ephMu.Unlock()
	}()

	setEphemeral := func(stepID string, val any) {
		ephMu.Lock()
		ephemeralData[stepID] = val
		ephMu.Unlock()
	}
	getEphemeral := func(stepID string) (any, bool) {
		ephMu.RLock()
		v, ok := ephemeralData[stepID]
		ephMu.RUnlock()
		return v, ok
	}

	tracker := newReflexBudgetTracker(plan.budget)
	runCtx, runCancel := context.WithTimeout(ctx, time.Duration(plan.budget.TimeoutMs)*time.Millisecond)
	defer runCancel()

	var halted atomic.Bool
	var revoked atomic.Bool
	var haltReasonMu sync.Mutex
	haltReason := ""
	setHalt := func(reason string, isRevoked bool) {
		if isRevoked {
			revoked.Store(true)
		}
		halted.Store(true)
		haltReasonMu.Lock()
		if haltReason == "" {
			haltReason = reason
		}
		haltReasonMu.Unlock()
	}
	getHaltReason := func() string {
		haltReasonMu.Lock()
		defer haltReasonMu.Unlock()
		return haltReason
	}

	shouldExposeData := func(cs compiledReflexStep) bool {
		if cs.step.ExposeResult != nil {
			return *cs.step.ExposeResult
		}
		if len(plan.returnStepsSet) > 0 {
			return plan.returnStepsSet[cs.step.ID]
		}
		// Intermediate steps consumed by downstream transforms/foreach stay ephemeral
		// inside Core in PTC mode (or whenever paginated) so raw records never flood
		// model context (V2-75, V2-76).
		if plan.consumedByDownstream[cs.step.ID] && (plan.mode == model.ReflexModePTC || cs.step.Paginate != nil) {
			return false
		}
		return true
	}

	// Execute one compiled step (read, transform, foreach, or write).
	runSingleStep := func(cs compiledReflexStep) model.ReflexStepReceipt {
		stepStart := e.now().UTC()
		base := model.ReflexStepReceipt{
			ID:       cs.step.ID,
			Index:    cs.index,
			Kind:     cs.kind,
			Op:       cs.op,
			Mutating: cs.mutating,
			Source:   caller.SourceLabel(),
		}

		// Check cancellation / timeout before dispatching.
		if err := runCtx.Err(); err != nil {
			reason := "cancelled"
			if errors.Is(err, context.DeadlineExceeded) {
				reason = "timeout"
			}
			tracker.setStopReason(reason)
			base.Status = model.ReflexStepSkipped
			base.SkipReason = reason
			return base
		}

		// Check if an earlier step already detected caller revocation or halted execution.
		if revoked.Load() {
			base.Status = model.ReflexStepSkipped
			base.SkipReason = getHaltReason()
			if base.SkipReason == "" {
				base.SkipReason = "credential_revoked"
			}
			return base
		}
		if halted.Load() && plan.policy == model.ReflexStopOnError {
			base.Status = model.ReflexStepSkipped
			base.SkipReason = "halted_on_error"
			return base
		}

		// Live re-verification of caller credentials before EVERY step (V2-72, V2-74).
		if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
			setHalt(authErr.Code, true)
			base.Status = model.ReflexStepFailed
			base.ErrorCode = authErr.Code
			base.Error = authErr.Message
			return base
		}

		// Verify all upstream dependencies succeeded cleanly (never silently treat failure as empty).
		receiptMu.RLock()
		for _, depIdx := range cs.depIdx {
			depRec := receipts[depIdx]
			if depRec.Status != model.ReflexStepSucceeded ||
				(depRec.Kind == model.ReflexStepKindForEach && depRec.ErrorCode == "partial_item_failure") {
				receiptMu.RUnlock()
				base.Status = model.ReflexStepSkipped
				base.SkipReason = fmt.Sprintf("dependency_failed:%s", depRec.ID)
				return base
			}
		}
		receiptMu.RUnlock()

		stepCtx, stepCancel := context.WithTimeout(runCtx, time.Duration(plan.budget.StepTimeoutMs)*time.Millisecond)
		defer stepCancel()

		var rec model.ReflexStepReceipt
		switch cs.kind {
		case model.ReflexStepKindTransform:
			rec = e.executeTransformStep(stepCtx, caller, cs, shouldExposeData(cs), &receiptMu, receipts, getEphemeral, setEphemeral, tracker)
		case model.ReflexStepKindForEach:
			rec = e.executeForEachStep(stepCtx, caller, reqID, runID, scopeKey, plan.policy, cs, shouldExposeData(cs), getEphemeral, setEphemeral, tracker, setHalt)
		default:
			if cs.step.Paginate != nil {
				rec = e.executePaginatedActionStep(stepCtx, caller, cs, shouldExposeData(cs), getEphemeral, setEphemeral, tracker, setHalt)
			} else {
				rec = e.executeSingleActionStep(stepCtx, caller, reqID, runID, scopeKey, cs, shouldExposeData(cs), getEphemeral, setEphemeral, tracker, setHalt)
			}
		}
		rec.Index = cs.index
		rec.DurationMs = max(e.now().UTC().Sub(stepStart).Milliseconds(), 0)

		if rec.Status == model.ReflexStepFailed || rec.Status == model.ReflexStepPendingVerification {
			if isRevocationCode(rec.ErrorCode) {
				setHalt(rec.ErrorCode, true)
			} else if plan.policy == model.ReflexStopOnError {
				setHalt(rec.ErrorCode, false)
			}
		}
		return rec
	}

	// Partition steps into sequential stages separated by mutating write barriers (V2-73).
	// Within a read-only stage, independent steps run concurrently up to MaxConcurrency;
	// mutating steps run strictly serially and cannot be overtaken by reads before or after.
	stages := partitionIntoBarrierStages(plan.steps)
	for _, stage := range stages {
		if len(stage) == 1 && stage[0].mutating {
			rec := runSingleStep(stage[0])
			receiptMu.Lock()
			receipts[stage[0].index] = rec
			receiptMu.Unlock()
			continue
		}
		e.executeReadStage(runCtx, stage, plan.budget.MaxConcurrency, &receiptMu, receipts, runSingleStep)
	}

	finishedAt := e.now().UTC()
	status := deriveReflexRunStatus(receipts, runCtx.Err(), tracker.exceeded.Load())

	result := model.TemporaryReflexResult{
		RequestID:   reqID,
		RunID:       runID,
		Mode:        plan.mode,
		Persistent:  false,
		Scheduled:   false,
		DryRun:      false,
		Status:      status,
		ErrorPolicy: plan.policy,
		Source:      caller.SourceLabel(),
		CallerKind:  caller.Kind,
		SegmentID:   caller.SegmentID,
		AttemptID:   caller.AttemptID,
		BudgetUsed: model.ReflexBudgetUsage{
			StepsDeclared:  len(plan.steps),
			StepsExecuted:  int(tracker.stepsExecuted.Load()),
			RecordsScanned: int(tracker.recordsScanned.Load()),
			DurationMs:     max(finishedAt.Sub(startedAt).Milliseconds(), 0),
			BudgetExceeded: tracker.exceeded.Load(),
			StopReason:     tracker.getStopReason(),
		},
		Steps:      receipts,
		StartedAt:  startedAt,
		FinishedAt: finishedAt,
	}

	enforceReflexOutputCap(&result, plan.budget.MaxOutputBytes)

	if reqID != "" {
		runKey := scopeKey + "|" + reqID
		_, _ = e.store.SaveReflexRun(model.TemporaryReflexRunRecord{
			Key:         runKey,
			CallerScope: scopeKey,
			RequestID:   reqID,
			PayloadHash: payloadHash,
			Result:      result,
		})
	}
	e.recordGV06ReflexExecution(caller, req, result)

	return result, nil
}

func (e *Engine) executeTemporaryReflexDryRun(
	ctx context.Context,
	caller model.CallerIdentity,
	reqID string,
	runID string,
	plan *compiledReflexPlan,
	startedAt time.Time,
) model.TemporaryReflexResult {
	receipts := make([]model.ReflexStepReceipt, len(plan.steps))
	hasFailure := false
	for i, cs := range plan.steps {
		rec := model.ReflexStepReceipt{
			ID:       cs.step.ID,
			Index:    i,
			Kind:     cs.kind,
			Op:       cs.op,
			Mutating: cs.mutating,
			Source:   caller.SourceLabel(),
		}
		if cs.kind == model.ReflexStepKindAction || cs.kind == model.ReflexStepKindForEach {
			targetID := strings.TrimSpace(cs.step.TargetID)
			targetWS := strings.TrimSpace(cs.step.Workspace)
			if authErr := e.preAuthorizeReflexStep(ctx, caller, cs.spec, targetWS, targetID, cs.step.ClaimedCaller, cs.step.ClaimedSegment, cs.step.Params); authErr != nil {
				rec.Status = model.ReflexStepFailed
				rec.ErrorCode = authErr.Code
				rec.Error = authErr.Message
				hasFailure = true
				receipts[i] = rec
				continue
			}
			rec.OpRef = formatOpRef(cs.op, targetID)
		}
		rec.Status = model.ReflexStepDryRun
		receipts[i] = rec
	}
	finishedAt := e.now().UTC()
	status := model.ReflexRunDryRun
	if hasFailure {
		status = model.ReflexRunFailed
	}
	return model.TemporaryReflexResult{
		RequestID:   reqID,
		RunID:       runID,
		Mode:        plan.mode,
		Persistent:  false,
		Scheduled:   false,
		DryRun:      true,
		Status:      status,
		ErrorPolicy: plan.policy,
		Source:      caller.SourceLabel(),
		CallerKind:  caller.Kind,
		SegmentID:   caller.SegmentID,
		AttemptID:   caller.AttemptID,
		BudgetUsed: model.ReflexBudgetUsage{
			StepsDeclared: len(plan.steps),
			StepsExecuted: 0,
			DurationMs:    max(finishedAt.Sub(startedAt).Milliseconds(), 0),
		},
		Steps:      receipts,
		StartedAt:  startedAt,
		FinishedAt: finishedAt,
	}
}

func partitionIntoBarrierStages(steps []compiledReflexStep) [][]compiledReflexStep {
	var stages [][]compiledReflexStep
	var curRead []compiledReflexStep
	for _, cs := range steps {
		if cs.mutating {
			if len(curRead) > 0 {
				stages = append(stages, curRead)
				curRead = nil
			}
			stages = append(stages, []compiledReflexStep{cs})
		} else {
			curRead = append(curRead, cs)
		}
	}
	if len(curRead) > 0 {
		stages = append(stages, curRead)
	}
	return stages
}

func (e *Engine) executeReadStage(
	runCtx context.Context,
	stage []compiledReflexStep,
	maxConcurrency int,
	receiptMu *sync.RWMutex,
	receipts []model.ReflexStepReceipt,
	runSingleStep func(compiledReflexStep) model.ReflexStepReceipt,
) {
	if len(stage) == 1 {
		rec := runSingleStep(stage[0])
		receiptMu.Lock()
		receipts[stage[0].index] = rec
		receiptMu.Unlock()
		return
	}

	if maxConcurrency <= 0 {
		maxConcurrency = 1
	}

	stagePosByGlobal := make(map[int]int, len(stage))
	for localIdx, cs := range stage {
		stagePosByGlobal[cs.index] = localIdx
	}

	pendingDeps := make([]int, len(stage))
	dependents := make([][]int, len(stage))
	for localIdx, cs := range stage {
		for _, depGlobal := range cs.depIdx {
			if depLocal, inStage := stagePosByGlobal[depGlobal]; inStage {
				pendingDeps[localIdx]++
				dependents[depLocal] = append(dependents[depLocal], localIdx)
			}
		}
	}

	sem := make(chan struct{}, maxConcurrency)
	doneCh := make(chan int, len(stage))

	launch := func(localIdx int) {
		cs := stage[localIdx]
		go func() {
			defer func() {
				doneCh <- localIdx
			}()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-runCtx.Done():
				// Fall through to runSingleStep so receipt records timeout/cancelled cleanly.
			}
			rec := runSingleStep(cs)
			receiptMu.Lock()
			receipts[cs.index] = rec
			receiptMu.Unlock()
		}()
	}

	for localIdx := range stage {
		if pendingDeps[localIdx] == 0 {
			launch(localIdx)
		}
	}

	finished := 0
	for finished < len(stage) {
		doneLocal := <-doneCh
		finished++
		for _, childLocal := range dependents[doneLocal] {
			pendingDeps[childLocal]--
			if pendingDeps[childLocal] == 0 {
				launch(childLocal)
			}
		}
	}
}

func (e *Engine) executeSingleActionStep(
	ctx context.Context,
	caller model.CallerIdentity,
	reqID string,
	runID string,
	scopeKey string,
	cs compiledReflexStep,
	exposeData bool,
	getEphemeral func(string) (any, bool),
	setEphemeral func(string, any),
	tracker *reflexBudgetTracker,
	setHalt func(string, bool),
) model.ReflexStepReceipt {
	rec := model.ReflexStepReceipt{
		ID:       cs.step.ID,
		Kind:     cs.kind,
		Op:       cs.op,
		Mutating: cs.mutating,
		Source:   caller.SourceLabel(),
	}

	if !tracker.consumeStep() {
		rec.Status = model.ReflexStepFailed
		rec.ErrorCode = "budget_exceeded"
		rec.Error = "max_expanded_steps budget exceeded"
		return rec
	}

	invokeReq, resolveErr := buildInvokeRequest(cs, getEphemeral)
	if resolveErr != nil {
		rec.Status = model.ReflexStepFailed
		rec.ErrorCode = "ref_resolution_failed"
		rec.Error = resolveErr.Error()
		return rec
	}
	rec.OpRef = formatOpRef(cs.op, invokeReq.TargetID)

	if !cs.mutating {
		resp, execErr := e.ExecuteAction(ctx, caller, invokeReq)
		if execErr != nil {
			rec.Status = model.ReflexStepFailed
			rec.ErrorCode = execErr.Code
			rec.Error = execErr.Message
			rec.Retryable = cs.spec.Retry == model.RetryIdempotentRead && execErr.Status >= 500
			if isRevocationCode(execErr.Code) {
				setHalt(execErr.Code, true)
			}
			return rec
		}
		setEphemeral(cs.step.ID, resp.Data)
		cov := coverageFromActionData(resp.Data)
		if cov != nil {
			_, ok := tracker.consumeRecords(cov.ScannedRecords)
			if !ok {
				cov.Complete = false
				cov.Incomplete = true
				cov.Gaps = append(cov.Gaps, "budget_exceeded:max_records")
				rec.Coverage = cov
				rec.Status = model.ReflexStepFailed
				rec.ErrorCode = "budget_exceeded"
				rec.Error = "max_records budget exceeded"
				return rec
			}
			rec.Coverage = cov
		}
		rec.Status = model.ReflexStepSucceeded
		rec.Source = resp.Source
		rec.Changed = resp.Changed
		rec.Effective = resp.Effective
		if exposeData {
			rec.Data = resp.Data
		}
		return rec
	}

	// Mutating step: serialize concurrent callers sharing the same intentKey (even across
	// distinct/empty request_id) and track durable write-intent before dispatch (V2-74).
	intentKey := buildReflexIntentKey(scopeKey, reqID, runID, cs.step.ID, cs.step.IdempotencyKey)
	rec.WriteIntentKey = intentKey

	unlockIntent := e.acquireReflexRequestLock("intent|" + intentKey)
	defer unlockIntent()

	if existing, found, err := e.store.GetWriteIntent(intentKey); err == nil && found {
		if existing.Action != string(cs.op) || existing.TargetID != invokeReq.TargetID {
			rec.Status = model.ReflexStepFailed
			rec.ErrorCode = "idempotency_conflict"
			rec.Error = fmt.Sprintf("idempotency key %q is already bound to %s(%s), cannot reuse for %s(%s)",
				intentKey, existing.Action, existing.TargetID, cs.op, invokeReq.TargetID)
			return rec
		}
		switch existing.Status {
		case model.WorkIntentConfirmed:
			rec.Status = model.ReflexStepSucceeded
			rec.Changed = true
			rec.Retryable = false
			rec.Data = map[string]any{"verified": true, "evidence": existing.Evidence}
			return rec
		case model.WorkIntentDispatchedUnverified:
			if verified, evidence := e.verifyPendingWriteIntent(ctx, caller, existing); verified {
				_ = e.store.ConfirmWriteIntent(intentKey, evidence)
				rec.Status = model.ReflexStepSucceeded
				rec.Changed = true
				rec.Retryable = false
				rec.Data = map[string]any{"verified": true, "evidence": evidence}
				return rec
			}
			rec.Status = model.ReflexStepPendingVerification
			rec.Retryable = false
			rec.ErrorCode = "write_unverified"
			rec.Error = "previous write dispatch is unverified; verify before retry"
			return rec
		}
	}

	// Pre-authorize before recording write intent so unauthorized callers leave zero intents.
	if authErr := e.preAuthorizeReflexStep(ctx, caller, cs.spec, invokeReq.Workspace, invokeReq.TargetID, invokeReq.ClaimedCaller, invokeReq.ClaimedSegment, invokeReq.Params); authErr != nil {
		rec.Status = model.ReflexStepFailed
		rec.ErrorCode = authErr.Code
		rec.Error = authErr.Message
		if isRevocationCode(authErr.Code) {
			setHalt(authErr.Code, true)
		}
		return rec
	}

	// Guard against already-expired step/run timeout before persisting write intent or mutating local state.
	if err := ctx.Err(); err != nil {
		mapped := mapContextOrActionError(err)
		tracker.setStopReason(mapped.Code)
		rec.Status = model.ReflexStepFailed
		rec.ErrorCode = mapped.Code
		rec.Error = mapped.Message
		return rec
	}

	_, intentErr := e.store.BeginWriteIntent(model.WriteIntentRecord{
		Key:             intentKey,
		SegmentID:       caller.SegmentID,
		AttemptID:       caller.AttemptID,
		OpID:            firstNonEmpty(reqID, runID) + ":" + cs.step.ID,
		TargetID:        invokeReq.TargetID,
		Action:          string(cs.op),
		ExpectedVersion: optInt64Val(invokeReq.ExpectedVersion),
		Status:          model.WorkIntentPendingDispatch,
	})
	if intentErr != nil {
		if errors.Is(intentErr, storage.ErrUnverifiedIntentExists) {
			rec.WriteIntentKey = e.resolveBlockingIntentKey(string(cs.op), invokeReq.TargetID, intentKey)
			rec.Status = model.ReflexStepPendingVerification
			rec.Retryable = false
			rec.ErrorCode = "write_unverified"
			rec.Error = "an unverified write intent already exists for this target; verify before retry"
			return rec
		}
		if errors.Is(intentErr, storage.ErrIntentAlreadyConfirmed) {
			if existing, ok, _ := e.store.GetWriteIntent(intentKey); ok {
				if existing.Action != string(cs.op) || existing.TargetID != invokeReq.TargetID {
					rec.Status = model.ReflexStepFailed
					rec.ErrorCode = "idempotency_conflict"
					rec.Error = fmt.Sprintf("idempotency key %q is already confirmed for %s(%s)", intentKey, existing.Action, existing.TargetID)
					return rec
				}
				rec.Status = model.ReflexStepSucceeded
				rec.Changed = true
				rec.Retryable = false
				rec.Data = map[string]any{"verified": true, "evidence": existing.Evidence}
				return rec
			}
		}
		rec.Status = model.ReflexStepFailed
		rec.ErrorCode = "storage_error"
		rec.Error = intentErr.Error()
		return rec
	}

	if err := e.store.MarkWriteIntentDispatched(intentKey); err != nil {
		_ = e.store.AbortReflexWriteIntent(intentKey)
		rec.Status = model.ReflexStepFailed
		rec.ErrorCode = "storage_error"
		rec.Error = err.Error()
		return rec
	}

	// Re-check ctx after bbolt flush so an expired timeout never starts a local mutation.
	if err := ctx.Err(); err != nil {
		mapped := mapContextOrActionError(err)
		_ = e.store.AbortReflexWriteIntent(intentKey)
		tracker.setStopReason(mapped.Code)
		rec.Status = model.ReflexStepFailed
		rec.ErrorCode = mapped.Code
		rec.Error = mapped.Message
		return rec
	}

	resp, execErr := e.ExecuteAction(ctx, caller, invokeReq)
	if execErr != nil {
		// Explicit rejection before or without commit aborts the uncommitted reflex intent cleanly.
		if execErr.Code != "timeout" && execErr.Code != "cancelled" {
			_ = e.store.AbortReflexWriteIntent(intentKey)
			rec.Status = model.ReflexStepFailed
			rec.ErrorCode = execErr.Code
			rec.Error = execErr.Message
			rec.Retryable = cs.spec.Retry == model.RetryIdempotentWrite && execErr.Status >= 500
			if isRevocationCode(execErr.Code) {
				setHalt(execErr.Code, true)
			}
			return rec
		}
		rec.Status = model.ReflexStepPendingVerification
		rec.Retryable = false
		rec.ErrorCode = "write_unverified"
		rec.Error = "write interrupted after dispatch; verify before retry"
		return rec
	}

	// Optional fault-injection hook simulating receipt loss after dispatch (V2-74).
	if _, afterHook := e.getReflexHooks(); afterHook != nil {
		if hookErr := afterHook(ctx, cs.step, intentKey); hookErr != nil {
			if errors.Is(hookErr, ErrWriteReceiptLost) {
				rec.Status = model.ReflexStepPendingVerification
				rec.Retryable = false
				rec.ErrorCode = "write_unverified"
				rec.Error = "write receipt lost after dispatch; verify on reconnect before retry"
				return rec
			}
		}
	}

	evidence := summarizeActionEvidence(cs.op, invokeReq.TargetID, resp.Data)
	_ = e.store.ConfirmWriteIntent(intentKey, evidence)

	setEphemeral(cs.step.ID, resp.Data)
	rec.Status = model.ReflexStepSucceeded
	rec.Source = resp.Source
	rec.Changed = resp.Changed
	rec.Effective = resp.Effective
	if exposeData {
		rec.Data = resp.Data
	}
	return rec
}

func (e *Engine) executePaginatedActionStep(
	ctx context.Context,
	caller model.CallerIdentity,
	cs compiledReflexStep,
	exposeData bool,
	getEphemeral func(string) (any, bool),
	setEphemeral func(string, any),
	tracker *reflexBudgetTracker,
	setHalt func(string, bool),
) model.ReflexStepReceipt {
	rec := model.ReflexStepReceipt{
		ID:       cs.step.ID,
		Kind:     cs.kind,
		Op:       cs.op,
		Mutating: false,
		Source:   caller.SourceLabel(),
		OpRef:    formatOpRef(cs.op, cs.step.TargetID),
	}

	if cs.op != model.ActionTaskList {
		// Fall back to single read if action is not paginated task.list.
		return e.executeSingleActionStep(ctx, caller, "", "", "", cs, exposeData, getEphemeral, setEphemeral, tracker, setHalt)
	}

	baseReq, resolveErr := buildInvokeRequest(cs, getEphemeral)
	if resolveErr != nil {
		rec.Status = model.ReflexStepFailed
		rec.ErrorCode = "ref_resolution_failed"
		rec.Error = resolveErr.Error()
		return rec
	}

	var baseParams model.TaskListRequest
	if len(baseReq.Params) > 0 {
		_ = json.Unmarshal(baseReq.Params, &baseParams)
	}
	if strings.TrimSpace(baseParams.Workspace) == "" {
		baseParams.Workspace = strings.TrimSpace(baseReq.Workspace)
	}

	pageSize := cs.step.Paginate.PageSize
	if pageSize <= 0 {
		pageSize = baseParams.PageSize
	}
	if pageSize <= 0 {
		pageSize = 100
	}
	maxPages := cs.step.Paginate.MaxPages
	if maxPages <= 0 {
		maxPages = 50
	}

	allItems := make([]model.ManagedTask, 0)
	cursor := strings.TrimSpace(cs.step.Paginate.StartCursor)
	page := 1
	if cursor != "" {
		if parsed, err := strconv.Atoi(strings.TrimPrefix(cursor, "page:")); err == nil && parsed > 0 {
			page = parsed
		}
	}
	pagesRead := 0
	pagesAttempted := 0
	totalKnown := -1
	incomplete := false
	var missingPages []int
	var gaps []string

	for pagesAttempted < maxPages {
		if err := ctx.Err(); err != nil {
			incomplete = true
			if errors.Is(err, context.DeadlineExceeded) {
				gaps = append(gaps, "timeout")
				tracker.setStopReason("timeout")
			} else {
				gaps = append(gaps, "cancelled")
				tracker.setStopReason("cancelled")
			}
			break
		}
		if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
			setHalt(authErr.Code, true)
			rec.Status = model.ReflexStepFailed
			rec.ErrorCode = authErr.Code
			rec.Error = authErr.Message
			return rec
		}
		if !tracker.consumeStep() {
			incomplete = true
			gaps = append(gaps, "budget_exceeded:max_expanded_steps")
			break
		}

		pagesAttempted++
		pageParams := baseParams
		pageParams.PageSize = pageSize
		pageParams.Cursor = cursor
		if cursor != "" {
			// Leave Page=0 so executeTaskList honors StartCursor / NextCursor cleanly.
			pageParams.Page = 0
		} else {
			pageParams.Page = page
		}
		rawParams, _ := json.Marshal(pageParams)

		pageReq := baseReq
		pageReq.Params = rawParams

		resp, execErr := e.ExecuteAction(ctx, caller, pageReq)
		if execErr != nil {
			if execErr.Code == "missing_page" {
				incomplete = true
				missingPages = append(missingPages, page)
				gaps = append(gaps, fmt.Sprintf("missing_page:%d", page))
				// Probe next page when total is known or within maxPages to preserve completed range.
				if totalKnown > 0 && page*pageSize < totalKnown {
					page++
					cursor = fmt.Sprintf("page:%d", page)
					continue
				}
				break
			}
			if execErr.Code == "timeout" || execErr.Code == "cancelled" {
				incomplete = true
				gaps = append(gaps, execErr.Code)
				tracker.setStopReason(execErr.Code)
				break
			}
			if isRevocationCode(execErr.Code) {
				setHalt(execErr.Code, true)
			}
			rec.Status = model.ReflexStepFailed
			rec.ErrorCode = execErr.Code
			rec.Error = execErr.Message
			return rec
		}

		pageResp, ok := resp.Data.(model.TaskListResponse)
		if !ok {
			rec.Status = model.ReflexStepFailed
			rec.ErrorCode = "internal_error"
			rec.Error = "unexpected task.list response type"
			return rec
		}
		pagesRead++
		if pageResp.Page > 0 {
			page = pageResp.Page
		}
		if pageResp.Total >= 0 {
			totalKnown = pageResp.Total
		}

		allowed, budgetOK := tracker.consumeRecords(len(pageResp.Items))
		if allowed > 0 {
			allItems = append(allItems, pageResp.Items[:allowed]...)
		}
		if !budgetOK {
			incomplete = true
			gaps = append(gaps, "budget_exceeded:max_records")
			break
		}

		if !pageResp.HasMore {
			break
		}
		page++
		if pagesAttempted >= maxPages {
			incomplete = true
			gaps = append(gaps, "budget_exceeded:max_pages")
			tracker.markExceeded("max_pages_exceeded")
			break
		}
		cursor = pageResp.NextCursor
	}

	cov := &model.ReflexCoverage{
		ScannedRecords: len(allItems),
		PagesRead:      pagesRead,
		TotalKnown:     totalKnown,
		Complete:       !incomplete,
		Incomplete:     incomplete,
		Empty:          !incomplete && len(allItems) == 0,
		MissingPages:   missingPages,
		Gaps:           gaps,
	}

	setEphemeral(cs.step.ID, allItems)
	rec.Coverage = cov
	rec.Status = model.ReflexStepSucceeded
	if exposeData {
		rec.Data = model.TaskListResponse{
			Items:    allItems,
			Page:     1,
			PageSize: pageSize,
			Total:    totalKnown,
			HasMore:  incomplete,
		}
	}
	return rec
}

func (e *Engine) executeTransformStep(
	ctx context.Context,
	caller model.CallerIdentity,
	cs compiledReflexStep,
	exposeData bool,
	receiptMu *sync.RWMutex,
	receipts []model.ReflexStepReceipt,
	getEphemeral func(string) (any, bool),
	setEphemeral func(string, any),
	tracker *reflexBudgetTracker,
) model.ReflexStepReceipt {
	rec := model.ReflexStepReceipt{
		ID:       cs.step.ID,
		Kind:     cs.kind,
		Mutating: false,
		Source:   caller.SourceLabel(),
	}
	if err := ctx.Err(); err != nil {
		rec.Status = model.ReflexStepFailed
		rec.ErrorCode = mapContextOrActionError(err).Code
		rec.Error = err.Error()
		return rec
	}
	if !tracker.consumeStep() {
		rec.Status = model.ReflexStepFailed
		rec.ErrorCode = "budget_exceeded"
		rec.Error = "max_expanded_steps budget exceeded"
		return rec
	}

	spec := cs.step.Transform
	fromID, path := splitRefPath(spec.From)
	rawUpstream, ok := getEphemeral(fromID)
	if !ok {
		rec.Status = model.ReflexStepFailed
		rec.ErrorCode = "missing_upstream_data"
		rec.Error = fmt.Sprintf("upstream step %q produced no data", fromID)
		return rec
	}
	if len(path) > 0 {
		resolved, err := resolvePathInValue(rawUpstream, path)
		if err != nil {
			rec.Status = model.ReflexStepFailed
			rec.ErrorCode = "ref_resolution_failed"
			rec.Error = err.Error()
			return rec
		}
		rawUpstream = resolved
	}

	records := extractRecordsAsMaps(rawUpstream)

	var upstreamCov *model.ReflexCoverage
	receiptMu.RLock()
	for _, r := range receipts {
		if r.ID == fromID && r.Coverage != nil {
			cp := *r.Coverage
			cp.MissingPages = slices.Clone(r.Coverage.MissingPages)
			cp.Gaps = slices.Clone(r.Coverage.Gaps)
			upstreamCov = &cp
			break
		}
	}
	receiptMu.RUnlock()

	incomplete := false
	totalKnown := len(records)
	pagesRead := 0
	var missingPages []int
	var gaps []string
	if upstreamCov != nil {
		incomplete = upstreamCov.Incomplete
		totalKnown = upstreamCov.TotalKnown
		pagesRead = upstreamCov.PagesRead
		missingPages = upstreamCov.MissingPages
		gaps = upstreamCov.Gaps
	}

	matched := make([]map[string]any, 0)
	for _, item := range records {
		if evalReflexFilter(item, spec.Filter) {
			matched = append(matched, item)
		}
	}

	unknownLabel := strings.TrimSpace(spec.UnknownLabel)
	if unknownLabel == "" {
		unknownLabel = "未知"
	}

	groups := make(map[string]int)
	unknownCount := 0
	if groupField := strings.TrimSpace(spec.GroupBy); groupField != "" {
		for _, item := range matched {
			val, exists := lookupFieldString(item, groupField)
			val = strings.TrimSpace(val)
			if !exists || val == "" {
				unknownCount++
				groups[unknownLabel]++
			} else {
				// Pure data key: forged instructions in val remain inert literal map keys (V2-75).
				groups[val]++
			}
		}
	}

	var projected []map[string]any
	if !spec.SummaryOnly && len(spec.SelectFields) > 0 {
		projected = make([]map[string]any, 0, len(matched))
		for _, item := range matched {
			row := make(map[string]any, len(spec.SelectFields))
			for _, f := range spec.SelectFields {
				if v, ok := item[f]; ok {
					row[f] = v
				}
			}
			projected = append(projected, row)
		}
	}

	cov := model.ReflexCoverage{
		ScannedRecords: len(records),
		MatchedRecords: len(matched),
		PagesRead:      pagesRead,
		TotalKnown:     totalKnown,
		Complete:       !incomplete,
		Incomplete:     incomplete,
		Empty:          !incomplete && len(matched) == 0,
		UnknownCount:   unknownCount,
		MissingPages:   missingPages,
		Gaps:           gaps,
	}

	summary := model.ReflexGroupSummary{
		Empty:        cov.Empty,
		Incomplete:   cov.Incomplete,
		TotalMatched: len(matched),
		UnknownCount: unknownCount,
		UnknownLabel: unknownLabel,
		Groups:       groups,
		Items:        projected,
		Coverage:     cov,
	}

	setEphemeral(cs.step.ID, summary)
	rec.Coverage = &cov
	rec.Status = model.ReflexStepSucceeded
	if exposeData {
		rec.Data = summary
	}
	return rec
}

func (e *Engine) executeForEachStep(
	ctx context.Context,
	caller model.CallerIdentity,
	reqID string,
	runID string,
	scopeKey string,
	policy model.ReflexErrorPolicy,
	cs compiledReflexStep,
	exposeData bool,
	getEphemeral func(string) (any, bool),
	setEphemeral func(string, any),
	tracker *reflexBudgetTracker,
	setHalt func(string, bool),
) model.ReflexStepReceipt {
	rec := model.ReflexStepReceipt{
		ID:       cs.step.ID,
		Kind:     cs.kind,
		Op:       cs.op,
		Mutating: cs.mutating,
		Source:   caller.SourceLabel(),
	}

	fe := cs.step.ForEach
	fromID, path := splitRefPath(fe.From)
	rawUpstream, ok := getEphemeral(fromID)
	if !ok {
		rec.Status = model.ReflexStepFailed
		rec.ErrorCode = "missing_upstream_data"
		rec.Error = fmt.Sprintf("upstream step %q produced no data", fromID)
		return rec
	}
	if len(path) > 0 {
		resolved, err := resolvePathInValue(rawUpstream, path)
		if err != nil {
			rec.Status = model.ReflexStepFailed
			rec.ErrorCode = "ref_resolution_failed"
			rec.Error = err.Error()
			return rec
		}
		rawUpstream = resolved
	}

	// Resolve any static $ref expressions in cs.step.Params once from upstream outputs
	// before binding per-item literal fields.
	var baseParamMap map[string]any
	if len(cs.step.Params) > 0 {
		var parsed any
		if err := json.Unmarshal(cs.step.Params, &parsed); err != nil {
			rec.Status = model.ReflexStepFailed
			rec.ErrorCode = "invalid_json"
			rec.Error = err.Error()
			return rec
		}
		substituted, _, err := substituteParamRefs(parsed, getEphemeral)
		if err != nil {
			rec.Status = model.ReflexStepFailed
			rec.ErrorCode = "ref_resolution_failed"
			rec.Error = err.Error()
			return rec
		}
		if m, ok := substituted.(map[string]any); ok {
			baseParamMap = m
		}
	}

	records := extractRecordsAsMaps(rawUpstream)
	matched := make([]map[string]any, 0, len(records))
	for _, item := range records {
		if evalReflexFilter(item, fe.Filter) {
			matched = append(matched, item)
		}
	}

	incomplete := false
	var gaps []string
	if fe.MaxItems > 0 && len(matched) > fe.MaxItems {
		matched = matched[:fe.MaxItems]
		incomplete = true
		gaps = append(gaps, "truncated:max_items")
	}

	results := make([]any, 0, len(matched))
	failedItems := 0
	firstErrCode := ""
	firstErrMsg := ""

	recordItemFail := func(idx int, code, msg string) {
		failedItems++
		incomplete = true
		gaps = append(gaps, fmt.Sprintf("item_failed:%d:%s", idx, code))
		if firstErrCode == "" {
			firstErrCode = code
			firstErrMsg = msg
		}
	}

	makePendingForEach := func(idx int, intentKey, errMsg string) model.ReflexStepReceipt {
		remaining := len(matched) - (idx + 1)
		pendGaps := slices.Clone(gaps)
		pendIncomplete := incomplete
		if remaining > 0 {
			pendIncomplete = true
			pendGaps = append(pendGaps, fmt.Sprintf("undispatched_tail:%d", remaining))
		}
		rec.Coverage = &model.ReflexCoverage{
			ScannedRecords: len(records),
			MatchedRecords: len(results),
			TotalKnown:     len(matched),
			Complete:       false,
			Incomplete:     pendIncomplete,
			Empty:          false,
			Gaps:           pendGaps,
		}
		rec.Status = model.ReflexStepPendingVerification
		rec.WriteIntentKey = intentKey
		rec.Retryable = false
		rec.ErrorCode = "write_unverified"
		rec.Error = errMsg
		return rec
	}

	for idx, item := range matched {
		if err := ctx.Err(); err != nil {
			incomplete = true
			if errors.Is(err, context.DeadlineExceeded) {
				gaps = append(gaps, "timeout")
				tracker.setStopReason("timeout")
			} else {
				gaps = append(gaps, "cancelled")
				tracker.setStopReason("cancelled")
			}
			break
		}
		if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
			setHalt(authErr.Code, true)
			rec.Status = model.ReflexStepFailed
			rec.ErrorCode = authErr.Code
			rec.Error = authErr.Message
			return rec
		}
		// Shared top-level budget tracker: foreach iterations NEVER reset budget (V2-75).
		if !tracker.consumeStep() {
			incomplete = true
			gaps = append(gaps, "budget_exceeded:max_expanded_steps")
			break
		}

		// Strictly static cs.op from plan; item data can only bind literal TargetID/Workspace/Params!
		iterTarget := strings.TrimSpace(cs.step.TargetID)
		if fe.TargetField != "" {
			if v, exists := lookupFieldString(item, fe.TargetField); exists {
				iterTarget = strings.TrimSpace(v)
			}
		}
		iterWS := strings.TrimSpace(cs.step.Workspace)
		if fe.WorkspaceField != "" {
			if v, exists := lookupFieldString(item, fe.WorkspaceField); exists {
				iterWS = strings.TrimSpace(v)
			}
		}
		paramMap := make(map[string]any, len(baseParamMap)+len(fe.ParamFields))
		for k, v := range baseParamMap {
			paramMap[k] = v
		}
		for paramKey, itemField := range fe.ParamFields {
			if v, exists := item[itemField]; exists {
				paramMap[paramKey] = v
			}
		}
		var rawParams json.RawMessage
		if len(paramMap) > 0 {
			rawParams, _ = json.Marshal(paramMap)
		}

		iterID := fmt.Sprintf("%s[%d]", cs.step.ID, idx)
		iterReq := model.ActionInvokeRequest{
			ID:              iterID,
			Action:          cs.op,
			TargetID:        iterTarget,
			Workspace:       iterWS,
			ExpectedVersion: optInt64Ptr(cs.step.ExpectedVersion),
			ClaimedCaller:   cs.step.ClaimedCaller,
			ClaimedSegment:  cs.step.ClaimedSegment,
			Params:          rawParams,
		}

		var earlyReturn *model.ReflexStepReceipt
		stopLoop := false

		func() {
			var intentKey string
			if cs.mutating {
				explicitKey := ""
				if baseKey := strings.TrimSpace(cs.step.IdempotencyKey); baseKey != "" {
					// Bind explicit foreach idempotency keys to target identity (when present)
					// so dynamic filtered list retries never suffer slice-index drift.
					if iterTarget != "" {
						explicitKey = fmt.Sprintf("%s:target:%s", baseKey, iterTarget)
					} else {
						explicitKey = fmt.Sprintf("%s[%d]", baseKey, idx)
					}
				}
				intentKey = buildReflexIntentKey(scopeKey, reqID, runID, iterID, explicitKey)

				unlockIntent := e.acquireReflexRequestLock("intent|" + intentKey)
				defer unlockIntent()

				if existing, found, err := e.store.GetWriteIntent(intentKey); err == nil && found {
					if existing.Action != string(cs.op) || existing.TargetID != iterTarget {
						conflictMsg := fmt.Sprintf("idempotency key %q is already bound to %s(%s), cannot reuse for %s(%s)",
							intentKey, existing.Action, existing.TargetID, cs.op, iterTarget)
						recordItemFail(idx, "idempotency_conflict", conflictMsg)
						if policy == model.ReflexStopOnError {
							rec.Status = model.ReflexStepFailed
							rec.ErrorCode = "idempotency_conflict"
							rec.Error = conflictMsg
							earlyReturn = &rec
						}
						return
					}
					switch existing.Status {
					case model.WorkIntentConfirmed:
						results = append(results, map[string]any{"verified": true, "evidence": existing.Evidence})
						rec.Changed = true
						return
					case model.WorkIntentDispatchedUnverified:
						if verified, evidence := e.verifyPendingWriteIntent(ctx, caller, existing); verified {
							_ = e.store.ConfirmWriteIntent(intentKey, evidence)
							results = append(results, map[string]any{"verified": true, "evidence": evidence})
							rec.Changed = true
							return
						}
						pend := makePendingForEach(idx, intentKey, "previous foreach write dispatch is unverified; verify before retry")
						earlyReturn = &pend
						return
					}
				}

				// Pre-authorize before recording durable write intent so denied calls leave zero intents.
				if authErr := e.preAuthorizeReflexStep(ctx, caller, cs.spec, iterWS, iterTarget, iterReq.ClaimedCaller, iterReq.ClaimedSegment, iterReq.Params); authErr != nil {
					if isRevocationCode(authErr.Code) {
						setHalt(authErr.Code, true)
						rec.Status = model.ReflexStepFailed
						rec.ErrorCode = authErr.Code
						rec.Error = authErr.Message
						earlyReturn = &rec
						return
					}
					recordItemFail(idx, authErr.Code, authErr.Message)
					if policy == model.ReflexStopOnError {
						rec.Status = model.ReflexStepFailed
						rec.ErrorCode = authErr.Code
						rec.Error = authErr.Message
						earlyReturn = &rec
					}
					return
				}

				// Guard against expired ctx before recording write intent or mutating local state.
				if err := ctx.Err(); err != nil {
					mapped := mapContextOrActionError(err)
					incomplete = true
					gaps = append(gaps, mapped.Code)
					tracker.setStopReason(mapped.Code)
					stopLoop = true
					return
				}

				if _, iErr := e.store.BeginWriteIntent(model.WriteIntentRecord{
					Key:             intentKey,
					SegmentID:       caller.SegmentID,
					AttemptID:       caller.AttemptID,
					OpID:            firstNonEmpty(reqID, runID) + ":" + iterID,
					TargetID:        iterTarget,
					Action:          string(cs.op),
					ExpectedVersion: optInt64Val(iterReq.ExpectedVersion),
					Status:          model.WorkIntentPendingDispatch,
				}); iErr != nil {
					if errors.Is(iErr, storage.ErrUnverifiedIntentExists) {
						blockKey := e.resolveBlockingIntentKey(string(cs.op), iterTarget, intentKey)
						pend := makePendingForEach(idx, blockKey, "an unverified write intent already exists for foreach target")
						earlyReturn = &pend
						return
					}
					if errors.Is(iErr, storage.ErrIntentAlreadyConfirmed) {
						if existing, ok, _ := e.store.GetWriteIntent(intentKey); ok {
							if existing.Action != string(cs.op) || existing.TargetID != iterTarget {
								conflictMsg := fmt.Sprintf("idempotency key %q is already confirmed for %s(%s)", intentKey, existing.Action, existing.TargetID)
								recordItemFail(idx, "idempotency_conflict", conflictMsg)
								if policy == model.ReflexStopOnError {
									rec.Status = model.ReflexStepFailed
									rec.ErrorCode = "idempotency_conflict"
									rec.Error = conflictMsg
									earlyReturn = &rec
								}
								return
							}
							results = append(results, map[string]any{"verified": true, "evidence": existing.Evidence})
							rec.Changed = true
							return
						}
					}
					rec.Status = model.ReflexStepFailed
					rec.ErrorCode = "storage_error"
					rec.Error = iErr.Error()
					earlyReturn = &rec
					return
				}
				if err := e.store.MarkWriteIntentDispatched(intentKey); err != nil {
					_ = e.store.AbortReflexWriteIntent(intentKey)
					rec.Status = model.ReflexStepFailed
					rec.ErrorCode = "storage_error"
					rec.Error = err.Error()
					earlyReturn = &rec
					return
				}

				// Re-check ctx after bbolt flush so an expired timeout never starts a local mutation.
				if err := ctx.Err(); err != nil {
					mapped := mapContextOrActionError(err)
					_ = e.store.AbortReflexWriteIntent(intentKey)
					incomplete = true
					gaps = append(gaps, mapped.Code)
					tracker.setStopReason(mapped.Code)
					stopLoop = true
					return
				}
			}

			resp, execErr := e.ExecuteAction(ctx, caller, iterReq)
			if execErr != nil {
				if intentKey != "" {
					if execErr.Code == "timeout" || execErr.Code == "cancelled" {
						// Leave intent in dispatched_unverified and surface pending_verification with
						// incomplete tail coverage so reconnect reconciles without dropping tail items.
						pend := makePendingForEach(idx, intentKey, "foreach write interrupted after dispatch; verify before retry")
						earlyReturn = &pend
						return
					}
					_ = e.store.AbortReflexWriteIntent(intentKey)
				}
				if isRevocationCode(execErr.Code) {
					setHalt(execErr.Code, true)
					rec.Status = model.ReflexStepFailed
					rec.ErrorCode = execErr.Code
					rec.Error = execErr.Message
					earlyReturn = &rec
					return
				}
				recordItemFail(idx, execErr.Code, execErr.Message)
				if policy == model.ReflexStopOnError {
					rec.Status = model.ReflexStepFailed
					rec.ErrorCode = execErr.Code
					rec.Error = execErr.Message
					earlyReturn = &rec
				}
				return
			}
			if intentKey != "" {
				if _, afterHook := e.getReflexHooks(); afterHook != nil {
					if hookErr := afterHook(ctx, cs.step, intentKey); errors.Is(hookErr, ErrWriteReceiptLost) {
						pend := makePendingForEach(idx, intentKey, "foreach write receipt lost after dispatch; verify on reconnect before retry")
						earlyReturn = &pend
						return
					}
				}
				_ = e.store.ConfirmWriteIntent(intentKey, summarizeActionEvidence(cs.op, iterTarget, resp.Data))
			} else {
				// Enforce shared MaxRecords budget across read-only foreach iterations (V2-75).
				recCount := 1
				if itemCov := coverageFromActionData(resp.Data); itemCov != nil && itemCov.ScannedRecords > 0 {
					recCount = itemCov.ScannedRecords
				}
				if _, ok := tracker.consumeRecords(recCount); !ok {
					incomplete = true
					gaps = append(gaps, "budget_exceeded:max_records")
					stopLoop = true
					return
				}
			}
			results = append(results, resp.Data)
			if resp.Changed {
				rec.Changed = true
			}
		}()

		if earlyReturn != nil {
			return *earlyReturn
		}
		if stopLoop {
			break
		}
	}

	cov := &model.ReflexCoverage{
		ScannedRecords: len(records),
		MatchedRecords: len(results),
		TotalKnown:     len(matched),
		Complete:       !incomplete,
		Incomplete:     incomplete,
		Empty:          !incomplete && len(results) == 0,
		Gaps:           gaps,
	}
	setEphemeral(cs.step.ID, results)
	rec.Coverage = cov

	switch {
	case len(matched) > 0 && len(results) == 0 && failedItems > 0:
		rec.Status = model.ReflexStepFailed
		rec.ErrorCode = firstErrCode
		rec.Error = firstErrMsg
	case failedItems > 0:
		// Partial item failure under continue_independent: preserve succeeded items in Data,
		// surface partial_item_failure so downstream depends_on steps skip safely and run status
		// reports partial rather than succeeded/incomplete.
		rec.Status = model.ReflexStepSucceeded
		rec.ErrorCode = "partial_item_failure"
		rec.Error = fmt.Sprintf("%d/%d foreach items failed (first: %s)", failedItems, len(matched), firstErrCode)
		if exposeData {
			rec.Data = results
		}
	default:
		rec.Status = model.ReflexStepSucceeded
		if exposeData {
			rec.Data = results
		}
	}
	return rec
}

func buildInvokeRequest(cs compiledReflexStep, getEphemeral func(string) (any, bool)) (model.ActionInvokeRequest, error) {
	targetID := strings.TrimSpace(cs.step.TargetID)
	if tr := strings.TrimSpace(cs.step.TargetRef); tr != "" {
		val, err := resolveRefString(tr, getEphemeral)
		if err != nil {
			return model.ActionInvokeRequest{}, err
		}
		targetID = strings.TrimSpace(scalarToString(val))
		if targetID == "" {
			return model.ActionInvokeRequest{}, fmt.Errorf("target_ref %q resolved to empty string", tr)
		}
	}

	rawParams := cs.step.Params
	if len(rawParams) > 0 {
		var parsed any
		if err := json.Unmarshal(rawParams, &parsed); err != nil {
			return model.ActionInvokeRequest{}, err
		}
		substituted, changed, err := substituteParamRefs(parsed, getEphemeral)
		if err != nil {
			return model.ActionInvokeRequest{}, err
		}
		if changed {
			rawParams, err = json.Marshal(substituted)
			if err != nil {
				return model.ActionInvokeRequest{}, err
			}
		}
	}

	return model.ActionInvokeRequest{
		ID:              cs.step.ID,
		Action:          cs.op,
		TargetID:        targetID,
		Workspace:       strings.TrimSpace(cs.step.Workspace),
		ExpectedVersion: optInt64Ptr(cs.step.ExpectedVersion),
		ClaimedCaller:   cs.step.ClaimedCaller,
		ClaimedSegment:  cs.step.ClaimedSegment,
		Params:          rawParams,
	}, nil
}

func resolveRefString(ref string, getEphemeral func(string) (any, bool)) (any, error) {
	stepID, path := splitRefPath(ref)
	val, ok := getEphemeral(stepID)
	if !ok {
		return nil, fmt.Errorf("upstream step %q has no output for ref %q", stepID, ref)
	}
	return resolvePathInValue(val, path)
}

func substituteParamRefs(node any, getEphemeral func(string) (any, bool)) (any, bool, error) {
	switch x := node.(type) {
	case map[string]any:
		if len(x) == 1 {
			if rawRef, ok := x["$ref"]; ok {
				refStr, isStr := rawRef.(string)
				if !isStr {
					return nil, false, errors.New("$ref must be a string")
				}
				val, err := resolveRefString(refStr, getEphemeral)
				if err != nil {
					return nil, false, err
				}
				return val, true, nil
			}
		}
		changed := false
		out := make(map[string]any, len(x))
		for k, v := range x {
			sub, ch, err := substituteParamRefs(v, getEphemeral)
			if err != nil {
				return nil, false, err
			}
			out[k] = sub
			if ch {
				changed = true
			}
		}
		return out, changed, nil
	case []any:
		changed := false
		out := make([]any, len(x))
		for i, item := range x {
			sub, ch, err := substituteParamRefs(item, getEphemeral)
			if err != nil {
				return nil, false, err
			}
			out[i] = sub
			if ch {
				changed = true
			}
		}
		return out, changed, nil
	default:
		return node, false, nil
	}
}

func resolvePathInValue(val any, path []string) (any, error) {
	if len(path) == 0 {
		return val, nil
	}
	// Normalize via JSON roundtrip so struct JSON tags (e.g. "id", "items", "failure_reason") work uniformly.
	raw, err := json.Marshal(val)
	if err != nil {
		return nil, fmt.Errorf("marshal upstream value: %w", err)
	}
	var cur any
	if err := json.Unmarshal(raw, &cur); err != nil {
		return nil, fmt.Errorf("decode upstream value: %w", err)
	}
	for _, seg := range path {
		switch node := cur.(type) {
		case map[string]any:
			next, ok := node[seg]
			if !ok {
				return nil, fmt.Errorf("field %q not found in upstream object", seg)
			}
			cur = next
		case []any:
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(node) {
				return nil, fmt.Errorf("index %q out of range (len %d)", seg, len(node))
			}
			cur = node[idx]
		default:
			return nil, fmt.Errorf("cannot traverse field %q into %T", seg, cur)
		}
	}
	return cur, nil
}

func extractRecordsAsMaps(val any) []map[string]any {
	if val == nil {
		return nil
	}
	switch v := val.(type) {
	case model.TaskListResponse:
		val = v.Items
	case *model.TaskListResponse:
		if v != nil {
			val = v.Items
		}
	case model.ReflexGroupSummary:
		val = v.Items
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return nil
	}
	var asSlice []map[string]any
	if err := json.Unmarshal(raw, &asSlice); err == nil {
		return asSlice
	}
	var asObj map[string]any
	if err := json.Unmarshal(raw, &asObj); err == nil {
		if items, ok := asObj["items"]; ok {
			return extractRecordsAsMaps(items)
		}
		return []map[string]any{asObj}
	}
	return nil
}

func lookupFieldString(item map[string]any, field string) (string, bool) {
	if item == nil {
		return "", false
	}
	parts := strings.Split(field, ".")
	var cur any = item
	for _, p := range parts {
		m, ok := cur.(map[string]any)
		if !ok {
			return "", false
		}
		next, exists := m[p]
		if !exists || next == nil {
			return "", false
		}
		cur = next
	}
	return scalarToString(cur), true
}

func scalarToString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

func evalReflexFilter(item map[string]any, f *model.ReflexFilter) bool {
	if f == nil {
		return true
	}
	val, exists := lookupFieldString(item, f.Field)
	op := strings.ToLower(strings.TrimSpace(f.Op))
	switch op {
	case "exists":
		return exists && strings.TrimSpace(val) != ""
	case "missing":
		return !exists || strings.TrimSpace(val) == ""
	case "eq":
		return exists && val == f.Value
	case "neq":
		return !exists || val != f.Value
	case "in":
		return exists && slices.Contains(f.Values, val)
	case "contains":
		return exists && strings.Contains(val, f.Value)
	case "gte":
		return exists && compareOrdered(val, f.Value) >= 0
	case "lte":
		return exists && compareOrdered(val, f.Value) <= 0
	default:
		return false
	}
}

func compareOrdered(a, b string) int {
	ta, eaT := time.Parse(time.RFC3339Nano, strings.TrimSpace(a))
	tb, ebT := time.Parse(time.RFC3339Nano, strings.TrimSpace(b))
	if eaT == nil && ebT == nil {
		switch {
		case ta.Before(tb):
			return -1
		case ta.After(tb):
			return 1
		default:
			return 0
		}
	}
	fa, ea := strconv.ParseFloat(strings.TrimSpace(a), 64)
	fb, eb := strconv.ParseFloat(strings.TrimSpace(b), 64)
	if ea == nil && eb == nil {
		switch {
		case fa < fb:
			return -1
		case fa > fb:
			return 1
		default:
			return 0
		}
	}
	return strings.Compare(a, b)
}

func buildReflexIntentKey(scopeKey, reqID, runID, stepID, explicitKey string) string {
	if trimmed := strings.TrimSpace(explicitKey); trimmed != "" {
		return "reflex:" + scopeKey + ":idem:" + trimmed
	}
	base := firstNonEmpty(reqID, runID)
	return fmt.Sprintf("reflex:%s:%s:%s", scopeKey, base, stepID)
}

func formatOpRef(op model.ActionName, targetID string) string {
	if strings.TrimSpace(targetID) == "" {
		return string(op)
	}
	return string(op) + ":" + strings.TrimSpace(targetID)
}

func summarizeActionEvidence(op model.ActionName, targetID string, data any) string {
	var parts []string
	parts = append(parts, "action="+string(op))
	if strings.TrimSpace(targetID) != "" {
		parts = append(parts, "target="+strings.TrimSpace(targetID))
	}
	if data != nil {
		switch v := data.(type) {
		case model.ManagedTask:
			parts = append(parts, fmt.Sprintf("status=%s,version=%d", v.Status, v.Version))
		case model.Reminder:
			parts = append(parts, fmt.Sprintf("id=%s,status=%s", v.ID, v.Status))
		case model.Agreement:
			parts = append(parts, fmt.Sprintf("id=%s,active=%t", v.ID, v.Active))
		case model.Cognition:
			parts = append(parts, fmt.Sprintf("id=%s,version=%d", v.ID, v.Version))
		case model.ConfigView:
			parts = append(parts, fmt.Sprintf("theme=%s,font_size=%d", v.Theme, v.FontSize))
		}
	}
	return strings.Join(parts, ";")
}

func isRevocationCode(code string) bool {
	switch code {
	case "segment_sealed", "attempt_revoked", "attempt_unknown", "credential_revoked", "credential_unknown", "unauthorized":
		return true
	default:
		return false
	}
}

func coverageFromActionData(data any) *model.ReflexCoverage {
	if data == nil {
		return nil
	}
	switch v := data.(type) {
	case model.TaskListResponse:
		return &model.ReflexCoverage{
			ScannedRecords: len(v.Items),
			PagesRead:      1,
			TotalKnown:     v.Total,
			Complete:       !v.HasMore,
			Incomplete:     v.HasMore,
			Empty:          !v.HasMore && len(v.Items) == 0,
		}
	default:
		rv := reflect.ValueOf(data)
		if rv.Kind() == reflect.Slice {
			n := rv.Len()
			return &model.ReflexCoverage{
				ScannedRecords: n,
				TotalKnown:     n,
				Complete:       true,
				Empty:          n == 0,
			}
		}
	}
	return nil
}

func deriveReflexRunStatus(receipts []model.ReflexStepReceipt, ctxErr error, budgetExceeded bool) model.ReflexRunStatus {
	var succeeded, failed, partialFailed, skipped, pending, incomplete int
	for _, r := range receipts {
		switch r.Status {
		case model.ReflexStepSucceeded:
			succeeded++
			if r.Kind == model.ReflexStepKindForEach && r.ErrorCode == "partial_item_failure" {
				partialFailed++
			} else if r.Coverage != nil && r.Coverage.Incomplete {
				incomplete++
			}
		case model.ReflexStepFailed:
			failed++
		case model.ReflexStepSkipped:
			skipped++
		case model.ReflexStepPendingVerification:
			pending++
		}
	}
	if pending > 0 {
		return model.ReflexRunPendingVerification
	}
	if errors.Is(ctxErr, context.Canceled) && succeeded == 0 {
		return model.ReflexRunCancelled
	}
	if budgetExceeded {
		return model.ReflexRunIncomplete
	}
	if failed > 0 && succeeded > 0 {
		return model.ReflexRunPartial
	}
	if partialFailed > 0 {
		return model.ReflexRunPartial
	}
	if incomplete > 0 {
		return model.ReflexRunIncomplete
	}
	if failed > 0 {
		return model.ReflexRunFailed
	}
	if skipped > 0 && succeeded > 0 {
		return model.ReflexRunPartial
	}
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return model.ReflexRunIncomplete
	}
	return model.ReflexRunSucceeded
}

func enforceReflexOutputCap(res *model.TemporaryReflexResult, maxBytes int) {
	raw, err := json.Marshal(res)
	if err != nil {
		return
	}
	res.BudgetUsed.OutputBytes = len(raw)
	if maxBytes <= 0 || len(raw) <= maxBytes {
		return
	}
	// Strip largest step payloads first while keeping statuses, errors, and coverage intact.
	for i := range res.Steps {
		if res.Steps[i].Data != nil {
			res.Steps[i].Data = map[string]any{
				"truncated": true,
				"reason":    "output_bytes_exceeded",
			}
		}
	}
	res.BudgetUsed.BudgetExceeded = true
	if res.BudgetUsed.StopReason == "" {
		res.BudgetUsed.StopReason = "output_bytes_exceeded"
	}
	if res.Status == model.ReflexRunSucceeded {
		res.Status = model.ReflexRunIncomplete
	}
	if trimmed, err := json.Marshal(res); err == nil {
		res.BudgetUsed.OutputBytes = len(trimmed)
	}
}

// GetOrVerifyTemporaryReflexRun retrieves a compact temporary reflex receipt by
// request_id for the authenticated caller, verifying any pending_verification writes
// against the durable intent ledger without replaying the batch (V2-74, V2-76).
func (e *Engine) GetOrVerifyTemporaryReflexRun(ctx context.Context, caller model.CallerIdentity, requestID string) (model.TemporaryReflexResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.TemporaryReflexResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	if authErr := e.auth.ReverifyCaller(caller); authErr != nil {
		return model.TemporaryReflexResult{}, fromAuthError(authErr)
	}
	reqID := strings.TrimSpace(requestID)
	if reqID == "" {
		return model.TemporaryReflexResult{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "request_id is required"}
	}
	runKey := callerScopeKey(caller) + "|" + reqID
	unlock := e.acquireReflexRequestLock(runKey)
	defer unlock()

	rec, found, err := e.store.GetReflexRun(runKey)
	if err != nil {
		return model.TemporaryReflexResult{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
	}
	if !found {
		return model.TemporaryReflexResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: fmt.Sprintf("temporary reflex run %q not found for caller", reqID)}
	}
	reconciled := e.reconcileReflexRunRecord(ctx, caller, rec)
	reconciled.Result.Replayed = true
	return reconciled.Result, nil
}

func (e *Engine) reconcileReflexRunRecord(ctx context.Context, caller model.CallerIdentity, rec model.TemporaryReflexRunRecord) model.TemporaryReflexRunRecord {
	updated := false
	applyVerified := func(st *model.ReflexStepReceipt, evidence string) {
		st.Status = model.ReflexStepSucceeded
		st.Changed = true
		st.ErrorCode = ""
		st.Error = ""
		payload := map[string]any{"verified": true, "evidence": evidence}
		if st.Coverage != nil {
			if st.Coverage.MatchedRecords < st.Coverage.TotalKnown {
				st.Coverage.MatchedRecords++
			}
			if st.Coverage.Incomplete {
				// Preserve incomplete coverage when undispatched tail items remain so
				// deriveReflexRunStatus reports incomplete rather than full succeeded.
				st.Coverage.Complete = false
				payload["incomplete"] = true
				payload["gaps"] = st.Coverage.Gaps
			} else if st.Coverage.MatchedRecords >= st.Coverage.TotalKnown {
				st.Coverage.Complete = true
			}
			st.Coverage.Empty = !st.Coverage.Incomplete && st.Coverage.MatchedRecords == 0
		}
		st.Data = payload
		updated = true
	}

	for i := range rec.Result.Steps {
		st := &rec.Result.Steps[i]
		if st.Status != model.ReflexStepPendingVerification || st.WriteIntentKey == "" {
			continue
		}
		intent, found, err := e.store.GetWriteIntent(st.WriteIntentKey)
		if err != nil || !found {
			continue
		}
		if intent.Status == model.WorkIntentConfirmed {
			applyVerified(st, intent.Evidence)
			continue
		}
		if intent.Status == model.WorkIntentDispatchedUnverified {
			if verified, evidence := e.verifyPendingWriteIntent(ctx, caller, intent); verified {
				_ = e.store.ConfirmWriteIntent(intent.Key, evidence)
				applyVerified(st, evidence)
			}
		}
	}
	if updated {
		rec.Result.Status = deriveReflexRunStatus(rec.Result.Steps, nil, rec.Result.BudgetUsed.BudgetExceeded)
		rec.Result.Persistent = false
		rec.Result.Scheduled = false
		if saved, err := e.store.SaveReflexRun(rec); err == nil {
			return saved
		}
	}
	return rec
}

func (e *Engine) verifyPendingWriteIntent(ctx context.Context, caller model.CallerIdentity, intent model.WriteIntentRecord) (bool, string) {
	verifier, _ := e.getReflexHooks()
	if verifier != nil {
		ok, ev, err := verifier(ctx, caller, intent)
		if err == nil && ok {
			return true, firstNonEmpty(ev, "verified_by_hook")
		}
		return false, ""
	}
	// Built-in local state verification for deterministic in-Core mutations.
	switch model.ActionName(intent.Action) {
	case model.ActionReminderPause:
		if rem, ok, err := e.store.GetReminder(intent.TargetID); err == nil && ok && rem.Status == model.ReminderPaused {
			return true, fmt.Sprintf("reminder %s verified paused", rem.ID)
		}
	case model.ActionReminderResume:
		if rem, ok, err := e.store.GetReminder(intent.TargetID); err == nil && ok && rem.Status == model.ReminderActive {
			return true, fmt.Sprintf("reminder %s verified active", rem.ID)
		}
	case model.ActionReminderDelete:
		if rem, ok, err := e.store.GetReminder(intent.TargetID); err == nil && ok && rem.Status == model.ReminderCancelled {
			return true, fmt.Sprintf("reminder %s verified cancelled", rem.ID)
		}
	case model.ActionTaskComplete:
		if t, ok, err := e.lookupTask(ctx, intent.TargetID); err == nil && ok && t.Status == "completed" {
			return true, fmt.Sprintf("task %s verified completed (v%d)", t.ID, t.Version)
		}
	case model.ActionTaskReport:
		if t, ok, err := e.lookupTask(ctx, intent.TargetID); err == nil && ok && intent.ExpectedVersion > 0 && int64(t.Version) > intent.ExpectedVersion {
			return true, fmt.Sprintf("task %s verified updated (v%d)", t.ID, t.Version)
		}
	case model.ActionAgreementRemove:
		if items, err := e.store.ListAgreements(true); err == nil {
			for _, ag := range items {
				if ag.ID == intent.TargetID && !ag.Active {
					return true, fmt.Sprintf("agreement %s verified inactive", ag.ID)
				}
			}
		}
	case model.ActionCognitionRemove:
		if cog, ok, err := e.store.GetCognition(intent.TargetID); err == nil && ok && !cog.Active {
			return true, fmt.Sprintf("cognition %s verified inactive", cog.ID)
		}
	}
	return false, ""
}

// executeActionStepsViaReflex adapts the legacy ExecuteActionSteps signature to the
// unified temporary reflex runtime so Batch and PTC share one execution path.
func (e *Engine) executeActionStepsViaReflex(
	ctx context.Context,
	caller model.CallerIdentity,
	steps []model.ActionInvokeRequest,
	continueOnError bool,
) []model.ActionStepResult {
	if len(steps) == 0 {
		return []model.ActionStepResult{}
	}
	reflexSteps := make([]model.ReflexStep, len(steps))
	for i, st := range steps {
		id := strings.TrimSpace(st.ID)
		if id == "" {
			id = fmt.Sprintf("step-%d", i+1)
		}
		reflexSteps[i] = model.ReflexStep{
			ID:              id,
			Op:              st.Action,
			TargetID:        st.TargetID,
			Workspace:       st.Workspace,
			ExpectedVersion: optInt64Val(st.ExpectedVersion),
			ClaimedCaller:   st.ClaimedCaller,
			ClaimedSegment:  st.ClaimedSegment,
			Params:          st.Params,
		}
	}
	policy := model.ReflexStopOnError
	if continueOnError {
		policy = model.ReflexContinueIndependent
	}
	res, execErr := e.ExecuteTemporaryReflex(ctx, caller, model.TemporaryReflexRequest{
		Mode:        model.ReflexModeBatch,
		ErrorPolicy: policy,
		Steps:       reflexSteps,
	})
	if execErr != nil {
		out := make([]model.ActionStepResult, len(steps))
		for i, st := range steps {
			out[i] = model.ActionStepResult{
				ID:        st.ID,
				Action:    st.Action,
				OK:        false,
				Status:    string(model.ReflexStepFailed),
				ErrorCode: execErr.Code,
				Error:     execErr.Message,
			}
		}
		return out
	}
	return reflexReceiptsToActionStepResults(res.Steps)
}

func reflexReceiptsToActionStepResults(receipts []model.ReflexStepReceipt) []model.ActionStepResult {
	out := make([]model.ActionStepResult, len(receipts))
	for i, r := range receipts {
		out[i] = model.ActionStepResult{
			ID:             r.ID,
			Action:         r.Op,
			OK:             r.Status == model.ReflexStepSucceeded,
			Skipped:        r.Status == model.ReflexStepSkipped,
			Status:         string(r.Status),
			Source:         r.Source,
			Changed:        r.Changed,
			Data:           r.Data,
			WriteIntentKey: r.WriteIntentKey,
			Retryable:      r.Retryable,
			ErrorCode:      r.ErrorCode,
			Error:          r.Error,
			SkipReason:     r.SkipReason,
		}
	}
	return out
}

// registerReflexRoutes mounts unified Batch/PTC temporary reflex routes and task.list.
func (e *Engine) registerReflexRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/actions/batch", e.withCallerAuth(e.handleIPCBatch))
	mux.HandleFunc("POST /v1/reflex/run", e.withCallerAuth(e.handleIPCReflexRun))
	mux.HandleFunc("GET /v1/reflex/runs/{id}", e.withCallerAuth(e.handleIPCReflexRunGet))
	mux.HandleFunc("GET /v1/tasks", e.withCallerAuth(e.handleIPCTaskList))
}

func (e *Engine) handleIPCBatch(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
	hdrCaller := r.Header.Get("X-Doro-Caller")
	hdrSegment := r.Header.Get("X-Doro-Segment")
	hdrWorkspace := strings.TrimSpace(r.Header.Get("X-Doro-Workspace"))
	if spoofErr := e.auth.VerifyIdentityClaims(caller, hdrCaller, hdrSegment); spoofErr != nil {
		writeIPCError(w, spoofErr.Status, spoofErr.Code, spoofErr.Message)
		return
	}
	raw, rawErr := readRawIPCBody(r, true)
	if rawErr != nil {
		writeIPCError(w, rawErr.Status, rawErr.Code, rawErr.Message)
		return
	}

	req, parseErr := decodeFlexibleReflexRequest(raw, model.ReflexModeBatch)
	if parseErr != nil {
		writeIPCError(w, http.StatusBadRequest, "invalid_json", parseErr.Error())
		return
	}
	for i := range req.Steps {
		if strings.TrimSpace(req.Steps[i].ID) == "" {
			req.Steps[i].ID = fmt.Sprintf("step-%d", i+1)
		}
	}
	propagateReflexHeaders(&req, hdrCaller, hdrSegment, hdrWorkspace)

	res, execErr := e.ExecuteTemporaryReflex(r.Context(), caller, req)
	if execErr != nil {
		writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
		return
	}
	writeIPCJSON(w, http.StatusOK, reflexReceiptsToActionStepResults(res.Steps))
}

func (e *Engine) handleIPCReflexRun(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
	hdrCaller := r.Header.Get("X-Doro-Caller")
	hdrSegment := r.Header.Get("X-Doro-Segment")
	hdrWorkspace := strings.TrimSpace(r.Header.Get("X-Doro-Workspace"))
	if spoofErr := e.auth.VerifyIdentityClaims(caller, hdrCaller, hdrSegment); spoofErr != nil {
		writeIPCError(w, spoofErr.Status, spoofErr.Code, spoofErr.Message)
		return
	}
	raw, rawErr := readRawIPCBody(r, true)
	if rawErr != nil {
		writeIPCError(w, rawErr.Status, rawErr.Code, rawErr.Message)
		return
	}

	req, parseErr := decodeFlexibleReflexRequest(raw, model.ReflexModePTC)
	if parseErr != nil {
		writeIPCError(w, http.StatusBadRequest, "invalid_json", parseErr.Error())
		return
	}
	propagateReflexHeaders(&req, hdrCaller, hdrSegment, hdrWorkspace)

	res, execErr := e.ExecuteTemporaryReflex(r.Context(), caller, req)
	if execErr != nil {
		writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
		return
	}
	writeIPCJSON(w, http.StatusOK, res)
}

func (e *Engine) handleIPCReflexRunGet(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
	hdrCaller := r.Header.Get("X-Doro-Caller")
	hdrSegment := r.Header.Get("X-Doro-Segment")
	if spoofErr := e.auth.VerifyIdentityClaims(caller, hdrCaller, hdrSegment); spoofErr != nil {
		writeIPCError(w, spoofErr.Status, spoofErr.Code, spoofErr.Message)
		return
	}
	res, execErr := e.GetOrVerifyTemporaryReflexRun(r.Context(), caller, r.PathValue("id"))
	if execErr != nil {
		writeIPCError(w, execErr.Status, execErr.Code, execErr.Message)
		return
	}
	writeIPCJSON(w, http.StatusOK, res)
}

func (e *Engine) handleIPCTaskList(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
	q := r.URL.Query()
	page, _ := strconv.Atoi(strings.TrimSpace(q.Get("page")))
	pageSize, _ := strconv.Atoi(strings.TrimSpace(q.Get("page_size")))
	params := model.TaskListRequest{
		Workspace: strings.TrimSpace(q.Get("workspace")),
		Status:    strings.TrimSpace(q.Get("status")),
		Cursor:    strings.TrimSpace(q.Get("cursor")),
		Page:      page,
		PageSize:  pageSize,
	}
	e.invokeHTTPAction(w, r, caller, model.ActionTaskList, "", params, http.StatusOK, true)
}

func decodeFlexibleReflexRequest(raw json.RawMessage, defaultMode model.ReflexMode) (model.TemporaryReflexRequest, error) {
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, "[") {
		var steps []model.ReflexStep
		if err := json.Unmarshal(raw, &steps); err != nil {
			return model.TemporaryReflexRequest{}, fmt.Errorf("parse steps array: %w", err)
		}
		return model.TemporaryReflexRequest{
			Mode:  defaultMode,
			Steps: steps,
		}, nil
	}
	var req model.TemporaryReflexRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return model.TemporaryReflexRequest{}, fmt.Errorf("parse temporary reflex request: %w", err)
	}
	if req.Mode == "" {
		req.Mode = defaultMode
	}
	return req, nil
}

func propagateReflexHeaders(req *model.TemporaryReflexRequest, hdrCaller, hdrSegment, hdrWorkspace string) {
	if strings.TrimSpace(req.Workspace) == "" && hdrWorkspace != "" {
		req.Workspace = hdrWorkspace
	}
	for i := range req.Steps {
		if req.Steps[i].ClaimedCaller == "" {
			req.Steps[i].ClaimedCaller = hdrCaller
		}
		if req.Steps[i].ClaimedSegment == "" {
			req.Steps[i].ClaimedSegment = hdrSegment
		}
		if strings.TrimSpace(req.Steps[i].Workspace) == "" && hdrWorkspace != "" {
			req.Steps[i].Workspace = hdrWorkspace
		}
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (e *Engine) resolveBlockingIntentKey(action, targetID, fallbackKey string) string {
	if existing, found, err := e.store.GetWriteIntent(fallbackKey); err == nil && found && existing.Status == model.WorkIntentDispatchedUnverified {
		return existing.Key
	}
	if blocking, found, err := e.store.HasUnverifiedIntentForTarget(action, targetID); err == nil && found && strings.TrimSpace(blocking.Key) != "" {
		return blocking.Key
	}
	return ""
}

// preAuthorizeReflexStep mirrors ExecuteAction's exact target-scope resolution
// (task.list params.workspace, authoritative task workspace, unbound task guard,
// capability auth context resolution, and reminder.ack trigger -> reminderID mapping)
// so dry-run, single mutating steps, and foreach mutations enforce identical
// authorization before any write intent is recorded.
func (e *Engine) preAuthorizeReflexStep(
	ctx context.Context,
	caller model.CallerIdentity,
	spec model.ActionSpec,
	targetWS string,
	targetID string,
	claimedCaller string,
	claimedSegment string,
	rawParams json.RawMessage,
) *ActionExecError {
	targetWS = strings.TrimSpace(targetWS)
	targetID = strings.TrimSpace(targetID)

	if spec.Name == model.ActionTaskList && len(rawParams) > 0 {
		var listParams model.TaskListRequest
		if err := decodeRawParams(rawParams, &listParams, false); err != nil {
			return err
		}
		if pWS := strings.TrimSpace(listParams.Workspace); pWS != "" {
			if targetWS != "" && targetWS != pWS {
				return &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "workspace_out_of_scope",
					Message: fmt.Sprintf("conflicting workspace %q vs %q", targetWS, pWS),
				}
			}
			targetWS = pWS
		}
	}

	if spec.Object == "task" && targetID != "" {
		t, exists, err := e.lookupTask(ctx, targetID)
		if err != nil {
			return &ActionExecError{Status: http.StatusInternalServerError, Code: "task_lookup_error", Message: err.Error()}
		}
		if exists {
			authWS := strings.TrimSpace(t.Workspace)
			if targetWS != "" && targetWS != authWS {
				return &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "workspace_out_of_scope",
					Message: fmt.Sprintf("task %q belongs to workspace %q, not %q", targetID, authWS, targetWS),
				}
			}
			if authWS == "" && ((caller.Kind == model.CallerSegmentAttempt && caller.Scope.IsProjectRestricted()) ||
				((caller.Kind == model.CallerAppView || caller.Kind == model.CallerReflexRule) && strings.TrimSpace(caller.Workspace) != "")) {
				return &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "workspace_out_of_scope",
					Message: fmt.Sprintf("unbound task %q is outside caller workspace scope", targetID),
				}
			}
			targetWS = authWS
		}
	}

	authTargetID := targetID
	if spec.Object == "app" {
		var capAuthErr *ActionExecError
		authTargetID, targetWS, capAuthErr = e.resolveCapabilityAuthContext(
			caller,
			model.ActionInvokeRequest{
				Action:    spec.Name,
				TargetID:  targetID,
				Workspace: targetWS,
				Params:    rawParams,
			},
			targetID,
			targetWS,
		)
		if capAuthErr != nil {
			return capAuthErr
		}
	}

	if spec.Name == model.ActionReminderAck && targetID != "" &&
		(caller.Kind == model.CallerAppView || caller.Kind == model.CallerReflexRule) &&
		len(caller.AllowedObjects) > 0 && !slices.Contains(caller.AllowedObjects, targetID) {
		if tr, exists, tErr := e.store.GetReminderTrigger(targetID); tErr == nil && exists && slices.Contains(caller.AllowedObjects, tr.ReminderID) {
			authTargetID = tr.ReminderID
		}
	}

	if authErr := e.auth.AuthorizeAction(caller, spec, targetWS, authTargetID, claimedCaller, claimedSegment); authErr != nil {
		return fromAuthError(authErr)
	}
	return nil
}
