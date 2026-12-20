package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
)

const (
	// DefaultReservedForegroundSlots reserves 1 dedicated interactive inference slot
	// exclusively for HEAD(main) master turns (D146, D163, V3-02).
	DefaultReservedForegroundSlots = 1
	// DefaultMaxBackgroundActiveTurns bounds concurrent active background segment
	// inference turns (task/*, background branch/*, dream) to 2 (V3-02).
	DefaultMaxBackgroundActiveTurns = 2
	// DefaultMaxIdleResidentProcesses bounds warm, idle (non-in-flight) ACP
	// subprocesses separately from active inference turns (D146).
	DefaultMaxIdleResidentProcesses = 4
	// DefaultAgingBoostInterval adds +1 effective priority point per interval waited
	// so lower-priority background tasks never starve.
	DefaultAgingBoostInterval = 10 * time.Second

	// P302PendingRealCapacityStatus marks real-device capacity/performance verification per D158.
	P302PendingRealCapacityStatus = "待实测"
)

// Priority tiers for queued background segment turns (higher runs first, aged by wait time).
const (
	PriorityDream  = 0
	PriorityLow    = 10
	PriorityNormal = 50
	PriorityHigh   = 80
	PriorityUrgent = 100
)

var (
	// ErrForegroundPreemptDenied is returned when a non-human event attempts to
	// claim or preempt the reserved foreground interactive slot (D163, V3-02).
	ErrForegroundPreemptDenied = errors.New("core: non-human events cannot preempt or claim the reserved foreground slot")
	// ErrTurnQueueCancelled indicates a queued turn was cancelled before launch.
	ErrTurnQueueCancelled = errors.New("core: queued turn cancelled before launch")
	// ErrDreamDeferred indicates a dream pass was deferred because interactive or
	// background work is active or queued (D146, V3-02).
	ErrDreamDeferred = errors.New("core: dream deferred under load")
)

// TurnSlotClass classifies which concurrency budget a segment turn draws from.
type TurnSlotClass string

const (
	TurnSlotForeground TurnSlotClass = "foreground"
	TurnSlotBackground TurnSlotClass = "background"
	TurnSlotDream      TurnSlotClass = "dream"
)

// QueueWaitReasonCode enumerates structured wait reasons distinguishing local slot
// limits, demotion draining, dream deferral, and per-harness concurrency caps (D146, V3-02).
type QueueWaitReasonCode string

const (
	WaitReasonNone                  QueueWaitReasonCode = ""
	WaitReasonBackgroundSlotsFull   QueueWaitReasonCode = "background_slots_full"
	WaitReasonBackgroundDraining    QueueWaitReasonCode = "background_draining"
	WaitReasonForegroundBusy        QueueWaitReasonCode = "foreground_busy"
	WaitReasonSegmentBusy           QueueWaitReasonCode = "segment_busy"
	WaitReasonHarnessConcurrencyCap QueueWaitReasonCode = "harness_concurrency_cap"
	WaitReasonDreamDeferred         QueueWaitReasonCode = "dream_deferred"
)

// LeaseReleaseReason classifies how a turn slot lease was returned (zero-leak accounting).
type LeaseReleaseReason string

const (
	ReleaseReasonSuccess     LeaseReleaseReason = "success"
	ReleaseReasonError       LeaseReleaseReason = "error"
	ReleaseReasonCancelled   LeaseReleaseReason = "cancelled"
	ReleaseReasonProcessExit LeaseReleaseReason = "process_exit"
	ReleaseReasonYielded     LeaseReleaseReason = "yielded"
)

// CapacityQueuedError is returned when AllowQueue is false and no slot is immediately available.
type CapacityQueuedError struct {
	Reason             QueueWaitReasonCode
	Detail             string
	BlockingSegmentIDs []string
	SuggestedActions   []string
}

func (e *CapacityQueuedError) Error() string {
	if e == nil {
		return "core: concurrency capacity unavailable"
	}
	if strings.TrimSpace(e.Detail) != "" {
		return fmt.Sprintf("core: %s (%s)", e.Reason, e.Detail)
	}
	return fmt.Sprintf("core: %s", e.Reason)
}

// ConcurrencyConfig separates the three orthogonal concurrency budgets required by D146:
//  1. Active inference turn concurrency (reserved foreground slots + background active cap),
//  2. Idle resident ACP process cap (independent from active turns), and
//  3. Per-harness actual active-turn concurrency cap (local capacity vs harness limit).
type ConcurrencyConfig struct {
	ReservedForegroundSlots  int            `json:"reserved_foreground_slots"`
	MaxBackgroundActiveTurns int            `json:"max_background_active_turns"`
	MaxIdleResidentProcesses int            `json:"max_idle_resident_processes"`
	HarnessMaxActiveTurns    map[string]int `json:"harness_max_active_turns,omitempty"`
	AgingBoostInterval       time.Duration  `json:"aging_boost_interval,omitempty"`
	DreamDeferUnderLoad      bool           `json:"dream_defer_under_load"`
}

// DefaultConcurrencyConfig returns safe Phase 3 defaults (1 reserved foreground slot,
// 2 background active turns, 4 idle resident processes, dream deferred under load).
func DefaultConcurrencyConfig() ConcurrencyConfig {
	return ConcurrencyConfig{
		ReservedForegroundSlots:  DefaultReservedForegroundSlots,
		MaxBackgroundActiveTurns: DefaultMaxBackgroundActiveTurns,
		MaxIdleResidentProcesses: DefaultMaxIdleResidentProcesses,
		HarnessMaxActiveTurns:    map[string]int{},
		AgingBoostInterval:       DefaultAgingBoostInterval,
		DreamDeferUnderLoad:      true,
	}
}

// NormalizeConcurrencyConfig clamps invalid/zero fields to safe defaults and deep-copies maps.
func NormalizeConcurrencyConfig(in ConcurrencyConfig) ConcurrencyConfig {
	out := in
	if out.ReservedForegroundSlots <= 0 {
		out.ReservedForegroundSlots = DefaultReservedForegroundSlots
	}
	if out.MaxBackgroundActiveTurns <= 0 {
		out.MaxBackgroundActiveTurns = DefaultMaxBackgroundActiveTurns
	}
	if out.MaxIdleResidentProcesses < 0 {
		out.MaxIdleResidentProcesses = 0
	}
	if out.AgingBoostInterval <= 0 {
		out.AgingBoostInterval = DefaultAgingBoostInterval
	}
	normalized := make(map[string]int, len(in.HarnessMaxActiveTurns))
	for k, v := range in.HarnessMaxActiveTurns {
		nk := model.NormalizeHarnessID(k)
		if nk != "" && v > 0 {
			normalized[nk] = v
		}
	}
	out.HarnessMaxActiveTurns = normalized
	return out
}

// TurnAcquireRequest describes a segment inference turn requesting a concurrency slot.
type TurnAcquireRequest struct {
	QueueID          string
	RefID            string // optional message ID or external correlation key for cancellation
	SegmentID        string
	BranchRef        string
	TaskID           string
	Harness          model.HarnessKind
	SlotClass        TurnSlotClass
	WakeupRole       model.WakeupRole
	EventSource      string
	Priority         int
	AllowQueue       bool
	FollowBranchHead bool // when true (e.g. main deliverTurn), follows HEAD(main) across D163 demotion
	OnQueued         func(QueuedTurnInfo)
	onEntryQueued    func(*queuedTurnEntry)
}

// ActiveTurnInfo describes one currently active inference turn lease.
type ActiveTurnInfo struct {
	LeaseID       string            `json:"lease_id"`
	SegmentID     string            `json:"segment_id"`
	BranchRef     string            `json:"branch_ref,omitempty"`
	TaskID        string            `json:"task_id,omitempty"`
	Harness       model.HarnessKind `json:"harness"`
	SlotClass     TurnSlotClass     `json:"slot_class"`
	DemotedFromFG bool              `json:"demoted_from_foreground,omitempty"`
	StartedAt     time.Time         `json:"started_at"`
}

// QueuedTurnInfo describes one waiting turn with explicit wait reason and blockers.
type QueuedTurnInfo struct {
	QueueID            string              `json:"queue_id"`
	RefID              string              `json:"ref_id,omitempty"`
	SegmentID          string              `json:"segment_id"`
	BranchRef          string              `json:"branch_ref,omitempty"`
	TaskID             string              `json:"task_id,omitempty"`
	Harness            model.HarnessKind   `json:"harness"`
	SlotClass          TurnSlotClass       `json:"slot_class"`
	BasePriority       int                 `json:"base_priority"`
	EffectivePriority  int                 `json:"effective_priority"`
	EnqueuedAt         time.Time           `json:"enqueued_at"`
	WaitDurationMs     int64               `json:"wait_duration_ms"`
	WaitReason         QueueWaitReasonCode `json:"wait_reason"`
	WaitDetail         string              `json:"wait_detail"`
	BlockingSegmentIDs []string            `json:"blocking_segment_ids,omitempty"`
	SuggestedActions   []string            `json:"suggested_actions,omitempty"`
}

// HarnessOccupancy reports per-harness active turn usage vs harness-specific cap.
type HarnessOccupancy struct {
	Harness      string   `json:"harness"`
	ActiveTurns  int      `json:"active_turns"`
	MaxTurns     int      `json:"max_turns"` // 0 means bounded only by local Core capacity
	QueuedTurns  int      `json:"queued_turns"`
	Saturated    bool     `json:"saturated"`
	ActiveSegIDs []string `json:"active_segment_ids,omitempty"`
}

// ResidentProcessInfo reports one alive ACP subprocess (active or idle resident).
type ResidentProcessInfo struct {
	SegmentID    string            `json:"segment_id"`
	Harness      model.HarnessKind `json:"harness,omitempty"`
	ACPSessionID string            `json:"acp_session_id,omitempty"`
	InFlight     bool              `json:"in_flight"`
	Idle         bool              `json:"idle"`
	LastActiveAt time.Time         `json:"last_active_at,omitempty"`
}

// ConcurrencyMetrics tracks peak concurrency, response timing, and release-path accounting.
type ConcurrencyMetrics struct {
	PeakTotalActiveTurns      int       `json:"peak_total_active_turns"`
	PeakForegroundActiveTurns int       `json:"peak_foreground_active_turns"`
	PeakBackgroundActiveTurns int       `json:"peak_background_active_turns"`
	PeakResidentProcesses     int       `json:"peak_resident_processes"`
	TotalAcquired             uint64    `json:"total_acquired"`
	TotalReleased             uint64    `json:"total_released"`
	ReleasedBySuccess         uint64    `json:"released_by_success"`
	ReleasedByError           uint64    `json:"released_by_error"`
	ReleasedByCancelled       uint64    `json:"released_by_cancelled"`
	ReleasedByProcessExit     uint64    `json:"released_by_process_exit"`
	ReleasedByYield           uint64    `json:"released_by_yield"`
	QueuedCancelledBeforeRun  uint64    `json:"queued_cancelled_before_run"`
	ForegroundDemotions       uint64    `json:"foreground_demotions"`
	DreamDeferredCount        uint64    `json:"dream_deferred_count"`
	NonHumanPreemptBlocked    uint64    `json:"non_human_preempt_blocked"`
	IdleProcessesReaped       uint64    `json:"idle_processes_reaped"`
	LastForegroundFirstRespMs int64     `json:"last_foreground_first_response_ms,omitempty"`
	LastUpdatedAt             time.Time `json:"last_updated_at,omitempty"`
}

