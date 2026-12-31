package core

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dorothy/internal/acpclient"
	"dorothy/internal/deepui"
	"dorothy/internal/model"
)

// gv08ModelFreeACPFactory fails the test if any model/ACP session is unexpectedly started
// during offline / model-free verification phases.
type gv08ModelFreeACPFactory struct {
	t      *testing.T
	starts atomic.Int32
}

func (f *gv08ModelFreeACPFactory) New() acpclient.SessionRunner {
	f.starts.Add(1)
	f.t.Errorf("GV-08 invariant violated: ACP/model client unexpectedly created while model-free")
	return (&p220ControllableACPFactory{}).New()
}

func gv08WaitCond(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func gv08DeepUIFailedTasksSource(title string) string {
	return strings.Join([]string{
		`title = "` + title + `"`,
		`root = Stack([reason_filter, failed_table])`,
		`reason_filter = Choice("失败原因筛选", ["全部", "测试失败", "未知"], "全部")`,
		`failed_table = Table(`,
		`  [Col("id", "任务ID"), Col("title", "标题"), Col("status", "状态"), Col("failure_reason", "失败原因"), Col("updated_at", "更新时间")],`,
		`  [["t-test-recent", "单元测试 A", "failed", "测试失败", "2026-12-16T08:00:00Z"]],`,
		`  {sortable: true}`,
		`)`,
	}, "\n")
}

func gv08ProjectLayout(t *testing.T, src string) model.NormalizedViewLayout {
	t.Helper()
	layout := deepui.Project(src, deepui.ProjectOptions{SchemaVersion: model.GeneratedViewSchemaVersion})
	if layout.Degraded {
		t.Fatalf("expected clean DeepUI projection, degraded: %v", layout.DegradeReasons)
	}
	return layout
}

func gv08CountRowsByReason(rows []map[string]model.ProjectedValue, reason string) int {
	n := 0
	for _, row := range rows {
		v, ok := row["failure_reason"]
		if reason == "" {
			if !ok || v.Kind == model.ProjectedValNull || v.Display == "" || v.Display == "未知" {
				n++
			}
			continue
		}
		if ok && (v.Str == reason || v.Display == reason) {
			n++
		}
	}
	return n
}

// TestGV08_1_EndToEndJourneyACPToModelFreeTwoDayReflexAndRevocation verifies the complete
// #80 / #88 GV-08-1 Generated Views lifecycle through real Core entrypoints:
//  1. Simulated ACP answers "最近七天哪些任务失败了" by executing real P2-11 ExecuteTemporaryReflex
//     and ActionViewBind, streaming prose + deepui markdown through real Core message handling.
//  2. Host binds finalized card -> 3 raw matched (2 测试失败 + 1 未知; >7d & other-workspace excluded),
//     filtered 测试失败 = 2; unknown cell never zero-filled.
//  3. Local interaction writes 0 master messages & triggers 0 model turns; presentation revision
//     updates layout without mutating historical factual snapshot or segment Markdown transcript.
//  4. Freeze dialogue ref on Task A attempt 3 -> switch focus -> frozen ref stays pinned without drift.
//  5. Pin reopenable entry (0 rules, 0 notifications) -> full Core restart completely model-free ->
//     reopen executes 0 queries / 0 tools / 0 reflex / 0 model turns.
//  6. Ad-hoc temporary reflex refresh updates snapshot model-free (0 persistent rules, 0 model turns).
//  7. Promote to independently authorized persistent reflex ("每天早八点汇总最近七天失败任务", Asia/Shanghai, 7d) ->
//     dry-run (0 notifications, 0 writes, 0 dedup consumed) -> enable -> unpin + seal originating segment ->
//     Day 1 08:00 notifies ONCE (3 matched: 测试失败=2, 未知=1), duplicate tick & restart deduped ->
//     Day 2 08:00 rolling 7d window drops aged-out task -> notifies ONCE (2 matched: 测试失败=1, 未知=1) ->
//     revoke -> Day 3 08:00 blocked (0 new runs/notifications), historical snapshot still readable!
func TestGV08_1_EndToEndJourneyACPToModelFreeTwoDayReflexAndRevocation(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation(Asia/Shanghai): %v", err)
	}
	day1Morning := time.Date(2026, 12, 18, 7, 30, 0, 0, shanghai)
	day1Fire := time.Date(2026, 12, 18, 8, 0, 0, 0, shanghai)
	day2Fire := time.Date(2026, 12, 19, 8, 0, 0, 0, shanghai)
	day3Fire := time.Date(2026, 12, 20, 8, 0, 0, 0, shanghai)
	clk := newFakeClock(day1Morning)

	const wsAlpha = "proj-alpha"
	const wsBeta = "proj-beta"
	const turnID = "turn-gv08-acp-1"

	var (
		acpFactory   = &p220ControllableACPFactory{}
		eng1         *Engine
		bindMu       sync.Mutex
		boundTicket  model.ViewBindActionResponse
		boundRunID   string
		dotReplyCard = gv08DeepUIFailedTasksSource("最近七天失败任务")
	)

	// Start Engine #1 with simulated ACP (phase 1 only).
	cfg1 := model.DefaultConfig(dataDir)
	cfg1.Dream.Enabled = false
	cfg1.WorkspaceDir = filepath.Join(dataDir, wsAlpha)
	cfg1.Harness.Kind = model.HarnessClaude
	cfg1.Harness.Model = "claude-sonnet"
	eng1, err = NewEngine(EngineOptions{
		Config:            cfg1,
		ConfigPath:        filepath.Join(dataDir, "config.json"),
		NewACPClient:      acpFactory.New,
		Browser:           &fakeBrowser{},
		SchedulerInterval: time.Hour,
		Now:               clk.Now,
		DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("NewEngine(1): %v", err)
	}
	if err := eng1.Start(ctx); err != nil {
		t.Fatalf("eng1.Start: %v", err)
	}
	eng1.store.SetNowFunc(clk.Now)
	defer func() {
		if eng1 != nil {
			_ = eng1.Close()
		}
	}()

	// Seed exact generated-views.md §6 dataset:
	// - 2 测试失败 inside Day 1 window (one 2d old, one 6.5d old -> ages out on Day 2!)
	// - 1 unknown-reason failed task (1d old -> "未知", never 0)
	// - 1 outside 7d window (9d old)
	// - 1 other workspace (proj-beta)
	seedGV07TaskAt(t, eng1, model.ManagedTask{
		ID: "t-test-recent", Workspace: wsAlpha, Title: "单元测试 A", Status: "failed",
		FailureReason: "测试失败", Version: 3, ActiveAttemptID: "att-a-3", AttemptCount: 3,
	}, day1Fire.Add(-48*time.Hour))
	seedGV07TaskAt(t, eng1, model.ManagedTask{
		ID: "t-test-aging", Workspace: wsAlpha, Title: "单元测试 B（次日过窗）", Status: "failed",
		FailureReason: "测试失败", Version: 2, ActiveAttemptID: "att-b-1", AttemptCount: 1,
	}, day1Fire.Add(-156*time.Hour)) // 6.5d old on Day 1; 7.5d old on Day 2
	seedGV07TaskAt(t, eng1, model.ManagedTask{
		ID: "t-unknown", Workspace: wsAlpha, Title: "未知崩溃任务", Status: "failed",
		FailureReason: "", Version: 1, ActiveAttemptID: "att-u-1", AttemptCount: 1,
	}, day1Fire.Add(-24*time.Hour))
	seedGV07TaskAt(t, eng1, model.ManagedTask{
		ID: "t-expired", Workspace: wsAlpha, Title: "9天前过期失败", Status: "failed",
		FailureReason: "测试失败", Version: 1, ActiveAttemptID: "att-e-1", AttemptCount: 1,
	}, day1Fire.Add(-9*24*time.Hour))
	seedGV07TaskAt(t, eng1, model.ManagedTask{
		ID: "t-other-ws", Workspace: wsBeta, Title: "其他工作区失败", Status: "failed",
		FailureReason: "测试失败", Version: 1, ActiveAttemptID: "att-o-1", AttemptCount: 1,
	}, day1Fire.Add(-12*time.Hour))

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "desktop-gv08"}
	mainSeg := eng1.Snapshot().Segment.SegmentID
	if mainSeg == "" {
		t.Fatalf("expected non-empty main segment ID")
	}

	// Wire simulated ACP prompt handler: Dot runs real P2-11 ExecuteTemporaryReflex + view.bind
	// under a real segment attempt token, then streams prose + deepui fenced block.
	acpFactory.onPrompt = func(pCtx context.Context, _ model.HarnessKind, _, promptText string, emit func(model.TurnEvent)) (string, error) {
		if !strings.Contains(promptText, "最近七天哪些任务失败了") {
			return "收到", nil
		}
		segGrant, gErr := eng1.auth.IssueSegmentAttempt(mainSeg, turnID, model.DefaultSegmentScope(model.SegmentRoleMain, wsAlpha, ""))
		if gErr != nil {
			return "", gErr
		}
		dotCaller, aErr := eng1.auth.AuthenticateBearer("Bearer " + segGrant.Token)
		if aErr != nil {
			return "", aErr
		}
		tempRes := runGV06TaskSummaryReflex(t, eng1, dotCaller, wsAlpha, "failed", 50)
		bindParams, _ := json.Marshal(model.ViewBindActionRequest{
			SourceExecutionID: tempRes.RunID,
			ResultStepID:      "summarize_tasks",
			AllowedFields:     []string{"id", "title", "status", "failure_reason", "updated_at"},
			WorkspaceID:       wsAlpha,
			SegmentID:         mainSeg,
			TurnID:            turnID,
			BlockID:           "dv-0",
			WindowDays:        7,
			GroupBy:           "failure_reason",
			UnknownLabel:      "未知",
		})
		actResp, execErr := eng1.ExecuteAction(pCtx, dotCaller, model.ActionInvokeRequest{
			Action:    model.ActionViewBind,
			Workspace: wsAlpha,
			Params:    bindParams,
		})
		if execErr != nil {
			return "", execErr
		}
		ticket := actResp.Data.(model.ViewBindActionResponse)
		bindMu.Lock()
		boundTicket = ticket
		boundRunID = tempRes.RunID
		bindMu.Unlock()

		chunk1 := "已核验 proj-alpha 最近 7 天受管任务（覆盖完整，无缺页）：共 3 条失败（测试失败 2 条、原因未知 1 条）。\n\n```deepui\n"
		chunk2 := dotReplyCard + "\n```\n"
		if emit != nil {
			emit(model.TurnEvent{Type: model.TurnEventTextDelta, Text: chunk1})
			emit(model.TurnEvent{Type: model.TurnEventTextDelta, Text: chunk2})
			emit(model.TurnEvent{Type: model.TurnEventTurnDone})
		}
		return chunk1 + chunk2, nil
	}

	// 1. Send master query through real Core message command pipeline!
	if err := eng1.Send(model.Command{
		Kind: model.CmdSendMessage,
		Text: "最近七天哪些任务失败了",
	}); err != nil {
		t.Fatalf("Send(CmdSendMessage): %v", err)
	}
	gv08WaitCond(t, 5*time.Second, "simulated ACP DeepUI reply finalized", func() bool {
		snap := eng1.Snapshot()
		return len(snap.Messages) >= 2 && !snap.Status.Busy
	})
	if acpFactory.promptCount.Load() != 1 {
		t.Fatalf("expected exactly 1 simulated ACP prompt turn, got %d", acpFactory.promptCount.Load())
	}

	snapAfterACP := eng1.Snapshot()
	var dotMsg model.HistoryMessage
	for i := len(snapAfterACP.Messages) - 1; i >= 0; i-- {
		if snapAfterACP.Messages[i].Speaker == model.SpeakerDot {
			dotMsg = snapAfterACP.Messages[i]
			break
		}
	}
	if dotMsg.ID == "" || !strings.Contains(dotMsg.Text, "```deepui") {
		t.Fatalf("expected finalized Dot message with deepui fence, got %+v", dotMsg)
	}

	bindMu.Lock()
	ticket := boundTicket
	runID1 := boundRunID
	bindMu.Unlock()
	if ticket.TicketID == "" || runID1 == "" {
		t.Fatalf("expected view.bind ticket from simulated ACP turn, got ticket=%+v runID=%q", ticket, runID1)
	}

	// Archive the finalized Dot reply into the D162 per-segment Markdown document so
	// segment-scoped message_id (`seg-xxxx#NNN`) and transcript immutability are verified end-to-end.
	segDotResp, segErr := eng1.SendSegmentMessage(ctx, owner, model.SegmentMessageRequest{
		SegmentID: mainSeg,
		Text:      dotMsg.Text,
		Speaker:   model.SpeakerDot,
	})
	if segErr != nil || segDotResp.Message.ID == "" {
		t.Fatalf("SendSegmentMessage(dot reply): resp=%+v err=%v", segDotResp, segErr)
	}

	// 2. Host consumes single-use binding ticket once on finalization.
	srcKey := model.GeneratedViewSourceKey{
		WorkspaceID: wsAlpha,
		SegmentID:   mainSeg,
		MessageID:   segDotResp.Message.ID,
		BlockID:     "dv-0",
	}
	bound, err := eng1.BindFinalizedGeneratedView(ctx, owner, FinalizeBoundGeneratedViewRequest{
		SourceKey: srcKey,
		TurnID:    turnID,
		TicketID:  ticket.TicketID,
		RawSource: dotReplyCard,
		Layout:    gv08ProjectLayout(t, dotReplyCard),
		Provenance: model.GeneratedViewProvenance{
			SourceKey:  srcKey,
			CallerKind: owner.Kind,
			CallerID:   owner.ID,
		},
		CreatedBy: owner.SourceLabel(),
	})
	if err != nil {
		t.Fatalf("BindFinalizedGeneratedView: %v", err)
	}
	if !bound.Snapshot.IsRefreshable() || bound.Snapshot.TrustLevel != model.ViewTrustHostVerified {
		t.Fatalf("expected verified refreshable snapshot, got %+v", bound.Snapshot)
	}
	if len(bound.Snapshot.ProjectedRows) != 3 {
		t.Fatalf("GV-08-1: expected 3 matched failed tasks in 7d window, got %d (%+v)", len(bound.Snapshot.ProjectedRows), bound.Snapshot.ProjectedRows)
	}
	if gotTestFail := gv08CountRowsByReason(bound.Snapshot.ProjectedRows, "测试失败"); gotTestFail != 2 {
		t.Fatalf("GV-08-1: expected 2 filtered 测试失败 rows, got %d", gotTestFail)
	}
	if gotUnknown := gv08CountRowsByReason(bound.Snapshot.ProjectedRows, ""); gotUnknown != 1 {
		t.Fatalf("GV-08-1: expected 1 unknown-reason row (never 0-filled), got %d", gotUnknown)
	}
	for _, row := range bound.Snapshot.ProjectedRows {
		if row["id"].Str == "t-expired" || row["id"].Str == "t-other-ws" {
			t.Fatalf("out-of-window or cross-workspace task leaked into snapshot: %+v", row)
		}
		if row["id"].Str == "t-unknown" {
			fr := row["failure_reason"]
			if fr.Display == "0" || fr.Kind == model.ProjectedValNumber {
				t.Fatalf("unknown failure_reason must never be zero-filled: %+v", fr)
			}
		}
	}

	// Capture segment transcript hash BEFORE local UI interactions & layout revision.
	segNode, okSeg, err := eng1.store.GetSegmentNode(mainSeg)
	if err != nil || !okSeg {
		t.Fatalf("GetSegmentNode(%s): ok=%v err=%v", mainSeg, okSeg, err)
	}
	transcriptHashBefore := sha256File(t, segNode.MarkdownPath)
	msgCountBefore := len(eng1.Snapshot().Messages)

	// 3. Local UI interactions (filter/sort/input/scroll) MUST NOT create master messages or ACP turns!
	for _, kind := range []model.ViewInteractionKind{
		model.ViewInteractionFilter,
		model.ViewInteractionSort,
		model.ViewInteractionInput,
		model.ViewInteractionScroll,
	} {
		interRes, iErr := eng1.HandleGeneratedViewInteraction(ctx, owner, ViewInteractionRequest{
			Kind:          kind,
			SegmentID:     mainSeg,
			ExistingDraft: "主人草稿不可被点击覆盖",
		})
		if iErr != nil {
			t.Fatalf("HandleGeneratedViewInteraction(%s): %v", kind, iErr)
		}
		if interRes.MasterMessageWritten || interRes.ModelTurnStarted || interRes.Preempted || interRes.PreservedDraft != "主人草稿不可被点击覆盖" {
			t.Fatalf("interaction %s violated isolation: %+v", kind, interRes)
		}
	}

	// 4. Presentation revision (sort/layout change) MUST NOT mutate historical snapshot or transcript!
	rev2Src := gv08DeepUIFailedTasksSource("最近七天失败任务（按最近失败排序）")
	prop, err := eng1.ProposePresentationRevision(owner, ProposePresentationRevisionRequest{
		DefinitionID:       bound.Definition.DefinitionID,
		ViewerSegmentID:    mainSeg,
		ClientID:           owner.ID,
		ProposedRawSource:  rev2Src,
		ProposedLayout:     gv08ProjectLayout(t, rev2Src),
		CurrentLocalValues: map[string]model.ProjectedValue{"reason_filter": model.ProjectedString("测试失败")},
		ChangeSummary:      "这里按最近一次失败排序",
	})
	if err != nil {
		t.Fatalf("ProposePresentationRevision: %v", err)
	}
	ptrBefore, okPtr, err := eng1.store.GetGeneratedViewActivePointer(bound.Definition.DefinitionID)
	if err != nil || !okPtr {
		t.Fatalf("GetGeneratedViewActivePointer: ok=%v err=%v", okPtr, err)
	}
	acc, err := eng1.AcceptPresentationRevisionProposal(owner, AcceptPresentationProposalRequest{
		ProposalID:             prop.ProposalID,
		ExpectedPointerVersion: ptrBefore.PointerVersion,
		ViewerSegmentID:        mainSeg,
		ClientID:               owner.ID,
	})
	if err != nil {
		t.Fatalf("AcceptPresentationRevisionProposal: %v", err)
	}
	if acc.Revision.Revision != 2 {
		t.Fatalf("expected presentation revision 2, got %d", acc.Revision.Revision)
	}
	// Historical snapshot v1 and segment transcript MUST be byte-for-byte unchanged!
	histSnap, okHist, err := eng1.store.GetGeneratedViewSnapshot(bound.Snapshot.SnapshotID)
	if err != nil || !okHist || len(histSnap.ProjectedRows) != 3 {
		t.Fatalf("historical snapshot altered: ok=%v err=%v rows=%d", okHist, err, len(histSnap.ProjectedRows))
	}
	if sha256File(t, segNode.MarkdownPath) != transcriptHashBefore {
		t.Fatalf("presentation revision mutated segment Markdown transcript")
	}
	if len(eng1.Snapshot().Messages) != msgCountBefore {
		t.Fatalf("local interaction/presentation revision unexpectedly appended messages")
	}

	// 5. Freeze dialogue ref on t-test-recent attempt 3 -> must resolve without drift!
	frozenRef, err := eng1.FreezeTargetForRequest(owner, FreezeGeneratedViewRefRequest{
		RequestID:        "req-gv08-freeze-1",
		ClientID:         owner.ID,
		ViewInstanceID:   "view-gv08-1",
		ViewGeneration:   1,
		TriggerKind:      model.ViewInteractionExplicitSend,
		WorkspaceID:      wsAlpha,
		RequestSegmentID: mainSeg,
		DefinitionID:     bound.Definition.DefinitionID,
		PresentationRev:  acc.Revision.Revision,
		SnapshotID:       bound.Snapshot.SnapshotID,
		ObjectRef: &model.GeneratedViewObjectRef{
			ObjectKind:    "task",
			ObjectID:      "t-test-recent",
			WorkspaceID:   wsAlpha,
			ObjectVersion: 3,
			AttemptID:     "att-a-3",
			AttemptNo:     3,
		},
		SelectionAnchor: "row:t-test-recent",
	})
	if err != nil {
		t.Fatalf("FreezeTargetForRequest: %v", err)
	}
	resolvedFrozen, err := eng1.ResolveFrozenViewRef(owner, ResolveFrozenViewRefRequest{
		RefID:            frozenRef.RefID,
		ViewerSegmentID:  mainSeg,
		NeedSnapshotData: true,
	})
	if err != nil || resolvedFrozen.Snapshot.SnapshotID != bound.Snapshot.SnapshotID || resolvedFrozen.QueryExecuted || resolvedFrozen.ModelTurns != 0 {
		t.Fatalf("ResolveFrozenViewRef failed: res=%+v err=%v", resolvedFrozen, err)
	}
	if resolvedFrozen.Ref.ObjectRef == nil || resolvedFrozen.Ref.ObjectRef.ObjectID != "t-test-recent" || resolvedFrozen.Ref.ObjectRef.AttemptNo != 3 {
		t.Fatalf("frozen target drifted: %+v", resolvedFrozen.Ref.ObjectRef)
	}

	// 6. Disconnect ACP/model IN-PROCESS (AgentConnected=false + forbid any new ACP start)
	//    and prove ad-hoc temporary reflex refresh (GV-06) genuinely succeeds while model-disconnected
	//    with ZERO model starts/turns & ZERO persistent rules!
	inProcModelFreeACP := &gv08ModelFreeACPFactory{t: t}
	eng1.turnMu.Lock()
	if eng1.activeClient != nil {
		_ = eng1.activeClient.Close()
		eng1.activeClient = nil
	}
	eng1.newACPClient = inProcModelFreeACP.New
	eng1.turnMu.Unlock()
	if eng1.Snapshot().Status.AgentConnected {
		t.Fatalf("expected AgentConnected=false after disconnecting ACP in-process")
	}

	promptsBeforeRefresh := acpFactory.promptCount.Load()
	tempTask := seedGV07TaskAt(t, eng1, model.ManagedTask{
		ID: "t-adhoc-extra", Workspace: wsAlpha, Title: "临时新增失败", Status: "failed",
		FailureReason: "测试失败", Version: 1, ActiveAttemptID: "att-x-1", AttemptCount: 1,
	}, day1Fire.Add(-10*time.Hour))
	refreshResp, rfErr := eng1.RefreshGeneratedView(ctx, owner, model.GeneratedViewRefreshRequest{
		DefinitionID:            bound.Definition.DefinitionID,
		ViewerSegmentID:         mainSeg,
		RequestID:               "gv08-adhoc-refresh-1",
		RefreshGeneration:       1,
		ExpectedPresentationRev: acc.Revision.Revision,
		ClientID:                owner.ID,
	})
	if rfErr != nil {
		t.Fatalf("RefreshGeneratedView while model disconnected: %v", rfErr)
	}
	if refreshResp.Status != model.RefreshStatusVerified || refreshResp.ModelTurns != 0 || refreshResp.PersistentRulesCreated != 0 {
		t.Fatalf("unexpected model-disconnected ad-hoc refresh response: %+v", refreshResp)
	}
	if acpFactory.promptCount.Load() != promptsBeforeRefresh || inProcModelFreeACP.starts.Load() != 0 {
		t.Fatalf("ad-hoc refresh unexpectedly called ACP model: prompts=%d->%d newStarts=%d", promptsBeforeRefresh, acpFactory.promptCount.Load(), inProcModelFreeACP.starts.Load())
	}
	if len(refreshResp.Snapshot.ProjectedRows) != 4 || refreshResp.Snapshot.SnapshotID == bound.Snapshot.SnapshotID {
		t.Fatalf("expected 4 rows & new immutable snapshot on ad-hoc refresh, got %d id=%s", len(refreshResp.Snapshot.ProjectedRows), refreshResp.Snapshot.SnapshotID)
	}
	if rules, _ := eng1.store.ListReflexRules(true); len(rules) != 0 {
		t.Fatalf("ad-hoc refresh must create 0 persistent rules, got %d", len(rules))
	}
	// Resolve tempTask so the Day 1 / Day 2 scheduled window has the exact canonical 3 -> 2 dataset.
	tempTask.Status = "completed"
	if saved, sErr := eng1.store.SaveTask(tempTask); sErr != nil {
		t.Fatalf("SaveTask(resolve tempTask): %v", sErr)
	} else {
		eng1.syncTaskCache(saved)
	}

	// 7. Pin reopenable entry (GV-05) -> assert 0 persistent rules, 0 notifications.
	pinParams, _ := json.Marshal(model.ViewPinRequest{
		WorkspaceID:  wsAlpha,
		DefinitionID: bound.Definition.DefinitionID,
		Label:        "最近七天失败任务",
		Preferences: model.PinnedViewPreferences{
			FilterColumn: "failure_reason",
			FilterValue:  "测试失败",
			SortColumn:   "updated_at",
			SortAsc:      false,
		},
	})
	pinActResp, pinErr := eng1.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
		Action:    model.ActionViewPin,
		Workspace: wsAlpha,
		TargetID:  bound.Definition.DefinitionID,
		Params:    pinParams,
	})
	if pinErr != nil {
		t.Fatalf("ActionViewPin: %v", pinErr)
	}
	pinEntry := pinActResp.Data.(model.PinnedGeneratedViewEntry)
	if !pinEntry.Dormant || pinEntry.Capability != model.PinnedViewRefreshable {
		t.Fatalf("unexpected pinned entry: %+v", pinEntry)
	}
	if rules, _ := eng1.store.ListReflexRules(true); len(rules) != 0 {
		t.Fatalf("pinning must create 0 persistent reflex rules, got %d", len(rules))
	}

	// --- DISCONNECT MODEL COMPLETELY: Close Engine #1 & restart Engine #2 strictly model-free! ---
	if err := eng1.Close(); err != nil {
		t.Fatalf("eng1.Close: %v", err)
	}
	eng1 = nil

	modelFreeACP := &gv08ModelFreeACPFactory{t: t}
	startModelFreeEngine := func() *Engine {
		cfg := model.DefaultConfig(dataDir)
		cfg.Dream.Enabled = false
		cfg.WorkspaceDir = filepath.Join(dataDir, wsAlpha)
		e, nErr := NewEngine(EngineOptions{
			Config:            cfg,
			ConfigPath:        filepath.Join(dataDir, "config.json"),
			NewACPClient:      modelFreeACP.New,
			Browser:           &fakeBrowser{},
			SchedulerInterval: time.Hour,
			Now:               clk.Now,
			DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
		})
		if nErr != nil {
			t.Fatalf("NewEngine(model-free): %v", nErr)
		}
		if sErr := e.Start(ctx); sErr != nil {
			t.Fatalf("Start(model-free): %v", sErr)
		}
		e.store.SetNowFunc(clk.Now)
		return e
	}

	eng2 := startModelFreeEngine()
	defer func() {
		if eng2 != nil {
			_ = eng2.Close()
		}
	}()

	// 8. Reopen pinned entry offline after restart -> 0 executions, 0 model turns!
	reopenParams, _ := json.Marshal(model.ViewPinReopenRequest{WorkspaceID: wsAlpha, PinID: pinEntry.PinID})
	reopenResp, rErr := eng2.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
		Action:    model.ActionViewPinReopen,
		Workspace: wsAlpha,
		TargetID:  pinEntry.PinID,
		Params:    reopenParams,
	})
	if rErr != nil {
		t.Fatalf("ActionViewPinReopen offline: %v", rErr)
	}
	reopened := reopenResp.Data.(model.ReopenedPinnedViewResult)
	if reopened.QueryExecuted || reopened.ToolExecuted || reopened.ReflexExecuted || reopened.ModelTurns != 0 || reopened.RulesCreated != 0 {
		t.Fatalf("offline reopen violated zero-execution invariant: %+v", reopened)
	}
	// Verify post-restart ad-hoc refresh fails closed cleanly (never crashes or fabricates data;
	// in-memory GV-06 refresh recipes are not auto-reconstructed on restart, while GV-07 durable
	// reflex promotion reconstructs from persisted snapshot metadata).
	if postRestartRef, postRestartErr := eng2.RefreshGeneratedView(ctx, owner, model.GeneratedViewRefreshRequest{
		DefinitionID:      bound.Definition.DefinitionID,
		ViewerSegmentID:   mainSeg,
		RequestID:         "gv08-post-restart-refresh-check",
		RefreshGeneration: 2,
		ClientID:          owner.ID,
	}); postRestartErr == nil || postRestartRef.Status != model.RefreshStatusStaticNotRefreshable {
		t.Fatalf("expected post-restart ad-hoc refresh to fail closed cleanly, got resp=%+v err=%v", postRestartRef, postRestartErr)
	}

	// 9. Promote to independently authorized persistent reflex ("每天早八点汇总最近七天失败任务", GV-07).
	grantExp := day1Morning.Add(30 * 24 * time.Hour).UTC()
	ruleExp := day1Morning.Add(14 * 24 * time.Hour).UTC()
	propResp, propErr := eng2.ProposeGeneratedViewReflexCandidate(ctx, owner, model.GeneratedViewReflexProposeRequest{
		DefinitionID:    bound.Definition.DefinitionID,
		ViewerSegmentID: mainSeg,
		Name:            "每天早八点汇总最近七天失败任务",
		Recipient:       "master",
		RelativeWindow:  "7d",
		Trigger: model.ReflexTriggerSpec{
			Kind:     model.ReflexTriggerSchedule,
			CronExpr: "0 8 * * *",
			Timezone: "Asia/Shanghai",
		},
		LocalDisplayFilters: []model.GeneratedViewReflexFilter{
			{Field: "failure_reason", Op: "eq", Value: "测试失败"},
		},
		ExitCondition:  model.ReflexExitCondition{ExpiresAt: &ruleExp},
		GrantExpiresAt: &grantExp,
	})
	if propErr != nil {
		t.Fatalf("ProposeGeneratedViewReflexCandidate: %v", propErr)
	}

	getNotifs2, stopCollect2 := startNotifCollector(eng2)
	trialRep, _, trialErr := eng2.TestRunGeneratedViewReflexCandidate(ctx, owner, propResp.Candidate.ID, model.ReflexTrialRequest{})
	if trialErr != nil {
		t.Fatalf("TestRunGeneratedViewReflexCandidate: %v", trialErr)
	}
	if !trialRep.DryRun || trialRep.SideEffects != 0 || trialRep.ModelCalls != 0 {
		t.Fatalf("dry-run must have zero side effects and 0 model calls: %+v", trialRep)
	}
	if drySum, ok := trialRep.SummaryPreview.(model.ReflexGroupSummary); !ok || drySum.TotalMatched != 3 || drySum.Groups["测试失败"] != 2 || drySum.Groups["未知"] != 1 {
		t.Fatalf("unexpected dry-run summary: %#v", trialRep.SummaryPreview)
	}
	if runs, _ := eng2.store.ListReflexRuleRuns(""); len(runs) != 0 {
		t.Fatalf("dry-run must not write dedup ledger, got %d runs", len(runs))
	}

	enResp, enErr := eng2.EnableGeneratedViewReflex(owner, model.GeneratedViewReflexEnableRequest{
		CandidateID:             propResp.Candidate.ID,
		ExpectedCandidateDigest: propResp.CandidateDigest,
		CreateGrant: &model.GeneratedViewReflexGrantSpec{
			Basis:     "GV-08 master independent long-term authorization",
			ExpiresAt: &grantExp,
		},
		Reason: "GV-08 enable daily 08:00 summary",
	})
	if enErr != nil {
		t.Fatalf("EnableGeneratedViewReflex: %v", enErr)
	}
	ruleID := enResp.Rule.ID

	// Unpin the pinned entry AND rotate/seal the originating segment -> rule MUST keep working independently!
	unpinParams, _ := json.Marshal(model.ViewUnpinRequest{WorkspaceID: wsAlpha, PinID: pinEntry.PinID})
	if _, uErr := eng2.ExecuteAction(ctx, owner, model.ActionInvokeRequest{
		Action:    model.ActionViewUnpin,
		Workspace: wsAlpha,
		TargetID:  pinEntry.PinID,
		Params:    unpinParams,
	}); uErr != nil {
		t.Fatalf("ActionViewUnpin: %v", uErr)
	}
	if _, rotErr := eng2.RotateNow(ctx, "gv08_seal_originating_segment", false); rotErr != nil {
		t.Fatalf("RotateNow: %v", rotErr)
	}

	// 10. Day 1 08:00 Asia/Shanghai: duplicate ticks -> fires ONCE (3 matched: 测试失败=2, 未知=1)!
	clk.Set(day1Fire.Add(10 * time.Second))
	eng2.runSchedulerTick(ctx)
	eng2.runSchedulerTick(ctx)
	var day1Runs []model.ReflexRuleRun
	waitForCondition(t, 2*time.Second, "Day 1 scheduled reflex run succeeded", func() bool {
		day1Runs, _ = eng2.store.ListReflexRuleRuns(ruleID)
		return len(day1Runs) == 1 && day1Runs[0].Status == model.ReflexRuleRunSucceeded && day1Runs[0].NotificationSent
	})
	if len(day1Runs) != 1 || day1Runs[0].Status != model.ReflexRuleRunSucceeded || !day1Runs[0].NotificationSent || day1Runs[0].ModelCalls != 0 {
		t.Fatalf("Day 1 expected 1 succeeded notification run with 0 model calls, got %+v", day1Runs)
	}
	day1Sum := decodeSummaryMap(t, day1Runs[0].Summary)
	if day1Sum.TotalMatched != 3 || day1Sum.Groups["测试失败"] != 2 || day1Sum.Groups["未知"] != 1 {
		t.Fatalf("Day 1 summary mismatch: %+v", day1Sum)
	}
	waitForCondition(t, 2*time.Second, "Day 1 notification event received", func() bool {
		return len(getNotifs2()) >= 1
	})
	stopCollect2()
	if len(getNotifs2()) != 1 {
		t.Fatalf("Day 1 expected exactly 1 notification event, got %d", len(getNotifs2()))
	}

	// Restart Core on Day 1 -> duplicate tick MUST NOT re-notify; advance to Day 2 08:00 -> rolling window!
	if err := eng2.Close(); err != nil {
		t.Fatalf("eng2.Close: %v", err)
	}
	eng2 = nil

	eng3 := startModelFreeEngine()
	defer func() {
		if eng3 != nil {
			_ = eng3.Close()
		}
	}()
	getNotifs3, stopCollect3 := startNotifCollector(eng3)

	// Still Day 1 -> must dedup!
	eng3.runSchedulerTick(ctx)
	if runs, _ := eng3.store.ListReflexRuleRuns(ruleID); len(runs) != 1 {
		t.Fatalf("Day 1 post-restart tick must dedup, got %d runs", len(runs))
	}

	// Day 2 08:00 Asia/Shanghai -> t-test-aging is now 7.5d old and exits rolling 7d window!
	clk.Set(day2Fire.Add(10 * time.Second))
	eng3.runSchedulerTick(ctx)
	eng3.runSchedulerTick(ctx)
	var day2Runs []model.ReflexRuleRun
	waitForCondition(t, 2*time.Second, "Day 2 scheduled reflex run succeeded", func() bool {
		day2Runs, _ = eng3.store.ListReflexRuleRuns(ruleID)
		return len(day2Runs) == 2 && day2Runs[1].Status == model.ReflexRuleRunSucceeded && day2Runs[1].NotificationSent
	})
	if len(day2Runs) != 2 {
		t.Fatalf("Day 2 expected 2 total runs, got %d (%+v)", len(day2Runs), day2Runs)
	}
	day2Sum := decodeSummaryMap(t, day2Runs[1].Summary)
	if day2Sum.TotalMatched != 2 || day2Sum.Groups["测试失败"] != 1 || day2Sum.Groups["未知"] != 1 {
		t.Fatalf("Day 2 rolling window expected 2 matched (测试失败=1, 未知=1), got %+v", day2Sum)
	}
	waitForCondition(t, 2*time.Second, "Day 2 notification event received", func() bool {
		return len(getNotifs3()) >= 1
	})
	stopCollect3()
	if len(getNotifs3()) != 1 {
		t.Fatalf("Day 2 expected exactly 1 notification event, got %d", len(getNotifs3()))
	}

	// 11. Immediate revocation -> Day 3 08:00 MUST NOT execute or notify, even across Core restart!
	revokedRule, revErr := eng3.RevokeReflexRule(owner, ruleID, "GV-08 owner revoked rule")
	if revErr != nil || revokedRule.Status != model.ReflexRuleRevoked {
		t.Fatalf("RevokeReflexRule: status=%s err=%v", revokedRule.Status, revErr)
	}
	if err := eng3.Close(); err != nil {
		t.Fatalf("eng3.Close: %v", err)
	}
	eng3 = nil

	eng4 := startModelFreeEngine()
	defer func() { _ = eng4.Close() }()
	getNotifs4, stopCollect4 := startNotifCollector(eng4)

	clk.Set(day3Fire.Add(10 * time.Second))
	eng4.runSchedulerTick(ctx)
	stopCollect4()
	if len(getNotifs4()) != 0 {
		t.Fatalf("revoked rule emitted %d notifications on Day 3", len(getNotifs4()))
	}
	if finalRuns, _ := eng4.store.ListReflexRuleRuns(ruleID); len(finalRuns) != 2 {
		t.Fatalf("revoked rule unexpectedly executed on Day 3: runs=%d", len(finalRuns))
	}
	// Historical verified snapshot remains readable while authorized even after reflex revocation!
	histReplay, repErr := eng4.ReplayHistoricalGeneratedView(owner, srcKey, mainSeg)
	if repErr != nil || histReplay.QueryExecuted || histReplay.ModelTurns != 0 || len(histReplay.Resolved.Snapshot.ProjectedRows) != 3 {
		t.Fatalf("historical snapshot should stay readable after reflex revocation: res=%+v err=%v", histReplay, repErr)
	}
	if modelFreeACP.starts.Load() != 0 {
		t.Fatalf("expected 0 ACP starts across entire model-free lifecycle, got %d", modelFreeACP.starts.Load())
	}
}
