package core

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

// SendSegmentMessage appends a message to a target segment with strict control-version
// fencing, takeover enforcement, and D163 passive preemptive fork when a master message
// interrupts a foreground constructing segment (non-human events NEVER preempt foreground).
func (e *Engine) SendSegmentMessage(
	ctx context.Context,
	caller model.CallerIdentity,
	req model.SegmentMessageRequest,
) (model.SegmentMessageResponse, *ActionExecError) {
	text := strings.TrimSpace(req.Text)
	if text == "" {
		return model.SegmentMessageResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "message text is required"}
	}
	idOrRef := strings.TrimSpace(req.SegmentID)
	if idOrRef == "" {
		idOrRef = strings.TrimSpace(req.BranchRef)
	}
	if idOrRef == "" {
		idOrRef = "main"
	}

	initialNode, _, err := e.store.ResolveSegmentOrRef(idOrRef)
	if err != nil {
		return model.SegmentMessageResponse{}, translateStorageError(err)
	}
	slot := e.getOrCreateSlot(initialNode.SegmentID)
	slot.ctrlMu.Lock()
	defer slot.ctrlMu.Unlock()

	node, br, err := e.store.ResolveSegmentOrRef(initialNode.SegmentID)
	if err != nil {
		return model.SegmentMessageResponse{}, translateStorageError(err)
	}
	if node.Role == model.SegmentRoleDream || br.ReadOnly {
		return model.SegmentMessageResponse{}, &ActionExecError{Status: http.StatusForbidden, Code: "dream_readonly", Message: "cannot post messages to read-only dream segment"}
	}
	if node.IsTerminal() {
		return model.SegmentMessageResponse{}, &ActionExecError{Status: http.StatusConflict, Code: "segment_sealed", Message: fmt.Sprintf("segment %q is %s and cannot accept new messages", node.SegmentID, node.Status)}
	}
	if mutErr := e.callerCanMutateSegment(caller, node, br); mutErr != nil {
		return model.SegmentMessageResponse{}, mutErr
	}

	isMaster := caller.Kind == model.CallerOwnerClient || (!e.standalone && caller.Kind == model.CallerLocalCLI)
	curVer := segmentControlVersion(br, node)
	takenOver, takenBy := segmentTakenOverState(br, node)
	activeCtrl := segmentController(br, node)

	if req.ExpectedVersion != nil && *req.ExpectedVersion != curVer {
		var curObj any = node
		if segmentOnBranchHead(br, node) {
			curObj = br
		}
		return model.SegmentMessageResponse{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "version_conflict",
			Message: fmt.Sprintf("segment %q control version conflict: expected v%d, current v%d", node.SegmentID, *req.ExpectedVersion, curVer),
			Details: model.VersionConflictDetail{
				Object:          "segment_control",
				TargetID:        node.SegmentID,
				ExpectedVersion: *req.ExpectedVersion,
				CurrentVersion:  curVer,
				Current:         curObj,
			},
		}
	}
	if takenOver && !isMaster {
		return model.SegmentMessageResponse{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "takeover_active",
			Message: fmt.Sprintf("segment %q is currently taken over by %s (control v%d); parent/agent dispatch rejected", node.SegmentID, takenBy, curVer),
		}
	}
	if ctrl := strings.TrimSpace(req.Controller); ctrl != "" && activeCtrl != "" && ctrl != activeCtrl {
		return model.SegmentMessageResponse{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "control_conflict",
			Message: fmt.Sprintf("controller %q does not match active controller %q on %q", ctrl, activeCtrl, node.SegmentID),
		}
	}

	speaker := req.Speaker
	if speaker == "" {
		if isMaster {
			speaker = model.SpeakerMaster
		} else {
			speaker = model.SpeakerSystem
		}
	}
	// Non-master callers (including CallerLocalCLI in standalone mode) can never forge SpeakerMaster (D41, D162).
	if speaker == model.SpeakerMaster && !isMaster {
		if e.standalone && caller.Kind == model.CallerLocalCLI {
			return model.SegmentMessageResponse{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "owner_capability_required",
				Message: "writing master messages in standalone mode requires DOROTHY_OWNER_TOKEN",
			}
		}
		return model.SegmentMessageResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "master_speaker_forbidden",
			Message: "non-master callers cannot write master speaker messages",
		}
	}

	wakeupRole := req.WakeupRole
	if wakeupRole == "" {
		if speaker == model.SpeakerMaster && isMaster {
			wakeupRole = model.WakeupRoleMaster
		} else {
			wakeupRole = model.WakeupRoleNonHuman
		}
	}
	if speaker != model.SpeakerMaster {
		wakeupRole = model.WakeupRoleNonHuman
	}

	// D163 Passive Preemptive Fork guard:
	// ONLY a master message arriving while a foreground head segment is in TurnPhaseConstructing
	// triggers atomic passive preemption (demoting S1 to background keeping its worktree write lease
	// and advancing refs/heads/<branch> to fresh foreground S2). Non-human events NEVER preempt!
	preempted := false
	var demotedID, newFGID string
	if br.HeadSegmentID == node.SegmentID && !node.Background && !br.TakenOver && wakeupRole.CanPreemptForeground() {
		phase := e.getSegmentTurnPhase(node.SegmentID)
		switch phase {
		case model.TurnPhaseConstructing:
			demoted, newHead, newBr, change, pErr := e.store.PreemptForegroundSegmentAtomic(
				br.Ref,
				model.SegmentNode{
					AnchorMasterMsgID: strings.TrimSpace(req.AnchorMasterMsgID),
				},
				node.WorkspaceID,
				"master_interrupt_during_construction",
			)
			if pErr != nil {
				return model.SegmentMessageResponse{}, translateStorageError(pErr)
			}
			// Reset legacy SegmentState counters for newly forked main head S2 and detach
			// any live deliverTurn main ACP client onto S1's background slot so a subsequent
			// foreground turn on S2 starts cleanly without contending on S1's process.
			if newBr.Ref == "main" {
				_, _ = e.updateSegmentState(func(st *model.SegmentState) {
					st.SegmentID = newHead.SegmentID
					st.ACPSessionID = ""
					st.TurnCount = 0
					st.EstimatedTokens = 0
					st.NeedsRotation = false
					st.RotationReason = ""
					st.TurnPhase = model.TurnPhaseIdle
				})
				e.detachMainForegroundToBackgroundSlot(demoted.SegmentID)
			}
			// P3-02 (D146, D163): Atomically transfer S1's active foreground turn lease
			// into the background ledger (draining if bg slots are full), demote any
			// S1-pinned queued foreground waiters, and rebind FollowBranchHead master waiters
			// to newHead so S2 immediately acquires the reserved foreground slot.
			e.Concurrency().DemoteForegroundToBackgroundWithNewHead(demoted.SegmentID, newHead.SegmentID)
			preempted = true
			demotedID = demoted.SegmentID
			newFGID = newHead.SegmentID
			node = newHead
			br = newBr

			if e.segDocs != nil {
				if path, docErr := e.segDocs.EnsureSegmentFile(node); docErr == nil && path != "" {
					if saved, sErr := e.store.SetSegmentMarkdownPathAtomic(node.SegmentID, path); sErr == nil {
						node = saved
					}
				}
				// Inject read-only background-in-flight notice on S2 (D163).
				notice := fmt.Sprintf(
					"Background construction segment %s continues in background (write_lease_held=%v). Do not duplicate its prior construction work; respond directly to master's new message.",
					demoted.SegmentID, demoted.WriteLeaseHeld,
				)
				_, _ = e.segDocs.AppendSegmentMessage(node, model.HistoryMessage{
					Speaker:         model.SpeakerSystem,
					Text:            notice,
					SegmentID:       node.SegmentID,
					SourceSegmentID: demoted.SegmentID,
				})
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

		case model.TurnPhaseStreamingDebounce:
			// Pure text just started without tool side effects: debounce-cancel in-flight
			// output on the same segment without triggering a passive fork storm (D163).
			if cancelled, _ := e.cancelSegmentSlotTurn(node.SegmentID); !cancelled && e.currentSegmentID() == node.SegmentID {
				e.cancelCurrentTurn()
			}
		}
	}

	msg, err := e.segDocs.AppendSegmentMessage(node, model.HistoryMessage{
		Speaker:           speaker,
		Text:              req.Text,
		SegmentID:         node.SegmentID,
		AnchorMasterMsgID: strings.TrimSpace(req.AnchorMasterMsgID),
	})
	if err != nil {
		return model.SegmentMessageResponse{}, translateStorageError(err)
	}
	if node.WorkspaceID != "" {
		e.TagMessageWorkspace(msg.ID, node.WorkspaceID)
	}
	if updated, uErr := e.store.RecordSegmentMessageMetaAtomic(node.SegmentID, msg.ID, false, 0, ""); uErr == nil {
		node = updated
	}

	e.broadcast(model.Event{
		Kind:        model.EventMessageAdded,
		Timestamp:   e.now().UTC(),
		BranchRef:   br.Ref,
		SegmentID:   node.SegmentID,
		WorkspaceID: node.WorkspaceID,
		Message:     &msg,
	})

	return model.SegmentMessageResponse{
		Message:                msg,
		Segment:                node,
		Branch:                 br,
		Preempted:              preempted,
		DemotedSegmentID:       demotedID,
		NewForegroundSegmentID: newFGID,
	}, nil
}

