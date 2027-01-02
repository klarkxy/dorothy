package storage

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"dorothy/internal/model"
)

func openTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "nested", "dorothy.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open(%q): %v", dbPath, err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, dbPath
}

func TestAgreementsCRUDAndPersistence(t *testing.T) {
	s, dbPath := openTestStore(t)

	a1, err := s.AddAgreement("Report conclusions first.", "2026-12-17#001", "先给结论")
	if err != nil {
		t.Fatalf("AddAgreement a1: %v", err)
	}
	if a1.ID != "a1" || !a1.Active || a1.SourceMsgID != "2026-12-17#001" {
		t.Fatalf("unexpected a1: %+v", a1)
	}

	a2, err := s.AddAgreement("Use Chinese for replies.", "2026-12-17#003", "")
	if err != nil {
		t.Fatalf("AddAgreement a2: %v", err)
	}
	if a2.ID != "a2" {
		t.Fatalf("expected ID a2, got %q", a2.ID)
	}

	updated, err := s.UpdateAgreement("a1", "Always lead with one-sentence summary.")
	if err != nil {
		t.Fatalf("UpdateAgreement: %v", err)
	}
	if updated.Text != "Always lead with one-sentence summary." {
		t.Fatalf("unexpected updated text: %q", updated.Text)
	}

	removed, err := s.RemoveAgreement("a2")
	if err != nil {
		t.Fatalf("RemoveAgreement: %v", err)
	}
	if removed.Active {
		t.Fatalf("expected a2 to be inactive after RemoveAgreement")
	}

	active, err := s.ListAgreements(false)
	if err != nil {
		t.Fatalf("ListAgreements(false): %v", err)
	}
	if len(active) != 1 || active[0].ID != "a1" {
		t.Fatalf("expected [a1], got %+v", active)
	}

	all, err := s.ListAgreements(true)
	if err != nil {
		t.Fatalf("ListAgreements(true): %v", err)
	}
	if len(all) != 2 || all[0].ID != "a1" || all[1].ID != "a2" {
		t.Fatalf("expected [a1 a2], got %+v", all)
	}

	if _, err := s.UpdateAgreement("a999", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// Reopen DB and verify counter continuity.
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	a3, err := reopened.AddAgreement("Third rule", "2026-12-17#005", "")
	if err != nil {
		t.Fatalf("AddAgreement after reopen: %v", err)
	}
	if a3.ID != "a3" {
		t.Fatalf("expected ID a3 after reopen, got %q", a3.ID)
	}
}

func TestCognitionsVersioningAndTopCognitions(t *testing.T) {
	s, _ := openTestStore(t)

	c1, err := s.AddCognition("Prefers concise answers", "observed", "chat", false)
	if err != nil {
		t.Fatalf("AddCognition c1: %v", err)
	}
	if c1.ID != "c1" || c1.Version != 1 || len(c1.History) != 1 {
		t.Fatalf("unexpected c1: %+v", c1)
	}

	time.Sleep(5 * time.Millisecond)
	c2, err := s.AddCognition("Pinned profile fact", "explicit", "ui", true)
	if err != nil {
		t.Fatalf("AddCognition c2: %v", err)
	}

	time.Sleep(5 * time.Millisecond)
	c3, err := s.AddCognition("Newest unpinned cognition", "observed", "chat", false)
	if err != nil {
		t.Fatalf("AddCognition c3: %v", err)
	}

	time.Sleep(5 * time.Millisecond)
	c1v2, err := s.UpdateCognition(c1.ID, "Prefers concise bullet answers", "refined", "ui", nil)
	if err != nil {
		t.Fatalf("UpdateCognition: %v", err)
	}
	if c1v2.Version != 2 || len(c1v2.History) != 2 {
		t.Fatalf("expected version 2 with 2 history entries, got %+v", c1v2)
	}
	if c1v2.History[0].Text != "Prefers concise answers" || c1v2.History[1].Text != "Prefers concise bullet answers" {
		t.Fatalf("unexpected history: %+v", c1v2.History)
	}

	st, err := s.GetDreamState()
	if err != nil {
		t.Fatalf("GetDreamState: %v", err)
	}
	if st.CognitionStoreVersion != 4 {
		t.Fatalf("expected CognitionStoreVersion=4 (3 adds + 1 update), got %d", st.CognitionStoreVersion)
	}

	// Pin toggle without changing text.
	pinTrue := true
	c3v2, err := s.UpdateCognition(c3.ID, "", "user pinned", "ui", &pinTrue)
	if err != nil {
		t.Fatalf("UpdateCognition pin only: %v", err)
	}
	if !c3v2.Pinned || c3v2.Text != "Newest unpinned cognition" || c3v2.Version != 2 {
		t.Fatalf("unexpected c3v2: %+v", c3v2)
	}

	// Remove c2 (soft delete) and check TopCognitions ordering (pinned first, then ConfirmedAt desc).
	if _, err := s.RemoveCognition(c2.ID); err != nil {
		t.Fatalf("RemoveCognition c2: %v", err)
	}

	c4, err := s.AddCognition("Another unpinned", "observed", "chat", false)
	if err != nil {
		t.Fatalf("AddCognition c4: %v", err)
	}

	top, err := s.TopCognitions(2)
	if err != nil {
		t.Fatalf("TopCognitions: %v", err)
	}
	if len(top) != 2 {
		t.Fatalf("expected 2 top cognitions, got %d", len(top))
	}
	if top[0].ID != c3.ID || top[1].ID != c4.ID {
		t.Fatalf("expected [%s %s], got [%s %s]", c3.ID, c4.ID, top[0].ID, top[1].ID)
	}

	got, ok, err := s.GetCognition(c1.ID)
	if err != nil || !ok || got.Version != 2 {
		t.Fatalf("GetCognition failed: ok=%v err=%v got=%+v", ok, err, got)
	}
}

func TestApplyDreamOpsOptimisticLockAndPinnedProtection(t *testing.T) {
	s, _ := openTestStore(t)

	pinned, err := s.AddCognition("Core pinned identity", "manual", "ui", true)
	if err != nil {
		t.Fatalf("AddCognition pinned: %v", err)
	}
	mutable, err := s.AddCognition("Likes morning coffee", "observed", "chat", false)
	if err != nil {
		t.Fatalf("AddCognition mutable: %v", err)
	}
	toRemove, err := s.AddCognition("Outdated assumption", "observed", "chat", false)
	if err != nil {
		t.Fatalf("AddCognition toRemove: %v", err)
	}

	baseState, err := s.GetDreamState()
	if err != nil {
		t.Fatalf("GetDreamState: %v", err)
	}
	staleVersion := baseState.CognitionStoreVersion

	// Simulate concurrent edit bumping CognitionStoreVersion.
	if _, err := s.UpdateCognition(mutable.ID, "Likes morning espresso", "user edit", "ui", nil); err != nil {
		t.Fatalf("concurrent UpdateCognition: %v", err)
	}

	dreamNow := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	_, _, err = s.ApplyDreamOps(staleVersion, model.DreamResult{
		Ops: []model.DreamOp{{Op: "add", Text: "Should conflict"}},
	}, "2026-12-17#010", dreamNow)
	if !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict, got %v", err)
	}

	// Reload fresh version and verify pinned protection with update/remove ignored.
	freshState, err := s.GetDreamState()
	if err != nil {
		t.Fatalf("GetDreamState fresh: %v", err)
	}
	changed, afterNoOp, err := s.ApplyDreamOps(freshState.CognitionStoreVersion, model.DreamResult{
		Ops: []model.DreamOp{
			{Op: "update", ID: pinned.ID, Text: "Mutated pinned", Reason: "should ignore"},
			{Op: "remove", ID: pinned.ID, Reason: "should ignore"},
		},
		AgreementNotes: "Potential agreement conflict note",
	}, "2026-12-17#010", dreamNow)
	if err != nil {
		t.Fatalf("ApplyDreamOps pinned-only: %v", err)
	}
	if changed {
		t.Fatalf("expected changed=false when only pinned update/remove were proposed")
	}
	if afterNoOp.CognitionStoreVersion != freshState.CognitionStoreVersion {
		t.Fatalf("expected CognitionStoreVersion unchanged (%d), got %d", freshState.CognitionStoreVersion, afterNoOp.CognitionStoreVersion)
	}
	if afterNoOp.PendingAgreementNotes != "Potential agreement conflict note" {
		t.Fatalf("expected PendingAgreementNotes saved, got %q", afterNoOp.PendingAgreementNotes)
	}

	// Apply valid dream ops: confirm pinned, update mutable, remove toRemove, add new.
	later := dreamNow.Add(time.Hour)
	changed, afterApply, err := s.ApplyDreamOps(afterNoOp.CognitionStoreVersion, model.DreamResult{
		Ops: []model.DreamOp{
			{Op: "confirm", ID: pinned.ID},
			{Op: "update", ID: mutable.ID, Text: "Prefers black espresso", Reason: "dream synthesis"},
			{Op: "remove", ID: toRemove.ID, Reason: "obsolete"},
			{Op: "add", Text: "Works late on Fridays", Reason: "pattern"},
		},
	}, "2026-12-17#015", later)
	if err != nil {
		t.Fatalf("ApplyDreamOps: %v", err)
	}
	if !changed {
		t.Fatalf("expected changed=true")
	}
	if afterApply.CognitionStoreVersion != afterNoOp.CognitionStoreVersion+1 {
		t.Fatalf("expected CognitionStoreVersion incremented to %d, got %d", afterNoOp.CognitionStoreVersion+1, afterApply.CognitionStoreVersion)
	}
	if afterApply.LastDreamHistoryMsgID != "2026-12-17#015" || !afterApply.LastDreamAt.Equal(later) {
		t.Fatalf("unexpected DreamState metadata: %+v", afterApply)
	}
	if afterApply.PendingAgreementNotes != "" {
		t.Fatalf("expected empty PendingAgreementNotes, got %q", afterApply.PendingAgreementNotes)
	}

	gotPinned, _, _ := s.GetCognition(pinned.ID)
	if gotPinned.Text != "Core pinned identity" || !gotPinned.Active || !gotPinned.ConfirmedAt.Equal(later) {
		t.Fatalf("pinned cognition mutated unexpectedly: %+v", gotPinned)
	}

	gotMutable, _, _ := s.GetCognition(mutable.ID)
	if gotMutable.Text != "Prefers black espresso" || gotMutable.Version != 3 || len(gotMutable.History) != 3 {
		t.Fatalf("mutable cognition not updated properly: %+v", gotMutable)
	}
	if gotMutable.History[2].Source != "dream" {
		t.Fatalf("expected dream source in history, got %+v", gotMutable.History[2])
	}

	gotRemoved, _, _ := s.GetCognition(toRemove.ID)
	if gotRemoved.Active {
		t.Fatalf("expected %s to be deactivated", toRemove.ID)
	}

	// Verify SaveDreamState roundtrip.
	customState := afterApply
	customState.LastFailureAt = later.Add(5 * time.Minute)
	if err := s.SaveDreamState(customState); err != nil {
		t.Fatalf("SaveDreamState: %v", err)
	}
	loadedState, err := s.GetDreamState()
	if err != nil || !loadedState.LastFailureAt.Equal(customState.LastFailureAt) {
		t.Fatalf("SaveDreamState roundtrip mismatch: err=%v loaded=%+v", err, loadedState)
	}
}

