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
	Details any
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
		if e.standalone && (spec.Name == model.ActionBrowserAction || spec.Name == model.ActionSegmentRotate || spec.Name == model.ActionDreamTrigger || spec.Name == model.ActionHarnessProbe) {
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

// RegisterTask seeds or updates a durable managed task record in Core's bbolt store
// and in-memory cache (V2-47, V2-48, V2-69).
func (e *Engine) RegisterTask(task model.ManagedTask) model.ManagedTask {
	task.ID = strings.TrimSpace(task.ID)
	task.Workspace = strings.TrimSpace(task.Workspace)
	if task.Status == "" {
		task.Status = "in_progress"
	}
	if task.Version <= 0 {
		task.Version = 1
	}
	now := e.now().UTC()
	if task.CreatedAt.IsZero() {
		task.CreatedAt = now
	}
	task.UpdatedAt = now
	if e.store != nil {
		if saved, err := e.store.SaveTask(task); err == nil {
			task = saved
		}
	}
	e.syncTaskCache(task)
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
// Batch/PTC steps, and enabled reflex rules (D102, D135, V2-47, V2-48, V2-69, V2-70, V2-72).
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

	if spec.Object == "workspace" && targetID != "" {
		if targetWS != "" && targetWS != targetID {
			return model.ActionInvokeResponse{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "workspace_out_of_scope",
				Message: fmt.Sprintf("workspace target %q does not match header workspace %q", targetID, targetWS),
			}
		}
		targetWS = targetID
	}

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
			return model.ActionInvokeResponse{}, translateStorageError(lookupErr)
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

	if bodyAuthErr := e.authorizeBodyWorkspace(caller, req.Action, targetWS, req.Params); bodyAuthErr != nil {
		return model.ActionInvokeResponse{}, bodyAuthErr
	}

	if obs := e.getReflexActionObserver(); obs != nil {
		if err := obs(ctx, caller, req); err != nil {
			return model.ActionInvokeResponse{}, mapContextOrActionError(err)
		}
	}

	if spec.Mutating && strings.TrimSpace(req.ClientID) != "" && strings.TrimSpace(req.RequestID) != "" {
		res, _, replayed, execErr := e.executeIdempotent(
			caller,
			req.ClientID,
			req.RequestID,
			string(req.Action),
			targetID,
			targetWS,
			req.ExpectedVersion,
			req.Params,
			func() (any, int, *ActionExecError) {
				r, err := e.executeAuthorizedAction(ctx, caller, spec, req, targetID, targetWS)
				if err != nil {
					return nil, err.Status, err
				}
				return r, http.StatusOK, nil
			},
		)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		switch v := res.(type) {
		case model.ActionInvokeResponse:
			v.Replayed = replayed
			return v, nil
		default:
			raw, _ := json.Marshal(v)
			var decoded model.ActionInvokeResponse
			if uErr := json.Unmarshal(raw, &decoded); uErr != nil {
				return model.ActionInvokeResponse{}, &ActionExecError{
					Status:  http.StatusInternalServerError,
					Code:    "storage_error",
					Message: fmt.Sprintf("decode replayed action response: %v", uErr),
				}
			}
			decoded.Replayed = replayed
			return decoded, nil
		}
	}

	return e.executeAuthorizedAction(ctx, caller, spec, req, targetID, targetWS)
}

// authorizeBodyWorkspace enforces workspace scope checks for actions whose target
// workspace is specified in req.Params BEFORE any idempotency ledger lookup (Gemini #4).
func (e *Engine) authorizeBodyWorkspace(caller model.CallerIdentity, action model.ActionName, headerWS string, rawParams json.RawMessage) *ActionExecError {
	if e.callerAllowsWorkspace(caller, "__unrestricted_probe__") {
		return nil
	}
	switch action {
	case model.ActionTaskCreate:
		var in model.TaskCreateRequest
		if err := decodeRawParams(rawParams, &in, true); err != nil {
			return err
		}
		if strings.TrimSpace(in.RootPath) != "" {
			return &ActionExecError{Status: http.StatusForbidden, Code: "workspace_out_of_scope", Message: "workspace-restricted caller cannot bind arbitrary root_path"}
		}
		wsID := strings.TrimSpace(in.WorkspaceID)
		if wsID == "" {
			wsID = strings.TrimSpace(headerWS)
		}
		if !e.callerAllowsWorkspace(caller, wsID) {
			return &ActionExecError{Status: http.StatusForbidden, Code: "workspace_out_of_scope", Message: "task workspace is outside caller scope"}
		}
	case model.ActionWorkspaceResolve:
		var in model.WorkspaceResolveRequest
		if err := decodeRawParams(rawParams, &in, true); err != nil {
			return err
		}
		if wsID := strings.TrimSpace(in.WorkspaceID); wsID != "" && !e.callerAllowsWorkspace(caller, wsID) {
			return &ActionExecError{Status: http.StatusForbidden, Code: "workspace_out_of_scope", Message: "workspace is outside caller scope"}
		}
		if strings.TrimSpace(in.WorkspaceID) == "" && strings.TrimSpace(in.RootPath) != "" {
			noCreate := false
			in.CreateIfMissing = &noCreate
			ws, _, err := e.store.ResolveOrCreateWorkspace(in)
			if err != nil {
				return translateStorageError(err)
			}
			if !e.callerAllowsWorkspace(caller, ws.ID) {
				return &ActionExecError{Status: http.StatusForbidden, Code: "workspace_out_of_scope", Message: "resolved workspace is outside caller scope"}
			}
		}
	case model.ActionBranchAdvance:
		var in model.BranchAdvanceRequest
		if err := decodeRawParams(rawParams, &in, true); err != nil {
			return err
		}
		existing, found, err := e.store.GetBranch(in.BranchRef)
		if err != nil {
			return translateStorageError(err)
		}
		effWS := strings.TrimSpace(in.WorkspaceID)
		if effWS == "" && found {
			effWS = strings.TrimSpace(existing.WorkspaceID)
		}
		if !e.callerAllowsWorkspace(caller, effWS) {
			return &ActionExecError{Status: http.StatusForbidden, Code: "workspace_out_of_scope", Message: "branch workspace is outside caller scope"}
		}
		if found && !e.callerAllowsWorkspace(caller, strings.TrimSpace(existing.WorkspaceID)) {
			return &ActionExecError{Status: http.StatusForbidden, Code: "workspace_out_of_scope", Message: "existing branch workspace is outside caller scope"}
		}
	case model.ActionViewPin,
		model.ActionViewUnpin,
		model.ActionViewPinList,
		model.ActionViewPinRename,
		model.ActionViewPinReorder,
		model.ActionViewPinReopen,
		model.ActionViewPinCleanup:
		return authorizePinBodyWorkspace(caller, headerWS, rawParams, action == model.ActionViewPinCleanup, e.callerAllowsWorkspace)
	}
	return nil
}

func (e *Engine) executeAuthorizedAction(
	ctx context.Context,
	caller model.CallerIdentity,
	spec model.ActionSpec,
	req model.ActionInvokeRequest,
	targetID string,
	targetWS string,
) (model.ActionInvokeResponse, *ActionExecError) {
	in := authorizedAction{caller: caller, spec: spec, request: req, target: targetID, workspace: targetWS}
	if err := e.lifeLoop(ctx, &in); err != nil {
		return in.response, mapContextOrActionError(err)
	}
	return in.response, nil
}

func (e *Engine) applyAction(ctx context.Context, caller model.CallerIdentity, spec model.ActionSpec, req model.ActionInvokeRequest, targetID, targetWS string) (model.ActionInvokeResponse, *ActionExecError) {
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

	case model.ActionConfigList,
		model.ActionConfigDescribe,
		model.ActionConfigReset,
		model.ActionConfigHistory,
		model.ActionConfigRollback,
		model.ActionHarnessList,
		model.ActionHarnessStatus,
		model.ActionHarnessProbe,
		model.ActionHarnessPolicyGet,
		model.ActionHarnessPolicySet,
		model.ActionModelPolicySet:
		return e.executeHarnessPolicyAction(ctx, caller, req, targetID)

	case model.ActionConfigGet:
		var p struct {
			Branch string `json:"branch"`
			Key    string `json:"key"`
		}
		_ = decodeRawParams(req.Params, &p, false)
		cfg := e.getConfig()
		if k := strings.TrimSpace(p.Key); k != "" && isSecretConfigKey(cfg, k) {
			return model.ActionInvokeResponse{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "secret_read_forbidden",
				Message: fmt.Sprintf("config key %q is sensitive; plaintext secrets cannot be read via CLI, events, or history", k),
				Details: map[string]any{
					"key":        k,
					"sensitive":  true,
					"readable":   false,
					"redacted":   true,
					"configured": len(cfg.Harness.ExtraEnv) > 0 || len(cfg.CustomAgents) > 0,
				},
			}
		}
		view := e.BuildConfigView(p.Branch)
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: view}, nil

	case model.ActionConfigSet:
		var patch model.ConfigSetRequest
		if err := decodeRawParams(req.Params, &patch, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		expVer := patch.ExpectedVersion
		if expVer == nil && req.ExpectedVersion != nil {
			v := *req.ExpectedVersion
			expVer = &v
		}
		e.configWriteMu.Lock()
		if expVer != nil && *expVer != e.ConfigVersion() {
			curVer := e.ConfigVersion()
			e.configWriteMu.Unlock()
			return model.ActionInvokeResponse{}, &ActionExecError{
				Status:  http.StatusConflict,
				Code:    "version_conflict",
				Message: fmt.Sprintf("config version conflict: expected v%d, current v%d", *expVer, curVer),
				Details: model.VersionConflictDetail{
					Object:          "config",
					TargetID:        "config",
					ExpectedVersion: *expVer,
					CurrentVersion:  curVer,
				},
			}
		}
		current := e.getConfig()
		next, effective, execErr := mergeConfigPatch(current, patch)
		if execErr != nil {
			e.configWriteMu.Unlock()
			return model.ActionInvokeResponse{}, execErr
		}
		// Validate target (harness, model) against current per-harness policy before committing (V2-43, V2-57).
		if patch.Harness != nil || patch.Model != nil {
			dec := e.EvaluateModelInvocation(string(next.Harness.Kind), next.Harness.Model, model.CallPurposeMainChat, nil, "", "", nil)
			if !dec.Allowed {
				e.configWriteMu.Unlock()
				return model.ActionInvokeResponse{}, &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    dec.Code,
					Message: dec.Reason,
				}
			}
		}
		if reflect.DeepEqual(current, next) {
			e.configWriteMu.Unlock()
			view := e.BuildConfigView("main")
			return model.ActionInvokeResponse{
				ID: req.ID, Action: req.Action, Source: source, Changed: false, Effective: "unchanged", Data: view,
			}, nil
		}
		changedFields, _ := diffConfigFields(current, next)
		opID := strings.TrimSpace(req.RequestID)
		if opID == "" {
			opID = strings.TrimSpace(req.ID)
		}
		if err := e.applyConfigUpdateWithOp(next, source, effective, "config_updated", opID, changedFields, 0); err != nil {
			e.configWriteMu.Unlock()
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "config_error", Message: err.Error()}
		}
		e.configWriteMu.Unlock()
		view := e.BuildConfigView("main")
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
			quote = srcMsg.OwnerWords()
		} else if !strings.Contains(srcMsg.OwnerWords(), model.NormalizeMessageLines(quote)) {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_source_quote", Message: "source_quote must be an excerpt of the owner's own words"}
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
		if updated.ID != "" {
			_, _ = e.markNeedsRotation("agreement_revoked")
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
		expVer := in.ExpectedVersion
		if expVer == nil && req.ExpectedVersion != nil {
			v := int(*req.ExpectedVersion)
			expVer = &v
		}
		updated, err := e.store.UpdateCognitionWithVersion(targetID, expVer, in.Text, in.Reason, cognitionSourceForCaller(caller), in.Pinned)
		if err != nil {
			return model.ActionInvokeResponse{}, translateStorageError(err)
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
		phrase, validationErr := model.NormalizeReplyCondition(in.UnlessReply, in.CronExpr)
		if validationErr != nil {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_reply_condition", Message: validationErr.Error()}
		}
		created, err := e.store.AddReminderWithOptions(model.Reminder{
			UnlessReply:    phrase,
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
		if errors.Is(err, storage.ErrReminderSettled) {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusConflict, Code: "reminder_settled", Message: err.Error()}
		}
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

	case model.ActionWorkspaceList:
		items, err := e.store.ListWorkspaces()
		if err != nil {
			return model.ActionInvokeResponse{}, translateStorageError(err)
		}
		filtered := make([]model.Workspace, 0, len(items))
		for _, ws := range items {
			if e.callerAllowsWorkspace(caller, ws.ID) {
				filtered = append(filtered, ws)
			}
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: filtered}, nil

	case model.ActionWorkspaceGet:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "workspace id is required"}
		}
		ws, found, err := e.store.GetWorkspace(targetID)
		if err != nil {
			return model.ActionInvokeResponse{}, translateStorageError(err)
		}
		if !found {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "workspace not found"}
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: ws}, nil

	case model.ActionWorkspaceResolve:
		var in model.WorkspaceResolveRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.WorkspaceID) == "" && strings.TrimSpace(in.RootPath) == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "workspace_id or root_path is required"}
		}
		if in.WorkspaceID != "" && !e.callerAllowsWorkspace(caller, in.WorkspaceID) {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusForbidden, Code: "workspace_out_of_scope", Message: "workspace is outside caller scope"}
		}
		if !e.callerAllowsWorkspace(caller, "__unrestricted_probe__") {
			noCreate := false
			in.CreateIfMissing = &noCreate
		}
		ws, created, err := e.ResolveOrCreateWorkspace(in)
		if err != nil {
			return model.ActionInvokeResponse{}, translateStorageError(err)
		}
		if !e.callerAllowsWorkspace(caller, ws.ID) {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusForbidden, Code: "workspace_out_of_scope", Message: "resolved workspace is outside caller scope"}
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: created, Data: ws}, nil

	case model.ActionBranchList:
		items, err := e.store.ListBranches()
		if err != nil {
			return model.ActionInvokeResponse{}, translateStorageError(err)
		}
		filtered := make([]model.BranchRefState, 0, len(items))
		for _, br := range items {
			if e.callerAllowsWorkspace(caller, br.WorkspaceID) {
				filtered = append(filtered, br)
			}
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: filtered}, nil

	case model.ActionBranchAdvance:
		var in model.BranchAdvanceRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if in.ExpectedRefVersion == nil && req.ExpectedVersion != nil {
			v := *req.ExpectedVersion
			in.ExpectedRefVersion = &v
		}
		existing, found, gErr := e.store.GetBranch(in.BranchRef)
		if gErr != nil {
			return model.ActionInvokeResponse{}, translateStorageError(gErr)
		}
		effWS := strings.TrimSpace(in.WorkspaceID)
		if effWS == "" && found {
			effWS = strings.TrimSpace(existing.WorkspaceID)
		}
		if !e.callerAllowsWorkspace(caller, effWS) {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusForbidden, Code: "workspace_out_of_scope", Message: "branch workspace is outside caller scope"}
		}
		if found && !e.callerAllowsWorkspace(caller, strings.TrimSpace(existing.WorkspaceID)) {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusForbidden, Code: "workspace_out_of_scope", Message: "existing branch workspace is outside caller scope"}
		}
		br, _, err := e.AdvanceBranchHead(in)
		if err != nil {
			return model.ActionInvokeResponse{}, translateStorageError(err)
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: br}, nil

	case model.ActionNotificationList:
		var p struct {
			All bool `json:"all"`
		}
		_ = decodeRawParams(req.Params, &p, false)
		items, err := e.store.ListPendingNotifications(!p.All)
		if err != nil {
			return model.ActionInvokeResponse{}, translateStorageError(err)
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: items}, nil

	case model.ActionNotificationAck:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "notification id is required"}
		}
		ackBy := source
		if cid := strings.TrimSpace(req.ClientID); cid != "" {
			ackBy = cid
		}
		updated, err := e.store.AckPendingNotification(targetID, ackBy)
		if err != nil {
			return model.ActionInvokeResponse{}, translateStorageError(err)
		}
		e.emitStatusChanged()
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: updated}, nil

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

	case model.ActionTaskCreate:
		var in model.TaskCreateRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		title := strings.TrimSpace(in.Title)
		if title == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "task title is required"}
		}
		wsID := strings.TrimSpace(in.WorkspaceID)
		if wsID == "" {
			wsID = targetWS
		}
		var worktreePath string
		branchRef := strings.TrimSpace(in.BranchRef)
		if strings.TrimSpace(in.RootPath) != "" {
			if !e.callerAllowsWorkspace(caller, "__unrestricted_probe__") {
				return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusForbidden, Code: "workspace_out_of_scope", Message: "workspace-restricted caller cannot bind arbitrary root_path"}
			}
			ws, _, err := e.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
				WorkspaceID: wsID,
				RootPath:    in.RootPath,
				Name:        in.WorkspaceName,
			})
			if err != nil {
				return model.ActionInvokeResponse{}, translateStorageError(err)
			}
			wsID = ws.ID
			worktreePath = ws.RootPath
			if branchRef == "" {
				branchRef = ws.DefaultBranch
			}
		} else if wsID != "" {
			if ws, found, err := e.store.GetWorkspace(wsID); err == nil && found {
				worktreePath = ws.RootPath
				if branchRef == "" {
					branchRef = ws.DefaultBranch
				}
			}
		}
		if !e.callerAllowsWorkspace(caller, wsID) {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusForbidden, Code: "workspace_out_of_scope", Message: "task workspace is outside caller scope"}
		}
		if branchRef == "" {
			branchRef = "main"
		}
		segID := strings.TrimSpace(in.SegmentID)
		if segID == "" {
			if br, ok, err := e.store.GetBranch(branchRef); err == nil && ok && br.HeadSegmentID != "" {
				segID = br.HeadSegmentID
			} else {
				segID = e.currentSegmentID()
			}
		}
		now := e.now().UTC()
		taskKind := in.Kind
		var extRef *model.ExternalTaskRef
		if in.ExternalRef != nil {
			cp := *in.ExternalRef
			cp.Connection = strings.TrimSpace(cp.Connection)
			cp.RemoteID = strings.TrimSpace(cp.RemoteID)
			cp.DisplayRef = cp.CanonicalDisplayRef()
			if cp.LastCheckedAt.IsZero() {
				cp.LastCheckedAt = now
			}
			extRef = &cp
			if taskKind == "" {
				taskKind = model.TaskKindExternalWorkflow
			}
		}
		if taskKind == "" {
			taskKind = model.TaskKindInternalFork
		}
		var constraintsCopy *model.ModelInvocationConstraints
		if in.ModelConstraints != nil {
			cp := *in.ModelConstraints
			constraintsCopy = &cp
		}
		taskRec := model.ManagedTask{
			ID:                 strings.TrimSpace(in.ID),
			Kind:               taskKind,
			Workspace:          wsID,
			BranchRef:          branchRef,
			SegmentID:          segID,
			WorktreePath:       worktreePath,
			AnchorMasterMsgID:  strings.TrimSpace(in.AnchorMasterMsgID),
			AcceptanceCriteria: slices.Clone(in.AcceptanceCriteria),
			PreferredModel:     strings.TrimSpace(in.PreferredModel),
			PinnedModelOnly:    in.PinnedModelOnly,
			ModelConstraints:   constraintsCopy,
			ExternalRef:        extRef,
			Harness:            in.Harness,
			Model:              strings.TrimSpace(in.Model),
			Title:              title,
			Status:             "in_progress",
			UpdatedBy:          source,
			Version:            1,
			CreatedAt:          now,
			UpdatedAt:          now,
		}
		taskRec.AvailableActions = model.ComputeTaskAvailableActions(taskRec)
		created, err := e.store.CreateTask(taskRec)
		if err != nil {
			return model.ActionInvokeResponse{}, translateStorageError(err)
		}
		e.syncTaskCache(created)
		tCopy := created
		e.broadcast(model.Event{
			Kind:        model.EventTaskChanged,
			Timestamp:   now,
			WorkspaceID: created.Workspace,
			BranchRef:   created.BranchRef,
			SegmentID:   created.SegmentID,
			Task:        &tCopy,
		})
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: created}, nil

	case model.ActionTaskGet:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "task id is required"}
		}
		t, found, err := e.lookupTask(ctx, targetID)
		if err != nil {
			return model.ActionInvokeResponse{}, translateStorageError(err)
		}
		if !found {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: "task not found"}
		}
		if !e.taskAllowedForCaller(caller, t, targetWS) {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusForbidden, Code: "workspace_out_of_scope", Message: "task is outside caller scope"}
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: t}, nil

	case model.ActionTaskUpdate:
		var in model.TaskUpdateRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if in.Status != nil {
			st := strings.TrimSpace(*in.Status)
			if st != "" && !isValidTaskStatus(st) {
				return model.ActionInvokeResponse{}, &ActionExecError{
					Status:  http.StatusBadRequest,
					Code:    "invalid_status",
					Message: fmt.Sprintf("invalid task status %q", st),
				}
			}
		}
		expVer := in.ExpectedVersion
		if expVer == nil && req.ExpectedVersion != nil {
			v := int(*req.ExpectedVersion)
			expVer = &v
		}
		updated, err := e.store.UpdateTaskWithVersion(targetID, expVer, source, func(t *model.ManagedTask) error {
			if in.Title != nil {
				trimmed := strings.TrimSpace(*in.Title)
				if trimmed == "" {
					return errors.New("task title must not be empty")
				}
				t.Title = trimmed
			}
			if in.Status != nil {
				trimmed := strings.TrimSpace(*in.Status)
				if trimmed != "" {
					if t.NeedsVerification && trimmed != "needs_verification" && trimmed != "cancelled" {
						return storage.ErrTaskNeedsVerification
					}
					t.Status = trimmed
				}
			}
			if in.ProgressNote != nil {
				t.ProgressNote = strings.TrimSpace(*in.ProgressNote)
			}
			if in.Evidence != nil {
				t.Evidence = strings.TrimSpace(*in.Evidence)
			}
			if in.BranchRef != nil {
				t.BranchRef = strings.TrimSpace(*in.BranchRef)
			}
			return nil
		})
		if err != nil {
			return model.ActionInvokeResponse{}, translateStorageError(err)
		}
		e.syncTaskCache(updated)
		tCopy := updated
		e.broadcast(model.Event{
			Kind:        model.EventTaskChanged,
			Timestamp:   e.now().UTC(),
			WorkspaceID: updated.Workspace,
			BranchRef:   updated.BranchRef,
			SegmentID:   updated.SegmentID,
			Task:        &tCopy,
		})
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: updated}, nil

	case model.ActionTaskReport:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "task id is required"}
		}
		var in model.TaskReportRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		expVer := in.ExpectedVersion
		if expVer == nil && req.ExpectedVersion != nil {
			v := int(*req.ExpectedVersion)
			expVer = &v
		}
		updated, err := e.store.UpdateTaskWithVersion(targetID, expVer, source, func(t *model.ManagedTask) error {
			t.ProgressNote = strings.TrimSpace(in.ProgressNote)
			t.Evidence = strings.TrimSpace(in.Evidence)
			return nil
		})
		if err != nil {
			return model.ActionInvokeResponse{}, translateStorageError(err)
		}
		e.syncTaskCache(updated)
		tCopy := updated
		e.broadcast(model.Event{
			Kind:        model.EventTaskChanged,
			Timestamp:   e.now().UTC(),
			WorkspaceID: updated.Workspace,
			BranchRef:   updated.BranchRef,
			SegmentID:   updated.SegmentID,
			Task:        &tCopy,
		})
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: updated}, nil

	case model.ActionTaskComplete:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "task id is required"}
		}
		var expVer *int
		if req.ExpectedVersion != nil {
			v := int(*req.ExpectedVersion)
			expVer = &v
		}
		updated, err := e.store.UpdateTaskWithVersion(targetID, expVer, source, func(t *model.ManagedTask) error {
			if t.NeedsVerification {
				return storage.ErrTaskNeedsVerification
			}
			t.Status = "completed"
			return nil
		})
		if err != nil {
			return model.ActionInvokeResponse{}, translateStorageError(err)
		}
		e.revokeTaskSegmentCredentials(updated.ID)
		e.syncTaskCache(updated)
		tCopy := updated
		e.broadcast(model.Event{
			Kind:        model.EventTaskChanged,
			Timestamp:   e.now().UTC(),
			WorkspaceID: updated.Workspace,
			BranchRef:   updated.BranchRef,
			SegmentID:   updated.SegmentID,
			Task:        &tCopy,
		})
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: updated}, nil

	case model.ActionTaskCancel:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "task id is required"}
		}
		var in model.TaskCancelRequest
		if len(req.Params) > 0 {
			if err := decodeRawParams(req.Params, &in, false); err != nil {
				return model.ActionInvokeResponse{}, err
			}
		}
		if in.ExpectedVersion == nil && req.ExpectedVersion != nil {
			v := int(*req.ExpectedVersion)
			in.ExpectedVersion = &v
		}
		updated, execErr := e.CancelTaskManaged(ctx, caller, targetID, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: updated}, nil

	case model.ActionTaskAttempts:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "task id is required"}
		}
		res, execErr := e.GetTaskAttempts(targetID)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: res}, nil

	case model.ActionTaskRetry:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "task id is required"}
		}
		var in model.TaskRetryRequest
		if len(req.Params) > 0 {
			if err := decodeRawParams(req.Params, &in, false); err != nil {
				return model.ActionInvokeResponse{}, err
			}
		}
		if in.ExpectedVersion == nil && req.ExpectedVersion != nil {
			v := int(*req.ExpectedVersion)
			in.ExpectedVersion = &v
		}
		res, execErr := e.HandleTaskAttemptFailure(ctx, caller, targetID, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	case model.ActionTaskTakeover:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "task id is required"}
		}
		var in model.TaskTakeoverRequest
		if len(req.Params) > 0 {
			if err := decodeRawParams(req.Params, &in, false); err != nil {
				return model.ActionInvokeResponse{}, err
			}
		}
		if in.ExpectedVersion == nil && req.ExpectedVersion != nil {
			v := int(*req.ExpectedVersion)
			in.ExpectedVersion = &v
		}
		res, execErr := e.TakeoverTask(ctx, caller, targetID, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: res.TakenOver, Data: res}, nil

	case model.ActionTaskVerify:
		if targetID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "task id is required"}
		}
		var in model.TaskExternalOpVerifyRequest
		if len(req.Params) > 0 {
			if err := decodeRawParams(req.Params, &in, false); err != nil {
				return model.ActionInvokeResponse{}, err
			}
		}
		if in.ExpectedVersion == nil && req.ExpectedVersion != nil {
			v := int(*req.ExpectedVersion)
			in.ExpectedVersion = &v
		}
		res, execErr := e.VerifyTaskExternalOp(ctx, caller, targetID, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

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
		if caller.Kind != model.CallerOwnerClient {
			if strings.EqualFold(strings.TrimSpace(in.CallerController), "master") {
				return model.ActionInvokeResponse{}, &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "identity_spoof_rejected",
					Message: fmt.Sprintf("caller %q cannot claim master browser control", caller.SourceLabel()),
				}
			}
			in.CallerController = "dot"
		}
		resp, err := e.browser.Execute(ctx, in)
		e.emitStatusChanged()
		if err != nil {
			code := "browser_error"
			status := http.StatusBadRequest
			if resp.ErrorCode != "" {
				code = resp.ErrorCode
				switch code {
				case "master_in_control", "view_unbound":
					status = http.StatusForbidden
				case "control_version_conflict", "tab_mismatch", "origin_mismatch", "outcome_unknown_needs_readback", "readback_required", "duplicate_request_id":
					status = http.StatusConflict
				}
			}
			return model.ActionInvokeResponse{}, &ActionExecError{Status: status, Code: code, Message: err.Error()}
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: resp}, nil

	case model.ActionSegmentList,
		model.ActionSegmentTree,
		model.ActionSegmentRead,
		model.ActionSegmentFork,
		model.ActionSegmentMessage,
		model.ActionSegmentSteer,
		model.ActionSegmentTakeover,
		model.ActionSegmentRelease,
		model.ActionSegmentPause,
		model.ActionSegmentResume,
		model.ActionSegmentCancel,
		model.ActionSegmentSeal,
		model.ActionSegmentMerge:
		return e.executeSegmentAction(ctx, caller, req, targetID, targetWS)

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

	case model.ActionWorkflowPlan,
		model.ActionWorkflowGet,
		model.ActionWorkflowInspect,
		model.ActionWorkflowDispatch,
		model.ActionWorkflowArtifactSubmit,
		model.ActionWorkflowAcceptanceUpdate,
		model.ActionWorkflowReviewStart,
		model.ActionWorkflowReviewVerdict,
		model.ActionWorkflowRework,
		model.ActionWorkflowAccept,
		model.ActionWorkflowDisconnect,
		model.ActionWorkflowVerify,
		model.ActionWorkflowTakeover,
		model.ActionWorkflowMasterTakeover,
		model.ActionWorkflowMasterPrompt,
		model.ActionWorkflowMasterRelease,
		model.ActionWorkflowCancel:
		return e.executeWorkflowAction(ctx, caller, req, targetID, targetWS)

	case model.ActionViewBind:
		return e.executeViewBindAction(ctx, caller, req, targetWS)

	case model.ActionViewRefresh:
		return e.executeViewRefreshAction(ctx, caller, req, targetID)

	case model.ActionViewPin,
		model.ActionViewUnpin,
		model.ActionViewPinList,
		model.ActionViewPinRename,
		model.ActionViewPinReorder,
		model.ActionViewPinReopen,
		model.ActionViewPinCleanup:
		return e.executeGeneratedViewPinAction(ctx, caller, req, targetID, targetWS)

	case model.ActionViewReflexPropose,
		model.ActionViewReflexEnable,
		model.ActionViewReflexReject,
		model.ActionViewReflexDiscover:
		return e.executeGeneratedViewReflexAction(ctx, caller, req, targetID, targetWS)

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

