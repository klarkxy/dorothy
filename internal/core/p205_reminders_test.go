package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/storage"
)

type controllableClock struct {
	mu  sync.RWMutex
	now time.Time
}

func newControllableClock(initial time.Time) *controllableClock {
	return &controllableClock{now: initial}
}

func (c *controllableClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

func (c *controllableClock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

func (c *controllableClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestP205_ScheduleParsingTimezoneDSTAndDriftFree(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation Asia/Shanghai: %v", err)
	}
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("LoadLocation America/New_York: %v", err)
	}

	// Friday 2026-12-18 08:00 Asia/Shanghai -> next weekday is Monday 2026-12-21 08:00 Asia/Shanghai.
	fri0800 := time.Date(2026, 12, 18, 8, 0, 0, 0, shanghai)
	wantMon0800 := time.Date(2026, 12, 21, 8, 0, 0, 0, shanghai)
	for _, expr := range []string{"weekdays 08:00", "0 8 * * 1-5", "0 8 * * mon-fri"} {
		got, err := nextCronFireInLocation(expr, fri0800, shanghai)
		if err != nil {
			t.Fatalf("nextCronFireInLocation(%q): %v", expr, err)
		}
		if !got.Equal(wantMon0800) {
			t.Fatalf("nextCronFireInLocation(%q, Fri 08:00) = %v, want %v", expr, got, wantMon0800)
		}
	}

	// DST spring-forward in America/New_York (2026-03-08 02:00 EST -> 03:00 EDT):
	// Friday 2026-03-06 08:00 EST (UTC-5 = 13:00Z) -> Monday 2026-03-09 08:00 EDT (UTC-4 = 12:00Z).
	friBeforeDST := time.Date(2026, 3, 6, 8, 0, 0, 0, newYork)
	gotAfterDST, err := nextCronFireInLocation("0 8 * * 1-5", friBeforeDST, newYork)
	if err != nil {
		t.Fatalf("DST nextCronFireInLocation: %v", err)
	}
	wantAfterDST := time.Date(2026, 3, 9, 8, 0, 0, 0, newYork)
	if !gotAfterDST.Equal(wantAfterDST) || gotAfterDST.In(newYork).Hour() != 8 || gotAfterDST.UTC().Hour() != 12 {
		t.Fatalf("DST weekday 08:00 shifted: got=%v (local=%v, utc=%v) want=%v",
			gotAfterDST, gotAfterDST.In(newYork), gotAfterDST.UTC(), wantAfterDST)
	}

	// Invalid cron expressions must return an error.
	for _, bad := range []string{"", "weekly 08:00", "every -5m", "99 8 * * *", "0 8 31 2 *"} {
		if _, err := nextCronFireInLocation(bad, fri0800, shanghai); err == nil {
			t.Errorf("expected error for invalid cron_expr %q", bad)
		}
	}

	// Drift-free slot progression for "every 1h": scheduled at 08:00, scanned at 10:23 -> next is 11:00 (not 11:23).
	rem := model.Reminder{
		ID:           "r1",
		Text:         "每小时喝水",
		FireAt:       time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC),
		CronExpr:     "every 1h",
		Timezone:     "UTC",
		MissedPolicy: model.ReminderMissedCoalesce,
		Status:       model.ReminderActive,
	}
	plan, err := planReminderFire(rem, time.Date(2026, 12, 18, 10, 23, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("planReminderFire: %v", err)
	}
	wantNext := time.Date(2026, 12, 18, 11, 0, 0, 0, time.UTC)
	if !plan.NextFireAt.Equal(wantNext) {
		t.Fatalf("expected drift-free NextFireAt=%v, got %v", wantNext, plan.NextFireAt)
	}
	if len(plan.Triggers) != 1 || plan.Triggers[0].MissedCount != 3 || !plan.Triggers[0].ScheduledAt.Equal(time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("expected 1 coalesced trigger for 10:00 (missed=3), got %+v", plan.Triggers)
	}
}

// TestP205_V233_NoAgentLeaveMessageReminderSettingsAndRestart verifies V2-33:
// Fresh environment with no configured Agent -> start, leave a message, add a
// reminder, inspect settings/history/manage reminders, stop and restart across
// midnight -> master message recorded once & marked pending, reminder fires with
// zero inference calls.
func TestP205_V233_NoAgentLeaveMessageReminderSettingsAndRestart(t *testing.T) {
	dataDir := t.TempDir()
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	clock := newControllableClock(time.Date(2026, 12, 18, 23, 50, 0, 0, shanghai))

	var acpStartAttempts atomic.Int32
	var promptCalls atomic.Int32

	makeFactory := func() func() acpclient.SessionRunner {
		return func() acpclient.SessionRunner {
			f := &p204FakeFactory{
				onStart: func(c *p204FakeClient, opts acpclient.StartOptions) error {
					acpStartAttempts.Add(1)
					return errors.New("no agent configured")
				},
				onPrompt: func(ctx context.Context, c *p204FakeClient, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
					promptCalls.Add(1)
					return "end_turn", nil
				},
			}
			return f.New()
		}
	}

	newEng := func() *Engine {
		cfg := model.DefaultConfig(dataDir)
		cfg.Dream.Enabled = false
		eng, err := NewEngine(EngineOptions{
			Config:            cfg,
			NewACPClient:      makeFactory(),
			Browser:           &fakeBrowser{},
			SchedulerInterval: time.Hour,
			Now:               clock.Now,
			DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
		})
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		if err := eng.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		return eng
	}

	eng1 := newEng()
	info1 := eng1.IPCInfo()

	// 1. Leave a master message with no agent available.
	if err := eng1.Send(model.Command{Kind: model.CmdSendMessage, Text: "无模型时的留言"}); err != nil {
		t.Fatalf("CmdSendMessage: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for eng1.Snapshot().Status.WaitingQueue < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("expected master message parked in waiting_driver, status=%+v", eng1.Snapshot().Status)
		}
		time.Sleep(15 * time.Millisecond)
	}

	// 2. Open settings, query history, and create/manage reminders with zero inference.
	resp, raw := ipcDo(t, info1, http.MethodGet, "/v1/config", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/config status=%d body=%s", resp.StatusCode, string(raw))
	}
	var cfgView model.ConfigView
	if err := json.Unmarshal(raw, &cfgView); err != nil {
		t.Fatalf("unmarshal config view: %v", err)
	}
	if cfgView.ModelAvailable {
		t.Fatalf("expected ModelAvailable=false with no agent, got true")
	}

	// Schedule reminder across midnight (2026-12-19 00:05 Asia/Shanghai).
	resp, raw = ipcDo(t, info1, http.MethodPost, "/v1/reminders", model.ReminderAddRequest{
		Text:     "跨日无模型提醒",
		When:     "2026-12-19 00:05",
		Timezone: "Asia/Shanghai",
	}, true)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/reminders status=%d body=%s", resp.StatusCode, string(raw))
	}
	var createdRem model.Reminder
	if err := json.Unmarshal(raw, &createdRem); err != nil {
		t.Fatalf("unmarshal reminder: %v", err)
	}

	// Pause and resume reminder to confirm management works without any model.
	if resp, _ := ipcDo(t, info1, http.MethodPost, "/v1/reminders/"+createdRem.ID+"/pause", nil, true); resp.StatusCode != http.StatusOK {
		t.Fatalf("pause reminder status=%d", resp.StatusCode)
	}
	if resp, _ := ipcDo(t, info1, http.MethodPost, "/v1/reminders/"+createdRem.ID+"/resume", nil, true); resp.StatusCode != http.StatusOK {
		t.Fatalf("resume reminder status=%d", resp.StatusCode)
	}

	if err := eng1.Close(); err != nil {
		t.Fatalf("eng1.Close: %v", err)
	}

	// 3. Advance clock across midnight past reminder time and restart Core.
	clock.Set(time.Date(2026, 12, 19, 0, 5, 0, 0, shanghai))

	eng2 := newEng()
	defer func() { _ = eng2.Close() }()
	info2 := eng2.IPCInfo()

	// Wait for non-standalone startup's auto-resume check on the parked master
	// message to settle back into waiting_driver (no agent configured).
	deadline = time.Now().Add(3 * time.Second)
	for eng2.Snapshot().Status.WaitingQueue < 1 || eng2.Snapshot().Status.Busy {
		if time.Now().After(deadline) {
			t.Fatalf("expected original master message re-parked in waiting_driver=1, got %+v", eng2.Snapshot().Status)
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Verify startup recovery fired the reminder deterministically with ZERO inference calls.
	if promptCalls.Load() != 0 {
		t.Fatalf("expected 0 inference prompt calls, got %d", promptCalls.Load())
	}

	// Firing another deterministic reminder after restart must make ZERO ACP start attempts.
	startsAfterSettle := acpStartAttempts.Load()
	resp, raw = ipcDo(t, info2, http.MethodPost, "/v1/reminders", model.ReminderAddRequest{
		Text:     "重启后二次无模型提醒",
		When:     "+5m",
		Timezone: "Asia/Shanghai",
	}, true)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/reminders (2) status=%d body=%s", resp.StatusCode, string(raw))
	}
	clock.Advance(5 * time.Minute)
	eng2.runSchedulerTick(context.Background())
	if acpStartAttempts.Load() != startsAfterSettle || promptCalls.Load() != 0 {
		t.Fatalf("deterministic reminder must not start ACP or run inference: starts before=%d after=%d prompts=%d",
			startsAfterSettle, acpStartAttempts.Load(), promptCalls.Load())
	}

	snap := eng2.Snapshot()
	if snap.Status.WaitingQueue != 1 {
		t.Fatalf("expected original master message still marked waiting_driver=1, got %+v", snap.Status)
	}
	if snap.Status.PendingViewReminders != 2 {
		t.Fatalf("expected PendingViewReminders=2 after offline firings, got %d", snap.Status.PendingViewReminders)
	}

	// Check history: 1 master message (2026-12-18#001) + 1 reminder (2026-12-19#001), 0 error cards.
	resp, raw = ipcDo(t, info2, http.MethodGet, "/v1/history/recent?limit=20", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/history/recent status=%d", resp.StatusCode)
	}
	var msgs []model.HistoryMessage
	if err := json.Unmarshal(raw, &msgs); err != nil {
		t.Fatalf("unmarshal history: %v", err)
	}
	masterHits, remHits, errHits := 0, 0, 0
	for _, m := range msgs {
		switch {
		case m.Speaker == model.SpeakerMaster && m.Text == "无模型时的留言":
			masterHits++
			if !strings.HasPrefix(m.ID, "2026-12-18#") {
				t.Errorf("expected master msg dated 2026-12-18, got %q", m.ID)
			}
		case m.Kind == model.MessageKindReminder && m.Text == "跨日无模型提醒":
			remHits++
			if !strings.HasPrefix(m.ID, "2026-12-19#") {
				t.Errorf("expected cross-midnight reminder dated 2026-12-19, got %q", m.ID)
			}
		case m.Kind == model.MessageKindError:
			errHits++
		}
	}
	if masterHits != 1 || remHits != 1 || errHits != 0 {
		t.Fatalf("unexpected history counts: master=%d reminder=%d error=%d msgs=%+v", masterHits, remHits, errHits, msgs)
	}
}

// TestP205_V234_Weekday0800ThreeWayComparisonAndEarlyCancel verifies V2-34:
// Weekday 08:00 fixed reminder tested across (1) no model, (2) connected model,
// (3) busy/blocked Agent, plus (4) early cancel/pause control group.
func TestP205_V234_Weekday0800ThreeWayComparisonAndEarlyCancel(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}

	type groupResult struct {
		promptsDuringFire int
		notifications     int
		historyReminders  int
		triggers          int
		nextFireAt        time.Time
		elapsed           time.Duration
	}

	runGroup := func(name string, mode string) groupResult {
		t.Helper()
		dataDir := t.TempDir()
		cfg := model.DefaultConfig(dataDir)
		cfg.Dream.Enabled = false

		// Start Friday 2026-12-18 07:55 Asia/Shanghai.
		clock := newControllableClock(time.Date(2026, 12, 18, 7, 55, 0, 0, shanghai))

		promptEntered := make(chan struct{}, 1)
		releaseBlocked := make(chan struct{})
		var releaseOnce sync.Once
		cleanupRelease := func() { releaseOnce.Do(func() { close(releaseBlocked) }) }

		var promptCount atomic.Int32
		factory := &p204FakeFactory{
			onStart: func(c *p204FakeClient, opts acpclient.StartOptions) error {
				if mode == "no_model" {
					return errors.New("no model configured")
				}
				return nil
			},
			onPrompt: func(ctx context.Context, c *p204FakeClient, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
				promptCount.Add(1)
				if mode == "busy" {
					select {
					case promptEntered <- struct{}{}:
					default:
					}
					select {
					case <-ctx.Done():
						return "cancelled", ctx.Err()
					case <-releaseBlocked:
					}
				}
				if onEvent != nil {
					onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "已收到"})
				}
				return "end_turn", nil
			},
		}

		eng, err := NewEngine(EngineOptions{
			Config:            cfg,
			NewACPClient:      factory.New,
			Browser:           &fakeBrowser{},
			SchedulerInterval: time.Hour,
			Now:               clock.Now,
		})
		if err != nil {
			t.Fatalf("[%s] NewEngine: %v", name, err)
		}
		if err := eng.Start(context.Background()); err != nil {
			t.Fatalf("[%s] Start: %v", name, err)
		}
		defer func() {
			cleanupRelease()
			_ = eng.Close()
		}()

		evCh, unsub := eng.Subscribe()
		defer unsub()

		switch mode {
		case "connected":
			// Warm up and verify ACP is live before the reminder fires.
			if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "早上好"}); err != nil {
				t.Fatalf("[%s] warmup Send: %v", name, err)
			}
			waitForEvent(t, evCh, 3*time.Second, func(ev model.Event) bool {
				return ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerDot
			})
		case "busy":
			// Block turnWorkerLoop inside a long-running ACP prompt.
			if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "运行耗时分析"}); err != nil {
				t.Fatalf("[%s] busy Send: %v", name, err)
			}
			select {
			case <-promptEntered:
			case <-time.After(3 * time.Second):
				t.Fatalf("[%s] timed out waiting for busy prompt", name)
			}
		}

		// Schedule weekday 08:00 fixed reminder in Asia/Shanghai.
		resp, raw := ipcDo(t, eng.IPCInfo(), http.MethodPost, "/v1/reminders", model.ReminderAddRequest{
			Text:     "工作日早八点站会",
			CronExpr: "0 8 * * 1-5",
			Timezone: "Asia/Shanghai",
		}, true)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("[%s] add reminder status=%d body=%s", name, resp.StatusCode, string(raw))
		}
		var added model.Reminder
		_ = json.Unmarshal(raw, &added)

		if mode == "early_cancel" {
			if resp, _ := ipcDo(t, eng.IPCInfo(), http.MethodPost, "/v1/reminders/"+added.ID+"/delete", nil, true); resp.StatusCode != http.StatusOK {
				t.Fatalf("[%s] delete reminder status=%d", name, resp.StatusCode)
			}
		}

		promptsBefore := int(promptCount.Load())
		// Advance to Friday 08:00:00 Asia/Shanghai and trigger scheduler tick.
		clock.Set(time.Date(2026, 12, 18, 8, 0, 0, 0, shanghai))
		start := time.Now()
		eng.runSchedulerTick(context.Background())
		elapsed := time.Since(start)

		// Drain buffered events without blocking.
		notifs := 0
		drainDeadline := time.After(120 * time.Millisecond)
	drain:
		for {
			select {
			case ev := <-evCh:
				if ev.Kind == model.EventReminderNotification && ev.Reminder != nil && ev.Reminder.ID == added.ID {
					if ev.Trigger == nil || ev.Trigger.Status != model.ReminderTriggerConfirmed {
						t.Errorf("[%s] expected notification trigger status=confirmed, got %+v", name, ev.Trigger)
					}
					notifs++
				}
			case <-drainDeadline:
				break drain
			}
		}

		snap := eng.Snapshot()
		histReminders := 0
		for _, m := range snap.Messages {
			if m.Kind == model.MessageKindReminder && m.ReminderID == added.ID {
				histReminders++
			}
		}
		trigs, _ := eng.store.ListReminderTriggers(added.ID, false)
		remAfter, _, _ := eng.store.GetReminder(added.ID)

		return groupResult{
			promptsDuringFire: int(promptCount.Load()) - promptsBefore,
			notifications:     notifs,
			historyReminders:  histReminders,
			triggers:          len(trigs),
			nextFireAt:        remAfter.FireAt,
			elapsed:           elapsed,
		}
	}

	wantMon0800 := time.Date(2026, 12, 21, 8, 0, 0, 0, shanghai)
	for _, mode := range []string{"no_model", "connected", "busy"} {
		res := runGroup(mode, mode)
		if res.promptsDuringFire != 0 {
			t.Errorf("[%s] expected 0 inference prompts for fixed reminder, got %d", mode, res.promptsDuringFire)
		}
		if res.notifications != 1 {
			t.Errorf("[%s] expected 1 notification, got %d", mode, res.notifications)
		}
		if res.historyReminders != 1 {
			t.Errorf("[%s] expected 1 history reminder message, got %d", mode, res.historyReminders)
		}
		if res.triggers != 1 {
			t.Errorf("[%s] expected 1 durable trigger record, got %d", mode, res.triggers)
		}
		if !res.nextFireAt.Equal(wantMon0800) {
			t.Errorf("[%s] expected nextFireAt=%v (Monday 08:00 CST), got %v", mode, wantMon0800, res.nextFireAt.In(shanghai))
		}
		if mode == "busy" && res.elapsed > 500*time.Millisecond {
			t.Errorf("[busy] reminder waited on busy turn: elapsed=%v", res.elapsed)
		}
	}

	// Early cancel control group: zero notifications, zero history, zero triggers, zero prompts.
	cancelled := runGroup("early_cancel", "early_cancel")
	if cancelled.notifications != 0 || cancelled.historyReminders != 0 || cancelled.triggers != 0 || cancelled.promptsDuringFire != 0 {
		t.Fatalf("early_cancel control group leaked firing: %+v", cancelled)
	}
}

