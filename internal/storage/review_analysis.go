package storage

import (
	"encoding/json"
	"time"

	"dorothy/internal/model"
	"go.etcd.io/bbolt"
)

// A queued question may have reached a paid model just before the process
// stopped. Never send it twice merely because the process restarted.
func (s *Store) RecoverReviewAnalyses() error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexJudgments)
		var interrupted []model.ReflexPendingJudgment
		if err := b.ForEach(func(_, v []byte) error {
			var j model.ReflexPendingJudgment
			if err := json.Unmarshal(v, &j); err != nil {
				return err
			}
			if j.Status == model.ReflexJudgmentQueued && j.Analysis != nil {
				interrupted = append(interrupted, j)
			}
			return nil
		}); err != nil {
			return err
		}
		for _, j := range interrupted {
			if err := parkAnalysis(b, j, s.now(), "interrupted"); err != nil {
				return err
			}
		}
		return nil
	})
}

func parkAnalysis(b *bbolt.Bucket, j model.ReflexPendingJudgment, now time.Time, why string) error {
	j.Status = model.ReflexJudgmentPendingModel
	j.NextStep = "模型判断未完成，请主人核对后答复。"
	j.AnalysisError = why
	j.UpdatedAt = now
	return putJSON(b, []byte(j.ID), j)
}

func (s *Store) ParkReviewAnalysis(id, attempt, reason string) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexJudgments)
		j, ok, err := getJSON[model.ReflexPendingJudgment](b, []byte(id))
		if err != nil {
			return err
		}
		if !ok || j.Status != model.ReflexJudgmentQueued || j.AttemptID != attempt {
			return ErrJudgmentStale
		}
		return parkAnalysis(b, j, s.now(), reason)
	})
}

func (s *Store) ClaimReviewAnalysis(id, attempt string) (model.ReflexPendingJudgment, error) {
	var out model.ReflexPendingJudgment
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexJudgments)
		j, ok, err := getJSON[model.ReflexPendingJudgment](b, []byte(id))
		if err != nil {
			return err
		}
		if !ok || j.Status != model.ReflexJudgmentPendingModel || j.Analysis == nil || j.AttemptID != "" || attempt == "" {
			return ErrJudgmentStale
		}
		now := s.now()
		if _, err = currentQuestionRule(tx, j, now); err != nil {
			return err
		}
		j.Status, j.AttemptID, j.UpdatedAt = model.ReflexJudgmentQueued, attempt, now
		j.NextStep = "正在核对审查意见，仍需等待正式审查结果。"
		out = j
		return putJSON(b, []byte(id), j)
	})
	return out, err
}

func (s *Store) ReviewAnalysisCurrent(id, attempt string) bool {
	err := s.db.View(func(tx *bbolt.Tx) error {
		j, ok, err := getJSON[model.ReflexPendingJudgment](tx.Bucket(bucketReflexJudgments), []byte(id))
		if err != nil {
			return err
		}
		if !ok || j.Status != model.ReflexJudgmentQueued || j.AttemptID != attempt {
			return ErrJudgmentStale
		}
		_, err = currentQuestionRule(tx, j, s.now())
		return err
	})
	return err == nil
}

func (s *Store) MarkReviewAnswerVisible(id, msgID string) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketReflexJudgments)
		j, ok, err := getJSON[model.ReflexPendingJudgment](b, []byte(id))
		if err != nil {
			return err
		}
		if !ok || j.Status != model.ReflexJudgmentResolved || j.AnsweredBy != "model" || msgID == "" {
			return ErrJudgmentStale
		}
		j.HistoryMsgID = msgID
		return putJSON(b, []byte(id), j)
	})
}
