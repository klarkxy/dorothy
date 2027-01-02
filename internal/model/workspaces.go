package model

import (
	"encoding/json"
	"time"
)

// ClientKind classifies a local client attached to Dorothy Core on the same machine (D157).
type ClientKind string

const (
	ClientKindCLI      ClientKind = "cli"
	ClientKindDesktop  ClientKind = "desktop"
	ClientKindHeadless ClientKind = "headless"
)

// ClientSession describes one locally connected CLI or desktop client.
// Disconnecting a client releases only its session/subscription without stopping Core (V2-45, V2-49).
type ClientSession struct {
	ClientID    string     `json:"client_id"`
	Kind        ClientKind `json:"kind"`
	PID         int        `json:"pid,omitempty"`
	BranchRef   string     `json:"branch_ref,omitempty"`
	WorkspaceID string     `json:"workspace_id,omitempty"`
	Notifiable  bool       `json:"notifiable"`
	AttachedAt  time.Time  `json:"attached_at"`
	LastSeenAt  time.Time  `json:"last_seen_at"`
}

// ClientAttachRequest registers a local client with Core over localhost IPC.
type ClientAttachRequest struct {
	ClientID    string     `json:"client_id,omitempty"`
	Kind        ClientKind `json:"kind,omitempty"`
	PID         int        `json:"pid,omitempty"`
	BranchRef   string     `json:"branch_ref,omitempty"`
	WorkspaceID string     `json:"workspace_id,omitempty"`
	Notifiable  *bool      `json:"notifiable,omitempty"`
}

// ClientAttachResponse returns the assigned client handle and current Core cursor metadata.
type ClientAttachResponse struct {
	ClientID             string `json:"client_id"`
	InstanceID           string `json:"instance_id"`
	CorePID              int    `json:"core_pid"`
	BranchRef            string `json:"branch_ref"`
	HeadSegmentID        string `json:"head_segment_id"`
	RefVersion           int64  `json:"ref_version"`
	LastEventSeq         uint64 `json:"last_event_seq"`
	ConnectedClients     int    `json:"connected_clients"`
	NotifiableClients    int    `json:"notifiable_clients"`
	PendingNotifications int    `json:"pending_notifications"`
}

// ClientListResponse summarizes attached local clients and notification reachability.
type ClientListResponse struct {
	InstanceID           string          `json:"instance_id"`
	CorePID              int             `json:"core_pid"`
	ConnectedClients     int             `json:"connected_clients"`
	NotifiableClients    int             `json:"notifiable_clients"`
	PendingNotifications int             `json:"pending_notifications"`
	Clients              []ClientSession `json:"clients"`
}