// TestP205_CancelQueuedFollowUpPreventsInference verifies that pausing or deleting
// a NeedsInference reminder while its follow-up is queued immediately cancels the
// follow-up and never calls deliverTurn.
func TestP205_CancelQueuedFollowUpPreventsInference(t *testing.T) {
	dataDir := t.TempDir()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	clock := newControllableClock(time.Date(2026, 12, 18, 7, 59, 0, 0, time.UTC))

	promptEntered := make(chan struct{}, 1)
	releaseBlocked := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseBlocked) }) }
	var reminderPromptSeen atomic.Bool

	factory := &p204FakeFactory{
		onPrompt: func(ctx context.Context, c *p204FakeClient, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
			if strings.Contains(text, "[internal-reminder]") {
				reminderPromptSeen.Store(true)
			}
			if strings.Contains(text, "占位长轮次") {
				select {
				case promptEntered <- struct{}{}:
				default:
				}
				<-releaseBlocked
			}
			if onEvent != nil {
				onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "ok"})
			}
			return "end_turn", nil
		},
	}

	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		NewACPClient:      factory.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: time.Hour,
		Now:               clock.Now,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		release()
		_ = eng.Close()
	}()

	// Block turnWorkerLoop with a master turn.
	if err := eng.Send(model.Command{Kind: model.CmdSendMessage, Text: "占位长轮次"}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	<-promptEntered

	// Create a NeedsInference reminder, fire it while worker is blocked, then delete it before worker unblocks.
	fireAt := time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)
	if err := eng.Send(model.Command{
		Kind:           model.CmdAddReminder,
		Text:           "需推理提醒",
		FireAt:         &fireAt,
		NeedsInference: true,
	}); err != nil {
		t.Fatalf("CmdAddReminder: %v", err)
	}
	remID := eng.Snapshot().Reminders[0].ID

	clock.Set(fireAt)
	eng.runSchedulerTick(context.Background())

	// Delete reminder before turnWorkerLoop claims the queued follow-up.
	if err := eng.Send(model.Command{Kind: model.CmdDeleteReminder, TargetID: remID}); err != nil {
		t.Fatalf("CmdDeleteReminder: %v", err)
	}

	// Unblock worker and verify the cancelled follow-up never reached Prompt.
	release()
	deadline := time.Now().Add(3 * time.Second)
	for eng.Snapshot().Status.Busy {
		if time.Now().After(deadline) {
			t.Fatal("engine remained busy after unblocking placeholder turn")
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(80 * time.Millisecond)
	if reminderPromptSeen.Load() {
		t.Fatal("cancelled reminder follow-up must not execute deliverTurn")
	}
}

// TestP205_V235_MissedPoliciesAndCrashRecovery verifies V2-35:
// 1. Multi-slot downtime recovery under coalesce, catch_up, and skip policies.
// 2. Crash after CommitReminderFire (before history) -> recovered once, no duplicates.
// 3. Crash after HistoryLog append (before ConfirmReminderTrigger) -> reconciled without duplicating history.
// 4. Unverified external side effect recorded explicitly and never blindly replayed on restart.
func TestP205_V235_MissedPoliciesAndCrashRecovery(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}

	t.Run("missed_policies_across_multiple_slots", func(t *testing.T) {
		dataDir := t.TempDir()
		// Create reminders on Thu 2026-12-17 20:00 CST -> first due slot is Fri 2026-12-18 08:00 CST.
		clock := newControllableClock(time.Date(2026, 12, 17, 20, 0, 0, 0, shanghai))

		boot := func() *Engine {
			cfg := model.DefaultConfig(dataDir)
			cfg.Dream.Enabled = false
			eng, err := NewEngine(EngineOptions{
				Config:            cfg,
				Browser:           &fakeBrowser{},
				SchedulerInterval: time.Hour,
				Now:               clock.Now,
				DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
			})
			if err != nil {
				t.Fatalf("NewEngine: %v", err)
			}
			if err := eng.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			return eng
		}

		eng1 := boot()
		addPolicyRem := func(text string, policy model.ReminderMissedPolicy) model.Reminder {
			resp, raw := ipcDo(t, eng1.IPCInfo(), http.MethodPost, "/v1/reminders", model.ReminderAddRequest{
				Text:         text,
				CronExpr:     "weekdays 08:00",
				Timezone:     "Asia/Shanghai",
				MissedPolicy: policy,
			}, true)
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("add %s status=%d body=%s", policy, resp.StatusCode, string(raw))
			}
			var r model.Reminder
			_ = json.Unmarshal(raw, &r)
			return r
		}

		rCoalesce := addPolicyRem("合并提醒", model.ReminderMissedCoalesce)
		rCatchUp := addPolicyRem("补发提醒", model.ReminderMissedCatchUp)
		rSkip := addPolicyRem("跳过提醒", model.ReminderMissedSkip)
		_ = eng1.Close()

		// Simulate downtime across 3 weekday 08:00 slots: Fri 12-18, Mon 12-21, Tue 12-22.
		// Restart at Tue 2026-12-22 09:30 Asia/Shanghai.
		clock.Set(time.Date(2026, 12, 22, 9, 30, 0, 0, shanghai))
		eng2 := boot()

		wantWed0800 := time.Date(2026, 12, 23, 8, 0, 0, 0, shanghai)

		// Verify coalesce: 1 confirmed trigger (Tue 08:00, missed=3), 1 history msg, next Wed 08:00.
		trCoal, _ := eng2.store.ListReminderTriggers(rCoalesce.ID, false)
		remCoal, _, _ := eng2.store.GetReminder(rCoalesce.ID)
		if len(trCoal) != 1 || trCoal[0].Status != model.ReminderTriggerConfirmed || trCoal[0].MissedCount != 3 {
			t.Fatalf("coalesce triggers mismatch: %+v", trCoal)
		}
		if !remCoal.FireAt.Equal(wantWed0800) {
			t.Fatalf("coalesce next FireAt=%v, want %v", remCoal.FireAt.In(shanghai), wantWed0800)
		}

		// Verify catch_up: 3 confirmed triggers (Fri, Mon, Tue), 3 history msgs, next Wed 08:00.
		trCatch, _ := eng2.store.ListReminderTriggers(rCatchUp.ID, false)
		remCatch, _, _ := eng2.store.GetReminder(rCatchUp.ID)
		if len(trCatch) != 3 {
			t.Fatalf("catch_up expected 3 triggers, got %d: %+v", len(trCatch), trCatch)
		}
		for i, tr := range trCatch {
			if tr.Status != model.ReminderTriggerConfirmed || tr.HistoryMsgID == "" {
				t.Fatalf("catch_up trigger[%d] not confirmed: %+v", i, tr)
			}
		}
		if !remCatch.FireAt.Equal(wantWed0800) {
			t.Fatalf("catch_up next FireAt=%v, want %v", remCatch.FireAt.In(shanghai), wantWed0800)
		}

		// Verify skip: 1 skipped trigger (missed=3, empty Delivery, 409 on ack), 0 history msgs, next Wed 08:00.
		trSkip, _ := eng2.store.ListReminderTriggers(rSkip.ID, false)
		remSkip, _, _ := eng2.store.GetReminder(rSkip.ID)
		if len(trSkip) != 1 || trSkip[0].Status != model.ReminderTriggerSkipped || trSkip[0].MissedCount != 3 || trSkip[0].Delivery != "" {
			t.Fatalf("skip triggers mismatch: %+v", trSkip)
		}
		if resp, _ := ipcDo(t, eng2.IPCInfo(), http.MethodPost, "/v1/reminders/triggers/"+trSkip[0].ID+"/ack", nil, true); resp.StatusCode != http.StatusConflict {
			t.Fatalf("acking skipped trigger must return 409, got %d", resp.StatusCode)
		}
		if !remSkip.FireAt.Equal(wantWed0800) {
			t.Fatalf("skip next FireAt=%v, want %v", remSkip.FireAt.In(shanghai), wantWed0800)
		}

		countHistory := func(eng *Engine, remID string) int {
			n := 0
			for _, m := range eng.Snapshot().Messages {
				if m.Kind == model.MessageKindReminder && m.ReminderID == remID {
					n++
				}
			}
			return n
		}
		if got := countHistory(eng2, rCoalesce.ID); got != 1 {
			t.Fatalf("coalesce history count=%d, want 1", got)
		}
		if got := countHistory(eng2, rCatchUp.ID); got != 3 {
			t.Fatalf("catch_up history count=%d, want 3", got)
		}
		if got := countHistory(eng2, rSkip.ID); got != 0 {
			t.Fatalf("skip history count=%d, want 0", got)
		}
		_ = eng2.Close()

		// Restart a second time 5 minutes later -> zero duplicate history or triggers!
		clock.Advance(5 * time.Minute)
		eng3 := boot()
		defer func() { _ = eng3.Close() }()
		if got := countHistory(eng3, rCoalesce.ID); got != 1 {
			t.Fatalf("coalesce duplicated on restart: %d", got)
		}
		if got := countHistory(eng3, rCatchUp.ID); got != 3 {
			t.Fatalf("catch_up duplicated on restart: %d", got)
		}
		if got := countHistory(eng3, rSkip.ID); got != 0 {
			t.Fatalf("skip leaked on restart: %d", got)
		}
	})

	t.Run("crash_after_commit_before_history_and_after_history_before_confirm", func(t *testing.T) {
		dataDir := t.TempDir()
		slot1 := time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)
		slot2 := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
		clock := newControllableClock(slot1)

		st, err := storage.Open(dataDir + "/dorothy.db")
		if err != nil {
			t.Fatalf("storage.Open: %v", err)
		}
		st.SetNowFunc(clock.Now)
		hist, err := storage.NewHistoryLogWithNow(dataDir+"/history", clock.Now)
		if err != nil {
			t.Fatalf("NewHistoryLogWithNow: %v", err)
		}

		// Case A: Crash AFTER CommitReminderFire (Recorded), BEFORE HistoryLog write.
		remA, _ := st.AddReminderWithOptions(model.Reminder{Text: "崩溃前已登记未写历史", FireAt: slot1})
		trigAID := storage.ReminderTriggerID(remA.ID, slot1)
		if _, _, ok, err := st.CommitReminderFire(storage.ReminderFirePlan{
			ReminderID:     remA.ID,
			ExpectedFireAt: slot1,
			NextStatus:     model.ReminderFired,
			NextFireAt:     slot1,
			LastFiredAt:    slot1,
			Triggers: []model.ReminderTrigger{{
				ID:           trigAID,
				ReminderID:   remA.ID,
				ReminderText: remA.Text,
				ScheduledAt:  slot1,
				FiredAt:      slot1,
				Status:       model.ReminderTriggerRecorded,
				Delivery:     model.ReminderDeliveryPendingView,
				MissedCount:  1,
			}},
		}); err != nil || !ok {
			t.Fatalf("seed remA commit: ok=%v err=%v", ok, err)
		}

		// Case B: Crash AFTER HistoryLog write, BEFORE ConfirmReminderTrigger.
		remB, _ := st.AddReminderWithOptions(model.Reminder{Text: "崩溃前已写历史未确认账本", FireAt: slot2})
		trigBID := storage.ReminderTriggerID(remB.ID, slot2)
		if _, _, ok, err := st.CommitReminderFire(storage.ReminderFirePlan{
			ReminderID:     remB.ID,
			ExpectedFireAt: slot2,
			NextStatus:     model.ReminderFired,
			NextFireAt:     slot2,
			LastFiredAt:    slot2,
			Triggers: []model.ReminderTrigger{{
				ID:           trigBID,
				ReminderID:   remB.ID,
				ReminderText: remB.Text,
				ScheduledAt:  slot2,
				FiredAt:      slot2,
				Status:       model.ReminderTriggerRecorded,
				Delivery:     model.ReminderDeliveryPendingView,
				MissedCount:  1,
			}},
		}); err != nil || !ok {
			t.Fatalf("seed remB commit: ok=%v err=%v", ok, err)
		}
		preWrittenMsg, err := hist.AppendMessage(model.HistoryMessage{
			Speaker:    model.SpeakerSystem,
			Kind:       model.MessageKindReminder,
			Text:       remB.Text,
			ReminderID: remB.ID,
			TriggerID:  trigBID,
		})
		if err != nil {
			t.Fatalf("seed preWrittenMsg: %v", err)
		}
		_ = st.Close()

		// Boot Engine -> startup reconciliation must finish A (1 write) and confirm B (0 duplicate writes).
		cfg := model.DefaultConfig(dataDir)
		cfg.Dream.Enabled = false
		eng, err := NewEngine(EngineOptions{
			Config:            cfg,
			Browser:           &fakeBrowser{},
			SchedulerInterval: time.Hour,
			Now:               clock.Now,
			DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
		})
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		if err := eng.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = eng.Close() }()

		trA, okA, _ := eng.store.GetReminderTrigger(trigAID)
		trB, okB, _ := eng.store.GetReminderTrigger(trigBID)
		if !okA || trA.Status != model.ReminderTriggerConfirmed || trA.HistoryMsgID == "" || trA.Delivery != model.ReminderDeliveryPendingView {
			t.Fatalf("unexpected recovered trA: ok=%v tr=%+v", okA, trA)
		}
		if !okB || trB.Status != model.ReminderTriggerConfirmed || trB.HistoryMsgID != preWrittenMsg.ID {
			t.Fatalf("unexpected recovered trB (expected reuse of %q): ok=%v tr=%+v", preWrittenMsg.ID, okB, trB)
		}

		// Verify exactly 1 history message each for remA and remB.
		countA, countB := 0, 0
		for _, m := range eng.Snapshot().Messages {
			if m.ReminderID == remA.ID {
				countA++
			}
			if m.ReminderID == remB.ID {
				countB++
			}
		}
		if countA != 1 || countB != 1 {
			t.Fatalf("expected exactly 1 history msg each, got A=%d B=%d", countA, countB)
		}
	})

	t.Run("unverified_external_side_effect_recorded_and_not_replayed", func(t *testing.T) {
		dataDir := t.TempDir()
		clock := newControllableClock(time.Date(2026, 12, 18, 7, 55, 0, 0, time.UTC))
		var extCalls atomic.Int32

		boot := func() *Engine {
			cfg := model.DefaultConfig(dataDir)
			cfg.Dream.Enabled = false
			eng, err := NewEngine(EngineOptions{
				Config:            cfg,
				Browser:           &fakeBrowser{},
				SchedulerInterval: time.Hour,
				Now:               clock.Now,
				DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
				ReminderExternalNotifier: func(ctx context.Context, tr model.ReminderTrigger) (string, error) {
					extCalls.Add(1)
					return "", errors.New("webhook connection reset after send")
				},
			})
			if err != nil {
				t.Fatalf("NewEngine: %v", err)
			}
			if err := eng.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			return eng
		}

		eng1 := boot()
		fireAt := time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)
		if err := eng1.Send(model.Command{Kind: model.CmdAddReminder, Text: "外部推送提醒", FireAt: &fireAt}); err != nil {
			t.Fatalf("CmdAddReminder: %v", err)
		}
		remID := eng1.Snapshot().Reminders[0].ID

		clock.Set(fireAt)
		eng1.runSchedulerTick(context.Background())

		if extCalls.Load() != 1 {
			t.Fatalf("expected 1 external notify call, got %d", extCalls.Load())
		}
		trigs, _ := eng1.store.ListReminderTriggers(remID, false)
		if len(trigs) != 1 || trigs[0].Status != model.ReminderTriggerUnverified || trigs[0].WriteIntentKey == "" || !strings.Contains(trigs[0].Detail, "external_side_effect_unverified") {
			t.Fatalf("expected explicit unverified trigger record, got %+v", trigs)
		}
		_ = eng1.Close()

		// Restart Core -> unverified external side effect must stay explicitly recorded and NOT replay.
		eng2 := boot()
		defer func() { _ = eng2.Close() }()
		eng2.runSchedulerTick(context.Background())

		if extCalls.Load() != 1 {
			t.Fatalf("unverified external side effect was replayed on restart: calls=%d", extCalls.Load())
		}
		resp, raw := ipcDo(t, eng2.IPCInfo(), http.MethodGet, "/v1/reminders/triggers?reminder_id="+remID, nil, true)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/reminders/triggers status=%d", resp.StatusCode)
		}
		var apiTrigs []model.ReminderTrigger
		if err := json.Unmarshal(raw, &apiTrigs); err != nil {
			t.Fatalf("unmarshal triggers: %v", err)
		}
		if len(apiTrigs) != 1 || apiTrigs[0].Status != model.ReminderTriggerUnverified {
			t.Fatalf("expected persisted unverified trigger via API, got %+v", apiTrigs)
		}
	})
}

