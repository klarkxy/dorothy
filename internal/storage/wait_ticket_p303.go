package storage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"go.etcd.io/bbolt"

	"dorothy/internal/model"
)

var (
	// ErrWaitTicketCancelled is returned when attempting to prepare or arm a wait
	// ticket for a task, segment, or ticket that has already been cancelled.
	ErrWaitTicketCancelled = errors.New("storage: wait ticket or waiter is cancelled")
)

// WaitTicketArmResult describes the atomic outcome of ArmWaitTicketAtomic.
type WaitTicketArmResult struct {
	Ticket             model.WaitTicket
	PairedEarlyReceipt bool
	TriggeredWakeup    bool
	AlreadyTerminal    bool
	CancelledBeforeArm bool
}

// WaitResultDeliveryOutcome describes the atomic outcome of DeliverWaitResultAtomic.
type WaitResultDeliveryOutcome struct {
	Ticket             *model.WaitTicket
	EarlyReceipt       *model.WaitEarlyReceipt
	Accepted           bool
	BufferedEarly      bool
	Duplicate          bool
	TriggeredWakeup    bool
	TimedOutOnDelivery bool
	Disposition        model.WaitEvidenceDisposition
	Reason             string
}

// WaitTicketCancelResult describes the atomic outcome of CancelWaitTicketAtomic.
type WaitTicketCancelResult struct {
	Ticket               model.WaitTicket
	Cancelled            bool
	AlreadyCancelled     bool
	AlreadyTerminal      bool
	StoppedPendingResume bool
}

// WaitTicketStartupReconcileReport summarizes startup crash/restart reconciliation
// across all persisted wait tickets (V3-03).
type WaitTicketStartupReconcileReport struct {
	PromotedPendingArm  int
	PairedEarlyReceipts int
	ExpiredOnStartup    int
	CancelledOnStartup  int
	ConfirmedFromDisk   int
	ResetInProgress     int
	PendingResumes      []model.WaitTicket
	PendingJudgments    []model.WaitTicket
}

func loadWaitCountersTx(tx *bbolt.Tx) model.WaitTicketCounters {
	meta := tx.Bucket(bucketMeta)
	if meta == nil {
		return model.WaitTicketCounters{}
	}
	c, ok, err := getJSON[model.WaitTicketCounters](meta, keyWaitTicketCounters)
	if err != nil || !ok {
		return model.WaitTicketCounters{}
	}
	return c
}

func saveWaitCountersTx(tx *bbolt.Tx, c model.WaitTicketCounters, now time.Time) error {
	meta := tx.Bucket(bucketMeta)
	if meta == nil {
		return errors.New("storage: meta bucket missing")
	}
	c.UpdatedAt = now
	return putJSON(meta, keyWaitTicketCounters, c)
}

func ensureWaitBucketsTx(tx *bbolt.Tx) (*bbolt.Bucket, *bbolt.Bucket, *bbolt.Bucket, error) {
	bt, err := tx.CreateBucketIfNotExists(bucketWaitTickets)
	if err != nil {
		return nil, nil, nil, err
	}
	be, err := tx.CreateBucketIfNotExists(bucketWaitEarlyReceipts)
	if err != nil {
		return nil, nil, nil, err
	}
	bj, err := tx.CreateBucketIfNotExists(bucketWaitJudgments)
	if err != nil {
		return nil, nil, nil, err
	}
	return bt, be, bj, nil
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// findRotatedSuccessorSegmentTx follows checkpoint-rotate successor edges
// (ParentSegmentID == curID && ForkTrigger == rotate) from a sealed segment to
// locate the active/paused replacement segment if one exists.
func findRotatedSuccessorSegmentTx(tx *bbolt.Tx, sealedSegID string) (model.SegmentNode, bool) {
	bs := tx.Bucket(bucketSegments)
	if bs == nil || strings.TrimSpace(sealedSegID) == "" {
		return model.SegmentNode{}, false
	}
	all := make([]model.SegmentNode, 0)
	_ = bs.ForEach(func(_, v []byte) error {
		var seg model.SegmentNode
		if err := json.Unmarshal(v, &seg); err == nil {
			all = append(all, seg)
		}
		return nil
	})
	curID := strings.TrimSpace(sealedSegID)
	for hop := 0; hop < 16; hop++ {
		var next *model.SegmentNode
		for i := range all {
			cand := &all[i]
			if cand.ParentSegmentID == curID && cand.ForkTrigger == model.ForkTriggerRotate {
				if next == nil || cand.CreatedAt.After(next.CreatedAt) {
					next = cand
				}
			}
		}
		if next == nil {
			return model.SegmentNode{}, false
		}
		if next.Status == model.SegmentStatusCancelled {
			return model.SegmentNode{}, false
		}
		if next.Status != model.SegmentStatusSealed {
			return *next, true
		}
		curID = next.SegmentID
	}
	return model.SegmentNode{}, false
}

// FindRotatedSuccessorSegment resolves the active/paused checkpoint-rotate
// successor of sealedSegID (if any), used to recover from a crash between
// RestoreOrFallbackSegmentSession and UpdateWaitTicketResumeTargetAtomic.
func (s *Store) FindRotatedSuccessorSegment(sealedSegID string) (model.SegmentNode, bool, error) {
	if s == nil || s.db == nil {
		return model.SegmentNode{}, false, errors.New("storage: store is closed")
	}
	var out model.SegmentNode
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		out, found = findRotatedSuccessorSegmentTx(tx, sealedSegID)
		return nil
	})
	return out, found, err
}

func isWaiterCancelledTx(tx *bbolt.Tx, taskID, segmentID string) (bool, string) {
	if tid := strings.TrimSpace(taskID); tid != "" {
		if bt := tx.Bucket(bucketTasks); bt != nil {
			if task, ok, err := getJSON[model.ManagedTask](bt, []byte(tid)); err == nil && ok {
				if task.Status == "cancelled" {
					return true, "task_cancelled"
				}
			}
		}
	}
	if sid := strings.TrimSpace(segmentID); sid != "" {
		if bs := tx.Bucket(bucketSegments); bs != nil {
			if seg, ok, err := getJSON[model.SegmentNode](bs, []byte(sid)); err == nil && ok {
				if seg.Status == model.SegmentStatusCancelled {
					return true, "segment_cancelled"
				}
				if seg.Status == model.SegmentStatusSealed {
					if _, hasSucc := findRotatedSuccessorSegmentTx(tx, seg.SegmentID); !hasSucc {
						return true, "segment_sealed"
					}
				}
			}
		}
	}
	return false, ""
}

func matchesWakeupCondition(cond model.WaitWakeupCondition, status string, fields map[string]string) (bool, string) {
	if want := strings.TrimSpace(cond.ExpectedStatus); want != "" {
		if !strings.EqualFold(strings.TrimSpace(status), want) {
			return false, fmt.Sprintf("status %q does not match expected %q", strings.TrimSpace(status), want)
		}
	}
	for k, want := range cond.RequiredFields {
		got, ok := fields[k]
		if !ok || strings.TrimSpace(got) != strings.TrimSpace(want) {
			return false, fmt.Sprintf("required field %q expected %q, got %q", k, want, got)
		}
	}
	return true, ""
}

func appendWaitEvidence(ticket *model.WaitTicket, rec model.WaitEvidenceRecord, now time.Time) {
	if rec.ReceivedAt.IsZero() {
		rec.ReceivedAt = now
	}
	if strings.TrimSpace(rec.EvidenceID) == "" {
		rec.EvidenceID = fmt.Sprintf("ev-%s-%03d", ticket.TicketID, len(ticket.Evidence)+1)
	}
	if strings.TrimSpace(rec.TicketID) == "" {
		rec.TicketID = ticket.TicketID
	}
	if strings.TrimSpace(rec.TargetKey) == "" {
		rec.TargetKey = ticket.TargetKey
	}
	rec.Fields = cloneStringMap(rec.Fields)
	ticket.Evidence = append(ticket.Evidence, rec)
}

func saveWaitResponsibilityCheckpointTx(tx *bbolt.Tx, ticket model.WaitTicket, now time.Time) {
	if sid := strings.TrimSpace(ticket.SegmentID); sid != "" {
		if bs := tx.Bucket(bucketSegments); bs != nil {
			if seg, ok, err := getJSON[model.SegmentNode](bs, []byte(sid)); err == nil && ok && !seg.IsTerminal() {
				if seg.Checkpoint == nil {
					seg.Checkpoint = &model.SegmentCheckpoint{
						BranchRef: seg.Ref,
						SegmentID: seg.SegmentID,
					}
				}
				if ticket.TaskID != "" {
					seg.Checkpoint.TaskID = ticket.TaskID
				}
				if ticket.AttemptID != "" {
					seg.Checkpoint.AttemptID = ticket.AttemptID
				}
				if ticket.CheckpointMsgID != "" {
					seg.Checkpoint.LastConfirmedMsgID = ticket.CheckpointMsgID
				}
				if seg.Checkpoint.LastConfirmedMsgID == "" && seg.LastMessageID != "" {
					seg.Checkpoint.LastConfirmedMsgID = seg.LastMessageID
				}
				seg.Checkpoint.UpdatedAt = now
				if ticket.Status == model.WaitTicketStatusArmed {
					seg.WaitingReason = formatWaitTicketReason(ticket)
				}
				seg.UpdatedAt = now
				_ = putJSON(bs, []byte(seg.SegmentID), seg)
			}
		}
	}
	if tid := strings.TrimSpace(ticket.TaskID); tid != "" {
		if bt := tx.Bucket(bucketTasks); bt != nil {
			if task, ok, err := getJSON[model.ManagedTask](bt, []byte(tid)); err == nil && ok {
				if task.Status != "completed" && task.Status != "cancelled" {
					if ticket.Status == model.WaitTicketStatusArmed {
						task.Status = "blocked"
						task.WaitingReason = formatWaitTicketReason(ticket)
						task.AvailableActions = model.ComputeTaskAvailableActions(task)
						task.Version++
						task.UpdatedAt = now
						_ = putJSON(bt, []byte(task.ID), task)
					}
				}
			}
		}
	}
}

func formatWaitTicketReason(ticket model.WaitTicket) string {
	note := strings.TrimSpace(ticket.ResponsibilityNote)
	if note == "" {
		note = strings.TrimSpace(ticket.Condition.Summary)
	}
	if note == "" {
		note = ticket.TargetKey
	}
	if note == "" {
		return "wait_ticket:" + ticket.TicketID
	}
	return fmt.Sprintf("wait_ticket:%s (%s)", ticket.TicketID, note)
}

