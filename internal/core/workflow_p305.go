package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

const (
	// P305MockVerificationMode marks local mock-ACP E2E verification per D158.
	P305MockVerificationMode = "mock_acp_local_only"
	// P305PendingRealACPStatus marks real ACP harness execution paths per D158 & V3-05.
	P305PendingRealACPStatus = "待实测"

	defaultWorkflowMaxDepth              = 3
	defaultWorkflowMaxSteps              = 16
	defaultWorkflowMaxTotalAttempts      = 16
	defaultWorkflowMaxConcurrentBranches = 4
	defaultWorkflowMaxReworkRounds       = 3

	p305WorkflowKeyPrefix = "p305:workflow:"
	p305WorkflowIndexKey  = "p305:workflow_index"
)

var (
	p305WorkflowSeq atomic.Uint64
	p305ReviewSeq   atomic.Uint64
	p305FaultSeq    atomic.Uint64
)

// p305LockPool serializes workflow state mutations per Engine DataDir without
// adding fields to Engine or leaking mutex entries.
type p305LockEntry struct {
	mu   sync.Mutex
	refs int
}

type p305LockPool struct {
	mu    sync.Mutex
	locks map[string]*p305LockEntry
}

var globalP305Locks = &p305LockPool{
	locks: make(map[string]*p305LockEntry),
}

func (p *p305LockPool) lock(key string) func() {
	norm := storage.PathCompareKey(key)
	p.mu.Lock()
	entry, ok := p.locks[norm]
	if !ok {
		entry = &p305LockEntry{}
		p.locks[norm] = entry
	}
	entry.refs++
	p.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		p.mu.Lock()
		entry.refs--
		if entry.refs <= 0 {
			delete(p.locks, norm)
		}
		p.mu.Unlock()
	}
}

// WorkflowStatus tracks the lifecycle of a multi-step orchestrated workflow (P3-05).
type WorkflowStatus string

const (
	WorkflowStatusActive    WorkflowStatus = "active"
	WorkflowStatusCompleted WorkflowStatus = "completed"
	WorkflowStatusCancelled WorkflowStatus = "cancelled"
	WorkflowStatusBlocked   WorkflowStatus = "blocked"
)

// WorkflowStepStatus tracks one step/branch inside a multi-step workflow.
type WorkflowStepStatus string

const (
	StepStatusPending           WorkflowStepStatus = "pending"
	StepStatusRunning           WorkflowStepStatus = "running"
	StepStatusAwaitingReview    WorkflowStepStatus = "awaiting_review"
	StepStatusReworkRequired    WorkflowStepStatus = "rework_required"
	StepStatusNeedsVerification WorkflowStepStatus = "needs_verification"
	StepStatusWaitingTakeover   WorkflowStepStatus = "waiting_takeover"
	StepStatusAccepted          WorkflowStepStatus = "accepted"
	StepStatusCompleted         WorkflowStepStatus = "completed"
	StepStatusCancelled         WorkflowStepStatus = "cancelled"
)

// StepReviewVerdict classifies the outcome of an independent review fork (D148).
type StepReviewVerdict string

const (
	ReviewVerdictPending          StepReviewVerdict = "pending"
	ReviewVerdictApproved         StepReviewVerdict = "approved"
	ReviewVerdictChangesRequested StepReviewVerdict = "changes_requested"
	ReviewVerdictStale            StepReviewVerdict = "stale"
)

// WorkflowBudget defines hard Core guardrails for multi-step delegation (P3-05 step 1).
type WorkflowBudget struct {
	MaxSteps              int `json:"max_steps"`
	MaxTotalAttempts      int `json:"max_total_attempts"`
	MaxConcurrentBranches int `json:"max_concurrent_branches"`
	MaxReworkRounds       int `json:"max_rework_rounds"`
}

// NormalizeWorkflowBudget clamps unset fields to safe P3-05 defaults while preserving
// explicit positive limits. Negative limits are rejected by ValidateWorkflowPlan.
func NormalizeWorkflowBudget(in WorkflowBudget) WorkflowBudget {
	out := in
	if out.MaxSteps == 0 {
		out.MaxSteps = defaultWorkflowMaxSteps
	}
	if out.MaxTotalAttempts == 0 {
		out.MaxTotalAttempts = defaultWorkflowMaxTotalAttempts
	}
	if out.MaxConcurrentBranches == 0 {
		out.MaxConcurrentBranches = defaultWorkflowMaxConcurrentBranches
	}
	if out.MaxReworkRounds == 0 {
		out.MaxReworkRounds = defaultWorkflowMaxReworkRounds
	}
	return out
}

// WorkflowStepSpec specifies one step/branch inside a WorkflowPlanRequest.
type WorkflowStepSpec struct {
	StepID                     string                            `json:"step_id"`
	Title                      string                            `json:"title"`
	Goal                       string                            `json:"goal,omitempty"`
	DependsOn                  []string                          `json:"depends_on,omitempty"`
	Depth                      int                               `json:"depth,omitempty"` // default 1 (direct child of parent)
	TaskID                     string                            `json:"task_id,omitempty"`
	WorkspaceID                string                            `json:"workspace_id,omitempty"`
	WorkspaceDir               string                            `json:"workspace_dir,omitempty"`
	WritableTargets            []string                          `json:"writable_targets,omitempty"`
	PreferIsolatedDirForNonGit bool                              `json:"prefer_isolated_dir_for_non_git,omitempty"`
	Harness                    model.HarnessKind                 `json:"harness,omitempty"`
	Model                      string                            `json:"model,omitempty"`
	Effort                     string                            `json:"effort,omitempty"`
	ModelConstraints           *model.ModelInvocationConstraints `json:"model_constraints,omitempty"`
	Constraints                []string                          `json:"constraints,omitempty"`
	AcceptanceCriteria         []string                          `json:"acceptance_criteria,omitempty"`
	RequireIndependentReview   bool                              `json:"require_independent_review,omitempty"`
	ReviewerHarness            model.HarnessKind                 `json:"reviewer_harness,omitempty"`
	ReviewerModel              string                            `json:"reviewer_model,omitempty"`
	AllowFork                  bool                              `json:"allow_fork,omitempty"`
}

// WorkflowPlanRequest asks Core to validate and persist a Dot-planned multi-step
// (or intentionally unsplit single-step per D10) workflow under Core guardrails.
type WorkflowPlanRequest struct {
	WorkflowID          string             `json:"workflow_id,omitempty"`
	Title               string             `json:"title"`
	ParentTaskID        string             `json:"parent_task_id,omitempty"`
	CreateParentTask    bool               `json:"create_parent_task,omitempty"`
	ParentSegmentID     string             `json:"parent_segment_id,omitempty"`
	AnchorMasterMsgID   string             `json:"anchor_master_msg_id,omitempty"`
	ShouldSplit         bool               `json:"should_split"`
	SplitDecisionReason string             `json:"split_decision_reason,omitempty"`
	AppliedAgreements   []string           `json:"applied_agreements,omitempty"`
	WorkspaceID         string             `json:"workspace_id,omitempty"`
	WorkspaceDir        string             `json:"workspace_dir,omitempty"`
	Constraints         []string           `json:"constraints,omitempty"`
	PublishAuthorized   bool               `json:"publish_authorized,omitempty"`
	MaxDepth            int                `json:"max_depth,omitempty"`
	Budget              WorkflowBudget     `json:"budget,omitempty"`
	Steps               []WorkflowStepSpec `json:"steps"`
}

// StepAttemptTrace preserves an ordered, human-inspectable history of every attempt
// (initial execution, rework, cross-harness takeover) on a single ManagedTask card.
type StepAttemptTrace struct {
	AttemptNo       int               `json:"attempt_no"`
	AttemptID       string            `json:"attempt_id"`
	Epoch           uint64            `json:"epoch"`
	SegmentID       string            `json:"segment_id"`
	BranchRef       string            `json:"branch_ref,omitempty"`
	Kind            string            `json:"kind"` // "initial" | "rework" | "cross_harness_takeover"
	Harness         model.HarnessKind `json:"harness,omitempty"`
	Model           string            `json:"model,omitempty"`
	WorkCopyLeaseID string            `json:"work_copy_lease_id,omitempty"`
	Reason          string            `json:"reason,omitempty"`
	CreatedAt       time.Time         `json:"created_at"`
}

// StepArtifactVersion binds a concrete, versioned artifact/commit snapshot to a step
// so independent review and acceptance strictly follow the actual artifact version (D148).
type StepArtifactVersion struct {
	Version         int                          `json:"version"`
	ArtifactID      string                       `json:"artifact_id,omitempty"`
	ArtifactRef     string                       `json:"artifact_ref,omitempty"`
	CommitSHA       string                       `json:"commit_sha,omitempty"`
	ContentDigest   string                       `json:"content_digest"`
	AttemptID       string                       `json:"attempt_id,omitempty"`
	SegmentID       string                       `json:"segment_id,omitempty"`
	Harness         model.HarnessKind            `json:"harness,omitempty"`
	Model           string                       `json:"model,omitempty"`
	ChangedFiles    []string                     `json:"changed_files,omitempty"`
	TestsPassed     bool                         `json:"tests_passed"`
	TestEvidence    []model.WorkCopyTestEvidence `json:"test_evidence,omitempty"`
	Summary         string                       `json:"summary,omitempty"`
	ResidualRisks   []string                     `json:"residual_risks,omitempty"`
	UnverifiedItems []string                     `json:"unverified_items,omitempty"`
	CreatedAt       time.Time                    `json:"created_at"`
}

// StepReviewRecord binds an independent review fork segment and its verdict to an
// exact (ArtifactVersion, CommitSHA, ContentDigest, AcceptanceVersion) tuple (D148).
type StepReviewRecord struct {
	ReviewID           string             `json:"review_id"`
	StepID             string             `json:"step_id"`
	TaskID             string             `json:"task_id"`
	ArtifactVersion    int                `json:"artifact_version"`
	ArtifactID         string             `json:"artifact_id,omitempty"`
	CommitSHA          string             `json:"commit_sha,omitempty"`
	ContentDigest      string             `json:"content_digest"`
	AcceptanceVersion  int                `json:"acceptance_version"`
	ReviewSegmentID    string             `json:"review_segment_id"`
	ReviewBranchRef    string             `json:"review_branch_ref,omitempty"`
	ReviewAttemptID    string             `json:"review_attempt_id,omitempty"`
	ReviewerHarness    model.HarnessKind  `json:"reviewer_harness,omitempty"`
	ReviewerModel      string             `json:"reviewer_model,omitempty"`
	VisibleDoroActions []model.ActionName `json:"visible_doro_actions,omitempty"`
	Verdict            StepReviewVerdict  `json:"verdict"`
	Summary            string             `json:"summary,omitempty"`
	Findings           []string           `json:"findings,omitempty"`
	ResidualRisks      []string           `json:"residual_risks,omitempty"`
	ChecksVerified     []string           `json:"checks_verified,omitempty"`
	UnverifiedItems    []string           `json:"unverified_items,omitempty"`
	HandoffRef         string             `json:"handoff_ref,omitempty"`
	Invalidated        bool               `json:"invalidated,omitempty"`
	InvalidatedReason  string             `json:"invalidated_reason,omitempty"`
	InvalidatedAt      time.Time          `json:"invalidated_at,omitempty"`
	CreatedAt          time.Time          `json:"created_at"`
	CompletedAt        time.Time          `json:"completed_at,omitempty"`
}

// MasterStepTakeoverEvent records a mid-task master takeover, prompt injection, or
// handback on a workflow step's fork segment.
type MasterStepTakeoverEvent struct {
	Action         string    `json:"action"` // "takeover" | "prompt" | "release"
	SegmentID      string    `json:"segment_id"`
	ControlVersion int64     `json:"control_version,omitempty"`
	MessageID      string    `json:"message_id,omitempty"`
	Note           string    `json:"note,omitempty"`
	Timestamp      time.Time `json:"timestamp"`
}

// WorkflowDelegationEdge records a dynamic child-delegation dependency edge for cycle/depth checks.
type WorkflowDelegationEdge struct {
	FromStepID string    `json:"from_step_id"`
	ToStepID   string    `json:"to_step_id"`
	Depth      int       `json:"depth"`
	RecordedAt time.Time `json:"recorded_at"`
}

// WorkflowFaultEvent preserves an explicit fault-injection & recovery replay log (V3-05).
type WorkflowFaultEvent struct {
	EventID    string    `json:"event_id"`
	StepID     string    `json:"step_id,omitempty"`
	TaskID     string    `json:"task_id,omitempty"`
	Kind       string    `json:"kind"` // "review_rejected" | "harness_disconnect" | "unknown_external_write" | "write_verified" | "cross_harness_takeover" | "master_takeover" | "workflow_cancelled"
	Simulated  bool      `json:"simulated"`
	Detail     string    `json:"detail"`
	AttemptID  string    `json:"attempt_id,omitempty"`
	SegmentID  string    `json:"segment_id,omitempty"`
	OccurredAt time.Time `json:"occurred_at"`
}

// WorkflowStepState is the durable authoritative state for one step/branch in a workflow.
type WorkflowStepState struct {
	StepID                     string                            `json:"step_id"`
	Title                      string                            `json:"title"`
	Goal                       string                            `json:"goal,omitempty"`
	DependsOn                  []string                          `json:"depends_on,omitempty"`
	Depth                      int                               `json:"depth"`
	TaskID                     string                            `json:"task_id,omitempty"`
	WorkspaceID                string                            `json:"workspace_id,omitempty"`
	WorkspaceDir               string                            `json:"workspace_dir,omitempty"`
	WritableTargets            []string                          `json:"writable_targets,omitempty"`
	PreferIsolatedDirForNonGit bool                              `json:"prefer_isolated_dir_for_non_git,omitempty"`
	Harness                    model.HarnessKind                 `json:"harness,omitempty"`
	Model                      string                            `json:"model,omitempty"`
	Effort                     string                            `json:"effort,omitempty"`
	ModelConstraints           *model.ModelInvocationConstraints `json:"model_constraints,omitempty"`
	Constraints                []string                          `json:"constraints,omitempty"`
	AcceptanceCriteria         []string                          `json:"acceptance_criteria,omitempty"`
	AcceptanceVersion          int                               `json:"acceptance_version"`
	RequireIndependentReview   bool                              `json:"require_independent_review"`
	ReviewerHarness            model.HarnessKind                 `json:"reviewer_harness,omitempty"`
	ReviewerModel              string                            `json:"reviewer_model,omitempty"`
	AllowFork                  bool                              `json:"allow_fork,omitempty"`

	Status                 WorkflowStepStatus        `json:"status"`
	ExecutionCount         int                       `json:"execution_count"`
	ActiveAttemptID        string                    `json:"active_attempt_id,omitempty"`
	ActiveEpoch            uint64                    `json:"active_epoch,omitempty"`
	ActiveSegmentID        string                    `json:"active_segment_id,omitempty"`
	ActiveBranchRef        string                    `json:"active_branch_ref,omitempty"`
	WorkCopyLeaseID        string                    `json:"work_copy_lease_id,omitempty"`
	WorkCopyPath           string                    `json:"work_copy_path,omitempty"`
	CurrentArtifactVersion int                       `json:"current_artifact_version,omitempty"`
	Artifacts              []StepArtifactVersion     `json:"artifacts,omitempty"`
	Reviews                []StepReviewRecord        `json:"reviews,omitempty"`
	ReworkCount            int                       `json:"rework_count,omitempty"`
	Accepted               bool                      `json:"accepted,omitempty"`
	AcceptedVersion        int                       `json:"accepted_version,omitempty"`
	AcceptedReviewID       string                    `json:"accepted_review_id,omitempty"`
	AcceptedAt             time.Time                 `json:"accepted_at,omitempty"`
	PublishAuthorized      bool                      `json:"publish_authorized,omitempty"`
	PublishAuthorizedBy    string                    `json:"publish_authorized_by,omitempty"`
	MergedToMain           bool                      `json:"merged_to_main,omitempty"`
	MergeReceipt           *DelegationMergeReceipt   `json:"merge_receipt,omitempty"`
	MergedResidualRisks    []string                  `json:"merged_residual_risks,omitempty"`
	MasterTakenOver        bool                      `json:"master_taken_over,omitempty"`
	MasterTakeoverHistory  []MasterStepTakeoverEvent `json:"master_takeover_history,omitempty"`
	AttemptHistory         []StepAttemptTrace        `json:"attempt_history,omitempty"`
	FailureReason          string                    `json:"failure_reason,omitempty"`
	WaitingReason          string                    `json:"waiting_reason,omitempty"`
	CompletedAt            time.Time                 `json:"completed_at,omitempty"`
	CancelledAt            time.Time                 `json:"cancelled_at,omitempty"`
}

// WorkflowCancelOutcome records the scoped cancellation impact, explicitly distinguishing
// preserved completed branches, cancelled active branches, skipped pending branches, and
// branches whose verified completion beat the cancel race (P3-05, plan/p3-local-tasks/README.md).
type WorkflowCancelOutcome struct {
	WorkflowID                string    `json:"workflow_id"`
	Reason                    string    `json:"reason"`
	PreserveCompletedBranches bool      `json:"preserve_completed_branches"`
	PreservedCompletedSteps   []string  `json:"preserved_completed_steps,omitempty"`
	CompletedBeforeCancel     []string  `json:"completed_before_cancel,omitempty"`
	CancelledActiveSteps      []string  `json:"cancelled_active_steps,omitempty"`
	SkippedPendingSteps       []string  `json:"skipped_pending_steps,omitempty"`
	ParentTaskCancelled       bool      `json:"parent_task_cancelled,omitempty"`
	CancelledAt               time.Time `json:"cancelled_at"`
}

