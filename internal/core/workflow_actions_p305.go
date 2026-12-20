package core

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"dorothy/internal/model"
)

func (e *Engine) workflowAllowedForCaller(caller model.CallerIdentity, wf WorkflowPlan, requestedWS string) bool {
	ws := firstNonEmptyString(strings.TrimSpace(wf.WorkspaceID), strings.TrimSpace(requestedWS))
	if ws != "" && !e.callerAllowsWorkspace(caller, ws) {
		return false
	}
	if caller.Kind == model.CallerSegmentAttempt && caller.Scope.TaskID != "" {
		matched := wf.ParentTaskID == caller.Scope.TaskID
		if !matched {
			for _, s := range wf.Steps {
				if s.TaskID == caller.Scope.TaskID {
					matched = true
					break
				}
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func (e *Engine) authorizeWorkflowCaller(caller model.CallerIdentity, workflowID, targetWS string) *ActionExecError {
	if strings.TrimSpace(workflowID) == "" {
		return nil
	}
	wf, ok, err := e.GetWorkflowPlan(workflowID)
	if err != nil {
		return translateStorageError(err)
	}
	if !ok {
		return nil
	}
	if !e.workflowAllowedForCaller(caller, wf, targetWS) {
		return &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("caller %q is not authorized to access workflow %q", caller.SourceLabel(), wf.WorkflowID),
		}
	}
	return nil
}

// executeWorkflowAction dispatches official Core/Dot `workflow.*` actions through
// Engine.ExecuteAction and HTTP IPC (`/v1/actions/invoke` + `/v1/workflows/...`) (P3-05).
func (e *Engine) executeWorkflowAction(
	ctx context.Context,
	caller model.CallerIdentity,
	req model.ActionInvokeRequest,
	targetID string,
	targetWS string,
) (model.ActionInvokeResponse, *ActionExecError) {
	source := caller.SourceLabel()

	switch req.Action {
	case model.ActionWorkflowPlan:
		var in WorkflowPlanRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.WorkspaceID) == "" && strings.TrimSpace(targetWS) != "" {
			in.WorkspaceID = strings.TrimSpace(targetWS)
		}
		if strings.TrimSpace(in.WorkspaceID) != "" && !e.callerAllowsWorkspace(caller, in.WorkspaceID) {
			return model.ActionInvokeResponse{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "workspace_out_of_scope",
				Message: fmt.Sprintf("workspace %q is outside caller scope", in.WorkspaceID),
			}
		}
		plan, execErr := e.CreateWorkflowPlan(ctx, caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: plan}, nil

	case model.ActionWorkflowGet:
		wfID := strings.TrimSpace(targetID)
		if wfID == "" {
			var in struct {
				WorkflowID string `json:"workflow_id"`
			}
			if err := decodeRawParams(req.Params, &in, false); err != nil {
				return model.ActionInvokeResponse{}, err
			}
			wfID = strings.TrimSpace(in.WorkflowID)
		}
		if wfID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "workflow_id is required"}
		}
		if authErr := e.authorizeWorkflowCaller(caller, wfID, targetWS); authErr != nil {
			return model.ActionInvokeResponse{}, authErr
		}
		plan, ok, err := e.GetWorkflowPlan(wfID)
		if err != nil {
			return model.ActionInvokeResponse{}, translateStorageError(err)
		}
		if !ok {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", wfID)}
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: false, Data: plan}, nil

	case model.ActionWorkflowInspect:
		wfID := strings.TrimSpace(targetID)
		if wfID == "" {
			var in struct {
				WorkflowID string `json:"workflow_id"`
			}
			if err := decodeRawParams(req.Params, &in, false); err != nil {
				return model.ActionInvokeResponse{}, err
			}
			wfID = strings.TrimSpace(in.WorkflowID)
		}
		if wfID == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "workflow_id is required"}
		}
		if authErr := e.authorizeWorkflowCaller(caller, wfID, targetWS); authErr != nil {
			return model.ActionInvokeResponse{}, authErr
		}
		rep, err := e.InspectWorkflow(wfID)
		if err != nil {
			return model.ActionInvokeResponse{}, translateStorageError(err)
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: false, Data: rep}, nil

	case model.ActionWorkflowDispatch:
		var in DispatchWorkflowStepRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.WorkflowID) == "" {
			in.WorkflowID = strings.TrimSpace(targetID)
		}
		if authErr := e.authorizeWorkflowCaller(caller, in.WorkflowID, targetWS); authErr != nil {
			return model.ActionInvokeResponse{}, authErr
		}
		res, execErr := e.DispatchWorkflowStep(ctx, caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	case model.ActionWorkflowArtifactSubmit:
		var in SubmitStepArtifactRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.WorkflowID) == "" {
			in.WorkflowID = strings.TrimSpace(targetID)
		}
		if authErr := e.authorizeWorkflowCaller(caller, in.WorkflowID, targetWS); authErr != nil {
			return model.ActionInvokeResponse{}, authErr
		}
		art, execErr := e.SubmitWorkflowStepArtifact(ctx, caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: art}, nil

	case model.ActionWorkflowAcceptanceUpdate:
		var in UpdateStepAcceptanceRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.WorkflowID) == "" {
			in.WorkflowID = strings.TrimSpace(targetID)
		}
		if authErr := e.authorizeWorkflowCaller(caller, in.WorkflowID, targetWS); authErr != nil {
			return model.ActionInvokeResponse{}, authErr
		}
		st, execErr := e.UpdateWorkflowStepAcceptanceCriteria(caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: st}, nil

	case model.ActionWorkflowReviewStart:
		var in StartIndependentReviewRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.WorkflowID) == "" {
			in.WorkflowID = strings.TrimSpace(targetID)
		}
		if authErr := e.authorizeWorkflowCaller(caller, in.WorkflowID, targetWS); authErr != nil {
			return model.ActionInvokeResponse{}, authErr
		}
		res, execErr := e.StartIndependentStepReview(ctx, caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	case model.ActionWorkflowReviewVerdict:
		var in SubmitReviewVerdictRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.WorkflowID) == "" {
			in.WorkflowID = strings.TrimSpace(targetID)
		}
		if authErr := e.authorizeWorkflowCaller(caller, in.WorkflowID, targetWS); authErr != nil {
			return model.ActionInvokeResponse{}, authErr
		}
		rec, execErr := e.SubmitIndependentReviewVerdict(ctx, caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: rec}, nil

	case model.ActionWorkflowRework:
		var in StartStepReworkRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.WorkflowID) == "" {
			in.WorkflowID = strings.TrimSpace(targetID)
		}
		if authErr := e.authorizeWorkflowCaller(caller, in.WorkflowID, targetWS); authErr != nil {
			return model.ActionInvokeResponse{}, authErr
		}
		res, execErr := e.StartWorkflowStepRework(ctx, caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	case model.ActionWorkflowAccept:
		var in AcceptStepRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.WorkflowID) == "" {
			in.WorkflowID = strings.TrimSpace(targetID)
		}
		if authErr := e.authorizeWorkflowCaller(caller, in.WorkflowID, targetWS); authErr != nil {
			return model.ActionInvokeResponse{}, authErr
		}
		res, execErr := e.AcceptAndMergeWorkflowStep(ctx, caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	case model.ActionWorkflowDisconnect:
		var in StepDisconnectRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.WorkflowID) == "" {
			in.WorkflowID = strings.TrimSpace(targetID)
		}
		if authErr := e.authorizeWorkflowCaller(caller, in.WorkflowID, targetWS); authErr != nil {
			return model.ActionInvokeResponse{}, authErr
		}
		res, execErr := e.HandleWorkflowStepDisconnect(ctx, caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	case model.ActionWorkflowVerify:
		var in StepWriteSceneVerifyRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.WorkflowID) == "" {
			in.WorkflowID = strings.TrimSpace(targetID)
		}
		if authErr := e.authorizeWorkflowCaller(caller, in.WorkflowID, targetWS); authErr != nil {
			return model.ActionInvokeResponse{}, authErr
		}
		res, execErr := e.VerifyWorkflowStepWriteScene(ctx, caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	case model.ActionWorkflowTakeover:
		var in StepCrossHarnessTakeoverRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.WorkflowID) == "" {
			in.WorkflowID = strings.TrimSpace(targetID)
		}
		if authErr := e.authorizeWorkflowCaller(caller, in.WorkflowID, targetWS); authErr != nil {
			return model.ActionInvokeResponse{}, authErr
		}
		res, execErr := e.TakeoverWorkflowStepCrossHarness(ctx, caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: res.Takeover.TakenOver, Data: res}, nil

	case model.ActionWorkflowMasterTakeover:
		var in MasterStepTakeoverRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.WorkflowID) == "" {
			in.WorkflowID = strings.TrimSpace(targetID)
		}
		res, execErr := e.MasterTakeoverWorkflowStep(caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	case model.ActionWorkflowMasterPrompt:
		var in MasterStepPromptRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.WorkflowID) == "" {
			in.WorkflowID = strings.TrimSpace(targetID)
		}
		res, execErr := e.MasterInjectWorkflowStepPrompt(ctx, caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	case model.ActionWorkflowMasterRelease:
		var in MasterStepReleaseRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.WorkflowID) == "" {
			in.WorkflowID = strings.TrimSpace(targetID)
		}
		res, execErr := e.MasterReleaseWorkflowStep(caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	case model.ActionWorkflowCancel:
		var in WorkflowCancelRequest
		if err := decodeRawParams(req.Params, &in, false); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.WorkflowID) == "" {
			in.WorkflowID = strings.TrimSpace(targetID)
		}
		if authErr := e.authorizeWorkflowCaller(caller, in.WorkflowID, targetWS); authErr != nil {
			return model.ActionInvokeResponse{}, authErr
		}
		res, execErr := e.CancelWorkflow(ctx, caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	default:
		return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "unknown_action", Message: string(req.Action)}
	}
}