func collectMatchingEarlyReceiptsTx(be *bbolt.Bucket, ticket model.WaitTicket) ([]model.WaitEarlyReceipt, error) {
	var matched []model.WaitEarlyReceipt
	if be == nil {
		return nil, nil
	}
	err := be.ForEach(func(_, v []byte) error {
		var rec model.WaitEarlyReceipt
		if err := json.Unmarshal(v, &rec); err != nil {
			return err
		}
		if rec.TicketID != "" {
			if rec.TicketID == ticket.TicketID {
				matched = append(matched, rec)
			}
			return nil
		}
		if ticket.TargetKey != "" && rec.TargetKey == ticket.TargetKey {
			matched = append(matched, rec)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(matched, func(i, j int) bool {
		if !matched[i].ReceivedAt.Equal(matched[j].ReceivedAt) {
			return matched[i].ReceivedAt.Before(matched[j].ReceivedAt)
		}
		return comparePrefixedID(matched[i].ID, matched[j].ID, "wer-") < 0
	})
	return matched, nil
}

func pairEarlyReceiptsIntoTicketTx(
	be *bbolt.Bucket,
	ticket *model.WaitTicket,
	counters *model.WaitTicketCounters,
	now time.Time,
) (paired bool, triggeredWakeup bool, err error) {
	matched, err := collectMatchingEarlyReceiptsTx(be, *ticket)
	if err != nil || len(matched) == 0 {
		return false, false, err
	}

	for _, rec := range matched {
		if err := be.Delete([]byte(rec.ID)); err != nil {
			return paired, triggeredWakeup, err
		}

		// If ticket already reached terminal state (e.g. an earlier receipt in the
		// same batch won, or ticket timed out), retain strictly as evidence.
		if ticket.Status.IsTerminal() {
			disp := model.WaitEvidenceLateAfterClose
			reason := fmt.Sprintf("ticket already %s", ticket.Status)
			if ticket.Status == model.WaitTicketStatusCancelled {
				disp = model.WaitEvidenceCancelledTicket
				ticket.LateDeliveries++
				counters.LateReceiptsIgnored++
			} else if ticket.Status == model.WaitTicketStatusTimedOut {
				disp = model.WaitEvidenceExpiredReceipt
				ticket.LateDeliveries++
				counters.ExpiredReceiptsIgnored++
			} else if ticket.Outcome != nil &&
				(rec.ReceiptID == ticket.Outcome.ReceiptID ||
					(rec.TargetVersion == ticket.Outcome.TargetVersion &&
						rec.Status == ticket.Outcome.Status &&
						rec.Payload == ticket.Outcome.Payload &&
						maps.Equal(rec.Fields, ticket.Outcome.Fields))) {
				disp = model.WaitEvidenceDuplicate
				ticket.DuplicateDeliveries++
				counters.DuplicateReceiptsIgnored++
				reason = "duplicate early receipt after authoritative winner"
			} else {
				ticket.LateDeliveries++
				counters.LateReceiptsIgnored++
			}
			appendWaitEvidence(ticket, model.WaitEvidenceRecord{
				ReceiptID:     rec.ReceiptID,
				TicketID:      ticket.TicketID,
				TargetKey:     rec.TargetKey,
				TargetRef:     rec.TargetRef,
				TargetVersion: rec.TargetVersion,
				Status:        rec.Status,
				Summary:       rec.Summary,
				Payload:       rec.Payload,
				Fields:        rec.Fields,
				Disposition:   disp,
				Reason:        reason,
				ReceivedAt:    rec.ReceivedAt,
			}, now)
			continue
		}

		// Check receipt expiry & ticket deadline.
		if (!rec.ExpiresAt.IsZero() && !now.Before(rec.ExpiresAt)) ||
			(!ticket.DeadlineAt.IsZero() && !rec.ReceivedAt.Before(ticket.DeadlineAt)) {
			ticket.StaleDeliveries++
			counters.ExpiredReceiptsIgnored++
			appendWaitEvidence(ticket, model.WaitEvidenceRecord{
				ReceiptID:     rec.ReceiptID,
				TicketID:      ticket.TicketID,
				TargetKey:     rec.TargetKey,
				TargetRef:     rec.TargetRef,
				TargetVersion: rec.TargetVersion,
				Status:        rec.Status,
				Summary:       rec.Summary,
				Payload:       rec.Payload,
				Fields:        rec.Fields,
				Disposition:   model.WaitEvidenceExpiredReceipt,
				Reason:        "early receipt expired before or at deadline",
				ReceivedAt:    rec.ReceivedAt,
			}, now)
			continue
		}

		// Check expected target version binding.
		if wantVer := strings.TrimSpace(ticket.ExpectedTargetVersion); wantVer != "" && strings.TrimSpace(rec.TargetVersion) != wantVer {
			ticket.StaleDeliveries++
			counters.StaleReceiptsIgnored++
			appendWaitEvidence(ticket, model.WaitEvidenceRecord{
				ReceiptID:     rec.ReceiptID,
				TicketID:      ticket.TicketID,
				TargetKey:     rec.TargetKey,
				TargetRef:     rec.TargetRef,
				TargetVersion: rec.TargetVersion,
				Status:        rec.Status,
				Summary:       rec.Summary,
				Payload:       rec.Payload,
				Fields:        rec.Fields,
				Disposition:   model.WaitEvidenceStaleVersion,
				Reason:        fmt.Sprintf("target_version %q does not match expected %q", rec.TargetVersion, wantVer),
				ReceivedAt:    rec.ReceivedAt,
			}, now)
			continue
		}

		// Check structured wakeup condition.
		if okCond, condReason := matchesWakeupCondition(ticket.Condition, rec.Status, rec.Fields); !okCond {
			appendWaitEvidence(ticket, model.WaitEvidenceRecord{
				ReceiptID:     rec.ReceiptID,
				TicketID:      ticket.TicketID,
				TargetKey:     rec.TargetKey,
				TargetRef:     rec.TargetRef,
				TargetVersion: rec.TargetVersion,
				Status:        rec.Status,
				Summary:       rec.Summary,
				Payload:       rec.Payload,
				Fields:        rec.Fields,
				Disposition:   model.WaitEvidenceConditionUnmet,
				Reason:        condReason,
				ReceivedAt:    rec.ReceivedAt,
			}, now)
			continue
		}

		// First valid matching early receipt wins!
		ticket.Status = model.WaitTicketStatusFulfilled
		ticket.ClosedAt = now
		ticket.WakeupID = "wakeup:" + ticket.TicketID
		ticket.WakeupCount = 1
		ticket.ResumeStatus = model.WaitResumePending
		if rec.Ambiguous {
			ticket.PendingJudgmentReason = "ambiguous_receipt"
		}
		ticket.Outcome = &model.WaitOutcome{
			Kind:          model.WaitOutcomeCompleted,
			ReceiptID:     rec.ReceiptID,
			TargetVersion: rec.TargetVersion,
			Status:        rec.Status,
			Summary:       rec.Summary,
			Payload:       rec.Payload,
			Fields:        cloneStringMap(rec.Fields),
			ArtifactRefs:  slices.Clone(rec.ArtifactRefs),
			Ambiguous:     rec.Ambiguous,
			DecidedAt:     now,
			DecidedBy:     firstNonEmpty(rec.Source, "early_receipt_pair"),
		}
		appendWaitEvidence(ticket, model.WaitEvidenceRecord{
			ReceiptID:     rec.ReceiptID,
			TicketID:      ticket.TicketID,
			TargetKey:     rec.TargetKey,
			TargetRef:     rec.TargetRef,
			TargetVersion: rec.TargetVersion,
			Status:        rec.Status,
			Summary:       rec.Summary,
			Payload:       rec.Payload,
			Fields:        rec.Fields,
			Disposition:   model.WaitEvidenceAcceptedWinner,
			Reason:        "paired early receipt atomically on registration",
			ReceivedAt:    rec.ReceivedAt,
		}, now)
		if rec.DuplicateCount > 0 {
			ticket.DuplicateDeliveries += rec.DuplicateCount
			appendWaitEvidence(ticket, model.WaitEvidenceRecord{
				ReceiptID:     rec.ReceiptID,
				TicketID:      ticket.TicketID,
				TargetKey:     rec.TargetKey,
				TargetRef:     rec.TargetRef,
				TargetVersion: rec.TargetVersion,
				Status:        rec.Status,
				Summary:       rec.Summary,
				Disposition:   model.WaitEvidenceDuplicate,
				Reason:        fmt.Sprintf("%d duplicate early receipt(s) coalesced before registration", rec.DuplicateCount),
				ReceivedAt:    rec.UpdatedAt,
			}, now)
		}
		counters.EarlyReceiptsPaired++
		counters.TicketsFulfilled++
		counters.EffectiveWakeups++
		paired = true
		triggeredWakeup = true
	}

	return paired, triggeredWakeup, nil
}

func cancelJudgmentsForTicketTx(bj *bbolt.Bucket, ticketID string, now time.Time) {
	if bj == nil || strings.TrimSpace(ticketID) == "" {
		return
	}
	c := bj.Cursor()
	for k, v := c.First(); k != nil; k, v = c.Next() {
		var j model.WaitPendingJudgment
		if err := json.Unmarshal(v, &j); err != nil {
			continue
		}
		if j.TicketID != ticketID || j.Status == model.WaitJudgmentResolved || j.Status == model.WaitJudgmentCancelled {
			continue
		}
		j.Status = model.WaitJudgmentCancelled
		j.UpdatedAt = now
		_ = putJSON(bj, k, j)
	}
}

func resolveJudgmentsForTicketTx(bj *bbolt.Bucket, ticketID string, counters *model.WaitTicketCounters, now time.Time) {
	if bj == nil || strings.TrimSpace(ticketID) == "" {
		return
	}
	c := bj.Cursor()
	for k, v := c.First(); k != nil; k, v = c.Next() {
		var j model.WaitPendingJudgment
		if err := json.Unmarshal(v, &j); err != nil {
			continue
		}
		if j.TicketID != ticketID || j.Status != model.WaitJudgmentPendingModel {
			continue
		}
		j.Status = model.WaitJudgmentResolved
		j.ResolvedAt = now
		j.UpdatedAt = now
		_ = putJSON(bj, k, j)
		if counters != nil {
			counters.PendingJudgmentsResolved++
		}
	}
}

func transitionTicketToTimedOutTx(
	be *bbolt.Bucket,
	ticket *model.WaitTicket,
	counters *model.WaitTicketCounters,
	now time.Time,
	decidedBy string,
) (triggeredWakeup bool) {
	ticket.Status = model.WaitTicketStatusTimedOut
	ticket.ClosedAt = now
	ticket.Outcome = &model.WaitOutcome{
		Kind:          model.WaitOutcomeTimedOut,
		TargetVersion: ticket.ExpectedTargetVersion,
		Status:        "timed_out",
		Summary:       fmt.Sprintf("wait ticket %s expired at deadline %s", ticket.TicketID, ticket.DeadlineAt.UTC().Format(time.RFC3339)),
		DecidedAt:     now,
		DecidedBy:     firstNonEmpty(decidedBy, "deadline_scheduler"),
	}
	counters.TicketsTimedOut++
	if ticket.Condition.ShouldWakeupOnTimeout() {
		ticket.WakeupID = "wakeup:" + ticket.TicketID
		ticket.WakeupCount = 1
		ticket.ResumeStatus = model.WaitResumePending
		counters.EffectiveWakeups++
		triggeredWakeup = true
	} else {
		ticket.WakeupCount = 0
		ticket.ResumeStatus = model.WaitResumeSkipped
	}

	// Consume any matching early receipts strictly as expired evidence.
	if matched, err := collectMatchingEarlyReceiptsTx(be, *ticket); err == nil {
		for _, rec := range matched {
			_ = be.Delete([]byte(rec.ID))
			ticket.LateDeliveries += 1 + rec.DuplicateCount
			counters.ExpiredReceiptsIgnored++
			appendWaitEvidence(ticket, model.WaitEvidenceRecord{
				ReceiptID:     rec.ReceiptID,
				TicketID:      ticket.TicketID,
				TargetKey:     rec.TargetKey,
				TargetRef:     rec.TargetRef,
				TargetVersion: rec.TargetVersion,
				Status:        rec.Status,
				Summary:       rec.Summary,
				Payload:       rec.Payload,
				Fields:        rec.Fields,
				Disposition:   model.WaitEvidenceExpiredReceipt,
				Reason:        "buffered receipt discarded as evidence after ticket timeout",
				ReceivedAt:    rec.ReceivedAt,
			}, now)
		}
	}
	return triggeredWakeup
}

func transitionTicketToCancelledTx(
	be *bbolt.Bucket,
	bj *bbolt.Bucket,
	ticket *model.WaitTicket,
	counters *model.WaitTicketCounters,
	now time.Time,
	reason string,
	cancelledBy string,
) {
	wasCancelled := ticket.Status == model.WaitTicketStatusCancelled
	ticket.Status = model.WaitTicketStatusCancelled
	ticket.ClosedAt = now
	ticket.WakeupCount = 0
	ticket.ResumeStatus = model.WaitResumeSkipped
	ticket.Outcome = &model.WaitOutcome{
		Kind:          model.WaitOutcomeCancelled,
		TargetVersion: ticket.ExpectedTargetVersion,
		Status:        "cancelled",
		Summary:       firstNonEmpty(reason, "wait cancelled"),
		DecidedAt:     now,
		DecidedBy:     firstNonEmpty(cancelledBy, "core:cancel"),
	}
	if !wasCancelled {
		counters.TicketsCancelled++
	}
	cancelJudgmentsForTicketTx(bj, ticket.TicketID, now)

	// Consume any buffered early receipts strictly as cancelled-ticket evidence
	// so they can never resurrect or pair with a later ticket.
	if matched, err := collectMatchingEarlyReceiptsTx(be, *ticket); err == nil {
		for _, rec := range matched {
			_ = be.Delete([]byte(rec.ID))
			ticket.LateDeliveries += 1 + rec.DuplicateCount
			counters.LateReceiptsIgnored++
			appendWaitEvidence(ticket, model.WaitEvidenceRecord{
				ReceiptID:     rec.ReceiptID,
				TicketID:      ticket.TicketID,
				TargetKey:     rec.TargetKey,
				TargetRef:     rec.TargetRef,
				TargetVersion: rec.TargetVersion,
				Status:        rec.Status,
				Summary:       rec.Summary,
				Payload:       rec.Payload,
				Fields:        rec.Fields,
				Disposition:   model.WaitEvidenceCancelledTicket,
				Reason:        "buffered receipt discarded as evidence because ticket was cancelled",
				ReceivedAt:    rec.ReceivedAt,
			}, now)
		}
	}
}

// PrepareWaitTicketAtomic pre-allocates and persists a WaitTicket in pending_arm
// state ("先发号、后派发") before the caller dispatches the asynchronous external
// check or child task.
func (s *Store) PrepareWaitTicketAtomic(in model.WaitTicket) (model.WaitTicket, error) {
	if s == nil || s.db == nil {
		return model.WaitTicket{}, errors.New("storage: store is closed")
	}
	var out model.WaitTicket
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bt, _, _, err := ensureWaitBucketsTx(tx)
		if err != nil {
			return err
		}
		if cancelled, reason := isWaiterCancelledTx(tx, in.TaskID, in.SegmentID); cancelled {
			return fmt.Errorf("%w (%s)", ErrWaitTicketCancelled, reason)
		}

		now := s.now()
		counters := loadWaitCountersTx(tx)

		ticket := in
		ticket.TicketID = strings.TrimSpace(ticket.TicketID)
		if ticket.TicketID == "" {
			seq, err := nextCounter(tx, keySeqWaitTicket)
			if err != nil {
				return err
			}
			ticket.TicketID = fmt.Sprintf("wt-%04d", seq)
		} else if existing, ok, err := getJSON[model.WaitTicket](bt, []byte(ticket.TicketID)); err != nil {
			return err
		} else if ok {
			if existing.Status == model.WaitTicketStatusCancelled {
				return ErrWaitTicketCancelled
			}
			return ErrAlreadyExists
		}

		ticket.TargetKind = model.NormalizeWaitTargetKind(ticket.TargetKind)
		ticket.TargetRef = strings.TrimSpace(ticket.TargetRef)
		ticket.TargetKey = model.CanonicalWaitTargetKey(ticket.TargetKind, ticket.TargetRef, ticket.TargetKey)
		if ticket.Condition.Kind == "" {
			ticket.Condition.Kind = ticket.TargetKind
		}
		ticket.Condition.RequiredFields = cloneStringMap(ticket.Condition.RequiredFields)
		ticket.Status = model.WaitTicketStatusPendingArm
		ticket.Version = 1
		ticket.CreatedAt = now
		ticket.UpdatedAt = now

		if err := putWaitTicketTx(tx, ticket); err != nil {
			return err
		}
		counters.TicketsPrepared++
		if err := saveWaitCountersTx(tx, counters, now); err != nil {
			return err
		}
		out = ticket
		return nil
	})
	return out, err
}

// ArmWaitTicketAtomic atomically saves the waiter's follow-up responsibility,
// checkpoint, deadline, and wakeup condition in bbolt, and simultaneously pairs
// any early receipt that arrived before registration (zero missed wakeups,
// zero double wakeups). Must commit BEFORE the waiter yields its active turn slot.
func (s *Store) ArmWaitTicketAtomic(in model.WaitTicket) (WaitTicketArmResult, error) {
	if s == nil || s.db == nil {
		return WaitTicketArmResult{}, errors.New("storage: store is closed")
	}
	var res WaitTicketArmResult
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bt, be, bj, err := ensureWaitBucketsTx(tx)
		if err != nil {
			return err
		}
		now := s.now()
		counters := loadWaitCountersTx(tx)

		ticketID := strings.TrimSpace(in.TicketID)
		var ticket model.WaitTicket
		var existed bool
		if ticketID != "" {
			existing, ok, err := getJSON[model.WaitTicket](bt, []byte(ticketID))
			if err != nil {
				return err
			}
			if ok {
				ticket = existing
				existed = true
			}
		}

		if existed {
			if ticket.Status == model.WaitTicketStatusCancelled {
				res = WaitTicketArmResult{
					Ticket:             ticket,
					AlreadyTerminal:    true,
					CancelledBeforeArm: true,
				}
				return nil
			}
			if ticket.Status.IsTerminal() {
				res = WaitTicketArmResult{
					Ticket:          ticket,
					AlreadyTerminal: true,
				}
				return nil
			}
			if ticket.Status == model.WaitTicketStatusArmed {
				// Idempotent re-arm of already armed ticket: check for any pending early receipts.
				paired, trig, pErr := pairEarlyReceiptsIntoTicketTx(be, &ticket, &counters, now)
				if pErr != nil {
					return pErr
				}
				if paired {
					ticket.Version++
					ticket.UpdatedAt = now
					if err := putWaitTicketTx(tx, ticket); err != nil {
						return err
					}
					if err := saveWaitCountersTx(tx, counters, now); err != nil {
						return err
					}
				}
				res = WaitTicketArmResult{
					Ticket:             ticket,
					PairedEarlyReceipt: paired,
					TriggeredWakeup:    trig,
				}
				return nil
			}
			// Merge arm-time fields onto pending_arm ticket.
			mergeWaitTicketFields(&ticket, in)
		} else {
			ticket = in
			if ticketID == "" {
				seq, err := nextCounter(tx, keySeqWaitTicket)
				if err != nil {
					return err
				}
				ticket.TicketID = fmt.Sprintf("wt-%04d", seq)
			} else {
				ticket.TicketID = ticketID
			}
			ticket.CreatedAt = now
		}

		ticket.TargetKind = model.NormalizeWaitTargetKind(ticket.TargetKind)
		ticket.TargetRef = strings.TrimSpace(ticket.TargetRef)
		ticket.TargetKey = model.CanonicalWaitTargetKey(ticket.TargetKind, ticket.TargetRef, ticket.TargetKey)
		if ticket.Condition.Kind == "" {
			ticket.Condition.Kind = ticket.TargetKind
		}
		ticket.Condition.RequiredFields = cloneStringMap(ticket.Condition.RequiredFields)
		ticket.ResponsibilitySavedAt = now
		ticket.ProcessReclaimable = true

		// Guard against waiter already cancelled before arming completed.
		if cancelled, cancelReason := isWaiterCancelledTx(tx, ticket.TaskID, ticket.SegmentID); cancelled {
			transitionTicketToCancelledTx(be, bj, &ticket, &counters, now, cancelReason, "core:arm_guard")
			ticket.Version++
			ticket.UpdatedAt = now
			if err := putWaitTicketTx(tx, ticket); err != nil {
				return err
			}
			if err := saveWaitCountersTx(tx, counters, now); err != nil {
				return err
			}
			res = WaitTicketArmResult{
				Ticket:             ticket,
				AlreadyTerminal:    true,
				CancelledBeforeArm: true,
			}
			return nil
		}

		// Guard against deadline already elapsed at arm time.
		if !ticket.DeadlineAt.IsZero() && !now.Before(ticket.DeadlineAt) {
			trig, waitErr := settleDueWaitTx(tx, be, &ticket, &counters, now, "arm_deadline_elapsed")
			if waitErr != nil {
				return waitErr
			}
			ticket.Version++
			ticket.UpdatedAt = now
			if err := putWaitTicketTx(tx, ticket); err != nil {
				return err
			}
			if err := saveWaitCountersTx(tx, counters, now); err != nil {
				return err
			}
			res = WaitTicketArmResult{
				Ticket:          ticket,
				TriggeredWakeup: trig,
				AlreadyTerminal: true,
			}
			return nil
		}

		ticket.Status = model.WaitTicketStatusArmed
		counters.TicketsArmed++

		// Atomically pair any result that arrived BEFORE registration completed.
		paired, trig, pErr := pairEarlyReceiptsIntoTicketTx(be, &ticket, &counters, now)
		if pErr != nil {
			return pErr
		}

		ticket.Version++
		ticket.UpdatedAt = now
		if err := putWaitTicketTx(tx, ticket); err != nil {
			return err
		}
		saveWaitResponsibilityCheckpointTx(tx, ticket, now)
		if err := saveWaitCountersTx(tx, counters, now); err != nil {
			return err
		}

		res = WaitTicketArmResult{
			Ticket:             ticket,
			PairedEarlyReceipt: paired,
			TriggeredWakeup:    trig,
		}
		return nil
	})
	return res, err
}

