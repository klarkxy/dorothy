package core

import (
	"context"
	"net/http"
	"strings"

	"dorothy/internal/model"
)

// executeGeneratedViewReflexAction dispatches official managed Core actions for
// GV-07 view-to-persistent-reflex promotion, owner-confirmed enable, decline,
// and rule discovery (including unpinned/orphan-entry rules).
func (e *Engine) executeGeneratedViewReflexAction(
	ctx context.Context,
	caller model.CallerIdentity,
	req model.ActionInvokeRequest,
	targetID string,
	targetWS string,
) (model.ActionInvokeResponse, *ActionExecError) {
	source := caller.SourceLabel()

	// Fail closed if raw JSON payload tries to smuggle scripts, credentials,
	// temporary view channels, selections, snapshot rows, or fork permissions.
	if err := model.ValidateViewReflexRawPayloadNoForbiddenKeys(req.Params); err != nil {
		return model.ActionInvokeResponse{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "forbidden_view_reflex_content",
			Message: err.Error(),
		}
	}

	switch req.Action {
	case model.ActionViewReflexPropose:
		var in model.GeneratedViewReflexProposeRequest
		if execErr := decodeRawParams(req.Params, &in, true); execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		if strings.TrimSpace(in.WorkspaceID) == "" && strings.TrimSpace(targetWS) != "" {
			in.WorkspaceID = strings.TrimSpace(targetWS)
		}
		if strings.TrimSpace(in.DefinitionID) == "" && strings.TrimSpace(in.SourceExecutionID) == "" && strings.TrimSpace(targetID) != "" {
			in.DefinitionID = strings.TrimSpace(targetID)
		}
		res, execErr := e.ProposeGeneratedViewReflexCandidate(ctx, caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{
			ID:      req.ID,
			Action:  req.Action,
			Source:  source,
			Changed: true,
			Data:    res,
		}, nil

	case model.ActionViewReflexEnable:
		var in model.GeneratedViewReflexEnableRequest
		if execErr := decodeRawParams(req.Params, &in, true); execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		if strings.TrimSpace(in.CandidateID) == "" && strings.TrimSpace(targetID) != "" {
			in.CandidateID = strings.TrimSpace(targetID)
		}
		res, execErr := e.EnableGeneratedViewReflex(caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{
			ID:        req.ID,
			Action:    req.Action,
			Source:    source,
			Changed:   true,
			Effective: "immediate",
			Data:      res,
		}, nil

	case model.ActionViewReflexReject:
		var in model.GeneratedViewReflexRejectRequest
		if execErr := decodeRawParams(req.Params, &in, false); execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		if strings.TrimSpace(in.CandidateID) == "" && strings.TrimSpace(targetID) != "" {
			in.CandidateID = strings.TrimSpace(targetID)
		}
		res, execErr := e.RejectGeneratedViewReflexCandidate(caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{
			ID:      req.ID,
			Action:  req.Action,
			Source:  source,
			Changed: res.Rejected,
			Data:    res,
		}, nil

	case model.ActionViewReflexDiscover:
		var in model.GeneratedViewReflexDiscoverRequest
		if execErr := decodeRawParams(req.Params, &in, false); execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		if strings.TrimSpace(in.WorkspaceID) == "" && strings.TrimSpace(targetWS) != "" {
			in.WorkspaceID = strings.TrimSpace(targetWS)
		}
		if strings.TrimSpace(in.DefinitionID) == "" && strings.TrimSpace(targetID) != "" {
			in.DefinitionID = strings.TrimSpace(targetID)
		}
		res, execErr := e.DiscoverGeneratedViewReflexRules(caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{
			ID:     req.ID,
			Action: req.Action,
			Source: source,
			Data:   res,
		}, nil

	default:
		return model.ActionInvokeResponse{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "unknown_action",
			Message: string(req.Action),
		}
	}
}

// TestRunGeneratedViewReflexCandidateBridge exposes zero-side-effect candidate
// dry-run to trusted UI host chrome without importing internal/core from ui.
func (e *Engine) TestRunGeneratedViewReflexCandidateBridge(
	ctx context.Context,
	caller model.CallerIdentity,
	candID string,
	req model.ReflexTrialRequest,
) (model.ReflexTrialReport, string, error) {
	rep, digest, execErr := e.TestRunGeneratedViewReflexCandidate(ctx, caller, candID, req)
	if execErr != nil {
		return rep, digest, execErr
	}
	return rep, digest, nil
}

// registerGV07Routes mounts the GV-07 HTTP IPC endpoints on Core's loopback server.
func (e *Engine) registerGV07Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/views/reflex/propose", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionViewReflexPropose, "", raw, http.StatusCreated, true)
	}))
	mux.HandleFunc("POST /v1/views/reflex/enable", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionViewReflexEnable, "", raw, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/views/reflex/reject", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, false)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionViewReflexReject, "", raw, http.StatusOK, true)
	}))
	mux.HandleFunc("GET /v1/views/reflex/discover", e.withReflexCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		req := model.GeneratedViewReflexDiscoverRequest{
			WorkspaceID:  strings.TrimSpace(r.URL.Query().Get("workspace")),
			DefinitionID: strings.TrimSpace(r.URL.Query().Get("def")),
			IncludeAll:   parseBoolQuery(r, "all"),
		}
		e.invokeHTTPAction(w, r, caller, model.ActionViewReflexDiscover, "", req, http.StatusOK, true)
	}))
}
