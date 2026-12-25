package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/storage"
)

type p212Clock struct {
	mu  sync.RWMutex
	now time.Time
}

func newFakeClock(t time.Time) *p212Clock {
	return &p212Clock{now: t}
}

func (c *p212Clock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

func (c *p212Clock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

func (c *p212Clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type p212CountingACPFactory struct {
	starts  atomic.Int64
	prompts atomic.Int64
}

func (f *p212CountingACPFactory) New() acpclient.SessionRunner {
	return &p212CountingACPRunner{factory: f}
}

type p212CountingACPRunner struct {
	factory *p212CountingACPFactory
}

func (r *p212CountingACPRunner) Start(context.Context, acpclient.StartOptions) error {
	r.factory.starts.Add(1)
	return fmt.Errorf("acp disabled in zero-inference test")
}
func (r *p212CountingACPRunner) NewSession(context.Context, string, string, string) (string, error) {
	return "", fmt.Errorf("acp disabled")
}
func (r *p212CountingACPRunner) RestoreSession(context.Context, string, string, string, string) (string, error) {
	return "", fmt.Errorf("acp disabled")
}
func (r *p212CountingACPRunner) Prompt(context.Context, string, string, func(model.TurnEvent)) (string, error) {
	r.factory.prompts.Add(1)
	return "", fmt.Errorf("acp disabled")
}
func (r *p212CountingACPRunner) Cancel(context.Context, string) error { return nil }
func (r *p212CountingACPRunner) Capabilities() acpclient.Capabilities { return acpclient.Capabilities{} }
func (r *p212CountingACPRunner) Alive() bool                          { return false }
func (r *p212CountingACPRunner) Close() error                         { return nil }

func newP212Engine(t *testing.T, dataDir string, clk *p212Clock, acpFactory *p212CountingACPFactory, standalone bool) *Engine {
	t.Helper()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	opts := EngineOptions{
		Config:            cfg,
		SchedulerInterval: time.Hour,
		Now:               clk.Now,
		Browser:           &fakeBrowser{},
		DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	}
	if acpFactory != nil {
		opts.NewACPClient = acpFactory.New
	}
	eng, err := NewEngine(opts)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	eng.standalone = standalone
	if standalone {
		eng.ownerToken = "owner.test-secret-token"
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	return eng
}

func p212OwnerCaller() model.CallerIdentity {
	return model.CallerIdentity{
		Kind: model.CallerOwnerClient,
		ID:   "owner_cli",
	}
}

func p212FailureSummaryPlan(workspace string) model.TemporaryReflexRequest {
	return model.TemporaryReflexRequest{
		Mode:      model.ReflexModePTC,
		Workspace: workspace,
		Steps: []model.ReflexStep{
			{
				ID:        "list_tasks",
				Kind:      model.ReflexStepKindAction,
				Op:        model.ActionTaskList,
				Workspace: workspace,
				Params:    json.RawMessage(fmt.Sprintf(`{"workspace":%q}`, workspace)),
			},
			{
				ID:        "summarize_failures",
				Kind:      model.ReflexStepKindTransform,
				DependsOn: []string{"list_tasks"},
				Transform: &model.ReflexTransformSpec{
					From:         "list_tasks",
					Filter:       &model.ReflexFilter{Field: "status", Op: "eq", Value: "failed"},
					GroupBy:      "failure_reason",
					UnknownLabel: "未知",
					SummaryOnly:  true,
				},
			},
		},
	}
}

func seedP212SampleTasks(eng *Engine) {
	eng.RegisterTask(model.ManagedTask{ID: "t-1", Workspace: "proj-alpha", Title: "build 1", Status: "failed", FailureReason: "quota_exceeded"})
	eng.RegisterTask(model.ManagedTask{ID: "t-2", Workspace: "proj-alpha", Title: "build 2", Status: "failed", FailureReason: "quota_exceeded"})
	eng.RegisterTask(model.ManagedTask{ID: "t-3", Workspace: "proj-alpha", Title: "test 1", Status: "failed", FailureReason: "test_failed"})
	eng.RegisterTask(model.ManagedTask{ID: "t-4", Workspace: "proj-alpha", Title: "misc 1", Status: "failed", FailureReason: ""})
	eng.RegisterTask(model.ManagedTask{ID: "t-5", Workspace: "proj-alpha", Title: "ok 1", Status: "completed"})
	eng.RegisterTask(model.ManagedTask{ID: "t-other", Workspace: "proj-beta", Title: "other ws", Status: "failed", FailureReason: "secret_failure"})
}

// V2-76: Temporary summary has no persistent trigger and leaves no raw intermediate bodies;
// a separate one-shot reminder due tomorrow persists across Core restart and fires once.
func TestP212_V2_76_TemporarySummaryVsOneShotReminderPersistence(t *testing.T) {
	dataDir := t.TempDir()
	startTime := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	clk := newFakeClock(startTime)
	acp := &p212CountingACPFactory{}

	eng := newP212Engine(t, dataDir, clk, acp, true)
	seedP212SampleTasks(eng)
	owner := p212OwnerCaller()

	// 1. Run temporary failure summary.
	tempPlan := p212FailureSummaryPlan("proj-alpha")
	tempPlan.RequestID = "v2-76-summary-req"
	tempRes, execErr := eng.ExecuteTemporaryReflex(context.Background(), owner, tempPlan)
	if execErr != nil {
		t.Fatalf("ExecuteTemporaryReflex: %v", execErr)
	}
	if tempRes.Persistent || tempRes.Scheduled {
		t.Fatalf("temporary summary must not be persistent/scheduled: %+v", tempRes)
	}
	// Verify intermediate list_tasks raw items were not exposed/persisted.
	if tempRes.Steps[0].Data != nil {
		t.Fatalf("intermediate list_tasks body should not leak in PTC result: %+v", tempRes.Steps[0].Data)
	}

	// Verify zero persistent rules were created by the temporary run.
	rules, lErr := eng.ListReflexRules(owner, true)
	if lErr != nil || len(rules) != 0 {
		t.Fatalf("expected 0 persistent rules after temporary summary, got %d (err=%v)", len(rules), lErr)
	}

	// 2. Separately create a one-shot reminder due tomorrow.
	tomorrow := startTime.Add(24 * time.Hour)
	remResp, remErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionReminderAdd,
		Params: json.RawMessage(fmt.Sprintf(`{"text":"tomorrow standup","fire_at":%q}`, tomorrow.Format(time.RFC3339))),
	})
	if remErr != nil {
		t.Fatalf("ActionReminderAdd: %v", remErr)
	}
	rem, ok := remResp.Data.(model.Reminder)
	if !ok || rem.ID == "" {
		t.Fatalf("unexpected reminder response: %#v", remResp.Data)
	}

	// 3. Restart Core (disconnect/reconnect) and check temporary run + reminder persistence.
	if err := eng.Close(); err != nil {
		t.Fatalf("Close 1: %v", err)
	}
	eng2 := newP212Engine(t, dataDir, clk, acp, true)
	defer eng2.Close()

	reconnected, rcErr := eng2.GetOrVerifyTemporaryReflexRun(context.Background(), owner, "v2-76-summary-req")
	if rcErr != nil {
		t.Fatalf("GetOrVerifyTemporaryReflexRun after restart: %v", rcErr)
	}
	if reconnected.Persistent || reconnected.Scheduled {
		t.Fatalf("reconnected temporary run must remain non-persistent: %+v", reconnected)
	}
	if reconnected.Steps[0].Data != nil {
		t.Fatalf("reconnected temporary run must not retain raw intermediate bodies")
	}

	// Advance clock to tomorrow and tick scheduler: reminder fires ONCE, no persistent rules exist.
	clk.Set(tomorrow.Add(time.Second))
	eng2.runSchedulerTick(context.Background())

	triggers, tErr := eng2.store.ListReminderTriggers(rem.ID, false)
	if tErr != nil || len(triggers) != 1 || triggers[0].Status != model.ReminderTriggerConfirmed {
		t.Fatalf("expected 1 confirmed reminder trigger, got %+v (err=%v)", triggers, tErr)
	}

	// Restart again and tick: reminder must NOT fire a second time.
	if err := eng2.Close(); err != nil {
		t.Fatalf("Close 2: %v", err)
	}
	eng3 := newP212Engine(t, dataDir, clk, acp, true)
	defer eng3.Close()
	eng3.runSchedulerTick(context.Background())
	triggersAfter, _ := eng3.store.ListReminderTriggers(rem.ID, false)
	if len(triggersAfter) != 1 {
		t.Fatalf("expected still 1 reminder trigger after second restart, got %d", len(triggersAfter))
	}
	if acp.starts.Load() != 0 || acp.prompts.Load() != 0 {
		t.Fatalf("expected 0 model calls, got starts=%d prompts=%d", acp.starts.Load(), acp.prompts.Load())
	}
}

// V2-77: Dry-run a summary, save as daily 08:00 schedule, seal originating segment,
// disable all models, verify scheduled fire (0 model calls), then switch SAME rule
// to task.failed event trigger (unschedules daily timer, no replay of old results,
// deduplicates duplicate events, survives restart with 0 model calls).
func TestP212_V2_77_SummaryDryRunToDailyScheduleToFailureEventZeroInference(t *testing.T) {
	dataDir := t.TempDir()
	// 2026-12-18 07:30 Asia/Tokyo == 2026-12-17 22:30 UTC
	tokyo, _ := time.LoadLocation("Asia/Tokyo")
	startTime := time.Date(2026, 12, 18, 7, 30, 0, 0, tokyo)
	clk := newFakeClock(startTime)
	acp := &p212CountingACPFactory{}

	eng := newP212Engine(t, dataDir, clk, acp, true)
	seedP212SampleTasks(eng)
	owner := p212OwnerCaller()

	// Issue a temporary originating segment credential to verify sealing it does NOT break owner-granted rule.
	origSeg, segErr := eng.auth.IssueSegmentAttempt("seg-origin-77", "att-1", model.DefaultSegmentScope(model.SegmentRoleMain, "proj-alpha", ""))
	if segErr != nil {
		t.Fatalf("IssueSegmentAttempt: %v", segErr)
	}

	// Owner creates durable long-term grant (read task.list + notify, NO write).
	grant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:          "Owner approved daily and failure notifications for proj-alpha",
		Workspace:      "proj-alpha",
		AllowedActions: []model.ActionName{model.ActionTaskList},
		AllowNotify:    true,
		AllowWrite:     false,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant: %v", gErr)
	}

	// Save summary as draft persistent rule (daily 08:00 Asia/Tokyo).
	rule, cErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name:            "proj-alpha failed tasks summary",
		OriginSegmentID: origSeg.SegmentID,
		SourceRunID:     "run-orig-1",
		Trigger: model.ReflexTriggerSpec{
			Kind:     model.ReflexTriggerSchedule,
			CronExpr: "daily 08:00",
			Timezone: "Asia/Tokyo",
		},
		Scope: model.ReflexScopeSpec{
			Workspace:      "proj-alpha",
			RelativeWindow: "7d",
			Recipient:      "master",
			AllowedActions: []model.ActionName{model.ActionTaskList},
		},
		Plan: p212FailureSummaryPlan("proj-alpha"),
		Notification: &model.ReflexNotificationSpec{
			Recipient: "master",
			Title:     "Daily failure summary",
		},
	})
	if cErr != nil {
		t.Fatalf("CreateReflexRule: %v", cErr)
	}
	if rule.Status != model.ReflexRuleDraft || rule.Version != 1 {
		t.Fatalf("expected draft v1, got status=%s v=%d", rule.Status, rule.Version)
	}

	// Saving must NOT replay the old temporary result.
	histBefore, _ := eng.history.Recent(20)
	if len(histBefore) != 0 {
		t.Fatalf("expected 0 history messages on save, got %d", len(histBefore))
	}

	// Dry-run BEFORE enabling: previews grouped summary with STRICT ZERO side effects.
	trial, trErr := eng.TestRunReflexRule(context.Background(), owner, rule.ID, model.ReflexTrialRequest{GrantID: grant.ID})
	if trErr != nil {
		t.Fatalf("TestRunReflexRule: %v", trErr)
	}
	if !trial.DryRun || trial.SideEffects != 0 || trial.ModelCalls != 0 || !trial.Eligible || !trial.AuthOK {
		t.Fatalf("unexpected dry-run report: %+v", trial)
	}
	sumPreview, ok := trial.SummaryPreview.(model.ReflexGroupSummary)
	if !ok || sumPreview.Groups["quota_exceeded"] != 2 || sumPreview.Groups["test_failed"] != 1 || sumPreview.Groups["未知"] != 1 {
		t.Fatalf("unexpected summary preview: %#v", trial.SummaryPreview)
	}
	// Verify zero side effects from dry-run.
	if runs, _ := eng.ListReflexRuleRuns(owner, rule.ID); len(runs) != 0 {
		t.Fatalf("dry-run must not write rule runs, got %d", len(runs))
	}
	if histAfterDry, _ := eng.history.Recent(20); len(histAfterDry) != 0 {
		t.Fatalf("dry-run must not write history, got %d", len(histAfterDry))
	}

	// Subscribe to capture EventReflexNotification.
	subCh, _ := eng.Subscribe()
	var notifMu sync.Mutex
	var notifs []model.Event
	doneSub := make(chan struct{})
	go func() {
		defer close(doneSub)
		for ev := range subCh {
			if ev.Kind == model.EventReflexNotification {
				notifMu.Lock()
				notifs = append(notifs, ev)
				notifMu.Unlock()
			}
		}
	}()

	// Enable rule with durable grant.
	enabled, enErr := eng.EnableReflexRule(owner, rule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID})
	if enErr != nil {
		t.Fatalf("EnableReflexRule: %v", enErr)
	}
	if enabled.Status != model.ReflexRuleEnabled {
		t.Fatalf("expected enabled, got %s", enabled.Status)
	}

	// Seal originating segment! Durable owner grant must still allow firing.
	eng.auth.SealSegment(origSeg.SegmentID)
	if eng.auth.ReverifyCaller(model.CallerIdentity{Kind: model.CallerSegmentAttempt, SegmentID: origSeg.SegmentID, AttemptID: origSeg.AttemptID}) == nil {
		t.Fatal("expected originating segment credential to be sealed")
	}

	// Advance clock to 08:00 Asia/Tokyo -> daily schedule fires ONCE with 0 model calls!
	clk.Set(time.Date(2026, 12, 18, 8, 0, 1, 0, tokyo))
	eng.runSchedulerTick(context.Background())

	runsAfterDaily, _ := eng.ListReflexRuleRuns(owner, rule.ID)
	if len(runsAfterDaily) != 1 || runsAfterDaily[0].Status != model.ReflexRuleRunSucceeded || runsAfterDaily[0].RuleVersion != 1 || runsAfterDaily[0].ModelCalls != 0 {
		t.Fatalf("expected 1 succeeded v1 run with 0 model calls, got %+v", runsAfterDaily)
	}

	// Switch the SAME rule to task.failed event trigger (v1 -> v2).
	eventTrigger := model.ReflexTriggerSpec{
		Kind:        model.ReflexTriggerEvent,
		EventType:   "task.failed",
		DedupFields: []string{"task_id", "attempt_id"},
	}
	eventPlan := model.TemporaryReflexRequest{} // event payload carries failure details; notification only
	eventNotif := &model.ReflexNotificationSpec{
		Recipient: "master",
		Title:     "Task failure alert",
	}
	updated, upErr := eng.UpdateReflexRule(owner, rule.ID, model.ReflexRuleUpdateRequest{
		Trigger:      &eventTrigger,
		Plan:         &eventPlan,
		Notification: eventNotif,
		ChangeReason: "switch from daily 08:00 summary to real-time task.failed event",
	})
	if upErr != nil {
		t.Fatalf("UpdateReflexRule: %v", upErr)
	}
	if updated.Version != 2 || !updated.NextFireAt.IsZero() {
		t.Fatalf("expected v2 with cleared NextFireAt, got v=%d next=%v", updated.Version, updated.NextFireAt)
	}
	if updated.Versions[0].Status != model.ReflexRuleSuperseded {
		t.Fatalf("expected v1 superseded, got %s", updated.Versions[0].Status)
	}

	// Advance clock past NEXT day's 08:00 Asia/Tokyo -> old daily trigger MUST NOT fire!
	clk.Set(time.Date(2026, 12, 19, 8, 5, 0, 0, tokyo))
	eng.runSchedulerTick(context.Background())
	if runsCheck, _ := eng.ListReflexRuleRuns(owner, rule.ID); len(runsCheck) != 1 {
		t.Fatalf("old daily trigger must not fire after switching to event trigger; runs=%d", len(runsCheck))
	}

	// Emit task.failed event for (task-99, att-1) -> v2 fires ONCE!
	ev1 := model.ReflexEvent{
		EventID:   "ev-fail-1",
		Kind:      "task.failed",
		Workspace: "proj-alpha",
		TargetID:  "task-99",
		Data:      map[string]any{"task_id": "task-99", "attempt_id": "att-1", "failure_reason": "test_failed"},
	}
	res1, dErr := eng.DispatchReflexEvent(context.Background(), owner, ev1)
	if dErr != nil {
		t.Fatalf("DispatchReflexEvent 1: %v", dErr)
	}
	if len(res1.Runs) != 1 || res1.Runs[0].Status != model.ReflexRuleRunSucceeded || res1.Runs[0].RuleVersion != 2 || res1.Runs[0].ModelCalls != 0 {
		t.Fatalf("expected 1 succeeded v2 event run, got %+v", res1)
	}

	// Emit DUPLICATE task.failed event with DIFFERENT EventID but SAME (task_id, attempt_id) -> deduplicated!
	evDup := ev1
	evDup.EventID = "ev-fail-1-duplicate"
	resDup, dErr2 := eng.DispatchReflexEvent(context.Background(), owner, evDup)
	if dErr2 != nil {
		t.Fatalf("DispatchReflexEvent dup: %v", dErr2)
	}
	if len(resDup.Runs) != 1 || resDup.Runs[0].Status != model.ReflexRuleRunSkipped || resDup.Runs[0].Reason != "duplicate_business_trigger" {
		t.Fatalf("expected duplicate_business_trigger skip, got %+v", resDup)
	}

	// Close & restart Core (models still disabled), verify v2 persists and handles a NEW task failure with 0 model calls.
	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	<-doneSub
	notifMu.Lock()
	notifCountBeforeRestart := len(notifs)
	notifMu.Unlock()
	if notifCountBeforeRestart != 2 { // 1 from daily v1 + 1 from task-99 v2
		t.Fatalf("expected exactly 2 notifications (1 daily + 1 event), got %d", notifCountBeforeRestart)
	}

	eng2 := newP212Engine(t, dataDir, clk, acp, true)
	defer eng2.Close()

	// Replay same ev1 after restart -> still deduplicated!
	evDupPostRestart := ev1
	evDupPostRestart.EventID = "ev-fail-1-after-restart"
	resPostDup, _ := eng2.DispatchReflexEvent(context.Background(), owner, evDupPostRestart)
	if len(resPostDup.Runs) != 1 || resPostDup.Runs[0].Status != model.ReflexRuleRunSkipped {
		t.Fatalf("expected duplicate skip after restart, got %+v", resPostDup)
	}

	// New failure task-100 after restart -> succeeds with 0 model calls!
	evNew := model.ReflexEvent{
		EventID:   "ev-fail-2",
		Kind:      "task.failed",
		Workspace: "proj-alpha",
		TargetID:  "task-100",
		Data:      map[string]any{"task_id": "task-100", "attempt_id": "att-1", "failure_reason": "quota_exceeded"},
	}
	resNew, dErr3 := eng2.DispatchReflexEvent(context.Background(), owner, evNew)
	if dErr3 != nil || len(resNew.Runs) != 1 || resNew.Runs[0].Status != model.ReflexRuleRunSucceeded {
		t.Fatalf("expected new failure to succeed after restart, got %+v (err=%v)", resNew, dErr3)
	}
	if acp.starts.Load() != 0 || acp.prompts.Load() != 0 {
		t.Fatalf("expected strictly ZERO model calls, got starts=%d prompts=%d", acp.starts.Load(), acp.prompts.Load())
	}
}

