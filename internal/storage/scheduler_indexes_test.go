package storage

import (
	"bytes"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"dorothy/internal/model"
	"go.etcd.io/bbolt"
)

func indexBucketCount(t *testing.T, s *Store, bucketName []byte) int {
	t.Helper()
	var n int
	if err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketName)
		if b == nil {
			return nil
		}
		return b.ForEach(func(_, _ []byte) error {
			n++
			return nil
		})
	}); err != nil {
		t.Fatalf("count bucket %q: %v", string(bucketName), err)
	}
	return n
}

func currentWriteTxID(t *testing.T, s *Store) int {
	t.Helper()
	var id int
	if err := s.db.View(func(tx *bbolt.Tx) error {
		id = tx.ID()
		return nil
	}); err != nil {
		t.Fatalf("read tx id: %v", err)
	}
	return id
}

func TestSchedulerIndexesLifecycleTransitions(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "scheduler_indexes.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	now := base
	s.SetNowFunc(func() time.Time { return now })

	// 1. Reminders & ReminderTriggers: create, reschedule, pause, resume, satisfy, fire, confirm, skip, cancel.
	r1, err := s.AddReminderWithOptions(model.Reminder{
		Text:   "one-shot reminder",
		FireAt: base.Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatalf("AddReminderWithOptions r1: %v", err)
	}
	_, err = s.AddReminderWithOptions(model.Reminder{
		Text:        "reply reminder",
		FireAt:      base.Add(20 * time.Minute),
		UnlessReply: "done",
	})
	if err != nil {
		t.Fatalf("AddReminderWithOptions r2: %v", err)
	}
	if got := indexBucketCount(t, s, bucketIdxRemindersDue); got != 2 {
		t.Fatalf("expected 2 due-reminder index entries, got %d", got)
	}

	// Reschedule r1 -> old index key removed, new index key added (still 2 entries).
	r1.FireAt = base.Add(15 * time.Minute)
	if _, err := s.UpdateReminder(r1); err != nil {
		t.Fatalf("UpdateReminder r1: %v", err)
	}
	if got := indexBucketCount(t, s, bucketIdxRemindersDue); got != 2 {
		t.Fatalf("expected 2 due-reminder index entries after reschedule, got %d", got)
	}
	if due, err := s.DueReminders(base.Add(12 * time.Minute)); err != nil || len(due) != 0 {
		t.Fatalf("expected 0 due reminders before rescheduled time, got %d err=%v", len(due), err)
	}

	// Pause r1 -> removed from index; re-activate -> re-added.
	if _, err := s.SetReminderStatus(r1.ID, model.ReminderPaused); err != nil {
		t.Fatalf("pause r1: %v", err)
	}
	if got := indexBucketCount(t, s, bucketIdxRemindersDue); got != 1 {
		t.Fatalf("expected 1 due-reminder index entry after pause, got %d", got)
	}
	if _, err := s.SetReminderStatus(r1.ID, model.ReminderActive); err != nil {
		t.Fatalf("reactivate r1: %v", err)
	}
	if got := indexBucketCount(t, s, bucketIdxRemindersDue); got != 2 {
		t.Fatalf("expected 2 due-reminder index entries after reactivate, got %d", got)
	}

	// Satisfy r2 via owner reply -> removed from index.
	now = base.Add(5 * time.Minute)
	if _, changed, err := s.EnqueueOwnerMessage("done", "msg-reply-1", "seg-1", 1, "main", "cmd-1", "done"); err != nil || len(changed) != 1 {
		t.Fatalf("EnqueueOwnerMessage satisfy r2: changed=%d err=%v", len(changed), err)
	}
	if got := indexBucketCount(t, s, bucketIdxRemindersDue); got != 1 {
		t.Fatalf("expected 1 due-reminder index entry after satisfy, got %d", got)
	}

	// Fire r1 -> reminder removed from due index; trigger added to incomplete index.
	now = base.Add(15 * time.Minute)
	if due, err := s.DueReminders(now); err != nil || len(due) != 1 || due[0].ID != r1.ID {
		t.Fatalf("DueReminders expected r1, got %+v err=%v", due, err)
	}
	_, createdTrigs, committed, err := s.CommitReminderFire(ReminderFirePlan{
		ReminderID:     r1.ID,
		ExpectedFireAt: r1.FireAt,
		NextStatus:     model.ReminderFired,
		LastFiredAt:    now,
		Triggers: []model.ReminderTrigger{
			{ScheduledAt: r1.FireAt, Status: model.ReminderTriggerRecorded},
		},
	})
	if err != nil || !committed || len(createdTrigs) != 1 {
		t.Fatalf("CommitReminderFire: committed=%v trigs=%d err=%v", committed, len(createdTrigs), err)
	}
	if got := indexBucketCount(t, s, bucketIdxRemindersDue); got != 0 {
		t.Fatalf("expected 0 due-reminder index entries after fire, got %d", got)
	}
	if got := indexBucketCount(t, s, bucketIdxReminderTriggersIncomp); got != 1 {
		t.Fatalf("expected 1 incomplete reminder trigger index entry, got %d", got)
	}
	if inc, err := s.ListIncompleteReminderTriggers(); err != nil || len(inc) != 1 || inc[0].ID != createdTrigs[0].ID {
		t.Fatalf("ListIncompleteReminderTriggers: got %+v err=%v", inc, err)
	}

	// Confirm trigger -> removed from incomplete index.
	if _, err := s.ConfirmReminderTrigger(createdTrigs[0].ID, "hmsg-1", model.ReminderDeliveryDelivered, 1, "", "", "ok"); err != nil {
		t.Fatalf("ConfirmReminderTrigger: %v", err)
	}
	if got := indexBucketCount(t, s, bucketIdxReminderTriggersIncomp); got != 0 {
		t.Fatalf("expected 0 incomplete reminder trigger index entries after confirm, got %d", got)
	}

	// Create another reminder, fire it, then cancel follow-ups -> trigger skipped and removed from incomplete index.
	r3, err := s.AddReminderWithOptions(model.Reminder{Text: "cancel-test", FireAt: base.Add(30 * time.Minute)})
	if err != nil {
		t.Fatalf("AddReminder r3: %v", err)
	}
	_, createdTrigs3, committed3, err := s.CommitReminderFire(ReminderFirePlan{
		ReminderID:     r3.ID,
		ExpectedFireAt: r3.FireAt,
		NextStatus:     model.ReminderActive,
		NextFireAt:     base.Add(60 * time.Minute),
		LastFiredAt:    base.Add(30 * time.Minute),
		Triggers:       []model.ReminderTrigger{{ScheduledAt: r3.FireAt, Status: model.ReminderTriggerRecorded}},
	})
	if err != nil || !committed3 || len(createdTrigs3) != 1 {
		t.Fatalf("CommitReminderFire r3: committed=%v trigs=%d err=%v", committed3, len(createdTrigs3), err)
	}
	if got := indexBucketCount(t, s, bucketIdxReminderTriggersIncomp); got != 1 {
		t.Fatalf("expected 1 incomplete trigger for r3, got %d", got)
	}
	if _, err := s.CancelReminderFollowUps(r3.ID, "cancelled"); err != nil {
		t.Fatalf("CancelReminderFollowUps: %v", err)
	}
	if got := indexBucketCount(t, s, bucketIdxReminderTriggersIncomp); got != 0 {
		t.Fatalf("expected 0 incomplete triggers after CancelReminderFollowUps, got %d", got)
	}
	if _, err := s.SetReminderStatus(r3.ID, model.ReminderCancelled); err != nil {
		t.Fatalf("cancel r3: %v", err)
	}
	if got := indexBucketCount(t, s, bucketIdxRemindersDue); got != 0 {
		t.Fatalf("expected 0 due reminders after cancel r3, got %d", got)
	}

	// 2. ReflexRules & ReflexRuleRuns: create, update, pause, re-enable, fire, update run, cancel follow-ups.
	rule1, err := s.CreateReflexRule(model.ReflexRule{
		Name:       "sched-rule",
		Status:     model.ReflexRuleEnabled,
		Trigger:    model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule},
		NextFireAt: base.Add(40 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateReflexRule rule1: %v", err)
	}
	// Event rule should NOT be indexed in schedule due index.
	if _, err := s.CreateReflexRule(model.ReflexRule{
		Name:    "event-rule",
		Status:  model.ReflexRuleEnabled,
		Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent},
	}); err != nil {
		t.Fatalf("CreateReflexRule event-rule: %v", err)
	}
	if got := indexBucketCount(t, s, bucketIdxReflexRulesDue); got != 1 {
		t.Fatalf("expected 1 due reflex rule index entry, got %d", got)
	}

	// Pause rule1 -> removed; re-enable with new NextFireAt -> re-added.
	rule1.Status = model.ReflexRulePaused
	if err := s.SaveReflexRule(rule1); err != nil {
		t.Fatalf("SaveReflexRule pause: %v", err)
	}
	if got := indexBucketCount(t, s, bucketIdxReflexRulesDue); got != 0 {
		t.Fatalf("expected 0 due reflex rule entries after pause, got %d", got)
	}
	rule1.Status = model.ReflexRuleEnabled
	rule1.NextFireAt = base.Add(45 * time.Minute)
	if err := s.SaveReflexRule(rule1); err != nil {
		t.Fatalf("SaveReflexRule re-enable: %v", err)
	}
	if got := indexBucketCount(t, s, bucketIdxReflexRulesDue); got != 1 {
		t.Fatalf("expected 1 due reflex rule entry after re-enable, got %d", got)
	}

	// Fire rule1 -> advances NextFireAt and inserts recorded run into incomplete index.
	slot := rule1.NextFireAt
	if dueRules, err := s.DueReflexRules(slot); err != nil || len(dueRules) != 1 || dueRules[0].ID != rule1.ID {
		t.Fatalf("DueReflexRules expected rule1, got %+v err=%v", dueRules, err)
	}
	_, runs, committedRule, err := s.CommitReflexRuleFire(ReflexRuleFirePlan{
		RuleID:          rule1.ID,
		ExpectedVersion: rule1.Version,
		ExpectedFireAt:  slot,
		NextStatus:      model.ReflexRuleExpired,
		LastFiredAt:     slot,
		Runs: []model.ReflexRuleRun{
			{TriggerSlot: &slot, Status: model.ReflexRuleRunRecorded},
		},
	})
	if err != nil || !committedRule || len(runs) != 1 {
		t.Fatalf("CommitReflexRuleFire: committed=%v runs=%d err=%v", committedRule, len(runs), err)
	}
	if got := indexBucketCount(t, s, bucketIdxReflexRulesDue); got != 0 {
		t.Fatalf("expected 0 due reflex rules after expiration, got %d", got)
	}
	if got := indexBucketCount(t, s, bucketIdxReflexRuleRunsIncomplete); got != 1 {
		t.Fatalf("expected 1 incomplete reflex rule run, got %d", got)
	}
	if incRuns, err := s.ListIncompleteReflexRuleRuns(); err != nil || len(incRuns) != 1 || incRuns[0].ID != runs[0].ID {
		t.Fatalf("ListIncompleteReflexRuleRuns: got %+v err=%v", incRuns, err)
	}

	// Complete run -> removed from incomplete index.
	completedRun := runs[0]
	completedRun.Status = model.ReflexRuleRunSucceeded
	if _, err := s.UpdateReflexRuleRun(completedRun); err != nil {
		t.Fatalf("UpdateReflexRuleRun: %v", err)
	}
	if got := indexBucketCount(t, s, bucketIdxReflexRuleRunsIncomplete); got != 0 {
		t.Fatalf("expected 0 incomplete reflex rule runs after execution, got %d", got)
	}

	// 3. WaitTickets: arm with deadline, expire, claim resume, revert resume, complete resume, cancel.
	armRes, err := s.ArmWaitTicketAtomic(model.WaitTicket{
		TaskID:     "task-idx-1",
		SegmentID:  "seg-idx-1",
		TargetKind: model.WaitTargetExternalCheck,
		TargetKey:  "job:idx-1",
		DeadlineAt: base.Add(1 * time.Hour),
	})
	if err != nil {
		t.Fatalf("ArmWaitTicketAtomic wt1: %v", err)
	}
	wt1 := armRes.Ticket
	if got := indexBucketCount(t, s, bucketIdxWaitTicketsDeadline); got != 1 {
		t.Fatalf("expected 1 wait deadline index entry, got %d", got)
	}
	if got := indexBucketCount(t, s, bucketIdxWaitTicketsPendingResume); got != 0 {
		t.Fatalf("expected 0 wait pending-resume index entries while open, got %d", got)
	}

	// Expire wt1 -> removed from deadline index, added to pending-resume index (TimedOut + WaitResumePending + WakeupCount==1).
	expired, err := s.ExpireDueWaitTicketsAtomic(base.Add(2 * time.Hour))
	if err != nil || len(expired) != 1 || expired[0].TicketID != wt1.TicketID {
		t.Fatalf("ExpireDueWaitTicketsAtomic: got %+v err=%v", expired, err)
	}
	if got := indexBucketCount(t, s, bucketIdxWaitTicketsDeadline); got != 0 {
		t.Fatalf("expected 0 wait deadline index entries after expiry, got %d", got)
	}
	if got := indexBucketCount(t, s, bucketIdxWaitTicketsPendingResume); got != 1 {
		t.Fatalf("expected 1 wait pending-resume index entry after expiry, got %d", got)
	}
	if pendingResumes, err := s.ListPendingResumeWaitTickets(); err != nil || len(pendingResumes) != 1 || pendingResumes[0].TicketID != wt1.TicketID {
		t.Fatalf("ListPendingResumeWaitTickets: got %+v err=%v", pendingResumes, err)
	}

	// Claim resume -> WaitResumeInProgress -> removed from pending-resume index.
	if _, claimed, err := s.ClaimWaitTicketResumeAtomic(wt1.TicketID, expired[0].WakeupID); err != nil || !claimed {
		t.Fatalf("ClaimWaitTicketResumeAtomic: claimed=%v err=%v", claimed, err)
	}
	if got := indexBucketCount(t, s, bucketIdxWaitTicketsPendingResume); got != 0 {
		t.Fatalf("expected 0 pending-resume entries while in_progress, got %d", got)
	}

	// Revert resume to pending -> re-added to pending-resume index.
	if _, err := s.RevertWaitTicketResumeToPendingAtomic(wt1.TicketID, false); err != nil {
		t.Fatalf("RevertWaitTicketResumeToPendingAtomic: %v", err)
	}
	if got := indexBucketCount(t, s, bucketIdxWaitTicketsPendingResume); got != 1 {
		t.Fatalf("expected 1 pending-resume entry after revert, got %d", got)
	}

	// Complete resume -> removed from pending-resume index.
	if _, err := s.CompleteWaitTicketResumeAtomic(wt1.TicketID, "seg-idx-1", "direct", "msg-resume-1"); err != nil {
		t.Fatalf("CompleteWaitTicketResumeAtomic: %v", err)
	}
	if got := indexBucketCount(t, s, bucketIdxWaitTicketsPendingResume); got != 0 {
		t.Fatalf("expected 0 pending-resume entries after complete, got %d", got)
	}

	// Arm a second ticket and cancel it -> removed from deadline index.
	armRes2, err := s.ArmWaitTicketAtomic(model.WaitTicket{
		TaskID:     "task-idx-2",
		SegmentID:  "seg-idx-2",
		TargetKind: model.WaitTargetExternalCheck,
		TargetKey:  "job:idx-2",
		DeadlineAt: base.Add(3 * time.Hour),
	})
	if err != nil {
		t.Fatalf("ArmWaitTicketAtomic wt2: %v", err)
	}
	if got := indexBucketCount(t, s, bucketIdxWaitTicketsDeadline); got != 1 {
		t.Fatalf("expected 1 wait deadline index entry for wt2, got %d", got)
	}
	if _, err := s.CancelWaitTicketAtomic(armRes2.Ticket.TicketID, "user_cancel", "test"); err != nil {
		t.Fatalf("CancelWaitTicketAtomic wt2: %v", err)
	}
	if got := indexBucketCount(t, s, bucketIdxWaitTicketsDeadline); got != 0 {
		t.Fatalf("expected 0 wait deadline index entries after cancel, got %d", got)
	}
}

func TestExpireDueWaitTicketsAtomicZeroWriteTxWhenIdle(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "wait_idle_read_first.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	s.SetNowFunc(func() time.Time { return base })

	// Create an open ticket with a future deadline.
	armRes, err := s.ArmWaitTicketAtomic(model.WaitTicket{
		TaskID:     "task-future",
		SegmentID:  "seg-future",
		TargetKind: model.WaitTargetExternalCheck,
		TargetKey:  "job:future",
		DeadlineAt: base.Add(1 * time.Hour),
	})
	if err != nil {
		t.Fatalf("ArmWaitTicketAtomic: %v", err)
	}

	txBefore := currentWriteTxID(t, s)
	for i := 0; i < 5; i++ {
		expired, err := s.ExpireDueWaitTicketsAtomic(base.Add(30 * time.Minute))
		if err != nil {
			t.Fatalf("ExpireDueWaitTicketsAtomic idle %d: %v", i, err)
		}
		if len(expired) != 0 {
			t.Fatalf("expected 0 expired tickets, got %d", len(expired))
		}
	}
	txAfterIdle := currentWriteTxID(t, s)
	if txAfterIdle != txBefore {
		t.Fatalf("expected zero bbolt write transactions while idle: txid before=%d after=%d", txBefore, txAfterIdle)
	}

	// Advance past deadline -> opens write tx and expires the ticket.
	expired, err := s.ExpireDueWaitTicketsAtomic(base.Add(2 * time.Hour))
	if err != nil {
		t.Fatalf("ExpireDueWaitTicketsAtomic due: %v", err)
	}
	if len(expired) != 1 || expired[0].TicketID != armRes.Ticket.TicketID {
		t.Fatalf("expected ticket %s expired, got %+v", armRes.Ticket.TicketID, expired)
	}
	txAfterDue := currentWriteTxID(t, s)
	if txAfterDue <= txAfterIdle {
		t.Fatalf("expected write transaction when expiring due ticket: before=%d after=%d", txAfterIdle, txAfterDue)
	}
}

func TestSchedulerIndexesBackfillOnLegacyDB(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy_backfill.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open initial: %v", err)
	}

	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	s.SetNowFunc(func() time.Time { return base })

	// Populate records across all 5 primary buckets (mix of indexed and non-indexed states).
	remActive, err := s.AddReminderWithOptions(model.Reminder{Text: "active", FireAt: base.Add(10 * time.Minute)})
	if err != nil {
		t.Fatalf("AddReminderWithOptions active: %v", err)
	}
	remPaused, err := s.AddReminderWithOptions(model.Reminder{Text: "paused", FireAt: base.Add(10 * time.Minute)})
	if err != nil {
		t.Fatalf("AddReminderWithOptions paused: %v", err)
	}
	if _, err := s.SetReminderStatus(remPaused.ID, model.ReminderPaused); err != nil {
		t.Fatalf("pause remPaused: %v", err)
	}
	remFired, err := s.AddReminderWithOptions(model.Reminder{Text: "fired", FireAt: base.Add(5 * time.Minute)})
	if err != nil {
		t.Fatalf("AddReminderWithOptions fired: %v", err)
	}
	_, trigs, committed, err := s.CommitReminderFire(ReminderFirePlan{
		ReminderID:     remFired.ID,
		ExpectedFireAt: remFired.FireAt,
		NextStatus:     model.ReminderFired,
		LastFiredAt:    base.Add(5 * time.Minute),
		Triggers: []model.ReminderTrigger{
			{ScheduledAt: base.Add(5 * time.Minute), Status: model.ReminderTriggerRecorded},
			{ScheduledAt: base.Add(6 * time.Minute), Status: model.ReminderTriggerConfirmed},
		},
	})
	if err != nil || !committed || len(trigs) != 2 {
		t.Fatalf("CommitReminderFire: committed=%v trigs=%d err=%v", committed, len(trigs), err)
	}

	ruleSched, err := s.CreateReflexRule(model.ReflexRule{
		Name:       "sched-active",
		Status:     model.ReflexRuleEnabled,
		Trigger:    model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule},
		NextFireAt: base.Add(15 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateReflexRule sched: %v", err)
	}
	if _, err := s.CreateReflexRule(model.ReflexRule{
		Name:       "sched-paused",
		Status:     model.ReflexRulePaused,
		Trigger:    model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule},
		NextFireAt: base.Add(15 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateReflexRule paused: %v", err)
	}
	slot1 := base.Add(15 * time.Minute)
	slot2 := base.Add(16 * time.Minute)
	_, runs, committedRule, err := s.CommitReflexRuleFire(ReflexRuleFirePlan{
		RuleID:          ruleSched.ID,
		ExpectedVersion: ruleSched.Version,
		ExpectedFireAt:  slot1,
		NextStatus:      model.ReflexRuleEnabled,
		NextFireAt:      base.Add(20 * time.Minute),
		LastFiredAt:     slot1,
		Runs: []model.ReflexRuleRun{
			{TriggerSlot: &slot1, Status: model.ReflexRuleRunRecorded},
			{TriggerSlot: &slot2, Status: model.ReflexRuleRunSucceeded},
		},
	})
	if err != nil || !committedRule || len(runs) != 2 {
		t.Fatalf("CommitReflexRuleFire: committed=%v runs=%d err=%v", committedRule, len(runs), err)
	}

	wtOpenRes, err := s.ArmWaitTicketAtomic(model.WaitTicket{
		TaskID:     "task-bf-1",
		SegmentID:  "seg-bf-1",
		TargetKind: model.WaitTargetExternalCheck,
		TargetKey:  "job:bf-1",
		DeadlineAt: base.Add(25 * time.Minute),
	})
	if err != nil {
		t.Fatalf("ArmWaitTicketAtomic open: %v", err)
	}
	wtPendingRes, err := s.ArmWaitTicketAtomic(model.WaitTicket{
		TaskID:     "task-bf-2",
		SegmentID:  "seg-bf-2",
		TargetKind: model.WaitTargetExternalCheck,
		TargetKey:  "job:bf-2",
		DeadlineAt: base.Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("ArmWaitTicketAtomic pending: %v", err)
	}
	if _, err := s.ExpireDueWaitTicketsAtomic(base.Add(6 * time.Minute)); err != nil {
		t.Fatalf("ExpireDueWaitTicketsAtomic: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close initial: %v", err)
	}

	// Simulate an older DB by deleting all six index buckets and the schema marker.
	rawDB, err := bbolt.Open(dbPath, 0o600, &bbolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("bbolt.Open raw: %v", err)
	}
	if err := rawDB.Update(func(tx *bbolt.Tx) error {
		for _, name := range schedulerIndexBuckets {
			if tx.Bucket(name) != nil {
				if err := tx.DeleteBucket(name); err != nil {
					return err
				}
			}
		}
		return tx.Bucket(bucketMeta).Delete(keySchedulerIndexSchema)
	}); err != nil {
		_ = rawDB.Close()
		t.Fatalf("simulate legacy db: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	// Re-open with storage.Open -> triggers one-time backfill.
	s2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open legacy db: %v", err)
	}
	defer func() { _ = s2.Close() }()

	// Verify schema marker persisted in bucketMeta.
	var marker []byte
	if err := s2.db.View(func(tx *bbolt.Tx) error {
		marker = append([]byte(nil), tx.Bucket(bucketMeta).Get(keySchedulerIndexSchema)...)
		return nil
	}); err != nil {
		t.Fatalf("read schema marker: %v", err)
	}
	if !bytes.Equal(marker, schedulerIndexSchemaValue) {
		t.Fatalf("expected schema marker %q, got %q", string(schedulerIndexSchemaValue), string(marker))
	}

	// Verify all six backfilled indexes return exact expected items.
	if due, err := s2.DueReminders(base.Add(10 * time.Minute)); err != nil || len(due) != 1 || due[0].ID != remActive.ID {
		t.Fatalf("backfilled DueReminders: got %+v err=%v", due, err)
	}
	if incTrigs, err := s2.ListIncompleteReminderTriggers(); err != nil || len(incTrigs) != 1 || incTrigs[0].ID != trigs[0].ID {
		t.Fatalf("backfilled ListIncompleteReminderTriggers: got %+v err=%v", incTrigs, err)
	}
	if dueRules, err := s2.DueReflexRules(base.Add(20 * time.Minute)); err != nil || len(dueRules) != 1 || dueRules[0].ID != ruleSched.ID {
		t.Fatalf("backfilled DueReflexRules: got %+v err=%v", dueRules, err)
	}
	if incRuns, err := s2.ListIncompleteReflexRuleRuns(); err != nil || len(incRuns) != 1 || incRuns[0].ID != runs[0].ID {
		t.Fatalf("backfilled ListIncompleteReflexRuleRuns: got %+v err=%v", incRuns, err)
	}
	if pending, err := s2.ListPendingResumeWaitTickets(); err != nil || len(pending) != 1 || pending[0].TicketID != wtPendingRes.Ticket.TicketID {
		t.Fatalf("backfilled ListPendingResumeWaitTickets: got %+v err=%v", pending, err)
	}
	if got := indexBucketCount(t, s2, bucketIdxWaitTicketsDeadline); got != 1 {
		t.Fatalf("expected 1 backfilled wait deadline index entry, got %d", got)
	}
	if expired, err := s2.ExpireDueWaitTicketsAtomic(base.Add(30 * time.Minute)); err != nil || len(expired) != 1 || expired[0].TicketID != wtOpenRes.Ticket.TicketID {
		t.Fatalf("backfilled ExpireDueWaitTicketsAtomic: got %+v err=%v", expired, err)
	}
}

func TestSchedulerIndexesBackfillSkipsCorruptJSON(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy_corrupt_backfill.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open initial: %v", err)
	}

	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	s.SetNowFunc(func() time.Time { return base })

	remActive, err := s.AddReminderWithOptions(model.Reminder{Text: "valid active", FireAt: base.Add(10 * time.Minute)})
	if err != nil {
		t.Fatalf("AddReminderWithOptions active: %v", err)
	}
	remFired, err := s.AddReminderWithOptions(model.Reminder{Text: "valid fired", FireAt: base.Add(5 * time.Minute)})
	if err != nil {
		t.Fatalf("AddReminderWithOptions fired: %v", err)
	}
	_, trigs, committed, err := s.CommitReminderFire(ReminderFirePlan{
		ReminderID:     remFired.ID,
		ExpectedFireAt: remFired.FireAt,
		NextStatus:     model.ReminderFired,
		LastFiredAt:    base.Add(5 * time.Minute),
		Triggers: []model.ReminderTrigger{
			{ScheduledAt: base.Add(5 * time.Minute), Status: model.ReminderTriggerRecorded},
		},
	})
	if err != nil || !committed || len(trigs) != 1 {
		t.Fatalf("CommitReminderFire: committed=%v trigs=%d err=%v", committed, len(trigs), err)
	}

	ruleSched, err := s.CreateReflexRule(model.ReflexRule{
		Name:       "valid-sched",
		Status:     model.ReflexRuleEnabled,
		Trigger:    model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule},
		NextFireAt: base.Add(15 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateReflexRule: %v", err)
	}
	slot1 := base.Add(15 * time.Minute)
	_, runs, committedRule, err := s.CommitReflexRuleFire(ReflexRuleFirePlan{
		RuleID:          ruleSched.ID,
		ExpectedVersion: ruleSched.Version,
		ExpectedFireAt:  slot1,
		NextStatus:      model.ReflexRuleEnabled,
		NextFireAt:      base.Add(20 * time.Minute),
		LastFiredAt:     slot1,
		Runs: []model.ReflexRuleRun{
			{TriggerSlot: &slot1, Status: model.ReflexRuleRunRecorded},
		},
	})
	if err != nil || !committedRule || len(runs) != 1 {
		t.Fatalf("CommitReflexRuleFire: committed=%v runs=%d err=%v", committedRule, len(runs), err)
	}

	wtOpenRes, err := s.ArmWaitTicketAtomic(model.WaitTicket{
		TaskID:     "task-corrupt-1",
		SegmentID:  "seg-corrupt-1",
		TargetKind: model.WaitTargetExternalCheck,
		TargetKey:  "job:corrupt-1",
		DeadlineAt: base.Add(25 * time.Minute),
	})
	if err != nil {
		t.Fatalf("ArmWaitTicketAtomic open: %v", err)
	}
	wtPendingRes, err := s.ArmWaitTicketAtomic(model.WaitTicket{
		TaskID:     "task-corrupt-2",
		SegmentID:  "seg-corrupt-2",
		TargetKind: model.WaitTargetExternalCheck,
		TargetKey:  "job:corrupt-2",
		DeadlineAt: base.Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("ArmWaitTicketAtomic pending: %v", err)
	}
	if _, err := s.ExpireDueWaitTicketsAtomic(base.Add(6 * time.Minute)); err != nil {
		t.Fatalf("ExpireDueWaitTicketsAtomic: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close initial: %v", err)
	}

	// Simulate an older DB containing corrupt JSON rows in every primary bucket.
	rawDB, err := bbolt.Open(dbPath, 0o600, &bbolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("bbolt.Open raw: %v", err)
	}
	if err := rawDB.Update(func(tx *bbolt.Tx) error {
		corrupt := []byte("{corrupt-json")
		for _, spec := range []struct {
			bucket []byte
			key    string
		}{
			{bucketReminders, "r-corrupt"},
			{bucketReminderTriggers, "trig-corrupt"},
			{bucketReflexRules, "rule-corrupt"},
			{bucketReflexRuleRuns, "run-corrupt"},
			{bucketWaitTickets, "wt-corrupt"},
		} {
			if err := tx.Bucket(spec.bucket).Put([]byte(spec.key), corrupt); err != nil {
				return err
			}
		}
		for _, name := range schedulerIndexBuckets {
			if tx.Bucket(name) != nil {
				if err := tx.DeleteBucket(name); err != nil {
					return err
				}
			}
		}
		return tx.Bucket(bucketMeta).Delete(keySchedulerIndexSchema)
	}); err != nil {
		_ = rawDB.Close()
		t.Fatalf("inject corrupt rows: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	// Re-opening must succeed despite corrupt JSON rows and still backfill all valid items.
	s2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open legacy db with corrupt JSON should succeed, got: %v", err)
	}
	defer func() { _ = s2.Close() }()

	var marker []byte
	if err := s2.db.View(func(tx *bbolt.Tx) error {
		marker = append([]byte(nil), tx.Bucket(bucketMeta).Get(keySchedulerIndexSchema)...)
		return nil
	}); err != nil {
		t.Fatalf("read schema marker: %v", err)
	}
	if !bytes.Equal(marker, schedulerIndexSchemaValue) {
		t.Fatalf("expected schema marker %q, got %q", string(schedulerIndexSchemaValue), string(marker))
	}

	if due, err := s2.DueReminders(base.Add(10 * time.Minute)); err != nil || len(due) != 1 || due[0].ID != remActive.ID {
		t.Fatalf("backfilled DueReminders: got %+v err=%v", due, err)
	}
	if incTrigs, err := s2.ListIncompleteReminderTriggers(); err != nil || len(incTrigs) != 1 || incTrigs[0].ID != trigs[0].ID {
		t.Fatalf("backfilled ListIncompleteReminderTriggers: got %+v err=%v", incTrigs, err)
	}
	if dueRules, err := s2.DueReflexRules(base.Add(20 * time.Minute)); err != nil || len(dueRules) != 1 || dueRules[0].ID != ruleSched.ID {
		t.Fatalf("backfilled DueReflexRules: got %+v err=%v", dueRules, err)
	}
	if incRuns, err := s2.ListIncompleteReflexRuleRuns(); err != nil || len(incRuns) != 1 || incRuns[0].ID != runs[0].ID {
		t.Fatalf("backfilled ListIncompleteReflexRuleRuns: got %+v err=%v", incRuns, err)
	}
	if pending, err := s2.ListPendingResumeWaitTickets(); err != nil || len(pending) != 1 || pending[0].TicketID != wtPendingRes.Ticket.TicketID {
		t.Fatalf("backfilled ListPendingResumeWaitTickets: got %+v err=%v", pending, err)
	}
	if expired, err := s2.ExpireDueWaitTicketsAtomic(base.Add(30 * time.Minute)); err != nil || len(expired) != 1 || expired[0].TicketID != wtOpenRes.Ticket.TicketID {
		t.Fatalf("backfilled ExpireDueWaitTicketsAtomic: got %+v err=%v", expired, err)
	}
}

func TestSchedulerIndexesExplicitWhitespaceIDNormalization(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "whitespace_ids.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	s.SetNowFunc(func() time.Time { return base })

	// 1. CreateReflexRule with padded explicit ID must return trimmed ID matching stored record.
	grant, err := s.CreateReflexGrant(model.ReflexAuthGrant{
		Status:      model.ReflexGrantActive,
		AllowNotify: true,
	})
	if err != nil {
		t.Fatalf("CreateReflexGrant: %v", err)
	}
	rule, err := s.CreateReflexRule(model.ReflexRule{
		ID:         " rule-ws-1 ",
		Name:       "ws-sched",
		Status:     model.ReflexRuleEnabled,
		GrantID:    grant.ID,
		Trigger:    model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule},
		NextFireAt: base.Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateReflexRule: %v", err)
	}
	if rule.ID != "rule-ws-1" {
		t.Fatalf("expected trimmed rule ID %q, got %q", "rule-ws-1", rule.ID)
	}
	if got, ok, err := s.GetReflexRule("rule-ws-1"); err != nil || !ok || got.ID != "rule-ws-1" {
		t.Fatalf("GetReflexRule: got=%+v ok=%v err=%v", got, ok, err)
	}

	// 2. CommitReminderFire with padded explicit trigger ID must normalize on create and never overwrite on replay.
	rem, err := s.AddReminderWithOptions(model.Reminder{Text: "ws rem", FireAt: base.Add(10 * time.Minute)})
	if err != nil {
		t.Fatalf("AddReminderWithOptions: %v", err)
	}
	_, createdTrigs, committed, err := s.CommitReminderFire(ReminderFirePlan{
		ReminderID:     rem.ID,
		ExpectedFireAt: rem.FireAt,
		NextStatus:     model.ReminderActive,
		NextFireAt:     base.Add(20 * time.Minute),
		LastFiredAt:    base.Add(10 * time.Minute),
		Triggers: []model.ReminderTrigger{
			{ID: " trig-ws-1 ", ScheduledAt: rem.FireAt, Status: model.ReminderTriggerRecorded},
		},
	})
	if err != nil || !committed || len(createdTrigs) != 1 {
		t.Fatalf("CommitReminderFire first: committed=%v trigs=%+v err=%v", committed, createdTrigs, err)
	}
	if createdTrigs[0].ID != "trig-ws-1" {
		t.Fatalf("expected trimmed trigger ID %q, got %q", "trig-ws-1", createdTrigs[0].ID)
	}
	if _, err := s.ConfirmReminderTrigger("trig-ws-1", "hmsg-ws-1", model.ReminderDeliveryDelivered, 1, "", "", "ok"); err != nil {
		t.Fatalf("ConfirmReminderTrigger: %v", err)
	}
	if got := indexBucketCount(t, s, bucketIdxReminderTriggersIncomp); got != 0 {
		t.Fatalf("expected 0 incomplete triggers after confirm, got %d", got)
	}

	// Re-firing with padded duplicate trigger ID must NOT overwrite the confirmed trigger.
	_, dupTrigs, committed2, err := s.CommitReminderFire(ReminderFirePlan{
		ReminderID:     rem.ID,
		ExpectedFireAt: base.Add(20 * time.Minute),
		NextStatus:     model.ReminderFired,
		LastFiredAt:    base.Add(20 * time.Minute),
		Triggers: []model.ReminderTrigger{
			{ID: " trig-ws-1 ", ScheduledAt: base.Add(20 * time.Minute), Status: model.ReminderTriggerRecorded},
		},
	})
	if err != nil || !committed2 || len(dupTrigs) != 0 {
		t.Fatalf("CommitReminderFire duplicate padded ID: committed=%v trigs=%+v err=%v", committed2, dupTrigs, err)
	}
	if got, ok, err := s.GetReminderTrigger("trig-ws-1"); err != nil || !ok || got.Status != model.ReminderTriggerConfirmed {
		t.Fatalf("expected confirmed trigger preserved, got=%+v ok=%v err=%v", got, ok, err)
	}
	if got := indexBucketCount(t, s, bucketIdxReminderTriggersIncomp); got != 0 {
		t.Fatalf("expected 0 incomplete triggers after duplicate padded fire, got %d", got)
	}

	// 3. CommitReflexRuleFire & UpdateReflexRuleRun with padded explicit run ID must normalize and prevent overwrite.
	slot1 := base.Add(10 * time.Minute)
	_, createdRuns, committedRule, err := s.CommitReflexRuleFire(ReflexRuleFirePlan{
		RuleID:          rule.ID,
		ExpectedVersion: rule.Version,
		ExpectedFireAt:  slot1,
		NextStatus:      model.ReflexRuleEnabled,
		NextFireAt:      base.Add(20 * time.Minute),
		LastFiredAt:     slot1,
		Runs: []model.ReflexRuleRun{
			{ID: " run-ws-1 ", TriggerSlot: &slot1, Status: model.ReflexRuleRunRecorded},
		},
	})
	if err != nil || !committedRule || len(createdRuns) != 1 {
		t.Fatalf("CommitReflexRuleFire first: committed=%v runs=%+v err=%v", committedRule, createdRuns, err)
	}
	if createdRuns[0].ID != "run-ws-1" {
		t.Fatalf("expected trimmed run ID %q, got %q", "run-ws-1", createdRuns[0].ID)
	}
	runToUpdate := createdRuns[0]
	runToUpdate.ID = " run-ws-1 "
	runToUpdate.Status = model.ReflexRuleRunSucceeded
	updatedRun, err := s.UpdateReflexRuleRun(runToUpdate)
	if err != nil {
		t.Fatalf("UpdateReflexRuleRun: %v", err)
	}
	if updatedRun.ID != "run-ws-1" {
		t.Fatalf("expected UpdateReflexRuleRun trimmed ID %q, got %q", "run-ws-1", updatedRun.ID)
	}
	if got := indexBucketCount(t, s, bucketIdxReflexRuleRunsIncomplete); got != 0 {
		t.Fatalf("expected 0 incomplete runs after Succeeded, got %d", got)
	}

	// Re-firing with padded duplicate run ID must NOT overwrite the Succeeded run or re-index it.
	slot2 := base.Add(20 * time.Minute)
	_, dupRuns, committedRule2, err := s.CommitReflexRuleFire(ReflexRuleFirePlan{
		RuleID:          rule.ID,
		ExpectedVersion: rule.Version,
		ExpectedFireAt:  slot2,
		NextStatus:      model.ReflexRuleEnabled,
		NextFireAt:      base.Add(30 * time.Minute),
		LastFiredAt:     slot2,
		Runs: []model.ReflexRuleRun{
			{ID: " run-ws-1 ", TriggerSlot: &slot2, Status: model.ReflexRuleRunRecorded},
		},
	})
	if err != nil || !committedRule2 || len(dupRuns) != 0 {
		t.Fatalf("CommitReflexRuleFire duplicate padded ID: committed=%v runs=%+v err=%v", committedRule2, dupRuns, err)
	}
	if got, ok, err := s.GetReflexRuleRun("run-ws-1"); err != nil || !ok || got.Status != model.ReflexRuleRunSucceeded {
		t.Fatalf("expected Succeeded run preserved, got=%+v ok=%v err=%v", got, ok, err)
	}
	if got := indexBucketCount(t, s, bucketIdxReflexRuleRunsIncomplete); got != 0 {
		t.Fatalf("expected 0 incomplete runs after duplicate padded fire, got %d", got)
	}

	// 4. RecordReflexQuestion with padded run.ID and empty j.ID must replay the original receipt without creating a second judgment.
	qRun := model.ReflexRuleRun{
		ID:          " evt-ws-1 ",
		RuleID:      rule.ID,
		RuleVersion: rule.Version,
		Status:      model.ReflexRuleRunRecorded,
	}
	qJudgment := model.ReflexPendingJudgment{
		RuleID:       rule.ID,
		RuleVersion:  rule.Version,
		Source:       "github",
		EventID:      "evt-1",
		EvidenceHash: "hash-ws-1",
		Reason:       "needs review",
		NextStep:     "confirm",
	}
	firstQ, err := s.RecordReflexQuestion(qRun, qJudgment)
	if err != nil {
		t.Fatalf("RecordReflexQuestion first: %v", err)
	}
	if firstQ.ID != "evt-ws-1" || firstQ.Duplicate {
		t.Fatalf("RecordReflexQuestion first unexpected: %+v", firstQ)
	}
	replayQ, err := s.RecordReflexQuestion(qRun, qJudgment)
	if err != nil {
		t.Fatalf("RecordReflexQuestion replay: %v", err)
	}
	if !replayQ.Duplicate || replayQ.ID != "evt-ws-1" || replayQ.JudgmentID != firstQ.JudgmentID {
		t.Fatalf("RecordReflexQuestion replay mismatch: first=%+v replay=%+v", firstQ, replayQ)
	}
	if got := indexBucketCount(t, s, bucketReflexJudgments); got != 1 {
		t.Fatalf("expected exactly 1 judgment after replay, got %d", got)
	}
}

func TestExpireDueWaitTicketsAtomicSkipsShortIndexKey(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "wait_short_index_key.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	s.SetNowFunc(func() time.Time { return base })

	armRes, err := s.ArmWaitTicketAtomic(model.WaitTicket{
		TaskID:     "task-short-key",
		SegmentID:  "seg-short-key",
		TargetKind: model.WaitTargetExternalCheck,
		TargetKey:  "job:short-key",
		DeadlineAt: base.Add(1 * time.Hour),
	})
	if err != nil {
		t.Fatalf("ArmWaitTicketAtomic: %v", err)
	}

	// Inject an abnormally short key that sorts before all valid 12-byte encoded timestamps.
	if err := s.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketIdxWaitTicketsDeadline).Put([]byte{0x00, 0x01}, nil)
	}); err != nil {
		t.Fatalf("inject short index key: %v", err)
	}

	// Before deadline: should still avoid opening a write transaction.
	txBefore := currentWriteTxID(t, s)
	expiredIdle, err := s.ExpireDueWaitTicketsAtomic(base.Add(30 * time.Minute))
	if err != nil {
		t.Fatalf("ExpireDueWaitTicketsAtomic idle: %v", err)
	}
	if len(expiredIdle) != 0 {
		t.Fatalf("expected 0 expired tickets before deadline, got %+v", expiredIdle)
	}
	if txAfterIdle := currentWriteTxID(t, s); txAfterIdle != txBefore {
		t.Fatalf("expected 0 write tx while idle with short key: before=%d after=%d", txBefore, txAfterIdle)
	}

	// After deadline: must skip the leading short key and expire the due ticket.
	expiredDue, err := s.ExpireDueWaitTicketsAtomic(base.Add(2 * time.Hour))
	if err != nil {
		t.Fatalf("ExpireDueWaitTicketsAtomic due: %v", err)
	}
	if len(expiredDue) != 1 || expiredDue[0].TicketID != armRes.Ticket.TicketID {
		t.Fatalf("expected due ticket %s expired despite leading short key, got %+v", armRes.Ticket.TicketID, expiredDue)
	}
}

func BenchmarkIdleSchedulerTickStorageScans(b *testing.B) {
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	now := base.Add(24 * time.Hour)

	for _, count := range []int{100, 1000, 5000} {
		b.Run(fmt.Sprintf("records=%d", count), func(b *testing.B) {
			dbPath := filepath.Join(b.TempDir(), fmt.Sprintf("bench_%d.db", count))
			s, err := Open(dbPath)
			if err != nil {
				b.Fatalf("Open: %v", err)
			}
			defer func() { _ = s.Close() }()
			s.SetNowFunc(func() time.Time { return now })

			// Seed N historical completed records in each of the 5 primary buckets
			// in a single write transaction to keep benchmark setup fast.
			if err := s.db.Update(func(tx *bbolt.Tx) error {
				for i := 0; i < count; i++ {
					remID := fmt.Sprintf("r%d", i+1)
					if err := putReminderTx(tx, model.Reminder{
						ID:          remID,
						Text:        "historical reminder",
						FireAt:      base.Add(time.Duration(i) * time.Second),
						LastFiredAt: base.Add(time.Duration(i) * time.Second),
						Status:      model.ReminderFired,
						CreatedAt:   base,
						UpdatedAt:   base,
					}); err != nil {
						return err
					}
					trigID := fmt.Sprintf("r%d@%d", i+1, i)
					if err := putReminderTriggerTx(tx, model.ReminderTrigger{
						ID:          trigID,
						ReminderID:  remID,
						ScheduledAt: base.Add(time.Duration(i) * time.Second),
						FiredAt:     base.Add(time.Duration(i) * time.Second),
						Status:      model.ReminderTriggerConfirmed,
						Delivery:    model.ReminderDeliveryDelivered,
						CreatedAt:   base,
						UpdatedAt:   base,
					}); err != nil {
						return err
					}
					ruleID := fmt.Sprintf("rule-%04d", i+1)
					if err := putReflexRuleTx(tx, model.ReflexRule{
						ID:        ruleID,
						Name:      "historical rule",
						Version:   1,
						Status:    model.ReflexRuleExpired,
						Trigger:   model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule},
						CreatedAt: base,
						UpdatedAt: base,
					}); err != nil {
						return err
					}
					runID := fmt.Sprintf("rule:%s|slot:%d", ruleID, i)
					if err := putReflexRuleRunTx(tx, model.ReflexRuleRun{
						ID:          runID,
						RunID:       fmt.Sprintf("rrun-%04d", i+1),
						RuleID:      ruleID,
						RuleVersion: 1,
						Status:      model.ReflexRuleRunSucceeded,
						CreatedAt:   base,
						UpdatedAt:   base,
					}); err != nil {
						return err
					}
					wtID := fmt.Sprintf("wt-%04d", i+1)
					if err := putWaitTicketTx(tx, model.WaitTicket{
						TicketID:     wtID,
						TaskID:       fmt.Sprintf("task-%d", i+1),
						SegmentID:    "seg-main",
						TargetKind:   model.WaitTargetExternalCheck,
						TargetKey:    fmt.Sprintf("job:%d", i+1),
						Status:       model.WaitTicketStatusFulfilled,
						ResumeStatus: model.WaitResumeCompleted,
						WakeupCount:  1,
						DeadlineAt:   base.Add(time.Duration(i) * time.Second),
						CreatedAt:    base,
						UpdatedAt:    base,
					}); err != nil {
						return err
					}
				}
				// Add one future-scheduled item in each due/deadline index so cursors are non-empty.
				if err := putReminderTx(tx, model.Reminder{
					ID:        fmt.Sprintf("r%d", count+1),
					Text:      "future reminder",
					FireAt:    now.Add(1 * time.Hour),
					Status:    model.ReminderActive,
					CreatedAt: now,
					UpdatedAt: now,
				}); err != nil {
					return err
				}
				if err := putReflexRuleTx(tx, model.ReflexRule{
					ID:         fmt.Sprintf("rule-%04d", count+1),
					Name:       "future rule",
					Version:    1,
					Status:     model.ReflexRuleEnabled,
					Trigger:    model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule},
					NextFireAt: now.Add(1 * time.Hour),
					CreatedAt:  now,
					UpdatedAt:  now,
				}); err != nil {
					return err
				}
				if err := putWaitTicketTx(tx, model.WaitTicket{
					TicketID:   fmt.Sprintf("wt-%04d", count+1),
					TaskID:     "task-future",
					SegmentID:  "seg-main",
					TargetKind: model.WaitTargetExternalCheck,
					TargetKey:  "job:future",
					Status:     model.WaitTicketStatusArmed,
					DeadlineAt: now.Add(1 * time.Hour),
					CreatedAt:  now,
					UpdatedAt:  now,
				}); err != nil {
					return err
				}
				return nil
			}); err != nil {
				b.Fatalf("seed benchmark data: %v", err)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := s.ListIncompleteReminderTriggers(); err != nil {
					b.Fatal(err)
				}
				if _, err := s.DueReminders(now); err != nil {
					b.Fatal(err)
				}
				if _, err := s.ListIncompleteReflexRuleRuns(); err != nil {
					b.Fatal(err)
				}
				if _, err := s.DueReflexRules(now); err != nil {
					b.Fatal(err)
				}
				if _, err := s.ExpireDueWaitTicketsAtomic(now); err != nil {
					b.Fatal(err)
				}
				if _, err := s.ListPendingResumeWaitTickets(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
