package model

import (
	"slices"
	"strings"
	"time"
)

// WaitTicketStatus encodes the strictly monotonic lifecycle state of a durable
// P3-03 wait ticket (Issue #28, V3-03, D146).
type WaitTicketStatus string

const (
	// WaitTicketStatusPendingArm marks a pre-allocated ticket ("先发号、后派发")
	// persisted before wait registration completes so early receipts and crashes
	// before arming remain correlatable and durable.
	WaitTicketStatusPendingArm WaitTicketStatus = "pending_arm"
	// WaitTicketStatusArmed marks a ticket whose follow-up responsibility has been
	// durably saved before yielding the waiter's active inference turn slot.
	WaitTicketStatusArmed WaitTicketStatus = "armed"
	// WaitTicketStatusFulfilled marks a ticket whose authoritative matching result
	// won competition and produced the single effective wakeup.
	WaitTicketStatusFulfilled WaitTicketStatus = "fulfilled"
	// WaitTicketStatusTimedOut marks a ticket whose deadline elapsed while open.
	WaitTicketStatusTimedOut WaitTicketStatus = "timed_out"
	// WaitTicketStatusCancelled marks a cancelled wait that must never resurrect,
	// even across restarts or late receipt deliveries.
	WaitTicketStatusCancelled WaitTicketStatus = "cancelled"
)

// IsTerminal reports whether the wait ticket has reached a single authoritative
// terminal verdict and must ignore all subsequent competing deliveries.
func (s WaitTicketStatus) IsTerminal() bool {
	switch s {
	case WaitTicketStatusFulfilled, WaitTicketStatusTimedOut, WaitTicketStatusCancelled:
		return true
	default:
		return false
	}
}

// IsOpen reports whether the wait ticket is still awaiting arming or a result.
func (s WaitTicketStatus) IsOpen() bool {
	return s == WaitTicketStatusPendingArm || s == WaitTicketStatusArmed
}

// WaitTargetKind classifies the asynchronous dependency a waiter yields on.
type WaitTargetKind string

const (
	WaitTargetExternalCheck WaitTargetKind = "external_check"
	WaitTargetMasterInput   WaitTargetKind = "master_input"
	WaitTargetChildTask     WaitTargetKind = "child_task"
	WaitTargetCustom        WaitTargetKind = "custom"
)

const (
	waitTargetKeyExplicitPrefix = "explicit:"
	waitTargetKeyTypedPrefix    = "typed:"
)

func escapeWaitTargetKind(kind string) string {
	s := strings.ToLower(strings.TrimSpace(kind))
	s = strings.ReplaceAll(s, "%", "%25")
	s = strings.ReplaceAll(s, ":", "%3A")
	return s
}

// NormalizeWaitTargetKind canonicalizes target kinds, defaulting empty values to
// external_check and escaping separator characters on custom kinds so distinct
// (kind, ref) pairs cannot collide in CanonicalWaitTargetKey.
func NormalizeWaitTargetKind(k WaitTargetKind) WaitTargetKind {
	switch WaitTargetKind(strings.ToLower(strings.TrimSpace(string(k)))) {
	case "", WaitTargetExternalCheck:
		return WaitTargetExternalCheck
	case WaitTargetMasterInput:
		return WaitTargetMasterInput
	case WaitTargetChildTask:
		return WaitTargetChildTask
	case WaitTargetCustom:
		return WaitTargetCustom
	default:
		return WaitTargetKind(escapeWaitTargetKind(string(k)))
	}
}

// CanonicalWaitTargetKey constructs an injective, idempotent correlation key
// used to pair early results that arrive before wait registration completes.
// Explicit keys use a separate namespace ("explicit:") from typed (kind, ref)
// keys ("typed:<escaped-kind>:<ref>") so distinct wait targets never collide.
func CanonicalWaitTargetKey(kind WaitTargetKind, targetRef, explicitKey string) string {
	if k := strings.TrimSpace(explicitKey); k != "" {
		if strings.HasPrefix(k, waitTargetKeyExplicitPrefix) || strings.HasPrefix(k, waitTargetKeyTypedPrefix) {
			return k
		}
		return waitTargetKeyExplicitPrefix + k
	}
	ref := strings.TrimSpace(targetRef)
	if ref == "" {
		return ""
	}
	return waitTargetKeyTypedPrefix + escapeWaitTargetKind(string(NormalizeWaitTargetKind(kind))) + ":" + ref
}

