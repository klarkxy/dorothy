package core

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

const dreamFailureCooldown = 2 * time.Hour

// schedulerLoop periodically fires due reminders, reaps idle ACP subprocesses
// (D19), and schedules periodic background dream passes (D37).
func (e *Engine) schedulerLoop(ctx context.Context) {
	ticker := time.NewTicker(e.schedulerInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.runSchedulerTick(ctx)
		}
	}
}

func (e *Engine) runSchedulerTick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	now := e.now()
	e.checkDueReminders(now)
	if !e.standalone {
		e.reapIdleAgent(now)
		e.checkPeriodicDream(now)
	}
}

func (e *Engine) checkDueReminders(now time.Time) {
	due, err := e.store.DueReminders(now)
	if err != nil || len(due) == 0 {
		return
	}

	for _, r := range due {
		r.LastFiredAt = now.UTC()
		if strings.TrimSpace(r.CronExpr) != "" {
			nextFire, cronErr := nextCronFire(r.CronExpr, now)
			if cronErr == nil {
				r.FireAt = nextFire.UTC()
				r.Status = model.ReminderActive
			} else {
				r.Status = model.ReminderFired
			}
		} else {
			r.Status = model.ReminderFired
		}

		if err := e.store.UpdateReminder(r); err != nil {
			e.emitError(fmt.Sprintf("update fired reminder %s: %v", r.ID, err))
			continue
		}

		remCopy := r
		e.broadcast(model.Event{
			Kind:      model.EventReminderNotification,
			Timestamp: now.UTC(),
			Reminder:  &remCopy,
		})
		e.emitReminderChanged(&remCopy)

		if e.history != nil {
			seg, _ := e.store.GetSegmentState()
			if remMsg, appendErr := e.history.AppendMessage(model.HistoryMessage{
				Speaker:    model.SpeakerSystem,
				Kind:       model.MessageKindReminder,
				Text:       r.Text,
				SegmentID:  seg.SegmentID,
				ReminderID: r.ID,
			}); appendErr == nil {
				e.broadcast(model.Event{
					Kind:      model.EventMessageAdded,
					Timestamp: now.UTC(),
					Message:   &remMsg,
				})
			}
		}

		if err := e.enqueueReminderFired(r.ID, r.Text); err != nil {
			e.emitError(fmt.Sprintf("enqueue fired reminder %s: %v", r.ID, err))
		}
	}
}

// reapIdleAgent closes the ACP subprocess after IdleReapMinutes of inactivity
// while keeping SegmentState.ACPSessionID intact for D39 restoration (D19).
func (e *Engine) reapIdleAgent(now time.Time) {
	cfg := e.getConfig()
	if cfg.IdleReapMinutes <= 0 || e.isBusy() {
		return
	}

	pending, err := e.store.PendingQueueCount()
	if err != nil || pending > 0 {
		return
	}

	seg, err := e.store.GetSegmentState()
	if err != nil || seg.LastReplyAt.IsZero() {
		return
	}
	if now.Sub(seg.LastReplyAt) < time.Duration(cfg.IdleReapMinutes)*time.Minute {
		return
	}

	if !e.acpMu.TryLock() {
		return
	}
	defer e.acpMu.Unlock()

	if e.isBusy() || e.acpClient == nil || !e.acpClient.Alive() {
		return
	}
	if pending, err := e.store.PendingQueueCount(); err != nil || pending > 0 {
		return
	}

	// Reap subprocess only; SegmentState.ACPSessionID stays persisted for resume/load.
	_ = e.closeACPClientLocked()
	e.emitStatusChanged()
}

func (e *Engine) checkPeriodicDream(now time.Time) {
	cfg := e.getConfig()
	if !cfg.Dream.Enabled || e.isBusy() {
		return
	}
	if e.dreamQueued.Load() {
		return
	}

	dreamState, err := e.store.GetDreamState()
	if err != nil {
		return
	}
	seg, err := e.store.GetSegmentState()
	if err != nil {
		return
	}

	if ok, _ := isPeriodicDreamEligible(cfg.Dream, dreamState, seg, now); !ok {
		return
	}

	newMsgs, err := e.history.Since(dreamState.LastDreamHistoryMsgID, 1)
	if err != nil || len(newMsgs) == 0 {
		return
	}

	if !e.dreamQueued.CompareAndSwap(false, true) {
		return
	}
	if err := e.enqueueDreamTick(false); err != nil {
		e.dreamQueued.Store(false)
	}
}

func isPeriodicDreamEligible(cfg model.DreamConfig, dreamState model.DreamState, seg model.SegmentState, now time.Time) (bool, string) {
	if !cfg.Enabled {
		return false, "dream_disabled"
	}
	intervalHours := cfg.IntervalHours
	if intervalHours <= 0 {
		intervalHours = 24
	}
	if !dreamState.LastDreamAt.IsZero() && now.Sub(dreamState.LastDreamAt) < time.Duration(intervalHours)*time.Hour {
		return false, "interval_not_elapsed"
	}
	if !dreamState.LastFailureAt.IsZero() && now.Sub(dreamState.LastFailureAt) < dreamFailureCooldown {
		return false, "failure_cooldown"
	}
	if cfg.IdleMinutes > 0 {
		if seg.LastReplyAt.IsZero() || now.Sub(seg.LastReplyAt) < time.Duration(cfg.IdleMinutes)*time.Minute {
			return false, "not_idle"
		}
	}
	return true, ""
}