func mergeWaitTicketFields(dst *model.WaitTicket, src model.WaitTicket) {
	if v := strings.TrimSpace(src.TaskID); v != "" {
		dst.TaskID = v
	}
	if v := strings.TrimSpace(src.AttemptID); v != "" {
		dst.AttemptID = v
	}
	if src.AttemptEpoch > 0 {
		dst.AttemptEpoch = src.AttemptEpoch
	}
	if v := strings.TrimSpace(src.SegmentID); v != "" {
		dst.SegmentID = v
	}
	if v := strings.TrimSpace(src.BranchRef); v != "" {
		dst.BranchRef = v
	}
	if v := strings.TrimSpace(src.ACPSessionID); v != "" {
		dst.ACPSessionID = v
	}
	if v := strings.TrimSpace(src.WorkspaceID); v != "" {
		dst.WorkspaceID = v
	}
	if src.Harness != "" {
		dst.Harness = src.Harness
	}
	if v := strings.TrimSpace(src.Model); v != "" {
		dst.Model = v
	}
	if src.Priority != 0 {
		dst.Priority = src.Priority
	}
	if src.TargetKind != "" {
		dst.TargetKind = src.TargetKind
	}
	if v := strings.TrimSpace(src.TargetRef); v != "" {
		dst.TargetRef = v
	}
	if v := strings.TrimSpace(src.TargetKey); v != "" {
		dst.TargetKey = v
	}
	if v := strings.TrimSpace(src.ExpectedTargetVersion); v != "" {
		dst.ExpectedTargetVersion = v
	}
	if !src.DeadlineAt.IsZero() {
		dst.DeadlineAt = src.DeadlineAt
	}
	if src.Condition.Kind != "" {
		dst.Condition.Kind = src.Condition.Kind
	}
	if strings.TrimSpace(src.Condition.ExpectedStatus) != "" {
		dst.Condition.ExpectedStatus = strings.TrimSpace(src.Condition.ExpectedStatus)
	}
	if len(src.Condition.RequiredFields) > 0 {
		dst.Condition.RequiredFields = cloneStringMap(src.Condition.RequiredFields)
	}
	if src.Condition.RequireReasoning {
		dst.Condition.RequireReasoning = true
	}
	if src.Condition.WakeupOnTimeout != nil {
		b := *src.Condition.WakeupOnTimeout
		dst.Condition.WakeupOnTimeout = &b
	}
	if strings.TrimSpace(src.Condition.Summary) != "" {
		dst.Condition.Summary = strings.TrimSpace(src.Condition.Summary)
	}
	if v := strings.TrimSpace(src.ResumePromptTemplate); v != "" {
		dst.ResumePromptTemplate = v
	}
	if v := strings.TrimSpace(src.CheckpointMsgID); v != "" {
		dst.CheckpointMsgID = v
	}
	if v := strings.TrimSpace(src.ResponsibilityNote); v != "" {
		dst.ResponsibilityNote = v
	}
}

// MarkWaitTicketSlotYieldedAtomic records that the waiter's active turn slot
// was successfully yielded after responsibility was persisted.
func (s *Store) MarkWaitTicketSlotYieldedAtomic(ticketID string, yieldedAt time.Time) (model.WaitTicket, error) {
	if s == nil || s.db == nil {
		return model.WaitTicket{}, errors.New("storage: store is closed")
	}
	ticketID = strings.TrimSpace(ticketID)
	var out model.WaitTicket
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bt, _, _, err := ensureWaitBucketsTx(tx)
		if err != nil {
			return err
		}
		ticket, ok, err := getJSON[model.WaitTicket](bt, []byte(ticketID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		now := yieldedAt.UTC()
		if now.IsZero() {
			now = s.now()
		}
		counters := loadWaitCountersTx(tx)
		if ticket.SlotYieldedAt.IsZero() {
			ticket.SlotYieldedAt = now
			counters.TicketsYielded++
		}
		ticket.ProcessReclaimable = true
		ticket.Version++
		ticket.UpdatedAt = s.now()
		if err := putWaitTicketTx(tx, ticket); err != nil {
			return err
		}
		if err := saveWaitCountersTx(tx, counters, s.now()); err != nil {
			return err
		}
		out = ticket
		return nil
	})
	return out, err
}

