package core

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/persona"
	"dorothy/internal/storage"
)

const (
	handoffTimeout            = 45 * time.Second
	cancelCallTimeout         = 5 * time.Second
	maxSummaryLength          = 160
	wakeupCognitionCap        = 30
	turnDebounceRuneThreshold = 256
)

// needsRotationBeforeDelivery evaluates P2-09/D160 pre-delivery rotation conditions:
// initial session, explicit NeedsRotation flag, harness/model mismatch, hard budget
// overflow for incoming text, soft token watermark, turn limit, or idle+min-tokens expiry.
// Calendar day rollover and cache state never force rotation on their own (V2-62, V2-63).
func needsRotationBeforeDelivery(seg model.SegmentState, cfg model.AppConfig, now time.Time) (bool, string) {
	dec := EvaluateSegmentRotation(RotationEvalInput{
		Seg: seg,
		Cfg: cfg,
		Now: now,
	})
	return dec.ShouldRotate, dec.Reason
}

func needsRotationBeforeDeliveryWithInput(seg model.SegmentState, cfg model.AppConfig, now time.Time, incomingTokens int) (bool, string) {
	dec := EvaluateSegmentRotation(RotationEvalInput{
		Seg:            seg,
		Cfg:            cfg,
		Now:            now,
		IncomingTokens: incomingTokens,
	})
	return dec.ShouldRotate, dec.Reason
}

