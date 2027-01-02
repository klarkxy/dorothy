package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.etcd.io/bbolt"

	"dorothy/internal/acpclient"
	"dorothy/internal/model"
	"dorothy/internal/storage"
)

func startGV05OfflineEngine(t *testing.T, dataDir string, nowFn func() time.Time) *Engine {
	t.Helper()
	cfg := model.DefaultConfig(dataDir)
	cfg.Dream.Enabled = false
	eng, err := NewEngine(EngineOptions{
		Config: cfg,
		// Strictly model-free: attempting to instantiate an ACP client fails the test!
		NewACPClient: func() acpclient.SessionRunner {
			t.Errorf("GV-05 invariant violated: ACP/model client was unexpectedly launched")
			return nil
		},
		Browser:        &fakeBrowser{},
		Now:            nowFn,
		DiscoverAgents: func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	if nowFn != nil {
		eng.store.SetNowFunc(nowFn)
	}
	return eng
}

func seedGV05CoreView(t *testing.T, eng *Engine, caller model.CallerIdentity, ws, segID, msgID, blockID, title string, verifiedExecID string, now time.Time) storage.CreateGeneratedViewResult {
	t.Helper()
	srcKey := model.GeneratedViewSourceKey{
		WorkspaceID: ws,
		SegmentID:   segID,
		MessageID:   msgID,
		BlockID:     blockID,
	}
	layout := model.NormalizedViewLayout{
		SchemaVersion:   model.GeneratedViewSchemaVersion,
		Title:           title,
		RedactedSummary: "离线摘要：" + title,
		Root: &model.ProjectedNode{
			NodeID:   "root",
			StableID: true,
			Type:     model.ProjectedNodeStack,
			Children: []model.ProjectedNode{
				{
					NodeID:   "tbl_tasks",
					StableID: true,
					Type:     model.ProjectedNodeTable,
					Sortable: true,
					Columns: []model.ProjectedTableColumn{
						{Key: "id", Label: "任务", Sortable: true},
						{Key: "reason", Label: "原因", Filterable: true},
					},
				},
			},
		},
	}

	req := storage.CreateGeneratedViewRequest{
		SourceKey: srcKey,
		Provenance: model.GeneratedViewProvenance{
			SourceKey:  srcKey,
			CallerKind: caller.Kind,
			CallerID:   caller.ID,
		},
		RawSource: `root = Stack([Text("` + title + `")])`,
		Layout:    layout,
		CreatedBy: caller.SourceLabel(),
	}

	if verifiedExecID != "" {
		seedGV04VerifiedTaskRun(t, eng.store, verifiedExecID, ws, segID, caller.ID, "turn-1", []any{
			map[string]any{"id": "task-1", "workspace_id": ws, "failure_reason": "test_failure", "last_failed_at": "2026-12-20T07:00:00Z", "attempt_no": 2},
			map[string]any{"id": "task-2", "workspace_id": ws, "failure_reason": "timeout", "last_failed_at": "2026-12-19T22:00:00Z", "attempt_no": 1},
		}, now)
		req.Bindings = []model.ViewBindingRequest{
			{
				SourceExecutionID: verifiedExecID,
				ResultStepID:      "step-list-failed",
				AllowedFields:     []string{"id", "failure_reason", "last_failed_at", "attempt_no"},
				WorkspaceID:       ws,
				SegmentID:         segID,
				TurnID:            "turn-1",
				BlockID:           blockID,
				CallerKind:        caller.Kind,
				CallerID:          caller.ID,
			},
		}
	}

	res, err := eng.CreateGeneratedViewForSegment(caller, req)
	if err != nil {
		t.Fatalf("CreateGeneratedViewForSegment: %v", err)
	}
	return res
}

func mustMarshalGV05Params(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return b
}

func TestGV05_CorePinReopenAcrossRestartOfflineZeroExecutions(t *testing.T) {
	dataDir := t.TempDir()
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	eng1 := startGV05OfflineEngine(t, dataDir, nowFn)
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner_ui"}

	mainSeg, _, err := eng1.store.ResolveSegmentOrRef("main")
	if err != nil {
		t.Fatalf("ResolveSegmentOrRef(main): %v", err)
	}

	view := seedGV05CoreView(t, eng1, owner, "ws-alpha", mainSeg.SegmentID, mainSeg.SegmentID+"#001", "dv-0", "最近七天失败任务", "run-gv05-core-1", now)

	// Record baseline counts before pinning.
	rulesBefore, _ := eng1.store.ListReflexRules(true)
	runsBefore, _ := eng1.store.ListReflexRuns()
	notifsBefore, _ := eng1.store.ListPendingNotifications(false)

	// 1. Pin via official managed Core action view.pin.
	pinResp1, execErr := eng1.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action:    model.ActionViewPin,
		Workspace: "ws-alpha",
		TargetID:  view.Definition.DefinitionID,
		Params: mustMarshalGV05Params(t, model.ViewPinRequest{
			WorkspaceID:  "ws-alpha",
			DefinitionID: view.Definition.DefinitionID,
			Label:        "最近七天失败任务",
			Preferences: model.PinnedViewPreferences{
				FilterColumn: "failure_reason",
				FilterValue:  "test_failure",
				SortColumn:   "last_failed_at",
				SortAsc:      false,
			},
		}),
	})
	if execErr != nil {
		t.Fatalf("ActionViewPin #1 failed: %v", execErr)
	}
	pin1 := pinResp1.Data.(model.PinnedGeneratedViewEntry)
	if pin1.PinID == "" || !pin1.Dormant || pin1.Capability != model.PinnedViewRefreshable {
		t.Fatalf("unexpected pin1: %+v", pin1)
	}
	if pin1.QueryRef == nil || pin1.QueryRef.GrantsAuthority {
		t.Fatalf("pin1 query_ref must be non-granting: %+v", pin1.QueryRef)
	}

	// 2. Duplicate pin must remain unique (GV-05-1).
	pinResp2, execErr := eng1.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action:    model.ActionViewPin,
		Workspace: "ws-alpha",
		TargetID:  view.Definition.DefinitionID,
		Params: mustMarshalGV05Params(t, model.ViewPinRequest{
			WorkspaceID:  "ws-alpha",
			DefinitionID: view.Definition.DefinitionID,
			Label:        "最近七天失败任务",
			Preferences:  pin1.Preferences,
		}),
	})
	if execErr != nil {
		t.Fatalf("ActionViewPin #2 failed: %v", execErr)
	}
	pin2 := pinResp2.Data.(model.PinnedGeneratedViewEntry)
	if pin2.PinID != pin1.PinID || pinResp2.Changed {
		t.Fatalf("repeat pin created duplicate or mutated: %+v changed=%v", pin2, pinResp2.Changed)
	}

	// Verify pinning created ZERO reflex rules, ZERO runs, ZERO notifications!
	rulesAfterPin, _ := eng1.store.ListReflexRules(true)
	runsAfterPin, _ := eng1.store.ListReflexRuns()
	notifsAfterPin, _ := eng1.store.ListPendingNotifications(false)
	if len(rulesAfterPin) != len(rulesBefore) || len(runsAfterPin) != len(runsBefore) || len(notifsAfterPin) != len(notifsBefore) {
		t.Fatalf("pinning caused side effects: rules=%d->%d runs=%d->%d notifs=%d->%d",
			len(rulesBefore), len(rulesAfterPin), len(runsBefore), len(runsAfterPin), len(notifsBefore), len(notifsAfterPin))
	}

	// Also append a newer presentation revision AFTER pinning to confirm reopened
	// pin stays bound to its saved immutable revision/snapshot unless updated.
	laterLayout := view.Definition.Layout
	laterLayout.Title = "后续新布局"
	if _, _, err := eng1.store.AppendPresentationRevision(storage.AppendPresentationRevisionRequest{
		DefinitionID: view.Definition.DefinitionID,
		Layout:       laterLayout,
	}); err != nil {
		t.Fatalf("AppendPresentationRevision: %v", err)
	}

	// 3. Full Core restart (close Engine #1, start fresh model-free Engine #2).
	if err := eng1.Close(); err != nil {
		t.Fatalf("eng1.Close: %v", err)
	}

	eng2 := startGV05OfflineEngine(t, dataDir, func() time.Time { return now.Add(24 * time.Hour) })
	defer func() { _ = eng2.Close() }()

	// 4. Startup local visibility check via ActionViewPinList (zero queries/runs/rules/notifs).
	listResp, execErr := eng2.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action:    model.ActionViewPinList,
		Workspace: "ws-alpha",
		Params:    mustMarshalGV05Params(t, model.ViewPinListRequest{WorkspaceID: "ws-alpha"}),
	})
	if execErr != nil {
		t.Fatalf("ActionViewPinList after restart failed: %v", execErr)
	}
	reports := listResp.Data.([]model.PinnedViewVisibilityReport)
	if len(reports) != 1 {
		t.Fatalf("expected 1 unique pin after restart, got %d", len(reports))
	}
	if reports[0].Availability != model.PinnedViewAvailable || !reports[0].Readable || reports[0].StatusLabel != model.PinnedViewDormancyLabel {
		t.Fatalf("unexpected visibility report after restart: %+v", reports[0])
	}

	// 5. Reopen via ActionViewPinReopen while 100% offline/model-free.
	reopenResp, execErr := eng2.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action:    model.ActionViewPinReopen,
		Workspace: "ws-alpha",
		TargetID:  pin1.PinID,
		Params:    mustMarshalGV05Params(t, model.ViewPinReopenRequest{WorkspaceID: "ws-alpha", PinID: pin1.PinID}),
	})
	if execErr != nil {
		t.Fatalf("ActionViewPinReopen after restart failed: %v", execErr)
	}
	reopened := reopenResp.Data.(model.ReopenedPinnedViewResult)
	if reopened.Entry.PinID != pin1.PinID ||
		reopened.Resolved.Presentation.Revision != 1 ||
		reopened.Resolved.Snapshot.SnapshotID != view.Snapshot.SnapshotID {
		t.Fatalf("reopened pin drifted from saved immutable revision/snapshot: %+v", reopened)
	}
	if !reopened.ReadOnly || !reopened.Dormant || !reopened.OfflineReadable || reopened.StatusLabel != model.PinnedViewDormancyLabel {
		t.Fatalf("reopened pin dormancy/read-only metadata mismatch: %+v", reopened)
	}
	if reopened.QueryExecuted || reopened.ToolExecuted || reopened.ReflexExecuted ||
		reopened.ModelTurns != 0 || reopened.BackgroundJobsCreated != 0 ||
		reopened.RulesCreated != 0 || reopened.NotificationsSent != 0 {
		t.Fatalf("GV-05-1 violation: reopen executed side effects: %+v", reopened)
	}

	// Double-check durable store counters remain strictly unchanged after restart + list + reopen.
	rulesAfterReopen, _ := eng2.store.ListReflexRules(true)
	runsAfterReopen, _ := eng2.store.ListReflexRuns()
	notifsAfterReopen, _ := eng2.store.ListPendingNotifications(false)
	if len(rulesAfterReopen) != len(rulesBefore) || len(runsAfterReopen) != len(runsBefore) || len(notifsAfterReopen) != len(notifsBefore) {
		t.Fatalf("GV-05-1 violation: restart+reopen mutated store counts: rules=%d runs=%d notifs=%d",
			len(rulesAfterReopen), len(runsAfterReopen), len(notifsAfterReopen))
	}
}

