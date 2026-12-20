package model

import "time"

// WorkCopyIsolationMode classifies how a managed write attempt is isolated from
// master's working copy and from concurrent task attempts (D147, P3-04).
type WorkCopyIsolationMode string

const (
	// WorkCopyModeGitWorktree isolates a Git task attempt in a Dorothy-owned
	// detached git worktree under <data-dir>/worktrees/ without touching master's tree.
	WorkCopyModeGitWorktree WorkCopyIsolationMode = "git_worktree"
	// WorkCopyModeNonGitSerialized enforces exclusive managed write serialization
	// per canonical target path in a non-Git directory.
	WorkCopyModeNonGitSerialized WorkCopyIsolationMode = "non_git_serialized"
	// WorkCopyModeNonGitIsolatedDir copies a non-Git project directory into a
	// Dorothy-owned isolated directory under <data-dir>/workcopies/.
	WorkCopyModeNonGitIsolatedDir WorkCopyIsolationMode = "non_git_isolated_dir"
	// WorkCopyModeDirectLeased claims an exclusive managed write lease directly on
	// an existing working copy directory (e.g. foreground construction segment S1).
	WorkCopyModeDirectLeased WorkCopyIsolationMode = "direct_leased"
)

// WorkCopyDirtySnapshot captures a read-only fingerprint of a pre-existing
// uncommitted file in master's working copy at bind time (V3-04).
type WorkCopyDirtySnapshot struct {
	Path      string `json:"path"`
	GitStatus string `json:"git_status,omitempty"`
	Exists    bool   `json:"exists"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256,omitempty"`
}

// WorkCopyLease binds one managed task/attempt/segment to its concrete local
// working copy, base version/fingerprint, writable target scope, and lease state
// (D147, D163, D164, P3-04).
type WorkCopyLease struct {
	LeaseID               string                  `json:"lease_id"`
	TaskID                string                  `json:"task_id,omitempty"`
	AttemptID             string                  `json:"attempt_id,omitempty"`
	SegmentID             string                  `json:"segment_id"`
	WorkspaceID           string                  `json:"workspace_id,omitempty"`
	ExecutorID            string                  `json:"executor_id,omitempty"`
	ExecutorPID           int                     `json:"executor_pid,omitempty"`
	Background            bool                    `json:"background,omitempty"`
	IsolationMode         WorkCopyIsolationMode   `json:"isolation_mode"`
	IsGitRepo             bool                    `json:"is_git_repo"`
	RepoCommonDir         string                  `json:"repo_common_dir,omitempty"`
	SourceRootPath        string                  `json:"source_root_path"`
	WorkCopyPath          string                  `json:"work_copy_path"`
	DorothyOwned          bool                    `json:"dorothy_owned,omitempty"`
	BaseCommit            string                  `json:"base_commit,omitempty"`
	BaseBranch            string                  `json:"base_branch,omitempty"`
	BaseFingerprint       string                  `json:"base_fingerprint,omitempty"`
	BaseFileHashes        map[string]string       `json:"base_file_hashes,omitempty"`
	PreExistingDirtyFiles []WorkCopyDirtySnapshot `json:"pre_existing_dirty_files,omitempty"`
	WritableTargets       []string                `json:"writable_targets,omitempty"`
	Status                WorktreeLeaseStatus     `json:"status"`
	Reason                string                  `json:"reason,omitempty"`
	ArtifactVersion       int                     `json:"artifact_version,omitempty"`
	LatestArtifactID      string                  `json:"latest_artifact_id,omitempty"`
	CleanedUp             bool                    `json:"cleaned_up,omitempty"`
	CleanedUpAt           time.Time               `json:"cleaned_up_at,omitempty"`
	BoundAt               time.Time               `json:"bound_at"`
	UpdatedAt             time.Time               `json:"updated_at"`
	LastVerifiedAt        time.Time               `json:"last_verified_at,omitempty"`
}

