package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"dorothy/internal/model"
)

// OpenFileDiff opens a specific file's diff bound strictly to
// (TaskID, SourceSegmentID, ArtifactVersion, BaseCommit, FilePath).
// Opening the same filename in two different tasks produces two distinct,
// non-colliding OpenDiffSession instances (V4-01).
func (d *KanbanDeliverablesController) OpenFileDiff(
	ctx context.Context,
	taskID string,
	artifactVersion int,
	filePath string,
) (*OpenDiffSession, error) {
	snap, err := d.OpenTaskDeliverables(ctx, taskID, artifactVersion, false)
	if err != nil {
		return nil, err
	}
	targetRel := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(filePath), "./"))
	var matched *DeliverableFileEntry
	for i := range snap.Files {
		if snap.Files[i].Path == targetRel {
			matched = &snap.Files[i]
			break
		}
	}
	if matched == nil {
		return nil, fmt.Errorf("%w: file %q not found in task %s v%d", ErrDeliverableFileMissing, targetRel, snap.TaskID, snap.Base.ArtifactVersion)
	}

	// Capture opened-time hash & bounded text snapshot (never reads full large/binary files).
	openedSHA := matched.SHA256
	openedSize := matched.SizeBytes
	openedContent := ""
	isMissing := matched.IsMissing
	if matched.LivePath != "" && !matched.IsBinary {
		if info, sErr := os.Stat(matched.LivePath); sErr != nil {
			if matched.Status != "deleted" {
				isMissing = true
			}
		} else if !info.IsDir() {
			openedSize = info.Size()
			if h, hErr := sha256FileP401(matched.LivePath); hErr == nil {
				openedSHA = h
			}
			if info.Size() <= d.largeFileThresh {
				if raw, rErr := os.ReadFile(matched.LivePath); rErr == nil {
					openedContent = string(raw)
				}
			}
		}
	}

	binding, _ := d.kanban.sidebar.BindingFor(d.kanban.appID)
	archiveDir := ""
	for _, loc := range snap.ArtifactLocations {
		if loc.Kind == "manifest" {
			archiveDir = filepath.Dir(loc.Path)
			break
		}
	}

	seq := d.seq.Add(1)
	sessionID := fmt.Sprintf("diff-%s-v%d-%d", sanitizeDiffIDPart(snap.TaskID), snap.Base.ArtifactVersion, seq)

	sess := &OpenDiffSession{
		DiffSessionID:      sessionID,
		TaskID:             snap.TaskID,
		TaskTitle:          snap.Title,
		SourceSegmentID:    snap.Base.SourceSegmentID,
		OriginSegmentID:    snap.Base.OriginSegmentID,
		AttemptID:          snap.Base.AttemptID,
		LeaseID:            snap.Base.LeaseID,
		ArtifactID:         snap.Base.ArtifactID,
		ArtifactRef:        snap.Base.ArtifactRef,
		ArtifactVersion:    snap.Base.ArtifactVersion,
		BaseCommit:         snap.Base.BaseCommit,
		BaseFingerprint:    snap.Base.BaseFingerprint,
		FilePath:           matched.Path,
		LivePath:           matched.LivePath,
		WorkCopyPath:       snap.Base.WorkCopyPath,
		SourceRootPath:     snap.Base.SourceRootPath,
		ArchiveDir:         archiveDir,
		Status:             matched.Status,
		IsBinary:           matched.IsBinary,
		IsLarge:            matched.IsLarge,
		IsMissing:          isMissing,
		MimeHint:           matched.MimeHint,
		DegradedReason:     matched.DegradedReason,
		DegradedHint:       matched.DegradedHint,
		OpenedSHA256:       openedSHA,
		OpenedSizeBytes:    openedSize,
		OpenedContent:      openedContent,
		ArchivedFileDiff:   matched.FileDiff,
		DiffTotalLines:     matched.DiffTotalLines,
		OpenInOriginalTool: matched.OpenInOriginalTool,
		ViewID:             binding.ViewID,
		NavEpoch:           binding.NavEpoch,
		Origin:             binding.Origin,
		OpenedAt:           d.now().UTC(),
	}

	d.mu.Lock()
	d.diffSessions[sessionID] = sess
	d.diffSessionOrder = append(d.diffSessionOrder, sessionID)
	d.metrics.DiffSessionsOpened++
	d.nav.DiffSliceStartLine = 0
	d.nav.FileSliceOffsetBytes = 0
	d.activateDeliverableViewLocked(snap, sessionID)
	d.recordTraceLocked("open_file_diff", fmt.Sprintf("session=%s task=%s v%d file=%s", sessionID, sess.TaskID, sess.ArtifactVersion, sess.FilePath))
	d.mu.Unlock()

	// Bind lightweight selection in SidebarManager to the exact (taskID, version, file).
	rangeLbl := fmt.Sprintf("task:%s v%d file:%s", sess.TaskID, sess.ArtifactVersion, sess.FilePath)
	_, _ = d.kanban.sidebar.SetPanelSelection(d.kanban.appID, sess.TaskID, fmt.Sprintf("%s · %s (v%d)", sess.TaskTitle, sess.FilePath, sess.ArtifactVersion), rangeLbl)

	d.pushDeliverablesDOM()
	return sess.clone(), nil
}

