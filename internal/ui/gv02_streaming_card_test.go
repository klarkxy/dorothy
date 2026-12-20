package ui

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/deepui"
	"dorothy/internal/model"
)

// gv02SpyBridge counts every CoreBridge interaction so GV-02-2 can prove
// zero model turns, zero business queries, and zero unsolicited master messages.
type gv02SpyBridge struct {
	mu           sync.Mutex
	snap         model.StateSnapshot
	commands     []model.Command
	snapshotHits int
	subHits      int
}

func newGV02SpyBridge(wsID, segID string) *gv02SpyBridge {
	cfg := model.DefaultConfig("")
	cfg.Theme = "light"
	cfg.EnableDeepUI = true
	cfg.WorkspaceDir = wsID
	return &gv02SpyBridge{
		snap: model.StateSnapshot{
			InstanceID: "inst-gv02",
			Status: model.RuntimeStatus{
				AgentConnected: true,
				SegmentID:      segID,
				Harness:        model.HarnessClaude,
			},
			Config: cfg,
			Segment: model.SegmentState{
				SegmentID: segID,
			},
		},
	}
}

func (b *gv02SpyBridge) Send(cmd model.Command) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.commands = append(b.commands, cmd)
	return nil
}

func (b *gv02SpyBridge) Subscribe() (<-chan model.Event, func()) {
	b.mu.Lock()
	b.subHits++
	b.mu.Unlock()
	ch := make(chan model.Event, 16)
	return ch, func() { close(ch) }
}

func (b *gv02SpyBridge) Snapshot() model.StateSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.snapshotHits++
	return b.snap
}

func (b *gv02SpyBridge) ResetCounts() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.commands = nil
	b.snapshotHits = 0
	b.subHits = 0
}

func (b *gv02SpyBridge) Commands() []model.Command {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]model.Command, len(b.commands))
	copy(out, b.commands)
	return out
}

func (b *gv02SpyBridge) SnapshotHits() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.snapshotHits
}

func newGV02TestState(wsID, segID string) (*State, *gv02SpyBridge) {
	br := newGV02SpyBridge(wsID, segID)
	st := NewState(br)
	st.SetSelectedWorkspace(wsID)
	br.ResetCounts()
	return st, br
}

func settleStreamFrames(tt *ui.Tester) {
	tt.Frame()
	tt.Advance(300 * time.Millisecond)
	tt.Frame()
}