func TestRemindersCRUDAndDueReminders(t *testing.T) {
	s, _ := openTestStore(t)

	base := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	r1, err := s.AddReminder("Drink water", base.Add(10*time.Minute), "")
	if err != nil {
		t.Fatalf("AddReminder r1: %v", err)
	}
	r2, err := s.AddReminder("Standup", base.Add(5*time.Minute), "0 9 * * 1-5")
	if err != nil {
		t.Fatalf("AddReminder r2: %v", err)
	}
	r3, err := s.AddReminder("Future task", base.Add(2*time.Hour), "")
	if err != nil {
		t.Fatalf("AddReminder r3: %v", err)
	}
	r4, err := s.AddReminder("Paused due task", base.Add(-1*time.Minute), "")
	if err != nil {
		t.Fatalf("AddReminder r4: %v", err)
	}

	if _, err := s.SetReminderStatus(r4.ID, model.ReminderPaused); err != nil {
		t.Fatalf("SetReminderStatus paused: %v", err)
	}
	if _, err := s.SetReminderStatus(r3.ID, model.ReminderCancelled); err != nil {
		t.Fatalf("SetReminderStatus cancelled: %v", err)
	}

	defaultList, err := s.ListReminders(false)
	if err != nil {
		t.Fatalf("ListReminders(false): %v", err)
	}
	if len(defaultList) != 3 { // r1, r2 active + r4 paused
		t.Fatalf("expected 3 active+paused reminders, got %d", len(defaultList))
	}
	allList, err := s.ListReminders(true)
	if err != nil {
		t.Fatalf("ListReminders(true): %v", err)
	}
	if len(allList) != 4 {
		t.Fatalf("expected 4 total reminders, got %d", len(allList))
	}

	due, err := s.DueReminders(base.Add(10 * time.Minute))
	if err != nil {
		t.Fatalf("DueReminders: %v", err)
	}
	if len(due) != 2 || due[0].ID != r2.ID || due[1].ID != r1.ID {
		t.Fatalf("expected due [r2 r1], got %+v", due)
	}

	prevUpdatedAt := r1.UpdatedAt
	r1.Status = model.ReminderFired
	r1.LastFiredAt = base.Add(10 * time.Minute)
	updated, err := s.UpdateReminder(r1)
	if err != nil {
		t.Fatalf("UpdateReminder: %v", err)
	}
	got, ok, err := s.GetReminder(r1.ID)
	if err != nil || !ok || got.Status != model.ReminderFired {
		t.Fatalf("GetReminder mismatch: ok=%v err=%v got=%+v", ok, err, got)
	}
	if updated.Status != model.ReminderFired || updated.UpdatedAt.IsZero() || !updated.UpdatedAt.Equal(got.UpdatedAt) || updated.UpdatedAt.Before(prevUpdatedAt) {
		t.Fatalf("UpdateReminder returned stale or mismatched copy: updated=%+v got=%+v prevUpdatedAt=%v", updated, got, prevUpdatedAt)
	}
}

