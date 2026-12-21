package storage

import (
	"testing"
	"time"

	"dorothy/internal/model"
)

func TestPersistedChildArbitratesDeadlineOnce(t *testing.T) {
	for _, mode := range []string{"restart", "edited", "unversioned", "attempt", "tick", "late", "version", "unverified", "other-parent"} {
		t.Run(mode, func(t *testing.T) {
			s, _ := openTestStore(t)
			now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
			s.SetNowFunc(func() time.Time { return now })
			deadline := now.Add(time.Hour)
			expected := "v2"
			if mode == "unversioned" {
				expected = ""
			}
			reg, err := s.ArmWaitTicketAtomic(model.WaitTicket{TaskID: "parent", SegmentID: "segment", TargetKind: model.WaitTargetChildTask, TargetRef: "child", ExpectedTargetVersion: expected, DeadlineAt: deadline, Condition: model.WaitWakeupCondition{ExpectedStatus: "completed"}})
			if err != nil {
				t.Fatal(err)
			}
			parent := "parent"
			if mode == "other-parent" {
				parent = "unrelated"
			}
			if _, err := s.CreateTask(model.ManagedTask{ID: "child", ParentTaskID: parent, Status: "in_progress", Title: "child"}); err != nil {
				t.Fatal(err)
			}
			now = deadline.Add(-time.Minute)
			if mode == "late" {
				now = deadline
			}
			_, err = s.UpdateTaskWithVersion("child", nil, "test", func(c *model.ManagedTask) error {
				c.Status = "completed"
				c.NeedsVerification = mode == "unverified"
				if mode == "version" {
					c.Version++
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			// No delivery: the process stopped between persistence and the callback.
			now = deadline.Add(time.Minute)
			if mode == "edited" || mode == "unversioned" || mode == "attempt" {
				edited, err := s.UpdateTaskWithVersion("child", nil, "test", func(c *model.ManagedTask) error {
					c.Title = "after the deadline"
					c.Status = "completed"
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				if mode == "attempt" {
					edited, _, err = s.UpdateTaskAndAttemptAtomic("child", "", nil, "test", func(task *model.ManagedTask, _ *model.TaskAttempt) error { task.ProgressNote = "edited"; return nil })
					if err != nil {
						t.Fatal(err)
					}
				}
				in, ok := CompletedChildReceipt(reg.Ticket, edited)
				if !ok || edited.Version <= 2 || in.TargetVersion != "v2" || !in.ReceivedAt.Equal(deadline.Add(-time.Minute)) {
					t.Fatalf("changed completion stamp: %+v", in)
				}
			}
			if mode == "tick" {
				if _, err := s.ExpireDueWaitTicketsAtomic(now); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if _, err := s.ReconcileWaitTicketsForStartupAtomic(now, nil); err != nil {
					t.Fatal(err)
				}
			}
			got, ok, err := s.GetWaitTicket(reg.Ticket.TicketID)
			if err != nil || !ok || got.WakeupCount != 1 {
				t.Fatalf("wakeup: %+v %v", got, err)
			}
			timely := mode == "restart" || mode == "tick" || mode == "edited" || mode == "unversioned" || mode == "attempt"
			if timely && (got.Status != model.WaitTicketStatusFulfilled || got.Outcome == nil || got.Outcome.TargetVersion != "v2" || len(got.Evidence) != 1 || !got.Evidence[0].ReceivedAt.Before(deadline)) {
				t.Fatalf("missed timely completion: %+v", got)
			}
			if !timely && got.Status != model.WaitTicketStatusTimedOut {
				t.Fatalf("unexpected completion: %+v", got)
			}
			counts, err := s.GetWaitTicketCounters()
			if err != nil || counts.EffectiveWakeups != 1 || counts.TicketsFulfilled+counts.TicketsTimedOut != 1 {
				t.Fatalf("duplicate wakeup: %+v %v", counts, err)
			}
		})
	}
}