// WaitOutcomeKind identifies the single authoritative winner of competition
// among completion, timeout, cancellation, and late/stale receipts.
type WaitOutcomeKind string

const (
	WaitOutcomeNone      WaitOutcomeKind = ""
	WaitOutcomeCompleted WaitOutcomeKind = "completed"
	WaitOutcomeTimedOut  WaitOutcomeKind = "timed_out"
	WaitOutcomeCancelled WaitOutcomeKind = "cancelled"
)

// WaitResumeStatus tracks the exactly-once post-wakeup resumption lifecycle,
// including model-free pending judgment preservation across restarts.
type WaitResumeStatus string

const (
	WaitResumeNone            WaitResumeStatus = ""
	WaitResumePending         WaitResumeStatus = "pending"
	WaitResumeInProgress      WaitResumeStatus = "in_progress"
	WaitResumePendingJudgment WaitResumeStatus = "pending_judgment"
	WaitResumeCompleted       WaitResumeStatus = "completed"
	WaitResumeSkipped         WaitResumeStatus = "skipped"
)

// WaitEvidenceDisposition classifies every receipt or competing event audited
// on a WaitTicket so duplicates, stale versions, and expired/late results are
// retained strictly as inspectable evidence without triggering a second resume.
type WaitEvidenceDisposition string

const (
	WaitEvidenceAcceptedWinner  WaitEvidenceDisposition = "accepted_winner"
	WaitEvidenceDuplicate       WaitEvidenceDisposition = "duplicate_ignored"
	WaitEvidenceStaleVersion    WaitEvidenceDisposition = "stale_version_ignored"
	WaitEvidenceLateAfterClose  WaitEvidenceDisposition = "late_after_terminal_ignored"
	WaitEvidenceExpiredReceipt  WaitEvidenceDisposition = "expired_ignored"
	WaitEvidenceCancelledTicket WaitEvidenceDisposition = "cancelled_ticket_ignored"
	WaitEvidenceConditionUnmet  WaitEvidenceDisposition = "condition_unmet"
	WaitEvidenceEarlyBuffered   WaitEvidenceDisposition = "early_buffered"
	WaitEvidencePendingJudgment WaitEvidenceDisposition = "pending_judgment"
)

// WaitPendingJudgmentStatus tracks a durable model-free pending judgment record.
type WaitPendingJudgmentStatus string

const (
	WaitJudgmentPendingModel WaitPendingJudgmentStatus = "pending_model"
	WaitJudgmentResolved     WaitPendingJudgmentStatus = "resolved"
	WaitJudgmentCancelled    WaitPendingJudgmentStatus = "cancelled"
)

// WaitWakeupCondition specifies the structured condition that must be satisfied
// before a receipt triggers the waiter's single effective wakeup.
type WaitWakeupCondition struct {
	Kind             WaitTargetKind    `json:"kind,omitempty"`
	ExpectedStatus   string            `json:"expected_status,omitempty"`
	RequiredFields   map[string]string `json:"required_fields,omitempty"`
	RequireReasoning bool              `json:"require_reasoning,omitempty"`
	// WakeupOnTimeout controls whether reaching DeadlineAt triggers a single
	// timeout resume wakeup for the waiter. Nil defaults to true.
	WakeupOnTimeout *bool  `json:"wakeup_on_timeout,omitempty"`
	Summary         string `json:"summary,omitempty"`
}

// ShouldWakeupOnTimeout reports whether timeout should produce a waiter wakeup.
func (c WaitWakeupCondition) ShouldWakeupOnTimeout() bool {
	if c.WakeupOnTimeout == nil {
		return true
	}
	return *c.WakeupOnTimeout
}

