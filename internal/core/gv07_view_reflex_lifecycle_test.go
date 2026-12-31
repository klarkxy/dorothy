package core

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

func seedGV07TaskAt(t *testing.T, eng *Engine, task model.ManagedTask, ts time.Time) model.ManagedTask {
	t.Helper()
	task.CreatedAt = ts.UTC()
	task.UpdatedAt = ts.UTC()
	if task.Version <= 0 {
		task.Version = 1
	}
	saved, err := eng.store.SaveTask(task)
	if err != nil {
		t.Fatalf("SaveTask(%s): %v", task.ID, err)
	}
	eng.syncTaskCache(saved)
	return saved
}

func bindGV07VerifiedTaskView(
	t *testing.T,
	eng *Engine,
	caller model.CallerIdentity,
	wsID string,
	segID string,
	msgID string,
	blockID string,
	windowDays int,
) (storage.CreateGeneratedViewResult, model.TemporaryReflexResult) {
	t.Helper()
	tempRes := runGV06TaskSummaryReflex(t, eng, caller, wsID, "failed", 50)
	bindResp, bindErr := eng.RequestViewBinding(context.Background(), caller, model.ViewBindActionRequest{
		SourceExecutionID: tempRes.RunID,
		ResultStepID:      "summarize_tasks",
		AllowedFields:     []string{"id", "title", "status", "failure_reason", "updated_at"},
		WorkspaceID:       wsID,
		SegmentID:         segID,
		TurnID:            "turn-gv07",
		BlockID:           blockID,
		WindowDays:        windowDays,
		GroupBy:           "failure_reason",
		UnknownLabel:      "未知",
	})
	if bindErr != nil {
		t.Fatalf("RequestViewBinding: %v", bindErr)
	}
	rawSrc, layout := makeGV06Layout(t)
	srcKey := model.GeneratedViewSourceKey{
		WorkspaceID: wsID,
		SegmentID:   segID,
		MessageID:   msgID,
		BlockID:     blockID,
	}
	created, err := eng.BindFinalizedGeneratedView(context.Background(), caller, FinalizeBoundGeneratedViewRequest{
		SourceKey: srcKey,
		TurnID:    "turn-gv07",
		TicketID:  bindResp.TicketID,
		RawSource: rawSrc,
		Layout:    layout,
		Provenance: model.GeneratedViewProvenance{
			SourceKey:  srcKey,
			CallerKind: caller.Kind,
			CallerID:   caller.ID,
		},
		CreatedBy: caller.SourceLabel(),
	})
	if err != nil {
		t.Fatalf("BindFinalizedGeneratedView: %v", err)
	}
	if !created.Snapshot.IsRefreshable() {
		t.Fatalf("expected verified refreshable snapshot, got %+v", created.Snapshot)
	}
	return created, tempRes
}

func startNotifCollector(eng *Engine) (func() []model.Event, func()) {
	evCh, unsub := eng.Subscribe()
	var mu sync.Mutex
	var events []model.Event
	done := make(chan struct{})
	stop := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case ev, ok := <-evCh:
				if !ok {
					return
				}
				if ev.Kind == model.EventReflexNotification {
					mu.Lock()
					events = append(events, ev)
					mu.Unlock()
				}
			case <-stop:
				for {
					select {
					case ev, ok := <-evCh:
						if !ok {
							return
						}
						if ev.Kind == model.EventReflexNotification {
							mu.Lock()
							events = append(events, ev)
							mu.Unlock()
						}
					default:
						return
					}
				}
			}
		}
	}()
	get := func() []model.Event {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(events)
	}
	cleanup := func() {
		close(stop)
		unsub()
		<-done
	}
	return get, cleanup
}

