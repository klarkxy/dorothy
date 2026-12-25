package storage

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"dorothy/internal/model"
	"go.etcd.io/bbolt"
)

const timeKeyLen = 12

var (
	bucketIdxRemindersDue             = []byte("idx_reminders_due")
	bucketIdxReminderTriggersIncomp   = []byte("idx_reminder_triggers_incomplete")
	bucketIdxReflexRulesDue           = []byte("idx_reflex_rules_due")
	bucketIdxReflexRuleRunsIncomplete = []byte("idx_reflex_rule_runs_incomplete")
	bucketIdxWaitTicketsDeadline      = []byte("idx_wait_tickets_deadline")
	bucketIdxWaitTicketsPendingResume = []byte("idx_wait_tickets_pending_resume")

	keySchedulerIndexSchema   = []byte("schema:scheduler_indexes:v1")
	schedulerIndexSchemaValue = []byte("1")
)

var schedulerIndexBuckets = [][]byte{
	bucketIdxRemindersDue,
	bucketIdxReminderTriggersIncomp,
	bucketIdxReflexRulesDue,
	bucketIdxReflexRuleRunsIncomplete,
	bucketIdxWaitTicketsDeadline,
	bucketIdxWaitTicketsPendingResume,
}

// encodeTimeKey encodes t in UTC into a 12-byte big-endian sortable key
// preserving strict chronological ordering across all int64 Unix seconds and
// nanosecond offsets.
func encodeTimeKey(t time.Time) [timeKeyLen]byte {
	u := t.UTC()
	var buf [timeKeyLen]byte
	// Flip the sign bit so signed int64 seconds order monotonically as unsigned big-endian.
	sec := uint64(u.Unix()) ^ (uint64(1) << 63)
	binary.BigEndian.PutUint64(buf[:8], sec)
	binary.BigEndian.PutUint32(buf[8:12], uint32(u.Nanosecond()))
	return buf
}

func timeIDIndexKey(t time.Time, id string) []byte {
	ts := encodeTimeKey(t)
	key := make([]byte, timeKeyLen+len(id))
	copy(key[:timeKeyLen], ts[:])
	copy(key[timeKeyLen:], id)
	return key
}

func reminderDueIndexed(r model.Reminder) bool {
	return r.Status == model.ReminderActive && !r.FireAt.IsZero() && strings.TrimSpace(r.ID) != ""
}

func reminderTriggerIncompleteIndexed(tr model.ReminderTrigger) bool {
	return tr.Status == model.ReminderTriggerRecorded && strings.TrimSpace(tr.ID) != ""
}

func reflexRuleDueIndexed(r model.ReflexRule) bool {
	return r.Status == model.ReflexRuleEnabled &&
		r.Trigger.Kind == model.ReflexTriggerSchedule &&
		!r.NextFireAt.IsZero() &&
		strings.TrimSpace(r.ID) != ""
}

func reflexRuleRunIncompleteIndexed(run model.ReflexRuleRun) bool {
	return run.Status == model.ReflexRuleRunRecorded && strings.TrimSpace(run.ID) != ""
}

func waitTicketDeadlineIndexed(t model.WaitTicket) bool {
	return t.Status.IsOpen() && !t.DeadlineAt.IsZero() && strings.TrimSpace(t.TicketID) != ""
}

func waitTicketPendingResumeIndexed(t model.WaitTicket) bool {
	return (t.Status == model.WaitTicketStatusFulfilled || t.Status == model.WaitTicketStatusTimedOut) &&
		t.ResumeStatus == model.WaitResumePending &&
		t.WakeupCount == 1 &&
		strings.TrimSpace(t.TicketID) != ""
}

func ensureBucketTx(tx *bbolt.Tx, name []byte) (*bbolt.Bucket, error) {
	if b := tx.Bucket(name); b != nil {
		return b, nil
	}
	return tx.CreateBucketIfNotExists(name)
}

// putReminderTx atomically persists a Reminder and updates bucketIdxRemindersDue.
func putReminderTx(tx *bbolt.Tx, r model.Reminder) error {
	rb := tx.Bucket(bucketReminders)
	if rb == nil {
		return errors.New("storage: reminders bucket missing")
	}
	idx, err := ensureBucketTx(tx, bucketIdxRemindersDue)
	if err != nil {
		return err
	}
	key := []byte(r.ID)
	prev, hadPrev, err := getJSON[model.Reminder](rb, key)
	if err != nil {
		return err
	}
	if err := putJSON(rb, key, r); err != nil {
		return err
	}
	oldIndexed := hadPrev && reminderDueIndexed(prev)
	newIndexed := reminderDueIndexed(r)
	if oldIndexed {
		oldKey := timeIDIndexKey(prev.FireAt, prev.ID)
		if !newIndexed || !bytes.Equal(oldKey, timeIDIndexKey(r.FireAt, r.ID)) {
			if err := idx.Delete(oldKey); err != nil {
				return err
			}
		} else {
			return nil
		}
	}
	if newIndexed {
		if err := idx.Put(timeIDIndexKey(r.FireAt, r.ID), nil); err != nil {
			return err
		}
	}
	return nil
}

