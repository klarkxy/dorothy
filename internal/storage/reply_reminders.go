package storage

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"dorothy/internal/model"
	"go.etcd.io/bbolt"
)

var ErrReminderSettled = errors.New("reminder already satisfied by an owner reply")

// The message, acknowledgement key and any waiting reminders it settles
// become actionable in one transaction. A retry returning an existing queue
// item cannot satisfy a reminder that was only created after the original.
func (s *Store) EnqueueOwnerMessage(payload any, msgID, segmentID string, epoch uint64, branch, cmdID, reply string) (model.QueueItem, []model.Reminder, error) {
	var changed []model.Reminder
	item, err := s.enqueueWithMeta(model.QueueMasterMessage, payload, msgID, model.WakeupRoleMaster, segmentID, epoch, branch, func(tx *bbolt.Tx) error {
		if cmdID != "" {
			if err := tx.Bucket(bucketMeta).Put([]byte("dedup:cmd:"+cmdID), []byte(msgID)); err != nil {
				return err
			}
		}
		reply = strings.TrimSpace(reply)
		if reply == "" || len(reply) > model.MaxReplyBytes {
			return nil
		}
		now := s.now()
		var err error
		changed, err = changeReplyEvidence(tx, func(r *model.Reminder) bool {
			if r.UnlessReply != reply || (r.Status != model.ReminderActive && r.Status != model.ReminderSatisfied) ||
				!now.Before(r.FireAt) || now.Before(r.CreatedAt) || slices.Contains(r.ReplyIDs, msgID) {
				return false
			}
			r.Status = model.ReminderSatisfied
			r.ReplyIDs = append(r.ReplyIDs, msgID)
			r.UpdatedAt = now
			return true
		})
		return err
	})
	return item, changed, err
}

func (s *Store) withdrawReply(tx *bbolt.Tx, msgID string) ([]model.Reminder, error) {
	now := s.now()
	return changeReplyEvidence(tx, func(r *model.Reminder) bool {
		if r.Status != model.ReminderSatisfied {
			return false
		}
		i := slices.Index(r.ReplyIDs, msgID)
		if i < 0 {
			return false
		}
		r.ReplyIDs = slices.Delete(r.ReplyIDs, i, i+1)
		if len(r.ReplyIDs) == 0 {
			r.Status = model.ReminderActive
		}
		r.UpdatedAt = now
		return true
	})
}

func changeReplyEvidence(tx *bbolt.Tx, change func(*model.Reminder) bool) ([]model.Reminder, error) {
	b := tx.Bucket(bucketReminders)
	var changed []model.Reminder
	if err := b.ForEach(func(_, v []byte) error {
		var r model.Reminder
		if err := json.Unmarshal(v, &r); err != nil {
			return err
		}
		if r.UnlessReply != "" && change(&r) {
			changed = append(changed, r)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for _, r := range changed {
		if err := putJSON(b, []byte(r.ID), r); err != nil {
			return nil, err
		}
	}
	return changed, nil
}
