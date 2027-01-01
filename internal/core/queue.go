package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

type masterMessagePayload struct {
	Workspace string `json:"workspace,omitempty"`
	MsgID     string `json:"msg_id"`
	Text      string `json:"text"`
}

type reminderFiredPayload struct {
	ReminderID  string    `json:"reminder_id"`
	TriggerID   string    `json:"trigger_id,omitempty"`
	ScheduledAt time.Time `json:"scheduled_at,omitempty"`
	Text        string    `json:"text"`
}

type dreamTickPayload struct {
	Force bool `json:"force"`
}

type rotateSegmentPayload struct {
	Reason string `json:"reason"`
	Force  bool   `json:"force"`
}

type systemEventPayload struct {
	Action string `json:"action"`
	Reason string `json:"reason,omitempty"`
}

const systemActionSwitchHarness = "switch_harness"

func (e *Engine) signalQueue() {
	select {
	case e.wakeQueue <- struct{}{}:
	default:
	}
}

func (e *Engine) signalTurn() {
	e.signalBranches()
	select {
	case e.wakeTurn <- struct{}{}:
	default:
	}
}

func (e *Engine) signalAllQueues() {
	e.signalQueue()
	e.signalTurn()
}

func (e *Engine) currentSegmentID() string {
	if e.store == nil {
		return ""
	}
	if seg, err := e.store.GetSegmentState(); err == nil {
		return seg.SegmentID
	}
	return ""
}

func (e *Engine) enqueueMasterMessage(msg model.HistoryMessage, text, cmdID, branch, workspace string) ([]model.Reminder, error) {
	reply := ""
	if branch == "main" {
		reply = msg.OwnerWords()
	}
	_, changed, err := e.store.EnqueueOwnerMessage(masterMessagePayload{MsgID: msg.ID, Text: text, Workspace: workspace}, msg.ID, msg.SegmentID, e.driverEpoch.Load(), branch, cmdID, reply)
	return changed, err
}

func (e *Engine) enqueueDreamTick(force bool) error {
	_, err := e.store.EnqueueWithMeta(
		model.QueueDreamTick,
		dreamTickPayload{
			Force: force,
		},
		"",
		model.WakeupRoleNonHuman,
		e.currentSegmentID(),
		e.driverEpoch.Load(),
	)
	if err != nil {
		return err
	}
	e.signalTurn()
	return nil
}

func (e *Engine) enqueueRotateSegment(reason string, force bool) error {
	_, err := e.store.EnqueueWithMeta(
		model.QueueRotateSegment,
		rotateSegmentPayload{
			Reason: reason,
			Force:  force,
		},
		"",
		model.WakeupRoleNonHuman,
		e.currentSegmentID(),
		e.driverEpoch.Load(),
	)
	if err != nil {
		return err
	}
	if force {
		e.signalTurn()
	} else {
		e.signalQueue()
	}
	return nil
}

func (e *Engine) enqueueSwitchHarness(reason string, targetEpoch uint64) error {
	if targetEpoch == 0 {
		targetEpoch = e.driverEpoch.Load()
	}
	_, err := e.store.EnqueueWithMeta(
		model.QueueSystemEvent,
		systemEventPayload{
			Action: systemActionSwitchHarness,
			Reason: reason,
		},
		"",
		model.WakeupRoleNonHuman,
		e.currentSegmentID(),
		targetEpoch,
	)
	if err != nil {
		return err
	}
	e.signalQueue()
	return nil
}

func isControlQueueItem(item model.QueueItem) bool { return queuedReflex(item) == runControl }

func isInferenceQueueItem(item model.QueueItem) bool {
	next := queuedReflex(item)
	return next != runControl && next != runBranch && next != matchRules
}

// queueLoop is the fast, non-blocking event-acknowledgement loop for control
// events (e.g. harness switches, lazy rotations) so they never stall behind
// long-running ACP model turns (P2-04).
func (e *Engine) queueLoop(ctx context.Context) {
	e.drainEvents(ctx, isControlQueueItem, e.wakeQueue)
}