// TestGV07_1_UnpinnedDryRunRejectAndTwoDayRollingWindowDedup verifies GV-07-1 end-to-end:
//  1. Unpinned verified Generated View can propose, dry-run, decline, and enable a daily
//     08:00 (Asia/Shanghai) rolling 7-day failed-task summary reflex (no pin required!).
//  2. Local display filter ("test_failed") stays excluded unless explicitly opted into diff.
//  3. Dry-run and declined enable emit ZERO notifications, ZERO business writes, ZERO rules,
//     ZERO formal dedup records, and ZERO model calls.
//  4. Across two logical days (Day 1 & Day 2) with fake clock, sealed originating segment,
//     offline/disabled model, duplicate ticks, and Core restarts:
//     - Day 1 08:00 fires ONCE with 3 matched (test_failed: 2, 未知: 1), excluding >7d and other workspace.
//     - Day 2 08:00 moves rolling 7d window forward 1 day; aged-out task exits -> 2 matched (test_failed: 1, 未知: 1).
//     - Every logical timepoint notifies at most ONCE across restart; 0 model calls throughout.
//  5. Unpinned rule ("无入口规则") is discoverable via DiscoverGeneratedViewReflexRules for Schedule UI.
func TestGV07_1_UnpinnedDryRunRejectAndTwoDayRollingWindowDedup(t *testing.T) {
	dataDir := t.TempDir()
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation(Asia/Shanghai): %v", err)
	}
	day1Morning := time.Date(2026, 12, 18, 7, 30, 0, 0, shanghai)
	day1Fire := time.Date(2026, 12, 18, 8, 0, 0, 0, shanghai)
	day2Fire := time.Date(2026, 12, 19, 8, 0, 0, 0, shanghai)

	clk := newFakeClock(day1Morning)
	acp := &p212CountingACPFactory{}
	eng := newP212Engine(t, dataDir, clk, acp, true)
	owner := p212OwnerCaller()

	// Seed generated-views.md §6 exact dataset:
	// - 2 test_failed tasks inside Day 1 window (one 2d old, one 6.5d old -> exits on Day 2!)
	// - 1 unknown-reason failed task (1d old)
	// - 1 failed task outside 7d window (9d old)
	// - 1 failed task in another workspace (proj-beta)
	seedGV07TaskAt(t, eng, model.ManagedTask{ID: "t-test-recent", Workspace: "proj-alpha", Title: "unit test 1", Status: "failed", FailureReason: "test_failed"}, day1Fire.Add(-48*time.Hour))
	seedGV07TaskAt(t, eng, model.ManagedTask{ID: "t-test-aging", Workspace: "proj-alpha", Title: "unit test 2", Status: "failed", FailureReason: "test_failed"}, day1Fire.Add(-156*time.Hour)) // 6.5d old on Day 1; 7.5d old on Day 2
	seedGV07TaskAt(t, eng, model.ManagedTask{ID: "t-unknown", Workspace: "proj-alpha", Title: "unknown crash", Status: "failed", FailureReason: ""}, day1Fire.Add(-24*time.Hour))
	seedGV07TaskAt(t, eng, model.ManagedTask{ID: "t-expired", Workspace: "proj-alpha", Title: "old failure", Status: "failed", FailureReason: "test_failed"}, day1Fire.Add(-9*24*time.Hour))
	seedGV07TaskAt(t, eng, model.ManagedTask{ID: "t-other-ws", Workspace: "proj-beta", Title: "beta failure", Status: "failed", FailureReason: "test_failed"}, day1Fire.Add(-12*time.Hour))

	// Create a branch segment for the one-off query so we can seal it later.
	mainSeg := eng.Snapshot().Segment.SegmentID
	forked, _, fErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: mainSeg,
		WorkspaceID:     "proj-alpha",
		Role:            model.SegmentRoleBranch,
	})
	if fErr != nil {
		t.Fatalf("ForkSegmentWithGrant: %v", fErr)
	}

	// Bind verified Generated View WITHOUT pinning!
	boundView, _ := bindGV07VerifiedTaskView(t, eng, owner, "proj-alpha", forked.Segment.SegmentID, forked.Segment.SegmentID+"#001", "dv-0", 7)
	defID := boundView.Definition.DefinitionID

	// Verify NOT pinned.
	if pins, _, _ := eng.store.ListPinnedGeneratedViews("proj-alpha"); len(pins) != 0 {
		t.Fatalf("expected 0 pinned views, got %d", len(pins))
	}

	getNotifs1, stopCollect1 := startNotifCollector(eng)

	grantExpiry := day1Morning.Add(30 * 24 * time.Hour).UTC()
	ruleExpiry := day1Morning.Add(14 * 24 * time.Hour).UTC()

	// 1. Propose daily 08:00 candidate from unpinned view (with local display filter excluded).
	propResp, propErr := eng.ProposeGeneratedViewReflexCandidate(context.Background(), owner, model.GeneratedViewReflexProposeRequest{
		DefinitionID:    defID,
		ViewerSegmentID: forked.Segment.SegmentID,
		Name:            "每天早八点汇总最近七天失败任务",
		Recipient:       "master",
		RelativeWindow:  "7d",
		Trigger: model.ReflexTriggerSpec{
			Kind:     model.ReflexTriggerSchedule,
			CronExpr: "0 8 * * *",
			Timezone: "Asia/Shanghai",
		},
		LocalDisplayFilters: []model.GeneratedViewReflexFilter{
			{Field: "failure_reason", Op: "eq", Value: "test_failed"},
		},
		ExitCondition: model.ReflexExitCondition{
			ExpiresAt: &ruleExpiry,
		},
		GrantExpiresAt: &grantExpiry,
	})
	if propErr != nil {
		t.Fatalf("ProposeGeneratedViewReflexCandidate: %v", propErr)
	}
	if propResp.SideEffects != 0 || propResp.NotificationsSent != 0 || propResp.DedupConsumed != 0 || propResp.ActiveRulesCreated != 0 {
		t.Fatalf("propose must have zero side effects: %+v", propResp)
	}
	rev := propResp.Review
	if rev.SourcePinned {
		t.Fatalf("expected SourcePinned=false for unpinned view")
	}
	if rev.TargetWorkspace != "proj-alpha" || rev.Recipient != "master" || rev.RelativeWindow != "7d" ||
		rev.Timezone != "Asia/Shanghai" || rev.AllowWrite || !rev.AllowNotify {
		t.Fatalf("unexpected review diff fields: %+v", rev)
	}
	if len(rev.IncludedFilters) != 0 || len(rev.ExcludedLocalFilters) != 1 {
		t.Fatalf("local display filter must be excluded unless opted in: included=%+v excluded=%+v", rev.IncludedFilters, rev.ExcludedLocalFilters)
	}
	if len(rev.ExcludedEphemeralItems) == 0 || len(rev.ChangesFromOneOffQuery) == 0 {
		t.Fatalf("expected transparent excluded ephemeral items and diff: %+v", rev)
	}

	// 2. Dry-run candidate (ZERO notifications, ZERO writes, ZERO formal dedup records, ZERO model calls).
	trialRep, trialDigest, trialErr := eng.TestRunGeneratedViewReflexCandidate(context.Background(), owner, propResp.Candidate.ID, model.ReflexTrialRequest{})
	if trialErr != nil {
		t.Fatalf("TestRunGeneratedViewReflexCandidate: %v", trialErr)
	}
	if trialDigest != propResp.CandidateDigest {
		t.Fatalf("digest mismatch: %s vs %s", trialDigest, propResp.CandidateDigest)
	}
	if !trialRep.DryRun || trialRep.SideEffects != 0 || trialRep.ModelCalls != 0 || !trialRep.Eligible {
		t.Fatalf("unexpected trial report: %+v", trialRep)
	}
	summary, ok := trialRep.SummaryPreview.(model.ReflexGroupSummary)
	if !ok {
		t.Fatalf("expected ReflexGroupSummary preview, got %T (%#v)", trialRep.SummaryPreview, trialRep.SummaryPreview)
	}
	if summary.TotalMatched != 3 || summary.Groups["test_failed"] != 2 || summary.Groups["未知"] != 1 || summary.UnknownCount != 1 {
		t.Fatalf("expected Day 1 dry-run 3 matched (test_failed=2, 未知=1), got %+v", summary)
	}
	if runs, _ := eng.store.ListReflexRuleRuns(""); len(runs) != 0 {
		t.Fatalf("dry-run must not consume formal dedup ledger, got %d runs", len(runs))
	}
	if len(getNotifs1()) != 0 {
		t.Fatalf("dry-run must emit 0 notifications, got %d", len(getNotifs1()))
	}

	// 3. Propose a second candidate WITH explicit filter (test_failed only), dry-run (2 matched), then REJECT/DECLINE.
	filteredProp, fpErr := eng.ProposeGeneratedViewReflexCandidate(context.Background(), owner, model.GeneratedViewReflexProposeRequest{
		DefinitionID:    defID,
		ViewerSegmentID: forked.Segment.SegmentID,
		Name:            "仅测试失败汇总（拒绝启用）",
		Recipient:       "master",
		RelativeWindow:  "7d",
		Trigger: model.ReflexTriggerSpec{
			Kind:     model.ReflexTriggerSchedule,
			CronExpr: "0 8 * * *",
			Timezone: "Asia/Shanghai",
		},
		ExplicitFilters: []model.GeneratedViewReflexFilter{
			{Field: "failure_reason", Op: "eq", Value: "test_failed"},
		},
	})
	if fpErr != nil {
		t.Fatalf("Propose filtered candidate: %v", fpErr)
	}
	fRep, _, fTrialErr := eng.TestRunGeneratedViewReflexCandidate(context.Background(), owner, filteredProp.Candidate.ID, model.ReflexTrialRequest{})
	if fTrialErr != nil {
		t.Fatalf("TestRun filtered candidate: %v", fTrialErr)
	}
	if fs, ok := fRep.SummaryPreview.(model.ReflexGroupSummary); !ok || fs.TotalMatched != 2 || fs.Groups["test_failed"] != 2 {
		t.Fatalf("expected filtered dry-run 2 test_failed, got %#v", fRep.SummaryPreview)
	}
	rejResp, rejErr := eng.RejectGeneratedViewReflexCandidate(owner, model.GeneratedViewReflexRejectRequest{
		CandidateID: filteredProp.Candidate.ID,
		Reason:      "master declined",
	})
	if rejErr != nil || !rejResp.Rejected || rejResp.NotificationsSent != 0 || rejResp.BusinessWrites != 0 || rejResp.DedupConsumed != 0 || rejResp.RulesCreated != 0 {
		t.Fatalf("RejectGeneratedViewReflexCandidate failed: resp=%+v err=%v", rejResp, rejErr)
	}
	// Verify declined candidate cannot be enabled and created 0 rules / 0 runs.
	if _, enRejErr := eng.EnableGeneratedViewReflex(owner, model.GeneratedViewReflexEnableRequest{
		CandidateID:             filteredProp.Candidate.ID,
		ExpectedCandidateDigest: filteredProp.CandidateDigest,
		CreateGrant:             &model.GeneratedViewReflexGrantSpec{Basis: "should fail"},
	}); enRejErr == nil || enRejErr.Code != "candidate_not_pending" {
		t.Fatalf("expected candidate_not_pending on rejected candidate, got %v", enRejErr)
	}
	if rules, _ := eng.store.ListReflexRules(true); len(rules) != 0 {
		t.Fatalf("expected 0 rules after dry-run & decline, got %d", len(rules))
	}

	// 4. Enable the unpinned daily 08:00 candidate with independent owner authorization.
	enResp, enErr := eng.EnableGeneratedViewReflex(owner, model.GeneratedViewReflexEnableRequest{
		CandidateID:             propResp.Candidate.ID,
		ExpectedCandidateDigest: propResp.CandidateDigest,
		CreateGrant: &model.GeneratedViewReflexGrantSpec{
			Basis:     "master approved daily 08:00 read-only failed task summary for proj-alpha",
			ExpiresAt: &grantExpiry,
		},
		Reason: "approved from unpinned generated view",
	})
	if enErr != nil {
		t.Fatalf("EnableGeneratedViewReflex: %v", enErr)
	}
	if enResp.SourcePinned || !enResp.IndependentFromPin {
		t.Fatalf("expected unpinned independent enable, got %+v", enResp)
	}
	if enResp.Grant.AllowWrite || !enResp.Grant.AllowNotify || !slices.Equal(enResp.Grant.AllowedActions, []model.ActionName{model.ActionTaskList}) {
		t.Fatalf("expected strictly read-only + notify-only grant, got %+v", enResp.Grant)
	}
	ruleID := enResp.Rule.ID

	// 5. Seal originating segment! Rule MUST keep working independently after seal.
	if _, sErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action:   model.ActionSegmentSeal,
		TargetID: forked.Segment.SegmentID,
		Params:   json.RawMessage(`{"reason":"seal originating segment after enabling independent reflex"}`),
	}); sErr != nil {
		t.Fatalf("ActionSegmentSeal: %v", sErr)
	}
	eng.auth.SealSegment(forked.Segment.SegmentID)

	// 6. Day 1 08:00 Asia/Shanghai: tick scheduler -> fires ONCE with 3 matched, 0 model calls.
	clk.Set(day1Fire.Add(5 * time.Second))
	eng.runSchedulerTick(context.Background())
	// Duplicate tick at same logical timepoint must NOT re-fire!
	eng.runSchedulerTick(context.Background())

	var day1Runs []model.ReflexRuleRun
	waitForCondition(t, 2*time.Second, "Day 1 scheduled reflex run succeeded", func() bool {
		day1Runs, _ = eng.store.ListReflexRuleRuns(ruleID)
		return len(day1Runs) == 1 && day1Runs[0].Status == model.ReflexRuleRunSucceeded && day1Runs[0].NotificationSent
	})
	if len(day1Runs) != 1 || day1Runs[0].Status != model.ReflexRuleRunSucceeded || !day1Runs[0].NotificationSent || day1Runs[0].ModelCalls != 0 {
		t.Fatalf("expected 1 succeeded Day 1 run with notification & 0 model calls, got %+v", day1Runs)
	}
	day1Sum := decodeSummaryMap(t, day1Runs[0].Summary)
	if day1Sum.TotalMatched != 3 || day1Sum.Groups["test_failed"] != 2 || day1Sum.Groups["未知"] != 1 {
		t.Fatalf("expected Day 1 summary 3 matched (test_failed=2, 未知=1), got %+v", day1Sum)
	}
	waitForCondition(t, 2*time.Second, "Day 1 notification event received", func() bool {
		return len(getNotifs1()) >= 1
	})
	stopCollect1()
	if len(getNotifs1()) != 1 {
		t.Fatalf("expected exactly 1 notification event on Day 1, got %d", len(getNotifs1()))
	}

	// 7. Restart Core while still on Day 1 -> duplicate tick MUST NOT re-notify!
	if err := eng.Close(); err != nil {
		t.Fatalf("Close 1: %v", err)
	}
	eng2 := newP212Engine(t, dataDir, clk, acp, true)
	getNotifs2, stopCollect2 := startNotifCollector(eng2)
	eng2.runSchedulerTick(context.Background())
	if runsAfterRestart, _ := eng2.store.ListReflexRuleRuns(ruleID); len(runsAfterRestart) != 1 {
		t.Fatalf("restart on Day 1 must not duplicate notification, got %d runs", len(runsAfterRestart))
	}

	// 8. Day 2 08:00 Asia/Shanghai -> rolling 7d window moves forward 1 day; t-test-aging exits!
	clk.Set(day2Fire.Add(5 * time.Second))
	eng2.runSchedulerTick(context.Background())
	eng2.runSchedulerTick(context.Background())

	var day2Runs []model.ReflexRuleRun
	waitForCondition(t, 2*time.Second, "Day 2 scheduled reflex run succeeded", func() bool {
		day2Runs, _ = eng2.store.ListReflexRuleRuns(ruleID)
		return len(day2Runs) == 2 && day2Runs[1].Status == model.ReflexRuleRunSucceeded && day2Runs[1].NotificationSent
	})
	if len(day2Runs) != 2 {
		t.Fatalf("expected 2 total runs across Day 1 & Day 2, got %d (%+v)", len(day2Runs), day2Runs)
	}
	day2Sum := decodeSummaryMap(t, day2Runs[1].Summary)
	if day2Sum.TotalMatched != 2 || day2Sum.Groups["test_failed"] != 1 || day2Sum.Groups["未知"] != 1 {
		t.Fatalf("expected Day 2 rolling window 2 matched (test_failed=1, 未知=1), got %+v", day2Sum)
	}
	waitForCondition(t, 2*time.Second, "Day 2 notification event received", func() bool {
		return len(getNotifs2()) >= 1
	})
	stopCollect2()
	if len(getNotifs2()) != 1 {
		t.Fatalf("expected exactly 1 notification event on Day 2, got %d", len(getNotifs2()))
	}

	// 9. Second Core restart on Day 2 -> still strictly 2 runs total, 0 model calls!
	if err := eng2.Close(); err != nil {
		t.Fatalf("Close 2: %v", err)
	}
	eng3 := newP212Engine(t, dataDir, clk, acp, true)
	defer func() { _ = eng3.Close() }()
	eng3.runSchedulerTick(context.Background())
	if finalRuns, _ := eng3.store.ListReflexRuleRuns(ruleID); len(finalRuns) != 2 {
		t.Fatalf("expected still 2 runs after second restart, got %d", len(finalRuns))
	}
	if acp.starts.Load() != 0 || acp.prompts.Load() != 0 {
		t.Fatalf("expected 0 model calls across full 2-day lifecycle, got starts=%d prompts=%d", acp.starts.Load(), acp.prompts.Load())
	}

	// 10. Discover unpinned rule ("无入口规则") cleanly via DiscoverGeneratedViewReflexRules!
	disc, dErr := eng3.DiscoverGeneratedViewReflexRules(owner, model.GeneratedViewReflexDiscoverRequest{
		WorkspaceID: "proj-alpha",
	})
	if dErr != nil {
		t.Fatalf("DiscoverGeneratedViewReflexRules: %v", dErr)
	}
	if disc.TotalRules != 1 || disc.OrphanEntryCount != 1 || len(disc.Items) != 1 {
		t.Fatalf("expected 1 unpinned/orphan-entry rule discovered, got %+v", disc)
	}
	item := disc.Items[0]
	if item.Rule.ID != ruleID || item.HasPinnedEntry || !item.OrphanFromPins || !item.ManageableInScheduleApp || !item.ReadOnlyResultView || item.LatestConfirmedRun == nil {
		t.Fatalf("unexpected discovered orphan rule item: %+v", item)
	}

	// 11. Propose via HTTP IPC AFTER Core restart (reconstructing recipe from durable snapshot without in-memory cache!)
	// and verify HTTP IPC reject + discover endpoints end-to-end.
	ipc := eng3.IPCInfo()
	httpClient := &http.Client{Timeout: 5 * time.Second}
	doIPC := func(method, path string, body any) *http.Response {
		t.Helper()
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req, err := http.NewRequest(method, ipc.Addr+path, rdr)
		if err != nil {
			t.Fatalf("NewRequest(%s %s): %v", method, path, err)
		}
		req.Header.Set("Authorization", "Bearer "+eng3.ownerToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatalf("HTTP %s %s: %v", method, path, err)
		}
		return resp
	}

	httpPropResp := doIPC(http.MethodPost, "/v1/views/reflex/propose", model.GeneratedViewReflexProposeRequest{
		DefinitionID:   defID,
		Name:           "重启后从持久化快照提出候选",
		Recipient:      "master",
		RelativeWindow: "7d",
		Trigger:        model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, CronExpr: "0 8 * * *", Timezone: "Asia/Shanghai"},
	})
	defer func() { _ = httpPropResp.Body.Close() }()
	if httpPropResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/views/reflex/propose after restart: status=%d", httpPropResp.StatusCode)
	}
	var httpProp model.GeneratedViewReflexProposeResponse
	if err := json.NewDecoder(httpPropResp.Body).Decode(&httpProp); err != nil {
		t.Fatalf("decode propose response: %v", err)
	}
	if httpProp.Candidate.ID == "" || httpProp.CandidateDigest == "" {
		t.Fatalf("expected valid candidate from post-restart HTTP propose: %+v", httpProp)
	}

	httpRejResp := doIPC(http.MethodPost, "/v1/views/reflex/reject", model.GeneratedViewReflexRejectRequest{
		CandidateID: httpProp.Candidate.ID,
		Reason:      "http decline test",
	})
	defer func() { _ = httpRejResp.Body.Close() }()
	if httpRejResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/views/reflex/reject: status=%d", httpRejResp.StatusCode)
	}

	httpDiscResp := doIPC(http.MethodGet, "/v1/views/reflex/discover?workspace=proj-alpha", nil)
	defer func() { _ = httpDiscResp.Body.Close() }()
	if httpDiscResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/views/reflex/discover: status=%d", httpDiscResp.StatusCode)
	}
	var httpDisc model.GeneratedViewReflexDiscoveryResponse
	if err := json.NewDecoder(httpDiscResp.Body).Decode(&httpDisc); err != nil {
		t.Fatalf("decode discover response: %v", err)
	}
	if httpDisc.TotalRules != 1 || httpDisc.OrphanEntryCount != 1 {
		t.Fatalf("expected 1 orphan-entry rule via HTTP discover, got %+v", httpDisc)
	}
}

