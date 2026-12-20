package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"go.etcd.io/bbolt"

	"dorothy/internal/model"
)

// VersionConflictError wraps ErrObjectVersionConflict with the authoritative
// current version and object state so callers can refresh instead of overwriting (V2-47).
type VersionConflictError struct {
	Object          string
	TargetID        string
	ExpectedVersion int64
	CurrentVersion  int64
	Current         any
}

func (e *VersionConflictError) Error() string {
	return fmt.Sprintf("version conflict on %s %q: expected v%d, current v%d",
		e.Object, e.TargetID, e.ExpectedVersion, e.CurrentVersion)
}

func (e *VersionConflictError) Unwrap() error {
	return ErrObjectVersionConflict
}

// WorktreeLeaseError wraps ErrWorktreeLeaseConflict with the blocking lease record (D164, V2-49).
type WorktreeLeaseError struct {
	Code    string
	Message string
	Lease   *model.WorktreeWriteLease
}

func (e *WorktreeLeaseError) Error() string {
	return e.Message
}

func (e *WorktreeLeaseError) Unwrap() error {
	return ErrWorktreeLeaseConflict
}

// CanonicalWorkspacePath normalizes a local working-copy path so two distinct directories
// with identical basenames never collide while equivalent path spellings map to one workspace (V2-48).
func CanonicalWorkspacePath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("storage: workspace root_path is required")
	}
	cleaned := filepath.Clean(trimmed)
	abs, err := filepath.Abs(cleaned)
	if err != nil {
		return "", fmt.Errorf("storage: resolve workspace path %q: %w", raw, err)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil && resolved != "" {
		abs = resolved
	}
	return filepath.Clean(abs), nil
}

// --- Workspaces & Local Working Copy Write Leases (V2-48, V2-49, D164) ---

// ResolveOrCreateWorkspace locates an existing Workspace by WorkspaceID or canonical RootPath.
// When createIfMissing is true and no match exists, it allocates a fresh stable ID (ws-001, ...)
// independent of directory basename and also initializes its default branch ref (V2-48).
func (s *Store) ResolveOrCreateWorkspace(req model.WorkspaceResolveRequest) (model.Workspace, bool, error) {
	wsID := strings.TrimSpace(req.WorkspaceID)
	rawPath := strings.TrimSpace(req.RootPath)
	createIfMissing := req.CreateIfMissing == nil || *req.CreateIfMissing

	var canonPath string
	if rawPath != "" {
		var err error
		canonPath, err = CanonicalWorkspacePath(rawPath)
		if err != nil {
			return model.Workspace{}, false, err
		}
	}

	var out model.Workspace
	var created bool
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bw := tx.Bucket(bucketWorkspaces)
		if wsID != "" {
			ws, ok, err := getJSON[model.Workspace](bw, []byte(wsID))
			if err != nil {
				return err
			}
			if ok {
				if canonPath != "" && ws.RootPath != "" && ws.RootPath != canonPath {
					return fmt.Errorf("storage: workspace %q is bound to %q, not %q", wsID, ws.RootPath, canonPath)
				}
				out = ws
				return nil
			}
			if canonPath == "" {
				return ErrNotFound
			}
		}

		if canonPath != "" {
			var found *model.Workspace
			if err := bw.ForEach(func(_, v []byte) error {
				var ws model.Workspace
				if err := json.Unmarshal(v, &ws); err != nil {
					return err
				}
				if ws.RootPath == canonPath {
					copyWS := ws
					found = &copyWS
				}
				return nil
			}); err != nil {
				return err
			}
			if found != nil {
				out = *found
				return nil
			}
		}

		if !createIfMissing {
			return ErrNotFound
		}
		if canonPath == "" {
			return errors.New("storage: workspace root_path is required to create a workspace")
		}

		seq, err := nextCounter(tx, keySeqWorkspace)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		id := wsID
		if id == "" {
			id = fmt.Sprintf("ws-%03d", seq)
		}
		name := strings.TrimSpace(req.Name)
		if name == "" {
			name = filepath.Base(canonPath)
			if name == "" || name == "." || name == string(filepath.Separator) {
				name = id
			}
		}
		defaultBranch := "branch/" + id
		ws := model.Workspace{
			ID:            id,
			Name:          name,
			RootPath:      canonPath,
			RepoHint:      strings.TrimSpace(req.RepoHint),
			DefaultBranch: defaultBranch,
			Version:       1,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		if err := putJSON(bw, []byte(ws.ID), ws); err != nil {
			return err
		}
		// Seed the workspace's default project branch ref if absent.
		bb := tx.Bucket(bucketBranches)
		if bb != nil {
			if _, ok, err := getJSON[model.BranchRefState](bb, []byte(defaultBranch)); err == nil && !ok {
				segID := ""
				if seg, okSeg, _ := getJSON[model.SegmentState](tx.Bucket(bucketSegment), keySegmentCurrent); okSeg {
					segID = seg.SegmentID
				}
				_ = putJSON(bb, []byte(defaultBranch), model.BranchRefState{
					Ref:           defaultBranch,
					HeadSegmentID: segID,
					RefVersion:    1,
					WorkspaceID:   ws.ID,
					Controller:    "dot",
					UpdatedAt:     now,
				})
			}
		}
		out = ws
		created = true
		return nil
	})
	return out, created, err
}

