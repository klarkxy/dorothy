package storage

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"dorothy/internal/model"
	"go.etcd.io/bbolt"
)

func TestIdleSnapshotDeadlinesAndInvalidation(t *testing.T) {
	s, _ := openTestStore(t)
	now := time.Now().UTC()
	check := func(at time.Time, reminders, rules int, wait bool) {
		t.Helper()
		if r, err := s.DueReminders(at); err != nil || len(r) != reminders {
			t.Fatalf("reminders %d: %v", len(r), err)
		}
		if r, err := s.DueReflexRules(at); err != nil || len(r) != rules {
			t.Fatalf("rules %d: %v", len(r), err)
		}
		if due, pending, err := s.WaitTicketWork(at); err != nil || (due || len(pending) > 0) != wait {
			t.Fatalf("wait %v: %v", due, err)
		}
	}
	check(now, 0, 0, false)
	at := now.Add(time.Hour)
	rem, err := s.AddReminder("wake", at, "")
	if err != nil {
		t.Fatal(err)
	}
	rule, err := s.CreateReflexRule(model.ReflexRule{Status: model.ReflexRuleEnabled, Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule}, NextFireAt: at})
	if err != nil {
		t.Fatal(err)
	}
	save := func(w model.WaitTicket) {
		if err := s.db.Update(func(tx *bbolt.Tx) error { return putJSON(tx.Bucket(bucketWaitTickets), []byte("w"), w) }); err != nil {
			t.Fatal(err)
		}
	}
	save(model.WaitTicket{Status: model.WaitTicketStatusArmed, DeadlineAt: at})
	check(now, 0, 0, false)
	check(at.Add(-time.Nanosecond), 0, 0, false)
	check(at, 1, 1, true)
	check(now, 0, 0, false)
	rem.FireAt = now
	if err := s.UpdateReminder(rem); err != nil {
		t.Fatal(err)
	}
	rule.NextFireAt = now
	if err := s.SaveReflexRule(rule); err != nil {
		t.Fatal(err)
	}
	save(model.WaitTicket{Status: model.WaitTicketStatusFulfilled, ResumeStatus: model.WaitResumePending, WakeupCount: 1})
	check(now, 1, 1, true)
	if due, pending, err := s.WaitTicketWork(now); err != nil || due || len(pending) != 1 {
		t.Fatalf("retry alone should not trigger expiration: %v %v %v", due, pending, err)
	}
	if _, err := s.SetReminderStatus(rem.ID, model.ReminderCancelled); err != nil {
		t.Fatal(err)
	}
	rule.Status = model.ReflexRulePaused
	if err := s.SaveReflexRule(rule); err != nil {
		t.Fatal(err)
	}
	save(model.WaitTicket{Status: model.WaitTicketStatusCancelled})
	check(at, 0, 0, false)
}

func TestIdleRecoverySeesNewlyRecordedWork(t *testing.T) {
	s, _ := openTestStore(t)
	check := func(want int) {
		t.Helper()
		if rows, err := s.ListIncompleteReminderTriggers(); err != nil || len(rows) != want {
			t.Fatalf("triggers %d %v", len(rows), err)
		}
		if rows, err := s.ListIncompleteReflexRuleRuns(); err != nil || len(rows) != want {
			t.Fatalf("runs %d %v", len(rows), err)
		}
	}
	check(0)
	if err := s.db.Update(func(tx *bbolt.Tx) error {
		if err := putJSON(tx.Bucket(bucketReminderTriggers), []byte("t"), model.ReminderTrigger{Status: model.ReminderTriggerRecorded}); err != nil {
			return err
		}
		return putJSON(tx.Bucket(bucketReflexRuleRuns), []byte("r"), model.ReflexRuleRun{Status: model.ReflexRuleRunRecorded})
	}); err != nil {
		t.Fatal(err)
	}
	check(1)
	check(1)
}

func BenchmarkIdleReminders(b *testing.B) {
	s, err := Open(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UTC()
	if err := s.db.Update(func(tx *bbolt.Tx) error {
		for i := range 1000 {
			if err := putJSON(tx.Bucket(bucketReminders), []byte(fmt.Sprint(i)), model.Reminder{Status: model.ReminderActive, FireAt: now.Add(time.Hour)}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	for _, cold := range []bool{true, false} {
		name := "unchanged"
		if cold {
			name = "rescan"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if cold {
					s.reminderIdle.valid = false
				}
				if rows, err := s.DueReminders(now); err != nil || len(rows) != 0 {
					b.Fatal(rows, err)
				}
			}
		})
	}
}

func TestOlderIdleReaderCannotHideNewCommit(t *testing.T) {
	s, _ := openTestStore(t)
	now := time.Now().UTC()
	// A read may publish a negative hint after a newer reader has finished.
	// It must never be accepted in the new snapshot.
	var oldID int
	if err := s.db.View(func(tx *bbolt.Tx) error { oldID = tx.ID(); return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddReminder("immediate", now, ""); err != nil {
		t.Fatal(err)
	}
	s.reminderIdle = idleScan{valid: true, snapshot: oldID}
	rows, err := s.DueReminders(now)
	if err != nil || len(rows) != 1 {
		t.Fatalf("new commit hidden: %v %v", rows, err)
	}
}
