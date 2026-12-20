package core

import (
	"errors"
	"net/http"
	"strings"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

// ResolveOrCreateWorkspace resolves a Workspace by ID or canonical RootPath, creating
// a fresh stable ws-NNN ID automatically when missing (V2-48).
func (e *Engine) ResolveOrCreateWorkspace(req model.WorkspaceResolveRequest) (model.Workspace, bool, error) {
	if err := e.ensureRunning(); err != nil {
		return model.Workspace{}, false, err
	}
	ws, created, err := e.store.ResolveOrCreateWorkspace(req)
	if err != nil {
		return model.Workspace{}, false, err
	}
	if created {
		wsCopy := ws
		e.broadcast(model.Event{
			Kind:        model.EventWorkspaceChanged,
			Timestamp:   e.now().UTC(),
			WorkspaceID: ws.ID,
			Workspace:   &wsCopy,
		})
	}
	return ws, created, nil
}

// AcquireWorktreeLease claims exclusive managed write ownership on a workspace's local
// working copy, blocking concurrent writers or unverified post-crash leases (D164, V2-49).
func (e *Engine) AcquireWorktreeLease(workspaceID string, req model.WorktreeLeaseAcquireRequest) (model.Workspace, error) {
	if err := e.ensureRunning(); err != nil {
		return model.Workspace{}, err
	}
	ws, err := e.store.AcquireWorktreeLease(workspaceID, req)
	if err != nil {
		return model.Workspace{}, err
	}
	wsCopy := ws
	e.broadcast(model.Event{
		Kind:        model.EventWorkspaceChanged,
		Timestamp:   e.now().UTC(),
		WorkspaceID: ws.ID,
		SegmentID:   req.SegmentID,
		Workspace:   &wsCopy,
	})
	return ws, nil
}

// DemoteWorktreeLeaseToBackground retains an active worktree write lease for a
// construction segment moved to the background after master preemption (D164).
func (e *Engine) DemoteWorktreeLeaseToBackground(workspaceID, segmentID, reason string) (model.Workspace, error) {
	if err := e.ensureRunning(); err != nil {
		return model.Workspace{}, err
	}
	ws, err := e.store.MarkWorktreeLeaseBackground(workspaceID, segmentID, reason)
	if err != nil {
		return model.Workspace{}, err
	}
	wsCopy := ws
	e.broadcast(model.Event{
		Kind:        model.EventWorkspaceChanged,
		Timestamp:   e.now().UTC(),
		WorkspaceID: ws.ID,
		SegmentID:   segmentID,
		Workspace:   &wsCopy,
	})
	return ws, nil
}

// ReportLocalExecutorExit marks a workspace write lease and its bound task as
// needs_verification when the local executor process exits unexpectedly (V2-49).
func (e *Engine) ReportLocalExecutorExit(workspaceID string, req model.WorktreeLeaseExitRequest) (model.Workspace, *model.ManagedTask, error) {
	if err := e.ensureRunning(); err != nil {
		return model.Workspace{}, nil, err
	}
	ws, task, err := e.store.MarkWorktreeLeaseNeedsVerification(workspaceID, req)
	if err != nil {
		return model.Workspace{}, nil, err
	}
	wsCopy := ws
	e.broadcast(model.Event{
		Kind:        model.EventWorkspaceChanged,
		Timestamp:   e.now().UTC(),
		WorkspaceID: ws.ID,
		Workspace:   &wsCopy,
	})
	if task != nil {
		e.syncTaskCache(*task)
		tCopy := *task
		e.broadcast(model.Event{
			Kind:        model.EventTaskChanged,
			Timestamp:   e.now().UTC(),
			WorkspaceID: task.Workspace,
			BranchRef:   task.BranchRef,
			SegmentID:   task.SegmentID,
			Task:        &tCopy,
		})
	}
	return ws, task, nil
}

// VerifyWorktreeLease clears needs_verification after inspecting local working copy state (V2-49).
func (e *Engine) VerifyWorktreeLease(workspaceID string, req model.WorktreeLeaseVerifyRequest) (model.Workspace, *model.ManagedTask, error) {
	if err := e.ensureRunning(); err != nil {
		return model.Workspace{}, nil, err
	}
	ws, task, err := e.store.VerifyWorktreeLease(workspaceID, req)
	if err != nil {
		return model.Workspace{}, nil, err
	}
	wsCopy := ws
	e.broadcast(model.Event{
		Kind:        model.EventWorkspaceChanged,
		Timestamp:   e.now().UTC(),
		WorkspaceID: ws.ID,
		Workspace:   &wsCopy,
	})
	if task != nil {
		e.syncTaskCache(*task)
		tCopy := *task
		e.broadcast(model.Event{
			Kind:        model.EventTaskChanged,
			Timestamp:   e.now().UTC(),
			WorkspaceID: task.Workspace,
			BranchRef:   task.BranchRef,
			SegmentID:   task.SegmentID,
			Task:        &tCopy,
		})
	}
	return ws, task, nil
}

// ReleaseWorktreeLease releases an active write lease once its holding segment seals or cancels.
func (e *Engine) ReleaseWorktreeLease(workspaceID, segmentID, reason string) (model.Workspace, error) {
	if err := e.ensureRunning(); err != nil {
		return model.Workspace{}, err
	}
	ws, err := e.store.ReleaseWorktreeLease(workspaceID, segmentID, reason)
	if err != nil {
		return model.Workspace{}, err
	}
	wsCopy := ws
	e.broadcast(model.Event{
		Kind:        model.EventWorkspaceChanged,
		Timestamp:   e.now().UTC(),
		WorkspaceID: ws.ID,
		SegmentID:   segmentID,
		Workspace:   &wsCopy,
	})
	return ws, nil
}

// AdvanceBranchHead atomically advances a branch ref pointer and broadcasts
// EventBranchHeadChanged so all subscribed local clients follow the new head (D163).
func (e *Engine) AdvanceBranchHead(req model.BranchAdvanceRequest) (model.BranchRefState, model.BranchHeadChange, error) {
	if err := e.ensureRunning(); err != nil {
		return model.BranchRefState{}, model.BranchHeadChange{}, err
	}
	br, change, err := e.store.AdvanceBranchHead(req)
	if err != nil {
		return model.BranchRefState{}, model.BranchHeadChange{}, err
	}
	changeCopy := change
	e.broadcast(model.Event{
		Kind:         model.EventBranchHeadChanged,
		Timestamp:    e.now().UTC(),
		BranchRef:    change.BranchRef,
		SegmentID:    change.NewSegmentID,
		RefVersion:   change.RefVersion,
		WorkspaceID:  change.WorkspaceID,
		BranchChange: &changeCopy,
	})
	return br, change, nil
}

func (e *Engine) syncTaskCache(task model.ManagedTask) {
	e.taskMu.Lock()
	e.tasks[task.ID] = task
	e.taskMu.Unlock()
}

func (e *Engine) loadTaskAuthoritative(taskID string) (model.ManagedTask, bool, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return model.ManagedTask{}, false, nil
	}
	if e.store != nil {
		t, ok, err := e.store.GetTask(taskID)
		if err != nil {
			return model.ManagedTask{}, false, err
		}
		if ok {
			e.syncTaskCache(t)
			return t, true, nil
		}
	}
	e.taskMu.RLock()
	t, ok := e.tasks[taskID]
	e.taskMu.RUnlock()
	return t, ok, nil
}