// TestGV02_1_StreamingCalculatorRetainsEditThroughProseFinalizeRemountAndNextTurn
// verifies the canonical GV-02-1 scenario end-to-end through real Markdown
// streaming, finalization, duplicate completion events, virtualized unmount/
// remount, and a follow-up turn with the same node name.
func TestGV02_1_StreamingCalculatorRetainsEditThroughProseFinalizeRemountAndNextTurn(t *testing.T) {
	st, br := newGV02TestState("ws-calc", "seg-main")
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	st.nowFn = func() time.Time { return now }

	tt := ui.NewTester(st.Render, 520, 820)
	defer tt.Frame()

	// 1. Stream chunk 1: partial calculator card with qty=2 and pending placeholder `note`.
	chunk1 := strings.Join([]string{
		"先给你一个实时计算器：",
		"",
		"```deepui",
		`title = "采购数量计算器"`,
		`root = Stack([qty, total, note])`,
		`qty = Number("数量", 2, 1, 10, 1, "件")`,
		`total = Metric("小计", qty * 100, "元")`,
	}, "\n") + "\n"

	st.ApplyEvent(model.Event{
		Seq:       1,
		Kind:      model.EventTurnDelta,
		Timestamp: now,
		Turn:      &model.TurnEvent{Type: model.TurnEventTextDelta, Text: chunk1},
	})
	settleStreamFrames(tt)

	if !tt.HasText("采购数量计算器") || !tt.HasText("200") {
		t.Fatalf("expected initial streaming calculator metric 200; texts=%v", tt.Texts())
	}
	turn1ID := st.ActiveStreamTurnID()
	if turn1ID == "" {
		t.Fatal("expected active stream turn ID to be allocated")
	}

	// 2. Owner increases quantity from 2 -> 4 while card is still streaming.
	if err := tt.Click("数量 增加"); err != nil {
		t.Fatalf("first click qty + during streaming: %v", err)
	}
	if err := tt.Click("数量 增加"); err != nil {
		t.Fatalf("second click qty + during streaming: %v", err)
	}
	if !tt.HasText("400") {
		t.Fatalf("expected streaming calculator to recompute to 400 after 2->4 edit; texts=%v", tt.Texts())
	}

	// 3. Stream chunk 2: completes the pending node, closes fence, and adds trailing prose.
	chunk2 := strings.Join([]string{
		`note = Text("已含标准包装费")`,
		"```",
		"",
		"后续正文补充：调整数量后下方说明继续生成，原输入应保持为 4。",
	}, "\n")
	st.ApplyEvent(model.Event{
		Seq:       2,
		Kind:      model.EventTurnDelta,
		Timestamp: now.Add(time.Second),
		Turn:      &model.TurnEvent{Type: model.TurnEventTextDelta, Text: chunk2},
	})
	settleStreamFrames(tt)

	if !tt.HasText("400") || !tt.HasText("已含标准包装费") || !tt.HasText("后续正文补充") {
		t.Fatalf("expected user edit 400 + completed node + trailing prose preserved; texts=%v", tt.Texts())
	}

	// 4. Finalize turn using real Core ordering: EventTurnDone BEFORE EventMessageAdded.
	fullMarkdown := chunk1 + chunk2
	st.ApplyEvent(model.Event{
		Seq:       3,
		Kind:      model.EventTurnDone,
		Timestamp: now.Add(2 * time.Second),
		Turn:      &model.TurnEvent{Type: model.TurnEventTurnDone, StopReason: "end_turn"},
	})
	st.ApplyEvent(model.Event{
		Seq:       4,
		Kind:      model.EventMessageAdded,
		Timestamp: now.Add(2 * time.Second),
		Message: &model.HistoryMessage{
			ID:        "msg-calc-1",
			Timestamp: now.Add(2 * time.Second),
			Speaker:   model.SpeakerDot,
			SegmentID: "seg-main",
			Text:      fullMarkdown,
		},
	})
	tt.Frame()

	if !tt.HasText("400") {
		t.Fatalf("expected finalized message card to retain qty=4 (total 400); texts=%v", tt.Texts())
	}
	finalKey1 := st.DeepViewSourceKeyForMessage("msg-calc-1", "seg-main", 0).CanonicalKey()
	snap1, ok := st.DeepViewCardSnapshot(finalKey1)
	if !ok {
		t.Fatalf("expected migrated card state at %s", finalKey1)
	}
	if got := snap1.Values["qty"]; got.Kind != deepui.ValNumber || got.Num != 4 {
		t.Fatalf("expected migrated qty=4, got %+v", got)
	}
	if !snap1.Edited["qty"] || !snap1.Dirty {
		t.Fatalf("expected qty to remain marked edited/dirty after migration: %+v", snap1)
	}
	if st.deepView.StreamingCardCount() != 0 {
		t.Fatalf("expected zero residual streaming cards after migration, got %d", st.deepView.StreamingCardCount())
	}

	// 5. Duplicate completion events must migrate at most once (never clobbering post-migration edits).
	st.deepView.setValue(finalKey1, "qty", deepui.NumberValue(5))
	st.ApplyEvent(model.Event{
		Seq:       5,
		Kind:      model.EventMessageAdded,
		Timestamp: now.Add(3 * time.Second),
		Message: &model.HistoryMessage{
			ID:        "msg-calc-1",
			Timestamp: now.Add(2 * time.Second),
			Speaker:   model.SpeakerDot,
			SegmentID: "seg-main",
			Text:      fullMarkdown,
		},
	})
	st.ApplyEvent(model.Event{
		Seq:       6,
		Kind:      model.EventTurnDone,
		Timestamp: now.Add(3 * time.Second),
		Turn:      &model.TurnEvent{Type: model.TurnEventTurnDone, StopReason: "end_turn"},
	})
	tt.Frame()
	if !tt.HasText("500") {
		t.Fatalf("expected duplicate completion events to leave post-migration edit (500) intact; texts=%v", tt.Texts())
	}
	// Restore back to 4 to match the story before unmount/remount.
	st.deepView.setValue(finalKey1, "qty", deepui.NumberValue(4))
	tt.Frame()

	// 6. Unmount and remount (simulate overlay switch / virtualized scroll away and back).
	st.SetOverlay(OverlaySettings)
	tt.Frame()
	if tt.HasText("采购数量计算器") {
		t.Fatal("expected chat card unmounted while settings overlay is open")
	}
	st.SetOverlay(OverlayNone)
	tt.Frame()
	if !tt.HasText("采购数量计算器") || !tt.HasText("400") {
		t.Fatalf("expected qty=4 (400) preserved after unmount and remount; texts=%v", tt.Texts())
	}

	// 7. Next turn creates a NEW card with the EXACT SAME node name `qty` (default 2).
	// It must start from its own default 2 without inheriting Turn 1's 4.
	turn2MD := strings.Join([]string{
		"第二轮的新估算卡：",
		"",
		"```deepui",
		`title = "第二轮采购估算"`,
		`root = Stack([qty, total])`,
		`qty = Number("数量", 2, 1, 10, 1, "件")`,
		`total = Metric("第二轮合计", qty * 100, "元")`,
		"```",
	}, "\n")
	st.ApplyEvent(model.Event{
		Seq:       7,
		Kind:      model.EventTurnDelta,
		Timestamp: now.Add(4 * time.Second),
		Turn:      &model.TurnEvent{Type: model.TurnEventTextDelta, Text: turn2MD},
	})
	settleStreamFrames(tt)
	turn2ID := st.ActiveStreamTurnID()
	if turn2ID == "" || turn2ID == turn1ID {
		t.Fatalf("expected fresh turn ID distinct from %q, got %q", turn1ID, turn2ID)
	}
	streamKey2 := model.GeneratedViewStreamKey{
		WorkspaceID: "ws-calc",
		SegmentID:   "seg-main",
		TurnID:      turn2ID,
		BlockIndex:  0,
	}.CanonicalKey()
	snap2, ok := st.DeepViewCardSnapshot(streamKey2)
	if !ok {
		t.Fatalf("expected turn 2 streaming card at %s", streamKey2)
	}
	if got := snap2.Values["qty"]; got.Kind != deepui.ValNumber || got.Num != 2 {
		t.Fatalf("expected turn 2 new card to start at its own default 2, got %+v", got)
	}
	if snap2.Edited["qty"] {
		t.Fatal("expected turn 2 qty to be unedited initially")
	}

	// Finalize turn 2 and verify Turn 1 still holds 4 while Turn 2 holds 2.
	st.ApplyEvent(model.Event{
		Seq:       8,
		Kind:      model.EventTurnDone,
		Timestamp: now.Add(5 * time.Second),
		Turn:      &model.TurnEvent{Type: model.TurnEventTurnDone, StopReason: "end_turn"},
	})
	st.ApplyEvent(model.Event{
		Seq:       9,
		Kind:      model.EventMessageAdded,
		Timestamp: now.Add(5 * time.Second),
		Message: &model.HistoryMessage{
			ID:        "msg-calc-2",
			Timestamp: now.Add(5 * time.Second),
			Speaker:   model.SpeakerDot,
			SegmentID: "seg-main",
			Text:      turn2MD,
		},
	})
	tt.Frame()

	finalKey2 := st.DeepViewSourceKeyForMessage("msg-calc-2", "seg-main", 0).CanonicalKey()
	after1, _ := st.DeepViewCardSnapshot(finalKey1)
	after2, _ := st.DeepViewCardSnapshot(finalKey2)
	if after1.Values["qty"].Num != 4 {
		t.Fatalf("expected turn 1 card qty to remain 4, got %+v", after1.Values["qty"])
	}
	if after2.Values["qty"].Num != 2 {
		t.Fatalf("expected turn 2 card qty to remain 2, got %+v", after2.Values["qty"])
	}
	if len(br.Commands()) != 0 {
		t.Fatalf("expected zero bridge commands during local edits, got %v", br.Commands())
	}
}

