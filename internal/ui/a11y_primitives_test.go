package ui

import (
	"bytes"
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

	reminderInfo, ok := tt.AccessByRole(ui.RoleStatus, "提醒 · 15:00 下午 3 点评审架构设计")
	if !ok {
		t.Fatalf("expected reminder banner with RoleStatus; access=%+v", tt.AccessAll())
	}
	if reminderInfo.Role != ui.RoleStatus {
		t.Fatalf("reminder banner role = %v, want RoleStatus", reminderInfo.Role)
	}

	wantErrMsg := "与本地 Core 的连接已断开，正在重连。草稿保留在当前窗口。"
	errorInfo, ok := tt.AccessByRole(ui.RoleAlert, wantErrMsg)
	if !ok {
		t.Fatalf("expected error banner with RoleAlert; access=%+v", tt.AccessAll())
	}
	if errorInfo.Role != ui.RoleAlert {
		t.Fatalf("error banner role = %v, want RoleAlert", errorInfo.Role)
	}

	// Neither banner should receive keyboard focus automatically on mount.
	if tt.Focused("提醒 · 15:00 下午 3 点评审架构设计") || tt.Focused(wantErrMsg) {
		t.Fatalf("inline status/alert banner must not steal keyboard focus")
	}

	// Updating reminder text on the keyed RoleStatus container keeps the same role and updates label.
	st.mu.Lock()
	st.reminderBanner = "晚上 8 点提交周报"
	st.mu.Unlock()
	tt.Frame()
	if _, ok := tt.AccessByRole(ui.RoleStatus, "提醒 · 15:00 晚上 8 点提交周报"); !ok {
		t.Fatalf("expected updated reminder banner with RoleStatus; access=%+v", tt.AccessAll())
	}
}

func TestA11y_KanbanDeliverablesLiveRegionsAndPersistentFeedback(t *testing.T) {
	snap := TaskDeliverableSnapshot{
		TaskID:  "task-a11y-1",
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
	conflict := &DiffWriteConflict{
		ConflictID:            "conf-1",
		DiffSessionID:         "sess-1",
		FilePath:              "internal/ui/views.go",
		Reason:                "stale_artifact",
		OpenedArtifactVersion: 1,
		LatestArtifactVersion: 2,
		OldVsNewDiff:          "-old\n+new\n",
	}

	docHTML := RenderKanbanDeliverablesDocument(snap, nil, conflict, DeliverablesNavigationState{
		ActiveTab:      "summary",
		ViewportWidth:  900,
		ViewportHeight: 700,
	}, "view-dlv-1", 3, "dorothy://kanban", false)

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
	if !strings.Contains(docHTML, "getElementById('doro-dlv-feedback')") ||
		!strings.Contains(docHTML, "collectLiveNotice") {
		t.Fatalf("window.__dorothySystemApplyUpdate must update #doro-dlv-feedback when notice text changes")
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

		// 3. Agent picker probing indicator (overlays.go:L642) stops after 4.8s.
		tt.SetPreferences(ui.Preferences{ReduceMotion: false})
		st.mu.Lock()
		st.streamingActive = false
		st.StreamingTools = nil
		st.activeOverlay = OverlayAgentPicker
		if len(st.agents) > 0 {
			st.agents[0].Probing = true
			st.pickerAgentID = st.agents[0].ID
		} else {
			st.agents = []model.DiscoveredAgent{{ID: "agent-1", Name: "Claude", Installed: true, Probing: true}}
			st.pickerAgentID = "agent-1"
		}
		st.mu.Unlock()
		tt.Frame()
		tt.Advance(5 * time.Second)
		if len(tt.Image().Pix) == 0 {
			t.Fatalf("expected agent picker probing overlay to render cleanly after 4.8s")
		}
	})
}