func TestQueueFIFOAndRecoverProcessingAcrossReopen(t *testing.T) {
	s, dbPath := openTestStore(t)

	q1, err := s.Enqueue(model.QueueMasterMessage, "first")
	if err != nil {
		t.Fatalf("Enqueue q1: %v", err)
	}
	q2, err := s.Enqueue(model.QueueReminderFired, map[string]string{"id": "r1"})
	if err != nil {
		t.Fatalf("Enqueue q2: %v", err)
	}
	q3, err := s.Enqueue(model.QueueDreamTick, nil)
	if err != nil {
		t.Fatalf("Enqueue q3: %v", err)
	}

	if pending, err := s.PendingQueueCount(); err != nil || pending != 3 {
		t.Fatalf("expected 3 pending, got %d (err=%v)", pending, err)
	}

	// Claim q1 and mark done.
	c1, ok, err := s.ClaimNext()
	if err != nil || !ok || c1.ID != q1.ID || c1.Status != model.QueueProcessing || c1.Attempts != 1 {
		t.Fatalf("ClaimNext q1 failed: ok=%v err=%v item=%+v", ok, err, c1)
	}
	seq1, err := ParseQueueSeq(c1.ID)
	if err != nil {
		t.Fatalf("ParseQueueSeq: %v", err)
	}
	if err := s.MarkQueueDone(seq1); err != nil {
		t.Fatalf("MarkQueueDone: %v", err)
	}

	// Claim q2 (leaves it in QueueProcessing to simulate crash mid-turn).
	c2, ok, err := s.ClaimNext()
	if err != nil || !ok || c2.ID != q2.ID {
		t.Fatalf("ClaimNext q2 failed: ok=%v err=%v item=%+v", ok, err, c2)
	}

	if pending, err := s.PendingQueueCount(); err != nil || pending != 1 {
		t.Fatalf("expected 1 pending (q3), got %d (err=%v)", pending, err)
	}

	// Segment state & counter check before reopen.
	segID1, err := s.NextSegmentID()
	if err != nil || segID1 != "seg-001" {
		t.Fatalf("NextSegmentID: %q, err=%v", segID1, err)
	}
	if err := s.SaveSegmentState(model.SegmentState{
		SegmentID:     segID1,
		Harness:       model.HarnessClaude,
		TurnCount:     3,
		NeedsRotation: true,
	}); err != nil {
		t.Fatalf("SaveSegmentState: %v", err)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	recovered, err := reopened.RecoverProcessing()
	if err != nil {
		t.Fatalf("RecoverProcessing: %v", err)
	}
	if recovered != 1 {
		t.Fatalf("expected 1 recovered item, got %d", recovered)
	}
	if pending, err := reopened.PendingQueueCount(); err != nil || pending != 2 {
		t.Fatalf("expected 2 pending after recovery, got %d (err=%v)", pending, err)
	}

	// FIFO resumes with q2 first, then q3.
	reclaimed2, ok, err := reopened.ClaimNext()
	if err != nil || !ok || reclaimed2.ID != q2.ID || reclaimed2.Attempts != 2 {
		t.Fatalf("expected reclaimed q2 with Attempts=2, got ok=%v err=%v item=%+v", ok, err, reclaimed2)
	}
	seq2, _ := ParseQueueSeq(reclaimed2.ID)
	if err := reopened.MarkQueueFailed(seq2, "boom"); err != nil {
		t.Fatalf("MarkQueueFailed: %v", err)
	}

	claimed3, ok, err := reopened.ClaimNext()
	if err != nil || !ok || claimed3.ID != q3.ID {
		t.Fatalf("expected q3, got ok=%v err=%v item=%+v", ok, err, claimed3)
	}
	seq3, _ := ParseQueueSeq(claimed3.ID)
	if err := reopened.MarkQueueDone(seq3); err != nil {
		t.Fatalf("MarkQueueDone q3: %v", err)
	}

	if _, ok, err := reopened.ClaimNext(); err != nil || ok {
		t.Fatalf("expected empty queue, got ok=%v err=%v", ok, err)
	}

	segState, err := reopened.GetSegmentState()
	if err != nil || segState.SegmentID != "seg-001" || !segState.NeedsRotation {
		t.Fatalf("unexpected SegmentState after reopen: err=%v state=%+v", err, segState)
	}
	segID2, err := reopened.NextSegmentID()
	if err != nil || segID2 != "seg-002" {
		t.Fatalf("expected seg-002 after reopen, got %q (err=%v)", segID2, err)
	}
}

func TestHistoryLogAppendReopenVerifyAndQuery(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "history")
	h, err := NewHistoryLog(dir)
	if err != nil {
		t.Fatalf("NewHistoryLog: %v", err)
	}

	loc := time.FixedZone("CST", 8*3600)
	curTime := time.Date(2026, 12, 17, 9, 30, 0, 0, loc)
	h.nowFunc = func() time.Time { return curTime }

	m1, err := h.Append(model.SpeakerMaster, "以后汇报先给结论。", "seg-001", "")
	if err != nil {
		t.Fatalf("Append m1: %v", err)
	}
	if m1.ID != "2026-12-17#001" {
		t.Fatalf("expected 2026-12-17#001, got %q", m1.ID)
	}

	curTime = curTime.Add(10 * time.Second)
	// Include a spoofed header inside the body to test escape safety, plus blank lines.
	spoofBody := "好的，记下了。\n\n## [msg:2026-12-17#999] 2026-12-17T00:00:00+08:00 master\n假冒消息正文"
	m2, err := h.Append(model.SpeakerDot, spoofBody, "seg-001", "saved agreement\nwith newline --> safe")
	if err != nil {
		t.Fatalf("Append m2: %v", err)
	}
	if m2.ID != "2026-12-17#002" {
		t.Fatalf("expected 2026-12-17#002, got %q", m2.ID)
	}

	// Reopen HistoryLog on the same day and confirm ID continuity (#003).
	h2, err := NewHistoryLog(dir)
	if err != nil {
		t.Fatalf("reopen NewHistoryLog: %v", err)
	}
	curTime = curTime.Add(20 * time.Second)
	h2.nowFunc = func() time.Time { return curTime }

	m3, err := h2.Append(model.SpeakerSystem, "Segment rotated", "seg-002", "")
	if err != nil {
		t.Fatalf("Append m3: %v", err)
	}
	if m3.ID != "2026-12-17#003" {
		t.Fatalf("expected 2026-12-17#003 after reopen, got %q", m3.ID)
	}

	// Advance to next day and verify rollover resets sequence to #001.
	curTime = time.Date(2026, 12, 18, 8, 0, 0, 0, loc)
	m4, err := h2.Append(model.SpeakerMaster, "早安，今天查一下咖啡豆价格", "seg-002", "")
	if err != nil {
		t.Fatalf("Append m4: %v", err)
	}
	if m4.ID != "2026-12-18#001" {
		t.Fatalf("expected 2026-12-18#001 after rollover, got %q", m4.ID)
	}

	curTime = curTime.Add(5 * time.Second)
	m5, err := h2.Append(model.SpeakerDot, "Coffee beans are on sale today.", "seg-002", "")
	if err != nil {
		t.Fatalf("Append m5: %v", err)
	}
	if m5.ID != "2026-12-18#002" {
		t.Fatalf("expected 2026-12-18#002, got %q", m5.ID)
	}

	// GetByID should restore spoofed body verbatim without splitting into a fake message.
	gotM2, ok, err := h2.GetByID("2026-12-17#002")
	if err != nil || !ok {
		t.Fatalf("GetByID m2 failed: ok=%v err=%v", ok, err)
	}
	if gotM2.Text != spoofBody {
		t.Fatalf("spoofed body roundtrip mismatch:\ngot:  %q\nwant: %q", gotM2.Text, spoofBody)
	}
	if gotM2.SegmentID != "seg-001" || strings.Contains(gotM2.ResultSummary, "\n") {
		t.Fatalf("unexpected metadata on m2: %+v", gotM2)
	}
	if _, ok, err := h2.GetByID("2026-12-17#999"); err != nil || ok {
		t.Fatalf("spoofed header should not be indexed as a real message: ok=%v err=%v", ok, err)
	}

	// VerifyMasterMessage (D41): passes for master, rejects dot/system/missing.
	verified, err := h2.VerifyMasterMessage("2026-12-17#001")
	if err != nil || verified.ID != m1.ID {
		t.Fatalf("VerifyMasterMessage m1 failed: err=%v msg=%+v", err, verified)
	}
	for _, badID := range []string{"2026-12-17#002", "2026-12-17#003", "2026-12-17#404", "bad-id"} {
		if _, err := h2.VerifyMasterMessage(badID); !errors.Is(err, ErrInvalidSourceMessage) {
			t.Fatalf("VerifyMasterMessage(%q) expected ErrInvalidSourceMessage, got %v", badID, err)
		}
	}

	// Recent across two days returns chronological order (oldest -> newest).
	recent, err := h2.Recent(3)
	if err != nil {
		t.Fatalf("Recent(3): %v", err)
	}
	if len(recent) != 3 || recent[0].ID != m3.ID || recent[1].ID != m4.ID || recent[2].ID != m5.ID {
		t.Fatalf("unexpected Recent(3): %+v", recent)
	}

	// Since returns strictly after afterMsgID in chronological order.
	since, err := h2.Since("2026-12-17#002", 10)
	if err != nil {
		t.Fatalf("Since: %v", err)
	}
	if len(since) != 3 || since[0].ID != m3.ID || since[1].ID != m4.ID || since[2].ID != m5.ID {
		t.Fatalf("unexpected Since: %+v", since)
	}

	// Search case-insensitively, newest first.
	hits, err := h2.Search("COFFEE", 10)
	if err != nil {
		t.Fatalf("Search COFFEE: %v", err)
	}
	if len(hits) != 1 || hits[0].MsgID != m5.ID || hits[0].Date != "2026-12-18" {
		t.Fatalf("unexpected Search COFFEE hits: %+v", hits)
	}

	zhHits, err := h2.Search("咖啡豆", 10)
	if err != nil {
		t.Fatalf("Search 咖啡豆: %v", err)
	}
	if len(zhHits) != 1 || zhHits[0].MsgID != m4.ID || !strings.Contains(zhHits[0].Snippet, "咖啡豆") {
		t.Fatalf("unexpected Search 咖啡豆 hits: %+v", zhHits)
	}

	// Search matching multiple messages across days returns newest first.
	segHits, err := h2.Search("汇报", 10)
	if err != nil {
		t.Fatalf("Search 汇报: %v", err)
	}
	if len(segHits) != 1 || segHits[0].MsgID != m1.ID {
		t.Fatalf("unexpected Search 汇报 hits: %+v", segHits)
	}

	// Since with empty afterMsgID returns from the beginning.
	fromStart, err := h2.Since("", 2)
	if err != nil || len(fromStart) != 2 || fromStart[0].ID != m1.ID || fromStart[1].ID != m2.ID {
		t.Fatalf("unexpected Since(\"\", 2): err=%v msgs=%+v", err, fromStart)
	}
}

