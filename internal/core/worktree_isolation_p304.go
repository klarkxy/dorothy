package core

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/storage"
)

const (
	p304MaxDiffFileBytes   = 256 * 1024 // 256 KiB per file before switching to hash summary
	p304MaxTotalPatchBytes = 2 * 1024 * 1024
	p304BinaryProbeBytes   = 8192
)

var p304WorkDirSeq atomic.Uint64

// p304LockPool serializes filesystem + git worktree lifecycle operations per Engine
// DataDir without adding fields to Engine or leaking mutex entries.
type p304LockEntry struct {
	mu   sync.Mutex
	refs int
}

type p304LockPool struct {
	mu    sync.Mutex
	locks map[string]*p304LockEntry
}

var globalP304Locks = &p304LockPool{
	locks: make(map[string]*p304LockEntry),
}

func (p *p304LockPool) lock(key string) func() {
	norm := storage.PathCompareKey(key)
	p.mu.Lock()
	entry, ok := p.locks[norm]
	if !ok {
		entry = &p304LockEntry{}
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

// PrepareWorkCopyRequest configures how Dorothy binds and isolates a local
// working copy for a task attempt or segment (D147, D163, P3-04).
type PrepareWorkCopyRequest struct {
	TaskID                     string   `json:"task_id,omitempty"`
	AttemptID                  string   `json:"attempt_id,omitempty"`
	SegmentID                  string   `json:"segment_id"`
	WorkspaceID                string   `json:"workspace_id,omitempty"`
	SourceDir                  string   `json:"source_dir,omitempty"`
	ExecutorID                 string   `json:"executor_id,omitempty"`
	ExecutorPID                int      `json:"executor_pid,omitempty"`
	WritableTargets            []string `json:"writable_targets,omitempty"`
	DirectInPlace              bool     `json:"direct_in_place,omitempty"`
	PreferIsolatedDirForNonGit bool     `json:"prefer_isolated_dir_for_non_git,omitempty"`
	Reason                     string   `json:"reason,omitempty"`
}

// PrepareWorkCopyResult returns the acquired WorkCopyLease and D158 boundary note.
type PrepareWorkCopyResult struct {
	Lease               model.WorkCopyLease          `json:"lease"`
	WorkspaceID         string                       `json:"workspace_id,omitempty"`
	CreatedIsolatedCopy bool                         `json:"created_isolated_copy"`
	Boundary            model.WorkCopyBoundaryReport `json:"boundary"`
}

// ManagedWriteRequest describes a Dorothy-managed file write guarded by an active
// WorkCopyLease (D147, P3-04).
type ManagedWriteRequest struct {
	LeaseID    string      `json:"lease_id"`
	SegmentID  string      `json:"segment_id,omitempty"`
	AttemptID  string      `json:"attempt_id,omitempty"`
	TargetPath string      `json:"target_path"`
	Content    []byte      `json:"content"`
	Perm       os.FileMode `json:"perm,omitempty"`
}

// SubmitWorkCopyResultRequest archives diffs, test evidence, and artifact
// locations bound to (TaskID, AttemptID, SegmentID, ArtifactVersion) (D148, P3-04).
type SubmitWorkCopyResultRequest struct {
	LeaseID            string                       `json:"lease_id"`
	SegmentID          string                       `json:"segment_id,omitempty"`
	AttemptID          string                       `json:"attempt_id,omitempty"`
	Summary            string                       `json:"summary,omitempty"`
	TestEvidence       []model.WorkCopyTestEvidence `json:"test_evidence,omitempty"`
	ExtraArtifactPaths []string                     `json:"extra_artifact_paths,omitempty"`
}

// DetectConflictsRequest compares two concurrent working copies (or one working
// copy against the moved source HEAD) strictly read-only without mutating master's
// working tree or index (V3-04).
type DetectConflictsRequest struct {
	LeftLeaseID  string `json:"left_lease_id"`
	RightLeaseID string `json:"right_lease_id,omitempty"`
	LeftLabel    string `json:"left_label,omitempty"`
	RightLabel   string `json:"right_label,omitempty"`
}

// ReverifyWorkCopyRequest re-inspects a bound working copy after master edits,
// pause, branch/segment switch, missing directory, branch head movement, or
// lost executor process (P3-04 step 3, V3-04).
type ReverifyWorkCopyRequest struct {
	LeaseID                      string         `json:"lease_id"`
	Trigger                      string         `json:"trigger,omitempty"`
	ProcessAliveChecker          func(int) bool `json:"-"`
	MarkNeedsVerificationOnDrift bool           `json:"mark_needs_verification_on_drift,omitempty"`
}

// CleanupWorkCopyRequest safely removes ONLY a Dorothy-owned temporary worktree
// or isolated directory after confirming it is released and no longer needed.
type CleanupWorkCopyRequest struct {
	LeaseID                string `json:"lease_id,omitempty"`
	TargetPath             string `json:"target_path,omitempty"`
	AllowDiscardUnarchived bool   `json:"allow_discard_unarchived,omitempty"`
	ConfirmReason          string `json:"confirm_reason,omitempty"`
}

// DelegateWithWorkCopyRequest combines P3-04 working-copy isolation with P3-01
// local ACP task-fork delegation.
type DelegateWithWorkCopyRequest struct {
	Delegation                 TaskDelegationRequest `json:"delegation"`
	WritableTargets            []string              `json:"writable_targets,omitempty"`
	DirectInPlace              bool                  `json:"direct_in_place,omitempty"`
	PreferIsolatedDirForNonGit bool                  `json:"prefer_isolated_dir_for_non_git,omitempty"`
}

// DelegateWithWorkCopyResult returns both the P3-01 delegation result and the
// P3-04 isolated working-copy lease bound to the delegated task/attempt/segment.
type DelegateWithWorkCopyResult struct {
	Delegation TaskDelegationResult  `json:"delegation"`
	WorkCopy   PrepareWorkCopyResult `json:"work_copy"`
}

// BuildWorkCopyBoundaryReport returns the explicit D147/D158 boundary note
// clarifying that Dorothy enforces managed write isolation only and does not
// OS-sandbox arbitrary external shell commands.
func (e *Engine) BuildWorkCopyBoundaryReport() model.WorkCopyBoundaryReport {
	return model.WorkCopyBoundaryReport{
		ManagedPathsEnforced:   true,
		ExternalShellSandboxed: false,
		Note:                   "Dorothy enforces concurrent write isolation, worktree/target leases, and versioned artifact binding on Dorothy-managed execution paths only; git worktrees are not an OS sandbox and arbitrary external shell commands outside managed paths are not intercepted (D147, D158).",
	}
}

func (e *Engine) p304DataDir() string {
	cfg := e.getConfig()
	return filepath.Clean(cfg.DataDir)
}

func (e *Engine) p304WorktreesRoot() string {
	return filepath.Join(e.p304DataDir(), "worktrees")
}

func (e *Engine) p304NonGitWorkcopiesRoot() string {
	return filepath.Join(e.p304DataDir(), "workcopies")
}

func (e *Engine) p304ArtifactsRoot() string {
	return filepath.Join(e.p304DataDir(), "artifacts")
}

// PrepareWorkCopy records base commit/version, actual working copy, pre-existing
// uncommitted master edits, and writable target scope, isolating Git projects in
// Dorothy-owned detached worktrees and non-Git projects via serialized target
// leases or isolated directory copies (D147, D163, P3-04).
func (e *Engine) PrepareWorkCopy(
	ctx context.Context,
	req PrepareWorkCopyRequest,
) (PrepareWorkCopyResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return PrepareWorkCopyResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	segID := strings.TrimSpace(req.SegmentID)
	if segID == "" {
		return PrepareWorkCopyResult{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "segment_id is required"}
	}

	unlock := globalP304Locks.lock(e.p304DataDir())
	defer unlock()

	wsID := strings.TrimSpace(req.WorkspaceID)
	srcDir := strings.TrimSpace(req.SourceDir)
	if srcDir == "" && wsID != "" {
		if ws, ok, err := e.store.GetWorkspace(wsID); err == nil && ok {
			srcDir = ws.RootPath
		}
	}
	if srcDir == "" {
		return PrepareWorkCopyResult{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "source_dir or workspace_id is required"}
	}

	info, statErr := os.Stat(srcDir)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return PrepareWorkCopyResult{}, &ActionExecError{
				Status:  http.StatusNotFound,
				Code:    "directory_missing",
				Message: fmt.Sprintf("source directory %q does not exist", srcDir),
			}
		}
		return PrepareWorkCopyResult{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "source_dir_invalid",
			Message: fmt.Sprintf("stat source directory %q: %v", srcDir, statErr),
		}
	}
	if !info.IsDir() {
		return PrepareWorkCopyResult{}, &ActionExecError{
			Status:  http.StatusBadRequest,
			Code:    "source_dir_invalid",
			Message: fmt.Sprintf("source path %q is not a directory", srcDir),
		}
	}

	canonSource, err := storage.CanonicalTargetPath(srcDir)
	if err != nil {
		return PrepareWorkCopyResult{}, &ActionExecError{Status: http.StatusBadRequest, Code: "source_dir_invalid", Message: err.Error()}
	}

	targets, err := storage.NormalizeWritableTargets(req.WritableTargets)
	if err != nil {
		return PrepareWorkCopyResult{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_writable_targets", Message: err.Error()}
	}

	if wsID == "" {
		ws, _, wErr := e.ResolveOrCreateWorkspace(model.WorkspaceResolveRequest{
			RootPath: canonSource,
		})
		if wErr != nil {
			return PrepareWorkCopyResult{}, translateStorageError(wErr)
		}
		wsID = ws.ID
	}

	gitInfo := inspectGitDirectory(ctx, canonSource)
	now := e.now().UTC()

	lease := model.WorkCopyLease{
		TaskID:          strings.TrimSpace(req.TaskID),
		AttemptID:       strings.TrimSpace(req.AttemptID),
		SegmentID:       segID,
		WorkspaceID:     wsID,
		ExecutorID:      strings.TrimSpace(req.ExecutorID),
		ExecutorPID:     req.ExecutorPID,
		IsGitRepo:       gitInfo.IsGitRepo,
		RepoCommonDir:   gitInfo.CommonDir,
		SourceRootPath:  canonSource,
		WorkCopyPath:    canonSource,
		BaseCommit:      gitInfo.HeadCommit,
		BaseBranch:      gitInfo.Branch,
		WritableTargets: targets,
		Reason:          strings.TrimSpace(req.Reason),
		BoundAt:         now,
		UpdatedAt:       now,
	}

	if gitInfo.IsGitRepo {
		lease.SourceRootPath = gitInfo.TopLevel
		if preDirty, dErr := captureMasterDirtySnapshots(ctx, gitInfo.TopLevel); dErr == nil {
			lease.PreExistingDirtyFiles = preDirty
		}
		if canonSource != gitInfo.TopLevel {
			if relSub, rErr := filepath.Rel(gitInfo.TopLevel, canonSource); rErr == nil && relSub != "." && !strings.HasPrefix(relSub, "..") {
				scoped := make([]string, 0, len(targets))
				for _, t := range targets {
					if t == "." {
						scoped = append(scoped, filepath.ToSlash(relSub))
					} else {
						scoped = append(scoped, filepath.ToSlash(filepath.Join(relSub, t)))
					}
				}
				if normScoped, nErr := storage.NormalizeWritableTargets(scoped); nErr == nil {
					lease.WritableTargets = normScoped
				}
			}
		}
	}

	createdIsolated := false
	rollbackDir := ""
	rollbackIsGitWT := false

	switch {
	case req.DirectInPlace:
		lease.IsolationMode = model.WorkCopyModeDirectLeased
		if !gitInfo.IsGitRepo {
			lease.IsolationMode = model.WorkCopyModeNonGitSerialized
		}
		lease.WorkCopyPath = lease.SourceRootPath
		lease.DorothyOwned = false
		if !gitInfo.IsGitRepo {
			hashes, fp, hErr := hashDirectoryTargets(lease.WorkCopyPath, lease.WritableTargets)
			if hErr != nil {
				return PrepareWorkCopyResult{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "fingerprint_failed", Message: hErr.Error()}
			}
			lease.BaseFileHashes = hashes
			lease.BaseFingerprint = fp
		} else {
			lease.BaseFingerprint = gitInfo.HeadCommit
		}

	case gitInfo.IsGitRepo && gitInfo.HeadCommit != "":
		// Isolate concurrent Git task attempts in a Dorothy-owned detached git worktree
		// under <data-dir>/worktrees/ so master's uncommitted edits remain untouched (V3-04).
		wtRoot := e.p304WorktreesRoot()
		if mkErr := os.MkdirAll(wtRoot, 0o755); mkErr != nil {
			return PrepareWorkCopyResult{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "worktree_root_failed", Message: mkErr.Error()}
		}
		slug := buildWorkCopySlug(lease.TaskID, lease.AttemptID, lease.SegmentID)
		wtDir := filepath.Join(wtRoot, slug)
		if _, wtErr := runGitCommand(ctx, gitInfo.TopLevel, "worktree", "add", "--detach", wtDir, gitInfo.HeadCommit); wtErr != nil {
			return PrepareWorkCopyResult{}, &ActionExecError{
				Status:  http.StatusInternalServerError,
				Code:    "git_worktree_add_failed",
				Message: fmt.Sprintf("create isolated git worktree at %q: %v", wtDir, wtErr),
			}
		}
		canonWT, cErr := storage.CanonicalTargetPath(wtDir)
		if cErr != nil {
			canonWT = filepath.Clean(wtDir)
		}
		lease.IsolationMode = model.WorkCopyModeGitWorktree
		lease.WorkCopyPath = canonWT
		lease.DorothyOwned = true
		lease.BaseFingerprint = gitInfo.HeadCommit
		createdIsolated = true
		rollbackDir = canonWT
		rollbackIsGitWT = true

	case !gitInfo.IsGitRepo && req.PreferIsolatedDirForNonGit:
		// Isolate non-Git directory in a Dorothy-owned copy under <data-dir>/workcopies/.
		copiesRoot := e.p304NonGitWorkcopiesRoot()
		if mkErr := os.MkdirAll(copiesRoot, 0o755); mkErr != nil {
			return PrepareWorkCopyResult{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "workcopy_root_failed", Message: mkErr.Error()}
		}
		slug := buildWorkCopySlug(lease.TaskID, lease.AttemptID, lease.SegmentID)
		copyDir := filepath.Join(copiesRoot, slug)
		if cpErr := copyNonGitDirectorySafe(canonSource, copyDir); cpErr != nil {
			_ = os.RemoveAll(copyDir)
			return PrepareWorkCopyResult{}, &ActionExecError{
				Status:  http.StatusInternalServerError,
				Code:    "non_git_copy_failed",
				Message: fmt.Sprintf("create isolated non-git directory copy: %v", cpErr),
			}
		}
		canonCopy, cErr := storage.CanonicalTargetPath(copyDir)
		if cErr != nil {
			canonCopy = filepath.Clean(copyDir)
		}
		hashes, fp, hErr := hashDirectoryTargets(canonCopy, lease.WritableTargets)
		if hErr != nil {
			_ = os.RemoveAll(canonCopy)
			return PrepareWorkCopyResult{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "fingerprint_failed", Message: hErr.Error()}
		}
		lease.IsolationMode = model.WorkCopyModeNonGitIsolatedDir
		lease.WorkCopyPath = canonCopy
		lease.DorothyOwned = true
		lease.BaseFileHashes = hashes
		lease.BaseFingerprint = fp
		createdIsolated = true
		rollbackDir = canonCopy

	default:
		// Non-Git project serialized per target path (or unborn Git repo without commits):
		// fail closed if another lease overlaps or cannot prove non-interference (D147).
		lease.IsolationMode = model.WorkCopyModeNonGitSerialized
		lease.WorkCopyPath = lease.SourceRootPath
		lease.DorothyOwned = false
		hashes, fp, hErr := hashDirectoryTargets(lease.WorkCopyPath, lease.WritableTargets)
		if hErr != nil {
			return PrepareWorkCopyResult{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "fingerprint_failed", Message: hErr.Error()}
		}
		lease.BaseFileHashes = hashes
		lease.BaseFingerprint = fp
	}

	saved, aErr := e.store.AcquireWorkCopyLeaseAtomic(lease)
	if aErr != nil {
		if rollbackDir != "" {
			if rollbackIsGitWT {
				_, _ = runGitCommand(ctx, gitInfo.TopLevel, "worktree", "remove", "--force", rollbackDir)
				_, _ = runGitCommand(ctx, gitInfo.TopLevel, "worktree", "prune")
			} else {
				_ = os.RemoveAll(rollbackDir)
			}
		}
		return PrepareWorkCopyResult{}, translateWorkCopyError(aErr)
	}

	return PrepareWorkCopyResult{
		Lease:               saved,
		WorkspaceID:         wsID,
		CreatedIsolatedCopy: createdIsolated,
		Boundary:            e.BuildWorkCopyBoundaryReport(),
	}, nil
}

// AssertManagedWriteAllowed verifies that (leaseID, segmentID, attemptID) holds
// an active, non-conflicting lease covering targetPath inside a still-existing
// working copy without symlink/path-traversal escapes (D147, D163, P3-04).
func (e *Engine) AssertManagedWriteAllowed(
	leaseID, segmentID, attemptID, targetPath string,
) (model.WorkCopyLease, string, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.WorkCopyLease{}, "", &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	lease, found, err := e.store.GetWorkCopyLease(leaseID)
	if err != nil {
		return model.WorkCopyLease{}, "", translateWorkCopyError(err)
	}
	if !found {
		return model.WorkCopyLease{}, "", &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: fmt.Sprintf("work copy lease %q not found", leaseID)}
	}

	// Verify working copy directory still exists on disk before allowing any write.
	if info, sErr := os.Stat(lease.WorkCopyPath); sErr != nil || !info.IsDir() {
		if lease.Status == model.WorktreeLeaseActive {
			_, task, _ := e.store.MarkWorkCopyLeaseNeedsVerificationAtomic(lease.LeaseID, "workcopy_directory_missing")
			if task != nil {
				e.syncTaskCache(*task)
				e.broadcastTaskChanged(*task)
			}
		}
		return model.WorkCopyLease{}, "", &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "directory_missing",
			Message: fmt.Sprintf("working copy directory %q is missing; lease %s moved to needs_verification", lease.WorkCopyPath, lease.LeaseID),
		}
	}

	cleanRel, resolvedAbs, pathErr := resolveManagedTargetInsideWorkCopy(lease.WorkCopyPath, targetPath)
	if pathErr != nil {
		return model.WorkCopyLease{}, "", &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "target_out_of_scope",
			Message: pathErr.Error(),
		}
	}

	verifiedLease, checkErr := e.store.CheckManagedWriteAccess(leaseID, segmentID, attemptID, cleanRel)
	if checkErr != nil {
		return model.WorkCopyLease{}, "", translateWorkCopyError(checkErr)
	}
	return verifiedLease, resolvedAbs, nil
}

