package core

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

// --- Mid-Flight Disconnect, Write-Scene Verification & Cross-Harness Takeover (P3-05 step 3) ---

// HandleWorkflowStepDisconnect records a mid-flight harness disconnect, quota exhaustion,
// or unknown external write on an active workflow step:
//   - Records unknown external writes durably BEFORE sealing (preventing blind replay),
//   - Marks lost workcopy processes as needs_verification (P3-04),
//   - Invokes P2-10 HandleTaskAttemptFailure to record failed combos and seal the old
//     segment via core-checkpoint with ZERO calls to the disconnected/exhausted model.
func (e *Engine) HandleWorkflowStepDisconnect(
	ctx context.Context,
	caller model.CallerIdentity,
	req StepDisconnectRequest,
) (StepDisconnectResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return StepDisconnectResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}

	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return StepDisconnectResult{}, translateStorageError(err)
	}
	if !ok {
		return StepDisconnectResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return StepDisconnectResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}
	if step.Status == StepStatusCompleted || step.Status == StepStatusCancelled {
		return StepDisconnectResult{}, &ActionExecError{Status: http.StatusConflict, Code: "step_terminal", Message: fmt.Sprintf("step %q is already %s", step.StepID, step.Status)}
	}

	now := e.now().UTC()
	var savedOp *model.PendingExternalOp
	if req.UnknownExternalWrite != nil {
		op := *req.UnknownExternalWrite
		if op.Status == "" {
			op.Status = model.PendingOpDispatchedUnverified
		}
		if op.SegmentID == "" {
			op.SegmentID = step.ActiveSegmentID
		}
		_, _, recOp, opErr := e.BeginTaskExternalOp(caller, step.TaskID, step.ActiveAttemptID, op)
		if opErr != nil {
			return StepDisconnectResult{}, opErr
		}
		opCopy := recOp
		savedOp = &opCopy
	}

	var lostLease *model.WorkCopyLease
	if req.MarkWorkCopyLost && step.WorkCopyLeaseID != "" {
		lease, _, lErr := e.ReportWorkCopyProcessLost(step.WorkCopyLeaseID, firstNonEmptyString(req.ErrorText, "harness_disconnected_mid_flight"))
		if lErr != nil {
			return StepDisconnectResult{}, lErr
		}
		lCopy := lease
		lostLease = &lCopy
	}

	errText := firstNonEmptyString(strings.TrimSpace(req.ErrorText), "harness disconnected mid-flight (quota_exhausted)")
	dispatched := req.Dispatched || req.UnknownExternalWrite != nil
	retryResp, rErr := e.HandleTaskAttemptFailure(ctx, caller, step.TaskID, model.TaskRetryRequest{
		AttemptID:  step.ActiveAttemptID,
		ErrorText:  errText,
		Dispatched: dispatched,
	})
	if rErr != nil {
		return StepDisconnectResult{}, rErr
	}

	// Ensure old segment is sealed via core-checkpoint (0 model calls) even when paused in
	// needs_verification so late callbacks from the old attempt are fenced out immediately.
	sealedSegID := step.ActiveSegmentID
	handoffRef := retryResp.HandoffRef
	if sealedSegID != "" {
		if ref := e.sealSegmentCheckpointQuietly(sealedSegID, "harness_disconnect: "+errText); ref != "" {
			handoffRef = ref
		}
		if e.auth != nil {
			e.auth.SealSegment(sealedSegID)
		}
	}

	needsVerify := retryResp.Task.NeedsVerification || req.MarkWorkCopyLost || savedOp != nil
	latestTask := retryResp.Task
	if needsVerify {
		step.Status = StepStatusNeedsVerification
		step.WaitingReason = firstNonEmptyString(retryResp.BlockingReason, "write scene unverified after disconnect; verify before takeover")
		if !latestTask.NeedsVerification && step.TaskID != "" {
			if updatedTask, uErr := e.store.UpdateTaskWithVersion(step.TaskID, nil, caller.SourceLabel(), func(t *model.ManagedTask) error {
				if t.Status == "completed" || t.Status == "cancelled" {
					return storage.ErrTaskTerminal
				}
				t.NeedsVerification = true
				if t.VerificationReason == "" {
					if savedOp != nil {
						t.VerificationReason = "unverified_external_write: " + savedOp.OpID
					} else {
						t.VerificationReason = "workcopy_write_scene_unverified"
					}
				}
				t.Status = "needs_verification"
				t.WaitingReason = step.WaitingReason
				t.AvailableActions = model.ComputeTaskAvailableActions(*t)
				return nil
			}); uErr == nil {
				latestTask = updatedTask
				e.syncTaskCache(updatedTask)
				e.broadcastTaskChanged(updatedTask)
			}
		}
	} else {
		step.Status = StepStatusWaitingTakeover
		step.WaitingReason = firstNonEmptyString(retryResp.BlockingReason, "awaiting Dot cross-harness takeover judgment")
	}
	step.FailureReason = errText

	faultKind := "harness_disconnect"
	if savedOp != nil {
		faultKind = "unknown_external_write"
	}
	e.appendFaultEventLocked(&wf, WorkflowFaultEvent{
		StepID:     step.StepID,
		TaskID:     step.TaskID,
		Kind:       faultKind,
		Simulated:  req.SimulatedFault,
		Detail:     fmt.Sprintf("%s (sealed=%s, needs_verification=%v)", errText, sealedSegID, needsVerify),
		AttemptID:  step.ActiveAttemptID,
		SegmentID:  sealedSegID,
		OccurredAt: now,
	})

	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return StepDisconnectResult{}, translateStorageError(err)
	}

	return StepDisconnectResult{
		Step:              cloneWorkflowStep(*step),
		Task:              latestTask,
		RetryResponse:     retryResp,
		SealedSegmentID:   sealedSegID,
		HandoffRef:        handoffRef,
		HandoffSource:     "core-checkpoint",
		NeedsVerification: needsVerify,
		PendingOp:         savedOp,
		WorkCopyLease:     lostLease,
	}, nil
}

