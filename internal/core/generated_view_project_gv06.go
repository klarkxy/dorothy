package core

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"dorothy/internal/model"
)

// recordGV06ReflexExecution captures read-only task.list / transform outputs
// from real P2-11 ExecuteTemporaryReflex runs so the current turn can bind a
// DeepUI card via `view.bind` without passing raw query code (D170, GV-06).
func (e *Engine) recordGV06ReflexExecution(
	caller model.CallerIdentity,
	req model.TemporaryReflexRequest,
	result model.TemporaryReflexResult,
) {
	if result.DryRun || strings.TrimSpace(result.RunID) == "" {
		return
	}
	if result.Persistent || result.Scheduled {
		return
	}

	stepSpecByID := make(map[string]model.ReflexStep, len(req.Steps))
	for _, st := range req.Steps {
		id := strings.TrimSpace(st.ID)
		if id != "" {
			stepSpecByID[id] = st
		}
	}
	receiptByID := make(map[string]model.ReflexStepReceipt, len(result.Steps))
	for _, rc := range result.Steps {
		receiptByID[rc.ID] = rc
	}

	// Never allow a run that executed any mutating step to back a read-only binding.
	for _, rc := range result.Steps {
		if rc.Mutating {
			return
		}
	}

	eligibleSteps := make(map[string]gv06VerifiedStepRecord)
	runWS := strings.TrimSpace(req.Workspace)

	for _, rc := range result.Steps {
		if rc.Status != model.ReflexStepSucceeded || rc.Mutating {
			continue
		}
		// Skip intermediate PTC steps whose data was intentionally omitted from receipt.
		if rc.Data == nil && rc.Coverage != nil && rc.Coverage.ScannedRecords > 0 {
			continue
		}
		st, ok := stepSpecByID[rc.ID]
		if !ok {
			continue
		}
		kind := st.ResolvedKind()
		switch kind {
		case model.ReflexStepKindAction:
			op, err := st.ResolvedOp()
			if err != nil || op != model.ActionTaskList {
				continue
			}
			var params model.TaskListRequest
			if len(st.Params) > 0 {
				_ = json.Unmarshal(st.Params, &params)
			}
			stepWS := firstNonEmpty(params.Workspace, st.Workspace, runWS, caller.Workspace)
			items, observedWS, mixedWS := extractGV06StepItems(rc.Data)
			if mixedWS {
				continue
			}
			if observedWS != "" {
				if stepWS != "" && stepWS != observedWS {
					continue
				}
				stepWS = observedWS
			}
			if stepWS == "" {
				continue
			}
			cov := defaultCoverageForItems(rc.Coverage, len(items))
			pageSize := params.PageSize
			maxPages := 0
			if st.Paginate != nil {
				if st.Paginate.PageSize > 0 {
					pageSize = st.Paginate.PageSize
				}
				maxPages = st.Paginate.MaxPages
			}
			eligibleSteps[rc.ID] = gv06VerifiedStepRecord{
				StepID:       rc.ID,
				Op:           model.ActionTaskList,
				Kind:         kind,
				WorkspaceID:  stepWS,
				StatusFilter: strings.TrimSpace(params.Status),
				PageSize:     pageSize,
				MaxPages:     maxPages,
				Budget:       req.Budget,
				Coverage:     cov,
				Items:        items,
				Available:    collectAvailableTaskFields(items, nil),
			}

		case model.ReflexStepKindTransform:
			if st.Transform == nil {
				continue
			}
			upstreamID, _ := splitRefPath(st.Transform.From)
			upSpec, hasUp := stepSpecByID[upstreamID]
			upRec, hasUpRec := receiptByID[upstreamID]
			if !hasUp || !hasUpRec || upRec.Mutating || upRec.Status != model.ReflexStepSucceeded {
				continue
			}
			upOp, err := upSpec.ResolvedOp()
			if err != nil || upOp != model.ActionTaskList {
				continue
			}
			var upParams model.TaskListRequest
			if len(upSpec.Params) > 0 {
				_ = json.Unmarshal(upSpec.Params, &upParams)
			}
			stepWS := firstNonEmpty(upParams.Workspace, upSpec.Workspace, st.Workspace, runWS, caller.Workspace)
			items, observedWS, mixedWS := extractGV06StepItems(rc.Data)
			if mixedWS {
				continue
			}
			if observedWS != "" {
				if stepWS != "" && stepWS != observedWS {
					continue
				}
				stepWS = observedWS
			}
			if stepWS == "" {
				continue
			}
			cov := defaultCoverageForItems(rc.Coverage, len(items))
			if upRec.Coverage != nil && (upRec.Coverage.Incomplete || len(upRec.Coverage.MissingPages) > 0) {
				cov.Incomplete = true
				cov.Complete = false
				if len(cov.MissingPages) == 0 {
					cov.MissingPages = slices.Clone(upRec.Coverage.MissingPages)
				}
				if len(cov.Gaps) == 0 {
					cov.Gaps = slices.Clone(upRec.Coverage.Gaps)
				}
			}
			pageSize := upParams.PageSize
			maxPages := 0
			if upSpec.Paginate != nil {
				if upSpec.Paginate.PageSize > 0 {
					pageSize = upSpec.Paginate.PageSize
				}
				maxPages = upSpec.Paginate.MaxPages
			}
			eligibleSteps[rc.ID] = gv06VerifiedStepRecord{
				StepID:       rc.ID,
				Op:           model.ActionTaskList,
				Kind:         kind,
				WorkspaceID:  stepWS,
				StatusFilter: strings.TrimSpace(upParams.Status),
				GroupBy:      strings.TrimSpace(st.Transform.GroupBy),
				UnknownLabel: strings.TrimSpace(st.Transform.UnknownLabel),
				PageSize:     pageSize,
				MaxPages:     maxPages,
				Budget:       req.Budget,
				Coverage:     cov,
				Items:        items,
				Available:    collectAvailableTaskFields(items, st.Transform.SelectFields),
			}
		}
	}

	if len(eligibleSteps) == 0 {
		return
	}

	observedAt := result.FinishedAt.UTC()
	if observedAt.IsZero() {
		observedAt = e.now().UTC()
	}
	if runWS == "" {
		for _, sr := range eligibleSteps {
			runWS = sr.WorkspaceID
			break
		}
	}

	rec := &gv06VerifiedExecRecord{
		RunID:       result.RunID,
		CallerKind:  caller.Kind,
		CallerID:    strings.TrimSpace(caller.ID),
		CallerScope: callerScopeKey(caller),
		SegmentID:   strings.TrimSpace(caller.SegmentID),
		TurnID:      strings.TrimSpace(caller.AttemptID),
		WorkspaceID: runWS,
		ObservedAt:  observedAt,
		ExpiresAt:   observedAt.Add(model.DefaultGV06BindingTTL),
		Steps:       eligibleSteps,
	}

	mgr := e.ensureGV06()
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	if _, existed := mgr.execs[rec.RunID]; !existed {
		mgr.execOrder = append(mgr.execOrder, rec.RunID)
	}
	mgr.execs[rec.RunID] = rec
	for len(mgr.execOrder) > maxGV06VerifiedExecRecords {
		evictID := mgr.execOrder[0]
		mgr.execOrder = mgr.execOrder[1:]
		delete(mgr.execs, evictID)
	}
}

