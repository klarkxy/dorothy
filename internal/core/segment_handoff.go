package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/persona"
	"dorothy/internal/storage"
)

// ForkPreparationMethod describes how a forked segment's runtime session was initialized (D160, V2-64, V2-65).
type ForkPreparationMethod string

const (
	ForkMethodNativeACPFork    ForkPreparationMethod = "native_fork"
	ForkMethodPrefixReplay     ForkPreparationMethod = "prefix_replay"
	ForkMethodCrossModelWakeup ForkPreparationMethod = "cross_model_wakeup"
)

// LosslessForkResult reports the created segment node, attempt grant, session initialization
// method, independent ACPSessionID, and assembled first-turn prompt (if any).
type LosslessForkResult struct {
	Fork          model.SegmentForkResponse
	Grant         SegmentAttemptGrant
	Method        ForkPreparationMethod
	ACPSessionID  string
	WakeupPrompt  string
	SpineEntries  int
	OmittedSpines []string
}

// RestoreOutcome reports the V2-64 session restore/fallback decision for an unsealed segment.
type RestoreOutcome struct {
	SegmentID           string
	Restored            bool
	Method              string // "session/resume", "session/load", or "checkpoint_rotate"
	SealedOldSegmentID  string
	NewSegmentID        string
	NewACPSessionID     string
	PendingIntentCount  int
	RestoreAttemptCalls int
}

// BuildEvidenceCheckpointSummary synthesizes a strictly evidence-backed core-checkpoint
// handoff summary with ZERO model calls from the segment's persisted checkpoint, tool
// summaries, pending write intents, and trailing master messages on disk (D160, D121, V2-66).
func (e *Engine) BuildEvidenceCheckpointSummary(node model.SegmentNode, reason string) string {
	var parts []string
	r := strings.TrimSpace(reason)
	if r == "" {
		r = "core_checkpoint"
	}
	parts = append(parts, fmt.Sprintf("Core factual checkpoint for %s (ref=%s, reason=%s, turns=%d, tokens=%d).",
		node.SegmentID, node.Ref, r, node.TurnCount, node.EstimatedTokens))

	if node.AnchorMasterMsgID != "" {
		parts = append(parts, fmt.Sprintf("- Anchor master message: %s", node.AnchorMasterMsgID))
	}
	if node.TaskID != "" {
		parts = append(parts, fmt.Sprintf("- Bound task: %s", node.TaskID))
	}
	if node.WorkspaceDir != "" {
		parts = append(parts, fmt.Sprintf("- Workspace: %s", node.WorkspaceDir))
	}
	if node.Checkpoint != nil {
		if node.Checkpoint.LastConfirmedMsgID != "" {
			parts = append(parts, fmt.Sprintf("- Last confirmed message: %s", node.Checkpoint.LastConfirmedMsgID))
		}
		if len(node.Checkpoint.ToolSummaries) > 0 {
			parts = append(parts, fmt.Sprintf("- Observed tool summaries: %s", strings.Join(node.Checkpoint.ToolSummaries, "; ")))
		}
		if len(node.Checkpoint.PendingWriteIntents) > 0 {
			parts = append(parts, fmt.Sprintf("- Pending write intents to verify before replay: %s", strings.Join(node.Checkpoint.PendingWriteIntents, ", ")))
		}
	}
	if len(node.PendingEffects) > 0 {
		parts = append(parts, fmt.Sprintf("- Pending interrupted effects: %s", strings.Join(node.PendingEffects, ", ")))
	}

	// Include up to 3 trailing verbatim master messages from the segment Markdown file.
	if e.segDocs != nil {
		if _, msgs, _, err := e.segDocs.ReadSegmentDoc(node.SegmentID); err == nil && len(msgs) > 0 {
			var tailMaster []string
			for i := len(msgs) - 1; i >= 0 && len(tailMaster) < 3; i-- {
				if msgs[i].Speaker == model.SpeakerMaster {
					tailMaster = append(tailMaster, fmt.Sprintf("[%s] %s", msgs[i].ID, strings.TrimSpace(msgs[i].Text)))
				}
			}
			slices.Reverse(tailMaster)
			if len(tailMaster) > 0 {
				parts = append(parts, "- Trailing master messages: "+strings.Join(tailMaster, " | "))
			}
		}
	}

	return strings.Join(parts, "\n")
}

// SealSegmentWithHandoff implements D160 dual-mode sealing:
//   - If the segment has a live warm idle ACP session, TurnCount > 0, all seal preconditions
//     pass, and its model is still permitted by P2-08 policy (not revoked / not quota-exhausted),
//     calls the warm session ONCE with persona.BuildHandoffPrompt() and seals with source "model-cached".
//   - Otherwise (cold/offline/busy/revoked/quota-exhausted/error), makes ZERO model calls and
//     synthesizes a strictly evidence-backed "core-checkpoint" handoff from disk & checkpoints.
func (e *Engine) SealSegmentWithHandoff(
	ctx context.Context,
	caller model.CallerIdentity,
	segID string,
	reason string,
	forceCheckpoint bool,
) (model.SegmentNode, *ActionExecError) {
	return e.SealSegmentWithHandoffRequest(ctx, caller, model.SegmentSealRequest{
		SegmentID: segID,
	}, reason, forceCheckpoint)
}

