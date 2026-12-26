package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"dorothy/internal/model"
	"go.etcd.io/bbolt"
)

var (
	// ErrReminderTriggerSkipped is returned when attempting to confirm or mark
	// unverified a trigger that was already skipped by a concurrent pause/cancel.
	ErrReminderTriggerSkipped = errors.New("storage: reminder trigger was skipped")

	// ErrTriggerNotAckable is returned when attempting to acknowledge a trigger
	// that has not completed (recorded) or was skipped.
	ErrTriggerNotAckable = errors.New("storage: reminder trigger is not acknowledgeable")
)

// ReminderTriggerID builds the deterministic idempotency key for a single
// (reminder_id, scheduled_at) trigger occurrence (P2-05, V2-35).
func ReminderTriggerID(reminderID string, scheduledAt time.Time) string {
	return strings.TrimSpace(reminderID) + "@" + scheduledAt.UTC().Format(time.RFC3339Nano)
}

// ReminderFirePlan describes the triggers and updated Reminder schedule to
// commit atomically in a single bbolt write transaction.
type ReminderFirePlan struct {
	ReminderID     string
	ExpectedFireAt time.Time
	NextStatus     model.ReminderStatus
	NextFireAt     time.Time
	LastFiredAt    time.Time
	Triggers       []model.ReminderTrigger
}

// CommitReminderFire atomically verifies that the reminder is still active and
// due at ExpectedFireAt, records each planned trigger idempotently by
// (ReminderID, ScheduledAt), and advances the Reminder's FireAt/Status/LastFiredAt
// in the same bbolt write transaction.
//
// It returns the updated Reminder, the slice of triggers newly created by this
// transaction (already-existing triggers are never overwritten or duplicated),
// and committed=false if the reminder was paused, cancelled, or concurrently modified.
func (s *Store) CommitReminderFire(plan ReminderFirePlan) (model.Reminder, []model.ReminderTrigger, bool, error) {
	remID := strings.TrimSpace(plan.ReminderID)
	if remID == "" {
		return model.Reminder{}, nil, false, errors.New("storage: reminder ID is required")
	}

	var updated model.Reminder
	var created []model.ReminderTrigger
	var committed bool

	err := s.db.Update(func(tx *bbolt.Tx) error {
		rb := tx.Bucket(bucketReminders)
		tb := tx.Bucket(bucketReminderTriggers)
		cur, ok, err := getJSON[model.Reminder](rb, []byte(remID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		// Re-verify live status and scheduled FireAt inside the write transaction
		// so a concurrent pause/cancel/reschedule immediately blocks firing.
		if cur.Status != model.ReminderActive {
			updated = cur
			return nil
		}
		if !plan.ExpectedFireAt.IsZero() && !cur.FireAt.Equal(plan.ExpectedFireAt.UTC()) {
			updated = cur
			return nil
		}

		now := s.now()
		for _, tr := range plan.Triggers {
			tr.ReminderID = remID
			if strings.TrimSpace(tr.ReminderText) == "" {
				tr.ReminderText = cur.Text
			}
			tr.ScheduledAt = tr.ScheduledAt.UTC()
			if tr.FiredAt.IsZero() {
				tr.FiredAt = now
			} else {
				tr.FiredAt = tr.FiredAt.UTC()
			}
			tr.ID = strings.TrimSpace(tr.ID)
			if tr.ID == "" {
				tr.ID = ReminderTriggerID(remID, tr.ScheduledAt)
			}
			if tr.Status == "" {
				tr.Status = model.ReminderTriggerRecorded
			}
			if tr.Status == model.ReminderTriggerSkipped {
				tr.Delivery = ""
			} else if tr.Delivery == "" {
				tr.Delivery = model.ReminderDeliveryPendingView
			}
			// Idempotent insert: never overwrite an existing trigger for the same slot.
			if tb.Get([]byte(tr.ID)) != nil {
				continue
			}
			tr.CreatedAt = now
			tr.UpdatedAt = now
			if err := putReminderTriggerTx(tx, tr); err != nil {
				return err
			}
			created = append(created, tr)
		}

		if plan.NextStatus != "" {
			cur.Status = plan.NextStatus
		}
		if !plan.NextFireAt.IsZero() {
			cur.FireAt = plan.NextFireAt.UTC()
		}
		if !plan.LastFiredAt.IsZero() {
			cur.LastFiredAt = plan.LastFiredAt.UTC()
		}
		cur.UpdatedAt = now
		if err := putReminderTx(tx, cur); err != nil {
			return err
		}
		updated = cur
		committed = true
		return nil
	})
	return updated, created, committed, err
}

// GetReminderTrigger retrieves a single durable ReminderTrigger by ID.
func (s *Store) GetReminderTrigger(id string) (model.ReminderTrigger, bool, error) {
	var out model.ReminderTrigger
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		tr, ok, err := getJSON[model.ReminderTrigger](tx.Bucket(bucketReminderTriggers), []byte(strings.TrimSpace(id)))
		if err != nil {
			return err
		}
		out = tr
		found = ok
		return nil
	})
	return out, found, err
}