// V2-11 & V2-38: Fixed PR sample proves old commit approval is ignored, unrelated PR events
// cause no wakeups, missing required checks do not pass, current commit passing notifies ONCE
// with duplicate callback dedup and zero model calls, and notify-only rule cannot initiate merge.
func TestP212_V2_11_V2_38_PRStructuredWaitStaleApprovalMissingChecksAndNotifyNoMerge(t *testing.T) {
	dataDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC))
	acp := &p212CountingACPFactory{}
	eng := newP212Engine(t, dataDir, clk, acp, true)
	defer eng.Close()
	owner := p212OwnerCaller()

	// Notify-only grant (AllowNotify=true, AllowWrite=false, no merge/write actions!).
	notifyGrant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:          "Notify master once PR acme/dorothy#42 passes review and required checks",
		AllowedTargets: []string{"pr:acme/dorothy#42"},
		AllowNotify:    true,
		AllowWrite:     false,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant: %v", gErr)
	}

	// Prove a notify rule CANNOT carry pr.merge or mutating actions (V2-38).
	_, mergeErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name: "illegal merge attempt",
		Trigger: model.ReflexTriggerSpec{
			Kind:      model.ReflexTriggerEvent,
			EventType: "pr.*",
		},
		Scope: model.ReflexScopeSpec{Recipient: "master", TargetObjects: []string{"pr:acme/dorothy#42"}},
		Plan: model.TemporaryReflexRequest{
			Steps: []model.ReflexStep{{ID: "m1", Kind: model.ReflexStepKindAction, Op: "pr.merge", TargetID: "pr:acme/dorothy#42"}},
		},
	})
	if mergeErr == nil {
		t.Fatal("expected pr.merge action to be rejected on persistent reflex rule")
	}

	// Even with a real registered mutating action (task.complete), notify-only grant rejects enabling!
	writeDraft, wErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name:    "write rule against notify-only grant",
		Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent, EventType: "pr.*"},
		Scope:   model.ReflexScopeSpec{Recipient: "master", TargetObjects: []string{"pr:acme/dorothy#42"}},
		Plan: model.TemporaryReflexRequest{
			Steps: []model.ReflexStep{{ID: "c1", Kind: model.ReflexStepKindAction, Op: model.ActionTaskComplete, TargetID: "pr:acme/dorothy#42"}},
		},
	})
	if wErr != nil {
		t.Fatalf("CreateReflexRule write draft: %v", wErr)
	}
	if _, enWriteErr := eng.EnableReflexRule(owner, writeDraft.ID, model.ReflexRuleEnableRequest{GrantID: notifyGrant.ID}); enWriteErr == nil || enWriteErr.Code != "write_not_permitted" {
		t.Fatalf("expected write_not_permitted on notify-only grant, got %v", enWriteErr)
	}

	// Create valid PR notification wait rule.
	prRule, cErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name:    "Notify PR #42 ready",
		Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerWebhook, EventType: "pr.*"},
		Scope:   model.ReflexScopeSpec{Recipient: "master", TargetObjects: []string{"pr:acme/dorothy#42"}},
		Condition: &model.ReflexConditionSpec{
			Kind:              model.ReflexConditionPRReady,
			Repo:              "acme/dorothy",
			PRNumber:          42,
			CurrentHeadSHA:    "sha-v1",
			RequiredReviewers: []string{"alice"},
			RequiredChecks:    []string{"ci/test", "ci/vet"},
		},
		Notification:  &model.ReflexNotificationSpec{Recipient: "master", Title: "PR #42 ready"},
		ExitCondition: model.ReflexExitCondition{FinishOnMatch: false}, // keep enabled to prove duplicate callback dedup on same SHA
	})
	if cErr != nil {
		t.Fatalf("CreateReflexRule PR: %v", cErr)
	}
	if _, enErr := eng.EnableReflexRule(owner, prRule.ID, model.ReflexRuleEnableRequest{GrantID: notifyGrant.ID}); enErr != nil {
		t.Fatalf("EnableReflexRule PR: %v", enErr)
	}

	// 1. Unrelated PR event -> skipped (unrelated_target), 0 notifications.
	resUnrel, _ := eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID: "ev-pr-unrel",
		Kind:    "pr.review",
		Data:    map[string]any{"repo": "acme/dorothy", "pr_number": 99, "head_sha": "sha-99", "reviewer": "alice", "review_state": "approved"},
	})
	if len(resUnrel.Runs) != 1 || resUnrel.Runs[0].Reason != "unrelated_target" {
		t.Fatalf("expected unrelated_target skip, got %+v", resUnrel)
	}

	// 2. New commit pushed (sha-v1 -> sha-v2).
	resSync, _ := eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID: "ev-pr-sync",
		Kind:    "pr.synchronize",
		Data:    map[string]any{"repo": "acme/dorothy", "pr_number": 42, "head_sha": "sha-v2", "commit_seq": 2},
	})
	if len(resSync.Runs) != 1 || resSync.Runs[0].Reason != "head_sha_advanced" {
		t.Fatalf("expected head_sha_advanced, got %+v", resSync)
	}

	// 3. Stale approval from old commit sha-v1 -> ignored (stale_commit_sha)!
	resStale, _ := eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID: "ev-pr-stale",
		Kind:    "pr.review",
		Data:    map[string]any{"repo": "acme/dorothy", "pr_number": 42, "head_sha": "sha-v1", "reviewer": "alice", "review_state": "approved"},
	})
	if len(resStale.Runs) != 1 || resStale.Runs[0].Reason != "stale_commit_sha" {
		t.Fatalf("expected stale_commit_sha skip, got %+v", resStale)
	}

	// 4. Current commit sha-v2 approved by alice + ci/test passed, but ci/vet MISSING -> NOT passed!
	_, _ = eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID: "ev-pr-rev2",
		Kind:    "pr.review",
		Data:    map[string]any{"repo": "acme/dorothy", "pr_number": 42, "head_sha": "sha-v2", "reviewer": "alice", "review_state": "approved"},
	})
	resMissingCheck, _ := eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID: "ev-pr-chk1",
		Kind:    "pr.check",
		Data:    map[string]any{"repo": "acme/dorothy", "pr_number": 42, "head_sha": "sha-v2", "check_name": "ci/test", "check_status": "passed"},
	})
	if len(resMissingCheck.Runs) != 1 || resMissingCheck.Runs[0].Status != model.ReflexRuleRunSkipped || resMissingCheck.Runs[0].Reason != "missing_required_checks" {
		t.Fatalf("expected missing_required_checks skip, got %+v", resMissingCheck)
	}

	// 5. Required check ci/vet passes on sha-v2 -> notifies ONCE with 0 model calls!
	resReady, _ := eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID: "ev-pr-chk2",
		Kind:    "pr.check",
		Data:    map[string]any{"repo": "acme/dorothy", "pr_number": 42, "head_sha": "sha-v2", "check_name": "ci/vet", "check_status": "passed"},
	})
	if len(resReady.Runs) != 1 || resReady.Runs[0].Status != model.ReflexRuleRunSucceeded || !resReady.Runs[0].NotificationSent || resReady.Runs[0].ModelCalls != 0 {
		t.Fatalf("expected 1 succeeded notification run, got %+v", resReady)
	}

	// 6. Duplicate completion callback with different EventID -> deduplicated, ZERO second notification!
	resDup, _ := eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID: "ev-pr-chk2-retry-webhook",
		Kind:    "pr.check",
		Data:    map[string]any{"repo": "acme/dorothy", "pr_number": 42, "head_sha": "sha-v2", "check_name": "ci/vet", "check_status": "passed"},
	})
	if len(resDup.Runs) != 1 || resDup.Runs[0].Status != model.ReflexRuleRunSkipped || resDup.Runs[0].Reason != "duplicate_business_trigger" {
		t.Fatalf("expected duplicate_business_trigger on duplicate callback, got %+v", resDup)
	}

	// Confirm exactly 1 history notification and 0 model calls.
	msgs, _ := eng.history.Recent(20)
	if len(msgs) != 1 || msgs[0].Kind != model.MessageKindReflex {
		t.Fatalf("expected exactly 1 reflex history notification, got %+v", msgs)
	}
	if acp.starts.Load() != 0 || acp.prompts.Load() != 0 {
		t.Fatalf("expected 0 model calls, got starts=%d prompts=%d", acp.starts.Load(), acp.prompts.Load())
	}
}