// WriteManagedFile writes a file through Dorothy's managed write gate, refusing
// writes when lease ownership, isolation, target scope, or passive-background
// lease rules are violated (D147, D163, P3-04). Serialized under globalP304Locks
// against concurrent ReleaseWorkCopyLease and CleanupOwnedWorkCopy operations.
func (e *Engine) WriteManagedFile(req ManagedWriteRequest) (string, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return "", &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	unlock := globalP304Locks.lock(e.p304DataDir())
	defer unlock()

	lease, resolvedAbs, execErr := e.AssertManagedWriteAllowed(req.LeaseID, req.SegmentID, req.AttemptID, req.TargetPath)
	if execErr != nil {
		return "", execErr
	}
	parentDir := filepath.Dir(resolvedAbs)
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return "", &ActionExecError{Status: http.StatusInternalServerError, Code: "write_failed", Message: fmt.Sprintf("create parent dir: %v", err)}
	}
	// Re-verify no symlink escape after parent directory creation.
	if _, _, pErr := resolveManagedTargetInsideWorkCopy(lease.WorkCopyPath, resolvedAbs); pErr != nil {
		return "", &ActionExecError{Status: http.StatusForbidden, Code: "target_out_of_scope", Message: pErr.Error()}
	}
	perm := req.Perm
	if perm == 0 {
		perm = 0o644
	}
	if err := os.WriteFile(resolvedAbs, req.Content, perm); err != nil {
		return "", &ActionExecError{Status: http.StatusInternalServerError, Code: "write_failed", Message: fmt.Sprintf("write %q: %v", resolvedAbs, err)}
	}
	return resolvedAbs, nil
}

