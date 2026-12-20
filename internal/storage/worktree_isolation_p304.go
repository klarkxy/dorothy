package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"go.etcd.io/bbolt"

	"dorothy/internal/model"
)

var (
	bucketWorkCopyLeases    = []byte("workcopy_leases")
	bucketWorkCopyArtifacts = []byte("workcopy_artifacts")

	keySeqWorkCopyLease    = []byte("seq:workcopy_lease")
	keySeqWorkCopyArtifact = []byte("seq:workcopy_artifact")
)

// WorkCopyConflictError wraps ErrWorktreeLeaseConflict with structured blocking
// lease metadata for P3-04 concurrent write isolation and D163 passive-background
// write lease enforcement.
type WorkCopyConflictError struct {
	Code                   string
	Message                string
	BlockingLease          *model.WorkCopyLease
	BlockingWorkspaceLease *model.WorktreeWriteLease
}

func (e *WorkCopyConflictError) Error() string {
	return e.Message
}

func (e *WorkCopyConflictError) Unwrap() error {
	return ErrWorktreeLeaseConflict
}

// CanonicalTargetPath resolves a local directory or file path to a clean absolute
// path while expanding symlinks on the deepest existing ancestor so non-existent
// targets and existing symlinks canonicalize consistently across platforms (P3-04).
func CanonicalTargetPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("storage: target path is required")
	}
	abs, err := filepath.Abs(filepath.Clean(filepath.FromSlash(trimmed)))
	if err != nil {
		return "", fmt.Errorf("storage: resolve path %q: %w", raw, err)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil && resolved != "" {
		return filepath.Clean(resolved), nil
	}

	// Walk up to the deepest existing ancestor so symlinks in parent directories
	// are still resolved even when the leaf file or directory does not exist yet.
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil && resolved != "" {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...)), nil
		}
	}
	return filepath.Clean(abs), nil
}

// PathCompareKey normalizes a canonical path for equality and containment checks
// (case-insensitive on Windows so differing drive/directory casing cannot bypass
// mutual exclusion).
func PathCompareKey(p string) string {
	cleaned := filepath.Clean(filepath.FromSlash(strings.TrimSpace(p)))
	if runtime.GOOS == "windows" {
		return strings.ToLower(cleaned)
	}
	return cleaned
}

