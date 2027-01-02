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

// --- Versioned Artifact Submission, Independent Review & Rework (D148, P3-05 step 2) ---

// SubmitWorkflowStepArtifact records a new immutable artifact/commit version on the step
// (archiving P3-04 workcopy diff & test evidence when bound) and automatically invalidates
// all prior review approvals bound to older artifact versions (D148).
func (e *Engine) SubmitWorkflowStepArtifact(
	ctx context.Context,
	caller model.CallerIdentity,
	req SubmitStepArtifactRequest,
) (StepArtifactVersion, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return StepArtifactVersion{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}

	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return StepArtifactVersion{}, translateStorageError(err)
	}
	if !ok {
		return StepArtifactVersion{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	if cancelErr := e.checkWorkflowNotCancelledLocked(wf); cancelErr != nil {
		return StepArtifactVersion{}, cancelErr
	}

	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return StepArtifactVersion{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}
	if step.Status == StepStatusCompleted || step.Status == StepStatusAccepted {
		return StepArtifactVersion{}, &ActionExecError{Status: http.StatusConflict, Code: "step_already_completed", Message: fmt.Sprintf("step %q is already %s", step.StepID, step.Status)}
	}
	if step.Status == StepStatusCancelled {
		return StepArtifactVersion{}, &ActionExecError{Status: http.StatusConflict, Code: "step_cancelled", Message: fmt.Sprintf("step %q is cancelled", step.StepID)}
	}
	if step.Status == StepStatusNeedsVerification {
		return StepArtifactVersion{}, &ActionExecError{Status: http.StatusConflict, Code: "needs_verification", Message: fmt.Sprintf("step %q requires write-scene verification before submitting artifacts", step.StepID)}
	}
	if req.AttemptID != "" && step.ActiveAttemptID != "" && strings.TrimSpace(req.AttemptID) != step.ActiveAttemptID {
		return StepArtifactVersion{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "stale_attempt",
			Message: fmt.Sprintf("attempt %q is stale; active attempt is %q", req.AttemptID, step.ActiveAttemptID),
		}
	}

	if step.TaskID != "" {
		if task, found, tErr := e.loadTaskAuthoritative(step.TaskID); tErr == nil && found {
			if task.NeedsVerification {
				return StepArtifactVersion{}, &ActionExecError{
					Status:  http.StatusConflict,
					Code:    "needs_verification",
					Message: fmt.Sprintf("task %q requires verification before artifact submission", task.ID),
				}
			}
			for _, op := range task.PendingOps {
				if blocked, code := op.BlocksTakeover(); blocked {
					return StepArtifactVersion{}, &ActionExecError{
						Status:  http.StatusConflict,
						Code:    "pending_op_unverified",
						Message: fmt.Sprintf("task %q has unverified pending external op %s (%s)", task.ID, op.OpID, code),
					}
				}
			}
		}
	}

	artifactID := ""
	artifactRef := strings.TrimSpace(req.ArtifactRef)
	commitSHA := strings.TrimSpace(req.CommitSHA)
	changedFiles := cleanStringSlice(req.ChangedFiles)
	testEvidence := slices.Clone(req.TestEvidence)
	diffForDigest := ""

	if step.WorkCopyLeaseID != "" && !req.SkipWorkCopySubmit {
		bundle, subErr := e.SubmitWorkCopyResult(ctx, caller, SubmitWorkCopyResultRequest{
			LeaseID:            step.WorkCopyLeaseID,
			SegmentID:          step.ActiveSegmentID,
			AttemptID:          step.ActiveAttemptID,
			Summary:            strings.TrimSpace(req.Summary),
			TestEvidence:       testEvidence,
			ExtraArtifactPaths: req.ExtraArtifactPaths,
		})
		if subErr != nil {
			return StepArtifactVersion{}, subErr
		}
		artifactID = bundle.ArtifactID
		if artifactRef == "" {
			artifactRef = bundle.ArtifactRef
		}
		if commitSHA == "" {
			commitSHA = firstNonEmptyString(bundle.CurrentCommit, bundle.BaseCommit)
		}
		if len(changedFiles) == 0 {
			for _, cf := range bundle.ChangedFiles {
				changedFiles = append(changedFiles, cf.Path)
			}
		}
		if len(testEvidence) == 0 {
			testEvidence = bundle.TestEvidence
		}
		diffForDigest = bundle.UnifiedDiff
	}

	newVer := step.CurrentArtifactVersion + 1
	if artifactRef == "" {
		artifactRef = fmt.Sprintf("artifact:%s:%s:v%d", wf.WorkflowID, step.StepID, newVer)
	}
	digest := computeArtifactContentDigest(step.StepID, newVer, commitSHA, artifactRef, changedFiles, diffForDigest, req.Summary)

	testsPassed := req.TestsPassed
	if len(testEvidence) > 0 && !testsPassed {
		allPass := true
		for _, te := range testEvidence {
			if !te.Passed {
				allPass = false
				break
			}
		}
		testsPassed = allPass
	}

	now := e.now().UTC()
	art := StepArtifactVersion{
		Version:         newVer,
		ArtifactID:      artifactID,
		ArtifactRef:     artifactRef,
		CommitSHA:       commitSHA,
		ContentDigest:   digest,
		AttemptID:       step.ActiveAttemptID,
		SegmentID:       step.ActiveSegmentID,
		Harness:         step.Harness,
		Model:           step.Model,
		ChangedFiles:    changedFiles,
		TestsPassed:     testsPassed,
		TestEvidence:    testEvidence,
		Summary:         strings.TrimSpace(req.Summary),
		ResidualRisks:   cleanStringSlice(req.ResidualRisks),
		UnverifiedItems: cleanStringSlice(req.UnverifiedItems),
		CreatedAt:       now,
	}

	step.CurrentArtifactVersion = newVer
	step.Artifacts = append(step.Artifacts, art)
	step.Accepted = false
	step.AcceptedVersion = 0
	step.AcceptedReviewID = ""

	// D148: Submitting a new artifact version automatically invalidates ALL prior
	// review approvals so only the current artifact version can pass acceptance!
	invalidateReason := fmt.Sprintf("superseded_by_artifact_v%d", newVer)
	invalidatePriorReviewsLocked(step, invalidateReason, now)

	if step.RequireIndependentReview {
		step.Status = StepStatusAwaitingReview
	} else {
		step.Status = StepStatusRunning
	}

	if step.TaskID != "" {
		updatedTask, uErr := e.store.UpdateTaskWithVersion(step.TaskID, nil, caller.SourceLabel(), func(t *model.ManagedTask) error {
			if t.Status == "cancelled" {
				return storage.ErrTaskTerminal
			}
			if !slices.Contains(t.ReusedArtifacts, art.ArtifactRef) {
				t.ReusedArtifacts = append(t.ReusedArtifacts, art.ArtifactRef)
			}
			t.ProgressNote = fmt.Sprintf("artifact v%d submitted (%s)", art.Version, firstNonEmptyString(shortSHA(art.CommitSHA), art.ContentDigest[:12]))
			if strings.TrimSpace(art.Summary) != "" {
				t.Evidence = art.Summary
			}
			return nil
		})
		if uErr == nil {
			e.syncTaskCache(updatedTask)
			e.broadcastTaskChanged(updatedTask)
		}
	}

	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return StepArtifactVersion{}, translateStorageError(err)
	}
	return art, nil
}