// WorkflowPlan is the durable multi-step orchestration state persisted in Core storage.
type WorkflowPlan struct {
	WorkflowID          string                   `json:"workflow_id"`
	Title               string                   `json:"title"`
	ParentTaskID        string                   `json:"parent_task_id,omitempty"`
	ParentSegmentID     string                   `json:"parent_segment_id"`
	AnchorMasterMsgID   string                   `json:"anchor_master_msg_id,omitempty"`
	AnchorMasterText    string                   `json:"anchor_master_text,omitempty"`
	ShouldSplit         bool                     `json:"should_split"`
	SplitDecisionReason string                   `json:"split_decision_reason,omitempty"`
	AppliedAgreements   []string                 `json:"applied_agreements,omitempty"`
	WorkspaceID         string                   `json:"workspace_id,omitempty"`
	WorkspaceDir        string                   `json:"workspace_dir,omitempty"`
	Constraints         []string                 `json:"constraints,omitempty"`
	PublishAuthorized   bool                     `json:"publish_authorized,omitempty"`
	MaxDepth            int                      `json:"max_depth"`
	Budget              WorkflowBudget           `json:"budget"`
	AttemptsUsed        int                      `json:"attempts_used"`
	ReworksUsed         int                      `json:"reworks_used"`
	Status              WorkflowStatus           `json:"status"`
	CancelOutcome       *WorkflowCancelOutcome   `json:"cancel_outcome,omitempty"`
	Steps               []*WorkflowStepState     `json:"steps"`
	SubDelegationEdges  []WorkflowDelegationEdge `json:"sub_delegation_edges,omitempty"`
	FaultReplayLog      []WorkflowFaultEvent     `json:"fault_replay_log,omitempty"`
	CreatedAt           time.Time                `json:"created_at"`
	UpdatedAt           time.Time                `json:"updated_at"`
}

// P305PendingRealPath explicitly records real ACP / device paths that remain 待实测 per D158 & V3-05.
type P305PendingRealPath struct {
	PathID      string `json:"path_id"`
	Description string `json:"description"`
	Status      string `json:"status"` // "待实测"
}

// P305BoundaryReport separates mock-ACP automated verification & simulated fault injection
// from real ACP harness execution per D158 and V3-05.
type P305BoundaryReport struct {
	VerificationMode        string                `json:"verification_mode"`
	MockACPVerified         bool                  `json:"mock_acp_verified"`
	SimulatedFaultsIsolated bool                  `json:"simulated_faults_isolated"`
	SimulatedFaultKinds     []string              `json:"simulated_fault_kinds,omitempty"`
	RealACPExecutionPaths   []P305PendingRealPath `json:"real_acp_execution_paths"`
	Note                    string                `json:"note"`
}

// DispatchWorkflowStepRequest dispatches a ready step as a delegated task fork (with
// optional P3-04 isolated working copy).
type DispatchWorkflowStepRequest struct {
	WorkflowID                 string            `json:"workflow_id"`
	StepID                     string            `json:"step_id"`
	UseIsolatedWorkCopy        bool              `json:"use_isolated_work_copy,omitempty"`
	DirectInPlace              bool              `json:"direct_in_place,omitempty"`
	PreferIsolatedDirForNonGit bool              `json:"prefer_isolated_dir_for_non_git,omitempty"`
	Harness                    model.HarnessKind `json:"harness,omitempty"`
	Model                      string            `json:"model,omitempty"`
	Effort                     string            `json:"effort,omitempty"`
	ExplicitMasterGrant        bool              `json:"explicit_master_grant,omitempty"`
}

// WorkflowStepDispatchResult returns the updated step state alongside its P3-01/P3-04 registrations.
type WorkflowStepDispatchResult struct {
	Step       WorkflowStepState      `json:"step"`
	Delegation TaskDelegationResult   `json:"delegation"`
	WorkCopy   *PrepareWorkCopyResult `json:"work_copy,omitempty"`
}

// SubmitStepArtifactRequest binds a new artifact/commit version to a workflow step and
// automatically invalidates any prior review approvals (D148).
type SubmitStepArtifactRequest struct {
	WorkflowID         string                       `json:"workflow_id"`
	StepID             string                       `json:"step_id"`
	AttemptID          string                       `json:"attempt_id,omitempty"`
	CommitSHA          string                       `json:"commit_sha,omitempty"`
	ArtifactRef        string                       `json:"artifact_ref,omitempty"`
	Summary            string                       `json:"summary"`
	ChangedFiles       []string                     `json:"changed_files,omitempty"`
	TestsPassed        bool                         `json:"tests_passed"`
	TestEvidence       []model.WorkCopyTestEvidence `json:"test_evidence,omitempty"`
	ResidualRisks      []string                     `json:"residual_risks,omitempty"`
	UnverifiedItems    []string                     `json:"unverified_items,omitempty"`
	ExtraArtifactPaths []string                     `json:"extra_artifact_paths,omitempty"`
	SkipWorkCopySubmit bool                         `json:"skip_work_copy_submit,omitempty"`
}

// UpdateStepAcceptanceRequest updates a step's acceptance criteria (e.g. master adds a
// new requirement from Kanban/CLI), preserving prior artifacts while invalidating old approvals (D148).
type UpdateStepAcceptanceRequest struct {
	WorkflowID         string   `json:"workflow_id"`
	StepID             string   `json:"step_id"`
	AcceptanceCriteria []string `json:"acceptance_criteria"`
	Reason             string   `json:"reason,omitempty"`
}

// StartIndependentReviewRequest launches a fresh, read-only independent review fork segment
// bound strictly to the step's current artifact/commit version (D148).
type StartIndependentReviewRequest struct {
	WorkflowID          string            `json:"workflow_id"`
	StepID              string            `json:"step_id"`
	ReviewerHarness     model.HarnessKind `json:"reviewer_harness,omitempty"`
	ReviewerModel       string            `json:"reviewer_model,omitempty"`
	ReviewerEffort      string            `json:"reviewer_effort,omitempty"`
	ExplicitMasterGrant bool              `json:"explicit_master_grant,omitempty"`
	ReviewInstructions  string            `json:"review_instructions,omitempty"`
}

// StepReviewStartResult returns the newly forked independent review segment & record.
type StepReviewStartResult struct {
	Review             StepReviewRecord     `json:"review"`
	Segment            model.SegmentNode    `json:"segment"`
	Branch             model.BranchRefState `json:"branch"`
	Grant              *SegmentAttemptGrant `json:"-"`
	VisibleDoroActions []model.ActionName   `json:"visible_doro_actions"`
	ReviewBrief        string               `json:"review_brief"`
}

// SubmitReviewVerdictRequest records an independent reviewer's verdict (approved or
// changes_requested) and seals the review fork segment with structured findings & risks.
type SubmitReviewVerdictRequest struct {
	WorkflowID      string            `json:"workflow_id"`
	StepID          string            `json:"step_id"`
	ReviewID        string            `json:"review_id"`
	Verdict         StepReviewVerdict `json:"verdict"` // "approved" | "changes_requested"
	Summary         string            `json:"summary"`
	Findings        []string          `json:"findings,omitempty"`
	ResidualRisks   []string          `json:"residual_risks,omitempty"`
	ChecksVerified  []string          `json:"checks_verified,omitempty"`
	UnverifiedItems []string          `json:"unverified_items,omitempty"`
	ForceCheckpoint bool              `json:"force_checkpoint,omitempty"`
}

// StartStepReworkRequest begins a rework attempt on the SAME ManagedTask card after
// review rejection or requirement change, invalidating prior approvals (D148).
type StartStepReworkRequest struct {
	WorkflowID                 string            `json:"workflow_id"`
	StepID                     string            `json:"step_id"`
	ReviewID                   string            `json:"review_id,omitempty"`
	ReworkInstructions         string            `json:"rework_instructions,omitempty"`
	Harness                    model.HarnessKind `json:"harness,omitempty"`
	Model                      string            `json:"model,omitempty"`
	UseIsolatedWorkCopy        bool              `json:"use_isolated_work_copy,omitempty"`
	PreferIsolatedDirForNonGit bool              `json:"prefer_isolated_dir_for_non_git,omitempty"`
	ExplicitMasterGrant        bool              `json:"explicit_master_grant,omitempty"`
}

// AcceptStepRequest validates that ONLY the current artifact version with a valid,
// non-invalidated review approval can pass acceptance, then merges ONLY the sealed
// handoff summary + residual risks + source segment ref into main (D145, D148).
type AcceptStepRequest struct {
	WorkflowID              string   `json:"workflow_id"`
	StepID                  string   `json:"step_id"`
	ExpectedArtifactVersion int      `json:"expected_artifact_version,omitempty"`
	ReviewID                string   `json:"review_id,omitempty"`
	TargetRef               string   `json:"target_ref,omitempty"`
	AuthorizePublish        bool     `json:"authorize_publish,omitempty"`
	SummaryOverride         string   `json:"summary_override,omitempty"`
	ExtraResidualRisks      []string `json:"extra_residual_risks,omitempty"`
	ForceCheckpoint         bool     `json:"force_checkpoint,omitempty"`
	ForceRotate             bool     `json:"force_rotate,omitempty"`
}

// WorkflowStepAcceptResult returns the accepted step, updated single task card, and
// bounded mainline merge receipt.
type WorkflowStepAcceptResult struct {
	Step              WorkflowStepState      `json:"step"`
	Task              model.ManagedTask      `json:"task"`
	AcceptedArtifact  StepArtifactVersion    `json:"accepted_artifact"`
	AcceptedReview    *StepReviewRecord      `json:"accepted_review,omitempty"`
	MergeReceipt      DelegationMergeReceipt `json:"merge_receipt"`
	PublishAuthorized bool                   `json:"publish_authorized"`
	WorkflowStatus    WorkflowStatus         `json:"workflow_status"`
}

// StepDisconnectRequest simulates or records a mid-flight harness disconnect, quota
// failure, or unknown external write on a running step (P3-05 step 3, V3-05).
type StepDisconnectRequest struct {
	WorkflowID            string                   `json:"workflow_id"`
	StepID                string                   `json:"step_id"`
	ErrorText             string                   `json:"error_text"`
	Dispatched            bool                     `json:"dispatched,omitempty"`
	MarkWorkCopyLost      bool                     `json:"mark_work_copy_lost,omitempty"`
	UnknownExternalWrite  *model.PendingExternalOp `json:"unknown_external_write,omitempty"`
	SimulatedFault        bool                     `json:"simulated_fault,omitempty"`
}

// StepDisconnectResult captures the core-checkpoint seal and verification gates activated on disconnect.
type StepDisconnectResult struct {
	Step              WorkflowStepState        `json:"step"`
	Task              model.ManagedTask        `json:"task"`
	RetryResponse     model.TaskRetryResponse  `json:"retry_response"`
	SealedSegmentID   string                   `json:"sealed_segment_id,omitempty"`
	HandoffRef        string                   `json:"handoff_ref,omitempty"`
	HandoffSource     string                   `json:"handoff_source,omitempty"`
	NeedsVerification bool                     `json:"needs_verification"`
	PendingOp         *model.PendingExternalOp `json:"pending_op,omitempty"`
	WorkCopyLease     *model.WorkCopyLease     `json:"work_copy_lease,omitempty"`
}

// StepWriteSceneVerifyRequest verifies actual local working copy state and/or unknown
// external write truth BEFORE cross-harness takeover or replay (P3-05 step 3, V3-05).
type StepWriteSceneVerifyRequest struct {
	WorkflowID              string                             `json:"workflow_id"`
	StepID                  string                             `json:"step_id"`
	VerifyWorkCopy          bool                               `json:"verify_work_copy,omitempty"`
	WorkCopyResolution      string                             `json:"work_copy_resolution,omitempty"`
	ExternalOpVerify        *model.TaskExternalOpVerifyRequest `json:"external_op_verify,omitempty"`
	ProcessAliveChecker     func(int) bool                     `json:"-"`
	MarkLocalProcessStopped bool                               `json:"mark_local_process_stopped,omitempty"`
}

// StepWriteSceneVerifyResult reports whether the write scene is fully verified and ready for takeover.
type StepWriteSceneVerifyResult struct {
	Step             WorkflowStepState                   `json:"step"`
	Task             model.ManagedTask                   `json:"task"`
	Verified         bool                                `json:"verified"`
	StillBlocked     bool                                `json:"still_blocked"`
	BlockingReasons  []string                            `json:"blocking_reasons,omitempty"`
	WorkCopyReport   *model.WorkCopyVerificationReport   `json:"work_copy_report,omitempty"`
	ExternalOpResult *model.TaskExternalOpVerifyResponse `json:"external_op_result,omitempty"`
}

// StepCrossHarnessTakeoverRequest asks Dot to select an authorized (harness, model) combo
// obeying P2-08 hard policy and fork a new segment & attempt on the same TaskID without
// changing main's model selection (P3-05 step 3, V3-05).
type StepCrossHarnessTakeoverRequest struct {
	WorkflowID                 string                    `json:"workflow_id"`
	StepID                     string                    `json:"step_id"`
	Takeover                   model.TaskTakeoverRequest `json:"takeover"`
	PrepareFreshWorkCopy       bool                      `json:"prepare_fresh_work_copy,omitempty"`
	PreferIsolatedDirForNonGit bool                      `json:"prefer_isolated_dir_for_non_git,omitempty"`
}

// StepCrossHarnessTakeoverResult returns the cross-harness takeover outcome and proves
// main's harness/model selection remained untouched.
type StepCrossHarnessTakeoverResult struct {
	Step               WorkflowStepState          `json:"step"`
	Takeover           model.TaskTakeoverResponse `json:"takeover"`
	WorkCopy           *PrepareWorkCopyResult     `json:"work_copy,omitempty"`
	MainHarnessBefore  model.HarnessKind          `json:"main_harness_before"`
	MainModelBefore    string                     `json:"main_model_before"`
	MainHarnessAfter   model.HarnessKind          `json:"main_harness_after"`
	MainModelAfter     string                     `json:"main_model_after"`
	MainModelUnchanged bool                       `json:"main_model_unchanged"`
}

// MasterStepTakeoverRequest lets master directly take over a step's active fork segment.
type MasterStepTakeoverRequest struct {
	WorkflowID      string `json:"workflow_id"`
	StepID          string `json:"step_id"`
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

// MasterStepPromptRequest lets master inject a verbatim SpeakerMaster message into the
// taken-over fork segment.
type MasterStepPromptRequest struct {
	WorkflowID      string `json:"workflow_id"`
	StepID          string `json:"step_id"`
	Text            string `json:"text"`
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
}

// MasterStepReleaseRequest releases the taken-over fork segment back to Dot, syncing
// master's updated requirements and invalidating stale approvals (D148).
type MasterStepReleaseRequest struct {
	WorkflowID      string `json:"workflow_id"`
	StepID          string `json:"step_id"`
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
	TaskNote        string `json:"task_note,omitempty"`
	Controller      string `json:"controller,omitempty"`
}

// WorkflowCancelRequest cancels a parent workflow with configurable preservation of
// already-completed branches (P3-05 step 1, V3-05).
type WorkflowCancelRequest struct {
	WorkflowID                string `json:"workflow_id"`
	Reason                    string `json:"reason,omitempty"`
	PreserveCompletedBranches *bool  `json:"preserve_completed_branches,omitempty"` // default true
}

// WorkflowStepInspection provides authoritative Core trace facts for one workflow step.
type WorkflowStepInspection struct {
	Step          WorkflowStepState   `json:"step"`
	Task          *model.ManagedTask  `json:"task,omitempty"`
	Attempts      []model.TaskAttempt `json:"attempts,omitempty"`
	ActiveSegment *model.SegmentNode  `json:"active_segment,omitempty"`
}

// WorkflowInspectionReport summarizes full end-to-end traceability and D158 boundaries.
type WorkflowInspectionReport struct {
	Plan        WorkflowPlan             `json:"plan"`
	ParentTask  *model.ManagedTask       `json:"parent_task,omitempty"`
	Steps       []WorkflowStepInspection `json:"steps"`
	MainHarness model.HarnessKind        `json:"main_harness"`
	MainModel   string                   `json:"main_model"`
	Boundary    P305BoundaryReport       `json:"boundary"`
}

// --- Guardrails & Plan Management (P3-05 step 1) ---

// ValidateWorkflowPlan enforces Core's static multi-step delegation guardrails:
//   - Non-empty, unique step IDs and valid step metadata,
//   - Acyclic dependency DAG (detects self-loops, unknown deps, and multi-hop cycles with path),
//   - Max delegation depth enforcement,
//   - Budget caps (MaxSteps, MaxTotalAttempts, MaxConcurrentBranches, MaxReworkRounds).
func (e *Engine) ValidateWorkflowPlan(req WorkflowPlanRequest) *ActionExecError {
	if len(req.Steps) == 0 {
		return &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_workflow_plan",
			Message: "workflow plan requires at least one step",
		}
	}
	if req.MaxDepth < 0 {
		return &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_workflow_plan",
			Message: "max_depth must be >= 0",
		}
	}
	if req.Budget.MaxSteps < 0 || req.Budget.MaxTotalAttempts < 0 || req.Budget.MaxConcurrentBranches < 0 || req.Budget.MaxReworkRounds < 0 {
		return &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_workflow_plan",
			Message: "workflow budget limits must be >= 0",
		}
	}

	maxDepth := req.MaxDepth
	if maxDepth == 0 {
		maxDepth = defaultWorkflowMaxDepth
	}
	budget := NormalizeWorkflowBudget(req.Budget)

	if len(req.Steps) > budget.MaxSteps {
		return &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "budget_exceeded",
			Message: fmt.Sprintf("workflow has %d steps, exceeding max_steps budget %d", len(req.Steps), budget.MaxSteps),
		}
	}
	if len(req.Steps) > budget.MaxTotalAttempts {
		return &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "budget_exceeded",
			Message: fmt.Sprintf("workflow requires at least %d initial attempts, exceeding max_total_attempts budget %d", len(req.Steps), budget.MaxTotalAttempts),
		}
	}

	stepMap := make(map[string]WorkflowStepSpec, len(req.Steps))
	adj := make(map[string][]string, len(req.Steps))
	for i, s := range req.Steps {
		sid := strings.TrimSpace(s.StepID)
		if sid == "" {
			return &ActionExecError{
				Status:  http.StatusBadRequest,
				Code:    "invalid_workflow_plan",
				Message: fmt.Sprintf("step[%d] requires non-empty step_id", i),
			}
		}
		if _, dup := stepMap[sid]; dup {
			return &ActionExecError{
				Status:  http.StatusBadRequest,
				Code:    "duplicate_step_id",
				Message: fmt.Sprintf("duplicate step_id %q in workflow plan", sid),
			}
		}
		if strings.TrimSpace(firstNonEmptyString(s.Title, s.Goal)) == "" {
			return &ActionExecError{
				Status:  http.StatusBadRequest,
				Code:    "invalid_workflow_plan",
				Message: fmt.Sprintf("step %q requires title or goal", sid),
			}
		}
		depth := s.Depth
		if depth <= 0 {
			depth = 1
		}
		if depth > maxDepth {
			return &ActionExecError{
				Status:  http.StatusBadRequest,
				Code:    "delegation_depth_exceeded",
				Message: fmt.Sprintf("step %q depth %d exceeds max_depth %d", sid, depth, maxDepth),
			}
		}
		stepMap[sid] = s
	}

	for _, s := range req.Steps {
		sid := strings.TrimSpace(s.StepID)
		for _, depRaw := range s.DependsOn {
			dep := strings.TrimSpace(depRaw)
			if dep == "" {
				continue
			}
			if dep == sid {
				return &ActionExecError{
					Status:  http.StatusBadRequest,
					Code:    "cycle_detected",
					Message: fmt.Sprintf("dependency cycle detected: %s -> %s", sid, sid),
				}
			}
			if _, exists := stepMap[dep]; !exists {
				return &ActionExecError{
					Status:  http.StatusBadRequest,
					Code:    "unknown_dependency",
					Message: fmt.Sprintf("step %q depends on unknown step %q", sid, dep),
				}
			}
			adj[sid] = append(adj[sid], dep)
		}
	}

	if cycle := detectDAGCycle(adj); len(cycle) > 0 {
		return &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "cycle_detected",
			Message: fmt.Sprintf("dependency cycle detected: %s", strings.Join(cycle, " -> ")),
		}
	}

	return nil
}