// SteerSegment implements D164 inter-segment steering (`dorothy segment steer [--interrupt]`):
//   - Soft mode: durably enqueues guidance on the target segment and sets PendingSteers > 0
//     so the target cannot seal before consuming the steering instruction.
//   - Hard mode (--interrupt): cancels the target segment's in-flight ACP turn first,
//     captures pending side-effects for reconciliation, and enqueues the steering turn.
//   - Never pulls the background segment back to foreground and strictly respects takeover
//     mutual exclusion and scope/lineage boundaries (V2-61).
func (e *Engine) SteerSegment(
	ctx context.Context,
	caller model.CallerIdentity,
	req model.SegmentSteerRequest,
) (model.SegmentSteerResponse, *ActionExecError) {
	text := strings.TrimSpace(req.Text)
	if text == "" {
		return model.SegmentSteerResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "steer text is required"}
	}
	targetRefOrID := strings.TrimSpace(req.TargetSegmentID)
	if targetRefOrID == "" {
		targetRefOrID = strings.TrimSpace(req.TargetRef)
	}
	if targetRefOrID == "" {
		return model.SegmentSteerResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "target segment_id or branch_ref is required"}
	}

	initialNode, _, err := e.store.ResolveSegmentOrRef(targetRefOrID)
	if err != nil {
		return model.SegmentSteerResponse{}, translateStorageError(err)
	}
	slot := e.getOrCreateSlot(initialNode.SegmentID)
	slot.ctrlMu.Lock()
	defer slot.ctrlMu.Unlock()

	targetNode, targetBr, err := e.store.ResolveSegmentOrRef(initialNode.SegmentID)
	if err != nil {
		return model.SegmentSteerResponse{}, translateStorageError(err)
	}
	if targetNode.Role == model.SegmentRoleDream || targetBr.ReadOnly {
		return model.SegmentSteerResponse{}, &ActionExecError{Status: http.StatusForbidden, Code: "dream_readonly", Message: "cannot steer read-only dream segment"}
	}
	if targetNode.IsTerminal() {
		return model.SegmentSteerResponse{}, &ActionExecError{Status: http.StatusConflict, Code: "segment_sealed", Message: fmt.Sprintf("target segment %q is already %s", targetNode.SegmentID, targetNode.Status)}
	}
	if targetNode.Status == model.SegmentStatusPaused {
		return model.SegmentSteerResponse{}, &ActionExecError{Status: http.StatusConflict, Code: "control_conflict", Message: fmt.Sprintf("target segment %q is paused", targetNode.SegmentID)}
	}

	isMaster := caller.Kind == model.CallerOwnerClient || (!e.standalone && caller.Kind == model.CallerLocalCLI)

	// Workspace check for ALL callers (including restricted AppView / ReflexRule).
	if !e.callerAllowsWorkspace(caller, targetNode.WorkspaceID) {
		return model.SegmentSteerResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("target segment %q workspace %q is outside caller scope", targetNode.SegmentID, targetNode.WorkspaceID),
		}
	}

	// Scope & lineage check for segment attempt callers.
	sourceSegID := strings.TrimSpace(req.SourceSegmentID)
	if caller.Kind == model.CallerSegmentAttempt {
		sourceSegID = caller.SegmentID
		if !e.callerCanSteerTarget(caller, targetNode, targetBr) {
			return model.SegmentSteerResponse{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "segment_out_of_scope",
				Message: fmt.Sprintf("segment %q is not authorized to steer %q", caller.SegmentID, targetNode.SegmentID),
			}
		}
	}

	// Verify takeover exclusion and expected_version BEFORE cancelling any in-flight turn (V2-61).
	takenOver, takenBy := segmentTakenOverState(targetBr, targetNode)
	if takenOver && !isMaster {
		return model.SegmentSteerResponse{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "takeover_active",
			Message: fmt.Sprintf("segment %q is currently taken over by %s; inter-segment steer rejected", targetNode.SegmentID, takenBy),
		}
	}
	curVer := segmentControlVersion(targetBr, targetNode)
	if req.ExpectedVersion != nil && *req.ExpectedVersion != curVer {
		var curObj any = targetNode
		if segmentOnBranchHead(targetBr, targetNode) {
			curObj = targetBr
		}
		return model.SegmentSteerResponse{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "version_conflict",
			Message: fmt.Sprintf("segment %q control version conflict: expected v%d, current v%d", targetNode.SegmentID, *req.ExpectedVersion, curVer),
			Details: model.VersionConflictDetail{
				Object:          "segment_control",
				TargetID:        targetNode.SegmentID,
				ExpectedVersion: *req.ExpectedVersion,
				CurrentVersion:  curVer,
				Current:         curObj,
			},
		}
	}

	mode := model.SteerModeSoft
	cancelledInFlight := false
	pendingEffects := slices.Clone(req.PendingEffects)
	if req.Interrupt {
		mode = model.SteerModeInterrupt
		cancelled, activeTools := e.cancelSegmentSlotTurn(targetNode.SegmentID)
		cancelledInFlight = cancelled
		for _, tool := range activeTools {
			if !slices.Contains(pendingEffects, tool) {
				pendingEffects = append(pendingEffects, tool)
			}
		}
	}

	entry := model.SteerEntry{
		TargetSegmentID: targetNode.SegmentID,
		SourceSegmentID: sourceSegID,
		SourceCaller:    caller.SourceLabel(),
		Mode:            mode,
		Text:            text,
		AnchorMasterMsg: strings.TrimSpace(req.AnchorMasterMsgID),
		PendingEffects:  pendingEffects,
	}

	updatedNode, recordedEntry, err := e.store.EnqueueSegmentSteerAtomic(targetNode.SegmentID, entry, req.ExpectedVersion, isMaster)
	if err != nil {
		return model.SegmentSteerResponse{}, translateStorageError(err)
	}

	// Durably record the steering guidance in the target segment's Markdown document (D162, D164).
	if e.segDocs != nil {
		steerBody := text
		if mode == model.SteerModeInterrupt {
			if len(pendingEffects) > 0 {
				steerBody = fmt.Sprintf("[interrupt; verify pending effects: %s] %s", strings.Join(pendingEffects, ", "), text)
			} else {
				steerBody = "[interrupt] " + text
			}
		}
		if steerMsg, aErr := e.segDocs.AppendSegmentMessage(updatedNode, model.HistoryMessage{
			Speaker:           model.SpeakerSteer,
			Text:              steerBody,
			SegmentID:         updatedNode.SegmentID,
			SourceSegmentID:   sourceSegID,
			AnchorMasterMsgID: strings.TrimSpace(req.AnchorMasterMsgID),
		}); aErr == nil {
			recordedEntry.MessageID = steerMsg.ID
			if uNode, uErr := e.store.RecordSegmentMessageMetaAtomic(updatedNode.SegmentID, steerMsg.ID, false, 0, recordedEntry.ID); uErr == nil {
				updatedNode = uNode
			}
		}
	}

	nodeCopy := updatedNode
	entryCopy := recordedEntry
	e.broadcast(model.Event{
		Kind:        model.EventSegmentSteered,
		Timestamp:   e.now().UTC(),
		BranchRef:   targetBr.Ref,
		SegmentID:   updatedNode.SegmentID,
		WorkspaceID: updatedNode.WorkspaceID,
		Segment:     &nodeCopy,
		Steer:       &entryCopy,
	})

	return model.SegmentSteerResponse{
		Steer:             recordedEntry,
		Segment:           updatedNode,
		CancelledInFlight: cancelledInFlight,
		PendingEffects:    pendingEffects,
	}, nil
}