// V2-39: Propose candidate from dream/repeated operations, test-run against positive samples
// and negative counter-examples; inspect provenance, predicted actions, skip & false-trigger
// warnings; verify zero real writes/notifications/permission widening and never executes before enabling.
func TestP212_V2_39_CandidateIsolationProvenanceTrialRunWithCounterExamples(t *testing.T) {
	dataDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC))
	acp := &p212CountingACPFactory{}
	eng := newP212Engine(t, dataDir, clk, acp, true)
	defer eng.Close()
	owner := p212OwnerCaller()

	dreamSeg, err := eng.auth.IssueSegmentAttempt("seg-dream-39", "att-1", model.DefaultSegmentScope(model.SegmentRoleDream, "", ""))
	if err != nil {
		t.Fatalf("IssueSegmentAttempt dream: %v", err)
	}
	dreamCaller := model.CallerIdentity{
		Kind:      model.CallerSegmentAttempt,
		ID:        dreamSeg.SegmentID + "/" + dreamSeg.AttemptID,
		SegmentID: dreamSeg.SegmentID,
		AttemptID: dreamSeg.AttemptID,
		Scope:     dreamSeg.Scope,
	}

	// Dream segment submits a candidate (allowed!).
	cand, cErr := eng.CreateReflexCandidate(dreamCaller, model.ReflexCandidateCreateRequest{
		Title:        "Notify when task fails with quota_exceeded",
		Summary:      "When task.failed arrives for proj-alpha with quota_exceeded, notify master",
		Origin:       model.ReflexOriginDream,
		Provenance:   []model.ReflexProvenance{{Kind: "history_msg", RefID: "msg-0010", Summary: "master checked quota failures 3 times"}},
		NotAutomated: []string{"Never switch harness or model automatically"},
		ProposedTrigger: model.ReflexTriggerSpec{
			Kind:      model.ReflexTriggerEvent,
			EventType: "task.failed",
			Filters:   []model.ReflexFilter{{Field: "failure_reason", Op: "eq", Value: "quota_exceeded"}},
		},
		Scope:        model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"},
		Notification: &model.ReflexNotificationSpec{Recipient: "master", Title: "Quota failure"},
		Samples: []model.ReflexTrialSample{
			{
				ID:            "pos-1",
				Label:         "quota failure in proj-alpha",
				ExpectedMatch: true,
				Event:         &model.ReflexEvent{Kind: "task.failed", Workspace: "proj-alpha", Data: map[string]any{"failure_reason": "quota_exceeded"}},
			},
			{
				ID:               "neg-1",
				Label:            "normal test_failed counter-example",
				ExpectedMatch:    false,
				IsCounterExample: true,
				Event:            &model.ReflexEvent{Kind: "task.failed", Workspace: "proj-alpha", Data: map[string]any{"failure_reason": "test_failed"}},
			},
			{
				ID:               "false-trig-1",
				Label:            "counter-example that unexpectedly matches",
				ExpectedMatch:    false,
				IsCounterExample: true,
				Event:            &model.ReflexEvent{Kind: "task.failed", Workspace: "proj-alpha", Data: map[string]any{"failure_reason": "quota_exceeded"}},
			},
		},
	})
	if cErr != nil {
		t.Fatalf("CreateReflexCandidate by dream: %v", cErr)
	}

	// Verify candidate is isolated from active rules and NEVER executes on event dispatch!
	if rules, _ := eng.ListReflexRules(owner, true); len(rules) != 0 {
		t.Fatalf("expected 0 active rules for unpromoted candidate, got %d", len(rules))
	}
	dispRes, _ := eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		Kind:      "task.failed",
		Workspace: "proj-alpha",
		Data:      map[string]any{"failure_reason": "quota_exceeded"},
	})
	if len(dispRes.Runs) != 0 {
		t.Fatalf("candidate must NEVER execute before promotion/enabling, got %+v", dispRes.Runs)
	}

	// Dream segment CANNOT promote its own candidate!
	if _, promErr := eng.PromoteReflexCandidate(dreamCaller, cand.ID, model.ReflexCandidatePromoteRequest{}); promErr == nil || promErr.Code != "owner_capability_required" {
		t.Fatalf("expected owner_capability_required when dream tries to promote candidate, got %v", promErr)
	}

	// Owner dry-runs candidate against positive sample & counter-examples.
	rep, tErr := eng.TestRunReflexCandidate(context.Background(), owner, cand.ID, model.ReflexTrialRequest{})
	if tErr != nil {
		t.Fatalf("TestRunReflexCandidate: %v", tErr)
	}
	if !rep.DryRun || rep.SideEffects != 0 || rep.ModelCalls != 0 {
		t.Fatalf("expected zero-side-effect dry-run report, got %+v", rep)
	}
	if len(rep.Provenance) != 1 || rep.Provenance[0].RefID != "msg-0010" {
		t.Fatalf("expected provenance preserved, got %+v", rep.Provenance)
	}
	if len(rep.SampleResults) != 3 {
		t.Fatalf("expected 3 sample results, got %d", len(rep.SampleResults))
	}
	if !rep.SampleResults[0].ActualMatch || rep.SampleResults[1].ActualMatch || rep.SampleResults[1].SkipReason == "" {
		t.Fatalf("unexpected positive/negative sample match results: %+v", rep.SampleResults)
	}
	if len(rep.FalseTriggerWarnings) != 1 || rep.SampleResults[2].FalseTriggerWarning == "" {
		t.Fatalf("expected false-trigger warning for matching counter-example, got %+v", rep)
	}
	// Verify zero history messages or runs created during dry-run.
	if msgs, _ := eng.history.Recent(20); len(msgs) != 0 {
		t.Fatalf("candidate test-run must write 0 history messages, got %d", len(msgs))
	}
	if runs, _ := eng.ListReflexRuleRuns(owner, ""); len(runs) != 0 {
		t.Fatalf("candidate test-run must write 0 rule runs, got %d", len(runs))
	}
}

// V2-40: Enable, update, pause, rollback, revoke a rule; revoke/narrow permissions before action;
// verify full auditability, pause stops actions immediately, rollback never replays old results
// or restores revoked permissions, and narrowing blocks out-of-scope execution.
func TestP212_V2_40_LifecycleEnableUpdatePauseRollbackRevokeAndPermissionRevocation(t *testing.T) {
	dataDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC))
	acp := &p212CountingACPFactory{}
	eng := newP212Engine(t, dataDir, clk, acp, true)
	defer eng.Close()
	owner := p212OwnerCaller()

	grant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:             "Allow notifications on proj-alpha and proj-beta",
		AllowedWorkspaces: []string{"proj-alpha", "proj-beta"},
		AllowNotify:       true,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant: %v", gErr)
	}

	// Save v1 (event: task.failed) and enable.
	rule, cErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name:         "lifecycle rule",
		Trigger:      model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent, EventType: "task.failed", DedupFields: []string{"task_id"}},
		Scope:        model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"},
		Notification: &model.ReflexNotificationSpec{Recipient: "master", Title: "v1 alert"},
	})
	if cErr != nil {
		t.Fatalf("CreateReflexRule: %v", cErr)
	}
	rule, enErr := eng.EnableReflexRule(owner, rule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID})
	if enErr != nil {
		t.Fatalf("EnableReflexRule: %v", enErr)
	}

	// Fire v1 once.
	evV1 := model.ReflexEvent{EventID: "ev-v1", Kind: "task.failed", Workspace: "proj-alpha", Timestamp: clk.Now(), Data: map[string]any{"task_id": "t-1"}}
	r1, _ := eng.DispatchReflexEvent(context.Background(), owner, evV1)
	if len(r1.Runs) != 1 || r1.Runs[0].Status != model.ReflexRuleRunSucceeded {
		t.Fatalf("expected v1 run succeeded, got %+v", r1)
	}

	// Update to v2 (different title).
	clk.Advance(time.Minute)
	rule, upErr := eng.UpdateReflexRule(owner, rule.ID, model.ReflexRuleUpdateRequest{
		Notification: &model.ReflexNotificationSpec{Recipient: "master", Title: "v2 alert"},
		ChangeReason: "revise title",
	})
	if upErr != nil || rule.Version != 2 {
		t.Fatalf("UpdateReflexRule: v=%d err=%v", rule.Version, upErr)
	}

	// Pause rule -> future events produce ZERO actions!
	rule, pErr := eng.PauseReflexRule(owner, rule.ID, "maintenance window")
	if pErr != nil || rule.Status != model.ReflexRulePaused {
		t.Fatalf("PauseReflexRule: status=%s err=%v", rule.Status, pErr)
	}
	resPaused, _ := eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID: "ev-while-paused", Kind: "task.failed", Workspace: "proj-alpha", Data: map[string]any{"task_id": "t-2"},
	})
	if len(resPaused.Runs) != 0 {
		t.Fatalf("paused rule must not run on new events, got %+v", resPaused.Runs)
	}

	// Resume and rollback to v1 -> creates v3, NEVER replays t-1!
	clk.Advance(time.Minute)
	if _, rErr := eng.ResumeReflexRule(owner, rule.ID, "resume"); rErr != nil {
		t.Fatalf("ResumeReflexRule: %v", rErr)
	}
	rb, rbErr := eng.RollbackReflexRule(owner, rule.ID, model.ReflexRuleRollbackRequest{TargetVersion: 1, Reason: "prefer v1"})
	if rbErr != nil || rb.Version != 3 || rb.Versions[2].RollbackFromVersion != 1 {
		t.Fatalf("RollbackReflexRule: got v=%d err=%v", rb.Version, rbErr)
	}
	// Replay evV1 with original timestamp (predates v3 EffectiveFrom) -> skipped before ledger!
	resOldReplay, _ := eng.DispatchReflexEvent(context.Background(), owner, evV1)
	if len(resOldReplay.Runs) != 0 {
		t.Fatalf("rollback must not replay old events predating EffectiveFrom, got %+v", resOldReplay.Runs)
	}
	// Replay same business key with a fresh timestamp -> deduplicated by durable ledger!
	evV1Late := evV1
	evV1Late.EventID = "ev-v1-late"
	evV1Late.Timestamp = clk.Now()
	resLateReplay, _ := eng.DispatchReflexEvent(context.Background(), owner, evV1Late)
	if len(resLateReplay.Runs) != 1 || resLateReplay.Runs[0].Status != model.ReflexRuleRunSkipped || resLateReplay.Runs[0].Reason != "duplicate_business_trigger" {
		t.Fatalf("late replay of already-executed business key after rollback must deduplicate, got %+v", resLateReplay.Runs)
	}

	// Narrow grant to ONLY proj-beta -> proj-alpha rule is IMMEDIATELY blocked before action!
	if _, nErr := eng.NarrowReflexGrant(owner, grant.ID, model.ReflexGrantNarrowRequest{AllowedWorkspaces: []string{"proj-beta"}}); nErr != nil {
		t.Fatalf("NarrowReflexGrant: %v", nErr)
	}
	// Attempting to widen grant back to proj-alpha MUST be rejected!
	if _, widenErr := eng.NarrowReflexGrant(owner, grant.ID, model.ReflexGrantNarrowRequest{AllowedWorkspaces: []string{"proj-alpha", "proj-beta"}}); widenErr == nil || widenErr.Code != "grant_widening_rejected" {
		t.Fatalf("expected grant_widening_rejected, got %v", widenErr)
	}
	clk.Advance(time.Minute)
	resBlocked, _ := eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID: "ev-after-narrow", Kind: "task.failed", Workspace: "proj-alpha", Data: map[string]any{"task_id": "t-3"},
	})
	if len(resBlocked.Runs) != 1 || resBlocked.Runs[0].Status != model.ReflexRuleRunBlockedAuth {
		t.Fatalf("expected blocked_auth immediately after narrowing grant, got %+v", resBlocked)
	}

	// Revoke rule permanently -> cannot be re-enabled, history & audit log preserved.
	revoked, rvErr := eng.RevokeReflexRule(owner, rule.ID, "no longer needed")
	if rvErr != nil || revoked.Status != model.ReflexRuleRevoked {
		t.Fatalf("RevokeReflexRule: status=%s err=%v", revoked.Status, rvErr)
	}
	if len(revoked.AuditLog) < 6 {
		t.Fatalf("expected complete traceable audit log, got %d entries", len(revoked.AuditLog))
	}
	if _, reEnErr := eng.EnableReflexRule(owner, rule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID}); reEnErr == nil || reEnErr.Code != "rule_revoked" {
		t.Fatalf("expected rule_revoked on re-enable attempt, got %v", reEnErr)
	}
}

