package storage

import (
	"path/filepath"
	"testing"
	"time"

	"dorothy/internal/model"
)

func TestReminderTriggerLedgerAtomicAndIdempotent(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "dorothy.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	now := time.Date(2026, 12, 18, 7, 55, 0, 0, time.UTC)
	s.SetNowFunc(func() time.Time { return now })

	slot1 := time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)
	slot2 := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
	rem, err := s.AddReminderWithOptions(model.Reminder{
		Text:         "早会提醒",
		FireAt:       slot1,
		CronExpr:     "0 8 * * 1-5",
		Timezone:     "UTC",
		MissedPolicy: model.ReminderMissedCoalesce,
	})
	if err != nil {
		t.Fatalf("AddReminderWithOptions: %v", err)
	}
	if rem.Timezone != "UTC" || rem.MissedPolicy != model.ReminderMissedCoalesce || rem.NeedsInference {
		t.Fatalf("unexpected reminder metadata: %+v", rem)
	}
	if !rem.CreatedAt.Equal(now) {
		t.Fatalf("expected CreatedAt=%v from injected clock, got %v", now, rem.CreatedAt)
	}

	now = slot1
	trigID := ReminderTriggerID(rem.ID, slot1)
	plan := ReminderFirePlan{
		ReminderID:     rem.ID,
		ExpectedFireAt: slot1,
		NextStatus:     model.ReminderActive,
		NextFireAt:     slot2,
		LastFiredAt:    now,
		Triggers: []model.ReminderTrigger{{
			ID:            trigID,
			ReminderID:    rem.ID,
			ReminderText:  rem.Text,
			ScheduledAt:   slot1,
			FiredAt:       now,
			Status:        model.ReminderTriggerRecorded,
			Delivery:      model.ReminderDeliveryPendingView,
			MissedCount:   1,
			PolicyApplied: model.ReminderMissedCoalesce,
		}},
	}

	updated, created, committed, err := s.CommitReminderFire(plan)
	if err != nil || !committed || len(created) != 1 {
		t.Fatalf("CommitReminderFire: committed=%v created=%d err=%v", committed, len(created), err)
	}
	if !updated.FireAt.Equal(slot2) || !updated.LastFiredAt.Equal(now) {
		t.Fatalf("unexpected updated reminder: %+v", updated)
	}

	// Replaying with stale ExpectedFireAt must not commit.
	_, created2, committed2, err := s.CommitReminderFire(plan)
	if err != nil || committed2 || len(created2) != 0 {
		t.Fatalf("expected stale ExpectedFireAt to no-op: committed=%v created=%d err=%v", committed2, len(created2), err)
	}

	// Confirm the trigger and verify pending_view count.
	confirmed, err := s.ConfirmReminderTrigger(trigID, "2026-12-18#001", model.ReminderDeliveryPendingView, 0, "", "", "")
	if err != nil {
		t.Fatalf("ConfirmReminderTrigger: %v", err)
	}
	if confirmed.Status != model.ReminderTriggerConfirmed || confirmed.Delivery != model.ReminderDeliveryPendingView {
		t.Fatalf("unexpected confirmed trigger: %+v", confirmed)
	}
	cnt, err := s.PendingViewReminderCount()
	if err != nil || cnt != 1 {
		t.Fatalf("expected PendingViewReminderCount=1, got %d (err=%v)", cnt, err)
	}

	// Even if ExpectedFireAt were cleared to force a replay of the same slot,
	// CommitReminderFire must never overwrite or duplicate the existing trigger.
	replayPlan := plan
	replayPlan.ExpectedFireAt = time.Time{}
	_, createdReplay, committedReplay, err := s.CommitReminderFire(replayPlan)
	if err != nil || !committedReplay || len(createdReplay) != 0 {
		t.Fatalf("expected idempotent trigger skip on replay: committed=%v created=%d err=%v", committedReplay, len(createdReplay), err)
	}
	gotTrig, ok, err := s.GetReminderTrigger(trigID)
	if err != nil || !ok || gotTrig.Status != model.ReminderTriggerConfirmed || gotTrig.HistoryMsgID != "2026-12-18#001" {
		t.Fatalf("replay clobbered existing trigger: ok=%v err=%v tr=%+v", ok, err, gotTrig)
	}

	// Ack viewed transitions pending_view -> viewed and is idempotent.
	acked, changed, err := s.AckReminderTriggerViewed(trigID)
	if err != nil || !changed || acked.Delivery != model.ReminderDeliveryViewed {
		t.Fatalf("AckReminderTriggerViewed first call: changed=%v err=%v tr=%+v", changed, err, acked)
	}
	_, changed2, err := s.AckReminderTriggerViewed(trigID)
	if err != nil || changed2 {
		t.Fatalf("AckReminderTriggerViewed second call should be idempotent: changed=%v err=%v", changed2, err)
	}
	// ConfirmReminderTrigger must never downgrade ReminderDeliveryViewed.
	reconfirmed, err := s.ConfirmReminderTrigger(trigID, "2026-12-18#001", model.ReminderDeliveryPendingView, 0, "", "", "")
	if err != nil || reconfirmed.Delivery != model.ReminderDeliveryViewed {
		t.Fatalf("ConfirmReminderTrigger downgraded viewed state: %+v err=%v", reconfirmed, err)
	}
	if cnt, _ := s.PendingViewReminderCount(); cnt != 0 {
		t.Fatalf("expected PendingViewReminderCount=0 after ack, got %d", cnt)
	}

	// Paused reminder must be rejected inside CommitReminderFire and have its
	// queued follow-ups cancelled by CancelReminderFollowUps.
	if _, err := s.EnqueueWithMeta(model.QueueReminderFired, map[string]string{"reminder_id": rem.ID, "text": rem.Text}, trigID, model.WakeupRoleNonHuman, "seg-001", 1); err != nil {
		t.Fatalf("EnqueueWithMeta: %v", err)
	}
	if _, err := s.SetReminderStatus(rem.ID, model.ReminderPaused); err != nil {
		t.Fatalf("SetReminderStatus paused: %v", err)
	}
	cancelledCount, err := s.CancelReminderFollowUps(rem.ID, "reminder_paused")
	if err != nil || cancelledCount != 1 {
		t.Fatalf("expected 1 cancelled follow-up, got %d (err=%v)", cancelledCount, err)
	}
	_, createdPaused, committedPaused, err := s.CommitReminderFire(ReminderFirePlan{
		ReminderID:     rem.ID,
		ExpectedFireAt: slot2,
		NextStatus:     model.ReminderActive,
		NextFireAt:     slot2.Add(24 * time.Hour),
		Triggers: []model.ReminderTrigger{{
			ReminderID:  rem.ID,
			ScheduledAt: slot2,
		}},
	})
	if err != nil || committedPaused || len(createdPaused) != 0 {
		t.Fatalf("paused reminder must not commit fire: committed=%v created=%d err=%v", committedPaused, len(createdPaused), err)
	}

	// Verify skipped triggers have empty Delivery, cannot be overwritten by
	// Confirm/Unverified, and cannot be acknowledged via AckReminderTriggerViewed.
	slot3 := slot2.Add(24 * time.Hour)
	remSkip, err := s.AddReminderWithOptions(model.Reminder{Text: "跳过回归", FireAt: slot3})
	if err != nil {
		t.Fatalf("AddReminderWithOptions remSkip: %v", err)
	}
	skipTrigID := ReminderTriggerID(remSkip.ID, slot3)
	if _, _, committed, err := s.CommitReminderFire(ReminderFirePlan{
		ReminderID:     remSkip.ID,
		ExpectedFireAt: slot3,
		NextStatus:     model.ReminderFired,
		NextFireAt:     slot3,
		Triggers: []model.ReminderTrigger{{
			ID:          skipTrigID,
			ReminderID:  remSkip.ID,
			ScheduledAt: slot3,
			Status:      model.ReminderTriggerRecorded,
		}},
	}); err != nil || !committed {
		t.Fatalf("CommitReminderFire remSkip: committed=%v err=%v", committed, err)
	}
	// Recorded trigger cannot be acked before confirmation.
	if _, _, err := s.AckReminderTriggerViewed(skipTrigID); err == nil {
		t.Fatal("expected ErrTriggerNotAckable for recorded trigger")
	}
	// Follow-up enqueue deduplicates by trigger ID even if called twice before confirm.
	qA, newlyA, err := s.EnqueueReminderFollowUpIdempotent(remSkip.ID, skipTrigID, map[string]string{"reminder_id": remSkip.ID}, "seg-001", 1)
	if err != nil || !newlyA {
		t.Fatalf("first EnqueueReminderFollowUpIdempotent: newly=%v err=%v", newlyA, err)
	}
	qB, newlyB, err := s.EnqueueReminderFollowUpIdempotent(remSkip.ID, skipTrigID, map[string]string{"reminder_id": remSkip.ID}, "seg-001", 1)
	if err != nil || newlyB || qB.ID != qA.ID {
		t.Fatalf("second EnqueueReminderFollowUpIdempotent should deduplicate: newly=%v qB=%+v qA=%+v err=%v", newlyB, qB, qA, err)
	}
	// Mark skipped (simulating concurrent pause/cancel) -> Confirm & Unverified must fail with ErrReminderTriggerSkipped.
	skipped, err := s.MarkReminderTriggerSkipped(skipTrigID, "concurrent_cancel")
	if err != nil || skipped.Status != model.ReminderTriggerSkipped || skipped.Delivery != "" {
		t.Fatalf("MarkReminderTriggerSkipped: err=%v tr=%+v", err, skipped)
	}
	if _, err := s.ConfirmReminderTrigger(skipTrigID, "2026-12-22#001", model.ReminderDeliveryPendingView, 0, "", "", ""); err != ErrReminderTriggerSkipped {
		t.Fatalf("expected ErrReminderTriggerSkipped from ConfirmReminderTrigger, got %v", err)
	}
	if _, err := s.MarkReminderTriggerUnverified(skipTrigID, "2026-12-22#001", model.ReminderDeliveryPendingView, 0, "k", "d"); err != ErrReminderTriggerSkipped {
		t.Fatalf("expected ErrReminderTriggerSkipped from MarkReminderTriggerUnverified, got %v", err)
	}
	if _, _, err := s.AckReminderTriggerViewed(skipTrigID); err == nil {
		t.Fatal("expected ErrTriggerNotAckable for skipped trigger")
	}
}

