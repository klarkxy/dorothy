package storage

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.etcd.io/bbolt"

	"dorothy/internal/model"
)

// --- bbolt Segment DAG & Branch Ref Operations (D159–D164) ---

// EnsureMainSegmentGraph atomically guarantees that the unique "main" branch ref
// (refs/heads/main), its root active SegmentNode, and the read-only "dream" ref
// (refs/dream) exist in bbolt and on disk. On restart against the same data dir,
// it reuses the existing main ref and head segment ID without duplication (D159, V2-60).
func (s *Store) EnsureMainSegmentGraph(
	harness model.HarnessKind,
	modelName string,
	workspaceDir string,
	docs *SegmentDocStore,
) (model.BranchRefState, model.SegmentNode, error) {
	var mainRef model.BranchRefState
	var headNode model.SegmentNode

	err := s.db.Update(func(tx *bbolt.Tx) error {
		bb := tx.Bucket(bucketBranches)
		bs := tx.Bucket(bucketSegments)
		bSeg := tx.Bucket(bucketSegment)
		now := time.Now().UTC()

		// 1. Ensure unique main ref.
		br, hasMain, err := getJSON[model.BranchRefState](bb, []byte("main"))
		if err != nil {
			return err
		}
		if !hasMain {
			br = model.BranchRefState{
				Ref:            "main",
				FullRef:        model.FullBranchRef("main"),
				Role:           model.SegmentRoleMain,
				RefVersion:     1,
				ControlVersion: 1,
				Controller:     "dot",
				UpdatedAt:      now,
			}
		} else {
			if br.FullRef == "" {
				br.FullRef = model.FullBranchRef("main")
			}
			if br.Role == "" {
				br.Role = model.SegmentRoleMain
			}
			if br.ControlVersion <= 0 {
				br.ControlVersion = 1
			}
			if br.Controller == "" {
				br.Controller = "dot"
			}
		}

		// 2. Determine or allocate head segment ID for main.
		// Reconcile crash drift where keySegmentCurrent advanced ahead of bucketBranches["main"] (P2-06 V2-47).
		segID := strings.TrimSpace(br.HeadSegmentID)
		if legacySeg, okLegacy, lErr := getJSON[model.SegmentState](bSeg, keySegmentCurrent); lErr == nil && okLegacy {
			if legID := strings.TrimSpace(legacySeg.SegmentID); legID != "" {
				if segID == "" {
					segID = legID
				} else if segID != legID {
					if legNode, hasLeg, _ := getJSON[model.SegmentNode](bs, []byte(legID)); !hasLeg || !legNode.IsTerminal() {
						segID = legID
						br.RefVersion++
					}
				}
			}
		}
		if segID == "" {
			seq, cErr := nextCounter(tx, keySeqSegment)
			if cErr != nil {
				return cErr
			}
			segID = fmt.Sprintf("seg-%04d", seq)
		}

		// 3. Ensure root SegmentNode exists in bucketSegments.
		node, hasNode, err := getJSON[model.SegmentNode](bs, []byte(segID))
		if err != nil {
			return err
		}
		if !hasNode {
			node = model.SegmentNode{
				SegmentID:      segID,
				Ref:            "main",
				FullRef:        model.FullBranchRef("main"),
				Role:           model.SegmentRoleMain,
				Status:         model.SegmentStatusActive,
				ForkTrigger:    model.ForkTriggerRoot,
				Harness:        harness,
				Model:          strings.TrimSpace(modelName),
				WorkspaceDir:   strings.TrimSpace(workspaceDir),
				Controller:     br.Controller,
				ControlVersion: br.EffectiveControlVersion(),
				Scope:          model.DefaultSegmentScope(model.SegmentRoleMain, "", ""),
				CreatedAt:      now,
				UpdatedAt:      now,
			}
			if err := putJSON(bs, []byte(segID), node); err != nil {
				return err
			}
		}

		br.HeadSegmentID = segID
		br.UpdatedAt = now
		if err := putJSON(bb, []byte("main"), br); err != nil {
			return err
		}

		// Keep legacy keySegmentCurrent synchronized with main's initial head SegmentID
		// so the first regular main turn or rotation links cleanly into the Segment DAG.
		curState, hasLegacy, _ := getJSON[model.SegmentState](bSeg, keySegmentCurrent)
		if !hasLegacy || strings.TrimSpace(curState.SegmentID) == "" {
			curState.SegmentID = segID
			curState.Harness = harness
			curState.Model = strings.TrimSpace(modelName)
			if curState.CreatedAt.IsZero() {
				curState.CreatedAt = now
			}
			if err := putJSON(bSeg, keySegmentCurrent, curState); err != nil {
				return err
			}
		}

		// 4. Ensure read-only dream ref exists (D159).
		if _, hasDream, dErr := getJSON[model.BranchRefState](bb, []byte("dream")); dErr == nil && !hasDream {
			dreamRef := model.BranchRefState{
				Ref:            "dream",
				FullRef:        model.FullBranchRef("dream"),
				Role:           model.SegmentRoleDream,
				RefVersion:     1,
				ControlVersion: 1,
				Controller:     "core",
				ReadOnly:       true,
				UpdatedAt:      now,
			}
			if err := putJSON(bb, []byte("dream"), dreamRef); err != nil {
				return err
			}
		}

		mainRef = br
		headNode = node
		return nil
	})
	if err != nil {
		return model.BranchRefState{}, model.SegmentNode{}, err
	}

	if docs != nil {
		if path, docErr := docs.EnsureSegmentFile(headNode); docErr == nil && path != "" && headNode.MarkdownPath != path {
			if saved, sErr := s.SetSegmentMarkdownPathAtomic(headNode.SegmentID, path); sErr == nil {
				headNode = saved
			}
		}
	}
	return mainRef, headNode, nil
}

// GetSegmentNode retrieves a SegmentNode by segment ID.
func (s *Store) GetSegmentNode(segID string) (model.SegmentNode, bool, error) {
	segID = strings.TrimSpace(segID)
	if segID == "" {
		return model.SegmentNode{}, false, nil
	}
	var out model.SegmentNode
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		n, ok, err := getJSON[model.SegmentNode](tx.Bucket(bucketSegments), []byte(segID))
		if err != nil {
			return err
		}
		out = n
		found = ok
		return nil
	})
	return out, found, err
}

// SaveSegmentNode persists an updated SegmentNode record.
func (s *Store) SaveSegmentNode(node model.SegmentNode) (model.SegmentNode, error) {
	node.SegmentID = strings.TrimSpace(node.SegmentID)
	if node.SegmentID == "" {
		return model.SegmentNode{}, errors.New("storage: segment_id is required")
	}
	if node.Ref != "" {
		node.Ref = model.NormalizeBranchRef(node.Ref)
		node.FullRef = model.FullBranchRef(node.Ref)
	}
	if node.ControlVersion <= 0 {
		node.ControlVersion = 1
	}
	now := time.Now().UTC()
	if node.CreatedAt.IsZero() {
		node.CreatedAt = now
	}
	node.UpdatedAt = now
	err := s.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket(bucketSegments), []byte(node.SegmentID), node)
	})
	return node, err
}

// ListSegmentNodes returns all SegmentNode records ordered by segment ID.
func (s *Store) ListSegmentNodes() ([]model.SegmentNode, error) {
	out := make([]model.SegmentNode, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketSegments).ForEach(func(_, v []byte) error {
			var n model.SegmentNode
			if err := json.Unmarshal(v, &n); err != nil {
				return fmt.Errorf("storage: unmarshal segment node: %w", err)
			}
			out = append(out, n)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		return comparePrefixedID(out[i].SegmentID, out[j].SegmentID, "seg-") < 0
	})
	return out, nil
}

// ResolveSegmentOrRef resolves either a segment ID (e.g. "seg-0002") or a branch ref
// (short or full, e.g. "main", "refs/heads/main", "task/t1", "refs/tasks/t1", "branch/ws-001").
func (s *Store) ResolveSegmentOrRef(idOrRef string) (model.SegmentNode, model.BranchRefState, error) {
	var outNode model.SegmentNode
	var outBranch model.BranchRefState
	err := s.db.View(func(tx *bbolt.Tx) error {
		node, br, err := resolveSegmentOrRefTx(tx, idOrRef)
		if err != nil {
			return err
		}
		outNode = node
		outBranch = br
		return nil
	})
	return outNode, outBranch, err
}

func resolveSegmentOrRefTx(tx *bbolt.Tx, idOrRef string) (model.SegmentNode, model.BranchRefState, error) {
	raw := strings.TrimSpace(idOrRef)
	if raw == "" {
		raw = "main"
	}
	bs := tx.Bucket(bucketSegments)
	bb := tx.Bucket(bucketBranches)

	// Try direct segment ID match first.
	if node, ok, err := getJSON[model.SegmentNode](bs, []byte(raw)); err != nil {
		return model.SegmentNode{}, model.BranchRefState{}, err
	} else if ok {
		ref := model.NormalizeBranchRef(node.Ref)
		br, hasBr, bErr := getJSON[model.BranchRefState](bb, []byte(ref))
		if bErr != nil {
			return model.SegmentNode{}, model.BranchRefState{}, bErr
		}
		if !hasBr {
			br = model.BranchRefState{
				Ref:            ref,
				FullRef:        model.FullBranchRef(ref),
				Role:           node.Role,
				HeadSegmentID:  node.SegmentID,
				RefVersion:     1,
				ControlVersion: node.EffectiveControlVersion(),
				WorkspaceID:    node.WorkspaceID,
				TaskID:         node.TaskID,
				Controller:     node.Controller,
				TakenOver:      node.TakenOver,
				TakenOverBy:    node.TakenOverBy,
				UpdatedAt:      node.UpdatedAt,
			}
		}
		return node, br, nil
	}

	// Otherwise resolve as branch ref.
	normRef := model.NormalizeBranchRef(raw)
	br, hasBr, err := getJSON[model.BranchRefState](bb, []byte(normRef))
	if err != nil {
		return model.SegmentNode{}, model.BranchRefState{}, err
	}
	if !hasBr {
		return model.SegmentNode{}, model.BranchRefState{}, ErrNotFound
	}
	if strings.TrimSpace(br.HeadSegmentID) == "" {
		return model.SegmentNode{}, br, ErrNotFound
	}
	node, hasNode, err := getJSON[model.SegmentNode](bs, []byte(br.HeadSegmentID))
	if err != nil {
		return model.SegmentNode{}, model.BranchRefState{}, err
	}
	if !hasNode {
		return model.SegmentNode{}, br, ErrNotFound
	}
	return node, br, nil
}