// SealSegmentWithHandoffRequest is the full-request D160 dual-mode seal entrypoint used by
// ActionSegmentSeal and SealSegmentWithHandoff. It acquires slot.mu (non-blocking TryLock)
// and slot.ctrlMu and verifies every seal precondition (terminal state, ExpectedVersion,
// takeover, PendingSteers == 0) BEFORE dispatching INTERNAL_HANDOFF_REQUEST to a live session.
func (e *Engine) SealSegmentWithHandoffRequest(
	ctx context.Context,
	caller model.CallerIdentity,
	req model.SegmentSealRequest,
	reason string,
	forceCheckpoint bool,
) (model.SegmentNode, *ActionExecError) {
	segID := strings.TrimSpace(req.SegmentID)
	if segID == "" {
		if caller.Kind == model.CallerSegmentAttempt && caller.SegmentID != "" {
			segID = caller.SegmentID
		} else {
			return model.SegmentNode{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "segment_id is required"}
		}
	}
	req.SegmentID = segID

	preNode, preBr, err := e.store.ResolveSegmentOrRef(segID)
	if err != nil {
		return model.SegmentNode{}, translateStorageError(err)
	}
	if mutErr := e.callerCanMutateSegment(caller, preNode, preBr); mutErr != nil {
		return model.SegmentNode{}, mutErr
	}

	slot := e.getOrCreateSlot(preNode.SegmentID)
	tryWarm := !forceCheckpoint && !e.standalone &&
		strings.TrimSpace(req.Summary) == "" &&
		strings.TrimSpace(req.HandoffSource) != "core-checkpoint"

	// Acquire the per-segment turn mutex non-blockingly so we can detect an active or
	// initializing turn without deadlocking, rejecting non-forced mid-turn seals with 409 turn_in_flight.
	haveTurnLock := slot.mu.TryLock()
	if haveTurnLock {
		defer slot.mu.Unlock()
	}

	slot.ctrlMu.Lock()
	defer slot.ctrlMu.Unlock()

	node, br, err := e.store.ResolveSegmentOrRef(preNode.SegmentID)
	if err != nil {
		return model.SegmentNode{}, translateStorageError(err)
	}
	if mutErr := e.callerCanMutateSegment(caller, node, br); mutErr != nil {
		return model.SegmentNode{}, mutErr
	}
	if node.IsTerminal() {
		return model.SegmentNode{}, &ActionExecError{Status: http.StatusConflict, Code: "segment_sealed", Message: "segment is already sealed or cancelled"}
	}

	isMaster := caller.Kind == model.CallerOwnerClient || (!e.standalone && caller.Kind == model.CallerLocalCLI)
	force := req.Force && isMaster

	slot.stateMu.RLock()
	inFlight := slot.inFlight
	slot.stateMu.RUnlock()
	if (!haveTurnLock || inFlight) && !force {
		return model.SegmentNode{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "turn_in_flight",
			Message: fmt.Sprintf("segment %q currently has an in-flight turn; wait for turn completion or use force seal", node.SegmentID),
		}
	}

	// Verify all seal preconditions BEFORE prompting any live ACP session so a rejected
	// seal never injects INTERNAL_HANDOFF_REQUEST into a still-active conversation.
	curVer := segmentControlVersion(br, node)
	if req.ExpectedVersion != nil && *req.ExpectedVersion != curVer {
		nodeCopy := node
		return model.SegmentNode{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "version_conflict",
			Message: fmt.Sprintf("segment %q control version conflict: expected v%d, current v%d", node.SegmentID, *req.ExpectedVersion, curVer),
			Details: model.VersionConflictDetail{
				Object:          "segment_control",
				TargetID:        node.SegmentID,
				ExpectedVersion: *req.ExpectedVersion,
				CurrentVersion:  curVer,
				Current:         nodeCopy,
			},
		}
	}
	takenOver, takenBy := segmentTakenOverState(br, node)
	if takenOver && !isMaster {
		return model.SegmentNode{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "takeover_active",
			Message: fmt.Sprintf("segment %q is currently taken over by %s; seal rejected", node.SegmentID, takenBy),
		}
	}
	if !force && node.PendingSteers > 0 {
		return model.SegmentNode{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "pending_steers_unconsumed",
			Message: fmt.Sprintf("segment %q still has %d pending steer(s) to consume before sealing", node.SegmentID, node.PendingSteers),
		}
	}

	if tryWarm && haveTurnLock && node.TurnCount > 0 {
		var liveClient acpclient.SessionRunner
		var liveSessID string
		slot.stateMu.RLock()
		if !slot.inFlight && slot.acpClient != nil && slot.acpClient.Alive() && strings.TrimSpace(slot.acpSessionID) != "" {
			liveClient = slot.acpClient
			liveSessID = slot.acpSessionID
		}
		slot.stateMu.RUnlock()

		if liveClient != nil && liveSessID != "" {
			cfg := e.getConfig()
			hKind := firstNonEmptyHarness(node.ActualHarness, node.Harness, cfg.Harness.Kind)
			mID := firstNonEmptyString(node.ActualModel, node.Model, cfg.Harness.Model)
			if e.CanUseModelForHandoff(string(hKind), mID) {
				hCtx, cancel := context.WithTimeout(ctx, handoffTimeout)
				var buf strings.Builder
				_, pErr := liveClient.Prompt(hCtx, liveSessID, persona.BuildHandoffPrompt(), func(ev model.TurnEvent) {
					if ev.Type == model.TurnEventTextDelta {
						buf.WriteString(ev.Text)
					}
				})
				cancel()
				if pErr == nil && strings.TrimSpace(buf.String()) != "" {
					req.HandoffSource = "model-cached"
					req.Summary = strings.TrimSpace(buf.String())
				}
			}
		}
	}

	if strings.TrimSpace(req.Summary) == "" {
		req.HandoffSource = "core-checkpoint"
		req.Summary = e.BuildEvidenceCheckpointSummary(node, reason)
	}
	req.SegmentID = node.SegmentID

	return e.sealSegmentLocked(caller, req, node, br)
}