// ConcurrencyBoundaryNote records the D158 separation between mock-ACP behavioral
// verification and real-device concurrency/performance testing (待实测).
type ConcurrencyBoundaryNote struct {
	VerificationMode          string `json:"verification_mode"`
	RealCapacityAndPerfStatus string `json:"real_capacity_and_perf_status"`
	Note                      string `json:"note"`
}

// ConcurrencySnapshot is the full observable occupancy, queue wait-reason, resident
// process, and peak metrics report for P3-02 / V3-02.
type ConcurrencySnapshot struct {
	Config                  ConcurrencyConfig       `json:"config"`
	ForegroundActive        int                     `json:"foreground_active"`
	ForegroundLimit         int                     `json:"foreground_limit"`
	BackgroundActive        int                     `json:"background_active"`
	BackgroundLimit         int                     `json:"background_limit"`
	BackgroundDraining      bool                    `json:"background_draining"`
	TotalActiveTurns        int                     `json:"total_active_turns"`
	ActiveResidentProcesses int                     `json:"active_resident_processes"`
	IdleResidentProcesses   int                     `json:"idle_resident_processes"`
	TotalResidentProcesses  int                     `json:"total_resident_processes"`
	IdleResidentLimit       int                     `json:"idle_resident_limit"`
	QueuedCount             int                     `json:"queued_count"`
	ActiveTurns             []ActiveTurnInfo        `json:"active_turns"`
	QueuedTurns             []QueuedTurnInfo        `json:"queued_turns"`
	HarnessOccupancy        []HarnessOccupancy      `json:"harness_occupancy"`
	ResidentProcesses       []ResidentProcessInfo   `json:"resident_processes"`
	Metrics                 ConcurrencyMetrics      `json:"metrics"`
	Boundary                ConcurrencyBoundaryNote `json:"boundary"`
}

// TurnLease represents one active inference turn slot protected by sync.Once release
// so success, error, cancellation, and process-exit paths can never double-release or leak.
type TurnLease struct {
	id         string
	manager    *ConcurrencyManager
	segmentID  string
	branchRef  string
	taskID     string
	harness    model.HarnessKind
	normHarn   string
	startedAt  time.Time
	releaseOne sync.Once

	mu            sync.RWMutex
	class         TurnSlotClass
	demotedFromFG bool
	onDemoted     func()
	demoteOne     sync.Once
	released      bool
	releaseReason LeaseReleaseReason
}

// ID returns the unique monotonic lease identifier.
func (l *TurnLease) ID() string {
	if l == nil {
		return ""
	}
	return l.id
}

