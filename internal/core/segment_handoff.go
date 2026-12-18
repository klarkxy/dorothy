package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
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
//   - If the segment has a live warm ACP session, TurnCount > 0, and its model is still
//     permitted by P2-08 policy (not revoked / not quota-exhausted), calls the warm session
//     ONCE with persona.BuildHandoffPrompt() and seals with source "model-cached".
//   - Otherwise (cold/offline/revoked/quota-exhausted/error), makes ZERO model calls and
//     synthesizes a strictly evidence-backed "core-checkpoint" handoff from disk & checkpoints.
func (e *Engine) SealSegmentWithHandoff(
	ctx context.Context,
	caller model.CallerIdentity,
	segID string,
	reason string,
	forceCheckpoint bool,
) (model.SegmentNode, *ActionExecError) {
	node, br, err := e.store.ResolveSegmentOrRef(segID)
	if err != nil {
		return model.SegmentNode{}, translateStorageError(err)
	}
	if mutErr := e.callerCanMutateSegment(caller, node, br); mutErr != nil {
		return model.SegmentNode{}, mutErr
	}
	if node.IsTerminal() {
		return model.SegmentNode{}, &ActionExecError{Status: http.StatusConflict, Code: "segment_sealed", Message: "segment is already sealed or cancelled"}
	}

	handoffSource := "core-checkpoint"
	summary := ""

	if !forceCheckpoint && !e.standalone && node.TurnCount > 0 {
		e.slotsMu.RLock()
		slot := e.slots[node.SegmentID]
		e.slotsMu.RUnlock()

		var liveClient acpclient.SessionRunner
		var liveSessID string
		if slot != nil {
			slot.stateMu.RLock()
			if slot.acpClient != nil && slot.acpClient.Alive() && strings.TrimSpace(slot.acpSessionID) != "" {
				liveClient = slot.acpClient
				liveSessID = slot.acpSessionID
			}
			slot.stateMu.RUnlock()
		}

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
					handoffSource = "model-cached"
					summary = strings.TrimSpace(buf.String())
				}
			}
		}
	}

	if summary == "" {
		handoffSource = "core-checkpoint"
		summary = e.BuildEvidenceCheckpointSummary(node, reason)
	}

	return e.SealSegment(caller, model.SegmentSealRequest{
		SegmentID:     node.SegmentID,
		HandoffSource: handoffSource,
		Summary:       summary,
	})
}