// ListReminderTriggers lists durable reminder trigger records sorted by
// ScheduledAt ascending (then ID ascending). Optional filters restrict results
// to a specific reminderID and/or triggers currently marked pending_view.
func (s *Store) ListReminderTriggers(reminderID string, pendingViewOnly bool) ([]model.ReminderTrigger, error) {
	return s.ListRecentReminderTriggers(reminderID, pendingViewOnly, 0)
}

func sortReminderTriggers(items []model.ReminderTrigger) {
	sort.Slice(items, func(i, j int) bool {
		if !items[i].ScheduledAt.Equal(items[j].ScheduledAt) {
			return items[i].ScheduledAt.Before(items[j].ScheduledAt)
		}
		return items[i].ID < items[j].ID
	})
}

// ListRecentReminderTriggers returns up to limit most recent matching triggers
// in chronological order (oldest to newest). When limit <= 0, all matching
// triggers are returned.
func (s *Store) ListRecentReminderTriggers(reminderID string, pendingViewOnly bool, limit int) ([]model.ReminderTrigger, error) {
	remFilter := strings.TrimSpace(reminderID)
	out := make([]model.ReminderTrigger, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReminderTriggers)
		return b.ForEach(func(k, v []byte) error {
			var tr model.ReminderTrigger
			if err := json.Unmarshal(v, &tr); err != nil {
				return fmt.Errorf("storage: unmarshal reminder trigger %q: %w", string(k), err)
			}
			if remFilter != "" && tr.ReminderID != remFilter {
				return nil
			}
			if pendingViewOnly && (tr.Delivery != model.ReminderDeliveryPendingView || (tr.Status != model.ReminderTriggerConfirmed && tr.Status != model.ReminderTriggerUnverified)) {
				return nil
			}
			out = append(out, tr)
			if limit > 0 && len(out) >= limit*4 {
				sortReminderTriggers(out)
				out = append([]model.ReminderTrigger(nil), out[len(out)-limit:]...)
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sortReminderTriggers(out)
	if limit > 0 && len(out) > limit {
		out = append([]model.ReminderTrigger(nil), out[len(out)-limit:]...)
	}
	return out, nil
}

// ListIncompleteReminderTriggers returns all triggers still in ReminderTriggerRecorded
// state awaiting history confirmation and delivery reconciliation after a crash/restart.
func (s *Store) ListIncompleteReminderTriggers() ([]model.ReminderTrigger, error) {
	out := make([]model.ReminderTrigger, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		idx := tx.Bucket(bucketIdxReminderTriggersIncomp)
		b := tx.Bucket(bucketReminderTriggers)
		if idx == nil || b == nil {
			return nil
		}
		return idx.ForEach(func(k, _ []byte) error {
			v := b.Get(k)
			if v == nil {
				return nil
			}
			var tr model.ReminderTrigger
			if err := json.Unmarshal(v, &tr); err != nil {
				return fmt.Errorf("storage: unmarshal reminder trigger %q: %w", string(k), err)
			}
			if tr.Status == model.ReminderTriggerRecorded {
				out = append(out, tr)
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ScheduledAt.Equal(out[j].ScheduledAt) {
			return out[i].ScheduledAt.Before(out[j].ScheduledAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// EnqueueReminderFollowUpIdempotent atomically verifies that the reminder is not
// paused/cancelled and the trigger is not skipped, deduplicates any existing
// QueueReminderFired item for triggerID, and enqueues + links FollowUpQueueID
// in a single bbolt transaction so a crash before confirmation never duplicates
// the inference follow-up.
func (s *Store) EnqueueReminderFollowUpIdempotent(
	reminderID string,
	triggerID string,
	payload any,
	segmentID string,
	epoch uint64,
) (model.QueueItem, bool, error) {
	remID := strings.TrimSpace(reminderID)
	trigID := strings.TrimSpace(triggerID)
	if remID == "" || trigID == "" {
		return model.QueueItem{}, false, errors.New("storage: reminder_id and trigger_id are required")
	}
	payloadStr, err := encodeQueuePayload(payload)
	if err != nil {
		return model.QueueItem{}, false, err
	}

	var out model.QueueItem
	var newlyEnqueued bool
	err = s.db.Update(func(tx *bbolt.Tx) error {
		rb := tx.Bucket(bucketReminders)
		tb := tx.Bucket(bucketReminderTriggers)
		bq := tx.Bucket(bucketQueue)

		rem, remOK, err := getJSON[model.Reminder](rb, []byte(remID))
		if err != nil {
			return err
		}
		if !remOK || rem.Status == model.ReminderPaused || rem.Status == model.ReminderCancelled {
			return ErrReminderTriggerSkipped
		}

		tr, trOK, err := getJSON[model.ReminderTrigger](tb, []byte(trigID))
		if err != nil {
			return err
		}
		if !trOK {
			return ErrNotFound
		}
		if tr.Status == model.ReminderTriggerSkipped {
			return ErrReminderTriggerSkipped
		}

		// Deduplicate against already-linked FollowUpQueueID or any existing
		// QueueReminderFired item with RefID == triggerID.
		if strings.TrimSpace(tr.FollowUpQueueID) != "" {
			if existing, ok, err := getJSON[model.QueueItem](bq, []byte(tr.FollowUpQueueID)); err == nil && ok {
				out = existing
				return nil
			}
		}
		c := bq.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var item model.QueueItem
			if err := json.Unmarshal(v, &item); err != nil {
				continue
			}
			if item.Kind == model.QueueReminderFired && item.RefID == trigID {
				out = item
				tr.FollowUpQueueID = item.ID
				tr.UpdatedAt = s.now()
				return putReminderTriggerTx(tx, tr)
			}
		}

		seq, err := nextCounter(tx, keySeqQueue)
		if err != nil {
			return err
		}
		key := queueKey(seq)
		now := s.now()
		out = model.QueueItem{
			ID:           string(key),
			Kind:         model.QueueReminderFired,
			Status:       model.QueuePending,
			Payload:      payloadStr,
			RefID:        trigID,
			WakeupRole:   model.WakeupRoleNonHuman,
			SegmentID:    strings.TrimSpace(segmentID),
			AttemptEpoch: epoch,
			CreatedAt:    now,
			UpdatedAt:    now,
		}
		if err := putJSON(bq, key, out); err != nil {
			return err
		}
		tr.FollowUpQueueID = out.ID
		tr.UpdatedAt = now
		if err := putReminderTriggerTx(tx, tr); err != nil {
			return err
		}
		newlyEnqueued = true
		return nil
	})
	return out, newlyEnqueued, err
}

// ConfirmReminderTrigger marks a recorded trigger confirmed with its history
// message ID, delivery status, reachable client count, and optional follow-up
// or write-intent references. Already-skipped triggers are never overwritten
// (returns ErrReminderTriggerSkipped), and already-viewed delivery status is
// never downgraded.
func (s *Store) ConfirmReminderTrigger(
	id string,
	historyMsgID string,
	delivery model.ReminderDeliveryState,
	reachableClients int,
	followUpQueueID string,
	writeIntentKey string,
	detail string,
) (model.ReminderTrigger, error) {
	key := []byte(strings.TrimSpace(id))
	var out model.ReminderTrigger
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReminderTriggers)
		tr, ok, err := getJSON[model.ReminderTrigger](b, key)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if tr.Status == model.ReminderTriggerSkipped {
			out = tr
			return ErrReminderTriggerSkipped
		}
		tr.Status = model.ReminderTriggerConfirmed
		if strings.TrimSpace(historyMsgID) != "" {
			tr.HistoryMsgID = strings.TrimSpace(historyMsgID)
		}
		if tr.Delivery != model.ReminderDeliveryViewed && delivery != "" {
			tr.Delivery = delivery
		}
		if reachableClients > tr.ReachableClients {
			tr.ReachableClients = reachableClients
		}
		if strings.TrimSpace(followUpQueueID) != "" {
			tr.FollowUpQueueID = strings.TrimSpace(followUpQueueID)
		}
		if strings.TrimSpace(writeIntentKey) != "" {
			tr.WriteIntentKey = strings.TrimSpace(writeIntentKey)
		}
		if strings.TrimSpace(detail) != "" {
			tr.Detail = strings.TrimSpace(detail)
		}
		tr.UpdatedAt = s.now()
		if err := putReminderTriggerTx(tx, tr); err != nil {
			return err
		}
		out = tr
		return nil
	})
	return out, err
}

// RecordReminderTriggerDelivered updates delivery metadata after pushing a
// notification to at least one reachable client without downgrading viewed state
// or mutating skipped triggers.
func (s *Store) RecordReminderTriggerDelivered(id string, reachableClients int) (model.ReminderTrigger, error) {
	key := []byte(strings.TrimSpace(id))
	var out model.ReminderTrigger
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReminderTriggers)
		tr, ok, err := getJSON[model.ReminderTrigger](b, key)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if tr.Status == model.ReminderTriggerSkipped {
			out = tr
			return ErrReminderTriggerSkipped
		}
		if reachableClients > tr.ReachableClients {
			tr.ReachableClients = reachableClients
		}
		if reachableClients > 0 && tr.Delivery != model.ReminderDeliveryViewed {
			tr.Delivery = model.ReminderDeliveryDelivered
		}
		tr.UpdatedAt = s.now()
		if err := putReminderTriggerTx(tx, tr); err != nil {
			return err
		}
		out = tr
		return nil
	})
	return out, err
}

// MarkReminderTriggerSkipped transitions an unconfirmed trigger to skipped with
// a reason and clears its Delivery state. Already-confirmed or unverified
// triggers are left untouched.
func (s *Store) MarkReminderTriggerSkipped(id, detail string) (model.ReminderTrigger, error) {
	key := []byte(strings.TrimSpace(id))
	var out model.ReminderTrigger
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReminderTriggers)
		tr, ok, err := getJSON[model.ReminderTrigger](b, key)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if tr.Status != model.ReminderTriggerRecorded {
			out = tr
			return nil
		}
		tr.Status = model.ReminderTriggerSkipped
		tr.Delivery = ""
		if strings.TrimSpace(detail) != "" {
			tr.Detail = strings.TrimSpace(detail)
		}
		tr.UpdatedAt = s.now()
		if err := putReminderTriggerTx(tx, tr); err != nil {
			return err
		}
		out = tr
		return nil
	})
	return out, err
}