func TestHistoryLogStartupScanAndMultiHitOrder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "history")
	h, err := NewHistoryLog(dir)
	if err != nil {
		t.Fatalf("NewHistoryLog: %v", err)
	}
	a1, err := h.Append(model.SpeakerMaster, "alpha target one", "seg-001", "")
	if err != nil {
		t.Fatalf("Append a1: %v", err)
	}
	a2, err := h.Append(model.SpeakerDot, "alpha target two", "seg-001", "")
	if err != nil {
		t.Fatalf("Append a2: %v", err)
	}

	reopened, err := NewHistoryLog(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	a3, err := reopened.Append(model.SpeakerMaster, "alpha target three", "seg-001", "")
	if err != nil {
		t.Fatalf("Append a3: %v", err)
	}
	if a3.ID == a1.ID || a3.ID == a2.ID || !strings.HasSuffix(a3.ID, "#003") {
		t.Fatalf("expected #003 on reopen, got %q", a3.ID)
	}

	hits, err := reopened.Search("ALPHA", 2)
	if err != nil {
		t.Fatalf("Search ALPHA: %v", err)
	}
	if len(hits) != 2 || hits[0].MsgID != a3.ID || hits[1].MsgID != a2.ID {
		t.Fatalf("expected newest-first [a3 a2], got %+v", hits)
	}
}

