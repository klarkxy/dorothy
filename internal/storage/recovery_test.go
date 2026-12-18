package storage

import (
	"errors"
	"testing"

	"dorothy/internal/model"
)

func TestWriteIntentFourStateAndQueueParking(t *testing.T) {
	st, _ := openTestStore(t)

	// 1. Begin -> Dispatched -> Duplicate blocked -> Confirm -> Subsequent write allowed.
	rec1, err := st.BeginWriteIntent(model.WriteIntentRecord{
		SegmentID: "seg-001",
		AttemptID: "att-1",
		OpID:      "op-1",
		TargetID:  "item-9",
		Action:    "task_pause",
	})
	if err != nil {
		t.Fatalf("BeginWriteIntent: %v", err)
	}
	if rec1.Status != model.WorkIntentPendingDispatch {
		t.Fatalf("expected pending_dispatch, got %q", rec1.Status)
	}
	if err := st.MarkWriteIntentDispatched(rec1.Key); err != nil {
		t.Fatalf("MarkWriteIntentDispatched: %v", err)
	}
	if _, err := st.BeginWriteIntent(model.WriteIntentRecord{
		SegmentID: "seg-001",
		AttemptID: "att-2",
		OpID:      "op-2",
		TargetID:  "item-9",
		Action:    "task_pause",
	}); !errors.Is(err, ErrUnverifiedIntentExists) {
		t.Fatalf("expected ErrUnverifiedIntentExists, got %v", err)
	}
	if err := st.ConfirmWriteIntent(rec1.Key, "receipt-123"); err != nil {
		t.Fatalf("ConfirmWriteIntent: %v", err)
	}
	loaded, ok, err := st.GetWriteIntent(rec1.Key)
	if err != nil || !ok || loaded.Status != model.WorkIntentConfirmed || loaded.Evidence != "receipt-123" {
		t.Fatalf("unexpected confirmed intent: ok=%v rec=%+v err=%v", ok, loaded, err)
	}

	// 2. Park -> Cancel one -> Resume preserves FIFO and never resurrects cancelled.
	q1, err := st.EnqueueWithMeta(model.QueueMasterMessage, "first", "m1", model.WakeupRoleMaster, "seg-001", 1)
	if err != nil {
		t.Fatalf("enqueue q1: %v", err)
	}
	q2, err := st.EnqueueWithMeta(model.QueueMasterMessage, "second", "m2", model.WakeupRoleMaster, "seg-001", 1)
	if err != nil {
		t.Fatalf("enqueue q2: %v", err)
	}
	seq1, _ := ParseQueueSeq(q1.ID)
	seq2, _ := ParseQueueSeq(q2.ID)
	if err := st.ParkQueueItem(seq1, "offline"); err != nil {
		t.Fatalf("ParkQueueItem q1: %v", err)
	}
	if err := st.ParkQueueItem(seq2, "offline"); err != nil {
		t.Fatalf("ParkQueueItem q2: %v", err)
	}
	if n, err := st.WaitingQueueCount(); err != nil || n != 2 {
		t.Fatalf("expected 2 waiting items, got n=%d err=%v", n, err)
	}
	if cancelled, err := st.CancelQueueItemByRef("m1", "withdrawn"); err != nil || cancelled != 1 {
		t.Fatalf("CancelQueueItemByRef: cancelled=%d err=%v", cancelled, err)
	}
	resumed, err := st.ResumeWaitingQueueItems()
	if err != nil || resumed != 1 {
		t.Fatalf("ResumeWaitingQueueItems: resumed=%d err=%v", resumed, err)
	}
	claimed, ok, err := st.ClaimNext()
	if err != nil || !ok || claimed.RefID != "m2" {
		t.Fatalf("expected only m2 claimed after resume, got ok=%v item=%+v err=%v", ok, claimed, err)
	}
}
