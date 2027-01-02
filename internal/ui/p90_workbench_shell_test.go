package ui

import (
	"bytes"
	"errors"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"dorothy/internal/model"
)

func rectsOverlap(a, b ui.Rect) bool {
	if a.W <= 0 || a.H <= 0 || b.W <= 0 || b.H <= 0 {
		return false
	}
	return a.X < b.X+b.W && b.X < a.X+a.W && a.Y < b.Y+b.H && b.Y < a.Y+a.H
}

func assertRectInBounds(t *testing.T, name string, r ui.Rect, maxW, maxH float32) {
	t.Helper()
	if r.W <= 0 || r.H <= 0 {
		t.Fatalf("element %q has empty rect: %+v", name, r)
	}
	if r.X < -0.5 || r.Y < -0.5 || r.X+r.W > maxW+0.5 || r.Y+r.H > maxH+0.5 {
		t.Fatalf("element %q clipped outside [0..%.0f, 0..%.0f]: %+v", name, maxW, maxH, r)
	}
}

func assertNoPairwiseOverlap(t *testing.T, tt *ui.Tester, names []string, maxW, maxH float32) {
	t.Helper()
	rects := make([]ui.Rect, 0, len(names))
	for _, name := range names {
		r, ok := tt.Find(name)
		if !ok {
			t.Fatalf("expected element %q to be rendered; texts=%v", name, tt.Texts())
		}
		assertRectInBounds(t, name, r, maxW, maxH)
		rects = append(rects, r)
	}
	for i := 0; i < len(rects); i++ {
		for j := i + 1; j < len(rects); j++ {
			if rectsOverlap(rects[i], rects[j]) {
				t.Fatalf("overlap detected between %q (%+v) and %q (%+v)", names[i], rects[i], names[j], rects[j])
			}
		}
	}
}

func assertValidNonBlankPNG(t *testing.T, path string, wantW, wantH int) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read PNG %s: %v", path, err)
	}
	if len(data) < 1024 {
		t.Fatalf("PNG %s unexpectedly small (%d bytes)", path, len(data))
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode PNG %s: %v", path, err)
	}
	b := img.Bounds()
	if b.Dx() != wantW || b.Dy() != wantH {
		t.Fatalf("PNG %s dimensions=%dx%d want %dx%d", path, b.Dx(), b.Dy(), wantW, wantH)
	}
	// Verify rendered frame has visual diversity (not a flat blank fill).
	first := img.At(b.Min.X+4, b.Min.Y+4)
	varied := false
	for y := b.Min.Y; y < b.Max.Y && !varied; y += 16 {
		for x := b.Min.X; x < b.Max.X; x += 16 {
			if img.At(x, y) != first {
				varied = true
				break
			}
		}
	}
	if !varied {
		t.Fatalf("PNG %s appears blank / single-color", path)
	}
}

func p90WorkbenchSnapshot(dark bool) model.StateSnapshot {
	now := time.Date(2026, 12, 20, 17, 55, 0, 0, time.UTC)
	snap := sampleSnapshot()
	if dark {
		snap.Config.Theme = "dark"
	} else {
		snap.Config.Theme = "light"
	}
	snap.Status.AgentConnected = true
	snap.Status.ActualHarness = model.HarnessOpenCode
	snap.Status.ActualModel = "deepseek-v4.1-flash"
	snap.Tasks = []model.ManagedTask{
		{
			ID:           "task-102",
			Title:        "段拓扑合并交接逻辑",
			Status:       "running",
			Harness:      model.HarnessClaude,
			Model:        "claude-sonnet-4",
			BranchRef:    "task/fork-01",
			SegmentID:    "seg-fork-01",
			WorktreePath: `H:\Worktrees\task-102`,
			ProgressNote: "14 项边界单测验证中",
			Version:      3,
			CreatedAt:    now.Add(-2 * time.Minute),
			UpdatedAt:    now,
		},
	}
	snap.Branches = []model.BranchRefState{
		{
			Ref:           "main",
			Role:          model.SegmentRoleMain,
			HeadSegmentID: "seg-main-01",
			RefVersion:    4,
			UpdatedAt:     now,
		},
		{
			Ref:           "task/fork-01",
			Role:          model.SegmentRoleTask,
			HeadSegmentID: "seg-fork-01",
			TaskID:        "task-102",
			RefVersion:    2,
			UpdatedAt:     now,
		},
	}
	return snap
}