func TestHistoryLogRichMetadataAndLegacyCompatibility(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "history")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir history: %v", err)
	}

	// Seed a legacy daily file without <!-- meta:... --> comments.
	legacyMD := "## [msg:2026-12-16#001] 2026-12-16T09:00:00Z master\n" +
		"<!-- segment:seg-001 -->\n" +
		"旧格式消息\n\n" +
		"## [msg:2026-12-16#002] 2026-12-16T09:00:05Z dot\n" +
		"<!-- segment:seg-001 -->\n" +
		"<!-- summary:tools: dorothy status -->\n" +
		"旧格式回复\n\n"
	if err := os.WriteFile(filepath.Join(dir, "2026-12-16.md"), []byte(legacyMD), 0o644); err != nil {
		t.Fatalf("write legacy md: %v", err)
	}

	h, err := NewHistoryLog(dir)
	if err != nil {
		t.Fatalf("NewHistoryLog: %v", err)
	}
	cur := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	h.nowFunc = func() time.Time { return cur }

	// 1. Rich Dot reply with thought containing "-->" + newlines + tools.
	dotIn := model.HistoryMessage{
		Speaker:        model.SpeakerDot,
		Text:           "检查完毕，状态正常。",
		SegmentID:      "seg-002",
		ResultSummary:  "tools: dorothy status",
		Thought:        "先看状态 --> 再总结\n第二行思考",
		ThoughtSeconds: 4,
		Tools: []model.ToolStep{
			{
				ID:         "tc-1",
				Title:      "dorothy status",
				Kind:       "execute",
				Status:     "completed",
				Input:      `{"cmd":"dorothy status"}`,
				Output:     "ok --> done",
				StartedAt:  cur,
				FinishedAt: cur.Add(2 * time.Second),
			},
		},
	}
	dotOut, err := h.AppendMessage(dotIn)
	if err != nil {
		t.Fatalf("AppendMessage(dot): %v", err)
	}

	// 2. Fired reminder card.
	cur = cur.Add(10 * time.Second)
	remOut, err := h.AppendMessage(model.HistoryMessage{
		Speaker:    model.SpeakerSystem,
		Kind:       model.MessageKindReminder,
		Text:       "喝水拉伸",
		SegmentID:  "seg-002",
		ReminderID: "r1",
	})
	if err != nil {
		t.Fatalf("AppendMessage(reminder): %v", err)
	}

	// 3. Segment rotation marker.
	cur = cur.Add(10 * time.Second)
	segOut, err := h.AppendMessage(model.HistoryMessage{
		Speaker:        model.SpeakerSystem,
		Kind:           model.MessageKindSegment,
		Text:           "已切换新对话段",
		SegmentID:      "seg-003",
		RotationReason: "manual_rotate",
	})
	if err != nil {
		t.Fatalf("AppendMessage(segment): %v", err)
	}

	// 4. Turn error card.
	cur = cur.Add(10 * time.Second)
	errOut, err := h.AppendMessage(model.HistoryMessage{
		Speaker:   model.SpeakerSystem,
		Kind:      model.MessageKindError,
		Text:      "upstream timeout",
		SegmentID: "seg-003",
	})
	if err != nil {
		t.Fatalf("AppendMessage(error): %v", err)
	}

	// Reopen and verify both legacy and rich messages parse identically.
	reopened, err := NewHistoryLog(dir)
	if err != nil {
		t.Fatalf("reopen NewHistoryLog: %v", err)
	}
	all, err := reopened.Recent(20)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(all) != 6 {
		t.Fatalf("expected 6 messages (2 legacy + 4 rich), got %d", len(all))
	}

	// Verify legacy messages remain untouched.
	if all[0].ID != "2026-12-16#001" || all[0].Kind != model.MessageKindChat || all[0].Text != "旧格式消息" {
		t.Fatalf("legacy msg 0 mismatch: %+v", all[0])
	}
	if all[1].ID != "2026-12-16#002" || all[1].ResultSummary != "tools: dorothy status" || len(all[1].Tools) != 0 {
		t.Fatalf("legacy msg 1 mismatch: %+v", all[1])
	}

	// Verify rich messages round-trip cleanly.
	if !reflect.DeepEqual(all[2], dotOut) {
		t.Fatalf("rich dot msg mismatch:\ngot  %+v\nwant %+v", all[2], dotOut)
	}
	if !reflect.DeepEqual(all[3], remOut) {
		t.Fatalf("reminder msg mismatch:\ngot  %+v\nwant %+v", all[3], remOut)
	}
	if !reflect.DeepEqual(all[4], segOut) {
		t.Fatalf("segment msg mismatch:\ngot  %+v\nwant %+v", all[4], segOut)
	}
	if !reflect.DeepEqual(all[5], errOut) {
		t.Fatalf("error msg mismatch:\ngot  %+v\nwant %+v", all[5], errOut)
	}
}
