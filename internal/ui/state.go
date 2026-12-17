package ui

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"dorothy/internal/model"
)

var (
	harnessOptions = []model.HarnessKind{
		model.HarnessClaude,
		model.HarnessCodex,
		model.HarnessOpenCode,
		model.HarnessCustom,
	}
	effortOptions = []string{"low", "medium", "high"}
	relDaysRe     = regexp.MustCompile(`^\+?(\d+)d$`)
)

// State is the thread-safe UI projection hydrated from CoreBridge.Snapshot and
// updated incrementally from Core events.
type State struct {
	mu     sync.Mutex
	bridge CoreBridge

	// Projection from Core
	status     model.RuntimeStatus
	config     model.AppConfig
	messages   []model.HistoryMessage
	agreements []model.Agreement
	cognitions []model.Cognition
	reminders  []model.Reminder
	dream      model.DreamState
	segment    model.SegmentState

	// Live streaming turn buffer
	StreamingText    string
	StreamingThought string
	ActiveToolTitle  string
	streamingActive  bool

	// Banners and navigation
	selectedTab         Tab
	errorBanner         string
	reminderBanner      string
	expandedCognitionID string

	// Composer & form drafts
	chatInput         string
	reminderWhenInput string
	reminderTextInput string

	// Settings draft fields
	harnessIdx     int
	modelInput     string
	effortIdx      int
	magpieURLInput string
	settingsSaved  string

	// mygo widget state
	chatList ui.ListState
	md       markdown.Options
	theme    *ui.Theme

	// clock allows deterministic tests for relative reminder parsing
	nowFn func() time.Time
}

// NewState creates a UI projection state hydrated from bridge.Snapshot().
func NewState(bridge CoreBridge) *State {
	st := &State{
		bridge:      bridge,
		selectedTab: TabChat,
		md: markdown.Options{
			WrapCode: true,
			Reveal: &markdown.Reveal{
				CatchUp: 120 * time.Millisecond,
				Fade:    120 * time.Millisecond,
			},
		},
		theme: buildDorothyTheme(),
		nowFn: time.Now,
	}
	if bridge != nil {
		st.Hydrate(bridge.Snapshot())
	}
	return st
}

// NewStateFromSnapshot creates a standalone UI state from a snapshot for
// headless rendering or tests.
func NewStateFromSnapshot(snap model.StateSnapshot, tab Tab) *State {
	st := NewState(nil)
	st.Hydrate(snap)
	if tab != "" {
		st.selectedTab = tab
	}
	return st
}

// Hydrate replaces the projected Core state from a full StateSnapshot.
func (s *State) Hydrate(snap model.StateSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applySnapshotLocked(snap)
}

func (s *State) applySnapshotLocked(snap model.StateSnapshot) {
	s.status = snap.Status
	s.config = snap.Config
	s.messages = append([]model.HistoryMessage(nil), snap.Messages...)
	s.agreements = append([]model.Agreement(nil), snap.Agreements...)
	s.cognitions = cloneCognitions(snap.Cognitions)
	s.reminders = append([]model.Reminder(nil), snap.Reminders...)
	s.dream = snap.Dream
	s.segment = snap.Segment
	if snap.Status.LastError != "" && s.errorBanner == "" {
		s.errorBanner = snap.Status.LastError
	}
	s.syncSettingsDraftLocked(snap.Config)
}

func cloneCognitions(in []model.Cognition) []model.Cognition {
	if len(in) == 0 {
		return nil
	}
	out := make([]model.Cognition, len(in))
	for i, c := range in {
		if len(c.History) > 0 {
			c.History = append([]model.CognitionVersion(nil), c.History...)
		}
		out[i] = c
	}
	return out
}

func (s *State) syncSettingsDraftLocked(cfg model.AppConfig) {
	s.harnessIdx = harnessKindToIndex(cfg.Harness.Kind)
	s.modelInput = cfg.Harness.Model
	s.effortIdx = effortToIndex(cfg.Harness.Effort)
	s.magpieURLInput = cfg.Harness.MagpieURL
}

func harnessKindToIndex(kind model.HarnessKind) int {
	for i, k := range harnessOptions {
		if k == kind {
			return i
		}
	}
	return 0
}

