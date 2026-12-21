// Package model defines Dorothy's shared serializable data shapes, configuration,
// and UI/CLI protocol DTOs. It depends strictly on the Go standard library so
// every internal package can import it without cycles or external dependency weight.
package model

import (
	"strings"
	"time"
)

// Speaker identifies who produced a message in the continuous history log.
type Speaker string

const (
	SpeakerMaster    Speaker = "master"
	SpeakerForkBrief Speaker = "fork-brief"
	SpeakerSteer     Speaker = "steer"
	SpeakerDot       Speaker = "dot"
	SpeakerMerge     Speaker = "merge"
	SpeakerSystem    Speaker = "system"
)

// MessageKind classifies special chat stream entries alongside normal chat messages.
type MessageKind string

const (
	MessageKindChat     MessageKind = ""
	MessageKindSegment  MessageKind = "segment"
	MessageKindReminder MessageKind = "reminder"
	MessageKindReflex   MessageKind = "reflex"
	MessageKindError    MessageKind = "error"
)

// ToolStep records one tool invocation performed during a turn for process visibility.
type ToolStep struct {
	ID         string    `json:"id,omitempty"`
	Title      string    `json:"title,omitempty"`
	Kind       string    `json:"kind,omitempty"`
	Status     string    `json:"status,omitempty"`
	Input      string    `json:"input,omitempty"`
	Output     string    `json:"output,omitempty"`
	StartedAt  time.Time `json:"started_at,omitempty"`
	FinishedAt time.Time `json:"finished_at,omitempty"`
}

// PlanEntry represents one step in an ACP agent's execution plan.
type PlanEntry struct {
	Content  string `json:"content"`
	Priority string `json:"priority,omitempty"`
	Status   string `json:"status,omitempty"`
}

// HistoryMessage is a single append-only entry recorded in daily or per-segment history markdown.
type HistoryMessage struct {
	OwnerSpan          *OwnerSpan  `json:"owner_span,omitempty"`
	ID                 string      `json:"id"`
	Timestamp          time.Time   `json:"timestamp"`
	Speaker            Speaker     `json:"speaker"`
	Text               string      `json:"text"`
	ResultSummary      string      `json:"result_summary,omitempty"`
	SegmentID          string      `json:"segment_id,omitempty"`
	Kind               MessageKind `json:"kind,omitempty"`
	Thought            string      `json:"thought,omitempty"`
	ThoughtSeconds     int         `json:"thought_seconds,omitempty"`
	Tools              []ToolStep  `json:"tools,omitempty"`
	ReminderID         string      `json:"reminder_id,omitempty"`
	TriggerID          string      `json:"trigger_id,omitempty"`
	RotationReason     string      `json:"rotation_reason,omitempty"`
	ReplyToMsgID       string      `json:"reply_to_msg_id,omitempty"`
	AnchorMasterMsgID  string      `json:"anchor_master_msg_id,omitempty"`
	SourceSegmentID    string      `json:"source_segment_id,omitempty"`
	MergeFromSegmentID string      `json:"merge_from_segment_id,omitempty"`
}

// HistorySearchHit represents a match returned by history search across daily markdown files.
type HistorySearchHit struct {
	MsgID     string    `json:"msg_id"`
	Date      string    `json:"date"`
	Timestamp time.Time `json:"timestamp"`
	Speaker   Speaker   `json:"speaker"`
	Text      string    `json:"text"`
	Snippet   string    `json:"snippet"`
}

// Agreement is a standing rule explicitly established by the master, linked to a verified
// master history message ID (D18, D27, D41).
type Agreement struct {
	ID          string    `json:"id"`
	Text        string    `json:"text"`
	SourceMsgID string    `json:"source_msg_id"`
	SourceQuote string    `json:"source_quote,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	Active      bool      `json:"active"`
}

// CognitionVersion captures one immutable historical revision of a Cognition entry.
type CognitionVersion struct {
	Version   int       `json:"version"`
	Text      string    `json:"text"`
	Reason    string    `json:"reason,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
	Source    string    `json:"source,omitempty"`
}

// Cognition is a versioned long-term understanding maintained by Dot or the dream pass (D18, D37).
type Cognition struct {
	ID          string             `json:"id"`
	Text        string             `json:"text"`
	Version     int                `json:"version"`
	Pinned      bool               `json:"pinned"`
	Active      bool               `json:"active"`
	CreatedAt   time.Time          `json:"created_at"`
	ConfirmedAt time.Time          `json:"confirmed_at"`
	UpdatedAt   time.Time          `json:"updated_at"`
	History     []CognitionVersion `json:"history,omitempty"`
}

