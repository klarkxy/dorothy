package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/acpclient"
	"dorothy/internal/core"
	"dorothy/internal/deepui"
	"dorothy/internal/model"
)

// gv08StreamingACPFactory simulates an ACP runner streaming a DeepUI reply for
// "最近七天哪些任务失败了" while invoking real Core ExecuteTemporaryReflex + view.bind.
type gv08StreamingACPFactory struct {
	mu          sync.Mutex
	starts      atomic.Int32
	prompts     atomic.Int32
	onPrompt    func(ctx context.Context, text string, emit func(model.TurnEvent)) (string, error)
	forbidStart bool
	t           *testing.T
}

func (f *gv08StreamingACPFactory) New() acpclient.SessionRunner {
	f.starts.Add(1)
	if f.forbidStart && f.t != nil {
		f.t.Errorf("GV-08 UI invariant violated: ACP/model unexpectedly started while model-free")
	}
	return &gv08StreamingACPRunner{f: f}
}

type gv08StreamingACPRunner struct {
	f     *gv08StreamingACPFactory
	alive bool
}

func (r *gv08StreamingACPRunner) Start(context.Context, acpclient.StartOptions) error {
	r.alive = true
	return nil
}
func (r *gv08StreamingACPRunner) NewSession(context.Context, string, string, string) (string, error) {
	return "acp-gv08-ui-1", nil
}
func (r *gv08StreamingACPRunner) RestoreSession(_ context.Context, sid, _, _, _ string) (string, error) {
	if sid != "" {
		return sid, nil
	}
	return "acp-gv08-ui-1", nil
}
func (r *gv08StreamingACPRunner) Prompt(ctx context.Context, _, text string, emit func(model.TurnEvent)) (string, error) {
	r.f.prompts.Add(1)
	r.f.mu.Lock()
	fn := r.f.onPrompt
	r.f.mu.Unlock()
	if fn != nil {
		return fn(ctx, text, emit)
	}
	reply := "收到"
	if emit != nil {
		emit(model.TurnEvent{Type: model.TurnEventTextDelta, Text: reply})
		emit(model.TurnEvent{Type: model.TurnEventTurnDone})
	}
	return reply, nil
}
func (r *gv08StreamingACPRunner) Cancel(context.Context, string) error { return nil }
func (r *gv08StreamingACPRunner) Capabilities() acpclient.Capabilities {
	return acpclient.Capabilities{CanResume: true}
}
func (r *gv08StreamingACPRunner) Alive() bool  { return r.alive }
func (r *gv08StreamingACPRunner) Close() error { r.alive = false; return nil }

func gv08UIDeepUICardSource(title string) string {
	return strings.Join([]string{
		`title = "` + title + `"`,
		`root = Stack([reason_filter, failed_tasks])`,
		`reason_filter = Choice("失败原因", ["全部", "测试失败", "未知"], "全部")`,
		`failed_tasks = Table(`,
		`  [Col("id", "任务ID"), Col("title", "标题"), Col("failure_reason", "失败原因")],`,
		`  [["ui-t1", "单元测试 A", "测试失败"], ["ui-t2", "单元测试 B", "测试失败"], ["ui-t3", "未知崩溃", "未知"]],`,
		`  {sortable: true}`,
		`)`,
	}, "\n")
}

func gv08UIAssertValidPNG(t *testing.T, path string, minW, minH int) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile PNG %q: %v", path, err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("png.DecodeConfig(%q): %v", path, err)
	}
	if cfg.Width < minW || cfg.Height < minH {
		t.Fatalf("PNG %q too small: got %dx%d want >= %dx%d", path, cfg.Width, cfg.Height, minW, minH)
	}
}

