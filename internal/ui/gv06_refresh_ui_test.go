package ui

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/model"
)

type stubGV06RefreshBridge struct {
	mu      sync.Mutex
	calls   atomic.Int32
	handler func(ctx context.Context, caller model.CallerIdentity, req model.GeneratedViewRefreshRequest) (model.GeneratedViewRefreshResponse, error)
}

func (b *stubGV06RefreshBridge) RefreshGeneratedViewBridge(
	ctx context.Context,
	caller model.CallerIdentity,
	req model.GeneratedViewRefreshRequest,
) (model.GeneratedViewRefreshResponse, error) {
	b.calls.Add(1)
	b.mu.Lock()
	h := b.handler
	b.mu.Unlock()
	if h != nil {
		return h(ctx, caller, req)
	}
	return model.GeneratedViewRefreshResponse{Status: model.RefreshStatusFailed}, errors.New("unconfigured stub")
}

func makeGV06TaskCardSource() string {
	return `title = "最近七天失败任务"
root = Stack([tasks])
tasks = Table(
  [Col("id", "任务ID"), Col("title", "标题"), Col("failure_reason", "失败原因")],
  [["task-1", "单元测试 A", "测试失败"], ["task-2", "单元测试 B", "测试失败"], ["task-3", "部署脚本", "未知"]],
  {sortable: true}
)`
}

func makeGV06TestSnapshot(snapID, defID string, obs time.Time, rows []map[string]model.ProjectedValue, objects []model.GeneratedViewObjectRef) model.GeneratedViewResultSnapshot {
	return model.GeneratedViewResultSnapshot{
		SnapshotID:                snapID,
		DefinitionID:              defID,
		CompatiblePresentationRev: 1,
		SourceKey: model.GeneratedViewSourceKey{
			WorkspaceID: "ws-alpha",
			SegmentID:   "seg-1",
			MessageID:   "seg-1#001",
			BlockID:     "dv-0",
		},
		TrustLevel:        model.ViewTrustHostVerified,
		Status:            model.SnapshotStatusVerified,
		SourceExecutionID: "run-0001",
		Binding: &model.SnapshotBindingSpec{
			ActionName:        model.ActionTaskList,
			SourceExecutionID: "run-0001",
			ResultStepID:      "summarize_tasks",
			AllowedFields:     []string{"id", "title", "failure_reason"},
			Refreshable:       true,
		},
		Objects:        objects,
		ObservedAt:     obs,
		Coverage:       model.SnapshotCoverage{Status: model.CoverageComplete, WorkspaceID: "ws-alpha", WindowLabel: "最近 7 天", ScannedRecords: len(rows), MatchedRecords: len(rows), TotalKnown: len(rows)},
		ApprovedFields: []string{"id", "title", "failure_reason"},
		ProjectedRows:  rows,
		CreatedAt:      obs,
	}
}

