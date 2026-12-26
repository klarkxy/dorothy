package core

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dorothy/internal/model"
)

func setupBenchmarkEngine(tb testing.TB) (*Engine, model.Reminder, model.ReminderTrigger) {
	tb.Helper()
	dataDir := tb.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false

	factory := newFakeACPFactory()
	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		DoroBinDir:        filepath.Join(dataDir, "bin"),
		NewACPClient:      factory.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: time.Hour,
	})
	if err != nil {
		tb.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		tb.Fatalf("Start: %v", err)
	}
	tb.Cleanup(func() {
		_ = eng.Close()
	})

	baseTime := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	bodyPad := strings.Repeat("discussion context payload ", 8)
	var firstMsgID string
	for i := 0; i < 120; i++ {
		speaker := model.SpeakerMaster
		if i%2 == 1 {
			speaker = model.SpeakerDot
		}
		msg, err := eng.history.Append(
			speaker,
			fmt.Sprintf("Message %04d: %s", i+1, bodyPad),
			"",
			"",
		)
		if err != nil {
			tb.Fatalf("history.Append: %v", err)
		}
		if i == 0 {
			firstMsgID = msg.ID
		}
	}

	for i := 0; i < 15; i++ {
		if _, err := eng.store.AddAgreement(
			fmt.Sprintf("Agreement %02d: keep responses concise and accurate", i+1),
			firstMsgID,
			"keep responses concise",
		); err != nil {
			tb.Fatalf("AddAgreement: %v", err)
		}
	}

	for i := 0; i < 20; i++ {
		if _, err := eng.store.AddCognition(
			fmt.Sprintf("Cognition %02d: user prefers structured technical summaries", i+1),
			"observed across conversations",
			"",
			false,
		); err != nil {
			tb.Fatalf("AddCognition: %v", err)
		}
	}

	var sampleRem model.Reminder
	for i := 0; i < 20; i++ {
		fireAt := baseTime.Add(time.Duration(i+1) * time.Hour)
		rem, err := eng.store.AddReminder(
			fmt.Sprintf("Reminder %02d: check deployment status and metrics", i+1),
			fireAt,
			"",
		)
		if err != nil {
			tb.Fatalf("AddReminder: %v", err)
		}
		if i == 0 {
			sampleRem = rem
		}
	}

	sampleTrig := model.ReminderTrigger{
		ID:          "rtrig-1",
		ReminderID:  sampleRem.ID,
		ScheduledAt: baseTime.Add(time.Hour),
		Status:      model.ReminderTriggerConfirmed,
	}
	return eng, sampleRem, sampleTrig
}

func BenchmarkEventSnapshotOverfetching(b *testing.B) {
	eng, sampleRem, sampleTrig := setupBenchmarkEngine(b)

	b.Run("EventMemoryChanged", func(b *testing.B) {
		ch, unsub := eng.Subscribe()
		defer unsub()

		var lastBytes int
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			eng.emitMemoryChanged()
			ev := <-ch
			raw, err := json.Marshal(ev)
			if err != nil {
				b.Fatalf("json.Marshal: %v", err)
			}
			lastBytes = len(raw)
		}
		b.ReportMetric(float64(lastBytes), "bytes/event")
	})

	b.Run("EventReminderChanged", func(b *testing.B) {
		ch, unsub := eng.Subscribe()
		defer unsub()

		var lastBytes int
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			eng.emitReminderChangedWithTrigger(&sampleRem, &sampleTrig)
			ev := <-ch
			raw, err := json.Marshal(ev)
			if err != nil {
				b.Fatalf("json.Marshal: %v", err)
			}
			lastBytes = len(raw)
		}
		b.ReportMetric(float64(lastBytes), "bytes/event")
	})
}