// VerifyWorkflowStepWriteScene verifies actual working-copy state (P3-04) and unknown
// external write truth (P2-10) before permitting cross-harness takeover or replay.
func (e *Engine) VerifyWorkflowStepWriteScene(
	ctx context.Context,
	caller model.CallerIdentity,
	req StepWriteSceneVerifyRequest,
) (StepWriteSceneVerifyResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return StepWriteSceneVerifyResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}

	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return StepWriteSceneVerifyResult{}, translateStorageError(err)
	}
	if !ok {
		return StepWriteSceneVerifyResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return StepWriteSceneVerifyResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}

	var blocking []string
	var wcReport *model.WorkCopyVerificationReport
	var extRes *model.TaskExternalOpVerifyResponse

	// 1. Verify P3-04 local workcopy scene when requested or currently flagged.
	if step.WorkCopyLeaseID != "" && (req.VerifyWorkCopy || step.Status == StepStatusNeedsVerification) {
		rep, vErr := e.ReverifyWorkCopy(ctx, ReverifyWorkCopyRequest{
			LeaseID:             step.WorkCopyLeaseID,
			Trigger:             "p305_pre_takeover_scene_verify",
			ProcessAliveChecker: req.ProcessAliveChecker,
		})
		if vErr != nil {
			return StepWriteSceneVerifyResult{}, vErr
		}
		repCopy := rep
		wcReport = &repCopy
		if rep.DirectoryMissing || rep.SourceDirectoryMissing {
			blocking = append(blocking, "workcopy_directory_missing")
		} else {
			if _, _, rErr := e.ResolveWorkCopyVerification(
				step.WorkCopyLeaseID,
				caller.SourceLabel(),
				firstNonEmptyString(req.WorkCopyResolution, "verified_write_scene_for_takeover"),
				true,
			); rErr != nil {
				blocking = append(blocking, "workcopy_resolve_failed: "+rErr.Message)
			}
		}
	}

	// 2. Verify pending external writes via P2-10 VerifyTaskExternalOp.
	if req.ExternalOpVerify != nil {
		vReq := *req.ExternalOpVerify
		if req.MarkLocalProcessStopped && vReq.LocalProcessStopped == nil {
			stopped := true
			vReq.LocalProcessStopped = &stopped
		}
		vResp, vErr := e.VerifyTaskExternalOp(ctx, caller, step.TaskID, vReq)
		if vErr != nil {
			return StepWriteSceneVerifyResult{}, vErr
		}
		vCopy := vResp
		extRes = &vCopy
		if vResp.StillLocked {
			blocking = append(blocking, firstNonEmptyString(vResp.Reason, "external_op_still_unverified"))
		}
	}

	// Re-check authoritative task state for any remaining unverified ops or flags.
	task, found, tErr := e.loadTaskAuthoritative(step.TaskID)
	if tErr != nil {
		return StepWriteSceneVerifyResult{}, translateStorageError(tErr)
	}
	if found {
		for _, op := range task.PendingOps {
			if blocked, code := op.BlocksTakeover(); blocked {
				blocking = append(blocking, fmt.Sprintf("%s (%s)", code, op.OpID))
			}
		}
		if len(blocking) == 0 && task.NeedsVerification {
			updatedTask, uErr := e.store.UpdateTaskWithVersion(task.ID, nil, caller.SourceLabel(), func(t *model.ManagedTask) error {
				t.NeedsVerification = false
				t.VerificationReason = ""
				if t.Status == "needs_verification" {
					t.Status = "waiting_judge"
				}
				t.WaitingReason = "write scene verified; ready for Dot takeover judgment"
				t.AvailableActions = model.ComputeTaskAvailableActions(*t)
				return nil
			})
			if uErr == nil {
				task = updatedTask
				e.syncTaskCache(task)
				e.broadcastTaskChanged(task)
			}
		}
	}

	now := e.now().UTC()
	verified := len(blocking) == 0
	if verified {
		step.Status = StepStatusWaitingTakeover
		step.WaitingReason = "write scene verified; awaiting Dot cross-harness takeover"
		e.appendFaultEventLocked(&wf, WorkflowFaultEvent{
			StepID:     step.StepID,
			TaskID:     step.TaskID,
			Kind:       "write_verified",
			Simulated:  true,
			Detail:     "actual local/external write scene verified prior to takeover",
			AttemptID:  step.ActiveAttemptID,
			SegmentID:  step.ActiveSegmentID,
			OccurredAt: now,
		})
	} else {
		step.Status = StepStatusNeedsVerification
		step.WaitingReason = "write scene verification still blocked: " + strings.Join(blocking, "; ")
	}

	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return StepWriteSceneVerifyResult{}, translateStorageError(err)
	}

	return StepWriteSceneVerifyResult{
		Step:             cloneWorkflowStep(*step),
		Task:             task,
		Verified:         verified,
		StillBlocked:     !verified,
		BlockingReasons:  blocking,
		WorkCopyReport:   wcReport,
		ExternalOpResult: extRes,
	}, nil
}