func TestGV06UIRefreshPreservesLocalFilterSortPresRevAndSyncsSideApp(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	st := NewState(nil)
	st.deepView.nowFn = func() time.Time { return t0 }

	sidebar := NewSidebarManager(NewFakeWebViewBackend())
	sideHost := NewDeepViewSideAppHost(st, sidebar)
	bridge := &stubGV06RefreshBridge{}
	ctrl := NewDeepViewRefreshController(st, sideHost, bridge, model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "ui"}, "client-ui-1")

	if ctrl.BackgroundPollingEnabled() {
		t.Fatalf("background polling must always be disabled")
	}

	scope := DeepViewCardScope{
		WorkspaceID: "ws-alpha",
		SegmentID:   "seg-1",
		MessageID:   "seg-1#001",
		BlockID:     "dv-0",
		BlockIndex:  0,
	}
	cardKey := scope.CanonicalCardKey()
	st.mu.Lock()
	card := st.deepView.cardStateWithScope(cardKey, makeGV06TaskCardSource(), scope)
	card.presentationRev = 2
	initProj := ComputeDeepViewProjection(card, false, 14, "")
	if len(initProj.TableOrder) == 0 {
		st.mu.Unlock()
		t.Fatalf("expected at least one table in DeepUI card projection")
	}
	tableKey := initProj.TableOrder[0]
	// Apply local filter ("测试失败") and sort order before refresh.
	card.tableFilterCol[tableKey] = "failure_reason"
	card.tableFilterVal[tableKey] = "测试失败"
	card.sortCol[tableKey] = 0
	card.sortAsc[tableKey] = true
	st.mu.Unlock()

	// Static card (before binding a verified snapshot) MUST NOT be refreshable!
	if ctrl.CanRefresh(cardKey) {
		t.Fatalf("static card must not be refreshable")
	}
	if _, err := ctrl.RefreshCard(context.Background(), cardKey, RefreshCardOptions{}); !errors.Is(err, ErrDeepViewNotRefreshable) {
		t.Fatalf("expected ErrDeepViewNotRefreshable on static card, got %v", err)
	}
	if bridge.calls.Load() != 0 {
		t.Fatalf("static card refresh must make 0 bridge calls, got %d", bridge.calls.Load())
	}

	// Attach initial verified snapshot (3 rows: 2 test-failed + 1 unknown).
	initRows := []map[string]model.ProjectedValue{
		{"id": model.ProjectedString("task-1"), "title": model.ProjectedString("单元测试 A"), "failure_reason": model.ProjectedString("测试失败")},
		{"id": model.ProjectedString("task-2"), "title": model.ProjectedString("单元测试 B"), "failure_reason": model.ProjectedString("测试失败")},
		{"id": model.ProjectedString("task-3"), "title": model.ProjectedString("部署脚本"), "failure_reason": model.ProjectedNull()},
	}
	initSnap := makeGV06TestSnapshot("gvsnap-1", "gvdef-1", t0, initRows, []model.GeneratedViewObjectRef{
		{ObjectKind: "task", ObjectID: "task-1", WorkspaceID: "ws-alpha", ObjectVersion: 1},
		{ObjectKind: "task", ObjectID: "task-2", WorkspaceID: "ws-alpha", ObjectVersion: 1},
		{ObjectKind: "task", ObjectID: "task-3", WorkspaceID: "ws-alpha", ObjectVersion: 1},
	})
	if !ctrl.AttachVerifiedSnapshot(cardKey, "gvdef-1", initSnap, false) {
		t.Fatalf("failed to attach verified snapshot")
	}
	if !ctrl.CanRefresh(cardKey) {
		t.Fatalf("verified bound card should be refreshable")
	}

	// Expand into side WebView and prove untrusted WebView message cannot trigger refresh!
	sideSnap, err := sideHost.ExpandCard(cardKey, false)
	if err != nil {
		t.Fatalf("ExpandCard failed: %v", err)
	}
	binding, ok := sidebar.BindingForViewID(sideSnap.ViewID)
	if !ok {
		t.Fatalf("expected side view binding")
	}
	forgedRefreshMsg, _ := json.Marshal(map[string]any{
		"kind":          "refresh",
		"view_id":       binding.ViewID,
		"generation":    binding.NavEpoch,
		"origin":        binding.Origin,
		"channel_token": binding.ChannelToken,
	})
	if _, msgErr := sideHost.HandleMessage(context.Background(), string(forgedRefreshMsg)); !errors.Is(msgErr, ErrDeepViewActionForbidden) {
		t.Fatalf("expected ErrDeepViewActionForbidden for untrusted WebView refresh message, got %v", msgErr)
	}
	if bridge.calls.Load() != 0 {
		t.Fatalf("untrusted WebView refresh must make 0 bridge calls")
	}

	// Configure bridge to return a fresh snapshot with a 3rd test-failed task (4 total, 3 matching filter "测试失败").
	t1 := t0.Add(5 * time.Minute)
	nextRows := append(initRows, map[string]model.ProjectedValue{
		"id":             model.ProjectedString("task-6"),
		"title":          model.ProjectedString("集成测试 C"),
		"failure_reason": model.ProjectedString("测试失败"),
	})
	nextSnap := makeGV06TestSnapshot("gvsnap-2", "gvdef-1", t1, nextRows, []model.GeneratedViewObjectRef{
		{ObjectKind: "task", ObjectID: "task-1", WorkspaceID: "ws-alpha", ObjectVersion: 1},
		{ObjectKind: "task", ObjectID: "task-2", WorkspaceID: "ws-alpha", ObjectVersion: 1},
		{ObjectKind: "task", ObjectID: "task-3", WorkspaceID: "ws-alpha", ObjectVersion: 1},
		{ObjectKind: "task", ObjectID: "task-6", WorkspaceID: "ws-alpha", ObjectVersion: 2},
	})
	bridge.handler = func(_ context.Context, _ model.CallerIdentity, req model.GeneratedViewRefreshRequest) (model.GeneratedViewRefreshResponse, error) {
		if req.ExpectedPresentationRev != 2 {
			t.Errorf("expected presentation rev 2, got %d", req.ExpectedPresentationRev)
		}
		return model.GeneratedViewRefreshResponse{
			Status:                   model.RefreshStatusVerified,
			DefinitionID:             "gvdef-1",
			RequestID:                req.RequestID,
			RefreshGeneration:        req.RefreshGeneration,
			RunID:                    "run-0002",
			Snapshot:                 &nextSnap,
			Coverage:                 nextSnap.Coverage,
			Diff:                     model.ComputeSnapshotDiff(&initSnap, &nextSnap),
			ObservedAt:               t1,
			LastConfirmedAt:          t1,
			ModelTurns:               0,
			PersistentRulesCreated:   0,
			BackgroundPollingEnabled: false,
		}, nil
	}

	resp, err := ctrl.RefreshCard(context.Background(), cardKey, RefreshCardOptions{RequestID: "click-1"})
	if err != nil {
		t.Fatalf("RefreshCard failed: %v", err)
	}
	if resp.Status != model.RefreshStatusVerified || resp.Snapshot.SnapshotID != "gvsnap-2" {
		t.Fatalf("unexpected refresh response: %+v", resp)
	}

	// Verify local presentation rev, filter, and sort were strictly preserved,
	// while the projected table now has 4 total rows and 3 visible under filter "测试失败"!
	st.mu.Lock()
	proj := ComputeDeepViewProjection(card, false, 14, "")
	presRevAfter := card.presentationRev
	filterAfter := card.tableFilterVal[tableKey]
	sortColAfter := card.sortCol[tableKey]
	st.mu.Unlock()

	if presRevAfter != 2 {
		t.Fatalf("presentation revision drifted across refresh: got %d, want 2", presRevAfter)
	}
	if filterAfter != "测试失败" || sortColAfter != 0 {
		t.Fatalf("local filter/sort lost across refresh: filter=%q sort=%d", filterAfter, sortColAfter)
	}
	if proj.SnapshotID != "gvsnap-2" {
		t.Fatalf("expected projection SnapshotID gvsnap-2, got %q", proj.SnapshotID)
	}
	tbl := proj.Tables[tableKey]
	if tbl.TotalRows != 4 || len(tbl.VisibleRows) != 3 {
		t.Fatalf("expected 4 total rows and 3 filtered visible rows, got total=%d visible=%d", tbl.TotalRows, len(tbl.VisibleRows))
	}
}