// CreateWorkflowPlan validates and durably persists a multi-step (or single-step) workflow
// plan under Core guardrails (acyclic DAG, max depth, budget, scoped cancellation).
func (e *Engine) CreateWorkflowPlan(
	ctx context.Context,
	caller model.CallerIdentity,
	req WorkflowPlanRequest,
) (WorkflowPlan, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return WorkflowPlan{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	if execErr := e.ValidateWorkflowPlan(req); execErr != nil {
		return WorkflowPlan{}, execErr
	}

	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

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
		return WorkflowPlan{}, translateStorageError(err)
	}
	if parentNode.Role == model.SegmentRoleDream || parentBr.ReadOnly {
		return WorkflowPlan{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "dream_readonly",
			Message: "cannot create workflow from read-only dream segment",
		}
	}

	anchorID, anchorText, _ := e.resolveMasterAnchorMessage(parentNode, req.AnchorMasterMsgID)
	now := e.now().UTC()

	wfID := strings.TrimSpace(req.WorkflowID)
	if wfID == "" {
		wfID = fmt.Sprintf("wf-%06d", p305WorkflowSeq.Add(1))
	}
	if existing, ok, gErr := e.loadWorkflowLocked(wfID); gErr == nil && ok && existing.WorkflowID != "" {
		return WorkflowPlan{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "workflow_exists",
			Message: fmt.Sprintf("workflow %q already exists", wfID),
		}
	}

	maxDepth := req.MaxDepth
	if maxDepth == 0 {
		maxDepth = defaultWorkflowMaxDepth
	}
	budget := NormalizeWorkflowBudget(req.Budget)

	parentTaskID := strings.TrimSpace(req.ParentTaskID)
	if parentTaskID == "" && req.CreateParentTask {
		title := strings.TrimSpace(firstNonEmptyString(req.Title, "Workflow "+wfID))
		parentTask := model.ManagedTask{
			Kind:              model.TaskKindInternalFork,
			Workspace:         firstNonEmptyString(strings.TrimSpace(req.WorkspaceID), parentNode.WorkspaceID),
			BranchRef:         parentNode.Ref,
			SegmentID:         parentNode.SegmentID,
			WorktreePath:      firstNonEmptyString(strings.TrimSpace(req.WorkspaceDir), parentNode.WorkspaceDir),
			AnchorMasterMsgID: anchorID,
			Title:             title,
			Status:            "in_progress",
			UpdatedBy:         caller.SourceLabel(),
			Version:           1,
			CreatedAt:         now,
			UpdatedAt:         now,
		}
		parentTask.AvailableActions = model.ComputeTaskAvailableActions(parentTask)
		created, cErr := e.store.CreateTask(parentTask)
		if cErr != nil {
			return WorkflowPlan{}, translateStorageError(cErr)
		}
		parentTaskID = created.ID
		e.syncTaskCache(created)
		e.broadcastTaskChanged(created)
	}

	steps := make([]*WorkflowStepState, 0, len(req.Steps))
	for _, spec := range req.Steps {
		depth := spec.Depth
		if depth <= 0 {
			depth = 1
		}
		var mcCopy *model.ModelInvocationConstraints
		if spec.ModelConstraints != nil {
			cp := *spec.ModelConstraints
			mcCopy = &cp
		}
		constraints := mergeUniqueStrings(req.Constraints, spec.Constraints)
		steps = append(steps, &WorkflowStepState{
			StepID:                     strings.TrimSpace(spec.StepID),
			Title:                      strings.TrimSpace(firstNonEmptyString(spec.Title, spec.Goal)),
			Goal:                       strings.TrimSpace(firstNonEmptyString(spec.Goal, spec.Title)),
			DependsOn:                  cleanStringSlice(spec.DependsOn),
			Depth:                      depth,
			TaskID:                     strings.TrimSpace(spec.TaskID),
			WorkspaceID:                firstNonEmptyString(strings.TrimSpace(spec.WorkspaceID), strings.TrimSpace(req.WorkspaceID), parentNode.WorkspaceID),
			WorkspaceDir:               firstNonEmptyString(strings.TrimSpace(spec.WorkspaceDir), strings.TrimSpace(req.WorkspaceDir), parentNode.WorkspaceDir),
			WritableTargets:            cleanStringSlice(spec.WritableTargets),
			PreferIsolatedDirForNonGit: spec.PreferIsolatedDirForNonGit,
			Harness:                    spec.Harness,
			Model:                      strings.TrimSpace(spec.Model),
			Effort:                     strings.TrimSpace(spec.Effort),
			ModelConstraints:           mcCopy,
			Constraints:                constraints,
			AcceptanceCriteria:         cleanStringSlice(spec.AcceptanceCriteria),
			AcceptanceVersion:          1,
			RequireIndependentReview:   spec.RequireIndependentReview,
			ReviewerHarness:            spec.ReviewerHarness,
			ReviewerModel:              strings.TrimSpace(spec.ReviewerModel),
			AllowFork:                  spec.AllowFork,
			Status:                     StepStatusPending,
		})
	}

	plan := WorkflowPlan{
		WorkflowID:          wfID,
		Title:               strings.TrimSpace(firstNonEmptyString(req.Title, wfID)),
		ParentTaskID:        parentTaskID,
		ParentSegmentID:     parentNode.SegmentID,
		AnchorMasterMsgID:   anchorID,
		AnchorMasterText:    anchorText,
		ShouldSplit:         req.ShouldSplit || len(steps) > 1,
		SplitDecisionReason: strings.TrimSpace(req.SplitDecisionReason),
		AppliedAgreements:   cleanStringSlice(req.AppliedAgreements),
		WorkspaceID:         firstNonEmptyString(strings.TrimSpace(req.WorkspaceID), parentNode.WorkspaceID),
		WorkspaceDir:        firstNonEmptyString(strings.TrimSpace(req.WorkspaceDir), parentNode.WorkspaceDir),
		Constraints:         cleanStringSlice(req.Constraints),
		PublishAuthorized:   req.PublishAuthorized,
		MaxDepth:            maxDepth,
		Budget:              budget,
		Status:              WorkflowStatusActive,
		Steps:               steps,
		CreatedAt:           now,
		UpdatedAt:           now,
	}

	if err := e.saveWorkflowLocked(plan); err != nil {
		return WorkflowPlan{}, translateStorageError(err)
	}
	return cloneWorkflowPlan(plan), nil
}

// ValidateChildDelegation enforces Core's dynamic guardrails when a running child step
// requests further sub-delegation (parent-not-cancelled, acyclic wait/delegation graph,
// max delegation depth, and remaining attempt/step budget).
func (e *Engine) ValidateChildDelegation(
	workflowID string,
	fromStepID string,
	targetStepID string,
	childDepth int,
) *ActionExecError {
	if err := e.ensureRunning(); err != nil {
		return &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(workflowID)
	if err != nil {
		return translateStorageError(err)
	}
	if !ok {
		return &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", workflowID)}
	}
	if wf.Status == WorkflowStatusCancelled {
		return &ActionExecError{Status: http.StatusConflict, Code: "workflow_cancelled", Message: fmt.Sprintf("workflow %q is cancelled; child delegation blocked", wf.WorkflowID)}
	}

	from := strings.TrimSpace(fromStepID)
	to := strings.TrimSpace(targetStepID)
	if from == "" || to == "" {
		return &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "from_step_id and target_step_id are required"}
	}
	fromStep := findWorkflowStep(&wf, from)
	if fromStep == nil {
		return &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("source step %q not found in workflow %q", from, wf.WorkflowID)}
	}
	if fromStep.Status == StepStatusCancelled {
		return &ActionExecError{Status: http.StatusConflict, Code: "step_cancelled", Message: fmt.Sprintf("source step %q is cancelled", from)}
	}

	effDepth := childDepth
	if effDepth <= 0 {
		effDepth = fromStep.Depth + 1
	}
	if effDepth > wf.MaxDepth {
		return &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "delegation_depth_exceeded",
			Message: fmt.Sprintf("child delegation %s -> %s at depth %d exceeds max_depth %d", from, to, effDepth, wf.MaxDepth),
		}
	}

	if wf.AttemptsUsed >= wf.Budget.MaxTotalAttempts {
		return &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "budget_exceeded",
			Message: fmt.Sprintf("workflow %q exhausted max_total_attempts budget (%d/%d)", wf.WorkflowID, wf.AttemptsUsed, wf.Budget.MaxTotalAttempts),
		}
	}
	if findWorkflowStep(&wf, to) == nil && len(wf.Steps) >= wf.Budget.MaxSteps {
		return &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "budget_exceeded",
			Message: fmt.Sprintf("workflow %q exhausted max_steps budget (%d/%d)", wf.WorkflowID, len(wf.Steps), wf.Budget.MaxSteps),
		}
	}

	// Build combined directed graph (static DependsOn + recorded SubDelegationEdges + proposed edge)
	// and verify the new edge creates NO cycle.
	adj := make(map[string][]string, len(wf.Steps)+2)
	for _, s := range wf.Steps {
		for _, dep := range s.DependsOn {
			adj[s.StepID] = append(adj[s.StepID], dep)
		}
	}
	for _, edge := range wf.SubDelegationEdges {
		adj[edge.FromStepID] = append(adj[edge.FromStepID], edge.ToStepID)
	}
	adj[from] = append(adj[from], to)
	if cycle := detectDAGCycle(adj); len(cycle) > 0 {
		return &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "cycle_detected",
			Message: fmt.Sprintf("sub-delegation cycle detected: %s", strings.Join(cycle, " -> ")),
		}
	}

	wf.SubDelegationEdges = append(wf.SubDelegationEdges, WorkflowDelegationEdge{
		FromStepID: from,
		ToStepID:   to,
		Depth:      effDepth,
		RecordedAt: e.now().UTC(),
	})
	wf.UpdatedAt = e.now().UTC()
	if err := e.saveWorkflowLocked(wf); err != nil {
		return translateStorageError(err)
	}
	return nil
}

// ReadyWorkflowSteps returns step IDs currently eligible to dispatch (status pending,
// all dependencies completed, parent workflow active, within MaxConcurrentBranches).
func (e *Engine) ReadyWorkflowSteps(workflowID string) ([]string, error) {
	if err := e.ensureRunning(); err != nil {
		return nil, err
	}
	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(workflowID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, storage.ErrNotFound
	}
	if wf.Status != WorkflowStatusActive {
		return nil, nil
	}

	activeCount := countActiveWorkflowSteps(&wf)
	remainingSlots := wf.Budget.MaxConcurrentBranches - activeCount
	if remainingSlots <= 0 {
		return nil, nil
	}

	var ready []string
	for _, s := range wf.Steps {
		if s.Status != StepStatusPending {
			continue
		}
		if workflowStepDepsSatisfied(&wf, s) {
			ready = append(ready, s.StepID)
			if len(ready) >= remainingSlots {
				break
			}
		}
	}
	return ready, nil
}

// --- Dispatch & Execution ---

// DispatchWorkflowStep launches a ready workflow step via P3-01 DelegateTaskFork or
// P3-04 DelegateTaskWithIsolatedWorkCopy while enforcing Core's cancel fence,
// completed-branch non-rerun guard, dependency readiness, depth, and budget limits.
func (e *Engine) DispatchWorkflowStep(
	ctx context.Context,
	caller model.CallerIdentity,
	req DispatchWorkflowStepRequest,
) (WorkflowStepDispatchResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}

	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return WorkflowStepDispatchResult{}, translateStorageError(err)
	}
	if !ok {
		return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	if cancelErr := e.checkWorkflowNotCancelledLocked(wf); cancelErr != nil {
		return WorkflowStepDispatchResult{}, cancelErr
	}

	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found in workflow %q", req.StepID, wf.WorkflowID)}
	}
	if step.Status == StepStatusCompleted || step.Status == StepStatusAccepted {
		return WorkflowStepDispatchResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "step_already_completed",
			Message: fmt.Sprintf("step %q is already %s and will not be re-run", step.StepID, step.Status),
		}
	}
	if step.Status == StepStatusCancelled {
		return WorkflowStepDispatchResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "step_cancelled",
			Message: fmt.Sprintf("step %q is cancelled and cannot be dispatched", step.StepID),
		}
	}
	if step.Status != StepStatusPending {
		return WorkflowStepDispatchResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "step_not_pending",
			Message: fmt.Sprintf("step %q is currently %s (use rework or takeover for retry paths)", step.StepID, step.Status),
		}
	}
	if !workflowStepDepsSatisfied(&wf, step) {
		return WorkflowStepDispatchResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "dependencies_unmet",
			Message: fmt.Sprintf("step %q has unmet dependencies", step.StepID),
		}
	}
	if step.Depth > wf.MaxDepth {
		return WorkflowStepDispatchResult{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "delegation_depth_exceeded",
			Message: fmt.Sprintf("step %q depth %d exceeds max_depth %d", step.StepID, step.Depth, wf.MaxDepth),
		}
	}
	if wf.AttemptsUsed >= wf.Budget.MaxTotalAttempts {
		return WorkflowStepDispatchResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "budget_exceeded",
			Message: fmt.Sprintf("workflow %q exhausted max_total_attempts budget (%d/%d)", wf.WorkflowID, wf.AttemptsUsed, wf.Budget.MaxTotalAttempts),
		}
	}
	if countActiveWorkflowSteps(&wf) >= wf.Budget.MaxConcurrentBranches {
		return WorkflowStepDispatchResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "concurrency_budget_exceeded",
			Message: fmt.Sprintf("workflow %q reached max_concurrent_branches (%d)", wf.WorkflowID, wf.Budget.MaxConcurrentBranches),
		}
	}

	allowFork := step.AllowFork
	delReq := TaskDelegationRequest{
		ParentSegmentID:     wf.ParentSegmentID,
		TaskID:              step.TaskID,
		Title:               step.Title,
		Goal:                step.Goal,
		Constraints:         mergeUniqueStrings(wf.Constraints, step.Constraints),
		AcceptanceCriteria:  slices.Clone(step.AcceptanceCriteria),
		AnchorMasterMsgID:   wf.AnchorMasterMsgID,
		WorkspaceID:         step.WorkspaceID,
		WorkspaceDir:        step.WorkspaceDir,
		Harness:             firstNonEmptyHarness(req.Harness, step.Harness),
		Model:               firstNonEmptyString(strings.TrimSpace(req.Model), step.Model),
		Effort:              firstNonEmptyString(strings.TrimSpace(req.Effort), step.Effort),
		ExplicitMasterGrant: req.ExplicitMasterGrant,
		ModelConstraints:    step.ModelConstraints,
		AllowFork:           &allowFork,
	}

	var delRes TaskDelegationResult
	var wcRes *PrepareWorkCopyResult
	var execErr *ActionExecError

	if req.UseIsolatedWorkCopy {
		combined, cErr := e.DelegateTaskWithIsolatedWorkCopy(ctx, caller, DelegateWithWorkCopyRequest{
			Delegation:                 delReq,
			WritableTargets:            slices.Clone(step.WritableTargets),
			DirectInPlace:              req.DirectInPlace,
			PreferIsolatedDirForNonGit: req.PreferIsolatedDirForNonGit || step.PreferIsolatedDirForNonGit,
		})
		if cErr != nil {
			return WorkflowStepDispatchResult{}, cErr
		}
		delRes = combined.Delegation
		wcCopy := combined.WorkCopy
		wcRes = &wcCopy
	} else {
		delRes, execErr = e.DelegateTaskFork(ctx, caller, delReq)
		if execErr != nil {
			return WorkflowStepDispatchResult{}, execErr
		}
	}

	step.TaskID = delRes.Task.ID
	if delRes.Task.Workspace != "" {
		step.WorkspaceID = delRes.Task.Workspace
	} else if wcRes != nil && wcRes.WorkspaceID != "" {
		step.WorkspaceID = wcRes.WorkspaceID
	}
	if delRes.Waiting {
		step.WaitingReason = delRes.WaitingReason
		wf.UpdatedAt = e.now().UTC()
		_ = e.saveWorkflowLocked(wf)
		return WorkflowStepDispatchResult{
			Step:       cloneWorkflowStep(*step),
			Delegation: delRes,
			WorkCopy:   wcRes,
		}, nil
	}

	step.Status = StepStatusRunning
	step.ExecutionCount++
	wf.AttemptsUsed++
	step.ActiveAttemptID = delRes.Registration.AttemptID
	step.ActiveEpoch = delRes.Registration.AttemptEpoch
	step.ActiveSegmentID = delRes.Registration.SegmentID
	step.ActiveBranchRef = delRes.Registration.BranchRef
	step.Harness = firstNonEmptyHarness(delRes.Registration.DriverSlot.Harness, delReq.Harness)
	step.Model = firstNonEmptyString(delRes.Registration.DriverSlot.ActualModel, delReq.Model)
	step.WaitingReason = ""
	step.FailureReason = ""
	if wcRes != nil && wcRes.Lease.LeaseID != "" {
		step.WorkCopyLeaseID = wcRes.Lease.LeaseID
		step.WorkCopyPath = wcRes.Lease.WorkCopyPath
	} else if delRes.Segment != nil && delRes.Segment.WorkspaceDir != "" {
		step.WorkCopyPath = delRes.Segment.WorkspaceDir
	}

	attNo := len(step.AttemptHistory) + 1
	if delRes.Attempt != nil && delRes.Attempt.AttemptNo > 0 {
		attNo = delRes.Attempt.AttemptNo
	}
	step.AttemptHistory = append(step.AttemptHistory, StepAttemptTrace{
		AttemptNo:       attNo,
		AttemptID:       step.ActiveAttemptID,
		Epoch:           step.ActiveEpoch,
		SegmentID:       step.ActiveSegmentID,
		BranchRef:       step.ActiveBranchRef,
		Kind:            "initial",
		Harness:         step.Harness,
		Model:           step.Model,
		WorkCopyLeaseID: step.WorkCopyLeaseID,
		Reason:          "initial_dispatch",
		CreatedAt:       e.now().UTC(),
	})

	wf.UpdatedAt = e.now().UTC()
	if err := e.saveWorkflowLocked(wf); err != nil {
		return WorkflowStepDispatchResult{}, translateStorageError(err)
	}

	return WorkflowStepDispatchResult{
		Step:       cloneWorkflowStep(*step),
		Delegation: delRes,
		WorkCopy:   wcRes,
	}, nil
}