// SegmentID returns the segment node currently owning this lease.
func (l *TurnLease) SegmentID() string {
	if l == nil {
		return ""
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.segmentID
}

// SetSegmentID updates the bound segment ID (e.g. after initial allocation or rotation).
func (l *TurnLease) SetSegmentID(segID string) {
	if l == nil {
		return
	}
	trimmed := strings.TrimSpace(segID)
	if trimmed == "" {
		return
	}
	l.mu.Lock()
	l.segmentID = trimmed
	l.mu.Unlock()
}

// Harness returns the harness bound to this lease.
func (l *TurnLease) Harness() model.HarnessKind {
	if l == nil {
		return ""
	}
	return l.harness
}

// Class returns the live slot class (updated atomically if demoted from foreground to background).
func (l *TurnLease) Class() TurnSlotClass {
	if l == nil {
		return ""
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.class
}

// DemotedFromForeground reports whether this lease started in the reserved foreground
// slot and was smoothly demoted into background draining by a D163 master interrupt.
func (l *TurnLease) DemotedFromForeground() bool {
	if l == nil {
		return false
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.demotedFromFG
}

// SetOnDemoted registers a one-shot callback invoked if (or immediately when already)
// this lease is demoted from foreground to background under D163 preemption.
func (l *TurnLease) SetOnDemoted(fn func()) {
	if l == nil || fn == nil {
		return
	}
	l.mu.Lock()
	alreadyDemoted := l.demotedFromFG
	if !alreadyDemoted {
		l.onDemoted = fn
	}
	l.mu.Unlock()
	if alreadyDemoted {
		l.demoteOne.Do(fn)
	}
}

func (l *TurnLease) notifyDemoted() {
	if l == nil {
		return
	}
	l.mu.RLock()
	fn := l.onDemoted
	l.mu.RUnlock()
	if fn != nil {
		l.demoteOne.Do(fn)
	}
}

// StartedAt returns the UTC timestamp when the lease was acquired.
func (l *TurnLease) StartedAt() time.Time {
	if l == nil {
		return time.Time{}
	}
	return l.startedAt
}

// Released reports whether this lease has already been returned.
func (l *TurnLease) Released() bool {
	if l == nil {
		return true
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.released
}

// ReleaseReason returns the reason recorded when the lease was released.
func (l *TurnLease) ReleaseReason() LeaseReleaseReason {
	if l == nil {
		return ""
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.releaseReason
}

// Release idempotently returns the turn slot to the ConcurrencyManager and triggers
// scheduling of the next eligible queued turn.
func (l *TurnLease) Release(reason LeaseReleaseReason) {
	if l == nil || l.manager == nil {
		return
	}
	if reason == "" {
		reason = ReleaseReasonSuccess
	}
	l.releaseOne.Do(func() {
		l.mu.Lock()
		l.released = true
		l.releaseReason = reason
		l.mu.Unlock()
		l.manager.releaseLease(l, reason)
	})
}

type queuedTurnEntry struct {
	seq        uint64
	queueID    string
	req        TurnAcquireRequest
	enqueuedAt time.Time
	ready      chan struct{}
	granted    *TurnLease
	cancelled  bool
	cancelErr  error
}

// ConcurrencyManager coordinates active inference turn slots, reserved foreground
// interactive capacity, D163 foreground-to-background draining demotion, priority+aging
// background scheduling, dream deferral, and per-harness concurrency limits (D146, V3-02).
type ConcurrencyManager struct {
	mu           sync.Mutex
	reapMu       sync.Mutex
	nowFn        func() time.Time
	cfg          ConcurrencyConfig
	closed       bool
	nextSeq      uint64
	active       map[string]*TurnLease
	queued       []*queuedTurnEntry
	metrics      ConcurrencyMetrics
	onSlotFreed  func()
	dreamRunner  acpclient.SessionRunner
	dreamHarness model.HarnessKind
}

func newConcurrencyManager(cfg ConcurrencyConfig, nowFn func() time.Time) *ConcurrencyManager {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &ConcurrencyManager{
		nowFn:  nowFn,
		cfg:    NormalizeConcurrencyConfig(cfg),
		active: make(map[string]*TurnLease),
	}
}

func (cm *ConcurrencyManager) now() time.Time {
	if cm != nil && cm.nowFn != nil {
		return cm.nowFn().UTC()
	}
	return time.Now().UTC()
}

// Config returns a defensive copy of the active ConcurrencyConfig.
func (cm *ConcurrencyManager) Config() ConcurrencyConfig {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	return NormalizeConcurrencyConfig(cm.cfg)
}

// SetOnSlotFreed registers a lightweight non-blocking callback invoked (outside cm.mu)
// whenever a turn lease is released or concurrency capacity increases.
func (cm *ConcurrencyManager) SetOnSlotFreed(fn func()) {
	if cm == nil {
		return
	}
	cm.mu.Lock()
	cm.onSlotFreed = fn
	cm.mu.Unlock()
}

// CanAdmitBackground reports whether a background turn targeting harness can currently
// be admitted without waiting (used by turnWorkerLoop to avoid head-of-line blocking
// foreground master turns behind background-only work).
func (cm *ConcurrencyManager) CanAdmitBackground(harness model.HarnessKind) bool {
	return cm.CanAdmitBackgroundForSegment("", harness)
}

// CanAdmitBackgroundForSegment reports whether a background turn targeting segmentID and
// harness can currently be admitted without waiting (checking segment-busy as well as
// background slots and harness cap so turnWorkerLoop never busy-loops on a busy segment).
func (cm *ConcurrencyManager) CanAdmitBackgroundForSegment(segmentID string, harness model.HarnessKind) bool {
	if cm == nil {
		return true
	}
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if cm.closed {
		return false
	}
	admitted, _, _, _, _ := cm.canAdmitLocked(TurnAcquireRequest{
		SegmentID:   strings.TrimSpace(segmentID),
		Harness:     harness,
		SlotClass:   TurnSlotBackground,
		WakeupRole:  model.WakeupRoleNonHuman,
		EventSource: "reminder",
	}, cm.now())
	return admitted
}

// SetActiveDreamRunner registers or clears the live short-lived ACP runner used by
// TriggerDream so resident process snapshots account for it accurately.
func (cm *ConcurrencyManager) SetActiveDreamRunner(runner acpclient.SessionRunner, harness model.HarnessKind) {
	if cm == nil {
		return
	}
	cm.mu.Lock()
	cm.dreamRunner = runner
	cm.dreamHarness = harness
	cm.mu.Unlock()
}

func (cm *ConcurrencyManager) activeDreamRunner() (acpclient.SessionRunner, model.HarnessKind) {
	if cm == nil {
		return nil, ""
	}
	cm.mu.Lock()
	defer cm.mu.Unlock()
	return cm.dreamRunner, cm.dreamHarness
}

// SetConfig updates the concurrency limits and immediately dispatches any newly eligible queued turns.
func (cm *ConcurrencyManager) SetConfig(cfg ConcurrencyConfig) {
	cm.mu.Lock()
	cm.cfg = NormalizeConcurrencyConfig(cfg)
	cm.dispatchLocked()
	cb := cm.onSlotFreed
	cm.mu.Unlock()
	if cb != nil {
		cb()
	}
}

// SetHarnessMaxActiveTurns sets or clears (when maxActive <= 0) the per-harness active turn cap
// and immediately dispatches any newly eligible queued turns.
func (cm *ConcurrencyManager) SetHarnessMaxActiveTurns(harness model.HarnessKind, maxActive int) {
	nk := model.NormalizeHarnessID(string(harness))
	if nk == "" {
		return
	}
	cm.mu.Lock()
	if cm.cfg.HarnessMaxActiveTurns == nil {
		cm.cfg.HarnessMaxActiveTurns = make(map[string]int)
	}
	if maxActive <= 0 {
		delete(cm.cfg.HarnessMaxActiveTurns, nk)
	} else {
		cm.cfg.HarnessMaxActiveTurns[nk] = maxActive
	}
	cm.dispatchLocked()
	cb := cm.onSlotFreed
	cm.mu.Unlock()
	if cb != nil {
		cb()
	}
}

// AuthorizeForegroundPreempt enforces D163 / V3-02: ONLY master human input may
// claim or preempt the reserved foreground interactive slot. Background completions,
// reminders, reflexes, tool callbacks, merge records, and dream ticks are rejected.
func (cm *ConcurrencyManager) AuthorizeForegroundPreempt(role model.WakeupRole, eventSource string) error {
	if isHumanForegroundEvent(role, eventSource) {
		return nil
	}
	if cm != nil {
		cm.mu.Lock()
		cm.metrics.NonHumanPreemptBlocked++
		cm.metrics.LastUpdatedAt = cm.now()
		cm.mu.Unlock()
	}
	return fmt.Errorf("%w (role=%q, source=%q)", ErrForegroundPreemptDenied, role, strings.TrimSpace(eventSource))
}

func isHumanForegroundEvent(role model.WakeupRole, eventSource string) bool {
	if !role.CanPreemptForeground() {
		return false
	}
	src := strings.ToLower(strings.TrimSpace(eventSource))
	switch src {
	case "", "master", "human", "foreground":
		return true
	case "reminder", "background_completion", "background", "reflex", "tool_callback", "tool", "dream", "merge", "system", "steer":
		return false
	default:
		return false
	}
}

// AcquireTurnSlot acquires an active inference turn lease honoring:
//   - Non-human foreground preemption guard,
//   - Reserved foreground interactive slot for HEAD(main) master turns,
//   - Background active concurrency cap (and draining backpressure),
//   - Per-harness active concurrency cap,
//   - Priority + wait-time aging dispatch for queued turns,
//   - Cancellation safety before launch (zero spurious launches and zero slot leaks).
func (cm *ConcurrencyManager) AcquireTurnSlot(ctx context.Context, req TurnAcquireRequest) (*TurnLease, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req.SlotClass == "" {
		req.SlotClass = TurnSlotBackground
	}
	if req.SlotClass == TurnSlotForeground {
		if err := cm.AuthorizeForegroundPreempt(req.WakeupRole, req.EventSource); err != nil {
			return nil, err
		}
	}
	if req.SlotClass == TurnSlotBackground && req.Priority == 0 {
		req.Priority = PriorityNormal
	}
	if req.SlotClass == TurnSlotDream {
		req.Priority = PriorityDream
	}
	if req.SlotClass == TurnSlotForeground && req.Priority == 0 {
		req.Priority = PriorityUrgent
	}

	cm.mu.Lock()
	if cm.closed {
		cm.mu.Unlock()
		return nil, ErrEngineClosed
	}
	if err := ctx.Err(); err != nil {
		cm.mu.Unlock()
		return nil, err
	}

	now := cm.now()
	admitted, waitReason, waitDetail, blockers, actions := cm.canAdmitLocked(req, now)
	if admitted {
		lease := cm.grantLeaseLocked(req, now)
		cm.mu.Unlock()
		return lease, nil
	}

	if !req.AllowQueue {
		if req.SlotClass == TurnSlotDream {
			cm.metrics.DreamDeferredCount++
			cm.metrics.LastUpdatedAt = now
			cm.mu.Unlock()
			return nil, ErrDreamDeferred
		}
		cm.mu.Unlock()
		return nil, &CapacityQueuedError{
			Reason:             waitReason,
			Detail:             waitDetail,
			BlockingSegmentIDs: blockers,
			SuggestedActions:   actions,
		}
	}

	cm.nextSeq++
	seq := cm.nextSeq
	qid := strings.TrimSpace(req.QueueID)
	if qid == "" {
		qid = fmt.Sprintf("turnq-%06d", seq)
	}
	req.QueueID = qid

	entry := &queuedTurnEntry{
		seq:        seq,
		queueID:    qid,
		req:        req,
		enqueuedAt: now,
		ready:      make(chan struct{}),
	}
	cm.queued = append(cm.queued, entry)
	qInfo := cm.describeQueuedLocked(entry, now)
	onQueued := req.OnQueued
	onEntry := req.onEntryQueued
	cm.mu.Unlock()

	if onEntry != nil {
		onEntry(entry)
	}
	if onQueued != nil {
		onQueued(qInfo)
	}

	select {
	case <-entry.ready:
		cm.mu.Lock()
		lease := entry.granted
		cancelled := entry.cancelled
		cancelErr := entry.cancelErr
		cm.mu.Unlock()
		if cancelled || lease == nil {
			if lease != nil {
				lease.Release(ReleaseReasonCancelled)
			}
			if cancelErr != nil {
				return nil, cancelErr
			}
			return nil, ErrTurnQueueCancelled
		}
		// Final cancellation re-verification BEFORE handing lease to execution path.
		if err := ctx.Err(); err != nil {
			lease.Release(ReleaseReasonCancelled)
			return nil, err
		}
		return lease, nil

	case <-ctx.Done():
		cm.mu.Lock()
		if entry.granted != nil {
			// Dispatch raced right as ctx cancelled: release the granted lease cleanly.
			lease := entry.granted
			entry.cancelled = true
			cm.mu.Unlock()
			lease.Release(ReleaseReasonCancelled)
			return nil, ctx.Err()
		}
		if entry.cancelled {
			cancelErr := entry.cancelErr
			cm.mu.Unlock()
			if cancelErr != nil {
				return nil, cancelErr
			}
			return nil, ErrTurnQueueCancelled
		}
		entry.cancelled = true
		entry.cancelErr = ctx.Err()
		cm.removeQueuedEntryLocked(entry)
		cm.metrics.QueuedCancelledBeforeRun++
		cm.metrics.LastUpdatedAt = cm.now()
		close(entry.ready)
		cm.mu.Unlock()
		return nil, ctx.Err()
	}
}

// TryAcquireDreamSlot attempts a non-blocking dream slot acquisition. If foreground
// or background work is active/queued (when DreamDeferUnderLoad is enabled) or capacity
// is unavailable, it defers immediately with ErrDreamDeferred without launching any runner.
func (cm *ConcurrencyManager) TryAcquireDreamSlot(ctx context.Context, harness model.HarnessKind, segmentID string) (*TurnLease, error) {
	return cm.AcquireTurnSlot(ctx, TurnAcquireRequest{
		SegmentID:   strings.TrimSpace(segmentID),
		BranchRef:   "dream",
		Harness:     harness,
		SlotClass:   TurnSlotDream,
		WakeupRole:  model.WakeupRoleNonHuman,
		EventSource: "dream",
		Priority:    PriorityDream,
		AllowQueue:  false,
	})
}

// ShouldDeferDream reports whether a periodic dream pass should defer right now.
func (cm *ConcurrencyManager) ShouldDeferDream() bool {
	if cm == nil {
		return false
	}
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if cm.closed {
		return true
	}
	admitted, _, _, _, _ := cm.canAdmitLocked(TurnAcquireRequest{
		SlotClass:   TurnSlotDream,
		WakeupRole:  model.WakeupRoleNonHuman,
		EventSource: "dream",
	}, cm.now())
	return !admitted
}

// DemoteForegroundToBackground atomically transfers an active foreground segment's
// turn lease into the background ledger without interrupting its in-flight turn (D163, D146).
// Segment-pinned queued foreground waiters for segmentID are also demoted to background
// so they cannot steal the reserved foreground slot from the new HEAD(main); queued
// head-following master turns (FollowBranchHead) are unbound/rebound to follow the new head.
func (cm *ConcurrencyManager) DemoteForegroundToBackground(segmentID string) bool {
	return cm.DemoteForegroundToBackgroundWithNewHead(segmentID, "")
}

// DemoteForegroundToBackgroundWithNewHead performs D163 demotion of oldSegmentID while
// rebinding any queued FollowBranchHead foreground master turns to newHeadSegmentID so
// they immediately acquire the freed foreground slot without stalling on oldSegmentID.
func (cm *ConcurrencyManager) DemoteForegroundToBackgroundWithNewHead(oldSegmentID, newHeadSegmentID string) bool {
	if cm == nil {
		return false
	}
	segID := strings.TrimSpace(oldSegmentID)
	if segID == "" {
		return false
	}
	newHead := strings.TrimSpace(newHeadSegmentID)

	cm.mu.Lock()

	demotedAny := false
	var demotedLeases []*TurnLease
	for _, lease := range cm.active {
		if lease == nil || lease.SegmentID() != segID {
			continue
		}
		lease.mu.Lock()
		if lease.class == TurnSlotForeground && !lease.released {
			lease.class = TurnSlotBackground
			lease.demotedFromFG = true
			demotedAny = true
			demotedLeases = append(demotedLeases, lease)
		}
		lease.mu.Unlock()
	}

	// Update queued foreground entries targeting oldSegmentID:
	//  - FollowBranchHead entries (e.g. main deliverTurn) follow HEAD(main) -> rebind to newHead.
	//  - Segment-pinned entries targeting oldSegmentID demote to background so they never
	//    steal the reserved foreground slot from new HEAD(main).
	updatedQueued := false
	for _, entry := range cm.queued {
		if entry == nil || entry.cancelled || entry.granted != nil {
			continue
		}
		if entry.req.SegmentID == segID && entry.req.SlotClass == TurnSlotForeground {
			if entry.req.FollowBranchHead {
				entry.req.SegmentID = newHead
			} else {
				entry.req.SlotClass = TurnSlotBackground
				entry.req.WakeupRole = model.WakeupRoleNonHuman
				if entry.req.Priority == PriorityUrgent {
					entry.req.Priority = PriorityNormal
				}
			}
			updatedQueued = true
		}
	}

	if !demotedAny && !updatedQueued {
		cm.mu.Unlock()
		return false
	}
	cm.metrics.ForegroundDemotions++
	cm.updatePeaksLocked(cm.now())
	cm.dispatchLocked()
	cm.mu.Unlock()

	for _, lease := range demotedLeases {
		lease.notifyDemoted()
	}
	return true
}

// ActiveLeaseForSegment returns an active (unreleased) lease bound to segmentID, if any.
func (cm *ConcurrencyManager) ActiveLeaseForSegment(segmentID string) *TurnLease {
	if cm == nil {
		return nil
	}
	segID := strings.TrimSpace(segmentID)
	if segID == "" {
		return nil
	}
	cm.mu.Lock()
	defer cm.mu.Unlock()
	for _, lease := range cm.active {
		if lease != nil && !lease.Released() && lease.SegmentID() == segID {
			return lease
		}
	}
	return nil
}

func (cm *ConcurrencyManager) cancelQueuedEntry(target *queuedTurnEntry) bool {
	if cm == nil || target == nil {
		return false
	}
	cm.mu.Lock()
	defer cm.mu.Unlock()

	for i, entry := range cm.queued {
		if entry == target {
			if entry.granted != nil || entry.cancelled {
				return false
			}
			entry.cancelled = true
			entry.cancelErr = ErrTurnQueueCancelled
			cm.queued = append(cm.queued[:i], cm.queued[i+1:]...)
			cm.metrics.QueuedCancelledBeforeRun++
			cm.metrics.LastUpdatedAt = cm.now()
			close(entry.ready)
			cm.dispatchLocked()
			return true
		}
	}
	return false
}

// CancelQueuedTurn removes a waiting item from the queue before it can ever start.
// Returns true if the item was cancelled while still queued (preventing spurious launch).
func (cm *ConcurrencyManager) CancelQueuedTurn(queueID string) bool {
	if cm == nil {
		return false
	}
	qid := strings.TrimSpace(queueID)
	if qid == "" {
		return false
	}
	cm.mu.Lock()
	defer cm.mu.Unlock()

	for i, entry := range cm.queued {
		if entry != nil && entry.queueID == qid {
			if entry.granted != nil || entry.cancelled {
				return false
			}
			entry.cancelled = true
			entry.cancelErr = ErrTurnQueueCancelled
			cm.queued = append(cm.queued[:i], cm.queued[i+1:]...)
			cm.metrics.QueuedCancelledBeforeRun++
			cm.metrics.LastUpdatedAt = cm.now()
			close(entry.ready)
			cm.dispatchLocked()
			return true
		}
	}
	return false
}

// CancelQueuedTurnsForSegment cancels all queued turns targeting segmentID before launch.
func (cm *ConcurrencyManager) CancelQueuedTurnsForSegment(segmentID string) int {
	if cm == nil {
		return 0
	}
	segID := strings.TrimSpace(segmentID)
	if segID == "" {
		return 0
	}
	return cm.cancelQueuedMatching(func(e *queuedTurnEntry) bool {
		return e.req.SegmentID == segID
	}, ErrTurnQueueCancelled)
}

// CancelQueuedByRef cancels all queued turns matching queueID or RefID (e.g. withdrawn msg_id).
func (cm *ConcurrencyManager) CancelQueuedByRef(refID string) int {
	if cm == nil {
		return 0
	}
	ref := strings.TrimSpace(refID)
	if ref == "" {
		return 0
	}
	return cm.cancelQueuedMatching(func(e *queuedTurnEntry) bool {
		return e.queueID == ref || e.req.RefID == ref
	}, ErrTurnQueueCancelled)
}

// CancelQueuedForeground cancels any foreground turn waiting in the queue (e.g. on CmdCancelTurn).
func (cm *ConcurrencyManager) CancelQueuedForeground() int {
	if cm == nil {
		return 0
	}
	return cm.cancelQueuedMatching(func(e *queuedTurnEntry) bool {
		return e.req.SlotClass == TurnSlotForeground
	}, ErrTurnQueueCancelled)
}

func (cm *ConcurrencyManager) cancelQueuedMatching(match func(*queuedTurnEntry) bool, err error) int {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	kept := cm.queued[:0]
	cancelled := 0
	for _, entry := range cm.queued {
		if entry != nil && !entry.cancelled && entry.granted == nil && match(entry) {
			entry.cancelled = true
			entry.cancelErr = err
			cm.metrics.QueuedCancelledBeforeRun++
			close(entry.ready)
			cancelled++
			continue
		}
		kept = append(kept, entry)
	}
	cm.queued = kept
	if cancelled > 0 {
		cm.metrics.LastUpdatedAt = cm.now()
		cm.dispatchLocked()
	}
	return cancelled
}

// ReleaseSegmentLeases force-releases any active leases still held by segmentID
// (e.g. on unexpected ACP subprocess exit or slot teardown). Idempotent via sync.Once.
func (cm *ConcurrencyManager) ReleaseSegmentLeases(segmentID string, reason LeaseReleaseReason) int {
	if cm == nil {
		return 0
	}
	segID := strings.TrimSpace(segmentID)
	if segID == "" {
		return 0
	}
	if reason == "" {
		reason = ReleaseReasonProcessExit
	}
	cm.mu.Lock()
	var matching []*TurnLease
	for _, lease := range cm.active {
		if lease != nil && lease.SegmentID() == segID {
			matching = append(matching, lease)
		}
	}
	cm.mu.Unlock()

	for _, lease := range matching {
		lease.Release(reason)
	}
	return len(matching)
}

// ReleaseAllLeases force-releases every active lease (used during Engine teardown).
func (cm *ConcurrencyManager) ReleaseAllLeases(reason LeaseReleaseReason) int {
	if cm == nil {
		return 0
	}
	if reason == "" {
		reason = ReleaseReasonProcessExit
	}
	cm.mu.Lock()
	all := make([]*TurnLease, 0, len(cm.active))
	for _, lease := range cm.active {
		if lease != nil {
			all = append(all, lease)
		}
	}
	cm.mu.Unlock()

	for _, lease := range all {
		lease.Release(reason)
	}
	return len(all)
}

// RecordForegroundFirstResponse records observed foreground first-response latency.
func (cm *ConcurrencyManager) RecordForegroundFirstResponse(d time.Duration) {
	if cm == nil {
		return
	}
	ms := d.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	cm.mu.Lock()
	cm.metrics.LastForegroundFirstRespMs = ms
	cm.metrics.LastUpdatedAt = cm.now()
	cm.mu.Unlock()
}

// RecordIdleProcessesReaped increments the reaped idle resident process counter.
func (cm *ConcurrencyManager) RecordIdleProcessesReaped(n uint64) {
	if cm == nil || n == 0 {
		return
	}
	cm.mu.Lock()
	cm.metrics.IdleProcessesReaped += n
	cm.metrics.LastUpdatedAt = cm.now()
	cm.mu.Unlock()
}

// UpdatePeakResidentProcesses updates the high-water mark for resident ACP processes.
func (cm *ConcurrencyManager) UpdatePeakResidentProcesses(total int) {
	if cm == nil || total <= 0 {
		return
	}
	cm.mu.Lock()
	if total > cm.metrics.PeakResidentProcesses {
		cm.metrics.PeakResidentProcesses = total
		cm.metrics.LastUpdatedAt = cm.now()
	}
	cm.mu.Unlock()
}

// ForegroundWaitReason returns a human-readable wait reason if a foreground turn is
// currently queued (e.g. waiting on a single-active-turn harness).
func (cm *ConcurrencyManager) ForegroundWaitReason() string {
	if cm == nil {
		return ""
	}
	cm.mu.Lock()
	defer cm.mu.Unlock()
	now := cm.now()
	for _, entry := range cm.queued {
		if entry != nil && !entry.cancelled && entry.req.SlotClass == TurnSlotForeground {
			info := cm.describeQueuedLocked(entry, now)
			return info.WaitDetail
		}
	}
	return ""
}

// Close rejects future acquisitions, wakes all queued waiters with ErrEngineClosed,
// and releases all remaining active leases cleanly.
func (cm *ConcurrencyManager) Close() {
	if cm == nil {
		return
	}
	cm.mu.Lock()
	cm.closed = true
	queued := cm.queued
	cm.queued = nil
	active := make([]*TurnLease, 0, len(cm.active))
	for _, lease := range cm.active {
		if lease != nil {
			active = append(active, lease)
		}
	}
	for _, entry := range queued {
		if entry != nil && !entry.cancelled && entry.granted == nil {
			entry.cancelled = true
			entry.cancelErr = ErrEngineClosed
			close(entry.ready)
		}
	}
	cm.mu.Unlock()

	for _, lease := range active {
		lease.Release(ReleaseReasonProcessExit)
	}
}

func (cm *ConcurrencyManager) releaseLease(lease *TurnLease, reason LeaseReleaseReason) {
	cm.mu.Lock()
	if _, exists := cm.active[lease.id]; !exists {
		cm.mu.Unlock()
		return
	}
	delete(cm.active, lease.id)
	cm.metrics.TotalReleased++
	switch reason {
	case ReleaseReasonSuccess:
		cm.metrics.ReleasedBySuccess++
	case ReleaseReasonError:
		cm.metrics.ReleasedByError++
	case ReleaseReasonCancelled:
		cm.metrics.ReleasedByCancelled++
	case ReleaseReasonProcessExit:
		cm.metrics.ReleasedByProcessExit++
	case ReleaseReasonYielded:
		cm.metrics.ReleasedByYield++
	}
	cm.metrics.LastUpdatedAt = cm.now()
	var cb func()
	if !cm.closed {
		cm.dispatchLocked()
		cb = cm.onSlotFreed
	}
	cm.mu.Unlock()
	if cb != nil {
		cb()
	}
}

func (cm *ConcurrencyManager) grantLeaseLocked(req TurnAcquireRequest, now time.Time) *TurnLease {
	cm.nextSeq++
	id := fmt.Sprintf("lease-%06d", cm.nextSeq)
	normH := model.NormalizeHarnessID(string(req.Harness))
	lease := &TurnLease{
		id:        id,
		manager:   cm,
		segmentID: strings.TrimSpace(req.SegmentID),
		branchRef: strings.TrimSpace(req.BranchRef),
		taskID:    strings.TrimSpace(req.TaskID),
		harness:   req.Harness,
		normHarn:  normH,
		class:     req.SlotClass,
		startedAt: now,
	}
	cm.active[id] = lease
	cm.metrics.TotalAcquired++
	cm.updatePeaksLocked(now)
	return lease
}

func (cm *ConcurrencyManager) updatePeaksLocked(now time.Time) {
	fg, bg := cm.countActiveLocked()
	total := fg + bg
	if fg > cm.metrics.PeakForegroundActiveTurns {
		cm.metrics.PeakForegroundActiveTurns = fg
	}
	if bg > cm.metrics.PeakBackgroundActiveTurns {
		cm.metrics.PeakBackgroundActiveTurns = bg
	}
	if total > cm.metrics.PeakTotalActiveTurns {
		cm.metrics.PeakTotalActiveTurns = total
	}
	cm.metrics.LastUpdatedAt = now
}

func (cm *ConcurrencyManager) countActiveLocked() (fgActive, bgActive int) {
	for _, lease := range cm.active {
		if lease == nil {
			continue
		}
		if lease.Class() == TurnSlotForeground {
			fgActive++
		} else {
			bgActive++
		}
	}
	return fgActive, bgActive
}

func (cm *ConcurrencyManager) activeForHarnessLocked(normHarness string) (int, []string) {
	if normHarness == "" {
		return 0, nil
	}
	var segs []string
	count := 0
	for _, lease := range cm.active {
		if lease == nil || lease.normHarn != normHarness {
			continue
		}
		count++
		if sid := lease.SegmentID(); sid != "" && !slices.Contains(segs, sid) {
			segs = append(segs, sid)
		}
	}
	sort.Strings(segs)
	return count, segs
}

func (cm *ConcurrencyManager) activeSegmentsByClassLocked(fgOnly bool) []string {
	var segs []string
	for _, lease := range cm.active {
		if lease == nil {
			continue
		}
		sid := lease.SegmentID()
		if sid == "" {
			continue
		}
		isFG := lease.Class() == TurnSlotForeground
		if fgOnly && !isFG {
			continue
		}
		if !fgOnly && isFG {
			continue
		}
		if !slices.Contains(segs, sid) {
			segs = append(segs, sid)
		}
	}
	sort.Strings(segs)
	return segs
}

func (cm *ConcurrencyManager) nonDreamQueuedCountLocked() int {
	n := 0
	for _, e := range cm.queued {
		if e != nil && !e.cancelled && e.granted == nil && e.req.SlotClass != TurnSlotDream {
			n++
		}
	}
	return n
}

func (cm *ConcurrencyManager) harnessCapLocked(h model.HarnessKind) int {
	nk := model.NormalizeHarnessID(string(h))
	if nk == "" || len(cm.cfg.HarnessMaxActiveTurns) == 0 {
		return 0
	}
	return cm.cfg.HarnessMaxActiveTurns[nk]
}

func (cm *ConcurrencyManager) canAdmitLocked(req TurnAcquireRequest, now time.Time) (bool, QueueWaitReasonCode, string, []string, []string) {
	// Dimension 0: At most one active turn lease per concrete SegmentID so a second
	// concurrent turn on the same segment queues cleanly without wasting a global slot
	// while blocked on the per-segment turn mutex.
	if segID := strings.TrimSpace(req.SegmentID); segID != "" {
		for _, lease := range cm.active {
			if lease != nil && lease.SegmentID() == segID {
				detail := fmt.Sprintf("queued: segment %q already has an active turn in flight", segID)
				return false, WaitReasonSegmentBusy, detail, []string{segID}, []string{"wait", "cancel_queued"}
			}
		}
	}

	// Dimension 1: Per-harness physical concurrency limit applies across ALL classes,
	// including foreground, so a single-active-turn harness explicitly queues rather than colliding.
	normH := model.NormalizeHarnessID(string(req.Harness))
	if hCap := cm.harnessCapLocked(req.Harness); hCap > 0 {
		hActive, blockers := cm.activeForHarnessLocked(normH)
		if hActive >= hCap {
			actions := []string{"wait", "cancel_queued"}
			for _, seg := range blockers {
				actions = append(actions, "doro segment steer --interrupt "+seg)
			}
			blockerDesc := "active turn"
			if len(blockers) > 0 {
				blockerDesc = strings.Join(blockers, ", ")
			}
			detail := fmt.Sprintf("queued: harness %q supports %d active turn(s) (%d/%d occupied by %s)",
				normH, hCap, hActive, hCap, blockerDesc)
			return false, WaitReasonHarnessConcurrencyCap, detail, blockers, actions
		}
	}

	fgActive, bgActive := cm.countActiveLocked()

	// Dimension 2: Local Core slot class capacity (reserved foreground vs background vs dream).
	switch req.SlotClass {
	case TurnSlotForeground:
		if fgActive >= cm.cfg.ReservedForegroundSlots {
			blockers := cm.activeSegmentsByClassLocked(true)
			detail := fmt.Sprintf("queued: foreground interactive slot busy (%d/%d active)", fgActive, cm.cfg.ReservedForegroundSlots)
			return false, WaitReasonForegroundBusy, detail, blockers, []string{"wait", "cancel_queued"}
		}
		return true, WaitReasonNone, "", nil, nil

	case TurnSlotDream:
		if cm.cfg.DreamDeferUnderLoad {
			nonDreamQueued := cm.nonDreamQueuedCountLocked()
			if fgActive > 0 || bgActive > 0 || nonDreamQueued > 0 {
				var blockers []string
				for _, lease := range cm.active {
					if lease != nil {
						if sid := lease.SegmentID(); sid != "" && !slices.Contains(blockers, sid) {
							blockers = append(blockers, sid)
						}
					}
				}
				sort.Strings(blockers)
				detail := fmt.Sprintf("deferred: dream paused while system busy (fg=%d, bg=%d, queued=%d)", fgActive, bgActive, nonDreamQueued)
				return false, WaitReasonDreamDeferred, detail, blockers, []string{"wait"}
			}
		}
		if bgActive >= cm.cfg.MaxBackgroundActiveTurns {
			blockers := cm.activeSegmentsByClassLocked(false)
			detail := fmt.Sprintf("deferred: background slots full (%d/%d active)", bgActive, cm.cfg.MaxBackgroundActiveTurns)
			return false, WaitReasonDreamDeferred, detail, blockers, []string{"wait"}
		}
		return true, WaitReasonNone, "", nil, nil

	default: // TurnSlotBackground
		if bgActive > cm.cfg.MaxBackgroundActiveTurns {
			blockers := cm.activeSegmentsByClassLocked(false)
			detail := fmt.Sprintf("queued: background draining demoted foreground turn (%d/%d active; occupied by %s)",
				bgActive, cm.cfg.MaxBackgroundActiveTurns, strings.Join(blockers, ", "))
			return false, WaitReasonBackgroundDraining, detail, blockers, []string{"wait", "cancel_queued"}
		}
		if bgActive >= cm.cfg.MaxBackgroundActiveTurns {
			blockers := cm.activeSegmentsByClassLocked(false)
			detail := fmt.Sprintf("queued: background concurrency limit reached (%d/%d active; occupied by %s)",
				bgActive, cm.cfg.MaxBackgroundActiveTurns, strings.Join(blockers, ", "))
			return false, WaitReasonBackgroundSlotsFull, detail, blockers, []string{"wait", "cancel_queued"}
		}
		return true, WaitReasonNone, "", nil, nil
	}
}

func (cm *ConcurrencyManager) effectivePriorityLocked(entry *queuedTurnEntry, now time.Time) int {
	if entry == nil {
		return 0
	}
	base := entry.req.Priority
	if entry.req.SlotClass != TurnSlotBackground {
		return base
	}
	interval := cm.cfg.AgingBoostInterval
	if interval <= 0 {
		interval = DefaultAgingBoostInterval
	}
	waited := now.Sub(entry.enqueuedAt)
	if waited <= 0 {
		return base
	}
	boost := int(waited / interval)
	return base + boost
}

func slotClassRank(c TurnSlotClass) int {
	switch c {
	case TurnSlotForeground:
		return 3
	case TurnSlotBackground:
		return 2
	case TurnSlotDream:
		return 1
	default:
		return 0
	}
}

func (cm *ConcurrencyManager) dispatchLocked() {
	if cm.closed || len(cm.queued) == 0 {
		return
	}
	for {
		now := cm.now()
		bestIdx := -1
		var bestRank int
		var bestEffPrio int
		var bestEnq time.Time
		var bestSeq uint64

		for i, entry := range cm.queued {
			if entry == nil || entry.cancelled || entry.granted != nil {
				continue
			}
			admitted, _, _, _, _ := cm.canAdmitLocked(entry.req, now)
			if !admitted {
				continue
			}
			rank := slotClassRank(entry.req.SlotClass)
			effPrio := cm.effectivePriorityLocked(entry, now)
			better := false
			if bestIdx == -1 {
				better = true
			} else if rank != bestRank {
				better = rank > bestRank
			} else if effPrio != bestEffPrio {
				better = effPrio > bestEffPrio
			} else if !entry.enqueuedAt.Equal(bestEnq) {
				better = entry.enqueuedAt.Before(bestEnq)
			} else {
				better = entry.seq < bestSeq
			}
			if better {
				bestIdx = i
				bestRank = rank
				bestEffPrio = effPrio
				bestEnq = entry.enqueuedAt
				bestSeq = entry.seq
			}
		}

		if bestIdx == -1 {
			return
		}
		chosen := cm.queued[bestIdx]
		cm.queued = append(cm.queued[:bestIdx], cm.queued[bestIdx+1:]...)
		lease := cm.grantLeaseLocked(chosen.req, now)
		chosen.granted = lease
		close(chosen.ready)
	}
}

func (cm *ConcurrencyManager) removeQueuedEntryLocked(target *queuedTurnEntry) {
	for i, e := range cm.queued {
		if e == target {
			cm.queued = append(cm.queued[:i], cm.queued[i+1:]...)
			return
		}
	}
}

func (cm *ConcurrencyManager) describeQueuedLocked(entry *queuedTurnEntry, now time.Time) QueuedTurnInfo {
	_, reason, detail, blockers, actions := cm.canAdmitLocked(entry.req, now)
	waitDur := now.Sub(entry.enqueuedAt)
	if waitDur < 0 {
		waitDur = 0
	}
	return QueuedTurnInfo{
		QueueID:            entry.queueID,
		RefID:              entry.req.RefID,
		SegmentID:          entry.req.SegmentID,
		BranchRef:          entry.req.BranchRef,
		TaskID:             entry.req.TaskID,
		Harness:            entry.req.Harness,
		SlotClass:          entry.req.SlotClass,
		BasePriority:       entry.req.Priority,
		EffectivePriority:  cm.effectivePriorityLocked(entry, now),
		EnqueuedAt:         entry.enqueuedAt,
		WaitDurationMs:     waitDur.Milliseconds(),
		WaitReason:         reason,
		WaitDetail:         detail,
		BlockingSegmentIDs: blockers,
		SuggestedActions:   actions,
	}
}

// Snapshot builds a complete point-in-time occupancy & queue wait-reason report.
func (cm *ConcurrencyManager) Snapshot(activeProcs, idleProcs int, procInfos []ResidentProcessInfo) ConcurrencySnapshot {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	now := cm.now()
	fgActive, bgActive := cm.countActiveLocked()
	totalProcs := activeProcs + idleProcs
	if totalProcs > cm.metrics.PeakResidentProcesses {
		cm.metrics.PeakResidentProcesses = totalProcs
	}

	activeList := make([]ActiveTurnInfo, 0, len(cm.active))
	harnessMap := make(map[string]*HarnessOccupancy)
	ensureHarness := func(h string) *HarnessOccupancy {
		nh := model.NormalizeHarnessID(h)
		if nh == "" {
			nh = "default"
		}
		ho, ok := harnessMap[nh]
		if !ok {
			ho = &HarnessOccupancy{
				Harness:  nh,
				MaxTurns: cm.cfg.HarnessMaxActiveTurns[nh],
			}
			harnessMap[nh] = ho
		}
		return ho
	}
	for h, capVal := range cm.cfg.HarnessMaxActiveTurns {
		ho := ensureHarness(h)
		ho.MaxTurns = capVal
	}

	for _, lease := range cm.active {
		if lease == nil {
			continue
		}
		lease.mu.RLock()
		segID := lease.segmentID
		info := ActiveTurnInfo{
			LeaseID:       lease.id,
			SegmentID:     segID,
			BranchRef:     lease.branchRef,
			TaskID:        lease.taskID,
			Harness:       lease.harness,
			SlotClass:     lease.class,
			DemotedFromFG: lease.demotedFromFG,
			StartedAt:     lease.startedAt,
		}
		lease.mu.RUnlock()
		activeList = append(activeList, info)

		ho := ensureHarness(string(lease.harness))
		ho.ActiveTurns++
		if segID != "" && !slices.Contains(ho.ActiveSegIDs, segID) {
			ho.ActiveSegIDs = append(ho.ActiveSegIDs, segID)
		}
	}
	sort.Slice(activeList, func(i, j int) bool {
		return activeList[i].LeaseID < activeList[j].LeaseID
	})

	queuedList := make([]QueuedTurnInfo, 0, len(cm.queued))
	for _, entry := range cm.queued {
		if entry == nil || entry.cancelled || entry.granted != nil {
			continue
		}
		qInfo := cm.describeQueuedLocked(entry, now)
		queuedList = append(queuedList, qInfo)
		ho := ensureHarness(string(entry.req.Harness))
		ho.QueuedTurns++
	}
	sort.Slice(queuedList, func(i, j int) bool {
		ri, rj := slotClassRank(queuedList[i].SlotClass), slotClassRank(queuedList[j].SlotClass)
		if ri != rj {
			return ri > rj
		}
		if queuedList[i].EffectivePriority != queuedList[j].EffectivePriority {
			return queuedList[i].EffectivePriority > queuedList[j].EffectivePriority
		}
		return queuedList[i].EnqueuedAt.Before(queuedList[j].EnqueuedAt)
	})

	harnessList := make([]HarnessOccupancy, 0, len(harnessMap))
	for _, ho := range harnessMap {
		sort.Strings(ho.ActiveSegIDs)
		ho.Saturated = ho.MaxTurns > 0 && ho.ActiveTurns >= ho.MaxTurns
		harnessList = append(harnessList, *ho)
	}
	sort.Slice(harnessList, func(i, j int) bool {
		return harnessList[i].Harness < harnessList[j].Harness
	})

	return ConcurrencySnapshot{
		Config:                  NormalizeConcurrencyConfig(cm.cfg),
		ForegroundActive:        fgActive,
		ForegroundLimit:         cm.cfg.ReservedForegroundSlots,
		BackgroundActive:        bgActive,
		BackgroundLimit:         cm.cfg.MaxBackgroundActiveTurns,
		BackgroundDraining:      bgActive > cm.cfg.MaxBackgroundActiveTurns,
		TotalActiveTurns:        fgActive + bgActive,
		ActiveResidentProcesses: activeProcs,
		IdleResidentProcesses:   idleProcs,
		TotalResidentProcesses:  totalProcs,
		IdleResidentLimit:       cm.cfg.MaxIdleResidentProcesses,
		QueuedCount:             len(queuedList),
		ActiveTurns:             activeList,
		QueuedTurns:             queuedList,
		HarnessOccupancy:        harnessList,
		ResidentProcesses:       procInfos,
		Metrics:                 cm.metrics,
		Boundary: ConcurrencyBoundaryNote{
			VerificationMode:          P301MockVerificationMode,
			RealCapacityAndPerfStatus: P302PendingRealCapacityStatus,
			Note:                      "Development concurrency & foreground-slot behavior is verified with controllable blocking mock ACP drivers; real-harness concurrency capacity, peak throughput, and real-model first-response latency remain 待实测 on real devices (D158).",
		},
	}
}

// --- Context helpers for passing priority & held leases through unified segment execution ---

type ctxKeyTurnLease struct{}
type ctxKeyTurnPriority struct{}
type ctxKeyTurnDemotedNotify struct{}

func withTurnDemotedNotify(ctx context.Context, fn func()) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ctxKeyTurnDemotedNotify{}, fn)
}

func turnDemotedNotifyFromContext(ctx context.Context) func() {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(ctxKeyTurnDemotedNotify{}).(func())
	return fn
}

func withHeldTurnLease(ctx context.Context, lease *TurnLease) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ctxKeyTurnLease{}, lease)
}

func turnLeaseFromContext(ctx context.Context) *TurnLease {
	if ctx == nil {
		return nil
	}
	lease, _ := ctx.Value(ctxKeyTurnLease{}).(*TurnLease)
	return lease
}

// WithTurnPriority attaches a scheduling priority for background segment turns.
func WithTurnPriority(ctx context.Context, priority int) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ctxKeyTurnPriority{}, priority)
}

