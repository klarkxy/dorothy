package model

import (
	"strings"
	"time"
)

// LocalOwnerTokenEnv is used only by local owner-shell commands. Never
// inherit it into Dorothy-managed subprocesses.
const LocalOwnerTokenEnv = "DOROTHY_OWNER_TOKEN"

func WithoutLocalOwnerToken(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		k, _, _ := strings.Cut(entry, "=")
		if !strings.EqualFold(k, LocalOwnerTokenEnv) {
			out = append(out, entry)
		}
	}
	return out
}

// --- UI <-> Core serializable boundary (D32) ---

// CommandKind identifies a command sent from a UI client to Dorothy Core.
type CommandKind string

const (
	CmdSendMessage     CommandKind = "send_message"
	CmdSteerSegment    CommandKind = "steer_segment"
	CmdWithdrawMessage CommandKind = "withdraw_message"
	CmdCancelTurn      CommandKind = "cancel_turn"
	CmdRequestSnapshot CommandKind = "request_snapshot"
	CmdUpdateConfig    CommandKind = "update_config"
	CmdSwitchHarness   CommandKind = "switch_harness"
	CmdRotateSegment   CommandKind = "rotate_segment"
	CmdTriggerDream    CommandKind = "trigger_dream"

	CmdRemoveAgreement CommandKind = "remove_agreement"
	CmdUpdateAgreement CommandKind = "update_agreement"

	CmdAddCognition    CommandKind = "add_cognition"
	CmdUpdateCognition CommandKind = "update_cognition"
	CmdRemoveCognition CommandKind = "remove_cognition"
	CmdPinCognition    CommandKind = "pin_cognition"

	CmdAddReminder    CommandKind = "add_reminder"
	CmdPauseReminder  CommandKind = "pause_reminder"
	CmdResumeReminder CommandKind = "resume_reminder"
	CmdDeleteReminder CommandKind = "delete_reminder"

	CmdProbeAgent        CommandKind = "probe_agent"
	CmdAddCustomAgent    CommandKind = "add_custom_agent"
	CmdRemoveCustomAgent CommandKind = "remove_custom_agent"
)

// Command is a serializable message sent from the thin UI layer into Dorothy Core.
type Command struct {
	// Addressed is an authenticated, asynchronously delivered owner request.
	// It can narrow scheduling privileges but cannot grant owner identity.
	Addressed       bool                 `json:"addressed,omitempty"`
	TaskID          string               `json:"task_id,omitempty"`
	UnlessReply     string               `json:"unless_reply,omitempty"`
	OwnerSpan       *OwnerSpan           `json:"owner_span,omitempty"`
	ID              string               `json:"id,omitempty"`
	ClientID        string               `json:"client_id,omitempty"`
	RequestID       string               `json:"request_id,omitempty"`
	ExpectedVersion *int64               `json:"expected_version,omitempty"`
	BranchRef       string               `json:"branch_ref,omitempty"`
	WorkspaceID     string               `json:"workspace_id,omitempty"`
	Kind            CommandKind          `json:"kind"`
	Text            string               `json:"text,omitempty"`
	TargetID        string               `json:"target_id,omitempty"`
	Reason          string               `json:"reason,omitempty"`
	Pinned          *bool                `json:"pinned,omitempty"`
	FireAt          *time.Time           `json:"fire_at,omitempty"`
	CronExpr        string               `json:"cron_expr,omitempty"`
	Timezone        string               `json:"timezone,omitempty"`
	MissedPolicy    ReminderMissedPolicy `json:"missed_policy,omitempty"`
	NeedsInference  bool                 `json:"needs_inference,omitempty"`
	Harness         *HarnessConfig       `json:"harness,omitempty"`
	Config          *AppConfig           `json:"config,omitempty"`
	CustomAgent     *CustomAgentConfig   `json:"custom_agent,omitempty"`
}

// EventKind identifies a state or streaming event emitted by Dorothy Core to subscribers.
type EventKind string

