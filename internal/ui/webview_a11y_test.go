package ui

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"dorothy/internal/model"
)

func TestWebViewA11y_SharedHelpers(t *testing.T) {
	css := buildWebViewFocusVisibleCSS("var(--doro-primary)")
	for _, want := range []string{
		"a:focus-visible",
		"button:focus-visible",
		"input:focus-visible",
		"select:focus-visible",
		"textarea:focus-visible",
		`[role="tab"]:focus-visible`,
		`[role="switch"]:focus-visible`,
		`[tabindex]:focus-visible`,
		"outline: 2px solid var(--doro-primary);",
		"outline-offset: 2px;",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("buildWebViewFocusVisibleCSS missing %q in:\n%s", want, css)
		}
	}

	fallbackCSS := buildWebViewFocusVisibleCSS("   ")
	if !strings.Contains(fallbackCSS, "outline: 2px solid #A83862;") {
		t.Errorf("expected fallback accent color in CSS, got: %s", fallbackCSS)
	}

	js := buildWebViewTablistControllerJS()
	for _, want := range []string{
		"window.__dorothyBindTablistKeyboard",
		"ev.ctrlKey || ev.metaKey || ev.altKey",
		`target.tagName === "INPUT" || target.tagName === "TEXTAREA"`,
		`"ArrowRight"`,
		`"ArrowLeft"`,
		`"Home"`,
		`"End"`,
		`setAttribute("aria-selected"`,
		`setAttribute("tabindex"`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("buildWebViewTablistControllerJS missing %q", want)
		}
	}
}

func TestWebViewA11y_KanbanFocusStyles(t *testing.T) {
	for _, dark := range []bool{false, true} {
		htmlDoc := RenderKanbanDocument(nil, "", "", "v1", 1, "local", dark)
		wantCSS := buildWebViewFocusVisibleCSS("var(--doro-focus)")
		if !strings.Contains(htmlDoc, wantCSS) {
			t.Errorf("dark=%v: Kanban HTML missing shared :focus-visible CSS %q", dark, wantCSS)
		}
	}
}

func TestWebViewA11y_DeepUISideAppMarkupAndWiring(t *testing.T) {
	proj := DeepViewComputedProjection{
		GeneratedViewID: "gv-a11y",
		SnapshotID:      "snap-a11y",
		PresentationRev: 1,
		Title:           "A11y Test View",
		Theme:           "light",
		TableOrder:      []string{"t1"},
		Tables: map[string]DeepViewComputedTable{
			"t1": {
				TableKey:        "t1",
				NodeID:          "tbl1",
				Sortable:        true,
				SortColumnIndex: 0,
				SortAsc:         true,
				Columns: []model.ProjectedTableColumn{
					{Key: "name", Label: "名称", Sortable: true},
					{Key: "score", Label: "分数", Sortable: true},
				},
				VisibleRows: []DeepViewComputedRow{
					{
						RowID:    "row-1",
						Selected: true,
						Cells:    []DeepViewComputedCell{{Display: "Alpha"}, {Display: "95"}},
					},
					{
						RowID:    "row-2",
						Selected: false,
						Cells:    []DeepViewComputedCell{{Display: "Beta"}, {Display: "80"}},
					},
				},
				SelectedRowID: "row-1",
			},
		},
	}
	boot := DeepViewSideBootstrap{
		ViewID:          "view-1",
		Generation:      1,
		Origin:          "local",
		GeneratedViewID: "gv-a11y",
		SnapshotID:      "snap-a11y",
	}

	for _, dark := range []bool{false, true} {
		htmlDoc := RenderDeepViewSideAppHTML(proj, boot, dark)
		for _, want := range []string{
			buildWebViewFocusVisibleCSS("var(--dv-focus)"),
			"window.__dorothyBindTablistKeyboard",
			`window.__dorothyBindTablistKeyboard(document, '[role="tab"][data-dv-key^="tab:"]'`,
			// SSR sortable headers & keyboard-focusable rows
			`<th aria-sort="ascending">名称</th>`,
			`<th aria-sort="none">分数</th>`,
			`tabindex="0" aria-selected="true" data-dv-key="table-row:t1:row-1" data-row-id="row-1"`,
			`tabindex="0" aria-selected="false" data-dv-key="table-row:t1:row-2" data-row-id="row-2"`,
			// Runtime table row keyboard wiring
			`tr.setAttribute("tabindex", "0");`,
			`tr.setAttribute("aria-selected", r.selected ? "true" : "false");`,
			`tr.setAttribute("data-dv-key", "table-row:" + td.table_key + ":" + rowKey);`,
			`ev.key === "Enter" || ev.key === " " || ev.key === "Spacebar"`,
			`ev.preventDefault();`,
			// Runtime tabs ARIA wiring
			`bar.setAttribute("role", "tablist");`,
			`btn.setAttribute("role", "tab");`,
			`btn.setAttribute("aria-selected", isActive ? "true" : "false");`,
			`btn.setAttribute("tabindex", isActive ? "0" : "-1");`,
			`btn.setAttribute("aria-controls", panelID);`,
			`panel.setAttribute("role", "tabpanel");`,
			`panel.setAttribute("aria-labelledby", domPrefix + "-tab-" + idx);`,
			`panel.hidden = true;`,
			// Runtime progressbar ARIA wiring (render & patch)
			`pr.setAttribute("role", "progressbar");`,
			`pr.setAttribute("aria-valuemin", String(pm.min));`,
			`pr.setAttribute("aria-valuemax", String(pm.max));`,
			`pr.setAttribute("aria-valuenow", String(pm.now));`,
			`pr.setAttribute("aria-label", pm.label);`,
			`prEl.setAttribute("role", "progressbar");`,
			// Runtime sortable header aria-sort (render & patch)
			`th.setAttribute("aria-sort", sortState);`,
			`thEl.setAttribute("aria-sort", sortVal);`,
		} {
			if !strings.Contains(htmlDoc, want) {
				t.Errorf("dark=%v: DeepUI Side App HTML missing %q", dark, want)
			}
		}
	}
}

