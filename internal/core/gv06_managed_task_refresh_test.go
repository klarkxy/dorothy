package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/deepui"
	"dorothy/internal/model"
	"dorothy/internal/persona"
	"dorothy/internal/storage"
)

type gv06TaskSource struct {
	mu           sync.Mutex
	tasks        []model.ManagedTask
	missingPages map[int]string
	delay        time.Duration
	readCount    atomic.Int32
}

func (s *gv06TaskSource) ListTaskPage(ctx context.Context, q TaskPageQuery) (TaskPageResult, error) {
	s.readCount.Add(1)
	s.mu.Lock()
	delay := s.delay
	reason, missing := s.missingPages[q.Page]
	all := slices.Clone(s.tasks)
	s.mu.Unlock()

	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return TaskPageResult{}, ctx.Err()
		}
	}
	if ctx.Err() != nil {
		return TaskPageResult{}, ctx.Err()
	}
	if missing {
		return TaskPageResult{}, &MissingPageError{Page: q.Page, Reason: reason}
	}

	filtered := make([]model.ManagedTask, 0, len(all))
	for _, t := range all {
		if q.Workspace != "" && t.Workspace != q.Workspace {
			continue
		}
		if q.Status != "" && !strings.EqualFold(t.Status, q.Status) {
			continue
		}
		filtered = append(filtered, t)
	}
	page := q.Page
	if page <= 0 {
		page = 1
	}
	ps := q.PageSize
	if ps <= 0 {
		ps = 50
	}
	start := (page - 1) * ps
	if start >= len(filtered) {
		return TaskPageResult{Items: []model.ManagedTask{}, Page: page, PageSize: ps, Total: len(filtered), HasMore: false}, nil
	}
	end := min(start+ps, len(filtered))
	hasMore := end < len(filtered)
	nextCursor := ""
	if hasMore {
		nextCursor = fmt.Sprintf("page:%d", page+1)
	}
	return TaskPageResult{
		Items:      slices.Clone(filtered[start:end]),
		Page:       page,
		PageSize:   ps,
		NextCursor: nextCursor,
		Total:      len(filtered),
		HasMore:    hasMore,
	}, nil
}

func (s *gv06TaskSource) SetTasks(items []model.ManagedTask) {
	s.mu.Lock()
	s.tasks = slices.Clone(items)
	s.mu.Unlock()
}

func (s *gv06TaskSource) SetMissingPage(page int, reason string) {
	s.mu.Lock()
	if s.missingPages == nil {
		s.missingPages = make(map[int]string)
	}
	if reason == "" {
		delete(s.missingPages, page)
	} else {
		s.missingPages[page] = reason
	}
	s.mu.Unlock()
}

func makeGV06Layout(t *testing.T) (string, model.NormalizedViewLayout) {
	t.Helper()
	src := `title = "最近七天失败任务"
root = Stack([tasks])
tasks = Table(
  [Col("id", "任务ID"), Col("title", "标题"), Col("status", "状态"), Col("failure_reason", "失败原因"), Col("updated_at", "更新时间")],
  [["task-1", "单元测试 A", "failed", "测试失败", "2026-12-19T08:00:00Z"]],
  {sortable: true}
)`
	layout := deepui.Project(src, deepui.ProjectOptions{SchemaVersion: model.GeneratedViewSchemaVersion})
	if layout.Degraded {
		t.Fatalf("expected clean layout projection, degraded: %v", layout.DegradeReasons)
	}
	return src, layout
}

func runGV06TaskSummaryReflex(
	t *testing.T,
	eng *Engine,
	caller model.CallerIdentity,
	wsID string,
	statusFilter string,
	pageSize int,
) model.TemporaryReflexResult {
	t.Helper()
	params, _ := json.Marshal(model.TaskListRequest{Workspace: wsID, Status: statusFilter, PageSize: pageSize})
	expose := true
	hide := false
	res, execErr := eng.ExecuteTemporaryReflex(context.Background(), caller, model.TemporaryReflexRequest{
		Mode:        model.ReflexModePTC,
		ErrorPolicy: model.ReflexStopOnError,
		Workspace:   wsID,
		ReturnSteps: []string{"summarize_tasks"},
		Steps: []model.ReflexStep{
			{
				ID:           "fetch_tasks",
				Kind:         model.ReflexStepKindAction,
				Op:           model.ActionTaskList,
				Workspace:    wsID,
				Params:       params,
				ExposeResult: &hide,
				Paginate:     &model.ReflexPagination{PageSize: pageSize, MaxPages: 10},
			},
			{
				ID:           "summarize_tasks",
				Kind:         model.ReflexStepKindTransform,
				DependsOn:    []string{"fetch_tasks"},
				Workspace:    wsID,
				ExposeResult: &expose,
				Transform: &model.ReflexTransformSpec{
					From:         "fetch_tasks",
					GroupBy:      "failure_reason",
					UnknownLabel: "未知",
					SelectFields: []string{"id", "title", "workspace", "status", "failure_reason", "version", "active_attempt_id", "attempt_count", "updated_at", "created_at"},
					SummaryOnly:  false,
				},
			},
		},
	})
	if execErr != nil {
		t.Fatalf("ExecuteTemporaryReflex failed: %v", execErr)
	}
	if res.Persistent || res.Scheduled {
		t.Fatalf("temporary reflex must never be persistent or scheduled")
	}
	return res
}

func seedGV06ActiveMainSegment(t *testing.T, eng *Engine, wsID string) model.SegmentNode {
	t.Helper()
	node, _, err := eng.store.ResolveSegmentOrRef("main")
	if err != nil {
		t.Fatalf("ResolveSegmentOrRef(main): %v", err)
	}
	_ = wsID
	return node
}

