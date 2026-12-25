package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"dorothy/internal/model"
)

func TestHistoryLogTriggerIndexLazyHydrationAndWhitespace(t *testing.T) {
	dir := t.TempDir()
	cur := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)

	h, err := NewHistoryLogWithNow(dir, func() time.Time { return cur })
	if err != nil {
		t.Fatalf("NewHistoryLogWithNow: %v", err)
	}
	if h.triggerIndexLoaded {
		t.Fatal("expected triggerIndexLoaded=false on startup")
	}

	if _, err := h.AppendMessage(model.HistoryMessage{
		Speaker:   model.SpeakerSystem,
		Kind:      model.MessageKindReminder,
		Text:      "first reminder",
		TriggerID: "trig-1",
	}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	if h.triggerIndexLoaded {
		t.Fatal("expected AppendMessage not to force trigger index hydration")
	}

	// Empty or whitespace-only lookups must not hydrate the index.
	for _, input := range []string{"", "   ", "\t\n "} {
		msg, found, err := h.FindByTriggerID(input)
		if err != nil || found || msg.ID != "" {
			t.Fatalf("FindByTriggerID(%q) = (%+v, %v, %v), want empty miss", input, msg, found, err)
		}
		if h.triggerIndexLoaded {
			t.Fatalf("FindByTriggerID(%q) unexpectedly hydrated trigger index", input)
		}
	}

	// First real lookup hydrates the index.
	got, found, err := h.FindByTriggerID("  trig-1  ")
	if err != nil || !found || got.TriggerID != "trig-1" {
		t.Fatalf("FindByTriggerID(trig-1) = (%+v, %v, %v), want found", got, found, err)
	}
	if !h.triggerIndexLoaded {
		t.Fatal("expected triggerIndexLoaded=true after first non-empty FindByTriggerID")
	}
}

func TestHistoryLogTriggerIndexColdStartMultiDayAndEdgeCases(t *testing.T) {
	dir := t.TempDir()
	cur := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	h, err := NewHistoryLogWithNow(dir, func() time.Time { return cur })
	if err != nil {
		t.Fatalf("NewHistoryLogWithNow: %v", err)
	}

	// Day 1: normal message whose body mimics a meta comment (must NOT be indexed) + long body (>64KB).
	if _, err := h.AppendMessage(model.HistoryMessage{
		Speaker: model.SpeakerMaster,
		Text:    "first body line\n<!-- meta:{\"trigger_id\":\"fake-in-body\"} -->\n" + strings.Repeat("x", 80*1024),
	}); err != nil {
		t.Fatalf("AppendMessage body edge case: %v", err)
	}
	m1, err := h.AppendMessage(model.HistoryMessage{
		Speaker:   model.SpeakerSystem,
		Kind:      model.MessageKindReminder,
		SegmentID: "seg-1",
		Text:      "day 1 reminder",
		TriggerID: "trig-day1",
	})
	if err != nil {
		t.Fatalf("AppendMessage m1: %v", err)
	}

	// Day 2: message with a very large meta line (>64KB) containing trigger_id.
	cur = time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	m2, err := h.AppendMessage(model.HistoryMessage{
		Speaker:   model.SpeakerSystem,
		Kind:      model.MessageKindReminder,
		Thought:   strings.Repeat("t", 80*1024),
		Text:      "day 2 large meta reminder",
		TriggerID: "trig-large-meta",
	})
	if err != nil {
		t.Fatalf("AppendMessage m2: %v", err)
	}

	// Day 3: non-trigger message with meta (no trigger_id).
	cur = time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	if _, err := h.AppendMessage(model.HistoryMessage{
		Speaker: model.SpeakerDot,
		Thought: "some thought without trigger",
		Text:    "plain dot reply",
	}); err != nil {
		t.Fatalf("AppendMessage plain dot: %v", err)
	}

	// Cold reopen.
	reopened, err := NewHistoryLogWithNow(dir, func() time.Time { return cur })
	if err != nil {
		t.Fatalf("reopen NewHistoryLogWithNow: %v", err)
	}
	if reopened.triggerIndexLoaded {
		t.Fatal("expected cold reopened HistoryLog to start unloaded")
	}

	// Fake trigger_id inside message body must not match.
	if msg, found, err := reopened.FindByTriggerID("fake-in-body"); err != nil || found {
		t.Fatalf("expected body meta comment to be ignored, got (%+v, %v, %v)", msg, found, err)
	}

	got1, found, err := reopened.FindByTriggerID("trig-day1")
	if err != nil || !found || got1.ID != m1.ID || got1.Text != m1.Text {
		t.Fatalf("FindByTriggerID(trig-day1) = (%+v, %v, %v), want %s", got1, found, err, m1.ID)
	}

	got2, found, err := reopened.FindByTriggerID("trig-large-meta")
	if err != nil || !found || got2.ID != m2.ID || got2.Text != m2.Text {
		t.Fatalf("FindByTriggerID(trig-large-meta) = (%+v, %v, %v), want %s", got2, found, err, m2.ID)
	}
}