type projectedTaskResult struct {
	Rows     []map[string]model.ProjectedValue
	Objects  []model.GeneratedViewObjectRef
	Metrics  map[string]model.ProjectedValue
	Coverage model.SnapshotCoverage
}

// projectTaskItemsWithRecipe applies exact workspace, status, and rolling time
// window filtering, preserves task identity (#18), preserves missing/unknown
// fields explicitly as ProjectedNull (never zero), and builds summary metrics.
func projectTaskItemsWithRecipe(
	rawItems []map[string]any,
	baseCov model.ReflexCoverage,
	recipe model.ManagedTaskQueryRecipe,
	now time.Time,
) projectedTaskResult {
	nowUTC := now.UTC()
	var windowStart *time.Time
	var windowEnd *time.Time
	if recipe.WindowDays > 0 {
		ws := nowUTC.Add(-time.Duration(recipe.WindowDays) * 24 * time.Hour)
		we := nowUTC
		windowStart = &ws
		windowEnd = &we
	}

	matched := make([]map[string]any, 0, len(rawItems))
	for _, item := range rawItems {
		itemWS := strings.TrimSpace(scalarToString(item["workspace"]))
		if itemWS == "" {
			itemWS = strings.TrimSpace(scalarToString(item["workspace_id"]))
		}
		if itemWS != recipe.WorkspaceID {
			continue
		}
		if recipe.StatusFilter != "" {
			st := strings.TrimSpace(scalarToString(item["status"]))
			if !strings.EqualFold(st, recipe.StatusFilter) {
				continue
			}
		}
		if windowStart != nil {
			ts, ok := parseTaskTimeField(item, recipe.TimeField)
			if !ok || ts.Before(*windowStart) || ts.After(*windowEnd) {
				continue
			}
		}
		matched = append(matched, item)
	}

	slices.SortStableFunc(matched, func(a, b map[string]any) int {
		return cmp.Compare(scalarToString(a["id"]), scalarToString(b["id"]))
	})

	rows := make([]map[string]model.ProjectedValue, 0, len(matched))
	objects := make([]model.GeneratedViewObjectRef, 0, len(matched))
	groups := make(map[string]int)
	unknownCount := 0
	unknownLabel := recipe.UnknownLabel
	if unknownLabel == "" {
		unknownLabel = "未知"
	}

	for _, item := range matched {
		if recipe.GroupBy != "" {
			val := strings.TrimSpace(scalarToString(item[recipe.GroupBy]))
			if val == "" {
				unknownCount++
				groups[unknownLabel]++
			} else {
				groups[val]++
			}
		}

		row := make(map[string]model.ProjectedValue, len(recipe.AllowedFields))
		for _, field := range recipe.AllowedFields {
			rawVal, exists := item[field]
			if !exists || rawVal == nil {
				row[field] = model.ProjectedNull()
				continue
			}
			if s, isStr := rawVal.(string); isStr && strings.TrimSpace(s) == "" {
				if field == "failure_reason" || field == "waiting_reason" || field == "verification_reason" || field == recipe.GroupBy {
					row[field] = model.ProjectedNull()
					continue
				}
			}
			row[field] = taskFieldToProjectedValue(rawVal)
		}
		rows = append(rows, row)

		taskID := strings.TrimSpace(scalarToString(item["id"]))
		if taskID != "" {
			obj := model.GeneratedViewObjectRef{
				ObjectKind:    "task",
				ObjectID:      taskID,
				WorkspaceID:   recipe.WorkspaceID,
				ObjectVersion: parseInt64Any(item["version"]),
				AttemptID:     strings.TrimSpace(scalarToString(item["active_attempt_id"])),
				AttemptNo:     int(parseInt64Any(item["attempt_count"])),
			}
			objects = append(objects, obj)
		}
	}

	cov := model.CoverageFromReflex(baseCov, recipe.WorkspaceID, recipe.WindowLabel)
	cov.WorkspaceID = recipe.WorkspaceID
	cov.WindowLabel = recipe.WindowLabel
	cov.WindowStart = windowStart
	cov.WindowEnd = windowEnd
	cov.MatchedRecords = len(rows)
	cov.UnknownCount = unknownCount
	if cov.ScannedRecords < len(rawItems) {
		cov.ScannedRecords = len(rawItems)
	}
	if len(cov.MissingPages) > 0 || len(cov.Gaps) > 0 || baseCov.Incomplete {
		cov.Status = model.CoveragePartial
	} else if len(rows) == 0 {
		cov.Status = model.CoverageEmpty
	} else {
		cov.Status = model.CoverageComplete
	}

	metrics := map[string]model.ProjectedValue{
		"total_matched":   model.ProjectedNumber(float64(len(rows)), strconv.Itoa(len(rows))),
		"unknown_count":   model.ProjectedNumber(float64(unknownCount), strconv.Itoa(unknownCount)),
		"scanned_records": model.ProjectedNumber(float64(cov.ScannedRecords), strconv.Itoa(cov.ScannedRecords)),
	}
	for gKey, gCount := range groups {
		metrics["group:"+gKey] = model.ProjectedNumber(float64(gCount), strconv.Itoa(gCount))
	}

	return projectedTaskResult{
		Rows:     rows,
		Objects:  objects,
		Metrics:  metrics,
		Coverage: cov,
	}
}

