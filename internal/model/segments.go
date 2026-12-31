package model

import (
	"slices"
	"strings"
	"time"
)

// SegmentStatus encodes the lifecycle state of a Segment DAG node (D159, D160, D162).
type SegmentStatus string

const (
	SegmentStatusActive    SegmentStatus = "active"
	SegmentStatusPaused    SegmentStatus = "paused"
	SegmentStatusSealed    SegmentStatus = "sealed"
	SegmentStatusCancelled SegmentStatus = "cancelled"
)

// ForkTriggerKind distinguishes how a segment node was created on the DAG (D163).
type ForkTriggerKind string

const (
	ForkTriggerRoot           ForkTriggerKind = "root"
	ForkTriggerActive         ForkTriggerKind = "active"
	ForkTriggerPassivePreempt ForkTriggerKind = "passive_preempt"
	ForkTriggerRotate         ForkTriggerKind = "rotate"
	ForkTriggerDream          ForkTriggerKind = "dream"
)

// SteerMode classifies inter-segment steering guidance (D164).
type SteerMode string

const (
	SteerModeSoft      SteerMode = "soft"
	SteerModeInterrupt SteerMode = "interrupt"
)

// SteerStatus tracks whether a steering instruction is waiting to be consumed
// at a turn/tool boundary or has been absorbed before sealing (D164, V2-61).
type SteerStatus string

const (
	SteerStatusPending   SteerStatus = "pending"
	SteerStatusConsumed  SteerStatus = "consumed"
	SteerStatusCancelled SteerStatus = "cancelled"
)

// NormalizeBranchRef canonicalizes both git-style refs ("refs/heads/main",
// "refs/heads/branch/<name>", "refs/tasks/<name>", "refs/dream") and short refs
// ("main", "branch/<name>", "task/<name>", "dream") into a stable storage key.
func NormalizeBranchRef(ref string) string {
	r := strings.TrimSpace(ref)
	if r == "" || r == "main" || r == "refs/heads/main" {
		return "main"
	}
	if r == "dream" || r == "refs/dream" {
		return "dream"
	}
	if strings.HasPrefix(r, "refs/heads/branch/") {
		return "branch/" + strings.TrimPrefix(r, "refs/heads/branch/")
	}
	if strings.HasPrefix(r, "refs/heads/") {
		rest := strings.TrimPrefix(r, "refs/heads/")
		if rest == "main" {
			return "main"
		}
		if strings.HasPrefix(rest, "branch/") {
			return rest
		}
		return "branch/" + rest
	}
	if strings.HasPrefix(r, "refs/tasks/") {
		return "task/" + strings.TrimPrefix(r, "refs/tasks/")
	}
	if strings.HasPrefix(r, "tasks/") {
		return "task/" + strings.TrimPrefix(r, "tasks/")
	}
	return r
}

// FullBranchRef returns the canonical git-style ref path for a branch ref (D159).
func FullBranchRef(ref string) string {
	norm := NormalizeBranchRef(ref)
	switch {
	case norm == "main":
		return "refs/heads/main"
	case norm == "dream":
		return "refs/dream"
	case strings.HasPrefix(norm, "branch/"):
		return "refs/heads/" + norm
	case strings.HasPrefix(norm, "task/"):
		return "refs/tasks/" + strings.TrimPrefix(norm, "task/")
	case strings.HasPrefix(norm, "refs/"):
		return norm
	default:
		return "refs/heads/branch/" + norm
	}
}

// InferSegmentRole maps a branch ref name to its D159 default role.
func InferSegmentRole(ref string) SegmentRole {
	norm := NormalizeBranchRef(ref)
	switch {
	case norm == "main":
		return SegmentRoleMain
	case norm == "dream":
		return SegmentRoleDream
	case strings.HasPrefix(norm, "task/"):
		return SegmentRoleTask
	default:
		return SegmentRoleBranch
	}
}

// SteerEntry records one durable inter-segment steering instruction (D164, V2-61).
type SteerEntry struct {
	ID              string      `json:"id"`
	TargetSegmentID string      `json:"target_segment_id"`
	SourceSegmentID string      `json:"source_segment_id,omitempty"`
	SourceCaller    string      `json:"source_caller,omitempty"`
	Mode            SteerMode   `json:"mode"`
	Text            string      `json:"text"`
	AnchorMasterMsg string      `json:"anchor_master_msg,omitempty"`
	ExpectedVersion int64       `json:"expected_version,omitempty"`
	Status          SteerStatus `json:"status"`
	PendingEffects  []string    `json:"pending_effects,omitempty"`
	MessageID       string      `json:"message_id,omitempty"`
	CreatedAt       time.Time   `json:"created_at"`
	ConsumedAt      time.Time   `json:"consumed_at,omitempty"`
}