// DeliverWaitResultAtomic atomically correlates an incoming result against its
// WaitTicket (or durably buffers it if arriving before wait registration),
// enforcing strictly one authoritative outcome and retaining duplicate, stale,
// expired, and late deliveries as read-only evidence only.
func (s *Store) DeliverWaitResultAtomic(in model.WaitResultDelivery) (WaitResultDeliveryOutcome, error) {
	if s == nil || s.db == nil {
		return WaitResultDeliveryOutcome{}, errors.New("storage: store is closed")
	}
	var out WaitResultDeliveryOutcome
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bt, be, bj, err := ensureWaitBucketsTx(tx)
		if err != nil {
			return err
		}
		now := s.now()
		recvAt := in.ReceivedAt.UTC()
		if recvAt.IsZero() {
			recvAt = now
		}
		counters := loadWaitCountersTx(tx)

		ticketID := strings.TrimSpace(in.TicketID)
		targetKind := model.NormalizeWaitTargetKind(in.TargetKind)
		targetRef := strings.TrimSpace(in.TargetRef)
		targetKey := model.CanonicalWaitTargetKey(targetKind, targetRef, in.TargetKey)
		receiptID := strings.TrimSpace(in.ReceiptID)
		if receiptID == "" {
			seq, err := nextCounter(tx, keySeqWaitReceipt)
			if err != nil {
				return err
			}
			receiptID = fmt.Sprintf("wrcpt-%04d", seq)
		}

		// Locate target ticket by explicit TicketID first, else by TargetKey.
		var ticket model.WaitTicket
		var found bool
		if ticketID != "" {
			t, ok, err := getJSON[model.WaitTicket](bt, []byte(ticketID))
			if err != nil {
				return err
			}
			if ok {
				ticket = t
				found = true
			}
		} else if targetKey != "" {
			var armedMatches []model.WaitTicket
			var pendingMatches []model.WaitTicket
			var terminalMatches []model.WaitTicket
			if err := bt.ForEach(func(_, v []byte) error {
				var cand model.WaitTicket
				if err := json.Unmarshal(v, &cand); err != nil {
					return err
				}
				if cand.TargetKey != targetKey {
					return nil
				}
				// Filter armed, pending_arm, and terminal TargetKey candidates by version
				// compatibility so an untargeted delivery for a newer version (e.g. v2)
				// arriving before T2 is registered never gets swallowed as stale by an
				// unrelated v1 ticket sharing the same TargetKey.
				wantVer := strings.TrimSpace(cand.ExpectedTargetVersion)
				gotVer := strings.TrimSpace(in.TargetVersion)
				if wantVer != "" && gotVer != "" && wantVer != gotVer {
					return nil
				}
				switch cand.Status {
				case model.WaitTicketStatusArmed:
					armedMatches = append(armedMatches, cand)
				case model.WaitTicketStatusPendingArm:
					pendingMatches = append(pendingMatches, cand)
				default:
					terminalMatches = append(terminalMatches, cand)
				}
				return nil
			}); err != nil {
				return err
			}
			switch {
			case len(armedMatches) > 0:
				sort.Slice(armedMatches, func(i, j int) bool {
					im := armedMatches[i].ExpectedTargetVersion == strings.TrimSpace(in.TargetVersion)
					jm := armedMatches[j].ExpectedTargetVersion == strings.TrimSpace(in.TargetVersion)
					if im != jm {
						return im
					}
					return armedMatches[i].CreatedAt.Before(armedMatches[j].CreatedAt)
				})
				ticket = armedMatches[0]
				found = true
			case len(pendingMatches) > 0:
				sort.Slice(pendingMatches, func(i, j int) bool {
					return pendingMatches[i].CreatedAt.Before(pendingMatches[j].CreatedAt)
				})
				ticket = pendingMatches[0]
				found = true
			case len(terminalMatches) > 0:
				sort.Slice(terminalMatches, func(i, j int) bool {
					if !terminalMatches[i].CreatedAt.Equal(terminalMatches[j].CreatedAt) {
						return terminalMatches[i].CreatedAt.After(terminalMatches[j].CreatedAt)
					}
					return comparePrefixedID(terminalMatches[i].TicketID, terminalMatches[j].TicketID, "wt-") > 0
				})
				ticket = terminalMatches[0]
				found = true
			}
		}

		// Case 2a: If matched ticket is pending_arm, check cancellation and deadline
		// before buffering early receipts so cancelled/expired waits never accumulate orphans.
		if found && ticket.Status == model.WaitTicketStatusPendingArm {
			if cancelled, cancelReason := isWaiterCancelledTx(tx, ticket.TaskID, ticket.SegmentID); cancelled {
				transitionTicketToCancelledTx(be, bj, &ticket, &counters, now, cancelReason, "core:deliver_pending_cancel_guard")
				ticket.LateDeliveries++
				counters.LateReceiptsIgnored++
				appendWaitEvidence(&ticket, model.WaitEvidenceRecord{
					ReceiptID:     receiptID,
					TicketID:      ticket.TicketID,
					TargetKey:     firstNonEmpty(targetKey, ticket.TargetKey),
					TargetRef:     firstNonEmpty(targetRef, ticket.TargetRef),
					TargetVersion: strings.TrimSpace(in.TargetVersion),
					Status:        strings.TrimSpace(in.Status),
					Summary:       strings.TrimSpace(in.Summary),
					Payload:       in.Payload,
					Fields:        in.Fields,
					Disposition:   model.WaitEvidenceCancelledTicket,
					Reason:        "waiter cancelled before arming; receipt retained as evidence only",
					ReceivedAt:    recvAt,
				}, now)
				ticket.Version++
				ticket.UpdatedAt = now
				if err := putWaitTicketTx(tx, ticket); err != nil {
					return err
				}
				if err := saveWaitCountersTx(tx, counters, now); err != nil {
					return err
				}
				tCopy := ticket
				out = WaitResultDeliveryOutcome{
					Ticket:          &tCopy,
					Accepted:        false,
					TriggeredWakeup: false,
					Disposition:     model.WaitEvidenceCancelledTicket,
					Reason:          "waiter cancelled before arming; receipt retained as evidence only",
				}
				return nil
			}
			if !ticket.DeadlineAt.IsZero() && !now.Before(ticket.DeadlineAt) {
				trig, waitErr := settleDueWaitTx(tx, be, &ticket, &counters, now, "pending_arm_deadline_exceeded")
				if waitErr != nil {
					return waitErr
				}
				ticket.LateDeliveries++
				counters.ExpiredReceiptsIgnored++
				appendWaitEvidence(&ticket, model.WaitEvidenceRecord{
					ReceiptID:     receiptID,
					TicketID:      ticket.TicketID,
					TargetKey:     firstNonEmpty(targetKey, ticket.TargetKey),
					TargetRef:     firstNonEmpty(targetRef, ticket.TargetRef),
					TargetVersion: strings.TrimSpace(in.TargetVersion),
					Status:        strings.TrimSpace(in.Status),
					Summary:       strings.TrimSpace(in.Summary),
					Payload:       in.Payload,
					Fields:        in.Fields,
					Disposition:   model.WaitEvidenceExpiredReceipt,
					Reason:        "pending_arm ticket expired before receipt delivery; receipt retained as evidence only",
					ReceivedAt:    recvAt,
				}, now)
				ticket.Version++
				ticket.UpdatedAt = now
				if err := putWaitTicketTx(tx, ticket); err != nil {
					return err
				}
				if err := saveWaitCountersTx(tx, counters, now); err != nil {
					return err
				}
				tCopy := ticket
				out = WaitResultDeliveryOutcome{
					Ticket:             &tCopy,
					Accepted:           false,
					TriggeredWakeup:    trig,
					TimedOutOnDelivery: ticket.Status == model.WaitTicketStatusTimedOut,
					Disposition:        model.WaitEvidenceExpiredReceipt,
					Reason:             "pending_arm ticket expired before receipt delivery; expired receipt retained as evidence only",
				}
				return nil
			}
		}

		// Case 1 & 2: No ticket yet OR ticket is still pending_arm -> buffer durably
		// in bucketWaitEarlyReceipts for exact-once pairing on registration.
		if !found || ticket.Status == model.WaitTicketStatusPendingArm {
			effTicketID := ticketID
			effTargetKey := targetKey
			if found {
				effTicketID = ticket.TicketID
				if effTargetKey == "" {
					effTargetKey = ticket.TargetKey
				}
			}
			if effTicketID == "" && effTargetKey == "" {
				return errors.New("storage: deliver wait result requires ticket_id or target_ref/target_key")
			}

			// Deduplicate identical early receipts before registration.
			var existingDup *model.WaitEarlyReceipt
			if err := be.ForEach(func(_, v []byte) error {
				var cur model.WaitEarlyReceipt
				if err := json.Unmarshal(v, &cur); err != nil {
					return err
				}
				sameCorr := (effTicketID != "" && cur.TicketID == effTicketID) ||
					(effTicketID == "" && cur.TicketID == "" && cur.TargetKey == effTargetKey)
				if !sameCorr {
					return nil
				}
				if (in.ReceiptID != "" && cur.ReceiptID == strings.TrimSpace(in.ReceiptID)) ||
					(cur.TargetVersion == strings.TrimSpace(in.TargetVersion) &&
						cur.Status == strings.TrimSpace(in.Status) &&
						cur.Payload == in.Payload &&
						cur.Summary == strings.TrimSpace(in.Summary) &&
						maps.Equal(cur.Fields, in.Fields)) {
					cCopy := cur
					existingDup = &cCopy
				}
				return nil
			}); err != nil {
				return err
			}

			if existingDup != nil {
				existingDup.DuplicateCount++
				existingDup.UpdatedAt = now
				if err := putJSON(be, []byte(existingDup.ID), *existingDup); err != nil {
					return err
				}
				counters.DuplicateReceiptsIgnored++
				var tPtr *model.WaitTicket
				if found {
					// Account duplicate count strictly once in existingDup.DuplicateCount;
					// pairEarlyReceiptsIntoTicketTx (or cancel/timeout cleanup) applies it
					// atomically when the pending_arm ticket transitions, avoiding double counting.
					tCopy := ticket
					tPtr = &tCopy
				}
				if err := saveWaitCountersTx(tx, counters, now); err != nil {
					return err
				}
				out = WaitResultDeliveryOutcome{
					Ticket:        tPtr,
					EarlyReceipt:  existingDup,
					Accepted:      false,
					BufferedEarly: true,
					Duplicate:     true,
					Disposition:   model.WaitEvidenceDuplicate,
					Reason:        "duplicate early receipt coalesced before registration",
				}
				return nil
			}

			seq, err := nextCounter(tx, keySeqWaitReceipt)
			if err != nil {
				return err
			}
			early := model.WaitEarlyReceipt{
				ID:            fmt.Sprintf("wer-%04d", seq),
				ReceiptID:     receiptID,
				TicketID:      effTicketID,
				TargetKind:    targetKind,
				TargetRef:     targetRef,
				TargetKey:     effTargetKey,
				TargetVersion: strings.TrimSpace(in.TargetVersion),
				Status:        strings.TrimSpace(in.Status),
				Summary:       strings.TrimSpace(in.Summary),
				Payload:       in.Payload,
				Fields:        cloneStringMap(in.Fields),
				ArtifactRefs:  slices.Clone(in.ArtifactRefs),
				Ambiguous:     in.Ambiguous,
				ExpiresAt:     in.ExpiresAt.UTC(),
				Source:        strings.TrimSpace(in.Source),
				ReceivedAt:    recvAt,
				UpdatedAt:     now,
			}
			if err := putJSON(be, []byte(early.ID), early); err != nil {
				return err
			}
			counters.EarlyReceiptsBuffered++

			var tPtr *model.WaitTicket
			if found {
				appendWaitEvidence(&ticket, model.WaitEvidenceRecord{
					ReceiptID:     receiptID,
					TicketID:      ticket.TicketID,
					TargetKey:     effTargetKey,
					TargetRef:     targetRef,
					TargetVersion: early.TargetVersion,
					Status:        early.Status,
					Summary:       early.Summary,
					Payload:       early.Payload,
					Fields:        early.Fields,
					Disposition:   model.WaitEvidenceEarlyBuffered,
					Reason:        "result arrived while ticket pending_arm; buffered for atomic pairing",
					ReceivedAt:    recvAt,
				}, now)
				ticket.Version++
				ticket.UpdatedAt = now
				if err := putWaitTicketTx(tx, ticket); err != nil {
					return err
				}
				tCopy := ticket
				tPtr = &tCopy
			}
			if err := saveWaitCountersTx(tx, counters, now); err != nil {
				return err
			}
			eCopy := early
			out = WaitResultDeliveryOutcome{
				Ticket:        tPtr,
				EarlyReceipt:  &eCopy,
				Accepted:      false,
				BufferedEarly: true,
				Disposition:   model.WaitEvidenceEarlyBuffered,
				Reason:        "result arrived before wait registration completed; buffered durably",
			}
			return nil
		}

		// Case 3: Ticket is already terminal -> record strictly as evidence, 0 wakeups.
		if ticket.Status.IsTerminal() {
			var disp model.WaitEvidenceDisposition
			var reason string
			isDup := false
			switch ticket.Status {
			case model.WaitTicketStatusCancelled:
				disp = model.WaitEvidenceCancelledTicket
				reason = "wait ticket was cancelled; result recorded as evidence only"
				ticket.LateDeliveries++
				counters.LateReceiptsIgnored++
			case model.WaitTicketStatusTimedOut:
				disp = model.WaitEvidenceExpiredReceipt
				reason = "wait ticket already timed out; late result recorded as evidence only"
				ticket.LateDeliveries++
				counters.ExpiredReceiptsIgnored++
			default: // fulfilled
				if ticket.Outcome != nil &&
					((in.ReceiptID != "" && ticket.Outcome.ReceiptID == strings.TrimSpace(in.ReceiptID)) ||
						(ticket.Outcome.TargetVersion == strings.TrimSpace(in.TargetVersion) &&
							ticket.Outcome.Status == strings.TrimSpace(in.Status) &&
							ticket.Outcome.Payload == in.Payload &&
							maps.Equal(ticket.Outcome.Fields, in.Fields))) {
					disp = model.WaitEvidenceDuplicate
					reason = "duplicate delivery for already fulfilled wait ticket"
					ticket.DuplicateDeliveries++
					counters.DuplicateReceiptsIgnored++
					isDup = true
				} else if wantVer := strings.TrimSpace(ticket.ExpectedTargetVersion); wantVer != "" && strings.TrimSpace(in.TargetVersion) != wantVer {
					disp = model.WaitEvidenceStaleVersion
					reason = fmt.Sprintf("stale version %q arrived after ticket fulfilled (expected %q)", in.TargetVersion, wantVer)
					ticket.StaleDeliveries++
					counters.StaleReceiptsIgnored++
				} else {
					disp = model.WaitEvidenceLateAfterClose
					reason = "late competing delivery after authoritative outcome already decided"
					ticket.LateDeliveries++
					counters.LateReceiptsIgnored++
				}
			}
			appendWaitEvidence(&ticket, model.WaitEvidenceRecord{
				ReceiptID:     receiptID,
				TicketID:      ticket.TicketID,
				TargetKey:     firstNonEmpty(targetKey, ticket.TargetKey),
				TargetRef:     firstNonEmpty(targetRef, ticket.TargetRef),
				TargetVersion: strings.TrimSpace(in.TargetVersion),
				Status:        strings.TrimSpace(in.Status),
				Summary:       strings.TrimSpace(in.Summary),
				Payload:       in.Payload,
				Fields:        in.Fields,
				Disposition:   disp,
				Reason:        reason,
				ReceivedAt:    recvAt,
			}, now)
			ticket.Version++
			ticket.UpdatedAt = now
			if err := putWaitTicketTx(tx, ticket); err != nil {
				return err
			}
			if err := saveWaitCountersTx(tx, counters, now); err != nil {
				return err
			}
			tCopy := ticket
			out = WaitResultDeliveryOutcome{
				Ticket:          &tCopy,
				Accepted:        false,
				Duplicate:       isDup,
				TriggeredWakeup: false,
				Disposition:     disp,
				Reason:          reason,
			}
			return nil
		}

		// Case 4: Ticket is armed.
		// Guard A: Check if waiter task/segment was cancelled externally.
		if cancelled, cancelReason := isWaiterCancelledTx(tx, ticket.TaskID, ticket.SegmentID); cancelled {
			transitionTicketToCancelledTx(be, bj, &ticket, &counters, now, cancelReason, "core:deliver_cancel_guard")
			ticket.LateDeliveries++
			counters.LateReceiptsIgnored++
			appendWaitEvidence(&ticket, model.WaitEvidenceRecord{
				ReceiptID:     receiptID,
				TicketID:      ticket.TicketID,
				TargetKey:     firstNonEmpty(targetKey, ticket.TargetKey),
				TargetRef:     firstNonEmpty(targetRef, ticket.TargetRef),
				TargetVersion: strings.TrimSpace(in.TargetVersion),
				Status:        strings.TrimSpace(in.Status),
				Summary:       strings.TrimSpace(in.Summary),
				Payload:       in.Payload,
				Fields:        in.Fields,
				Disposition:   model.WaitEvidenceCancelledTicket,
				Reason:        "waiter cancelled before delivery; receipt retained as evidence only",
				ReceivedAt:    recvAt,
			}, now)
			ticket.Version++
			ticket.UpdatedAt = now
			if err := putWaitTicketTx(tx, ticket); err != nil {
				return err
			}
			if err := saveWaitCountersTx(tx, counters, now); err != nil {
				return err
			}
			tCopy := ticket
			out = WaitResultDeliveryOutcome{
				Ticket:          &tCopy,
				Accepted:        false,
				TriggeredWakeup: false,
				Disposition:     model.WaitEvidenceCancelledTicket,
				Reason:          "waiter cancelled; receipt retained as evidence only",
			}
			return nil
		}

		// Guard B: Deadline already elapsed before/at delivery -> timeout wins; late receipt is evidence only!
		if !ticket.DeadlineAt.IsZero() && !now.Before(ticket.DeadlineAt) {
			trig, waitErr := settleDueWaitTx(tx, be, &ticket, &counters, now, "deadline_exceeded_before_receipt")
			if waitErr != nil {
				return waitErr
			}
			ticket.LateDeliveries++
			counters.ExpiredReceiptsIgnored++
			appendWaitEvidence(&ticket, model.WaitEvidenceRecord{
				ReceiptID:     receiptID,
				TicketID:      ticket.TicketID,
				TargetKey:     firstNonEmpty(targetKey, ticket.TargetKey),
				TargetRef:     firstNonEmpty(targetRef, ticket.TargetRef),
				TargetVersion: strings.TrimSpace(in.TargetVersion),
				Status:        strings.TrimSpace(in.Status),
				Summary:       strings.TrimSpace(in.Summary),
				Payload:       in.Payload,
				Fields:        in.Fields,
				Disposition:   model.WaitEvidenceExpiredReceipt,
				Reason:        "receipt arrived at or after ticket deadline; recorded as late evidence",
				ReceivedAt:    recvAt,
			}, now)
			ticket.Version++
			ticket.UpdatedAt = now
			if err := putWaitTicketTx(tx, ticket); err != nil {
				return err
			}
			if err := saveWaitCountersTx(tx, counters, now); err != nil {
				return err
			}
			tCopy := ticket
			out = WaitResultDeliveryOutcome{
				Ticket:             &tCopy,
				Accepted:           false,
				TriggeredWakeup:    trig,
				TimedOutOnDelivery: ticket.Status == model.WaitTicketStatusTimedOut,
				Disposition:        model.WaitEvidenceExpiredReceipt,
				Reason:             "ticket deadline already elapsed; expired receipt retained as evidence only",
			}
			return nil
		}

		// Guard C: Explicit receipt expiry timestamp.
		if !in.ExpiresAt.IsZero() && !now.Before(in.ExpiresAt) {
			ticket.StaleDeliveries++
			counters.ExpiredReceiptsIgnored++
			appendWaitEvidence(&ticket, model.WaitEvidenceRecord{
				ReceiptID:     receiptID,
				TicketID:      ticket.TicketID,
				TargetKey:     firstNonEmpty(targetKey, ticket.TargetKey),
				TargetRef:     firstNonEmpty(targetRef, ticket.TargetRef),
				TargetVersion: strings.TrimSpace(in.TargetVersion),
				Status:        strings.TrimSpace(in.Status),
				Summary:       strings.TrimSpace(in.Summary),
				Payload:       in.Payload,
				Fields:        in.Fields,
				Disposition:   model.WaitEvidenceExpiredReceipt,
				Reason:        "receipt expired before delivery; wait remains armed",
				ReceivedAt:    recvAt,
			}, now)
			ticket.Version++
			ticket.UpdatedAt = now
			if err := putWaitTicketTx(tx, ticket); err != nil {
				return err
			}
			if err := saveWaitCountersTx(tx, counters, now); err != nil {
				return err
			}
			tCopy := ticket
			out = WaitResultDeliveryOutcome{
				Ticket:          &tCopy,
				Accepted:        false,
				TriggeredWakeup: false,
				Disposition:     model.WaitEvidenceExpiredReceipt,
				Reason:          "expired receipt recorded as evidence only",
			}
			return nil
		}

		// Guard D: Expected target version check.
		if wantVer := strings.TrimSpace(ticket.ExpectedTargetVersion); wantVer != "" && strings.TrimSpace(in.TargetVersion) != wantVer {
			ticket.StaleDeliveries++
			counters.StaleReceiptsIgnored++
			reason := fmt.Sprintf("target_version %q does not match expected %q", strings.TrimSpace(in.TargetVersion), wantVer)
			appendWaitEvidence(&ticket, model.WaitEvidenceRecord{
				ReceiptID:     receiptID,
				TicketID:      ticket.TicketID,
				TargetKey:     firstNonEmpty(targetKey, ticket.TargetKey),
				TargetRef:     firstNonEmpty(targetRef, ticket.TargetRef),
				TargetVersion: strings.TrimSpace(in.TargetVersion),
				Status:        strings.TrimSpace(in.Status),
				Summary:       strings.TrimSpace(in.Summary),
				Payload:       in.Payload,
				Fields:        in.Fields,
				Disposition:   model.WaitEvidenceStaleVersion,
				Reason:        reason,
				ReceivedAt:    recvAt,
			}, now)
			ticket.Version++
			ticket.UpdatedAt = now
			if err := putWaitTicketTx(tx, ticket); err != nil {
				return err
			}
			if err := saveWaitCountersTx(tx, counters, now); err != nil {
				return err
			}
			tCopy := ticket
			out = WaitResultDeliveryOutcome{
				Ticket:          &tCopy,
				Accepted:        false,
				TriggeredWakeup: false,
				Disposition:     model.WaitEvidenceStaleVersion,
				Reason:          reason,
			}
			return nil
		}

		// Guard E: Structured wakeup condition check.
		if okCond, condReason := matchesWakeupCondition(ticket.Condition, in.Status, in.Fields); !okCond {
			appendWaitEvidence(&ticket, model.WaitEvidenceRecord{
				ReceiptID:     receiptID,
				TicketID:      ticket.TicketID,
				TargetKey:     firstNonEmpty(targetKey, ticket.TargetKey),
				TargetRef:     firstNonEmpty(targetRef, ticket.TargetRef),
				TargetVersion: strings.TrimSpace(in.TargetVersion),
				Status:        strings.TrimSpace(in.Status),
				Summary:       strings.TrimSpace(in.Summary),
				Payload:       in.Payload,
				Fields:        in.Fields,
				Disposition:   model.WaitEvidenceConditionUnmet,
				Reason:        condReason,
				ReceivedAt:    recvAt,
			}, now)
			ticket.Version++
			ticket.UpdatedAt = now
			if err := putWaitTicketTx(tx, ticket); err != nil {
				return err
			}
			tCopy := ticket
			out = WaitResultDeliveryOutcome{
				Ticket:          &tCopy,
				Accepted:        false,
				TriggeredWakeup: false,
				Disposition:     model.WaitEvidenceConditionUnmet,
				Reason:          condReason,
			}
			return nil
		}

		fulfillWait(&ticket, &counters, in, receiptID, targetKey, targetRef, recvAt, now)
		ticket.Version++
		ticket.UpdatedAt = now

		if err := putWaitTicketTx(tx, ticket); err != nil {
			return err
		}
		if err := saveWaitCountersTx(tx, counters, now); err != nil {
			return err
		}
		tCopy := ticket
		out = WaitResultDeliveryOutcome{
			Ticket:          &tCopy,
			Accepted:        true,
			TriggeredWakeup: true,
			Disposition:     model.WaitEvidenceAcceptedWinner,
			Reason:          "authoritative matching result accepted",
		}
		return nil
	})
	return out, err
}

