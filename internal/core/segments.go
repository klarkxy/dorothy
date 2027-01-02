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
	mu                  sync.Mutex // serializes ACP turns within this segment only
	ctrlMu              sync.Mutex // serializes fast bbolt + Markdown control/write transitions on this segment
	stateMu             sync.RWMutex
	segmentID           string
	acpClient           acpclient.SessionRunner
	sharedClient        bool // true when sharing a parent ACP process via native session/fork
	acpSessionID        string
	attemptID           string
	attemptToken        string
	turnPhase           model.TurnPhase
	inFlight            bool
	turnCancel          context.CancelFunc
	activeLease         *TurnLease
	activeTools         []string
	pendingWakeupPrompt string
	nativeForked        bool
	harness             model.HarnessKind
	lastActiveAt        time.Time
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
	segID := strings.TrimSpace(segmentID)
	e.slotsMu.RLock()
	slot, ok := e.slots[segID]
	e.slotsMu.RUnlock()
	if ok && slot != nil {
		slot.stateMu.RLock()
		inFlight := slot.inFlight
		phase := slot.turnPhase
		slot.stateMu.RUnlock()
		if inFlight && phase != "" && phase != model.TurnPhaseIdle {
			return phase
		}
	}
	// Fall back to main foreground engine turn phase (updated by deliverTurn)
	// whenever no slot turn is in flight on this segment and it is the active main segment.
	if segID != "" && e.currentSegmentID() == segID {
		e.turnMu.RLock()
		phase := e.turnPhase
		e.turnMu.RUnlock()
		if phase != "" {
			return phase
		}
	}
	return model.TurnPhaseIdle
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
	return e.closeSegmentSlotWithPolicy(segmentID, ReleaseReasonProcessExit, nil)
}

func (e *Engine) closeSegmentSlotWithReason(segmentID string, reason LeaseReleaseReason) error {
	return e.closeSegmentSlotWithPolicy(segmentID, reason, nil)
}

func (e *Engine) closeSegmentSlotKeepLease(segmentID string, keepLease *TurnLease) error {
	return e.closeSegmentSlotWithPolicy(segmentID, "", keepLease)
}

