package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"go.etcd.io/bbolt"

	"dorothy/internal/model"
)

const (
	// DefaultTaskMaxRetries matches handoff.md §3: initial run + up to 2 bounded retries on the original combo.
	DefaultTaskMaxRetries = 2
)

// CreateTaskAttemptAtomic allocates a new persisted TaskAttempt, advances the task's
// monotonic ActiveEpoch and AttemptCount, binds ActiveAttemptID/SegmentID/Harness/Model/WorktreePath,
// and optionally supersedes the prior active attempt in one bbolt transaction (V2-52, V2-53, V2-67).
func (s *Store) CreateTaskAttemptAtomic(
	taskID string,
	attempt model.TaskAttempt,
	priorStatus model.TaskAttemptStatus,
	expectedVersion *int,
	updatedBy string,
) (model.ManagedTask, model.TaskAttempt, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return model.ManagedTask{}, model.TaskAttempt{}, ErrNotFound
	}

	var outTask model.ManagedTask
	var outAttempt model.TaskAttempt
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bt := tx.Bucket(bucketTasks)
		ba := tx.Bucket(bucketTaskAttempts)

		task, ok, err := getJSON[model.ManagedTask](bt, []byte(taskID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if expectedVersion != nil && task.Version != *expectedVersion {
			tCopy := task
			return &VersionConflictError{
				Object:          "task",
				TargetID:        taskID,
				ExpectedVersion: int64(*expectedVersion),
				CurrentVersion:  int64(task.Version),
				Current:         tCopy,
			}
		}
		if task.Status == "completed" || task.Status == "cancelled" {
			return ErrTaskTerminal
		}

		now := s.now()
		// Supersede/seal previous active attempt if one exists.
		if prevID := strings.TrimSpace(task.ActiveAttemptID); prevID != "" {
			if prev, pOK, pErr := getJSON[model.TaskAttempt](ba, []byte(prevID)); pErr == nil && pOK && !prev.Status.IsTerminal() {
				if priorStatus == "" {
					priorStatus = model.AttemptStatusSuperseded
				}
				prev.Status = priorStatus
				prev.FinishedAt = now
				prev.UpdatedAt = now
				if err := putJSON(ba, []byte(prev.ID), prev); err != nil {
					return err
				}
			}
		}

		attempt.ID = strings.TrimSpace(attempt.ID)
		if attempt.ID == "" {
			seq, err := nextCounter(tx, keySeqTaskAttempt)
			if err != nil {
				return err
			}
			attempt.ID = fmt.Sprintf("tatt-%04d", seq)
		} else if ba.Get([]byte(attempt.ID)) != nil {
			return ErrAlreadyExists
		}

		task.AttemptCount++
		task.ActiveEpoch++
		attempt.TaskID = task.ID
		attempt.AttemptNo = task.AttemptCount
		attempt.Epoch = task.ActiveEpoch
		if attempt.Status == "" {
			attempt.Status = model.AttemptStatusActive
		}
		if attempt.MaxRetries <= 0 {
			attempt.MaxRetries = DefaultTaskMaxRetries
		}
		if attempt.CreatedAt.IsZero() {
			attempt.CreatedAt = now
		}
		attempt.UpdatedAt = now

		if err := putJSON(ba, []byte(attempt.ID), attempt); err != nil {
			return err
		}

		task.ActiveAttemptID = attempt.ID
		if attempt.SegmentID != "" {
			task.SegmentID = attempt.SegmentID
		}
		if attempt.BranchRef != "" {
			task.BranchRef = attempt.BranchRef
		}
		if attempt.Harness != "" {
			task.Harness = attempt.Harness
		}
		if attempt.Model != "" {
			task.Model = attempt.Model
		}
		if attempt.WorktreePath != "" {
			task.WorktreePath = attempt.WorktreePath
		}
		if task.Kind == "" {
			task.Kind = model.TaskKindInternalFork
		}
		task.Status = "in_progress"
		task.WaitingReason = ""
		task.AvailableActions = model.ComputeTaskAvailableActions(task)
		if strings.TrimSpace(updatedBy) != "" {
			task.UpdatedBy = strings.TrimSpace(updatedBy)
		}
		task.Version++
		task.UpdatedAt = now

		if err := putJSON(bt, []byte(task.ID), task); err != nil {
			return err
		}
		outTask = task
		outAttempt = attempt
		return nil
	})
	return outTask, outAttempt, err
}