func turnPriorityFromContext(ctx context.Context, fallback int) int {
	if ctx == nil {
		return fallback
	}
	if p, ok := ctx.Value(ctxKeyTurnPriority{}).(int); ok {
		return p
	}
	return fallback
}

// --- Engine Integration Methods (P3-02) ---

// Concurrency returns the Engine's unified segment concurrency & slot manager.
func (e *Engine) Concurrency() *ConcurrencyManager {
	if e == nil {
		return newConcurrencyManager(DefaultConcurrencyConfig(), time.Now)
	}
	if e.concurrency != nil {
		return e.concurrency
	}
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()
	if e.concurrency == nil {
		e.concurrency = newConcurrencyManager(DefaultConcurrencyConfig(), e.nowFn)
	}
	return e.concurrency
}

// ConcurrencyConfig returns the live P3-02 concurrency configuration.
func (e *Engine) ConcurrencyConfig() ConcurrencyConfig {
	return e.Concurrency().Config()
}

// SetConcurrencyConfig updates the P3-02 concurrency limits and re-evaluates queued turns
// and idle process residency immediately.
func (e *Engine) SetConcurrencyConfig(cfg ConcurrencyConfig) {
	e.Concurrency().SetConfig(cfg)
	e.EnforceIdleResidentLimit()
}

