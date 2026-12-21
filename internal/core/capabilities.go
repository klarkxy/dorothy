package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"dorothy/internal/capability"
	"dorothy/internal/model"
	"dorothy/internal/persona"
)

func (e *Engine) initCapabilitiesLocked() {
	if e.caps == nil {
		e.caps = capability.NewManager(capability.ManagerOptions{
			WrapExternal: persona.WrapExternalContent,
			Now:          e.nowFn,
			Persistence: capability.PersistenceHooks{
				SaveConnection: func(cfg model.CapabilityConnectionConfig) error {
					if e.store == nil {
						return nil
					}
					return e.store.SaveCapabilityConnection(cfg)
				},
				DeleteConnection: func(name string) error {
					if e.store == nil {
						return nil
					}
					return e.store.DeleteCapabilityConnection(name)
				},
				SaveWait: func(rec model.CapabilityWaitRecord) error {
					if e.store == nil {
						return nil
					}
					return e.store.SaveCapabilityWait(rec)
				},
			},
			OnNotify: func(wait model.CapabilityWaitRecord, res model.CapabilityInvokeResult) {
				e.onCapabilityWaitNotified(wait, res)
			},
			OnCatalogEvent: func(payload model.CapabilityEventPayload) {
				e.emitCapabilityChanged(payload)
			},
		})
	}
	if e.store != nil {
		conns, _ := e.store.ListCapabilityConnections()
		waits, _ := e.store.ListCapabilityWaits()
		e.caps.Restore(conns, waits)
	}
}

// Capabilities returns the Engine's explicit external capability manager (P2-13).
func (e *Engine) Capabilities() *capability.Manager {
	return e.caps
}

func (e *Engine) onCapabilityWaitNotified(wait model.CapabilityWaitRecord, res model.CapabilityInvokeResult) {
	summary := fmt.Sprintf("[外部等待已完成] %s (%s @ %s): %s", wait.Source, wait.ObjectRef, wait.TargetRevision, res.Summary)
	if e.history != nil {
		msg, err := e.history.Append(model.SpeakerSystem, summary, "", "capability_wait:"+wait.ID)
		if err == nil {
			e.broadcast(model.Event{
				Kind:      model.EventMessageAdded,
				Timestamp: e.now().UTC(),
				Message:   &msg,
			})
		}
	}
	// Emit deterministic notification without enqueueing an ACP inference turn (V2-11, V2-19).
	e.broadcast(model.Event{
		Kind:      model.EventCapabilityNotification,
		Timestamp: e.now().UTC(),
		Capability: &model.CapabilityEventPayload{
			Connection:     wait.Connection,
			Operation:      wait.Operation,
			WaitID:         wait.ID,
			ObjectRef:      wait.ObjectRef,
			TargetRevision: wait.TargetRevision,
			Summary:        summary,
			WokeModel:      false,
		},
	})
}

func (e *Engine) emitCapabilityChanged(payload model.CapabilityEventPayload) {
	payload.WokeModel = false
	e.broadcast(model.Event{
		Kind:       model.EventCapabilityChanged,
		Timestamp:  e.now().UTC(),
		Capability: &payload,
	})
}

