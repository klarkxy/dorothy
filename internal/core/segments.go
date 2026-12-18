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
	"sync"
	"time"
	"unicode/utf8"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/persona"
	"dorothy/internal/storage"
)

// segmentSlot isolates live ACP runner state, cancellation, and turn phase for one
// active segment node so pausing, cancelling, sealing, or interrupting any segment
// never blocks other active segments or Core scheduling (D159, V2-60).
type segmentSlot struct {
	mu           sync.Mutex // serializes ACP turns within this segment only
	ctrlMu       sync.Mutex // serializes fast bbolt + Markdown control/write transitions on this segment
	stateMu      sync.RWMutex
	segmentID    string
	acpClient    acpclient.SessionRunner
	sharedClient bool // true when sharing a parent ACP process via native session/fork
	acpSessionID string
	attemptID    string
	attemptToken string
	turnPhase    model.TurnPhase
	inFlight     bool
	turnCancel          context.CancelFunc
	activeTools         []string
	pendingWakeupPrompt string
	nativeForked        bool
}

func (e *Engine) getOrCreateSlot(segmentID string) *segmentSlot {
	segID := strings.TrimSpace(segmentID)
	e.slotsMu.RLock()
	slot, ok := e.slots[segID]
	e.slotsMu.RUnlock()
	if ok {
		return slot
	}
	e.slotsMu.Lock()
	defer e.slotsMu.Unlock()
	if existing, exists := e.slots[segID]; exists {
		return existing
	}
	slot = &segmentSlot{
		segmentID: segID,
		turnPhase: model.TurnPhaseIdle,
	}
	e.slots[segID] = slot
	return slot
}

func (e *Engine) getSegmentTurnPhase(segmentID string) model.TurnPhase {
	e.slotsMu.RLock()
	slot, ok := e.slots[strings.TrimSpace(segmentID)]
	e.slotsMu.RUnlock()
	if !ok {
		// Fall back to main foreground engine turn phase if this segment is the active main segment.
		if e.currentSegmentID() == strings.TrimSpace(segmentID) {
			e.turnMu.RLock()
			phase := e.turnPhase
			e.turnMu.RUnlock()
			if phase != "" {
				return phase
			}
		}
		return model.TurnPhaseIdle
	}
	slot.stateMu.RLock()
	phase := slot.turnPhase
	slot.stateMu.RUnlock()
	if phase == "" {
		return model.TurnPhaseIdle
	}
	return phase
}

// cancelSegmentSlotTurn cancels any in-flight ACP prompt on segmentID without
// blocking on the segment's turn mutex, returning whether a turn was active and
// any in-flight tool names requiring side-effect verification (D164, V2-61).
func (e *Engine) cancelSegmentSlotTurn(segmentID string) (bool, []string) {
	e.slotsMu.RLock()
	slot, ok := e.slots[strings.TrimSpace(segmentID)]
	e.slotsMu.RUnlock()
	if !ok {
		return false, nil
	}
	slot.stateMu.RLock()
	inFlight := slot.inFlight
	cancel := slot.turnCancel
	client := slot.acpClient
	sessID := slot.acpSessionID
	tools := slices.Clone(slot.activeTools)
	slot.stateMu.RUnlock()

	if !inFlight {
		return false, tools
	}
	if cancel != nil {
		cancel()
	}
	if client != nil && strings.TrimSpace(sessID) != "" {
		go func(c acpclient.SessionRunner, sid string) {
			cCtx, cCancel := context.WithTimeout(context.Background(), cancelCallTimeout)
			defer cCancel()
			_ = c.Cancel(cCtx, sid)
		}(client, sessID)
	}
	return true, tools
}

func (e *Engine) closeSegmentSlot(segmentID string) error {
	segID := strings.TrimSpace(segmentID)
	e.slotsMu.Lock()
	slot, ok := e.slots[segID]
	if ok {
		delete(e.slots, segID)
	}
	var cancel context.CancelFunc
	var client acpclient.SessionRunner
	var shared bool
	if ok && slot != nil {
		slot.stateMu.Lock()
		cancel = slot.turnCancel
		client = slot.acpClient
		shared = slot.sharedClient
		slot.acpClient = nil
		slot.sharedClient = false
		slot.acpSessionID = ""
		slot.inFlight = false
		slot.turnPhase = model.TurnPhaseIdle
		slot.turnCancel = nil
		slot.pendingWakeupPrompt = ""
		slot.nativeForked = false
		slot.stateMu.Unlock()
	}
	stillReferenced := false
	if client != nil {
		for _, other := range e.slots {
			if other == nil {
				continue
			}
			other.stateMu.RLock()
			if other.acpClient == client {
				stillReferenced = true
			}
			other.stateMu.RUnlock()
			if stillReferenced {
				break
			}
		}
	}
	e.slotsMu.Unlock()
	if !ok || slot == nil {
		return nil
	}

	if cancel != nil {
		cancel()
	}
	// Never tear down a shared ACP subprocess while another active slot still references it.
	if client != nil && !shared && !stillReferenced {
		return client.Close()
	}
	return nil
}