func TestScopedMemoryAndReminderEventsOmitSnapshotAndHistory(t *testing.T) {
	eng, sampleRem, sampleTrig := setupBenchmarkEngine(t)

	const historySentinel = "SENTINEL_HISTORY_MESSAGE_MUST_NOT_LEAK"
	if _, err := eng.history.Append(model.SpeakerMaster, historySentinel, "", ""); err != nil {
		t.Fatalf("history.Append sentinel: %v", err)
	}

	// Verify Engine.Snapshot() still returns a complete snapshot including history.
	fullSnap := eng.Snapshot()
	foundSentinel := false
	for _, m := range fullSnap.Messages {
		if strings.Contains(m.Text, historySentinel) {
			foundSentinel = true
			break
		}
	}
	if !foundSentinel {
		t.Fatalf("expected Engine.Snapshot() to include history sentinel message")
	}

	ch, unsub := eng.Subscribe()
	defer unsub()
	for len(ch) > 0 {
		<-ch
	}

	// 1. Memory mutation emits EventMemoryChanged with ev.Memory and nil ev.Snapshot.
	rawCog, err := json.Marshal(model.CognitionAddRequest{
		Text:   "scoped cognition regression check",
		Reason: "verify scoped EventMemoryChanged payload",
	})
	if err != nil {
		t.Fatalf("marshal cognition request: %v", err)
	}
	if _, err := eng.InvokeAction(context.Background(), model.CallerIdentity{
		Kind: model.CallerOwnerClient,
		ID:   "test-owner",
	}, model.ActionInvokeRequest{
		Action: model.ActionCognitionAdd,
		Params: rawCog,
	}); err != nil {
		t.Fatalf("cognition.add: %v", err)
	}

	memEv := waitForEvent(t, ch, 2*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMemoryChanged
	})
	if memEv.Snapshot != nil {
		t.Fatalf("EventMemoryChanged must not attach StateSnapshot, got non-nil Snapshot")
	}
	if memEv.Memory == nil {
		t.Fatalf("EventMemoryChanged must attach MemorySnapshot, got nil")
	}
	if len(memEv.Memory.Agreements) != 15 {
		t.Fatalf("expected 15 agreements in MemorySnapshot, got %d", len(memEv.Memory.Agreements))
	}
	if len(memEv.Memory.Cognitions) != 21 {
		t.Fatalf("expected 21 cognitions in MemorySnapshot, got %d", len(memEv.Memory.Cognitions))
	}
	if memEv.Memory.Segment.SegmentID == "" {
		t.Fatalf("expected Segment.SegmentID populated in MemorySnapshot")
	}
	memJSON, err := json.Marshal(memEv)
	if err != nil {
		t.Fatalf("marshal EventMemoryChanged: %v", err)
	}
	if strings.Contains(string(memJSON), `"snapshot"`) {
		t.Fatalf("EventMemoryChanged JSON must not contain snapshot field: %s", string(memJSON))
	}
	if strings.Contains(string(memJSON), historySentinel) {
		t.Fatalf("EventMemoryChanged JSON must not contain history messages")
	}

	// 2. Reminder mutation emits EventReminderChanged with ev.Reminder and nil ev.Snapshot.
	fireAt := time.Now().Add(30 * time.Minute).UTC()
	rawRem, err := json.Marshal(model.ReminderAddRequest{
		Text:   "scoped reminder regression check",
		FireAt: &fireAt,
	})
	if err != nil {
		t.Fatalf("marshal reminder request: %v", err)
	}
	if _, err := eng.InvokeAction(context.Background(), model.CallerIdentity{
		Kind: model.CallerOwnerClient,
		ID:   "test-owner",
	}, model.ActionInvokeRequest{
		Action: model.ActionReminderAdd,
		Params: rawRem,
	}); err != nil {
		t.Fatalf("reminder.add: %v", err)
	}

	remEv := waitForEvent(t, ch, 2*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventReminderChanged
	})
	if remEv.Snapshot != nil {
		t.Fatalf("EventReminderChanged must not attach StateSnapshot, got non-nil Snapshot")
	}
	if remEv.Memory != nil {
		t.Fatalf("EventReminderChanged must not attach MemorySnapshot, got non-nil Memory")
	}
	if remEv.Reminder == nil || remEv.Reminder.Text != "scoped reminder regression check" {
		t.Fatalf("expected Reminder in EventReminderChanged, got %+v", remEv.Reminder)
	}
	remJSON, err := json.Marshal(remEv)
	if err != nil {
		t.Fatalf("marshal EventReminderChanged: %v", err)
	}
	if strings.Contains(string(remJSON), `"snapshot"`) {
		t.Fatalf("EventReminderChanged JSON must not contain snapshot field: %s", string(remJSON))
	}
	if strings.Contains(string(remJSON), historySentinel) {
		t.Fatalf("EventReminderChanged JSON must not contain history messages")
	}

	// 3. Triggered reminder event carries both Reminder and Trigger with nil Snapshot.
	eng.emitReminderChangedWithTrigger(&sampleRem, &sampleTrig)
	trigEv := waitForEvent(t, ch, 2*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventReminderChanged && ev.Trigger != nil
	})
	if trigEv.Snapshot != nil {
		t.Fatalf("triggered EventReminderChanged must not attach StateSnapshot")
	}
	if trigEv.Reminder == nil || trigEv.Reminder.ID != sampleRem.ID {
		t.Fatalf("expected Reminder ID %q, got %+v", sampleRem.ID, trigEv.Reminder)
	}
	if trigEv.Trigger == nil || trigEv.Trigger.ID != sampleTrig.ID {
		t.Fatalf("expected Trigger ID %q, got %+v", sampleTrig.ID, trigEv.Trigger)
	}
}