// GetWorkspace returns a Workspace by ID.
func (s *Store) GetWorkspace(id string) (model.Workspace, bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return model.Workspace{}, false, nil
	}
	var out model.Workspace
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		ws, ok, err := getJSON[model.Workspace](tx.Bucket(bucketWorkspaces), []byte(id))
		if err != nil {
			return err
		}
		out = ws
		found = ok
		return nil
	})
	return out, found, err
}

// ListWorkspaces returns all persisted Workspaces ordered by stable ID.
func (s *Store) ListWorkspaces() ([]model.Workspace, error) {
	out := make([]model.Workspace, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketWorkspaces).ForEach(func(_, v []byte) error {
			var ws model.Workspace
			if err := json.Unmarshal(v, &ws); err != nil {
				return fmt.Errorf("storage: unmarshal workspace: %w", err)
			}
			out = append(out, ws)
			return nil
		})
	})
	sort.Slice(out, func(i, j int) bool {
		return comparePrefixedID(out[i].ID, out[j].ID, "ws-") < 0
	})
	return out, err
}

// AcquireWorktreeLease claims the local working copy write lease for (segmentID, attemptID).
// It blocks concurrent managed writes when another segment holds an active lease (including
// a background construction segment per D164) or when an unverified exit lease awaits verification (V2-49).
func (s *Store) AcquireWorktreeLease(workspaceID string, req model.WorktreeLeaseAcquireRequest) (model.Workspace, error) {
	workspaceID = strings.TrimSpace(workspaceID)
	segID := strings.TrimSpace(req.SegmentID)
	if workspaceID == "" || segID == "" {
		return model.Workspace{}, errors.New("storage: workspace_id and segment_id are required")
	}

	var out model.Workspace
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bw := tx.Bucket(bucketWorkspaces)
		ws, ok, err := getJSON[model.Workspace](bw, []byte(workspaceID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}

		if ws.WriteLease != nil {
			cur := ws.WriteLease
			switch cur.Status {
			case model.WorktreeLeaseNeedsVerification:
				leaseCopy := *cur
				return &WorktreeLeaseError{
					Code:    "worktree_lease_unverified",
					Message: fmt.Sprintf("workspace %q working copy requires state verification after executor exit before new writes", workspaceID),
					Lease:   &leaseCopy,
				}
			case model.WorktreeLeaseActive:
				if cur.SegmentID != segID {
					leaseCopy := *cur
					reason := "another active segment"
					if cur.Background {
						reason = "background construction segment"
					}
					return &WorktreeLeaseError{
						Code:    "worktree_lease_held",
						Message: fmt.Sprintf("workspace %q working copy write lease is held by %s %q", workspaceID, reason, cur.SegmentID),
						Lease:   &leaseCopy,
					}
				}
			}
		}

		now := time.Now().UTC()
		acquiredAt := now
		if ws.WriteLease != nil && ws.WriteLease.Status == model.WorktreeLeaseActive && ws.WriteLease.SegmentID == segID && !ws.WriteLease.AcquiredAt.IsZero() {
			acquiredAt = ws.WriteLease.AcquiredAt
		}
		ws.WriteLease = &model.WorktreeWriteLease{
			WorkspaceID: ws.ID,
			RootPath:    ws.RootPath,
			SegmentID:   segID,
			AttemptID:   strings.TrimSpace(req.AttemptID),
			TaskID:      strings.TrimSpace(req.TaskID),
			ExecutorID:  strings.TrimSpace(req.ExecutorID),
			ExecutorPID: req.ExecutorPID,
			Background:  req.Background,
			Status:      model.WorktreeLeaseActive,
			AcquiredAt:  acquiredAt,
			UpdatedAt:   now,
		}
		ws.Version++
		ws.UpdatedAt = now
		if err := putJSON(bw, []byte(ws.ID), ws); err != nil {
			return err
		}
		out = ws
		return nil
	})
	return out, err
}