func (e *Engine) closeAllSegmentSlots() error {
	e.slotsMu.Lock()
	slots := make([]*segmentSlot, 0, len(e.slots))
	for id, sl := range e.slots {
		slots = append(slots, sl)
		delete(e.slots, id)
	}
	e.slotsMu.Unlock()

	closed := make(map[acpclient.SessionRunner]bool)
	var firstErr error
	for _, sl := range slots {
		if sl == nil {
			continue
		}
		sl.stateMu.Lock()
		cancel := sl.turnCancel
		client := sl.acpClient
		sl.acpClient = nil
		sl.sharedClient = false
		sl.acpSessionID = ""
		sl.inFlight = false
		sl.turnPhase = model.TurnPhaseIdle
		sl.turnCancel = nil
		sl.stateMu.Unlock()

		if cancel != nil {
			cancel()
		}
		if client != nil && !closed[client] {
			closed[client] = true
			if err := client.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// SegmentACPSessionID returns the live isolated ACP session ID bound to segmentID (if active).
func (e *Engine) SegmentACPSessionID(segmentID string) string {
	e.slotsMu.RLock()
	slot, ok := e.slots[strings.TrimSpace(segmentID)]
	e.slotsMu.RUnlock()
	if !ok {
		return ""
	}
	slot.stateMu.RLock()
	defer slot.stateMu.RUnlock()
	return slot.acpSessionID
}

// ExecuteSegmentTurn executes a single prompt turn on any active segment (main, branch/*,
// task/*, or dream) through the unified Segment DAG lifecycle with its own isolated ACP
// session ID, attempt credential, and per-segment Markdown log (D159, V2-60).
func (e *Engine) ExecuteSegmentTurn(ctx context.Context, segmentID, prompt string) (model.HistoryMessage, error) {
	if err := e.ensureRunning(); err != nil {
		return model.HistoryMessage{}, err
	}
	if e.standalone {
		return model.HistoryMessage{}, ErrStandaloneInference
	}
	segID := strings.TrimSpace(segmentID)
	if segID == "" {
		return model.HistoryMessage{}, errors.New("core: segment_id is required")
	}

	node, br, err := e.store.ResolveSegmentOrRef(segID)
	if err != nil {
		return model.HistoryMessage{}, err
	}
	if node.IsTerminal() {
		return model.HistoryMessage{}, storage.ErrSegmentSealed
	}
	if node.Status == model.SegmentStatusPaused {
		return model.HistoryMessage{}, fmt.Errorf("%w: segment %q is paused", storage.ErrControlConflict, node.SegmentID)
	}

	holdsMainACPMu := br.Ref == "main" || node.Ref == "main"
	if holdsMainACPMu {
		e.acpMu.Lock()
		defer e.acpMu.Unlock()
	}

	activeSlot := e.getOrCreateSlot(node.SegmentID)
	activeSlot.mu.Lock()
	defer func() {
		activeSlot.mu.Unlock()
	}()

	// Re-verify live status after acquiring the per-segment turn lock.
	node, br, err = e.store.ResolveSegmentOrRef(node.SegmentID)
	if err != nil {
		return model.HistoryMessage{}, err
	}
	if node.IsTerminal() {
		return model.HistoryMessage{}, storage.ErrSegmentSealed
	}
	if node.Status == model.SegmentStatusPaused {
		return model.HistoryMessage{}, fmt.Errorf("%w: segment %q is paused", storage.ErrControlConflict, node.SegmentID)
	}

	cfg := e.getConfig()
	cwd := strings.TrimSpace(node.WorkspaceDir)
	if cwd == "" {
		cwd = cfg.WorkspaceDir
	}
	if node.Role == model.SegmentRoleDream {
		cwd = filepath.Join(cfg.DataDir, "dream-workspace")
		if err := os.MkdirAll(cwd, 0o755); err != nil {
			return model.HistoryMessage{}, fmt.Errorf("core: create dream workspace: %w", err)
		}
	}

	harnessCfg := cfg.Harness
	if node.Harness != "" {
		harnessCfg.Kind = node.Harness
	}
	if node.Model != "" {
		harnessCfg.Model = node.Model
	}

	// P2-08 (V2-58, V2-59): Re-check live model policy BEFORE starting or reusing ACP client.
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
			return model.HistoryMessage{}, fmt.Errorf("%w: %s", ErrModelAutonomousForbidden, preDec.Reason)
		}
		return model.HistoryMessage{}, fmt.Errorf("%w: %s", ErrModelPolicyBlocked, preDec.Reason)
	}

	activeSlot.stateMu.RLock()
	client := activeSlot.acpClient
	sessID := activeSlot.acpSessionID
	activeSlot.stateMu.RUnlock()

	if client == nil || !client.Alive() || strings.TrimSpace(sessID) == "" {
		if strings.TrimSpace(node.ACPSessionID) != "" {
			// V2-64: Cold slot with persisted ACPSessionID -> attempt RestoreSession or checkpoint-rotate fallback.
			restoredSlot, restoredNode, restoredBr, rErr := e.restoreOrFallbackForTurnLocked(ctx, activeSlot, node, br, holdsMainACPMu)
			if rErr != nil {
				return model.HistoryMessage{}, rErr
			}
			if restoredSlot != activeSlot {
				restoredSlot.mu.Lock()
				activeSlot.mu.Unlock()
				activeSlot = restoredSlot
			}
			node = restoredNode
			br = restoredBr
			turnPurpose = segmentTurnPurpose(node)
			activeGrant = effectiveSegmentModelGrant(node)
			postRestoreDec := e.EvaluateModelInvocation(string(harnessCfg.Kind), harnessCfg.Model, turnPurpose, activeGrant, node.SegmentID, node.TaskID, nil)
			if !postRestoreDec.Allowed {
				_, _ = e.store.UpdateSegmentModelStateAtomic(node.SegmentID, storage.SegmentModelStatePatch{
					SetRequested:            true,
					RequestedHarness:        harnessCfg.Kind,
					RequestedModel:          harnessCfg.Model,
					RequestedEffort:         harnessCfg.Effort,
					ModelVerificationStatus: model.VerifyStatusPolicyBlocked,
					ModelVerificationReason: postRestoreDec.Reason,
					WaitingReason:           postRestoreDec.Reason,
				})
				_ = e.closeSegmentSlot(node.SegmentID)
				if postRestoreDec.Code == "model_autonomous_forbidden" {
					return model.HistoryMessage{}, fmt.Errorf("%w: %s", ErrModelAutonomousForbidden, postRestoreDec.Reason)
				}
				return model.HistoryMessage{}, fmt.Errorf("%w: %s", ErrModelPolicyBlocked, postRestoreDec.Reason)
			}
			activeSlot.stateMu.RLock()
			client = activeSlot.acpClient
			sessID = activeSlot.acpSessionID
			activeSlot.stateMu.RUnlock()
		} else {
			ipc := e.IPCInfo()
			var doroAddr, doroToken, doroBinDir string
			if node.Role != model.SegmentRoleDream {
				doroAddr = ipc.Addr
				doroBinDir = e.doroBinDir
				if e.auth != nil {
					grant, gErr := e.auth.IssueSegmentAttempt(node.SegmentID, "", node.Scope)
					if gErr != nil {
						return model.HistoryMessage{}, gErr
					}
					doroToken = grant.Token
					activeSlot.stateMu.Lock()
					activeSlot.attemptID = grant.AttemptID
					activeSlot.attemptToken = grant.Token
					activeSlot.stateMu.Unlock()
				}
			}

			newClient := e.newACPClient()
			if err := newClient.Start(ctx, acpclient.StartOptions{
				CWD:            cwd,
				Config:         harnessCfg,
				CustomAgents:   cfg.CustomAgents,
				DoroAddr:       doroAddr,
				DoroToken:      doroToken,
				DoroBinDir:     doroBinDir,
				DoroRestricted: true,
			}); err != nil {
				_ = newClient.Close()
				avail, availReason := ClassifyDriverError(err)
				e.RecordHarnessAvailability(string(harnessCfg.Kind), avail, availReason)
				if avail == model.AvailabilityQuotaExhausted {
					_, _ = e.store.UpdateSegmentModelStateAtomic(node.SegmentID, storage.SegmentModelStatePatch{
						ModelVerificationStatus: node.ModelVerificationStatus,
						WaitingReason:           availReason,
					})
					return model.HistoryMessage{}, fmt.Errorf("%w: %v", ErrQuotaExhausted, err)
				}
				return model.HistoryMessage{}, fmt.Errorf("%w: %v", ErrDriverUnavailable, err)
			}
			newSessID, sErr := newClient.NewSession(ctx, cwd, harnessCfg.Model, harnessCfg.Effort)
			if sErr != nil {
				_ = newClient.Close()
				avail, availReason := ClassifyDriverError(sErr)
				e.RecordHarnessAvailability(string(harnessCfg.Kind), avail, availReason)
				if errors.Is(sErr, acpclient.ErrModelApplyFailed) {
					_, _ = e.store.UpdateSegmentModelStateAtomic(node.SegmentID, storage.SegmentModelStatePatch{
						SetRequested:            true,
						RequestedHarness:        harnessCfg.Kind,
						RequestedModel:          harnessCfg.Model,
						RequestedEffort:         harnessCfg.Effort,
						ModelVerificationStatus: model.VerifyStatusMismatch,
						ModelVerificationReason: sErr.Error(),
						WaitingReason:           sErr.Error(),
					})
					return model.HistoryMessage{}, fmt.Errorf("%w: %v", ErrModelVerificationFailed, sErr)
				}
				if avail == model.AvailabilityQuotaExhausted {
					_, _ = e.store.UpdateSegmentModelStateAtomic(node.SegmentID, storage.SegmentModelStatePatch{
						ModelVerificationStatus: node.ModelVerificationStatus,
						WaitingReason:           availReason,
					})
					return model.HistoryMessage{}, fmt.Errorf("%w: %v", ErrQuotaExhausted, sErr)
				}
				return model.HistoryMessage{}, sErr
			}

			activeSlot.stateMu.Lock()
			activeSlot.acpClient = newClient
			activeSlot.acpSessionID = newSessID
			activeSlot.stateMu.Unlock()
			client = newClient
			sessID = newSessID

			saved, sErr := e.store.SetSegmentACPSessionAtomic(node.SegmentID, newSessID)
			if sErr != nil {
				_ = e.closeSegmentSlot(node.SegmentID)
				return model.HistoryMessage{}, sErr
			}
			node = saved
		}
	}

	// P2-08 (V2-59): Verify ACTUAL model reported by ACP session BEFORE issuing Prompt!
	var actualModel, actualEffort string
	var hasMeta bool
	if mp, ok := client.(acpclient.SessionMetadataProvider); ok {
		hasMeta = true
		meta := mp.SessionMetadata()
		actualModel = strings.TrimSpace(meta.CurrentModel)
		actualEffort = strings.TrimSpace(meta.CurrentEffort)
	}
	vStatus, vReason, vErr := e.VerifyActualSessionModel(
		string(harnessCfg.Kind),
		harnessCfg.Model,
		actualModel,
		hasMeta,
		turnPurpose,
		activeGrant,
		node.SegmentID,
		node.TaskID,
		nil,
	)
	effectiveActualModel := firstNonEmptyString(actualModel, harnessCfg.Model)
	patch := storage.SegmentModelStatePatch{
		SetRequested:            true,
		RequestedHarness:        harnessCfg.Kind,
		RequestedModel:          harnessCfg.Model,
		RequestedEffort:         harnessCfg.Effort,
		SetActual:               true,
		ActualHarness:           harnessCfg.Kind,
		ActualModel:             effectiveActualModel,
		ActualEffort:            firstNonEmptyString(actualEffort, harnessCfg.Effort),
		ModelVerificationStatus: vStatus,
		ModelVerificationReason: vReason,
	}
	if vErr != nil {
		patch.WaitingReason = vReason
		_, _ = e.store.UpdateSegmentModelStateAtomic(node.SegmentID, patch)
		_ = e.closeSegmentSlot(node.SegmentID)
		return model.HistoryMessage{}, vErr
	}
	if saved, sErr := e.store.UpdateSegmentModelStateAtomic(node.SegmentID, patch); sErr == nil {
		node = saved
	} else if errors.Is(sErr, storage.ErrSegmentSealed) {
		_ = e.closeSegmentSlot(node.SegmentID)
		return model.HistoryMessage{}, storage.ErrSegmentSealed
	}

	turnCtx, turnCancel := context.WithCancel(ctx)
	activeSlot.stateMu.Lock()
	activeSlot.inFlight = true
	activeSlot.turnPhase = model.TurnPhaseStreamingDebounce
	activeSlot.turnCancel = turnCancel
	activeSlot.activeTools = nil
	activeSlot.stateMu.Unlock()

	defer func() {
		turnCancel()
		activeSlot.stateMu.Lock()
		activeSlot.inFlight = false
		activeSlot.turnPhase = model.TurnPhaseIdle
		activeSlot.turnCancel = nil
		activeSlot.activeTools = nil
		activeSlot.stateMu.Unlock()
	}()

	// Final TOCTOU barrier right before Prompt: verify slot liveness and live policy
	// after registering turnCancel so concurrent EnforcePolicyRevocation cannot race
	// past NewSession and dispatch a Prompt to a revoked model (V2-59).
	activeSlot.stateMu.RLock()
	slotStillLive := activeSlot.acpClient == client && client.Alive()
	activeSlot.stateMu.RUnlock()
	if !slotStillLive {
		return model.HistoryMessage{}, fmt.Errorf("%w: segment slot closed before prompt", ErrModelPolicyBlocked)
	}
	if reDec := e.EvaluateModelInvocation(string(harnessCfg.Kind), effectiveActualModel, turnPurpose, activeGrant, node.SegmentID, node.TaskID, nil); !reDec.Allowed {
		_ = e.closeSegmentSlot(node.SegmentID)
		if reDec.Code == "model_autonomous_forbidden" {
			return model.HistoryMessage{}, fmt.Errorf("%w: %s", ErrModelAutonomousForbidden, reDec.Reason)
		}
		return model.HistoryMessage{}, fmt.Errorf("%w: %s", ErrModelPolicyBlocked, reDec.Reason)
	}

	var replyBuf strings.Builder
	var replyRunes int
	var toolsRun []string

	// Re-read latest SteerQueue immediately before prompt dispatch and capture the exact
	// steer IDs injected into effectivePrompt so any steer arriving mid-turn remains pending (D164).
	if freshNode, okFresh, fErr := e.store.GetSegmentNode(node.SegmentID); fErr == nil && okFresh {
		node = freshNode
	}
	var pendingSteerLines []string
	var injectedSteerIDs []string
	for _, st := range node.SteerQueue {
		if st.Status == model.SteerStatusPending {
			pendingSteerLines = append(pendingSteerLines, fmt.Sprintf("[%s steer %s]: %s", st.Mode, st.ID, st.Text))
			injectedSteerIDs = append(injectedSteerIDs, st.ID)
		}
	}
	effectivePrompt := prompt
	if len(pendingSteerLines) > 0 {
		effectivePrompt = strings.Join(pendingSteerLines, "\n") + "\n\n" + prompt
	}

	// P2-09 (D160, D165): On the first turn of a non-dream forked (Paths B/C),
	// checkpoint-rotated, or rotate_merge join segment, deliver the 3-tense wakeup
	// prompt carrying the zero-inference Summary Spine.
	consumedPendingWakeup := false
	if node.TurnCount == 0 && node.Role != model.SegmentRoleDream {
		activeSlot.stateMu.RLock()
		pendingWakeup := activeSlot.pendingWakeupPrompt
		nativeForked := activeSlot.nativeForked
		activeSlot.stateMu.RUnlock()

		if pendingWakeup != "" {
			effectivePrompt = pendingWakeup + "\n\n" + effectivePrompt
			consumedPendingWakeup = true
		} else if !nativeForked && (node.ParentSegmentID != "" || len(node.MergedSegments) > 0) {
			spineView, _ := e.BuildSummarySpineForSegment(node.SegmentID, br.Ref, persona.DefaultSpineMaxSegments, persona.DefaultSpineTokenBudget)
			hasWakeupContext := len(spineView.Entries) > 0 ||
				len(spineView.BackgroundInFlight) > 0 ||
				strings.TrimSpace(node.AnchorMasterMsgID) != "" ||
				node.ForkTrigger == model.ForkTriggerRotate ||
				len(node.MergedSegments) > 0
			if hasWakeupContext {
				agreements, _ := e.store.ListAgreements(false)
				cognitions, _ := e.store.TopCognitions(wakeupCognitionCap)
				reminders, _ := e.store.ListReminders(false)
				trig := string(node.ForkTrigger)
				if trig == "" {
					trig = "rotate"
				}
				effectivePrompt = persona.BuildWakeupPrompt(persona.WakeupInput{
					Now:                e.now(),
					Address:            cfg.Address,
					SummarySpine:       spineView.Entries,
					OmittedSegmentIDs:  spineView.OmittedSegmentIDs,
					RevokedAgreements:  spineView.RevokedAgreements,
					BackgroundInFlight: spineView.BackgroundInFlight,
					AnchorMasterMsgID:  node.AnchorMasterMsgID,
					Reminders:          reminders,
					Agreements:         agreements,
					Cognitions:         cognitions,
					CurrentText:        effectivePrompt,
					TriggerKind:        trig,
				})
			}
		}
	}

	_, promptErr := client.Prompt(turnCtx, sessID, effectivePrompt, func(ev model.TurnEvent) {
		evCopy := ev
		nowUTC := e.now().UTC()
		switch ev.Type {
		case model.TurnEventTextDelta:
			replyBuf.WriteString(ev.Text)
			replyRunes += utf8.RuneCountInString(ev.Text)
			if replyRunes >= turnDebounceRuneThreshold {
				activeSlot.stateMu.Lock()
				if activeSlot.turnPhase == model.TurnPhaseStreamingDebounce {
					activeSlot.turnPhase = model.TurnPhaseConstructing
				}
				activeSlot.stateMu.Unlock()
			}
			e.broadcast(model.Event{
				Kind:        model.EventTurnDelta,
				Timestamp:   nowUTC,
				BranchRef:   br.Ref,
				SegmentID:   node.SegmentID,
				WorkspaceID: node.WorkspaceID,
				Turn:        &evCopy,
			})
		case model.TurnEventToolStart, model.TurnEventToolUpdate, model.TurnEventPermissionAutoAllowed:
			label := strings.TrimSpace(ev.ToolTitle)
			if label == "" {
				label = strings.TrimSpace(ev.ToolKind)
			}
			activeSlot.stateMu.Lock()
			if activeSlot.turnPhase == model.TurnPhaseStreamingDebounce {
				activeSlot.turnPhase = model.TurnPhaseConstructing
			}
			if label != "" && !slices.Contains(activeSlot.activeTools, label) {
				activeSlot.activeTools = append(activeSlot.activeTools, label)
			}
			activeSlot.stateMu.Unlock()
			if label != "" && !slices.Contains(toolsRun, label) {
				toolsRun = append(toolsRun, label)
			}
			e.broadcast(model.Event{
				Kind:        model.EventTurnTool,
				Timestamp:   nowUTC,
				BranchRef:   br.Ref,
				SegmentID:   node.SegmentID,
				WorkspaceID: node.WorkspaceID,
				Turn:        &evCopy,
			})
		}
	})
	if promptErr != nil {
		if !errors.Is(promptErr, context.Canceled) {
			avail, availReason := ClassifyDriverError(promptErr)
			if avail == model.AvailabilityQuotaExhausted || avail == model.AvailabilityUnauthenticated {
				e.RecordHarnessAvailability(string(harnessCfg.Kind), avail, availReason)
				_, _ = e.store.UpdateSegmentModelStateAtomic(node.SegmentID, storage.SegmentModelStatePatch{
					ModelVerificationStatus: vStatus,
					WaitingReason:           availReason,
				})
				if avail == model.AvailabilityQuotaExhausted {
					return model.HistoryMessage{}, fmt.Errorf("%w: %v", ErrQuotaExhausted, promptErr)
				}
			}
		}
		return model.HistoryMessage{}, promptErr
	}
	if consumedPendingWakeup {
		activeSlot.stateMu.Lock()
		activeSlot.pendingWakeupPrompt = ""
		activeSlot.stateMu.Unlock()
	}
	e.RecordHarnessAvailability(string(harnessCfg.Kind), model.AvailabilityAvailable, "")

	// Consume one-shot manual model grant after its single turn completes (V2-58).
	if node.ModelAuthGrant != nil && node.ModelAuthGrant.OneShot && !node.ModelAuthGrant.Revoked {
		if updatedGrantNode, gErr := e.store.UpdateSegmentModelStateAtomic(node.SegmentID, storage.SegmentModelStatePatch{
			ModelVerificationStatus: vStatus,
			ModelVerificationReason: vReason,
			RevokeModelAuthGrant:    true,
		}); gErr == nil {
			node = updatedGrantNode
		}
	}

	replyText := strings.TrimSpace(replyBuf.String())
	if replyText == "" {
		replyText = "(empty reply)"
	}

	// Re-check terminal status before appending to avoid late output overwriting a sealed/cancelled segment.
	latestNode, _, lErr := e.store.ResolveSegmentOrRef(node.SegmentID)
	if lErr != nil {
		return model.HistoryMessage{}, lErr
	}
	if latestNode.IsTerminal() {
		return model.HistoryMessage{}, storage.ErrSegmentSealed
	}

	msg, err := e.segDocs.AppendSegmentMessage(latestNode, model.HistoryMessage{
		Speaker:       model.SpeakerDot,
		Text:          replyText,
		SegmentID:     latestNode.SegmentID,
		ResultSummary: formatToolSummary(toolsRun),
	})
	if err != nil {
		return model.HistoryMessage{}, err
	}
	if latestNode.WorkspaceID != "" {
		e.TagMessageWorkspace(msg.ID, latestNode.WorkspaceID)
	}
	tokens := persona.EstimateTokens(effectivePrompt) + persona.EstimateTokens(replyText)
	if updatedMeta, uErr := e.store.RecordSegmentMessageMetaAtomic(latestNode.SegmentID, msg.ID, true, tokens, ""); uErr != nil {
		return msg, uErr
	} else {
		_, _ = e.store.UpdateSegmentCheckpointAtomic(latestNode.SegmentID, model.SegmentCheckpoint{
			BranchRef:          br.Ref,
			SegmentID:          latestNode.SegmentID,
			LastConfirmedMsgID: msg.ID,
			EstimatedTokens:    updatedMeta.EstimatedTokens,
			AgreementVersion:   e.store.AgreementVersion(),
			WorkspaceDir:       latestNode.WorkspaceDir,
			CacheState:         "warm",
			LastRequestAt:      e.now().UTC(),
			ToolSummaries:      toolsRun,
			UpdatedAt:          e.now().UTC(),
		})
	}
	if len(injectedSteerIDs) > 0 {
		if _, _, cErr := e.store.ConsumeSegmentSteerIDsAtomic(latestNode.SegmentID, injectedSteerIDs); cErr != nil {
			return msg, cErr
		}
	}

	e.broadcast(model.Event{
		Kind:        model.EventMessageAdded,
		Timestamp:   e.now().UTC(),
		BranchRef:   br.Ref,
		SegmentID:   latestNode.SegmentID,
		WorkspaceID: latestNode.WorkspaceID,
		Message:     &msg,
	})
	return msg, nil
}

// RunDreamOnSealedSegments executes a D162 read-only dream pass exclusively over
// main-reachable, sealed, and not-yet-dreamed segments, isolating concurrent active
// segments and unmerged/abandoned task forks. Dream cursor advances ONLY on success (V2-60).
func (e *Engine) RunDreamOnSealedSegments(ctx context.Context) (model.DreamTriggerResponse, model.SegmentNode, error) {
	if e.standalone {
		return model.DreamTriggerResponse{}, model.SegmentNode{}, ErrStandaloneInference
	}
	if err := e.ensureRunning(); err != nil {
		return model.DreamTriggerResponse{}, model.SegmentNode{}, err
	}

	e.dreamMu.Lock()
	defer e.dreamMu.Unlock()

	dreamState, err := e.store.GetDreamState()
	if err != nil {
		return model.DreamTriggerResponse{}, model.SegmentNode{}, err
	}
	reachable, err := e.store.MainReachableSealedSegments()
	if err != nil {
		return model.DreamTriggerResponse{}, model.SegmentNode{}, err
	}

	pendingSegs := make([]model.SegmentNode, 0, len(reachable))
	pendingSegIDs := make([]string, 0, len(reachable))
	var batchMsgs []model.HistoryMessage
	for _, seg := range reachable {
		if slices.Contains(dreamState.DreamedSegmentIDs, seg.SegmentID) {
			continue
		}
		_, msgs, _, rErr := e.segDocs.ReadSegmentDoc(seg.SegmentID)
		if rErr != nil {
			continue
		}
		pendingSegs = append(pendingSegs, seg)
		pendingSegIDs = append(pendingSegIDs, seg.SegmentID)
		batchMsgs = append(batchMsgs, msgs...)
	}

	if len(pendingSegs) == 0 || len(batchMsgs) == 0 {
		return model.DreamTriggerResponse{
			Triggered:     false,
			SkippedReason: "no_sealed_segments",
			State:         dreamState,
		}, model.SegmentNode{}, nil
	}

	cfg := e.getConfig()
	now := e.now().UTC()
	baseVersion := dreamState.CognitionStoreVersion
	lastMsgID := batchMsgs[len(batchMsgs)-1].ID

	// P2-08 (V2-58): Dream is autonomous and requires allow_use && allow_autonomous.
	// Defer without launching any model or advancing the dreamed-segment cursor when blocked.
	preDec := e.EvaluateModelInvocation(string(cfg.Harness.Kind), cfg.Harness.Model, model.CallPurposeDream, nil, "", "", nil)
	if !preDec.Allowed {
		return model.DreamTriggerResponse{
			Triggered:     false,
			SkippedReason: "model_policy_denied: " + preDec.Reason,
			State:         dreamState,
		}, model.SegmentNode{}, nil
	}

	// Create a read-only dream segment node on refs/dream.
	dreamNode, _, err := e.store.CreateForkSegment(model.SegmentNode{
		Ref:          "dream",
		Role:         model.SegmentRoleDream,
		Status:       model.SegmentStatusActive,
		ForkTrigger:  model.ForkTriggerDream,
		Harness:      cfg.Harness.Kind,
		Model:        cfg.Harness.Model,
		Controller:   "core",
		Scope:        model.DefaultSegmentScope(model.SegmentRoleDream, "", ""),
		WorkspaceDir: filepath.Join(cfg.DataDir, "dream-workspace"),
	}, "main", true)
	if err != nil {
		return model.DreamTriggerResponse{}, model.SegmentNode{}, err
	}
	_, _ = e.segDocs.EnsureSegmentFile(dreamNode)

	agreements, _ := e.store.ListAgreements(false)
	cognitions, _ := e.store.ListCognitions(false)
	prompt := persona.BuildDreamPrompt(persona.DreamInput{
		LastDreamAt:     dreamState.LastDreamAt,
		Agreements:      agreements,
		Cognitions:      cognitions,
		HistoryMessages: batchMsgs,
	})

	replyMsg, runErr := e.ExecuteSegmentTurn(ctx, dreamNode.SegmentID, prompt)
	defer func() {
		_ = e.closeSegmentSlot(dreamNode.SegmentID)
	}()

	sealDream := func(summary string) {
		handoff := model.SegmentHandoff{
			SegmentID: dreamNode.SegmentID,
			Source:    "core-checkpoint",
			Summary:   summary,
			CreatedAt: e.now().UTC(),
		}
		if sealed, _, sErr := e.store.SealSegmentAtomic(dreamNode.SegmentID, nil, handoff, true); sErr == nil {
			dreamNode = sealed
			_, _ = e.segDocs.WriteSegmentHandoffAndSeal(sealed, handoff)
		}
		if e.auth != nil {
			e.auth.SealSegment(dreamNode.SegmentID)
		}
	}

	if runErr != nil {
		sealDream(fmt.Sprintf("dream failed: %v", runErr))
		if latest, lErr := e.store.GetDreamState(); lErr == nil {
			latest.LastFailureAt = now
			_ = e.store.SaveDreamState(latest)
		}
		return model.DreamTriggerResponse{}, dreamNode, runErr
	}

	res, parseErr := persona.ParseDreamResult(replyMsg.Text)
	if parseErr != nil {
		sealDream(fmt.Sprintf("dream parse failed: %v", parseErr))
		return model.DreamTriggerResponse{}, dreamNode, parseErr
	}

	changed, updatedState, applyErr := e.store.ApplyDreamOpsForSegments(baseVersion, res, pendingSegIDs, lastMsgID, now)
	if applyErr != nil {
		sealDream(fmt.Sprintf("dream conflict/error: %v", applyErr))
		if errors.Is(applyErr, storage.ErrVersionConflict) {
			return model.DreamTriggerResponse{
				Triggered:     true,
				SkippedReason: "version_conflict",
				Result:        &res,
				State:         updatedState,
			}, dreamNode, nil
		}
		return model.DreamTriggerResponse{}, dreamNode, applyErr
	}

	sealDream(fmt.Sprintf("dream processed %d sealed main-reachable segment(s): %s", len(pendingSegIDs), strings.Join(pendingSegIDs, ", ")))
	if changed || strings.TrimSpace(res.AgreementNotes) != "" {
		e.emitMemoryChanged()
		e.emitStatusChanged()
	}

	return model.DreamTriggerResponse{
		Triggered: true,
		Result:    &res,
		State:     updatedState,
	}, dreamNode, nil
}

// --- Unified Segment DAG Action Dispatcher (D159–D164, V2-48, V2-60, V2-61, V2-69, V2-70) ---

func (e *Engine) executeSegmentAction(
	ctx context.Context,
	caller model.CallerIdentity,
	req model.ActionInvokeRequest,
	targetID string,
	targetWS string,
) (model.ActionInvokeResponse, *ActionExecError) {
	source := caller.SourceLabel()

	switch req.Action {
	case model.ActionSegmentList:
		res, execErr := e.ListSegmentsForCaller(caller, false)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: res}, nil

	case model.ActionSegmentTree:
		res, execErr := e.ListSegmentsForCaller(caller, true)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: res}, nil

	case model.ActionSegmentRead:
		idOrRef := strings.TrimSpace(targetID)
		if idOrRef == "" {
			var p struct {
				SegmentID string `json:"segment_id"`
				BranchRef string `json:"branch_ref"`
			}
			_ = decodeRawParams(req.Params, &p, false)
			idOrRef = strings.TrimSpace(p.SegmentID)
			if idOrRef == "" {
				idOrRef = strings.TrimSpace(p.BranchRef)
			}
		}
		if idOrRef == "" {
			idOrRef = "main"
		}
		view, execErr := e.ViewSegment(caller, idOrRef)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Data: view}, nil

	case model.ActionSegmentFork:
		var in model.SegmentForkRequest
		if err := decodeRawParams(req.Params, &in, false); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if in.WorkspaceID == "" && targetWS != "" {
			in.WorkspaceID = targetWS
		}
		if !e.standalone {
			res, execErr := e.ForkSegmentLossless(ctx, caller, in)
			if execErr != nil {
				return model.ActionInvokeResponse{}, execErr
			}
			return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res.Fork}, nil
		}
		res, _, execErr := e.ForkSegmentWithGrant(ctx, caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	case model.ActionSegmentMessage:
		var in model.SegmentMessageRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if in.SegmentID == "" && in.BranchRef == "" {
			in.SegmentID = targetID
		}
		if in.ExpectedVersion == nil && req.ExpectedVersion != nil {
			v := *req.ExpectedVersion
			in.ExpectedVersion = &v
		}
		res, execErr := e.SendSegmentMessage(ctx, caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	case model.ActionSegmentSteer:
		var in model.SegmentSteerRequest
		if err := decodeRawParams(req.Params, &in, true); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if in.TargetSegmentID == "" && in.TargetRef == "" {
			in.TargetSegmentID = targetID
		}
		if in.ExpectedVersion == nil && req.ExpectedVersion != nil {
			v := *req.ExpectedVersion
			in.ExpectedVersion = &v
		}
		res, execErr := e.SteerSegment(ctx, caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	case model.ActionSegmentTakeover:
		var in model.SegmentControlRequest
		if err := decodeRawParams(req.Params, &in, false); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if in.SegmentID == "" && in.BranchRef == "" {
			in.SegmentID = targetID
		}
		if in.ExpectedVersion == nil && req.ExpectedVersion != nil {
			v := *req.ExpectedVersion
			in.ExpectedVersion = &v
		}
		if in.Controller == "" && strings.TrimSpace(req.ClientID) != "" {
			in.Controller = "master:" + strings.TrimSpace(req.ClientID)
		}
		res, execErr := e.TakeoverSegment(caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	case model.ActionSegmentRelease:
		var in model.SegmentControlRequest
		if err := decodeRawParams(req.Params, &in, false); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if in.SegmentID == "" && in.BranchRef == "" {
			in.SegmentID = targetID
		}
		if in.ExpectedVersion == nil && req.ExpectedVersion != nil {
			v := *req.ExpectedVersion
			in.ExpectedVersion = &v
		}
		res, execErr := e.ReleaseSegment(caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	case model.ActionSegmentPause:
		var in model.SegmentControlRequest
		if err := decodeRawParams(req.Params, &in, false); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if in.SegmentID == "" && in.BranchRef == "" {
			in.SegmentID = targetID
		}
		if in.ExpectedVersion == nil && req.ExpectedVersion != nil {
			v := *req.ExpectedVersion
			in.ExpectedVersion = &v
		}
		res, execErr := e.PauseSegment(caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	case model.ActionSegmentResume:
		var in model.SegmentControlRequest
		if err := decodeRawParams(req.Params, &in, false); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if in.SegmentID == "" && in.BranchRef == "" {
			in.SegmentID = targetID
		}
		if in.ExpectedVersion == nil && req.ExpectedVersion != nil {
			v := *req.ExpectedVersion
			in.ExpectedVersion = &v
		}
		res, execErr := e.ResumeSegment(caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	case model.ActionSegmentCancel:
		var in model.SegmentControlRequest
		if err := decodeRawParams(req.Params, &in, false); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if in.SegmentID == "" && in.BranchRef == "" {
			in.SegmentID = targetID
		}
		if in.ExpectedVersion == nil && req.ExpectedVersion != nil {
			v := *req.ExpectedVersion
			in.ExpectedVersion = &v
		}
		res, execErr := e.CancelSegment(caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	case model.ActionSegmentSeal:
		var in model.SegmentSealRequest
		if err := decodeRawParams(req.Params, &in, false); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if in.SegmentID == "" {
			in.SegmentID = targetID
		}
		if in.ExpectedVersion == nil && req.ExpectedVersion != nil {
			v := *req.ExpectedVersion
			in.ExpectedVersion = &v
		}
		res, execErr := e.SealSegmentWithHandoffRequest(ctx, caller, in, "action_seal", false)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	case model.ActionSegmentMerge:
		var in model.SegmentMergeRequest
		if err := decodeRawParams(req.Params, &in, false); err != nil {
			return model.ActionInvokeResponse{}, err
		}
		if in.SourceSegmentID == "" {
			in.SourceSegmentID = targetID
		}
		if in.ExpectedVersion == nil && req.ExpectedVersion != nil {
			v := *req.ExpectedVersion
			in.ExpectedVersion = &v
		}
		res, execErr := e.MergeSegmentDynamic(ctx, caller, in)
		if execErr != nil {
			return model.ActionInvokeResponse{}, execErr
		}
		return model.ActionInvokeResponse{ID: req.ID, Action: req.Action, Source: source, Changed: true, Data: res}, nil

	default:
		return model.ActionInvokeResponse{}, &ActionExecError{Status: http.StatusBadRequest, Code: "unknown_action", Message: string(req.Action)}
	}
}

// ListSegmentsForCaller lists branch refs and SegmentNodes visible to caller's scope (V2-69).
func (e *Engine) ListSegmentsForCaller(caller model.CallerIdentity, includeTree bool) (model.SegmentListResponse, *ActionExecError) {
	branches, err := e.store.ListBranches()
	if err != nil {
		return model.SegmentListResponse{}, translateStorageError(err)
	}
	segments, err := e.store.ListSegmentNodes()
	if err != nil {
		return model.SegmentListResponse{}, translateStorageError(err)
	}

	var mainSealedSet map[string]bool
	if caller.Kind == model.CallerSegmentAttempt && caller.Scope.Role == model.SegmentRoleDream {
		reachable, rErr := e.store.MainReachableSealedSegments()
		if rErr != nil {
			return model.SegmentListResponse{}, translateStorageError(rErr)
		}
		mainSealedSet = make(map[string]bool, len(reachable))
		for _, s := range reachable {
			mainSealedSet[s.SegmentID] = true
		}
	}

	visBranches := make([]model.BranchRefState, 0, len(branches))
	for _, br := range branches {
		if caller.Kind == model.CallerSegmentAttempt && caller.Scope.Role == model.SegmentRoleDream {
			if br.Ref != "main" && br.Ref != "dream" {
				continue
			}
			visBranches = append(visBranches, br)
			continue
		}
		if !e.callerAllowsWorkspace(caller, br.WorkspaceID) {
			continue
		}
		visBranches = append(visBranches, br)
	}

	visSegments := make([]model.SegmentNode, 0, len(segments))
	for _, seg := range segments {
		if !e.callerCanReadSegment(caller, seg, mainSealedSet) {
			continue
		}
		visSegments = append(visSegments, seg)
	}

	resp := model.SegmentListResponse{
		Branches: visBranches,
		Segments: visSegments,
	}
	if includeTree {
		resp.Tree = buildSegmentTree(visSegments)
	}
	return resp, nil
}

// ViewSegment returns a read-only snapshot of a segment's metadata, branch ref,
// Markdown messages, and sealed handoff WITHOUT modifying controller or version (V2-61).
func (e *Engine) ViewSegment(caller model.CallerIdentity, idOrRef string) (model.SegmentViewResponse, *ActionExecError) {
	node, br, err := e.store.ResolveSegmentOrRef(idOrRef)
	if err != nil {
		return model.SegmentViewResponse{}, translateStorageError(err)
	}

	var mainSealedSet map[string]bool
	if caller.Kind == model.CallerSegmentAttempt && caller.Scope.Role == model.SegmentRoleDream {
		reachable, rErr := e.store.MainReachableSealedSegments()
		if rErr != nil {
			return model.SegmentViewResponse{}, translateStorageError(rErr)
		}
		mainSealedSet = make(map[string]bool, len(reachable))
		for _, s := range reachable {
			mainSealedSet[s.SegmentID] = true
		}
	}

	if !e.callerCanReadSegment(caller, node, mainSealedSet) {
		return model.SegmentViewResponse{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "segment_out_of_scope",
			Message: fmt.Sprintf("caller %q is not authorized to read segment %q", caller.SourceLabel(), node.SegmentID),
		}
	}

	msgs := []model.HistoryMessage{}
	handoff := node.Handoff
	if e.segDocs != nil {
		if _, docMsgs, docHandoff, rErr := e.segDocs.ReadSegmentDoc(node.SegmentID); rErr == nil {
			if docMsgs != nil {
				msgs = docMsgs
			}
			if handoff == nil && docHandoff != nil {
				handoff = docHandoff
			}
		}
	}
	brCopy := br
	return model.SegmentViewResponse{
		Segment:  node,
		Branch:   &brCopy,
		Messages: msgs,
		Handoff:  handoff,
	}, nil
}

// ForkSegmentWithGrant forks a derived segment with strictly monotonic-narrowed scope
// and issues an initial short-lived attempt credential bound to (segment_id, attempt_id, scope).
// Active task/branch forks never move refs/heads/main (D159, D163, V2-48, V2-69, V2-70).
func (e *Engine) ForkSegmentWithGrant(
	ctx context.Context,
	caller model.CallerIdentity,
	req model.SegmentForkRequest,
) (model.SegmentForkResponse, SegmentAttemptGrant, *ActionExecError) {
	parentRefOrID := strings.TrimSpace(req.ParentSegmentID)
	if parentRefOrID == "" {
		if caller.Kind == model.CallerSegmentAttempt && caller.SegmentID != "" {
			parentRefOrID = caller.SegmentID
		} else {
			parentRefOrID = "main"
		}
	}

	parentNode, parentBr, err := e.store.ResolveSegmentOrRef(parentRefOrID)
	if err != nil {
		return model.SegmentForkResponse{}, SegmentAttemptGrant{}, translateStorageError(err)
	}
	if parentNode.Role == model.SegmentRoleDream || parentBr.ReadOnly {
		return model.SegmentForkResponse{}, SegmentAttemptGrant{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "dream_readonly",
			Message: "cannot fork from read-only dream segment",
		}
	}
	isMaster := caller.Kind == model.CallerOwnerClient || (!e.standalone && caller.Kind == model.CallerLocalCLI)
	parentTakenOver, _ := segmentTakenOverState(parentBr, parentNode)
	if parentTakenOver && !isMaster {
		return model.SegmentForkResponse{}, SegmentAttemptGrant{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "takeover_active",
			Message: fmt.Sprintf("parent branch %q is taken over by master; automatic fork is paused", parentBr.Ref),
		}
	}

	// Determine effective parent scope ceiling: intersect parent node scope with caller scope
	// so a restricted segment attempt or view/reflex can NEVER escalate by referencing main (V2-69).
	effectiveParentScope := parentNode.Scope
	if effectiveParentScope.Role == "" {
		effectiveParentScope = model.DefaultSegmentScope(parentNode.Role, parentNode.WorkspaceID, parentNode.TaskID)
	}
	switch caller.Kind {
	case model.CallerSegmentAttempt:
		if !caller.Scope.AllowFork {
			return model.SegmentForkResponse{}, SegmentAttemptGrant{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "fork_forbidden",
				Message: fmt.Sprintf("segment %q is not permitted to fork child segments", caller.SegmentID),
			}
		}
		if caller.Scope.IsProjectRestricted() && parentNode.WorkspaceID != "" && !caller.Scope.AllowsProject(parentNode.WorkspaceID) {
			return model.SegmentForkResponse{}, SegmentAttemptGrant{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "workspace_out_of_scope",
				Message: fmt.Sprintf("parent segment %q workspace %q is outside caller scope", parentNode.SegmentID, parentNode.WorkspaceID),
			}
		}
		effectiveParentScope = model.AttenuateSegmentScope(caller.Scope, effectiveParentScope, caller.SegmentID)
		if model.SegmentRoleRank(effectiveParentScope.Role) > model.SegmentRoleRank(caller.Scope.Role) {
			effectiveParentScope.Role = caller.Scope.Role
		}
	case model.CallerAppView, model.CallerReflexRule:
		if ws := strings.TrimSpace(caller.Workspace); ws != "" {
			if !e.callerAllowsWorkspace(caller, parentNode.WorkspaceID) {
				return model.SegmentForkResponse{}, SegmentAttemptGrant{}, &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "workspace_out_of_scope",
					Message: fmt.Sprintf("parent segment %q workspace %q is outside caller workspace %q", parentNode.SegmentID, parentNode.WorkspaceID, ws),
				}
			}
			callerCeiling := model.DefaultSegmentScope(model.SegmentRoleBranch, ws, "")
			effectiveParentScope = model.AttenuateSegmentScope(callerCeiling, effectiveParentScope, parentNode.SegmentID)
		}
	}

	// Determine target role & reject role escalation (active forks may never mint main or dream,
	// nor exceed the effective parent role rank) (D159, V2-69).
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
	if role == model.SegmentRoleDream {
		return model.SegmentForkResponse{}, SegmentAttemptGrant{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "dream_readonly",
			Message: "dream segments are managed exclusively by Core scheduler",
		}
	}
	if role == model.SegmentRoleMain {
		return model.SegmentForkResponse{}, SegmentAttemptGrant{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "role_escalation_forbidden",
			Message: "active fork cannot create a main-role segment; use branch or task role",
		}
	}
	if caller.Kind == model.CallerSegmentAttempt && model.SegmentRoleRank(role) > model.SegmentRoleRank(effectiveParentScope.Role) {
		return model.SegmentForkResponse{}, SegmentAttemptGrant{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "role_escalation_forbidden",
			Message: fmt.Sprintf("%s segment cannot fork higher-privilege %s segment", effectiveParentScope.Role, role),
		}
	}

	wsID := strings.TrimSpace(req.WorkspaceID)
	wsDir := strings.TrimSpace(req.WorkspaceDir)
	taskID := strings.TrimSpace(req.TaskID)

	// Always load and authorize req.TaskID whenever provided so a caller can never hijack
	// another workspace's or another task's binding by supplying a matching req.WorkspaceID!
	if taskID != "" {
		if caller.Kind == model.CallerSegmentAttempt && caller.Scope.TaskID != "" && taskID != caller.Scope.TaskID {
			return model.SegmentForkResponse{}, SegmentAttemptGrant{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "task_out_of_scope",
				Message: fmt.Sprintf("caller bound to task %q cannot fork for task %q", caller.Scope.TaskID, taskID),
			}
		}
		task, found, tErr := e.loadTaskAuthoritative(taskID)
		if tErr != nil {
			return model.SegmentForkResponse{}, SegmentAttemptGrant{}, translateStorageError(tErr)
		}
		if found {
			if !e.callerAllowsWorkspace(caller, task.Workspace) {
				return model.SegmentForkResponse{}, SegmentAttemptGrant{}, &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "workspace_out_of_scope",
					Message: fmt.Sprintf("task %q belongs to workspace %q outside caller scope", taskID, task.Workspace),
				}
			}
			if wsID != "" && task.Workspace != "" && wsID != task.Workspace {
				return model.SegmentForkResponse{}, SegmentAttemptGrant{}, &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "workspace_out_of_scope",
					Message: fmt.Sprintf("task %q belongs to workspace %q, not %q", taskID, task.Workspace, wsID),
				}
			}
			if wsID == "" && task.Workspace != "" {
				wsID = task.Workspace
			}
			if wsDir == "" && task.WorktreePath != "" {
				wsDir = task.WorktreePath
			}
		}
	}

	if wsID == "" {
		wsID = strings.TrimSpace(parentNode.WorkspaceID)
	}
	if wsID == "" {
		wsID = strings.TrimSpace(caller.Workspace)
	}
	if wsDir == "" && wsID != "" {
		if ws, found, wErr := e.store.GetWorkspace(wsID); wErr == nil && found {
			wsDir = ws.RootPath
		}
	}
	if wsDir == "" {
		wsDir = parentNode.WorkspaceDir
	}

	// Enforce workspace boundaries for BOTH segment attempts and non-segment restricted callers (V2-69).
	if !e.callerAllowsWorkspace(caller, wsID) {
		return model.SegmentForkResponse{}, SegmentAttemptGrant{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("cannot fork into workspace %q outside caller scope", wsID),
		}
	}
	if effectiveParentScope.IsProjectRestricted() && !effectiveParentScope.AllowsProject(wsID) {
		return model.SegmentForkResponse{}, SegmentAttemptGrant{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("cannot fork into workspace %q outside parent scope %v", wsID, effectiveParentScope.AllowedProjects),
		}
	}

	delegateFork := req.AllowFork != nil && *req.AllowFork
	childScope := model.NarrowChildScope(
		effectiveParentScope,
		parentNode.SegmentID,
		role,
		wsID,
		taskID,
		req.RequestedScope,
		delegateFork,
	)

	// Build target ref. Active fork NEVER moves refs/heads/main and NEVER hijacks an existing
	// unauthorized or master-taken-over branch ref!
	targetRef := strings.TrimSpace(req.BranchRef)
	if targetRef != "" {
		targetRef = model.NormalizeBranchRef(targetRef)
		if targetRef == "main" {
			return model.SegmentForkResponse{}, SegmentAttemptGrant{}, &ActionExecError{
				Status:  http.StatusConflict,
				Code:    "active_fork_cannot_replace_main",
				Message: "active fork cannot replace foreground refs/heads/main; use branch/* or task/* ref",
			}
		}
		if targetRef == "dream" {
			return model.SegmentForkResponse{}, SegmentAttemptGrant{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "dream_readonly",
				Message: "cannot fork onto read-only refs/dream",
			}
		}
		if existingBr, exists, bErr := e.store.GetBranch(targetRef); bErr == nil && exists {
			if existingBr.ReadOnly {
				return model.SegmentForkResponse{}, SegmentAttemptGrant{}, &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "dream_readonly",
					Message: fmt.Sprintf("branch %q is read-only", targetRef),
				}
			}
			if existingBr.TakenOver && !isMaster {
				return model.SegmentForkResponse{}, SegmentAttemptGrant{}, &ActionExecError{
					Status:  http.StatusConflict,
					Code:    "takeover_active",
					Message: fmt.Sprintf("branch %q is currently taken over by master and cannot be overwritten by fork", targetRef),
				}
			}
			if !e.callerAllowsWorkspace(caller, existingBr.WorkspaceID) {
				return model.SegmentForkResponse{}, SegmentAttemptGrant{}, &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "workspace_out_of_scope",
					Message: fmt.Sprintf("existing branch %q workspace %q is outside caller scope", targetRef, existingBr.WorkspaceID),
				}
			}
			if existingBr.HeadSegmentID != "" {
				if existingHead, okHead, hErr := e.store.GetSegmentNode(existingBr.HeadSegmentID); hErr == nil && okHead {
					if mutErr := e.callerCanMutateSegment(caller, existingHead, existingBr); mutErr != nil {
						return model.SegmentForkResponse{}, SegmentAttemptGrant{}, mutErr
					}
				}
			}
		}
	}

	cfg := e.getConfig()
	harness := req.Harness
	if harness == "" {
		harness = parentNode.Harness
	}
	if harness == "" {
		harness = cfg.Harness.Kind
	}
	modelName := strings.TrimSpace(req.Model)
	if modelName == "" {
		modelName = parentNode.Model
	}
	if modelName == "" {
		modelName = cfg.Harness.Model
	}

	// P2-08 (V2-57, V2-58): Enforce per-harness model policy and autonomous gate on every fork!
	// Even when main is running a manual-only model, Dot autonomous forks (same-model OR cross-model)
	// MUST require allow_autonomous=true. One-shot master task grants bind strictly to one child segment
	// and NEVER propagate to grandchildren, handbacks, or other tasks.
	forkPurpose, oneShotGrant := e.resolveForkPolicy(caller, req, role, harness, modelName)

	policyDec := e.EvaluateModelInvocation(string(harness), modelName, forkPurpose, oneShotGrant, "", strings.TrimSpace(req.TaskID), req.Constraints)
	if !policyDec.Allowed {
		return model.SegmentForkResponse{}, SegmentAttemptGrant{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    policyDec.Code,
			Message: policyDec.Reason,
		}
	}

	forkFromMsg := strings.TrimSpace(req.ForkFromMsgID)
	if forkFromMsg == "" {
		forkFromMsg = parentNode.LastMessageID
	}
	anchorMaster := strings.TrimSpace(req.AnchorMasterMsgID)
	if anchorMaster == "" {
		anchorMaster = forkFromMsg
	}

	trigger := req.ForkTrigger
	if trigger == "" {
		trigger = model.ForkTriggerActive
	}

	newNode := model.SegmentNode{
		Ref:                     targetRef,
		Role:                    role,
		Status:                  model.SegmentStatusActive,
		ForkTrigger:             trigger,
		ParentSegmentID:         parentNode.SegmentID,
		ForkFromMsgID:           forkFromMsg,
		AnchorMasterMsgID:       anchorMaster,
		Harness:                 harness,
		Model:                   modelName,
		RequestedHarness:        harness,
		RequestedModel:          modelName,
		RequestedEffort:         cfg.Harness.Effort,
		ModelVerificationStatus: model.VerifyStatusPending,
		ModelAuthGrant:          oneShotGrant,
		WorkspaceID:             wsID,
		WorkspaceDir:            wsDir,
		TaskID:                  strings.TrimSpace(req.TaskID),
		Controller:              "dot",
		ControlVersion:          1,
		Background:              role == model.SegmentRoleTask,
		Scope:                   childScope,
	}

	createdNode, createdBranch, err := e.store.CreateForkSegment(newNode, parentBr.Ref, false)
	if err != nil {
		return model.SegmentForkResponse{}, SegmentAttemptGrant{}, translateStorageError(err)
	}
	// Pin one-shot grant strictly to the allocated child SegmentID so it can never be reused elsewhere (V2-58).
	if createdNode.ModelAuthGrant != nil && createdNode.ModelAuthGrant.SegmentID == "" {
		createdNode.ModelAuthGrant.SegmentID = createdNode.SegmentID
		if saved, sErr := e.store.SaveSegmentNode(createdNode); sErr == nil {
			createdNode = saved
		}
	}

	if e.segDocs != nil {
		if path, docErr := e.segDocs.EnsureSegmentFile(createdNode); docErr == nil && path != "" {
			createdNode.MarkdownPath = path
			if saved, sErr := e.store.SaveSegmentNode(createdNode); sErr == nil {
				createdNode = saved
			}
		}
		if brief := strings.TrimSpace(req.Brief); brief != "" {
			if briefMsg, aErr := e.segDocs.AppendSegmentMessage(createdNode, model.HistoryMessage{
				Speaker:           model.SpeakerForkBrief,
				Text:              brief,
				SegmentID:         createdNode.SegmentID,
				AnchorMasterMsgID: anchorMaster,
				SourceSegmentID:   parentNode.SegmentID,
			}); aErr == nil {
				if updated, uErr := e.store.RecordSegmentMessageMetaAtomic(createdNode.SegmentID, briefMsg.ID, false, 0, ""); uErr == nil {
					createdNode = updated
				}
				if createdNode.WorkspaceID != "" {
					e.TagMessageWorkspace(briefMsg.ID, createdNode.WorkspaceID)
				}
			}
		}
	}

	// Bind ManagedTask to the newly forked segment & branch if TaskID is set.
	if createdNode.TaskID != "" {
		if updatedTask, tErr := e.store.UpdateTaskWithVersion(createdNode.TaskID, nil, caller.SourceLabel(), func(t *model.ManagedTask) error {
			t.SegmentID = createdNode.SegmentID
			t.BranchRef = createdBranch.Ref
			if t.Workspace == "" && createdNode.WorkspaceID != "" {
				t.Workspace = createdNode.WorkspaceID
			}
			return nil
		}); tErr == nil {
			e.syncTaskCache(updatedTask)
		}
	}

	var grant SegmentAttemptGrant
	if e.auth != nil {
		if g, gErr := e.auth.IssueSegmentAttempt(createdNode.SegmentID, "", createdNode.Scope); gErr == nil {
			grant = g
		}
	}

	nodeCopy := createdNode
	e.broadcast(model.Event{
		Kind:        model.EventSegmentChanged,
		Timestamp:   e.now().UTC(),
		BranchRef:   createdBranch.Ref,
		SegmentID:   createdNode.SegmentID,
		RefVersion:  createdBranch.RefVersion,
		WorkspaceID: createdNode.WorkspaceID,
		Segment:     &nodeCopy,
	})

	return model.SegmentForkResponse{
		Segment:   createdNode,
		Branch:    createdBranch,
		AttemptID: grant.AttemptID,
		Scope:     createdNode.Scope,
	}, grant, nil
}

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
				Message: "writing master messages in standalone mode requires DORO_OWNER_TOKEN",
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
			preempted = true
			demotedID = demoted.SegmentID
			newFGID = newHead.SegmentID
			node = newHead
			br = newBr

			if e.segDocs != nil {
				if path, docErr := e.segDocs.EnsureSegmentFile(node); docErr == nil && path != "" {
					node.MarkdownPath = path
					if saved, sErr := e.store.SaveSegmentNode(node); sErr == nil {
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
			_, _ = e.cancelSegmentSlotTurn(node.SegmentID)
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

// SteerSegment implements D164 inter-segment steering (`doro segment steer [--interrupt]`):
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

	// Scope & lineage check for segment attempt callers.
	sourceSegID := strings.TrimSpace(req.SourceSegmentID)
	if caller.Kind == model.CallerSegmentAttempt {
		sourceSegID = caller.SegmentID
		if !e.callerAllowsWorkspace(caller, targetNode.WorkspaceID) {
			return model.SegmentSteerResponse{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "workspace_out_of_scope",
				Message: fmt.Sprintf("target segment %q workspace %q is outside caller scope", targetNode.SegmentID, targetNode.WorkspaceID),
			}
		}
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
			Message: "segment takeover in standalone mode requires DORO_OWNER_TOKEN",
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
			Message: "segment release in standalone mode requires DORO_OWNER_TOKEN",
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

	br, node, err := e.store.SetSegmentStatusAtomic(preNode.SegmentID, req.ExpectedVersion, model.SegmentStatusPaused, req.Reason)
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

	br, node, err := e.store.SetSegmentStatusAtomic(preNode.SegmentID, req.ExpectedVersion, model.SegmentStatusActive, "")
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

	br, node, err := e.store.SetSegmentStatusAtomic(preNode.SegmentID, req.ExpectedVersion, model.SegmentStatusCancelled, req.Reason)
	if err != nil {
		return model.SegmentControlResponse{}, translateStorageError(err)
	}
	_, _ = e.cancelSegmentSlotTurn(node.SegmentID)
	_ = e.closeSegmentSlot(node.SegmentID)
	if e.auth != nil {
		e.auth.SealSegment(node.SegmentID)
	}
	_ = e.store.ReleaseWorktreeLeasesForSegment(node.SegmentID, "segment_cancelled")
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

	node, br, err := e.store.ResolveSegmentOrRef(preNode.SegmentID)
	if err != nil {
		return model.SegmentNode{}, translateStorageError(err)
	}
	return e.sealSegmentLocked(caller, req, node, br)
}

func (e *Engine) resolveForkPolicy(
	caller model.CallerIdentity,
	req model.SegmentForkRequest,
	role model.SegmentRole,
	harness model.HarnessKind,
	modelName string,
) (model.ModelCallPurpose, *model.SegmentModelGrant) {
	isMaster := caller.Kind == model.CallerOwnerClient || (!e.standalone && caller.Kind == model.CallerLocalCLI)
	if isMaster {
		if role == model.SegmentRoleBranch {
			return model.CallPurposeBranchChat, nil
		}
		if req.ExplicitMasterGrant {
			return model.CallPurposeExplicitOneShotFork, &model.SegmentModelGrant{
				TaskID:    strings.TrimSpace(req.TaskID),
				Harness:   harness,
				Model:     modelName,
				OneShot:   true,
				GrantedBy: caller.SourceLabel(),
				GrantedAt: e.now().UTC(),
			}
		}
		return model.CallPurposeAutonomousFork, nil
	}
	// Non-master callers (Dot segment attempts, reflex rules, standalone local CLI) can NEVER
	// claim ExplicitMasterGrant or inherit parent's one-shot manual grant.
	return model.CallPurposeAutonomousFork, nil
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

	sealedNode, br, err := e.store.SealSegmentAtomic(preNode.SegmentID, req.ExpectedVersion, handoff, force)
	if err != nil {
		return model.SegmentNode{}, translateStorageError(err)
	}

	if e.segDocs != nil {
		if path, wErr := e.segDocs.WriteSegmentHandoffAndSeal(sealedNode, handoff); wErr == nil && path != "" {
			sealedNode.MarkdownPath = path
			if saved, sErr := e.store.SaveSegmentNode(sealedNode); sErr == nil {
				sealedNode = saved
			}
		}
	}

	// Immediately revoke every attempt credential bound to the sealed segment (V2-70).
	if e.auth != nil {
		e.auth.SealSegment(sealedNode.SegmentID)
	}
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
		if caller.Scope.IsProjectRestricted() && !caller.Scope.AllowsProject(node.WorkspaceID) {
			return &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "workspace_out_of_scope",
				Message: fmt.Sprintf("segment %q (workspace=%q) is outside caller allowed projects %v", node.SegmentID, node.WorkspaceID, caller.Scope.AllowedProjects),
			}
		}
		switch caller.Scope.Role {
		case model.SegmentRoleMain:
			return nil
		case model.SegmentRoleBranch:
			if node.Role == model.SegmentRoleMain {
				return &ActionExecError{
					Status:  http.StatusForbidden,
					Code:    "segment_out_of_scope",
					Message: "project branch segment cannot mutate main segment directly",
				}
			}
			return nil
		case model.SegmentRoleTask:
			if node.SegmentID == caller.SegmentID {
				return nil
			}
			if caller.Scope.AllowFork && e.isSegmentAncestor(caller.SegmentID, node.SegmentID) {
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

func (e *Engine) callerCanSteerTarget(caller model.CallerIdentity, target model.SegmentNode, targetBr model.BranchRefState) bool {
	if caller.Kind != model.CallerSegmentAttempt {
		return true
	}
	if caller.SegmentID == "" || caller.SegmentID == target.SegmentID {
		return false
	}
	// Cannot steer main's active foreground head from a child segment.
	if targetBr.Ref == "main" && targetBr.HeadSegmentID == target.SegmentID && !target.Background {
		return false
	}
	// Allowed if caller's segment is an ancestor of target (active fork lineage).
	if e.isSegmentAncestor(caller.SegmentID, target.SegmentID) {
		return true
	}
	// Allowed if target is a passive-demoted background segment of caller's own branch (D164).
	if callerNode, ok, err := e.store.GetSegmentNode(caller.SegmentID); err == nil && ok {
		if callerBr, hasBr, bErr := e.store.GetBranch(callerNode.Ref); bErr == nil && hasBr {
			if slices.Contains(callerBr.BackgroundSegments, target.SegmentID) {
				return true
			}
		}
		// Main foreground head can steer any background/task segment derived from main lineage.
		if callerNode.Role == model.SegmentRoleMain && (target.Background || target.Role == model.SegmentRoleTask) {
			return true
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
