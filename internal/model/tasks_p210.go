package model

import (
	"slices"
	"strings"
	"time"
)

// TaskKind distinguishes internal managed segment-fork delegation from external
// remote workflow references such as A/42 and B/42 (tasks.md §1, V2-13).
type TaskKind string

const (
	TaskKindInternalFork     TaskKind = "internal_fork"
	TaskKindExternalWorkflow TaskKind = "external_workflow"
)

// ExternalTaskRef binds a local ManagedTask to a specific remote connection,
// account, remote object, and request reference so colliding remote IDs (e.g.
// A/42 vs B/42) never conflate or misroute cancellation (tasks.md §1, V2-13).
type ExternalTaskRef struct {
	Connection           string    `json:"connection"`
	Account              string    `json:"account,omitempty"`
	RemoteID             string    `json:"remote_id"`
	RemoteObject         string    `json:"remote_object,omitempty"`
	RequestRef           string    `json:"request_ref,omitempty"`
	DisplayRef           string    `json:"display_ref,omitempty"`
	SupportsQuery        bool      `json:"supports_query,omitempty"`
	SupportsCancel       bool      `json:"supports_cancel,omitempty"`
	RemoteStatus         string    `json:"remote_status,omitempty"`
	Offline              bool      `json:"offline,omitempty"`
	LastRemoteSeq        uint64    `json:"last_remote_seq,omitempty"`
	LastCheckedAt        time.Time `json:"last_checked_at,omitempty"`
	LastVerifiedEvidence string    `json:"last_verified_evidence,omitempty"`
}

// CanonicalDisplayRef returns the stable human-readable "<connection>/<remote_id>" label.
func (r ExternalTaskRef) CanonicalDisplayRef() string {
	if s := strings.TrimSpace(r.DisplayRef); s != "" {
		return s
	}
	conn := strings.TrimSpace(r.Connection)
	rid := strings.TrimSpace(r.RemoteID)
	if conn != "" && rid != "" {
		return conn + "/" + rid
	}
	if rid != "" {
		return rid
	}
	return conn
}

// TaskAttemptStatus tracks the lifecycle of one execution attempt of a ManagedTask.
type TaskAttemptStatus string

const (
	AttemptStatusActive              TaskAttemptStatus = "active"
	AttemptStatusRetrying            TaskAttemptStatus = "retrying"
	AttemptStatusWaitingRetry        TaskAttemptStatus = "waiting_retry"
	AttemptStatusWaitingVerification TaskAttemptStatus = "waiting_verification"
	AttemptStatusWaitingJudge        TaskAttemptStatus = "waiting_judge"
	AttemptStatusSealedFailed        TaskAttemptStatus = "sealed_failed"
	AttemptStatusSealedTakeover      TaskAttemptStatus = "sealed_takeover"
	AttemptStatusCompleted           TaskAttemptStatus = "completed"
	AttemptStatusCancelled           TaskAttemptStatus = "cancelled"
	AttemptStatusSuperseded          TaskAttemptStatus = "superseded"
)

// IsTerminal reports whether the attempt can no longer execute or advance task state.
func (s TaskAttemptStatus) IsTerminal() bool {
	switch s {
	case AttemptStatusSealedFailed, AttemptStatusSealedTakeover,
		AttemptStatusCompleted, AttemptStatusCancelled, AttemptStatusSuperseded:
		return true
	default:
		return false
	}
}

// FailureClass categorizes an execution failure for bounded retry and takeover rules (handoff.md §3, V2-52).
type FailureClass string

const (
	FailureTemporaryUnaccepted FailureClass = "temporary_unaccepted"
	FailureRateLimited         FailureClass = "rate_limited"
	FailureQuotaExhausted      FailureClass = "quota_exhausted"
	FailureAuthExpired         FailureClass = "auth_expired"
	FailurePermissionDenied    FailureClass = "permission_denied"
	FailureOwnerCancelled      FailureClass = "owner_cancelled"
	FailureModelParamInvalid   FailureClass = "model_param_invalid"
	FailureUnknownOutcomeWrite FailureClass = "unknown_outcome_write"
	FailureUnknown             FailureClass = "unknown"
)