// deliverTurn executes a single master message or proactive reminder turn on
// the hidden continuous ACP session, rotating or restoring per D39/D40.
func (e *Engine) deliverTurn(ctx context.Context, triggerKind, msgID, text string, queueSeq uint64, attempts int) error {
	if queueSeq != 0 && e.isQueueItemCancelled(queueSeq) {
		return errQueueItemCancelled
	}

	// P3-02 (D146, D163, V3-02):
	//  - Foreground master turns acquire the reserved foreground slot (AllowQueue: true),
	//    then lock e.acpMu so single-slot harness backpressure and cancellation stay observable.
	//  - Non-master inference follow-ups (e.g. NeedsInference=true reminders) lock e.acpMu
	//    FIRST and perform a non-blocking TurnSlotBackground acquisition (AllowQueue: false),
	//    so they NEVER hold a background slot idle while blocked on e.acpMu AND NEVER hold
	//    e.acpMu while waiting for a saturated background slot (requeueing cleanly until a
	//    background slot frees up).
	preCfg := e.getConfig()
	preSegID := ""
	if e.store != nil {
		if br, ok, bErr := e.store.GetBranch("main"); bErr == nil && ok && strings.TrimSpace(br.HeadSegmentID) != "" {
			preSegID = strings.TrimSpace(br.HeadSegmentID)
		}
	}
	if preSegID == "" {
		preSegID = e.currentSegmentID()
	}
	queueID := ""
	if queueSeq != 0 {
		queueID = fmt.Sprintf("queue:%d", queueSeq)
	}

	var turnLease *TurnLease
	acpLocked := false
	unlockACP := func() {
		if acpLocked {
			acpLocked = false
			e.acpMu.Unlock()
		}
	}
	if triggerKind == "master" {
		lease, leaseErr := e.Concurrency().AcquireTurnSlot(ctx, TurnAcquireRequest{
			QueueID:          queueID,
			RefID:            strings.TrimSpace(msgID),
			SegmentID:        preSegID,
			BranchRef:        "main",
			Harness:          preCfg.Harness.Kind,
			SlotClass:        TurnSlotForeground,
			WakeupRole:       model.WakeupRoleMaster,
			EventSource:      "master",
			Priority:         PriorityUrgent,
			AllowQueue:       true,
			FollowBranchHead: true,
			OnQueued: func(_ QueuedTurnInfo) {
				e.emitStatusChanged()
			},
		})
		if leaseErr != nil {
			if errors.Is(leaseErr, ErrTurnQueueCancelled) {
				return errQueueItemCancelled
			}
			return leaseErr
		}
		turnLease = lease
		if onDemoted := turnDemotedNotifyFromContext(ctx); onDemoted != nil {
			turnLease.SetOnDemoted(onDemoted)
		}
		e.acpMu.Lock()
		acpLocked = true
	} else {
		e.acpMu.Lock()
		acpLocked = true

		if queueSeq != 0 && e.isQueueItemCancelled(queueSeq) {
			unlockACP()
			return errQueueItemCancelled
		}
		lease, leaseErr := e.Concurrency().AcquireTurnSlot(ctx, TurnAcquireRequest{
			QueueID:     queueID,
			RefID:       strings.TrimSpace(msgID),
			SegmentID:   preSegID,
			BranchRef:   "main",
			Harness:     preCfg.Harness.Kind,
			SlotClass:   TurnSlotBackground,
			WakeupRole:  model.WakeupRoleNonHuman,
			EventSource: firstNonEmptyString(triggerKind, "reminder"),
			Priority:    PriorityNormal,
			AllowQueue:  false,
		})
		if leaseErr != nil {
			unlockACP()
			var capErr *CapacityQueuedError
			if errors.As(leaseErr, &capErr) {
				return errBackgroundSlotDeferred
			}
			if errors.Is(leaseErr, ErrTurnQueueCancelled) {
				return errQueueItemCancelled
			}
			return leaseErr
		}
		turnLease = lease
	}
	leaseReleaseReason := ReleaseReasonError
	defer func() {
		wasDemoted := turnLease.DemotedFromForeground()
		turnLease.Release(leaseReleaseReason)
		if wasDemoted {
			e.EnforceIdleResidentLimit()
		}
	}()
	defer unlockACP()
	turnStartTime := e.now()
	var fgFirstRespRecorded bool

	if queueSeq != 0 && e.isQueueItemCancelled(queueSeq) {
		leaseReleaseReason = ReleaseReasonCancelled
		return errQueueItemCancelled
	}

	turnToken := e.beginMainTurnBusy()
	defer e.endMainTurnBusy(turnToken)

	turnEpoch := e.driverEpoch.Load()
	cfg := e.getConfig()
	seg, err := e.store.GetSegmentState()
	if err != nil {
		e.emitError(fmt.Sprintf("load segment state: %v", err))
		return err
	}
	if seg.SegmentID != "" {
		turnLease.SetSegmentID(seg.SegmentID)
	}

	now := e.now()

	// P2-08 (V2-57, V2-58, V2-59): Pre-dispatch policy check BEFORE starting/reusing any driver.
	// Main segment NEVER auto-switches harness or model without owner approval (V2-51).
	purpose := model.CallPurposeMainChat
	if triggerKind == "reminder" {
		purpose = model.CallPurposeReminder
	}
	preDec := e.EvaluateModelInvocation(string(cfg.Harness.Kind), cfg.Harness.Model, purpose, nil, seg.SegmentID, "", nil)
	if !preDec.Allowed {
		if purpose == model.CallPurposeReminder {
			return fmt.Errorf("%w: %s", ErrModelPolicyBlocked, preDec.Reason)
		}
		_, _ = e.updateSegmentState(func(st *model.SegmentState) {
			if st.DriverEpoch > turnEpoch {
				return
			}
			st.RequestedHarness = cfg.Harness.Kind
			st.RequestedModel = cfg.Harness.Model
			st.RequestedEffort = cfg.Harness.Effort
			st.ModelVerificationStatus = model.VerifyStatusPolicyBlocked
			st.ModelVerificationReason = preDec.Reason
			st.WaitingReason = preDec.Reason
		})
		e.emitError(preDec.Reason)
		return fmt.Errorf("%w: %s", ErrModelPolicyBlocked, preDec.Reason)
	}

	incomingTokens := persona.EstimateTokens(text)
	shouldRotate, reason := needsRotationBeforeDeliveryWithInput(seg, cfg, now, incomingTokens)
	isFreshSegment := false

	// Branch 1: Attempt to reuse or D39-restore the existing ACP session.
	if !shouldRotate && strings.TrimSpace(seg.ACPSessionID) != "" {
		if e.acpClient == nil || !e.acpClient.Alive() {
			client, startErr := e.startACPClientLocked(ctx, cfg, seg.SegmentID, turnEpoch)
			if startErr != nil {
				avail, availReason := ClassifyDriverError(startErr)
				e.RecordHarnessAvailability(string(cfg.Harness.Kind), avail, availReason)
				e.emitError(fmt.Sprintf("start agent: %v", startErr))
				if avail == model.AvailabilityQuotaExhausted {
					waitMsg := fmt.Sprintf("harness %q quota exhausted (%s); main retains original selection without auto-switching (available: %v)",
						cfg.Harness.Kind, availReason, e.OtherAvailableHarnesses(string(cfg.Harness.Kind)))
					_, _ = e.updateSegmentState(func(st *model.SegmentState) {
						st.WaitingReason = waitMsg
					})
					return fmt.Errorf("%w: %v", ErrQuotaExhausted, startErr)
				}
				if !errors.Is(startErr, ErrStandaloneInference) {
					return fmt.Errorf("%w: %v", ErrDriverUnavailable, startErr)
				}
				return startErr
			}
			// V2-64: Only call RestoreSession if the driver advertises CanResume or CanLoad.
			caps := client.Capabilities()
			var restoreErr error
			if !caps.CanResume && !caps.CanLoad {
				restoreErr = acpclient.ErrRestoreUnsupported
			} else {
				_, restoreErr = client.RestoreSession(ctx, seg.ACPSessionID, cfg.WorkspaceDir, cfg.Harness.Model, cfg.Harness.Effort)
			}
			if e.driverEpoch.Load() != turnEpoch {
				if seg.SegmentID != "" && e.auth != nil {
					e.auth.RevokeAttempt(seg.SegmentID, "")
				}
				_ = e.closeACPClientLocked()
				return errStaleBeforeDispatch
			}
			if restoreErr != nil {
				// Restore failed: revoke the attempt minted for prevSegID, persist NeedsRotation
				// so transient rotation failures never re-enter restore on a dead session, and rotate.
				if seg.SegmentID != "" && e.auth != nil {
					e.auth.RevokeAttempt(seg.SegmentID, "")
				}
				_ = e.closeACPClientLocked()
				if updated, uErr := e.updateSegmentState(func(st *model.SegmentState) {
					if st.DriverEpoch > turnEpoch {
						return
					}
					st.ACPSessionID = ""
					st.NeedsRotation = true
					st.RotationReason = "restore_failed"
				}); uErr == nil {
					seg = updated
				}
				shouldRotate = true
				reason = "restore_failed"
			}
		}
	}

	if e.driverEpoch.Load() != turnEpoch {
		_ = e.closeACPClientLocked()
		return errStaleBeforeDispatch
	}

	// Branch 2: Rotate into a fresh ACP segment with 3-tense wakeup and D165 Summary Spine
	// (or bind ACP session directly onto a pre-seeded 0-turn head such as initial boot or rotate_merge join head).
	if shouldRotate {
		prevSegID := strings.TrimSpace(seg.SegmentID)
		adoptingEmptyHead := prevSegID != "" && strings.TrimSpace(seg.ACPSessionID) == "" && seg.TurnCount == 0 && !seg.NeedsRotation
		if !adoptingEmptyHead && prevSegID != "" && strings.TrimSpace(seg.ACPSessionID) == "" && e.store != nil {
			if prevNode, okNode, nErr := e.store.GetSegmentNode(prevSegID); nErr == nil && okNode &&
				!prevNode.IsTerminal() && prevNode.TurnCount == 0 && strings.TrimSpace(prevNode.ACPSessionID) == "" &&
				prevNode.ForkTrigger == model.ForkTriggerPassivePreempt {
				adoptingEmptyHead = true
			}
		}
		handoff := seg.HandoffSummary
		handoffSource := "core-checkpoint"
		if e.acpClient != nil && e.acpClient.Alive() && seg.ACPSessionID != "" && seg.TurnCount > 0 {
			oldHarness := firstNonEmptyHarness(seg.ActualHarness, seg.Harness, cfg.Harness.Kind)
			oldModel := firstNonEmptyString(seg.ActualModel, seg.Model)
			if e.CanUseModelForHandoff(string(oldHarness), oldModel) {
				if fresh, hErr := e.generateHandoffLocked(ctx, seg.ACPSessionID); hErr == nil && strings.TrimSpace(fresh) != "" {
					handoff = strings.TrimSpace(fresh)
					handoffSource = "model-cached"
				}
			} else {
				// P2-08/D160 (V2-59): Old model revoked or unavailable — skip model-cached
				// summary completely (zero new requests) and fall back to core-checkpoint!
				handoff = BuildCoreCheckpointSummary(seg, nil, reason)
				handoffSource = "core-checkpoint"
			}
		}
		if prevSegID != "" && !adoptingEmptyHead && strings.TrimSpace(handoff) == "" {
			handoff = BuildCoreCheckpointSummary(seg, nil, reason)
			handoffSource = "core-checkpoint"
		}

		// Revoke active attempt credentials on prevSegID before closing the old process,
		// deferring irreversible SealSegment until newSegID is durably committed.
		if !adoptingEmptyHead && prevSegID != "" && e.auth != nil {
			e.auth.RevokeAttempt(prevSegID, "")
		}
		_ = e.closeACPClientLocked()

		if e.driverEpoch.Load() != turnEpoch {
			return errStaleBeforeDispatch
		}

		// On the very first turn of an empty workspace or after a rotate_merge join head,
		// adopt the already-allocated active main head without double-rotating or sealing it.
		var newSegID string
		if adoptingEmptyHead {
			newSegID = prevSegID
		} else if prevSegID == "" {
			if mainBr, okMain, bErr := e.store.GetBranch("main"); bErr == nil && okMain && strings.TrimSpace(mainBr.HeadSegmentID) != "" {
				newSegID = strings.TrimSpace(mainBr.HeadSegmentID)
			}
		}
		if newSegID == "" {
			var idErr error
			newSegID, idErr = e.store.NextSegmentID()
			if idErr != nil {
				e.emitError(fmt.Sprintf("allocate segment id: %v", idErr))
				return idErr
			}
		}

		client, startErr := e.startACPClientLocked(ctx, cfg, newSegID, turnEpoch)
		if startErr != nil {
			avail, availReason := ClassifyDriverError(startErr)
			e.RecordHarnessAvailability(string(cfg.Harness.Kind), avail, availReason)
			e.emitError(fmt.Sprintf("start agent for rotation (%s): %v", reason, startErr))
			if avail == model.AvailabilityQuotaExhausted {
				waitMsg := fmt.Sprintf("harness %q quota exhausted (%s); main retains original selection without auto-switching (available: %v)",
					cfg.Harness.Kind, availReason, e.OtherAvailableHarnesses(string(cfg.Harness.Kind)))
				_, _ = e.updateSegmentState(func(st *model.SegmentState) {
					st.WaitingReason = waitMsg
				})
				return fmt.Errorf("%w: %v", ErrQuotaExhausted, startErr)
			}
			if !errors.Is(startErr, ErrStandaloneInference) {
				return fmt.Errorf("%w: %v", ErrDriverUnavailable, startErr)
			}
			return startErr
		}

		newSessionID, sessErr := client.NewSession(ctx, cfg.WorkspaceDir, cfg.Harness.Model, cfg.Harness.Effort)
		if sessErr != nil {
			if e.auth != nil {
				e.auth.RevokeAttempt(newSegID, "")
			}
			_ = e.closeACPClientLocked()
			if e.driverEpoch.Load() != turnEpoch {
				return errStaleBeforeDispatch
			}
			avail, availReason := ClassifyDriverError(sessErr)
			e.RecordHarnessAvailability(string(cfg.Harness.Kind), avail, availReason)
			e.emitError(fmt.Sprintf("create new session: %v", sessErr))
			if errors.Is(sessErr, acpclient.ErrModelApplyFailed) {
				_, _ = e.updateSegmentState(func(st *model.SegmentState) {
					st.ModelVerificationStatus = model.VerifyStatusMismatch
					st.ModelVerificationReason = sessErr.Error()
					st.WaitingReason = sessErr.Error()
				})
				return fmt.Errorf("%w: %v", ErrModelVerificationFailed, sessErr)
			}
			if avail == model.AvailabilityQuotaExhausted {
				waitMsg := fmt.Sprintf("harness %q quota exhausted (%s); main retains original selection without auto-switching (available: %v)",
					cfg.Harness.Kind, availReason, e.OtherAvailableHarnesses(string(cfg.Harness.Kind)))
				_, _ = e.updateSegmentState(func(st *model.SegmentState) {
					st.WaitingReason = waitMsg
				})
				return fmt.Errorf("%w: %v", ErrQuotaExhausted, sessErr)
			}
			return sessErr
		}

		if e.driverEpoch.Load() != turnEpoch {
			if e.auth != nil {
				e.auth.RevokeAttempt(newSegID, "")
			}
			_ = e.closeACPClientLocked()
			return errStaleBeforeDispatch
		}

		staleCommit := false
		seg, err = e.updateSegmentState(func(st *model.SegmentState) {
			if st.DriverEpoch > turnEpoch || e.driverEpoch.Load() != turnEpoch {
				staleCommit = true
				return
			}
			st.SegmentID = newSegID
			st.ACPSessionID = newSessionID
			st.Harness = cfg.Harness.Kind
			st.Model = cfg.Harness.Model
			st.RequestedHarness = cfg.Harness.Kind
			st.RequestedModel = cfg.Harness.Model
			st.RequestedEffort = cfg.Harness.Effort
			st.CreatedAt = now.UTC()
			st.TurnCount = 0
			st.EstimatedTokens = 0
			st.HandoffSummary = handoff
			st.NeedsRotation = false
			st.RotationReason = ""
			st.DriverEpoch = turnEpoch
		})
		if err != nil || staleCommit {
			if e.auth != nil {
				e.auth.RevokeAttempt(newSegID, "")
			}
			_ = e.closeACPClientLocked()
			if staleCommit {
				return errStaleBeforeDispatch
			}
			e.emitError(fmt.Sprintf("save rotated segment state: %v", err))
			return err
		}
		if prevSegID != "" && prevSegID != newSegID && e.auth != nil {
			e.auth.SealSegment(prevSegID)
		}
		if newSegID != "" {
			turnLease.SetSegmentID(newSegID)
		}
		// Sync Segment DAG + per-segment Markdown archives & broadcast branch head advance (D160, D162).
		var prevHandoff *model.SegmentHandoff
		if prevSegID != "" && prevSegID != newSegID {
			prevHandoff = &model.SegmentHandoff{
				SegmentID:        prevSegID,
				Source:           handoffSource,
				Summary:          handoff,
				AgreementVersion: e.store.AgreementVersion(),
				CreatedAt:        now.UTC(),
			}
		}
		sealedPrev, newDAGNode, _, branchChange, dagErr := e.store.AdvanceMainSegmentForRotationAtomic(
			prevSegID,
			newSegID,
			prevHandoff,
			model.SegmentNode{
				Harness:          cfg.Harness.Kind,
				Model:            cfg.Harness.Model,
				ACPSessionID:     newSessionID,
				WorkspaceDir:     cfg.WorkspaceDir,
				AgreementVersion: e.store.AgreementVersion(),
			},
		)
		if dagErr == nil {
			if e.segDocs != nil {
				if sealedPrev != nil && prevHandoff != nil {
					if pPath, wErr := e.segDocs.WriteSegmentHandoffAndSeal(*sealedPrev, *prevHandoff); wErr == nil && pPath != "" {
						_, _ = e.store.SetSegmentMarkdownPathAtomic(sealedPrev.SegmentID, pPath)
					}
				}
				if nPath, docErr := e.segDocs.EnsureSegmentFile(newDAGNode); docErr == nil && nPath != "" && newDAGNode.MarkdownPath != nPath {
					_, _ = e.store.SetSegmentMarkdownPathAtomic(newDAGNode.SegmentID, nPath)
				}
			}
			if branchChange != nil {
				chCopy := *branchChange
				if strings.TrimSpace(reason) != "" {
					chCopy.Reason = reason
				}
				e.broadcast(model.Event{
					Kind:         model.EventBranchHeadChanged,
					Timestamp:    e.now().UTC(),
					BranchRef:    chCopy.BranchRef,
					SegmentID:    chCopy.NewSegmentID,
					RefVersion:   chCopy.RefVersion,
					WorkspaceID:  chCopy.WorkspaceID,
					BranchChange: &chCopy,
				})
			}
		} else {
			e.emitError(fmt.Sprintf("sync main rotation to segment graph (%s): %v", newSegID, dagErr))
		}
		isFreshSegment = true

		// Record a segment divider only when rotating after at least one prior segment.
		if prevSegID != "" && prevSegID != newSegID && e.history != nil {
			if rotMsg, appendErr := e.history.AppendMessage(model.HistoryMessage{
				Speaker:        model.SpeakerSystem,
				Kind:           model.MessageKindSegment,
				Text:           formatSegmentRotationText(reason),
				SegmentID:      newSegID,
				RotationReason: reason,
			}); appendErr == nil {
				e.broadcast(model.Event{
					Kind:      model.EventMessageAdded,
					Timestamp: e.now().UTC(),
					Message:   &rotMsg,
				})
			}
		}
	}

	client := e.acpClient
	if client == nil {
		err := errors.New("core: acp client unavailable")
		e.emitError(err.Error())
		return err
	}

	// P2-08 (V2-43): Apply next-turn-only Effort changes on an existing live session
	// without rotating the segment or bumping driverEpoch.
	if !isFreshSegment && cfg.Harness.Effort != "" && cfg.Harness.Effort != seg.ActualEffort {
		if setter, ok := client.(acpclient.EffortSetter); ok {
			_ = setter.SetEffort(ctx, seg.ACPSessionID, cfg.Harness.Effort)
		}
	}

	// P2-08 (V2-59): Verify ACTUAL model reported by the live ACP session against
	// requested selection & current harness policy BEFORE sending any Prompt!
	var actualModel, actualEffort string
	var hasMeta bool
	if mp, ok := client.(acpclient.SessionMetadataProvider); ok {
		hasMeta = true
		meta := mp.SessionMetadata()
		actualModel = strings.TrimSpace(meta.CurrentModel)
		actualEffort = strings.TrimSpace(meta.CurrentEffort)
	}
	vStatus, vReason, vErr := e.VerifyActualSessionModel(
		string(cfg.Harness.Kind),
		cfg.Harness.Model,
		actualModel,
		hasMeta,
		purpose,
		nil,
		seg.SegmentID,
		"",
		nil,
	)
	if vErr != nil {
		_, _ = e.updateSegmentState(func(st *model.SegmentState) {
			if st.DriverEpoch > turnEpoch {
				return
			}
			st.RequestedHarness = cfg.Harness.Kind
			st.RequestedModel = cfg.Harness.Model
			st.RequestedEffort = cfg.Harness.Effort
			st.ActualHarness = cfg.Harness.Kind
			st.ActualModel = actualModel
			st.ActualEffort = actualEffort
			st.ModelVerificationStatus = vStatus
			st.ModelVerificationReason = vReason
			st.WaitingReason = vReason
		})
		_ = e.closeACPClientLocked()
		e.emitError(vReason)
		return vErr
	}
	effectiveActualModel := firstNonEmptyString(actualModel, cfg.Harness.Model)
	effectiveActualEffort := firstNonEmptyString(actualEffort, cfg.Harness.Effort)
	if updated, uErr := e.updateSegmentState(func(st *model.SegmentState) {
		if st.DriverEpoch > turnEpoch {
			return
		}
		st.RequestedHarness = cfg.Harness.Kind
		st.RequestedModel = cfg.Harness.Model
		st.RequestedEffort = cfg.Harness.Effort
		st.ActualHarness = cfg.Harness.Kind
		st.ActualModel = effectiveActualModel
		st.ActualEffort = effectiveActualEffort
		st.ModelVerificationStatus = vStatus
		st.ModelVerificationReason = ""
		st.WaitingReason = ""
	}); uErr == nil {
		seg = updated
	}

	// Build prompt payload.
	var promptText string
	var consumedPendingNotes string
	if isFreshSegment {
		agreements, _ := e.store.ListAgreements(false)
		cognitions, _ := e.store.TopCognitions(wakeupCognitionCap)
		reminders, _ := e.store.ListReminders(false)
		dreamState, _ := e.store.GetDreamState()
		recentMsgs := e.recentMessagesExcluding(cfg.Rotation.RecentTurns, msgID)
		spineView, _ := e.BuildSummarySpineForSegment(seg.SegmentID, "main", persona.DefaultSpineMaxSegments, persona.DefaultSpineTokenBudget)
		browserSummary := ""
		if e.browser != nil {
			browserSummary = e.browser.Summary()
		}
		consumedPendingNotes = strings.TrimSpace(dreamState.PendingAgreementNotes)
		promptText = persona.BuildWakeupPrompt(persona.WakeupInput{
			Now:                   now,
			Address:               cfg.Address,
			HandoffSummary:        seg.HandoffSummary,
			SummarySpine:          spineView.Entries,
			OmittedSegmentIDs:     spineView.OmittedSegmentIDs,
			RevokedAgreements:     spineView.RevokedAgreements,
			BackgroundInFlight:    spineView.BackgroundInFlight,
			RecentMessages:        recentMsgs,
			Reminders:             reminders,
			BrowserSummary:        browserSummary,
			Agreements:            agreements,
			Cognitions:            cognitions,
			PendingAgreementNotes: consumedPendingNotes,
			TriggerKind:           triggerKind,
			CurrentMsgID:          msgID,
			CurrentText:           text,
		})
	} else if triggerKind == "reminder" {
		promptText = persona.FormatReminderTurnWithAddress(text, cfg.Address)
	} else {
		promptText = persona.FormatMasterTurn(msgID, text)
	}

	if queueSeq != 0 && e.isQueueItemCancelled(queueSeq) {
		leaseReleaseReason = ReleaseReasonCancelled
		return errQueueItemCancelled
	}
	if e.driverEpoch.Load() != turnEpoch {
		_ = e.closeACPClientLocked()
		return errStaleBeforeDispatch
	}

	intentKey := ""
	if triggerKind == "master" && msgID != "" && e.store != nil {
		if attempts <= 0 {
			attempts = 1
		}
		rec, iErr := e.store.BeginWriteIntent(model.WriteIntentRecord{
			SegmentID: seg.SegmentID,
			AttemptID: fmt.Sprintf("epoch-%d-a%d", turnEpoch, attempts),
			OpID:      "turn:" + msgID,
			TargetID:  msgID,
			Action:    "turn_reply",
			Status:    model.WorkIntentPendingDispatch,
		})
		if iErr != nil {
			if errors.Is(iErr, storage.ErrIntentAlreadyConfirmed) {
				return nil
			}
			e.emitError(fmt.Sprintf("begin turn write intent: %v", iErr))
			return iErr
		}
		intentKey = rec.Key
		if dErr := e.store.MarkWriteIntentDispatched(intentKey); dErr != nil {
			e.emitError(fmt.Sprintf("mark turn write intent dispatched: %v", dErr))
			return dErr
		}
	}

	mySegID := strings.TrimSpace(seg.SegmentID)
	mySessID := strings.TrimSpace(seg.ACPSessionID)
	var segSlot *segmentSlot
	slotLocked := false
	if mySegID != "" {
		segSlot = e.getOrCreateSlot(mySegID)
		segSlot.mu.Lock()
		slotLocked = true
	}

	turnCtx, turnCancel := context.WithCancel(ctx)
	e.setActiveTurnIfOwned(turnToken, mySessID, msgID, turnEpoch, client, turnCancel)
	e.setTurnPhaseIfOwned(turnToken, mySegID, model.TurnPhaseStreamingDebounce)
	finishSlot := func() {
		turnCancel()
		e.finishMainTurnSlot(turnToken, mySegID, client, turnLease)
		if slotLocked && segSlot != nil {
			slotLocked = false
			segSlot.mu.Unlock()
		}
	}
	defer finishSlot()

	// Final TOCTOU barrier right before Prompt: if policy was revoked or driverEpoch
	// bumped while NewSession/setup held acpMu (before turnCancel was registered),
	// abort cleanly with ZERO Prompt calls to the revoked or superseded model (V2-59).
	if reDec := e.EvaluateModelInvocation(string(cfg.Harness.Kind), effectiveActualModel, purpose, nil, seg.SegmentID, "", nil); !reDec.Allowed {
		if intentKey != "" && e.store != nil {
			_ = e.store.CancelWriteIntent(intentKey, "policy_revoked_before_prompt")
		}
		_ = e.closeACPClientLocked()
		return fmt.Errorf("%w: %s", ErrModelPolicyBlocked, reDec.Reason)
	}
	if e.driverEpoch.Load() != turnEpoch {
		if intentKey != "" && e.store != nil {
			_ = e.store.CancelWriteIntent(intentKey, "stale_driver_epoch_before_prompt")
		}
		_ = e.closeACPClientLocked()
		return errStaleBeforeDispatch
	}

	var replyBuf strings.Builder
	var replyRunes int
	var thoughtBuf strings.Builder
	var thoughtStart, thoughtEnd time.Time
	var toolsRun []string
	toolsSeen := make(map[string]struct{})
	toolOrder := make([]string, 0)
	toolSteps := make(map[string]*model.ToolStep)
	recordTool := func(label string) {
		label = strings.TrimSpace(label)
		if label == "" {
			return
		}
		if _, exists := toolsSeen[label]; exists {
			return
		}
		toolsSeen[label] = struct{}{}
		toolsRun = append(toolsRun, label)
	}
	updateToolStep := func(ev model.TurnEvent, ts time.Time) {
		stepID := strings.TrimSpace(ev.ToolCallID)
		if stepID == "" {
			if ev.Type == model.TurnEventToolUpdate && len(toolOrder) > 0 {
				stepID = toolOrder[len(toolOrder)-1]
			} else {
				stepID = fmt.Sprintf("tool-%d", len(toolOrder)+1)
			}
		}
		step, ok := toolSteps[stepID]
		if !ok {
			step = &model.ToolStep{
				ID:        stepID,
				StartedAt: ts,
			}
			toolSteps[stepID] = step
			toolOrder = append(toolOrder, stepID)
		}
		if ev.ToolTitle != "" {
			step.Title = ev.ToolTitle
		}
		if ev.ToolKind != "" {
			step.Kind = ev.ToolKind
		}
		if ev.ToolStatus != "" {
			step.Status = ev.ToolStatus
		}
		if ev.ToolInput != "" {
			step.Input = ev.ToolInput
		}
		if ev.ToolOutput != "" {
			step.Output = ev.ToolOutput
		}
		if isTerminalToolStatus(ev.ToolStatus) && step.FinishedAt.IsZero() {
			step.FinishedAt = ts
		}
	}

	// Release e.acpMu right before the blocking ACP Prompt while holding per-segment
	// segSlot.mu so a D163 passive preemption moving S1 to background NEVER blocks a new
	// foreground UI turn on S2 behind e.acpMu.
	unlockACP()

	stopReason, promptErr := client.Prompt(turnCtx, mySessID, promptText, func(ev model.TurnEvent) {
		if e.driverEpoch.Load() != turnEpoch {
			return
		}
		evCopy := ev
		nowUTC := e.now().UTC()
		switch ev.Type {
		case model.TurnEventTextDelta:
			if !fgFirstRespRecorded && turnLease != nil && turnLease.Class() == TurnSlotForeground {
				fgFirstRespRecorded = true
				e.Concurrency().RecordForegroundFirstResponse(e.now().Sub(turnStartTime))
			}
			replyBuf.WriteString(ev.Text)
			replyRunes += utf8.RuneCountInString(ev.Text)
			if replyRunes >= turnDebounceRuneThreshold {
				e.transitionTurnPhaseIfOwned(turnToken, mySegID, model.TurnPhaseStreamingDebounce, model.TurnPhaseConstructing)
			}
			e.broadcast(model.Event{
				Kind:      model.EventTurnDelta,
				Timestamp: nowUTC,
				SegmentID: mySegID,
				Turn:      &evCopy,
			})
		case model.TurnEventThoughtDelta:
			if thoughtStart.IsZero() {
				thoughtStart = nowUTC
			}
			thoughtEnd = nowUTC
			thoughtBuf.WriteString(ev.Text)
			e.broadcast(model.Event{
				Kind:      model.EventTurnDelta,
				Timestamp: nowUTC,
				SegmentID: mySegID,
				Turn:      &evCopy,
			})
		case model.TurnEventToolStart, model.TurnEventToolUpdate:
			if ev.Type == model.TurnEventToolStart {
				e.transitionTurnPhaseIfOwned(turnToken, mySegID, model.TurnPhaseStreamingDebounce, model.TurnPhaseConstructing)
			}
			label := ev.ToolTitle
			if label == "" {
				label = ev.ToolKind
			}
			recordTool(label)
			updateToolStep(ev, nowUTC)
			e.broadcast(model.Event{
				Kind:      model.EventTurnTool,
				Timestamp: nowUTC,
				SegmentID: mySegID,
				Turn:      &evCopy,
			})
		case model.TurnEventPermissionAutoAllowed:
			e.transitionTurnPhaseIfOwned(turnToken, mySegID, model.TurnPhaseStreamingDebounce, model.TurnPhaseConstructing)
			label := ev.ToolTitle
			if label == "" {
				label = ev.ToolKind
			}
			recordTool(label)
			e.broadcast(model.Event{
				Kind:      model.EventTurnTool,
				Timestamp: nowUTC,
				SegmentID: mySegID,
				Turn:      &evCopy,
			})
		case model.TurnEventPlan:
			e.broadcast(model.Event{
				Kind:      model.EventTurnPlan,
				Timestamp: nowUTC,
				SegmentID: mySegID,
				Turn:      &evCopy,
			})
		case model.TurnEventError:
			e.emitError(ev.Text)
		}
	})

	if e.driverEpoch.Load() != turnEpoch {
		if intentKey != "" && e.store != nil {
			_ = e.store.CancelWriteIntent(intentKey, "stale_driver_epoch")
		}
		_ = e.closeMainACPClientIfMatches(client)
		return ErrStaleTurnEpoch
	}

	if queueSeq != 0 && e.isQueueItemCancelled(queueSeq) {
		if intentKey != "" && e.store != nil {
			_ = e.store.CancelWriteIntent(intentKey, "withdrawn_by_master")
		}
		leaseReleaseReason = ReleaseReasonCancelled
		return errQueueItemCancelled
	}

	if promptErr != nil {
		if errors.Is(promptErr, context.Canceled) {
			leaseReleaseReason = ReleaseReasonCancelled
		} else if !client.Alive() {
			leaseReleaseReason = ReleaseReasonProcessExit
		}
		if errors.Is(promptErr, context.Canceled) && ctx.Err() == nil {
			if intentKey != "" && e.store != nil {
				_ = e.store.CancelWriteIntent(intentKey, "cancelled_by_master")
			}
			doneEv := model.TurnEvent{
				Type:       model.TurnEventTurnDone,
				StopReason: "cancelled",
			}
			e.broadcast(model.Event{
				Kind:      model.EventTurnDone,
				Timestamp: e.now().UTC(),
				SegmentID: mySegID,
				Turn:      &doneEv,
			})
		} else if !errors.Is(promptErr, context.Canceled) && ctx.Err() == nil {
			avail, availReason := ClassifyDriverError(promptErr)
			if avail == model.AvailabilityQuotaExhausted || avail == model.AvailabilityUnauthenticated {
				e.RecordHarnessAvailability(string(cfg.Harness.Kind), avail, availReason)
				waitMsg := fmt.Sprintf("harness %q %s (%s); main retains original selection without auto-switching (available: %v)",
					cfg.Harness.Kind, avail, availReason, e.OtherAvailableHarnesses(string(cfg.Harness.Kind)))
				_, _ = e.updateSegmentState(func(st *model.SegmentState) {
					if st.DriverEpoch > turnEpoch {
						return
					}
					if mySegID != "" && st.SegmentID != "" && st.SegmentID != mySegID {
						return
					}
					st.WaitingReason = waitMsg
				})
				e.emitError(waitMsg)
				if avail == model.AvailabilityQuotaExhausted {
					// Preserve unverified intent if prompt failed mid-flight so owner can verify old request before switching (V2-51).
					return fmt.Errorf("%w: %v", ErrQuotaExhausted, promptErr)
				}
			}
			if intentKey != "" && e.store != nil {
				_ = e.store.CancelWriteIntent(intentKey, "prompt_failed")
			}
			if e.history != nil {
				if errMsg, appendErr := e.history.AppendMessage(model.HistoryMessage{
					Speaker:   model.SpeakerSystem,
					Kind:      model.MessageKindError,
					Text:      promptErr.Error(),
					SegmentID: mySegID,
				}); appendErr == nil {
					e.broadcast(model.Event{
						Kind:      model.EventMessageAdded,
						Timestamp: e.now().UTC(),
						SegmentID: mySegID,
						Message:   &errMsg,
					})
				}
			}
		}
		e.emitError(fmt.Sprintf("agent prompt failed: %v", promptErr))
		return promptErr
	}

	// Re-check epoch and withdrawal immediately before committing any durable reply (V2-36, V2-37).
	if e.driverEpoch.Load() != turnEpoch {
		if intentKey != "" && e.store != nil {
			_ = e.store.CancelWriteIntent(intentKey, "stale_driver_epoch")
		}
		_ = e.closeMainACPClientIfMatches(client)
		return ErrStaleTurnEpoch
	}
	if queueSeq != 0 && e.isQueueItemCancelled(queueSeq) {
		if intentKey != "" && e.store != nil {
			_ = e.store.CancelWriteIntent(intentKey, "withdrawn_by_master")
		}
		leaseReleaseReason = ReleaseReasonCancelled
		return errQueueItemCancelled
	}

	doneTime := e.now().UTC()
	doneEv := model.TurnEvent{
		Type:       model.TurnEventTurnDone,
		StopReason: stopReason,
	}
	e.broadcast(model.Event{
		Kind:      model.EventTurnDone,
		Timestamp: doneTime,
		SegmentID: mySegID,
		Turn:      &doneEv,
	})

	replyText := strings.TrimSpace(replyBuf.String())
	resultSummary := formatToolSummary(toolsRun)
	thoughtText := strings.TrimSpace(thoughtBuf.String())
	thoughtSeconds := computeThoughtSeconds(thoughtText, thoughtStart, thoughtEnd)
	steps := finalizeToolSteps(toolOrder, toolSteps, doneTime)

	e.setTurnPhaseIfOwned(turnToken, mySegID, model.TurnPhaseConfirming)
	var dotMsg model.HistoryMessage
	if replyText != "" {
		replyTo := ""
		if triggerKind == "master" {
			replyTo = msgID
		}
		dotMsg, err = e.history.AppendMessage(model.HistoryMessage{
			Speaker:        model.SpeakerDot,
			Text:           replyText,
			SegmentID:      mySegID,
			ResultSummary:  resultSummary,
			Thought:        thoughtText,
			ThoughtSeconds: thoughtSeconds,
			Tools:          steps,
			ReplyToMsgID:   replyTo,
		})
		if err != nil {
			e.emitError(fmt.Sprintf("append dot reply: %v", err))
			return err
		}
	}

	// Clear pending dream agreement notes once delivered in a fresh wakeup turn.
	if isFreshSegment && consumedPendingNotes != "" {
		e.clearPendingAgreementNotes(consumedPendingNotes)
	}

	// afterTurn update: fence writes by mySegID so a demoted background S1 completing
	// after main switched to S2 NEVER mutates S2's SegmentState or S2's checkpoint, and
	// instead persists completion metadata & checkpoint onto S1 itself (D146, D163).
	turnTokens := persona.EstimateTokens(promptText) + persona.EstimateTokens(replyText)
	lastMsgID := dotMsg.ID
	if lastMsgID == "" {
		lastMsgID = msgID
	}
	if intentKey != "" && e.store != nil {
		_ = e.store.ConfirmWriteIntent(intentKey, lastMsgID)
	}

	demotedToBG := turnLease != nil && turnLease.DemotedFromForeground()
	staleEpoch := false
	var updatedSeg model.SegmentState
	if !demotedToBG {
		updatedSeg, err = e.updateSegmentState(func(st *model.SegmentState) {
			if st.DriverEpoch > turnEpoch {
				staleEpoch = true
				return
			}
			if mySegID != "" && st.SegmentID != "" && st.SegmentID != mySegID {
				demotedToBG = true
				return
			}
			st.TurnCount++
			st.EstimatedTokens += turnTokens
			st.LastReplyAt = doneTime
			st.TurnPhase = model.TurnPhaseIdle
			if lastMsgID != "" {
				st.LastHistoryMsgID = lastMsgID
				st.LastConfirmedMsgID = lastMsgID
			}
			if cfg.Rotation.MaxTokens > 0 && st.EstimatedTokens >= cfg.Rotation.MaxTokens {
				st.NeedsRotation = true
				if st.RotationReason == "" {
					st.RotationReason = "max_tokens"
				}
			}
			if cfg.Rotation.MaxTurns > 0 && st.TurnCount >= cfg.Rotation.MaxTurns {
				st.NeedsRotation = true
				if st.RotationReason == "" {
					st.RotationReason = "max_turns"
				}
			}
		})
		if err != nil {
			e.emitError(fmt.Sprintf("update segment state after turn: %v", err))
			return err
		}
	}
	if demotedToBG {
		if e.store != nil && mySegID != "" {
			var segBranch string
			if sNode, okNode, nErr := e.store.GetSegmentNode(mySegID); nErr == nil && okNode {
				segBranch = sNode.Ref
				if replyText != "" && e.segDocs != nil && !sNode.IsTerminal() {
					_, _ = e.segDocs.AppendSegmentMessage(sNode, dotMsg)
				}
			}
			estTokens := turnTokens
			if updatedNode, rErr := e.store.RecordSegmentMessageMetaAtomic(mySegID, lastMsgID, true, turnTokens, ""); rErr == nil && updatedNode.EstimatedTokens > 0 {
				estTokens = updatedNode.EstimatedTokens
			}
			_, _ = e.store.UpdateSegmentCheckpointAtomic(mySegID, model.SegmentCheckpoint{
				BranchRef:          firstNonEmptyString(segBranch, "main"),
				SegmentID:          mySegID,
				LastConfirmedMsgID: lastMsgID,
				EstimatedTokens:    estTokens,
				AgreementVersion:   e.store.AgreementVersion(),
				WorkspaceDir:       cfg.WorkspaceDir,
				CacheState:         "warm",
				LastRequestAt:      doneTime,
				ToolSummaries:      toolsRun,
				UpdatedAt:          doneTime,
			})
		}
	} else if !staleEpoch && e.store != nil && mySegID != "" {
		_, _ = e.store.UpdateSegmentCheckpointAtomic(mySegID, model.SegmentCheckpoint{
			BranchRef:          "main",
			SegmentID:          mySegID,
			LastConfirmedMsgID: lastMsgID,
			EstimatedTokens:    updatedSeg.EstimatedTokens,
			AgreementVersion:   e.store.AgreementVersion(),
			WorkspaceDir:       cfg.WorkspaceDir,
			CacheState:         "warm",
			LastRequestAt:      doneTime,
			ToolSummaries:      toolsRun,
			UpdatedAt:          doneTime,
		})
	}

	if !fgFirstRespRecorded && turnLease != nil && turnLease.Class() == TurnSlotForeground {
		e.Concurrency().RecordForegroundFirstResponse(e.now().Sub(turnStartTime))
	}
	leaseReleaseReason = ReleaseReasonSuccess
	// Release per-segment lock, busy state, and concurrency lease BEFORE broadcasting
	// EventMessageAdded so callers waking on EventMessageAdded (e.g. immediate TriggerDream
	// or Snapshot checks) observe settled post-turn state and zero active-turn race window.
	finishSlot()
	e.endMainTurnBusy(turnToken)
	turnLease.Release(leaseReleaseReason)
	if replyText != "" {
		e.broadcast(model.Event{
			Kind:      model.EventMessageAdded,
			Timestamp: doneTime,
			SegmentID: mySegID,
			Message:   &dotMsg,
		})
	}
	e.setLastError("")
	e.emitStatusChanged()
	return nil
}