// --- Versioned Artifact Submission, Independent Review & Rework (D148, P3-05 step 2) ---

// SubmitWorkflowStepArtifact records a new immutable artifact/commit version on the step
// (archiving P3-04 workcopy diff & test evidence when bound) and automatically invalidates
// all prior review approvals bound to older artifact versions (D148).
func (e *Engine) SubmitWorkflowStepArtifact(
	ctx context.Context,
	caller model.CallerIdentity,
	req SubmitStepArtifactRequest,
) (StepArtifactVersion, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return StepArtifactVersion{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}

	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return StepArtifactVersion{}, translateStorageError(err)
	}
	if !ok {
		return StepArtifactVersion{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	if cancelErr := e.checkWorkflowNotCancelledLocked(wf); cancelErr != nil {
		return StepArtifactVersion{}, cancelErr
	}

	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return StepArtifactVersion{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}
	if step.Status == StepStatusCancelled {
		return StepArtifactVersion{}, &ActionExecError{Status: http.StatusConflict, Code: "step_cancelled", Message: fmt.Sprintf("step %q is cancelled", step.StepID)}
	}
	if step.Status == StepStatusNeedsVerification {
		return StepArtifactVersion{}, &ActionExecError{Status: http.StatusConflict, Code: "needs_verification", Message: fmt.Sprintf("step %q requires write-scene verification before submitting artifacts", step.StepID)}
	}
	if req.AttemptID != "" && step.ActiveAttemptID != "" && strings.TrimSpace(req.AttemptID) != step.ActiveAttemptID {
		return StepArtifactVersion{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "stale_attempt",
			Message: fmt.Sprintf("attempt %q is stale; active attempt is %q", req.AttemptID, step.ActiveAttemptID),
		}
	}

	if step.TaskID != "" {
		if task, found, tErr := e.loadTaskAuthoritative(step.TaskID); tErr == nil && found {
			if task.NeedsVerification {
				return StepArtifactVersion{}, &ActionExecError{
					Status:  http.StatusConflict,
					Code:    "needs_verification",
					Message: fmt.Sprintf("task %q requires verification before artifact submission", task.ID),
				}
			}
			for _, op := range task.PendingOps {
				if blocked, code := op.BlocksTakeover(); blocked {
					return StepArtifactVersion{}, &ActionExecError{
						Status:  http.StatusConflict,
						Code:    "pending_op_unverified",
						Message: fmt.Sprintf("task %q has unverified pending external op %s (%s)", task.ID, op.OpID, code),
					}
				}
			}
		}
	}

	artifactID := ""
	artifactRef := strings.TrimSpace(req.ArtifactRef)
	commitSHA := strings.TrimSpace(req.CommitSHA)
	changedFiles := cleanStringSlice(req.ChangedFiles)
	testEvidence := slices.Clone(req.TestEvidence)
	diffForDigest := ""

	if step.WorkCopyLeaseID != "" && !req.SkipWorkCopySubmit {
		bundle, subErr := e.SubmitWorkCopyResult(ctx, caller, SubmitWorkCopyResultRequest{
			LeaseID:            step.WorkCopyLeaseID,
			SegmentID:          step.ActiveSegmentID,
			AttemptID:          step.ActiveAttemptID,
			Summary:            strings.TrimSpace(req.Summary),
			TestEvidence:       testEvidence,
			ExtraArtifactPaths: req.ExtraArtifactPaths,
		})
		if subErr != nil {
			return StepArtifactVersion{}, subErr
		}
		artifactID = bundle.ArtifactID
		if artifactRef == "" {
			artifactRef = bundle.ArtifactRef
		}
		if commitSHA == "" {
			commitSHA = firstNonEmptyString(bundle.CurrentCommit, bundle.BaseCommit)
		}
		if len(changedFiles) == 0 {
			for _, cf := range bundle.ChangedFiles {
				changedFiles = append(changedFiles, cf.Path)
			}
		}
		if len(testEvidence) == 0 {
			testEvidence = bundle.TestEvidence
		}
		diffForDigest = bundle.UnifiedDiff
	}

	newVer := step.CurrentArtifactVersion + 1
	if artifactRef == "" {
		artifactRef = fmt.Sprintf("artifact:%s:%s:v%d", wf.WorkflowID, step.StepID, newVer)
	}
	digest := computeArtifactContentDigest(step.StepID, newVer, commitSHA, artifactRef, changedFiles, diffForDigest, req.Summary)

	testsPassed := req.TestsPassed
	if len(testEvidence) > 0 && !testsPassed {
		allPass := true
		for _, te := range testEvidence {
			if !te.Passed {
				allPass = false
				break
			}
		}
		testsPassed = allPass
	}

	now := e.now().UTC()
	art := StepArtifactVersion{
		Version:         newVer,
		ArtifactID:      artifactID,
		ArtifactRef:     artifactRef,
		CommitSHA:       commitSHA,
		ContentDigest:   digest,
		AttemptID:       step.ActiveAttemptID,
		SegmentID:       step.ActiveSegmentID,
		Harness:         step.Harness,
		Model:           step.Model,
		ChangedFiles:    changedFiles,
		TestsPassed:     testsPassed,
		TestEvidence:    testEvidence,
		Summary:         strings.TrimSpace(req.Summary),
		ResidualRisks:   cleanStringSlice(req.ResidualRisks),
		UnverifiedItems: cleanStringSlice(req.UnverifiedItems),
		CreatedAt:       now,
	}

	step.CurrentArtifactVersion = newVer
	step.Artifacts = append(step.Artifacts, art)
	step.Accepted = false
	step.AcceptedVersion = 0
	step.AcceptedReviewID = ""

	// D148: Submitting a new artifact version automatically invalidates ALL prior
	// review approvals so only the current artifact version can pass acceptance!
	invalidateReason := fmt.Sprintf("superseded_by_artifact_v%d", newVer)
	invalidatePriorReviewsLocked(step, invalidateReason, now)

	if step.RequireIndependentReview {
		step.Status = StepStatusAwaitingReview
	} else {
		step.Status = StepStatusRunning
	}

	if step.TaskID != "" {
		updatedTask, uErr := e.store.UpdateTaskWithVersion(step.TaskID, nil, caller.SourceLabel(), func(t *model.ManagedTask) error {
			if t.Status == "cancelled" {
				return storage.ErrTaskTerminal
			}
			if !slices.Contains(t.ReusedArtifacts, art.ArtifactRef) {
				t.ReusedArtifacts = append(t.ReusedArtifacts, art.ArtifactRef)
			}
			t.ProgressNote = fmt.Sprintf("artifact v%d submitted (%s)", art.Version, firstNonEmptyString(shortSHA(art.CommitSHA), art.ContentDigest[:12]))
			if strings.TrimSpace(art.Summary) != "" {
				t.Evidence = art.Summary
			}
			return nil
		})
		if uErr == nil {
			e.syncTaskCache(updatedTask)
			e.broadcastTaskChanged(updatedTask)
		}
	}

	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return StepArtifactVersion{}, translateStorageError(err)
	}
	return art, nil
}

// UpdateWorkflowStepAcceptanceCriteria updates a step's acceptance criteria (e.g. master
// edits requirements mid-flight), preserving existing artifacts as reference while bumping
// AcceptanceVersion and invalidating prior approvals bound to older criteria (D148).
func (e *Engine) UpdateWorkflowStepAcceptanceCriteria(
	caller model.CallerIdentity,
	req UpdateStepAcceptanceRequest,
) (WorkflowStepState, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return WorkflowStepState{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return WorkflowStepState{}, translateStorageError(err)
	}
	if !ok {
		return WorkflowStepState{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return WorkflowStepState{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}
	if step.Status == StepStatusCompleted || step.Status == StepStatusCancelled {
		return WorkflowStepState{}, &ActionExecError{Status: http.StatusConflict, Code: "step_terminal", Message: fmt.Sprintf("step %q is already %s", step.StepID, step.Status)}
	}

	now := e.now().UTC()
	step.AcceptanceCriteria = cleanStringSlice(req.AcceptanceCriteria)
	step.AcceptanceVersion++
	step.Accepted = false
	step.AcceptedVersion = 0
	step.AcceptedReviewID = ""
	invalidateReason := fmt.Sprintf("acceptance_criteria_updated_v%d", step.AcceptanceVersion)
	if strings.TrimSpace(req.Reason) != "" {
		invalidateReason += ": " + strings.TrimSpace(req.Reason)
	}
	invalidatePriorReviewsLocked(step, invalidateReason, now)

	if step.TaskID != "" {
		updatedTask, uErr := e.store.UpdateTaskWithVersion(step.TaskID, nil, caller.SourceLabel(), func(t *model.ManagedTask) error {
			t.AcceptanceCriteria = slices.Clone(step.AcceptanceCriteria)
			t.ProgressNote = fmt.Sprintf("acceptance criteria updated (v%d); prior review approvals invalidated", step.AcceptanceVersion)
			return nil
		})
		if uErr == nil {
			e.syncTaskCache(updatedTask)
			e.broadcastTaskChanged(updatedTask)
		}
	}

	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return WorkflowStepState{}, translateStorageError(err)
	}
	return cloneWorkflowStep(*step), nil
}

// StartIndependentStepReview forks a fresh, read-only independent review segment bound
// strictly to the step's current artifact/commit version (D148, sessions.md §2).
// The review segment does NOT receive raw intermediate worker chat output and CANNOT
// self-accept/complete tasks or modify agreements/config.
func (e *Engine) StartIndependentStepReview(
	ctx context.Context,
	caller model.CallerIdentity,
	req StartIndependentReviewRequest,
) (StepReviewStartResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return StepReviewStartResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return StepReviewStartResult{}, translateStorageError(err)
	}
	if !ok {
		return StepReviewStartResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	if cancelErr := e.checkWorkflowNotCancelledLocked(wf); cancelErr != nil {
		return StepReviewStartResult{}, cancelErr
	}
	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return StepReviewStartResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}
	if step.Status == StepStatusCancelled {
		return StepReviewStartResult{}, &ActionExecError{Status: http.StatusConflict, Code: "step_cancelled", Message: fmt.Sprintf("step %q is cancelled", step.StepID)}
	}
	curArt, hasArt := currentStepArtifact(step)
	if !hasArt {
		return StepReviewStartResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "artifact_missing",
			Message: fmt.Sprintf("step %q has no submitted artifact version to review", step.StepID),
		}
	}

	reviewID := fmt.Sprintf("rev-%06d", p305ReviewSeq.Add(1))
	cfg := e.getConfig()
	revHarness := firstNonEmptyHarness(req.ReviewerHarness, step.ReviewerHarness, step.Harness, cfg.Harness.Kind)
	revModel := firstNonEmptyString(strings.TrimSpace(req.ReviewerModel), step.ReviewerModel, step.Model, cfg.Harness.Model)
	allowForkFalse := false

	// Read-only doro scope for independent reviewer: can inspect history/segment/task/attempts
	// and seal its own review segment, but NEVER complete/cancel tasks, write config, or fork!
	readOnlyReviewScope := &model.SegmentScope{
		Role:             model.SegmentRoleTask,
		Workspace:        step.WorkspaceID,
		RestrictProjects: step.WorkspaceID != "",
		AllowedProjects:  nonEmptySlice(step.WorkspaceID),
		TaskID:           step.TaskID,
		ParentSegmentID:  wf.ParentSegmentID,
		Memory:           model.MemoryAccessReadOnly,
		AllowFork:        false,
		AllowConfigWrite: false,
		AllowedActions: []model.ActionName{
			model.ActionHistoryRecent,
			model.ActionHistorySearch,
			model.ActionHistoryGet,
			model.ActionTaskGet,
			model.ActionTaskAttempts,
			model.ActionSegmentRead,
			model.ActionSegmentSeal,
		},
	}

	reviewBrief := formatIndependentReviewBrief(wf, *step, curArt, reviewID, req.ReviewInstructions)
	reviewBranchRef := fmt.Sprintf("task/%s-review-v%d-%s", firstNonEmptyString(step.TaskID, step.StepID), curArt.Version, reviewID)

	// Fork from parent segment (NOT from worker's raw intermediate segment!) so the reviewer
	// inspects ONLY the bound artifact version, diff/evidence, and acceptance criteria.
	// Leave SegmentForkRequest.TaskID empty (keeping RequestedScope.TaskID=step.TaskID) so
	// ForkSegment does NOT overwrite the worker's active Task.SegmentID/BranchRef on the single task card!
	forkRes, fErr := e.ForkSegmentLossless(ctx, caller, model.SegmentForkRequest{
		ParentSegmentID:     wf.ParentSegmentID,
		BranchRef:           reviewBranchRef,
		Role:                model.SegmentRoleTask,
		AnchorMasterMsgID:   wf.AnchorMasterMsgID,
		Brief:               reviewBrief,
		WorkspaceID:         step.WorkspaceID,
		WorkspaceDir:        firstNonEmptyString(step.WorkCopyPath, step.WorkspaceDir),
		Harness:             revHarness,
		Model:               revModel,
		ExplicitMasterGrant: req.ExplicitMasterGrant,
		Constraints:         step.ModelConstraints,
		RequestedScope:      readOnlyReviewScope,
		AllowFork:           &allowForkFalse,
	})
	if fErr != nil {
		return StepReviewStartResult{}, fErr
	}

	revNode := forkRes.Fork.Segment
	revBr := forkRes.Fork.Branch
	revGrant := forkRes.Grant
	visibleActions := e.visibleActionsForSegmentScope(revNode.SegmentID, revGrant.AttemptID, revNode.Scope)

	now := e.now().UTC()
	rec := StepReviewRecord{
		ReviewID:           reviewID,
		StepID:             step.StepID,
		TaskID:             step.TaskID,
		ArtifactVersion:    curArt.Version,
		ArtifactID:         curArt.ArtifactID,
		CommitSHA:          curArt.CommitSHA,
		ContentDigest:      curArt.ContentDigest,
		AcceptanceVersion:  step.AcceptanceVersion,
		ReviewSegmentID:    revNode.SegmentID,
		ReviewBranchRef:    revBr.Ref,
		ReviewAttemptID:    revGrant.AttemptID,
		ReviewerHarness:    revHarness,
		ReviewerModel:      revModel,
		VisibleDoroActions: visibleActions,
		Verdict:            ReviewVerdictPending,
		CreatedAt:          now,
	}

	step.Reviews = append(step.Reviews, rec)
	step.Status = StepStatusAwaitingReview
	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return StepReviewStartResult{}, translateStorageError(err)
	}

	grantCopy := revGrant
	return StepReviewStartResult{
		Review:             rec,
		Segment:            revNode,
		Branch:             revBr,
		Grant:              &grantCopy,
		VisibleDoroActions: visibleActions,
		ReviewBrief:        reviewBrief,
	}, nil
}