// ForkSegmentLossless implements D160/D163/V2-64/V2-65 lossless segment forking:
//   - Never injects internal summary prompts into the active parent segment.
//   - Validates target (harness, model) via P2-08 policy before starting any ACP session.
//   - Always runs the forked child in an isolated ACP subprocess carrying the child's own
//     narrowed DORO_TOKEN so parent credentials never leak and child sealing revokes access.
//   - Same-harness + same-model: tries native ACP session/fork ONLY when CanFork is advertised
//     (in the isolated child subprocess, or via parent fork + child RestoreSession), falling
//     back to NewSession + static prefix replay with recent Summary Spine and parent S1[1..k].
//   - Cross-harness or cross-model: starts an isolated target runner + NewSession and builds
//     a 3-tense wakeup prompt carrying the D165 Summary Spine + parent verbatim messages +
//     fork-brief + anchor_master_msg within the child's strictly narrowed Scope.
//   - Guarantees concurrent active segments NEVER share an ACPSessionID and rolls back the
//     committed fork node & grant if ACP startup or session initialization fails.
func (e *Engine) ForkSegmentLossless(
	ctx context.Context,
	caller model.CallerIdentity,
	req model.SegmentForkRequest,
) (LosslessForkResult, *ActionExecError) {
	if e.standalone {
		return LosslessForkResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "unavailable_in_standalone", Message: ErrStandaloneInference.Error()}
	}

	parentRefOrID := strings.TrimSpace(req.ParentSegmentID)
	if parentRefOrID == "" {
		if caller.Kind == model.CallerSegmentAttempt && caller.SegmentID != "" {
			parentRefOrID = caller.SegmentID
		} else {
			parentRefOrID = "main"
		}
	}
	parentNode, _, err := e.store.ResolveSegmentOrRef(parentRefOrID)
	if err != nil {
		return LosslessForkResult{}, translateStorageError(err)
	}

	role := req.Role
	if role == "" {
		if strings.TrimSpace(req.TaskID) != "" {
			role = model.SegmentRoleTask
		} else if strings.TrimSpace(req.BranchRef) != "" {
			role = model.InferSegmentRole(req.BranchRef)
		} else {
			role = model.SegmentRoleTask
		}
	}

	cfg := e.getConfig()
	parentHarness := firstNonEmptyHarness(parentNode.ActualHarness, parentNode.Harness, cfg.Harness.Kind)
	parentModel := firstNonEmptyString(parentNode.ActualModel, parentNode.Model, cfg.Harness.Model)
	targetHarness := firstNonEmptyHarness(req.Harness, parentHarness)
	targetModel := firstNonEmptyString(strings.TrimSpace(req.Model), parentModel)
	sameCombo := targetHarness == parentHarness && targetModel == parentModel

	// Enforce P2-08 model policy BEFORE forking or touching any ACP process, using the exact
	// same CallPurpose / one-shot grant / constraints mapping as ForkSegmentWithGrant.
	forkPurpose, oneShotGrant := e.resolveForkPolicy(caller, req, role, targetHarness, targetModel)
	policyDec := e.EvaluateModelInvocation(string(targetHarness), targetModel, forkPurpose, oneShotGrant, "", strings.TrimSpace(req.TaskID), req.Constraints)
	if !policyDec.Allowed {
		return LosslessForkResult{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    policyDec.Code,
			Message: policyDec.Reason,
		}
	}

	var prevBr model.BranchRefState
	var prevBrExisted bool
	if rawRef := strings.TrimSpace(req.BranchRef); rawRef != "" {
		prevBr, prevBrExisted, _ = e.store.GetBranch(model.NormalizeBranchRef(rawRef))
	}
	var prevTask model.ManagedTask
	var prevTaskExisted bool
	if rawTaskID := strings.TrimSpace(req.TaskID); rawTaskID != "" {
		prevTask, prevTaskExisted, _ = e.loadTaskAuthoritative(rawTaskID)
	}

	forkResp, grant, execErr := e.ForkSegmentWithGrant(ctx, caller, req)
	if execErr != nil {
		return LosslessForkResult{}, execErr
	}
	childNode := forkResp.Segment
	rollbackChild := func(reason string) {
		e.rollbackFailedFork(childNode, forkResp.Branch.Ref, prevBr, prevBrExisted, prevTask, prevTaskExisted, reason)
	}

	// Read parent's verbatim messages up to fork_from_msg (NEVER querying parent's live model!).
	parentMsgs := e.readSegmentMessagesUpTo(parentNode.SegmentID, childNode.ForkFromMsgID)
	spineView, _ := e.BuildSummarySpineForSegment(parentNode.SegmentID, parentNode.Ref, persona.DefaultSpineMaxSegments, persona.DefaultSpineTokenBudget)

	cwd := strings.TrimSpace(childNode.WorkspaceDir)
	if cwd == "" {
		cwd = cfg.WorkspaceDir
	}
	harnessCfg := cfg.Harness
	harnessCfg.Kind = targetHarness
	harnessCfg.Model = targetModel

	// Resolve live parent client & session ID from parentSlot (or main's live engine client).
	liveParentClient, liveParentSessID := e.resolveLiveParentSession(parentNode)

	// Always start an isolated ACP subprocess with the child's own narrowed DORO_TOKEN so
	// child doro CLI calls never inherit the parent subprocess's broader credentials and
	// are immediately revoked when the child segment seals.
	ipc := e.IPCInfo()
	newClient := e.newACPClient()
	if sErr := newClient.Start(ctx, acpclient.StartOptions{
		CWD:            cwd,
		Config:         harnessCfg,
		CustomAgents:   cfg.CustomAgents,
		AgentsDir:      cfg.AgentsDir(),
		DoroAddr:       ipc.Addr,
		DoroToken:      grant.Token,
		DoroBinDir:     e.doroBinDir,
		DoroRestricted: true,
	}); sErr != nil {
		_ = newClient.Close()
		rollbackChild("driver_unavailable")
		return LosslessForkResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "driver_unavailable", Message: sErr.Error()}
	}

	// Path A: Same-harness + same-model -> try native ACP session/fork ONLY if CanFork is true,
	// while keeping execution strictly inside the isolated child subprocess (newClient).
	if sameCombo && liveParentSessID != "" {
		var forkedSessID string
		if newClient.Capabilities().CanFork {
			if forker, ok := newClient.(acpclient.SessionForker); ok {
				if id, fErr := forker.ForkSession(ctx, liveParentSessID, cwd, targetModel, harnessCfg.Effort); fErr == nil {
					forkedSessID = strings.TrimSpace(id)
				}
			}
		} else if liveParentClient != nil && liveParentClient.Capabilities().CanFork &&
			(newClient.Capabilities().CanResume || newClient.Capabilities().CanLoad) {
			if parentForker, ok := liveParentClient.(acpclient.SessionForker); ok {
				if candID, fErr := parentForker.ForkSession(ctx, liveParentSessID, cwd, targetModel, harnessCfg.Effort); fErr == nil {
					candID = strings.TrimSpace(candID)
					if candID != "" && candID != liveParentSessID && candID != parentNode.ACPSessionID {
						if _, rErr := newClient.RestoreSession(ctx, candID, cwd, targetModel, harnessCfg.Effort); rErr == nil {
							forkedSessID = candID
						}
					}
				}
			}
		}

		if forkedSessID != "" && forkedSessID != liveParentSessID && forkedSessID != parentNode.ACPSessionID {
			childSlot := e.getOrCreateSlot(childNode.SegmentID)
			childSlot.stateMu.Lock()
			childSlot.acpClient = newClient
			childSlot.sharedClient = false
			childSlot.nativeForked = true
			childSlot.acpSessionID = forkedSessID
			childSlot.attemptID = grant.AttemptID
			childSlot.attemptToken = grant.Token
			childSlot.pendingWakeupPrompt = ""
			childSlot.harness = harnessCfg.Kind
			childSlot.lastActiveAt = e.now().UTC()
			childSlot.stateMu.Unlock()

			if saved, sErr := e.store.SetSegmentACPSessionAtomic(childNode.SegmentID, forkedSessID); sErr == nil {
				forkResp.Segment = saved
			}
			return LosslessForkResult{
				Fork:          forkResp,
				Grant:         grant,
				Method:        ForkMethodNativeACPFork,
				ACPSessionID:  forkedSessID,
				SpineEntries:  len(spineView.Entries),
				OmittedSpines: spineView.OmittedSegmentIDs,
			}, nil
		}
	}

	// Path B (same-combo without native fork -> prefix replay) or Path C (cross-harness/cross-model -> 3-tense wakeup):
	// Open a fresh NewSession on the isolated child runner so concurrent active segments NEVER share ACPSessionID.
	newSessID, nErr := newClient.NewSession(ctx, cwd, targetModel, harnessCfg.Effort)
	if nErr != nil {
		_ = newClient.Close()
		rollbackChild("session_start_failed")
		return LosslessForkResult{}, &ActionExecError{Status: http.StatusBadGateway, Code: "session_start_failed", Message: nErr.Error()}
	}
	if (liveParentSessID != "" && newSessID == liveParentSessID) ||
		(parentNode.ACPSessionID != "" && newSessID == parentNode.ACPSessionID) {
		_ = newClient.Close()
		rollbackChild("session_id_collision")
		return LosslessForkResult{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "session_id_collision", Message: "forked segment must not share parent ACPSessionID"}
	}

	agreements, _ := e.store.ListAgreements(false)
	cognitions, _ := e.store.TopCognitions(wakeupCognitionCap)
	reminders, _ := e.store.ListReminders(false)
	wakeupPrompt := persona.BuildWakeupPrompt(persona.WakeupInput{
		Now:                e.now(),
		Address:            cfg.Address,
		SummarySpine:       spineView.Entries,
		OmittedSegmentIDs:  spineView.OmittedSegmentIDs,
		RevokedAgreements:  spineView.RevokedAgreements,
		BackgroundInFlight: spineView.BackgroundInFlight,
		ForkBrief:          strings.TrimSpace(req.Brief),
		AnchorMasterMsgID:  childNode.AnchorMasterMsgID,
		RecentMessages:     parentMsgs,
		Reminders:          reminders,
		Agreements:         agreements,
		Cognitions:         cognitions,
		TriggerKind:        "fork",
	})

	childSlot := e.getOrCreateSlot(childNode.SegmentID)
	childSlot.stateMu.Lock()
	childSlot.acpClient = newClient
	childSlot.sharedClient = false
	childSlot.nativeForked = false
	childSlot.acpSessionID = newSessID
	childSlot.attemptID = grant.AttemptID
	childSlot.attemptToken = grant.Token
	childSlot.pendingWakeupPrompt = wakeupPrompt
	childSlot.harness = harnessCfg.Kind
	childSlot.lastActiveAt = e.now().UTC()
	childSlot.stateMu.Unlock()

	if saved, sErr := e.store.SetSegmentACPSessionAtomic(childNode.SegmentID, newSessID); sErr == nil {
		forkResp.Segment = saved
	}

	method := ForkMethodCrossModelWakeup
	if sameCombo {
		method = ForkMethodPrefixReplay
	}
	return LosslessForkResult{
		Fork:          forkResp,
		Grant:         grant,
		Method:        method,
		ACPSessionID:  newSessID,
		WakeupPrompt:  wakeupPrompt,
		SpineEntries:  len(spineView.Entries),
		OmittedSpines: spineView.OmittedSegmentIDs,
	}, nil
}