const (
	EventSnapshot               EventKind = "snapshot"
	EventMessageAdded           EventKind = "message_added"
	EventTurnDelta              EventKind = "turn_delta"
	EventTurnTool               EventKind = "turn_tool"
	EventTurnPlan               EventKind = "turn_plan"
	EventTurnDone               EventKind = "turn_done"
	EventStatusChanged          EventKind = "status_changed"
	EventMemoryChanged          EventKind = "memory_changed"
	EventReminderChanged        EventKind = "reminder_changed"
	EventReminderNotification   EventKind = "reminder_notification"
	EventReflexRuleChanged      EventKind = "reflex_rule_changed"
	EventReflexNotification     EventKind = "reflex_notification"
	EventConfigChanged          EventKind = "config_changed"
	EventAgentsUpdated          EventKind = "agents_updated"
	EventBranchHeadChanged      EventKind = "branch_head_changed"
	EventWorkspaceChanged       EventKind = "workspace_changed"
	EventTaskChanged            EventKind = "task_changed"
	EventNotificationPending    EventKind = "notification_pending"
	EventSegmentChanged         EventKind = "segment_changed"
	EventSegmentControlChanged  EventKind = "segment_control_changed"
	EventSegmentSteered         EventKind = "segment_steered"
	EventCapabilityChanged      EventKind = "capability_changed"
	EventCapabilityNotification EventKind = "capability_notification"
	EventError                  EventKind = "error"
)

// Event is a serializable event pushed from Dorothy Core to subscribers with a monotonic cursor Seq.
type Event struct {
	Seq                 uint64                  `json:"seq,omitempty"`
	InstanceID          string                  `json:"instance_id,omitempty"`
	Kind                EventKind               `json:"kind"`
	Timestamp           time.Time               `json:"timestamp"`
	BranchRef           string                  `json:"branch_ref,omitempty"`
	SegmentID           string                  `json:"segment_id,omitempty"`
	RefVersion          int64                   `json:"ref_version,omitempty"`
	WorkspaceID         string                  `json:"workspace_id,omitempty"`
	Message             *HistoryMessage         `json:"message,omitempty"`
	Turn                *TurnEvent              `json:"turn,omitempty"`
	Snapshot            *StateSnapshot          `json:"snapshot,omitempty"`
	Memory              *MemorySnapshot         `json:"memory,omitempty"`
	Status              *RuntimeStatus          `json:"status,omitempty"`
	Reminder            *Reminder               `json:"reminder,omitempty"`
	Trigger             *ReminderTrigger        `json:"trigger,omitempty"`
	ReflexRule          *ReflexRule             `json:"reflex_rule,omitempty"`
	ReflexRun           *ReflexRuleRun          `json:"reflex_run,omitempty"`
	Config              *AppConfig              `json:"config,omitempty"`
	ConfigChange        *ConfigChangeMeta       `json:"config_change,omitempty"`
	Agents              []DiscoveredAgent       `json:"agents,omitempty"`
	BranchChange        *BranchHeadChange       `json:"branch_change,omitempty"`
	Workspace           *Workspace              `json:"workspace,omitempty"`
	Task                *ManagedTask            `json:"task,omitempty"`
	Segment             *SegmentNode            `json:"segment,omitempty"`
	Steer               *SteerEntry             `json:"steer,omitempty"`
	PendingNotification *PendingNotification    `json:"pending_notification,omitempty"`
	Capability          *CapabilityEventPayload `json:"capability,omitempty"`
	Error               string                  `json:"error,omitempty"`
}

// RuntimeStatus summarizes the live operational state of Dorothy Core.
type RuntimeStatus struct {
	InstanceID              string      `json:"instance_id,omitempty"`
	LastEventSeq            uint64      `json:"last_event_seq,omitempty"`
	ConnectedClients        int         `json:"connected_clients,omitempty"`
	NotifiableClients       int         `json:"notifiable_clients,omitempty"`
	PendingNotifications    int         `json:"pending_notifications,omitempty"`
	ActiveBranchRef         string      `json:"active_branch_ref,omitempty"`
	Busy                    bool        `json:"busy"`
	AgentConnected          bool        `json:"agent_connected"`
	AgentStarting           bool        `json:"agent_starting"`
	BrowserConnected        bool        `json:"browser_connected"`
	Harness                 HarnessKind `json:"harness"`
	Model                   string      `json:"model,omitempty"`
	ActualHarness           HarnessKind `json:"actual_harness,omitempty"`
	ActualModel             string      `json:"actual_model,omitempty"`
	ActualEffort            string      `json:"actual_effort,omitempty"`
	ModelVerificationStatus string      `json:"model_verification_status,omitempty"`
	WaitingReason           string      `json:"waiting_reason,omitempty"`
	SegmentID               string      `json:"segment_id,omitempty"`
	ACPSessionID            string      `json:"acp_session_id,omitempty"`
	TurnCount               int         `json:"turn_count"`
	EstimatedTokens         int         `json:"estimated_tokens"`
	PendingQueue            int         `json:"pending_queue"`
	WaitingQueue            int         `json:"waiting_queue,omitempty"`
	PendingViewReminders    int         `json:"pending_view_reminders,omitempty"`
	TurnPhase               TurnPhase   `json:"turn_phase,omitempty"`
	IPCAddr                 string      `json:"ipc_addr,omitempty"`
	LastError               string      `json:"last_error,omitempty"`
}