// FailureDisposition describes Core's deterministic reflex response to a FailureClass.
type FailureDisposition string

const (
	DispositionRetryOriginal   FailureDisposition = "retry_original_combo"
	DispositionWaitAndVerify   FailureDisposition = "wait_and_verify"
	DispositionStopReportOnce  FailureDisposition = "stop_and_report_once"
	DispositionStopTerminal    FailureDisposition = "stop_terminal"
	DispositionRefreshOrRotate FailureDisposition = "refresh_or_rotate_original"
)

// PendingOpStatus models the durable verification lifecycle of an external write
// operation (such as creating a PR) across disconnects, crashes, and restarts (V2-12, V2-55, V2-67).
type PendingOpStatus string

const (
	PendingOpPendingDispatch      PendingOpStatus = "pending_dispatch"
	PendingOpDispatchedUnverified PendingOpStatus = "dispatched_unverified"
	PendingOpVerifiedCreated      PendingOpStatus = "verified_created"
	PendingOpVerifiedNotCreated   PendingOpStatus = "verified_not_created"
	PendingOpVerifiedStopped      PendingOpStatus = "verified_stopped"
	PendingOpCancelled            PendingOpStatus = "cancelled"
)

// PendingExternalOp tracks an in-flight or post-crash external side effect bound to
// a task attempt so Core verifies remote state before replaying or handing off (V2-12, V2-55, V2-67).
type PendingExternalOp struct {
	OpID                string          `json:"op_id"`
	WriteIntentKey      string          `json:"write_intent_key,omitempty"`
	TaskID              string          `json:"task_id"`
	AttemptID           string          `json:"attempt_id"`
	SegmentID           string          `json:"segment_id,omitempty"`
	Action              string          `json:"action"`
	TargetRef           string          `json:"target_ref"`
	Status              PendingOpStatus `json:"status"`
	ResultRef           string          `json:"result_ref,omitempty"`
	LocalProcessActive  bool            `json:"local_process_active,omitempty"`
	LocalProcessStopped bool            `json:"local_process_stopped,omitempty"`
	LastError           string          `json:"last_error,omitempty"`
	VerifiedBy          string          `json:"verified_by,omitempty"`
	VerifiedAt          time.Time       `json:"verified_at,omitempty"`
	CreatedAt           time.Time       `json:"created_at"`
	UpdatedAt           time.Time       `json:"updated_at"`
}

// BlocksTakeover reports whether this pending operation prevents safe concurrent takeover
// or duplicate write submission (V2-12, V2-55, V2-67).
func (op PendingExternalOp) BlocksTakeover() (bool, string) {
	if op.LocalProcessActive && !op.LocalProcessStopped {
		return true, "old_local_write_not_stopped"
	}
	switch op.Status {
	case PendingOpPendingDispatch, PendingOpDispatchedUnverified:
		return true, "unverified_external_write"
	default:
		return false, ""
	}
}

// FailedComboRecord records a (harness, model) pair that already failed on a task
// so cross-harness takeover prevents infinite A <-> B ping-pong (handoff.md §3).
type FailedComboRecord struct {
	Harness      HarnessKind  `json:"harness"`
	Model        string       `json:"model"`
	AttemptID    string       `json:"attempt_id,omitempty"`
	FailureClass FailureClass `json:"failure_class"`
	Reason       string       `json:"reason,omitempty"`
	FailedAt     time.Time    `json:"failed_at"`
}

// StaleReceiptRecord stores a late or stale callback from a sealed segment, superseded
// attempt, or out-of-order external event strictly as read-only audit evidence (V2-13, V2-53, V2-67).
type StaleReceiptRecord struct {
	ReceiptID      string    `json:"receipt_id"`
	TaskID         string    `json:"task_id"`
	AttemptID      string    `json:"attempt_id,omitempty"`
	SegmentID      string    `json:"segment_id,omitempty"`
	Epoch          uint64    `json:"epoch,omitempty"`
	RemoteSeq      uint64    `json:"remote_seq,omitempty"`
	Kind           string    `json:"kind"`
	Status         string    `json:"status,omitempty"`
	Summary        string    `json:"summary,omitempty"`
	RejectedReason string    `json:"rejected_reason"`
	ReceivedAt     time.Time `json:"received_at"`
}

