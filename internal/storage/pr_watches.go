package storage

import (
	"bytes"
	"encoding/json"

	"dorothy/internal/model"
	"go.etcd.io/bbolt"
)

const PRTrackingMetaPrefix = "p402:pr_track:"

// Restrict the scan to the existing PR metadata range, including after a
// restart. An empty range does not walk the event ledger or the other rules.
func (s *Store) ListScheduledPRWatches() ([]model.PRTrackingRecord, error) {
	var out []model.PRTrackingRecord
	err := s.db.View(func(tx *bbolt.Tx) error {
		prefix := []byte(PRTrackingMetaPrefix)
		c := tx.Bucket(bucketMeta).Cursor()
		for k, v := c.Seek(prefix); bytes.HasPrefix(k, prefix); k, v = c.Next() {
			var rec model.PRTrackingRecord
			if err := json.Unmarshal(v, &rec); err != nil {
				return err
			}
			if rec.PollInterval == "" || string(k) != PRTrackingMetaPrefix+rec.RuleID {
				continue
			}
			rule, found, err := getJSON[model.ReflexRule](tx.Bucket(bucketReflexRules), []byte(rec.RuleID))
			if err != nil {
				return err
			}
			if found && rule.Status == model.ReflexRuleEnabled && rule.GrantID == rec.GrantID {
				out = append(out, rec)
			}
		}
		return nil
	})
	return out, err
}
