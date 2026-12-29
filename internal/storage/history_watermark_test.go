package storage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"dorothy/internal/model"
)

func TestHistoryLogWatermarkEmptyAndAppend(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "history")
	cur := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	h, err := NewHistoryLogWithNow(dir, func() time.Time { return cur })
	if err != nil {
		t.Fatalf("NewHistoryLogWithNow: %v", err)
	}

	// Empty history: no messages exist for empty or concrete afterMsgID.
	for _, after := range []string{"", "2026-12-20#001", "2026-12-19#999"} {
		has, err := h.HasMessagesSince(after)
		if err != nil {
			t.Fatalf("HasMessagesSince(%q) error: %v", after, err)
		}
		if has {
			t.Fatalf("HasMessagesSince(%q) = true on empty history, want false", after)
		}
		msgs, err := h.Since(after, 10)
		if err != nil {
			t.Fatalf("Since(%q) error: %v", after, err)
		}
		if len(msgs) != 0 {
			t.Fatalf("Since(%q) returned %d messages on empty history, want 0", after, len(msgs))
		}
	}

	// Append via Append updates watermark immediately.
	m1, err := h.Append(model.SpeakerMaster, "first message", "seg-001", "")
	if err != nil {
		t.Fatalf("Append m1: %v", err)
	}
	if has, err := h.HasMessagesSince(""); err != nil || !has {
		t.Fatalf("HasMessagesSince(\"\") = (%v, %v), want (true, nil)", has, err)
	}
	if has, err := h.HasMessagesSince(m1.ID); err != nil || has {
		t.Fatalf("HasMessagesSince(%q) = (%v, %v), want (false, nil)", m1.ID, has, err)
	}
	if msgs, err := h.Since(m1.ID, 10); err != nil || len(msgs) != 0 {
		t.Fatalf("Since(%q) = (%d msgs, %v), want (0, nil)", m1.ID, len(msgs), err)
	}

	// Append via AppendMessage updates watermark immediately.
	cur = cur.Add(time.Minute)
	m2, err := h.AppendMessage(model.HistoryMessage{
		Speaker:   model.SpeakerDot,
		Text:      "second message",
		SegmentID: "seg-001",
	})
	if err != nil {
		t.Fatalf("AppendMessage m2: %v", err)
	}
	if has, err := h.HasMessagesSince(m1.ID); err != nil || !has {
		t.Fatalf("HasMessagesSince(%q) = (%v, %v), want (true, nil)", m1.ID, has, err)
	}
	msgs, err := h.Since(m1.ID, 10)
	if err != nil || len(msgs) != 1 || msgs[0].ID != m2.ID {
		t.Fatalf("Since(%q) = (%+v, %v), want [%s]", m1.ID, msgs, err, m2.ID)
	}
	if has, err := h.HasMessagesSince(m2.ID); err != nil || has {
		t.Fatalf("HasMessagesSince(%q) = (%v, %v), want (false, nil)", m2.ID, has, err)
	}
}

func TestHistoryLogWatermarkMultiDayStartupWithoutTodayFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "history")
	day1 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	h1, err := NewHistoryLogWithNow(dir, func() time.Time { return day1 })
	if err != nil {
		t.Fatalf("NewHistoryLogWithNow day1: %v", err)
	}
	m1, err := h1.Append(model.SpeakerMaster, "day1 msg1", "seg-001", "")
	if err != nil {
		t.Fatalf("Append m1: %v", err)
	}
	m2, err := h1.Append(model.SpeakerDot, "day1 msg2", "seg-001", "")
	if err != nil {
		t.Fatalf("Append m2: %v", err)
	}

	// Create an empty file for day2 and restart on day3 (no day3 file).
	if err := os.WriteFile(filepath.Join(dir, "2026-12-19.md"), []byte("\n"), 0o644); err != nil {
		t.Fatalf("write empty day2 file: %v", err)
	}
	day3 := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	h3, err := NewHistoryLogWithNow(dir, func() time.Time { return day3 })
	if err != nil {
		t.Fatalf("NewHistoryLogWithNow day3: %v", err)
	}

	if has, err := h3.HasMessagesSince(m1.ID); err != nil || !has {
		t.Fatalf("HasMessagesSince(%q) after restart = (%v, %v), want (true, nil)", m1.ID, has, err)
	}
	if has, err := h3.HasMessagesSince(m2.ID); err != nil || has {
		t.Fatalf("HasMessagesSince(%q) after restart = (%v, %v), want (false, nil)", m2.ID, has, err)
	}
	if has, err := h3.HasMessagesSince(""); err != nil || !has {
		t.Fatalf("HasMessagesSince(\"\") after restart = (%v, %v), want (true, nil)", has, err)
	}
}