// NormalizeWritableTargets canonicalizes relative writable target scopes inside
// a working copy. Empty input normalizes to ["."] (whole working copy).
func NormalizeWritableTargets(targets []string) ([]string, error) {
	if len(targets) == 0 {
		return []string{"."}, nil
	}
	out := make([]string, 0, len(targets))
	seen := make(map[string]bool, len(targets))
	for _, raw := range targets {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if trimmed == "*" || trimmed == "." || trimmed == "./" || trimmed == `.\` {
			return []string{"."}, nil
		}
		if filepath.IsAbs(trimmed) {
			return nil, fmt.Errorf("storage: writable target %q must be relative to working copy", raw)
		}
		cleanRel := filepath.ToSlash(filepath.Clean(filepath.FromSlash(trimmed)))
		if cleanRel == "." || cleanRel == "" {
			return []string{"."}, nil
		}
		if cleanRel == ".." || strings.HasPrefix(cleanRel, "../") {
			return nil, fmt.Errorf("storage: writable target %q escapes working copy root", raw)
		}
		key := cleanRel
		if runtime.GOOS == "windows" {
			key = strings.ToLower(cleanRel)
		}
		if !seen[key] {
			seen[key] = true
			out = append(out, cleanRel)
		}
	}
	if len(out) == 0 {
		return []string{"."}, nil
	}
	sort.Strings(out)
	return out, nil
}

// WritableTargetsOverlap reports whether two normalized relative target scopes
// might interfere (fail-closed: whole-directory "." or any ancestor/descendant
// containment counts as overlapping).
func WritableTargetsOverlap(targetsA, targetsB []string) bool {
	if len(targetsA) == 0 || len(targetsB) == 0 {
		return true
	}
	for _, a := range targetsA {
		if isWholeDirTarget(a) {
			return true
		}
	}
	for _, b := range targetsB {
		if isWholeDirTarget(b) {
			return true
		}
	}
	for _, a := range targetsA {
		na := normalizeRelCompare(a)
		for _, b := range targetsB {
			nb := normalizeRelCompare(b)
			if na == nb || strings.HasPrefix(na, nb+"/") || strings.HasPrefix(nb, na+"/") {
				return true
			}
		}
	}
	return false
}

// TargetAllowedByScope reports whether cleanRel (relative slash path inside a
// working copy) is covered by at least one allowed writable target scope.
func TargetAllowedByScope(cleanRel string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	normTarget := normalizeRelCompare(cleanRel)
	if normTarget == "" || normTarget == ".." || strings.HasPrefix(normTarget, "../") {
		return false
	}
	for _, scope := range allowed {
		if isWholeDirTarget(scope) {
			return true
		}
		normScope := normalizeRelCompare(scope)
		if normTarget == normScope || strings.HasPrefix(normTarget, normScope+"/") {
			return true
		}
	}
	return false
}

func isWholeDirTarget(t string) bool {
	c := filepath.ToSlash(filepath.Clean(filepath.FromSlash(strings.TrimSpace(t))))
	return c == "" || c == "." || c == "*"
}

func normalizeRelCompare(t string) string {
	c := filepath.ToSlash(filepath.Clean(filepath.FromSlash(strings.TrimSpace(t))))
	if runtime.GOOS == "windows" {
		return strings.ToLower(c)
	}
	return c
}

// AcquireWorkCopyLeaseAtomic atomically validates non-interference against all
// persisted WorkCopyLeases and Workspace.WriteLeases (including D163 passive
// background leases and unverified post-exit leases) and persists a new active
// WorkCopyLease in one bbolt transaction (D147, D163, P3-04).
func (s *Store) AcquireWorkCopyLeaseAtomic(lease model.WorkCopyLease) (model.WorkCopyLease, error) {
	lease.SegmentID = strings.TrimSpace(lease.SegmentID)
	lease.AttemptID = strings.TrimSpace(lease.AttemptID)
	lease.TaskID = strings.TrimSpace(lease.TaskID)
	lease.WorkspaceID = strings.TrimSpace(lease.WorkspaceID)
	if lease.SegmentID == "" {
		return model.WorkCopyLease{}, errors.New("storage: segment_id is required to acquire work copy lease")
	}
	canonWorkCopy, err := CanonicalTargetPath(lease.WorkCopyPath)
	if err != nil {
		return model.WorkCopyLease{}, err
	}
	canonSource := canonWorkCopy
	if strings.TrimSpace(lease.SourceRootPath) != "" {
		canonSource, err = CanonicalTargetPath(lease.SourceRootPath)
		if err != nil {
			return model.WorkCopyLease{}, err
		}
	}
	targets, err := NormalizeWritableTargets(lease.WritableTargets)
	if err != nil {
		return model.WorkCopyLease{}, err
	}
	lease.WorkCopyPath = canonWorkCopy
	lease.SourceRootPath = canonSource
	lease.WritableTargets = targets
	if lease.IsolationMode == "" {
		if lease.IsGitRepo && lease.DorothyOwned {
			lease.IsolationMode = model.WorkCopyModeGitWorktree
		} else {
			lease.IsolationMode = model.WorkCopyModeDirectLeased
		}
	}

	workKey := PathCompareKey(canonWorkCopy)
	var out model.WorkCopyLease

	err = s.db.Update(func(tx *bbolt.Tx) error {
		bl, err := tx.CreateBucketIfNotExists(bucketWorkCopyLeases)
		if err != nil {
			return err
		}
		bs := tx.Bucket(bucketSegments)
		bw := tx.Bucket(bucketWorkspaces)

		// 1. Check conflicts against all existing WorkCopyLeases on the same working copy.
		var reuseLeaseID string
		var reuseBoundAt time.Time
		if err := bl.ForEach(func(_, v []byte) error {
			var cur model.WorkCopyLease
			if uErr := json.Unmarshal(v, &cur); uErr != nil {
				return uErr
			}
			if cur.Status == model.WorktreeLeaseReleased {
				return nil
			}
			if PathCompareKey(cur.WorkCopyPath) != workKey {
				return nil
			}

			// Any unverified lease on the directory blocks all new managed writes until verified.
			if cur.Status == model.WorktreeLeaseNeedsVerification {
				cp := cur
				return &WorkCopyConflictError{
					Code:          "workcopy_lease_unverified",
					Message:       fmt.Sprintf("working copy %q has unverified lease %s (segment %s); verify state before new managed writes", canonWorkCopy, cur.LeaseID, cur.SegmentID),
					BlockingLease: &cp,
				}
			}

			// Active lease conflict check: exact (SegmentID, AttemptID) match may re-confirm
			// its own existing lease in place without creating duplicate active lease records.
			sameOwner := cur.SegmentID == lease.SegmentID && cur.AttemptID == lease.AttemptID
			if sameOwner {
				if slices.Equal(cur.WritableTargets, lease.WritableTargets) {
					reuseLeaseID = cur.LeaseID
					reuseBoundAt = cur.BoundAt
					return nil
				}
				if WritableTargetsOverlap(cur.WritableTargets, lease.WritableTargets) {
					cp := cur
					return &WorkCopyConflictError{
						Code:          "write_isolation_unproven",
						Message:       fmt.Sprintf("working copy %q already has overlapping lease %s for segment %q (%v vs %v)", canonWorkCopy, cur.LeaseID, cur.SegmentID, cur.WritableTargets, lease.WritableTargets),
						BlockingLease: &cp,
					}
				}
				return nil
			}

			// Check D163 passive background demotion on both the lease and SegmentNode.
			isPassiveBG := cur.Background
			if !isPassiveBG && bs != nil && cur.SegmentID != "" {
				if segNode, okSeg, sErr := getJSON[model.SegmentNode](bs, []byte(cur.SegmentID)); sErr == nil && okSeg && segNode.Background {
					isPassiveBG = true
					cur.Background = true
				}
			}

			if WritableTargetsOverlap(cur.WritableTargets, lease.WritableTargets) {
				cp := cur
				if isPassiveBG {
					return &WorkCopyConflictError{
						Code:          "passive_background_lease_held",
						Message:       fmt.Sprintf("working copy %q write lease %s is still held by passively demoted background segment %q; wait for release or bind a fresh isolated worktree", canonWorkCopy, cur.LeaseID, cur.SegmentID),
						BlockingLease: &cp,
					}
				}
				return &WorkCopyConflictError{
					Code:          "write_isolation_unproven",
					Message:       fmt.Sprintf("working copy %q target scope %v conflicts with active lease %s held by segment %q (%v)", canonWorkCopy, lease.WritableTargets, cur.LeaseID, cur.SegmentID, cur.WritableTargets),
					BlockingLease: &cp,
				}
			}
			return nil
		}); err != nil {
			return err
		}

		// 2. Check conflicts against existing P2-06/P2-07 Workspace.WriteLease records
		// (crucial when PreemptForegroundSegmentAtomic demoted S1 on bucketWorkspaces!).
		if bw != nil {
			if err := bw.ForEach(func(_, v []byte) error {
				var ws model.Workspace
				if uErr := json.Unmarshal(v, &ws); uErr != nil {
					return uErr
				}
				if ws.WriteLease == nil || ws.WriteLease.Status == model.WorktreeLeaseReleased {
					return nil
				}
				wsRoot := ws.WriteLease.RootPath
				if strings.TrimSpace(wsRoot) == "" {
					wsRoot = ws.RootPath
				}
				if PathCompareKey(wsRoot) != workKey {
					return nil
				}
				if ws.WriteLease.Status == model.WorktreeLeaseNeedsVerification {
					cp := *ws.WriteLease
					return &WorkCopyConflictError{
						Code:                   "workcopy_lease_unverified",
						Message:                fmt.Sprintf("workspace %q working copy %q requires verification before new managed writes", ws.ID, canonWorkCopy),
						BlockingWorkspaceLease: &cp,
					}
				}
				if ws.WriteLease.SegmentID != lease.SegmentID {
					cp := *ws.WriteLease
					if ws.WriteLease.Background {
						return &WorkCopyConflictError{
							Code:                   "passive_background_lease_held",
							Message:                fmt.Sprintf("workspace %q working copy %q write lease is still held by passively demoted background segment %q; wait for release or bind a fresh isolated worktree", ws.ID, canonWorkCopy, ws.WriteLease.SegmentID),
							BlockingWorkspaceLease: &cp,
						}
					}
					return &WorkCopyConflictError{
						Code:                   "write_isolation_unproven",
						Message:                fmt.Sprintf("workspace %q working copy %q write lease is held by segment %q", ws.ID, canonWorkCopy, ws.WriteLease.SegmentID),
						BlockingWorkspaceLease: &cp,
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}

		now := s.now()
		if reuseLeaseID != "" {
			lease.LeaseID = reuseLeaseID
			if !reuseBoundAt.IsZero() {
				lease.BoundAt = reuseBoundAt
			}
		} else if strings.TrimSpace(lease.LeaseID) == "" {
			seq, cErr := nextCounter(tx, keySeqWorkCopyLease)
			if cErr != nil {
				return cErr
			}
			lease.LeaseID = fmt.Sprintf("wcl-%04d", seq)
		}
		lease.Status = model.WorktreeLeaseActive
		if lease.BoundAt.IsZero() {
			lease.BoundAt = now
		}
		lease.UpdatedAt = now
		lease.LastVerifiedAt = now

		if err := putJSON(bl, []byte(lease.LeaseID), lease); err != nil {
			return err
		}

		// Sync direct-leased working copies with Workspace.WriteLease so D163
		// PreemptForegroundSegmentAtomic automatically preserves this lease on preemption.
		if lease.IsolationMode == model.WorkCopyModeDirectLeased && lease.WorkspaceID != "" && bw != nil {
			if ws, ok, wErr := getJSON[model.Workspace](bw, []byte(lease.WorkspaceID)); wErr == nil && ok {
				if PathCompareKey(ws.RootPath) == workKey {
					ws.WriteLease = &model.WorktreeWriteLease{
						WorkspaceID: ws.ID,
						RootPath:    ws.RootPath,
						SegmentID:   lease.SegmentID,
						AttemptID:   lease.AttemptID,
						TaskID:      lease.TaskID,
						ExecutorID:  lease.ExecutorID,
						ExecutorPID: lease.ExecutorPID,
						Background:  lease.Background,
						Status:      model.WorktreeLeaseActive,
						Reason:      lease.Reason,
						AcquiredAt:  lease.BoundAt,
						UpdatedAt:   now,
					}
					ws.Version++
					ws.UpdatedAt = now
					if err := putJSON(bw, []byte(ws.ID), ws); err != nil {
						return err
					}
				}
			}
		}

		out = lease
		return nil
	})
	return out, err
}

// GetWorkCopyLease retrieves a persisted WorkCopyLease by ID.
func (s *Store) GetWorkCopyLease(leaseID string) (model.WorkCopyLease, bool, error) {
	leaseID = strings.TrimSpace(leaseID)
	if leaseID == "" {
		return model.WorkCopyLease{}, false, nil
	}
	var out model.WorkCopyLease
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		bl := tx.Bucket(bucketWorkCopyLeases)
		if bl == nil {
			return nil
		}
		rec, ok, err := getJSON[model.WorkCopyLease](bl, []byte(leaseID))
		if err != nil {
			return err
		}
		if ok {
			// Reflect passive background demotion recorded on SegmentNode / Workspace.WriteLease.
			syncPassiveBackgroundFlagTx(tx, &rec)
		}
		out = rec
		found = ok
		return nil
	})
	return out, found, err
}

// ListWorkCopyLeases returns all persisted WorkCopyLeases optionally filtered
// by taskID and/or segmentID, sorted by LeaseID ascending.
func (s *Store) ListWorkCopyLeases(filterTaskID, filterSegmentID string) ([]model.WorkCopyLease, error) {
	filterTaskID = strings.TrimSpace(filterTaskID)
	filterSegmentID = strings.TrimSpace(filterSegmentID)
	out := make([]model.WorkCopyLease, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		bl := tx.Bucket(bucketWorkCopyLeases)
		if bl == nil {
			return nil
		}
		return bl.ForEach(func(_, v []byte) error {
			var rec model.WorkCopyLease
			if uErr := json.Unmarshal(v, &rec); uErr != nil {
				return fmt.Errorf("storage: unmarshal workcopy lease: %w", uErr)
			}
			if filterTaskID != "" && rec.TaskID != filterTaskID {
				return nil
			}
			if filterSegmentID != "" && rec.SegmentID != filterSegmentID {
				return nil
			}
			syncPassiveBackgroundFlagTx(tx, &rec)
			out = append(out, rec)
			return nil
		})
	})
	sort.Slice(out, func(i, j int) bool {
		return comparePrefixedID(out[i].LeaseID, out[j].LeaseID, "wcl-") < 0
	})
	return out, err
}

func syncPassiveBackgroundFlagTx(tx *bbolt.Tx, rec *model.WorkCopyLease) {
	if rec == nil || rec.Status != model.WorktreeLeaseActive {
		return
	}
	if !rec.Background {
		if bs := tx.Bucket(bucketSegments); bs != nil && rec.SegmentID != "" {
			if node, ok, err := getJSON[model.SegmentNode](bs, []byte(rec.SegmentID)); err == nil && ok && node.Background {
				rec.Background = true
			}
		}
	}
	if !rec.Background && rec.WorkspaceID != "" {
		if bw := tx.Bucket(bucketWorkspaces); bw != nil {
			if ws, ok, err := getJSON[model.Workspace](bw, []byte(rec.WorkspaceID)); err == nil && ok &&
				ws.WriteLease != nil && ws.WriteLease.SegmentID == rec.SegmentID && ws.WriteLease.Background {
				rec.Background = true
			}
		}
	}
}

// UpdateWorkCopyLeaseAtomic atomically mutates a persisted WorkCopyLease.
func (s *Store) UpdateWorkCopyLeaseAtomic(leaseID string, mut func(*model.WorkCopyLease) error) (model.WorkCopyLease, error) {
	leaseID = strings.TrimSpace(leaseID)
	if leaseID == "" {
		return model.WorkCopyLease{}, ErrNotFound
	}
	var out model.WorkCopyLease
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bl := tx.Bucket(bucketWorkCopyLeases)
		if bl == nil {
			return ErrNotFound
		}
		rec, ok, err := getJSON[model.WorkCopyLease](bl, []byte(leaseID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if mut != nil {
			if err := mut(&rec); err != nil {
				return err
			}
		}
		rec.UpdatedAt = s.now()
		if err := putJSON(bl, []byte(rec.LeaseID), rec); err != nil {
			return err
		}
		out = rec
		return nil
	})
	return out, err
}

// RebindWorkCopyLeaseIdentityAtomic atomically rebinds a provisionally acquired
// WorkCopyLease (and its linked Workspace.WriteLease when direct-leased) to the
// authoritative TaskID, AttemptID, and SegmentID allocated by delegation.
func (s *Store) RebindWorkCopyLeaseIdentityAtomic(leaseID, expectedSegID, taskID, attemptID, segmentID string) (model.WorkCopyLease, error) {
	leaseID = strings.TrimSpace(leaseID)
	expectedSegID = strings.TrimSpace(expectedSegID)
	taskID = strings.TrimSpace(taskID)
	attemptID = strings.TrimSpace(attemptID)
	segmentID = strings.TrimSpace(segmentID)
	if leaseID == "" || segmentID == "" {
		return model.WorkCopyLease{}, errors.New("storage: lease_id and segment_id are required")
	}
	var out model.WorkCopyLease
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bl := tx.Bucket(bucketWorkCopyLeases)
		if bl == nil {
			return ErrNotFound
		}
		rec, ok, err := getJSON[model.WorkCopyLease](bl, []byte(leaseID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if expectedSegID != "" && rec.SegmentID != expectedSegID {
			cp := rec
			return &WorkCopyConflictError{
				Code:          "workcopy_lease_held",
				Message:       fmt.Sprintf("work copy lease %s belongs to %q, not %q", leaseID, rec.SegmentID, expectedSegID),
				BlockingLease: &cp,
			}
		}
		now := s.now()
		prevSeg := rec.SegmentID
		rec.TaskID = taskID
		rec.AttemptID = attemptID
		rec.SegmentID = segmentID
		rec.UpdatedAt = now
		if err := putJSON(bl, []byte(rec.LeaseID), rec); err != nil {
			return err
		}
		if rec.WorkspaceID != "" {
			if bw := tx.Bucket(bucketWorkspaces); bw != nil {
				if ws, okWS, wErr := getJSON[model.Workspace](bw, []byte(rec.WorkspaceID)); wErr == nil && okWS &&
					ws.WriteLease != nil && ws.WriteLease.SegmentID == prevSeg &&
					PathCompareKey(ws.RootPath) == PathCompareKey(rec.WorkCopyPath) {
					ws.WriteLease.TaskID = taskID
					ws.WriteLease.AttemptID = attemptID
					ws.WriteLease.SegmentID = segmentID
					ws.WriteLease.UpdatedAt = now
					ws.Version++
					ws.UpdatedAt = now
					if err := putJSON(bw, []byte(ws.ID), ws); err != nil {
						return err
					}
				}
			}
		}
		out = rec
		return nil
	})
	return out, err
}

// MarkWorkCopyLeaseBackgroundAtomic retains an active work-copy lease while marking
// it as passively demoted to background following D163 master preemption.
func (s *Store) MarkWorkCopyLeaseBackgroundAtomic(leaseID, reason string) (model.WorkCopyLease, error) {
	leaseID = strings.TrimSpace(leaseID)
	var out model.WorkCopyLease
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bl := tx.Bucket(bucketWorkCopyLeases)
		if bl == nil {
			return ErrNotFound
		}
		rec, ok, err := getJSON[model.WorkCopyLease](bl, []byte(leaseID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if rec.Status != model.WorktreeLeaseActive {
			cp := rec
			return &WorkCopyConflictError{
				Code:          "workcopy_lease_not_active",
				Message:       fmt.Sprintf("work copy lease %s is %s, not active", leaseID, rec.Status),
				BlockingLease: &cp,
			}
		}
		now := s.now()
		rec.Background = true
		if r := strings.TrimSpace(reason); r != "" {
			rec.Reason = r
		}
		rec.UpdatedAt = now
		if err := putJSON(bl, []byte(rec.LeaseID), rec); err != nil {
			return err
		}
		if rec.WorkspaceID != "" {
			if bw := tx.Bucket(bucketWorkspaces); bw != nil {
				if ws, okWS, wErr := getJSON[model.Workspace](bw, []byte(rec.WorkspaceID)); wErr == nil && okWS &&
					ws.WriteLease != nil && ws.WriteLease.Status == model.WorktreeLeaseActive &&
					ws.WriteLease.SegmentID == rec.SegmentID &&
					PathCompareKey(ws.RootPath) == PathCompareKey(rec.WorkCopyPath) {
					ws.WriteLease.Background = true
					if rec.Reason != "" {
						ws.WriteLease.Reason = rec.Reason
					}
					ws.WriteLease.UpdatedAt = now
					ws.Version++
					ws.UpdatedAt = now
					if err := putJSON(bw, []byte(ws.ID), ws); err != nil {
						return err
					}
				}
			}
		}
		out = rec
		return nil
	})
	return out, err
}

// MarkWorkCopyLeaseNeedsVerificationAtomic transitions a work-copy lease (and its
// linked workspace lease & task if bound) into needs_verification, blocking any
// concurrent managed writes until explicitly verified (P3-04, V3-04).
func (s *Store) MarkWorkCopyLeaseNeedsVerificationAtomic(leaseID, reason string) (model.WorkCopyLease, *model.ManagedTask, error) {
	leaseID = strings.TrimSpace(leaseID)
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "workcopy_verification_required"
	}
	var outLease model.WorkCopyLease
	var outTask *model.ManagedTask

	err := s.db.Update(func(tx *bbolt.Tx) error {
		bl := tx.Bucket(bucketWorkCopyLeases)
		if bl == nil {
			return ErrNotFound
		}
		rec, ok, err := getJSON[model.WorkCopyLease](bl, []byte(leaseID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if rec.Status == model.WorktreeLeaseReleased {
			cp := rec
			return &WorkCopyConflictError{
				Code:          "workcopy_lease_not_active",
				Message:       fmt.Sprintf("work copy lease %s is already released", leaseID),
				BlockingLease: &cp,
			}
		}
		now := s.now()
		rec.Status = model.WorktreeLeaseNeedsVerification
		rec.Reason = reason
		rec.UpdatedAt = now
		if err := putJSON(bl, []byte(rec.LeaseID), rec); err != nil {
			return err
		}
		outLease = rec

		if rec.WorkspaceID != "" {
			if bw := tx.Bucket(bucketWorkspaces); bw != nil {
				if ws, okWS, wErr := getJSON[model.Workspace](bw, []byte(rec.WorkspaceID)); wErr == nil && okWS &&
					ws.WriteLease != nil && ws.WriteLease.Status != model.WorktreeLeaseReleased &&
					ws.WriteLease.SegmentID == rec.SegmentID &&
					PathCompareKey(ws.RootPath) == PathCompareKey(rec.WorkCopyPath) {
					ws.WriteLease.Status = model.WorktreeLeaseNeedsVerification
					ws.WriteLease.Reason = reason
					ws.WriteLease.UpdatedAt = now
					ws.Version++
					ws.UpdatedAt = now
					if err := putJSON(bw, []byte(ws.ID), ws); err != nil {
						return err
					}
				}
			}
		}

		if rec.TaskID != "" {
			if bt := tx.Bucket(bucketTasks); bt != nil {
				if t, okT, tErr := getJSON[model.ManagedTask](bt, []byte(rec.TaskID)); tErr == nil && okT {
					t.NeedsVerification = true
					t.VerificationReason = reason
					if t.Status != "completed" && t.Status != "cancelled" {
						t.Status = "needs_verification"
					}
					t.AvailableActions = model.ComputeTaskAvailableActions(t)
					t.Version++
					t.UpdatedAt = now
					if err := putJSON(bt, []byte(t.ID), t); err != nil {
						return err
					}
					cp := t
					outTask = &cp
				}
			}
		}
		return nil
	})
	return outLease, outTask, err
}

// ResolveWorkCopyLeaseVerificationAtomic resolves a needs_verification lease after
// workspace state inspection, transitioning it to either released or active.
func (s *Store) ResolveWorkCopyLeaseVerificationAtomic(
	leaseID, verifiedBy, evidence string,
	release bool,
) (model.WorkCopyLease, *model.ManagedTask, error) {
	leaseID = strings.TrimSpace(leaseID)
	evidence = strings.TrimSpace(evidence)
	var outLease model.WorkCopyLease
	var outTask *model.ManagedTask

	err := s.db.Update(func(tx *bbolt.Tx) error {
		bl := tx.Bucket(bucketWorkCopyLeases)
		if bl == nil {
			return ErrNotFound
		}
		rec, ok, err := getJSON[model.WorkCopyLease](bl, []byte(leaseID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if rec.Status != model.WorktreeLeaseNeedsVerification {
			cp := rec
			return &WorkCopyConflictError{
				Code:          "workcopy_lease_not_pending_verification",
				Message:       fmt.Sprintf("work copy lease %s status is %s, not needs_verification", leaseID, rec.Status),
				BlockingLease: &cp,
			}
		}
		now := s.now()
		if release {
			rec.Status = model.WorktreeLeaseReleased
			rec.Background = false
		} else {
			rec.Status = model.WorktreeLeaseActive
		}
		if evidence != "" {
			rec.Reason = evidence
		}
		rec.LastVerifiedAt = now
		rec.UpdatedAt = now
		if err := putJSON(bl, []byte(rec.LeaseID), rec); err != nil {
			return err
		}
		outLease = rec

		if rec.WorkspaceID != "" {
			if bw := tx.Bucket(bucketWorkspaces); bw != nil {
				if ws, okWS, wErr := getJSON[model.Workspace](bw, []byte(rec.WorkspaceID)); wErr == nil && okWS &&
					ws.WriteLease != nil && ws.WriteLease.Status == model.WorktreeLeaseNeedsVerification &&
					ws.WriteLease.SegmentID == rec.SegmentID &&
					PathCompareKey(ws.RootPath) == PathCompareKey(rec.WorkCopyPath) {
					if release {
						ws.WriteLease.Status = model.WorktreeLeaseReleased
						ws.WriteLease.Background = false
					} else {
						ws.WriteLease.Status = model.WorktreeLeaseActive
					}
					ws.WriteLease.Reason = evidence
					ws.WriteLease.UpdatedAt = now
					ws.Version++
					ws.UpdatedAt = now
					if err := putJSON(bw, []byte(ws.ID), ws); err != nil {
						return err
					}
				}
			}
		}

		if rec.TaskID != "" {
			// Clear task.NeedsVerification only if no other unverified work-copy lease remains for this task.
			hasOtherUnverified := false
			_ = bl.ForEach(func(_, v []byte) error {
				var other model.WorkCopyLease
				if uErr := json.Unmarshal(v, &other); uErr == nil {
					if other.LeaseID != rec.LeaseID && other.TaskID == rec.TaskID && other.Status == model.WorktreeLeaseNeedsVerification {
						hasOtherUnverified = true
					}
				}
				return nil
			})
			if !hasOtherUnverified {
				if bt := tx.Bucket(bucketTasks); bt != nil {
					if t, okT, tErr := getJSON[model.ManagedTask](bt, []byte(rec.TaskID)); tErr == nil && okT {
						t.NeedsVerification = false
						t.VerificationReason = ""
						if t.Status == "needs_verification" {
							t.Status = "in_progress"
						}
						if evidence != "" {
							t.Evidence = evidence
						}
						if strings.TrimSpace(verifiedBy) != "" {
							t.UpdatedBy = strings.TrimSpace(verifiedBy)
						}
						t.AvailableActions = model.ComputeTaskAvailableActions(t)
						t.Version++
						t.UpdatedAt = now
						if err := putJSON(bt, []byte(t.ID), t); err != nil {
							return err
						}
						cp := t
						outTask = &cp
					}
				}
			}
		}
		return nil
	})
	return outLease, outTask, err
}

// ReleaseWorkCopyLeaseAtomic releases an active work-copy write lease after
// checking that it is not needs_verification and has no unconsumed pending
// steers on a still-active segment (D164, P3-04).
func (s *Store) ReleaseWorkCopyLeaseAtomic(leaseID, segmentID, reason string) (model.WorkCopyLease, error) {
	leaseID = strings.TrimSpace(leaseID)
	segmentID = strings.TrimSpace(segmentID)
	var out model.WorkCopyLease
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bl := tx.Bucket(bucketWorkCopyLeases)
		if bl == nil {
			return ErrNotFound
		}
		rec, ok, err := getJSON[model.WorkCopyLease](bl, []byte(leaseID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if rec.Status == model.WorktreeLeaseReleased {
			out = rec
			return nil
		}
		if rec.Status == model.WorktreeLeaseNeedsVerification {
			cp := rec
			return &WorkCopyConflictError{
				Code:          "workcopy_lease_unverified",
				Message:       fmt.Sprintf("work copy lease %s requires verification before release", leaseID),
				BlockingLease: &cp,
			}
		}
		if segmentID != "" && rec.SegmentID != segmentID {
			cp := rec
			return &WorkCopyConflictError{
				Code:          "workcopy_lease_held",
				Message:       fmt.Sprintf("work copy lease %s is held by segment %q, not %q", leaseID, rec.SegmentID, segmentID),
				BlockingLease: &cp,
			}
		}
		if bs := tx.Bucket(bucketSegments); bs != nil && rec.SegmentID != "" {
			if node, okSeg, sErr := getJSON[model.SegmentNode](bs, []byte(rec.SegmentID)); sErr == nil && okSeg && !node.IsTerminal() && node.PendingSteers > 0 {
				return fmt.Errorf("%w: segment %q still has %d pending steer(s) before releasing write lease %s", ErrPendingSteers, node.SegmentID, node.PendingSteers, leaseID)
			}
		}

		now := s.now()
		rec.Status = model.WorktreeLeaseReleased
		rec.Background = false
		if r := strings.TrimSpace(reason); r != "" {
			rec.Reason = r
		}
		rec.UpdatedAt = now
		if err := putJSON(bl, []byte(rec.LeaseID), rec); err != nil {
			return err
		}

		if rec.WorkspaceID != "" {
			if bw := tx.Bucket(bucketWorkspaces); bw != nil {
				if ws, okWS, wErr := getJSON[model.Workspace](bw, []byte(rec.WorkspaceID)); wErr == nil && okWS &&
					ws.WriteLease != nil && ws.WriteLease.Status == model.WorktreeLeaseActive &&
					ws.WriteLease.SegmentID == rec.SegmentID &&
					PathCompareKey(ws.RootPath) == PathCompareKey(rec.WorkCopyPath) {
					ws.WriteLease.Status = model.WorktreeLeaseReleased
					ws.WriteLease.Background = false
					ws.WriteLease.Reason = rec.Reason
					ws.WriteLease.UpdatedAt = now
					ws.Version++
					ws.UpdatedAt = now
					if err := putJSON(bw, []byte(ws.ID), ws); err != nil {
						return err
					}
				}
			}
		}

		out = rec
		return nil
	})
	return out, err
}

// CheckManagedWriteAccess verifies atomically in bbolt that (leaseID, segmentID,
// attemptID) currently holds an active non-conflicting lease covering cleanRel
// and that no passive-background or unverified lease blocks the working copy (D147, D163).
func (s *Store) CheckManagedWriteAccess(leaseID, segmentID, attemptID, cleanRel string) (model.WorkCopyLease, error) {
	leaseID = strings.TrimSpace(leaseID)
	segmentID = strings.TrimSpace(segmentID)
	attemptID = strings.TrimSpace(attemptID)
	var out model.WorkCopyLease

	err := s.db.View(func(tx *bbolt.Tx) error {
		bl := tx.Bucket(bucketWorkCopyLeases)
		if bl == nil {
			return ErrNotFound
		}
		rec, ok, err := getJSON[model.WorkCopyLease](bl, []byte(leaseID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		syncPassiveBackgroundFlagTx(tx, &rec)

		if rec.Status == model.WorktreeLeaseNeedsVerification {
			cp := rec
			return &WorkCopyConflictError{
				Code:          "workcopy_lease_unverified",
				Message:       fmt.Sprintf("work copy lease %s requires verification before managed writes", leaseID),
				BlockingLease: &cp,
			}
		}
		if rec.Status != model.WorktreeLeaseActive {
			cp := rec
			return &WorkCopyConflictError{
				Code:          "workcopy_lease_not_active",
				Message:       fmt.Sprintf("work copy lease %s is %s and cannot authorize managed writes", leaseID, rec.Status),
				BlockingLease: &cp,
			}
		}
		if segmentID != "" && rec.SegmentID != segmentID {
			cp := rec
			return &WorkCopyConflictError{
				Code:          "workcopy_lease_held",
				Message:       fmt.Sprintf("work copy lease %s belongs to segment %q, not %q", leaseID, rec.SegmentID, segmentID),
				BlockingLease: &cp,
			}
		}
		if attemptID != "" && rec.AttemptID != "" && rec.AttemptID != attemptID {
			cp := rec
			return &WorkCopyConflictError{
				Code:          "workcopy_lease_held",
				Message:       fmt.Sprintf("work copy lease %s belongs to attempt %q, not %q", leaseID, rec.AttemptID, attemptID),
				BlockingLease: &cp,
			}
		}
		if cleanRel != "" && !TargetAllowedByScope(cleanRel, rec.WritableTargets) {
			return fmt.Errorf("storage: target %q is outside writable scope %v of lease %s", cleanRel, rec.WritableTargets, leaseID)
		}

		workKey := PathCompareKey(rec.WorkCopyPath)
		targetScope := []string{"."}
		if cleanRel != "" {
			targetScope = []string{cleanRel}
		}

		// Verify no other lease on the same working copy is unverified or overlapping.
		if err := bl.ForEach(func(_, v []byte) error {
			var other model.WorkCopyLease
			if uErr := json.Unmarshal(v, &other); uErr != nil {
				return uErr
			}
			if other.LeaseID == rec.LeaseID || other.Status == model.WorktreeLeaseReleased {
				return nil
			}
			if PathCompareKey(other.WorkCopyPath) != workKey {
				return nil
			}
			syncPassiveBackgroundFlagTx(tx, &other)
			if other.Status == model.WorktreeLeaseNeedsVerification {
				cp := other
				return &WorkCopyConflictError{
					Code:          "workcopy_lease_unverified",
					Message:       fmt.Sprintf("working copy %q has unverified lease %s; managed write blocked", rec.WorkCopyPath, other.LeaseID),
					BlockingLease: &cp,
				}
			}
			if other.SegmentID != rec.SegmentID && WritableTargetsOverlap(other.WritableTargets, targetScope) {
				cp := other
				if other.Background {
					return &WorkCopyConflictError{
						Code:          "passive_background_lease_held",
						Message:       fmt.Sprintf("working copy %q is still held by passively demoted background segment %q", rec.WorkCopyPath, other.SegmentID),
						BlockingLease: &cp,
					}
				}
				return &WorkCopyConflictError{
					Code:          "write_isolation_unproven",
					Message:       fmt.Sprintf("working copy %q target %q overlaps active lease %s held by segment %q", rec.WorkCopyPath, cleanRel, other.LeaseID, other.SegmentID),
					BlockingLease: &cp,
				}
			}
			return nil
		}); err != nil {
			return err
		}

		// Verify no Workspace.WriteLease held by another segment blocks this working copy.
		if bw := tx.Bucket(bucketWorkspaces); bw != nil {
			if err := bw.ForEach(func(_, v []byte) error {
				var ws model.Workspace
				if uErr := json.Unmarshal(v, &ws); uErr != nil {
					return uErr
				}
				if ws.WriteLease == nil || ws.WriteLease.Status == model.WorktreeLeaseReleased {
					return nil
				}
				wsRoot := ws.WriteLease.RootPath
				if strings.TrimSpace(wsRoot) == "" {
					wsRoot = ws.RootPath
				}
				if PathCompareKey(wsRoot) != workKey {
					return nil
				}
				if ws.WriteLease.Status == model.WorktreeLeaseNeedsVerification {
					cp := *ws.WriteLease
					return &WorkCopyConflictError{
						Code:                   "workcopy_lease_unverified",
						Message:                fmt.Sprintf("workspace %q working copy %q requires verification", ws.ID, rec.WorkCopyPath),
						BlockingWorkspaceLease: &cp,
					}
				}
				if ws.WriteLease.SegmentID != rec.SegmentID {
					cp := *ws.WriteLease
					if ws.WriteLease.Background {
						return &WorkCopyConflictError{
							Code:                   "passive_background_lease_held",
							Message:                fmt.Sprintf("workspace %q working copy %q write lease is held by passively demoted background segment %q", ws.ID, rec.WorkCopyPath, ws.WriteLease.SegmentID),
							BlockingWorkspaceLease: &cp,
						}
					}
					return &WorkCopyConflictError{
						Code:                   "write_isolation_unproven",
						Message:                fmt.Sprintf("workspace %q working copy %q write lease is held by segment %q", ws.ID, rec.WorkCopyPath, ws.WriteLease.SegmentID),
						BlockingWorkspaceLease: &cp,
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}

		out = rec
		return nil
	})
	return out, err
}

// AllocateWorkCopyArtifactID allocates the next monotonic art-NNNN identifier
// before writing immutable artifact files to disk so manifest.json can be
// persisted atomically prior to committing the bbolt bundle record.
func (s *Store) AllocateWorkCopyArtifactID() (string, error) {
	var id string
	err := s.db.Update(func(tx *bbolt.Tx) error {
		seq, cErr := nextCounter(tx, keySeqWorkCopyArtifact)
		if cErr != nil {
			return cErr
		}
		id = fmt.Sprintf("art-%04d", seq)
		return nil
	})
	return id, err
}

// NextWorkCopyArtifactVersion returns the next monotonic artifact version number
// for taskID (or leaseID when unbound to a task).
func (s *Store) NextWorkCopyArtifactVersion(taskID, leaseID string) (int, error) {
	taskID = strings.TrimSpace(taskID)
	leaseID = strings.TrimSpace(leaseID)
	maxVer := 0
	err := s.db.View(func(tx *bbolt.Tx) error {
		ba := tx.Bucket(bucketWorkCopyArtifacts)
		if ba == nil {
			return nil
		}
		return ba.ForEach(func(_, v []byte) error {
			var b model.WorkCopyArtifactBundle
			if uErr := json.Unmarshal(v, &b); uErr != nil {
				return uErr
			}
			if taskID != "" && b.TaskID == taskID {
				if b.ArtifactVersion > maxVer {
					maxVer = b.ArtifactVersion
				}
			} else if taskID == "" && leaseID != "" && b.LeaseID == leaseID {
				if b.ArtifactVersion > maxVer {
					maxVer = b.ArtifactVersion
				}
			}
			return nil
		})
	})
	return maxVer + 1, err
}

// SaveWorkCopyArtifactAtomic persists an immutable WorkCopyArtifactBundle, updates
// the bound WorkCopyLease's latest artifact version, and attaches the artifact ref
// to the bound ManagedTask & TaskAttempt in one bbolt transaction (D148, P3-04).
func (s *Store) SaveWorkCopyArtifactAtomic(
	bundle model.WorkCopyArtifactBundle,
	updatedBy string,
) (model.WorkCopyArtifactBundle, *model.ManagedTask, *model.TaskAttempt, error) {
	bundle.LeaseID = strings.TrimSpace(bundle.LeaseID)
	bundle.TaskID = strings.TrimSpace(bundle.TaskID)
	bundle.AttemptID = strings.TrimSpace(bundle.AttemptID)
	bundle.SegmentID = strings.TrimSpace(bundle.SegmentID)
	if bundle.LeaseID == "" {
		return model.WorkCopyArtifactBundle{}, nil, nil, errors.New("storage: lease_id is required to save artifact bundle")
	}

	var outBundle model.WorkCopyArtifactBundle
	var outTask *model.ManagedTask
	var outAttempt *model.TaskAttempt

	err := s.db.Update(func(tx *bbolt.Tx) error {
		ba, err := tx.CreateBucketIfNotExists(bucketWorkCopyArtifacts)
		if err != nil {
			return err
		}
		bl, err := tx.CreateBucketIfNotExists(bucketWorkCopyLeases)
		if err != nil {
			return err
		}
		lease, okLease, err := getJSON[model.WorkCopyLease](bl, []byte(bundle.LeaseID))
		if err != nil {
			return err
		}
		if !okLease {
			return ErrNotFound
		}

		now := s.now()
		if strings.TrimSpace(bundle.ArtifactID) == "" {
			seq, cErr := nextCounter(tx, keySeqWorkCopyArtifact)
			if cErr != nil {
				return cErr
			}
			bundle.ArtifactID = fmt.Sprintf("art-%04d", seq)
		}
		if bundle.ArtifactVersion <= 0 {
			maxVer := 0
			_ = ba.ForEach(func(_, v []byte) error {
				var existing model.WorkCopyArtifactBundle
				if uErr := json.Unmarshal(v, &existing); uErr == nil {
					if bundle.TaskID != "" && existing.TaskID == bundle.TaskID {
						if existing.ArtifactVersion > maxVer {
							maxVer = existing.ArtifactVersion
						}
					} else if bundle.TaskID == "" && existing.LeaseID == bundle.LeaseID {
						if existing.ArtifactVersion > maxVer {
							maxVer = existing.ArtifactVersion
						}
					}
				}
				return nil
			})
			bundle.ArtifactVersion = maxVer + 1
		}
		if strings.TrimSpace(bundle.ArtifactRef) == "" {
			scopeKey := bundle.TaskID
			if scopeKey == "" {
				scopeKey = bundle.LeaseID
			}
			bundle.ArtifactRef = fmt.Sprintf("artifact:%s:v%d:%s", scopeKey, bundle.ArtifactVersion, bundle.ArtifactID)
		}
		if bundle.CreatedAt.IsZero() {
			bundle.CreatedAt = now
		}

		if err := putJSON(ba, []byte(bundle.ArtifactID), bundle); err != nil {
			return err
		}

		lease.ArtifactVersion = bundle.ArtifactVersion
		lease.LatestArtifactID = bundle.ArtifactID
		lease.UpdatedAt = now
		if err := putJSON(bl, []byte(lease.LeaseID), lease); err != nil {
			return err
		}

		if bundle.TaskID != "" {
			if bt := tx.Bucket(bucketTasks); bt != nil {
				if t, okT, tErr := getJSON[model.ManagedTask](bt, []byte(bundle.TaskID)); tErr == nil && okT {
					if !slices.Contains(t.ReusedArtifacts, bundle.ArtifactRef) {
						t.ReusedArtifacts = append(t.ReusedArtifacts, bundle.ArtifactRef)
					}
					if bundle.Summary != "" && strings.TrimSpace(t.Evidence) == "" {
						t.Evidence = bundle.Summary
					}
					if strings.TrimSpace(updatedBy) != "" {
						t.UpdatedBy = strings.TrimSpace(updatedBy)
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
		}

		if bundle.AttemptID != "" {
			if bAtt := tx.Bucket(bucketTaskAttempts); bAtt != nil {
				if a, okA, aErr := getJSON[model.TaskAttempt](bAtt, []byte(bundle.AttemptID)); aErr == nil && okA {
					if !slices.Contains(a.ArtifactRefs, bundle.ArtifactRef) {
						a.ArtifactRefs = append(a.ArtifactRefs, bundle.ArtifactRef)
					}
					a.UpdatedAt = now
					if err := putJSON(bAtt, []byte(a.ID), a); err != nil {
						return err
					}
					aCopy := a
					outAttempt = &aCopy
				}
			}
		}

		outBundle = bundle
		return nil
	})
	return outBundle, outTask, outAttempt, err
}

// GetWorkCopyArtifact retrieves an immutable WorkCopyArtifactBundle by ID.
func (s *Store) GetWorkCopyArtifact(artifactID string) (model.WorkCopyArtifactBundle, bool, error) {
	artifactID = strings.TrimSpace(artifactID)
	if artifactID == "" {
		return model.WorkCopyArtifactBundle{}, false, nil
	}
	var out model.WorkCopyArtifactBundle
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		ba := tx.Bucket(bucketWorkCopyArtifacts)
		if ba == nil {
			return nil
		}
		rec, ok, err := getJSON[model.WorkCopyArtifactBundle](ba, []byte(artifactID))
		if err != nil {
			return err
		}
		out = rec
		found = ok
		return nil
	})
	return out, found, err
}

// ListWorkCopyArtifacts returns immutable artifact bundles filtered by taskID
// and/or leaseID, ordered by ArtifactVersion ascending.
func (s *Store) ListWorkCopyArtifacts(taskID, leaseID string) ([]model.WorkCopyArtifactBundle, error) {
	taskID = strings.TrimSpace(taskID)
	leaseID = strings.TrimSpace(leaseID)
	out := make([]model.WorkCopyArtifactBundle, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		ba := tx.Bucket(bucketWorkCopyArtifacts)
		if ba == nil {
			return nil
		}
		return ba.ForEach(func(_, v []byte) error {
			var b model.WorkCopyArtifactBundle
			if uErr := json.Unmarshal(v, &b); uErr != nil {
				return fmt.Errorf("storage: unmarshal workcopy artifact: %w", uErr)
			}
			if taskID != "" && b.TaskID != taskID {
				return nil
			}
			if leaseID != "" && b.LeaseID != leaseID {
				return nil
			}
			out = append(out, b)
			return nil
		})
	})
	sort.Slice(out, func(i, j int) bool {
		if out[i].ArtifactVersion != out[j].ArtifactVersion {
			return out[i].ArtifactVersion < out[j].ArtifactVersion
		}
		return comparePrefixedID(out[i].ArtifactID, out[j].ArtifactID, "art-") < 0
	})
	return out, err
}

// IsStrictlyWithinDir reports whether targetPath (after canonical symlink
// resolution) is strictly a descendant of parentDir (never equal to parentDir
// itself and never escaping via ".." or symlinks).
func IsStrictlyWithinDir(parentDir, targetPath string) (bool, error) {
	canonParent, err := CanonicalTargetPath(parentDir)
	if err != nil {
		return false, err
	}
	canonTarget, err := CanonicalTargetPath(targetPath)
	if err != nil {
		return false, err
	}
	if PathCompareKey(canonParent) == PathCompareKey(canonTarget) {
		return false, nil
	}
	// On Windows, filepath.Rel is case-sensitive on drive letters unless aligned;
	// verify via normalized comparison keys after cleaning.
	parentKey := PathCompareKey(canonParent)
	targetKey := PathCompareKey(canonTarget)
	sep := string(filepath.Separator)
	if !strings.HasSuffix(parentKey, sep) {
		parentKey += sep
	}
	if !strings.HasPrefix(targetKey, parentKey) {
		return false, nil
	}
	// Double-check the symlink target itself if targetPath exists.
	if info, lErr := os.Lstat(targetPath); lErr == nil && info.Mode()&os.ModeSymlink != 0 {
		if resolved, rErr := filepath.EvalSymlinks(targetPath); rErr != nil {
			return false, nil
		} else {
			resKey := PathCompareKey(resolved)
			if !strings.HasPrefix(resKey, parentKey) {
				return false, nil
			}
		}
	}
	return true, nil
}