func TestGV06UIDeduplicationOutOfOrderPartialAndRevocationHidesCache(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	st := NewState(nil)
	st.deepView.nowFn = func() time.Time { return t0 }
	sidebar := NewSidebarManager(NewFakeWebViewBackend())
	sideHost := NewDeepViewSideAppHost(st, sidebar)
	bridge := &stubGV06RefreshBridge{}
	ctrl := NewDeepViewRefreshController(st, sideHost, bridge, model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "ui"}, "client-ui-2")

	scope := DeepViewCardScope{WorkspaceID: "ws-alpha", SegmentID: "seg-1", MessageID: "seg-1#002", BlockID: "dv-0"}
	cardKey := scope.CanonicalCardKey()
	st.mu.Lock()
	card := st.deepView.cardStateWithScope(cardKey, makeGV06TaskCardSource(), scope)
	st.mu.Unlock()

	initRows := []map[string]model.ProjectedValue{
		{"id": model.ProjectedString("task-1"), "title": model.ProjectedString("任务 1"), "failure_reason": model.ProjectedString("测试失败")},
	}
	initSnap := makeGV06TestSnapshot("gvsnap-1", "gvdef-2", t0, initRows, []model.GeneratedViewObjectRef{
		{ObjectKind: "task", ObjectID: "task-1", WorkspaceID: "ws-alpha", ObjectVersion: 1},
	})
	ctrl.AttachVerifiedSnapshot(cardKey, "gvdef-2", initSnap, false)

	// 1. Concurrent duplicate clicks sharing RequestID coalesce to 1 bridge call!
	gate := make(chan struct{})
	snap2 := makeGV06TestSnapshot("gvsnap-2", "gvdef-2", t0.Add(time.Minute), initRows, initSnap.Objects)
	bridge.handler = func(_ context.Context, _ model.CallerIdentity, req model.GeneratedViewRefreshRequest) (model.GeneratedViewRefreshResponse, error) {
		<-gate
		return model.GeneratedViewRefreshResponse{
			Status:          model.RefreshStatusVerified,
			DefinitionID:    "gvdef-2",
			RequestID:       req.RequestID,
			Snapshot:        &snap2,
			Coverage:        snap2.Coverage,
			ObservedAt:      snap2.ObservedAt,
			LastConfirmedAt: snap2.ObservedAt,
		}, nil
	}

	var wg sync.WaitGroup
	var rep1, rep2 model.GeneratedViewRefreshResponse
	wg.Add(2)
	go func() {
		defer wg.Done()
		rep1, _ = ctrl.RefreshCard(context.Background(), cardKey, RefreshCardOptions{RequestID: "dup-click"})
	}()
	// Give goroutine 1 a brief moment to enter inFlight.
	for bridge.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	go func() {
		defer wg.Done()
		rep2, _ = ctrl.RefreshCard(context.Background(), cardKey, RefreshCardOptions{RequestID: "dup-click"})
	}()
	time.Sleep(15 * time.Millisecond)
	close(gate)
	wg.Wait()

	if bridge.calls.Load() != 1 {
		t.Fatalf("expected exactly 1 bridge call for duplicate RequestID, got %d", bridge.calls.Load())
	}
	if !rep1.Deduplicated && !rep2.Deduplicated {
		t.Fatalf("expected one follower click to be marked Deduplicated")
	}

	// 2. Partial page failure preserves last confirmed snapshot gvsnap-2 without clobbering rows!
	partialCov := model.SnapshotCoverage{
		Status:       model.CoveragePartial,
		WorkspaceID:  "ws-alpha",
		MissingPages: []int{2},
		Gaps:         []string{"missing_page:2"},
	}
	bridge.handler = func(_ context.Context, _ model.CallerIdentity, req model.GeneratedViewRefreshRequest) (model.GeneratedViewRefreshResponse, error) {
		return model.GeneratedViewRefreshResponse{
			Status:              model.RefreshStatusPartial,
			DefinitionID:        "gvdef-2",
			RequestID:           req.RequestID,
			PreservedSnapshotID: "gvsnap-2",
			Coverage:            partialCov,
			LastConfirmedAt:     snap2.ObservedAt,
			FailureCode:         "partial_coverage",
			FailureReason:       "missing page 2",
		}, nil
	}
	partResp, partErr := ctrl.RefreshCard(context.Background(), cardKey, RefreshCardOptions{RequestID: "partial-1"})
	if partErr != nil || partResp.Status != model.RefreshStatusPartial {
		t.Fatalf("expected partial status, got resp=%+v err=%v", partResp, partErr)
	}
	rs, _ := ctrl.RefreshState(cardKey)
	if rs.Status != model.RefreshStatusPartial || rs.LastConfirmedSnapshotID != "gvsnap-2" || len(rs.Coverage.MissingPages) != 1 {
		t.Fatalf("unexpected partial refresh state: %+v", rs)
	}
	st.mu.Lock()
	if card.snapshotID != "gvsnap-2" || len(card.resultSnapshot.ProjectedRows) != 1 {
		st.mu.Unlock()
		t.Fatalf("partial refresh clobbered last confirmed snapshot")
	}
	st.mu.Unlock()

	// 3. Out-of-order response with lower ForceGeneration is discarded without clobbering!
	staleSnap := makeGV06TestSnapshot("gvsnap-old", "gvdef-2", t0.Add(-time.Hour), nil, nil)
	bridge.handler = func(_ context.Context, _ model.CallerIdentity, req model.GeneratedViewRefreshRequest) (model.GeneratedViewRefreshResponse, error) {
		return model.GeneratedViewRefreshResponse{
			Status:       model.RefreshStatusVerified,
			DefinitionID: "gvdef-2",
			RequestID:    req.RequestID,
			Snapshot:     &staleSnap,
		}, nil
	}
	// Set LastGeneration higher, then send an older ForceGeneration=1.
	st.mu.Lock()
	card.refreshState.LastGeneration = 5
	st.mu.Unlock()
	_, _ = ctrl.RefreshCard(context.Background(), cardKey, RefreshCardOptions{RequestID: "late-1", ForceGeneration: 1})
	st.mu.Lock()
	if card.snapshotID != "gvsnap-2" {
		st.mu.Unlock()
		t.Fatalf("stale older generation overwrote gvsnap-2 with %q", card.snapshotID)
	}
	st.mu.Unlock()

	// 4. Revocation hides cached rows & disables CanRefresh!
	bridge.handler = func(_ context.Context, _ model.CallerIdentity, req model.GeneratedViewRefreshRequest) (model.GeneratedViewRefreshResponse, error) {
		return model.GeneratedViewRefreshResponse{
			Status:         model.RefreshStatusRevoked,
			DefinitionID:   "gvdef-2",
			RequestID:      req.RequestID,
			HideCachedData: true,
			FailureCode:    "access_revoked",
			FailureReason:  "grant revoked",
		}, ErrDeepViewRefreshAccessDenied
	}
	_, revErr := ctrl.RefreshCard(context.Background(), cardKey, RefreshCardOptions{RequestID: "revoked-1"})
	if !errors.Is(revErr, ErrDeepViewRefreshAccessDenied) {
		t.Fatalf("expected ErrDeepViewRefreshAccessDenied, got %v", revErr)
	}
	rsAfter, _ := ctrl.RefreshState(cardKey)
	if !rsAfter.CacheHidden || rsAfter.Status != model.RefreshStatusRevoked {
		t.Fatalf("expected CacheHidden=true and revoked status, got %+v", rsAfter)
	}
	if ctrl.CanRefresh(cardKey) {
		t.Fatalf("revoked card must report CanRefresh=false")
	}
	st.mu.Lock()
	projRevoked := ComputeDeepViewProjection(card, false, 14, "")
	st.mu.Unlock()
	if len(projRevoked.TableOrder) == 0 {
		t.Fatalf("expected table descriptor preserved with hidden rows")
	}
	if len(projRevoked.Tables[projRevoked.TableOrder[0]].VisibleRows) != 0 {
		t.Fatalf("expected revoked card table rows to be hidden (0 rows), got %d", len(projRevoked.Tables[projRevoked.TableOrder[0]].VisibleRows))
	}
}

