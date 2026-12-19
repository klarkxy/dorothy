package core

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

const (
	defaultMissedGraceWindow = time.Minute
	maxCatchUpSlots          = 50
	maxCronStepIterations    = 10000
)

type cronSpecKind int

const (
	cronSpecDaily cronSpecKind = iota + 1
	cronSpecWeekdays
	cronSpecEvery
	cronSpecStandard5
)

type parsedCronSpec struct {
	kind   cronSpecKind
	hour   int
	minute int
	second int
	every  time.Duration

	minutes     [60]bool
	hours       [24]bool
	dom         [32]bool // 1..31
	months      [13]bool // 1..12
	dow         [7]bool  // 0=Sun..6=Sat
	domWildcard bool
	dowWildcard bool
}

func (s parsedCronSpec) matchesDay(t time.Time) bool {
	domMatch := s.dom[t.Day()]
	dowMatch := s.dow[int(t.Weekday())]
	switch {
	case s.domWildcard && s.dowWildcard:
		return true
	case s.domWildcard:
		return dowMatch
	case s.dowWildcard:
		return domMatch
	default:
		// Standard Vixie cron semantics: when both DOM and DOW are restricted,
		// either matching triggers the day.
		return domMatch || dowMatch
	}
}

// resolveReminderTimezone resolves an optional IANA timezone name into a
// persisted timezone label and *time.Location. Empty timezone uses now.Location().
func resolveReminderTimezone(rawTZ string, now time.Time) (string, *time.Location, error) {
	tz := strings.TrimSpace(rawTZ)
	if tz != "" {
		loc, err := time.LoadLocation(tz)
		if err != nil {
			return "", nil, fmt.Errorf("invalid timezone %q: %w", rawTZ, err)
		}
		return tz, loc, nil
	}
	loc := now.Location()
	if loc == nil {
		loc = time.Local
	}
	name := strings.TrimSpace(loc.String())
	if name != "" && name != "Local" {
		if _, err := time.LoadLocation(name); err == nil {
			return name, loc, nil
		}
	}
	return "", loc, nil
}

// reminderLocation returns the *time.Location bound to r, falling back to
// fallback (or time.Local) when r has no explicit IANA timezone.
func reminderLocation(r model.Reminder, fallback *time.Location) *time.Location {
	if tz := strings.TrimSpace(r.Timezone); tz != "" && tz != "Local" {
		if loc, err := time.LoadLocation(tz); err == nil {
			return loc
		}
	}
	if fallback != nil {
		return fallback
	}
	return time.Local
}

func parseCronSpec(expr string) (parsedCronSpec, error) {
	trimmed := strings.TrimSpace(expr)
	fields := strings.Fields(trimmed)
	if len(fields) == 2 {
		keyword := strings.ToLower(fields[0])
		arg := fields[1]
		switch keyword {
		case "daily", "weekdays":
			for _, layout := range []string{"15:04:05", "15:04"} {
				if parsed, err := time.Parse(layout, arg); err == nil {
					kind := cronSpecDaily
					if keyword == "weekdays" {
						kind = cronSpecWeekdays
					}
					return parsedCronSpec{
						kind:   kind,
						hour:   parsed.Hour(),
						minute: parsed.Minute(),
						second: parsed.Second(),
					}, nil
				}
			}
			return parsedCronSpec{}, fmt.Errorf("invalid %s time %q in cron_expr %q", keyword, arg, expr)
		case "every":
			dur, ok := parseRelativeDuration(arg)
			if !ok || dur <= 0 {
				return parsedCronSpec{}, fmt.Errorf("invalid interval %q in cron_expr %q", arg, expr)
			}
			return parsedCronSpec{
				kind:  cronSpecEvery,
				every: dur,
			}, nil
		default:
			return parsedCronSpec{}, fmt.Errorf("unsupported cron_expr %q (expected 'daily HH:MM', 'weekdays HH:MM', 'every <duration>', or 5-field cron)", expr)
		}
	}

	if len(fields) == 5 {
		spec := parsedCronSpec{kind: cronSpecStandard5}
		if err := parseCronField(fields[0], 0, 59, nil, func(v int) { spec.minutes[v] = true }); err != nil {
			return parsedCronSpec{}, fmt.Errorf("invalid minute field %q in cron_expr %q: %w", fields[0], expr, err)
		}
		if err := parseCronField(fields[1], 0, 23, nil, func(v int) { spec.hours[v] = true }); err != nil {
			return parsedCronSpec{}, fmt.Errorf("invalid hour field %q in cron_expr %q: %w", fields[1], expr, err)
		}
		spec.domWildcard = fields[2] == "*"
		if err := parseCronField(fields[2], 1, 31, nil, func(v int) { spec.dom[v] = true }); err != nil {
			return parsedCronSpec{}, fmt.Errorf("invalid day-of-month field %q in cron_expr %q: %w", fields[2], expr, err)
		}
		if err := parseCronField(fields[3], 1, 12, monthNames, func(v int) { spec.months[v] = true }); err != nil {
			return parsedCronSpec{}, fmt.Errorf("invalid month field %q in cron_expr %q: %w", fields[3], expr, err)
		}
		spec.dowWildcard = fields[4] == "*"
		if err := parseCronField(fields[4], 0, 7, weekdayNames, func(v int) {
			if v == 7 {
				v = 0
			}
			spec.dow[v] = true
		}); err != nil {
			return parsedCronSpec{}, fmt.Errorf("invalid day-of-week field %q in cron_expr %q: %w", fields[4], expr, err)
		}
		return spec, nil
	}

	return parsedCronSpec{}, fmt.Errorf("unsupported cron_expr %q (expected 'daily HH:MM', 'weekdays HH:MM', 'every <duration>', or 5-field cron)", expr)
}