// StateSnapshot is the full serializable view sent to UI clients on initial subscribe or refresh.
type StateSnapshot struct {
	InstanceID           string                `json:"instance_id,omitempty"`
	LastEventSeq         uint64                `json:"last_event_seq,omitempty"`
	Status               RuntimeStatus         `json:"status"`
	Config               AppConfig             `json:"config"`
	Agents               []DiscoveredAgent     `json:"agents,omitempty"`
	Messages             []HistoryMessage      `json:"messages"`
	Agreements           []Agreement           `json:"agreements"`
	Cognitions           []Cognition           `json:"cognitions"`
	Reminders            []Reminder            `json:"reminders"`
	ReminderTriggers     []ReminderTrigger     `json:"reminder_triggers,omitempty"`
	Dream                DreamState            `json:"dream"`
	Segment              SegmentState          `json:"segment"`
	Branches             []BranchRefState      `json:"branches,omitempty"`
	Workspaces           []Workspace           `json:"workspaces,omitempty"`
	Tasks                []ManagedTask         `json:"tasks,omitempty"`
	PendingNotifications []PendingNotification `json:"pending_notifications,omitempty"`
}

// MemorySnapshot is the domain-scoped memory view pushed on EventMemoryChanged.
type MemorySnapshot struct {
	Agreements []Agreement  `json:"agreements"`
	Cognitions []Cognition  `json:"cognitions"`
	Dream      DreamState   `json:"dream"`
	Segment    SegmentState `json:"segment"`
}

// TurnEventType enumerates the streaming event types emitted by internal/acpclient and forwarded by internal/core.
const (
	TurnEventTextDelta             = "text_delta"
	TurnEventThoughtDelta          = "thought_delta"
	TurnEventToolStart             = "tool_start"
	TurnEventToolUpdate            = "tool_update"
	TurnEventPlan                  = "plan"
	TurnEventPermissionAutoAllowed = "permission_auto_allowed"
	TurnEventTurnDone              = "turn_done"
	TurnEventError                 = "error"
)

// TurnEvent is a streaming progress update produced during a single ACP prompt turn.
type TurnEvent struct {
	Type       string      `json:"type"`
	Text       string      `json:"text,omitempty"`
	ToolCallID string      `json:"tool_call_id,omitempty"`
	ToolTitle  string      `json:"tool_title,omitempty"`
	ToolKind   string      `json:"tool_kind,omitempty"`
	ToolStatus string      `json:"tool_status,omitempty"`
	ToolInput  string      `json:"tool_input,omitempty"`
	ToolOutput string      `json:"tool_output,omitempty"`
	Plan       []PlanEntry `json:"plan,omitempty"`
	StopReason string      `json:"stop_reason,omitempty"`
}

// --- dorothy CLI <-> Core HTTP IPC DTOs (D15, D41, D42, D43) ---

// IPCInfo is written to <data-dir>/ipc.json by Core so the dorothy CLI can discover and authenticate against it.
type IPCInfo struct {
	Addr       string    `json:"addr"`
	Token      string    `json:"token"`
	PID        int       `json:"pid"`
	InstanceID string    `json:"instance_id,omitempty"`
	StartedAt  time.Time `json:"started_at"`
}

// IPCError is the structured error envelope returned by the Core HTTP IPC server on non-2xx responses.
type IPCError struct {
	Code    string `json:"code"`
	Error   string `json:"error"`
	Details any    `json:"details,omitempty"`
}

// AgreementAddRequest is the HTTP body for POST /v1/agreements.
type AgreementAddRequest struct {
	Text        string `json:"text"`
	SourceMsgID string `json:"source_msg_id"`
	SourceQuote string `json:"source_quote,omitempty"`
}