// SetHarnessMaxActiveTurns tightens or relaxes a harness's actual active turn cap.
func (e *Engine) SetHarnessMaxActiveTurns(harness model.HarnessKind, maxActive int) {
	e.Concurrency().SetHarnessMaxActiveTurns(harness, maxActive)
}

// ConcurrencySnapshot returns a complete live report of active turns, queued items with
// wait reasons/blockers, per-harness occupancy, resident active/idle processes, and peaks.
func (e *Engine) ConcurrencySnapshot() ConcurrencySnapshot {
	activeProcs, idleProcs, infos := e.collectResidentProcesses()
	return e.Concurrency().Snapshot(activeProcs, idleProcs, infos)
}

// CancelQueuedTurn cancels a queued turn by QueueID before it launches.
func (e *Engine) CancelQueuedTurn(queueID string) bool {
	return e.Concurrency().CancelQueuedTurn(queueID)
}

// CancelSegmentQueuedTurns cancels all queued turns targeting segmentID before launch.
func (e *Engine) CancelSegmentQueuedTurns(segmentID string) int {
	return e.Concurrency().CancelQueuedTurnsForSegment(segmentID)
}

// NotifySegmentProcessExit records an unexpected ACP subprocess exit for segmentID,
// releasing ONLY that segment's currently in-flight turn lease with ReleaseReasonProcessExit
// BEFORE cancelling its context (preventing cancel-vs-process_exit race and avoiding release
// of unrelated queued/next-turn leases), while preserving persisted ACPSessionID.
func (e *Engine) NotifySegmentProcessExit(segmentID string) int {
	segID := strings.TrimSpace(segmentID)
	if segID == "" {
		return 0
	}
	var cancel context.CancelFunc
	var activeLease *TurnLease
	e.slotsMu.RLock()
	slot := e.slots[segID]
	e.slotsMu.RUnlock()
	if slot != nil {
		slot.stateMu.Lock()
		cancel = slot.turnCancel
		activeLease = slot.activeLease
		slot.inFlight = false
		slot.turnPhase = model.TurnPhaseIdle
		slot.turnCancel = nil
		slot.activeLease = nil
		slot.stateMu.Unlock()
	}
	released := 0
	if activeLease != nil {
		if !activeLease.Released() {
			activeLease.Release(ReleaseReasonProcessExit)
			released = 1
		}
	} else {
		released = e.Concurrency().ReleaseSegmentLeases(segID, ReleaseReasonProcessExit)
	}
	if cancel != nil {
		cancel()
	}
	return released
}