// CreateForkSegment atomically allocates a derived SegmentNode and creates/updates
// its branch ref in bbolt. Active task/branch forks never move refs/heads/main (D159, D163).
func (s *Store) CreateForkSegment(node model.SegmentNode, parentRef string, advanceTargetHead bool) (model.SegmentNode, model.BranchRefState, error) {
	var outNode model.SegmentNode
	var outBranch model.BranchRefState

	err := s.db.Update(func(tx *bbolt.Tx) error {
		bs := tx.Bucket(bucketSegments)
		bb := tx.Bucket(bucketBranches)
		now := time.Now().UTC()

		if strings.TrimSpace(node.SegmentID) == "" {
			seq, err := nextCounter(tx, keySeqSegment)
			if err != nil {
				return err
			}
			node.SegmentID = fmt.Sprintf("seg-%04d", seq)
		}

		ref := model.NormalizeBranchRef(node.Ref)
		if ref == "" || (ref == "main" && !advanceTargetHead) {
			switch node.Role {
			case model.SegmentRoleTask:
				if node.TaskID != "" {
					ref = "task/" + node.TaskID + "-" + node.SegmentID
				} else {
					ref = "task/" + node.SegmentID
				}
			case model.SegmentRoleDream:
				ref = "dream"
			default:
				ref = "branch/" + node.SegmentID
			}
		}

		node.Ref = ref
		node.FullRef = model.FullBranchRef(ref)
		if node.Role == "" {
			node.Role = model.InferSegmentRole(ref)
		}
		if node.Status == "" {
			node.Status = model.SegmentStatusActive
		}
		if node.ForkTrigger == "" {
			node.ForkTrigger = model.ForkTriggerActive
		}
		if node.Controller == "" {
			if node.Role == model.SegmentRoleDream {
				node.Controller = "core"
			} else {
				node.Controller = "dot"
			}
		}
		if node.ControlVersion <= 0 {
			node.ControlVersion = 1
		}
		if node.CreatedAt.IsZero() {
			node.CreatedAt = now
		}
		node.UpdatedAt = now

		br, exists, err := getJSON[model.BranchRefState](bb, []byte(ref))
		if err != nil {
			return err
		}
		if !exists {
			br = model.BranchRefState{
				Ref:            ref,
				FullRef:        model.FullBranchRef(ref),
				Role:           node.Role,
				HeadSegmentID:  node.SegmentID,
				RefVersion:     1,
				ControlVersion: node.ControlVersion,
				WorkspaceID:    node.WorkspaceID,
				TaskID:         node.TaskID,
				ParentRef:      model.NormalizeBranchRef(parentRef),
				Controller:     node.Controller,
				ReadOnly:       node.Role == model.SegmentRoleDream,
				UpdatedAt:      now,
			}
		} else {
			br.HeadSegmentID = node.SegmentID
			br.RefVersion++
			if br.ControlVersion <= 0 {
				br.ControlVersion = 1
			}
			node.ControlVersion = br.ControlVersion
			if node.WorkspaceID != "" {
				br.WorkspaceID = node.WorkspaceID
			}
			if node.TaskID != "" {
				br.TaskID = node.TaskID
			}
			if br.FullRef == "" {
				br.FullRef = model.FullBranchRef(ref)
			}
			if br.Role == "" {
				br.Role = node.Role
			}
			br.UpdatedAt = now
		}

		if err := putJSON(bs, []byte(node.SegmentID), node); err != nil {
			return err
		}
		if err := putJSON(bb, []byte(ref), br); err != nil {
			return err
		}

		outNode = node
		outBranch = br
		return nil
	})
	return outNode, outBranch, err
}

// PreemptForegroundSegmentAtomic performs D163/D164 human-interrupt passive preemptive fork
// in a single atomic bbolt transaction:
//  1. Demotes the constructing foreground segment S1 to background (preserving its worktree write lease),
//  2. Allocates the new foreground segment S2 with ForkTriggerPassivePreempt and WriteLeaseHeld=false,
//  3. Atomically advances the branch ref head pointer from S1 -> S2 and bumps RefVersion & ControlVersion.
func (s *Store) PreemptForegroundSegmentAtomic(
	branchRef string,
	newNode model.SegmentNode,
	workspaceID string,
	reason string,
) (demoted model.SegmentNode, newHead model.SegmentNode, br model.BranchRefState, change model.BranchHeadChange, err error) {
	ref := model.NormalizeBranchRef(branchRef)
	if ref == "dream" {
		return model.SegmentNode{}, model.SegmentNode{}, model.BranchRefState{}, model.BranchHeadChange{}, ErrDreamReadOnly
	}
	err = s.db.Update(func(tx *bbolt.Tx) error {
		bb := tx.Bucket(bucketBranches)
		bs := tx.Bucket(bucketSegments)
		bw := tx.Bucket(bucketWorkspaces)
		now := time.Now().UTC()

		curBranch, ok, bErr := getJSON[model.BranchRefState](bb, []byte(ref))
		if bErr != nil {
			return bErr
		}
		if !ok || strings.TrimSpace(curBranch.HeadSegmentID) == "" {
			return ErrNotFound
		}
		if curBranch.TakenOver {
			return ErrTakeoverActive
		}

		oldHead, hasOld, sErr := getJSON[model.SegmentNode](bs, []byte(curBranch.HeadSegmentID))
		if sErr != nil {
			return sErr
		}
		if !hasOld {
			return ErrNotFound
		}
		if oldHead.IsTerminal() {
			return ErrSegmentSealed
		}

		// Demote old foreground head S1 to background while keeping any active worktree write lease intact.
		oldHead.Background = true
		oldHead.UpdatedAt = now

		if bw != nil {
			var toUpdate []model.Workspace
			if err := bw.ForEach(func(_, v []byte) error {
				var ws model.Workspace
				if uErr := json.Unmarshal(v, &ws); uErr != nil {
					return uErr
				}
				if ws.WriteLease != nil &&
					ws.WriteLease.Status == model.WorktreeLeaseActive &&
					ws.WriteLease.SegmentID == oldHead.SegmentID {
					ws.WriteLease.Background = true
					ws.WriteLease.Reason = strings.TrimSpace(reason)
					if ws.WriteLease.Reason == "" {
						ws.WriteLease.Reason = "master_passive_preempt"
					}
					ws.WriteLease.UpdatedAt = now
					ws.Version++
					ws.UpdatedAt = now
					toUpdate = append(toUpdate, ws)
					oldHead.WriteLeaseHeld = true
				}
				return nil
			}); err != nil {
				return err
			}
			for _, ws := range toUpdate {
				if err := putJSON(bw, []byte(ws.ID), ws); err != nil {
					return err
				}
			}
		}

		// Allocate new foreground head S2.
		if strings.TrimSpace(newNode.SegmentID) == "" {
			seq, cErr := nextCounter(tx, keySeqSegment)
			if cErr != nil {
				return cErr
			}
			newNode.SegmentID = fmt.Sprintf("seg-%04d", seq)
		}
		nextCtrlVer := curBranch.EffectiveControlVersion() + 1
		newNode.Ref = ref
		newNode.FullRef = model.FullBranchRef(ref)
		newNode.Role = oldHead.Role
		if newNode.Role == "" {
			newNode.Role = model.InferSegmentRole(ref)
		}
		newNode.Status = model.SegmentStatusActive
		newNode.ForkTrigger = model.ForkTriggerPassivePreempt
		newNode.ParentSegmentID = oldHead.SegmentID
		if newNode.ForkFromMsgID == "" {
			newNode.ForkFromMsgID = oldHead.LastMessageID
		}
		if newNode.Harness == "" {
			newNode.Harness = oldHead.Harness
		}
		if newNode.Model == "" {
			newNode.Model = oldHead.Model
		}
		if newNode.WorkspaceID == "" {
			newNode.WorkspaceID = oldHead.WorkspaceID
		}
		if newNode.WorkspaceDir == "" {
			newNode.WorkspaceDir = oldHead.WorkspaceDir
		}
		newNode.Controller = curBranch.Controller
		if newNode.Controller == "" {
			newNode.Controller = "dot"
		}
		newNode.ControlVersion = nextCtrlVer
		newNode.Background = false
		newNode.WriteLeaseHeld = false // Never steals S1's active worktree write lease!
		if newNode.Scope.Role == "" {
			newNode.Scope = oldHead.Scope
		}
		newNode.Scope.ParentSegmentID = oldHead.SegmentID
		newNode.CreatedAt = now
		newNode.UpdatedAt = now

		if !slices.Contains(curBranch.BackgroundSegments, oldHead.SegmentID) {
			curBranch.BackgroundSegments = append(curBranch.BackgroundSegments, oldHead.SegmentID)
		}
		curBranch.HeadSegmentID = newNode.SegmentID
		curBranch.RefVersion++
		curBranch.ControlVersion = nextCtrlVer
		curBranch.UpdatedAt = now

		// Keep legacy current segment synced when main advances.
		if ref == "main" {
			if legacySeg, okLegacy, lErr := getJSON[model.SegmentState](tx.Bucket(bucketSegment), keySegmentCurrent); lErr == nil && okLegacy {
				legacySeg.SegmentID = newNode.SegmentID
				legacySeg.ACPSessionID = ""
				legacySeg.TurnPhase = model.TurnPhaseIdle
				_ = putJSON(tx.Bucket(bucketSegment), keySegmentCurrent, legacySeg)
			}
		}

		if err := putJSON(bs, []byte(oldHead.SegmentID), oldHead); err != nil {
			return err
		}
		if err := putJSON(bs, []byte(newNode.SegmentID), newNode); err != nil {
			return err
		}
		if err := putJSON(bb, []byte(ref), curBranch); err != nil {
			return err
		}

		demoted = oldHead
		newHead = newNode
		br = curBranch
		change = model.BranchHeadChange{
			BranchRef:           ref,
			OldSegmentID:        oldHead.SegmentID,
			NewSegmentID:        newNode.SegmentID,
			RefVersion:          curBranch.RefVersion,
			WorkspaceID:         curBranch.WorkspaceID,
			Reason:              strings.TrimSpace(reason),
			BackgroundSegmentID: oldHead.SegmentID,
		}
		return nil
	})
	return demoted, newHead, br, change, err
}