// GetTaskAttempt retrieves a single TaskAttempt by ID.
func (s *Store) GetTaskAttempt(attemptID string) (model.TaskAttempt, bool, error) {
	attemptID = strings.TrimSpace(attemptID)
	if attemptID == "" {
		return model.TaskAttempt{}, false, nil
	}
	var out model.TaskAttempt
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		att, ok, err := getJSON[model.TaskAttempt](tx.Bucket(bucketTaskAttempts), []byte(attemptID))
		if err != nil {
			return err
		}
		out = att
		found = ok
		return nil
	})
	return out, found, err
}

// ListTaskAttempts returns all persisted TaskAttempts for taskID ordered by AttemptNo ascending.
func (s *Store) ListTaskAttempts(taskID string) ([]model.TaskAttempt, error) {
	taskID = strings.TrimSpace(taskID)
	out := make([]model.TaskAttempt, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		ba := tx.Bucket(bucketTaskAttempts)
		if ba == nil {
			return nil
		}
		return ba.ForEach(func(_, v []byte) error {
			var att model.TaskAttempt
			if err := json.Unmarshal(v, &att); err != nil {
				return fmt.Errorf("storage: unmarshal task attempt: %w", err)
			}
			if taskID != "" && att.TaskID != taskID {
				return nil
			}
			out = append(out, att)
			return nil
		})
	})
	sort.Slice(out, func(i, j int) bool {
		if out[i].AttemptNo != out[j].AttemptNo {
			return out[i].AttemptNo < out[j].AttemptNo
		}
		return comparePrefixedID(out[i].ID, out[j].ID, "tatt-") < 0
	})
	return out, err
}

// UpdateTaskAndAttemptAtomic atomically mutates a task and (optionally) one attempt with
// optimistic task version check, keeping task/attempt state consistent across restarts.
func (s *Store) UpdateTaskAndAttemptAtomic(
	taskID string,
	attemptID string,
	expectedVersion *int,
	updatedBy string,
	mut func(*model.ManagedTask, *model.TaskAttempt) error,
) (model.ManagedTask, *model.TaskAttempt, error) {
	taskID = strings.TrimSpace(taskID)
	attemptID = strings.TrimSpace(attemptID)
	if taskID == "" {
		return model.ManagedTask{}, nil, ErrNotFound
	}
	var outTask model.ManagedTask
	var outAttempt *model.TaskAttempt
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bt := tx.Bucket(bucketTasks)
		ba := tx.Bucket(bucketTaskAttempts)

		task, ok, err := getJSON[model.ManagedTask](bt, []byte(taskID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if expectedVersion != nil && task.Version != *expectedVersion {
			tCopy := task
			return &VersionConflictError{
				Object:          "task",
				TargetID:        taskID,
				ExpectedVersion: int64(*expectedVersion),
				CurrentVersion:  int64(task.Version),
				Current:         tCopy,
			}
		}

		var attPtr *model.TaskAttempt
		effAttemptID := attemptID
		if effAttemptID == "" {
			effAttemptID = strings.TrimSpace(task.ActiveAttemptID)
		}
		if effAttemptID != "" {
			if att, aOK, aErr := getJSON[model.TaskAttempt](ba, []byte(effAttemptID)); aErr != nil {
				return aErr
			} else if aOK {
				attCopy := att
				attPtr = &attCopy
			}
		}

		if mut != nil {
			if err := mut(&task, attPtr); err != nil {
				return err
			}
		}

		now := s.now()
		if attPtr != nil {
			attPtr.UpdatedAt = now
			if attPtr.Status.IsTerminal() && attPtr.FinishedAt.IsZero() {
				attPtr.FinishedAt = now
			}
			if err := putJSON(ba, []byte(attPtr.ID), *attPtr); err != nil {
				return err
			}
			aCopy := *attPtr
			outAttempt = &aCopy
		}

		task.AvailableActions = model.ComputeTaskAvailableActions(task)
		if strings.TrimSpace(updatedBy) != "" {
			task.UpdatedBy = strings.TrimSpace(updatedBy)
		}
		task.Version++
		task.UpdatedAt = now
		if err := putJSON(bt, []byte(task.ID), task); err != nil {
			return err
		}
		outTask = task
		return nil
	})
	return outTask, outAttempt, err
}

