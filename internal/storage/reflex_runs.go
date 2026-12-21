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

const defaultMaxReflexRunRecords = 256

// SaveReflexRun persists a compact sanitized temporary reflex receipt keyed by
// (callerScope, requestID) for idempotency checks and reconnect verification (V2-74, V2-76).
// It automatically prunes older records beyond defaultMaxReflexRunRecords so temporary
// runs remain bounded and never register persistent scheduling state.
func (s *Store) SaveReflexRun(rec model.TemporaryReflexRunRecord) (model.TemporaryReflexRunRecord, error) {
	rec.Key = strings.TrimSpace(rec.Key)
	if rec.Key == "" {
		return model.TemporaryReflexRunRecord{}, errors.New("storage: reflex run key is required")
	}
	var out model.TemporaryReflexRunRecord
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexRuns)
		if b == nil {
			return errors.New("storage: reflex_runs bucket missing")
		}
		now := s.now()
		if existing, ok, err := getJSON[model.TemporaryReflexRunRecord](b, []byte(rec.Key)); err != nil {
			return err
		} else if ok {
			rec.CreatedAt = existing.CreatedAt
		} else {
			rec.CreatedAt = now
		}
		rec.UpdatedAt = now
		if err := putJSON(b, []byte(rec.Key), rec); err != nil {
			return err
		}
		out = rec
		return pruneReflexRunsLocked(b, defaultMaxReflexRunRecords)
	})
	return out, err
}

// GetReflexRun retrieves a saved temporary reflex receipt by composite key.
func (s *Store) GetReflexRun(key string) (model.TemporaryReflexRunRecord, bool, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return model.TemporaryReflexRunRecord{}, false, nil
	}
	var out model.TemporaryReflexRunRecord
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexRuns)
		if b == nil {
			return nil
		}
		rec, ok, err := getJSON[model.TemporaryReflexRunRecord](b, []byte(key))
		if err != nil {
			return err
		}
		out = rec
		found = ok
		return nil
	})
	return out, found, err
}

// ListReflexRuns returns all stored temporary reflex receipts ordered oldest first.
func (s *Store) ListReflexRuns() ([]model.TemporaryReflexRunRecord, error) {
	out := make([]model.TemporaryReflexRunRecord, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexRuns)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var rec model.TemporaryReflexRunRecord
			if err := json.Unmarshal(v, &rec); err != nil {
				return fmt.Errorf("storage: unmarshal reflex run %q: %w", string(k), err)
			}
			out = append(out, rec)
			return nil
		})
	})
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].Key < out[j].Key
	})
	return out, err
}

func pruneReflexRunsLocked(b *bbolt.Bucket, maxKeep int) error {
	if maxKeep <= 0 {
		return nil
	}
	// Most inserts need no eviction. Count at most maxKeep+1 keys before
	// decoding any values, including the write in this transaction.
	c := b.Cursor()
	k, _ := c.First()
	for i := 0; i < maxKeep && k != nil; i++ {
		k, _ = c.Next()
	}
	if k == nil {
		return nil
	}
	type entry struct {
		key       []byte
		updatedAt int64
	}
	var terminal []entry
	pendingCount := 0
	if err := b.ForEach(func(k, v []byte) error {
		// Never materialize old tool payloads while holding the writer lock.
		var rec struct {
			UpdatedAt time.Time `json:"updated_at"`
			Result    struct {
				Status model.ReflexRunStatus `json:"status"`
			} `json:"result"`
		}
		if err := json.Unmarshal(v, &rec); err != nil {
			terminal = append(terminal, entry{key: append([]byte(nil), k...), updatedAt: 0})
			return nil
		}
		if rec.Result.Status == model.ReflexRunPendingVerification {
			pendingCount++
			return nil
		}
		terminal = append(terminal, entry{key: append([]byte(nil), k...), updatedAt: rec.UpdatedAt.UnixNano()})
		return nil
	}); err != nil {
		return err
	}
	total := len(terminal) + pendingCount
	if total <= maxKeep || len(terminal) == 0 {
		return nil
	}
	sort.SliceStable(terminal, func(i, j int) bool {
		return terminal[i].updatedAt < terminal[j].updatedAt
	})
	excess := total - maxKeep
	if excess > len(terminal) {
		excess = len(terminal)
	}
	for i := 0; i < excess; i++ {
		if err := b.Delete(terminal[i].key); err != nil {
			return err
		}
	}
	return nil
}

// AbortReflexWriteIntent removes a cleanly rejected or pre-dispatch aborted temporary
// reflex write intent so a caller can retry with the same IdempotencyKey after resolving
// a transient error. It refuses to delete confirmed or non-reflex intents.
func (s *Store) AbortReflexWriteIntent(key string) error {
	key = strings.TrimSpace(key)
	if !strings.HasPrefix(key, "reflex:") {
		return nil
	}
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketIntents)
		if b == nil {
			return nil
		}
		rec, ok, err := getJSON[model.WriteIntentRecord](b, []byte(key))
		if err != nil || !ok {
			return err
		}
		if rec.Status == model.WorkIntentConfirmed {
			return nil
		}
		return b.Delete([]byte(key))
	})
}