// SubmitIndependentReviewVerdict records the independent review verdict, seals the review
// fork segment with its structured summary + residual risks, and rejects stale verdicts
// whose bound artifact/commit/acceptance version was superseded while review was in flight (D148).
func (e *Engine) SubmitIndependentReviewVerdict(
	ctx context.Context,
	caller model.CallerIdentity,
	req SubmitReviewVerdictRequest,
) (StepReviewRecord, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return StepReviewRecord{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	if req.Verdict != ReviewVerdictApproved && req.Verdict != ReviewVerdictChangesRequested {
		return StepReviewRecord{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_verdict",
			Message: fmt.Sprintf("review verdict must be %q or %q", ReviewVerdictApproved, ReviewVerdictChangesRequested),
		}
	}

	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return StepReviewRecord{}, translateStorageError(err)
	}
	if !ok {
		return StepReviewRecord{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return StepReviewRecord{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}

	revIdx := -1
	for i := range step.Reviews {
		if step.Reviews[i].ReviewID == strings.TrimSpace(req.ReviewID) {
			revIdx = i
			break
		}
	}
	if revIdx < 0 {
		return StepReviewRecord{}, &ActionExecError{Status: http.StatusNotFound, Code: "review_not_found", Message: fmt.Sprintf("review %q not found on step %q", req.ReviewID, step.StepID)}
	}

	rec := &step.Reviews[revIdx]
	now := e.now().UTC()
	rec.Summary = strings.TrimSpace(req.Summary)
	rec.Findings = cleanStringSlice(req.Findings)
	rec.ResidualRisks = cleanStringSlice(req.ResidualRisks)
	rec.ChecksVerified = cleanStringSlice(req.ChecksVerified)
	rec.UnverifiedItems = cleanStringSlice(req.UnverifiedItems)
	rec.CompletedAt = now

	// Check whether the artifact version, commit, digest, or acceptance criteria moved on!
	curArt, hasArt := currentStepArtifact(step)
	stale := rec.Invalidated ||
		!hasArt ||
		rec.ArtifactVersion != curArt.Version ||
		(rec.CommitSHA != "" && curArt.CommitSHA != "" && rec.CommitSHA != curArt.CommitSHA) ||
		rec.ContentDigest != curArt.ContentDigest ||
		rec.AcceptanceVersion != step.AcceptanceVersion

	if stale {
		rec.Verdict = ReviewVerdictStale
		rec.Invalidated = true
		if rec.InvalidatedReason == "" {
			rec.InvalidatedReason = fmt.Sprintf("artifact_or_acceptance_superseded (review=v%d/ac%d, current=v%d/ac%d)",
				rec.ArtifactVersion, rec.AcceptanceVersion, step.CurrentArtifactVersion, step.AcceptanceVersion)
		}
		rec.InvalidatedAt = now
	} else {
		rec.Verdict = req.Verdict
	}

	// Seal the independent review fork segment with concise structured handoff.
	reviewHandoffSummary := formatReviewSealSummary(*rec)
	if rec.ReviewSegmentID != "" {
		if segNode, _, rErr := e.store.ResolveSegmentOrRef(rec.ReviewSegmentID); rErr == nil && !segNode.IsTerminal() {
			if sealed, sErr := e.SealSegmentWithHandoffRequest(ctx, caller, model.SegmentSealRequest{
				SegmentID: rec.ReviewSegmentID,
				Summary:   reviewHandoffSummary,
				Artifacts: nonEmptySlice(curArt.ArtifactRef),
			}, "independent_review_completed", req.ForceCheckpoint); sErr == nil {
				rec.HandoffRef = "handoff:" + sealed.SegmentID
			}
		} else if rErr == nil && segNode.Status == model.SegmentStatusSealed {
			rec.HandoffRef = "handoff:" + segNode.SegmentID
		}
	}

	if !stale && rec.Verdict == ReviewVerdictChangesRequested {
		step.Status = StepStatusReworkRequired
		step.Accepted = false
		step.FailureReason = strings.TrimSpace(firstNonEmptyString(strings.Join(rec.Findings, "; "), rec.Summary))
		appendFaultEventLocked(&wf, WorkflowFaultEvent{
			StepID:     step.StepID,
			TaskID:     step.TaskID,
			Kind:       "review_rejected",
			Simulated:  true,
			Detail:     fmt.Sprintf("review %s rejected artifact v%d: %s", rec.ReviewID, rec.ArtifactVersion, step.FailureReason),
			AttemptID:  step.ActiveAttemptID,
			SegmentID:  rec.ReviewSegmentID,
			OccurredAt: now,
		})
		if step.TaskID != "" {
			updatedTask, uErr := e.store.UpdateTaskWithVersion(step.TaskID, nil, caller.SourceLabel(), func(t *model.ManagedTask) error {
				if t.Status == "cancelled" {
					return storage.ErrTaskTerminal
				}
				t.Status = "in_progress"
				t.WaitingReason = fmt.Sprintf("review_changes_requested (v%d): %s", rec.ArtifactVersion, step.FailureReason)
				t.ProgressNote = fmt.Sprintf("independent review %s requested rework on artifact v%d", rec.ReviewID, rec.ArtifactVersion)
				return nil
			})
			if uErr == nil {
				e.syncTaskCache(updatedTask)
				e.broadcastTaskChanged(updatedTask)
			}
		}
	} else if !stale && rec.Verdict == ReviewVerdictApproved {
		if step.TaskID != "" {
			updatedTask, uErr := e.store.UpdateTaskWithVersion(step.TaskID, nil, caller.SourceLabel(), func(t *model.ManagedTask) error {
				if t.Status == "cancelled" {
					return storage.ErrTaskTerminal
				}
				t.WaitingReason = ""
				t.ProgressNote = fmt.Sprintf("independent review %s approved artifact v%d", rec.ReviewID, rec.ArtifactVersion)
				return nil
			})
			if uErr == nil {
				e.syncTaskCache(updatedTask)
				e.broadcastTaskChanged(updatedTask)
			}
		}
	}

	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return StepReviewRecord{}, translateStorageError(err)
	}
	return *rec, nil
}

// StartWorkflowStepRework starts a rework attempt on the SAME ManagedTask card (preserving
// single-card attempt traceability), automatically invalidates all prior approvals (D148),
// enforces MaxReworkRounds & MaxTotalAttempts budgets, and forks a fresh worker segment
// with the reviewer's findings and master anchor.
func (e *Engine) StartWorkflowStepRework(
	ctx context.Context,
	caller model.CallerIdentity,
	req StartStepReworkRequest,
) (WorkflowStepDispatchResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}

	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return WorkflowStepDispatchResult{}, translateStorageError(err)
	}
	if !ok {
		return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	if cancelErr := e.checkWorkflowNotCancelledLocked(wf); cancelErr != nil {
		return WorkflowStepDispatchResult{}, cancelErr
	}

	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}
	if step.Status == StepStatusCompleted {
		return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusConflict, Code: "step_already_completed", Message: fmt.Sprintf("step %q is already completed", step.StepID)}
	}
	if step.Status == StepStatusCancelled {
		return WorkflowStepDispatchResult{}, &ActionExecError{Status: http.StatusConflict, Code: "step_cancelled", Message: fmt.Sprintf("step %q is cancelled", step.StepID)}
	}
	if step.ReworkCount >= wf.Budget.MaxReworkRounds {
		return WorkflowStepDispatchResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "budget_exceeded",
			Message: fmt.Sprintf("step %q exhausted max_rework_rounds budget (%d/%d)", step.StepID, step.ReworkCount, wf.Budget.MaxReworkRounds),
		}
	}
	if wf.AttemptsUsed >= wf.Budget.MaxTotalAttempts {
		return WorkflowStepDispatchResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "budget_exceeded",
			Message: fmt.Sprintf("workflow %q exhausted max_total_attempts budget (%d/%d)", wf.WorkflowID, wf.AttemptsUsed, wf.Budget.MaxTotalAttempts),
		}
	}

	now := e.now().UTC()
	// Seal old worker segment via core-checkpoint if still active before starting rework attempt.
	if step.ActiveSegmentID != "" {
		_ = e.sealSegmentCheckpointQuietly(step.ActiveSegmentID, fmt.Sprintf("rework_round_%d_started", step.ReworkCount+1))
	}

	// D148: Starting rework invalidates any prior approvals immediately.
	invalidatePriorReviewsLocked(step, fmt.Sprintf("rework_round_%d_started", step.ReworkCount+1), now)
	step.Accepted = false
	step.AcceptedVersion = 0
	step.AcceptedReviewID = ""

	// Assemble rework goal incorporating reviewer findings while preserving master anchor.
	var reworkNotes []string
	if strings.TrimSpace(req.ReworkInstructions) != "" {
		reworkNotes = append(reworkNotes, strings.TrimSpace(req.ReworkInstructions))
	}
	for i := len(step.Reviews) - 1; i >= 0; i-- {
		r := step.Reviews[i]
		if (req.ReviewID != "" && r.ReviewID == strings.TrimSpace(req.ReviewID)) ||
			(req.ReviewID == "" && r.Verdict == ReviewVerdictChangesRequested) {
			if len(r.Findings) > 0 {
				reworkNotes = append(reworkNotes, "Review findings: "+strings.Join(r.Findings, "; "))
			} else if r.Summary != "" {
				reworkNotes = append(reworkNotes, "Review feedback: "+r.Summary)
			}
			break
		}
	}

	reworkGoal := step.Goal
	if len(reworkNotes) > 0 {
		reworkGoal = fmt.Sprintf("%s [Rework #%d: %s]", step.Goal, step.ReworkCount+1, strings.Join(reworkNotes, " | "))
	}

	allowFork := step.AllowFork
	delReq := TaskDelegationRequest{
		ParentSegmentID:     wf.ParentSegmentID,
		TaskID:              step.TaskID, // CRITICAL: Reuse exact same single ManagedTask ID!
		Title:               step.Title,
		Goal:                reworkGoal,
		Constraints:         mergeUniqueStrings(wf.Constraints, step.Constraints),
		AcceptanceCriteria:  slices.Clone(step.AcceptanceCriteria),
		AnchorMasterMsgID:   wf.AnchorMasterMsgID,
		WorkspaceID:         step.WorkspaceID,
		WorkspaceDir:        step.WorkspaceDir,
		Harness:             firstNonEmptyHarness(req.Harness, step.Harness),
		Model:               firstNonEmptyString(strings.TrimSpace(req.Model), step.Model),
		Effort:              step.Effort,
		ExplicitMasterGrant: req.ExplicitMasterGrant,
		ModelConstraints:    step.ModelConstraints,
		AllowFork:           &allowFork,
	}

	var delRes TaskDelegationResult
	var wcRes *PrepareWorkCopyResult
	if req.UseIsolatedWorkCopy {
		// Release prior lease cleanly if preparing a fresh isolated workcopy.
		if step.WorkCopyLeaseID != "" {
			_, _ = e.ReleaseWorkCopyLease(step.WorkCopyLeaseID, step.ActiveSegmentID, "rework_new_workcopy")
		}
		delReq.WorkspaceDir = step.WorkspaceDir
		combined, cErr := e.DelegateTaskWithIsolatedWorkCopy(ctx, caller, DelegateWithWorkCopyRequest{
			Delegation:                 delReq,
			WritableTargets:            slices.Clone(step.WritableTargets),
			PreferIsolatedDirForNonGit: req.PreferIsolatedDirForNonGit || step.PreferIsolatedDirForNonGit,
		})
		if cErr != nil {
			return WorkflowStepDispatchResult{}, cErr
		}
		delRes = combined.Delegation
		wcCopy := combined.WorkCopy
		wcRes = &wcCopy
	} else {
		var dErr *ActionExecError
		delRes, dErr = e.DelegateTaskFork(ctx, caller, delReq)
		if dErr != nil {
			return WorkflowStepDispatchResult{}, dErr
		}
	}

	if delRes.Waiting {
		step.WaitingReason = delRes.WaitingReason
		wf.UpdatedAt = now
		_ = e.saveWorkflowLocked(wf)
		return WorkflowStepDispatchResult{Step: cloneWorkflowStep(*step), Delegation: delRes, WorkCopy: wcRes}, nil
	}

	// If reusing the existing workcopy directory without creating a new isolated worktree,
	// rebind the workcopy lease to the new rework attempt & segment so managed writes & artifact
	// submission stay strictly bound to the active attempt.
	if wcRes != nil && wcRes.Lease.LeaseID != "" {
		step.WorkCopyLeaseID = wcRes.Lease.LeaseID
		step.WorkCopyPath = wcRes.Lease.WorkCopyPath
	} else if step.WorkCopyLeaseID != "" {
		if rebound, rErr := e.store.RebindWorkCopyLeaseIdentityAtomic(
			step.WorkCopyLeaseID,
			step.ActiveSegmentID,
			step.TaskID,
			delRes.Registration.AttemptID,
			delRes.Registration.SegmentID,
		); rErr == nil {
			step.WorkCopyLeaseID = rebound.LeaseID
			step.WorkCopyPath = rebound.WorkCopyPath
		}
	}

	step.Status = StepStatusRunning
	step.ReworkCount++
	wf.ReworksUsed++
	step.ExecutionCount++
	wf.AttemptsUsed++
	step.ActiveAttemptID = delRes.Registration.AttemptID
	step.ActiveEpoch = delRes.Registration.AttemptEpoch
	step.ActiveSegmentID = delRes.Registration.SegmentID
	step.ActiveBranchRef = delRes.Registration.BranchRef
	step.Harness = firstNonEmptyHarness(delRes.Registration.DriverSlot.Harness, delReq.Harness)
	step.Model = firstNonEmptyString(delRes.Registration.DriverSlot.ActualModel, delReq.Model)
	step.FailureReason = ""
	step.WaitingReason = ""

	attNo := len(step.AttemptHistory) + 1
	if delRes.Attempt != nil && delRes.Attempt.AttemptNo > 0 {
		attNo = delRes.Attempt.AttemptNo
	}
	step.AttemptHistory = append(step.AttemptHistory, StepAttemptTrace{
		AttemptNo:       attNo,
		AttemptID:       step.ActiveAttemptID,
		Epoch:           step.ActiveEpoch,
		SegmentID:       step.ActiveSegmentID,
		BranchRef:       step.ActiveBranchRef,
		Kind:            "rework",
		Harness:         step.Harness,
		Model:           step.Model,
		WorkCopyLeaseID: step.WorkCopyLeaseID,
		Reason:          fmt.Sprintf("rework_round_%d", step.ReworkCount),
		CreatedAt:       now,
	})

	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return WorkflowStepDispatchResult{}, translateStorageError(err)
	}
	return WorkflowStepDispatchResult{
		Step:       cloneWorkflowStep(*step),
		Delegation: delRes,
		WorkCopy:   wcRes,
	}, nil
}

