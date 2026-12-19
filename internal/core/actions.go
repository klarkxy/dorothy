package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

type ActionExecError struct {
	Status  int
	Code    string
	Message string
}

func (e *ActionExecError) Error() string {
	return fmt.Sprintf("%s (%d): %s", e.Code, e.Status, e.Message)
}

func fromAuthError(err *AuthError) *ActionExecError {
	return &ActionExecError{
		Status:  err.Status,
		Code:    err.Code,
		Message: err.Message,
	}
}

// ListPermittedActions filters the single builtin ActionSpec catalog down to the
// exact actions permitted for caller right now (D132, D135, V2-69).
func (e *Engine) ListPermittedActions(caller model.CallerIdentity) model.ActionCatalogResponse {
	all := model.BuiltinActionSpecs()
	permitted := make([]model.ActionSpec, 0, len(all))
	for _, spec := range all {
		if e.standalone && (spec.Name == model.ActionBrowserAction || spec.Name == model.ActionSegmentRotate || spec.Name == model.ActionDreamTrigger) {
			continue
		}
		if e.auth.AuthorizeAction(caller, spec, "", "", "", "") == nil {
			permitted = append(permitted, spec)
		}
	}
	return model.ActionCatalogResponse{
		Caller:              caller,
		Actions:             permitted,
		SameAccountBoundary: InspectSameAccountBoundary(e.ipcPath),
	}
}

// RegisterTask seeds or updates an in-Core managed task record for scope-bound
// verification and reporting before full task persistence lands in P2-10 (#12).
func (e *Engine) RegisterTask(task model.ManagedTask) model.ManagedTask {
	e.taskMu.Lock()
	defer e.taskMu.Unlock()
	task.ID = strings.TrimSpace(task.ID)
	task.Workspace = strings.TrimSpace(task.Workspace)
	if task.Status == "" {
		task.Status = "in_progress"
	}
	if task.Version <= 0 {
		task.Version = 1
	}
	task.UpdatedAt = e.now().UTC()
	e.tasks[task.ID] = task
	return task
}

// TagMessageWorkspace associates a message ID with a project/workspace tag so
// segment-scoped history queries isolate cross-project records (V2-69).
func (e *Engine) TagMessageWorkspace(msgID, workspace string) {
	e.taskMu.Lock()
	defer e.taskMu.Unlock()
	if strings.TrimSpace(msgID) != "" && strings.TrimSpace(workspace) != "" {
		e.msgWorkspaces[strings.TrimSpace(msgID)] = strings.TrimSpace(workspace)
	}
}

func (e *Engine) messageAllowedForCaller(caller model.CallerIdentity, msgID, requestedWorkspace string) bool {
	e.taskMu.RLock()
	msgWS := strings.TrimSpace(e.msgWorkspaces[msgID])
	e.taskMu.RUnlock()

	if reqWS := strings.TrimSpace(requestedWorkspace); reqWS != "" && msgWS != reqWS {
		return false
	}
	switch caller.Kind {
	case model.CallerSegmentAttempt:
		if caller.Scope.IsProjectRestricted() {
			return caller.Scope.AllowsProject(msgWS)
		}
	case model.CallerAppView, model.CallerReflexRule:
		if ws := strings.TrimSpace(caller.Workspace); ws != "" {
			return msgWS != "" && ws == msgWS
		}
	}
	return true
}

