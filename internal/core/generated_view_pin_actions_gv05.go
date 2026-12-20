package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

func translatePinExecError(err error) *ActionExecError {
	if err == nil {
		return nil
	}
	var conflict *storage.VersionConflictError
	if errors.As(err, &conflict) {
		return &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "version_conflict",
			Message: err.Error(),
			Details: model.VersionConflictDetail{
				Object:          conflict.Object,
				TargetID:        conflict.TargetID,
				ExpectedVersion: conflict.ExpectedVersion,
				CurrentVersion:  conflict.CurrentVersion,
			},
		}
	}
	switch {
	case errors.Is(err, ErrPinVersionConflict):
		return &ActionExecError{Status: http.StatusConflict, Code: "version_conflict", Message: err.Error()}
	case errors.Is(err, ErrPinWorkspaceMismatch):
		return &ActionExecError{Status: http.StatusForbidden, Code: "workspace_out_of_scope", Message: err.Error()}
	case errors.Is(err, ErrPinRevoked):
		return &ActionExecError{Status: http.StatusForbidden, Code: "pin_revoked", Message: err.Error()}
	case errors.Is(err, ErrPinUnauthorized):
		return &ActionExecError{Status: http.StatusForbidden, Code: "pin_unauthorized", Message: err.Error()}
	case errors.Is(err, ErrPinForbiddenContent):
		return &ActionExecError{Status: http.StatusBadRequest, Code: "forbidden_pin_content", Message: err.Error()}
	case errors.Is(err, ErrPinInvalid):
		return &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_pin_request", Message: err.Error()}
	case errors.Is(err, ErrPinNotFound):
		return &ActionExecError{Status: http.StatusNotFound, Code: "pin_not_found", Message: err.Error()}
	case errors.Is(err, ErrPinUnavailable):
		return &ActionExecError{Status: http.StatusConflict, Code: "pin_unavailable", Message: err.Error()}
	default:
		return &ActionExecError{Status: http.StatusInternalServerError, Code: "pin_error", Message: err.Error()}
	}
}

func resolvePinActionWorkspace(bodyWS, headerWS string) (string, *ActionExecError) {
	b := strings.TrimSpace(bodyWS)
	h := strings.TrimSpace(headerWS)
	if b != "" && h != "" && b != h {
		return "", &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("pin workspace %q conflicts with header workspace %q", b, h),
		}
	}
	if b != "" {
		return b, nil
	}
	return h, nil
}