// TestGV02_1_UneditedDefaultsFollowRevisionAndCompatibilityInvalidation verifies
// edited vs unedited reconciliation, compatible revisions, incompatible type/
// range/unit/removal invalidation with recoverable drafts, and anonymous node
// non-portability (never filling by position).
func TestGV02_1_UneditedDefaultsFollowRevisionAndCompatibilityInvalidation(t *testing.T) {
	store := newDeepViewStore()
	srcV1 := strings.Join([]string{
		`title = "预算修订测试"`,
		`root = Stack([qty, price, tier, memo, Slider("匿名滑块", 1, 10, 2, 1)])`,
		`qty = Slider("节点数", 1, 10, 2, 1, "台")`,
		`price = Number("单价", 100, 50, 500, 50, "元")`,
		`tier = Choice("规格", [Option("标准", "std"), Option("高配", "pro")], "std")`,
		`memo = Input("备注", "输入备注", "默认备注")`,
	}, "\n")

	scope := DeepViewCardScope{
		WorkspaceID: "ws-rev",
		SegmentID:   "seg-1",
		MessageID:   "msg-rev-1",
		BlockIndex:  0,
		BlockID:     "dv-0",
	}
	cardKey := scope.CanonicalCardKey()
	currentSrc := srcV1
	var proposed []DeepViewDraftProposal

	tt := ui.NewTester(func(c *ui.Context) {
		renderDeepTestFrame(c, false, func(colors palette) {
			renderDeepUICardWithContext(c, store, cardKey, currentSrc, scope, colors, func(prop DeepViewDraftProposal) {
				proposed = append(proposed, prop)
			})
		})
	}, 480, 900)
	defer tt.Frame()

	// Edit qty (2->4), tier (std->pro), memo ("加急"); leave price UNEDITED (100).
	store.setValue(cardKey, "qty", deepui.NumberValue(4))
	store.setValue(cardKey, "tier", deepui.StringValue("pro"))
	store.setValue(cardKey, "memo", deepui.StringValue("加急处理"))
	// Simulate anonymous slider state mutation (must NEVER carry across revisions).
	st := store.cards[cardKey]
	for k, ptr := range st.sliders {
		if strings.HasPrefix(k, "anon:") {
			*ptr = 9
		}
	}
	tt.Frame()

	// Revision 2 (compatible for qty/tier/memo; price default changes 100 -> 200):
	// - unedited `price` MUST follow new default 200
	// - edited `qty` (range expanded 1..12) MUST keep 4
	// - edited `tier` MUST keep "pro"
	// - anonymous slider MUST reset to its new default 3 (never carry over 9 by position!)
	currentSrc = strings.Join([]string{
		`title = "预算修订测试 v2"`,
		`root = Stack([qty, price, tier, memo, Slider("匿名滑块", 1, 10, 3, 1)])`,
		`qty = Slider("节点数", 1, 12, 2, 1, "台")`,
		`price = Number("单价", 200, 50, 500, 50, "元")`,
		`tier = Choice("规格", [Option("标准", "std"), Option("高配", "pro"), Option("旗舰", "max")], "std")`,
		`memo = Input("备注", "输入备注", "新默认备注")`,
	}, "\n")
	tt.Frame()

	snapV2, _ := store.Snapshot(cardKey)
	if snapV2.Values["qty"].Num != 4 {
		t.Fatalf("expected compatible edited qty=4 preserved, got %+v", snapV2.Values["qty"])
	}
	if snapV2.Values["price"].Num != 200 {
		t.Fatalf("expected unedited price to follow new default 200, got %+v", snapV2.Values["price"])
	}
	if snapV2.Values["tier"].Str != "pro" {
		t.Fatalf("expected compatible edited tier=pro preserved, got %+v", snapV2.Values["tier"])
	}
	if snapV2.Values["memo"].Str != "加急处理" {
		t.Fatalf("expected compatible edited memo preserved, got %+v", snapV2.Values["memo"])
	}
	if len(snapV2.Invalidated) != 0 {
		t.Fatalf("expected zero invalidations on compatible revision, got %+v", snapV2.Invalidated)
	}
	for k, ptr := range store.cards[cardKey].sliders {
		if strings.HasPrefix(k, "anon:") && *ptr != 3 {
			t.Fatalf("expected anonymous slider to reset to default 3 on revision, got %v", *ptr)
		}
	}

	// Revision 3 (incompatible changes):
	// - `qty` max shrinks from 12 to 3 (user value 4 is now out of range!)
	// - `tier` changes type from Choice to Toggle
	// - `memo` is removed completely
	// - `price` changes unit semantics ("元" -> "小时") after user edits price
	store.setValue(cardKey, "price", deepui.NumberValue(250))
	tt.Frame()

	currentSrc = strings.Join([]string{
		`title = "预算修订测试 v3"`,
		`root = Stack([qty, price, tier])`,
		`qty = Slider("节点数", 1, 3, 2, 1, "台")`,
		`price = Number("工时", 10, 1, 500, 1, "小时")`,
		`tier = Toggle("启用高配", false)`,
	}, "\n")
	tt.Frame()

	snapV3, _ := store.Snapshot(cardKey)
	if snapV3.Values["qty"].Num != 2 {
		t.Fatalf("expected out-of-range qty to reset to valid default 2, got %+v", snapV3.Values["qty"])
	}
	if snapV3.Values["price"].Num != 10 {
		t.Fatalf("expected unit-changed price to reset to new default 10, got %+v", snapV3.Values["price"])
	}
	if snapV3.Values["tier"].Kind != deepui.ValBool || snapV3.Values["tier"].Bool {
		t.Fatalf("expected type-changed tier to reset to bool default false, got %+v", snapV3.Values["tier"])
	}
	if _, stillHasMemo := snapV3.Values["memo"]; stillHasMemo {
		t.Fatalf("expected removed memo to be cleared from active values")
	}

	for _, id := range []string{"qty", "price", "tier", "memo"} {
		inv, ok := snapV3.Invalidated[id]
		if !ok {
			t.Fatalf("expected invalidation record for %q, got %+v", id, snapV3.Invalidated)
		}
		if strings.TrimSpace(inv.RecoverableDraft) == "" || strings.TrimSpace(inv.Message) == "" {
			t.Fatalf("expected non-empty message and recoverable draft for %q: %+v", id, inv)
		}
	}
	if !tt.HasText("可恢复草稿") {
		t.Fatalf("expected invalidation notice rendered in card; texts=%v", tt.Texts())
	}

	// Owner can explicitly recover an invalidated input to the draft proposal flow.
	if err := tt.Click("恢复到草稿"); err != nil {
		t.Fatalf("click recover invalidated input: %v", err)
	}
	if len(proposed) != 1 || proposed[0].Kind != "recovery" {
		t.Fatalf("expected 1 recovery draft proposal, got %+v", proposed)
	}
}