// UpdateWorkflowStepAcceptanceCriteria updates a step's acceptance criteria (e.g. master
// edits requirements mid-flight), preserving existing artifacts as reference while bumping
// AcceptanceVersion and invalidating prior approvals bound to older criteria (D148).
func (e *Engine) UpdateWorkflowStepAcceptanceCriteria(
	caller model.CallerIdentity,
	req UpdateStepAcceptanceRequest,
) (WorkflowStepState, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return WorkflowStepState{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return WorkflowStepState{}, translateStorageError(err)
	}
	if !ok {
		return WorkflowStepState{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return WorkflowStepState{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}
	if step.Status == StepStatusCompleted || step.Status == StepStatusAccepted || step.Status == StepStatusCancelled {
		return WorkflowStepState{}, &ActionExecError{Status: http.StatusConflict, Code: "step_terminal", Message: fmt.Sprintf("step %q is already %s", step.StepID, step.Status)}
	}

	now := e.now().UTC()
	step.AcceptanceCriteria = cleanStringSlice(req.AcceptanceCriteria)
	step.AcceptanceVersion++
	step.Accepted = false
	step.AcceptedVersion = 0
	step.AcceptedReviewID = ""
	invalidateReason := fmt.Sprintf("acceptance_criteria_updated_v%d", step.AcceptanceVersion)
	if strings.TrimSpace(req.Reason) != "" {
		invalidateReason += ": " + strings.TrimSpace(req.Reason)
	}
	invalidatePriorReviewsLocked(step, invalidateReason, now)

	if step.TaskID != "" {
		updatedTask, uErr := e.store.UpdateTaskWithVersion(step.TaskID, nil, caller.SourceLabel(), func(t *model.ManagedTask) error {
			t.AcceptanceCriteria = slices.Clone(step.AcceptanceCriteria)
			t.ProgressNote = fmt.Sprintf("acceptance criteria updated (v%d); prior review approvals invalidated", step.AcceptanceVersion)
			return nil
		})
		if uErr == nil {
			e.syncTaskCache(updatedTask)
			e.broadcastTaskChanged(updatedTask)
		}
	}

	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return WorkflowStepState{}, translateStorageError(err)
	}
	return cloneWorkflowStep(*step), nil
}

// StartIndependentStepReview forks a fresh, read-only independent review segment bound
// strictly to the step's current artifact/commit version (D148, sessions.md §2).
// The review segment does NOT receive raw intermediate worker chat output and CANNOT
// self-accept/complete tasks or modify agreements/config.
func (e *Engine) StartIndependentStepReview(
	ctx context.Context,
	caller model.CallerIdentity,
	req StartIndependentReviewRequest,
) (StepReviewStartResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return StepReviewStartResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return StepReviewStartResult{}, translateStorageError(err)
	}
	if !ok {
		return StepReviewStartResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	if cancelErr := e.checkWorkflowNotCancelledLocked(wf); cancelErr != nil {
		return StepReviewStartResult{}, cancelErr
	}
	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return StepReviewStartResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}
	if step.Status == StepStatusCompleted || step.Status == StepStatusAccepted {
		return StepReviewStartResult{}, &ActionExecError{Status: http.StatusConflict, Code: "step_already_completed", Message: fmt.Sprintf("step %q is already %s", step.StepID, step.Status)}
	}
	if step.Status == StepStatusCancelled {
		return StepReviewStartResult{}, &ActionExecError{Status: http.StatusConflict, Code: "step_cancelled", Message: fmt.Sprintf("step %q is cancelled", step.StepID)}
	}
	curArt, hasArt := currentStepArtifact(step)
	if !hasArt {
		return StepReviewStartResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "artifact_missing",
			Message: fmt.Sprintf("step %q has no submitted artifact version to review", step.StepID),
		}
	}

	reviewID, seqErr := e.nextP305ReviewIDLocked(step)
	if seqErr != nil {
		return StepReviewStartResult{}, translateStorageError(seqErr)
	}

	cfg := e.getConfig()
	revHarness := firstNonEmptyHarness(req.ReviewerHarness, step.ReviewerHarness, step.Harness, cfg.Harness.Kind)
	revModel := firstNonEmptyString(strings.TrimSpace(req.ReviewerModel), step.ReviewerModel, step.Model, cfg.Harness.Model)
	allowForkFalse := false

	// Read-only doro scope for independent reviewer: can inspect history/segment/task/attempts/workflow
	// and submit its own review verdict + seal its own review segment, but NEVER complete/accept/cancel
	// tasks/workflows, write config, or fork!
	readOnlyReviewScope := &model.SegmentScope{
		Role:             model.SegmentRoleTask,
		Workspace:        step.WorkspaceID,
		RestrictProjects: step.WorkspaceID != "",
		AllowedProjects:  nonEmptySlice(step.WorkspaceID),
		TaskID:           step.TaskID,
		ParentSegmentID:  wf.ParentSegmentID,
		Memory:           model.MemoryAccessReadOnly,
		AllowFork:        false,
		AllowConfigWrite: false,
		AllowedActions: []model.ActionName{
			model.ActionHistoryRecent,
			model.ActionHistorySearch,
			model.ActionHistoryGet,
			model.ActionTaskGet,
			model.ActionTaskAttempts,
			model.ActionSegmentRead,
			model.ActionSegmentSeal,
			model.ActionWorkflowGet,
			model.ActionWorkflowInspect,
			model.ActionWorkflowReviewVerdict,
		},
	}

	reviewBrief := formatIndependentReviewBrief(wf, *step, curArt, reviewID, req.ReviewInstructions)
	reviewBranchRef := fmt.Sprintf("task/%s-review-v%d-%s", firstNonEmptyString(step.TaskID, step.StepID), curArt.Version, reviewID)

	// Fork from parent segment (NOT from worker's raw intermediate segment!) so the reviewer
	// inspects ONLY the bound artifact version, diff/evidence, and acceptance criteria.
	// Leave SegmentForkRequest.TaskID empty (keeping RequestedScope.TaskID=step.TaskID) so
	// ForkSegment does NOT overwrite the worker's active Task.SegmentID/BranchRef on the single task card!
	forkRes, fErr := e.ForkSegmentLossless(ctx, caller, model.SegmentForkRequest{
		ParentSegmentID:     wf.ParentSegmentID,
		BranchRef:           reviewBranchRef,
		Role:                model.SegmentRoleTask,
		AnchorMasterMsgID:   wf.AnchorMasterMsgID,
		Brief:               reviewBrief,
		WorkspaceID:         step.WorkspaceID,
		WorkspaceDir:        firstNonEmptyString(step.WorkCopyPath, step.WorkspaceDir),
		Harness:             revHarness,
		Model:               revModel,
		ExplicitMasterGrant: req.ExplicitMasterGrant,
		Constraints:         step.ModelConstraints,
		RequestedScope:      readOnlyReviewScope,
		AllowFork:           &allowForkFalse,
	})
	if fErr != nil {
		return StepReviewStartResult{}, fErr
	}

	revNode := forkRes.Fork.Segment
	revBr := forkRes.Fork.Branch
	revGrant := forkRes.Grant
	visibleActions := e.visibleActionsForSegmentScope(revNode.SegmentID, revGrant.AttemptID, revNode.Scope)

	now := e.now().UTC()
	rec := StepReviewRecord{
		ReviewID:              reviewID,
		StepID:                step.StepID,
		TaskID:                step.TaskID,
		ArtifactVersion:       curArt.Version,
		ArtifactID:            curArt.ArtifactID,
		CommitSHA:             curArt.CommitSHA,
		ContentDigest:         curArt.ContentDigest,
		AcceptanceVersion:     step.AcceptanceVersion,
		ReviewSegmentID:       revNode.SegmentID,
		ReviewBranchRef:       revBr.Ref,
		ReviewAttemptID:       revGrant.AttemptID,
		ReviewerHarness:       revHarness,
		ReviewerModel:         revModel,
		VisibleDorothyActions: visibleActions,
		Verdict:               ReviewVerdictPending,
		CreatedAt:             now,
	}

	step.Reviews = append(step.Reviews, rec)
	step.Status = StepStatusAwaitingReview
	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return StepReviewStartResult{}, translateStorageError(err)
	}

	grantCopy := revGrant
	return StepReviewStartResult{
		Review:                rec,
		Segment:               revNode,
		Branch:                revBr,
		Grant:                 &grantCopy,
		VisibleDorothyActions: visibleActions,
		ReviewBrief:           reviewBrief,
	}, nil
}