// WaitOutcome records the single authoritative verdict accepted for a WaitTicket.
type WaitOutcome struct {
	Kind          WaitOutcomeKind   `json:"kind"`
	ReceiptID     string            `json:"receipt_id,omitempty"`
	TargetVersion string            `json:"target_version,omitempty"`
	Status        string            `json:"status,omitempty"`
	Summary       string            `json:"summary,omitempty"`
	Payload       string            `json:"payload,omitempty"`
	Fields        map[string]string `json:"fields,omitempty"`
	ArtifactRefs  []string          `json:"artifact_refs,omitempty"`
	Ambiguous     bool              `json:"ambiguous,omitempty"`
	DecidedAt     time.Time         `json:"decided_at"`
	DecidedBy     string            `json:"decided_by,omitempty"`
}

// WaitEvidenceRecord captures a read-only audit record for every receipt or
// competing signal observed for a WaitTicket.
type WaitEvidenceRecord struct {
	EvidenceID    string                  `json:"evidence_id"`
	ReceiptID     string                  `json:"receipt_id,omitempty"`
	TicketID      string                  `json:"ticket_id,omitempty"`
	TargetKey     string                  `json:"target_key,omitempty"`
	TargetRef     string                  `json:"target_ref,omitempty"`
	TargetVersion string                  `json:"target_version,omitempty"`
	Status        string                  `json:"status,omitempty"`
	Summary       string                  `json:"summary,omitempty"`
	Payload       string                  `json:"payload,omitempty"`
	Fields        map[string]string       `json:"fields,omitempty"`
	Disposition   WaitEvidenceDisposition `json:"disposition"`
	Reason        string                  `json:"reason,omitempty"`
	ReceivedAt    time.Time               `json:"received_at"`
}