// TestP205_V246_AllClientsDisconnectFireAndReconnectOtherTerminal verifies V2-46:
// All clients disconnect -> scheduled reminder fires while Core keeps running ->
// another terminal connects later -> status and results are queryable, trigger is
// marked pending_view (never claiming read), reconnect does not duplicate system
// messages, and explicit ack marks viewed. Also enforces scoped auth on triggers/ack.
func TestP205_V246_AllClientsDisconnectFireAndReconnectOtherTerminal(t *testing.T) {
	dataDir := t.TempDir()
	clock := newControllableClock(time.Date(2026, 12, 18, 7, 50, 0, 0, time.UTC))

	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		Browser:           &fakeBrowser{},
		SchedulerInterval: time.Hour,
		Now:               clock.Now,
		DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Client 1 connects, schedules reminder, then disconnects completely.
	_, unsubClient1 := eng.Subscribe()
	resp, raw := ipcDo(t, eng.IPCInfo(), http.MethodPost, "/v1/reminders", model.ReminderAddRequest{
		Text: "无客户端到期提醒",
		When: "+10m",
	}, true)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/reminders status=%d body=%s", resp.StatusCode, string(raw))
	}
	var rem model.Reminder
	_ = json.Unmarshal(raw, &rem)
	unsubClient1() // 0 reachable clients now.

	// Advance clock to fire time while 0 clients are connected.
	clock.Set(time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC))
	eng.runSchedulerTick(context.Background())

	// Client 2 (another terminal) connects later and inspects status, history, and triggers.
	evCh2, unsubClient2 := eng.Subscribe()
	defer unsubClient2()
	_ = evCh2

	resp, raw = ipcDo(t, eng.IPCInfo(), http.MethodGet, "/v1/status", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/status status=%d", resp.StatusCode)
	}
	var st model.StatusResponse
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if st.Status.PendingViewReminders != 1 {
		t.Fatalf("expected pending_view_reminders=1, got %+v", st.Status)
	}

	resp, raw = ipcDo(t, eng.IPCInfo(), http.MethodGet, "/v1/reminders/triggers?pending_view=true", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/reminders/triggers status=%d body=%s", resp.StatusCode, string(raw))
	}
	var pending []model.ReminderTrigger
	if err := json.Unmarshal(raw, &pending); err != nil {
		t.Fatalf("unmarshal pending triggers: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending_view trigger, got %+v", pending)
	}
	if pending[0].Delivery != model.ReminderDeliveryPendingView || pending[0].ReachableClients != 0 || pending[0].Status != model.ReminderTriggerConfirmed {
		t.Fatalf("expected confirmed pending_view trigger with 0 reachable clients, got %+v", pending[0])
	}

	// Reconnecting must NOT generate a second system message in history.
	eng.runSchedulerTick(context.Background())
	resp, raw = ipcDo(t, eng.IPCInfo(), http.MethodGet, "/v1/history/recent?limit=20", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/history/recent status=%d", resp.StatusCode)
	}
	var msgs []model.HistoryMessage
	_ = json.Unmarshal(raw, &msgs)
	remMsgs := 0
	for _, m := range msgs {
		if m.Kind == model.MessageKindReminder && m.ReminderID == rem.ID {
			remMsgs++
		}
	}
	if remMsgs != 1 {
		t.Fatalf("expected exactly 1 system reminder message after reconnect, got %d", remMsgs)
	}

	// Restricted task-segment caller must be denied reminder.triggers and reminder.ack.
	taskGrant, err := eng.Auth().IssueSegmentAttempt("seg-task-1", "att-1", model.DefaultSegmentScope(model.SegmentRoleTask, "ws-a", "t1"))
	if err != nil {
		t.Fatalf("IssueSegmentAttempt: %v", err)
	}
	taskInfo := eng.IPCInfo()
	taskInfo.Token = taskGrant.Token
	if resp, _ := ipcDo(t, taskInfo, http.MethodGet, "/v1/reminders/triggers", nil, true); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("restricted task caller must be denied reminder.triggers, got %d", resp.StatusCode)
	}
	if resp, _ := ipcDo(t, taskInfo, http.MethodPost, "/v1/reminders/triggers/"+pending[0].ID+"/ack", nil, true); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("restricted task caller must be denied reminder.ack, got %d", resp.StatusCode)
	}

	// Client 2 explicitly acknowledges viewing the trigger.
	resp, raw = ipcDo(t, eng.IPCInfo(), http.MethodPost, "/v1/reminders/triggers/"+pending[0].ID+"/ack", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/reminders/triggers/{id}/ack status=%d body=%s", resp.StatusCode, string(raw))
	}
	var acked model.ReminderTrigger
	_ = json.Unmarshal(raw, &acked)
	if acked.Delivery != model.ReminderDeliveryViewed {
		t.Fatalf("expected delivery=viewed after ack, got %+v", acked)
	}
	if eng.Snapshot().Status.PendingViewReminders != 0 {
		t.Fatalf("expected PendingViewReminders=0 after ack, got %d", eng.Snapshot().Status.PendingViewReminders)
	}
}

