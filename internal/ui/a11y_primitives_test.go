package ui

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"golang.org/x/net/html"

	"dorothy/internal/model"
)

func TestA11y_InlineBannersLiveRegionRolesAndFocusPreservation(t *testing.T) {
	snap := sampleSnapshot()
	st := NewState(newFakeBridge(snap))
	defer st.Shutdown()

	tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)
	tt.UseScreenReader()
	tt.Frame()
	// Drain any initial announcements/alerts from first frame.
	_ = tt.Announcements()
	_ = tt.Alerts()

	// Focus the chat composer first; showing status/alert banners must not steal focus.
	if err := tt.Click("输入消息"); err != nil {
		// Fall back to focusing composer by Tab if placeholder label differs.
		tt.Key(0, ui.KeyTab)
		tt.Frame()
	}

	st.mu.Lock()
	st.reminderBanner = "下午 3 点评审架构设计"
	st.reminderBannerAt = time.Date(2026, 12, 27, 15, 0, 0, 0, time.Local)
	st.errorBanner = "core_offline: dial failed"
	st.mu.Unlock()
	tt.Frame()

	wantReminder := "提醒 · 15:00 下午 3 点评审架构设计"
	reminderInfo, ok := tt.AccessByRole(ui.RoleStatus, wantReminder)
	if !ok {
		t.Fatalf("expected reminder banner with RoleStatus; access=%+v", tt.AccessAll())
	}
	if reminderInfo.Role != ui.RoleStatus {
		t.Fatalf("reminder banner role = %v, want RoleStatus", reminderInfo.Role)
	}

	// Verify first-appearance reminder triggers a polite announcement without button labels.
	announcements := tt.Announcements()
	foundReminderAnn := false
	for _, a := range announcements {
		if a == wantReminder {
			foundReminderAnn = true
		}
		if strings.Contains(a, "知道了") || strings.Contains(a, "10 分钟后再提醒") {
			t.Fatalf("reminder RoleStatus announcement leaked action button text: %q", a)
		}
	}
	if !foundReminderAnn {
		t.Fatalf("expected first-appearance reminder announcement %q, got %v", wantReminder, announcements)
	}

	wantErrMsg := "与本地 Core 的连接已断开，正在重连。草稿保留在当前窗口。"
	errorInfo, ok := tt.AccessByRole(ui.RoleAlert, wantErrMsg)
	if !ok {
		t.Fatalf("expected error banner with RoleAlert; access=%+v", tt.AccessAll())
	}
	if errorInfo.Role != ui.RoleAlert {
		t.Fatalf("error banner role = %v, want RoleAlert", errorInfo.Role)
	}

	// Verify alert announcement contains only the error message and no "关闭" button text.
	alerts := tt.Alerts()
	foundErrAlert := false
	for _, a := range alerts {
		if a == wantErrMsg {
			foundErrAlert = true
		}
		if strings.Contains(a, "关闭") {
			t.Fatalf("error RoleAlert announcement leaked dismiss button text: %q", a)
		}
	}
	if !foundErrAlert {
		t.Fatalf("expected error RoleAlert announcement %q, got %v", wantErrMsg, alerts)
	}

	// Neither banner should receive keyboard focus automatically on mount.
	if tt.Focused(wantReminder) || tt.Focused(wantErrMsg) {
		t.Fatalf("inline status/alert banner must not steal keyboard focus")
	}

	// Updating reminder text on the keyed RoleStatus container keeps the same role and announces the update cleanly.
	st.mu.Lock()
	st.reminderBanner = "晚上 8 点提交周报"
	st.mu.Unlock()
	tt.Frame()
	wantUpdatedReminder := "提醒 · 15:00 晚上 8 点提交周报"
	if _, ok := tt.AccessByRole(ui.RoleStatus, wantUpdatedReminder); !ok {
		t.Fatalf("expected updated reminder banner with RoleStatus; access=%+v", tt.AccessAll())
	}
	updatedAnn := tt.Announcements()
	foundUpdated := false
	for _, a := range updatedAnn {
		if a == wantUpdatedReminder {
			foundUpdated = true
		}
		if strings.Contains(a, "知道了") || strings.Contains(a, "10 分钟后再提醒") {
			t.Fatalf("updated reminder announcement leaked action button text: %q", a)
		}
	}
	if !foundUpdated {
		t.Fatalf("expected updated reminder announcement %q, got %v", wantUpdatedReminder, updatedAnn)
	}
}

