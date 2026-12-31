package storage

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"dorothy/internal/model"
	"go.etcd.io/bbolt"
)

// SaveCapabilityConnection persists an explicit CLI, standard MCP, or external page connection config.
// Credential values are never stored here; only CredentialRefs env-var names are persisted.
func (s *Store) SaveCapabilityConnection(cfg model.CapabilityConnectionConfig) error {
	name := strings.ToLower(strings.TrimSpace(cfg.Name))
	if name == "" {
		return fmt.Errorf("storage: capability connection name is required")
	}
	cfg.Name = name
	if cfg.UpdatedAt.IsZero() {
		cfg.UpdatedAt = s.now().UTC()
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("storage: marshal capability connection %q: %w", name, err)
	}
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketCapabilities)
		if b == nil {
			var cErr error
			b, cErr = tx.CreateBucketIfNotExists(bucketCapabilities)
			if cErr != nil {
				return cErr
			}
		}
		return b.Put([]byte(name), raw)
	})
}

// DeleteCapabilityConnection removes a persisted capability connection by name.
func (s *Store) DeleteCapabilityConnection(name string) error {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		return nil
	}
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketCapabilities)
		if b == nil {
			return nil
		}
		return b.Delete([]byte(key))
	})
}

// ListCapabilityConnections returns all persisted capability connection configs sorted by name.
func (s *Store) ListCapabilityConnections() ([]model.CapabilityConnectionConfig, error) {
	var out []model.CapabilityConnectionConfig
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketCapabilities)
		if b == nil {
			return nil
		}
		return b.ForEach(func(_, v []byte) error {
			var cfg model.CapabilityConnectionConfig
			if err := json.Unmarshal(v, &cfg); err != nil {
				return err
			}
			out = append(out, cfg)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b model.CapabilityConnectionConfig) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out, nil
}

// SaveCapabilityWait persists a durable deterministic wait record (including NotificationKey
// and NotifiedCount) so Core restarts never re-fire a completed notification (V2-11, V2-19).
func (s *Store) SaveCapabilityWait(rec model.CapabilityWaitRecord) error {
	id := strings.TrimSpace(rec.ID)
	if id == "" {
		return fmt.Errorf("storage: capability wait id is required")
	}
	rec.ID = id
	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("storage: marshal capability wait %q: %w", id, err)
	}
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketCapabilityWaits)
		if b == nil {
			var cErr error
			b, cErr = tx.CreateBucketIfNotExists(bucketCapabilityWaits)
			if cErr != nil {
				return cErr
			}
		}
		return b.Put([]byte(id), raw)
	})
}

// ListCapabilityWaits returns all persisted capability waits sorted by CreatedAt then ID.
func (s *Store) ListCapabilityWaits() ([]model.CapabilityWaitRecord, error) {
	var out []model.CapabilityWaitRecord
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketCapabilityWaits)
		if b == nil {
			return nil
		}
		return b.ForEach(func(_, v []byte) error {
			var rec model.CapabilityWaitRecord
			if err := json.Unmarshal(v, &rec); err != nil {
				return err
			}
			out = append(out, rec)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b model.CapabilityWaitRecord) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out, nil
}