// ExpireDueWaitTicketsAtomic atomically transitions all open wait tickets whose
// DeadlineAt <= now into timed_out (or cancelled if their waiter was cancelled).
func (s *Store) ExpireDueWaitTicketsAtomic(now time.Time) ([]model.WaitTicket, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("storage: store is closed")
	}
	if now.IsZero() {
		now = s.now()
	}
	now = now.UTC()
	cutoff := encodeTimeKey(now)

	var hasDue bool
	if err := s.db.View(func(tx *bbolt.Tx) error {
		idx := tx.Bucket(bucketIdxWaitTicketsDeadline)
		if idx == nil {
			return nil
		}
		c := idx.Cursor()
		for k, _ := c.First(); k != nil; k, _ = c.Next() {
			if len(k) < timeKeyLen {
				continue
			}
			if bytes.Compare(k[:timeKeyLen], cutoff[:]) <= 0 {
				hasDue = true
			}
			break
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if !hasDue {
		return nil, nil
	}

	var expired []model.WaitTicket
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bt, be, bj, err := ensureWaitBucketsTx(tx)
		if err != nil {
			return err
		}
		idx, err := ensureBucketTx(tx, bucketIdxWaitTicketsDeadline)
		if err != nil {
			return err
		}
		counters := loadWaitCountersTx(tx)
		changed := false

		var openDue []model.WaitTicket
		c := idx.Cursor()
		for k, _ := c.First(); k != nil; k, _ = c.Next() {
			if len(k) < timeKeyLen {
				continue
			}
			if bytes.Compare(k[:timeKeyLen], cutoff[:]) > 0 {
				break
			}
			v := bt.Get(k[timeKeyLen:])
			if v == nil {
				continue
			}
			var t model.WaitTicket
			if err := json.Unmarshal(v, &t); err != nil {
				return err
			}
			if !t.Status.IsOpen() {
				continue
			}
			if !t.DeadlineAt.IsZero() && !now.Before(t.DeadlineAt) {
				openDue = append(openDue, t)
			}
		}

		for _, t := range openDue {
			if cancelled, cancelReason := isWaiterCancelledTx(tx, t.TaskID, t.SegmentID); cancelled {
				transitionTicketToCancelledTx(be, bj, &t, &counters, now, cancelReason, "core:deadline_cancel_guard")
			} else {
				if _, err := settleDueWaitTx(tx, be, &t, &counters, now, "deadline_scheduler"); err != nil {
					return err
				}
				expired = append(expired, t)
			}
			t.Version++
			t.UpdatedAt = now
			if err := putWaitTicketTx(tx, t); err != nil {
				return err
			}
			changed = true
		}

		if changed {
			if err := saveWaitCountersTx(tx, counters, now); err != nil {
				return err
			}
		}
		return nil
	})
	sort.Slice(expired, func(i, j int) bool {
		return comparePrefixedID(expired[i].TicketID, expired[j].TicketID, "wt-") < 0
	})
	return expired, err
}