// ConsumeSegmentSteers drains pending steering instructions at a safe turn/tool
// boundary so the segment can absorb them and subsequently seal (D164, V2-61).
func (e *Engine) ConsumeSegmentSteers(segmentID string) (model.SegmentNode, []model.SteerEntry, error) {
	if err := e.ensureRunning(); err != nil {
		return model.SegmentNode{}, nil, err
	}
	return e.store.ConsumeSegmentSteersAtomic(segmentID)
}

// TakeoverSegment switches branch/segment control to master with optimistic version fencing (V2-61).
func (e *Engine) TakeoverSegment(caller model.CallerIdentity, req model.SegmentControlRequest) (model.SegmentControlResponse, *ActionExecError) {
	if caller.Kind != model.CallerOwnerClient && caller.Kind != model.CallerLocalCLI {
		return model.SegmentControlResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "takeover_owner_only",
			Message: "segment takeover is restricted to master clients",
		}
	}
	if e.standalone && caller.Kind != model.CallerOwnerClient {
		return model.SegmentControlResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "owner_capability_required",
			Message: "segment takeover in standalone mode requires DOROTHY_OWNER_TOKEN",
		}
	}
	if req.ExpectedVersion == nil || *req.ExpectedVersion <= 0 {
		return model.SegmentControlResponse{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "expected_version_required",
			Message: "takeover requires expected_version to prevent concurrent control conflicts",
		}
	}
	idOrRef := strings.TrimSpace(req.SegmentID)
	if idOrRef == "" {
		idOrRef = strings.TrimSpace(req.BranchRef)
	}
	if idOrRef == "" {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "segment_id or branch_ref is required"}
	}

	initialNode, _, err := e.store.ResolveSegmentOrRef(idOrRef)
	if err != nil {
		return model.SegmentControlResponse{}, translateStorageError(err)
	}
	slot := e.getOrCreateSlot(initialNode.SegmentID)
	slot.ctrlMu.Lock()
	defer slot.ctrlMu.Unlock()

	controller := strings.TrimSpace(req.Controller)
	if controller == "" {
		controller = "master:" + caller.SourceLabel()
	}

	br, node, err := e.store.TakeoverSegmentAtomic(initialNode.SegmentID, *req.ExpectedVersion, controller)
	if err != nil {
		return model.SegmentControlResponse{}, translateStorageError(err)
	}

	if e.segDocs != nil {
		audit := fmt.Sprintf("takeover granted to %s (control_version=%d)", controller, br.ControlVersion)
		if reason := strings.TrimSpace(req.Reason); reason != "" {
			audit += ": " + reason
		}
		_, _ = e.segDocs.AppendSegmentMessage(node, model.HistoryMessage{
			Speaker:   model.SpeakerSystem,
			Text:      audit,
			SegmentID: node.SegmentID,
		})
	}

	nodeCopy := node
	e.broadcast(model.Event{
		Kind:        model.EventSegmentControlChanged,
		Timestamp:   e.now().UTC(),
		BranchRef:   br.Ref,
		SegmentID:   node.SegmentID,
		RefVersion:  br.ControlVersion,
		WorkspaceID: node.WorkspaceID,
		Segment:     &nodeCopy,
	})

	return model.SegmentControlResponse{Branch: br, Segment: node}, nil
}