// V2-41: Contradictory writes, cross-rule/self-trigger loops, ambiguous PR comment (no model),
// and remote disconnection are all contained with clear blocked reasons and next steps,
// while other due deterministic rules and reminders execute normally.
func TestP212_V2_41_ConflictingWritesLoopBreakerAmbiguousCommentRemoteDisconnectAndIsolation(t *testing.T) {
	dataDir := t.TempDir()
	startTime := time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)
	clk := newFakeClock(startTime)
	acp := &p212CountingACPFactory{}
	eng := newP212Engine(t, dataDir, clk, acp, true)
	defer eng.Close()
	owner := p212OwnerCaller()

	eng.RegisterTask(model.ManagedTask{ID: "task-shared", Workspace: "proj-alpha", Title: "shared", Status: "in_progress"})

	writeGrant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:          "Write + notify grant for V2-41 tests",
		Workspace:      "proj-alpha",
		AllowedActions: []model.ActionName{model.ActionTaskReport},
		AllowNotify:    true,
		AllowWrite:     true,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant: %v", gErr)
	}

	// 1. Contradictory writes on task-shared (Rule C1 writes "approved", Rule C2 writes "rejected").
	makeWriteRule := func(name, note string) model.ReflexRule {
		r, err := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
			Name:    name,
			Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent, EventType: "conflict.trigger"},
			Scope:   model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"},
			Plan: model.TemporaryReflexRequest{
				Steps: []model.ReflexStep{{
					ID:        "w1",
					Kind:      model.ReflexStepKindAction,
					Op:        model.ActionTaskReport,
					TargetID:  "task-shared",
					Workspace: "proj-alpha",
					Params:    json.RawMessage(fmt.Sprintf(`{"progress_note":%q}`, note)),
				}},
			},
		})
		if err != nil {
			t.Fatalf("CreateReflexRule %s: %v", name, err)
		}
		en, enErr := eng.EnableReflexRule(owner, r.ID, model.ReflexRuleEnableRequest{GrantID: writeGrant.ID})
		if enErr != nil {
			t.Fatalf("Enable %s: %v", name, enErr)
		}
		return en
	}
	c1 := makeWriteRule("conflict-rule-1", "state=approved")
	c2 := makeWriteRule("conflict-rule-2", "state=rejected")

	confRes, _ := eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID: "ev-conflict", Kind: "conflict.trigger", Workspace: "proj-alpha",
	})
	if !confRes.ConflictDetected || len(confRes.Runs) != 2 {
		t.Fatalf("expected conflict detected across 2 rules, got %+v", confRes)
	}
	for _, run := range confRes.Runs {
		if run.Status != model.ReflexRuleRunBlockedConflict {
			t.Fatalf("expected blocked_conflict, got %+v", run)
		}
	}
	// Verify task-shared was NOT mutated by either conflicting rule!
	taskNow, _, _ := eng.lookupTask(context.Background(), "task-shared")
	if taskNow.ProgressNote != "" {
		t.Fatalf("conflicting writes must not mutate target, got ProgressNote=%q", taskNow.ProgressNote)
	}
	// Both conflicting rules paused with reason.
	c1After, _ := eng.GetReflexRule(owner, c1.ID)
	c2After, _ := eng.GetReflexRule(owner, c2.ID)
	if c1After.Status != model.ReflexRulePaused || c2After.Status != model.ReflexRulePaused {
		t.Fatalf("expected conflicting rules paused, got c1=%s c2=%s", c1After.Status, c2After.Status)
	}

	// 2. Cross-rule loop: Rule L1 (loop.a -> emits loop.b) <-> Rule L2 (loop.b -> emits loop.a).
	l1, _ := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name:         "loop-1",
		Trigger:      model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent, EventType: "loop.a"},
		Scope:        model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"},
		Notification: &model.ReflexNotificationSpec{Recipient: "master", Title: "hop a->b", EmitEventType: "loop.b"},
	})
	l2, _ := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name:         "loop-2",
		Trigger:      model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent, EventType: "loop.b"},
		Scope:        model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"},
		Notification: &model.ReflexNotificationSpec{Recipient: "master", Title: "hop b->a", EmitEventType: "loop.a"},
	})
	_, _ = eng.EnableReflexRule(owner, l1.ID, model.ReflexRuleEnableRequest{GrantID: writeGrant.ID})
	_, _ = eng.EnableReflexRule(owner, l2.ID, model.ReflexRuleEnableRequest{GrantID: writeGrant.ID})

	loopRes, _ := eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID: "ev-loop-start", Kind: "loop.a", Workspace: "proj-alpha",
	})
	if !loopRes.LoopDetected {
		t.Fatalf("expected LoopDetected=true, got %+v", loopRes)
	}
	l1After, _ := eng.GetReflexRule(owner, l1.ID)
	if l1After.Status != model.ReflexRulePaused || l1After.BlockedReason != "causal_loop_detected" {
		t.Fatalf("expected loop rule paused with causal_loop_detected, got status=%s reason=%q", l1After.Status, l1After.BlockedReason)
	}

	// 3. Ambiguous PR comment & Remote disconnect without model.
	prRule, _ := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name:    "pr ambiguous & disconnect",
		Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent, EventType: "pr.*"},
		Scope:   model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"},
		Condition: &model.ReflexConditionSpec{
			Kind:              model.ReflexConditionPRReady,
			Repo:              "acme/dorothy",
			PRNumber:          77,
			CurrentHeadSHA:    "sha-77",
			RequiredReviewers: []string{"bob"},
			RequiredChecks:    []string{"ci/test"},
			EscalateAmbiguous: true,
		},
		Notification: &model.ReflexNotificationSpec{Recipient: "master", Title: "PR #77 ready"},
	})
	_, _ = eng.EnableReflexRule(owner, prRule.ID, model.ReflexRuleEnableRequest{GrantID: writeGrant.ID})

	// Ambiguous comment "大致可以" -> NOT passed, creates pending judgment, 0 model calls!
	ambRes, _ := eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID:         "ev-pr-ambig",
		Kind:            "pr.comment",
		Workspace:       "proj-alpha",
		Ambiguous:       true,
		AmbiguousReason: "大致可以",
		Data:            map[string]any{"repo": "acme/dorothy", "pr_number": 77, "head_sha": "sha-77", "comment": "大致可以"},
	})
	if len(ambRes.Runs) != 1 || ambRes.Runs[0].Status != model.ReflexRuleRunBlockedNeedsModel || ambRes.Runs[0].NextStep == "" {
		t.Fatalf("expected blocked_needs_model with NextStep, got %+v", ambRes)
	}
	judgments, _ := eng.ListReflexPendingJudgments(owner, prRule.ID)
	if len(judgments) != 1 || judgments[0].Status != model.ReflexJudgmentPendingModel || judgments[0].AmbiguousContent != "大致可以" {
		t.Fatalf("expected 1 pending_model judgment, got %+v", judgments)
	}

	// Remote disconnect -> blocked_dependency with clear reason & next step (never treated as pass!).
	discRes, _ := eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID:            "ev-pr-disc",
		Kind:               "pr.check",
		Workspace:          "proj-alpha",
		RemoteDisconnected: true,
		Data:               map[string]any{"repo": "acme/dorothy", "pr_number": 77, "head_sha": "sha-77"},
	})
	if len(discRes.Runs) != 1 || discRes.Runs[0].Status != model.ReflexRuleRunBlockedDependency || discRes.Runs[0].NextStep == "" {
		t.Fatalf("expected blocked_dependency with NextStep, got %+v", discRes)
	}

	// 4. Isolation: healthy due scheduled rule & due reminder MUST still run normally!
	healthyFire := startTime.Add(5 * time.Minute)
	healthyRule, _ := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name:         "healthy scheduled rule",
		Trigger:      model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, FireAt: &healthyFire},
		Scope:        model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"},
		Notification: &model.ReflexNotificationSpec{Recipient: "master", Title: "Healthy ping"},
	})
	_, _ = eng.EnableReflexRule(owner, healthyRule.ID, model.ReflexRuleEnableRequest{GrantID: writeGrant.ID})
	_, _ = eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action: model.ActionReminderAdd,
		Params: json.RawMessage(fmt.Sprintf(`{"text":"healthy reminder","fire_at":%q}`, healthyFire.Format(time.RFC3339))),
	})

	clk.Set(healthyFire.Add(time.Second))
	eng.runSchedulerTick(context.Background())

	healthyRuns, _ := eng.ListReflexRuleRuns(owner, healthyRule.ID)
	if len(healthyRuns) != 1 || healthyRuns[0].Status != model.ReflexRuleRunSucceeded {
		t.Fatalf("healthy scheduled rule must not be blocked by other blocked rules, got %+v", healthyRuns)
	}
	remTriggers, _ := eng.store.ListReminderTriggers("", false)
	if len(remTriggers) != 1 || remTriggers[0].Status != model.ReminderTriggerConfirmed {
		t.Fatalf("healthy reminder must not be blocked, got %+v", remTriggers)
	}
	if acp.starts.Load() != 0 || acp.prompts.Load() != 0 {
		t.Fatalf("expected 0 model calls, got starts=%d prompts=%d", acp.starts.Load(), acp.prompts.Load())
	}
}

// V2-78: Reject creating persistent rules from sub-session temporary refs, arbitrary scripts,
// or dream candidates without owner basis; after revoking grant, old versions, Core restart,
// and rollback CANNOT restore permissions.
func TestP212_V2_78_RejectTempRefsRawScriptsDreamDirectCreateAndRevokeSurvivesRestartAndRollback(t *testing.T) {
	dataDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 18, 16, 0, 0, 0, time.UTC))
	acp := &p212CountingACPFactory{}
	eng := newP212Engine(t, dataDir, clk, acp, true)
	owner := p212OwnerCaller()

	// 1. Sub-session / restricted task fork cannot directly create or enable persistent rules.
	taskSeg, _ := eng.auth.IssueSegmentAttempt("seg-task-78", "att-1", model.DefaultSegmentScope(model.SegmentRoleTask, "proj-alpha", "t-1"))
	taskCaller := model.CallerIdentity{
		Kind: model.CallerSegmentAttempt, ID: "seg-task-78/att-1",
		SegmentID: taskSeg.SegmentID, AttemptID: taskSeg.AttemptID, Scope: taskSeg.Scope,
	}
	if _, err := eng.CreateReflexRule(taskCaller, model.ReflexRuleCreateRequest{
		Name: "illegal from task fork", Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent, EventType: "task.failed"},
		Scope: model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"}, Notification: &model.ReflexNotificationSpec{Recipient: "master"},
	}); err == nil || err.Code != "owner_capability_required" {
		t.Fatalf("expected task fork blocked from creating rule, got %v", err)
	}

	// 2. Reject temporary refs / credentials even if owner submits them.
	if _, err := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name: "temp ref rule", TempRef: "seg_deadbeef",
		Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent, EventType: "task.failed"},
		Scope:   model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"}, Notification: &model.ReflexNotificationSpec{Recipient: "master"},
	}); err == nil || err.Code != "ineligible_persistent_reflex" {
		t.Fatalf("expected temp_ref rejected, got %v", err)
	}

	// 3. Reject arbitrary raw scripts / browser.eval / script params.
	if _, err := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name: "raw script rule", RawScript: "#!/bin/sh\necho pwn",
		Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent, EventType: "task.failed"},
		Scope:   model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"}, Notification: &model.ReflexNotificationSpec{Recipient: "master"},
	}); err == nil || err.Code != "ineligible_persistent_reflex" {
		t.Fatalf("expected raw_script rejected, got %v", err)
	}
	if _, err := eng.CreateReflexCandidate(taskCaller, model.ReflexCandidateCreateRequest{
		Title: "script in params",
		ProposedTrigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent, EventType: "task.failed"},
		Plan: model.TemporaryReflexRequest{
			Steps: []model.ReflexStep{{ID: "s1", Op: model.ActionTaskList, Params: json.RawMessage(`{"script":"alert(1)"}`)}},
		},
	}); err == nil || err.Code != "ineligible_reflex_candidate" {
		t.Fatalf("expected script in params rejected, got %v", err)
	}

	// 4. Reject enabling without a grant.
	draft, cErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name:         "revocation persistence test",
		Trigger:      model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent, EventType: "task.failed", DedupFields: []string{"task_id"}},
		Scope:        model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"},
		Notification: &model.ReflexNotificationSpec{Recipient: "master", Title: "v1"},
	})
	if cErr != nil {
		t.Fatalf("CreateReflexRule: %v", cErr)
	}
	if _, enErr := eng.EnableReflexRule(owner, draft.ID, model.ReflexRuleEnableRequest{}); enErr == nil || enErr.Code != "grant_required" {
		t.Fatalf("expected grant_required without owner grant, got %v", enErr)
	}

	// 5. Grant & enable v1, update to v2, then REVOKE durable grant.
	grant, _ := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis: "owner grant", Workspace: "proj-alpha", AllowNotify: true,
	})
	_, _ = eng.EnableReflexRule(owner, draft.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID})
	_, _ = eng.UpdateReflexRule(owner, draft.ID, model.ReflexRuleUpdateRequest{
		Notification: &model.ReflexNotificationSpec{Recipient: "master", Title: "v2"},
	})
	if _, rvErr := eng.RevokeReflexGrant(owner, grant.ID, "owner revoked access"); rvErr != nil {
		t.Fatalf("RevokeReflexGrant: %v", rvErr)
	}

	// Immediately blocked on event firing.
	resBlocked, _ := eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID: "ev-rev-1", Kind: "task.failed", Workspace: "proj-alpha", Data: map[string]any{"task_id": "t-rev-1"},
	})
	if len(resBlocked.Runs) != 1 || resBlocked.Runs[0].Status != model.ReflexRuleRunBlockedAuth {
		t.Fatalf("expected blocked_auth after grant revoke, got %+v", resBlocked)
	}
	// Rollback to v1 CANNOT restore revoked grant!
	if _, rbErr := eng.RollbackReflexRule(owner, draft.ID, model.ReflexRuleRollbackRequest{TargetVersion: 1}); rbErr == nil || rbErr.Code != "grant_revoked" {
		t.Fatalf("expected rollback blocked by grant_revoked, got %v", rbErr)
	}

	// 6. Restart Core -> grant MUST stay revoked across restart; firing, enable, and rollback all remain blocked!
	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	eng2 := newP212Engine(t, dataDir, clk, acp, true)
	defer eng2.Close()

	resPostRestart, _ := eng2.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID: "ev-rev-2", Kind: "task.failed", Workspace: "proj-alpha", Data: map[string]any{"task_id": "t-rev-2"},
	})
	if len(resPostRestart.Runs) != 1 || resPostRestart.Runs[0].Status != model.ReflexRuleRunBlockedAuth {
		t.Fatalf("expected blocked_auth to persist across Core restart, got %+v", resPostRestart)
	}
	if _, rbErr2 := eng2.RollbackReflexRule(owner, draft.ID, model.ReflexRuleRollbackRequest{TargetVersion: 1}); rbErr2 == nil || rbErr2.Code != "grant_revoked" {
		t.Fatalf("expected rollback after restart blocked by grant_revoked, got %v", rbErr2)
	}
	if _, enErr2 := eng2.EnableReflexRule(owner, draft.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID}); enErr2 == nil || enErr2.Code != "grant_revoked" {
		t.Fatalf("expected enable after restart blocked by grant_revoked, got %v", enErr2)
	}
}