// DemoteWorkCopyLeaseToBackground marks a foreground working-copy lease as
// passively demoted to background following D163 master preemption while keeping
// exclusive write ownership intact.
func (e *Engine) DemoteWorkCopyLeaseToBackground(leaseID, reason string) (model.WorkCopyLease, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.WorkCopyLease{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	lease, err := e.store.MarkWorkCopyLeaseBackgroundAtomic(leaseID, reason)
	if err != nil {
		return model.WorkCopyLease{}, translateWorkCopyError(err)
	}
	return lease, nil
}

// ReportWorkCopyProcessLost transitions an active work-copy lease (and its bound
// task if any) into needs_verification when the local executor process is lost,
// blocking concurrent re-entry until explicitly verified (P3-04, V3-04).
func (e *Engine) ReportWorkCopyProcessLost(leaseID, reason string) (model.WorkCopyLease, *model.ManagedTask, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.WorkCopyLease{}, nil, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	if strings.TrimSpace(reason) == "" {
		reason = "executor_process_lost"
	}
	lease, task, err := e.store.MarkWorkCopyLeaseNeedsVerificationAtomic(leaseID, reason)
	if err != nil {
		return model.WorkCopyLease{}, nil, translateWorkCopyError(err)
	}
	if task != nil {
		e.syncTaskCache(*task)
		e.broadcastTaskChanged(*task)
	}
	return lease, task, nil
}

// ResolveWorkCopyVerification clears needs_verification after inspecting the
// working copy, either releasing the lease or restoring it to active.
func (e *Engine) ResolveWorkCopyVerification(
	leaseID, verifiedBy, evidence string,
	release bool,
) (model.WorkCopyLease, *model.ManagedTask, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.WorkCopyLease{}, nil, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	lease, task, err := e.store.ResolveWorkCopyLeaseVerificationAtomic(leaseID, verifiedBy, evidence, release)
	if err != nil {
		return model.WorkCopyLease{}, nil, translateWorkCopyError(err)
	}
	if task != nil {
		e.syncTaskCache(*task)
		e.broadcastTaskChanged(*task)
	}
	return lease, task, nil
}

// ReleaseWorkCopyLease releases an active working-copy write lease without
// deleting the underlying temporary worktree (decoupling write-lock release from
// downstream review & cleanup per D164 / P3-04).
func (e *Engine) ReleaseWorkCopyLease(leaseID, segmentID, reason string) (model.WorkCopyLease, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.WorkCopyLease{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	unlock := globalP304Locks.lock(e.p304DataDir())
	defer unlock()

	lease, err := e.store.ReleaseWorkCopyLeaseAtomic(leaseID, segmentID, reason)
	if err != nil {
		return model.WorkCopyLease{}, translateWorkCopyError(err)
	}
	return lease, nil
}

// GetWorkCopyLease returns a persisted WorkCopyLease by ID.
func (e *Engine) GetWorkCopyLease(leaseID string) (model.WorkCopyLease, bool, error) {
	if err := e.ensureRunning(); err != nil {
		return model.WorkCopyLease{}, false, err
	}
	return e.store.GetWorkCopyLease(leaseID)
}

// ListWorkCopyLeases returns all persisted WorkCopyLeases matching optional filters.
func (e *Engine) ListWorkCopyLeases(taskID, segmentID string) ([]model.WorkCopyLease, error) {
	if err := e.ensureRunning(); err != nil {
		return nil, err
	}
	return e.store.ListWorkCopyLeases(taskID, segmentID)
}

// GetWorkCopyArtifact retrieves an archived WorkCopyArtifactBundle by ID.
func (e *Engine) GetWorkCopyArtifact(artifactID string) (model.WorkCopyArtifactBundle, bool, error) {
	if err := e.ensureRunning(); err != nil {
		return model.WorkCopyArtifactBundle{}, false, err
	}
	return e.store.GetWorkCopyArtifact(artifactID)
}

// ListWorkCopyArtifacts lists all archived WorkCopyArtifactBundles filtered by task/lease.
func (e *Engine) ListWorkCopyArtifacts(taskID, leaseID string) ([]model.WorkCopyArtifactBundle, error) {
	if err := e.ensureRunning(); err != nil {
		return nil, err
	}
	return e.store.ListWorkCopyArtifacts(taskID, leaseID)
}

// SubmitWorkCopyResult collects the unified diff against the bound base commit
// or fingerprint, test evidence, and artifact locations, verifies master's
// pre-existing uncommitted draft remained intact, archives an immutable snapshot
// under <data-dir>/artifacts/, and binds it to (TaskID, AttemptID, SegmentID,
// ArtifactVersion) (D148, P3-04 step 2, V3-04).
func (e *Engine) SubmitWorkCopyResult(
	ctx context.Context,
	caller model.CallerIdentity,
	req SubmitWorkCopyResultRequest,
) (model.WorkCopyArtifactBundle, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.WorkCopyArtifactBundle{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	leaseID := strings.TrimSpace(req.LeaseID)
	if leaseID == "" {
		return model.WorkCopyArtifactBundle{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "lease_id is required"}
	}

	unlock := globalP304Locks.lock(e.p304DataDir())
	defer unlock()

	lease, checkErr := e.store.CheckManagedWriteAccess(leaseID, req.SegmentID, req.AttemptID, "")
	if checkErr != nil {
		return model.WorkCopyArtifactBundle{}, translateWorkCopyError(checkErr)
	}
	if lease.WorkspaceID != "" && !e.callerAllowsWorkspace(caller, lease.WorkspaceID) {
		return model.WorkCopyArtifactBundle{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("caller %q is not authorized to submit results for workspace %q", caller.SourceLabel(), lease.WorkspaceID),
		}
	}

	// Respect D164 steer fence: do not submit final artifacts while segment has unconsumed steers.
	if lease.SegmentID != "" {
		if segNode, okSeg, sErr := e.store.GetSegmentNode(lease.SegmentID); sErr == nil && okSeg && !segNode.IsTerminal() && segNode.PendingSteers > 0 {
			return model.WorkCopyArtifactBundle{}, &ActionExecError{
				Status:  http.StatusConflict,
				Code:    "pending_steers_unconsumed",
				Message: fmt.Sprintf("segment %q has %d pending steer(s); consume them before submitting artifacts", segNode.SegmentID, segNode.PendingSteers),
			}
		}
	}

	if info, sErr := os.Stat(lease.WorkCopyPath); sErr != nil || !info.IsDir() {
		_, task, _ := e.store.MarkWorkCopyLeaseNeedsVerificationAtomic(lease.LeaseID, "workcopy_directory_missing")
		if task != nil {
			e.syncTaskCache(*task)
			e.broadcastTaskChanged(*task)
		}
		return model.WorkCopyArtifactBundle{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "directory_missing",
			Message: fmt.Sprintf("working copy directory %q is missing", lease.WorkCopyPath),
		}
	}

	var changedFiles []model.WorkCopyFileChange
	var unifiedDiff string
	var diffTruncated bool
	var currentCommit string
	var currentSourceHead string
	var branchHeadMoved bool

	if lease.IsGitRepo && lease.BaseCommit != "" {
		var collectErr error
		changedFiles, unifiedDiff, diffTruncated, currentCommit, collectErr = collectGitWorkCopyDiff(ctx, lease)
		if collectErr != nil {
			return model.WorkCopyArtifactBundle{}, &ActionExecError{
				Status:  http.StatusInternalServerError,
				Code:    "diff_collection_failed",
				Message: collectErr.Error(),
			}
		}
		srcGit := inspectGitDirectory(ctx, lease.SourceRootPath)
		currentSourceHead = srcGit.HeadCommit
		if currentSourceHead != "" && currentSourceHead != lease.BaseCommit {
			branchHeadMoved = true
		}
	} else {
		var collectErr error
		changedFiles, unifiedDiff, diffTruncated, collectErr = collectNonGitWorkCopyDiff(ctx, lease)
		if collectErr != nil {
			return model.WorkCopyArtifactBundle{}, &ActionExecError{
				Status:  http.StatusInternalServerError,
				Code:    "diff_collection_failed",
				Message: collectErr.Error(),
			}
		}
	}

	masterIntact, masterModified := verifyMasterDraftIntegrity(lease.SourceRootPath, lease.PreExistingDirtyFiles)

	nextVer, err := e.store.NextWorkCopyArtifactVersion(lease.TaskID, lease.LeaseID)
	if err != nil {
		return model.WorkCopyArtifactBundle{}, translateWorkCopyError(err)
	}
	artID, err := e.store.AllocateWorkCopyArtifactID()
	if err != nil {
		return model.WorkCopyArtifactBundle{}, translateWorkCopyError(err)
	}

	scopeKey := firstNonEmptyString(lease.TaskID, lease.LeaseID)
	artRef := fmt.Sprintf("artifact:%s:v%d:%s", scopeKey, nextVer, artID)

	scopeSlug := sanitizeSlugPart(scopeKey)
	archiveDir := filepath.Join(e.p304ArtifactsRoot(), scopeSlug, fmt.Sprintf("v%d", nextVer))
	if mkErr := os.MkdirAll(archiveDir, 0o755); mkErr != nil {
		return model.WorkCopyArtifactBundle{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "artifact_archive_failed", Message: mkErr.Error()}
	}
	cleanupArchiveOnErr := func() {
		_ = os.RemoveAll(archiveDir)
	}

	patchPath := filepath.Join(archiveDir, "changes.patch")
	if err := writeFileAtomicP304(patchPath, []byte(unifiedDiff), 0o644); err != nil {
		cleanupArchiveOnErr()
		return model.WorkCopyArtifactBundle{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "artifact_archive_failed", Message: err.Error()}
	}

	now := e.now().UTC()
	testEvidence := make([]model.WorkCopyTestEvidence, 0, len(req.TestEvidence))
	for _, ev := range req.TestEvidence {
		if ev.RecordedAt.IsZero() {
			ev.RecordedAt = now
		}
		testEvidence = append(testEvidence, ev)
	}
	testEvidencePath := filepath.Join(archiveDir, "test_evidence.json")
	rawTest, mTestErr := json.MarshalIndent(testEvidence, "", "  ")
	if mTestErr != nil {
		cleanupArchiveOnErr()
		return model.WorkCopyArtifactBundle{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "artifact_archive_failed", Message: mTestErr.Error()}
	}
	if wErr := writeFileAtomicP304(testEvidencePath, rawTest, 0o644); wErr != nil {
		cleanupArchiveOnErr()
		return model.WorkCopyArtifactBundle{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "artifact_archive_failed", Message: wErr.Error()}
	}

	locations := []string{patchPath, testEvidencePath}
	for _, extra := range req.ExtraArtifactPaths {
		trimmed := strings.TrimSpace(extra)
		if trimmed == "" {
			continue
		}
		_, absPath, pErr := resolveManagedTargetInsideWorkCopy(lease.WorkCopyPath, trimmed)
		if pErr != nil {
			cleanupArchiveOnErr()
			return model.WorkCopyArtifactBundle{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "target_out_of_scope",
				Message: fmt.Sprintf("extra artifact path %q lies outside working copy: %v", extra, pErr),
			}
		}
		if !slices.Contains(locations, absPath) {
			locations = append(locations, absPath)
		}
	}

	manifestPath := filepath.Join(archiveDir, "manifest.json")
	locations = append([]string{manifestPath}, locations...)

	summary := strings.TrimSpace(req.Summary)
	if summary == "" {
		summary = fmt.Sprintf("Captured %d changed file(s) from %s (v%d).", len(changedFiles), lease.WorkCopyPath, nextVer)
	}

	bundle := model.WorkCopyArtifactBundle{
		ArtifactID:          artID,
		ArtifactRef:         artRef,
		LeaseID:             lease.LeaseID,
		TaskID:              lease.TaskID,
		AttemptID:           lease.AttemptID,
		SegmentID:           lease.SegmentID,
		WorkspaceID:         lease.WorkspaceID,
		ArtifactVersion:     nextVer,
		IsolationMode:       lease.IsolationMode,
		IsGitRepo:           lease.IsGitRepo,
		SourceRootPath:      lease.SourceRootPath,
		WorkCopyPath:        lease.WorkCopyPath,
		BaseCommit:          lease.BaseCommit,
		BaseBranch:          lease.BaseBranch,
		CurrentCommit:       currentCommit,
		CurrentSourceHead:   currentSourceHead,
		BranchHeadMoved:     branchHeadMoved,
		BaseFingerprint:     lease.BaseFingerprint,
		Summary:             summary,
		ChangedFiles:        changedFiles,
		UnifiedDiff:         unifiedDiff,
		DiffTruncated:       diffTruncated,
		TestEvidence:        testEvidence,
		ArtifactLocations:   locations,
		ArchiveDir:          archiveDir,
		ManifestPath:        manifestPath,
		PatchPath:           patchPath,
		TestEvidencePath:    testEvidencePath,
		MasterDraftIntact:   masterIntact,
		MasterModifiedFiles: masterModified,
		Boundary:            e.BuildWorkCopyBoundaryReport(),
		CreatedAt:           now,
	}

	// Write manifest.json atomically to disk BEFORE committing the bbolt record so
	// bbolt never references a missing manifest file if disk I/O fails.
	rawManifest, mErr := json.MarshalIndent(bundle, "", "  ")
	if mErr != nil {
		cleanupArchiveOnErr()
		return model.WorkCopyArtifactBundle{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "artifact_archive_failed", Message: mErr.Error()}
	}
	if wErr := writeFileAtomicP304(manifestPath, rawManifest, 0o644); wErr != nil {
		cleanupArchiveOnErr()
		return model.WorkCopyArtifactBundle{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "artifact_archive_failed", Message: wErr.Error()}
	}

	savedBundle, updatedTask, _, sErr := e.store.SaveWorkCopyArtifactAtomic(bundle, caller.SourceLabel())
	if sErr != nil {
		cleanupArchiveOnErr()
		return model.WorkCopyArtifactBundle{}, translateWorkCopyError(sErr)
	}

	if updatedTask != nil {
		e.syncTaskCache(*updatedTask)
		e.broadcastTaskChanged(*updatedTask)
	}

	return savedBundle, nil
}

// DetectWorkCopyConflicts performs strictly read-only 3-way conflict detection
// between two concurrent Git worktrees (or between a worktree and the moved
// source HEAD) using git merge-file on temporary scratch files without ever
// modifying master's working tree, index, refs, or either worktree (V3-04).
func (e *Engine) DetectWorkCopyConflicts(
	ctx context.Context,
	req DetectConflictsRequest,
) (model.WorkCopyConflictReport, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.WorkCopyConflictReport{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	leftLease, okL, err := e.store.GetWorkCopyLease(req.LeftLeaseID)
	if err != nil {
		return model.WorkCopyConflictReport{}, translateWorkCopyError(err)
	}
	if !okL {
		return model.WorkCopyConflictReport{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: fmt.Sprintf("left lease %q not found", req.LeftLeaseID)}
	}
	if !leftLease.IsGitRepo || leftLease.BaseCommit == "" {
		return model.WorkCopyConflictReport{}, &ActionExecError{Status: http.StatusBadRequest, Code: "git_repo_required", Message: "3-way merge conflict analysis requires a Git-backed work copy lease with a base commit"}
	}

	leftChanges, _, _, _, err := collectGitWorkCopyDiff(ctx, leftLease)
	if err != nil {
		return model.WorkCopyConflictReport{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "diff_collection_failed", Message: err.Error()}
	}
	leftMap := make(map[string]model.WorkCopyFileChange, len(leftChanges))
	for _, ch := range leftChanges {
		leftMap[ch.Path] = ch
	}

	leftLabel := firstNonEmptyString(strings.TrimSpace(req.LeftLabel), leftLease.TaskID, leftLease.LeaseID)
	var rightLabel string
	var rightMap map[string]model.WorkCopyFileChange
	var rightLease *model.WorkCopyLease
	var rightSourceHead string

	if strings.TrimSpace(req.RightLeaseID) != "" {
		rl, okR, rErr := e.store.GetWorkCopyLease(req.RightLeaseID)
		if rErr != nil {
			return model.WorkCopyConflictReport{}, translateWorkCopyError(rErr)
		}
		if !okR {
			return model.WorkCopyConflictReport{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: fmt.Sprintf("right lease %q not found", req.RightLeaseID)}
		}
		if !rl.IsGitRepo {
			return model.WorkCopyConflictReport{}, &ActionExecError{Status: http.StatusBadRequest, Code: "git_repo_required", Message: "right lease must be Git-backed"}
		}
		if leftLease.RepoCommonDir != "" && rl.RepoCommonDir != "" &&
			storage.PathCompareKey(leftLease.RepoCommonDir) != storage.PathCompareKey(rl.RepoCommonDir) {
			return model.WorkCopyConflictReport{}, &ActionExecError{Status: http.StatusBadRequest, Code: "repo_mismatch", Message: "leases belong to different Git repositories"}
		}
		rightChanges, _, _, _, cErr := collectGitWorkCopyDiff(ctx, rl)
		if cErr != nil {
			return model.WorkCopyConflictReport{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "diff_collection_failed", Message: cErr.Error()}
		}
		rightMap = make(map[string]model.WorkCopyFileChange, len(rightChanges))
		for _, ch := range rightChanges {
			rightMap[ch.Path] = ch
		}
		rightLabel = firstNonEmptyString(strings.TrimSpace(req.RightLabel), rl.TaskID, rl.LeaseID)
		cp := rl
		rightLease = &cp
	} else {
		// Compare left worktree against the moved HEAD of SourceRootPath (read-only, fail-closed on Git errors).
		srcGit := inspectGitDirectory(ctx, leftLease.SourceRootPath)
		if !srcGit.IsGitRepo || srcGit.HeadCommit == "" {
			return model.WorkCopyConflictReport{}, &ActionExecError{
				Status:  http.StatusInternalServerError,
				Code:    "diff_collection_failed",
				Message: fmt.Sprintf("unable to resolve current HEAD of source repository %q", leftLease.SourceRootPath),
			}
		}
		rightSourceHead = srcGit.HeadCommit
		rightLabel = firstNonEmptyString(strings.TrimSpace(req.RightLabel), "HEAD:"+shortSHA(rightSourceHead))
		rightMap = make(map[string]model.WorkCopyFileChange)
		if rightSourceHead != leftLease.BaseCommit {
			out, dErr := runGitCommand(ctx, leftLease.SourceRootPath, "diff", "--name-status", "--no-renames", "-z", leftLease.BaseCommit, rightSourceHead)
			if dErr != nil {
				return model.WorkCopyConflictReport{}, &ActionExecError{
					Status:  http.StatusInternalServerError,
					Code:    "diff_collection_failed",
					Message: fmt.Sprintf("diff base %s against source HEAD %s: %v", shortSHA(leftLease.BaseCommit), shortSHA(rightSourceHead), dErr),
				}
			}
			for _, ch := range parseGitNameStatusZ(out) {
				rightMap[ch.Path] = ch
			}
		}
	}

	baseCommit := leftLease.BaseCommit
	if rightLease != nil && rightLease.BaseCommit != "" && rightLease.BaseCommit != leftLease.BaseCommit {
		if mbOut, mbErr := runGitCommand(ctx, leftLease.SourceRootPath, "merge-base", leftLease.BaseCommit, rightLease.BaseCommit); mbErr == nil {
			if mb := strings.TrimSpace(string(mbOut)); mb != "" {
				baseCommit = mb
			}
		}
	}

	var overlapping []string
	for p := range leftMap {
		if _, ok := rightMap[p]; ok {
			overlapping = append(overlapping, p)
		}
	}
	slices.Sort(overlapping)

	tmpDir, err := os.MkdirTemp("", "dorothy-p304-merge-*")
	if err != nil {
		return model.WorkCopyConflictReport{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "conflict_check_failed", Message: err.Error()}
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	var conflicts []model.WorkCopyConflictEntry
	var cleanAuto []string

	for idx, relPath := range overlapping {
		baseData, baseExists := readGitBlobAtCommit(ctx, leftLease.SourceRootPath, baseCommit, relPath)
		leftData, leftExists := readFileBytesOptional(filepath.Join(leftLease.WorkCopyPath, filepath.FromSlash(relPath)))

		var rightData []byte
		var rightExists bool
		if rightLease != nil {
			rightData, rightExists = readFileBytesOptional(filepath.Join(rightLease.WorkCopyPath, filepath.FromSlash(relPath)))
		} else if rightSourceHead != "" {
			rightData, rightExists = readGitBlobAtCommit(ctx, leftLease.SourceRootPath, rightSourceHead, relPath)
		}

		if leftExists == rightExists && bytes.Equal(leftData, rightData) {
			cleanAuto = append(cleanAuto, relPath)
			continue
		}
		if leftExists != rightExists {
			conflicts = append(conflicts, model.WorkCopyConflictEntry{
				Path:    relPath,
				Kind:    "modify_delete_conflict",
				Details: fmt.Sprintf("%s exists=%v while %s exists=%v", leftLabel, leftExists, rightLabel, rightExists),
			})
			continue
		}
		if isBinaryBytes(baseData) || isBinaryBytes(leftData) || isBinaryBytes(rightData) {
			conflicts = append(conflicts, model.WorkCopyConflictEntry{
				Path:    relPath,
				Kind:    "binary_conflict",
				Details: fmt.Sprintf("divergent binary modifications in %s and %s", leftLabel, rightLabel),
			})
			continue
		}

		baseFile := filepath.Join(tmpDir, fmt.Sprintf("base-%d", idx))
		leftFile := filepath.Join(tmpDir, fmt.Sprintf("left-%d", idx))
		rightFile := filepath.Join(tmpDir, fmt.Sprintf("right-%d", idx))
		if wErr := os.WriteFile(baseFile, baseData, 0o600); wErr != nil {
			return model.WorkCopyConflictReport{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "conflict_check_failed", Message: fmt.Sprintf("write scratch base for %q: %v", relPath, wErr)}
		}
		if wErr := os.WriteFile(leftFile, leftData, 0o600); wErr != nil {
			return model.WorkCopyConflictReport{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "conflict_check_failed", Message: fmt.Sprintf("write scratch left for %q: %v", relPath, wErr)}
		}
		if wErr := os.WriteFile(rightFile, rightData, 0o600); wErr != nil {
			return model.WorkCopyConflictReport{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "conflict_check_failed", Message: fmt.Sprintf("write scratch right for %q: %v", relPath, wErr)}
		}

		mergedOut, hasConflict, mErr := runGitMergeFile(ctx, leftFile, baseFile, rightFile, leftLabel, "base:"+shortSHA(baseCommit), rightLabel)
		if mErr != nil {
			return model.WorkCopyConflictReport{}, &ActionExecError{Status: http.StatusInternalServerError, Code: "conflict_check_failed", Message: mErr.Error()}
		}
		if hasConflict {
			kind := "content_conflict"
			if !baseExists {
				kind = "add_add_conflict"
			}
			conflicts = append(conflicts, model.WorkCopyConflictEntry{
				Path:            relPath,
				Kind:            kind,
				ConflictMarkers: mergedOut,
				Details:         fmt.Sprintf("3-way merge conflict on %s between %s and %s", relPath, leftLabel, rightLabel),
			})
		} else {
			cleanAuto = append(cleanAuto, relPath)
		}
	}

	// Read-only check for overlap with master's uncommitted dirty files in SourceRootPath.
	var masterOverlaps []string
	if curMasterDirty, dErr := captureMasterDirtySnapshots(ctx, leftLease.SourceRootPath); dErr == nil {
		for _, md := range curMasterDirty {
			_, inLeft := leftMap[md.Path]
			_, inRight := rightMap[md.Path]
			if inLeft || inRight {
				masterOverlaps = append(masterOverlaps, md.Path)
			}
		}
		slices.Sort(masterOverlaps)
	}
	masterIntact, _ := verifyMasterDraftIntegrity(leftLease.SourceRootPath, leftLease.PreExistingDirtyFiles)

	return model.WorkCopyConflictReport{
		LeftLeaseID:         leftLease.LeaseID,
		RightLeaseID:        strings.TrimSpace(req.RightLeaseID),
		BaseCommit:          baseCommit,
		HasConflicts:        len(conflicts) > 0,
		OverlappingFiles:    overlapping,
		Conflicts:           conflicts,
		CleanAutoMerged:     cleanAuto,
		MasterDirtyOverlaps: masterOverlaps,
		MasterDraftIntact:   masterIntact,
		ReadOnlyAnalysis:    true,
		CheckedAt:           e.now().UTC(),
	}, nil
}

// ReverifyWorkCopy re-checks the actual working copy & source repo state after
// master edits, pause, branch/segment switch, directory loss, branch head
// movement, or lost executor process (P3-04 step 3, V3-04).
func (e *Engine) ReverifyWorkCopy(
	ctx context.Context,
	req ReverifyWorkCopyRequest,
) (model.WorkCopyVerificationReport, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.WorkCopyVerificationReport{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	lease, found, err := e.store.GetWorkCopyLease(req.LeaseID)
	if err != nil {
		return model.WorkCopyVerificationReport{}, translateWorkCopyError(err)
	}
	if !found {
		return model.WorkCopyVerificationReport{}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: fmt.Sprintf("work copy lease %q not found", req.LeaseID)}
	}

	trigger := strings.TrimSpace(req.Trigger)
	if trigger == "" {
		trigger = "manual_recheck"
	}

	report := model.WorkCopyVerificationReport{
		LeaseID:           lease.LeaseID,
		Trigger:           trigger,
		Healthy:           true,
		NeedsVerification: lease.Status == model.WorktreeLeaseNeedsVerification,
		Status:            lease.Status,
		BaseCommit:        lease.BaseCommit,
		MasterDraftIntact: true,
		Boundary:          e.BuildWorkCopyBoundaryReport(),
		CheckedAt:         e.now().UTC(),
	}

	mustMarkUnverified := false
	unverifiedReason := ""

	// 1. Check working copy directory existence.
	if info, sErr := os.Stat(lease.WorkCopyPath); sErr != nil || !info.IsDir() {
		report.DirectoryMissing = true
		report.Healthy = false
		report.Findings = append(report.Findings, fmt.Sprintf("working copy directory %q is missing", lease.WorkCopyPath))
		mustMarkUnverified = true
		unverifiedReason = "workcopy_directory_missing"
	}

	// 2. Check source root directory existence.
	if info, sErr := os.Stat(lease.SourceRootPath); sErr != nil || !info.IsDir() {
		report.SourceDirectoryMissing = true
		report.Healthy = false
		report.Findings = append(report.Findings, fmt.Sprintf("source directory %q is missing", lease.SourceRootPath))
		if !mustMarkUnverified {
			mustMarkUnverified = true
			unverifiedReason = "source_directory_missing"
		}
	}

	// 3. Check executor process liveness if PID was registered and a checker is supplied.
	if lease.ExecutorPID > 0 && lease.Status == model.WorktreeLeaseActive && req.ProcessAliveChecker != nil {
		if !req.ProcessAliveChecker(lease.ExecutorPID) {
			report.ExecutorProcessMissing = true
			report.Healthy = false
			report.Findings = append(report.Findings, fmt.Sprintf("executor pid %d is no longer alive; verify partial writes before resuming", lease.ExecutorPID))
			mustMarkUnverified = true
			if unverifiedReason == "" {
				unverifiedReason = "executor_process_lost"
			}
		}
	}

	// 4. Inspect Git state (HEAD movement, workcopy dirty files, master dirty draft integrity).
	if lease.IsGitRepo {
		if !report.SourceDirectoryMissing {
			srcGit := inspectGitDirectory(ctx, lease.SourceRootPath)
			report.CurrentSourceHead = srcGit.HeadCommit
			if lease.BaseCommit != "" && srcGit.HeadCommit != "" && srcGit.HeadCommit != lease.BaseCommit {
				report.BranchHeadMoved = true
				report.Healthy = false
				report.Findings = append(report.Findings, fmt.Sprintf("source branch HEAD moved from %s to %s", shortSHA(lease.BaseCommit), shortSHA(srcGit.HeadCommit)))
				if req.MarkNeedsVerificationOnDrift && !mustMarkUnverified {
					mustMarkUnverified = true
					unverifiedReason = "branch_head_moved"
				}
			}

			intact, changed := verifyMasterDraftIntegrity(lease.SourceRootPath, lease.PreExistingDirtyFiles)
			report.MasterDraftIntact = intact
			if !intact {
				report.MasterEditedSinceBind = true
				report.MasterChangedFiles = append(report.MasterChangedFiles, changed...)
			}
			// Also detect brand-new uncommitted edits master made in SourceRootPath since bind.
			if curMasterDirty, dErr := captureMasterDirtySnapshots(ctx, lease.SourceRootPath); dErr == nil {
				known := make(map[string]bool, len(lease.PreExistingDirtyFiles))
				for _, f := range lease.PreExistingDirtyFiles {
					known[f.Path] = true
				}
				for _, cur := range curMasterDirty {
					if !known[cur.Path] {
						report.MasterEditedSinceBind = true
						if !slices.Contains(report.MasterChangedFiles, cur.Path) {
							report.MasterChangedFiles = append(report.MasterChangedFiles, cur.Path)
						}
					}
				}
				slices.Sort(report.MasterChangedFiles)
			}
			if report.MasterEditedSinceBind {
				report.Findings = append(report.Findings, fmt.Sprintf("master working copy edited since bind: %s", strings.Join(report.MasterChangedFiles, ", ")))
				if req.MarkNeedsVerificationOnDrift && !mustMarkUnverified {
					mustMarkUnverified = true
					unverifiedReason = "master_edited_workspace"
				}
			}
		}

		if !report.DirectoryMissing {
			wtGit := inspectGitDirectory(ctx, lease.WorkCopyPath)
			report.CurrentWorkCopyHead = wtGit.HeadCommit
			if changes, _, _, _, cErr := collectGitWorkCopyDiff(ctx, lease); cErr == nil {
				for _, ch := range changes {
					report.WorkCopyDirtyFiles = append(report.WorkCopyDirtyFiles, ch.Path)
				}
				slices.Sort(report.WorkCopyDirtyFiles)
			}
		}
	} else if !report.DirectoryMissing {
		// Non-Git drift check against BaseFileHashes.
		curHashes, _, hErr := hashDirectoryTargets(lease.WorkCopyPath, lease.WritableTargets)
		if hErr == nil {
			changed := diffHashMaps(lease.BaseFileHashes, curHashes)
			report.WorkCopyDirtyFiles = changed
			if len(changed) > 0 && !lease.DorothyOwned {
				report.MasterEditedSinceBind = true
				report.MasterChangedFiles = slices.Clone(changed)
				report.Findings = append(report.Findings, fmt.Sprintf("non-git target files changed since bind: %s", strings.Join(changed, ", ")))
				if req.MarkNeedsVerificationOnDrift && !mustMarkUnverified {
					mustMarkUnverified = true
					unverifiedReason = "non_git_target_modified"
				}
			}
		}
	}

	if mustMarkUnverified && lease.Status == model.WorktreeLeaseActive {
		updatedLease, updatedTask, mErr := e.store.MarkWorkCopyLeaseNeedsVerificationAtomic(lease.LeaseID, unverifiedReason)
		if mErr == nil {
			lease = updatedLease
			report.Status = updatedLease.Status
			report.NeedsVerification = true
		}
		if updatedTask != nil {
			e.syncTaskCache(*updatedTask)
			e.broadcastTaskChanged(*updatedTask)
		}
	} else if lease.Status == model.WorktreeLeaseActive {
		_, _ = e.store.UpdateWorkCopyLeaseAtomic(lease.LeaseID, func(rec *model.WorkCopyLease) error {
			rec.LastVerifiedAt = report.CheckedAt
			return nil
		})
	}

	switch {
	case report.DirectoryMissing:
		report.RecommendedAction = "rebind_fresh_worktree_or_release_after_audit"
	case report.ExecutorProcessMissing:
		report.RecommendedAction = "inspect_workcopy_dirty_files_then_resolve_verification"
	case report.BranchHeadMoved:
		report.RecommendedAction = "review_conflict_against_moved_head_before_merge"
	case report.MasterEditedSinceBind:
		report.RecommendedAction = "recheck_overlap_with_master_edits"
	case report.NeedsVerification:
		report.RecommendedAction = "verify_workcopy_state_before_new_writes"
	default:
		report.RecommendedAction = "continue"
	}

	return report, nil
}

// CleanupOwnedWorkCopy safely deletes ONLY Dorothy-owned temporary worktrees
// (<data-dir>/worktrees/*) or isolated non-Git copies (<data-dir>/workcopies/*)
// after verifying the lease is released and no unarchived dirty edits would be
// lost. Never deletes master's repo, active/unverified leases, or orphan
// unverified worktrees (P3-04 step 3).
func (e *Engine) CleanupOwnedWorkCopy(
	ctx context.Context,
	req CleanupWorkCopyRequest,
) (model.WorkCopyCleanupResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return model.WorkCopyCleanupResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}

	unlock := globalP304Locks.lock(e.p304DataDir())
	defer unlock()

	leaseID := strings.TrimSpace(req.LeaseID)
	if leaseID == "" {
		// Fail closed on untracked/orphan worktree paths with no verified lease record.
		target := strings.TrimSpace(req.TargetPath)
		return model.WorkCopyCleanupResult{
				WorkCopyPath: target,
				Cleaned:      false,
				RefusedCode:  "orphan_unverified_worktree",
				Reason:       "refusing automatic cleanup of orphan/untracked directory without a verified Dorothy-owned lease record",
			}, &ActionExecError{
				Status:  http.StatusConflict,
				Code:    "orphan_unverified_worktree",
				Message: fmt.Sprintf("refusing cleanup of orphan/unverified path %q", target),
			}
	}

	lease, found, err := e.store.GetWorkCopyLease(leaseID)
	if err != nil {
		return model.WorkCopyCleanupResult{}, translateWorkCopyError(err)
	}
	if !found {
		return model.WorkCopyCleanupResult{
			LeaseID:     leaseID,
			Cleaned:     false,
			RefusedCode: "orphan_unverified_worktree",
			Reason:      "lease record not found; refusing cleanup",
		}, &ActionExecError{Status: http.StatusNotFound, Code: "not_found", Message: fmt.Sprintf("work copy lease %q not found", leaseID)}
	}

	res := model.WorkCopyCleanupResult{
		LeaseID:      lease.LeaseID,
		WorkCopyPath: lease.WorkCopyPath,
	}

	if lease.CleanedUp {
		res.Cleaned = true
		res.CleanedAt = lease.CleanedUpAt
		res.Reason = "already_cleaned_up"
		return res, nil
	}

	// Guard 1: Must be Dorothy-owned (NEVER delete master's repository or non-owned directory).
	if !lease.DorothyOwned || storage.PathCompareKey(lease.WorkCopyPath) == storage.PathCompareKey(lease.SourceRootPath) {
		res.RefusedCode = "not_dorothy_owned"
		res.Reason = "refusing to delete non-Dorothy-owned or master working directory"
		return res, &ActionExecError{Status: http.StatusForbidden, Code: res.RefusedCode, Message: res.Reason}
	}

	// Guard 2: Canonical path MUST be strictly inside <data-dir>/worktrees or <data-dir>/workcopies.
	allowedRoot := e.p304WorktreesRoot()
	if lease.IsolationMode == model.WorkCopyModeNonGitIsolatedDir {
		allowedRoot = e.p304NonGitWorkcopiesRoot()
	}
	within, wErr := storage.IsStrictlyWithinDir(allowedRoot, lease.WorkCopyPath)
	if wErr != nil || !within {
		res.RefusedCode = "path_outside_managed_root"
		res.Reason = fmt.Sprintf("refusing cleanup: path %q is not strictly inside managed root %q", lease.WorkCopyPath, allowedRoot)
		return res, &ActionExecError{Status: http.StatusForbidden, Code: res.RefusedCode, Message: res.Reason}
	}

	// Guard 3: Lease MUST be released (never clean up active or needs_verification leases).
	if lease.Status != model.WorktreeLeaseReleased {
		res.RefusedCode = "lease_not_released"
		res.Reason = fmt.Sprintf("refusing cleanup while lease %s status is %s", lease.LeaseID, lease.Status)
		return res, &ActionExecError{Status: http.StatusConflict, Code: res.RefusedCode, Message: res.Reason}
	}

	// Guard 4: Refuse to discard unarchived dirty changes unless explicitly confirmed.
	// Fail CLOSED when diff collection errors (e.g. corrupt repo, unreachable BaseCommit,
	// or permission errors) so unreadable/dirty worktrees are never deleted accidentally.
	// Also verify that any previously archived artifact snapshot still covers the current
	// dirty file hashes so post-submission edits are never silently discarded.
	if info, sErr := os.Stat(lease.WorkCopyPath); sErr == nil && info.IsDir() {
		var currentChanges []model.WorkCopyFileChange
		var diffErr error
		if lease.IsGitRepo && lease.BaseCommit != "" {
			currentChanges, _, _, _, diffErr = collectGitWorkCopyDiff(ctx, lease)
		} else {
			currentChanges, _, _, diffErr = collectNonGitWorkCopyDiff(ctx, lease)
		}
		explicitDiscard := req.AllowDiscardUnarchived && strings.TrimSpace(req.ConfirmReason) != ""
		if diffErr != nil && !explicitDiscard {
			res.RefusedCode = "cleanup_refused_diff_failed"
			res.Reason = fmt.Sprintf("refusing cleanup of work copy %q: unable to verify dirty state (%v)", lease.WorkCopyPath, diffErr)
			return res, &ActionExecError{Status: http.StatusConflict, Code: res.RefusedCode, Message: res.Reason}
		}
		dirty := len(currentChanges) > 0
		coveredByArchive := false
		if dirty && lease.ArtifactVersion > 0 && strings.TrimSpace(lease.LatestArtifactID) != "" {
			if art, okArt, aErr := e.store.GetWorkCopyArtifact(lease.LatestArtifactID); aErr == nil && okArt {
				coveredByArchive = fileChangesMatchArchive(currentChanges, art.ChangedFiles)
			}
		}
		if dirty && !coveredByArchive && !explicitDiscard {
			res.RefusedCode = "cleanup_refused_unarchived_dirty"
			res.Reason = fmt.Sprintf("refusing cleanup of dirty work copy %q without matching archived artifact snapshot or explicit discard confirmation", lease.WorkCopyPath)
			return res, &ActionExecError{Status: http.StatusConflict, Code: res.RefusedCode, Message: res.Reason}
		}

		if lease.IsGitRepo {
			if _, srcErr := os.Stat(lease.SourceRootPath); srcErr == nil {
				if _, rmErr := runGitCommand(ctx, lease.SourceRootPath, "worktree", "remove", "--force", lease.WorkCopyPath); rmErr != nil {
					// If git worktree metadata was already pruned, safely remove directory strictly inside worktrees root.
					if rmAllErr := os.RemoveAll(lease.WorkCopyPath); rmAllErr != nil {
						return res, &ActionExecError{Status: http.StatusInternalServerError, Code: "cleanup_failed", Message: fmt.Sprintf("remove git worktree %q: %v (fallback: %v)", lease.WorkCopyPath, rmErr, rmAllErr)}
					}
				}
				_, _ = runGitCommand(ctx, lease.SourceRootPath, "worktree", "prune")
			} else {
				if rmErr := os.RemoveAll(lease.WorkCopyPath); rmErr != nil {
					return res, &ActionExecError{Status: http.StatusInternalServerError, Code: "cleanup_failed", Message: fmt.Sprintf("remove orphaned git worktree dir %q: %v", lease.WorkCopyPath, rmErr)}
				}
			}
		} else {
			if rmErr := os.RemoveAll(lease.WorkCopyPath); rmErr != nil {
				return res, &ActionExecError{Status: http.StatusInternalServerError, Code: "cleanup_failed", Message: fmt.Sprintf("remove isolated copy %q: %v", lease.WorkCopyPath, rmErr)}
			}
		}
	}

	now := e.now().UTC()
	_, _ = e.store.UpdateWorkCopyLeaseAtomic(lease.LeaseID, func(rec *model.WorkCopyLease) error {
		rec.CleanedUp = true
		rec.CleanedUpAt = now
		return nil
	})
	res.Cleaned = true
	res.CleanedAt = now
	res.Reason = "cleaned_dorothy_owned_workcopy"
	return res, nil
}

// DelegateTaskWithIsolatedWorkCopy prepares an isolated P3-04 working copy for
// the target project (preserving logical WorkspaceID on the source repo while
// running the delegated P3-01 ACP fork inside its own Dorothy-owned Git worktree
// or isolated working copy) and binds the lease to the created TaskID, AttemptID,
// and SegmentID with unified AttemptID & workspace boundary enforcement.
func (e *Engine) DelegateTaskWithIsolatedWorkCopy(
	ctx context.Context,
	caller model.CallerIdentity,
	req DelegateWithWorkCopyRequest,
) (DelegateWithWorkCopyResult, *ActionExecError) {
	if err := e.ensureRunning(); err != nil {
		return DelegateWithWorkCopyResult{}, &ActionExecError{Status: http.StatusServiceUnavailable, Code: "engine_not_running", Message: err.Error()}
	}
	if e.standalone {
		return DelegateWithWorkCopyResult{}, &ActionExecError{Status: http.StatusNotFound, Code: "unavailable_in_standalone", Message: ErrStandaloneInference.Error()}
	}

	delReq := req.Delegation
	parentRefOrID := strings.TrimSpace(delReq.ParentSegmentID)
	if parentRefOrID == "" {
		if caller.Kind == model.CallerSegmentAttempt && caller.SegmentID != "" {
			parentRefOrID = caller.SegmentID
		} else {
			parentRefOrID = "main"
		}
	}
	parentNode, parentBr, err := e.store.ResolveSegmentOrRef(parentRefOrID)
	if err != nil {
		return DelegateWithWorkCopyResult{}, translateStorageError(err)
	}
	if parentNode.Role == model.SegmentRoleDream || parentBr.ReadOnly {
		return DelegateWithWorkCopyResult{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "dream_readonly",
			Message: "cannot delegate from read-only dream segment",
		}
	}
	isMaster := caller.Kind == model.CallerOwnerClient || (!e.standalone && caller.Kind == model.CallerLocalCLI)
	if parentTakenOver, _ := segmentTakenOverState(parentBr, parentNode); parentTakenOver && !isMaster {
		return DelegateWithWorkCopyResult{}, &ActionExecError{
			Status:  http.StatusConflict,
			Code:    "takeover_active",
			Message: fmt.Sprintf("parent branch %q is taken over by master; automatic delegation is paused", parentBr.Ref),
		}
	}
	if caller.Kind == model.CallerSegmentAttempt && !caller.Scope.AllowFork {
		return DelegateWithWorkCopyResult{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "fork_forbidden",
			Message: fmt.Sprintf("segment %q is not permitted to delegate/fork child segments", caller.SegmentID),
		}
	}
	if parentNode.WorkspaceID != "" && !e.callerAllowsWorkspace(caller, parentNode.WorkspaceID) {
		return DelegateWithWorkCopyResult{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("parent segment %q workspace %q is outside caller scope", parentNode.SegmentID, parentNode.WorkspaceID),
		}
	}

	// Enforce caller workspace scope & registered RootPath boundary BEFORE touching disk.
	wsID := strings.TrimSpace(delReq.WorkspaceID)
	srcDir := strings.TrimSpace(delReq.WorkspaceDir)
	isUnrestricted := e.callerAllowsWorkspace(caller, "__unrestricted_probe__")
	if wsID != "" && !e.callerAllowsWorkspace(caller, wsID) {
		return DelegateWithWorkCopyResult{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("target workspace %q is outside caller scope", wsID),
		}
	}
	if srcDir != "" && wsID == "" && !isUnrestricted {
		return DelegateWithWorkCopyResult{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: "workspace-restricted caller cannot bind arbitrary workspace_dir",
		}
	}
	if wsID != "" {
		ws, found, wErr := e.store.GetWorkspace(wsID)
		if wErr != nil {
			return DelegateWithWorkCopyResult{}, translateStorageError(wErr)
		}
		if !found && !isUnrestricted {
			return DelegateWithWorkCopyResult{}, &ActionExecError{
				Status:  http.StatusForbidden,
				Code:    "workspace_out_of_scope",
				Message: fmt.Sprintf("workspace %q is not registered in caller scope", wsID),
			}
		}
		if found && strings.TrimSpace(ws.RootPath) != "" {
			if srcDir != "" {
				verifiedDir, ok := isPathWithinWorkspaceRoot(ws.RootPath, srcDir)
				if !ok {
					return DelegateWithWorkCopyResult{}, &ActionExecError{
						Status:  http.StatusForbidden,
						Code:    "workspace_out_of_scope",
						Message: fmt.Sprintf("workspace_dir %q lies outside registered root %q for workspace %q", srcDir, ws.RootPath, wsID),
					}
				}
				srcDir = verifiedDir
			} else {
				srcDir = ws.RootPath
			}
		}
	}
	if srcDir == "" {
		return DelegateWithWorkCopyResult{}, &ActionExecError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "delegation workspace_dir or workspace_id is required"}
	}

	// Prepare isolated working copy under a provisional holder, then rebind atomically
	// to the authoritative delegated TaskID, AttemptID, and SegmentID once forked.
	provisionalSeg := fmt.Sprintf("pending-delegate-%d", p304WorkDirSeq.Add(1))
	prep, pErr := e.PrepareWorkCopy(ctx, PrepareWorkCopyRequest{
		TaskID:                     delReq.TaskID,
		SegmentID:                  provisionalSeg,
		WorkspaceID:                wsID,
		SourceDir:                  srcDir,
		WritableTargets:            req.WritableTargets,
		DirectInPlace:              req.DirectInPlace,
		PreferIsolatedDirForNonGit: req.PreferIsolatedDirForNonGit,
		Reason:                     "delegated_task_isolation",
	})
	if pErr != nil {
		return DelegateWithWorkCopyResult{}, pErr
	}

	rollbackWorkCopy := func() {
		_, _ = e.ReleaseWorkCopyLease(prep.Lease.LeaseID, provisionalSeg, "delegation_not_launched")
		if prep.CreatedIsolatedCopy {
			_, _ = e.CleanupOwnedWorkCopy(ctx, CleanupWorkCopyRequest{
				LeaseID:                prep.Lease.LeaseID,
				AllowDiscardUnarchived: true,
				ConfirmReason:          "delegation_rollback_unused_workcopy",
			})
		}
	}

	// Verify caller is authorized for the resolved logical workspace before forking.
	if prep.WorkspaceID != "" && !e.callerAllowsWorkspace(caller, prep.WorkspaceID) {
		rollbackWorkCopy()
		return DelegateWithWorkCopyResult{}, &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "workspace_out_of_scope",
			Message: fmt.Sprintf("resolved workspace %q is outside caller scope", prep.WorkspaceID),
		}
	}

	// Launch lossless P3-01 fork bound to logical prep.WorkspaceID and isolated prep.Lease.WorkCopyPath.
	boundary := e.BuildVerificationBoundaryNote()
	anchorID, anchorText, forkFromID := e.resolveMasterAnchorMessage(parentNode, delReq.AnchorMasterMsgID)
	cfg := e.getConfig()
	parentHarness := firstNonEmptyHarness(parentNode.ActualHarness, parentNode.Harness, cfg.Harness.Kind)
	parentModel := firstNonEmptyString(parentNode.ActualModel, parentNode.Model, cfg.Harness.Model)
	targetHarness := firstNonEmptyHarness(delReq.Harness, parentHarness)
	targetModel := firstNonEmptyString(strings.TrimSpace(delReq.Model), parentModel)
	requestedEffort := firstNonEmptyString(strings.TrimSpace(delReq.Effort), cfg.Harness.Effort)

	task, execErr := e.ensureDelegationTask(caller, delReq, parentNode, prep.WorkspaceID, prep.Lease.WorkCopyPath, anchorID, targetHarness, targetModel)
	if execErr != nil {
		rollbackWorkCopy()
		return DelegateWithWorkCopyResult{}, execErr
	}
	forkBrief := formatDelegationForkBrief(task, delReq, prep.WorkspaceID, prep.Lease.WorkCopyPath, anchorID, anchorText)

	recordWaiting := func(waitCode, waitReason string) (DelegateWithWorkCopyResult, *ActionExecError) {
		rollbackWorkCopy()
		reason := strings.TrimSpace(waitReason)
		if reason == "" {
			reason = waitCode
		}
		fullWait := waitCode + ": " + reason
		if strings.HasPrefix(reason, waitCode+":") {
			fullWait = reason
		}
		if parked, uErr := e.store.UpdateTaskWithVersion(task.ID, nil, "core:delegation-wait", func(t *model.ManagedTask) error {
			if t.Status != "completed" && t.Status != "cancelled" {
				t.Status = "blocked"
			}
			t.WaitingReason = fullWait
			t.FailureReason = reason
			t.AvailableActions = model.ComputeTaskAvailableActions(*t)
			return nil
		}); uErr == nil {
			task = parked
			e.syncTaskCache(task)
			e.broadcastTaskChanged(task)
		}
		return DelegateWithWorkCopyResult{
			Delegation: TaskDelegationResult{
				Delegated:         false,
				Waiting:           true,
				WaitingCode:       waitCode,
				WaitingReason:     fullWait,
				Registration:      DelegationRegistration{TaskID: task.ID},
				Task:              task,
				AnchorMasterMsgID: anchorID,
				AnchorMasterText:  anchorText,
				ForkBrief:         forkBrief,
				Boundary:          boundary,
			},
			WorkCopy: prep,
		}, nil
	}

	if avail, availReason, ok := e.GetHarnessAvailability(string(targetHarness)); ok {
		switch avail {
		case model.AvailabilityUnauthenticated:
			return recordWaiting("harness_unauthenticated", firstNonEmptyString(availReason, fmt.Sprintf("harness %q is not authenticated", targetHarness)))
		case model.AvailabilityNotInstalled, model.AvailabilityUnreachable:
			return recordWaiting("driver_unavailable", firstNonEmptyString(availReason, fmt.Sprintf("harness %q is %s", targetHarness, avail)))
		case model.AvailabilityQuotaExhausted:
			return recordWaiting("quota_exhausted", firstNonEmptyString(availReason, fmt.Sprintf("harness %q quota exhausted", targetHarness)))
		case model.AvailabilityPolicyBlocked:
			return recordWaiting("combination_changed", firstNonEmptyString(availReason, fmt.Sprintf("harness %q blocked by policy", targetHarness)))
		}
	}

	branchRef := strings.TrimSpace(delReq.BranchRef)
	if branchRef == "" {
		branchRef = fmt.Sprintf("task/%s-att-%d", task.ID, task.AttemptCount+1)
	}
	forkReq := model.SegmentForkRequest{
		ParentSegmentID:     parentNode.SegmentID,
		BranchRef:           branchRef,
		Role:                model.SegmentRoleTask,
		ForkFromMsgID:       forkFromID,
		AnchorMasterMsgID:   anchorID,
		Brief:               forkBrief,
		WorkspaceID:         prep.WorkspaceID,
		WorkspaceDir:        prep.Lease.WorkCopyPath,
		TaskID:              task.ID,
		Harness:             targetHarness,
		Model:               targetModel,
		ExplicitMasterGrant: delReq.ExplicitMasterGrant,
		Constraints:         firstNonNilConstraints(delReq.ModelConstraints, task.ModelConstraints),
		RequestedScope:      delReq.RequestedScope,
		AllowFork:           delReq.AllowFork,
	}

	forkPurpose, oneShotGrant := e.resolveForkPolicy(caller, forkReq, model.SegmentRoleTask, targetHarness, targetModel)
	preDec := e.EvaluateModelInvocation(string(targetHarness), targetModel, forkPurpose, oneShotGrant, "", task.ID, forkReq.Constraints)
	if !preDec.Allowed {
		waitCode := "combination_changed"
		if preDec.Code == "model_autonomous_forbidden" || preDec.Code == "model_policy_blocked" {
			waitCode = preDec.Code
		}
		return recordWaiting(waitCode, preDec.Reason)
	}

	prevBr, prevBrExisted, _ := e.store.GetBranch(model.NormalizeBranchRef(branchRef))
	prevTask := task

	e.syncAuthAttemptSeqFromStore()
	forkRes, fErr := e.ForkSegmentLossless(ctx, caller, forkReq)
	if fErr != nil {
		waitCode, waitReason, isWaitable := e.classifyDelegationLaunchError(targetHarness, fErr)
		if !isWaitable {
			rollbackWorkCopy()
			return DelegateWithWorkCopyResult{}, fErr
		}
		return recordWaiting(waitCode, waitReason)
	}

	childNode := forkRes.Fork.Segment
	childBr := forkRes.Fork.Branch
	childGrant := forkRes.Grant

	var actualModel, actualEffort, loginFP string
	var hasMeta bool
	e.slotsMu.RLock()
	childSlot := e.slots[childNode.SegmentID]
	e.slotsMu.RUnlock()
	if childSlot != nil {
		childSlot.stateMu.RLock()
		c := childSlot.acpClient
		sessID := childSlot.acpSessionID
		childSlot.stateMu.RUnlock()
		if c != nil {
			if strings.TrimSpace(delReq.Effort) != "" && sessID != "" {
				if setter, ok := c.(interface {
					SetEffort(context.Context, string, string) error
				}); ok {
					_ = setter.SetEffort(ctx, sessID, strings.TrimSpace(delReq.Effort))
				}
			}
			if mp, ok := c.(interface {
				SessionMetadata() acpclient.ProbeResult
			}); ok {
				hasMeta = true
				meta := mp.SessionMetadata()
				actualModel = strings.TrimSpace(meta.CurrentModel)
				actualEffort = strings.TrimSpace(meta.CurrentEffort)
				loginFP = strings.TrimSpace(meta.LoginEnvFingerprint)
			}
		}
	}

	vStatus, vReason, vErr := e.VerifyActualSessionModel(
		string(targetHarness),
		targetModel,
		actualModel,
		hasMeta,
		forkPurpose,
		oneShotGrant,
		childNode.SegmentID,
		task.ID,
		forkReq.Constraints,
	)
	if vErr != nil {
		e.rollbackFailedFork(childNode, childBr.Ref, prevBr, prevBrExisted, prevTask, true, "combination_changed")
		return recordWaiting("combination_changed", firstNonEmptyString(vReason, vErr.Error()))
	}
	if expFP := strings.TrimSpace(delReq.ExpectedLoginFingerprint); expFP != "" && loginFP != "" && expFP != loginFP {
		reason := fmt.Sprintf("login environment fingerprint changed for harness %q (expected %q, observed %q)", targetHarness, expFP, loginFP)
		e.rollbackFailedFork(childNode, childBr.Ref, prevBr, prevBrExisted, prevTask, true, "combination_changed")
		return recordWaiting("combination_changed", reason)
	}

	effectiveActualModel := firstNonEmptyString(actualModel, targetModel)
	effectiveActualEffort := firstNonEmptyString(actualEffort, requestedEffort)
	if savedNode, mErr := e.store.UpdateSegmentModelStateAtomic(childNode.SegmentID, storage.SegmentModelStatePatch{
		SetRequested:            true,
		RequestedHarness:        targetHarness,
		RequestedModel:          targetModel,
		RequestedEffort:         requestedEffort,
		SetActual:               true,
		ActualHarness:           targetHarness,
		ActualModel:             effectiveActualModel,
		ActualEffort:            effectiveActualEffort,
		ModelVerificationStatus: vStatus,
		ModelVerificationReason: vReason,
	}); mErr == nil {
		childNode = savedNode
	}

	if loginFP == "" {
		if pol, ok := e.GetHarnessPolicy(string(targetHarness)); ok {
			loginFP = strings.TrimSpace(pol.LoginEnvFingerprint)
		}
	}
	updatedTask, att, aErr := e.store.CreateTaskAttemptAtomic(task.ID, model.TaskAttempt{
		ID:                  childGrant.AttemptID,
		SegmentID:           childNode.SegmentID,
		ParentSegmentID:     parentNode.SegmentID,
		BranchRef:           childBr.Ref,
		Harness:             targetHarness,
		Model:               effectiveActualModel,
		WorktreePath:        prep.Lease.WorkCopyPath,
		WorktreeLeaseID:     prep.Lease.LeaseID,
		LoginEnvFingerprint: loginFP,
		Status:              model.AttemptStatusActive,
		MaxRetries:          storage.DefaultTaskMaxRetries,
	}, model.AttemptStatusSuperseded, nil, caller.SourceLabel())
	if aErr != nil {
		e.rollbackFailedFork(childNode, childBr.Ref, prevBr, prevBrExisted, prevTask, true, "attempt_registration_failed")
		rollbackWorkCopy()
		return DelegateWithWorkCopyResult{}, translateStorageError(aErr)
	}
	e.syncTaskCache(updatedTask)
	e.broadcastTaskChanged(updatedTask)

	boundLease, uErr := e.store.RebindWorkCopyLeaseIdentityAtomic(
		prep.Lease.LeaseID,
		provisionalSeg,
		updatedTask.ID,
		att.ID,
		childNode.SegmentID,
	)
	if uErr != nil {
		// Fail closed: never return Delegated=true while the persisted work-copy lease
		// remains orphaned on provisionalSeg.
		e.rollbackFailedFork(childNode, childBr.Ref, prevBr, prevBrExisted, prevTask, true, "workcopy_lease_rebind_failed")
		rollbackWorkCopy()
		return DelegateWithWorkCopyResult{}, translateWorkCopyError(uErr)
	}
	prep.Lease = boundLease

	slotInfo, _ := e.InspectDriverSlot(childNode.SegmentID)
	slotInfo.AttemptID = att.ID
	slotInfo.ForkMethod = forkRes.Method
	slotInfo.ActualModel = effectiveActualModel
	slotInfo.ActualEffort = effectiveActualEffort
	slotInfo.LoginEnvFingerprint = loginFP
	slotInfo.VerificationStatus = vStatus
	slotInfo.VerificationReason = vReason

	visibleActions := e.visibleActionsForSegmentScope(childNode.SegmentID, childGrant.AttemptID, childNode.Scope)
	attCopy := att
	segCopy := childNode
	brCopy := childBr
	grantCopy := childGrant
	delRes := TaskDelegationResult{
		Delegated: true,
		Registration: DelegationRegistration{
			TaskID:        updatedTask.ID,
			AttemptID:     att.ID,
			AttemptEpoch:  att.Epoch,
			BranchRef:     childBr.Ref,
			FullBranchRef: childBr.FullRef,
			SegmentID:     childNode.SegmentID,
			DriverSlot:    slotInfo,
		},
		Task:               updatedTask,
		Attempt:            &attCopy,
		Segment:            &segCopy,
		Branch:             &brCopy,
		Grant:              &grantCopy,
		AnchorMasterMsgID:  anchorID,
		AnchorMasterText:   anchorText,
		ForkBrief:          forkBrief,
		WakeupPrompt:       forkRes.WakeupPrompt,
		VisibleDoroActions: visibleActions,
		MarkdownPath:       childNode.MarkdownPath,
		Boundary:           boundary,
	}

	return DelegateWithWorkCopyResult{
		Delegation: delRes,
		WorkCopy:   prep,
	}, nil
}

// ReconcileWorkCopyLeasesOnStartup inspects all persisted active WorkCopyLeases
// after Core startup/restart and transitions any lease whose working directory
// is missing or whose recorded ExecutorPID is no longer alive to needs_verification.
func (e *Engine) ReconcileWorkCopyLeasesOnStartup(
	ctx context.Context,
	processAlive func(int) bool,
) ([]model.WorkCopyVerificationReport, error) {
	if err := e.ensureRunning(); err != nil {
		return nil, err
	}
	leases, err := e.store.ListWorkCopyLeases("", "")
	if err != nil {
		return nil, err
	}
	reports := make([]model.WorkCopyVerificationReport, 0)
	for _, lease := range leases {
		if lease.Status != model.WorktreeLeaseActive {
			continue
		}
		rep, rErr := e.ReverifyWorkCopy(ctx, ReverifyWorkCopyRequest{
			LeaseID:             lease.LeaseID,
			Trigger:             "startup_reconcile",
			ProcessAliveChecker: processAlive,
		})
		if rErr == nil {
			reports = append(reports, rep)
		}
	}
	return reports, nil
}

// --- Internal Git, Diff, Hashing & Path Helpers ---

type gitDirectoryInfo struct {
	IsGitRepo  bool
	TopLevel   string
	CommonDir  string
	HeadCommit string
	Branch     string
}

func inspectGitDirectory(ctx context.Context, dir string) gitDirectoryInfo {
	outTop, err := runGitCommand(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return gitDirectoryInfo{}
	}
	topRaw := strings.TrimSpace(string(outTop))
	if topRaw == "" {
		return gitDirectoryInfo{}
	}
	topCanon, err := storage.CanonicalTargetPath(topRaw)
	if err != nil {
		topCanon = filepath.Clean(filepath.FromSlash(topRaw))
	}

	var commonCanon string
	if outCommon, cErr := runGitCommand(ctx, topCanon, "rev-parse", "--git-common-dir"); cErr == nil {
		rawCommon := strings.TrimSpace(string(outCommon))
		if rawCommon != "" {
			if !filepath.IsAbs(filepath.FromSlash(rawCommon)) {
				rawCommon = filepath.Join(topCanon, filepath.FromSlash(rawCommon))
			}
			if c, err := storage.CanonicalTargetPath(rawCommon); err == nil {
				commonCanon = c
			} else {
				commonCanon = filepath.Clean(filepath.FromSlash(rawCommon))
			}
		}
	}

	var headCommit string
	if outHead, hErr := runGitCommand(ctx, topCanon, "rev-parse", "--verify", "HEAD"); hErr == nil {
		headCommit = strings.TrimSpace(string(outHead))
	}

	branch := "HEAD"
	if outBr, bErr := runGitCommand(ctx, topCanon, "symbolic-ref", "--short", "HEAD"); bErr == nil {
		if b := strings.TrimSpace(string(outBr)); b != "" {
			branch = b
		}
	}

	return gitDirectoryInfo{
		IsGitRepo:  true,
		TopLevel:   topCanon,
		CommonDir:  commonCanon,
		HeadCommit: headCommit,
		Branch:     branch,
	}
}

func runGitCommand(ctx context.Context, dir string, args ...string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	if strings.TrimSpace(dir) != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = strings.TrimSpace(stdout.String())
		}
		if errMsg != "" {
			return stdout.Bytes(), fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, errMsg)
		}
		return stdout.Bytes(), fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.Bytes(), nil
}

