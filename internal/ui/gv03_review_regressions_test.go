package ui

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"dorothy/internal/deepui"
	"dorothy/internal/model"
)

// TestGV03_ReviewRegressions_CodexRefreshInPlaceAndMultiChoice directly verifies
// all 3 Codex Review findings on PR #101:
//  1. RefreshApp rotates NavEpoch & registers the new session without
//     handleViewLifecycle immediately revoking the freshly registered session;
//     stale pre-refresh requests fail closed while the very first post-refresh
//     edit succeeds.
//  2. Incoming projection updates patch keyed DOM nodes in place without
//     detaching the focused input or wiping uncommitted typing / cursor range.
//  3. Multi-select Choice controls render selected state from the current list,
//     dispatch add/remove list payloads on click, and sync bidirectionally.
func TestGV03_ReviewRegressions_CodexRefreshInPlaceAndMultiChoice(t *testing.T) {
	baseTime := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	cardSrc := `title = "任务排查面板"
root = Stack([tags, note_input, workers, total_metric, tasks_tbl])
tags = Choice("标签", [Option("后端", "backend"), Option("前端", "frontend"), Option("测试", "test")], ["backend"], {multi: true})
note_input = Input("排查备注", "初始备注")
workers = Slider("并发数", 1, 8, 2, 1, "路")
total_metric = Metric("估算路数", workers * 10, "分")
tasks_tbl = Table([Col("id", "任务"), Col("status", "状态")], [["t-1", "失败"], ["t-2", "未知"]], "任务列表", {sortable: true})`

	msgs := []model.HistoryMessage{
		{
			ID:        "msg-codex-reg-01",
			SegmentID: "seg-main-01",
			Speaker:   model.SpeakerDot,
			Text:      "```deepui\n" + cardSrc + "\n```",
			Timestamp: baseTime,
		},
	}

	fakeBackend := NewFakeWebViewBackend()
	st, bridge := buildGV03TestState(t, msgs, fakeBackend, baseTime)
	defer st.Shutdown()

	tt := ui.NewTester(st.Render, 1080, 780)
	tt.Frame()

	cardKey := st.DeepViewSourceKeyForMessage("msg-codex-reg-01", "seg-main-01", 0).CanonicalKey()
	sideSnap, err := st.ExpandDeepViewCard(cardKey)
	if err != nil {
		t.Fatalf("ExpandDeepViewCard: %v", err)
	}
	inst := fakeBackend.Instances()[0]
	b1, ok := st.Sidebar().BindingFor(sideSnap.AppID)
	if !ok {
		t.Fatal("missing initial ViewBinding")
	}

	// --- 1. Codex #1: RefreshApp must keep the newly registered post-refresh session live ---
	refSnap, err := st.Sidebar().RefreshApp(sideSnap.AppID, ViewSnapshotProjection{}, false)
	if err != nil {
		t.Fatalf("RefreshApp: %v", err)
	}
	if refSnap.NavEpoch <= b1.NavEpoch {
		t.Fatalf("expected NavEpoch increment on refresh: before=%d after=%d", b1.NavEpoch, refSnap.NavEpoch)
	}
	b2, ok := st.Sidebar().BindingFor(sideSnap.AppID)
	if !ok || b2.Revoked || b2.NavEpoch != refSnap.NavEpoch {
		t.Fatalf("unexpected post-refresh binding: %+v", b2)
	}

	// Stale generation-1 request MUST still fail closed.
	if _, err := mustDispatchDeepViewMsg(t, inst, map[string]any{
		"kind":          "set_control",
		"view_id":       b1.ViewID,
		"generation":    b1.NavEpoch,
		"origin":        b1.Origin,
		"channel_token": b1.ChannelToken,
		"control_id":    "workers",
		"value":         model.ProjectedNumber(4, "4"),
	}); !errors.Is(err, ErrViewChannelRevoked) {
		t.Fatalf("stale pre-refresh message expected ErrViewChannelRevoked, got %v", err)
	}

	// Very first edit after refresh using the new (ViewID, NavEpoch=2, ChannelToken) MUST succeed!
	repPostRefresh, err := mustDispatchDeepViewMsg(t, inst, map[string]any{
		"kind":          "set_control",
		"view_id":       b2.ViewID,
		"generation":    b2.NavEpoch,
		"origin":        b2.Origin,
		"channel_token": b2.ChannelToken,
		"control_id":    "workers",
		"value":         model.ProjectedNumber(5, "5"),
	})
	if err != nil || !repPostRefresh.OK || repPostRefresh.Projection == nil {
		t.Fatalf("first post-refresh edit failed: rep=%+v err=%v", repPostRefresh, err)
	}
	snapAfterRefresh, _ := st.DeepViewCardSnapshot(cardKey)
	if snapAfterRefresh.Values["workers"].Num != 5 {
		t.Fatalf("post-refresh edit did not update native card state: got %+v", snapAfterRefresh.Values["workers"])
	}

	// --- 2. Codex #3 (Go host layer): Multi-choice rejects single string, accepts list, syncs bidirectionally ---
	if _, err := mustDispatchDeepViewMsg(t, inst, map[string]any{
		"kind":          "set_control",
		"view_id":       b2.ViewID,
		"generation":    b2.NavEpoch,
		"origin":        b2.Origin,
		"channel_token": b2.ChannelToken,
		"control_id":    "tags",
		"value":         model.ProjectedString("test"),
	}); !errors.Is(err, ErrDeepViewInvalidControl) {
		t.Fatalf("multi-choice single string expected ErrDeepViewInvalidControl, got %v", err)
	}

	repMultiAdd, err := mustDispatchDeepViewMsg(t, inst, map[string]any{
		"kind":          "set_control",
		"view_id":       b2.ViewID,
		"generation":    b2.NavEpoch,
		"origin":        b2.Origin,
		"channel_token": b2.ChannelToken,
		"control_id":    "tags",
		"value":         model.ProjectedList(model.ProjectedString("backend"), model.ProjectedString("test")),
	})
	if err != nil || !repMultiAdd.OK || repMultiAdd.Projection == nil {
		t.Fatalf("multi-choice list update failed: rep=%+v err=%v", repMultiAdd, err)
	}
	snapMulti, _ := st.DeepViewCardSnapshot(cardKey)
	if snapMulti.Values["tags"].Kind != deepui.ValList || len(snapMulti.Values["tags"].List) != 2 {
		t.Fatalf("multi-choice update did not sync to native card: got %+v", snapMulti.Values["tags"])
	}

	// Native -> Side sync for multi-choice.
	if err := st.SetDeepViewControlValue(cardKey, "tags", model.ProjectedList(model.ProjectedString("frontend"))); err != nil {
		t.Fatalf("native multi-choice SetDeepViewControlValue: %v", err)
	}
	projNativeMulti, _ := st.ComputeDeepViewCardProjection(cardKey)
	if projNativeMulti.Values["tags"].Kind != model.ProjectedValList || len(projNativeMulti.Values["tags"].List) != 1 || projNativeMulti.Values["tags"].List[0].Str != "frontend" {
		t.Fatalf("native multi-choice projection mismatch: %+v", projNativeMulti.Values["tags"])
	}

	// --- 3. Codex #2 & #3 (Embedded JS runtime verification) ---
	htmlDoc := inst.HTML()
	for _, marker := range []string{
		"patchMountedInPlace",
		"captureFocusSnapshot",
		"restoreFocusSnapshot",
		"extractChoiceList",
		`data-choice-multi`,
		`aria-pressed`,
		`liveDrafts`,
	} {
		if !strings.Contains(htmlDoc, marker) {
			t.Errorf("rendered HTML missing in-place/multi-choice marker %q", marker)
		}
	}

	if nodePath, err := exec.LookPath("node"); err == nil && nodePath != "" {
		verifyDeepViewSideJSRuntimeWithNode(t, nodePath, st, cardKey, inst, b2)
	}

	if bridge.actionCalls.Load() != 0 || bridge.sentCommandCount() != 0 {
		t.Fatalf("expected zero Core business calls or wakes, got actions=%d cmds=%d", bridge.actionCalls.Load(), bridge.sentCommandCount())
	}
}