func TestHistoryLogWatermarkClockRollbackSafety(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "history")
	cur := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	h, err := NewHistoryLogWithNow(dir, func() time.Time { return cur })
	if err != nil {
		t.Fatalf("NewHistoryLogWithNow: %v", err)
	}

	latest, err := h.Append(model.SpeakerMaster, "day20 message", "seg-001", "")
	if err != nil {
		t.Fatalf("Append latest: %v", err)
	}

	// Roll clock back to an earlier day and append.
	cur = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	older, err := h.Append(model.SpeakerDot, "day19 rolled-back message", "seg-001", "")
	if err != nil {
		t.Fatalf("Append older: %v", err)
	}

	// Watermark must remain at 2026-12-20#001, not regress to 2026-12-19#001.
	if has, err := h.HasMessagesSince(older.ID); err != nil || !has {
		t.Fatalf("HasMessagesSince(%q) after rollback = (%v, %v), want (true, nil)", older.ID, has, err)
	}
	if has, err := h.HasMessagesSince(latest.ID); err != nil || has {
		t.Fatalf("HasMessagesSince(%q) after rollback = (%v, %v), want (false, nil)", latest.ID, has, err)
	}

	// Rolling forward to a later date advances watermark.
	cur = time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	newer, err := h.Append(model.SpeakerMaster, "day21 message", "seg-001", "")
	if err != nil {
		t.Fatalf("Append newer: %v", err)
	}
	if has, err := h.HasMessagesSince(latest.ID); err != nil || !has {
		t.Fatalf("HasMessagesSince(%q) after advancing = (%v, %v), want (true, nil)", latest.ID, has, err)
	}
	if has, err := h.HasMessagesSince(newer.ID); err != nil || has {
		t.Fatalf("HasMessagesSince(%q) = (%v, %v), want (false, nil)", newer.ID, has, err)
	}
}

func TestHistoryLogWatermarkMalformedAfterMsgID(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "history")
	h, err := NewHistoryLog(dir)
	if err != nil {
		t.Fatalf("NewHistoryLog: %v", err)
	}

	badIDs := []string{"bad-id", "   ", "2026-12-20#1", "2026-12-20#abc", "2026-12-20"}
	for _, bad := range badIDs {
		if _, err := h.HasMessagesSince(bad); err == nil {
			t.Fatalf("HasMessagesSince(%q) succeeded, want error", bad)
		}
		if _, err := h.Since(bad, 10); err == nil {
			t.Fatalf("Since(%q, 10) succeeded, want error", bad)
		}
	}
}

func TestHistoryLogWatermarkZeroDiskIOOnIdleFastPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "history")
	cur := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	h, err := NewHistoryLogWithNow(dir, func() time.Time { return cur })
	if err != nil {
		t.Fatalf("NewHistoryLogWithNow: %v", err)
	}
	m1, err := h.Append(model.SpeakerMaster, "hello", "seg-001", "")
	if err != nil {
		t.Fatalf("Append: %v", err)
	}

	// Point h.dir at a non-existent path after watermark initialization: any
	// os.ReadDir or os.ReadFile call would fail with os.ErrNotExist.
	h.mu.Lock()
	h.dir = filepath.Join(t.TempDir(), "does-not-exist")
	h.mu.Unlock()

	has, err := h.HasMessagesSince(m1.ID)
	if err != nil || has {
		t.Fatalf("HasMessagesSince(%q) with missing dir = (%v, %v), want (false, nil)", m1.ID, has, err)
	}
	msgs, err := h.Since(m1.ID, 1)
	if err != nil || len(msgs) != 0 {
		t.Fatalf("Since(%q, 1) with missing dir = (%d msgs, %v), want (0, nil)", m1.ID, len(msgs), err)
	}
}