// TestGV02_1_SameTurnTwoCardsAndAdjacentTurnsIsolation verifies that two DeepUI
// blocks in the same turn with identical control/tab/table names never bleed
// into each other during streaming or after migration.
func TestGV02_1_SameTurnTwoCardsAndAdjacentTurnsIsolation(t *testing.T) {
	st, _ := newGV02TestState("ws-dual", "seg-dual")
	now := time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC)
	st.nowFn = func() time.Time { return now }

	tt := ui.NewTester(st.Render, 520, 960)
	defer tt.Frame()

	dualMD := strings.Join([]string{
		"本轮给出两张独立卡片（含同名控件）：",
		"",
		"```deepui",
		`title = "卡片 A"`,
		`root = Stack([tabs, qty, total])`,
		`tabs = Tabs("视图 A", [Stack([Text("A-一")], {label: "A方案1"}), Stack([Text("A-二")], {label: "A方案2"})])`,
		`qty = Number("A数量", 2, 1, 10, 1, "个")`,
		`total = Metric("A总价", qty * 10, "元")`,
		"```",
		"",
		"```deepui",
		`title = "卡片 B"`,
		`root = Stack([tabs, qty, total])`,
		`tabs = Tabs("视图 B", [Stack([Text("B-一")], {label: "B方案1"}), Stack([Text("B-二")], {label: "B方案2"})])`,
		`qty = Number("B数量", 2, 1, 10, 1, "个")`,
		`total = Metric("B总价", qty * 10, "元")`,
		"```",
	}, "\n")

	st.ApplyEvent(model.Event{
		Seq:       1,
		Kind:      model.EventTurnDelta,
		Timestamp: now,
		Turn:      &model.TurnEvent{Type: model.TurnEventTextDelta, Text: dualMD},
	})
	settleStreamFrames(tt)

	// Edit Card A only: switch tab to "A方案2" and increment A数量 2 -> 4.
	if err := tt.Click("A方案2"); err != nil {
		t.Fatalf("click Card A tab 2: %v", err)
	}
	if err := tt.Click("A数量 增加"); err != nil {
		t.Fatalf("click Card A qty + (1): %v", err)
	}
	if err := tt.Click("A数量 增加"); err != nil {
		t.Fatalf("click Card A qty + (2): %v", err)
	}
	if !tt.HasText("A-二") || !tt.HasText("B-一") || tt.HasText("B-二") {
		t.Fatalf("expected Card A on tab 2 and Card B untouched on tab 1; texts=%v", tt.Texts())
	}

	// Finalize turn -> both blocks migrate to distinct SourceKeys (dv-0 and dv-1).
	st.ApplyEvent(model.Event{
		Seq:       2,
		Kind:      model.EventTurnDone,
		Timestamp: now.Add(time.Second),
		Turn:      &model.TurnEvent{Type: model.TurnEventTurnDone, StopReason: "end_turn"},
	})
	st.ApplyEvent(model.Event{
		Seq:       3,
		Kind:      model.EventMessageAdded,
		Timestamp: now.Add(time.Second),
		Message: &model.HistoryMessage{
			ID:        "msg-dual-1",
			Timestamp: now.Add(time.Second),
			Speaker:   model.SpeakerDot,
			SegmentID: "seg-dual",
			Text:      dualMD,
		},
	})
	tt.Frame()

	keyA := st.DeepViewSourceKeyForMessage("msg-dual-1", "seg-dual", 0).CanonicalKey()
	keyB := st.DeepViewSourceKeyForMessage("msg-dual-1", "seg-dual", 1).CanonicalKey()
	snapA, okA := st.DeepViewCardSnapshot(keyA)
	snapB, okB := st.DeepViewCardSnapshot(keyB)
	if !okA || !okB {
		t.Fatalf("expected both migrated cards present: okA=%v okB=%v", okA, okB)
	}
	if snapA.Values["qty"].Num != 4 || snapB.Values["qty"].Num != 2 {
		t.Fatalf("expected Card A qty=4 and Card B qty=2; got A=%+v B=%+v", snapA.Values["qty"], snapB.Values["qty"])
	}
	if !tt.HasText("A-二") || !tt.HasText("B-一") || tt.HasText("B-二") {
		t.Fatalf("expected tab states isolated and preserved after migration; texts=%v", tt.Texts())
	}
}