func TestHistoryLogTriggerIndexDuplicateNewestFirstAndMidnightRollover(t *testing.T) {
	dir := t.TempDir()
	cur := time.Date(2026, 12, 18, 23, 58, 0, 0, time.UTC)

	h, err := NewHistoryLogWithNow(dir, func() time.Time { return cur })
	if err != nil {
		t.Fatalf("NewHistoryLogWithNow: %v", err)
	}

	// Two messages with same trigger ID on Day 1.
	if _, err := h.AppendMessage(model.HistoryMessage{
		Speaker:   model.SpeakerSystem,
		Text:      "dup-same-day-old",
		TriggerID: "dup-same-day",
	}); err != nil {
		t.Fatalf("AppendMessage dup-same-day-old: %v", err)
	}
	sameDayNew, err := h.AppendMessage(model.HistoryMessage{
		Speaker:   model.SpeakerSystem,
		Text:      "dup-same-day-new",
		TriggerID: "dup-same-day",
	})
	if err != nil {
		t.Fatalf("AppendMessage dup-same-day-new: %v", err)
	}

	// Cross-day duplicate: Day 1 entry, then Day 2 entry after midnight rollover.
	if _, err := h.AppendMessage(model.HistoryMessage{
		Speaker:   model.SpeakerSystem,
		Text:      "dup-cross-day-old",
		TriggerID: "dup-cross-day",
	}); err != nil {
		t.Fatalf("AppendMessage dup-cross-day-old: %v", err)
	}

	cur = time.Date(2026, 12, 19, 0, 2, 0, 0, time.UTC)
	crossDayNew, err := h.AppendMessage(model.HistoryMessage{
		Speaker:   model.SpeakerSystem,
		Text:      "dup-cross-day-new",
		TriggerID: "dup-cross-day",
	})
	if err != nil {
		t.Fatalf("AppendMessage dup-cross-day-new: %v", err)
	}

	// Cold reopen verifies hydration picks newest-first for both same-day and cross-day duplicates.
	h2, err := NewHistoryLogWithNow(dir, func() time.Time { return cur })
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}

	gotSame, found, err := h2.FindByTriggerID("dup-same-day")
	if err != nil || !found || gotSame.ID != sameDayNew.ID || gotSame.Text != "dup-same-day-new" {
		t.Fatalf("same-day duplicate: got (%+v, %v, %v), want %s", gotSame, found, err, sameDayNew.ID)
	}

	gotCross, found, err := h2.FindByTriggerID("dup-cross-day")
	if err != nil || !found || gotCross.ID != crossDayNew.ID || gotCross.Text != "dup-cross-day-new" {
		t.Fatalf("cross-day duplicate: got (%+v, %v, %v), want %s", gotCross, found, err, crossDayNew.ID)
	}

	// Now index is warm; roll over midnight again and append both a new trigger and an overwrite.
	cur = time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	day3New, err := h2.AppendMessage(model.HistoryMessage{
		Speaker:   model.SpeakerSystem,
		Text:      "day3-brand-new",
		TriggerID: "trig-day3",
	})
	if err != nil {
		t.Fatalf("AppendMessage day3New: %v", err)
	}
	day3Overwrite, err := h2.AppendMessage(model.HistoryMessage{
		Speaker:   model.SpeakerSystem,
		Text:      "dup-cross-day-day3",
		TriggerID: "dup-cross-day",
	})
	if err != nil {
		t.Fatalf("AppendMessage day3Overwrite: %v", err)
	}

	gotDay3, found, err := h2.FindByTriggerID("trig-day3")
	if err != nil || !found || gotDay3.ID != day3New.ID {
		t.Fatalf("FindByTriggerID(trig-day3) = (%+v, %v, %v), want %s", gotDay3, found, err, day3New.ID)
	}
	gotOverwritten, found, err := h2.FindByTriggerID("dup-cross-day")
	if err != nil || !found || gotOverwritten.ID != day3Overwrite.ID || gotOverwritten.Text != "dup-cross-day-day3" {
		t.Fatalf("FindByTriggerID(dup-cross-day) after warm append = (%+v, %v, %v), want %s", gotOverwritten, found, err, day3Overwrite.ID)
	}
}

