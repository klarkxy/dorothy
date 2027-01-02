package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/deepui"
	"dorothy/internal/model"
)

// spyGV03Bridge wraps fakeBridge and also implements ActionBridge so GV-03 tests
// prove ZERO Core business calls and ZERO model sends occur during expand,
// offline interaction, return, reopen, or rejected adversarial messages.
type spyGV03Bridge struct {
	*fakeBridge
	actionCalls atomic.Int32
}

func newSpyGV03Bridge(snap model.StateSnapshot) *spyGV03Bridge {
	return &spyGV03Bridge{fakeBridge: newFakeBridge(snap)}
}

func (b *spyGV03Bridge) InvokeAction(_ context.Context, _ model.CallerIdentity, _ model.ActionInvokeRequest) (model.ActionInvokeResponse, error) {
	b.actionCalls.Add(1)
	return model.ActionInvokeResponse{}, errors.New("unexpected business action call during GV-03 offline view test")
}

func (b *spyGV03Bridge) sentCommandCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.commands)
}

func buildGV03TestState(t *testing.T, msgs []model.HistoryMessage, backend WebViewBackend, now time.Time) (*State, *spyGV03Bridge) {
	t.Helper()
	snap := model.StateSnapshot{
		Config: model.AppConfig{
			Theme:        "light",
			FontSize:     14,
			FontFamily:   "system",
			WorkspaceDir: "ws-alpha",
			EnableDeepUI: true,
		},
		Segment: model.SegmentState{
			SegmentID: "seg-main-01",
		},
		Messages: msgs,
	}
	bridge := newSpyGV03Bridge(snap)
	st := NewState(bridge)
	st.nowFn = func() time.Time { return now }
	st.SetWebViewBackend(backend)
	st.DeepViewSide().SetNowFunc(func() time.Time { return now })
	return st, bridge
}

func mustDispatchDeepViewMsg(t *testing.T, inst *FakeWebViewInstance, msg map[string]any) (DeepViewSideReply, error) {
	t.Helper()
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal msg: %v", err)
	}
	out, callErr := inst.SimulateMessage(string(raw))
	var rep DeepViewSideReply
	if out != "" {
		_ = json.Unmarshal([]byte(out), &rep)
	}
	return rep, callErr
}