func TestHistoryLogWatermarkConcurrentLazyInit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "history")
	cur := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	h, err := NewHistoryLogWithNow(dir, func() time.Time { return cur })
	if err != nil {
		t.Fatalf("NewHistoryLogWithNow: %v", err)
	}
	m1, err := h.Append(model.SpeakerMaster, "first", "seg-001", "")
	if err != nil {
		t.Fatalf("Append m1: %v", err)
	}
	m2, err := h.Append(model.SpeakerDot, "second", "seg-001", "")
	if err != nil {
		t.Fatalf("Append m2: %v", err)
	}

	// Reset watermark state to exercise the lazy-init double-checked locking path under -race.
	h.mu.Lock()
	h.latestLoaded = false
	h.latestDate = ""
	h.latestSeq = 0
	h.mu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				has, err := h.HasMessagesSince(m1.ID)
				if err != nil || !has {
					t.Errorf("HasMessagesSince(%q) = (%v, %v), want (true, nil)", m1.ID, has, err)
				}
			} else {
				msgs, err := h.Since(m2.ID, 1)
				if err != nil || len(msgs) != 0 {
					t.Errorf("Since(%q, 1) = (%d msgs, %v), want (0, nil)", m2.ID, len(msgs), err)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestHistoryLogWatermarkCorruptOlderFileDoesNotBlockStartup(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "history")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	// Latest historical day file has a corrupt timestamp; today has no file yet.
	corrupt := "## [msg:2026-12-19#001] invalid-time master\ncorrupt entry\n\n"
	if err := os.WriteFile(filepath.Join(dir, "2026-12-19.md"), []byte(corrupt), 0o644); err != nil {
		t.Fatalf("write corrupt older file: %v", err)
	}

	today := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	h, err := NewHistoryLogWithNow(dir, func() time.Time { return today })
	if err != nil {
		t.Fatalf("NewHistoryLogWithNow failed on corrupt older file: %v", err)
	}

	// Watermark remains unloaded until a query or newer day resolves it.
	if _, err := h.HasMessagesSince(""); err == nil {
		t.Fatal("HasMessagesSince(\"\") succeeded with corrupt latest file, want error")
	}

	// Since for a cursor on today (newer than the corrupt older file) still
	// succeeds by falling through to the standard disk scan.
	msgs, err := h.Since("2026-12-20#001", 10)
	if err != nil || len(msgs) != 0 {
		t.Fatalf("Since(\"2026-12-20#001\", 10) = (%d msgs, %v), want (0, nil)", len(msgs), err)
	}
	// Since across the corrupt file still surfaces the parse error.
	if _, err := h.Since("", 10); err == nil {
		t.Fatal("Since(\"\", 10) succeeded with corrupt older file, want error")
	}

	// Appending a new message today allows subsequent queries to see it cleanly.
	m1, err := h.Append(model.SpeakerMaster, "fresh today message", "seg-001", "")
	if err != nil {
		t.Fatalf("Append today: %v", err)
	}
	if has, err := h.HasMessagesSince("2026-12-19#001"); err != nil || !has {
		t.Fatalf("HasMessagesSince after today append = (%v, %v), want (true, nil)", has, err)
	}
	if has, err := h.HasMessagesSince(m1.ID); err != nil || has {
		t.Fatalf("HasMessagesSince(%q) = (%v, %v), want (false, nil)", m1.ID, has, err)
	}
}

func TestHistoryLogWatermarkInvalidatesCacheOnWriteFailure(t *testing.T) {
	cases := []struct {
		name     string
		writeErr error
		closeErr error
	}{
		{
			name:     "write_error",
			writeErr: errors.New("injected ENOSPC"),
		},
		{
			name:     "close_error",
			closeErr: errors.New("injected close EIO"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "history")
			cur := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
			h, err := NewHistoryLogWithNow(dir, func() time.Time { return cur })
			if err != nil {
				t.Fatalf("NewHistoryLogWithNow: %v", err)
			}

			m1, err := h.Append(model.SpeakerMaster, "first message", "seg-001", "")
			if err != nil {
				t.Fatalf("Append m1: %v", err)
			}

			// Inject a write or close failure through AppendMessage that still leaves a
			// parseable #002 message header on disk (works across all platforms).
			cur = cur.Add(time.Minute)
			h.mu.Lock()
			h.appendFileFn = func(filePath, entry string) (error, error) {
				f, openErr := os.OpenFile(filePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
				if openErr != nil {
					t.Fatalf("openFile in hook: %v", openErr)
				}
				partial := entry
				if tc.writeErr != nil {
					// Simulate partial write that persisted the header and truncated body.
					partial = fmt.Sprintf("## [msg:2026-12-20#002] %s dot\ntruncated body\n\n", cur.Format(time.RFC3339))
				}
				if _, wErr := f.WriteString(partial); wErr != nil {
					_ = f.Close()
					t.Fatalf("write partial in hook: %v", wErr)
				}
				if cErr := f.Close(); cErr != nil {
					t.Fatalf("close in hook: %v", cErr)
				}
				return tc.writeErr, tc.closeErr
			}
			h.mu.Unlock()

			if _, err := h.Append(model.SpeakerDot, "fails during persist", "seg-001", ""); err == nil {
				t.Fatalf("Append with %s succeeded, want error", tc.name)
			}

			h.mu.Lock()
			h.appendFileFn = nil
			loaded := h.latestLoaded
			_, hasSeq := h.seqByDate["2026-12-20"]
			h.mu.Unlock()
			if loaded {
				t.Fatalf("latestLoaded = true after %s, want false", tc.name)
			}
			if hasSeq {
				t.Fatalf("seqByDate[2026-12-20] still cached after %s, want invalidated", tc.name)
			}

			// Runtime queries must immediately observe #002 instead of hiding it behind a stale watermark.
			if has, err := h.HasMessagesSince(m1.ID); err != nil || !has {
				t.Fatalf("HasMessagesSince(%q) after %s = (%v, %v), want (true, nil)", m1.ID, tc.name, has, err)
			}
			msgs, err := h.Since(m1.ID, 10)
			if err != nil || len(msgs) != 1 || msgs[0].ID != "2026-12-20#002" {
				t.Fatalf("Since(%q, 10) after %s = (%+v, %v), want [2026-12-20#002]", m1.ID, tc.name, msgs, err)
			}

			// Next Append must rescan seqByDate and assign #003 rather than colliding with #002.
			cur = cur.Add(time.Minute)
			m3, err := h.Append(model.SpeakerMaster, "third message", "seg-001", "")
			if err != nil {
				t.Fatalf("Append m3: %v", err)
			}
			if m3.ID != "2026-12-20#003" {
				t.Fatalf("next appended ID = %q, want 2026-12-20#003", m3.ID)
			}
		})
	}
}

func seedBenchmarkHistory(b *testing.B, dir string, days, lastDayMsgs int) (*HistoryLog, string) {
	b.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		b.Fatalf("MkdirAll: %v", err)
	}
	baseDay := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	var lastMsgID string
	for d := 0; d < days; d++ {
		day := baseDay.AddDate(0, 0, d)
		dateStr := day.Format("2006-01-02")
		msgCount := 2
		if d == days-1 {
			msgCount = lastDayMsgs
		}
		var sb strings.Builder
		for seq := 1; seq <= msgCount; seq++ {
			id := fmt.Sprintf("%s#%03d", dateStr, seq)
			ts := day.Add(time.Duration(seq) * time.Second).Format(time.RFC3339)
			speaker := model.SpeakerMaster
			if seq%2 == 0 {
				speaker = model.SpeakerDot
			}
			sb.WriteString(fmt.Sprintf("## [msg:%s] %s %s\n", id, ts, speaker))
			sb.WriteString("<!-- segment:seg-001 -->\n")
			sb.WriteString("Benchmark history message body for idle dream watermark check.\n\n")
			if d == days-1 && seq == msgCount {
				lastMsgID = id
			}
		}
		if err := os.WriteFile(filepath.Join(dir, dateStr+".md"), []byte(sb.String()), 0o644); err != nil {
			b.Fatalf("WriteFile %s: %v", dateStr, err)
		}
	}

	now := baseDay.AddDate(0, 0, days-1).Add(25 * time.Hour)
	h, err := NewHistoryLogWithNow(dir, func() time.Time { return now })
	if err != nil {
		b.Fatalf("NewHistoryLogWithNow: %v", err)
	}
	return h, lastMsgID
}

func BenchmarkIdleDreamHistorySince(b *testing.B) {
	for _, days := range []int{30, 90, 180} {
		for _, lastDayMsgs := range []int{50, 500} {
			name := fmt.Sprintf("days=%d/lastDayMsgs=%d", days, lastDayMsgs)
			b.Run(name+"/Since", func(b *testing.B) {
				h, lastMsgID := seedBenchmarkHistory(b, filepath.Join(b.TempDir(), "history"), days, lastDayMsgs)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					msgs, err := h.Since(lastMsgID, 1)
					if err != nil || len(msgs) != 0 {
						b.Fatalf("Since(%q, 1) = (%d, %v), want (0, nil)", lastMsgID, len(msgs), err)
					}
				}
			})
			b.Run(name+"/HasMessagesSince", func(b *testing.B) {
				h, lastMsgID := seedBenchmarkHistory(b, filepath.Join(b.TempDir(), "history"), days, lastDayMsgs)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					has, err := h.HasMessagesSince(lastMsgID)
					if err != nil || has {
						b.Fatalf("HasMessagesSince(%q) = (%v, %v), want (false, nil)", lastMsgID, has, err)
					}
				}
			})
		}
	}
}