// TakeoverSegmentAtomic atomically switches branch/segment control to master with
// optimistic ControlVersion fencing, pausing automatic parent dispatch and early merge (V2-61).
// For demoted background segments, takeover is tracked on the SegmentNode alone without
// mutating the foreground branch head's control state.
func (s *Store) TakeoverSegmentAtomic(idOrRef string, expectedVersion int64, controller string) (model.BranchRefState, model.SegmentNode, error) {
	controller = strings.TrimSpace(controller)
	if controller == "" {
		controller = "master"
	}
	var outBranch model.BranchRefState
	var outNode model.SegmentNode

	err := s.db.Update(func(tx *bbolt.Tx) error {
		node, br, err := resolveSegmentOrRefTx(tx, idOrRef)
		if err != nil {
			return err
		}
		if br.ReadOnly || node.Role == model.SegmentRoleDream {
			return ErrDreamReadOnly
		}
		if node.IsTerminal() {
			return ErrSegmentSealed
		}
		onHead := isBranchHead(br, node)
		curVer := effectiveControlVersionForSegment(br, node)
		if expectedVersion <= 0 || curVer != expectedVersion {
			var curObj any = node
			if onHead {
				curObj = br
			}
			return &VersionConflictError{
				Object:          "segment_control",
				TargetID:        node.SegmentID,
				ExpectedVersion: expectedVersion,
				CurrentVersion:  curVer,
				Current:         curObj,
			}
		}

		now := time.Now().UTC()
		nextVer := curVer + 1
		node.ControlVersion = nextVer
		node.Controller = controller
		node.TakenOver = true
		node.TakenOverBy = controller
		node.UpdatedAt = now

		if err := putJSON(tx.Bucket(bucketSegments), []byte(node.SegmentID), node); err != nil {
			return err
		}
		if onHead {
			br.ControlVersion = nextVer
			br.Controller = controller
			br.TakenOver = true
			br.TakenOverBy = controller
			br.ParentPaused = true
			br.UpdatedAt = now
			if err := putJSON(tx.Bucket(bucketBranches), []byte(br.Ref), br); err != nil {
				return err
			}
		}
		outBranch = br
		outNode = node
		return nil
	})
	return outBranch, outNode, err
}