// RotateNow performs explicit segment rotation. When force is false it marks
// NeedsRotation for lazy rotation before the next turn. When force is true it
// generates a fresh handoff if the live session has turns, closes the old ACP
// process (keeping the browser alive), clears ACPSessionID, and sets
// NeedsRotation=true so the next turn opens a brand-new ACP session with a
// full 3-tense wakeup prompt.
func (e *Engine) RotateNow(ctx context.Context, reason string, force bool) (model.SegmentState, error) {
	if err := e.ensureRunning(); err != nil {
		return model.SegmentState{}, err
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "manual_rotate"
	}

	if !force {
		st, err := e.markNeedsRotation(reason)
		if err != nil {
			return model.SegmentState{}, err
		}
		e.emitStatusChanged()
		return st, nil
	}

	e.acpMu.Lock()
	defer e.acpMu.Unlock()

	seg, err := e.store.GetSegmentState()
	if err != nil {
		return model.SegmentState{}, err
	}
	if seg.SegmentID != "" {
		rotSlot := e.getOrCreateSlot(seg.SegmentID)
		rotSlot.mu.Lock()
		defer rotSlot.mu.Unlock()
	}

	cfg := e.getConfig()
	var freshHandoff string
	if e.acpClient != nil && e.acpClient.Alive() && seg.ACPSessionID != "" && seg.TurnCount > 0 {
		oldHarness := firstNonEmptyHarness(seg.ActualHarness, seg.Harness, cfg.Harness.Kind)
		oldModel := firstNonEmptyString(seg.ActualModel, seg.Model)
		if e.CanUseModelForHandoff(string(oldHarness), oldModel) {
			if h, hErr := e.generateHandoffLocked(ctx, seg.ACPSessionID); hErr == nil && strings.TrimSpace(h) != "" {
				freshHandoff = strings.TrimSpace(h)
			}
		} else {
			// P2-08 (D160, V2-59): Skip model summary on revoked/exhausted model; write core-checkpoint!
			freshHandoff = BuildCoreCheckpointSummary(seg, nil, reason)
		}
	}

	if seg.SegmentID != "" && e.auth != nil {
		e.auth.SealSegment(seg.SegmentID)
	}
	// Close old ACP runner; never close managed browser.
	_ = e.closeACPClientLocked()

	updated, err := e.updateSegmentState(func(st *model.SegmentState) {
		if freshHandoff != "" {
			st.HandoffSummary = freshHandoff
		}
		st.ACPSessionID = ""
		st.NeedsRotation = true
		st.RotationReason = reason
	})
	if err != nil {
		return model.SegmentState{}, err
	}

	e.emitStatusChanged()
	return updated, nil
}