func runGitMergeFile(
	ctx context.Context,
	leftFile, baseFile, rightFile string,
	leftLabel, baseLabel, rightLabel string,
) (string, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(
		ctx,
		"git", "merge-file", "-p",
		"-L", leftLabel,
		"-L", baseLabel,
		"-L", rightLabel,
		leftFile, baseFile, rightFile,
	)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.String(), false, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code := exitErr.ExitCode()
		if code >= 1 && code <= 127 {
			return stdout.String(), true, nil
		}
	}
	return "", false, fmt.Errorf("git merge-file failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
}

func captureMasterDirtySnapshots(ctx context.Context, repoRoot string) ([]model.WorkCopyDirtySnapshot, error) {
	out, err := runGitCommand(ctx, repoRoot, "status", "--porcelain=v1", "-z", "-uall")
	if err != nil {
		return nil, err
	}
	entries := bytes.Split(out, []byte{0})
	snaps := make([]model.WorkCopyDirtySnapshot, 0)
	for i := 0; i < len(entries); i++ {
		raw := entries[i]
		if len(raw) < 4 {
			continue
		}
		statusCode := string(raw[:2])
		// Preserve exact NUL-delimited filename bytes (including any leading/trailing spaces).
		relPath := filepath.ToSlash(string(raw[3:]))
		// For rename/copy entries in -z mode, the next NUL-delimited token is the original path.
		if len(statusCode) == 2 && (statusCode[0] == 'R' || statusCode[0] == 'C' || statusCode[1] == 'R' || statusCode[1] == 'C') {
			i++
		}
		if relPath == "" {
			continue
		}
		absPath := filepath.Join(repoRoot, filepath.FromSlash(relPath))
		snap := model.WorkCopyDirtySnapshot{
			Path:      relPath,
			GitStatus: strings.TrimSpace(statusCode),
		}
		if size, hash, exists, hErr := hashFile(absPath); hErr == nil && exists {
			snap.Exists = true
			snap.SizeBytes = size
			snap.SHA256 = hash
		}
		snaps = append(snaps, snap)
	}
	slices.SortFunc(snaps, func(a, b model.WorkCopyDirtySnapshot) int {
		return cmp.Compare(a.Path, b.Path)
	})
	return snaps, nil
}