// CognitionAddRequest is the HTTP body for POST /v1/cognitions.
type CognitionAddRequest struct {
	Text   string `json:"text"`
	Reason string `json:"reason,omitempty"`
	Pinned bool   `json:"pinned,omitempty"`
	Source string `json:"source,omitempty"`
}

// CognitionUpdateRequest is the HTTP body for POST /v1/cognitions/{id}.
type CognitionUpdateRequest struct {
	Text            string `json:"text"`
	Reason          string `json:"reason,omitempty"`
	Pinned          *bool  `json:"pinned,omitempty"`
	Source          string `json:"source,omitempty"`
	ExpectedVersion *int   `json:"expected_version,omitempty"`
}

// ReminderAddRequest is the HTTP body for POST /v1/reminders.
type ReminderAddRequest struct {
	UnlessReply    string               `json:"unless_reply,omitempty"`
	Text           string               `json:"text"`
	When           string               `json:"when,omitempty"`
	FireAt         *time.Time           `json:"fire_at,omitempty"`
	CronExpr       string               `json:"cron_expr,omitempty"`
	Timezone       string               `json:"timezone,omitempty"`
	MissedPolicy   ReminderMissedPolicy `json:"missed_policy,omitempty"`
	NeedsInference bool                 `json:"needs_inference,omitempty"`
}

// BrowserActionRequest is the HTTP body for POST /v1/browser/action.
type BrowserActionRequest struct {
	Action           string `json:"action"`
	URL              string `json:"url,omitempty"`
	Target           string `json:"target,omitempty"`
	Text             string `json:"text,omitempty"`
	Key              string `json:"key,omitempty"`
	Submit           bool   `json:"submit,omitempty"`
	OutPath          string `json:"out_path,omitempty"`
	FullPage         bool   `json:"full_page,omitempty"`
	Scale            string `json:"scale,omitempty"`
	Script           string `json:"script,omitempty"`
	TabID            string `json:"tab_id,omitempty"`
	ExpectedVersion  uint64 `json:"expected_version,omitempty"`
	ExpectedOrigin   string `json:"expected_origin,omitempty"`
	RequestID        string `json:"request_id,omitempty"`
	ViewID           string `json:"view_id,omitempty"`
	CallerController string `json:"caller_controller,omitempty"`
}

// BrowserActionResponse is returned by POST /v1/browser/action.
type BrowserActionResponse struct {
	OK             bool   `json:"ok"`
	Action         string `json:"action"`
	URL            string `json:"url,omitempty"`
	Title          string `json:"title,omitempty"`
	Content        string `json:"content,omitempty"`
	ScreenshotPath string `json:"screenshot_path,omitempty"`
	Wrapped        bool   `json:"wrapped,omitempty"`
	TabID          string `json:"tab_id,omitempty"`
	Origin         string `json:"origin,omitempty"`
	Controller     string `json:"controller,omitempty"`
	ControlVersion uint64 `json:"control_version,omitempty"`
	NavEpoch       uint64 `json:"nav_epoch,omitempty"`
	OutcomeUnknown bool   `json:"outcome_unknown,omitempty"`
	NeedsReadback  bool   `json:"needs_readback,omitempty"`
	ErrorCode      string `json:"error_code,omitempty"`
}

// StatusResponse is returned by GET /v1/status.
type StatusResponse struct {
	Status           RuntimeStatus `json:"status"`
	Segment          SegmentState  `json:"segment"`
	Dream            DreamState    `json:"dream"`
	ActiveAgreements int           `json:"active_agreements"`
	ActiveCognitions int           `json:"active_cognitions"`
	ActiveReminders  int           `json:"active_reminders"`
}

// RotateRequest is the HTTP body for POST /v1/segment/rotate.
type RotateRequest struct {
	Reason string `json:"reason,omitempty"`
	Force  bool   `json:"force,omitempty"`
}

// DreamTriggerResponse is returned by POST /v1/dream/trigger.
type DreamTriggerResponse struct {
	Triggered     bool         `json:"triggered"`
	SkippedReason string       `json:"skipped_reason,omitempty"`
	Result        *DreamResult `json:"result,omitempty"`
	State         DreamState   `json:"state"`
}