func (e *Engine) registerWorkflowRoutes(mux *http.ServeMux) {
	postAction := func(pattern string, action model.ActionName, required bool, status int) {
		mux.HandleFunc(pattern, e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
			raw, err := readRawIPCBody(r, required)
			if err != nil {
				writeIPCError(w, err.Status, err.Code, err.Message)
				return
			}
			e.invokeHTTPAction(w, r, caller, action, r.PathValue("id"), raw, status, true)
		}))
	}

	postAction("POST /v1/workflows", model.ActionWorkflowPlan, true, http.StatusCreated)
	mux.HandleFunc("GET /v1/workflows/{id}", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionWorkflowGet, r.PathValue("id"), nil, http.StatusOK, true)
	}))
	mux.HandleFunc("GET /v1/workflows/{id}/inspect", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionWorkflowInspect, r.PathValue("id"), nil, http.StatusOK, true)
	}))
	postAction("POST /v1/workflows/{id}/dispatch", model.ActionWorkflowDispatch, true, http.StatusOK)
	postAction("POST /v1/workflows/{id}/artifacts", model.ActionWorkflowArtifactSubmit, true, http.StatusOK)
	postAction("POST /v1/workflows/{id}/acceptance", model.ActionWorkflowAcceptanceUpdate, true, http.StatusOK)
	postAction("POST /v1/workflows/{id}/reviews", model.ActionWorkflowReviewStart, true, http.StatusCreated)
	postAction("POST /v1/workflows/{id}/reviews/verdict", model.ActionWorkflowReviewVerdict, true, http.StatusOK)
	postAction("POST /v1/workflows/{id}/rework", model.ActionWorkflowRework, true, http.StatusOK)
	postAction("POST /v1/workflows/{id}/accept", model.ActionWorkflowAccept, true, http.StatusOK)
	postAction("POST /v1/workflows/{id}/disconnect", model.ActionWorkflowDisconnect, true, http.StatusOK)
	postAction("POST /v1/workflows/{id}/verify", model.ActionWorkflowVerify, true, http.StatusOK)
	postAction("POST /v1/workflows/{id}/takeover", model.ActionWorkflowTakeover, true, http.StatusOK)
	postAction("POST /v1/workflows/{id}/master/takeover", model.ActionWorkflowMasterTakeover, true, http.StatusOK)
	postAction("POST /v1/workflows/{id}/master/prompt", model.ActionWorkflowMasterPrompt, true, http.StatusOK)
	postAction("POST /v1/workflows/{id}/master/release", model.ActionWorkflowMasterRelease, true, http.StatusOK)
	postAction("POST /v1/workflows/{id}/cancel", model.ActionWorkflowCancel, false, http.StatusOK)
}
