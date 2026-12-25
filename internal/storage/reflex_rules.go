package storage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"dorothy/internal/model"
	"go.etcd.io/bbolt"
)

var (
	// ErrReflexRuleRunCancelled is returned when updating a run that was already cancelled by pause/revoke.
	ErrReflexRuleRunCancelled = errors.New("storage: reflex rule run was cancelled")
	// ErrGrantWideningRejected is returned when NarrowReflexGrant attempts to expand permissions.
	ErrGrantWideningRejected = errors.New("storage: narrowing a grant cannot widen its permissions")
)

// ReflexRuleScheduleRunID builds the deterministic idempotency key for one
// (rule_id, scheduled_slot) firing occurrence (P2-12, V2-77).
func ReflexRuleScheduleRunID(ruleID string, scheduledAt time.Time) string {
	return "rule:" + strings.TrimSpace(ruleID) + "|slot:" + scheduledAt.UTC().Format(time.RFC3339Nano)
}

// ReflexRuleEventRunID builds the deterministic business-level idempotency key for one
// (rule_id, business_key) event/webhook firing occurrence (P2-12, V2-11, V2-38, V2-77).
func ReflexRuleEventRunID(ruleID, businessKey string) string {
	return "rule:" + strings.TrimSpace(ruleID) + "|event:" + strings.TrimSpace(businessKey)
}

// --- Durable Long-Term Authorization Grants (reflex_grants) ---

func (s *Store) CreateReflexGrant(g model.ReflexAuthGrant) (model.ReflexAuthGrant, error) {
	var out model.ReflexAuthGrant
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexGrants)
		if b == nil {
			return errors.New("storage: reflex_grants bucket missing")
		}
		now := s.now()
		if strings.TrimSpace(g.ID) == "" {
			seq, err := nextCounter(tx, keySeqReflexGrant)
			if err != nil {
				return err
			}
			g.ID = fmt.Sprintf("rgrant-%04d", seq)
		}
		if g.Status == "" {
			g.Status = model.ReflexGrantActive
		}
		g.Workspace = strings.TrimSpace(g.Workspace)
		g.Basis = strings.TrimSpace(g.Basis)
		g.GrantedBy = strings.TrimSpace(g.GrantedBy)
		g.SourceMsgID = strings.TrimSpace(g.SourceMsgID)
		g.CreatedAt = now
		g.UpdatedAt = now
		if err := putJSON(b, []byte(g.ID), g); err != nil {
			return err
		}
		out = g
		return nil
	})
	return out, err
}

func (s *Store) GetReflexGrant(id string) (model.ReflexAuthGrant, bool, error) {
	var out model.ReflexAuthGrant
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexGrants)
		if b == nil {
			return nil
		}
		g, ok, err := getJSON[model.ReflexAuthGrant](b, []byte(strings.TrimSpace(id)))
		if err != nil {
			return err
		}
		out = g
		found = ok
		return nil
	})
	return out, found, err
}

func (s *Store) ListReflexGrants() ([]model.ReflexAuthGrant, error) {
	out := make([]model.ReflexAuthGrant, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexGrants)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var g model.ReflexAuthGrant
			if err := json.Unmarshal(v, &g); err != nil {
				return fmt.Errorf("storage: unmarshal reflex grant %q: %w", string(k), err)
			}
			out = append(out, g)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		return comparePrefixedID(out[i].ID, out[j].ID, "rgrant-") < 0
	})
	return out, nil
}

func (s *Store) RevokeReflexGrant(id, reason string) (model.ReflexAuthGrant, error) {
	var out model.ReflexAuthGrant
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexGrants)
		if b == nil {
			return errors.New("storage: reflex_grants bucket missing")
		}
		key := []byte(strings.TrimSpace(id))
		g, ok, err := getJSON[model.ReflexAuthGrant](b, key)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		now := s.now()
		g.Status = model.ReflexGrantRevoked
		g.RevokedAt = &now
		if strings.TrimSpace(reason) != "" {
			g.RevokedReason = strings.TrimSpace(reason)
		}
		g.UpdatedAt = now
		if err := putJSON(b, key, g); err != nil {
			return err
		}
		out = g
		return nil
	})
	return out, err
}