func TestHistoryLogClockInjectionAndFindByTriggerID(t *testing.T) {
	dir := t.TempDir()
	cur := time.Date(2026, 12, 18, 23, 59, 0, 0, time.UTC)

	h, err := NewHistoryLogWithNow(dir, func() time.Time { return cur })
	if err != nil {
		t.Fatalf("NewHistoryLogWithNow: %v", err)
	}

	m1, err := h.AppendMessage(model.HistoryMessage{
		Speaker:    model.SpeakerSystem,
		Kind:       model.MessageKindReminder,
		Text:       "跨日前提醒",
		ReminderID: "r1",
		TriggerID:  "r1@2026-12-18T23:59:00Z",
	})
	if err != nil {
		t.Fatalf("AppendMessage m1: %v", err)
	}
	if m1.ID != "2026-12-18#001" || m1.TriggerID != "r1@2026-12-18T23:59:00Z" {
		t.Fatalf("unexpected m1: %+v", m1)
	}

	// Cross midnight on injected clock -> writes to 2026-12-19.md.
	cur = time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	m2, err := h.AppendMessage(model.HistoryMessage{
		Speaker:    model.SpeakerSystem,
		Kind:       model.MessageKindReminder,
		Text:       "次日提醒",
		ReminderID: "r1",
		TriggerID:  "r1@2026-12-19T08:00:00Z",
	})
	if err != nil {
		t.Fatalf("AppendMessage m2: %v", err)
	}
	if m2.ID != "2026-12-19#001" {
		t.Fatalf("expected 2026-12-19#001 after midnight rollover, got %q", m2.ID)
	}

	// Re-open from disk and verify FindByTriggerID across day files.
	h2, err := NewHistoryLogWithNow(dir, func() time.Time { return cur })
	if err != nil {
		t.Fatalf("reopen NewHistoryLogWithNow: %v", err)
	}
	found1, ok, err := h2.FindByTriggerID("r1@2026-12-18T23:59:00Z")
	if err != nil || !ok || found1.ID != m1.ID {
		t.Fatalf("FindByTriggerID m1: ok=%v err=%v msg=%+v", ok, err, found1)
	}
	found2, ok, err := h2.FindByTriggerID("r1@2026-12-19T08:00:00Z")
	if err != nil || !ok || found2.ID != m2.ID {
		t.Fatalf("FindByTriggerID m2: ok=%v err=%v msg=%+v", ok, err, found2)
	}
	if _, ok, err := h2.FindByTriggerID("r1@missing"); err != nil || ok {
		t.Fatalf("expected missing trigger not found: ok=%v err=%v", ok, err)
	}
}