// WaitEarlyReceipt durably buffers a result that arrived before its waiter
// finished registering the corresponding WaitTicket (result-before-registration race).
type WaitEarlyReceipt struct {
	ID             string            `json:"id"`
	ReceiptID      string            `json:"receipt_id"`
	TicketID       string            `json:"ticket_id,omitempty"`
	TargetKind     WaitTargetKind    `json:"target_kind,omitempty"`
	TargetRef      string            `json:"target_ref,omitempty"`
	TargetKey      string            `json:"target_key"`
	TargetVersion  string            `json:"target_version,omitempty"`
	Status         string            `json:"status,omitempty"`
	Summary        string            `json:"summary,omitempty"`
	Payload        string            `json:"payload,omitempty"`
	Fields         map[string]string `json:"fields,omitempty"`
	ArtifactRefs   []string          `json:"artifact_refs,omitempty"`
	Ambiguous      bool              `json:"ambiguous,omitempty"`
	ExpiresAt      time.Time         `json:"expires_at,omitempty"`
	Source         string            `json:"source,omitempty"`
	DuplicateCount int               `json:"duplicate_count,omitempty"`
	ReceivedAt     time.Time         `json:"received_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
}

// WaitPendingJudgment preserves follow-up judgment responsibility when a ticket
// wakes up while no model is available (or on ambiguous receipt without model),
// preventing dropped responsibility and preventing fabricated replies.
type WaitPendingJudgment struct {
	ID            string                    `json:"id"`
	TicketID      string                    `json:"ticket_id"`
	TaskID        string                    `json:"task_id,omitempty"`
	AttemptID     string                    `json:"attempt_id,omitempty"`
	SegmentID     string                    `json:"segment_id,omitempty"`
	WakeupID      string                    `json:"wakeup_id,omitempty"`
	OutcomeKind   WaitOutcomeKind           `json:"outcome_kind,omitempty"`
	TargetKey     string                    `json:"target_key,omitempty"`
	TargetVersion string                    `json:"target_version,omitempty"`
	Reason        string                    `json:"reason"`
	Detail        string                    `json:"detail,omitempty"`
	Summary       string                    `json:"summary,omitempty"`
	Status        WaitPendingJudgmentStatus `json:"status"`
	CreatedAt     time.Time                 `json:"created_at"`
	UpdatedAt     time.Time                 `json:"updated_at"`
	ResolvedAt    time.Time                 `json:"resolved_at,omitempty"`
}

// WaitTicket is the durable bbolt record capturing a yielded waiter's complete
// recovery responsibility before releasing its active inference turn slot (P3-03, D146).
type WaitTicket struct {
	TicketID string `json:"ticket_id"`

	// Waiter identity & recovery anchors
	TaskID       string      `json:"task_id,omitempty"`
	AttemptID    string      `json:"attempt_id,omitempty"`
	AttemptEpoch uint64      `json:"attempt_epoch,omitempty"`
	SegmentID    string      `json:"segment_id"`
	BranchRef    string      `json:"branch_ref,omitempty"`
	ACPSessionID string      `json:"acp_session_id,omitempty"`
	WorkspaceID  string      `json:"workspace_id,omitempty"`
	Harness      HarnessKind `json:"harness,omitempty"`
	Model        string      `json:"model,omitempty"`
	Priority     int         `json:"priority,omitempty"`

	// Target ref & expected target version binding
	TargetKind            WaitTargetKind `json:"target_kind"`
	TargetRef             string         `json:"target_ref"`
	TargetKey             string         `json:"target_key"`
	ExpectedTargetVersion string         `json:"expected_target_version,omitempty"`

	// Deadline, wakeup condition, and saved responsibility
	DeadlineAt           time.Time           `json:"deadline_at,omitempty"`
	Condition            WaitWakeupCondition `json:"condition"`
	ResumePromptTemplate string              `json:"resume_prompt_template,omitempty"`
	CheckpointMsgID      string              `json:"checkpoint_msg_id,omitempty"`
	ResponsibilityNote   string              `json:"responsibility_note,omitempty"`

	// Lifecycle & resource-yield timestamps
	Status                WaitTicketStatus `json:"status"`
	ResponsibilitySavedAt time.Time        `json:"responsibility_saved_at,omitempty"`
	SlotYieldedAt         time.Time        `json:"slot_yielded_at,omitempty"`
	ProcessReclaimable    bool             `json:"process_reclaimable,omitempty"`

	// Single authoritative outcome & exactly-once wakeup accounting
	Outcome     *WaitOutcome `json:"outcome,omitempty"`
	WakeupID    string       `json:"wakeup_id,omitempty"`
	WakeupCount int          `json:"wakeup_count"`

	// Resumption & model-free pending judgment tracking
	ResumeStatus          WaitResumeStatus `json:"resume_status,omitempty"`
	ResumeSegmentID       string           `json:"resume_segment_id,omitempty"`
	ResumeMethod          string           `json:"resume_method,omitempty"`
	ResumeMsgID           string           `json:"resume_msg_id,omitempty"`
	ResumeTurnCount       int              `json:"resume_turn_count"`
	PendingJudgmentID     string           `json:"pending_judgment_id,omitempty"`
	PendingJudgmentReason string           `json:"pending_judgment_reason,omitempty"`

	// Audit evidence for all deliveries (winner, duplicates, stale, late, expired, unmet)
	Evidence            []WaitEvidenceRecord `json:"evidence,omitempty"`
	DuplicateDeliveries int                  `json:"duplicate_deliveries,omitempty"`
	StaleDeliveries     int                  `json:"stale_deliveries,omitempty"`
	LateDeliveries      int                  `json:"late_deliveries,omitempty"`

	Version   int64     `json:"version"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	ClosedAt  time.Time `json:"closed_at,omitempty"`
}