var monthNames = map[string]int{
	"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
	"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
}

var weekdayNames = map[string]int{
	"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
}

func parseCronField(field string, minVal, maxVal int, names map[string]int, mark func(int)) error {
	if strings.TrimSpace(field) == "" {
		return errors.New("empty field")
	}
	parts := strings.Split(field, ",")
	matchedAny := false
	for _, part := range parts {
		part = strings.TrimSpace(strings.ToLower(part))
		if part == "" {
			return errors.New("empty list item")
		}
		step := 1
		rangeExpr := part
		if base, stepStr, hasSlash := strings.Cut(part, "/"); hasSlash {
			s, err := strconv.Atoi(stepStr)
			if err != nil || s <= 0 {
				return fmt.Errorf("invalid step %q", stepStr)
			}
			step = s
			rangeExpr = base
		}

		var start, end int
		switch {
		case rangeExpr == "*":
			start, end = minVal, maxVal
		case strings.Contains(rangeExpr, "-"):
			aStr, bStr, ok := strings.Cut(rangeExpr, "-")
			if !ok || strings.Contains(bStr, "-") {
				return fmt.Errorf("invalid range %q", rangeExpr)
			}
			a, err := parseCronAtom(aStr, minVal, maxVal, names)
			if err != nil {
				return err
			}
			b, err := parseCronAtom(bStr, minVal, maxVal, names)
			if err != nil {
				return err
			}
			if a > b {
				return fmt.Errorf("range start %d > end %d", a, b)
			}
			start, end = a, b
		default:
			v, err := parseCronAtom(rangeExpr, minVal, maxVal, names)
			if err != nil {
				return err
			}
			start = v
			if strings.Contains(part, "/") {
				end = maxVal
			} else {
				end = v
			}
		}

		for v := start; v <= end; v += step {
			mark(v)
			matchedAny = true
		}
	}
	if !matchedAny {
		return errors.New("field matched no values")
	}
	return nil
}

func parseCronAtom(tok string, minVal, maxVal int, names map[string]int) (int, error) {
	if names != nil {
		if v, ok := names[tok]; ok {
			return v, nil
		}
	}
	v, err := strconv.Atoi(tok)
	if err != nil {
		return 0, fmt.Errorf("invalid value %q", tok)
	}
	if v < minVal || v > maxVal {
		return 0, fmt.Errorf("value %d out of range [%d..%d]", v, minVal, maxVal)
	}
	return v, nil
}

// nextCronFire computes the next trigger time strictly after now using now's location.
// Supported expressions:
// - "daily HH:MM" or "daily HH:MM:SS"
// - "weekdays HH:MM" or "weekdays HH:MM:SS"
// - "every <duration>" (e.g. "every 30s", "every 5m", "every 2h", "every 1d")
// - Standard 5-field cron (e.g. "0 8 * * 1-5", "0 9 * * *")
func nextCronFire(expr string, now time.Time) (time.Time, error) {
	return nextCronFireInLocation(expr, now, now.Location())
}

func nextCronFireInLocation(expr string, after time.Time, loc *time.Location) (time.Time, error) {
	spec, err := parseCronSpec(expr)
	if err != nil {
		return time.Time{}, err
	}
	return spec.nextAfter(after, loc)
}