func (e *Engine) handleSwitchHarness(reason string, targetEpoch uint64) error {
	if reason == "" {
		reason = "harness_switched"
	}
	// Skip superseded control events so delayed queue items never cancel or
	// clobber a newer driver epoch's active turn or segment state (V2-37).
	if targetEpoch > 0 && e.driverEpoch.Load() > targetEpoch {
		return nil
	}
	if targetEpoch > 0 {
		e.cancelTurnForOlderEpoch(targetEpoch)
	} else {
		e.cancelCurrentTurn()
	}
	if e.acpMu.TryLock() {
		if e.acpClient != nil && (targetEpoch == 0 || e.acpClientEpoch < targetEpoch) {
			if seg, segErr := e.store.GetSegmentState(); segErr == nil && seg.SegmentID != "" && e.auth != nil {
				e.auth.RevokeAttempt(seg.SegmentID, "")
			}
			_ = e.closeACPClientLocked()
		}
		e.acpMu.Unlock()
	}
	_, err := e.updateSegmentState(func(st *model.SegmentState) {
		if targetEpoch > 0 && st.DriverEpoch >= targetEpoch {
			return
		}
		st.ACPSessionID = ""
		st.NeedsRotation = true
		st.RotationReason = reason
		if targetEpoch > st.DriverEpoch {
			st.DriverEpoch = targetEpoch
		}
	})
	e.emitStatusChanged()
	return err
}