// TestGV06_1_BoundManagedTaskSummaryFilterDedupZeroModelTurns verifies GV-06-1:
//   - Fake clock with 2 test-failed tasks, 1 unknown-reason failed task, 1 out-of-window
//     task (8 days old), and 1 other-workspace task -> summary = 3, unknown = 1 (never 0-filled),
//     filtered "测试失败" = 2.
//   - Task identity matches #18 (ObjectKind="task", ObjectID, ObjectVersion, AttemptID, AttemptNo).
//   - Repeated clicks with same RequestID (concurrent + sequential) execute underlying
//     ExecuteTemporaryReflex ONCE, 0 model turns, 0 persistent reflex rules, 0 background polling.
//   - Refreshing after new failure creates a NEW immutable SnapshotID, preserves older snapshot
//     and historical binding untouched, preserves presentation revision, and reports Diff.
func TestGV06_1_BoundManagedTaskSummaryFilterDedupZeroModelTurns(t *testing.T) {
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	var clkMu sync.Mutex
	curNow := now
	nowFn := func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return curNow
	}

	eng, acpFac := startGV04TestEngine(t, t.TempDir(), nowFn)
	mainSeg := seedGV06ActiveMainSegment(t, eng, "ws-alpha")

	// Seed the exact GV-06-1 dataset: 2 test-failed, 1 unknown reason, 1 out-of-window (8d), 1 other workspace.
	src := &gv06TaskSource{
		tasks: []model.ManagedTask{
			{
				ID: "task-1", Workspace: "ws-alpha", Title: "单元测试 A", Status: "failed",
				FailureReason: "测试失败", Version: 3, ActiveAttemptID: "att-11", AttemptCount: 2,
				CreatedAt: now.Add(-48 * time.Hour), UpdatedAt: now.Add(-24 * time.Hour),
			},
			{
				ID: "task-2", Workspace: "ws-alpha", Title: "单元测试 B", Status: "failed",
				FailureReason: "测试失败", Version: 2, ActiveAttemptID: "att-22", AttemptCount: 1,
				CreatedAt: now.Add(-72 * time.Hour), UpdatedAt: now.Add(-48 * time.Hour),
			},
			{
				ID: "task-3", Workspace: "ws-alpha", Title: "部署脚本", Status: "failed",
				FailureReason: "", // Unknown reason -> must remain ProjectedNull / "未知", never 0!
				Version:       1, ActiveAttemptID: "att-33", AttemptCount: 1,
				CreatedAt: now.Add(-36 * time.Hour), UpdatedAt: now.Add(-12 * time.Hour),
			},
			{
				ID: "task-4", Workspace: "ws-alpha", Title: "过期失败任务", Status: "failed",
				FailureReason: "测试失败", Version: 1,
				CreatedAt: now.Add(-10 * 24 * time.Hour), UpdatedAt: now.Add(-8 * 24 * time.Hour), // Outside 7-day window!
			},
			{
				ID: "task-5", Workspace: "ws-beta", Title: "其他工作区任务", Status: "failed",
				FailureReason: "测试失败", Version: 1,
				CreatedAt: now.Add(-24 * time.Hour), UpdatedAt: now.Add(-6 * time.Hour), // Other workspace!
			},
		},
	}
	eng.SetTaskListSource(src)

	// Issue a real main segment attempt grant (Dot's turn) to run the query and call view.bind.
	segGrant, err := eng.auth.IssueSegmentAttempt(mainSeg.SegmentID, "turn-gv06-1", model.DefaultSegmentScope(model.SegmentRoleMain, "ws-alpha", ""))
	if err != nil {
		t.Fatalf("IssueSegmentAttempt: %v", err)
	}
	dotCaller, authErr := eng.auth.AuthenticateBearer("Bearer " + segGrant.Token)
	if authErr != nil {
		t.Fatalf("AuthenticateBearer: %v", authErr)
	}

	// 1. Run real P2-11 temporary reflex query (task.list + transform).
	reflexRes := runGV06TaskSummaryReflex(t, eng, dotCaller, "ws-alpha", "failed", 50)

	// 2. Bind this turn's result via the action catalog (`view.bind`).
	bindParams, _ := json.Marshal(model.ViewBindActionRequest{
		SourceExecutionID: reflexRes.RunID,
		ResultStepID:      "summarize_tasks",
		AllowedFields:     []string{"id", "title", "status", "failure_reason", "updated_at"},
		WorkspaceID:       "ws-alpha",
		SegmentID:         mainSeg.SegmentID,
		TurnID:            "turn-gv06-1",
		BlockID:           "dv-0",
		WindowDays:        7,
		GroupBy:           "failure_reason",
	})
	bindActionResp, execErr := eng.ExecuteAction(context.Background(), dotCaller, model.ActionInvokeRequest{
		Action:    model.ActionViewBind,
		Workspace: "ws-alpha",
		Params:    bindParams,
	})
	if execErr != nil {
		t.Fatalf("ExecuteAction(view.bind) failed: %v", execErr)
	}
	bindResp, ok := bindActionResp.Data.(model.ViewBindActionResponse)
	if !ok || !bindResp.SingleUse || bindResp.TicketID == "" {
		t.Fatalf("unexpected view.bind response: %+v", bindActionResp.Data)
	}

	// 3. Host consumes single-use binding ticket once on finalization.
	rawSrc, layout := makeGV06Layout(t)
	sourceKey := model.GeneratedViewSourceKey{
		WorkspaceID: "ws-alpha",
		SegmentID:   mainSeg.SegmentID,
		MessageID:   mainSeg.SegmentID + "#001",
		BlockID:     "dv-0",
	}
	ownerCaller := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "ui"}
	created, err := eng.BindFinalizedGeneratedView(context.Background(), ownerCaller, FinalizeBoundGeneratedViewRequest{
		SourceKey: sourceKey,
		TurnID:    "turn-gv06-1",
		TicketID:  bindResp.TicketID,
		RawSource: rawSrc,
		Layout:    layout,
		CreatedBy: "host",
	})
	if err != nil {
		t.Fatalf("BindFinalizedGeneratedView failed: %v", err)
	}

	// Verify GV-06-1 counts: summary = 3, unknown = 1 (ProjectedNull, never 0), filtered "测试失败" = 2!
	snap1 := created.Snapshot
	if !snap1.IsVerified() || !snap1.IsRefreshable() {
		t.Fatalf("expected host_verified refreshable snapshot, got trust=%s status=%s", snap1.TrustLevel, snap1.Status)
	}
	if len(snap1.ProjectedRows) != 3 || snap1.Coverage.MatchedRecords != 3 || snap1.Coverage.UnknownCount != 1 {
		t.Fatalf("expected 3 matched rows and 1 unknown, got rows=%d matched=%d unknown=%d",
			len(snap1.ProjectedRows), snap1.Coverage.MatchedRecords, snap1.Coverage.UnknownCount)
	}
	// Verify unknown value is explicitly ProjectedValNull (never 0).
	foundTask3 := false
	for _, row := range snap1.ProjectedRows {
		if row["id"].Str == "task-3" {
			foundTask3 = true
			if row["failure_reason"].Kind != model.ProjectedValNull {
				t.Fatalf("task-3 unknown failure_reason must be ProjectedValNull, got %+v", row["failure_reason"])
			}
		}
	}
	if !foundTask3 {
		t.Fatalf("expected task-3 in projected rows")
	}
	// Verify task identity matches #18 Kanban contract.
	if len(snap1.Objects) != 3 || snap1.Objects[0].ObjectKind != "task" || snap1.Objects[0].ObjectID != "task-1" ||
		snap1.Objects[0].ObjectVersion != 3 || snap1.Objects[0].AttemptID != "att-11" || snap1.Objects[0].AttemptNo != 2 {
		t.Fatalf("unexpected task object identity: %+v", snap1.Objects)
	}
	// Local filtering: "测试失败" -> 2, "未知" -> 1.
	filteredTestFail := model.FilterProjectedRows(snap1.ProjectedRows, "failure_reason", "测试失败")
	if len(filteredTestFail) != 2 {
		t.Fatalf("expected 2 rows after filtering 测试失败, got %d", len(filteredTestFail))
	}
	filteredUnknown := model.FilterProjectedRows(snap1.ProjectedRows, "failure_reason", "未知")
	if len(filteredUnknown) != 1 || filteredUnknown[0]["id"].Str != "task-3" {
		t.Fatalf("expected 1 unknown row (task-3), got %+v", filteredUnknown)
	}

	// 4. Repeated click with same RequestID (concurrent + sequential) executes ONCE!
	src.readCount.Store(0)
	src.mu.Lock()
	src.delay = 30 * time.Millisecond
	src.mu.Unlock()

	var wg sync.WaitGroup
	var r1, r2 model.GeneratedViewRefreshResponse
	var e1, e2 *ActionExecError
	wg.Add(2)
	go func() {
		defer wg.Done()
		r1, e1 = eng.RefreshGeneratedView(context.Background(), ownerCaller, model.GeneratedViewRefreshRequest{
			DefinitionID:      created.Definition.DefinitionID,
			ViewerSegmentID:   mainSeg.SegmentID,
			RequestID:         "refresh-click-same-1",
			RefreshGeneration: 1,
		})
	}()
	go func() {
		defer wg.Done()
		time.Sleep(5 * time.Millisecond)
		r2, e2 = eng.RefreshGeneratedView(context.Background(), ownerCaller, model.GeneratedViewRefreshRequest{
			DefinitionID:      created.Definition.DefinitionID,
			ViewerSegmentID:   mainSeg.SegmentID,
			RequestID:         "refresh-click-same-1",
			RefreshGeneration: 1,
		})
	}()
	wg.Wait()
	if e1 != nil || e2 != nil {
		t.Fatalf("concurrent refresh errors: e1=%v e2=%v", e1, e2)
	}
	// Third sequential click with same RequestID must ALSO deduplicate without reading!
	r3, e3 := eng.RefreshGeneratedView(context.Background(), ownerCaller, model.GeneratedViewRefreshRequest{
		DefinitionID:      created.Definition.DefinitionID,
		ViewerSegmentID:   mainSeg.SegmentID,
		RequestID:         "refresh-click-same-1",
		RefreshGeneration: 1,
	})
	if e3 != nil || !r3.Deduplicated {
		t.Fatalf("expected 3rd click to deduplicate, resp=%+v err=%v", r3, e3)
	}
	if src.readCount.Load() != 1 {
		t.Fatalf("expected exactly 1 underlying task.list execution for 3 clicks with same RequestID, got %d", src.readCount.Load())
	}
	if r1.ModelTurns != 0 || r2.ModelTurns != 0 || r3.ModelTurns != 0 || len(acpFac.clients) != 0 {
		t.Fatalf("expected 0 model turns and 0 ACP clients, got clients=%d", len(acpFac.clients))
	}
	if r1.PersistentRulesCreated != 0 || r1.BackgroundPollingEnabled {
		t.Fatalf("temporary refresh must create 0 persistent rules and never poll")
	}

	// Verify ZERO persistent reflex rules and ZERO scheduled reminders were created!
	rules, err := eng.store.ListReflexRules(true)
	if err != nil || len(rules) != 0 {
		t.Fatalf("expected 0 persistent reflex rules, got %d (err=%v)", len(rules), err)
	}
	rems, err := eng.store.ListReminders(true)
	if err != nil || len(rems) != 0 {
		t.Fatalf("expected 0 reminders, got %d (err=%v)", len(rems), err)
	}

	// 5. Add a new failed task, advance fake clock, and refresh with new RequestID.
	// Must produce a NEW immutable SnapshotID, preserve older snapshots & historical
	// binding untouched, preserve presentation revision, and report Diff!
	src.mu.Lock()
	src.delay = 0
	src.tasks = append(src.tasks, model.ManagedTask{
		ID: "task-6", Workspace: "ws-alpha", Title: "集成测试 C", Status: "failed",
		FailureReason: "测试失败", Version: 1,
		CreatedAt: now.Add(5 * time.Minute), UpdatedAt: now.Add(5 * time.Minute),
	})
	src.mu.Unlock()
	clkMu.Lock()
	curNow = now.Add(10 * time.Minute)
	clkMu.Unlock()

	rNew, eNew := eng.RefreshGeneratedView(context.Background(), ownerCaller, model.GeneratedViewRefreshRequest{
		DefinitionID:            created.Definition.DefinitionID,
		ViewerSegmentID:         mainSeg.SegmentID,
		ExpectedPresentationRev: 1,
		RequestID:               "refresh-click-2",
		RefreshGeneration:       2,
	})
	if eNew != nil || rNew.Status != model.RefreshStatusVerified || rNew.Snapshot == nil {
		t.Fatalf("expected verified refresh after new task, resp=%+v err=%v", rNew, eNew)
	}
	if rNew.Snapshot.SnapshotID == snap1.SnapshotID {
		t.Fatalf("refresh must mint a NEW immutable SnapshotID")
	}
	if len(rNew.Snapshot.ProjectedRows) != 4 {
		t.Fatalf("expected 4 matched rows after adding task-6, got %d", len(rNew.Snapshot.ProjectedRows))
	}
	if rNew.Diff == nil || !slices.Equal(rNew.Diff.AddedIDs, []string{"task-6"}) {
		t.Fatalf("expected Diff.AddedIDs=[task-6], got %+v", rNew.Diff)
	}
	// Historical message binding MUST stay pinned to original snap1 untouched!
	histView, hErr := eng.store.ResolveHistoricalGeneratedView(sourceKey)
	if hErr != nil || histView.Snapshot.SnapshotID != snap1.SnapshotID || len(histView.Snapshot.ProjectedRows) != 3 {
		t.Fatalf("historical snapshot was mutated! got snap=%s rows=%d err=%v", histView.Snapshot.SnapshotID, len(histView.Snapshot.ProjectedRows), hErr)
	}
	// Active pointer moved to rNew.Snapshot.SnapshotID while presentation revision stayed 1!
	actView, aErr := eng.store.ResolveActiveGeneratedView(created.Definition.DefinitionID)
	if aErr != nil || actView.Snapshot.SnapshotID != rNew.Snapshot.SnapshotID || actView.Presentation.Revision != 1 {
		t.Fatalf("unexpected active view after refresh: snap=%s presRev=%d err=%v", actView.Snapshot.SnapshotID, actView.Presentation.Revision, aErr)
	}
	if len(acpFac.clients) != 0 {
		t.Fatalf("entire GV-06-1 flow must use 0 model turns, got %d ACP clients", len(acpFac.clients))
	}
}