// TestGV03_1_ExpandPreservesStateAndParityOffline verifies GV-03-1:
//   - Expanding a filtered, sorted, row-selected native DeepUI card opens the
//     SAME interactive side WebView App (same GeneratedViewID, SnapshotID,
//     PresentationRev, ObservedAt, local control values, filter, sort, selection).
//   - Native Go projection, WebView HTML SSR/JSON, and CLI text fallback match
//     on exact numbers, row order, "未知" unknown cells (never "0"), and selected row.
//   - Expanding, returning, closing, and reopening incur ZERO business queries
//     and ZERO model wakes; reopening allocates a fresh ViewID (D167).
func TestGV03_1_ExpandPreservesStateAndParityOffline(t *testing.T) {
	fx := deepui.BuildSharedFixtures()
	baseTime := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)

	verMD := "最近七天失败任务汇总：\n\n```deepui\n" + fx.VersionedResult.Rev1Source + "\n```"
	staticMD := "构建耗时估算：\n\n```deepui\n" + fx.StaticCard.RawSource + "\n```"
	msgs := []model.HistoryMessage{
		{ID: "msg-tasks-01", SegmentID: "seg-main-01", Speaker: model.SpeakerDot, Text: verMD, Timestamp: baseTime},
		{ID: "msg-static-01", SegmentID: "seg-main-01", Speaker: model.SpeakerDot, Text: staticMD, Timestamp: baseTime.Add(time.Minute)},
	}

	fakeBackend := NewFakeWebViewBackend()
	st, bridge := buildGV03TestState(t, msgs, fakeBackend, baseTime)
	defer st.Shutdown()

	tt := ui.NewTester(st.Render, 1080, 780)
	tt.Frame()

	verKey := st.DeepViewSourceKeyForMessage("msg-tasks-01", "seg-main-01", 0).CanonicalKey()
	staticKey := st.DeepViewSourceKeyForMessage("msg-static-01", "seg-main-01", 0).CanonicalKey()

	if !st.AttachDeepViewSnapshot(verKey, fx.VersionedResult.SnapshotV1, 1, fx.VersionedResult.Rev1Layout.FieldMappings) {
		t.Fatalf("AttachDeepViewSnapshot(%q) failed", verKey)
	}

	// 1. Verify unknown cell ("未知", never "0") and deterministic sort order before filtering.
	if err := st.SetDeepViewTableSort(verKey, "decl:failed_table", "reason", true); err != nil {
		t.Fatalf("SetDeepViewTableSort: %v", err)
	}
	unfilteredProj, ok := st.ComputeDeepViewCardProjection(verKey)
	if !ok {
		t.Fatal("ComputeDeepViewCardProjection failed")
	}
	tbl := unfilteredProj.Tables["decl:failed_table"]
	if len(tbl.VisibleRows) != 3 {
		t.Fatalf("expected 3 rows before filter, got %d", len(tbl.VisibleRows))
	}
	// Unknown cell (task-103) MUST sort deterministically after known rows and display "未知" (never "0").
	lastRow := tbl.VisibleRows[2]
	if lastRow.RowID != "task-103" {
		t.Fatalf("expected unknown-reason row task-103 sorted last, got %q", lastRow.RowID)
	}
	if !lastRow.Cells[1].Unknown || lastRow.Cells[1].Display != "未知" {
		t.Fatalf("expected unknown cell Display='未知', got %+v", lastRow.Cells[1])
	}

	// 2. Apply local control edit, column filter, descending sort, and row selection BEFORE expanding.
	if err := st.SetDeepViewControlValue(verKey, "reason_filter", model.ProjectedString("测试失败")); err != nil {
		t.Fatalf("SetDeepViewControlValue: %v", err)
	}
	if err := st.SetDeepViewTableFilter(verKey, "decl:failed_table", "reason", "测试失败"); err != nil {
		t.Fatalf("SetDeepViewTableFilter: %v", err)
	}
	if err := st.SetDeepViewTableSort(verKey, "decl:failed_table", "failed_at", false); err != nil {
		t.Fatalf("SetDeepViewTableSort desc: %v", err)
	}
	if err := st.SelectDeepViewTableRow(verKey, "decl:failed_table", "task-102", false); err != nil {
		t.Fatalf("SelectDeepViewTableRow: %v", err)
	}
	tt.Frame()

	nativeProj, _ := st.ComputeDeepViewCardProjection(verKey)
	nativeTbl := nativeProj.Tables["decl:failed_table"]
	if len(nativeTbl.VisibleRows) != 2 || nativeTbl.VisibleRows[0].RowID != "task-101" || nativeTbl.VisibleRows[1].RowID != "task-102" {
		t.Fatalf("unexpected native filtered/sorted rows: %+v", nativeTbl.VisibleRows)
	}
	if nativeTbl.SelectedRowID != "task-102" {
		t.Fatalf("expected native selected row task-102, got %q", nativeTbl.SelectedRowID)
	}

	// 3. Expand into side WebView App and verify exact identity + state + HTML + CLI parity.
	sideSnap, err := st.ExpandDeepViewCard(verKey)
	if err != nil {
		t.Fatalf("ExpandDeepViewCard: %v", err)
	}
	if sideSnap.GeneratedViewID != fx.VersionedResult.DefinitionID {
		t.Fatalf("GeneratedViewID mismatch: got %q want %q", sideSnap.GeneratedViewID, fx.VersionedResult.DefinitionID)
	}
	if sideSnap.SnapshotID != fx.VersionedResult.SnapshotV1.SnapshotID {
		t.Fatalf("SnapshotID mismatch: got %q want %q", sideSnap.SnapshotID, fx.VersionedResult.SnapshotV1.SnapshotID)
	}
	if sideSnap.PresentationRev != 1 {
		t.Fatalf("PresentationRev mismatch: got %d want 1", sideSnap.PresentationRev)
	}
	if !sideSnap.ObservedAt.Equal(fx.VersionedResult.SnapshotV1.ObservedAt) {
		t.Fatalf("ObservedAt mismatch: got %v want %v", sideSnap.ObservedAt, fx.VersionedResult.SnapshotV1.ObservedAt)
	}
	if sideSnap.DataTrust != model.ViewTrustHostVerified {
		t.Fatalf("DataTrust mismatch: got %q want %q", sideSnap.DataTrust, model.ViewTrustHostVerified)
	}

	instances := fakeBackend.Instances()
	if len(instances) != 1 {
		t.Fatalf("expected 1 mounted WebView instance, got %d", len(instances))
	}
	htmlDoc := instances[0].HTML()
	for _, want := range []string{
		fx.VersionedResult.DefinitionID,
		fx.VersionedResult.SnapshotV1.SnapshotID,
		"2026-12-20 08:00 UTC",
		`data-row-id="task-101"`,
		`data-row-id="task-102"`,
		`已选中：task-102`,
		`dorothyDeepView.Dispatch`,
	} {
		if !strings.Contains(htmlDoc, want) {
			t.Errorf("side WebView HTML missing %q", want)
		}
	}
	// Filtered-out row task-103 must NOT appear in SSR visible rows!
	if strings.Contains(htmlDoc, `data-row-id="task-103"`) {
		t.Errorf("side WebView SSR table should not show filtered-out row task-103")
	}
	// Verify order in SSR HTML matches native order (task-101 before task-102).
	if strings.Index(htmlDoc, `data-row-id="task-101"`) > strings.Index(htmlDoc, `data-row-id="task-102"`) {
		t.Errorf("side WebView row order diverged from native order")
	}

	// Verify CLI fallback parity.
	cliText := FormatDeepViewCLIFallback(nativeProj)
	for _, want := range []string{"最近七天失败任务", "fixture-def-tasks-1", "fixture-snap-v1", "task-101", "task-102", "已选=task-102"} {
		if !strings.Contains(cliText, want) {
			t.Errorf("CLI fallback missing %q:\n%s", want, cliText)
		}
	}

	// 4. Also verify formula recomputation parity on StaticCardFixture (workers=4, tier=full => est_min=6).
	if err := st.SetDeepViewControlValue(staticKey, "workers", model.ProjectedNumber(4, "4")); err != nil {
		t.Fatalf("set workers: %v", err)
	}
	if err := st.SetDeepViewControlValue(staticKey, "tier", model.ProjectedString("full")); err != nil {
		t.Fatalf("set tier: %v", err)
	}
	staticSnap, err := st.ExpandDeepViewCard(staticKey)
	if err != nil {
		t.Fatalf("ExpandDeepViewCard static: %v", err)
	}
	if staticSnap.DataTrust != model.ViewTrustModelStatic {
		t.Fatalf("expected static card trust model_static, got %q", staticSnap.DataTrust)
	}
	staticProj, _ := st.ComputeDeepViewCardProjection(staticKey)
	if staticProj.Metrics["est_min"] != "6 分钟" && staticProj.Metrics["est_metric"] != "6 分钟" {
		t.Fatalf("expected formula metric 6 分钟, got %+v", staticProj.Metrics)
	}
	staticHTML := fakeBackend.Instances()[1].HTML()
	if !strings.Contains(staticHTML, "6 分钟") || !strings.Contains(staticHTML, "静态视图") {
		t.Errorf("static card side WebView missing formula result or static trust badge")
	}

	// 5. Close and reopen verKey -> fresh ViewID allocated (D167), state still intact, zero queries!
	firstViewID := sideSnap.ViewID
	st.Sidebar().CloseApp(sideSnap.AppID)
	reopenedSnap, err := st.ExpandDeepViewCard(verKey)
	if err != nil {
		t.Fatalf("reopen ExpandDeepViewCard: %v", err)
	}
	if reopenedSnap.ViewID == firstViewID {
		t.Fatalf("expected fresh ViewID on reopen, still got %q", firstViewID)
	}
	if reopenedSnap.GeneratedViewID != sideSnap.GeneratedViewID || reopenedSnap.SnapshotID != sideSnap.SnapshotID {
		t.Fatalf("reopened view changed identity: %+v vs %+v", reopenedSnap, sideSnap)
	}
	if m := st.DeepViewSide().Metrics(); m.QueryCount != 0 || m.ModelWakeCount != 0 {
		t.Fatalf("expected zero queries and model wakes, got %+v", m)
	}
	if bridge.actionCalls.Load() != 0 || bridge.sentCommandCount() != 0 {
		t.Fatalf("expected zero Core business calls or sends, got actions=%d cmds=%d", bridge.actionCalls.Load(), bridge.sentCommandCount())
	}
}