func (e *Engine) resolveLiveParentSession(parentNode model.SegmentNode) (acpclient.SessionRunner, string) {
	e.slotsMu.RLock()
	parentSlot := e.slots[parentNode.SegmentID]
	e.slotsMu.RUnlock()

	if parentSlot != nil {
		parentSlot.stateMu.RLock()
		if parentSlot.acpClient != nil && parentSlot.acpClient.Alive() && strings.TrimSpace(parentSlot.acpSessionID) != "" {
			c := parentSlot.acpClient
			sid := strings.TrimSpace(parentSlot.acpSessionID)
			parentSlot.stateMu.RUnlock()
			return c, sid
		}
		parentSlot.stateMu.RUnlock()
	}

	if parentNode.Ref == "main" {
		e.turnMu.RLock()
		activeClient := e.activeClient
		activeSessID := strings.TrimSpace(e.activeSessionID)
		e.turnMu.RUnlock()
		if activeClient != nil && activeClient.Alive() && activeSessID != "" {
			return activeClient, activeSessID
		}
		if e.acpMu.TryLock() {
			c := e.acpClient
			e.acpMu.Unlock()
			if c != nil && c.Alive() {
				if st, err := e.store.GetSegmentState(); err == nil && st.SegmentID == parentNode.SegmentID && strings.TrimSpace(st.ACPSessionID) != "" {
					return c, strings.TrimSpace(st.ACPSessionID)
				}
			}
		}
	}

	return nil, strings.TrimSpace(parentNode.ACPSessionID)
}

func (e *Engine) rollbackFailedFork(
	childNode model.SegmentNode,
	branchRef string,
	prevBr model.BranchRefState,
	prevBrExisted bool,
	prevTask model.ManagedTask,
	prevTaskExisted bool,
	reason string,
) {
	if e.auth != nil {
		e.auth.SealSegment(childNode.SegmentID)
	}
	_ = e.closeSegmentSlot(childNode.SegmentID)
	_ = e.store.RollbackFailedForkAtomic(childNode.SegmentID, branchRef, prevBr, prevBrExisted, reason)
	if childNode.TaskID != "" && prevTaskExisted {
		if updatedTask, tErr := e.store.UpdateTaskWithVersion(childNode.TaskID, nil, "core:fork-rollback", func(t *model.ManagedTask) error {
			if t.SegmentID == childNode.SegmentID {
				t.SegmentID = prevTask.SegmentID
				t.BranchRef = prevTask.BranchRef
				t.Workspace = prevTask.Workspace
			}
			return nil
		}); tErr == nil {
			e.syncTaskCache(updatedTask)
		}
	}
	_ = e.store.ReleaseWorktreeLeasesForSegment(childNode.SegmentID, reason)
}

// RestoreOrFallbackSegmentSession implements V2-64 process-reclaim recovery for an unsealed segment:
//   - Acquires per-segment turn & control locks (and e.acpMu on main) to prevent races with active turns.
//   - Enforces P2-08 model policy and dream-role IPC credential isolation before launching any runner.
//   - Only calls RestoreSession when the started driver advertises CanResume or CanLoad
//     (never calling undeclared capabilities!).
//   - If restore succeeds, rebinds the live slot to the original segment ID.
//   - If neither capability is declared or restore fails, verifies pending write intents,
//     seals the old segment with a core-checkpoint handoff (0 model summary calls), releases its
//     leases/slot/main-client, and launches a fresh subprocess with a new attempt grant for the
//     rotated successor segment (preserving foreground HeadSegmentID when rotating a background segment).
func (e *Engine) RestoreOrFallbackSegmentSession(ctx context.Context, segID string) (RestoreOutcome, error) {
	if e.standalone {
		return RestoreOutcome{}, ErrStandaloneInference
	}
	preNode, preBr, err := e.store.ResolveSegmentOrRef(segID)
	if err != nil {
		return RestoreOutcome{}, err
	}
	if preNode.IsTerminal() {
		return RestoreOutcome{}, storage.ErrSegmentSealed
	}

	holdsMainACPMu := preBr.Ref == "main" || preNode.Ref == "main"
	if holdsMainACPMu {
		e.acpMu.Lock()
		defer e.acpMu.Unlock()
	}

	slot := e.getOrCreateSlot(preNode.SegmentID)
	slot.mu.Lock()
	defer slot.mu.Unlock()

	node, br, err := e.store.ResolveSegmentOrRef(preNode.SegmentID)
	if err != nil {
		return RestoreOutcome{}, err
	}
	if node.IsTerminal() {
		return RestoreOutcome{}, storage.ErrSegmentSealed
	}
	slot.stateMu.RLock()
	alreadyLive := slot.acpClient != nil && slot.acpClient.Alive() && strings.TrimSpace(slot.acpSessionID) != ""
	liveSess := slot.acpSessionID
	slot.stateMu.RUnlock()
	if alreadyLive {
		return RestoreOutcome{
			SegmentID:       node.SegmentID,
			Restored:        true,
			Method:          "already_live",
			NewSegmentID:    node.SegmentID,
			NewACPSessionID: liveSess,
		}, nil
	}

	outcome, _, _, _, rErr := e.restoreOrFallbackCore(ctx, node, br, slot, holdsMainACPMu)
	return outcome, rErr
}

// restoreOrFallbackForTurnLocked is invoked by ExecuteSegmentTurn (holding heldSlot.mu) when
// a cold slot has a persisted ACPSessionID. It returns the live slot/node/branch to execute on.
func (e *Engine) restoreOrFallbackForTurnLocked(
	ctx context.Context,
	heldSlot *segmentSlot,
	node model.SegmentNode,
	br model.BranchRefState,
	holdsMainACPMu bool,
) (*segmentSlot, model.SegmentNode, model.BranchRefState, error) {
	_, targetSlot, targetNode, targetBr, err := e.restoreOrFallbackCore(ctx, node, br, heldSlot, holdsMainACPMu)
	return targetSlot, targetNode, targetBr, err
}