func (e *Engine) resolveReminderSchedule(fireAt *time.Time, when, cronExpr string) (time.Time, error) {
	now := e.now()
	cronExpr = strings.TrimSpace(cronExpr)
	when = strings.TrimSpace(when)

	if cronExpr != "" {
		if _, err := nextCronFire(cronExpr, now); err != nil {
			return time.Time{}, err
		}
	}

	if fireAt != nil && !fireAt.IsZero() {
		return *fireAt, nil
	}
	if when != "" {
		return parseReminderTime(when, now)
	}
	if cronExpr != "" {
		return nextCronFire(cronExpr, now)
	}
	return time.Time{}, errors.New("fire_at, when, or cron_expr is required")
}

func (e *Engine) resumeReminder(id string) (model.Reminder, error) {
	rem, found, err := e.store.GetReminder(id)
	if err != nil {
		return model.Reminder{}, err
	}
	if !found {
		return model.Reminder{}, storage.ErrNotFound
	}
	now := e.now()
	rem.Status = model.ReminderActive
	if strings.TrimSpace(rem.CronExpr) != "" && (rem.FireAt.IsZero() || !rem.FireAt.After(now)) {
		nextFire, cronErr := nextCronFire(rem.CronExpr, now)
		if cronErr != nil {
			return model.Reminder{}, cronErr
		}
		rem.FireAt = nextFire.UTC()
	}
	if err := e.store.UpdateReminder(rem); err != nil {
		return model.Reminder{}, err
	}
	return rem, nil
}

// parseReminderTime parses absolute timestamps, local date/time strings, clock
// times (today/tomorrow), and relative durations (+20s, 20s, +5m, 1h30m, in 15s).
func parseReminderTime(raw string, now time.Time) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, errors.New("reminder time must not be empty")
	}

	// RFC3339 / RFC3339Nano
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}

	loc := now.Location()

	// Local date + time
	for _, layout := range []string{
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-01-02T15:04:05",
		"2006-01-02T15:04",
	} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, nil
		}
	}

	// Local time of day (HH:MM or HH:MM:SS) -> today if in future, else tomorrow
	for _, layout := range []string{"15:04:05", "15:04"} {
		if parsed, err := time.Parse(layout, s); err == nil {
			candidate := time.Date(
				now.Year(), now.Month(), now.Day(),
				parsed.Hour(), parsed.Minute(), parsed.Second(), 0, loc,
			)
			if !candidate.After(now) {
				candidate = candidate.AddDate(0, 0, 1)
			}
			return candidate, nil
		}
	}

	// Relative duration: +20s, 20s, +5m, 1h30m, in 15s, +2d
	if dur, ok := parseRelativeDuration(s); ok {
		if dur <= 0 {
			return time.Time{}, fmt.Errorf("relative reminder duration must be positive: %q", raw)
		}
		return now.Add(dur), nil
	}

	return time.Time{}, fmt.Errorf("unrecognized reminder time %q", raw)
}

func parseRelativeDuration(raw string) (time.Duration, bool) {
	s := strings.TrimSpace(raw)
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "in "):
		s = strings.TrimSpace(s[3:])
	case strings.HasPrefix(s, "+"):
		s = strings.TrimSpace(s[1:])
	}
	if s == "" {
		return 0, false
	}

	// Support day suffix (e.g., "1d", "2d") in addition to Go's time.ParseDuration.
	if strings.HasSuffix(strings.ToLower(s), "d") {
		numPart := strings.TrimSpace(s[:len(s)-1])
		if days, err := strconv.ParseFloat(numPart, 64); err == nil && days > 0 {
			return time.Duration(days * float64(24*time.Hour)), true
		}
	}

	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, false
	}
	return d, true
}

// nextCronFire computes the next trigger time for supported recurring expressions:
// - "daily HH:MM" or "daily HH:MM:SS"
// - "every <duration>" (e.g. "every 30s", "every 5m", "every 2h", "every 1d")
func nextCronFire(expr string, now time.Time) (time.Time, error) {
	fields := strings.Fields(strings.TrimSpace(expr))
	if len(fields) != 2 {
		return time.Time{}, fmt.Errorf("unsupported cron_expr %q (expected 'daily HH:MM' or 'every <duration>')", expr)
	}

	keyword := strings.ToLower(fields[0])
	arg := fields[1]

	switch keyword {
	case "daily":
		for _, layout := range []string{"15:04:05", "15:04"} {
			if parsed, err := time.Parse(layout, arg); err == nil {
				loc := now.Location()
				candidate := time.Date(
					now.Year(), now.Month(), now.Day(),
					parsed.Hour(), parsed.Minute(), parsed.Second(), 0, loc,
				)
				if !candidate.After(now) {
					candidate = candidate.AddDate(0, 0, 1)
				}
				return candidate, nil
			}
		}
		return time.Time{}, fmt.Errorf("invalid daily time %q in cron_expr %q", arg, expr)

	case "every":
		dur, ok := parseRelativeDuration(arg)
		if !ok || dur <= 0 {
			return time.Time{}, fmt.Errorf("invalid interval %q in cron_expr %q", arg, expr)
		}
		return now.Add(dur), nil

	default:
		return time.Time{}, fmt.Errorf("unsupported cron_expr %q (expected 'daily HH:MM' or 'every <duration>')", expr)
	}
}