func TestGV05_CoreForbiddenPayloadRejectedFailClosed(t *testing.T) {
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	eng := startGV05OfflineEngine(t, t.TempDir(), func() time.Time { return now })
	defer func() { _ = eng.Close() }()

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner_ui"}
	mainSeg, _, _ := eng.store.ResolveSegmentOrRef("main")
	view := seedGV05CoreView(t, eng, owner, "ws-alpha", mainSeg.SegmentID, mainSeg.SegmentID+"#001", "dv-0", "安全校验卡", "", now)

	badPayloads := []struct {
		name string
		raw  string
	}{
		{"channel_token", `{"workspace_id":"ws-alpha","definition_id":"` + view.Definition.DefinitionID + `","channel_token":"tok-12345"}`},
		{"raw_html", `{"workspace_id":"ws-alpha","definition_id":"` + view.Definition.DefinitionID + `","raw_html":"<div>full page</div>"}`},
		{"unsent_draft", `{"workspace_id":"ws-alpha","definition_id":"` + view.Definition.DefinitionID + `","unsent_draft":"未发送草稿"}`},
		{"credentials", `{"workspace_id":"ws-alpha","definition_id":"` + view.Definition.DefinitionID + `","credentials":"secret"}`},
		{"model_context", `{"workspace_id":"ws-alpha","definition_id":"` + view.Definition.DefinitionID + `","model_context":"prompt"}`},
		{"selection", `{"workspace_id":"ws-alpha","definition_id":"` + view.Definition.DefinitionID + `","selection":"row-1"}`},
		{"bearer_in_pref", `{"workspace_id":"ws-alpha","definition_id":"` + view.Definition.DefinitionID + `","preferences":{"filter_value":"Bearer eyJhbGciOiJIUzI1NiJ9"}}`},
		{"owner_token_in_label", `{"workspace_id":"ws-alpha","definition_id":"` + view.Definition.DefinitionID + `","label":"DOROTHY_OWNER_TOKEN=supersecret"}`},
		{"script_tag_in_label", `{"workspace_id":"ws-alpha","definition_id":"` + view.Definition.DefinitionID + `","label":"<script>alert(1)</script>"}`},
	}

	for _, tc := range badPayloads {
		_, execErr := eng.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
			Action:    model.ActionViewPin,
			Workspace: "ws-alpha",
			TargetID:  view.Definition.DefinitionID,
			Params:    json.RawMessage(tc.raw),
		})
		if execErr == nil {
			t.Fatalf("case %s: expected forbidden payload rejection, got nil", tc.name)
		}
		if execErr.Status != http.StatusBadRequest || execErr.Code != "forbidden_pin_content" {
			t.Fatalf("case %s: expected 400 forbidden_pin_content, got %d %s (%s)", tc.name, execErr.Status, execErr.Code, execErr.Message)
		}
	}

	// Ensure zero pins were persisted.
	list, _, err := eng.store.ListPinnedGeneratedViews("ws-alpha")
	if err != nil || len(list) != 0 {
		t.Fatalf("expected 0 persisted pins after rejected payloads, got %d err=%v", len(list), err)
	}
}