// Standalone owner-token HTTP guard + crash-recovery idempotent run ledger test.
func TestP212_StandaloneOwnerTokenGuardAndCrashRestartIdempotency(t *testing.T) {
	dataDir := t.TempDir()
	startTime := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	clk := newFakeClock(startTime)
	acp := &p212CountingACPFactory{}

	eng := newP212Engine(t, dataDir, clk, acp, true)
	ipc := eng.IPCInfo()

	// Helper to call HTTP IPC with either plain ipc.json token or DORO_OWNER_TOKEN.
	httpClient := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	doPost := func(path, token string, body any) int {
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, ipc.Addr+path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatalf("HTTP POST %s: %v", path, err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	grantReq := model.ReflexGrantCreateRequest{
		Basis: "standalone owner grant", Workspace: "proj-alpha", AllowNotify: true,
	}
	// Plain ipc.json token MUST be rejected with 403 in standalone mode!
	if code := doPost("/v1/reflex/grants", ipc.Token, grantReq); code != http.StatusForbidden {
		t.Fatalf("expected 403 for plain ipc token creating grant in standalone mode, got %d", code)
	}
	// Owner token succeeds!
	if code := doPost("/v1/reflex/grants", eng.ownerToken, grantReq); code != http.StatusCreated {
		t.Fatalf("expected 201 for owner token creating grant, got %d", code)
	}

	// Simulate crash AFTER CommitReflexRuleFire (recorded) and BEFORE finalization!
	owner := p212OwnerCaller()
	grants, _ := eng.ListReflexGrants(owner)
	slot := startTime.Add(10 * time.Minute)
	rule, _ := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name:         "crash recovery rule",
		Trigger:      model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, FireAt: &slot},
		Scope:        model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"},
		Notification: &model.ReflexNotificationSpec{Recipient: "master", Title: "Crash-safe ping"},
	})
	rule, _ = eng.EnableReflexRule(owner, rule.ID, model.ReflexRuleEnableRequest{GrantID: grants[0].ID})

	// Commit schedule fire directly into bbolt (simulating crash before finalizeReflexRuleRunLocked).
	clk.Set(slot.Add(time.Second))
	plan, err := planReflexRuleScheduleFire(rule, clk.Now())
	if err != nil {
		t.Fatalf("planReflexRuleScheduleFire: %v", err)
	}
	_, created, committed, err := eng.store.CommitReflexRuleFire(plan)
	if err != nil || !committed || len(created) != 1 || created[0].Status != model.ReflexRuleRunRecorded {
		t.Fatalf("CommitReflexRuleFire: committed=%v created=%+v err=%v", committed, created, err)
	}
	// Crash! Close engine without finalizing.
	if err := eng.Close(); err != nil {
		t.Fatalf("Close before recovery: %v", err)
	}

	// Restart Core: startup reconciliation MUST finalize the recorded run ONCE.
	eng2 := newP212Engine(t, dataDir, clk, acp, true)
	runsAfterRestart, _ := eng2.ListReflexRuleRuns(owner, rule.ID)
	if len(runsAfterRestart) != 1 || runsAfterRestart[0].Status != model.ReflexRuleRunSucceeded {
		t.Fatalf("expected 1 reconciled succeeded run after restart, got %+v", runsAfterRestart)
	}
	msgs, _ := eng2.history.Recent(20)
	if len(msgs) != 1 {
		t.Fatalf("expected exactly 1 history message after crash recovery, got %d", len(msgs))
	}
	if err := eng2.Close(); err != nil {
		t.Fatalf("Close after recovery: %v", err)
	}

	// Second restart: ZERO duplicate runs or history messages.
	eng3 := newP212Engine(t, dataDir, clk, acp, true)
	defer eng3.Close()
	eng3.runSchedulerTick(context.Background())
	runsSecondRestart, _ := eng3.ListReflexRuleRuns(owner, rule.ID)
	msgsSecondRestart, _ := eng3.history.Recent(20)
	if len(runsSecondRestart) != 1 || len(msgsSecondRestart) != 1 {
		t.Fatalf("expected idempotent single run/msg across restarts, got runs=%d msgs=%d", len(runsSecondRestart), len(msgsSecondRestart))
	}
}

// Race safety check across concurrent event dispatches, dry-runs, ticks, and pause.
func TestP212_ConcurrentEventAndPauseRaceSafety(t *testing.T) {
	dataDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 18, 20, 0, 0, 0, time.UTC))
	acp := &p212CountingACPFactory{}
	eng := newP212Engine(t, dataDir, clk, acp, true)
	defer eng.Close()
	owner := p212OwnerCaller()

	grant, _ := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis: "race test grant", Workspace: "proj-alpha", AllowNotify: true,
	})
	rule, _ := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name:         "concurrent event rule",
		Trigger:      model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent, EventType: "task.failed", DedupFields: []string{"task_id"}},
		Scope:        model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"},
		Notification: &model.ReflexNotificationSpec{Recipient: "master", Title: "Concurrent alert"},
	})
	_, _ = eng.EnableReflexRule(owner, rule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID})

	var wg sync.WaitGroup
	// 8 concurrent duplicate dispatches for the same business key -> must execute at most ONCE!
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _ = eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
				EventID:   fmt.Sprintf("ev-race-%d", idx),
				Kind:      "task.failed",
				Workspace: "proj-alpha",
				Data:      map[string]any{"task_id": "same-task"},
			})
		}(i)
	}
	// Concurrent dry-run and list queries.
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = eng.TestRunReflexRule(context.Background(), owner, rule.ID, model.ReflexTrialRequest{})
			_, _ = eng.ListReflexRuleRuns(owner, rule.ID)
		}()
	}
	wg.Wait()

	runs, _ := eng.ListReflexRuleRuns(owner, rule.ID)
	if len(runs) != 1 || runs[0].Status != model.ReflexRuleRunSucceeded {
		t.Fatalf("expected exactly 1 deduplicated succeeded run under concurrent dispatch, got %+v", runs)
	}
	msgs, _ := eng.history.Recent(20)
	if len(msgs) != 1 {
		t.Fatalf("expected exactly 1 history notification under concurrent dispatch, got %d", len(msgs))
	}
}

// Verify storage.ReflexRuleScheduleRunID / ReflexRuleEventRunID determinism.
func TestP212_DeterministicLedgerKeys(t *testing.T) {
	ts := time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)
	k1 := storage.ReflexRuleScheduleRunID("rule-0001", ts)
	k2 := storage.ReflexRuleScheduleRunID("rule-0001", ts.In(time.FixedZone("JST", 9*3600)))
	if k1 != k2 {
		t.Fatalf("schedule run key must normalize timezone to UTC: %q vs %q", k1, k2)
	}
	e1 := storage.ReflexRuleEventRunID("rule-0001", "pr_ready:acme/dorothy#42@sha-v2")
	e2 := storage.ReflexRuleEventRunID(" rule-0001 ", " pr_ready:acme/dorothy#42@sha-v2 ")
	if e1 != e2 {
		t.Fatalf("event run key must normalize whitespace: %q vs %q", e1, e2)
	}
}