// SegmentTurnSubmitRequest submits a foreground or background segment turn through
// the unified P3-02 concurrency scheduler with explicit cancellation and observability.
type SegmentTurnSubmitRequest struct {
	QueueID     string
	RefID       string
	SegmentID   string
	Prompt      string
	Priority    int
	SlotClass   TurnSlotClass // optional; inferred from segment role/HEAD(main) when empty
	WakeupRole  model.WakeupRole
	EventSource string
	OnQueued    func(QueuedTurnInfo)
}

// SubmittedSegmentTurn is a handle to a queued or running segment turn managed by P3-02.
type SubmittedSegmentTurn struct {
	queueID   string
	segmentID string
	engine    *Engine
	cancelFn  context.CancelFunc
	startedCh chan struct{}
	doneCh    chan struct{}
	started   atomic.Bool
	running   atomic.Bool

	mu          sync.Mutex
	queuedEntry *queuedTurnEntry
	lease       *TurnLease
	msg         model.HistoryMessage
	err         error
}

// QueueID returns the scheduler queue identifier usable with Engine.CancelQueuedTurn.
func (s *SubmittedSegmentTurn) QueueID() string {
	if s == nil {
		return ""
	}
	return s.queueID
}

// Started returns a channel closed once the turn has acquired its slot and started executing.
func (s *SubmittedSegmentTurn) Started() <-chan struct{} {
	return s.startedCh
}

// Cancel cancels this turn: if still queued it is removed before launch (zero prompt calls);
// if currently running its execution context and live ACP turn (including after any
// checkpoint_rotate segment rebind) are cancelled cleanly. Calling Cancel on an already
// completed handle is a safe no-op and never cancels a newer turn on the same segment.
func (s *SubmittedSegmentTurn) Cancel() {
	if s == nil {
		return
	}
	if s.engine != nil {
		s.mu.Lock()
		entry := s.queuedEntry
		s.mu.Unlock()
		if entry != nil {
			if s.engine.Concurrency().cancelQueuedEntry(entry) {
				// Cancelled cleanly by exact entry pointer while still queued:
				// skip cancelFn() so AcquireTurnSlot wakes deterministically with ErrTurnQueueCancelled
				// and duplicate caller-supplied QueueIDs never cancel an unrelated waiter.
				return
			}
		} else if s.queueID != "" && s.engine.CancelQueuedTurn(s.queueID) {
			return
		}
	}
	if s.cancelFn != nil {
		s.cancelFn()
	}
	if s.running.Load() && s.engine != nil {
		s.mu.Lock()
		targetSeg := s.segmentID
		if s.lease != nil {
			if liveSeg := s.lease.SegmentID(); liveSeg != "" {
				targetSeg = liveSeg
			}
		}
		s.mu.Unlock()
		if targetSeg != "" && s.running.Load() {
			_, _ = s.engine.cancelSegmentSlotTurn(targetSeg)
		}
	}
}

// Wait blocks until the submitted turn finishes, errors, or is cancelled.
func (s *SubmittedSegmentTurn) Wait(ctx context.Context) (model.HistoryMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-s.doneCh:
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.msg, s.err
	case <-ctx.Done():
		return model.HistoryMessage{}, ctx.Err()
	}
}