// resolveWallTimeOnDay builds (year, month, day, hour, minute, second) in loc.
// If the wall-clock time falls inside a spring-forward DST gap (where Go's
// time.Date rolls backwards before the transition), it advances forward to the
// first valid instant immediately after the DST gap (e.g. 03:00 EDT for 02:30).
func resolveWallTimeOnDay(year int, month time.Month, day, hour, minute, second int, loc *time.Location) time.Time {
	cand := time.Date(year, month, day, hour, minute, second, 0, loc)
	if cand.Hour() == hour && cand.Minute() == minute && cand.Second() == second {
		return cand
	}
	_, origOff := cand.Zone()
	lo := cand
	hi := cand.Add(3 * time.Hour)
	if _, hiOff := hi.In(loc).Zone(); hiOff <= origOff {
		return cand
	}
	for hi.Sub(lo) > time.Second {
		mid := lo.Add(hi.Sub(lo) / 2)
		if _, off := mid.In(loc).Zone(); off > origOff {
			hi = mid
		} else {
			lo = mid
		}
	}
	return hi.In(loc).Truncate(time.Second)
}

// nextTopOfHour advances t forward in exact elapsed time to the next :00 minute
// boundary in loc so DST spring-forward fallbacks never preserve a non-zero
// minute offset and skip valid top-of-hour slots like 03:00 EDT.
func nextTopOfHour(t time.Time, loc *time.Location) time.Time {
	step := time.Duration(60-t.Minute()) * time.Minute
	if step <= 0 {
		step = time.Hour
	}
	return t.Add(step).In(loc)
}

func (s parsedCronSpec) nextAfter(after time.Time, loc *time.Location) (time.Time, error) {
	if loc == nil {
		loc = after.Location()
		if loc == nil {
			loc = time.Local
		}
	}
	ref := after.In(loc)

	switch s.kind {
	case cronSpecEvery:
		return after.Add(s.every), nil

	case cronSpecDaily:
		for dayOffset := 0; dayOffset <= 2; dayOffset++ {
			dayRef := time.Date(ref.Year(), ref.Month(), ref.Day()+dayOffset, 12, 0, 0, 0, loc)
			cand := resolveWallTimeOnDay(dayRef.Year(), dayRef.Month(), dayRef.Day(), s.hour, s.minute, s.second, loc)
			if cand.After(ref) {
				return cand, nil
			}
		}
		return time.Time{}, errors.New("failed to advance daily schedule")

	case cronSpecWeekdays:
		for dayOffset := 0; dayOffset <= 7; dayOffset++ {
			dayRef := time.Date(ref.Year(), ref.Month(), ref.Day()+dayOffset, 12, 0, 0, 0, loc)
			wd := dayRef.Weekday()
			if wd < time.Monday || wd > time.Friday {
				continue
			}
			cand := resolveWallTimeOnDay(dayRef.Year(), dayRef.Month(), dayRef.Day(), s.hour, s.minute, s.second, loc)
			if cand.After(ref) {
				return cand, nil
			}
		}
		return time.Time{}, errors.New("failed to advance weekdays schedule")

	case cronSpecStandard5:
		// Advance strictly to the next whole minute boundary in exact elapsed time
		// so DST fall-back repeats remain strictly monotonic.
		rem := time.Duration(ref.Second())*time.Second + time.Duration(ref.Nanosecond())
		var t time.Time
		if rem == 0 {
			t = ref.Add(time.Minute)
		} else {
			t = ref.Add(time.Minute - rem)
		}
		t = t.In(loc)

		maxYear := ref.Year() + 8
		for t.Year() <= maxYear {
			if !s.months[int(t.Month())] {
				next := time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, loc)
				if !next.After(t) {
					next = nextTopOfHour(t, loc)
				}
				t = next
				continue
			}
			if !s.matchesDay(t) {
				next := time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
				if !next.After(t) {
					next = nextTopOfHour(t, loc)
				}
				t = next
				continue
			}
			if !s.hours[t.Hour()] {
				next := time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, loc)
				if !next.After(t) {
					next = nextTopOfHour(t, loc)
				}
				t = next
				continue
			}
			if !s.minutes[t.Minute()] {
				t = t.Add(time.Minute).In(loc)
				continue
			}
			return t, nil
		}
		return time.Time{}, errors.New("cron_expr matched no date within 8 years")

	default:
		return time.Time{}, errors.New("unrecognized cron specification")
	}
}