func TestGV07_1_ProposeFromDirectVerifiedExecutionWithoutViewOrPin(t *testing.T) {
	dataDir := t.TempDir()
	startTime := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	clk := newFakeClock(startTime)
	eng := newP212Engine(t, dataDir, clk, &p212CountingACPFactory{}, true)
	defer func() { _ = eng.Close() }()
	owner := p212OwnerCaller()

	seedGV07TaskAt(t, eng, model.ManagedTask{ID: "t-direct-1", Workspace: "proj-alpha", Title: "fail 1", Status: "failed", FailureReason: "timeout"}, startTime.Add(-2*time.Hour))
	tempRes := runGV06TaskSummaryReflex(t, eng, owner, "proj-alpha", "failed", 50)

	prop, pErr := eng.ProposeGeneratedViewReflexCandidate(context.Background(), owner, model.GeneratedViewReflexProposeRequest{
		SourceExecutionID: tempRes.RunID,
		ResultStepID:      "summarize_tasks",
		Name:              "直接从查询建立每日汇总",
		Recipient:         "master",
		RelativeWindow:    "7d",
		Trigger: model.ReflexTriggerSpec{
			Kind:     model.ReflexTriggerSchedule,
			CronExpr: "0 8 * * *",
			Timezone: "UTC",
		},
	})
	if pErr != nil {
		t.Fatalf("Propose from direct execution: %v", pErr)
	}
	en, eErr := eng.EnableGeneratedViewReflex(owner, model.GeneratedViewReflexEnableRequest{
		CandidateID:             prop.Candidate.ID,
		ExpectedCandidateDigest: prop.CandidateDigest,
		CreateGrant:             &model.GeneratedViewReflexGrantSpec{Basis: "direct query promotion approved"},
	})
	if eErr != nil {
		t.Fatalf("Enable from direct execution: %v", eErr)
	}
	if en.Rule.Status != model.ReflexRuleEnabled || en.SourcePinned {
		t.Fatalf("expected enabled unpinned rule, got %+v", en)
	}
}