// BeginTaskPendingOpAtomic durably registers a pending external write operation (such as
// PR creation) on both the task/attempt record AND the 4-state write-intent ledger before
// dispatch so crashes/disconnects never lose the target or request ref and never replay
// duplicate writes (V2-12, V2-55, V2-67).
func (s *Store) BeginTaskPendingOpAtomic(
	taskID string,
	attemptID string,
	op model.PendingExternalOp,
	updatedBy string,
) (model.ManagedTask, model.TaskAttempt, model.PendingExternalOp, error) {
	taskID = strings.TrimSpace(taskID)
	op.OpID = strings.TrimSpace(op.OpID)
	op.Action = strings.TrimSpace(op.Action)
	op.TargetRef = strings.TrimSpace(op.TargetRef)
	if taskID == "" || op.OpID == "" || op.Action == "" || op.TargetRef == "" {
		return model.ManagedTask{}, model.TaskAttempt{}, model.PendingExternalOp{}, errors.New("storage: task_id, op_id, action, and target_ref are required")
	}

	var outTask model.ManagedTask
	var outAttempt model.TaskAttempt
	var outOp model.PendingExternalOp
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bt := tx.Bucket(bucketTasks)
		ba := tx.Bucket(bucketTaskAttempts)
		bi := tx.Bucket(bucketIntents)
		bs := tx.Bucket(bucketSegments)

		task, ok, err := getJSON[model.ManagedTask](bt, []byte(taskID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if task.Status == "completed" || task.Status == "cancelled" {
			return ErrTaskTerminal
		}

		effAttemptID := strings.TrimSpace(attemptID)
		if effAttemptID == "" {
			effAttemptID = strings.TrimSpace(task.ActiveAttemptID)
		}
		if effAttemptID == "" || effAttemptID != task.ActiveAttemptID {
			return ErrStaleAttemptEpoch
		}
		att, aOK, err := getJSON[model.TaskAttempt](ba, []byte(effAttemptID))
		if err != nil {
			return err
		}
		if !aOK || att.Status.IsTerminal() {
			return ErrStaleAttemptEpoch
		}

		// Block duplicate external writes when an unverified or already-created op exists
		// for the same (action, target_ref) across ANY attempt of this task (V2-12, V2-55).
		for _, existing := range task.PendingOps {
			if existing.Action == op.Action && existing.TargetRef == op.TargetRef {
				switch existing.Status {
				case model.PendingOpPendingDispatch, model.PendingOpDispatchedUnverified:
					return ErrPendingOpUnverified
				case model.PendingOpVerifiedCreated:
					return ErrIntentAlreadyConfirmed
				}
			}
		}

		now := s.now()
		segID := strings.TrimSpace(op.SegmentID)
		if segID == "" {
			segID = att.SegmentID
		}
		intentKey := WriteIntentKey(segID, att.ID, op.OpID)

		// Check bucketIntents for conflicting unverified/confirmed write intent.
		if existingIntent, iOK, iErr := getJSON[model.WriteIntentRecord](bi, []byte(intentKey)); iErr != nil {
			return iErr
		} else if iOK {
			switch existingIntent.Status {
			case model.WorkIntentDispatchedUnverified:
				return ErrUnverifiedIntentExists
			case model.WorkIntentConfirmed:
				return ErrIntentAlreadyConfirmed
			case model.WorkIntentCancelled:
				return ErrIntentCancelled
			}
		}
		var targetConflict bool
		if err := bi.ForEach(func(_, v []byte) error {
			var other model.WriteIntentRecord
			if err := json.Unmarshal(v, &other); err != nil {
				return err
			}
			if other.Key != intentKey && other.Action == op.Action && other.TargetID == op.TargetRef &&
				(other.Status == model.WorkIntentDispatchedUnverified || other.Status == model.WorkIntentPendingDispatch) {
				targetConflict = true
			}
			return nil
		}); err != nil {
			return err
		}
		if targetConflict {
			return ErrUnverifiedIntentExists
		}

		if op.Status == "" {
			op.Status = model.PendingOpDispatchedUnverified
		}
		op.TaskID = task.ID
		op.AttemptID = att.ID
		op.SegmentID = segID
		op.WriteIntentKey = intentKey
		if op.CreatedAt.IsZero() {
			op.CreatedAt = now
		}
		op.UpdatedAt = now

		intentStatus := model.WorkIntentDispatchedUnverified
		if op.Status == model.PendingOpPendingDispatch {
			intentStatus = model.WorkIntentPendingDispatch
		}
		intentRec := model.WriteIntentRecord{
			Key:       intentKey,
			SegmentID: segID,
			AttemptID: att.ID,
			OpID:      op.OpID,
			TargetID:  op.TargetRef,
			Action:    op.Action,
			Status:    intentStatus,
			CreatedAt: now,
			UpdatedAt: now,
		}
		if err := putJSON(bi, []byte(intentKey), intentRec); err != nil {
			return err
		}

		// Mirror pending write intent onto the segment checkpoint so core-checkpoint seals preserve it (V2-67).
		if segID != "" && bs != nil {
			if segNode, sOK, sErr := getJSON[model.SegmentNode](bs, []byte(segID)); sErr == nil && sOK && !segNode.IsTerminal() {
				if segNode.Checkpoint == nil {
					segNode.Checkpoint = &model.SegmentCheckpoint{
						BranchRef: segNode.Ref,
						SegmentID: segNode.SegmentID,
						TaskID:    task.ID,
						AttemptID: att.ID,
					}
				}
				intentLabel := fmt.Sprintf("%s:%s@%s", op.Action, op.OpID, op.TargetRef)
				if !slices.Contains(segNode.Checkpoint.PendingWriteIntents, intentLabel) {
					segNode.Checkpoint.PendingWriteIntents = append(segNode.Checkpoint.PendingWriteIntents, intentLabel)
				}
				segNode.Checkpoint.AttemptID = att.ID
				segNode.Checkpoint.TaskID = task.ID
				segNode.Checkpoint.UpdatedAt = now
				segNode.UpdatedAt = now
				_ = putJSON(bs, []byte(segNode.SegmentID), segNode)
			}
		}

		upsertPendingOp(&att.PendingOps, op)
		upsertPendingOp(&task.PendingOps, op)
		if op.LocalProcessActive && !op.LocalProcessStopped {
			att.LocalProcessActive = true
			att.LocalProcessStopped = false
		}
		att.UpdatedAt = now
		if err := putJSON(ba, []byte(att.ID), att); err != nil {
			return err
		}

		if strings.TrimSpace(updatedBy) != "" {
			task.UpdatedBy = strings.TrimSpace(updatedBy)
		}
		task.AvailableActions = model.ComputeTaskAvailableActions(task)
		task.Version++
		task.UpdatedAt = now
		if err := putJSON(bt, []byte(task.ID), task); err != nil {
			return err
		}

		outTask = task
		outAttempt = att
		outOp = op
		return nil
	})
	return outTask, outAttempt, outOp, err
}