func extractDeliverablesBodyAndScript(t *testing.T, docHTML string) (bodyInner string, scriptBody string) {
	t.Helper()
	const rootStart = `<div id="doro-app-root">`
	const scriptStart = `<script>`
	const scriptEnd = `</script>`

	rIdx := strings.Index(docHTML, rootStart)
	sIdx := strings.Index(docHTML, scriptStart)
	if rIdx < 0 || sIdx < 0 || sIdx <= rIdx {
		t.Fatalf("failed to locate #doro-app-root or <script> in deliverables document")
	}
	rootClose := strings.LastIndex(docHTML[:sIdx], `</div>`)
	if rootClose < rIdx+len(rootStart) {
		t.Fatalf("failed to locate closing </div> for #doro-app-root")
	}
	bodyInner = docHTML[rIdx+len(rootStart) : rootClose]

	afterScript := docHTML[sIdx+len(scriptStart):]
	eIdx := strings.Index(afterScript, scriptEnd)
	if eIdx < 0 {
		t.Fatalf("failed to locate </script> in deliverables document")
	}
	scriptBody = afterScript[:eIdx]
	return bodyInner, scriptBody
}

func TestA11y_KanbanDeliverablesLiveRegionsAndPersistentFeedback(t *testing.T) {
	snapWithWarnings := TaskDeliverableSnapshot{
		TaskID:  "task-a1y-1",
		Title:   "无障碍验证任务",
		Status:  "running",
		Summary: "验证警告横幅与写入冲突实时区语义",
		Base: DeliverableBaseInfo{
			ArtifactVersion: 2,
			BaseCommit:      "abcdef1234567890",
			BaseBranch:      "main",
			BranchHeadMoved: true,
		},
		MissingEvidence: []string{"缺少单元测试输出"},
	}
	snapClean := TaskDeliverableSnapshot{
		TaskID:  "task-a1y-1",
		Title:   "无障碍验证任务",
		Status:  "done",
		Summary: "全部冲突与告警已清除",
		Base: DeliverableBaseInfo{
			ArtifactVersion: 2,
			BaseCommit:      "abcdef1234567890",
			BaseBranch:      "main",
			BranchHeadMoved: false,
		},
	}
	conflict := &DiffWriteConflict{
		ConflictID:            "conf-1",
		DiffSessionID:         "sess-1",
		FilePath:              "internal/ui/views.go",
		Reason:                "stale_artifact",
		OpenedArtifactVersion: 1,
		LatestArtifactVersion: 2,
		OldVsNewDiff:          "-old_secret_diff_line\n+new_secret_diff_line\n",
		CurrentVsProposedDiff: "-current_diff_line\n+proposed_diff_line\n",
	}
	nav := DeliverablesNavigationState{
		ActiveTab:      "summary",
		ViewportWidth:  900,
		ViewportHeight: 700,
	}

	docHTML := RenderKanbanDeliverablesDocument(snapWithWarnings, nil, conflict, nav, "view-dlv-1", 3, "dorothy://kanban", false)

	doc, err := html.Parse(strings.NewReader(docHTML))
	if err != nil {
		t.Fatalf("parse deliverables HTML: %v", err)
	}

	var feedbackNode, appRootNode, conflictNode *html.Node
	var statusBannerCount int
	htmlWalk(doc, func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		id, _ := htmlAttr(n, "id")
		role, _ := htmlAttr(n, "role")
		switch id {
		case "doro-dlv-feedback":
			feedbackNode = n
		case "doro-app-root":
			appRootNode = n
		}
		if hasClass(n, "banner") && hasClass(n, "warn") {
			if role != "status" {
				t.Errorf("warning banner missing role=\"status\" (got %q)", role)
			} else {
				statusBannerCount++
			}
		}
		if hasClass(n, "conflict") {
			conflictNode = n
		}
	})

	if statusBannerCount < 2 {
		t.Fatalf("expected >= 2 warning banners with role=\"status\" (branch-head + missing-evidence), got %d", statusBannerCount)
	}
	if conflictNode == nil {
		t.Fatalf("missing conflict section in deliverables HTML")
	}
	if role, _ := htmlAttr(conflictNode, "role"); role != "alert" {
		t.Fatalf("conflict section role = %q, want \"alert\"", role)
	}
	liveAlertSummary, ok := htmlAttr(conflictNode, "data-live-alert")
	if !ok || strings.TrimSpace(liveAlertSummary) == "" {
		t.Fatalf("conflict section missing concise data-live-alert summary attribute")
	}
	if strings.Contains(liveAlertSummary, "old_secret_diff_line") || strings.Contains(liveAlertSummary, "重新定位到最新版本") {
		t.Fatalf("data-live-alert must not include diff code or action button text: %q", liveAlertSummary)
	}
	if feedbackNode == nil || appRootNode == nil {
		t.Fatalf("expected both #doro-dlv-feedback and #doro-app-root in deliverables HTML")
	}
	if htmlHasAncestor(feedbackNode, func(p *html.Node) bool { return p == appRootNode }) {
		t.Fatalf("#doro-dlv-feedback must sit outside #doro-app-root so innerHTML patching preserves live announcements")
	}
	if role, _ := htmlAttr(feedbackNode, "role"); role != "status" {
		t.Fatalf("#doro-dlv-feedback role = %q, want \"status\"", role)
	}
	if live, _ := htmlAttr(feedbackNode, "aria-live"); live != "polite" {
		t.Fatalf("#doro-dlv-feedback aria-live = %q, want \"polite\"", live)
	}

	// Execute the real inline script in Node against a minimal DOM stub covering:
	// 1. Add conflict -> assertive alert with concise summary only (no <pre>, <details>, or button text)
	// 2. Resolve conflict while status banners stay unchanged -> falls back to role="status"/aria-live="polite" with status text
	// 3. Clear all banners -> role="status"/aria-live="polite" and empty textContent
	nodePath, err := exec.LookPath("node")
	if err != nil || nodePath == "" {
		t.Skip("node not installed; skipping JS live-region state transition execution")
	}

	docStatusOnly := RenderKanbanDeliverablesDocument(snapWithWarnings, nil, nil, nav, "view-dlv-1", 3, "dorothy://kanban", false)
	docClean := RenderKanbanDeliverablesDocument(snapClean, nil, nil, nav, "view-dlv-1", 4, "dorothy://kanban", false)

	bodyStatusOnly, scriptBody := extractDeliverablesBodyAndScript(t, docStatusOnly)
	bodyWithConflict, _ := extractDeliverablesBodyAndScript(t, docHTML)
	bodyClean, _ := extractDeliverablesBodyAndScript(t, docClean)

	statusJSON, _ := json.Marshal(bodyStatusOnly)
	conflictJSON, _ := json.Marshal(bodyWithConflict)
	cleanJSON, _ := json.Marshal(bodyClean)

	harness := `
function decodeEntities(s) {
  return String(s || '')
    .replace(/&lt;/g, '<')
    .replace(/&gt;/g, '>')
    .replace(/&quot;/g, '"')
    .replace(/&#39;/g, "'")
    .replace(/&amp;/g, '&');
}

class MiniNode {
  constructor(tag, attrs) {
    this.tagName = (tag || '').toUpperCase();
    this.attrs = Object.assign({}, attrs || {});
    this.children = [];
    this.parentNode = null;
    this._text = '';
    this.id = this.attrs.id || '';
  }
  appendChild(child) {
    child.parentNode = this;
    this.children.push(child);
    return child;
  }
  removeChild(child) {
    const idx = this.children.indexOf(child);
    if (idx >= 0) {
      this.children.splice(idx, 1);
      child.parentNode = null;
    }
    return child;
  }
  getAttribute(name) {
    return Object.prototype.hasOwnProperty.call(this.attrs, name) ? this.attrs[name] : null;
  }
  setAttribute(name, val) {
    this.attrs[name] = String(val);
    if (name === 'id') this.id = String(val);
  }
  get textContent() {
    if (this.tagName === '#TEXT') return this._text;
    if (this.children.length === 0) return this._text;
    return this.children.map(c => c.textContent).join('');
  }
  set textContent(v) {
    this.children = [];
    this._text = String(v == null ? '' : v);
  }
  cloneNode(deep) {
    const copy = new MiniNode(this.tagName, this.attrs);
    copy._text = this._text;
    if (deep) {
      for (const ch of this.children) copy.appendChild(ch.cloneNode(true));
    }
    return copy;
  }
  _matches(sel) {
    const s = sel.trim();
    if (s === '[role="alert"]') return this.getAttribute('role') === 'alert';
    if (s === '[role="status"]') return this.getAttribute('role') === 'status';
    if (s === 'input[data-followup-input]') return this.tagName === 'INPUT' && this.getAttribute('data-followup-input') !== null;
    return this.tagName === s.toUpperCase();
  }
  querySelectorAll(selector) {
    const parts = selector.split(',').map(p => p.trim()).filter(Boolean);
    const out = [];
    const walk = (n) => {
      for (const ch of n.children) {
        if (ch.tagName !== '#TEXT') {
          if (parts.some(p => ch._matches(p))) out.push(ch);
          walk(ch);
        }
      }
    };
    walk(this);
    return out;
  }
  set innerHTML(html) {
    this.children = [];
    this._text = '';
    parseHTMLInto(this, String(html || ''));
  }
}

function parseHTMLInto(root, html) {
  const voidTags = new Set(['INPUT', 'BR', 'HR', 'IMG', 'META', 'LINK']);
  const stack = [root];
  const tokenRe = /<\/([a-zA-Z0-9-]+)\s*>|<([a-zA-Z0-9-]+)([^>]*?)(\/?)>|([^<]+)/g;
  let m;
  while ((m = tokenRe.exec(html)) !== null) {
    const cur = stack[stack.length - 1];
    if (m[1]) {
      const closeTag = m[1].toUpperCase();
      for (let i = stack.length - 1; i > 0; i--) {
        if (stack[i].tagName === closeTag) {
          stack.length = i;
          break;
        }
      }
    } else if (m[2]) {
      const tag = m[2].toUpperCase();
      const attrStr = m[3] || '';
      const selfClosing = m[4] === '/' || voidTags.has(tag);
      const attrs = {};
      const attrRe = /([a-zA-Z0-9_:-]+)(?:\s*=\s*"([^"]*)"|\s*=\s*'([^']*)')?/g;
      let am;
      while ((am = attrRe.exec(attrStr)) !== null) {
        attrs[am[1]] = decodeEntities(am[2] !== undefined ? am[2] : (am[3] !== undefined ? am[3] : ''));
      }
      const el = new MiniNode(tag, attrs);
      cur.appendChild(el);
      if (!selfClosing) stack.push(el);
    } else if (m[5]) {
      const txt = new MiniNode('#TEXT', {});
      txt._text = decodeEntities(m[5]);
      cur.appendChild(txt);
    }
  }
}

const feedback = new MiniNode('div', { id: 'doro-dlv-feedback', role: 'status', 'aria-live': 'polite', 'aria-atomic': 'true' });
const root = new MiniNode('div', { id: 'doro-app-root' });
const bodyEl = new MiniNode('body', { 'data-view-id': 'view-dlv-1', 'data-nav-epoch': '3', 'data-origin': 'dorothy://kanban' });
root.innerHTML = ` + string(statusJSON) + `;

global.window = { scrollY: 0, scrollTo: function() {} };
global.document = {
  body: bodyEl,
  activeElement: null,
  addEventListener: function() {},
  getElementById: function(id) {
    if (id === 'doro-app-root') return root;
    if (id === 'doro-dlv-feedback') return feedback;
    return null;
  }
};

` + scriptBody + `

const results = [];
// Step 1: Add write-back conflict while status banners are present.
window.__dorothySystemApplyUpdate(` + string(conflictJSON) + `, { view_id: 'view-dlv-1', nav_epoch: 3 });
results.push({ step: 'conflict_added', role: feedback.getAttribute('role'), live: feedback.getAttribute('aria-live'), text: feedback.textContent });

// Step 2: Conflict resolved while status banners remain unchanged.
window.__dorothySystemApplyUpdate(` + string(statusJSON) + `, { view_id: 'view-dlv-1', nav_epoch: 3 });
results.push({ step: 'conflict_cleared_status_unchanged', role: feedback.getAttribute('role'), live: feedback.getAttribute('aria-live'), text: feedback.textContent });

// Step 3: All warnings and conflicts cleared.
window.__dorothySystemApplyUpdate(` + string(cleanJSON) + `, { view_id: 'view-dlv-1', nav_epoch: 4 });
results.push({ step: 'all_cleared', role: feedback.getAttribute('role'), live: feedback.getAttribute('aria-live'), text: feedback.textContent });

console.log(JSON.stringify(results));
`

	scriptPath := filepath.Join(t.TempDir(), "dlv_live_region_harness.js")
	if err := os.WriteFile(scriptPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write JS harness: %v", err)
	}
	cmd := exec.Command(nodePath, scriptPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node live-region harness failed: %v\noutput:\n%s", err, string(out))
	}

	var states []struct {
		Step string `json:"step"`
		Role string `json:"role"`
		Live string `json:"live"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(out, &states); err != nil {
		t.Fatalf("parse live-region harness output: %v\nraw:\n%s", err, string(out))
	}
	if len(states) != 3 {
		t.Fatalf("expected 3 transition states, got %d: %+v", len(states), states)
	}

	// Step 1: Conflict added -> assertive alert with concise summary only (no diff code or button text).
	s1 := states[0]
	if s1.Role != "alert" || s1.Live != "assertive" {
		t.Fatalf("step 1 (conflict added): got role=%q aria-live=%q, want alert/assertive", s1.Role, s1.Live)
	}
	if !strings.Contains(s1.Text, "写入冲突") || !strings.Contains(s1.Text, "internal/ui/views.go") {
		t.Fatalf("step 1 (conflict added): missing concise conflict summary in %q", s1.Text)
	}
	if strings.Contains(s1.Text, "old_secret_diff_line") || strings.Contains(s1.Text, "current_diff_line") || strings.Contains(s1.Text, "重新定位到最新版本") {
		t.Fatalf("step 1 (conflict added): feedback must exclude <pre>, <details>, and buttons, got %q", s1.Text)
	}

	// Step 2: Conflict cleared while status banners unchanged -> must fall back to polite status without stale conflict text.
	s2 := states[1]
	if s2.Role != "status" || s2.Live != "polite" {
		t.Fatalf("step 2 (conflict cleared, status unchanged): got role=%q aria-live=%q, want status/polite", s2.Role, s2.Live)
	}
	if strings.Contains(s2.Text, "写入冲突") {
		t.Fatalf("step 2 (conflict cleared, status unchanged): stale conflict text remained in feedback: %q", s2.Text)
	}
	if !strings.Contains(s2.Text, "源仓库主分支 HEAD 已向前移动") {
		t.Fatalf("step 2 (conflict cleared, status unchanged): expected fallback to active status text, got %q", s2.Text)
	}

	// Step 3: All cleared -> polite status with empty text.
	s3 := states[2]
	if s3.Role != "status" || s3.Live != "polite" || s3.Text != "" {
		t.Fatalf("step 3 (all cleared): got role=%q aria-live=%q text=%q, want status/polite/empty", s3.Role, s3.Live, s3.Text)
	}
}

func TestA11y_CatalogInactiveCloseButtonKeyboardAndTargetSize(t *testing.T) {
	snap := p90WorkbenchSnapshot(false)
	st := NewState(newFakeBridge(snap))
	st.SetWebViewBackend(NewFakeWebViewBackend())
	defer st.Shutdown()

	if _, err := st.OpenSystemApp(SystemAppScheduleID); err != nil {
		t.Fatalf("OpenSystemApp schedule: %v", err)
	}
	if _, err := st.OpenSystemApp(SystemAppBoardID); err != nil {
		t.Fatalf("OpenSystemApp board: %v", err)
	}
	// Schedule is now an INACTIVE open app while Board is active.
	st.Sidebar().SetCatalogCollapsed(false)

	tt := ui.NewTester(st.Render, WorkbenchReferenceWidth, WorkbenchReferenceHeight)
	tt.Frame()

	// Find the close button for the inactive open app ("提醒与反射") without hovering the row.
	inactiveTitle := ""
	for _, entry := range st.Sidebar().BuildCatalogSnapshot("").OpenItems {
		if entry.AppID == SystemAppScheduleID {
			if entry.IsActive {
				t.Fatalf("expected %s to be inactive", SystemAppScheduleID)
			}
			inactiveTitle = entry.Title
		}
	}
	if inactiveTitle == "" {
		t.Fatalf("expected %s in OpenItems", SystemAppScheduleID)
	}
	closeLabel := "关闭 " + inactiveTitle

	r, ok := tt.Find(closeLabel)
	if !ok {
		t.Fatalf("expected close button %q mounted on inactive open-app row without hover; access=%+v", closeLabel, tt.AccessAll())
	}
	if r.W < 24 || r.H < 24 {
		t.Fatalf("close button %q size = %.1fx%.1f, want >= 24x24px (WCAG 2.2 SC 2.5.8)", closeLabel, r.W, r.H)
	}

	// Tab through focusable controls until the inactive row's close button is focused, then press Enter.
	reached := false
	for i := 0; i < 80; i++ {
		if tt.Focused(closeLabel) {
			reached = true
			break
		}
		tt.Key(0, ui.KeyTab)
		tt.Frame()
	}
	if !reached {
		t.Fatalf("keyboard Tab never reached inactive close button %q", closeLabel)
	}

	tt.Key(0, ui.KeyEnter)
	tt.Frame()

	// Confirm the inactive app was closed by keyboard activation while the active app stayed open.
	for _, entry := range st.Sidebar().BuildCatalogSnapshot("").OpenItems {
		if entry.AppID == SystemAppScheduleID {
			t.Fatalf("expected %s to be closed after pressing Enter on %q", SystemAppScheduleID, closeLabel)
		}
	}
}

func TestA11y_PulseDotReducedMotionInstantAndBoundedDuration(t *testing.T) {
	colors := paletteFor(false)

	// Reference static dot (pulse=false) pixels for direct comparison.
	staticTT := ui.NewTester(func(c *ui.Context) {
		ui.Box(c).Fill().Background(colors.Canvas).Center().Children(func() {
			uiPulseDot(c.Key("test-pulse-static"), colors.Accent, 6, false)
		})
	}, 40, 40)
	staticTT.Frame()
	staticPix := append([]byte(nil), staticTT.Image().Pix...)

	t.Run("FrameMathAndBounds", func(t *testing.T) {
		if draw, _, tick := pulseDotFrame(0, true, true); draw || tick != 0 {
			t.Fatalf("ReduceMotion must not draw ring or schedule tick: draw=%v tick=%v", draw, tick)
		}
		if draw, _, tick := pulseDotFrame(0, false, false); draw || tick != 0 {
			t.Fatalf("pulse=false must not draw ring or schedule tick: draw=%v tick=%v", draw, tick)
		}
		if draw, phase, tick := pulseDotFrame(400*time.Millisecond, true, false); !draw || phase <= 0 || tick != 120*time.Millisecond {
			t.Fatalf("expected active ring at 400ms: draw=%v phase=%v tick=%v", draw, phase, tick)
		}
		if draw, _, tick := pulseDotFrame(4750*time.Millisecond, true, false); !draw || tick != 50*time.Millisecond {
			t.Fatalf("expected clamped final tick 50ms at 4750ms: draw=%v tick=%v", draw, tick)
		}
		if draw, _, tick := pulseDotFrame(4800*time.Millisecond, true, false); draw || tick != 0 {
			t.Fatalf("must stop pulsing at 4800ms (3 cycles): draw=%v tick=%v", draw, tick)
		}
	})

	t.Run("ReduceMotionRendersStaticDot", func(t *testing.T) {
		tt := ui.NewTester(func(c *ui.Context) {
			ui.Box(c).Fill().Background(colors.Canvas).Center().Children(func() {
				uiPulseDot(c.Key("test-pulse-rm"), colors.Accent, 6, true)
			})
		}, 40, 40)
		tt.SetPreferences(ui.Preferences{ReduceMotion: true})
		tt.Frame()
		img0 := append([]byte(nil), tt.Image().Pix...)
		if !bytes.Equal(img0, staticPix) {
			t.Fatalf("uiPulseDot with ReduceMotion=true did not render identically to static dot")
		}
		tt.Advance(600 * time.Millisecond)
		img1 := tt.Image().Pix
		if !bytes.Equal(img1, staticPix) {
			t.Fatalf("uiPulseDot with ReduceMotion=true animated after Advance")
		}
	})

	t.Run("InstantRendersStaticDot", func(t *testing.T) {
		tt := ui.NewTester(func(c *ui.Context) {
			c.DisableAnimations()
			ui.Box(c).Fill().Background(colors.Canvas).Center().Children(func() {
				uiPulseDot(c.Key("test-pulse-instant"), colors.Accent, 6, true)
			})
		}, 40, 40)
		tt.Frame()
		img0 := append([]byte(nil), tt.Image().Pix...)
		if !bytes.Equal(img0, staticPix) {
			t.Fatalf("uiPulseDot with c.Instant()==true did not render identically to static dot")
		}
		tt.Advance(600 * time.Millisecond)
		if !bytes.Equal(tt.Image().Pix, staticPix) {
			t.Fatalf("uiPulseDot with c.Instant()==true animated after Advance")
		}
	})

	t.Run("PulsesInitiallyAndStopsAfter4800ms", func(t *testing.T) {
		tt := ui.NewTester(func(c *ui.Context) {
			ui.Box(c).Fill().Background(colors.Canvas).Center().Children(func() {
				uiPulseDot(c.Key("test-pulse-bounded"), colors.Accent, 6, true)
			})
		}, 40, 40)
		tt.Frame()
		img0 := append([]byte(nil), tt.Image().Pix...)
		if bytes.Equal(img0, staticPix) {
			t.Fatalf("expected uiPulseDot to draw expanding ring initially when ReduceMotion is false")
		}

		// Advance 480ms within first cycle: ring radius/alpha changes.
		tt.Advance(480 * time.Millisecond)
		imgMid := append([]byte(nil), tt.Image().Pix...)
		if bytes.Equal(imgMid, img0) || bytes.Equal(imgMid, staticPix) {
			t.Fatalf("expected uiPulseDot ring to animate during initial 4.8s window")
		}

		// Advance past 4.8s total elapsed time (3 x 1600ms cycles): must settle to static dot.
		tt.Advance(4500 * time.Millisecond)
		imgSettled := append([]byte(nil), tt.Image().Pix...)
		if !bytes.Equal(imgSettled, staticPix) {
			t.Fatalf("expected uiPulseDot to stop pulsing and render static dot after 4.8s (WCAG 2.2 SC 2.2.2)")
		}

		// Advancing further must keep the exact static dot pixels.
		tt.Advance(1 * time.Second)
		if !bytes.Equal(tt.Image().Pix, staticPix) {
			t.Fatalf("expected uiPulseDot to remain static after 4.8s cap")
		}
	})

	t.Run("CallSitesRenderCleanlyUnderReduceMotionAnd4800ms", func(t *testing.T) {
		snap := sampleSnapshot()
		st := NewState(newFakeBridge(snap))
		defer st.Shutdown()

		tt := ui.NewTester(st.Render, defaultWidth, defaultHeight)

		// 1. Streaming thinking indicator (views.go:L725).
		st.mu.Lock()
		st.streamingActive = true
		st.ActiveToolTitle = "正在检索上下文…"
		st.mu.Unlock()
		tt.Frame()
		tt.Advance(5 * time.Second)
		if !tt.HasText("正在检索上下文…") {
			t.Fatalf("expected streaming thinking indicator to remain visible after 4.8s pulse stop")
		}

		// 2. Running tool card (stream_cards.go:L549) under ReduceMotion.
		tt.SetPreferences(ui.Preferences{ReduceMotion: true})
		st.mu.Lock()
		st.StreamingTools = []model.ToolStep{
			{ID: "tool-1", Title: "读取文件", Status: "running", StartedAt: time.Now()},
		}
		st.mu.Unlock()
		tt.Frame()
		tt.Advance(1 * time.Second)
		if !tt.HasText("读取文件") {
			t.Fatalf("expected running tool card to render cleanly under ReduceMotion")
		}

		// 3. Agent picker probing indicator (overlays.go:L642) renders visibly and stops pulsing after 4.8s.
		tt.SetPreferences(ui.Preferences{ReduceMotion: false})
		var probingAgentName string
		st.mu.Lock()
		st.streamingActive = false
		st.StreamingTools = nil
		st.activeOverlay = OverlayAgentPicker
		if len(st.agents) > 0 {
			st.agents[0].Probing = true
			st.pickerAgentID = st.agents[0].ID
			probingAgentName = st.agents[0].Name
		} else {
			st.agents = []model.DiscoveredAgent{{ID: "agent-1", Name: "Claude", Installed: true, Probing: true}}
			st.pickerAgentID = "agent-1"
			probingAgentName = "Claude"
		}
		st.mu.Unlock()
		tt.Frame()
		wantHeader := probingAgentName + " 的模型"
		if !tt.HasText(wantHeader) {
			t.Fatalf("expected agent picker overlay header %q to be visible", wantHeader)
		}
		if !tt.FramePending() {
			t.Fatalf("expected probing pulse dot to schedule animation frame initially")
		}
		tt.Advance(5 * time.Second)
		if !tt.HasText(wantHeader) {
			t.Fatalf("expected agent picker overlay header %q to remain visible after 4.8s", wantHeader)
		}
		if tt.FramePending() {
			t.Fatalf("expected agent picker probing pulse dot to stop requesting frames after 4.8s")
		}
		settledPix := append([]byte(nil), tt.Image().Pix...)
		tt.Advance(1 * time.Second)
		if !bytes.Equal(tt.Image().Pix, settledPix) {
			t.Fatalf("expected agent picker probing overlay pixels to remain static after 4.8s pulse cap")
		}
	})
}