func (e *Engine) restoreOrFallbackCore(
	ctx context.Context,
	node model.SegmentNode,
	br model.BranchRefState,
	heldSlot *segmentSlot,
	holdsMainACPMu bool,
) (RestoreOutcome, *segmentSlot, model.SegmentNode, model.BranchRefState, error) {
	cfg := e.getConfig()
	cwd := firstNonEmptyString(node.WorkspaceDir, cfg.WorkspaceDir)
	if node.Role == model.SegmentRoleDream {
		cwd = filepath.Join(cfg.DataDir, "dream-workspace")
		if err := os.MkdirAll(cwd, 0o755); err != nil {
			return RestoreOutcome{}, heldSlot, node, br, fmt.Errorf("core: create dream workspace: %w", err)
		}
	}

	harnessCfg := cfg.Harness
	if node.Harness != "" {
		harnessCfg.Kind = node.Harness
	}
	if node.Model != "" {
		harnessCfg.Model = node.Model
	}
	if node.Role == model.SegmentRoleTask && strings.TrimSpace(node.RequestedEffort) != "" {
		harnessCfg.Effort = strings.TrimSpace(node.RequestedEffort)
	}

	// P2-08: Enforce live model policy BEFORE launching or restoring any ACP subprocess.
	turnPurpose := segmentTurnPurpose(node)
	activeGrant := effectiveSegmentModelGrant(node)
	preDec := e.EvaluateModelInvocation(string(harnessCfg.Kind), harnessCfg.Model, turnPurpose, activeGrant, node.SegmentID, node.TaskID, nil)
	if !preDec.Allowed {
		_, _ = e.store.UpdateSegmentModelStateAtomic(node.SegmentID, storage.SegmentModelStatePatch{
			SetRequested:            true,
			RequestedHarness:        harnessCfg.Kind,
			RequestedModel:          harnessCfg.Model,
			RequestedEffort:         harnessCfg.Effort,
			ModelVerificationStatus: model.VerifyStatusPolicyBlocked,
			ModelVerificationReason: preDec.Reason,
			WaitingReason:           preDec.Reason,
		})
		if preDec.Code == "model_autonomous_forbidden" {
			return RestoreOutcome{}, heldSlot, node, br, fmt.Errorf("%w: %s", ErrModelAutonomousForbidden, preDec.Reason)
		}
		return RestoreOutcome{}, heldSlot, node, br, fmt.Errorf("%w: %s", ErrModelPolicyBlocked, preDec.Reason)
	}

	// Dream runners must NEVER receive live IPC credentials (D162).
	ipc := e.IPCInfo()
	var doroAddr, doroToken, doroBinDir string
	var origGrant SegmentAttemptGrant
	if node.Role != model.SegmentRoleDream {
		doroAddr = ipc.Addr
		doroBinDir = e.doroBinDir
		if e.auth != nil {
			g, gErr := e.auth.IssueSegmentAttempt(node.SegmentID, "", node.Scope)
			if gErr != nil {
				return RestoreOutcome{}, heldSlot, node, br, gErr
			}
			origGrant = g
			doroToken = g.Token
		}
	}

	client := e.newACPClient()
	if err := client.Start(ctx, acpclient.StartOptions{
		CWD:            cwd,
		Config:         harnessCfg,
		CustomAgents:   cfg.CustomAgents,
		AgentsDir:      cfg.AgentsDir(),
		DoroAddr:       doroAddr,
		DoroToken:      doroToken,
		DoroBinDir:     doroBinDir,
		DoroRestricted: true,
	}); err != nil {
		_ = client.Close()
		if origGrant.AttemptID != "" && e.auth != nil {
			e.auth.RevokeAttempt(node.SegmentID, origGrant.AttemptID)
		}
		return RestoreOutcome{}, heldSlot, node, br, err
	}

	caps := client.Capabilities()
	outcome := RestoreOutcome{SegmentID: node.SegmentID}

	// Only invoke RestoreSession when the driver explicitly advertises CanResume or CanLoad (V2-64).
	if strings.TrimSpace(node.ACPSessionID) != "" && (caps.CanResume || caps.CanLoad) {
		outcome.RestoreAttemptCalls = 1
		method, rErr := client.RestoreSession(ctx, node.ACPSessionID, cwd, harnessCfg.Model, harnessCfg.Effort)
		if rErr == nil {
			slot := heldSlot
			if slot == nil {
				slot = e.getOrCreateSlot(node.SegmentID)
			}
			slot.stateMu.Lock()
			slot.acpClient = client
			slot.sharedClient = false
			slot.acpSessionID = node.ACPSessionID
			slot.attemptID = origGrant.AttemptID
			slot.attemptToken = origGrant.Token
			slot.harness = harnessCfg.Kind
			slot.lastActiveAt = e.now().UTC()
			slot.stateMu.Unlock()
			outcome.Restored = true
			outcome.Method = method
			outcome.NewSegmentID = node.SegmentID
			outcome.NewACPSessionID = node.ACPSessionID
			return outcome, slot, node, br, nil
		}
	}

	// Fallback: inspect pending write intents, seal old segment via core-checkpoint under ctrlMu,
	// tear down old subprocess/slot/leases/main-client, and launch a fresh subprocess for the
	// rotated successor segment.
	ctrlSlot := heldSlot
	if ctrlSlot == nil {
		ctrlSlot = e.getOrCreateSlot(node.SegmentID)
	}
	ctrlSlot.ctrlMu.Lock()
	freshNode, freshBr, freshErr := e.store.ResolveSegmentOrRef(node.SegmentID)
	if freshErr != nil {
		ctrlSlot.ctrlMu.Unlock()
		_ = client.Close()
		if origGrant.AttemptID != "" && e.auth != nil {
			e.auth.RevokeAttempt(node.SegmentID, origGrant.AttemptID)
		}
		return outcome, heldSlot, node, br, freshErr
	}
	node = freshNode
	br = freshBr
	wasForegroundHead := br.Ref != "" && br.HeadSegmentID == node.SegmentID

	var pendingKeys []string
	if intents, iErr := e.store.ListWriteIntents(); iErr == nil {
		for _, rec := range intents {
			if rec.SegmentID == node.SegmentID &&
				(rec.Status == model.WorkIntentPendingDispatch || rec.Status == model.WorkIntentDispatchedUnverified) {
				pendingKeys = append(pendingKeys, rec.Key)
			}
		}
	}
	outcome.PendingIntentCount = len(pendingKeys)
	if len(pendingKeys) > 0 {
		cp := model.SegmentCheckpoint{
			SegmentID:           node.SegmentID,
			BranchRef:           node.Ref,
			PendingWriteIntents: pendingKeys,
			CacheState:          "cold",
		}
		if updated, uErr := e.store.UpdateSegmentCheckpointAtomic(node.SegmentID, cp); uErr == nil {
			node = updated
		}
	}

	handoffSummary := e.BuildEvidenceCheckpointSummary(node, "restore_fallback")
	handoff := model.SegmentHandoff{
		SegmentID:        node.SegmentID,
		Source:           "core-checkpoint",
		Summary:          handoffSummary,
		AgreementVersion: e.store.AgreementVersion(),
		CreatedAt:        e.now().UTC(),
	}
	sealedOld, _, sErr := e.store.SealSegmentAtomic(node.SegmentID, nil, handoff, true)
	ctrlSlot.ctrlMu.Unlock()
	if sErr != nil {
		_ = client.Close()
		if origGrant.AttemptID != "" && e.auth != nil {
			e.auth.RevokeAttempt(node.SegmentID, origGrant.AttemptID)
		}
		return outcome, heldSlot, node, br, sErr
	}
	if e.segDocs != nil {
		if path, wErr := e.segDocs.WriteSegmentHandoffAndSeal(sealedOld, handoff); wErr == nil && path != "" {
			sealedOld.MarkdownPath = path
			if saved, saveErr := e.store.SaveSegmentNode(sealedOld); saveErr == nil {
				sealedOld = saved
			}
		}
	}
	if e.auth != nil {
		e.auth.SealSegment(sealedOld.SegmentID)
	}
	// Never reuse the subprocess whose DORO_TOKEN was bound to sealedOld (now revoked),
	// and release sealedOld's slot, main engine client (when foreground main), and worktree leases.
	_ = client.Close()
	if br.Ref == "main" && wasForegroundHead {
		e.driverEpoch.Add(1)
		if holdsMainACPMu {
			_ = e.closeACPClientLocked()
		} else if e.acpMu.TryLock() {
			_ = e.closeACPClientLocked()
			e.acpMu.Unlock()
		}
	}
	_ = e.closeSegmentSlotKeepLease(sealedOld.SegmentID, turnLeaseFromContext(ctx))
	_ = e.store.ReleaseWorktreeLeasesForSegment(sealedOld.SegmentID, "segment_restore_rotated")

	newSegID, idErr := e.store.NextSegmentID()
	if idErr != nil {
		return outcome, heldSlot, node, br, idErr
	}
	if heldLease := turnLeaseFromContext(ctx); heldLease != nil {
		heldLease.SetSegmentID(newSegID)
	}

	// Propagate unconsumed ModelAuthGrant rebound to newSegID; never copy a consumed (TurnCount > 0)
	// or revoked one-shot grant onto the rotated successor (V2-58).
	var propagatedGrant *model.SegmentModelGrant
	if node.ModelAuthGrant != nil && !node.ModelAuthGrant.Revoked {
		if !node.ModelAuthGrant.OneShot || node.TurnCount == 0 {
			gCopy := *node.ModelAuthGrant
			gCopy.SegmentID = newSegID
			propagatedGrant = &gCopy
		}
	}

	var newGrant SegmentAttemptGrant
	var newDoroAddr, newDoroToken, newDoroBinDir string
	if node.Role != model.SegmentRoleDream {
		newDoroAddr = ipc.Addr
		newDoroBinDir = e.doroBinDir
		if e.auth != nil {
			g, gErr := e.auth.IssueSegmentAttempt(newSegID, "", node.Scope)
			if gErr != nil {
				return outcome, heldSlot, node, br, gErr
			}
			newGrant = g
			newDoroToken = g.Token
		}
	}

	newClient := e.newACPClient()
	if startErr := newClient.Start(ctx, acpclient.StartOptions{
		CWD:            cwd,
		Config:         harnessCfg,
		CustomAgents:   cfg.CustomAgents,
		AgentsDir:      cfg.AgentsDir(),
		DoroAddr:       newDoroAddr,
		DoroToken:      newDoroToken,
		DoroBinDir:     newDoroBinDir,
		DoroRestricted: true,
	}); startErr != nil {
		_ = newClient.Close()
		if newGrant.AttemptID != "" && e.auth != nil {
			e.auth.RevokeAttempt(newSegID, newGrant.AttemptID)
		}
		return outcome, heldSlot, node, br, startErr
	}

	newSessID, nErr := newClient.NewSession(ctx, cwd, harnessCfg.Model, harnessCfg.Effort)
	if nErr != nil {
		_ = newClient.Close()
		if newGrant.AttemptID != "" && e.auth != nil {
			e.auth.RevokeAttempt(newSegID, newGrant.AttemptID)
		}
		return outcome, heldSlot, node, br, nErr
	}

	newController := node.Controller
	if wasForegroundHead && br.Controller != "" {
		newController = br.Controller
	}
	newNode, newBr, fErr := e.store.RotateFallbackSegmentAtomic(sealedOld.SegmentID, model.SegmentNode{
		SegmentID:         newSegID,
		Ref:               br.Ref,
		Role:              node.Role,
		Status:            model.SegmentStatusActive,
		ForkTrigger:       model.ForkTriggerRotate,
		ParentSegmentID:   sealedOld.SegmentID,
		AnchorMasterMsgID: node.AnchorMasterMsgID,
		Harness:           harnessCfg.Kind,
		Model:             harnessCfg.Model,
		RequestedHarness:  harnessCfg.Kind,
		RequestedModel:    harnessCfg.Model,
		RequestedEffort:   harnessCfg.Effort,
		ModelAuthGrant:    propagatedGrant,
		ACPSessionID:      newSessID,
		WorkspaceID:       node.WorkspaceID,
		WorkspaceDir:      cwd,
		TaskID:            node.TaskID,
		Controller:        newController,
		Background:        node.Background || !wasForegroundHead,
		Scope:             node.Scope,
		AgreementVersion:  e.store.AgreementVersion(),
	}, wasForegroundHead)
	if fErr != nil {
		_ = newClient.Close()
		if newGrant.AttemptID != "" && e.auth != nil {
			e.auth.RevokeAttempt(newSegID, newGrant.AttemptID)
		}
		return outcome, heldSlot, node, br, fErr
	}
	if e.segDocs != nil {
		if path, docErr := e.segDocs.EnsureSegmentFile(newNode); docErr == nil && path != "" {
			newNode.MarkdownPath = path
			if saved, saveErr := e.store.SaveSegmentNode(newNode); saveErr == nil {
				newNode = saved
			}
		}
	}

	// Rebind ManagedTask.SegmentID when rotating a task-bound segment.
	if strings.TrimSpace(newNode.TaskID) != "" {
		if updatedTask, tErr := e.store.UpdateTaskWithVersion(newNode.TaskID, nil, "core:restore-rotate", func(t *model.ManagedTask) error {
			if t.SegmentID == "" || t.SegmentID == sealedOld.SegmentID {
				t.SegmentID = newNode.SegmentID
			}
			if t.BranchRef == "" && newBr.Ref != "" {
				t.BranchRef = newBr.Ref
			}
			return nil
		}); tErr == nil {
			e.syncTaskCache(updatedTask)
		}
	}

	// Keep bucketSegment["current"] synchronized ONLY when foreground main rotates on restore fallback.
	if newBr.Ref == "main" && wasForegroundHead {
		_, _ = e.updateSegmentState(func(st *model.SegmentState) {
			st.SegmentID = newNode.SegmentID
			st.ACPSessionID = newSessID
			st.Harness = harnessCfg.Kind
			st.Model = harnessCfg.Model
			st.RequestedHarness = harnessCfg.Kind
			st.RequestedModel = harnessCfg.Model
			st.RequestedEffort = harnessCfg.Effort
			st.TurnCount = 0
			st.EstimatedTokens = 0
			st.HandoffSummary = handoffSummary
			st.NeedsRotation = false
			st.RotationReason = ""
		})
	}

	newSlot := e.getOrCreateSlot(newNode.SegmentID)
	newSlot.stateMu.Lock()
	newSlot.acpClient = newClient
	newSlot.sharedClient = false
	newSlot.nativeForked = false
	newSlot.acpSessionID = newSessID
	newSlot.attemptID = newGrant.AttemptID
	newSlot.attemptToken = newGrant.Token
	newSlot.harness = harnessCfg.Kind
	newSlot.lastActiveAt = e.now().UTC()
	newSlot.stateMu.Unlock()

	outcome.Restored = false
	outcome.Method = "checkpoint_rotate"
	outcome.SealedOldSegmentID = sealedOld.SegmentID
	outcome.NewSegmentID = newNode.SegmentID
	outcome.NewACPSessionID = newSessID
	return outcome, newSlot, newNode, newBr, nil
}