func TestHistoryLogTriggerIndexWarmMissZeroDiskAndSingleDayHit(t *testing.T) {
	dir := t.TempDir()
	cur := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	h, err := NewHistoryLogWithNow(dir, func() time.Time { return cur })
	if err != nil {
		t.Fatalf("NewHistoryLogWithNow: %v", err)
	}

	for d := 0; d < 3; d++ {
		cur = time.Date(2026, 12, 10+d, 8, 0, 0, 0, time.UTC)
		if _, err := h.AppendMessage(model.HistoryMessage{
			Speaker:   model.SpeakerSystem,
			Text:      fmt.Sprintf("reminder day %d", d),
			TriggerID: fmt.Sprintf("trig-day-%d", d),
		}); err != nil {
			t.Fatalf("AppendMessage day %d: %v", d, err)
		}
	}

	// Reopen and warm the index once.
	reopened, err := NewHistoryLogWithNow(dir, func() time.Time { return cur })
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if _, found, err := reopened.FindByTriggerID("unseen-warmup"); err != nil || found {
		t.Fatalf("warmup FindByTriggerID: found=%v err=%v", found, err)
	}

	// Corrupt day 0 and day 2 files with invalid timestamps so any attempt to read them fails.
	corruptContent := "## [msg:2026-12-10#001] NOT-A-TIMESTAMP system\ncorrupted\n\n"
	if err := os.WriteFile(filepath.Join(dir, "2026-12-10.md"), []byte(corruptContent), 0o644); err != nil {
		t.Fatalf("corrupt day 0: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "2026-12-12.md"), []byte(corruptContent), 0o644); err != nil {
		t.Fatalf("corrupt day 2: %v", err)
	}

	// Warm hit for day 1 must read ONLY 2026-12-11.md and succeed without touching corrupted day 0/2 files.
	got, found, err := reopened.FindByTriggerID("trig-day-1")
	if err != nil || !found || got.Text != "reminder day 1" {
		t.Fatalf("warm single-day hit failed: got=(%+v, %v, %v)", got, found, err)
	}

	// Warm hit for corrupted day 0 must propagate the read/parse error.
	if _, _, err := reopened.FindByTriggerID("trig-day-0"); err == nil {
		t.Fatal("expected error when reading corrupted owning day file")
	}

	// Remove the entire history directory: warm misses must NOT touch disk at all.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	if msg, found, err := reopened.FindByTriggerID("unseen-after-delete"); err != nil || found || msg.ID != "" {
		t.Fatalf("warm miss touched disk or failed: got=(%+v, %v, %v)", msg, found, err)
	}

	// Regression check: warm miss must perform 0 heap allocations.
	allocs := testing.AllocsPerRun(100, func() {
		_, found, err := reopened.FindByTriggerID("unseen-alloc-check")
		if err != nil || found {
			t.Fatalf("unexpected warm miss result: found=%v err=%v", found, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op on warm FindByTriggerID miss, got %.1f", allocs)
	}
}

func TestHistoryLogTriggerIndexHydrationErrorPropagation(t *testing.T) {
	dir := t.TempDir()
	h, err := NewHistoryLogWithNow(dir, func() time.Time {
		return time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	})
	if err != nil {
		t.Fatalf("NewHistoryLogWithNow: %v", err)
	}

	// Remove history dir before hydration so os.ReadDir fails.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}

	if _, _, err := h.FindByTriggerID("any-trigger"); err == nil {
		t.Fatal("expected hydration error when history directory is missing")
	}
	if h.triggerIndexLoaded {
		t.Fatal("expected triggerIndexLoaded to remain false after hydration error")
	}
}

func TestHistoryLogTriggerIndexConcurrentAppendAndFind(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	var clockMu sync.Mutex
	cur := base
	h, err := NewHistoryLogWithNow(dir, func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	})
	if err != nil {
		t.Fatalf("NewHistoryLogWithNow: %v", err)
	}

	// Seed a few existing triggers on disk before cold reopen.
	for i := 0; i < 5; i++ {
		if _, err := h.AppendMessage(model.HistoryMessage{
			Speaker:   model.SpeakerSystem,
			Text:      fmt.Sprintf("seed-%d", i),
			TriggerID: fmt.Sprintf("seed-trig-%d", i),
		}); err != nil {
			t.Fatalf("seed append %d: %v", i, err)
		}
	}

	reopened, err := NewHistoryLogWithNow(dir, func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}

	const writers = 4
	const perWriter = 25
	const readers = 4

	var wg sync.WaitGroup
	errCh := make(chan error, writers*perWriter+readers*50)

	// Writers append messages across days concurrently.
	for w := 0; w < writers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				if i%10 == 0 {
					clockMu.Lock()
					cur = cur.Add(24 * time.Hour)
					clockMu.Unlock()
				}
				trigID := fmt.Sprintf("w%d-trig-%d", w, i)
				appended, err := reopened.AppendMessage(model.HistoryMessage{
					Speaker:   model.SpeakerSystem,
					Text:      fmt.Sprintf("msg %s", trigID),
					TriggerID: trigID,
				})
				if err != nil {
					errCh <- fmt.Errorf("append %s: %w", trigID, err)
					return
				}
				got, found, err := reopened.FindByTriggerID(trigID)
				if err != nil || !found || got.ID != appended.ID {
					errCh <- fmt.Errorf("find %s immediately after append: got=(%s,%v,%v) want=%s", trigID, got.ID, found, err, appended.ID)
					return
				}
			}
		}()
	}

	// Readers query both seeded hits and misses concurrently while hydration & appends race.
	for r := 0; r < readers; r++ {
		r := r
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if i%2 == 0 {
					seedID := fmt.Sprintf("seed-trig-%d", i%5)
					got, found, err := reopened.FindByTriggerID(seedID)
					if err != nil || !found || got.TriggerID != seedID {
						errCh <- fmt.Errorf("reader %d seed %s: got=(%s,%v,%v)", r, seedID, got.TriggerID, found, err)
						return
					}
				} else {
					missID := fmt.Sprintf("missing-%d-%d", r, i)
					_, found, err := reopened.FindByTriggerID(missID)
					if err != nil || found {
						errCh <- fmt.Errorf("reader %d miss %s: found=%v err=%v", r, missID, found, err)
						return
					}
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestHistoryLogTriggerIndexUnreadableOldFileDoesNotBlockNewerLookup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX chmod 0000 does not make files unreadable on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses 0000 file permissions")
	}

	dir := t.TempDir()
	cur := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	h, err := NewHistoryLogWithNow(dir, func() time.Time { return cur })
	if err != nil {
		t.Fatalf("NewHistoryLogWithNow: %v", err)
	}

	if _, err := h.AppendMessage(model.HistoryMessage{
		Speaker:   model.SpeakerSystem,
		Text:      "old day message",
		TriggerID: "trig-old",
	}); err != nil {
		t.Fatalf("AppendMessage old: %v", err)
	}

	cur = time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	newMsg, err := h.AppendMessage(model.HistoryMessage{
		Speaker:   model.SpeakerSystem,
		Text:      "new day reminder",
		TriggerID: "trig-new",
	})
	if err != nil {
		t.Fatalf("AppendMessage new: %v", err)
	}

	oldPath := filepath.Join(dir, "2026-12-15.md")
	if err := os.Chmod(oldPath, 0o000); err != nil {
		t.Fatalf("Chmod 0000: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(oldPath, 0o644)
	})
	if probe, openErr := os.Open(oldPath); openErr == nil {
		_ = probe.Close()
		t.Skip("filesystem/environment allows reading mode 0000 files")
	}

	reopened, err := NewHistoryLogWithNow(dir, func() time.Time { return cur })
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}

	// Querying a trigger in the newer readable file must succeed via newest-first fallback.
	gotNew, found, err := reopened.FindByTriggerID("trig-new")
	if err != nil || !found || gotNew.ID != newMsg.ID {
		t.Fatalf("FindByTriggerID(trig-new) = (%+v, %v, %v), want %s", gotNew, found, err, newMsg.ID)
	}
	if reopened.triggerIndexLoaded {
		t.Fatal("expected triggerIndexLoaded=false while old file is unreadable")
	}

	// Querying a trigger that requires reading past the unreadable file must still return an error.
	if _, _, err := reopened.FindByTriggerID("trig-missing"); err == nil {
		t.Fatal("expected error when lookup reaches unreadable old file")
	}

	// Restoring permissions allows subsequent lookups to hydrate cleanly.
	if err := os.Chmod(oldPath, 0o644); err != nil {
		t.Fatalf("Chmod 0644: %v", err)
	}
	gotOld, found, err := reopened.FindByTriggerID("trig-old")
	if err != nil || !found || gotOld.Text != "old day message" {
		t.Fatalf("FindByTriggerID(trig-old) after chmod restore = (%+v, %v, %v)", gotOld, found, err)
	}
	if !reopened.triggerIndexLoaded {
		t.Fatal("expected triggerIndexLoaded=true after old file becomes readable")
	}
}