// Regression tests for all 5 verifier findings (#70).
func TestP212_VerifierRegressions(t *testing.T) {
	dataDir := t.TempDir()
	startTime := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	clk := newFakeClock(startTime)
	acp := &p212CountingACPFactory{}
	eng := newP212Engine(t, dataDir, clk, acp, true)
	defer eng.Close()
	owner := p212OwnerCaller()
	ipc := eng.IPCInfo()

	eng.RegisterTask(model.ManagedTask{ID: "task-1", Workspace: "proj-alpha", Title: "t1", Status: "failed"})
	eng.RegisterTask(model.ManagedTask{ID: "task-2", Workspace: "proj-alpha", Title: "t2", Status: "failed"})

	// Setup grants & rules in proj-alpha and proj-beta.
	grantAlpha, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:             "alpha grant",
		AllowedWorkspaces: []string{"proj-alpha"},
		AllowedActions:    []model.ActionName{model.ActionTaskList, model.ActionTaskReport},
		AllowedTargets:    []string{"task-1"},
		AllowNotify:       true,
		AllowWrite:        true,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant alpha: %v", gErr)
	}
	grantBeta, _ := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:             "beta grant",
		AllowedWorkspaces: []string{"proj-beta"},
		AllowNotify:       true,
	})

	ruleBeta, _ := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name:         "beta rule",
		Trigger:      model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent, EventType: "task.failed"},
		Scope:        model.ReflexScopeSpec{Workspace: "proj-beta", Recipient: "master"},
		Notification: &model.ReflexNotificationSpec{Recipient: "master", Title: "beta"},
	})
	_, _ = eng.EnableReflexRule(owner, ruleBeta.ID, model.ReflexRuleEnableRequest{GrantID: grantBeta.ID})
	candBeta, _ := eng.CreateReflexCandidate(owner, model.ReflexCandidateCreateRequest{
		Title:           "beta cand",
		ProposedTrigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent, EventType: "task.failed"},
		Scope:           model.ReflexScopeSpec{Workspace: "proj-beta", Recipient: "master"},
		Notification:    &model.ReflexNotificationSpec{Recipient: "master", Title: "beta"},
	})

	// --- Finding #1: Auth, action-scope, workspace isolation & X-Doro-Caller/Segment spoof checks ---
	taskSeg, _ := eng.auth.IssueSegmentAttempt("seg-task-reg", "att-1", model.DefaultSegmentScope(model.SegmentRoleTask, "proj-alpha", "task-1"))
	taskCaller := model.CallerIdentity{
		Kind: model.CallerSegmentAttempt, ID: "seg-task-reg/att-1",
		SegmentID: taskSeg.SegmentID, AttemptID: taskSeg.AttemptID, Scope: taskSeg.Scope,
	}
	if _, err := eng.DispatchReflexEvent(context.Background(), taskCaller, model.ReflexEvent{Kind: "task.failed", Workspace: "proj-beta"}); err == nil || err.Code != "owner_capability_required" {
		t.Fatalf("expected task caller blocked from DispatchReflexEvent, got %v", err)
	}
	if _, err := eng.ListReflexGrants(taskCaller); err == nil || err.Code != "owner_capability_required" {
		t.Fatalf("expected task caller blocked from ListReflexGrants, got %v", err)
	}
	if _, err := eng.ListReflexRules(taskCaller, true); err == nil || err.Code != "action_out_of_scope" {
		t.Fatalf("expected task caller blocked from ListReflexRules, got %v", err)
	}
	if _, err := eng.GetReflexRule(taskCaller, ruleBeta.ID); err == nil || err.Code != "action_out_of_scope" {
		t.Fatalf("expected task caller blocked from GetReflexRule, got %v", err)
	}
	if _, err := eng.ListReflexCandidates(taskCaller, true); err == nil || err.Code != "action_out_of_scope" {
		t.Fatalf("expected task caller blocked from ListReflexCandidates, got %v", err)
	}
	if _, err := eng.ListReflexRuleRuns(taskCaller, ""); err == nil || err.Code != "action_out_of_scope" {
		t.Fatalf("expected task caller blocked from ListReflexRuleRuns, got %v", err)
	}
	if _, err := eng.ListReflexPendingJudgments(taskCaller, ""); err == nil || err.Code != "action_out_of_scope" {
		t.Fatalf("expected task caller blocked from ListReflexPendingJudgments, got %v", err)
	}
	if _, err := eng.TestRunReflexCandidate(context.Background(), taskCaller, candBeta.ID, model.ReflexTrialRequest{}); err == nil || err.Code != "action_out_of_scope" {
		t.Fatalf("expected task caller blocked from TestRunReflexCandidate, got %v", err)
	}
	if _, err := eng.TestRunReflexRule(context.Background(), taskCaller, ruleBeta.ID, model.ReflexTrialRequest{}); err == nil || err.Code != "action_out_of_scope" {
		t.Fatalf("expected task caller blocked from TestRunReflexRule, got %v", err)
	}

	// Workspace-scoped view caller with read reflex actions cannot see or dry-run proj-beta rules!
	viewGrant, _ := eng.auth.IssueViewGrant("view-alpha", "proj-alpha", []model.ActionName{
		model.ActionReflexList, model.ActionReflexRuns, model.ActionReflexTestRun, model.ActionReflexCandidateList,
	}, nil)
	if rules, err := eng.ListReflexRules(viewGrant.Identity, true); err != nil || len(rules) != 0 {
		t.Fatalf("expected proj-alpha view to see 0 proj-beta rules, got %d (err=%v)", len(rules), err)
	}
	if _, err := eng.GetReflexRule(viewGrant.Identity, ruleBeta.ID); err == nil || err.Code != "workspace_out_of_scope" {
		t.Fatalf("expected workspace_out_of_scope for proj-alpha view reading proj-beta rule, got %v", err)
	}
	if _, err := eng.TestRunReflexRule(context.Background(), viewGrant.Identity, ruleBeta.ID, model.ReflexTrialRequest{}); err == nil || err.Code != "workspace_out_of_scope" {
		t.Fatalf("expected workspace_out_of_scope for proj-alpha view dry-running proj-beta rule, got %v", err)
	}

	// Spoofed X-Doro-Caller / X-Doro-Segment headers on /v1/reflex/* HTTP routes MUST return 403!
	httpClient := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	spoofReq, _ := http.NewRequest(http.MethodGet, ipc.Addr+"/v1/reflex/rules", nil)
	spoofReq.Header.Set("Authorization", "Bearer "+viewGrant.Token)
	spoofReq.Header.Set("X-Doro-Caller", "owner_cli")
	spoofResp, err := httpClient.Do(spoofReq)
	if err != nil {
		t.Fatalf("spoof GET /v1/reflex/rules: %v", err)
	}
	spoofResp.Body.Close()
	if spoofResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for spoofed X-Doro-Caller header, got %d", spoofResp.StatusCode)
	}

	// --- Finding #2: NarrowReflexGrant empty slices MUST NOT widen restricted grant ---
	if _, err := eng.NarrowReflexGrant(owner, grantAlpha.ID, model.ReflexGrantNarrowRequest{AllowedWorkspaces: []string{}}); err == nil || err.Code != "grant_widening_rejected" {
		t.Fatalf("expected grant_widening_rejected for empty allowed_workspaces, got %v", err)
	}
	if _, err := eng.NarrowReflexGrant(owner, grantAlpha.ID, model.ReflexGrantNarrowRequest{AllowedTargets: []string{}}); err == nil || err.Code != "grant_widening_rejected" {
		t.Fatalf("expected grant_widening_rejected for empty allowed_targets, got %v", err)
	}

	// --- Finding #3: grant.AllowedTargets preserved when rule.Scope.TargetObjects is empty ---
	// Rule lists all tasks in proj-alpha and runs foreach task.report without declaring Scope.TargetObjects.
	// Grant only permits target "task-1", so task-2 MUST NOT be mutated!
	foreachRule, cErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name:    "foreach target intersection",
		Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent, EventType: "foreach.go"},
		Scope:   model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"}, // TargetObjects intentionally empty!
		Plan: model.TemporaryReflexRequest{
			Mode:        model.ReflexModePTC,
			ErrorPolicy: model.ReflexContinueIndependent,
			Steps: []model.ReflexStep{
				{ID: "list", Kind: model.ReflexStepKindAction, Op: model.ActionTaskList, Workspace: "proj-alpha"},
				{
					ID:        "report_each",
					Kind:      model.ReflexStepKindForEach,
					Op:        model.ActionTaskReport,
					DependsOn: []string{"list"},
					TargetID:  "task-1", // satisfies static ruleTargetSet check
					ForEach: &model.ReflexForEachSpec{
						From:        "list",
						TargetField: "id",
						MaxItems:    5,
					},
					Params: json.RawMessage(`{"progress_note":"touched_by_reflex"}`),
				},
			},
		},
	})
	if cErr != nil {
		t.Fatalf("CreateReflexRule foreach: %v", cErr)
	}
	if _, enErr := eng.EnableReflexRule(owner, foreachRule.ID, model.ReflexRuleEnableRequest{GrantID: grantAlpha.ID}); enErr != nil {
		t.Fatalf("EnableReflexRule foreach: %v", enErr)
	}
	_, _ = eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID: "ev-foreach-1", Kind: "foreach.go", Workspace: "proj-alpha",
	})
	t2Now, _, _ := eng.lookupTask(context.Background(), "task-2")
	if t2Now.ProgressNote != "" {
		t.Fatalf("task-2 outside grant.AllowedTargets MUST NOT be mutated, got ProgressNote=%q", t2Now.ProgressNote)
	}

	// --- Finding #4: PR review/check event with empty head_sha rejected as missing_head_sha ---
	prGrant, _ := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis: "pr notify", AllowedTargets: []string{"pr:acme/dorothy#88"}, AllowNotify: true,
	})
	prRule, _ := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name:    "pr missing sha guard",
		Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerWebhook, EventType: "pr.*"},
		Scope:   model.ReflexScopeSpec{Recipient: "master", TargetObjects: []string{"pr:acme/dorothy#88"}},
		Condition: &model.ReflexConditionSpec{
			Kind:              model.ReflexConditionPRReady,
			Repo:              "acme/dorothy",
			PRNumber:          88,
			CurrentHeadSHA:    "sha-pinned",
			RequiredReviewers: []string{"alice"},
			RequiredChecks:    []string{"ci/test"},
		},
		Notification: &model.ReflexNotificationSpec{Recipient: "master", Title: "PR #88 ready"},
	})
	_, _ = eng.EnableReflexRule(owner, prRule.ID, model.ReflexRuleEnableRequest{GrantID: prGrant.ID})

	resNoSHA, _ := eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID: "ev-pr-nosha",
		Kind:    "pr.review",
		Data:    map[string]any{"repo": "acme/dorothy", "pr_number": 88, "reviewer": "alice", "review_state": "approved"}, // NO head_sha!
	})
	if len(resNoSHA.Runs) != 1 || resNoSHA.Runs[0].Status != model.ReflexRuleRunSkipped || resNoSHA.Runs[0].Reason != "missing_head_sha" {
		t.Fatalf("expected missing_head_sha skip on omitted head_sha, got %+v", resNoSHA)
	}
	prAfter, _ := eng.GetReflexRule(owner, prRule.ID)
	if prAfter.WaitState != nil && prAfter.WaitState.Approvals["alice"] != "" {
		t.Fatalf("omitted head_sha must NOT record approval into WaitState, got %+v", prAfter.WaitState)
	}

	// --- Finding #5a: MaxFires enforced across multi-slot catch_up ---
	catchUpRule, _ := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name: "max fires 1 with catch_up",
		Trigger: model.ReflexTriggerSpec{
			Kind:         model.ReflexTriggerSchedule,
			Interval:     "1m",
			MissedPolicy: model.ReminderMissedCatchUp,
		},
		Scope:         model.ReflexScopeSpec{Workspace: "proj-beta", Recipient: "master"},
		Notification:  &model.ReflexNotificationSpec{Recipient: "master", Title: "one-shot cap"},
		ExitCondition: model.ReflexExitCondition{MaxFires: 1},
	})
	_, _ = eng.EnableReflexRule(owner, catchUpRule.ID, model.ReflexRuleEnableRequest{GrantID: grantBeta.ID})
	// Advance 5 minutes so 4+ slots are overdue under catch_up -> must execute ONLY ONCE!
	clk.Advance(5 * time.Minute)
	eng.runSchedulerTick(context.Background())

	cuRuns, _ := eng.ListReflexRuleRuns(owner, catchUpRule.ID)
	succeededCU := 0
	for _, r := range cuRuns {
		if r.Status == model.ReflexRuleRunSucceeded {
			succeededCU++
		}
	}
	if succeededCU != 1 {
		t.Fatalf("expected MaxFires=1 rule under catch_up to succeed exactly 1 time, got %d (runs=%+v)", succeededCU, cuRuns)
	}
	cuAfter, _ := eng.GetReflexRule(owner, catchUpRule.ID)
	if cuAfter.Status != model.ReflexRuleExpired || cuAfter.FireCount != 1 {
		t.Fatalf("expected catch_up MaxFires=1 rule expired with FireCount=1, got status=%s count=%d", cuAfter.Status, cuAfter.FireCount)
	}

	// --- Finding #5b: RollbackReflexRule resets WaitState to match target.Condition ---
	// Update prRule to v2 with no condition, then rollback to v1 -> WaitState must be cleanly re-initialized!
	_, upPRErr := eng.UpdateReflexRule(owner, prRule.ID, model.ReflexRuleUpdateRequest{
		ClearCondition: true,
		ChangeReason:   "temporarily clear condition",
	})
	if upPRErr != nil {
		t.Fatalf("UpdateReflexRule clear condition: %v", upPRErr)
	}
	prRolledBack, rbPRErr := eng.RollbackReflexRule(owner, prRule.ID, model.ReflexRuleRollbackRequest{TargetVersion: 1})
	if rbPRErr != nil {
		t.Fatalf("RollbackReflexRule PR: %v", rbPRErr)
	}
	if prRolledBack.WaitState == nil || prRolledBack.WaitState.CurrentHeadSHA != "sha-pinned" || prRolledBack.WaitState.PRNumber != 88 {
		t.Fatalf("expected WaitState re-initialized on rollback to PR v1, got %+v", prRolledBack.WaitState)
	}

	// --- Finding #5c: Canonical JSON params prevent false conflicts from key order / whitespace ---
	eng.RegisterTask(model.ManagedTask{ID: "task-canon", Workspace: "proj-alpha", Title: "canon", Status: "in_progress"})
	canonGrant, _ := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis: "canon grant", Workspace: "proj-alpha", AllowedActions: []model.ActionName{model.ActionTaskReport}, AllowWrite: true,
	})
	makeCanonRule := func(name, rawJSON string) model.ReflexRule {
		r, _ := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
			Name:    name,
			Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerEvent, EventType: "canon.go"},
			Scope:   model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"},
			Plan: model.TemporaryReflexRequest{
				Steps: []model.ReflexStep{{
					ID: "w1", Kind: model.ReflexStepKindAction, Op: model.ActionTaskReport,
					TargetID: "task-canon", Workspace: "proj-alpha", Params: json.RawMessage(rawJSON),
				}},
			},
		})
		en, _ := eng.EnableReflexRule(owner, r.ID, model.ReflexRuleEnableRequest{GrantID: canonGrant.ID})
		return en
	}
	makeCanonRule("canon-1", `{"evidence":"e1","progress_note":"ok"}`)
	makeCanonRule("canon-2", `{ "progress_note": "ok", "evidence": "e1" }`)
	canonRes, _ := eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID: "ev-canon-1", Kind: "canon.go", Workspace: "proj-alpha",
	})
	if canonRes.ConflictDetected {
		t.Fatalf("equivalent JSON params with different key order/whitespace must NOT trigger false conflict: %+v", canonRes)
	}
}

func TestReflexRuleHistoryLookupErrorDoesNotPersistSucceeded(t *testing.T) {
	dataDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC))
	eng := newP212Engine(t, dataDir, clk, &p212CountingACPFactory{}, false)
	t.Cleanup(func() { _ = eng.Close() })

	owner := p212OwnerCaller()
	grant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:       "notify grant",
		Workspace:   "proj-alpha",
		AllowNotify: true,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant: %v", gErr)
	}
	rule, rErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name: "notify history error retry",
		Trigger: model.ReflexTriggerSpec{
			Kind:     model.ReflexTriggerSchedule,
			Interval: "1m",
		},
		Scope: model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"},
		Notification: &model.ReflexNotificationSpec{
			Recipient: "master",
			Title:     "retry on history error",
		},
	})
	if rErr != nil {
		t.Fatalf("CreateReflexRule: %v", rErr)
	}
	if _, eErr := eng.EnableReflexRule(owner, rule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID}); eErr != nil {
		t.Fatalf("EnableReflexRule: %v", eErr)
	}

	// Remove history dir so FindByTriggerID fails during notification delivery.
	historyDir := filepath.Join(dataDir, "history")
	if err := os.RemoveAll(historyDir); err != nil {
		t.Fatalf("RemoveAll historyDir: %v", err)
	}

	clk.Advance(2 * time.Minute)
	eng.runSchedulerTick(context.Background())

	runs, lErr := eng.ListReflexRuleRuns(owner, rule.ID)
	if lErr != nil {
		t.Fatalf("ListReflexRuleRuns: %v", lErr)
	}
	if len(runs) != 1 {
		t.Fatalf("expected 1 reflex rule run, got %d (%+v)", len(runs), runs)
	}
	if runs[0].Status != model.ReflexRuleRunRecorded || runs[0].NotificationSent || runs[0].HistoryMsgID != "" {
		t.Fatalf("expected run to remain Recorded without NotificationSent when history lookup fails, got %+v", runs[0])
	}

	// Restore history dir and verify recovery completes the run with a linked HistoryMsgID.
	if err := os.MkdirAll(historyDir, 0o755); err != nil {
		t.Fatalf("MkdirAll historyDir: %v", err)
	}
	eng.runSchedulerTick(context.Background())

	runsAfter, lErr := eng.ListReflexRuleRuns(owner, rule.ID)
	if lErr != nil {
		t.Fatalf("ListReflexRuleRuns after restore: %v", lErr)
	}
	if len(runsAfter) != 1 {
		t.Fatalf("expected 1 reflex rule run after recovery, got %d (%+v)", len(runsAfter), runsAfter)
	}
	if runsAfter[0].Status != model.ReflexRuleRunSucceeded || !runsAfter[0].NotificationSent || runsAfter[0].HistoryMsgID == "" {
		t.Fatalf("expected recovered run to succeed with HistoryMsgID linked, got %+v", runsAfter[0])
	}
}

