package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

var (
	// ErrTurnYielded signals that an active inference turn intentionally yielded
	// its concurrency slot after durably persisting a WaitTicket (P3-03, D146).
	ErrTurnYielded = errors.New("core: turn yielded active slot to wait ticket")
	// ErrWaitTicketNotFound indicates the requested wait ticket ID does not exist.
	ErrWaitTicketNotFound = errors.New("core: wait ticket not found")
	// ErrWaitTicketCancelled indicates the ticket or owning waiter is cancelled.
	ErrWaitTicketCancelled = errors.New("core: wait ticket or waiter is cancelled")
)

// WaitTicketManager coordinates P3-03 wait-ticket resumption lifecycles,
// cancellation hooks, model-availability toggles, and deterministic completion
// signalling without holding locks across bbolt or ACP calls.
type WaitTicketManager struct {
	mu               sync.Mutex
	closed           bool
	autoResume       bool
	modelUnavailable atomic.Bool
	inFlight         map[string]context.CancelFunc
	doneByTicket     map[string]chan struct{}
	retryNotBefore   map[string]time.Time
	wg               sync.WaitGroup
}

func newWaitTicketManager() *WaitTicketManager {
	return &WaitTicketManager{
		autoResume:     true,
		inFlight:       make(map[string]context.CancelFunc),
		doneByTicket:   make(map[string]chan struct{}),
		retryNotBefore: make(map[string]time.Time),
	}
}

func (m *WaitTicketManager) isAutoResume() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.autoResume
}

func (m *WaitTicketManager) setAutoResume(enabled bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.autoResume = enabled
	m.mu.Unlock()
}

func (m *WaitTicketManager) beginInFlight(ticketID string, cancel context.CancelFunc) (chan struct{}, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, false
	}
	if _, exists := m.inFlight[ticketID]; exists {
		return m.doneByTicket[ticketID], false
	}
	m.inFlight[ticketID] = cancel
	ch := make(chan struct{})
	m.doneByTicket[ticketID] = ch
	m.wg.Add(1)
	return ch, true
}

func (m *WaitTicketManager) finishInFlight(ticketID string, ch chan struct{}) {
	m.mu.Lock()
	delete(m.inFlight, ticketID)
	if cur, ok := m.doneByTicket[ticketID]; ok && cur == ch {
		close(ch)
	}
	m.mu.Unlock()
	m.wg.Done()
}

func (m *WaitTicketManager) cancelTicket(ticketID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	cancel := m.inFlight[ticketID]
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *WaitTicketManager) doneChan(ticketID string) <-chan struct{} {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.doneByTicket[ticketID]
}

func (m *WaitTicketManager) isInFlight(ticketID string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.inFlight[ticketID]
	return ok
}

func (m *WaitTicketManager) setRetryNotBefore(ticketID string, next time.Time) {
	if m == nil || strings.TrimSpace(ticketID) == "" {
		return
	}
	m.mu.Lock()
	if m.retryNotBefore == nil {
		m.retryNotBefore = make(map[string]time.Time)
	}
	if next.IsZero() {
		delete(m.retryNotBefore, ticketID)
	} else {
		m.retryNotBefore[ticketID] = next
	}
	m.mu.Unlock()
}