// CancelWaitTicketAtomic atomically cancels an open wait ticket (or stops any
// unstarted pending resume if a terminal outcome already committed before cancel).
// Cancelled waits NEVER resurrect across restarts or late receipts.
func (s *Store) CancelWaitTicketAtomic(ticketID, reason, cancelledBy string) (WaitTicketCancelResult, error) {
	if s == nil || s.db == nil {
		return WaitTicketCancelResult{}, errors.New("storage: store is closed")
	}
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" {
		return WaitTicketCancelResult{}, ErrNotFound
	}
	var res WaitTicketCancelResult
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bt, be, bj, err := ensureWaitBucketsTx(tx)
		if err != nil {
			return err
		}
		ticket, ok, err := getJSON[model.WaitTicket](bt, []byte(ticketID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		now := s.now()
		counters := loadWaitCountersTx(tx)

		if ticket.Status == model.WaitTicketStatusCancelled {
			cancelJudgmentsForTicketTx(bj, ticket.TicketID, now)
			res = WaitTicketCancelResult{
				Ticket:           ticket,
				AlreadyCancelled: true,
				AlreadyTerminal:  true,
			}
			return nil
		}

		if ticket.Status.IsTerminal() {
			stopped := false
			if ticket.ResumeStatus == model.WaitResumePending ||
				ticket.ResumeStatus == model.WaitResumePendingJudgment ||
				ticket.ResumeStatus == model.WaitResumeInProgress {
				ticket.ResumeStatus = model.WaitResumeSkipped
				cancelJudgmentsForTicketTx(bj, ticket.TicketID, now)
				ticket.Version++
				ticket.UpdatedAt = now
				if err := putWaitTicketTx(tx, ticket); err != nil {
					return err
				}
				clearTaskWaitReasonTx(tx, ticket.TaskID, ticket.TicketID, ticket.PendingJudgmentID, now)
				clearSegmentWaitReasonTx(tx, ticket.SegmentID, ticket.TicketID, now)
				if ticket.ResumeSegmentID != "" && ticket.ResumeSegmentID != ticket.SegmentID {
					clearSegmentWaitReasonTx(tx, ticket.ResumeSegmentID, ticket.TicketID, now)
				}
				if err := saveWaitCountersTx(tx, counters, now); err != nil {
					return err
				}
				stopped = true
			}
			res = WaitTicketCancelResult{
				Ticket:               ticket,
				Cancelled:            false,
				AlreadyTerminal:      true,
				StoppedPendingResume: stopped,
			}
			return nil
		}

		transitionTicketToCancelledTx(be, bj, &ticket, &counters, now, reason, cancelledBy)
		ticket.Version++
		ticket.UpdatedAt = now
		if err := putWaitTicketTx(tx, ticket); err != nil {
			return err
		}
		clearTaskWaitReasonTx(tx, ticket.TaskID, ticket.TicketID, ticket.PendingJudgmentID, now)
		clearSegmentWaitReasonTx(tx, ticket.SegmentID, ticket.TicketID, now)
		if ticket.ResumeSegmentID != "" && ticket.ResumeSegmentID != ticket.SegmentID {
			clearSegmentWaitReasonTx(tx, ticket.ResumeSegmentID, ticket.TicketID, now)
		}
		if err := saveWaitCountersTx(tx, counters, now); err != nil {
			return err
		}
		res = WaitTicketCancelResult{
			Ticket:    ticket,
			Cancelled: true,
		}
		return nil
	})
	return res, err
}

// CancelWaitTicketsByOwnerAtomic cancels all open wait tickets (and stops unstarted
// pending resumes) owned by taskID or segmentID.
func (s *Store) CancelWaitTicketsByOwnerAtomic(taskID, segmentID, reason, cancelledBy string) ([]model.WaitTicket, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("storage: store is closed")
	}
	tid := strings.TrimSpace(taskID)
	sid := strings.TrimSpace(segmentID)
	if tid == "" && sid == "" {
		return nil, nil
	}
	var affected []model.WaitTicket
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bt, be, bj, err := ensureWaitBucketsTx(tx)
		if err != nil {
			return err
		}
		now := s.now()
		counters := loadWaitCountersTx(tx)
		changed := false

		var matches []model.WaitTicket
		if err := bt.ForEach(func(_, v []byte) error {
			var t model.WaitTicket
			if err := json.Unmarshal(v, &t); err != nil {
				return err
			}
			if (tid != "" && t.TaskID == tid) || (sid != "" && (t.SegmentID == sid || t.ResumeSegmentID == sid)) {
				matches = append(matches, t)
			}
			return nil
		}); err != nil {
			return err
		}

		for _, t := range matches {
			if t.Status.IsOpen() {
				transitionTicketToCancelledTx(be, bj, &t, &counters, now, reason, cancelledBy)
				t.Version++
				t.UpdatedAt = now
				if err := putWaitTicketTx(tx, t); err != nil {
					return err
				}
				clearTaskWaitReasonTx(tx, t.TaskID, t.TicketID, t.PendingJudgmentID, now)
				clearSegmentWaitReasonTx(tx, t.SegmentID, t.TicketID, now)
				if t.ResumeSegmentID != "" && t.ResumeSegmentID != t.SegmentID {
					clearSegmentWaitReasonTx(tx, t.ResumeSegmentID, t.TicketID, now)
				}
				affected = append(affected, t)
				changed = true
			} else if t.ResumeStatus == model.WaitResumePending ||
				t.ResumeStatus == model.WaitResumePendingJudgment ||
				t.ResumeStatus == model.WaitResumeInProgress {
				t.ResumeStatus = model.WaitResumeSkipped
				cancelJudgmentsForTicketTx(bj, t.TicketID, now)
				t.Version++
				t.UpdatedAt = now
				if err := putWaitTicketTx(tx, t); err != nil {
					return err
				}
				clearTaskWaitReasonTx(tx, t.TaskID, t.TicketID, t.PendingJudgmentID, now)
				clearSegmentWaitReasonTx(tx, t.SegmentID, t.TicketID, now)
				if t.ResumeSegmentID != "" && t.ResumeSegmentID != t.SegmentID {
					clearSegmentWaitReasonTx(tx, t.ResumeSegmentID, t.TicketID, now)
				}
				affected = append(affected, t)
				changed = true
			}
		}

		if changed {
			if err := saveWaitCountersTx(tx, counters, now); err != nil {
				return err
			}
		}
		return nil
	})
	return affected, err
}

func clearSegmentWaitReasonTx(tx *bbolt.Tx, segmentID, ticketID string, now time.Time) {
	if sid := strings.TrimSpace(segmentID); sid != "" {
		if bSegs := tx.Bucket(bucketSegments); bSegs != nil {
			if seg, sOK, sErr := getJSON[model.SegmentNode](bSegs, []byte(sid)); sErr == nil && sOK && !seg.IsTerminal() {
				if strings.Contains(seg.WaitingReason, ticketID) {
					seg.WaitingReason = ""
					seg.UpdatedAt = now
					_ = putJSON(bSegs, []byte(seg.SegmentID), seg)
				}
			}
		}
	}
}

func clearTaskWaitReasonTx(tx *bbolt.Tx, taskID, ticketID, pendingJudgmentID string, now time.Time) {
	if tid := strings.TrimSpace(taskID); tid != "" {
		if bt := tx.Bucket(bucketTasks); bt != nil {
			if task, ok, err := getJSON[model.ManagedTask](bt, []byte(tid)); err == nil && ok {
				matchesTicket := ticketID != "" && strings.Contains(task.WaitingReason, ticketID)
				matchesJudgment := pendingJudgmentID != "" && strings.Contains(task.WaitingReason, pendingJudgmentID)
				if matchesTicket || matchesJudgment {
					task.WaitingReason = ""
					if task.Status == "blocked" || task.Status == "waiting_judge" {
						task.Status = "in_progress"
					}
					task.AvailableActions = model.ComputeTaskAvailableActions(task)
					task.Version++
					task.UpdatedAt = now
					_ = putJSON(bt, []byte(task.ID), task)
				}
			}
		}
	}
}

// ClaimWaitTicketResumeAtomic atomically claims the single post-wakeup resume
// execution for ticketID (guarded by WakeupID and live cancellation checks).
// Returns claimed=false if already claimed, completed, skipped, or cancelled.
func (s *Store) ClaimWaitTicketResumeAtomic(ticketID, wakeupID string) (model.WaitTicket, bool, error) {
	if s == nil || s.db == nil {
		return model.WaitTicket{}, false, errors.New("storage: store is closed")
	}
	ticketID = strings.TrimSpace(ticketID)
	wakeupID = strings.TrimSpace(wakeupID)
	var out model.WaitTicket
	var claimed bool
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bt, _, bj, err := ensureWaitBucketsTx(tx)
		if err != nil {
			return err
		}
		ticket, ok, err := getJSON[model.WaitTicket](bt, []byte(ticketID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		now := s.now()
		if ticket.Status != model.WaitTicketStatusFulfilled && ticket.Status != model.WaitTicketStatusTimedOut {
			out = ticket
			return nil
		}
		if wakeupID != "" && ticket.WakeupID != wakeupID {
			out = ticket
			return nil
		}
		if ticket.ResumeStatus != model.WaitResumePending && ticket.ResumeStatus != model.WaitResumePendingJudgment {
			out = ticket
			return nil
		}
		if cancelled, _ := isWaiterCancelledTx(tx, ticket.TaskID, firstNonEmpty(ticket.ResumeSegmentID, ticket.SegmentID)); cancelled {
			ticket.ResumeStatus = model.WaitResumeSkipped
			cancelJudgmentsForTicketTx(bj, ticket.TicketID, now)
			clearTaskWaitReasonTx(tx, ticket.TaskID, ticket.TicketID, ticket.PendingJudgmentID, now)
			clearSegmentWaitReasonTx(tx, ticket.SegmentID, ticket.TicketID, now)
			ticket.Version++
			ticket.UpdatedAt = now
			if err := putWaitTicketTx(tx, ticket); err != nil {
				return err
			}
			out = ticket
			return nil
		}

		counters := loadWaitCountersTx(tx)
		ticket.ResumeStatus = model.WaitResumeInProgress
		ticket.Version++
		ticket.UpdatedAt = now
		counters.ResumeTurnsAttempted++
		if err := putWaitTicketTx(tx, ticket); err != nil {
			return err
		}
		if err := saveWaitCountersTx(tx, counters, now); err != nil {
			return err
		}
		out = ticket
		claimed = true
		return nil
	})
	return out, claimed, err
}

