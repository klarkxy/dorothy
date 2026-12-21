package storage

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"dorothy/internal/model"
	"go.etcd.io/bbolt"
)

// Save the transition with the task, before a callback can be interrupted.
// The prior durable row owns the stamp, never a value supplied by a caller.
func (s *Store) putTask(b *bbolt.Bucket, task *model.ManagedTask) error {
	task.CompletionVersion, task.CompletedAt, task.CompletionAttemptID = 0, time.Time{}, ""
	if task.Status == "completed" && !task.NeedsVerification {
		prev, ok, err := getJSON[model.ManagedTask](b, []byte(task.ID))
		if err != nil {
			return err
		}
		if ok && prev.Status == "completed" && !prev.NeedsVerification && prev.ParentTaskID == task.ParentTaskID && prev.Workspace == task.Workspace {
			task.CompletionVersion, task.CompletedAt, task.CompletionAttemptID = completionStamp(prev)
		} else {
			task.CompletionVersion, task.CompletedAt, task.CompletionAttemptID = task.Version, s.now(), task.ActiveAttemptID
		}
	}
	return putJSON(b, []byte(task.ID), *task)
}

func completionStamp(task model.ManagedTask) (int, time.Time, string) {
	if task.CompletionVersion > 0 && !task.CompletedAt.IsZero() {
		return task.CompletionVersion, task.CompletedAt, task.CompletionAttemptID
	}
	// Rows written before completion stamps have only the last saved revision.
	return task.Version, task.UpdatedAt, task.ActiveAttemptID
}

// CompletedChildReceipt derives a receipt only from Core's saved task record.
// External receipt timestamps cannot move the deadline or win retroactively.
func CompletedChildReceipt(w model.WaitTicket, child model.ManagedTask) (model.WaitResultDelivery, bool) {
	if w.TargetKind != model.WaitTargetChildTask || w.TaskID == "" || w.TargetRef == "" || w.TaskID == w.TargetRef || w.TargetKey != model.CanonicalWaitTargetKey(model.WaitTargetChildTask, w.TargetRef, "") {
		return model.WaitResultDelivery{}, false
	}
	if child.ID != w.TargetRef || child.ParentTaskID != w.TaskID || child.Status != "completed" || child.NeedsVerification || child.Workspace != w.WorkspaceID {
		return model.WaitResultDelivery{}, false
	}
	ver, at, attempt := completionStamp(child)
	version := fmt.Sprintf("v%d", ver)
	if w.ExpectedTargetVersion != "" && w.ExpectedTargetVersion != version {
		return model.WaitResultDelivery{}, false
	}
	return model.WaitResultDelivery{
		TicketID: w.TicketID, TargetKind: w.TargetKind, TargetRef: child.ID, TargetVersion: version, Source: "life",
		ReceiptID: "child:" + child.ID + ":" + version + ":" + w.TicketID, Status: "completed",
		Summary: "Child task completed", Fields: map[string]string{"task_id": child.ID, "attempt_id": attempt},
		ReceivedAt: at,
	}, true
}

// The task commit can precede its wakeup by a crash or a scheduler tick.
// Arbitrate inside the same transaction that would otherwise time out the
// waiter, after cancellation checks, regardless of which path got here first.
func settleDueWaitTx(tx *bbolt.Tx, be *bbolt.Bucket, ticket *model.WaitTicket, counters *model.WaitTicketCounters, now time.Time, reason string) (bool, error) {
	if ticket.TargetKind == model.WaitTargetChildTask && ticket.TargetRef != "" {
		child, ok, err := getJSON[model.ManagedTask](tx.Bucket(bucketTasks), []byte(ticket.TargetRef))
		if err != nil {
			return false, err
		}
		if ok {
			if in, match := CompletedChildReceipt(*ticket, child); match && !in.ReceivedAt.IsZero() && in.ReceivedAt.Before(ticket.DeadlineAt) {
				if allowed, _ := matchesWakeupCondition(ticket.Condition, in.Status, in.Fields); allowed {
					fulfillWait(ticket, counters, in, in.ReceiptID, ticket.TargetKey, in.TargetRef, in.ReceivedAt, now)
					return true, nil
				}
			}
		}
	}
	return transitionTicketToTimedOutTx(be, ticket, counters, now, reason), nil
}

func fulfillWait(ticket *model.WaitTicket, counters *model.WaitTicketCounters, in model.WaitResultDelivery, receiptID, targetKey, targetRef string, recvAt, now time.Time) {
	ticket.Status = model.WaitTicketStatusFulfilled
	ticket.ClosedAt = now
	ticket.WakeupID = "wakeup:" + ticket.TicketID
	ticket.WakeupCount = 1
	ticket.ResumeStatus = model.WaitResumePending
	if in.Ambiguous {
		ticket.PendingJudgmentReason = "ambiguous_receipt"
	}
	ticket.Outcome = &model.WaitOutcome{
		Kind:          model.WaitOutcomeCompleted,
		ReceiptID:     receiptID,
		TargetVersion: strings.TrimSpace(in.TargetVersion),
		Status:        strings.TrimSpace(in.Status),
		Summary:       strings.TrimSpace(in.Summary),
		Payload:       in.Payload,
		Fields:        cloneStringMap(in.Fields),
		ArtifactRefs:  slices.Clone(in.ArtifactRefs),
		Ambiguous:     in.Ambiguous,
		DecidedAt:     now,
		DecidedBy:     firstNonEmpty(in.Source, "wait_result_delivery"),
	}
	appendWaitEvidence(ticket, model.WaitEvidenceRecord{
		ReceiptID:     receiptID,
		TicketID:      ticket.TicketID,
		TargetKey:     firstNonEmpty(targetKey, ticket.TargetKey),
		TargetRef:     firstNonEmpty(targetRef, ticket.TargetRef),
		TargetVersion: strings.TrimSpace(in.TargetVersion),
		Status:        strings.TrimSpace(in.Status),
		Summary:       strings.TrimSpace(in.Summary),
		Payload:       in.Payload,
		Fields:        in.Fields,
		Disposition:   model.WaitEvidenceAcceptedWinner,
		Reason:        "authoritative matching result accepted",
		ReceivedAt:    recvAt,
	}, now)

	counters.TicketsFulfilled++
	counters.EffectiveWakeups++
}
