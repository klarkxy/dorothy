package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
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
	p305SeqKeyPrefix      = "p305:seq:"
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
	ReviewID              string             `json:"review_id"`
	StepID                string             `json:"step_id"`
	TaskID                string             `json:"task_id"`
	ArtifactVersion       int                `json:"artifact_version"`
	ArtifactID            string             `json:"artifact_id,omitempty"`
	CommitSHA             string             `json:"commit_sha,omitempty"`
	ContentDigest         string             `json:"content_digest"`
	AcceptanceVersion     int                `json:"acceptance_version"`
	ReviewSegmentID       string             `json:"review_segment_id"`
	ReviewBranchRef       string             `json:"review_branch_ref,omitempty"`
	ReviewAttemptID       string             `json:"review_attempt_id,omitempty"`
	ReviewerHarness       model.HarnessKind  `json:"reviewer_harness,omitempty"`
	ReviewerModel         string             `json:"reviewer_model,omitempty"`
	VisibleDorothyActions []model.ActionName `json:"visible_dorothy_actions,omitempty"`
	Verdict               StepReviewVerdict  `json:"verdict"`
	Summary               string             `json:"summary,omitempty"`
	Findings              []string           `json:"findings,omitempty"`
	ResidualRisks         []string           `json:"residual_risks,omitempty"`
	ChecksVerified        []string           `json:"checks_verified,omitempty"`
	UnverifiedItems       []string           `json:"unverified_items,omitempty"`
	HandoffRef            string             `json:"handoff_ref,omitempty"`
	Invalidated           bool               `json:"invalidated,omitempty"`
	InvalidatedReason     string             `json:"invalidated_reason,omitempty"`
	InvalidatedAt         time.Time          `json:"invalidated_at,omitempty"`
	CreatedAt             time.Time          `json:"created_at"`
	CompletedAt           time.Time          `json:"completed_at,omitempty"`
}