// DreamOp is a single structured mutation proposed by a background dream pass.
type DreamOp struct {
	Op     string `json:"op"`
	ID     string `json:"id,omitempty"`
	Text   string `json:"text,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// DreamResult is the JSON payload produced by the background dream reflection pass.
type DreamResult struct {
	Ops            []DreamOp `json:"ops"`
	AgreementNotes string    `json:"agreement_notes,omitempty"`
}

// DreamState tracks scheduling, optimistic locking, and pending notes for dream passes.
type DreamState struct {
	LastDreamAt           time.Time `json:"last_dream_at,omitempty"`
	LastDreamHistoryMsgID string    `json:"last_dream_history_msg_id,omitempty"`
	DreamedSegmentIDs     []string  `json:"dreamed_segment_ids,omitempty"`
	LastFailureAt         time.Time `json:"last_failure_at,omitempty"`
	CognitionStoreVersion int64     `json:"cognition_store_version"`
	PendingAgreementNotes string    `json:"pending_agreement_notes,omitempty"`
}

// ReminderStatus represents the lifecycle state of a Reminder.
type ReminderStatus string

const (
	ReminderActive    ReminderStatus = "active"
	ReminderPaused    ReminderStatus = "paused"
	ReminderFired     ReminderStatus = "fired"
	ReminderSatisfied ReminderStatus = "satisfied"
	ReminderCancelled ReminderStatus = "cancelled"
)

// NaturalZH returns the natural Chinese status description used in dynamic memory
// snapshots so internal English enum identifiers do not leak into Dot's replies (D40).
func (s ReminderStatus) NaturalZH() string {
	switch s {
	case ReminderActive:
		return "进行中"
	case ReminderPaused:
		return "已暂停"
	case ReminderFired:
		return "已触发"
	case ReminderSatisfied:
		return "已收到回复"
	case ReminderCancelled:
		return "已取消"
	default:
		return string(s)
	}
}

// ReminderMissedPolicy controls how Core recovers recurring or one-shot
// reminders whose scheduled slots elapsed while Core was stopped (V2-35).
type ReminderMissedPolicy string

const (
	// ReminderMissedCoalesce records a single trigger for the latest missed slot
	// (annotating MissedCount) and advances to the next future slot.
	ReminderMissedCoalesce ReminderMissedPolicy = "coalesce"
	// ReminderMissedSkip records missed slots as skipped without emitting
	// notifications or history messages and advances to the next future slot.
	ReminderMissedSkip ReminderMissedPolicy = "skip"
	// ReminderMissedCatchUp records each missed slot in chronological order
	// (up to a bounded cap) before advancing to the next future slot.
	ReminderMissedCatchUp ReminderMissedPolicy = "catch_up"
)

// NormalizeReminderMissedPolicy validates and normalizes a missed-window policy.
// Empty values default to ReminderMissedCoalesce.
func NormalizeReminderMissedPolicy(p ReminderMissedPolicy) (ReminderMissedPolicy, bool) {
	switch ReminderMissedPolicy(strings.ToLower(strings.TrimSpace(string(p)))) {
	case "", ReminderMissedCoalesce:
		return ReminderMissedCoalesce, true
	case ReminderMissedSkip:
		return ReminderMissedSkip, true
	case ReminderMissedCatchUp:
		return ReminderMissedCatchUp, true
	default:
		return "", false
	}
}

// Reminder represents a one-shot or recurring scheduled reminder owned by Dorothy Core (D20, D37, P2-05).
type Reminder struct {
	UnlessReply    string               `json:"unless_reply,omitempty"`
	ReplyIDs       []string             `json:"reply_ids,omitempty"`
	ID             string               `json:"id"`
	Text           string               `json:"text"`
	FireAt         time.Time            `json:"fire_at,omitempty"`
	CronExpr       string               `json:"cron_expr,omitempty"`
	Timezone       string               `json:"timezone,omitempty"`
	MissedPolicy   ReminderMissedPolicy `json:"missed_policy,omitempty"`
	NeedsInference bool                 `json:"needs_inference,omitempty"`
	Status         ReminderStatus       `json:"status"`
	CreatedAt      time.Time            `json:"created_at"`
	LastFiredAt    time.Time            `json:"last_fired_at,omitempty"`
	UpdatedAt      time.Time            `json:"updated_at"`
}

// ReminderTriggerStatus tracks the durable execution lifecycle of one
// (reminder_id, scheduled_at) firing occurrence (P2-05, V2-35).
type ReminderTriggerStatus string

const (
	ReminderTriggerRecorded   ReminderTriggerStatus = "recorded"
	ReminderTriggerConfirmed  ReminderTriggerStatus = "confirmed"
	ReminderTriggerSkipped    ReminderTriggerStatus = "skipped"
	ReminderTriggerUnverified ReminderTriggerStatus = "unverified"
)

// ReminderDeliveryState tracks whether any client was reachable when a reminder
// fired so Core never falsely claims the master read it (V2-46).
type ReminderDeliveryState string

const (
	ReminderDeliveryPendingView ReminderDeliveryState = "pending_view"
	ReminderDeliveryDelivered   ReminderDeliveryState = "delivered"
	ReminderDeliveryViewed      ReminderDeliveryState = "viewed"
)

// ReminderTrigger is the durable idempotency ledger record keyed by
// (ReminderID, ScheduledAt) for one scheduled firing of a Reminder.
type ReminderTrigger struct {
	ID               string                `json:"id"`
	ReminderID       string                `json:"reminder_id"`
	ReminderText     string                `json:"reminder_text"`
	ScheduledAt      time.Time             `json:"scheduled_at"`
	FiredAt          time.Time             `json:"fired_at"`
	Status           ReminderTriggerStatus `json:"status"`
	Delivery         ReminderDeliveryState `json:"delivery"`
	ReachableClients int                   `json:"reachable_clients"`
	HistoryMsgID     string                `json:"history_msg_id,omitempty"`
	FollowUpQueueID  string                `json:"follow_up_queue_id,omitempty"`
	WriteIntentKey   string                `json:"write_intent_key,omitempty"`
	MissedCount      int                   `json:"missed_count,omitempty"`
	PolicyApplied    ReminderMissedPolicy  `json:"policy_applied,omitempty"`
	Detail           string                `json:"detail,omitempty"`
	CreatedAt        time.Time             `json:"created_at"`
	UpdatedAt        time.Time             `json:"updated_at"`
}

// QueueItemKind identifies the event category in the persistent main queue (D20).
type QueueItemKind string

const (
	QueueMasterMessage QueueItemKind = "master_message"
	QueueReminderFired QueueItemKind = "reminder_fired"
	QueueDreamTick     QueueItemKind = "dream_tick"
	QueueRotateSegment QueueItemKind = "rotate_segment"
	QueueSystemEvent   QueueItemKind = "system_event"
	QueueLifeFact      QueueItemKind = "life_fact"
)

// TurnPhase tracks the fine-grained lifecycle of an active foreground turn (D163).
type TurnPhase string

const (
	TurnPhaseIdle              TurnPhase = "idle"
	TurnPhaseStreamingDebounce TurnPhase = "streaming_debounce"
	TurnPhaseConstructing      TurnPhase = "constructing"
	TurnPhaseConfirming        TurnPhase = "confirming"
)

// WakeupRole distinguishes master-initiated messages from non-human background
// triggers so non-human events never preempt or replace the foreground head segment (D163).
type WakeupRole string

const (
	WakeupRoleMaster   WakeupRole = "master"
	WakeupRoleNonHuman WakeupRole = "non_human"
)

// CanPreemptForeground reports whether a wakeup source is eligible to preempt
// or replace the active foreground turn. Non-human triggers always return false.
func (r WakeupRole) CanPreemptForeground() bool {
	return r == WakeupRoleMaster
}

// WorkIntentStatus models the 4-state durable write-intent & evidence ledger (V2-12).
type WorkIntentStatus string

const (
	WorkIntentPendingDispatch      WorkIntentStatus = "pending_dispatch"
	WorkIntentDispatchedUnverified WorkIntentStatus = "dispatched_unverified"
	WorkIntentConfirmed            WorkIntentStatus = "confirmed"
	WorkIntentCancelled            WorkIntentStatus = "cancelled"
)

// WriteIntentRecord records durable intent before dispatch and verification
// evidence after completion so interrupted work never silently duplicates writes.
type WriteIntentRecord struct {
	Key             string           `json:"key"`
	SegmentID       string           `json:"segment_id,omitempty"`
	AttemptID       string           `json:"attempt_id,omitempty"`
	OpID            string           `json:"op_id"`
	TargetID        string           `json:"target_id,omitempty"`
	Action          string           `json:"action"`
	ExpectedVersion int64            `json:"expected_version,omitempty"`
	Status          WorkIntentStatus `json:"status"`
	Evidence        string           `json:"evidence,omitempty"`
	CreatedAt       time.Time        `json:"created_at"`
	UpdatedAt       time.Time        `json:"updated_at"`
}

// QueueItemStatus identifies the processing state of a persistent queue item.
type QueueItemStatus string

const (
	QueuePending       QueueItemStatus = "pending"
	QueueProcessing    QueueItemStatus = "processing"
	QueueWaitingDriver QueueItemStatus = "waiting_driver"
	QueueDone          QueueItemStatus = "done"
	QueueFailed        QueueItemStatus = "failed"
	QueueCancelled     QueueItemStatus = "cancelled"
)

// QueueItem is a persisted work item processed sequentially by the main conversation loop.
type QueueItem struct {
	// Empty on pre-routing queues, which always targeted the main conversation.
	BranchRef    string          `json:"branch_ref,omitempty"`
	ID           string          `json:"id"`
	Kind         QueueItemKind   `json:"kind"`
	Status       QueueItemStatus `json:"status"`
	Payload      string          `json:"payload"`
	RefID        string          `json:"ref_id,omitempty"`
	WakeupRole   WakeupRole      `json:"wakeup_role,omitempty"`
	SegmentID    string          `json:"segment_id,omitempty"`
	AttemptEpoch uint64          `json:"attempt_epoch,omitempty"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
	Attempts     int             `json:"attempts"`
	LastError    string          `json:"last_error,omitempty"`
}