// resolveCapabilityAuthContext derives canonical targetID and connection workspace
// before AuthorizeAction runs so AppView/ReflexRule AllowedObjects and SegmentScope
// workspace restrictions cannot be bypassed via params (P2-13).
func (e *Engine) resolveCapabilityAuthContext(
	caller model.CallerIdentity,
	req model.ActionInvokeRequest,
	targetID string,
	targetWS string,
) (string, string, *ActionExecError) {
	if e.caps == nil {
		return targetID, targetWS, nil
	}

	connName := ""
	opName := ""
	cleanTarget := strings.TrimSpace(targetID)

	switch req.Action {
	case model.ActionAppRemove, model.ActionAppProbe:
		connName = strings.ToLower(cleanTarget)
		targetID = connName
	case model.ActionAppRevoke, model.ActionAppInvoke, model.ActionAppRefresh:
		if cleanTarget != "" {
			c, o := splitCapabilityTarget(cleanTarget)
			connName = strings.ToLower(strings.TrimSpace(c))
			opName = strings.ToLower(strings.TrimSpace(o))
		}
		if len(req.Params) > 0 {
			var probe struct {
				Connection string `json:"connection"`
				Operation  string `json:"operation"`
			}
			if json.Unmarshal(req.Params, &probe) == nil {
				pConn := strings.ToLower(strings.TrimSpace(probe.Connection))
				pOp := strings.ToLower(strings.TrimSpace(probe.Operation))
				if connName != "" && pConn != "" && connName != pConn {
					return targetID, targetWS, &ActionExecError{Status: http.StatusBadRequest, Code: "target_mismatch", Message: "request body connection does not match target connection"}
				}
				if opName != "" && pOp != "" && opName != pOp {
					return targetID, targetWS, &ActionExecError{Status: http.StatusBadRequest, Code: "target_mismatch", Message: "request body operation does not match target operation"}
				}
				if connName == "" {
					connName = pConn
				}
				if opName == "" {
					opName = pOp
				}
			}
		}
		if connName != "" && opName != "" {
			targetID = connName + "/" + opName
		} else if connName != "" {
			targetID = connName
		}
	case model.ActionAppWatch:
		if len(req.Params) > 0 {
			var probe struct {
				Connection string `json:"connection"`
				Operation  string `json:"operation"`
			}
			if json.Unmarshal(req.Params, &probe) == nil {
				connName = strings.ToLower(strings.TrimSpace(probe.Connection))
				opName = strings.ToLower(strings.TrimSpace(probe.Operation))
			}
		}
		paramTarget := ""
		if connName != "" && opName != "" {
			paramTarget = connName + "/" + opName
		} else if connName != "" {
			paramTarget = connName
		}
		if cleanTarget != "" && paramTarget != "" && !strings.EqualFold(cleanTarget, paramTarget) {
			return targetID, targetWS, &ActionExecError{
				Status:  http.StatusBadRequest,
				Code:    "target_mismatch",
				Message: fmt.Sprintf("target_id %q does not match watch target %q", cleanTarget, paramTarget),
			}
		}
		if paramTarget != "" {
			targetID = paramTarget
		}
	case model.ActionAppRegister:
		if len(req.Params) > 0 {
			var probe struct {
				Name      string `json:"name"`
				Workspace string `json:"workspace"`
			}
			if json.Unmarshal(req.Params, &probe) == nil {
				if ws := strings.TrimSpace(probe.Workspace); ws != "" {
					if targetWS != "" && targetWS != ws {
						return targetID, targetWS, &ActionExecError{
							Status:  http.StatusForbidden,
							Code:    "workspace_out_of_scope",
							Message: fmt.Sprintf("registration workspace %q conflicts with requested workspace %q", ws, targetWS),
						}
					}
					targetWS = ws
				}
			}
		}
	case model.ActionAppWatchList:
		if len(req.Params) > 0 {
			var probe struct {
				Connection string `json:"connection"`
			}
			if json.Unmarshal(req.Params, &probe) == nil {
				connName = strings.ToLower(strings.TrimSpace(probe.Connection))
			}
		}
		if cleanTarget != "" && connName != "" && !strings.EqualFold(cleanTarget, connName) {
			return targetID, targetWS, &ActionExecError{
				Status:  http.StatusBadRequest,
				Code:    "target_mismatch",
				Message: fmt.Sprintf("target_id %q does not match watch list connection %q", cleanTarget, connName),
			}
		}
		if connName != "" {
			targetID = connName
		} else if cleanTarget != "" {
			connName = strings.ToLower(cleanTarget)
			targetID = connName
		}
	case model.ActionAppEvent:
		if len(req.Params) > 0 {
			var probe struct {
				Connection string `json:"connection"`
			}
			if json.Unmarshal(req.Params, &probe) == nil {
				connName = strings.ToLower(strings.TrimSpace(probe.Connection))
			}
		}
		if cleanTarget != "" && connName != "" && !strings.EqualFold(cleanTarget, connName) {
			return targetID, targetWS, &ActionExecError{
				Status:  http.StatusBadRequest,
				Code:    "target_mismatch",
				Message: fmt.Sprintf("target_id %q does not match event connection %q", cleanTarget, connName),
			}
		}
		if connName != "" {
			targetID = connName
		} else if cleanTarget != "" {
			connName = strings.ToLower(cleanTarget)
			targetID = connName
		}
	}

	// Unify connection-level ("gh-local") vs op-level ("gh-local/pr-view") AllowedObjects matching.
	authTargetID := targetID
	if (caller.Kind == model.CallerAppView || caller.Kind == model.CallerReflexRule) && len(caller.AllowedObjects) > 0 && targetID != "" {
		if matched, ok := matchAppAllowedObject(caller.AllowedObjects, req.Action, targetID, connName); ok {
			authTargetID = matched
		}
	}

	if connName != "" {
		if boundWS, exists := e.caps.ConnectionWorkspace(connName); exists {
			if boundWS != "" {
				if targetWS != "" && targetWS != boundWS {
					return authTargetID, targetWS, &ActionExecError{
						Status:  http.StatusForbidden,
						Code:    "workspace_out_of_scope",
						Message: fmt.Sprintf("capability %q belongs to workspace %q, not %q", connName, boundWS, targetWS),
					}
				}
				targetWS = boundWS
			} else if !callerAllowsUnboundCapability(caller, targetID, connName) {
				return authTargetID, targetWS, &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "workspace_out_of_scope",
					Message: fmt.Sprintf("unbound global capability %q is outside caller workspace scope", connName),
				}
			}
		}
	}
	return authTargetID, targetWS, nil
}

