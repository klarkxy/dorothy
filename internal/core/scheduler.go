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
	e.checkDueReminders(ctx, now)
	e.checkDueReflexRules(ctx, now)
	e.checkDueWaitTickets(ctx, now)
	e.checkPRWatches(ctx, now)
	if e.caps != nil {
		e.caps.ProcessDueWaitPolls(ctx, now)
	}
	if !e.standalone {
		e.checkReviewAnalyses(ctx)
		e.reapIdleAgent(now)
		e.checkPeriodicDream(now)
	}
}

func (e *Engine) checkDueReminders(ctx context.Context, now time.Time) {
	if e.store == nil || (ctx != nil && ctx.Err() != nil) {
		return
	}

	e.schedMu.Lock()
	defer e.schedMu.Unlock()

	// 1. Reconcile any triggers durably recorded before a prior crash/restart
	// before scanning newly due reminders so unfinished history/delivery work
	// finishes idempotently without duplicate writes (V2-35).
	e.reconcilePendingReminderTriggersLocked(ctx, now)

	// 2. Plan and atomically commit all currently due reminders.
	due, err := e.store.DueReminders(now)
	if err != nil || len(due) == 0 {
		return
	}

	for _, r := range due {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		plan, planErr := planReminderFire(r, now)
		if planErr != nil {
			// Never silently terminate a recurring reminder on schedule error.
			e.emitError(fmt.Sprintf("plan reminder %s: %v", r.ID, planErr))
			continue
		}
		if len(plan.Triggers) == 0 {
			continue
		}

		updatedRem, createdTriggers, committed, commitErr := e.store.CommitReminderFire(plan)
		if commitErr != nil {
			e.emitError(fmt.Sprintf("commit fired reminder %s: %v", r.ID, commitErr))
			continue
		}
		if !committed {
			// Reminder was paused, cancelled, or concurrently updated before commit.
			continue
		}

		if len(createdTriggers) == 0 {
			// Triggers for these slots already existed (idempotent replay); emit
			// updated reminder schedule only.
			remCopy := updatedRem
			e.emitReminderChangedWithTrigger(&remCopy, nil)
			continue
		}

		allSkipped := true
		for _, tr := range createdTriggers {
			if tr.Status == model.ReminderTriggerSkipped {
				continue
			}
			allSkipped = false
			e.finalizeReminderTriggerLocked(ctx, tr, updatedRem, now)
		}
		if allSkipped {
			remCopy := updatedRem
			lastSkipped := createdTriggers[len(createdTriggers)-1]
			e.emitReminderChangedWithTrigger(&remCopy, &lastSkipped)
			e.emitStatusChanged()
		}
	}
}

func (e *Engine) reconcilePendingReminderTriggersLocked(ctx context.Context, now time.Time) {
	pending, err := e.store.ListIncompleteReminderTriggers()
	if err != nil || len(pending) == 0 {
		return
	}
	for _, tr := range pending {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		rem, found, remErr := e.store.GetReminder(tr.ReminderID)
		if remErr != nil {
			e.emitError(fmt.Sprintf("load reminder %s for trigger %s: %v", tr.ReminderID, tr.ID, remErr))
			continue
		}
		if !found || rem.Status == model.ReminderPaused || rem.Status == model.ReminderCancelled {
			if skipped, sErr := e.store.MarkReminderTriggerSkipped(tr.ID, "reminder_paused_or_cancelled"); sErr == nil {
				remCopy := rem
				if found {
					e.emitReminderChangedWithTrigger(&remCopy, &skipped)
				}
			}
			continue
		}
		e.finalizeReminderTriggerLocked(ctx, tr, rem, now)
	}
}