// TaskAttempt is a first-class persisted execution attempt belonging to a single ManagedTask.
// Multiple attempts (including cross-harness forked takeovers) share one stable Task ID and
// acceptance criteria while isolating attempt credentials, epochs, worktrees, and login state.
type TaskAttempt struct {
	ID                  string              `json:"id"`
	TaskID              string              `json:"task_id"`
	AttemptNo           int                 `json:"attempt_no"`
	Epoch               uint64              `json:"epoch"`
	SegmentID           string              `json:"segment_id,omitempty"`
	ParentSegmentID     string              `json:"parent_segment_id,omitempty"`
	BranchRef           string              `json:"branch_ref,omitempty"`
	Harness             HarnessKind         `json:"harness,omitempty"`
	Model               string              `json:"model,omitempty"`
	WorktreePath        string              `json:"worktree_path,omitempty"`
	WorktreeLeaseID     string              `json:"worktree_lease_id,omitempty"`
	LoginEnvFingerprint string              `json:"login_env_fingerprint,omitempty"`
	Status              TaskAttemptStatus   `json:"status"`
	RetryCount          int                 `json:"retry_count"`
	MaxRetries          int                 `json:"max_retries"`
	NextRetryAt         time.Time           `json:"next_retry_at,omitempty"`
	CumulativeRetryMs   int64               `json:"cumulative_retry_ms,omitempty"`
	LastErrorClass      FailureClass        `json:"last_error_class,omitempty"`
	LastError           string              `json:"last_error,omitempty"`
	QuotaReported       bool                `json:"quota_reported,omitempty"`
	FailureReported     bool                `json:"failure_reported,omitempty"`
	HandoffRef          string              `json:"handoff_ref,omitempty"`
	HandoffSource       string              `json:"handoff_source,omitempty"`
	LocalProcessActive  bool                `json:"local_process_active,omitempty"`
	LocalProcessStopped bool                `json:"local_process_stopped,omitempty"`
	PendingOps          []PendingExternalOp `json:"pending_ops,omitempty"`
	ArtifactRefs        []string            `json:"artifact_refs,omitempty"`
	CreatedAt           time.Time           `json:"created_at"`
	UpdatedAt           time.Time           `json:"updated_at"`
	FinishedAt          time.Time           `json:"finished_at,omitempty"`
}

// HarnessModelCombo names a concrete (harness, real_model_id) candidate for Dot takeover judgment.
type HarnessModelCombo struct {
	Harness     HarnessKind `json:"harness"`
	Model       string      `json:"model"`
	DisplayName string      `json:"display_name,omitempty"`
}

// TakeoverEnvSnapshot captures the pre-takeover repository, worktree, permission, tool,
// and login checks required before launching a cross-harness takeover attempt (V2-56).
type TakeoverEnvSnapshot struct {
	ExpectedRepoHint         string   `json:"expected_repo_hint,omitempty"`
	ActualRepoHint           string   `json:"actual_repo_hint,omitempty"`
	ExpectedBranch           string   `json:"expected_branch,omitempty"`
	ActualBranch             string   `json:"actual_branch,omitempty"`
	ExpectedHeadCommit       string   `json:"expected_head_commit,omitempty"`
	ActualHeadCommit         string   `json:"actual_head_commit,omitempty"`
	ExpectedWorktreePath     string   `json:"expected_worktree_path,omitempty"`
	ActualWorktreePath       string   `json:"actual_worktree_path,omitempty"`
	DirtyFiles               []string `json:"dirty_files,omitempty"`
	ExpectedDirtyFiles       []string `json:"expected_dirty_files,omitempty"`
	RequireCleanWorktree     bool     `json:"require_clean_worktree,omitempty"`
	PermissionsOK            *bool    `json:"permissions_ok,omitempty"`
	PermissionError          string   `json:"permission_error,omitempty"`
	RequiredTools            []string `json:"required_tools,omitempty"`
	AvailableTools           []string `json:"available_tools,omitempty"`
	MissingTools             []string `json:"missing_tools,omitempty"`
	LoginAvailable           *bool    `json:"login_available,omitempty"`
	LoginError               string   `json:"login_error,omitempty"`
	LoginEnvFingerprint      string   `json:"login_env_fingerprint,omitempty"`
	ExplicitSharedWorktreeOK bool     `json:"explicit_shared_worktree_ok,omitempty"`
	ExplicitSharedLoginOK    bool     `json:"explicit_shared_login_ok,omitempty"`
}