func TestP90StageB_ThreePaneShellWindowControlIsolationAndFocusCollapse(t *testing.T) {
	snap := p90WorkbenchSnapshot(false)
	st := NewState(newFakeBridge(snap))
	st.SetWebViewBackend(NewFakeWebViewBackend())
	defer st.Shutdown()

	var minCalls, maxCalls, closeCalls int
	st.SetWindowControls(&WindowControls{
		Minimize:       func() { minCalls++ },
		ToggleMaximize: func() { maxCalls++ },
		Close:          func() { closeCalls++ },
	})

	// Register an MCP App + External Sandbox App in catalog.
	mcpOrigin := MCPAppSandboxOrigin("github", "ui://pr-review/61")
	if _, err := st.Sidebar().OpenExternalApp(SideAppDescriptor{
		AppID:       "mcp-github-pr61",
		Title:       "GitHub PR #61 审阅",
		Subtitle:    "MCP App · GitHub Server",
		Trust:       AppTrustExternal,
		Origin:      mcpOrigin,
		ServerLabel: "GitHub Server",
		IsMCPApp:    true,
		WorkspaceID: "ws-main",
		ReadOnly:    true,
	}, st.sanitizedViewProjectionLocked(), false); err != nil {
		t.Fatalf("OpenExternalApp MCP: %v", err)
	}

	// 1. Expanded 3-pane mode at 1440x900: verify 48px continuous topbar & window controls isolation.
	tt := ui.NewTester(st.Render, WorkbenchReferenceWidth, WorkbenchReferenceHeight)
	tt.Frame()

	shortcutLbl := catalogSearchShortcutLabel()
	for _, want := range []string{"桃乐丝", "应用目录", "筛选应用", shortcutLbl, "已打开 (1)", "回收非活跃", "接入网页 / MCP", "设置", "MCP App · GitHub Server"} {
		if !tt.HasText(want) {
			t.Fatalf("expanded 3-pane missing %q; texts=%v", want, tt.Texts())
		}
	}

	// Window controls MUST sit at extreme top-right of the 1440px window and NEVER in the 420px chat column.
	assertNoPairwiseOverlap(t, tt, []string{"桃乐丝", "应用目录", "收起目录", "刷新", "固定", "关闭当前视图", "最小化", "最大化或还原", "收起到托盘"}, WorkbenchReferenceWidth, TopBarHeight)

	minR, _ := tt.Find("最小化")
	maxR, _ := tt.Find("最大化或还原")
	closeWinR, _ := tt.Find("收起到托盘")
	closeViewR, _ := tt.Find("关闭当前视图")
	if minR.X <= 1200 || closeWinR.X <= closeViewR.X+closeViewR.W {
		t.Fatalf("window controls not isolated at far top-right: closeView=%+v min=%+v max=%+v closeWin=%+v", closeViewR, minR, maxR, closeWinR)
	}
	if err := tt.Click("最小化"); err != nil {
		t.Fatalf("click 最小化: %v", err)
	}
	if err := tt.Click("最大化或还原"); err != nil {
		t.Fatalf("click 最大化或还原: %v", err)
	}
	if err := tt.Click("收起到托盘"); err != nil {
		t.Fatalf("click 收起到托盘: %v", err)
	}
	if minCalls != 1 || maxCalls != 1 || closeCalls != 1 {
		t.Fatalf("window controls callbacks mismatch: min=%d max=%d close=%d", minCalls, maxCalls, closeCalls)
	}

	// 2. Collapse directory (< 收起) -> 2-pane focus mode with reopen pill + accessible 关闭当前视图.
	if err := tt.Click("收起目录"); err != nil {
		t.Fatalf("click 收起目录: %v", err)
	}
	tt.Frame()
	if !st.Sidebar().CatalogCollapsed() {
		t.Fatal("expected catalog collapsed after clicking 收起目录")
	}
	if !tt.HasText("应用目录 (") || !tt.HasText("1 已打开") || !tt.HasText(shortcutLbl) {
		t.Fatalf("collapsed focus mode missing reopen pill or open count; texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("关闭当前视图"); !ok {
		t.Fatal("App toolbar 关闭当前视图 must remain accessible in collapsed focus mode")
	}
	assertNoPairwiseOverlap(t, tt, []string{"桃乐丝", "展开应用目录", "刷新", "固定", "关闭当前视图", "最小化", "最大化或还原", "收起到托盘"}, WorkbenchReferenceWidth, TopBarHeight)

	// 3. Pressing Cmd/Ctrl+K auto-expands catalog and focuses search field.
	tt.Key(ui.Cmd, ui.KeyK)
	tt.Frame()
	if st.Sidebar().CatalogCollapsed() {
		t.Fatal("expected Cmd/Ctrl+K to auto-expand collapsed catalog")
	}
	if !tt.Focused("筛选应用") {
		t.Fatal("expected Cmd/Ctrl+K to focus catalog search input")
	}

	// 4. Narrow <760px overlay switching preserves chat draft, panel LocalDraft, and ActiveSelection.
	st.SetChatDraft("窄屏切换不丢主对话草稿")
	_ = st.Sidebar().SetPanelDraft("mcp-github-pr61", "审阅备注草稿")
	_, _ = st.Sidebar().SetPanelSelection("mcp-github-pr61", "internal/core/segments.go", "return ErrInvalidSegmentBoundary", "L42-L58")

	ttNarrow := ui.NewTester(st.Render, 640, 780)
	ttNarrow.Frame()
	if !ttNarrow.HasText("返回对话") {
		t.Fatalf("expected narrow overlay back button at 640px; texts=%v", ttNarrow.Texts())
	}
	if err := ttNarrow.Click("返回对话"); err != nil {
		t.Fatalf("click 返回对话: %v", err)
	}
	ttNarrow.Frame()
	if st.ChatDraft() != "窄屏切换不丢主对话草稿" {
		t.Fatalf("chat draft lost in narrow mode: %q", st.ChatDraft())
	}
	sbSnap := st.Sidebar().Snapshot()
	if sbSnap.ActivePanel == nil || sbSnap.ActivePanel.LocalDraft != "审阅备注草稿" || sbSnap.ActiveSelection == nil {
		t.Fatalf("panel draft or selection lost in narrow mode: panel=%+v sel=%+v", sbSnap.ActivePanel, sbSnap.ActiveSelection)
	}

	// 5. Closing all side Apps returns cleanly to 460x780 single-column mode with window controls on chat topbar.
	st.Sidebar().CloseAll()
	ttCompact := ui.NewTester(st.Render, CompactWidth, CompactHeight)
	ttCompact.Frame()
	assertNoPairwiseOverlap(t, ttCompact, []string{"桃乐丝", "工作台", "最小化", "收起到托盘"}, CompactWidth, TopBarHeight)
	for _, redundant := range []string{"记忆", "提醒", "设置", "侧边 App"} {
		if _, found := ttCompact.Find(redundant); found {
			t.Fatalf("compact 460x780 topbar should not render redundant button %q alongside unified 工作台 button", redundant)
		}
	}
	if _, hasMax := ttCompact.Find("最大化或还原"); hasMax {
		t.Fatal("compact 460x780 single-column mode should omit maximize button per Screen 04")
	}
}

func TestP90StageB_ReclaimInactiveAndUnsavedDraftProtection(t *testing.T) {
	snap := p90WorkbenchSnapshot(false)
	st := NewState(newFakeBridge(snap))
	fakeWV := NewFakeWebViewBackend()
	st.SetWebViewBackend(fakeWV)
	defer st.Shutdown()

	sb := st.Sidebar()
	sb.RegisterBuiltinSampleApps()
	// Open 4 panels: Memory (inactive, clean), Schedule (inactive, pinned, clean),
	// External (inactive, has LocalDraft), Board (active).
	if _, err := st.OpenSystemApp(SystemAppMemoryID); err != nil {
		t.Fatalf("open memory: %v", err)
	}
	if _, err := st.OpenSystemApp(SystemAppScheduleID); err != nil {
		t.Fatalf("open schedule: %v", err)
	}
	if err := sb.PinApp(SystemAppScheduleID); err != nil {
		t.Fatalf("pin schedule: %v", err)
	}
	if _, err := st.OpenSideApp(SampleAppExternalID); err != nil {
		t.Fatalf("open external: %v", err)
	}
	if err := sb.SetPanelDraft(SampleAppExternalID, "第三段未保存草稿内容"); err != nil {
		t.Fatalf("set draft: %v", err)
	}
	if _, err := st.OpenSystemApp(SystemAppBoardID); err != nil {
		t.Fatalf("open board: %v", err)
	}

	// Verify UI renders "草稿" badge on inactive draft panel and "回收非活跃" reclaims ONLY clean inactive views.
	tt := ui.NewTester(st.Render, WorkbenchReferenceWidth, WorkbenchReferenceHeight)
	tt.Frame()
	if !tt.HasText("已打开 (4)") || !tt.HasText("草稿") || !tt.HasText("回收非活跃") {
		t.Fatalf("expected 4 open panels with draft tag and reclaim button; texts=%v", tt.Texts())
	}

	if err := tt.Click("回收非活跃"); err != nil {
		t.Fatalf("click 回收非活跃: %v", err)
	}
	tt.Frame()

	after := sb.Snapshot()
	if len(after.OpenTabs) != 2 {
		t.Fatalf("expected 2 open tabs preserved (active + LocalDraft), got %d: %+v", len(after.OpenTabs), after.OpenTabs)
	}
	if after.ActiveAppID != SystemAppBoardID {
		t.Fatalf("active app changed unexpectedly: %q", after.ActiveAppID)
	}
	hasExternal := false
	for _, tab := range after.OpenTabs {
		if tab.AppID == SampleAppExternalID && tab.LocalDraft == "第三段未保存草稿内容" {
			hasExternal = true
		}
	}
	if !hasExternal {
		t.Fatalf("inactive panel with LocalDraft must be preserved by 回收非活跃; tabs=%+v", after.OpenTabs)
	}

	// Closed pinned app (Schedule) must appear in "已固定 · 休眠" with zero background occupancy or wakes.
	cat := sb.BuildCatalogSnapshot("")
	if len(cat.PinnedDormantItems) != 1 || cat.PinnedDormantItems[0].AppID != SystemAppScheduleID {
		t.Fatalf("expected Schedule in PinnedDormantItems, got %+v", cat.PinnedDormantItems)
	}
	if after.Metrics.WakeCount != 0 {
		t.Fatalf("reclaim/dormant pin must wake Agent 0 times, got %d", after.Metrics.WakeCount)
	}

	// Switch to draft-bearing panel and click "关闭当前视图" -> MUST show unsaved-draft confirmation!
	if _, err := st.OpenSideApp(SampleAppExternalID); err != nil {
		t.Fatalf("switch to external: %v", err)
	}
	tt.Frame()
	if !tt.HasText("草稿未存") {
		t.Fatalf("expected 草稿未存 badge on topbar for draft-bearing view; texts=%v", tt.Texts())
	}
	if err := tt.Click("关闭当前视图"); err != nil {
		t.Fatalf("click 关闭当前视图: %v", err)
	}
	tt.Frame()

	if sb.PendingCloseConfirm() == nil {
		t.Fatal("closing view with LocalDraft must trigger non-destructive confirmation, not silent close")
	}
	if !tt.HasText("继续编辑") || !tt.HasText("保留草稿缓存并关闭视图") || !tt.HasText("放弃未保存草稿并关闭") {
		t.Fatalf("confirmation modal missing required options; texts=%v", tt.Texts())
	}

	// 1) "继续编辑" preserves view & draft.
	if err := tt.Click("继续编辑"); err != nil {
		t.Fatalf("click 继续编辑: %v", err)
	}
	tt.Frame()
	if sb.PendingCloseConfirm() != nil || sb.Snapshot().ActiveAppID != SampleAppExternalID {
		t.Fatal("继续编辑 should dismiss modal and keep panel open")
	}

	// 2) "保留草稿缓存并关闭视图" caches draft locally and closes only that view.
	if err := tt.Click("关闭当前视图"); err != nil {
		t.Fatalf("click 关闭当前视图 (second): %v", err)
	}
	tt.Frame()
	if err := tt.Click("保留草稿缓存并关闭视图"); err != nil {
		t.Fatalf("click 保留草稿缓存并关闭视图: %v", err)
	}
	tt.Frame()
	if got := sb.CachedDraft(SampleAppExternalID); got != "第三段未保存草稿内容" {
		t.Fatalf("expected cached draft preserved, got %q", got)
	}
	if sb.Snapshot().ActiveAppID != SystemAppBoardID {
		t.Fatalf("expected active view to fall back to remaining open tab %s, got %s", SystemAppBoardID, sb.Snapshot().ActiveAppID)
	}

	// Reopening after "保留草稿缓存并关闭视图" restores LocalDraft cleanly.
	reopened, err := st.OpenSideApp(SampleAppExternalID)
	if err != nil {
		t.Fatalf("reopen external: %v", err)
	}
	if reopened.LocalDraft != "第三段未保存草稿内容" {
		t.Fatalf("expected cached draft restored on reopen, got %q", reopened.LocalDraft)
	}

	// CollapseWorkbench closes clean tabs (Board) and prompts for the draft-bearing tab (External).
	if collapsed, needsConfirm := sb.CollapseWorkbench(); collapsed || !needsConfirm {
		t.Fatalf("expected CollapseWorkbench to protect LocalDraft with confirmation, got collapsed=%v needsConfirm=%v", collapsed, needsConfirm)
	}
	if len(sb.Snapshot().OpenTabs) != 1 || sb.Snapshot().ActiveAppID != SampleAppExternalID {
		t.Fatalf("expected only draft-bearing panel remaining during CollapseWorkbench confirm, got %+v", sb.Snapshot().OpenTabs)
	}

	// 3) "放弃未保存草稿并关闭" discards draft cleanly.
	if !sb.ConfirmCloseDiscardDraft(SampleAppExternalID) {
		t.Fatal("expected ConfirmCloseDiscardDraft to close panel")
	}
	if sb.CachedDraft(SampleAppExternalID) != "" {
		t.Fatalf("expected cached draft cleared on discard, got %q", sb.CachedDraft(SampleAppExternalID))
	}
	if len(sb.Snapshot().OpenTabs) != 0 {
		t.Fatalf("expected zero open tabs after discarding last draft panel, got %d", len(sb.Snapshot().OpenTabs))
	}
}

func TestP90StageB_ThreeTierTrustDomainNonEscalation(t *testing.T) {
	sb := NewSidebarManager(NewFakeWebViewBackend())
	defer sb.CloseAll()

	// External registration claiming system trust or dorothy-app:// MUST fail-closed.
	if err := sb.RegisterExternalCatalogApp(SideAppDescriptor{
		AppID:  "spoof-sys",
		Title:  "伪造系统页",
		Trust:  AppTrustSystem,
		Origin: "https://evil.example.com",
	}); err == nil {
		t.Fatal("expected ErrUntrustedSystemClaim for external app claiming AppTrustSystem")
	}
	if err := sb.RegisterExternalCatalogApp(SideAppDescriptor{
		AppID:  "spoof-scheme",
		Title:  "伪造协议",
		Trust:  AppTrustExternal,
		Origin: "dorothy-app://system-settings",
	}); err == nil {
		t.Fatal("expected ErrUntrustedSystemClaim for dorothy-app:// external claim")
	}
	// Regression (Gemini P2 #2): IsMCPApp:true with empty origin MUST be rejected fail-closed.
	if err := sb.RegisterExternalCatalogApp(SideAppDescriptor{
		AppID:    "spoof-mcp-empty",
		Title:    "空源伪造 MCP",
		Trust:    AppTrustExternal,
		Origin:   "",
		IsMCPApp: true,
	}); err == nil {
		t.Fatal("expected ErrViewOriginMismatch for IsMCPApp:true with empty origin")
	}
	// Regression (Gemini P2 #2): IsMCPApp:true with non-MCP origin MUST rewrite IsMCPApp=false -> External Sandbox.
	if err := sb.RegisterExternalCatalogApp(SideAppDescriptor{
		AppID:    "spoof-mcp-ext",
		Title:    "外部伪造 MCP",
		Trust:    AppTrustExternal,
		Origin:   "https://spoof-mcp.example.com",
		IsMCPApp: true,
	}); err != nil {
		t.Fatalf("register non-MCP origin: %v", err)
	}
	// Regression (Gemini P2 #1): Long URLs sharing a 40+ char prefix MUST produce distinct externalWebAppIDs.
	idA := externalWebAppID("https://docs.very-long-enterprise-domain.example.com/workspace/project/doc-alpha")
	idB := externalWebAppID("https://docs.very-long-enterprise-domain.example.com/workspace/project/doc-beta")
	if idA == idB || !strings.HasPrefix(idA, "web-") || !strings.HasPrefix(idB, "web-") {
		t.Fatalf("expected distinct collision-resistant web AppIDs, got idA=%q idB=%q", idA, idB)
	}

	// Legitimate MCP App and External Web App are strictly separated into their respective tiers.
	mcpOrigin := MCPAppSandboxOrigin("linear", "ui://board/1")
	if err := sb.RegisterExternalCatalogApp(SideAppDescriptor{
		AppID:       "mcp-linear",
		Title:       "Linear 迭代板",
		Trust:       AppTrustExternal,
		Origin:      mcpOrigin,
		ServerLabel: "Linear",
		IsMCPApp:    true,
	}); err != nil {
		t.Fatalf("register MCP app: %v", err)
	}
	if err := sb.RegisterExternalCatalogApp(SideAppDescriptor{
		AppID:  "ext-notion",
		Title:  "Notion 方案文档",
		Trust:  AppTrustExternal,
		Origin: "https://notion.example.com",
	}); err != nil {
		t.Fatalf("register external app: %v", err)
	}

	cat := sb.BuildCatalogSnapshot("")
	for _, sysItem := range cat.SystemItems {
		if sysItem.AppID == "mcp-linear" || sysItem.AppID == "ext-notion" || sysItem.TrustDomain != TrustDomainSystem {
			t.Fatalf("non-system app leaked into SystemItems: %+v", sysItem)
		}
	}
	if len(cat.MCPItems) != 1 || cat.MCPItems[0].TrustDomain != TrustDomainMCP || cat.MCPItems[0].AppID != "mcp-linear" {
		t.Fatalf("expected only verified mcp-linear in MCPItems with TrustDomainMCP, got %+v", cat.MCPItems)
	}
	foundNotion, foundSpoofAsSandbox := false, false
	for _, ext := range cat.ExternalItems {
		if ext.AppID == "ext-notion" && ext.TrustDomain == TrustDomainExternalSandbox {
			foundNotion = true
		}
		if ext.AppID == "spoof-mcp-ext" && ext.TrustDomain == TrustDomainExternalSandbox {
			foundSpoofAsSandbox = true
		}
	}
	if !foundNotion || !foundSpoofAsSandbox {
		t.Fatalf("expected ext-notion and downgraded spoof-mcp-ext in ExternalItems, got %+v", cat.ExternalItems)
	}

	// MCP origin drift downgrades fail-closed to External Sandbox.
	if dom := ResolveWorkbenchTrustDomain(AppTrustExternal, "https://drifted.example.com", true); dom != TrustDomainExternalSandbox {
		t.Fatalf("drifted MCP origin must downgrade to external_sandbox, got %s", dom)
	}

	// Workspace scope & search filtering in catalog.
	_ = sb.RegisterExternalCatalogApp(SideAppDescriptor{
		AppID: "ext-ws-b", Title: "其他工作区文档", Trust: AppTrustExternal, Origin: "https://other.example.com", WorkspaceID: "ws-b",
	})
	sb.SetCatalogScope(CatalogScopeWorkspace)
	wsCat := sb.BuildCatalogSnapshot("ws-a")
	for _, ext := range wsCat.ExternalItems {
		if ext.AppID == "ext-ws-b" {
			t.Fatalf("workspace-scoped catalog leaked foreign workspace app: %+v", ext)
		}
	}
	sb.SetCatalogScope(CatalogScopeAll)
	sb.SetCatalogSearchQuery("Linear")
	searchCat := sb.BuildCatalogSnapshot("ws-a")
	if len(searchCat.MCPItems) != 1 || searchCat.MCPItems[0].AppID != "mcp-linear" || len(searchCat.ExternalItems) != 0 {
		t.Fatalf("catalog search filter mismatch: mcp=%+v ext=%+v", searchCat.MCPItems, searchCat.ExternalItems)
	}
}

func TestP90StageC_BackgroundForkStripSummarySyncAndSelectionChips(t *testing.T) {
	snap := p90WorkbenchSnapshot(false)
	bridge := newFakeBridge(snap)
	st := NewState(bridge)
	st.SetWebViewBackend(NewFakeWebViewBackend())
	defer st.Shutdown()

	mcpOrigin := MCPAppSandboxOrigin("github", "ui://pr-review/61")
	opened, err := st.Sidebar().OpenExternalApp(SideAppDescriptor{
		AppID:       "mcp-github-pr61",
		Title:       "GitHub PR #61 审阅",
		Trust:       AppTrustExternal,
		Origin:      mcpOrigin,
		ServerLabel: "GitHub Server",
		IsMCPApp:    true,
		ReadOnly:    true,
	}, st.sanitizedViewProjectionLocked(), false)
	if err != nil {
		t.Fatalf("open mcp pr: %v", err)
	}
	if _, err := st.Sidebar().SetPanelSelection("mcp-github-pr61", "internal/core/segments.go", "return ErrInvalidSegmentBoundary", "L42-L58"); err != nil {
		t.Fatalf("SetPanelSelection: %v", err)
	}
	if !st.Sidebar().AttachActiveSelectionToDraft() {
		t.Fatal("expected AttachActiveSelectionToDraft to succeed")
	}

	target := SummaryCardTarget{
		ID:          "pr-61",
		AppID:       "mcp-github-pr61",
		ViewID:      opened.ViewID,
		NavEpoch:    opened.NavEpoch,
		ObjectID:    "internal/core/segments.go",
		RangeLabel:  "L42-L58",
		Title:       "GitHub PR #61 · 合并交接保护",
		Subtitle:    "internal/core/segments.go:L42-L58",
		BadgeText:   "4/4 通过",
		TrustDomain: TrustDomainMCP,
	}
	st.SetSummaryCards([]SummaryCardTarget{target})

	// 1. Exact match -> "已在右侧展开" AND "定位到 L42-L58" visible, plus fork strip & composer reference chip.
	sbSnap := st.Sidebar().Snapshot()
	syncOK := VerifySummaryCardSync(target, sbSnap, true)
	if !syncOK.ExpandedInRightPane || !syncOK.ShowLocateButton || syncOK.StatusLabel != "已在右侧展开" || syncOK.LocateLabel != "定位到 L42-L58" {
		t.Fatalf("expected full live sync match, got %+v", syncOK)
	}

	tt := ui.NewTester(st.Render, WorkbenchReferenceWidth, WorkbenchReferenceHeight)
	tt.Frame()
	for _, want := range []string{"后台分叉 · 段拓扑合并交接逻辑", "插话引导", "进度", "已在右侧展开", "定位到 L42-L58", "引用自 GitHub PR #61 审阅", "已引用 L42-L58"} {
		if !tt.HasText(want) {
			t.Fatalf("Stage C UI missing %q; texts=%v", want, tt.Texts())
		}
	}

	// Clicking "插话引导" must stage steering target without clobbering existing draft or sending.
	st.SetChatDraft("保留原有边界检查")
	if err := tt.Click("插话引导"); err != nil {
		t.Fatalf("click 插话引导: %v", err)
	}
	tt.Frame()
	forkID, _ := st.SteeringForkTarget()
	if forkID != "task/fork-01" || st.ChatDraft() != "保留原有边界检查" || len(bridge.Commands()) != 0 {
		t.Fatalf("unexpected steering state: forkID=%q draft=%q cmds=%d", forkID, st.ChatDraft(), len(bridge.Commands()))
	}

	// 2. ActiveAppID alone (missing ViewID and ObjectID) MUST fail-closed.
	syncAppOnly := VerifySummaryCardSync(SummaryCardTarget{AppID: "mcp-github-pr61"}, sbSnap, true)
	if syncAppOnly.ExpandedInRightPane || syncAppOnly.ShowLocateButton || syncAppOnly.MismatchReason != "target_identity_insufficient" {
		t.Fatalf("AppID-only target must never claim expanded, got %+v", syncAppOnly)
	}
	// Regression (Gemini P3 #4): NavEpoch == 0 MUST fail-closed when panel.NavEpoch > 0.
	noEpochTarget := target
	noEpochTarget.NavEpoch = 0
	syncNoEpoch := VerifySummaryCardSync(noEpochTarget, sbSnap, true)
	if syncNoEpoch.ExpandedInRightPane || syncNoEpoch.ShowLocateButton || syncNoEpoch.MismatchReason != "nav_epoch_missing" {
		t.Fatalf("NavEpoch==0 target must fail-closed, got %+v", syncNoEpoch)
	}

	// 3. Object switched on SAME AppID -> MUST NOT claim "已在右侧展开" or show "定位到 ...".
	_ = st.Sidebar().SetPanelObject("mcp-github-pr61", "internal/core/other.go")
	syncObjMismatch := VerifySummaryCardSync(target, st.Sidebar().Snapshot(), true)
	if syncObjMismatch.ExpandedInRightPane || syncObjMismatch.ShowLocateButton || syncObjMismatch.MismatchReason != "object_mismatch" {
		t.Fatalf("object mismatch must hide expanded/locate badges, got %+v", syncObjMismatch)
	}

	// 3. Range mismatch -> Expanded true, ShowLocateButton strictly false!
	_, _ = st.Sidebar().SetPanelSelection("mcp-github-pr61", "internal/core/segments.go", "other lines", "L90-L95")
	syncRangeMismatch := VerifySummaryCardSync(target, st.Sidebar().Snapshot(), true)
	if !syncRangeMismatch.ExpandedInRightPane || syncRangeMismatch.ShowLocateButton || syncRangeMismatch.MismatchReason != "range_mismatch" {
		t.Fatalf("range mismatch must hide 定位到..., got %+v", syncRangeMismatch)
	}

	// 4. RefreshApp bumps NavEpoch & clears selection -> stale target MUST hide both badges!
	if _, err := st.RefreshSideApp("mcp-github-pr61"); err != nil {
		t.Fatalf("RefreshSideApp: %v", err)
	}
	syncEpochStale := VerifySummaryCardSync(target, st.Sidebar().Snapshot(), true)
	if syncEpochStale.ExpandedInRightPane || syncEpochStale.ShowLocateButton || syncEpochStale.MismatchReason != "nav_epoch_stale" {
		t.Fatalf("stale NavEpoch must fail verification, got %+v", syncEpochStale)
	}

	// 5. Narrow hidden pane -> not visible.
	st.Sidebar().BackToChat()
	syncHidden := VerifySummaryCardSync(target, st.Sidebar().Snapshot(), false)
	if syncHidden.ExpandedInRightPane || syncHidden.ShowLocateButton || syncHidden.MismatchReason != "panel_not_visible" {
		t.Fatalf("hidden narrow panel must not claim expanded, got %+v", syncHidden)
	}

	// 6. Closed panel -> fallback to "在右侧打开".
	st.Sidebar().CloseApp("mcp-github-pr61")
	syncClosed := VerifySummaryCardSync(target, st.Sidebar().Snapshot(), true)
	if syncClosed.ExpandedInRightPane || syncClosed.ShowLocateButton || syncClosed.FallbackOpenLabel != "在右侧打开" {
		t.Fatalf("closed panel must fall back to 在右侧打开, got %+v", syncClosed)
	}
}

func TestP90StageC_Screen02DarkKanbanTokensAndWorkCopyBar(t *testing.T) {
	cards := []KanbanCard{
		{
			TaskID:          "task-102",
			Title:           "段拓扑合并交接逻辑",
			DisplayPhase:    KanbanPhaseInProgress,
			StatusLabelZH:   "运行中",
			Version:         3,
			Controller:      "dot",
			ControlVersion:  2,
			ActiveSegmentID: "seg-fork-01",
			Harness:         "claude",
			Model:           "claude-sonnet-4",
			WorktreePath:    `H:\Worktrees\task-102`,
			ProgressNote:    "2/2 项自动化验证通过",
		},
	}

	darkDoc := RenderKanbanDocument(cards, "task-102", "", "view-kb-1", 1, "dorothy-app://system-board", true)
	for _, want := range []string{
		`data-theme="dark"`,
		`data-trust-domain="system"`,
		`系统 App · 本地可信`,
		`#161317`, `#1F1A20`, `#282129`, `#312832`, `#E58AAA`, `#5CB883`, `#F0B96B`, `#E5776B`,
		`已引用`,
		`data-workcopy-bar="true"`,
		`工作副本 · H:\Worktrees\task-102 · 段 seg-fork-01`,
		`隔离工作副本`,
	} {
		if !strings.Contains(strings.ToUpper(darkDoc), strings.ToUpper(want)) {
			t.Fatalf("Dark Kanban HTML missing Screen 02 token/marker %q", want)
		}
	}

	lightDoc := RenderKanbanDocument(cards, "task-102", "", "view-kb-1", 1, "dorothy-app://system-board", false)
	for _, want := range []string{`data-theme="light"`, `#FAF7F4`, `#A83862`, `#2F7D4F`, `系统 App · 本地可信`} {
		if !strings.Contains(strings.ToUpper(lightDoc), strings.ToUpper(want)) {
			t.Fatalf("Light Kanban HTML missing token/marker %q", want)
		}
	}
}

func TestP90StageBC_ModelFreeOfflineResilience(t *testing.T) {
	snap := p90WorkbenchSnapshot(false)
	snap.Status.AgentConnected = false
	snap.Status.WaitingReason = "所有模型已停用"
	snap.Status.PendingQueue = 2
	snap.Agents = snap.Agents[3:] // zero installed agents
	bridge := newFakeBridge(snap)
	st := NewState(bridge)
	st.SetWebViewBackend(NewFakeWebViewBackend())
	defer st.Shutdown()

	tt := ui.NewTester(st.Render, WorkbenchReferenceWidth, WorkbenchReferenceHeight)
	tt.Frame()

	for _, want := range []string{
		"Core 运行中 · 暂无可用模型",
		"免模型守护中",
		"已安全落盘 · 待模型恢复后处理（保留原话 · 2 项）",
		"打开设置恢复底座",
	} {
		if !tt.HasText(want) {
			t.Fatalf("offline Life Loop UI missing %q; texts=%v", want, tt.Texts())
		}
	}

	// Master can still queue messages safely without a model.
	st.SetChatDraft("离线留言：恢复后帮我汇总今日构建结果")
	tt.Frame()
	if err := tt.Click("发送"); err != nil {
		t.Fatalf("queue offline message: %v", err)
	}
	if cmds := bridge.Commands(); len(cmds) != 1 || cmds[0].Kind != model.CmdSendMessage || !strings.Contains(cmds[0].Text, "离线留言") {
		t.Fatalf("expected offline message queued via CmdSendMessage, got %+v", cmds)
	}

	// Clicking "打开设置恢复底座" opens Settings System App for offline recovery without waking a model.
	if err := tt.Click("打开设置恢复底座"); err != nil {
		t.Fatalf("click 打开设置恢复底座: %v", err)
	}
	tt.Frame()
	if st.Sidebar().Snapshot().ActiveAppID != SystemAppSettingsID {
		t.Fatalf("expected Settings System App opened for offline recovery, got %q", st.Sidebar().Snapshot().ActiveAppID)
	}
	if st.Sidebar().Metrics().WakeCount != 0 {
		t.Fatalf("offline settings recovery must not wake model, got wakes=%d", st.Sidebar().Metrics().WakeCount)
	}
}

func TestP90StageBC_RenderViewPNGOffscreenAndZeroClippingOverlap(t *testing.T) {
	outDir := t.TempDir()

	renderStatePNG := func(st *State, width, height int, filename string) string {
		t.Helper()
		img := ui.Render(st.Render, width, height, 1)
		outPath := filepath.Join(outDir, filename)
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatalf("encode %s: %v", filename, err)
		}
		if err := os.WriteFile(outPath, buf.Bytes(), 0o644); err != nil {
			t.Fatalf("write %s: %v", filename, err)
		}
		assertValidNonBlankPNG(t, outPath, width, height)
		return outPath
	}

	// 1. 1440x900 Light 3-Pane Expanded (PR review + catalog + fork strip + selection chip + synced summary card)
	t.Run("1440x900_LightThreePane", func(t *testing.T) {
		st := NewState(newFakeBridge(p90WorkbenchSnapshot(false)))
		st.SetWebViewBackend(NewFakeWebViewBackend())
		defer st.Shutdown()
		mcpOrigin := MCPAppSandboxOrigin("github", "ui://pr-review/61")
		opened, _ := st.Sidebar().OpenExternalApp(SideAppDescriptor{
			AppID: "mcp-pr-61", Title: "GitHub PR #61 审阅", Trust: AppTrustExternal,
			Origin: mcpOrigin, ServerLabel: "GitHub Server", IsMCPApp: true, ReadOnly: true,
		}, st.sanitizedViewProjectionLocked(), false)
		_, _ = st.Sidebar().SetPanelSelection("mcp-pr-61", "internal/core/segments.go", "return ErrInvalidSegmentBoundary", "L42-L58")
		st.Sidebar().AttachActiveSelectionToDraft()
		st.SetSummaryCards([]SummaryCardTarget{{
			ID: "pr-61", AppID: "mcp-pr-61", ViewID: opened.ViewID, NavEpoch: opened.NavEpoch,
			ObjectID: "internal/core/segments.go", RangeLabel: "L42-L58",
			Title: "GitHub PR #61 · 合并交接保护", BadgeText: "4/4 通过", TrustDomain: TrustDomainMCP,
		}})
		tt := ui.NewTester(st.Render, WorkbenchReferenceWidth, WorkbenchReferenceHeight)
		tt.Frame()
		assertNoPairwiseOverlap(t, tt, []string{"桃乐丝", "应用目录", "收起目录", "刷新", "固定", "关闭当前视图", "最小化", "最大化或还原", "收起到托盘"}, WorkbenchReferenceWidth, TopBarHeight)
		renderStatePNG(st, WorkbenchReferenceWidth, WorkbenchReferenceHeight, "01-light-three-pane-1440x900.png")
	})

	// 2. 1440x900 Dark Kanban ("夜樱与梅紫")
	t.Run("1440x900_DarkKanban", func(t *testing.T) {
		st := NewState(newFakeBridge(p90WorkbenchSnapshot(true)))
		st.SetWebViewBackend(NewFakeWebViewBackend())
		defer st.Shutdown()
		_, _ = st.OpenSystemApp(SystemAppBoardID)
		tt := ui.NewTester(st.Render, WorkbenchReferenceWidth, WorkbenchReferenceHeight)
		tt.Frame()
		assertNoPairwiseOverlap(t, tt, []string{"桃乐丝", "应用目录", "刷新", "固定", "关闭当前视图", "最小化", "最大化或还原", "收起到托盘"}, WorkbenchReferenceWidth, TopBarHeight)
		renderStatePNG(st, WorkbenchReferenceWidth, WorkbenchReferenceHeight, "02-dark-kanban-1440x900.png")
	})

	// 3. 1440x900 Collapsed Focus Mode (External Sandbox + LocalDraft)
	t.Run("1440x900_FocusCollapsed", func(t *testing.T) {
		st := NewState(newFakeBridge(p90WorkbenchSnapshot(false)))
		st.SetWebViewBackend(NewFakeWebViewBackend())
		defer st.Shutdown()
		st.Sidebar().RegisterBuiltinSampleApps()
		_, _ = st.OpenSideApp(SampleAppExternalID)
		_ = st.Sidebar().SetPanelDraft(SampleAppExternalID, "第 3 段本地草稿")
		st.Sidebar().SetCatalogCollapsed(true)
		tt := ui.NewTester(st.Render, WorkbenchReferenceWidth, WorkbenchReferenceHeight)
		tt.Frame()
		assertNoPairwiseOverlap(t, tt, []string{"桃乐丝", "展开应用目录", "刷新", "固定", "关闭当前视图", "最小化", "最大化或还原", "收起到托盘"}, WorkbenchReferenceWidth, TopBarHeight)
		renderStatePNG(st, WorkbenchReferenceWidth, WorkbenchReferenceHeight, "03-focus-collapsed-1440x900.png")
	})

	// 4. 1440x900 System App (Memory)
	t.Run("1440x900_SystemAppMemory", func(t *testing.T) {
		outPath := filepath.Join(outDir, "05-system-memory-1440x900.png")
		if err := RenderSideAppPNG(p90WorkbenchSnapshot(false), SystemAppMemoryID, NewFakeWebViewBackend(), WorkbenchReferenceWidth, WorkbenchReferenceHeight, outPath); err != nil {
			t.Fatalf("RenderSideAppPNG memory: %v", err)
		}
		assertValidNonBlankPNG(t, outPath, WorkbenchReferenceWidth, WorkbenchReferenceHeight)
	})

	// 5. 1440x900 Offline Recovery
	t.Run("1440x900_OfflineRecovery", func(t *testing.T) {
		snap := p90WorkbenchSnapshot(false)
		snap.Status.AgentConnected = false
		snap.Status.WaitingReason = "所有模型已停用"
		snap.Status.PendingQueue = 1
		snap.Agents = snap.Agents[3:]
		outPath := filepath.Join(outDir, "08-offline-recovery-1440x900.png")
		if err := RenderSideAppPNG(snap, SystemAppSettingsID, NewFakeWebViewBackend(), WorkbenchReferenceWidth, WorkbenchReferenceHeight, outPath); err != nil {
			t.Fatalf("RenderSideAppPNG offline recovery: %v", err)
		}
		assertValidNonBlankPNG(t, outPath, WorkbenchReferenceWidth, WorkbenchReferenceHeight)
	})

	// 6. 460x780 Single-Column Mini Butler via RenderViewPNG
	t.Run("460x780_SingleColumn", func(t *testing.T) {
		outPath := filepath.Join(outDir, "04-single-column-460x780.png")
		if err := RenderViewPNG(p90WorkbenchSnapshot(false), OverlayNone, CompactWidth, CompactHeight, outPath); err != nil {
			t.Fatalf("RenderViewPNG compact: %v", err)
		}
		assertValidNonBlankPNG(t, outPath, CompactWidth, CompactHeight)
	})

	// 7. <760px Narrow Overlay (plus draft-close does not prematurely set restore flags)
	t.Run("640x780_NarrowOverlay", func(t *testing.T) {
		t.Setenv("DOROTHY_ENABLE_SAMPLE_APPS", "1")
		st := NewState(newFakeBridge(p90WorkbenchSnapshot(false)))
		st.SetWebViewBackend(NewFakeWebViewBackend())
		defer st.Shutdown()
		_, _ = st.OpenSideApp(SampleAppExternalID)
		_ = st.Sidebar().SetPanelDraft(SampleAppExternalID, "窄屏未存草稿")
		tt := ui.NewTester(st.Render, 640, 780)
		tt.Frame()
		if err := tt.Click("关闭当前视图"); err != nil {
			t.Fatalf("narrow click 关闭当前视图: %v", err)
		}
		tt.Frame()
		st.mu.Lock()
		premature := st.restoreChatScrollPending || st.restoreComposerFocus
		st.mu.Unlock()
		if premature || st.Sidebar().PendingCloseConfirm() == nil {
			t.Fatalf("narrow close-confirm must not set restore flags prematurely: premature=%v pending=%+v", premature, st.Sidebar().PendingCloseConfirm())
		}
		outPath := filepath.Join(outDir, "09-narrow-overlay-640x780.png")
		if err := RenderSideAppPNG(p90WorkbenchSnapshot(false), SampleAppExternalID, NewFakeWebViewBackend(), 640, 780, outPath); err != nil {
			t.Fatalf("RenderSideAppPNG narrow: %v", err)
		}
		assertValidNonBlankPNG(t, outPath, 640, 780)
	})

	// 8. Exact 760px wide split breakpoint zero-clipping & zero-overlap verification (Gemini P3 #5)
	t.Run("760x780_WideBreakpointZeroClipping", func(t *testing.T) {
		st := NewState(newFakeBridge(p90WorkbenchSnapshot(false)))
		st.SetWebViewBackend(NewFakeWebViewBackend())
		defer st.Shutdown()
		_, _ = st.OpenSystemApp(SystemAppBoardID)
		tt := ui.NewTester(st.Render, NarrowBreakpoint, CompactHeight)
		tt.Frame()
		assertNoPairwiseOverlap(t, tt, []string{"桃乐丝", "应用目录", "系统 App · 本地可信", "刷新", "固定", "关闭当前视图", "最小化", "最大化或还原", "收起到托盘"}, NarrowBreakpoint, TopBarHeight)
		renderStatePNG(st, NarrowBreakpoint, CompactHeight, "10-wide-breakpoint-760x780.png")
	})
}