// putReminderTriggerTx atomically persists a ReminderTrigger and updates
// bucketIdxReminderTriggersIncomp.
func putReminderTriggerTx(tx *bbolt.Tx, tr model.ReminderTrigger) error {
	tb := tx.Bucket(bucketReminderTriggers)
	if tb == nil {
		return errors.New("storage: reminder_triggers bucket missing")
	}
	idx, err := ensureBucketTx(tx, bucketIdxReminderTriggersIncomp)
	if err != nil {
		return err
	}
	tr.ID = strings.TrimSpace(tr.ID)
	key := []byte(tr.ID)
	if err := putJSON(tb, key, tr); err != nil {
		return err
	}
	if reminderTriggerIncompleteIndexed(tr) {
		return idx.Put(key, nil)
	}
	return idx.Delete(key)
}

// putReflexRuleTx atomically persists a ReflexRule and updates bucketIdxReflexRulesDue.
func putReflexRuleTx(tx *bbolt.Tx, r model.ReflexRule) error {
	rb := tx.Bucket(bucketReflexRules)
	if rb == nil {
		return errors.New("storage: reflex_rules bucket missing")
	}
	idx, err := ensureBucketTx(tx, bucketIdxReflexRulesDue)
	if err != nil {
		return err
	}
	r.ID = strings.TrimSpace(r.ID)
	key := []byte(r.ID)
	prev, hadPrev, err := getJSON[model.ReflexRule](rb, key)
	if err != nil {
		return err
	}
	if err := putJSON(rb, key, r); err != nil {
		return err
	}
	oldIndexed := hadPrev && reflexRuleDueIndexed(prev)
	newIndexed := reflexRuleDueIndexed(r)
	if oldIndexed {
		oldKey := timeIDIndexKey(prev.NextFireAt, prev.ID)
		if !newIndexed || !bytes.Equal(oldKey, timeIDIndexKey(r.NextFireAt, r.ID)) {
			if err := idx.Delete(oldKey); err != nil {
				return err
			}
		} else {
			return nil
		}
	}
	if newIndexed {
		if err := idx.Put(timeIDIndexKey(r.NextFireAt, r.ID), nil); err != nil {
			return err
		}
	}
	return nil
}

// putReflexRuleRunTx atomically persists a ReflexRuleRun and updates
// bucketIdxReflexRuleRunsIncomplete.
func putReflexRuleRunTx(tx *bbolt.Tx, run model.ReflexRuleRun) error {
	lb := tx.Bucket(bucketReflexRuleRuns)
	if lb == nil {
		return errors.New("storage: reflex_rule_runs bucket missing")
	}
	idx, err := ensureBucketTx(tx, bucketIdxReflexRuleRunsIncomplete)
	if err != nil {
		return err
	}
	run.ID = strings.TrimSpace(run.ID)
	key := []byte(run.ID)
	if err := putJSON(lb, key, run); err != nil {
		return err
	}
	if reflexRuleRunIncompleteIndexed(run) {
		return idx.Put(key, nil)
	}
	return idx.Delete(key)
}

// putWaitTicketTx atomically persists a WaitTicket and updates both
// bucketIdxWaitTicketsDeadline and bucketIdxWaitTicketsPendingResume.
func putWaitTicketTx(tx *bbolt.Tx, t model.WaitTicket) error {
	bt, err := ensureBucketTx(tx, bucketWaitTickets)
	if err != nil {
		return err
	}
	deadlineIdx, err := ensureBucketTx(tx, bucketIdxWaitTicketsDeadline)
	if err != nil {
		return err
	}
	resumeIdx, err := ensureBucketTx(tx, bucketIdxWaitTicketsPendingResume)
	if err != nil {
		return err
	}
	t.TicketID = strings.TrimSpace(t.TicketID)
	key := []byte(t.TicketID)
	prev, hadPrev, err := getJSON[model.WaitTicket](bt, key)
	if err != nil {
		return err
	}
	if err := putJSON(bt, key, t); err != nil {
		return err
	}

	oldDeadline := hadPrev && waitTicketDeadlineIndexed(prev)
	newDeadline := waitTicketDeadlineIndexed(t)
	if oldDeadline {
		oldKey := timeIDIndexKey(prev.DeadlineAt, prev.TicketID)
		if !newDeadline || !bytes.Equal(oldKey, timeIDIndexKey(t.DeadlineAt, t.TicketID)) {
			if err := deadlineIdx.Delete(oldKey); err != nil {
				return err
			}
		} else {
			newDeadline = false
		}
	}
	if newDeadline {
		if err := deadlineIdx.Put(timeIDIndexKey(t.DeadlineAt, t.TicketID), nil); err != nil {
			return err
		}
	}

	if waitTicketPendingResumeIndexed(t) {
		if err := resumeIdx.Put(key, nil); err != nil {
			return err
		}
	} else {
		if err := resumeIdx.Delete(key); err != nil {
			return err
		}
	}
	return nil
}