func (m *WaitTicketManager) canRetryAt(ticketID string, now time.Time) bool {
	if m == nil {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if next, ok := m.retryNotBefore[ticketID]; ok && now.Before(next) {
		return false
	}
	return true
}

// Close cancels all in-flight wait-ticket resume goroutines and prevents new ones.
func (m *WaitTicketManager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.closed = true
	cancels := make([]context.CancelFunc, 0, len(m.inFlight))
	for _, fn := range m.inFlight {
		if fn != nil {
			cancels = append(cancels, fn)
		}
	}
	m.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

// Wait blocks until all in-flight wait-ticket resume goroutines have exited.
func (m *WaitTicketManager) Wait() {
	if m == nil {
		return
	}
	m.wg.Wait()
}

func (e *Engine) waitTicketMgr() *WaitTicketManager {
	if e == nil {
		return newWaitTicketManager()
	}
	if e.waitTickets != nil {
		return e.waitTickets
	}
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()
	if e.waitTickets == nil {
		e.waitTickets = newWaitTicketManager()
	}
	return e.waitTickets
}

// SetWaitTicketAutoResume controls whether winning wait deliveries automatically
// launch asynchronous resumption. Enabled by default; disabling allows callers
// or tests to drive ResumeWaitTicket explicitly or inject post-wakeup restarts.
func (e *Engine) SetWaitTicketAutoResume(enabled bool) {
	e.waitTicketMgr().setAutoResume(enabled)
}

// SetWaitResumeModelAvailable toggles whether a model is currently available for
// wait-ticket resumption (complementary to standalone mode, harness availability,
// and P2-08 policy). When false, woken tickets preserve pending_judgment durably.
func (e *Engine) SetWaitResumeModelAvailable(available bool) {
	e.waitTicketMgr().modelUnavailable.Store(!available)
}

// PrepareWaitTicket pre-allocates and persists a WaitTicket in pending_arm state
// ("先发号、后派发") before launching an asynchronous external check or child task.
func (e *Engine) PrepareWaitTicket(req model.WaitTicketRegisterRequest) (model.WaitTicket, error) {
	if err := e.ensureRunning(); err != nil {
		return model.WaitTicket{}, err
	}
	ticket, err := e.buildWaitTicketFromRequest(req)
	if err != nil {
		return model.WaitTicket{}, err
	}
	saved, err := e.store.PrepareWaitTicketAtomic(ticket)
	if err != nil {
		if errors.Is(err, storage.ErrWaitTicketCancelled) {
			return model.WaitTicket{}, fmt.Errorf("%w: %v", ErrWaitTicketCancelled, err)
		}
		return model.WaitTicket{}, err
	}
	return saved, nil
}

// RegisterAndYieldWait durably persists follow-up responsibility (WaitTicket +
// segment checkpoint + task waiting state) BEFORE yielding the waiter's active
// P3-02 inference turn slot, and atomically pairs any result that arrived before
// registration completed (zero missed wakeups, zero double wakeups).
func (e *Engine) RegisterAndYieldWait(
	ctx context.Context,
	req model.WaitTicketRegisterRequest,
	lease *TurnLease,
) (model.WaitTicketRegisterResponse, error) {
	if err := e.ensureRunning(); err != nil {
		return model.WaitTicketRegisterResponse{}, err
	}
	ticket, err := e.buildWaitTicketFromRequest(req)
	if err != nil {
		return model.WaitTicketRegisterResponse{}, err
	}

	// Step 1 (CRITICAL INVARIANT): Persist responsibility, checkpoint, and early-receipt
	// pairing atomically in bbolt BEFORE yielding any concurrency slot!
	armRes, err := e.store.ArmWaitTicketAtomic(ticket)
	if err != nil {
		return model.WaitTicketRegisterResponse{}, err
	}

	resp := model.WaitTicketRegisterResponse{
		Ticket:             armRes.Ticket,
		PairedEarlyReceipt: armRes.PairedEarlyReceipt,
		TriggeredWakeup:    armRes.TriggeredWakeup,
		AlreadyTerminal:    armRes.AlreadyTerminal,
		CancelledBeforeArm: armRes.CancelledBeforeArm,
	}

	// Step 2: Only AFTER responsibility is safely committed in bbolt, yield the
	// waiter's active inference turn slot so queued tasks (e.g. Task B in V3-03)
	// can immediately acquire the freed slot and run to completion.
	if req.ShouldYieldActiveSlot() {
		released := 0
		if lease != nil {
			if !lease.Released() {
				released = 1
			}
			lease.Release(ReleaseReasonYielded)
		} else if armRes.Ticket.SegmentID != "" {
			released = e.Concurrency().ReleaseSegmentLeases(armRes.Ticket.SegmentID, ReleaseReasonYielded)
		}
		if req.CancelInFlightTurn && armRes.Ticket.SegmentID != "" {
			_, _ = e.cancelSegmentSlotTurn(armRes.Ticket.SegmentID)
		}
		if !resp.CancelledBeforeArm {
			if updated, yErr := e.store.MarkWaitTicketSlotYieldedAtomic(armRes.Ticket.TicketID, e.now()); yErr == nil {
				resp.Ticket = updated
			}
		}
		resp.SlotYielded = true
		resp.ReleasedLeases = released
		e.EnforceIdleResidentLimit()
	}

	e.syncWaitTicketTaskCache(resp.Ticket.TaskID)
	if resp.Ticket.TargetKind == model.WaitTargetChildTask && resp.Ticket.Status == model.WaitTicketStatusArmed {
		if paired := e.matchCompletedChild(ctx, resp.Ticket); paired != nil {
			resp.Ticket = *paired
			resp.TriggeredWakeup = paired.WakeupCount == 1
			// Delivery already scheduled the unique continuation.
			e.emitStatusChanged()
			return resp, nil
		}
	}
	e.emitStatusChanged()

	// Step 3: If an early receipt already paired atomically during registration
	// (or deadline had already elapsed), trigger the SINGLE effective wakeup!
	if resp.TriggeredWakeup {
		e.dispatchWaitTicketWakeup(resp.Ticket)
	}

	return resp, nil
}

// DeliverWaitResult correlates an external check, master input, or child task
// result with its WaitTicket (or durably buffers it if arriving before wait
// registration). Strictly one outcome wins competition; duplicates, stale
// versions, and expired/late receipts are retained as read-only evidence only.
func (e *Engine) DeliverWaitResult(ctx context.Context, req model.WaitResultDelivery) (model.WaitResultDeliveryResponse, error) {
	if err := e.ensureRunning(); err != nil {
		return model.WaitResultDeliveryResponse{}, err
	}
	in := waitReceipt{delivery: req}
	err := e.lifeLoop(ctx, &in)
	return in.result, err
}

func (e *Engine) acceptWaitResult(req model.WaitResultDelivery) (model.WaitResultDeliveryResponse, error) {
	outcome, err := e.store.DeliverWaitResultAtomic(req)
	if err != nil {
		return model.WaitResultDeliveryResponse{}, err
	}

	resp := model.WaitResultDeliveryResponse{
		Ticket:             outcome.Ticket,
		EarlyReceipt:       outcome.EarlyReceipt,
		Accepted:           outcome.Accepted,
		BufferedEarly:      outcome.BufferedEarly,
		Duplicate:          outcome.Duplicate,
		TriggeredWakeup:    outcome.TriggeredWakeup,
		TimedOutOnDelivery: outcome.TimedOutOnDelivery,
		Disposition:        outcome.Disposition,
		Reason:             outcome.Reason,
	}

	if outcome.Ticket != nil {
		e.syncWaitTicketTaskCache(outcome.Ticket.TaskID)
	}
	if outcome.TriggeredWakeup && outcome.Ticket != nil {
		e.dispatchWaitTicketWakeup(*outcome.Ticket)
	}
	return resp, nil
}

// CancelWaitTicket cancels a wait ticket permanently so it never resurrects
// across restarts or late deliveries, and stops any unstarted pending resume.
func (e *Engine) CancelWaitTicket(ticketID, reason string) (model.WaitTicketCancelResponse, error) {
	if err := e.ensureRunning(); err != nil {
		return model.WaitTicketCancelResponse{}, err
	}
	res, err := e.store.CancelWaitTicketAtomic(ticketID, reason, "core:cancel")
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return model.WaitTicketCancelResponse{}, ErrWaitTicketNotFound
		}
		return model.WaitTicketCancelResponse{}, err
	}

	if res.Ticket.WakeupID != "" {
		e.Concurrency().CancelQueuedByRef(res.Ticket.WakeupID)
	}
	e.waitTicketMgr().cancelTicket(res.Ticket.TicketID)
	e.syncWaitTicketTaskCache(res.Ticket.TaskID)
	e.emitStatusChanged()

	return model.WaitTicketCancelResponse{
		Ticket:               res.Ticket,
		Cancelled:            res.Cancelled,
		AlreadyCancelled:     res.AlreadyCancelled,
		AlreadyTerminal:      res.AlreadyTerminal,
		StoppedPendingResume: res.StoppedPendingResume,
	}, nil
}

func (e *Engine) cancelWaitTicketsForOwner(taskID, segmentID, reason string) {
	if e == nil || e.store == nil {
		return
	}
	affected, err := e.store.CancelWaitTicketsByOwnerAtomic(taskID, segmentID, reason, "core:owner_cancel")
	if err != nil || len(affected) == 0 {
		return
	}
	mgr := e.waitTicketMgr()
	for _, t := range affected {
		if t.WakeupID != "" {
			e.Concurrency().CancelQueuedByRef(t.WakeupID)
		}
		mgr.cancelTicket(t.TicketID)
	}
}