// AcceptAndMergeWorkflowStep enforces D148 (ONLY the current artifact version with a
// valid, non-invalidated independent review approval can pass acceptance; publish
// authorization is tracked separately) and D145 (mainline receives ONLY the concise
// sealed handoff summary + residual risks + source segment ref, never raw worker logs).
func (e *Engine) AcceptAndMergeWorkflowStep(
	ctx context.Context,
	caller model.CallerIdentity,
	req AcceptStepRequest,
) (WorkflowStepAcceptResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return WorkflowStepAcceptResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	if caller.Kind == model.CallerSegmentAttempt && caller.Scope.Role == model.SegmentRoleTask {
		return WorkflowStepAcceptResult{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "task_self_accept_forbidden",
			Message: "task/review fork segments cannot self-accept workflow steps",
		}
	}

	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return WorkflowStepAcceptResult{}, translateStorageError(err)
	}
	if !ok {
		return WorkflowStepAcceptResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	if cancelErr := e.checkWorkflowNotCancelledLocked(wf); cancelErr != nil {
		return WorkflowStepAcceptResult{}, cancelErr
	}

	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return WorkflowStepAcceptResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}
	if step.Status == StepStatusCancelled {
		return WorkflowStepAcceptResult{}, &ActionExecError{Status: http.StatusConflict, Code: "step_cancelled", Message: fmt.Sprintf("step %q is cancelled", step.StepID)}
	}
	if step.Status == StepStatusCompleted {
		return WorkflowStepAcceptResult{}, &ActionExecError{Status: http.StatusConflict, Code: "step_already_completed", Message: fmt.Sprintf("step %q is already completed", step.StepID)}
	}
	if step.MasterTakenOver {
		return WorkflowStepAcceptResult{}, &ActionExecError{Status: http.StatusConflict, Code: "takeover_active", Message: fmt.Sprintf("step %q is currently taken over by master; release before accepting/merging", step.StepID)}
	}

	curArt, hasArt := currentStepArtifact(step)
	if !hasArt {
		return WorkflowStepAcceptResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "artifact_missing",
			Message: fmt.Sprintf("step %q has no submitted artifact version", step.StepID),
		}
	}
	if req.ExpectedArtifactVersion > 0 && req.ExpectedArtifactVersion != curArt.Version {
		return WorkflowStepAcceptResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "artifact_version_mismatch",
			Message: fmt.Sprintf("cannot accept stale artifact v%d; current artifact version is v%d (D148)", req.ExpectedArtifactVersion, curArt.Version),
		}
	}

	// Gate: verify task has no unverified pending writes or NeedsVerification flag.
	if step.TaskID != "" {
		task, found, tErr := e.loadTaskAuthoritative(step.TaskID)
		if tErr != nil {
			return WorkflowStepAcceptResult{}, translateStorageError(tErr)
		}
		if found {
			if task.NeedsVerification {
				return WorkflowStepAcceptResult{}, &ActionExecError{
					Status:  http.StatusConflict,
					Code:    "task_needs_verification",
					Message: fmt.Sprintf("task %q requires write-scene verification before acceptance", task.ID),
				}
			}
			for _, op := range task.PendingOps {
				if blocked, code := op.BlocksTakeover(); blocked {
					return WorkflowStepAcceptResult{}, &ActionExecError{
						Status:  http.StatusConflict,
						Code:    "pending_op_unverified",
						Message: fmt.Sprintf("task %q has unverified pending op %s (%s)", task.ID, op.OpID, code),
					}
				}
			}
		}
	}

	// D148 Review Approval Binding Check: ONLY an un-invalidated approval matching the EXACT
	// current artifact version, commit SHA, content digest, and acceptance version can pass!
	var matchedReview *StepReviewRecord
	if step.RequireIndependentReview || strings.TrimSpace(req.ReviewID) != "" {
		var candidate *StepReviewRecord
		if rid := strings.TrimSpace(req.ReviewID); rid != "" {
			for i := range step.Reviews {
				if step.Reviews[i].ReviewID == rid {
					cp := step.Reviews[i]
					candidate = &cp
					break
				}
			}
			if candidate == nil {
				return WorkflowStepAcceptResult{}, &ActionExecError{
					Status:  http.StatusNotFound,
					Code:    "review_not_found",
					Message: fmt.Sprintf("review %q not found on step %q", rid, step.StepID),
				}
			}
		} else {
			for i := len(step.Reviews) - 1; i >= 0; i-- {
				if step.Reviews[i].Verdict == ReviewVerdictApproved && !step.Reviews[i].Invalidated {
					cp := step.Reviews[i]
					candidate = &cp
					break
				}
			}
		}

		if candidate == nil {
			return WorkflowStepAcceptResult{}, &ActionExecError{
				Status:  http.StatusConflict,
				Code:    "review_approval_required",
				Message: fmt.Sprintf("step %q requires a valid independent review approval for current artifact v%d", step.StepID, curArt.Version),
			}
		}
		if candidate.Invalidated || candidate.Verdict == ReviewVerdictStale {
			return WorkflowStepAcceptResult{}, &ActionExecError{
				Status:  http.StatusConflict,
				Code:    "stale_review_approval",
				Message: fmt.Sprintf("review %q (v%d) is invalidated (%s); only current artifact v%d can pass acceptance (D148)", candidate.ReviewID, candidate.ArtifactVersion, firstNonEmptyString(candidate.InvalidatedReason, "stale"), curArt.Version),
			}
		}
		if candidate.Verdict != ReviewVerdictApproved {
			return WorkflowStepAcceptResult{}, &ActionExecError{
				Status:  http.StatusConflict,
				Code:    "review_not_approved",
				Message: fmt.Sprintf("review %q verdict is %q, not approved", candidate.ReviewID, candidate.Verdict),
			}
		}
		if candidate.ArtifactVersion != curArt.Version ||
			candidate.ContentDigest != curArt.ContentDigest ||
			(candidate.CommitSHA != "" && curArt.CommitSHA != "" && candidate.CommitSHA != curArt.CommitSHA) ||
			candidate.AcceptanceVersion != step.AcceptanceVersion {
			return WorkflowStepAcceptResult{}, &ActionExecError{
				Status:  http.StatusConflict,
				Code:    "stale_review_approval",
				Message: fmt.Sprintf("review %q is bound to v%d/ac%d, which does not match current artifact v%d/ac%d (D148)", candidate.ReviewID, candidate.ArtifactVersion, candidate.AcceptanceVersion, curArt.Version, step.AcceptanceVersion),
			}
		}
		matchedReview = candidate
	}

	// Build bounded mainline handoff summary (summary + verified checks + residual risks +
	// artifact version + source segment ref; NEVER raw intermediate worker chatter!).
	residualRisks := mergeUniqueStrings(curArt.ResidualRisks, req.ExtraResidualRisks)
	unverified := slices.Clone(curArt.UnverifiedItems)
	var checksVerified []string
	reviewSegID := ""
	if matchedReview != nil {
		residualRisks = mergeUniqueStrings(residualRisks, matchedReview.ResidualRisks)
		unverified = mergeUniqueStrings(unverified, matchedReview.UnverifiedItems)
		checksVerified = slices.Clone(matchedReview.ChecksVerified)
		reviewSegID = matchedReview.ReviewSegmentID
	}

	publishAuthorized := req.AuthorizePublish || wf.PublishAuthorized
	boundedSummary := formatBoundedMainlineHandoffSummary(
		wf,
		*step,
		curArt,
		matchedReview,
		strings.TrimSpace(req.SummaryOverride),
		checksVerified,
		residualRisks,
		unverified,
		publishAuthorized,
	)

	targetRef := model.NormalizeBranchRef(req.TargetRef)
	if targetRef == "" {
		targetRef = "main"
	}

	compRes, compErr := e.CompleteTaskDelegation(ctx, caller, DelegationCompletionRequest{
		TaskID:          step.TaskID,
		AttemptID:       step.ActiveAttemptID,
		Epoch:           step.ActiveEpoch,
		TargetRef:       targetRef,
		Summary:         boundedSummary,
		Artifacts:       nonEmptySlice(curArt.ArtifactRef),
		ForceCheckpoint: req.ForceCheckpoint,
		ForceRotate:     req.ForceRotate,
		CompleteTask:    true,
	})
	if compErr != nil {
		return WorkflowStepAcceptResult{}, compErr
	}

	now := e.now().UTC()
	step.Accepted = true
	step.AcceptedVersion = curArt.Version
	if matchedReview != nil {
		step.AcceptedReviewID = matchedReview.ReviewID
	}
	step.AcceptedAt = now
	step.PublishAuthorized = publishAuthorized
	if publishAuthorized {
		step.PublishAuthorizedBy = caller.SourceLabel()
	}
	step.MergedToMain = true
	receiptCopy := compRes.Receipt
	if reviewSegID != "" && !strings.Contains(receiptCopy.Summary, reviewSegID) {
		receiptCopy.Summary = boundedSummary
	}
	step.MergeReceipt = &receiptCopy
	step.MergedResidualRisks = residualRisks
	step.Status = StepStatusCompleted
	step.CompletedAt = now

	// Release workcopy lease cleanly upon accepted completion (keeping archived artifacts).
	if step.WorkCopyLeaseID != "" {
		_, _ = e.ReleaseWorkCopyLease(step.WorkCopyLeaseID, step.ActiveSegmentID, "workflow_step_completed")
	}

	// Update workflow status if all steps are completed.
	allDone := true
	for _, s := range wf.Steps {
		if s.Status != StepStatusCompleted {
			allDone = false
			break
		}
	}
	if allDone {
		wf.Status = WorkflowStatusCompleted
	}
	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return WorkflowStepAcceptResult{}, translateStorageError(err)
	}

	return WorkflowStepAcceptResult{
		Step:              cloneWorkflowStep(*step),
		Task:              compRes.Task,
		AcceptedArtifact:  curArt,
		AcceptedReview:    matchedReview,
		MergeReceipt:      receiptCopy,
		PublishAuthorized: publishAuthorized,
		WorkflowStatus:    wf.Status,
	}, nil
}

// --- Mid-Flight Disconnect, Write-Scene Verification & Cross-Harness Takeover (P3-05 step 3) ---

// HandleWorkflowStepDisconnect records a mid-flight harness disconnect, quota exhaustion,
// or unknown external write on an active workflow step:
//   - Records unknown external writes durably BEFORE sealing (preventing blind replay),
//   - Marks lost workcopy processes as needs_verification (P3-04),
//   - Invokes P2-10 HandleTaskAttemptFailure to record failed combos and seal the old
//     segment via core-checkpoint with ZERO calls to the disconnected/exhausted model.
func (e *Engine) HandleWorkflowStepDisconnect(
	ctx context.Context,
	caller model.CallerIdentity,
	req StepDisconnectRequest,
) (StepDisconnectResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return StepDisconnectResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}

	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return StepDisconnectResult{}, translateStorageError(err)
	}
	if !ok {
		return StepDisconnectResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return StepDisconnectResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}
	if step.Status == StepStatusCompleted || step.Status == StepStatusCancelled {
		return StepDisconnectResult{}, &ActionExecError{Status: http.StatusConflict, Code: "step_terminal", Message: fmt.Sprintf("step %q is already %s", step.StepID, step.Status)}
	}

	now := e.now().UTC()
	var savedOp *model.PendingExternalOp
	if req.UnknownExternalWrite != nil {
		op := *req.UnknownExternalWrite
		if op.Status == "" {
			op.Status = model.PendingOpDispatchedUnverified
		}
		if op.SegmentID == "" {
			op.SegmentID = step.ActiveSegmentID
		}
		_, _, recOp, opErr := e.BeginTaskExternalOp(caller, step.TaskID, step.ActiveAttemptID, op)
		if opErr != nil {
			return StepDisconnectResult{}, opErr
		}
		opCopy := recOp
		savedOp = &opCopy
	}

	var lostLease *model.WorkCopyLease
	if req.MarkWorkCopyLost && step.WorkCopyLeaseID != "" {
		lease, _, lErr := e.ReportWorkCopyProcessLost(step.WorkCopyLeaseID, firstNonEmptyString(req.ErrorText, "harness_disconnected_mid_flight"))
		if lErr != nil {
			return StepDisconnectResult{}, lErr
		}
		lCopy := lease
		lostLease = &lCopy
	}

	errText := firstNonEmptyString(strings.TrimSpace(req.ErrorText), "harness disconnected mid-flight (quota_exhausted)")
	dispatched := req.Dispatched || req.UnknownExternalWrite != nil
	retryResp, rErr := e.HandleTaskAttemptFailure(ctx, caller, step.TaskID, model.TaskRetryRequest{
		AttemptID:  step.ActiveAttemptID,
		ErrorText:  errText,
		Dispatched: dispatched,
	})
	if rErr != nil {
		return StepDisconnectResult{}, rErr
	}

	// Ensure old segment is sealed via core-checkpoint (0 model calls) even when paused in
	// needs_verification so late callbacks from the old attempt are fenced out immediately.
	sealedSegID := step.ActiveSegmentID
	handoffRef := retryResp.HandoffRef
	if sealedSegID != "" {
		if ref := e.sealSegmentCheckpointQuietly(sealedSegID, "harness_disconnect: "+errText); ref != "" {
			handoffRef = ref
		}
		if e.auth != nil {
			e.auth.SealSegment(sealedSegID)
		}
	}

	needsVerify := retryResp.Task.NeedsVerification || req.MarkWorkCopyLost || savedOp != nil
	latestTask := retryResp.Task
	if needsVerify {
		step.Status = StepStatusNeedsVerification
		step.WaitingReason = firstNonEmptyString(retryResp.BlockingReason, "write scene unverified after disconnect; verify before takeover")
		if !latestTask.NeedsVerification && step.TaskID != "" {
			if updatedTask, uErr := e.store.UpdateTaskWithVersion(step.TaskID, nil, caller.SourceLabel(), func(t *model.ManagedTask) error {
				if t.Status == "completed" || t.Status == "cancelled" {
					return storage.ErrTaskTerminal
				}
				t.NeedsVerification = true
				if t.VerificationReason == "" {
					if savedOp != nil {
						t.VerificationReason = "unverified_external_write: " + savedOp.OpID
					} else {
						t.VerificationReason = "workcopy_write_scene_unverified"
					}
				}
				t.Status = "needs_verification"
				t.WaitingReason = step.WaitingReason
				t.AvailableActions = model.ComputeTaskAvailableActions(*t)
				return nil
			}); uErr == nil {
				latestTask = updatedTask
				e.syncTaskCache(updatedTask)
				e.broadcastTaskChanged(updatedTask)
			}
		}
	} else {
		step.Status = StepStatusWaitingTakeover
		step.WaitingReason = firstNonEmptyString(retryResp.BlockingReason, "awaiting Dot cross-harness takeover judgment")
	}
	step.FailureReason = errText

	faultKind := "harness_disconnect"
	if savedOp != nil {
		faultKind = "unknown_external_write"
	}
	appendFaultEventLocked(&wf, WorkflowFaultEvent{
		StepID:     step.StepID,
		TaskID:     step.TaskID,
		Kind:       faultKind,
		Simulated:  req.SimulatedFault,
		Detail:     fmt.Sprintf("%s (sealed=%s, needs_verification=%v)", errText, sealedSegID, needsVerify),
		AttemptID:  step.ActiveAttemptID,
		SegmentID:  sealedSegID,
		OccurredAt: now,
	})

	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return StepDisconnectResult{}, translateStorageError(err)
	}

	return StepDisconnectResult{
		Step:              cloneWorkflowStep(*step),
		Task:              latestTask,
		RetryResponse:     retryResp,
		SealedSegmentID:   sealedSegID,
		HandoffRef:        handoffRef,
		HandoffSource:     "core-checkpoint",
		NeedsVerification: needsVerify,
		PendingOp:         savedOp,
		WorkCopyLease:     lostLease,
	}, nil
}

// VerifyWorkflowStepWriteScene verifies actual working-copy state (P3-04) and unknown
// external write truth (P2-10) before permitting cross-harness takeover or replay.
func (e *Engine) VerifyWorkflowStepWriteScene(
	ctx context.Context,
	caller model.CallerIdentity,
	req StepWriteSceneVerifyRequest,
) (StepWriteSceneVerifyResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return StepWriteSceneVerifyResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}

	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return StepWriteSceneVerifyResult{}, translateStorageError(err)
	}
	if !ok {
		return StepWriteSceneVerifyResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return StepWriteSceneVerifyResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}

	var blocking []string
	var wcReport *model.WorkCopyVerificationReport
	var extRes *model.TaskExternalOpVerifyResponse

	// 1. Verify P3-04 local workcopy scene when requested or currently flagged.
	if step.WorkCopyLeaseID != "" && (req.VerifyWorkCopy || step.Status == StepStatusNeedsVerification) {
		rep, vErr := e.ReverifyWorkCopy(ctx, ReverifyWorkCopyRequest{
			LeaseID:             step.WorkCopyLeaseID,
			Trigger:             "p305_pre_takeover_scene_verify",
			ProcessAliveChecker: req.ProcessAliveChecker,
		})
		if vErr != nil {
			return StepWriteSceneVerifyResult{}, vErr
		}
		repCopy := rep
		wcReport = &repCopy
		if rep.DirectoryMissing || rep.SourceDirectoryMissing {
			blocking = append(blocking, "workcopy_directory_missing")
		} else {
			if _, _, rErr := e.ResolveWorkCopyVerification(
				step.WorkCopyLeaseID,
				caller.SourceLabel(),
				firstNonEmptyString(req.WorkCopyResolution, "verified_write_scene_for_takeover"),
				true,
			); rErr != nil {
				blocking = append(blocking, "workcopy_resolve_failed: "+rErr.Message)
			}
		}
	}

	// 2. Verify pending external writes via P2-10 VerifyTaskExternalOp.
	if req.ExternalOpVerify != nil {
		vReq := *req.ExternalOpVerify
		if req.MarkLocalProcessStopped && vReq.LocalProcessStopped == nil {
			stopped := true
			vReq.LocalProcessStopped = &stopped
		}
		vResp, vErr := e.VerifyTaskExternalOp(ctx, caller, step.TaskID, vReq)
		if vErr != nil {
			return StepWriteSceneVerifyResult{}, vErr
		}
		vCopy := vResp
		extRes = &vCopy
		if vResp.StillLocked {
			blocking = append(blocking, firstNonEmptyString(vResp.Reason, "external_op_still_unverified"))
		}
	}

	// Re-check authoritative task state for any remaining unverified ops or flags.
	task, found, tErr := e.loadTaskAuthoritative(step.TaskID)
	if tErr != nil {
		return StepWriteSceneVerifyResult{}, translateStorageError(tErr)
	}
	if found {
		for _, op := range task.PendingOps {
			if blocked, code := op.BlocksTakeover(); blocked {
				blocking = append(blocking, fmt.Sprintf("%s (%s)", code, op.OpID))
			}
		}
		if len(blocking) == 0 && task.NeedsVerification {
			updatedTask, uErr := e.store.UpdateTaskWithVersion(task.ID, nil, caller.SourceLabel(), func(t *model.ManagedTask) error {
				t.NeedsVerification = false
				t.VerificationReason = ""
				if t.Status == "needs_verification" {
					t.Status = "waiting_judge"
				}
				t.WaitingReason = "write scene verified; ready for Dot takeover judgment"
				t.AvailableActions = model.ComputeTaskAvailableActions(*t)
				return nil
			})
			if uErr == nil {
				task = updatedTask
				e.syncTaskCache(task)
				e.broadcastTaskChanged(task)
			}
		}
	}

	now := e.now().UTC()
	verified := len(blocking) == 0
	if verified {
		step.Status = StepStatusWaitingTakeover
		step.WaitingReason = "write scene verified; awaiting Dot cross-harness takeover"
		appendFaultEventLocked(&wf, WorkflowFaultEvent{
			StepID:     step.StepID,
			TaskID:     step.TaskID,
			Kind:       "write_verified",
			Simulated:  true,
			Detail:     "actual local/external write scene verified prior to takeover",
			AttemptID:  step.ActiveAttemptID,
			SegmentID:  step.ActiveSegmentID,
			OccurredAt: now,
		})
	} else {
		step.Status = StepStatusNeedsVerification
		step.WaitingReason = "write scene verification still blocked: " + strings.Join(blocking, "; ")
	}

	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return StepWriteSceneVerifyResult{}, translateStorageError(err)
	}

	return StepWriteSceneVerifyResult{
		Step:             cloneWorkflowStep(*step),
		Task:             task,
		Verified:         verified,
		StillBlocked:     !verified,
		BlockingReasons:  blocking,
		WorkCopyReport:   wcReport,
		ExternalOpResult: extRes,
	}, nil
}