// WaitTicketCounters records durable ticket, wakeup, resume-turn, and evidence
// counters across Core restarts for V3-03 observability.
type WaitTicketCounters struct {
	TicketsPrepared          uint64    `json:"tickets_prepared"`
	TicketsArmed             uint64    `json:"tickets_armed"`
	TicketsYielded           uint64    `json:"tickets_yielded"`
	TicketsFulfilled         uint64    `json:"tickets_fulfilled"`
	TicketsTimedOut          uint64    `json:"tickets_timed_out"`
	TicketsCancelled         uint64    `json:"tickets_cancelled"`
	EarlyReceiptsBuffered    uint64    `json:"early_receipts_buffered"`
	EarlyReceiptsPaired      uint64    `json:"early_receipts_paired"`
	EffectiveWakeups         uint64    `json:"effective_wakeups"`
	ResumeTurnsAttempted     uint64    `json:"resume_turns_attempted"`
	ResumeTurnsCompleted     uint64    `json:"resume_turns_completed"`
	ResumeLiveSegment        uint64    `json:"resume_live_segment"`
	ResumeRestoredOriginal   uint64    `json:"resume_restored_original"`
	ResumeRotatedCheckpoint  uint64    `json:"resume_rotated_checkpoint"`
	PendingJudgmentsCreated  uint64    `json:"pending_judgments_created"`
	PendingJudgmentsResolved uint64    `json:"pending_judgments_resolved"`
	DuplicateReceiptsIgnored uint64    `json:"duplicate_receipts_ignored"`
	StaleReceiptsIgnored     uint64    `json:"stale_receipts_ignored"`
	LateReceiptsIgnored      uint64    `json:"late_receipts_ignored"`
	ExpiredReceiptsIgnored   uint64    `json:"expired_receipts_ignored"`
	UpdatedAt                time.Time `json:"updated_at,omitempty"`
}

// WaitTicketRegisterRequest registers (or arms a pre-allocated) WaitTicket and
// optionally yields the waiter's active turn slot after persistence commits.
type WaitTicketRegisterRequest struct {
	TicketID              string              `json:"ticket_id,omitempty"`
	TaskID                string              `json:"task_id,omitempty"`
	AttemptID             string              `json:"attempt_id,omitempty"`
	AttemptEpoch          uint64              `json:"attempt_epoch,omitempty"`
	SegmentID             string              `json:"segment_id"`
	BranchRef             string              `json:"branch_ref,omitempty"`
	ACPSessionID          string              `json:"acp_session_id,omitempty"`
	WorkspaceID           string              `json:"workspace_id,omitempty"`
	Harness               HarnessKind         `json:"harness,omitempty"`
	Model                 string              `json:"model,omitempty"`
	Priority              int                 `json:"priority,omitempty"`
	TargetKind            WaitTargetKind      `json:"target_kind"`
	TargetRef             string              `json:"target_ref"`
	TargetKey             string              `json:"target_key,omitempty"`
	ExpectedTargetVersion string              `json:"expected_target_version,omitempty"`
	DeadlineAt            time.Time           `json:"deadline_at,omitempty"`
	Condition             WaitWakeupCondition `json:"condition,omitempty"`
	ResumePromptTemplate  string              `json:"resume_prompt_template,omitempty"`
	CheckpointMsgID       string              `json:"checkpoint_msg_id,omitempty"`
	ResponsibilityNote    string              `json:"responsibility_note,omitempty"`
	// YieldActiveSlot defaults to true (nil => true): after responsibility is durably
	// saved, Core releases the segment's active turn lease so queued tasks can run.
	YieldActiveSlot *bool `json:"yield_active_slot,omitempty"`
	// CancelInFlightTurn cancels any in-flight ACP prompt on the segment when yielding.
	CancelInFlightTurn bool `json:"cancel_in_flight_turn,omitempty"`
}

// ShouldYieldActiveSlot reports whether RegisterAndYieldWait should release the active slot.
func (r WaitTicketRegisterRequest) ShouldYieldActiveSlot() bool {
	if r.YieldActiveSlot == nil {
		return true
	}
	return *r.YieldActiveSlot
}