// WorkCopyFileChange summarizes one changed, added, deleted, or untracked file
// relative to the bound base commit/fingerprint (P3-04, D148).
type WorkCopyFileChange struct {
	Path      string `json:"path"`
	Status    string `json:"status"` // "modified" | "added" | "deleted" | "untracked"
	SizeBytes int64  `json:"size_bytes,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	IsBinary  bool   `json:"is_binary,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	Note      string `json:"note,omitempty"`
}

// WorkCopyTestEvidence captures structured test or check evidence bound to a
// concrete artifact version (D148, P3-04).
type WorkCopyTestEvidence struct {
	Command    string    `json:"command,omitempty"`
	Passed     bool      `json:"passed"`
	ExitCode   int       `json:"exit_code,omitempty"`
	Summary    string    `json:"summary,omitempty"`
	OutputRef  string    `json:"output_ref,omitempty"`
	RecordedAt time.Time `json:"recorded_at,omitempty"`
}

// WorkCopyBoundaryReport explicitly documents D158 enforcement limits: Dorothy
// enforces managed write isolation only and does not OS-sandbox arbitrary
// external shell commands.
type WorkCopyBoundaryReport struct {
	ManagedPathsEnforced   bool   `json:"managed_paths_enforced"`
	ExternalShellSandboxed bool   `json:"external_shell_sandboxed"`
	Note                   string `json:"note"`
}

// WorkCopyArtifactBundle is an immutable versioned result snapshot anchored to
// (TaskID, AttemptID, SegmentID, ArtifactVersion) for independent diff inspection,
// review (P3-05), and board rendering without mutating master's tree (D148, P3-04).
type WorkCopyArtifactBundle struct {
	ArtifactID          string                 `json:"artifact_id"`
	ArtifactRef         string                 `json:"artifact_ref"`
	LeaseID             string                 `json:"lease_id"`
	TaskID              string                 `json:"task_id,omitempty"`
	AttemptID           string                 `json:"attempt_id,omitempty"`
	SegmentID           string                 `json:"segment_id"`
	WorkspaceID         string                 `json:"workspace_id,omitempty"`
	ArtifactVersion     int                    `json:"artifact_version"`
	IsolationMode       WorkCopyIsolationMode  `json:"isolation_mode"`
	IsGitRepo           bool                   `json:"is_git_repo"`
	SourceRootPath      string                 `json:"source_root_path"`
	WorkCopyPath        string                 `json:"work_copy_path"`
	BaseCommit          string                 `json:"base_commit,omitempty"`
	BaseBranch          string                 `json:"base_branch,omitempty"`
	CurrentCommit       string                 `json:"current_commit,omitempty"`
	CurrentSourceHead   string                 `json:"current_source_head,omitempty"`
	BranchHeadMoved     bool                   `json:"branch_head_moved,omitempty"`
	BaseFingerprint     string                 `json:"base_fingerprint,omitempty"`
	Summary             string                 `json:"summary,omitempty"`
	ChangedFiles        []WorkCopyFileChange   `json:"changed_files,omitempty"`
	UnifiedDiff         string                 `json:"unified_diff,omitempty"`
	DiffTruncated       bool                   `json:"diff_truncated,omitempty"`
	TestEvidence        []WorkCopyTestEvidence `json:"test_evidence,omitempty"`
	ArtifactLocations   []string               `json:"artifact_locations,omitempty"`
	ArchiveDir          string                 `json:"archive_dir,omitempty"`
	ManifestPath        string                 `json:"manifest_path,omitempty"`
	PatchPath           string                 `json:"patch_path,omitempty"`
	TestEvidencePath    string                 `json:"test_evidence_path,omitempty"`
	MasterDraftIntact   bool                   `json:"master_draft_intact"`
	MasterModifiedFiles []string               `json:"master_modified_files,omitempty"`
	Boundary            WorkCopyBoundaryReport `json:"boundary"`
	CreatedAt           time.Time              `json:"created_at"`
}

