package storage

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"go.etcd.io/bbolt"

	"dorothy/internal/model"
)

// UpdateSegmentCheckpointAtomic persists a zero-inference factual checkpoint onto
// an active (non-terminal) SegmentNode without clobbering concurrent control/steer fields (D160).
func (s *Store) UpdateSegmentCheckpointAtomic(segID string, cp model.SegmentCheckpoint) (model.SegmentNode, error) {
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
		now := time.Now().UTC()
		cp.SegmentID = node.SegmentID
		if cp.BranchRef == "" {
			cp.BranchRef = node.Ref
		}
		if cp.ParentSegmentID == "" {
			cp.ParentSegmentID = node.ParentSegmentID
		}
		if cp.ForkFromMsgID == "" {
			cp.ForkFromMsgID = node.ForkFromMsgID
		}
		if cp.AnchorMasterMsgID == "" {
			cp.AnchorMasterMsgID = node.AnchorMasterMsgID
		}
		if cp.TaskID == "" {
			cp.TaskID = node.TaskID
		}
		if cp.WorkspaceDir == "" {
			cp.WorkspaceDir = node.WorkspaceDir
		}
		if cp.UpdatedAt.IsZero() {
			cp.UpdatedAt = now
		}
		cpCopy := cp
		node.Checkpoint = &cpCopy
		if cp.LastConfirmedMsgID != "" {
			node.LastMessageID = cp.LastConfirmedMsgID
		}
		if cp.EstimatedTokens > node.EstimatedTokens {
			node.EstimatedTokens = cp.EstimatedTokens
		}
		if cp.AgreementVersion > 0 {
			node.AgreementVersion = cp.AgreementVersion
		}
		node.UpdatedAt = now
		if err := putJSON(bs, []byte(node.SegmentID), node); err != nil {
			return err
		}
		out = node
		return nil
	})
	return out, err
}

// CollectCausalSealedHandoffs walks the Segment DAG backward from startSegID (along
// ParentSegmentID and MergedSegments) in post-order causal topology and returns every
// reachable sealed non-dream segment that carries a handoff (oldest -> newest) (D165, V2-66).
// Unmerged/abandoned forks are naturally excluded.
func (s *Store) CollectCausalSealedHandoffs(startSegID string) ([]model.SegmentNode, error) {
	startSegID = strings.TrimSpace(startSegID)
	if startSegID == "" {
		return nil, nil
	}
	var ordered []model.SegmentNode
	err := s.db.View(func(tx *bbolt.Tx) error {
		bs := tx.Bucket(bucketSegments)
		visited := make(map[string]bool)
		var visit func(id string)
		visit = func(id string) {
			id = strings.TrimSpace(id)
			if id == "" || visited[id] {
				return
			}
			visited[id] = true
			node, ok, gErr := getJSON[model.SegmentNode](bs, []byte(id))
			if gErr != nil || !ok {
				return
			}
			// Visit causal predecessors first: parent chain, then merged branches.
			if node.ParentSegmentID != "" {
				visit(node.ParentSegmentID)
			}
			for _, mID := range node.MergedSegments {
				if mID != "" {
					visit(mID)
				}
			}
			if node.Status == model.SegmentStatusSealed &&
				node.Role != model.SegmentRoleDream &&
				node.Handoff != nil &&
				strings.TrimSpace(node.Handoff.Summary) != "" {
				ordered = append(ordered, node)
			}
		}
		visit(startSegID)
		return nil
	})
	return ordered, err
}