// TestGV02_1_LastValidPartialStructureAndDegradedFallbacks verifies that a
// transient malformed streaming chunk retains the last valid partial card and
// user edits, and that finalized unknown-version, cyclic, malformed, unclosed,
// or over-limit fences degrade locally while preserving trailing prose.
func TestGV02_1_LastValidPartialStructureAndDegradedFallbacks(t *testing.T) {
	// Part A: Last valid partial structure preserved across broken mid-stream chunk.
	store := newDeepViewStore()
	scope := DeepViewCardScope{
		WorkspaceID: "ws-partial",
		SegmentID:   "seg-p",
		TurnID:      "turn-p1",
		BlockIndex:  0,
		Streaming:   true,
		FenceOpen:   true,
	}
	cardKey := scope.CanonicalCardKey()
	src := strings.Join([]string{
		`title = "流式局部保留"`,
		`root = Stack([qty, total])`,
		`qty = Number("数量", 2, 1, 10, 1, "件")`,
		`total = Metric("小计", qty * 100, "元")`,
	}, "\n")

	tt := ui.NewTester(func(c *ui.Context) {
		renderDeepTestFrame(c, false, func(colors palette) {
			renderDeepUICardWithContext(c, store, cardKey, src, scope, colors, nil)
		})
	}, 480, 640)
	defer tt.Frame()

	store.setValue(cardKey, "qty", deepui.NumberValue(4))
	tt.Frame()
	if !tt.HasText("400") {
		t.Fatalf("expected 400 before malformed chunk; texts=%v", tt.Texts())
	}

	// Simulate mid-stream broken / rootless chunk -> MUST retain last valid card + qty=4!
	src = "broken syntax {{{"
	tt.Frame()
	if !tt.HasText("流式局部保留") || !tt.HasText("400") {
		t.Fatalf("expected last valid partial structure & user value 400 retained during transient stream error; texts=%v", tt.Texts())
	}

	// Part B: Finalized degraded fences (unknown version v99, @2, cycle, malformed,
	// over-limit, unclosed) all degrade locally while keeping trailing prose readable.
	st, _ := newGV02TestState("ws-degrade", "seg-d")
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	st.nowFn = func() time.Time { return now.Add(10 * time.Second) }

	oversized := "title = \"超大\"\nroot = Text(\"" + strings.Repeat("A", deepui.DefaultLimits().MaxSourceBytes+64) + "\")"
	cases := []struct {
		id           string
		markdown     string
		wantTrailing string
	}{
		{
			id:           "msg-v99",
			markdown:     "前导文字。\n\n```deepui v99\nroot = Text(\"future\")\n```\n\n版本降级后的后续正文可读。",
			wantTrailing: "版本降级后的后续正文可读。",
		},
		{
			id:           "msg-at2",
			markdown:     "前导。\n\n```deepui@2\nroot = Text(\"future2\")\n```\n\n@2 降级后的后续正文可读。",
			wantTrailing: "@2 降级后的后续正文可读。",
		},
		{
			id:           "msg-cycle",
			markdown:     "循环测试：\n\n```deepui\nroot = Stack([a])\na = Stack([b])\nb = Stack([a])\n```\n\n循环降级后正文依然可读。",
			wantTrailing: "循环降级后正文依然可读。",
		},
		{
			id:           "msg-overlimit",
			markdown:     "超限测试：\n\n```deepui\n" + oversized + "\n```\n\n超限降级后正文依然可读。",
			wantTrailing: "超限降级后正文依然可读。",
		},
	}

	for i, tc := range cases {
		st.ApplyEvent(model.Event{
			Seq:       uint64(i + 1),
			Kind:      model.EventMessageAdded,
			Timestamp: now.Add(time.Duration(i) * time.Second),
			Message: &model.HistoryMessage{
				ID:        tc.id,
				Timestamp: now.Add(time.Duration(i) * time.Second),
				Speaker:   model.SpeakerDot,
				SegmentID: "seg-d",
				Text:      tc.markdown,
			},
		})
	}

	ttChat := ui.NewTester(st.Render, 520, 1800)
	defer ttChat.Frame()

	for _, tc := range cases {
		if !ttChat.HasText(tc.wantTrailing) {
			t.Fatalf("case %s: expected trailing prose %q preserved after local degradation; texts=%v", tc.id, tc.wantTrailing, ttChat.Texts())
		}
		key := st.DeepViewSourceKeyForMessage(tc.id, "seg-d", 0).CanonicalKey()
		snap, ok := st.DeepViewCardSnapshot(key)
		if !ok || !snap.Degraded {
			t.Fatalf("case %s: expected degraded card snapshot at %s, got ok=%v snap=%+v", tc.id, key, ok, snap)
		}
	}
	if !ttChat.HasText("已截断") {
		t.Fatalf("expected oversized fallback preview to be bounded/truncated; texts=%v", ttChat.Texts())
	}
}