// ReleaseSegment hands back a taken-over branch/segment to automated control,
// syncing the latest master requirements and bumped task version for the parent (V2-61).
func (e *Engine) ReleaseSegment(caller model.CallerIdentity, req model.SegmentControlRequest) (model.SegmentControlResponse, *ActionExecError) {
	if caller.Kind != model.CallerOwnerClient && caller.Kind != model.CallerLocalCLI {
		return model.SegmentControlResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "takeover_owner_only",
			Message: "segment release is restricted to master clients",
		}
	}
	if e.standalone && caller.Kind != model.CallerOwnerClient {
		return model.SegmentControlResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "owner_capability_required",
			Message: "segment release in standalone mode requires DOROTHY_OWNER_TOKEN",
		}
	}
	if req.ExpectedVersion == nil || *req.ExpectedVersion <= 0 {
		return model.SegmentControlResponse{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "expected_version_required",
			Message: "release requires expected_version to prevent stale control handback",
		}
	}
	idOrRef := strings.TrimSpace(req.SegmentID)
	if idOrRef == "" {
		idOrRef = strings.TrimSpace(req.BranchRef)
	}
	if idOrRef == "" {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "segment_id or branch_ref is required"}
	}

	initialNode, _, err := e.store.ResolveSegmentOrRef(idOrRef)
	if err != nil {
		return model.SegmentControlResponse{}, translateStorageError(err)
	}
	slot := e.getOrCreateSlot(initialNode.SegmentID)
	slot.ctrlMu.Lock()
	defer slot.ctrlMu.Unlock()

	taskNote := strings.TrimSpace(req.TaskNote)
	if taskNote == "" {
		taskNote = strings.TrimSpace(req.Note)
	}
	// If no explicit handback note was supplied, capture the latest master message in the
	// segment so parent automatically sees master's updated requirements on handback (V2-61).
	if taskNote == "" && e.segDocs != nil {
		if _, msgs, _, dErr := e.segDocs.ReadSegmentDoc(initialNode.SegmentID); dErr == nil {
			for i := len(msgs) - 1; i >= 0; i-- {
				if msgs[i].Speaker == model.SpeakerMaster {
					taskNote = strings.TrimSpace(msgs[i].Text)
					break
				}
			}
		}
	}

	restoredCtrl := strings.TrimSpace(req.Controller)
	if restoredCtrl == "" {
		restoredCtrl = "dot"
	}

	// P2-08 (V2-58): Handing a segment back to autonomous Dot control requires
	// CallPurposeAutonomousTakeover without inheriting any one-shot manual grant.
	if strings.EqualFold(restoredCtrl, "dot") {
		if latestNode, _, rErr := e.store.ResolveSegmentOrRef(initialNode.SegmentID); rErr == nil {
			initialNode = latestNode
		}
		cfg := e.getConfig()
		relHarness := firstNonEmptyHarness(initialNode.ActualHarness, initialNode.Harness, cfg.Harness.Kind)
		relModel := firstNonEmptyString(initialNode.ActualModel, initialNode.Model, cfg.Harness.Model)
		relDec := e.EvaluateModelInvocation(string(relHarness), relModel, model.CallPurposeAutonomousTakeover, nil, initialNode.SegmentID, initialNode.TaskID, nil)
		if !relDec.Allowed {
			return model.SegmentControlResponse{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    relDec.Code,
				Message: relDec.Reason,
			}
		}
	}

	br, node, task, err := e.store.ReleaseSegmentAtomic(initialNode.SegmentID, *req.ExpectedVersion, restoredCtrl, taskNote, caller.SourceLabel())
	if err != nil {
		return model.SegmentControlResponse{}, translateStorageError(err)
	}

	if e.segDocs != nil {
		audit := fmt.Sprintf("control released back to %s (control_version=%d)", restoredCtrl, br.ControlVersion)
		if taskNote != "" {
			audit += " — synced requirements: " + taskNote
		}
		_, _ = e.segDocs.AppendSegmentMessage(node, model.HistoryMessage{
			Speaker:   model.SpeakerSystem,
			Text:      audit,
			SegmentID: node.SegmentID,
		})
	}

	nodeCopy := node
	e.broadcast(model.Event{
		Kind:        model.EventSegmentControlChanged,
		Timestamp:   e.now().UTC(),
		BranchRef:   br.Ref,
		SegmentID:   node.SegmentID,
		RefVersion:  br.ControlVersion,
		WorkspaceID: node.WorkspaceID,
		Segment:     &nodeCopy,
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

	return model.SegmentControlResponse{Branch: br, Segment: node, Task: task}, nil
}

// PauseSegment pauses a single segment without affecting other active segments or Core (V2-60).
func (e *Engine) PauseSegment(caller model.CallerIdentity, req model.SegmentControlRequest) (model.SegmentControlResponse, *ActionExecError) {
	idOrRef := strings.TrimSpace(req.SegmentID)
	if idOrRef == "" {
		idOrRef = strings.TrimSpace(req.BranchRef)
	}
	if idOrRef == "" {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "segment_id or branch_ref is required"}
	}
	preNode, preBr, err := e.store.ResolveSegmentOrRef(idOrRef)
	if err != nil {
		return model.SegmentControlResponse{}, translateStorageError(err)
	}
	if mutErr := e.callerCanMutateSegment(caller, preNode, preBr); mutErr != nil {
		return model.SegmentControlResponse{}, mutErr
	}
	slot := e.getOrCreateSlot(preNode.SegmentID)
	slot.ctrlMu.Lock()
	defer slot.ctrlMu.Unlock()

	isMaster := caller.Kind == model.CallerOwnerClient || (!e.standalone && caller.Kind == model.CallerLocalCLI)
	br, node, err := e.store.SetSegmentStatusAtomic(preNode.SegmentID, req.ExpectedVersion, model.SegmentStatusPaused, req.Reason, isMaster)
	if err != nil {
		return model.SegmentControlResponse{}, translateStorageError(err)
	}
	nodeCopy := node
	e.broadcast(model.Event{
		Kind:        model.EventSegmentChanged,
		Timestamp:   e.now().UTC(),
		BranchRef:   br.Ref,
		SegmentID:   node.SegmentID,
		WorkspaceID: node.WorkspaceID,
		Segment:     &nodeCopy,
	})
	return model.SegmentControlResponse{Branch: br, Segment: node}, nil
}

// ResumeSegment resumes a paused segment (V2-60).
func (e *Engine) ResumeSegment(caller model.CallerIdentity, req model.SegmentControlRequest) (model.SegmentControlResponse, *ActionExecError) {
	idOrRef := strings.TrimSpace(req.SegmentID)
	if idOrRef == "" {
		idOrRef = strings.TrimSpace(req.BranchRef)
	}
	if idOrRef == "" {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "segment_id or branch_ref is required"}
	}
	preNode, preBr, err := e.store.ResolveSegmentOrRef(idOrRef)
	if err != nil {
		return model.SegmentControlResponse{}, translateStorageError(err)
	}
	if mutErr := e.callerCanMutateSegment(caller, preNode, preBr); mutErr != nil {
		return model.SegmentControlResponse{}, mutErr
	}
	slot := e.getOrCreateSlot(preNode.SegmentID)
	slot.ctrlMu.Lock()
	defer slot.ctrlMu.Unlock()

	isMaster := caller.Kind == model.CallerOwnerClient || (!e.standalone && caller.Kind == model.CallerLocalCLI)
	br, node, err := e.store.SetSegmentStatusAtomic(preNode.SegmentID, req.ExpectedVersion, model.SegmentStatusActive, "", isMaster)
	if err != nil {
		return model.SegmentControlResponse{}, translateStorageError(err)
	}
	nodeCopy := node
	e.broadcast(model.Event{
		Kind:        model.EventSegmentChanged,
		Timestamp:   e.now().UTC(),
		BranchRef:   br.Ref,
		SegmentID:   node.SegmentID,
		WorkspaceID: node.WorkspaceID,
		Segment:     &nodeCopy,
	})
	e.resumePendingWaitTicketsForSegment(node.SegmentID)
	return model.SegmentControlResponse{Branch: br, Segment: node}, nil
}