func TestWorkbenchTopbarNoOverlapAt920And760AndDorothyAppProtocolRegistered(t *testing.T) {
	// 1. Registering dorothy-app scheme ensures Windows WebView2 can serve LoadHTML("dorothy-app://...").
	registerDorothyAppProtocol()
	if !mygo.Protocol.IsHandled("dorothy-app") {
		t.Fatal("expected dorothy-app custom scheme registered in mygo.Protocol")
	}

	// 2. System theme preference follows OS dark mode when opening system Apps.
	if !resolveDarkModePref("system", true) || resolveDarkModePref("system", false) {
		t.Fatal("resolveDarkModePref(system) should follow systemDark")
	}
	if !resolveDarkModePref("dark", false) || resolveDarkModePref("light", true) {
		t.Fatal("explicit dark/light theme preference must override systemDark")
	}

	// 3. Default expanded width (920x780) in FocusCollapsed and ExpandedThreePane:
	//    title and trust badge must NEVER overlap toolbar buttons or OS window controls.
	snap := p90WorkbenchSnapshot(true)
	st := NewState(newFakeBridge(snap))
	st.SetWebViewBackend(NewFakeWebViewBackend())
	defer st.Shutdown()

	if _, err := st.OpenSystemApp(SystemAppSettingsID); err != nil {
		t.Fatalf("OpenSystemApp settings: %v", err)
	}

	// ExpandedThreePane at 920x780
	tt3 := ui.NewTester(st.Render, defaultWidth+sidePaneDefaultWidth, defaultHeight)
	tt3.Frame()
	assertNoPairwiseOverlap(t, tt3, []string{
		"桃乐丝", "收起工作台", "应用目录", "收起目录",
		"系统 App · 本地可信", "刷新", "固定", "关闭当前视图",
		"最小化", "最大化或还原", "收起到托盘",
	}, defaultWidth+sidePaneDefaultWidth, TopBarHeight)

	// FocusCollapsed at 920x780 (exact screenshot scenario)
	st.Sidebar().SetCatalogCollapsed(true)
	ttFocus920 := ui.NewTester(st.Render, defaultWidth+sidePaneDefaultWidth, defaultHeight)
	ttFocus920.Frame()
	assertNoPairwiseOverlap(t, ttFocus920, []string{
		"桃乐丝", "收起工作台", "展开应用目录", "设置",
		"系统 App · 本地可信", "刷新", "固定", "关闭当前视图",
		"最小化", "最大化或还原", "收起到托盘",
	}, defaultWidth+sidePaneDefaultWidth, TopBarHeight)

	// FocusCollapsed at 760x780 narrowest wide-split breakpoint
	ttFocus760 := ui.NewTester(st.Render, NarrowBreakpoint, CompactHeight)
	ttFocus760.Frame()
	assertNoPairwiseOverlap(t, ttFocus760, []string{
		"桃乐丝", "收起工作台", "展开应用目录", "设置",
		"系统 App · 本地可信", "刷新", "固定", "关闭当前视图",
		"最小化", "最大化或还原", "收起到托盘",
	}, NarrowBreakpoint, TopBarHeight)

	// 4. Narrow layout (<760px, e.g. 700px): one-click restore from chat to Settings,
	//    then switch to Memory without closing Settings or resizing the window.
	ttNarrow := ui.NewTester(st.Render, 700, CompactHeight)
	ttNarrow.Frame()
	assertNoPairwiseOverlap(t, ttNarrow, []string{
		"返回对话", "切换应用", "设置",
		"系统 App · 本地可信", "刷新", "固定", "关闭当前视图",
		"最小化", "收起到托盘",
	}, 700, TopBarHeight)

	if err := ttNarrow.Click("返回对话"); err != nil {
		t.Fatalf("narrow click 返回对话: %v", err)
	}
	ttNarrow.Frame()
	if st.Sidebar().Snapshot().NarrowShowingSide {
		t.Fatal("expected narrow chat view after clicking 返回对话")
	}

	// One-click restore back to Settings from compact chat header.
	if err := ttNarrow.Click("工作台"); err != nil {
		t.Fatalf("narrow click 工作台 to restore settings: %v", err)
	}
	ttNarrow.Frame()
	if sbSnap := st.Sidebar().Snapshot(); !sbSnap.NarrowShowingSide || sbSnap.ActiveAppID != SystemAppSettingsID {
		t.Fatalf("expected one-click restore to Settings, got showing=%v active=%q", sbSnap.NarrowShowingSide, sbSnap.ActiveAppID)
	}

	// Switch directly to Memory via narrow header app switcher without closing Settings.
	if err := ttNarrow.Click("切换应用"); err != nil {
		t.Fatalf("narrow click 切换应用: %v", err)
	}
	ttNarrow.Frame()
	if err := ttNarrow.Click("记忆"); err != nil {
		t.Fatalf("narrow switch to 记忆: %v", err)
	}
	ttNarrow.Frame()
	sbSnap := st.Sidebar().Snapshot()
	if !sbSnap.NarrowShowingSide || sbSnap.ActiveAppID != SystemAppMemoryID {
		t.Fatalf("expected active app switched to Memory in narrow mode, got showing=%v active=%q", sbSnap.NarrowShowingSide, sbSnap.ActiveAppID)
	}
	settingsStillOpen := false
	for _, tab := range sbSnap.OpenTabs {
		if tab.AppID == SystemAppSettingsID {
			settingsStillOpen = true
			break
		}
	}
	if !settingsStillOpen {
		t.Fatalf("expected Settings to remain open while switching to Memory in narrow mode; openTabs=%+v", sbSnap.OpenTabs)
	}
}