func TestGV07_1_RejectStaticAndUnsupportedAndForbiddenPayloads(t *testing.T) {
	dataDir := t.TempDir()
	startTime := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	clk := newFakeClock(startTime)
	eng := newP212Engine(t, dataDir, clk, &p212CountingACPFactory{}, true)
	defer func() { _ = eng.Close() }()
	owner := p212OwnerCaller()
	mainSeg := eng.Snapshot().Segment.SegmentID

	// 1. Static unverified view MUST be rejected.
	rawSrc, layout := makeGV06Layout(t)
	srcKey := model.GeneratedViewSourceKey{WorkspaceID: "proj-alpha", SegmentID: mainSeg, MessageID: mainSeg + "#001", BlockID: "dv-static"}
	staticView, err := eng.CreateGeneratedViewForSegment(owner, storage.CreateGeneratedViewRequest{
		SourceKey: srcKey,
		Provenance: model.GeneratedViewProvenance{
			SourceKey:  srcKey,
			CallerKind: owner.Kind,
			CallerID:   owner.ID,
		},
		RawSource: rawSrc,
		Layout:    layout,
		CreatedBy: "owner",
	})
	if err != nil {
		t.Fatalf("CreateGeneratedViewForSegment: %v", err)
	}
	if _, pErr := eng.ProposeGeneratedViewReflexCandidate(context.Background(), owner, model.GeneratedViewReflexProposeRequest{
		DefinitionID: staticView.Definition.DefinitionID,
		Name:         "static view reflex",
		Recipient:    "master",
		Trigger:      model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, CronExpr: "0 8 * * *", Timezone: "UTC"},
	}); pErr == nil || pErr.Code != "view_query_not_verified" {
		t.Fatalf("expected view_query_not_verified for static view, got %v", pErr)
	}

	// 2. Forbidden raw payloads through ExecuteAction fail closed!
	for _, raw := range []string{
		`{"definition_id":"gview-1","name":"x","recipient":"master","raw_script":"echo hi","trigger":{"kind":"schedule","cron_expr":"0 8 * * *","timezone":"UTC"}}`,
		`{"definition_id":"gview-1","name":"x","recipient":"master","selection_ref":"row-1","trigger":{"kind":"schedule","cron_expr":"0 8 * * *","timezone":"UTC"}}`,
		`{"definition_id":"gview-1","name":"x","recipient":"master","fork_token":"seg_0123456789abcdef","trigger":{"kind":"schedule","cron_expr":"0 8 * * *","timezone":"UTC"}}`,
		`{"definition_id":"gview-1","name":"x","recipient":"master","snapshot_rows":[{"id":"t-1"}],"trigger":{"kind":"schedule","cron_expr":"0 8 * * *","timezone":"UTC"}}`,
	} {
		if _, execErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
			Action: model.ActionViewReflexPropose,
			Params: json.RawMessage(raw),
		}); execErr == nil || execErr.Code != "forbidden_view_reflex_content" {
			t.Fatalf("expected forbidden_view_reflex_content for %s, got %v", raw, execErr)
		}
	}

	// 3. Invalid timezone / cron rejected explicitly!
	seedGV07TaskAt(t, eng, model.ManagedTask{ID: "t-tz", Workspace: "proj-alpha", Title: "fail", Status: "failed"}, startTime.Add(-time.Hour))
	bound, _ := bindGV07VerifiedTaskView(t, eng, owner, "proj-alpha", mainSeg, mainSeg+"#002", "dv-1", 7)
	if _, tzErr := eng.ProposeGeneratedViewReflexCandidate(context.Background(), owner, model.GeneratedViewReflexProposeRequest{
		DefinitionID: bound.Definition.DefinitionID,
		Name:         "bad tz",
		Recipient:    "master",
		Trigger:      model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, CronExpr: "0 8 * * *", Timezone: "Mars/Olympus"},
	}); tzErr == nil || !strings.Contains(strings.ToLower(tzErr.Message), "timezone") {
		t.Fatalf("expected invalid timezone error, got %v", tzErr)
	}
}

func decodeSummaryMap(t *testing.T, raw any) model.ReflexGroupSummary {
	t.Helper()
	b, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	var out model.ReflexGroupSummary
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal summary %s: %v", string(b), err)
	}
	return out
}