func TestWebViewA11y_KanbanDeliverablesTablistAndFocus(t *testing.T) {
	snap := TaskDeliverableSnapshot{
		TaskID:      "task-a11y",
		TaskVersion: 1,
		Title:       "Deliverables A11y Test",
		Status:      "completed",
	}

	cases := []struct {
		tab           string
		wantFilesLbl  string
		wantActiveTab string
	}{
		{"summary", `id="panel-files" role="tabpanel" aria-labelledby="tab-summary"`, `id="tab-summary" type="button" role="tab" aria-selected="true" aria-controls="panel-files panel-checks panel-artifacts" class="tab active" tabindex="0"`},
		{"diff", `id="panel-files" role="tabpanel" aria-labelledby="tab-diff"`, `id="tab-diff" type="button" role="tab" aria-selected="true" aria-controls="panel-files" class="tab active" tabindex="0"`},
		{"checks", `id="panel-files" role="tabpanel" aria-labelledby="tab-diff"`, `id="tab-checks" type="button" role="tab" aria-selected="true" aria-controls="panel-checks" class="tab active" tabindex="0"`},
		{"artifacts", `id="panel-files" role="tabpanel" aria-labelledby="tab-diff"`, `id="tab-artifacts" type="button" role="tab" aria-selected="true" aria-controls="panel-artifacts" class="tab active" tabindex="0"`},
	}

	for _, tc := range cases {
		htmlDoc := RenderKanbanDeliverablesDocument(snap, nil, nil, DeliverablesNavigationState{ActiveTab: tc.tab}, "v1", 1, "local", false)
		if !strings.Contains(htmlDoc, buildWebViewFocusVisibleCSS("var(--doro-focus)")) {
			t.Errorf("tab=%s: missing shared :focus-visible CSS", tc.tab)
		}
		if !strings.Contains(htmlDoc, tc.wantFilesLbl) {
			t.Errorf("tab=%s: expected %q in Deliverables HTML", tc.tab, tc.wantFilesLbl)
		}
		if !strings.Contains(htmlDoc, tc.wantActiveTab) {
			t.Errorf("tab=%s: expected active tab %q", tc.tab, tc.wantActiveTab)
		}
		// Exactly one tab has tabindex="0", and three inactive tabs have tabindex="-1".
		if got := strings.Count(htmlDoc, `role="tab" aria-selected="false"`); got != 3 {
			t.Errorf("tab=%s: expected 3 inactive tabs, got %d", tc.tab, got)
		}
		if got := strings.Count(htmlDoc, `class="tab" tabindex="-1"`); got != 3 {
			t.Errorf("tab=%s: expected 3 inactive tabs with tabindex=-1, got %d", tc.tab, got)
		}
		if !strings.Contains(htmlDoc, `window.__dorothyBindTablistKeyboard(document, '[role="tab"][data-dlv-action="switch_tab"]'`) {
			t.Errorf("tab=%s: missing shared tablist keyboard binding", tc.tab)
		}
		if !strings.Contains(htmlDoc, `if (ev.key === 'Escape')`) {
			t.Errorf("tab=%s: Escape key handler must be preserved", tc.tab)
		}
	}
}