// SubmitIndependentReviewVerdict records the independent review verdict, seals the review
// fork segment with its structured summary + residual risks, rejects stale verdicts whose
// bound artifact/commit/acceptance version was superseded while review was in flight, and
// keeps already-completed/accepted/cancelled steps strictly immutable against late verdicts (D148).
func (e *Engine) SubmitIndependentReviewVerdict(
	ctx context.Context,
	caller model.CallerIdentity,
	req SubmitReviewVerdictRequest,
) (StepReviewRecord, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return StepReviewRecord{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	if req.Verdict != ReviewVerdictApproved && req.Verdict != ReviewVerdictChangesRequested {
		return StepReviewRecord{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_verdict",
			Message: fmt.Sprintf("review verdict must be %q or %q", ReviewVerdictApproved, ReviewVerdictChangesRequested),
		}
	}

	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return StepReviewRecord{}, translateStorageError(err)
	}
	if !ok {
		return StepReviewRecord{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return StepReviewRecord{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}

	revIdx := -1
	for i := range step.Reviews {
		if step.Reviews[i].ReviewID == strings.TrimSpace(req.ReviewID) {
			revIdx = i
			break
		}
	}
	if revIdx < 0 {
		return StepReviewRecord{}, &ActionExecError{Status: http.StatusNotFound, Code: "review_not_found", Message: fmt.Sprintf("review %q not found on step %q", req.ReviewID, step.StepID)}
	}

	rec := &step.Reviews[revIdx]
	if caller.Kind == model.CallerSegmentAttempt && caller.Scope.Role == model.SegmentRoleTask &&
		rec.ReviewSegmentID != "" && caller.SegmentID != rec.ReviewSegmentID {
		return StepReviewRecord{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "review_segment_mismatch",
			Message: fmt.Sprintf("segment %q cannot submit verdict for review %q owned by segment %q", caller.SegmentID, rec.ReviewID, rec.ReviewSegmentID),
		}
	}

	now := e.now().UTC()
	rec.Summary = strings.TrimSpace(req.Summary)
	rec.Findings = cleanStringSlice(req.Findings)
	rec.ResidualRisks = cleanStringSlice(req.ResidualRisks)
	rec.ChecksVerified = cleanStringSlice(req.ChecksVerified)
	rec.UnverifiedItems = cleanStringSlice(req.UnverifiedItems)
	rec.CompletedAt = now

	// Terminal immutability guard: a late review verdict arriving AFTER the step has already
	// been accepted, completed, or cancelled MUST be recorded as stale and NEVER flip step or task state!
	stepTerminal := step.Status == StepStatusCompleted || step.Status == StepStatusAccepted || step.Status == StepStatusCancelled || wf.Status == WorkflowStatusCancelled

	// Check whether the artifact version, commit, digest, or acceptance criteria moved on!
	curArt, hasArt := currentStepArtifact(step)
	stale := stepTerminal ||
		rec.Invalidated ||
		!hasArt ||
		rec.ArtifactVersion != curArt.Version ||
		(rec.CommitSHA != "" && curArt.CommitSHA != "" && rec.CommitSHA != curArt.CommitSHA) ||
		rec.ContentDigest != curArt.ContentDigest ||
		rec.AcceptanceVersion != step.AcceptanceVersion

	if stale {
		rec.Verdict = ReviewVerdictStale
		rec.Invalidated = true
		if rec.InvalidatedReason == "" {
			if stepTerminal {
				rec.InvalidatedReason = fmt.Sprintf("step_already_%s", step.Status)
			} else {
				rec.InvalidatedReason = fmt.Sprintf("artifact_or_acceptance_superseded (review=v%d/ac%d, current=v%d/ac%d)",
					rec.ArtifactVersion, rec.AcceptanceVersion, step.CurrentArtifactVersion, step.AcceptanceVersion)
			}
		}
		if rec.InvalidatedAt.IsZero() {
			rec.InvalidatedAt = now
		}
	} else {
		rec.Verdict = req.Verdict
	}

	// Seal the independent review fork segment with concise structured handoff.
	reviewHandoffSummary := formatReviewSealSummary(*rec)
	if rec.ReviewSegmentID != "" {
		if segNode, _, rErr := e.store.ResolveSegmentOrRef(rec.ReviewSegmentID); rErr == nil && !segNode.IsTerminal() {
			if sealed, sErr := e.SealSegmentWithHandoffRequest(ctx, caller, model.SegmentSealRequest{
				SegmentID: rec.ReviewSegmentID,
				Summary:   reviewHandoffSummary,
				Artifacts: nonEmptySlice(curArt.ArtifactRef),
			}, "independent_review_completed", req.ForceCheckpoint); sErr == nil {
				rec.HandoffRef = "handoff:" + sealed.SegmentID
			}
		} else if rErr == nil && segNode.Status == model.SegmentStatusSealed {
			rec.HandoffRef = "handoff:" + segNode.SegmentID
		}
	}

	if !stale && rec.Verdict == ReviewVerdictChangesRequested {
		step.Status = StepStatusReworkRequired
		step.Accepted = false
		step.FailureReason = strings.TrimSpace(firstNonEmptyString(strings.Join(rec.Findings, "; "), rec.Summary))
		e.appendFaultEventLocked(&wf, WorkflowFaultEvent{
			StepID:     step.StepID,
			TaskID:     step.TaskID,
			Kind:       "review_rejected",
			Simulated:  true,
			Detail:     fmt.Sprintf("review %s rejected artifact v%d: %s", rec.ReviewID, rec.ArtifactVersion, step.FailureReason),
			AttemptID:  step.ActiveAttemptID,
			SegmentID:  rec.ReviewSegmentID,
			OccurredAt: now,
		})
		if step.TaskID != "" {
			updatedTask, uErr := e.store.UpdateTaskWithVersion(step.TaskID, nil, caller.SourceLabel(), func(t *model.ManagedTask) error {
				if t.Status == "completed" || t.Status == "cancelled" {
					return storage.ErrTaskTerminal
				}
				t.Status = "in_progress"
				t.WaitingReason = fmt.Sprintf("review_changes_requested (v%d): %s", rec.ArtifactVersion, step.FailureReason)
				t.ProgressNote = fmt.Sprintf("independent review %s requested rework on artifact v%d", rec.ReviewID, rec.ArtifactVersion)
				return nil
			})
			if uErr == nil {
				e.syncTaskCache(updatedTask)
				e.broadcastTaskChanged(updatedTask)
			}
		}
	} else if !stale && rec.Verdict == ReviewVerdictApproved {
		if step.TaskID != "" {
			updatedTask, uErr := e.store.UpdateTaskWithVersion(step.TaskID, nil, caller.SourceLabel(), func(t *model.ManagedTask) error {
				if t.Status == "completed" || t.Status == "cancelled" {
					return storage.ErrTaskTerminal
				}
				t.WaitingReason = ""
				t.ProgressNote = fmt.Sprintf("independent review %s approved artifact v%d", rec.ReviewID, rec.ArtifactVersion)
				return nil
			})
			if uErr == nil {
				e.syncTaskCache(updatedTask)
				e.broadcastTaskChanged(updatedTask)
			}
		}
	}

	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return StepReviewRecord{}, translateStorageError(err)
	}
	return *rec, nil
}

// StartWorkflowStepRework starts a rework attempt on the SAME ManagedTask card (preserving
// single-card attempt traceability), strictly enforcing reworkable step state, dependency
// readiness, depth & budget caps, and automatically invalidating all prior approvals (D148).
func (e *Engine) StartWorkflowStepRework(
	ctx context.Context,
	caller model.CallerIdentity,
	req StartStepReworkRequest,
) (WorkflowStepDispatchResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}

	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return WorkflowStepDispatchResult{}, translateStorageError(err)
	}
	if !ok {
		return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	if cancelErr := e.checkWorkflowNotCancelledLocked(wf); cancelErr != nil {
		return WorkflowStepDispatchResult{}, cancelErr
	}

	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}

	// Strictly gate rework entry to already-dispatched reworkable states so pending steps
	// can NEVER bypass initial dispatch readiness or concurrency-budget checks!
	switch step.Status {
	case StepStatusCompleted, StepStatusAccepted:
		return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusConflict, Code: "step_already_completed", Message: fmt.Sprintf("step %q is already %s", step.StepID, step.Status)}
	case StepStatusCancelled:
		return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusConflict, Code: "step_cancelled", Message: fmt.Sprintf("step %q is cancelled", step.StepID)}
	case StepStatusPending:
		return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusConflict, Code: "step_not_reworkable", Message: fmt.Sprintf("step %q is pending initial dispatch; dispatch it first before requesting rework", step.StepID)}
	case StepStatusNeedsVerification:
		return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusConflict, Code: "needs_verification", Message: fmt.Sprintf("step %q requires write-scene verification before rework", step.StepID)}
	case StepStatusWaitingTakeover:
		return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusConflict, Code: "waiting_takeover", Message: fmt.Sprintf("step %q is awaiting cross-harness takeover; use takeover instead of rework", step.StepID)}
	case StepStatusReworkRequired, StepStatusAwaitingReview, StepStatusRunning:
		if step.ExecutionCount <= 0 {
			return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusConflict, Code: "step_not_reworkable", Message: fmt.Sprintf("step %q has not executed an initial attempt yet", step.StepID)}
		}
	default:
		return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusConflict, Code: "step_not_reworkable", Message: fmt.Sprintf("step %q in state %q cannot enter rework", step.StepID, step.Status)}
	}
	if step.MasterTakenOver {
		return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusConflict, Code: "takeover_active", Message: fmt.Sprintf("step %q is currently taken over by master; release before reworking", step.StepID)}
	}
	if !workflowStepDepsSatisfied(&wf, step) {
		return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusConflict, Code: "dependencies_unmet", Message: fmt.Sprintf("step %q has unmet dependencies", step.StepID)}
	}
	if step.Depth > wf.MaxDepth {
		return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusBadRequest, Code: "delegation_depth_exceeded", Message: fmt.Sprintf("step %q depth %d exceeds max_depth %d", step.StepID, step.Depth, wf.MaxDepth)}
	}
	if !isStepCountedActive(step.Status) && countActiveWorkflowSteps(&wf) >= wf.Budget.MaxConcurrentBranches {
		return WorkflowStepDispatchResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "concurrency_budget_exceeded",
			Message: fmt.Sprintf("workflow %q reached max_concurrent_branches (%d)", wf.WorkflowID, wf.Budget.MaxConcurrentBranches),
		}
	}
	if step.ReworkCount >= wf.Budget.MaxReworkRounds {
		return WorkflowStepDispatchResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "budget_exceeded",
			Message: fmt.Sprintf("step %q exhausted max_rework_rounds budget (%d/%d)", step.StepID, step.ReworkCount, wf.Budget.MaxReworkRounds),
		}
	}
	if wf.AttemptsUsed >= wf.Budget.MaxTotalAttempts {
		return WorkflowStepDispatchResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "budget_exceeded",
			Message: fmt.Sprintf("workflow %q exhausted max_total_attempts budget (%d/%d)", wf.WorkflowID, wf.AttemptsUsed, wf.Budget.MaxTotalAttempts),
		}
	}

	now := e.now().UTC()
	// Seal old worker segment via core-checkpoint if still active before starting rework attempt.
	if step.ActiveSegmentID != "" {
		_ = e.sealSegmentCheckpointQuietly(step.ActiveSegmentID, fmt.Sprintf("rework_round_%d_started", step.ReworkCount+1))
	}

	// D148: Starting rework invalidates any prior approvals immediately.
	invalidatePriorReviewsLocked(step, fmt.Sprintf("rework_round_%d_started", step.ReworkCount+1), now)
	step.Accepted = false
	step.AcceptedVersion = 0
	step.AcceptedReviewID = ""

	// Assemble rework goal incorporating reviewer findings while preserving master anchor.
	var reworkNotes []string
	if strings.TrimSpace(req.ReworkInstructions) != "" {
		reworkNotes = append(reworkNotes, strings.TrimSpace(req.ReworkInstructions))
	}
	for i := len(step.Reviews) - 1; i >= 0; i-- {
		r := step.Reviews[i]
		if (req.ReviewID != "" && r.ReviewID == strings.TrimSpace(req.ReviewID)) ||
			(req.ReviewID == "" && r.Verdict == ReviewVerdictChangesRequested) {
			if len(r.Findings) > 0 {
				reworkNotes = append(reworkNotes, "Review findings: "+strings.Join(r.Findings, "; "))
			} else if r.Summary != "" {
				reworkNotes = append(reworkNotes, "Review feedback: "+r.Summary)
			}
			break
		}
	}

	reworkGoal := step.Goal
	if len(reworkNotes) > 0 {
		reworkGoal = fmt.Sprintf("%s [Rework #%d: %s]", step.Goal, step.ReworkCount+1, strings.Join(reworkNotes, " | "))
	}

	allowFork := step.AllowFork
	delReq := TaskDelegationRequest{
		ParentSegmentID:     wf.ParentSegmentID,
		TaskID:              step.TaskID, // CRITICAL: Reuse exact same single ManagedTask ID!
		Title:               step.Title,
		Goal:                reworkGoal,
		Constraints:         mergeUniqueStrings(wf.Constraints, step.Constraints),
		AcceptanceCriteria:  slices.Clone(step.AcceptanceCriteria),
		AnchorMasterMsgID:   wf.AnchorMasterMsgID,
		WorkspaceID:         step.WorkspaceID,
		WorkspaceDir:        step.WorkspaceDir,
		Harness:             firstNonEmptyHarness(req.Harness, step.Harness),
		Model:               firstNonEmptyString(strings.TrimSpace(req.Model), step.Model),
		Effort:              step.Effort,
		ExplicitMasterGrant: req.ExplicitMasterGrant,
		ModelConstraints:    step.ModelConstraints,
		AllowFork:           &allowFork,
	}

	var delRes TaskDelegationResult
	var wcRes *PrepareWorkCopyResult
	if req.UseIsolatedWorkCopy {
		// Release prior lease cleanly if preparing a fresh isolated workcopy.
		if step.WorkCopyLeaseID != "" {
			_, _ = e.ReleaseWorkCopyLease(step.WorkCopyLeaseID, step.ActiveSegmentID, "rework_new_workcopy")
		}
		combined, cErr := e.DelegateTaskWithIsolatedWorkCopy(ctx, caller, DelegateWithWorkCopyRequest{
			Delegation:                 delReq,
			WritableTargets:            slices.Clone(step.WritableTargets),
			PreferIsolatedDirForNonGit: req.PreferIsolatedDirForNonGit || step.PreferIsolatedDirForNonGit,
		})
		if cErr != nil {
			return WorkflowStepDispatchResult{}, cErr
		}
		delRes = combined.Delegation
		wcCopy := combined.WorkCopy
		wcRes = &wcCopy
	} else {
		var dErr *ActionExecError
		delRes, dErr = e.DelegateTaskFork(ctx, caller, delReq)
		if dErr != nil {
			return WorkflowStepDispatchResult{}, dErr
		}
	}

	if delRes.Waiting {
		step.WaitingReason = delRes.WaitingReason
		wf.UpdatedAt = now
		_ = e.saveWorkflowLocked(wf)
		return WorkflowStepDispatchResult{Step: cloneWorkflowStep(*step), Delegation: delRes, WorkCopy: wcRes}, nil
	}

	// If reusing the existing workcopy directory without creating a new isolated worktree,
	// rebind the workcopy lease to the new rework attempt & segment so managed writes & artifact
	// submission stay strictly bound to the active attempt.
	if wcRes != nil && wcRes.Lease.LeaseID != "" {
		step.WorkCopyLeaseID = wcRes.Lease.LeaseID
		step.WorkCopyPath = wcRes.Lease.WorkCopyPath
	} else if step.WorkCopyLeaseID != "" {
		if rebound, rErr := e.store.RebindWorkCopyLeaseIdentityAtomic(
			step.WorkCopyLeaseID,
			step.ActiveSegmentID,
			step.TaskID,
			delRes.Registration.AttemptID,
			delRes.Registration.SegmentID,
		); rErr == nil {
			step.WorkCopyLeaseID = rebound.LeaseID
			step.WorkCopyPath = rebound.WorkCopyPath
		}
	}

	step.Status = StepStatusRunning
	step.ReworkCount++
	wf.ReworksUsed++
	step.ExecutionCount++
	wf.AttemptsUsed++
	step.ActiveAttemptID = delRes.Registration.AttemptID
	step.ActiveEpoch = delRes.Registration.AttemptEpoch
	step.ActiveSegmentID = delRes.Registration.SegmentID
	step.ActiveBranchRef = delRes.Registration.BranchRef
	step.Harness = firstNonEmptyHarness(delRes.Registration.DriverSlot.Harness, delReq.Harness)
	step.Model = firstNonEmptyString(delRes.Registration.DriverSlot.ActualModel, delReq.Model)
	step.FailureReason = ""
	step.WaitingReason = ""

	attNo := len(step.AttemptHistory) + 1
	if delRes.Attempt != nil && delRes.Attempt.AttemptNo > 0 {
		attNo = delRes.Attempt.AttemptNo
	}
	step.AttemptHistory = append(step.AttemptHistory, StepAttemptTrace{
		AttemptNo:       attNo,
		AttemptID:       step.ActiveAttemptID,
		Epoch:           step.ActiveEpoch,
		SegmentID:       step.ActiveSegmentID,
		BranchRef:       step.ActiveBranchRef,
		Kind:            "rework",
		Harness:         step.Harness,
		Model:           step.Model,
		WorkCopyLeaseID: step.WorkCopyLeaseID,
		Reason:          fmt.Sprintf("rework_round_%d", step.ReworkCount),
		CreatedAt:       now,
	})

	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return WorkflowStepDispatchResult{}, translateStorageError(err)
	}
	return WorkflowStepDispatchResult{
		Step:       cloneWorkflowStep(*step),
		Delegation: delRes,
		WorkCopy:   wcRes,
	}, nil
}