// WaitTicketRegisterResponse returns the persisted ticket, yield status, and whether
// an early result was already paired during registration.
type WaitTicketRegisterResponse struct {
	Ticket             WaitTicket `json:"ticket"`
	SlotYielded        bool       `json:"slot_yielded"`
	ReleasedLeases     int        `json:"released_leases,omitempty"`
	PairedEarlyReceipt bool       `json:"paired_early_receipt,omitempty"`
	TriggeredWakeup    bool       `json:"triggered_wakeup,omitempty"`
	AlreadyTerminal    bool       `json:"already_terminal,omitempty"`
	CancelledBeforeArm bool       `json:"cancelled_before_arm,omitempty"`
}

// WaitResultDelivery carries an inbound external check, master input, or child task
// result to correlate against a WaitTicket (or buffer if arriving before registration).
type WaitResultDelivery struct {
	ReceiptID     string            `json:"receipt_id,omitempty"`
	TicketID      string            `json:"ticket_id,omitempty"`
	TargetKind    WaitTargetKind    `json:"target_kind,omitempty"`
	TargetRef     string            `json:"target_ref,omitempty"`
	TargetKey     string            `json:"target_key,omitempty"`
	TargetVersion string            `json:"target_version,omitempty"`
	Status        string            `json:"status,omitempty"`
	Summary       string            `json:"summary,omitempty"`
	Payload       string            `json:"payload,omitempty"`
	Fields        map[string]string `json:"fields,omitempty"`
	ArtifactRefs  []string          `json:"artifact_refs,omitempty"`
	Ambiguous     bool              `json:"ambiguous,omitempty"`
	ExpiresAt     time.Time         `json:"expires_at,omitempty"`
	Source        string            `json:"source,omitempty"`
	ReceivedAt    time.Time         `json:"received_at,omitempty"`
}

// WaitResultDeliveryResponse describes the atomic arbitration outcome of DeliverWaitResult.
type WaitResultDeliveryResponse struct {
	Ticket             *WaitTicket             `json:"ticket,omitempty"`
	EarlyReceipt       *WaitEarlyReceipt       `json:"early_receipt,omitempty"`
	Accepted           bool                    `json:"accepted"`
	BufferedEarly      bool                    `json:"buffered_early,omitempty"`
	Duplicate          bool                    `json:"duplicate,omitempty"`
	TriggeredWakeup    bool                    `json:"triggered_wakeup"`
	TimedOutOnDelivery bool                    `json:"timed_out_on_delivery,omitempty"`
	Disposition        WaitEvidenceDisposition `json:"disposition"`
	Reason             string                  `json:"reason,omitempty"`
}

// WaitTicketCancelResponse reports the result of cancelling a wait ticket.
type WaitTicketCancelResponse struct {
	Ticket               WaitTicket `json:"ticket"`
	Cancelled            bool       `json:"cancelled"`
	AlreadyCancelled     bool       `json:"already_cancelled,omitempty"`
	AlreadyTerminal      bool       `json:"already_terminal,omitempty"`
	StoppedPendingResume bool       `json:"stopped_pending_resume,omitempty"`
}

// WaitTicketResumeResult reports the outcome of resuming a woken wait ticket.
type WaitTicketResumeResult struct {
	Ticket                WaitTicket           `json:"ticket"`
	ExecutedTurn          bool                 `json:"executed_turn"`
	ParkedPendingJudgment bool                 `json:"parked_pending_judgment,omitempty"`
	PendingJudgment       *WaitPendingJudgment `json:"pending_judgment,omitempty"`
	ResumeSegmentID       string               `json:"resume_segment_id,omitempty"`
	ResumeMethod          string               `json:"resume_method,omitempty"`
	Message               *HistoryMessage      `json:"message,omitempty"`
	SkippedReason         string               `json:"skipped_reason,omitempty"`
}

// WaitTicketFilter filters ListWaitTickets queries.
type WaitTicketFilter struct {
	TaskID    string
	SegmentID string
	TargetKey string
	Statuses  []WaitTicketStatus
}

// MatchesStatus reports whether s passes the filter's Statuses list (empty => all).
func (f WaitTicketFilter) MatchesStatus(s WaitTicketStatus) bool {
	if len(f.Statuses) == 0 {
		return true
	}
	return slices.Contains(f.Statuses, s)
}