func TestWorkbenchShellLiveE2EFixes_ExpandWidthCatalogShortcutHighlightAndBadges(t *testing.T) {
	// 1. P2-2: Shortcut label adapts to OS (macOS -> ⌘K, Windows/Linux -> Ctrl+K).
	if got := catalogSearchShortcutLabelForOS("darwin"); got != "⌘K" {
		t.Fatalf("darwin shortcut mismatch: got %q want %q", got, "⌘K")
	}
	if got := catalogSearchShortcutLabelForOS("windows"); got != "Ctrl+K" {
		t.Fatalf("windows shortcut mismatch: got %q want %q", got, "Ctrl+K")
	}
	if got := catalogSearchShortcutLabelForOS("linux"); got != "Ctrl+K" {
		t.Fatalf("linux shortcut mismatch: got %q want %q", got, "Ctrl+K")
	}

	// 2. P2-1: Production catalog hides sample fixture apps by default; explicit opt-in exposes them.
	t.Setenv("DOROTHY_ENABLE_SAMPLE_APPS", "")
	snap := p90WorkbenchSnapshot(false)
	st := NewState(newFakeBridge(snap))
	st.SetWebViewBackend(NewFakeWebViewBackend())
	defer st.Shutdown()

	for _, desc := range st.Sidebar().Catalog() {
		if desc.AppID == SampleAppSettingsID || desc.AppID == SampleAppBoardID || desc.AppID == SampleAppExternalID {
			t.Fatalf("sample fixture app %q leaked into default production catalog", desc.AppID)
		}
	}

	// 3. P1-4: Clicking 工作台 from compact 460x780 expands to comfortable 1280x840 and restores to 460x780.
	winW, winH := CompactWidth, CompactHeight
	var resizeLog [][2]int
	st.SetWindowControls(&WindowControls{
		Size: func() (int, int) { return winW, winH },
		Resize: func(w, h int) {
			winW, winH = w, h
			resizeLog = append(resizeLog, [2]int{w, h})
		},
	})

	ttCompact := ui.NewTester(st.Render, winW, winH)
	ttCompact.Frame()
	// P2-7: Composer a11y label uses "给桃乐丝的消息" (never "给 Dorothy 的消息").
	if _, ok := ttCompact.Find("给桃乐丝的消息"); !ok {
		t.Fatalf("expected composer a11y label 给桃乐丝的消息; texts=%v", ttCompact.Texts())
	}
	if _, leaked := ttCompact.Find("给 Dorothy 的消息"); leaked {
		t.Fatal("legacy composer a11y label 给 Dorothy 的消息 should be removed")
	}

	if err := ttCompact.Click("工作台"); err != nil {
		t.Fatalf("click 工作台: %v", err)
	}
	if len(resizeLog) != 1 || resizeLog[0][0] != WorkbenchExpandedWidth || resizeLog[0][1] != WorkbenchExpandedHeight {
		t.Fatalf("expected workbench expand to %dx%d, got resizeLog=%v", WorkbenchExpandedWidth, WorkbenchExpandedHeight, resizeLog)
	}

	ttExpanded := ui.NewTester(st.Render, winW, winH)
	ttExpanded.Frame()
	assertNoPairwiseOverlap(t, ttExpanded, []string{
		"桃乐丝", "收起工作台", "应用目录", "收起目录",
		"系统 App · 本地可信", "刷新", "固定", "关闭当前视图",
		"最小化", "最大化或还原", "收起到托盘",
	}, float32(WorkbenchExpandedWidth), TopBarHeight)
	for _, sampleTitle := range []string{"设置样例", "看板样例", "外部写作样例"} {
		if ttExpanded.HasText(sampleTitle) {
			t.Fatalf("sample fixture app title %q leaked into rendered App Catalog; texts=%v", sampleTitle, ttExpanded.Texts())
		}
	}

	// 4. P2-6: Active System App highlights in 已打开 ONLY (no duplicate pink highlight in 系统 App while 已打开 is expanded).
	cat := st.Sidebar().BuildCatalogSnapshot("")
	var activeSysEntry *WorkbenchCatalogEntry
	for i := range cat.SystemItems {
		if cat.SystemItems[i].IsActive {
			activeSysEntry = &cat.SystemItems[i]
			break
		}
	}
	if activeSysEntry == nil || !activeSysEntry.IsOpen {
		t.Fatalf("expected active open System App in SystemItems, got %+v", cat.SystemItems)
	}
	if !catalogActiveShownInOpenGroup(cat.OpenItems, true, activeSysEntry.AppID) {
		t.Fatal("expected active open System App to be present in filtered OpenItems")
	}
	if catalogCategoryRowHighlighted(*activeSysEntry, catalogActiveShownInOpenGroup(cat.OpenItems, true, activeSysEntry.AppID)) {
		t.Fatal("active System App must not receive duplicate strong highlight in 系统 App while 已打开 is expanded and shows it")
	}
	if !catalogCategoryRowHighlighted(*activeSysEntry, catalogActiveShownInOpenGroup(cat.OpenItems, false, activeSysEntry.AppID)) {
		t.Fatal("active System App should receive fallback highlight in 系统 App when 已打开 is collapsed")
	}
	// If filtered OpenItems does not contain the active app (e.g. cross-origin search mismatch),
	// the visible category row must retain its active highlight instead of suppressing it.
	if catalogActiveShownInOpenGroup(nil, true, activeSysEntry.AppID) {
		t.Fatal("expected activeShownInOpenGroup=false when OpenItems does not include the active app")
	}
	if !catalogCategoryRowHighlighted(*activeSysEntry, catalogActiveShownInOpenGroup(nil, true, activeSysEntry.AppID)) {
		t.Fatal("active app must retain highlight in category group when filtered out of OpenItems")
	}

	// Collapsing workbench restores original compact 460x780 dimensions.
	if err := ttExpanded.Click("收起工作台"); err != nil {
		t.Fatalf("click 收起工作台: %v", err)
	}
	if len(resizeLog) != 2 || resizeLog[1][0] != CompactWidth || resizeLog[1][1] != CompactHeight {
		t.Fatalf("expected workbench collapse to restore %dx%d, got resizeLog=%v", CompactWidth, CompactHeight, resizeLog)
	}

	// 5. P2-7: Expanded DeepUI generated views show "生成视图 · 静态快照" / "生成视图 · 动态刷新" instead of "系统 App · 静态视图".
	if shortLbl, fullLbl := deepViewSideBadgeLabels(model.ViewTrustModelStatic); shortLbl != "生成视图" || fullLbl != "生成视图 · 静态快照" {
		t.Fatalf("unexpected static DeepUI badge labels: %q / %q", shortLbl, fullLbl)
	}
	if shortLbl, fullLbl := deepViewSideBadgeLabels(model.ViewTrustHostVerified); shortLbl != "生成视图" || fullLbl != "生成视图 · 动态刷新" {
		t.Fatalf("unexpected refreshable DeepUI badge labels: %q / %q", shortLbl, fullLbl)
	}

	proj := st.sanitizedViewProjectionLocked()
	staticDesc := SideAppDescriptor{
		AppID:     DeepViewSideAppID("gv-static-1"),
		Title:     "静态对比表",
		Trust:     AppTrustSystem,
		Origin:    DeepViewSideAppOrigin,
		ReadOnly:  true,
		DataTrust: model.ViewTrustModelStatic,
	}
	if _, err := st.Sidebar().OpenDeepViewApp(staticDesc, proj, false); err != nil {
		t.Fatalf("OpenDeepViewApp static: %v", err)
	}
	ttDVStatic := ui.NewTester(st.Render, WorkbenchExpandedWidth, WorkbenchExpandedHeight)
	ttDVStatic.Frame()
	if !ttDVStatic.HasText("生成视图 · 静态快照") {
		t.Fatalf("expected 生成视图 · 静态快照 badge for static DeepUI side app; texts=%v", ttDVStatic.Texts())
	}
	if ttDVStatic.HasText("系统 App · 静态视图") {
		t.Fatalf("legacy badge 系统 App · 静态视图 should not appear for DeepUI side app; texts=%v", ttDVStatic.Texts())
	}

	liveDesc := SideAppDescriptor{
		AppID:     DeepViewSideAppID("gv-live-1"),
		Title:     "实时任务表",
		Trust:     AppTrustSystem,
		Origin:    DeepViewSideAppOrigin,
		ReadOnly:  true,
		DataTrust: model.ViewTrustHostVerified,
	}
	if _, err := st.Sidebar().OpenDeepViewApp(liveDesc, proj, false); err != nil {
		t.Fatalf("OpenDeepViewApp host-verified: %v", err)
	}
	ttDVLive := ui.NewTester(st.Render, WorkbenchExpandedWidth, WorkbenchExpandedHeight)
	ttDVLive.Frame()
	if !ttDVLive.HasText("生成视图 · 动态刷新") {
		t.Fatalf("expected 生成视图 · 动态刷新 badge for bound/refreshable DeepUI side app; texts=%v", ttDVLive.Texts())
	}

	// Explicit opt-in via RegisterBuiltinSampleApps exposes sample fixtures on demand.
	st.Sidebar().RegisterBuiltinSampleApps()
	foundSample := 0
	for _, desc := range st.Sidebar().Catalog() {
		if desc.AppID == SampleAppSettingsID || desc.AppID == SampleAppBoardID || desc.AppID == SampleAppExternalID {
			foundSample++
		}
	}
	if foundSample != 3 {
		t.Fatalf("expected 3 sample apps after RegisterBuiltinSampleApps, got %d", foundSample)
	}
}