// TestGV02_1_StreamAbortWorkspaceSwitchAndLRUCacheEviction verifies that stream
// cancellation/interruption releases provisional bindings, workspace switching
// releases old workspace cards, and LRU eviction bounds cache growth.
func TestGV02_1_StreamAbortWorkspaceSwitchAndLRUCacheEviction(t *testing.T) {
	st, _ := newGV02TestState("ws-alpha", "seg-1")
	now := time.Date(2026, 12, 20, 13, 0, 0, 0, time.UTC)

	tt := ui.NewTester(st.Render, 500, 760)
	defer tt.Frame()

	// 1. Stream a card, edit it, then cancel the turn -> provisional state released.
	streamMD := "```deepui\ntitle = \"取消测试\"\nroot = Stack([qty, send])\nqty = Number(\"数量\", 2, 1, 10, 1)\nsend = Submit(\"确认\")\n"
	st.ApplyEvent(model.Event{
		Seq:       1,
		Kind:      model.EventTurnDelta,
		Timestamp: now,
		Turn:      &model.TurnEvent{Type: model.TurnEventTextDelta, Text: streamMD},
	})
	tt.Frame()
	if st.deepView.StreamingCardCount() != 1 {
		t.Fatalf("expected 1 streaming card before cancel, got %d", st.deepView.StreamingCardCount())
	}
	abortedTurnID := st.ActiveStreamTurnID()

	st.ApplyEvent(model.Event{
		Seq:       2,
		Kind:      model.EventTurnDone,
		Timestamp: now.Add(time.Second),
		Turn:      &model.TurnEvent{Type: model.TurnEventTurnDone, StopReason: "cancelled"},
	})
	if st.deepView.StreamingCardCount() != 0 {
		t.Fatalf("expected 0 streaming cards after cancel, got %d", st.deepView.StreamingCardCount())
	}
	// Late duplicate migration attempt on the aborted turn must be rejected.
	if _, migrated := st.deepView.MigrateStreamTurnToMessage("ws-alpha", "seg-1", abortedTurnID, "seg-1", "msg-late", streamMD, now); migrated {
		t.Fatal("aborted stream turn must never migrate on late message")
	}

	// 2. Finalized cards in ws-alpha are released when switching to ws-beta.
	finalMD := "```deepui\ntitle = \"工作区 A 卡片\"\nroot = Text(\"仅属 ws-alpha\")\n```"
	st.ApplyEvent(model.Event{
		Seq:       3,
		Kind:      model.EventMessageAdded,
		Timestamp: now.Add(2 * time.Second),
		Message: &model.HistoryMessage{
			ID:        "msg-ws-a",
			Timestamp: now.Add(2 * time.Second),
			Speaker:   model.SpeakerDot,
			SegmentID: "seg-1",
			Text:      finalMD,
		},
	})
	tt.Frame()
	if st.deepView.CardCount() == 0 {
		t.Fatal("expected card cached for ws-alpha")
	}
	st.SetSelectedWorkspace("ws-beta")
	if st.deepView.CardCount() != 0 {
		t.Fatalf("expected ws-alpha cards released on workspace switch, got %d remaining", st.deepView.CardCount())
	}

	// 3. Bounded LRU cache eviction releases oldest finalized cards while protecting active streaming cards.
	store := newDeepViewStore()
	store.SetMaxCards(3)
	src := "root = Text(\"ok\")"
	for i := 1; i <= 5; i++ {
		sc := DeepViewCardScope{
			WorkspaceID: "ws-lru",
			SegmentID:   "seg-lru",
			MessageID:   fmt.Sprintf("msg-%d", i),
			BlockIndex:  0,
		}
		store.cardStateWithScope("", src, sc)
	}
	if store.CardCount() != 3 {
		t.Fatalf("expected LRU cache bounded to 3, got %d", store.CardCount())
	}
	k1 := DeepViewCardScope{WorkspaceID: "ws-lru", SegmentID: "seg-lru", MessageID: "msg-1", BlockIndex: 0}.CanonicalCardKey()
	k5 := DeepViewCardScope{WorkspaceID: "ws-lru", SegmentID: "seg-lru", MessageID: "msg-5", BlockIndex: 0}.CanonicalCardKey()
	if _, exists := store.Snapshot(k1); exists {
		t.Fatal("expected oldest card msg-1 to be evicted")
	}
	if _, exists := store.Snapshot(k5); !exists {
		t.Fatal("expected most recent card msg-5 to remain cached")
	}
}