// CancelSegment cancels a segment, aborts only its own in-flight turn, revokes its
// attempt credentials immediately, and releases its active worktree lease if safe (V2-60, V2-70).
func (e *Engine) CancelSegment(caller model.CallerIdentity, req model.SegmentControlRequest) (model.SegmentControlResponse, *ActionExecError) {
	idOrRef := strings.TrimSpace(req.SegmentID)
	if idOrRef == "" {
		idOrRef = strings.TrimSpace(req.BranchRef)
	}
	if idOrRef == "" {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "segment_id or branch_ref is required"}
	}
	preNode, preBr, err := e.store.ResolveSegmentOrRef(idOrRef)
	if err != nil {
		return model.SegmentControlResponse{}, translateStorageError(err)
	}
	if mutErr := e.callerCanMutateSegment(caller, preNode, preBr); mutErr != nil {
		return model.SegmentControlResponse{}, mutErr
	}
	slot := e.getOrCreateSlot(preNode.SegmentID)
	slot.ctrlMu.Lock()
	defer slot.ctrlMu.Unlock()

	slot.stateMu.RLock()
	inFlightConstructing := slot.inFlight && slot.turnPhase == model.TurnPhaseConstructing
	slot.stateMu.RUnlock()

	isMaster := caller.Kind == model.CallerOwnerClient || (!e.standalone && caller.Kind == model.CallerLocalCLI)
	br, node, err := e.store.SetSegmentStatusAtomic(preNode.SegmentID, req.ExpectedVersion, model.SegmentStatusCancelled, req.Reason, isMaster)
	if err != nil {
		return model.SegmentControlResponse{}, translateStorageError(err)
	}
	e.CancelSegmentQueuedTurns(node.SegmentID)
	e.cancelWaitTicketsForOwner(node.TaskID, node.SegmentID, firstNonEmptyString(req.Reason, "segment_cancelled"))
	_, _ = e.cancelSegmentSlotTurn(node.SegmentID)
	_ = e.closeSegmentSlotWithReason(node.SegmentID, ReleaseReasonCancelled)
	if e.auth != nil {
		e.auth.SealSegment(node.SegmentID)
	}
	if inFlightConstructing {
		_ = e.store.TransitionWorktreeLeasesNeedsVerificationForSegment(node.SegmentID, "segment_cancelled_during_construction")
	} else {
		_ = e.store.ReleaseWorktreeLeasesForSegment(node.SegmentID, "segment_cancelled")
	}
	nodeCopy := node
	e.broadcast(model.Event{
		Kind:        model.EventSegmentChanged,
		Timestamp:   e.now().UTC(),
		BranchRef:   br.Ref,
		SegmentID:   node.SegmentID,
		WorkspaceID: node.WorkspaceID,
		Segment:     &nodeCopy,
	})
	return model.SegmentControlResponse{Branch: br, Segment: node}, nil
}

// SealSegment writes the handoff footer, marks the segment permanently sealed read-only,
// revokes all attempt credentials bound to it, and enforces the PendingSteers seal gate (D160, D164, V2-61, V2-70).
func (e *Engine) SealSegment(caller model.CallerIdentity, req model.SegmentSealRequest) (model.SegmentNode, *ActionExecError) {
	segID := strings.TrimSpace(req.SegmentID)
	if segID == "" {
		if caller.Kind == model.CallerSegmentAttempt && caller.SegmentID != "" {
			segID = caller.SegmentID
		} else {
			return model.SegmentNode{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "segment_id is required"}
		}
	}

	preNode, preBr, err := e.store.ResolveSegmentOrRef(segID)
	if err != nil {
		return model.SegmentNode{}, translateStorageError(err)
	}
	if mutErr := e.callerCanMutateSegment(caller, preNode, preBr); mutErr != nil {
		return model.SegmentNode{}, mutErr
	}
	slot := e.getOrCreateSlot(preNode.SegmentID)
	slot.ctrlMu.Lock()
	defer slot.ctrlMu.Unlock()

	// Re-read authoritative state under slot.ctrlMu to prevent TOCTOU races with
	// concurrent takeover, steer, cancel, or repeated seal requests.
	preNode, preBr, err = e.store.ResolveSegmentOrRef(preNode.SegmentID)
	if err != nil {
		return model.SegmentNode{}, translateStorageError(err)
	}
	return e.sealSegmentLocked(caller, req, preNode, preBr)
}