// TakeoverEnvCheckResult summarizes the outcome of pre-takeover worktree & environment checks (V2-56).
type TakeoverEnvCheckResult struct {
	Passed          bool     `json:"passed"`
	BlockingReasons []string `json:"blocking_reasons,omitempty"`
	Summary         string   `json:"summary,omitempty"`
}

// TakeoverCandidateEvaluation records Core's hard-policy eligibility verdict for one candidate combo (V2-54).
type TakeoverCandidateEvaluation struct {
	Harness       HarnessKind `json:"harness"`
	Model         string      `json:"model"`
	Eligible      bool        `json:"eligible"`
	Code          string      `json:"code,omitempty"`
	Reason        string      `json:"reason,omitempty"`
	AgreementNote string      `json:"agreement_note,omitempty"`
}

// --- P2-10 Task Attempt, Retry, Verification, and Takeover Request/Response DTOs ---

// TaskAttemptsResponse returns a task together with its ordered attempts, pending ops, and stale receipts.
type TaskAttemptsResponse struct {
	Task          ManagedTask          `json:"task"`
	Attempts      []TaskAttempt        `json:"attempts"`
	PendingOps    []PendingExternalOp  `json:"pending_ops,omitempty"`
	StaleReceipts []StaleReceiptRecord `json:"stale_receipts,omitempty"`
}

// TaskRetryRequest triggers or records a bounded safe retry on the task's original (harness, model).
type TaskRetryRequest struct {
	AttemptID       string `json:"attempt_id,omitempty"`
	ErrorText       string `json:"error_text,omitempty"`
	Dispatched      bool   `json:"dispatched,omitempty"`
	ExplicitCancel  bool   `json:"explicit_cancel,omitempty"`
	RetryAfterSec   int    `json:"retry_after_sec,omitempty"`
	ExpectedVersion *int   `json:"expected_version,omitempty"`
}

// TaskRetryResponse reports the classification, disposition, and persisted retry count.
type TaskRetryResponse struct {
	Task           ManagedTask        `json:"task"`
	Attempt        TaskAttempt        `json:"attempt"`
	FailureClass   FailureClass       `json:"failure_class"`
	Disposition    FailureDisposition `json:"disposition"`
	Retried        bool               `json:"retried"`
	Stopped        bool               `json:"stopped"`
	RetryCount     int                `json:"retry_count"`
	MaxRetries     int                `json:"max_retries"`
	NextRetryAt    time.Time          `json:"next_retry_at,omitempty"`
	ReportedOnce   bool               `json:"reported_once,omitempty"`
	HandoffRef     string             `json:"handoff_ref,omitempty"`
	BlockingReason string             `json:"blocking_reason,omitempty"`
}

// TaskTakeoverRequest requests Dot-judged cross-harness forked takeover for a task (V2-53, V2-54, V2-55, V2-56).
type TaskTakeoverRequest struct {
	TargetHarness       HarnessKind          `json:"target_harness,omitempty"`
	TargetModel         string               `json:"target_model,omitempty"`
	CandidateCombos     []HarnessModelCombo  `json:"candidate_combos,omitempty"`
	WorktreePath        string               `json:"worktree_path,omitempty"`
	LoginEnvFingerprint string               `json:"login_env_fingerprint,omitempty"`
	EnvCheck            *TakeoverEnvSnapshot `json:"env_check,omitempty"`
	Reason              string               `json:"reason,omitempty"`
	JudgeAvailable      *bool                `json:"judge_available,omitempty"`
	ExpectedVersion     *int                 `json:"expected_version,omitempty"`
}