func buildGV06TemporaryReflexRequest(recipe model.ManagedTaskQueryRecipe, budget model.ReflexBudget) (model.TemporaryReflexRequest, error) {
	norm, err := recipe.NormalizeAndValidate()
	if err != nil {
		return model.TemporaryReflexRequest{}, err
	}
	selectSet := map[string]bool{
		"id":                true,
		"workspace":         true,
		"status":            true,
		"version":           true,
		"active_attempt_id": true,
		"attempt_count":     true,
		"updated_at":        true,
		"created_at":        true,
	}
	for _, f := range norm.AllowedFields {
		selectSet[f] = true
	}
	if norm.GroupBy != "" {
		selectSet[norm.GroupBy] = true
	}
	selectFields := make([]string, 0, len(selectSet))
	for f := range selectSet {
		selectFields = append(selectFields, f)
	}
	slices.Sort(selectFields)

	paramsBytes, err := json.Marshal(model.TaskListRequest{
		Workspace: norm.WorkspaceID,
		Status:    norm.StatusFilter,
		PageSize:  norm.PageSize,
	})
	if err != nil {
		return model.TemporaryReflexRequest{}, err
	}
	exposeSummary := true
	hideRawFetch := false

	return model.TemporaryReflexRequest{
		Mode:        model.ReflexModePTC,
		ErrorPolicy: model.ReflexStopOnError,
		Workspace:   norm.WorkspaceID,
		Budget:      budget,
		ReturnSteps: []string{"summarize_tasks"},
		Steps: []model.ReflexStep{
			{
				ID:           "fetch_tasks",
				Kind:         model.ReflexStepKindAction,
				Op:           model.ActionTaskList,
				Workspace:    norm.WorkspaceID,
				Params:       paramsBytes,
				ExposeResult: &hideRawFetch,
				Paginate: &model.ReflexPagination{
					PageSize: norm.PageSize,
					MaxPages: norm.MaxPages,
				},
			},
			{
				ID:           "summarize_tasks",
				Kind:         model.ReflexStepKindTransform,
				DependsOn:    []string{"fetch_tasks"},
				Workspace:    norm.WorkspaceID,
				ExposeResult: &exposeSummary,
				Transform: &model.ReflexTransformSpec{
					From:         "fetch_tasks",
					GroupBy:      norm.GroupBy,
					UnknownLabel: norm.UnknownLabel,
					SelectFields: selectFields,
					SummaryOnly:  false,
				},
			},
		},
	}, nil
}