// ExecuteAction is the single domain gateway for CLI, HTTP IPC, App views,
// Batch/PTC steps, and enabled reflex rules (D102, D135, V2-69, V2-70, V2-72).
func (e *Engine) ExecuteAction(ctx context.Context, caller model.CallerIdentity, req model.ActionInvokeRequest) (model.ActionInvokeResponse, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: err.Error()}
	}
	spec, ok := model.LookupActionSpec(req.Action)
	if !ok {
		return model.ActionInvokeResponse{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "unknown_action",
			Message: fmt.Sprintf("unknown doro action %q", req.Action),
		}
	}

	targetID := strings.TrimSpace(req.TargetID)
	targetWS := strings.TrimSpace(req.Workspace)

	if req.Action == model.ActionTaskList && len(req.Params) > 0 {
		var listParams model.TaskListRequest
		if err := decodeRawParams(req.Params, &listParams, false); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if pWS := strings.TrimSpace(listParams.Workspace); pWS != "" {
			if targetWS != "" && targetWS != pWS {
				return model.ActionInvokeResponse{}, &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "workspace_out_of_scope",
					Message: fmt.Sprintf("conflicting workspace %q vs %q", targetWS, pWS),
				}
			}
			targetWS = pWS
		}
	}

	if spec.Object == "task" && targetID != "" {
		t, exists, lookupErr := e.lookupTask(ctx, targetID)
		if lookupErr != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{
				Status:  http.StatusInternalServerError,
				Code:    "task_lookup_error",
				Message: lookupErr.Error(),
			}
		}
		if exists {
			authWS := strings.TrimSpace(t.Workspace)
			if targetWS != "" && targetWS != authWS {
				return model.ActionInvokeResponse{}, &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "workspace_out_of_scope",
					Message: fmt.Sprintf("task %q belongs to workspace %q, not %q", targetID, authWS, targetWS),
				}
			}
			if authWS == "" && ((caller.Kind == model.CallerSegmentAttempt && caller.Scope.IsProjectRestricted()) ||
				((caller.Kind == model.CallerAppView || caller.Kind == model.CallerReflexRule) && strings.TrimSpace(caller.Workspace) != "")) {
				return model.ActionInvokeResponse{}, &ActionExecError{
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
		authTargetID, targetWS, capAuthErr = e.resolveCapabilityAuthContext(caller, req, targetID, targetWS)
		if capAuthErr != nil {
			return model.ActionInvokeResponse{}, capAuthErr
		}
	}

	if req.Action == model.ActionReminderAck && targetID != "" &&
		(caller.Kind == model.CallerAppView || caller.Kind == model.CallerReflexRule) &&
		len(caller.AllowedObjects) > 0 && !slices.Contains(caller.AllowedObjects, targetID) {
		if tr, exists, tErr := e.store.GetReminderTrigger(targetID); tErr == nil && exists && slices.Contains(caller.AllowedObjects, tr.ReminderID) {
			authTargetID = tr.ReminderID
		}
	}

	if authErr := e.auth.AuthorizeAction(caller, spec, targetWS, authTargetID, req.ClaimedCaller, req.ClaimedSegment); authErr != nil {
		return model.ActionInvokeResponse{}, fromAuthError(authErr)
	}

	if obs := e.getReflexActionObserver(); obs != nil {
		if err := obs(ctx, caller, req); err != nil {
			return model.ActionInvokeResponse{}, mapContextOrActionError(err)
		}
	}

	source := caller.SourceLabel()
	isExternalCaller := caller.Kind != model.CallerSegmentAttempt

	switch req.Action {
	case model.ActionList:
		cat := e.ListPermittedActions(caller)
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: cat}, nil

	case model.ActionStatusGet:
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: e.buildStatusResponse()}, nil

	case model.ActionAgentList:
		items := e.listAgents()
		if items == nil {
			items = []model.DiscoveredAgent{}
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: items}, nil

	case model.ActionConfigGet:
		cfg := e.getConfig()
		seg, _ := e.store.GetSegmentState()
		view := model.RedactConfigView(cfg, e.standalone, e.isConfiguredHarnessAvailable(cfg), seg.NeedsRotation)
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: view}, nil

	case model.ActionConfigSet:
		var patch model.ConfigSetRequest
		if err := decodeRawParams(req.Params, &patch, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		current := e.getConfig()
		next, effective, execErr := mergeConfigPatch(current, patch)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		if reflect.DeepEqual(current, next) {
			seg, _ := e.store.GetSegmentState()
			view := model.RedactConfigView(current, e.standalone, e.isConfiguredHarnessAvailable(current), seg.NeedsRotation)
			return model.ActionInvokeResponse{
				ID: req.ID, Action: req.Action, Source: source, Changed: false, Effective: "unchanged", Data: view,
			}, nil
		}
		if err := e.applyConfigUpdate(next, "config_updated"); err != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "config_error", Message: err.Error()}
		}
		updatedCfg := e.getConfig()
		seg, _ := e.store.GetSegmentState()
		view := model.RedactConfigView(updatedCfg, e.standalone, e.isConfiguredHarnessAvailable(updatedCfg), seg.NeedsRotation)
		return model.ActionInvokeResponse{
			ID: req.ID, Action: req.Action, Source: source, Changed: true, Effective: effective, Data: view,
		}, nil

	case model.ActionMessageWithdraw:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "message id is required"}
		}
		if err := e.WithdrawPendingMessage(targetID); err != nil {
			switch {
			case errors.Is(err, storage.ErrNotFound):
				return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "message not found in queue"}
			case errors.Is(err, ErrMessageNotWithdrawable):
				return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusConflict, Code: "not_withdrawable", Message: err.Error()}
			default:
				return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "withdraw_error", Message: err.Error()}
			}
		}
		return model.ActionInvokeResponse{
			ID:      req.ID,
			Action:  req.Action,
			Source:  source,
			Changed: true,
			Data: map[string]any{
				"msg_id": targetID,
				"status": "withdrawn",
			},
		}, nil

	case model.ActionHistoryRecent:
		var p struct {
			Limit int `json:"limit"`
		}
		_ = decodeRawParams(req.Params, &p, false)
		limit := p.Limit
		if limit <= 0 {
			limit = defaultHistoryLimit
		}
		if spec.ResultLimit > 0 && limit > spec.ResultLimit {
			limit = spec.ResultLimit
		}
		msgs, err := e.history.Recent(limit * 2)
		if err != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "history_error", Message: err.Error()}
		}
		withdrawn := e.withdrawnRefIDs()
		filtered := make([]model.HistoryMessage, 0, len(msgs))
		for _, m := range msgs {
			if _, isWithdrawn := withdrawn[m.ID]; isWithdrawn {
				continue
			}
			if e.messageAllowedForCaller(caller, m.ID, targetWS) {
				filtered = append(filtered, m)
			}
		}
		if len(filtered) > limit {
			filtered = filtered[len(filtered)-limit:]
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: filtered}, nil

	case model.ActionHistorySearch:
		var p struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		if err := decodeRawParams(req.Params, &p, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		limit := p.Limit
		if limit <= 0 {
			limit = defaultHistoryLimit
		}
		if spec.ResultLimit > 0 && limit > spec.ResultLimit {
			limit = spec.ResultLimit
		}
		hits, err := e.history.Search(p.Query, limit*2)
		if err != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "history_error", Message: err.Error()}
		}
		withdrawn := e.withdrawnRefIDs()
		filtered := make([]model.HistorySearchHit, 0, len(hits))
		for _, h := range hits {
			if _, isWithdrawn := withdrawn[h.MsgID]; isWithdrawn {
				continue
			}
			if e.messageAllowedForCaller(caller, h.MsgID, targetWS) {
				filtered = append(filtered, h)
				if len(filtered) >= limit {
					break
				}
			}
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: filtered}, nil

	case model.ActionHistoryGet:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "message id is required"}
		}
		if !e.messageAllowedForCaller(caller, targetID, targetWS) {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusForbidden, Code: "workspace_out_of_scope", Message: "history message belongs to an unauthorized workspace"}
		}
		if e.isMessageWithdrawn(targetID) {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "history message was withdrawn"}
		}
		msg, found, err := e.history.GetByID(targetID)
		if err != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "history_error", Message: err.Error()}
		}
		if !found {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "history message not found"}
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: msg}, nil

	case model.ActionAgreementList:
		var p struct {
			All bool `json:"all"`
		}
		_ = decodeRawParams(req.Params, &p, false)
		items, err := e.store.ListAgreements(p.All)
		if err != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
		if items == nil {
			items = []model.Agreement{}
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: items}, nil

	case model.ActionAgreementAdd:
		var in model.AgreementAddRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.Text) == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "agreement text is required"}
		}
		sourceID := strings.TrimSpace(in.SourceMsgID)
		if sourceID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_source_msg", Message: "source_msg_id is required"}
		}
		if e.isMessageWithdrawn(sourceID) {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_source_msg", Message: "source_msg_id was withdrawn and cannot back an agreement"}
		}
		srcMsg, err := e.history.VerifyMasterMessage(sourceID)
		if err != nil {
			if errors.Is(err, storage.ErrInvalidSourceMessage) {
				return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_source_msg", Message: "source_msg_id must reference an existing master message"}
			}
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "history_error", Message: err.Error()}
		}
		quote := strings.TrimSpace(in.SourceQuote)
		if quote == "" {
			quote = srcMsg.Text
		}
		created, err := e.store.AddAgreement(in.Text, srcMsg.ID, quote)
		if err != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
		if isExternalCaller && caller.Kind != model.CallerLocalCLI {
			_, _ = e.markNeedsRotation("memory_updated")
		}
		e.emitMemoryChanged()
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: created}, nil

	case model.ActionAgreementRemove:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "agreement id is required"}
		}
		updated, err := e.store.RemoveAgreement(targetID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "agreement not found"}
			}
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
		if isExternalCaller && caller.Kind != model.CallerLocalCLI {
			_, _ = e.markNeedsRotation("memory_updated")
		}
		e.emitMemoryChanged()
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: updated}, nil

	case model.ActionCognitionList:
		var p struct {
			All bool `json:"all"`
		}
		_ = decodeRawParams(req.Params, &p, false)
		items, err := e.store.ListCognitions(p.All)
		if err != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
		if items == nil {
			items = []model.Cognition{}
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: items}, nil

	case model.ActionCognitionHistory:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "cognition id is required"}
		}
		cog, found, err := e.store.GetCognition(targetID)
		if err != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
		if !found {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "cognition not found"}
		}
		hist := cog.History
		if hist == nil {
			hist = []model.CognitionVersion{}
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: hist}, nil

	case model.ActionCognitionAdd:
		var in model.CognitionAddRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.Text) == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "cognition text is required"}
		}
		// Never trust body-supplied Source over authenticated caller identity (D134).
		created, err := e.store.AddCognition(in.Text, in.Reason, cognitionSourceForCaller(caller), in.Pinned)
		if err != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
		if isExternalCaller && caller.Kind != model.CallerLocalCLI {
			_, _ = e.markNeedsRotation("memory_updated")
		}
		e.emitMemoryChanged()
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: created}, nil

	case model.ActionCognitionUpdate:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "cognition id is required"}
		}
		var in model.CognitionUpdateRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.Text) == "" && in.Pinned == nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "text or pinned is required"}
		}
		updated, err := e.store.UpdateCognition(targetID, in.Text, in.Reason, cognitionSourceForCaller(caller), in.Pinned)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "cognition not found"}
			}
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
		if isExternalCaller && caller.Kind != model.CallerLocalCLI {
			_, _ = e.markNeedsRotation("memory_updated")
		}
		e.emitMemoryChanged()
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: updated}, nil

	case model.ActionCognitionRemove:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "cognition id is required"}
		}
		updated, err := e.store.RemoveCognition(targetID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "cognition not found"}
			}
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
		if isExternalCaller && caller.Kind != model.CallerLocalCLI {
			_, _ = e.markNeedsRotation("memory_updated")
		}
		e.emitMemoryChanged()
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: updated}, nil

	case model.ActionReminderList:
		var p struct {
			All bool `json:"all"`
		}
		_ = decodeRawParams(req.Params, &p, false)
		items, err := e.store.ListReminders(p.All)
		if err != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
		if items == nil {
			items = []model.Reminder{}
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: items}, nil

	case model.ActionReminderAdd:
		var in model.ReminderAddRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.Text) == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "reminder text is required"}
		}
		fireAt, tzName, policy, err := e.resolveReminderScheduleWithOptions(in.FireAt, in.When, in.CronExpr, in.Timezone, in.MissedPolicy)
		if err != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_schedule", Message: err.Error()}
		}
		created, err := e.store.AddReminderWithOptions(model.Reminder{
			Text:           in.Text,
			FireAt:         fireAt,
			CronExpr:       in.CronExpr,
			Timezone:       tzName,
			MissedPolicy:   policy,
			NeedsInference: in.NeedsInference,
		})
		if err != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
		e.emitReminderChanged(&created)
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: created}, nil

	case model.ActionReminderPause:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "reminder id is required"}
		}
		before, found, err := e.store.GetReminder(targetID)
		if err != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
		if !found {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "reminder not found"}
		}
		if before.Status == model.ReminderPaused {
			_, _ = e.store.CancelReminderFollowUps(targetID, "reminder_paused")
			return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: false, Data: before}, nil
		}
		updated, err := e.store.SetReminderStatus(targetID, model.ReminderPaused)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "reminder not found"}
			}
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
		_, _ = e.store.CancelReminderFollowUps(targetID, "reminder_paused")
		e.emitReminderChanged(&updated)
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: updated}, nil

	case model.ActionReminderResume:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "reminder id is required"}
		}
		updated, changed, err := e.resumeReminder(targetID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "reminder not found"}
			}
			if errors.Is(err, errReminderNotResumable) {
				return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusConflict, Code: "reminder_not_resumable", Message: err.Error()}
			}
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_schedule", Message: err.Error()}
		}
		if changed {
			e.emitReminderChanged(&updated)
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: changed, Data: updated}, nil

	case model.ActionReminderDelete:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "reminder id is required"}
		}
		before, found, err := e.store.GetReminder(targetID)
		if err != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
		if !found {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "reminder not found"}
		}
		if before.Status == model.ReminderCancelled {
			_, _ = e.store.CancelReminderFollowUps(targetID, "reminder_cancelled")
			return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: false, Data: before}, nil
		}
		updated, err := e.store.SetReminderStatus(targetID, model.ReminderCancelled)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "reminder not found"}
			}
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
		_, _ = e.store.CancelReminderFollowUps(targetID, "reminder_cancelled")
		e.emitReminderChanged(&updated)
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: updated}, nil

	case model.ActionReminderTriggers:
		var p struct {
			ReminderID  string `json:"reminder_id"`
			PendingView bool   `json:"pending_view"`
			Limit       int    `json:"limit"`
		}
		_ = decodeRawParams(req.Params, &p, false)
		remID := strings.TrimSpace(p.ReminderID)
		if remID == "" {
			remID = targetID
		}
		limit := p.Limit
		if limit <= 0 || (spec.ResultLimit > 0 && limit > spec.ResultLimit) {
			limit = spec.ResultLimit
		}
		isObjectScoped := (caller.Kind == model.CallerAppView || caller.Kind == model.CallerReflexRule) && len(caller.AllowedObjects) > 0
		if isObjectScoped && remID != "" {
			if !slices.Contains(caller.AllowedObjects, remID) {
				return model.ActionInvokeResponse{}, &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "target_out_of_scope",
					Message: fmt.Sprintf("reminder %q is not in %s allowed objects", remID, caller.SourceLabel()),
				}
			}
		}
		var (
			items []model.ReminderTrigger
			err   error
		)
		if isObjectScoped && remID == "" {
			// Filter by AllowedObjects before truncating to limit so unauthorized
			// reminders cannot crowd out the caller's authorized triggers.
			items, err = e.store.ListRecentReminderTriggers("", p.PendingView, 0)
		} else {
			items, err = e.store.ListRecentReminderTriggers(remID, p.PendingView, limit)
		}
		if err != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
		if isObjectScoped {
			filtered := make([]model.ReminderTrigger, 0, len(items))
			for _, tr := range items {
				if slices.Contains(caller.AllowedObjects, tr.ReminderID) || slices.Contains(caller.AllowedObjects, tr.ID) {
					filtered = append(filtered, tr)
				}
			}
			items = filtered
			if limit > 0 && len(items) > limit {
				items = items[len(items)-limit:]
			}
		}
		if items == nil {
			items = []model.ReminderTrigger{}
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: items}, nil

	case model.ActionReminderAck:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "trigger id is required"}
		}
		updated, changed, err := e.store.AckReminderTriggerViewed(targetID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "reminder trigger not found"}
			}
			if errors.Is(err, storage.ErrTriggerNotAckable) {
				return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusConflict, Code: "trigger_not_ackable", Message: err.Error()}
			}
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
		}
		if changed {
			var remPtr *model.Reminder
			if rem, ok, gErr := e.store.GetReminder(updated.ReminderID); gErr == nil && ok {
				remPtr = &rem
			}
			e.emitReminderChangedWithTrigger(remPtr, &updated)
			e.emitStatusChanged()
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: changed, Data: updated}, nil

	case model.ActionTaskList:
		var in model.TaskListRequest
		if len(req.Params) > 0 {
			if err := decodeRawParams(req.Params, &in, false); err != nil {
				return model.ActionInvokeResponse{}, err
			}
		}
		if strings.TrimSpace(in.Workspace) == "" {
			in.Workspace = targetWS
		}
		pageResp, execErr := e.executeTaskList(ctx, caller, in, spec.ResultLimit)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: pageResp}, nil

	case model.ActionTaskGet:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "task id is required"}
		}
		t, found, err := e.lookupTask(ctx, targetID)
		if err != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "task_lookup_error", Message: err.Error()}
		}
		if !found {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "task not found"}
		}
		if !e.taskAllowedForCaller(caller, t, targetWS) {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusForbidden, Code: "workspace_out_of_scope", Message: "task is outside caller scope"}
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: t}, nil

	case model.ActionTaskReport:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "task id is required"}
		}
		var in model.TaskReportRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		e.taskMu.Lock()
		t, found := e.tasks[targetID]
		if !found {
			e.taskMu.Unlock()
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "task not found"}
		}
		if req.ExpectedVersion > 0 && int64(t.Version) != req.ExpectedVersion {
			curVer := t.Version
			e.taskMu.Unlock()
			return model.ActionInvokeResponse{}, &ActionExecError{
				Status:  http.StatusConflict,
				Code:    "version_conflict",
				Message: fmt.Sprintf("task %q version mismatch: expected %d, got %d", targetID, req.ExpectedVersion, curVer),
			}
		}
		t.ProgressNote = strings.TrimSpace(in.ProgressNote)
		t.Evidence = strings.TrimSpace(in.Evidence)
		t.UpdatedBy = source
		t.Version++
		t.UpdatedAt = e.now().UTC()
		e.tasks[targetID] = t
		e.taskMu.Unlock()
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: t}, nil

	case model.ActionTaskComplete:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "task id is required"}
		}
		e.taskMu.Lock()
		t, found := e.tasks[targetID]
		if !found {
			e.taskMu.Unlock()
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "task not found"}
		}
		if req.ExpectedVersion > 0 && int64(t.Version) != req.ExpectedVersion {
			curVer := t.Version
			e.taskMu.Unlock()
			return model.ActionInvokeResponse{}, &ActionExecError{
				Status:  http.StatusConflict,
				Code:    "version_conflict",
				Message: fmt.Sprintf("task %q version mismatch: expected %d, got %d", targetID, req.ExpectedVersion, curVer),
			}
		}
		t.Status = "completed"
		t.UpdatedBy = source
		t.Version++
		t.UpdatedAt = e.now().UTC()
		e.tasks[targetID] = t
		e.taskMu.Unlock()
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: t}, nil

	case model.ActionBrowserAction:
		if e.standalone {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "unavailable_in_standalone", Message: "browser actions are unavailable in standalone mode"}
		}
		var in model.BrowserActionRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.Action) == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "browser action is required"}
		}
		if e.browser == nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "browser_unavailable", Message: "browser controller is not configured"}
		}
		resp, err := e.browser.Execute(ctx, in)
		e.emitStatusChanged()
		if err != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "browser_error", Message: err.Error()}
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: resp}, nil

	case model.ActionSegmentRotate:
		if e.standalone {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "unavailable_in_standalone", Message: "segment rotation is unavailable in standalone mode"}
		}
		var in model.RotateRequest
		_ = decodeRawParams(req.Params, &in, false)
		seg, err := e.RotateNow(ctx, in.Reason, in.Force)
		if err != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "rotate_error", Message: err.Error()}
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: seg}, nil

	case model.ActionDreamTrigger:
		if e.standalone {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "unavailable_in_standalone", Message: ErrStandaloneInference.Error()}
		}
		resp, err := e.TriggerDream(ctx, true)
		if err != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "dream_error", Message: err.Error()}
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: resp.Triggered, Data: resp}, nil

	case model.ActionDreamCandidate:
		var in model.DreamCandidateRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.Text) == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "candidate text is required"}
		}
		e.taskMu.Lock()
		cand := map[string]any{
			"kind":         strings.TrimSpace(in.Kind),
			"text":         strings.TrimSpace(in.Text),
			"reason":       strings.TrimSpace(in.Reason),
			"submitted_by": source,
			"active":       false,
		}
		e.dreamCandidates = append(e.dreamCandidates, cand)
		e.taskMu.Unlock()
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: cand}, nil

	case model.ActionReflexList:
		var in struct {
			All bool `json:"all"`
		}
		_ = decodeRawParams(req.Params, &in, false)
		items, execErr := e.ListReflexRules(caller, in.All)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: items}, nil

	case model.ActionReflexSave:
		var in model.ReflexRuleCreateRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		rule, execErr := e.CreateReflexRule(caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: rule}, nil

	case model.ActionReflexTestRun:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "rule id is required"}
		}
		var in model.ReflexTrialRequest
		_ = decodeRawParams(req.Params, &in, false)
		rep, execErr := e.TestRunReflexRule(ctx, caller, targetID, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: false, Data: rep}, nil

	case model.ActionReflexEnable:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "rule id is required"}
		}
		var in model.ReflexRuleEnableRequest
		_ = decodeRawParams(req.Params, &in, false)
		rule, execErr := e.EnableReflexRule(caller, targetID, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: rule}, nil

	case model.ActionReflexUpdate:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "rule id is required"}
		}
		var in model.ReflexRuleUpdateRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		rule, execErr := e.UpdateReflexRule(caller, targetID, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: rule}, nil

	case model.ActionReflexPause:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "rule id is required"}
		}
		var in model.ReflexRuleReasonRequest
		_ = decodeRawParams(req.Params, &in, false)
		rule, execErr := e.PauseReflexRule(caller, targetID, in.Reason)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: rule}, nil

	case model.ActionReflexResume:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "rule id is required"}
		}
		var in model.ReflexRuleReasonRequest
		_ = decodeRawParams(req.Params, &in, false)
		rule, execErr := e.ResumeReflexRule(caller, targetID, in.Reason)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: rule}, nil

	case model.ActionReflexRollback:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "rule id is required"}
		}
		var in model.ReflexRuleRollbackRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		rule, execErr := e.RollbackReflexRule(caller, targetID, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: rule}, nil

	case model.ActionReflexRevoke:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "rule id is required"}
		}
		var in model.ReflexRuleReasonRequest
		_ = decodeRawParams(req.Params, &in, false)
		rule, execErr := e.RevokeReflexRule(caller, targetID, in.Reason)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: rule}, nil

	case model.ActionReflexRuns:
		items, execErr := e.ListReflexRuleRuns(caller, targetID)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: items}, nil

	case model.ActionReflexCandidateList:
		var in struct {
			All bool `json:"all"`
		}
		_ = decodeRawParams(req.Params, &in, false)
		items, execErr := e.ListReflexCandidates(caller, in.All)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: items}, nil

	case model.ActionReflexCandidateAdd:
		var in model.ReflexCandidateCreateRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		cand, execErr := e.CreateReflexCandidate(caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: cand}, nil

	case model.ActionReflexGrantManage:
		var in model.ReflexGrantCreateRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		g, execErr := e.CreateReflexGrant(caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: g}, nil

	case model.ActionAppList,
		model.ActionAppRegister,
		model.ActionAppRemove,
		model.ActionAppProbe,
		model.ActionAppRevoke,
		model.ActionAppInvoke,
		model.ActionAppRefresh,
		model.ActionAppWatch,
		model.ActionAppWatchList,
		model.ActionAppEvent:
		return e.executeCapabilityAction(ctx, caller, req, targetID, targetWS)

	default:
		return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "unknown_action", Message: string(req.Action)}
	}
}