// DiffSession returns a copy of an opened diff session by its DiffSessionID.
func (d *KanbanDeliverablesController) DiffSession(diffSessionID string) (*OpenDiffSession, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	sess, ok := d.diffSessions[strings.TrimSpace(diffSessionID)]
	if !ok || sess == nil {
		return nil, false
	}
	return sess.clone(), true
}

// OpenDiffSessions returns all opened diff sessions in open order.
func (d *KanbanDeliverablesController) OpenDiffSessions() []*OpenDiffSession {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]*OpenDiffSession, 0, len(d.diffSessionOrder))
	for _, id := range d.diffSessionOrder {
		if s, ok := d.diffSessions[id]; ok && s != nil {
			out = append(out, s.clone())
		}
	}
	return out
}

// FreezeDiffRef freezes a lightweight, request-scoped reference to a specific
// opened diff session (even if the master has already switched to another task).
// The frozen ref permanently anchors (TaskID, SourceSegmentID, ArtifactVersion,
// BaseCommit, FilePath) and NEVER drifts when Kanban switches tasks (V4-01).
func (d *KanbanDeliverablesController) FreezeDiffRef(
	requestID string,
	diffSessionID string,
	lineRange string,
	selectedExcerpt string,
) (*DeliverableDiffRef, error) {
	reqID := strings.TrimSpace(requestID)
	if reqID == "" {
		return nil, errors.New("kanban deliverables: request_id is required")
	}
	binding, ok := d.kanban.sidebar.BindingFor(d.kanban.appID)
	if !ok || binding.Revoked {
		return nil, ErrDiffRefExpired
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	sess, exists := d.diffSessions[strings.TrimSpace(diffSessionID)]
	if !exists || sess == nil {
		return nil, fmt.Errorf("%w: %s", ErrDiffSessionNotFound, diffSessionID)
	}

	ref := &DeliverableDiffRef{
		RequestID:       reqID,
		DiffSessionID:   sess.DiffSessionID,
		TaskID:          sess.TaskID,
		SourceSegmentID: sess.SourceSegmentID,
		AttemptID:       sess.AttemptID,
		ArtifactID:      sess.ArtifactID,
		ArtifactRef:     sess.ArtifactRef,
		ArtifactVersion: sess.ArtifactVersion,
		BaseCommit:      sess.BaseCommit,
		BaseFingerprint: sess.BaseFingerprint,
		FilePath:        sess.FilePath,
		LineRange:       strings.TrimSpace(lineRange),
		SelectedExcerpt: truncateRunes(strings.TrimSpace(selectedExcerpt), 400),
		FileSHA256:      sess.OpenedSHA256,
		ViewID:          binding.ViewID,
		NavEpoch:        binding.NavEpoch,
		Origin:          binding.Origin,
		FrozenAt:        d.now().UTC(),
		Ephemeral:       true,
	}
	delete(d.releasedDiffRefs, reqID)
	d.frozenDiffRefs[reqID] = ref
	return ref.clone(), nil
}

// ResolveDiffQuestion resolves a frozen DeliverableDiffRef for a master question
// about an earlier diff, strictly preserving its original (TaskID, SourceSegmentID,
// ArtifactVersion, BaseCommit, FilePath) while honestly flagging any newer version
// or live file drift without silently mutating the target (V4-01).
func (d *KanbanDeliverablesController) ResolveDiffQuestion(requestID, question string) (DiffQuestionContext, error) {
	reqID := strings.TrimSpace(requestID)

	d.mu.RLock()
	if d.releasedDiffRefs[reqID] {
		d.mu.RUnlock()
		return DiffQuestionContext{}, ErrDiffRefReleased
	}
	ref, ok := d.frozenDiffRefs[reqID]
	if !ok || ref == nil {
		d.mu.RUnlock()
		return DiffQuestionContext{}, ErrDiffRefNotFound
	}
	if ref.Released {
		d.mu.RUnlock()
		return DiffQuestionContext{}, ErrDiffRefReleased
	}
	if ref.Invalidated {
		d.mu.RUnlock()
		return DiffQuestionContext{}, ErrDiffRefExpired
	}
	refCopy := ref.clone()
	sess := d.diffSessions[refCopy.DiffSessionID].clone()
	d.mu.RUnlock()

	out := DiffQuestionContext{
		RequestID:             reqID,
		Question:              strings.TrimSpace(question),
		Ref:                   refCopy,
		Summary:               refCopy.LightweightSummary(),
		FetchedUnrelatedFiles: false,
		WokeExecution:         false,
	}
	if sess != nil {
		out.ArchivedDiffExcerpt = truncateDiffLines(sess.ArchivedFileDiff, 80)
		fresh, fErr := d.CheckDiffFreshness(sess.DiffSessionID)
		if fErr == nil && !fresh.Fresh {
			out.TargetDrifted = true
			out.NewerArtifactVersion = fresh.LatestArtifactVersion
			out.LiveFileChanged = fresh.DiskFileChanged || fresh.DiskFileMissing
			out.LiveSHA256 = fresh.CurrentSHA256
			out.DriftNote = fresh.Guidance
			out.OldVsNewDiff = fresh.OldVsNewDiff
		}
	}
	return out, nil
}

// ReleaseDiffRef releases a transient frozen diff reference once the question turn finishes.
func (d *KanbanDeliverablesController) ReleaseDiffRef(requestID string) bool {
	reqID := strings.TrimSpace(requestID)
	d.mu.Lock()
	defer d.mu.Unlock()
	ref, ok := d.frozenDiffRefs[reqID]
	if !ok {
		return false
	}
	ref.Released = true
	delete(d.frozenDiffRefs, reqID)
	d.releasedDiffRefs[reqID] = true
	return true
}

// AppendDiffFollowUp appends a version-anchored follow-up requirement bound to
// a specific diff session (TaskID, SourceSegmentID, ArtifactVersion, BaseCommit,
// FilePath) via Core's managed segment steering or master direct message path (P4-01 step 2).
func (d *KanbanDeliverablesController) AppendDiffFollowUp(
	ctx context.Context,
	diffSessionID string,
	requirement string,
	lineRange string,
	interrupt bool,
	expectedControlVersion *int64,
) (DiffFollowUpResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	reqText := strings.TrimSpace(requirement)
	if reqText == "" {
		return DiffFollowUpResult{}, errors.New("kanban deliverables: follow-up requirement text is required")
	}
	sess, ok := d.DiffSession(diffSessionID)
	if !ok {
		return DiffFollowUpResult{}, fmt.Errorf("%w: %s", ErrDiffSessionNotFound, diffSessionID)
	}

	ref := &DeliverableDiffRef{
		DiffSessionID:   sess.DiffSessionID,
		TaskID:          sess.TaskID,
		SourceSegmentID: sess.SourceSegmentID,
		ArtifactID:      sess.ArtifactID,
		ArtifactVersion: sess.ArtifactVersion,
		BaseCommit:      sess.BaseCommit,
		BaseFingerprint: sess.BaseFingerprint,
		FilePath:        sess.FilePath,
		LineRange:       strings.TrimSpace(lineRange),
	}
	anchored := ref.LightweightSummary() + " " + reqText

	fresh, _ := d.CheckDiffFreshness(sess.DiffSessionID)
	res := DiffFollowUpResult{
		DiffSessionID:   sess.DiffSessionID,
		TaskID:          sess.TaskID,
		SourceSegmentID: sess.SourceSegmentID,
		ArtifactVersion: sess.ArtifactVersion,
		BaseCommit:      sess.BaseCommit,
		FilePath:        sess.FilePath,
		AnchoredMessage: anchored,
		TargetDrifted:   !fresh.Fresh,
		DriftWarning:    fresh.Guidance,
		RecordedAt:      d.now().UTC(),
	}

	card, hasCard := d.kanban.Card(sess.TaskID)
	if hasCard && card.ActiveSegmentID != "" &&
		card.Status != "completed" && card.Status != "cancelled" && card.Status != "failed" &&
		card.SegmentStatus != model.SegmentStatusSealed && card.SegmentStatus != model.SegmentStatusCancelled {
		if card.TakenOver {
			msgResp, err := d.kanban.SendMasterMessageToSegment(ctx, sess.TaskID, anchored, expectedControlVersion)
			if err != nil {
				return DiffFollowUpResult{}, err
			}
			res.DeliveryMode = "master_message"
			res.MessageResponse = &msgResp
		} else {
			steerResp, err := d.kanban.SteerTaskSegment(ctx, sess.TaskID, anchored, interrupt, expectedControlVersion)
			if err != nil {
				return DiffFollowUpResult{}, err
			}
			if interrupt {
				res.DeliveryMode = "steer_interrupt"
			} else {
				res.DeliveryMode = "steer_soft"
			}
			res.SteerResponse = &steerResp
		}
	} else {
		// Segment already sealed or task terminal: never mutate sealed segment;
		// preserve an explicit version-bound follow-up proposal for re-work.
		res.DeliveryMode = "sealed_proposal"
	}

	d.mu.Lock()
	d.followUps = append(d.followUps, res)
	d.metrics.FollowUpsSubmitted++
	d.recordTraceLocked("append_diff_followup", fmt.Sprintf("task=%s v%d mode=%s", sess.TaskID, sess.ArtifactVersion, res.DeliveryMode))
	d.mu.Unlock()
	return res, nil
}

// TakeoverBoundSegmentForDiff explicitly hands control of the task fork segment
// bound to diffSessionID to the master for direct input (P4-01 step 2, V2-61).
// Opening/viewing a diff NEVER triggers takeover implicitly.
func (d *KanbanDeliverablesController) TakeoverBoundSegmentForDiff(
	ctx context.Context,
	diffSessionID string,
	expectedControlVersion int64,
	controller string,
	reason string,
) (model.SegmentControlResponse, error) {
	sess, ok := d.DiffSession(diffSessionID)
	if !ok {
		return model.SegmentControlResponse{}, fmt.Errorf("%w: %s", ErrDiffSessionNotFound, diffSessionID)
	}
	if strings.TrimSpace(reason) == "" {
		reason = fmt.Sprintf("owner takeover from diff %s (%s@v%d)", sess.DiffSessionID, sess.FilePath, sess.ArtifactVersion)
	}
	out, err := d.kanban.TakeoverTaskSegment(ctx, sess.TaskID, expectedControlVersion, controller, reason)
	if err != nil {
		return model.SegmentControlResponse{}, err
	}
	d.mu.Lock()
	d.metrics.TakeoversInitiated++
	if cached, exists := d.cacheByTask[sess.TaskID]; exists && cached != nil {
		cached.Controller = firstNonEmptyKanban(out.Branch.Controller, out.Segment.Controller, cached.Controller)
		cached.TakenOver = out.Branch.TakenOver || out.Segment.TakenOver
		if out.Branch.ControlVersion > cached.ControlVersion {
			cached.ControlVersion = out.Branch.ControlVersion
		}
	}
	d.recordTraceLocked("takeover_diff_segment", fmt.Sprintf("task=%s seg=%s ctrl=%s v%d", sess.TaskID, sess.SourceSegmentID, out.Branch.Controller, out.Branch.ControlVersion))
	d.mu.Unlock()
	d.pushDeliverablesDOM()
	return out, nil
}

// SendDirectInputToTakenOverDiff sends a direct master message into the taken-over
// fork segment bound to diffSessionID, automatically tagging the diff version anchor.
func (d *KanbanDeliverablesController) SendDirectInputToTakenOverDiff(
	ctx context.Context,
	diffSessionID string,
	text string,
	expectedControlVersion *int64,
) (model.SegmentMessageResponse, error) {
	sess, ok := d.DiffSession(diffSessionID)
	if !ok {
		return model.SegmentMessageResponse{}, fmt.Errorf("%w: %s", ErrDiffSessionNotFound, diffSessionID)
	}
	msg := strings.TrimSpace(text)
	if msg == "" {
		return model.SegmentMessageResponse{}, errors.New("kanban deliverables: message text is required")
	}
	ref := &DeliverableDiffRef{
		DiffSessionID:   sess.DiffSessionID,
		TaskID:          sess.TaskID,
		SourceSegmentID: sess.SourceSegmentID,
		ArtifactID:      sess.ArtifactID,
		ArtifactVersion: sess.ArtifactVersion,
		BaseCommit:      sess.BaseCommit,
		FilePath:        sess.FilePath,
	}
	return d.kanban.SendMasterMessageToSegment(ctx, sess.TaskID, ref.LightweightSummary()+" "+msg, expectedControlVersion)
}

// ReleaseBoundSegmentForDiff hands a taken-over task segment back to automated control.
func (d *KanbanDeliverablesController) ReleaseBoundSegmentForDiff(
	ctx context.Context,
	diffSessionID string,
	expectedControlVersion int64,
	note string,
) (model.SegmentControlResponse, error) {
	sess, ok := d.DiffSession(diffSessionID)
	if !ok {
		return model.SegmentControlResponse{}, fmt.Errorf("%w: %s", ErrDiffSessionNotFound, diffSessionID)
	}
	out, err := d.kanban.ReleaseTaskSegment(ctx, sess.TaskID, expectedControlVersion, note)
	if err != nil {
		return model.SegmentControlResponse{}, err
	}
	d.mu.Lock()
	if cached, exists := d.cacheByTask[sess.TaskID]; exists && cached != nil {
		cached.Controller = firstNonEmptyKanban(out.Branch.Controller, out.Segment.Controller, cached.Controller)
		cached.TakenOver = out.Branch.TakenOver || out.Segment.TakenOver
		if out.Branch.ControlVersion > cached.ControlVersion {
			cached.ControlVersion = out.Branch.ControlVersion
		}
	}
	d.mu.Unlock()
	d.pushDeliverablesDOM()
	return out, nil
}