func parseTaskTimeField(item map[string]any, field string) (time.Time, bool) {
	if field == "" {
		field = "updated_at"
	}
	raw := strings.TrimSpace(scalarToString(item[field]))
	if raw == "" && field == "updated_at" {
		raw = strings.TrimSpace(scalarToString(item["created_at"]))
	}
	if raw == "" {
		return time.Time{}, false
	}
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return ts.UTC(), true
	}
	if ts, err := time.Parse(time.RFC3339, raw); err == nil {
		return ts.UTC(), true
	}
	return time.Time{}, false
}

func parseInt64Any(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int:
		return int64(x)
	case int64:
		return x
	case json.Number:
		n, _ := x.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n
	default:
		return 0
	}
}

func taskFieldToProjectedValue(v any) model.ProjectedValue {
	switch x := v.(type) {
	case nil:
		return model.ProjectedNull()
	case string:
		return model.ProjectedString(x)
	case bool:
		return model.ProjectedBool(x)
	case float64:
		return model.ProjectedNumber(x, strconv.FormatFloat(x, 'f', -1, 64))
	case int:
		return model.ProjectedNumber(float64(x), strconv.Itoa(x))
	case int64:
		return model.ProjectedNumber(float64(x), strconv.FormatInt(x, 10))
	default:
		return model.ProjectedString(scalarToString(x))
	}
}

func extractGV06StepItems(data any) (items []map[string]any, workspaceID string, mixedWorkspace bool) {
	records := extractRecordsAsMaps(data)
	if len(records) == 0 {
		return nil, "", false
	}
	out := make([]map[string]any, 0, len(records))
	ws := ""
	for _, rec := range records {
		recWS := firstNonEmpty(scalarToString(rec["workspace"]), scalarToString(rec["workspace_id"]))
		if recWS != "" {
			if ws == "" {
				ws = recWS
			} else if ws != recWS {
				return nil, "", true
			}
		}
		out = append(out, rec)
	}
	return out, ws, false
}

func defaultCoverageForItems(cov *model.ReflexCoverage, count int) model.ReflexCoverage {
	if cov != nil {
		cp := *cov
		cp.MissingPages = slices.Clone(cov.MissingPages)
		cp.Gaps = slices.Clone(cov.Gaps)
		return cp
	}
	return model.ReflexCoverage{
		ScannedRecords: count,
		MatchedRecords: count,
		TotalKnown:     count,
		Complete:       true,
		Empty:          count == 0,
	}
}

