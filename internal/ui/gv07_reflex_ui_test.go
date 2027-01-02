package ui

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"dorothy/internal/core"
	"dorothy/internal/deepui"
	"dorothy/internal/model"
)

func seedGV07UIVerifiedCard(
	t *testing.T,
	eng *core.Engine,
	st *State,
	wsID string,
	segID string,
	msgID string,
	cardKey string,
	now time.Time,
) (string, string) {
	t.Helper()
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "ui"}

	eng.RegisterTask(model.ManagedTask{
		ID:            "ui-task-1",
		Workspace:     wsID,
		Title:         "unit test failure",
		Status:        "failed",
		FailureReason: "test_failed",
	})
	eng.RegisterTask(model.ManagedTask{
		ID:            "ui-task-2",
		Workspace:     wsID,
		Title:         "mystery failure",
		Status:        "failed",
		FailureReason: "",
	})

	paramsBytes, _ := json.Marshal(model.TaskListRequest{Workspace: wsID, Status: "failed", PageSize: 50})
	expose := true
	tempRes, rErr := eng.ExecuteTemporaryReflex(context.Background(), owner, model.TemporaryReflexRequest{
		Mode:      model.ReflexModePTC,
		Workspace: wsID,
		Steps: []model.ReflexStep{
			{
				ID:           "list_tasks",
				Kind:         model.ReflexStepKindAction,
				Op:           model.ActionTaskList,
				Workspace:    wsID,
				Params:       paramsBytes,
				ExposeResult: &expose,
			},
		},
	})
	if rErr != nil {
		t.Fatalf("ExecuteTemporaryReflex: %v", rErr)
	}

	bindResp, bErr := eng.RequestViewBinding(context.Background(), owner, model.ViewBindActionRequest{
		SourceExecutionID: tempRes.RunID,
		ResultStepID:      "list_tasks",
		AllowedFields:     []string{"id", "title", "status", "failure_reason", "updated_at"},
		WorkspaceID:       wsID,
		SegmentID:         segID,
		TurnID:            "turn-ui-gv07",
		BlockID:           "dv-0",
		WindowDays:        7,
		GroupBy:           "failure_reason",
		UnknownLabel:      "未知",
	})
	if bErr != nil {
		t.Fatalf("RequestViewBinding: %v", bErr)
	}

	rawSrc := `title = "最近七天失败任务"
root = Stack([tasks])
tasks = Table(
  [Col("id", "任务ID"), Col("title", "标题"), Col("status", "状态"), Col("failure_reason", "失败原因")],
  [["ui-task-1", "unit test failure", "failed", "test_failed"], ["ui-task-2", "mystery failure", "failed", ""]],
  {sortable: true}
)`
	layout := deepui.Project(rawSrc, deepui.ProjectOptions{SchemaVersion: model.GeneratedViewSchemaVersion})
	srcKey := model.GeneratedViewSourceKey{
		WorkspaceID: wsID,
		SegmentID:   segID,
		MessageID:   msgID,
		BlockID:     "dv-0",
	}
	bound, err := eng.BindFinalizedGeneratedView(context.Background(), owner, core.FinalizeBoundGeneratedViewRequest{
		SourceKey: srcKey,
		TurnID:    "turn-ui-gv07",
		TicketID:  bindResp.TicketID,
		RawSource: rawSrc,
		Layout:    layout,
		Provenance: model.GeneratedViewProvenance{
			SourceKey:  srcKey,
			CallerKind: owner.Kind,
			CallerID:   owner.ID,
		},
		CreatedBy: "ui",
	})
	if err != nil {
		t.Fatalf("BindFinalizedGeneratedView: %v", err)
	}

	// Register finalized card in UI State and attach verified snapshot.
	doc := deepui.Parse(rawSrc)
	if doc == nil || doc.Root == nil {
		t.Fatalf("deepui.Parse returned nil doc")
	}
	st.mu.Lock()
	if st.deepView == nil {
		st.deepView = newDeepViewStore()
	}
	snapCopy := bound.Snapshot
	skCopy := srcKey
	st.deepView.cards[cardKey] = &deepViewCardState{
		doc:             doc,
		workspaceID:     wsID,
		segmentID:       segID,
		generatedViewID: bound.Definition.DefinitionID,
		snapshotID:      bound.Snapshot.SnapshotID,
		presentationRev: bound.Definition.Revision,
		sourceKey:       &skCopy,
		resultSnapshot:  &snapCopy,
		observedAt:      now,
		tableFilterCol:  map[string]string{"tasks": "failure_reason"},
		tableFilterVal:  map[string]string{"tasks": "test_failed"},
		selectedRows:    map[string]int{"tasks": 0},
	}
	st.mu.Unlock()
	return bound.Definition.DefinitionID, bound.Snapshot.SnapshotID
}

