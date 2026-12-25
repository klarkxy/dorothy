package storage

import (
	"encoding/json"
	"sort"
	"sync"
	"time"

	"dorothy/internal/model"
	"go.etcd.io/bbolt"
)

// A negative result is valid only in the same committed snapshot, strictly
// before the earliest deadline. Any commit invalidates it, including writes
// from recovery, command handlers and other goroutines. No durable index or
// per-writer invalidation protocol is needed.
type idleScan struct {
	mu       sync.Mutex
	snapshot int
	valid    bool
	next     time.Time
}

func (h *idleScan) idle(tx *bbolt.Tx, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.valid && h.snapshot == tx.ID() && (h.next.IsZero() || now.Before(h.next))
}

func (h *idleScan) remember(tx *bbolt.Tx, next time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.snapshot, h.next, h.valid = tx.ID(), next, true
}

func earlierDeadline(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}
	return a
}

// WaitTicketWork returns pending retries from a read-only snapshot. If a
// deadline is due, the caller must arbitrate it atomically and reload retries
// after that transaction. A paused retry alone never requires a write.
func (s *Store) WaitTicketWork(now time.Time) (due bool, pending []model.WaitTicket, err error) {
	err = s.db.View(func(tx *bbolt.Tx) error {
		if s.waitIdle.idle(tx, now) {
			return nil
		}
		var next time.Time
		b := tx.Bucket(bucketWaitTickets)
		if b == nil {
			return nil
		}
		c := b.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var t model.WaitTicket
			if err := json.Unmarshal(v, &t); err != nil {
				return err
			}
			if t.Status.IsOpen() && !t.DeadlineAt.IsZero() {
				if !t.DeadlineAt.After(now) {
					due = true
					pending = nil
					return nil
				}
				next = earlierDeadline(next, t.DeadlineAt)
			}
			if (t.Status == model.WaitTicketStatusFulfilled || t.Status == model.WaitTicketStatusTimedOut) && t.ResumeStatus == model.WaitResumePending && t.WakeupCount == 1 {
				pending = append(pending, t)
			}
		}
		if len(pending) == 0 {
			s.waitIdle.remember(tx, next)
		}
		return nil
	})
	sort.Slice(pending, func(i, j int) bool { return comparePrefixedID(pending[i].TicketID, pending[j].TicketID, "wt-") < 0 })
	return due, pending, err
}