// NarrowReflexGrant strictly narrows an active grant's workspaces, actions, targets,
// or write/notify privileges in place. Any attempt to widen permissions fails with
// ErrGrantWideningRejected (V2-40, V2-78).
func (s *Store) NarrowReflexGrant(id string, req model.ReflexGrantNarrowRequest) (model.ReflexAuthGrant, error) {
	var out model.ReflexAuthGrant
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexGrants)
		if b == nil {
			return errors.New("storage: reflex_grants bucket missing")
		}
		key := []byte(strings.TrimSpace(id))
		g, ok, err := getJSON[model.ReflexAuthGrant](b, key)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if req.AllowNotify != nil {
			if *req.AllowNotify && !g.AllowNotify {
				return fmt.Errorf("%w: cannot enable allow_notify", ErrGrantWideningRejected)
			}
			g.AllowNotify = *req.AllowNotify
		}
		if req.AllowWrite != nil {
			if *req.AllowWrite && !g.AllowWrite {
				return fmt.Errorf("%w: cannot enable allow_write", ErrGrantWideningRejected)
			}
			g.AllowWrite = *req.AllowWrite
		}
		if req.AllowedActions != nil {
			for _, act := range req.AllowedActions {
				if !slices.Contains(g.AllowedActions, act) {
					return fmt.Errorf("%w: action %q was not in original grant", ErrGrantWideningRejected, act)
				}
			}
			g.AllowedActions = slices.Clone(req.AllowedActions)
		}
		if req.AllowedWorkspaces != nil {
			wasRestricted := strings.TrimSpace(g.Workspace) != "" || len(g.AllowedWorkspaces) > 0
			cleaned := make([]string, 0, len(req.AllowedWorkspaces))
			for _, ws := range req.AllowedWorkspaces {
				ws = strings.TrimSpace(ws)
				if ws == "" {
					continue
				}
				if !g.AllowsWorkspace(ws) {
					return fmt.Errorf("%w: workspace %q was not in original grant", ErrGrantWideningRejected, ws)
				}
				cleaned = append(cleaned, ws)
			}
			if len(cleaned) == 0 && wasRestricted {
				return fmt.Errorf("%w: cannot clear workspace restriction to unrestricted", ErrGrantWideningRejected)
			}
			g.AllowedWorkspaces = cleaned
			if len(cleaned) == 1 {
				g.Workspace = cleaned[0]
			} else {
				g.Workspace = ""
			}
		}
		if req.AllowedTargets != nil {
			wasRestricted := len(g.AllowedTargets) > 0
			cleaned := make([]string, 0, len(req.AllowedTargets))
			for _, tgt := range req.AllowedTargets {
				tgt = strings.TrimSpace(tgt)
				if tgt == "" {
					continue
				}
				if !g.AllowsTarget(tgt) {
					return fmt.Errorf("%w: target %q was not in original grant", ErrGrantWideningRejected, tgt)
				}
				cleaned = append(cleaned, tgt)
			}
			if len(cleaned) == 0 && wasRestricted {
				return fmt.Errorf("%w: cannot clear target restriction to unrestricted", ErrGrantWideningRejected)
			}
			g.AllowedTargets = cleaned
		}
		g.UpdatedAt = s.now()
		if err := cancelQuestions(tx, g.UpdatedAt, func(j model.ReflexPendingJudgment) string {
			if j.GrantID == g.ID {
				return "grant_narrowed"
			}
			return ""
		}); err != nil {
			return err
		}
		if err := putJSON(b, key, g); err != nil {
			return err
		}
		out = g
		return nil
	})
	return out, err
}

// --- Isolated Reflex Candidates (reflex_candidates) ---

func (s *Store) CreateReflexCandidate(c model.ReflexCandidate) (model.ReflexCandidate, error) {
	var out model.ReflexCandidate
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexCandidates)
		if b == nil {
			return errors.New("storage: reflex_candidates bucket missing")
		}
		now := s.now()
		if strings.TrimSpace(c.ID) == "" {
			seq, err := nextCounter(tx, keySeqReflexCandidate)
			if err != nil {
				return err
			}
			c.ID = fmt.Sprintf("cand-%04d", seq)
		}
		if c.Status == "" {
			c.Status = model.ReflexCandidatePending
		}
		c.CreatedAt = now
		c.UpdatedAt = now
		if err := putJSON(b, []byte(c.ID), c); err != nil {
			return err
		}
		out = c
		return nil
	})
	return out, err
}