// ParkWaitTicketPendingJudgmentAtomic preserves a woken ticket's follow-up
// responsibility in bucketWaitJudgments when no model is available (or when
// model invocation is blocked/unauthenticated), without dropping responsibility
// or executing any fabricated turn.
func (s *Store) ParkWaitTicketPendingJudgmentAtomic(ticketID, reason, detail string) (model.WaitTicket, model.WaitPendingJudgment, error) {
	if s == nil || s.db == nil {
		return model.WaitTicket{}, model.WaitPendingJudgment{}, errors.New("storage: store is closed")
	}
	ticketID = strings.TrimSpace(ticketID)
	var outTicket model.WaitTicket
	var outJudgment model.WaitPendingJudgment
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bt, _, bj, err := ensureWaitBucketsTx(tx)
		if err != nil {
			return err
		}
		ticket, ok, err := getJSON[model.WaitTicket](bt, []byte(ticketID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		now := s.now()
		counters := loadWaitCountersTx(tx)

		if ticket.Status == model.WaitTicketStatusCancelled || ticket.ResumeStatus == model.WaitResumeCompleted || ticket.ResumeStatus == model.WaitResumeSkipped {
			outTicket = ticket
			return nil
		}

		var judgment model.WaitPendingJudgment
		created := false
		if ticket.PendingJudgmentID != "" {
			if existing, jOK, jErr := getJSON[model.WaitPendingJudgment](bj, []byte(ticket.PendingJudgmentID)); jErr == nil && jOK {
				judgment = existing
			}
		}
		if judgment.ID == "" {
			seq, err := nextCounter(tx, keySeqWaitJudgment)
			if err != nil {
				return err
			}
			judgment.ID = fmt.Sprintf("wjudg-%04d", seq)
			judgment.CreatedAt = now
			created = true
		}
		judgment.TicketID = ticket.TicketID
		judgment.TaskID = ticket.TaskID
		judgment.AttemptID = ticket.AttemptID
		judgment.SegmentID = ticket.SegmentID
		judgment.WakeupID = ticket.WakeupID
		if ticket.Outcome != nil {
			judgment.OutcomeKind = ticket.Outcome.Kind
			judgment.TargetVersion = ticket.Outcome.TargetVersion
			judgment.Summary = ticket.Outcome.Summary
		}
		judgment.TargetKey = ticket.TargetKey
		judgment.Reason = firstNonEmpty(reason, "model_unavailable")
		judgment.Detail = strings.TrimSpace(detail)
		judgment.Status = model.WaitJudgmentPendingModel
		judgment.UpdatedAt = now

		if err := putJSON(bj, []byte(judgment.ID), judgment); err != nil {
			return err
		}
		if created {
			counters.PendingJudgmentsCreated++
		}

		ticket.ResumeStatus = model.WaitResumePendingJudgment
		ticket.ResumeMethod = "pending_judgment"
		ticket.PendingJudgmentID = judgment.ID
		ticket.PendingJudgmentReason = judgment.Reason
		appendWaitEvidence(&ticket, model.WaitEvidenceRecord{
			TicketID:      ticket.TicketID,
			TargetKey:     ticket.TargetKey,
			TargetRef:     ticket.TargetRef,
			TargetVersion: judgment.TargetVersion,
			Status:        string(model.WaitResumePendingJudgment),
			Summary:       judgment.Summary,
			Disposition:   model.WaitEvidencePendingJudgment,
			Reason:        firstNonEmpty(judgment.Detail, judgment.Reason),
			ReceivedAt:    now,
		}, now)
		ticket.Version++
		ticket.UpdatedAt = now
		if err := putWaitTicketTx(tx, ticket); err != nil {
			return err
		}

		if tid := strings.TrimSpace(ticket.TaskID); tid != "" {
			if bTasks := tx.Bucket(bucketTasks); bTasks != nil {
				if task, tOK, tErr := getJSON[model.ManagedTask](bTasks, []byte(tid)); tErr == nil && tOK && task.Status != "completed" && task.Status != "cancelled" {
					task.Status = "waiting_judge"
					task.WaitingReason = fmt.Sprintf("pending_judgment:%s (%s)", judgment.ID, judgment.Reason)
					task.AvailableActions = model.ComputeTaskAvailableActions(task)
					task.Version++
					task.UpdatedAt = now
					_ = putJSON(bTasks, []byte(task.ID), task)
				}
			}
		}

		if err := saveWaitCountersTx(tx, counters, now); err != nil {
			return err
		}
		outTicket = ticket
		outJudgment = judgment
		return nil
	})
	return outTicket, outJudgment, err
}

// UpdateWaitTicketResumeTargetAtomic durably records the resolved resume
// segment ID and method (e.g. after checkpoint_rotate) before running the
// resumed turn so crash recovery can inspect the rotated segment on disk.
func (s *Store) UpdateWaitTicketResumeTargetAtomic(ticketID, resumeSegmentID, resumeMethod string) error {
	if s == nil || s.db == nil {
		return errors.New("storage: store is closed")
	}
	return s.db.Update(func(tx *bbolt.Tx) error {
		bt, _, _, err := ensureWaitBucketsTx(tx)
		if err != nil {
			return err
		}
		ticket, ok, err := getJSON[model.WaitTicket](bt, []byte(strings.TrimSpace(ticketID)))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if s := strings.TrimSpace(resumeSegmentID); s != "" {
			ticket.ResumeSegmentID = s
		}
		if m := strings.TrimSpace(resumeMethod); m != "" {
			ticket.ResumeMethod = m
		}
		ticket.UpdatedAt = s.now()
		return putWaitTicketTx(tx, ticket)
	})
}

// RevertWaitTicketResumeAtomic returns an interrupted in_progress resume back
// to targetStatus (pending, pending_judgment, or skipped). It never overwrites
// an already-skipped or already-completed ticket.
func (s *Store) RevertWaitTicketResumeAtomic(ticketID string, targetStatus model.WaitResumeStatus) (model.WaitTicket, error) {
	if s == nil || s.db == nil {
		return model.WaitTicket{}, errors.New("storage: store is closed")
	}
	if targetStatus == "" {
		targetStatus = model.WaitResumePending
	}
	var out model.WaitTicket
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bt, _, bj, err := ensureWaitBucketsTx(tx)
		if err != nil {
			return err
		}
		ticket, ok, err := getJSON[model.WaitTicket](bt, []byte(strings.TrimSpace(ticketID)))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if ticket.ResumeStatus != model.WaitResumeInProgress {
			out = ticket
			return nil
		}
		now := s.now()
		ticket.ResumeStatus = targetStatus
		if targetStatus == model.WaitResumeSkipped {
			cancelJudgmentsForTicketTx(bj, ticket.TicketID, now)
			clearTaskWaitReasonTx(tx, ticket.TaskID, ticket.TicketID, ticket.PendingJudgmentID, now)
			clearSegmentWaitReasonTx(tx, ticket.SegmentID, ticket.TicketID, now)
			if ticket.ResumeSegmentID != "" && ticket.ResumeSegmentID != ticket.SegmentID {
				clearSegmentWaitReasonTx(tx, ticket.ResumeSegmentID, ticket.TicketID, now)
			}
		}
		ticket.Version++
		ticket.UpdatedAt = now
		if err := putWaitTicketTx(tx, ticket); err != nil {
			return err
		}
		out = ticket
		return nil
	})
	return out, err
}

// RevertWaitTicketResumeToPendingAtomic returns an interrupted in_progress resume
// back to pending (e.g. during graceful Engine shutdown before the turn finished)
// or marks it skipped if the waiter was cancelled.
func (s *Store) RevertWaitTicketResumeToPendingAtomic(ticketID string, markSkipped bool) (model.WaitTicket, error) {
	target := model.WaitResumePending
	if markSkipped {
		target = model.WaitResumeSkipped
	}
	return s.RevertWaitTicketResumeAtomic(ticketID, target)
}

// CompleteWaitTicketResumeAtomic marks the single resume turn for ticketID as
// completed, resolves any linked pending judgment, updates counters, and clears
// the bound task's wait reason.
func (s *Store) CompleteWaitTicketResumeAtomic(ticketID, resumeSegmentID, resumeMethod, resumeMsgID string) (model.WaitTicket, error) {
	if s == nil || s.db == nil {
		return model.WaitTicket{}, errors.New("storage: store is closed")
	}
	ticketID = strings.TrimSpace(ticketID)
	var out model.WaitTicket
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bt, _, bj, err := ensureWaitBucketsTx(tx)
		if err != nil {
			return err
		}
		ticket, ok, err := getJSON[model.WaitTicket](bt, []byte(ticketID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		now := s.now()
		counters := loadWaitCountersTx(tx)

		if ticket.Status == model.WaitTicketStatusCancelled || ticket.ResumeStatus == model.WaitResumeSkipped {
			out = ticket
			return nil
		}

		wasCompleted := ticket.ResumeStatus == model.WaitResumeCompleted
		ticket.ResumeStatus = model.WaitResumeCompleted
		if s := strings.TrimSpace(resumeSegmentID); s != "" {
			ticket.ResumeSegmentID = s
		}
		if m := strings.TrimSpace(resumeMethod); m != "" {
			ticket.ResumeMethod = m
		}
		if mid := strings.TrimSpace(resumeMsgID); mid != "" {
			ticket.ResumeMsgID = mid
		}
		if !wasCompleted {
			ticket.ResumeTurnCount++
			counters.ResumeTurnsCompleted++
			switch ticket.ResumeMethod {
			case "live_segment":
				counters.ResumeLiveSegment++
			case "session/resume", "session/load", "already_live":
				counters.ResumeRestoredOriginal++
			case "checkpoint_rotate":
				counters.ResumeRotatedCheckpoint++
			}
		}
		resolveJudgmentsForTicketTx(bj, ticket.TicketID, &counters, now)
		ticket.Version++
		ticket.UpdatedAt = now
		if err := putWaitTicketTx(tx, ticket); err != nil {
			return err
		}

		// Clear wait reason on bound task and segment.
		if tid := strings.TrimSpace(ticket.TaskID); tid != "" {
			if bTasks := tx.Bucket(bucketTasks); bTasks != nil {
				if task, tOK, tErr := getJSON[model.ManagedTask](bTasks, []byte(tid)); tErr == nil && tOK && task.Status != "completed" && task.Status != "cancelled" {
					if strings.Contains(task.WaitingReason, ticket.TicketID) ||
						(ticket.PendingJudgmentID != "" && strings.Contains(task.WaitingReason, ticket.PendingJudgmentID)) {
						task.WaitingReason = ""
						if task.Status == "blocked" || task.Status == "waiting_judge" {
							task.Status = "in_progress"
						}
						task.AvailableActions = model.ComputeTaskAvailableActions(task)
						task.Version++
						task.UpdatedAt = now
						_ = putJSON(bTasks, []byte(task.ID), task)
					}
				}
			}
		}
		if sid := strings.TrimSpace(ticket.SegmentID); sid != "" {
			if bSegs := tx.Bucket(bucketSegments); bSegs != nil {
				if seg, sOK, sErr := getJSON[model.SegmentNode](bSegs, []byte(sid)); sErr == nil && sOK && !seg.IsTerminal() {
					if strings.Contains(seg.WaitingReason, ticket.TicketID) {
						seg.WaitingReason = ""
						seg.UpdatedAt = now
						_ = putJSON(bSegs, []byte(seg.SegmentID), seg)
					}
				}
			}
		}

		if err := saveWaitCountersTx(tx, counters, now); err != nil {
			return err
		}
		out = ticket
		return nil
	})
	return out, err
}