func verifyMasterDraftIntegrity(sourceRoot string, baseline []model.WorkCopyDirtySnapshot) (bool, []string) {
	if len(baseline) == 0 {
		return true, nil
	}
	var modified []string
	for _, snap := range baseline {
		absPath := filepath.Join(sourceRoot, filepath.FromSlash(snap.Path))
		size, hash, exists, err := hashFile(absPath)
		if err != nil || exists != snap.Exists || size != snap.SizeBytes || hash != snap.SHA256 {
			modified = append(modified, snap.Path)
		}
	}
	slices.Sort(modified)
	return len(modified) == 0, modified
}

func collectGitWorkCopyDiff(
	ctx context.Context,
	lease model.WorkCopyLease,
) ([]model.WorkCopyFileChange, string, bool, string, error) {
	wtDir := lease.WorkCopyPath
	baseCommit := lease.BaseCommit

	curHeadOut, _ := runGitCommand(ctx, wtDir, "rev-parse", "--verify", "HEAD")
	curCommit := strings.TrimSpace(string(curHeadOut))

	nameStatusOut, err := runGitCommand(ctx, wtDir, "diff", "--name-status", "--no-renames", "-z", baseCommit)
	if err != nil {
		return nil, "", false, curCommit, err
	}
	changes := parseGitNameStatusZ(nameStatusOut)
	seen := make(map[string]bool, len(changes))
	for i := range changes {
		seen[changes[i].Path] = true
		enrichFileChange(wtDir, &changes[i])
	}

	untrackedOut, err := runGitCommand(ctx, wtDir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, "", false, curCommit, err
	}
	var untrackedPaths []string
	for _, raw := range bytes.Split(untrackedOut, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		rel := filepath.ToSlash(string(raw))
		if rel == "" || seen[rel] {
			continue
		}
		seen[rel] = true
		ch := model.WorkCopyFileChange{
			Path:   rel,
			Status: "untracked",
		}
		enrichFileChange(wtDir, &ch)
		changes = append(changes, ch)
		untrackedPaths = append(untrackedPaths, rel)
	}
	slices.SortFunc(changes, func(a, b model.WorkCopyFileChange) int {
		return cmp.Compare(a.Path, b.Path)
	})
	slices.Sort(untrackedPaths)

	diffOut, err := runGitCommand(ctx, wtDir, "diff", "--no-color", "--no-ext-diff", baseCommit)
	if err != nil {
		return nil, "", false, curCommit, err
	}

	var patchBuf bytes.Buffer
	patchBuf.Write(diffOut)
	truncated := false

	for _, rel := range untrackedPaths {
		abs := filepath.Join(wtDir, filepath.FromSlash(rel))
		data, rErr := os.ReadFile(abs)
		if rErr != nil {
			continue
		}
		if isBinaryBytes(data) {
			fmt.Fprintf(&patchBuf, "\ndiff --git a/%s b/%s\nnew file mode 100644\nBinary file %s (%d bytes, sha256=%s)\n",
				rel, rel, rel, len(data), sha256Hex(data))
			continue
		}
		if len(data) > p304MaxDiffFileBytes {
			truncated = true
			fmt.Fprintf(&patchBuf, "\ndiff --git a/%s b/%s\nnew file mode 100644\n# omitted large file (%d bytes, sha256=%s)\n",
				rel, rel, len(data), sha256Hex(data))
			continue
		}
		if patchBuf.Len() > 0 && !bytes.HasSuffix(patchBuf.Bytes(), []byte("\n")) {
			patchBuf.WriteByte('\n')
		}
		patchBuf.WriteString(synthesizeNewFileUnifiedDiff(rel, data))
	}

	patchStr := patchBuf.String()
	if len(patchStr) > p304MaxTotalPatchBytes {
		patchStr = patchStr[:p304MaxTotalPatchBytes] + "\n# [diff truncated due to size limit]\n"
		truncated = true
	}
	return changes, patchStr, truncated, curCommit, nil
}