// executeGeneratedViewPinAction dispatches official managed Core actions for
// GV-05 pin/unpin/list/rename/reorder/reopen/cleanup through ExecuteAction.
func (e *Engine) executeGeneratedViewPinAction(
	ctx context.Context,
	caller model.CallerIdentity,
	req model.ActionInvokeRequest,
	targetID string,
	targetWS string,
) (model.ActionInvokeResponse, *ActionExecError) {
	_ = ctx
	source := caller.SourceLabel()

	// Reject any raw payload smuggling temporary channels, credentials, raw HTML,
	// selections, sensitive inputs, or unsent drafts before decoding (GV-05 step 2).
	if err := model.ValidatePinRawPayloadNoForbiddenKeys(req.Params); err != nil {
		return model.ActionInvokeResponse{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "forbidden_pin_content",
			Message: err.Error(),
		}
	}

	switch req.Action {
	case model.ActionViewPin:
		var in model.ViewPinRequest
		if execErr := decodeRawParams(req.Params, &in, true); execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		ws, wsErr := resolvePinActionWorkspace(in.WorkspaceID, targetWS)
		if wsErr != nil {
			return model.ActionInvokeResponse{}, wsErr
		}
		in.WorkspaceID = ws
		if in.DefinitionID == "" {
			in.DefinitionID = targetID
		}
		if in.ExpectedVersion == nil && req.ExpectedVersion != nil {
			v := *req.ExpectedVersion
			in.ExpectedVersion = &v
		}
		entry, created, err := e.PinGeneratedView(caller, in)
		if err != nil {
			return model.ActionInvokeResponse{}, translatePinExecError(err)
		}
		return model.ActionInvokeResponse{
			ID:        req.ID,
			Action:    req.Action,
			Source:    source,
			Changed:   created,
			Effective: "immediate",
			Data:      entry,
		}, nil

	case model.ActionViewPinList:
		var in model.ViewPinListRequest
		if execErr := decodeRawParams(req.Params, &in, false); execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		ws, wsErr := resolvePinActionWorkspace(in.WorkspaceID, targetWS)
		if wsErr != nil {
			return model.ActionInvokeResponse{}, wsErr
		}
		reports, err := e.InspectPinnedGeneratedViews(caller, ws, in.ViewerSegmentID)
		if err != nil {
			return model.ActionInvokeResponse{}, translatePinExecError(err)
		}
		return model.ActionInvokeResponse{
			ID:     req.ID,
			Action: req.Action,
			Source: source,
			Data:   reports,
		}, nil

	case model.ActionViewPinReopen:
		var in model.ViewPinReopenRequest
		if execErr := decodeRawParams(req.Params, &in, false); execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		ws, wsErr := resolvePinActionWorkspace(in.WorkspaceID, targetWS)
		if wsErr != nil {
			return model.ActionInvokeResponse{}, wsErr
		}
		in.WorkspaceID = ws
		if strings.TrimSpace(in.PinID) == "" {
			in.PinID = targetID
		}
		reopened, err := e.ReopenPinnedGeneratedView(caller, in)
		if err != nil {
			return model.ActionInvokeResponse{}, translatePinExecError(err)
		}
		return model.ActionInvokeResponse{
			ID:     req.ID,
			Action: req.Action,
			Source: source,
			Data:   reopened,
		}, nil

	case model.ActionViewPinRename:
		var in model.ViewPinRenameRequest
		if execErr := decodeRawParams(req.Params, &in, true); execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		ws, wsErr := resolvePinActionWorkspace(in.WorkspaceID, targetWS)
		if wsErr != nil {
			return model.ActionInvokeResponse{}, wsErr
		}
		in.WorkspaceID = ws
		if strings.TrimSpace(in.PinID) == "" {
			in.PinID = targetID
		}
		if in.ExpectedVersion == 0 && req.ExpectedVersion != nil {
			in.ExpectedVersion = *req.ExpectedVersion
		}
		updated, err := e.RenamePinnedGeneratedView(caller, in)
		if err != nil {
			return model.ActionInvokeResponse{}, translatePinExecError(err)
		}
		return model.ActionInvokeResponse{
			ID:        req.ID,
			Action:    req.Action,
			Source:    source,
			Changed:   true,
			Effective: "immediate",
			Data:      updated,
		}, nil

	case model.ActionViewPinReorder:
		var in model.ViewPinReorderRequest
		if execErr := decodeRawParams(req.Params, &in, true); execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		ws, wsErr := resolvePinActionWorkspace(in.WorkspaceID, targetWS)
		if wsErr != nil {
			return model.ActionInvokeResponse{}, wsErr
		}
		in.WorkspaceID = ws
		ordered, err := e.ReorderPinnedGeneratedViews(caller, in)
		if err != nil {
			return model.ActionInvokeResponse{}, translatePinExecError(err)
		}
		return model.ActionInvokeResponse{
			ID:        req.ID,
			Action:    req.Action,
			Source:    source,
			Changed:   true,
			Effective: "immediate",
			Data:      ordered,
		}, nil

	case model.ActionViewUnpin:
		var in model.ViewUnpinRequest
		if execErr := decodeRawParams(req.Params, &in, false); execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		ws, wsErr := resolvePinActionWorkspace(in.WorkspaceID, targetWS)
		if wsErr != nil {
			return model.ActionInvokeResponse{}, wsErr
		}
		in.WorkspaceID = ws
		if strings.TrimSpace(in.PinID) == "" {
			in.PinID = targetID
		}
		if in.ExpectedVersion == nil && req.ExpectedVersion != nil {
			v := *req.ExpectedVersion
			in.ExpectedVersion = &v
		}
		res, err := e.UnpinGeneratedView(caller, in)
		if err != nil {
			return model.ActionInvokeResponse{}, translatePinExecError(err)
		}
		return model.ActionInvokeResponse{
			ID:        req.ID,
			Action:    req.Action,
			Source:    source,
			Changed:   res.Removed,
			Effective: "immediate",
			Data:      res,
		}, nil

	case model.ActionViewPinCleanup:
		var in model.ViewPinCleanupRequest
		if execErr := decodeRawParams(req.Params, &in, false); execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		ws, wsErr := resolvePinActionWorkspace(in.WorkspaceID, targetWS)
		if wsErr != nil {
			return model.ActionInvokeResponse{}, wsErr
		}
		in.WorkspaceID = ws
		rep, err := e.CleanupOrphanGeneratedViewRevisions(caller, in)
		if err != nil {
			return model.ActionInvokeResponse{}, translatePinExecError(err)
		}
		changed := len(rep.DeletedRevisionKeys) > 0 || len(rep.DeletedSnapshotIDs) > 0
		return model.ActionInvokeResponse{
			ID:        req.ID,
			Action:    req.Action,
			Source:    source,
			Changed:   changed,
			Effective: "immediate",
			Data:      rep,
		}, nil

	default:
		return model.ActionInvokeResponse{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "unknown_action",
			Message: string(req.Action),
		}
	}
}

func authorizePinBodyWorkspace(caller model.CallerIdentity, headerWS string, rawParams json.RawMessage, allowEmpty bool, allowsFn func(model.CallerIdentity, string) bool) *ActionExecError {
	var body struct {
		WorkspaceID string `json:"workspace_id"`
	}
	if err := decodeRawParams(rawParams, &body, false); err != nil {
		return err
	}
	ws, wsErr := resolvePinActionWorkspace(body.WorkspaceID, headerWS)
	if wsErr != nil {
		return wsErr
	}
	if ws == "" && allowEmpty {
		return nil
	}
	if !allowsFn(caller, ws) {
		return &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("pin workspace %q is outside caller scope", ws),
		}
	}
	return nil
}