func TestEmitMemoryAndReminderFallBackToHydrateOnStoreReadError(t *testing.T) {
	eng, sampleRem, sampleTrig := setupBenchmarkEngine(t)

	ch, unsub := eng.Subscribe()
	defer unsub()
	for len(ch) > 0 {
		<-ch
	}

	// Close the underlying store to force read errors without closing the event bus.
	if err := eng.store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	eng.emitMemoryChanged()
	memEv := waitForEvent(t, ch, 2*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventMemoryChanged
	})
	if memEv.Memory != nil || memEv.Snapshot != nil {
		t.Fatalf("EventMemoryChanged on store read error must omit Memory and Snapshot to trigger hydrate, got Memory=%+v Snapshot=%+v", memEv.Memory, memEv.Snapshot)
	}

	eng.emitReminderChangedWithTrigger(&sampleRem, &sampleTrig)
	remEv := waitForEvent(t, ch, 2*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventReminderChanged
	})
	if remEv.Reminder != nil || remEv.Snapshot != nil {
		t.Fatalf("EventReminderChanged on store read error must omit Reminder and Snapshot to trigger hydrate, got Reminder=%+v Snapshot=%+v", remEv.Reminder, remEv.Snapshot)
	}
}

func TestEmitReminderChangedRefreshesStaleCopyAndResumePersistsUpdatedAt(t *testing.T) {
	eng, sampleRem, sampleTrig := setupBenchmarkEngine(t)

	ch, unsub := eng.Subscribe()
	defer unsub()
	for len(ch) > 0 {
		<-ch
	}

	// Capture stale Active copy before pausing.
	staleActive := sampleRem

	// Pause the reminder through the action path.
	pauseResp, err := eng.InvokeAction(context.Background(), model.CallerIdentity{
		Kind: model.CallerOwnerClient,
		ID:   "client-a",
	}, model.ActionInvokeRequest{
		Action:   model.ActionReminderPause,
		TargetID: sampleRem.ID,
	})
	if err != nil {
		t.Fatalf("reminder.pause: %v", err)
	}
	pausedRem, ok := pauseResp.Data.(model.Reminder)
	if !ok || pausedRem.Status != model.ReminderPaused {
		t.Fatalf("expected paused reminder in response, got %#v", pauseResp.Data)
	}
	_ = waitForEvent(t, ch, 2*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventReminderChanged
	})

	// Simulating a concurrent scheduler goroutine emitting with its stale Active copy:
	// emitReminderChangedWithTrigger must re-read the latest committed Paused state.
	eng.emitReminderChangedWithTrigger(&staleActive, &sampleTrig)
	staleEmitEv := waitForEvent(t, ch, 2*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventReminderChanged && ev.Trigger != nil
	})
	if staleEmitEv.Reminder == nil {
		t.Fatalf("expected non-nil Reminder in EventReminderChanged")
	}
	if staleEmitEv.Reminder.Status != model.ReminderPaused {
		t.Fatalf("expected latest committed status %q, got %q", model.ReminderPaused, staleEmitEv.Reminder.Status)
	}
	if !staleEmitEv.Reminder.UpdatedAt.Equal(pausedRem.UpdatedAt) {
		t.Fatalf("expected UpdatedAt %v, got %v", pausedRem.UpdatedAt, staleEmitEv.Reminder.UpdatedAt)
	}

	// Resume the reminder and verify both response and emitted event carry the newly persisted UpdatedAt.
	time.Sleep(2 * time.Millisecond)
	resumeResp, err := eng.InvokeAction(context.Background(), model.CallerIdentity{
		Kind: model.CallerOwnerClient,
		ID:   "client-b",
	}, model.ActionInvokeRequest{
		Action:   model.ActionReminderResume,
		TargetID: sampleRem.ID,
	})
	if err != nil {
		t.Fatalf("reminder.resume: %v", err)
	}
	resumedRem, ok := resumeResp.Data.(model.Reminder)
	if !ok || resumedRem.Status != model.ReminderActive {
		t.Fatalf("expected active reminder in resume response, got %#v", resumeResp.Data)
	}
	if !resumedRem.UpdatedAt.After(pausedRem.UpdatedAt) {
		t.Fatalf("expected resumeReminder UpdatedAt (%v) to be after paused UpdatedAt (%v)", resumedRem.UpdatedAt, pausedRem.UpdatedAt)
	}

	resumeEv := waitForEvent(t, ch, 2*time.Second, func(ev model.Event) bool {
		return ev.Kind == model.EventReminderChanged
	})
	if resumeEv.Reminder == nil || resumeEv.Reminder.Status != model.ReminderActive {
		t.Fatalf("expected active reminder in resume event, got %+v", resumeEv.Reminder)
	}
	if !resumeEv.Reminder.UpdatedAt.Equal(resumedRem.UpdatedAt) {
		t.Fatalf("expected resume event UpdatedAt %v, got %v", resumedRem.UpdatedAt, resumeEv.Reminder.UpdatedAt)
	}
}