// TakeoverWorkflowStepCrossHarness orchestrates Dot-judged cross-harness forked takeover
// for a disconnected/failed workflow step:
//   - Enforces parent cancel fence & completed-branch non-rerun guard,
//   - Blocks if write-scene verification is incomplete (no blind replay / concurrent write),
//   - Enforces P2-08 hard autonomous model policy & Dot judge selection via P2-10 TakeoverTask,
//   - Keeps the EXACT SAME single ManagedTask card while appending a new attempt & fork segment,
//   - Guarantees main segment's harness and model selection remain 100% UNCHANGED!
func (e *Engine) TakeoverWorkflowStepCrossHarness(
	ctx context.Context,
	caller model.CallerIdentity,
	req StepCrossHarnessTakeoverRequest,
) (StepCrossHarnessTakeoverResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return StepCrossHarnessTakeoverResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}

	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return StepCrossHarnessTakeoverResult{}, translateStorageError(err)
	}
	if !ok {
		return StepCrossHarnessTakeoverResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	if cancelErr := e.checkWorkflowNotCancelledLocked(wf); cancelErr != nil {
		return StepCrossHarnessTakeoverResult{}, cancelErr
	}

	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return StepCrossHarnessTakeoverResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}
	if step.Status == StepStatusCompleted || step.Status == StepStatusAccepted {
		return StepCrossHarnessTakeoverResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "step_already_completed",
			Message: fmt.Sprintf("step %q is already completed and must not be re-run", step.StepID),
		}
	}
	if step.Status == StepStatusCancelled {
		return StepCrossHarnessTakeoverResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "step_cancelled",
			Message: fmt.Sprintf("step %q is cancelled", step.StepID),
		}
	}
	if wf.AttemptsUsed >= wf.Budget.MaxTotalAttempts {
		return StepCrossHarnessTakeoverResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "budget_exceeded",
			Message: fmt.Sprintf("workflow %q exhausted max_total_attempts budget (%d/%d)", wf.WorkflowID, wf.AttemptsUsed, wf.Budget.MaxTotalAttempts),
		}
	}

	mainHarnessBefore, mainModelBefore := e.inspectMainHarnessModel()

	// Hard write-scene verification gate before invoking TakeoverTask:
	if step.Status == StepStatusNeedsVerification {
		return StepCrossHarnessTakeoverResult{
			Step: cloneWorkflowStep(*step),
			Takeover: model.TaskTakeoverResponse{
				TakenOver:       false,
				Blocked:         true,
				WaitingReason:   firstNonEmptyString(step.WaitingReason, "write_scene_unverified: verify actual writes before takeover"),
				BlockingReasons: []string{"write_scene_unverified"},
			},
			MainHarnessBefore:  mainHarnessBefore,
			MainModelBefore:    mainModelBefore,
			MainHarnessAfter:   mainHarnessBefore,
			MainModelAfter:     mainModelBefore,
			MainModelUnchanged: true,
		}, nil
	}
	if step.WorkCopyLeaseID != "" {
		if lease, okL, lErr := e.GetWorkCopyLease(step.WorkCopyLeaseID); lErr == nil && okL && lease.Status == model.WorktreeLeaseNeedsVerification {
			return StepCrossHarnessTakeoverResult{
				Step: cloneWorkflowStep(*step),
				Takeover: model.TaskTakeoverResponse{
					TakenOver:       false,
					Blocked:         true,
					WaitingReason:   fmt.Sprintf("workcopy lease %s is needs_verification; verify write scene first", lease.LeaseID),
					BlockingReasons: []string{"workcopy_lease_unverified"},
				},
				MainHarnessBefore:  mainHarnessBefore,
				MainModelBefore:    mainModelBefore,
				MainHarnessAfter:   mainHarnessBefore,
				MainModelAfter:     mainModelBefore,
				MainModelUnchanged: true,
			}, nil
		}
	}

	tReq := req.Takeover
	var freshWorkCopy *PrepareWorkCopyResult
	if req.PrepareFreshWorkCopy && strings.TrimSpace(step.WorkspaceDir) != "" {
		provisionalSeg := fmt.Sprintf("pending-takeover-%d", p304WorkDirSeq.Add(1))
		prep, pErr := e.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
			TaskID:                     step.TaskID,
			SegmentID:                  provisionalSeg,
			WorkspaceID:                step.WorkspaceID,
			SourceDir:                  step.WorkspaceDir,
			WritableTargets:            slices.Clone(step.WritableTargets),
			PreferIsolatedDirForNonGit: req.PreferIsolatedDirForNonGit || step.PreferIsolatedDirForNonGit,
			Reason:                     "cross_harness_takeover_isolation",
		})
		if pErr != nil {
			return StepCrossHarnessTakeoverResult{}, pErr
		}
		prepCopy := prep
		freshWorkCopy = &prepCopy
		tReq.WorktreePath = prep.Lease.WorkCopyPath
	}

	takeoverResp, tErr := e.TakeoverTask(ctx, caller, step.TaskID, tReq)
	mainHarnessAfter, mainModelAfter := e.inspectMainHarnessModel()
	mainUnchanged := strings.EqualFold(string(mainHarnessBefore), string(mainHarnessAfter)) &&
		strings.TrimSpace(mainModelBefore) == strings.TrimSpace(mainModelAfter)

	if tErr != nil || !takeoverResp.TakenOver {
		if freshWorkCopy != nil {
			_, _ = e.ReleaseWorkCopyLease(freshWorkCopy.Lease.LeaseID, freshWorkCopy.Lease.SegmentID, "takeover_not_launched")
			if freshWorkCopy.CreatedIsolatedCopy {
				_, _ = e.CleanupOwnedWorkCopy(ctx, CleanupWorkCopyRequest{
					LeaseID:                freshWorkCopy.Lease.LeaseID,
					AllowDiscardUnarchived: true,
					ConfirmReason:          "takeover_rollback_unused_workcopy",
				})
			}
		}
		return StepCrossHarnessTakeoverResult{
			Step:               cloneWorkflowStep(*step),
			Takeover:           takeoverResp,
			MainHarnessBefore:  mainHarnessBefore,
			MainModelBefore:    mainModelBefore,
			MainHarnessAfter:   mainHarnessAfter,
			MainModelAfter:     mainModelAfter,
			MainModelUnchanged: mainUnchanged,
		}, tErr
	}

	now := e.now().UTC()
	if freshWorkCopy != nil && takeoverResp.NewSegment != nil && takeoverResp.NewAttempt != nil {
		if rebound, rErr := e.store.RebindWorkCopyLeaseIdentityAtomic(
			freshWorkCopy.Lease.LeaseID,
			freshWorkCopy.Lease.SegmentID,
			step.TaskID,
			takeoverResp.NewAttempt.ID,
			takeoverResp.NewSegment.SegmentID,
		); rErr == nil {
			freshWorkCopy.Lease = rebound
		}
		step.WorkCopyLeaseID = freshWorkCopy.Lease.LeaseID
		step.WorkCopyPath = freshWorkCopy.Lease.WorkCopyPath
	} else if takeoverResp.NewSegment != nil && takeoverResp.NewSegment.WorkspaceDir != "" {
		step.WorkCopyPath = takeoverResp.NewSegment.WorkspaceDir
	}

	step.Status = StepStatusRunning
	step.ExecutionCount++
	wf.AttemptsUsed++
	step.Harness = takeoverResp.SelectedHarness
	step.Model = takeoverResp.SelectedModel
	step.WaitingReason = ""
	step.FailureReason = ""
	if takeoverResp.NewAttempt != nil {
		step.ActiveAttemptID = takeoverResp.NewAttempt.ID
		step.ActiveEpoch = takeoverResp.NewAttempt.Epoch
	}
	if takeoverResp.NewSegment != nil {
		step.ActiveSegmentID = takeoverResp.NewSegment.SegmentID
	}
	if takeoverResp.Branch != nil {
		step.ActiveBranchRef = takeoverResp.Branch.Ref
	}

	attNo := len(step.AttemptHistory) + 1
	if takeoverResp.NewAttempt != nil && takeoverResp.NewAttempt.AttemptNo > 0 {
		attNo = takeoverResp.NewAttempt.AttemptNo
	}
	step.AttemptHistory = append(step.AttemptHistory, StepAttemptTrace{
		AttemptNo:       attNo,
		AttemptID:       step.ActiveAttemptID,
		Epoch:           step.ActiveEpoch,
		SegmentID:       step.ActiveSegmentID,
		BranchRef:       step.ActiveBranchRef,
		Kind:            "cross_harness_takeover",
		Harness:         step.Harness,
		Model:           step.Model,
		WorkCopyLeaseID: step.WorkCopyLeaseID,
		Reason:          firstNonEmptyString(takeoverResp.JudgmentReason, "dot_cross_harness_takeover"),
		CreatedAt:       now,
	})

	e.appendFaultEventLocked(&wf, WorkflowFaultEvent{
		StepID:     step.StepID,
		TaskID:     step.TaskID,
		Kind:       "cross_harness_takeover",
		Simulated:  true,
		Detail:     fmt.Sprintf("Dot forked takeover segment %s on %s/%s (main remained %s/%s)", step.ActiveSegmentID, step.Harness, step.Model, mainHarnessAfter, mainModelAfter),
		AttemptID:  step.ActiveAttemptID,
		SegmentID:  step.ActiveSegmentID,
		OccurredAt: now,
	})

	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return StepCrossHarnessTakeoverResult{}, translateStorageError(err)
	}

	return StepCrossHarnessTakeoverResult{
		Step:               cloneWorkflowStep(*step),
		Takeover:           takeoverResp,
		WorkCopy:           freshWorkCopy,
		MainHarnessBefore:  mainHarnessBefore,
		MainModelBefore:    mainModelBefore,
		MainHarnessAfter:   mainHarnessAfter,
		MainModelAfter:     mainModelAfter,
		MainModelUnchanged: mainUnchanged,
	}, nil
}