func (e *Engine) finalizeReminderTriggerLocked(ctx context.Context, tr model.ReminderTrigger, rem model.Reminder, now time.Time) {
	// Re-verify live reminder and trigger status before writing history,
	// executing external side effects, notifying, or enqueuing follow-ups.
	curRem, found, err := e.store.GetReminder(tr.ReminderID)
	if err != nil {
		e.emitError(fmt.Sprintf("recheck reminder %s: %v", tr.ReminderID, err))
		return
	}
	if !found || curRem.Status == model.ReminderPaused || curRem.Status == model.ReminderCancelled {
		if skipped, sErr := e.store.MarkReminderTriggerSkipped(tr.ID, "reminder_paused_or_cancelled"); sErr == nil && found {
			remCopy := curRem
			e.emitReminderChangedWithTrigger(&remCopy, &skipped)
		}
		return
	}
	if latestTr, trFound, trErr := e.store.GetReminderTrigger(tr.ID); trErr == nil && trFound {
		if latestTr.Status != model.ReminderTriggerRecorded {
			return
		}
		tr = latestTr
	}

	// Idempotent history write: verify by TriggerID before appending so a crash
	// between HistoryLog.AppendMessage and ConfirmReminderTrigger never duplicates.
	historyMsgID := strings.TrimSpace(tr.HistoryMsgID)
	var newlyAppended *model.HistoryMessage
	if e.history != nil && historyMsgID == "" {
		existing, exists, findErr := e.history.FindByTriggerID(tr.ID)
		if findErr != nil {
			e.emitError(fmt.Sprintf("verify reminder history %s: %v", tr.ID, findErr))
			return
		}
		if exists {
			historyMsgID = existing.ID
		} else {
			seg, _ := e.store.GetSegmentState()
			remMsg, appendErr := e.history.AppendMessage(model.HistoryMessage{
				Speaker:    model.SpeakerSystem,
				Kind:       model.MessageKindReminder,
				Text:       tr.ReminderText,
				SegmentID:  seg.SegmentID,
				ReminderID: tr.ReminderID,
				TriggerID:  tr.ID,
			})
			if appendErr != nil {
				e.emitError(fmt.Sprintf("append reminder history %s: %v", tr.ID, appendErr))
				return
			}
			historyMsgID = remMsg.ID
			newlyAppended = &remMsg
		}
	}

	if newlyAppended != nil {
		e.broadcast(model.Event{
			Kind:      model.EventMessageAdded,
			Timestamp: now.UTC(),
			Message:   newlyAppended,
		})
	}

	remCopy := curRem
	trSnapshot := tr
	trSnapshot.HistoryMsgID = historyMsgID

	// Deterministic fixed reminders default to NeedsInference=false and NEVER
	// enqueue QueueReminderFired or wake ACP (V2-33, V2-34). Only reminders that
	// explicitly opt into semantic follow-up atomically deduplicate & register
	// an async follow-up item BEFORE external notifier convergence so an external
	// delivery failure never drops the local follow-up.
	followUpQueueID := strings.TrimSpace(tr.FollowUpQueueID)
	if curRem.NeedsInference && !e.standalone {
		qItem, newlyEnqueued, qErr := e.store.EnqueueReminderFollowUpIdempotent(
			tr.ReminderID,
			tr.ID,
			reminderFiredPayload{
				ReminderID:  tr.ReminderID,
				TriggerID:   tr.ID,
				ScheduledAt: tr.ScheduledAt.UTC(),
				Text:        tr.ReminderText,
			},
			e.currentSegmentID(),
			e.driverEpoch.Load(),
		)
		if qErr != nil {
			if errors.Is(qErr, storage.ErrReminderTriggerSkipped) {
				return
			}
			// Leave trigger unconfirmed so a transient queue error never silently drops follow-up.
			e.emitError(fmt.Sprintf("enqueue reminder follow-up %s: %v", tr.ID, qErr))
			return
		}
		followUpQueueID = qItem.ID
		trSnapshot.FollowUpQueueID = followUpQueueID
		if newlyEnqueued {
			e.signalTurn()
		}
	}

	markUnverified := func(intentKey, detail string, emitNotif bool) {
		unverified, uErr := e.store.MarkReminderTriggerUnverified(
			tr.ID,
			historyMsgID,
			model.ReminderDeliveryPendingView,
			0,
			intentKey,
			detail,
		)
		if uErr != nil {
			if !errors.Is(uErr, storage.ErrReminderTriggerSkipped) {
				e.emitError(fmt.Sprintf("mark reminder trigger unverified %s: %v", tr.ID, uErr))
			}
			return
		}
		if emitNotif {
			trCopy := unverified
			if reachable := e.broadcastDeliverCount(model.Event{
				Kind:      model.EventReminderNotification,
				Timestamp: now.UTC(),
				Reminder:  &remCopy,
				Trigger:   &trCopy,
			}); reachable > 0 {
				if updated, dErr := e.store.RecordReminderTriggerDelivered(tr.ID, reachable); dErr == nil {
					unverified = updated
				}
			}
		}
		e.emitReminderChangedWithTrigger(&remCopy, &unverified)
		e.emitStatusChanged()
	}

	// Optional external side-effect path guarded by the 4-state WriteIntent ledger
	// scoped per trigger occurrence (tr.ID) so one unverified occurrence prevents
	// replay of that occurrence across crashes without permanently locking out
	// future occurrences of a recurring reminder (V2-35).
	intentOpID := "reminder:" + tr.ID
	intentKey := storage.WriteIntentKey("", "", intentOpID)
	writeIntentKey := strings.TrimSpace(tr.WriteIntentKey)
	existingIntent, hasIntent, intentErr := e.store.GetWriteIntent(intentKey)
	if intentErr != nil {
		e.emitError(fmt.Sprintf("check reminder write intent %s: %v", tr.ID, intentErr))
		return
	}
	if hasIntent && existingIntent.Status == model.WorkIntentDispatchedUnverified {
		markUnverified(
			existingIntent.Key,
			"external_side_effect_unverified: dispatched without confirmation before restart",
			false,
		)
		return
	}
	if hasIntent && existingIntent.Status == model.WorkIntentConfirmed {
		writeIntentKey = existingIntent.Key
	} else if e.reminderExternalNotifier != nil {
		rec, bErr := e.store.BeginWriteIntent(model.WriteIntentRecord{
			OpID:     intentOpID,
			TargetID: tr.ID,
			Action:   "reminder.external_notify",
		})
		if bErr != nil {
			if errors.Is(bErr, storage.ErrUnverifiedIntentExists) {
				blockingKey := ""
				if prior, ok, _ := e.store.HasUnverifiedIntentForTarget("reminder.external_notify", tr.ID); ok {
					blockingKey = prior.Key
				}
				markUnverified(
					blockingKey,
					"external_side_effect_unverified: blocked by prior unverified intent",
					true,
				)
				return
			}
			e.emitError(fmt.Sprintf("begin reminder write intent %s: %v", tr.ID, bErr))
			return
		}
		writeIntentKey = rec.Key
		if dErr := e.store.MarkWriteIntentDispatched(rec.Key); dErr != nil {
			e.emitError(fmt.Sprintf("mark reminder write intent dispatched %s: %v", tr.ID, dErr))
			return
		}
		notifyCtx := ctx
		if notifyCtx == nil {
			notifyCtx = context.Background()
		}
		evidence, extErr := e.reminderExternalNotifier(notifyCtx, trSnapshot)
		if extErr != nil {
			markUnverified(
				rec.Key,
				fmt.Sprintf("external_side_effect_unverified: %v", extErr),
				true,
			)
			return
		}
		_ = e.store.ConfirmWriteIntent(rec.Key, evidence)
	}

	// Commit confirmed state FIRST (guarded against concurrent pause/delete skip),
	// then broadcast EventReminderNotification carrying the final confirmed trigger
	// and upgrade delivery to "delivered" only if >=1 client actually received it (V2-46).
	confirmed, confirmErr := e.store.ConfirmReminderTrigger(
		tr.ID,
		historyMsgID,
		model.ReminderDeliveryPendingView,
		0,
		followUpQueueID,
		writeIntentKey,
		tr.Detail,
	)
	if confirmErr != nil {
		if !errors.Is(confirmErr, storage.ErrReminderTriggerSkipped) {
			e.emitError(fmt.Sprintf("confirm reminder trigger %s: %v", tr.ID, confirmErr))
		}
		return
	}

	notifTrig := confirmed
	if reachable := e.broadcastDeliverCount(model.Event{
		Kind:      model.EventReminderNotification,
		Timestamp: now.UTC(),
		Reminder:  &remCopy,
		Trigger:   &notifTrig,
	}); reachable > 0 {
		if delivered, dErr := e.store.RecordReminderTriggerDelivered(tr.ID, reachable); dErr == nil {
			confirmed = delivered
		}
	}

	e.emitReminderChangedWithTrigger(&remCopy, &confirmed)
	e.emitStatusChanged()
}