// CheckDueWaitTickets scans open wait tickets against now (using Core's
// controllable clock), closes any expired tickets with single-winner timeout
// arbitration, triggers timeout wakeups when configured, and retries any
// previously reverted pending resumes whose segment is now eligible.
func (e *Engine) CheckDueWaitTickets(ctx context.Context, now time.Time) ([]model.WaitTicket, error) {
	if e == nil || e.store == nil {
		return nil, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if now.IsZero() {
		now = e.now()
	}
	due, pending, err := e.store.WaitTicketWork(now)
	if err != nil {
		return nil, err
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !due {
		if len(pending) != 0 {
			e.dispatchEligiblePendingWaitResumes(now, pending)
		}
		return nil, nil
	}
	expired, err := e.store.ExpireDueWaitTicketsAtomic(now)
	if err != nil {
		return expired, err
	}
	for _, t := range expired {
		e.syncWaitTicketTaskCache(t.TaskID)
		e.dispatchWaitTicketWakeup(t)
	}
	if len(expired) > 0 {
		e.emitStatusChanged()
	}
	if e.waitTicketMgr().isAutoResume() && !e.isShuttingDown() {
		tickets, err := e.store.ListWaitTickets(model.WaitTicketFilter{
			Statuses: []model.WaitTicketStatus{model.WaitTicketStatusFulfilled, model.WaitTicketStatusTimedOut},
		})
		if err != nil {
			return expired, err
		}
		e.dispatchEligiblePendingWaitResumes(now, tickets)
	}
	return expired, nil
}

func (e *Engine) dispatchEligiblePendingWaitResumes(now time.Time, tickets []model.WaitTicket) {
	if e == nil || e.store == nil || !e.waitTicketMgr().isAutoResume() || e.isShuttingDown() {
		return
	}
	mgr := e.waitTicketMgr()
	for _, t := range tickets {
		if t.ResumeStatus != model.WaitResumePending || t.WakeupCount != 1 {
			continue
		}
		if mgr.isInFlight(t.TicketID) || !mgr.canRetryAt(t.TicketID, now) {
			continue
		}
		if node, _, rErr := e.resolveActiveWaitTargetSegment(t); rErr == nil {
			if node.Status == model.SegmentStatusPaused {
				continue
			}
		}
		e.dispatchWaitTicketWakeup(t)
	}
}

func (e *Engine) resumePendingWaitTicketsForSegment(segmentID string) {
	if e == nil || e.store == nil || !e.waitTicketMgr().isAutoResume() || e.isShuttingDown() {
		return
	}
	segID := strings.TrimSpace(segmentID)
	if segID == "" {
		return
	}
	tickets, err := e.store.ListWaitTickets(model.WaitTicketFilter{
		SegmentID: segID,
		Statuses:  []model.WaitTicketStatus{model.WaitTicketStatusFulfilled, model.WaitTicketStatusTimedOut},
	})
	if err != nil || len(tickets) == 0 {
		return
	}
	mgr := e.waitTicketMgr()
	for _, t := range tickets {
		if t.ResumeStatus != model.WaitResumePending || t.WakeupCount != 1 {
			continue
		}
		mgr.setRetryNotBefore(t.TicketID, time.Time{})
		e.dispatchWaitTicketWakeup(t)
	}
}

func (e *Engine) checkDueWaitTickets(ctx context.Context, now time.Time) {
	if _, err := e.CheckDueWaitTickets(ctx, now); err != nil && (ctx == nil || ctx.Err() == nil) {
		e.emitError("check wait tickets: " + err.Error())
	}
}

// ReconcileWaitTicketsOnStartup reconciles all persisted wait tickets across
// Core restarts (before/after registration and before/after wakeup):
//   - Cancelled waits NEVER resurrect.
//   - Interrupted pending_arm tickets promote cleanly or pair with durable early receipts.
//   - Downtime-expired waits close as timed_out without accepting stale results.
//   - Woken tickets whose turn already finished on disk reconcile to completed (0 duplicates).
//   - Woken tickets whose turn did not yet finish dispatch ONCE (or park as pending_judgment).
func (e *Engine) ReconcileWaitTicketsOnStartup(ctx context.Context) (storage.WaitTicketStartupReconcileReport, error) {
	if e == nil || e.store == nil {
		return storage.WaitTicketStartupReconcileReport{}, nil
	}
	report, err := e.store.ReconcileWaitTicketsForStartupAtomic(e.now(), e.hasConfirmedWaitWakeupOnDisk)
	if err != nil {
		return report, err
	}
	if e.waitTicketMgr().isAutoResume() {
		for _, t := range report.PendingResumes {
			e.dispatchWaitTicketWakeup(t)
		}
		for _, t := range report.PendingJudgments {
			// Re-evaluate pending judgments on startup: if a model is now available,
			// resume once; if still unavailable, keep parked durably.
			if avail, _, _ := e.checkWaitResumeModelAvailable(t); avail {
				e.dispatchWaitTicketWakeup(t)
			}
		}
	}
	return report, nil
}

// DrainPendingWaitJudgments attempts to resume all durable pending_judgment wait
// tickets once a model becomes available again.
func (e *Engine) DrainPendingWaitJudgments(ctx context.Context) ([]model.WaitTicketResumeResult, error) {
	if err := e.ensureRunning(); err != nil {
		return nil, err
	}
	tickets, err := e.store.ListWaitTickets(model.WaitTicketFilter{
		Statuses: []model.WaitTicketStatus{model.WaitTicketStatusFulfilled, model.WaitTicketStatusTimedOut},
	})
	if err != nil {
		return nil, err
	}
	var results []model.WaitTicketResumeResult
	for _, t := range tickets {
		if t.ResumeStatus != model.WaitResumePendingJudgment {
			continue
		}
		res, rErr := e.ResumeWaitTicket(ctx, t.TicketID)
		if rErr != nil {
			return results, rErr
		}
		results = append(results, res)
	}
	return results, nil
}

// ResumeWaitTicket executes the single post-wakeup resumption for ticketID:
//   - Rejects cancelled/already-completed tickets with zero turns.
//   - When no model is available, preserves a durable WaitPendingJudgment without
//     dropping responsibility or fabricating a reply.
//   - Acquires a background slot from P3-02 ConcurrencyManager (never preempting
//     foreground), restores the original segment via RestoreSession (or rotates
//     via core-checkpoint when restore is unsupported), executes exactly ONE turn,
//     and commits completion atomically.
func (e *Engine) ResumeWaitTicket(ctx context.Context, ticketID string) (model.WaitTicketResumeResult, error) {
	if err := e.ensureRunning(); err != nil {
		return model.WaitTicketResumeResult{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	in := waitResume{id: ticketID}
	err := e.lifeLoop(ctx, &in)
	return in.result, err
}

func (e *Engine) resumeWait(ctx context.Context, ticketID string) (model.WaitTicketResumeResult, error) {
	ticket, found, err := e.store.GetWaitTicket(ticketID)
	if err != nil {
		return model.WaitTicketResumeResult{}, err
	}
	if !found {
		return model.WaitTicketResumeResult{}, ErrWaitTicketNotFound
	}
	if ticket.Status == model.WaitTicketStatusCancelled {
		return model.WaitTicketResumeResult{Ticket: ticket, SkippedReason: "ticket_cancelled"}, nil
	}
	if ticket.Status != model.WaitTicketStatusFulfilled && ticket.Status != model.WaitTicketStatusTimedOut {
		return model.WaitTicketResumeResult{Ticket: ticket, SkippedReason: "ticket_not_woken"}, nil
	}
	if ticket.ResumeStatus == model.WaitResumeCompleted {
		return model.WaitTicketResumeResult{
			Ticket:          ticket,
			ResumeSegmentID: ticket.ResumeSegmentID,
			ResumeMethod:    ticket.ResumeMethod,
			SkippedReason:   "already_completed",
		}, nil
	}
	if ticket.ResumeStatus == model.WaitResumeSkipped {
		return model.WaitTicketResumeResult{Ticket: ticket, SkippedReason: "resume_skipped"}, nil
	}

	// On-disk idempotency guard: if a prior turn already confirmed on disk before
	// a crash, reconcile directly to completed without running a second turn.
	if confirmed, msgID := e.hasConfirmedWaitWakeupOnDisk(ticket); confirmed {
		completed, cErr := e.store.CompleteWaitTicketResumeAtomic(ticket.TicketID, firstNonEmptyString(ticket.ResumeSegmentID, ticket.SegmentID), firstNonEmptyString(ticket.ResumeMethod, "disk_reconciled"), msgID)
		if cErr != nil {
			return model.WaitTicketResumeResult{}, cErr
		}
		e.syncWaitTicketTaskCache(completed.TaskID)
		return model.WaitTicketResumeResult{
			Ticket:          completed,
			ResumeSegmentID: completed.ResumeSegmentID,
			ResumeMethod:    completed.ResumeMethod,
			SkippedReason:   "already_confirmed_on_disk",
		}, nil
	}

	// Model-free / unavailable-model guard: preserve durable pending judgment
	// instead of dropping responsibility or fabricating an inference turn.
	if avail, reasonCode, reasonDetail := e.checkWaitResumeModelAvailable(ticket); !avail {
		parked, judgment, pErr := e.store.ParkWaitTicketPendingJudgmentAtomic(ticket.TicketID, reasonCode, reasonDetail)
		if pErr != nil {
			return model.WaitTicketResumeResult{}, pErr
		}
		e.syncWaitTicketTaskCache(parked.TaskID)
		e.emitStatusChanged()
		jCopy := judgment
		return model.WaitTicketResumeResult{
			Ticket:                parked,
			ExecutedTurn:          false,
			ParkedPendingJudgment: true,
			PendingJudgment:       &jCopy,
			ResumeMethod:          "pending_judgment",
		}, nil
	}

	// Verify caller context BEFORE claiming the ticket in bbolt so a cancelled or
	// timed-out caller ctx never transitions pending_judgment/pending into in_progress
	// or mistakenly marks the responsibility skipped.
	if err := ctx.Err(); err != nil {
		return model.WaitTicketResumeResult{Ticket: ticket}, err
	}

	prevResumeStatus := ticket.ResumeStatus
	if prevResumeStatus != model.WaitResumePendingJudgment {
		prevResumeStatus = model.WaitResumePending
	}

	// Atomically claim the single resume execution in bbolt (CAS).
	claimedTicket, claimed, err := e.store.ClaimWaitTicketResumeAtomic(ticket.TicketID, ticket.WakeupID)
	if err != nil {
		return model.WaitTicketResumeResult{}, err
	}
	if !claimed {
		return model.WaitTicketResumeResult{
			Ticket:        claimedTicket,
			SkippedReason: "claim_not_acquired",
		}, nil
	}
	ticket = claimedTicket

	// Re-check shutdown, authoritative ticket/waiter cancellation, model unavailability,
	// or transient/caller error on failure paths. Caller-side ctx cancellation NEVER
	// drops responsibility (reverts to prevResumeStatus instead of skipped).
	revertOrPark := func(runErr error) (model.WaitTicketResumeResult, error) {
		if e.isShuttingDown() {
			reverted, _ := e.store.RevertWaitTicketResumeAtomic(ticket.TicketID, prevResumeStatus)
			return model.WaitTicketResumeResult{Ticket: reverted, SkippedReason: "engine_shutting_down"}, runErr
		}
		if latest, ok, _ := e.store.GetWaitTicket(ticket.TicketID); ok && (latest.Status == model.WaitTicketStatusCancelled || latest.ResumeStatus == model.WaitResumeSkipped) {
			e.syncWaitTicketTaskCache(latest.TaskID)
			return model.WaitTicketResumeResult{Ticket: latest, SkippedReason: "cancelled_during_resume"}, nil
		}
		if errors.Is(runErr, storage.ErrSegmentSealed) {
			// Explicitly sealed without a rotated successor: stop retrying permanently.
			if _, hasSucc, _ := e.store.FindRotatedSuccessorSegment(firstNonEmptyString(ticket.ResumeSegmentID, ticket.SegmentID)); !hasSucc {
				skipped, _ := e.store.RevertWaitTicketResumeAtomic(ticket.TicketID, model.WaitResumeSkipped)
				e.syncWaitTicketTaskCache(skipped.TaskID)
				return model.WaitTicketResumeResult{Ticket: skipped, SkippedReason: "segment_sealed"}, nil
			}
		}
		if isWaitModelUnavailableError(runErr) {
			reasonCode := "model_unavailable"
			if errors.Is(runErr, ErrQuotaExhausted) {
				reasonCode = "quota_exhausted"
			} else if errors.Is(runErr, ErrModelPolicyBlocked) || errors.Is(runErr, ErrModelAutonomousForbidden) {
				reasonCode = "model_policy_blocked"
			}
			parked, judgment, pErr := e.store.ParkWaitTicketPendingJudgmentAtomic(ticket.TicketID, reasonCode, runErr.Error())
			if pErr != nil {
				return model.WaitTicketResumeResult{}, pErr
			}
			e.syncWaitTicketTaskCache(parked.TaskID)
			e.emitStatusChanged()
			jCopy := judgment
			return model.WaitTicketResumeResult{
				Ticket:                parked,
				ParkedPendingJudgment: true,
				PendingJudgment:       &jCopy,
				ResumeMethod:          "pending_judgment",
			}, nil
		}
		// Transient failure or caller-ctx cancel: preserve responsibility by reverting
		// to prevResumeStatus (pending / pending_judgment), NEVER permanently skipped.
		reverted, _ := e.store.RevertWaitTicketResumeAtomic(ticket.TicketID, prevResumeStatus)
		if !errors.Is(runErr, context.Canceled) && !errors.Is(runErr, context.DeadlineExceeded) {
			e.waitTicketMgr().setRetryNotBefore(ticket.TicketID, e.now().Add(time.Second))
		}
		return model.WaitTicketResumeResult{Ticket: reverted}, runErr
	}

	// Acquire a background slot through P3-02 ConcurrencyManager.
	// Per D146/D163, wait-ticket wakeups are non-human callbacks and NEVER preempt foreground.
	cfg := e.getConfig()
	node, br, rotatedToSucc, rErr := e.resolveActiveWaitTargetSegmentWithFlag(ticket)
	if rErr != nil {
		return revertOrPark(rErr)
	}
	if node.Status == model.SegmentStatusCancelled {
		skipped, _ := e.store.RevertWaitTicketResumeAtomic(ticket.TicketID, model.WaitResumeSkipped)
		e.syncWaitTicketTaskCache(skipped.TaskID)
		return model.WaitTicketResumeResult{Ticket: skipped, SkippedReason: "segment_cancelled"}, nil
	}
	if node.Status == model.SegmentStatusSealed {
		skipped, _ := e.store.RevertWaitTicketResumeAtomic(ticket.TicketID, model.WaitResumeSkipped)
		e.syncWaitTicketTaskCache(skipped.TaskID)
		return model.WaitTicketResumeResult{Ticket: skipped, SkippedReason: "segment_sealed"}, nil
	}
	if rotatedToSucc {
		ticket.ResumeSegmentID = node.SegmentID
		if ticket.ResumeMethod == "" {
			ticket.ResumeMethod = "checkpoint_rotate"
		}
		_ = e.store.UpdateWaitTicketResumeTargetAtomic(ticket.TicketID, node.SegmentID, ticket.ResumeMethod)
	}

	harness := firstNonEmptyHarness(ticket.Harness, node.ActualHarness, node.Harness, cfg.Harness.Kind)
	prio := ticket.Priority
	if prio == 0 {
		prio = PriorityNormal
	}
	lease, leaseErr := e.Concurrency().AcquireTurnSlot(ctx, TurnAcquireRequest{
		RefID:       ticket.WakeupID,
		SegmentID:   node.SegmentID,
		BranchRef:   firstNonEmptyString(ticket.BranchRef, br.Ref),
		TaskID:      ticket.TaskID,
		Harness:     harness,
		SlotClass:   TurnSlotBackground,
		WakeupRole:  model.WakeupRoleNonHuman,
		EventSource: "wait_ticket_wakeup",
		Priority:    prio,
		AllowQueue:  true,
	})
	if leaseErr != nil {
		return revertOrPark(leaseErr)
	}
	releaseReason := ReleaseReasonError
	defer func() {
		lease.Release(releaseReason)
	}()

	// Re-verify ticket and segment cancellation AFTER acquiring the slot,
	// before touching any ACP process or issuing a prompt.
	if latest, ok, lErr := e.store.GetWaitTicket(ticket.TicketID); lErr == nil && ok {
		if latest.Status == model.WaitTicketStatusCancelled || latest.ResumeStatus == model.WaitResumeSkipped {
			releaseReason = ReleaseReasonCancelled
			return model.WaitTicketResumeResult{Ticket: latest, SkippedReason: "cancelled_before_launch"}, nil
		}
	}

	// Determine restoration strategy: prefer live warm segment -> RestoreSession
	// on original segment -> core-checkpoint rotation fallback (V3-03, V2-64).
	resumeSegID := node.SegmentID
	resumeMethod := "live_segment"
	if rotatedToSucc && ticket.ResumeMethod != "" {
		resumeMethod = ticket.ResumeMethod
	}

	hasLiveSlot := false
	e.slotsMu.RLock()
	existingSlot := e.slots[node.SegmentID]
	e.slotsMu.RUnlock()
	if existingSlot != nil {
		existingSlot.stateMu.RLock()
		hasLiveSlot = existingSlot.acpClient != nil && existingSlot.acpClient.Alive() && strings.TrimSpace(existingSlot.acpSessionID) != ""
		existingSlot.stateMu.RUnlock()
	}

	turnCtx := withHeldTurnLease(ctx, lease)
	if !hasLiveSlot {
		if strings.TrimSpace(node.ACPSessionID) != "" || strings.TrimSpace(ticket.ACPSessionID) != "" {
			if strings.TrimSpace(node.ACPSessionID) == "" && strings.TrimSpace(ticket.ACPSessionID) != "" {
				if updatedNode, sErr := e.store.SetSegmentACPSessionAtomic(node.SegmentID, ticket.ACPSessionID); sErr == nil {
					node = updatedNode
				}
			}
			restoreRes, restoreErr := e.RestoreOrFallbackSegmentSession(turnCtx, node.SegmentID)
			if restoreErr != nil {
				releaseReason = classifyTurnReleaseReason(e, node.SegmentID, ctx, restoreErr)
				return revertOrPark(restoreErr)
			}
			if strings.TrimSpace(restoreRes.NewSegmentID) != "" {
				resumeSegID = strings.TrimSpace(restoreRes.NewSegmentID)
				lease.SetSegmentID(resumeSegID)
			}
			if restoreRes.Restored {
				resumeMethod = firstNonEmptyString(restoreRes.Method, "session/resume")
			} else {
				resumeMethod = "checkpoint_rotate"
			}
		} else {
			resumeMethod = "fresh_segment"
		}
	}

	// Durably record resolved resume segment & method before launching the turn
	// so post-turn crash recovery finds checkpoint-rotated replies cleanly.
	_ = e.store.UpdateWaitTicketResumeTargetAtomic(ticket.TicketID, resumeSegID, resumeMethod)

	// Write an idempotent system wakeup marker into the target segment's Markdown
	// document before invoking the model turn.
	if e.segDocs != nil {
		if resumeNode, _, nErr := e.store.ResolveSegmentOrRef(resumeSegID); nErr == nil && !resumeNode.IsTerminal() {
			marker := waitWakeupMarker(ticket.WakeupID)
			if !e.segmentHasMarker(resumeNode.SegmentID, marker) {
				_, _ = e.segDocs.AppendSegmentMessage(resumeNode, model.HistoryMessage{
					Speaker:   model.SpeakerSystem,
					Text:      fmt.Sprintf("%s wait ticket %s resumed (%s)", marker, ticket.TicketID, waitOutcomeLabel(ticket)),
					SegmentID: resumeNode.SegmentID,
				})
			}
		}
	}

	prompt := buildWaitTicketResumePrompt(ticket, resumeMethod)
	replyMsg, turnErr := e.ExecuteSegmentTurn(withWaitWakeupID(turnCtx, ticket.WakeupID), resumeSegID, prompt)
	if turnErr != nil {
		if errors.Is(turnErr, ErrTurnYielded) {
			// The resumed turn registered a new wait ticket and intentionally yielded
			// its active slot. Mark this previous ticket's resume completed (never revert
			// to pending) and release with ReleaseReasonYielded so restart never replays it.
			completed, cErr := e.store.CompleteWaitTicketResumeAtomic(ticket.TicketID, resumeSegID, resumeMethod, "")
			if cErr != nil {
				releaseReason = ReleaseReasonYielded
				return model.WaitTicketResumeResult{}, cErr
			}
			releaseReason = ReleaseReasonYielded
			e.syncWaitTicketTaskCache(completed.TaskID)
			e.emitStatusChanged()
			return model.WaitTicketResumeResult{
				Ticket:          completed,
				ExecutedTurn:    true,
				ResumeSegmentID: resumeSegID,
				ResumeMethod:    resumeMethod,
			}, nil
		}
		releaseReason = classifyTurnReleaseReason(e, resumeSegID, ctx, turnErr)
		return revertOrPark(turnErr)
	}

	completed, cErr := e.store.CompleteWaitTicketResumeAtomic(ticket.TicketID, resumeSegID, resumeMethod, replyMsg.ID)
	if cErr != nil {
		releaseReason = ReleaseReasonError
		return model.WaitTicketResumeResult{}, cErr
	}

	releaseReason = ReleaseReasonSuccess
	e.waitTicketMgr().setRetryNotBefore(ticket.TicketID, time.Time{})
	e.syncWaitTicketTaskCache(completed.TaskID)
	e.emitStatusChanged()

	msgCopy := replyMsg
	return model.WaitTicketResumeResult{
		Ticket:          completed,
		ExecutedTurn:    true,
		ResumeSegmentID: resumeSegID,
		ResumeMethod:    resumeMethod,
		Message:         &msgCopy,
	}, nil
}

// AwaitWaitTicketResume waits until an asynchronously dispatched resume for
// ticketID finishes (executed, parked as pending_judgment, or skipped), or ctx expires.
func (e *Engine) AwaitWaitTicketResume(ctx context.Context, ticketID string) (model.WaitTicket, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ch := e.waitTicketMgr().doneChan(ticketID); ch != nil {
		select {
		case <-ch:
		case <-ctx.Done():
			return model.WaitTicket{}, ctx.Err()
		}
	}
	t, found, err := e.store.GetWaitTicket(ticketID)
	if err != nil {
		return model.WaitTicket{}, err
	}
	if !found {
		return model.WaitTicket{}, ErrWaitTicketNotFound
	}
	return t, nil
}

// GetWaitTicket returns a persisted WaitTicket by ID.
func (e *Engine) GetWaitTicket(ticketID string) (model.WaitTicket, bool, error) {
	if e == nil || e.store == nil {
		return model.WaitTicket{}, false, ErrEngineNotStarted
	}
	return e.store.GetWaitTicket(ticketID)
}

// ListWaitTickets lists persisted WaitTickets matching filter.
func (e *Engine) ListWaitTickets(filter model.WaitTicketFilter) ([]model.WaitTicket, error) {
	if e == nil || e.store == nil {
		return nil, ErrEngineNotStarted
	}
	return e.store.ListWaitTickets(filter)
}

// ListWaitPendingJudgments lists durable pending judgments for ticketID (or all if empty).
func (e *Engine) ListWaitPendingJudgments(ticketID string) ([]model.WaitPendingJudgment, error) {
	if e == nil || e.store == nil {
		return nil, ErrEngineNotStarted
	}
	return e.store.ListWaitPendingJudgments(ticketID)
}

// WaitTicketCounters returns the durable ticket and resume-turn counters for V3-03.
func (e *Engine) WaitTicketCounters() (model.WaitTicketCounters, error) {
	if e == nil || e.store == nil {
		return model.WaitTicketCounters{}, ErrEngineNotStarted
	}
	return e.store.GetWaitTicketCounters()
}

func (e *Engine) dispatchWaitTicketWakeup(ticket model.WaitTicket) {
	_ = e.lifeLoop(context.Background(), ticket)
}

func (e *Engine) scheduleWaitResume(ticket model.WaitTicket) {
	if e == nil || ticket.TicketID == "" || ticket.Status == model.WaitTicketStatusCancelled {
		return
	}
	mgr := e.waitTicketMgr()
	e.lifeMu.Lock()
	baseCtx := e.runCtx
	closed := e.closed
	e.lifeMu.Unlock()
	if closed || baseCtx == nil {
		return
	}

	runCtx, cancel := context.WithCancel(baseCtx)
	doneCh, started := mgr.beginInFlight(ticket.TicketID, cancel)
	if !started {
		cancel()
		return
	}

	go func() {
		defer cancel()
		defer mgr.finishInFlight(ticket.TicketID, doneCh)
		_, _ = e.ResumeWaitTicket(runCtx, ticket.TicketID)
	}()
}

func (e *Engine) buildWaitTicketFromRequest(req model.WaitTicketRegisterRequest) (model.WaitTicket, error) {
	segID := strings.TrimSpace(req.SegmentID)
	taskID := strings.TrimSpace(req.TaskID)

	var node model.SegmentNode
	var br model.BranchRefState
	var hasNode bool
	if segID != "" {
		if n, b, err := e.store.ResolveSegmentOrRef(segID); err == nil {
			node = n
			br = b
			hasNode = true
			segID = n.SegmentID
		} else if taskID == "" {
			return model.WaitTicket{}, err
		}
	}
	if !hasNode && taskID != "" {
		if task, ok, err := e.loadTaskAuthoritative(taskID); err == nil && ok && strings.TrimSpace(task.SegmentID) != "" {
			if n, b, rErr := e.store.ResolveSegmentOrRef(task.SegmentID); rErr == nil {
				node = n
				br = b
				hasNode = true
				segID = n.SegmentID
			}
		}
	}
	if segID == "" {
		return model.WaitTicket{}, errors.New("core: segment_id (or task_id with bound segment) is required to register a wait ticket")
	}

	attemptID := strings.TrimSpace(req.AttemptID)
	attemptEpoch := req.AttemptEpoch
	if taskID == "" && hasNode {
		taskID = strings.TrimSpace(node.TaskID)
	}
	if taskID != "" && (attemptID == "" || attemptEpoch == 0) {
		if task, ok, err := e.loadTaskAuthoritative(taskID); err == nil && ok {
			if attemptID == "" {
				attemptID = strings.TrimSpace(task.ActiveAttemptID)
			}
			if attemptEpoch == 0 {
				attemptEpoch = task.ActiveEpoch
			}
		}
	}

	acpSessionID := strings.TrimSpace(req.ACPSessionID)
	if acpSessionID == "" {
		acpSessionID = strings.TrimSpace(e.SegmentACPSessionID(segID))
	}
	if acpSessionID == "" && hasNode {
		acpSessionID = strings.TrimSpace(node.ACPSessionID)
	}

	cfg := e.getConfig()
	harness := firstNonEmptyHarness(req.Harness, node.ActualHarness, node.Harness, cfg.Harness.Kind)
	modelID := firstNonEmptyString(req.Model, node.ActualModel, node.Model, cfg.Harness.Model)
	branchRef := firstNonEmptyString(req.BranchRef, br.Ref, node.Ref)
	workspaceID := firstNonEmptyString(req.WorkspaceID, node.WorkspaceID)
	checkpointMsgID := strings.TrimSpace(req.CheckpointMsgID)
	if checkpointMsgID == "" && hasNode {
		if node.Checkpoint != nil && strings.TrimSpace(node.Checkpoint.LastConfirmedMsgID) != "" {
			checkpointMsgID = strings.TrimSpace(node.Checkpoint.LastConfirmedMsgID)
		} else {
			checkpointMsgID = strings.TrimSpace(node.LastMessageID)
		}
	}

	targetKind := model.NormalizeWaitTargetKind(req.TargetKind)
	targetRef := strings.TrimSpace(req.TargetRef)
	targetKey := model.CanonicalWaitTargetKey(targetKind, targetRef, req.TargetKey)
	if targetKey == "" && strings.TrimSpace(req.TicketID) == "" {
		return model.WaitTicket{}, errors.New("core: target_ref or target_key is required for wait ticket")
	}

	cond := req.Condition
	if cond.Kind == "" {
		cond.Kind = targetKind
	}

	return model.WaitTicket{
		TicketID:              strings.TrimSpace(req.TicketID),
		TaskID:                taskID,
		AttemptID:             attemptID,
		AttemptEpoch:          attemptEpoch,
		SegmentID:             segID,
		BranchRef:             branchRef,
		ACPSessionID:          acpSessionID,
		WorkspaceID:           workspaceID,
		Harness:               harness,
		Model:                 modelID,
		Priority:              req.Priority,
		TargetKind:            targetKind,
		TargetRef:             targetRef,
		TargetKey:             targetKey,
		ExpectedTargetVersion: strings.TrimSpace(req.ExpectedTargetVersion),
		DeadlineAt:            req.DeadlineAt.UTC(),
		Condition:             cond,
		ResumePromptTemplate:  strings.TrimSpace(req.ResumePromptTemplate),
		CheckpointMsgID:       checkpointMsgID,
		ResponsibilityNote:    strings.TrimSpace(req.ResponsibilityNote),
	}, nil
}

func (e *Engine) checkWaitResumeModelAvailable(ticket model.WaitTicket) (bool, string, string) {
	if e.standalone {
		return false, "standalone_no_model", "Core is running in standalone mode without an attached inference model"
	}
	if e.waitTicketMgr().modelUnavailable.Load() {
		return false, "model_unavailable", "no inference model currently available; responsibility preserved as pending judgment"
	}
	cfg := e.getConfig()
	harness := firstNonEmptyHarness(ticket.Harness, cfg.Harness.Kind)
	modelID := firstNonEmptyString(ticket.Model, cfg.Harness.Model)

	if avail, availReason, ok := e.GetHarnessAvailability(string(harness)); ok {
		switch avail {
		case model.AvailabilityUnauthenticated:
			return false, "harness_unauthenticated", firstNonEmptyString(availReason, fmt.Sprintf("harness %q is unauthenticated", harness))
		case model.AvailabilityNotInstalled, model.AvailabilityUnreachable:
			return false, "driver_unavailable", firstNonEmptyString(availReason, fmt.Sprintf("harness %q is %s", harness, avail))
		case model.AvailabilityQuotaExhausted:
			return false, "quota_exhausted", firstNonEmptyString(availReason, fmt.Sprintf("harness %q quota exhausted", harness))
		case model.AvailabilityPolicyBlocked:
			return false, "model_policy_blocked", firstNonEmptyString(availReason, fmt.Sprintf("harness %q blocked by policy", harness))
		}
	}

	purpose := model.CallPurposeAutonomousFork
	var grant *model.SegmentModelGrant
	if ticket.SegmentID != "" && e.store != nil {
		if node, ok, err := e.store.GetSegmentNode(ticket.SegmentID); err == nil && ok {
			purpose = segmentTurnPurpose(node)
			grant = effectiveSegmentModelGrant(node)
		}
	}
	dec := e.EvaluateModelInvocation(string(harness), modelID, purpose, grant, ticket.SegmentID, ticket.TaskID, nil)
	if !dec.Allowed {
		return false, firstNonEmptyString(dec.Code, "model_policy_blocked"), dec.Reason
	}
	return true, "", ""
}

func isWaitModelUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrStandaloneInference) ||
		errors.Is(err, ErrDriverUnavailable) ||
		errors.Is(err, ErrQuotaExhausted) ||
		errors.Is(err, ErrModelPolicyBlocked) ||
		errors.Is(err, ErrModelAutonomousForbidden)
}

func (e *Engine) isShuttingDown() bool {
	if e == nil {
		return true
	}
	e.lifeMu.Lock()
	closed := e.closed
	runCtx := e.runCtx
	e.lifeMu.Unlock()
	if closed {
		return true
	}
	return runCtx != nil && runCtx.Err() != nil
}

func (e *Engine) resolveActiveWaitTargetSegment(ticket model.WaitTicket) (model.SegmentNode, model.BranchRefState, error) {
	node, br, _, err := e.resolveActiveWaitTargetSegmentWithFlag(ticket)
	return node, br, err
}

func (e *Engine) resolveActiveWaitTargetSegmentWithFlag(ticket model.WaitTicket) (model.SegmentNode, model.BranchRefState, bool, error) {
	targetSegID := firstNonEmptyString(ticket.ResumeSegmentID, ticket.SegmentID)
	node, br, err := e.store.ResolveSegmentOrRef(targetSegID)
	if err != nil {
		return model.SegmentNode{}, model.BranchRefState{}, false, err
	}
	if node.Status == model.SegmentStatusSealed {
		if succ, ok, sErr := e.store.FindRotatedSuccessorSegment(node.SegmentID); sErr == nil && ok {
			if succBr, brOK, _ := e.store.GetBranch(succ.Ref); brOK {
				br = succBr
			}
			return succ, br, true, nil
		}
	}
	return node, br, false, nil
}

func (e *Engine) syncWaitTicketTaskCache(taskID string) {
	if e == nil || e.store == nil || strings.TrimSpace(taskID) == "" {
		return
	}
	if task, ok, err := e.store.GetTask(strings.TrimSpace(taskID)); err == nil && ok {
		e.syncTaskCache(task)
		e.broadcastTaskChanged(task)
	}
}

type ctxKeyWaitWakeupID struct{}

func withWaitWakeupID(ctx context.Context, wakeupID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	wID := strings.TrimSpace(wakeupID)
	if wID == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyWaitWakeupID{}, wID)
}

func waitWakeupIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	wID, _ := ctx.Value(ctxKeyWaitWakeupID{}).(string)
	return strings.TrimSpace(wID)
}

