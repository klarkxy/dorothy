package ui

import (
	"strings"
	"testing"

	"dorothy/internal/model"
)

func TestWebViewA11y_SharedHelpers(t *testing.T) {
	css := buildWebViewFocusVisibleCSS("var(--doro-primary)")
	for _, want := range []string{
		"button:focus-visible",
		"input:focus-visible",
		"select:focus-visible",
		"textarea:focus-visible",
		`[role="tab"]:focus-visible`,
		`tr[tabindex]:focus-visible`,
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
		p := paletteFor(dark)
		accent := colorToCSS(p.Accent)
		htmlDoc := RenderKanbanDocument(nil, "", "", "v1", 1, "local", dark)
		wantCSS := buildWebViewFocusVisibleCSS(accent)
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
			buildWebViewFocusVisibleCSS("var(--dv-accent)"),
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
			`panel.setAttribute("aria-labelledby", domPrefix + "-tab-" + activeIdx);`,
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
		if !strings.Contains(htmlDoc, buildWebViewFocusVisibleCSS("#A83862")) {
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
		if !strings.Contains(htmlDoc, buildWebViewFocusVisibleCSS("var(--doro-primary)")) {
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