// WorkCopyConflictEntry describes a read-only 3-way merge conflict or overlap
// detected between two concurrent task working copies (V3-04).
type WorkCopyConflictEntry struct {
	Path            string `json:"path"`
	Kind            string `json:"kind"` // "content_conflict" | "add_add_conflict" | "modify_delete_conflict" | "binary_conflict"
	ConflictMarkers string `json:"conflict_markers,omitempty"`
	Details         string `json:"details,omitempty"`
}

// WorkCopyConflictReport summarizes read-only conflict analysis between two
// isolated working copies (or a working copy and the moved source HEAD) while
// verifying master's uncommitted draft remains untouched (V3-04).
type WorkCopyConflictReport struct {
	LeftLeaseID         string                  `json:"left_lease_id"`
	RightLeaseID        string                  `json:"right_lease_id,omitempty"`
	BaseCommit          string                  `json:"base_commit,omitempty"`
	HasConflicts        bool                    `json:"has_conflicts"`
	OverlappingFiles    []string                `json:"overlapping_files,omitempty"`
	Conflicts           []WorkCopyConflictEntry `json:"conflicts,omitempty"`
	CleanAutoMerged     []string                `json:"clean_auto_merged,omitempty"`
	MasterDirtyOverlaps []string                `json:"master_dirty_overlaps,omitempty"`
	MasterDraftIntact   bool                    `json:"master_draft_intact"`
	ReadOnlyAnalysis    bool                    `json:"read_only_analysis"`
	CheckedAt           time.Time               `json:"checked_at"`
}

// WorkCopyVerificationReport records the outcome of re-checking a bound working
// copy after master edits, pause, branch/segment switch, branch head movement,
// missing directory, or executor disconnect (P3-04 step 3, V3-04).
type WorkCopyVerificationReport struct {
	LeaseID                string                 `json:"lease_id"`
	Trigger                string                 `json:"trigger"`
	Healthy                bool                   `json:"healthy"`
	NeedsVerification      bool                   `json:"needs_verification"`
	Status                 WorktreeLeaseStatus    `json:"status"`
	DirectoryMissing       bool                   `json:"directory_missing,omitempty"`
	SourceDirectoryMissing bool                   `json:"source_directory_missing,omitempty"`
	BranchHeadMoved        bool                   `json:"branch_head_moved,omitempty"`
	BaseCommit             string                 `json:"base_commit,omitempty"`
	CurrentSourceHead      string                 `json:"current_source_head,omitempty"`
	CurrentWorkCopyHead    string                 `json:"current_work_copy_head,omitempty"`
	MasterEditedSinceBind  bool                   `json:"master_edited_since_bind,omitempty"`
	MasterDraftIntact      bool                   `json:"master_draft_intact"`
	MasterChangedFiles     []string               `json:"master_changed_files,omitempty"`
	WorkCopyDirtyFiles     []string               `json:"work_copy_dirty_files,omitempty"`
	ExecutorProcessMissing bool                   `json:"executor_process_missing,omitempty"`
	Findings               []string               `json:"findings,omitempty"`
	RecommendedAction      string                 `json:"recommended_action,omitempty"`
	Boundary               WorkCopyBoundaryReport `json:"boundary"`
	CheckedAt              time.Time              `json:"checked_at"`
}

// WorkCopyCleanupResult reports whether a Dorothy-owned temporary working copy
// was safely removed or refused by fail-closed safety guards (P3-04 step 3).
type WorkCopyCleanupResult struct {
	LeaseID      string    `json:"lease_id,omitempty"`
	WorkCopyPath string    `json:"work_copy_path"`
	Cleaned      bool      `json:"cleaned"`
	RefusedCode  string    `json:"refused_code,omitempty"`
	Reason       string    `json:"reason,omitempty"`
	CleanedAt    time.Time `json:"cleaned_at,omitempty"`
}