// PendingNotification records a notification emitted by Core (e.g. a due reminder)
// along with whether a reachable local client existed at emission time (V2-46).
// When no reachable client is online, Core marks PendingView=true and never claims the master read it.
type PendingNotification struct {
	ID             string    `json:"id"`
	Kind           string    `json:"kind"`
	RefID          string    `json:"ref_id,omitempty"`
	EventSeq       uint64    `json:"event_seq,omitempty"`
	Text           string    `json:"text"`
	PendingView    bool      `json:"pending_view"`
	Delivered      bool      `json:"delivered"`
	Acknowledged   bool      `json:"acknowledged"`
	AcknowledgedBy string    `json:"acknowledged_by,omitempty"`
	AcknowledgedAt time.Time `json:"acknowledged_at,omitempty"`
	Reason         string    `json:"reason,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// WorktreeLeaseStatus tracks whether a local working copy's write lease is active,
// requires post-crash verification, or has been released (D164, V2-49).
type WorktreeLeaseStatus string

const (
	WorktreeLeaseActive            WorktreeLeaseStatus = "active"
	WorktreeLeaseNeedsVerification WorktreeLeaseStatus = "needs_verification"
	WorktreeLeaseReleased          WorktreeLeaseStatus = "released"
)

// WorktreeWriteLease tracks exclusive managed write ownership for a local working copy.
// Background construction segments keep holding this lease until sealed or cancelled (D164),
// and unexpected executor process exit transitions it to needs_verification (V2-49).
type WorktreeWriteLease struct {
	WorkspaceID string              `json:"workspace_id"`
	RootPath    string              `json:"root_path"`
	SegmentID   string              `json:"segment_id"`
	AttemptID   string              `json:"attempt_id,omitempty"`
	TaskID      string              `json:"task_id,omitempty"`
	ExecutorID  string              `json:"executor_id,omitempty"`
	ExecutorPID int                 `json:"executor_pid,omitempty"`
	Background  bool                `json:"background,omitempty"`
	Status      WorktreeLeaseStatus `json:"status"`
	Reason      string              `json:"reason,omitempty"`
	AcquiredAt  time.Time           `json:"acquired_at"`
	UpdatedAt   time.Time           `json:"updated_at"`
}

// Workspace is a stable, ID-keyed project/working-copy record decoupled from
// current working directory, directory basename, client connection, or segment ID (V2-48).
type Workspace struct {
	ID            string              `json:"id"`
	Name          string              `json:"name"`
	RootPath      string              `json:"root_path"`
	RepoHint      string              `json:"repo_hint,omitempty"`
	DefaultBranch string              `json:"default_branch,omitempty"`
	Version       int64               `json:"version"`
	WriteLease    *WorktreeWriteLease `json:"write_lease,omitempty"`
	CreatedAt     time.Time           `json:"created_at"`
	UpdatedAt     time.Time           `json:"updated_at"`
}

// WorkspaceResolveRequest resolves an existing workspace by ID or canonical RootPath,
// creating one automatically when CreateIfMissing is nil or true (V2-48).
type WorkspaceResolveRequest struct {
	WorkspaceID     string `json:"workspace_id,omitempty"`
	RootPath        string `json:"root_path,omitempty"`
	Name            string `json:"name,omitempty"`
	RepoHint        string `json:"repo_hint,omitempty"`
	CreateIfMissing *bool  `json:"create_if_missing,omitempty"`
}

// WorktreeLeaseAcquireRequest acquires or validates a write lease on a workspace working copy.
type WorktreeLeaseAcquireRequest struct {
	SegmentID   string `json:"segment_id"`
	AttemptID   string `json:"attempt_id,omitempty"`
	TaskID      string `json:"task_id,omitempty"`
	ExecutorID  string `json:"executor_id,omitempty"`
	ExecutorPID int    `json:"executor_pid,omitempty"`
	Background  bool   `json:"background,omitempty"`
}

// WorktreeLeaseExitRequest reports that a local executor process exited unexpectedly (V2-49).
type WorktreeLeaseExitRequest struct {
	SegmentID  string `json:"segment_id,omitempty"`
	AttemptID  string `json:"attempt_id,omitempty"`
	ExecutorID string `json:"executor_id,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// WorktreeLeaseVerifyRequest records post-exit verification of a local working copy (V2-49).
type WorktreeLeaseVerifyRequest struct {
	SegmentID  string `json:"segment_id,omitempty"`
	VerifiedBy string `json:"verified_by,omitempty"`
	Evidence   string `json:"evidence,omitempty"`
	Release    bool   `json:"release,omitempty"`
}

// BranchRefState maps a lightweight branch ref ("main", "branch/<slug>", "task/<slug>", "dream")
// to its current foreground head segment, monotonic ref/control versions, and ownership state (D159, D163, V2-61).
type BranchRefState struct {
	Ref                string      `json:"ref"`
	FullRef            string      `json:"full_ref,omitempty"`
	Role               SegmentRole `json:"role,omitempty"`
	HeadSegmentID      string      `json:"head_segment_id"`
	RefVersion         int64       `json:"ref_version"`
	ControlVersion     int64       `json:"control_version,omitempty"`
	WorkspaceID        string      `json:"workspace_id,omitempty"`
	TaskID             string      `json:"task_id,omitempty"`
	ParentRef          string      `json:"parent_ref,omitempty"`
	Controller         string      `json:"controller,omitempty"`
	TakenOver          bool        `json:"taken_over,omitempty"`
	TakenOverBy        string      `json:"taken_over_by,omitempty"`
	ParentPaused       bool        `json:"parent_paused,omitempty"`
	ReadOnly           bool        `json:"read_only,omitempty"`
	Archived           bool        `json:"archived,omitempty"`
	BackgroundSegments []string    `json:"background_segments,omitempty"`
	UpdatedAt          time.Time   `json:"updated_at"`
}

// EffectiveControlVersion returns ControlVersion if set, falling back to 1 for legacy records.
func (b BranchRefState) EffectiveControlVersion() int64 {
	if b.ControlVersion <= 0 {
		return 1
	}
	return b.ControlVersion
}

// BranchHeadChange describes an atomic branch head pointer advance broadcast to
// all local clients subscribed to the branch (D163, P2-06/P2-07 seam).
type BranchHeadChange struct {
	BranchRef           string `json:"branch_ref"`
	OldSegmentID        string `json:"old_segment_id,omitempty"`
	NewSegmentID        string `json:"new_segment_id"`
	RefVersion          int64  `json:"ref_version"`
	WorkspaceID         string `json:"workspace_id,omitempty"`
	Reason              string `json:"reason,omitempty"`
	BackgroundSegmentID string `json:"background_segment_id,omitempty"`
}

// BranchAdvanceRequest atomically advances a branch ref head with optimistic version checking.
type BranchAdvanceRequest struct {
	BranchRef             string `json:"branch_ref"`
	NewSegmentID          string `json:"new_segment_id"`
	ExpectedRefVersion    *int64 `json:"expected_ref_version,omitempty"`
	WorkspaceID           string `json:"workspace_id,omitempty"`
	Controller            string `json:"controller,omitempty"`
	Reason                string `json:"reason,omitempty"`
	DemoteOldToBackground bool   `json:"demote_old_to_background,omitempty"`
}

// RequestLedgerRecord persists the outcome of an idempotent mutating request keyed
// by (client_id, request_id) so reconnect retries execute strictly once (V2-47).
type RequestLedgerRecord struct {
	Key          string          `json:"key"`
	Principal    string          `json:"principal,omitempty"`
	ClientID     string          `json:"client_id"`
	RequestID    string          `json:"request_id"`
	Action       string          `json:"action"`
	TargetID     string          `json:"target_id,omitempty"`
	ParamsHash   string          `json:"params_hash"`
	StatusCode   int             `json:"status_code"`
	ResponseJSON json.RawMessage `json:"response_json"`
	CreatedAt    time.Time       `json:"created_at"`
}

// EventReplayResponse is returned by GET /v1/events for cursor-based catch-up (V2-47).
type EventReplayResponse struct {
	InstanceID       string  `json:"instance_id"`
	LastEventSeq     uint64  `json:"last_event_seq"`
	OldestSeq        uint64  `json:"oldest_seq"`
	SnapshotRequired bool    `json:"snapshot_required"`
	Reason           string  `json:"reason,omitempty"`
	Events           []Event `json:"events"`
}

// TaskCreateRequest creates a managed task and optionally resolves/creates its
// workspace automatically from RootPath without requiring manual project setup (V2-48).
type TaskCreateRequest struct {
	ID                 string                      `json:"id,omitempty"`
	Kind               TaskKind                    `json:"kind,omitempty"`
	Title              string                      `json:"title"`
	WorkspaceID        string                      `json:"workspace_id,omitempty"`
	RootPath           string                      `json:"root_path,omitempty"`
	WorkspaceName      string                      `json:"workspace_name,omitempty"`
	BranchRef          string                      `json:"branch_ref,omitempty"`
	SegmentID          string                      `json:"segment_id,omitempty"`
	AnchorMasterMsgID  string                      `json:"anchor_master_msg_id,omitempty"`
	AcceptanceCriteria []string                    `json:"acceptance_criteria,omitempty"`
	PreferredModel     string                      `json:"preferred_model,omitempty"`
	PinnedModelOnly    bool                        `json:"pinned_model_only,omitempty"`
	ModelConstraints   *ModelInvocationConstraints `json:"model_constraints,omitempty"`
	ExternalRef        *ExternalTaskRef            `json:"external_ref,omitempty"`
	Harness            HarnessKind                 `json:"harness,omitempty"`
	Model              string                      `json:"model,omitempty"`
}

// TaskUpdateRequest updates mutable fields on a ManagedTask with optimistic version locking (V2-47).
type TaskUpdateRequest struct {
	Title           *string `json:"title,omitempty"`
	Status          *string `json:"status,omitempty"`
	ProgressNote    *string `json:"progress_note,omitempty"`
	Evidence        *string `json:"evidence,omitempty"`
	BranchRef       *string `json:"branch_ref,omitempty"`
	ExpectedVersion *int    `json:"expected_version,omitempty"`
}

// VersionConflictDetail is returned inside IPCError.Details when expected_version does not match (V2-47).
type VersionConflictDetail struct {
	Object          string `json:"object"`
	TargetID        string `json:"target_id"`
	ExpectedVersion int64  `json:"expected_version"`
	CurrentVersion  int64  `json:"current_version"`
	Current         any    `json:"current,omitempty"`
}