func (e *Engine) callerAllowsWorkspace(caller model.CallerIdentity, workspaceID string) bool {
	ws := strings.TrimSpace(workspaceID)
	switch caller.Kind {
	case model.CallerOwnerClient, model.CallerLocalCLI:
		return true
	case model.CallerSegmentAttempt:
		if !caller.Scope.IsProjectRestricted() {
			return true
		}
		return caller.Scope.AllowsProject(ws)
	case model.CallerAppView, model.CallerReflexRule:
		if strings.TrimSpace(caller.Workspace) == "" {
			return true
		}
		return ws != "" && ws == strings.TrimSpace(caller.Workspace)
	default:
		return false
	}
}

func isValidTaskStatus(status string) bool {
	switch strings.TrimSpace(status) {
	case "pending", "in_progress", "blocked", "needs_verification", "waiting_judge", "cancelling", "completed", "cancelled":
		return true
	default:
		return false
	}
}

func translateStorageError(err error) *ActionExecError {
	if err == nil {
		return nil
	}
	var verErr *storage.VersionConflictError
	if errors.As(err, &verErr) {
		return &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "version_conflict",
			Message: verErr.Error(),
			Details: model.VersionConflictDetail{
				Object:          verErr.Object,
				TargetID:        verErr.TargetID,
				ExpectedVersion: verErr.ExpectedVersion,
				CurrentVersion:  verErr.CurrentVersion,
				Current:         verErr.Current,
			},
		}
	}
	var leaseErr *storage.WorktreeLeaseError
	if errors.As(err, &leaseErr) {
		return &ActionExecError{
			Status:  http.StatusConflict,
			Code:    leaseErr.Code,
			Message: leaseErr.Message,
			Details: leaseErr.Lease,
		}
	}
	if errors.Is(err, storage.ErrNotFound) {
		return &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: err.Error()}
	}
	if errors.Is(err, storage.ErrAlreadyExists) {
		return &ActionExecError{Status: http.StatusConflict, Code: "already_exists", Message: err.Error()}
	}
	if errors.Is(err, storage.ErrTaskNeedsVerification) {
		return &ActionExecError{Status: http.StatusConflict, Code: "task_needs_verification", Message: err.Error()}
	}
	if errors.Is(err, storage.ErrRequestIDConflict) {
		return &ActionExecError{Status: http.StatusConflict, Code: "request_id_conflict", Message: err.Error()}
	}
	if errors.Is(err, storage.ErrSegmentSealed) {
		return &ActionExecError{Status: http.StatusConflict, Code: "segment_sealed", Message: err.Error()}
	}
	if errors.Is(err, storage.ErrSegmentNotSealed) {
		return &ActionExecError{Status: http.StatusConflict, Code: "segment_not_sealed", Message: err.Error()}
	}
	if errors.Is(err, storage.ErrTakeoverActive) {
		return &ActionExecError{Status: http.StatusConflict, Code: "takeover_active", Message: err.Error()}
	}
	if errors.Is(err, storage.ErrControlConflict) {
		return &ActionExecError{Status: http.StatusConflict, Code: "control_conflict", Message: err.Error()}
	}
	if errors.Is(err, storage.ErrPendingSteers) {
		return &ActionExecError{Status: http.StatusConflict, Code: "pending_steers_unconsumed", Message: err.Error()}
	}
	if errors.Is(err, storage.ErrDreamReadOnly) {
		return &ActionExecError{Status: http.StatusForbidden, Code: "dream_readonly", Message: err.Error()}
	}
	if errors.Is(err, storage.ErrStaleAttemptEpoch) {
		return &ActionExecError{Status: http.StatusConflict, Code: "stale_attempt", Message: err.Error()}
	}
	if errors.Is(err, storage.ErrTaskTerminal) {
		return &ActionExecError{Status: http.StatusConflict, Code: "task_terminal", Message: err.Error()}
	}
	if errors.Is(err, storage.ErrPendingOpUnverified) {
		return &ActionExecError{Status: http.StatusConflict, Code: "unverified_external_write", Message: err.Error()}
	}
	if errors.Is(err, storage.ErrUnverifiedIntentExists) {
		return &ActionExecError{Status: http.StatusConflict, Code: "unverified_external_write", Message: err.Error()}
	}
	if errors.Is(err, storage.ErrIntentAlreadyConfirmed) {
		return &ActionExecError{Status: http.StatusConflict, Code: "external_write_already_confirmed", Message: err.Error()}
	}
	return &ActionExecError{Status: http.StatusInternalServerError, Code: "storage_error", Message: err.Error()}
}

func (e *Engine) registerWorkspaceAndTaskRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/workspaces", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionWorkspaceList, "", nil, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/workspaces/resolve", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionWorkspaceResolve, "", raw, http.StatusOK, true)
	}))
	mux.HandleFunc("GET /v1/workspaces/{id}", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionWorkspaceGet, r.PathValue("id"), nil, http.StatusOK, true)
	}))

	// Worktree lease lifecycle routes (local master clients only).
	mux.HandleFunc("POST /v1/workspaces/{id}/lease/acquire", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		if !e.requireLocalMasterClient(w, r, caller) {
			return
		}
		var req model.WorktreeLeaseAcquireRequest
		if err := decodeIPCJSON(r, &req); err != nil {
			writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		ws, err := e.AcquireWorktreeLease(r.PathValue("id"), req)
		if err != nil {
			execErr := translateStorageError(err)
			writeIPCErrorWithDetails(w, execErr.Status, execErr.Code, execErr.Message, execErr.Details)
			return
		}
		writeIPCJSON(w, http.StatusOK, ws)
	}))
	mux.HandleFunc("POST /v1/workspaces/{id}/lease/exit", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		if !e.requireLocalMasterClient(w, r, caller) {
			return
		}
		var req model.WorktreeLeaseExitRequest
		if raw, err := readRawIPCBody(r, false); err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		} else if len(raw) > 0 {
			if uErr := decodeRawParams(raw, &req, false); uErr != nil {
				writeIPCError(w, uErr.Status, uErr.Code, uErr.Message)
				return
			}
		}
		ws, task, err := e.ReportLocalExecutorExit(r.PathValue("id"), req)
		if err != nil {
			execErr := translateStorageError(err)
			writeIPCErrorWithDetails(w, execErr.Status, execErr.Code, execErr.Message, execErr.Details)
			return
		}
		writeIPCJSON(w, http.StatusOK, map[string]any{"workspace": ws, "task": task})
	}))
	mux.HandleFunc("POST /v1/workspaces/{id}/lease/verify", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		if !e.requireLocalMasterClient(w, r, caller) {
			return
		}
		var req model.WorktreeLeaseVerifyRequest
		if err := decodeIPCJSON(r, &req); err != nil {
			writeIPCError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		ws, task, err := e.VerifyWorktreeLease(r.PathValue("id"), req)
		if err != nil {
			execErr := translateStorageError(err)
			writeIPCErrorWithDetails(w, execErr.Status, execErr.Code, execErr.Message, execErr.Details)
			return
		}
		writeIPCJSON(w, http.StatusOK, map[string]any{"workspace": ws, "task": task})
	}))
	mux.HandleFunc("POST /v1/workspaces/{id}/lease/release", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		if !e.requireLocalMasterClient(w, r, caller) {
			return
		}
		var req struct {
			SegmentID string `json:"segment_id,omitempty"`
			Reason    string `json:"reason,omitempty"`
		}
		if raw, err := readRawIPCBody(r, false); err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		} else if len(raw) > 0 {
			if uErr := decodeRawParams(raw, &req, false); uErr != nil {
				writeIPCError(w, uErr.Status, uErr.Code, uErr.Message)
				return
			}
		}
		ws, err := e.ReleaseWorktreeLease(r.PathValue("id"), req.SegmentID, req.Reason)
		if err != nil {
			execErr := translateStorageError(err)
			writeIPCErrorWithDetails(w, execErr.Status, execErr.Code, execErr.Message, execErr.Details)
			return
		}
		writeIPCJSON(w, http.StatusOK, ws)
	}))

	mux.HandleFunc("GET /v1/branches", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionBranchList, "", nil, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/branches/advance", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionBranchAdvance, "", raw, http.StatusOK, true)
	}))

	mux.HandleFunc("POST /v1/tasks", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionTaskCreate, "", raw, http.StatusCreated, true)
	}))
	mux.HandleFunc("POST /v1/tasks/{id}", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionTaskUpdate, r.PathValue("id"), raw, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/tasks/{id}/cancel", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, false)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionTaskCancel, r.PathValue("id"), raw, http.StatusOK, true)
	}))
	mux.HandleFunc("GET /v1/tasks/{id}/attempts", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionTaskAttempts, r.PathValue("id"), nil, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/tasks/{id}/retry", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, false)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionTaskRetry, r.PathValue("id"), raw, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/tasks/{id}/takeover", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, false)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionTaskTakeover, r.PathValue("id"), raw, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/tasks/{id}/verify", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, false)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionTaskVerify, r.PathValue("id"), raw, http.StatusOK, true)
	}))
}