// TestGV07_UI_TrustedHostFlowUnpinnedAndSideAppCloseIndependence verifies:
//  1. Trusted host chrome proposes a persistent reflex from an UNPINNED card,
//     excluding local card filters by default and never copying selections/tokens.
//  2. Untrusted DeepUI content attempts fail closed.
//  3. Confirmation review sheet displays target, recipient, relative window,
//     timezone, trigger, grant expiry, exit condition, and candidate digest.
//  4. Closing the side App and changing local display filters/sort/presentation
//     NEVER alters or stops the active persistent reflex rule.
//  5. Schedule system App (`system-schedule`) discovers unpinned ("无入口") rules
//     with read-only confirmed run summaries, and revoking a rule preserves the card.
func TestGV07_UI_TrustedHostFlowUnpinnedAndSideAppCloseIndependence(t *testing.T) {
	dataDir := t.TempDir()
	shanghai, _ := time.LoadLocation("Asia/Shanghai")
	curNow := time.Date(2026, 12, 18, 7, 30, 0, 0, shanghai)
	nowFn := func() time.Time { return curNow }

	eng := startGV05UIEngine(t, dataDir, nowFn)
	defer func() { _ = eng.Close() }()
	mainSeg := eng.Snapshot().Segment.SegmentID
	if mainSeg == "" {
		mainSeg = "seg-main"
	}

	st := NewState(eng)
	fakeWV := NewFakeWebViewBackend()
	st.Sidebar().SetBackend(fakeWV)

	cardKey := "msg-gv07-1#0"
	defID, snapID := seedGV07UIVerifiedCard(t, eng, st, "ws-alpha", mainSeg, mainSeg+"#001", cardKey, curNow)

	reflexHost := NewDeepViewReflexHost(st, st.Sidebar(), st.DeepViewSide(), eng)

	// 1. Untrusted WebView / model button cannot promote or enable a reflex!
	if err := reflexHost.RejectUntrustedReflexAttempt("webview:model-button"); err == nil {
		t.Fatalf("expected untrusted reflex attempt to be rejected")
	}
	if !reflexHost.CanProposeFromCard(cardKey) {
		t.Fatalf("expected verified finalized card to be eligible for trusted host promotion")
	}

	// 2. Expand card into side App (still NOT pinned!).
	sideSnap, err := st.DeepViewSide().ExpandCard(cardKey, false)
	if err != nil || sideSnap == nil {
		t.Fatalf("ExpandCard: snap=%v err=%v", sideSnap, err)
	}

	// 3. Propose daily 08:00 reflex from unpinned card without copying local filter or row selection.
	grantExp := curNow.Add(30 * 24 * time.Hour).UTC()
	ruleExp := curNow.Add(14 * 24 * time.Hour).UTC()
	sheet, propResp, err := reflexHost.ProposeFromCard(context.Background(), cardKey, DeepViewReflexProposeOptions{
		Name:                "每天早八点汇总最近七天失败任务",
		Recipient:           "master",
		RelativeWindow:      "7d",
		IncludeLocalFilters: false,
		Trigger: model.ReflexTriggerSpec{
			Kind:     model.ReflexTriggerSchedule,
			CronExpr: "0 8 * * *",
			Timezone: "Asia/Shanghai",
		},
		ExitCondition:  model.ReflexExitCondition{ExpiresAt: &ruleExp},
		GrantExpiresAt: &grantExp,
	})
	if err != nil {
		t.Fatalf("ProposeFromCard: %v", err)
	}
	if sheet.CandidateDigest == "" || sheet.Review.SourcePinned || len(sheet.Review.ExcludedLocalFilters) != 1 || len(sheet.Review.IncludedFilters) != 0 {
		t.Fatalf("unexpected review sheet: %+v", sheet)
	}
	joinedLines := strings.Join(sheet.ConfirmedLines, "\n")
	for _, want := range []string{"ws-alpha", "master", "7d", "Asia/Shanghai", "0 8 * * *", "独立授权有效期", "退出条件", sheet.CandidateDigest} {
		if !strings.Contains(joinedLines, want) {
			t.Fatalf("confirmation sheet missing %q:\n%s", want, joinedLines)
		}
	}

	// 3b. Run zero-side-effect dry-run via trusted host chrome and attach to confirmation sheet.
	dryRep, dryDigest, err := reflexHost.TestRunCandidate(context.Background(), propResp.Candidate.ID, model.ReflexTrialRequest{})
	if err != nil {
		t.Fatalf("TestRunCandidate: %v", err)
	}
	if !dryRep.DryRun || dryRep.SideEffects != 0 || dryRep.ModelCalls != 0 || dryDigest != sheet.CandidateDigest {
		t.Fatalf("unexpected UI dry-run preview: rep=%+v digest=%s", dryRep, dryDigest)
	}
	if updatedSheet, ok := reflexHost.PendingReview(propResp.Candidate.ID); !ok || updatedSheet.DryRun == nil {
		t.Fatalf("expected dry-run preview attached to pending review sheet")
	}

	// 4. Owner confirms and enables rule with independent long-term grant.
	enResp, err := reflexHost.ConfirmAndEnable(context.Background(), model.GeneratedViewReflexEnableRequest{
		CandidateID: propResp.Candidate.ID,
		CreateGrant: &model.GeneratedViewReflexGrantSpec{
			Basis:     "master approved in trusted host confirmation sheet",
			ExpiresAt: &grantExp,
		},
	})
	if err != nil {
		t.Fatalf("ConfirmAndEnable: %v", err)
	}
	ruleID := enResp.Rule.ID
	ruleVerBefore := enResp.Rule.Version

	// 5. Close side App AND mutate local card presentation/filter/sort -> active rule MUST NOT change!
	st.Sidebar().CloseApp(DeepViewSideAppID(defID))
	st.mu.Lock()
	card := st.deepView.cards[cardKey]
	card.presentationRev++
	card.tableFilterVal["tasks"] = "changed_local_display_only"
	card.sortCol = map[string]int{"tasks": 1}
	st.mu.Unlock()

	// Verify active rule in Core is completely untouched by closing side App & changing presentation!
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "ui"}
	liveRule, rErr := eng.GetReflexRule(owner, ruleID)
	if rErr != nil {
		t.Fatalf("GetReflexRule: %v", rErr)
	}
	if liveRule.Status != model.ReflexRuleEnabled || liveRule.Version != ruleVerBefore {
		t.Fatalf("closing side App or changing presentation must not modify rule: status=%s ver=%d (want enabled v%d)", liveRule.Status, liveRule.Version, ruleVerBefore)
	}

	// 6. Built-in Schedule system App (`system-schedule`) discovers the unpinned ("无入口") rule!
	schedSpec, ok := LookupSystemAppSpec(SystemAppScheduleID)
	if !ok {
		t.Fatalf("LookupSystemAppSpec(%s) not found", SystemAppScheduleID)
	}
	schedCaller, schedToken, err := eng.IssueSystemViewGrant("system-schedule/view-1", "ws-alpha", schedSpec.AllowedCoreActions, nil)
	if err != nil {
		t.Fatalf("IssueSystemViewGrant(system-schedule): %v", err)
	}
	defer eng.RevokeSystemViewGrant(schedToken)

	schedHost := NewDeepViewReflexHost(st, st.Sidebar(), st.DeepViewSide(), eng)
	schedHost.SetCaller(schedCaller)
	disc, err := schedHost.DiscoverRules(context.Background(), model.GeneratedViewReflexDiscoverRequest{
		WorkspaceID: "ws-alpha",
	})
	if err != nil {
		t.Fatalf("Schedule App DiscoverRules: %v", err)
	}
	if disc.TotalRules != 1 || disc.OrphanEntryCount != 1 || disc.Items[0].Rule.ID != ruleID || !disc.Items[0].OrphanFromPins || !disc.Items[0].ReadOnlyResultView {
		t.Fatalf("expected Schedule App to discover unpinned rule %s, got %+v", ruleID, disc)
	}

	// 7. Revoke rule via Schedule App -> card in UI State MUST remain intact!
	revokedRule, err := schedHost.ManageRule(context.Background(), model.ActionReflexRevoke, ruleID, model.ReflexRuleReasonRequest{
		Reason: "revoked from schedule system app",
	})
	if err != nil {
		t.Fatalf("Schedule App ManageRule(revoke): %v", err)
	}
	if revokedRule.Status != model.ReflexRuleRevoked {
		t.Fatalf("expected revoked status, got %s", revokedRule.Status)
	}

	st.mu.Lock()
	preservedCard := st.deepView.cards[cardKey]
	st.mu.Unlock()
	if preservedCard == nil || preservedCard.snapshotID != snapID || preservedCard.generatedViewID != defID {
		t.Fatalf("revoking persistent rule must NOT delete card or snapshot: %+v", preservedCard)
	}

	m := reflexHost.Metrics()
	if m.ProposeCalls != 1 || m.EnableCalls != 1 || m.BlockedUntrusted != 1 || m.ModelTurns != 0 {
		t.Fatalf("unexpected GV-07 UI host metrics: %+v", m)
	}
}