// MarkWorktreeLeaseBackground retains the active write lease while marking its holder
// as a background construction segment following D163/D164 foreground preemption.
func (s *Store) MarkWorktreeLeaseBackground(workspaceID, segmentID, reason string) (model.Workspace, error) {
	workspaceID = strings.TrimSpace(workspaceID)
	segmentID = strings.TrimSpace(segmentID)
	var out model.Workspace
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bw := tx.Bucket(bucketWorkspaces)
		ws, ok, err := getJSON[model.Workspace](bw, []byte(workspaceID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if ws.WriteLease == nil || ws.WriteLease.Status != model.WorktreeLeaseActive {
			return &WorktreeLeaseError{
				Code:    "worktree_lease_inactive",
				Message: fmt.Sprintf("workspace %q has no active write lease", workspaceID),
			}
		}
		if segmentID != "" && ws.WriteLease.SegmentID != segmentID {
			leaseCopy := *ws.WriteLease
			return &WorktreeLeaseError{
				Code:    "worktree_lease_held",
				Message: fmt.Sprintf("workspace %q write lease is held by %q, not %q", workspaceID, ws.WriteLease.SegmentID, segmentID),
				Lease:   &leaseCopy,
			}
		}
		now := time.Now().UTC()
		ws.WriteLease.Background = true
		if strings.TrimSpace(reason) != "" {
			ws.WriteLease.Reason = strings.TrimSpace(reason)
		}
		ws.WriteLease.UpdatedAt = now
		ws.Version++
		ws.UpdatedAt = now
		if err := putJSON(bw, []byte(ws.ID), ws); err != nil {
			return err
		}
		out = ws
		return nil
	})
	return out, err
}

// MarkWorktreeLeaseNeedsVerification transitions a workspace's active write lease and
// its bound task into needs_verification when the local executor process exits unexpectedly (V2-49).
func (s *Store) MarkWorktreeLeaseNeedsVerification(workspaceID string, req model.WorktreeLeaseExitRequest) (model.Workspace, *model.ManagedTask, error) {
	workspaceID = strings.TrimSpace(workspaceID)
	var outWS model.Workspace
	var outTask *model.ManagedTask
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bw := tx.Bucket(bucketWorkspaces)
		ws, ok, err := getJSON[model.Workspace](bw, []byte(workspaceID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if ws.WriteLease == nil || ws.WriteLease.Status == model.WorktreeLeaseReleased {
			return &WorktreeLeaseError{
				Code:    "worktree_lease_inactive",
				Message: fmt.Sprintf("workspace %q has no active write lease", workspaceID),
			}
		}
		if reqSeg := strings.TrimSpace(req.SegmentID); reqSeg != "" && ws.WriteLease.SegmentID != reqSeg {
			leaseCopy := *ws.WriteLease
			return &WorktreeLeaseError{
				Code:    "worktree_lease_held",
				Message: fmt.Sprintf("workspace %q lease belongs to segment %q, not %q", workspaceID, ws.WriteLease.SegmentID, reqSeg),
				Lease:   &leaseCopy,
			}
		}
		now := time.Now().UTC()
		reason := strings.TrimSpace(req.Reason)
		if reason == "" {
			reason = "local_executor_exited"
		}
		ws.WriteLease.Status = model.WorktreeLeaseNeedsVerification
		ws.WriteLease.Reason = reason
		ws.WriteLease.UpdatedAt = now
		ws.Version++
		ws.UpdatedAt = now
		if err := putJSON(bw, []byte(ws.ID), ws); err != nil {
			return err
		}
		outWS = ws

		if taskID := strings.TrimSpace(ws.WriteLease.TaskID); taskID != "" {
			bt := tx.Bucket(bucketTasks)
			if t, tOK, tErr := getJSON[model.ManagedTask](bt, []byte(taskID)); tErr == nil && tOK {
				t.NeedsVerification = true
				t.VerificationReason = reason
				if t.Status != "completed" && t.Status != "cancelled" {
					t.Status = "needs_verification"
				}
				t.Version++
				t.UpdatedAt = now
				if err := putJSON(bt, []byte(t.ID), t); err != nil {
					return err
				}
				tCopy := t
				outTask = &tCopy
			}
		}
		return nil
	})
	return outWS, outTask, err
}