func TestHistoryLogTriggerIndexClockRollbackWarmAppend(t *testing.T) {
	dir := t.TempDir()
	cur := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

	h, err := NewHistoryLogWithNow(dir, func() time.Time { return cur })
	if err != nil {
		t.Fatalf("NewHistoryLogWithNow: %v", err)
	}

	newerMsg, err := h.AppendMessage(model.HistoryMessage{
		Speaker:   model.SpeakerSystem,
		Text:      "day 19 entry",
		TriggerID: "dup-rollback",
	})
	if err != nil {
		t.Fatalf("AppendMessage day 19: %v", err)
	}

	// Warm the index.
	if _, found, err := h.FindByTriggerID("warmup"); err != nil || found {
		t.Fatalf("warmup FindByTriggerID: found=%v err=%v", found, err)
	}

	// Roll back the clock to an earlier date and append the same trigger ID.
	h.SetNowFunc(func() time.Time {
		return time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	})
	if _, err := h.AppendMessage(model.HistoryMessage{
		Speaker:   model.SpeakerSystem,
		Text:      "day 18 rollback entry",
		TriggerID: "dup-rollback",
	}); err != nil {
		t.Fatalf("AppendMessage day 18: %v", err)
	}

	// Warm instance must preserve newer-date precedence, matching cold reopen.
	gotWarm, found, err := h.FindByTriggerID("dup-rollback")
	if err != nil || !found || gotWarm.ID != newerMsg.ID {
		t.Fatalf("warm FindByTriggerID(dup-rollback) = (%+v, %v, %v), want %s", gotWarm, found, err, newerMsg.ID)
	}

	reopened, err := NewHistoryLogWithNow(dir, func() time.Time { return cur })
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	gotCold, found, err := reopened.FindByTriggerID("dup-rollback")
	if err != nil || !found || gotCold.ID != newerMsg.ID {
		t.Fatalf("cold FindByTriggerID(dup-rollback) = (%+v, %v, %v), want %s", gotCold, found, err, newerMsg.ID)
	}
}