// TaskTakeoverResponse returns the takeover verdict, new attempt/segment (if launched),
// or explicit waiting/blocking reasons when parked or rejected.
type TaskTakeoverResponse struct {
	TakenOver        bool                          `json:"taken_over"`
	Waiting          bool                          `json:"waiting,omitempty"`
	Blocked          bool                          `json:"blocked,omitempty"`
	WaitingReason    string                        `json:"waiting_reason,omitempty"`
	BlockingReasons  []string                      `json:"blocking_reasons,omitempty"`
	Task             ManagedTask                   `json:"task"`
	PreviousAttempt  *TaskAttempt                  `json:"previous_attempt,omitempty"`
	NewAttempt       *TaskAttempt                  `json:"new_attempt,omitempty"`
	SealedSegmentID  string                        `json:"sealed_segment_id,omitempty"`
	NewSegment       *SegmentNode                  `json:"new_segment,omitempty"`
	Branch           *BranchRefState               `json:"branch,omitempty"`
	SelectedHarness  HarnessKind                   `json:"selected_harness,omitempty"`
	SelectedModel    string                        `json:"selected_model,omitempty"`
	JudgmentReason   string                        `json:"judgment_reason,omitempty"`
	ReusedArtifacts  []string                      `json:"reused_artifacts,omitempty"`
	EnvCheck         *TakeoverEnvCheckResult       `json:"env_check,omitempty"`
	CandidateResults []TakeoverCandidateEvaluation `json:"candidate_results,omitempty"`
}

// TaskExternalOpVerifyRequest verifies an unverified pending external write or local process stop (V2-12, V2-55, V2-67).
type TaskExternalOpVerifyRequest struct {
	OpID                string          `json:"op_id,omitempty"`
	AttemptID           string          `json:"attempt_id,omitempty"`
	Status              PendingOpStatus `json:"status,omitempty"`
	ResultRef           string          `json:"result_ref,omitempty"`
	Evidence            string          `json:"evidence,omitempty"`
	LocalProcessStopped *bool           `json:"local_process_stopped,omitempty"`
	UseRemoteVerifier   bool            `json:"use_remote_verifier,omitempty"`
	ExpectedVersion     *int            `json:"expected_version,omitempty"`
}

// TaskExternalOpVerifyResponse returns the updated task, attempt, and verified pending op.
type TaskExternalOpVerifyResponse struct {
	Task        ManagedTask        `json:"task"`
	Attempt     *TaskAttempt       `json:"attempt,omitempty"`
	Op          *PendingExternalOp `json:"op,omitempty"`
	ReusedRef   string             `json:"reused_ref,omitempty"`
	StillLocked bool               `json:"still_locked,omitempty"`
	Reason      string             `json:"reason,omitempty"`
}

// TaskCancelRequest cancels an internal or external task with optional expected_version and reason (V2-13, V2-52).
type TaskCancelRequest struct {
	Reason          string `json:"reason,omitempty"`
	ExpectedVersion *int   `json:"expected_version,omitempty"`
}

// ComputeTaskAvailableActions derives the current permissible UI/CLI actions for a task snapshot (tasks.md §2).
func ComputeTaskAvailableActions(t ManagedTask) []string {
	var actions []string
	switch t.Status {
	case "completed", "cancelled":
		return []string{"inspect"}
	case "needs_verification":
		actions = append(actions, "verify", "cancel")
	case "waiting_judge", "blocked":
		actions = append(actions, "takeover", "retry", "cancel")
	case "cancelling":
		actions = append(actions, "verify")
	default:
		actions = append(actions, "cancel")
		if t.Kind == TaskKindExternalWorkflow {
			actions = append(actions, "refresh")
		} else {
			actions = append(actions, "report", "takeover", "complete")
		}
	}
	if t.NeedsVerification && !slices.Contains(actions, "verify") {
		actions = append(actions, "verify")
	}
	return actions
}