// VerifyWorktreeLease resolves a needs_verification worktree lease after inspecting
// working copy state, either releasing the lease or returning it to active (V2-49).
func (s *Store) VerifyWorktreeLease(workspaceID string, req model.WorktreeLeaseVerifyRequest) (model.Workspace, *model.ManagedTask, error) {
	workspaceID = strings.TrimSpace(workspaceID)
	var outWS model.Workspace
	var outTask *model.ManagedTask
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bw := tx.Bucket(bucketWorkspaces)
		ws, ok, err := getJSON[model.Workspace](bw, []byte(workspaceID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if ws.WriteLease == nil {
			return &WorktreeLeaseError{
				Code:    "worktree_lease_inactive",
				Message: fmt.Sprintf("workspace %q has no write lease to verify", workspaceID),
			}
		}
		if ws.WriteLease.Status != model.WorktreeLeaseNeedsVerification {
			leaseCopy := *ws.WriteLease
			return &WorktreeLeaseError{
				Code:    "worktree_lease_not_pending_verification",
				Message: fmt.Sprintf("workspace %q lease status is %q, not needs_verification", workspaceID, ws.WriteLease.Status),
				Lease:   &leaseCopy,
			}
		}
		now := time.Now().UTC()
		taskID := strings.TrimSpace(ws.WriteLease.TaskID)
		evidence := strings.TrimSpace(req.Evidence)
		if req.Release {
			ws.WriteLease.Status = model.WorktreeLeaseReleased
			ws.WriteLease.Background = false
			ws.WriteLease.Reason = evidence
		} else {
			ws.WriteLease.Status = model.WorktreeLeaseActive
			ws.WriteLease.Reason = evidence
		}
		ws.WriteLease.UpdatedAt = now
		ws.Version++
		ws.UpdatedAt = now
		if err := putJSON(bw, []byte(ws.ID), ws); err != nil {
			return err
		}
		outWS = ws

		if taskID != "" {
			bt := tx.Bucket(bucketTasks)
			if t, tOK, tErr := getJSON[model.ManagedTask](bt, []byte(taskID)); tErr == nil && tOK {
				t.NeedsVerification = false
				t.VerificationReason = ""
				if t.Status == "needs_verification" {
					t.Status = "in_progress"
				}
				if evidence != "" {
					t.Evidence = evidence
				}
				t.Version++
				t.UpdatedAt = now
				if err := putJSON(bt, []byte(t.ID), t); err != nil {
					return err
				}
				tCopy := t
				outTask = &tCopy
			}
		}
		return nil
	})
	return outWS, outTask, err
}