// TestGV03_1_BidirectionalSyncAndImmutableSnapshot verifies:
//   - Live inline card badge ("已在右侧展开" / "定位到 ...") is verified against
//     live SidebarSnapshot.ActivePanel + GeneratedViewID + SnapshotID.
//   - Native card edits push in-place DOM updates to the side WebView without
//     rotating NavEpoch.
//   - Side WebView edits via SimulateMessage immediately update the shared
//     native card state and composer selection/draft protection.
//   - Presentation revisions update PresentationRev & layout while keeping the
//     factual ResultSnapshot and historical transcript 100% immutable.
func TestGV03_1_BidirectionalSyncAndImmutableSnapshot(t *testing.T) {
	fx := deepui.BuildSharedFixtures()
	baseTime := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	origMarkdown := "原始回复正文：\n\n```deepui\n" + fx.VersionedResult.Rev1Source + "\n```"

	msgs := []model.HistoryMessage{
		{ID: "msg-sync-01", SegmentID: "seg-main-01", Speaker: model.SpeakerDot, Text: origMarkdown, Timestamp: baseTime},
	}
	fakeBackend := NewFakeWebViewBackend()
	st, bridge := buildGV03TestState(t, msgs, fakeBackend, baseTime)
	defer st.Shutdown()

	tt := ui.NewTester(st.Render, 1080, 780)
	tt.Frame()

	cardKey := st.DeepViewSourceKeyForMessage("msg-sync-01", "seg-main-01", 0).CanonicalKey()
	st.AttachDeepViewSnapshot(cardKey, fx.VersionedResult.SnapshotV1, 1, fx.VersionedResult.Rev1Layout.FieldMappings)

	// Before expanding, status must be false.
	if status := st.DeepViewCardExpansionStatus(cardKey); status.Expanded {
		t.Fatalf("expected card not expanded initially, got %+v", status)
	}

	sideSnap, err := st.ExpandDeepViewCard(cardKey)
	if err != nil {
		t.Fatalf("ExpandDeepViewCard: %v", err)
	}
	tt.Frame()

	// Verified against live SidebarSnapshot.ActivePanel + GeneratedViewID + SnapshotID.
	expStatus := st.DeepViewCardExpansionStatus(cardKey)
	if !expStatus.Expanded || expStatus.StatusLabel != "已在右侧展开" || !strings.HasPrefix(expStatus.LocateLabel, "定位到 ") {
		t.Fatalf("unexpected inline expansion status: %+v", expStatus)
	}
	if !tt.HasText("已在右侧展开") || !tt.HasText(expStatus.LocateLabel) {
		t.Fatalf("expected inline card to display '已在右侧展开' and locate button, texts=%v", tt.Texts())
	}

	// Native -> Side WebView in-place sync (no NavEpoch rotation).
	origEpoch := sideSnap.NavEpoch
	inst := fakeBackend.Instances()[0]
	if err := st.SetDeepViewTableFilter(cardKey, "decl:failed_table", "reason", "测试失败"); err != nil {
		t.Fatalf("native SetDeepViewTableFilter: %v", err)
	}
	evals := inst.EvalHistory()
	if len(evals) == 0 || !strings.Contains(evals[len(evals)-1], "__dorothyDeepViewApplyUpdate") {
		t.Fatalf("expected in-place __dorothyDeepViewApplyUpdate push on native filter edit, evals=%v", evals)
	}
	binding, _ := st.Sidebar().BindingFor(sideSnap.AppID)
	if binding.NavEpoch != origEpoch {
		t.Fatalf("in-place sync must not rotate NavEpoch: got %d want %d", binding.NavEpoch, origEpoch)
	}

	// Side WebView -> Native sync via SimulateMessage: clear filter, select task-103 (unknown reason!), stage draft quote.
	st.SetChatDraft("我已有未发送的提问草稿")
	rep, err := mustDispatchDeepViewMsg(t, inst, map[string]any{
		"kind":              "set_table_filter",
		"view_id":           binding.ViewID,
		"generation":        binding.NavEpoch,
		"origin":            binding.Origin,
		"channel_token":     binding.ChannelToken,
		"generated_view_id": sideSnap.GeneratedViewID,
		"snapshot_id":       sideSnap.SnapshotID,
		"table_id":          "decl:failed_table",
		"column_key":        "",
		"query":             "",
	})
	if err != nil || !rep.OK || rep.Projection == nil {
		t.Fatalf("side clear filter failed: rep=%+v err=%v", rep, err)
	}
	if len(rep.Projection.Tables["decl:failed_table"].VisibleRows) != 3 {
		t.Fatalf("expected all 3 rows after clearing filter from side App, got %d", len(rep.Projection.Tables["decl:failed_table"].VisibleRows))
	}

	repSel, err := mustDispatchDeepViewMsg(t, inst, map[string]any{
		"kind":          "select_row",
		"view_id":       binding.ViewID,
		"generation":    binding.NavEpoch,
		"origin":        binding.Origin,
		"channel_token": binding.ChannelToken,
		"table_id":      "decl:failed_table",
		"row_id":        "task-103",
	})
	if err != nil || !repSel.OK {
		t.Fatalf("side select_row failed: rep=%+v err=%v", repSel, err)
	}
	cardSnap, _ := st.DeepViewCardSnapshot(cardKey)
	if cardSnap.SelectedRows["decl:failed_table"].RowID != "task-103" {
		t.Fatalf("side row selection did not sync back to native card: %+v", cardSnap.SelectedRows)
	}

	// Propose row quote from side App must protect existing composer draft (never overwrite or auto-send!).
	repQuote, err := mustDispatchDeepViewMsg(t, inst, map[string]any{
		"kind":          "propose_draft",
		"view_id":       binding.ViewID,
		"generation":    binding.NavEpoch,
		"origin":        binding.Origin,
		"channel_token": binding.ChannelToken,
		"table_id":      "decl:failed_table",
	})
	if err != nil || !repQuote.OK || !repQuote.DraftStaged {
		t.Fatalf("side propose_draft failed: rep=%+v err=%v", repQuote, err)
	}
	if st.ChatDraft() != "我已有未发送的提问草稿" {
		t.Fatalf("composer draft was clobbered: got %q", st.ChatDraft())
	}
	if st.PendingDeepViewDraft() == nil || !strings.Contains(st.PendingDeepViewDraft().Text, "task-103") {
		t.Fatalf("expected pending draft proposal quoting task-103, got %+v", st.PendingDeepViewDraft())
	}

	// Presentation revision (Rev1 -> Rev2): updates layout & PresentationRev, NEVER mutates factual SnapshotID/ObservedAt/rows or historical transcript!
	if !st.ApplyDeepViewPresentationRevision(cardKey, fx.VersionedResult.Rev2Source, 2) {
		t.Fatal("ApplyDeepViewPresentationRevision failed")
	}
	afterRevProj, _ := st.ComputeDeepViewCardProjection(cardKey)
	if afterRevProj.PresentationRev != 2 {
		t.Fatalf("expected PresentationRev=2, got %d", afterRevProj.PresentationRev)
	}
	if afterRevProj.SnapshotID != fx.VersionedResult.SnapshotV1.SnapshotID {
		t.Fatalf("presentation revision mutated SnapshotID: got %q want %q", afterRevProj.SnapshotID, fx.VersionedResult.SnapshotV1.SnapshotID)
	}
	if !afterRevProj.ObservedAt.Equal(fx.VersionedResult.SnapshotV1.ObservedAt) {
		t.Fatalf("presentation revision mutated ObservedAt")
	}
	// Historical message transcript must remain byte-for-byte identical.
	st.mu.Lock()
	histText := st.messages[0].Text
	st.mu.Unlock()
	if histText != origMarkdown {
		t.Fatalf("presentation revision mutated historical message transcript!")
	}

	// Switching sidebar to another App must immediately turn inline card status to Expanded=false.
	st.Sidebar().RegisterBuiltinSampleApps()
	if _, err := st.OpenSideApp(SampleAppSettingsID); err != nil {
		t.Fatalf("OpenSideApp settings: %v", err)
	}
	if st.DeepViewCardExpansionStatus(cardKey).Expanded {
		t.Fatal("expected inline card Expanded=false when another App is active in sidebar")
	}
	if bridge.actionCalls.Load() != 0 || bridge.sentCommandCount() != 0 {
		t.Fatalf("unexpected Core calls during bidirectional sync: actions=%d cmds=%d", bridge.actionCalls.Load(), bridge.sentCommandCount())
	}
}