func collectNonGitWorkCopyDiff(
	ctx context.Context,
	lease model.WorkCopyLease,
) ([]model.WorkCopyFileChange, string, bool, error) {
	curHashes, _, err := hashDirectoryTargets(lease.WorkCopyPath, lease.WritableTargets)
	if err != nil {
		return nil, "", false, err
	}
	baseHashes := lease.BaseFileHashes
	if baseHashes == nil {
		baseHashes = map[string]string{}
	}

	pathSet := make(map[string]bool)
	for p := range baseHashes {
		pathSet[p] = true
	}
	for p := range curHashes {
		pathSet[p] = true
	}
	var allPaths []string
	for p := range pathSet {
		allPaths = append(allPaths, p)
	}
	slices.Sort(allPaths)

	var changes []model.WorkCopyFileChange
	var patchBuf bytes.Buffer
	truncated := false
	hasSeparateSource := lease.DorothyOwned && storage.PathCompareKey(lease.SourceRootPath) != storage.PathCompareKey(lease.WorkCopyPath)

	for _, rel := range allPaths {
		baseH, hadBase := baseHashes[rel]
		curH, hasCur := curHashes[rel]
		if hadBase && hasCur && baseH == curH {
			continue
		}
		status := "modified"
		if !hadBase && hasCur {
			status = "added"
		} else if hadBase && !hasCur {
			status = "deleted"
		}
		ch := model.WorkCopyFileChange{
			Path:   rel,
			Status: status,
		}
		enrichFileChange(lease.WorkCopyPath, &ch)
		changes = append(changes, ch)

		if hasSeparateSource {
			origPath := filepath.Join(lease.SourceRootPath, filepath.FromSlash(rel))
			modPath := filepath.Join(lease.WorkCopyPath, filepath.FromSlash(rel))
			if status == "added" {
				if data, rErr := os.ReadFile(modPath); rErr == nil && !isBinaryBytes(data) && len(data) <= p304MaxDiffFileBytes {
					patchBuf.WriteString(synthesizeNewFileUnifiedDiff(rel, data))
				}
			} else if status == "modified" && !ch.IsBinary && !ch.Truncated {
				if diffText := runGitDiffNoIndex(ctx, origPath, modPath); diffText != "" {
					patchBuf.WriteString(diffText)
				}
			} else {
				fmt.Fprintf(&patchBuf, "# %s %s (sha256=%s size=%d)\n", status, rel, ch.SHA256, ch.SizeBytes)
			}
		} else {
			fmt.Fprintf(&patchBuf, "# %s %s (base_sha256=%s current_sha256=%s size=%d)\n", status, rel, baseH, curH, ch.SizeBytes)
		}
	}

	patchStr := patchBuf.String()
	if len(patchStr) > p304MaxTotalPatchBytes {
		patchStr = patchStr[:p304MaxTotalPatchBytes] + "\n# [diff truncated due to size limit]\n"
		truncated = true
	}
	return changes, patchStr, truncated, nil
}