// ReleaseWorktreeLease releases an active write lease held by segmentID (when sealed or cancelled).
// It refuses to silently release a needs_verification lease unless verified first (V2-49).
func (s *Store) ReleaseWorktreeLease(workspaceID, segmentID, reason string) (model.Workspace, error) {
	workspaceID = strings.TrimSpace(workspaceID)
	segmentID = strings.TrimSpace(segmentID)
	var out model.Workspace
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bw := tx.Bucket(bucketWorkspaces)
		ws, ok, err := getJSON[model.Workspace](bw, []byte(workspaceID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if ws.WriteLease == nil || ws.WriteLease.Status == model.WorktreeLeaseReleased {
			out = ws
			return nil
		}
		if ws.WriteLease.Status == model.WorktreeLeaseNeedsVerification {
			leaseCopy := *ws.WriteLease
			return &WorktreeLeaseError{
				Code:    "worktree_lease_unverified",
				Message: fmt.Sprintf("workspace %q lease requires verification before release", workspaceID),
				Lease:   &leaseCopy,
			}
		}
		if segmentID != "" && ws.WriteLease.SegmentID != segmentID {
			leaseCopy := *ws.WriteLease
			return &WorktreeLeaseError{
				Code:    "worktree_lease_held",
				Message: fmt.Sprintf("workspace %q lease is held by %q, not %q", workspaceID, ws.WriteLease.SegmentID, segmentID),
				Lease:   &leaseCopy,
			}
		}
		now := time.Now().UTC()
		ws.WriteLease.Status = model.WorktreeLeaseReleased
		ws.WriteLease.Background = false
		ws.WriteLease.Reason = strings.TrimSpace(reason)
		ws.WriteLease.UpdatedAt = now
		ws.Version++
		ws.UpdatedAt = now
		if err := putJSON(bw, []byte(ws.ID), ws); err != nil {
			return err
		}
		out = ws
		return nil
	})
	return out, err
}

// --- Branch Refs (D159, D163, P2-06/P2-07 seam) ---

// EnsureDefaultBranch guarantees the unique "main" branch ref exists in bbolt
// and reconciles its HeadSegmentID if persisted SegmentState rotated ahead of it (Gemini #1).
func (s *Store) EnsureDefaultBranch(headSegmentID string) (model.BranchRefState, error) {
	headSeg := strings.TrimSpace(headSegmentID)
	var out model.BranchRefState
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bb := tx.Bucket(bucketBranches)
		existing, ok, err := getJSON[model.BranchRefState](bb, []byte("main"))
		if err != nil {
			return err
		}
		if ok {
			if headSeg != "" && existing.HeadSegmentID != headSeg {
				existing.HeadSegmentID = headSeg
				if existing.RefVersion <= 0 {
					existing.RefVersion = 1
				} else {
					existing.RefVersion++
				}
				existing.UpdatedAt = time.Now().UTC()
				if err := putJSON(bb, []byte("main"), existing); err != nil {
					return err
				}
			}
			out = existing
			return nil
		}
		out = model.BranchRefState{
			Ref:           "main",
			HeadSegmentID: headSeg,
			RefVersion:    1,
			Controller:    "dot",
			UpdatedAt:     time.Now().UTC(),
		}
		return putJSON(bb, []byte("main"), out)
	})
	return out, err
}

// GetBranch retrieves a branch ref state by ref name.
func (s *Store) GetBranch(ref string) (model.BranchRefState, bool, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		ref = "main"
	}
	var out model.BranchRefState
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		b, ok, err := getJSON[model.BranchRefState](tx.Bucket(bucketBranches), []byte(ref))
		if err != nil {
			return err
		}
		out = b
		found = ok
		return nil
	})
	return out, found, err
}

// ListBranches returns all branch refs with "main" sorted first.
func (s *Store) ListBranches() ([]model.BranchRefState, error) {
	out := make([]model.BranchRefState, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketBranches).ForEach(func(_, v []byte) error {
			var b model.BranchRefState
			if err := json.Unmarshal(v, &b); err != nil {
				return fmt.Errorf("storage: unmarshal branch ref: %w", err)
			}
			out = append(out, b)
			return nil
		})
	})
	sort.Slice(out, func(i, j int) bool {
		if out[i].Ref == "main" {
			return true
		}
		if out[j].Ref == "main" {
			return false
		}
		return out[i].Ref < out[j].Ref
	})
	return out, err
}