// MarkReminderTriggerUnverified records that an external side effect for this
// trigger could not be confirmed and must not be blindly replayed (V2-35).
// Already-skipped triggers are never overwritten.
func (s *Store) MarkReminderTriggerUnverified(
	id string,
	historyMsgID string,
	delivery model.ReminderDeliveryState,
	reachableClients int,
	writeIntentKey string,
	detail string,
) (model.ReminderTrigger, error) {
	key := []byte(strings.TrimSpace(id))
	var out model.ReminderTrigger
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReminderTriggers)
		tr, ok, err := getJSON[model.ReminderTrigger](b, key)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if tr.Status == model.ReminderTriggerSkipped {
			out = tr
			return ErrReminderTriggerSkipped
		}
		tr.Status = model.ReminderTriggerUnverified
		if strings.TrimSpace(historyMsgID) != "" {
			tr.HistoryMsgID = strings.TrimSpace(historyMsgID)
		}
		if tr.Delivery != model.ReminderDeliveryViewed && delivery != "" {
			tr.Delivery = delivery
		}
		if reachableClients > tr.ReachableClients {
			tr.ReachableClients = reachableClients
		}
		if strings.TrimSpace(writeIntentKey) != "" {
			tr.WriteIntentKey = strings.TrimSpace(writeIntentKey)
		}
		if strings.TrimSpace(detail) != "" {
			tr.Detail = strings.TrimSpace(detail)
		}
		tr.UpdatedAt = s.now()
		if err := putReminderTriggerTx(tx, tr); err != nil {
			return err
		}
		out = tr
		return nil
	})
	return out, err
}