func TestWebViewA11y_SystemSettingsAppearancePressedAndSharedA11y(t *testing.T) {
	cases := []struct {
		theme        string
		lightPressed string
		darkPressed  string
		sysPressed   string
	}{
		{"light", "true", "false", "false"},
		{"dark", "false", "true", "false"},
		{"system", "false", "false", "true"},
	}

	for _, tc := range cases {
		proj := SystemAppProjection{
			Base: ViewSnapshotProjection{
				Theme: tc.theme,
			},
			ConfigView: &model.ConfigView{
				Version: 2,
				Theme:   tc.theme,
			},
		}
		htmlDoc := RenderSystemAppHTML(SystemAppSettingsID, proj, tc.theme == "dark")
		if !strings.Contains(htmlDoc, buildWebViewFocusVisibleCSS("var(--doro-focus)")) {
			t.Errorf("theme=%s: missing shared :focus-visible CSS", tc.theme)
		}
		if !strings.Contains(htmlDoc, `window.__dorothyBindTablistKeyboard(document, '[role="tab"][data-doro-tab-target]', activateTab)`) {
			t.Errorf("theme=%s: missing shared tablist keyboard binding", tc.theme)
		}
		wantLight := `aria-pressed="` + tc.lightPressed + `" data-doro-action="config.set" data-doro-expected-version="2" data-doro-params='{"theme":"light"}'`
		wantDark := `aria-pressed="` + tc.darkPressed + `" data-doro-action="config.set" data-doro-expected-version="2" data-doro-params='{"theme":"dark"}'`
		wantSys := `aria-pressed="` + tc.sysPressed + `" data-doro-action="config.set" data-doro-expected-version="2" data-doro-params='{"theme":"system"}'`
		for _, want := range []string{wantLight, wantDark, wantSys} {
			if !strings.Contains(htmlDoc, want) {
				t.Errorf("theme=%s: missing expected appearance button attribute %q", tc.theme, want)
			}
		}
	}
}