func TestReflexRuleHistoryErrorRecoveryDoesNotRepeatWritePlanAndEmitsFollowUp(t *testing.T) {
	dataDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC))
	eng := newP212Engine(t, dataDir, clk, &p212CountingACPFactory{}, false)
	t.Cleanup(func() { _ = eng.Close() })

	owner := p212OwnerCaller()
	grant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:          "write plan + notify grant",
		Workspace:      "proj-alpha",
		AllowedActions: []model.ActionName{model.ActionCognitionAdd},
		AllowWrite:     true,
		AllowNotify:    true,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant: %v", gErr)
	}

	cogParams, err := json.Marshal(model.CognitionAddRequest{
		Text:   "deploy completed write once",
		Reason: "deploy_recovery_test",
	})
	if err != nil {
		t.Fatalf("marshal cognition params: %v", err)
	}

	upstreamRule, rErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name: "deploy write and emit followup",
		Trigger: model.ReflexTriggerSpec{
			Kind:      model.ReflexTriggerEvent,
			EventType: "deploy.completed",
		},
		Scope: model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"},
		Plan: model.TemporaryReflexRequest{
			Mode: model.ReflexModeBatch,
			Steps: []model.ReflexStep{
				{
					ID:             "record_cognition",
					Op:             model.ActionCognitionAdd,
					IdempotencyKey: "deploy-cognition-once",
					Params:         cogParams,
				},
			},
		},
		Notification: &model.ReflexNotificationSpec{
			Recipient:     "master",
			Title:         "deploy finished",
			EmitEventType: "deploy.notified",
			EmitEventData: map[string]any{"stage": "prod"},
		},
	})
	if rErr != nil {
		t.Fatalf("CreateReflexRule upstream: %v", rErr)
	}
	if _, eErr := eng.EnableReflexRule(owner, upstreamRule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID}); eErr != nil {
		t.Fatalf("EnableReflexRule upstream: %v", eErr)
	}

	downstreamRule, rErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name: "downstream deploy listener",
		Trigger: model.ReflexTriggerSpec{
			Kind:      model.ReflexTriggerEvent,
			EventType: "deploy.notified",
		},
		Scope: model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"},
		Notification: &model.ReflexNotificationSpec{
			Recipient: "master",
			Title:     "downstream received",
		},
	})
	if rErr != nil {
		t.Fatalf("CreateReflexRule downstream: %v", rErr)
	}
	if _, eErr := eng.EnableReflexRule(owner, downstreamRule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID}); eErr != nil {
		t.Fatalf("EnableReflexRule downstream: %v", eErr)
	}

	beforeCogs, err := eng.store.ListCognitions(true)
	if err != nil {
		t.Fatalf("ListCognitions before: %v", err)
	}

	// Break history dir so notification lookup fails after Plan.Steps executes.
	historyDir := filepath.Join(dataDir, "history")
	if err := os.RemoveAll(historyDir); err != nil {
		t.Fatalf("RemoveAll historyDir: %v", err)
	}

	if _, dErr := eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID:   "ev-deploy-1",
		Kind:      "deploy.completed",
		Workspace: "proj-alpha",
		TargetID:  "rel-42",
		Data:      map[string]any{"version": "v1.2.3"},
	}); dErr != nil {
		t.Fatalf("DispatchReflexEvent: %v", dErr)
	}

	afterFirstCogs, err := eng.store.ListCognitions(true)
	if err != nil {
		t.Fatalf("ListCognitions after first dispatch: %v", err)
	}
	if len(afterFirstCogs)-len(beforeCogs) != 1 {
		t.Fatalf("expected exactly 1 cognition created on initial firing, got %d", len(afterFirstCogs)-len(beforeCogs))
	}

	runs, lErr := eng.ListReflexRuleRuns(owner, upstreamRule.ID)
	if lErr != nil || len(runs) != 1 {
		t.Fatalf("ListReflexRuleRuns upstream = (%+v, %v), want 1 run", runs, lErr)
	}
	if runs[0].Status != model.ReflexRuleRunRecorded || !runs[0].PlanCompleted || runs[0].NotificationSent || runs[0].HistoryMsgID != "" {
		t.Fatalf("expected checkpointed Recorded run with PlanCompleted=true, got %+v", runs[0])
	}

	downRuns, lErr := eng.ListReflexRuleRuns(owner, downstreamRule.ID)
	if lErr != nil || len(downRuns) != 0 {
		t.Fatalf("expected 0 downstream runs before recovery, got (%+v, %v)", downRuns, lErr)
	}

	// Multiple scheduler ticks while history is still broken must NOT re-execute Plan.Steps.
	for i := 0; i < 3; i++ {
		clk.Advance(time.Second)
		eng.runSchedulerTick(context.Background())
	}
	afterRetryCogs, err := eng.store.ListCognitions(true)
	if err != nil {
		t.Fatalf("ListCognitions after retries: %v", err)
	}
	if len(afterRetryCogs)-len(beforeCogs) != 1 {
		t.Fatalf("expected cognition count to remain 1 across history-error retries, got %d", len(afterRetryCogs)-len(beforeCogs))
	}

	// Defense-in-depth check: even if PlanCompleted were lost (simulating crash right after
	// ExecuteTemporaryReflex before checkpoint write), stable GrantID scope must replay
	// ExecuteTemporaryReflex without duplicating cognition.add.
	resetRun := runs[0]
	resetRun.PlanCompleted = false
	if _, uErr := eng.store.UpdateReflexRuleRun(resetRun); uErr != nil {
		t.Fatalf("UpdateReflexRuleRun reset PlanCompleted: %v", uErr)
	}
	clk.Advance(time.Second)
	eng.runSchedulerTick(context.Background())
	afterCrashSimCogs, err := eng.store.ListCognitions(true)
	if err != nil {
		t.Fatalf("ListCognitions after crash-sim retry: %v", err)
	}
	if len(afterCrashSimCogs)-len(beforeCogs) != 1 {
		t.Fatalf("expected stable GrantID scope to prevent duplicate cognition.add, got %d", len(afterCrashSimCogs)-len(beforeCogs))
	}

	// Restore history dir and verify recovery finishes notification and dispatches EmitEventType.
	if err := os.MkdirAll(historyDir, 0o755); err != nil {
		t.Fatalf("MkdirAll historyDir: %v", err)
	}
	clk.Advance(time.Second)
	eng.runSchedulerTick(context.Background())

	finalCogs, err := eng.store.ListCognitions(true)
	if err != nil {
		t.Fatalf("ListCognitions after recovery: %v", err)
	}
	if len(finalCogs)-len(beforeCogs) != 1 {
		t.Fatalf("expected exactly 1 cognition after full recovery, got %d", len(finalCogs)-len(beforeCogs))
	}

	runsAfter, lErr := eng.ListReflexRuleRuns(owner, upstreamRule.ID)
	if lErr != nil || len(runsAfter) != 1 {
		t.Fatalf("ListReflexRuleRuns upstream after recovery = (%+v, %v), want 1 run", runsAfter, lErr)
	}
	if runsAfter[0].Status != model.ReflexRuleRunSucceeded || !runsAfter[0].NotificationSent || runsAfter[0].HistoryMsgID == "" {
		t.Fatalf("expected upstream run to succeed with HistoryMsgID linked, got %+v", runsAfter[0])
	}

	downRunsAfter, lErr := eng.ListReflexRuleRuns(owner, downstreamRule.ID)
	if lErr != nil || len(downRunsAfter) != 1 {
		t.Fatalf("expected 1 downstream run emitted on recovery, got (%+v, %v)", downRunsAfter, lErr)
	}
	if downRunsAfter[0].Status != model.ReflexRuleRunSucceeded || !downRunsAfter[0].NotificationSent || downRunsAfter[0].HistoryMsgID == "" {
		t.Fatalf("expected downstream follow-up run to succeed with HistoryMsgID linked, got %+v", downRunsAfter[0])
	}
}

func TestReflexRuleHistoryErrorRecoveryPreservesEventContextInNotification(t *testing.T) {
	cases := []struct {
		name        string
		event       model.ReflexEvent
		wantSubstrs []string
	}{
		{
			name: "event_data_summary",
			event: model.ReflexEvent{
				EventID:   "ev-ctx-data",
				Kind:      "pr.checked",
				Workspace: "proj-alpha",
				TargetID:  "pr#152",
				Data:      map[string]any{"repo": "klarkxy/dorothy", "pr": 152},
			},
			wantSubstrs: []string{`"repo":"klarkxy/dorothy"`, `"pr":152`},
		},
		{
			name: "event_kind_target_fallback",
			event: model.ReflexEvent{
				EventID:   "ev-ctx-fallback",
				Kind:      "build.alert",
				Workspace: "proj-alpha",
				TargetID:  "job-99",
			},
			wantSubstrs: []string{"event=build.alert target=job-99"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			clk := newFakeClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
			eng := newP212Engine(t, dataDir, clk, &p212CountingACPFactory{}, false)
			t.Cleanup(func() { _ = eng.Close() })

			owner := p212OwnerCaller()
			grant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
				Basis:       "event notify grant",
				Workspace:   "proj-alpha",
				AllowNotify: true,
			})
			if gErr != nil {
				t.Fatalf("CreateReflexGrant: %v", gErr)
			}
			rule, rErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
				Name: "event context rule",
				Trigger: model.ReflexTriggerSpec{
					Kind:      model.ReflexTriggerEvent,
					EventType: tc.event.Kind,
				},
				Scope: model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"},
				Notification: &model.ReflexNotificationSpec{
					Recipient: "master",
					Title:     "event alert",
				},
			})
			if rErr != nil {
				t.Fatalf("CreateReflexRule: %v", rErr)
			}
			if _, eErr := eng.EnableReflexRule(owner, rule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID}); eErr != nil {
				t.Fatalf("EnableReflexRule: %v", eErr)
			}

			historyDir := filepath.Join(dataDir, "history")
			if err := os.RemoveAll(historyDir); err != nil {
				t.Fatalf("RemoveAll historyDir: %v", err)
			}

			if _, dErr := eng.DispatchReflexEvent(context.Background(), owner, tc.event); dErr != nil {
				t.Fatalf("DispatchReflexEvent: %v", dErr)
			}

			runs, lErr := eng.ListReflexRuleRuns(owner, rule.ID)
			if lErr != nil || len(runs) != 1 || runs[0].Status != model.ReflexRuleRunRecorded {
				t.Fatalf("expected 1 Recorded run after history error, got (%+v, %v)", runs, lErr)
			}

			if err := os.MkdirAll(historyDir, 0o755); err != nil {
				t.Fatalf("MkdirAll historyDir: %v", err)
			}
			clk.Advance(time.Second)
			eng.runSchedulerTick(context.Background())

			runsAfter, lErr := eng.ListReflexRuleRuns(owner, rule.ID)
			if lErr != nil || len(runsAfter) != 1 {
				t.Fatalf("ListReflexRuleRuns after restore = (%+v, %v)", runsAfter, lErr)
			}
			if runsAfter[0].Status != model.ReflexRuleRunSucceeded || !runsAfter[0].NotificationSent || runsAfter[0].HistoryMsgID == "" {
				t.Fatalf("expected recovered run to succeed with HistoryMsgID, got %+v", runsAfter[0])
			}

			msg, found, getErr := eng.history.GetByID(runsAfter[0].HistoryMsgID)
			if getErr != nil || !found {
				t.Fatalf("history.GetByID(%q) = (%+v, %v, %v)", runsAfter[0].HistoryMsgID, msg, found, getErr)
			}
			for _, sub := range tc.wantSubstrs {
				if !strings.Contains(msg.Text, sub) {
					t.Fatalf("recovered notification text %q missing expected substring %q", msg.Text, sub)
				}
			}
		})
	}
}

func TestReflexRuleExplicitIdempotencyKeyIsolatedAcrossIndependentRuns(t *testing.T) {
	dataDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	eng := newP212Engine(t, dataDir, clk, &p212CountingACPFactory{}, false)
	t.Cleanup(func() { _ = eng.Close() })

	owner := p212OwnerCaller()
	grant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:          "deploy note write grant",
		Workspace:      "proj-alpha",
		AllowedActions: []model.ActionName{model.ActionCognitionAdd},
		AllowWrite:     true,
		AllowNotify:    true,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant: %v", gErr)
	}

	rule, rErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name: "deploy note rule with explicit idempotency key",
		Trigger: model.ReflexTriggerSpec{
			Kind:        model.ReflexTriggerEvent,
			EventType:   "deploy.completed",
			DedupFields: []string{"version"},
		},
		Scope: model.ReflexScopeSpec{
			Workspace:      "proj-alpha",
			Recipient:      "master",
			AllowedActions: []model.ActionName{model.ActionCognitionAdd},
		},
		Plan: model.TemporaryReflexRequest{
			Steps: []model.ReflexStep{
				{
					ID:             "record_deploy",
					Op:             model.ActionCognitionAdd,
					IdempotencyKey: "deploy-note",
					Params:         json.RawMessage(`{"text":"deploy note recorded","reason":"deploy_idempotency_test"}`),
				},
			},
		},
		Notification: &model.ReflexNotificationSpec{
			Recipient: "master",
			Title:     "deploy recorded",
		},
	})
	if rErr != nil {
		t.Fatalf("CreateReflexRule: %v", rErr)
	}
	if _, eErr := eng.EnableReflexRule(owner, rule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID}); eErr != nil {
		t.Fatalf("EnableReflexRule: %v", eErr)
	}

	beforeCogs, err := eng.store.ListCognitions(true)
	if err != nil {
		t.Fatalf("ListCognitions before: %v", err)
	}

	for _, ver := range []string{"v1.0.0", "v2.0.0"} {
		clk.Advance(time.Second)
		if _, dErr := eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
			EventID:   "ev-deploy-" + ver,
			Kind:      "deploy.completed",
			Workspace: "proj-alpha",
			Data:      map[string]any{"version": ver},
		}); dErr != nil {
			t.Fatalf("DispatchReflexEvent(%s): %v", ver, dErr)
		}
	}

	afterCogs, err := eng.store.ListCognitions(true)
	if err != nil {
		t.Fatalf("ListCognitions after: %v", err)
	}
	if got := len(afterCogs) - len(beforeCogs); got != 2 {
		t.Fatalf("expected 2 independent cognitions across 2 distinct runs with literal IdempotencyKey, got %d", got)
	}

	runs, lErr := eng.ListReflexRuleRuns(owner, rule.ID)
	if lErr != nil || len(runs) != 2 {
		t.Fatalf("ListReflexRuleRuns = (%+v, %v), want 2 runs", runs, lErr)
	}
	for i, run := range runs {
		if run.Status != model.ReflexRuleRunSucceeded {
			t.Fatalf("run[%d] expected Succeeded, got %+v", i, run)
		}
	}
}