// ResolveTaskPendingOpAtomic updates a pending external operation and its corresponding
// 4-state write intent record atomically after remote/local verification (V2-12, V2-55, V2-67).
func (s *Store) ResolveTaskPendingOpAtomic(
	taskID string,
	opID string,
	expectedVersion *int,
	updatedBy string,
	mut func(*model.PendingExternalOp, *model.ManagedTask, *model.TaskAttempt) error,
) (model.ManagedTask, *model.TaskAttempt, model.PendingExternalOp, error) {
	taskID = strings.TrimSpace(taskID)
	opID = strings.TrimSpace(opID)
	if taskID == "" {
		return model.ManagedTask{}, nil, model.PendingExternalOp{}, ErrNotFound
	}

	var outTask model.ManagedTask
	var outAttempt *model.TaskAttempt
	var outOp model.PendingExternalOp

	err := s.db.Update(func(tx *bbolt.Tx) error {
		bt := tx.Bucket(bucketTasks)
		ba := tx.Bucket(bucketTaskAttempts)
		bi := tx.Bucket(bucketIntents)

		task, ok, err := getJSON[model.ManagedTask](bt, []byte(taskID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if expectedVersion != nil && task.Version != *expectedVersion {
			tCopy := task
			return &VersionConflictError{
				Object:          "task",
				TargetID:        taskID,
				ExpectedVersion: int64(*expectedVersion),
				CurrentVersion:  int64(task.Version),
				Current:         tCopy,
			}
		}

		idx := -1
		for i := range task.PendingOps {
			if opID != "" && task.PendingOps[i].OpID == opID {
				idx = i
				break
			}
			if opID == "" && (task.PendingOps[i].Status == model.PendingOpDispatchedUnverified ||
				task.PendingOps[i].Status == model.PendingOpPendingDispatch ||
				(task.PendingOps[i].LocalProcessActive && !task.PendingOps[i].LocalProcessStopped)) {
				idx = i
				break
			}
		}
		if idx < 0 {
			return ErrNotFound
		}

		op := task.PendingOps[idx]
		var attPtr *model.TaskAttempt
		if op.AttemptID != "" {
			if att, aOK, aErr := getJSON[model.TaskAttempt](ba, []byte(op.AttemptID)); aErr == nil && aOK {
				aCopy := att
				attPtr = &aCopy
			}
		}

		if mut != nil {
			if err := mut(&op, &task, attPtr); err != nil {
				return err
			}
		}

		now := s.now()
		op.UpdatedAt = now
		task.PendingOps[idx] = op

		if op.Status == model.PendingOpVerifiedCreated && strings.TrimSpace(op.ResultRef) != "" {
			if !slices.Contains(task.ReusedArtifacts, op.ResultRef) {
				task.ReusedArtifacts = append(task.ReusedArtifacts, op.ResultRef)
			}
		}

		// Sync write intent ledger status.
		if op.WriteIntentKey != "" && bi != nil {
			if intent, iOK, iErr := getJSON[model.WriteIntentRecord](bi, []byte(op.WriteIntentKey)); iErr == nil && iOK {
				switch op.Status {
				case model.PendingOpVerifiedCreated:
					intent.Status = model.WorkIntentConfirmed
					intent.Evidence = firstNonEmpty(op.ResultRef, op.LastError, "verified_created")
				case model.PendingOpVerifiedNotCreated, model.PendingOpCancelled:
					if intent.Status != model.WorkIntentConfirmed {
						intent.Status = model.WorkIntentCancelled
						intent.Evidence = firstNonEmpty(op.LastError, string(op.Status))
					}
				case model.PendingOpDispatchedUnverified:
					if intent.Status != model.WorkIntentConfirmed && intent.Status != model.WorkIntentCancelled {
						intent.Status = model.WorkIntentDispatchedUnverified
					}
				}
				intent.UpdatedAt = now
				if err := putJSON(bi, []byte(intent.Key), intent); err != nil {
					return err
				}
			}
		}

		if attPtr != nil {
			upsertPendingOp(&attPtr.PendingOps, op)
			if op.LocalProcessStopped {
				attPtr.LocalProcessActive = false
				attPtr.LocalProcessStopped = true
			}
			if op.Status == model.PendingOpVerifiedCreated && strings.TrimSpace(op.ResultRef) != "" {
				if !slices.Contains(attPtr.ArtifactRefs, op.ResultRef) {
					attPtr.ArtifactRefs = append(attPtr.ArtifactRefs, op.ResultRef)
				}
			}
			attPtr.UpdatedAt = now
			if err := putJSON(ba, []byte(attPtr.ID), *attPtr); err != nil {
				return err
			}
			aCopy := *attPtr
			outAttempt = &aCopy
		}

		// Recompute whether any pending op still blocks verification.
		stillBlocked := false
		for _, p := range task.PendingOps {
			if blocked, _ := p.BlocksTakeover(); blocked {
				stillBlocked = true
				break
			}
		}
		if !stillBlocked && task.NeedsVerification &&
			(strings.HasPrefix(task.VerificationReason, "pending_op") ||
				task.VerificationReason == "unknown_outcome_write" ||
				task.VerificationReason == "unverified_external_write" ||
				task.VerificationReason == "old_local_write_not_stopped") {
			task.NeedsVerification = false
			task.VerificationReason = ""
			if task.Status == "needs_verification" {
				task.Status = "in_progress"
			}
		}

		task.AvailableActions = model.ComputeTaskAvailableActions(task)
		if strings.TrimSpace(updatedBy) != "" {
			task.UpdatedBy = strings.TrimSpace(updatedBy)
		}
		task.Version++
		task.UpdatedAt = now
		if err := putJSON(bt, []byte(task.ID), task); err != nil {
			return err
		}
		outTask = task
		outOp = op
		return nil
	})
	return outTask, outAttempt, outOp, err
}

// RecordStaleReceiptAtomic appends a rejected stale/late receipt strictly as read-only
// audit evidence on task without modifying Status, ActiveEpoch, ActiveAttemptID, or
// CompletionNotified (V2-13, V2-53, V2-67).
func (s *Store) RecordStaleReceiptAtomic(taskID string, receipt model.StaleReceiptRecord) (model.ManagedTask, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return model.ManagedTask{}, ErrNotFound
	}
	var out model.ManagedTask
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bt := tx.Bucket(bucketTasks)
		task, ok, err := getJSON[model.ManagedTask](bt, []byte(taskID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		now := s.now()
		if receipt.ReceivedAt.IsZero() {
			receipt.ReceivedAt = now
		}
		receipt.TaskID = task.ID
		if strings.TrimSpace(receipt.ReceiptID) == "" {
			receipt.ReceiptID = fmt.Sprintf("stale-%d-%d", now.UnixNano(), len(task.StaleReceipts)+1)
		}
		task.StaleReceipts = append(task.StaleReceipts, receipt)
		task.UpdatedAt = now
		if err := putJSON(bt, []byte(task.ID), task); err != nil {
			return err
		}
		out = task
		return nil
	})
	return out, err
}

// FindTaskByExternalRef locates a task strictly by the composite key (connection, remote_id)
// so colliding remote numbers such as A/42 and B/42 never resolve to each other (V2-13).
func (s *Store) FindTaskByExternalRef(connection, remoteID string) (model.ManagedTask, bool, error) {
	conn := strings.TrimSpace(connection)
	rid := strings.TrimSpace(remoteID)
	if conn == "" || rid == "" {
		return model.ManagedTask{}, false, nil
	}
	var out model.ManagedTask
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketTasks).ForEach(func(_, v []byte) error {
			var t model.ManagedTask
			if err := json.Unmarshal(v, &t); err != nil {
				return err
			}
			if t.ExternalRef != nil &&
				strings.EqualFold(strings.TrimSpace(t.ExternalRef.Connection), conn) &&
				strings.TrimSpace(t.ExternalRef.RemoteID) == rid {
				out = t
				found = true
			}
			return nil
		})
	})
	return out, found, err
}

func upsertPendingOp(list *[]model.PendingExternalOp, op model.PendingExternalOp) {
	for i := range *list {
		if (*list)[i].OpID == op.OpID {
			(*list)[i] = op
			return
		}
	}
	*list = append(*list, op)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
