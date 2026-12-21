package storage

import (
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"dorothy/internal/model"
	"go.etcd.io/bbolt"
)

var (
	ErrJudgmentConflict = errors.New("reflex: evidence or answer differs from the saved revision")
	ErrJudgmentStale    = errors.New("reflex: question no longer belongs to an active rule, grant or revision")
)

// RecordReflexQuestion commits the event receipt, question and blocked rule together.
// Redelivery reads the original receipt, including its answer, without reopening work.
func (s *Store) RecordReflexQuestion(run model.ReflexRuleRun, j model.ReflexPendingJudgment) (model.ReflexRuleRun, error) {
	err := s.db.Update(func(tx *bbolt.Tx) error {
		rb, lb, jb := tx.Bucket(bucketReflexRules), tx.Bucket(bucketReflexRuleRuns), tx.Bucket(bucketReflexJudgments)
		if prior, ok, err := getJSON[model.ReflexRuleRun](lb, []byte(run.ID)); err != nil {
			return err
		} else if ok {
			saved, found, err := getJSON[model.ReflexPendingJudgment](jb, []byte(prior.JudgmentID))
			if err != nil {
				return err
			}
			if !found || saved.EvidenceHash != j.EvidenceHash {
				return ErrJudgmentConflict
			}
			run = prior
			run.Duplicate = true
			if !judgmentOpen(saved) {
				run.Status = model.ReflexRuleRunSkipped
				run.Reason = "judgment_" + string(saved.Status)
				run.NextStep = ""
			} else if rule, err := currentQuestionRule(tx, saved, s.now()); err == nil && rule.BlockedReason == "" {
				// A fresh snapshot may have cleared the presentation fields
				// even though this same question is still awaiting an answer.
				rule.BlockedReason, rule.BlockedNextStep = saved.Reason, saved.NextStep
				return putJSON(rb, []byte(rule.ID), rule)
			}
			return nil
		}
		now := s.now()
		rule, err := currentQuestionRule(tx, j, now)
		if err != nil {
			return err
		}
		if j.Revision != "" {
			if err := cancelQuestions(tx, now, func(old model.ReflexPendingJudgment) string {
				if old.RuleID == j.RuleID && old.RuleVersion == j.RuleVersion && old.Source == j.Source && old.EventID == j.EventID && old.Revision != j.Revision {
					return "evidence_revised"
				}
				return ""
			}); err != nil {
				return err
			}
		}
		seq, err := nextCounter(tx, keySeqReflexRuleRun)
		if err != nil {
			return err
		}
		run.RunID = fmt.Sprintf("rrun-%04d", seq)
		run.CreatedAt, run.UpdatedAt = now, now
		j.RunID = run.RunID
		if err := createQuestion(tx, &j, now); err != nil {
			return err
		}
		run.JudgmentID = j.ID
		if err := putJSON(lb, []byte(run.ID), run); err != nil {
			return err
		}
		rule.BlockedReason, rule.BlockedNextStep, rule.UpdatedAt = j.Reason, j.NextStep, now
		return putJSON(rb, []byte(rule.ID), rule)
	})
	return run, err
}

func createQuestion(tx *bbolt.Tx, j *model.ReflexPendingJudgment, now time.Time) error {
	b := tx.Bucket(bucketReflexJudgments)
	if b == nil {
		return errors.New("storage: reflex_judgments bucket missing")
	}
	if strings.TrimSpace(j.ID) == "" {
		seq, err := nextCounter(tx, keySeqReflexJudgment)
		if err != nil {
			return err
		}
		j.ID = fmt.Sprintf("rjudg-%04d", seq)
	}
	if b.Get([]byte(j.ID)) != nil {
		return ErrJudgmentConflict
	}
	if j.Status == "" {
		j.Status = model.ReflexJudgmentPendingModel
	}
	j.CreatedAt, j.UpdatedAt = now, now
	return putJSON(b, []byte(j.ID), j)
}

func judgmentOpen(j model.ReflexPendingJudgment) bool {
	return j.Status == model.ReflexJudgmentPendingModel || j.Status == model.ReflexJudgmentQueued
}

func approvalsChanged(a, b *model.ReflexWaitState) bool {
	if a == nil || b == nil {
		return a != b
	}
	return !maps.Equal(a.Approvals, b.Approvals)
}

func questionHead(r model.ReflexRule) string {
	if r.WaitState != nil && r.WaitState.CurrentHeadSHA != "" {
		return r.WaitState.CurrentHeadSHA
	}
	if r.Condition != nil && r.Condition.Kind == model.ReflexConditionPRReady {
		return r.Condition.CurrentHeadSHA
	}
	return ""
}