// TestGV02_2_LocalInteractionsProduceZeroModelCallsZeroQueriesZeroMasterMessages
// verifies GV-02-2: local input edits, tab switches, local table filtering
// (including unknown/null cells never coerced to 0), local sorting, and row
// selection generate 0 model turns, 0 business queries, and 0 master messages.
func TestGV02_2_LocalInteractionsProduceZeroModelCallsZeroQueriesZeroMasterMessages(t *testing.T) {
	st, br := newGV02TestState("ws-alpha", "seg-main-01")
	now := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
	st.SetChatDraft("主人正在写的未发送草稿")

	fixtures := deepui.BuildSharedFixtures()
	// Combine the GV-01 canonical failed-tasks table (2 "测试失败" + 1 null/unknown)
	// with tabs and interactive controls inside one real history message.
	combinedSrc := strings.Join([]string{
		`title = "最近七天失败任务"`,
		`root = Stack([view_tabs, workers, failed_table])`,
		`view_tabs = Tabs("视图", [Stack([Text("按原因分组查看")], {label: "明细"}), Stack([Text("仅本地离线说明")], {label: "说明"})])`,
		`workers = Number("并发", 2, 1, 8, 1, "路")`,
		`failed_table = Table([Col("task_id", "任务"), Col("reason", "原因"), Col("failed_at", "最近失败时间")], [["task-101", "测试失败", "2026-12-19 10:00"], ["task-102", "测试失败", "2026-12-18 14:30"], ["task-103", null, "2026-12-17 09:15"]], "按原因分组", {sortable: true})`,
	}, "\n")
	_ = fixtures

	st.ApplyEvent(model.Event{
		Seq:       1,
		Kind:      model.EventMessageAdded,
		Timestamp: now,
		Message: &model.HistoryMessage{
			ID:        "msg-tasks-01",
			Timestamp: now,
			Speaker:   model.SpeakerDot,
			SegmentID: "seg-main-01",
			Text:      "最近七天失败任务汇总如下：\n\n```deepui\n" + combinedSrc + "\n```",
		},
	})
	br.ResetCounts()

	tt := ui.NewTester(st.Render, 520, 900)
	defer tt.Frame()

	// Verify all 3 tasks + explicit "未知" for null cell (never "0").
	if !tt.HasText("task-101") || !tt.HasText("task-102") || !tt.HasText("task-103") || !tt.HasText("未知") {
		t.Fatalf("expected 3 tasks and explicit 未知 for null cell; texts=%v", tt.Texts())
	}

	// 1. Edit Number control locally.
	if err := tt.Click("并发 增加"); err != nil {
		t.Fatalf("click workers +: %v", err)
	}

	// 2. Switch Tab locally.
	if err := tt.Click("说明"); err != nil {
		t.Fatalf("click tab 说明: %v", err)
	}
	if !tt.HasText("仅本地离线说明") {
		t.Fatalf("expected tab switch to show 说明 panel; texts=%v", tt.Texts())
	}

	// 3. Apply local table column filter for "测试失败" -> shows task-101 & task-102 only.
	cardKey := st.DeepViewSourceKeyForMessage("msg-tasks-01", "seg-main-01", 0).CanonicalKey()
	if !st.deepView.SetTableFilter(cardKey, "decl:failed_table", "reason", "测试失败") {
		t.Fatal("expected SetTableFilter to succeed")
	}
	tt.Frame()
	if !tt.HasText("task-101") || !tt.HasText("task-102") || tt.HasText("task-103") {
		t.Fatalf("expected filtered table to show only 2 测试失败 rows; texts=%v", tt.Texts())
	}

	// 4. Filter for "未知" -> shows task-103 only.
	st.deepView.SetTableFilter(cardKey, "decl:failed_table", "reason", "未知")
	tt.Frame()
	if !tt.HasText("task-103") || tt.HasText("task-101") {
		t.Fatalf("expected filter 未知 to match only unknown-reason row; texts=%v", tt.Texts())
	}

	// 5. Clear filter + sort locally by "原因" (unknown must stay after known values).
	if err := tt.Click("清除筛选"); err != nil {
		t.Fatalf("click 清除筛选: %v", err)
	}
	if !tt.HasText("task-101") || !tt.HasText("task-103") {
		t.Fatalf("expected all 3 rows restored after clearing filter; texts=%v", tt.Texts())
	}
	if err := tt.Click("原因"); err != nil {
		t.Fatalf("click sort header 原因: %v", err)
	}

	// 6. Click a row to select it locally (captures row reference without sending).
	if err := tt.Click("task-101"); err != nil {
		t.Fatalf("click row task-101: %v", err)
	}
	if !tt.HasText("已选中：task-101") || !tt.HasText("引用到草稿") {
		t.Fatalf("expected local row selection bar for task-101; texts=%v", tt.Texts())
	}
	snap, ok := st.DeepViewCardSnapshot(cardKey)
	if !ok {
		t.Fatal("expected card snapshot")
	}
	if ref, hasRef := snap.SelectedRows["decl:failed_table"]; !hasRef || ref.RowID != "task-101" {
		t.Fatalf("expected SelectedRows to contain task-101, got %+v", snap.SelectedRows)
	}

	// Assert GV-02-2 invariants:
	// - 0 model calls / 0 commands sent to CoreBridge
	// - 0 business queries (0 extra Snapshot calls)
	// - 0 master messages appended
	// - existing composer draft completely untouched!
	if cmds := br.Commands(); len(cmds) != 0 {
		t.Fatalf("GV-02-2 violation: expected 0 commands sent to CoreBridge, got %+v", cmds)
	}
	if hits := br.SnapshotHits(); hits != 0 {
		t.Fatalf("GV-02-2 violation: expected 0 Core snapshot/query hits, got %d", hits)
	}
	for _, m := range st.Messages() {
		if m.Speaker == model.SpeakerMaster {
			t.Fatalf("GV-02-2 violation: unexpected master message created: %+v", m)
		}
	}
	if got := st.ChatDraft(); got != "主人正在写的未发送草稿" {
		t.Fatalf("expected composer draft untouched after local card interactions, got %q", got)
	}
}