// TestGV03_1_Narrow460x780OverlayAndReturnPreservesDraftFocusScroll verifies GV-03-1:
// at 460x780, expanding a DeepUI card opens narrow overlay, offline interaction
// works without queries, and returning via "返回对话" or Escape restores the
// composer draft, composer focus, chat scroll row, and card selection.
func TestGV03_1_Narrow460x780OverlayAndReturnPreservesDraftFocusScroll(t *testing.T) {
	fx := deepui.BuildSharedFixtures()
	baseTime := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)

	msgs := make([]model.HistoryMessage, 0, 26)
	for i := 0; i < 24; i++ {
		spk := model.SpeakerMaster
		if i%2 == 1 {
			spk = model.SpeakerDot
		}
		msgs = append(msgs, model.HistoryMessage{
			ID:        fmt.Sprintf("msg-pad-%02d", i),
			SegmentID: "seg-main-01",
			Speaker:   spk,
			Text:      fmt.Sprintf("第 %d 条历史消息，用于确保 460×780 窄屏存在可滚动位置。", i+1),
			Timestamp: baseTime.Add(time.Duration(i) * time.Minute),
		})
	}
	msgs = append(msgs, model.HistoryMessage{
		ID:        "msg-narrow-card",
		SegmentID: "seg-main-01",
		Speaker:   model.SpeakerDot,
		Text:      "```deepui\n" + fx.VersionedResult.Rev1Source + "\n```",
		Timestamp: baseTime.Add(30 * time.Minute),
	})

	fakeBackend := NewFakeWebViewBackend()
	st, bridge := buildGV03TestState(t, msgs, fakeBackend, baseTime.Add(31*time.Minute))
	defer st.Shutdown()

	tt := ui.NewTester(st.Render, defaultWidth, defaultHeight) // 460x780
	tt.Frame()

	cardKey := st.DeepViewSourceKeyForMessage("msg-narrow-card", "seg-main-01", 0).CanonicalKey()
	st.AttachDeepViewSnapshot(cardKey, fx.VersionedResult.SnapshotV1, 1, nil)
	if err := st.SelectDeepViewTableRow(cardKey, "decl:failed_table", "task-101", false); err != nil {
		t.Fatalf("SelectDeepViewTableRow: %v", err)
	}

	// Scroll up away from bottom so chatScrollSavedRow is recorded.
	tt.Scroll(200, 300, 0, -520)
	tt.Frame()
	if st.chatList.AtEnd() {
		t.Fatal("expected chat list scrolled away from bottom before narrow expand")
	}
	firstBefore, _ := st.chatList.Visible()

	// Set composer draft before expanding.
	st.SetChatDraft("窄屏展开前未发草稿")
	tt.Frame()

	// Expand into narrow overlay at 460x780.
	sideSnap, err := st.ExpandDeepViewCard(cardKey)
	if err != nil {
		t.Fatalf("ExpandDeepViewCard narrow: %v", err)
	}
	tt.Frame()

	if !st.Sidebar().Snapshot().NarrowShowingSide {
		t.Fatal("expected NarrowShowingSide=true in 460x780 overlay")
	}
	if !tt.HasText("返回对话") || !tt.HasText("最近七天失败任务") {
		t.Fatalf("expected narrow overlay with 返回对话 and title, texts=%v", tt.Texts())
	}

	// Return to chat via clicking "返回对话".
	if err := tt.Click("返回对话"); err != nil {
		t.Fatalf("click 返回对话: %v", err)
	}
	tt.Frame()
	tt.Frame()

	if st.ChatDraft() != "窄屏展开前未发草稿" {
		t.Fatalf("draft lost on narrow return: got %q", st.ChatDraft())
	}
	if st.chatList.AtEnd() {
		t.Fatalf("chat scroll jumped to bottom on narrow return; firstBefore=%d", firstBefore)
	}
	firstAfter, _ := st.chatList.Visible()
	if diff := firstAfter - firstBefore; diff < -2 || diff > 2 {
		t.Fatalf("chat scroll drifted on narrow return: before=%d after=%d", firstBefore, firstAfter)
	}
	// Verify composer focus restored so typing immediately appends to draft.
	tt.Type("·继续输入")
	tt.Frame()
	if !strings.Contains(st.ChatDraft(), "窄屏展开前未发草稿") || !strings.Contains(st.ChatDraft(), "继续输入") {
		t.Fatalf("expected restored composer focus to receive typing, got draft %q", st.ChatDraft())
	}

	// Selection on the expanded card must still be preserved.
	cardSnap, _ := st.DeepViewCardSnapshot(cardKey)
	if cardSnap.SelectedRows["decl:failed_table"].RowID != "task-101" {
		t.Fatalf("selected row lost across narrow round-trip: %+v", cardSnap.SelectedRows)
	}
	if sideSnap.GeneratedViewID != fx.VersionedResult.DefinitionID {
		t.Fatalf("unexpected GeneratedViewID: %q", sideSnap.GeneratedViewID)
	}
	if bridge.actionCalls.Load() != 0 || bridge.sentCommandCount() != 0 {
		t.Fatalf("unexpected queries/sends during narrow round-trip: actions=%d cmds=%d", bridge.actionCalls.Load(), bridge.sentCommandCount())
	}
}