// TakeoverWorkflowStepCrossHarness orchestrates Dot-judged cross-harness forked takeover
// for a disconnected/failed workflow step:
//   - Enforces parent cancel fence & completed-branch non-rerun guard,
//   - Blocks if write-scene verification is incomplete (no blind replay / concurrent write),
//   - Enforces P2-08 hard autonomous model policy & Dot judge selection via P2-10 TakeoverTask,
//   - Keeps the EXACT SAME single ManagedTask card while appending a new attempt & fork segment,
//   - Guarantees main segment's harness and model selection remain 100% UNCHANGED!
func (e *Engine) TakeoverWorkflowStepCrossHarness(
	ctx context.Context,
	caller model.CallerIdentity,
	req StepCrossHarnessTakeoverRequest,
) (StepCrossHarnessTakeoverResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return StepCrossHarnessTakeoverResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}

	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return StepCrossHarnessTakeoverResult{}, translateStorageError(err)
	}
	if !ok {
		return StepCrossHarnessTakeoverResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	if cancelErr := e.checkWorkflowNotCancelledLocked(wf); cancelErr != nil {
		return StepCrossHarnessTakeoverResult{}, cancelErr
	}

	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return StepCrossHarnessTakeoverResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}
	if step.Status == StepStatusCompleted || step.Status == StepStatusAccepted {
		return StepCrossHarnessTakeoverResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "step_already_completed",
			Message: fmt.Sprintf("step %q is already completed and must not be re-run", step.StepID),
		}
	}
	if step.Status == StepStatusCancelled {
		return StepCrossHarnessTakeoverResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "step_cancelled",
			Message: fmt.Sprintf("step %q is cancelled", step.StepID),
		}
	}
	if wf.AttemptsUsed >= wf.Budget.MaxTotalAttempts {
		return StepCrossHarnessTakeoverResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "budget_exceeded",
			Message: fmt.Sprintf("workflow %q exhausted max_total_attempts budget (%d/%d)", wf.WorkflowID, wf.AttemptsUsed, wf.Budget.MaxTotalAttempts),
		}
	}

	mainHarnessBefore, mainModelBefore := e.inspectMainHarnessModel()

	// Hard write-scene verification gate before invoking TakeoverTask:
	if step.Status == StepStatusNeedsVerification {
		return StepCrossHarnessTakeoverResult{
			Step: cloneWorkflowStep(*step),
			Takeover: model.TaskTakeoverResponse{
				TakenOver:       false,
				Blocked:         true,
				WaitingReason:   firstNonEmptyString(step.WaitingReason, "write_scene_unverified: verify actual writes before takeover"),
				BlockingReasons: []string{"write_scene_unverified"},
			},
			MainHarnessBefore:  mainHarnessBefore,
			MainModelBefore:    mainModelBefore,
			MainHarnessAfter:   mainHarnessBefore,
			MainModelAfter:     mainModelBefore,
			MainModelUnchanged: true,
		}, nil
	}
	if step.WorkCopyLeaseID != "" {
		if lease, okL, lErr := e.GetWorkCopyLease(step.WorkCopyLeaseID); lErr == nil && okL && lease.Status == model.WorktreeLeaseNeedsVerification {
			return StepCrossHarnessTakeoverResult{
				Step: cloneWorkflowStep(*step),
				Takeover: model.TaskTakeoverResponse{
					TakenOver:       false,
					Blocked:         true,
					WaitingReason:   fmt.Sprintf("workcopy lease %s is needs_verification; verify write scene first", lease.LeaseID),
					BlockingReasons: []string{"workcopy_lease_unverified"},
				},
				MainHarnessBefore:  mainHarnessBefore,
				MainModelBefore:    mainModelBefore,
				MainHarnessAfter:   mainHarnessBefore,
				MainModelAfter:     mainModelBefore,
				MainModelUnchanged: true,
			}, nil
		}
	}

	tReq := req.Takeover
	var freshWorkCopy *PrepareWorkCopyResult
	if req.PrepareFreshWorkCopy && strings.TrimSpace(step.WorkspaceDir) != "" {
		provisionalSeg := fmt.Sprintf("pending-takeover-%d", p304WorkDirSeq.Add(1))
		prep, pErr := e.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
			TaskID:                     step.TaskID,
			SegmentID:                  provisionalSeg,
			WorkspaceID:                step.WorkspaceID,
			SourceDir:                  step.WorkspaceDir,
			WritableTargets:            slices.Clone(step.WritableTargets),
			PreferIsolatedDirForNonGit: req.PreferIsolatedDirForNonGit || step.PreferIsolatedDirForNonGit,
			Reason:                     "cross_harness_takeover_isolation",
		})
		if pErr != nil {
			return StepCrossHarnessTakeoverResult{}, pErr
		}
		prepCopy := prep
		freshWorkCopy = &prepCopy
		tReq.WorktreePath = prep.Lease.WorkCopyPath
	}

	takeoverResp, tErr := e.TakeoverTask(ctx, caller, step.TaskID, tReq)
	mainHarnessAfter, mainModelAfter := e.inspectMainHarnessModel()
	mainUnchanged := strings.EqualFold(string(mainHarnessBefore), string(mainHarnessAfter)) &&
		strings.TrimSpace(mainModelBefore) == strings.TrimSpace(mainModelAfter)

	if tErr != nil || !takeoverResp.TakenOver {
		if freshWorkCopy != nil {
			_, _ = e.ReleaseWorkCopyLease(freshWorkCopy.Lease.LeaseID, freshWorkCopy.Lease.SegmentID, "takeover_not_launched")
			if freshWorkCopy.CreatedIsolatedCopy {
				_, _ = e.CleanupOwnedWorkCopy(ctx, CleanupWorkCopyRequest{
					LeaseID:                freshWorkCopy.Lease.LeaseID,
					AllowDiscardUnarchived: true,
					ConfirmReason:          "takeover_rollback_unused_workcopy",
				})
			}
		}
		return StepCrossHarnessTakeoverResult{
			Step:               cloneWorkflowStep(*step),
			Takeover:           takeoverResp,
			MainHarnessBefore:  mainHarnessBefore,
			MainModelBefore:    mainModelBefore,
			MainHarnessAfter:   mainHarnessAfter,
			MainModelAfter:     mainModelAfter,
			MainModelUnchanged: mainUnchanged,
		}, tErr
	}

	now := e.now().UTC()
	if freshWorkCopy != nil && takeoverResp.NewSegment != nil && takeoverResp.NewAttempt != nil {
		if rebound, rErr := e.store.RebindWorkCopyLeaseIdentityAtomic(
			freshWorkCopy.Lease.LeaseID,
			freshWorkCopy.Lease.SegmentID,
			step.TaskID,
			takeoverResp.NewAttempt.ID,
			takeoverResp.NewSegment.SegmentID,
		); rErr == nil {
			freshWorkCopy.Lease = rebound
		}
		step.WorkCopyLeaseID = freshWorkCopy.Lease.LeaseID
		step.WorkCopyPath = freshWorkCopy.Lease.WorkCopyPath
	} else if takeoverResp.NewSegment != nil && takeoverResp.NewSegment.WorkspaceDir != "" {
		step.WorkCopyPath = takeoverResp.NewSegment.WorkspaceDir
	}

	step.Status = StepStatusRunning
	step.ExecutionCount++
	wf.AttemptsUsed++
	step.Harness = takeoverResp.SelectedHarness
	step.Model = takeoverResp.SelectedModel
	step.WaitingReason = ""
	step.FailureReason = ""
	if takeoverResp.NewAttempt != nil {
		step.ActiveAttemptID = takeoverResp.NewAttempt.ID
		step.ActiveEpoch = takeoverResp.NewAttempt.Epoch
	}
	if takeoverResp.NewSegment != nil {
		step.ActiveSegmentID = takeoverResp.NewSegment.SegmentID
	}
	if takeoverResp.Branch != nil {
		step.ActiveBranchRef = takeoverResp.Branch.Ref
	}

	attNo := len(step.AttemptHistory) + 1
	if takeoverResp.NewAttempt != nil && takeoverResp.NewAttempt.AttemptNo > 0 {
		attNo = takeoverResp.NewAttempt.AttemptNo
	}
	step.AttemptHistory = append(step.AttemptHistory, StepAttemptTrace{
		AttemptNo:       attNo,
		AttemptID:       step.ActiveAttemptID,
		Epoch:           step.ActiveEpoch,
		SegmentID:       step.ActiveSegmentID,
		BranchRef:       step.ActiveBranchRef,
		Kind:            "cross_harness_takeover",
		Harness:         step.Harness,
		Model:           step.Model,
		WorkCopyLeaseID: step.WorkCopyLeaseID,
		Reason:          firstNonEmptyString(takeoverResp.JudgmentReason, "dot_cross_harness_takeover"),
		CreatedAt:       now,
	})

	appendFaultEventLocked(&wf, WorkflowFaultEvent{
		StepID:     step.StepID,
		TaskID:     step.TaskID,
		Kind:       "cross_harness_takeover",
		Simulated:  true,
		Detail:     fmt.Sprintf("Dot forked takeover segment %s on %s/%s (main remained %s/%s)", step.ActiveSegmentID, step.Harness, step.Model, mainHarnessAfter, mainModelAfter),
		AttemptID:  step.ActiveAttemptID,
		SegmentID:  step.ActiveSegmentID,
		OccurredAt: now,
	})

	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return StepCrossHarnessTakeoverResult{}, translateStorageError(err)
	}

	return StepCrossHarnessTakeoverResult{
		Step:               cloneWorkflowStep(*step),
		Takeover:           takeoverResp,
		WorkCopy:           freshWorkCopy,
		MainHarnessBefore:  mainHarnessBefore,
		MainModelBefore:    mainModelBefore,
		MainHarnessAfter:   mainHarnessAfter,
		MainModelAfter:     mainModelAfter,
		MainModelUnchanged: mainUnchanged,
	}, nil
}

// --- Mid-Task Master Direct Takeover & Release of Fork Segment (P3-05 step 3) ---

// MasterTakeoverWorkflowStep switches control of a step's active fork segment to master
// with optimistic control-version fencing, pausing automated parent dispatch/merge.
func (e *Engine) MasterTakeoverWorkflowStep(
	caller model.CallerIdentity,
	req MasterStepTakeoverRequest,
) (model.SegmentControlResponse, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return model.SegmentControlResponse{}, translateStorageError(err)
	}
	if !ok {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}
	if strings.TrimSpace(step.ActiveSegmentID) == "" {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusConflict, Code: "segment_missing", Message: fmt.Sprintf("step %q has no active fork segment", step.StepID)}
	}

	expVer := req.ExpectedVersion
	if expVer == nil {
		if node, br, rErr := e.store.ResolveSegmentOrRef(step.ActiveSegmentID); rErr == nil {
			v := segmentControlVersion(br, node)
			expVer = &v
		}
	}

	resp, execErr := e.TakeoverSegment(caller, model.SegmentControlRequest{
		SegmentID:       step.ActiveSegmentID,
		ExpectedVersion: expVer,
		Reason:          firstNonEmptyString(strings.TrimSpace(req.Reason), "master_mid_task_takeover"),
	})
	if execErr != nil {
		return model.SegmentControlResponse{}, execErr
	}

	now := e.now().UTC()
	step.MasterTakenOver = true
	step.MasterTakeoverHistory = append(step.MasterTakeoverHistory, MasterStepTakeoverEvent{
		Action:         "takeover",
		SegmentID:      resp.Segment.SegmentID,
		ControlVersion: resp.Branch.ControlVersion,
		Note:           strings.TrimSpace(req.Reason),
		Timestamp:      now,
	})
	appendFaultEventLocked(&wf, WorkflowFaultEvent{
		StepID:     step.StepID,
		TaskID:     step.TaskID,
		Kind:       "master_takeover",
		Simulated:  false,
		Detail:     fmt.Sprintf("master took over fork segment %s (control v%d)", resp.Segment.SegmentID, resp.Branch.ControlVersion),
		AttemptID:  step.ActiveAttemptID,
		SegmentID:  resp.Segment.SegmentID,
		OccurredAt: now,
	})
	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return model.SegmentControlResponse{}, translateStorageError(err)
	}
	return resp, nil
}

// MasterInjectWorkflowStepPrompt appends a verbatim SpeakerMaster message into the
// step's active fork segment Markdown history without expanding agent scope or changing main's model.
func (e *Engine) MasterInjectWorkflowStepPrompt(
	ctx context.Context,
	caller model.CallerIdentity,
	req MasterStepPromptRequest,
) (model.SegmentMessageResponse, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.SegmentMessageResponse{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return model.SegmentMessageResponse{}, translateStorageError(err)
	}
	if !ok {
		return model.SegmentMessageResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return model.SegmentMessageResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}
	if strings.TrimSpace(step.ActiveSegmentID) == "" {
		return model.SegmentMessageResponse{}, &ActionExecError{Status: http.StatusConflict, Code: "segment_missing", Message: fmt.Sprintf("step %q has no active fork segment", step.StepID)}
	}

	resp, execErr := e.SendSegmentMessage(ctx, caller, model.SegmentMessageRequest{
		SegmentID:       step.ActiveSegmentID,
		Speaker:         model.SpeakerMaster,
		Text:            req.Text,
		ExpectedVersion: req.ExpectedVersion,
	})
	if execErr != nil {
		return model.SegmentMessageResponse{}, execErr
	}

	now := e.now().UTC()
	step.MasterTakeoverHistory = append(step.MasterTakeoverHistory, MasterStepTakeoverEvent{
		Action:         "prompt",
		SegmentID:      resp.Segment.SegmentID,
		ControlVersion: resp.Branch.ControlVersion,
		MessageID:      resp.Message.ID,
		Note:           strings.TrimSpace(req.Text),
		Timestamp:      now,
	})
	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return model.SegmentMessageResponse{}, translateStorageError(err)
	}
	return resp, nil
}

// MasterReleaseWorkflowStep hands control of the fork segment back to Dot, syncing
// master's latest mid-task requirements back to the single task card and invalidating
// any pre-existing review approvals predating the updated requirement (D148).
func (e *Engine) MasterReleaseWorkflowStep(
	caller model.CallerIdentity,
	req MasterStepReleaseRequest,
) (model.SegmentControlResponse, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return model.SegmentControlResponse{}, translateStorageError(err)
	}
	if !ok {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}
	step := findWorkflowStep(&wf, req.StepID)
	if step == nil {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusNotFound, Code: "step_not_found", Message: fmt.Sprintf("step %q not found", req.StepID)}
	}
	if strings.TrimSpace(step.ActiveSegmentID) == "" {
		return model.SegmentControlResponse{}, &ActionExecError{Status: http.StatusConflict, Code: "segment_missing", Message: fmt.Sprintf("step %q has no active fork segment", step.StepID)}
	}

	expVer := req.ExpectedVersion
	if expVer == nil {
		if node, br, rErr := e.store.ResolveSegmentOrRef(step.ActiveSegmentID); rErr == nil {
			v := segmentControlVersion(br, node)
			expVer = &v
		}
	}

	resp, execErr := e.ReleaseSegment(caller, model.SegmentControlRequest{
		SegmentID:       step.ActiveSegmentID,
		ExpectedVersion: expVer,
		Controller:      firstNonEmptyString(strings.TrimSpace(req.Controller), "dot"),
		TaskNote:        strings.TrimSpace(req.TaskNote),
	})
	if execErr != nil {
		return model.SegmentControlResponse{}, execErr
	}

	now := e.now().UTC()
	step.MasterTakenOver = false
	note := strings.TrimSpace(req.TaskNote)
	if note == "" && resp.Task != nil {
		note = strings.TrimSpace(resp.Task.ProgressNote)
	}
	if note != "" {
		step.AcceptanceVersion++
		if !slices.Contains(step.AcceptanceCriteria, note) {
			step.AcceptanceCriteria = append(step.AcceptanceCriteria, note)
		}
		invalidatePriorReviewsLocked(step, "master_takeover_requirements_updated", now)
	}
	step.MasterTakeoverHistory = append(step.MasterTakeoverHistory, MasterStepTakeoverEvent{
		Action:         "release",
		SegmentID:      resp.Segment.SegmentID,
		ControlVersion: resp.Branch.ControlVersion,
		Note:           note,
		Timestamp:      now,
	})
	wf.UpdatedAt = now
	if err := e.saveWorkflowLocked(wf); err != nil {
		return model.SegmentControlResponse{}, translateStorageError(err)
	}
	return resp, nil
}

// --- Scoped Parent Cancellation (P3-05 step 1, V3-05) ---

// CancelWorkflow cancels a parent workflow and stops ALL subsequent child dispatches,
// optionally preserving already-completed branches and honoring any branch whose verified
// completion raced ahead of cancellation (plan/p3-local-tasks/README.md).
func (e *Engine) CancelWorkflow(
	ctx context.Context,
	caller model.CallerIdentity,
	req WorkflowCancelRequest,
) (WorkflowCancelOutcome, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return WorkflowCancelOutcome{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}

	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(req.WorkflowID)
	if err != nil {
		return WorkflowCancelOutcome{}, translateStorageError(err)
	}
	if !ok {
		return WorkflowCancelOutcome{}, &ActionExecError{Status: http.StatusNotFound, Code: "workflow_not_found", Message: fmt.Sprintf("workflow %q not found", req.WorkflowID)}
	}

	preserveCompleted := true
	if req.PreserveCompletedBranches != nil {
		preserveCompleted = *req.PreserveCompletedBranches
	}
	reason := firstNonEmptyString(strings.TrimSpace(req.Reason), "parent_workflow_cancelled")
	now := e.now().UTC()

	outcome := WorkflowCancelOutcome{
		WorkflowID:                wf.WorkflowID,
		Reason:                    reason,
		PreserveCompletedBranches: preserveCompleted,
		CancelledAt:               now,
	}

	// Mark workflow cancelled FIRST so concurrent dispatches are fenced out immediately.
	wf.Status = WorkflowStatusCancelled

	for _, step := range wf.Steps {
		switch step.Status {
		case StepStatusCompleted, StepStatusAccepted:
			if preserveCompleted {
				outcome.PreservedCompletedSteps = append(outcome.PreservedCompletedSteps, step.StepID)
				continue
			}
			// Even if PreserveCompletedBranches is false, never erase a verified completed task's
			// terminal evidence on Core; record it in CompletedBeforeCancel.
			outcome.CompletedBeforeCancel = append(outcome.CompletedBeforeCancel, step.StepID)
			continue

		case StepStatusPending:
			step.Status = StepStatusCancelled
			step.WaitingReason = "skipped_due_to_parent_cancel: " + reason
			step.CancelledAt = now
			outcome.SkippedPendingSteps = append(outcome.SkippedPendingSteps, step.StepID)

		case StepStatusCancelled:
			continue

		default:
			// Active/running/reviewing/rework/waiting step: cancel active segments, review
			// segments, wait tickets, and managed task (respecting cancel-vs-completion race).
			if step.ActiveSegmentID != "" {
				_, _ = e.CancelSegment(caller, model.SegmentControlRequest{
					SegmentID: step.ActiveSegmentID,
					Reason:    reason,
				})
			}
			for i := range step.Reviews {
				if step.Reviews[i].Verdict == ReviewVerdictPending && step.Reviews[i].ReviewSegmentID != "" {
					_, _ = e.CancelSegment(caller, model.SegmentControlRequest{
						SegmentID: step.Reviews[i].ReviewSegmentID,
						Reason:    reason,
					})
					step.Reviews[i].Verdict = ReviewVerdictStale
					step.Reviews[i].Invalidated = true
					step.Reviews[i].InvalidatedReason = "workflow_cancelled"
					step.Reviews[i].InvalidatedAt = now
				}
			}
			if step.TaskID != "" {
				e.cancelWaitTicketsForOwner(step.TaskID, step.ActiveSegmentID, reason)
				_, cErr := e.CancelTaskManaged(ctx, caller, step.TaskID, model.TaskCancelRequest{
					Reason: reason,
				})
				if cErr != nil && cErr.Code == "task_already_completed" {
					// Cancel raced with verified completion: preserve completed evidence!
					step.Status = StepStatusCompleted
					outcome.CompletedBeforeCancel = append(outcome.CompletedBeforeCancel, step.StepID)
					continue
				}
			}
			step.Status = StepStatusCancelled
			step.WaitingReason = "cancelled_with_parent: " + reason
			step.CancelledAt = now
			outcome.CancelledActiveSteps = append(outcome.CancelledActiveSteps, step.StepID)
		}
	}

	if wf.ParentTaskID != "" {
		if _, cErr := e.CancelTaskManaged(ctx, caller, wf.ParentTaskID, model.TaskCancelRequest{
			Reason: reason,
		}); cErr == nil {
			outcome.ParentTaskCancelled = true
		}
	}

	outcomeCopy := outcome
	wf.CancelOutcome = &outcomeCopy
	appendFaultEventLocked(&wf, WorkflowFaultEvent{
		Kind:       "workflow_cancelled",
		Simulated:  false,
		Detail:     fmt.Sprintf("cancelled parent workflow (%s); preserved=%v, active_cancelled=%v, skipped=%v", reason, outcome.PreservedCompletedSteps, outcome.CancelledActiveSteps, outcome.SkippedPendingSteps),
		OccurredAt: now,
	})
	wf.UpdatedAt = now

	if err := e.saveWorkflowLocked(wf); err != nil {
		return WorkflowCancelOutcome{}, translateStorageError(err)
	}
	return outcome, nil
}