// sealSegmentLocked executes atomic sealing while caller holds slot.ctrlMu.
func (e *Engine) sealSegmentLocked(caller model.CallerIdentity, req model.SegmentSealRequest, preNode model.SegmentNode, preBr model.BranchRefState) (model.SegmentNode, *ActionExecError) {
	if mutErr := e.callerCanMutateSegment(caller, preNode, preBr); mutErr != nil {
		return model.SegmentNode{}, mutErr
	}
	if preNode.IsTerminal() {
		return model.SegmentNode{}, translateStorageError(storage.ErrSegmentSealed)
	}

	isMaster := caller.Kind == model.CallerOwnerClient || (!e.standalone && caller.Kind == model.CallerLocalCLI)
	force := req.Force && isMaster

	slot := e.getOrCreateSlot(preNode.SegmentID)
	slot.stateMu.RLock()
	inFlight := slot.inFlight
	inFlightConstructing := slot.inFlight && slot.turnPhase == model.TurnPhaseConstructing
	slot.stateMu.RUnlock()
	if inFlight && !force {
		return model.SegmentNode{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "turn_in_flight",
			Message: fmt.Sprintf("segment %q currently has an in-flight turn; wait for turn completion or use force seal", preNode.SegmentID),
		}
	}

	summary := strings.TrimSpace(req.Summary)
	if summary == "" {
		summary = fmt.Sprintf("Segment %s sealed at %s.", preNode.SegmentID, e.now().UTC().Format(time.RFC3339))
	}
	handoffSource := strings.TrimSpace(req.HandoffSource)
	if handoffSource != "model-cached" && handoffSource != "core-checkpoint" {
		handoffSource = "core-checkpoint"
	}
	if handoffSource == "model-cached" {
		cfg := e.getConfig()
		segHarness := firstNonEmptyHarness(preNode.ActualHarness, preNode.Harness, cfg.Harness.Kind)
		segModel := firstNonEmptyString(preNode.ActualModel, preNode.Model)
		if !e.CanUseModelForHandoff(string(segHarness), segModel) {
			handoffSource = "core-checkpoint"
			summary = BuildCoreCheckpointSummary(model.SegmentState{}, &preNode, "model_revoked_or_unavailable")
		}
	}

	handoff := model.SegmentHandoff{
		SegmentID:        preNode.SegmentID,
		Source:           handoffSource,
		Summary:          summary,
		Artifacts:        slices.Clone(req.Artifacts),
		PendingRefs:      slices.Clone(req.PendingRefs),
		AgreementVersion: e.store.AgreementVersion(),
		CreatedAt:        e.now().UTC(),
	}

	// Pre-verify takeover exclusion, expected version, and PendingSteers fence before writing Markdown.
	takenOver, takenBy := segmentTakenOverState(preBr, preNode)
	if takenOver && !isMaster {
		return model.SegmentNode{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "takeover_active",
			Message: fmt.Sprintf("segment %q is currently taken over by %s", preNode.SegmentID, takenBy),
		}
	}
	if !force && preNode.PendingSteers > 0 {
		return model.SegmentNode{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "pending_steers_unconsumed",
			Message: fmt.Sprintf("segment %q still has %d pending steer(s) to consume before sealing", preNode.SegmentID, preNode.PendingSteers),
		}
	}
	curVer := segmentControlVersion(preBr, preNode)
	if req.ExpectedVersion != nil && *req.ExpectedVersion != curVer {
		return model.SegmentNode{}, translateStorageError(&storage.VersionConflictError{
			Object:          "segment_control",
			TargetID:        preNode.SegmentID,
			ExpectedVersion: *req.ExpectedVersion,
			CurrentVersion:  curVer,
			Current:         preNode,
		})
	}

	// Write handoff & sealed status to Markdown document FIRST so bbolt never commits
	// sealed state if disk write fails (keeping RebuildSegmentIndexFromDocs consistent).
	var docPath string
	if e.segDocs != nil {
		docNode := preNode
		docNode.Status = model.SegmentStatusSealed
		docNode.SealedAt = handoff.CreatedAt
		docNode.Handoff = &handoff
		docNode.ControlVersion = curVer + 1
		p, wErr := e.segDocs.WriteSegmentHandoffAndSeal(docNode, handoff)
		if wErr != nil {
			return model.SegmentNode{}, &ActionExecError{
				Status:  http.StatusInternalServerError,
				Code:    "storage_error",
				Message: fmt.Sprintf("write segment handoff markdown: %v", wErr),
			}
		}
		docPath = p
	}

	sealedNode, br, err := e.store.SealSegmentAtomic(preNode.SegmentID, req.ExpectedVersion, handoff, force, isMaster)
	if err != nil {
		return model.SegmentNode{}, translateStorageError(err)
	}
	if docPath != "" {
		if saved, sErr := e.store.SetSegmentMarkdownPathAtomic(sealedNode.SegmentID, docPath); sErr == nil {
			sealedNode = saved
		}
	}

	// Immediately revoke every attempt credential bound to the sealed segment (V2-70).
	if e.auth != nil {
		e.auth.SealSegment(sealedNode.SegmentID)
	}
	e.cancelWaitTicketsForOwner("", sealedNode.SegmentID, "segment_sealed")
	_, _ = e.cancelSegmentSlotTurn(sealedNode.SegmentID)
	_ = e.closeSegmentSlot(sealedNode.SegmentID)
	if inFlightConstructing {
		_ = e.store.TransitionWorktreeLeasesNeedsVerificationForSegment(sealedNode.SegmentID, "segment_force_sealed_during_construction")
		if sealedNode.TaskID != "" {
			if t, ok, tErr := e.store.GetTask(sealedNode.TaskID); tErr == nil && ok {
				e.syncTaskCache(t)
			}
		}
	} else {
		_ = e.store.ReleaseWorktreeLeasesForSegment(sealedNode.SegmentID, "segment_sealed")
	}

	nodeCopy := sealedNode
	e.broadcast(model.Event{
		Kind:        model.EventSegmentChanged,
		Timestamp:   e.now().UTC(),
		BranchRef:   br.Ref,
		SegmentID:   sealedNode.SegmentID,
		WorkspaceID: sealedNode.WorkspaceID,
		Segment:     &nodeCopy,
	})
	return sealedNode, nil
}

// MergeSegment merges a sealed segment's handoff into the dynamically resolved latest
// head segment of targetRef (default refs/heads/main) (D161, D164).
func (e *Engine) MergeSegment(caller model.CallerIdentity, req model.SegmentMergeRequest) (model.SegmentMergeResponse, *ActionExecError) {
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

	isMaster := caller.Kind == model.CallerOwnerClient || (!e.standalone && caller.Kind == model.CallerLocalCLI)

	// Validate & commit merge edges atomically in bbolt FIRST so conflicts never write orphan merge records.
	updatedSrc, updatedDst, updatedBr, err := e.store.RecordSegmentMergeAtomic(srcNode.SegmentID, targetRef, req.ExpectedVersion, isMaster, "")
	if err != nil {
		return model.SegmentMergeResponse{}, translateStorageError(err)
	}

	summary := strings.TrimSpace(req.Summary)
	if summary == "" && updatedSrc.Handoff != nil {
		summary = strings.TrimSpace(updatedSrc.Handoff.Summary)
	}
	if summary == "" {
		summary = fmt.Sprintf("Merged handoff from %s", updatedSrc.SegmentID)
	}

	var mergeMsg model.HistoryMessage
	if e.segDocs != nil {
		mergeMsg, err = e.segDocs.AppendSegmentMessage(updatedDst, model.HistoryMessage{
			Speaker:            model.SpeakerMerge,
			Text:               summary,
			SegmentID:          updatedDst.SegmentID,
			SourceSegmentID:    updatedSrc.SegmentID,
			MergeFromSegmentID: updatedSrc.SegmentID,
		})
		if err != nil {
			return model.SegmentMergeResponse{}, translateStorageError(err)
		}
		if uSrc, uErr := e.store.UpdateSegmentMergedInto(updatedSrc.SegmentID, mergeMsg.ID); uErr == nil {
			updatedSrc = uSrc
		}
		if uDst, uErr := e.store.RecordSegmentMessageMetaAtomic(updatedDst.SegmentID, mergeMsg.ID, false, 0, ""); uErr == nil {
			updatedDst = uDst
		}
	}

	dstCopy := updatedDst
	e.broadcast(model.Event{
		Kind:        model.EventSegmentChanged,
		Timestamp:   e.now().UTC(),
		BranchRef:   updatedBr.Ref,
		SegmentID:   updatedDst.SegmentID,
		WorkspaceID: updatedDst.WorkspaceID,
		Segment:     &dstCopy,
	})
	if mergeMsg.ID != "" {
		e.broadcast(model.Event{
			Kind:        model.EventMessageAdded,
			Timestamp:   e.now().UTC(),
			BranchRef:   updatedBr.Ref,
			SegmentID:   updatedDst.SegmentID,
			WorkspaceID: updatedDst.WorkspaceID,
			Message:     &mergeMsg,
		})
	}

	return model.SegmentMergeResponse{
		Source:       updatedSrc,
		Target:       updatedDst,
		Branch:       updatedBr,
		MergeMessage: mergeMsg,
	}, nil
}