// ReconcileWaitTicketsForStartupAtomic reconciles all persisted wait tickets
// across Core restarts at all 4 crash boundaries (before/after registration,
// before/after wakeup):
//   - Cancelled tickets NEVER resurrect.
//   - pending_arm tickets either pair with durable early receipts, expire if
//     past deadline, cancel if waiter cancelled, or promote cleanly to armed.
//   - armed tickets expire if deadline elapsed during downtime or pair with
//     any durable early receipt, otherwise continue waiting.
//   - fulfilled / timed_out tickets check on-disk confirmation evidence so
//     already-finished turns never duplicate while interrupted resumes finish once.
func (s *Store) ReconcileWaitTicketsForStartupAtomic(
	now time.Time,
	hasConfirmedWakeup func(model.WaitTicket) (bool, string),
) (WaitTicketStartupReconcileReport, error) {
	if s == nil || s.db == nil {
		return WaitTicketStartupReconcileReport{}, errors.New("storage: store is closed")
	}
	if now.IsZero() {
		now = s.now()
	}
	now = now.UTC()

	var report WaitTicketStartupReconcileReport
	err := s.db.Update(func(tx *bbolt.Tx) error {
		bt, be, bj, err := ensureWaitBucketsTx(tx)
		if err != nil {
			return err
		}
		counters := loadWaitCountersTx(tx)
		changed := false

		var all []model.WaitTicket
		if err := bt.ForEach(func(_, v []byte) error {
			var t model.WaitTicket
			if err := json.Unmarshal(v, &t); err != nil {
				return err
			}
			all = append(all, t)
			return nil
		}); err != nil {
			return err
		}
		sort.Slice(all, func(i, j int) bool {
			return comparePrefixedID(all[i].TicketID, all[j].TicketID, "wt-") < 0
		})

		for _, ticket := range all {
			ticketChanged := false
			switch ticket.Status {
			case model.WaitTicketStatusCancelled:
				// Cancelled waits NEVER resurrect. Ensure any linked judgment is cancelled.
				cancelJudgmentsForTicketTx(bj, ticket.TicketID, now)

			case model.WaitTicketStatusPendingArm:
				if cancelled, cancelReason := isWaiterCancelledTx(tx, ticket.TaskID, ticket.SegmentID); cancelled {
					transitionTicketToCancelledTx(be, bj, &ticket, &counters, now, cancelReason, "core:startup_reconcile")
					report.CancelledOnStartup++
					ticketChanged = true
				} else if !ticket.DeadlineAt.IsZero() && !now.Before(ticket.DeadlineAt) {
					if _, err := settleDueWaitTx(tx, be, &ticket, &counters, now, "startup_deadline_reconcile"); err != nil {
						return err
					}
					if ticket.Status == model.WaitTicketStatusTimedOut {
						report.ExpiredOnStartup++
					}
					ticketChanged = true
				} else {
					ticket.Status = model.WaitTicketStatusArmed
					if ticket.ResponsibilitySavedAt.IsZero() {
						ticket.ResponsibilitySavedAt = now
					}
					ticket.ProcessReclaimable = true
					counters.TicketsArmed++
					report.PromotedPendingArm++
					ticketChanged = true
					if paired, _, pErr := pairEarlyReceiptsIntoTicketTx(be, &ticket, &counters, now); pErr == nil && paired {
						report.PairedEarlyReceipts++
					}
					if ticket.Status == model.WaitTicketStatusArmed {
						saveWaitResponsibilityCheckpointTx(tx, ticket, now)
					}
				}

			case model.WaitTicketStatusArmed:
				if cancelled, cancelReason := isWaiterCancelledTx(tx, ticket.TaskID, ticket.SegmentID); cancelled {
					transitionTicketToCancelledTx(be, bj, &ticket, &counters, now, cancelReason, "core:startup_reconcile")
					report.CancelledOnStartup++
					ticketChanged = true
				} else if !ticket.DeadlineAt.IsZero() && !now.Before(ticket.DeadlineAt) {
					if _, err := settleDueWaitTx(tx, be, &ticket, &counters, now, "startup_deadline_reconcile"); err != nil {
						return err
					}
					if ticket.Status == model.WaitTicketStatusTimedOut {
						report.ExpiredOnStartup++
					}
					ticketChanged = true
				} else if paired, _, pErr := pairEarlyReceiptsIntoTicketTx(be, &ticket, &counters, now); pErr == nil && paired {
					report.PairedEarlyReceipts++
					ticketChanged = true
				}
			}

			// Reconcile post-wakeup resumption state for fulfilled / timed_out tickets.
			if ticket.Status == model.WaitTicketStatusFulfilled || ticket.Status == model.WaitTicketStatusTimedOut {
				if ticket.ResumeStatus != model.WaitResumeCompleted && ticket.ResumeStatus != model.WaitResumeSkipped {
					// If the bound segment was sealed by a checkpoint_rotate before
					// UpdateWaitTicketResumeTargetAtomic persisted the rotated ID, follow
					// the active rotate successor automatically so restart recovers cleanly.
					effSegID := firstNonEmpty(ticket.ResumeSegmentID, ticket.SegmentID)
					if effSegID != "" {
						if bs := tx.Bucket(bucketSegments); bs != nil {
							if seg, sOK, sErr := getJSON[model.SegmentNode](bs, []byte(effSegID)); sErr == nil && sOK && seg.Status == model.SegmentStatusSealed {
								if succ, hasSucc := findRotatedSuccessorSegmentTx(tx, seg.SegmentID); hasSucc {
									ticket.ResumeSegmentID = succ.SegmentID
									if ticket.ResumeMethod == "" {
										ticket.ResumeMethod = "checkpoint_rotate"
									}
									effSegID = succ.SegmentID
									ticketChanged = true
								}
							}
						}
					}
					if cancelled, _ := isWaiterCancelledTx(tx, ticket.TaskID, effSegID); cancelled {
						ticket.ResumeStatus = model.WaitResumeSkipped
						cancelJudgmentsForTicketTx(bj, ticket.TicketID, now)
						clearTaskWaitReasonTx(tx, ticket.TaskID, ticket.TicketID, ticket.PendingJudgmentID, now)
						clearSegmentWaitReasonTx(tx, ticket.SegmentID, ticket.TicketID, now)
						report.CancelledOnStartup++
						ticketChanged = true
					} else {
						confirmed := false
						confirmedMsgID := strings.TrimSpace(ticket.ResumeMsgID)
						if confirmedMsgID != "" {
							confirmed = true
						} else if hasConfirmedWakeup != nil {
							confirmed, confirmedMsgID = hasConfirmedWakeup(ticket)
						}
						if confirmed {
							ticket.ResumeStatus = model.WaitResumeCompleted
							ticket.ResumeMsgID = confirmedMsgID
							if ticket.ResumeTurnCount == 0 {
								ticket.ResumeTurnCount = 1
								counters.ResumeTurnsCompleted++
							}
							resolveJudgmentsForTicketTx(bj, ticket.TicketID, &counters, now)
							report.ConfirmedFromDisk++
							ticketChanged = true
						} else if ticket.ResumeStatus == model.WaitResumeInProgress {
							ticket.ResumeStatus = model.WaitResumePending
							report.ResetInProgress++
							ticketChanged = true
						}
					}
				}
			}

			if ticketChanged {
				ticket.Version++
				ticket.UpdatedAt = now
				if err := putWaitTicketTx(tx, ticket); err != nil {
					return err
				}
				changed = true
			}

			if ticket.Status == model.WaitTicketStatusFulfilled || ticket.Status == model.WaitTicketStatusTimedOut {
				switch ticket.ResumeStatus {
				case model.WaitResumePending:
					report.PendingResumes = append(report.PendingResumes, ticket)
				case model.WaitResumePendingJudgment:
					report.PendingJudgments = append(report.PendingJudgments, ticket)
				}
			}
		}

		if changed {
			if err := saveWaitCountersTx(tx, counters, now); err != nil {
				return err
			}
		}
		return nil
	})
	return report, err
}

// GetWaitTicket loads a persisted WaitTicket by ID.
func (s *Store) GetWaitTicket(ticketID string) (model.WaitTicket, bool, error) {
	if s == nil || s.db == nil {
		return model.WaitTicket{}, false, errors.New("storage: store is closed")
	}
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" {
		return model.WaitTicket{}, false, nil
	}
	var out model.WaitTicket
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketWaitTickets)
		if b == nil {
			return nil
		}
		t, ok, err := getJSON[model.WaitTicket](b, []byte(ticketID))
		if err != nil {
			return err
		}
		out = t
		found = ok
		return nil
	})
	return out, found, err
}

// ListWaitTickets lists persisted WaitTickets matching filter, ordered by TicketID.
func (s *Store) ListWaitTickets(filter model.WaitTicketFilter) ([]model.WaitTicket, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("storage: store is closed")
	}
	out := make([]model.WaitTicket, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketWaitTickets)
		if b == nil {
			return nil
		}
		return b.ForEach(func(_, v []byte) error {
			var t model.WaitTicket
			if err := json.Unmarshal(v, &t); err != nil {
				return err
			}
			if filter.TaskID != "" && t.TaskID != strings.TrimSpace(filter.TaskID) {
				return nil
			}
			if filter.SegmentID != "" && t.SegmentID != strings.TrimSpace(filter.SegmentID) && t.ResumeSegmentID != strings.TrimSpace(filter.SegmentID) {
				return nil
			}
			if filter.TargetKey != "" {
				want := strings.TrimSpace(filter.TargetKey)
				canon := model.CanonicalWaitTargetKey("", "", want)
				if t.TargetKey != want && t.TargetKey != canon {
					return nil
				}
			}
			if !filter.MatchesStatus(t.Status) {
				return nil
			}
			out = append(out, t)
			return nil
		})
	})
	sort.Slice(out, func(i, j int) bool {
		return comparePrefixedID(out[i].TicketID, out[j].TicketID, "wt-") < 0
	})
	return out, err
}

// ListPendingResumeWaitTickets returns Fulfilled or TimedOut WaitTickets with
// ResumeStatus == WaitResumePending and WakeupCount == 1, backed by
// bucketIdxWaitTicketsPendingResume and ordered by TicketID.
func (s *Store) ListPendingResumeWaitTickets() ([]model.WaitTicket, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("storage: store is closed")
	}
	out := make([]model.WaitTicket, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		idx := tx.Bucket(bucketIdxWaitTicketsPendingResume)
		b := tx.Bucket(bucketWaitTickets)
		if idx == nil || b == nil {
			return nil
		}
		return idx.ForEach(func(k, _ []byte) error {
			v := b.Get(k)
			if v == nil {
				return nil
			}
			var t model.WaitTicket
			if err := json.Unmarshal(v, &t); err != nil {
				return err
			}
			if waitTicketPendingResumeIndexed(t) {
				out = append(out, t)
			}
			return nil
		})
	})
	sort.Slice(out, func(i, j int) bool {
		return comparePrefixedID(out[i].TicketID, out[j].TicketID, "wt-") < 0
	})
	return out, err
}

// ListWaitEarlyReceipts returns currently buffered unpaired early receipts.
func (s *Store) ListWaitEarlyReceipts() ([]model.WaitEarlyReceipt, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("storage: store is closed")
	}
	out := make([]model.WaitEarlyReceipt, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketWaitEarlyReceipts)
		if b == nil {
			return nil
		}
		return b.ForEach(func(_, v []byte) error {
			var rec model.WaitEarlyReceipt
			if err := json.Unmarshal(v, &rec); err != nil {
				return err
			}
			out = append(out, rec)
			return nil
		})
	})
	sort.Slice(out, func(i, j int) bool {
		return comparePrefixedID(out[i].ID, out[j].ID, "wer-") < 0
	})
	return out, err
}

// ListWaitPendingJudgments returns durable model-free pending judgments.
func (s *Store) ListWaitPendingJudgments(ticketID string) ([]model.WaitPendingJudgment, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("storage: store is closed")
	}
	filter := strings.TrimSpace(ticketID)
	out := make([]model.WaitPendingJudgment, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketWaitJudgments)
		if b == nil {
			return nil
		}
		return b.ForEach(func(_, v []byte) error {
			var j model.WaitPendingJudgment
			if err := json.Unmarshal(v, &j); err != nil {
				return err
			}
			if filter != "" && j.TicketID != filter {
				return nil
			}
			out = append(out, j)
			return nil
		})
	})
	sort.Slice(out, func(i, j int) bool {
		return comparePrefixedID(out[i].ID, out[j].ID, "wjudg-") < 0
	})
	return out, err
}

// GetWaitTicketCounters returns the durable P3-03 ticket and resume-turn counters.
func (s *Store) GetWaitTicketCounters() (model.WaitTicketCounters, error) {
	if s == nil || s.db == nil {
		return model.WaitTicketCounters{}, errors.New("storage: store is closed")
	}
	var out model.WaitTicketCounters
	err := s.db.View(func(tx *bbolt.Tx) error {
		out = loadWaitCountersTx(tx)
		return nil
	})
	return out, err
}