func (e *Engine) factWorkerLoop(ctx context.Context) {
	e.drainEvents(ctx, func(it model.QueueItem) bool { return queuedReflex(it) == matchRules }, e.wakeFacts)
}

func (e *Engine) drainEvents(ctx context.Context, match func(model.QueueItem) bool, wake <-chan struct{}) {
	for {
		if ctx.Err() != nil {
			return
		}

		for {
			if ctx.Err() != nil {
				return
			}
			item, ok, err := e.store.ClaimNextMatching(match)
			if err != nil {
				e.emitError(fmt.Sprintf("claim life event: %v", err))
				break
			}
			if !ok {
				break
			}

			seq, seqErr := storage.ParseQueueSeq(item.ID)
			procErr := e.lifeLoop(ctx, item)
			e.finalizeQueueItem(ctx, seq, seqErr, procErr)
		}

		select {
		case <-ctx.Done():
			return
		case <-wake:
		}
	}
}

// Main conversation FIFO. Project branches, wait continuations and PR reviews
// use their own leases and do not queue behind a long foreground prompt.
func (e *Engine) turnWorkerLoop(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}

		for {
			if ctx.Err() != nil {
				return
			}
			mainSegID := ""
			if e.store != nil {
				if br, bOk, bErr := e.store.GetBranch("main"); bErr == nil && bOk && strings.TrimSpace(br.HeadSegmentID) != "" {
					mainSegID = strings.TrimSpace(br.HeadSegmentID)
				}
			}
			if mainSegID == "" {
				mainSegID = e.currentSegmentID()
			}
			harness := e.getConfig().Harness
			canRunBg := e.Concurrency().CanAdmitBackgroundForSegment(mainSegID, harness.Kind)
			// A fixed reminder has already been delivered. Its optional question
			// can wait without parking independent foreground owner messages.
			if d := e.EvaluateModelInvocation(string(harness.Kind), harness.Model, model.CallPurposeReminder, nil, mainSegID, "", nil); !d.Allowed {
				canRunBg = false
				_, _ = e.store.ParkPendingMatching(func(it model.QueueItem) bool { return it.Kind == model.QueueReminderFired }, d.Reason)
			}
			deferDream := e.Concurrency().ShouldDeferDream()
			item, ok, err := e.store.ClaimNextInferenceStrictFIFO(func(it model.QueueItem) bool {
				if !isInferenceQueueItem(it) {
					return false
				}
				// Never let background-only inference follow-ups or deferred dreams
				// head-of-line block master foreground messages or busy-loop when
				// the target main segment or background slots are busy (D146, V3-02).
				if queuedReflex(it) == runFollowUp && !canRunBg {
					return false
				}
				if queuedReflex(it) == runDreamPass && deferDream {
					return false
				}
				return true
			})
			if err != nil {
				e.emitError(fmt.Sprintf("claim inference queue item: %v", err))
				break
			}
			if !ok {
				break
			}

			seq, seqErr := storage.ParseQueueSeq(item.ID)
			if queuedReflex(item) == runMain {
				// Run master turns so a D163 passive preemption demoting S1 -> background
				// wakes turnWorkerLoop immediately to dispatch S2 on the reserved foreground slot,
				// while normal non-preempted turns remain strictly FIFO (waiting on doneCh).
				demotedCh := make(chan struct{})
				doneCh := make(chan struct{})
				var demoteOnce sync.Once
				var waitDriver atomic.Bool
				itemCtx := withTurnDemotedNotify(ctx, func() {
					demoteOnce.Do(func() { close(demotedCh) })
				})
				e.wg.Add(1)
				go func(it model.QueueItem, qSeq uint64, qSeqErr error) {
					defer e.wg.Done()
					defer close(doneCh)
					procErr := e.lifeLoop(itemCtx, it)
					if isWaitingDriverError(procErr) {
						waitDriver.Store(true)
						_, _ = e.store.ParkPendingMatching(isInferenceQueueItem, procErr.Error())
					}
					e.finalizeQueueItem(ctx, qSeq, qSeqErr, procErr)
					if procErr == nil {
						_, _ = e.store.ResumeWaitingMatching(isInferenceQueueItem)
					}
				}(item, seq, seqErr)

				stopDrain := false
				select {
				case <-doneCh:
					stopDrain = waitDriver.Load()
				case <-demotedCh:
					// Demoted S1 continues to finish in its background goroutine; immediately
					// loop to claim and run S2's foreground message on the reserved slot.
				case <-ctx.Done():
					return
				}
				if stopDrain {
					break
				}
				continue
			}

			procErr := e.lifeLoop(ctx, item)
			if item.Kind == model.QueueReminderFired && (errors.Is(procErr, ErrModelAutonomousForbidden) || errors.Is(procErr, ErrModelPolicyBlocked)) {
				e.finalizeQueueItem(ctx, seq, seqErr, procErr)
				continue
			}
			if isWaitingDriverError(procErr) {
				// Park any remaining pending inference items BEFORE finalizing/parking
				// seq so a concurrent NotifyDriverAvailable() observing seq in
				// QueueWaitingDriver can never have its newly resumed item re-parked.
				_, _ = e.store.ParkPendingMatching(isInferenceQueueItem, procErr.Error())
			}
			e.finalizeQueueItem(ctx, seq, seqErr, procErr)

			if isWaitingDriverError(procErr) {
				break
			}
			if errors.Is(procErr, errBackgroundSlotDeferred) {
				// Avoid tight re-claim loop if background/segment became busy right at dispatch;
				// ConcurrencyManager.onSlotFreed wakes turnWorkerLoop on release.
				if !e.Concurrency().CanAdmitBackgroundForSegment(mainSegID, e.getConfig().Harness.Kind) {
					break
				}
			}
			if procErr == nil {
				// A previously parked item succeeded: resume any remaining parked
				// items so they drain in strict FIFO order.
				_, _ = e.store.ResumeWaitingMatching(isInferenceQueueItem)
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-e.wakeTurn:
		}
	}
}

