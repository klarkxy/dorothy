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
			if strings.TrimSpace(tr.ID) == "" {
				tr.ID = ReminderTriggerID(remID, tr.ScheduledAt)
			}
			if tr.Status == "" {
				tr.Status = model.ReminderTriggerRecorded
			}
			if tr.Delivery == "" {
				tr.Delivery = model.ReminderDeliveryPendingView
			}
			// Idempotent insert: never overwrite an existing trigger for the same slot.
			if tb.Get([]byte(tr.ID)) != nil {
				continue
			}
			tr.CreatedAt = now
			tr.UpdatedAt = now
			if err := putJSON(tb, []byte(tr.ID), tr); err != nil {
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
		if err := putJSON(rb, []byte(cur.ID), cur); err != nil {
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

// ListIncompleteReminderTriggers returns all triggers still in ReminderTriggerRecorded
// state awaiting history confirmation and delivery reconciliation after a crash/restart.
func (s *Store) ListIncompleteReminderTriggers() ([]model.ReminderTrigger, error) {
	out := make([]model.ReminderTrigger, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReminderTriggers)
		return b.ForEach(func(k, v []byte) error {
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

// ConfirmReminderTrigger marks a recorded trigger confirmed with its history
// message ID, delivery status, reachable client count, and optional follow-up
// or write-intent references. Already-viewed delivery status is never downgraded.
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
		if err := putJSON(b, key, tr); err != nil {
			return err
		}
		out = tr
		return nil
	})
	return out, err
}

// MarkReminderTriggerSkipped transitions an unconfirmed trigger to skipped with
// a reason. Already-confirmed or unverified triggers are left untouched.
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
		if strings.TrimSpace(detail) != "" {
			tr.Detail = strings.TrimSpace(detail)
		}
		tr.UpdatedAt = s.now()
		if err := putJSON(b, key, tr); err != nil {
			return err
		}
		out = tr
		return nil
	})
	return out, err
}

// MarkReminderTriggerUnverified records that an external side effect for this
// trigger could not be confirmed and must not be blindly replayed (V2-35).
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
		if err := putJSON(b, key, tr); err != nil {
			return err
		}
		out = tr
		return nil
	})
	return out, err
}

// AckReminderTriggerViewed marks a reminder trigger as viewed by a client (V2-46).
// Returns changed=false if the trigger was already viewed.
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
		if tr.Delivery == model.ReminderDeliveryViewed {
			out = tr
			return nil
		}
		tr.Delivery = model.ReminderDeliveryViewed
		tr.UpdatedAt = s.now()
		if err := putJSON(b, key, tr); err != nil {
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
		if bt != nil {
			tc := bt.Cursor()
			for k, v := tc.First(); k != nil; k, v = tc.Next() {
				var tr model.ReminderTrigger
				if err := json.Unmarshal(v, &tr); err != nil {
					continue
				}
				if tr.ReminderID != remID || tr.Status != model.ReminderTriggerRecorded {
					continue
				}
				tr.Status = model.ReminderTriggerSkipped
				tr.Detail = reason
				tr.UpdatedAt = now
				if err := putJSON(bt, k, tr); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return cancelled, err
}