// TestP205_StandaloneHeadlessReminderFiresZeroInference verifies standalone
// Core (dorothy serve mode) fires fixed reminders with PendingQueue=0, marks
// pending_view, prevents resurrecting cancelled reminders via resume, and
// enforces AllowedObjects isolation on reminder.triggers.
func TestP205_StandaloneHeadlessReminderFiresZeroInference(t *testing.T) {
	dir := t.TempDir()
	eng, _, err := StartLocal(t.Context(), LocalOptions{
		DataDir:    dir,
		Standalone: true,
		OwnerToken: testOwnerToken,
	})
	if err != nil {
		t.Fatalf("StartLocal: %v", err)
	}

	// Add two reminders: r1 fires shortly, r2 is cancelled before firing.
	resp, raw := ipcDo(t, eng.IPCInfo(), http.MethodPost, "/v1/reminders", model.ReminderAddRequest{
		Text: "独立核心到期提醒",
		When: "+40ms",
	}, true)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("add r1 status=%d body=%s", resp.StatusCode, string(raw))
	}
	var r1 model.Reminder
	_ = json.Unmarshal(raw, &r1)

	resp, raw = ipcDo(t, eng.IPCInfo(), http.MethodPost, "/v1/reminders", model.ReminderAddRequest{
		Text: "提前取消的提醒",
		When: "+1h",
	}, true)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("add r2 status=%d body=%s", resp.StatusCode, string(raw))
	}
	var r2 model.Reminder
	_ = json.Unmarshal(raw, &r2)

	// Cancel r2 -> subsequent resume must be rejected (409) so cancelled reminders never resurrect.
	if resp, _ := ipcDo(t, eng.IPCInfo(), http.MethodPost, "/v1/reminders/"+r2.ID+"/delete", nil, true); resp.StatusCode != http.StatusOK {
		t.Fatalf("delete r2 status=%d", resp.StatusCode)
	}
	if resp, _ := ipcDo(t, eng.IPCInfo(), http.MethodPost, "/v1/reminders/"+r2.ID+"/resume", nil, true); resp.StatusCode != http.StatusConflict {
		t.Fatalf("resuming cancelled reminder must return 409, got %d", resp.StatusCode)
	}

	// Wait for r1 to fire deterministically in standalone mode.
	time.Sleep(80 * time.Millisecond)
	eng.runSchedulerTick(context.Background())

	st := eng.runtimeStatus()
	if st.PendingQueue != 0 {
		t.Fatalf("deterministic reminder in standalone mode must not enqueue inference work: PendingQueue=%d", st.PendingQueue)
	}
	if st.PendingViewReminders != 1 {
		t.Fatalf("expected PendingViewReminders=1 in standalone mode, got %d", st.PendingViewReminders)
	}

	// Scoped view grant limited to r2 must NOT see r1's triggers or ack r1's trigger.
	viewGrant, err := eng.Auth().IssueViewGrant("view-r2", "", []model.ActionName{model.ActionReminderTriggers, model.ActionReminderAck}, []string{r2.ID})
	if err != nil {
		t.Fatalf("IssueViewGrant: %v", err)
	}
	viewInfo := eng.IPCInfo()
	viewInfo.Token = viewGrant.Token
	if resp, _ := ipcDo(t, viewInfo, http.MethodGet, "/v1/reminders/triggers?reminder_id="+r1.ID, nil, true); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("scoped view must be denied r1 triggers, got %d", resp.StatusCode)
	}
	resp, raw = ipcDo(t, viewInfo, http.MethodGet, "/v1/reminders/triggers", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("scoped view list triggers status=%d", resp.StatusCode)
	}
	var scopedTrigs []model.ReminderTrigger
	_ = json.Unmarshal(raw, &scopedTrigs)
	if len(scopedTrigs) != 0 {
		t.Fatalf("scoped view limited to r2 leaked r1 triggers: %+v", scopedTrigs)
	}

	// Fetch r1's trigger ID as owner/CLI, then verify:
	// - view-r2 (AllowedObjects=[r2.ID]) is DENIED ack on r1's trigger (403)
	// - view-r1 (AllowedObjects=[r1.ID]) is ALLOWED to list and ack r1's trigger by reminder ID!
	r1Trigs, _ := eng.store.ListReminderTriggers(r1.ID, false)
	if len(r1Trigs) != 1 {
		t.Fatalf("expected 1 trigger for r1, got %+v", r1Trigs)
	}
	if resp, _ := ipcDo(t, viewInfo, http.MethodPost, "/v1/reminders/triggers/"+r1Trigs[0].ID+"/ack", nil, true); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("scoped view limited to r2 must be denied ack on r1 trigger, got %d", resp.StatusCode)
	}
	viewR1Grant, err := eng.Auth().IssueViewGrant("view-r1", "", []model.ActionName{model.ActionReminderTriggers, model.ActionReminderAck}, []string{r1.ID})
	if err != nil {
		t.Fatalf("IssueViewGrant view-r1: %v", err)
	}
	viewR1Info := eng.IPCInfo()
	viewR1Info.Token = viewR1Grant.Token
	if resp, raw := ipcDo(t, viewR1Info, http.MethodPost, "/v1/reminders/triggers/"+r1Trigs[0].ID+"/ack", nil, true); resp.StatusCode != http.StatusOK {
		t.Fatalf("scoped view limited to r1 must be allowed to ack r1 trigger, got %d body=%s", resp.StatusCode, string(raw))
	}
	if eng.runtimeStatus().PendingViewReminders != 0 {
		t.Fatalf("expected PendingViewReminders=0 after view-r1 ack, got %d", eng.runtimeStatus().PendingViewReminders)
	}

	if err := eng.Close(); err != nil {
		t.Fatalf("eng.Close: %v", err)
	}

	// Restart standalone Core -> no duplicate history or trigger, viewed state preserved.
	eng2, _, err := StartLocal(t.Context(), LocalOptions{
		DataDir:    dir,
		Standalone: true,
		OwnerToken: testOwnerToken,
	})
	if err != nil {
		t.Fatalf("restart StartLocal: %v", err)
	}
	defer func() { _ = eng2.Close() }()

	if st2 := eng2.runtimeStatus(); st2.PendingQueue != 0 || st2.PendingViewReminders != 0 {
		t.Fatalf("unexpected standalone status after restart: %+v", st2)
	}
	msgs, _ := eng2.history.Recent(20)
	if len(msgs) != 1 || msgs[0].Kind != model.MessageKindReminder || msgs[0].ReminderID != r1.ID {
		t.Fatalf("expected 1 reminder history message after restart, got %+v", msgs)
	}
}