func TestGV06UI_MultiTableCardDoesNotClobberSiblingStaticSummaryTable(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	st := NewState(nil)
	st.deepView.nowFn = func() time.Time { return t0 }
	sidebar := NewSidebarManager(NewFakeWebViewBackend())
	sideHost := NewDeepViewSideAppHost(st, sidebar)
	bridge := &stubGV06RefreshBridge{}
	ctrl := NewDeepViewRefreshController(st, sideHost, bridge, model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "ui"}, "client-multi")

	// Card with BOTH a bound task table (all columns in ApprovedFields) AND a sibling
	// static summary table that shares the column key `id` plus static columns `note`.
	multiSrc := `title = "任务汇总与说明"
root = Stack([summary, tasks])
summary = Table(
  [Col("id", "分类"), Col("note", "说明")],
  [["概览", "静态说明行 A"], ["规则", "静态说明行 B"]]
)
tasks = Table(
  [Col("id", "任务ID"), Col("title", "标题"), Col("failure_reason", "失败原因")],
  [["task-1", "旧任务", "测试失败"]],
  {sortable: true}
)`
	scope := DeepViewCardScope{WorkspaceID: "ws-alpha", SegmentID: "seg-1", MessageID: "seg-1#099", BlockID: "dv-multi"}
	cardKey := scope.CanonicalCardKey()
	st.mu.Lock()
	card := st.deepView.cardStateWithScope(cardKey, multiSrc, scope)
	st.mu.Unlock()

	freshRows := []map[string]model.ProjectedValue{
		{"id": model.ProjectedString("task-1"), "title": model.ProjectedString("新任务 1"), "failure_reason": model.ProjectedString("测试失败")},
		{"id": model.ProjectedString("task-2"), "title": model.ProjectedString("新任务 2"), "failure_reason": model.ProjectedNull()},
	}
	snap := makeGV06TestSnapshot("gvsnap-multi-1", "gvdef-multi", t0, freshRows, []model.GeneratedViewObjectRef{
		{ObjectKind: "task", ObjectID: "task-1", WorkspaceID: "ws-alpha", ObjectVersion: 1},
		{ObjectKind: "task", ObjectID: "task-2", WorkspaceID: "ws-alpha", ObjectVersion: 1},
	})
	if !ctrl.AttachVerifiedSnapshot(cardKey, "gvdef-multi", snap, false) {
		t.Fatalf("AttachVerifiedSnapshot failed")
	}

	st.mu.Lock()
	proj := ComputeDeepViewProjection(card, false, 14, "")
	st.mu.Unlock()
	if len(proj.TableOrder) != 2 {
		t.Fatalf("expected 2 tables, got %d", len(proj.TableOrder))
	}
	summaryTbl := proj.Tables[proj.TableOrder[0]]
	tasksTbl := proj.Tables[proj.TableOrder[1]]

	// Sibling static summary table MUST remain 100% untouched!
	if summaryTbl.TotalRows != 2 || summaryTbl.VisibleRows[0].Cells[1].Display != "静态说明行 A" {
		t.Fatalf("sibling static summary table was clobbered! got %+v", summaryTbl)
	}
	// Bound task table MUST reflect the 2 verified projected rows!
	if tasksTbl.TotalRows != 2 || tasksTbl.VisibleRows[0].Cells[1].Display != "新任务 1" || !tasksTbl.VisibleRows[1].Cells[2].Unknown {
		t.Fatalf("bound task table was not updated cleanly! got %+v", tasksTbl)
	}
}