// AckReminderTriggerViewed marks a confirmed or unverified reminder trigger as
// viewed by a client (V2-46). Skipped or still-recorded triggers return
// ErrTriggerNotAckable. Returns changed=false if already viewed.
func (s *Store) AckReminderTriggerViewed(id string) (model.ReminderTrigger, bool, error) {
	key := []byte(strings.TrimSpace(id))
	var out model.ReminderTrigger
	var changed bool
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReminderTriggers)
		tr, ok, err := getJSON[model.ReminderTrigger](b, key)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if tr.Status != model.ReminderTriggerConfirmed && tr.Status != model.ReminderTriggerUnverified {
			return fmt.Errorf("%w (%s)", ErrTriggerNotAckable, tr.Status)
		}
		if tr.Delivery == model.ReminderDeliveryViewed {
			out = tr
			return nil
		}
		tr.Delivery = model.ReminderDeliveryViewed
		tr.UpdatedAt = s.now()
		if err := putReminderTriggerTx(tx, tr); err != nil {
			return err
		}
		out = tr
		changed = true
		return nil
	})
	return out, changed, err
}

// PendingViewReminderCount returns the number of confirmed/unverified reminder
// triggers that fired with no reachable client and have not yet been viewed (V2-46).
func (s *Store) PendingViewReminderCount() (int, error) {
	var count int
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReminderTriggers)
		return b.ForEach(func(_, v []byte) error {
			var tr model.ReminderTrigger
			if err := json.Unmarshal(v, &tr); err != nil {
				return err
			}
			if (tr.Status == model.ReminderTriggerConfirmed || tr.Status == model.ReminderTriggerUnverified) &&
				tr.Delivery == model.ReminderDeliveryPendingView {
				count++
			}
			return nil
		})
	})
	return count, err
}