func TestP205_DSTSpringForwardCronAndDaily(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("LoadLocation America/New_York: %v", err)
	}

	// 1. 5-field cron from non-zero minute (01:29 EST on spring-forward 2026-03-08)
	// must land on 03:00 EDT, NOT jump to 03:30 EDT and skip 03:00.
	refNY := time.Date(2026, 3, 8, 1, 29, 0, 0, newYork)
	gotCron, err := nextCronFireInLocation("0 3 * * *", refNY, newYork)
	if err != nil {
		t.Fatalf("5-field cron across spring-forward: %v", err)
	}
	wantNY0300 := time.Date(2026, 3, 8, 3, 0, 0, 0, newYork)
	if !gotCron.Equal(wantNY0300) {
		t.Fatalf("0 3 * * * from 01:29 EST = %v, want %v", gotCron.In(newYork), wantNY0300)
	}

	// 2. Midnight spring-forward timezone (America/Havana 2026-03-08 00:00 -> 01:00 CDT):
	// from 2026-03-07 23:30 CST with "0 1 * * 0" must land on 2026-03-08 01:00 CDT.
	if havana, hErr := time.LoadLocation("America/Havana"); hErr == nil {
		refHav := time.Date(2026, 3, 7, 23, 30, 0, 0, havana)
		gotHav, err := nextCronFireInLocation("0 1 * * 0", refHav, havana)
		if err != nil {
			t.Fatalf("America/Havana midnight spring-forward cron: %v", err)
		}
		wantHav := time.Date(2026, 3, 8, 1, 0, 0, 0, havana)
		if !gotHav.Equal(wantHav) {
			t.Fatalf("America/Havana 0 1 * * 0 from 23:30 CST = %v, want %v", gotHav.In(havana), wantHav)
		}
	}

	// 3. daily 02:30 on spring-forward day must NOT roll back to 01:30 EST or skip Mar 8;
	// it advances to the first valid instant after the DST gap (03:00 EDT), and next day is 02:30 EDT.
	for _, startTime := range []time.Time{
		time.Date(2026, 3, 8, 1, 0, 0, 0, newYork),
		time.Date(2026, 3, 8, 1, 45, 0, 0, newYork),
	} {
		gotDaily, err := nextCronFireInLocation("daily 02:30", startTime, newYork)
		if err != nil {
			t.Fatalf("daily 02:30 from %v: %v", startTime, err)
		}
		if !gotDaily.Equal(wantNY0300) {
			t.Fatalf("daily 02:30 from %v = %v, want %v (first valid instant after gap)", startTime, gotDaily.In(newYork), wantNY0300)
		}
	}
	nextDay, err := nextCronFireInLocation("daily 02:30", wantNY0300, newYork)
	if err != nil {
		t.Fatalf("daily 02:30 next day: %v", err)
	}
	wantMar9 := time.Date(2026, 3, 9, 2, 30, 0, 0, newYork)
	if !nextDay.Equal(wantMar9) {
		t.Fatalf("daily 02:30 after 03:00 EDT = %v, want %v", nextDay.In(newYork), wantMar9)
	}
}