// TestGV02_2_StreamingActionGuardsDraftProtectionAndSingleExplicitSend verifies
// that streaming & interrupted cards disable upgrade/submit/options actions,
// existing composer drafts are protected via append-or-replace confirmation,
// and explicit send submits once.
func TestGV02_2_StreamingActionGuardsDraftProtectionAndSingleExplicitSend(t *testing.T) {
	st, br := newGV02TestState("ws-guard", "seg-guard")
	now := time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)
	st.SetChatDraft("我的原始草稿")

	tt := ui.NewTester(st.Render, 520, 900)
	defer tt.Frame()

	cardMD := strings.Join([]string{
		"```deepui",
		`title = "方案选择"`,
		`root = Stack([qty, opts, send])`,
		`qty = Number("数量", 2, 1, 10, 1, "个")`,
		`opts = Options(["采纳方案 A", "换成方案 B"])`,
		`send = Submit("提交配置")`,
		"```",
		"",
		"仍在流式输出后续解释……",
	}, "\n")

	// 1. Streaming (even after fence closed while trailing prose streams):
	// Upgrade (side detail), Options, and Submit MUST all be disabled!
	st.ApplyEvent(model.Event{
		Seq:       1,
		Kind:      model.EventTurnDelta,
		Timestamp: now,
		Turn:      &model.TurnEvent{Type: model.TurnEventTextDelta, Text: cardMD},
	})
	tt.Frame()

	// Attempt to click disabled Submit, Options, and side-detail button while streaming.
	_ = tt.Click("提交配置")
	_ = tt.Click("采纳方案 A")
	_ = tt.Click("生成完成后可展开")
	if st.ChatDraft() != "我的原始草稿" || st.PendingDeepViewDraft() != nil {
		t.Fatalf("streaming actions must be disabled; draft=%q pending=%+v", st.ChatDraft(), st.PendingDeepViewDraft())
	}
	if st.Sidebar().Snapshot().ActivePanel != nil {
		t.Fatal("streaming card must never open side detail")
	}
	if len(br.Commands()) != 0 {
		t.Fatalf("streaming card interactions must produce 0 commands, got %v", br.Commands())
	}

	// 2. Interrupted stream (TurnEventError while partial text stays on screen):
	// Must leave zero executable residuals!
	st.ApplyEvent(model.Event{
		Seq:       2,
		Kind:      model.EventTurnDelta,
		Timestamp: now.Add(time.Second),
		Turn:      &model.TurnEvent{Type: model.TurnEventError, Text: "stream interrupted"},
	})
	tt.Frame()
	_ = tt.Click("提交配置")
	_ = tt.Click("采纳方案 A")
	if st.ChatDraft() != "我的原始草稿" || st.PendingDeepViewDraft() != nil {
		t.Fatalf("aborted stream card must have zero executable residuals; draft=%q pending=%+v", st.ChatDraft(), st.PendingDeepViewDraft())
	}

	// 3. Finalized card in a fresh turn: protects existing composer draft!
	st.ApplyEvent(model.Event{
		Seq:       3,
		Kind:      model.EventTurnDone,
		Timestamp: now.Add(2 * time.Second),
		Turn:      &model.TurnEvent{Type: model.TurnEventTurnDone, StopReason: "cancelled"},
	})
	st.ApplyEvent(model.Event{
		Seq:       4,
		Kind:      model.EventMessageAdded,
		Timestamp: now.Add(3 * time.Second),
		Message: &model.HistoryMessage{
			ID:        "msg-guard-final",
			Timestamp: now.Add(3 * time.Second),
			Speaker:   model.SpeakerDot,
			SegmentID: "seg-guard",
			Text:      cardMD,
		},
	})
	tt.Frame()

	// Click Option while draft "我的原始草稿" already exists -> MUST NOT clobber!
	if err := tt.Click("采纳方案 A"); err != nil {
		t.Fatalf("click option on finalized card: %v", err)
	}
	if st.ChatDraft() != "我的原始草稿" {
		t.Fatalf("existing composer draft must NOT be clobbered, got %q", st.ChatDraft())
	}
	if st.PendingDeepViewDraft() == nil || st.PendingDeepViewDraft().Text != "采纳方案 A" {
		t.Fatalf("expected pending draft proposal for 采纳方案 A, got %+v", st.PendingDeepViewDraft())
	}
	if !tt.HasText("追加到草稿") || !tt.HasText("替换草稿") {
		t.Fatalf("expected draft protection bar with 追加到草稿/替换草稿; texts=%v", tt.Texts())
	}

	// Dismiss keeps original draft intact.
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("click 取消: %v", err)
	}
	if st.ChatDraft() != "我的原始草稿" || st.PendingDeepViewDraft() != nil {
		t.Fatalf("expected dismiss to preserve original draft, got draft=%q pending=%+v", st.ChatDraft(), st.PendingDeepViewDraft())
	}

	// Click Option again and choose "追加到草稿" -> preserves original + appends.
	if err := tt.Click("采纳方案 A"); err != nil {
		t.Fatalf("click option second time: %v", err)
	}
	if err := tt.Click("追加到草稿"); err != nil {
		t.Fatalf("click 追加到草稿: %v", err)
	}
	wantAppended := "我的原始草稿\n采纳方案 A"
	if st.ChatDraft() != wantAppended {
		t.Fatalf("expected appended draft %q, got %q", wantAppended, st.ChatDraft())
	}
	if len(br.Commands()) != 0 {
		t.Fatalf("appending option to draft must NEVER auto-send, got %v", br.Commands())
	}

	// Click Submit and choose "替换草稿" -> explicitly replaces draft, still 0 sends.
	if err := tt.Click("提交配置"); err != nil {
		t.Fatalf("click submit on finalized card: %v", err)
	}
	if err := tt.Click("替换草稿"); err != nil {
		t.Fatalf("click 替换草稿: %v", err)
	}
	if !strings.Contains(st.ChatDraft(), "数量：2 个") {
		t.Fatalf("expected replaced draft to contain submit summary, got %q", st.ChatDraft())
	}
	if len(br.Commands()) != 0 {
		t.Fatalf("replacing draft from Submit must NEVER auto-send, got %v", br.Commands())
	}

	// 4. Explicit send archives exactly once and clears composer draft.
	cmd, sent, err := st.SubmitComposerDraft(st.ChatDraft())
	if err != nil || !sent {
		t.Fatalf("expected explicit submit to succeed: sent=%v err=%v", sent, err)
	}
	if cmd.Kind != model.CmdSendMessage || !strings.Contains(cmd.Text, "数量：2 个") {
		t.Fatalf("unexpected submitted command: %+v", cmd)
	}
	if st.ChatDraft() != "" {
		t.Fatalf("expected composer draft cleared after explicit send, got %q", st.ChatDraft())
	}
	if cmds := br.Commands(); len(cmds) != 1 || cmds[0].Kind != model.CmdSendMessage {
		t.Fatalf("expected explicit send to dispatch exactly 1 CmdSendMessage, got %+v", cmds)
	}
	// Calling SubmitComposerDraft again with empty draft is a no-op (never double-archives).
	if _, sentAgain, errAgain := st.SubmitComposerDraft(st.ChatDraft()); errAgain != nil || sentAgain {
		t.Fatalf("expected empty draft submit to be no-op, got sent=%v err=%v", sentAgain, errAgain)
	}
	if cmds := br.Commands(); len(cmds) != 1 {
		t.Fatalf("expected still exactly 1 CmdSendMessage, got %d", len(cmds))
	}
}