// --- Inspection & D158 Boundary Reporting ---

// GetWorkflowPlan returns a defensive copy of the persisted WorkflowPlan.
func (e *Engine) GetWorkflowPlan(workflowID string) (WorkflowPlan, bool, error) {
	if err := e.ensureRunning(); err != nil {
		return WorkflowPlan{}, false, err
	}
	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()
	wf, ok, err := e.loadWorkflowLocked(workflowID)
	if err != nil || !ok {
		return WorkflowPlan{}, ok, err
	}
	return cloneWorkflowPlan(wf), true, nil
}

// BuildP305BoundaryReport explicitly separates local mock-ACP / fault-injection verification
// from real ACP harness execution paths that remain 待实测 per D158 & V3-05.
func (e *Engine) BuildP305BoundaryReport(wf *WorkflowPlan) P305BoundaryReport {
	var faultKinds []string
	if wf != nil {
		for _, ev := range wf.FaultReplayLog {
			if ev.Simulated && !slices.Contains(faultKinds, ev.Kind) {
				faultKinds = append(faultKinds, ev.Kind)
			}
		}
	}
	sort.Strings(faultKinds)
	return P305BoundaryReport{
		VerificationMode:        P305MockVerificationMode,
		MockACPVerified:         true,
		SimulatedFaultsIsolated: true,
		SimulatedFaultKinds:     faultKinds,
		RealACPExecutionPaths: []P305PendingRealPath{
			{
				PathID:      "real_acp_delegation_review_takeover",
				Description: "Real ACP harness login, live concurrent worker + independent reviewer subprocesses, and real cross-harness takeover on owner machine",
				Status:      P305PendingRealACPStatus,
			},
			{
				PathID:      "real_acp_mid_flight_disconnect_recovery",
				Description: "Real network/quota disconnect with live remote PR/Git verification against external services",
				Status:      P305PendingRealACPStatus,
			},
		},
		Note: "Per D158 & V3-05, development-phase E2E verification uses protocol-shaped mock ACP drivers, isolated temp git worktrees, and explicit fault injection; real ACP execution paths are listed separately as 待实测.",
	}
}

// InspectWorkflow returns an authoritative end-to-end trace snapshot combining the
// persisted workflow plan, ManagedTask cards, TaskAttempt histories, active segments,
// main model configuration, and the D158 verification boundary report.
func (e *Engine) InspectWorkflow(workflowID string) (WorkflowInspectionReport, error) {
	if err := e.ensureRunning(); err != nil {
		return WorkflowInspectionReport{}, err
	}
	unlock := globalP305Locks.lock(e.p305LockKey())
	defer unlock()

	wf, ok, err := e.loadWorkflowLocked(workflowID)
	if err != nil {
		return WorkflowInspectionReport{}, err
	}
	if !ok {
		return WorkflowInspectionReport{}, storage.ErrNotFound
	}

	var parentTask *model.ManagedTask
	if wf.ParentTaskID != "" {
		if t, found, tErr := e.loadTaskAuthoritative(wf.ParentTaskID); tErr == nil && found {
			cp := t
			parentTask = &cp
		}
	}

	stepInfos := make([]WorkflowStepInspection, 0, len(wf.Steps))
	for _, s := range wf.Steps {
		info := WorkflowStepInspection{
			Step: cloneWorkflowStep(*s),
		}
		if s.TaskID != "" {
			if t, found, tErr := e.loadTaskAuthoritative(s.TaskID); tErr == nil && found {
				cp := t
				info.Task = &cp
			}
			if atts, aErr := e.store.ListTaskAttempts(s.TaskID); aErr == nil {
				info.Attempts = atts
			}
		}
		if s.ActiveSegmentID != "" {
			if seg, _, sErr := e.store.ResolveSegmentOrRef(s.ActiveSegmentID); sErr == nil {
				cp := seg
				info.ActiveSegment = &cp
			}
		}
		stepInfos = append(stepInfos, info)
	}

	mainH, mainM := e.inspectMainHarnessModel()
	return WorkflowInspectionReport{
		Plan:        cloneWorkflowPlan(wf),
		ParentTask:  parentTask,
		Steps:       stepInfos,
		MainHarness: mainH,
		MainModel:   mainM,
		Boundary:    e.BuildP305BoundaryReport(&wf),
	}, nil
}

// --- Internal Helpers ---

func (e *Engine) p305LockKey() string {
	cfg := e.getConfig()
	if strings.TrimSpace(cfg.DataDir) != "" {
		return "p305:" + cfg.DataDir
	}
	return "p305:" + e.InstanceID()
}

func (e *Engine) loadWorkflowLocked(workflowID string) (WorkflowPlan, bool, error) {
	id := strings.TrimSpace(workflowID)
	if id == "" {
		return WorkflowPlan{}, false, nil
	}
	var wf WorkflowPlan
	ok, err := e.store.GetMetaJSON(p305WorkflowKeyPrefix+id, &wf)
	if err != nil || !ok {
		return WorkflowPlan{}, ok, err
	}
	return wf, true, nil
}

func (e *Engine) saveWorkflowLocked(wf WorkflowPlan) error {
	if err := e.store.SetMetaJSON(p305WorkflowKeyPrefix+wf.WorkflowID, wf); err != nil {
		return err
	}
	var ids []string
	_, _ = e.store.GetMetaJSON(p305WorkflowIndexKey, &ids)
	if !slices.Contains(ids, wf.WorkflowID) {
		ids = append(ids, wf.WorkflowID)
		_ = e.store.SetMetaJSON(p305WorkflowIndexKey, ids)
	}
	return nil
}

func (e *Engine) checkWorkflowNotCancelledLocked(wf WorkflowPlan) *ActionExecError {
	if wf.Status == WorkflowStatusCancelled {
		return &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "workflow_cancelled",
			Message: fmt.Sprintf("workflow %q is cancelled; no subsequent child actions may be dispatched", wf.WorkflowID),
		}
	}
	if wf.ParentTaskID != "" {
		if t, found, err := e.loadTaskAuthoritative(wf.ParentTaskID); err == nil && found {
			if t.Status == "cancelled" || t.Status == "cancelling" || t.Cancelling {
				return &ActionExecError{
					Status:  http.StatusConflict,
					Code:    "parent_task_cancelled",
					Message: fmt.Sprintf("parent task %q is %s; no subsequent child actions may be dispatched", t.ID, t.Status),
				}
			}
		}
	}
	return nil
}

func (e *Engine) inspectMainHarnessModel() (model.HarnessKind, string) {
	cfg := e.getConfig()
	h := cfg.Harness.Kind
	m := cfg.Harness.Model
	if e.store != nil {
		if mainNode, _, err := e.store.ResolveSegmentOrRef("main"); err == nil {
			h = firstNonEmptyHarness(mainNode.ActualHarness, mainNode.Harness, h)
			m = firstNonEmptyString(mainNode.ActualModel, mainNode.Model, m)
		}
	}
	return h, m
}

func findWorkflowStep(wf *WorkflowPlan, stepID string) *WorkflowStepState {
	target := strings.TrimSpace(stepID)
	for _, s := range wf.Steps {
		if s.StepID == target {
			return s
		}
	}
	return nil
}

func workflowStepDepsSatisfied(wf *WorkflowPlan, step *WorkflowStepState) bool {
	for _, depID := range step.DependsOn {
		dep := findWorkflowStep(wf, depID)
		if dep == nil {
			return false
		}
		if dep.Status != StepStatusCompleted && dep.Status != StepStatusAccepted {
			return false
		}
	}
	return true
}

func countActiveWorkflowSteps(wf *WorkflowPlan) int {
	n := 0
	for _, s := range wf.Steps {
		switch s.Status {
		case StepStatusRunning, StepStatusAwaitingReview, StepStatusReworkRequired, StepStatusNeedsVerification, StepStatusWaitingTakeover:
			n++
		}
	}
	return n
}

func currentStepArtifact(step *WorkflowStepState) (StepArtifactVersion, bool) {
	if step == nil || len(step.Artifacts) == 0 || step.CurrentArtifactVersion <= 0 {
		return StepArtifactVersion{}, false
	}
	for i := len(step.Artifacts) - 1; i >= 0; i-- {
		if step.Artifacts[i].Version == step.CurrentArtifactVersion {
			return step.Artifacts[i], true
		}
	}
	return step.Artifacts[len(step.Artifacts)-1], true
}

func invalidatePriorReviewsLocked(step *WorkflowStepState, reason string, now time.Time) {
	for i := range step.Reviews {
		if !step.Reviews[i].Invalidated {
			step.Reviews[i].Invalidated = true
			step.Reviews[i].InvalidatedReason = reason
			step.Reviews[i].InvalidatedAt = now
		}
	}
}

func appendFaultEventLocked(wf *WorkflowPlan, ev WorkflowFaultEvent) {
	if ev.EventID == "" {
		ev.EventID = fmt.Sprintf("flt-%06d", p305FaultSeq.Add(1))
	}
	wf.FaultReplayLog = append(wf.FaultReplayLog, ev)
}

// detectDAGCycle runs deterministic 3-color DFS over adj and returns the exact cycle
// path (e.g. ["A", "B", "C", "A"]) when a cycle exists, or nil when acyclic.
func detectDAGCycle(adj map[string][]string) []string {
	const (
		colorUnvisited = 0
		colorVisiting  = 1
		colorVisited   = 2
	)
	nodes := make([]string, 0, len(adj))
	seen := make(map[string]struct{}, len(adj))
	for k, deps := range adj {
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			nodes = append(nodes, k)
		}
		for _, d := range deps {
			if _, ok := seen[d]; !ok {
				seen[d] = struct{}{}
				nodes = append(nodes, d)
			}
		}
	}
	sort.Strings(nodes)

	color := make(map[string]int, len(nodes))
	stack := make([]string, 0, len(nodes))
	pos := make(map[string]int, len(nodes))

	var dfs func(u string) []string
	dfs = func(u string) []string {
		color[u] = colorVisiting
		pos[u] = len(stack)
		stack = append(stack, u)

		neighbors := slices.Clone(adj[u])
		sort.Strings(neighbors)
		for _, v := range neighbors {
			if color[v] == colorVisiting {
				cycle := append([]string{}, stack[pos[v]:]...)
				cycle = append(cycle, v)
				return cycle
			}
			if color[v] == colorUnvisited {
				if c := dfs(v); len(c) > 0 {
					return c
				}
			}
		}

		stack = stack[:len(stack)-1]
		delete(pos, u)
		color[u] = colorVisited
		return nil
	}

	for _, n := range nodes {
		if color[n] == colorUnvisited {
			if c := dfs(n); len(c) > 0 {
				return c
			}
		}
	}
	return nil
}

func computeArtifactContentDigest(stepID string, ver int, commitSHA, artifactRef string, changedFiles []string, unifiedDiff, summary string) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "step=%s\nver=%d\ncommit=%s\nref=%s\n", stepID, ver, strings.TrimSpace(commitSHA), strings.TrimSpace(artifactRef))
	sortedFiles := slices.Clone(changedFiles)
	sort.Strings(sortedFiles)
	for _, f := range sortedFiles {
		_, _ = fmt.Fprintf(h, "file=%s\n", f)
	}
	_, _ = fmt.Fprintf(h, "diff=%s\nsummary=%s\n", unifiedDiff, strings.TrimSpace(summary))
	return hex.EncodeToString(h.Sum(nil))
}

func formatIndependentReviewBrief(wf WorkflowPlan, step WorkflowStepState, art StepArtifactVersion, reviewID, extraInstructions string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Independent Review [%s] for Workflow %s / Step %s (%s)\n", reviewID, wf.WorkflowID, step.StepID, step.Title)
	fmt.Fprintf(&b, "Bound Artifact Version: v%d (ref=%s, commit=%s, digest=%s)\n",
		art.Version, art.ArtifactRef, firstNonEmptyString(art.CommitSHA, "n/a"), art.ContentDigest[:min(16, len(art.ContentDigest))])
	fmt.Fprintf(&b, "Acceptance Version: v%d\n", step.AcceptanceVersion)
	if len(step.AcceptanceCriteria) > 0 {
		b.WriteString("Acceptance Criteria:\n")
		for _, ac := range step.AcceptanceCriteria {
			fmt.Fprintf(&b, "- %s\n", ac)
		}
	}
	if len(art.ChangedFiles) > 0 {
		fmt.Fprintf(&b, "Changed Files: %s\n", strings.Join(art.ChangedFiles, ", "))
	}
	fmt.Fprintf(&b, "Tests Passed: %v\n", art.TestsPassed)
	if strings.TrimSpace(art.Summary) != "" {
		fmt.Fprintf(&b, "Artifact Summary: %s\n", art.Summary)
	}
	if wf.AnchorMasterMsgID != "" || wf.AnchorMasterText != "" {
		fmt.Fprintf(&b, "Master Anchor [%s]: %s\n", wf.AnchorMasterMsgID, wf.AnchorMasterText)
	}
	if strings.TrimSpace(extraInstructions) != "" {
		fmt.Fprintf(&b, "Review Focus: %s\n", strings.TrimSpace(extraInstructions))
	}
	b.WriteString("Scope Notice: Read-only independent review fork. Evaluate the bound artifact version only; do not self-accept or modify tasks.")
	return strings.TrimSpace(b.String())
}

func formatReviewSealSummary(rec StepReviewRecord) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Independent Review %s [verdict=%s, artifact=v%d, commit=%s, ac=v%d]",
		rec.ReviewID, rec.Verdict, rec.ArtifactVersion, firstNonEmptyString(shortSHA(rec.CommitSHA), "n/a"), rec.AcceptanceVersion)
	if rec.Summary != "" {
		fmt.Fprintf(&b, "\nSummary: %s", rec.Summary)
	}
	if len(rec.Findings) > 0 {
		fmt.Fprintf(&b, "\nFindings: %s", strings.Join(rec.Findings, "; "))
	}
	if len(rec.ResidualRisks) > 0 {
		fmt.Fprintf(&b, "\nResidual Risks: %s", strings.Join(rec.ResidualRisks, "; "))
	}
	if len(rec.UnverifiedItems) > 0 {
		fmt.Fprintf(&b, "\nUnverified: %s", strings.Join(rec.UnverifiedItems, "; "))
	}
	return strings.TrimSpace(b.String())
}

func formatBoundedMainlineHandoffSummary(
	wf WorkflowPlan,
	step WorkflowStepState,
	art StepArtifactVersion,
	review *StepReviewRecord,
	summaryOverride string,
	checksVerified []string,
	residualRisks []string,
	unverified []string,
	publishAuthorized bool,
) string {
	var b strings.Builder
	summary := firstNonEmptyString(summaryOverride, art.Summary, fmt.Sprintf("Step %s (%s) accepted on artifact v%d.", step.StepID, step.Title, art.Version))
	fmt.Fprintf(&b, "[Workflow %s / Step %s / Task %s] %s", wf.WorkflowID, step.StepID, step.TaskID, summary)
	fmt.Fprintf(&b, "\nArtifact: v%d (%s, commit=%s, digest=%s)", art.Version, art.ArtifactRef, firstNonEmptyString(shortSHA(art.CommitSHA), "n/a"), art.ContentDigest[:min(12, len(art.ContentDigest))])
	if review != nil {
		fmt.Fprintf(&b, "\nIndependent Review: %s approved (review_segment=%s)", review.ReviewID, review.ReviewSegmentID)
	}
	if len(checksVerified) > 0 {
		fmt.Fprintf(&b, "\nVerified Checks: %s", strings.Join(checksVerified, "; "))
	}
	if len(residualRisks) > 0 {
		fmt.Fprintf(&b, "\nResidual Risks: %s", strings.Join(residualRisks, "; "))
	} else {
		b.WriteString("\nResidual Risks: none reported")
	}
	if len(unverified) > 0 {
		fmt.Fprintf(&b, "\nUnverified: %s", strings.Join(unverified, "; "))
	}
	if publishAuthorized {
		b.WriteString("\nPublish Status: authorized")
	} else {
		b.WriteString("\nPublish Status: pending_master_authorization (stopped in checkable state)")
	}
	fmt.Fprintf(&b, "\nSource Segment Ref: %s", step.ActiveSegmentID)
	return strings.TrimSpace(b.String())
}

func cleanStringSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" && !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

func mergeUniqueStrings(a, b []string) []string {
	out := cleanStringSlice(a)
	for _, s := range b {
		if t := strings.TrimSpace(s); t != "" && !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

func nonEmptySlice(s string) []string {
	if t := strings.TrimSpace(s); t != "" {
		return []string{t}
	}
	return nil
}

func cloneWorkflowStep(s WorkflowStepState) WorkflowStepState {
	raw, err := json.Marshal(s)
	if err != nil {
		return s
	}
	var out WorkflowStepState
	if err := json.Unmarshal(raw, &out); err != nil {
		return s
	}
	return out
}

func cloneWorkflowPlan(p WorkflowPlan) WorkflowPlan {
	raw, err := json.Marshal(p)
	if err != nil {
		return p
	}
	var out WorkflowPlan
	if err := json.Unmarshal(raw, &out); err != nil {
		return p
	}
	return out
}