// SegmentState tracks the active hidden ACP conversation segment and its handoff metadata (D8, D14, D40).
type SegmentState struct {
	SegmentID               string      `json:"segment_id"`
	ACPSessionID            string      `json:"acp_session_id,omitempty"`
	Harness                 HarnessKind `json:"harness"`
	Model                   string      `json:"model,omitempty"`
	RequestedHarness        HarnessKind `json:"requested_harness,omitempty"`
	RequestedModel          string      `json:"requested_model,omitempty"`
	RequestedEffort         string      `json:"requested_effort,omitempty"`
	ActualHarness           HarnessKind `json:"actual_harness,omitempty"`
	ActualModel             string      `json:"actual_model,omitempty"`
	ActualEffort            string      `json:"actual_effort,omitempty"`
	ModelVerificationStatus string      `json:"model_verification_status,omitempty"`
	ModelVerificationReason string      `json:"model_verification_reason,omitempty"`
	WaitingReason           string      `json:"waiting_reason,omitempty"`
	CreatedAt               time.Time   `json:"created_at"`
	LastReplyAt             time.Time   `json:"last_reply_at,omitempty"`
	TurnCount               int         `json:"turn_count"`
	EstimatedTokens         int         `json:"estimated_tokens"`
	HandoffSummary          string      `json:"handoff_summary,omitempty"`
	LastHistoryMsgID        string      `json:"last_history_msg_id,omitempty"`
	LastConfirmedMsgID      string      `json:"last_confirmed_msg_id,omitempty"`
	TurnPhase               TurnPhase   `json:"turn_phase,omitempty"`
	DriverEpoch             uint64      `json:"driver_epoch,omitempty"`
	NeedsRotation           bool        `json:"needs_rotation"`
	RotationReason          string      `json:"rotation_reason,omitempty"`
}