func TestHistoryLogTriggerIndexMismatchedMsgIDDateAndOwningFile(t *testing.T) {
	dir := t.TempDir()
	overflowID := "2026-12-19#999999999999999999999999999999"
	if _, _, ok := parseMsgID(overflowID); ok {
		t.Fatalf("expected parseMsgID(%q) to fail on int overflow", overflowID)
	}

	day18 := "## [msg:2026-12-18#001] 2026-12-18T09:00:00Z system\n" +
		"<!-- meta:{\"trigger_id\":\"dup-mismatch\"} -->\n" +
		"old file message\n\n"
	day19 := "## [msg:2026-12-18#999] 2026-12-19T09:00:00Z system\n" +
		"<!-- meta:{\"trigger_id\":\"dup-mismatch\"} -->\n" +
		"newer file mismatched id\n\n" +
		"## [msg:2026-12-17#777] 2026-12-19T09:05:00Z system\n" +
		"<!-- meta:{\"trigger_id\":\"only-in-day19\"} -->\n" +
		"missing date file id\n\n" +
		fmt.Sprintf("## [msg:%s] 2026-12-19T09:10:00Z system\n", overflowID) +
		"<!-- meta:{\"trigger_id\":\"overflow-seq\"} -->\n" +
		"overflow sequence message\n\n"

	if err := os.WriteFile(filepath.Join(dir, "2026-12-18.md"), []byte(day18), 0o644); err != nil {
		t.Fatalf("write day18: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "2026-12-19.md"), []byte(day19), 0o644); err != nil {
		t.Fatalf("write day19: %v", err)
	}

	h, err := NewHistoryLogWithNow(dir, func() time.Time {
		return time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	})
	if err != nil {
		t.Fatalf("NewHistoryLogWithNow: %v", err)
	}

	gotDup, found, err := h.FindByTriggerID("dup-mismatch")
	if err != nil || !found || gotDup.ID != "2026-12-18#999" || gotDup.Text != "newer file mismatched id" {
		t.Fatalf("FindByTriggerID(dup-mismatch) = (%+v, %v, %v), want 2026-12-18#999", gotDup, found, err)
	}

	gotOnly, found, err := h.FindByTriggerID("only-in-day19")
	if err != nil || !found || gotOnly.ID != "2026-12-17#777" || gotOnly.Text != "missing date file id" {
		t.Fatalf("FindByTriggerID(only-in-day19) = (%+v, %v, %v), want 2026-12-17#777", gotOnly, found, err)
	}

	gotOverflow, found, err := h.FindByTriggerID("overflow-seq")
	if err != nil || !found || gotOverflow.ID != overflowID || gotOverflow.Text != "overflow sequence message" {
		t.Fatalf("FindByTriggerID(overflow-seq) = (%+v, %v, %v), want %s", gotOverflow, found, err, overflowID)
	}
}

func TestHistoryLogTriggerIndexScannerParsingEdgeCases(t *testing.T) {
	dir := t.TempDir()

	// 1. Standalone \r line endings (including >32 KiB file with only \r delimiters).
	crContent := "## [msg:2026-12-11#001] 2026-12-11T09:00:00Z system\r" +
		"<!-- meta:{\"trigger_id\":\"trig-cr\"} -->\r" +
		strings.Repeat("a", 40*1024) + "\r\r" +
		"## [msg:2026-12-11#002] 2026-12-11T09:01:00Z system\r" +
		"<!-- meta:{\"trigger_id\":\"trig-cr-after-long\"} -->\r" +
		"tail\r"
	if err := os.WriteFile(filepath.Join(dir, "2026-12-11.md"), []byte(crContent), 0o644); err != nil {
		t.Fatalf("write cr file: %v", err)
	}

	// 2. >32 KiB header line (valid msgHeaderRegex with zero-padded sequence > 32 KiB).
	longSeq := strings.Repeat("0", 35*1024) + "1"
	longHeaderID := "2026-12-12#" + longSeq
	longHeaderContent := fmt.Sprintf(
		"## [msg:%s] 2026-12-12T09:00:00Z system\n<!-- meta:{\"trigger_id\":\"trig-long-header\"} -->\nbody\n\n",
		longHeaderID,
	)
	if err := os.WriteFile(filepath.Join(dir, "2026-12-12.md"), []byte(longHeaderContent), 0o644); err != nil {
		t.Fatalf("write long header file: %v", err)
	}

	// 3. Empty segment & summary comments before real comments and meta,
	//    plus JSON key variants ("Trigger_ID" and Unicode-escaped "trigger\u005fid"),
	//    plus blank line terminating header metadata before a fake body meta comment.
	edgeContent := "" +
		"## [msg:2026-12-13#001] 2026-12-13T09:00:00Z system\n" +
		"<!-- segment: -->\n" +
		"<!-- segment:seg-real -->\n" +
		"<!-- summary: -->\n" +
		"<!-- summary:sum-real -->\n" +
		"<!-- meta:{\"trigger_id\":\"trig-empty-comments\"} -->\n" +
		"empty comments body\n\n" +
		"## [msg:2026-12-13#002] 2026-12-13T09:01:00Z system\n" +
		"<!-- meta:{\"Trigger_ID\":\"trig-case-variant\"} -->\n" +
		"case variant body\n\n" +
		"## [msg:2026-12-13#003] 2026-12-13T09:02:00Z system\n" +
		"<!-- meta:{\"trigger\\u005fid\":\"trig-unicode-variant\"} -->\n" +
		"unicode variant body\n\n" +
		"## [msg:2026-12-13#004] 2026-12-13T09:03:00Z master\n" +
		"\n" +
		"<!-- meta:{\"trigger_id\":\"trig-after-blank-line\"} -->\n" +
		"fake body after blank line\n\n"
	if err := os.WriteFile(filepath.Join(dir, "2026-12-13.md"), []byte(edgeContent), 0o644); err != nil {
		t.Fatalf("write edge file: %v", err)
	}

	h, err := NewHistoryLogWithNow(dir, func() time.Time {
		return time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	})
	if err != nil {
		t.Fatalf("NewHistoryLogWithNow: %v", err)
	}

	cases := []struct {
		triggerID string
		wantID    string
	}{
		{triggerID: "trig-cr", wantID: "2026-12-11#001"},
		{triggerID: "trig-cr-after-long", wantID: "2026-12-11#002"},
		{triggerID: "trig-long-header", wantID: longHeaderID},
		{triggerID: "trig-empty-comments", wantID: "2026-12-13#001"},
		{triggerID: "trig-case-variant", wantID: "2026-12-13#002"},
		{triggerID: "trig-unicode-variant", wantID: "2026-12-13#003"},
	}

	for _, tc := range cases {
		got, found, err := h.FindByTriggerID(tc.triggerID)
		if err != nil || !found || got.ID != tc.wantID {
			t.Fatalf("FindByTriggerID(%q) = (id=%q, found=%v, err=%v), want id=%q", tc.triggerID, got.ID, found, err, tc.wantID)
		}
	}

	if msg, found, err := h.FindByTriggerID("trig-after-blank-line"); err != nil || found {
		t.Fatalf("expected meta comment after blank line to be ignored, got (%+v, %v, %v)", msg, found, err)
	}
}

func BenchmarkHistoryFindByTriggerIDMiss(b *testing.B) {
	for _, days := range []int{7, 30, 180} {
		b.Run(fmt.Sprintf("%dd", days), func(b *testing.B) {
			dir := b.TempDir()
			start := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
			cur := start
			h, err := NewHistoryLogWithNow(dir, func() time.Time { return cur })
			if err != nil {
				b.Fatalf("NewHistoryLogWithNow: %v", err)
			}

			for d := 0; d < days; d++ {
				cur = start.AddDate(0, 0, d)
				for m := 0; m < 20; m++ {
					msg := model.HistoryMessage{
						Speaker: model.SpeakerDot,
						Text:    "Routine conversation entry with realistic body length for benchmark coverage.",
						Thought: "Internal reasoning trace.",
					}
					if m%5 == 0 {
						msg.Speaker = model.SpeakerSystem
						msg.Kind = model.MessageKindReminder
						msg.TriggerID = fmt.Sprintf("rem-%d-%d", d, m)
					}
					if _, err := h.AppendMessage(msg); err != nil {
						b.Fatalf("AppendMessage d=%d m=%d: %v", d, m, err)
					}
				}
			}

			reopened, err := NewHistoryLogWithNow(dir, func() time.Time { return cur })
			if err != nil {
				b.Fatalf("reopen: %v", err)
			}
			// Warm the trigger index once before timing steady-state misses.
			if _, found, err := reopened.FindByTriggerID("warmup-miss"); err != nil || found {
				b.Fatalf("warmup miss: found=%v err=%v", found, err)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_, found, err := reopened.FindByTriggerID("unseen-trigger-id")
				if err != nil || found {
					b.Fatalf("unexpected result: found=%v err=%v", found, err)
				}
			}
		})
	}
}