// ensureSchedulerIndexesTx performs a one-time idempotent backfill of all six
// scheduler secondary index buckets when opening an older database without the
// index schema marker in bucketMeta.
func ensureSchedulerIndexesTx(tx *bbolt.Tx) error {
	meta := tx.Bucket(bucketMeta)
	if meta == nil {
		return errors.New("storage: meta bucket missing")
	}
	if bytes.Equal(meta.Get(keySchedulerIndexSchema), schedulerIndexSchemaValue) {
		return nil
	}

	// Recreate index buckets cleanly so backfill is fully idempotent.
	for _, name := range schedulerIndexBuckets {
		if tx.Bucket(name) != nil {
			if err := tx.DeleteBucket(name); err != nil {
				return fmt.Errorf("reset index bucket %q: %w", string(name), err)
			}
		}
		if _, err := tx.CreateBucket(name); err != nil {
			return fmt.Errorf("create index bucket %q: %w", string(name), err)
		}
	}

	idxRemDue := tx.Bucket(bucketIdxRemindersDue)
	if rb := tx.Bucket(bucketReminders); rb != nil {
		if err := rb.ForEach(func(k, v []byte) error {
			var r model.Reminder
			if err := json.Unmarshal(v, &r); err != nil {
				return fmt.Errorf("backfill reminder %q: %w", string(k), err)
			}
			if reminderDueIndexed(r) {
				return idxRemDue.Put(timeIDIndexKey(r.FireAt, r.ID), nil)
			}
			return nil
		}); err != nil {
			return err
		}
	}

	idxTrigIncomp := tx.Bucket(bucketIdxReminderTriggersIncomp)
	if tb := tx.Bucket(bucketReminderTriggers); tb != nil {
		if err := tb.ForEach(func(k, v []byte) error {
			var tr model.ReminderTrigger
			if err := json.Unmarshal(v, &tr); err != nil {
				return fmt.Errorf("backfill reminder trigger %q: %w", string(k), err)
			}
			if reminderTriggerIncompleteIndexed(tr) {
				return idxTrigIncomp.Put([]byte(strings.TrimSpace(tr.ID)), nil)
			}
			return nil
		}); err != nil {
			return err
		}
	}

	idxRulesDue := tx.Bucket(bucketIdxReflexRulesDue)
	if rb := tx.Bucket(bucketReflexRules); rb != nil {
		if err := rb.ForEach(func(k, v []byte) error {
			var r model.ReflexRule
			if err := json.Unmarshal(v, &r); err != nil {
				return fmt.Errorf("backfill reflex rule %q: %w", string(k), err)
			}
			if reflexRuleDueIndexed(r) {
				return idxRulesDue.Put(timeIDIndexKey(r.NextFireAt, strings.TrimSpace(r.ID)), nil)
			}
			return nil
		}); err != nil {
			return err
		}
	}

	idxRunsIncomp := tx.Bucket(bucketIdxReflexRuleRunsIncomplete)
	if lb := tx.Bucket(bucketReflexRuleRuns); lb != nil {
		if err := lb.ForEach(func(k, v []byte) error {
			var run model.ReflexRuleRun
			if err := json.Unmarshal(v, &run); err != nil {
				return fmt.Errorf("backfill reflex rule run %q: %w", string(k), err)
			}
			if reflexRuleRunIncompleteIndexed(run) {
				return idxRunsIncomp.Put([]byte(strings.TrimSpace(run.ID)), nil)
			}
			return nil
		}); err != nil {
			return err
		}
	}

	idxWaitDeadline := tx.Bucket(bucketIdxWaitTicketsDeadline)
	idxWaitResume := tx.Bucket(bucketIdxWaitTicketsPendingResume)
	if bt := tx.Bucket(bucketWaitTickets); bt != nil {
		if err := bt.ForEach(func(k, v []byte) error {
			var t model.WaitTicket
			if err := json.Unmarshal(v, &t); err != nil {
				return fmt.Errorf("backfill wait ticket %q: %w", string(k), err)
			}
			if waitTicketDeadlineIndexed(t) {
				if err := idxWaitDeadline.Put(timeIDIndexKey(t.DeadlineAt, strings.TrimSpace(t.TicketID)), nil); err != nil {
					return err
				}
			}
			if waitTicketPendingResumeIndexed(t) {
				if err := idxWaitResume.Put([]byte(strings.TrimSpace(t.TicketID)), nil); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}

	return meta.Put(keySchedulerIndexSchema, schedulerIndexSchemaValue)
}