func TestP205_RecurringExternalUnverifiedDoesNotBlockNextSlotOrDropFollowUp(t *testing.T) {
	dataDir := t.TempDir()
	clock := newControllableClock(time.Date(2026, 12, 18, 7, 55, 0, 0, time.UTC))

	var extCalls atomic.Int32
	var failFirst atomic.Bool
	failFirst.Store(true)
	var promptCalls atomic.Int32

	boot := func() *Engine {
		cfg := model.DefaultConfig(dataDir)
		cfg.Dream.Enabled = false
		factory := &p204FakeFactory{
			onPrompt: func(ctx context.Context, c *p204FakeClient, sessionID, text string, onEvent func(model.TurnEvent)) (string, error) {
				promptCalls.Add(1)
				if onEvent != nil {
					onEvent(model.TurnEvent{Type: model.TurnEventTextDelta, Text: "已跟进"})
				}
				return "end_turn", nil
			},
		}
		eng, err := NewEngine(EngineOptions{
			Config:            cfg,
			NewACPClient:      factory.New,
			Browser:           &fakeBrowser{},
			SchedulerInterval: time.Hour,
			Now:               clock.Now,
			ReminderExternalNotifier: func(ctx context.Context, tr model.ReminderTrigger) (string, error) {
				n := extCalls.Add(1)
				if n == 1 && failFirst.Load() {
					return "", errors.New("webhook reset on day 1")
				}
				return "receipt-ok", nil
			},
		})
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		if err := eng.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		return eng
	}

	eng1 := boot()
	resp, raw := ipcDo(t, eng1.IPCInfo(), http.MethodPost, "/v1/reminders", model.ReminderAddRequest{
		Text:           "每日带跟进外部提醒",
		CronExpr:       "daily 08:00",
		Timezone:       "UTC",
		NeedsInference: true,
	}, true)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/reminders status=%d body=%s", resp.StatusCode, string(raw))
	}
	var rem model.Reminder
	_ = json.Unmarshal(raw, &rem)

	// Day 1: external notifier fails -> trigger 1 is unverified, YET local NeedsInference follow-up still runs!
	clock.Set(time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC))
	eng1.runSchedulerTick(context.Background())

	deadline := time.Now().Add(3 * time.Second)
	for promptCalls.Load() < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("expected NeedsInference follow-up to execute despite external notifier failure; prompts=%d", promptCalls.Load())
		}
		time.Sleep(15 * time.Millisecond)
	}
	trigs1, _ := eng1.store.ListReminderTriggers(rem.ID, false)
	if len(trigs1) != 1 || trigs1[0].Status != model.ReminderTriggerUnverified || trigs1[0].FollowUpQueueID == "" {
		t.Fatalf("expected day-1 trigger unverified with linked FollowUpQueueID, got %+v", trigs1)
	}
	_ = eng1.Close()

	// Restart -> Day 1 unverified external call must NOT replay, and Day 2 must succeed cleanly!
	failFirst.Store(false)
	eng2 := boot()
	defer func() { _ = eng2.Close() }()

	if extCalls.Load() != 1 || promptCalls.Load() != 1 {
		t.Fatalf("restart must not replay day-1 external call or follow-up: ext=%d prompts=%d", extCalls.Load(), promptCalls.Load())
	}

	// Day 2: 2026-12-19 08:00 UTC -> must NOT be blocked by day 1's unverified WriteIntent.
	clock.Set(time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC))
	eng2.runSchedulerTick(context.Background())

	deadline = time.Now().Add(3 * time.Second)
	for promptCalls.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("expected day-2 follow-up prompt; prompts=%d", promptCalls.Load())
		}
		time.Sleep(15 * time.Millisecond)
	}
	if extCalls.Load() != 2 {
		t.Fatalf("expected day-2 external notifier to run (not blocked by day-1 intent), extCalls=%d", extCalls.Load())
	}
	trigs2, _ := eng2.store.ListReminderTriggers(rem.ID, false)
	if len(trigs2) != 2 || trigs2[0].Status != model.ReminderTriggerUnverified || trigs2[1].Status != model.ReminderTriggerConfirmed {
		t.Fatalf("expected [unverified, confirmed] triggers across days 1-2, got %+v", trigs2)
	}
}