func effortToIndex(effort string) int {
	norm := strings.ToLower(strings.TrimSpace(effort))
	for i, opt := range effortOptions {
		if opt == norm {
			return i
		}
	}
	return 0
}

// ApplyEvent applies a single Core event to the UI projection. It returns true
// when the event signals an update without carrying full payload data and the
// caller should pull a fresh snapshot from CoreBridge.
func (s *State) ApplyEvent(ev model.Event) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch ev.Kind {
	case model.EventSnapshot:
		if ev.Snapshot != nil {
			s.applySnapshotLocked(*ev.Snapshot)
		} else {
			return true
		}

	case model.EventMessageAdded:
		if ev.Message != nil {
			msg := *ev.Message
			s.upsertMessageLocked(msg)
			if msg.Speaker == model.SpeakerDot {
				s.StreamingText = ""
				s.StreamingThought = ""
				s.ActiveToolTitle = ""
				s.streamingActive = false
			}
		}

	case model.EventTurnDelta:
		if ev.Turn != nil {
			switch ev.Turn.Type {
			case model.TurnEventTextDelta:
				s.StreamingText += ev.Turn.Text
				s.streamingActive = true
			case model.TurnEventThoughtDelta:
				s.StreamingThought += ev.Turn.Text
				s.streamingActive = true
			case model.TurnEventError:
				if ev.Turn.Text != "" {
					s.errorBanner = ev.Turn.Text
				}
				s.streamingActive = false
				s.ActiveToolTitle = ""
			case model.TurnEventTurnDone:
				s.streamingActive = false
				s.ActiveToolTitle = ""
			}
		}

	case model.EventTurnTool:
		if ev.Turn != nil {
			status := strings.ToLower(strings.TrimSpace(ev.Turn.ToolStatus))
			if status == "completed" || status == "done" || status == "failed" || status == "cancelled" {
				s.ActiveToolTitle = ""
			} else {
				title := strings.TrimSpace(ev.Turn.ToolTitle)
				if title == "" {
					title = strings.TrimSpace(ev.Turn.ToolKind)
				}
				if title == "" {
					title = "正在执行任务"
				}
				s.ActiveToolTitle = title
				s.streamingActive = true
			}
		}

	case model.EventTurnDone:
		s.StreamingText = ""
		s.StreamingThought = ""
		s.ActiveToolTitle = ""
		s.streamingActive = false

	case model.EventStatusChanged:
		if ev.Status != nil {
			s.status = *ev.Status
			if !s.status.Busy && s.StreamingText == "" {
				s.ActiveToolTitle = ""
				s.streamingActive = false
			}
			if s.status.LastError != "" {
				s.errorBanner = s.status.LastError
			}
		}

	case model.EventMemoryChanged:
		if ev.Snapshot != nil {
			s.agreements = append([]model.Agreement(nil), ev.Snapshot.Agreements...)
			s.cognitions = cloneCognitions(ev.Snapshot.Cognitions)
			s.dream = ev.Snapshot.Dream
			if ev.Snapshot.Segment.SegmentID != "" {
				s.segment = ev.Snapshot.Segment
			}
		} else {
			return true
		}

	case model.EventReminderChanged:
		if ev.Snapshot != nil {
			s.reminders = append([]model.Reminder(nil), ev.Snapshot.Reminders...)
		} else if ev.Reminder != nil {
			s.upsertReminderLocked(*ev.Reminder)
		} else {
			return true
		}

	case model.EventReminderNotification:
		if ev.Reminder != nil {
			s.upsertReminderLocked(*ev.Reminder)
			s.reminderBanner = fmt.Sprintf("到点提醒：%s", ev.Reminder.Text)
		}

	case model.EventConfigChanged:
		if ev.Config != nil {
			s.config = *ev.Config
			s.syncSettingsDraftLocked(*ev.Config)
		} else {
			return true
		}

	case model.EventError:
		if ev.Error != "" {
			s.errorBanner = ev.Error
		}
	}

	return false
}

func (s *State) upsertMessageLocked(msg model.HistoryMessage) {
	if msg.ID != "" {
		for i := range s.messages {
			if s.messages[i].ID == msg.ID {
				s.messages[i] = msg
				return
			}
		}
	}
	s.messages = append(s.messages, msg)
}