// ForkSegmentLossless implements D160/D163/V2-64/V2-65 lossless segment forking:
//   - Never injects internal summary prompts into the active parent segment.
//   - Validates target (harness, model) via P2-08 policy before starting any ACP session.
//   - Same-harness + same-model: tries native ACP session/fork ONLY when parent runner
//     advertises Capabilities().CanFork, falling back to NewSession + static prefix replay
//     with recent Summary Spine and parent S1[1..k] raw messages.
//   - Cross-harness or cross-model: starts an isolated target runner + NewSession and builds
//     a 3-tense wakeup prompt carrying the D165 Summary Spine + parent verbatim messages +
//     fork-brief + anchor_master_msg within the child's strictly narrowed Scope.
//   - Guarantees concurrent active segments NEVER share an ACPSessionID.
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

	cfg := e.getConfig()
	parentHarness := firstNonEmptyHarness(parentNode.ActualHarness, parentNode.Harness, cfg.Harness.Kind)
	parentModel := firstNonEmptyString(parentNode.ActualModel, parentNode.Model, cfg.Harness.Model)
	targetHarness := firstNonEmptyHarness(req.Harness, parentHarness)
	targetModel := firstNonEmptyString(strings.TrimSpace(req.Model), parentModel)
	sameCombo := targetHarness == parentHarness && targetModel == parentModel

	// Enforce P2-08 model policy BEFORE forking or touching any ACP process!
	purpose := model.CallPurposeAutonomousFork
	if caller.Kind == model.CallerOwnerClient || caller.Kind == model.CallerLocalCLI {
		purpose = model.CallPurposeExplicitOneShotFork
	}
	policyDec := e.EvaluateModelInvocation(string(targetHarness), targetModel, purpose, nil, "", strings.TrimSpace(req.TaskID), nil)
	if !policyDec.Allowed {
		return LosslessForkResult{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "model_policy_blocked",
			Message: policyDec.Reason,
		}
	}

	forkResp, grant, execErr := e.ForkSegmentWithGrant(ctx, caller, req)
	if execErr != nil {
		return LosslessForkResult{}, execErr
	}
	childNode := forkResp.Segment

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

	// Path A: Same-harness + same-model -> try native ACP session/fork ONLY if CanFork is true.
	if sameCombo {
		e.slotsMu.RLock()
		parentSlot := e.slots[parentNode.SegmentID]
		e.slotsMu.RUnlock()

		var parentClient acpclient.SessionRunner
		var parentSessID string
		if parentSlot != nil {
			parentSlot.stateMu.RLock()
			if parentSlot.acpClient != nil && parentSlot.acpClient.Alive() && parentSlot.acpSessionID != "" {
				parentClient = parentSlot.acpClient
				parentSessID = parentSlot.acpSessionID
			}
			parentSlot.stateMu.RUnlock()
		}

		if parentClient != nil && parentClient.Capabilities().CanFork {
			if forker, ok := parentClient.(acpclient.SessionForker); ok {
				forkedSessID, fErr := forker.ForkSession(ctx, parentSessID, cwd, targetModel, harnessCfg.Effort)
				if fErr == nil && strings.TrimSpace(forkedSessID) != "" && forkedSessID != parentSessID {
					childSlot := e.getOrCreateSlot(childNode.SegmentID)
					childSlot.stateMu.Lock()
					childSlot.acpClient = parentClient
					childSlot.sharedClient = true
					childSlot.acpSessionID = forkedSessID
					childSlot.attemptID = grant.AttemptID
					childSlot.attemptToken = grant.Token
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
		}
	}

	// Path B (same-combo without native fork -> prefix replay) or Path C (cross-harness/cross-model -> 3-tense wakeup):
	// Spawn an isolated SessionRunner + NewSession so concurrent active segments NEVER share ACPSessionID.
	ipc := e.IPCInfo()
	newClient := e.newACPClient()
	if sErr := newClient.Start(ctx, acpclient.StartOptions{
		CWD:            cwd,
		Config:         harnessCfg,
		CustomAgents:   cfg.CustomAgents,
		DoroAddr:       ipc.Addr,
		DoroToken:      grant.Token,
		DoroBinDir:     e.doroBinDir,
		DoroRestricted: true,
	}); sErr != nil {
		_ = newClient.Close()
		return LosslessForkResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "driver_unavailable", Message: sErr.Error()}
	}

	newSessID, nErr := newClient.NewSession(ctx, cwd, targetModel, harnessCfg.Effort)
	if nErr != nil {
		_ = newClient.Close()
		return LosslessForkResult{}, &ActionExecError{Status: http.StatusBadGateway, Code: "session_start_failed", Message: nErr.Error()}
	}
	if parentNode.ACPSessionID != "" && newSessID == parentNode.ACPSessionID {
		_ = newClient.Close()
		return LosslessForkResult{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "session_id_collision", Message: "forked segment must not share parent ACPSessionID"}
	}

	childSlot := e.getOrCreateSlot(childNode.SegmentID)
	childSlot.stateMu.Lock()
	childSlot.acpClient = newClient
	childSlot.acpSessionID = newSessID
	childSlot.attemptID = grant.AttemptID
	childSlot.attemptToken = grant.Token
	childSlot.stateMu.Unlock()

	if saved, sErr := e.store.SetSegmentACPSessionAtomic(childNode.SegmentID, newSessID); sErr == nil {
		forkResp.Segment = saved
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

// RestoreOrFallbackSegmentSession implements V2-64 process-reclaim recovery for an unsealed segment:
//   - Only calls RestoreSession when the started driver advertises CanResume or CanLoad
//     (never calling undeclared capabilities!).
//   - If restore succeeds, rebinds the live slot to the original segment ID.
//   - If neither capability is declared or restore fails, verifies pending write intents,
//     seals the old segment with a core-checkpoint handoff (0 model summary calls), and
//     creates a fresh rotated successor segment carrying the checkpoint handoff.
func (e *Engine) RestoreOrFallbackSegmentSession(ctx context.Context, segID string) (RestoreOutcome, error) {
	if e.standalone {
		return RestoreOutcome{}, ErrStandaloneInference
	}
	node, br, err := e.store.ResolveSegmentOrRef(segID)
	if err != nil {
		return RestoreOutcome{}, err
	}
	if node.IsTerminal() {
		return RestoreOutcome{}, storage.ErrSegmentSealed
	}

	cfg := e.getConfig()
	cwd := firstNonEmptyString(node.WorkspaceDir, cfg.WorkspaceDir)
	harnessCfg := cfg.Harness
	if node.Harness != "" {
		harnessCfg.Kind = node.Harness
	}
	if node.Model != "" {
		harnessCfg.Model = node.Model
	}

	ipc := e.IPCInfo()
	var token string
	if e.auth != nil {
		if grant, gErr := e.auth.IssueSegmentAttempt(node.SegmentID, "", node.Scope); gErr == nil {
			token = grant.Token
		}
	}

	client := e.newACPClient()
	if err := client.Start(ctx, acpclient.StartOptions{
		CWD:            cwd,
		Config:         harnessCfg,
		CustomAgents:   cfg.CustomAgents,
		DoroAddr:       ipc.Addr,
		DoroToken:      token,
		DoroBinDir:     e.doroBinDir,
		DoroRestricted: true,
	}); err != nil {
		_ = client.Close()
		return RestoreOutcome{}, err
	}

	caps := client.Capabilities()
	outcome := RestoreOutcome{SegmentID: node.SegmentID}

	// Only invoke RestoreSession when the driver explicitly advertises CanResume or CanLoad (V2-64).
	if strings.TrimSpace(node.ACPSessionID) != "" && (caps.CanResume || caps.CanLoad) {
		outcome.RestoreAttemptCalls = 1
		method, rErr := client.RestoreSession(ctx, node.ACPSessionID, cwd, harnessCfg.Model, harnessCfg.Effort)
		if rErr == nil {
			slot := e.getOrCreateSlot(node.SegmentID)
			slot.stateMu.Lock()
			slot.acpClient = client
			slot.acpSessionID = node.ACPSessionID
			slot.stateMu.Unlock()
			outcome.Restored = true
			outcome.Method = method
			outcome.NewSegmentID = node.SegmentID
			outcome.NewACPSessionID = node.ACPSessionID
			return outcome, nil
		}
	}

	// Fallback: inspect pending write intents, seal old segment via core-checkpoint (0 model calls),
	// and open a fresh rotated successor segment on the same branch ref.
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
	if sErr != nil {
		_ = client.Close()
		return outcome, sErr
	}
	if e.segDocs != nil {
		_, _ = e.segDocs.WriteSegmentHandoffAndSeal(sealedOld, handoff)
	}
	if e.auth != nil {
		e.auth.SealSegment(sealedOld.SegmentID)
	}

	newSessID, nErr := client.NewSession(ctx, cwd, harnessCfg.Model, harnessCfg.Effort)
	if nErr != nil {
		_ = client.Close()
		return outcome, nErr
	}

	newNode, _, fErr := e.store.CreateForkSegment(model.SegmentNode{
		Ref:               br.Ref,
		Role:              node.Role,
		Status:            model.SegmentStatusActive,
		ForkTrigger:       model.ForkTriggerRotate,
		ParentSegmentID:   sealedOld.SegmentID,
		AnchorMasterMsgID: node.AnchorMasterMsgID,
		Harness:           harnessCfg.Kind,
		Model:             harnessCfg.Model,
		ACPSessionID:      newSessID,
		WorkspaceID:       node.WorkspaceID,
		WorkspaceDir:      cwd,
		TaskID:            node.TaskID,
		Controller:        br.Controller,
		Scope:             node.Scope,
		AgreementVersion:  e.store.AgreementVersion(),
	}, br.Ref, true)
	if fErr != nil {
		_ = client.Close()
		return outcome, fErr
	}
	if e.segDocs != nil {
		if path, docErr := e.segDocs.EnsureSegmentFile(newNode); docErr == nil && path != "" {
			newNode.MarkdownPath = path
			_, _ = e.store.SaveSegmentNode(newNode)
		}
	}

	newSlot := e.getOrCreateSlot(newNode.SegmentID)
	newSlot.stateMu.Lock()
	newSlot.acpClient = client
	newSlot.acpSessionID = newSessID
	newSlot.stateMu.Unlock()

	outcome.Restored = false
	outcome.Method = "checkpoint_rotate"
	outcome.SealedOldSegmentID = sealedOld.SegmentID
	outcome.NewSegmentID = newNode.SegmentID
	outcome.NewACPSessionID = newSessID
	return outcome, nil
}

// MergeSegmentDynamic implements D161 & D164 dual-track dynamic merging into the
// latest active head of targetRef (default refs/heads/main), recording durable merge
// write intents so interruptions/crashes recover cleanly without double-merge (V2-66, V2-68):
//   - Track 1 (hot_merge): target head is under soft watermark and !ForceRotate -> appends
//     SpeakerMerge record to current target head preserving its warm prefix cache.
//   - Track 2 (rotate_merge): target head is at/over watermark or ForceRotate -> seals old
//     target head (warm-cached or core-checkpoint) and atomically creates a multi-parent
//     join head referencing ParentSegmentID=oldHead and MergedSegments=[srcSegID].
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
		rec, iErr := e.store.BeginWriteIntent(model.WriteIntentRecord{
			SegmentID: srcNode.SegmentID,
			AttemptID: caller.SourceLabel(),
			OpID:      "merge:" + srcNode.SegmentID + "->" + targetRef,
			TargetID:  srcNode.SegmentID,
			Action:    "segment_merge",
			Status:    model.WorkIntentPendingDispatch,
		})
		if iErr == nil {
			intentKey = rec.Key
			_ = e.store.MarkWriteIntentDispatched(intentKey)
		} else if errors.Is(iErr, storage.ErrIntentAlreadyConfirmed) {
			return model.SegmentMergeResponse{}, &ActionExecError{
				Status:  http.StatusConflict,
				Code:    "control_conflict",
				Message: fmt.Sprintf("segment %q merge was already confirmed", srcNode.SegmentID),
			}
		}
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
	isMaster := caller.Kind == model.CallerOwnerClient || (!e.standalone && caller.Kind == model.CallerLocalCLI)
	oldTargetSummary := e.BuildEvidenceCheckpointSummary(dstNode, "rotate_merge")
	oldTargetHandoff := model.SegmentHandoff{
		SegmentID:        dstNode.SegmentID,
		Source:           "core-checkpoint",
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
		req.ExpectedVersion,
		isMaster,
	)
	if rErr != nil {
		if intentKey != "" {
			_ = e.store.CancelWriteIntent(intentKey, rErr.Error())
		}
		return model.SegmentMergeResponse{}, translateStorageError(rErr)
	}

	// Seal old target Markdown footer & write new join segment Markdown file on disk.
	if e.segDocs != nil {
		_, _ = e.segDocs.WriteSegmentHandoffAndSeal(sealedOld, oldTargetHandoff)
		if path, docErr := e.segDocs.EnsureSegmentFile(newJoin); docErr == nil && path != "" {
			newJoin.MarkdownPath = path
			if saved, sErr := e.store.SaveSegmentNode(newJoin); sErr == nil {
				newJoin = saved
			}
		}
	}

	// Revoke old sealed target's attempt credentials and release source's worktree leases.
	if e.auth != nil {
		e.auth.SealSegment(sealedOld.SegmentID)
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
// so each branch ref points to a single valid head segment (V2-09, V2-68).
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
			if strings.TrimSpace(node.MergedInto) != "" {
				_ = e.store.ConfirmWriteIntent(rec.Key, node.MergedInto)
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