// --- Mid-Task Master Direct Takeover & Release of Fork Segment (P3-05 step 3) ---

// MasterTakeoverWorkflowStep switches control of a step's active fork segment to master
// with optimistic control-version fencing, pausing automated parent dispatch/merge.
func (e *Engine) MasterTakeoverWorkflowStep(
	caller model.CallerIdentity,
	req MasterStepTakeoverRequest,
) (model.SegmentControlResponse, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return model.SegmentControlResponse{}, translateStorageError(err)
	}
	if !ok {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}
	if strings.TrimSpace(step.ActiveSegmentID) == "" {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusConflict, Code: "segment_missing", Message: fmt.Sprintf("step %q has no active fork segment", step.StepID)}
	}

	expVer := req.ExpectedVersion
	if expVer == nil {
		if node, br, rErr := e.store.ResolveSegmentOrRef(step.ActiveSegmentID); rErr == nil {
			v := segmentControlVersion(br, node)
			expVer = &v
		}
	}

	resp, execErr := e.TakeoverSegment(caller, model.SegmentControlRequest{
		SegmentID:       step.ActiveSegmentID,
		ExpectedVersion: expVer,
		Reason:          firstNonEmptyString(strings.TrimSpace(req.Reason), "master_mid_task_takeover"),
	})
	if execErr != nil {
		return model.SegmentControlResponse{}, execErr
	}

	now := e.now().UTC()
	step.MasterTakenOver = true
	step.MasterTakeoverHistory = append(step.MasterTakeoverHistory, MasterStepTakeoverEvent{
		Action:         "takeover",
		SegmentID:      resp.Segment.SegmentID,
		ControlVersion: resp.Branch.ControlVersion,
		Note:           strings.TrimSpace(req.Reason),
		Timestamp:      now,
	})
	e.appendFaultEventLocked(&wf, WorkflowFaultEvent{
		StepID:     step.StepID,
		TaskID:     step.TaskID,
		Kind:       "master_takeover",
		Simulated:  false,
		Detail:     fmt.Sprintf("master took over fork segment %s (control v%d)", resp.Segment.SegmentID, resp.Branch.ControlVersion),
		AttemptID:  step.ActiveAttemptID,
		SegmentID:  resp.Segment.SegmentID,
		OccurredAt: now,
	})
	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return model.SegmentControlResponse{}, translateStorageError(err)
	}
	return resp, nil
}