func TestReflexRuleRelativeWindowCheckpointLossRecoveryNoConflict(t *testing.T) {
	dataDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	eng := newP212Engine(t, dataDir, clk, &p212CountingACPFactory{}, false)
	t.Cleanup(func() { _ = eng.Close() })

	owner := p212OwnerCaller()
	grant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:          "relative window digest grant",
		Workspace:      "proj-alpha",
		AllowedActions: []model.ActionName{model.ActionCognitionList},
		AllowNotify:    true,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant: %v", gErr)
	}

	rule, rErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name: "7d relative window digest",
		Trigger: model.ReflexTriggerSpec{
			Kind:      model.ReflexTriggerEvent,
			EventType: "digest.requested",
		},
		Scope: model.ReflexScopeSpec{
			Workspace:      "proj-alpha",
			RelativeWindow: "7d",
			Recipient:      "master",
			AllowedActions: []model.ActionName{model.ActionCognitionList},
		},
		Plan: model.TemporaryReflexRequest{
			Steps: []model.ReflexStep{
				{
					ID:     "list_cogs",
					Op:     model.ActionCognitionList,
					Params: json.RawMessage(`{}`),
				},
				{
					ID:        "filter_window",
					Kind:      model.ReflexStepKindTransform,
					DependsOn: []string{"list_cogs"},
					Transform: &model.ReflexTransformSpec{
						From: "list_cogs",
						Filter: &model.ReflexFilter{
							Field: "updated_at",
							Op:    "gte",
							Value: "{{window_start}}",
						},
					},
				},
			},
		},
		Notification: &model.ReflexNotificationSpec{
			Recipient: "master",
			Title:     "7d digest",
		},
	})
	if rErr != nil {
		t.Fatalf("CreateReflexRule: %v", rErr)
	}
	if _, eErr := eng.EnableReflexRule(owner, rule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID}); eErr != nil {
		t.Fatalf("EnableReflexRule: %v", eErr)
	}

	// Break history dir so notification fails after ExecuteTemporaryReflex succeeds.
	historyDir := filepath.Join(dataDir, "history")
	if err := os.RemoveAll(historyDir); err != nil {
		t.Fatalf("RemoveAll historyDir: %v", err)
	}

	if _, dErr := eng.DispatchReflexEvent(context.Background(), owner, model.ReflexEvent{
		EventID:   "ev-digest-1",
		Kind:      "digest.requested",
		Workspace: "proj-alpha",
	}); dErr != nil {
		t.Fatalf("DispatchReflexEvent: %v", dErr)
	}

	runs, lErr := eng.ListReflexRuleRuns(owner, rule.ID)
	if lErr != nil || len(runs) != 1 || runs[0].Status != model.ReflexRuleRunRecorded {
		t.Fatalf("expected 1 Recorded run, got (%+v, %v)", runs, lErr)
	}

	// Simulate crash right after ExecuteTemporaryReflex before PlanCompleted checkpoint persisted.
	resetRun := runs[0]
	resetRun.PlanCompleted = false
	if _, uErr := eng.store.UpdateReflexRuleRun(resetRun); uErr != nil {
		t.Fatalf("UpdateReflexRuleRun reset PlanCompleted: %v", uErr)
	}

	// Advance wall clock by 10s before recovery; window anchor must remain stable so
	// ExecuteTemporaryReflex replays cleanly instead of failing with 409 idempotency_conflict.
	clk.Advance(10 * time.Second)
	if err := os.MkdirAll(historyDir, 0o755); err != nil {
		t.Fatalf("MkdirAll historyDir: %v", err)
	}
	eng.runSchedulerTick(context.Background())

	runsAfter, lErr := eng.ListReflexRuleRuns(owner, rule.ID)
	if lErr != nil || len(runsAfter) != 1 {
		t.Fatalf("ListReflexRuleRuns after recovery = (%+v, %v)", runsAfter, lErr)
	}
	if runsAfter[0].Status != model.ReflexRuleRunSucceeded || !runsAfter[0].NotificationSent || runsAfter[0].HistoryMsgID == "" {
		t.Fatalf("expected RelativeWindow run to recover to Succeeded without idempotency_conflict, got %+v", runsAfter[0])
	}
}

func TestReflexRuleFollowUpOutboxRecoveryAndStableEventID(t *testing.T) {
	dataDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	eng := newP212Engine(t, dataDir, clk, &p212CountingACPFactory{}, false)
	t.Cleanup(func() { _ = eng.Close() })

	owner := p212OwnerCaller()
	grant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:       "outbox recovery grant",
		Workspace:   "proj-alpha",
		AllowNotify: true,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant: %v", gErr)
	}

	upstreamRule, rErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name: "upstream outbox rule",
		Trigger: model.ReflexTriggerSpec{
			Kind:      model.ReflexTriggerEvent,
			EventType: "deploy.completed",
		},
		Scope: model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"},
		Notification: &model.ReflexNotificationSpec{
			Recipient:     "master",
			Title:         "deploy done",
			EmitEventType: "deploy.notified",
		},
	})
	if rErr != nil {
		t.Fatalf("CreateReflexRule upstream: %v", rErr)
	}
	if _, eErr := eng.EnableReflexRule(owner, upstreamRule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID}); eErr != nil {
		t.Fatalf("EnableReflexRule upstream: %v", eErr)
	}

	downstreamRule, rErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name: "downstream outbox listener",
		Trigger: model.ReflexTriggerSpec{
			Kind:      model.ReflexTriggerEvent,
			EventType: "deploy.notified",
		},
		Scope: model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"},
		Notification: &model.ReflexNotificationSpec{
			Recipient: "master",
			Title:     "downstream received",
		},
	})
	if rErr != nil {
		t.Fatalf("CreateReflexRule downstream: %v", rErr)
	}
	if _, eErr := eng.EnableReflexRule(owner, downstreamRule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID}); eErr != nil {
		t.Fatalf("EnableReflexRule downstream: %v", eErr)
	}

	// Simulate an upstream run that persisted Status=Succeeded with PendingFollowUp still
	// pending in the outbox (crash or transient dispatch failure before clearing outbox).
	runID := storage.ReflexRuleEventRunID(upstreamRule.ID, "bkey-outbox-1")
	claimed, created, cErr := eng.store.ClaimEventReflexRunIdempotent(upstreamRule.ID, upstreamRule.Version, model.ReflexRuleRun{
		ID:          runID,
		RuleID:      upstreamRule.ID,
		RuleVersion: upstreamRule.Version,
		TriggerKind: model.ReflexTriggerEvent,
		EventID:     "ev-upstream-1",
		BusinessKey: "bkey-outbox-1",
		Status:      model.ReflexRuleRunRecorded,
	})
	if cErr != nil || !created {
		t.Fatalf("ClaimEventReflexRunIdempotent = (%+v, %v, %v)", claimed, created, cErr)
	}
	pendingEv := &model.ReflexEvent{
		EventID:      "rfx-follow:" + claimed.ID,
		Kind:         "deploy.notified",
		Source:       "reflex:" + upstreamRule.ID,
		Workspace:    "proj-alpha",
		Timestamp:    clk.Now().UTC(),
		OriginRuleID: upstreamRule.ID,
		OriginRunID:  claimed.RunID,
		CausalChain:  []string{upstreamRule.ID},
		CausalDepth:  1,
	}
	claimed.Status = model.ReflexRuleRunSucceeded
	claimed.NotificationSent = true
	claimed.PendingFollowUp = pendingEv
	if _, uErr := eng.store.UpdateReflexRuleRun(claimed); uErr != nil {
		t.Fatalf("UpdateReflexRuleRun outbox seed: %v", uErr)
	}

	// Reconcile tick must dispatch the pending follow-up and clear PendingFollowUp.
	clk.Advance(time.Second)
	eng.runSchedulerTick(context.Background())

	downRuns, lErr := eng.ListReflexRuleRuns(owner, downstreamRule.ID)
	if lErr != nil || len(downRuns) != 1 || downRuns[0].Status != model.ReflexRuleRunSucceeded {
		t.Fatalf("expected 1 succeeded downstream run after outbox reconcile, got (%+v, %v)", downRuns, lErr)
	}
	reloaded, ok, gErr2 := eng.store.GetReflexRuleRun(claimed.ID)
	if gErr2 != nil || !ok || reloaded.PendingFollowUp != nil {
		t.Fatalf("expected PendingFollowUp cleared after dispatch, got (%+v, %v, %v)", reloaded, ok, gErr2)
	}

	// Simulate crash right after downstream ran before PendingFollowUp was cleared:
	// re-arming the same PendingFollowUp must deduplicate via stable EventID.
	reloaded.PendingFollowUp = pendingEv
	if _, uErr := eng.store.UpdateReflexRuleRun(reloaded); uErr != nil {
		t.Fatalf("UpdateReflexRuleRun re-arm outbox: %v", uErr)
	}
	clk.Advance(time.Second)
	eng.runSchedulerTick(context.Background())

	downRunsAfter, lErr := eng.ListReflexRuleRuns(owner, downstreamRule.ID)
	if lErr != nil || len(downRunsAfter) != 1 {
		t.Fatalf("expected stable EventID to deduplicate duplicate outbox dispatch, got %d runs", len(downRunsAfter))
	}
	reloaded2, ok, gErr3 := eng.store.GetReflexRuleRun(claimed.ID)
	if gErr3 != nil || !ok || reloaded2.PendingFollowUp != nil {
		t.Fatalf("expected PendingFollowUp cleared after idempotent retry, got (%+v, %v, %v)", reloaded2, ok, gErr3)
	}
}

func TestPRTrackingRetryFailedRunEmitsFollowUpEvent(t *testing.T) {
	dataDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	eng := newP212Engine(t, dataDir, clk, &p212CountingACPFactory{}, false)
	t.Cleanup(func() { _ = eng.Close() })

	owner := p212OwnerCaller()
	grant, gErr := eng.CreateReflexGrant(owner, model.ReflexGrantCreateRequest{
		Basis:       "pr retry follow-up grant",
		Workspace:   "proj-alpha",
		AllowNotify: true,
	})
	if gErr != nil {
		t.Fatalf("CreateReflexGrant: %v", gErr)
	}

	prRule, rErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name: "pr tracking rule with follow-up",
		Trigger: model.ReflexTriggerSpec{
			Kind:      model.ReflexTriggerEvent,
			EventType: "pr.snapshot",
		},
		Scope: model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"},
		Notification: &model.ReflexNotificationSpec{
			Recipient:     "master",
			Title:         "PR ready",
			EmitEventType: "pr.ready.followup",
		},
	})
	if rErr != nil {
		t.Fatalf("CreateReflexRule prRule: %v", rErr)
	}
	if _, eErr := eng.EnableReflexRule(owner, prRule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID}); eErr != nil {
		t.Fatalf("EnableReflexRule prRule: %v", eErr)
	}

	downstreamRule, rErr := eng.CreateReflexRule(owner, model.ReflexRuleCreateRequest{
		Name: "pr follow-up listener",
		Trigger: model.ReflexTriggerSpec{
			Kind:      model.ReflexTriggerEvent,
			EventType: "pr.ready.followup",
		},
		Scope: model.ReflexScopeSpec{Workspace: "proj-alpha", Recipient: "master"},
		Notification: &model.ReflexNotificationSpec{
			Recipient: "master",
			Title:     "PR follow-up received",
		},
	})
	if rErr != nil {
		t.Fatalf("CreateReflexRule downstream: %v", rErr)
	}
	if _, eErr := eng.EnableReflexRule(owner, downstreamRule.ID, model.ReflexRuleEnableRequest{GrantID: grant.ID}); eErr != nil {
		t.Fatalf("EnableReflexRule downstream: %v", eErr)
	}

	rec := model.PRTrackingRecord{
		RuleID:   prRule.ID,
		Repo:     "klarkxy/dorothy",
		PRNumber: 152,
	}
	headSHA := "abc1234"
	bKey := fmt.Sprintf("pr_ready:%s#%d@%s", rec.Repo, rec.PRNumber, headSHA)
	runID := storage.ReflexRuleEventRunID(prRule.ID, bKey)
	claimed, created, cErr := eng.store.ClaimEventReflexRunIdempotent(prRule.ID, prRule.Version, model.ReflexRuleRun{
		ID:          runID,
		RuleID:      prRule.ID,
		RuleVersion: prRule.Version,
		TriggerKind: model.ReflexTriggerEvent,
		EventID:     "ev-pr-fail-1",
		BusinessKey: bKey,
		Status:      model.ReflexRuleRunRecorded,
	})
	if cErr != nil || !created {
		t.Fatalf("ClaimEventReflexRunIdempotent = (%+v, %v, %v)", claimed, created, cErr)
	}
	claimed.Status = model.ReflexRuleRunFailed
	claimed.NotificationSent = false
	claimed.Reason = "transient_app_refresh_error"
	if _, uErr := eng.store.UpdateReflexRuleRun(claimed); uErr != nil {
		t.Fatalf("UpdateReflexRuleRun failed seed: %v", uErr)
	}

	ev := &model.ReflexEvent{
		EventID:   "ev-pr-retry-2",
		Kind:      "pr.snapshot",
		Workspace: "proj-alpha",
		TargetID:  "klarkxy/dorothy#152",
	}
	prRuleLive, ok, gErr2 := eng.store.GetReflexRule(prRule.ID)
	if gErr2 != nil || !ok {
		t.Fatalf("GetReflexRule: ok=%v err=%v", ok, gErr2)
	}
	finalRun, retried := eng.retryFailedPRNotificationRun(context.Background(), prRuleLive, rec, headSHA, ev, clk.Now().UTC())
	if !retried || finalRun.Status != model.ReflexRuleRunSucceeded || !finalRun.NotificationSent {
		t.Fatalf("retryFailedPRNotificationRun = (%+v, %v), want retried Succeeded with NotificationSent=true", finalRun, retried)
	}

	downRuns, lErr := eng.ListReflexRuleRuns(owner, downstreamRule.ID)
	if lErr != nil || len(downRuns) != 1 || downRuns[0].Status != model.ReflexRuleRunSucceeded {
		t.Fatalf("expected 1 succeeded downstream follow-up run after PR retry, got (%+v, %v)", downRuns, lErr)
	}
}