// ExecuteActionSteps runs a bounded sequence of actions through the shared
// temporary reflex execution path (used by Batch and PTC) while re-verifying
// caller authority on every step so composite calls never widen scope or
// survive mid-run revocation (D134, D136, D137, V2-72, V2-73, V2-74).
func (e *Engine) ExecuteActionSteps(ctx context.Context, caller model.CallerIdentity, steps []model.ActionInvokeRequest, continueOnError bool) []model.ActionStepResult {
	return e.executeActionStepsViaReflex(ctx, caller, steps, continueOnError)
}

func (e *Engine) buildStatusResponse() model.StatusResponse {
	seg, _ := e.store.GetSegmentState()
	dream, _ := e.store.GetDreamState()
	ags, _ := e.store.ListAgreements(false)
	cogs, _ := e.store.ListCognitions(false)
	rems, _ := e.store.ListReminders(false)
	activeReminders := 0
	for _, rem := range rems {
		if rem.Status == model.ReminderActive {
			activeReminders++
		}
	}
	return model.StatusResponse{
		Status:           e.runtimeStatus(),
		Segment:          seg,
		Dream:            dream,
		ActiveAgreements: len(ags),
		ActiveCognitions: len(cogs),
		ActiveReminders:  activeReminders,
	}
}

func (e *Engine) isConfiguredHarnessAvailable(cfg model.AppConfig) bool {
	if e.standalone {
		return false
	}
	if e.runtimeStatus().AgentConnected {
		return true
	}
	if cfg.Harness.Kind == model.HarnessCustom && len(cfg.Harness.Command) > 0 {
		return true
	}
	for _, ag := range e.listAgents() {
		if ag.ID == string(cfg.Harness.Kind) && ag.Installed {
			return true
		}
	}
	return false
}