// MasterInjectWorkflowStepPrompt appends a verbatim SpeakerMaster message into the
// step's active fork segment Markdown history without expanding agent scope or changing main's model.
func (e *Engine) MasterInjectWorkflowStepPrompt(
	ctx context.Context,
	caller model.CallerIdentity,
	req MasterStepPromptRequest,
) (model.SegmentMessageResponse, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.SegmentMessageResponse{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return model.SegmentMessageResponse{}, translateStorageError(err)
	}
	if !ok {
		return model.SegmentMessageResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return model.SegmentMessageResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}
	if strings.TrimSpace(step.ActiveSegmentID) == "" {
		return model.SegmentMessageResponse{}, &ActionExecError{Status: http.StatusConflict, Code: "segment_missing", Message: fmt.Sprintf("step %q has no active fork segment", step.StepID)}
	}

	resp, execErr := e.SendSegmentMessage(ctx, caller, model.SegmentMessageRequest{
		SegmentID:       step.ActiveSegmentID,
		Speaker:         model.SpeakerMaster,
		Text:            req.Text,
		ExpectedVersion: req.ExpectedVersion,
	})
	if execErr != nil {
		return model.SegmentMessageResponse{}, execErr
	}

	now := e.now().UTC()
	step.MasterTakeoverHistory = append(step.MasterTakeoverHistory, MasterStepTakeoverEvent{
		Action:         "prompt",
		SegmentID:      resp.Segment.SegmentID,
		ControlVersion: resp.Branch.ControlVersion,
		MessageID:      resp.Message.ID,
		Note:           strings.TrimSpace(req.Text),
		Timestamp:      now,
	})
	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return model.SegmentMessageResponse{}, translateStorageError(err)
	}
	return resp, nil
}