// AdvanceBranchHead atomically updates a branch ref's HeadSegmentID with optional
// optimistic RefVersion checking and optional D163 background demotion of the old head.
func (s *Store) AdvanceBranchHead(req model.BranchAdvanceRequest) (model.BranchRefState, model.BranchHeadChange, error) {
	ref := strings.TrimSpace(req.BranchRef)
	if ref == "" {
		ref = "main"
	}
	newSeg := strings.TrimSpace(req.NewSegmentID)
	if newSeg == "" {
		return model.BranchRefState{}, model.BranchHeadChange{}, errors.New("storage: new_segment_id is required")
	}

	var out model.BranchRefState
	var change model.BranchHeadChange
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bb := tx.Bucket(bucketBranches)
		cur, ok, err := getJSON[model.BranchRefState](bb, []byte(ref))
		if err != nil {
			return err
		}
		if !ok {
			if req.ExpectedRefVersion != nil && *req.ExpectedRefVersion != 0 {
				return &VersionConflictError{
					Object:          "branch",
					TargetID:        ref,
					ExpectedVersion: *req.ExpectedRefVersion,
					CurrentVersion:  0,
				}
			}
			cur = model.BranchRefState{
				Ref:        ref,
				RefVersion: 0,
				Controller: "dot",
			}
		} else if req.ExpectedRefVersion != nil && cur.RefVersion != *req.ExpectedRefVersion {
			curCopy := cur
			return &VersionConflictError{
				Object:          "branch",
				TargetID:        ref,
				ExpectedVersion: *req.ExpectedRefVersion,
				CurrentVersion:  cur.RefVersion,
				Current:         curCopy,
			}
		}

		oldSeg := cur.HeadSegmentID
		now := time.Now().UTC()
		cur.HeadSegmentID = newSeg
		cur.RefVersion++
		if ws := strings.TrimSpace(req.WorkspaceID); ws != "" {
			cur.WorkspaceID = ws
		}
		if ctrl := strings.TrimSpace(req.Controller); ctrl != "" {
			cur.Controller = ctrl
		}
		var bgSeg string
		if req.DemoteOldToBackground && oldSeg != "" && oldSeg != newSeg {
			bgSeg = oldSeg
			if !slices.Contains(cur.BackgroundSegments, oldSeg) {
				cur.BackgroundSegments = append(cur.BackgroundSegments, oldSeg)
			}
		}
		cur.UpdatedAt = now
		if err := putJSON(bb, []byte(ref), cur); err != nil {
			return err
		}
		out = cur
		change = model.BranchHeadChange{
			BranchRef:           ref,
			OldSegmentID:        oldSeg,
			NewSegmentID:        newSeg,
			RefVersion:          cur.RefVersion,
			WorkspaceID:         cur.WorkspaceID,
			Reason:              strings.TrimSpace(req.Reason),
			BackgroundSegmentID: bgSeg,
		}
		return nil
	})
	return out, change, err
}

// --- Managed Tasks (durable in bbolt with optimistic version locking, V2-47, V2-48) ---

// CreateTask inserts a brand-new ManagedTask, rejecting collisions if an explicit ID already exists.
func (s *Store) CreateTask(task model.ManagedTask) (model.ManagedTask, error) {
	task.ID = strings.TrimSpace(task.ID)
	task.Workspace = strings.TrimSpace(task.Workspace)
	if task.Status == "" {
		task.Status = "in_progress"
	}
	if task.Version <= 0 {
		task.Version = 1
	}
	now := time.Now().UTC()
	if task.CreatedAt.IsZero() {
		task.CreatedAt = now
	}
	if task.UpdatedAt.IsZero() {
		task.UpdatedAt = now
	}
	var out model.ManagedTask
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bt := tx.Bucket(bucketTasks)
		if task.ID == "" {
			seq, err := nextCounter(tx, keySeqTask)
			if err != nil {
				return err
			}
			task.ID = fmt.Sprintf("task-%03d", seq)
		} else if bt.Get([]byte(task.ID)) != nil {
			return ErrAlreadyExists
		}
		if err := putJSON(bt, []byte(task.ID), task); err != nil {
			return err
		}
		out = task
		return nil
	})
	return out, err
}

// SaveTask upserts a ManagedTask directly (used by RegisterTask and seeding).
func (s *Store) SaveTask(task model.ManagedTask) (model.ManagedTask, error) {
	task.ID = strings.TrimSpace(task.ID)
	task.Workspace = strings.TrimSpace(task.Workspace)
	if task.Status == "" {
		task.Status = "in_progress"
	}
	if task.Version <= 0 {
		task.Version = 1
	}
	now := time.Now().UTC()
	if task.CreatedAt.IsZero() {
		task.CreatedAt = now
	}
	if task.UpdatedAt.IsZero() {
		task.UpdatedAt = now
	}
	var out model.ManagedTask
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bt := tx.Bucket(bucketTasks)
		if task.ID == "" {
			seq, err := nextCounter(tx, keySeqTask)
			if err != nil {
				return err
			}
			task.ID = fmt.Sprintf("task-%03d", seq)
		}
		if err := putJSON(bt, []byte(task.ID), task); err != nil {
			return err
		}
		out = task
		return nil
	})
	return out, err
}