// SearchSegmentChain performs D162 topology-aware search across per-segment Markdown
// documents. By default (allBranches == false), it searches ONLY startSegID, its
// ancestor chain, and branches merged into that chain (excluding abandoned/unmerged forks).
func (s *Store) SearchSegmentChain(
	docs *SegmentDocStore,
	startSegID string,
	query string,
	limit int,
	allBranches bool,
) ([]model.HistorySearchHit, error) {
	if docs == nil {
		return nil, nil
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return []model.HistorySearchHit{}, nil
	}
	if limit <= 0 {
		limit = 20
	}
	lowQ := strings.ToLower(q)

	var targetIDs []string
	if allBranches {
		nodes, err := s.ListSegmentNodes()
		if err != nil {
			return nil, err
		}
		for _, n := range nodes {
			if n.Role != model.SegmentRoleDream {
				targetIDs = append(targetIDs, n.SegmentID)
			}
		}
	} else {
		if err := s.db.View(func(tx *bbolt.Tx) error {
			bs := tx.Bucket(bucketSegments)
			bb := tx.Bucket(bucketBranches)
			sid := strings.TrimSpace(startSegID)
			if sid == "" {
				if br, ok, bErr := getJSON[model.BranchRefState](bb, []byte("main")); bErr == nil && ok {
					sid = br.HeadSegmentID
				}
			}
			visited := make(map[string]bool)
			queue := []string{sid}
			for len(queue) > 0 {
				cur := queue[0]
				queue = queue[1:]
				if cur == "" || visited[cur] {
					continue
				}
				visited[cur] = true
				node, ok, gErr := getJSON[model.SegmentNode](bs, []byte(cur))
				if gErr != nil || !ok {
					continue
				}
				if node.Role != model.SegmentRoleDream {
					targetIDs = append(targetIDs, node.SegmentID)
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
		}); err != nil {
			return nil, err
		}
	}

	sort.Slice(targetIDs, func(i, j int) bool {
		return comparePrefixedID(targetIDs[i], targetIDs[j], "seg-") > 0 // newest segments first
	})

	hits := make([]model.HistorySearchHit, 0, min(limit, 32))
	for _, segID := range targetIDs {
		_, msgs, _, rErr := docs.ReadSegmentDoc(segID)
		if rErr != nil {
			continue
		}
		for i := len(msgs) - 1; i >= 0; i-- {
			m := msgs[i]
			if !strings.Contains(strings.ToLower(m.Text), lowQ) {
				continue
			}
			hits = append(hits, model.HistorySearchHit{
				MsgID:     m.ID,
				Date:      m.Timestamp.UTC().Format("2006-01-02"),
				Timestamp: m.Timestamp,
				Speaker:   m.Speaker,
				Text:      m.Text,
				Snippet:   segmentSnippet(m.Text, 160),
			})
			if len(hits) >= limit {
				return hits, nil
			}
		}
	}
	return hits, nil
}

func segmentSnippet(text string, maxRunes int) string {
	s := strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
	runes := []rune(s)
	if maxRunes > 0 && len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	return s
}

// RotateMergeSegmentAtomic implements D161/D164 Track-2 (Rotate Merge / multi-parent join):
// inside a SINGLE atomic bbolt transaction, it:
//  1. Verifies all sourceSegIDs are sealed, unmerged, not taken over, and distinct from target head,
//  2. Verifies target head is active, matches expectedTargetVersion, has PendingSteers == 0, and isn't taken over (unless master),
//  3. Seals current target head (S3) with targetHandoff,
//  4. Creates new join head (S4) with ParentSegmentID=S3 and MergedSegments=sourceSegIDs,
//  5. Marks each source MergedInto=S4, removes them from BackgroundSegments, and advances br.HeadSegmentID=S4!
func (s *Store) RotateMergeSegmentAtomic(
	sourceSegIDs []string,
	targetRef string,
	targetHandoff model.SegmentHandoff,
	newNode model.SegmentNode,
	expectedTargetVersion *int64,
	callerIsMaster bool,
) (sealedOldTarget model.SegmentNode, newJoinHead model.SegmentNode, br model.BranchRefState, sources []model.SegmentNode, err error) {
	targetRef = model.NormalizeBranchRef(targetRef)
	if targetRef == "dream" {
		return model.SegmentNode{}, model.SegmentNode{}, model.BranchRefState{}, nil, ErrDreamReadOnly
	}
	if len(sourceSegIDs) == 0 {
		return model.SegmentNode{}, model.SegmentNode{}, model.BranchRefState{}, nil, fmt.Errorf("%w: at least one source segment is required", ErrControlConflict)
	}

	err = s.db.Update(func(tx *bbolt.Tx) error {
		bs := tx.Bucket(bucketSegments)
		bb := tx.Bucket(bucketBranches)
		now := time.Now().UTC()

		dstNode, dstBr, dErr := resolveSegmentOrRefTx(tx, targetRef)
		if dErr != nil {
			return dErr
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
		if dstNode.PendingSteers > 0 {
			return fmt.Errorf("%w: target segment %q has %d pending steer(s)", ErrPendingSteers, dstNode.SegmentID, dstNode.PendingSteers)
		}

		// Validate all source segments before mutating anything.
		resolvedSources := make([]model.SegmentNode, 0, len(sourceSegIDs))
		mergedIDs := make([]string, 0, len(sourceSegIDs))
		seenSrc := make(map[string]bool, len(sourceSegIDs))
		for _, rawID := range sourceSegIDs {
			srcNode, srcBr, rErr := resolveSegmentOrRefTx(tx, rawID)
			if rErr != nil {
				return rErr
			}
			if seenSrc[srcNode.SegmentID] {
				continue
			}
			seenSrc[srcNode.SegmentID] = true
			if srcNode.SegmentID == dstNode.SegmentID {
				return fmt.Errorf("%w: cannot merge segment %q into itself", ErrControlConflict, srcNode.SegmentID)
			}
			srcTakenOver, _ := isSegmentTakenOver(srcBr, srcNode)
			if srcTakenOver || (isBranchHead(srcBr, srcNode) && srcBr.ParentPaused) {
				return ErrTakeoverActive
			}
			if srcNode.Status != model.SegmentStatusSealed {
				return fmt.Errorf("%w: source segment %q status=%q", ErrSegmentNotSealed, srcNode.SegmentID, srcNode.Status)
			}
			if strings.TrimSpace(srcNode.MergedInto) != "" {
				return fmt.Errorf("%w: source segment %q already merged into %q", ErrControlConflict, srcNode.SegmentID, srcNode.MergedInto)
			}
			resolvedSources = append(resolvedSources, srcNode)
			mergedIDs = append(mergedIDs, srcNode.SegmentID)
		}

		// Seal old target head (S3).
		targetHandoff.SegmentID = dstNode.SegmentID
		if strings.TrimSpace(targetHandoff.Source) == "" {
			targetHandoff.Source = "core-checkpoint"
		}
		if targetHandoff.CreatedAt.IsZero() {
			targetHandoff.CreatedAt = now
		}
		dstNode.Status = model.SegmentStatusSealed
		dstNode.SealedAt = now
		dstNode.Handoff = &targetHandoff
		dstNode.TakenOver = false
		dstNode.TakenOverBy = ""
		dstNode.WriteLeaseHeld = false
		dstNode.ControlVersion = curDstVer + 1
		dstNode.UpdatedAt = now

		// Allocate new multi-parent join head (S4).
		if strings.TrimSpace(newNode.SegmentID) == "" {
			seq, cErr := nextCounter(tx, keySeqSegment)
			if cErr != nil {
				return cErr
			}
			newNode.SegmentID = fmt.Sprintf("seg-%04d", seq)
		}
		nextVer := curDstVer + 1
		newNode.Ref = dstBr.Ref
		newNode.FullRef = model.FullBranchRef(dstBr.Ref)
		if newNode.Role == "" {
			newNode.Role = dstNode.Role
		}
		newNode.Status = model.SegmentStatusActive
		newNode.ForkTrigger = model.ForkTriggerRotate
		newNode.ParentSegmentID = dstNode.SegmentID
		newNode.MergedSegments = mergedIDs
		if newNode.Harness == "" {
			newNode.Harness = dstNode.Harness
		}
		if newNode.Model == "" {
			newNode.Model = dstNode.Model
		}
		if newNode.WorkspaceID == "" {
			newNode.WorkspaceID = dstNode.WorkspaceID
		}
		if newNode.WorkspaceDir == "" {
			newNode.WorkspaceDir = dstNode.WorkspaceDir
		}
		if newNode.Scope.Role == "" {
			newNode.Scope = dstNode.Scope
		}
		newNode.Scope.ParentSegmentID = dstNode.SegmentID
		newNode.Controller = dstBr.Controller
		if newNode.Controller == "" {
			newNode.Controller = "dot"
		}
		newNode.ControlVersion = nextVer
		newNode.Background = false
		newNode.CreatedAt = now
		newNode.UpdatedAt = now

		for i := range resolvedSources {
			resolvedSources[i].MergedInto = newNode.SegmentID
			resolvedSources[i].UpdatedAt = now
			if idx := slices.Index(dstBr.BackgroundSegments, resolvedSources[i].SegmentID); idx >= 0 {
				dstBr.BackgroundSegments = slices.Delete(dstBr.BackgroundSegments, idx, idx+1)
			}
			if err := putJSON(bs, []byte(resolvedSources[i].SegmentID), resolvedSources[i]); err != nil {
				return err
			}
		}

		dstBr.HeadSegmentID = newNode.SegmentID
		dstBr.RefVersion++
		dstBr.ControlVersion = nextVer
		dstBr.TakenOver = false
		dstBr.TakenOverBy = ""
		dstBr.ParentPaused = false
		dstBr.UpdatedAt = now

		if err := putJSON(bs, []byte(dstNode.SegmentID), dstNode); err != nil {
			return err
		}
		if err := putJSON(bs, []byte(newNode.SegmentID), newNode); err != nil {
			return err
		}
		if err := putJSON(bb, []byte(dstBr.Ref), dstBr); err != nil {
			return err
		}
		if dstBr.Ref == "main" {
			if legacySeg, okLegacy, lErr := getJSON[model.SegmentState](tx.Bucket(bucketSegment), keySegmentCurrent); lErr == nil && okLegacy && legacySeg.SegmentID != "" {
				legacySeg.SegmentID = newNode.SegmentID
				legacySeg.ACPSessionID = ""
				legacySeg.TurnCount = 0
				legacySeg.EstimatedTokens = 0
				legacySeg.HandoffSummary = targetHandoff.Summary
				legacySeg.NeedsRotation = false
				legacySeg.RotationReason = ""
				_ = putJSON(tx.Bucket(bucketSegment), keySegmentCurrent, legacySeg)
			}
		}

		sealedOldTarget = dstNode
		newJoinHead = newNode
		br = dstBr
		sources = resolvedSources
		return nil
	})
	return sealedOldTarget, newJoinHead, br, sources, err
}

// AdvanceMainSegmentForRotationAtomic keeps the Segment DAG (bucketSegments + bucketBranches["main"])
// atomically synchronized whenever main delivers a rotation in session.go:
//   - Seals prevSegID (if non-empty and distinct from newSegID) with prevHandoff,
//   - Ensures newSegID exists as an active SegmentNode linked via ParentSegmentID=prevSegID,
//   - Advances bucketBranches["main"].HeadSegmentID = newSegID & bumps RefVersion.
func (s *Store) AdvanceMainSegmentForRotationAtomic(
	prevSegID string,
	newSegID string,
	prevHandoff *model.SegmentHandoff,
	newNode model.SegmentNode,
) (sealedPrev *model.SegmentNode, createdNew model.SegmentNode, br model.BranchRefState, change *model.BranchHeadChange, err error) {
	prevSegID = strings.TrimSpace(prevSegID)
	newSegID = strings.TrimSpace(newSegID)
	if newSegID == "" {
		return nil, model.SegmentNode{}, model.BranchRefState{}, nil, fmt.Errorf("storage: newSegID is required")
	}

	err = s.db.Update(func(tx *bbolt.Tx) error {
		bs := tx.Bucket(bucketSegments)
		bb := tx.Bucket(bucketBranches)
		now := time.Now().UTC()

		mainBr, hasMain, bErr := getJSON[model.BranchRefState](bb, []byte("main"))
		if bErr != nil {
			return bErr
		}
		if !hasMain {
			mainBr = model.BranchRefState{
				Ref:            "main",
				FullRef:        model.FullBranchRef("main"),
				Role:           model.SegmentRoleMain,
				RefVersion:     1,
				ControlVersion: 1,
				Controller:     "dot",
				UpdatedAt:      now,
			}
		}

		// Seal previous segment node if rotating from a prior segment.
		if prevSegID != "" && prevSegID != newSegID {
			if oldNode, okOld, oErr := getJSON[model.SegmentNode](bs, []byte(prevSegID)); oErr == nil && okOld && !oldNode.IsTerminal() {
				oldNode.Status = model.SegmentStatusSealed
				oldNode.SealedAt = now
				if prevHandoff != nil {
					hCopy := *prevHandoff
					hCopy.SegmentID = oldNode.SegmentID
					if hCopy.CreatedAt.IsZero() {
						hCopy.CreatedAt = now
					}
					oldNode.Handoff = &hCopy
				}
				oldNode.WriteLeaseHeld = false
				oldNode.UpdatedAt = now
				if err := putJSON(bs, []byte(oldNode.SegmentID), oldNode); err != nil {
					return err
				}
				oldCopy := oldNode
				sealedPrev = &oldCopy
			}
		}

		// Create or update the new active main segment node.
		node, okNew, nErr := getJSON[model.SegmentNode](bs, []byte(newSegID))
		if nErr != nil {
			return nErr
		}
		if !okNew {
			node = newNode
			node.SegmentID = newSegID
			node.Ref = "main"
			node.FullRef = model.FullBranchRef("main")
			node.Role = model.SegmentRoleMain
			node.Status = model.SegmentStatusActive
			if prevSegID != "" && prevSegID != newSegID {
				node.ForkTrigger = model.ForkTriggerRotate
				node.ParentSegmentID = prevSegID
			} else if node.ForkTrigger == "" {
				node.ForkTrigger = model.ForkTriggerRoot
			}
			if node.Controller == "" {
				node.Controller = "dot"
			}
			if node.ControlVersion <= 0 {
				node.ControlVersion = mainBr.EffectiveControlVersion()
			}
			if node.Scope.Role == "" {
				node.Scope = model.DefaultSegmentScope(model.SegmentRoleMain, "", "")
			}
			node.CreatedAt = now
			node.UpdatedAt = now
		} else {
			if newNode.ACPSessionID != "" {
				node.ACPSessionID = newNode.ACPSessionID
			}
			if newNode.Harness != "" {
				node.Harness = newNode.Harness
			}
			if newNode.Model != "" {
				node.Model = newNode.Model
			}
			node.UpdatedAt = now
		}

		oldHeadID := mainBr.HeadSegmentID
		if oldHeadID != newSegID {
			mainBr.HeadSegmentID = newSegID
			mainBr.RefVersion++
			mainBr.UpdatedAt = now
			ch := model.BranchHeadChange{
				BranchRef:    "main",
				OldSegmentID: oldHeadID,
				NewSegmentID: newSegID,
				RefVersion:   mainBr.RefVersion,
				WorkspaceID:  mainBr.WorkspaceID,
				Reason:       "segment_rotated",
			}
			change = &ch
		}

		if err := putJSON(bs, []byte(node.SegmentID), node); err != nil {
			return err
		}
		if err := putJSON(bb, []byte("main"), mainBr); err != nil {
			return err
		}
		createdNew = node
		br = mainBr
		return nil
	})
	return sealedPrev, createdNew, br, change, err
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

// RollbackFailedForkAtomic cancels an orphaned forked child segment and restores (or deletes)
// the target branch ref when ACP startup or session initialization fails after ForkSegmentWithGrant.
func (s *Store) RollbackFailedForkAtomic(
	childSegID string,
	branchRef string,
	prevBr model.BranchRefState,
	prevBrExisted bool,
	reason string,
) error {
	childSegID = strings.TrimSpace(childSegID)
	branchRef = model.NormalizeBranchRef(branchRef)
	return s.db.Update(func(tx *bbolt.Tx) error {
		bs := tx.Bucket(bucketSegments)
		bb := tx.Bucket(bucketBranches)
		now := time.Now().UTC()

		if childSegID != "" {
			if node, ok, err := getJSON[model.SegmentNode](bs, []byte(childSegID)); err == nil && ok {
				node.Status = model.SegmentStatusCancelled
				node.CancelReason = strings.TrimSpace(reason)
				node.TakenOver = false
				node.TakenOverBy = ""
				node.WriteLeaseHeld = false
				node.ControlVersion++
				node.UpdatedAt = now
				if err := putJSON(bs, []byte(node.SegmentID), node); err != nil {
					return err
				}
			}
		}

		if branchRef != "" && bb != nil {
			curBr, exists, err := getJSON[model.BranchRefState](bb, []byte(branchRef))
			if err != nil {
				return err
			}
			if exists && curBr.HeadSegmentID == childSegID {
				if prevBrExisted {
					restored := prevBr
					restored.RefVersion = curBr.RefVersion + 1
					if curBr.ControlVersion > restored.ControlVersion {
						restored.ControlVersion = curBr.ControlVersion
					}
					restored.UpdatedAt = now
					if err := putJSON(bb, []byte(branchRef), restored); err != nil {
						return err
					}
				} else {
					if err := bb.Delete([]byte(branchRef)); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
}

// RotateFallbackSegmentAtomic allocates the rotated successor segment on restore fallback:
//   - If sealedOldID was the branch's foreground head (wasForegroundHead), advances HeadSegmentID.
//   - If sealedOldID was a passive-demoted background segment, preserves foreground HeadSegmentID
//     untouched, marks newNode.Background = true, and replaces sealedOldID in br.BackgroundSegments.
func (s *Store) RotateFallbackSegmentAtomic(
	sealedOldID string,
	newNode model.SegmentNode,
	wasForegroundHead bool,
) (model.SegmentNode, model.BranchRefState, error) {
	var outNode model.SegmentNode
	var outBranch model.BranchRefState

	err := s.db.Update(func(tx *bbolt.Tx) error {
		bs := tx.Bucket(bucketSegments)
		bb := tx.Bucket(bucketBranches)
		now := time.Now().UTC()

		if strings.TrimSpace(newNode.SegmentID) == "" {
			seq, err := nextCounter(tx, keySeqSegment)
			if err != nil {
				return err
			}
			newNode.SegmentID = fmt.Sprintf("seg-%04d", seq)
		}

		ref := model.NormalizeBranchRef(newNode.Ref)
		if ref == "" {
			ref = "main"
		}
		newNode.Ref = ref
		newNode.FullRef = model.FullBranchRef(ref)
		if newNode.Role == "" {
			newNode.Role = model.InferSegmentRole(ref)
		}
		newNode.Status = model.SegmentStatusActive
		newNode.ForkTrigger = model.ForkTriggerRotate
		if newNode.Controller == "" {
			if newNode.Role == model.SegmentRoleDream {
				newNode.Controller = "core"
			} else {
				newNode.Controller = "dot"
			}
		}
		if newNode.ControlVersion <= 0 {
			newNode.ControlVersion = 1
		}
		if newNode.CreatedAt.IsZero() {
			newNode.CreatedAt = now
		}
		newNode.UpdatedAt = now

		br, exists, err := getJSON[model.BranchRefState](bb, []byte(ref))
		if err != nil {
			return err
		}
		if !exists {
			newNode.Background = false
			br = model.BranchRefState{
				Ref:            ref,
				FullRef:        model.FullBranchRef(ref),
				Role:           newNode.Role,
				HeadSegmentID:  newNode.SegmentID,
				RefVersion:     1,
				ControlVersion: newNode.ControlVersion,
				WorkspaceID:    newNode.WorkspaceID,
				TaskID:         newNode.TaskID,
				Controller:     newNode.Controller,
				ReadOnly:       newNode.Role == model.SegmentRoleDream,
				UpdatedAt:      now,
			}
		} else if wasForegroundHead && br.HeadSegmentID == strings.TrimSpace(sealedOldID) {
			newNode.Background = newNode.Role == model.SegmentRoleTask
			br.HeadSegmentID = newNode.SegmentID
			br.RefVersion++
			if br.ControlVersion <= 0 {
				br.ControlVersion = 1
			}
			newNode.ControlVersion = br.ControlVersion
			if newNode.WorkspaceID != "" {
				br.WorkspaceID = newNode.WorkspaceID
			}
			if newNode.TaskID != "" {
				br.TaskID = newNode.TaskID
			}
			br.UpdatedAt = now
		} else {
			// Background segment rotation: NEVER clobber foreground HeadSegmentID!
			newNode.Background = true
			nextBg := make([]string, 0, len(br.BackgroundSegments)+1)
			for _, id := range br.BackgroundSegments {
				if id != "" && id != sealedOldID && id != newNode.SegmentID {
					nextBg = append(nextBg, id)
				}
			}
			nextBg = append(nextBg, newNode.SegmentID)
			br.BackgroundSegments = nextBg
			br.UpdatedAt = now
		}

		if err := putJSON(bs, []byte(newNode.SegmentID), newNode); err != nil {
			return err
		}
		if err := putJSON(bb, []byte(ref), br); err != nil {
			return err
		}
		outNode = newNode
		outBranch = br
		return nil
	})
	return outNode, outBranch, err
}