func matchAppAllowedObject(allowedObjects []string, action model.ActionName, targetID, connName string) (string, bool) {
	for _, obj := range allowedObjects {
		if obj == targetID {
			return obj, true
		}
	}
	// Connection-level grant ("gh-local") permits op-level targets ("gh-local/pr-view").
	if c, _, ok := strings.Cut(targetID, "/"); ok && c != "" {
		for _, obj := range allowedObjects {
			if obj == c {
				return obj, true
			}
		}
	}
	// Op-level grant ("gh-local/pr-view") permits connection-scoped watch listing (results filtered to granted ops).
	if action == model.ActionAppWatchList && connName != "" && targetID == connName {
		prefix := connName + "/"
		for _, obj := range allowedObjects {
			if strings.HasPrefix(obj, prefix) {
				return obj, true
			}
		}
	}
	return "", false
}

func callerAllowsUnboundCapability(caller model.CallerIdentity, targetID, connName string) bool {
	switch caller.Kind {
	case model.CallerSegmentAttempt:
		return !caller.Scope.IsProjectRestricted()
	case model.CallerAppView, model.CallerReflexRule:
		if strings.TrimSpace(caller.Workspace) == "" {
			return true
		}
		if len(caller.AllowedObjects) == 0 {
			return false
		}
		prefix := connName + "/"
		for _, obj := range caller.AllowedObjects {
			if obj == targetID || (connName != "" && (obj == connName || strings.HasPrefix(obj, prefix))) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

func fromCapabilityError(err *capability.Error) *ActionExecError {
	return &ActionExecError{
		Status:  err.Status,
		Code:    err.Code,
		Message: err.Message,
	}
}

func (e *Engine) executeCapabilityAction(
	ctx context.Context,
	caller model.CallerIdentity,
	req model.ActionInvokeRequest,
	targetID string,
	targetWS string,
) (model.ActionInvokeResponse, *ActionExecError) {
	if e.caps == nil {
		return model.ActionInvokeResponse{}, &ActionExecError{
			Status:  http.StatusServiceUnavailable,
			Code:    "capability_unavailable",
			Message: "capability manager is not initialized",
		}
	}
	source := caller.SourceLabel()

	switch req.Action {
	case model.ActionAppList:
		var p struct {
			All    bool    `json:"all"`
			Search *string `json:"search"`
			Offset int     `json:"offset"`
		}
		if err := decodeRawParams(req.Params, &p, false); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if p.Offset < 0 || (p.Offset != 0 && p.Search == nil) || (p.Search != nil && strings.TrimSpace(*p.Search) == "") {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "search requires text and a non-negative offset"}
		}

		wsFilter := strings.TrimSpace(targetWS)
		var allowedObjects []string
		switch caller.Kind {
		case model.CallerAppView, model.CallerReflexRule:
			if wsFilter == "" {
				wsFilter = strings.TrimSpace(caller.Workspace)
			}
			allowedObjects = caller.AllowedObjects
		}
		catalog := e.caps.ListCatalog
		if p.Search != nil {
			catalog = e.caps.OperationCatalog
		}
		cat := catalog(p.All, wsFilter, allowedObjects)
		// Enforce unbound-connection default-deny for project/workspace-restricted callers (PR #55 review item 2).
		needsFilter := (caller.Kind == model.CallerSegmentAttempt && caller.Scope.IsProjectRestricted()) ||
			((caller.Kind == model.CallerAppView || caller.Kind == model.CallerReflexRule) && strings.TrimSpace(caller.Workspace) != "")
		if needsFilter {
			filteredConns := make([]model.CapabilityHealth, 0, len(cat.Connections))
			allowedConns := make(map[string]bool)
			for _, c := range cat.Connections {
				if c.Workspace == "" {
					if !callerAllowsUnboundCapability(caller, c.Connection, c.Connection) {
						continue
					}
				} else if caller.Kind == model.CallerSegmentAttempt && !caller.Scope.AllowsProject(c.Workspace) {
					continue
				} else if (caller.Kind == model.CallerAppView || caller.Kind == model.CallerReflexRule) && c.Workspace != strings.TrimSpace(caller.Workspace) {
					continue
				}
				filteredConns = append(filteredConns, c)
				allowedConns[c.Connection] = true
			}
			filteredOps := make([]model.CapabilityOperationStatus, 0, len(cat.Operations))
			for _, op := range cat.Operations {
				if allowedConns[op.Connection] {
					filteredOps = append(filteredOps, op)
				}
			}
			cat.Connections = filteredConns
			cat.Operations = filteredOps
		}
		// Never search the unfiltered catalog or return raw upstream metadata.
		if p.Search != nil {
			page := searchManagedOperations(cat.Operations, *p.Search, p.Offset)
			return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: page}, nil
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: cat}, nil

	case model.ActionAppRegister:
		var cfg model.CapabilityConnectionConfig
		if err := decodeRawParams(req.Params, &cfg, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		health, capErr := e.caps.RegisterConnection(cfg)
		if capErr != nil {
			return model.ActionInvokeResponse{}, fromCapabilityError(capErr)
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Effective: "immediate", Data: health}, nil

	case model.ActionAppRemove:
		connName := strings.TrimSpace(targetID)
		if connName == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "connection name is required"}
		}
		report, capErr := e.caps.RemoveConnection(connName)
		if capErr != nil {
			return model.ActionInvokeResponse{}, fromCapabilityError(capErr)
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Effective: "immediate", Data: report}, nil

	case model.ActionAppProbe:
		connName := strings.TrimSpace(targetID)
		if connName == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "connection name is required"}
		}
		health, capErr := e.caps.ProbeConnection(ctx, connName)
		if capErr != nil {
			return model.ActionInvokeResponse{}, fromCapabilityError(capErr)
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: false, Data: health}, nil

	case model.ActionAppRevoke:
		connName, opName := splitCapabilityTarget(targetID)
		if connName == "" || opName == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "connection and operation are required"}
		}
		var in model.CapabilityRevokeRequest
		_ = decodeRawParams(req.Params, &in, false)
		report, capErr := e.caps.RevokeOperation(connName, opName, in.Reason)
		if capErr != nil {
			return model.ActionInvokeResponse{}, fromCapabilityError(capErr)
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Effective: "immediate", Data: report}, nil

	case model.ActionAppInvoke:
		var in model.CapabilityInvokeRequest
		if err := decodeRawParams(req.Params, &in, false); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.FilePath) != "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "file_path_not_allowed", Message: "server-side file_path is forbidden; read files client-side and pass via stdin or input"}
		}
		c, o := splitCapabilityTarget(targetID)
		if c != "" && in.Connection != "" && !strings.EqualFold(c, strings.TrimSpace(in.Connection)) {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "target_mismatch", Message: "request body connection does not match target connection"}
		}
		if o != "" && in.Operation != "" && !strings.EqualFold(o, strings.TrimSpace(in.Operation)) {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "target_mismatch", Message: "request body operation does not match target operation"}
		}
		if c != "" {
			in.Connection = c
		}
		if o != "" {
			in.Operation = o
		}
		if strings.TrimSpace(in.Connection) == "" || strings.TrimSpace(in.Operation) == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "connection and operation are required"}
		}
		res, capErr := e.caps.Invoke(ctx, in)
		if capErr != nil {
			return model.ActionInvokeResponse{}, fromCapabilityError(capErr)
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: res.ReadbackPerformed, Data: res}, nil

	case model.ActionAppRefresh:
		var in model.CapabilityInvokeRequest
		if err := decodeRawParams(req.Params, &in, false); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if strings.TrimSpace(in.FilePath) != "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "file_path_not_allowed", Message: "server-side file_path is forbidden; read files client-side and pass via stdin or input"}
		}
		c, o := splitCapabilityTarget(targetID)
		if c != "" && in.Connection != "" && !strings.EqualFold(c, strings.TrimSpace(in.Connection)) {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "target_mismatch", Message: "request body connection does not match target connection"}
		}
		if o != "" && in.Operation != "" && !strings.EqualFold(o, strings.TrimSpace(in.Operation)) {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "target_mismatch", Message: "request body operation does not match target operation"}
		}
		if c != "" {
			in.Connection = c
		}
		if o != "" {
			in.Operation = o
		}
		if strings.TrimSpace(in.Connection) == "" || strings.TrimSpace(in.Operation) == "" {
			return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "connection and operation are required"}
		}
		res, capErr := e.caps.RefreshOperation(ctx, in)
		if capErr != nil {
			return model.ActionInvokeResponse{}, fromCapabilityError(capErr)
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: false, Data: res}, nil

	case model.ActionAppWatch:
		var spec model.CapabilityWaitSpec
		if err := decodeRawParams(req.Params, &spec, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		rec, capErr := e.caps.RegisterWait(spec)
		if capErr != nil {
			return model.ActionInvokeResponse{}, fromCapabilityError(capErr)
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: rec}, nil

	case model.ActionAppWatchList:
		var p struct {
			Connection string `json:"connection"`
		}
		_ = decodeRawParams(req.Params, &p, false)
		connFilter := strings.TrimSpace(p.Connection)
		if connFilter == "" {
			connFilter = strings.TrimSpace(targetID)
		}
		waits := e.caps.ListWaits(connFilter)
		reqWS := strings.TrimSpace(targetWS)
		filtered := make([]model.CapabilityWaitRecord, 0, len(waits))
		for _, w := range waits {
			connWS, _ := e.caps.ConnectionWorkspace(w.Connection)
			addr := w.Connection + "/" + w.Operation
			if connWS == "" {
				if !callerAllowsUnboundCapability(caller, addr, w.Connection) {
					continue
				}
			} else if reqWS != "" && connWS != reqWS {
				continue
			}
			switch caller.Kind {
			case model.CallerSegmentAttempt:
				if caller.Scope.IsProjectRestricted() && connWS != "" && !caller.Scope.AllowsProject(connWS) {
					continue
				}
			case model.CallerAppView, model.CallerReflexRule:
				if callerWS := strings.TrimSpace(caller.Workspace); callerWS != "" && connWS != "" && connWS != callerWS {
					continue
				}
				if len(caller.AllowedObjects) > 0 {
					allowed := false
					for _, obj := range caller.AllowedObjects {
						if obj == w.Connection || obj == addr || obj == w.ID {
							allowed = true
							break
						}
					}
					if !allowed {
						continue
					}
				}
			}
			filtered = append(filtered, w)
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: filtered}, nil

	case model.ActionAppEvent:
		var evt model.CapabilityExternalEvent
		if err := decodeRawParams(req.Params, &evt, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		outcomes, capErr := e.caps.HandleExternalEvent(ctx, evt)
		if capErr != nil {
			return model.ActionInvokeResponse{}, fromCapabilityError(capErr)
		}
		changed := false
		for _, out := range outcomes {
			if out.Notified || out.CatalogRefreshed {
				changed = true
			}
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: changed, Data: outcomes}, nil

	default:
		return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "unknown_action", Message: string(req.Action)}
	}
}

