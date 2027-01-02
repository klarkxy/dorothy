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

func TestBeginWriteIntentStateMachineGuards(t *testing.T) {
	st, _ := openTestStore(t)

	// Pending intent blocks a different key on the same (Action, TargetID).
	rec1, err := st.BeginWriteIntent(model.WriteIntentRecord{
		SegmentID: "seg-001",
		AttemptID: "att-1",
		OpID:      "op-1",
		TargetID:  "target-1",
		Action:    "external_write",
	})
	if err != nil {
		t.Fatalf("BeginWriteIntent rec1: %v", err)
	}
	if _, err := st.BeginWriteIntent(model.WriteIntentRecord{
		SegmentID: "seg-001",
		AttemptID: "att-2",
		OpID:      "op-2",
		TargetID:  "target-1",
		Action:    "external_write",
	}); !errors.Is(err, ErrUnverifiedIntentExists) {
		t.Fatalf("expected ErrUnverifiedIntentExists for concurrent pending_dispatch, got %v", err)
	}

	// Dispatched intent blocks same-key re-entry (must not overwrite back to pending_dispatch).
	if err := st.MarkWriteIntentDispatched(rec1.Key); err != nil {
		t.Fatalf("MarkWriteIntentDispatched: %v", err)
	}
	if _, err := st.BeginWriteIntent(rec1); !errors.Is(err, ErrUnverifiedIntentExists) {
		t.Fatalf("expected ErrUnverifiedIntentExists on same-key dispatched re-entry, got %v", err)
	}

	// Confirmed intent blocks same-key re-entry and preserves evidence.
	if err := st.ConfirmWriteIntent(rec1.Key, "ev-ok"); err != nil {
		t.Fatalf("ConfirmWriteIntent: %v", err)
	}
	if _, err := st.BeginWriteIntent(rec1); !errors.Is(err, ErrIntentAlreadyConfirmed) {
		t.Fatalf("expected ErrIntentAlreadyConfirmed on same-key confirmed re-entry, got %v", err)
	}
	loaded, ok, err := st.GetWriteIntent(rec1.Key)
	if err != nil || !ok || loaded.Status != model.WorkIntentConfirmed || loaded.Evidence != "ev-ok" {
		t.Fatalf("confirmed intent was mutated: ok=%v rec=%+v err=%v", ok, loaded, err)
	}

	// Cancelled intent blocks same-key re-entry.
	rec2, err := st.BeginWriteIntent(model.WriteIntentRecord{
		SegmentID: "seg-001",
		AttemptID: "att-3",
		OpID:      "op-3",
		TargetID:  "target-2",
		Action:    "external_write",
	})
	if err != nil {
		t.Fatalf("BeginWriteIntent rec2: %v", err)
	}
	if err := st.CancelWriteIntent(rec2.Key, "aborted"); err != nil {
		t.Fatalf("CancelWriteIntent: %v", err)
	}
	if _, err := st.BeginWriteIntent(rec2); !errors.Is(err, ErrIntentCancelled) {
		t.Fatalf("expected ErrIntentCancelled on same-key cancelled re-entry, got %v", err)
	}
}

func TestRecoverProcessingMultiAttemptPrecedenceAndExternalIntentIsolation(t *testing.T) {
	st, _ := openTestStore(t)

	// Queue item q1 left processing, with epoch-10 confirmed and epoch-2 cancelled
	// ("epoch-10" < "epoch-2" lexicographically, testing precedence over key order).
	q1, err := st.EnqueueWithMeta(model.QueueMasterMessage, "hello", "m1", model.WakeupRoleMaster, "seg-001", 10)
	if err != nil {
		t.Fatalf("enqueue q1: %v", err)
	}
	if _, ok, err := st.ClaimNext(); err != nil || !ok {
		t.Fatalf("claim q1: ok=%v err=%v", ok, err)
	}
	iConfirmed, err := st.BeginWriteIntent(model.WriteIntentRecord{
		SegmentID: "seg-001",
		AttemptID: "epoch-10",
		OpID:      "turn:m1",
		TargetID:  "m1",
		Action:    "turn_reply",
	})
	if err != nil {
		t.Fatalf("begin confirmed intent: %v", err)
	}
	if err := st.ConfirmWriteIntent(iConfirmed.Key, "dot-reply-1"); err != nil {
		t.Fatalf("confirm intent: %v", err)
	}
	iCancelled, err := st.BeginWriteIntent(model.WriteIntentRecord{
		SegmentID: "seg-001",
		AttemptID: "epoch-2",
		OpID:      "turn:m1",
		TargetID:  "m1",
		Action:    "turn_reply",
	})
	if err != nil {
		t.Fatalf("begin cancelled intent: %v", err)
	}
	if err := st.CancelWriteIntent(iCancelled.Key, "stale_driver_epoch"); err != nil {
		t.Fatalf("cancel intent: %v", err)
	}

	rep, err := st.RecoverProcessingWithEvidence(nil)
	if err != nil {
		t.Fatalf("RecoverProcessingWithEvidence: %v", err)
	}
	if rep.Confirmed != 1 {
		t.Fatalf("expected Confirmed=1 despite lexicographically later cancelled intent, got %+v", rep)
	}
	seq1, _ := ParseQueueSeq(q1.ID)
	gotQ1, _, _ := st.GetQueueItem(seq1)
	if gotQ1.Status != model.QueueDone {
		t.Fatalf("expected q1 QueueDone, got %q", gotQ1.Status)
	}

	// CancelQueueItemByRef must cancel turn_reply intent for refID without
	// cancelling an unrelated external_write intent sharing the same TargetID.
	_, err = st.EnqueueWithMeta(model.QueueMasterMessage, "msg2", "shared-id", model.WakeupRoleMaster, "seg-001", 1)
	if err != nil {
		t.Fatalf("enqueue msg2: %v", err)
	}
	extIntent, err := st.BeginWriteIntent(model.WriteIntentRecord{
		SegmentID: "seg-001",
		AttemptID: "att-1",
		OpID:      "op-ext",
		TargetID:  "shared-id",
		Action:    "external_write",
	})
	if err != nil {
		t.Fatalf("begin external intent: %v", err)
	}
	if err := st.MarkWriteIntentDispatched(extIntent.Key); err != nil {
		t.Fatalf("mark external dispatched: %v", err)
	}
	if _, err := st.CancelQueueItemByRef("shared-id", "withdrawn_by_master"); err != nil {
		t.Fatalf("CancelQueueItemByRef: %v", err)
	}
	reloadedExt, ok, err := st.GetWriteIntent(extIntent.Key)
	if err != nil || !ok || reloadedExt.Status != model.WorkIntentDispatchedUnverified {
		t.Fatalf("external_write intent should remain dispatched_unverified, got ok=%v rec=%+v err=%v", ok, reloadedExt, err)
	}
}