func (e *Engine) finalizeQueueItem(ctx context.Context, seq uint64, seqErr error, procErr error) {
	if seqErr == nil {
		switch {
		case procErr == nil:
			_ = e.store.MarkQueueDone(seq)
		case errors.Is(procErr, errQueueItemCancelled):
			_ = e.store.CancelQueueItem(seq, "withdrawn_by_master")
		case errors.Is(procErr, errStaleBeforeDispatch):
			// Harness switched before the prompt was ever dispatched: safely
			// requeue for the new driver without polluting QueueCancelled.
			_ = e.store.RequeueItem(seq)
			e.signalTurn()
		case errors.Is(procErr, errBackgroundSlotDeferred):
			// Background slot became saturated before dispatch: requeue cleanly without
			// spinning; ConcurrencyManager.onSlotFreed signals turnWorkerLoop on release.
			_ = e.store.RequeueItem(seq)
		case errors.Is(procErr, ErrStaleTurnEpoch):
			// Harness switched mid-turn after prompt dispatch: do not mark
			// QueueCancelled (which is reserved for user withdrawal) so the
			// unanswered master message remains visible in new-segment history.
			_ = e.store.MarkQueueFailed(seq, "stale_driver_epoch")
		case isWaitingDriverError(procErr):
			_ = e.store.ParkQueueItem(seq, procErr.Error())
		case ctx != nil && ctx.Err() != nil:
			// Graceful or interrupted shutdown: leave item in QueueProcessing so
			// startup RecoverProcessingWithEvidence reconciles it accurately.
		default:
			_ = e.store.MarkQueueFailed(seq, procErr.Error())
		}
	}
	e.emitStatusChanged()
}