func (s *Store) GetReflexCandidate(id string) (model.ReflexCandidate, bool, error) {
	var out model.ReflexCandidate
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexCandidates)
		if b == nil {
			return nil
		}
		c, ok, err := getJSON[model.ReflexCandidate](b, []byte(strings.TrimSpace(id)))
		if err != nil {
			return err
		}
		out = c
		found = ok
		return nil
	})
	return out, found, err
}

func (s *Store) ListReflexCandidates(includeAll bool) ([]model.ReflexCandidate, error) {
	out := make([]model.ReflexCandidate, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexCandidates)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var c model.ReflexCandidate
			if err := json.Unmarshal(v, &c); err != nil {
				return fmt.Errorf("storage: unmarshal reflex candidate %q: %w", string(k), err)
			}
			if !includeAll && c.Status != model.ReflexCandidatePending {
				return nil
			}
			out = append(out, c)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		return comparePrefixedID(out[i].ID, out[j].ID, "cand-") < 0
	})
	return out, nil
}

func (s *Store) UpdateReflexCandidate(c model.ReflexCandidate) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexCandidates)
		if b == nil {
			return errors.New("storage: reflex_candidates bucket missing")
		}
		key := []byte(strings.TrimSpace(c.ID))
		if b.Get(key) == nil {
			return ErrNotFound
		}
		c.UpdatedAt = s.now()
		return putJSON(b, key, c)
	})
}

// --- Versioned Persistent Reflex Rules (reflex_rules) ---

func (s *Store) CreateReflexRule(r model.ReflexRule) (model.ReflexRule, error) {
	var out model.ReflexRule
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexRules)
		if b == nil {
			return errors.New("storage: reflex_rules bucket missing")
		}
		now := s.now()
		r.ID = strings.TrimSpace(r.ID)
		if r.ID == "" {
			seq, err := nextCounter(tx, keySeqReflexRule)
			if err != nil {
				return err
			}
			r.ID = fmt.Sprintf("rule-%04d", seq)
		}
		if r.Status == "" {
			r.Status = model.ReflexRuleDraft
		}
		if r.Version <= 0 {
			r.Version = 1
		}
		if r.EffectiveFrom.IsZero() {
			r.EffectiveFrom = now
		}
		r.CreatedAt = now
		r.UpdatedAt = now
		if err := putReflexRuleTx(tx, r); err != nil {
			return err
		}
		out = r
		return nil
	})
	return out, err
}

func (s *Store) GetReflexRule(id string) (model.ReflexRule, bool, error) {
	var out model.ReflexRule
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexRules)
		if b == nil {
			return nil
		}
		r, ok, err := getJSON[model.ReflexRule](b, []byte(strings.TrimSpace(id)))
		if err != nil {
			return err
		}
		out = r
		found = ok
		return nil
	})
	return out, found, err
}

func (s *Store) SaveReflexRule(r model.ReflexRule) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexRules)
		if b == nil {
			return errors.New("storage: reflex_rules bucket missing")
		}
		r.ID = strings.TrimSpace(r.ID)
		key := []byte(r.ID)
		prev, ok, err := getJSON[model.ReflexRule](b, key)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		r.UpdatedAt = s.now()
		if r.Version != prev.Version || r.GrantID != prev.GrantID || r.Status != prev.Status || questionHead(r) != questionHead(prev) || approvalsChanged(prev.WaitState, r.WaitState) {
			if err := cancelQuestions(tx, r.UpdatedAt, func(j model.ReflexPendingJudgment) string {
				if j.RuleID != r.ID {
					return ""
				}
				return questionInvalid(r, j, r.UpdatedAt)
			}); err != nil {
				return err
			}
		}
		return putReflexRuleTx(tx, r)
	})
}