// MasterReleaseWorkflowStep hands control of the fork segment back to Dot, syncing
// master's latest mid-task requirements back to the single task card and invalidating
// any pre-existing review approvals predating the updated requirement (D148).
func (e *Engine) MasterReleaseWorkflowStep(
	caller model.CallerIdentity,
	req MasterStepReleaseRequest,
) (model.SegmentControlResponse, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return model.SegmentControlResponse{}, translateStorageError(err)
	}
	if !ok {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}
	if strings.TrimSpace(step.ActiveSegmentID) == "" {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusConflict, Code: "segment_missing", Message: fmt.Sprintf("step %q has no active fork segment", step.StepID)}
	}

	expVer := req.ExpectedVersion
	if expVer == nil {
		if node, br, rErr := e.store.ResolveSegmentOrRef(step.ActiveSegmentID); rErr == nil {
			v := segmentControlVersion(br, node)
			expVer = &v
		}
	}

	resp, execErr := e.ReleaseSegment(caller, model.SegmentControlRequest{
		SegmentID:       step.ActiveSegmentID,
		ExpectedVersion: expVer,
		Controller:      firstNonEmptyString(strings.TrimSpace(req.Controller), "dot"),
		TaskNote:        strings.TrimSpace(req.TaskNote),
	})
	if execErr != nil {
		return model.SegmentControlResponse{}, execErr
	}

	now := e.now().UTC()
	step.MasterTakenOver = false
	note := strings.TrimSpace(req.TaskNote)
	if note == "" && resp.Task != nil {
		note = strings.TrimSpace(resp.Task.ProgressNote)
	}
	if note != "" {
		step.AcceptanceVersion++
		if !slices.Contains(step.AcceptanceCriteria, note) {
			step.AcceptanceCriteria = append(step.AcceptanceCriteria, note)
		}
		invalidatePriorReviewsLocked(step, "master_takeover_requirements_updated", now)
	}
	step.MasterTakeoverHistory = append(step.MasterTakeoverHistory, MasterStepTakeoverEvent{
		Action:         "release",
		SegmentID:      resp.Segment.SegmentID,
		ControlVersion: resp.Branch.ControlVersion,
		Note:           note,
		Timestamp:      now,
	})
	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return model.SegmentControlResponse{}, translateStorageError(err)
	}
	return resp, nil
}