func segmentOnBranchHead(br model.BranchRefState, node model.SegmentNode) bool {
	return br.Ref != "" && br.HeadSegmentID == node.SegmentID
}

func segmentControlVersion(br model.BranchRefState, node model.SegmentNode) int64 {
	if segmentOnBranchHead(br, node) {
		v := br.EffectiveControlVersion()
		if nv := node.EffectiveControlVersion(); nv > v {
			return nv
		}
		return v
	}
	return node.EffectiveControlVersion()
}

func segmentTakenOverState(br model.BranchRefState, node model.SegmentNode) (bool, string) {
	if segmentOnBranchHead(br, node) {
		by := br.TakenOverBy
		if by == "" {
			by = node.TakenOverBy
		}
		return br.TakenOver || node.TakenOver, by
	}
	return node.TakenOver, node.TakenOverBy
}

func segmentController(br model.BranchRefState, node model.SegmentNode) string {
	if segmentOnBranchHead(br, node) && strings.TrimSpace(br.Controller) != "" {
		return br.Controller
	}
	return node.Controller
}

// callerCanMutateSegment enforces strict workspace, role, and lineage boundaries on
// mutating segment actions so a project-restricted branch or task segment can never
// mutate unbound main or unrelated projects (D133, D159, V2-69).
func (e *Engine) callerCanMutateSegment(caller model.CallerIdentity, node model.SegmentNode, br model.BranchRefState) *ActionExecError {
	switch caller.Kind {
	case model.CallerOwnerClient, model.CallerLocalCLI:
		return nil
	case model.CallerSegmentAttempt:
		if node.Role == model.SegmentRoleDream || br.ReadOnly {
			return &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "dream_readonly",
				Message: "segment callers cannot mutate read-only dream segments",
			}
		}
		if node.SegmentID == caller.SegmentID {
			return nil
		}
		if caller.Scope.IsProjectRestricted() && !caller.Scope.AllowsProject(node.WorkspaceID) {
			return &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "workspace_out_of_scope",
				Message: fmt.Sprintf("segment %q (workspace=%q) is outside caller allowed projects %v", node.SegmentID, node.WorkspaceID, caller.Scope.AllowedProjects),
			}
		}
		switch caller.Scope.Role {
		case model.SegmentRoleMain:
			if e.isCallerActiveForegroundHead(caller.SegmentID) || e.isActiveForkAncestor(caller.SegmentID, node.SegmentID) {
				return nil
			}
			return &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "segment_out_of_scope",
				Message: fmt.Sprintf("demoted background main segment %q cannot mutate post-demotion segment %q", caller.SegmentID, node.SegmentID),
			}
		case model.SegmentRoleBranch:
			if node.Role == model.SegmentRoleMain {
				return &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "segment_out_of_scope",
					Message: "project branch segment cannot mutate main segment directly",
				}
			}
			if e.isCallerActiveForegroundHead(caller.SegmentID) || e.isActiveForkAncestor(caller.SegmentID, node.SegmentID) {
				return nil
			}
			return &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "segment_out_of_scope",
				Message: fmt.Sprintf("demoted background branch segment %q cannot mutate post-demotion segment %q", caller.SegmentID, node.SegmentID),
			}
		case model.SegmentRoleTask:
			if node.SegmentID == caller.SegmentID {
				return nil
			}
			if caller.Scope.AllowFork && e.isActiveForkAncestor(caller.SegmentID, node.SegmentID) {
				return nil
			}
			return &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "segment_out_of_scope",
				Message: fmt.Sprintf("task segment %q cannot mutate segment %q", caller.SegmentID, node.SegmentID),
			}
		default:
			return &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "segment_out_of_scope",
				Message: fmt.Sprintf("%s segment cannot mutate segment %q", caller.Scope.Role, node.SegmentID),
			}
		}
	default:
		if !e.callerAllowsWorkspace(caller, node.WorkspaceID) {
			return &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "workspace_out_of_scope",
				Message: "segment workspace is outside caller scope",
			}
		}
		return nil
	}
}

func (e *Engine) revokeTaskSegmentCredentials(taskID string) {
	tid := strings.TrimSpace(taskID)
	if tid == "" || e.store == nil || e.auth == nil {
		return
	}
	segs, err := e.store.ListSegmentNodes()
	if err != nil {
		return
	}
	for _, seg := range segs {
		if seg.TaskID == tid && seg.Role == model.SegmentRoleTask {
			e.auth.SealSegment(seg.SegmentID)
			_ = e.closeSegmentSlot(seg.SegmentID)
		}
	}
}

// --- Scope & Lineage Helpers ---

func (e *Engine) callerCanReadSegment(caller model.CallerIdentity, seg model.SegmentNode, mainSealedSet map[string]bool) bool {
	switch caller.Kind {
	case model.CallerOwnerClient, model.CallerLocalCLI:
		return true
	case model.CallerSegmentAttempt:
		switch caller.Scope.Role {
		case model.SegmentRoleMain:
			if caller.Scope.IsProjectRestricted() && !caller.Scope.AllowsProject(seg.WorkspaceID) {
				return false
			}
			return true
		case model.SegmentRoleBranch:
			if seg.SegmentID == caller.SegmentID {
				return true
			}
			if caller.Scope.IsProjectRestricted() && !caller.Scope.AllowsProject(seg.WorkspaceID) {
				return false
			}
			return true
		case model.SegmentRoleTask:
			if seg.SegmentID == caller.SegmentID {
				return true
			}
			// Project-restricted task segments must NEVER read unbound main or unrelated projects (V2-48, V2-69).
			if caller.Scope.IsProjectRestricted() && !caller.Scope.AllowsProject(seg.WorkspaceID) {
				return false
			}
			return e.isSegmentAncestor(seg.SegmentID, caller.SegmentID)
		case model.SegmentRoleDream:
			// Dream segments may ONLY read sealed segments reachable from main (D162, V2-60).
			if seg.Status != model.SegmentStatusSealed {
				return false
			}
			return mainSealedSet[seg.SegmentID]
		default:
			return false
		}
	default:
		// Workspace-restricted AppView/ReflexRule callers cannot read unbound main or other workspaces.
		return e.callerAllowsWorkspace(caller, seg.WorkspaceID)
	}
}

func (e *Engine) isCallerActiveForegroundHead(segmentID string) bool {
	if strings.TrimSpace(segmentID) == "" || e.store == nil {
		return false
	}
	callerNode, ok, err := e.store.GetSegmentNode(segmentID)
	if err != nil || !ok || callerNode.Background {
		return false
	}
	callerBr, hasBr, bErr := e.store.GetBranch(callerNode.Ref)
	if bErr != nil || !hasBr {
		return false
	}
	return callerBr.HeadSegmentID == segmentID
}