func waitWakeupConfirmTag(wakeupID string) string {
	return "wait_wakeup=" + strings.TrimSpace(wakeupID)
}

func messageConfirmsWaitWakeup(m model.HistoryMessage, wakeupID string) bool {
	if m.Speaker != model.SpeakerDot {
		return false
	}
	want := waitWakeupConfirmTag(wakeupID)
	if want == "wait_wakeup=" {
		return false
	}
	for _, part := range strings.Split(m.ResultSummary, ";") {
		if strings.TrimSpace(part) == want {
			return true
		}
	}
	return false
}

func waitWakeupMarker(wakeupID string) string {
	return "[wait-wakeup:" + strings.TrimSpace(wakeupID) + "]"
}

func (e *Engine) segmentHasMarker(segmentID, marker string) bool {
	if e.segDocs == nil || strings.TrimSpace(segmentID) == "" || strings.TrimSpace(marker) == "" {
		return false
	}
	_, msgs, _, err := e.segDocs.ReadSegmentDoc(segmentID)
	if err != nil {
		return false
	}
	for _, m := range msgs {
		if strings.Contains(m.Text, marker) {
			return true
		}
	}
	return false
}

func (e *Engine) hasConfirmedWaitWakeupOnDisk(ticket model.WaitTicket) (bool, string) {
	if e == nil || e.segDocs == nil || strings.TrimSpace(ticket.WakeupID) == "" {
		return false, ""
	}
	candidates := make([]string, 0, 3)
	if s := strings.TrimSpace(ticket.ResumeSegmentID); s != "" {
		candidates = append(candidates, s)
	}
	if s := strings.TrimSpace(ticket.SegmentID); s != "" && !slices.Contains(candidates, s) {
		candidates = append(candidates, s)
	}
	if e.store != nil && strings.TrimSpace(ticket.BranchRef) != "" {
		if br, ok, err := e.store.GetBranch(ticket.BranchRef); err == nil && ok {
			if hs := strings.TrimSpace(br.HeadSegmentID); hs != "" && !slices.Contains(candidates, hs) {
				candidates = append(candidates, hs)
			}
		}
	}
	for _, segID := range candidates {
		_, msgs, _, err := e.segDocs.ReadSegmentDoc(segID)
		if err != nil {
			continue
		}
		for _, m := range msgs {
			if messageConfirmsWaitWakeup(m, ticket.WakeupID) {
				return true, m.ID
			}
		}
	}
	return false, ""
}