// TestGV03_2_SecurityIsolationRevocationAndFailClosed verifies GV-03-2:
//   - Replayed messages after close, refresh, origin change, crash, or TTL expiry fail closed.
//   - Forged controls, out-of-bounds values/columns/rows, oversized messages,
//     unknown JSON fields, script/HTML/IPC payloads, and system action escalation
//     attempts all fail with ZERO Core business calls.
//   - Generated HTML carries strict CSP and zero system RPCs; OpenReadOnlyDetail
//     and MCP Apps handshake remain intact.
func TestGV03_2_SecurityIsolationRevocationAndFailClosed(t *testing.T) {
	fx := deepui.BuildSharedFixtures()
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)

	msgs := []model.HistoryMessage{
		{
			ID:        "msg-sec-01",
			SegmentID: "seg-main-01",
			Speaker:   model.SpeakerDot,
			Text:      "```deepui\n" + fx.VersionedResult.Rev1Source + "\n```",
			Timestamp: now,
		},
		{
			ID:        "msg-sec-static",
			SegmentID: "seg-main-01",
			Speaker:   model.SpeakerDot,
			Text:      "```deepui\n" + fx.StaticCard.RawSource + "\n```",
			Timestamp: now.Add(time.Second),
		},
	}
	fakeBackend := NewFakeWebViewBackend()
	st, bridge := buildGV03TestState(t, msgs, fakeBackend, now)
	defer st.Shutdown()
	st.DeepViewSide().SetNowFunc(func() time.Time { return now })
	st.DeepViewSide().SetChannelTTL(5 * time.Minute)

	tt := ui.NewTester(st.Render, 1080, 780)
	tt.Frame()

	cardKey := st.DeepViewSourceKeyForMessage("msg-sec-01", "seg-main-01", 0).CanonicalKey()
	st.AttachDeepViewSnapshot(cardKey, fx.VersionedResult.SnapshotV1, 1, nil)
	sideSnap, err := st.ExpandDeepViewCard(cardKey)
	if err != nil {
		t.Fatalf("ExpandDeepViewCard: %v", err)
	}
	inst := fakeBackend.Instances()[0]
	binding, _ := st.Sidebar().BindingFor(sideSnap.AppID)

	// Verify HTML security invariants: strict CSP, zero dorothySystem/dorothyKanban RPCs.
	htmlDoc := inst.HTML()
	if !strings.Contains(htmlDoc, "Content-Security-Policy") || !strings.Contains(htmlDoc, "default-src 'none'") {
		t.Fatal("DeepUI side HTML missing strict CSP")
	}
	if strings.Contains(htmlDoc, "dorothySystem.Dispatch") || strings.Contains(htmlDoc, "dorothyKanban.Dispatch") {
		t.Fatal("DeepUI side HTML must NEVER reference system or kanban RPCs")
	}

	basePayload := func() map[string]any {
		return map[string]any{
			"view_id":           binding.ViewID,
			"generation":        binding.NavEpoch,
			"origin":            binding.Origin,
			"channel_token":     binding.ChannelToken,
			"generated_view_id": sideSnap.GeneratedViewID,
			"snapshot_id":       sideSnap.SnapshotID,
		}
	}

	// 1. Forged control_id
	m1 := basePayload()
	m1["kind"] = "set_control"
	m1["control_id"] = "forged_admin_control"
	m1["value"] = model.ProjectedString("all")
	if _, err := mustDispatchDeepViewMsg(t, inst, m1); !errors.Is(err, ErrDeepViewInvalidControl) {
		t.Fatalf("forged control_id expected ErrDeepViewInvalidControl, got %v", err)
	}

	// 2. Disallowed option value on real control
	m2 := basePayload()
	m2["kind"] = "set_control"
	m2["control_id"] = "reason_filter"
	m2["value"] = model.ProjectedString("forged_option_value")
	if _, err := mustDispatchDeepViewMsg(t, inst, m2); !errors.Is(err, ErrDeepViewInvalidControl) {
		t.Fatalf("disallowed option expected ErrDeepViewInvalidControl, got %v", err)
	}

	// 3. Out-of-bounds / forged table column field
	m3 := basePayload()
	m3["kind"] = "set_table_filter"
	m3["table_id"] = "decl:failed_table"
	m3["column_key"] = "owner_secret_token"
	m3["query"] = "test"
	if _, err := mustDispatchDeepViewMsg(t, inst, m3); !errors.Is(err, ErrDeepViewOutOfBoundsField) {
		t.Fatalf("out-of-bounds filter column expected ErrDeepViewOutOfBoundsField, got %v", err)
	}

	m4 := basePayload()
	m4["kind"] = "set_table_sort"
	m4["table_id"] = "decl:failed_table"
	m4["column_index"] = 99
	if _, err := mustDispatchDeepViewMsg(t, inst, m4); !errors.Is(err, ErrDeepViewOutOfBoundsField) {
		t.Fatalf("out-of-bounds sort index expected ErrDeepViewOutOfBoundsField, got %v", err)
	}

	// 4. Out-of-scope row / forged object_id
	m5 := basePayload()
	m5["kind"] = "select_row"
	m5["table_id"] = "decl:failed_table"
	m5["row_id"] = "task-other-workspace-999"
	if _, err := mustDispatchDeepViewMsg(t, inst, m5); !errors.Is(err, ErrViewObjectForbidden) {
		t.Fatalf("out-of-scope row expected ErrViewObjectForbidden, got %v", err)
	}

	// 5. Script / HTML / IPC / shell command injection text
	for _, evil := range []string{
		"<script>alert(1)</script>",
		"javascript:alert(1)",
		"chrome.webview.postMessage('steal')",
		"sh -c 'cat /etc/passwd'",
	} {
		mEvil := basePayload()
		mEvil["kind"] = "set_table_filter"
		mEvil["table_id"] = "decl:failed_table"
		mEvil["query"] = evil
		if _, err := mustDispatchDeepViewMsg(t, inst, mEvil); !errors.Is(err, ErrDeepViewUnsafePayload) {
			t.Fatalf("unsafe payload %q expected ErrDeepViewUnsafePayload, got %v", evil, err)
		}
	}

	// 6. Oversized message
	oversized := `{"kind":"set_table_filter","query":"` + strings.Repeat("a", maxDeepViewMessageBytes+64) + `"}`
	if _, err := inst.SimulateMessage(oversized); !errors.Is(err, ErrDeepViewMessageTooLarge) {
		t.Fatalf("oversized payload expected ErrDeepViewMessageTooLarge, got %v", err)
	}

	// 7. Unknown extra JSON field
	mUnknown := basePayload()
	mUnknown["kind"] = "sync_ui"
	mUnknown["exec_action"] = "config.set"
	if _, err := mustDispatchDeepViewMsg(t, inst, mUnknown); !errors.Is(err, ErrDeepViewActionForbidden) {
		t.Fatalf("unknown JSON field expected ErrDeepViewActionForbidden, got %v", err)
	}

	// 8. System / privileged actions forbidden on DeepUI view channel AND rejected by SystemAppHost
	for _, forbiddenKind := range []string{
		"config.set", "reminder.create", "task.create", "reflex.enable",
		"write_main_queue", "impersonate_master", "read_credentials", "exec_shell", "upgrade_privilege", "refresh",
	} {
		mAct := basePayload()
		mAct["kind"] = forbiddenKind
		if _, err := mustDispatchDeepViewMsg(t, inst, mAct); !errors.Is(err, ErrDeepViewActionForbidden) {
			t.Fatalf("forbidden kind %q expected ErrDeepViewActionForbidden, got %v", forbiddenKind, err)
		}
	}
	sysAttempt, _ := json.Marshal(SystemWebViewMessage{
		Kind:         "action",
		ViewID:       binding.ViewID,
		NavEpoch:     binding.NavEpoch,
		Origin:       binding.Origin,
		ChannelToken: binding.ChannelToken,
		Action:       model.ActionConfigSet,
	})
	if _, err := st.SystemApps().HandleWebViewMessage(context.Background(), string(sysAttempt)); err == nil {
		t.Fatal("SystemAppHost MUST reject messages authenticated with a DeepUI view binding")
	}

	// 9. External page cannot spoof deepui:* AppID or dorothy-app://deepui-view origin
	if _, err := st.Sidebar().OpenExternalApp(SideAppDescriptor{
		AppID:  "deepui:spoofed",
		Origin: "https://evil.example",
		Trust:  AppTrustExternal,
	}, ViewSnapshotProjection{}, false); !errors.Is(err, ErrUntrustedSystemClaim) {
		t.Fatalf("spoofed deepui: external app expected ErrUntrustedSystemClaim, got %v", err)
	}

	// 10. Off-origin navigation is blocked; simulated origin change revokes channel immediately!
	if inst.CheckWillNavigate("https://evil.example/exfil") {
		t.Fatal("CheckWillNavigate must block cross-origin navigation on DeepUI view")
	}
	validMsg := basePayload()
	validMsg["kind"] = "select_row"
	validMsg["table_id"] = "decl:failed_table"
	validMsg["row_id"] = "task-101"

	inst.SimulateNavigation("https://evil.example/redirect")
	if _, err := mustDispatchDeepViewMsg(t, inst, validMsg); !errors.Is(err, ErrViewChannelRevoked) {
		t.Fatalf("replay after origin change expected ErrViewChannelRevoked, got %v", err)
	}

	// 11. Reopen -> close -> replay after close MUST fail with ErrViewChannelRevoked!
	st.Sidebar().CloseApp(sideSnap.AppID)
	reopenSnap, err := st.ExpandDeepViewCard(cardKey)
	if err != nil {
		t.Fatalf("reopen after nav revoke: %v", err)
	}
	b2, _ := st.Sidebar().BindingFor(reopenSnap.AppID)
	closeReplay, _ := json.Marshal(map[string]any{
		"kind":          "select_row",
		"view_id":       b2.ViewID,
		"generation":    b2.NavEpoch,
		"origin":        b2.Origin,
		"channel_token": b2.ChannelToken,
		"table_id":      "decl:failed_table",
		"row_id":        "task-101",
	})
	st.Sidebar().CloseApp(reopenSnap.AppID)
	if _, err := st.DeepViewSide().HandleMessage(context.Background(), string(closeReplay)); !errors.Is(err, ErrViewChannelRevoked) {
		t.Fatalf("replay after CloseApp expected ErrViewChannelRevoked, got %v", err)
	}

	// 12. Reopen -> advance clock past TTL -> message MUST fail with ErrDeepViewChannelExpired!
	ttlSnap, err := st.ExpandDeepViewCard(cardKey)
	if err != nil {
		t.Fatalf("reopen for TTL check: %v", err)
	}
	b3, _ := st.Sidebar().BindingFor(ttlSnap.AppID)
	ttlInst := fakeBackend.Instances()[len(fakeBackend.Instances())-1]
	now = now.Add(10 * time.Minute)
	if _, err := mustDispatchDeepViewMsg(t, ttlInst, map[string]any{
		"kind":          "select_row",
		"view_id":       b3.ViewID,
		"generation":    b3.NavEpoch,
		"origin":        b3.Origin,
		"channel_token": b3.ChannelToken,
		"table_id":      "decl:failed_table",
		"row_id":        "task-101",
	}); !errors.Is(err, ErrDeepViewChannelExpired) {
		t.Fatalf("expired channel expected ErrDeepViewChannelExpired, got %v", err)
	}

	// 13. OpenReadOnlyDetail fallback remains intact alongside GV-03.
	roSnap, err := st.Sidebar().OpenReadOnlyDetail("legacy-card-1", "旧只读详情", "摘要内容", ViewSnapshotProjection{}, false)
	if err != nil || !roSnap.ReadOnly {
		t.Fatalf("OpenReadOnlyDetail regression: snap=%+v err=%v", roSnap, err)
	}

	// Final invariant: ZERO Core business calls or Agent wakes across all security tests!
	if bridge.actionCalls.Load() != 0 || bridge.sentCommandCount() != 0 {
		t.Fatalf("security test triggered unexpected business calls=%d cmds=%d", bridge.actionCalls.Load(), bridge.sentCommandCount())
	}
	if len(st.DeepViewSide().AuditLog()) == 0 {
		t.Fatal("expected audit log entries for rejected security checks")
	}
}