// InvokeAction adapts ExecuteAction to a standard Go error return so UI system
// Apps can share the exact same domain gateway via a thin interface without
// importing internal/core (D32, D81, D102, V2-15, V2-21, V2-42, V2-72).
func (e *Engine) InvokeAction(ctx context.Context, caller model.CallerIdentity, req model.ActionInvokeRequest) (model.ActionInvokeResponse, error) {
	resp, execErr := e.ExecuteAction(ctx, caller, req)
	if execErr != nil {
		return model.ActionInvokeResponse{}, execErr
	}
	return resp, nil
}

// IssueSystemViewGrant mints a scoped CallerAppView capability for a built-in
// system WebView App instance (D86, D134).
func (e *Engine) IssueSystemViewGrant(viewID, workspace string, allowedActions []model.ActionName, allowedObjects []string) (model.CallerIdentity, string, error) {
	if e.auth == nil {
		return model.CallerIdentity{}, "", errors.New("core: auth registry unavailable")
	}
	g, err := e.auth.IssueViewGrant(viewID, workspace, allowedActions, allowedObjects)
	if err != nil {
		return model.CallerIdentity{}, "", err
	}
	return g.Identity, g.Token, nil
}

// RevokeSystemViewGrant immediately invalidates a previously issued system
// WebView App capability token on view close, refresh, crash, or origin change.
func (e *Engine) RevokeSystemViewGrant(token string) {
	if e.auth == nil || strings.TrimSpace(token) == "" {
		return
	}
	e.auth.RevokeScopedToken(token)
}