func collectAvailableTaskFields(items []map[string]any, explicitSelect []string) []string {
	if len(explicitSelect) > 0 {
		seen := make(map[string]bool, len(explicitSelect))
		for _, raw := range explicitSelect {
			f := strings.TrimSpace(raw)
			if model.IsAllowedTaskProjectionField(f) {
				seen[f] = true
			}
		}
		out := make([]string, 0, len(seen))
		for k := range seen {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
	if len(items) == 0 {
		return slices.Clone(model.AllowedTaskProjectionFields)
	}
	seen := make(map[string]bool)
	for _, item := range items {
		for k := range item {
			if model.IsAllowedTaskProjectionField(k) {
				seen[k] = true
			}
		}
	}
	for _, f := range model.AllowedTaskProjectionFields {
		seen[f] = true
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func gv06BlockLocatorKey(wsID, segID, turnID, blockID string) string {
	return strings.Join([]string{
		strings.TrimSpace(wsID),
		strings.TrimSpace(segID),
		strings.TrimSpace(turnID),
		strings.TrimSpace(blockID),
	}, "|")
}

func pruneGV06PendingLocked(mgr *gv06Manager, now time.Time) {
	if len(mgr.pendingByID) <= maxGV06PendingBindings {
		return
	}
	for id, b := range mgr.pendingByID {
		if b == nil || b.Consumed || (!b.ExpiresAt.IsZero() && now.After(b.ExpiresAt)) {
			delete(mgr.pendingByID, id)
			if b != nil && mgr.pendingByKey[b.BlockKey] == b {
				delete(mgr.pendingByKey, b.BlockKey)
			}
		}
	}
}

func containsExternalFence(s string) bool {
	lower := strings.ToLower(s)
	return strings.Contains(lower, "<external-content-") || strings.Contains(lower, "</external-content")
}

func firstNonZeroTime(a, b time.Time) time.Time {
	if !a.IsZero() {
		return a
	}
	return b
}

// --- Action Gateway, HTTP IPC & UI Bridge Wiring ---

func (e *Engine) executeViewBindAction(
	ctx context.Context,
	caller model.CallerIdentity,
	req model.ActionInvokeRequest,
	targetWS string,
) (model.ActionInvokeResponse, *ActionExecError) {
	var in model.ViewBindActionRequest
	if err := decodeRawParams(req.Params, &in, true); err != nil {
		return model.ActionInvokeResponse{}, err
	}
	if strings.TrimSpace(in.WorkspaceID) == "" && strings.TrimSpace(targetWS) != "" {
		in.WorkspaceID = strings.TrimSpace(targetWS)
	}
	res, execErr := e.RequestViewBinding(ctx, caller, in)
	if execErr != nil {
		return model.ActionInvokeResponse{}, execErr
	}
	return model.ActionInvokeResponse{
		ID:     req.ID,
		Action: model.ActionViewBind,
		Source: caller.SourceLabel(),
		Data:   res,
	}, nil
}

func (e *Engine) executeViewRefreshAction(
	ctx context.Context,
	caller model.CallerIdentity,
	req model.ActionInvokeRequest,
	targetID string,
) (model.ActionInvokeResponse, *ActionExecError) {
	var in model.GeneratedViewRefreshRequest
	if len(req.Params) > 0 {
		if err := decodeRawParams(req.Params, &in, false); err != nil {
			return model.ActionInvokeResponse{}, err
		}
	}
	if strings.TrimSpace(in.DefinitionID) == "" {
		in.DefinitionID = strings.TrimSpace(targetID)
	}
	if strings.TrimSpace(in.RequestID) == "" {
		in.RequestID = strings.TrimSpace(req.RequestID)
	}
	if strings.TrimSpace(in.ClientID) == "" {
		in.ClientID = strings.TrimSpace(req.ClientID)
	}
	if in.ExpectedPointerVersion == nil && req.ExpectedVersion != nil {
		v := *req.ExpectedVersion
		in.ExpectedPointerVersion = &v
	}
	res, execErr := e.RefreshGeneratedView(ctx, caller, in)
	if execErr != nil {
		return model.ActionInvokeResponse{}, execErr
	}
	return model.ActionInvokeResponse{
		ID:      req.ID,
		Action:  model.ActionViewRefresh,
		Source:  caller.SourceLabel(),
		Changed: res.Status == model.RefreshStatusVerified,
		Data:    res,
	}, nil
}

// RefreshGeneratedViewBridge satisfies ui.GeneratedViewRefreshBridge cleanly
// without importing internal/core from internal/ui.
func (e *Engine) RefreshGeneratedViewBridge(
	ctx context.Context,
	caller model.CallerIdentity,
	req model.GeneratedViewRefreshRequest,
) (model.GeneratedViewRefreshResponse, error) {
	resp, execErr := e.RefreshGeneratedView(ctx, caller, req)
	if execErr != nil {
		return resp, execErr
	}
	return resp, nil
}

// registerGV06Routes mounts the GV-06 HTTP IPC endpoints on Core's loopback server.
func (e *Engine) registerGV06Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/views/bind", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionViewBind, "", raw, http.StatusCreated, true)
	}))
	mux.HandleFunc("POST /v1/views/{id}/refresh", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, false)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionViewRefresh, r.PathValue("id"), raw, http.StatusOK, true)
	}))
}