func TestP205_SnapshotAndActionTriggerResultLimits(t *testing.T) {
	dataDir := t.TempDir()
	base := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	clock := newControllableClock(base)

	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	eng, err := NewEngine(EngineOptions{
		Config:            cfg,
		Browser:           &fakeBrowser{},
		SchedulerInterval: time.Hour,
		Now:               clock.Now,
		DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Seed 230 confirmed pending_view triggers for one recurring reminder.
	rem, err := eng.store.AddReminderWithOptions(model.Reminder{
		Text:     "批量触发测试",
		FireAt:   base.Add(240 * time.Hour),
		CronExpr: "every 1h",
		Timezone: "UTC",
	})
	if err != nil {
		t.Fatalf("AddReminderWithOptions: %v", err)
	}
	const total = 230
	for i := 0; i < total; i++ {
		slot := base.Add(time.Duration(i) * time.Hour)
		trigID := storage.ReminderTriggerID(rem.ID, slot)
		_, _, ok, err := eng.store.CommitReminderFire(storage.ReminderFirePlan{
			ReminderID: rem.ID,
			NextStatus: model.ReminderActive,
			NextFireAt: base.Add(240 * time.Hour),
			Triggers: []model.ReminderTrigger{{
				ID:           trigID,
				ReminderID:   rem.ID,
				ReminderText: rem.Text,
				ScheduledAt:  slot,
				FiredAt:      slot,
				Status:       model.ReminderTriggerRecorded,
				Delivery:     model.ReminderDeliveryPendingView,
				MissedCount:  1,
			}},
		})
		if err != nil || !ok {
			t.Fatalf("seed trigger %d: ok=%v err=%v", i, ok, err)
		}
		if _, err := eng.store.ConfirmReminderTrigger(trigID, "2026-12-01#001", model.ReminderDeliveryPendingView, 0, "", "", ""); err != nil {
			t.Fatalf("confirm trigger %d: %v", i, err)
		}
	}

	// Snapshot() must cap ReminderTriggers to defaultSnapshotReminderTriggers (200, newest entries)
	// while keeping Status.PendingViewReminders accurate across all 230 triggers.
	snap := eng.Snapshot()
	if len(snap.ReminderTriggers) != defaultSnapshotReminderTriggers {
		t.Fatalf("expected Snapshot().ReminderTriggers capped at %d, got %d", defaultSnapshotReminderTriggers, len(snap.ReminderTriggers))
	}
	if snap.Status.PendingViewReminders != total {
		t.Fatalf("expected Status.PendingViewReminders=%d, got %d", total, snap.Status.PendingViewReminders)
	}
	wantFirstKept := base.Add(time.Duration(total-defaultSnapshotReminderTriggers) * time.Hour)
	if !snap.ReminderTriggers[0].ScheduledAt.Equal(wantFirstKept) {
		t.Fatalf("expected newest window starting at %v, got %v", wantFirstKept, snap.ReminderTriggers[0].ScheduledAt)
	}

	// GET /v1/reminders/triggers enforces ActionSpec.ResultLimit=200 and supports ?limit=N.
	resp, raw := ipcDo(t, eng.IPCInfo(), http.MethodGet, "/v1/reminders/triggers", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/reminders/triggers status=%d", resp.StatusCode)
	}
	var defTrigs []model.ReminderTrigger
	_ = json.Unmarshal(raw, &defTrigs)
	if len(defTrigs) != 200 {
		t.Fatalf("expected default triggers API capped at 200, got %d", len(defTrigs))
	}

	resp, raw = ipcDo(t, eng.IPCInfo(), http.MethodGet, "/v1/reminders/triggers?limit=50", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/reminders/triggers?limit=50 status=%d", resp.StatusCode)
	}
	var fiftyTrigs []model.ReminderTrigger
	_ = json.Unmarshal(raw, &fiftyTrigs)
	if len(fiftyTrigs) != 50 || !fiftyTrigs[49].ScheduledAt.Equal(base.Add(time.Duration(total-1)*time.Hour)) {
		t.Fatalf("expected 50 newest triggers, got len=%d", len(fiftyTrigs))
	}

	resp, raw = ipcDo(t, eng.IPCInfo(), http.MethodGet, "/v1/reminders/triggers?limit=999", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/reminders/triggers?limit=999 status=%d", resp.StatusCode)
	}
	var clampedTrigs []model.ReminderTrigger
	_ = json.Unmarshal(raw, &clampedTrigs)
	if len(clampedTrigs) != 200 {
		t.Fatalf("expected limit=999 clamped to ResultLimit=200, got %d", len(clampedTrigs))
	}
}