// GetTask returns a ManagedTask by ID.
func (s *Store) GetTask(id string) (model.ManagedTask, bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return model.ManagedTask{}, false, nil
	}
	var out model.ManagedTask
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		t, ok, err := getJSON[model.ManagedTask](tx.Bucket(bucketTasks), []byte(id))
		if err != nil {
			return err
		}
		out = t
		found = ok
		return nil
	})
	return out, found, err
}

// ListTasks returns persisted ManagedTasks optionally filtered by workspace ID.
func (s *Store) ListTasks(workspaceID string) ([]model.ManagedTask, error) {
	filterWS := strings.TrimSpace(workspaceID)
	out := make([]model.ManagedTask, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketTasks).ForEach(func(_, v []byte) error {
			var t model.ManagedTask
			if err := json.Unmarshal(v, &t); err != nil {
				return fmt.Errorf("storage: unmarshal task: %w", err)
			}
			if filterWS != "" && t.Workspace != filterWS {
				return nil
			}
			out = append(out, t)
			return nil
		})
	})
	sort.Slice(out, func(i, j int) bool {
		return comparePrefixedID(out[i].ID, out[j].ID, "task-") < 0
	})
	return out, err
}

// UpdateTaskWithVersion atomically verifies expectedVersion (when non-nil), applies
// mut(task), bumps Version, and persists to bbolt (V2-47).
func (s *Store) UpdateTaskWithVersion(id string, expectedVersion *int, updatedBy string, mut func(*model.ManagedTask) error) (model.ManagedTask, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return model.ManagedTask{}, ErrNotFound
	}
	var out model.ManagedTask
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bt := tx.Bucket(bucketTasks)
		t, ok, err := getJSON[model.ManagedTask](bt, []byte(id))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if expectedVersion != nil && t.Version != *expectedVersion {
			tCopy := t
			return &VersionConflictError{
				Object:          "task",
				TargetID:        id,
				ExpectedVersion: int64(*expectedVersion),
				CurrentVersion:  int64(t.Version),
				Current:         tCopy,
			}
		}
		if mut != nil {
			if err := mut(&t); err != nil {
				return err
			}
		}
		t.UpdatedBy = updatedBy
		t.Version++
		t.UpdatedAt = time.Now().UTC()
		if err := putJSON(bt, []byte(t.ID), t); err != nil {
			return err
		}
		out = t
		return nil
	})
	return out, err
}

// --- Request Idempotency Ledger (V2-47) ---

// RequestLedgerKey builds the deterministic composite storage key for (client_id, request_id).
func RequestLedgerKey(clientID, requestID string) string {
	return ScopedRequestLedgerKey("", clientID, requestID)
}

// ScopedRequestLedgerKey builds a principal-isolated composite key so restricted
// segment/view/reflex callers can never replay or squat on another principal's keys.
func ScopedRequestLedgerKey(principal, clientID, requestID string) string {
	p := strings.TrimSpace(principal)
	c := strings.TrimSpace(clientID)
	r := strings.TrimSpace(requestID)
	if p == "" {
		return c + "|" + r
	}
	return p + "|" + c + "|" + r
}

// GetRequestLedger retrieves a persisted idempotent request result by (clientID, requestID).
func (s *Store) GetRequestLedger(clientID, requestID string) (model.RequestLedgerRecord, bool, error) {
	return s.GetRequestLedgerForPrincipal("", clientID, requestID)
}

// GetRequestLedgerForPrincipal retrieves a persisted idempotent request result scoped to principal.
func (s *Store) GetRequestLedgerForPrincipal(principal, clientID, requestID string) (model.RequestLedgerRecord, bool, error) {
	key := ScopedRequestLedgerKey(principal, clientID, requestID)
	var out model.RequestLedgerRecord
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		rec, ok, err := getJSON[model.RequestLedgerRecord](tx.Bucket(bucketRequestLedger), []byte(key))
		if err != nil {
			return err
		}
		out = rec
		found = ok
		return nil
	})
	return out, found, err
}