func runGitDiffNoIndex(ctx context.Context, leftPath, rightPath string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "git", "diff", "--no-index", "--no-color", "--", leftPath, rightPath)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	_ = cmd.Run()
	return stdout.String()
}

func parseGitNameStatusZ(raw []byte) []model.WorkCopyFileChange {
	tokens := bytes.Split(raw, []byte{0})
	var out []model.WorkCopyFileChange
	for i := 0; i+1 < len(tokens); i += 2 {
		code := strings.TrimSpace(string(tokens[i]))
		rel := filepath.ToSlash(string(tokens[i+1]))
		if code == "" || rel == "" {
			continue
		}
		status := "modified"
		switch code[0] {
		case 'A':
			status = "added"
		case 'D':
			status = "deleted"
		case 'M', 'T', 'U':
			status = "modified"
		}
		out = append(out, model.WorkCopyFileChange{
			Path:   rel,
			Status: status,
		})
	}
	return out
}

func enrichFileChange(workCopyDir string, ch *model.WorkCopyFileChange) {
	if ch == nil || ch.Status == "deleted" {
		return
	}
	abs := filepath.Join(workCopyDir, filepath.FromSlash(ch.Path))
	info, err := os.Stat(abs)
	if err != nil || info.IsDir() {
		return
	}
	ch.SizeBytes = info.Size()
	if ch.SizeBytes > p304MaxDiffFileBytes {
		ch.Truncated = true
		ch.Note = fmt.Sprintf("large file (%d bytes); summarized by SHA-256", ch.SizeBytes)
	}
	if size, hash, exists, hErr := hashFile(abs); hErr == nil && exists {
		ch.SizeBytes = size
		ch.SHA256 = hash
	}
	if f, oErr := os.Open(abs); oErr == nil {
		// Read one byte past p304BinaryProbeBytes so we know accurately whether
		// the probe truncated mid-file (protecting multibyte UTF-8 at byte 8192).
		buf := make([]byte, p304BinaryProbeBytes+1)
		n, _ := f.Read(buf)
		_ = f.Close()
		if isBinaryProbe(buf[:min(n, p304BinaryProbeBytes)], n > p304BinaryProbeBytes) {
			ch.IsBinary = true
			ch.Note = fmt.Sprintf("binary file (%d bytes); summarized by SHA-256", ch.SizeBytes)
		}
	}
}