// ReleaseSegmentAtomic atomically hands back a taken-over branch/segment to automated control,
// bumps ControlVersion, and updates any bound ManagedTask in the same transaction so the parent
// sees the latest requirements & task version before resuming (V2-61).
// For demoted background segments, release updates only the SegmentNode without touching
// the foreground branch head.
func (s *Store) ReleaseSegmentAtomic(
	idOrRef string,
	expectedVersion int64,
	restoredController string,
	taskNote string,
	releasedBy string,
) (model.BranchRefState, model.SegmentNode, *model.ManagedTask, error) {
	restoredController = strings.TrimSpace(restoredController)
	if restoredController == "" {
		restoredController = "dot"
	}
	var outBranch model.BranchRefState
	var outNode model.SegmentNode
	var outTask *model.ManagedTask

	err := s.db.Update(func(tx *bbolt.Tx) error {
		node, br, err := resolveSegmentOrRefTx(tx, idOrRef)
		if err != nil {
			return err
		}
		if node.IsTerminal() {
			return ErrSegmentSealed
		}
		onHead := isBranchHead(br, node)
		curVer := effectiveControlVersionForSegment(br, node)
		if expectedVersion <= 0 || curVer != expectedVersion {
			var curObj any = node
			if onHead {
				curObj = br
			}
			return &VersionConflictError{
				Object:          "segment_control",
				TargetID:        node.SegmentID,
				ExpectedVersion: expectedVersion,
				CurrentVersion:  curVer,
				Current:         curObj,
			}
		}
		takenOver, _ := isSegmentTakenOver(br, node)
		if !takenOver {
			return fmt.Errorf("%w: segment %q is not currently taken over", ErrControlConflict, node.SegmentID)
		}

		now := time.Now().UTC()
		nextVer := curVer + 1
		node.ControlVersion = nextVer
		node.Controller = restoredController
		node.TakenOver = false
		node.TakenOverBy = ""
		if node.ModelAuthGrant != nil {
			node.ModelAuthGrant.Revoked = true
		}
		node.UpdatedAt = now

		if err := putJSON(tx.Bucket(bucketSegments), []byte(node.SegmentID), node); err != nil {
			return err
		}
		if onHead {
			br.ControlVersion = nextVer
			br.Controller = restoredController
			br.TakenOver = false
			br.TakenOverBy = ""
			br.ParentPaused = false
			br.UpdatedAt = now
			if err := putJSON(tx.Bucket(bucketBranches), []byte(br.Ref), br); err != nil {
				return err
			}
		}

		taskID := strings.TrimSpace(node.TaskID)
		if taskID == "" && onHead {
			taskID = strings.TrimSpace(br.TaskID)
		}
		if taskID != "" {
			bt := tx.Bucket(bucketTasks)
			if t, ok, tErr := getJSON[model.ManagedTask](bt, []byte(taskID)); tErr == nil && ok {
				if note := strings.TrimSpace(taskNote); note != "" {
					t.ProgressNote = note
				}
				if strings.TrimSpace(releasedBy) != "" {
					t.UpdatedBy = strings.TrimSpace(releasedBy)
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

		outBranch = br
		outNode = node
		return nil
	})
	return outBranch, outNode, outTask, err
}

// SetSegmentStatusAtomic transitions a segment between active, paused, or cancelled
// with optimistic ControlVersion verification (V2-60, V2-61).
// Never mutates the foreground branch head's takeover/version when operating on a demoted background segment.
func (s *Store) SetSegmentStatusAtomic(
	idOrRef string,
	expectedVersion *int64,
	nextStatus model.SegmentStatus,
	reason string,
	callerIsMaster bool,
) (model.BranchRefState, model.SegmentNode, error) {
	var outBranch model.BranchRefState
	var outNode model.SegmentNode

	err := s.db.Update(func(tx *bbolt.Tx) error {
		node, br, err := resolveSegmentOrRefTx(tx, idOrRef)
		if err != nil {
			return err
		}
		if node.IsTerminal() {
			return ErrSegmentSealed
		}
		onHead := isBranchHead(br, node)
		curVer := effectiveControlVersionForSegment(br, node)
		takenOver, takenBy := isSegmentTakenOver(br, node)
		if takenOver && !callerIsMaster {
			return fmt.Errorf("%w: segment %q is taken over by %s (control v%d)", ErrTakeoverActive, node.SegmentID, takenBy, curVer)
		}
		if expectedVersion != nil && curVer != *expectedVersion {
			nodeCopy := node
			return &VersionConflictError{
				Object:          "segment_control",
				TargetID:        node.SegmentID,
				ExpectedVersion: *expectedVersion,
				CurrentVersion:  curVer,
				Current:         nodeCopy,
			}
		}

		now := time.Now().UTC()
		branchDirty := false
		switch nextStatus {
		case model.SegmentStatusPaused:
			if node.Status != model.SegmentStatusActive {
				return fmt.Errorf("%w: cannot pause segment in status %q", ErrControlConflict, node.Status)
			}
			node.PauseReason = strings.TrimSpace(reason)
		case model.SegmentStatusActive:
			if node.Status != model.SegmentStatusPaused {
				return fmt.Errorf("%w: cannot resume segment in status %q", ErrControlConflict, node.Status)
			}
			node.PauseReason = ""
		case model.SegmentStatusCancelled:
			node.CancelReason = strings.TrimSpace(reason)
			node.WriteLeaseHeld = false
			node.TakenOver = false
			node.TakenOverBy = ""
			if onHead {
				br.TakenOver = false
				br.TakenOverBy = ""
				br.ParentPaused = false
				branchDirty = true
			} else if idx := slices.Index(br.BackgroundSegments, node.SegmentID); idx >= 0 {
				br.BackgroundSegments = slices.Delete(br.BackgroundSegments, idx, idx+1)
				br.UpdatedAt = now
				branchDirty = true
			}
		default:
			return fmt.Errorf("storage: unsupported status transition %q", nextStatus)
		}

		nextVer := curVer + 1
		node.Status = nextStatus
		node.ControlVersion = nextVer
		node.UpdatedAt = now
		if onHead {
			br.ControlVersion = nextVer
			br.UpdatedAt = now
			branchDirty = true
		}

		if err := putJSON(tx.Bucket(bucketSegments), []byte(node.SegmentID), node); err != nil {
			return err
		}
		if branchDirty && br.Ref != "" {
			if err := putJSON(tx.Bucket(bucketBranches), []byte(br.Ref), br); err != nil {
				return err
			}
		}
		outBranch = br
		outNode = node
		return nil
	})
	return outBranch, outNode, err
}

// EnqueueSegmentSteerAtomic durably records a soft or --interrupt steer instruction
// on a running background segment while enforcing takeover mutual exclusion and version
// checks. Never pulls the background segment back to foreground (D164, V2-61).
func (s *Store) EnqueueSegmentSteerAtomic(
	targetIDOrRef string,
	entry model.SteerEntry,
	expectedVersion *int64,
	callerIsMaster bool,
) (model.SegmentNode, model.SteerEntry, error) {
	var outNode model.SegmentNode
	var outEntry model.SteerEntry

	err := s.db.Update(func(tx *bbolt.Tx) error {
		node, br, err := resolveSegmentOrRefTx(tx, targetIDOrRef)
		if err != nil {
			return err
		}
		if node.Role == model.SegmentRoleDream || br.ReadOnly {
			return ErrDreamReadOnly
		}
		if node.IsTerminal() {
			return ErrSegmentSealed
		}
		if node.Status == model.SegmentStatusPaused {
			return fmt.Errorf("%w: cannot steer paused segment %q", ErrControlConflict, node.SegmentID)
		}
		curVer := effectiveControlVersionForSegment(br, node)
		takenOver, takenBy := isSegmentTakenOver(br, node)
		// Critical V2-61 invariant: active master takeover blocks non-master steering (soft or interrupt).
		if takenOver && !callerIsMaster {
			return fmt.Errorf("%w: segment %q is taken over by %s (control v%d)", ErrTakeoverActive, node.SegmentID, takenBy, curVer)
		}
		if expectedVersion != nil && curVer != *expectedVersion {
			nodeCopy := node
			return &VersionConflictError{
				Object:          "segment_control",
				TargetID:        node.SegmentID,
				ExpectedVersion: *expectedVersion,
				CurrentVersion:  curVer,
				Current:         nodeCopy,
			}
		}

		seq, err := nextCounter(tx, keySeqSteer)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		entry.ID = fmt.Sprintf("steer-%04d", seq)
		entry.TargetSegmentID = node.SegmentID
		if entry.Mode == "" {
			entry.Mode = model.SteerModeSoft
		}
		entry.Status = model.SteerStatusPending
		entry.ExpectedVersion = curVer
		entry.CreatedAt = now

		node.SteerQueue = append(node.SteerQueue, entry)
		node.PendingSteers++
		for _, eff := range entry.PendingEffects {
			eff = strings.TrimSpace(eff)
			if eff != "" && !slices.Contains(node.PendingEffects, eff) {
				node.PendingEffects = append(node.PendingEffects, eff)
			}
		}
		node.UpdatedAt = now

		if err := putJSON(tx.Bucket(bucketSegments), []byte(node.SegmentID), node); err != nil {
			return err
		}
		outNode = node
		outEntry = entry
		return nil
	})
	return outNode, outEntry, err
}

// ConsumeSegmentSteersAtomic marks all pending steering entries on segID as consumed
// at a turn/tool safe boundary so the segment may subsequently seal (D164, V2-61).
func (s *Store) ConsumeSegmentSteersAtomic(segID string) (model.SegmentNode, []model.SteerEntry, error) {
	return s.ConsumeSegmentSteerIDsAtomic(segID, nil)
}

// ConsumeSegmentSteerIDsAtomic marks either all pending steers (when steerIDs == nil)
// or strictly the listed steerIDs (injected before a prompt turn) as consumed, recomputing
// PendingSteers from any remaining pending entries so mid-turn steers keep the seal fence active (D164).
func (s *Store) ConsumeSegmentSteerIDsAtomic(segID string, steerIDs []string) (model.SegmentNode, []model.SteerEntry, error) {
	segID = strings.TrimSpace(segID)
	var outNode model.SegmentNode
	var consumed []model.SteerEntry

	var allow map[string]bool
	if steerIDs != nil {
		allow = make(map[string]bool, len(steerIDs))
		for _, id := range steerIDs {
			if s := strings.TrimSpace(id); s != "" {
				allow[s] = true
			}
		}
	}

	err := s.db.Update(func(tx *bbolt.Tx) error {
		bs := tx.Bucket(bucketSegments)
		node, ok, err := getJSON[model.SegmentNode](bs, []byte(segID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if node.IsTerminal() {
			return ErrSegmentSealed
		}
		now := time.Now().UTC()
		remaining := 0
		for i := range node.SteerQueue {
			if node.SteerQueue[i].Status != model.SteerStatusPending {
				continue
			}
			if allow == nil || allow[node.SteerQueue[i].ID] {
				node.SteerQueue[i].Status = model.SteerStatusConsumed
				node.SteerQueue[i].ConsumedAt = now
				consumed = append(consumed, node.SteerQueue[i])
			} else {
				remaining++
			}
		}
		node.PendingSteers = remaining
		node.UpdatedAt = now
		if err := putJSON(bs, []byte(node.SegmentID), node); err != nil {
			return err
		}
		outNode = node
		return nil
	})
	return outNode, consumed, err
}

// SetSegmentACPSessionAtomic updates ONLY ACPSessionID on a live (non-terminal) SegmentNode
// inside a single bbolt transaction so concurrent takeover/steer/pause/seal mutations are never clobbered.
func (s *Store) SetSegmentACPSessionAtomic(segID, acpSessionID string) (model.SegmentNode, error) {
	segID = strings.TrimSpace(segID)
	var out model.SegmentNode
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bs := tx.Bucket(bucketSegments)
		node, ok, err := getJSON[model.SegmentNode](bs, []byte(segID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if node.IsTerminal() {
			return ErrSegmentSealed
		}
		node.ACPSessionID = strings.TrimSpace(acpSessionID)
		node.UpdatedAt = time.Now().UTC()
		if err := putJSON(bs, []byte(node.SegmentID), node); err != nil {
			return err
		}
		out = node
		return nil
	})
	return out, err
}

// SegmentModelStatePatch carries only the requested/actual model verification and
// waiting fields to update atomically on a non-terminal SegmentNode (V2-59).
type SegmentModelStatePatch struct {
	RequestedHarness        model.HarnessKind
	RequestedModel          string
	RequestedEffort         string
	ActualHarness           model.HarnessKind
	ActualModel             string
	ActualEffort            string
	ModelVerificationStatus string
	ModelVerificationReason string
	WaitingReason           string
	SetRequested            bool
	SetActual               bool
	RevokeModelAuthGrant    bool
}

// UpdateSegmentModelStateAtomic reloads the latest SegmentNode inside a single bbolt
// write transaction, skips terminal (sealed/cancelled) nodes, and patches only model
// verification / waiting metadata so concurrent Takeover, SteerQueue, ControlVersion,
// or Seal transitions are never overwritten.
func (s *Store) UpdateSegmentModelStateAtomic(segID string, patch SegmentModelStatePatch) (model.SegmentNode, error) {
	segID = strings.TrimSpace(segID)
	var out model.SegmentNode
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bs := tx.Bucket(bucketSegments)
		node, ok, err := getJSON[model.SegmentNode](bs, []byte(segID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if node.IsTerminal() {
			return ErrSegmentSealed
		}
		if patch.SetRequested {
			node.RequestedHarness = patch.RequestedHarness
			node.RequestedModel = patch.RequestedModel
			node.RequestedEffort = patch.RequestedEffort
		}
		if patch.SetActual {
			node.ActualHarness = patch.ActualHarness
			node.ActualModel = patch.ActualModel
			node.ActualEffort = patch.ActualEffort
		}
		node.ModelVerificationStatus = patch.ModelVerificationStatus
		node.ModelVerificationReason = patch.ModelVerificationReason
		node.WaitingReason = patch.WaitingReason
		if patch.RevokeModelAuthGrant && node.ModelAuthGrant != nil {
			node.ModelAuthGrant.Revoked = true
		}
		node.UpdatedAt = time.Now().UTC()
		if err := putJSON(bs, []byte(node.SegmentID), node); err != nil {
			return err
		}
		out = node
		return nil
	})
	return out, err
}

// SealSegmentAtomic transitions a segment to permanently sealed read-only status with its
// handoff block, rejecting premature sealing while PendingSteers > 0 unless force=true (D160, D164, V2-61).
// Never clobbers the foreground branch head's takeover/control version when sealing a background segment.
func (s *Store) SealSegmentAtomic(
	segID string,
	expectedVersion *int64,
	handoff model.SegmentHandoff,
	force bool,
	callerIsMaster ...bool,
) (model.SegmentNode, model.BranchRefState, error) {
	isMaster := true
	if len(callerIsMaster) > 0 {
		isMaster = callerIsMaster[0]
	}
	var outNode model.SegmentNode
	var outBranch model.BranchRefState

	err := s.db.Update(func(tx *bbolt.Tx) error {
		node, br, err := resolveSegmentOrRefTx(tx, segID)
		if err != nil {
			return err
		}
		if node.IsTerminal() {
			return ErrSegmentSealed
		}
		onHead := isBranchHead(br, node)
		curVer := effectiveControlVersionForSegment(br, node)
		takenOver, takenBy := isSegmentTakenOver(br, node)
		if takenOver && !isMaster {
			return fmt.Errorf("%w: segment %q is taken over by %s (control v%d)", ErrTakeoverActive, node.SegmentID, takenBy, curVer)
		}
		if expectedVersion != nil && curVer != *expectedVersion {
			nodeCopy := node
			return &VersionConflictError{
				Object:          "segment_control",
				TargetID:        node.SegmentID,
				ExpectedVersion: *expectedVersion,
				CurrentVersion:  curVer,
				Current:         nodeCopy,
			}
		}
		// Critical D164/V2-61 seal fence: do not seal while pending steers remain unconsumed.
		if !force && node.PendingSteers > 0 {
			return fmt.Errorf("%w: segment %q still has %d pending steer(s) to consume before sealing", ErrPendingSteers, node.SegmentID, node.PendingSteers)
		}

		now := time.Now().UTC()
		handoff.SegmentID = node.SegmentID
		if strings.TrimSpace(handoff.Source) == "" {
			handoff.Source = "core-checkpoint"
		}
		if handoff.CreatedAt.IsZero() {
			handoff.CreatedAt = now
		}

		nextVer := curVer + 1
		node.Status = model.SegmentStatusSealed
		node.SealedAt = now
		node.Handoff = &handoff
		node.ControlVersion = nextVer
		node.TakenOver = false
		node.TakenOverBy = ""
		node.WriteLeaseHeld = false
		node.UpdatedAt = now

		if err := putJSON(tx.Bucket(bucketSegments), []byte(node.SegmentID), node); err != nil {
			return err
		}
		if onHead && br.Ref != "" {
			br.ControlVersion = nextVer
			br.TakenOver = false
			br.TakenOverBy = ""
			br.ParentPaused = false
			br.UpdatedAt = now
			if err := putJSON(tx.Bucket(bucketBranches), []byte(br.Ref), br); err != nil {
				return err
			}
		}
		outNode = node
		outBranch = br
		return nil
	})
	return outNode, outBranch, err
}

// RecordSegmentMergeAtomic records a D161/D164 merge of a sealed source segment into
// the dynamically resolved latest head segment of targetRef (default "main").
// Enforces source/target takeover checks, non-self-merge, sealed source, and expected target version.
func (s *Store) RecordSegmentMergeAtomic(
	sourceSegID string,
	targetRef string,
	expectedTargetVersion *int64,
	callerIsMaster bool,
	mergeMsgID string,
) (source model.SegmentNode, target model.SegmentNode, br model.BranchRefState, err error) {
	targetRef = model.NormalizeBranchRef(targetRef)
	if targetRef == "dream" {
		return model.SegmentNode{}, model.SegmentNode{}, model.BranchRefState{}, ErrDreamReadOnly
	}
	err = s.db.Update(func(tx *bbolt.Tx) error {
		bs := tx.Bucket(bucketSegments)
		bb := tx.Bucket(bucketBranches)

		srcNode, srcBr, rErr := resolveSegmentOrRefTx(tx, sourceSegID)
		if rErr != nil {
			return rErr
		}
		srcTakenOver, _ := isSegmentTakenOver(srcBr, srcNode)
		if srcTakenOver || (isBranchHead(srcBr, srcNode) && srcBr.ParentPaused) {
			return ErrTakeoverActive
		}
		if srcNode.Status != model.SegmentStatusSealed {
			return fmt.Errorf("%w: segment %q has status %q", ErrSegmentNotSealed, srcNode.SegmentID, srcNode.Status)
		}
		if strings.TrimSpace(srcNode.MergedInto) != "" {
			return fmt.Errorf("%w: segment %q was already merged into %q", ErrControlConflict, srcNode.SegmentID, srcNode.MergedInto)
		}

		dstNode, dstBr, dErr := resolveSegmentOrRefTx(tx, targetRef)
		if dErr != nil {
			return dErr
		}
		if srcNode.SegmentID == dstNode.SegmentID {
			return fmt.Errorf("%w: cannot merge segment %q into itself", ErrControlConflict, srcNode.SegmentID)
		}
		if dstNode.IsTerminal() {
			return ErrSegmentSealed
		}
		dstTakenOver, _ := isSegmentTakenOver(dstBr, dstNode)
		if dstTakenOver && !callerIsMaster {
			return ErrTakeoverActive
		}
		curDstVer := effectiveControlVersionForSegment(dstBr, dstNode)
		if expectedTargetVersion != nil && curDstVer != *expectedTargetVersion {
			brCopy := dstBr
			return &VersionConflictError{
				Object:          "segment_control",
				TargetID:        dstNode.SegmentID,
				ExpectedVersion: *expectedTargetVersion,
				CurrentVersion:  curDstVer,
				Current:         brCopy,
			}
		}

		now := time.Now().UTC()
		if !slices.Contains(dstNode.MergedSegments, srcNode.SegmentID) {
			dstNode.MergedSegments = append(dstNode.MergedSegments, srcNode.SegmentID)
		}
		dstNode.UpdatedAt = now

		if strings.TrimSpace(mergeMsgID) != "" {
			srcNode.MergedInto = strings.TrimSpace(mergeMsgID)
		} else {
			srcNode.MergedInto = dstNode.SegmentID
		}
		srcNode.UpdatedAt = now

		// Remove merged source from target branch's background list if present.
		if idx := slices.Index(dstBr.BackgroundSegments, srcNode.SegmentID); idx >= 0 {
			dstBr.BackgroundSegments = slices.Delete(dstBr.BackgroundSegments, idx, idx+1)
			dstBr.UpdatedAt = now
		}

		if err := putJSON(bs, []byte(srcNode.SegmentID), srcNode); err != nil {
			return err
		}
		if err := putJSON(bs, []byte(dstNode.SegmentID), dstNode); err != nil {
			return err
		}
		if err := putJSON(bb, []byte(dstBr.Ref), dstBr); err != nil {
			return err
		}

		source = srcNode
		target = dstNode
		br = dstBr
		return nil
	})
	return source, target, br, err
}

// UpdateSegmentMergedInto updates a merged segment's MergedInto pointer to the exact merge message ID.
func (s *Store) UpdateSegmentMergedInto(sourceSegID, mergeMsgID string) (model.SegmentNode, error) {
	var out model.SegmentNode
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bs := tx.Bucket(bucketSegments)
		node, ok, err := getJSON[model.SegmentNode](bs, []byte(strings.TrimSpace(sourceSegID)))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		node.MergedInto = strings.TrimSpace(mergeMsgID)
		node.UpdatedAt = time.Now().UTC()
		if err := putJSON(bs, []byte(node.SegmentID), node); err != nil {
			return err
		}
		out = node
		return nil
	})
	return out, err
}

// SetSegmentMarkdownPathAtomic updates only MarkdownPath on an existing SegmentNode
// inside a single bbolt write transaction so concurrent SteerQueue, Takeover, or
// TurnCount mutations are never clobbered.
func (s *Store) SetSegmentMarkdownPathAtomic(segID, path string) (model.SegmentNode, error) {
	segID = strings.TrimSpace(segID)
	path = strings.TrimSpace(path)
	var out model.SegmentNode
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bs := tx.Bucket(bucketSegments)
		node, ok, err := getJSON[model.SegmentNode](bs, []byte(segID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		node.MarkdownPath = path
		if err := putJSON(bs, []byte(segID), node); err != nil {
			return err
		}
		out = node
		return nil
	})
	return out, err
}

// SyncMainRotationToSegmentGraph seals prevSegID (if non-empty and different from newSegID),
// creates or updates newSegID in bucketSegments linked to prevSegID, and advances
// bucketBranches["main"].HeadSegmentID in a single bbolt write transaction.
func (s *Store) SyncMainRotationToSegmentGraph(
	prevSegID string,
	newSegID string,
	newSessionID string,
	harness model.HarnessKind,
	modelName string,
	workspaceDir string,
	handoffSummary string,
	now time.Time,
) (model.SegmentNode, *model.SegmentNode, error) {
	prevSegID = strings.TrimSpace(prevSegID)
	newSegID = strings.TrimSpace(newSegID)
	now = now.UTC()
	var newNode model.SegmentNode
	var sealedPrev *model.SegmentNode

	err := s.db.Update(func(tx *bbolt.Tx) error {
		bb := tx.Bucket(bucketBranches)
		bs := tx.Bucket(bucketSegments)

		br, hasMain, err := getJSON[model.BranchRefState](bb, []byte("main"))
		if err != nil {
			return err
		}
		if !hasMain {
			br = model.BranchRefState{
				Ref:            "main",
				FullRef:        model.FullBranchRef("main"),
				Role:           model.SegmentRoleMain,
				RefVersion:     1,
				ControlVersion: 1,
				Controller:     "dot",
				UpdatedAt:      now,
			}
		}
		if prevSegID == "" && strings.TrimSpace(br.HeadSegmentID) != "" && strings.TrimSpace(br.HeadSegmentID) != newSegID {
			prevSegID = strings.TrimSpace(br.HeadSegmentID)
		}

		if prevSegID != "" && prevSegID != newSegID {
			if oldNode, okOld, oErr := getJSON[model.SegmentNode](bs, []byte(prevSegID)); oErr == nil && okOld && !oldNode.IsTerminal() {
				sum := strings.TrimSpace(handoffSummary)
				if sum == "" {
					sum = fmt.Sprintf("Main segment %s rotated to %s.", prevSegID, newSegID)
				}
				hf := model.SegmentHandoff{
					SegmentID: prevSegID,
					Source:    "core-checkpoint",
					Summary:   sum,
					CreatedAt: now,
				}
				oldNode.Status = model.SegmentStatusSealed
				oldNode.SealedAt = now
				oldNode.Handoff = &hf
				oldNode.WriteLeaseHeld = false
				oldNode.UpdatedAt = now
				if err := putJSON(bs, []byte(prevSegID), oldNode); err != nil {
					return err
				}
				cp := oldNode
				sealedPrev = &cp
			}
		}

		existing, hasNew, nErr := getJSON[model.SegmentNode](bs, []byte(newSegID))
		if nErr != nil {
			return nErr
		}
		if hasNew {
			existing.ACPSessionID = newSessionID
			existing.Harness = harness
			existing.Model = strings.TrimSpace(modelName)
			existing.WorkspaceDir = strings.TrimSpace(workspaceDir)
			existing.UpdatedAt = now
			newNode = existing
		} else {
			trigger := model.ForkTriggerRoot
			parentID := ""
			if prevSegID != "" && prevSegID != newSegID {
				trigger = model.ForkTriggerRotate
				parentID = prevSegID
			}
			newNode = model.SegmentNode{
				SegmentID:       newSegID,
				Ref:             "main",
				FullRef:         model.FullBranchRef("main"),
				Role:            model.SegmentRoleMain,
				Status:          model.SegmentStatusActive,
				ForkTrigger:     trigger,
				ParentSegmentID: parentID,
				Harness:         harness,
				Model:           strings.TrimSpace(modelName),
				ACPSessionID:    newSessionID,
				WorkspaceDir:    strings.TrimSpace(workspaceDir),
				Controller:      br.Controller,
				ControlVersion:  br.EffectiveControlVersion(),
				Scope:           model.DefaultSegmentScope(model.SegmentRoleMain, "", ""),
				CreatedAt:       now,
				UpdatedAt:       now,
			}
		}
		if err := putJSON(bs, []byte(newSegID), newNode); err != nil {
			return err
		}

		if br.HeadSegmentID != newSegID {
			br.HeadSegmentID = newSegID
			br.RefVersion++
		}
		br.UpdatedAt = now
		return putJSON(bb, []byte("main"), br)
	})
	return newNode, sealedPrev, err
}

// TransitionWorktreeLeasesNeedsVerificationForSegment marks any active worktree write lease
// held by segmentID (and its bound ManagedTask) as needs_verification when an in-flight
// construction turn is forcibly interrupted during cancel or force-seal.
func (s *Store) TransitionWorktreeLeasesNeedsVerificationForSegment(segmentID, reason string) error {
	segID := strings.TrimSpace(segmentID)
	if segID == "" {
		return nil
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "segment_interrupted_during_construction"
	}
	return s.db.Update(func(tx *bbolt.Tx) error {
		bw := tx.Bucket(bucketWorkspaces)
		bt := tx.Bucket(bucketTasks)
		if bw == nil {
			return nil
		}
		now := time.Now().UTC()
		var toUpdate []model.Workspace
		if err := bw.ForEach(func(_, v []byte) error {
			var ws model.Workspace
			if uErr := json.Unmarshal(v, &ws); uErr != nil {
				return uErr
			}
			if ws.WriteLease != nil &&
				ws.WriteLease.Status == model.WorktreeLeaseActive &&
				ws.WriteLease.SegmentID == segID {
				ws.WriteLease.Status = model.WorktreeLeaseNeedsVerification
				ws.WriteLease.Reason = reason
				ws.WriteLease.UpdatedAt = now
				ws.Version++
				ws.UpdatedAt = now
				toUpdate = append(toUpdate, ws)
			}
			return nil
		}); err != nil {
			return err
		}
		for _, ws := range toUpdate {
			if err := putJSON(bw, []byte(ws.ID), ws); err != nil {
				return err
			}
			if bt != nil && ws.WriteLease != nil && strings.TrimSpace(ws.WriteLease.TaskID) != "" {
				taskID := strings.TrimSpace(ws.WriteLease.TaskID)
				if t, ok, tErr := getJSON[model.ManagedTask](bt, []byte(taskID)); tErr == nil && ok {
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
				}
			}
		}
		return nil
	})
}

// ReleaseWorktreeLeasesForSegment releases every active (non-unverified) worktree write lease
// currently held by segmentID across all workspaces when that segment seals or cancels (D164).
func (s *Store) ReleaseWorktreeLeasesForSegment(segmentID, reason string) error {
	segID := strings.TrimSpace(segmentID)
	if segID == "" {
		return nil
	}
	return s.db.Update(func(tx *bbolt.Tx) error {
		bw := tx.Bucket(bucketWorkspaces)
		if bw == nil {
			return nil
		}
		now := time.Now().UTC()
		var toUpdate []model.Workspace
		if err := bw.ForEach(func(_, v []byte) error {
			var ws model.Workspace
			if uErr := json.Unmarshal(v, &ws); uErr != nil {
				return uErr
			}
			if ws.WriteLease != nil &&
				ws.WriteLease.Status == model.WorktreeLeaseActive &&
				ws.WriteLease.SegmentID == segID {
				ws.WriteLease.Status = model.WorktreeLeaseReleased
				ws.WriteLease.Background = false
				ws.WriteLease.Reason = strings.TrimSpace(reason)
				ws.WriteLease.UpdatedAt = now
				ws.Version++
				ws.UpdatedAt = now
				toUpdate = append(toUpdate, ws)
			}
			return nil
		}); err != nil {
			return err
		}
		for _, ws := range toUpdate {
			if err := putJSON(bw, []byte(ws.ID), ws); err != nil {
				return err
			}
		}
		return nil
	})
}

// RecordSegmentMessageMetaAtomic updates LastMessageID, TurnCount, EstimatedTokens,
// and optional SteerMessageID after appending a message to a segment's Markdown file.
func (s *Store) RecordSegmentMessageMetaAtomic(segID, msgID string, incrementTurn bool, tokens int, steerID string) (model.SegmentNode, error) {
	var out model.SegmentNode
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bs := tx.Bucket(bucketSegments)
		node, ok, err := getJSON[model.SegmentNode](bs, []byte(segID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if strings.TrimSpace(msgID) != "" {
			node.LastMessageID = strings.TrimSpace(msgID)
		}
		if incrementTurn {
			node.TurnCount++
		}
		if tokens > 0 {
			node.EstimatedTokens += tokens
		}
		if steerID != "" {
			for i := range node.SteerQueue {
				if node.SteerQueue[i].ID == steerID {
					node.SteerQueue[i].MessageID = msgID
					break
				}
			}
		}
		node.UpdatedAt = time.Now().UTC()
		if err := putJSON(bs, []byte(node.SegmentID), node); err != nil {
			return err
		}
		out = node
		return nil
	})
	return out, err
}

// MainReachableSealedSegments walks the Segment DAG backward from refs/heads/main
// along parent_segment_id and merged_segments, returning only sealed segments reachable
// from main (excluding active segments and unmerged/abandoned task forks) (D162, V2-60).
func (s *Store) MainReachableSealedSegments() ([]model.SegmentNode, error) {
	var out []model.SegmentNode
	err := s.db.View(func(tx *bbolt.Tx) error {
		bb := tx.Bucket(bucketBranches)
		bs := tx.Bucket(bucketSegments)
		mainBr, ok, err := getJSON[model.BranchRefState](bb, []byte("main"))
		if err != nil || !ok || strings.TrimSpace(mainBr.HeadSegmentID) == "" {
			return err
		}

		visited := make(map[string]bool)
		queue := []string{mainBr.HeadSegmentID}
		for len(queue) > 0 {
			curID := queue[0]
			queue = queue[1:]
			if curID == "" || visited[curID] {
				continue
			}
			visited[curID] = true

			node, exists, gErr := getJSON[model.SegmentNode](bs, []byte(curID))
			if gErr != nil || !exists {
				continue
			}
			if node.Status == model.SegmentStatusSealed && node.Role != model.SegmentRoleDream {
				out = append(out, node)
			}
			if node.ParentSegmentID != "" && !visited[node.ParentSegmentID] {
				queue = append(queue, node.ParentSegmentID)
			}
			for _, mID := range node.MergedSegments {
				if mID != "" && !visited[mID] {
					queue = append(queue, mID)
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		return comparePrefixedID(out[i].SegmentID, out[j].SegmentID, "seg-") < 0
	})
	return out, nil
}

// ApplyDreamOpsForSegments atomically verifies baseVersion, applies dream ops, and
// advances DreamState.DreamedSegmentIDs in a SINGLE bbolt transaction so a crash can
// never leave cognitions committed without advancing the segment cursor (D162, V2-60).
func (s *Store) ApplyDreamOpsForSegments(
	baseVersion int64,
	res model.DreamResult,
	segIDs []string,
	lastHistoryMsgID string,
	now time.Time,
) (bool, model.DreamState, error) {
	return s.applyDreamOpsAtomic(baseVersion, res, segIDs, lastHistoryMsgID, now)
}

// RebuildSegmentIndexFromDocs scans all per-segment Markdown files under history/segments/,
// restores missing SegmentNode entries and missing BranchRefState refs in bbolt, and
// advances keySeqSegment past the highest restored seg-NNNN ID so subsequent allocations
// never collide with or overwrite restored segments (D162).
func (s *Store) RebuildSegmentIndexFromDocs(docs *SegmentDocStore) (int, error) {
	if docs == nil {
		return 0, nil
	}
	scanned, err := docs.ScanAllSegmentDocs()
	if err != nil {
		return 0, err
	}
	restored := 0
	err = s.db.Update(func(tx *bbolt.Tx) error {
		bs := tx.Bucket(bucketSegments)
		bb := tx.Bucket(bucketBranches)
		meta := tx.Bucket(bucketMeta)

		var maxSeq uint64
		if raw := meta.Get(keySeqSegment); len(raw) == 8 {
			maxSeq = binary.BigEndian.Uint64(raw)
		}

		byRef := make(map[string][]model.SegmentNode)
		for _, node := range scanned {
			if node.SegmentID == "" {
				continue
			}
			if n, ok := parsePrefixedSeq(node.SegmentID, "seg-"); ok && n > maxSeq {
				maxSeq = n
			}
			if node.Ref != "" {
				normRef := model.NormalizeBranchRef(node.Ref)
				node.Ref = normRef
				node.FullRef = model.FullBranchRef(normRef)
				byRef[normRef] = append(byRef[normRef], node)
			}
			if _, ok, gErr := getJSON[model.SegmentNode](bs, []byte(node.SegmentID)); gErr != nil {
				return gErr
			} else if !ok {
				if err := putJSON(bs, []byte(node.SegmentID), node); err != nil {
					return err
				}
				restored++
			}
		}

		if maxSeq > 0 {
			var buf [8]byte
			binary.BigEndian.PutUint64(buf[:], maxSeq)
			if err := meta.Put(keySeqSegment, buf[:]); err != nil {
				return fmt.Errorf("storage: advance segment counter during rebuild: %w", err)
			}
		}

		for ref, nodes := range byRef {
			if _, ok, gErr := getJSON[model.BranchRefState](bb, []byte(ref)); gErr != nil {
				return gErr
			} else if ok {
				continue
			}
			sort.Slice(nodes, func(i, j int) bool {
				return comparePrefixedID(nodes[i].SegmentID, nodes[j].SegmentID, "seg-") < 0
			})
			head := nodes[len(nodes)-1]
			var bg []string
			for _, n := range nodes {
				if n.SegmentID != head.SegmentID && n.Background && !n.IsTerminal() {
					bg = append(bg, n.SegmentID)
				}
			}
			ctrl := head.Controller
			if ctrl == "" {
				if head.Role == model.SegmentRoleDream {
					ctrl = "core"
				} else {
					ctrl = "dot"
				}
			}
			br := model.BranchRefState{
				Ref:                ref,
				FullRef:            model.FullBranchRef(ref),
				Role:               head.Role,
				HeadSegmentID:      head.SegmentID,
				RefVersion:         1,
				ControlVersion:     head.EffectiveControlVersion(),
				WorkspaceID:        head.WorkspaceID,
				TaskID:             head.TaskID,
				Controller:         ctrl,
				ReadOnly:           head.Role == model.SegmentRoleDream,
				BackgroundSegments: bg,
				UpdatedAt:          head.UpdatedAt,
			}
			if br.UpdatedAt.IsZero() {
				br.UpdatedAt = time.Now().UTC()
			}
			if err := putJSON(bb, []byte(ref), br); err != nil {
				return err
			}
		}
		return nil
	})
	return restored, err
}

func isBranchHead(br model.BranchRefState, node model.SegmentNode) bool {
	return br.Ref != "" && br.HeadSegmentID == node.SegmentID
}

func effectiveControlVersionForSegment(br model.BranchRefState, node model.SegmentNode) int64 {
	if isBranchHead(br, node) {
		return effectivePairVersion(br, node)
	}
	return node.EffectiveControlVersion()
}

func isSegmentTakenOver(br model.BranchRefState, node model.SegmentNode) (bool, string) {
	if isBranchHead(br, node) {
		by := br.TakenOverBy
		if by == "" {
			by = node.TakenOverBy
		}
		return br.TakenOver || node.TakenOver, by
	}
	return node.TakenOver, node.TakenOverBy
}

func effectivePairVersion(br model.BranchRefState, node model.SegmentNode) int64 {
	v := br.EffectiveControlVersion()
	if nv := node.EffectiveControlVersion(); nv > v {
		return nv
	}
	return v
}

// --- D162 Per-Segment Markdown Store ("一段一档、封存只读") ---

var (
	segMsgHeaderRegex     = regexp.MustCompile(`^## \[msg:([A-Za-z0-9._-]+#\d{3,})\] (\S+) (master|fork-brief|steer|dot|merge|system)$`)
	segMsgIDRegex         = regexp.MustCompile(`^([A-Za-z0-9._-]+)#(\d{3,})$`)
	segHandoffHeaderRegex = regexp.MustCompile(`^## \[handoff:([A-Za-z0-9._-]+)\] (\S+) (\S+)$`)
	anchorCommentRegex    = regexp.MustCompile(`^<!-- anchor_master_msg:(.*?) -->$`)
	sourceSegCommentRegex = regexp.MustCompile(`^<!-- source_segment:(.*?) -->$`)
	mergeFromCommentRegex = regexp.MustCompile(`^<!-- merge_from:(.*?) -->$`)
)

// SegmentDocStore manages D162 per-segment Markdown documents under history/segments/YYYY-MM/<segment-id>.md
// with per-segment locks so concurrent main/branch/task/dream segments never interleave or contend (V2-60).
type SegmentDocStore struct {
	rootDir   string
	mu        sync.Mutex
	segLocks  map[string]*sync.Mutex
	pathBySeg map[string]string
	seqBySeg  map[string]int
	nowFunc   func() time.Time
}

// NewSegmentDocStore initializes a SegmentDocStore rooted at segmentsDir.
func NewSegmentDocStore(segmentsDir string) (*SegmentDocStore, error) {
	if strings.TrimSpace(segmentsDir) == "" {
		return nil, errors.New("storage: segmentsDir is required")
	}
	clean := filepath.Clean(segmentsDir)
	if err := os.MkdirAll(clean, 0o755); err != nil {
		return nil, fmt.Errorf("storage: create segments dir %q: %w", clean, err)
	}
	return &SegmentDocStore{
		rootDir:   clean,
		segLocks:  make(map[string]*sync.Mutex),
		pathBySeg: make(map[string]string),
		seqBySeg:  make(map[string]int),
		nowFunc:   time.Now,
	}, nil
}

func (d *SegmentDocStore) lockFor(segID string) *sync.Mutex {
	d.mu.Lock()
	defer d.mu.Unlock()
	m, ok := d.segLocks[segID]
	if !ok {
		m = &sync.Mutex{}
		d.segLocks[segID] = m
	}
	return m
}

func (d *SegmentDocStore) resolvePath(segID string, createdAt time.Time) string {
	d.mu.Lock()
	if p, ok := d.pathBySeg[segID]; ok && p != "" {
		d.mu.Unlock()
		return p
	}
	d.mu.Unlock()

	if existing := d.findExistingSegmentFile(segID); existing != "" {
		d.mu.Lock()
		d.pathBySeg[segID] = existing
		d.mu.Unlock()
		return existing
	}

	ts := createdAt.UTC()
	if ts.IsZero() {
		ts = d.nowFunc().UTC()
	}
	monthDir := ts.Format("2006-01")
	p := filepath.Join(d.rootDir, monthDir, segID+".md")
	d.mu.Lock()
	d.pathBySeg[segID] = p
	d.mu.Unlock()
	return p
}

func (d *SegmentDocStore) findExistingSegmentFile(segID string) string {
	target := segID + ".md"
	var found string
	_ = filepath.WalkDir(d.rootDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry == nil || entry.IsDir() {
			return nil
		}
		if entry.Name() == target {
			found = path
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// EnsureSegmentFile creates history/segments/YYYY-MM/<segment-id>.md with YAML frontmatter if absent.
func (d *SegmentDocStore) EnsureSegmentFile(node model.SegmentNode) (string, error) {
	segID := strings.TrimSpace(node.SegmentID)
	if segID == "" {
		return "", errors.New("storage: segment_id is required")
	}
	segLock := d.lockFor(segID)
	segLock.Lock()
	defer segLock.Unlock()

	path := d.resolvePath(segID, node.CreatedAt)
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("storage: mkdir segment dir: %w", err)
	}
	header := formatSegmentFrontmatter(node)
	if err := os.WriteFile(path, []byte(header+"\n"), 0o644); err != nil {
		return "", fmt.Errorf("storage: write segment file %q: %w", path, err)
	}
	return path, nil
}

// AppendSegmentMessage appends one typed message (<segment-id>#NNN) to the segment's
// dedicated Markdown file. Rejects writes to sealed segments with ErrSegmentSealed (D162).
func (d *SegmentDocStore) AppendSegmentMessage(node model.SegmentNode, msg model.HistoryMessage) (model.HistoryMessage, error) {
	segID := strings.TrimSpace(node.SegmentID)
	if segID == "" {
		return model.HistoryMessage{}, errors.New("storage: segment_id is required")
	}
	switch msg.Speaker {
	case model.SpeakerMaster, model.SpeakerForkBrief, model.SpeakerSteer,
		model.SpeakerDot, model.SpeakerMerge, model.SpeakerSystem:
	default:
		return model.HistoryMessage{}, fmt.Errorf("storage: invalid segment speaker %q", msg.Speaker)
	}
	if node.Status == model.SegmentStatusSealed {
		return model.HistoryMessage{}, ErrSegmentSealed
	}

	segLock := d.lockFor(segID)
	segLock.Lock()
	defer segLock.Unlock()

	path := d.resolvePath(segID, node.CreatedAt)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return model.HistoryMessage{}, fmt.Errorf("storage: mkdir segment dir: %w", err)
		}
		if err := os.WriteFile(path, []byte(formatSegmentFrontmatter(node)+"\n"), 0o644); err != nil {
			return model.HistoryMessage{}, fmt.Errorf("storage: create segment file %q: %w", path, err)
		}
	}

	// Verify file on disk is not already sealed read-only.
	raw, err := os.ReadFile(path)
	if err != nil {
		return model.HistoryMessage{}, fmt.Errorf("storage: read segment file %q: %w", path, err)
	}
	parsedNode, existingMsgs, _, pErr := parseSegmentMarkdown(string(raw))
	if pErr == nil && parsedNode.Status == model.SegmentStatusSealed {
		return model.HistoryMessage{}, ErrSegmentSealed
	}

	d.mu.Lock()
	curSeq := d.seqBySeg[segID]
	d.mu.Unlock()
	for _, em := range existingMsgs {
		if _, seq, ok := parseSegMsgID(em.ID); ok && seq > curSeq {
			curSeq = seq
		}
	}
	nextSeq := curSeq + 1
	msgID := fmt.Sprintf("%s#%03d", segID, nextSeq)
	now := d.nowFunc().UTC().Truncate(time.Second)

	normText := normalizeNewlines(msg.Text)
	if !msg.OwnerSpan.ValidFor(normText) {
		return model.HistoryMessage{}, ErrInvalidSourceMessage
	}
	escapedBody := escapeSegmentBodyHeaders(normText)
	cleanAnchor := sanitizeCommentValue(msg.AnchorMasterMsgID)
	cleanSourceSeg := sanitizeCommentValue(msg.SourceSegmentID)
	cleanMergeFrom := sanitizeCommentValue(msg.MergeFromSegmentID)
	cleanSum := sanitizeCommentValue(msg.ResultSummary)

	var b strings.Builder
	b.WriteString(fmt.Sprintf("## [msg:%s] %s %s\n", msgID, now.Format(time.RFC3339), msg.Speaker))
	if msg.OwnerSpan != nil {
		b.WriteString(fmt.Sprintf("<!-- owner_span:%d:%d -->\n", msg.OwnerSpan.Start, msg.OwnerSpan.End))
	}
	if cleanAnchor != "" {
		b.WriteString(fmt.Sprintf("<!-- anchor_master_msg:%s -->\n", cleanAnchor))
	}
	if cleanSourceSeg != "" {
		b.WriteString(fmt.Sprintf("<!-- source_segment:%s -->\n", cleanSourceSeg))
	}
	if cleanMergeFrom != "" {
		b.WriteString(fmt.Sprintf("<!-- merge_from:%s -->\n", cleanMergeFrom))
	}
	if cleanSum != "" {
		b.WriteString(fmt.Sprintf("<!-- summary:%s -->\n", cleanSum))
	}
	b.WriteString(escapedBody)
	b.WriteString("\n\n")

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return model.HistoryMessage{}, fmt.Errorf("storage: open segment file %q: %w", path, err)
	}
	_, writeErr := f.WriteString(b.String())
	closeErr := f.Close()
	if writeErr != nil {
		return model.HistoryMessage{}, fmt.Errorf("storage: append segment file %q: %w", path, writeErr)
	}
	if closeErr != nil {
		return model.HistoryMessage{}, fmt.Errorf("storage: close segment file %q: %w", path, closeErr)
	}

	d.mu.Lock()
	d.seqBySeg[segID] = nextSeq
	d.mu.Unlock()

	return model.HistoryMessage{
		ID:                 msgID,
		Timestamp:          now,
		Speaker:            msg.Speaker,
		Text:               normText,
		ResultSummary:      cleanSum,
		SegmentID:          segID,
		Kind:               msg.Kind,
		OwnerSpan:          msg.OwnerSpan,
		AnchorMasterMsgID:  cleanAnchor,
		SourceSegmentID:    cleanSourceSeg,
		MergeFromSegmentID: cleanMergeFrom,
	}, nil
}

// WriteSegmentHandoffAndSeal writes the [handoff:<segment-id>] footer and updates the
// YAML frontmatter status to sealed atomically via temp file + rename (D160, D162).
func (d *SegmentDocStore) WriteSegmentHandoffAndSeal(node model.SegmentNode, handoff model.SegmentHandoff) (string, error) {
	segID := strings.TrimSpace(node.SegmentID)
	if segID == "" {
		return "", errors.New("storage: segment_id is required")
	}
	segLock := d.lockFor(segID)
	segLock.Lock()
	defer segLock.Unlock()

	path := d.resolvePath(segID, node.CreatedAt)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("storage: mkdir segment dir: %w", err)
	}

	var existingBody string
	if raw, err := os.ReadFile(path); err == nil {
		if parsedExisting, _, _, pErr := parseSegmentMarkdown(string(raw)); pErr == nil && parsedExisting.IsTerminal() {
			return "", ErrSegmentSealed
		}
		content := normalizeNewlines(string(raw))
		if strings.HasPrefix(content, "---\n") {
			if idx := strings.Index(content[4:], "\n---\n"); idx >= 0 {
				existingBody = strings.TrimLeft(content[4+idx+5:], "\n")
			} else {
				existingBody = content
			}
		} else {
			existingBody = content
		}
	}

	node.Status = model.SegmentStatusSealed
	if node.SealedAt.IsZero() {
		node.SealedAt = d.nowFunc().UTC().Truncate(time.Second)
	}
	if handoff.CreatedAt.IsZero() {
		handoff.CreatedAt = node.SealedAt
	}
	if strings.TrimSpace(handoff.Source) == "" {
		handoff.Source = "core-checkpoint"
	}

	var out strings.Builder
	out.WriteString(formatSegmentFrontmatter(node))
	out.WriteString("\n")
	if strings.TrimSpace(existingBody) != "" {
		out.WriteString(strings.TrimRight(existingBody, "\n"))
		out.WriteString("\n\n")
	}
	out.WriteString(fmt.Sprintf("## [handoff:%s] %s %s\n", segID, handoff.CreatedAt.UTC().Format(time.RFC3339), sanitizeCommentValue(handoff.Source)))
	out.WriteString(escapeSegmentBodyHeaders(normalizeNewlines(strings.TrimSpace(handoff.Summary))))
	if len(handoff.Artifacts) > 0 {
		cleanArts := make([]string, 0, len(handoff.Artifacts))
		for _, a := range handoff.Artifacts {
			if ca := sanitizeCommentValue(a); ca != "" {
				cleanArts = append(cleanArts, ca)
			}
		}
		if len(cleanArts) > 0 {
			out.WriteString("\n- artifacts: " + strings.Join(cleanArts, ", "))
		}
	}
	if len(handoff.PendingRefs) > 0 {
		cleanRefs := make([]string, 0, len(handoff.PendingRefs))
		for _, r := range handoff.PendingRefs {
			if cr := sanitizeCommentValue(r); cr != "" {
				cleanRefs = append(cleanRefs, cr)
			}
		}
		if len(cleanRefs) > 0 {
			out.WriteString("\n- pending_refs: " + strings.Join(cleanRefs, ", "))
		}
	}
	out.WriteString("\n")

	tmp, err := os.CreateTemp(filepath.Dir(path), ".seg-*.tmp")
	if err != nil {
		return "", fmt.Errorf("storage: create temp segment file: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.WriteString(out.String()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	return path, nil
}

// ReadSegmentDoc reads and parses a segment's Markdown document (frontmatter, messages, handoff).
func (d *SegmentDocStore) ReadSegmentDoc(segID string) (model.SegmentNode, []model.HistoryMessage, *model.SegmentHandoff, error) {
	segID = strings.TrimSpace(segID)
	if segID == "" {
		return model.SegmentNode{}, nil, nil, ErrNotFound
	}
	segLock := d.lockFor(segID)
	segLock.Lock()
	defer segLock.Unlock()

	path := d.findExistingSegmentFile(segID)
	if path == "" {
		return model.SegmentNode{}, nil, nil, ErrNotFound
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return model.SegmentNode{}, nil, nil, ErrNotFound
		}
		return model.SegmentNode{}, nil, nil, err
	}
	node, msgs, handoff, err := parseSegmentMarkdown(string(raw))
	if err != nil {
		return model.SegmentNode{}, nil, nil, err
	}
	node.MarkdownPath = path
	return node, msgs, handoff, nil
}

// GetMessageByID looks up a segment-scoped message ID (<segment-id>#NNN).
func (d *SegmentDocStore) GetMessageByID(msgID string) (model.HistoryMessage, bool, error) {
	segID, _, ok := parseSegMsgID(msgID)
	if !ok {
		return model.HistoryMessage{}, false, nil
	}
	_, msgs, _, err := d.ReadSegmentDoc(segID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return model.HistoryMessage{}, false, nil
		}
		return model.HistoryMessage{}, false, err
	}
	for _, m := range msgs {
		if m.ID == msgID {
			return m, true, nil
		}
	}
	return model.HistoryMessage{}, false, nil
}

// ScanAllSegmentDocs walks history/segments/ and parses every segment file for DAG rebuild (D162).
func (d *SegmentDocStore) ScanAllSegmentDocs() ([]model.SegmentNode, error) {
	var out []model.SegmentNode
	err := filepath.WalkDir(d.rootDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry == nil || entry.IsDir() {
			return nil
		}
		if !strings.HasSuffix(entry.Name(), ".md") {
			return nil
		}
		raw, rErr := os.ReadFile(path)
		if rErr != nil {
			return rErr
		}
		node, msgs, handoff, pErr := parseSegmentMarkdown(string(raw))
		if pErr != nil || node.SegmentID == "" {
			return nil
		}
		node.MarkdownPath = path
		if len(msgs) > 0 {
			node.LastMessageID = msgs[len(msgs)-1].ID
		}
		if handoff != nil {
			node.Handoff = handoff
		}
		out = append(out, node)
		return nil
	})
	return out, err
}

func formatSegmentFrontmatter(node model.SegmentNode) string {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("segment_id: " + sanitizeCommentValue(node.SegmentID) + "\n")
	b.WriteString("ref: " + sanitizeCommentValue(node.Ref) + "\n")
	if node.FullRef != "" {
		b.WriteString("full_ref: " + sanitizeCommentValue(node.FullRef) + "\n")
	}
	b.WriteString("role: " + sanitizeCommentValue(string(node.Role)) + "\n")
	b.WriteString("status: " + sanitizeCommentValue(string(node.Status)) + "\n")
	if node.ForkTrigger != "" {
		b.WriteString("fork_trigger: " + sanitizeCommentValue(string(node.ForkTrigger)) + "\n")
	}
	if node.ParentSegmentID != "" {
		b.WriteString("parent_segment: " + sanitizeCommentValue(node.ParentSegmentID) + "\n")
	}
	if node.ForkFromMsgID != "" {
		b.WriteString("fork_from_msg: " + sanitizeCommentValue(node.ForkFromMsgID) + "\n")
	}
	if node.AnchorMasterMsgID != "" {
		b.WriteString("anchor_master_msg: " + sanitizeCommentValue(node.AnchorMasterMsgID) + "\n")
	}
	if len(node.MergedSegments) > 0 {
		b.WriteString("merged_segments: " + strings.Join(node.MergedSegments, ",") + "\n")
	}
	if node.MergedInto != "" {
		b.WriteString("merged_into: " + sanitizeCommentValue(node.MergedInto) + "\n")
	}
	if node.Harness != "" {
		b.WriteString("harness: " + sanitizeCommentValue(string(node.Harness)) + "\n")
	}
	if node.Model != "" {
		b.WriteString("model: " + sanitizeCommentValue(node.Model) + "\n")
	}
	if node.ACPSessionID != "" {
		b.WriteString("acp_session_id: " + sanitizeCommentValue(node.ACPSessionID) + "\n")
	}
	if node.WorkspaceID != "" {
		b.WriteString("workspace_id: " + sanitizeCommentValue(node.WorkspaceID) + "\n")
	}
	if node.WorkspaceDir != "" {
		b.WriteString("workspace_dir: " + sanitizeCommentValue(node.WorkspaceDir) + "\n")
	}
	if node.TaskID != "" {
		b.WriteString("task_id: " + sanitizeCommentValue(node.TaskID) + "\n")
	}
	if node.Controller != "" {
		b.WriteString("controller: " + sanitizeCommentValue(node.Controller) + "\n")
	}
	b.WriteString(fmt.Sprintf("control_version: %d\n", node.EffectiveControlVersion()))
	if !node.CreatedAt.IsZero() {
		b.WriteString("created_at: " + node.CreatedAt.UTC().Format(time.RFC3339) + "\n")
	}
	if !node.SealedAt.IsZero() {
		b.WriteString("sealed_at: " + node.SealedAt.UTC().Format(time.RFC3339) + "\n")
	}
	if rawScope, err := json.Marshal(node.Scope); err == nil {
		b.WriteString("scope_json: " + string(rawScope) + "\n")
	}
	b.WriteString("---\n")
	return b.String()
}

func parseSegmentMarkdown(content string) (model.SegmentNode, []model.HistoryMessage, *model.SegmentHandoff, error) {
	norm := normalizeNewlines(content)
	var node model.SegmentNode
	body := norm

	if strings.HasPrefix(norm, "---\n") {
		if idx := strings.Index(norm[4:], "\n---\n"); idx >= 0 {
			fmText := norm[4 : 4+idx]
			body = norm[4+idx+5:]
			for _, line := range strings.Split(fmText, "\n") {
				k, v, ok := strings.Cut(line, ":")
				if !ok {
					continue
				}
				k = strings.TrimSpace(k)
				v = strings.TrimSpace(v)
				switch k {
				case "segment_id":
					node.SegmentID = v
				case "ref":
					node.Ref = v
				case "full_ref":
					node.FullRef = v
				case "role":
					node.Role = model.SegmentRole(v)
				case "status":
					node.Status = model.SegmentStatus(v)
				case "fork_trigger":
					node.ForkTrigger = model.ForkTriggerKind(v)
				case "parent_segment":
					node.ParentSegmentID = v
				case "fork_from_msg":
					node.ForkFromMsgID = v
				case "anchor_master_msg":
					node.AnchorMasterMsgID = v
				case "merged_segments":
					if v != "" {
						for _, item := range strings.Split(v, ",") {
							if s := strings.TrimSpace(item); s != "" {
								node.MergedSegments = append(node.MergedSegments, s)
							}
						}
					}
				case "merged_into":
					node.MergedInto = v
				case "harness":
					node.Harness = model.HarnessKind(v)
				case "model":
					node.Model = v
				case "acp_session_id":
					node.ACPSessionID = v
				case "workspace_id":
					node.WorkspaceID = v
				case "workspace_dir":
					node.WorkspaceDir = v
				case "task_id":
					node.TaskID = v
				case "controller":
					node.Controller = v
				case "control_version":
					if n, err := strconv.ParseInt(v, 10, 64); err == nil {
						node.ControlVersion = n
					}
				case "created_at":
					if ts, err := time.Parse(time.RFC3339Nano, v); err == nil {
						node.CreatedAt = ts
					}
				case "sealed_at":
					if ts, err := time.Parse(time.RFC3339Nano, v); err == nil {
						node.SealedAt = ts
					}
				case "scope_json":
					var sc model.SegmentScope
					if err := json.Unmarshal([]byte(v), &sc); err == nil {
						node.Scope = sc
					}
				}
			}
		}
	}

	if strings.TrimSpace(body) == "" {
		return node, []model.HistoryMessage{}, nil, nil
	}

	lines := strings.Split(strings.TrimSuffix(body, "\n"), "\n")
	type section struct {
		lineIdx   int
		isHandoff bool
		id        string
		ts        time.Time
		speaker   model.Speaker
		source    string
	}
	var sections []section
	for i, line := range lines {
		if m := segMsgHeaderRegex.FindStringSubmatch(line); m != nil {
			ts, _ := time.Parse(time.RFC3339Nano, m[2])
			sections = append(sections, section{
				lineIdx: i,
				id:      m[1],
				ts:      ts,
				speaker: model.Speaker(m[3]),
			})
			continue
		}
		if hm := segHandoffHeaderRegex.FindStringSubmatch(line); hm != nil {
			ts, _ := time.Parse(time.RFC3339Nano, hm[2])
			sections = append(sections, section{
				lineIdx:   i,
				isHandoff: true,
				id:        hm[1],
				ts:        ts,
				source:    hm[3],
			})
			// Handoff is the terminal footer of a sealed segment document; stop scanning
			// for message headers so crafted handoff text can never spoof trailing master messages.
			break
		}
	}

	msgs := make([]model.HistoryMessage, 0, len(sections))
	var handoff *model.SegmentHandoff

	for i, sec := range sections {
		endIdx := len(lines)
		if i+1 < len(sections) {
			endIdx = sections[i+1].lineIdx
		}
		cursor := sec.lineIdx + 1
		if sec.isHandoff {
			bodyLines := lines[cursor:endIdx]
			summary := strings.TrimSpace(strings.Join(bodyLines, "\n"))
			handoff = &model.SegmentHandoff{
				SegmentID: sec.id,
				Source:    sec.source,
				Summary:   summary,
				CreatedAt: sec.ts,
			}
			continue
		}

		var anchor, srcSeg, mergeFrom, summary string
		var span *model.OwnerSpan
		if cursor < endIdx && strings.HasPrefix(lines[cursor], "<!-- owner_span:") {
			var parsed model.OwnerSpan
			if _, err := fmt.Sscanf(lines[cursor], "<!-- owner_span:%d:%d -->", &parsed.Start, &parsed.End); err == nil {
				span = &parsed
				cursor++
			}
		}
		for cursor < endIdx {
			line := lines[cursor]
			if anchor == "" {
				if sm := anchorCommentRegex.FindStringSubmatch(line); sm != nil {
					anchor = sm[1]
					cursor++
					continue
				}
			}
			if srcSeg == "" {
				if sm := sourceSegCommentRegex.FindStringSubmatch(line); sm != nil {
					srcSeg = sm[1]
					cursor++
					continue
				}
			}
			if mergeFrom == "" {
				if sm := mergeFromCommentRegex.FindStringSubmatch(line); sm != nil {
					mergeFrom = sm[1]
					cursor++
					continue
				}
			}
			if summary == "" {
				if sm := summaryCommentRegex.FindStringSubmatch(line); sm != nil {
					summary = sm[1]
					cursor++
					continue
				}
			}
			break
		}

		bodyLines := make([]string, len(lines[cursor:endIdx]))
		copy(bodyLines, lines[cursor:endIdx])
		// Remove only the separator appended by AppendSegmentMessage. OwnerSpan uses the original byte offsets.
		if len(bodyLines) > 0 && bodyLines[len(bodyLines)-1] == "" {
			bodyLines = bodyLines[:len(bodyLines)-1]
		}
		for idx, bl := range bodyLines {
			if strings.HasPrefix(bl, zeroWidthEscape+"## [msg:") || strings.HasPrefix(bl, zeroWidthEscape+"## [handoff:") || strings.HasPrefix(bl, zeroWidthEscape+"<!--") {
				bodyLines[idx] = strings.TrimPrefix(bl, zeroWidthEscape)
			}
		}

		msgs = append(msgs, model.HistoryMessage{
			ID:                 sec.id,
			Timestamp:          sec.ts,
			Speaker:            sec.speaker,
			Text:               strings.Join(bodyLines, "\n"),
			ResultSummary:      summary,
			SegmentID:          node.SegmentID,
			OwnerSpan:          span,
			AnchorMasterMsgID:  anchor,
			SourceSegmentID:    srcSeg,
			MergeFromSegmentID: mergeFrom,
		})
	}

	return node, msgs, handoff, nil
}

func parseSegMsgID(msgID string) (string, int, bool) {
	m := segMsgIDRegex.FindStringSubmatch(strings.TrimSpace(msgID))
	if m == nil {
		return "", 0, false
	}
	seq, err := strconv.Atoi(m[2])
	if err != nil {
		return "", 0, false
	}
	return m[1], seq, true
}

func escapeSegmentBodyHeaders(body string) string {
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "## [msg:") || strings.HasPrefix(line, "## [handoff:") || strings.HasPrefix(line, "<!--") {
			lines[i] = zeroWidthEscape + line
		}
	}
	return strings.Join(lines, "\n")
}