func (s *Store) ListReflexRules(includeAll bool) ([]model.ReflexRule, error) {
	out := make([]model.ReflexRule, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexRules)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var r model.ReflexRule
			if err := json.Unmarshal(v, &r); err != nil {
				return fmt.Errorf("storage: unmarshal reflex rule %q: %w", string(k), err)
			}
			if !includeAll && (r.Status == model.ReflexRuleRevoked || r.Status == model.ReflexRuleSuperseded || r.Status == model.ReflexRuleExpired) {
				return nil
			}
			out = append(out, r)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		return comparePrefixedID(out[i].ID, out[j].ID, "rule-") < 0
	})
	return out, nil
}

// DueReflexRules returns enabled schedule-triggered persistent rules whose NextFireAt <= now.
// Candidates live in a physically separate bucket and are never scanned here (V2-39).
func (s *Store) DueReflexRules(now time.Time) ([]model.ReflexRule, error) {
	nowUTC := now.UTC()
	cutoff := encodeTimeKey(nowUTC)
	out := make([]model.ReflexRule, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		idx := tx.Bucket(bucketIdxReflexRulesDue)
		b := tx.Bucket(bucketReflexRules)
		if idx == nil || b == nil {
			return nil
		}
		c := idx.Cursor()
		for k, _ := c.First(); k != nil; k, _ = c.Next() {
			if len(k) < timeKeyLen {
				continue
			}
			if bytes.Compare(k[:timeKeyLen], cutoff[:]) > 0 {
				break
			}
			idBytes := k[timeKeyLen:]
			v := b.Get(idBytes)
			if v == nil {
				continue
			}
			var r model.ReflexRule
			if err := json.Unmarshal(v, &r); err != nil {
				return fmt.Errorf("storage: unmarshal reflex rule %q: %w", string(idBytes), err)
			}
			if r.Status != model.ReflexRuleEnabled || r.Trigger.Kind != model.ReflexTriggerSchedule {
				continue
			}
			if r.NextFireAt.IsZero() || r.NextFireAt.After(nowUTC) {
				continue
			}
			out = append(out, r)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].NextFireAt.Equal(out[j].NextFireAt) {
			return out[i].NextFireAt.Before(out[j].NextFireAt)
		}
		return comparePrefixedID(out[i].ID, out[j].ID, "rule-") < 0
	})
	return out, nil
}

// EnabledEventReflexRules returns all currently enabled event or webhook persistent rules.
func (s *Store) EnabledEventReflexRules() ([]model.ReflexRule, error) {
	out := make([]model.ReflexRule, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexRules)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var r model.ReflexRule
			if err := json.Unmarshal(v, &r); err != nil {
				return fmt.Errorf("storage: unmarshal reflex rule %q: %w", string(k), err)
			}
			if r.Status != model.ReflexRuleEnabled {
				return nil
			}
			if r.Trigger.Kind == model.ReflexTriggerEvent || r.Trigger.Kind == model.ReflexTriggerWebhook {
				out = append(out, r)
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		return comparePrefixedID(out[i].ID, out[j].ID, "rule-") < 0
	})
	return out, nil
}

// --- Atomic Schedule & Event Run Ledger (reflex_rule_runs) ---

// ReflexRuleFirePlan describes an atomic schedule fire commit in bbolt.
type ReflexRuleFirePlan struct {
	RuleID          string
	ExpectedVersion int
	ExpectedFireAt  time.Time
	NextStatus      model.ReflexRuleStatus
	NextFireAt      time.Time
	LastFiredAt     time.Time
	Runs            []model.ReflexRuleRun
}