// CancelReminderFollowUps cancels any non-terminal QueueReminderFired items
// belonging to reminderID and skips any unconfirmed ReminderTriggerRecorded
// entries for that reminder so pause/cancel immediately stops downstream work.
func (s *Store) CancelReminderFollowUps(reminderID, reason string) (int, error) {
	remID := strings.TrimSpace(reminderID)
	if remID == "" {
		return 0, nil
	}
	var cancelled int
	err := s.db.Update(func(tx *bbolt.Tx) error {
		now := s.now()

		bq := tx.Bucket(bucketQueue)
		if bq != nil {
			c := bq.Cursor()
			for k, v := c.First(); k != nil; k, v = c.Next() {
				var item model.QueueItem
				if err := json.Unmarshal(v, &item); err != nil {
					return fmt.Errorf("storage: unmarshal queue item %q: %w", string(k), err)
				}
				if item.Kind != model.QueueReminderFired {
					continue
				}
				if item.Status == model.QueueDone || item.Status == model.QueueCancelled {
					continue
				}
				matched := item.RefID == remID || strings.HasPrefix(item.RefID, remID+"@")
				if !matched && strings.TrimSpace(item.Payload) != "" {
					var payload struct {
						ReminderID string `json:"reminder_id"`
					}
					if json.Unmarshal([]byte(item.Payload), &payload) == nil && payload.ReminderID == remID {
						matched = true
					}
				}
				if !matched {
					continue
				}
				item.Status = model.QueueCancelled
				item.LastError = reason
				item.UpdatedAt = now
				if err := putJSON(bq, k, item); err != nil {
					return err
				}
				cancelled++
			}
		}

		bt := tx.Bucket(bucketReminderTriggers)
		idx := tx.Bucket(bucketIdxReminderTriggersIncomp)
		if bt != nil && idx != nil {
			var toSkip []model.ReminderTrigger
			_ = idx.ForEach(func(k, _ []byte) error {
				v := bt.Get(k)
				if v == nil {
					return nil
				}
				var tr model.ReminderTrigger
				if err := json.Unmarshal(v, &tr); err != nil {
					return nil
				}
				if tr.ReminderID != remID || tr.Status != model.ReminderTriggerRecorded {
					return nil
				}
				toSkip = append(toSkip, tr)
				return nil
			})
			for _, tr := range toSkip {
				tr.Status = model.ReminderTriggerSkipped
				tr.Delivery = ""
				tr.Detail = reason
				tr.UpdatedAt = now
				if err := putReminderTriggerTx(tx, tr); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return cancelled, err
}