func (e *Engine) generateHandoffLocked(ctx context.Context, sessionID string) (string, error) {
	if e.acpClient == nil || !e.acpClient.Alive() || strings.TrimSpace(sessionID) == "" {
		return "", errors.New("core: no active session for handoff")
	}

	hCtx, cancel := context.WithTimeout(ctx, handoffTimeout)
	defer cancel()

	var buf strings.Builder
	_, err := e.acpClient.Prompt(hCtx, sessionID, persona.BuildHandoffPrompt(), func(ev model.TurnEvent) {
		if ev.Type == model.TurnEventTextDelta {
			buf.WriteString(ev.Text)
		}
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(buf.String()), nil
}

func (e *Engine) startACPClientLocked(ctx context.Context, cfg model.AppConfig, segmentID string, epoch uint64) (acpclient.SessionRunner, error) {
	if e.standalone {
		return nil, ErrStandaloneInference
	}
	if _, err := acpclient.ResolveProfileWithRegistry(cfg.Harness, cfg.CustomAgents, cfg.AgentsDir()); err != nil {
		return nil, err
	}

	e.setAgentStarting(true)
	defer e.setAgentStarting(false)

	ipc := e.IPCInfo()
	doroToken := ipc.Token
	if e.auth != nil {
		grant, gErr := e.auth.IssueSegmentAttempt(segmentID, "", model.DefaultSegmentScope(model.SegmentRoleMain, cfg.WorkspaceDir, ""))
		if gErr != nil {
			return nil, gErr
		}
		doroToken = grant.Token
	}
	client := e.newACPClient()
	err := client.Start(ctx, acpclient.StartOptions{
		CWD:            cfg.WorkspaceDir,
		Config:         cfg.Harness,
		CustomAgents:   cfg.CustomAgents,
		AgentsDir:      cfg.AgentsDir(),
		DoroAddr:       ipc.Addr,
		DoroToken:      doroToken,
		DoroBinDir:     e.doroBinDir,
		DoroRestricted: true,
	})
	if err != nil {
		_ = client.Close()
		return nil, err
	}

	e.acpClient = client
	e.acpClientEpoch = epoch
	e.turnMu.Lock()
	e.activeClient = client
	e.turnMu.Unlock()
	e.emitStatusChanged()
	return client, nil
}

func (e *Engine) closeACPClientLocked() error {
	client := e.acpClient
	e.acpClient = nil
	e.acpClientEpoch = 0

	e.turnMu.Lock()
	e.activeClient = nil
	e.activeSessionID = ""
	e.turnMu.Unlock()

	if client == nil {
		return nil
	}
	return client.Close()
}

// closeMainACPClientIfMatches closes client safely without holding e.acpMu across Prompt:
// if client is still Engine's current main e.acpClient, it closes via closeACPClientLocked;
// if client was already detached into a demoted background segmentSlot, it closes only client
// so a newly forked foreground main turn's e.acpClient is untouched.
func (e *Engine) closeMainACPClientIfMatches(client acpclient.SessionRunner) error {
	if client == nil {
		return nil
	}
	e.acpMu.Lock()
	if e.acpClient == client {
		err := e.closeACPClientLocked()
		e.acpMu.Unlock()
		return err
	}
	e.acpMu.Unlock()
	return client.Close()
}

func (e *Engine) cancelCurrentTurn() {
	if e.concurrency != nil {
		e.concurrency.CancelQueuedForeground()
	}
	e.turnMu.RLock()
	cancelFn := e.turnCancel
	client := e.activeClient
	sid := e.activeSessionID
	e.turnMu.RUnlock()

	if cancelFn != nil {
		cancelFn()
	}
	if client != nil && sid != "" && client.Alive() {
		cCtx, cancel := context.WithTimeout(context.Background(), cancelCallTimeout)
		_ = client.Cancel(cCtx, sid)
		cancel()
	}
}

// cancelTurnForOlderEpoch cancels the currently active turn only if its driver
// epoch is strictly older than minEpoch, preventing delayed harness-switch
// events from cancelling a turn already running on the new driver (V2-37).
func (e *Engine) cancelTurnForOlderEpoch(minEpoch uint64) {
	e.turnMu.RLock()
	activeEpoch := e.activeTurnEpoch
	cancelFn := e.turnCancel
	client := e.activeClient
	sid := e.activeSessionID
	e.turnMu.RUnlock()

	if activeEpoch == 0 || activeEpoch >= minEpoch {
		return
	}
	if cancelFn != nil {
		cancelFn()
	}
	if client != nil && sid != "" && client.Alive() {
		cCtx, cancel := context.WithTimeout(context.Background(), cancelCallTimeout)
		_ = client.Cancel(cCtx, sid)
		cancel()
	}
}

func (e *Engine) beginMainTurnBusy() uint64 {
	tok := e.turnTokenSeq.Add(1)
	e.turnMu.Lock()
	e.busy = true
	e.activeTurnToken = tok
	e.turnMu.Unlock()
	e.emitStatusChanged()
	return tok
}

func (e *Engine) endMainTurnBusy(token uint64) {
	e.turnMu.Lock()
	if e.activeTurnToken != token {
		e.turnMu.Unlock()
		return
	}
	e.busy = false
	e.turnPhase = model.TurnPhaseIdle
	e.activeSessionID = ""
	e.activeMsgID = ""
	e.activeTurnEpoch = 0
	e.activeTurnToken = 0
	e.turnCancel = nil
	e.turnMu.Unlock()
	e.emitStatusChanged()
}

func (e *Engine) setActiveTurnIfOwned(token uint64, sessionID, msgID string, epoch uint64, client acpclient.SessionRunner, cancel context.CancelFunc) {
	e.turnMu.Lock()
	if e.activeTurnToken == token {
		e.activeClient = client
		e.activeSessionID = sessionID
		e.activeMsgID = msgID
		e.activeTurnEpoch = epoch
		e.turnCancel = cancel
	}
	e.turnMu.Unlock()
}

func (e *Engine) setTurnPhaseIfOwned(token uint64, segID string, phase model.TurnPhase) {
	e.turnMu.Lock()
	owned := e.activeTurnToken == token
	var changed bool
	if owned {
		changed = e.turnPhase != phase
		e.turnPhase = phase
	}
	e.turnMu.Unlock()
	if owned {
		if changed {
			if e.store != nil {
				_, _ = e.updateSegmentState(func(st *model.SegmentState) {
					if segID != "" && st.SegmentID != "" && st.SegmentID != segID {
						return
					}
					st.TurnPhase = phase
				})
			}
			e.emitStatusChanged()
		}
		return
	}
	if segID != "" {
		e.slotsMu.RLock()
		slot := e.slots[segID]
		e.slotsMu.RUnlock()
		if slot != nil {
			slot.stateMu.Lock()
			if slot.inFlight {
				slot.turnPhase = phase
			}
			slot.stateMu.Unlock()
		}
	}
}

func (e *Engine) transitionTurnPhaseIfOwned(token uint64, segID string, from, to model.TurnPhase) bool {
	e.turnMu.Lock()
	owned := e.activeTurnToken == token
	if owned {
		if e.turnPhase != from {
			e.turnMu.Unlock()
			return false
		}
		e.turnPhase = to
		e.turnMu.Unlock()
		if e.store != nil {
			_, _ = e.updateSegmentState(func(st *model.SegmentState) {
				if segID != "" && st.SegmentID != "" && st.SegmentID != segID {
					return
				}
				st.TurnPhase = to
			})
		}
		e.emitStatusChanged()
		return true
	}
	e.turnMu.Unlock()
	if segID != "" {
		e.slotsMu.RLock()
		slot := e.slots[segID]
		e.slotsMu.RUnlock()
		if slot != nil {
			slot.stateMu.Lock()
			if slot.inFlight && slot.turnPhase == from {
				slot.turnPhase = to
				slot.stateMu.Unlock()
				return true
			}
			slot.stateMu.Unlock()
		}
	}
	return false
}

func (e *Engine) finishMainTurnSlot(token uint64, segID string, client acpclient.SessionRunner, lease *TurnLease) {
	e.turnMu.Lock()
	owned := e.activeTurnToken == token
	if owned {
		e.turnPhase = model.TurnPhaseIdle
		e.activeSessionID = ""
		e.activeMsgID = ""
		e.activeTurnEpoch = 0
		e.turnCancel = nil
	}
	e.turnMu.Unlock()
	if owned && e.store != nil {
		_, _ = e.updateSegmentState(func(st *model.SegmentState) {
			if segID != "" && st.SegmentID != "" && st.SegmentID != segID {
				return
			}
			st.TurnPhase = model.TurnPhaseIdle
		})
	}
	if segID != "" {
		e.slotsMu.RLock()
		slot := e.slots[segID]
		e.slotsMu.RUnlock()
		if slot != nil {
			slot.stateMu.Lock()
			if (client != nil && slot.acpClient == client) || (lease != nil && slot.activeLease == lease) {
				slot.inFlight = false
				slot.turnPhase = model.TurnPhaseIdle
				slot.turnCancel = nil
				slot.activeLease = nil
				slot.lastActiveAt = e.now().UTC()
			}
			slot.stateMu.Unlock()
		}
	}
}

func (e *Engine) setBusyState(busy bool) {
	e.turnMu.Lock()
	e.busy = busy
	e.turnMu.Unlock()
	e.emitStatusChanged()
}

func (e *Engine) setAgentStarting(starting bool) {
	e.turnMu.Lock()
	e.agentStarting = starting
	e.turnMu.Unlock()
	e.emitStatusChanged()
}

func (e *Engine) setActiveTurn(sessionID, msgID string, epoch uint64, cancel context.CancelFunc) {
	e.turnMu.Lock()
	e.activeSessionID = sessionID
	e.activeMsgID = msgID
	e.activeTurnEpoch = epoch
	e.turnCancel = cancel
	e.turnMu.Unlock()
}

func (e *Engine) clearActiveTurn() {
	e.turnMu.Lock()
	e.activeSessionID = ""
	e.activeMsgID = ""
	e.activeTurnEpoch = 0
	e.turnCancel = nil
	e.turnMu.Unlock()
}

func (e *Engine) setTurnPhase(phase model.TurnPhase) {
	e.turnMu.Lock()
	changed := e.turnPhase != phase
	e.turnPhase = phase
	e.turnMu.Unlock()
	if changed {
		if e.store != nil {
			_, _ = e.updateSegmentState(func(st *model.SegmentState) {
				st.TurnPhase = phase
			})
		}
		e.emitStatusChanged()
	}
}

func (e *Engine) transitionTurnPhase(from, to model.TurnPhase) bool {
	e.turnMu.Lock()
	if e.turnPhase != from {
		e.turnMu.Unlock()
		return false
	}
	e.turnPhase = to
	e.turnMu.Unlock()
	if e.store != nil {
		_, _ = e.updateSegmentState(func(st *model.SegmentState) {
			st.TurnPhase = to
		})
	}
	e.emitStatusChanged()
	return true
}

func (e *Engine) recentMessagesExcluding(limit int, excludeMsgID string) []model.HistoryMessage {
	if limit <= 0 {
		limit = defaultRecentTurns
	}
	msgs, err := e.history.Recent(limit*3 + 4)
	if err != nil || len(msgs) == 0 {
		return nil
	}
	var cancelledRefs map[string]struct{}
	if e.store != nil {
		cancelledRefs, _ = e.store.CancelledRefIDs()
	}
	filtered := make([]model.HistoryMessage, 0, len(msgs))
	for _, m := range msgs {
		if excludeMsgID != "" && m.ID == excludeMsgID {
			continue
		}
		if _, isCancelled := cancelledRefs[m.ID]; isCancelled {
			continue
		}
		if m.Kind == model.MessageKindSegment || m.Kind == model.MessageKindError {
			continue
		}
		filtered = append(filtered, m)
	}
	if len(filtered) > limit {
		filtered = filtered[len(filtered)-limit:]
	}
	return filtered
}

func (e *Engine) clearPendingAgreementNotes(expected string) {
	e.dreamMu.Lock()
	defer e.dreamMu.Unlock()

	st, err := e.store.GetDreamState()
	if err != nil {
		return
	}
	if strings.TrimSpace(st.PendingAgreementNotes) == expected {
		st.PendingAgreementNotes = ""
		_ = e.store.SaveDreamState(st)
	}
}

func formatToolSummary(tools []string) string {
	if len(tools) == 0 {
		return ""
	}
	summary := "tools: " + strings.Join(tools, ", ")
	summary = strings.ReplaceAll(summary, "\r", " ")
	summary = strings.ReplaceAll(summary, "\n", " ")
	runes := []rune(summary)
	if len(runes) > maxSummaryLength {
		summary = string(runes[:maxSummaryLength-3]) + "..."
	}
	return summary
}

func isTerminalToolStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "done", "failed", "error", "cancelled", "canceled":
		return true
	default:
		return false
	}
}

func computeThoughtSeconds(thoughtText string, start, end time.Time) int {
	if thoughtText == "" || start.IsZero() {
		return 0
	}
	dur := end.Sub(start)
	secs := int(math.Round(dur.Seconds()))
	if secs < 1 {
		return 1
	}
	return secs
}

func finalizeToolSteps(order []string, byID map[string]*model.ToolStep, doneAt time.Time) []model.ToolStep {
	if len(order) == 0 {
		return nil
	}
	out := make([]model.ToolStep, 0, len(order))
	for _, id := range order {
		st, ok := byID[id]
		if !ok || st == nil {
			continue
		}
		copyStep := *st
		if copyStep.FinishedAt.IsZero() {
			copyStep.FinishedAt = doneAt
		}
		out = append(out, copyStep)
	}
	return out
}

func formatSegmentRotationText(reason string) string {
	switch strings.TrimSpace(reason) {
	case "harness_switched":
		return "已切换对话引擎，延续上下文"
	case "model_switched":
		return "已切换模型，延续上下文"
	case "day_rollover":
		return "新的一天，已延续对话上下文"
	case "memory_updated", "dream_updated":
		return "记忆已更新，已延续对话上下文"
	default:
		return "已开启新对话段，延续上下文"
	}
}
