package ui

import (
	"os/exec"
	"strings"
	"testing"
	"time"

	"dorothy/internal/model"
	xhtml "golang.org/x/net/html"
)

type parsedHTMLA11yReport struct {
	MainCount       int
	ControlsChecked int
	UnlabeledErrors []string
	DuplicateIDs    []string
	LabelsByFor     map[string]string
}

func auditHTMLAccessibility(t *testing.T, name, rawHTML string) parsedHTMLA11yReport {
	t.Helper()
	doc, err := xhtml.Parse(strings.NewReader(rawHTML))
	if err != nil {
		t.Fatalf("%s: html.Parse failed: %v", name, err)
	}

	report := parsedHTMLA11yReport{
		LabelsByFor: make(map[string]string),
	}
	idSeen := make(map[string]int)
	nodesByID := make(map[string]*xhtml.Node)
	var controls []*xhtml.Node
	controlAncestorLabel := make(map[*xhtml.Node]*xhtml.Node)

	var walk func(n *xhtml.Node, enclosingLabel *xhtml.Node)
	walk = func(n *xhtml.Node, enclosingLabel *xhtml.Node) {
		if n.Type == xhtml.ElementNode {
			if id := a11yHTMLAttr(n, "id"); id != "" {
				idSeen[id]++
				if idSeen[id] == 2 {
					report.DuplicateIDs = append(report.DuplicateIDs, id)
				}
				nodesByID[id] = n
			}
			switch n.Data {
			case "main":
				report.MainCount++
			case "label":
				if forID := strings.TrimSpace(a11yHTMLAttr(n, "for")); forID != "" {
					report.LabelsByFor[forID] = strings.TrimSpace(nodeTextContent(n))
				}
				enclosingLabel = n
			case "input":
				typ := strings.ToLower(strings.TrimSpace(a11yHTMLAttr(n, "type")))
				if typ != "hidden" && typ != "submit" && typ != "button" && typ != "reset" {
					controls = append(controls, n)
					if enclosingLabel != nil {
						controlAncestorLabel[n] = enclosingLabel
					}
				}
			case "select", "textarea":
				controls = append(controls, n)
				if enclosingLabel != nil {
					controlAncestorLabel[n] = enclosingLabel
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, enclosingLabel)
		}
	}
	walk(doc, nil)

	for _, ctrl := range controls {
		report.ControlsChecked++
		if !controlHasAccessibleName(ctrl, report.LabelsByFor, nodesByID, controlAncestorLabel[ctrl]) {
			report.UnlabeledErrors = append(report.UnlabeledErrors, formatControlSignature(ctrl))
		}
	}
	return report
}

func a11yHTMLAttr(n *xhtml.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func nodeTextContent(n *xhtml.Node) string {
	var b strings.Builder
	var walk func(*xhtml.Node)
	walk = func(cur *xhtml.Node) {
		if cur.Type == xhtml.TextNode {
			b.WriteString(cur.Data)
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

func controlHasAccessibleName(ctrl *xhtml.Node, labelsByFor map[string]string, nodesByID map[string]*xhtml.Node, ancestorLabel *xhtml.Node) bool {
	if strings.TrimSpace(a11yHTMLAttr(ctrl, "aria-label")) != "" {
		return true
	}
	if labelledBy := strings.TrimSpace(a11yHTMLAttr(ctrl, "aria-labelledby")); labelledBy != "" {
		for _, ref := range strings.Fields(labelledBy) {
			if target, ok := nodesByID[ref]; ok && strings.TrimSpace(nodeTextContent(target)) != "" {
				return true
			}
		}
	}
	if id := strings.TrimSpace(a11yHTMLAttr(ctrl, "id")); id != "" {
		if txt := strings.TrimSpace(labelsByFor[id]); txt != "" {
			return true
		}
	}
	if ancestorLabel != nil && strings.TrimSpace(nodeTextContent(ancestorLabel)) != "" {
		return true
	}
	return false
}

func formatControlSignature(ctrl *xhtml.Node) string {
	return "<" + ctrl.Data +
		" id=" + a11yHTMLAttr(ctrl, "id") +
		" name=" + a11yHTMLAttr(ctrl, "name") +
		" type=" + a11yHTMLAttr(ctrl, "type") + ">"
}

func TestWebViewA11y_AllSixProductionShellsLandmarksAndFormLabels(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	sysProj := SystemAppProjection{
		Base: ViewSnapshotProjection{
			Theme:       "light",
			FontSize:    14,
			HarnessKind: model.HarnessCodex,
			Model:       "gpt-5",
		},
		ConfigView: &model.ConfigView{
			Version: 3,
			Theme:   "light",
			Address: "主人",
			SecretsConfigured: []model.SecretStatusView{
				{Key: "OPENAI_API_KEY", Configured: true},
			},
		},
		Cognitions: []model.Cognition{
			{ID: "cog-1", Text: "偏好简洁回答", Active: true, Version: 2},
			{ID: "cog-2", Text: "晚间勿扰", Active: true, Version: 1},
		},
		Reminders: []model.Reminder{
			{ID: "rem-1", Text: "喝水", Status: model.ReminderActive, FireAt: now.Add(30 * time.Minute)},
		},
		Tasks: []model.ManagedTask{
			{ID: "task-1", Title: "整理文档", Status: "in_progress", Version: 1},
		},
	}

	kanbanCards := []KanbanCard{
		{
			TaskID:           "task-steer-1",
			Title:            "修复表单无障碍标签",
			StatusLabelZH:    "执行中",
			DisplayPhase:     KanbanPhaseInProgress,
			Version:          2,
			ControlVersion:   1,
			AvailableActions: []string{"steer_soft", "master_message"},
		},
	}

	deliverablesSnap := TaskDeliverableSnapshot{
		TaskID:         "task-steer-1",
		Title:          "修复表单无障碍标签",
		StatusLabelZH:  "执行中",
		ControlVersion: 1,
	}
	activeDiff := &OpenDiffSession{
		DiffSessionID:    "diff-sess-1",
		FilePath:         "internal/ui/kanban_view.go",
		ArtifactVersion:  4,
		ArchivedFileDiff: "@@ -1,1 +1,2 @@\n+hello",
	}

	deepProj := DeepViewComputedProjection{
		GeneratedViewID: "gv-a11y-1",
		SnapshotID:      "snap-1",
		PresentationRev: 1,
		Theme:           "light",
		Title:           "A11y DeepView",
		ObservedAtLabel: "2026-12-27 12:00",
	}
	deepBoot := DeepViewSideBootstrap{
		ViewID:          "view-dv-1",
		GeneratedViewID: "gv-a11y-1",
		SnapshotID:      "snap-1",
		Origin:          "https://dorothy.local",
	}

	shells := []struct {
		name               string
		html               string
		expectExtractRoot  bool
		minControlsChecked int
	}{
		{
			name:               "SystemAppSettings",
			html:               RenderSystemAppHTML(SystemAppSettingsID, sysProj, false),
			expectExtractRoot:  true,
			minControlsChecked: 8,
		},
		{
			name:               "SystemAppMemory",
			html:               RenderSystemAppHTML(SystemAppMemoryID, sysProj, true),
			expectExtractRoot:  true,
			minControlsChecked: 2,
		},
		{
			name:               "SystemAppSchedule",
			html:               RenderSystemAppHTML(SystemAppScheduleID, sysProj, false),
			expectExtractRoot:  true,
			minControlsChecked: 3,
		},
		{
			name:               "SystemAppBoard",
			html:               RenderSystemAppHTML(SystemAppBoardID, sysProj, true),
			expectExtractRoot:  true,
			minControlsChecked: 0,
		},
		{
			name: "OfflineRecovery",
			html: RenderOfflineRecoveryHTML(MinimalRecoveryStatus{
				CLICommands: []string{"doro status"},
			}, false),
			expectExtractRoot:  false,
			minControlsChecked: 0,
		},
		{
			name:               "KanbanView",
			html:               RenderKanbanDocument(kanbanCards, "task-steer-1", "", "view-kb-1", 1, "https://dorothy.local", false),
			expectExtractRoot:  true,
			minControlsChecked: 1,
		},
		{
			name: "KanbanDeliverables",
			html: RenderKanbanDeliverablesDocument(
				deliverablesSnap,
				activeDiff,
				nil,
				DeliverablesNavigationState{ActiveTab: "diff"},
				"view-dlv-1",
				1,
				"https://dorothy.local",
				false,
			),
			expectExtractRoot:  true,
			minControlsChecked: 1,
		},
		{
			name:               "DeepViewSideApp",
			html:               RenderDeepViewSideAppHTML(deepProj, deepBoot, false),
			expectExtractRoot:  false,
			minControlsChecked: 0,
		},
		{
			name: "FallbackSideApp",
			html: RenderSideAppHTML(SideAppDescriptor{
				AppID:         "sample-detail",
				Title:         "详情",
				DetailSummary: "只读摘要",
			}, ViewSnapshotProjection{}, false),
			expectExtractRoot:  false,
			minControlsChecked: 0,
		},
	}

	for _, tc := range shells {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(tc.html, ".sr-only") {
				t.Fatalf("%s: missing shared .sr-only utility CSS class", tc.name)
			}
			rep := auditHTMLAccessibility(t, tc.name, tc.html)
			if rep.MainCount != 1 {
				t.Fatalf("%s: expected exactly 1 <main> landmark, got %d", tc.name, rep.MainCount)
			}
			if len(rep.DuplicateIDs) > 0 {
				t.Fatalf("%s: duplicate element IDs found: %v", tc.name, rep.DuplicateIDs)
			}
			if len(rep.UnlabeledErrors) > 0 {
				t.Fatalf("%s: unlabeled interactive form controls: %v", tc.name, rep.UnlabeledErrors)
			}
			if rep.ControlsChecked < tc.minControlsChecked {
				t.Fatalf("%s: expected at least %d interactive controls checked, got %d", tc.name, tc.minControlsChecked, rep.ControlsChecked)
			}
			if tc.expectExtractRoot {
				extracted, ok := extractSystemAppRootHTML(tc.html)
				if !ok || strings.TrimSpace(extracted) == "" {
					t.Fatalf("%s: extractSystemAppRootHTML failed on <main id=\"doro-app-root\">", tc.name)
				}
			}
		})
	}

	// Verify contextual labels on Kanban card input and Deliverables follow-up input,
	// including colliding TaskIDs (task/1 vs task-1 and Chinese TaskIDs).
	collidingKanbanCards := []KanbanCard{
		kanbanCards[0],
		{
			TaskID:           "task/1",
			Title:            "斜杠任务",
			StatusLabelZH:    "执行中",
			DisplayPhase:     KanbanPhaseInProgress,
			Version:          1,
			ControlVersion:   1,
			AvailableActions: []string{"steer_soft"},
		},
		{
			TaskID:           "task-1",
			Title:            "连字符任务",
			StatusLabelZH:    "执行中",
			DisplayPhase:     KanbanPhaseInProgress,
			Version:          1,
			ControlVersion:   1,
			AvailableActions: []string{"steer_soft"},
		},
		{
			TaskID:           "任务一",
			Title:            "中文任务一",
			StatusLabelZH:    "执行中",
			DisplayPhase:     KanbanPhaseInProgress,
			Version:          1,
			ControlVersion:   1,
			AvailableActions: []string{"steer_soft"},
		},
		{
			TaskID:           "任务二",
			Title:            "中文任务二",
			StatusLabelZH:    "执行中",
			DisplayPhase:     KanbanPhaseInProgress,
			Version:          1,
			ControlVersion:   1,
			AvailableActions: []string{"steer_soft"},
		},
	}
	kbHTML := RenderKanbanHTML(collidingKanbanCards, "task-steer-1", "", false)
	kbRep := auditHTMLAccessibility(t, "KanbanContextLabel", kbHTML)
	if len(kbRep.DuplicateIDs) > 0 {
		t.Fatalf("expected zero duplicate DOM IDs for colliding Kanban TaskIDs, got %v", kbRep.DuplicateIDs)
	}
	if len(kbRep.UnlabeledErrors) > 0 {
		t.Fatalf("expected all colliding Kanban inputs to be labeled, got %v", kbRep.UnlabeledErrors)
	}
	for _, want := range []struct {
		taskID string
		title  string
	}{
		{"task-steer-1", "修复表单无障碍标签"},
		{"task/1", "斜杠任务"},
		{"task-1", "连字符任务"},
		{"任务一", "中文任务一"},
		{"任务二", "中文任务二"},
	} {
		inputID := uniqueDOMID("kb-input", want.taskID)
		if lbl := kbRep.LabelsByFor[inputID]; !strings.Contains(lbl, want.taskID) || !strings.Contains(lbl, want.title) {
			t.Fatalf("expected Kanban input %q label to include task %q and title %q, got %q", inputID, want.taskID, want.title, lbl)
		}
	}

	dlvHTML := RenderKanbanDeliverablesHTML(deliverablesSnap, activeDiff, nil, DeliverablesNavigationState{ActiveTab: "diff"}, false)
	dlvRep := auditHTMLAccessibility(t, "DeliverablesContextLabel", dlvHTML)
	if lbl := dlvRep.LabelsByFor["input-followup"]; !strings.Contains(lbl, "internal/ui/kanban_view.go@v4") {
		t.Fatalf("expected #input-followup label to include diff context, got %q", lbl)
	}
}

func TestWebViewA11y_KanbanValidationAriaDescribedBy(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping Kanban JS validation test")
	}

	cards := []KanbanCard{
		{
			TaskID:           "task-val-1",
			Title:            "验证错误关联",
			StatusLabelZH:    "执行中",
			DisplayPhase:     KanbanPhaseInProgress,
			Version:          1,
			ControlVersion:   1,
			AvailableActions: []string{"steer_soft"},
		},
	}
	doc := RenderKanbanDocument(cards, "task-val-1", "", "view-kb-val", 1, "https://dorothy.local", false)
	sStart := strings.Index(doc, "<script>")
	sEnd := strings.LastIndex(doc, "</script>")
	if sStart < 0 || sEnd <= sStart {
		t.Fatalf("failed to extract inline Kanban script")
	}
	inlineJS := doc[sStart+len("<script>") : sEnd]

	harness := `
const listeners = Object.create(null);
class MockEl {
  constructor(tag) {
    this.tagName = tag.toUpperCase();
    this.attrs = Object.create(null);
    this.value = "";
    this.textContent = "";
    this.className = "";
    this.hidden = false;
    this.focused = false;
    this.parent = null;
    this.children = [];
  }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return Object.prototype.hasOwnProperty.call(this.attrs, k) ? this.attrs[k] : null; }
  hasAttribute(k) { return Object.prototype.hasOwnProperty.call(this.attrs, k); }
  removeAttribute(k) { delete this.attrs[k]; }
  focus() { this.focused = true; document.activeElement = this; }
  appendChild(c) { c.parent = this; this.children.push(c); return c; }
  closest(sel) {
    let cur = this;
    while (cur) {
      if (sel === 'button[data-kanban-action]' && cur.tagName === 'BUTTON' && cur.hasAttribute('data-kanban-action')) return cur;
      if (sel === 'article.card' && cur.tagName === 'ARTICLE') return cur;
      cur = cur.parent;
    }
    return null;
  }
  querySelector(sel) {
    if (sel === 'input[data-kanban-input]') {
      return this.children.find(c => c.tagName === 'INPUT' && c.hasAttribute('data-kanban-input')) || null;
    }
    return null;
  }
  querySelectorAll(sel) {
    const out = [];
    const walk = (n) => {
      for (const c of n.children) {
        if (sel === 'input[data-kanban-input]' && c.tagName === 'INPUT' && c.hasAttribute('data-kanban-input')) out.push(c);
        if (sel === 'button[data-kanban-action]' && c.tagName === 'BUTTON' && c.hasAttribute('data-kanban-action')) out.push(c);
        walk(c);
      }
    };
    walk(this);
    return out;
  }
}

const root = new MockEl('main');
root.setAttribute('id', 'doro-app-root');
const card = new MockEl('article');
const input = new MockEl('input');
const errIdA = 'kb-err-task-val-1-aaaa1111';
input.setAttribute('id', 'kb-input-task-val-1-aaaa1111');
input.setAttribute('data-kanban-input', 'task-val-1');
input.setAttribute('data-kanban-error-id', errIdA);
const errSpanA = new MockEl('span');
errSpanA.setAttribute('id', errIdA);
errSpanA.setAttribute('data-kanban-input-error', 'task-val-1');
const btn = new MockEl('button');
btn.setAttribute('data-kanban-action', 'steer_soft');
btn.setAttribute('data-task-id', 'task-val-1');
btn.setAttribute('data-task-version', '1');
btn.setAttribute('data-control-version', '1');
card.appendChild(input);
card.appendChild(errSpanA);
card.appendChild(btn);
root.appendChild(card);

const cardB = new MockEl('article');
const btnSelectB = new MockEl('button');
btnSelectB.setAttribute('data-kanban-action', 'select');
btnSelectB.setAttribute('data-task-id', 'task-other-2');
btnSelectB.setAttribute('data-task-version', '1');
btnSelectB.setAttribute('data-control-version', '1');
cardB.appendChild(btnSelectB);
root.appendChild(cardB);

const feedback = new MockEl('div');
feedback.setAttribute('id', 'kb-feedback');
const detail = new MockEl('pre');
detail.setAttribute('id', 'kb-detail');

const dispatched = [];
global.document = {
  body: { dataset: { viewId: 'view-kb-val', navEpoch: '1', origin: 'https://dorothy.local' } },
  activeElement: null,
  getElementById(id) {
    if (id === 'doro-app-root') return root;
    if (id === 'kb-feedback') return feedback;
    if (id === 'kb-detail') return detail;
    if (id === errIdA) return errSpanA;
    return null;
  },
  addEventListener(ev, fn) { (listeners[ev] = listeners[ev] || []).push(fn); }
};
global.window = {
  scrollY: 0,
  scrollTo() {},
  dorothyKanbanHost: {
    postCommand(payload) {
      dispatched.push(payload);
      return Promise.resolve({ ok: true, data: {} });
    }
  }
};
` + inlineJS + `
function fire(ev, target) {
  for (const fn of (listeners[ev] || [])) fn({ target });
}

(async () => {
  // 1. Empty submit sets aria-invalid="true" and aria-describedby to the card's dedicated error node.
  fire('click', btn);
  if (input.getAttribute('aria-invalid') !== 'true') throw new Error('expected aria-invalid="true"');
  if (input.getAttribute('aria-describedby') !== errIdA) throw new Error('expected aria-describedby=' + errIdA + ', got ' + input.getAttribute('aria-describedby'));
  if (!errSpanA.textContent.includes('请先在卡片输入框中填写内容')) throw new Error('expected dedicated error text, got ' + errSpanA.textContent);
  if (!input.focused) throw new Error('expected input to be focused on empty validation failure');
  if (dispatched.length !== 0) throw new Error('empty submit should not dispatch');

  // 2. Another card's action updates shared #kb-feedback without polluting Card A's aria-describedby target.
  fire('click', btnSelectB);
  await Promise.resolve();
  await Promise.resolve();
  if (!feedback.textContent.includes('select (task-other-2)')) throw new Error('expected shared feedback to update for card B, got ' + feedback.textContent);
  if (input.getAttribute('aria-describedby') !== errIdA) throw new Error('card A aria-describedby should still point to its dedicated error node');
  if (!errSpanA.textContent.includes('请先在卡片输入框中填写内容')) throw new Error('card A dedicated error node should remain unpolluted, got ' + errSpanA.textContent);

  // 3. Typing clears aria-invalid, aria-describedby, and dedicated error node text.
  input.value = '继续处理';
  fire('input', input);
  if (input.getAttribute('aria-invalid') !== null) throw new Error('typing should clear aria-invalid');
  if (input.getAttribute('aria-describedby') !== null) throw new Error('typing should clear aria-describedby');
  if (errSpanA.textContent !== '') throw new Error('typing should clear dedicated error text');

  // 4. Re-trigger error then submit valid text directly (without input event) -> also clears attributes and error text.
  input.value = '';
  fire('click', btn);
  if (input.getAttribute('aria-describedby') !== errIdA) throw new Error('expected aria-describedby on second empty submit');
  if (errSpanA.textContent === '') throw new Error('expected error text on second empty submit');
  input.value = '直接提交';
  fire('click', btn);
  await Promise.resolve();
  await Promise.resolve();
  if (dispatched.length !== 2) throw new Error('expected 2 valid dispatches (select + steer_soft), got ' + dispatched.length);
  if (input.getAttribute('aria-invalid') !== null) throw new Error('valid submit should clear aria-invalid');
  if (input.getAttribute('aria-describedby') !== null) throw new Error('valid submit should clear aria-describedby');
  if (errSpanA.textContent !== '') throw new Error('valid submit should clear dedicated error text');
  console.log('KANBAN_A11Y_OK');
})().catch(err => { console.error(err); process.exit(1); });
`
	cmd := exec.Command(nodeBin, "-e", harness)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Kanban validation a11y JS harness failed: %v\noutput:\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "KANBAN_A11Y_OK") {
		t.Fatalf("unexpected Kanban harness output: %s", string(out))
	}
}

func TestWebViewA11y_DeepUIGeneratedControlLabels(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping DeepUI JS labeling test")
	}

	proj := DeepViewComputedProjection{
		GeneratedViewID: "gv-a11y-controls",
		SnapshotID:      "snap-a11y",
		PresentationRev: 1,
		Theme:           "light",
		Title:           "A11y Controls",
		ObservedAtLabel: "2026-12-27 12:00",
		Values: map[string]model.ProjectedValue{
			"rate_slider": model.ProjectedNumber(50, "50"),
			"retry_num":   model.ProjectedNumber(3, "3"),
			"note_input":  model.ProjectedString("draft"),
			"并发速率":        model.ProjectedNumber(8, "8"),
			"重试次数":        model.ProjectedNumber(2, "2"),
			"rate.slider": model.ProjectedNumber(10, "10"),
			"rate-slider": model.ProjectedNumber(20, "20"),
		},
		Tables: map[string]DeepViewComputedTable{
			"metrics_tbl": {
				TableKey: "metrics_tbl",
				NodeID:   "metrics_tbl",
				Columns: []model.ProjectedTableColumn{
					{Key: "name", Label: "名称"},
					{Key: "score", Label: "评分"},
				},
			},
		},
		Layout: model.NormalizedViewLayout{
			SchemaVersion: 1,
			Root: &model.ProjectedNode{
				Type: "stack",
				Children: []model.ProjectedNode{
					{Type: "slider", NodeID: "rate_slider", Label: "并发速率"},
					{Type: "number", NodeID: "retry_num", Label: "重试次数"},
					{Type: "input", NodeID: "note_input", Label: "备注说明"},
					{Type: "slider", NodeID: "并发速率", Label: "中文并发速率"},
					{Type: "slider", NodeID: "重试次数", Label: "中文重试次数"},
					{Type: "number", NodeID: "rate.slider", Label: "点号速率"},
					{Type: "number", NodeID: "rate-slider", Label: "横线速率"},
					{Type: "table", NodeID: "metrics_tbl", Label: "指标明细"},
				},
			},
		},
	}
	boot := DeepViewSideBootstrap{
		ViewID:          "view-dv-a11y",
		GeneratedViewID: proj.GeneratedViewID,
		SnapshotID:      proj.SnapshotID,
		Origin:          "https://dorothy.local",
	}
	doc := RenderDeepViewSideAppHTML(proj, boot, false)
	sStart := strings.Index(doc, "<script>")
	sEnd := strings.LastIndex(doc, "</script>")
	if sStart < 0 || sEnd <= sStart {
		t.Fatalf("failed to extract inline DeepUI script")
	}
	inlineJS := doc[sStart+len("<script>") : sEnd]

	harness := `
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
  querySelectorAll(sel) {
    const out = [];
    const walk = (n) => {
      for (const c of n.children) {
        if (sel === "[data-dv-key]" && c.getAttribute("data-dv-key") !== null) out.push(c);
        if (sel === "label" && c.tagName === "LABEL") out.push(c);
        walk(c);
      }
    };
    walk(this);
    return out;
  }
}
const rootEl = new MockNode("main");
rootEl.setAttribute("id", "doro-deepview-root");
global.Option = function(label, val) { const n = new MockNode("option"); n.textContent = label; n.value = val; return n; };
global.document = {
  documentElement: new MockNode("html"),
  activeElement: null,
  getElementById: (id) => id === "doro-deepview-root" ? rootEl : null,
  createElement: (tag) => new MockNode(tag),
  createDocumentFragment: () => new MockNode("#fragment"),
};
global.window = { scrollY: 0, scrollTo: () => {} };
` + inlineJS + `
function byKey(k) {
  return rootEl.querySelectorAll("[data-dv-key]").find(n => n.getAttribute("data-dv-key") === k);
}
const labels = rootEl.querySelectorAll("label");
const seenIds = new Set();
function assertLinkedControl(key, expectedLabelText) {
  const ctrl = byKey(key);
  if (!ctrl) throw new Error("missing control " + key);
  const ctrlId = ctrl.getAttribute("id");
  const labelledBy = ctrl.getAttribute("aria-labelledby");
  if (!ctrlId || !labelledBy) throw new Error(key + " missing id or aria-labelledby");
  if (seenIds.has(ctrlId)) throw new Error("duplicate control id: " + ctrlId);
  seenIds.add(ctrlId);
  if (seenIds.has(labelledBy)) throw new Error("duplicate label id: " + labelledBy);
  seenIds.add(labelledBy);
  const matchingLabels = labels.filter(l => l.getAttribute("id") === labelledBy && l.getAttribute("for") === ctrlId);
  if (matchingLabels.length !== 1) throw new Error(key + " expected 1 matching <label for=" + ctrlId + " id=" + labelledBy + ">, got " + matchingLabels.length);
  if (matchingLabels[0].textContent !== expectedLabelText) throw new Error(key + " label text mismatch: " + matchingLabels[0].textContent);
}
assertLinkedControl("ctrl:rate_slider", "并发速率");
assertLinkedControl("ctrl:retry_num", "重试次数");
assertLinkedControl("ctrl:note_input", "备注说明");
assertLinkedControl("ctrl:并发速率", "中文并发速率");
assertLinkedControl("ctrl:重试次数", "中文重试次数");
assertLinkedControl("ctrl:rate.slider", "点号速率");
assertLinkedControl("ctrl:rate-slider", "横线速率");

const colSel = byKey("table-col:metrics_tbl");
if (!colSel || !colSel.getAttribute("aria-label") || !colSel.getAttribute("aria-label").includes("指标明细")) {
  throw new Error("table column select missing contextual aria-label");
}
const filterIn = byKey("table-filter:metrics_tbl");
if (!filterIn || !filterIn.getAttribute("aria-label") || !filterIn.getAttribute("aria-label").includes("指标明细")) {
  throw new Error("table filter input missing contextual aria-label");
}
console.log("DEEPUI_A11Y_OK");
`
	cmd := exec.Command(nodeBin, "-e", harness)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("DeepUI a11y JS harness failed: %v\noutput:\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "DEEPUI_A11Y_OK") {
		t.Fatalf("unexpected DeepUI harness output: %s", string(out))
	}
}