func cognitionSourceForCaller(caller model.CallerIdentity) string {
	switch caller.Kind {
	case model.CallerOwnerClient:
		if caller.ID == "ui" {
			return "ui"
		}
		return caller.SourceLabel()
	case model.CallerLocalCLI:
		return "cli"
	case model.CallerSegmentAttempt:
		if caller.Scope.Role == model.SegmentRoleMain {
			return "dot"
		}
		return caller.SourceLabel()
	default:
		return caller.SourceLabel()
	}
}

func decodeRawParams(raw json.RawMessage, dst any, required bool) *ActionExecError {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		if required {
			return &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_json", Message: "request body is empty"}
		}
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_json", Message: fmt.Sprintf("parse json: %v", err)}
	}
	return nil
}

func mergeConfigPatch(base model.AppConfig, patch model.ConfigSetRequest) (model.AppConfig, string, *ActionExecError) {
	next := cloneAppConfig(base)
	effective := "immediate"

	if patch.Theme != nil {
		t := strings.TrimSpace(*patch.Theme)
		if t != "system" && t != "light" && t != "dark" {
			return model.AppConfig{}, "", &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_config", Message: "theme must be system, light, or dark"}
		}
		next.Theme = t
	}
	if patch.Address != nil {
		next.Address = model.NormalizeAddress(*patch.Address)
	}
	if patch.Persona != nil {
		next.Persona = model.NormalizePersona(*patch.Persona)
		effective = "next_segment"
	}
	if patch.FontSize != nil {
		if *patch.FontSize < model.MinFontSize || *patch.FontSize > model.MaxFontSize {
			return model.AppConfig{}, "", &ActionExecError{
				Status:  http.StatusBadRequest,
				Code:    "invalid_config",
				Message: fmt.Sprintf("font_size must be between %d and %d", model.MinFontSize, model.MaxFontSize),
			}
		}
		next.FontSize = model.ClampFontSize(*patch.FontSize)
	}
	if patch.FontFamily != nil {
		next.FontFamily = strings.TrimSpace(*patch.FontFamily)
	}
	if patch.ShowThought != nil {
		next.ShowThought = *patch.ShowThought
	}
	if patch.SystemNotifications != nil {
		next.SystemNotifications = *patch.SystemNotifications
	}
	if patch.EnableDeepUI != nil {
		next.EnableDeepUI = *patch.EnableDeepUI
	}
	if patch.Harness != nil {
		h := model.HarnessKind(strings.TrimSpace(string(*patch.Harness)))
		if h == "" {
			return model.AppConfig{}, "", &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_config", Message: "harness cannot be empty"}
		}
		next.Harness.Kind = h
		effective = "next_segment"
	}
	if patch.Model != nil {
		next.Harness.Model = strings.TrimSpace(*patch.Model)
		effective = "next_segment"
	}
	if patch.Effort != nil {
		next.Harness.Effort = strings.TrimSpace(*patch.Effort)
		if effective == "immediate" {
			effective = "next_turn"
		}
	}
	if patch.WorkspaceDir != nil {
		ws := strings.TrimSpace(*patch.WorkspaceDir)
		if ws == "" {
			return model.AppConfig{}, "", &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_config", Message: "workspace_dir cannot be empty"}
		}
		next.WorkspaceDir = ws
		effective = "next_segment"
	}
	return next, effective, nil
}