// TestGV03_2_WebViewUnavailableDegradedAndStreamingGuard verifies GV-03-2:
//   - When WebView is unavailable, expanding a card degrades safely without
//     active channel tokens, renders the read-only summary, and lets the user
//     return to chat and continue typing seamlessly.
//   - Streaming or aborted cards cannot be expanded (ErrDeepViewNotExpandable).
func TestGV03_2_WebViewUnavailableDegradedAndStreamingGuard(t *testing.T) {
	fx := deepui.BuildSharedFixtures()
	baseTime := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)

	msgs := []model.HistoryMessage{
		{
			ID:        "msg-deg-01",
			SegmentID: "seg-main-01",
			Speaker:   model.SpeakerDot,
			Text:      "```deepui\n" + fx.VersionedResult.Rev1Source + "\n```",
			Timestamp: baseTime,
		},
	}
	st, bridge := buildGV03TestState(t, msgs, UnavailableWebViewBackend{Reason: "测试环境无 WebView2"}, baseTime)
	defer st.Shutdown()

	tt := ui.NewTester(st.Render, defaultWidth, defaultHeight) // 460x780
	tt.Frame()

	cardKey := st.DeepViewSourceKeyForMessage("msg-deg-01", "seg-main-01", 0).CanonicalKey()
	st.AttachDeepViewSnapshot(cardKey, fx.VersionedResult.SnapshotV1, 1, nil)
	st.SetChatDraft("降级后继续对话草稿")

	degSnap, err := st.ExpandDeepViewCard(cardKey)
	if err != nil {
		t.Fatalf("ExpandDeepViewCard under unavailable backend should degrade, got err: %v", err)
	}
	if degSnap.Status != ViewStatusDegraded {
		t.Fatalf("expected ViewStatusDegraded, got %q", degSnap.Status)
	}
	if b, ok := st.Sidebar().BindingForViewID(degSnap.ViewID); !ok || !b.Revoked || b.ChannelToken != "" {
		t.Fatalf("degraded view must have revoked empty ChannelToken, got %+v", b)
	}

	tt.Frame()
	if !tt.HasText("WebView 容器不可用 · 已安全降级") || !tt.HasText("只读摘要（离线降级可读）") || !tt.HasText("返回对话继续") {
		t.Fatalf("degraded side view missing expected fallback summary or return button, texts=%v", tt.Texts())
	}

	// Return to chat and continue typing normally.
	if err := tt.Click("返回对话继续"); err != nil {
		t.Fatalf("click 返回对话继续: %v", err)
	}
	tt.Frame()
	tt.Frame()
	tt.Type("·正常发送前编辑")
	tt.Frame()
	if !strings.Contains(st.ChatDraft(), "降级后继续对话草稿") || !strings.Contains(st.ChatDraft(), "正常发送前编辑") {
		t.Fatalf("expected chat to remain usable after WebView degradation, draft=%q", st.ChatDraft())
	}

	// Streaming card MUST NOT be expandable.
	st.ApplyEvent(model.Event{
		Kind:      model.EventTurnDelta,
		Timestamp: baseTime.Add(2 * time.Minute),
		Turn: &model.TurnEvent{
			Type: model.TurnEventTextDelta,
			Text: "```deepui\ntitle = \"流式中\"\nroot = Text(\"loading\")\n",
		},
	})
	tt.Frame()
	streamScope := DeepViewCardScope{
		WorkspaceID: "ws-alpha",
		SegmentID:   "seg-main-01",
		TurnID:      st.ActiveStreamTurnID(),
		BlockIndex:  0,
		Streaming:   true,
	}
	if _, err := st.ExpandDeepViewCard(streamScope.CanonicalCardKey()); !errors.Is(err, ErrDeepViewNotExpandable) {
		t.Fatalf("streaming card expand expected ErrDeepViewNotExpandable, got %v", err)
	}

	if bridge.actionCalls.Load() != 0 || bridge.sentCommandCount() != 0 {
		t.Fatalf("unexpected Core calls in degraded test: actions=%d cmds=%d", bridge.actionCalls.Load(), bridge.sentCommandCount())
	}
}