func splitCapabilityTarget(targetID string) (string, string) {
	c, o, ok := strings.Cut(strings.TrimSpace(targetID), "/")
	if !ok {
		return strings.TrimSpace(targetID), ""
	}
	return strings.TrimSpace(c), strings.TrimSpace(o)
}

func (e *Engine) registerCapabilityRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/apps", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		q := r.URL.Query()
		params := map[string]any{"all": parseBoolQuery(r, "all")}
		if q.Has("search") {
			params["search"] = q.Get("search")
		}
		if q.Has("offset") {
			n, err := strconv.Atoi(q.Get("offset"))
			if err != nil || n < 0 || !q.Has("search") {
				writeIPCError(w, http.StatusBadRequest, "invalid_request", "offset requires search and a non-negative integer")
				return
			}
			params["offset"] = n
		}
		e.invokeHTTPAction(w, r, caller, model.ActionAppList, "", params, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/apps/register", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionAppRegister, "", raw, http.StatusCreated, true)
	}))
	mux.HandleFunc("POST /v1/apps/{name}/remove", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionAppRemove, r.PathValue("name"), nil, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/apps/{name}/probe", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionAppProbe, r.PathValue("name"), nil, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/apps/{name}/ops/{op}/revoke", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, false)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		target := r.PathValue("name") + "/" + r.PathValue("op")
		e.invokeHTTPAction(w, r, caller, model.ActionAppRevoke, target, raw, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/apps/{name}/ops/{op}/invoke", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, false)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		target := r.PathValue("name") + "/" + r.PathValue("op")
		e.invokeHTTPAction(w, r, caller, model.ActionAppInvoke, target, raw, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/apps/{name}/ops/{op}/refresh", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, false)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		target := r.PathValue("name") + "/" + r.PathValue("op")
		e.invokeHTTPAction(w, r, caller, model.ActionAppRefresh, target, raw, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/apps/watches", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionAppWatch, "", raw, http.StatusCreated, true)
	}))
	mux.HandleFunc("GET /v1/apps/watches", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		conn := strings.TrimSpace(r.URL.Query().Get("connection"))
		e.invokeHTTPAction(w, r, caller, model.ActionAppWatchList, "", map[string]string{"connection": conn}, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/apps/events", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionAppEvent, "", raw, http.StatusOK, true)
	}))
}