// ModelOption represents a selectable model advertised by an ACP agent.
type ModelOption struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Efforts     []string `json:"efforts,omitempty"`
}

// DiscoveredAgent describes a built-in or user-defined ACP CLI agent along with
// local installation status and cached ACP probe results.
type DiscoveredAgent struct {
	ID                    string                    `json:"id"`
	Name                  string                    `json:"name"`
	Command               string                    `json:"command"`
	Args                  []string                  `json:"args,omitempty"`
	Installed             bool                      `json:"installed"`
	BinaryPath            string                    `json:"binary_path,omitempty"`
	Custom                bool                      `json:"custom,omitempty"`
	Models                []ModelOption             `json:"models,omitempty"`
	Efforts               []string                  `json:"efforts,omitempty"`
	CurrentModel          string                    `json:"current_model,omitempty"`
	CurrentEffort         string                    `json:"current_effort,omitempty"`
	Modes                 []string                  `json:"modes,omitempty"`
	Probed                bool                      `json:"probed,omitempty"`
	Probing               bool                      `json:"probing,omitempty"`
	ProbeError            string                    `json:"probe_error,omitempty"`
	LoginEnvFingerprint   string                    `json:"login_env_fingerprint,omitempty"`
	LoginIsolation        LoginIsolationStatus      `json:"login_isolation,omitempty"`
	SharedLoginWith       []string                  `json:"shared_login_with,omitempty"`
	ClaimsSeparateAccount bool                      `json:"claims_separate_account,omitempty"`
	Availability          HarnessAvailabilityStatus `json:"availability,omitempty"`
	AvailabilityReason    string                    `json:"availability_reason,omitempty"`
}
