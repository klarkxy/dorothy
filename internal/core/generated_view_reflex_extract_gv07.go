package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

func (e *Engine) extractVerifiedTaskQueryForGV07(
	caller model.CallerIdentity,
	req model.GeneratedViewReflexProposeRequest,
) (gv07ExtractedSource, *ActionExecError) {
	defID := strings.TrimSpace(req.DefinitionID)
	if defID != "" {
		return e.extractVerifiedQueryFromDefinition(caller, defID, strings.TrimSpace(req.ViewerSegmentID), strings.TrimSpace(req.WorkspaceID))
	}
	return e.extractVerifiedQueryFromExecution(caller, strings.TrimSpace(req.SourceExecutionID), strings.TrimSpace(req.ResultStepID), strings.TrimSpace(req.WorkspaceID))
}

func (e *Engine) extractVerifiedQueryFromDefinition(
	caller model.CallerIdentity,
	defID string,
	viewerSegID string,
	requestedWS string,
) (gv07ExtractedSource, *ActionExecError) {
	resolved, rErr := e.store.ResolveActiveGeneratedView(defID)
	if rErr != nil {
		if errors.Is(rErr, storage.ErrNotFound) {
			return gv07ExtractedSource{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: fmt.Sprintf("generated view %q not found", defID)}
		}
		return gv07ExtractedSource{}, translateStorageError(rErr)
	}
	wsID := resolved.SourceKey.WorkspaceID
	if requestedWS != "" && requestedWS != wsID {
		return gv07ExtractedSource{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_mismatch",
			Message: fmt.Sprintf("requested workspace %q does not match view workspace %q", requestedWS, wsID),
		}
	}
	if !e.callerAllowsWorkspace(caller, wsID) {
		return gv07ExtractedSource{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("workspace %q is outside caller scope", wsID),
		}
	}

	effViewerSeg := viewerSegID
	if effViewerSeg == "" {
		effViewerSeg = firstNonEmpty(caller.SegmentID, resolved.SourceKey.SegmentID)
	}
	if err := e.verifyNotRevoked(caller, caller.GrantID, defID, resolved.Snapshot.SnapshotID, "", wsID); err != nil {
		return gv07ExtractedSource{}, &ActionExecError{Status: http.StatusForbidden, Code: "access_revoked", Message: err.Error()}
	}
	for _, obj := range resolved.Snapshot.Objects {
		if err := e.verifyNotRevoked(caller, caller.GrantID, defID, resolved.Snapshot.SnapshotID, obj.ObjectID, wsID); err != nil {
			return gv07ExtractedSource{}, &ActionExecError{Status: http.StatusForbidden, Code: "access_revoked", Message: err.Error()}
		}
	}
	if err := e.verifyCallerWorkspaceAndSegmentReach(caller, effViewerSeg, resolved.SourceKey); err != nil {
		return gv07ExtractedSource{}, &ActionExecError{Status: http.StatusForbidden, Code: "workspace_or_segment_out_of_scope", Message: err.Error()}
	}
	if err := e.verifyCallerAllowedObject(caller, defID, ""); err != nil {
		return gv07ExtractedSource{}, &ActionExecError{Status: http.StatusForbidden, Code: "object_out_of_scope", Message: err.Error()}
	}

	if resolved.Snapshot.Status == model.SnapshotStatusRevoked || !resolved.Snapshot.IsRefreshable() ||
		resolved.Snapshot.Binding == nil || resolved.Snapshot.Binding.ActionName != model.ActionTaskList {
		return gv07ExtractedSource{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "view_query_not_verified",
			Message: "only host-verified read-only task views can be promoted into persistent reflex candidates",
		}
	}

	var recipe model.ManagedTaskQueryRecipe
	hasRecipe := false
	mgr := e.ensureGV06()
	mgr.mu.Lock()
	if track := mgr.views[defID]; track != nil {
		recipe = track.Recipe
		hasRecipe = true
	}
	mgr.mu.Unlock()

	if !hasRecipe {
		// Reconstruct declarative read-only recipe strictly from durable verified
		// SnapshotBindingSpec metadata without EVER inferring StatusFilter from rows
		// or silently defaulting to "failed" on empty/unfiltered historical snapshots.
		b := resolved.Snapshot.Binding
		windowDays := b.WindowDays
		if windowDays <= 0 && resolved.Snapshot.Coverage.WindowStart != nil && resolved.Snapshot.Coverage.WindowEnd != nil {
			days := int(math.Round(resolved.Snapshot.Coverage.WindowEnd.Sub(*resolved.Snapshot.Coverage.WindowStart).Hours() / 24.0))
			if days > 0 && days <= 365 {
				windowDays = days
			}
		}
		fields := slices.Clone(b.AllowedFields)
		if len(fields) == 0 {
			fields = slices.Clone(resolved.Snapshot.ApprovedFields)
		}
		if len(fields) == 0 {
			fields = []string{"id", "status", "failure_reason", "updated_at"}
		}
		recipe = model.ManagedTaskQueryRecipe{
			ActionName:    model.ActionTaskList,
			WorkspaceID:   wsID,
			StatusFilter:  strings.TrimSpace(b.StatusFilter),
			WindowDays:    windowDays,
			WindowLabel:   resolved.Snapshot.Coverage.WindowLabel,
			TimeField:     firstNonEmpty(b.TimeField, "updated_at"),
			GroupBy:       strings.TrimSpace(b.GroupBy),
			UnknownLabel:  firstNonEmpty(b.UnknownLabel, "未知"),
			AllowedFields: fields,
			SourceStepID:  b.ResultStepID,
			SourceRunID:   b.SourceExecutionID,
		}
	}

	normRecipe, recErr := recipe.NormalizeAndValidate()
	if recErr != nil {
		return gv07ExtractedSource{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_recipe", Message: recErr.Error()}
	}
	if normRecipe.WorkspaceID != wsID {
		return gv07ExtractedSource{}, &ActionExecError{Status: http.StatusForbidden, Code: "workspace_mismatch", Message: "recipe workspace does not match view workspace"}
	}

	return gv07ExtractedSource{
		DefinitionID:      defID,
		SourceExecutionID: firstNonEmpty(normRecipe.SourceRunID, resolved.Snapshot.SourceExecutionID),
		ResultStepID:      firstNonEmpty(normRecipe.SourceStepID, resolved.Snapshot.Binding.ResultStepID),
		WorkspaceID:       wsID,
		OriginSegmentID:   resolved.SourceKey.SegmentID,
		Recipe:            normRecipe,
		SourcePinned:      e.isDefinitionPinnedReadOnly(wsID, defID),
	}, nil
}

func (e *Engine) extractVerifiedQueryFromExecution(
	caller model.CallerIdentity,
	execID string,
	stepID string,
	requestedWS string,
) (gv07ExtractedSource, *ActionExecError) {
	now := e.now().UTC()
	mgr := e.ensureGV06()
	mgr.mu.Lock()
	execRec := mgr.execs[execID]
	var stepRec gv06VerifiedStepRecord
	hasStep := false
	if execRec != nil {
		stepRec, hasStep = execRec.Steps[stepID]
	}
	mgr.mu.Unlock()

	if execRec == nil || !hasStep {
		return gv07ExtractedSource{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "execution_not_verified",
			Message: fmt.Sprintf("source execution %q step %q is not a verified read-only task query", execID, stepID),
		}
	}
	if !execRec.ExpiresAt.IsZero() && now.After(execRec.ExpiresAt) {
		return gv07ExtractedSource{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "execution_expired",
			Message: fmt.Sprintf("verified execution %q has expired", execID),
		}
	}
	if !e.callerIsMaster(caller) &&
		(execRec.CallerKind != caller.Kind || execRec.CallerID != strings.TrimSpace(caller.ID) || execRec.CallerScope != callerScopeKey(caller)) {
		return gv07ExtractedSource{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "caller_mismatch",
			Message: "caller does not own the verified query execution",
		}
	}
	wsID := firstNonEmpty(stepRec.WorkspaceID, execRec.WorkspaceID)
	if requestedWS != "" && requestedWS != wsID {
		return gv07ExtractedSource{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_mismatch",
			Message: fmt.Sprintf("requested workspace %q does not match execution workspace %q", requestedWS, wsID),
		}
	}
	if !e.callerAllowsWorkspace(caller, wsID) {
		return gv07ExtractedSource{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("workspace %q is outside caller scope", wsID),
		}
	}
	if stepRec.Op != model.ActionTaskList {
		return gv07ExtractedSource{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "unsupported_query_action",
			Message: fmt.Sprintf("only read-only %q can be promoted in GV-07", model.ActionTaskList),
		}
	}

	fields := slices.Clone(stepRec.Available)
	if len(fields) == 0 {
		fields = []string{"id", "status", "failure_reason", "updated_at"}
	}
	recipe, err := (model.ManagedTaskQueryRecipe{
		ActionName:    model.ActionTaskList,
		WorkspaceID:   wsID,
		StatusFilter:  stepRec.StatusFilter,
		TimeField:     "updated_at",
		GroupBy:       firstNonEmpty(stepRec.GroupBy, "failure_reason"),
		UnknownLabel:  firstNonEmpty(stepRec.UnknownLabel, "未知"),
		AllowedFields: fields,
		PageSize:      stepRec.PageSize,
		MaxPages:      stepRec.MaxPages,
		Budget:        stepRec.Budget,
		SourceStepID:  stepRec.StepID,
		SourceRunID:   execRec.RunID,
	}).NormalizeAndValidate()
	if err != nil {
		return gv07ExtractedSource{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_recipe", Message: err.Error()}
	}

	return gv07ExtractedSource{
		SourceExecutionID: execRec.RunID,
		ResultStepID:      stepRec.StepID,
		WorkspaceID:       wsID,
		OriginSegmentID:   execRec.SegmentID,
		Recipe:            recipe,
		SourcePinned:      false,
	}, nil
}

func buildGV07PersistentPlan(
	recipe model.ManagedTaskQueryRecipe,
	relativeWindow string,
	groupBy string,
	unknownLabel string,
	explicitFilters []model.GeneratedViewReflexFilter,
) (model.TemporaryReflexRequest, error) {
	norm, err := recipe.NormalizeAndValidate()
	if err != nil {
		return model.TemporaryReflexRequest{}, err
	}
	budget, err := model.ClampGV06RefreshBudget(norm.Budget)
	if err != nil {
		return model.TemporaryReflexRequest{}, err
	}

	paramsBytes, err := json.Marshal(model.TaskListRequest{
		Workspace: norm.WorkspaceID,
		Status:    norm.StatusFilter,
		PageSize:  norm.PageSize,
	})
	if err != nil {
		return model.TemporaryReflexRequest{}, err
	}

	selectSet := map[string]bool{
		"id":             true,
		"workspace":      true,
		"status":         true,
		"failure_reason": true,
		"updated_at":     true,
		"created_at":     true,
	}
	if groupBy != "" {
		selectSet[groupBy] = true
	}
	for _, f := range explicitFilters {
		selectSet[strings.TrimSpace(f.Field)] = true
	}
	selectFields := make([]string, 0, len(selectSet))
	for k := range selectSet {
		selectFields = append(selectFields, k)
	}
	slices.Sort(selectFields)

	hide := false
	expose := true
	steps := []model.ReflexStep{
		{
			ID:           "fetch_tasks",
			Kind:         model.ReflexStepKindAction,
			Op:           model.ActionTaskList,
			Workspace:    norm.WorkspaceID,
			Params:       paramsBytes,
			ExposeResult: &hide,
			Paginate: &model.ReflexPagination{
				PageSize: norm.PageSize,
				MaxPages: norm.MaxPages,
			},
		},
	}

	prevStep := "fetch_tasks"
	if strings.TrimSpace(relativeWindow) != "" {
		timeField := firstNonEmpty(norm.TimeField, "updated_at")
		steps = append(steps, model.ReflexStep{
			ID:           "filter_window",
			Kind:         model.ReflexStepKindTransform,
			DependsOn:    []string{prevStep},
			Workspace:    norm.WorkspaceID,
			ExposeResult: &hide,
			Transform: &model.ReflexTransformSpec{
				From: prevStep,
				Filter: &model.ReflexFilter{
					Field: timeField,
					Op:    "gte",
					Value: "{{window_start}}",
				},
				SelectFields: selectFields,
				SummaryOnly:  false,
			},
		})
		prevStep = "filter_window"
	}

	var finalFilter *model.ReflexFilter
	if len(explicitFilters) > 0 {
		for i := 0; i < len(explicitFilters)-1; i++ {
			f := explicitFilters[i].ToReflexFilter()
			stepID := fmt.Sprintf("filter_explicit_%d", i+1)
			steps = append(steps, model.ReflexStep{
				ID:           stepID,
				Kind:         model.ReflexStepKindTransform,
				DependsOn:    []string{prevStep},
				Workspace:    norm.WorkspaceID,
				ExposeResult: &hide,
				Transform: &model.ReflexTransformSpec{
					From:         prevStep,
					Filter:       &f,
					SelectFields: selectFields,
					SummaryOnly:  false,
				},
			})
			prevStep = stepID
		}
		last := explicitFilters[len(explicitFilters)-1].ToReflexFilter()
		finalFilter = &last
	}

	steps = append(steps, model.ReflexStep{
		ID:           "summarize_tasks",
		Kind:         model.ReflexStepKindTransform,
		DependsOn:    []string{prevStep},
		Workspace:    norm.WorkspaceID,
		ExposeResult: &expose,
		Transform: &model.ReflexTransformSpec{
			From:         prevStep,
			Filter:       finalFilter,
			GroupBy:      groupBy,
			UnknownLabel: firstNonEmpty(unknownLabel, "未知"),
			SummaryOnly:  true,
		},
	})

	return model.TemporaryReflexRequest{
		Mode:        model.ReflexModePTC,
		ErrorPolicy: model.ReflexStopOnError,
		Workspace:   norm.WorkspaceID,
		Budget:      budget,
		ReturnSteps: []string{"summarize_tasks"},
		Steps:       steps,
	}, nil
}

func validateGV07CandidateReadOnlyContract(cand model.ReflexCandidate) *ActionExecError {
	if strings.TrimSpace(cand.Scope.Workspace) == "" {
		return &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_candidate_scope", Message: "candidate must bind an explicit approved workspace"}
	}
	if cand.Notification == nil {
		return &ActionExecError{Status: http.StatusBadRequest, Code: "notification_required", Message: "GV-07 persistent reflex requires a managed master notification spec"}
	}
	if strings.TrimSpace(cand.Notification.EmitEventType) != "" {
		return &ActionExecError{Status: http.StatusForbidden, Code: "event_chaining_forbidden", Message: "GV-07 read-only view reflex cannot emit chained reflex events"}
	}
	if cand.ProposedTrigger.Kind != model.ReflexTriggerSchedule && cand.ProposedTrigger.Kind != model.ReflexTriggerEvent {
		return &ActionExecError{Status: http.StatusBadRequest, Code: "unsupported_trigger", Message: fmt.Sprintf("unsupported trigger kind %q", cand.ProposedTrigger.Kind)}
	}
	actions, hasMutating, err := model.CollectRulePlanActions(cand.Plan)
	if err != nil {
		return &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_reflex_plan", Message: err.Error()}
	}
	if hasMutating {
		return &ActionExecError{Status: http.StatusForbidden, Code: "write_not_permitted", Message: "GV-07 persistent reflex must be strictly read-only (no write actions)"}
	}
	if len(actions) == 0 {
		return &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_reflex_plan", Message: "GV-07 persistent reflex requires a read-only task.list step"}
	}
	for _, act := range actions {
		if act != model.ActionTaskList {
			return &ActionExecError{Status: http.StatusForbidden, Code: "action_out_of_scope", Message: fmt.Sprintf("GV-07 only permits read-only %q, got %q", model.ActionTaskList, act)}
		}
	}
	elig := model.ValidatePersistentReflexSpec(cand.ProposedTrigger, cand.Scope, cand.Plan, cand.Condition, cand.Notification, "", "", true)
	if !elig.Eligible {
		return &ActionExecError{Status: http.StatusBadRequest, Code: "ineligible_persistent_reflex", Message: strings.Join(elig.Reasons, "; ")}
	}
	return nil
}

func buildGV07ReviewDiff(
	cand model.ReflexCandidate,
	digest string,
	src gv07ExtractedSource,
	includedFilters []model.GeneratedViewReflexFilter,
	localDisplayFilters []model.GeneratedViewReflexFilter,
	grantExpiresAt *time.Time,
) model.GeneratedViewReflexReviewDiff {
	excludedLocal := make([]model.GeneratedViewReflexFilter, 0, len(localDisplayFilters))
	for _, lf := range localDisplayFilters {
		isIncluded := false
		for _, inf := range includedFilters {
			if strings.EqualFold(lf.Field, inf.Field) && strings.EqualFold(lf.Op, inf.Op) && lf.Value == inf.Value {
				isIncluded = true
				break
			}
		}
		if !isIncluded {
			excludedLocal = append(excludedLocal, lf)
		}
	}

	trigSummary := describeGV07Trigger(cand.ProposedTrigger)
	exitSummary := describeGV07ExitCondition(cand.ExitCondition)
	winLabel := strings.TrimSpace(cand.Scope.RelativeWindow)
	if strings.HasSuffix(strings.ToLower(winLabel), "d") {
		winLabel = fmt.Sprintf("最近 %s 天（每次触发动态重算）", strings.TrimSuffix(strings.ToLower(winLabel), "d"))
	}

	changes := []string{
		fmt.Sprintf("固定目标项目：%s（只读 task.list，禁止写入）", cand.Scope.Workspace),
		fmt.Sprintf("触发方式：%s", trigSummary),
		fmt.Sprintf("新增受管主人通知（接收者：%s）", firstNonEmpty(cand.Scope.Recipient, "master")),
	}
	if statusF := strings.TrimSpace(src.Recipe.StatusFilter); statusF != "" {
		changes = append(changes, fmt.Sprintf("任务状态筛选：status = %s", statusF))
	} else {
		changes = append(changes, "任务状态范围：全部状态（未限定 status 筛选）")
	}
	if cand.Scope.RelativeWindow != "" {
		changes = append(changes, fmt.Sprintf("相对时间窗：%s（不复用旧快照）", cand.Scope.RelativeWindow))
	}
	for _, f := range includedFilters {
		changes = append(changes, "显式纳入规则筛选："+f.Label())
	}
	for _, lf := range excludedLocal {
		changes = append(changes, "保留为仅页面展示筛选（未写入规则）："+lf.Label())
	}

	return model.GeneratedViewReflexReviewDiff{
		CandidateID:          cand.ID,
		CandidateDigest:      digest,
		SourceDefinitionID:   src.DefinitionID,
		SourceExecutionID:    src.SourceExecutionID,
		SourcePinned:         src.SourcePinned,
		TargetWorkspace:      cand.Scope.Workspace,
		TargetAction:         model.ActionTaskList,
		AllowedActions:       []model.ActionName{model.ActionTaskList},
		AllowWrite:           false,
		AllowNotify:          true,
		Recipient:            firstNonEmpty(cand.Scope.Recipient, "master"),
		RelativeWindow:       cand.Scope.RelativeWindow,
		WindowLabel:          winLabel,
		Timezone:             cand.ProposedTrigger.Timezone,
		TriggerKind:          cand.ProposedTrigger.Kind,
		TriggerSummary:       trigSummary,
		GrantExpiresAt:       grantExpiresAt,
		ExitCondition:        cand.ExitCondition,
		ExitSummary:          exitSummary,
		IncludedFilters:      slices.Clone(includedFilters),
		ExcludedLocalFilters: excludedLocal,
		ExcludedEphemeralItems: []string{
			"当前界面选中行与选区",
			"历史结果快照数据",
			"分叉段局部权限与临时凭据",
			"临时视图通道令牌与模型上下文",
		},
		ChangesFromOneOffQuery: changes,
	}
}

func describeGV07Trigger(t model.ReflexTriggerSpec) string {
	switch t.Kind {
	case model.ReflexTriggerSchedule:
		expr := firstNonEmpty(t.EffectiveCronExpr(), t.When)
		if expr == "" && t.FireAt != nil {
			expr = t.FireAt.UTC().Format(time.RFC3339)
		}
		return fmt.Sprintf("定时 %s (%s)", expr, firstNonEmpty(t.Timezone, "UTC"))
	case model.ReflexTriggerEvent:
		return fmt.Sprintf("事件 %s (去重键: %s)", t.EventType, strings.Join(t.DedupFields, "+"))
	default:
		return string(t.Kind)
	}
}

func describeGV07ExitCondition(exit model.ReflexExitCondition) string {
	var parts []string
	if exit.ExpiresAt != nil && !exit.ExpiresAt.IsZero() {
		parts = append(parts, "到期停止: "+exit.ExpiresAt.UTC().Format(time.RFC3339))
	}
	if exit.MaxFires > 0 {
		parts = append(parts, fmt.Sprintf("最多触发 %d 次", exit.MaxFires))
	}
	if exit.FinishOnMatch {
		parts = append(parts, "命中一次后结束")
	}
	if len(parts) == 0 {
		return "无自动截止，主人可随时暂停或撤销"
	}
	return strings.Join(parts, "；")
}

func buildGV07CandidateSummary(ws string, t model.ReflexTriggerSpec, relWindow, recipient string) string {
	winPart := ""
	if relWindow != "" {
		winPart = "（窗口 " + relWindow + "）"
	}
	return fmt.Sprintf("项目 %s 只读任务汇总%s，%s 通知 %s", ws, winPart, describeGV07Trigger(t), recipient)
}

func (e *Engine) isDefinitionPinnedReadOnly(wsID, defID string) bool {
	if e.store == nil || strings.TrimSpace(wsID) == "" || strings.TrimSpace(defID) == "" {
		return false
	}
	entries, _, err := e.store.ListPinnedGeneratedViews(wsID)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.DefinitionID == defID {
			return true
		}
	}
	return false
}

func extractProvenanceRef(prov []model.ReflexProvenance, kind string) string {
	for _, p := range prov {
		if p.Kind == kind && strings.TrimSpace(p.RefID) != "" {
			return strings.TrimSpace(p.RefID)
		}
	}
	return ""
}

func grantStrictlyScopedToWorkspace(g model.ReflexAuthGrant, wantWS string) bool {
	wantWS = strings.TrimSpace(wantWS)
	if wantWS == "" {
		return false
	}
	gws := strings.TrimSpace(g.Workspace)
	if len(g.AllowedWorkspaces) > 0 {
		if len(g.AllowedWorkspaces) != 1 || strings.TrimSpace(g.AllowedWorkspaces[0]) != wantWS {
			return false
		}
		return gws == "" || gws == wantWS
	}
	return gws == wantWS
}

func extractRecipeSummaryFromCandidate(cand model.ReflexCandidate) model.ManagedTaskQueryRecipe {
	var rec model.ManagedTaskQueryRecipe
	rec.ActionName = model.ActionTaskList
	rec.WorkspaceID = strings.TrimSpace(cand.Scope.Workspace)
	for _, st := range cand.Plan.Steps {
		if st.ID == "fetch_tasks" && len(st.Params) > 0 {
			var p model.TaskListRequest
			if err := json.Unmarshal(st.Params, &p); err == nil {
				rec.StatusFilter = strings.TrimSpace(p.Status)
			}
		}
		if st.ID == "summarize_tasks" && st.Transform != nil {
			rec.GroupBy = strings.TrimSpace(st.Transform.GroupBy)
			rec.UnknownLabel = strings.TrimSpace(st.Transform.UnknownLabel)
		}
	}
	return rec
}

func extractExplicitFiltersFromCandidate(cand model.ReflexCandidate) []model.GeneratedViewReflexFilter {
	var out []model.GeneratedViewReflexFilter
	add := func(rf *model.ReflexFilter) {
		if rf == nil || strings.TrimSpace(rf.Field) == "" {
			return
		}
		gf := model.GeneratedViewReflexFilter{
			Field:  strings.TrimSpace(rf.Field),
			Op:     strings.ToLower(strings.TrimSpace(rf.Op)),
			Value:  strings.TrimSpace(rf.Value),
			Values: slices.Clone(rf.Values),
		}
		for _, existing := range out {
			if existing.Field == gf.Field && existing.Op == gf.Op && existing.Value == gf.Value && slices.Equal(existing.Values, gf.Values) {
				return
			}
		}
		out = append(out, gf)
	}
	for _, st := range cand.Plan.Steps {
		if st.Transform == nil || st.Transform.Filter == nil {
			continue
		}
		if st.ID == "filter_window" {
			continue
		}
		add(st.Transform.Filter)
	}
	if cand.Condition != nil && cand.Condition.Kind == model.ReflexConditionFieldMatch {
		for i := range cand.Condition.Filters {
			add(&cand.Condition.Filters[i])
		}
	}
	return out
}