// MergeSegmentDynamic implements D161 & D164 dual-track dynamic merging into the
// latest active head of targetRef (default refs/heads/main), recording durable merge
// write intents so interruptions/crashes recover cleanly without double-merge (V2-66, V2-68):
//   - Track 1 (hot_merge): target head is under soft watermark and !ForceRotate -> appends
//     SpeakerMerge record to current target head preserving its warm prefix cache.
//   - Track 2 (rotate_merge): target head is at/over watermark or ForceRotate -> locks the
//     target head against active turns, seals old target head (warm-cached or core-checkpoint),
//     and atomically creates a multi-parent join head referencing ParentSegmentID=oldHead and
//     MergedSegments=[srcSegID].
func (e *Engine) MergeSegmentDynamic(
	ctx context.Context,
	caller model.CallerIdentity,
	req model.SegmentMergeRequest,
) (model.SegmentMergeResponse, *ActionExecError) {
	srcID := strings.TrimSpace(req.SourceSegmentID)
	if srcID == "" {
		return model.SegmentMergeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "source_segment_id is required"}
	}
	targetRef := model.NormalizeBranchRef(req.TargetRef)
	if targetRef == "" {
		targetRef = "main"
	}

	srcNode, srcBr, err := e.store.ResolveSegmentOrRef(srcID)
	if err != nil {
		return model.SegmentMergeResponse{}, translateStorageError(err)
	}
	if mutErr := e.callerCanMutateSegment(caller, srcNode, srcBr); mutErr != nil {
		return model.SegmentMergeResponse{}, mutErr
	}

	dstNode, dstBr, err := e.store.ResolveSegmentOrRef(targetRef)
	if err != nil {
		return model.SegmentMergeResponse{}, translateStorageError(err)
	}
	if mutErr := e.callerCanMutateSegment(caller, dstNode, dstBr); mutErr != nil {
		return model.SegmentMergeResponse{}, mutErr
	}
	if !e.callerAllowsWorkspace(caller, dstNode.WorkspaceID) {
		return model.SegmentMergeResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("target branch %q workspace %q is outside caller scope", targetRef, dstNode.WorkspaceID),
		}
	}

	cfg := e.getConfig()
	handoffTokens := 0
	if srcNode.Handoff != nil {
		handoffTokens = persona.EstimateTokens(srcNode.Handoff.Summary)
	}
	softLimit := cfg.Rotation.MaxTokens
	if softLimit <= 0 {
		softLimit = 120000
	}
	shouldRotateMerge := req.ForceRotate || (dstNode.EstimatedTokens+handoffTokens >= softLimit)

	// Record durable merge write intent before commit (V2-68 crash/interrupt reconciliation).
	intentKey := ""
	if e.store != nil {
		baseOpID := "merge:" + srcNode.SegmentID + "->" + targetRef
		rec, iErr := e.store.BeginWriteIntent(model.WriteIntentRecord{
			SegmentID: srcNode.SegmentID,
			AttemptID: caller.SourceLabel(),
			OpID:      baseOpID,
			TargetID:  srcNode.SegmentID,
			Action:    "segment_merge",
			Status:    model.WorkIntentPendingDispatch,
		})
		if errors.Is(iErr, storage.ErrIntentCancelled) {
			// A prior attempt with the same deterministic key was cancelled (e.g. version_conflict
			// or pre-commit crash); track this legitimate retry under a unique retry OpID.
			retryOpID := fmt.Sprintf("%s#retry-%d", baseOpID, e.mergeIntentSeq.Add(1))
			rec, iErr = e.store.BeginWriteIntent(model.WriteIntentRecord{
				SegmentID: srcNode.SegmentID,
				AttemptID: caller.SourceLabel(),
				OpID:      retryOpID,
				TargetID:  srcNode.SegmentID,
				Action:    "segment_merge",
				Status:    model.WorkIntentPendingDispatch,
			})
		}
		if iErr != nil {
			if errors.Is(iErr, storage.ErrIntentAlreadyConfirmed) {
				return model.SegmentMergeResponse{}, &ActionExecError{
					Status:  http.StatusConflict,
					Code:    "control_conflict",
					Message: fmt.Sprintf("segment %q merge was already confirmed", srcNode.SegmentID),
				}
			}
			if errors.Is(iErr, storage.ErrUnverifiedIntentExists) {
				return model.SegmentMergeResponse{}, &ActionExecError{
					Status:  http.StatusConflict,
					Code:    "control_conflict",
					Message: fmt.Sprintf("segment %q merge is already in flight or unverified", srcNode.SegmentID),
				}
			}
			return model.SegmentMergeResponse{}, translateStorageError(iErr)
		}
		intentKey = rec.Key
		_ = e.store.MarkWriteIntentDispatched(intentKey)
	}

	// Track 1: Hot In-Segment Merge (retains target head's warm prefix cache).
	if !shouldRotateMerge {
		res, execErr := e.MergeSegment(caller, req)
		if execErr != nil {
			if intentKey != "" {
				_ = e.store.CancelWriteIntent(intentKey, execErr.Code)
			}
			return model.SegmentMergeResponse{}, execErr
		}
		res.Mode = "hot_merge"
		_ = e.store.ReleaseWorktreeLeasesForSegment(srcNode.SegmentID, "segment_merged")
		if intentKey != "" {
			_ = e.store.ConfirmWriteIntent(intentKey, firstNonEmptyString(res.MergeMessage.ID, res.Target.SegmentID))
		}
		return res, nil
	}

	// Track 2: Rotate Merge (multi-parent join segment S4 with Parent=S3 and MergedSegments=[src]).
	// Synchronize against active turns and concurrent rotations on the target branch head.
	if targetRef == "main" {
		e.acpMu.Lock()
		defer e.acpMu.Unlock()
	}

	var lockedSlot *segmentSlot
	for attempt := 0; attempt < 4; attempt++ {
		curNode, _, rErr := e.store.ResolveSegmentOrRef(targetRef)
		if rErr != nil {
			if intentKey != "" {
				_ = e.store.CancelWriteIntent(intentKey, rErr.Error())
			}
			return model.SegmentMergeResponse{}, translateStorageError(rErr)
		}
		candSlot := e.getOrCreateSlot(curNode.SegmentID)
		candSlot.mu.Lock()
		candSlot.ctrlMu.Lock()

		recheckNode, recheckBr, reErr := e.store.ResolveSegmentOrRef(targetRef)
		if reErr != nil {
			candSlot.ctrlMu.Unlock()
			candSlot.mu.Unlock()
			if intentKey != "" {
				_ = e.store.CancelWriteIntent(intentKey, reErr.Error())
			}
			return model.SegmentMergeResponse{}, translateStorageError(reErr)
		}
		if recheckNode.SegmentID == curNode.SegmentID {
			dstNode = recheckNode
			dstBr = recheckBr
			lockedSlot = candSlot
			break
		}
		candSlot.ctrlMu.Unlock()
		candSlot.mu.Unlock()
	}
	if lockedSlot == nil {
		if intentKey != "" {
			_ = e.store.CancelWriteIntent(intentKey, "target_head_contention")
		}
		return model.SegmentMergeResponse{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "control_conflict",
			Message: fmt.Sprintf("target branch %q rotated concurrently during rotate_merge", targetRef),
		}
	}
	defer func() {
		lockedSlot.ctrlMu.Unlock()
		lockedSlot.mu.Unlock()
	}()

	if mutErr := e.callerCanMutateSegment(caller, dstNode, dstBr); mutErr != nil {
		if intentKey != "" {
			_ = e.store.CancelWriteIntent(intentKey, mutErr.Code)
		}
		return model.SegmentMergeResponse{}, mutErr
	}
	if !e.callerAllowsWorkspace(caller, dstNode.WorkspaceID) {
		if intentKey != "" {
			_ = e.store.CancelWriteIntent(intentKey, "workspace_out_of_scope")
		}
		return model.SegmentMergeResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("target branch %q workspace %q is outside caller scope", targetRef, dstNode.WorkspaceID),
		}
	}

	isMaster := caller.Kind == model.CallerOwnerClient || (!e.standalone && caller.Kind == model.CallerLocalCLI)
	curDstVer := segmentControlVersion(dstBr, dstNode)
	expectedVer := req.ExpectedVersion
	if expectedVer == nil {
		// Pin the exact resolved target head version so RotateMergeSegmentAtomic cannot seal
		// a different head than the one whose handoff was constructed.
		v := curDstVer
		expectedVer = &v
	}

	// Attempt a warm model-cached handoff when the target head has an idle warm ACP session
	// and preconditions pass; otherwise fall back to zero-inference core-checkpoint.
	handoffSource := "core-checkpoint"
	oldTargetSummary := ""
	dstTakenOver, _ := segmentTakenOverState(dstBr, dstNode)
	preconditionsOK := !dstNode.IsTerminal() &&
		dstNode.PendingSteers == 0 &&
		(!dstTakenOver || isMaster) &&
		*expectedVer == curDstVer
	if preconditionsOK && !e.standalone && dstNode.TurnCount > 0 {
		var liveClient acpclient.SessionRunner
		var liveSessID string
		if targetRef == "main" && e.acpClient != nil && e.acpClient.Alive() {
			if st, sErr := e.store.GetSegmentState(); sErr == nil && st.SegmentID == dstNode.SegmentID && strings.TrimSpace(st.ACPSessionID) != "" {
				liveClient = e.acpClient
				liveSessID = strings.TrimSpace(st.ACPSessionID)
			}
		}
		if liveClient == nil {
			lockedSlot.stateMu.RLock()
			if !lockedSlot.inFlight && lockedSlot.acpClient != nil && lockedSlot.acpClient.Alive() && strings.TrimSpace(lockedSlot.acpSessionID) != "" {
				liveClient = lockedSlot.acpClient
				liveSessID = strings.TrimSpace(lockedSlot.acpSessionID)
			}
			lockedSlot.stateMu.RUnlock()
		}
		if liveClient != nil && liveSessID != "" {
			hKind := firstNonEmptyHarness(dstNode.ActualHarness, dstNode.Harness, cfg.Harness.Kind)
			mID := firstNonEmptyString(dstNode.ActualModel, dstNode.Model, cfg.Harness.Model)
			if e.CanUseModelForHandoff(string(hKind), mID) {
				hCtx, cancel := context.WithTimeout(ctx, handoffTimeout)
				var buf strings.Builder
				_, pErr := liveClient.Prompt(hCtx, liveSessID, persona.BuildHandoffPrompt(), func(ev model.TurnEvent) {
					if ev.Type == model.TurnEventTextDelta {
						buf.WriteString(ev.Text)
					}
				})
				cancel()
				if pErr == nil && strings.TrimSpace(buf.String()) != "" {
					handoffSource = "model-cached"
					oldTargetSummary = strings.TrimSpace(buf.String())
				}
			}
		}
	}
	if oldTargetSummary == "" {
		handoffSource = "core-checkpoint"
		oldTargetSummary = e.BuildEvidenceCheckpointSummary(dstNode, "rotate_merge")
	}

	oldTargetHandoff := model.SegmentHandoff{
		SegmentID:        dstNode.SegmentID,
		Source:           handoffSource,
		Summary:          oldTargetSummary,
		AgreementVersion: e.store.AgreementVersion(),
		CreatedAt:        e.now().UTC(),
	}

	sealedOld, newJoin, updatedBr, updatedSources, rErr := e.store.RotateMergeSegmentAtomic(
		[]string{srcNode.SegmentID},
		targetRef,
		oldTargetHandoff,
		model.SegmentNode{
			AgreementVersion: e.store.AgreementVersion(),
		},
		expectedVer,
		isMaster,
	)
	if rErr != nil {
		if intentKey != "" {
			_ = e.store.CancelWriteIntent(intentKey, rErr.Error())
		}
		return model.SegmentMergeResponse{}, translateStorageError(rErr)
	}

	// Seal old target Markdown footer & write new join segment Markdown file on disk.
	// If the process crashes between RotateMergeSegmentAtomic and ConfirmWriteIntent,
	// ReconcileSegmentTopologyOnStartup replays these idempotent doc & lease repairs.
	if e.segDocs != nil {
		_, _ = e.segDocs.WriteSegmentHandoffAndSeal(sealedOld, oldTargetHandoff)
		if path, docErr := e.segDocs.EnsureSegmentFile(newJoin); docErr == nil && path != "" {
			newJoin.MarkdownPath = path
			if saved, sErr := e.store.SaveSegmentNode(newJoin); sErr == nil {
				newJoin = saved
			}
		}
	}

	// Revoke old sealed target's attempt credentials, tear down live main/slot clients,
	// and release worktree leases.
	if e.auth != nil {
		e.auth.SealSegment(sealedOld.SegmentID)
	}
	if targetRef == "main" {
		e.driverEpoch.Add(1)
		_ = e.closeACPClientLocked()
	}
	_ = e.closeSegmentSlot(sealedOld.SegmentID)
	_ = e.store.ReleaseWorktreeLeasesForSegment(sealedOld.SegmentID, "segment_rotate_merged")
	_ = e.store.ReleaseWorktreeLeasesForSegment(srcNode.SegmentID, "segment_merged")

	if intentKey != "" {
		_ = e.store.ConfirmWriteIntent(intentKey, newJoin.SegmentID)
	}

	newSrc := srcNode
	if len(updatedSources) > 0 {
		newSrc = updatedSources[0]
	}
	change := model.BranchHeadChange{
		BranchRef:    updatedBr.Ref,
		OldSegmentID: sealedOld.SegmentID,
		NewSegmentID: newJoin.SegmentID,
		RefVersion:   updatedBr.RefVersion,
		WorkspaceID:  updatedBr.WorkspaceID,
		Reason:       "rotate_merge",
	}
	e.broadcast(model.Event{
		Kind:         model.EventBranchHeadChanged,
		Timestamp:    e.now().UTC(),
		BranchRef:    updatedBr.Ref,
		SegmentID:    newJoin.SegmentID,
		RefVersion:   updatedBr.RefVersion,
		WorkspaceID:  updatedBr.WorkspaceID,
		BranchChange: &change,
	})

	return model.SegmentMergeResponse{
		Mode:                 "rotate_merge",
		Source:               newSrc,
		Target:               newJoin,
		RotatedFromSegmentID: sealedOld.SegmentID,
		Branch:               updatedBr,
	}, nil
}