// SegmentHandoff stores the sealed handoff block written at the footer of a segment (D160, D162).
type SegmentHandoff struct {
	SegmentID        string    `json:"segment_id"`
	Source           string    `json:"source"` // "model-cached" or "core-checkpoint"
	Summary          string    `json:"summary"`
	Artifacts        []string  `json:"artifacts,omitempty"`
	PendingRefs      []string  `json:"pending_refs,omitempty"`
	AgreementVersion int64     `json:"agreement_version,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
}

// SegmentCheckpoint records zero-inference factual recovery state at every confirmed
// turn boundary without saving secrets, private thoughts, or memory snapshots (D160, V2-64, V2-68).
type SegmentCheckpoint struct {
	BranchRef           string    `json:"branch_ref,omitempty"`
	SegmentID           string    `json:"segment_id"`
	ParentSegmentID     string    `json:"parent_segment_id,omitempty"`
	ForkFromMsgID       string    `json:"fork_from_msg,omitempty"`
	AnchorMasterMsgID   string    `json:"anchor_master_msg,omitempty"`
	TaskID              string    `json:"task_id,omitempty"`
	AttemptID           string    `json:"attempt_id,omitempty"`
	LastConfirmedMsgID  string    `json:"last_confirmed_msg_id,omitempty"`
	EstimatedTokens     int       `json:"estimated_tokens,omitempty"`
	AgreementVersion    int64     `json:"agreement_version,omitempty"`
	WorkspaceDir        string    `json:"workspace_dir,omitempty"`
	CacheState          string    `json:"cache_state,omitempty"` // "warm", "cold", or "unknown"
	LastRequestAt       time.Time `json:"last_request_at,omitempty"`
	ToolSummaries       []string  `json:"tool_summaries,omitempty"`
	PendingWriteIntents []string  `json:"pending_write_intents,omitempty"`
	PendingMergeRefs    []string  `json:"pending_merge_refs,omitempty"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// SegmentNode is a first-class node in Dorothy's unified Segment DAG (D159–D165).
// All four historical session types (main, project branch, task fork, dream) share
// this single lifecycle and differ only by branch ref and monotonically-narrowed Scope.
type SegmentNode struct {
	SegmentID               string             `json:"segment_id"`
	Ref                     string             `json:"ref"`
	FullRef                 string             `json:"full_ref,omitempty"`
	Role                    SegmentRole        `json:"role"`
	Status                  SegmentStatus      `json:"status"`
	ForkTrigger             ForkTriggerKind    `json:"fork_trigger"`
	ParentSegmentID         string             `json:"parent_segment_id,omitempty"`
	ForkFromMsgID           string             `json:"fork_from_msg,omitempty"`
	AnchorMasterMsgID       string             `json:"anchor_master_msg,omitempty"`
	MergedSegments          []string           `json:"merged_segments,omitempty"`
	MergedInto              string             `json:"merged_into,omitempty"`
	Harness                 HarnessKind        `json:"harness,omitempty"`
	Model                   string             `json:"model,omitempty"`
	RequestedHarness        HarnessKind        `json:"requested_harness,omitempty"`
	RequestedModel          string             `json:"requested_model,omitempty"`
	RequestedEffort         string             `json:"requested_effort,omitempty"`
	ActualHarness           HarnessKind        `json:"actual_harness,omitempty"`
	ActualModel             string             `json:"actual_model,omitempty"`
	ActualEffort            string             `json:"actual_effort,omitempty"`
	ModelVerificationStatus string             `json:"model_verification_status,omitempty"`
	ModelVerificationReason string             `json:"model_verification_reason,omitempty"`
	WaitingReason           string             `json:"waiting_reason,omitempty"`
	ModelAuthGrant          *SegmentModelGrant `json:"model_auth_grant,omitempty"`
	ACPSessionID            string             `json:"acp_session_id,omitempty"`
	WorkspaceID             string             `json:"workspace_id,omitempty"`
	WorkspaceDir            string             `json:"workspace_dir,omitempty"`
	TaskID                  string             `json:"task_id,omitempty"`
	Controller              string             `json:"controller"`
	ControlVersion          int64              `json:"control_version"`
	TakenOver               bool               `json:"taken_over,omitempty"`
	TakenOverBy             string             `json:"taken_over_by,omitempty"`
	Background              bool               `json:"background,omitempty"`
	WriteLeaseHeld          bool               `json:"write_lease_held,omitempty"`
	Scope                   SegmentScope       `json:"scope"`
	PendingSteers           int                `json:"pending_steers,omitempty"`
	SteerQueue              []SteerEntry       `json:"steer_queue,omitempty"`
	PendingEffects          []string           `json:"pending_effects,omitempty"`
	LastMessageID           string             `json:"last_message_id,omitempty"`
	TurnCount               int                `json:"turn_count"`
	EstimatedTokens         int                `json:"estimated_tokens"`
	AgreementVersion        int64              `json:"agreement_version,omitempty"`
	Checkpoint              *SegmentCheckpoint `json:"checkpoint,omitempty"`
	Handoff                 *SegmentHandoff    `json:"handoff,omitempty"`
	MarkdownPath            string             `json:"markdown_path,omitempty"`
	PauseReason             string             `json:"pause_reason,omitempty"`
	CancelReason            string             `json:"cancel_reason,omitempty"`
	CreatedAt               time.Time          `json:"created_at"`
	UpdatedAt               time.Time          `json:"updated_at"`
	SealedAt                time.Time          `json:"sealed_at,omitempty"`
}

// EffectiveControlVersion returns ControlVersion if set, falling back to 1.
func (s SegmentNode) EffectiveControlVersion() int64 {
	if s.ControlVersion <= 0 {
		return 1
	}
	return s.ControlVersion
}

// IsTerminal reports whether the segment is sealed or cancelled and can no longer accept writes.
func (s SegmentNode) IsTerminal() bool {
	return s.Status == SegmentStatusSealed || s.Status == SegmentStatusCancelled
}

// SegmentRoleRank orders D159 segment roles from broadest (main=3) to narrowest (dream=0)
// so derived segments can never escalate role authority beyond their parent (D159, V2-69).
func SegmentRoleRank(role SegmentRole) int {
	switch role {
	case SegmentRoleMain:
		return 3
	case SegmentRoleBranch:
		return 2
	case SegmentRoleTask:
		return 1
	case SegmentRoleDream:
		return 0
	default:
		return 0
	}
}

// NarrowChildScope computes a strictly monotonic-narrowed SegmentScope for a child segment
// derived from parentScope targeting childRole (D133, D159, V2-69).
// Even if requested specifies wider memory, config writes, projects, role, or actions,
// the result is always <= parentScope and <= target role template ceiling.
func NarrowChildScope(
	parentScope SegmentScope,
	parentSegmentID string,
	childRole SegmentRole,
	workspace string,
	taskID string,
	requested *SegmentScope,
	delegateFork bool,
) SegmentScope {
	if parentScope.Role != "" && SegmentRoleRank(childRole) > SegmentRoleRank(parentScope.Role) {
		childRole = parentScope.Role
	}
	ws := strings.TrimSpace(workspace)
	if ws == "" {
		ws = strings.TrimSpace(parentScope.Workspace)
	}
	tid := strings.TrimSpace(taskID)
	if tid == "" {
		tid = strings.TrimSpace(parentScope.TaskID)
	}

	roleCeiling := DefaultSegmentScope(childRole, ws, tid)
	if childRole == SegmentRoleTask && delegateFork && parentScope.AllowFork {
		roleCeiling.AllowFork = true
		for _, extra := range []ActionName{ActionSegmentFork, ActionSegmentSteer} {
			if !slices.Contains(roleCeiling.AllowedActions, extra) {
				roleCeiling.AllowedActions = append(roleCeiling.AllowedActions, extra)
			}
		}
	}

	// Start from requested if provided, clamped first against the child role ceiling,
	// then strictly attenuated against the parent scope.
	candidate := roleCeiling
	if requested != nil {
		req := *requested
		req.Role = childRole
		if req.Workspace == "" {
			req.Workspace = ws
		}
		if req.TaskID == "" {
			req.TaskID = tid
		}
		if len(req.AllowedActions) == 0 {
			req.AllowedActions = slices.Clone(roleCeiling.AllowedActions)
		}
		if req.Memory == "" {
			req.Memory = roleCeiling.Memory
		}
		candidate = AttenuateSegmentScope(roleCeiling, req, parentSegmentID)
	}

	out := AttenuateSegmentScope(parentScope, candidate, parentSegmentID)
	out.Role = childRole
	// Task and dream segments can never self-accept tasks or modify global config/policies/agreements.
	if childRole == SegmentRoleTask || childRole == SegmentRoleDream {
		out.AllowConfigWrite = false
		out.AllowedActions = filterOutActions(out.AllowedActions,
			ActionConfigSet, ActionConfigReset, ActionConfigRollback,
			ActionHarnessPolicySet, ActionModelPolicySet,
			ActionAgreementAdd, ActionAgreementRemove,
			ActionTaskComplete, ActionTaskRetry, ActionTaskTakeover, ActionTaskVerify, ActionSegmentTakeover, ActionSegmentRelease,
		)
	}
	if childRole == SegmentRoleDream {
		out.AllowFork = false
		out.AllowedActions = filterOutActions(out.AllowedActions, ActionSegmentFork, ActionSegmentSteer)
	}
	// Never grant master-only takeover/release actions to any segment attempt scope.
	out.AllowedActions = filterOutActions(out.AllowedActions, ActionSegmentTakeover, ActionSegmentRelease)
	return out
}

func filterOutActions(in []ActionName, banned ...ActionName) []ActionName {
	if len(in) == 0 {
		return nil
	}
	out := make([]ActionName, 0, len(in))
	for _, a := range in {
		if !slices.Contains(banned, a) {
			out = append(out, a)
		}
	}
	return out
}

// --- P2-07 Segment DAG Request / Response DTOs ---

// SegmentForkRequest forks a new segment from a parent segment (D159, D163).
type SegmentForkRequest struct {
	ParentSegmentID     string                      `json:"parent_segment_id,omitempty"`
	BranchRef           string                      `json:"branch_ref,omitempty"`
	Role                SegmentRole                 `json:"role,omitempty"`
	ForkFromMsgID       string                      `json:"fork_from_msg,omitempty"`
	AnchorMasterMsgID   string                      `json:"anchor_master_msg,omitempty"`
	Brief               string                      `json:"brief,omitempty"`
	WorkspaceID         string                      `json:"workspace_id,omitempty"`
	WorkspaceDir        string                      `json:"workspace_dir,omitempty"`
	TaskID              string                      `json:"task_id,omitempty"`
	Harness             HarnessKind                 `json:"harness,omitempty"`
	Model               string                      `json:"model,omitempty"`
	ExplicitMasterGrant bool                        `json:"explicit_master_grant,omitempty"`
	Constraints         *ModelInvocationConstraints `json:"constraints,omitempty"`
	ForkTrigger         ForkTriggerKind             `json:"fork_trigger,omitempty"`
	RequestedScope      *SegmentScope               `json:"requested_scope,omitempty"`
	AllowFork           *bool                       `json:"allow_fork,omitempty"`
}

// SegmentForkResponse returns the newly forked segment node, its branch ref, and scoped attempt metadata.
type SegmentForkResponse struct {
	Segment   SegmentNode    `json:"segment"`
	Branch    BranchRefState `json:"branch"`
	AttemptID string         `json:"attempt_id,omitempty"`
	Scope     SegmentScope   `json:"scope"`
}

// SegmentViewResponse is the read-only view of a segment (never preempts or mutates controller).
type SegmentViewResponse struct {
	Segment  SegmentNode      `json:"segment"`
	Branch   *BranchRefState  `json:"branch,omitempty"`
	Messages []HistoryMessage `json:"messages"`
	Handoff  *SegmentHandoff  `json:"handoff,omitempty"`
}

// SegmentTreeNode represents a node in the Segment DAG topology tree view.
type SegmentTreeNode struct {
	SegmentID       string            `json:"segment_id"`
	Ref             string            `json:"ref"`
	FullRef         string            `json:"full_ref,omitempty"`
	Role            SegmentRole       `json:"role"`
	Status          SegmentStatus     `json:"status"`
	ForkTrigger     ForkTriggerKind   `json:"fork_trigger"`
	ParentSegmentID string            `json:"parent_segment_id,omitempty"`
	ForkFromMsgID   string            `json:"fork_from_msg,omitempty"`
	MergedSegments  []string          `json:"merged_segments,omitempty"`
	MergedInto      string            `json:"merged_into,omitempty"`
	Controller      string            `json:"controller"`
	ControlVersion  int64             `json:"control_version"`
	TakenOver       bool              `json:"taken_over,omitempty"`
	Background      bool              `json:"background,omitempty"`
	PendingSteers   int               `json:"pending_steers,omitempty"`
	Children        []SegmentTreeNode `json:"children,omitempty"`
}

// SegmentListResponse summarizes branch refs and segment nodes visible to the caller.
type SegmentListResponse struct {
	Branches []BranchRefState  `json:"branches"`
	Segments []SegmentNode     `json:"segments"`
	Tree     []SegmentTreeNode `json:"tree,omitempty"`
}

// SegmentControlRequest carries parameters for takeover, release, pause, resume, and cancel.
type SegmentControlRequest struct {
	BranchRef       string `json:"branch_ref,omitempty"`
	SegmentID       string `json:"segment_id,omitempty"`
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
	Controller      string `json:"controller,omitempty"`
	Reason          string `json:"reason,omitempty"`
	Note            string `json:"note,omitempty"`
	TaskNote        string `json:"task_note,omitempty"`
}

// SegmentControlResponse returns the updated branch ref, segment node, and optional synced task.
type SegmentControlResponse struct {
	Branch  BranchRefState `json:"branch"`
	Segment SegmentNode    `json:"segment"`
	Task    *ManagedTask   `json:"task,omitempty"`
}

// SegmentMessageRequest appends a message to a segment with control-version & D163 preemption checks.
type SegmentMessageRequest struct {
	BranchRef         string     `json:"branch_ref,omitempty"`
	SegmentID         string     `json:"segment_id,omitempty"`
	Text              string     `json:"text"`
	Speaker           Speaker    `json:"speaker,omitempty"`
	WakeupRole        WakeupRole `json:"wakeup_role,omitempty"`
	ExpectedVersion   *int64     `json:"expected_version,omitempty"`
	Controller        string     `json:"controller,omitempty"`
	AnchorMasterMsgID string     `json:"anchor_master_msg,omitempty"`
}

// SegmentMessageResponse returns the persisted message and any D163 passive preemption outcome.
type SegmentMessageResponse struct {
	Message                HistoryMessage `json:"message"`
	Segment                SegmentNode    `json:"segment"`
	Branch                 BranchRefState `json:"branch"`
	Preempted              bool           `json:"preempted,omitempty"`
	DemotedSegmentID       string         `json:"demoted_segment_id,omitempty"`
	NewForegroundSegmentID string         `json:"new_foreground_segment_id,omitempty"`
}

// SegmentSteerRequest sends a soft or --interrupt hard steering instruction to a background segment (D164).
type SegmentSteerRequest struct {
	TargetSegmentID   string   `json:"target_segment_id,omitempty"`
	TargetRef         string   `json:"target_ref,omitempty"`
	SourceSegmentID   string   `json:"source_segment_id,omitempty"`
	Text              string   `json:"text"`
	Interrupt         bool     `json:"interrupt,omitempty"`
	AnchorMasterMsgID string   `json:"anchor_master_msg,omitempty"`
	ExpectedVersion   *int64   `json:"expected_version,omitempty"`
	PendingEffects    []string `json:"pending_effects,omitempty"`
}

// SegmentSteerResponse reports the recorded steering entry and hard-interrupt cancellation result.
type SegmentSteerResponse struct {
	Steer             SteerEntry  `json:"steer"`
	Segment           SegmentNode `json:"segment"`
	CancelledInFlight bool        `json:"cancelled_in_flight,omitempty"`
	PendingEffects    []string    `json:"pending_effects,omitempty"`
}

// SegmentSealRequest seals a segment with a handoff footer (D160, D162).
type SegmentSealRequest struct {
	SegmentID       string   `json:"segment_id,omitempty"`
	HandoffSource   string   `json:"handoff_source,omitempty"` // "model-cached" or "core-checkpoint"
	Summary         string   `json:"summary,omitempty"`
	Artifacts       []string `json:"artifacts,omitempty"`
	PendingRefs     []string `json:"pending_refs,omitempty"`
	ExpectedVersion *int64   `json:"expected_version,omitempty"`
	Force           bool     `json:"force,omitempty"`
}

// SegmentMergeRequest merges a sealed segment's handoff into the current head of TargetRef (D161, D164).
type SegmentMergeRequest struct {
	SourceSegmentID string `json:"source_segment_id,omitempty"`
	TargetRef       string `json:"target_ref,omitempty"`
	Summary         string `json:"summary,omitempty"`
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
	ForceRotate     bool   `json:"force_rotate,omitempty"`
}

// SegmentMergeResponse reports the merged source, dynamically resolved target head, merge track, and merge message.
type SegmentMergeResponse struct {
	Mode                 string         `json:"mode,omitempty"` // "hot_merge" or "rotate_merge"
	Source               SegmentNode    `json:"source"`
	Target               SegmentNode    `json:"target"`
	RotatedFromSegmentID string         `json:"rotated_from_segment_id,omitempty"`
	Branch               BranchRefState `json:"branch"`
	MergeMessage         HistoryMessage `json:"merge_message,omitempty"`
}