// CommitReflexRuleFire atomically checks live rule state/version/NextFireAt,
// inserts each planned run idempotently by run.ID, and advances NextFireAt/Status
// in a single bbolt write transaction so restart never duplicates scheduled runs.
func (s *Store) CommitReflexRuleFire(plan ReflexRuleFirePlan) (model.ReflexRule, []model.ReflexRuleRun, bool, error) {
	ruleID := strings.TrimSpace(plan.RuleID)
	if ruleID == "" {
		return model.ReflexRule{}, nil, false, errors.New("storage: rule ID is required")
	}
	var updated model.ReflexRule
	var created []model.ReflexRuleRun
	var committed bool

	err := s.db.Update(func(tx *bbolt.Tx) error {
		rb := tx.Bucket(bucketReflexRules)
		lb := tx.Bucket(bucketReflexRuleRuns)
		cur, ok, err := getJSON[model.ReflexRule](rb, []byte(ruleID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if cur.Status != model.ReflexRuleEnabled || cur.Trigger.Kind != model.ReflexTriggerSchedule {
			updated = cur
			return nil
		}
		if plan.ExpectedVersion > 0 && cur.Version != plan.ExpectedVersion {
			updated = cur
			return nil
		}
		if !plan.ExpectedFireAt.IsZero() && !cur.NextFireAt.Equal(plan.ExpectedFireAt.UTC()) {
			updated = cur
			return nil
		}

		now := s.now()
		for _, run := range plan.Runs {
			run.RuleID = ruleID
			if run.RuleVersion <= 0 {
				run.RuleVersion = cur.Version
			}
			run.ID = strings.TrimSpace(run.ID)
			if run.TriggerSlot != nil {
				u := run.TriggerSlot.UTC()
				run.TriggerSlot = &u
				if run.ID == "" {
					run.ID = ReflexRuleScheduleRunID(ruleID, u)
				}
			}
			if run.ID == "" {
				return errors.New("storage: reflex rule run id is required")
			}
			if lb.Get([]byte(run.ID)) != nil {
				continue
			}
			if strings.TrimSpace(run.RunID) == "" {
				seq, err := nextCounter(tx, keySeqReflexRuleRun)
				if err != nil {
					return err
				}
				run.RunID = fmt.Sprintf("rrun-%04d", seq)
			}
			if run.Status == "" {
				run.Status = model.ReflexRuleRunRecorded
			}
			run.CreatedAt = now
			run.UpdatedAt = now
			if err := putReflexRuleRunTx(tx, run); err != nil {
				return err
			}
			created = append(created, run)
		}

		if plan.NextStatus != "" {
			cur.Status = plan.NextStatus
		}
		if plan.NextStatus == model.ReflexRuleExpired {
			cur.NextFireAt = time.Time{}
		} else if !plan.NextFireAt.IsZero() {
			cur.NextFireAt = plan.NextFireAt.UTC()
		}
		if !plan.LastFiredAt.IsZero() {
			cur.LastFiredAt = plan.LastFiredAt.UTC()
		}
		cur.UpdatedAt = now
		if err := putReflexRuleTx(tx, cur); err != nil {
			return err
		}
		updated = cur
		committed = true
		return nil
	})
	return updated, created, committed, err
}

// ClaimEventReflexRunIdempotent atomically checks that ruleID is still enabled at
// expectedVersion and claims the deterministic ledger key run.ID if not already present.
// If the business trigger key was already processed, created=false and the existing run is returned.
func (s *Store) ClaimEventReflexRunIdempotent(
	ruleID string,
	expectedVersion int,
	run model.ReflexRuleRun,
) (model.ReflexRuleRun, bool, error) {
	ruleID = strings.TrimSpace(ruleID)
	run.ID = strings.TrimSpace(run.ID)
	if ruleID == "" || run.ID == "" {
		return model.ReflexRuleRun{}, false, errors.New("storage: rule_id and run.id are required")
	}

	var out model.ReflexRuleRun
	var created bool
	err := s.db.Update(func(tx *bbolt.Tx) error {
		rb := tx.Bucket(bucketReflexRules)
		lb := tx.Bucket(bucketReflexRuleRuns)
		cur, ok, err := getJSON[model.ReflexRule](rb, []byte(ruleID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if cur.Status != model.ReflexRuleEnabled {
			return ErrReflexRuleRunCancelled
		}
		if expectedVersion > 0 && cur.Version != expectedVersion {
			return ErrReflexRuleRunCancelled
		}
		if existing, exists, err := getJSON[model.ReflexRuleRun](lb, []byte(run.ID)); err != nil {
			return err
		} else if exists {
			out = existing
			return nil
		}
		seq, err := nextCounter(tx, keySeqReflexRuleRun)
		if err != nil {
			return err
		}
		now := s.now()
		run.RuleID = ruleID
		if run.RuleVersion <= 0 {
			run.RuleVersion = cur.Version
		}
		if strings.TrimSpace(run.RunID) == "" {
			run.RunID = fmt.Sprintf("rrun-%04d", seq)
		}
		if run.Status == "" {
			run.Status = model.ReflexRuleRunRecorded
		}
		run.CreatedAt = now
		run.UpdatedAt = now
		if err := putReflexRuleRunTx(tx, run); err != nil {
			return err
		}
		out = run
		created = true
		return nil
	})
	return out, created, err
}

// RecordNonExecutingReflexRun durably persists a terminal non-executing run record
// (such as blocked_loop, blocked_conflict, blocked_auth, blocked_dependency, or
// blocked_needs_model) to bucketReflexRuleRuns without requiring cur.Status == ReflexRuleEnabled.
// This ensures loop/conflict circuit breakers that pause the rule still durably record their run.
func (s *Store) RecordNonExecutingReflexRun(
	ruleID string,
	expectedVersion int,
	run model.ReflexRuleRun,
) (model.ReflexRuleRun, bool, error) {
	ruleID = strings.TrimSpace(ruleID)
	run.ID = strings.TrimSpace(run.ID)
	if ruleID == "" || run.ID == "" {
		return model.ReflexRuleRun{}, false, errors.New("storage: rule_id and run.id are required")
	}

	var out model.ReflexRuleRun
	var created bool
	err := s.db.Update(func(tx *bbolt.Tx) error {
		rb := tx.Bucket(bucketReflexRules)
		lb := tx.Bucket(bucketReflexRuleRuns)
		cur, ok, err := getJSON[model.ReflexRule](rb, []byte(ruleID))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if existing, exists, err := getJSON[model.ReflexRuleRun](lb, []byte(run.ID)); err != nil {
			return err
		} else if exists {
			out = existing
			return nil
		}
		seq, err := nextCounter(tx, keySeqReflexRuleRun)
		if err != nil {
			return err
		}
		now := s.now()
		run.RuleID = ruleID
		if run.RuleVersion <= 0 {
			if expectedVersion > 0 {
				run.RuleVersion = expectedVersion
			} else {
				run.RuleVersion = cur.Version
			}
		}
		if strings.TrimSpace(run.RunID) == "" {
			run.RunID = fmt.Sprintf("rrun-%04d", seq)
		}
		if run.Status == "" {
			run.Status = model.ReflexRuleRunSkipped
		}
		run.CreatedAt = now
		run.UpdatedAt = now
		if err := putReflexRuleRunTx(tx, run); err != nil {
			return err
		}
		out = run
		created = true
		return nil
	})
	return out, created, err
}

func (s *Store) UpdateReflexRuleRun(run model.ReflexRuleRun) (model.ReflexRuleRun, error) {
	var out model.ReflexRuleRun
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexRuleRuns)
		if b == nil {
			return errors.New("storage: reflex_rule_runs bucket missing")
		}
		run.ID = strings.TrimSpace(run.ID)
		key := []byte(run.ID)
		cur, ok, err := getJSON[model.ReflexRuleRun](b, key)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if cur.Status == model.ReflexRuleRunCancelled && run.Status != model.ReflexRuleRunCancelled {
			out = cur
			return ErrReflexRuleRunCancelled
		}
		if run.CreatedAt.IsZero() {
			run.CreatedAt = cur.CreatedAt
		}
		if strings.TrimSpace(run.RunID) == "" {
			run.RunID = cur.RunID
		}
		run.UpdatedAt = s.now()
		if err := putReflexRuleRunTx(tx, run); err != nil {
			return err
		}
		out = run
		return nil
	})
	return out, err
}

func (s *Store) GetReflexRuleRun(id string) (model.ReflexRuleRun, bool, error) {
	var out model.ReflexRuleRun
	var found bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexRuleRuns)
		if b == nil {
			return nil
		}
		r, ok, err := getJSON[model.ReflexRuleRun](b, []byte(strings.TrimSpace(id)))
		if err != nil {
			return err
		}
		out = r
		found = ok
		return nil
	})
	return out, found, err
}