// TestGV06_2_OutOfOrderStaleAttemptPartialPageRevocationForgedSource verifies GV-06-2:
//   - Out-of-order ("后发先至") late refresh never overwrites newer published snapshot.
//   - Old attempt epoch receipt never overwrites newer epoch.
//   - Half-page / missing-page read reports explicit partial status & missing_pages
//     (NEVER complete/verified) and preserves last confirmed valid snapshot.
//   - Timeout / failure preserves last confirmed valid snapshot untouched.
//   - Revocation hides cached data (HideCachedData=true) and blocks replays.
//   - Out-of-scope workspace / unreachable segment fails closed.
//   - Forged source, duplicate binding, single-use replay, expired binding, mutating
//     action binding, cross-segment binding, and tool-output fence all fail closed
//     to static cards (never refreshable).
//   - Static cards and historical replays cannot trigger refresh queries (0 reads).
func TestGV06_2_OutOfOrderStaleAttemptPartialPageRevocationForgedSource(t *testing.T) {
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	var clkMu sync.Mutex
	curNow := now
	nowFn := func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return curNow
	}

	eng, acpFac := startGV04TestEngine(t, t.TempDir(), nowFn)
	mainSeg := seedGV06ActiveMainSegment(t, eng, "ws-alpha")

	// Seed 4 tasks so page_size=2 spans 2 pages (for half-page / missing-page fault injection!).
	src := &gv06TaskSource{
		tasks: []model.ManagedTask{
			{ID: "task-1", Workspace: "ws-alpha", Title: "T1", Status: "failed", FailureReason: "测试失败", Version: 1, UpdatedAt: now.Add(-time.Hour)},
			{ID: "task-2", Workspace: "ws-alpha", Title: "T2", Status: "failed", FailureReason: "测试失败", Version: 1, UpdatedAt: now.Add(-2 * time.Hour)},
			{ID: "task-3", Workspace: "ws-alpha", Title: "T3", Status: "failed", FailureReason: "", Version: 1, UpdatedAt: now.Add(-3 * time.Hour)},
			{ID: "task-4", Workspace: "ws-alpha", Title: "T4", Status: "failed", FailureReason: "构建失败", Version: 1, UpdatedAt: now.Add(-4 * time.Hour)},
		},
	}
	eng.SetTaskListSource(src)

	segGrant, err := eng.auth.IssueSegmentAttempt(mainSeg.SegmentID, "turn-gv06-2", model.DefaultSegmentScope(model.SegmentRoleMain, "ws-alpha", ""))
	if err != nil {
		t.Fatalf("IssueSegmentAttempt: %v", err)
	}
	dotCaller, _ := eng.auth.AuthenticateBearer("Bearer " + segGrant.Token)
	ownerCaller := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "ui"}

	reflexRes := runGV06TaskSummaryReflex(t, eng, dotCaller, "ws-alpha", "failed", 2)
	bindRes, bErr := eng.RequestViewBinding(context.Background(), dotCaller, model.ViewBindActionRequest{
		SourceExecutionID: reflexRes.RunID,
		ResultStepID:      "summarize_tasks",
		AllowedFields:     []string{"id", "title", "status", "failure_reason", "updated_at"},
		WorkspaceID:       "ws-alpha",
		SegmentID:         mainSeg.SegmentID,
		TurnID:            "turn-gv06-2",
		BlockID:           "dv-main",
		WindowDays:        7,
		GroupBy:           "failure_reason",
	})
	if bErr != nil {
		t.Fatalf("RequestViewBinding: %v", bErr)
	}

	rawSrc, layout := makeGV06Layout(t)
	created, err := eng.BindFinalizedGeneratedView(context.Background(), ownerCaller, FinalizeBoundGeneratedViewRequest{
		SourceKey: model.GeneratedViewSourceKey{
			WorkspaceID: "ws-alpha", SegmentID: mainSeg.SegmentID, MessageID: mainSeg.SegmentID + "#010", BlockID: "dv-main",
		},
		TurnID:    "turn-gv06-2",
		TicketID:  bindRes.TicketID,
		RawSource: rawSrc,
		Layout:    layout,
	})
	if err != nil {
		t.Fatalf("BindFinalizedGeneratedView: %v", err)
	}
	defID := created.Definition.DefinitionID

	// --- A. Out-of-order ("后发先至"): gen 1 stalls until gen 2 publishes newer snapshot ---
	gen1Entered := make(chan struct{})
	gen1Release := make(chan struct{})
	eng.SetGV06PostExecHook(func(_ context.Context, _ string, req model.GeneratedViewRefreshRequest) {
		if req.RefreshGeneration == 1 {
			close(gen1Entered)
			<-gen1Release
		}
	})

	var gen1Resp model.GeneratedViewRefreshResponse
	var gen1Err *ActionExecError
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		gen1Resp, gen1Err = eng.RefreshGeneratedView(context.Background(), ownerCaller, model.GeneratedViewRefreshRequest{
			DefinitionID:      defID,
			ViewerSegmentID:   mainSeg.SegmentID,
			RequestID:         "ooo-gen-1",
			RefreshGeneration: 1,
		})
	}()
	<-gen1Entered

	// While gen 1 is stalled with 4 tasks, add task-5 and run gen 2 to completion!
	src.SetTasks(append(src.tasks, model.ManagedTask{
		ID: "task-5", Workspace: "ws-alpha", Title: "T5-newer", Status: "failed", FailureReason: "测试失败", Version: 2, UpdatedAt: now.Add(-10 * time.Minute),
	}))
	gen2Resp, gen2Err := eng.RefreshGeneratedView(context.Background(), ownerCaller, model.GeneratedViewRefreshRequest{
		DefinitionID:      defID,
		ViewerSegmentID:   mainSeg.SegmentID,
		RequestID:         "ooo-gen-2",
		RefreshGeneration: 2,
		AttemptEpoch:      2,
	})
	if gen2Err != nil || gen2Resp.Status != model.RefreshStatusVerified || len(gen2Resp.Snapshot.ProjectedRows) != 5 {
		t.Fatalf("expected gen 2 to publish 5 rows, got resp=%+v err=%v", gen2Resp, gen2Err)
	}

	// Now unblock late gen 1 -> MUST be discarded and NEVER overwrite gen 2!
	close(gen1Release)
	wg.Wait()
	eng.SetGV06PostExecHook(nil)
	if gen1Err != nil || gen1Resp.Status != model.RefreshStatusStaleDiscarded || !gen1Resp.DiscardedStale {
		t.Fatalf("expected late gen 1 to be stale_discarded, got resp=%+v err=%v", gen1Resp, gen1Err)
	}
	actAfterOOO, _ := eng.store.ResolveActiveGeneratedView(defID)
	if actAfterOOO.Snapshot.SnapshotID != gen2Resp.Snapshot.SnapshotID || len(actAfterOOO.Snapshot.ProjectedRows) != 5 {
		t.Fatalf("late gen 1 overwrote gen 2! active=%s rows=%d", actAfterOOO.Snapshot.SnapshotID, len(actAfterOOO.Snapshot.ProjectedRows))
	}

	// --- B. Old attempt receipt (AttemptEpoch 1 < published AttemptEpoch 2) discarded ---
	oldEpochResp, oldEpochErr := eng.RefreshGeneratedView(context.Background(), ownerCaller, model.GeneratedViewRefreshRequest{
		DefinitionID:      defID,
		ViewerSegmentID:   mainSeg.SegmentID,
		RequestID:         "old-epoch-req",
		RefreshGeneration: 3,
		AttemptEpoch:      1,
	})
	if oldEpochErr != nil || oldEpochResp.Status != model.RefreshStatusStaleDiscarded || !oldEpochResp.DiscardedStale {
		t.Fatalf("expected old attempt epoch to be stale_discarded, got resp=%+v err=%v", oldEpochResp, oldEpochErr)
	}

	// --- C. Half-page / missing page (page 2 fails with MissingPageError) ---
	src.SetMissingPage(2, "upstream page 2 dropped")
	partResp, partErr := eng.RefreshGeneratedView(context.Background(), ownerCaller, model.GeneratedViewRefreshRequest{
		DefinitionID:      defID,
		ViewerSegmentID:   mainSeg.SegmentID,
		RequestID:         "partial-page-req",
		RefreshGeneration: 4,
		AttemptEpoch:      2,
	})
	src.SetMissingPage(2, "")
	if partErr != nil {
		t.Fatalf("partial refresh unexpected hard error: %v", partErr)
	}
	if partResp.Status != model.RefreshStatusPartial {
		t.Fatalf("missing page MUST report status=partial (never verified/complete), got %s", partResp.Status)
	}
	if partResp.Snapshot == nil || partResp.Snapshot.Status != model.SnapshotStatusPartial || partResp.Coverage.Status != model.CoveragePartial {
		t.Fatalf("missing page snapshot/coverage must be partial, got snap=%+v cov=%+v", partResp.Snapshot, partResp.Coverage)
	}
	if !slices.Contains(partResp.Coverage.MissingPages, 2) {
		t.Fatalf("expected missing_pages to include 2, got %v", partResp.Coverage.MissingPages)
	}
	if partResp.PreservedSnapshotID != gen2Resp.Snapshot.SnapshotID {
		t.Fatalf("expected preserved last confirmed snapshot %s, got %s", gen2Resp.Snapshot.SnapshotID, partResp.PreservedSnapshotID)
	}
	// Active pointer MUST still point to last confirmed complete snapshot gen2Resp!
	actAfterPart, _ := eng.store.ResolveActiveGeneratedView(defID)
	if actAfterPart.Snapshot.SnapshotID != gen2Resp.Snapshot.SnapshotID {
		t.Fatalf("partial refresh clobbered active confirmed snapshot: got %s, want %s", actAfterPart.Snapshot.SnapshotID, gen2Resp.Snapshot.SnapshotID)
	}

	// --- D. Timeout preserves previous confirmed snapshot untouched ---
	src.mu.Lock()
	src.delay = 200 * time.Millisecond
	src.mu.Unlock()
	toCtx, toCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer toCancel()
	toResp, _ := eng.RefreshGeneratedView(toCtx, ownerCaller, model.GeneratedViewRefreshRequest{
		DefinitionID:      defID,
		ViewerSegmentID:   mainSeg.SegmentID,
		RequestID:         "timeout-req",
		RefreshGeneration: 5,
		AttemptEpoch:      2,
	})
	src.mu.Lock()
	src.delay = 0
	src.mu.Unlock()
	if toResp.Status != model.RefreshStatusTimeout || toResp.PreservedSnapshotID != gen2Resp.Snapshot.SnapshotID {
		t.Fatalf("expected timeout preserving %s, got resp=%+v", gen2Resp.Snapshot.SnapshotID, toResp)
	}

	// --- E. Scoped view grant + out-of-scope workspace + revocation hides cache ---
	wsBetaIdent, _, err := eng.IssueSystemViewGrant("view-beta", "ws-beta", []model.ActionName{model.ActionViewRefresh, model.ActionTaskList}, nil)
	if err != nil {
		t.Fatalf("IssueSystemViewGrant ws-beta: %v", err)
	}
	oosResp, oosErr := eng.RefreshGeneratedView(context.Background(), wsBetaIdent, model.GeneratedViewRefreshRequest{
		DefinitionID:    defID,
		ViewerSegmentID: mainSeg.SegmentID,
		RequestID:       "oos-req",
	})
	if oosErr == nil || oosResp.Status != model.RefreshStatusOutOfScope || !oosResp.HideCachedData {
		t.Fatalf("expected out_of_scope + HideCachedData for ws-beta caller, got resp=%+v err=%v", oosResp, oosErr)
	}

	wsAlphaIdent, wsAlphaTok, err := eng.IssueSystemViewGrant("view-alpha", "ws-alpha", []model.ActionName{model.ActionViewRefresh, model.ActionTaskList}, nil)
	if err != nil {
		t.Fatalf("IssueSystemViewGrant ws-alpha: %v", err)
	}
	// First verify wsAlphaIdent can refresh cleanly (caching dedup entry "rev-dedup-1").
	okViewResp, okViewErr := eng.RefreshGeneratedView(context.Background(), wsAlphaIdent, model.GeneratedViewRefreshRequest{
		DefinitionID:      defID,
		ViewerSegmentID:   mainSeg.SegmentID,
		RequestID:         "rev-dedup-1",
		RefreshGeneration: 6,
		AttemptEpoch:      2,
	})
	if okViewErr != nil || okViewResp.Status != model.RefreshStatusVerified {
		t.Fatalf("expected ws-alpha view grant refresh to succeed, got resp=%+v err=%v", okViewResp, okViewErr)
	}
	// Now revoke the scoped token -> even replaying "rev-dedup-1" MUST fail closed & hide cached data!
	eng.RevokeSystemViewGrant(wsAlphaTok)
	revResp, revErr := eng.RefreshGeneratedView(context.Background(), wsAlphaIdent, model.GeneratedViewRefreshRequest{
		DefinitionID:    defID,
		ViewerSegmentID: mainSeg.SegmentID,
		RequestID:       "rev-dedup-1",
	})
	if revErr == nil || revResp.Status != model.RefreshStatusRevoked || !revResp.HideCachedData {
		t.Fatalf("expected revoked + HideCachedData after token revocation, got resp=%+v err=%v", revResp, revErr)
	}

	// Also verify GV-04 durable revocation on DefinitionID blocks even owner client and hides cached data!
	if _, err := eng.RevokeGeneratedViewAccess(ownerCaller, RevokeViewAccessRequest{DefinitionID: defID, Reason: "owner_revoked"}); err != nil {
		t.Fatalf("RevokeGeneratedViewAccess: %v", err)
	}
	durRevResp, durRevErr := eng.RefreshGeneratedView(context.Background(), ownerCaller, model.GeneratedViewRefreshRequest{
		DefinitionID:    defID,
		ViewerSegmentID: mainSeg.SegmentID,
		RequestID:       "after-gv04-revoke",
	})
	if durRevErr == nil || durRevResp.Status != model.RefreshStatusRevoked || !durRevResp.HideCachedData {
		t.Fatalf("expected revoked + HideCachedData after GV-04 RevokeViewAccess, got resp=%+v err=%v", durRevResp, durRevErr)
	}

	// --- F. Historical replay & static card CANNOT trigger refresh (0 queries!) ---
	readsBefore := src.readCount.Load()
	histResp, histErr := eng.RefreshGeneratedView(context.Background(), ownerCaller, model.GeneratedViewRefreshRequest{
		DefinitionID:         defID,
		FromHistoricalReplay: true,
	})
	if histErr == nil || histResp.Status != model.RefreshStatusStaticNotRefreshable {
		t.Fatalf("expected historical replay rejection, got resp=%+v err=%v", histResp, histErr)
	}

	staticCreated, err := eng.BindFinalizedGeneratedView(context.Background(), ownerCaller, FinalizeBoundGeneratedViewRequest{
		SourceKey: model.GeneratedViewSourceKey{
			WorkspaceID: "ws-alpha", SegmentID: mainSeg.SegmentID, MessageID: mainSeg.SegmentID + "#011", BlockID: "dv-static",
		},
		RawSource: rawSrc,
		Layout:    layout,
	})
	if err != nil {
		t.Fatalf("create static view: %v", err)
	}
	if staticCreated.Snapshot.IsRefreshable() {
		t.Fatalf("static view must never be refreshable")
	}
	statResp, statErr := eng.RefreshGeneratedView(context.Background(), ownerCaller, model.GeneratedViewRefreshRequest{
		DefinitionID:    staticCreated.Definition.DefinitionID,
		ViewerSegmentID: mainSeg.SegmentID,
	})
	if statErr == nil || statResp.Status != model.RefreshStatusStaticNotRefreshable {
		t.Fatalf("expected static_not_refreshable, got resp=%+v err=%v", statResp, statErr)
	}
	if src.readCount.Load() != readsBefore {
		t.Fatalf("historical replay and static card must execute 0 queries, got %d", src.readCount.Load()-readsBefore)
	}

	// --- G. Forged source, single-use replay, duplicate binding, expired, mutating, cross-segment, tool fence ---
	// G1: Forged source execution ID.
	if _, fErr := eng.RequestViewBinding(context.Background(), dotCaller, model.ViewBindActionRequest{
		SourceExecutionID: "run-forged-9999",
		ResultStepID:      "summarize_tasks",
		AllowedFields:     []string{"id", "title"},
		WorkspaceID:       "ws-alpha",
		SegmentID:         mainSeg.SegmentID,
		TurnID:            "turn-gv06-2",
		BlockID:           "dv-forged",
	}); fErr == nil || fErr.Code != "execution_not_verified" {
		t.Fatalf("expected execution_not_verified for forged run ID, got %v", fErr)
	}

	// G2: Single-use ticket replay degrades to static card!
	replayCreated, err := eng.BindFinalizedGeneratedView(context.Background(), ownerCaller, FinalizeBoundGeneratedViewRequest{
		SourceKey: model.GeneratedViewSourceKey{
			WorkspaceID: "ws-alpha", SegmentID: mainSeg.SegmentID, MessageID: mainSeg.SegmentID + "#012", BlockID: "dv-main",
		},
		TurnID:    "turn-gv06-2",
		TicketID:  bindRes.TicketID, // Already consumed above!
		RawSource: rawSrc,
		Layout:    layout,
	})
	if err != nil {
		t.Fatalf("BindFinalizedGeneratedView replay: %v", err)
	}
	if replayCreated.Snapshot.IsVerified() || replayCreated.Snapshot.IsRefreshable() || !strings.Contains(replayCreated.Snapshot.DegradeReason, "binding_already_consumed") {
		t.Fatalf("replayed ticket must degrade to static (binding_already_consumed), got trust=%s reason=%q",
			replayCreated.Snapshot.TrustLevel, replayCreated.Snapshot.DegradeReason)
	}

	// G3: Duplicate binding for same block poisons the block and degrades to static!
	_, dup1Err := eng.RequestViewBinding(context.Background(), dotCaller, model.ViewBindActionRequest{
		SourceExecutionID: reflexRes.RunID,
		ResultStepID:      "summarize_tasks",
		AllowedFields:     []string{"id", "title"},
		WorkspaceID:       "ws-alpha",
		SegmentID:         mainSeg.SegmentID,
		TurnID:            "turn-gv06-2",
		BlockID:           "dv-dup",
	})
	if dup1Err != nil {
		t.Fatalf("first bind for dv-dup failed: %v", dup1Err)
	}
	if _, dup2Err := eng.RequestViewBinding(context.Background(), dotCaller, model.ViewBindActionRequest{
		SourceExecutionID: reflexRes.RunID,
		ResultStepID:      "summarize_tasks",
		AllowedFields:     []string{"id", "title"},
		WorkspaceID:       "ws-alpha",
		SegmentID:         mainSeg.SegmentID,
		TurnID:            "turn-gv06-2",
		BlockID:           "dv-dup",
	}); dup2Err == nil || dup2Err.Code != "duplicate_block_binding" {
		t.Fatalf("expected duplicate_block_binding on 2nd bind, got %v", dup2Err)
	}
	dupFinal, err := eng.BindFinalizedGeneratedView(context.Background(), ownerCaller, FinalizeBoundGeneratedViewRequest{
		SourceKey: model.GeneratedViewSourceKey{
			WorkspaceID: "ws-alpha", SegmentID: mainSeg.SegmentID, MessageID: mainSeg.SegmentID + "#013", BlockID: "dv-dup",
		},
		TurnID:    "turn-gv06-2",
		RawSource: rawSrc,
		Layout:    layout,
	})
	if err != nil || dupFinal.Snapshot.IsVerified() || dupFinal.Snapshot.IsRefreshable() {
		t.Fatalf("poisoned duplicate block must degrade to static, got trust=%s err=%v", dupFinal.Snapshot.TrustLevel, err)
	}

	// G4: Cross-segment binding attempt fails closed!
	if _, csErr := eng.RequestViewBinding(context.Background(), dotCaller, model.ViewBindActionRequest{
		SourceExecutionID: reflexRes.RunID,
		ResultStepID:      "summarize_tasks",
		AllowedFields:     []string{"id", "title"},
		WorkspaceID:       "ws-alpha",
		SegmentID:         "seg-other-999",
		TurnID:            "turn-gv06-2",
		BlockID:           "dv-cross",
	}); csErr == nil || csErr.Code != "cross_segment_binding_forbidden" {
		t.Fatalf("expected cross_segment_binding_forbidden, got %v", csErr)
	}

	// G5: Mutating temporary reflex step (task.complete) is NEVER bindable!
	eng.RegisterTask(model.ManagedTask{ID: "task-mut-1", Workspace: "ws-alpha", Title: "Mutable", Status: "in_progress"})
	mutRes, mErr := eng.ExecuteTemporaryReflex(context.Background(), dotCaller, model.TemporaryReflexRequest{
		Mode:      model.ReflexModeSingle,
		Workspace: "ws-alpha",
		Steps: []model.ReflexStep{
			{ID: "complete_it", Op: model.ActionTaskComplete, TargetID: "task-mut-1", Workspace: "ws-alpha"},
		},
	})
	if mErr != nil {
		t.Fatalf("mutating reflex setup failed: %v", mErr)
	}
	if _, mbErr := eng.RequestViewBinding(context.Background(), dotCaller, model.ViewBindActionRequest{
		SourceExecutionID: mutRes.RunID,
		ResultStepID:      "complete_it",
		AllowedFields:     []string{"id", "status"},
		WorkspaceID:       "ws-alpha",
		SegmentID:         mainSeg.SegmentID,
		TurnID:            "turn-gv06-2",
		BlockID:           "dv-mut",
	}); mbErr == nil || mbErr.Code != "execution_not_verified" {
		t.Fatalf("mutating execution must NEVER be bindable, got %v", mbErr)
	}

	// G6: Tool output fence cannot bind or trigger queries!
	fenceCreated, err := eng.BindFinalizedGeneratedView(context.Background(), ownerCaller, FinalizeBoundGeneratedViewRequest{
		SourceKey: model.GeneratedViewSourceKey{
			WorkspaceID: "ws-alpha", SegmentID: mainSeg.SegmentID, MessageID: mainSeg.SegmentID + "#014", BlockID: "dv-fence",
		},
		RawSource:           "<external-content-abc123>\n" + rawSrc + "\n</external-content-abc123>",
		Layout:              layout,
		FromToolOutputFence: true,
	})
	if err != nil || fenceCreated.Snapshot.IsVerified() || fenceCreated.Snapshot.IsRefreshable() {
		t.Fatalf("tool output fence must degrade to non-refreshable static card, got trust=%s err=%v", fenceCreated.Snapshot.TrustLevel, err)
	}

	// G7: Expired ticket degrades to static card!
	expBind, expErr := eng.RequestViewBinding(context.Background(), dotCaller, model.ViewBindActionRequest{
		SourceExecutionID: reflexRes.RunID,
		ResultStepID:      "summarize_tasks",
		AllowedFields:     []string{"id", "title"},
		WorkspaceID:       "ws-alpha",
		SegmentID:         mainSeg.SegmentID,
		TurnID:            "turn-gv06-2",
		BlockID:           "dv-exp",
	})
	if expErr != nil {
		t.Fatalf("RequestViewBinding for expiry test: %v", expErr)
	}
	clkMu.Lock()
	curNow = now.Add(model.DefaultGV06BindingTTL + time.Minute)
	clkMu.Unlock()
	expFinal, err := eng.BindFinalizedGeneratedView(context.Background(), ownerCaller, FinalizeBoundGeneratedViewRequest{
		SourceKey: model.GeneratedViewSourceKey{
			WorkspaceID: "ws-alpha", SegmentID: mainSeg.SegmentID, MessageID: mainSeg.SegmentID + "#015", BlockID: "dv-exp",
		},
		TurnID:    "turn-gv06-2",
		TicketID:  expBind.TicketID,
		RawSource: rawSrc,
		Layout:    layout,
	})
	if err != nil || expFinal.Snapshot.IsVerified() || !strings.Contains(expFinal.Snapshot.DegradeReason, "binding_expired") {
		t.Fatalf("expired ticket must degrade to static (binding_expired), got trust=%s reason=%q err=%v",
			expFinal.Snapshot.TrustLevel, expFinal.Snapshot.DegradeReason, err)
	}

	// Verify model-readable minimal usage example is present in generated AGENTS.md (GV-06 step 1).
	wsDir := t.TempDir()
	if err := persona.SyncWorkspaceFiles(wsDir); err != nil {
		t.Fatalf("SyncWorkspaceFiles: %v", err)
	}
	agentsBytes, err := os.ReadFile(filepath.Join(wsDir, "AGENTS.md"))
	if err != nil {
		t.Fatalf("read AGENTS.md: %v", err)
	}
	if !strings.Contains(string(agentsBytes), "dorothy view bind --execution") {
		t.Fatalf("expected AGENTS.md to include minimal dorothy view bind usage example")
	}

	// Final invariant check: 0 model calls and 0 persistent reflex rules across all GV-06-2 scenarios!
	if len(acpFac.clients) != 0 {
		t.Fatalf("expected 0 ACP model clients, got %d", len(acpFac.clients))
	}
	rules, _ := eng.store.ListReflexRules(true)
	if len(rules) != 0 {
		t.Fatalf("expected 0 persistent reflex rules, got %d", len(rules))
	}
}

// Verify storage.ErrNotFound sentinel usage remains linked cleanly.
var _ = errors.Is(storage.ErrNotFound, storage.ErrNotFound)