func TestClaimNextInferenceStrictFIFO(t *testing.T) {
	st, _ := openTestStore(t)

	q1, err := st.EnqueueWithMeta(model.QueueMasterMessage, "first", "m1", model.WakeupRoleMaster, "seg-001", 1)
	if err != nil {
		t.Fatalf("enqueue q1: %v", err)
	}
	seq1, _ := ParseQueueSeq(q1.ID)
	if err := st.ParkQueueItem(seq1, "offline"); err != nil {
		t.Fatalf("ParkQueueItem q1: %v", err)
	}
	// With only parked items and no pending items, ClaimNextInferenceStrictFIFO stays idle.
	if _, ok, err := st.ClaimNextInferenceStrictFIFO(nil); err != nil || ok {
		t.Fatalf("expected no claim when only parked items exist, got ok=%v err=%v", ok, err)
	}

	// Enqueue newer pending item m2: strict FIFO must claim parked m1 first.
	if _, err := st.EnqueueWithMeta(model.QueueMasterMessage, "second", "m2", model.WakeupRoleMaster, "seg-001", 1); err != nil {
		t.Fatalf("enqueue q2: %v", err)
	}
	claimed, ok, err := st.ClaimNextInferenceStrictFIFO(nil)
	if err != nil || !ok || claimed.RefID != "m1" {
		t.Fatalf("expected older parked m1 claimed ahead of pending m2, got ok=%v item=%+v err=%v", ok, claimed, err)
	}
}

func TestBranchDriverWaitPreservesOnlyItsOwnFIFO(t *testing.T) {
	st, _ := openTestStore(t)
	add := func(branch, id string) uint64 {
		t.Helper()
		item, _, err := st.EnqueueOwnerMessage(id, id, "seg-"+branch, 1, branch, "", "")
		if err != nil {
			t.Fatal(err)
		}
		seq, err := ParseQueueSeq(item.ID)
		if err != nil {
			t.Fatal(err)
		}
		return seq
	}
	first := add("branch/a", "first")
	if err := st.ParkQueueItem(first, "offline"); err != nil {
		t.Fatal(err)
	}
	add("branch/a", "second")
	add("branch/b", "other")
	claim := func(want string) {
		t.Helper()
		item, ok, err := st.ClaimBranchTurn(func(item model.QueueItem) bool { return item.BranchRef != "" })
		if err != nil || ok != (want != "") || item.RefID != want {
			t.Fatalf("want %q, got %+v %v", want, item, err)
		}
		if ok {
			seq, _ := ParseQueueSeq(item.ID)
			if err := st.MarkQueueDone(seq); err != nil {
				t.Fatal(err)
			}
		}
	}
	claim("other")
	claim("")
	if n, err := st.ResumeWaitingMatching(func(it model.QueueItem) bool { return it.BranchRef == "main" }); err != nil || n != 0 {
		t.Fatalf("main resumed branch: %d %v", n, err)
	}
	claim("")
	if n, err := st.ResumeWaitingQueueItems(); err != nil || n != 1 {
		t.Fatalf("resume: %d %v", n, err)
	}
	claim("first")
	claim("second")
}