func synthesizeNewFileUnifiedDiff(rel string, data []byte) string {
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\n", rel, rel)
	b.WriteString("new file mode 100644\n")
	b.WriteString("--- /dev/null\n")
	fmt.Fprintf(&b, "+++ b/%s\n", rel)
	if len(lines) > 0 {
		fmt.Fprintf(&b, "@@ -0,0 +1,%d @@\n", len(lines))
		for _, line := range lines {
			b.WriteByte('+')
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func readGitBlobAtCommit(ctx context.Context, repoRoot, commit, relPath string) ([]byte, bool) {
	spec := fmt.Sprintf("%s:%s", commit, filepath.ToSlash(relPath))
	out, err := runGitCommand(ctx, repoRoot, "show", spec)
	if err != nil {
		return nil, false
	}
	return out, true
}

func readFileBytesOptional(path string) ([]byte, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	return data, true
}

func isBinaryBytes(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	truncated := len(data) > p304BinaryProbeBytes
	probe := data
	if truncated {
		probe = probe[:p304BinaryProbeBytes]
	}
	return isBinaryProbe(probe, truncated)
}

func isBinaryProbe(probe []byte, truncated bool) bool {
	if len(probe) == 0 {
		return false
	}
	if bytes.IndexByte(probe, 0) >= 0 {
		return true
	}
	if truncated {
		probe = trimTrailingIncompleteUTF8(probe)
	}
	return !utf8.Valid(probe)
}

// trimTrailingIncompleteUTF8 trims an incomplete trailing UTF-8 multibyte sequence
// produced when slicing a valid UTF-8 text file at a fixed byte boundary (e.g. 8192).
func trimTrailingIncompleteUTF8(b []byte) []byte {
	n := len(b)
	if n == 0 {
		return b
	}
	// Walk back over at most 3 UTF-8 continuation bytes (10xxxxxx) to find the lead byte.
	start := n - 1
	cont := 0
	for start >= 0 && (b[start]&0xC0) == 0x80 && cont < 3 {
		start--
		cont++
	}
	if start < 0 {
		return b
	}
	lead := b[start]
	if lead < 0x80 {
		return b
	}
	var expected int
	switch {
	case lead&0xE0 == 0xC0:
		expected = 2
	case lead&0xF0 == 0xE0:
		expected = 3
	case lead&0xF8 == 0xF0:
		expected = 4
	default:
		// Invalid lead byte; leave untouched so utf8.Valid reports invalid.
		return b
	}
	if n-start < expected {
		return b[:start]
	}
	return b
}

func writeFileAtomicP304(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".p304-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil && runtime.GOOS != "windows" {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hashFile(path string) (int64, string, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, "", false, nil
		}
		return 0, "", false, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return 0, "", false, err
	}
	if info.IsDir() {
		return 0, "", false, nil
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return 0, "", false, err
	}
	return n, hex.EncodeToString(h.Sum(nil)), true, nil
}

func hashDirectoryTargets(rootDir string, targets []string) (map[string]string, string, error) {
	canonRoot, err := storage.CanonicalTargetPath(rootDir)
	if err != nil {
		return nil, "", err
	}
	hashes := make(map[string]string)
	walkErr := filepath.WalkDir(canonRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, rErr := filepath.Rel(canonRoot, path)
		if rErr != nil {
			return nil
		}
		cleanRel := filepath.ToSlash(filepath.Clean(rel))
		if !storage.TargetAllowedByScope(cleanRel, targets) {
			return nil
		}
		_, h, exists, hErr := hashFile(path)
		if hErr == nil && exists {
			hashes[cleanRel] = h
		}
		return nil
	})
	if walkErr != nil {
		return nil, "", walkErr
	}

	keys := make([]string, 0, len(hashes))
	for k := range hashes {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	fpHash := sha256.New()
	for _, k := range keys {
		_, _ = fmt.Fprintf(fpHash, "%s=%s\n", k, hashes[k])
	}
	return hashes, hex.EncodeToString(fpHash.Sum(nil)), nil
}

func diffHashMaps(base, cur map[string]string) []string {
	seen := make(map[string]bool)
	var changed []string
	for k, v := range base {
		seen[k] = true
		if cur[k] != v {
			changed = append(changed, k)
		}
	}
	for k, v := range cur {
		if !seen[k] && base[k] != v {
			changed = append(changed, k)
		}
	}
	slices.Sort(changed)
	return changed
}

func copyNonGitDirectorySafe(srcRoot, dstRoot string) error {
	canonSrc, err := storage.CanonicalTargetPath(srcRoot)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dstRoot, 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(canonSrc, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rErr := filepath.Rel(canonSrc, path)
		if rErr != nil {
			return rErr
		}
		if rel == "." {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			// Fail closed on symlinks escaping canonSrc; preserve safe internal symlinks.
			resolved, sErr := filepath.EvalSymlinks(path)
			if sErr != nil {
				return fmt.Errorf("symlink %q cannot be resolved safely: %w", rel, sErr)
			}
			ok, wErr := storage.IsStrictlyWithinDir(canonSrc, resolved)
			if wErr != nil || !ok {
				return fmt.Errorf("symlink %q escapes source root %q", rel, canonSrc)
			}
			target := filepath.Join(dstRoot, rel)
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			relLinkTarget, rErr := filepath.Rel(filepath.Dir(path), resolved)
			if rErr != nil {
				return rErr
			}
			if symErr := os.Symlink(relLinkTarget, target); symErr == nil {
				return nil
			}
			// Fallback when host OS disallows unprivileged symlink creation: copy safe internal file target.
			info, stErr := os.Stat(resolved)
			if stErr != nil || info.IsDir() {
				return nil
			}
			in, oErr := os.Open(resolved)
			if oErr != nil {
				return oErr
			}
			defer func() { _ = in.Close() }()
			out, cErr := os.Create(target)
			if cErr != nil {
				return cErr
			}
			if _, cpErr := io.Copy(out, in); cpErr != nil {
				_ = out.Close()
				return cpErr
			}
			return out.Close()
		}
		target := filepath.Join(dstRoot, rel)
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return os.MkdirAll(target, 0o755)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		out, err := os.Create(target)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	})
}

func resolveManagedTargetInsideWorkCopy(workCopyRoot, targetPath string) (string, string, error) {
	trimmed := strings.TrimSpace(targetPath)
	if trimmed == "" {
		return "", "", errors.New("target_path is required")
	}
	canonRoot, err := storage.CanonicalTargetPath(workCopyRoot)
	if err != nil {
		return "", "", err
	}

	var candidate string
	if filepath.IsAbs(filepath.FromSlash(trimmed)) {
		candidate = filepath.Clean(filepath.FromSlash(trimmed))
	} else {
		candidate = filepath.Join(canonRoot, filepath.FromSlash(trimmed))
	}
	canonTarget, err := storage.CanonicalTargetPath(candidate)
	if err != nil {
		return "", "", err
	}

	rootKey := storage.PathCompareKey(canonRoot)
	targetKey := storage.PathCompareKey(canonTarget)
	sep := string(filepath.Separator)
	rootPrefix := rootKey
	if !strings.HasSuffix(rootPrefix, sep) {
		rootPrefix += sep
	}
	if targetKey == rootKey {
		return ".", canonTarget, nil
	}
	if !strings.HasPrefix(targetKey, rootPrefix) {
		return "", "", fmt.Errorf("target path %q escapes working copy root %q", targetPath, canonRoot)
	}

	// Compute relative path safely across platforms (including Windows drive-letter casing).
	var relSuffix string
	if r, rErr := filepath.Rel(canonRoot, canonTarget); rErr == nil && r != ".." && !strings.HasPrefix(r, ".."+sep) {
		relSuffix = r
	} else if runtime.GOOS == "windows" {
		// Reconstruct relative path from normalized lowercase keys when volume casing differs.
		relSuffix = strings.TrimPrefix(targetKey, rootPrefix)
	} else {
		return "", "", fmt.Errorf("target path %q escapes working copy root %q", targetPath, canonRoot)
	}
	cleanRel := filepath.ToSlash(filepath.Clean(filepath.FromSlash(relSuffix)))
	if cleanRel == ".." || strings.HasPrefix(cleanRel, "../") {
		return "", "", fmt.Errorf("target path %q escapes working copy root %q", targetPath, canonRoot)
	}
	return cleanRel, canonTarget, nil
}

func fileChangesMatchArchive(current, archived []model.WorkCopyFileChange) bool {
	if len(current) != len(archived) {
		return false
	}
	archMap := make(map[string]model.WorkCopyFileChange, len(archived))
	for _, a := range archived {
		archMap[a.Path] = a
	}
	for _, c := range current {
		a, ok := archMap[c.Path]
		if !ok {
			return false
		}
		if c.Status != a.Status || c.SHA256 != a.SHA256 || c.SizeBytes != a.SizeBytes {
			return false
		}
	}
	return true
}

func buildWorkCopySlug(taskID, attemptID, segmentID string) string {
	seq := p304WorkDirSeq.Add(1)
	parts := make([]string, 0, 5)
	if s := sanitizeSlugPart(taskID); s != "" {
		parts = append(parts, s)
	}
	if s := sanitizeSlugPart(attemptID); s != "" {
		parts = append(parts, s)
	}
	if s := sanitizeSlugPart(segmentID); s != "" {
		parts = append(parts, s)
	}
	if len(parts) == 0 {
		parts = append(parts, "workcopy")
	}
	parts = append(parts, fmt.Sprintf("%x-%d", time.Now().UTC().UnixNano(), seq))
	return strings.Join(parts, "-")
}

func sanitizeSlugPart(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 32 {
		out = out[:32]
	}
	return out
}

func shortSHA(sha string) string {
	s := strings.TrimSpace(sha)
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

func translateWorkCopyError(err error) *ActionExecError {
	if err == nil {
		return nil
	}
	var wcErr *storage.WorkCopyConflictError
	if errors.As(err, &wcErr) {
		var details any
		if wcErr.BlockingLease != nil {
			details = wcErr.BlockingLease
		} else if wcErr.BlockingWorkspaceLease != nil {
			details = wcErr.BlockingWorkspaceLease
		}
		return &ActionExecError{
			Status:  http.StatusConflict,
			Code:    wcErr.Code,
			Message: wcErr.Message,
			Details: details,
		}
	}
	if strings.Contains(err.Error(), "outside writable scope") {
		return &ActionExecError{
			Status:  http.StatusForbidden,
			Code:    "target_out_of_scope",
			Message: err.Error(),
		}
	}
	return translateStorageError(err)
}