func (s *State) upsertReminderLocked(rem model.Reminder) {
	if rem.ID != "" {
		for i := range s.reminders {
			if s.reminders[i].ID == rem.ID {
				s.reminders[i] = rem
				return
			}
		}
	}
	s.reminders = append(s.reminders, rem)
}

// SetTab switches the active navigation tab.
func (s *State) SetTab(tab Tab) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.selectedTab = tab
}

// SelectedTab returns the currently active navigation tab.
func (s *State) SelectedTab() Tab {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.selectedTab
}

// SetExpandedCognition sets or clears the cognition ID whose version history is expanded.
func (s *State) SetExpandedCognition(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expandedCognitionID = id
}

// DismissError clears the top error banner.
func (s *State) DismissError() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errorBanner = ""
}

// DismissReminderBanner clears the reminder notification banner.
func (s *State) DismissReminderBanner() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reminderBanner = ""
}

func (s *State) sendCommands(cmds []model.Command) {
	if len(cmds) == 0 {
		return
	}
	s.mu.Lock()
	bridge := s.bridge
	s.mu.Unlock()
	if bridge == nil {
		return
	}
	for _, cmd := range cmds {
		if err := bridge.Send(cmd); err != nil {
			s.mu.Lock()
			s.errorBanner = fmt.Sprintf("操作未能送达：%v", err)
			s.mu.Unlock()
		}
	}
}

func (s *State) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

// parseReminderSchedule parses relative offsets (+30s, +5m, +1h, +2d),
// absolute timestamps (RFC3339, YYYY-MM-DD HH:MM[:SS], HH:MM), or 5-field cron expressions.
func parseReminderSchedule(raw string, now time.Time) (*time.Time, string, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return nil, "", fmt.Errorf("请输入提醒时间（如 +30s、2026-12-17 18:00）或 Cron 表达式")
	}

	if strings.HasPrefix(strings.ToLower(text), "cron:") {
		expr := strings.TrimSpace(text[5:])
		if len(strings.Fields(expr)) != 5 {
			return nil, "", fmt.Errorf("Cron 表达式需要 5 段（例如 0 9 * * *）")
		}
		return nil, expr, nil
	}
	if fields := strings.Fields(text); len(fields) == 5 {
		return nil, strings.Join(fields, " "), nil
	}

	// Relative days (e.g. +1d / 2d)
	if m := relDaysRe.FindStringSubmatch(strings.ToLower(text)); len(m) == 2 {
		days, err := strconv.Atoi(m[1])
		if err == nil && days > 0 {
			fireAt := now.Add(time.Duration(days) * 24 * time.Hour)
			return &fireAt, "", nil
		}
	}

	// Relative Go duration (+30s, +5m, 1h30m)
	durStr := strings.TrimPrefix(text, "+")
	if d, err := time.ParseDuration(durStr); err == nil {
		if d <= 0 {
			return nil, "", fmt.Errorf("相对时间必须大于 0")
		}
		fireAt := now.Add(d)
		return &fireAt, "", nil
	}

	// RFC3339
	if t, err := time.Parse(time.RFC3339, text); err == nil {
		return &t, "", nil
	}

	// Local date-time layouts
	loc := now.Location()
	layouts := []string{
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-01-02T15:04:05",
		"2006-01-02T15:04",
	}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, text, loc); err == nil {
			return &t, "", nil
		}
	}

	// Time-of-day (HH:MM or HH:MM:SS)
	for _, layout := range []string{"15:04:05", "15:04"} {
		if tod, err := time.ParseInLocation(layout, text, loc); err == nil {
			candidate := time.Date(now.Year(), now.Month(), now.Day(), tod.Hour(), tod.Minute(), tod.Second(), 0, loc)
			if !candidate.After(now) {
				candidate = candidate.Add(24 * time.Hour)
			}
			return &candidate, "", nil
		}
	}

	return nil, "", fmt.Errorf("无法识别的时间格式：%q（支持 +30s、2026-12-17 18:00 或 5 段 Cron）", text)
}

func formatLocalTime(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.Local().Format("2006-01-02 15:04")
}

func formatShortTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Local().Format("15:04")
}