func (e *Engine) isQueueItemCancelled(seq uint64) bool {
	if e.store == nil || seq == 0 {
		return false
	}
	item, ok, err := e.store.GetQueueItem(seq)
	if err != nil || !ok {
		return false
	}
	return item.Status == model.QueueCancelled
}

func (e *Engine) processQueueItem(ctx context.Context, item model.QueueItem) error {
	seq, seqErr := storage.ParseQueueSeq(item.ID)
	if seqErr == nil && e.isQueueItemCancelled(seq) {
		return errQueueItemCancelled
	}

	next := queuedReflex(item)
	switch next {
	case runMain, runBranch:
		var p masterMessagePayload
		if err := json.Unmarshal([]byte(item.Payload), &p); err != nil {
			// Fallback to raw text if payload was not JSON.
			p.Text = item.Payload
			p.MsgID = item.RefID
		}
		if p.MsgID == "" {
			p.MsgID = item.RefID
		}
		if next == runBranch {
			return e.deliverBranch(ctx, item, p.Text, seq)
		}
		return e.deliverTurn(ctx, "master", p.MsgID, p.Text, p.Workspace, seq, item.Attempts)

	case runFollowUp:
		var p reminderFiredPayload
		if err := json.Unmarshal([]byte(item.Payload), &p); err != nil {
			p.Text = item.Payload
			p.ReminderID = item.RefID
		}
		// Re-verify live reminder and trigger status before running any
		// inference follow-up so pause/cancel blocks stale queued items (P2-05).
		if strings.TrimSpace(p.ReminderID) != "" && e.store != nil {
			rem, found, err := e.store.GetReminder(p.ReminderID)
			if err != nil {
				return err
			}
			if !found || !rem.NeedsInference || rem.Status == model.ReminderPaused || rem.Status == model.ReminderCancelled || rem.Status == model.ReminderSatisfied {
				return errQueueItemCancelled
			}
		}
		if strings.TrimSpace(p.TriggerID) != "" && e.store != nil {
			tr, found, err := e.store.GetReminderTrigger(p.TriggerID)
			if err != nil {
				return err
			}
			if !found || tr.ReminderID != p.ReminderID || tr.Status == model.ReminderTriggerSkipped {
				return errQueueItemCancelled
			}
		}
		return e.deliverTurn(ctx, "reminder", "", p.Text, "", seq, item.Attempts)

	case runDreamPass:
		defer e.dreamQueued.Store(false)
		var p dreamTickPayload
		_ = json.Unmarshal([]byte(item.Payload), &p)
		_, err := e.runDream(ctx, p.Force)
		if err != nil {
			e.emitError(fmt.Sprintf("dream pass failed: %v", err))
		}
		return err

	case runHandoff, runControl:
		if item.Kind == model.QueueSystemEvent {
			return e.applySystemEvent(item)
		}
		var p rotateSegmentPayload
		if err := json.Unmarshal([]byte(item.Payload), &p); err != nil {
			p.Reason = strings.TrimSpace(item.Payload)
			p.Force = true
		}
		if p.Reason == "" {
			p.Reason = "manual_rotate"
		}
		_, err := e.rotateNow(ctx, p.Reason, p.Force)
		if err != nil {
			e.emitError(fmt.Sprintf("segment rotate failed: %v", err))
		}
		return err

	case matchRules:
		return e.matchLifeFact(ctx, item)
	default:
		return fmt.Errorf("core: unknown queue item kind %q", item.Kind)
	}
}

func (e *Engine) applySystemEvent(item model.QueueItem) error {
	var p systemEventPayload
	if err := json.Unmarshal([]byte(item.Payload), &p); err != nil {
		return fmt.Errorf("core: decode system queue payload: %w", err)
	}
	switch p.Action {
	case systemActionSwitchHarness:
		return e.handleSwitchHarness(p.Reason, item.AttemptEpoch)
	default:
		return nil
	}
}