func missedGraceWindow(slot, nextSlot time.Time) time.Duration {
	grace := defaultMissedGraceWindow
	if !nextSlot.IsZero() && nextSlot.After(slot) {
		if half := nextSlot.Sub(slot) / 2; half > 0 && half < grace {
			grace = half
		}
	}
	return grace
}

// planReminderFire builds an atomic ReminderFirePlan for a due active reminder
// using its bound timezone and missed-window recovery policy (V2-34, V2-35).
func planReminderFire(r model.Reminder, now time.Time) (storage.ReminderFirePlan, error) {
	if r.Status != model.ReminderActive || r.FireAt.IsZero() || r.FireAt.After(now) {
		return storage.ReminderFirePlan{}, nil
	}

	policy, ok := model.NormalizeReminderMissedPolicy(r.MissedPolicy)
	if !ok {
		policy = model.ReminderMissedCoalesce
	}

	nowUTC := now.UTC()
	loc := reminderLocation(r, now.Location())
	cronExpr := strings.TrimSpace(r.CronExpr)

	// One-shot reminder.
	if cronExpr == "" {
		slotUTC := r.FireAt.UTC()
		if policy == model.ReminderMissedSkip && nowUTC.Sub(slotUTC) > defaultMissedGraceWindow {
			tr := model.ReminderTrigger{
				ID:            storage.ReminderTriggerID(r.ID, slotUTC),
				ReminderID:    r.ID,
				ReminderText:  r.Text,
				ScheduledAt:   slotUTC,
				FiredAt:       nowUTC,
				Status:        model.ReminderTriggerSkipped,
				MissedCount:   1,
				PolicyApplied: policy,
				Detail:        "missed_window_skipped",
			}
			return storage.ReminderFirePlan{
				ReminderID:     r.ID,
				ExpectedFireAt: r.FireAt.UTC(),
				NextStatus:     model.ReminderFired,
				NextFireAt:     r.FireAt.UTC(),
				Triggers:       []model.ReminderTrigger{tr},
			}, nil
		}

		tr := model.ReminderTrigger{
			ID:            storage.ReminderTriggerID(r.ID, slotUTC),
			ReminderID:    r.ID,
			ReminderText:  r.Text,
			ScheduledAt:   slotUTC,
			FiredAt:       nowUTC,
			Status:        model.ReminderTriggerRecorded,
			Delivery:      model.ReminderDeliveryPendingView,
			MissedCount:   1,
			PolicyApplied: policy,
		}
		return storage.ReminderFirePlan{
			ReminderID:     r.ID,
			ExpectedFireAt: r.FireAt.UTC(),
			NextStatus:     model.ReminderFired,
			NextFireAt:     r.FireAt.UTC(),
			LastFiredAt:    nowUTC,
			Triggers:       []model.ReminderTrigger{tr},
		}, nil
	}

	// Recurring reminder: compute all missed/due slots strictly anchored to r.FireAt.
	spec, err := parseCronSpec(cronExpr)
	if err != nil {
		return storage.ReminderFirePlan{}, err
	}

	firstSlot := r.FireAt.In(loc)
	var totalSlots int
	var lastDue time.Time
	var nextFuture time.Time
	var catchUpSlots []time.Time
	truncated := 0

	if spec.kind == cronSpecEvery {
		elapsed := now.Sub(firstSlot)
		steps := int64(elapsed / spec.every)
		totalSlots64 := steps + 1
		lastDue = firstSlot.Add(time.Duration(steps) * spec.every)
		nextFuture = firstSlot.Add(time.Duration(steps+1) * spec.every)
		if totalSlots64 > int64(maxCatchUpSlots) {
			truncated = int(totalSlots64 - int64(maxCatchUpSlots))
			totalSlots = int(totalSlots64)
			startIdx := totalSlots64 - int64(maxCatchUpSlots)
			catchUpSlots = make([]time.Time, 0, maxCatchUpSlots)
			for i := startIdx; i < totalSlots64; i++ {
				catchUpSlots = append(catchUpSlots, firstSlot.Add(time.Duration(i)*spec.every))
			}
		} else {
			totalSlots = int(totalSlots64)
			catchUpSlots = make([]time.Time, 0, totalSlots)
			for i := 0; i < totalSlots; i++ {
				catchUpSlots = append(catchUpSlots, firstSlot.Add(time.Duration(i)*spec.every))
			}
		}
	} else {
		cur := firstSlot
		for iter := 0; iter < maxCronStepIterations; iter++ {
			totalSlots++
			lastDue = cur
			if len(catchUpSlots) < maxCatchUpSlots {
				catchUpSlots = append(catchUpSlots, cur)
			} else {
				copy(catchUpSlots, catchUpSlots[1:])
				catchUpSlots[len(catchUpSlots)-1] = cur
				truncated++
			}
			nxt, nextErr := spec.nextAfter(cur, loc)
			if nextErr != nil {
				return storage.ReminderFirePlan{}, nextErr
			}
			if nxt.After(now) {
				nextFuture = nxt
				break
			}
			cur = nxt
		}
		if nextFuture.IsZero() {
			// Guard for extreme downtime gaps: jump cleanly to the next future slot.
			nxt, nextErr := spec.nextAfter(now, loc)
			if nextErr != nil {
				return storage.ReminderFirePlan{}, nextErr
			}
			nextFuture = nxt
		}
	}

	grace := missedGraceWindow(lastDue, nextFuture)
	plan := storage.ReminderFirePlan{
		ReminderID:     r.ID,
		ExpectedFireAt: r.FireAt.UTC(),
		NextStatus:     model.ReminderActive,
		NextFireAt:     nextFuture.UTC(),
	}

	switch policy {
	case model.ReminderMissedSkip:
		if now.Sub(lastDue) <= grace {
			detail := ""
			if totalSlots > 1 {
				detail = fmt.Sprintf("skipped %d earlier missed occurrences", totalSlots-1)
			}
			plan.LastFiredAt = nowUTC
			plan.Triggers = []model.ReminderTrigger{{
				ID:            storage.ReminderTriggerID(r.ID, lastDue.UTC()),
				ReminderID:    r.ID,
				ReminderText:  r.Text,
				ScheduledAt:   lastDue.UTC(),
				FiredAt:       nowUTC,
				Status:        model.ReminderTriggerRecorded,
				Delivery:      model.ReminderDeliveryPendingView,
				MissedCount:   1,
				PolicyApplied: policy,
				Detail:        detail,
			}}
		} else {
			plan.Triggers = []model.ReminderTrigger{{
				ID:            storage.ReminderTriggerID(r.ID, lastDue.UTC()),
				ReminderID:    r.ID,
				ReminderText:  r.Text,
				ScheduledAt:   lastDue.UTC(),
				FiredAt:       nowUTC,
				Status:        model.ReminderTriggerSkipped,
				MissedCount:   totalSlots,
				PolicyApplied: policy,
				Detail:        fmt.Sprintf("missed_window_skipped (%d missed)", totalSlots),
			}}
		}

	case model.ReminderMissedCatchUp:
		plan.LastFiredAt = nowUTC
		plan.Triggers = make([]model.ReminderTrigger, 0, len(catchUpSlots))
		for i, slot := range catchUpSlots {
			detail := ""
			if i == 0 && truncated > 0 {
				detail = fmt.Sprintf("catch_up capped at %d (%d older slots omitted)", maxCatchUpSlots, truncated)
			}
			plan.Triggers = append(plan.Triggers, model.ReminderTrigger{
				ID:            storage.ReminderTriggerID(r.ID, slot.UTC()),
				ReminderID:    r.ID,
				ReminderText:  r.Text,
				ScheduledAt:   slot.UTC(),
				FiredAt:       nowUTC,
				Status:        model.ReminderTriggerRecorded,
				Delivery:      model.ReminderDeliveryPendingView,
				MissedCount:   1,
				PolicyApplied: policy,
				Detail:        detail,
			})
		}

	default: // ReminderMissedCoalesce
		detail := ""
		if totalSlots > 1 {
			detail = fmt.Sprintf("coalesced %d missed occurrences (%s..%s)",
				totalSlots, firstSlot.UTC().Format(time.RFC3339), lastDue.UTC().Format(time.RFC3339))
		}
		plan.LastFiredAt = nowUTC
		plan.Triggers = []model.ReminderTrigger{{
			ID:            storage.ReminderTriggerID(r.ID, lastDue.UTC()),
			ReminderID:    r.ID,
			ReminderText:  r.Text,
			ScheduledAt:   lastDue.UTC(),
			FiredAt:       nowUTC,
			Status:        model.ReminderTriggerRecorded,
			Delivery:      model.ReminderDeliveryPendingView,
			MissedCount:   totalSlots,
			PolicyApplied: policy,
			Detail:        detail,
		}}
	}

	return plan, nil
}