func (e *Engine) closeSegmentSlotWithPolicy(segmentID string, releaseReason LeaseReleaseReason, keepLease *TurnLease) error {
	segID := strings.TrimSpace(segmentID)
	e.slotsMu.Lock()
	slot, ok := e.slots[segID]
	if ok {
		delete(e.slots, segID)
	}
	var cancel context.CancelFunc
	var activeLease *TurnLease
	var client acpclient.SessionRunner
	var shared bool
	if ok && slot != nil {
		slot.stateMu.Lock()
		cancel = slot.turnCancel
		activeLease = slot.activeLease
		client = slot.acpClient
		shared = slot.sharedClient
		slot.acpClient = nil
		slot.sharedClient = false
		slot.acpSessionID = ""
		slot.inFlight = false
		slot.turnPhase = model.TurnPhaseIdle
		slot.turnCancel = nil
		slot.activeLease = nil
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

	// Release ONLY the slot's bound active lease (when requested and not explicitly kept by caller)
	// BEFORE cancelling turnCancel so explicit cancel/exit reasons win sync.Once deterministically
	// and migrating or unrelated leases on other turns are never disturbed.
	if releaseReason != "" && activeLease != nil && activeLease != keepLease {
		activeLease.Release(releaseReason)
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
	if e.concurrency != nil {
		e.concurrency.ReleaseAllLeases(ReleaseReasonProcessExit)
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
	in := segmentInput{segment: segmentID, prompt: prompt}
	err := e.lifeLoop(ctx, &in)
	return in.reply, err
}

func (e *Engine) runSegmentTurn(ctx context.Context, segmentID, prompt, ownerMsgID string) (model.HistoryMessage, error) {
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

	// P3-02 (D146, D163): Acquire the segment's turn slot lease BEFORE locking activeSlot.mu
	// or spawning an ACP subprocess. Do NOT hold e.acpMu across main turns so a passively
	// demoted foreground segment S1 never blocks newly forked foreground S2.
	cfgPre := e.getConfig()
	preHarness := firstNonEmptyHarness(node.Harness, cfgPre.Harness.Kind)
	turnLease, ownsLease, leaseErr := e.acquireLeaseForSegmentTurn(ctx, node, br, preHarness)
	if leaseErr != nil {
		return model.HistoryMessage{}, leaseErr
	}
	leaseReleaseReason := ReleaseReasonError
	defer func() {
		if ownsLease && turnLease != nil {
			turnLease.Release(leaseReleaseReason)
		}
	}()
	turnStartTime := e.now()
	var fgFirstRespRecorded bool

	activeSlot := e.getOrCreateSlot(node.SegmentID)
	activeSlot.mu.Lock()
	defer func() {
		activeSlot.mu.Unlock()
		e.EnforceIdleResidentLimit()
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
	if node.Role == model.SegmentRoleTask && strings.TrimSpace(node.RequestedEffort) != "" {
		harnessCfg.Effort = strings.TrimSpace(node.RequestedEffort)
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

	isFreshSlot := false
	if client == nil || !client.Alive() || strings.TrimSpace(sessID) == "" {
		isFreshSlot = true
		if strings.TrimSpace(node.ACPSessionID) != "" {
			// V2-64: Cold slot with persisted ACPSessionID -> attempt RestoreSession or checkpoint-rotate fallback.
			// Pass turnLease in ctx so checkpoint_rotate preserves the active turn's concurrency lease across rotation.
			restoredSlot, restoredNode, restoredBr, rErr := e.restoreOrFallbackForTurnLocked(withHeldTurnLease(ctx, turnLease), activeSlot, node, br, false)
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
			if turnLease != nil {
				turnLease.SetSegmentID(node.SegmentID)
			}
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
				_ = e.closeSegmentSlotKeepLease(node.SegmentID, turnLease)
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
			var dorothyAddr, dorothyToken, dorothyBinDir string
			if node.Role != model.SegmentRoleDream {
				dorothyAddr = ipc.Addr
				dorothyBinDir = e.dorothyBinDir
				if e.auth != nil {
					grant, gErr := e.auth.IssueSegmentAttempt(node.SegmentID, "", node.Scope)
					if gErr != nil {
						return model.HistoryMessage{}, gErr
					}
					dorothyToken = grant.Token
					activeSlot.stateMu.Lock()
					activeSlot.attemptID = grant.AttemptID
					activeSlot.attemptToken = grant.Token
					activeSlot.stateMu.Unlock()
				}
			}

			newClient := e.newACPClient()
			if err := newClient.Start(ctx, acpclient.StartOptions{
				CWD:               cwd,
				Config:            harnessCfg,
				CustomAgents:      cfg.CustomAgents,
				AgentsDir:         cfg.AgentsDir(),
				DorothyAddr:       dorothyAddr,
				DorothyToken:      dorothyToken,
				DorothyBinDir:     dorothyBinDir,
				DorothyRestricted: true,
			}); err != nil {
				_ = newClient.Close()
				if ctx.Err() != nil {
					return model.HistoryMessage{}, ctx.Err()
				}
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
				if ctx.Err() != nil {
					return model.HistoryMessage{}, ctx.Err()
				}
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
			activeSlot.harness = harnessCfg.Kind
			activeSlot.lastActiveAt = e.now().UTC()
			activeSlot.stateMu.Unlock()
			client = newClient
			sessID = newSessID

			saved, sErr := e.store.SetSegmentACPSessionAtomic(node.SegmentID, newSessID)
			if sErr != nil {
				_ = e.closeSegmentSlotKeepLease(node.SegmentID, turnLease)
				return model.HistoryMessage{}, sErr
			}
			node = saved
		}
	}

	// P2-08 (V2-43): Apply next-turn-only Effort updates on reused active segment slots.
	if !isFreshSlot && harnessCfg.Effort != "" && harnessCfg.Effort != node.ActualEffort {
		if setter, ok := client.(acpclient.EffortSetter); ok {
			_ = setter.SetEffort(ctx, sessID, harnessCfg.Effort)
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
		_ = e.closeSegmentSlotKeepLease(node.SegmentID, turnLease)
		return model.HistoryMessage{}, vErr
	}
	if saved, sErr := e.store.UpdateSegmentModelStateAtomic(node.SegmentID, patch); sErr == nil {
		node = saved
	} else if errors.Is(sErr, storage.ErrSegmentSealed) {
		_ = e.closeSegmentSlotKeepLease(node.SegmentID, turnLease)
		return model.HistoryMessage{}, storage.ErrSegmentSealed
	}

	turnCtx, turnCancel := context.WithCancel(ctx)
	activeSlot.stateMu.Lock()
	activeSlot.inFlight = true
	activeSlot.turnPhase = model.TurnPhaseStreamingDebounce
	activeSlot.turnCancel = turnCancel
	activeSlot.activeLease = turnLease
	activeSlot.activeTools = nil
	activeSlot.stateMu.Unlock()

	defer func() {
		turnCancel()
		activeSlot.stateMu.Lock()
		activeSlot.inFlight = false
		activeSlot.turnPhase = model.TurnPhaseIdle
		activeSlot.turnCancel = nil
		if activeSlot.activeLease == turnLease {
			activeSlot.activeLease = nil
		}
		activeSlot.activeTools = nil
		activeSlot.harness = harnessCfg.Kind
		activeSlot.lastActiveAt = e.now().UTC()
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
		_ = e.closeSegmentSlotKeepLease(node.SegmentID, turnLease)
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

	if err := turnCtx.Err(); err != nil {
		return model.HistoryMessage{}, err
	}
	if ownerMsgID != "" {
		// The request was accepted while the task was active. Its final
		// status alone does not close the segment or redirect a queued reply.
		latest, err := e.ownerTarget(model.Command{BranchRef: br.Ref, WorkspaceID: node.WorkspaceID})
		if err != nil {
			return model.HistoryMessage{}, err
		}
		if latest.HeadSegmentID != node.SegmentID {
			return model.HistoryMessage{}, fmt.Errorf("core: branch %q no longer available", br.Ref)
		}
	}
	stopReason, promptErr := client.Prompt(turnCtx, sessID, effectivePrompt, func(ev model.TurnEvent) {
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
	if promptErr == nil && (stopReason == "cancelled" || turnCtx.Err() != nil) {
		promptErr = context.Canceled
	}
	if promptErr != nil {
		if errors.Is(promptErr, ErrTurnYielded) {
			leaseReleaseReason = ReleaseReasonYielded
			return model.HistoryMessage{}, ErrTurnYielded
		}
		if errors.Is(promptErr, context.Canceled) {
			leaseReleaseReason = ReleaseReasonCancelled
		} else if !client.Alive() {
			leaseReleaseReason = ReleaseReasonProcessExit
		} else {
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

	resSummary := formatToolSummary(toolsRun)
	if wID := waitWakeupIDFromContext(ctx); wID != "" {
		tag := waitWakeupConfirmTag(wID)
		if resSummary != "" {
			resSummary = resSummary + "; " + tag
		} else {
			resSummary = tag
		}
	}
	msg, err := e.segDocs.AppendSegmentMessage(latestNode, model.HistoryMessage{
		Speaker:           model.SpeakerDot,
		AnchorMasterMsgID: ownerMsgID,
		Text:              replyText,
		SegmentID:         latestNode.SegmentID,
		ResultSummary:     resSummary,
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
	if !fgFirstRespRecorded && turnLease != nil && turnLease.Class() == TurnSlotForeground {
		e.Concurrency().RecordForegroundFirstResponse(e.now().Sub(turnStartTime))
	}
	leaseReleaseReason = ReleaseReasonSuccess
	if stopReason == "end_turn" {
		e.recordLifeFact(ctx, "agent.completed", msg.ID, latestNode.WorkspaceID, br.Ref, latestNode.SegmentID)
	}
	return msg, nil
}

// RunDreamOnSealedSegments executes a D162 read-only dream pass exclusively over
// main-reachable, sealed, and not-yet-dreamed segments, isolating concurrent active
// segments and unmerged/abandoned task forks. Dream cursor advances ONLY on success (V2-60).
func (e *Engine) RunDreamOnSealedSegments(ctx context.Context) (model.DreamTriggerResponse, model.SegmentNode, error) {
	in := dreamInput{sealed: true}
	err := e.lifeLoop(ctx, &in)
	return in.result, in.node, err
}

func (e *Engine) runSealedDream(ctx context.Context) (model.DreamTriggerResponse, model.SegmentNode, error) {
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

	// P3-02 (D146, V3-02): Acquire dream concurrency lease BEFORE creating any dream
	// segment node or launching an ACP runner; defer cleanly under load without advancing cursor.
	dreamLease, dreamLeaseErr := e.Concurrency().TryAcquireDreamSlot(ctx, cfg.Harness.Kind, "dream")
	if dreamLeaseErr != nil {
		if errors.Is(dreamLeaseErr, ErrDreamDeferred) {
			return model.DreamTriggerResponse{
				Triggered:     false,
				SkippedReason: "dream_deferred_under_load",
				State:         dreamState,
			}, model.SegmentNode{}, nil
		}
		return model.DreamTriggerResponse{}, model.SegmentNode{}, dreamLeaseErr
	}
	dreamReleaseReason := ReleaseReasonError
	defer func() {
		dreamLease.Release(dreamReleaseReason)
	}()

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
	dreamLease.SetSegmentID(dreamNode.SegmentID)

	agreements, _ := e.store.ListAgreements(false)
	cognitions, _ := e.store.ListCognitions(false)
	prompt := persona.BuildDreamPrompt(persona.DreamInput{
		LastDreamAt:     dreamState.LastDreamAt,
		Agreements:      agreements,
		Cognitions:      cognitions,
		HistoryMessages: batchMsgs,
	})

	replyMsg, runErr := e.ExecuteSegmentTurn(withHeldTurnLease(ctx, dreamLease), dreamNode.SegmentID, prompt)
	defer func() {
		// Close dream slot without overriding dreamLease's release reason (released by outer defer).
		_ = e.closeSegmentSlotKeepLease(dreamNode.SegmentID, dreamLease)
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
		dreamReleaseReason = classifyTurnReleaseReason(e, dreamNode.SegmentID, ctx, runErr)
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

	dreamReleaseReason = ReleaseReasonSuccess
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
		var p struct {
			SegmentID string `json:"segment_id"`
			BranchRef string `json:"branch_ref"`
		}
		_ = decodeRawParams(req.Params, &p, false)
		bodyRef := firstNonEmptySegRef(p.SegmentID, p.BranchRef)
		idOrRef, bindErr := e.verifySegmentActionTarget(caller, targetID, bodyRef, "main")
		if bindErr != nil {
			return model.ActionInvokeResponse{}, bindErr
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
		bodyRef := firstNonEmptySegRef(in.SegmentID, in.BranchRef)
		resolved, bindErr := e.verifySegmentActionTarget(caller, targetID, bodyRef, "main")
		if bindErr != nil {
			return model.ActionInvokeResponse{}, bindErr
		}
		if in.SegmentID == "" && in.BranchRef == "" {
			in.SegmentID = resolved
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
		bodyRef := firstNonEmptySegRef(in.TargetSegmentID, in.TargetRef)
		resolved, bindErr := e.verifySegmentActionTarget(caller, targetID, bodyRef, "")
		if bindErr != nil {
			return model.ActionInvokeResponse{}, bindErr
		}
		if in.TargetSegmentID == "" && in.TargetRef == "" {
			in.TargetSegmentID = resolved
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
		bodyRef := firstNonEmptySegRef(in.SegmentID, in.BranchRef)
		resolved, bindErr := e.verifySegmentActionTarget(caller, targetID, bodyRef, "")
		if bindErr != nil {
			return model.ActionInvokeResponse{}, bindErr
		}
		if in.SegmentID == "" && in.BranchRef == "" {
			in.SegmentID = resolved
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
		bodyRef := firstNonEmptySegRef(in.SegmentID, in.BranchRef)
		resolved, bindErr := e.verifySegmentActionTarget(caller, targetID, bodyRef, "")
		if bindErr != nil {
			return model.ActionInvokeResponse{}, bindErr
		}
		if in.SegmentID == "" && in.BranchRef == "" {
			in.SegmentID = resolved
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
		bodyRef := firstNonEmptySegRef(in.SegmentID, in.BranchRef)
		resolved, bindErr := e.verifySegmentActionTarget(caller, targetID, bodyRef, "")
		if bindErr != nil {
			return model.ActionInvokeResponse{}, bindErr
		}
		if in.SegmentID == "" && in.BranchRef == "" {
			in.SegmentID = resolved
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
		bodyRef := firstNonEmptySegRef(in.SegmentID, in.BranchRef)
		resolved, bindErr := e.verifySegmentActionTarget(caller, targetID, bodyRef, "")
		if bindErr != nil {
			return model.ActionInvokeResponse{}, bindErr
		}
		if in.SegmentID == "" && in.BranchRef == "" {
			in.SegmentID = resolved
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
		bodyRef := firstNonEmptySegRef(in.SegmentID, in.BranchRef)
		resolved, bindErr := e.verifySegmentActionTarget(caller, targetID, bodyRef, "")
		if bindErr != nil {
			return model.ActionInvokeResponse{}, bindErr
		}
		if in.SegmentID == "" && in.BranchRef == "" {
			in.SegmentID = resolved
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
		resolved, bindErr := e.verifySegmentActionTarget(caller, targetID, in.SegmentID, "")
		if bindErr != nil {
			return model.ActionInvokeResponse{}, bindErr
		}
		if in.SegmentID == "" {
			in.SegmentID = resolved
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
		resolvedSrc, bindErr := e.verifySegmentActionTarget(caller, targetID, in.SourceSegmentID, "")
		if bindErr != nil {
			return model.ActionInvokeResponse{}, bindErr
		}
		if in.SourceSegmentID == "" {
			in.SourceSegmentID = resolvedSrc
		}
		// Always verify effective TargetRef (defaulting to "main") against AllowedObjects.
		if _, dstErr := e.verifySegmentActionTarget(caller, "", in.TargetRef, "main"); dstErr != nil {
			return model.ActionInvokeResponse{}, dstErr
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

func firstNonEmptySegRef(a, b string) string {
	if s := strings.TrimSpace(a); s != "" {
		return s
	}
	return strings.TrimSpace(b)
}

// verifySegmentActionTarget prevents AllowedObjects bypass on segment.* actions:
// 1. Rejects mismatched top-level targetID vs JSON body segment/branch identifier.
// 2. Re-verifies caller.AllowedObjects against the resolved canonical SegmentID and branch Ref.
func (e *Engine) verifySegmentActionTarget(caller model.CallerIdentity, topTargetID, bodyTarget, fallback string) (string, *ActionExecError) {
	top := strings.TrimSpace(topTargetID)
	body := strings.TrimSpace(bodyTarget)
	if top != "" && body != "" && top != body {
		return "", &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "target_mismatch",
			Message: fmt.Sprintf("request target_id %q does not match body target %q", top, body),
		}
	}
	effective := body
	if effective == "" {
		effective = top
	}
	if effective == "" {
		effective = fallback
	}
	if (caller.Kind == model.CallerAppView || caller.Kind == model.CallerReflexRule) && len(caller.AllowedObjects) > 0 && effective != "" {
		node, br, err := e.store.ResolveSegmentOrRef(effective)
		if err != nil {
			return "", translateStorageError(err)
		}
		allowed := slices.Contains(caller.AllowedObjects, effective) ||
			slices.Contains(caller.AllowedObjects, node.SegmentID) ||
			(br.Ref != "" && slices.Contains(caller.AllowedObjects, br.Ref))
		if !allowed {
			return "", &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "target_out_of_scope",
				Message: fmt.Sprintf("segment target %q (%s) is not in %s allowed objects", effective, node.SegmentID, caller.SourceLabel()),
			}
		}
	}
	return effective, nil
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
	isOwnUnboundTask := false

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
			isOwnUnboundTask = caller.Kind == model.CallerSegmentAttempt && caller.Scope.TaskID != "" && caller.Scope.TaskID == taskID && strings.TrimSpace(task.Workspace) == "" && strings.TrimSpace(parentNode.WorkspaceID) == ""
			if !isOwnUnboundTask && !e.callerAllowsWorkspace(caller, task.Workspace) {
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
	if (!isOwnUnboundTask || wsID != "") && !e.callerAllowsWorkspace(caller, wsID) {
		return model.SegmentForkResponse{}, SegmentAttemptGrant{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("cannot fork into workspace %q outside caller scope", wsID),
		}
	}
	isUnboundMasterFork := (isMaster || (caller.Kind == model.CallerSegmentAttempt && caller.Scope.Role == model.SegmentRoleMain && !caller.Scope.IsProjectRestricted())) && wsID == "" && strings.TrimSpace(parentNode.WorkspaceID) == "" && len(effectiveParentScope.AllowedProjects) == 0
	if ((!isOwnUnboundTask && !isUnboundMasterFork) || wsID != "") && effectiveParentScope.IsProjectRestricted() && !effectiveParentScope.AllowsProject(wsID) {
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
			if saved, sErr := e.store.SetSegmentMarkdownPathAtomic(createdNode.SegmentID, path); sErr == nil {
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