// TestWebViewA11y_DeepUISideAppRuntimeDOM executes the real generated inline
// JavaScript from RenderDeepViewSideAppHTML inside Node with a lightweight DOM
// harness to verify runtime behavior:
//   - computeProgressMeta percentage conversion, value_label precedence,
//     [min, max] clamping for aria-valuenow, unknown handling, and in-place patching
//   - tablist aria-controls IDREF target existence (visible active panel + hidden
//     inactive panels) and ArrowRight/ArrowLeft/Home/End keyboard switching
//   - table row Enter/Space keyboard activation and focus preservation across
//     in-place patchMountedInPlace updates
func TestWebViewA11y_DeepUISideAppRuntimeDOM(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil || nodePath == "" {
		t.Skip("node not available in PATH; skipping JS runtime DOM verification")
	}

	numPtr := func(v float64, disp string) *model.ProjectedValue {
		pv := model.ProjectedNumber(v, disp)
		return &pv
	}

	proj := DeepViewComputedProjection{
		GeneratedViewID: "gv-a11y-rt",
		SnapshotID:      "snap-a11y-rt",
		PresentationRev: 1,
		Title:           "A11y Runtime Test",
		Theme:           "light",
		TabSelected:     map[string]int{"decl:main_tabs": 0},
		TableOrder:      []string{"t1"},
		Tables: map[string]DeepViewComputedTable{
			"t1": {
				TableKey:        "t1",
				NodeID:          "tbl1",
				Sortable:        true,
				SortColumnIndex: 0,
				SortAsc:         true,
				Columns: []model.ProjectedTableColumn{
					{Key: "name", Label: "名称", Sortable: true},
					{Key: "score", Label: "分数", Sortable: true},
				},
				VisibleRows: []DeepViewComputedRow{
					{
						RowID:    "row-1",
						Selected: true,
						Cells:    []DeepViewComputedCell{{Display: "Alpha"}, {Display: "95"}},
					},
					{
						RowID:    "row-2",
						Selected: false,
						Cells:    []DeepViewComputedCell{{Display: "Beta"}, {Display: "80"}},
					},
				},
				SelectedRowID: "row-1",
			},
		},
		Layout: model.NormalizedViewLayout{
			Root: &model.ProjectedNode{
				NodeID: "root_stack",
				Type:   model.ProjectedNodeStack,
				Children: []model.ProjectedNode{
					{
						NodeID: "p_valmax",
						Type:   model.ProjectedNodeProgress,
						Label:  "完成",
						Value:  numPtr(3, "3"),
						Max:    numPtr(10, "10"),
					},
					{
						NodeID: "p_over",
						Type:   model.ProjectedNodeProgress,
						Label:  "上限",
						Value:  numPtr(15, "15"),
						Max:    numPtr(10, "10"),
					},
					{
						NodeID: "p_under",
						Type:   model.ProjectedNodeProgress,
						Label:  "下限",
						Value:  numPtr(-2, "-2"),
						Max:    numPtr(10, "10"),
					},
					{
						NodeID:     "p_label",
						Type:       model.ProjectedNodeProgress,
						Label:      "自定义",
						Value:      numPtr(3, "3"),
						Max:        numPtr(10, "10"),
						ValueLabel: "3/10 项",
					},
					{
						NodeID:  "p_pct_over",
						Type:    model.ProjectedNodeProgress,
						Label:   "百分比",
						Percent: numPtr(125, "125"),
					},
					{
						NodeID:  "p_unknown",
						Type:    model.ProjectedNodeProgress,
						Label:   "同步中",
						Unknown: true,
					},
					{
						NodeID:   "main_tabs",
						StableID: true,
						Type:     model.ProjectedNodeTabs,
						Label:    "视图切换",
						Children: []model.ProjectedNode{
							{NodeID: "tab_a", Type: model.ProjectedNodeText, Label: "概览", Text: "概览内容"},
							{NodeID: "tab_b", Type: model.ProjectedNodeText, Label: "明细", Text: "明细内容"},
							{NodeID: "tab_c", Type: model.ProjectedNodeText, Label: "日志", Text: "日志内容"},
						},
					},
					{
						NodeID: "tbl1",
						Type:   model.ProjectedNodeTable,
					},
				},
			},
		},
	}

	boot := DeepViewSideBootstrap{
		ViewID:          "view-rt",
		Generation:      1,
		Origin:          "local",
		GeneratedViewID: "gv-a11y-rt",
		SnapshotID:      "snap-a11y-rt",
	}

	htmlDoc := RenderDeepViewSideAppHTML(proj, boot, false)
	inlineJS := extractInlineScriptFromHTML(t, htmlDoc)

	// Prepare an in-place update projection (same layoutSignature):
	// progress p_valmax updates 3/10 -> 7/10, and table row-2 becomes selected.
	projPatched := proj
	patchedChildren := append([]model.ProjectedNode(nil), proj.Layout.Root.Children...)
	patchedChildren[0].Value = numPtr(7, "7")
	projPatched.Layout = model.NormalizedViewLayout{
		Root: &model.ProjectedNode{
			NodeID:   proj.Layout.Root.NodeID,
			Type:     proj.Layout.Root.Type,
			Children: patchedChildren,
		},
	}
	patchedTable := proj.Tables["t1"]
	patchedTable.SelectedRowID = "row-2"
	patchedTable.VisibleRows = []DeepViewComputedRow{
		{RowID: "row-1", Selected: false, Cells: []DeepViewComputedCell{{Display: "Alpha"}, {Display: "95"}}},
		{RowID: "row-2", Selected: true, Cells: []DeepViewComputedCell{{Display: "Beta"}, {Display: "80"}}},
	}
	projPatched.Tables = map[string]DeepViewComputedTable{"t1": patchedTable}
	patchedJSON, err := json.Marshal(projPatched)
	if err != nil {
		t.Fatalf("marshal patched projection: %v", err)
	}

	harness := `
const assert = require("assert");
const dispatched = [];

function matchesSimpleSelector(node, sel) {
  if (!node || !sel) return false;
  sel = sel.trim();
  if (sel === '[role="tablist"]') return node.getAttribute("role") === "tablist";
  if (sel === '[role="tab"]') return node.getAttribute("role") === "tab";
  if (sel === '[role="tabpanel"]') return node.getAttribute("role") === "tabpanel";
  if (sel === '[role="progressbar"]') return node.getAttribute("role") === "progressbar";
  if (sel === '[role="tab"][data-dv-key^="tab:"]') {
    const k = node.getAttribute("data-dv-key");
    return node.getAttribute("role") === "tab" && typeof k === "string" && k.startsWith("tab:");
  }
  const attrOnly = /^\[([^\]=]+)\]$/.exec(sel);
  if (attrOnly) return node.getAttribute(attrOnly[1]) !== null;
  const attrEq = /^\[([^\]=]+)="([^"]*)"\]$/.exec(sel);
  if (attrEq) return node.getAttribute(attrEq[1]) === attrEq[2];
  return false;
}

class MockNode {
  constructor(tag) {
    this.tagName = String(tag || "DIV").toUpperCase();
    this.attrs = Object.create(null);
    this.children = [];
    this.parentElement = null;
    this.listeners = Object.create(null);
    this.style = { setProperty: () => {} };
    this.className = "";
    this._text = "";
    this.value = "";
    this.type = "";
    this.checked = false;
    this.disabled = false;
    this.hidden = false;
    this.isContentEditable = false;
  }
  set id(v) { this.setAttribute("id", v); }
  get id() { return this.getAttribute("id") || ""; }
  set textContent(v) { this._text = String(v); if (v === "") { for (const c of this.children) c.parentElement = null; this.children = []; } }
  get textContent() { return this._text; }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return Object.prototype.hasOwnProperty.call(this.attrs, k) ? this.attrs[k] : null; }
  removeAttribute(k) { delete this.attrs[k]; }
  appendChild(ch) {
    if (ch && ch.tagName === "#FRAGMENT") {
      for (const c of ch.children) {
        c.parentElement = this;
        this.children.push(c);
      }
      ch.children = [];
      return ch;
    }
    ch.parentElement = this;
    this.children.push(ch);
    return ch;
  }
  addEventListener(ev, fn) { (this.listeners[ev] = this.listeners[ev] || []).push(fn); }
  dispatchEvent(evObj) {
    if (!evObj.target) evObj.target = this;
    let cur = this;
    while (cur) {
      for (const fn of (cur.listeners[evObj.type] || [])) fn(evObj);
      cur = cur.parentElement;
    }
    if (document.listeners[evObj.type]) {
      for (const fn of document.listeners[evObj.type]) fn(evObj);
    }
  }
  click() { this.dispatchEvent({ type: "click", target: this, preventDefault: () => {} }); }
  focus() { document.activeElement = this; }
  closest(sel) {
    let cur = this;
    while (cur) {
      if (matchesSimpleSelector(cur, sel)) return cur;
      cur = cur.parentElement;
    }
    return null;
  }
  querySelectorAll(sel) {
    const out = [];
    const walk = (n) => {
      for (const c of n.children) {
        if (matchesSimpleSelector(c, sel)) out.push(c);
        walk(c);
      }
    };
    walk(this);
    return out;
  }
  querySelector(sel) {
    const all = this.querySelectorAll(sel);
    return all.length > 0 ? all[0] : null;
  }
}

const rootEl = new MockNode("div");
rootEl.id = "doro-deepview-root";
global.Option = function(label, val) { const n = new MockNode("option"); n.textContent = label; n.value = val; return n; };
global.document = {
  documentElement: new MockNode("html"),
  activeElement: null,
  listeners: Object.create(null),
  addEventListener(ev, fn) { (this.listeners[ev] = this.listeners[ev] || []).push(fn); },
  getElementById(id) {
    if (id === "doro-deepview-root") return rootEl;
    const all = rootEl.querySelectorAll("[id]");
    return all.find(n => n.id === id) || null;
  },
  createElement: (tag) => new MockNode(tag),
  createDocumentFragment: () => new MockNode("#fragment"),
};
global.window = {
  scrollY: 0,
  scrollTo: () => {},
  __dorothyDeepViewBridge: {
    dispatch: (raw) => {
      const msg = JSON.parse(raw);
      dispatched.push(msg);
      if (msg.kind === "set_tab") {
        const next = JSON.parse(JSON.stringify(window.__dorothyDeepViewState));
        next.tab_selected = Object.assign({}, next.tab_selected || {}, { ["decl:" + msg.tabs_id]: msg.tab_index });
        return JSON.stringify({ ok: true, kind: "set_tab", projection: next });
      }
      return JSON.stringify({ ok: true });
    }
  }
};
` + inlineJS + `
function byKey(k) {
  return rootEl.querySelectorAll("[data-dv-key]").find(n => n.getAttribute("data-dv-key") === k);
}

// 1. Verify computeProgressMeta runtime outputs, clamping, and value_label precedence
const pValMax = byKey("progress:root/s0");
assert(pValMax, "missing progress:root/s0");
assert.strictEqual(pValMax.getAttribute("role"), "progressbar");
assert.strictEqual(pValMax.getAttribute("aria-valuemin"), "0");
assert.strictEqual(pValMax.getAttribute("aria-valuemax"), "10");
assert.strictEqual(pValMax.getAttribute("aria-valuenow"), "3");
assert.strictEqual(pValMax.querySelector("[data-dv-progress-text]").textContent, "完成 30%");

const pOver = byKey("progress:root/s1");
assert.strictEqual(pOver.getAttribute("aria-valuemax"), "10");
assert.strictEqual(pOver.getAttribute("aria-valuenow"), "10");
assert.strictEqual(pOver.querySelector("[data-dv-progress-text]").textContent, "上限 100%");

const pUnder = byKey("progress:root/s2");
assert.strictEqual(pUnder.getAttribute("aria-valuemin"), "0");
assert.strictEqual(pUnder.getAttribute("aria-valuenow"), "0");
assert.strictEqual(pUnder.querySelector("[data-dv-progress-text]").textContent, "下限 0%");

const pLabel = byKey("progress:root/s3");
assert.strictEqual(pLabel.getAttribute("aria-valuenow"), "3");
assert.strictEqual(pLabel.getAttribute("aria-valuemax"), "10");
assert.strictEqual(pLabel.querySelector("[data-dv-progress-text]").textContent, "自定义 3/10 项");

const pPctOver = byKey("progress:root/s4");
assert.strictEqual(pPctOver.getAttribute("aria-valuemax"), "100");
assert.strictEqual(pPctOver.getAttribute("aria-valuenow"), "100");
assert.strictEqual(pPctOver.querySelector("[data-dv-progress-text]").textContent, "百分比 100%");

const pUnknown = byKey("progress:root/s5");
assert.strictEqual(pUnknown.getAttribute("aria-valuenow"), null);
assert.strictEqual(pUnknown.querySelector("[data-dv-progress-text]").textContent, "同步中");

// 2. Verify all tabs have valid aria-controls pointing to existing role="tabpanel" nodes
function assertTablistInvariants(expectedActiveIdx) {
  const tabs = rootEl.querySelectorAll('[role="tab"]');
  assert.strictEqual(tabs.length, 3, "expected 3 tabs");
  tabs.forEach((tab, idx) => {
    const isActive = idx === expectedActiveIdx;
    assert.strictEqual(tab.getAttribute("aria-selected"), isActive ? "true" : "false");
    assert.strictEqual(tab.getAttribute("tabindex"), isActive ? "0" : "-1");
    const ctrlID = tab.getAttribute("aria-controls");
    assert(ctrlID, "tab missing aria-controls");
    const panel = document.getElementById(ctrlID);
    assert(panel, "aria-controls target does not exist in DOM: " + ctrlID);
    assert.strictEqual(panel.getAttribute("role"), "tabpanel");
    assert.strictEqual(panel.getAttribute("aria-labelledby"), tab.id);
    assert.strictEqual(panel.hidden, !isActive, "panel hidden mismatch for tab " + idx);
  });
}
assertTablistInvariants(0);

// 3. Verify table row Enter/Space activation & focus preservation across patchMountedInPlace
const row2 = byKey("table-row:t1:row-2");
assert(row2, "missing table-row:t1:row-2");
row2.focus();
let spacePrevented = false;
row2.dispatchEvent({ type: "keydown", key: " ", target: row2, preventDefault: () => { spacePrevented = true; } });
assert.strictEqual(spacePrevented, true, "Space on table row must call preventDefault");
assert(dispatched.some(m => m.kind === "select_row" && m.row_id === "row-2"), "expected select_row dispatch");

const patchedProj = ` + string(patchedJSON) + `;
window.__dorothyDeepViewApplyUpdate(patchedProj);
const row2After = byKey("table-row:t1:row-2");
assert(row2After, "missing row-2 after patchMountedInPlace");
assert.strictEqual(document.activeElement, row2After, "focus must be preserved on table row after patchMountedInPlace");
assert.strictEqual(row2After.getAttribute("aria-selected"), "true");
// Also verify progressbar patched in place (3/10 -> 7/10 => 70%)
assert.strictEqual(pValMax.getAttribute("aria-valuenow"), "7");
assert.strictEqual(pValMax.querySelector("[data-dv-progress-text]").textContent, "完成 70%");

// 4. Verify tablist keyboard navigation (ArrowRight, End, Home, ArrowLeft, and ctrlKey guard)
(async () => {
  const getTabs = () => rootEl.querySelectorAll('[role="tab"]');
  getTabs()[0].focus();
  // ctrlKey must be ignored
  getTabs()[0].dispatchEvent({ type: "keydown", key: "ArrowRight", ctrlKey: true, target: getTabs()[0], preventDefault: () => {} });
  await new Promise(r => setTimeout(r, 5));
  assertTablistInvariants(0);

  // ArrowRight: 0 -> 1
  let rightPrevented = false;
  getTabs()[0].dispatchEvent({ type: "keydown", key: "ArrowRight", target: getTabs()[0], preventDefault: () => { rightPrevented = true; } });
  assert.strictEqual(rightPrevented, true);
  await new Promise(r => setTimeout(r, 10));
  assertTablistInvariants(1);
  assert.strictEqual(document.activeElement, getTabs()[1]);

  // End: 1 -> 2
  getTabs()[1].dispatchEvent({ type: "keydown", key: "End", target: getTabs()[1], preventDefault: () => {} });
  await new Promise(r => setTimeout(r, 10));
  assertTablistInvariants(2);

  // ArrowLeft: 2 -> 1
  getTabs()[2].dispatchEvent({ type: "keydown", key: "ArrowLeft", target: getTabs()[2], preventDefault: () => {} });
  await new Promise(r => setTimeout(r, 10));
  assertTablistInvariants(1);

  // Home: 1 -> 0
  getTabs()[1].dispatchEvent({ type: "keydown", key: "Home", target: getTabs()[1], preventDefault: () => {} });
  await new Promise(r => setTimeout(r, 10));
  assertTablistInvariants(0);
})().catch(e => { console.error(e); process.exit(1); });
`

	scriptPath := filepath.Join(t.TempDir(), "webview_a11y_runtime.js")
	if err := os.WriteFile(scriptPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write JS harness: %v", err)
	}
	cmd := exec.Command(nodePath, scriptPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node WebView a11y runtime verification failed: %v\noutput:\n%s", err, string(out))
	}
}