// reapIdleAgent closes the ACP subprocess after IdleReapMinutes of inactivity
// while keeping SegmentState.ACPSessionID intact for D39 restoration (D19),
// and enforces P3-02 independent idle process residency limits across segment slots (D146).
func (e *Engine) reapIdleAgent(now time.Time) {
	e.ReapIdleSegmentSlots(now)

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
	if !cfg.Dream.Enabled || e.isBusy() || e.Concurrency().ShouldDeferDream() {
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
	t, _, _, err := e.resolveReminderScheduleWithOptions(fireAt, when, cronExpr, "", "")
	return t, err
}

func (e *Engine) resolveReminderScheduleWithOptions(
	fireAt *time.Time,
	when string,
	cronExpr string,
	rawTZ string,
	rawPolicy model.ReminderMissedPolicy,
) (time.Time, string, model.ReminderMissedPolicy, error) {
	now := e.now()
	cronExpr = strings.TrimSpace(cronExpr)
	when = strings.TrimSpace(when)

	policy, ok := model.NormalizeReminderMissedPolicy(rawPolicy)
	if !ok {
		return time.Time{}, "", "", fmt.Errorf("invalid missed_policy %q (expected coalesce, skip, or catch_up)", rawPolicy)
	}

	tzName, loc, err := resolveReminderTimezone(rawTZ, now)
	if err != nil {
		return time.Time{}, "", "", err
	}
	nowInLoc := now.In(loc)

	if cronExpr != "" {
		if _, err := nextCronFireInLocation(cronExpr, nowInLoc, loc); err != nil {
			return time.Time{}, "", "", err
		}
	}

	if fireAt != nil && !fireAt.IsZero() {
		return *fireAt, tzName, policy, nil
	}
	if when != "" {
		t, err := parseReminderTime(when, nowInLoc)
		return t, tzName, policy, err
	}
	if cronExpr != "" {
		t, err := nextCronFireInLocation(cronExpr, nowInLoc, loc)
		return t, tzName, policy, err
	}
	return time.Time{}, "", "", errors.New("fire_at, when, or cron_expr is required")
}

var errReminderNotResumable = errors.New("core: reminder cannot be resumed from its current status")

func (e *Engine) resumeReminder(id string) (model.Reminder, bool, error) {
	rem, found, err := e.store.GetReminder(id)
	if err != nil {
		return model.Reminder{}, false, err
	}
	if !found {
		return model.Reminder{}, false, storage.ErrNotFound
	}
	switch rem.Status {
	case model.ReminderActive:
		return rem, false, nil
	case model.ReminderCancelled, model.ReminderFired, model.ReminderSatisfied:
		return model.Reminder{}, false, fmt.Errorf("%w (%s)", errReminderNotResumable, rem.Status)
	}
	now := e.now()
	loc := reminderLocation(rem, now.Location())
	rem.Status = model.ReminderActive
	if strings.TrimSpace(rem.CronExpr) != "" && (rem.FireAt.IsZero() || !rem.FireAt.After(now)) {
		nextFire, cronErr := nextCronFireInLocation(rem.CronExpr, now.In(loc), loc)
		if cronErr != nil {
			return model.Reminder{}, false, cronErr
		}
		rem.FireAt = nextFire.UTC()
	}
	if err := e.store.UpdateReminder(rem); err != nil {
		return model.Reminder{}, false, err
	}
	return rem, true, nil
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
	if loc == nil {
		loc = time.Local
	}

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