func questionInvalid(r model.ReflexRule, j model.ReflexPendingJudgment, now time.Time) string {
	if r.Version != j.RuleVersion {
		return "rule_revised"
	}
	if r.Status != model.ReflexRuleEnabled {
		return "rule_" + string(r.Status)
	}
	ec := r.ExitCondition
	if (ec.ExpiresAt != nil && !ec.ExpiresAt.IsZero() && !now.Before(*ec.ExpiresAt)) || (ec.MaxFires > 0 && r.FireCount >= ec.MaxFires) {
		return "rule_expired"
	}
	if j.GrantID != "" && j.GrantID != r.GrantID {
		return "grant_changed"
	}
	if r.Condition != nil && r.Condition.Kind == model.ReflexConditionPRReady {
		if head := questionHead(r); head != "" && head != j.HeadSHA {
			return "head_sha_changed"
		}
		if r.WaitState != nil && j.Reviewer != "" && r.WaitState.Approvals[j.Reviewer] == "approved" {
			return "review_approved"
		}
	}
	return ""
}

func currentQuestionRule(tx *bbolt.Tx, j model.ReflexPendingJudgment, now time.Time) (model.ReflexRule, error) {
	r, ok, err := getJSON[model.ReflexRule](tx.Bucket(bucketReflexRules), []byte(j.RuleID))
	if err != nil {
		return r, err
	}
	if !ok || questionInvalid(r, j, now) != "" {
		return r, ErrJudgmentStale
	}
	grant, ok, err := getJSON[model.ReflexAuthGrant](tx.Bucket(bucketReflexGrants), []byte(r.GrantID))
	if err != nil {
		return r, err
	}
	if !ok || !grant.IsActiveAt(now) || !grant.AllowsWorkspace(r.Scope.Workspace) ||
		(j.TargetID != "" && !grant.AllowsTarget(j.TargetID)) || (r.Notification != nil && !grant.AllowNotify) {
		return r, ErrJudgmentStale
	}
	return r, nil
}

// Gather before writing. bbolt cursor iteration must not be invalidated by Put.
func cancelQuestions(tx *bbolt.Tx, now time.Time, reason func(model.ReflexPendingJudgment) string) error {
	b := tx.Bucket(bucketReflexJudgments)
	if b == nil {
		return nil
	}
	var changed []model.ReflexPendingJudgment
	if err := b.ForEach(func(k, v []byte) error {
		j, _, err := getJSON[model.ReflexPendingJudgment](b, k)
		if err != nil {
			return err
		}
		if !judgmentOpen(j) {
			return nil
		}
		if why := reason(j); why != "" {
			j.Status, j.CancelReason, j.UpdatedAt = model.ReflexJudgmentCancelled, why, now
			j.NextStep = ""
			changed = append(changed, j)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, j := range changed {
		if err := putJSON(b, []byte(j.ID), j); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) GetReflexJudgment(id string) (j model.ReflexPendingJudgment, found bool, err error) {
	err = s.db.View(func(tx *bbolt.Tx) error {
		j, found, err = getJSON[model.ReflexPendingJudgment](tx.Bucket(bucketReflexJudgments), []byte(id))
		return err
	})
	return
}

// A reply closes only the interpretation. It cannot supply approval, change a
// check result or invoke a rule. Further actions require fresh structured facts.
func (s *Store) ResolveReflexJudgment(id, attempt, answer, actor string) (model.ReflexPendingJudgment, error) {
	var out model.ReflexPendingJudgment
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexJudgments)
		j, ok, err := getJSON[model.ReflexPendingJudgment](b, []byte(id))
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if j.Status == model.ReflexJudgmentResolved {
			if j.Answer != answer || j.AnsweredBy != actor || j.AttemptID != attempt {
				return ErrJudgmentConflict
			}
			out = j
			return nil
		}
		if !judgmentOpen(j) || (attempt != "" && (j.Status != model.ReflexJudgmentQueued || j.AttemptID != attempt)) {
			return ErrJudgmentStale
		}
		now := s.now()
		rule, err := currentQuestionRule(tx, j, now)
		if err != nil {
			return err
		}
		j.Status, j.UpdatedAt, j.NextStep = model.ReflexJudgmentResolved, now, ""
		j.Answer, j.AnsweredBy, j.AttemptID = answer, actor, attempt
		if err := putJSON(b, []byte(id), j); err != nil {
			return err
		}
		out = j
		c := b.Cursor()
		for k, _ := c.First(); k != nil; k, _ = c.Next() {
			other, _, err := getJSON[model.ReflexPendingJudgment](b, k)
			if err != nil {
				return err
			}
			if other.RuleID == rule.ID && judgmentOpen(other) && questionInvalid(rule, other, now) == "" {
				return nil
			}
		}
		if rule.BlockedReason == j.Reason {
			rule.BlockedReason, rule.BlockedNextStep, rule.UpdatedAt = "", "", now
			if err := putJSON(tx.Bucket(bucketReflexRules), []byte(rule.ID), rule); err != nil {
				return err
			}
		}
		mb := tx.Bucket(bucketMeta)
		key := []byte(PRTrackingMetaPrefix + rule.ID)
		rec, found, readErr := getJSON[model.PRTrackingRecord](mb, key)
		if readErr != nil {
			return readErr
		}
		if found && rec.VerificationState == model.PRVerifyNeedsModel && rec.CurrentHeadSHA == j.HeadSHA {
			rec.VerificationState = model.PRVerifyWatching
			rec.BlockedReason, rec.BlockedNextStep, rec.UpdatedAt = "", "", now
			if err := putJSON(mb, key, rec); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}