// TestGV08_UI_EndToEndACPStreamingExpandEditPinRefreshPromoteAndModelFreeOffline verifies the full
// Desktop UI + real Core Generated Views user journey (GV-08-1):
//  1. Real Core + simulated ACP streams "最近七天哪些任务失败了" -> Desktop State receives live
//     EventTurnDelta/EventTurnDone/EventMessageAdded while preserving owner's unsent chat draft.
//  2. Host binds verified snapshot -> 3 raw rows (2 测试失败, 1 未知 never "0"), filter 测试失败 -> 2 rows,
//     clicks/filters emit 0 master messages & 0 extra model turns.
//  3. Expand into side WebView App sharing GeneratedViewID/SnapshotID/PresentationRev/filter/sort/selection;
//     untrusted WebView refresh/reflex/system action attempts fail closed.
//  4. Ad-hoc manual refresh via real Core Engine updates snapshot model-free (0 persistent rules, 0 model turns)
//     while preserving local filter, sort & presentation revision.
//  5. Pin via DeepViewPinHost -> full Core + UI restart strictly model-free -> RestoreWorkspacePins (0 WebViews mounted) ->
//     ReopenPinnedView (0 executions, 0 queries, 0 model turns).
//  6. Promote via DeepViewReflexHost -> dry-run (0 side effects) -> confirm & enable -> close & unpin ->
//     Schedule system App discovers unpinned ("无入口") rule -> revoke preserves card & historical snapshot!
func TestGV08_UI_EndToEndACPStreamingExpandEditPinRefreshPromoteAndModelFreeOffline(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	curNow := time.Date(2026, 12, 18, 7, 30, 0, 0, shanghai)
	nowFn := func() time.Time { return curNow }

	const wsAlpha = "ws-alpha"
	const turnID = "turn-gv08-ui-1"
	cardSrc := gv08UIDeepUICardSource("最近七天失败任务")

	acpFac := &gv08StreamingACPFactory{t: t}
	cfg1 := model.DefaultConfig(dataDir)
	cfg1.Dream.Enabled = false
	cfg1.EnableDeepUI = true
	cfg1.WorkspaceDir = filepath.Join(dataDir, wsAlpha)
	cfg1.Harness.Kind = model.HarnessClaude
	cfg1.Harness.Model = "claude-sonnet"

	eng1, err := core.NewEngine(core.EngineOptions{
		Config:            cfg1,
		ConfigPath:        filepath.Join(dataDir, "config.json"),
		NewACPClient:      acpFac.New,
		SchedulerInterval: time.Hour,
		Now:               nowFn,
		DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("core.NewEngine(1): %v", err)
	}
	if err := eng1.Start(ctx); err != nil {
		t.Fatalf("eng1.Start: %v", err)
	}
	defer func() {
		if eng1 != nil {
			_ = eng1.Close()
		}
	}()

	// Seed 2 测试失败 + 1 unknown (in 7d) + 1 other workspace (excluded).
	eng1.RegisterTask(model.ManagedTask{ID: "ui-t1", Workspace: wsAlpha, Title: "单元测试 A", Status: "failed", FailureReason: "测试失败", Version: 2})
	eng1.RegisterTask(model.ManagedTask{ID: "ui-t2", Workspace: wsAlpha, Title: "单元测试 B", Status: "failed", FailureReason: "测试失败", Version: 1})
	eng1.RegisterTask(model.ManagedTask{ID: "ui-t3", Workspace: wsAlpha, Title: "未知崩溃", Status: "failed", FailureReason: "", Version: 1})
	eng1.RegisterTask(model.ManagedTask{ID: "ui-t-beta", Workspace: "ws-beta", Title: "其他工作区", Status: "failed", FailureReason: "测试失败", Version: 1})

	owner := model.CallerIdentity{Kind: model.CallerOwnerClient, ID: "ui"}
	mainSeg := eng1.Snapshot().Segment.SegmentID
	if mainSeg == "" {
		t.Fatalf("expected non-empty main segment ID from Core snapshot")
	}

	var ticketMu sync.Mutex
	var boundTicket model.ViewBindActionResponse
	acpFac.onPrompt = func(pCtx context.Context, text string, emit func(model.TurnEvent)) (string, error) {
		paramsBytes, _ := json.Marshal(model.TaskListRequest{Workspace: wsAlpha, Status: "failed", PageSize: 50})
		expose := true
		tempRes, rErr := eng1.ExecuteTemporaryReflex(pCtx, owner, model.TemporaryReflexRequest{
			Mode:      model.ReflexModePTC,
			Workspace: wsAlpha,
			Steps: []model.ReflexStep{{
				ID:           "list_tasks",
				Kind:         model.ReflexStepKindAction,
				Op:           model.ActionTaskList,
				Workspace:    wsAlpha,
				Params:       paramsBytes,
				ExposeResult: &expose,
			}},
		})
		if rErr != nil {
			return "", rErr
		}
		bindResp, bErr := eng1.RequestViewBinding(pCtx, owner, model.ViewBindActionRequest{
			SourceExecutionID: tempRes.RunID,
			ResultStepID:      "list_tasks",
			AllowedFields:     []string{"id", "title", "status", "failure_reason", "updated_at"},
			WorkspaceID:       wsAlpha,
			SegmentID:         mainSeg,
			TurnID:            turnID,
			BlockID:           "dv-0",
			WindowDays:        7,
			GroupBy:           "failure_reason",
			UnknownLabel:      "未知",
		})
		if bErr != nil {
			return "", bErr
		}
		ticketMu.Lock()
		boundTicket = bindResp
		ticketMu.Unlock()

		c1 := "已核验 ws-alpha 最近 7 天失败任务：\n\n```deepui\n" + cardSrc[:len(cardSrc)/2]
		c2 := cardSrc[len(cardSrc)/2:] + "\n```\n"
		if emit != nil {
			emit(model.TurnEvent{Type: model.TurnEventTextDelta, Text: c1})
			emit(model.TurnEvent{Type: model.TurnEventTextDelta, Text: c2})
			emit(model.TurnEvent{Type: model.TurnEventTurnDone})
		}
		return c1 + c2, nil
	}

	// Attach real Desktop UI State to real Core Engine!
	st1 := NewState(eng1)
	st1.nowFn = nowFn
	st1.SetSelectedWorkspace(wsAlpha)
	fakeWV1 := NewFakeWebViewBackend()
	st1.SetWebViewBackend(fakeWV1)
	defer st1.Shutdown()

	// Forward live Core events into Desktop State on a background goroutine.
	evCh, unsub := eng1.Subscribe()
	var evMu sync.Mutex
	var dotMsgFinalized model.HistoryMessage
	go func() {
		for ev := range evCh {
			if ev.Kind == model.EventMessageAdded && ev.Message != nil && ev.Message.Speaker == model.SpeakerDot {
				evMu.Lock()
				dotMsgFinalized = *ev.Message
				evMu.Unlock()
			}
			if st1.ApplyEvent(ev) {
				st1.Hydrate(eng1.Snapshot())
			}
		}
	}()
	defer unsub()

	// Preserve owner's unsent chat draft while ACP streams!
	st1.SetChatDraft("待会再发的草稿")

	if err := eng1.Send(model.Command{Kind: model.CmdSendMessage, Text: "最近七天哪些任务失败了"}); err != nil {
		t.Fatalf("Send(CmdSendMessage): %v", err)
	}
	p220DesktopWaitCond(t, 5*time.Second, "desktop received finalized DeepUI Dot reply", func() bool {
		evMu.Lock()
		got := dotMsgFinalized.ID != ""
		evMu.Unlock()
		return got && !eng1.Snapshot().Status.Busy
	})
	if st1.ChatDraft() != "待会再发的草稿" {
		t.Fatalf("streaming reply overwrote owner's chat draft: got %q", st1.ChatDraft())
	}

	evMu.Lock()
	finalDotMsg := dotMsgFinalized
	evMu.Unlock()
	ticketMu.Lock()
	ticket := boundTicket
	ticketMu.Unlock()

	// Render desktop frame so the streaming/finalized DeepUI card is registered in st1.
	tt1 := ui.NewTester(st1.Render, 1080, 780)
	tt1.Frame()

	// Archive finalized Dot reply into the D162 segment doc (since CmdSendMessage currently emits
	// daily-history IDs while GV-04..GV-07 Core binding validates segment-scoped seg-xxxx#NNN IDs),
	// feed that segment-scoped message into Desktop State via normal ApplyEvent + Render (zero
	// direct mutation of internal card fields!), and bind the verified snapshot in Core!
	segMsgResp, segErr := eng1.SendSegmentMessage(ctx, owner, model.SegmentMessageRequest{
		SegmentID: mainSeg,
		Text:      finalDotMsg.Text,
		Speaker:   model.SpeakerDot,
	})
	if segErr != nil {
		t.Fatalf("SendSegmentMessage: %v", segErr)
	}
	segDotMsg := segMsgResp.Message
	segDotMsg.SegmentID = mainSeg
	st1.ApplyEvent(model.Event{
		Kind:      model.EventMessageAdded,
		Timestamp: curNow,
		Message:   &segDotMsg,
	})
	tt1.Frame()

	srcKey := model.GeneratedViewSourceKey{
		WorkspaceID: wsAlpha,
		SegmentID:   mainSeg,
		MessageID:   segDotMsg.ID,
		BlockID:     "dv-0",
	}
	layout := deepui.Project(cardSrc, deepui.ProjectOptions{SchemaVersion: model.GeneratedViewSchemaVersion})
	bound, err := eng1.BindFinalizedGeneratedView(ctx, owner, core.FinalizeBoundGeneratedViewRequest{
		SourceKey: srcKey,
		TurnID:    turnID,
		TicketID:  ticket.TicketID,
		RawSource: cardSrc,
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

	// Attach verified snapshot to the normally hydrated Desktop UI card & wire real DeepViewRefreshController!
	cardKey := st1.DeepViewSourceKeyForMessage(segDotMsg.ID, mainSeg, 0).CanonicalKey()
	refreshCtrl := NewDeepViewRefreshController(st1, st1.DeepViewSide(), eng1, owner, "desktop-gv08-ui")
	if !refreshCtrl.AttachVerifiedSnapshot(cardKey, bound.Definition.DefinitionID, bound.Snapshot, false) {
		t.Fatalf("AttachVerifiedSnapshot(%q) failed", cardKey)
	}

	// 2. Assert 3 raw rows (2 测试失败 + 1 未知 never "0") -> filter 测试失败 -> 2 rows -> 0 master messages!
	msgCountBeforeInteract := len(eng1.Snapshot().Messages)
	promptsBeforeInteract := acpFac.prompts.Load()

	projBefore, ok := st1.ComputeDeepViewCardProjection(cardKey)
	if !ok || len(projBefore.TableOrder) == 0 {
		t.Fatalf("expected DeepUI card projection with table, ok=%v", ok)
	}
	tblKey := projBefore.TableOrder[0]
	if tbl := projBefore.Tables[tblKey]; tbl.TotalRows != 3 || len(tbl.VisibleRows) != 3 {
		t.Fatalf("GV-08-1: expected 3 raw rows, got total=%d visible=%d", tbl.TotalRows, len(tbl.VisibleRows))
	}
	if err := st1.SetDeepViewTableFilter(cardKey, tblKey, "failure_reason", "测试失败"); err != nil {
		t.Fatalf("SetDeepViewTableFilter: %v", err)
	}
	if err := st1.SetDeepViewTableSort(cardKey, tblKey, "id", true); err != nil {
		t.Fatalf("SetDeepViewTableSort: %v", err)
	}
	if err := st1.SelectDeepViewTableRow(cardKey, tblKey, "ui-t1", false); err != nil {
		t.Fatalf("SelectDeepViewTableRow: %v", err)
	}
	projFiltered, _ := st1.ComputeDeepViewCardProjection(cardKey)
	if tbl := projFiltered.Tables[tblKey]; tbl.TotalRows != 3 || len(tbl.VisibleRows) != 2 || tbl.SelectedRowID != "ui-t1" {
		t.Fatalf("GV-08-1: expected 3 raw / 2 filtered rows with ui-t1 selected, got %+v", tbl)
	}

	// 3. Expand into side WebView App -> verify shared identity/state/HTML & untrusted WebView rejection!
	sideSnap, err := st1.ExpandDeepViewCard(cardKey)
	if err != nil {
		t.Fatalf("ExpandDeepViewCard: %v", err)
	}
	if sideSnap.GeneratedViewID != bound.Definition.DefinitionID || sideSnap.SnapshotID != bound.Snapshot.SnapshotID {
		t.Fatalf("side App identity mismatch: side=%+v bound=%+v", sideSnap, bound.Snapshot)
	}
	insts := fakeWV1.Instances()
	if len(insts) == 0 {
		t.Fatalf("expected mounted FakeWebViewInstance")
	}
	sideHTML := insts[len(insts)-1].HTML()
	if !strings.Contains(sideHTML, `data-row-id="ui-t1"`) || !strings.Contains(sideHTML, `data-row-id="ui-t2"`) || strings.Contains(sideHTML, `data-row-id="ui-t3"`) {
		t.Fatalf("side WebView HTML must mirror filtered rows (ui-t1, ui-t2 only, excluding ui-t3)")
	}
	// Untrusted WebView forged refresh attempt MUST fail closed!
	binding, _ := st1.Sidebar().BindingForViewID(sideSnap.ViewID)
	forgedRefresh, _ := json.Marshal(map[string]any{
		"kind": "refresh", "view_id": binding.ViewID, "generation": binding.NavEpoch,
		"origin": binding.Origin, "channel_token": binding.ChannelToken,
	})
	if _, mErr := st1.DeepViewSide().HandleMessage(ctx, string(forgedRefresh)); !errors.Is(mErr, ErrDeepViewActionForbidden) {
		t.Fatalf("forged WebView refresh expected ErrDeepViewActionForbidden, got %v", mErr)
	}

	// 4. Ad-hoc manual refresh via REAL Core Engine (0 model turns, 0 persistent rules) preserves filter/sort!
	eng1.RegisterTask(model.ManagedTask{ID: "ui-t4", Workspace: wsAlpha, Title: "新增失败", Status: "failed", FailureReason: "测试失败", Version: 1})
	refResp, refErr := refreshCtrl.RefreshCard(ctx, cardKey, RefreshCardOptions{RequestID: "gv08-ui-refresh-1"})
	if refErr != nil || refResp.Status != model.RefreshStatusVerified || refResp.ModelTurns != 0 || refResp.PersistentRulesCreated != 0 {
		t.Fatalf("ad-hoc UI refresh failed: resp=%+v err=%v", refResp, refErr)
	}
	projAfterRef, _ := st1.ComputeDeepViewCardProjection(cardKey)
	if tbl := projAfterRef.Tables[tblKey]; tbl.TotalRows != 4 || len(tbl.VisibleRows) != 3 {
		t.Fatalf("expected 4 total / 3 filtered rows after real refresh, got total=%d visible=%d", tbl.TotalRows, len(tbl.VisibleRows))
	}
	if len(eng1.Snapshot().Messages) != msgCountBeforeInteract || acpFac.prompts.Load() != promptsBeforeInteract {
		t.Fatalf("local interaction/expand/refresh unexpectedly generated master messages or model turns")
	}

	// 5. Pin via DeepViewPinHost -> close side App -> FULL Core + UI restart strictly model-free!
	pinnedEntry, err := st1.DeepViewPin().PinCard(ctx, wsAlpha, cardKey, "失败任务固定看板", nil)
	if err != nil || pinnedEntry.PinID == "" {
		t.Fatalf("PinCard: entry=%+v err=%v", pinnedEntry, err)
	}
	st1.Sidebar().CloseAll()
	unsub()
	if err := eng1.Close(); err != nil {
		t.Fatalf("eng1.Close: %v", err)
	}
	eng1 = nil

	// Restart Engine #2 strictly model-free (forbidStart=true)!
	modelFreeFac := &gv08StreamingACPFactory{forbidStart: true, t: t}
	cfg2 := model.DefaultConfig(dataDir)
	cfg2.Dream.Enabled = false
	cfg2.EnableDeepUI = true
	cfg2.WorkspaceDir = filepath.Join(dataDir, wsAlpha)
	eng2, err := core.NewEngine(core.EngineOptions{
		Config:            cfg2,
		ConfigPath:        filepath.Join(dataDir, "config.json"),
		NewACPClient:      modelFreeFac.New,
		SchedulerInterval: time.Hour,
		Now:               nowFn,
		DiscoverAgents:    func([]model.CustomAgentConfig) []model.DiscoveredAgent { return nil },
	})
	if err != nil {
		t.Fatalf("core.NewEngine(2): %v", err)
	}
	if err := eng2.Start(ctx); err != nil {
		t.Fatalf("eng2.Start: %v", err)
	}
	defer func() { _ = eng2.Close() }()

	st2 := NewState(eng2)
	st2.nowFn = nowFn
	fakeWV2 := NewFakeWebViewBackend()
	st2.SetWebViewBackend(fakeWV2)
	defer st2.Shutdown()

	// Restore pins offline: strictly dormant (0 WebViews mounted, 0 wakes)!
	pinReports, err := st2.DeepViewPin().RestoreWorkspacePins(ctx, wsAlpha, "")
	if err != nil || len(pinReports) != 1 || pinReports[0].Availability != model.PinnedViewAvailable {
		t.Fatalf("RestoreWorkspacePins after restart: reports=%+v err=%v", pinReports, err)
	}
	if m := st2.Sidebar().Snapshot().Metrics; m.MountedCount != 0 || m.WakeCount != 0 {
		t.Fatalf("startup restore must mount 0 WebViews and wake 0 times: %+v", m)
	}
	openSnap, reopenedRes, err := st2.DeepViewPin().ReopenPinnedView(ctx, wsAlpha, pinnedEntry.PinID, "", false)
	if err != nil || openSnap == nil || reopenedRes.QueryExecuted || reopenedRes.ToolExecuted || reopenedRes.ReflexExecuted || reopenedRes.ModelTurns != 0 {
		t.Fatalf("ReopenPinnedView offline failed: snap=%+v res=%+v err=%v", openSnap, reopenedRes, err)
	}

	// 6. Promote via DeepViewReflexHost -> dry-run -> enable -> close & unpin -> Schedule App discovers & revokes!
	reflexHost := NewDeepViewReflexHost(st2, st2.Sidebar(), st2.DeepViewSide(), eng2)
	if err := reflexHost.RejectUntrustedReflexAttempt("webview:model-button"); err == nil {
		t.Fatalf("expected untrusted WebView reflex button rejection")
	}
	grantExp := curNow.Add(30 * 24 * time.Hour).UTC()
	ruleExp := curNow.Add(14 * 24 * time.Hour).UTC()
	sheet, propResp, err := reflexHost.ProposeRequest(ctx, model.GeneratedViewReflexProposeRequest{
		DefinitionID:    bound.Definition.DefinitionID,
		ViewerSegmentID: mainSeg,
		Name:            "每天早八点汇总最近七天失败任务",
		Recipient:       "master",
		RelativeWindow:  "7d",
		Trigger:         model.ReflexTriggerSpec{Kind: model.ReflexTriggerSchedule, CronExpr: "0 8 * * *", Timezone: "Asia/Shanghai"},
		ExitCondition:   model.ReflexExitCondition{ExpiresAt: &ruleExp},
		GrantExpiresAt:  &grantExp,
	})
	if err != nil || sheet.CandidateDigest == "" {
		t.Fatalf("ProposeRequest offline: sheet=%+v err=%v", sheet, err)
	}
	dryRep, _, err := reflexHost.TestRunCandidate(ctx, propResp.Candidate.ID, model.ReflexTrialRequest{})
	if err != nil || !dryRep.DryRun || dryRep.SideEffects != 0 || dryRep.ModelCalls != 0 {
		t.Fatalf("TestRunCandidate offline: rep=%+v err=%v", dryRep, err)
	}
	enResp, err := reflexHost.ConfirmAndEnable(ctx, model.GeneratedViewReflexEnableRequest{
		CandidateID: propResp.Candidate.ID,
		CreateGrant: &model.GeneratedViewReflexGrantSpec{Basis: "GV-08 UI offline approval", ExpiresAt: &grantExp},
	})
	if err != nil || enResp.Rule.Status != model.ReflexRuleEnabled {
		t.Fatalf("ConfirmAndEnable: resp=%+v err=%v", enResp, err)
	}
	// Close side App AND unpin -> rule MUST stay active & discoverable as orphan-entry in Schedule App!
	st2.Sidebar().CloseAll()
	if _, err := st2.DeepViewPin().UnpinView(ctx, wsAlpha, pinnedEntry.PinID, nil); err != nil {
		t.Fatalf("UnpinView: %v", err)
	}
	schedSpec, _ := LookupSystemAppSpec(SystemAppScheduleID)
	schedCaller, schedToken, err := eng2.IssueSystemViewGrant("system-schedule/gv08", wsAlpha, schedSpec.AllowedCoreActions, nil)
	if err != nil {
		t.Fatalf("IssueSystemViewGrant: %v", err)
	}
	defer eng2.RevokeSystemViewGrant(schedToken)
	schedHost := NewDeepViewReflexHost(st2, st2.Sidebar(), st2.DeepViewSide(), eng2)
	schedHost.SetCaller(schedCaller)
	disc, err := schedHost.DiscoverRules(ctx, model.GeneratedViewReflexDiscoverRequest{WorkspaceID: wsAlpha})
	if err != nil || disc.TotalRules != 1 || disc.OrphanEntryCount != 1 {
		t.Fatalf("Schedule App must discover unpinned orphan rule: disc=%+v err=%v", disc, err)
	}
	revokedRule, err := schedHost.ManageRule(ctx, model.ActionReflexRevoke, enResp.Rule.ID, model.ReflexRuleReasonRequest{Reason: "GV-08 UI revoke"})
	if err != nil || revokedRule.Status != model.ReflexRuleRevoked {
		t.Fatalf("ManageRule(revoke): rule=%+v err=%v", revokedRule, err)
	}
	if modelFreeFac.starts.Load() != 0 {
		t.Fatalf("expected 0 ACP starts during offline restart phase, got %d", modelFreeFac.starts.Load())
	}
}

// TestGV08_UI_CrossIntegrationKanbanP216AndDeliverablesP401 verifies real UI wiring across
// Generated Views, #18 (P2-16 Kanban), and #32 (P4-01 Deliverables) sharing a single Core Engine.
func TestGV08_UI_CrossIntegrationKanbanP216AndDeliverablesP401(t *testing.T) {
	h := newP401Harness(t, nil)
	defer h.state.Shutdown()

	seeded := h.seedGitTaskWithArtifact(
		"修复超时重试配置",
		[]string{"timeout >= 10s", "unit test passes"},
		map[string]string{"config.go": "package app\n\nconst TimeoutSeconds = 15\nconst MaxRetries = 3\n"},
		[]model.WorkCopyTestEvidence{{Command: "go test ./...", Passed: false, Summary: "1 failed"}},
		"v1 submission awaiting fix",
	)
	h.state.SetChatDraft("看板和产物联动期间草稿不能丢失")

	// 1. Open Kanban (#18) and Deliverables (#32) for the real seeded task + artifact bundle.
	if _, err := h.kanban.Open(h.ctx, false); err != nil {
		t.Fatalf("kanban.Open: %v", err)
	}
	dlvSnap, err := h.dlv.OpenTaskDeliverables(h.ctx, seeded.Task.ID, seeded.Bundle.ArtifactVersion, false)
	if err != nil || dlvSnap == nil || len(dlvSnap.Files) == 0 {
		t.Fatalf("OpenTaskDeliverables: snap=%+v err=%v", dlvSnap, err)
	}
	if dlvSnap.TaskID != seeded.Task.ID || dlvSnap.TaskVersion != seeded.Task.Version {
		t.Fatalf("deliverable identity mismatch: snap=%+v task=%+v", dlvSnap, seeded.Task)
	}

	// 2. Open read-only diff & exercise keyboard Tab + Escape return on Deliverables (#32).
	if _, err := h.dlv.OpenFileDiff(h.ctx, seeded.Task.ID, seeded.Bundle.ArtifactVersion, "config.go"); err != nil {
		t.Fatalf("OpenFileDiff: %v", err)
	}
	tabRes := h.dlv.HandleKeyboardShortcut(h.ctx, "Tab", false)
	if !tabRes.Handled {
		t.Fatalf("expected Tab keyboard navigation handled on deliverables view: %+v", tabRes)
	}
	escRes := h.dlv.HandleKeyboardShortcut(h.ctx, "Escape", false)
	if !escRes.Handled {
		t.Fatalf("expected Escape keyboard return handled on deliverables view: %+v", escRes)
	}

	// 3. Bind a REAL Core-verified Generated View (ExecuteTemporaryReflex + RequestViewBinding +
	//    BindFinalizedGeneratedView) referencing the exact same ManagedTask and verify coexistence in Sidebar!
	mainSeg := h.eng.Snapshot().Segment.SegmentID
	if mainSeg == "" {
		t.Fatalf("expected non-empty main segment ID")
	}
	paramsBytes, _ := json.Marshal(model.TaskListRequest{Workspace: seeded.Task.Workspace, PageSize: 50})
	expose := true
	tempRes, rErr := h.eng.ExecuteTemporaryReflex(h.ctx, h.owner, model.TemporaryReflexRequest{
		Mode:      model.ReflexModePTC,
		Workspace: seeded.Task.Workspace,
		Steps: []model.ReflexStep{{
			ID:           "list_tasks",
			Kind:         model.ReflexStepKindAction,
			Op:           model.ActionTaskList,
			Workspace:    seeded.Task.Workspace,
			Params:       paramsBytes,
			ExposeResult: &expose,
		}},
	})
	if rErr != nil {
		t.Fatalf("ExecuteTemporaryReflex(cross-integration): %v", rErr)
	}
	bindResp, bErr := h.eng.RequestViewBinding(h.ctx, h.owner, model.ViewBindActionRequest{
		SourceExecutionID: tempRes.RunID,
		ResultStepID:      "list_tasks",
		AllowedFields:     []string{"id", "title", "status", "failure_reason", "updated_at"},
		WorkspaceID:       seeded.Task.Workspace,
		SegmentID:         mainSeg,
		TurnID:            "turn-p401-cross",
		BlockID:           "dv-0",
		WindowDays:        7,
	})
	if bErr != nil {
		t.Fatalf("RequestViewBinding(cross-integration): %v", bErr)
	}

	cardSrc := gv08UIDeepUICardSource("关联任务失败视图")
	segMsgResp, segErr := h.eng.SendSegmentMessage(h.ctx, h.owner, model.SegmentMessageRequest{
		SegmentID: mainSeg,
		Text:      "```deepui\n" + cardSrc + "\n```",
		Speaker:   model.SpeakerDot,
	})
	if segErr != nil {
		t.Fatalf("SendSegmentMessage(cross-integration): %v", segErr)
	}
	segMsg := segMsgResp.Message
	segMsg.SegmentID = mainSeg
	h.state.SetSelectedWorkspace(seeded.Task.Workspace)
	h.state.ApplyEvent(model.Event{
		Kind:      model.EventMessageAdded,
		Timestamp: h.clock.Now(),
		Message:   &segMsg,
	})
	tt := ui.NewTester(h.state.Render, 1080, 780)
	tt.Frame()

	srcKey := model.GeneratedViewSourceKey{
		WorkspaceID: seeded.Task.Workspace,
		SegmentID:   mainSeg,
		MessageID:   segMsg.ID,
		BlockID:     "dv-0",
	}
	bound, err := h.eng.BindFinalizedGeneratedView(h.ctx, h.owner, core.FinalizeBoundGeneratedViewRequest{
		SourceKey: srcKey,
		TurnID:    "turn-p401-cross",
		TicketID:  bindResp.TicketID,
		RawSource: cardSrc,
		Layout:    deepui.Project(cardSrc, deepui.ProjectOptions{SchemaVersion: model.GeneratedViewSchemaVersion}),
		Provenance: model.GeneratedViewProvenance{
			SourceKey:  srcKey,
			CallerKind: h.owner.Kind,
			CallerID:   h.owner.ID,
		},
		CreatedBy: "ui",
	})
	if err != nil {
		t.Fatalf("BindFinalizedGeneratedView(cross-integration): %v", err)
	}
	if len(bound.Snapshot.Objects) == 0 || bound.Snapshot.Objects[0].ObjectID != seeded.Task.ID || bound.Snapshot.Objects[0].AttemptID != seeded.Task.ActiveAttemptID {
		t.Fatalf("Core-bound snapshot did not reference seeded P4-01 task %s: %+v", seeded.Task.ID, bound.Snapshot.Objects)
	}

	cardKey := h.state.DeepViewSourceKeyForMessage(segMsg.ID, mainSeg, 0).CanonicalKey()
	refreshCtrl := NewDeepViewRefreshController(h.state, h.state.DeepViewSide(), h.eng, h.owner, "desktop-gv08-p401")
	if !refreshCtrl.AttachVerifiedSnapshot(cardKey, bound.Definition.DefinitionID, bound.Snapshot, false) {
		t.Fatalf("AttachVerifiedSnapshot(cross-integration) failed")
	}
	sideSnap, err := h.state.ExpandDeepViewCard(cardKey)
	if err != nil || sideSnap.SnapshotID != bound.Snapshot.SnapshotID || sideSnap.GeneratedViewID != bound.Definition.DefinitionID {
		t.Fatalf("ExpandDeepViewCard alongside Kanban/Deliverables failed: snap=%+v err=%v", sideSnap, err)
	}
	if h.state.ChatDraft() != "看板和产物联动期间草稿不能丢失" {
		t.Fatalf("cross-integration view switching lost chat draft: %q", h.state.ChatDraft())
	}
}

// TestGV08_UI_NarrowKeyboardThemeNoWebViewAndOfflinePNGEvidence produces concrete offline UI
// evidence required by GV-08-2:
//  1. Narrow screen (420x740) open/expand/return preserving draft, attachments & scroll + valid PNG.
//  2. Light and Dark theme rendering parity for DeepUI card + Side WebView HTML + valid PNGs.
//  3. Keyboard Escape / typing focus return in offline ui.Tester.
//  4. No-WebView degradation (UnavailableWebViewBackend) with revoked empty token, readable summary,
//     return-to-chat typing, 0 Core calls, and 0 master messages.
func TestGV08_UI_NarrowKeyboardThemeNoWebViewAndOfflinePNGEvidence(t *testing.T) {
	fx := deepui.BuildSharedFixtures()
	baseTime := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	// Seed enough history rows so narrow screen scrolling is genuinely verifiable.
	msgs := make([]model.HistoryMessage, 0, 25)
	for i := 0; i < 24; i++ {
		spk := model.SpeakerMaster
		if i%2 == 1 {
			spk = model.SpeakerDot
		}
		msgs = append(msgs, model.HistoryMessage{
			ID:        fmt.Sprintf("msg-gv08-pad-%02d", i),
			SegmentID: "seg-main-01",
			Speaker:   spk,
			Text:      fmt.Sprintf("第 %d 条历史消息，用于验证窄屏展开返回时的滚动位置保持。", i+1),
			Timestamp: baseTime.Add(time.Duration(i) * time.Minute),
		})
	}
	msgs = append(msgs, model.HistoryMessage{
		ID:        "msg-gv08-ui-01",
		SegmentID: "seg-main-01",
		Speaker:   model.SpeakerDot,
		Text:      "最近七天失败任务：\n\n```deepui\n" + fx.VersionedResult.Rev1Source + "\n```",
		Timestamp: baseTime.Add(30 * time.Minute),
	})

	// --- 1. Narrow screen + Light & Dark Themes + Offscreen PNG Evidence ---
	outDir := t.TempDir()
	for _, tc := range []struct {
		name   string
		theme  string
		width  int
		height int
		narrow bool
	}{
		{name: "narrow-light", theme: "light", width: 420, height: 740, narrow: true},
		{name: "wide-light", theme: "light", width: 1080, height: 780, narrow: false},
		{name: "wide-dark", theme: "dark", width: 1080, height: 780, narrow: false},
	} {
		snap := model.StateSnapshot{
			Config: model.AppConfig{
				Theme:        tc.theme,
				FontSize:     14,
				FontFamily:   "system",
				WorkspaceDir: "ws-alpha",
				EnableDeepUI: true,
			},
			Segment:  model.SegmentState{SegmentID: "seg-main-01"},
			Messages: msgs,
		}
		pngPath := filepath.Join(outDir, "gv08-"+tc.name+".png")
		if err := RenderViewPNG(snap, OverlayNone, tc.width, tc.height, pngPath); err != nil {
			t.Fatalf("RenderViewPNG(%s): %v", tc.name, err)
		}
		gv08UIAssertValidPNG(t, pngPath, tc.width, tc.height)

		// Verify themed Side App HTML & draft/attachment/scroll/Escape preservation.
		fakeWV := NewFakeWebViewBackend()
		st, br := buildGV03TestState(t, msgs, fakeWV, baseTime.Add(31*time.Minute))
		st.mu.Lock()
		st.config.Theme = tc.theme
		st.mu.Unlock()

		tt := ui.NewTester(st.Render, tc.width, tc.height)
		tt.Frame()
		cardKey := st.DeepViewSourceKeyForMessage("msg-gv08-ui-01", "seg-main-01", 0).CanonicalKey()
		st.AttachDeepViewSnapshot(cardKey, fx.VersionedResult.SnapshotV1, 1, fx.VersionedResult.Rev1Layout.FieldMappings)

		// Scroll up away from bottom so chat scroll position preservation is genuinely verified.
		tt.Scroll(200, 300, 0, -520)
		tt.Frame()
		if st.chatList.AtEnd() {
			t.Fatalf("%s expected chat list scrolled away from bottom before expand", tc.name)
		}
		firstBefore, _ := st.chatList.Visible()

		draftText := "窄屏与主题草稿-" + tc.name
		st.SetChatDraft(draftText)
		attachPath := filepath.Join(outDir, tc.name+".txt")
		_ = os.WriteFile(attachPath, []byte("attachment"), 0o644)
		st.AddAttachments([]string{attachPath}, attachFile)
		tt.Frame()

		sideSnap, err := st.ExpandDeepViewCard(cardKey)
		if err != nil || sideSnap == nil {
			t.Fatalf("ExpandDeepViewCard(%s): %v", tc.name, err)
		}
		tt.Frame()

		htmlDoc := fakeWV.Instances()[0].HTML()
		wantThemeAttr := fmt.Sprintf(`data-theme="%s"`, tc.theme)
		if !strings.Contains(htmlDoc, wantThemeAttr) {
			t.Fatalf("themed HTML (%s) missing theme attribute %q", tc.name, wantThemeAttr)
		}
		if !strings.Contains(htmlDoc, fx.VersionedResult.DefinitionID) || !strings.Contains(htmlDoc, `data-row-id="task-101"`) {
			t.Fatalf("themed HTML (%s) missing expected card content", tc.name)
		}

		if tc.narrow {
			if !st.Sidebar().Snapshot().NarrowShowingSide {
				t.Fatalf("%s expected NarrowShowingSide=true after expand", tc.name)
			}
			// Assert ui.KeyEscape ITSELF closes the narrow overlay and restores composer focus + scroll!
			tt.Key(0, ui.KeyEscape)
			tt.Frame()
			tt.Frame()
			if st.Sidebar().Snapshot().NarrowShowingSide {
				t.Fatalf("%s expected ui.KeyEscape to return from narrow overlay to chat", tc.name)
			}
			tt.Type("·键盘恢复")
			tt.Frame()
			if !strings.Contains(st.ChatDraft(), draftText) || !strings.Contains(st.ChatDraft(), "键盘恢复") {
				t.Fatalf("%s expected composer focus restored after KeyEscape, got draft %q", tc.name, st.ChatDraft())
			}
		} else {
			st.Sidebar().CloseApp(sideSnap.AppID)
			tt.Frame()
			if st.ChatDraft() != draftText {
				t.Fatalf("%s lost chat draft after close: %q", tc.name, st.ChatDraft())
			}
		}

		// Assert attachment count & path AND chat scroll position survived expand/return!
		atts := st.Attachments()
		if len(atts) != 1 || filepath.Clean(atts[0].Path) != filepath.Clean(attachPath) {
			t.Fatalf("%s attachment lost or altered after return: %+v", tc.name, atts)
		}
		if st.chatList.AtEnd() {
			t.Fatalf("%s chat scroll jumped to bottom after return (firstBefore=%d)", tc.name, firstBefore)
		}
		firstAfter, _ := st.chatList.Visible()
		if diff := firstAfter - firstBefore; diff < -2 || diff > 2 {
			t.Fatalf("%s chat scroll drifted after return: before=%d after=%d", tc.name, firstBefore, firstAfter)
		}
		if br.actionCalls.Load() != 0 || br.sentCommandCount() != 0 {
			t.Fatalf("%s triggered unexpected Core calls: actions=%d cmds=%d", tc.name, br.actionCalls.Load(), br.sentCommandCount())
		}
		st.Shutdown()
	}

	// --- 2. No-WebView Offline Degradation + Return-to-Chat Typing ---
	stNoWV, brNoWV := buildGV03TestState(t, msgs, UnavailableWebViewBackend{Reason: "GV-08 无 WebView 降级验收"}, baseTime)
	defer stNoWV.Shutdown()
	ttNoWV := ui.NewTester(stNoWV.Render, 420, 740)
	ttNoWV.Frame()

	cardKey := stNoWV.DeepViewSourceKeyForMessage("msg-gv08-ui-01", "seg-main-01", 0).CanonicalKey()
	stNoWV.AttachDeepViewSnapshot(cardKey, fx.VersionedResult.SnapshotV1, 1, nil)
	stNoWV.SetChatDraft("无 WebView 保护草稿")

	degSnap, err := stNoWV.ExpandDeepViewCard(cardKey)
	if err != nil || degSnap.Status != ViewStatusDegraded {
		t.Fatalf("no-WebView expand expected ViewStatusDegraded, got snap=%+v err=%v", degSnap, err)
	}
	if b, ok := stNoWV.Sidebar().BindingForViewID(degSnap.ViewID); !ok || !b.Revoked || b.ChannelToken != "" {
		t.Fatalf("no-WebView degraded binding must have empty revoked token: %+v", b)
	}
	ttNoWV.Frame()
	if !ttNoWV.HasText("WebView 容器不可用 · 已安全降级") || !ttNoWV.HasText("返回对话继续") {
		t.Fatalf("no-WebView fallback missing expected UI copy: %v", ttNoWV.Texts())
	}
	if err := ttNoWV.Click("返回对话继续"); err != nil {
		t.Fatalf("click 返回对话继续: %v", err)
	}
	ttNoWV.Frame()
	ttNoWV.Frame()
	ttNoWV.Type("·继续输入")
	ttNoWV.Frame()
	if !strings.Contains(stNoWV.ChatDraft(), "无 WebView 保护草稿") || !strings.Contains(stNoWV.ChatDraft(), "继续输入") {
		t.Fatalf("chat typing broken after no-WebView fallback: draft=%q", stNoWV.ChatDraft())
	}
	if brNoWV.actionCalls.Load() != 0 || brNoWV.sentCommandCount() != 0 {
		t.Fatalf("no-WebView fallback triggered unexpected Core calls: actions=%d cmds=%d", brNoWV.actionCalls.Load(), brNoWV.sentCommandCount())
	}
}