func waitOutcomeLabel(ticket model.WaitTicket) string {
	if ticket.Outcome == nil {
		return string(ticket.Status)
	}
	return string(ticket.Outcome.Kind)
}

func buildWaitTicketResumePrompt(ticket model.WaitTicket, resumeMethod string) string {
	if tmpl := strings.TrimSpace(ticket.ResumePromptTemplate); tmpl != "" {
		var outcomeSummary, payload, status, ver string
		if ticket.Outcome != nil {
			outcomeSummary = ticket.Outcome.Summary
			payload = ticket.Outcome.Payload
			status = ticket.Outcome.Status
			ver = ticket.Outcome.TargetVersion
		}
		r := strings.NewReplacer(
			"{{ticket_id}}", ticket.TicketID,
			"{{wakeup_id}}", ticket.WakeupID,
			"{{outcome}}", waitOutcomeLabel(ticket),
			"{{status}}", status,
			"{{version}}", ver,
			"{{summary}}", outcomeSummary,
			"{{payload}}", payload,
			"{{resume_method}}", resumeMethod,
		)
		return r.Replace(tmpl)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "[WaitTicket Resume %s | wakeup=%s | method=%s]\n", ticket.TicketID, ticket.WakeupID, resumeMethod)
	fmt.Fprintf(&b, "Target: %s (expected_version=%s)\n", ticket.TargetKey, ticket.ExpectedTargetVersion)
	if ticket.Outcome != nil {
		fmt.Fprintf(&b, "Authoritative Outcome: %s (status=%s, version=%s, receipt=%s)\n",
			ticket.Outcome.Kind, ticket.Outcome.Status, ticket.Outcome.TargetVersion, ticket.Outcome.ReceiptID)
		if strings.TrimSpace(ticket.Outcome.Summary) != "" {
			fmt.Fprintf(&b, "Summary: %s\n", strings.TrimSpace(ticket.Outcome.Summary))
		}
		if strings.TrimSpace(ticket.Outcome.Payload) != "" {
			fmt.Fprintf(&b, "Payload: %s\n", strings.TrimSpace(ticket.Outcome.Payload))
		}
	}
	if strings.TrimSpace(ticket.ResponsibilityNote) != "" {
		fmt.Fprintf(&b, "Saved Responsibility: %s\n", strings.TrimSpace(ticket.ResponsibilityNote))
	}
	b.WriteString("Continue work from this single authoritative outcome.")
	return b.String()
}