func (s *Store) ListReflexRuleRuns(ruleID string) ([]model.ReflexRuleRun, error) {
	filter := strings.TrimSpace(ruleID)
	out := make([]model.ReflexRuleRun, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexRuleRuns)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var r model.ReflexRuleRun
			if err := json.Unmarshal(v, &r); err != nil {
				return fmt.Errorf("storage: unmarshal reflex rule run %q: %w", string(k), err)
			}
			if filter != "" && r.RuleID != filter {
				return nil
			}
			out = append(out, r)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return comparePrefixedID(out[i].RunID, out[j].RunID, "rrun-") < 0
	})
	return out, nil
}

func (s *Store) ListIncompleteReflexRuleRuns() ([]model.ReflexRuleRun, error) {
	out := make([]model.ReflexRuleRun, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		idx := tx.Bucket(bucketIdxReflexRuleRunsIncomplete)
		b := tx.Bucket(bucketReflexRuleRuns)
		if idx == nil || b == nil {
			return nil
		}
		return idx.ForEach(func(k, _ []byte) error {
			v := b.Get(k)
			if v == nil {
				return nil
			}
			var r model.ReflexRuleRun
			if err := json.Unmarshal(v, &r); err != nil {
				return fmt.Errorf("storage: unmarshal reflex rule run %q: %w", string(k), err)
			}
			if r.Status == model.ReflexRuleRunRecorded {
				out = append(out, r)
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// CancelReflexRuleFollowUps atomically cancels any unstarted QueueSystemEvent items
// associated with ruleID, marks any unconfirmed recorded runs cancelled, and cancels
// pending semantic judgments for ruleID (V2-40).
func (s *Store) CancelReflexRuleFollowUps(ruleID, reason string) (int, error) {
	ruleID = strings.TrimSpace(ruleID)
	if ruleID == "" {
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
					continue
				}
				if item.Kind != model.QueueSystemEvent {
					continue
				}
				if item.Status == model.QueueDone || item.Status == model.QueueCancelled {
					continue
				}
				if item.RefID != ruleID && !strings.HasPrefix(item.RefID, "rule:"+ruleID) {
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

		bl := tx.Bucket(bucketReflexRuleRuns)
		idx := tx.Bucket(bucketIdxReflexRuleRunsIncomplete)
		if bl != nil && idx != nil {
			var toCancel []model.ReflexRuleRun
			_ = idx.ForEach(func(k, _ []byte) error {
				v := bl.Get(k)
				if v == nil {
					return nil
				}
				var run model.ReflexRuleRun
				if err := json.Unmarshal(v, &run); err != nil {
					return nil
				}
				if run.RuleID != ruleID || run.Status != model.ReflexRuleRunRecorded {
					return nil
				}
				toCancel = append(toCancel, run)
				return nil
			})
			for _, run := range toCancel {
				run.Status = model.ReflexRuleRunCancelled
				run.Reason = reason
				run.UpdatedAt = now
				if err := putReflexRuleRunTx(tx, run); err != nil {
					return err
				}
				cancelled++
			}
		}

		if err := cancelQuestions(tx, now, func(j model.ReflexPendingJudgment) string {
			if j.RuleID != ruleID {
				return ""
			}
			cancelled++
			return reason
		}); err != nil {
			return err
		}
		return nil
	})
	return cancelled, err
}

// --- Pending Semantic Judgments (reflex_judgments) ---

func (s *Store) CreateReflexPendingJudgment(j model.ReflexPendingJudgment) (model.ReflexPendingJudgment, error) {
	err := s.db.Update(func(tx *bbolt.Tx) error { return createQuestion(tx, &j, s.now()) })
	return j, err
}

func (s *Store) ListReflexPendingJudgments(ruleID string) ([]model.ReflexPendingJudgment, error) {
	filter := strings.TrimSpace(ruleID)
	out := make([]model.ReflexPendingJudgment, 0)
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexJudgments)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var j model.ReflexPendingJudgment
			if err := json.Unmarshal(v, &j); err != nil {
				return fmt.Errorf("storage: unmarshal reflex judgment %q: %w", string(k), err)
			}
			if filter != "" && j.RuleID != filter {
				return nil
			}
			out = append(out, j)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		return comparePrefixedID(out[i].ID, out[j].ID, "rjudg-") < 0
	})
	return out, nil
}