func TestExpandAndOpenPanelRollsBackOnOpenFailure(t *testing.T) {
	st := NewState(newFakeBridge(p90WorkbenchSnapshot(false)))
	st.SetWebViewBackend(NewFakeWebViewBackend())
	defer st.Shutdown()

	winW, winH := CompactWidth, CompactHeight
	var resizeLog [][2]int
	controls := &WindowControls{
		Size: func() (int, int) { return winW, winH },
		Resize: func(w, h int) {
			winW, winH = w, h
			resizeLog = append(resizeLog, [2]int{w, h})
		},
	}

	err := expandAndOpenPanel(st.Sidebar(), controls, func() error {
		return errors.New("simulated open failure")
	})
	if err == nil {
		t.Fatal("expected error from failing open callback")
	}
	if len(resizeLog) != 2 || resizeLog[0] != [2]int{WorkbenchExpandedWidth, WorkbenchExpandedHeight} || resizeLog[1] != [2]int{CompactWidth, CompactHeight} {
		t.Fatalf("expected expand then rollback to %dx%d on open failure, got resizeLog=%v", CompactWidth, CompactHeight, resizeLog)
	}
	if winW != CompactWidth || winH != CompactHeight {
		t.Fatalf("window remained trapped at %dx%d instead of restoring %dx%d", winW, winH, CompactWidth, CompactHeight)
	}
}