func (e *Engine) isActiveForkAncestor(possibleAncestorID, descendantID string) bool {
	if possibleAncestorID == "" || descendantID == "" || e.store == nil {
		return false
	}
	visited := make(map[string]bool)
	cur := descendantID
	for cur != "" && !visited[cur] {
		visited[cur] = true
		node, ok, err := e.store.GetSegmentNode(cur)
		if err != nil || !ok {
			return false
		}
		if node.ForkTrigger != model.ForkTriggerActive {
			return false
		}
		if node.ParentSegmentID == possibleAncestorID {
			return true
		}
		cur = node.ParentSegmentID
	}
	return false
}

func (e *Engine) callerCanSteerTarget(caller model.CallerIdentity, target model.SegmentNode, targetBr model.BranchRefState) bool {
	if caller.Kind != model.CallerSegmentAttempt {
		return true
	}
	if caller.SegmentID == "" || caller.SegmentID == target.SegmentID {
		return false
	}
	targetIsActiveHead := targetBr.HeadSegmentID == target.SegmentID && !target.Background
	// Cannot steer main's active foreground head from any segment attempt.
	if targetBr.Ref == "main" && targetIsActiveHead {
		return false
	}
	callerIsActiveHead := e.isCallerActiveForegroundHead(caller.SegmentID)
	// Any other active foreground branch head can only be steered by an active parent head in active-fork lineage.
	if targetIsActiveHead {
		return callerIsActiveHead && e.isActiveForkAncestor(caller.SegmentID, target.SegmentID)
	}
	// Allowed if caller's segment is an active-fork ancestor of target.
	if e.isActiveForkAncestor(caller.SegmentID, target.SegmentID) {
		return true
	}
	// Allowed if caller is the ACTIVE foreground head of its branch and target is a
	// passive-demoted background segment (or task segment when caller is active main head) (D164).
	if callerIsActiveHead {
		if callerNode, ok, err := e.store.GetSegmentNode(caller.SegmentID); err == nil && ok {
			if callerBr, hasBr, bErr := e.store.GetBranch(callerNode.Ref); bErr == nil && hasBr {
				if slices.Contains(callerBr.BackgroundSegments, target.SegmentID) {
					return true
				}
				if callerNode.Role == model.SegmentRoleMain && (target.Background || target.Role == model.SegmentRoleTask) {
					return true
				}
			}
		}
	}
	return false
}

func (e *Engine) isSegmentAncestor(possibleAncestorID, descendantID string) bool {
	if possibleAncestorID == "" || descendantID == "" {
		return false
	}
	visited := make(map[string]bool)
	cur := descendantID
	for cur != "" && !visited[cur] {
		visited[cur] = true
		node, ok, err := e.store.GetSegmentNode(cur)
		if err != nil || !ok {
			return false
		}
		if node.ParentSegmentID == possibleAncestorID {
			return true
		}
		cur = node.ParentSegmentID
	}
	return false
}

func buildSegmentTree(segments []model.SegmentNode) []model.SegmentTreeNode {
	byID := make(map[string]model.SegmentNode, len(segments))
	childrenByParent := make(map[string][]model.SegmentNode)
	for _, s := range segments {
		byID[s.SegmentID] = s
	}
	var roots []model.SegmentNode
	for _, s := range segments {
		if s.ParentSegmentID != "" {
			if _, ok := byID[s.ParentSegmentID]; ok {
				childrenByParent[s.ParentSegmentID] = append(childrenByParent[s.ParentSegmentID], s)
				continue
			}
		}
		roots = append(roots, s)
	}

	var build func(n model.SegmentNode, seen map[string]bool) model.SegmentTreeNode
	build = func(n model.SegmentNode, seen map[string]bool) model.SegmentTreeNode {
		tn := model.SegmentTreeNode{
			SegmentID:       n.SegmentID,
			Ref:             n.Ref,
			FullRef:         n.FullRef,
			Role:            n.Role,
			Status:          n.Status,
			ForkTrigger:     n.ForkTrigger,
			ParentSegmentID: n.ParentSegmentID,
			ForkFromMsgID:   n.ForkFromMsgID,
			MergedSegments:  slices.Clone(n.MergedSegments),
			MergedInto:      n.MergedInto,
			Controller:      n.Controller,
			ControlVersion:  n.EffectiveControlVersion(),
			TakenOver:       n.TakenOver,
			Background:      n.Background,
			PendingSteers:   n.PendingSteers,
		}
		seen[n.SegmentID] = true
		for _, ch := range childrenByParent[n.SegmentID] {
			if !seen[ch.SegmentID] {
				tn.Children = append(tn.Children, build(ch, seen))
			}
		}
		return tn
	}

	out := make([]model.SegmentTreeNode, 0, len(roots))
	for _, r := range roots {
		out = append(out, build(r, make(map[string]bool)))
	}
	return out
}

// --- HTTP IPC Routes for P2-07 Segment DAG ---

func (e *Engine) registerSegmentRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/segments", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionSegmentList, "", nil, http.StatusOK, true)
	}))
	mux.HandleFunc("GET /v1/segments/tree", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionSegmentTree, "", nil, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/segments/fork", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, false)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionSegmentFork, "", raw, http.StatusCreated, true)
	}))
	mux.HandleFunc("GET /v1/segments/{id}", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionSegmentRead, r.PathValue("id"), nil, http.StatusOK, true)
	}))
	mux.HandleFunc("GET /v1/history/segment/{id}", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		e.invokeHTTPAction(w, r, caller, model.ActionSegmentRead, r.PathValue("id"), nil, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/segments/{id}/messages", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionSegmentMessage, r.PathValue("id"), raw, http.StatusCreated, true)
	}))
	mux.HandleFunc("POST /v1/segments/{id}/steer", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, true)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionSegmentSteer, r.PathValue("id"), raw, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/segments/{id}/takeover", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, false)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionSegmentTakeover, r.PathValue("id"), raw, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/segments/{id}/release", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, false)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionSegmentRelease, r.PathValue("id"), raw, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/segments/{id}/pause", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, false)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionSegmentPause, r.PathValue("id"), raw, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/segments/{id}/resume", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, false)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionSegmentResume, r.PathValue("id"), raw, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/segments/{id}/cancel", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, false)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionSegmentCancel, r.PathValue("id"), raw, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/segments/{id}/seal", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, false)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionSegmentSeal, r.PathValue("id"), raw, http.StatusOK, true)
	}))
	mux.HandleFunc("POST /v1/segments/{id}/merge", e.withCallerAuth(func(w http.ResponseWriter, r *http.Request, caller model.CallerIdentity) {
		raw, err := readRawIPCBody(r, false)
		if err != nil {
			writeIPCError(w, err.Status, err.Code, err.Message)
			return
		}
		e.invokeHTTPAction(w, r, caller, model.ActionSegmentMerge, r.PathValue("id"), raw, http.StatusOK, true)
	}))
}