// UnmarshalJSON preserves legacy visible_doro_actions records persisted before
// the CLI rename to dorothy.
func (r *StepReviewRecord) UnmarshalJSON(data []byte) error {
	type stepReviewRecordAlias StepReviewRecord
	var aux struct {
		stepReviewRecordAlias
		LegacyVisibleDoroActions []model.ActionName `json:"visible_doro_actions,omitempty"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*r = StepReviewRecord(aux.stepReviewRecordAlias)
	if len(r.VisibleDorothyActions) == 0 && len(aux.LegacyVisibleDoroActions) > 0 {
		r.VisibleDorothyActions = aux.LegacyVisibleDoroActions
	}
	return nil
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
// preserved completed branches, cancelled active/waiting branches, skipped pending branches,
// and branches whose verified completion beat the cancel race.
type WorkflowCancelOutcome struct {
	WorkflowID                string    `json:"workflow_id"`
	Reason                    string    `json:"reason"`
	PreserveCompletedBranches bool      `json:"preserve_completed_branches"`
	PreservedCompletedSteps   []string  `json:"preserved_completed_steps,omitempty"`
	CompletedBeforeCancel     []string  `json:"completed_before_cancel,omitempty"`
	CancelledActiveSteps      []string  `json:"cancelled_active_steps,omitempty"`
	SkippedPendingSteps       []string  `json:"skipped_pending_steps,omitempty"`
	CancelledWaitingTaskIDs   []string  `json:"cancelled_waiting_task_ids,omitempty"`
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
	Review                StepReviewRecord     `json:"review"`
	Segment               model.SegmentNode    `json:"segment"`
	Branch                model.BranchRefState `json:"branch"`
	Grant                 *SegmentAttemptGrant `json:"-"`
	VisibleDorothyActions []model.ActionName   `json:"visible_dorothy_actions"`
	ReviewBrief           string               `json:"review_brief"`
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
	WorkflowID           string                   `json:"workflow_id"`
	StepID               string                   `json:"step_id"`
	ErrorText            string                   `json:"error_text"`
	Dispatched           bool                     `json:"dispatched,omitempty"`
	MarkWorkCopyLost     bool                     `json:"mark_work_copy_lost,omitempty"`
	UnknownExternalWrite *model.PendingExternalOp `json:"unknown_external_write,omitempty"`
	SimulatedFault       bool                     `json:"simulated_fault,omitempty"`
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
// plan under Core guardrails (acyclic DAG, max depth, budget, scoped cancellation) using
// persistent, crash/restart-safe ID allocation.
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
		allocID, sErr := e.nextP305WorkflowIDLocked()
		if sErr != nil {
			return WorkflowPlan{}, translateStorageError(sErr)
		}
		wfID = allocID
	} else if existing, ok, gErr := e.loadWorkflowLocked(wfID); gErr == nil && ok && existing.WorkflowID != "" {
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
		adj[s.StepID] = append(adj[s.StepID], s.DependsOn...)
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

// --- Scoped Parent Cancellation (P3-05 step 1, V3-05) ---

// CancelWorkflow cancels a parent workflow and stops ALL subsequent child dispatches,
// cleaning up ALL persisted child tasks, segments, wait tickets, and leases (including
// pending steps that received a persisted waiting child TaskID!), while optionally
// preserving already-completed branches and honoring completion-vs-cancel races.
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
			// Even if the step stayed Pending (e.g., delegation parked in Waiting: true with a
			// persisted blocked child TaskID & WaitTicket), ALWAYS clean up the persisted child
			// task, wait tickets, and any bound workcopy lease!
			if step.TaskID != "" {
				e.cancelWaitTicketsForOwner(step.TaskID, step.ActiveSegmentID, reason)
				_, cErr := e.CancelTaskManaged(ctx, caller, step.TaskID, model.TaskCancelRequest{
					Reason: reason,
				})
				if cErr != nil && cErr.Code == "task_already_completed" {
					step.Status = StepStatusCompleted
					outcome.CompletedBeforeCancel = append(outcome.CompletedBeforeCancel, step.StepID)
					continue
				}
				outcome.CancelledWaitingTaskIDs = append(outcome.CancelledWaitingTaskIDs, step.TaskID)
			}
			if step.WorkCopyLeaseID != "" {
				_, _ = e.ReleaseWorkCopyLease(step.WorkCopyLeaseID, step.ActiveSegmentID, reason)
			}
			step.Status = StepStatusCancelled
			step.WaitingReason = "skipped_due_to_parent_cancel: " + reason
			step.CancelledAt = now
			outcome.SkippedPendingSteps = append(outcome.SkippedPendingSteps, step.StepID)

		case StepStatusCancelled:
			continue

		default:
			// Active/running/reviewing/rework/waiting step: cancel active segments, review
			// segments, wait tickets, workcopy lease, and managed task (respecting cancel-vs-completion race).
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
			if step.WorkCopyLeaseID != "" {
				_, _ = e.ReleaseWorkCopyLease(step.WorkCopyLeaseID, step.ActiveSegmentID, reason)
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
		e.cancelWaitTicketsForOwner(wf.ParentTaskID, "", reason)
		if _, cErr := e.CancelTaskManaged(ctx, caller, wf.ParentTaskID, model.TaskCancelRequest{
			Reason: reason,
		}); cErr == nil {
			outcome.ParentTaskCancelled = true
		}
	}

	outcomeCopy := outcome
	wf.CancelOutcome = &outcomeCopy
	e.appendFaultEventLocked(&wf, WorkflowFaultEvent{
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
	slices.Sort(faultKinds)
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

// --- Persistent Sequence Allocation & Internal Helpers ---

func (e *Engine) p305LockKey() string {
	cfg := e.getConfig()
	if strings.TrimSpace(cfg.DataDir) != "" {
		return "p305:" + cfg.DataDir
	}
	return "p305:" + e.InstanceID()
}

// nextP305SeqLocked allocates a monotonically increasing, bbolt-persisted sequence number
// for kind ("workflow" | "review" | "fault") so IDs NEVER collide across Engine restarts.
func (e *Engine) nextP305SeqLocked(kind string) (uint64, error) {
	key := p305SeqKeyPrefix + kind
	var cur uint64
	_, err := e.store.GetMetaJSON(key, &cur)
	if err != nil {
		return 0, err
	}
	next := cur + 1
	if err := e.store.SetMetaJSON(key, next); err != nil {
		return 0, err
	}
	return next, nil
}

func (e *Engine) nextP305WorkflowIDLocked() (string, error) {
	for {
		seq, err := e.nextP305SeqLocked("workflow")
		if err != nil {
			return "", err
		}
		cand := fmt.Sprintf("wf-%06d", seq)
		if existing, ok, gErr := e.loadWorkflowLocked(cand); gErr == nil && ok && existing.WorkflowID != "" {
			continue
		}
		return cand, nil
	}
}

func (e *Engine) nextP305ReviewIDLocked(step *WorkflowStepState) (string, error) {
	for {
		seq, err := e.nextP305SeqLocked("review")
		if err != nil {
			return "", err
		}
		cand := fmt.Sprintf("rev-%06d", seq)
		collision := false
		if step != nil {
			for _, existing := range step.Reviews {
				if existing.ReviewID == cand {
					collision = true
					break
				}
			}
		}
		if !collision {
			return cand, nil
		}
	}
}

func (e *Engine) appendFaultEventLocked(wf *WorkflowPlan, ev WorkflowFaultEvent) {
	if ev.EventID == "" {
		if seq, err := e.nextP305SeqLocked("fault"); err == nil {
			ev.EventID = fmt.Sprintf("flt-%06d", seq)
		} else {
			ev.EventID = fmt.Sprintf("flt-%06d", len(wf.FaultReplayLog)+1)
		}
	}
	wf.FaultReplayLog = append(wf.FaultReplayLog, ev)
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

func isStepCountedActive(st WorkflowStepStatus) bool {
	switch st {
	case StepStatusRunning, StepStatusAwaitingReview, StepStatusReworkRequired, StepStatusNeedsVerification, StepStatusWaitingTakeover:
		return true
	default:
		return false
	}
}

func countActiveWorkflowSteps(wf *WorkflowPlan) int {
	n := 0
	for _, s := range wf.Steps {
		if isStepCountedActive(s.Status) {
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
	slices.Sort(nodes)

	color := make(map[string]int, len(nodes))
	stack := make([]string, 0, len(nodes))
	pos := make(map[string]int, len(nodes))

	var dfs func(u string) []string
	dfs = func(u string) []string {
		color[u] = colorVisiting
		pos[u] = len(stack)
		stack = append(stack, u)

		neighbors := slices.Clone(adj[u])
		slices.Sort(neighbors)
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
	slices.Sort(sortedFiles)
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
