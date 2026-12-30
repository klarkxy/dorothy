package core

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

func seedPeriodicDreamHistory(tb testing.TB, historyDir string, days, lastDayMsgs int) (time.Time, string) {
	tb.Helper()
	if err := os.MkdirAll(historyDir, 0o755); err != nil {
		tb.Fatalf("MkdirAll: %v", err)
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
			sb.WriteString("Periodic dream benchmark message body.\n\n")
			if d == days-1 && seq == msgCount {
				lastMsgID = id
			}
		}
		if err := os.WriteFile(filepath.Join(historyDir, dateStr+".md"), []byte(sb.String()), 0o644); err != nil {
			tb.Fatalf("WriteFile %s: %v", dateStr, err)
		}
	}
	lastDay := baseDay.AddDate(0, 0, days-1)
	return lastDay, lastMsgID
}

func newIdleDreamTestEngine(tb testing.TB, days, lastDayMsgs int) (*Engine, time.Time, string) {
	tb.Helper()
	dataDir := tb.TempDir()
	lastDay, lastMsgID := seedPeriodicDreamHistory(tb, filepath.Join(dataDir, "history"), days, lastDayMsgs)

	lastDreamAt := lastDay.Add(1 * time.Hour)
	now := lastDreamAt.Add(25 * time.Hour)

	cfg := model.DefaultConfig(dataDir)
	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      newFakeACPFactory().New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: time.Hour,
	})
	if err != nil {
		tb.Fatalf("NewEngine: %v", err)
	}
	eng.nowFn = func() time.Time { return now }

	store, err := storage.Open(filepath.Join(dataDir, "dorothy.db"))
	if err != nil {
		tb.Fatalf("storage.Open: %v", err)
	}
	tb.Cleanup(func() { _ = store.Close() })

	history, err := storage.NewHistoryLogWithNow(filepath.Join(dataDir, "history"), eng.nowFn)
	if err != nil {
		tb.Fatalf("NewHistoryLogWithNow: %v", err)
	}

	if err := store.SaveDreamState(model.DreamState{
		LastDreamAt:           lastDreamAt,
		LastDreamHistoryMsgID: lastMsgID,
	}); err != nil {
		tb.Fatalf("SaveDreamState: %v", err)
	}
	if err := store.SaveSegmentState(model.SegmentState{
		SegmentID:   "seg-001",
		LastReplyAt: lastDreamAt,
	}); err != nil {
		tb.Fatalf("SaveSegmentState: %v", err)
	}

	eng.store = store
	eng.history = history
	return eng, now, lastMsgID
}

func TestCheckPeriodicDreamUsesWatermarkAndDetectsNewMessage(t *testing.T) {
	eng, now, _ := newIdleDreamTestEngine(t, 5, 10)

	// No new messages since LastDreamHistoryMsgID: dream must NOT be queued.
	eng.checkPeriodicDream(now)
	if eng.dreamQueued.Load() {
		t.Fatalf("expected dreamQueued=false when no new messages exist")
	}

	// Appending a new message advances HistoryLog watermark immediately.
	if _, err := eng.history.Append(model.SpeakerMaster, "new conversation message", "seg-001", ""); err != nil {
		t.Fatalf("history.Append: %v", err)
	}

	// Next eligible tick must detect the new message and queue a dream.
	eng.checkPeriodicDream(now)
	if !eng.dreamQueued.Load() {
		t.Fatalf("expected dreamQueued=true after appending a new message")
	}
}

func BenchmarkIdleDreamCheckPeriodicDream(b *testing.B) {
	for _, days := range []int{30, 90, 180} {
		for _, lastDayMsgs := range []int{50, 500} {
			name := fmt.Sprintf("days=%d/lastDayMsgs=%d", days, lastDayMsgs)
			b.Run(name, func(b *testing.B) {
				eng, now, _ := newIdleDreamTestEngine(b, days, lastDayMsgs)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					eng.checkPeriodicDream(now)
					if eng.dreamQueued.Load() {
						b.Fatalf("unexpected dreamQueued=true during idle benchmark")
					}
				}
			})
		}
	}
}
