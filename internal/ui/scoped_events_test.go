package ui

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"dorothy/internal/model"
)

func TestScopedMemoryAndReminderEventsApplyWithoutHydrateAndRefreshSystemApps(t *testing.T) {
	acpFactory := &p215CountingACPFactory{}
	eng := newP215Engine(t, false, acpFactory)
	st := NewState(eng)
	fakeWV := NewFakeWebViewBackend()
	st.SetWebViewBackend(fakeWV)
	defer st.Shutdown()

	evCh, unsub := eng.Subscribe()
	defer unsub()

	for _, appID := range []string{SystemAppMemoryID, SystemAppScheduleID} {
		if _, err := st.OpenSystemApp(appID); err != nil {
			t.Fatalf("OpenSystemApp %s: %v", appID, err)
		}
	}
	instByApp := make(map[string]*FakeWebViewInstance)
	for _, inst := range fakeWV.Instances() {
		instByApp[inst.opts.AppID] = inst
	}

	for len(evCh) > 0 {
		<-evCh
	}

	// 1. Trigger EventMemoryChanged via cognition.add and verify scoped payload + UI update + no hydrate.
	rawCog, _ := json.Marshal(model.CognitionAddRequest{
		Text:   "scoped memory payload cognition",
		Reason: "verify UI applies ev.Memory without hydrate",
	})
	if _, err := eng.InvokeAction(context.Background(), model.CallerIdentity{
		Kind: model.CallerOwnerClient,
		ID:   "cli-external",
	}, model.ActionInvokeRequest{Action: model.ActionCognitionAdd, Params: rawCog}); err != nil {
		t.Fatalf("cognition.add: %v", err)
	}

	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	var gotMemEv model.Event
	for {
		select {
		case ev := <-evCh:
			needsHydrate := st.ApplyEvent(ev)
			if ev.Kind == model.EventMemoryChanged {
				if needsHydrate {
					t.Fatalf("scoped EventMemoryChanged must return needsHydrate=false")
				}
				gotMemEv = ev
				goto memDone
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for EventMemoryChanged")
		}
	}
memDone:
	if gotMemEv.Snapshot != nil || gotMemEv.Memory == nil {
		t.Fatalf("expected scoped EventMemoryChanged with Memory!=nil and Snapshot==nil, got Memory=%v Snapshot=%v", gotMemEv.Memory != nil, gotMemEv.Snapshot != nil)
	}
	if !strings.Contains(instByApp[SystemAppMemoryID].HTML(), "scoped memory payload cognition") {
		t.Fatalf("expected mounted Memory WebView to refresh with new cognition")
	}

	// 2. Trigger EventReminderChanged via reminder.add and verify scoped payload + UI update + no hydrate.
	fireAt := time.Now().Add(45 * time.Minute)
	rawRem, _ := json.Marshal(model.ReminderAddRequest{
		Text:   "scoped reminder payload item",
		FireAt: &fireAt,
	})
	if _, err := eng.InvokeAction(context.Background(), model.CallerIdentity{
		Kind: model.CallerOwnerClient,
		ID:   "cli-external",
	}, model.ActionInvokeRequest{Action: model.ActionReminderAdd, Params: rawRem}); err != nil {
		t.Fatalf("reminder.add: %v", err)
	}

	timer.Reset(2 * time.Second)
	var gotRemEv model.Event
	for {
		select {
		case ev := <-evCh:
			needsHydrate := st.ApplyEvent(ev)
			if ev.Kind == model.EventReminderChanged {
				if needsHydrate {
					t.Fatalf("scoped EventReminderChanged must return needsHydrate=false")
				}
				gotRemEv = ev
				goto remDone
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for EventReminderChanged")
		}
	}
remDone:
	if gotRemEv.Snapshot != nil || gotRemEv.Reminder == nil {
		t.Fatalf("expected scoped EventReminderChanged with Reminder!=nil and Snapshot==nil, got Reminder=%v Snapshot=%v", gotRemEv.Reminder != nil, gotRemEv.Snapshot != nil)
	}
	if !strings.Contains(instByApp[SystemAppScheduleID].HTML(), "scoped reminder payload item") {
		t.Fatalf("expected mounted Schedule WebView to refresh with new reminder")
	}
	if acpFactory.prompts.Load() != 0 {
		t.Fatalf("scoped event refreshes must trigger 0 model turns, got %d", acpFactory.prompts.Load())
	}
}

func TestApplyEventMemoryBackwardCompatAndFallback(t *testing.T) {
	eng := newP215Engine(t, false, nil)
	st := NewState(eng)
	defer st.Shutdown()

	// Legacy EventMemoryChanged with Snapshot (Memory == nil) still updates state without hydrate.
	legacyEv := model.Event{
		Kind: model.EventMemoryChanged,
		Snapshot: &model.StateSnapshot{
			Agreements: []model.Agreement{{ID: "a1", Text: "legacy agreement"}},
			Cognitions: []model.Cognition{{ID: "c1", Text: "legacy cognition"}},
			Dream:      model.DreamState{CognitionStoreVersion: 7},
			Segment:    model.SegmentState{SegmentID: "seg-legacy"},
		},
	}
	if needsHydrate := st.ApplyEvent(legacyEv); needsHydrate {
		t.Fatalf("legacy EventMemoryChanged with Snapshot should return needsHydrate=false")
	}
	st.mu.Lock()
	gotAg := len(st.agreements)
	gotCog := len(st.cognitions)
	gotSeg := st.segment.SegmentID
	st.mu.Unlock()
	if gotAg != 1 || gotCog != 1 || gotSeg != "seg-legacy" {
		t.Fatalf("legacy EventMemoryChanged did not apply fields: ag=%d cog=%d seg=%q", gotAg, gotCog, gotSeg)
	}

	// EventMemoryChanged with neither Memory nor Snapshot triggers hydrate fallback.
	if needsHydrate := st.ApplyEvent(model.Event{Kind: model.EventMemoryChanged}); !needsHydrate {
		t.Fatalf("empty EventMemoryChanged must return needsHydrate=true")
	}

	// EventReminderChanged with neither Snapshot nor Reminder triggers hydrate fallback.
	if needsHydrate := st.ApplyEvent(model.Event{Kind: model.EventReminderChanged}); !needsHydrate {
		t.Fatalf("empty EventReminderChanged must return needsHydrate=true")
	}
}

func TestUpsertReminderPreservesCreationIDOrdering(t *testing.T) {
	eng := newP215Engine(t, false, nil)
	st := NewState(eng)
	defer st.Shutdown()

	// Apply out-of-order reminder events (including multi-digit ID r10).
	for _, r := range []model.Reminder{
		{ID: "r10", Text: "tenth", Status: model.ReminderActive},
		{ID: "r2", Text: "second", Status: model.ReminderActive},
		{ID: "r1", Text: "first", Status: model.ReminderActive},
		{ID: "r2", Text: "second updated", Status: model.ReminderPaused},
		{ID: "r3", Text: "third", Status: model.ReminderActive},
	} {
		rCopy := r
		if needsHydrate := st.ApplyEvent(model.Event{
			Kind:     model.EventReminderChanged,
			Reminder: &rCopy,
		}); needsHydrate {
			t.Fatalf("scoped EventReminderChanged(%s) must return needsHydrate=false", r.ID)
		}
	}

	st.mu.Lock()
	rems := append([]model.Reminder(nil), st.reminders...)
	st.mu.Unlock()

	wantIDs := []string{"r1", "r2", "r3", "r10"}
	if len(rems) != len(wantIDs) {
		t.Fatalf("expected %d reminders, got %d: %+v", len(wantIDs), len(rems), rems)
	}
	for i, want := range wantIDs {
		if rems[i].ID != want {
			t.Fatalf("reminder[%d]: want ID %q, got %q (all=%+v)", i, want, rems[i].ID, rems)
		}
	}
	if rems[1].Text != "second updated" || rems[1].Status != model.ReminderPaused {
		t.Fatalf("expected r2 updated in place, got %+v", rems[1])
	}
}

func TestStaleReminderEventsDoNotOverwriteAndRequestHydrate(t *testing.T) {
	eng := newP215Engine(t, false, nil)
	st := NewState(eng)
	defer st.Shutdown()

	t1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Second)
	t3 := t2.Add(5 * time.Second)

	// Apply newer Paused state at t2.
	newerPaused := model.Reminder{
		ID:        "r1",
		Text:      "Standup",
		Status:    model.ReminderPaused,
		UpdatedAt: t2,
	}
	if needsHydrate := st.ApplyEvent(model.Event{
		Kind:     model.EventReminderChanged,
		Reminder: &newerPaused,
	}); needsHydrate {
		t.Fatalf("initial EventReminderChanged should not request hydrate")
	}

	// Apply stale Active EventReminderChanged at t1 < t2: must NOT overwrite and must request hydrate.
	staleActive := model.Reminder{
		ID:        "r1",
		Text:      "Standup",
		Status:    model.ReminderActive,
		UpdatedAt: t1,
	}
	if needsHydrate := st.ApplyEvent(model.Event{
		Kind:     model.EventReminderChanged,
		Reminder: &staleActive,
	}); !needsHydrate {
		t.Fatalf("stale EventReminderChanged must return needsHydrate=true")
	}
	st.mu.Lock()
	gotStatus := st.reminders[0].Status
	gotUpdatedAt := st.reminders[0].UpdatedAt
	st.mu.Unlock()
	if gotStatus != model.ReminderPaused || !gotUpdatedAt.Equal(t2) {
		t.Fatalf("stale EventReminderChanged overwrote newer state: status=%q updatedAt=%v", gotStatus, gotUpdatedAt)
	}

	// Apply stale Active EventReminderNotification at t1 < t2: must NOT overwrite,
	// must still set reminderBanner, and must request hydrate.
	if needsHydrate := st.ApplyEvent(model.Event{
		Kind:      model.EventReminderNotification,
		Timestamp: t2,
		Reminder:  &staleActive,
	}); !needsHydrate {
		t.Fatalf("stale EventReminderNotification must return needsHydrate=true")
	}
	st.mu.Lock()
	gotStatus = st.reminders[0].Status
	gotBanner := st.reminderBanner
	st.mu.Unlock()
	if gotStatus != model.ReminderPaused {
		t.Fatalf("stale EventReminderNotification overwrote newer status: got %q", gotStatus)
	}
	if gotBanner != "Standup" {
		t.Fatalf("expected reminderBanner %q, got %q", "Standup", gotBanner)
	}

	// Apply newer Active EventReminderChanged at t3 > t2: must update in place without hydrate.
	newerActive := model.Reminder{
		ID:        "r1",
		Text:      "Standup",
		Status:    model.ReminderActive,
		UpdatedAt: t3,
	}
	if needsHydrate := st.ApplyEvent(model.Event{
		Kind:     model.EventReminderChanged,
		Reminder: &newerActive,
	}); needsHydrate {
		t.Fatalf("newer EventReminderChanged must return needsHydrate=false")
	}
	st.mu.Lock()
	gotStatus = st.reminders[0].Status
	gotUpdatedAt = st.reminders[0].UpdatedAt
	st.mu.Unlock()
	if gotStatus != model.ReminderActive || !gotUpdatedAt.Equal(t3) {
		t.Fatalf("newer EventReminderChanged did not apply: status=%q updatedAt=%v", gotStatus, gotUpdatedAt)
	}
}

func TestCompareReminderIDStrictWeakOrdering(t *testing.T) {
	ids := []string{"r1", "r01", "r2", "r10", "r1_foo", "r2_bar", "custom-1", "a", ""}
	for _, a := range ids {
		if c := compareReminderID(a, a); c != 0 {
			t.Fatalf("irreflexivity failed: compareReminderID(%q, %q) = %d", a, a, c)
		}
		for _, b := range ids {
			ab := compareReminderID(a, b)
			ba := compareReminderID(b, a)
			if ab != -ba {
				t.Fatalf("antisymmetry failed: cmp(%q,%q)=%d, cmp(%q,%q)=%d", a, b, ab, b, a, ba)
			}
			for _, c := range ids {
				bc := compareReminderID(b, c)
				ac := compareReminderID(a, c)
				if ab < 0 && bc < 0 && !(ac < 0) {
					t.Fatalf("transitivity failed: %q < %q < %q but cmp(%q,%q)=%d", a, b, c, a, c, ac)
				}
			}
		}
	}
	// Specifically verify the mixed case: r2 < r10 < r1_foo.
	if !(compareReminderID("r2", "r10") < 0 && compareReminderID("r10", "r1_foo") < 0 && compareReminderID("r2", "r1_foo") < 0) {
		t.Fatalf("expected r2 < r10 < r1_foo")
	}
}