// SaveRequestLedger atomically persists an idempotent request result, rejecting reuse
// of the same (principal, client_id, request_id) with a different ParamsHash (delivery.md §3, V2-47).
func (s *Store) SaveRequestLedger(rec model.RequestLedgerRecord) (model.RequestLedgerRecord, error) {
	rec.Principal = strings.TrimSpace(rec.Principal)
	rec.ClientID = strings.TrimSpace(rec.ClientID)
	rec.RequestID = strings.TrimSpace(rec.RequestID)
	if rec.ClientID == "" || rec.RequestID == "" {
		return model.RequestLedgerRecord{}, errors.New("storage: client_id and request_id are required")
	}
	rec.Key = ScopedRequestLedgerKey(rec.Principal, rec.ClientID, rec.RequestID)
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}

	var out model.RequestLedgerRecord
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bl := tx.Bucket(bucketRequestLedger)
		if existing, ok, err := getJSON[model.RequestLedgerRecord](bl, []byte(rec.Key)); err != nil {
			return err
		} else if ok {
			if existing.ParamsHash != rec.ParamsHash {
				return ErrRequestIDConflict
			}
			out = existing
			return nil
		}
		if err := putJSON(bl, []byte(rec.Key), rec); err != nil {
			return err
		}
		out = rec
		return nil
	})
	return out, err
}

// --- Pending Notifications (V2-46) ---

// AddPendingNotification persists a notification delivery record.
func (s *Store) AddPendingNotification(n model.PendingNotification) (model.PendingNotification, error) {
	var out model.PendingNotification
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bn := tx.Bucket(bucketNotifications)
		if strings.TrimSpace(n.ID) == "" {
			seq, err := nextCounter(tx, keySeqNotification)
			if err != nil {
				return err
			}
			n.ID = fmt.Sprintf("notif-%04d", seq)
		}
		if n.CreatedAt.IsZero() {
			n.CreatedAt = time.Now().UTC()
		}
		if err := putJSON(bn, []byte(n.ID), n); err != nil {
			return err
		}
		out = n
		return nil
	})
	return out, err
}

// ListPendingNotifications returns notifications ordered by ID.
// When pendingOnly is true, only unacknowledged notifications (including PendingView=true) are returned.
func (s *Store) ListPendingNotifications(pendingOnly bool) ([]model.PendingNotification, error) {
	out := make([]model.PendingNotification, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketNotifications).ForEach(func(_, v []byte) error {
			var n model.PendingNotification
			if err := json.Unmarshal(v, &n); err != nil {
				return fmt.Errorf("storage: unmarshal notification: %w", err)
			}
			if pendingOnly && n.Acknowledged {
				return nil
			}
			out = append(out, n)
			return nil
		})
	})
	sort.Slice(out, func(i, j int) bool {
		return comparePrefixedID(out[i].ID, out[j].ID, "notif-") < 0
	})
	return out, err
}

// AckPendingNotification marks a pending notification as explicitly viewed/acknowledged by master.
func (s *Store) AckPendingNotification(id, ackBy string) (model.PendingNotification, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return model.PendingNotification{}, ErrNotFound
	}
	var out model.PendingNotification
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bn := tx.Bucket(bucketNotifications)
		n, ok, err := getJSON[model.PendingNotification](bn, []byte(id))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		n.PendingView = false
		n.Acknowledged = true
		n.AcknowledgedBy = strings.TrimSpace(ackBy)
		n.AcknowledgedAt = time.Now().UTC()
		if err := putJSON(bn, []byte(n.ID), n); err != nil {
			return err
		}
		out = n
		return nil
	})
	return out, err
}

// PendingViewNotificationCount counts notifications that fired with no reachable client
// and have not yet been acknowledged (V2-46).
func (s *Store) PendingViewNotificationCount() (int, error) {
	var count int
	err := s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketNotifications).ForEach(func(_, v []byte) error {
			var n model.PendingNotification
			if err := json.Unmarshal(v, &n); err != nil {
				return err
			}
			if !n.Acknowledged && n.PendingView {
				count++
			}
			return nil
		})
	})
	return count, err
}