func TestGV05_CoreAuthRevocationCrossWorkspaceAndRestrictedFork(t *testing.T) {
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	eng := startGV05OfflineEngine(t, t.TempDir(), func() time.Time { return now })
	defer func() { _ = eng.Close() }()

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner_ui"}
	mainSeg, _, _ := eng.store.ResolveSegmentOrRef("main")

	// Append 1 message on main BEFORE forking so fork anchor is #001.
	msgPre, execErr := eng.SendSegmentMessage(context.Background(), owner, model.SegmentMessageRequest{
		SegmentID: mainSeg.SegmentID,
		Text:      "before fork",
	})
	if execErr != nil {
		t.Fatalf("SendSegmentMessage #001: %v", execErr)
	}

	// Fork a restricted child branch anchored at msgPre (#001, scoped strictly to ws-alpha).
	forkResp, forkGrant, execErr := eng.ForkSegmentWithGrant(context.Background(), owner, model.SegmentForkRequest{
		ParentSegmentID: mainSeg.SegmentID,
		BranchRef:       "branch/gv05-fork",
		Role:            model.SegmentRoleBranch,
		WorkspaceID:     "ws-alpha",
		ForkFromMsgID:   msgPre.Message.ID,
		Brief:           "Restricted GV-05 fork",
	})
	if execErr != nil {
		t.Fatalf("ForkSegmentWithGrant: %v", execErr)
	}

	// Create message #002 on main AFTER the fork anchor and pin a view from it.
	postForkView := seedGV05CoreView(t, eng, owner, "ws-alpha", mainSeg.SegmentID, mainSeg.SegmentID+"#002", "dv-0", "分叉后主干卡片", "", now)
	pinPostFork, _, err := eng.PinGeneratedView(owner, model.ViewPinRequest{
		WorkspaceID:  "ws-alpha",
		DefinitionID: postForkView.Definition.DefinitionID,
		Label:        "分叉后主干卡片",
	})
	if err != nil {
		t.Fatalf("PinGeneratedView post-fork: %v", err)
	}

	// Restricted fork attempt caller CANNOT mutate pins and CANNOT see/reopen post-fork-anchor pin!
	forkCaller := model.CallerIdentity{
		Kind:      model.CallerSegmentAttempt,
		ID:        forkGrant.SegmentID + "/" + forkGrant.AttemptID,
		SegmentID: forkGrant.SegmentID,
		AttemptID: forkGrant.AttemptID,
		Scope:     forkGrant.Scope,
		Workspace: "ws-alpha",
	}

	if _, execErr := eng.ExecuteAction(context.Background(), forkCaller, model.ActionInvokeRequest{
		Action:    model.ActionViewPin,
		Workspace: "ws-alpha",
		TargetID:  postForkView.Definition.DefinitionID,
		Params:    mustMarshalGV05Params(t, model.ViewPinRequest{WorkspaceID: "ws-alpha", DefinitionID: postForkView.Definition.DefinitionID}),
	}); execErr == nil || execErr.Status != http.StatusForbidden {
		t.Fatalf("expected 403 when segment attempt tries to pin, got %v", execErr)
	}

	forkListResp, execErr := eng.ExecuteAction(context.Background(), forkCaller, model.ActionInvokeRequest{
		Action:    model.ActionViewPinList,
		Workspace: "ws-alpha",
		Params:    mustMarshalGV05Params(t, model.ViewPinListRequest{WorkspaceID: "ws-alpha", ViewerSegmentID: forkResp.Segment.SegmentID}),
	})
	if execErr != nil {
		t.Fatalf("fork ActionViewPinList: %v", execErr)
	}
	forkReports := forkListResp.Data.([]model.PinnedViewVisibilityReport)
	if len(forkReports) != 1 || forkReports[0].Availability != model.PinnedViewOutOfScope || forkReports[0].Readable {
		t.Fatalf("expected post-fork pin to be out_of_scope for restricted fork, got %+v", forkReports)
	}
	if _, execErr := eng.ExecuteAction(context.Background(), forkCaller, model.ActionInvokeRequest{
		Action:    model.ActionViewPinReopen,
		Workspace: "ws-alpha",
		TargetID:  pinPostFork.PinID,
		Params:    mustMarshalGV05Params(t, model.ViewPinReopenRequest{WorkspaceID: "ws-alpha", PinID: pinPostFork.PinID, ViewerSegmentID: forkResp.Segment.SegmentID}),
	}); execErr == nil || execErr.Status != http.StatusForbidden {
		t.Fatalf("expected 403 reopening post-fork pin from restricted fork, got %v", execErr)
	}

	// Cross-workspace CallerAppView bound to ws-beta cannot list or reopen ws-alpha's pins.
	wsBetaCaller, _, err := eng.IssueSystemViewGrant("view-beta", "ws-beta", []model.ActionName{model.ActionViewPinList, model.ActionViewPinReopen}, nil)
	if err != nil {
		t.Fatalf("IssueSystemViewGrant: %v", err)
	}
	if _, execErr := eng.ExecuteAction(context.Background(), wsBetaCaller, model.ActionInvokeRequest{
		Action:    model.ActionViewPinList,
		Workspace: "ws-alpha",
		Params:    mustMarshalGV05Params(t, model.ViewPinListRequest{WorkspaceID: "ws-alpha"}),
	}); execErr == nil || execErr.Status != http.StatusForbidden {
		t.Fatalf("expected 403 cross-workspace list, got %v", execErr)
	}
	if _, execErr := eng.ExecuteAction(context.Background(), wsBetaCaller, model.ActionInvokeRequest{
		Action:    model.ActionViewPinReopen,
		Workspace: "ws-beta",
		TargetID:  pinPostFork.PinID,
		Params:    mustMarshalGV05Params(t, model.ViewPinReopenRequest{WorkspaceID: "ws-beta", PinID: pinPostFork.PinID}),
	}); execErr == nil || execErr.Status != http.StatusForbidden {
		t.Fatalf("expected 403 cross-workspace reopen, got %v", execErr)
	}

	// Durable revocation blocks reopen immediately, surfaces Availability=revoked, and stays removable!
	if _, err := eng.RevokeGeneratedViewAccess(owner, RevokeViewAccessRequest{
		DefinitionID: postForkView.Definition.DefinitionID,
		WorkspaceID:  "ws-alpha",
		Reason:       "owner_revoked_scope",
	}); err != nil {
		t.Fatalf("RevokeGeneratedViewAccess: %v", err)
	}
	revList, err := eng.InspectPinnedGeneratedViews(owner, "ws-alpha", "")
	if err != nil || len(revList) != 1 || revList[0].Availability != model.PinnedViewRevoked || revList[0].Readable || !revList[0].Removable {
		t.Fatalf("expected Availability=revoked & Removable=true, got %+v err=%v", revList, err)
	}
	if _, err := eng.ReopenPinnedGeneratedView(owner, model.ViewPinReopenRequest{WorkspaceID: "ws-alpha", PinID: pinPostFork.PinID}); !errors.Is(err, ErrPinRevoked) {
		t.Fatalf("expected ErrPinRevoked on reopen, got %v", err)
	}
	unpinRes, err := eng.UnpinGeneratedView(owner, model.ViewUnpinRequest{WorkspaceID: "ws-alpha", PinID: pinPostFork.PinID})
	if err != nil || !unpinRes.Removed {
		t.Fatalf("expected revoked pin to be cleanly removable, got %+v err=%v", unpinRes, err)
	}
}