// ReconcileSegmentTopologyOnStartup rebuilds any missing bbolt segment/branch entries from
// history/segments/ and reconciles incomplete segment_merge write intents left by a crash
// so each branch ref points to a single valid head segment, Markdown archives are sealed/created,
// and worktree leases are released before marking the intent confirmed (V2-09, V2-68).
func (e *Engine) ReconcileSegmentTopologyOnStartup() (rebuilt int, err error) {
	if e.store == nil {
		return 0, nil
	}
	if e.segDocs != nil {
		rebuilt, err = e.store.RebuildSegmentIndexFromDocs(e.segDocs)
		if err != nil {
			return rebuilt, err
		}
	}

	// Reconcile any unconfirmed segment_merge write intents against persisted segment edges.
	if intents, iErr := e.store.ListWriteIntents(); iErr == nil {
		for _, rec := range intents {
			if rec.Action != "segment_merge" {
				continue
			}
			if rec.Status != model.WorkIntentPendingDispatch && rec.Status != model.WorkIntentDispatchedUnverified {
				continue
			}
			node, ok, gErr := e.store.GetSegmentNode(rec.SegmentID)
			if gErr != nil || !ok {
				continue
			}
			if mergedInto := strings.TrimSpace(node.MergedInto); mergedInto != "" {
				// Repair post-commit Markdown docs and worktree leases if a crash occurred
				// right after RotateMergeSegmentAtomic committed in bbolt.
				if joinNode, okJoin, jErr := e.store.GetSegmentNode(mergedInto); jErr == nil && okJoin {
					if e.segDocs != nil {
						if path, docErr := e.segDocs.EnsureSegmentFile(joinNode); docErr == nil && path != "" && joinNode.MarkdownPath != path {
							joinNode.MarkdownPath = path
							_, _ = e.store.SaveSegmentNode(joinNode)
						}
						if joinNode.ParentSegmentID != "" {
							if sealedOld, okOld, oErr := e.store.GetSegmentNode(joinNode.ParentSegmentID); oErr == nil && okOld {
								if sealedOld.Status == model.SegmentStatusSealed && sealedOld.Handoff != nil {
									docNode, _, docHandoff, rErr := e.segDocs.ReadSegmentDoc(sealedOld.SegmentID)
									if rErr != nil || docNode.Status != model.SegmentStatusSealed || docHandoff == nil {
										if path, wErr := e.segDocs.WriteSegmentHandoffAndSeal(sealedOld, *sealedOld.Handoff); wErr == nil && path != "" && sealedOld.MarkdownPath != path {
											sealedOld.MarkdownPath = path
											_, _ = e.store.SaveSegmentNode(sealedOld)
										}
									}
								}
								_ = e.store.ReleaseWorktreeLeasesForSegment(sealedOld.SegmentID, "segment_rotate_merged_reconciled")
							}
						}
					}
				}
				_ = e.store.ReleaseWorktreeLeasesForSegment(node.SegmentID, "segment_merged_reconciled")
				_ = e.store.ConfirmWriteIntent(rec.Key, mergedInto)
			} else {
				_ = e.store.CancelWriteIntent(rec.Key, "crash_before_merge_commit")
			}
		}
	}
	return rebuilt, nil
}

func (e *Engine) readSegmentMessagesUpTo(segID, stopMsgID string) []model.HistoryMessage {
	if e.segDocs == nil || strings.TrimSpace(segID) == "" {
		return nil
	}
	_, msgs, _, err := e.segDocs.ReadSegmentDoc(segID)
	if err != nil || len(msgs) == 0 {
		return nil
	}
	stop := strings.TrimSpace(stopMsgID)
	if stop == "" {
		return msgs
	}
	out := make([]model.HistoryMessage, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m)
		if m.ID == stop {
			break
		}
	}
	return out
}