// SetProtectedSecret updates a protected harness environment secret without
// ever exposing its plaintext value in events, snapshots, history, or chat (V2-43).
func (e *Engine) SetProtectedSecret(key, value string) (model.ConfigView, error) {
	if err := e.ensureRunning(); err != nil {
		return model.ConfigView{}, err
	}
	k := strings.TrimSpace(key)
	if k == "" {
		return model.ConfigView{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_config", Message: "secret key is required"}
	}
	if strings.ContainsAny(k, "=\r\n\x00") {
		return model.ConfigView{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_config", Message: "secret key contains invalid characters"}
	}
	v := strings.TrimSpace(value)
	if v == "" {
		return model.ConfigView{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_config", Message: "secret value is required"}
	}

	e.configWriteMu.Lock()
	defer e.configWriteMu.Unlock()
	next := e.getConfig()
	copiedEnv := make(map[string]string, len(next.Harness.ExtraEnv)+1)
	for ek, ev := range next.Harness.ExtraEnv {
		copiedEnv[ek] = ev
	}
	copiedEnv[k] = v
	next.Harness.ExtraEnv = copiedEnv
	if err := e.applyConfigUpdateWithOp(next, "protected_input", "next_segment", "protected_secret_updated", "", []string{"extra_env." + k}, 0); err != nil {
		return model.ConfigView{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "config_error", Message: err.Error()}
	}
	return e.BuildConfigView("main"), nil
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