func TestGV05_CoreMissingDefHistoryCorruptionDuplicateTitleAndUnpinIndependence(t *testing.T) {
	dataDir := t.TempDir()
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	eng1 := startGV05OfflineEngine(t, dataDir, func() time.Time { return now })
	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "owner_ui"}
	mainSeg, _, _ := eng1.store.ResolveSegmentOrRef("main")

	// Create 3 distinct views (first 2 share the EXACT same title to verify D169).
	vMissingDef := seedGV05CoreView(t, eng1, owner, "ws-alpha", mainSeg.SegmentID, mainSeg.SegmentID+"#001", "dv-0", "同名失败看板", "", now)
	vMissingHist := seedGV05CoreView(t, eng1, owner, "ws-alpha", mainSeg.SegmentID, mainSeg.SegmentID+"#002", "dv-0", "同名失败看板", "", now)
	vCorrupt := seedGV05CoreView(t, eng1, owner, "ws-alpha", mainSeg.SegmentID, mainSeg.SegmentID+"#003", "dv-0", "损坏入口测试", "", now)

	// Create an independently enabled persistent reflex rule linked for navigation only.
	rule, err := eng1.store.CreateReflexRule(model.ReflexRule{
		Name:    "每日早八点失败任务提醒",
		Scope:   model.ReflexScopeSpec{Workspace: "ws-alpha"},
		Status:  model.ReflexRuleEnabled,
		Trigger: model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, CronExpr: "0 8 * * *", Timezone: "UTC"},
	})
	if err != nil {
		t.Fatalf("CreateReflexRule: %v", err)
	}

	pDef, _, err := eng1.PinGeneratedView(owner, model.ViewPinRequest{
		WorkspaceID:  "ws-alpha",
		DefinitionID: vMissingDef.Definition.DefinitionID,
		Label:        "同名失败看板",
		RuleRefs:     []model.PinnedViewRuleNavRef{{RuleID: rule.ID, RuleName: rule.Name}},
	})
	if err != nil {
		t.Fatalf("pin pDef: %v", err)
	}
	pHist, _, err := eng1.PinGeneratedView(owner, model.ViewPinRequest{
		WorkspaceID:  "ws-alpha",
		DefinitionID: vMissingHist.Definition.DefinitionID,
		Label:        "同名失败看板",
	})
	if err != nil {
		t.Fatalf("pin pHist: %v", err)
	}
	pCorrupt, _, err := eng1.PinGeneratedView(owner, model.ViewPinRequest{
		WorkspaceID:  "ws-alpha",
		DefinitionID: vCorrupt.Definition.DefinitionID,
		Label:        "损坏入口测试",
	})
	if err != nil {
		t.Fatalf("pin pCorrupt: %v", err)
	}
	if pDef.PinID == pHist.PinID {
		t.Fatalf("duplicate title pins must retain distinct PinIDs")
	}

	// Verify optimistic CAS conflict via managed ActionViewPinRename.
	if _, execErr := eng1.ExecuteAction(context.Background(), owner, model.ActionInvokeRequest{
		Action:    model.ActionViewPinRename,
		Workspace: "ws-alpha",
		TargetID:  pDef.PinID,
		Params: mustMarshalGV05Params(t, model.ViewPinRenameRequest{
			WorkspaceID:     "ws-alpha",
			PinID:           pDef.PinID,
			Label:           "非法旧版本改名",
			ExpectedVersion: 99,
		}),
	}); execErr == nil || execErr.Status != http.StatusConflict || execErr.Code != "version_conflict" {
		t.Fatalf("expected 409 version_conflict on stale rename, got %v", execErr)
	}

	if err := eng1.Close(); err != nil {
		t.Fatalf("eng1.Close: %v", err)
	}

	// Simulate on-disk missing definition, missing history binding, and corrupted pin JSON.
	dbPath := filepath.Join(dataDir, "dorothy.db")
	rawDB, err := bbolt.Open(dbPath, 0o600, &bbolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("bbolt.Open raw: %v", err)
	}
	if err := rawDB.Update(func(tx *bbolt.Tx) error {
		if b := tx.Bucket([]byte("generated_view_defs")); b != nil {
			_ = b.Delete([]byte(vMissingDef.Definition.DefinitionID + ":00000000000000000001"))
		}
		if b := tx.Bucket([]byte("generated_view_bindings")); b != nil {
			_ = b.Delete([]byte(vMissingHist.Definition.SourceKey.CanonicalKey()))
		}
		if b := tx.Bucket([]byte("generated_view_pins")); b != nil {
			corruptKey := []byte("gvpin|" + strconv.Itoa(len("ws-alpha")) + ":ws-alpha|" + strconv.Itoa(len(pCorrupt.PinID)) + ":" + pCorrupt.PinID)
			if err := b.Put(corruptKey, []byte("{broken-json")); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("rawDB.Update: %v", err)
	}
	_ = rawDB.Close()

	// Restart Core and verify startup local visibility catches all 3 cleanly!
	eng2 := startGV05OfflineEngine(t, dataDir, func() time.Time { return now.Add(time.Hour) })
	defer func() { _ = eng2.Close() }()

	reports, err := eng2.InspectPinnedGeneratedViews(owner, "ws-alpha", "")
	if err != nil {
		t.Fatalf("InspectPinnedGeneratedViews: %v", err)
	}
	if len(reports) != 3 {
		t.Fatalf("expected 3 visibility reports, got %d", len(reports))
	}
	byID := make(map[string]model.PinnedViewVisibilityReport, len(reports))
	for _, r := range reports {
		byID[r.Entry.PinID] = r
	}
	if byID[pDef.PinID].Availability != model.PinnedViewMissingDefinition || !byID[pDef.PinID].Removable || byID[pDef.PinID].ActiveLinkedRules != 1 {
		t.Fatalf("expected pDef missing_definition + ActiveLinkedRules=1, got %+v", byID[pDef.PinID])
	}
	if byID[pHist.PinID].Availability != model.PinnedViewMissingHistory || !byID[pHist.PinID].Removable {
		t.Fatalf("expected pHist missing_history, got %+v", byID[pHist.PinID])
	}
	if byID[pCorrupt.PinID].Availability != model.PinnedViewCorrupted || !byID[pCorrupt.PinID].Removable {
		t.Fatalf("expected pCorrupt corrupted, got %+v", byID[pCorrupt.PinID])
	}

	// Reopen must fail closed on all 3 invalid entries.
	for _, pid := range []string{pDef.PinID, pHist.PinID, pCorrupt.PinID} {
		if _, err := eng2.ReopenPinnedGeneratedView(owner, model.ViewPinReopenRequest{WorkspaceID: "ws-alpha", PinID: pid}); err == nil {
			t.Fatalf("expected ReopenPinnedGeneratedView to fail closed for broken pin %s", pid)
		}
	}

	// All 3 broken entries can be cleanly removed; unpinning pDef preserves rule & emits clear notice!
	unpinDef, err := eng2.UnpinGeneratedView(owner, model.ViewUnpinRequest{WorkspaceID: "ws-alpha", PinID: pDef.PinID})
	if err != nil || !unpinDef.Removed || !unpinDef.HistoryPreserved || !unpinDef.RulesPreserved {
		t.Fatalf("unpin pDef failed: %+v err=%v", unpinDef, err)
	}
	if !strings.Contains(unpinDef.LinkedRulesNotice, "独立运行") || len(unpinDef.LinkedRuleIDs) != 1 {
		t.Fatalf("expected clear independent rule notice on unpin, got %+v", unpinDef)
	}
	if _, err := eng2.UnpinGeneratedView(owner, model.ViewUnpinRequest{WorkspaceID: "ws-alpha", PinID: pHist.PinID}); err != nil {
		t.Fatalf("unpin pHist failed: %v", err)
	}
	if _, err := eng2.UnpinGeneratedView(owner, model.ViewUnpinRequest{WorkspaceID: "ws-alpha", PinID: pCorrupt.PinID}); err != nil {
		t.Fatalf("unpin pCorrupt failed: %v", err)
	}

	// Verify reflex rule is still enabled and untouched!
	gotRule, ok, err := eng2.store.GetReflexRule(rule.ID)
	if err != nil || !ok || gotRule.Status != model.ReflexRuleEnabled {
		t.Fatalf("unpinning damaged independent reflex rule: ok=%v rule=%+v err=%v", ok, gotRule, err)
	}
	afterReports, err := eng2.InspectPinnedGeneratedViews(owner, "ws-alpha", "")
	if err != nil || len(afterReports) != 0 {
		t.Fatalf("expected 0 pins after removing all broken entries, got %d err=%v", len(afterReports), err)
	}
}