// SubmitSegmentTurn enqueues a segment turn into the P3-02 concurrency scheduler and
// executes it via ExecuteSegmentTurn once admitted. Returns immediately once registered
// so callers can inspect queue state, cancel queued turns, or await completion concurrently.
func (e *Engine) SubmitSegmentTurn(ctx context.Context, req SegmentTurnSubmitRequest) (*SubmittedSegmentTurn, error) {
	if err := e.ensureRunning(); err != nil {
		return nil, err
	}
	if e.standalone {
		return nil, ErrStandaloneInference
	}
	segID := strings.TrimSpace(req.SegmentID)
	if segID == "" {
		return nil, errors.New("core: segment_id is required")
	}

	node, br, err := e.store.ResolveSegmentOrRef(segID)
	if err != nil {
		return nil, err
	}
	cfg := e.getConfig()
	harness := firstNonEmptyHarness(node.Harness, cfg.Harness.Kind)

	slotClass, wakeupRole, eventSource, priority := resolveSegmentTurnScheduleMeta(node, br, req.SlotClass, req.WakeupRole, req.EventSource, req.Priority)
	if slotClass == TurnSlotForeground {
		if authErr := e.Concurrency().AuthorizeForegroundPreempt(wakeupRole, eventSource); authErr != nil {
			return nil, authErr
		}
	}

	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	qid := strings.TrimSpace(req.QueueID)
	if qid == "" {
		cm := e.Concurrency()
		cm.mu.Lock()
		cm.nextSeq++
		qid = fmt.Sprintf("subq-%06d", cm.nextSeq)
		cm.mu.Unlock()
	}

	handle := &SubmittedSegmentTurn{
		queueID:   qid,
		segmentID: node.SegmentID,
		engine:    e,
		cancelFn:  cancel,
		startedCh: make(chan struct{}),
		doneCh:    make(chan struct{}),
	}

	// Register synchronously into the wait queue if not immediately admissible, so
	// ConcurrencySnapshot() immediately reflects the queued item when SubmitSegmentTurn returns.
	registeredCh := make(chan struct{})
	var regOnce sync.Once
	markRegistered := func() {
		regOnce.Do(func() { close(registeredCh) })
	}

	go func() {
		defer close(handle.doneCh)
		defer cancel()

		acqReq := TurnAcquireRequest{
			QueueID:     qid,
			RefID:       strings.TrimSpace(req.RefID),
			SegmentID:   node.SegmentID,
			BranchRef:   br.Ref,
			TaskID:      node.TaskID,
			Harness:     harness,
			SlotClass:   slotClass,
			WakeupRole:  wakeupRole,
			EventSource: eventSource,
			Priority:    priority,
			AllowQueue:  true,
			onEntryQueued: func(e *queuedTurnEntry) {
				handle.mu.Lock()
				handle.queuedEntry = e
				handle.mu.Unlock()
			},
			OnQueued: func(info QueuedTurnInfo) {
				if req.OnQueued != nil {
					req.OnQueued(info)
				}
				// Signal registration AFTER OnQueued completes so SubmitSegmentTurn
				// establishes a strict happens-before edge for caller assertions.
				markRegistered()
			},
		}

		lease, acqErr := e.Concurrency().AcquireTurnSlot(runCtx, acqReq)
		if acqErr != nil {
			markRegistered()
			handle.mu.Lock()
			handle.err = acqErr
			handle.mu.Unlock()
			return
		}
		markRegistered()

		releaseReason := ReleaseReasonError
		defer func() {
			lease.Release(releaseReason)
		}()

		// Re-check cancellation before launching any ACP process or prompt.
		if runCtx.Err() != nil {
			releaseReason = ReleaseReasonCancelled
			handle.mu.Lock()
			handle.err = runCtx.Err()
			handle.mu.Unlock()
			return
		}

		handle.mu.Lock()
		handle.lease = lease
		handle.mu.Unlock()
		handle.started.Store(true)
		handle.running.Store(true)
		close(handle.startedCh)

		turnCtx := withHeldTurnLease(runCtx, lease)
		msg, runErr := e.ExecuteSegmentTurn(turnCtx, node.SegmentID, req.Prompt)
		handle.running.Store(false)
		releaseReason = classifyTurnReleaseReason(e, lease.SegmentID(), runCtx, runErr)

		handle.mu.Lock()
		handle.msg = msg
		handle.err = runErr
		handle.mu.Unlock()
	}()

	<-registeredCh
	return handle, nil
}

func resolveSegmentTurnScheduleMeta(
	node model.SegmentNode,
	br model.BranchRefState,
	explicitClass TurnSlotClass,
	explicitRole model.WakeupRole,
	explicitSource string,
	explicitPrio int,
) (TurnSlotClass, model.WakeupRole, string, int) {
	isCurrentMainFG := br.Ref == "main" && br.HeadSegmentID == node.SegmentID && !node.Background && node.Role == model.SegmentRoleMain

	slotClass := explicitClass
	if slotClass == "" {
		switch {
		case node.Role == model.SegmentRoleDream:
			slotClass = TurnSlotDream
		case isCurrentMainFG:
			slotClass = TurnSlotForeground
		default:
			slotClass = TurnSlotBackground
		}
	}

	wakeupRole := explicitRole
	eventSource := strings.TrimSpace(explicitSource)
	if wakeupRole == "" {
		if slotClass == TurnSlotForeground && eventSource == "" {
			wakeupRole = model.WakeupRoleMaster
		} else {
			wakeupRole = model.WakeupRoleNonHuman
		}
	}
	if eventSource == "" {
		switch slotClass {
		case TurnSlotForeground:
			eventSource = "master"
		case TurnSlotDream:
			eventSource = "dream"
		default:
			eventSource = "task_fork"
		}
	}

	priority := explicitPrio
	if priority == 0 {
		switch slotClass {
		case TurnSlotForeground:
			priority = PriorityUrgent
		case TurnSlotDream:
			priority = PriorityDream
		default:
			priority = PriorityNormal
		}
	}

	return slotClass, wakeupRole, eventSource, priority
}

func (e *Engine) acquireLeaseForSegmentTurn(
	ctx context.Context,
	node model.SegmentNode,
	br model.BranchRefState,
	harness model.HarnessKind,
) (lease *TurnLease, owned bool, err error) {
	if held := turnLeaseFromContext(ctx); held != nil {
		return held, false, nil
	}
	prio := turnPriorityFromContext(ctx, 0)
	slotClass, wakeupRole, eventSource, effPrio := resolveSegmentTurnScheduleMeta(node, br, "", "", "", prio)
	lease, err = e.Concurrency().AcquireTurnSlot(ctx, TurnAcquireRequest{
		SegmentID:   node.SegmentID,
		BranchRef:   br.Ref,
		TaskID:      node.TaskID,
		Harness:     harness,
		SlotClass:   slotClass,
		WakeupRole:  wakeupRole,
		EventSource: eventSource,
		Priority:    effPrio,
		AllowQueue:  true,
	})
	if err != nil {
		return nil, false, err
	}
	return lease, true, nil
}

func classifyTurnReleaseReason(e *Engine, segmentID string, ctx context.Context, runErr error) LeaseReleaseReason {
	if runErr == nil {
		return ReleaseReasonSuccess
	}
	if errors.Is(runErr, ErrTurnYielded) {
		return ReleaseReasonYielded
	}
	if errors.Is(runErr, context.Canceled) || errors.Is(runErr, ErrTurnQueueCancelled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return ReleaseReasonCancelled
	}
	if e != nil && strings.TrimSpace(segmentID) != "" {
		e.slotsMu.RLock()
		slot := e.slots[strings.TrimSpace(segmentID)]
		e.slotsMu.RUnlock()
		if slot != nil {
			slot.stateMu.RLock()
			c := slot.acpClient
			slot.stateMu.RUnlock()
			if c != nil && !c.Alive() {
				return ReleaseReasonProcessExit
			}
		}
	}
	return ReleaseReasonError
}

// --- Idle Process Residency Counting & LRU / Timeout Reaping (D146) ---

func (e *Engine) collectResidentProcesses() (activeCount int, idleCount int, infos []ResidentProcessInfo) {
	if e == nil {
		return 0, 0, nil
	}

	// Track unique live ACP runners so shared native-fork processes are counted once,
	// and a process shared by one active slot + one idle slot is counted as active (not idle).
	type procRec struct {
		info     ResidentProcessInfo
		inFlight bool
	}
	byClient := make(map[acpclient.SessionRunner]*procRec)

	e.slotsMu.RLock()
	slots := make([]*segmentSlot, 0, len(e.slots))
	for _, sl := range e.slots {
		if sl != nil {
			slots = append(slots, sl)
		}
	}
	e.slotsMu.RUnlock()

	for _, sl := range slots {
		sl.stateMu.RLock()
		c := sl.acpClient
		inFlight := sl.inFlight
		segID := sl.segmentID
		sid := sl.acpSessionID
		h := sl.harness
		lastAct := sl.lastActiveAt
		sl.stateMu.RUnlock()

		if c == nil || !c.Alive() {
			continue
		}
		if existing, ok := byClient[c]; ok {
			if inFlight {
				existing.inFlight = true
				existing.info.InFlight = true
				existing.info.Idle = false
			}
			if lastAct.After(existing.info.LastActiveAt) {
				existing.info.LastActiveAt = lastAct
			}
			continue
		}
		byClient[c] = &procRec{
			inFlight: inFlight,
			info: ResidentProcessInfo{
				SegmentID:    segID,
				Harness:      h,
				ACPSessionID: sid,
				InFlight:     inFlight,
				Idle:         !inFlight,
				LastActiveAt: lastAct,
			},
		}
	}

	// Also account for the legacy continuous main e.acpClient if alive and not already tracked.
	e.turnMu.RLock()
	mainClient := e.activeClient
	mainBusy := e.busy
	mainSessID := e.activeSessionID
	e.turnMu.RUnlock()
	if mainClient == nil && e.acpMu.TryLock() {
		mainClient = e.acpClient
		e.acpMu.Unlock()
	}
	if mainClient != nil && mainClient.Alive() {
		if existing, ok := byClient[mainClient]; ok {
			if mainBusy {
				existing.inFlight = true
				existing.info.InFlight = true
				existing.info.Idle = false
			}
		} else {
			var mainSegID string
			var lastReply time.Time
			if e.store != nil {
				if st, err := e.store.GetSegmentState(); err == nil {
					mainSegID = st.SegmentID
					lastReply = st.LastReplyAt
					if mainSessID == "" {
						mainSessID = st.ACPSessionID
					}
				}
			}
			byClient[mainClient] = &procRec{
				inFlight: mainBusy,
				info: ResidentProcessInfo{
					SegmentID:    firstNonEmptyString(mainSegID, "main"),
					Harness:      e.getConfig().Harness.Kind,
					ACPSessionID: mainSessID,
					InFlight:     mainBusy,
					Idle:         !mainBusy,
					LastActiveAt: lastReply,
				},
			}
		}
	}

	if dreamClient, dreamHarness := e.Concurrency().activeDreamRunner(); dreamClient != nil && dreamClient.Alive() {
		if _, exists := byClient[dreamClient]; !exists {
			byClient[dreamClient] = &procRec{
				inFlight: true,
				info: ResidentProcessInfo{
					SegmentID: "dream",
					Harness:   dreamHarness,
					InFlight:  true,
					Idle:      false,
				},
			}
		}
	}

	infos = make([]ResidentProcessInfo, 0, len(byClient))
	for _, rec := range byClient {
		if rec.inFlight {
			activeCount++
		} else {
			idleCount++
		}
		infos = append(infos, rec.info)
	}
	sort.Slice(infos, func(i, j int) bool {
		return infos[i].SegmentID < infos[j].SegmentID
	})
	e.Concurrency().UpdatePeakResidentProcesses(activeCount + idleCount)
	return activeCount, idleCount, infos
}