func extractInlineScriptFromHTML(t *testing.T, htmlDoc string) string {
	t.Helper()
	const openTag = "<script>\n"
	const closeTag = "\n</script>"
	start := strings.Index(htmlDoc, openTag)
	if start < 0 {
		t.Fatal("missing <script> tag in rendered DeepUI HTML")
	}
	body := htmlDoc[start+len(openTag):]
	end := strings.Index(body, closeTag)
	if end < 0 {
		t.Fatal("missing </script> tag in rendered DeepUI HTML")
	}
	return body[:end]
}

// verifyDeepViewSideJSRuntimeWithNode runs the REAL generated inline JS inside
// Node with a minimal DOM mock to prove:
//   - Mid-edit typing, focus, and caret selectionStart/selectionEnd survive an
//     in-place __dorothyDeepViewApplyUpdate push while sibling metrics update.
//   - Multi-choice buttons render active state from list values and dispatch
//     valid add/remove list payloads accepted by Go's HandleMessage.
func verifyDeepViewSideJSRuntimeWithNode(t *testing.T, nodePath string, st *State, cardKey string, inst *FakeWebViewInstance, binding ViewBinding) {
	t.Helper()
	// Reset tags back to ["backend"] before rendering fresh HTML for JS verification.
	if err := st.SetDeepViewControlValue(cardKey, "tags", model.ProjectedList(model.ProjectedString("backend"))); err != nil {
		t.Fatalf("reset tags: %v", err)
	}
	projBefore, _ := st.ComputeDeepViewCardProjection(cardKey)
	boot := DeepViewSideBootstrap{
		AppID:           binding.AppID,
		ViewID:          binding.ViewID,
		Generation:      binding.NavEpoch,
		Origin:          binding.Origin,
		ChannelToken:    binding.ChannelToken,
		GeneratedViewID: projBefore.GeneratedViewID,
		SnapshotID:      projBefore.SnapshotID,
		PresentationRev: projBefore.PresentationRev,
		Theme:           projBefore.Theme,
		FontSize:        projBefore.FontSize,
	}
	freshHTML := RenderDeepViewSideAppHTML(projBefore, boot, false)
	inlineJS := extractInlineScriptFromHTML(t, freshHTML)

	// Prepare a second projection where sibling workers changed (5 -> 7) while user types in note_input.
	if err := st.SetDeepViewControlValue(cardKey, "workers", model.ProjectedNumber(7, "7")); err != nil {
		t.Fatalf("update workers for mid-edit push: %v", err)
	}
	projMidEdit, _ := st.ComputeDeepViewCardProjection(cardKey)
	midEditJSON, _ := json.Marshal(projMidEdit)

	// Harness executes inlineJS, verifies mid-edit focus/caret/draft survival AND captures multi-choice add/remove messages.
	harness := `
const dispatched = [];
class MockNode {
  constructor(tag) {
    this.tagName = String(tag || "DIV").toUpperCase();
    this.attrs = Object.create(null);
    this.children = [];
    this.listeners = Object.create(null);
    this.style = { setProperty: () => {} };
    this.className = "";
    this._text = "";
    this.value = "";
    this.type = "";
    this.checked = false;
    this.selectionStart = 0;
    this.selectionEnd = 0;
    this.selectionDirection = "none";
  }
  set textContent(v) { this._text = String(v); if (v === "") this.children = []; }
  get textContent() { return this._text; }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return Object.prototype.hasOwnProperty.call(this.attrs, k) ? this.attrs[k] : null; }
  appendChild(ch) {
    if (ch && ch.tagName === "#FRAGMENT") {
      for (const c of ch.children) this.children.push(c);
      ch.children = [];
      return ch;
    }
    this.children.push(ch);
    return ch;
  }
  addEventListener(ev, fn) { (this.listeners[ev] = this.listeners[ev] || []).push(fn); }
  trigger(ev) { for (const fn of (this.listeners[ev] || [])) fn(); }
  focus() { document.activeElement = this; }
  setSelectionRange(s, e, d) { this.selectionStart = s; this.selectionEnd = e; this.selectionDirection = d || "none"; }
  querySelectorAll(sel) {
    const m = /^\[([^\]]+)\]$/.exec(sel);
    const attr = m ? m[1] : null;
    const out = [];
    const walk = (n) => {
      for (const c of n.children) {
        if (attr && c.getAttribute(attr) !== null) out.push(c);
        walk(c);
      }
    };
    walk(this);
    return out;
  }
}
const rootEl = new MockNode("div");
rootEl.setAttribute("id", "doro-deepview-root");
global.Option = function(label, val) { const n = new MockNode("option"); n.textContent = label; n.value = val; return n; };
global.document = {
  documentElement: new MockNode("html"),
  activeElement: null,
  getElementById: (id) => id === "doro-deepview-root" ? rootEl : null,
  createElement: (tag) => new MockNode(tag),
  createDocumentFragment: () => new MockNode("#fragment"),
};
global.window = {
  scrollY: 0,
  scrollTo: () => {},
  __dorothyDeepViewBridge: {
    dispatch: (raw) => {
      dispatched.push(JSON.parse(raw));
      const msg = JSON.parse(raw);
      // Mirror host updating state.values so the second click observes the updated list.
      if (msg.kind === "set_control" && msg.control_id === "tags" && msg.value) {
        const next = JSON.parse(JSON.stringify(window.__dorothyDeepViewState));
        next.values.tags = msg.value;
        return JSON.stringify({ ok: true, kind: "set_control", projection: next });
      }
      return JSON.stringify({ ok: true });
    }
  }
};
` + inlineJS + `
function byKey(k) {
  return rootEl.querySelectorAll("[data-dv-key]").find(n => n.getAttribute("data-dv-key") === k);
}
// 1. Verify mid-edit typing + focus + cursor survive in-place __dorothyDeepViewApplyUpdate!
const noteInput = byKey("ctrl:note_input");
if (!noteInput) throw new Error("missing ctrl:note_input");
noteInput.focus();
noteInput.value = "正在输入未提交内容";
noteInput.setSelectionRange(2, 6, "forward");
noteInput.trigger("input");

const nextProj = ` + string(midEditJSON) + `;
window.__dorothyDeepViewApplyUpdate(nextProj);

const noteInputAfter = byKey("ctrl:note_input");
if (noteInputAfter !== noteInput) throw new Error("focused input node was detached/rebuilt instead of patched in place");
if (document.activeElement !== noteInput) throw new Error("focus lost on mid-edit update");
if (noteInput.value !== "正在输入未提交内容") throw new Error("uncommitted typing wiped: " + noteInput.value);
if (noteInput.selectionStart !== 2 || noteInput.selectionEnd !== 6) throw new Error("caret range lost");
const workersValLabel = byKey("ctrl-val:workers");
if (!workersValLabel || workersValLabel.textContent !== "7 路") throw new Error("sibling slider label did not patch in place: " + (workersValLabel && workersValLabel.textContent));

// 2. Verify multi-choice initial render & add/remove clicks dispatch valid list payloads!
const btnBackend = byKey("choice:tags:0");
const btnTest = byKey("choice:tags:2");
if (!btnBackend || btnBackend.getAttribute("aria-pressed") !== "true") throw new Error("backend should start selected");
if (!btnTest || btnTest.getAttribute("aria-pressed") !== "false") throw new Error("test should start unselected");

(async () => {
  btnTest.trigger("click");
  await new Promise(r => setTimeout(r, 10));
  if (btnTest.getAttribute("aria-pressed") !== "true") throw new Error("test did not activate after add click");
  btnBackend.trigger("click");
  await new Promise(r => setTimeout(r, 10));
  if (btnBackend.getAttribute("aria-pressed") !== "false") throw new Error("backend did not deactivate after remove click");
  console.log(JSON.stringify(dispatched));
})().catch(e => { console.error(e); process.exit(1); });
`

	scriptPath := filepath.Join(t.TempDir(), "gv03_harness.js")
	if err := os.WriteFile(scriptPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write JS harness: %v", err)
	}
	cmd := exec.Command(nodePath, scriptPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node JS runtime verification failed: %v\noutput:\n%s", err, string(out))
	}
	var dispatched []map[string]any
	if err := json.Unmarshal(out, &dispatched); err != nil {
		t.Fatalf("parse dispatched JS messages: %v\nraw:\n%s", err, string(out))
	}
	if len(dispatched) != 2 {
		t.Fatalf("expected 2 multi-choice dispatches (add + remove), got %d: %v", len(dispatched), dispatched)
	}
	// Replay BOTH real JS-emitted payloads directly through Go's FakeWebViewInstance.SimulateMessage!
	for i, msg := range dispatched {
		rep, callErr := mustDispatchDeepViewMsg(t, inst, msg)
		if callErr != nil || !rep.OK {
			t.Fatalf("JS-emitted multi-choice message #%d rejected by Go host: rep=%+v err=%v msg=%v", i, rep, callErr, msg)
		}
	}
	finalSnap, _ := st.DeepViewCardSnapshot(cardKey)
	if finalSnap.Values["tags"].Kind != deepui.ValList || len(finalSnap.Values["tags"].List) != 1 || finalSnap.Values["tags"].List[0].Str != "test" {
		t.Fatalf("after JS add(test) + remove(backend), expected native card tags=[test], got %+v", finalSnap.Values["tags"])
	}
}