// AcceptAndMergeWorkflowStep enforces D148 (ONLY the current artifact version with a
// valid, non-invalidated independent review approval can pass acceptance; publish
// authorization is tracked separately; remaining open reviews are closed so late verdicts
// cannot reopen completed work) and D145 (mainline receives ONLY the concise sealed
// handoff summary + residual risks + source segment ref, never raw worker logs).
func (e *Engine) AcceptAndMergeWorkflowStep(
	ctx context.Context,
	caller model.CallerIdentity,
	req AcceptStepRequest,
) (WorkflowStepAcceptResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return WorkflowStepAcceptResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	if caller.Kind == model.CallerSegmentAttempt && caller.Scope.Role == model.SegmentRoleTask {
		return WorkflowStepAcceptResult{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "task_self_accept_forbidden",
			Message: "task/review fork segments cannot self-accept workflow steps",
		}
	}

	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return WorkflowStepAcceptResult{}, translateStorageError(err)
	}
	if !ok {
		return WorkflowStepAcceptResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	if cancelErr := e.checkWorkflowNotCancelledLocked(wf); cancelErr != nil {
		return WorkflowStepAcceptResult{}, cancelErr
	}

	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return WorkflowStepAcceptResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}
	if step.Status == StepStatusCancelled {
		return WorkflowStepAcceptResult{}, &ActionExecError{Status: http.StatusConflict, Code: "step_cancelled", Message: fmt.Sprintf("step %q is cancelled", step.StepID)}
	}
	if step.Status == StepStatusCompleted {
		return WorkflowStepAcceptResult{}, &ActionExecError{Status: http.StatusConflict, Code: "step_already_completed", Message: fmt.Sprintf("step %q is already completed", step.StepID)}
	}
	if step.MasterTakenOver {
		return WorkflowStepAcceptResult{}, &ActionExecError{Status: http.StatusConflict, Code: "takeover_active", Message: fmt.Sprintf("step %q is currently taken over by master; release before accepting/merging", step.StepID)}
	}

	curArt, hasArt := currentStepArtifact(step)
	if !hasArt {
		return WorkflowStepAcceptResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "artifact_missing",
			Message: fmt.Sprintf("step %q has no submitted artifact version", step.StepID),
		}
	}
	if req.ExpectedArtifactVersion > 0 && req.ExpectedArtifactVersion != curArt.Version {
		return WorkflowStepAcceptResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "artifact_version_mismatch",
			Message: fmt.Sprintf("cannot accept stale artifact v%d; current artifact version is v%d (D148)", req.ExpectedArtifactVersion, curArt.Version),
		}
	}

	// Gate: verify task has no unverified pending writes or NeedsVerification flag.
	if step.TaskID != "" {
		task, found, tErr := e.loadTaskAuthoritative(step.TaskID)
		if tErr != nil {
			return WorkflowStepAcceptResult{}, translateStorageError(tErr)
		}
		if found {
			if task.NeedsVerification {
				return WorkflowStepAcceptResult{}, &ActionExecError{
					Status:  http.StatusConflict,
					Code:    "task_needs_verification",
					Message: fmt.Sprintf("task %q requires write-scene verification before acceptance", task.ID),
				}
			}
			for _, op := range task.PendingOps {
				if blocked, code := op.BlocksTakeover(); blocked {
					return WorkflowStepAcceptResult{}, &ActionExecError{
						Status:  http.StatusConflict,
						Code:    "pending_op_unverified",
						Message: fmt.Sprintf("task %q has unverified pending op %s (%s)", task.ID, op.OpID, code),
					}
				}
			}
		}
	}

	// D148 Review Approval Binding Check: ONLY an un-invalidated approval matching the EXACT
	// current artifact version, commit SHA, content digest, and acceptance version can pass!
	var matchedReview *StepReviewRecord
	if step.RequireIndependentReview || strings.TrimSpace(req.ReviewID) != "" {
		var candidate *StepReviewRecord
		if rid := strings.TrimSpace(req.ReviewID); rid != "" {
			for i := range step.Reviews {
				if step.Reviews[i].ReviewID == rid {
					cp := step.Reviews[i]
					candidate = &cp
					break
				}
			}
			if candidate == nil {
				return WorkflowStepAcceptResult{}, &ActionExecError{
					Status:  http.StatusNotFound,
					Code:    "review_not_found",
					Message: fmt.Sprintf("review %q not found on step %q", rid, step.StepID),
				}
			}
		} else {
			for i := len(step.Reviews) - 1; i >= 0; i-- {
				if step.Reviews[i].Verdict == ReviewVerdictApproved && !step.Reviews[i].Invalidated {
					cp := step.Reviews[i]
					candidate = &cp
					break
				}
			}
		}

		if candidate == nil {
			return WorkflowStepAcceptResult{}, &ActionExecError{
				Status:  http.StatusConflict,
				Code:    "review_approval_required",
				Message: fmt.Sprintf("step %q requires a valid independent review approval for current artifact v%d", step.StepID, curArt.Version),
			}
		}
		if candidate.Invalidated || candidate.Verdict == ReviewVerdictStale {
			return WorkflowStepAcceptResult{}, &ActionExecError{
				Status:  http.StatusConflict,
				Code:    "stale_review_approval",
				Message: fmt.Sprintf("review %q (v%d) is invalidated (%s); only current artifact v%d can pass acceptance (D148)", candidate.ReviewID, candidate.ArtifactVersion, firstNonEmptyString(candidate.InvalidatedReason, "stale"), curArt.Version),
			}
		}
		if candidate.Verdict != ReviewVerdictApproved {
			return WorkflowStepAcceptResult{}, &ActionExecError{
				Status:  http.StatusConflict,
				Code:    "review_not_approved",
				Message: fmt.Sprintf("review %q verdict is %q, not approved", candidate.ReviewID, candidate.Verdict),
			}
		}
		if candidate.ArtifactVersion != curArt.Version ||
			candidate.ContentDigest != curArt.ContentDigest ||
			(candidate.CommitSHA != "" && curArt.CommitSHA != "" && candidate.CommitSHA != curArt.CommitSHA) ||
			candidate.AcceptanceVersion != step.AcceptanceVersion {
			return WorkflowStepAcceptResult{}, &ActionExecError{
				Status:  http.StatusConflict,
				Code:    "stale_review_approval",
				Message: fmt.Sprintf("review %q is bound to v%d/ac%d, which does not match current artifact v%d/ac%d (D148)", candidate.ReviewID, candidate.ArtifactVersion, candidate.AcceptanceVersion, curArt.Version, step.AcceptanceVersion),
			}
		}
		matchedReview = candidate
	}

	// Build bounded mainline handoff summary (summary + verified checks + residual risks +
	// artifact version + source segment ref; NEVER raw intermediate worker chatter!).
	residualRisks := mergeUniqueStrings(curArt.ResidualRisks, req.ExtraResidualRisks)
	unverified := slices.Clone(curArt.UnverifiedItems)
	var checksVerified []string
	reviewSegID := ""
	if matchedReview != nil {
		residualRisks = mergeUniqueStrings(residualRisks, matchedReview.ResidualRisks)
		unverified = mergeUniqueStrings(unverified, matchedReview.UnverifiedItems)
		checksVerified = slices.Clone(matchedReview.ChecksVerified)
		reviewSegID = matchedReview.ReviewSegmentID
	}

	publishAuthorized := req.AuthorizePublish || wf.PublishAuthorized
	boundedSummary := formatBoundedMainlineHandoffSummary(
		wf,
		*step,
		curArt,
		matchedReview,
		strings.TrimSpace(req.SummaryOverride),
		checksVerified,
		residualRisks,
		unverified,
		publishAuthorized,
	)

	targetRef := model.NormalizeBranchRef(req.TargetRef)
	if targetRef == "" {
		targetRef = "main"
	}

	compRes, compErr := e.CompleteTaskDelegation(ctx, caller, DelegationCompletionRequest{
		TaskID:          step.TaskID,
		AttemptID:       step.ActiveAttemptID,
		Epoch:           step.ActiveEpoch,
		TargetRef:       targetRef,
		Summary:         boundedSummary,
		Artifacts:       nonEmptySlice(curArt.ArtifactRef),
		ForceCheckpoint: req.ForceCheckpoint,
		ForceRotate:     req.ForceRotate,
		CompleteTask:    true,
	})
	if compErr != nil {
		return WorkflowStepAcceptResult{}, compErr
	}

	now := e.now().UTC()
	step.Accepted = true
	step.AcceptedVersion = curArt.Version
	acceptedRevID := ""
	if matchedReview != nil {
		acceptedRevID = matchedReview.ReviewID
		step.AcceptedReviewID = acceptedRevID
	}
	step.AcceptedAt = now
	step.PublishAuthorized = publishAuthorized
	if publishAuthorized {
		step.PublishAuthorizedBy = caller.SourceLabel()
	}
	step.MergedToMain = true
	receiptCopy := compRes.Receipt
	if reviewSegID != "" && !strings.Contains(receiptCopy.Summary, reviewSegID) {
		receiptCopy.Summary = boundedSummary
	}
	step.MergeReceipt = &receiptCopy
	step.MergedResidualRisks = residualRisks
	step.Status = StepStatusCompleted
	step.CompletedAt = now

	// Close all remaining pending reviews on this step so no late verdict can reopen it!
	for i := range step.Reviews {
		if step.Reviews[i].ReviewID == acceptedRevID {
			continue
		}
		if step.Reviews[i].Verdict == ReviewVerdictPending {
			step.Reviews[i].Verdict = ReviewVerdictStale
			step.Reviews[i].Invalidated = true
			step.Reviews[i].InvalidatedReason = "step_accepted_and_completed"
			step.Reviews[i].InvalidatedAt = now
			step.Reviews[i].CompletedAt = now
			if step.Reviews[i].ReviewSegmentID != "" {
				_, _ = e.CancelSegment(caller, model.SegmentControlRequest{
					SegmentID: step.Reviews[i].ReviewSegmentID,
					Reason:    "step_accepted_and_completed",
				})
			}
		}
	}

	// Release workcopy lease cleanly upon accepted completion (keeping archived artifacts).
	if step.WorkCopyLeaseID != "" {
		_, _ = e.ReleaseWorkCopyLease(step.WorkCopyLeaseID, step.ActiveSegmentID, "workflow_step_completed")
	}

	// Update workflow status if all steps are completed.
	allDone := true
	for _, s := range wf.Steps {
		if s.Status != StepStatusCompleted {
			allDone = false
			break
		}
	}
	if allDone {
		wf.Status = WorkflowStatusCompleted
	}
	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return WorkflowStepAcceptResult{}, translateStorageError(err)
	}

	return WorkflowStepAcceptResult{
		Step:              cloneWorkflowStep(*step),
		Task:              compRes.Task,
		AcceptedArtifact:  curArt,
		AcceptedReview:    matchedReview,
		MergeReceipt:      receiptCopy,
		PublishAuthorized: publishAuthorized,
		WorkflowStatus:    wf.Status,
	}, nil
}