// EnforceIdleResidentLimit trims excess idle resident ACP processes down to
// ConcurrencyConfig.MaxIdleResidentProcesses (LRU first, preserving ACPSessionID in bbolt,
// and never touching any in-flight turn process).
func (e *Engine) EnforceIdleResidentLimit() int {
	return e.reapIdleSegmentSlotsInternal(e.now(), false)
}

// ReapIdleSegmentSlots reaps idle segment ACP processes that exceeded IdleReapMinutes
// and enforces MaxIdleResidentProcesses (LRU first), keeping persisted ACPSessionID intact.
func (e *Engine) ReapIdleSegmentSlots(now time.Time) int {
	return e.reapIdleSegmentSlotsInternal(now, true)
}

func (e *Engine) reapIdleSegmentSlotsInternal(now time.Time, checkTimeout bool) int {
	if e == nil || e.standalone {
		return 0
	}
	cm := e.Concurrency()
	cm.reapMu.Lock()
	defer cm.reapMu.Unlock()

	appCfg := e.getConfig()
	concCfg := cm.Config()
	idleTimeout := time.Duration(appCfg.IdleReapMinutes) * time.Minute

	e.slotsMu.RLock()
	slots := make([]*segmentSlot, 0, len(e.slots))
	for _, sl := range e.slots {
		if sl != nil {
			slots = append(slots, sl)
		}
	}
	e.slotsMu.RUnlock()

	// Identify runners currently shared with any in-flight slot so we never reap them.
	busyRunners := make(map[acpclient.SessionRunner]bool)
	for _, sl := range slots {
		sl.stateMu.RLock()
		if sl.inFlight && sl.acpClient != nil {
			busyRunners[sl.acpClient] = true
		}
		sl.stateMu.RUnlock()
	}
	e.turnMu.RLock()
	if e.busy && e.activeClient != nil {
		busyRunners[e.activeClient] = true
	}
	e.turnMu.RUnlock()

	type idleCandidate struct {
		slot         *segmentSlot
		client       acpclient.SessionRunner
		lastActiveAt time.Time
		isMain       bool
		timedOut     bool
	}

	mainHeadID := e.currentSegmentID()
	if e.store != nil {
		if mainBr, ok, err := e.store.GetBranch("main"); err == nil && ok && mainBr.HeadSegmentID != "" {
			mainHeadID = mainBr.HeadSegmentID
		}
	}

	var candidates []idleCandidate
	for _, sl := range slots {
		sl.stateMu.RLock()
		c := sl.acpClient
		inFlight := sl.inFlight
		lastAct := sl.lastActiveAt
		segID := sl.segmentID
		sl.stateMu.RUnlock()

		if c == nil || !c.Alive() || inFlight || busyRunners[c] {
			continue
		}
		timedOut := checkTimeout && idleTimeout > 0 && !lastAct.IsZero() && now.Sub(lastAct) >= idleTimeout
		candidates = append(candidates, idleCandidate{
			slot:         sl,
			client:       c,
			lastActiveAt: lastAct,
			isMain:       segID == mainHeadID,
			timedOut:     timedOut,
		})
	}

	reaped := 0
	reapSlot := func(sl *segmentSlot) bool {
		if !sl.mu.TryLock() {
			return false
		}
		defer sl.mu.Unlock()

		sl.stateMu.Lock()
		c := sl.acpClient
		if c == nil || !c.Alive() || sl.inFlight {
			sl.stateMu.Unlock()
			return false
		}
		shared := sl.sharedClient
		sl.acpClient = nil
		sl.sharedClient = false
		sl.stateMu.Unlock()

		stillUsed := false
		e.slotsMu.RLock()
		for _, other := range e.slots {
			if other == nil || other == sl {
				continue
			}
			other.stateMu.RLock()
			if other.acpClient == c {
				stillUsed = true
			}
			other.stateMu.RUnlock()
			if stillUsed {
				break
			}
		}
		e.slotsMu.RUnlock()
		if !stillUsed {
			e.turnMu.RLock()
			if e.activeClient == c {
				stillUsed = true
			}
			e.turnMu.RUnlock()
		}

		if !shared && !stillUsed {
			_ = c.Close()
		}
		return true
	}

	// Pass 1: Reap any idle segment slot whose inactivity timeout has elapsed.
	remaining := make([]idleCandidate, 0, len(candidates))
	for _, cand := range candidates {
		if cand.timedOut {
			if reapSlot(cand.slot) {
				reaped++
				continue
			}
		}
		remaining = append(remaining, cand)
	}

	// Pass 2: Enforce MaxIdleResidentProcesses cap by evicting LRU idle processes
	// (evicting background slots before current main foreground head).
	_, curIdle, _ := e.collectResidentProcesses()
	if curIdle > concCfg.MaxIdleResidentProcesses {
		excess := curIdle - concCfg.MaxIdleResidentProcesses
		sort.Slice(remaining, func(i, j int) bool {
			if remaining[i].isMain != remaining[j].isMain {
				return !remaining[i].isMain
			}
			return remaining[i].lastActiveAt.Before(remaining[j].lastActiveAt)
		})
		for _, cand := range remaining {
			if excess <= 0 {
				break
			}
			if reapSlot(cand.slot) {
				reaped++
				excess--
			}
		}
		// If still over limit and the legacy main e.acpClient is idle with no pending queue, reap it too.
		if excess > 0 && !e.isBusy() {
			if pending, err := e.store.PendingQueueCount(); err == nil && pending == 0 {
				if e.acpMu.TryLock() {
					if !e.isBusy() && e.acpClient != nil && e.acpClient.Alive() {
						_ = e.closeACPClientLocked()
						reaped++
					}
					e.acpMu.Unlock()
				}
			}
		}
	}

	if reaped > 0 {
		e.Concurrency().RecordIdleProcessesReaped(uint64(reaped))
		e.emitStatusChanged()
	}
	return reaped
}

// detachMainForegroundToBackgroundSlot moves the legacy continuous main ACP runner and
// in-flight turn handles off Engine's main foreground fields into demotedSegID's dedicated
// segmentSlot so a newly forked foreground main segment (S2) can immediately start its own
// ACP session and run on the reserved foreground slot without blocking on S1 (D146, D163).
func (e *Engine) detachMainForegroundToBackgroundSlot(demotedSegID string) {
	segID := strings.TrimSpace(demotedSegID)
	if e == nil || segID == "" {
		return
	}

	e.acpMu.Lock()
	client := e.acpClient
	if client != nil {
		e.acpClient = nil
		e.acpClientEpoch = 0
	}
	e.acpMu.Unlock()

	e.turnMu.Lock()
	activeClient := e.activeClient
	sessID := e.activeSessionID
	turnCancel := e.turnCancel
	turnPhase := e.turnPhase
	e.busy = false
	e.turnPhase = model.TurnPhaseIdle
	e.activeClient = nil
	e.activeSessionID = ""
	e.activeMsgID = ""
	e.activeTurnEpoch = 0
	e.activeTurnToken = 0
	e.turnCancel = nil
	e.turnMu.Unlock()

	if client == nil {
		client = activeClient
	}
	if client == nil && turnCancel == nil {
		return
	}

	slot := e.getOrCreateSlot(segID)
	slot.stateMu.Lock()
	if !slot.inFlight {
		if turnPhase == "" || turnPhase == model.TurnPhaseIdle {
			turnPhase = model.TurnPhaseConstructing
		}
		slot.inFlight = true
		slot.turnPhase = turnPhase
		if client != nil {
			slot.acpClient = client
		}
		if strings.TrimSpace(sessID) != "" {
			slot.acpSessionID = strings.TrimSpace(sessID)
		}
		if turnCancel != nil {
			slot.turnCancel = turnCancel
		}
		if lease := e.Concurrency().ActiveLeaseForSegment(segID); lease != nil {
			slot.activeLease = lease
		}
		if slot.harness == "" {
			slot.harness = e.getConfig().Harness.Kind
		}
		slot.lastActiveAt = e.now().UTC()
	}
	slot.stateMu.Unlock()
}

// tryPreemptMainForegroundForMaster performs D163 passive preemptive fork when a master
// UI message (CmdSendMessage) arrives on main while the current foreground head segment
// is actively constructing (running tools), smoothly moving S1 to a background slot and
// advancing HEAD(main) to fresh foreground segment S2.
func (e *Engine) tryPreemptMainForegroundForMaster(segID, _ string) (string, bool) {
	if e == nil || e.standalone || e.store == nil {
		return "", false
	}
	segID = strings.TrimSpace(segID)
	if segID == "" {
		return "", false
	}
	initialNode, initialBr, err := e.store.ResolveSegmentOrRef(segID)
	if err != nil {
		return "", false
	}
	if initialBr.Ref != "main" || initialBr.HeadSegmentID != initialNode.SegmentID || initialNode.Background || initialBr.TakenOver || initialNode.IsTerminal() {
		return "", false
	}

	slot := e.getOrCreateSlot(initialNode.SegmentID)
	slot.ctrlMu.Lock()
	defer slot.ctrlMu.Unlock()

	node, br, err := e.store.ResolveSegmentOrRef(initialNode.SegmentID)
	if err != nil {
		return "", false
	}
	if br.Ref != "main" || br.HeadSegmentID != node.SegmentID || node.Background || br.TakenOver || node.IsTerminal() {
		return "", false
	}
	if e.getSegmentTurnPhase(node.SegmentID) != model.TurnPhaseConstructing {
		return "", false
	}

	demoted, newHead, _, change, pErr := e.store.PreemptForegroundSegmentAtomic(
		"main",
		model.SegmentNode{},
		node.WorkspaceID,
		"master_interrupt_during_construction",
	)
	if pErr != nil {
		return "", false
	}

	if e.segDocs != nil {
		if path, docErr := e.segDocs.EnsureSegmentFile(newHead); docErr == nil && path != "" {
			if saved, sErr := e.store.SetSegmentMarkdownPathAtomic(newHead.SegmentID, path); sErr == nil {
				newHead = saved
			}
		}
		notice := fmt.Sprintf(
			"Background construction segment %s continues in background (write_lease_held=%v). Do not duplicate its prior construction work; respond directly to master's new message.",
			demoted.SegmentID, demoted.WriteLeaseHeld,
		)
		_, _ = e.segDocs.AppendSegmentMessage(newHead, model.HistoryMessage{
			Speaker:         model.SpeakerSystem,
			Text:            notice,
			SegmentID:       newHead.SegmentID,
			SourceSegmentID: demoted.SegmentID,
		})
	}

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
	e.Concurrency().DemoteForegroundToBackgroundWithNewHead(demoted.SegmentID, newHead.SegmentID)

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

	return newHead.SegmentID, true
}
